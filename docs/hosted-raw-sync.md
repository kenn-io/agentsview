---
last_edited: 2026-12-30
title: Hosted Raw Sync
description: Upload original session files to an operator-managed server and resume interrupted transfers
---

Hosted raw sync uploads original agent session files from your machines to an
operator-managed server. Your operator gives each device its credentials, and
the client saves upload progress across restarts and resumes interrupted
transfers. To keep the hosted copy current, run `agentsview source raw watch`.

```mermaid
flowchart LR
    Files["Original agent files"] --> Client["source raw watch"]
    Client -->|"authenticated upload"| Server["Hosted raw-sync server"]
    Server --> Storage["Retained source files"]
    Server -->|"commit receipt"| Client
    Client --> Checkpoint["Local upload checkpoint"]
    Storage --> Parser["Isolated server parsing"]
    Parser --> PostgreSQL["PostgreSQL projection"]
    PostgreSQL --> Embeddings["Server embeddings"]
```

To make uploaded sessions browsable, enable `raw_derivation` on an explicitly
provisioned hosted tenant. The server can parse accepted generations directly
into PostgreSQL without a SQLite archive in the middle, though SQLite databases
captured from providers remain valid source artifacts. Hosted raw sync does not
carry archive labels or launcher parent links, and label filters match nothing
on hosted sessions.

When you configure embeddings, the server builds vectors from uploaded sessions
for meaning search. The embedding worker checks stored session progress instead
of reading the raw embedding outbox. Permanently rejected messages stay
unindexed until the session revision or embedding generation changes, while
other messages remain searchable. Transient endpoint failures retry on the next
worker poll, and rate-limited sessions do not block later ones. Within the same
session ID and embedding generation, the server reuses vectors when document
keys, content hashes, and chunk coverage match. Ordinary raw edits create a new
session ID, so the server embeds that session again. Cross-session vector reuse
is deferred to Kit.

Your operator manages device enrollment and revocation and gives each laptop a
server URL, device ID, and credential. There is no public enrollment command or
HTTP endpoint. Broader delivery work, including accepted-generation retention,
garbage collection, and disaster rebuilds, is tracked in
[agentsview#1352](https://github.com/kenn-io/agentsview/issues/1352).

## Provision a hosted instance

Run one PostgreSQL schema, one restricted runtime role, and one server instance
per tenant. Requests cannot pick arbitrary tenants. Each schema is permanently
bound to its tenant, and runtime connections check that binding along with
forced row-level security, constraints, indexes, and the protected catalog
before serving traffic or leasing work. Provisioning and upgrades require a
separate schema-owner connection.

Configure both an owner target and a runtime target in your protected operator
configuration. Supply real connection URLs and a generated cursor secret from
your secret manager or protected config file. The values below are placeholders,
not environment-variable interpolation. Point both targets at the same tenant
and schema, and make the runtime target the effective default:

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

Provisioning installs or upgrades the hosted tables and protections. It does not
create login roles or grant runtime access. It keeps existing derived rows, and
any existing raw rows must already belong to the chosen tenant. Unknown
relations, unmanaged vector layouts, or conflicting ownership can block
adoption. Plan imports and schema upgrades during an operator-controlled
maintenance window. Runtime startup never migrates or provisions the hosted
schema.

To enable meaning search, install pgvector in the database and configure
`[vector]` and `[vector.embeddings]` on the server before you provision. Use the
same embedding configuration when you start the server. If you change the model
or its recipe later, provision again so the owner creates the new generation's
chunk table. Older generation tables stay in place for you to manage. For
example, here is an OpenAI-compatible embedding endpoint:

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

For other models and endpoints, see the
[vector configuration reference](semantic-search.md#enabling-vector).

Create a separate login role with
`NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE NOREPLICATION NOINHERIT`, set
its credential through your normal PostgreSQL administration process, and grant
it `CONNECT` to the database. This role must own no application objects and have
no role memberships, database or schema `CREATE`, sibling-schema data access, or
callable application `SECURITY DEFINER` functions. Remove inherited `PUBLIC`
grants where needed, including `CREATE` on the public schema on older PostgreSQL
installations. Do not grant `TRUNCATE`, `TRIGGER`, or `REFERENCES` on hosted
tables.

For a newly provisioned schema, the following grants cover full and transcript
content, custody, publication, bounded reparse, and supported curation. Replace
`hosted_sessions` and `hosted_runtime` with your schema and restricted role,
then run these statements as the owner before starting the runtime:

```sql
GRANT USAGE ON SCHEMA hosted_sessions TO hosted_runtime;
GRANT SELECT ON ALL TABLES IN SCHEMA hosted_sessions TO hosted_runtime;
GRANT UPDATE (dialogue_text, dialogue_is_content)
  ON hosted_sessions.messages TO hosted_runtime;

GRANT INSERT ON hosted_sessions.raw_device_tokens,
  hosted_sessions.raw_manifest_entries, hosted_sessions.raw_manifest_objects,
  hosted_sessions.messages, hosted_sessions.tool_calls,
  hosted_sessions.tool_result_events, hosted_sessions.usage_events,
  hosted_sessions.session_plan_usage, hosted_sessions.session_usage_totals,
  hosted_sessions.secret_findings, hosted_sessions.raw_projection_generations,
  hosted_sessions.raw_source_contributions,
  hosted_sessions.raw_session_public_aliases,
  hosted_sessions.raw_embedding_outbox TO hosted_runtime;

GRANT UPDATE (observed_outcome, observed_repeat, sequence_ending)
  ON hosted_sessions.tool_calls TO hosted_runtime;

GRANT INSERT, UPDATE ON hosted_sessions.raw_objects,
  hosted_sessions.raw_source_heads, hosted_sessions.raw_ingest_jobs,
  hosted_sessions.raw_source_projections, hosted_sessions.raw_session_groups,
  hosted_sessions.raw_content_revisions, hosted_sessions.raw_session_branches,
  hosted_sessions.raw_corpus_state, hosted_sessions.raw_projection_rollouts,
  hosted_sessions.excluded_sessions TO hosted_runtime;
GRANT INSERT ON hosted_sessions.raw_manifests TO hosted_runtime;
GRANT SELECT, INSERT, UPDATE, DELETE ON hosted_sessions.raw_message_dialogue
  TO hosted_runtime;

GRANT INSERT, UPDATE, DELETE ON hosted_sessions.raw_upload_sessions,
  hosted_sessions.sessions, hosted_sessions.session_sources,
  hosted_sessions.pinned_messages, hosted_sessions.raw_curation,
  hosted_sessions.raw_pins TO hosted_runtime;
GRANT INSERT, DELETE ON hosted_sessions.starred_sessions,
  hosted_sessions.raw_session_links TO hosted_runtime;
GRANT INSERT, DELETE ON hosted_sessions.friction_findings,
  hosted_sessions.friction_digest_skipped_sessions TO hosted_runtime;
GRANT UPDATE ON hosted_sessions.friction_digests TO hosted_runtime;
GRANT DELETE ON hosted_sessions.friction_digest_sessions,
  hosted_sessions.friction_filing_state,
  hosted_sessions.insights TO hosted_runtime;
GRANT INSERT, UPDATE, DELETE ON hosted_sessions.friction_patterns
  TO hosted_runtime;

GRANT INSERT, UPDATE, DELETE ON hosted_sessions.model_pricing TO hosted_runtime;
GRANT INSERT, DELETE ON hosted_sessions.model_pricing_bands TO hosted_runtime;
GRANT INSERT, UPDATE ON hosted_sessions.genai_pricing,
  hosted_sessions.pricing_meta, hosted_sessions.sync_metadata TO hosted_runtime;

GRANT USAGE ON SEQUENCE hosted_sessions.raw_ingest_jobs_id_seq,
  hosted_sessions.tool_calls_id_seq, hosted_sessions.tool_result_events_id_seq,
  hosted_sessions.usage_events_id_seq, hosted_sessions.pinned_messages_id_seq
  TO hosted_runtime;
```

For an existing deployment, run
`agentsview replica pg hosted-provision provision` first, then apply the
`raw_message_dialogue`, `UPDATE (dialogue_text, dialogue_is_content)`, and
pricing grants above as the owner. `ON ALL TABLES` grants cover only tables that
existed when they ran, and the runtime fails startup until provisioning and the
required raw sync grants are complete. The pricing grants are optional; they
enable automatic price refresh.

Hosted servers refresh prices at startup and daily. The runtime role needs the
pricing grants above to save them. Without those grants, the server logs the
error and keeps saved prices, or uses built-in rates when none are saved.

Hosted storage keeps retained dialogue in `raw_message_dialogue` and copies it
into materialized message rows. When dialogue repeats a message's content,
AgentsView stores it once. The retained row is marked instead of holding a
second copy, and the materialized row stores NULL, which message search reads as
the content.

Provisioning keeps `pg_trgm` in `public`, so dropping a tenant or mirror schema
cannot remove the extension that every tenant's message-search indexes use. It
installs the extension there, or moves it there if a PostgreSQL mirror in the
same database installed it in the mirror schema. If the owner cannot do either,
provisioning logs the command to run and search scans `messages`. A database
superuser can run `CREATE EXTENSION pg_trgm SCHEMA public` or
`ALTER EXTENSION pg_trgm SET SCHEMA public`, then run provisioning again.

The sequence names above match those created by provisioning. For an adopted
schema, resolve the actual owned sequence with `pg_get_serial_sequence`. Serial
IDs need `USAGE` or `UPDATE`, while identity-generated IDs need no separate
sequence grant. Enrollment needs an operator credential with device-write
privileges, which the runtime grants intentionally omit.

If you set `archive_content = "usage"`, also grant `SELECT` on
`vector_generations` and `SELECT, DELETE` on existing `vector_documents`,
`vector_push_state`, and each existing `vector_chunks_g<ID>` table named by a
generation. That removes any previously retained indexed content without
creating or consuming embeddings. Before reporting ready, the runtime checks the
grants for your configured policy and reports missing privileges instead of
silently disabling hosted processing.

When `[vector]` is enabled for stored content, also grant
`SELECT, INSERT, UPDATE, DELETE` on `vector_documents` and `vector_push_state`,
`SELECT, DELETE` on each existing `vector_chunks_g<ID>` table registered in
`vector_generations`, and `INSERT` on the configured generation's chunk table.
Repeat the chunk-table grants after you provision a new generation. On a machine
configured with the hosted PostgreSQL target and query endpoint, search uploaded
sessions with `agentsview session search --pg --semantic "your query"`.

Start the effective default target:

```bash
agentsview replica pg serve
```

Named targets follow their ordinary selection rules, and a single-target
deployment can place the same hosted keys under `[pg]`. `AGENTSVIEW_PG_URL` and
`AGENTSVIEW_PG_SCHEMA` override only the effective default target and do not
rewrite the separate named owner target. `replica pg push` refuses a
hosted-owned schema before mutation, even if the client omits its hosted
configuration fields. Use a separate legacy schema for local pushes.

The server stores uploaded files under the AgentsView data directory, so the
server's user must be able to write to that directory. Lock files in a separate
directory protect those stored files. By default, the server puts that directory
under the home directory of its effective uid, which it looks up in
`/etc/passwd`. If the server runs as a uid with no passwd entry, set
`DOCBANK_LOCK_DIR` to an absolute, writable path. A container started with
Kubernetes `runAsUser` or `docker --user` is the common case. The published
image already sets `DOCBANK_LOCK_DIR=/data/docbank-locks`. If you move the data
directory off `/data`, move this path with it. Without a lock directory, every
upload fails with a 500 response, which the client retries as transient, and the
server log shows `raw sync request failed: ... resolving effective user`.

## Isolation and processing limits

Hosted parser activation requires Linux amd64 or arm64, a cgo-enabled build,
user/mount/network namespaces, `close_range`, and seccomp with thread
synchronization. At startup, the server tests actual source visibility inside
the sandbox before claiming a job. Unsupported kernels, containers, non-Linux
hosts, and Linux builds without cgo fail closed, with no in-process parser
fallback. The positive kernel suite has run on amd64; arm64 has compile proof
and still needs an execution gate on that architecture.

Each parser child receives only bounded protocol pipes and a minimal
environment. Before Go initializes, a pre-runtime constructor closes inherited
descriptors above stderr. The child sees a read-only source mount inside an
otherwise empty, read-only jail. Filesystem escape, networking, and process
creation are denied, and seccomp applies to every existing thread while allowing
only constrained runtime thread creation. No external sandbox helper is
required.

| Limit                                        | Value                                            |
| -------------------------------------------- | ------------------------------------------------ |
| Worker concurrency                           | One sequential job per instance                  |
| Poll interval                                | Default 5 seconds; maximum 60                    |
| Whole attempt wall time                      | Default 60 seconds; maximum 300                  |
| Attempts per selected generation             | Default 5; maximum 10; 6 / 11 after interruption |
| Retry backoff                                | Exponential from 1 second, capped at 60 seconds  |
| Lease / heartbeat                            | 60 seconds / 10 seconds                          |
| Materialized source bytes                    | 1 GiB                                            |
| Parser stdout / stderr                       | 512 MiB / 64 KiB                                 |
| Child address space / data                   | 4 GiB / 1 GiB                                    |
| Child Go memory target                       | 768 MiB                                          |
| Child CPU / open descriptors                 | 30 seconds / 64                                  |
| Manifest bytes / entries / object references | 1 MiB / 4,096 / 16,384                           |

Custody can accept files larger than the materialization limit. Those captures
stay retained, though this worker cannot project them. If a selected generation
hits the materialization or parser-output byte limit, it fails immediately with
a `size_limit` diagnostic, while other failures keep bounded retries. Streaming
the parser result avoids building a separate complete JSON buffer, though the
parser, hosting process, and projection still hold normalized content in memory,
and child memory limits do not bound the hosting process. The server treats
accepted source bytes as untrusted even after device authentication. Publication
writes normalized rows, source proof, identity changes, curation, and the job
outcome atomically under the selected generation and lease fence. Partial
results keep older proof for unresolved members and retry finitely. Attempts
that end without an outcome, including those interrupted by a restart, count
toward `raw_max_attempts`. To allow for a restart, the worker runs once past
that limit before another claim fails the job with error class `lease`.
Exhausted jobs stay failed until a new source or processing-version selection
provides new work, or an operator runs `replica pg raw-reparse --repair`.

A capture whose canonical manifest exceeds 1 MiB is never uploaded. The laptop
names the source in a `raw capture rejected` warning on standard error, reports
the backfill or watch pass incomplete, continues with other sources, and keeps
the generations already uploaded for that source.

Equivalent content from several devices coalesces when it shares a stable
provider session identity. Piebald's numeric database IDs, Hermes session IDs,
and Antigravity CLI conversation IDs stay scoped to their physical source, so
unrelated chats, profiles, or devices do not merge. Without a stable provider
identity, sources stay separate even when their content matches.

Device machine filters are available in 0.47.0 and later. The **Machine** filter
lists contributing devices by their enrollment display names. Its stable
selector is `raw-device:<hex-encoded-device-id>`, which uses the lowercase
hexadecimal UTF-8 representation of the enrolled device ID. Display names do not
need to be unique. Selecting several devices matches sessions supplied by any of
them and counts each shared session once in the result. This filter selects
whole sessions rather than allocating their tokens or cost between devices.
Session and search responses include the contributing IDs in `source_machines`,
while `machine` stays `hosted` for compatibility. The session browser shows the
source names, including all contributors to a shared session, and retained
contributions stay selectable after their source file has left the device. Usage
machine breakdowns and top-session rows still report hosted sessions under the
`hosted` machine.

A shorter transcript shares the longer copy's displayed session when every
retained message and usage event matches its prefix and the source metadata
agrees. Each source keeps its captured revision. When a later snapshot of the
longer source no longer contains the session, the shorter copy appears again.
Changed messages, conflicting metadata, or several divergent continuations stay
separate variants, and the bare session ID is then ambiguous. That removal
retracts only that source's proof.

A source file that disappears from its device does not remove its sessions.
`agentsview source raw watch` reports the disappearance as a tombstone, and the
server records it as the source's current generation. The sessions that source
last supplied stay listed and searchable with their names, stars, pins, and
source proof. If the file returns, its new snapshot updates the same sessions.
Only three things remove a hosted session: the user deletes it, the parser
excludes it, or a later snapshot of a source that reports its full contents
omits it.

A departed source sends no further snapshot. If its copy of a session conflicts
with another device's copy, the two stay separate variants and the bare session
ID stays ambiguous. Deleting the departed variant resolves the conflict.

A departed source has nothing left to parse, so `replica pg raw-reparse` leaves
its retained sessions as the earlier parser produced them. Sessions hidden by a
tombstone processed before this rule took effect stay hidden until their source
returns, while their raw files and manifests remain in custody.

Names, stars, and pins survive compatible publication, and ambiguous identity
never silently picks a transcript. Owner imports that change legacy identity
must retry their transaction on serialization failure, `SQLSTATE 40001`, if
publication or curation holds a conflicting identity lock. Ordinary legacy
content and curation writes do not take those identity locks.

Search and session reads keep one read-only PostgreSQL snapshot for each hosted
store operation, including transcript rows, public identities, links, and pins.
Concurrent publication does not invalidate that operation. A later operation can
see a newer publication, and a composed HTTP response does not share one
snapshot across operations. Activity-report source probes still check live
content, identity, and parser selection revisions so report construction can
detect changed inputs.

Selecting a parser job does not expire browsing cursors, while publishing
changed identities does. The sidebar and activity report reload when their next
page hits an expired cursor, and the API returns a bad-request response for
invalid or expired cursors.

Hosted raw derivation accepts `tool_result_images = "keep"` or `"drop"`. It
rejects `"offload"` at startup because it has no hosted image asset store. This
restriction does not prevent serving existing hosted sessions with
`raw_derivation = false`.

The maintenance pass examines at most 64 indexed pending signal rows with a
10-second timeout and does not scan the archive during idle polling. On
shutdown, the server cancels and joins worker, materializer, and parser work
before closing custody and PostgreSQL.

## Reparse and rollback

After an executable upgrade changes the parser data version, Friction Log rules,
or hosted parser runtime version, schedule current heads explicitly in bounded
batches:

```bash
agentsview replica pg raw-reparse hosted --run-id parser-rollout-1 --batch-size 64
```

Repeat the same run ID until the command output contains `complete=true`. Each
call selects at most 1 to 256 heads and saves its keyset checkpoint atomically.
The run ID is bound to the executable's processing version. Equal manifest and
version selection is idempotent. A new run ID does not resurrect completed or
exhausted jobs for that same selection. Startup and idle polls perform no
reparse scan. Use a new run ID after the processing version changes; an earlier
run stays bound to its original version. Upgrading alone does not reselect
retained failures.

After you fix the cause of a failed job, give it a fresh attempt budget:

```bash
agentsview replica pg raw-reparse hosted --repair --batch-size 64
```

Repeat the command until it prints `Rescheduled 0 failed jobs`. If the count
stops reaching zero while health still lists the same failures, those jobs are
failing again. Fix their cause or raise `--batch-size`, up to 256. Repair uses
this executable's processing version and is safe to repeat. It reschedules only
failed jobs still selected for current heads and leaves healthy jobs,
in-progress jobs, and heads at other versions unchanged. `--repair` and
`--run-id` are mutually exclusive.

A source whose file has left its device has a tombstone as its current head.
Reparsing it changes nothing, so its retained sessions keep the output of the
parser that last read the file.

To stop derivation, set `raw_derivation = false` and restart. Keep `raw_tenant`,
authentication, the cursor secret, and the tenant-bound runtime connection.
Hosted public reads and raw custody stay available, and accepted new manifests
still select their current processing version. Removing `raw_tenant` from an
owned schema fails rather than exposing physical storage identities. This
rollback does not convert the schema back to a `replica pg push` destination.

Back up PostgreSQL metadata and the immutable raw repository together. Automated
retention and garbage collection of accepted generations, disaster rebuilds, and
enrollment UX remain outside this release.

## Verify parity before cutover

Before switching readers from a legacy `replica pg push` schema to a hosted
raw-sync schema, stop pushing to the legacy target, let `source raw backfill` or
`source raw watch` drain, and compare both schemas with `replica pg raw-parity`:

```bash
agentsview replica pg raw-parity --legacy legacy hosted --json
```

Omit `hosted` to use `default_pg`. Both targets must already be migrated to a
current schema, and the hosted parse worker must run the same processing version
as the CLI binary. To compare one laptop at a time, pass
`--machine <legacy-machine>` and `--device <hosted-device-id>` together, and
optionally `--provider <agent>`. Unscoped runs treat Piebald, Hermes, and
Antigravity CLI sessions and host-prefixed legacy IDs (`host~id`) as unmatchable
or legacy-only; pass `--machine` and `--device` together to pair them. To verify
an adopted schema that holds both retained legacy rows and new raw projections
in one schema, pass the same hosted target name to `--legacy` and as the hosted
target.

Each target runs inside a `REPEATABLE READ READ ONLY` transaction, and a
least-privilege role with `SELECT` on the session content, exclusion, and raw
metadata tables is enough. When comparing two separate targets, the command
reads `raw_corpus_state` before and after the run and marks the report
`unstable` if hosted projections changed while the check ran.

The comparison matches legacy and hosted sessions by exact agent and recorded
parser session ID, checks both materialized aliases and source-owned
`raw_session_links` for parent, subagent, and `counted_under` relationships, and
compares complete persisted rows across `sessions`, `messages` (including
persisted usage counters), `tool_calls`, `tool_result_events`, `usage_events`,
`session_plan_usage`, `session_usage_totals`, `secret_findings`, and
`friction_findings`. Transport IDs, custody paths, clocks, curation state, and
archive-local labels stay masked. Version-gated checks (friction, secrets, and
quality signals) record report-level `notes` counts when rules versions differ
or recency signals are still pending, and fail if hosted is missing versioned
derivation that legacy already has. Local project overrides (`project_assigned`)
are noted so operators can distinguish manual project rules from parser drift.

The report emits counts, report-level `notes`, per-device/provider readiness in
JSON, safe session references, and differing field names, capped at 100
discrepancies with an `omitted_discrepancies` counter when more exist. It never
prints transcript text, tool inputs, paths, or connection strings.

`replica pg raw-parity` exits with status `0` only when `pass` is `true`: hosted
state remained stable, every current source head in scope is projected at this
binary's processing version with at least one projected head and one matched
equal session, and zero sessions differ, remain one-sided, or stay ambiguous or
unmatchable. When the check completes with `pass=false`, it writes the full
report and exits with status `2`. Configuration, privilege, or database errors
exit with status `1`.

## Backfill existing laptop sources

If a laptop already has session history, run a finite backfill before you start
the watcher. The backfill command reads the same configured filesystem roots as
local sync, capturing and uploading original provider files without opening,
parsing, or changing the local SQLite archive. S3 roots are not accepted.

Pick a stable run ID and select every provider included in this migration:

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

You can set the batch size from 1 to 512 and change it between attempts. The run
ID is bound to the device, server, selected providers, and the root entries as
written in the configuration. Reordered or duplicate provider flags describe the
same selection, whereas a changed device, provider set, root entry, or root
order needs a new run ID, because the order in the configuration decides which
root owns a file that two overlapping roots both contain.

For both backfill and watch, the checkpoint is bound to one server URL,
including any path prefix. For example, `https://agents.example.com/team-a` and
`https://agents.example.com/team-b` are separate destinations, and a new run ID
does not let a different destination reuse receipts. To point at another server,
pick a separate `AGENTSVIEW_DATA_DIR` and enroll a device there. An older
checkpoint with uploads but no recorded server also requires a separate data
directory and a newly enrolled device, because the client cannot establish where
those uploads went. Your original checkpoint and local archive remain intact.

A run starts only when every configured root of the selected providers exists.
If one is missing, such as a stale entry or an unmounted drive, the command
exits with status 1 before saving the run. Mount the root or remove it from the
configuration, then run the command again. A new Crush run also rejects an
existing `projects.json` that cannot be read or decoded. Repair the registry
before retrying. Once a run starts, it keeps the roots it resolved on its first
attempt, so captured work still uploads after a source root is unmounted. It
also saves Crush's registry-derived project paths, so later registry changes,
including a broken registry, do not alter the attribution of resumed uploads.

Each invocation is finite and does not sleep until a failed or deferred upload
becomes eligible. An incomplete attempt prints current aggregate progress and
exits with status 2. Fix the unavailable root, local spool capacity, device
authorization, network, or server rejection, then run the same command again.

For Pi, Oh My Pi, OMO, StepCode, and Prime Agent, a transcript or directory
symlink that points outside its configured root, or a directory symlink cycle,
writes a warning to standard error naming the provider and symlink path and
leaves discovery incomplete for that provider. Healthy transcripts still upload,
while backfill cannot finish and watch defers deletions until the symlink is
removed or points inside the root.

Two failures end a run for good. Repeating the run cannot finish it, so start a
new run ID to capture the affected source again:

- `rejected`. The server permanently refused a capture in the run. Fix the
  source first.
- `capture_lost`. A capture was removed from the local spool before it uploaded,
  for example by checkpoint recovery after a missing object.

JSON output is one object containing `captured`, `acknowledged`, `pending`,
failure counters, and an explicit `complete` field. Human output states
`complete` or `incomplete` directly. Neither output nor errors include source
paths, transcript content, credentials, receipts, or raw server responses.

Once the same immutable run reports `"complete":true`, its saved result is
historical proof. Repeating it does not rediscover sources, contact the server,
or create another generation, even if files were appended or the old root is no
longer mounted. After you see that result, start the watcher to capture later
changes:

```bash
agentsview source raw watch
```

Keep the same device ID, credential, server, and provider configuration for the
handoff. Because the watcher owns the same checkpoint writer and continues from
the acknowledged source heads left by the backfill, do not run both commands at
the same time.

### Hermes homes and profiles

Hermes supports native raw backfill and watch; pass `--provider hermes` to
select it during backfill. Upgrade the hosted parse worker before you upload
Hermes raw captures. If an older worker already failed a Hermes job, upgrade the
worker and run `replica pg raw-reparse --run-id <new-run-id>`;
`raw-reparse --repair` does not pick up jobs that an older worker failed.

Each home or profile uploads as one source: an online backup of `state.db`, when
present, plus its JSONL and legacy `session_*.json` transcripts. The backup
includes committed WAL content, and AgentsView does not upload SQLite
coordination files separately. AgentsView also supports homes containing only
legacy transcripts. Augure Desktop remains separate and does not support raw
capture.

Every selected home or profile container must exist. A default configuration
selects `~/.hermes/sessions`, `~/AppData/Local/hermes/sessions` and
`~/.hermes/profiles` on every operating system, and backfill refuses to start
while a selected root is missing. Set `hermes_sessions_dirs` to the roots that
exist before the initial backfill.

How a root is spelled decides what it captures:

- `~/.hermes/sessions`, or any bare `.../sessions`, is the transcript directory
  of its parent home, so the home is `~/.hermes` and its database is
  `~/.hermes/state.db`. When that `sessions` is a link to a directory outside
  the home, even a missing one, raw capture still uploads the home's own
  database, never one next to the link's target. The outside transcripts are
  not uploaded with the home, so discovery for that home stays incomplete and
  warns. Adding that directory to `hermes_sessions_dirs` uploads it as a
  separate source under its own root; the home's warning and incomplete status
  remain. A link to another directory inside the home keeps that directory's
  transcripts, and raw watch also watches the home's database and its WAL.
- `.../state.db` makes its directory the home, whether the database exists yet
  or not, including `~/.hermes/profiles/state.db`, which selects that database
  alone unless `~/.hermes/profiles` is also configured as a container. Use it
  for a home whose own directory is named `sessions`: a bare `.../sessions`
  that contains its own `state.db` or `sessions/` is skipped as incomplete
  discovery, with a message naming the `.../sessions/state.db` spelling to
  configure instead.
- Any other directory, including a link to another home's `sessions/`, is a home
  or a flat transcript directory of its own and never picks up a database next
  to it. An alias to a directory named `sessions`, `state.db` or
  `.hermes/profiles` is uploaded as that directory's own home, never as a
  container and never as its parent home.
- `~/.hermes/profiles`, including a link to it, is a profiles container.

Roles follow the spelling you configured, even after AgentsView resolves links
in it. Two spellings of one directory, such as a link `~/.hermes/sessions` and
an alias to the same transcripts, each keep their own role in either order and
upload as two sources that carry the same transcript files. This includes a
profiles container and a bare `.../sessions` directory that resolve to the same
directory. Start a new run ID if you retarget a configured link or change a
directory between an ordinary home and a profiles container, even if its
resolved path stays the same. A database-only home can omit `sessions/`;
AgentsView captures `state.db` and keeps the sessions path in its watch plan for
transcripts added later. A configured profiles container stays the owner of its
individual profile sources, including profiles created later. Symlinks and files
directly inside the container are not profiles, as in local parsing, so they are
not captured and do not stop the other profiles.

Raw capture follows a linked `sessions/` directory or transcript only when the
link resolves inside the same home, so one profile never captures another's
files. A link to anywhere else, a dangling link and a directory with a
transcript-shaped name are skipped without failing the home, while the rest of
the home still uploads. A `sessions/` directory outside the home, including a
missing outside target, leaves that home incomplete and warns even when the rest
uploads. Add it as its own root, as described above, to upload it.

Hosted Hermes refreshes replace session content but preserve archived sessions
omitted from later snapshots, including removed database rows or transcripts.
Delete or exclude archived sessions explicitly in AgentsView. Identical native
session IDs in different homes stay separate and receive source-scoped public
IDs (`hermes:<id>~source-...`); a bare local `hermes:<id>` resolves against
`--server` only when unique across profiles and sources. Adding or removing a
home's database keeps the same source identity. Offset-free transcript
timestamps use the parser machine's timezone; exact local/hosted timestamp
parity requires the same timezone.

#### Hermes home size limits

Each home or profile is one source with one manifest, so the
[shared limits](#isolation-and-processing-limits) apply to each home separately,
not summed across profiles:

- **4,096 manifest entries.** `state.db` counts as one entry, and so does each
  `.jsonl` and `session_*.json` transcript. A session with both a JSONL and a
  legacy JSON transcript counts twice.
- **1 MiB canonical manifest.** Entry paths count toward it, so a home within
  the entry limit can still exceed the bound when its file names are long. Raw
  capture then skips that home without uploading it, names it in a
  `raw capture rejected` warning on standard error, and reports the pass
  incomplete while other homes continue.
- **1 GiB materialized source.** Custody can still retain a larger capture, but
  the hosted worker fails that generation with a `size_limit` diagnostic.

AgentsView counts a home's entries before backing up `state.db` or hashing any
file. A home with more than 4,096 entries is skipped: discovery records it as
incomplete with the home, the count it reached and the limit, then continues
with sibling profiles and other providers. Watch keeps capturing and uploading
the other homes, and a full audit reports discovery as incomplete. A backfill
captures the other homes but stays incomplete, with `discovery_incomplete` in
its failures, until the home is back within the limit. Sessions already archived
from a skipped or `size_limit` home stay archived; skipping never deletes them.

Watch limits how much discovery it does per audit. If an oversized home comes
first, watch can take several hours to reach a later sibling without filesystem
events. The discovery cursor resumes where it stopped at each audit interval.

Backfill output, including `--format json`, and the checkpoint omit local paths,
so they report only that discovery is incomplete. Each discovery pass of
backfill or watch also writes a warning to standard error that names the skipped
home or root and what to change, for example:

```text
hermes: raw capture skipped /data/hermes: Hermes home has at least 4097 manifest entries; the per-home limit is 4096
hermes: raw capture skipped /data/agents/sessions: it holds its own state.db or sessions directory; configure /data/agents/sessions/state.db to upload it as a Hermes home
```

| Example                                                     | Entries      | Result                                |
| ----------------------------------------------------------- | ------------ | ------------------------------------- |
| `~/.hermes` with a 300 MiB `state.db` and 1,200 transcripts | 1,201        | Supported, about 0.5 GiB materialized |
| Three profiles, each with a database and 4,095 transcripts  | 4,096 each   | Supported; each profile is separate   |
| A home with `state.db` and 4,096 transcripts                | 4,097        | Skipped; discovery incomplete         |
| A 900 MiB `state.db` plus 200 MiB of transcripts            | Within limit | Retained; worker reports `size_limit` |

### Pi-family agents

Pi, Oh My Pi, OMO, StepCode, and Prime Agent support native raw capture and
hosted parsing. Capture uploads each transcript's physical JSONL bytes (even if
malformed) along with valid in-root parent transcripts referenced for fork or
subagent lineage, omitting parents that lack a valid session header, are
unreadable, lie outside the configured root, or collide by path or letter case
across platforms. Hosted parsing derives project and skill metadata lexically
without reading client working directories and reuses existing immutable objects
when transcripts append. Periodic audits refresh parent dependencies.

## Laptop raw watch daemon

You can run hosted raw capture inside the writable `agentsview` daemon so a
laptop needs only one background process and no hand-written launchd or systemd
unit. Add `[raw_sync]` settings to `config.toml` and put the device credential
in an owner-only (`0600`) file:

```toml
[raw_sync]
upload = true
server = "https://agents.example.com"
device_id = "device-id"
credential_file = "~/.agentsview/raw-sync.credential"
```

With `upload = true`, the writable daemon (`agentsview daemon start` or
`agentsview serve`) runs raw capture and upload automatically. Use
`agentsview daemon start` for continuous background capture; an ephemeral daemon
auto-started by a CLI query exits after `daemon_idle_timeout`. Combine
`upload = true` with `hosted = true` to upload raw sources from the daemon while
keeping local derivation off. Set `allow_insecure_http = true` only for a
loopback test server. Restart the daemon after editing `[raw_sync]` settings.

Check uploader health with `agentsview daemon status` (or
`agentsview serve status`) or `GET /api/v1/daemon/raw-sync`. Status shows last
capture time, last accepted upload time, outbox use, pending and rejected
counts, the last error reason (HTTP status or error code, never file paths or
content), and a stall warning when retryable uploads have had no accepted upload
for 6 hours.

For machines with no daemon, `agentsview source raw watch` stays available as
the standalone watcher. It reads `[raw_sync]` settings (`server`, `device_id`,
`credential_file`, and `allow_insecure_http`) by default, and flags or
environment variables override them. The device credential can come from
`credential_file` or `AGENTSVIEW_RAW_SYNC_CREDENTIAL`; it cannot be passed as a
command-line argument or stored inline in `config.toml`:

```bash
export AGENTSVIEW_RAW_SYNC_URL=https://agents.example.com
export AGENTSVIEW_RAW_SYNC_DEVICE_ID=device-id
export AGENTSVIEW_RAW_SYNC_CREDENTIAL=device-credential
agentsview source raw watch
```

Both the daemon and `agentsview source raw watch` perform an initial bounded
audit, watch for changes, repeat the audit every 15 minutes by default, and
retry uploads every minute. Captures and upload state live under `raw-sync/` in
the configured AgentsView data directory. Only one writer can hold the
checkpoint lock at a time: if a manual `source raw backfill` is already running
when the daemon starts, the daemon logs the reason and retries with exponential
backoff until the lock is free; conversely, to run
`agentsview source raw backfill` or standalone `agentsview source raw watch`
while `[raw_sync] upload = true` is active in the daemon, run
`agentsview daemon stop` (or set `upload = false` and restart the daemon) first.
To inspect the local checkpoint, pending work, last accepted upload, retry time,
failures, and coverage as path-free JSON, run `agentsview source raw status`.

Deterministic rejections permanently block the rejected capture so independent
sources can keep uploading. These include `invalid_request` and
`checksum_mismatch` errors, plus HTTP 413 responses decoded as server JSON
errors. Codeless HTTP 400 responses, credential failures, expired upload
sessions, other conflicts, request timeouts, rate limits, server failures,
missing-object responses, and non-JSON proxy replies remain retryable.
Source-head conflicts reconcile with the server's current head, and each signed
retry uses a fresh signature. After you correct a permanent rejection, a later
capture or audit can replace the blocked capture, though that capture itself is
not retried.

When a complete audit finds that a previously captured file is gone, the watcher
uploads a tombstone for it. The server keeps the sessions already derived from
that file. See
[Isolation and processing limits](#isolation-and-processing-limits).

When local archive ingestion is also enabled (`hosted = false, upload = true`),
the daemon runs the raw-capture watcher alongside the local archive watcher
inside the same process. Use `hosted = true` once hosted reads are verified to
keep only the raw-capture watcher running.

### Preflight without uploading

To read hosted status without starting the watcher, run:

```bash
agentsview source raw server-status
```

`server-status` uploads nothing and changes no custody or parse state. When a
run gets a short-lived `status` token, the server updates the device's
`last_seen_at`, so that field can't tell a preflight from a sync. A clean
preflight doesn't mean a particular file uploaded or parsed.

Check custody and parsing separately in the output: `devices`, `source_heads`,
and `uploads` report custody, while `parse_jobs` and each head's
`last_parse_completed_at` report parsing.

`server-status` doesn't check parse health or show its token. To check health,
request your own token with the `status` scope and call the health route, as
[HTTP control plane](#http-control-plane) describes. These commands need `jq`:

```bash
TOKEN=$(curl -fsS -X POST "$AGENTSVIEW_RAW_SYNC_URL/api/v1/raw-sync/tokens" \
  -H "Authorization: Bearer $AGENTSVIEW_RAW_SYNC_CREDENTIAL" \
  -H "X-AgentsView-Device-ID: $AGENTSVIEW_RAW_SYNC_DEVICE_ID" \
  -H "Content-Type: application/json" \
  -d '{"scopes":["status"]}' | jq -r .token)
curl -fsS "$AGENTSVIEW_RAW_SYNC_URL/api/v1/raw-sync/health?max_attempts=3&stale_after_seconds=3600" \
  -H "Authorization: Bearer $TOKEN"
```

Both query values must be positive.

## Upload maintenance

When raw-sync routes are active, `agentsview replica pg serve` cleans upload
sessions and the private `raw-upload-spool` directory at startup and every 15
minutes. It expires due open sessions, removes due terminal sessions, and
reconciles orphaned `.part` files through the existing PostgreSQL upload store.
Each pass uses the existing bound of up to 128 rows per SQL batch and 128 spool
entries per directory scan, and the server keeps its spool cursor between
passes.

To run the same bounded pass on demand, run:

```bash
agentsview source raw clean-uploads
```

This command uses the effective PostgreSQL target and data directory paired with
`replica pg serve`, so you can run it while the server is stopped or when you
want cleanup to happen right away. Because a short-lived command starts a fresh
spool cursor, each invocation inspects at most the first 128 entries returned by
the spool directory, and repeating it can revisit the same preserved entries.
Entries beyond that window require the running server, which keeps its cursor
between passes. The command checks that the target has the provisioned raw-sync
schema and write privileges before creating the upload spool, and it prints
`Raw upload cleanup pass completed.` only after the cleanup store closes
successfully.

## HTTP control plane

In legacy mode, `agentsview replica pg serve` registers raw-sync routes when its
PostgreSQL role has the required custody-table and ingest-job sequence grants. A
read-only role keeps serving the PostgreSQL UI and API without those routes.
Explicit hosted mode uses `raw_tenant` and requires the full hosted preflight,
while `raw_derivation` controls its worker. When legacy route requirements are
missing, startup logs `raw-sync routes disabled; missing requirements:` followed
by the exact missing table privileges, sequence access, or read-only transaction
setting.

Explicit hosted mode also requires `UPDATE` on the `tool_calls` columns
`observed_outcome`, `observed_repeat`, and `sequence_ending`, which hold the
facts behind tool effectiveness rates. The provisioning example above includes
this grant, and a table-wide `UPDATE` grant also satisfies it. Without it, or
before owner provisioning adds the columns, hosted startup fails with
`owner provisioning required`. Apply the grant as the schema owner before you
upgrade:

```sql
GRANT UPDATE (observed_outcome, observed_repeat, sequence_ending)
  ON hosted_sessions.tool_calls TO hosted_runtime;
```

Hosted sessions projected before the upgrade appear as not analyzed in tool rate
coverage. They gain rates when their source changes and the new transcript
replaces the stored one. Uploading an unchanged transcript keeps the stored row
and its older signal version, so its calls stay not analyzed.

This release stores Codex Cloud plan usage in a new `session_plan_usage` table.
Because a `GRANT ... ON ALL TABLES` covers only tables that exist when it runs,
earlier grants do not reach this table. After
`agentsview replica pg hosted-provision provision` or
`agentsview replica pg push` creates the table, run the grants below as the
schema owner. Replace the schema names `hosted_sessions` and `agentsview` and
the role names `hosted_runtime` and `agentsview_reader` with your own.

In explicit hosted mode, the runtime role needs `SELECT` and `INSERT`. Until it
has them, hosted startup fails with
`projection privileges for session_plan_usage are incomplete`:

```sql
GRANT SELECT, INSERT ON hosted_sessions.session_plan_usage TO hosted_runtime;
```

Each read-only role that serves the PostgreSQL UI, such as the reader of a
legacy schema, needs `SELECT`. Until it has that privilege,
`agentsview replica pg serve` with that role fails to start with
`serve role cannot read the schema` and
`permission denied for table session_plan_usage`. Have the schema owner or a
database administrator grant it:

```sql
GRANT SELECT ON agentsview.session_plan_usage TO agentsview_reader;
```

Commit lookups also read the new `retained_commit_links` table. Grant it too:

```sql
GRANT SELECT ON hosted_sessions.retained_commit_links TO hosted_runtime;
GRANT SELECT ON agentsview.retained_commit_links TO agentsview_reader;
```

Upgrading a least-privilege raw-sync role now requires `SELECT` and `UPDATE` on
`raw_ingest_jobs`, in addition to its existing `INSERT` and sequence `USAGE`.
Manifest commits retire the previous source head's pending parse job. As the
schema owner, grant the extra privileges and restart `replica pg serve`:

```sql
GRANT SELECT, UPDATE ON agentsview.raw_ingest_jobs TO raw_sync_runtime;
```

Upgrading also adds the `friction_findings` table, which the runtime role
rewrites when it projects a session, and updates friction digests, patterns,
filing state, and cached insights when sessions are trashed, restored, or
deleted. Grant them as the schema owner before restarting `replica pg serve`:

```sql
GRANT SELECT, INSERT, DELETE ON agentsview.friction_findings,
  agentsview.friction_digest_skipped_sessions TO raw_sync_runtime;
GRANT SELECT, UPDATE ON agentsview.friction_digests TO raw_sync_runtime;
GRANT SELECT, DELETE ON agentsview.friction_digest_sessions,
  agentsview.friction_filing_state,
  agentsview.insights TO raw_sync_runtime;
GRANT SELECT, INSERT, UPDATE, DELETE ON agentsview.friction_patterns
  TO raw_sync_runtime;
```

Then run the rollout in [Reparse and rollback](#reparse-and-rollback) so
sessions projected before the upgrade get findings.

Replace `agentsview` and `raw_sync_runtime` with your schema and runtime role.
When `raw_tenant` is configured on the PostgreSQL target (whether
`raw_derivation` is `true` or `false`), `replica pg serve` fails startup until
you apply these grants. On a standard PostgreSQL mirror target without
`raw_tenant`, raw-sync HTTP routes remain available whenever the role has the
raw-sync custody grants; missing friction or insight cleanup grants disable
Friction Log digest writes and keep read-time filtering active while the normal
session UI keeps working.

The health read uses `SELECT` on the raw-sync metadata tables and needs no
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

An empty PATCH finalizes an upload whose accepted offset equals its object
length, including a zero-byte source file. The server still checks the object's
length and SHA-256 digest, and it rejects an empty PATCH sent before the full
length.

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

Empty `source_heads` and `devices` values return `[]`. A generation-zero head
has a `null` `last_accepted_at` and false parse flags. Status reads use one
read-only PostgreSQL transaction and do not expire uploads, alter leases, or
change any raw-sync state.

The status response also includes `derivation_enabled`, which is `true` or
`false` to match the `raw_derivation` setting and is missing when the server
doesn't report it. It says nothing about worker health or whether a file has
parsed.

`agentsview source raw server-status` adds `pipeline_depth`, which is the sum of
`ready`, `leased`, and `retrying` parse jobs, including jobs from historical
generations that the server has not yet superseded. It also adds
`last_parse_latency_seconds`, the time from manifest acceptance to completion
for the most recently completed current head. That latency includes time spent
waiting to parse and is `null` when no current head has both timestamps. It does
not measure the age of pending work or increase when parsing stalls. A new
generation replaces its head's previous completion, and if the same manifest is
parsed again under a new processing version, the interval still starts at its
original acceptance. `last_parse_completed_at` and `last_parse_latency_seconds`
stay `null` until hosted parsing records completions, while `pipeline_depth`
stays the numeric sum.

`agentsview source raw status` reads the laptop checkpoint. `server-status`
reports HTTP 404 as an error and points you to that local command. Request
failures include their underlying cause, and HTTP errors also include the
server's error code and message when available. On an HTTP 401 with code
`unauthorized`, it tells you to check the device ID, credential, and that the
server receives raw sync. A proxy can copy that format, so it doesn't prove
AgentsView answered. A 401 without that code leaves readiness unverified; a
reverse proxy or an older AgentsView server may have sent it.

With a status-scoped token, you can call the health route with positive
`max_attempts` and `stale_after_seconds` query values. The report covers current
accepted manifests without parse jobs, expired leased parse jobs, failed parse
jobs grouped by their stored error class, and retrying jobs at or above
`greatest(1, max_attempts - 1)`. Because these counts include only current
source heads and selected processing versions, replacing a manifest or parser
version clears obsolete job warnings.

`stale_source_heads` reports parse lag: current manifests accepted at least
`stale_after_seconds` ago with no completed parse job for a selected processing
version. It includes pending tombstones and excludes successfully parsed idle
sessions. Rows expose `accepted_at`, the time used for this threshold, and all
response timestamps use UTC.

Each affected-row list holds at most 50 rows, failure classes hold at most 20
rows, and totals stay exact. The read is tenant-wide, excludes raw error
messages, and leaves custody and worker state unchanged. The local status
command still reads the laptop checkpoint.

PostgreSQL stores device, token, manifest, receipt, source-head, and parse-job
metadata, while the server opens the raw object repository lazily under
`raw-sync/` in the configured AgentsView data directory. Treat these HTTP routes
as an internal protocol for the AgentsView laptop client, not a supported
integration API.

## Raw custody contract

The custody layer accepts a complete logical generation of one provider source.
A canonical manifest represents each generation and contains:

- the provider, configured source-root identity, and logical source key;
- a capture identity and capture time;
- either a snapshot with ordered file-object references or a tombstone; and
- the expected receipt for the preceding accepted generation.

The custody API takes the authenticated tenant and immutable device identity
separately from the manifest. Instead of accepting tenant or device fields in
request bodies, the HTTP handlers derive that identity from device
authentication. Canonicalization binds it into the manifest envelope, and the
canonical JSON digest becomes the manifest ID.

Raw objects are identified by exact SHA-256 and byte length. Custody is
tenant-scoped, checks content before registering it, treats an identical retry
as a no-op, and rejects conflicting content. Providers that AgentsView does not
recognize or excludes from remote sync are rejected before their bytes enter
custody.

A manifest can commit only after every referenced object exists and verifies.
The PostgreSQL acceptance transaction then runs these steps:

1. Check the expected parent receipt against the current source head.
1. Record the manifest, file entries, and ordered object references.
1. Assign a monotonically increasing generation and durable receipt.
1. Create the corresponding parse job.
1. Advance the source head and retire its previous pending parse job.

Repeating the same capture returns its existing receipt. Reusing a capture
identity for different content or committing against a stale parent fails
closed. Accepted manifest metadata is append-only. PostgreSQL holds custody
metadata and processing state, and the object store holds the authoritative raw
bytes and canonical manifests.

## Device authentication contract

Enrollment creates an immutable device ID and a random credential. The clear
credential is returned once, and PostgreSQL keeps only its SHA-256 digest.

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
other sensitive data. Hosted raw sync is not end-to-end encrypted, because the
server must be able to read retained source files to parse them.

The implemented custody and device authentication foundations isolate object and
metadata identities by tenant and do not deduplicate across tenants. A
production deployment must also provide TLS in transit, encryption at rest for
object storage, PostgreSQL, backups, and worker scratch space, plus access
controls around device enrollment and revocation. Explicit hosted provisioning
installs forced PostgreSQL row-level security, tenant constraints, and schema
binding, and runtime validation rejects weakened protections. This is one tenant
per instance, not request-multiplexed tenancy.

Treat the HTTP routes as the protocol between the bundled laptop client and a
hosted AgentsView deployment, not as a general integration API. Enrollment and
lifecycle controls remain operator-managed, and the provisioning and bounded
reparse commands above are the implemented operator entry points.

Explicit parent and tool-subagent links first use their own source's historical
proof, and removed or excluded same-source proof prevents fallback. When no such
proof exists, a link can resolve across files only within the same tenant,
device, provider, and configured root, and only to one eligible content cohort.
Conflicting candidates stay unresolved. Fresh session, timing, and sidebar reads
use this rule. A target-only graph change does not necessarily notify an
unchanged owner's session stream, and graph-only live refresh is not guaranteed.

## Native HTTP request signing

Native HTTP request signing is available in 0.46.0 and later. It adds an
independent HMAC key on top of existing device or reader authentication, while
browsers keep using the normal viewer listener.

Create private key and replay files in an isolated operator-owned directory:

```sh
mkdir -m 700 /srv/agentsview-signing
agentsview signing keygen /srv/agentsview-signing/device-signing.key
agentsview signing init-replay /srv/agentsview-signing/request-replay.db
```

These commands create new files exclusively. They never overwrite a key or
replay database and never print the key. A key contains 64 random bytes encoded
as base64.

Key files, the policy file, and the replay database must be private regular
files:

- Linux and macOS: key and policy files have mode `0600` or `0400`, with no
  group or other access, and no folder on their path may be writable by
  others. The replay database must be your own, with mode `0600`.

- macOS: the files must have no access control list.

- Linux: files with any access control list are refused, as are network and FUSE
  filesystems.

- Windows: the file's permissions must not be inherited from its folder, and may
  grant access only to you, SYSTEM, and Administrators. The two commands above
  do this. For a policy or key file you wrote by hand, run both commands; the
  first removes access granted to other users:

    ```bat
    icacls policy.json /reset
    icacls policy.json /inheritance:r /grant:r "%USERNAME%:F"
    ```

When upgrading an existing deployment, run `chmod go-w` on any folder that holds
a key or policy file, and on any parent of it, that group or others can write
to. Also check:

- Key and policy files must be owned by the service user or root, and the replay
  database by the service user. Folders and symlinks on the way to a key or
  policy file must be owned by one of the two.
- On Linux, remove access control lists from these files with `setfacl -b FILE`.
- On Windows, a key or policy file cannot be a symlink. Run the `icacls`
  commands above on copied key files, `policy.json`, and a copied replay
  database.

Do not pass secret values as command arguments or place them in ordinary
AgentsView configuration.

Supply a private JSON policy file. The neutral example below shows a contributor
grant; use an enrolled immutable device ID. Always use absolute paths, because
relative paths resolve against the server's working directory rather than the
policy file's directory.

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

Set `AGENTSVIEW_MACHINE_SIGNING_POLICY` to this file when you start `serve` or
`replica pg serve`. The optional machine listener defaults to `127.0.0.1:18081`
and rejects non-loopback bindings. It is separate from managed browser proxy
setup and never opens a public route. It serves plain HTTP to a trusted TLS
terminator on the same host and accepts connections only from loopback
addresses. The terminator must remove the exact external prefix and preserve the
remaining path and raw query. Forwarded headers never determine the signature
authority or grant localhost privileges, and only requests that pass signature
verification are written to the request log.

Native clients turn on signing with these environment variables:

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

Clients sign only requests sent to the origin in `AGENTSVIEW_SIGNING_URL`.
Requests to any other host, such as a local daemon or an HTTP remote-sync peer,
keep their existing unsigned transport. On the signing host, plain HTTP and
paths outside the configured prefix fail before credentials are sent. Signed
clients never follow redirects, and signing never falls back after rejection.
Because the machine listener serves no browser UI, MCP results from a signed
server omit browser session links.

| Grant       | Supported operations                                                                                                                                                                                                                                                                                           |
| ----------- | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Contributor | Device token exchange, missing-object negotiation, resumable upload initiation/PATCH/HEAD, manifest commit, raw status and health                                                                                                                                                                              |
| Reader      | Version/ping, session lists and stored session/message/tool/activity/timing/usage reads, usage summaries and pairwise comparisons, recent edits, tool and signal analytics, activity reports, projects/machines/agents/branches, search, recall reads and queries, memory status, session/server event streams |

Reader memory queries always skip usage recording on the server. The machine
version response advertises read-only capabilities and non-recording recall
through `X-Agentsview-Recall-Queries: non-recording`. Reader bearer
authentication is required even if the main listener does not require it.
Contributor grants bind one device, and native tokens still determine the
tenant, expiry, and operation scopes. Valid signing never admits configuration
or credential management, shutdown, sync, publishing, resume or execution,
directory opening, arbitrary filesystem reads, profiling, or other unlisted
operations. Localhost-only search reveal is denied.

### Wire and resource limits

The strict [RFC 9421](https://www.rfc-editor.org/rfc/rfc9421.html) profile uses
`sig1` and `hmac-sha256`. Ordered covered components are `@method`,
`@target-uri`, `content-digest`, `content-type`, `authorization`,
`x-agentsview-device-id`, `upload-offset`, and `x-agentsview-search-intent`.
Optional fields are explicitly present with empty values. The final
signature-base line is `@signature-params`, with no trailing newline. Parameters
are ordered `created`, `expires`, `nonce`, `keyid`, `alg`. Signatures last at
most 30 seconds, allow five seconds of future clock skew, and use a fresh
24-byte random base64url nonce per explicit transport attempt. Expiry is
exclusive and checked when the request headers arrive, so a slow body can finish
after the signature expires. Key IDs use 1 to 128 ASCII letters, digits,
periods, underscores, or hyphens, and the MAC must be exactly 32 bytes.

[RFC 9530](https://www.rfc-editor.org/rfc/rfc9530.html) `Content-Digest` covers
the exact body bytes, including empty bodies. When no content type is set, the
signer supplies `application/octet-stream`. Signed bodies are bounded to 4 MiB
in memory, and existing smaller control-route limits still apply. The listener
serves at most 32 concurrent signed requests, including at most eight event or
session streams, and returns `503` with `request_signing_busy` when either limit
is full. Header verification and body transfers each run at most eight at a
time. Further requests wait for a slot instead of failing, and requests without
a body never wait for uploads. Headers and targets are limited to 16 KiB, header
reads to five seconds, and each body transfer to two minutes, so a 4 MiB upload
chunk needs about 280 kbit/s. The verifier authenticates headers before reading
a body, checks its digest, then rechecks policy and native credentials before
durable replay admission. Admission must finish within 150 seconds after the
signature expires.

Only canonical origin-form paths are supported. Encoded path aliases,
percent-encoded path segments, dot segments, repeated slashes, and backslashes
are rejected. Raw query order and encoding, including a trailing `?`, remain
signed. Duplicate covered fields or signature parameters, alternate signature
syntax, trailers, and content encoding are rejected. Changing the prefix
requires restarting the listener and updating clients. Opaque retries inside
Go's HTTP transport can replay a signature and be rejected, whereas explicit
token-refresh, upload recovery, and stream reconnect attempts receive fresh
signatures.

### Rotation, recovery and deployment prerequisites

The server rereads the policy and key files for each request, and again after
the body arrives and before nonce admission. To rotate a key, add a new key ID,
provision its private file to the native client, switch the client, and then
remove the old policy entry. Removal or an unreadable or invalid policy fails
closed, though already admitted requests can finish. Listener URL, prefix,
state, or binding changes require a restart. Revoking a device remains the
independent way to revoke native upload credentials and tokens.

The dedicated SQLite replay database is separate from the session archive.
[EXTRA durability](https://www.sqlite.org/pragma.html#pragma_synchronous)
flushes database and journal writes before dispatch. Unix-like systems also sync
the containing directory after initial creation and journal deletion, while
SQLite's Windows VFS does not sync directories. Transactions admit hashed
nonces, retain each nonce until 150 seconds after its signature expires, bound
live state to 100,000 entries, and retain a wall-clock watermark. Concurrent
processes accepting the same keys must share this database on a supported local
filesystem. Separate hosts require disjoint keys, and copying independent replay
files is unsafe. Clock rollback, exhausted state, lock timeout, missing or
corrupt state, or failed persistence denies requests. Never delete or restore
older replay state to clear an error. If state is lost, revoke and rotate every
accepted key before you explicitly initialize a new file. Replay recovery never
changes the session archive. A handler failure still consumes its nonce. Retry
with a fresh signature and the existing idempotent upload and receipt protocol.

If `signing init-replay` fails after creating its file, it retains that file and
does not overwrite it on retry. To recover from a failed initialization, or from
missing or corrupt state:

1. Stop the machine listener and keep the failed file.
1. Revoke and rotate every accepted signing key.
1. Initialize a different private path with
   `agentsview signing init-replay ./request-replay-new.db`.
1. Update `replay_db` in the policy and restart the listener.

Keeping the failed file avoids deleting state another process might have opened
during initialization.

Raw capture still needs local provider discovery, consistent source snapshots,
bounded spool space, and durable upload checkpoints. Signing does not create a
second ingestion pipeline or add missing quota, retention, or backfill features.
Direct `replica pg push` and PostgreSQL reads use database protocols. HTTP
signing does not protect them. HTTP reader, search, memory, and MCP behavior is
limited by the hosted server's independently available projection and indexes.
Storage objects continue through the native upload route, with no presigned
object-storage URL transport or forwarding of API credentials to storage
origins.

Before exposing any route, verify the supporting release, enroll least-privilege
credentials, choose an external prefix, verify TLS certificates and trusted
rewriting, and probe allowed, denied, unsigned, tampered, and replayed requests
from outside the network. To plan a rollback, remove the machine route and stop
its listener while keeping replay state, and revoke signing keys and native
device credentials separately. This feature performs no public routing or
deployment.

## Stop local derivation

Use a build that supports this setting. After confirming that raw uploads and
hosted server reads work, set:

```toml
[raw_sync]
hosted = true
```

`AGENTSVIEW_RAW_SYNC_HOSTED=true` overrides the config file. AgentsView rejects
unknown keys under `[raw_sync]` (including inline `credential`), so a typo such
as `hostd` cannot leave local derivation running unnoticed. A non-boolean value
in `AGENTSVIEW_RAW_SYNC_HOSTED` is also rejected, and `source raw backfill`
names the variable so you can fix it. Stop or restart any existing local daemon
or other local process you intend to keep so it picks up the setting.

`source raw watch` and `source raw backfill` continue capturing and uploading
sources. The local archive opens read-only, and missing local archives serve as
an empty read-only catalog without creating files on disk. Local semantic search
is unavailable because query encoding stops. `report usage statusline` and
`token-use` read the local archive, which can be out of date. Before enabling
hosted mode, move per-session lookups from `token-use` to
`agentsview session usage ID --server URL --json`, including any hooks that run
it, and read current aggregate totals from the server's usage report. Hosted
local reads skip pricing refresh and use stored, custom, or bundled fallback
pricing as applicable.

A build without this setting ignores `[raw_sync]` and
`AGENTSVIEW_RAW_SYNC_HOSTED` like any other unknown setting and continues local
derivation, so the setting does not stop a daemon or command from an older build
that shares the same data directory.

Raw capture does not cover every provider or S3 root.
`agentsview source raw status` lists enabled providers with coverage gaps in the
JSON key `unsupported_enabled_providers`. The key holds provider names only, not
roots, and is absent when no enabled provider has a gap. Those inputs,
configured archive attachments, and remote host sync stop deriving locally and
need separate collection. Supported filesystem roots continue to be captured
even when another root uses S3. Opt-in Codex Cloud fetch and live mirror
acquisition continue unless `--no-sync` or archive-only mode disables them.

Local parsing, classification, embedding, extraction, review work, replica
pushes, and archive writes are blocked. This includes sync, artifact exchange,
imports, pruning, database maintenance, and usage cursor writes. One-shot
`capture run` and unfinished `capture report` recovery also stop; sealed and
terminal capture reports remain readable. A pending archive compaction or an
older archive schema blocks hosted archive reads until you disable hosted mode
and `AGENTSVIEW_RAW_SYNC_HOSTED`, restart local ingestion to complete recovery
or upgrade, verify uploads and hosted reads, and enable hosted mode again.
`--local` does not re-enable local derivation.

## Antigravity CLI and T3 Code instances

Raw backfill and watch support standalone Antigravity CLI roots, configured
`antigravity_cli_dirs`, and T3 Code provider containers. Each
`conversations/*.db`, `conversations/*.pb`, or `implicit/*.pb` conversation is a
separate source, and capture needs no decryption key. When a conversation has
both `conversations/*.db` and `conversations/*.pb`, only the database uploads.

Each conversation uploads with whole copies of the shared `history.jsonl`,
`cache/last_conversations.json`, `conversation_summaries.db`, and
`conversation_summaries.db-wal` files that exist, including rows about other
conversations. Changes to these files reach a conversation on its next write or
when an audit pass reaches it. Large roots take several audit passes. One change
to a shared file therefore makes the audit submit every conversation in that
root again, and the server parses each one again. File contents the server
already has are not sent again. A damaged `conversation_summaries.db` does not
block the upload.

A conversation database is not uploaded when it is damaged, including when only
its conversation steps are corrupt. The laptop names it in a
`raw capture rejected damaged SQLite source` warning, reports the backfill or
watch pass incomplete, continues with other conversations, and keeps the
generations already uploaded for it.

The hosted parser never receives `ANTIGRAVITY_KEY`, even when it is set on the
server. An older `.pb` conversation that shows a decrypted preview locally
appears on the server without that preview, using its prompt history and
`brain/` summaries. An `implicit/*.pb` conversation with neither does not appear
there. Conversations with a trajectory sidecar or brain transcript do not need
the key.

Upgrade the hosted worker before uploading these archives.
