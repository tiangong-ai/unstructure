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

func TestGatewayOwnerAndUncertainResult(t *testing.T) {
	for _, tc := range []struct {
		node, capacity int
		enabled, valid bool
	}{
		{0, 20, true, true}, {0, 40, true, true}, {0, 41, true, false}, {0, 0, true, false}, {0, 1, false, false},
		{140, 1, true, false}, {141, 8, false, true},
	} {
		c := settings{Mode: "backfill", ParserNode: tc.node, ParserGateway: tc.enabled, ParseCapacity: tc.capacity, MaxCloudBacklog: 100}
		if (c.validateParser() == nil) != tc.valid {
			t.Fatalf("invalid ownership check: %+v", tc)
		}
	}
	client := &http.Client{Transport: readinessTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "127.0.0.1:27750" || r.Header.Get("Authorization") != "Bearer test" {
			t.Fatal("wrong gateway")
		}
		if r.URL.Path == "/ready" {
			return &http.Response{StatusCode: 200, Body: http.NoBody}, nil
		}
		return &http.Response{StatusCode: 503, Body: http.NoBody}, nil
	})}
	if !parserReady(context.Background(), client, 0, "test") {
		t.Fatal("gateway probe")
	}
	_, _, err := mineruResult(context.Background(), client, parserBase(0)+"/mineru/task", "test", "task")
	if !errors.Is(err, errUncertain) {
		t.Fatal("must retain bound ID on unavailable gateway")
	}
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
 create table pgmq.a_kb_sci_parse_queue(msg_id bigint primary key,read_ct int default 0,message jsonb);
 insert into private.sci_ingest_tasks(id,pgmq_msg_id) select lpad(i::text,32,'0')::uuid,i from generate_series(1,6) i;
 insert into pgmq.q_kb_sci_parse_queue(msg_id,message) select pgmq_msg_id,jsonb_build_object(
 'job_id',id,'run_id',run_id,'node',parser_node,'pipeline','sci-journal-backfill-v1') from private.sci_ingest_tasks;
 update pgmq.q_kb_sci_parse_queue set read_ct=1 where msg_id=1;
 update pgmq.q_kb_sci_parse_queue set message='{}' where msg_id=2;
 update private.sci_ingest_tasks set run_id='other' where pgmq_msg_id=3;
 update private.sci_ingest_tasks set local_attempts=1,local_lease=now()-interval '1 minute' where pgmq_msg_id=4;`)
	claim := func(db *pgx.Conn, node int, want string) {
		t.Helper()
		var id, profile string
		err := db.QueryRow(ctx, submitClaimSQL, "test", node, 1, true).Scan(&id, nil, nil, nil, nil, nil, &profile)
		if want == "" && errors.Is(err, pgx.ErrNoRows) {
			return
		}
		if err != nil || want == "" || id[35:] != want {
			t.Fatalf("node %d got %q %v want suffix %s", node, id, err, want)
		}
	}
	exec("begin")
	claim(a, 0, "5")
	var marked bool
	if err := a.QueryRow(ctx, `select message->>'sci_profile'='mineru-4.4.6/sci-v2' and message?'sci_claimed_at'
	 from pgmq.q_kb_sci_parse_queue where msg_id=5`).Scan(&marked); err != nil || !marked {
		t.Fatal("missing first claim marker", err)
	}
	exec("rollback")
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
	exec("begin")
	claim(a, 0, "4") // Unbound retry with its original unread message.
	exec("update private.sci_ingest_tasks set local_lease=now()-interval '1 second',local_attempts=3 where parser_node=0")
	claim(a, 0, "4") // Lost receipt on last attempt keeps the same key.
	exec(`create function pgmq.archive(text,bigint) returns boolean language plpgsql as $$
	begin raise exception 'archive unavailable'; end $$;savepoint test_archive`)
	var id string
	var lease time.Time
	if err := a.QueryRow(ctx, "select id::text,local_lease from private.sci_ingest_tasks where parser_node=0").Scan(&id, &lease); err != nil {
		t.Fatal(err)
	}
	receipt := func(ts time.Time) error { return a.QueryRow(ctx, submitReceiptSQL, id, ts, id, parserQueue).Scan(nil) }
	if !errors.Is(receipt(lease.Add(-time.Second)), pgx.ErrNoRows) {
		t.Fatal("stale lease archived")
	}
	if err := receipt(lease); err == nil {
		t.Fatal("archive failure ignored")
	}
	exec(`rollback to test_archive;create or replace function pgmq.archive(text,bigint)
	returns boolean language sql as $$ delete from pgmq.q_kb_sci_parse_queue where msg_id=$2 returning true $$`)
	if err := a.QueryRow(ctx, `select t.local_attempts=3 and t.parser_node=0 and q.message->>'node'='0' and not(q.message?'sci_profile')
	from private.sci_ingest_tasks t join pgmq.q_kb_sci_parse_queue q on t.pgmq_msg_id=q.msg_id
	where t.pgmq_msg_id=4`).Scan(&ok); err != nil || !ok {
		t.Fatal("gateway receipt changed", err)
	}
	if err := receipt(lease); err != nil {
		t.Fatal(err)
	}
	if err := a.QueryRow(ctx, `select local_state='submitted' and mineru_task_id=id and
	not exists(select from pgmq.q_kb_sci_parse_queue where msg_id=4) from private.sci_ingest_tasks where id=$1`, id).Scan(&ok); err != nil || !ok {
		t.Fatal("receipt not atomic", err)
	}
	exec("rollback")
	exec("begin")
	exec("update private.sci_ingest_tasks set parse_submitted_at=now(),mineru_task_id=gen_random_uuid() where pgmq_msg_id=4; delete from pgmq.q_kb_sci_parse_queue where msg_id=4")
	claim(a, 0, "") // Prior owner still has a receipt.
	exec("update private.sci_ingest_tasks set mineru_task_id=null where pgmq_msg_id=4")
	claim(a, 0, "4") // Prior failure already archived its message.
	exec("rollback")
	claim(a, 140, "4")
	if err := a.QueryRow(ctx, parserFinishedSQL, "test").Scan(&ok); err != nil || ok {
		t.Fatal("premature completion", err)
	}
	exec("update private.sci_ingest_tasks set local_state='done' where run_id='test'")
	if err := a.QueryRow(ctx, parserFinishedSQL, "test").Scan(&ok); err != nil || !ok {
		t.Fatal("did not terminate", err)
	}
}
