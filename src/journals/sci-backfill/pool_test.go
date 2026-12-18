package main

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

type readinessTransport func(*http.Request) (*http.Response, error)

func (f readinessTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestUnreadyParserSkipsClaim(t *testing.T) {
	for _, status := range []int{http.StatusServiceUnavailable, http.StatusUnauthorized, 0} {
		called := false
		client := &http.Client{Transport: readinessTransport(func(r *http.Request) (*http.Response, error) {
			called = true
			if r.Method != "GET" || r.URL.Path != "/ready" || r.Header.Get("Authorization") != "Bearer test" {
				t.Fatal("unexpected readiness request")
			}
			if status == 0 {
				return nil, context.DeadlineExceeded
			}
			return &http.Response{StatusCode: status, Body: http.NoBody}, nil
		})}
		// A nil ledger would panic if the worker tried to claim a file.
		did, err := parserStep(context.Background(), nil, client, settings{ParserNode: 148}, "parse-submit", "test")
		if !called || did || err != nil {
			t.Fatalf("readiness status %d did=%v err=%v", status, did, err)
		}
	}
}

// Run only against a disposable local PostgreSQL socket. Never inherit the
// deployment connection. The fixture uses a new database and no real jobs.
func TestSharedPool(t *testing.T) {
	sock := os.Getenv("SCI_TEST_PG_SOCKET")
	if sock == "" {
		t.Skip("set SCI_TEST_PG_SOCKET for isolated PostgreSQL test")
	}
	if !filepath.IsAbs(sock) {
		t.Fatal("expected unix socket directory")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	connect := func(name string) *pgx.Conn {
		cfg, err := pgx.ParseConfig("postgres://postgres@localhost:5432/postgres?sslmode=disable")
		if err != nil {
			t.Fatal(err)
		}
		cfg.Host = sock
		cfg.Database = name
		cfg.Fallbacks = nil
		c, err := pgx.ConnectConfig(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	admin := connect("postgres")
	defer admin.Close(ctx)
	if _, err := admin.Exec(ctx, "create database sci_pool_test"); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := admin.Exec(ctx, "drop database sci_pool_test"); err != nil {
			t.Error(err)
		}
	}()
	a, b := connect("sci_pool_test"), connect("sci_pool_test")
	defer a.Close(ctx)
	defer b.Close(ctx)
	exec := func(s string) {
		t.Helper()
		if _, err := a.Exec(ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	exec(`create schema private; create schema pgmq;
 create table private.sci_backfill_runs(run_id text primary key,sealed boolean);
 insert into private.sci_backfill_runs values ('test',true);
 create table private.sci_ingest_tasks(id uuid primary key,journal_id uuid default gen_random_uuid(),doi text default 'test',
 run_id text default 'test',parser_node int default 140,local_state text default 'queued',local_attempts int default 0,
 local_lease timestamptz,mineru_task_id uuid,parse_submitted_at timestamptz,pgmq_msg_id bigint);
 create table pgmq.q_kb_sci_parse_queue(msg_id bigint primary key,read_ct int default 0,message jsonb);
 insert into private.sci_ingest_tasks(id,pgmq_msg_id) select lpad(i::text,32,'0')::uuid,i from generate_series(1,6) i;
 insert into pgmq.q_kb_sci_parse_queue(msg_id,message) select pgmq_msg_id,jsonb_build_object(
 'job_id',id,'run_id',run_id,'node',parser_node,'pipeline','sci-journal-backfill-v1') from private.sci_ingest_tasks;
 update pgmq.q_kb_sci_parse_queue set read_ct=1 where msg_id=1;
 update pgmq.q_kb_sci_parse_queue set message='{}' where msg_id=2;
 update private.sci_ingest_tasks set run_id='other' where pgmq_msg_id=3;
 update private.sci_ingest_tasks set local_attempts=1,local_lease=now()-interval '1 minute' where pgmq_msg_id=4;`)
	claim := func(db *pgx.Conn, node int, want string) {
		t.Helper()
		var id string
		err := db.QueryRow(ctx, submitClaimSQL, "test", node, 1).Scan(&id, nil, nil, nil, nil, nil)
		if want == "" && errors.Is(err, pgx.ErrNoRows) {
			return
		}
		if err != nil || want == "" || id[35:] != want {
			t.Fatalf("node %d got %q %v want suffix %s", node, id, err, want)
		}
	}
	exec("begin")
	claim(a, 148, "5")
	claim(b, 141, "6") // Skip 148's locked job while it is uncommitted.
	exec("rollback")
	claim(a, 141, "") // Full even though another file is available.
	claim(a, 148, "5")
	claim(a, 148, "")
	var ok bool
	if err := a.QueryRow(ctx, `select count(*)=2 and bool_and(t.parser_node=(q.message->>'node')::int and t.local_attempts=1)
 from private.sci_ingest_tasks t join pgmq.q_kb_sci_parse_queue q on q.msg_id=t.pgmq_msg_id
 where t.local_state='submitting'`).Scan(&ok); err != nil || !ok {
		t.Fatal("routing mismatch", err)
	}
	exec("update private.sci_ingest_tasks set local_lease=now()-interval '1 second' where parser_node=141")
	claim(a, 141, "6") // Recover the same attempt at capacity.
	exec("update private.sci_ingest_tasks set local_state='done' where parser_node in (141,148)")
	claim(a, 148, "") // No stealing retries, malformed messages or other runs.
	claim(a, 140, "4")
	if err := a.QueryRow(ctx, parserFinishedSQL, "test").Scan(&ok); err != nil || ok {
		t.Fatal("premature completion", err)
	}
	exec("update private.sci_ingest_tasks set local_state='done' where run_id='test'")
	if err := a.QueryRow(ctx, parserFinishedSQL, "test").Scan(&ok); err != nil || !ok {
		t.Fatal("did not terminate", err)
	}
}
