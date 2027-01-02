# Storage Rules

Read this file before changing SQLite, PostgreSQL, CockroachDB, ClickHouse,
archive resync, or storage queries.

## Archive Packages

`internal/db` is the core of the SQLite archive: connections, schema and
migrations, session writes, and the helpers that several areas share. Every
other query lives in an area package below it, so an edit to one area does not
rebuild the core and its tests.

| Package          | Holds                                                        |
| ---------------- | ------------------------------------------------------------ |
| `usagedb`        | Token usage, cost, pricing, and the usage cache              |
| `analyticsdb`    | Activity reports, dashboards, trends, tools, and skills      |
| `exportdb`       | Session and daily reporting exports                          |
| `searchdb`       | Transcript, tool output, and session name search             |
| `listingdb`      | The session list and sidebar: filters, sorting, and paging   |
| `sourcedb`       | Source files of sessions, their freshness, and skipped files |
| `projectdb`      | Worktree mappings, project identities, and assignments       |
| `conversationdb` | The conversation change stream and its pruning               |
| `recalldb`       | Recall entries, evidence, and extraction progress            |
| `annotationdb`   | Pins, stars, insights, secret findings, and commit links     |
| `artifactdb`     | Artifact publication, import, and checkpoints                |
| `frictiondb`     | Friction findings, digests, and diagnostics                  |
| `rebuilddb`      | Copies into a rebuilt archive, compaction, and image upkeep  |

- `archivedb.DB` embeds the core and every area. Call `archivedb.Wrap` once per
  open archive, because `usagedb`, `analyticsdb`, and `searchdb` keep results
  in memory. An area registers for reopens and closes through `db.Follow`.
- The core never imports an area. An area may use another one: `analyticsdb`
  builds on `usagedb`, and `exportdb` on `analyticsdb`.
- Code that changes rows in the same transaction as a session write stays in the
  core, even when an area reads those rows.
- Tests of the core and of an area open archives with `internal/db/coretest`.
  Package `db` cannot import it, so a core test that needs it belongs in
  package `db_test`. Tests that need the whole archive or the sync engine
  belong in `internal/archivedb`. `internal/dbtest` serves packages above it.

## SQLite Archive

SQLite is the persistent archive. Never delete, drop, truncate, or recreate it
to handle a data-version change.

Use non-destructive schema migrations such as `ALTER TABLE` and `UPDATE`.

Dashboard analytics and report scans, change stream reads, and other
multi-second scans over message or usage rows use the bulk lane. Page-level
reads such as session lists, stats, project lists, and sidebar reads stay
outside it, as do reads scoped to one session. Usage updates of at most 64
sessions and counts over at most 65 plan rows also stay outside the lane.
The lane uses `AcquireBulkRead`
and allows at most three reader connections. Each holder uses one reader
connection at a time. Validate input before acquiring a permit. Release it
before waiting for another bulk reader or doing host git/GitHub lookups.

`DB.Search`, archive-wide FTS content searches, and the word lookup in
archive-wide hybrid searches share three FTS slots. Archive-wide substring,
terms, and regex content scans share a separate lane capped at three concurrent
scans. When all three bulk slots are busy, Recent Edits, Recent Reads, and
Activity share one extra slot. Filling missing usage still requires a bulk slot.
The pool allows 28 connections, including 16 for read-ahead and two for quick
reads.

The archive writer and its serving reader pool cache up to 64 prepared SQL
statements per connection. This avoids compiling repeated import, project
attribution, session, and transcript queries. The cache stays in memory and
closes with its connection. The serving pool keeps at most 12 idle connections.
Cold read-only opens and standalone schema probes use their existing uncached
connections.

Reconciliation spools, Codex staging databases, and temporary parser indexes for
discovery and reconciliation also cache up to 64 prepared statements per
connection. Parser indexes use one connection. Writable vector indexes and
raw-sync checkpoints use the same limit with the cgo driver; the modernc driver
keeps its existing configuration. Checkpoint caching applies to writable opens.
These caches close with their connections and do not change the stored data.

The signature replay store caches up to 64 prepared statements on its single
writable connection. Its read-only identity probe uses an uncached connection.
Replay admission keeps its immediate transactions, rollback journal, and EXTRA
synchronous setting.

Package `db` turns off SQLite's memory statistics for the whole process when it
initializes, because SQLite guards those counters with one mutex that every
allocation on every connection takes. `sqlite3_memory_used`, `sqlite3_status`
memory counters, and `PRAGMA soft_heap_limit` or `hard_heap_limit` therefore do
nothing in a process that imports it. Do not open SQLite from a package `init`;
the setting must be applied before SQLite initializes.

A sole writer can snapshot freshness for digest-capable providers. The daemon
queries live state during startup because watchers can write between files.

A parser upgrade normally requires a full resync. A parser change that needs a
full resync must build a fresh database, sync source files, copy orphaned
sessions from the old database, and swap the files atomically. Preserve sessions
even when their source files no longer exist. Schema repairs also require a full
resync. Archive-only archives use the preservation rebuild, which does not read
source files on the receiving host.

Full parser, schema-repair, and archive-only preservation rebuilds serve the old
archive while writes receive a retryable HTTP 503. Scoped upgrades serve saved
rows while the affected providers reparse. A failed or unlaunchable startup
rebuild keeps serving with writes allowed and retries on the archive audit
cadence. Startup uses no in-process fallback.

The parsed-output digest records each provider and corpus input under
`internal/parser/testdata/data-version-output-digests`. If output changes for a
recorded input, take a new data version and record its digest with `bump` set to
true. Keep records already on main. For a new input, append its first digest at
the current version using output from the current main parser, and leave `bump`
unset. This also applies when the input accompanies a parser change. A new
provider can append its first digest at the current version. If records
conflict, keep the record from main, remove your unmerged conflicting record,
and take the next version.

The digest covers only inputs in `internal/parser/testdata/data-version-corpus`.
Parser behavior outside that corpus is unguarded. Add a representative input for
each new stored-output behavior.

A parser upgrade can instead reparse only the affected providers in place.
Declare it in `DataVersionScopes` in `internal/db/data_version_scope.go`:

- Declare a version only when the reparse keeps source and session identities.
  Add a regression test that proves it.
- List every provider whose stored output changes, including each provider that
  shares the changed parser. A provider left out keeps stale output marked as
  current.
- To reparse only some sessions, add a SQL condition over stored rows to
  `DataVersionSessionScopes`. Add a regression test proving sessions outside
  the condition cannot change. Reserve an empty data version before each new
  transcript check so sync can distinguish unchecked sessions from retries.
- A version that lists Claude or Codex needs such a condition. These two usually
  hold most of an archive, so without one, installing the update rereads
  nearly every transcript. If any of their sessions can change, leave the
  condition out and give the reason in the pull request description. Reviewers
  ask for one or the other.
- Use `TranscriptContains(text)` only when the text must appear in the session's
  own transcript file. Sources the scanner cannot cover remain eligible for
  reparse. Codex transcripts naming a parent remain eligible because their
  output can depend on the parent file. Codex sessions also stay eligible when
  title or run-label sidecars exist. Use a provider-wide scope when a bump
  changes titles or labels, including labels derived from source paths. The
  text matches raw bytes: use plain ASCII without JSON escape characters, and
  test encoded forms the provider may write.
- Declare only versions from 131. Released binaries treated earlier versions as
  full rebuilds, and their retry rows cannot be told apart from complete rows.
  `TestValidateDataVersionScopes` enforces these limits.

A writable open stamps sessions from unaffected agents and checks members of
shared databases. Sync checks individual transcripts as it reaches them and
stamps unaffected sessions without reparsing them. The version immediately below
the current one marks failed writes for retry.

Keep `scoped_upgrade_from` in `stats` after a full sync and across restarts.
When a disabled provider returns, sync can still check its sessions without
reparsing unaffected ones. A later data version replaces the starting point, so
sync rereads sessions the earlier pass hadn't reached.

Provider-wide scopes delete their providers' skip and failure cache entries. A
session condition deletes skip entries for sources holding stale sessions and
retries failed sources. Skipped files with no stored session remain skipped; use
a provider-wide scope when a parser change can create a session from one. Rows
already below the archive version are retry markers and also stay stale.
Unchecked sessions whose sources are gone keep their old parser version, except
that full sync corrects Claude output totals below version 290 from saved
messages and marks sessions that still need other parser changes for retry.
Session conditions apply to local sources; attached archive targets and remote
mirror imports continue to reparse affected providers in full.

During a scoped upgrade, a full sync refreshes recent affected sources first and
notifies open views after each committed batch.

The open also sets the `scoped_upgrade_pending` key in the `stats` table. While
that key is set, startup runs its initial sync and direct exports and offline
reports can read saved rows and warn that those rows may be stale. Before
reparsing affected sessions in place, the daemon finishes any pending
visible-text backfill on an active conversation export index. A full,
authoritative sync pass deletes the key, even when individual sources failed to
parse. Incremental passes, aborted passes, and passes with provider failures or
deferred sources leave it in place. Writable servers keep serving saved rows
while affected sources reparse and mark archive-data API responses with
`X-Agentsview-Archive-Stale: true`. This header warns that some rows may be old;
it does not set `archive_stale` or request a full rebuild. `/sync/status`
reports the durable marker as `upgrade_pending` and the live writer barrier
separately as `writes_paused`. During a scoped startup upgrade, the daemon keeps
the writer open for live changes. Manual sync and the daily audit can retry once
the first attempt finishes. Writes that reach a closed writer receive HTTP 503
with `Retry-After: 5`.

The replacement archive's writer raises `wal_autocheckpoint` to 128 MiB of pages
for the bulk load. The daemon's first import raises the live writer to the same
size and its page cache to 64 MiB until the import ends; otherwise the live
writer keeps SQLite's 1,000-page default. The threshold only triggers a passive
checkpoint after a commit, so a large transaction or a pinned reader can push
the WAL past it (249 MiB was observed). Before closing the replacement, the
build runs a checked truncate checkpoint. The swap installs only the main file,
so a failed checkpoint or close aborts it.

Codex forks keep accepting available messages when their replay parent is
unavailable. Each full fork write records parent turn membership and per-message
source origins in `codex_fork_state`, in the same transaction as the transcript
and usage. Rebuilds copy this provenance with retained orphan sessions. Forks
use full parses so optional parser checkpoints cannot leave provenance behind.

A fork whose parent was read previously uses that saved evidence to remove the
inherited prefix and keep child usage accurate. Without that evidence, the
fallback transcript stays visible and may include copied parent messages. Sync
warns about this uncertainty and withholds unverified token usage. The original
token metadata stays in local provenance for later reconciliation. Saved
messages and tool results absent from a shortened source remain archived.
Retained historical usage events also survive.

Reconciliation matches storage-normalized message content and consumes each
occurrence once, including when a TraeX record emits several messages. Restored
tool results obey the current category and archive-content policies. Retained
messages keep their activity bounds and supply the child preview; retained usage
events follow the final child identity and message ordinals. Restored metadata
continues to survive full parses until it returns in the source itself. Codex
forks with archived tool calls use staging even when the source shrinks below
the size threshold. They load message and call metadata separately, then
reconcile and spool result bodies one archived message at a time. Restored
source events keep their order around shared events. Raw summary participation
remains distinct from sanitized text, so a cleared result cannot revive older
output. Spawn links also survive when their output records disappear.
Summary-only saved results keep their text and lengths when the source still
contains the call but omits its output. Blocked results retain their permitted
length metadata across repeated staged writes, including imported events whose
raw summary participation is unknown. Local provenance records imported events
observed contributing readable text, so an update from one agent retains other
agents' length contributions. Each hint includes its archived event position,
agent, source, status, timestamp, and length. Artifact message replacements
clear these hints in the same transaction, since even unchanged event metadata
cannot prove that replacement content contributes. Other fork provenance
survives. Raw nullable metadata stays unchanged. Blank unknown content
establishes no participation. Archived calls without provider IDs use occurrence
keys to publish their staged summaries, events, findings, and failure signals.
Archive copies retain existing raw result digests and participation flags;
absent fields remain unknown. Returning native output can therefore match its
saved event after a preservation rebuild.

Each saved message keeps its original ordered turn-context prefix, including
turns that emitted no message. Prefixes share storage across snapshots and only
referenced prefixes survive a write. Replay classification uses that source
evidence rather than merged archive order. Pre-turn replay leaves the transcript
and preview when the parent returns. Known source occurrences claim their
matches before legacy rows. A matching shortened snapshot keeps the saved
context when it contains every incoming turn in order; changed contexts use the
current source. Retained context evidence keeps history preservation enabled
across resolved refreshes until the source supplies it again. One reconciliation
shares context-containment results for common prefixes. Content matches also
preserve whether a record appeared before or inside a turn. A missing turn ID
alone cannot identify pre-turn replay as an idless child. Saved prefixes claim
matching content before less specific occurrence matches, so identical idless
parent and child messages keep their separate usage. A returning longer prefix
must keep the nearest named turn to claim saved usage. A different boundary
keeps the occurrences separate until ownership can be established; identical
content and timestamps alone cannot transfer usage. When fewer identical legacy
occurrences return, their ownership remains unknown: keep those rows and their
uncounted usage separately instead of assigning parent usage to a child.
Repeating the same source does not add more occurrences.

Independently imported usage events survive resolved refreshes and rebuilds.
Their non-summary usage adds to message totals, and context uses the highest
measurement from either source. Retained history keeps chronological activity
bounds even when its only remaining rows are usage events. Ordinal-only usage
reconciliation reads message metadata without result bodies. Matched usage
references do not require archived result payloads. If a source omits a
referenced message, retain that message and load its results one message at a
time. Restored usage also follows source entries emitted before their archived
counterpart is reconciled.

Archived result events without recorded raw digests remain separate occurrences.
Sanitized or blocked display text cannot establish provider identity, including
during image projection. Returning source events with real digests still
deduplicate across retries; unknown historical occurrences remain alongside them
when their identity cannot be proved.

If the parent never appears, available messages continue updating across
retries, restarts, and rebuilds. Usage for unverified messages remains
unavailable. If the parent later appears, reconciliation removes only confirmed
inherited turns and restores child usage, including retained child messages
absent from the current source. Rows without source evidence stay preserved,
with unverifiable usage withheld until returning source records establish its
ownership. The stale parser version continues to request a parent lookup until
the source can be parsed with its parent. A successful rebuild still installs
while those retries remain queued.

When an Antigravity CLI source yields a retryable low-fidelity transcript, sync
and rebuild preserve any saved history and leave it stale for retry. A new
session can use the fallback, but later fallback changes are held until a
high-fidelity parse succeeds. A rebuild still installs, even when these
preserved sessions are its only work. The sync still reports them as failures,
so the request returns an error and attached archive sources do not drain until
a high-fidelity parse succeeds.

A daemon startup whose only unfinished work is queued fork retries still counts
as complete for draining attached archive sources.

The `raw_archive_*` tables record retained captures, root identities, accepted
sources and deletion evidence. Seed import and restore permanently enable
archive-only mode, which disables source sync and publication. These archives
store `1 << 20` plus their parser version in `PRAGMA user_version`, so older
builds refuse them. This build decodes that range and preserves pending
rebuilds; ordinary archives keep their parser version unchanged. Data version
173 requires no source reparse; it keeps older binaries from writing archives
whose image-text index they cannot maintain.

Data version 208 requires no source reparse; it keeps older binaries from
writing archives with pushed sessions they cannot preserve.

### Artifact checkpoint landings

Land artifact checkpoints only through
`RecordArtifactCheckpointLandingFromStage`. Do not write to or drop
`artifact_checkpoint_landing_sessions`. Nothing uses it, but builds up to v0.44
require it to open an archive read-only.

### Conversation export

Conversation exports consume normalized SQLite message records for every agent.
The database is the system of record: use stored content, roles, system markers,
and source identities. Do not add agent allowlists, export-only parser fields,
or source reparse requirements. Export metadata and message writes commit in the
same transaction. When sanitization or content policies change copied messages,
refresh the export index from the final stored messages while preserving their
message IDs. Unchanged full-content copies retain the copied export index.
Usage-only writes publish a session-level coverage gap even when policy removes
every message.

Message IDs are opaque archive identities, not row IDs, ordinals, timestamps, or
text hashes. Preserve them through verified appends, unchanged complete
reparses, and unambiguous native source IDs, including retained tombstones. A
message without a native ID keeps its ID while its ordinal, role, timestamp, and
text are unchanged. Identical messages at the same position keep that ID. A
message gaining a unique native ID keeps its ID if no stored row or tombstone
already holds that source ID. Changed or moved rows report identity ambiguity.
Rebuilds retain these IDs and tombstones but use the new database generation for
revisions and cursors.

Conversation tombstones that have no native source ID are pruned three ways.
Tombstones with a source ID stay, because they map a returning message back to
its export ID.

- The daemon's hourly `conversation-tombstone-prune` job keeps a retention clock
  in `conversation_prune_mark`: the revision head and the time it was
  recorded. Once the mark is `ConversationTombstoneRetention` (7 days) old,
  the job prunes tombstones at or below the mark's revision and restarts the
  clock at the current head. Each tombstone survives one to two retention
  periods unless the session is pruned early due to churn. Freed pages are
  reused by later writes; the file shrinks only on `db compact`.
- The same job prunes a session early when it has live messages and at least ten
  times as many source-less tombstones. It saves progress and any unfinished
  session in `conversation_churn_scan`. The first run records the current
  revision. Later runs scan up to a revision saved on an earlier run in
  bounded pages and revisit sessions with new tombstones, including those with
  native source IDs. Each run limits pages and delete batches; unfinished work
  resumes next run. Each delete batch raises the reader restart floor to the
  newest revision it removes in the same transaction.
- `db compact` prunes every such tombstone before it vacuums. It stops the
  usage-cache backfill first, so no long read snapshot pins the WAL.

All three raise `conversation_pruned_revision` in `archive_metadata` to the
newest removed revision. Retention and compaction scan on a reader and raise the
floor before deleting. The churn path raises it with each batch's delete.
Deletes run in rowid batches, so the writer is held only briefly, the WAL stays
small, and tombstones written meanwhile survive.

A rewind marks archived messages as withdrawn instead of deleting them. A write
that does so must also turn their export rows into tombstones
(`withdrawConversationRowsTx`), because an archive refresh reads only messages
that are still part of the conversation.

Every change-stream cursor and export position records the floor it was issued
under. A position restarts (`reset` or `ErrConversationReconciliationRequired`)
only when the floor has risen since it was issued and the position has not read
through it. A walk that starts after pruning can therefore page through rows
below the floor. A body read of a pruned revision returns
`ErrConversationRevisionChanged`, as the tombstone would have. The floor belongs
to the database generation, as does the retention mark, so rebuilds copy
neither.

An archive is cold until its first conversation export: sync writes no message
projection rows, and the first `export conversations changes` builds the index
from stored messages in one writer transaction, through the daemon when one owns
the archive. From then on the archive is active, and message writes maintain the
index in their own transactions. A rebuild copies the source's cold or active
state with the archive identity before any other copy, and copies between
archives in different states fail. Session-level records (policy gaps, deletion,
project changes) stay transactional in both states. Copied orphans and trash use
the same stored records; absent source files do not make their archived text
unavailable.

Archive refresh seeks live conversation rows by `(session_id, ordinal)` through
`idx_conversation_messages_ordinal`, which excludes removed rows. Keep this
index available during orphan and trash copies so each message lookup does not
scan the session's entire retained history. The next writable open builds it
once for existing archives; no parser resync is required.

Each live projection row also records a fingerprint of its message's own usage
columns (`usage_key`) and the `conversation_usage_revision` value of its last
usage-only change (`usage_revision`). Triggers on `messages` advance that
counter only when the fingerprint changes, so a full rewrite that keeps usage
publishes nothing; triggers on `usage_events` mark the message at
`message_ordinal`. A projection row that is created or moves takes its
fingerprint without a revision, because it already publishes a conversation
revision. The change stream re-sends marked messages; the conversation export
ignores these columns. The writable open that adds the columns records every
live row's fingerprint first.

The change stream's replay finds a session through its projected messages or its
`usage_session_changes` row. That journal began in v0.47.0 without a backfill,
so every writable open journals each session that has no row, one fresh
`usage_change_revision` per session, so the stream can page between any two of
them. Usage cache consumers then see those sessions change once.

`export conversations changes --tool-summaries` also lists a `tool_summary`
change per session. `conversation_tool_changes` holds only the revision at which
each session's summary last could have changed, counted by
`conversation_tool_revision`. That counter is separate from the publication
revision, so the journal changes no message or session revision. The summary is
computed from `tool_calls` and session timing in the export's snapshot, so no
write path maintains totals. Triggers journal a session on an active archive
when an input of its summary changes:

- its `transcript_revision`, `deleted_at`, `started_at` or `ended_at`;
- a call's `observed_outcome`;
- the `gap` of its `conversation_session_changes` row;
- a subagent session it delegates to being inserted, deleted, or changing its
  `started_at` or `ended_at`, because that session times the delegating call.

A write that adds, changes or links tool calls advances the transcript revision.
A rewrite of an unchanged transcript does not, but it rebuilds the tool call
rows it touches, and their classification can change or disappear. So
`replaceSessionMessagesTx` and `applySessionMessageDiffTx` journal the session
with `journalConversationToolSessionTx` whenever they rebuild tool call rows. A
new write path that changes a summary input without advancing the transcript
revision needs the same call. Add no journal triggers on `tool_calls` inserts or
deletes. A change to a session's project reference is not journaled; its session
change reports it. The subagent triggers on `sessions` read `tool_calls`, so a
migration that rebuilds `tool_calls` must drop the `conversation_tool_*`
triggers first; the next writable open recreates them. Each journal entry has
its own revision, because a walk pages between revisions. The first export and
each writable open journal sessions that have no row, one revision each. A
rebuild keeps its own counter; `CopySessionMetadataFrom` does not copy it. An
export position carries its own place in the journal (`tool_summary_after`,
`tool_summary_through`), so a walk that starts asking for summaries replays the
journal without replaying messages.

Keep only digests and compact latest changes, not a body event log; bounded body
reads take text from the archived message at the projected ordinal and reject it
when its digest no longer matches the pinned revision. Project-only changes
publish session invalidations without changing message revisions. Manifest and
bounded body reads resolve project evidence in their own SQLite snapshot; body
reads also pin the database generation and message revision. This local contract
does not widen raw artifacts or mirror schemas.

Visible conversation exports use the existing `messages.dialogue_text` field.
They do not use message search's fallback to rendered content: a NULL projection
is an explicit coverage gap and an empty projection means no dialogue. Keep
selected-text digests and lengths in the conversation index, and publish a new
revision when dialogue alone changes. The writable-open upgrade initializes
those fields from archived messages without reparsing or replacing message IDs.
Copies preserve both projections and apply content policy to both.

Keep a known dialogue projection even when it equals display content; NULL also
represents unclassified messages and cannot carry both meanings. Storage writes
such a copy once: `db.StoredDialogue` decides the value every backend writes.
When the dialogue equals `content` and `thinking_text` is empty, backends store
NULL, which every search already reads as `content` through
`COALESCE(dialogue_text, content)`. A message with thinking text keeps its copy,
because search treats NULL dialogue beside thinking text as a legacy row whose
content still contains the thinking.

- SQLite sets `messages.dialogue_is_content` on those rows, and message readers
  restore the projection from `content`. SQL that needs the full projection
  outside search reads `SQLiteDialogueExprM` or `sqliteDialogueExprBare`. The
  writable open that adds the column moves existing copies in the same
  transaction; it leaves the full-text update triggers out of that UPDATE,
  because the indexed text does not change.
- Hosted `raw_message_dialogue` stores an empty `dialogue_text` with
  `is_content` set, and payload loads restore it from the payload's content.
- PostgreSQL sets `messages.dialogue_is_content` for known copies. Schema setup
  rewrites explicit copies once, guarded by `dialogue_dedupe_v1`. Rows already
  deduplicated without a marker stay unclassified until the next push restores
  matching copies from SQLite in a targeted pass per scope.
- ClickHouse keeps no row marker. Schema setup rewrites copies once, guarded by
  `agentsview_dialogue_deduplicated`. The mutation must write `''` beneath the
  NULL; an UPDATE to plain NULL keeps the old string under the null mask.

Data version 146 reparses providers with dialogue classification in place,
including the shared Codex parser. Retained sources that cannot be reparsed keep
their content and classification gaps; export itself never reads the original
source.

### Claude subagent sources

Joined local subagent writes record contributing transcript paths with the
messages in one SQLite transaction. Refreshes preserve the saved session when a
recorded contributor is missing or no longer a regular file. Rebuilds copy this
provenance with preserved sessions. Once all contributors are readable, a full
parse can apply corrected or shortened transcripts. This metadata stays local to
the archive; S3 materializations do not record temporary paths.

### Claude persisted tool results

Claude Code (and iCodeMate CLI, which shares its transcript layout and parser)
moves a large tool output to a side file in the session's `tool-results` folder
and leaves a placeholder in the transcript. The parser reads the side file while
it exists and stores its text as the tool result, so the first sync archives the
full output. The text goes to the parsed result as the string the file was read
into (`parser.ParsedToolResult.ContentText`); it is not written into the
transcript line. Once Claude Code deletes the side file after its cleanup
period, a later full parse sees only the placeholder. The parser marks exactly
the tool_result block that genuinely tried and failed to resolve a
`persistedOutputPath` (`parser.ParsedToolResult.PersistedOutputUnresolved`;
never derived from the placeholder text's own shape).
`ingest.ReconcileProviderHistory` (`internal/ingest/history.go`) restores each
flagged current event from the one archived event whose `tool_use_id`, source,
and timestamp all match — never by array position, so a dedup collapse or a
retry/branch reorder can never pair the wrong occurrence; no unique match leaves
the event untouched, and a later, unflagged occurrence of the same `tool_use_id`
is never overwritten. Restoration only happens when the archive held real text;
that text, its length, and its raw digest are restored. When the archive held
only a length without text (the `transcripts`/`usage` archive-content policies,
or a blocked category), the event is left alone: "blank content, kept length"
already means something else to every reader of `tool_result_events` (a deduped
summary, re-derived from its one content-bearing event), and restoring a bare
length would reproduce that same shape for an unrelated reason with no way to
tell the two apart later. Accepted limit: once such an event's side file ages
out, its archived length cannot be recovered on a later reparse; the event keeps
whatever length its current placeholder text itself resolves to, not the
archived length.

This is the same provider-history dispatcher every other agent's archive
preservation already goes through, gated by `ingest.IsClaudeFormatTranscript`
(the agent and a `.jsonl` path, covering both Claude Code and iCodeMate CLI;
`ingest.IsClaudeFormatAgent` alone would also match iCodeMate's unrelated
VSCode-extension storage path), so hosted Postgres mirrors reach it with no
separate wiring. `internal/sync/engine.go`'s `reconcileProviderHistoryContext`
checks cheaply, over the parsed messages and before any store read, whether
anything is flagged before loading the archived session. Rebuilds read the old
archive, and S3 Claude sessions follow the same rule.

### Whole-transcript rewrites

A Claude reparse saves the whole transcript through `writeOneSessionBatchTx`,
even when only one message is new. `planSessionMessageRewrite` keeps each stored
row that still holds the same message at the same ordinal and rewrites the rows
from the first one that differs. Keep it that way: every rewritten message
updates several search and usage indexes, so rewriting a long session for one
new message costs hundreds of megabytes of writes and blocks other saves.
`BenchmarkRereadSessionBatch` measures this. When a pinned message must be
rewritten, its text changes, or its time changes without a unique source ID, the
save replaces the whole session, because that path moves the pin or keeps a copy
in Trash.

### Claude truncated rewrites

When a Claude-format `.jsonl` reparse reports `IsTruncated` (a non-empty invalid
trailing line without a terminating newline), `ingest.ReconcileProviderHistory`
preserves the archived session if the parsed messages form an unchanged prefix
that would discard stored messages, or if a shorter file (`file_size` below the
archived size) stopped inside the tail message or trailing `tool_result` line
(matching the tail message or its `claude_message_id`). Comparisons project both
sides under the active `archive_content` policy (`transcripts` or `usage`)
without modifying the candidate, and allow `web_search_requests <= archived`
because response-wide search counts come from later `tool_result` lines.
Complete edits with messages (`IsTruncated` false), diverged prefixes, valid
branch changes, longer parses, and equal-length parses whose file grew replace
the archive as usual.

Preserving a truncated rewrite marks the live archived session stale
(`data_version` below current) without modifying its messages, search index, or
usage totals. That forces the next sync to perform a full replacing parse even
if the rewritten file later grows past the stored `file_size` on the same inode,
preventing stale-offset appends from splicing two transcript versions together.
Incremental appends also decline and force a full replacing parse whenever a
stored session has `is_truncated` set, because a truncated full parse records
the raw file size including its unfinished final line. While a Claude parse
reports truncation, omitted fork branches are not tombstoned as source-missing.

### Emptied transcripts

Keep archived messages when a transcript parses to no messages, even if the file
grew. Count withdrawn messages as present. Factory and CodeBuddy allow empty
replacements. Honor Grok summaries, Junie history edits, and Tau's selection of
an empty branch. Honor explicit rollbacks in the Hermes and Augure Desktop
databases.

On refill, Claude and Codex can replace the saved transcript. Gemini, Pi, and
OMP append only messages beyond the saved message count; new messages up to that
count aren't shown by that append. A local Codex fork keeps its own messages
after removing parent replay. If the fork header survives, saved messages can
remain alongside new ones. A zero-byte file loses that header, so a refill can
replace the saved messages.

### Compacted sources

A re-read source replaces the archived messages it no longer has, unless the
source itself holds the compaction that removed them. A shorter source alone
proves nothing: an edit, a rewind, or an older copy looks the same.

Grok CLI 2.x, Forge, and CodeWhale (DeepSeek TUI) follow this rule in
`ingest.ReconcileProviderHistory`. Grok gives its prompts stable IDs. Forge and
CodeWhale save no IDs, so `reconcileCompactedArchive` freezes the archive at
each new summary instead of guessing which messages were removed:

- Everything archived so far stays. The summary and what follows it go behind
  it, and later syncs replace only that part.
- A message that the agent kept can appear twice. Leave it out only when a whole
  run of messages is identical, and never leave out a text that is not
  archived.
- Forge moves the usage of removed messages to its summary, so the source always
  reports the usage of the whole conversation. The usage that the archive
  counted is taken off the source's messages in order. This needs no matching.

`TestCompactedArchiveKeepsEveryTextAndToken` checks these rules on random
conversations. Before adding an agent, confirm from its source code or a real
session how it marks a compaction and whether it moves usage, and add its layout
to that test. If the agent still stores the removed messages, read them in the
parser instead.

### Codex deletion scope

Before data version 131, deleting a Codex-format thread excluded all its rollout
files under one ID. The upgrade marks those exclusions with
`include_codex_pages`, so pages remain excluded even if their files were absent
during the upgrade and return later. Copies preserve that scope across later
rebuilds. New deletions keep the default per-file scope. Data version 134 moves
pages stored under their bare rollout ID to `<thread>_<rollout>`, using the file
name kept with each deletion when the file is gone. Session and recall imports
use the same exclusion check.

Data version 137 rebuilds the archive so each Codex rollout keeps its first
session metadata ID. During this upgrade, pins, Recall entries and export
message IDs follow a misfiled transcript only when a fresh parse at its exact
stored path proves the corrected thread. Names and stars stay on a surviving
original thread. Missing, moved or compressed files, trashed or deleted misfiled
rows, and chains of misfiled rows follow the existing rebuild behavior. If
another file reparses under the saved ID, its messages replace the old
transcript. PostgreSQL-only pins on a misfiled row's messages are dropped on the
next push.

Legacy trash keeps the same thread-wide scope in
`sessions.trash_includes_codex_pages`. The retained thread row blocks imports of
absent pages even when they return at a different path. Restoring the thread or
one of its pages ends that inherited scope; other existing trash rows remain
trashed. An archived page stored under the old thread ID moves to its page ID
even while trashed; an empty thread row retains the scope. Restoring and
reparsing the original thread therefore cannot replace that saved page.
Permanently deleting the thread transfers the scope to `excluded_sessions` and
removes its covered pages in the same transaction. New trash actions remain
per-file.

PostgreSQL mirrors this scope and keeps a separate source baseline for it, so
restoring a page in PostgreSQL survives later pushes even when its thread row
stays trashed. Restoring a page locally also advances the thread row's sync
marker. A filtered page push synchronizes the owning archive's thread trash
scope even when the thread's project is excluded. It preserves independent
remote trash decisions and does not publish the excluded transcript. PostgreSQL
upgrades existing Codex thread trash and permanent exclusions to thread-wide
scope once; later deletions remain per-file. Pages pushed from the same source
inherit a trashed PostgreSQL thread's scope until a member is restored or
purged. PostgreSQL purge retains thread-wide exclusions for later pushes; the
hosted legacy routes use the same behavior without removing raw projections.
Page publication locks the retained thread row through commit and checks
exclusions after acquiring that lock, so a concurrent purge either removes the
new page or prevents its publication. Thread-wide restore, purge, and new
exclusions use the same owner and agent checks as inherited trash. Old permanent
exclusions that have no recorded owner retain their existing global scope.
Exact-session exclusions remain unchanged. PostgreSQL restore and purge retry
complete transactions on deadlocks or serialization conflicts, including hosted
legacy writes. Retries stop after five attempts or when the request is canceled.

When an old PostgreSQL thread row held a revert page, the next push moves its
remote pins and notes to that page before replacing the original thread. Both
writes share a transaction, including when the page belongs to a later batch.
When the original rollout is absent locally, the push also moves remote names,
stars, and trash state to a newly published page, then removes the duplicate
thread transcript and usage. Existing page curation takes precedence. An empty
thread row retains any inherited trash scope for restore and purge. If the
retained page cannot be published, the push stops and keeps the original row. A
filtered push must include the page's project for this migration. A surviving
original rollout without remote pins can still be pushed when its old page has
been removed or filtered out.

If the original rollout moves outside a filtered push's project scope, the
curation transfer and removal of the old thread row share a transaction. A
failed transfer leaves the thread and its pins intact.

### SQLite frustration marker counts

The SQLite-only `session_frustration_markers` table stores each session's
frustration count with a key combining its transcript revision and creation
time. Its marker version tracks the frustration matcher independently of the
quality signal version. Signals reuses a row only when both the key and marker
version match; a changed transcript is counted on the next read. A full resync
carries matching counts for unchanged reparsed sessions and copied sessions
whose prompt rows remain unchanged. Changed or transformed prompts are recounted
on the next read. Read-only archives reuse matching rows when the table exists;
older archives without it scan prompts. Under the usage-only policy, Signals
counts retained prompts but does not save new counts. The rows stay local and
are not mirrored.

### Codex retry diagnostics

The local archive saves warnings from Codex's rolling `logs_2.sqlite` in
`codex_retry_events`, separate from the rollout transcript. The daemon reads the
store once a minute and at the end of each full sync, with SQLite `mode=ro`, not
`immutable`. Do not watch it: Codex keeps about an hour of rows, and a reader
creates WAL events of its own. With a workspace allowlist, only the archived
root session (`codex:<thread>`) supplies the thread's working directory. Until
that root is archived, the warning stays in the source and its log page pins the
cursor. Later log pages still save events for admitted threads. Writes commit
event keys and cursor advances together. If the cursor row has aged out or the
source was replaced, replay the retained window using those keys to avoid
duplicates. The archive keeps already collected rows when the source deletes
them and copies those rows through archive rebuilds. Permanent session
exclusions remove them and prevent later reimport. Restricted-content archives
do not collect or display retry diagnostics. The rows stay in local SQLite and
are not part of transcript exports or replicas.

### Codex incremental import state

Four SQLite-only tables support local Codex imports: `parser_checkpoints` holds
resume metadata, `parser_checkpoint_blobs` holds cursor and hash state,
`session_signal_state` holds the incremental signal reducer, and
`tool_call_occurrence_agent_state` holds per-agent result coordinates. Claude
uses the first two tables for hash-only checkpoints, trusting bytes before the
128 KiB tail anchor as append-only. The last table is populated lazily when a
call receives a late result. Other providers do not maintain Codex signal state.
Full writes commit the signal seed with the content and bind it to the stored
transcript revision inside SQLite. A failed seed rolls back the content; there
is no post-commit revision read. During a full resync, the disposable
replacement archive defers the tool-call ID and result metadata indexes until
after the bulk load. Rebuilding them must succeed before the replacement can be
installed.

Codex result events also retain a raw-content digest and whether the raw event
participates in the summary. These local fields distinguish events that become
identical after sanitization and preserve whitespace and blocked-result rules.
An older session missing this metadata is reparsed from its source before a late
result is applied. Its first rewrite can advance the transcript revision;
subsequent equal parses remain no-ops. These fields are excluded from exports
and replica fingerprints.

Large Codex imports use a disposable scratch SQLite database for result
payloads. Publication attaches it to the archive writer and commits content,
checkpoint, and enabled derived state together. Cancellation aborts publication;
cleanup detaches with a context that survives cancellation. Scratch storage is
not an archive or a replica and is removed after the import.

Tool-result image retention uses the canonical `config.ToolResultImages` policy
on writable SQLite handles. The zero value keeps content. Drop mode projects a
valid inline `data:image/...;base64` block into an `agentsview_image`
placeholder before derived lengths, display comparisons, and persistence. Raw
event digests are captured before projection so distinct provider events remain
distinct and replayed late results stay no-ops. The projection preserves
ordinary text, metadata, block order, unsupported shapes, and future
placeholders. Combined summaries project labeled and anonymous sections using
JSON boundaries, so blank lines inside arrays do not split them. Late result
writes also project the rebuilt summary when older events predate drop mode.
Drop mode also replaces pasted prompt images with `[image unavailable]`.
`db strip --images` replaces stored prompt images and applies the projection to
existing rows one session at a time. The command updates
`tool_calls.result_content` and `tool_result_events.content` directly in one
transaction per session, recalculates their stored lengths, and keeps every
event coordinate and metadata column unchanged. Afterward it deletes asset files
unreferenced anywhere in the archive. Each changed session also gets a full
secret scan of its projected transcript inside that transaction, preserving
findings with their current offsets and rule version. A changed session gets the
normal transcript revision, Recall, signal, artifact export, usage notification,
and post-commit revocation sequence. An unchanged session gets none of those
publications. Drop applies when a transcript is read, never to content a reparse
or resync takes from the archive, because the source may be gone. Under offload,
full resync projects its trashed and orphaned session copies before the
replacement is published. Large Codex imports project events before scratch
insertion; staged summaries and signals use that projected content. The command
counts raw `tool_calls.result_content` and `tool_result_events.content` bytes
separately from decoded image bytes. `db compact` reports file-size reclamation
separately.

Transcript-only and usage-only writes keep parser checkpoints only in a form
that holds no transcript bytes. A SHA-256 state buffers the input after the last
64-byte block, so these archives save the state at that block boundary, and a
resume re-reads the bytes from the boundary to the committed offset. Claude
checkpoints have no cursor. A Codex cursor holds session metadata, digests, and
pending tool call IDs and names; transcript-only archives keep it, and
usage-only archives, which drop tool call names and IDs, keep no Codex
checkpoint. Every checkpoint write goes through one database helper that aligns
the state and deletes the session's checkpoint when the payload still does not
meet these rules. Restricted writes retain staged parsing but publish projected
messages and tool metadata without staged output. Late result updates use the
same projection as newly inserted messages.

## Attached archive source state

Ordinary installations can read fixed Docbank backup snapshots through
`internal/archivesource`. See the
[configuration guide](../configuration.md#history-from-a-saved-archive) for the
user contract and limits. Archive-only installations cannot attach sources.

The compact index under `archive-sources/` is disposable. It contains accepted
source metadata, not messages. Rebuild it from the verified saved application
database. Do not migrate that saved database or adopt its runtime identity. Key
a directory attachment by its archive ID, never by catalog bytes; a changed
catalog re-registers sources under the same attachment and keeps completion.

`archive_attachments` and `archive_attachment_sources` track membership and
per-source completion targets. `archive_source_bindings` binds original
archive/device/root/source identity to an immutable manifest.
`archive_session_provenance` binds each namespaced session to that source.
Publish provenance and content in the same ordinary or staged write transaction;
ordinary ingestion must refuse IDs owned by an attached source. Completion
follows successful parsing and scratch cleanup. Global parser markers do not
clear unfinished attachment work.

Validate ownership of kept and parser-excluded results, including ordinary
remote imports, and run exclusion policies before staging freshness versions or
changing session metadata. A collision in one DAG branch must leave all existing
branches unchanged. Repeat ownership checks in content write and exclusion
transactions.

Restoring an attached session invalidates source completion in every matching
attachment and updates pending counts in the restore transaction. The next drain
reparses the restored row even if an upgrade completed while it was trashed.
Restores take no sync lock, so they write a fresh completion marker, and a
source completes only if the marker it read before parsing is unchanged.

Rebuilds copy registrations and ownership bindings before parsing, and copy
session provenance with retained rows. Available sources run as contributors
against the replacement database. Initially offline or detached sources,
including empty mount directories with no archive layout, retain their previous
content and completion. Corrupt archives and missing pinned snapshots in
available repositories fail preparation. After a contributor starts, a failed
read discards the replacement; only repository-writer contention waits and
retries. Keep explicit column lists when carrying these tables forward.

## Archive Content Policy

`archive_content` (`internal/config.ArchiveContent`) narrows what the SQLite
archive stores. The `*db.DB` handle is the single authority: `Open` variants and
`sync.NewEngine` only tighten it, never loosen it, and every write path projects
sessions and messages through `internal/db/archive_content.go` before rows are
written.

- Route any new session, message, tool call, signal, or finding write through
  the existing projection helpers instead of checking the policy inline.
- Resync copies archived rows with `ATTACH`, which bypasses the write path.
  `ApplyArchiveContentToCopiedSessionsTx` mirrors the Go projection in SQL for
  the orphan and trash copies. Keep the two in step when either changes.
- Age-based expiry clears tool inputs, result bodies and event content. Only an
  explicit tool role or tool-result subtype identifies standalone output.
  Leave conversation text alone. The `tool_calls.payload_stripped` flag lets
  later syncs distinguish discarded inputs from missing source data.
- Copied tool renderings use exact reconstructed text where possible. When
  stored inputs cannot reconstruct a recognizable tool rendering, transcript
  projection keeps the preceding prose and tool label but discards the
  remaining message tail, whose argument boundaries are unknown.
- Usage-only rows retain normalized context/output token values and their
  presence flags as well as `token_usage`; model-mix totals use these columns.
- PostgreSQL pushes record `prompt_evidence_discarded` per session from the
  source archive policy. Automation audits preserve the stored verdict only
  when this marker explains the missing prompt evidence. Full-content rows
  remain eligible for corrections.
- Usage-only mode disables vector building, serving, and export. Opening the
  writable archive clears the local message and recall indexes under the
  vector write lock. PostgreSQL pushes clear all generations of indexed
  content for owned sessions, including sessions already deleted locally.
  Cleanup finds candidates in PostgreSQL and rechecks ownership under the
  session lock before deleting them.
- Compute derived values (signals, secret findings) from the projected messages
  so a later recompute from stored rows reproduces them.

`db migrate --images` moves retained inline payloads out of SQLite and into the
asset store. It writes each decoded payload to
`{dataDir}/assets/<sha256hex><ext>` before any UPDATE commits in the session
transaction. If that transaction fails, complete objects remain unreferenced on
disk and can be reused by a matching retry. After stripping images or
permanently deleting sessions, remove unused assets only after the transaction
commits. Rebuilds under `transcripts` or `usage` must defer cleanup until the
replacement is installed because both archives share the asset directory.

An existing object is reused only when its byte count and SHA-256 digest match.
A missing or corrupt object is replaced while the source bytes remain available.
The inline block is replaced with an `agentsview_image` placeholder whose
`image_ref` field holds `asset://<sha256hex><ext>` and whose `text` field
carries a markdown image
`![Image: <type>, <n> bytes](asset://<sha256hex><ext>)`. The discriminator for
migrated blocks is `image_ref`. A later keep-mode reparse or full resync can
restore inline bytes from provider source files. Only the four passive media
types are migrated: `image/png`, `image/jpeg`, `image/webp`, and `image/gif`.
SVG payloads stay inline. A separate serving host needs the matching
`{dataDir}/assets` directory with the copied database content. The command
otherwise follows the same transaction, revision, and publication sequence as
`db strip --images`. Back up `{dataDir}/assets` together with the archive.

The optional `assets_max_mb` limit counts image bytes and excludes empty
eviction markers. When usage exceeds the limit, the daemon checks at most once a
minute and deletes images whose newest referencing message is oldest until usage
is at most 90% of the limit. A sync or resync can restore an image until the
next cleanup deletes it again. An image reused by a newer message is kept as
new. The default `0` disables eviction.

The daemon may retain recently served canonical image bytes in a bounded
in-process cache for up to seven days from generation. Entries can leave sooner
when the cache reaches its entry or byte limit, and process exit clears them.
`{dataDir}/assets` remains the durable image store and backup target. Cache
eviction never changes it, and the browser's own cache policy is separate.

## Backend Roles and Contract

Adding a remote database means implementing Go interfaces, not copying the
PostgreSQL command, config, push, and serve code. `internal/storage` names the
two roles and holds the contract; `internal/backendcontract` asserts every
backend at compile time, so a missing method fails `go build`.

| Role    | Today                  | Contract                                          |
| ------- | ---------------------- | ------------------------------------------------- |
| Archive | SQLite `*archivedb.DB` | `archivedb.Store`; the only writable ingest store |
| Replica | PostgreSQL, ClickHouse | `archivedb.Store` plus `storage.Replica`          |

`internal/db` owns shared result processing: `NormalizeSessionLimit` and
`BuildSessionPage` for pagination, `BuildHeatmapResponse` for daily levels,
`TrendAccumulator` for term date filtering, buckets, and counts, and
`MessageScope` with `AnalyticsFilter.MessageScopeFilter` for model-scoped
projections. Backends retain their queries, cursor codecs, and timestamp
scanning.

A replica is a remote database the archive pushes into and that serves the web
UI read-only. A replica may keep its push cursor in the archive sync state
(PostgreSQL) or in its own metadata (ClickHouse); the contract does not care. A
new remote SQL backend is a replica. Do not add a third role.

Common pure storage helpers live in `internal/db`; every backend calls that
owner. `BuildAnalyticsWhere`, `BuildUsageSourceFilter`,
`BuildUsageSessionFilter`, and `BuildRecentEditsQuery` own shared reporting SQL.
Helpers with different timestamp parsing, UTC padding, or output formats stay in
their backend.

### How to add a replica backend

1. Create `internal/<name>` with a `Store` that implements `archivedb.Store`
   with `ReadOnly() bool` returning true, a `Sync` (or similar) that
   implements `storage.Pusher`, and a `Backend` struct that implements
   `storage.Replica`. `ValidateTarget` runs before any local work; put
   connection rules the backend enforces up front there (ClickHouse rejects
   plaintext remote URLs without `allow_insecure`), and return nil when there
   are none. Use `internal/postgres/backend.go` and
   `internal/clickhouse/backend.go` as the two worked examples. The push
   returns `storage.PushResult` and reports progress as `storage.PushProgress`;
   a backend without a vector phase sets `Vectors.Skipped`. Route catalog
   reads through `readbase.NewCatalog` with an adapter implementing every
   `readbase.CatalogBackend` method; route ClickHouse-style analytics through
   `readbase.NewAnalytics`. Route ClickHouse-style session and transcript
   reads through `readbase.NewSessions`, with every `readbase.SessionsBackend`
   SQL method explicitly forwarding to shared `readbase.SessionQueries`
   builders or supplying specialized SQL. ClickHouse embeds
   `readbase.MirrorStubs`; PostgreSQL uses `readbase.ReadOnlyStubs`. Keep
   typed loaders in the backend.
1. Add the config section and its resolvers in `internal/config` the way
   `[pg]`/`[pg.NAME]` and `[clickhouse]` work: a struct, `Resolve<Name>`,
   `Resolve<Name>Target`, and `<Name>TargetNames`. `Backend.Targets` and
   `Backend.ResolveTarget` map them onto `storage.ReplicaTargetRef` and
   `storage.ConfiguredReplica`.
1. Register the backend in `cmd/agentsview/backends.go` (`replicaBackends`) and
   add the compile-time assertions in `internal/backendcontract/contract.go`.
1. Add the CLI verb in `cmd/agentsview/cli.go` with
   `newReplicaCommand(<name>.Backend{}, extra...)`. That gives `<name> push`,
   `<name> push --watch`, `<name> status`, and `<name> serve` from
   `replica.go` and `replica_watch.go` with no new command code. Backend-only
   verbs (like `pg vectors`) are the `extra` commands. A background service
   needs a `serviceKind` entry in `pg_service_manager.go`.
1. Regenerate the OpenAPI document and clients with
   `cd frontend && bun run generate:api`, then add the backend's generated
   daemon operation to `replicaPushOperations` in
   `internal/cli/query/daemon_push.go`. The daemon route `/api/v1/push/<name>`
   comes from the registry; `internal/server` needs no change.
   `TestReplicaBackendsHaveDaemonPushOperations` fails until the entry exists.
1. Add tests: a `Backend` unit test for target mapping (no database), the
   backend's own tagged integration tests, and an entry in the classifier
   wiring guard (`classifier_wiring_test.go`) if the backend opens stores
   through a variable not named `backend`.

### Vector search on a replica

Semantic and hybrid search on a replica has two seams in `internal/storage`
(`vector_search.go`), both optional:

- `storage.VectorSearchProvider` on the `Backend`: `VectorGenerations` lists the
  embedding generations the store holds, and `OpenVectorSearcher` returns a
  `db.VectorSearcher` over the one matching the local config fingerprint, or a
  reason when none is ready.
- `storage.VectorSearchStore` on the `Store`: `SetVectorSearcher` and
  `SetSemanticUnavailableReason`, which the store's semantic and hybrid
  `SearchContent` paths read.

The push side needs no new interface: `storage.PusherOptions.VectorSource` is
non-nil when the archive has an active generation and the target accepts vectors
(`push_vectors`), and the pusher replicates what the export hands it.

`internal/cli/vectors/replica_vector_search.go` is the one serve-side gate. It
runs for every replica in `prepareReplicaServeImpl` and on the CLI direct-read
path, handles usage-only archives, `[vector]` disabled, fingerprint lookup,
encoder construction, and the miss notice, then installs the searcher. A replica
that implements neither interface gets a plain unsupported reason. PostgreSQL
(`internal/postgres/backend.go`, `vector_search.go`) and ClickHouse
(`internal/clickhouse/backend.go`, `vector_search.go`, `vector_push.go`) are the
two implementations; `internal/backendcontract` asserts both.

What a new backend does not touch: `internal/server` HTTP handlers,
`archive_write_backend.go`, `replica.go`, `replica_watch.go`,
`replica_vector_search.go`, or the PostgreSQL package. `pg serve` extras
(raw-upload ingestion) live in `cmd/agentsview/pg.go` behind the optional
`replicaServeExtras` interface; a backend with no extras implements nothing.

Known limits: `pg vectors`, the CLI direct-read transport that selects
PostgreSQL, and `clearPGClassifierHash` remain PostgreSQL-specific. The daemon
push request carries a backend-neutral `replica` target, so a CLI and daemon
must run the same `server.APIVersion`, which the CLI already enforces. In that
target `push_vectors` is optional: omitted means the vector phase runs, the same
default as the `[pg]` config key, and an explicit `false` opts out.

## Backend Parity

Automatic repository project naming belongs to the writable SQLite archive.
`repository_project_names` retains choices derived from producer-recorded
remotes and source snapshots; explicit folder rules and session assignments win.
Identity writes apply names in the same transaction and retain source snapshot
labels. Metadata copies preserve the registry, and rebuilds reapply it after
restoring snapshots. The metadata-only `db repair-projects` command uses the
same resolver. Updates advance session publication timestamps and reconcile
identity observations, so replica reads consume the corrected project without
their own naming inference. Hosted raw derivation does not consume this local
archive registry.

Reporting project-label keys are not repository identities. The reporting
catalog must resolve every contributing session from the same read transaction;
aggregate catalogs that ignore unknown observations cannot supply that evidence.
Keep identity-only corrections in the reporting digest. The wire contract is in
[reporting exports](../reporting-export.md#project-identity-evidence).

- Keep observable behavior and query shape aligned between SQLite,
  PostgreSQL/CockroachDB, and ClickHouse. Match queries, indexes,
  aggregations, filters and ordering unless a documented SQL or storage layout
  constraint requires a difference.
- Do not fix correctness in only one backend unless the user limits the task to
  that backend. If implementations must differ, explain why and preserve the
  same behavior. Performance work follows
  [Optimizations apply to every backend](#optimizations-apply-to-every-backend).
- PostgreSQL and ClickHouse share catalog orchestration in
  `internal/readbase.Catalog`. Shared query builders own SQL that differs only
  in syntax. Each backend explicitly supplies every required SQL operation and
  its typed timestamp, observation and snapshot loaders.
- ClickHouse builds its reports on the orchestration in
  `internal/readbase.Analytics`. The backend supplies every required SQL
  operation and retains typed loaders and caches.
- ClickHouse builds its session and transcript reads on
  `internal/readbase.Sessions`, with required backend SQL and typed scanners.
  `readbase.ReadOnlyStubs` owns unsupported archive writes; `MirrorStubs` adds
  curation and insight stubs. `HostedStore` keeps explicit forwards.
- Published `hostedRead` operations keep physical queries, alias/link/pin
  hydration and cursors in one read-only repeatable-read transaction. Borrowed
  views share runtime locks and configuration, never pool ownership. Their
  pricing loads run synchronously on that transaction and stay view-local;
  detached pricing singleflight belongs only to owning stores. Source probes
  retain their separate live revision fence.
- All three backends share activity report assembly and session usage selection
  in `internal/activity`. Explicit inputs supply usage, candidate streams,
  message counts and project maps; SQL, pricing, caches and read lifetimes
  stay in each backend. Daily usage query strategies and aggregation loops
  remain per backend.
- ClickHouse Activity reports select, price, and sum usage in SQL with
  `readActivityUsageSums` in `internal/clickhouse`. Go resolves each model to
  its rates over the range as a schedule of segments; SQL picks a row's
  segment and pricing band and does the integer cost math. The schedule and
  the assembly of the summed groups live in
  `internal/readbase/activityusage.go`. The SQLite and PostgreSQL reports keep
  the Go rules in `internal/activity`, because the SQL was slower for them on
  a one-year archive of 30,000 sessions:
    - SQLite: the usage step took 6.2 s in SQL and 0.99 s in Go, 6.3x slower. One
      sort of the 600,000 usage rows already takes 1.1 s, and the rules need
      several. The runs SQL took 11.1 s against 1.9 s for the Go pairing, 5.8x
      slower, even with an inexact stand-in for `last_value(... IGNORE NULLS)`,
      which SQLite lacks.
    - PostgreSQL: the usage selection alone took 1.86 s at best, against about 1 s
      for the whole Go usage step, at least 1.9x slower.

PostgreSQL saves current-range inputs at graceful close, with 256 MiB per file
and total, and refreshes changed sessions after restart. On a cache hit, reports
clip saved session runs to their date range without pairing those sessions
again.

### Harness-recorded costs

A harness-recorded cost is a figure the agent computed from its own rates. It is
stored as a usage event with `cost_status = 'recorded'`
(`usagefacts.CostStatusRecorded`), or for one message under the
`recorded_cost_microdollars` key of that message's `token_usage` JSON
(`usagefacts.RecordedCostKey`). It prices a row only when
`usagefacts.ReportedCostIsPrice` allows it: the catalog has no rate for the
model and the figure is above zero. Every other status keeps the rule that a
reported cost wins.

- Decide in Go, after the catalog lookup, through `db.ReportedCostForPricing`.
  SQL cannot see the catalog, so SQL that zeroes billable tokens or sums
  explicit costs must treat recorded rows as unpriced and carry the figure in
  a separate `recorded_cost_microdollars` column (ClickHouse does this).
- Message rows select no cost in SQL. SQLite and PostgreSQL scanners fill it
  from the token JSON with `db.MessageRecordedCost`; ClickHouse extracts it in
  SQL and stores it in `usage_messages.usage_recorded_cost` and the snapshot
  `usage_recorded_costs` array.
- A cost-only row whose recorded figure loses contributes nothing: no breakdown
  entry, no computed request count.
- `dbtest.SeedRecordedCostSessions` and `dbtest.AssertRecordedCostUsage` are the
  cross-backend acceptance check; every backend runs them.
- Validation writes a costed usage event with no model under
  `usagefacts.UnknownModel` (`<unknown>`), so usage reads keep it.

### Session usage totals

`session_usage_totals` holds one row per session with a total the agent recorded
for the whole session, such as Claude Code's `cost-state`. It overlaps the
session's usage rows, and with `subagent_scope = 'included'` its subagents'
rows, so no usage, cost, or rollup query reads it. Session usage loads it as
`SessionTotal` beside the computed totals.

- Full-parse writes replace it: `SessionBatchWrite.ReplaceSessionTotal` and the
  staged paths that call `ReplaceSessionUsageTotal`. An append replaces it
  only when the new lines record a total
  (`IncrementalSessionUpdate.SessionTotal`). Other batch writes (repairs,
  replacements, artifact imports) leave it unchanged.
- Rebuilds copy it for retained orphan sessions. Artifact exports do not carry
  it yet, so a session imported from artifacts has none.
- Every backend stores `db.SessionUsageTotalColumns` and pushes on
  `SessionUsageTotalFingerprints` changes, like `session_plan_usage`.
  `dbtest.SeedSessionUsageTotal` and `AssertSessionUsageTotal` check each.

### Optimizations apply to every backend

Apply every database optimization and every Go-side backend optimization to each
backend it applies to: SQLite, PostgreSQL, CockroachDB, and ClickHouse, plus any
code they share.

A change that optimizes one, two, or three of these backends while the
optimization applies to the others is incomplete. When a backend cannot take the
optimization, because the engine lacks the feature or the slow path does not
exist there, the change names that backend and the reason in its commit message
and pull request description.

### Search pages

Search keeps exact pages on disk for SQLite archives and native PostgreSQL and
ClickHouse mirrors. It reuses a page when its filters, paging, search rules, and
searchable data match. Searchable writes invalidate old pages. PostgreSQL keeps
each session's best match in memory and a companion file; page visits keep that
file active for cache cleanup. The file is capped at 128 MiB within a shared 256
MiB cache budget. PostgreSQL refreshes changed matches when the journal proves
the retained history. A missing, oversized, or evicted file, or a missing
checkpoint or one 128 or more revisions old, requires a full search. ClickHouse
merges that leave rows unchanged keep pages valid. Deleted snippets can remain
in old cache files until the same search overwrites them or the cache is
trimmed. Read-only SQLite and hosted or borrowed PostgreSQL views read directly.

### Usage cache divergence

SQLite and native PostgreSQL aggregate usage APIs read persisted,
timezone-specific daily rollups. After a restart, Usage reuses priced rows; a
later push refreshes changed sessions and their snapshot peers on the next read.
Pricing changes rebuild affected prices during reads. Pushes do no cache work.
Per-session detail continues to read archive rows. On SQLite, combined usage
for a session and its subagents reads `usage_facts` for sessions whose facts
are current and archive rows for the rest. It reads all rows from the archive
if the cache isn't open yet, its manager is busy, the cache fails, or no reader
connection comes free within about a second. It never fills the cache.
PostgreSQL and ClickHouse read their own stores.

On SQLite, the conversation header's cost sums saved daily rollups when every
session's facts are current. A session whose rollups are missing, stale, or
can't give its exact cost by source is read from its facts instead (see
`CurrentSessionTotals`). This read never builds rollups. Combined usage with
token counts doesn't use them.

PostgreSQL stores its disposable cache under the configured data directory,
partitioned by a credential-free target fingerprint and the change journal's
table identity. SELECT-only roles can use journals upgraded by a current writer.
Hosted and borrowed transaction readers, CockroachDB, and connections without a
usable journal retain direct reads. A journal installed later enables persistent
reuse without a server restart. If a cache attempt fails while the request is
active, the existing direct PostgreSQL read supplies its result or error.
Failure to create the cache directory uses temporary storage. Pairwise retains
its exactness fallback and can make two extra filtered cache reads. Plan usage,
per-session details, and Activity retain their existing read paths.

A first bounded visit fills candidate sessions for its date window. Widening the
window adds missing sessions. Only a complete, verified all-history read can
establish global journal coverage; later covered reads replay changed sessions
and missing installs. On SQLite, the first build and repricing can take longer
than warm reads. Native PostgreSQL serves its direct read instead whenever the
cache lacks current coverage for the timezone, the catalog or account generation
changed, or the refresh exceeds the limits below. A read normally refreshes up
to 64 changed or missing sessions. For ranges without a start date or spanning
at least one year, it can refresh up to 2,048 sessions if they represent at most
a quarter of live sessions and contain at most 200,000 messages and usage events
combined. A [background worker](background-work.md#usage-cache-backfill) handles
larger updates and claims coverage for the timezone. Cache format 24 converts
SQLite caches from cache formats 21 through 23 and keeps their facts. Formats 21
and 22 rebuild daily rollups once; format 23 keeps them. Older formats and
corrupt or incompatible caches rebuild. A copy failure leaves the old cache for
a retry on the next launch. Both implementations are co-maintained under the
same behavior contract: daily usage, top sessions, billed session counts,
relaxed matching counts, and per-session usage must remain observably equal. The
`pgtest` complete-result parity fixture is the acceptance boundary. Track the
PostgreSQL-native optimization in
[issue #1451](https://github.com/kenn-io/agentsview/issues/1451).

The usage cache filename is derived from its format version and the archive
`database_id`. A format or database-ID change selects a new generation; it does
not migrate or rewrite the archive. Facts contain only message- and
usage-event-derived data. Aggregate fingerprints bake session `agent`,
`started_at`, `project`, `machine`, `git_branch`, `group_key`, the cron label
derived from `session_name`, `is_automated`, and `user_message_count`. Those
fields determine deduplication, day bucketing, grouping, and the filter
dimensions of stored day totals. Journaled changes rebuild the session's rows
and totals; a separately named trigger journals `session_name` changes on
grouped sessions so older writers' trigger rebuilds leave it in place. Warm
daily reads filter totals in SQL and read per-session rows for authoritative
costs and dedup exceptions. Warm Top sessions rank session or group units in
cache SQL and use installed group labels. Only returned individual sessions load
archive names. Session counts group ordinary daily rows in SQL and add surviving
owners. Termination and `active_since` filters still use the archive snapshot.
Do not widen or narrow this live/baked boundary implicitly.

The cache format version is also the extractor compatibility version. Bump
`UsageCacheFormatVersion` whenever fact extraction, `priceUsageFact`, web-search
fees, deduplication, rollup semantics, or query-time model canonicalization
change. Add a record in
`internal/db/usagedb/testdata/usage-cache-format-digests` for each format bump.
If this PR added the record, replace it when its output changes; otherwise bump
the format and record the new digest. The digest covers stored facts and daily
rollups for the fixture; add a case when new usage behavior needs another input.
Each rollup install records the distinct
`(provider, reported model, canonical model)` lookups its daily rows used, and a
full-path read re-resolves only those against the current catalog. A catalog
digest change sends reads through that path until a coverage pass claims the
timezone with the new digest. The pass rebuilds only sessions whose lookups
resolve differently; `updated_at`-only refreshes rebuild nothing. Do not add a
write-only extractor-version metadata key.

Deduplication groups are classified per group at rollup build time. A group is
finalized into daily rows only when its resolution provably cannot vary with the
query window or live filters: every member shares one source session and one
local date, general (`source:`/`usage:`) groups additionally share one model and
headless state, no member links snapshot and general dedup, no member carries a
Copilot authoritative cost, and the group's identity appears in no other cached
session (nor, for usage keys, in the Cursor fact store). Only the remaining
irreducible groups go to the timezone-specific exception tier that resolves
narrow rows at read time, preserving the window-scoped dedup semantics. Cursor
facts stay entirely on the exception tier. Because query windows are whole local
days, a single-date group is inside or outside any window as a unit.

Cross-session identity checks are conservative and served by dedicated
`usage_facts` identity indexes, not a membership table. Whenever a fill, Cursor
batch, or deletion changes the set of dedup identities a session (or the Cursor
store) contributes, it must, in the same cache transaction, delete the timezone
rollup installs of every other session holding a changed identity; rollup
installation re-verifies inside its transaction that no finalized identity
gained an outside member and, when one did, reclassifies against the newly
committed facts rather than failing the caller. A finalized daily row must never
survive gaining a sibling. The daemon requeues invalidated sessions after commit
and rebuilds their rollups; CLI writes leave rebuilding to the request.

Treat a usage-cache file as identifiable only after both its SQLite
`application_id` and `usage_cache_metadata.cache_kind` match. Filename matching
alone never permits deletion or replacement. Lease-aware generations hold a
shared cross-process lease for every open SQLite pool; retirement requires the
exclusive lease plus a fresh application-ID, cache-kind, protocol-version,
format-version, and source-database-ID check against the exact filename. Keep
the lease file after retirement so a racing opener cannot lock a replacement
inode. Preserve pre-protocol generations because an older binary may hold an
idle handle without a lease, and preserve generations newer than the running
format so a downgraded binary does not force the newer one to rebuild. If
persistent cache storage is unavailable or the current generation is
incompatible, use the same schema and query path in a process-owned temporary
file and warn that the cache will rebuild after restart.

SQLite Activity reports read usage from `usage_facts`. Their hourly buckets and
Copilot session-cost allocation need each row, which daily rollups drop. Before
taking its bulk read, a report captures every live session with usage inside its
padded usage bounds and fills their facts, the way the Usage page does. It then
reads the candidate sessions' token facts, plus Claude snapshot peers from other
captured sessions, through parallel cache reads, and runs the shared survivor
selection and pricing on them. `activityReportUsage`, the raw archive row path,
stays as the tests' oracle; reports must match it exactly.

Usage reads are exact. A cold aggregate request fills facts, builds the required
timezone rollups, then reads them in one pinned cache transaction. Without a
trusted timezone claim, verify every candidate session's facts fingerprint,
exact baked metadata, per-session pricing identity, resolved rate hashes, and
Cursor high-water mark. With a trusted claim, refresh journaled sessions and
invalidated installs, and verify coverage and concurrent installs in the pinned
cache transaction. Covered daily totals read ordinary usage from day totals and
load only window exception owners and matching authoritative sessions. Covered
Top sessions skip discovery; other window reads use date indexes. Without a
claim, enabled backfill starts coverage. After conflicts, daily totals and Top
sessions retry once with a fresh journal capture; further conflicts and other
reads use the full path. A result is no older than the archive snapshot captured
when the read began, and may be newer for a session whose facts were refilled
meanwhile. A session confirmed deleted during fill is dropped from the request.
`cached_at` is diagnostic only.

The layers are kept apart so a live archive cannot veto a read. A fill reads one
session's facts and that session's source version inside a single archive read
transaction, installs both together, and reports the version it actually read,
which may be newer than the one the caller asked for. Rollup aggregation then
reads committed facts out of the usage cache only; it never touches the archive,
so an append landing mid-build cannot abort it. An install is stale when the
fact versions it was built from differ from the ones the cache now holds, and
only those installs are rebuilt. Sessions written during a build are refilled by
their own mutation notification and appear in the next aggregation, so staleness
of a few seconds is expected and intended. Do not reintroduce a whole-snapshot
recheck against the archive: validating a snapshot against a source that changes
one session at a time livelocks the request.

Refills retain token-message histories when the archive generation proves the
existing messages unchanged, the install revision matches, and no activity-only
facts or usage events exist. They seek past the saved message ordinal and
normalize only appended messages. Message triggers maintain
`sessions.usage_generation`. Edits and deletes rotate the generation. A
backdated fact timestamp, an appended activity-only fact, an edit, a deletion,
or a usage event falls back to complete extraction. Claude suffix replacement
and late Codex usage updates also use complete extraction.

Full resync suspends the generation insert trigger,
`messages_usage_generation_insert`, in the replacement archive during the bulk
load. Any row trigger on `messages` makes SQLite stage every multi-row insert
through a temporary table. With the search triggers already dropped, this
trigger alone added about half to message insert time on a synthetic
400,000-message resync. While it is suspended, an insert before an existing
ordinal does not rotate the generation, and new sessions get none. Before the
swap, `RebuildBulkImportIndexes` must reinstall the trigger and give every
session a new generation in one transaction. A failed restore aborts the swap
like a failed index rebuild. This discards only append prefixes cached from the
replacement during the load: the replacement has a new database ID, so it starts
with an empty usage cache. Live archives never suspend the trigger.

Full extractions compare facts in bounded batches against one read-only cache
snapshot and spool only changed or new rows. Comparison requires the expected
install revision; installation checks that revision again. Complete per-session
fact counts remove obsolete tails, and identity invalidation compares the
complete cache before and after install. Each fact kind uses its own fixed index
range, so a token-message append keeps activity and event rows at their existing
positions. Existing mixed sessions move their activity and event rows once, on
their next refill.

Timezone rollup identity includes both the resolved zone name and its rule
fingerprint. Cache-generation retirement cancels detached work immediately but
keeps immutable coordinator pointers and the cache database alive until active
query, backfill, fill, and rollup leases drain.

`sync_marker` is a fingerprint component, not a monotonic version: its trigger
recomputes the maximum of mutable timestamp fields, so it can decrease. A fill
must read the full source fingerprint in the same transaction as the facts it
installs. Do not compare fingerprints for ordering, and do not skip a refill
because a cached fingerprint merely looks newer.

### Activity report index

SQLite keeps each session's activity runs in memory per session and range start,
within a 128 MiB budget that also counts each entry's overhead. A run is a
stretch of touching pieces of one session with one model, each already capped at
the idle gap and trimmed against the session's earlier activity, as
`activity.SessionRunsBuilder` derives them from the pairing scan's candidates. A
report sweeps the runs through `activity.BuildRunArtifactsWithSurvivorUsage`, so
a refresh pairs only the sessions whose entries miss and sweeps far fewer
intervals than candidates. On a scratch archive of 100,000 sessions and 2.6
million candidates over seven months, the kept runs took 73 MiB, and a refresh
with ten changed sessions spent 163 ms pairing instead of 106 s and 168 ms
sweeping instead of 949 ms. The first report after a start still pairs every
session.

Each entry also keeps the window's counted user and assistant messages. A
message stored at a whole microsecond with an offset from -13:59 to +14:00 keeps
only its time, because the message counter's padded stored-string bounds pick
the same messages as the range does; any other message keeps its stored
timestamp. A report counts messages from those entries, so it never reads
messages a second time. A week report then a month report keep separate entries
for their range starts. Entries run to `max(EffectiveEnd, RangeEnd)` and remain
valid while the transcript revision and session creation time match. The
candidate stream leaves out candidates that start at or after the effective end
floored to microseconds, so runs keep one bit per piece that says whether an
earlier piece trimmed it, and clipping keeps a trimmed piece that starts in that
microsecond. Reader swaps clear the entries and reject stores from earlier
generations. A report whose new entries alone exceed the budget stores none of
them. Warm reads still load session revisions.

Activity session selection checks terminal tool-execution events even when a
session's `ended_at` predates the report. Keep the partial
`idx_tool_result_events_terminal` index on `(session_id, timestamp)` aligned
between SQLite and PostgreSQL. It includes completed and errored executions with
non-null timestamps, so the lookup can skip unrelated result payloads and seek
directly to the report's lower bound.

The next writable SQLite open or PostgreSQL schema setup builds the index once
for existing archives. PostgreSQL push must also detect its absence before
taking the schema-current fast path. Creating the index scans existing tool
results and can delay that first startup; it does not require a session resync.

SQLite pairs activity and counts messages in one read of every timestamped
message in selected sessions through `idx_messages_velocity` on
`(session_id, ordinal, role, timestamp, content_length, model, is_system, source_subtype, source_type)`.
The index covers that read, so it never loads message rows, which carry
kilobytes of content, thinking, and dialogue text. On a 1.7 million message test
archive the index takes 99 MiB, 10 MiB more than its older five-column form, and
a busy week's pairing reads 41 MiB instead of 1.8 GiB. Writable opens widen the
older form after column migrations and log that startup is waiting; the rebuild
took about 6 s on that archive and needs no parser resync. Read-only opens use
whichever form the archive has. PostgreSQL keeps the five-column index.

The terminal candidates query and the message read need no result of each other.
When a bulk-read slot is free, SQLite runs the terminal query on it beside the
message read; otherwise it runs the two in turn. PostgreSQL runs them together
on its pool, with the message read split into one slice per 4,096 sessions, up
to two; a read snapshot shares one transaction, so there they run in turn. Both
then derive each session's runs on every available core through
`activity.DeriveSessionRunsInParallel`, which gives the runs the merged
candidate stream gives.

The terminal candidates query names `idx_messages_assistant_model` with
`INDEXED BY` for its prior-model lookup. The wider velocity index also covers
that lookup, and SQLite can otherwise choose it and step back through every
earlier message of a transcript that records no model.

SQLite keeps completed Activity reports in memory with a 128 MiB estimated-size
budget. Entries use `database_id` and `usage_pricing_revision` as their version.
The `usage_session_changes` journal invalidates an entry when a selected session
or an in-window Claude peer changes; a changed project identity map also
invalidates it. Partial reports, read-only archives, and reports filtered by
active, stale, or unclean termination status bypass this cache.

SQLite and native PostgreSQL track the inputs to Tools, Velocity, and Signals
with separate change tokens. A score-only edit refreshes Signals while Tools and
Velocity remain reusable. SQLite and native PostgreSQL save these results per
selection and timezone; hosted PostgreSQL reads them fresh. The entries share
the existing 256 MiB Trends disk budget. PostgreSQL also retains finished
Signals in memory. Active-since selections are not saved.

SQLite invalidates Trends with its usage and analytics revisions. PostgreSQL
uses its session journal, hosted PostgreSQL uses its tenant identity, selection,
and corpus revisions, and ClickHouse uses session and message row identities.
Read-only archives and reports filtered by active, stale, or unclean termination
status bypass this cache.

PostgreSQL keeps ongoing Activity reports' per-session activity and raw usage
inputs in memory with a 256 MiB estimated-size budget. Each session keeps its
runs and the ascending times of its counted user and assistant messages, derived
from one pairing over all time: the candidates a report range leaves out are
ones the aggregator rejects for that range anyway, so one entry serves every
effective end of the slot. The usage change journal invalidates changed sessions
and their matching snapshot peers. Tool events are not journaled; a tool event
change reaches PostgreSQL through a push that also changes the session's
`transcript_revision`, which the journal records. Each visit selects sessions,
pairs only sessions without an entry and sweeps the runs. It retains survivor
prices and pricing metadata within the same budget. A changed input or price, a
clock rewind, or the clock passing a usage row rebuilds the survivor prices.
When those prices exceed the budget, the raw inputs remain eligible for reuse.
Before survivor prices were retained, a scratch database of 100,000 sessions and
2.6 million candidates over seven months used 71 MiB for kept activity. A
refresh with ten changed sessions spent 90 ms pairing instead of 3.2 s and 209
ms sweeping instead of 1.0 s. Journal replacement, a changed gap cap, and
unavailable or regressed revisions rebuild the inputs. Large change sets use a
full read, and inputs above the budget aren't retained. Hosted stores and
transaction views use their existing reads.

### PostgreSQL push preparation indexes

`idx_sessions_data_version`, `idx_sessions_parentless_workers`, and
`idx_sessions_source_missing` bound the parser-version check and empty repair
queries. `idx_sessions_id_tail` serves
[raw session ID lookups](#raw-session-id-lookups). Owner preparation installs
missing indexes automatically. Each first build scans `sessions` and blocks
writes until installation commits. Restricted publishers keep writing before
owner installation, using the existing queries until the indexes are available.

### PostgreSQL push batches for new sessions

A push writes sessions in transactions of up to 50. Within each transaction,
sessions PostgreSQL has no row for are written with pipelined pgx batches
(`newSessionBatch`), so a first load costs a few round trips per 50 sessions
instead of about 20 per session. The batch reuses the sequential writers and
their SQL. It skips only reads that cannot find anything for a session with no
row: the ownership check, the pin snapshot, and image text, because those tables
reference `sessions`. The existence check, exclusions, and published commit
links (which can outlive their session) are read once per transaction.

Sessions keep their order within the transaction. Queued statements are sent
before any session that takes the sequential path, because a session's upsert
can read rows an earlier session wrote, such as a Codex thread's trash state.
The batch also sends early once it holds 8 MiB, even partway through a
transcript.

The batch confirms that each session was still new when written. Its session
upsert is insert-only (`pgSessionWriteOptions.InsertOnly`), so a row another
push created after the existence check reports no affected rows instead of being
overwritten without reconciling its pins, image text, and commit links. The last
batch also checks that no exclusion applies to any of the sessions' tombstone
IDs, as the sequential path does after its upsert.

Sessions with changed transcripts or usage events, sessions an exclusion or
ownership conflict may apply to, explicit transcript rewrites (`--full`), and
usage-only archives keep the sequential path. Existing owned sessions whose
transcripts and usage events already match PostgreSQL use `existingSessionBatch`
(`internal/postgres/push_existing_session_batch.go`): batch preload queries
pipeline over pgx (`runPGBatchQueries`), child tables are compared in Go against
preloaded PostgreSQL rows rather than relying on `RowsAffected`, and only the
session upsert plus differing child-table writes are queued. `finish` verifies
the trailing batch exclusion check and re-checks ownership for any zero-affected
upsert before commit. If any batched statement or verification fails, the
transaction rolls back and is rewritten one statement at a time, which applies
the usual per-session error handling; a session that fails this way is retried
alone, batched and then sequentially. The batch's writers report zero affected
rows for every queued statement, so `newSessionBatch` queues only new sessions
and `existingSessionBatch` derives child-table changes from preloaded state
rather than affected-row counts.

Incremental pushes checkpoint committed session fingerprint hashes every 15
seconds and on early exit (`pg_incremental_push_progress_v1`, pinned to
`database_id` and scoped per target and project filter) so an interrupted
multi-batch pass resumes from persisted progress rather than restarting from
zero, and clears the checkpoint atomically in `savePushState`. `pushBatch`
retries transient dropped-connection errors (`57P01`, `57P02`, `57P03`, `53300`,
Class `08`, `pgconn.ErrConnClosed`, `pgconn.Timeout`, PG-read `EOF`,
`ECONNRESET`, `driver.ErrBadConn`) with exponential backoff up to 90 seconds
while `ctx` stays active instead of failing the run or splitting into
single-session retries. Local SQLite read errors and JSON decode errors are
never classified as transient PG connection errors.

### PostgreSQL upgrade backfills

Do not force a full PostgreSQL push (`applyBackfillRequirement`) to populate new
columns or metadata tables after an upgrade. Existing sessions currently use
per-session reconciliation statements, so forcing a full push on a
50,000-session archive over a remote link blocks incremental pushes for hours.

Instead, add a targeted pass in `internal/postgres/push_backfill.go` that runs
after the incremental push finishes (so new and changed sessions reach the hub
first), updates only owned in-scope rows with batched SQL, respects project
filters and exclusions, and records its own completion marker. Keep
`fullPushBackfillKeys` frozen to the existing legacy keys unless a change cannot
be expressed without full archive reconciliation, and add a differential
`pgtest` proving parity between a forced full push and the targeted pass.

### PostgreSQL schema step reuse

A push starts with a schema step that checks every table, column, and index the
push needs and runs data repairs. One `Sync` runs it once and remembers that in
`schemaDone`. The daemon builds a new `Sync` for every push request, so
`ensuredSchemas` also records, per push target, a summary of the target schema
after the step: relations with their columns or index definitions, constraints,
triggers, functions, extensions, and their object IDs. A later `Sync` in the
same process reads the summary, and while it matches, skips the schema probes
and DDL. It still runs the data version check (`CheckDataVersionCompat`),
because another machine can push rows in a newer format without changing the
schema. It also still runs the data repairs (`runSchemaDataRepairsPG`), because
pushes since the step can leave rows they fix, such as sessions awaiting the
automation audit. A full push, a missing push marker, or a failed push forgets
the record, so the next push runs the whole step. A step whose optional setup
fails, such as an index the role lacks privilege to create, records nothing, so
the next push retries it.

### Raw session ID lookups

`FindSessionIDsByRawSuffix` resolves a raw ID such as a bare Codex thread UUID
to stored IDs like `codex:<uuid>` or `host~codex:<uuid>`. Every match shares the
raw ID's tail, the text after its last `:` or `~` (`db.SessionIDTail`), so each
backend filters on that tail before it checks the exact suffix forms:

- SQLite and PostgreSQL index the tail expression as `idx_sessions_id_tail`. The
  query must repeat the indexed expression exactly. PostgreSQL installs it as
  a [push preparation index](#postgresql-push-preparation-indexes), so a
  restricted publisher keeps pushing and lookups scan until an owner installs
  it.
- ClickHouse keeps an `id_tail` bloom filter skipping index on `sessions`. The
  candidate subquery reads with `final = 0` because FINAL widens each matching
  granule to every overlapping key range in other parts. The outer read
  applies FINAL by primary key.

`internal/dbtest` `AssertRawSuffix` checks the same cases on every backend.

### Usage archive indexes

The usage cache discovers bounded-window candidates through
`idx_messages_usage_timestamp` and `idx_messages_activity_timestamp`, then
extracts each selected session through the index-only
`idx_messages_usage_session_covering` scan. The global activity index is for
usage-cache candidate discovery, not the Activity report; Activity pairing
continues to avoid a global timestamp scan. Keep these indexes narrow except for
the single session-keyed covering index that carries `token_usage` and the
stored usage counters.

Discovery collects distinct session IDs per bounded timestamp range before
checking `sessions`, so each session is looked up once per range.

Usage events are found by time through `usage_events.occurred_at_us`: the
event's `occurred_at` text as UTC Unix microseconds, set on every write and NULL
when the text is blank or does not parse. Range reads seek it through
`idx_usage_events_occurred_us`. Text that does not parse keeps the padded text
range through the partial index `idx_usage_events_occurred_unparsed`, so a
report still places it on the day its date prefix names. `occurred_at` stays the
record that exports, fingerprints, and replica pushes read. The writable open
that adds the column fills it in the same transaction. The usage change and
conversation usage triggers watch only the recorded columns, so the fill
publishes nothing. Data version 180 requires no reparse; it keeps older binaries
from writing rows without the column or querying the text index it replaced.

Changing any of these index column lists rebuilds the affected archive index on
the next writable open, before HTTP readiness, and must log that startup is
waiting for the migration. Read-only opens require the current indexes and may
therefore reject an archive that has not first been opened by the matching
writable version. Treat this as executable/archive version skew, not as a reason
to mutate the archive from a read-only command.

Full resync drops these indexes in the temporary database during the bulk load
(the FTS trade: one post-load build instead of per-row B-tree maintenance) and
must rebuild them before the swap; a failed rebuild aborts the swap because
read-only opens require the indexes. The same drop and rebuild suspend and
restore the usage generation insert trigger; see
[Usage cache divergence](#usage-cache-divergence).

### Message usage counters

Usage SQL reads each message's output tokens and billed web searches from
`messages.usage_output_tokens` and `messages.usage_web_search_requests`. Every
message write fills them with `usagefacts.ParseTokenUsage`, the parser the Go
usage code reads with. Do not extract them from `token_usage` in read SQL.
Copies made in SQL, such as the orphan copy during resync, fill them with the
`agentsview_usage_output_tokens` and `agentsview_usage_web_search_requests` SQL
functions, which compute the same values.

An archive written before these columns existed gains them on its next writable
open. A daemon fills existing rows after listening, using a cursor in `stats`. A
temporary reserved range in `user_version` makes older builds reject the archive
until the fill ends. Non-daemon opens finish the fill before returning.
PostgreSQL stores the same counters at push.

### Sidebar tree index

The sidebar's recursive child lookup and parent-only lookups share
`idx_sessions_parent`, which starts with `(parent_session_id, is_automated)`
and excludes null parents. Add new sidebar row fields to this index so the
tree walk can return them without fetching each descendant by ID. Keep the
teammate expression identical in the query and index to avoid reading first
messages.

Add new root filter fields to `sessionMessageCountIndexColumns`. The project
and branch, agent, and machine indexes share those fields. Let SQLite choose
among them without forcing an index. Keep `idx_sessions_project` narrow so
title search can skip opening messages outside the result page.

Session saves rewrite these wide indexes, which slows sync. Add a field or widen
an index only when a measured list-read gain justifies the measured sync cost.

Writable opens widen the parent-only form that `schema.sql` creates,
after column migrations, and startup gathers its statistics.
Bulk imports retain the index, and widening it needs no parser resync. Read-only
opens use whichever form the archive has until a writable open widens it.

SQLite's recursive session-tree steps, including unpaged sidebar and session
list queries with children, put the tree first with `CROSS JOIN` so each queued
row seeks its children. When few sessions have parents, startup statistics
otherwise move a sessions scan outside that per-node lookup.

PostgreSQL keeps `idx_sessions_parent` on `parent_session_id` alone. The wider
SQLite index lets each recursive child lookup seek both `parent_session_id` and
`is_automated` instead of filtering rows found by parent alone. PostgreSQL
filters `is_automated` while it uses the parent-only index.

Hosted PostgreSQL sidebar pages resolve contextual raw parent links and legacy
parent edges once per statement. Root orphan checks and recursive child joins
use that query-local edge set without changing parent identity or visibility.

### Dashboard metadata index

SQLite retains per-session Dashboard Tools contributions on disk and uses
`tools_generation` to refresh sessions when tool calls change. Relevant call
writes set the token to null once; a refresh assigns a new token before reading
the session's calls. Message model, timestamp, and ordinal edits invalidate
saved Tools contributions through `usage_generation`. Date ranges, projects,
and other session filters share a file. Each session records the earliest date
counted. Recount it when the requested range starts earlier. Timezone, model,
tool category, metric, and hour or weekday filters change the counts and use
separate files.

Tools reuses these files after an update. Raise `toolsPartsVersion` whenever
the shape or meaning of a saved row changes. Each file is capped at 128 MiB,
and all `sqlite-trends` entries share a 256 MiB budget. Read-only archives and
disabled disk storage use the direct reader. SQLite also keeps the latest
timezone's dashboard parts in memory under an estimated 64 MiB budget,
evicting least recently used sessions first.

SQLite's summary and tool analytics can read model names and message timestamps
through `idx_messages_analytics_metadata` on
`messages(session_id, id, timestamp, model, ordinal)` without loading message
body pages. The next writable open builds or upgrades this index and logs that
startup is waiting for the message scan. Existing rows are preserved; no parser
resync is required.

Tools reads `tool_calls` through `idx_tool_calls_session_category`, whose
columns cover the query, so SQLite doesn't read stored tool output. Add any new
`tool_calls` column the query reads to that index. Tools, Recent Edits, and
Recent Reads force `idx_messages_analytics_metadata` because, on large archives,
SQLite can choose rowid lookups that read message bodies. Check the index's
columns before forcing it: daemons build or widen both indexes after they start
serving, and read-only archives may lack them. Tools requires every current
column; Recent Edits and Recent Reads require only `ordinal`.

`tool_call_files` copies the metadata of each tool call that has a file path,
plus its message's ordinal and timestamp, so SQLite can find and rank Recent
Edits and Recent Reads from one covering index. Triggers on `tool_calls` and
`messages` keep it current. The one-time copy of existing calls commits in
batches and saves its position, so it releases the writer between batches and
resumes after a stop. Both views use the older query described above until it
finishes and `idx_sessions_file_activity` exists; project-filtered requests
narrow sessions first and join `tool_call_files` through
`idx_tool_calls_session_category` when that index also exists.

Writable opens and completed bulk index builds ask SQLite which tables need
statistics with `PRAGMA optimize = 0x10013`. They also check for full indexes
whose saved counts differ by more than 10× after an interrupted refresh.
They analyze missing indexes and confirm growth above 10× using the message
total. For other tables, count rows only if the highest row ID allows that
much growth or the table has no row IDs. Shrinkage alone waits for a full
resync.

On growth, refresh partial indexes first, then full indexes more than 10×
behind. Analyze tables without a rowid or a full index as a unit. Limit
samples to 500. The daemon checks growth on a reader and releases the writer
between scans. Discovery, each scan, and the final reload each get ten
seconds. A timeout retries only that step with 10% more time.

Skip `*_fts_data` tables during analysis. Afterward,
the writer raises small `*_fts_data` row estimates and reloads statistics so
FTS5 segment deletes keep using rowid searches as an empty archive grows. Full
resync defers this index during import and rebuilds it before the replacement
archive is installed. Read-only opens do not create indexes or collect
statistics.

### Text matching rule

In a local SQLite archive, the web UI's searches ignore letter case and accents:
session search, session titles and project names, and the branch and Recent
Edits path filters. They compare `textmatch.Fold` of the query and of the text.
Only Latin and Greek letters lose every accent: `ё` matches `е`, but `й` doesn't
match `и`.

The message, CJK message, and session title indexes store folded text. Content
search folds the query words it looks up there. Its snippets for session search
come from the text as stored, since FTS5's token positions belong to the folded
text.

When kit changes the fold, `TestTextFoldRuleMatchesIndexVersions` in
`internal/searchtext` fails. Bump the index versions in the same change as the
test's hash.

### Substring search index

Substring and regex content search narrow their message and thinking branches
with two FTS5 tables that use the built-in `trigram` tokenizer:
`message_trigram_fts` over `COALESCE(dialogue_text, content)` and
`thinking_trigram_fts` over `thinking_text`. Both read from the
`message_trigram_source` view and store `detail='none'` and `columnsize=0`, so
they hold only message IDs per three-character sequence, about a fifth of the
indexed text. Each field gets its own table because a `detail='none'` table
cannot filter by column; `detail='column'` measured nearly three times larger.

Candidate selection and body checks share one snapshot. The message and thinking
branches keep candidate lists of up to 16,384 IDs in temporary tables. Above
1,024 IDs, `+m.id IN` directs SQLite to read each session batch before testing
the candidate list. Larger lists use a `+m.id IN` index subquery if they contain
at most a quarter of scoped messages; otherwise the branch scans. Tool branches
use lists with at most 4 million IDs and at most a quarter of their scoped
source rows. A fill may include one extra ID to detect overflow. The index only
narrows candidates. A search intersects the listed IDs for the pattern's
sequences, up to 32 of them. Substring search uses `LIKE` to check each row.
Regex search intersects index lists for required literals and filters every
source with NUL-safe `instr`; Go's regex engine decides the final match. The
filter folds case only for case-insensitive literals. A regex with alternatives
(`foo|bar`) uses the index only when every alternative requires literal text of
at least three characters; otherwise the search scans. Each alternative uses up
to 32 of its trigrams. The filter keeps at most eight literal combinations. A
part that would push past eight is left out, while earlier parts still narrow:
in `(foo|bar)(baz|qux|quux)(one|two)`, the first two groups make six
combinations and the third group is dropped. The tokenizer folds case for every
script while `LIKE` and `lower()` fold only ASCII, so the index returns a
superset and results stay identical to a scan. Patterns shorter than three
characters and single-session searches keep the scan. Message and thinking
branches also scan when their index lists more than a quarter of the messages in
the scope's sessions. A capped count of the listed IDs makes that choice; it
stops as soon as the share is passed. Substring search also indexes tool input,
call result, and result-event text in separate contentless-delete trigram
tables. Each field scans when its global candidate count exceeds 4 million or a
quarter of the source rows in scope. Regex search continues to scan tool text.

Substring, word, and regex search read the scope's sessions in batches, newest
first in the result order, and stop after the batch that fills the page and its
next-page row. The first batch holds sessions totaling 2,048 messages and each
later batch doubles that. Results sort by session recency, then session ID, then
position, so a session's rows never split across batches and the batches
together return the same rows in the same order as one query. A walk that
reaches the last session counts every exact match, which word search needs to
offset its ranked results. The message and thinking branches test the batch's
session list before the body filter, because SQLite checks conditions in the
order written and the index candidates otherwise load bodies from sessions
outside the batch.

Terms search uses `message_trigram_fts` under the same share rule per term. When
the index lists any term, the query starts from the messages it lists for the
first such term. It finds each message's exchange from the nearest eligible user
message at or before it and the next one after, checks the other terms against
that exchange's messages, and joins bodies only for the page. When the index
lists no term, the session prefilter finds the sessions where each term occurs
and the query groups every message of those sessions into exchanges. Both
queries must return the same rows; `TestSearchContentTermsAnchorMatchesScan`
compares them. ASCII terms use SQLite `LIKE`; terms containing non-ASCII text
use Go's Unicode lowercase matching. Term de-duplication uses the same lowercase
mapping and keeps the first spelling unless a later one is non-ASCII, so the
matcher never depends on term order. The trigram tokenizer and `LIKE` do not
share all of Go's Unicode case mappings, including dotted I, Kelvin sign, and
case pairs newer than SQLite's fold table. An ASCII term indexes every trigram;
any other term indexes only runs of runes whose whole Go case class SQLite folds
to one token (`termsTrigramSafe`, checked against SQLite for every rune), and
scans when it has no such run.

Triggers keep both tables current on message insert, delete, and edits to
`content`, `dialogue_text`, or `thinking_text`. Bulk session deletes remove a
session's entries in one statement each and suspend `messages_trigram_ad`, as
they do for the other FTS indexes. `DropFTS` and `RebuildFTS` drop and rebuild
the index with the other FTS tables during a full resync, and searches scan
while it is absent. Claude.ai and ChatGPT imports drop it on the live archive,
so a search that chose index filters before the drop gets a missing-table error;
it reruns once and scans.

The first writable open builds missing message indexes for an existing archive.
The daemon builds them in the background instead, in short transactions, so
other writes wait for one batch. It fills tables under temporary names and
renames them at the end, so a search sees no index or a complete one. The
triggers on the temporary tables skip messages after the saved position, and a
stopped build continues from there. Every message needs a row, even without
text, because FTS5 reports corruption once more rows are deleted than were
added.

The daemon's first import drops the tool index and, while the archive has no
sessions, the message and thinking indexes, and queues their build when it ends.
Substring, terms, and regex searches scan until then. Word search uses
`messages_fts`, which stays current. A killed import needs no other repair.

Daemon startup defers the tool index build and scans tool text until its
separate ready marker is written. A pending scoped reparse keeps an existing
index and its triggers, and defers building a missing index until the reparse
finishes. The daemon then builds the index between syncs. Workers leave an
incomplete tool index for the daemon to build.

The build yields the writer between batches. A batch holds at most 1,024 rows, 1
MiB of rows under 8 KiB, and 64 MiB of rows of 8 KiB and larger. SQLite indexes
small rows directly. For large rows, Go first packs each row into a short string
that holds each distinct trigram once, so SQLite tokenizes each trigram only
once. A batch ends once its packed text reaches 1 MiB, so rows that barely
shrink keep each writer hold short. Packing works only because the index uses
`detail='none'` and serves as a candidate filter that search checks against the
real text. Packed rows add trigrams that contain U+0001, so a query that
contains that character can return extra candidates, which the content check
removes. Rows shorter than three characters produce no trigrams and are skipped.

When a packed row is at least 64 KiB, the build raises that FTS5 table's
`hashsize` to 12 MiB and `automerge` to 8, so FTS5 does not flush segments in
the middle of a row. Before it marks the index ready, it restores the defaults:
a 1 MiB `hashsize` and an `automerge` of 4. Writes maintain each table through
triggers. A restart resumes an incomplete tool index from its last committed
batch. Tokenizing costs about 2.7 times the porter FTS index, near 30 MB of
message text per second. Read-only opens use the index when present and scan
otherwise. Hand-built legacy schemas in tests must drop `message_trigram_source`
and the index before rebuilding or narrowing `messages`, because the view and
triggers name its columns.

### Pull request link backfill

Upgrading an archive from below data version 184 copies `pr_links` into
`structured_pr_links` inside the version transaction (touching only rows where
the columns differ) before `PRAGMA user_version` advances, so older binaries can
never overwrite derived links. Prompt and tool-call PR-link derivation queues a
durable cursor in `stats` (`pr_links_backfill_state`) and runs in 256-session
batches. Daemon opens (`OpenDaemonWithProgress`) defer the derivation until the
HTTP server listens; non-daemon writable opens complete any pending backfill
synchronously. Each batch refreshes the next candidate sessions under one writer
hold, writes only changed rows, and advances or deletes the cursor in the same
transaction. A restart resumes from the last committed cursor. Usage-only
archives skip derived PR-link backfill.

### Transcript usage identity

Token usage, Claude message/request identities, and source UUID participate in
transcript revision equality. Finalizing a streamed message can therefore bump
`transcript_revision` and `local_modified_at`, invalidate secret-scan freshness,
mark the session updated for read-progress/UI purposes, and enqueue the normal
artifact, recall, and PostgreSQL refreshes. Full resync reconciliation must
compare the same fields so incremental and resync paths agree. A no-op message
replacement preserves existing secret findings; changed transcript content
clears them for a fresh scan.

### PostgreSQL content search

PostgreSQL uses a GIN index on the dialogue text for natural keyword searches.
The query combines word forms in a single `tsquery`. The shared word and phrase
checks still determine the matches and ranking. PostgreSQL limits a `tsvector`
to 1 MiB. The index assigns messages over 256 KiB a marker that every query
includes, so those messages reach the word checks in full. Queries that need
Unicode word boundaries, mirrors without a valid index and roles subject to row
security keep the existing word search.

With `AGENTSVIEW_PG_CJK=1`, schema setup also builds an index for Chinese,
Japanese and Korean when PGroonga is installed. Readers check for a valid index
and use the extension schema's `&@` operator for CJK operands. The index
expression differs from the literal search expression because a default PGroonga
index can hide partial Latin matches from `ILIKE`.

For explicit `terms` searches, PostgreSQL and CockroachDB visit sessions in page
order, with top-level exchanges first. A window inside each session assigns
messages to the preceding eligible user turn on the same branch. Each exchange
must contain every literal. Only the requested page needs assembled dialogue. A
search with too few hits can visit the full scope. `TestPGTermsSearchParity`
compares exchange boundaries, scope and paging with SQLite.

### PostgreSQL usage change journal

PostgreSQL's usage change journal tracks session, usage, pricing, Cursor usage,
and project identity writes, including changes to source archives. Version 2
tracks account changes separately and records a history token for safe standby
reuse. Installation requires `CREATE` on the schema and `TRIGGER` on the watched
tables in addition to normal table access. See [PostgreSQL Sync](../pg-sync.md)
for installation locks. CockroachDB has no journal.

### PostgreSQL usage comparisons

PostgreSQL stores usage timestamps in UTC with microsecond precision, while
SQLite keeps the timestamp text that the parser produced. Before PostgreSQL push
compares usage events, it converts local timestamps to the same UTC microsecond
form, as it already does for messages and tool results. Both sides then sort the
encoded usage records, so the comparison does not depend on timestamp text or
row IDs. The SQLite archive and the usage cache keep the original text and
order.

A metadata-only push therefore leaves unchanged messages, tool calls and usage
events in place. When the transcript matches, accounting changes replace only
usage events. A changed transcript replaces messages and their tool calls and
results from the first changed message. A malformed local timestamp keeps its
original text in the comparison, so it never matches PostgreSQL and the push
reports the session as an error.

### Tool result summaries

`tool_calls.result_content` is a display summary derived from the call's
`tool_result_events` rows at sync time. When exactly one of a call's events has
content and the summary equals that content, the summary is not stored: the
column is empty while `result_content_length` still records the summary's size.
Empty events, such as timing-only `tool_execution` marks, don't count. That
pair, an empty column with a non-zero length, tells a reader to take the text
from the one event with content. Summaries over several content-bearing events,
summaries that differ from their event, calls with no content-bearing event, and
blocked categories store exactly what the parser produced. Load tool calls
through the message loaders, which refill the summary once events are attached;
a query that selects the column directly must apply the same fallback, and
PostgreSQL applies the same write rule so its tool-call fingerprints match
SQLite. Anyone reading the archive or a replica by hand sees the empty column
and must join the events table to recover the text.

### PostgreSQL frustration marker reads

Signals reuses counts in `session_frustration_counts` after a restart. Each row
pairs the session's committed row version and UTC `updated_at` with an
independent rules version. A saved count must match both the version selected
for Signals and the current session version at lookup. A mismatch triggers a
fresh count. Bump `frustrationMarkerRulesVersion` whenever the Go or PostgreSQL
frustration classifier changes a verdict. On startup, writable PostgreSQL stores
fill missing or stale counts after the Usage cache warms. A scan of two or more
uncounted sessions uses up to four concurrent pool reads. Concurrent scans share
a budget that reserves one connection for other reads in finite pools with at
least two connections. A scan then rescans in one statement if any session
version changed after its read, so every count comes from one committed state.
Borrowed transactions scan once. A cacheable Signals load scans misses once and
shares its report with matching requests. Other reads wait briefly for matching
startup fill chunks before scanning misses. Requests send scanned counts,
including zero counts, to one background writer without delaying the response.
At most one save waits behind the active save; when both slots are occupied,
later saves are dropped. A later startup fill can recompute counts missing from
PostgreSQL. PostgreSQL skips rows held by another writer, including concurrent
inserts of the same missing count, while CockroachDB uses its plain upsert. The
startup fill retries stale counts for a few passes. A sync overlapping a save
can leave a stale row; later reads reject that row and recount the session.
Closing the store cancels pending saves.

A read-only role reuses rows it can read and scans misses without saving them.
The table is optional for push. A missing table falls back to scanning. Hosted
adoption discards the derived table. Hosted stores and borrowed read
transactions use only the in-memory memo and scanning.

For sessions without a reusable count, PostgreSQL and CockroachDB read the
session versions and those sessions' prompts in one statement,
`pgFrustrationPromptsSQL`, with the session IDs as one array parameter
(`= ANY($1)`). A prompt made of ASCII and `signals.PlainPromptSymbols`, the
alphabet the [ClickHouse read](../internal/clickhouse-mirror.md#dashboard-facts)
also uses, is judged in SQL and comes back only when it is a marker, without its
text. Go judges the rest with `signals.IsFrustrationMarker`:

- prompts with any other rune;
- every prompt when the server encoding is not UTF8. The store reads the
  encoding on open and runs `pgFrustrationGoPromptsSQL`, which binds only the
  session IDs: PostgreSQL converts parameters to the server encoding before
  the query runs, and the alphabet pattern holds runes LATIN1 and similar
  encodings lack;
- plain prompts longer than 16 KiB after code fences are stripped, when a cheap
  bound cannot rule out the all-capitals rule.

The SQL follows `IsFrustrationMarker` step by step. Port it with these rules:

- PostgreSQL patterns are POSIX ARE and CockroachDB patterns are RE2, so use
  only syntax both read the same way. `\b` means backspace in ARE, and the ARE
  word escapes and `lower()` follow the server locale. Write word boundaries
  as `(^|[^0-9A-Za-z_])` and `($|[^0-9A-Za-z_])`, letters as ASCII case pairs,
  whitespace as the ASCII class `unicode.IsSpace` accepts, and non-ASCII runes
  as literal characters.
- Measure lengths with `octet_length`; Go compares bytes.
- Count matches with `cardinality(regexp_split_to_array(...)) - 1`. CockroachDB
  has no `regexp_count`. Cast numeric parameters, because CockroachDB does not
  infer their types.
- Prefer boolean `~` tests to `regexp_replace` over long text. On a 484 MiB
  fixture a boolean pass took about 1 s and a replacing pass 11 to 17 s, so
  counting every word of every prompt took 55 s against 6.6 s for the Go scan.
  The caps rule is therefore ruled out with a bound: all-capital words are at
  most the `[A-Z]{2,}` runs, and words of two or more letters are at least 32
  per match of 32 such words in a row and at least `FrustrationCapsMinWords`.
  The caps-run count divided by `FrustrationCapsMinWords` is tested first.
  When that bound is below the threshold, so is the exact ratio. SQL counts
  every word for unresolved prompts of at most 16 KiB, which covers typed
  prompts and short prompts after a fenced paste. Longer prompts use the
  32-word bound before falling back to Go. `translate()` is slower still (42
  s), so the SQL never uses it.

On a fixture of 2,500 sessions with 41,162 prompts (484 MiB of prompt text, 1.9%
of it outside the plain alphabet), one Signals load with an empty memo took 4.1
s instead of 6.6 s. It sent 15.8 MiB to Go instead of 485.5 MiB, and Go
allocated 139 MiB instead of 1.62 GiB, with the same per-session counts.

`frustration_sql_pgtest_test.go` compares the counts with `IsFrustrationMarker`
on hand-labeled edge cases and on a seeded random corpus, and checks which
prompts come back with text. Run it against CockroachDB as well when changing
the SQL.

## ClickHouse Replica

ClickHouse is a replica in the `storage.Replica` sense: the archive pushes into
it and `clickhouse serve` reads from it. Its push cursor lives in the mirror's
own metadata, which is why the docs below call the database a mirror.

- SQLite is the archive. `clickhouse push` writes ClickHouse. `clickhouse serve`
  queries ClickHouse for the HTTP API and UI. Vectors ride the same push:
  `vector_generations`, `vector_documents`, `vector_chunks`, and
  `vector_push_state` are ReplacingMergeTree tables keyed by config
  fingerprint and source archive, and the searcher ranks chunks with an exact
  `cosineDistance` scan (no vector similarity index yet; the query already has
  the `ORDER BY distance LIMIT` shape that index accelerates). Dashboard
  writes (rename, trash, insights, stars, pins) return `db.ErrReadOnly` and
  stay on SQLite. Never delete, drop, truncate, or recreate SQLite to handle a
  ClickHouse schema or data-version change. Design decisions live in
  [ClickHouse push and serve](../internal/clickhouse-mirror.md).
- Keep push order per batch: insert dependents, then
  `DELETE ... WHERE session_id IN (...) AND push_version < v` limited to keys
  with no row at `v` or later (`vanishedRowsDeleteSQL`), then session rows. Do
  not delete older rows whose key the push rewrote; `final=1` reads already
  collapse them, and deleting them writes patch rows. A push of a changed
  session keeps the rows of its leading messages that the hashes on its session
  row show are unchanged, and limits that delete, in the tables listed in
  `messageOrdinalColumn`, to ordinals after the last kept one. A
  change to how a push renders a row in those tables must change
  `messageRowsFingerprints` with it, or appends will keep stale rows. A push
  also takes a kept message's usage from the mirror's snapshot
  (`insertCarriedSnapshots`), so every field of the snapshot's usage message
  tuple must be a field of `messageRow`. See
  [appends](../internal/clickhouse-mirror.md#pushes-rewrite-only-what-differs).
  Store every ClickHouse push cursor and version in the mirror's
  `sync_metadata`. Never store ClickHouse sync state in SQLite.
- A watch push for changed files (`PushOptions.SkipIfUnchanged`) writes nothing
  when the archive holds no change for the mirror, and `Sync.EnsureSchema`
  skips the schema step while the mirror's tables, server, and stored exchange
  probe match what this process last prepared. When a push starts writing
  something new, add the local change it writes to `unchangedSinceLastPush`,
  or a watch never pushes it before the interval push. See
  [ClickHouse push and serve](../internal/clickhouse-mirror.md#decisions).
- A push that rewrote at least `compactionShare` of the live messages runs
  `OPTIMIZE TABLE ... FINAL` on `compactionTables` (`compactAfterRewrite`).
  Add every new table a session push rewrites to that list. Compaction
  failures are logged and never fail the push. See
  [Compaction after a large rewrite](../internal/clickhouse-mirror.md#compaction-after-a-large-rewrite).
- ClickHouse cannot change `index_granularity` or other read-only table settings
  on an existing table. Changing one means rebuilding the table without losing
  rows, as `rebuildUsageSnapshots` does; see
  [Snapshot table granularity](../internal/clickhouse-mirror.md#snapshot-table-granularity).
- Every mirrored table is `ReplacingMergeTree(push_version)`. Every connection
  sets `final = 1` and, unless configured via `max_threads` or the URL,
  `max_threads = 8`. Do not write `FINAL` in query text. One exception: a
  lookup may collect sort keys in an `IN` subquery with `SETTINGS final = 0`
  and let the outer read apply FINAL, because a skipping index loses most of
  its effect under FINAL (see
  [Raw session ID lookups](#raw-session-id-lookups); `sessions` uses the same
  two-stage pattern with its `parent_session_id` bloom filter skipping index for
  child-session and tree-marker lookups). `clickhouse serve` keeps a separate
  4-connection pool for the session list, sidebar filters, and one-session
  reads (`pageQueryContext`); dashboard, Usage, report, and search scans use
  the main and bulk pools (`queryContext`, `bulk`), sized by `max_open_conns`
  or the URL parameter (default 12). `OpenForAdmin` bootstraps through the
  server `default` database; do not ping a DSN-path database that does not
  exist yet.
- Derived tables (`usage_messages`, `terminal_event_snapshots`) are
  insert-maintained by materialized views and keyed by
  `ReplacingMergeTree(revision)`, where live rows use an odd revision above
  the backfill's even one. `usage_messages` rows count when they are at or
  above `sessions.content_version`, because messages land before the session
  row is published, a push that keeps a session's messages republishes only
  its row, and a push that appends messages keeps the older rows at their
  versions. `terminal_event_snapshots` rows match `sessions.push_version`
  exactly. Any read that pairs a session with its dependent rows compares them
  with `content_version`, never `push_version`, and a check that rejects
  unpublished rows bounds them by `sessions.rows_version`, the newest version
  the session row published. A materialized view runs inside the insert and
  reads joined tables in full, so filter a joined table to the inserted
  block's sessions. Create and update long-lived views through `ensureView`,
  which replaces the query of a view an older release created. Views never see
  deletes; `deleteMirrorSessions` clears the derived tables. Startup backfills
  record completion in `sync_metadata` only after finishing, never modify
  source tables, and must stay safe to repeat. See the
  [Activity report reads](../internal/clickhouse-mirror.md#activity-report-reads)
  design section.
- Usage reads add priced sums from `usage_rollup`, built from `prepared_usage`
  under the same stamp, and rank only the rows the rollup does not sum. A read
  must return what it returns without the rollup; when a condition cannot
  hold, read without it. Any change to how usage rows are deduplicated, dated,
  or priced must also change the rollup's build and read SQL, and the
  `usage_rollup_chtest_test.go` comparisons must keep passing. See
  [Usage rollup](../internal/clickhouse-mirror.md#usage-rollup).
- `clickhouse push` stores per-session dashboard facts on `sessions`
  (`dashboard_facts_version` and the `fact_*` columns) and copies each tool
  call's message timestamp and model onto `tool_calls` (`message_facts` marks
  those rows). Reads use them only on rows at `dashboardFactsVersion` and scan
  messages for every other row, so results match the scan. A fact must count
  exactly what the scan it replaces counts; change a definition only with a
  version bump, which makes each archive's next push a full push that
  republishes the session rows below that version. SQLite and PostgreSQL still
  scan. See [Dashboard facts](../internal/clickhouse-mirror.md#dashboard-facts).
- Activity report queries receive the selected session IDs as the
  `activity_candidate_ids` external table on the request context. Do not
  rebuild candidate discovery inside later queries, and never materialize a
  recursive CTE.
- Design ClickHouse SQL for MergeTree. Do not paste PostgreSQL queries
  unchanged. Orphan filters must treat `parent_session_id IS NULL` as an
  orphan (`NULL NOT IN (...)` is unknown).
- clickhouse-go inlines every bound argument into the statement text, and the
  server rejects statements over `max_query_size` (256 KiB by default). Never
  build an `IN (...)` list from a set the database already selected, such as
  the sessions matching a filter or the Claude snapshot keys of those
  sessions. Embed the selecting predicate as a subquery (`chSessionSet`) or
  derive the keys in a CTE instead. Chunked lists (`db.QueryChunkedSize`) are
  for sets that arrive from outside the database, and they bound entry count,
  not bytes.
- Do not add skipping indexes or projections for time ranges on session-keyed
  tables such as `messages` and `usage_messages`, and do not expect one to
  speed up a query that filters the table under `final = 1`. Session IDs are
  random, so each granule mixes sessions from unrelated dates, and every part
  spans the whole key range. Under `final = 1` the exact-mode expansion
  (`use_skip_indexes_if_final_exact_mode`) adds back most granules an index
  skipped, and projections are not read at all. On a 4.4M-message mirror a
  minmax on `messages.timestamp` skipped none of 541 granules, the former
  `usage_messages` minmax made the Activity usage read 1.2x to 3.4x slower,
  and a `text` index on `messages.content` made `ILIKE` search about 3x slower
  with 3.5x the memory. Before adding an index, measure the real query with
  `EXPLAIN indexes = 1` under `final = 1`, on more than one part.
- Content search uses its `text` indexes in two steps (`newestMatches`): a
  lookup under `final = 0` that reads only the index and names candidate
  sessions, then the exact search under `final = 1` over those sessions, read
  by primary key. Keep the lookup's expression identical to the index's, keep
  every filter it applies looser than the exact search, and keep the scan as
  the fallback for text the index cannot look up and for parts without it. A
  lookup on a table without its index misses matches. Do not pass
  `hasAllTokens` a tokenizer: ClickHouse 26.8 then reads the whole column.
  PostgreSQL has its trigram indexes and SQLite has FTS5, so neither needs
  this.
- Read rows named by a CTE or external table with `WHERE key IN (SELECT ...)`
  inside a subquery. Joining a session-keyed table directly loads all of it,
  because the join's keys do not reach that read.

### ClickHouse test fixtures

Run `make test-clickhouse` to start a disposable compose service. Its container
carries a `test-service.lease` label, and the tests hold an exclusive lock on
`~/.local/state/test-service-leases/<id>` until the last descendant exits. The
test command then removes its Compose project. A scheduled cleaner can remove
projects left by killed runs after their lock is released. Manual services have
no lease label. Use `make clickhouse-up` and `make clickhouse-down` to manage a
separate standing service. When running tagged Go tests directly, set
`TEST_CLICKHOUSE_URL` to reuse a dedicated test server. These tests use the
`chtest` build tag. Never point them at a live mirror.

- For reads against the standard populated mirror, use `newClonedReadStore(t)`.
  The first caller pushes the fixture once. Each caller gets its own database
  and store. ClickHouse hard-links the template's MergeTree data parts with
  `CREATE TABLE ... CLONE AS`. Each test drops its clone at cleanup, and the
  test binary drops the template at exit.
- The clone contains the populated tables, including derived rows. Use
  `newPushedStore(t)` for tests that need the SQLite archive, a pusher, or
  working materialized views. This includes tests that insert source rows and
  expect a view to update its target.
- Use `chtest.FreshDatabase(t)` for tests of an empty mirror, schema creation,
  or the first push.

## PostgreSQL Integration Tests

Run PostgreSQL integration tests only against a dedicated test server. Each test
in `internal/postgres` that asks for a database creates one on the `TEST_PG_URL`
server, named `agentsview_test_<hex>`. A subtest reuses an ancestor's database
if one exists. The database is dropped when the last test using it ends.

The `TEST_PG_URL` server must run PostgreSQL 15 or later, because the tests
create their databases with `STRATEGY FILE_COPY`.

The role in `TEST_PG_URL` needs `CREATEDB`. Without it, every test fails with
`creating test database`. Grant it as a superuser, using the role from
`TEST_PG_URL`:

```sql
ALTER ROLE agentsview_test CREATEDB;
```

A test binary that is killed leaves its databases behind, along with the
templates described below (`agentsview_test_template_<hex>`). List them with:

```sql
SELECT datname FROM pg_database WHERE datname LIKE 'agentsview\_test\_%';
```

Drop each one with `DROP DATABASE <name> WITH (FORCE)` on PostgreSQL. On
CockroachDB, list them with `SHOW DATABASES` and drop each one with
`DROP DATABASE <name> CASCADE`.

Because each test owns a database, the tests run in parallel:

- Start a new `pgtest` test with `t.Parallel()` and get its database from
  `testPGURL(t)`, or `PGTestURL(t)` in the external `postgres_test` package.
  Subtests inherit an ancestor test's database when one already exists;
  sibling subtests whose parent did not create a database each get their own.
  `isolatedPGDatabase(t)` returns another, separate database.
- A test that only needs a schema to exist before it starts gets its database
  from `testPGSchemaURL(t, schema)`. On PostgreSQL that database is a copy of
  a template in which `EnsureSchema` already created `schema`. Copying and the
  test's own `EnsureSchema`, which finds the schema current, take about 20 ms;
  creating the schema takes about 90 ms. `testPGStoreURL(t)` does this for the
  store schema, and `newHostedFixture` does it for tenants through
  `testPGHostedURL`.
- Each schema name gets one template, built once per test binary by the first
  test that asks for it and dropped at exit. Tests share a template only when
  they use the same schema name, so tests that need one schema share a name,
  such as `pgPushTestSchema`.
- The first call decides a test's database. A test that calls `testPGURL(t)`
  before `testPGSchemaURL` gets an empty database.
- Setup helpers that drop and recreate their schema skip both when
  `takeFreshSchemaCopy(t, dsn, schema)` reports an untouched copy, and reset
  the schema on later calls, such as one per subtest.
- Tests of how `EnsureSchema` creates, upgrades, or repairs a schema use
  `testPGURL(t)`, so the code under test runs on an empty database.
- CockroachDB has no `CREATE DATABASE ... TEMPLATE`, so there every test gets an
  empty database and creates its schema itself.
- Leave out `t.Parallel()` when the test changes process-wide state, such as
  `t.Setenv`, `time.Local`, `log.SetOutput`, `db.SetUserAutomationPrefixes`,
  or `pricing.SetConfiguredAliases`. Go runs those tests one at a time before
  the parallel ones start.
- Roles are server-wide. Give each role a name no other test uses.
- Concurrent tests share the server's connections and lock table. Hosted schema
  creation and cleanup can exhaust lock memory (SQLSTATE 53200) with 12
  concurrent tests on a default 100-connection server. Each database-owning
  test holds a slot while its databases exist, and subtests inherit an
  ancestor's held slot. PostgreSQL permits the smaller of
  `max_connections / 8` and `max_connections * max_locks_per_transaction / 2048`
  slots, with at least one slot. The default settings permit three slots, so
  the CI service and `docker-compose.test.yml` set
  `max_locks_per_transaction=256`, which permits 12. Slot files in the system
  temporary directory, keyed by server address, share this limit across test
  processes. CockroachDB has no shared lock table and no slots.
- Run CockroachDB with an in-memory store
  (`start-single-node --store=type=mem,size=4GiB`). Schema setup takes about
  10 s per test there, against 86 s on a disk store.

Use `make test-postgres` to start a disposable container and run the suite. The
same lease applies to PostgreSQL. Use `make postgres-up` and
`make postgres-down` to manage a separate standing test container. The leased
PostgreSQL, ClickHouse, and usage benchmark targets use Unix file locks and
process groups. On native Windows, run them from WSL with the checkout in WSL's
Linux filesystem.

To use an existing dedicated instance, run:

```bash
TEST_PG_URL="postgres://user:pass@host:5432/dbname?sslmode=disable" \
  CGO_ENABLED=1 go test -tags "fts5,pgtest" ./internal/postgres/... -v
```

### Image text

When `[image_text]` is enabled, the daemon extracts text from retained inline
and offloaded tool-result images and prompt screenshots. With `local = true`,
the first pass chooses GLM-OCR on Apple silicon or when `nvidia-smi` reports
a visible NVIDIA card, and PP-OCRv6 tiny otherwise. Kennembed runs that model
until the daemon restarts. Without `local`, the daemon calls the configured
vLLM service. Tiny skips images with text from another reader. GLM-OCR rereads
images tiny read.

Data version 234 prevents older builds from modifying archives whose prompt-image
text they cannot maintain. The daemon
caches normalized text by decoded image hash and processor identity, and tracks
current occurrences in the same transaction as messages and tool results. The
first enabled pass scans one session per transaction so sync can write between
sessions. A restart resumes the scan after the last saved session. A full rebuild
starts an unfinished scan over. Image reading starts when the scan finishes.

`paused = true` cancels the occurrence scan or current request and survives
restarts. The interrupted screenshot stays eligible for a later pass.
Pausing keeps cached text and mirror matches. `PUT /api/v1/image-text` saves
`paused` and applies it without a restart. Turning on also saves `enabled`
and, when no endpoint is set, `local`.

Extraction passes start requests for two minutes; each request stops after
Docbank's timeout. Each image is read from a copy whose bytes match its hash,
and its type is detected from those bytes.

Failures are handled by cause:

- If Kennembed can't be installed or started, or can't load the model, the pass
  ends without counting an attempt against the image.
- If Kennembed disconnects during a read, that image retries with backoff and
  the pass ends.
- Other failed requests and missing or corrupt copies retry with backoff.
- Oversized images, unsupported formats, invalid input, and local answers cut
  off before the end are terminal.

When the local reader is unavailable, the daemon logs once per failing step
(install, server lookup, model load, or lost connection) and once for a server
that needs a restart, then again only after a read succeeds. When the reader
changes, the previous reader's text stays until the new reader returns nonempty
text for that image.

A full archive rebuild preserves cache entries for retained images and rebuilds
their occurrences. Removing the last occurrence removes its cached text during
the next pass. Setting `enabled = false` and restarting removes cached text and
mirror matches; re-enabling extracts it again. Usage-only archives do not store
image text.

Successful text is published to PostgreSQL and ClickHouse as session-owned
`image_text` rows keyed by the message, tool call, or result event, image index,
and processor, with the image hash, provider, model, and revision. A new
extraction advances the session's `sync_marker`, so the next incremental push
sends it without changing the transcript revision. Global keyword search and
substring and regex `messages` and `tool_result` searches match this text in
every backend, anchored to the prompt or the message holding the tool call.
