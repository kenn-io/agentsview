---
last_edited: 2026-10-31
title: Hosted Raw Sync
description: Upload original session files to an operator-managed server and resume interrupted transfers
---

Hosted raw sync uploads original agent session files from your machines to a
server. An operator provides each device's credentials. The client resumes
interrupted uploads and saves its progress across restarts. Run
`agentsview source raw watch` to keep the hosted copy current.

```mermaid
flowchart LR
    Files["Original agent files"] --> Client["raw-sync watch"]
    Client -->|"authenticated upload"| Server["Hosted raw-sync server"]
    Server --> Storage["Retained source files"]
    Server -->|"commit receipt"| Client
    Client --> Checkpoint["Local upload checkpoint"]
    Storage --> Parser["Isolated server parsing"]
    Parser --> PostgreSQL["PostgreSQL projection"]
    PostgreSQL --> Embeddings["Server embeddings"]
```

The server can now parse accepted generations directly into PostgreSQL. Enable
`raw_derivation` on an explicitly provisioned hosted tenant to make uploaded
sessions browsable. Hosted processing uses no SQLite archive intermediary;
SQLite databases captured from providers remain valid source artifacts. Hosted
raw sync carries no archive labels or launcher parent links. Label filters on
hosted sessions match nothing. With embeddings configured, the server builds
vectors from uploaded sessions and makes them available for meaning search.
The embedding worker checks stored session progress and does not read the raw
embedding outbox. Permanently rejected messages stay unindexed until the
session revision or embedding generation changes; other messages remain
searchable. Transient endpoint failures retry on the next worker poll.
Rate-limited sessions do not block later sessions. For the same session ID and
embedding generation, the server reuses vectors when document keys, content
hashes and chunk coverage match. Ordinary raw edits create a new session ID,
so the server embeds that session again. Cross-session vector reuse is deferred
to kit.

Device enrollment and revocation remain operator-managed. The operator supplies
each laptop with a server URL, device ID and credential. There is no public
enrollment command or HTTP endpoint. The broader delivery work remains tracked
in [issue #1352](https://github.com/kenn-io/agentsview/issues/1352), including
embedding consumption, accepted-generation retention and garbage collection, and
disaster rebuilds.

When a reparse first discovers a provider's native session ID, hosted processing
keeps the saved names, stars, pins, trash and purge decisions from that source.
Existing variant URLs continue to resolve. Conflicting saved names or pin notes
stop publication with an error; reconcile the saved curation before retrying.

When a reparse first discovers a provider's native session ID, hosted processing
keeps the saved names, stars, pins, trash and purge decisions from that source.
Existing variant URLs continue to resolve. Conflicting saved names or pin notes
stop publication with an error; reconcile the saved curation before retrying.

## Provision a hosted instance

Use one PostgreSQL schema, restricted runtime role and server instance per
tenant. Requests cannot select arbitrary tenants. The schema is permanently
bound to its tenant; runtime connections check the binding, forced row-level
security, constraints, indexes and protected catalog before serving or leasing
work. Provisioning and upgrades require a separate schema-owner connection.

Configure an owner target and a runtime target in the operator's protected
configuration. Supply actual connection URLs and a generated cursor secret
through your secret manager or protected config file. The values below are
placeholders, not environment-variable interpolation. Use the same tenant and
schema for both targets, and make the runtime target the effective default:

```toml
default_pg = "hosted"
require_auth = true
cursor_secret = "REPLACE_WITH_BASE64_RANDOM_SECRET"

[pg.provision]
url = "postgres://hosted_owner@db.example.com/agentsview?sslmode=require"
schema = "hosted_sessions"
raw_tenant = "tenant-example"

[pg.hosted]
url = "postgres://hosted_runtime@db.example.com/agentsview?sslmode=require"
schema = "hosted_sessions"
raw_tenant = "tenant-example"
raw_derivation = true
raw_poll_seconds = 5
raw_attempt_seconds = 60
raw_max_attempts = 5
```

`cursor_secret` is a stable base64-encoded secret that stays the same across
restarts of this instance. Keep authentication enabled even on loopback. Supply
TLS through your reverse proxy and configure the exact public origin as you do
for ordinary [remote access](/docs/remote-access/). The shared server bearer
token protects viewer APIs, while device credentials and scoped tokens protect
raw-sync routes separately. For ordinary one-way pushes from local SQLite
archives instead of hosted raw custody, see [PostgreSQL Sync](/docs/pg-sync/).

Run explicit provisioning with the owner target:

```bash
agentsview replica pg hosted-provision provision
```

This command installs or upgrades hosted tables and protections. It does not
create login roles or grant runtime access. Existing derived rows are retained;
existing raw rows must already belong to the chosen tenant. Unknown relations,
unmanaged vector layouts and conflicting ownership can block adoption. Plan
imports and schema upgrades during an operator-controlled maintenance window.
Runtime startup never migrates or provisions the hosted schema.

For meaning search, install pgvector in the database and configure `[vector]`
and `[vector.embeddings]` on the server before provisioning. Use the same
embedding configuration when starting the server. Provision again after
changing the model or its recipe so the owner creates the new generation's
chunk table. Older generation tables remain for the operator to manage. For
example, with an OpenAI-compatible embedding endpoint:

```toml
[vector]
enabled = true

[vector.embeddings]
model = "nomic-embed-text"
dimension = 768
max_input_chars = 4000
default_server = "local"

[vector.embeddings.servers.local]
endpoint = "http://127.0.0.1:11434/v1"
```

See the [vector configuration reference](semantic-search.md#enabling-vector)
for other models and endpoints.

Create a separate login role with
`NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE NOREPLICATION NOINHERIT`,
provision its credential through your normal PostgreSQL administration process,
and grant it `CONNECT` to the database. It must own no application objects, have
no role memberships, database or schema `CREATE`, sibling-schema data access, or
callable application `SECURITY DEFINER` functions. Remove inherited `PUBLIC`
grants where necessary, including `CREATE` on the public schema on older
PostgreSQL installations. Do not grant `TRUNCATE`, `TRIGGER` or `REFERENCES` on
hosted tables.

For a newly provisioned schema, the following grants cover full and transcript
content, custody, publication, bounded reparse and supported curation. Replace
`hosted_sessions` and `hosted_runtime` with your schema and restricted role. Run
this as the owner before starting the runtime:

```sql
GRANT USAGE ON SCHEMA hosted_sessions TO hosted_runtime;
GRANT SELECT ON ALL TABLES IN SCHEMA hosted_sessions TO hosted_runtime;
GRANT UPDATE (dialogue_text) ON hosted_sessions.messages TO hosted_runtime;

GRANT INSERT ON hosted_sessions.raw_device_tokens,
  hosted_sessions.raw_manifest_entries, hosted_sessions.raw_manifest_objects,
  hosted_sessions.messages, hosted_sessions.tool_calls,
  hosted_sessions.tool_result_events, hosted_sessions.usage_events,
  hosted_sessions.session_plan_usage, hosted_sessions.session_usage_totals,
  hosted_sessions.secret_findings,
  hosted_sessions.excluded_sessions,
  hosted_sessions.raw_projection_generations,
  hosted_sessions.raw_source_contributions,
  hosted_sessions.raw_session_public_aliases,
  hosted_sessions.raw_embedding_outbox TO hosted_runtime;

GRANT UPDATE (observed_outcome, observed_repeat, sequence_ending)
  ON hosted_sessions.tool_calls TO hosted_runtime;

GRANT INSERT, UPDATE ON hosted_sessions.raw_objects,
  hosted_sessions.raw_source_heads, hosted_sessions.raw_ingest_jobs,
  hosted_sessions.raw_source_projections, hosted_sessions.raw_session_groups,
  hosted_sessions.raw_content_revisions, hosted_sessions.raw_session_branches,
  hosted_sessions.raw_corpus_state, hosted_sessions.raw_projection_rollouts
  TO hosted_runtime;
GRANT INSERT ON hosted_sessions.raw_manifests TO hosted_runtime;
GRANT SELECT, INSERT, UPDATE, DELETE ON hosted_sessions.raw_message_dialogue
  TO hosted_runtime;
GRANT SELECT, INSERT, UPDATE, DELETE ON hosted_sessions.model_pricing,
  hosted_sessions.model_pricing_bands, hosted_sessions.genai_pricing,
  hosted_sessions.pricing_meta TO hosted_runtime;
GRANT SELECT, INSERT, UPDATE ON hosted_sessions.sync_metadata TO hosted_runtime;

GRANT INSERT, UPDATE, DELETE ON hosted_sessions.raw_upload_sessions,
  hosted_sessions.sessions, hosted_sessions.session_sources,
  hosted_sessions.pinned_messages, hosted_sessions.raw_curation,
  hosted_sessions.raw_pins TO hosted_runtime;
GRANT INSERT, UPDATE ON hosted_sessions.excluded_sessions TO hosted_runtime;
GRANT INSERT, DELETE ON hosted_sessions.starred_sessions,
  hosted_sessions.raw_session_links TO hosted_runtime;
GRANT INSERT, DELETE ON hosted_sessions.friction_findings TO hosted_runtime;

GRANT USAGE ON SEQUENCE hosted_sessions.raw_ingest_jobs_id_seq,
  hosted_sessions.tool_calls_id_seq, hosted_sessions.tool_result_events_id_seq,
  hosted_sessions.usage_events_id_seq, hosted_sessions.pinned_messages_id_seq
  TO hosted_runtime;
```

### Upgrade an existing deployment

Run `agentsview replica pg hosted-provision provision`, then reapply
`GRANT SELECT ON ALL TABLES IN SCHEMA hosted_sessions TO hosted_runtime` as the
owner, along with the `raw_message_dialogue` and `UPDATE (dialogue_text)` grants
above. The SELECT grant includes the new `raw_rollout_scopes` table.
`ON ALL TABLES` grants cover only tables that existed when they ran. The runtime
fails startup until provisioning and these grants are complete.

Reapply the runtime writes that are added by hosted provisioning as well:

```sql
GRANT SELECT, INSERT ON hosted_sessions.session_usage_totals TO hosted_runtime;
GRANT INSERT, UPDATE ON hosted_sessions.excluded_sessions TO hosted_runtime;
GRANT SELECT, INSERT, UPDATE, DELETE ON hosted_sessions.model_pricing,
  hosted_sessions.model_pricing_bands, hosted_sessions.genai_pricing,
  hosted_sessions.pricing_meta TO hosted_runtime;
```

When embeddings are enabled for stored content, grant the runtime role access
to the vector generation and document tables, and to every existing registered
generation's chunk table. Existing chunk tables need read and delete access;
the active generation also needs insert access. Repeat the chunk-table grants
after provisioning a new generation:

```sql
GRANT SELECT ON hosted_sessions.vector_generations TO hosted_runtime;
GRANT SELECT, INSERT, UPDATE, DELETE ON hosted_sessions.vector_documents,
  hosted_sessions.vector_push_state TO hosted_runtime;
-- Repeat for every existing registered generation whose chunk table exists.
GRANT SELECT, DELETE ON hosted_sessions.vector_chunks_g<ID>
  TO hosted_runtime;
-- Add INSERT on the active generation as well.
GRANT INSERT ON hosted_sessions.vector_chunks_g<ACTIVE_ID>
  TO hosted_runtime;
```

The embedding worker uses these grants to publish vectors and remove stale
documents. Search uploaded sessions with:

```bash
agentsview session search --pg --semantic "your query"
```

The hosted schema reserves `raw_rollout_scopes` for owner-managed cutover policy.
Runtime roles need `SELECT` and must have no table or column write grants on it.
Provisioning adds `sessions.rollout_hidden` while preserving existing rows,
visibility and user trash. Use the rollout commands below to inspect or change
policy.

Projection and curation acquire the tenant rollout lock before source, lease or
group row locks. They retry the whole transaction after a serialization conflict
or deadlock, so retries cannot publish only part of a projection or curation
change.

Hosted storage keeps retained dialogue in `raw_message_dialogue` and copies it
into materialized message rows.

Provisioning keeps `pg_trgm` in `public`, so dropping a tenant or mirror schema
cannot remove the extension that every tenant's message-search indexes use. It
installs the extension there, or moves it there when a PostgreSQL mirror in the
same database installed it in the mirror schema. If the owner cannot do either,
provisioning logs the command to run and search scans `messages`. A database
superuser can run `CREATE EXTENSION pg_trgm SCHEMA public` or
`ALTER EXTENSION pg_trgm SET SCHEMA public`, then provision again.

Sequence names above are those created by provisioning. For an adopted schema,
resolve the actual owned sequence with `pg_get_serial_sequence`; serial IDs need
`USAGE` or `UPDATE`, while identity-generated IDs need no separate sequence
grant. Enrollment needs an operator credential with device-write privileges; the
runtime grants intentionally omit those privileges.

`archive_content = "usage"` also requires `SELECT` on `vector_generations` and
`SELECT, DELETE` on existing `vector_documents`, `vector_push_state` and each
existing `vector_chunks_g<ID>` table named by a generation. This removes any
previously retained indexed content. It does not create or consume embeddings.
The runtime checks the configured policy's grants before readiness and reports
missing privileges instead of silently disabling hosted processing.

Start the effective default target:

```bash
agentsview replica pg serve --no-browser
```

Named targets retain their ordinary selection rules. A single-target deployment
can put the same hosted keys under `[pg]`. `AGENTSVIEW_PG_URL` and
`AGENTSVIEW_PG_SCHEMA` override only the effective default target. They do not
rewrite the separate named owner target. `pg push` refuses a hosted-owned schema
before mutation, even if the client omits its hosted configuration fields. Use a
separate legacy schema for local pushes.

## Isolation and processing limits

Hosted parser activation requires Linux amd64 or arm64, a cgo-enabled build,
user/mount/network namespaces, `close_range`, and seccomp with thread
synchronization. Startup tests actual source visibility inside the sandbox
before claiming a job. Unsupported kernels, containers, non-Linux hosts and
Linux builds without cgo fail closed. There is no in-process parser fallback.
The positive kernel suite has been executed on amd64; arm64 has compile proof
but still needs an execution gate on that architecture.

Each parser child gets only bounded protocol pipes and a minimal environment. A
pre-runtime constructor closes inherited descriptors above stderr before Go
initializes. The child sees a read-only source mount inside an otherwise empty,
read-only jail. Filesystem escape, networking and process creation are denied;
seccomp applies to every existing thread and allows only constrained runtime
thread creation. No external sandbox helper is required.

| Limit                                        | Value                                            |
| -------------------------------------------- | ------------------------------------------------ |
| Worker concurrency                           | One sequential job per instance                  |
| Poll interval                                | Default 5 seconds; maximum 60                    |
| Whole attempt wall time                      | Default 60 seconds; maximum 300                  |
| Attempts per selected generation             | Default 5; maximum 10; 6 / 11 after interruption |
| Retry backoff                                | Exponential from 1 second, capped at 60 seconds  |
| Lease / heartbeat                            | 60 seconds / 10 seconds                          |
| Materialized source bytes                    | 512 MiB                                          |
| Parser stdout / stderr                       | 32 MiB / 64 KiB                                  |
| Child address space / data                   | 2 GiB / 512 MiB                                  |
| Child CPU / open descriptors                 | 30 seconds / 64                                  |
| Manifest bytes / entries / object references | 1 MiB / 4,096 / 16,384                           |

Custody may accept files larger than the materialization limit. Such captures
remain retained but cannot be projected by this worker. Accepted source bytes
are untrusted, even after device authentication. Publication atomically writes
normalized rows, source proof, identity changes, curation and job outcome under
the selected generation and lease fence. Partial results retain older proof for
unresolved members and retry finitely. Attempts that end without an outcome,
including those interrupted by a restart, count toward `raw_max_attempts`; to
allow for a restart, the worker runs once past that limit before another claim
fails the job with error class `lease`. Exhausted jobs remain failed until new
source or processing-version selection provides new work, or an operator runs
`pg raw-reparse --repair`.

Equivalent content from several devices coalesces when it shares a stable
provider session identity. Piebald's numeric database IDs stay scoped to their
source, so unrelated chats on different devices do not merge. Without a stable
provider identity, sources remain separate even when their content matches.

Device machine filters are available on `main` after v0.46.1. The Machine filter
lists contributing devices by their enrollment display names. Its stable
selector is `raw-device:<hex-encoded-device-id>`, using the lowercase hexadecimal
UTF-8 representation of the enrolled device ID. Display names need not be
unique. Selecting several devices matches sessions supplied by any of them and
counts each shared session once in the result. This selects whole sessions,
rather than allocating their tokens or cost between devices. Session and search
responses include the contributing IDs in `source_machines`; `machine` stays
`hosted` for compatibility. The session browser displays the source names,
including all contributors to a shared session. Retained contributions remain
selectable when their source file has left the device.
Usage machine breakdowns and top-session rows still report hosted sessions under
the `hosted` machine.

A shorter transcript shares the longer copy's displayed session when every
retained message and usage event matches its prefix and the source metadata
agrees. Each source keeps its captured revision. When a later snapshot of the
longer source no longer contains the session, the shorter copy is displayed
again. Changed messages, conflicting metadata, or several divergent
continuations remain separate variants; the bare session ID is then ambiguous.
Such a removal retracts only that source's proof.

A source file that disappears from its device does not remove its sessions.
`raw-sync watch` reports the disappearance as a tombstone, and the server
records it as the source's current generation. The sessions that source last
supplied stay listed and searchable with their names, stars, pins, and source
proof. If the file returns, its new snapshot updates the same sessions. Only
three things remove a hosted session: the user deletes it, the parser excludes
it, or a later snapshot of a source that reports its full contents omits it.

A departed source sends no further snapshot. If its copy of a session conflicts
with another device's, the two stay separate variants and the bare session ID
stays ambiguous. Deleting the departed variant resolves it.

A departed source has nothing left to parse, so `pg raw-reparse` leaves its
retained sessions as the earlier parser produced them. Sessions hidden by a
tombstone that was processed before this rule took effect stay hidden until
their source returns; their raw files and manifests remain in custody.

Names, stars and pins survive compatible publication; ambiguous identity never
silently picks a transcript. Owner imports that change legacy identity must
retry their transaction on serialization failure (`SQLSTATE 40001`) if
publication or curation holds a conflicting identity lock. Ordinary legacy
content and curation writes do not take those identity locks.

Search and session reads use the published sessions while new raw captures wait
for processing. Reads retry if published content or public identities change
during the read.

Selecting a parser job does not expire browsing cursors. Publishing changed
identities does; the sidebar and activity report reload when their next page
uses an expired cursor. The API returns a bad-request response for invalid or
expired cursors.

Hosted raw derivation accepts `tool_result_images = "keep"` or `"drop"`. It
rejects `"offload"` at startup because it has no hosted image asset store. This
restriction does not prevent serving existing hosted sessions with
`raw_derivation = false`.

The maintenance pass examines at most 64 indexed pending signal rows with a
10-second timeout. It does not scan the archive during idle polling. Shutdown
cancels and joins worker, materializer and parser work before closing custody
and PostgreSQL.

## Rollout scopes

Operators can record rollout policy with an owner target:

```bash
agentsview pg raw-rollout shadow provision
agentsview pg raw-rollout shadow provision --device device-a --provider codex
agentsview pg raw-rollout list provision
agentsview pg raw-rollout clear provision --device device-a --provider codex
agentsview pg raw-rollout clear provision
```

Create the tenant scope (no selectors) before narrower scopes. Clear narrower
scopes before clearing the tenant scope. With no scopes, all raw groups are
visible. Shadow hides retained history from public reads, and clearing the
scope restores that visibility. Precedence is device plus provider, device,
provider, then tenant. A group shared by several sources is eligible when any
source is active, even if another device is in shadow.

This stage records `sessions.rollout_hidden` independently of user trash and
keeps projection and curation consistent with scope changes. Shadow policy
hides retained history from public reads; clearing a scope restores visibility.
Activation with a parity gate and legacy supersession remain pending.
`list` counts physical raw rows as served or shadow according to that column,
including user trash, and prints the scope's stored parity report. Superseded
counts remain zero until legacy supersession is implemented.

Follow [the existing-deployment upgrade recipe](#upgrade-an-existing-deployment)
after upgrading. The runtime needs `SELECT` on `raw_rollout_scopes`, and must
have no insert, update or delete privileges on it. Scope changes use the schema
owner connection. Scope writes, projection and curation serialize through a
tenant advisory lock; changes never delete sessions or change their trash state.

## Reparse and rollback

After an executable upgrade changes the parser data version or the Friction Log
rules, schedule current heads explicitly in bounded batches:

```bash
agentsview replica pg raw-reparse hosted --run-id parser-rollout-1 --batch-size 64
```

Repeat the same run ID until the command output contains `complete=true`. A call
selects at most 1–256 heads and atomically saves its keyset checkpoint. The run
ID is bound to the executable's processing version. Equal manifest/version
selection is idempotent: a new run ID does not resurrect completed or exhausted
jobs for that same selection. Startup and idle polls perform no reparse scan.

After fixing the cause of a failed job, give it a fresh attempt budget:

```bash
agentsview pg raw-reparse hosted --repair --batch-size 64
```

Repeat until the command prints `Rescheduled 0 failed jobs`. If the count stops
reaching zero while health still lists the same failures, those jobs are failing
again. Fix their cause or raise `--batch-size` (up to 256). Repair uses this
executable's processing version and is safe to repeat. It only reschedules
failed jobs still selected for current heads, leaving healthy jobs, in-progress
jobs, and heads at other versions unchanged. `--repair` and `--run-id` are
mutually exclusive.

A source whose file has left its device has a tombstone as its current head.
Reparsing it changes nothing, so its retained sessions keep the output of the
parser that last read the file.

To stop derivation, set `raw_derivation = false` and restart. Keep `raw_tenant`,
authentication, the cursor secret and the tenant-bound runtime connection.
Hosted public reads and raw custody remain available; accepted new manifests
still select their current processing version. Removing `raw_tenant` from an
owned schema fails rather than exposing physical storage identities. This
rollback does not convert the schema back to a `pg push` destination.

Keep PostgreSQL metadata and the immutable raw repository together in backups.
Automated retention and garbage collection of accepted generations, disaster
rebuilds, enrollment UX, embedding consumption and migration cutover tooling
remain outside this release.

### Compare before cutover (unreleased)

Cutover tooling can read complete physical PostgreSQL sessions through the
tenant runtime role, including trashed rows. These reads use one caller-owned
`REPEATABLE READ READ ONLY` transaction for the entire comparison and source
readiness report. They apply no public transcript limits or visibility filters.
Run `agentsview pg raw-parity hosted --json` with the selected target's
restricted tenant runtime connection and `raw_tenant`. The existing
`CheckHostedTenant` gate applies; owner connections are refused. Add `--device
ID` or `--provider P` to inspect a source scope. The command does not open a
local archive, parse sources or change server state.

JSON stdout contains `pass`, complete `counts`, readiness, per-device/provider
counts and every non-equal candidate component in `sessions`. The one-line
summary goes to stderr with `--json`, or stdout without it. Exit status is 0
whether parity passes or fails; scripts must read `pass`.

Classes are `equal`, `differs`, `raw_only`, `legacy_only`, `ambiguous` and
`unmatchable`. Differences name only the affected parts, never transcript
content. Raw IDs use explicit branch aliases; legacy IDs use their public
legacy aliases and include `machine`. Counts deduplicate candidate components
across devices; per-device counts may overlap for shared sessions. A device
filter keeps tenant legacy-only history because legacy machines are not device
IDs. Identity ambiguity is checked across all devices before filtering.

Matching requires equal agents and an exact recorded parser ID. Codex thread
and page IDs stay distinct, and variants keep their own prefixes. Piebald and
sessions without a stable source ID are `unmatchable` when a legacy candidate
exists, or `raw_only` otherwise. Host-prefixed and multi-machine legacy IDs
remain `legacy_only` history. No automatic prefix stripping or operator mapping
is performed.

`pass` requires at least one projected source, no pending, failed or unsupported
sources, and no `differs`, `ambiguous` or `unmatchable` components. `raw_only`
and `legacy_only` do not prevent a pass. An empty scope does not pass.

Relationship comparison resolves parent, tool-call subagent and result-event
subagent links from physical source-owned evidence in the same snapshot.
Hidden and trashed targets remain evidence; excluded or missing targets do
not. Historical exact-source authority prevents fallback to a different source
after removal or exclusion. Without exact authority, only one physical target
in the same tenant, device, provider and configured root is admissible. Each
source's asserted edge is checked before shared owners are combined. Equal
literal aliases cannot hide a missing or ambiguous target. Legacy targets are
compared through globally unique identity matches.

The stored-content comparison uses this field matrix:

| Class | Fields |
| --- | --- |
| Compared | Session agent, project, cwd, first message, start/end and message counts; persisted messages including model and accounting; tool calls, target paths and result events; usage accounting; secret and friction findings; parent and subagent relationship meaning through a match map |
| Normalized | Physical identity through a match map, UTC microsecond timestamps, JSON object key order and row order with explicit coordinates preserved |
| Masked | Machine, custody file coordinates, publication clocks and versions, provenance, deletion and rollout state, names, stars, pins, derived signals, dialogue search text, friction titles and fingerprints |

Readiness counts current source heads by device and provider. A source is
`projected` only when its selected job has completely published the current
head at the requested processing version. Current terminal failures are
`failed`; older versions, unselected heads and partial publication are
`pending`. Providers without raw capture support in the running binary are
`unsupported`. Devices sharing a physical session each retain their own source
counts. These counts describe source readiness, independently of content parity.

### Compare before cutover (unreleased)

Cutover tooling can read complete physical PostgreSQL sessions through the
tenant runtime role, including trashed rows. These reads use one caller-owned
`REPEATABLE READ READ ONLY` transaction for the entire comparison and source
readiness report. They apply no public transcript limits or visibility filters.
Run `agentsview pg raw-parity hosted --json` with the selected target's
restricted tenant runtime connection and `raw_tenant`. The existing
`CheckHostedTenant` gate applies; owner connections are refused. Add `--device
ID` or `--provider P` to inspect a source scope. The command does not open a
local archive, parse sources or change server state.

JSON stdout contains `pass`, complete `counts`, readiness, per-device/provider
counts and every non-equal candidate component in `sessions`. The one-line
summary goes to stderr with `--json`, or stdout without it. Exit status is 0
whether parity passes or fails; scripts must read `pass`.

Classes are `equal`, `differs`, `raw_only`, `legacy_only`, `ambiguous` and
`unmatchable`. Differences name only the affected parts, never transcript
content. Raw IDs use explicit branch aliases; legacy IDs use their public
legacy aliases and include `machine`. Counts deduplicate candidate components
across devices; per-device counts may overlap for shared sessions. A device
filter keeps tenant legacy-only history because legacy machines are not device
IDs. Identity ambiguity is checked across all devices before filtering.

Matching requires equal agents and an exact recorded parser ID. Codex thread
and page IDs stay distinct, and variants keep their own prefixes. Piebald and
sessions without a stable source ID are `unmatchable` when a legacy candidate
exists, or `raw_only` otherwise. Host-prefixed and multi-machine legacy IDs
remain `legacy_only` history. No automatic prefix stripping or operator mapping
is performed.

`pass` requires at least one projected source, no pending, failed or unsupported
sources, and no `differs`, `ambiguous` or `unmatchable` components. `raw_only`
and `legacy_only` do not prevent a pass. An empty scope does not pass.

Relationship comparison resolves parent, tool-call subagent and result-event
subagent links from physical source-owned evidence in the same snapshot.
Hidden and trashed targets remain evidence; excluded or missing targets do
not. Historical exact-source authority prevents fallback to a different source
after removal or exclusion. Without exact authority, only one physical target
in the same tenant, device, provider and configured root is admissible. Each
source's asserted edge is checked before shared owners are combined. Equal
literal aliases cannot hide a missing or ambiguous target. Legacy targets are
compared through globally unique identity matches.

The stored-content comparison uses this field matrix:

| Class | Fields |
| --- | --- |
| Compared | Session agent, project, cwd, first message, start/end and message counts; persisted messages including model and accounting; tool calls, target paths and result events; usage accounting; secret and friction findings; parent and subagent relationship meaning through a match map |
| Normalized | Physical identity through a match map, UTC microsecond timestamps, JSON object key order and row order with explicit coordinates preserved |
| Masked | Machine, custody file coordinates, publication clocks and versions, provenance, deletion and rollout state, names, stars, pins, derived signals, dialogue search text, friction titles and fingerprints |

Readiness counts current source heads by device and provider. A source is
`projected` only when its selected job has completely published the current
head at the requested processing version. Current terminal failures are
`failed`; older versions, unselected heads and partial publication are
`pending`. Providers without raw capture support in the running binary are
`unsupported`. Devices sharing a physical session each retain their own source
counts. These counts describe source readiness, independently of content parity.

## Backfill existing laptop sources

Run a finite backfill before starting the watcher on a laptop that already has
session history. The command reads the same configured filesystem roots as local
sync. It captures and uploads original provider files without opening, parsing,
or changing the local SQLite archive. S3 roots are not accepted.

Use a stable run ID and select every provider included in this migration:

```bash
export AGENTSVIEW_RAW_SYNC_URL=https://agents.example.com
export AGENTSVIEW_RAW_SYNC_DEVICE_ID=device-id
export AGENTSVIEW_RAW_SYNC_CREDENTIAL=device-credential

agentsview source raw backfill \
  --run-id laptop-history-1 \
  --provider claude \
  --provider codex \
  --batch-size 128 \
  --format json
```

Batch size may be 1–512 and can change between attempts. The run ID is bound to
the device, server, selected providers, and the root entries as written in the
configuration. Reordered or duplicate provider flags describe the same
selection. A changed device, provider set, root entry, or root order needs a new
run ID, because the order in the configuration decides which root owns a file
that two overlapping roots both contain.

The checkpoint is bound to one server URL, including any path prefix, for both
backfill and watch. For example, `https://agents.example.com/team-a` and
`https://agents.example.com/team-b` are separate destinations. A new run ID does
not permit a different destination to reuse its receipts. To use another server,
choose a separate `AGENTSVIEW_DATA_DIR` and enroll a device there. An older
checkpoint with uploads but no recorded server also requires a separate data
directory and a newly enrolled device; the client cannot establish where those
uploads went. The original checkpoint and local archive remain intact.

A run starts only when every configured root of the selected providers exists.
If one is missing, such as a stale entry or an unmounted drive, the command
exits with status 1 before saving the run. Mount the root or remove it from the
configuration, then run the command again. A new Crush run also rejects an
existing `projects.json` that cannot be read or decoded; repair the registry
before retrying. A started run keeps the roots it resolved on its first attempt,
so captured work still uploads after a source root is unmounted. It also saves
Crush's registry-derived project paths, so later registry changes, including a
broken registry, do not alter the attribution of resumed uploads.

Each invocation is finite. It does not sleep until a failed or deferred upload
becomes eligible. An incomplete attempt prints current aggregate progress and
exits with status 2; repair the unavailable root, local spool capacity, device
authorization, network, or server rejection, then run the same command again.

Two failures end a run for good. Repeating the run can't finish it, so start a
new run ID, which captures the affected source again:

- `rejected`: the server permanently refused a capture in the run. Fix the
  source first.
- `capture_lost`: a capture was removed from the local spool before it uploaded,
  for example by checkpoint recovery after a missing object.

JSON output is one object with `captured`, `acknowledged`, `pending`, failure
counters, and an explicit `complete` field. Human output states `complete` or
`incomplete` directly. Output and errors do not include source paths, transcript
content, credentials, receipts, or raw server responses.

When the same immutable run reports `"complete":true`, its saved result is
historical proof. Repeating it does not rediscover sources, contact the server,
or create another generation, even if files were appended or the old root is no
longer mounted. Start the watcher after that result to capture later changes:

```bash
agentsview source raw watch
```

Keep the same device ID, credential, server, and provider configuration for the
handoff. The watcher owns the same checkpoint writer and continues from the
acknowledged source heads left by the backfill, so do not run both commands at
the same time.

## Laptop raw watch daemon

`agentsview source raw watch` watches supported local provider roots, captures
their original files, and uploads durable generations. It does not parse
sessions or write the normal local SQLite archive. S3 roots are excluded.

The server URL and device ID may be flags or environment variables. The device
credential is environment-only so it does not appear in process arguments:

```bash
export AGENTSVIEW_RAW_SYNC_URL=https://agents.example.com
export AGENTSVIEW_RAW_SYNC_DEVICE_ID=device-id
export AGENTSVIEW_RAW_SYNC_CREDENTIAL=device-credential
agentsview source raw watch
```

To read hosted status without starting the watcher, run:

```bash
agentsview source raw server-status
```

`raw-sync watch` performs an initial bounded audit, watches for changes, repeats
the audit every 15 minutes by default, and retries uploads every minute.
Captures and upload state are kept under `raw-sync/` in the configured
AgentsView data directory. `agentsview source raw status` prints path-free JSON
describing the local checkpoint, pending work, retry time, failures, and
coverage.

When a complete audit finds that a previously captured file is gone, the watcher
uploads a tombstone for it. The server keeps the sessions already derived from
that file; see
[Isolation and processing limits](#isolation-and-processing-limits).

The normal writable `agentsview serve` daemon has its own parser watcher. Run
both only when local parsed sessions and hosted raw custody are both required;
doing so intentionally creates two watchers over the same provider roots.

## Upload maintenance

When raw-sync routes are active, `agentsview replica pg serve` cleans upload
sessions and the private `raw-upload-spool` directory during startup and every
15 minutes. It expires due open sessions, removes due terminal sessions, and
reconciles orphaned `.part` files through the existing PostgreSQL upload store.
Each pass uses the existing bound of up to 128 rows per SQL batch and 128 spool
entries per directory scan. The server keeps its spool cursor between passes.

Run the same bounded pass on demand with:

```bash
agentsview source raw clean-uploads
```

The command uses the effective PostgreSQL target and data directory paired with
`pg serve`, so an operator can run it while the server is stopped or when
cleanup should happen immediately. A short-lived command starts a fresh spool
cursor, so each invocation inspects at most the first 128 entries returned by
the spool directory. Repeating the command can revisit the same preserved
entries. Entries beyond that window require the running server, which keeps its
cursor between passes. The command checks that the target has the provisioned
raw-sync schema and write privileges before creating the upload spool. It
reports `Raw upload cleanup pass completed.` only after the cleanup store closes
successfully.

## HTTP control plane

In legacy mode, `agentsview replica pg serve` registers raw-sync routes when its
PostgreSQL role has the required custody-table and ingest-job sequence grants. A
read-only role keeps serving the PostgreSQL UI and API without these routes.
Explicit hosted mode uses `raw_tenant` and requires the full hosted preflight;
`raw_derivation` controls its worker. When legacy route requirements are
missing, startup logs `raw-sync routes disabled; missing requirements:` followed
by the exact missing table privileges, sequence access, or read-only transaction
setting.

Explicit hosted mode also requires `UPDATE` on the `tool_calls` columns
`observed_outcome`, `observed_repeat`, and `sequence_ending`, which hold the
facts behind tool effectiveness rates. The grant appears in the provisioning
example above; a table-wide `UPDATE` grant also satisfies it. Without it, or
before owner provisioning adds the columns, hosted startup fails with
`owner provisioning required`. Apply the grant as the schema owner before
upgrading:

```sql
GRANT UPDATE (observed_outcome, observed_repeat, sequence_ending)
  ON hosted_sessions.tool_calls TO hosted_runtime;
```

Hosted sessions projected before the upgrade show as not analyzed in tool rate
coverage. They gain rates when their source changes and the new transcript
replaces the stored one. Uploading an unchanged transcript keeps the stored row
and its older signal version, so its calls stay not analyzed.

This release stores Codex Cloud plan usage in a new `session_plan_usage` table.
A `GRANT ... ON ALL TABLES` covers only the tables that exist when it runs, so
earlier grants do not reach this table. After
`agentsview replica pg hosted-provision provision` or
`agentsview replica pg push` creates the table, run the grants below as the
schema owner. Replace the schema names (`hosted_sessions`, `agentsview`) and the
role names (`hosted_runtime`, `agentsview_reader`) with your own.

In explicit hosted mode, the runtime role needs `SELECT` and `INSERT`. Until it
has them, hosted startup fails with
`projection privileges for session_plan_usage are incomplete`:

```sql
GRANT SELECT, INSERT ON hosted_sessions.session_plan_usage TO hosted_runtime;
```

Each read-only role that serves the PostgreSQL UI, such as the reader of a
legacy schema, needs `SELECT`. Until it has it, `agentsview replica pg serve`
with that role fails to start with `serve role cannot read the schema` and
`permission denied for table session_plan_usage`. The schema owner or a database
administrator grants it:

```sql
GRANT SELECT ON agentsview.session_plan_usage TO agentsview_reader;
```

Upgrading a least-privilege raw-sync role now requires `SELECT` and `UPDATE` on
`raw_ingest_jobs`, in addition to its existing `INSERT` and sequence `USAGE`.
Manifest commits retire the previous source head's pending parse job. As the
schema owner, grant the additional privileges and restart `pg serve`:

```sql
GRANT SELECT, UPDATE ON agentsview.raw_ingest_jobs TO raw_sync_runtime;
```

Upgrading also adds the `friction_findings` table, which the runtime role
rewrites when it projects a session. Grant it as the schema owner before
restarting `pg serve`:

```sql
GRANT SELECT, INSERT, DELETE ON agentsview.friction_findings TO raw_sync_runtime;
```

Then run the rollout in [Reparse and rollback](#reparse-and-rollback) so
sessions projected before the upgrade get findings.

Replace `agentsview` and `raw_sync_runtime` with your schema and runtime role.
Until these grants are applied, the normal session UI continues to work, but
raw-sync HTTP routes are omitted.

The health read uses `SELECT` on the raw-sync metadata tables and adds no
privilege beyond the grants above.

The implemented routes are:

| Route                                   | Authentication                          | Operation                               |
| --------------------------------------- | --------------------------------------- | --------------------------------------- |
| `POST /api/v1/raw-sync/tokens`          | Device credential and device ID         | Issue a 15-minute scoped access token   |
| `GET /api/v1/raw-sync/status`           | Access token with the `status` scope    | Read tenant-scoped raw custody metadata |
| `GET /api/v1/raw-sync/health`           | Access token with the `status` scope    | Report tenant-scoped parse-job health   |
| `POST /api/v1/raw-sync/objects/missing` | Access token with the `negotiate` scope | Return object references not in custody |
| `POST /api/v1/raw-sync/uploads`         | Access token with the `upload` scope    | Start or resume an object upload        |
| `HEAD /api/v1/raw-sync/uploads/{id}`    | Access token with the `upload` scope    | Read the accepted upload offset         |
| `PATCH /api/v1/raw-sync/uploads/{id}`   | Access token with the `upload` scope    | Append and finalize object bytes        |
| `POST /api/v1/raw-sync/manifests`       | Access token with the `commit` scope    | Validate and commit one raw generation  |

These machine routes use their own device credentials and scoped tokens. They do
not accept the shared bearer token that can protect the rest of a remote
AgentsView server. The token endpoint accepts the fixed `negotiate`, `upload`,
`commit`, and `status` scope names. To read hosted status, request
`{"scopes":["status"]}` from `POST /api/v1/raw-sync/tokens`, then send the
returned token as `Authorization: Bearer <token>` to
`GET /api/v1/raw-sync/status`.

`GET /api/v1/raw-sync/status` returns five groups for the authenticated tenant:

- `source_heads` lists each device, configured root, provider, source key,
  generation, current manifest acceptance time, and independent parse-pending,
  parse-leased, and parse-failed flags. `last_parse_completed_at` is the
  latest `updated_at` of a completed parse job for the current manifest across
  processing versions, or `null` for generation-zero heads or when no current
  parse job has completed.
- `parse_jobs` counts `ready`, `leased`, `retrying`, `complete`, `failed`, and
  `superseded` parse jobs, including historical generations.
- `active_device_count` and `devices` report unrevoked devices. Each device's
  `last_seen_at` is its latest token issuance, or `null` when it has no token.
- `uploads` reports the stored-open upload count, remaining bytes, and the
  oldest open upload. `oldest_open_session` is `null` when no stored-open
  upload exists.

Empty `source_heads` and `devices` values are `[]`. A generation-zero head has a
`null` `last_accepted_at` and false parse flags. Status reads use one read-only
PostgreSQL transaction and do not expire uploads, alter leases, or change any
raw-sync state. `agentsview source raw server-status` adds `pipeline_depth`, the
sum of `ready`, `leased`, and `retrying` parse jobs, including jobs from
historical generations that the server has not yet superseded. It also adds
`last_parse_latency_seconds`, the time from manifest acceptance to completion
for the most recently completed current head. It includes time waiting to parse
and is `null` when no current head has both timestamps. It does not measure the
age of pending work or increase when parsing stalls. A new generation replaces
its head's previous completion. If the same manifest is parsed again under a new
processing version, the interval still starts at its original acceptance.
`last_parse_completed_at` and `last_parse_latency_seconds` stay `null` until
hosted parsing records completions, while `pipeline_depth` remains the numeric
sum.

`agentsview source raw status` reads the laptop checkpoint. `server-status`
reports HTTP 404 as an error and directs the operator to that local command.
Request failures include their underlying cause; HTTP errors also include the
server's error code and message when available.

A status-scoped token can call the health route with positive `max_attempts` and
`stale_after_seconds` query values. The report covers current accepted manifests
without parse jobs, expired leased parse jobs, failed parse jobs grouped by
their stored error class, and retrying jobs at or above
`greatest(1, max_attempts - 1)`. These counts include only current source heads
and selected processing versions, so replacing a manifest or parser version
clears obsolete job warnings.

`stale_source_heads` reports parse lag: current manifests accepted at least
`stale_after_seconds` ago with no completed parse job for a selected processing
version. It includes pending tombstones but excludes successfully parsed idle
sessions. Rows expose `accepted_at`, the time used for this threshold. All
response timestamps use UTC.

Each affected-row list holds at most 50 rows, failure classes hold at most 20
rows, and totals stay exact. The read is tenant-wide, excludes raw error
messages, and leaves custody and worker state unchanged. The local status
command still reads the laptop checkpoint.

PostgreSQL stores device, token, manifest, receipt, source-head, and parse-job
metadata. The raw object repository is opened lazily under `raw-sync/` in the
configured AgentsView data directory. The HTTP surface is still an internal
protocol for the AgentsView laptop client, not a supported integration API.

## Raw custody contract

The custody foundation accepts a complete logical generation of one provider
source. A generation is represented by a canonical manifest containing:

- the provider, configured source-root identity, and logical source key;
- a capture identity and capture time;
- either a snapshot with ordered file-object references or a tombstone; and
- the expected receipt for the preceding accepted generation.

The custody API accepts authenticated tenant and immutable device identity
separately from the manifest. The HTTP handlers derive that identity through
device authentication instead of accepting tenant or device fields in request
bodies. Canonicalization binds it into the manifest envelope. The canonical JSON
digest becomes the manifest ID.

Raw objects are identified by exact SHA-256 and byte length. Custody is
tenant-scoped, verifies content before registering it, treats an identical retry
as a no-op, and rejects conflicting content. Providers that AgentsView does not
recognize or excludes from remote sync are rejected before their bytes enter
custody.

A manifest can commit only after every referenced object exists and verifies.
The PostgreSQL acceptance transaction then:

1. checks the expected parent receipt against the current source head;
1. records the manifest, file entries, and ordered object references;
1. assigns a monotonically increasing generation and durable receipt;
1. creates the corresponding parse job; and
1. advances the source head and retires its previous pending parse job.

Repeating the same capture returns its existing receipt. Reusing a capture
identity for different content or committing against a stale parent fails
closed. Accepted manifest metadata is append-only. PostgreSQL holds custody
metadata and processing state; the object store holds the authoritative raw
bytes and canonical manifests.

## Device authentication contract

Enrollment creates an immutable device ID and a random credential. The clear
credential is returned once; PostgreSQL retains only its SHA-256 digest.

An active device exchanges that credential for an opaque, short-lived token.
Tokens can be restricted to one or more fixed operations:

- missing-object negotiation;
- object upload;
- manifest commit; and
- status reads.

Token authentication derives the tenant and device from server-side records and
checks the required scope and expiry. PostgreSQL stores only the token digest.
Revoking a device prevents new token issuance and immediately makes its
outstanding tokens unusable. A human-readable device name is display metadata,
not authorization identity.

## Security and deployment boundary

Raw provider files can contain prompts, responses, tool activity, paths, and
other sensitive data. Hosted raw sync is not end-to-end encrypted: the server
must be able to read retained source files to parse them.

The implemented foundations isolate object and metadata identities by tenant and
do not deduplicate across tenants. A production deployment must also provide TLS
in transit, encryption at rest for object storage, PostgreSQL, backups, and
worker scratch space, plus access controls around device enrollment and
revocation. Explicit hosted provisioning installs forced PostgreSQL row-level
security, tenant constraints and schema binding; runtime validation rejects
weakened protections. This is one tenant per instance, not request-multiplexed
tenancy.

Treat the HTTP routes as the protocol between the bundled laptop client and a
hosted AgentsView deployment, not as a general integration API. Enrollment and
lifecycle controls remain operator-managed; the provisioning and bounded reparse
commands above are the implemented operator entry points.

Explicit parent and tool-subagent links first use their own source's historical
proof. Removed or excluded same-source proof prevents fallback. When no such
proof exists, a link may resolve across files only within the same tenant,
device, provider, and configured root, and only to one eligible content cohort.
Conflicting candidates remain unresolved. Fresh session, timing, and sidebar
reads use this rule. A target-only graph change does not necessarily notify an
unchanged owner's session stream; graph-only live refresh is not guaranteed.

## Native HTTP request signing

Native HTTP request signing is available in 0.46.0 and later. It adds an
independent HMAC key to existing device or reader authentication. Browsers
continue using the normal viewer listener.

Create private key and replay files in an isolated operator-owned directory:

```sh
agentsview signing keygen /srv/agentsview-signing/device-signing.key
agentsview signing init-replay /srv/agentsview-signing/request-replay.db
```

These commands create new files exclusively. They never overwrite a key or
replay database and never print the key. A key contains 64 random bytes encoded
as base64. Key and policy files must be private regular files. Unix-like systems
reject group and other access. macOS also rejects extended ACL grants to anyone
other than the current user or root. If a new file inherits an untrusted grant,
creation fails before writing any key or replay data. Windows applies a private
ACL when creating the file and accepts grants only for the current user, SYSTEM,
and built-in Administrators. Do not pass secret values as command arguments or
place them in ordinary AgentsView configuration.

An operator supplies a private JSON policy file. This neutral example
illustrates a contributor grant; use an enrolled immutable device ID. Use
absolute paths: relative paths resolve against the server's working directory,
not the policy file's directory.

```json
{
  "external_url": "https://history.example.com/native",
  "listen": "127.0.0.1:18081",
  "replay_db": "/srv/agentsview-signing/request-replay.db",
  "keys": [
    {
      "id": "device-1",
      "key_file": "/srv/agentsview-signing/device-signing.key",
      "grant": "contributor",
      "device_id": "enrolled-device-id"
    }
  ]
}
```

Set `AGENTSVIEW_MACHINE_SIGNING_POLICY` to this file when starting `serve` or
`pg serve`. The optional machine listener defaults to `127.0.0.1:18081` and
rejects non-loopback bindings. It is separate from managed browser proxy setup
and never opens a public route. It serves plain HTTP to a trusted TLS terminator
on the same host, and accepts connections only from loopback addresses. The
terminator must remove exactly the external prefix and preserve the remaining
path and raw query. Forwarded headers never determine the signature authority or
grant localhost privileges. Only requests that pass signature verification are
written to the request log.

Native clients enable signing with these environment variables:

```sh
export AGENTSVIEW_SIGNING_URL=https://history.example.com/native
export AGENTSVIEW_SIGNING_KEY_ID=device-1
export AGENTSVIEW_SIGNING_KEY_FILE=/srv/agentsview-signing/device-signing.key
```

Keep using the existing device credential for raw sync, or the existing bearer
token for reader commands and MCP HTTP access. A reader policy entry uses
`"grant": "reader"` and omits `device_id`. The reader bearer is the server's
main `auth_token`, so a reader machine also holds full access to the main
listener wherever that listener is reachable.

Clients sign only requests to the origin in `AGENTSVIEW_SIGNING_URL`. Requests
to any other host, such as a local daemon or an HTTP remote-sync peer, keep
their existing unsigned transport. On the signing host, plain HTTP and paths
outside the configured prefix fail before credentials are sent. Signed clients
never follow redirects, and signing never falls back after rejection. MCP
results from a signed server omit browser session links, because the machine
listener serves no browser UI.

| Grant       | Supported operations                                                                                                                                                                                                                                                                                           |
| ----------- | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Contributor | Device token exchange, missing-object negotiation, resumable upload initiation/PATCH/HEAD, manifest commit, raw status and health                                                                                                                                                                              |
| Reader      | Version/ping, session lists and stored session/message/tool/activity/timing/usage reads, usage summaries and pairwise comparisons, recent edits, tool and signal analytics, activity reports, projects/machines/agents/branches, search, recall reads and queries, memory status, session/server event streams |

Reader memory queries always skip usage recording on the server. The machine
version response advertises read-only capabilities and non-recording recall
through `X-Agentsview-Recall-Queries: non-recording`. Reader bearer
authentication is required even if the main listener does not require it.
Contributor grants bind one device; native tokens still determine the tenant,
expiry and operation scopes. Valid signing never admits configuration/credential
management, shutdown, sync, publishing, resume/execution, directory opening,
arbitrary filesystem reads, profiling or other unlisted operations.
Localhost-only search reveal is denied.

### Wire and resource limits

The strict [RFC 9421](https://www.rfc-editor.org/rfc/rfc9421.html) profile uses
`sig1` and `hmac-sha256`. Ordered covered components are `@method`,
`@target-uri`, `content-digest`, `content-type`, `authorization`,
`x-agentsview-device-id`, `upload-offset` and `x-agentsview-search-intent`.
Optional fields are explicitly present with empty values. The final
signature-base line is `@signature-params`; there is no trailing newline.
Parameters are ordered `created`, `expires`, `nonce`, `keyid`, `alg`. Signatures
last at most 30 seconds, allow five seconds of future clock skew, and use a
fresh 24-byte random base64url nonce per explicit transport attempt. Expiry is
exclusive and is checked when the request headers arrive, so a slow body may
finish after the signature expires. Key IDs use 1–128 ASCII letters, digits,
periods, underscores or hyphens. The MAC must be exactly 32 bytes.

[RFC 9530](https://www.rfc-editor.org/rfc/rfc9530.html) `Content-Digest` covers
the exact body bytes, including empty bodies. The signer supplies
`application/octet-stream` when no content type is set. Signed bodies are
bounded to 4 MiB in memory; existing smaller control-route limits still apply.
The listener serves at most 32 concurrent signed requests, including at most
eight event or session streams, and returns `503` with `request_signing_busy`
when either limit is full. Header verification and body transfers each run at
most eight at a time; further requests wait for a slot instead of failing, and
requests without a body never wait for uploads. Headers and targets are limited
to 16 KiB, header reads to five seconds, and each body transfer to two minutes,
so a 4 MiB upload chunk needs about 280 kbit/s. The verifier authenticates
headers before reading a body, checks its digest, then rechecks policy and
native credentials before durable replay admission. Admission must finish within
150 seconds after the signature expires.

Only canonical origin-form paths are supported: encoded path aliases, percent
encoded path segments, dot segments, repeated slashes and backslashes are
rejected. Raw query order and encoding, including a trailing `?`, remain signed.
Duplicate covered fields or signature parameters, alternate signature syntax,
trailers and content encoding are rejected. A prefix change requires restarting
the listener and updating clients. Opaque retries inside Go's HTTP transport may
replay a signature and be rejected; explicit token-refresh, upload recovery and
stream reconnect attempts receive fresh signatures.

### Rotation, recovery and deployment prerequisites

The server rereads the policy and key files for each request, and again after
the body arrives and before nonce admission. Add a new key ID, provision its
private file to the native client, switch the client, then remove the old policy
entry. Removal or an unreadable or invalid policy fails closed; already admitted
requests may finish. Listener URL, prefix, state or binding changes require
restart. Revoking a device remains the independent way to revoke native upload
credentials and tokens.

The dedicated SQLite replay database is separate from the session archive.
[EXTRA durability](https://www.sqlite.org/pragma.html#pragma_synchronous)
flushes database and journal writes before dispatch. Unix-like systems also sync
the containing directory after initial creation and journal deletion. SQLite's
Windows VFS does not sync directories. Transactions admit hashed nonces, retain
each nonce until 150 seconds after its signature expires, bound live state to
100,000 entries, and retain a wall-clock watermark. Concurrent processes
accepting the same keys must share this database on a supported local
filesystem. Separate hosts require disjoint keys; copying independent replay
files is unsafe. Clock rollback, exhausted state, lock timeout, missing/corrupt
state or failed persistence denies requests. Never delete or restore older
replay state to clear an error. If state is lost, revoke and rotate every
accepted key before explicitly initializing a new file. The session archive is
never changed by replay recovery. A handler failure still consumes its nonce;
retry with a fresh signature and the existing idempotent upload/receipt
protocol.

If `signing init-replay` fails after creating its file, it retains that file and
will not overwrite it on retry. Stop the machine listener, retain the failed
file, revoke and rotate every accepted signing key, then initialize a different
private path with `agentsview signing init-replay ./request-replay-new.db`.
Update `replay_db` in the policy and restart the listener. This recovery also
applies to missing or corrupt state. Retaining the failed file avoids deleting
state another process might have opened during initialization.

Raw capture still needs local provider discovery, consistent source snapshots,
bounded spool space and durable upload checkpoints. Signing does not create a
second ingestion pipeline or provide missing hosted embedding, quota, retention
or backfill features. Direct `pg push` and PostgreSQL reads use database
protocols; HTTP signing does not protect them. HTTP reader/search/memory/MCP
functionality is limited by the hosted server's independently available
projection and indexes. Storage objects continue through the native upload
route; this change introduces no presigned object-storage URL transport or
forwarding of API credentials to storage origins.

Before exposing any route, verify the supporting release, enroll least-privilege
credentials, select an external prefix, verify TLS certificates and trusted
rewriting, and probe allowed/denied/unsigned/tampered/replayed requests from
outside the network. Plan rollback by removing the machine route and stopping
its listener while retaining replay state; revoke signing keys and native device
credentials separately. No public routing or deployment is performed by this
feature.
