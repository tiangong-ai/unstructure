package main

import (
	"context"
	"fmt"
	"net/http"
	"time"
)

// A finalizer must stay online even if its original partition is empty.
const parserFinishedSQL = `select sealed and not exists (
 select 1 from private.sci_ingest_tasks
 where run_id=$1 and local_state not in ('done','failed'))
 from private.sci_backfill_runs where run_id=$1`

// Use the existing (run, node, state, lease, id) index to merge the three
// heads. Locks are held for this statement only, never over an HTTP call.
// A prior attempt may already have an archived message. Keep such work on
// its owner, recovering expired submissions even when the node is full.
const submitClaimSQL = `with expired as (
 select id from private.sci_ingest_tasks
 where run_id=$1 and parser_node=$2 and local_state='submitting'
   and local_attempts<3 and local_lease<=now()
 order by local_lease,id limit 1 for update skip locked
), room as (
 select 1 where not exists (select from expired)
 and (select count(*) from private.sci_ingest_tasks where run_id=$1 and parser_node=$2
      and local_state in ('submitting','submitted','finalizing')) < $3
), fresh as (
 select h.* from (values (140),(141),(148)) as src(node)
 cross join lateral (
   select id,parser_node,pgmq_msg_id from private.sci_ingest_tasks t
   where run_id=$1 and parser_node=src.node and local_state='queued'
     and local_lease is null and local_attempts=0 and mineru_task_id is null
     and parse_submitted_at is null and pgmq_msg_id is not null
     and exists (select from pgmq.q_kb_sci_parse_queue q
       where q.msg_id=t.pgmq_msg_id and q.read_ct=0 and q.message @>
        jsonb_build_object('job_id',t.id,'pipeline','sci-journal-backfill-v1',
                           'run_id',t.run_id,'node',t.parser_node))
   order by local_lease,id limit 1 for update of t skip locked
 ) h
 where exists (select from room)
 order by h.id limit 1
), routed as (
 update pgmq.q_kb_sci_parse_queue q
 set message=jsonb_set(q.message,'{node}',to_jsonb($2::int))
 from fresh f where q.msg_id=f.pgmq_msg_id and q.read_ct=0
 and q.message @> jsonb_build_object('job_id',f.id,'pipeline','sci-journal-backfill-v1',
                                     'run_id',$1::text,'node',f.parser_node)
 returning f.id
), retry as (
 select id from private.sci_ingest_tasks
 where run_id=$1 and parser_node=$2 and local_state='queued'
 and local_attempts between 1 and 2 and local_lease<=now()
 and exists (select from room) and not exists (select from fresh)
 order by local_lease,id limit 1 for update skip locked
), candidate as (
 select id from expired union all select id from routed union all select id from retry
)
update private.sci_ingest_tasks t set parser_node=$2,local_state='submitting',
 local_attempts=t.local_attempts+case when t.local_state='queued' then 1 else 0 end,
 local_lease=clock_timestamp()+interval '2 minutes'
from candidate where t.id=candidate.id
returning t.id::text,t.journal_id::text,t.doi,coalesce(t.mineru_task_id::text,''),t.local_attempts,t.local_lease`

func parserReady(parent context.Context, client *http.Client, node int, token string) bool {
	ctx, cancel := context.WithTimeout(parent, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("http://192.168.1.%d:7770/ready", node), nil)
	if err != nil {
		return false
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}
