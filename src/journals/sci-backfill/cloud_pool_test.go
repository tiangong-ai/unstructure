package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	"github.com/jackc/pgx/v5"
	"local/sci-ingest-pilot/internal/artifact"
)

func TestCloudConcurrency(t *testing.T) {
	for n := -1; n <= 5; n++ {
		c := settings{Mode: "backfill", RunID: "test", Index: "sci_v1", Namespace: "sci_v1", ScanSeconds: 25, ShardBytes: 128 << 20, CloudConcurrency: n}
		if (c.validate() == nil) != (n >= 0 && n <= 4) {
			t.Errorf("unexpected validation at %d", n)
		}
	}
}

// Exercise the actual SDKs with a private HTTP transport. No network, cloud
// credentials, production ledger or real artifacts are needed.
func TestCloudPool(t *testing.T) {
	sock := os.Getenv("SCI_TEST_PG_SOCKET")
	if sock == "" {
		t.Skip("requires disposable PostgreSQL")
	}
	if !filepath.IsAbs(sock) || strings.Contains(sock, ",") {
		t.Fatal("expected one Unix socket directory")
	}
	for _, n := range []int{2, 3, 4} {
		t.Run(fmt.Sprint(n), func(t *testing.T) { testCloudPool(t, sock, n) })
	}
}

func testCloudPool(t *testing.T, sock string, n int) {
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	dsn := "postgres://postgres@localhost:5432/postgres?sslmode=disable&host=" + url.QueryEscape(sock)
	admin, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close(context.Background())
	if _, err = admin.Exec(ctx, "create database sci_cloud_test"); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := admin.Exec(context.Background(), "drop database sci_cloud_test"); err != nil {
			t.Error(err)
		}
	}()
	dsn = strings.Replace(dsn, "/postgres?", "/sci_cloud_test?", 1)
	db, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close(context.Background())
	const papers = 24
	cfg := settings{Mode: "smoke", Index: "sci_smoke_pool", RunID: "smoke-pool", DatabaseURL: dsn, CloudConcurrency: n, ShardBytes: 45000, ScanSeconds: 300}
	schema, err := os.ReadFile("schema.sql")
	if err != nil {
		t.Fatal(err)
	}
	ddl, _, ok := strings.Cut(string(schema), "revoke all")
	if !ok {
		t.Fatal("check smoke schema")
	}
	_, err = db.Exec(ctx, `create table journals(id uuid primary key,doi text,fulltext_time timestamptz);`+ddl+`commit;
 insert into private.sci_backfill_runs values('smoke-pool',true);
 select pg_advisory_lock(hashtextextended('sci-backfill:smoke-pool',0));`)
	if err != nil {
		t.Fatal(err)
	}
	messages := make(chan string, papers+4)
	const mineru = "00000000-0000-0000-0000-000000000001"
	block := `{"type":"text","text":"Synthetic test of scientific document ingestion."}`
	if n == 3 {
		// Exercise the production concurrency with prose-only parser output.
		block = `{"page_number":1,"text":"Synthetic test of scientific document ingestion."}`
	}
	raw, err := artifact.Compress([]byte(`{"task_id":"` + mineru + `","state":"SUCCESS","result":{"result":[` + block + `]}}`))
	if err != nil {
		t.Fatal(err)
	}
	for i := range papers {
		id := fmt.Sprintf("00000000-0000-0000-0000-%012d", i)
		_, err = db.Exec(ctx, `with j as (insert into journals values($1,$2,null,null) returning id,doi)
 insert into private.sci_ingest_tasks(journal_id,doi,journal,published_date,parser_node,mineru_task_id,run_id,local_state)
 select id,doi,'journal','2020',140,$3,'smoke-pool','done' from j`, id, fmt.Sprintf("test%d", i), mineru)
		if err != nil {
			t.Fatal(err)
		}
		messages <- id
		if i == n {
			messages <- id
		} // duplicate notification
	}

	var calls, bulk, vectors atomic.Int32
	var disconnect atomic.Bool
	controllerPID := int(db.PgConn().PID())
	var bulkFailure atomic.Bool
	// Alternate failures so each successful branch must survive the retry.
	failVector := n == 3
	firstShard := make(chan struct{})
	var shardOnce sync.Once
	ready := make(chan struct{})
	var objects sync.Map
	creds := aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
		return aws.Credentials{AccessKeyID: "fixture", SecretAccessKey: "fixture"}, nil
	})
	client := &http.Client{Transport: readinessTransport(func(req *http.Request) (*http.Response, error) {
		reply := func(code int, data []byte) *http.Response {
			return &http.Response{StatusCode: code, Header: make(http.Header), ContentLength: int64(len(data)), Body: io.NopCloser(bytes.NewReader(data)), Request: req}
		}
		op := req.Header.Get("X-Amz-Target")
		if strings.HasSuffix(op, ".ReceiveMessage") {
			if disconnect.CompareAndSwap(true, false) {
				if _, err := admin.Exec(ctx, "select pg_terminate_backend($1)", controllerPID); err != nil {
					t.Error(err)
				}
			}
			select {
			case <-req.Context().Done():
				return nil, req.Context().Err()
			case id := <-messages:
				body := fmt.Sprintf(`{"Records":[{"EventName":"ObjectCreated:Put","S3":{"Bucket":{"Name":%q},"Object":{"Key":%q}}}]}`, bucket, cfg.rawPrefix()+id+".json.zst")
				return reply(200, fmt.Appendf(nil, `{"Messages":[{"Body":%q,"ReceiptHandle":%q}]}`, body, id)), nil
			}
		}
		if strings.HasSuffix(op, ".ChangeMessageVisibility") {
			var v struct{ ReceiptHandle string }
			if err := json.NewDecoder(req.Body).Decode(&v); err != nil {
				return nil, err
			}
			messages <- v.ReceiptHandle
			return reply(200, []byte("{}")), nil
		}
		if strings.HasSuffix(op, ".DeleteMessage") {
			return reply(200, []byte("{}")), nil
		}
		key := strings.TrimPrefix(req.URL.Path, "/")
		switch {
		case req.Method == "PUT":
			b, err := io.ReadAll(req.Body)
			if err != nil {
				return nil, err
			}
			if req.Header.Get("If-None-Match") != "*" || req.Header.Get("X-Amz-Meta-Sha256") != sha(b) {
				return nil, fmt.Errorf("invalid immutable upload")
			}
			if _, exists := objects.LoadOrStore(key, b); exists {
				return nil, fmt.Errorf("duplicate upload")
			}
			if strings.HasPrefix(key, cfg.shardPrefix()) {
				shardOnce.Do(func() { close(firstShard) })
			}
			return reply(200, nil), nil
		case req.URL.Query().Get("list-type") == "2":
			var out bytes.Buffer
			out.WriteString("<ListBucketResult>")
			objects.Range(func(k, v any) bool {
				if strings.HasPrefix(k.(string), cfg.shardPrefix()) {
					fmt.Fprintf(&out, "<Contents><Key>%s</Key><Size>%d</Size></Contents>", k, len(v.([]byte)))
				}
				return true
			})
			out.WriteString("</ListBucketResult>")
			return reply(200, out.Bytes()), nil
		case strings.HasPrefix(key, cfg.rawPrefix()):
			return reply(200, raw), nil
		case req.Method == "GET":
			b, found := objects.Load(key)
			if !found {
				return reply(404, nil), nil
			}
			res := reply(200, b.([]byte))
			res.Header.Set("X-Amz-Meta-Sha256", sha(b.([]byte)))
			return res, nil
		}
		// No branch may finish before all n consumers enter both branches.
		call := calls.Add(1)
		if call == int32(2*n) {
			close(ready)
		}
		select {
		case <-ready:
		case <-time.After(4 * time.Second):
			return nil, fmt.Errorf("branches serialized")
		}
		// Hold late papers until a shard uploads during active consumption.
		if call > 2*(papers-4) {
			select {
			case <-firstShard:
			case <-time.After(5 * time.Second):
				return nil, fmt.Errorf("packer did not run alongside consumers")
			}
		}
		if strings.HasSuffix(key, "/_bulk") {
			bulk.Add(1)
			var v struct {
				Index struct {
					ID string `json:"_id"`
				}
			}
			if err := json.NewDecoder(req.Body).Decode(&v); err != nil {
				return nil, err
			}
			if !failVector && v.Index.ID == "test0_0" && bulkFailure.CompareAndSwap(false, true) {
				return reply(503, nil), nil
			}
			return reply(200, fmt.Appendf(nil, `{"items":[{"index":{"status":201,"_id":%q,"_index":%q}}]}`, v.Index.ID, cfg.Index)), nil
		}
		if req.URL.Host != "api.openai.com" {
			return nil, fmt.Errorf("unexpected request")
		}
		if vectors.Add(1) == 1 && failVector {
			return reply(503, nil), nil
		}
		return reply(200, []byte(`{"model":"text-embedding-3-small","data":[{"index":0,"embedding":[1`+strings.Repeat(",0", 1535)+`]}]}`)), nil
	})}
	ac := aws.Config{Region: region, Credentials: creds, HTTPClient: client, RetryMaxAttempts: 1, RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired}
	r := runner{cfg: cfg, db: db, s3: s3.NewFromConfig(ac), sqs: sqs.NewFromConfig(ac), http: client, creds: creds}
	if err = r.consume(ctx); err != nil {
		t.Fatal(err)
	}
	var done, attempts, shards int
	err = db.QueryRow(ctx, `select count(*),sum(cloud_attempts),count(distinct shard_id)
 from private.sci_ingest_tasks t join journals j on j.id=t.journal_id
 where cloud_state='parquet_ready' and opensearch_done_at=j.fulltext_time and indexed_chunks=1 and lease_owner is null`).Scan(&done, &attempts, &shards)
	wantVectors, wantBulk := int32(papers), int32(papers+1)
	if failVector {
		wantVectors, wantBulk = wantBulk, wantVectors
	}
	if err != nil || done != papers || attempts != papers+1 || shards < 2 || vectors.Load() != wantVectors || bulk.Load() != wantBulk {
		t.Fatalf("done=%d attempts=%d shards=%d embedding=%d bulk=%d err=%v", done, attempts, shards, vectors.Load(), bulk.Load(), err)
	}
	// A supervisor stop must interrupt idle receives without releasing the
	// controller's session lock. A lost controller must stop the entire pool.
	if _, err = db.Exec(ctx, "update private.sci_backfill_runs set sealed=false"); err != nil {
		t.Fatal(err)
	}
	if n == 2 {
		idle, stop := context.WithTimeout(ctx, 200*time.Millisecond)
		defer stop()
		if err = r.consume(idle); err != nil {
			t.Fatal(err)
		}
		var locked bool
		if err = db.QueryRow(ctx, "select pg_advisory_unlock(hashtextextended('sci-backfill:smoke-pool',0))").Scan(&locked); err != nil || !locked {
			t.Fatalf("session lock lost: %v", err)
		}
	}
	if n == 4 {
		disconnect.Store(true)
		if err = r.consume(ctx); err == nil || ctx.Err() != nil || disconnect.Load() {
			t.Fatal("pool did not stop on lost controller")
		}
	}
}
