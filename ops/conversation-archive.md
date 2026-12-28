# Local conversation archive

This opt-in archive runs on the same Linux machine as the proxy. It uses the
existing SQLite driver, the local filesystem and a background writer. It adds
no database server, TCP listener, remote account or subscription. The Insights
database, its viewer credentials and its retention policy are independent.

**Recording defaults to off.** Choose who may be recorded, how long to keep
content and who is allowed to read it before enabling the feature. Treat the
entire archive, including backups and metadata, as confidential.

## What is stored

A turn has a generated ID. Its ordered events distinguish the incoming client
request, the translated provider request, decoded provider response, the
content successfully written to the client, usage reports, gaps and completion.
An authenticated WebSocket can carry several turns. Provider retries keep
their own request ordinals. Distinct billed attempts use the same execution
UUIDs as the proxy's usage reporters. A retry following an encoding rejection
references the same business payload and has one usage report.

- Exact, keyed block identities let different clients in **one approved data
  domain** reuse matching content. Use separate archive directories and keys
  for different owners or retention boundaries. Never combine unrelated
  tenants just to improve compression.
- Text, tool results and decoded base64 media are separate from the surrounding
  structure. Long values use content-defined chunks. A tree of ordered
  references shares unchanged history, including suffixes after an edit.
  Repeated messages retain every occurrence. Matching text never establishes
  a parent. The lineage view distinguishes explicit, missing and ambiguous
  response links.
- The recorder joins supported stream deltas by response and output location,
  then screens the combined text for secrets. It stores each event's slice of
  the text and compresses the event structure in pages of up to 256 events.
  This includes Responses, Claude, chat reasoning and refusal, Interactions
  text and arguments, and native and wrapped Gemini candidates, including
  streamed string arguments. Grouping depends on the provider's position
  and call identifiers. It cannot detect every split across unrelated fields.
  After screening, short fields up to 32 bytes (including stream padding)
  fit in the encrypted event page. Longer text, joined deltas, attachments,
  ordinary messages and historical snapshots retain block sharing.
  Redaction markers distinguish omissions from empty text. Content replay
  preserves JSON values, array order, meaningful text whitespace and Unicode.
  JSON spacing, object member order, base64 line wrapping, HTTP framing and
  packet timing can differ.
- The archive counts every reported use even when no new content is written.
  The provider's normalized breakdown includes uncached input, cache reads and
  writes, output, reasoning, unclassified and total tokens, with quality and
  schema version. Reasoning is a subset of output when classified that way.
  Unknown usage stays NULL. Never add the reasoning subset to the total.
- This records visible data and usage from new requests. Hidden token IDs,
  private model state, provider-only history and past conversations cannot be
  reconstructed from Insights. Provider caching and archive reuse are
  independent.

The supported capture points are authenticated inference POST routes in
`sdk/api/handlers/archive.go`, Responses WebSocket turns, and JSON frames
on the direct realtime and sideband relays. The integration suite exercises
Claude Messages, Responses, compact, Chat Completions and Responses WebSockets.
Other protocols that bypass those handlers or the shared provider hooks may
have fewer views. Media sent over a separate peer connection is invisible.
Binary WebSocket frames, non-JSON payloads including multipart uploads,
over-limit views and malformed streams can produce explicit gaps. A
successful socket write does not prove the user received or read the output.

## Configuration and safe startup

Build both commands from the same revision with the repository's Go toolchain.

```sh
go build -o cli-proxy-api ./cmd/server
go build -o stand-in-archive ./cmd/stand-in-archive
./stand-in-archive help
```

Use the proxy service identity, an owner-only directory outside the checkout
and a local filesystem that supports durable file and directory synchronization.
The service account needs no administrative privileges. An encrypted volume
also protects searchable metadata, SQLite temporary files and swap. The
application encrypts content blocks, event payloads and the queue. Routing
labels, usage, timestamps, statuses, keyed IDs, block sizes and relationships
remain queryable. Restrict filesystem access to the service identity and
authorized operators. Direct filesystem or database access can bypass the CLI
audit trail.

Supply secrets through the service's protected secret-injection mechanism.
Use independent cryptographically random 32-byte keys. Do not use a real API
key as an archive key. Keep recovery copies separate from the data. Never put
keys, raw client or session identifiers, transcripts or an export in the
checkout, a shell command line, service logs, or shared documentation. Use
only archive-generated turn UUIDs or keyed digests as command arguments.

Every setting below has the prefix `STANDIN_ARCHIVE_`.

| Setting | Meaning |
| --- | --- |
| `MODE` | `off` by default. `measure` only reports aggregate counters. `record` enables local persistence. |
| `DOMAIN_KEY` | Stable 64-hex-character HMAC key for this privacy domain. |
| `KEYS` | Comma-separated `version=64-hex-character-key` entries. Positive integer versions, highest version writes. Keep prior keys until rotation and backup checks finish. |
| `CLIENTS` | Required comma-separated client fingerprints. Unlisted or unauthenticated callers are excluded. |
| `EXCLUDE_SESSIONS` | Optional comma-separated fingerprints of normalized session identities. Excludes matching sessions and parent or root identities recognized by the extractor. |
| `PAUSE_FILE` | Required absolute path. If the file exists or cannot be checked, new turns are skipped. |
| `DIR` | Required absolute path for recording and administration. Use one dedicated directory per instance. |
| `STREAM_POLICY` | Recording requires explicit `buffered` acceptance. See the failure policy below. |
| `MIGRATE_ON_START` | Off by default. For an approved one-time upgrade only, set to `1` on one start after draining and backing up. See the queued upgrade below. |
| `BODY_MIB` | 16 by default. Per-view budget, from 1 to 32 MiB. |
| `BUFFER_MIB` | 128 by default. Shared stream and construction budget. Must be at least twice the body limit. Additional heap is used by the proxy, bounded caches, codec, SQLite and writer. |
| `CACHE_MIB` | SQLite page cache target, 16 by default. Range 2 to 1024 MiB. Increase only after measuring I/O and memory pressure. |
| `SPOOL_MIB` | 1024 by default. Local queue budget, minimum 64 MiB, including room for recovery. |
| `MAX_MIB` | 32768 by default. Archive directory high-water mark. Use a filesystem quota for a hard storage boundary. |
| `MIN_FREE_MIB` | 20480 by default. Keep this much space available for the OS, other services and maintenance. Minimum 1024 MiB. |

1. With keys injected, use `stand-in-archive fingerprint client` or
   `stand-in-archive fingerprint session`. Pipe one exact authenticated
   principal or normalized session ID to standard input from an approved
   secret source. Only the resulting digest goes into the selector list.
2. Start with `MODE=measure` and an allowlisted synthetic client. No archive
   directory is required. Every minute the process reports cumulative traffic,
   token usage, omissions, redactions, estimated unique text and media bytes,
   and estimated pack size. Look for `operation="conversation_archive"` in
   the service log. Counters reset on process restart. The bounded cache
   can count evicted data again. Measure actual disk growth in a pilot.
3. After approval, set `DIR` and run `stand-in-archive init` as the service
   identity. It creates `archive.sqlite3` and binds `packs/` to that database.
   Use mode 0700 for directories and 0600 for files on Linux. A wrong domain,
   missing keys, mismatched packs or a second writer must be investigated.
4. Configure the enrolled proxy with `MODE=record` and
   `STREAM_POLICY=buffered`. The next approved start creates the encrypted
   `spool/` and starts a single in-process writer. No second service is needed.
   Check `stand-in-archive stats`, observed latency, available disk and memory,
   and reconcile execution IDs and token totals against Insights.
5. A client can set the `X-Standin-Private` request header or supply it during
   WebSocket upgrade to opt out. A socket remains excluded after an excluded
   turn. Reconnect for a new session. The pause switch affects new turns.
   Existing turns can finish. Use `MODE=off` on the next approved start to
   disable the recorder entirely. Preserve the spool.

No HTTP authentication headers, cookies or management traffic are selected
as input. Screening removes recognized sensitive fields, credential patterns
and signed URLs before durable storage. Detectors cannot recognize every
secret in arbitrary prompts, attachments or tool data. Use the private
header for sensitive work. Keep full diagnostic request logging disabled.

## Durability, pressure and recovery

The local journal consists of rotating segments with checksums, sequence
numbers and authenticated encryption. The queue reserves completion space
and keeps an encrypted checkpoint of acknowledged blocks and open turns.
A request may reference earlier journal data. A provider dispatch flushes
the preceding input records together. The completion record flushes the
response views and accounting together. Overlapping turns may share a flush.
The reader only consumes a durable prefix. The worker writes new frames to
append-only pack files, syncs them and commits references and per-turn
sequence numbers in a SQLite transaction with WAL and full synchronization.
Only then may the journal reclaim a segment. A lost acknowledgment replays
the same event IDs without adding a second billed execution.

**Buffered streaming has a crash window.** While a response is in flight the
recorder holds bounded data in memory to screen text across fragment
boundaries. The proxy may already have delivered output when a crash occurs.
Unflushed output or usage can be lost. On recovery the recorder marks known
unfinished turns interrupted. This is not a guarantee of per-token durability.
The last successful write count describes bytes accepted by the local writer.
For an incomplete JSON event, the last complete events are replayable and a
gap records the omission. The recorder never falls back to plaintext logging.

**Proxy traffic continues when the archive fills up.** The directory limit,
free-space reserve, journal budget, SQLite full errors and filesystem space
or quota errors suspend capture. HTTP and socket traffic continue, including
provider retries and responses already in flight. The recorder tries to save
usage and an interrupted marker for a partially recorded turn. Skipped content
cannot be backfilled from Insights. No automatic expiry or deletion runs.

The worker retains uncommitted batches and retries with backoff up to one
minute, even when a disk guard blocked startup with an empty queue. Recording
resumes for new requests when the guard clears and the writer can commit.
A socket that skipped admission stays excluded until reconnect because later
frames can refer to private state. Keep the manual pause in place if capture
must remain disabled after freeing space.

Check the minute reports for `archive_blocked`, `journal_broken`, queue bytes,
pending records, active turns, gaps and redactions. The cumulative counters
`archive_skipped` and `archive_interrupted` count admissions bypassed for
capacity and started turns that lost data to capacity, respectively. They
reset on restart. A suppressed socket can carry further uncounted turns.
Do not use these counters as a complete list of missing conversations.

If a physical write or sync fails on the journal, the recorder stops appending
to protect its last valid prefix. If there is no room to open storage at
startup, the proxy logs the condition and starts without a recorder. In
either case, recover space, then restart the proxy and verify recording.
Missing keys, lock conflicts, corruption and unrelated I/O errors still
require investigation and can prevent startup or interrupt requests. Never
truncate or remove the queue manually. Recovery trims only an incomplete
final write.

Keep space for journal segments, SQLite WAL, backups and pack rewrites.
Directory size is sampled. The free-space check runs on admission and before
committing data. Keep both guards well below physical capacity because a
full shared filesystem can affect the OS, Insights and other proxy functions.
Raise the configured directory threshold only with sufficient disk headroom.

## Local administration

Run commands under the service identity with the same directory and keys.
The CLI emits safe errors and writes JSONL exports to standard output. Pipe
authorized exports directly into protected storage. Each export is audited.
Check the exit status before using the output. A failed or interrupted
export can leave partial results. Stats and exports read a consistent SQLite
snapshot while the writer continues to commit. A long-running reader can
delay WAL reclamation, so monitor free space during large reads.
Use read-only access to the local SQLite metadata only for authorized reporting.
The `archive_turns.id` column is the turn UUID. Join `archive_executions`
using the integer `turn_id`. Use `archive_lineage` with the turn UUID to
look up an explicit response parent or identify missing or ambiguous ancestry.
Timestamps ending in `_us` are Unix microseconds.

| Command | Effect |
| --- | --- |
| `stats` | Reports aggregate counts, unknown usage, tokens, database bytes, live pack bytes, directory bytes and remaining free space. |
| `recent` | Lists the latest 50 turn UUIDs with time, keyed session, route, transport, outcome and gap count. |
| `export TURN_UUID` | Replays the selected turn in order after verifying identities and authenticated frames. |
| `drain` | With the recorder stopped, recovers open turns and commits the remaining queue. |
| `verify` | Checks SQLite structure, ordering, event authentication, graph edges, pack digests and frame authentication. |
| `migrate` | Upgrades the pack index from schema 1 to 2 in one offline transaction. See the backup and rollback steps below. |
| `import-t3` | Imports one regular historical thread per line from standard input under the offline writer lock. |
| `check-t3` | Replays and checks historical snapshots against the same input, returning only aggregate counts. |
| `delete SESSION_DIGEST` | Deletes matching turn metadata and records deletion markers atomically. |
| `delete-turn TURN_UUID` | Removes one turn, including a turn without a session ID. |
| `expire RFC3339` | Deletes turns started strictly before the specified timestamp. |
| `tombstones` | Writes deleted turn UUIDs to standard output. Protect this journal independently of backups. |
| `restore-deletions` | Reads the deletion journal from standard input and removes matching restored turns. |
| `compact` | Invalidates the drained queue's deduplication hints, verifies data, drops unreachable blocks and rewrites affected or old-key packs. |

Stop recording and run `drain` before migration, verification, deletion, restoration
or compaction. Those operations lock the spool. Stop the recorder even if
the pause file exists. A paused recorder can still have work in progress.
Deletion breaks the turn's references immediately. Other authorized turns can
still independently contain the same content, including earlier context.
Compaction preserves those references. Unreferenced pack files older than
24 hours are eligible for removal on a compaction pass. Allow extra space
for rewrites and run another pass when necessary. SQLite can reuse freed
pages. Deleting a turn does not shrink every file immediately.

**Rotation.** Stop, drain and take a consistent backup. Add a higher key
version while retaining every old version, run `compact` and `verify`, then
check a replay using only the new key. The stable domain key must remain
unchanged. Retain historical keys for protected backups that still require
them. Restore old data only into a separate, restricted directory.

**Backup and restore.** After an approved stop, drain and verify. With all
archive processes closed, take a consistent copy of the complete directory,
including hidden files, SQLite sidecars, packs and the spool checkpoint.
Keep an encrypted backup in an existing separate failure domain. A second
directory on the same VM does not protect against VM loss. Keep the latest
deletion journal separately. To restore, use an empty private directory and
the matching keyring. Apply `restore-deletions` before allowing reads. Run
`compact`, `verify` and authorized sample replays. Never mix a newer spool
with an older database or a directory from a different archive.

## Reports and queries from ProArt

Use [Get-ArchiveReport.ps1](Get-ArchiveReport.ps1) from a PowerShell 7.2+
terminal at the stand-in root. It checks the Luna SSH host, operator and
service settings and runs [archive_report.py](archive_report.py) over stdin
as the service account. No credentials from the archive, new service, Python
installation on the workstation or listener are needed. Both SQLite layouts
are supported. Only aggregate data returns. Reports contain operational
metadata and should be kept private, outside the repo.

```powershell
# The last 24 hours. Use the returned object from other scripts too.
$r = ./ops/Get-ArchiveReport.ps1 -By Model -ReuseSample 100
$r.turns
$r.coverage
$r.rows | Sort-Object total_tokens -Descending |
    Format-Table bucket_name, executions, total_tokens, cache_read_pct, p95_ttft_ms, failure_pct
$r.reuse
$r.storage

# Is usage concentrated in long sessions? Which prompt sizes have high latency?
(./ops/Get-ArchiveReport.ps1 -By SessionSize).rows |
    Format-Table bucket_name, known_sessions, turns_with_execution, total_tokens
(./ops/Get-ArchiveReport.ps1 -By InputSize).rows |
    Format-Table bucket_name, executions, cache_read_pct, ttft_samples, p95_ttft_ms

# Fixed start inclusive and end exclusive. Include UTC offsets.
$hours = ./ops/Get-ArchiveReport.ps1 -By Hour -From '2026-12-27T14:00:00+01:00' -Until '2026-12-27T20:00:00+01:00'
$hours.rows | Where-Object { $_.failures -gt 0 -or $_.matched -ne $_.executions }
$hours.rows | Export-Csv (Join-Path $env:TEMP 'stand-in-hourly.csv') -NoTypeInformation

# Save a self-contained interactive chart, or feed JSON into a reporting tool.
./ops/Get-ArchiveReport.ps1 -By Day -Days 7 -Html |
    Set-Content (Join-Path $env:TEMP 'stand-in-week.html') -Encoding utf8
./ops/Get-ArchiveReport.ps1 -By All -Days 7 -Json

# Compare provider caching to archive sharing, and monitor new tiny blocks.
$baseline = (./ops/Get-ArchiveReport.ps1 -ArchiveOnly).storage.last_block
# Run after more traffic. A block number is a local watermark, not a date.
(./ops/Get-ArchiveReport.ps1 -By Provider -AfterBlock $baseline -ReuseSample 200).storage

# Historical snapshots grouped by creation month. No billing or Insights join.
(./ops/Get-ArchiveReport.ps1 -History).rows
```

Choose `-By Model`, `Provider`, `Transport`, `Outcome`, `SessionSize`,
`InputSize`, `Day`, `Hour` or `All`. Use `-ArchiveOnly` to skip Insights.
Time groups use Europe/Oslo,
with offsets for repeated hours. Empty periods have no rows. The default
live interval is a rolling day. Use up to 31 days per call. Historical
reports default to all imported threads. For regular use select completed
intervals and allow a few minutes for the two asynchronous writers to settle.

- **Workload.** A turn is one client interaction, including cancellations.
  Count known sessions independently. A session may span intervals and some
  requests lack a session. Turns use start time. Executions use provider
  request time. A turn may have zero or multiple executions and cross an
  interval boundary. Do not sum per-hour distinct sessions or average rates.
  Use `-By All` for the weighted total or the overall percentile.
  Session size counts distinct turns with at least one execution in the
  selected interval. Retries do not lengthen the session. Sessionless
  attempts have their own group. Input size groups attempts by reported
  input tokens, including cache reads. The upper limits for the first
  three groups are 8,000, 32,000 and 128,000 tokens, inclusive.
- **Usage.** Sum reported totals once per execution. Reasoning is already
  included in output for providers that report it as a subset. Unknown usage
  counts separately. An all-unknown group has null tokens. Cache percentage
  is cache-read input divided by input, independent of archive deduplication.
  Check the unknown and incomplete counts alongside totals.
- **Coverage.** Compare `$r.coverage` for settled live windows. It counts
  unique matches between archive execution UUIDs and Insights request IDs,
  `archive_only` executions and `insights_only` requests with IDs. It lists
  Insights rows without IDs separately. When an execution matches several
  requests, `ambiguous` counts that execution once and `ambiguous_requests`
  counts all its matches. The two token totals cover each store's full
  window. Check unknown usage and per-match `token_mismatches` too. A
  difference can reflect exclusions, the start of recording, writer lag or
  different retention. Insights also [skips generation-disabled
  requests](../internal/insights/recorder.go), including WebSocket warm-ups
  with `generate: false`. The archive can still record their reported usage.
  A small token count alone cannot identify a warm-up. Keep the original
  totals and investigate unexpected differences through audited replay.
  Use turn gap counts to check content omissions even
  if all usage matches. Coverage is omitted for history and `-ArchiveOnly`.
- **Reliability and cost.** Failed or truncated attempts contribute to
  failure rates. Only unique matches contribute latency and estimated USD.
  Check `matched` and `priced` before using estimates. Prices are
  modeled equivalents and may differ from subscription charges. P95 uses
  positive durations for completed attempts, with streaming only for
  first-token measurements. Small samples are unstable.
- **Storage.** File bytes are a current whole-directory sample, independent
  of the report interval. Journal and WAL sizes fluctuate. Compare snapshots
  across representative days. `-AfterBlock 0` scans all blocks. Prefer a
  recent watermark to count newly stored text leaves up to 32 bytes. Reset
  it after compaction or restoration because row IDs may be reused.
  `-ReuseSample 1..500` follows recent incoming request roots through
  `archive_edges`. Each distinct text leaf counts once per sampled input.
  Reuse is one minus distinct divided by referenced text bytes. This excludes
  inline fields, response bodies, attachments, encryption and index costs.
  The sample depends on the mix of clients and sessions.
- **Boundaries.** The reader opens databases with `mode=ro` and
  `query_only`, uses bounded caches, and stops expensive queries. Narrow
  the window or sample if a report hits its time, graph or memory limit.
  No raw requests, session IDs or transcripts are returned. The existing
  Insights SQL console remains limited to its own database. For topic,
  tool or quality analysis, select an authorized set of turns privately,
  use audited `export` inside a protected process, count only the intended
  view, and keep only approved aggregates. Avoid counting earlier messages
  each time a client resends a history. No persistent plaintext search
  index or automatic external summarization is enabled.

For custom analysis on an authorized read-only SQLite connection, bind
`:start` and `:end` as UTC microseconds. This query shows how many turns had
multiple executions and the associated reported tokens by transport. It
attributes attempts to their turn's start time, including later retries.

```sql
WITH per_turn AS (
  SELECT t.turn_id, t.transport, count(e.execution_id) AS attempts,
         sum(e.total_tokens) AS tokens
  FROM archive_turns t LEFT JOIN archive_executions e USING(turn_id)
  WHERE t.started_us >= :start AND t.started_us < :end AND t.transport <> 'import'
  GROUP BY t.turn_id
)
SELECT transport, count(*) AS turns, count(*) FILTER (WHERE attempts > 1) AS multiple,
       sum(tokens) FILTER (WHERE attempts > 1) AS tokens_on_multiple
FROM per_turn GROUP BY transport;
```

Run `python -B ops/test_archive_report.py` against synthetic databases.

## Upgrading the pack index

New stores use SQL schema 2. The proxy and admin CLI read and write schema 1
until an explicit upgrade. Neither a restart nor another `init` converts an
existing store. The schema version is separate from the authenticated content
format. Each block and its location index now store a small integer. The
`archive_packs` table maps that integer to the existing UUID filename.
Block IDs, encryption, references, import identities and packs stay unchanged.
Stream packing benefits new recordings only. Migration does not repack old
events or remove previously stored fields.

1. Schedule an approved maintenance interval. Stop the writer and close other
   readers. Run `drain`, check for no open turns, then take and verify the
   complete offline backup described above. Keep both previous executables.
   Verify the archive with the matching keys. Allow extra disk space for the
   backup, temporary files, index, WAL and any subsequent vacuum. The command
   checks for twice the database size plus 16 MiB of headroom in addition to
   the configured reserve.
2. Run `stand-in-archive migrate` from the new release with the same directory
   and keys. The command uses the bundled SQLite, holds the journal lock and
   rejects undrained work. It checks integrity and foreign keys before and
   after, compares every block's mapped filename, and audits the conversion.
   Rerunning against schema 2 is a no-op.
3. SQLite reuses free pages. To reclaim physical space immediately, with the
   writer still stopped and enough room for a second database and WAL, run
   SQLite `VACUUM` on this database as its owner. This is a separate operation
   after commit. Recheck `SELECT version FROM archive_state`, run `verify`,
   compare counts, token totals and pack bytes to the backup, and check a
   protected audited replay. Start the matching proxy and verify recording.
4. If interrupted, check the committed schema before restarting. Before new
   traffic, restore the complete drained backup with the old binaries if
   needed. The previous schema-1-only proxy cannot open schema 2. After any
   new traffic preserve the newer store and spool together and use a
   schema-2-compatible release for recovery. Restoring the old snapshot
   alone would lose those turns. Never mix the live and historical stores.

**Queued upgrade for a busy proxy.** An alternative to keeping the entire
proxy stopped during lengthy verification is to perform the same migration
in the single database worker. Rehearse on an isolated copy first. Schedule
a quiet stop, drain the old writer, check for no open turns and make a
verified complete offline backup. Have a fallback binary that accepts both
schemas. Budget at least three database sizes plus the journal limit and
64 MiB of extra headroom. Estimate journal growth from differences in
`journal_written_bytes` across the expected maintenance interval.

For this path start the new proxy once with
`STANDIN_ARCHIVE_MIGRATE_ON_START=1`. Remove the temporary setting for
future starts. Only schema 1 with no pending journal work is eligible.
The writer verifies the source, migrates, vacuums, requests a SQLite
checkpoint and verifies the result before delivering new records.
An open reader can delay the checkpoint. A busy checkpoint leaves usable
WAL space that still counts against the directory limit. Check the actual
directory and WAL sizes after migration. Never remove the SQLite sidecars
or encrypted queue files manually. Do not run other maintenance or long
reports concurrently. New traffic can append to the same bounded encrypted
journal during these steps. Reports lag until the worker catches up. If the
journal fills, the normal capacity policy allows traffic to continue and
recordings can be missed.

Monitor `migration_step`, `archive_schema`, queue bytes, skips, gaps and
service health. Require a successful verification message and a drained
queue. Compare the earlier counts and replay on the new schema. If a step
fails, the worker attempts normal delivery using the last committed layout.
If interrupted, preserve both the database and current journal. Start a
dual-layout binary without the temporary setting and check the schema and
recovery before scheduling further maintenance. A failed vacuum can leave
schema 2 committed with reusable free pages.

## Importing regular T3 Code conversations

The offline CLI can seed a separate archive while the proxy stays off or
in measurement mode. The approved input consists of visible user and
assistant messages, including inherited messages and archived threads.
The importer accepts empty threads. It excludes provider subagent threads,
raw activity, system instructions, commands and separate attachment files.
It cannot recover provider-only context or billed tokens. Imports never
insert executions or update Insights.

Use the authenticated T3 list and read tools with the adapter in
[`t3-history.mjs`](t3-history.mjs). Supply callbacks that return each
tool's structured result. Use the actual installation identity, including
for the local machine. Omit the remote routing argument on local calls
when the host requires it. An example for an authorized source follows.

```js
import { listT3Threads, readT3Thread } from "./ops/t3-history.mjs";

for (const { threadId } of await listT3Threads(list, environmentId)) {
  const snapshot = await readT3Thread(read, environmentId, label, threadId);
  await writeProtectedLine(JSON.stringify(snapshot) + "\n");
}
```

Here `writeProtectedLine` is the caller's private pipe to the importer.
Honor backpressure and check both processes' exit status. Never print the
stream to a terminal. For a restartable batch, only stage authenticated
ciphertext in restricted temporary storage. Use the same snapshots for
verification, then dispose of temporary copies and transport keys.
Inventory active and archived threads again after a long run to catch
new or changed threads. Newest-page reads bound a snapshot of active work.

Each UTF-8 JSONL line is one version 1 thread, under 32 MiB. It includes
source environment, thread, project and fork identifiers, title, timestamps,
archive flag, message count and ordered messages. Each message carries
its source item ID, position, type, timestamp and text. Include available
message and run references, visibility, source thread and requested and
executed models. Only the recent runs exposed by T3 have run-level model
metadata. Reassemble truncated text using the item cursor. The adapter
uses `earlierPosition` to read older pages, including when `hasMore` is
false. An interrupted or malformed thread cannot replace prior history.

With the recorder stopped for the target directory, run `init` once, then
feed the private stream into `import-t3`. Run `check-t3` with the same
input to authenticate and reconstruct every snapshot, compare message
text and order, and check omissions. Follow with `verify` and `stats`.
Check all aggregate counts against the source inventory. Every completed
line is a separate transaction. Rerunning unchanged input leaves content
and counts unchanged. An updated snapshot may extend the previous message
sequence. A shorter or conflicting transcript is rejected. A deletion
tombstone prevents reinsertion.

Each source thread occupies one archive turn with transport `import`,
route `t3/history`, state `imported` and a `t3_thread` event followed by
`finish`. The source environment and thread determine the stable keyed
session and turn ID. Explicit parents use the same session namespace.
The usual `export`, `delete`, `compact` and key recovery procedures apply.
Content is shared by exact block identity. Message occurrences and their
positions remain distinct. The same secret screening as live traffic
applies, including replacement of an entire string when it matches.
Use an import-aware admin binary for this archive.

On the operator workstation [`Invoke-Archive.ps1`](Invoke-Archive.ps1)
runs the Luna CLI over SSH, using the two named archive entries in
LocalSecrets. It accepts a binary `-InputStream` or redirected stdin
for `import-t3` and `check-t3`. The launcher is for the initial version
1 keyring. Update it before rotating keys. The hub has no need for these
credentials during a historical import.

Run `node --test ops/t3-history.test.mjs` and
`go test -count=1 -run '^TestT3' ./internal/archive` with synthetic data.

## Reproducible synthetic tests

No live traffic, provider keys or external database are needed. Tests use
temporary directories and generated content. From the repository root run

```sh
go test -count=1 -v -run 'TestStorageReplay|TestStreamPagesAndOmissions' ./internal/archive
go test -count=1 -v -run 'Test.*(Full|Capacity|ArchiveRealHandlers)' ./internal/archive
go test -race -count=1 ./internal/archive
STANDIN_ARCHIVE_LOAD=1 go test -count=1 -v -run 'TestStoreCapacity|TestOfferedLoad|TestJournalLatency' ./internal/archive
STANDIN_ARCHIVE_SCALE=1 go test -count=1 -timeout 15m -v -run '^TestBillionTokenAccounting$' ./internal/archive
```

The replay fixture contains 512 messages in about 949 KB of JSON. Repeating
the history adds zero new content blocks. In the fixture an append, an
earlier edit and a fork each add less than 8 KiB of encrypted block payloads.
This excludes 36-byte pack headers, SQLite, journal and backup costs.
The capacity test measures these layers separately for 320 synthetic
turns. The paced test offers 30 turns per second with changed tails and an
active writer. Its first-byte measurements cover the local capture code and
a synthetic response, without network or model latency. Run on representative
storage before sizing retention. Measure real daily growth with an approved
pilot. Provider cache ratios alone cannot predict disk usage.

The optional scale test replays 5,000 synthetic 4 MB requests with the same
long history, a changing tail and 128 response deltas per turn. It checks
4,900,720,000 simulated provider tokens against the in-process counters,
the execution table and the CLI statistics. It also verifies the graph and
exports the final turn. This intentionally high-reuse workload exercises
64-bit accounting. It cannot predict storage for unrelated prompts or media.
