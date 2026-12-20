# SCI historical journal backfill

This Go command prepares historical SCI journals for the new OpenSearch index and writes Pinecone-compatible Parquet to S3. Production search continues to use its existing index and namespace until a separate cutover.

| Command | Host | Result |
|---|---|---|
| `prepare-index` | aws-soda | Creates or validates the configured new index and the four-field mapping. |
| `enroll <manifest.csv>` | 142 | Resolves relative PDF paths to journal UUIDs, assigns node 140, 141 or 148, and writes PGMQ messages in the same transaction. |
| `parse-submit`, `parse-finalize` | 142 | Submit advanced typed MinerU tasks, publish the original compressed JSON, and save the publication receipt. Run one process per command per node. |
| `cloud` | aws-soda | Consumes SCI SQS, scans the task ledger for missed notifications, and writes OpenSearch and Parquet. |
| `seal` | 142 or aws-soda | Closes a run to further enrollment. Once all tasks are terminal, the cloud worker flushes the last shard and verifies the S3 file list. |

Build with `go build -trimpath -o sci-backfill .`. All commands take one JSON configuration on stdin. Use an operator-provided secret source and keep credentials out of files, shell arguments, and logs. The cloud commands use the AWS SDK credential chain. The parser reads `SCI_MINERU_TOKEN` from its environment. For the production ledger use an authorized direct PostgreSQL endpoint with TLS, or a session pooler that supports advisory locks.

```json
{
  "Mode": "backfill",
  "RunID": "sci-historical-v1",
  "Index": "sci_v1",
  "Namespace": "sci_v1",
  "DatabaseURL": "<read from runtime secret>",
  "OpenAIKey": "<read from runtime secret>",
  "ShardBytes": 134217728,
  "ScanSeconds": 25,
  "CloudConcurrency": 1,
  "ParserNode": 140,
  "ParseCapacity": 3,
  "MaxCloudBacklog": 100
}
```

`OpenAIKey` is required by `cloud`. The allowed `ParseCapacity` ranges are 1–12 on 140, 1–8 on 141 and 1–4 on 148. Choose the active window for each node based on measured throughput and its available parse workers. Use the same setting for both processes on each node. The limit counts files being submitted, awaiting results, or being finalized. `MaxCloudBacklog` bounds the parsed tasks waiting for cloud work, with room for in-flight MinerU tasks. `ShardBytes` is the target based on the sum of source Parquet bytes. The final shard is flushed when the run finishes.

The manifest node selects the initial partition. Finish enrollment before enabling the pool. A fresh claim requires an untouched file and a matching unread PGMQ message. Claiming updates ownership, lease and the message together. The conditional receipt update and message archive run in one SQL statement. A stale lease cannot archive a message.

### New SCI claims

Roll out dual readers before enabling writes. Install the separate Python
environment documented in Unstructure-Serve on each parse worker. Upgrade
the cloud consumer and every finalizer, then set `SCI_STRUCTURED=1` only
on the gateway backfill submitter. Keep the run ID, normal capacity,
embedding model (`text-embedding-3-small`, 1,536 dimensions), metadata
and index names unchanged. No schema change or historical reindex is needed.

The fresh claim records `sci_profile=mineru-4.4.6/sci-v2` and
`sci_claimed_at` in the unread PGMQ message. Follow `pgmq_msg_id` to
the live or archived message across retries. Do not infer a version from
monotonic IDs or publication time. Keep archived messages for the lifetime
of any retry. The submitter sends `sci-v2-<PDF SHA256>.pdf` with the same
idempotency key. The finalizer checks the gateway status and wraps the
raw result download in the usual task envelope. Inspect `result.sci_profile`
in the compressed artifact to identify the version after queue retention.

Only marked artifacts enable structural grouping after R9. Pack retained
list lines with a 108-token target and table rows with a 240-token target.
Repeat headers or the first data row as context. Keep irregular tables
intact on fallback and apply the final token bound to every chunk.
Ordinary blocks keep short-line merging. The raw artifact retains original
text and page information. A mismatch stops publication for that task.

Disable the submitter flag to revert fresh claims. Keep both readers and
both SDKs until pending, archived retries and late syncs are accounted for.
Never reset a claim to change versions. Pinecone import remains separate.

### MinerU block validation

Keep requesting `chunk_type=true`. Ordinary prose can omit `type` or return
`null` even when the request enables types. A response containing only such
blocks must have nonblank text in every block and positive integer
`page_number` values in nondecreasing order. Pages can repeat or skip.
An explicit type must be a nonblank string. A document with at least one
explicit type keeps its existing page handling. Both paths require a
successful task, a nonempty result list and string text in every block.
Check task identity at retrieval and consumption. Preserve the original
JSON through compression and cloud ingestion, including omitted fields.

### Unified parser on 142

Set `ParserGateway=true`, `ParserNode=0`, `ParseCapacity=20` and `MaxCloudBacklog=100` for both parser commands. Owner 0 binds the receipt to the private loopback gateway on port 27750. Enrollment still uses 140, 141 or 148. Direct mode keeps its existing address and per-node limits. Use a separate SCI bearer for the gateway with parse-only, normal priority and required idempotency keys. The gateway assigns up to 10, 8 and 2 whole documents respectively, and keeps the mapping to the actual node and remote task ID.

Before enabling, check that the ledger accepts owner 0. The schema for new installations allows it. Older schemas with a three-node check require a reviewed constraint change before use. Drain direct inflight tasks before switching. Start gateway finalizers before the single submitter. Never run both submitter modes for the same run. Finalizers use leases and skip locked rows. A transport failure or a missing poll receipt keeps the gateway task or submission key. Repeated uncertain leases require investigation of the gateway and its persistent state. Keep the namespace, spool, token identity and original endpoint stable.

Fresh tasks precede due retries. A previously attempted direct task can move to the gateway only when queued without a bound MinerU ID. An outstanding unread message must match the previous owner. A prior archived submission keeps its archive. Stop the gateway submitter and drain its receipts before reverting to direct mode. Resolve any queued owner-0 retries through the gateway before retiring it.

For an isolated gateway smoke run, use a dedicated working directory with synthetic PDFs under `docs/journals`, a separate gateway client and the smoke database. Gateway smoke output is rooted at `./docs` in that directory. Run only the local parser and offline checks. Keep production artifacts and cloud write paths out of the fixture.

Use CSV columns `pdf_path,node`. Supply the original path relative to `docs/journals/`, for example `10.1016/0006-3207%252869%252990181-5.pdf`. Enrollment strips `.pdf`, URL-decodes twice, then resolves the exact DOI to `public.journals.id`. The submit worker restores the same encoded filename using the historical encoding rule. The existing `uuid,node` header also works. Enrollment is transactional per 100 rows and can resume with the same manifest before sealing. Verify each source file and its size before enrollment and use disjoint journal lists for successive batches that share an import directory. Resolve duplicate DOIs and missing journal metadata before enrollment.

Before activation, inspect the production ledger and apply the reviewed `schema.sql`. Verify the SCI PGMQ queue exists, prior SCI messages are drained, and the legacy SCI consumer is stopped before enrolling new jobs. The old worker reads the same PGMQ queue and would archive unfamiliar IDs. The new parser uses the ledger for bounded claims and archives its PGMQ entry when the MinerU task ID is durable. This release candidate does not migrate the production ledger or start either parser process. Use a service supervisor to restart a stopped cloud worker. A cloud session lock prevents two workers in the same ledger from writing the new index simultaneously.

Set `CloudConcurrency` in the cloud service only. It accepts 1 through 4.
An omitted or zero value selects one consumer. Budget two additional database
sessions for the index lock and the single shard writer. One consumer also
checks for missed notifications. Both paths take the same task lease. Each
consumer runs fulltext and vector staging concurrently and waits for both
before saving the staging receipt. Retries reuse committed fulltext and
validate existing staging objects. Only the shard writer packs staged papers
until the pool drains, when the controller flushes the sealed run.
See [rollout and rollback](../../../_docs/runbooks/development.md#sci-cloud-consumers).

Check the rendered text after merging short lines. When one table row
exceeds 8,192 tokens, split its columns together with their headers. Split
a long cell at Unicode character boundaries and repeat its header. Recount
each fragment. For embeddings, try the usual space in place of newlines.
If that exceeds the limit, retry the count with the indexed text unchanged.
Reject inputs that still exceed the limit. Each indexed chunk keeps one
vector and the batch limits remain 1,000 inputs and 300,000 tokens.

The initial read and decode have a 150-second budget. If the decoded
JSON blocks total at least 1 MiB, the total processing budget from the
start of the read is 570 seconds and the claim lasts 600 seconds. Smaller
papers keep the 150-second total budget and 180-second claim. A redelivered
notification cannot claim a paper while its database lease is active.

R9 keeps a three-second match timeout. A matcher error stops cleaning
that paper and returns a generic error to the claim handler. The worker
discards partial output and keeps other consumers running. Avoid logging
the underlying error because it can contain the entire input.

The parser publishes to the existing `journal_pickle_v1/<UUID>.json.zst` path. The cloud worker compares the MinerU task ID before claiming, and checks for eligible S3 objects even if the event is missing. A missing object, stale version, or unsynced artifact does not consume an attempt. Monitor those rows and the SQS oldest-message age. Expired final attempts are marked failed. An OpenSearch receipt and `fulltext_time` commit together. Successful fulltext writes are reused if the vector branch fails.

The per-paper vector result is saved under `processed_docs/sci-parquet-stage/<run>/`, outside the import root. On retry the worker validates the existing file against the task and reuses it. The ledger reserves a shard ID and member set before uploading to `processed_docs/pinecone/sci_v1/`. Conditional uploads preserve existing objects. Shard and task receipts commit together. At completion, the worker checks the current run's vector count against its task receipts, then checks the S3 file names and sizes against uploaded shard receipts from all backfill runs. Keep earlier shards in this directory so the manual import includes the papers from every batch. Keep stage objects through final verification and manual import. Set `embedding_time` after successful manual import and acceptance.

For the smoke test, the same binary selects `Mode=smoke` with a dedicated test prefix, index, and loopback ledger. The cloud check reused existing parser results. It did not activate the production parser, test the production database migration, or import into Pinecone. See [the operational runbook](../../../_docs/runbooks/development.md).
