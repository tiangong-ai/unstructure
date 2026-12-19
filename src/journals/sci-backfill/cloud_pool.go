package main

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/tiktoken-go/tokenizer"
)

// The caller holds the index advisory lock on r.db until every child exits.
// On SIGTERM stop taking new work but let bounded claims and the current
// shard commit. A lost controller connection instead cancels all I/O.
func (r *runner) consume(parent context.Context) error {
	// Mapping validation can take time. Confirm the lock session and the
	// run still exist before opening receivers or writing a shard.
	check, cancel := context.WithTimeout(parent, 5*time.Second)
	complete, err := r.runComplete(check)
	cancel()
	if err != nil {
		return err
	}
	if complete {
		return r.finishRun(parent)
	}
	n := max(1, r.cfg.CloudConcurrency)
	ctx, abort := context.WithCancel(context.WithoutCancel(parent))
	defer abort()
	poll, stop := context.WithCancel(ctx)
	defer stop()
	detach := context.AfterFunc(parent, stop)
	defer detach()
	results := make(chan error, n+1)
	for i := 0; i <= n; i++ {
		go func() { results <- r.cloudSession(ctx, poll, i) }()
	}
	log.Printf("cloud ready consumers=%d", n)
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	var first error
	var finished bool
	for left := n + 1; left > 0; {
		select {
		case err := <-results:
			left--
			if err != nil && first == nil {
				// A failed receiver or packer must not waste sibling attempts.
				first = err
				stop()
			}
		case <-tick.C:
			if ctx.Err() != nil {
				continue
			}
			check, cancel := context.WithTimeout(ctx, 5*time.Second)
			var err error
			finished, err = r.runComplete(check)
			cancel()
			if err != nil {
				first = err
				abort()
			} else if finished {
				stop()
			}
		}
	}
	if first != nil {
		return first
	}
	if finished && parent.Err() == nil {
		return r.finishRun(parent)
	}
	return nil
}

func (r *runner) runComplete(ctx context.Context) (bool, error) {
	var finished bool
	err := r.db.QueryRow(ctx, `select sealed and not exists(select 1 from private.sci_ingest_tasks
    where run_id=$1 and (local_state not in ('done','failed') or
    (local_state='done' and cloud_state in ('queued','running')))) from private.sci_backfill_runs where run_id=$1`, r.cfg.RunID).Scan(&finished)
	return finished, err
}

// pgx.Conn is single-owner. Share only the AWS clients and HTTP transport.
func (r runner) cloudSession(ctx, poll context.Context, slot int) error {
	connect, cancel := context.WithTimeout(ctx, 15*time.Second)
	db, err := pgx.Connect(connect, r.cfg.DatabaseURL)
	cancel()
	if err != nil {
		return fmt.Errorf("cloud session %d connection failed: %T", slot, err)
	}
	defer db.Close(context.Background())
	r.db = db
	if slot == 0 {
		// Poll durable staged rows, including any reservation left by a restart.
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		for poll.Err() == nil {
			if err := r.pack(ctx, false); err != nil {
				return err
			}
			select {
			case <-poll.Done():
				return nil
			case <-tick.C:
			}
		}
		return nil
	}
	r.codec, err = tokenizer.Get(tokenizer.Cl100kBase)
	if err != nil {
		return err
	}
	return r.receive(ctx, poll, slot == 1)
}
