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
   and (local_attempts<3 or $2=0) and local_lease<=now()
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
 set message=jsonb_set(q.message,'{node}',to_jsonb($2::int)) ||
   case when $2=0 and $4::boolean then
    jsonb_build_object('sci_profile','mineru-4.4.6/sci-v2','sci_claimed_at',clock_timestamp())
   else '{}'::jsonb end
 from fresh f where q.msg_id=f.pgmq_msg_id and q.read_ct=0
 and q.message @> jsonb_build_object('job_id',f.id,'pipeline','sci-journal-backfill-v1',
                                     'run_id',$1::text,'node',f.parser_node)
 returning f.id,coalesce(q.message->>'sci_profile','') as sci_profile
), retry as (
 select id from private.sci_ingest_tasks
 where run_id=$1 and parser_node=$2 and local_state='queued'
 and local_attempts between 1 and 2 and local_lease<=now()
 and exists (select from room) and not exists (select from fresh)
 order by local_lease,id limit 1 for update skip locked
), legacy as (
 -- Only adopt a previous failed attempt after its receipt has been cleared.
 -- Never move a bound task or replay an archived message.
 select id,parser_node,pgmq_msg_id,parse_submitted_at from private.sci_ingest_tasks
 where $2=0 and run_id=$1 and parser_node in (140,141,148)
 and local_state='queued' and local_attempts between 1 and 2 and local_lease<=now()
 and mineru_task_id is null and exists (select from room)
 and not exists (select from fresh) and not exists (select from retry)
 order by local_lease,id limit 1 for update skip locked
), adopted as (
 update pgmq.q_kb_sci_parse_queue q set message=jsonb_set(q.message,'{node}','0'::jsonb)
 from legacy l where l.parse_submitted_at is null and q.msg_id=l.pgmq_msg_id and q.read_ct=0
 and q.message @> jsonb_build_object('job_id',l.id,'pipeline','sci-journal-backfill-v1',
                                    'run_id',$1::text,'node',l.parser_node)
 returning l.id,coalesce(q.message->>'sci_profile','') as sci_profile
), candidate as (
 select id,null::text as sci_profile from expired
 union all select id,sci_profile from routed
 union all select id,null::text as sci_profile from retry
 union all select id,sci_profile from adopted
 union all select id,null::text as sci_profile from legacy where parse_submitted_at is not null
)
update private.sci_ingest_tasks t set parser_node=$2,local_state='submitting',
 local_attempts=t.local_attempts+case when t.local_state='queued' then 1 else 0 end,
 local_lease=clock_timestamp()+interval '2 minutes'
from candidate where t.id=candidate.id
returning t.id::text,t.journal_id::text,t.doi,coalesce(t.mineru_task_id::text,''),t.local_attempts,t.local_lease,
 coalesce(candidate.sci_profile,
  (select q.message->>'sci_profile' from pgmq.q_kb_sci_parse_queue q where q.msg_id=t.pgmq_msg_id),
  (select a.message->>'sci_profile' from pgmq.a_kb_sci_parse_queue a where a.msg_id=t.pgmq_msg_id),
  '')`

const finalizeClaimSQL = `with candidate as (
 select id from private.sci_ingest_tasks where run_id=$1 and parser_node=$2
 and local_state in ('submitted','finalizing') and local_lease<=now()
 order by local_lease,id limit 1 for update skip locked
)
update private.sci_ingest_tasks t set local_state='finalizing',local_lease=clock_timestamp()+interval '2 minutes'
from candidate where t.id=candidate.id
returning t.id::text,t.journal_id::text,t.doi,coalesce(t.mineru_task_id::text,''),t.local_attempts,t.local_lease,
 coalesce(
  (select q.message->>'sci_profile' from pgmq.q_kb_sci_parse_queue q where q.msg_id=t.pgmq_msg_id),
  (select a.message->>'sci_profile' from pgmq.a_kb_sci_parse_queue a where a.msg_id=t.pgmq_msg_id),
  ''),
 coalesce(t.parse_submitted_at,now()) < now()-interval '30 minutes'`

// Archive only the message returned by the fenced update. A SQL error rolls
// both changes back. A later attempt can already have an archived message.
const submitReceiptSQL = `with receipt as (
 update private.sci_ingest_tasks set mineru_task_id=$3,local_state='submitted',
 parse_submitted_at=now(),local_lease=now()+interval '5 seconds'
 where id=$1 and local_lease=$2 and local_state='submitting' returning pgmq_msg_id
)
select case when pgmq_msg_id is not null then pgmq.archive($4::text,pgmq_msg_id) end
from receipt`

func parserBase(node int) string {
	if node == 0 {
		return "http://127.0.0.1:27750"
	}
	return fmt.Sprintf("http://192.168.1.%d:7770", node)
}

func parserReady(parent context.Context, client *http.Client, node int, token string) bool {
	ctx, cancel := context.WithTimeout(parent, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, parserBase(node)+"/ready", nil)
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
