package db

import (
	"context"
	"crypto/rand"
	"database/sql"
	"database/sql/driver"
	_ "embed"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cenkalti/backoff/v7"
	"github.com/mattn/go-sqlite3"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/kept"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/worktree"
)

const projectIdentityRemoteScrubCompletedKey = "project_identity_remote_scrub_v1"

// provider_freshnessDDL is the per-component stat-hash side-table for
// providers with multi-file on-disk layouts (currently Codebuff and
// Freebuff). The engine uses it to short-circuit warm sync over an
// unchanged archive without invoking provider.Fingerprint on the hot
// path. CREATE TABLE IF NOT EXISTS is idempotent, so legacy DBs created
// before this table existed gain it on the next Open without a version
// bump.
const provider_freshnessDDL = `
CREATE TABLE IF NOT EXISTS provider_freshness (
    agent         TEXT NOT NULL,
    file_path     TEXT NOT NULL,
    stat_hash     INTEGER NOT NULL,
    updated_at    TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
    PRIMARY KEY (agent, file_path)
);
CREATE INDEX IF NOT EXISTS idx_provider_freshness_updated_at
    ON provider_freshness(updated_at);
`

// Increment dataVersion for parser changes; declare safe scopes in data_version_scope.go.
//
// Bumped to 63: the Codex parser now persists current subagent lineage,
// links spawn events, restores plaintext agent messages, suppresses opaque
// encrypted payloads, and derives titles for encrypted child sessions.
// Existing Codex rows need re-parsing to backfill the corrected sessions.
//
// Bumped to 61: the ZCode parser now persists transcript messages,
// tool calls, and tool results from the message/part tables.
// Existing ZCode rows need re-parsing so stored sessions backfill
// message counts and transcript content.
//
// Bumped to 60: the Codex parser removes the recommended-plugins
// discovery envelope injected ahead of the first genuine user turn.
// Existing Codex rows need re-parsing so the synthetic plugin list is
// removed from stored messages, previews, and user-message counts.
//
// Bumped to 50: parser-derived text is sanitized for PostgreSQL
// parity and fingerprints. Existing rows need re-parsing so stored
// message/session shape, timestamps, roles, token counts, and content
// fingerprints are based on the sanitized parse output.
//
// Bumped to 49: incremental JSONL resume now persists next_ordinal
// and last_entry_uuid, and Claude incremental parsing restores
// subagent linkage plus boundary fallback behavior from stored state.
// Existing rows need re-parsing so incremental appends resume from
// the raw parser tip instead of the filtered stored tail.
//
// Bumped to 48: the Codex and OpenCode parsers now persist cwd.
// Existing Codex and OpenCode rows need re-parsing so worktree
// project mappings can be applied to those sessions.
//
// Bumped to 47: the Visual Studio Copilot trace parser now
// persists per-chat model and token usage from gen_ai.usage
// attributes. Existing Visual Studio Copilot rows need re-parsing
// so Usage reports include those sessions.
//
// Bumped to 45: the Codex parser now imports renamed session
// titles from session_index.jsonl. Existing Codex rows need
// re-parsing so their titles reflect later renames.
//
// Bumped to 52: the Pi parser now persists per-message
// source_uuid and source_parent_uuid lineage. Existing Pi rows need
// re-parsing so stored message trees gain the new lineage anchors.
//
// Bumped to 44: the VSCode Copilot parser now extracts per-turn
// token usage (promptTokens/outputTokens) and the resolved model from
// result.metadata into usage events, session output totals, and peak
// context, so existing VSCode Copilot rows need re-parsing to gain
// usage and cost.
//
// Bumped to 43: the Pi parser now persists cwd from the
// session header. Existing Pi rows need re-parsing so their cwd column
// is populated.
//
// Bumped to 42: the Claude parser now infers subagent parent
// relationships from Claude Code companion directories
// (<session>/subagents/agent-*.jsonl) and resolves externalized
// tool-results content from <session>/tool-results. Existing Claude
// rows need re-parsing so companion subagents are linked and
// persisted tool outputs replace preview placeholders.
//
// Bumped to 41: the Cursor parser now stores structured tool-call
// input JSON for text transcripts and normalizes ApplyPatch calls as
// edits. Existing Cursor rows need re-parsing so archived ApplyPatch
// calls render with the new patch-aware UI.
//
// (40: the Codex parser now suppresses the parent history
// that `codex fork` replays at the top of a forked rollout, which was
// double counted as the fork's own messages and token usage, and kept
// the fork's own session id instead of letting the replayed parent
// session_meta overwrite it. Existing forked rows persist the
// double-counted totals under the parent's identity, so they need
// re-parsing to be rewritten with post-fork activity only. Resync's
// orphan copy also skips stale Codex rows whose file_path was
// reparsed under a different session id, so the old parent-ID row
// does not survive the rebuild when the parent's own file is gone
// (see CopyOrphanedDataFromExcluding.)
//
// (39: the Antigravity wire-walk hardened its output
// invariants (issue #648): model-name candidates must be printable,
// collected strings replace NUL bytes with U+FFFD, nanos values
// outside the protobuf Timestamp range no longer match
// timestamp-shaped fields, token blocks whose output+reasoning sum
// breaches the plausibility cap are rejected, and parses truncate
// at a total-fields allocation budget. Existing Antigravity rows
// may hold content/model/usage values the parser no longer
// produces and need re-parsing.)
//
// (38: two Antigravity parsing changes. (a) The Antigravity
// CLI parser extracts generatorMetadata token usage from agy-reader
// trajectory sidecars: usage events for legacy .pb sessions (and .db
// sessions without gen_metadata) and per-message model/token
// attribution on sidecar transcripts, so existing Antigravity CLI rows
// need re-parsing to gain usage data. (b) The gen_metadata model-name
// heuristic now rejects non-printable candidates: field 21/19
// sometimes carries a nested protobuf message whose low bytes are
// valid UTF-8, and the raw fragment (including NUL bytes) was
// persisted as messages.model, so existing Antigravity rows need
// re-parsing to clear the corrupt model values.)
//
// (37: Antigravity and Antigravity CLI parsers now extract
// per-generation model names and token usage (input, output,
// reasoning) from the gen_metadata table into per-message token
// fields, session totals, and usage events. Existing Antigravity
// rows need re-parsing so usage and cost reports include older
// sessions.)
//
// (36: the Antigravity CLI .pb branch dropped its sidecar
// mtime gate: a trajectory.json older than the .pb was rejected in
// favor of low-fidelity history fallbacks, but the encrypted .pb has no
// richer decode, .pb files are no longer produced, and their sidecars
// are final. Existing .pb rows whose sidecar was previously rejected
// need re-parsing to pick up the full-fidelity transcript.)
//
// (35: Antigravity CLI parser changed persisted data in two
// ways: (a) project inference (GitHub #579) now resolves a workspace
// for sessions whose history.jsonl rows lack a conversationId, changing
// stored session.Project, and (b) .db sessions now prefer the
// agy-reader trajectory.json sidecar (structured tool calls/results and
// thinking) over the heuristic SQLite decode. Existing Antigravity CLI
// rows would otherwise be skipped while file size/mtime and
// data_version look current, so they need a non-destructive resync to
// pick up inferred projects and sidecar-fidelity transcripts.)
//
// (34: added session_name column to sessions; existing rows
// need re-parsing so the parser can populate agent-provided session
// names (Claude /rename and native titles from other agents) into the
// new session_name field.)
//
// (33: Claude parser now skips content-free /usage probe
// sessions (the only user turn is the /usage command), and the Codex
// parser drops the initial user prompt when Codex re-emits it verbatim
// while continuing a task across turns. Existing rows need re-parsing
// so /usage probe sessions are dropped from the archive and Codex
// code-review sessions are recounted to a single user turn and
// re-flagged as automated.)
//
// (32: Antigravity DB parsers now filter internal protocol strings
// from visible message content, remove raw step headers, prefer
// prompt-like user text, and merge matching Antigravity CLI history
// prompts when DB decoding drops short user turns. Existing Antigravity
// DB rows need re-parsing so previously indexed noisy or assistant-only
// transcripts are rewritten.)
//
// (31: Copilot shutdown usage events use positional DedupKey to
// handle multi-segment sessions correctly.)
//
// (30: Hermes parser no longer treats cost_status
// "included" as a confident $0 when cost_source is "none"/empty (its
// default for models it does not price, e.g. gpt-5.5). Such rows now
// leave cost_microdollars nil so they are catalog-priced. Existing Hermes rows
// need re-parsing so their usage cost reflects the catalog instead of a
// baked-in $0.)
//
// (29: secret findings now record tool_result_event
// coordinates by the persisted slice position (matching
// tool_result_events.event_index) instead of the parser's raw event
// index. Existing rows need re-scanning so stored findings normalize
// and `secrets list --reveal` can re-read the source.)
//
// (28: Gemini parser now persists normalized
// (Anthropic-style) per-message token_usage JSON instead of the raw
// tokens object, and rolls thoughts tokens into OutputTokens so
// per-message and session output totals match the cost JSON.
// Existing Gemini rows need re-parsing so usage and cost reports
// reflect the new shape and include thoughts tokens.)
//
// (27: Piebald parser now persists normalized per-message
// token_usage JSON. Existing Piebald rows need re-parsing so Usage
// reports can include older Piebald sessions.)
//
// (26: Claude parser now (a) links Task / Agent tool
// calls to child subagent sessions via toolUseResult.agentId
// when queue/progress mappings are absent, populating
// tool_calls.subagent_session_id, and (b) merges additive
// same-message.id assistant chunks instead of keeping only the
// last entry, preserving sibling tool_use blocks and
// progressively-built text. Existing rows need re-parsing so
// these linkages and merged content show up.)
//
// (25: Codex parser now also links codex_app subagents
// via collab_agent_spawn_end event_msgs, wait_agent function
// calls, and agent_path subagent notifications. Existing rows
// need re-parsing so codex_app subagent linkage works.)
//
// (24: Codex parser now annotates spawn_agent tool calls
// with subagent_session_id once the spawned agent id is known.
// Existing rows need re-parsing so inline subagent expansion can
// resolve child sessions from persisted tool call metadata.)
//
// (23: split termination_status into awaiting_user vs
// clean (Claude end_turn / Codex task_complete vs other clean
// stops); Codex parser now classifies based on task lifecycle
// events. Existing rows need re-parsing so the new awaiting_user
// value populates correctly.)
//
// (22: added termination_status column to sessions; existing
// rows need re-parsing so the Claude classifier can populate
// the new column.)
//
// (21: Copilot parser now reads workspace.yaml to use the
// LLM-generated session name as first_message. Existing
// directory-format sessions where workspace.yaml.mtime <=
// events.jsonl.mtime would be permanently skipped without this
// bump, leaving first_message as the raw first user message.)
//
// (20: Claude parser now surfaces queued_command attachment
// entries (user messages typed mid-tool-call) as real user
// messages with source_subtype="queued_command".)
//
// (19: Copilot parser now filters synthetic skill context
// user messages.)
//
// (18: Claude parser now skips /clear and /effort
// command envelopes when computing first_message, so sessions
// that opened with one of those commands show the next real
// user message in the sidebar instead of the command text.
// Re-parsing rewrites first_message with the new logic.)
//
// (46: Cursor and Codex parsers now infer skill_name from
// read-like SKILL.md tool calls. Covers Read/ReadFile tool
// calls and Codex/Cursor shell reads across the Cursor JSONL
// and plain-text transcript paths, with ~ expansion, relative
// paths resolved against the tool-call workdir or session cwd,
// glob/space handling, and grep/rg pattern-vs-file
// classification, so historical skill usage is backfilled on
// re-parse.)
//
// (59: Ingest sanitization now covers tool_calls.input_json, which v58
// left raw. Existing live rows need re-parsing so NUL/control bytes in
// stored inputs are stripped before they can poison replica
// pushes; orphaned/trashed rows are cleaned by the copy-time input pass
// during the same resync.)
//
// (58: Persisted message/result content sanitization now covers
// tool_calls.result_content and tool_result_events.content. Existing rows
// need re-parsing so NUL/control bytes accepted by SQLite are stripped before
// they can poison replicas.)
//
// (57: Antigravity-CLI transcript fidelity classification. Re-parsing
// populates transcript_fidelity ("full"/"summary") on existing
// Antigravity CLI rows so sessions built from summary transcripts are
// distinguishable from full-fidelity captures.)
// (55: Kimi session-level usage events and native step.end model
// backfill. Re-parsing persists estimated usage events for existing
// aggregate-only Kimi sessions and preserves explicit native event
// model names instead of the proxy fallback.)
// (56: Codex goal-continuation context wrappers are filtered from
// persisted messages and user_message_count. Existing Codex rows need
// re-parsing so synthetic /goal continuation records are removed.)
// (54: Antigravity .db sessions record a schema-fingerprint
// source_version. Re-parsing populates source_version on existing
// Antigravity IDE and CLI rows so "which agy release produced this
// session" is queryable instead of blank.)
// (53: Recent Edits tool-call file_path extraction. Re-parsing
// populates tool_calls.file_path for edit/write calls -- including
// Kiro raw-diff inputs the JSON-only SQL backfill cannot recover --
// and the resync's fresh created_at re-pushes affected sessions to
// replicas.)
// (52: Pi source lineage reparse.)
// (51: Gemini cumulative-to-delta token reparse.)
// (17: Codex <skill> template filtering.)
// (16: <turn_aborted> system messages.)
// (60: Codex recommended-plugins prefix filtering.)
// (62: Local session machine identity now uses the operating-system hostname
// instead of the ambiguous literal "local". Re-parsing updates existing
// source-backed rows while the resync archive copy preserves orphaned history.)
// (65: Claude leading system-reminder blocks are stripped from mixed
// user prompts before persistence, while reminder-only content still
// promotes to system_reminder. Existing rows need re-parsing so reminder
// metadata stops hiding real prompts and inflating reminder-only storage.)
// (66: Claude session identity metadata. Re-parsing populates the new
// agent_label and entrypoint session columns from top-level agentSetting
// and entrypoint fields on existing Claude rows.)
// (67: Antigravity CLI reader metadata. Re-parsing populates parent_session_id
// and relationship_type from agyReader.parentCascadeId in trajectory sidecars.)
// (68: Hermes skill_view metadata. Re-parsing populates tool_calls.skill_name
// for existing Hermes sessions so historical skill usage appears in analytics.)
// (69: Copilot shutdown events persist the authoritative AI-credit total as
// reported cost. Re-parsing populates cost_microdollars and cost_source on
// existing Copilot rows from session.shutdown totalNanoAiu values.)
// (70: Grok per-turn usage reparse. turn_completed usage payloads are
// per-turn measurements, not cumulative snapshots — one event per turn
// and model replaces the single last-payload event per session, with
// occurred_at from each turn's timestamp. Existing Grok rows undercount
// multi-turn sessions and need re-parsing.)
// (71: OpenCode SQLite cwd/project derivation now prefers a concrete
// session.directory over the synthetic global project worktree "/". Existing
// OpenCode rows need re-parsing so unchanged sessions refresh cwd and project.)
// (72: OpenCode invalid tool calls emit an errored result event. OpenCode
// records unknown-tool calls as a synthetic "invalid" tool that completes
// successfully, so existing rows carry no failure signal. Re-parsing attaches
// the errored event so tool-health failure counts cover historical sessions.)
// (73: OpenCode bash tool calls emit an errored result event when the tool
// state records a non-zero metadata.exit. Windows shells produce no "exit
// status N" output text, so existing rows carry no failure signal. Re-parsing
// attaches the errored event so tool-health failure counts cover historical
// OpenCode sessions on every platform.)
// (74: Claude Code IDE context reparse. Standalone ide_opened_file and
// ide_selection wrappers are promoted to system metadata so existing
// VS Code sessions no longer use them as titles or user turns.)
// (75: Git worktree project attribution reparse. Hosting-oriented worktree
// paths retain the owning repository after checkout removal, live linked
// worktrees backed by bare common repositories resolve to the repository
// instead of the generated checkout leaf, and generic hosting fragments defer
// to an enclosing live repository. Existing rows need re-parsing so activity
// is neither fragmented by worktree names nor claimed by nested fixture paths.)
// (76: Copilot CLI tool execution boundaries. Re-parsing persists
// tool.execution_start and tool.execution_complete timestamps as result events
// so Session Analysis excludes resumed-session idle time from completed calls.)
// (77: Vibe usage reparse. The Vibe parser now reads
// stats.session_cached_tokens, splitting the provider cache-hit count out of
// input tokens into the usage event's cache-read field. Existing rows need
// re-parsing so the cached prefix is priced at the discounted cache-read rate
// instead of the full input rate. The same reparse replaces parser-source
// project identity snapshots that older mapping behavior could persist with
// the mapped target label before incremental ingestion is allowed to reuse
// them.)
//
// (78: Devin timestamp reparse. The Devin parser read sessions.created_at,
// sessions.last_activity_at, and message_nodes.created_at as epoch
// milliseconds when Devin writes epoch seconds, so every existing Devin row
// carries 1970-era started_at/ended_at and message timestamps that were
// discarded as invalid. Existing rows need re-parsing to backfill real
// timestamps. A fingerprint change alone cannot cover this: for a message-node
// fallback session whose sessions row has no usable created_at or
// last_activity_at, the Devin fingerprint hashes only raw epoch integers and
// zero-time metadata, so it is byte-identical before and after the fix and
// incremental sync would skip the correction.)
// (79: Claude launch/prompt provenance. Re-parsing populates the new
// sessions.session_kind and messages.prompt_source columns from top-level
// sessionKind and promptSource fields on existing Claude rows.)
// (80: Kimi Code tool-step usage reparse. Protocol-1.4 transcripts can persist
// tool.result before step.end, so existing Kimi and Kimi Work rows may omit
// per-message usage for tool-calling steps. Re-parsing attaches the trailing
// step usage to the assistant tool-call message.)
// (81: Pi-family flat cache-write usage reparse. Existing Pi and OMP rows can
// persist cache creation under cacheWrite, which older parses ignored.
// Re-parsing restores those tokens to per-message usage and computed cost.)
// (82: Claude web search accounting. The parser now records how many billed
// server-side web searches an assistant message performed in its stored
// token_usage blob, taking the count from the linked WebSearch tool result
// when the message's own server_tool_use counter is zero. Existing Claude
// rows need re-parsing so historical web searches are charged the
// per-request fee.)
// (83: Claude background-fork lineage. The parser now trims the replayed
// prefix a background handoff copies into its new transcript and links the
// fork to its original session as a continuation. Existing Claude rows need
// re-parsing so already-ingested fork sessions drop their duplicated
// messages and usage and stop appearing as unrelated top-level sessions.)
// (84: Amp usage accounting. Exported Amp threads carry a per-inference
// usage object with model and token counts that the parser previously
// ignored. Existing Amp rows need re-parsing so their model, token
// usage, and computed cost appear in usage reports.)
// (85: Codex subagent replay accounting. Codex can copy a parent's complete
// rollout prefix into a newly spawned subagent file, re-stamping messages and
// token_count events at child creation. Existing Codex-format rows need
// re-parsing so derived sessions retain only child-owned messages and usage.)
// (86: VS Code Copilot response item parsing. VS Code 1.132 persists status,
// inline reference, and terminal command fields in shapes the parser previously
// skipped. Existing VS Code Copilot and Positron rows need re-parsing so their
// structured tool calls and visible file references are restored.)
// (87: Codex fork replay boundary correction. Turn identifiers are opaque;
// existing Codex-format rows need re-parsing so copied parent turns with any
// identifier shape remain excluded until the first child-owned turn.)
// (88: Claude Code IDE context wrappers prepended onto a real prompt in
// the same entry are now split into a hidden system-metadata message plus
// the real prompt, instead of leaving the raw wrapper in first_message and
// the visible transcript. Existing rows need re-parsing so first_message
// and message content drop the leading markup.)
// (89: OpenCode project metadata recovery. Existing file-backed sessions need
// re-parsing so missing or unusable working directories can be recovered from
// their project metadata.)
// (90: Grok message timestamp backfill. Grok chat-history rows do not carry
// timestamps; re-parsing enriches them from the authoritative timestamped
// updates stream so existing sessions participate in activity aggregation.)
// (91: Posit Assistant inferred cache-write normalization. Existing
// non-Anthropic auto-cached model rows need re-parsing so their persisted
// uncached prompt remainder is priced as input rather than cache creation.)
// (92: Antigravity CLI workspace project normalization. Existing rows store
// the raw workspace path from history.jsonl as the project; re-parsing routes
// it through the shared cwd normalizer so sessions from different git
// worktrees of the same repo group under one project.)
// (93: Posit Assistant usage-events sidecar ingestion. Existing sessions
// need re-parsing so keepalive and classifier spend recorded in
// usage-events.jsonl reaches the usage_events table.)
// (94: Devin message_nodes token usage. The Devin parser now reads the
// per-assistant-message metrics recorded at chat_message ->
// metadata.metrics in message_nodes, summed along the session main chain,
// so token usage and cost surface for the ~80% of sessions that have no
// exported transcript. Existing message-node-fallback rows carried no token
// usage and need re-parsing; a fingerprint change alone cannot cover this,
// because those sessions hash only raw epoch integers and content that are
// byte-identical before and after the fix, so incremental sync would skip
// the correction.)
// (95: Posit Assistant provider identity. Existing messages and usage events
// need re-parsing so managed Posit AI and BYO provider rows price separately.)
// (96: Antigravity CLI sessions recover CWD from history and the exact
// cache/last_conversations.json workspace mapping. Existing rows need
// re-parsing to receive the exact approved workspace and prefer linked Git
// identity when normalizing worktree project labels.)
// (97: Tool-result summaries a single result event already stores are no
// longer written to tool_calls.result_content; result_content_length still
// records the summary size and readers re-derive the text from the event.
// Existing rows need re-parsing to drop the duplicate copy, which was about
// 40% of a large archive.)
// (98: The Pi parser now attributes skill loads (SKILL.md
// reads and skill:// URIs) so Pi tool calls count toward Top Skills.
// Existing Pi rows need re-parsing to backfill the skill attribution.)
// (99: the Antigravity CLI parser normalizes observed experimental serving
// variant suffixes (-exp-b) against the matching effort-qualified executor
// model. Existing Antigravity rows need re-parsing so stored messages and
// usage events reflect the intended effort-qualified model.)
// (100: Codex subagent lineage now uses the structural source marker. Existing
// guardian rows need re-parsing because a fingerprint change cannot repair
// byte-identical files.)
// (101: Cursor user turn timestamps are parsed from recognized metadata.
// Existing Cursor rows need re-parsing so stored message and session times
// reflect the transcript timestamps.)
// (102: Cursor legacy text transcripts now preserve nonempty tool-result
// bodies as result events. Existing Cursor rows need re-parsing to recover
// output from unchanged source files.)
// (103: Copilot assistant output is reported without a shutdown summary.)
// (104: OpenCode v2 projections, mixed CLI/API history, attachments, and
// compaction boundaries. Re-parse existing sessions and reconsider skipped
// sources even when the producer database has not changed.)
// (105: OpenCode messages record their storage message ID as source_uuid so
// archive guards match stored rows by identity instead of ordinal, and
// RooCode, Kilo Legacy, gptme, OpenHands, and Aider rows that carry tool
// output as message text, along with Cortex tool-result-only rows, are
// marked with the tool_result source subtype so storage policies can drop it.
// Existing rows need re-parsing to receive both.)
// (106: Claude and Codex assistant messages now persist reasoning effort.
// Existing rows need re-parsing so the field is populated.)
// (107: Cursor CLI Subagent tool category. Re-parsing maps existing Cursor
// Subagent tool calls from Other to Task so delegation renders as a task call
// and leaves the Other analytics bucket; subagent transcripts themselves are
// new sources and need no re-parse.)
// (108: OpenCode v2 tool results retain embedded file payloads. Existing
// sessions need re-parsing to recover files omitted from stored results.)
// (109: Claude repository-local worktrees. Re-parse existing sessions from
// REPO/.claude/worktrees/<generated-name> so they use the owning repository
// rather than the generated worktree name, including unchanged sources
// already parsed at version 108 by v0.43.0.)
// (110: Native Pi parentSession paths now resolve to the parent's persisted
// header ID, and native Pi sessions with a resolved parent are classified as
// forks. Re-parse stored native Pi sessions to repair lineage edges and fork
// classification.)
// (111: Devin message source identities are now session-scoped. Existing
// Devin rows carry bare node_id/step_id SourceUUIDs that collide across
// sessions in usage deduplication; a fingerprint change cannot cover this
// because the source bytes are unchanged, so existing sessions need
// re-parsing.)
// (112: Codex `originator=codex_exec` is persisted as session_kind
// non-interactive so write-time normalization can identify delegated workers.
// `thread_source=roborev` is persisted as session_kind roborev so roborev
// reviews stay identifiable as code review. Existing Codex-format rows
// need re-parsing.)
// (113: Codex injected context is removed per text block before storing
// messages and classifying user prompts. Re-parse unchanged sources to
// remove retained context, restore omitted prompts, and correct first-message
// previews and user-message counts.)
// (114: Codex `apply_patch` calls record the files named in the patch body,
// one tool call per file, so file-keyed views such as Recent Edits include
// them. Re-parse unchanged Codex sources to backfill file_path.)
// (115: Cursor IDE sessions start at their earliest timestamped bubble;
// composerData.createdAt is only a fallback for composers without bubble
// timestamps. Re-parse unchanged state.vscdb containers to correct started_at.)
// (116: Claude and Amp tool results retain explicit failure/completion status,
// and Cline results retain image markers. Re-parse unchanged sources to restore
// outcome evidence lost from summaries.)
// (117: an Antigravity conversation whose own stream is encrypted is stored
// from the plaintext transcript its agent brain wrote, and .gemini/antigravity-ide
// is a default Antigravity root. Re-parse unchanged Antigravity sources so those
// conversations reach the archive.)
// (118: Claude custom-title, Qwen custom_title, Copilot user_named, and OpenClaw
// session labels now become session names, and a Copilot name the user chose no
// longer replaces the first message. Re-parse unchanged sources so sessions
// renamed before the upgrade show those names.)
// (119: Codebuff and Freebuff sessions gain git_branch, termination status,
// per-prompt cost rows, attachment and ask-user content, and linked subagent
// sessions. Re-parse unchanged Codebuff/Freebuff sources to backfill them.)
// (120: each agent's own session title becomes the session name, preferring a
// name the user chose: generated Qwen and OpenClaw titles, every Copilot
// workspace name, OpenCode/Kilo/MiMo Code and Amp titles, VS Code customTitle,
// Kimi state titles, Gemini summaries, and legacy Kiro titles. Titles no longer
// replace the first message. Re-parse unchanged sources so existing sessions
// pick up their titles.)
// (121: Cursor IDE stored hashes carry a composer-document digest ahead of the
// full content digest, which the watcher compares to skip unchanged
// composers. The bump reparses the whole archive once, which rewrites every
// live Cursor IDE row to the new hash; until then the watcher parses the
// whole container. Trashed rows keep their old hash and are vouched as
// suppressed.)
// (122: a Claude sub-agent that ran again under a second parent session has
// that second transcript's entries appended to the same sub-agent session.
// Re-parse unchanged Claude sources so a sub-agent session reaches its later
// run's last entry.)
// (123: Codex cache-write input tokens are split out of uncached input into
// cache_creation_input_tokens so GPT-5.6 and later writes price at the
// cache-write rate. Re-parse unchanged Codex-format sources because the
// stored token_usage changes while source bytes do not.)
// (124: OpenCode dispatch timestamps are retained as tool-execution events so
// unchanged sessions gain dispatch-to-completion timing.)
// (125: Gemini and Cursor files that share a session ID remain separate
// conversations. Re-parse unchanged sources, including cached remote mirrors,
// to recover conversations previously collapsed into one archived session.)
// (126: Claude messages from another Claude Code session, persisted as
// queued_command prompts wrapped in <cross-session-message>, are now system
// rows with source_subtype peer_message instead of user prompts. Re-parse
// unchanged Claude sources so user-message counts and first messages drop
// them.)
// (127: reparse readable sources to classify headless workers as subagents.)
// (128: reparse all sources to recover TraeX mutation rollouts and per-response usage.)
// (129: recover collapsed S3 Cursor conversations, including cached sources.)
// (130: Record stable Hermes cron groups under one project. Re-parse
// unchanged Hermes sources to recover job IDs and recorded names.)
// (131: a Codex rollout written by thread/revert,
// rollout-<ts>-<thread>_<rollout>.jsonl, is stored as its own session
// codex:<thread>_<rollout> linked as a continuation instead of overwriting
// codex:<thread>. Re-parse unchanged Codex sources so every file gets its own
// session; the resync's orphan copy drops a stale codex:<thread> row whose
// file now belongs to a page session.)
// (132: Claude pr-link records populate sessions.pr_links. Re-parse unchanged
// Claude sources in place so existing session IDs gain their pull request links.)
// (133: Codex-format sessions store git_branch from session_meta git.branch.
// Re-parse unchanged Codex-format sources in place so existing sessions gain
// the branch they started on.)
// (134: a Codex revert page written by Codex Desktop 0.148.0-alpha.15 through
// 0.154.0-alpha.6.2 keeps its own rollout id in session_meta.id and the thread
// id in session_meta.session_id. It is now stored as codex:<thread>_<rollout>,
// linked to its thread, instead of codex:<rollout>. This changes session ids,
// so it is a full rebuild; the resync's curation copy moves the old row's
// state to the new id.)
// (135: reparse Vibe sessions in place so existing search_replace tool calls
// gain the corrected Edit category without changing session identities.)
// (137: rebuild Codex rollouts under their first session_meta identity.
// Version 136 was used by unreleased builds of this fix and is skipped.)
// (138: preserve the repository URL recorded in Codex-format session_meta.
// Re-parse those sources in place to repair missing session identity evidence
// even when the original checkout is gone. Source and session IDs are unchanged.)
// (139: a Codex cloud session with no token records and no plan usage
// records gets an empty plan usage row, so usage reports count it as
// billed as plan usage. Re-parse unchanged Codex cloud sources in place.)
// (140: strip gptme provider-routing suffixes from stored model IDs so catalog
// pricing resolves. Re-parse unchanged gptme sources in place; source and
// session identities are unchanged.)
// (141: import provider-reported gptme costs as exact usage events. Re-parse
// unchanged gptme sources in place; source and session identities are unchanged.)
// (142: reparse classified dialogue in place.)
// (143: keep each repeated antigravity-cli history.jsonl prompt as its own
// turn when the SQLite decode missed it. Re-parse unchanged antigravity-cli
// sources in place; source and session identities are unchanged.)
// (144: reconcile Hermes and Augure Desktop model usage in place.)
// (145: restore Claude-format channel messages in place, retaining retry identities.)
// (146: retain explicit dialogue classification for visible conversation exports.)
// (147: keep one tool call per VS Code toolCallId so transcripts render. Re-parse
// VS Code-format sources in place; source and session identities are unchanged.)
// (148: link ordinary Codex forks to the thread named by forked_from_id. Re-parse
// Codex-format sources in place; source and session identities are unchanged.)
// (149: reparse Command Code v3 transcripts, token usage, and fork links in place.)
// (150: keep token usage on Claude assistant records that render no text, such
// as blank thinking. Re-parse Claude-format sources in place; source and
// session identities are unchanged.)
// (151: record kiro-cli subagent spawns as Task calls linked to the subagent
// sessions. Re-parse Kiro sources in place; source and session identities are
// unchanged.)
// (152: Codex cloud tool calls no longer copy the call into message text,
// and each file of a change carries its own path and diff as input. Re-parse
// Codex cloud sources in place; source and session identities are unchanged.)
// (153: show images Codex generates, in local rollouts and Codex Cloud, as
// tool-result images. Re-parse Codex-format and Codex Cloud sources in place;
// source and session identities are unchanged.)
// (154: repair growing VS Code-format replies. Re-parse VS Code Copilot and
// Positron sources in place; source and session identities are unchanged.)
// (155: add the Fast billing identity to Codex-format messages. Re-parse Codex
// sources in place; source and session identities are unchanged.)
// (156: type pi-subagents runs whose header records parentSession as
// subagents instead of forks, and stop a nested run from resolving to itself.
// Re-parse Pi-format sources in place; source and session identities are
// unchanged.)
// (157: capture Pi thinking level as reasoning effort. Re-parse Pi-format
// sources in place; source and session identities are unchanged.)
// (158: repair OMP path-based parent links and structural subagent classification.
// Re-parse OMP sources in place; source and session identities are unchanged.)
// (159: declare the contiguous Antigravity CLI scope for prompt-envelope
// repair; source and session identities are unchanged.)
// (160: remove injected Antigravity CLI prompt envelopes from stored user
// messages and titles. Re-parse unchanged CLI sources in place.)
// (161: record Posit Assistant per-message thinking effort as reasoning
// effort. Re-parse Posit Assistant sources in place; source and session
// identities are unchanged.)
// (162: repair Codex-format forks that missed a parent page in their cached
// directory inventory. Re-parse sources in place, preserving source and
// session identities.)
// (163: count Copilot CLI usage receipts. Re-parse Copilot sources in place;
// source and session identities are unchanged.)
// (164: restore code-mode wait output in Codex-format sessions. Re-parse
// sources in place; source and session identities are unchanged.)
// (165: show slash commands whose arguments contain "<" as "/name args"
// prompts. Re-parse Claude-format, Grok and iFlow sources in place; source
// and session identities are unchanged.)
// (166: retain inbound Claude peer user records as system messages. Re-parse
// Claude-format sources in place; source and session identities are unchanged.)
// (167: retain Claude-format hook output as non-dialogue system rows.
// Re-parse unchanged sources in place; source and session identities are
// unchanged.)
// (168: fill Antigravity working directories, projects, and sub-agent parents
// from conversation_summaries.db. Re-parse unchanged antigravity and
// antigravity-cli sources in place, so remote mirrors that are otherwise
// unchanged catch up; source and session identities are unchanged.)
// (169: keep DeepSeek Harness native message ids as message source ids.
// Re-parse DeepSeek Harness sources in place; source and session identities
// are unchanged.)
// (170: reparse Codex sources for recovered commit links.)
// (171: credit every record of a Claude response split by a tool result with
// the response's web-search total. Re-parse Claude-format sources in place;
// source and session identities are unchanged.)
// (172: import Cursor IDE chunked conversation headers.)
// (173: prevent older binaries from writing archives with an image-text index.)
// (174: keep Codex reasoning summaries as thinking rows and compaction records
// as compact boundaries, dedupe token_count by its whole info object, and stop
// Codex Cloud compaction rows from repeating the divider label. Re-parse
// Codex, TraeX, Augure Code, Open Interpreter, and Codex Cloud sources in
// place; source and session identities are unchanged.)
// (175: keep the token usage of assistant records that have no text or tool
// call as hidden usage-only rows. Re-parse OpenCode-format, OpenClaw, QClaw,
// Forge, Cline, Codex-format, and Gemini sources in place; source and session
// identities are unchanged.)
// (176: keep the cost Pi, OpenClaw, Shelley, fx, and OpenCode-format agents
// record for their requests, as a recorded cost.)
// (177: keep Claude Code's cost-state session total.)
// (178: rebuild Grok history before each compaction from updates.jsonl, mark
// compactions as compact boundaries, and render Grok tool calls in assistant
// rows. Re-parse Grok sources in place; source and session identities are
// unchanged.)
// (179: count OpenCode-family reasoning tokens in output when the writer
// stored output without them, and record reasoning_tokens. Re-parse OpenCode,
// Kilo, MiMo Code and ICodeMate sources in place; source and session
// identities are unchanged.)
// (180: prevent older binaries from writing usage events without
// occurred_at_us or querying the index it replaced.)
// (181: prevent older binaries from reading or writing pricing metadata as
// model_pricing rows after it moved to pricing_meta.)
// (182: distinguish empty Evener compaction labels from source text. Re-parse
// Evener sources in place; source and session identities are unchanged.)
// (183: prefer structured Antigravity user prompts over skill expansions.)
// (184: prevent older binaries from overwriting prompt-derived PR links.)
// (185: prevent older binaries from clearing Cursor account usage stamps on reparse.)
// (186: normalize Antigravity model display names and effort suffixes into base
// model slugs plus messages.reasoning_effort. Re-parse Antigravity and
// Antigravity CLI sources in place; source and session identities are unchanged.)
// (187: re-parse compacted Hermes state.db sessions to exclude archived/hidden
// rows and preserve display_order without losing companion suppression.)
// (188: split Pi /skill: expansions into a skill row and the typed prompt.)
// (189: normalize inline base64 tool-result image blocks in DecodeContent into
// canonical input_image blocks so image retention, offload, and image_text
// indexing see them. Re-parse toolResultContentLength and raw tool-result array
// providers in place; source and session identities are unchanged.)
// (190: include retained tool calls in pull request links.)
// (191: import Antigravity CLI session titles from conversation_summaries.db;
// native title reconciliation backfills stored sessions without reparsing.)
// (192: use recorded labels for retained Codex runs.)
// (193: classify Muse Personal runs from the source of their first user item.
// Scheduled and upkeep runs are stored as session_kind muse-background;
// delegated browser and subagent runs as non-interactive workers, with
// subagent runs linked to the session named by their requester field.
// Re-parse Muse Personal sources in place; source and session identities are
// unchanged.)
// (194: link Claude Code forks to the session their derived-from record
// names and trim the replayed prefix. Re-parse Claude sources in place;
// source and session identities are unchanged.)
// (195: derive push links from retained tool calls.)
// (196: read Claude Code subagent titles from sibling agent-*.meta.json
// description fields when the transcript has no title of its own. Re-parse
// Claude sources in place; source and session identities are unchanged.)
// (197: capture repository touches for Claude and Codex sessions.)
// (198: record the codex exec and claude -p runs a transcript's shell calls
// started, so archived runs link to their launcher. Re-parse the Claude and
// Codex parsers' providers in place; identities are unchanged.)
// (199: read Antigravity conversation databases by the gemini_coder.Step
// schema instead of guessing from the strings in each step. The database is
// the transcript whenever it decodes; steps it left empty, such as cleared
// tool output, are filled from the brain transcript, and tool output is
// stored as the result of the call that produced it. Re-parse Antigravity
// sources in place; source and session identities are unchanged.)
// (200: drop skill names that came from unexpanded shell variables, version
// folders, and Nix store hashes. Re-parse every provider that infers skills
// from SKILL.md reads in place; source and session identities are unchanged.)
// (201: reparse Codex-format sessions to count unmirrored usage records and
// retain reasoning tokens.)
// (202: record the first starting folder for Claude and Codex.)
// (203: populate DialogueText for Antigravity user prompts and visible
// assistant replies so visible conversation exports include Antigravity
// dialogue without leaking thinking, tool renderings, or system rows.
// Re-parse Antigravity sources in place; source and session identities are
// unchanged.)
// (204: restore Codex usage-only row classifications.)
// (205: protect escaped conversation usage keys from older writers.)
// (206: retain recorded workspace cwd for remote and foreign-machine
// Antigravity and Antigravity CLI sources while keeping local filesystem
// project discovery disabled for remote roots. Re-parse Antigravity sources
// in place; source and session identities are unchanged.)
// (207: preserve Cursor conversation keys when exporting usage.)
// (208: prevent older binaries from writing archives with pushed sessions.)
// (209: keep matching Codex token_count mirrors after foreground remote
// compaction or legacy-session resume when thread_token_usage and
// token_count.total_token_usage diverge. Re-parse Codex-format sessions whose
// transcripts contain token_usage_record in place; source and session
// identities are unchanged.)
// (210: remove leading control wrappers and injected text from imported Codex
// session titles.
// Re-parse Codex, TraeX, Augure Code, and Open Interpreter sources in place;
// source and session identities are unchanged.)
// (212: skip empty Antigravity CLI implicit/*.pb placeholders that have no
// messages or usage events. Re-parse zero-message antigravity-cli implicit
// rows in place so existing placeholders are removed while non-empty sessions
// keep their identities unchanged.)
// (213: observe repository touches for Antigravity CLI tool calls and Codex
// code-mode exec tool calls. Re-parse Codex and Antigravity CLI sources in
// place; source and session identities are unchanged.)
// (214: mark the Antigravity CLI no-tool-call runner nudge as a system row so
// it no longer counts as a user turn. Re-parse Antigravity CLI sources in
// place; source and session identities are unchanged.)
// (215: keep the cost OpenCode v2 assistant rows record and the usage of
// completed v2 compactions. Re-parse OpenCode-family sources in place; source
// and session identities are unchanged.)
// (216: decode URI escapes in VS Code workspace folder names so a folder
// like "My Project" no longer shows as "My%20Project". Re-parse VS Code
// Copilot, Positron, Windsurf, and Trae sources in place; source and session
// identities are unchanged.)
// (217: populate thinking_text on OpenCode v1 and v2 reasoning parts while
// keeping inline [Thinking] markers unchanged. Re-parse OpenCode-family
// sources in place; source and session identities are unchanged.)
// (218: resolve stored parent paths through StoredPathResolver in Pi-family
// parsers so legacy remote imports link cross-directory parents by header ID.
// Re-parse Pi, OMP, OMO, StepCode, and Prime Agent sources in place; source
// and session identities are unchanged.)
// (219: drop a marked Claude fork's copied lead-in and link subprocess
// launchers; reparse Claude in place.)
// (220: mark stop-hook replies and T3 Code deliveries with source_subtype
// harness_message so Activity message counts skip them. Re-parse Claude and
// Codex sources in place; source and session identities are unchanged.)
// (221: keep the fork source of a launched Claude fork in
// forked_from_session_id; reparse Claude in place.)
// (222: preserve evidence of complete local file-tool results in fx. Re-parse
// fx sources in place; source and session identities are unchanged.)
// (223: tag accepted Claude plan prompts; reparse Claude, Cowork, Qoder, and
// Icodemate in place.)
// (224: a Claude transcript ending in a "<synthetic>" stop_sequence marks
// the session awaiting_user; reparse Claude in place.)
// (225: reparse all available sources to recover exact project paths.)
// (226: verify Grok worktree repositories.)
// (227: verify checkout roots recorded through symlinks.)
// (228: add an Edit call per file a Codex code-mode script patches; reparse
// the Codex parser's providers in place.)
// (230: count Pi usage entries, such as cache warms, as hidden usage rows.
// Re-parse Pi-family sources whose transcripts hold a usage entry in place;
// source and session identities are unchanged.)
// (231: separate Copilot CLI subagent transcripts and usage.)
// (232: store images from user prompts.)
// (233: capture T3 Code prompt screenshots.)
// (234: older builds cannot maintain prompt-image text.)
// (235: adopt versioned Antigravity response_model slugs when model_display_name
// omits the generation number, such as "Gemini Neon (High)" with "gemini-4-neon".
// Re-parse Antigravity and Antigravity CLI sources in place; source and session
// identities are unchanged.)
// (236: reparse Copilot receipts and their following replies in place.)
// (237: record direct skill uses and Copilot tool skill names in place.)
// (238: scope Pi message IDs by entry timestamp and reparse Pi in place.
// V1 and pre-52 rows without stored IDs cannot be scoped from the archive.)
// (239: recover late WorkBuddy tool results.)
// (240: recover plain-text Codex agent launch and wait results.)
// (241: reparse Pi-family tool results in place to retain explicit outcomes.)
// (242: recover Kimi string prompts and mid-turn corrections.)
// (243: recover OpenHands tool errors and rejection reasons.)
// (244: recover tool calls and results for Qwen, Pi, Codex, Gemini, gptme, Kiro, and OpenHands.)
// (245: classify Gemini and Qwen read_many_files results as Read.)
// (246: distinguish Aider prompts from assistant headings and decode empty turns.)
// (247: attribute gptme tool output to the active model.)
// (248: index notebook, patch, and legacy editor calls.)
// (249: separate shell output, injected messages, and attachments from prompts.)
// (250: correct WorkBuddy prompt cache reads and writes.)
// (251: replay Reasonix event logs and import message times.)
// (252: distinguish copied Command Code and Pi fork messages.)
// (253: distinguish local Claude commands from unanswered prompts.)
// (254: count visible replies using existing archive rows.)
// (255: recover OpenCode and Copilot CLI tool output and errors, Copilot CLI file creation, and links in VS Code chat replies.)
// (256: protect inherited project assignments from older writers.)
// (257: record context compactions and their summaries.)
// (258: reparse Claude background forks in place to restore their shared opening.)
// (259: count Kimi input and cache tokens from StatusUpdate.)
// (260: count Cline session costs instead of adding message estimates.)
// (261: retain shell exit codes, typed skills, and prompt attachments.)
// (262: interpret offset-free gptme timestamps as local time.)
// (263: hide withdrawn Gemini, Qwen, and Codex turns while retaining usage.)
// (264: retain Pi provider errors ahead of partial replies.)
// (265: link OpenCode task calls and include delegated sessions in usage.)
// (266: record directly invoked Codex skills.)
// (267: retain Aider, Copilot, and Gemini working directories.)
// (268: discard rewound turns in VS Code Copilot and Positron chats.)
// (269: distinguish Codex shell commands from unanswered prompts.)
// (270: record interrupted Codex turns as system messages.)
// (271: interpret Aider history headers as local time.)
// (272: record Gemini and Qwen skill names.)
// (273: hide recorded Claude rewinds while retaining usage.)
// (274: recover Antigravity edit paths, Codex prompts, Zed mentions, and Copilot thinking.)
// (275: distinguish Pi shell commands from their output.)
// (276: retain Copilot terminal results and decode CLI workspace titles.)
// (277: recover Claude fast billing from archived usage.)
// (278: retain QwenPaw message IDs across context clears.)
// (279: separate cached tokens from inclusive prompt counts;
//
//	price Qwen requests individually within a turn;
//	price resumed Copilot replies and count shutdown output.)
//
// (280: count separately reported Qwen thinking tokens as output.)
//
// (281: omit inherited Codex fork usage-only counts.)
//
// (282: count stored Crush and DeepSeek harness messages after tool pairing.)
// (283: resolve iFlow and Antigravity read paths and classify shell and agent calls.)
//
// (284: older binaries cannot write through the folded search triggers; no reparse.)
//
// (285: count a Claude response split by a tool result once in session token
// totals. Reparse Claude, Cowork, Qoder, and Icodemate in place; source and
// session identities are unchanged.)
// (286: no parser output changes. Keeps the version stamped on a session kept
// for a full reparse at 285, where its stored total still counts split Claude
// responses once.)
const (
	codexUsageClassificationDataVersion = 204
	// ClaudeSplitResponseDataVersion is the parser version that counts a
	// Claude response split by a tool result once in session output totals.
	// Stored totals below it may still include the repeated snapshots.
	ClaudeSplitResponseDataVersion = 285
	// dataVersion stays one above ClaudeSplitResponseDataVersion: a session
	// marked for a full reparse keeps dataVersion-1, and that marker must not
	// fall back below ClaudeSplitResponseDataVersion, or readers would strip
	// the repeated snapshots from totals that already count each response once.
	dataVersion = ClaudeSplitResponseDataVersion + 1
)

const archiveOnlyVersionBase = 1 << 20

const tokenCoverageRepairStatsKey = "token_coverage_repair_v1"

const toolCallFieldBackfillStatsKey = "tool_call_field_backfill_v1"

const toolCallReadFilePathBackfillStatsKey = "tool_call_read_file_path_backfill_v2"

const sessionGitBranchBackfillStatsKey = "session_git_branch_backfill_v1"

// Bump this key when new work is added to deferred archive maintenance.
const deferredMaintenanceStatsKey = "deferred_maintenance_v1"

const (
	walCheckpointThreshold  = 512 * 1024 * 1024
	walCheckpointInterval   = 5 * time.Minute
	walCheckpointAttempts   = 3
	walCheckpointRetryDelay = 250 * time.Millisecond
	sqliteCacheSizeKiB      = -8 * 1024
	bulkReadSlots           = 3
	quickReadReserve        = 2
	ftsSearchSlots          = 3
	contentScanSlots        = 3
	readAheadSlots          = 16
	readerMaxOpenConns      = bulkReadSlots + ftsSearchSlots + contentScanSlots + quickReadReserve + readAheadSlots
	usageCacheReaderConns   = 4
	readerConnMaxIdleTime   = 5 * time.Minute
)

var walJournalSizeLimitBytes = 256 * 1024 * 1024

// ErrWALCheckpointBusy reports that a truncate checkpoint could not reset
// the WAL because another connection still had pages pinned.
var ErrWALCheckpointBusy = errors.New("wal checkpoint busy")

// ErrWriterClosed reports that a write was attempted while the writer pool was
// intentionally closed for a maintenance pass (a sync-worker handoff). Readers
// keep serving; the writer returns once ReopenWriter runs.
var ErrWriterClosed = errors.New("writer closed for maintenance pass")

// DataVersionTooNewError reports that an archive was written by a newer
// agentsview parser than the current binary understands.
type DataVersionTooNewError struct {
	DatabaseVersion int
	BinaryVersion   int
}

func (e *DataVersionTooNewError) Error() string {
	return fmt.Sprintf(
		"database data version %d is newer than this agentsview binary's data version %d, so this binary cannot safely open the archive. Use an AgentsView build with data version %d or newer, or restore an archive backup compatible with data version %d. The archive was not modified",
		e.DatabaseVersion, e.BinaryVersion,
		e.DatabaseVersion, e.BinaryVersion,
	)
}

// IsDataVersionTooNew reports whether err wraps DataVersionTooNewError.
func IsDataVersionTooNew(err error) bool {
	_, hasTooNew := errors.AsType[*DataVersionTooNewError](err)
	return hasTooNew
}

// ClassifierHashKey is the shared SQLite stats / PG sync_metadata key
// under which the current is_automated classifier hash is stored.
// Exported so the postgres package and the classifier rebuild CLI
// reference one definition instead of repeating the literal.
const ClassifierHashKey = "is_automated_classifier_hash"

//go:embed schema.sql
var schemaSQL string

// messagesADTriggerDDL is the AFTER DELETE trigger that mirrors row
// removals into the FTS5 shadow tables.
const messagesADTriggerDDL = `
CREATE TRIGGER IF NOT EXISTS messages_ad AFTER DELETE ON messages BEGIN
    INSERT INTO messages_fts(messages_fts, rowid, rendered, content)
        VALUES('delete', old.id, agentsview_fold_text(CASE WHEN old.role = 'user' THEN COALESCE(old.dialogue_text, old.content) ELSE old.content END), agentsview_fold_text(COALESCE(old.dialogue_text, old.content)));
END;
`

const messagesAUTriggerDDL = `
CREATE TRIGGER IF NOT EXISTS messages_au
AFTER UPDATE OF role, content, dialogue_text ON messages
WHEN old.role IS NOT new.role OR old.content IS NOT new.content OR old.dialogue_text IS NOT new.dialogue_text BEGIN
    INSERT INTO messages_fts(messages_fts, rowid, rendered, content)
        VALUES('delete', old.id, agentsview_fold_text(CASE WHEN old.role = 'user' THEN COALESCE(old.dialogue_text, old.content) ELSE old.content END), agentsview_fold_text(COALESCE(old.dialogue_text, old.content)));
    INSERT INTO messages_fts(rowid, rendered, content) VALUES (new.id, agentsview_fold_text(CASE WHEN new.role = 'user' THEN COALESCE(new.dialogue_text, new.content) ELSE new.content END), agentsview_fold_text(COALESCE(new.dialogue_text, new.content)));
END;
`

const cjkFTSRuntimeMatchesSQL = `EXISTS (
    SELECT 1 FROM main.stats
    WHERE key = '` + cjkFTSFingerprintStatsKey + `'
      AND CAST(value AS TEXT) = agentsview_cjk_fts_fingerprint()
)`

const messagesCJKADTriggerDDL = `
CREATE TEMP TRIGGER IF NOT EXISTS messages_cjk_ad
AFTER DELETE ON main.messages
WHEN ` + cjkFTSRuntimeMatchesSQL + ` BEGIN
    INSERT INTO messages_cjk_fts(messages_cjk_fts, rowid, rendered, content)
        VALUES('delete', old.id, agentsview_fold_text(CASE WHEN old.role = 'user' THEN COALESCE(old.dialogue_text, old.content) ELSE old.content END), agentsview_fold_text(COALESCE(old.dialogue_text, old.content)));
END;
`

// User prompts index typed dialogue; other rows index the full transcript in rendered.
const schemaMessageSearchView = `
CREATE VIEW IF NOT EXISTS message_search_content AS
SELECT id, session_id, CASE WHEN role = 'user' THEN COALESCE(dialogue_text, content) ELSE content END AS rendered,
    COALESCE(dialogue_text, content) AS content FROM messages
UNION ALL SELECT id, NULL, text, '' FROM image_text_cache;
`

const schemaFTS = schemaMessageSearchView + `
CREATE VIRTUAL TABLE IF NOT EXISTS messages_fts USING fts5(
    content, rendered,
    content='message_search_content',
    content_rowid='id',
    tokenize='porter unicode61'
);

CREATE TRIGGER IF NOT EXISTS messages_ai AFTER INSERT ON messages BEGIN
    INSERT INTO messages_fts(rowid, rendered, content) VALUES (new.id, agentsview_fold_text(CASE WHEN new.role = 'user' THEN COALESCE(new.dialogue_text, new.content) ELSE new.content END), agentsview_fold_text(COALESCE(new.dialogue_text, new.content)));
END;
` + messagesADTriggerDDL + messagesAUTriggerDDL + `
CREATE TRIGGER IF NOT EXISTS image_text_ai AFTER INSERT ON image_text_cache BEGIN
    INSERT INTO messages_fts(rowid, rendered, content) VALUES(new.id, agentsview_fold_text(new.text), '');
END;
CREATE TRIGGER IF NOT EXISTS image_text_ad AFTER DELETE ON image_text_cache BEGIN
    INSERT INTO messages_fts(messages_fts, rowid, rendered, content) VALUES('delete', old.id, agentsview_fold_text(old.text), '');
END;
CREATE TRIGGER IF NOT EXISTS image_text_au AFTER UPDATE ON image_text_cache BEGIN
    INSERT INTO messages_fts(messages_fts, rowid, rendered, content) VALUES('delete', old.id, agentsview_fold_text(old.text), '');
    INSERT INTO messages_fts(rowid, rendered, content) VALUES(new.id, agentsview_fold_text(new.text), '');
END;
`

const schemaCJKFTS = `
CREATE VIRTUAL TABLE IF NOT EXISTS messages_cjk_fts USING fts5(
    content, rendered,
    content='message_search_content',
    content_rowid='id',
    tokenize='simple 0'
);
`

const schemaCJKFTSTriggers = `
CREATE TEMP TRIGGER IF NOT EXISTS image_text_cjk_ai AFTER INSERT ON main.image_text_cache
WHEN ` + cjkFTSRuntimeMatchesSQL + ` BEGIN
    INSERT INTO messages_cjk_fts(rowid, rendered, content) VALUES(new.id, agentsview_fold_text(new.text), '');
END;
CREATE TEMP TRIGGER IF NOT EXISTS image_text_cjk_ad AFTER DELETE ON main.image_text_cache
WHEN ` + cjkFTSRuntimeMatchesSQL + ` BEGIN
    INSERT INTO messages_cjk_fts(messages_cjk_fts, rowid, rendered, content) VALUES('delete', old.id, agentsview_fold_text(old.text), '');
END;
CREATE TEMP TRIGGER IF NOT EXISTS image_text_cjk_au AFTER UPDATE ON main.image_text_cache
WHEN ` + cjkFTSRuntimeMatchesSQL + ` BEGIN
    INSERT INTO messages_cjk_fts(messages_cjk_fts, rowid, rendered, content) VALUES('delete', old.id, agentsview_fold_text(old.text), '');
    INSERT INTO messages_cjk_fts(rowid, rendered, content) VALUES(new.id, agentsview_fold_text(new.text), '');
END;
CREATE TEMP TRIGGER IF NOT EXISTS messages_cjk_ai
AFTER INSERT ON main.messages
WHEN ` + cjkFTSRuntimeMatchesSQL + ` BEGIN
    INSERT INTO messages_cjk_fts(rowid, rendered, content) VALUES (new.id, agentsview_fold_text(CASE WHEN new.role = 'user' THEN COALESCE(new.dialogue_text, new.content) ELSE new.content END), agentsview_fold_text(COALESCE(new.dialogue_text, new.content)));
END;
` + messagesCJKADTriggerDDL + `
CREATE TEMP TRIGGER IF NOT EXISTS messages_cjk_au
AFTER UPDATE OF role, content, dialogue_text ON main.messages
WHEN (old.role IS NOT new.role OR old.content IS NOT new.content OR old.dialogue_text IS NOT new.dialogue_text)
 AND ` + cjkFTSRuntimeMatchesSQL + ` BEGIN
    INSERT INTO messages_cjk_fts(messages_cjk_fts, rowid, rendered, content)
        VALUES('delete', old.id, agentsview_fold_text(CASE WHEN old.role = 'user' THEN COALESCE(old.dialogue_text, old.content) ELSE old.content END), agentsview_fold_text(COALESCE(old.dialogue_text, old.content)));
    INSERT INTO messages_cjk_fts(rowid, rendered, content) VALUES (new.id, agentsview_fold_text(CASE WHEN new.role = 'user' THEN COALESCE(new.dialogue_text, new.content) ELSE new.content END), agentsview_fold_text(COALESCE(new.dialogue_text, new.content)));
END;

-- The persistent BEFORE triggers mark a session pending without consulting
-- the extension, because a build without the sidecar cannot evaluate the
-- fingerprint function. Match those events exactly and clear only generation
-- 1, which was created by this write. Higher generations include an earlier
-- unmaintained write and must survive until the index is rebuilt. The BEFORE
-- INSERT trigger ignores existing sessions, so an upsert marks at most once.
CREATE TEMP TRIGGER IF NOT EXISTS sessions_cjk_pending_ai
AFTER INSERT ON main.sessions
WHEN ` + cjkFTSRuntimeMatchesSQL + ` BEGIN
    DELETE FROM messages_cjk_fts_pending_sessions
    WHERE session_id = new.id AND generation = 1;
END;
CREATE TEMP TRIGGER IF NOT EXISTS sessions_cjk_pending_au
AFTER UPDATE OF transcript_revision ON main.sessions
WHEN old.transcript_revision IS NOT new.transcript_revision
 AND ` + cjkFTSRuntimeMatchesSQL + ` BEGIN
    DELETE FROM messages_cjk_fts_pending_sessions
    WHERE session_id = new.id AND generation = 1;
END;
CREATE TEMP TRIGGER IF NOT EXISTS sessions_cjk_pending_ad
AFTER DELETE ON main.sessions
WHEN ` + cjkFTSRuntimeMatchesSQL + ` BEGIN
    DELETE FROM messages_cjk_fts_pending_sessions
    WHERE session_id = old.id AND generation = 1;
END;
`

const recallEntriesFTS = `
CREATE VIRTUAL TABLE IF NOT EXISTS recall_entries_fts USING fts5(
    title,
    body,
    trigger,
    content='recall_entries',
    content_rowid='rowid',
    tokenize='porter unicode61'
);

CREATE TRIGGER IF NOT EXISTS recall_entries_ai AFTER INSERT ON recall_entries BEGIN
    INSERT INTO recall_entries_fts(rowid, title, body, trigger)
        VALUES (new.rowid, new.title, new.body, new.trigger);
END;
CREATE TRIGGER IF NOT EXISTS recall_entries_ad AFTER DELETE ON recall_entries BEGIN
    INSERT INTO recall_entries_fts(recall_entries_fts, rowid, title, body, trigger)
        VALUES('delete', old.rowid, old.title, old.body, old.trigger);
END;
CREATE TRIGGER IF NOT EXISTS recall_entries_au AFTER UPDATE ON recall_entries BEGIN
    INSERT INTO recall_entries_fts(recall_entries_fts, rowid, title, body, trigger)
        VALUES('delete', old.rowid, old.title, old.body, old.trigger);
    INSERT INTO recall_entries_fts(rowid, title, body, trigger)
        VALUES (new.rowid, new.title, new.body, new.trigger);
END;
`

const recallEvidenceFTS = `
CREATE VIRTUAL TABLE IF NOT EXISTS recall_evidence_fts USING fts5(
    snippet,
    content='recall_evidence',
    content_rowid='id',
    tokenize='porter unicode61'
);

CREATE TRIGGER IF NOT EXISTS recall_evidence_ai AFTER INSERT ON recall_evidence BEGIN
    INSERT INTO recall_evidence_fts(rowid, snippet)
        VALUES (new.id, new.snippet);
END;
CREATE TRIGGER IF NOT EXISTS recall_evidence_ad AFTER DELETE ON recall_evidence BEGIN
    INSERT INTO recall_evidence_fts(recall_evidence_fts, rowid, snippet)
        VALUES('delete', old.id, old.snippet);
END;
CREATE TRIGGER IF NOT EXISTS recall_evidence_au AFTER UPDATE ON recall_evidence BEGIN
    INSERT INTO recall_evidence_fts(recall_evidence_fts, rowid, snippet)
        VALUES('delete', old.id, old.snippet);
    INSERT INTO recall_evidence_fts(rowid, snippet)
        VALUES (new.id, new.snippet);
END;
`

// DB manages a write connection and a read-only pool.
// The reader and writer fields use atomic.Pointer so that
// concurrent HTTP handler goroutines can safely read while
// Reopen/CloseConnections swap the underlying *sql.DB.
type DB struct {
	path                 string
	writer               atomic.Pointer[sql.DB]
	reader               atomic.Pointer[sql.DB]
	reads                readRegistry
	usageCache           *usageCacheManager
	activityMemo         activityCandidateMemo
	activityKept         kept.Memo[activityKept]
	analyticsKept        kept.Reads[any]
	searchKept           kept.Reads[SearchPage]
	afterSearchRead      func()
	conversationTestHook func()
	repairBatchHook      func()
	trendsDisk           kept.Disk
	trendsDiskOnce       sync.Once
	dashboardFlights     kept.Flights[dashboardPartsResult]
	dashboardMemo        dashboardPartsMemo
	usageKept            kept.Memo[DailyUsageResult]
	usageFlights         kept.Flights[DailyUsageResult]
	heldFills            readerLane // analytics fills running past their requests
	sessionStatsFacts    *sessionStatsFactsMemo
	frustrationMemo      FrustrationMarkerMemo
	usageRollupMu        sync.Mutex
	usageRollupReaders   int
	usageRollupIdle      chan struct{}
	usageBackfillMu      sync.Mutex
	usageBackfillCancel  context.CancelFunc
	usageBackfillDone    chan struct{}
	usageBackfillErr     error
	usageBackfillStarted func()
	usageBackfillRerun   bool // queues one more pass after the active one
	// usageBackfillEnabled records that this process explicitly started
	// background backfill (the daemon lifecycle). Reopen restarts a pass
	// only then, so CLI resyncs never trigger an unrequested archive scan.
	usageBackfillEnabled bool
	prewarmZones         prewarmZones
	usageNotifyWork      func() (func(), bool)
	mu                   sync.Mutex // serializes writes
	compactMu            sync.Mutex // serializes staged archive compactions
	connMu               sync.RWMutex
	readPause            atomic.Pointer[chan struct{}] // non-nil while a live file swap pauses new readers
	retired              []*sql.DB                     // old pools kept open for in-flight reads
	// undrainedPools holds closed pools whose connections had not drained
	// when CloseWriter or CloseConnections gave up. They must drain before
	// a later close reports success, or write ownership could be released
	// (or the database file replaced) while a connection still holds the
	// file. Guarded by connMu.
	undrainedPools        []*sql.DB
	readOnly              bool
	scopedUpgradeReadable bool
	toolResultImages      config.ToolResultImages
	blockedResultFilter   func([]Message) []Message
	importedSignals       func(Session, []Message) (SessionSignalUpdate, []SecretFinding)
	assetsDir             string
	// archiveContent indexes archiveContentRanks; see SetArchiveContent.
	archiveContent atomic.Int32
	// The immutable configuration snapshot is separate from archive rules.
	configuredWorktrees atomic.Pointer[configuredWorktreeMappings]
	// Rebuilds reserve attached IDs before their session rows are restored.
	archiveRebuildProvenance   atomic.Pointer[map[string]ArchiveSessionProvenance]
	messageFTSRepairPending    atomic.Bool
	searchIndexRepairPending   atomic.Bool
	toolSubstringRepairPending atomic.Bool
	recallFTSRepairPending     atomic.Bool
	deferredMaintenancePending atomic.Bool
	deferredRepositoryProjects atomic.Bool
	deferToolIndex             bool
	searchRepairQueued         chan struct{}
	prLinksBackfillPending     atomic.Bool
	// scopedRepairOwed is set once a scoped upgrade clears its marker and
	// stays set until the repair it started finishes.
	scopedRepairOwed atomic.Bool
	// writerClosed is set while the writer pool is intentionally closed for a
	// worker maintenance pass (CloseWriter). It lets write attempts report
	// ErrWriterClosed instead of the generic read-only error.
	writerClosed atomic.Bool
	dataStale    atomic.Bool // see NeedsResync
	// extractAllowCandidateFindings narrows the recall-extraction secret
	// gate to definite-confidence findings. Set by the extraction manager
	// from [recall.extract] candidate_findings; false (every recorded
	// finding blocks) until then, so read-only tools and archives without
	// extraction keep the strict boundary.
	extractAllowCandidateFindings atomic.Bool
	extractProjects               atomic.Pointer[extractProjectScope]

	cursorMu     sync.RWMutex
	cursorSecret []byte

	customPricing       map[string]config.CustomModelRate
	effectivePricing    map[string]export.ModelRates
	emptyCatalogPricing map[string]export.ModelRates
	// reportingMachine overrides the installation identity that per-machine
	// reporting exports name as local. See SetReportingMachine.
	reportingMachine string
	// pricingConfigGen advances whenever the in-memory pricing above
	// changes, so usagePricing never serves rows built from older inputs.
	pricingConfigGen atomic.Uint64
	usagePricing     atomic.Pointer[usagePricingEntry]

	checkpointMu   sync.Mutex
	checkpointStop chan struct{}
	checkpointDone chan struct{}

	vectorMu             sync.RWMutex
	vectorSearcher       VectorSearcher
	recallSearcher       RecallVectorSearcher
	vectorUnavailableErr error

	// messagesLoadCount counts GetAllMessages calls. Tests use it to gate
	// the incremental signal path: a maintained delta must not load
	// session history.
	messagesLoadCount atomic.Int64

	cjkFTSUnavailableLog sync.Once

	bulkReads    readerLane
	ftsSearches  readerLane
	contentScans readerLane
	readAheads   readerLane

	// memberFreshnessPages counts ListVirtualContainerMemberFreshnessPage
	// calls so tests can pin how many pages a sync pass reads. Serving readers
	// reuse prepared statements, so a SQLite authorizer sees one compilation
	// per query shape rather than one per page.
	memberFreshnessPages atomic.Int64

	usageSource           UsageCacheSource
	usageSourceIdentityMu sync.Mutex
	// usageSourceDatabaseID holds the external source identity from the latest capture.
	usageSourceDatabaseID atomic.Pointer[string]
}

// MessagesLoadCount returns the total number of GetAllMessages calls the
// database has served. Monotonic; used by the incremental-path gates.
func (db *DB) MessagesLoadCount() int64 {
	return db.messagesLoadCount.Load()
}

// Reader exposes guarded read-only query operations. It intentionally does
// not expose the underlying *sql.DB so callers cannot retain a raw pool across
// Reopen.
type Reader interface {
	Exec(ctx context.Context, query string, args ...any) (sql.Result, error)
	Query(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryContext(
		ctx context.Context, query string, args ...any,
	) (*sql.Rows, error)
	QueryRow(ctx context.Context, query string, args ...any) *sql.Row
	QueryRowContext(
		ctx context.Context, query string, args ...any,
	) *sql.Row
}

// BeginReadTx borrows a guarded reader connection for a coherent read.
// The caller must close the transaction before the database is reopened.
func (db *DB) BeginReadTx(ctx context.Context) (*sql.Tx, error) {
	return db.getReader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
}

type readerHandle struct {
	owner *DB
}

type errRow struct {
	err error
}

func (r errRow) Scan(...any) error { return r.err }

type writerHandle struct {
	owner *DB
}

func (r *readerHandle) current() *sql.DB {
	return r.owner.reader.Load()
}

// acquirePool waits while a live database swap has paused new readers, then
// returns the active reader pool alongside a once-wrapped connMu.RUnlock.
func (r *readerHandle) acquirePool(ctx context.Context) (*sql.DB, func(), error) {
	for {
		r.owner.connMu.RLock()
		if ch := r.owner.readPause.Load(); ch != nil {
			r.owner.connMu.RUnlock()
			select {
			case <-*ch:
				continue
			case <-ctx.Done():
				return nil, nil, ctx.Err()
			}
		}
		return r.current(), sync.OnceFunc(r.owner.connMu.RUnlock), nil
	}
}

func (r *readerHandle) Exec(ctx context.Context,
	query string, args ...any,
) (sql.Result, error) {
	pool, unlock, err := r.acquirePool(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	return pool.ExecContext(ctx, query, args...)
}

func (r *readerHandle) Query(ctx context.Context,
	query string, args ...any,
) (*sql.Rows, error) {
	pool, unlock, err := r.acquirePool(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	ctx = context.WithValue(ctx, readerQueryUnlockKey{}, unlock)
	return pool.QueryContext(ctx, query, args...)
}

func (r *readerHandle) QueryContext(
	ctx context.Context, query string, args ...any,
) (*sql.Rows, error) {
	return r.Query(ctx, query, args...)
}

type errConnector struct {
	err error
}

func (c errConnector) Connect(context.Context) (driver.Conn, error) {
	return nil, c.err
}

func (errConnector) Driver() driver.Driver { return nil }

func errorSQLRow(ctx context.Context, err error) *sql.Row {
	tmp := sql.OpenDB(errConnector{err: err})
	defer func() { _ = tmp.Close() }()
	return tmp.QueryRowContext(ctx, "")
}

func (r *readerHandle) QueryRow(ctx context.Context,
	query string, args ...any,
) *sql.Row {
	pool, unlock, err := r.acquirePool(ctx)
	if err != nil {
		return errorSQLRow(ctx, err)
	}
	defer unlock()
	ctx = context.WithValue(ctx, readerQueryUnlockKey{}, unlock)
	return pool.QueryRowContext(ctx, query, args...)
}

func (r *readerHandle) QueryRowContext(
	ctx context.Context, query string, args ...any,
) *sql.Row {
	return r.QueryRow(ctx, query, args...)
}

func (r *readerHandle) BeginTx(
	ctx context.Context, opts *sql.TxOptions,
) (*sql.Tx, error) {
	pool, unlock, err := r.acquirePool(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	return pool.BeginTx(ctx, opts)
}

func (r *readerHandle) Conn(ctx context.Context) (*sql.Conn, error) {
	pool, unlock, err := r.acquirePool(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	return pool.Conn(ctx)
}

// tryConn returns nil during a swap instead of waiting for it to end.
func (r *readerHandle) tryConn(ctx context.Context) (*sql.Conn, error) {
	r.owner.connMu.RLock()
	defer r.owner.connMu.RUnlock()
	if r.owner.readPause.Load() != nil {
		return nil, nil
	}
	return r.current().Conn(ctx)
}

func (w *writerHandle) current() (*sql.DB, error) {
	if w.owner.readOnly {
		return nil, ErrReadOnly
	}
	// The barrier check must also cover a non-nil pool: staged compaction
	// reopens the pools on the installed-but-uncommitted archive with the
	// barrier still up, and a write landing there would be lost by a
	// rollback. Raw writer paths that do not take db.mu rely on this gate.
	if w.owner.writerClosed.Load() {
		return nil, ErrWriterClosed
	}
	db := w.owner.writer.Load()
	if db == nil {
		return nil, ErrReadOnly
	}
	return db, nil
}

func (w *writerHandle) Exec(ctx context.Context, query string, args ...any) (sql.Result, error) {
	w.owner.connMu.RLock()
	defer w.owner.connMu.RUnlock()
	db, err := w.current()
	if err != nil {
		return nil, err
	}
	return db.ExecContext(ctx, query, args...)
}

func (w *writerHandle) ExecContext(
	ctx context.Context, query string, args ...any,
) (sql.Result, error) {
	w.owner.connMu.RLock()
	defer w.owner.connMu.RUnlock()
	db, err := w.current()
	if err != nil {
		return nil, err
	}
	return db.ExecContext(ctx, query, args...)
}

func (w *writerHandle) Query(ctx context.Context,
	query string, args ...any,
) (*sql.Rows, error) {
	w.owner.connMu.RLock()
	defer w.owner.connMu.RUnlock()
	db, err := w.current()
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, query, args...)
	return rows, err
}

func (w *writerHandle) QueryContext(
	ctx context.Context, query string, args ...any,
) (*sql.Rows, error) {
	w.owner.connMu.RLock()
	defer w.owner.connMu.RUnlock()
	db, err := w.current()
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, query, args...)
	return rows, err
}

func (w *writerHandle) QueryRow(ctx context.Context, query string, args ...any) rowScanner {
	w.owner.connMu.RLock()
	defer w.owner.connMu.RUnlock()
	db, err := w.current()
	if err != nil {
		return errRow{err: err}
	}
	// The lock protects pool selection, not Scan. database/sql keeps any
	// row's connection alive if the pool is closed after QueryRow returns.
	return db.QueryRowContext(ctx, query, args...)
}

func (w *writerHandle) QueryRowContext(
	ctx context.Context, query string, args ...any,
) rowScanner {
	w.owner.connMu.RLock()
	defer w.owner.connMu.RUnlock()
	db, err := w.current()
	if err != nil {
		return errRow{err: err}
	}
	return db.QueryRowContext(ctx, query, args...)
}

func (w *writerHandle) Begin(ctx context.Context) (*sql.Tx, error) {
	w.owner.connMu.RLock()
	defer w.owner.connMu.RUnlock()
	db, err := w.current()
	if err != nil {
		return nil, err
	}
	return db.BeginTx(ctx, nil)
}

func (w *writerHandle) BeginTx(
	ctx context.Context, opts *sql.TxOptions,
) (*sql.Tx, error) {
	w.owner.connMu.RLock()
	defer w.owner.connMu.RUnlock()
	db, err := w.current()
	if err != nil {
		return nil, err
	}
	return db.BeginTx(ctx, opts)
}

func (w *writerHandle) Conn(ctx context.Context) (*sql.Conn, error) {
	w.owner.connMu.RLock()
	defer w.owner.connMu.RUnlock()
	db, err := w.current()
	if err != nil {
		return nil, err
	}
	return db.Conn(ctx)
}

func (w *writerHandle) Close() error {
	w.owner.connMu.RLock()
	defer w.owner.connMu.RUnlock()
	db, err := w.current()
	if err != nil {
		return err
	}
	return db.Close()
}

// getReader returns a guarded facade for the current read-only connection pool.
func (db *DB) getReader() *readerHandle { return &readerHandle{owner: db} }

func (db *DB) rawReader() *sql.DB { return db.reader.Load() }

func (db *DB) rawWriter() *sql.DB { return db.writer.Load() }

// getWriter returns a guarded facade for the current write connection pool.
func (db *DB) getWriter() *writerHandle { return &writerHandle{owner: db} }

// Path returns the file path of the database.
func (db *DB) Path() string {
	return db.path
}

// ReadOnly reports whether this local SQLite store was opened read-only.
func (db *DB) ReadOnly() bool { return db.readOnly }

func (db *DB) requireWritable() error {
	if db.readOnly {
		return ErrReadOnly
	}
	return nil
}

func (db *DB) SetCustomPricing(p map[string]config.CustomModelRate) {
	db.customPricing = p
	db.effectivePricing = nil
	db.invalidateSessionStatsFacts()
	db.usageKept.DeleteSlots(func(string) bool { return true })
	db.pricingConfigGen.Add(1)
}

// SetEffectivePricing installs in-memory pricing rows with explicit provenance
// sources for read-only fallback paths that cannot seed model_pricing.
func (db *DB) SetEffectivePricing(
	p map[string]export.ModelRates,
) {
	db.customPricing = nil
	db.effectivePricing = make(map[string]export.ModelRates, len(p))
	for model, rates := range p {
		rates.Bands = append([]export.PricingBand(nil), rates.Bands...)
		db.effectivePricing[model] = rates
	}
	db.invalidateSessionStatsFacts()
	db.usageKept.DeleteSlots(func(string) bool { return true })
	db.pricingConfigGen.Add(1)
}

// SetEmptyCatalogPricing installs in-memory rates that are used only when the
// query source loading pricing sees no stored catalog rows.
func (db *DB) SetEmptyCatalogPricing(
	p map[string]export.ModelRates,
) {
	db.emptyCatalogPricing = make(map[string]export.ModelRates, len(p))
	for model, rates := range p {
		rates.Bands = append([]export.PricingBand(nil), rates.Bands...)
		db.emptyCatalogPricing[model] = rates
	}
	db.invalidateSessionStatsFacts()
	db.usageKept.DeleteSlots(func(string) bool { return true })
	db.pricingConfigGen.Add(1)
}

// SetReportingMachine names the machine identity that per-machine reporting
// exports report as this host. An archive restored on another computer keeps
// the installation identity of the computer it came from, and its history stays
// attributed there; the new host's own sessions carry the identity named here.
// Empty keeps the installation identity.
func (db *DB) SetReportingMachine(machine string) {
	db.reportingMachine = machine
}

// SetCursorSecret updates the secret key used for cursor signing.
func (db *DB) SetCursorSecret(secret []byte) {
	db.cursorMu.Lock()
	defer db.cursorMu.Unlock()
	db.cursorSecret = append([]byte(nil), secret...)
}

// sqliteSynchronous is how writable connections flush to disk. NORMAL keeps an
// archive intact through a power loss; test binaries turn flushing off.
var sqliteSynchronous = "NORMAL"

// makeDSN builds a SQLite connection string with shared pragmas.
//
// Both branches emit a file: URI. mattn/go-sqlite3 forwards the `_`-prefixed
// pragma params either way, but it only honors mode=ro when the DSN carries
// the file: scheme — a bare path silently opens read-write, so the ro
// contract depends on the prefix.
//
// The path component is percent-encoded (slashes kept intact): SQLite
// percent-decodes URI paths and splits params at `?`, so a raw path
// containing `%`, `?`, or `#` would be misparsed — e.g. a literal "%41" in a
// directory name would silently open a different file.
//
// _journal_mode=WAL is set only on writable DSNs (mirroring vectorDSN):
// PRAGMA journal_mode=WAL is a write, so with mode=ro honored it would fail
// outright on a database left in a non-WAL journal mode. Read-only
// connections just adopt whatever journal mode the file already has.
func makeDSN(path string, readOnly bool) string {
	params := url.Values{}
	params.Set("_busy_timeout", "5000")
	params.Set("_foreign_keys", "ON")
	params.Set("_cache_size", strconv.Itoa(sqliteCacheSizeKiB))
	if readOnly {
		params.Set("mode", "ro")
	} else {
		// Imports repeatedly execute the same SQL, including project attribution.
		params.Set("_stmt_cache_size", "64")
		params.Set("_journal_mode", "WAL")
		params.Set("_synchronous", sqliteSynchronous)
	}
	escaped := (&url.URL{Path: path}).EscapedPath()
	return "file:" + escaped + "?" + params.Encode()
}

func configureReaderPool(reader *sql.DB) {
	reader.SetMaxOpenConns(readerMaxOpenConns)
	// Keep burst readers warm. The database/sql default retains only two,
	// which makes concurrent sync checks repeatedly reopen SQLite and parse
	// the full schema.
	reader.SetMaxIdleConns(readerMaxOpenConns - readAheadSlots)
	reader.SetConnMaxIdleTime(readerConnMaxIdleTime)
}

// holdUsageRollup lets the counter fill yield between batches while reads run.
func (db *DB) holdUsageRollup() func() {
	db.usageRollupMu.Lock()
	if db.usageRollupReaders == 0 {
		db.usageRollupIdle = make(chan struct{})
	}
	db.usageRollupReaders++
	db.usageRollupMu.Unlock()
	return func() {
		db.usageRollupMu.Lock()
		db.usageRollupReaders--
		if db.usageRollupReaders == 0 {
			close(db.usageRollupIdle)
		}
		db.usageRollupMu.Unlock()
	}
}

func (db *DB) waitForUsageRollups(ctx context.Context) error {
	for {
		db.usageRollupMu.Lock()
		if db.usageRollupReaders == 0 {
			db.usageRollupMu.Unlock()
			return nil
		}
		idle := db.usageRollupIdle
		db.usageRollupMu.Unlock()
		select {
		case <-idle:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

type readerLane struct {
	once         sync.Once
	slots        chan struct{}
	waitMu       sync.Mutex
	waitCount    int64
	waitDuration time.Duration
}

func (lane *readerLane) tryAcquire(size int) (func(), bool) {
	lane.once.Do(func() {
		lane.slots = make(chan struct{}, size)
	})
	select {
	case lane.slots <- struct{}{}:
		return func() { <-lane.slots }, true
	default:
		return nil, false
	}
}

func (lane *readerLane) acquire(ctx context.Context, size int, recordWait bool) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if release, ok := lane.tryAcquire(size); ok {
		return release, nil
	}
	started := time.Now()
	defer func() {
		waited := time.Since(started)
		if budget, ok := ctx.Value(contentScanBudgetKey{}).(*contentScanBudget); ok && budget != nil {
			budget.mu.Lock()
			budget.wait += waited
			budget.mu.Unlock()
		}
		if recordWait {
			lane.waitMu.Lock()
			lane.waitCount++
			lane.waitDuration += waited
			lane.waitMu.Unlock()
		}
	}()
	select {
	case lane.slots <- struct{}{}:
		return func() { <-lane.slots }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// holdFill grants a place to an analytics fill whose requests timed out. One
// bulk read place stays free of held fills for requests still being waited on.
// A read pause means the pools are about to close, so nothing is held then.
func (db *DB) holdFill() (func(), bool) {
	if db.readPause.Load() != nil {
		return nil, false
	}
	return db.heldFills.tryAcquire(bulkReadSlots - 1)
}

// cancelHeldFills stops held fills so they release their connections.
func (db *DB) cancelHeldFills() {
	db.analyticsKept.CancelHeld()
}

func (db *DB) tryAcquireBulkRead() (func(), bool) {
	return db.bulkReads.tryAcquire(bulkReadSlots)
}

func (db *DB) acquireBulkRead(ctx context.Context) (func(), error) {
	return db.bulkReads.acquire(ctx, bulkReadSlots, true)
}

func (db *DB) acquireFTSLane(ctx context.Context) (func(), error) {
	return db.ftsSearches.acquire(ctx, ftsSearchSlots, false)
}

func (db *DB) acquireContentScanLane(ctx context.Context) (func(), error) {
	return db.contentScans.acquire(ctx, contentScanSlots, true)
}

// TryHoldContentScanSlotForTest holds a content scan slot until released.
func (db *DB) TryHoldContentScanSlotForTest() (func(), bool) {
	return db.contentScans.tryAcquire(contentScanSlots)
}

// Open creates or opens a SQLite database at the given path.
// It configures WAL mode and returns a DB with separate
// writer and reader connections.
//
// If an existing database has an outdated schema (missing required
// legacy columns), those columns are added before schema indexes
// are initialized. The database is then marked for a non-destructive
// re-sync so the new fields are populated without losing archived data.
// If the schema is current but the data version is stale, the database
// is also preserved and marked for a re-sync on the next cycle.
func Open(ctx context.Context, path string) (*DB, error) {
	return OpenWithArchiveContent(ctx, path, config.ArchiveContentFull)
}

// OpenWithArchiveContent opens an archive under a storage policy. The policy
// is active before startup migrations run so they cannot reinterpret
// classifications whose source text was discarded.
func OpenWithArchiveContent(
	ctx context.Context, path string, policy config.ArchiveContent,
) (*DB, error) {
	return OpenWithProgress(ctx, path, policy, nil)
}

// OpenProgress describes database startup work or a required archive rebuild.
type OpenProgress struct {
	Detail         string
	ResyncRequired bool
}

// OpenProgressFunc reports database startup stages and completed work.
// Callbacks run synchronously and must not write to the archive.
type OpenProgressFunc func(OpenProgress)

func (progress OpenProgressFunc) report(detail string) {
	if progress != nil {
		progress(OpenProgress{Detail: detail})
	}
}

// OpenWithProgress opens an archive under a storage policy and reports schema,
// index, and migration work. A nil callback disables progress reporting.
func OpenWithProgress(
	ctx context.Context, path string, policy config.ArchiveContent, progress OpenProgressFunc, opts ...OpenOption,
) (*DB, error) {
	return open(ctx, path, openOptions{backgroundMaintenance: true}, policy, progress, opts...)
}

// OpenDaemonWithProgress defers search index repair, pull request link
// backfill, and archive-scale index/backfill maintenance until the daemon
// listens.
func OpenDaemonWithProgress(
	ctx context.Context, path string, policy config.ArchiveContent, progress OpenProgressFunc, opts ...OpenOption,
) (*DB, error) {
	return open(ctx, path, openOptions{
		backgroundMaintenance:        true,
		deferMessageFTSRepair:        true,
		deferToolIndex:               true,
		deferPRLinksBackfill:         true,
		deferMaintenance:             true,
		deferRepositoryProjectRepair: true,
	}, policy, progress, opts...)
}

// OpenIsolated opens an archive without starting long-running database
// maintenance. Short-lived, isolated workflows must close the returned DB.
func OpenIsolated(ctx context.Context, path string) (*DB, error) {
	return open(ctx, path, openOptions{}, config.ArchiveContentFull, nil)
}

// OpenIsolatedContext is OpenIsolated with cooperative cancellation between
// database initialization phases. The returned database must be closed.
func OpenIsolatedContext(ctx context.Context, path string) (*DB, error) {
	return open(ctx, path, openOptions{}, config.ArchiveContentFull, nil)
}

// OpenIsolatedWithArchiveContent is OpenIsolatedContext under a storage
// policy. The policy is active before startup migrations run, so a usage-only
// archive keeps classifications whose source text was discarded.
func OpenIsolatedWithArchiveContent(
	ctx context.Context, path string, policy config.ArchiveContent,
) (*DB, error) {
	return open(ctx, path, openOptions{}, policy, nil)
}

// OpenForRepositoryProjectRepair opens an archive for an explicit, possibly
// scoped repair. Other migrations still run, but automatic repository repair
// waits for the next normal writable open so it cannot exceed the caller's
// scope or consume changes before RepairRepositoryProjects reports them.
// The caller must hold exclusive archive ownership and close the returned DB.
func OpenForRepositoryProjectRepair(
	ctx context.Context, path string, policy config.ArchiveContent, opts ...OpenOption,
) (*DB, error) {
	return open(ctx, path, openOptions{deferRepositoryProjectRepair: true}, policy, nil, opts...)
}

// OpenFreshIsolatedContext initializes a current-schema archive in an empty,
// pre-created regular file without running historical migrations or backfills.
// Short-lived workflows that own and rebuild their scratch archive use this
// path so their deadline covers every initialization operation they require.
func OpenFreshIsolatedContext(ctx context.Context, path string) (*DB, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return nil, fmt.Errorf("checking fresh database file: %w", err)
	}
	if !info.Mode().IsRegular() || info.Size() != 0 {
		return nil, errors.New("fresh database file must be an empty regular file")
	}
	return openFreshIsolated(ctx, path, "", "")
}

func openFreshIsolated(ctx context.Context, path, writerDSN, readerDSN string) (*DB, error) {
	d, err := openAndInitDSN(ctx, path, false, openOptions{}, nil, writerDSN, readerDSN)
	if err != nil {
		return nil, err
	}
	closeOnError := func(err error) (*DB, error) {
		return nil, errors.Join(err, d.CloseContext(ctx))
	}
	d.mu.Lock()
	_, err = d.getWriter().ExecContext(ctx, "ALTER TABLE sessions ADD COLUMN tools_generation TEXT")
	if err == nil {
		_, err = d.getWriter().ExecContext(ctx, "ALTER TABLE sessions ADD COLUMN trends_generation TEXT")
	}
	if err == nil {
		_, err = d.getWriter().ExecContext(ctx, trendsGenerationSchemaSQL)
	}
	if err == nil {
		_, err = d.getWriter().ExecContext(ctx, usageGenerationSchemaSQL)
	}
	if err == nil {
		_, err = d.getWriter().ExecContext(ctx, toolsGenerationSchemaSQL)
	}
	if err == nil {
		_, err = d.getWriter().ExecContext(ctx, sessionPRLinksTriggersSQL)
	}
	if err == nil {
		_, err = d.getWriter().ExecContext(ctx, sessionClassificationJournalTriggerSQL)
	}
	if err == nil {
		_, err = d.getWriter().ExecContext(ctx, usageChangeJournalTriggerSQL)
	}
	if err == nil {
		_, err = d.getWriter().ExecContext(ctx, dashboardGenerationTriggerSQL)
	}
	if err == nil {
		_, err = d.getWriter().ExecContext(ctx, secretScanCandidateIndexSQL)
	}
	if err == nil {
		err = ensureConversationSchemaLocked(ctx, d.getWriter())
	}
	if err == nil {
		// Date-bounded usage reads name these indexes, and a read-only open
		// requires them. schema.sql cannot create them, because it runs
		// before older archives gain the columns they cover.
		err = ensureUsageIndexesLocked(ctx, d.getWriter())
	}
	if err == nil {
		_, err = d.getWriter().ExecContext(ctx, sourceFreshnessIndexSQL)
	}
	if err == nil {
		err = d.ensureUsageEventsSchemaLocked(ctx, d.getWriter())
	}
	d.mu.Unlock()
	if err != nil {
		return closeOnError(fmt.Errorf("initializing fresh archive triggers, indexes, and export state: %w", err))
	}
	if _, err := d.GetOrCreateDatabaseID(ctx); err != nil {
		return closeOnError(fmt.Errorf("initializing database id: %w", err))
	}
	if _, err := d.GetOrCreateArchiveID(ctx); err != nil {
		return closeOnError(fmt.Errorf("initializing archive id: %w", err))
	}
	if _, err := d.GetOrCreateArchiveSalt(ctx); err != nil {
		return closeOnError(fmt.Errorf("initializing archive salt: %w", err))
	}
	if err := d.EnsureProjectIdentityBackfillQueued(ctx); err != nil {
		return closeOnError(fmt.Errorf("queueing project identity backfill: %w", err))
	}
	if err := d.setDataVersion(ctx); err != nil {
		return closeOnError(fmt.Errorf("setting data version: %w", err))
	}
	return d, nil
}

// OpenEmptyReadOnly creates an ephemeral, read-only empty archive in memory
// without touching disk. Hosted mode uses it when no local sessions.db exists.
func OpenEmptyReadOnly(ctx context.Context) (*DB, error) {
	name := fmt.Sprintf("hosted-empty-%d", emptyArchiveSequence.Add(1))
	writerDSN := "file:/" + name + "?vfs=memdb&_foreign_keys=on"
	readerDSN := "file:/" + name + "?vfs=memdb&mode=ro&_foreign_keys=on&_stmt_cache_size=64"
	d, err := openFreshIsolated(ctx, name, writerDSN, readerDSN)
	if err != nil {
		return nil, err
	}
	if err := d.RebuildBulkImportIndexes(ctx); err != nil {
		_ = d.Close()
		return nil, err
	}
	if _, err := d.getWriter().ExecContext(ctx, "PRAGMA query_only=ON"); err != nil {
		_ = d.Close()
		return nil, err
	}
	d.readOnly = true
	d.UseTemporaryUsageCache()
	return d, nil
}

// UseTemporaryUsageCache directs derived usage caches into a temporary file
// instead of creating cache databases or leases beside the archive. Call it
// before the first usage query; generations already opened keep their storage.
func (db *DB) UseTemporaryUsageCache() {
	db.usageCache.mu.Lock()
	defer db.usageCache.mu.Unlock()
	db.usageCache.temporaryOnly = true
}

var emptyArchiveSequence atomic.Uint64

// OpenOption configures writable archive initialization and startup migrations.
type OpenOption func(*openOptions)

type openOptions struct {
	backgroundMaintenance        bool
	deferRepositoryProjectRepair bool
	deferMessageFTSRepair        bool
	deferToolIndex               bool
	deferPRLinksBackfill         bool
	deferMaintenance             bool
	configuredWorktreeRules      []worktree.Rule
	adoptArchiveOwnership        func(context.Context, *DB) error
}

// WithDeferredToolIndex leaves tool index building to a background owner.
func WithDeferredToolIndex() OpenOption {
	return func(options *openOptions) { options.deferToolIndex = true }
}

// WithEagerRepositoryProjectRepair runs repository project repair during open
// even when using OpenDaemonWithProgress (used by background sync workers that
// already run off the daemon's HTTP readiness path).
func WithEagerRepositoryProjectRepair() OpenOption {
	return func(options *openOptions) { options.deferRepositoryProjectRepair = false }
}

func open(
	ctx context.Context, path string,
	options openOptions, policy config.ArchiveContent,
	progress OpenProgressFunc, opts ...OpenOption,
) (*DB, error) {
	for _, opt := range opts {
		opt(&options)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := checkSimpleFTSRuntimeConfig(); err != nil {
		return nil, err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("creating db directory: %w", err)
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	progress.report("Opening database")
	schemaRepairNeeded, dataStale, _, err := probeDatabase(ctx, path, false)
	if err != nil {
		return nil, fmt.Errorf("checking database: %w", err)
	}
	if (dataStale || schemaRepairNeeded) && progress != nil {
		progress(OpenProgress{
			Detail: "Database upgrade requires full resync", ResyncRequired: true,
		})
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	d, err := openAndInit(ctx, path, schemaRepairNeeded, options, progress)
	if err != nil {
		return nil, err
	}
	d.SetArchiveContent(policy)
	closeOnError := func(err error) (*DB, error) {
		if _, bounded := ctx.Deadline(); bounded {
			return nil, errors.Join(err, d.CloseContext(ctx))
		}
		return nil, errors.Join(err, d.Close())
	}

	if err := ctx.Err(); err != nil {
		return closeOnError(err)
	}
	if err := d.migrateColumns(ctx, progress, options.deferMessageFTSRepair, options.deferMaintenance); err != nil {
		return closeOnError(fmt.Errorf("migrating columns: %w", err))
	}
	progress.report("Finalizing database setup")
	if err := ctx.Err(); err != nil {
		return closeOnError(err)
	}
	if _, err := d.GetOrCreateDatabaseID(ctx); err != nil {
		return closeOnError(fmt.Errorf("initializing database id: %w", err))
	}
	if err := ctx.Err(); err != nil {
		return closeOnError(err)
	}
	if _, err := d.GetOrCreateArchiveID(ctx); err != nil {
		return closeOnError(fmt.Errorf("initializing archive id: %w", err))
	}
	if err := ctx.Err(); err != nil {
		return closeOnError(err)
	}
	if _, err := d.GetOrCreateArchiveSalt(ctx); err != nil {
		return closeOnError(fmt.Errorf("initializing archive salt: %w", err))
	}
	if err := ctx.Err(); err != nil {
		return closeOnError(err)
	}
	if err := d.EnsureProjectIdentityBackfillQueued(ctx); err != nil {
		return closeOnError(fmt.Errorf("queueing project identity backfill: %w", err))
	}

	if options.adoptArchiveOwnership != nil {
		if err := options.adoptArchiveOwnership(ctx, d); err != nil {
			return closeOnError(err)
		}
	}
	if err := d.BindConfiguredWorktreeMappings(ctx, options.configuredWorktreeRules); err != nil {
		return closeOnError(err)
	}
	// Repairing without the config rules could rename the sessions they
	// label, so wait for an open that knows the archive's local machine.
	unboundRules := len(options.configuredWorktreeRules) > 0 && !d.ConfiguredWorktreeMappingsBound()
	if !unboundRules {
		if options.deferRepositoryProjectRepair {
			if options.deferMaintenance {
				d.deferredRepositoryProjects.Store(true)
			}
		} else if err := d.migrateRepositoryProjects(ctx, progress); err != nil {
			return closeOnError(fmt.Errorf("repairing repository project names: %w", err))
		}
	}

	if dataStale || schemaRepairNeeded {
		// The old archive stays readable during a full rebuild, so its PR
		// index must be ready even while its data version remains unchanged.
		if err := d.Update(ctx, func(tx *sql.Tx) error {
			return backfillSessionPRLinksTx(ctx, tx)
		}); err != nil {
			return closeOnError(fmt.Errorf("backfilling session PR links: %w", err))
		}
		d.dataStale.Store(true)
		log.Printf(
			"database upgrade requires full resync",
		)
	} else {
		// Scoped upgrades leave affected rows stale for ordinary sync retries.
		if err := ctx.Err(); err != nil {
			return closeOnError(err)
		}
		if err := d.setDataVersionWithOptions(ctx, options.deferPRLinksBackfill); err != nil {
			return closeOnError(fmt.Errorf("setting data version: %w", err))
		}
		if err := d.preparePRLinksBackfill(ctx, progress, options.deferPRLinksBackfill); err != nil {
			return closeOnError(fmt.Errorf("backfilling pull request links: %w", err))
		}
	}

	if err := d.prepareToolIndexLocked(ctx, progress, options.deferToolIndex); err != nil {
		return closeOnError(fmt.Errorf("preparing tool search index: %w", err))
	}
	if err := ctx.Err(); err != nil {
		return closeOnError(err)
	}
	return d, nil
}

func (db *DB) prepareToolIndexLocked(ctx context.Context, progress OpenProgressFunc, deferBuild bool) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	w := db.getWriter()
	pending, err := prepareToolSubstringIndex(ctx, w)
	if err != nil || !pending {
		return err
	}
	if !deferBuild {
		progress.report("Building tool search index")
		log.Print("building SQLite tool search index; scanning tool text")
		builder := newToolSubstringBuilder()
		for {
			done, err := buildToolSubstringBatch(ctx, w, builder)
			if err != nil {
				return err
			}
			if done {
				return nil
			}
		}
	}
	db.queueToolIndexRepair()
	return nil
}

func (db *DB) queueToolIndexRepair() {
	db.toolSubstringRepairPending.Store(true)
	select {
	case db.searchRepairQueued <- struct{}{}:
	default:
	}
}

// SearchRepairQueued signals that background search repair has work.
func (db *DB) SearchRepairQueued() <-chan struct{} { return db.searchRepairQueued }

// QueueToolIndexRepair discovers tool index work left by a worker.
func (db *DB) QueueToolIndexRepair(ctx context.Context) error {
	return db.retryToolIndexRepairOnError(db.prepareToolIndexLocked(ctx, nil, true))
}

// retryToolIndexRepairOnError hands failed discovery to the repair loop, which
// retries it with backoff.
func (db *DB) retryToolIndexRepairOnError(err error) error {
	if err != nil {
		db.queueToolIndexRepair()
	}
	return err
}

const projectIdentityRevisionSchemaSQL = `
CREATE TABLE IF NOT EXISTS project_identity_observation_changes (
    project     TEXT NOT NULL,
    machine     TEXT NOT NULL,
    root_path   TEXT NOT NULL DEFAULT '',
    git_remote  TEXT NOT NULL DEFAULT '',
    revision    INTEGER NOT NULL,
    deleted     INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (project, machine, root_path, git_remote)
);
CREATE INDEX IF NOT EXISTS idx_project_identity_observation_changes_revision
    ON project_identity_observation_changes(revision);
CREATE TABLE IF NOT EXISTS session_project_identity_snapshot_changes (
    session_id  TEXT NOT NULL,
    project     TEXT NOT NULL,
    revision    INTEGER NOT NULL,
    deleted     INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (session_id, project)
);
CREATE INDEX IF NOT EXISTS idx_session_project_identity_snapshot_changes_revision
    ON session_project_identity_snapshot_changes(revision);
DROP TRIGGER IF EXISTS trg_project_identity_observations_revision_insert;
DROP TRIGGER IF EXISTS trg_project_identity_observations_revision_update;
DROP TRIGGER IF EXISTS trg_project_identity_observations_revision_delete;
DROP TRIGGER IF EXISTS trg_session_project_identity_snapshots_revision_insert;
DROP TRIGGER IF EXISTS trg_session_project_identity_snapshots_revision_update;
DROP TRIGGER IF EXISTS trg_session_project_identity_snapshots_revision_delete;
CREATE TRIGGER IF NOT EXISTS trg_project_identity_observations_revision_insert
AFTER INSERT ON project_identity_observations BEGIN
    INSERT INTO archive_metadata (key, value) VALUES ('project_identity_publication_revision', '1')
    ON CONFLICT(key) DO UPDATE SET value = CAST(value AS INTEGER) + 1,
        updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now');
    INSERT INTO project_identity_observation_changes (
        project, machine, root_path, git_remote, revision, deleted
    ) VALUES (
        NEW.project, NEW.machine, NEW.root_path, NEW.git_remote,
        (SELECT CAST(value AS INTEGER) FROM archive_metadata
         WHERE key = 'project_identity_publication_revision'), 0
    ) ON CONFLICT(project, machine, root_path, git_remote) DO UPDATE SET
        revision = excluded.revision, deleted = 0;
END;
CREATE TRIGGER IF NOT EXISTS trg_project_identity_observations_revision_update
AFTER UPDATE ON project_identity_observations BEGIN
    INSERT INTO archive_metadata (key, value) VALUES ('project_identity_publication_revision', '1')
    ON CONFLICT(key) DO UPDATE SET value = CAST(value AS INTEGER) + 1,
        updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now');
    INSERT INTO project_identity_observation_changes (
        project, machine, root_path, git_remote, revision, deleted
    ) VALUES (
        OLD.project, OLD.machine, OLD.root_path, OLD.git_remote,
        (SELECT CAST(value AS INTEGER) FROM archive_metadata
         WHERE key = 'project_identity_publication_revision'), 1
    ) ON CONFLICT(project, machine, root_path, git_remote) DO UPDATE SET
        revision = excluded.revision, deleted = 1;
    INSERT INTO project_identity_observation_changes (
        project, machine, root_path, git_remote, revision, deleted
    ) VALUES (
        NEW.project, NEW.machine, NEW.root_path, NEW.git_remote,
        (SELECT CAST(value AS INTEGER) FROM archive_metadata
         WHERE key = 'project_identity_publication_revision'), 0
    ) ON CONFLICT(project, machine, root_path, git_remote) DO UPDATE SET
        revision = excluded.revision, deleted = 0;
END;
CREATE TRIGGER IF NOT EXISTS trg_project_identity_observations_revision_delete
AFTER DELETE ON project_identity_observations BEGIN
    INSERT INTO archive_metadata (key, value) VALUES ('project_identity_publication_revision', '1')
    ON CONFLICT(key) DO UPDATE SET value = CAST(value AS INTEGER) + 1,
        updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now');
    INSERT INTO project_identity_observation_changes (
        project, machine, root_path, git_remote, revision, deleted
    ) VALUES (
        OLD.project, OLD.machine, OLD.root_path, OLD.git_remote,
        (SELECT CAST(value AS INTEGER) FROM archive_metadata
         WHERE key = 'project_identity_publication_revision'), 1
    ) ON CONFLICT(project, machine, root_path, git_remote) DO UPDATE SET
        revision = excluded.revision, deleted = 1;
END;
CREATE TRIGGER IF NOT EXISTS trg_session_project_identity_snapshots_revision_insert
AFTER INSERT ON session_project_identity_snapshots BEGIN
    INSERT INTO archive_metadata (key, value) VALUES ('project_identity_publication_revision', '1')
    ON CONFLICT(key) DO UPDATE SET value = CAST(value AS INTEGER) + 1,
        updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now');
    INSERT INTO session_project_identity_snapshot_changes (
        session_id, project, revision, deleted
    ) VALUES (
        NEW.session_id, NEW.project,
        (SELECT CAST(value AS INTEGER) FROM archive_metadata
         WHERE key = 'project_identity_publication_revision'), 0
    ) ON CONFLICT(session_id, project) DO UPDATE SET
        revision = excluded.revision, deleted = 0;
END;
CREATE TRIGGER IF NOT EXISTS trg_session_project_identity_snapshots_revision_update
AFTER UPDATE ON session_project_identity_snapshots BEGIN
    INSERT INTO archive_metadata (key, value) VALUES ('project_identity_publication_revision', '1')
    ON CONFLICT(key) DO UPDATE SET value = CAST(value AS INTEGER) + 1,
        updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now');
    INSERT INTO session_project_identity_snapshot_changes (
        session_id, project, revision, deleted
    ) VALUES (
        OLD.session_id, OLD.project,
        (SELECT CAST(value AS INTEGER) FROM archive_metadata
         WHERE key = 'project_identity_publication_revision'), 1
    ) ON CONFLICT(session_id, project) DO UPDATE SET
        revision = excluded.revision, deleted = 1;
    INSERT INTO session_project_identity_snapshot_changes (
        session_id, project, revision, deleted
    ) VALUES (
        NEW.session_id, NEW.project,
        (SELECT CAST(value AS INTEGER) FROM archive_metadata
         WHERE key = 'project_identity_publication_revision'), 0
    ) ON CONFLICT(session_id, project) DO UPDATE SET
        revision = excluded.revision, deleted = 0;
END;
CREATE TRIGGER IF NOT EXISTS trg_session_project_identity_snapshots_revision_delete
AFTER DELETE ON session_project_identity_snapshots BEGIN
    INSERT INTO archive_metadata (key, value) VALUES ('project_identity_publication_revision', '1')
    ON CONFLICT(key) DO UPDATE SET value = CAST(value AS INTEGER) + 1,
        updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now');
    INSERT INTO session_project_identity_snapshot_changes (
        session_id, project, revision, deleted
    ) VALUES (
        OLD.session_id, OLD.project,
        (SELECT CAST(value AS INTEGER) FROM archive_metadata
         WHERE key = 'project_identity_publication_revision'), 1
    ) ON CONFLICT(session_id, project) DO UPDATE SET
        revision = excluded.revision, deleted = 1;
END;
`

const projectIdentitySnapshotInvariantSchemaSQL = `
CREATE TRIGGER IF NOT EXISTS trg_sessions_create_project_identity_snapshot
AFTER INSERT ON sessions BEGIN
    INSERT INTO session_project_identity_snapshots (
        session_id, project, machine, root_path, worktree_relationship,
        checkout_state, git_branch, remote_resolution, observed_at
    ) VALUES (
        NEW.id, NEW.project, NEW.machine, NEW.cwd, 'unknown',
        CASE WHEN NEW.git_branch != '' THEN 'branch' ELSE 'unknown' END,
        NEW.git_branch, 'unknown', strftime('%Y-%m-%dT%H:%M:%fZ','now')
    ) ON CONFLICT(session_id) DO NOTHING;
END;
`

const exportIdentitySchemaSQL = `
CREATE TABLE IF NOT EXISTS archive_metadata (
    key        TEXT PRIMARY KEY,
    value      TEXT NOT NULL,
    created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
    updated_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
);

CREATE TABLE IF NOT EXISTS project_identity_observations (
    session_id         TEXT NOT NULL DEFAULT '',
    source_archive_id   TEXT NOT NULL DEFAULT '',
    source_archive_salt TEXT NOT NULL DEFAULT '',
    project            TEXT NOT NULL,
    machine            TEXT NOT NULL,
    root_path          TEXT NOT NULL DEFAULT '',
    git_remote         TEXT NOT NULL DEFAULT '',
    git_remote_name    TEXT NOT NULL DEFAULT '',
    repository_path    TEXT NOT NULL DEFAULT '',
    worktree_name      TEXT NOT NULL DEFAULT '',
    worktree_root_path TEXT NOT NULL DEFAULT '',
    worktree_relationship TEXT NOT NULL DEFAULT 'unknown',
    checkout_state     TEXT NOT NULL DEFAULT 'unknown',
    git_branch         TEXT NOT NULL DEFAULT '',
    remote_resolution  TEXT NOT NULL DEFAULT 'unknown',
    remote_candidate_count INTEGER NOT NULL DEFAULT 0,
    observed_at        TEXT NOT NULL,
    normalized_remote  TEXT NOT NULL DEFAULT '',
    key_source         TEXT NOT NULL DEFAULT '',
    key                TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (project, machine, root_path, git_remote)
);

CREATE INDEX IF NOT EXISTS idx_project_identity_observations_project
    ON project_identity_observations(project);

CREATE TABLE IF NOT EXISTS session_project_identity_snapshots (
    session_id         TEXT PRIMARY KEY,
    project            TEXT NOT NULL,
    machine            TEXT NOT NULL,
    root_path          TEXT NOT NULL DEFAULT '',
    git_remote         TEXT NOT NULL DEFAULT '',
    git_remote_name    TEXT NOT NULL DEFAULT '',
    recorded_git_remote TEXT NOT NULL DEFAULT '',
    repository_path    TEXT NOT NULL DEFAULT '',
    worktree_name      TEXT NOT NULL DEFAULT '',
    worktree_root_path TEXT NOT NULL DEFAULT '',
    worktree_relationship TEXT NOT NULL DEFAULT 'unknown',
    checkout_state     TEXT NOT NULL DEFAULT 'unknown',
    git_branch         TEXT NOT NULL DEFAULT '',
    remote_resolution  TEXT NOT NULL DEFAULT 'unknown',
    remote_candidate_count INTEGER NOT NULL DEFAULT 0,
    observed_at        TEXT NOT NULL,
    normalized_remote  TEXT NOT NULL DEFAULT '',
    key_source         TEXT NOT NULL DEFAULT '',
    key                TEXT NOT NULL DEFAULT '',
    path_exact         INTEGER NOT NULL DEFAULT 0,
    FOREIGN KEY (session_id) REFERENCES sessions(id) ON DELETE CASCADE
);

CREATE INDEX IF NOT EXISTS idx_session_project_identity_snapshots_evidence
    ON session_project_identity_snapshots(
        machine, root_path, git_remote, observed_at DESC, session_id
    );
CREATE INDEX IF NOT EXISTS idx_session_project_identity_snapshots_root_obs
    ON session_project_identity_snapshots(
        machine, root_path, observed_at DESC
    ) WHERE root_path != '';
CREATE INDEX IF NOT EXISTS idx_session_project_identity_snapshots_repo
    ON session_project_identity_snapshots(
        machine, repository_path, observed_at DESC
    ) WHERE repository_path != '';

CREATE TABLE IF NOT EXISTS background_migrations (
    name            TEXT PRIMARY KEY,
    state           TEXT NOT NULL,
    total_items     INTEGER NOT NULL DEFAULT 0,
    completed_items INTEGER NOT NULL DEFAULT 0,
    last_error      TEXT NOT NULL DEFAULT '',
    started_at      TEXT,
    updated_at      TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
    completed_at    TEXT
);` + projectIdentityRevisionSchemaSQL + projectIdentitySnapshotInvariantSchemaSQL + cursorAccountPollsSchemaSQL + `
CREATE INDEX IF NOT EXISTS idx_cursor_account_polls_hour ON cursor_account_polls(hour_start);`

const sessionStartCwdMigrationSQL = "ALTER TABLE sessions ADD COLUMN start_cwd TEXT NOT NULL DEFAULT ''"

var exportIdentityColumnMigrations = []schemaColumnMigration{
	{"sessions", "start_cwd", sessionStartCwdMigrationSQL},
	{"cursor_usage_events", "account_user_id", "ALTER TABLE cursor_usage_events ADD COLUMN account_user_id TEXT NOT NULL DEFAULT ''"},
	{"cursor_usage_events", "account_polled_at", "ALTER TABLE cursor_usage_events ADD COLUMN account_polled_at TEXT NOT NULL DEFAULT ''"},
	{"cursor_usage_events", "conversation_id", "ALTER TABLE cursor_usage_events ADD COLUMN conversation_id TEXT NOT NULL DEFAULT ''"},
	{"cursor_usage_events", "cache_source_id", "ALTER TABLE cursor_usage_events ADD COLUMN cache_source_id INTEGER"},
	{"project_identity_observations", "session_id", "ALTER TABLE project_identity_observations ADD COLUMN session_id TEXT NOT NULL DEFAULT ''"},
	{"project_identity_observations", "source_archive_id", "ALTER TABLE project_identity_observations ADD COLUMN source_archive_id TEXT NOT NULL DEFAULT ''"},
	{"project_identity_observations", "source_archive_salt", "ALTER TABLE project_identity_observations ADD COLUMN source_archive_salt TEXT NOT NULL DEFAULT ''"},
	{"project_identity_observations", "repository_path", "ALTER TABLE project_identity_observations ADD COLUMN repository_path TEXT NOT NULL DEFAULT ''"},
	{"project_identity_observations", "worktree_relationship", "ALTER TABLE project_identity_observations ADD COLUMN worktree_relationship TEXT NOT NULL DEFAULT 'unknown'"},
	{"project_identity_observations", "checkout_state", "ALTER TABLE project_identity_observations ADD COLUMN checkout_state TEXT NOT NULL DEFAULT 'unknown'"},
	{"project_identity_observations", "git_branch", "ALTER TABLE project_identity_observations ADD COLUMN git_branch TEXT NOT NULL DEFAULT ''"},
	{"project_identity_observations", "remote_resolution", "ALTER TABLE project_identity_observations ADD COLUMN remote_resolution TEXT NOT NULL DEFAULT 'unknown'"},
	{"project_identity_observations", "remote_candidate_count", "ALTER TABLE project_identity_observations ADD COLUMN remote_candidate_count INTEGER NOT NULL DEFAULT 0"},
	{"session_project_identity_snapshots", "recorded_git_remote", "ALTER TABLE session_project_identity_snapshots ADD COLUMN recorded_git_remote TEXT NOT NULL DEFAULT ''"},
	{"session_project_identity_snapshots", "path_exact", "ALTER TABLE session_project_identity_snapshots ADD COLUMN path_exact INTEGER NOT NULL DEFAULT 0"},
}

var exportIdentityUpgradeTables = map[string]struct{}{
	"sessions":                           {},
	"cursor_usage_events":                {},
	"cursor_account_polls":               {},
	"archive_metadata":                   {},
	"background_migrations":              {},
	"project_identity_observations":      {},
	"session_project_identity_snapshots": {},
}

func exportSchemaUpgradeTarget(err error) (*SchemaUpgradeRequiredError, bool) {
	target, hasTarget := errors.AsType[*SchemaUpgradeRequiredError](err)
	if !hasTarget {
		return nil, false
	}
	_, ok := exportIdentityUpgradeTables[target.Table]
	return target, ok
}

func exportSchemaUpgradeEligible(
	ctx context.Context, tx *sql.Tx, target *SchemaUpgradeRequiredError,
) (bool, error) {
	var tableExists bool
	if err := tx.QueryRowContext(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = ?
		)`, target.Table).Scan(&tableExists); err != nil {
		return false, fmt.Errorf("checking export schema eligibility: %w", err)
	}
	if !tableExists {
		return true, nil
	}
	for _, migration := range exportIdentityColumnMigrations {
		if migration.table == target.Table && migration.column == target.Column {
			return true, nil
		}
	}
	return false, nil
}

// UpgradeExportSchemaInPlace applies only the additive identity schema needed
// by daemonless exports. Other schema gaps still require the normal writable
// daemon migration or rebuild path.
func UpgradeExportSchemaInPlace(ctx context.Context, path string, cause error) (retErr error) {
	target, ok := exportSchemaUpgradeTarget(cause)
	if !ok {
		return fmt.Errorf("schema gap is not eligible for export upgrade: %w", cause)
	}
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("checking database for schema upgrade: %w", err)
	}
	if info.Size() == 0 {
		return fmt.Errorf("upgrading database schema: %s is empty", path)
	}

	writer, err := sql.Open(sqliteArchiveDriverName, makeDSN(path, false))
	if err != nil {
		return fmt.Errorf("opening schema upgrade writer: %w", err)
	}
	defer func() {
		if closeErr := writer.Close(); closeErr != nil {
			retErr = errors.Join(retErr,
				fmt.Errorf("closing schema upgrade writer: %w", closeErr))
		}
	}()
	writer.SetMaxOpenConns(1)
	if err := writer.PingContext(ctx); err != nil {
		return fmt.Errorf("opening schema upgrade writer: %w", err)
	}

	tx, err := writer.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("starting schema upgrade transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	eligible, err := exportSchemaUpgradeEligible(ctx, tx, target)
	if err != nil {
		return err
	}
	if !eligible {
		return fmt.Errorf("schema gap is not eligible for export upgrade: %w", cause)
	}
	if _, err := tx.ExecContext(ctx, exportIdentitySchemaSQL); err != nil {
		return fmt.Errorf("initializing export identity schema: %w", err)
	}
	if _, err := make(migrationColumns).applyColumnMigrations(
		exportIdentityColumnMigrations,
		func(query string, args ...any) rowScanner {
			return tx.QueryRowContext(ctx, query, args...)
		},
		func(query string, args ...any) (sql.Result, error) {
			return tx.ExecContext(ctx, query, args...)
		},
		nil,
	); err != nil {
		return err
	}
	if err := initializeSchemaUpgradeMetadata(ctx, tx); err != nil {
		return err
	}
	if err := ensureProjectIdentityBackfillQueuedTx(
		ctx, tx,
	); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("committing schema upgrade: %w", err)
	}
	return nil
}

func initializeSchemaUpgradeMetadata(ctx context.Context, tx *sql.Tx) error {
	databaseID, err := newUUIDv4()
	if err != nil {
		return fmt.Errorf("generating database id: %w", err)
	}
	archiveID, err := newUUIDv4()
	if err != nil {
		return fmt.Errorf("generating archive id: %w", err)
	}
	random := make([]byte, 32)
	if _, err := rand.Read(random); err != nil {
		return fmt.Errorf("generating archive salt: %w", err)
	}
	for _, entry := range []struct {
		key   string
		value string
	}{
		{archiveMetadataDatabaseIDKey, databaseID},
		{archiveMetadataArchiveIDKey, archiveID},
		{archiveMetadataArchiveSaltKey, hex.EncodeToString(random)},
	} {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO archive_metadata (key, value)
			VALUES (?, ?)
			ON CONFLICT(key) DO UPDATE SET
				value = excluded.value,
				updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
			WHERE trim(archive_metadata.value) = ''`,
			entry.key, entry.value,
		); err != nil {
			return fmt.Errorf("initializing archive metadata %s: %w",
				entry.key, err)
		}
	}
	return nil
}

// OpenReadOnly opens an existing SQLite database without running migrations or
// any writable initialization. It is intended for cold CLI reads and recovery
// cases where another process may own writable access to the archive.
func OpenReadOnly(ctx context.Context, path string) (*DB, error) {
	if err := checkSimpleFTSRuntimeConfig(); err != nil {
		return nil, err
	}
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf(
				"opening read-only database: %w", err,
			)
		}
		return nil, fmt.Errorf(
			"checking read-only database: %w", err,
		)
	}
	if info.Size() == 0 {
		return nil, fmt.Errorf(
			"opening read-only database: %s is empty", path,
		)
	}

	reader, err := sql.Open(sqliteArchiveDriverName, makeDSN(path, true))
	if err != nil {
		return nil, fmt.Errorf("opening read-only reader: %w", err)
	}
	configureReaderPool(reader)
	if err := reader.PingContext(ctx); err != nil {
		reader.Close()
		return nil, fmt.Errorf("opening read-only reader: %w", err)
	}

	if err := checkReadOnlySchemaCompatibility(ctx, reader); err != nil {
		reader.Close()
		return nil, err
	}
	schemaStale, dataStale, fullRebuild, pending, err := probeDatabaseConn(ctx, reader, true)
	if err != nil {
		reader.Close()
		return nil, fmt.Errorf(
			"checking read-only database: %w", err,
		)
	}
	if schemaStale {
		reader.Close()
		return nil, errors.New("opening read-only database: schema is stale or incomplete")
	}
	db := &DB{
		path: path, readOnly: true, scopedUpgradeReadable: pending && !fullRebuild,
		usageCache: newUsageCacheManager(path),
		usageKept:  newDailyUsageMemo(),
	}
	db.dataStale.Store(dataStale)
	db.usageCache.attachArchive(db)
	db.reader.Store(reader)
	db.cursorSecret = make([]byte, 32)
	if _, err := rand.Read(db.cursorSecret); err != nil {
		reader.Close()
		return nil, fmt.Errorf(
			"generating cursor secret: %w", err,
		)
	}
	return db, nil
}

var readOnlyRequiredTables = []string{
	"branch_pushes",
	"cursor_account_polls",
	"commit_trailers",
	"commit_links",
	"sessions",
	"messages",
	"stats",
	"usage_events",
	"session_plan_usage",
	"session_usage_totals",
	"codex_cloud_accounts",
	"tool_calls",
	"tool_result_events",
	"image_text_cache",
	"image_text_occurrences",
	"insights",
	"pinned_messages",
	"starred_sessions",
	"excluded_sessions",
	"worktree_project_mappings",
	"session_project_assignments",
	"session_labels",
	"session_pr_links",
	"session_external_parents",
	"session_push_receipts",
	"archive_metadata",
	"background_migrations",
	"project_identity_observations",
	"session_project_identity_snapshots",
	"pg_sync_state",
	"model_pricing",
	"model_pricing_bands",
	"genai_pricing",
	"pricing_meta",
	"secret_findings",
	"friction_digests",
	"friction_digest_sessions",
	"friction_patterns",
	"friction_issue_links",
	"friction_filing_state",
	"recall_entries",
	"recall_evidence",
	"recall_query_events",
	"recall_query_exposures",
	"recall_extract_generations",
	"recall_extract_progress",
	"artifact_export_queue",
	"artifact_publications",
	"artifact_publication_revisions",
	"artifact_checkpoint_heads",
	"artifact_checkpoint_floors",
	"artifact_import_queue",
	"artifact_import_attempt_generations",
	"artifact_peer_checkpoint_heads",
	"artifact_checkpoint_landings",
	"artifact_checkpoint_stages",
	"artifact_checkpoint_stage_sessions",
	"artifact_imported_sessions",
}

var (
	readOnlyRequiredSchemaOnce sync.Once
	readOnlyRequiredSchemaMap  map[string][]string
	errReadOnlyRequiredSchema  error
)

func readOnlyRequiredSchema(ctx context.Context) (map[string][]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// This immutable process-wide probe must not cache a caller cancellation.
	// Checks against each archive still use its open operation context.
	ctx = context.WithoutCancel(ctx)
	readOnlyRequiredSchemaOnce.Do(func() {
		conn, err := sql.Open(sqliteArchiveDriverName, ":memory:")
		if err != nil {
			errReadOnlyRequiredSchema = fmt.Errorf(
				"opening schema probe: %w", err,
			)
			return
		}
		defer conn.Close()
		if err := execSchemaBatches(ctx, conn.ExecContext); err != nil {
			errReadOnlyRequiredSchema = fmt.Errorf(
				"loading schema probe: %w", err,
			)
			return
		}
		schema, err := tableColumns(ctx, conn, readOnlyRequiredTables)
		if err != nil {
			errReadOnlyRequiredSchema = err
			return
		}
		for _, table := range readOnlyRequiredTables {
			if len(schema[table]) == 0 {
				errReadOnlyRequiredSchema = fmt.Errorf("schema table %s is missing", table)
				return
			}
		}
		readOnlyRequiredSchemaMap = schema
	})
	if errReadOnlyRequiredSchema != nil {
		return nil, errReadOnlyRequiredSchema
	}
	out := make(map[string][]string, len(readOnlyRequiredSchemaMap))
	for table, columns := range readOnlyRequiredSchemaMap {
		out[table] = append([]string(nil), columns...)
	}
	return out, nil
}

func columnNames(queryRow func(string, ...any) rowScanner, table string) ([]string, error) {
	var encoded []byte
	err := queryRow(`SELECT json_group_array(c.name ORDER BY c.cid)
 FROM sqlite_master AS t CROSS JOIN pragma_table_info(t.name) AS c
 WHERE t.type = 'table' AND t.name = ?`, table).Scan(&encoded)
	if err != nil {
		return nil, fmt.Errorf("checking table %s: %w", table, err)
	}
	var names []string
	if err := json.Unmarshal(encoded, &names); err != nil {
		return nil, fmt.Errorf("reading columns of %s: %w", table, err)
	}
	return names, nil
}

func tableColumns(ctx context.Context, conn *sql.DB, tables []string) (map[string][]string, error) {
	out := make(map[string][]string, len(tables))
	for _, table := range tables {
		columns, err := func() ([]string, error) {
			rows, err := conn.QueryContext(ctx, "SELECT name FROM pragma_table_info(?) ORDER BY cid", table)
			if err != nil {
				return nil, fmt.Errorf("reading schema %s: %w", table, err)
			}
			defer rows.Close()
			var columns []string
			for rows.Next() {
				var name string
				if err := rows.Scan(&name); err != nil {
					return nil, fmt.Errorf("reading schema %s: %w", table, err)
				}
				columns = append(columns, name)
			}
			if err := rows.Err(); err != nil {
				return nil, fmt.Errorf("reading schema %s: %w", table, err)
			}
			return columns, nil
		}()
		if err != nil {
			return nil, err
		}
		out[table] = columns
	}
	return out, nil
}

// SchemaUpgradeRequiredError reports that a read-only open failed because the
// on-disk archive needs a schema or data upgrade. The
// file is not corrupt: it was written by an older agentsview version and has
// not been migrated yet. Read-only opens never run migrations, so the archive
// can only be upgraded by a writable process (the daemon). Callers can detect
// this with IsSchemaUpgradeRequired and point the user at restarting the daemon
// so the migration runs. Missing columns keep the historical
// "schema missing <table>.<column>" wording.
type SchemaUpgradeRequiredError struct {
	Table       string
	Column      string
	Index       string
	DataVersion int
}

func (e *SchemaUpgradeRequiredError) Error() string {
	if e.DataVersion != 0 {
		return fmt.Sprintf("opening read-only database: archive needs data version %d", e.DataVersion)
	}
	if e.Index != "" {
		return "opening read-only database: schema missing index " + e.Index
	}
	return fmt.Sprintf(
		"opening read-only database: schema missing %s.%s",
		e.Table, e.Column,
	)
}

// IsSchemaUpgradeRequired reports whether err indicates a read-only open failed
// because the archive predates this binary's schema and needs a writable
// migration to run.
func IsSchemaUpgradeRequired(err error) bool {
	_, hasTarget := errors.AsType[*SchemaUpgradeRequiredError](err)
	return hasTarget
}

func checkReadOnlySchemaCompatibility(ctx context.Context, conn *sql.DB) error {
	required, err := readOnlyRequiredSchema(ctx)
	if err != nil {
		return err
	}
	actual, err := tableColumns(ctx, conn, readOnlyRequiredTables)
	if err != nil {
		return fmt.Errorf("checking read-only schema: %w", err)
	}
	for table, columns := range required {
		have := make(map[string]bool, len(actual[table]))
		for _, column := range actual[table] {
			have[column] = true
		}
		for _, column := range columns {
			if !have[column] {
				return &SchemaUpgradeRequiredError{
					Table:  table,
					Column: column,
				}
			}
		}
	}
	for _, column := range []string{"agent", "account_user_id", "account_polled_at", "conversation_id", "cache_source_id"} {
		var missing bool
		if err := conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'cursor_usage_events') AND NOT EXISTS(SELECT 1 FROM pragma_table_info('cursor_usage_events') WHERE name = ?)`, column).Scan(&missing); err != nil {
			return fmt.Errorf("checking account usage schema: %w", err)
		}
		if missing {
			return &SchemaUpgradeRequiredError{Table: "cursor_usage_events", Column: column}
		}
	}
	for _, index := range []string{
		"idx_messages_usage_timestamp",
		"idx_messages_usage_session_covering",
		"idx_messages_activity_timestamp",
		"idx_usage_events_occurred_us",
		"idx_usage_events_occurred_unparsed",
	} {
		var present bool
		if err := conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_master
			WHERE type = 'index' AND name = ?)`, index).Scan(&present); err != nil {
			return fmt.Errorf("checking read-only index %s: %w", index, err)
		}
		if !present {
			return &SchemaUpgradeRequiredError{Index: index}
		}
	}
	ready, err := sessionPRLinksIndexReady(ctx, conn)
	if err != nil {
		return fmt.Errorf("checking session PR link index: %w", err)
	}
	if !ready {
		return &SchemaUpgradeRequiredError{DataVersion: sessionPRLinksDataVersion}
	}
	return nil
}

func (db *DB) hasCursorUsageTable(ctx context.Context) bool {
	var n int
	err := db.getReader().QueryRow(ctx,
		"SELECT 1 FROM sqlite_master WHERE type='table' AND name='cursor_usage_events'",
	).Scan(&n)
	return err == nil && n == 1
}

// CheckDataVersion verifies that the database file, when present, was not
// written by a newer agentsview binary. Older data versions are compatible
// with startup because callers can run the normal non-destructive resync path.
func CheckDataVersion(ctx context.Context, path string) error {
	_, _, _, err := probeDatabase(ctx, path, false)
	return err
}

// ArchiveResyncState reads startup decisions from one archive probe.
func ArchiveResyncState(ctx context.Context, path string) (needsResync, fullRebuild, schemaRepairNeeded bool, err error) {
	schema, stale, full, err := probeDatabase(ctx, path, true)
	return schema || stale, full, schema, err
}

// probeDatabase checks schema repairs, scoped upgrades, and full rebuilds together.
func probeDatabase(ctx context.Context, path string, includeScoped bool) (schemaRepairNeeded, dataStale, fullRebuild bool, err error) {
	if _, err := os.Stat(path); err != nil {
		if os.IsNotExist(err) {
			return false, false, false, nil
		}
		return false, false, false, fmt.Errorf(
			"checking database file: %w", err,
		)
	}
	conn, err := sql.Open(sqliteArchiveDriverName, makeDSN(path, true))
	if err != nil {
		return false, false, false, fmt.Errorf(
			"probing schema: %w", err,
		)
	}
	defer conn.Close()
	schema, stale, full, _, err := probeDatabaseConn(ctx, conn, includeScoped)
	return schema, stale, full, err
}

func probeDatabaseConn(ctx context.Context,
	conn *sql.DB, includeScoped bool,
) (schemaRepairNeeded, dataStale, fullRebuild, pendingScoped bool, err error) {
	version, archiveOnly, err := readUserVersion(ctx, conn)
	if err != nil {
		return false, false, false, false, err
	}
	if version > dataVersion {
		return false, false, false, false, &DataVersionTooNewError{
			DatabaseVersion: version,
			BinaryVersion:   dataVersion,
		}
	}

	schema, err := needsSchemaRepair(ctx, conn)
	if err != nil {
		return false, false, false, false, err
	}
	if schema {
		return true, false, false, false, nil
	}
	fullRebuild = archiveOnly || version < fullRebuildDataVersion()
	// Archive-only archives cannot reparse sources, so any stale version
	// needs their preservation rebuild.
	countScoped := includeScoped || archiveOnly
	if countScoped {
		if pending, err := scopedUpgradePending(ctx, conn); err != nil || pending {
			return false, pending, pending && fullRebuild, pending, err
		}
	}
	if version >= dataVersion {
		return false, false, false, false, nil
	}
	if !archiveOnly && !fullRebuild {
		providers := ScopedDataVersionProviders(version, dataVersion)
		if providers != nil && len(providers) == 0 {
			return false, false, false, false, nil
		}
	}
	return false, countScoped || fullRebuild, fullRebuild, false, nil
}

// needsSchemaRepair probes for required legacy columns that may be missing in
// databases created by older releases. Open adds them before initializing
// schema indexes, then triggers a non-destructive full resync.
func needsSchemaRepair(ctx context.Context, conn *sql.DB) (bool, error) {
	for _, migration := range legacySchemaColumnMigrations() {
		var count int
		err := conn.QueryRowContext(ctx, fmt.Sprintf(
			"SELECT count(*) FROM pragma_table_info('%s')"+
				" WHERE name = '%s'",
			migration.table, migration.column,
		)).Scan(&count)
		if err != nil {
			return false, fmt.Errorf(
				"probing schema (%s.%s): %w",
				migration.table, migration.column, err,
			)
		}
		if count == 0 {
			return true, nil
		}
	}
	return false, nil
}

func readUserVersion(ctx context.Context, conn interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
},
) (int, bool, error) {
	var version int
	err := conn.QueryRowContext(ctx,
		"PRAGMA user_version",
	).Scan(&version)
	if err != nil {
		return 0, false, fmt.Errorf(
			"probing data version: %w", err,
		)
	}
	version, archiveOnly := DecodeUserVersion(version)
	return version, archiveOnly, nil
}

// Reserve two small ranges outside normal parser versions for pending fills.
const usageCounterFillVersionBase = 1 << 30

func isUsageCounterFillVersion(version int) bool {
	version -= usageCounterFillVersionBase
	return (version >= 0 && version <= dataVersion) ||
		(version >= archiveOnlyVersionBase && version <= archiveOnlyVersionBase+dataVersion)
}

// DecodeUserVersion returns the parser version and permanent archive-only mode.
func DecodeUserVersion(version int) (int, bool) {
	if isUsageCounterFillVersion(version) {
		version -= usageCounterFillVersionBase
	}
	if version >= archiveOnlyVersionBase {
		return version - archiveOnlyVersionBase, true
	}
	return version, false
}

func writeUserVersion(ctx context.Context, tx *sql.Tx, version int) error {
	var current int
	if err := tx.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&current); err != nil {
		return err
	}
	if isUsageCounterFillVersion(current) {
		version += usageCounterFillVersionBase
	}
	var metadataExists bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'archive_metadata')`).Scan(&metadataExists); err != nil {
		return err
	}
	if metadataExists {
		var archiveOnly bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM archive_metadata WHERE key = 'archive_only' AND value = '1')`).Scan(&archiveOnly); err != nil {
			return err
		}
		if archiveOnly {
			version += archiveOnlyVersionBase
		}
	}
	_, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", version))
	return err
}

type schemaColumnMigration struct {
	table  string
	column string
	ddl    string
}

// legacySchemaColumnMigrations repairs the complete historical table shapes
// that must exist before db.init executes schema.sql.
func legacySchemaColumnMigrations() []schemaColumnMigration {
	return []schemaColumnMigration{
		{
			"tool_result_events", "raw_content_digest",
			"ALTER TABLE tool_result_events ADD COLUMN raw_content_digest BLOB",
		},
		{
			"tool_result_events", "summary_participates",
			"ALTER TABLE tool_result_events ADD COLUMN summary_participates INTEGER",
		},
		{
			"sessions", "parent_session_id",
			"ALTER TABLE sessions ADD COLUMN parent_session_id TEXT",
		},
		{
			"tool_calls", "tool_use_id",
			"ALTER TABLE tool_calls ADD COLUMN tool_use_id TEXT",
		},
		{
			"tool_calls", "input_json",
			"ALTER TABLE tool_calls ADD COLUMN input_json TEXT",
		},
		{
			"tool_calls", "skill_name",
			"ALTER TABLE tool_calls ADD COLUMN skill_name TEXT",
		},
		{
			"tool_calls", "result_content_length",
			"ALTER TABLE tool_calls ADD COLUMN result_content_length INTEGER",
		},
		{
			"sessions", "user_message_count",
			"ALTER TABLE sessions ADD COLUMN user_message_count INTEGER NOT NULL DEFAULT 0",
		},
		{
			"sessions", "relationship_type",
			"ALTER TABLE sessions ADD COLUMN relationship_type TEXT NOT NULL DEFAULT ''",
		},
		{
			"tool_calls", "subagent_session_id",
			"ALTER TABLE tool_calls ADD COLUMN subagent_session_id TEXT",
		},
	}
}

func schemaColumnMigrations() []schemaColumnMigration {
	return []schemaColumnMigration{
		{"image_text_occurrences", "message_id", "ALTER TABLE image_text_occurrences ADD COLUMN message_id INTEGER"},
		{"commit_trailers", "origin", "ALTER TABLE commit_trailers ADD COLUMN origin TEXT NOT NULL DEFAULT ''"},
		{"cursor_usage_events", "account_user_id", "ALTER TABLE cursor_usage_events ADD COLUMN account_user_id TEXT NOT NULL DEFAULT ''"},
		{"cursor_usage_events", "account_polled_at", "ALTER TABLE cursor_usage_events ADD COLUMN account_polled_at TEXT NOT NULL DEFAULT ''"},
		{"cursor_usage_events", "conversation_id", "ALTER TABLE cursor_usage_events ADD COLUMN conversation_id TEXT NOT NULL DEFAULT ''"},
		{"cursor_usage_events", "cache_source_id", "ALTER TABLE cursor_usage_events ADD COLUMN cache_source_id INTEGER"},
		{"sessions", "usage_generation", "ALTER TABLE sessions ADD COLUMN usage_generation TEXT;" +
			" UPDATE sessions SET usage_generation=lower(hex(randomblob(8)))"},
		{"sessions", "trends_generation", "ALTER TABLE sessions ADD COLUMN trends_generation TEXT"},
		{"sessions", "tools_generation", "ALTER TABLE sessions ADD COLUMN tools_generation TEXT;" +
			" UPDATE sessions SET tools_generation=lower(hex(randomblob(16)))"},
		{
			"sessions", "automation_audit",
			"ALTER TABLE sessions ADD COLUMN automation_audit INTEGER NOT NULL DEFAULT 1",
		},
		{
			"sessions", "pr_links",
			"ALTER TABLE sessions ADD COLUMN pr_links TEXT NOT NULL DEFAULT ''",
		},
		{
			"sessions", "structured_pr_links",
			"ALTER TABLE sessions ADD COLUMN structured_pr_links TEXT NOT NULL DEFAULT ''; UPDATE sessions SET structured_pr_links=pr_links WHERE structured_pr_links IS NOT pr_links",
		},
		{"excluded_sessions", "file_path", "ALTER TABLE excluded_sessions ADD COLUMN file_path TEXT"},
		{
			"sessions", "trash_includes_codex_pages",
			"ALTER TABLE sessions ADD COLUMN trash_includes_codex_pages INTEGER NOT NULL DEFAULT 0",
		},
		{
			"excluded_sessions", "include_codex_pages",
			"ALTER TABLE excluded_sessions ADD COLUMN include_codex_pages INTEGER NOT NULL DEFAULT 0",
		},
		{
			"cursor_usage_events", "agent",
			"ALTER TABLE cursor_usage_events ADD COLUMN agent TEXT NOT NULL DEFAULT 'cursor'",
		},
		{
			"session_project_assignments", "inherited",
			"ALTER TABLE session_project_assignments ADD COLUMN inherited INTEGER NOT NULL DEFAULT 0",
		},
		{
			"session_project_assignments", "original_project",
			"ALTER TABLE session_project_assignments ADD COLUMN original_project TEXT NOT NULL DEFAULT '';" +
				" UPDATE session_project_assignments SET original_project = COALESCE(" +
				"NULLIF((SELECT project FROM session_project_identity_snapshots " +
				"WHERE session_id = session_project_assignments.session_id), ''), project) " +
				"WHERE original_project = ''",
		},
		{
			"model_pricing", "cache_creation_1h_microdollars_per_mtok",
			"ALTER TABLE model_pricing ADD COLUMN cache_creation_1h_microdollars_per_mtok INTEGER NOT NULL DEFAULT 0",
		},
		{
			"model_pricing_bands", "cache_creation_1h_microdollars_per_mtok",
			"ALTER TABLE model_pricing_bands ADD COLUMN cache_creation_1h_microdollars_per_mtok INTEGER NOT NULL DEFAULT 0",
		},
		{
			"artifact_import_queue", "quarantine_pending",
			"ALTER TABLE artifact_import_queue ADD COLUMN quarantine_pending INTEGER NOT NULL DEFAULT 0",
		},
		{
			"artifact_checkpoint_stages", "pending_count",
			"ALTER TABLE artifact_checkpoint_stages ADD COLUMN pending_count INTEGER NOT NULL DEFAULT 0",
		},
		{
			"artifact_checkpoint_stages", "decoded_count",
			"ALTER TABLE artifact_checkpoint_stages ADD COLUMN decoded_count INTEGER NOT NULL DEFAULT 0",
		},
		{
			"artifact_checkpoint_stages", "decode_offset",
			"ALTER TABLE artifact_checkpoint_stages ADD COLUMN decode_offset INTEGER NOT NULL DEFAULT 0",
		},
		{
			"artifact_checkpoint_stages", "decoder_version",
			"ALTER TABLE artifact_checkpoint_stages ADD COLUMN decoder_version INTEGER NOT NULL DEFAULT 1",
		},
		{
			"artifact_checkpoint_stage_sessions", "satisfied",
			"ALTER TABLE artifact_checkpoint_stage_sessions ADD COLUMN satisfied INTEGER NOT NULL DEFAULT 0",
		},
		{
			"artifact_export_queue", "rejected_generation",
			"ALTER TABLE artifact_export_queue ADD COLUMN rejected_generation INTEGER",
		},
		{
			"artifact_export_queue", "last_error",
			"ALTER TABLE artifact_export_queue ADD COLUMN last_error TEXT NOT NULL DEFAULT ''",
		},
		{
			"artifact_export_queue", "rejected_at",
			"ALTER TABLE artifact_export_queue ADD COLUMN rejected_at TEXT",
		},
		{
			"sessions", "display_name",
			"ALTER TABLE sessions ADD COLUMN display_name TEXT",
		},
		{
			// Preserve the current parent exactly once when the private parser
			// provenance column is introduced. Running the UPDATE on every open
			// would let a later linker-derived effective parent overwrite it.
			"sessions", "parser_parent_session_id",
			"ALTER TABLE sessions ADD COLUMN parser_parent_session_id TEXT;" +
				" UPDATE sessions SET parser_parent_session_id = parent_session_id",
		},
		{
			"sessions", "parser_relationship_type",
			"ALTER TABLE sessions ADD COLUMN parser_relationship_type TEXT",
		},
		{
			"sessions", "session_name",
			"ALTER TABLE sessions ADD COLUMN session_name TEXT",
		},
		{
			"sessions", "deleted_at",
			"ALTER TABLE sessions ADD COLUMN deleted_at TEXT",
		},
		{
			"sessions", "deletion_cause",
			"ALTER TABLE sessions ADD COLUMN deletion_cause TEXT",
		},
		{
			"messages", "is_system",
			"ALTER TABLE messages ADD COLUMN is_system INTEGER NOT NULL DEFAULT 0",
		},
		{
			"messages", "model",
			"ALTER TABLE messages ADD COLUMN model TEXT NOT NULL DEFAULT ''",
		},
		{
			"messages", "reasoning_effort",
			"ALTER TABLE messages ADD COLUMN reasoning_effort TEXT NOT NULL DEFAULT ''",
		},
		{
			"messages", "token_usage",
			"ALTER TABLE messages ADD COLUMN token_usage TEXT NOT NULL DEFAULT ''",
		},
		{
			"messages", "context_tokens",
			"ALTER TABLE messages ADD COLUMN context_tokens INTEGER NOT NULL DEFAULT 0",
		},
		{
			"messages", "output_tokens",
			"ALTER TABLE messages ADD COLUMN output_tokens INTEGER NOT NULL DEFAULT 0",
		},
		{
			"messages", "has_context_tokens",
			"ALTER TABLE messages ADD COLUMN has_context_tokens INTEGER NOT NULL DEFAULT 0",
		},
		{
			"messages", "has_output_tokens",
			"ALTER TABLE messages ADD COLUMN has_output_tokens INTEGER NOT NULL DEFAULT 0",
		},
		{
			"messages", "claude_message_id",
			"ALTER TABLE messages ADD COLUMN claude_message_id TEXT NOT NULL DEFAULT ''",
		},
		{
			"messages", "claude_request_id",
			"ALTER TABLE messages ADD COLUMN claude_request_id TEXT NOT NULL DEFAULT ''",
		},
		{
			"messages", "source_type",
			"ALTER TABLE messages ADD COLUMN source_type TEXT NOT NULL DEFAULT ''",
		},
		{
			"messages", "source_subtype",
			"ALTER TABLE messages ADD COLUMN source_subtype TEXT NOT NULL DEFAULT ''",
		},
		{
			"messages", "prompt_source",
			"ALTER TABLE messages ADD COLUMN prompt_source TEXT NOT NULL DEFAULT ''",
		},
		{
			"messages", "direct_skills",
			"ALTER TABLE messages ADD COLUMN direct_skills TEXT NOT NULL DEFAULT ''",
		},
		{
			"messages", "source_uuid",
			"ALTER TABLE messages ADD COLUMN source_uuid TEXT NOT NULL DEFAULT ''",
		},
		{
			"messages", "source_parent_uuid",
			"ALTER TABLE messages ADD COLUMN source_parent_uuid TEXT NOT NULL DEFAULT ''",
		},
		{
			"messages", "is_sidechain",
			"ALTER TABLE messages ADD COLUMN is_sidechain INTEGER NOT NULL DEFAULT 0",
		},
		{
			"messages", "is_compact_boundary",
			"ALTER TABLE messages ADD COLUMN is_compact_boundary INTEGER NOT NULL DEFAULT 0",
		},
		{
			"sessions", "total_output_tokens",
			"ALTER TABLE sessions ADD COLUMN total_output_tokens INTEGER NOT NULL DEFAULT 0",
		},
		{
			"sessions", "peak_context_tokens",
			"ALTER TABLE sessions ADD COLUMN peak_context_tokens INTEGER NOT NULL DEFAULT 0",
		},
		{
			"sessions", "has_total_output_tokens",
			"ALTER TABLE sessions ADD COLUMN has_total_output_tokens INTEGER NOT NULL DEFAULT 0",
		},
		{
			"sessions", "has_peak_context_tokens",
			"ALTER TABLE sessions ADD COLUMN has_peak_context_tokens INTEGER NOT NULL DEFAULT 0",
		},
		{
			"sessions", "local_modified_at",
			"ALTER TABLE sessions ADD COLUMN local_modified_at TEXT",
		},
		{
			"sessions", "source_missing_at",
			"ALTER TABLE sessions ADD COLUMN source_missing_at TEXT;" +
				" UPDATE sessions" +
				" SET source_missing_at = deleted_at," +
				" deleted_at = NULL, deletion_cause = NULL," +
				" local_modified_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')" +
				" WHERE deletion_cause = 'source_missing'",
		},
		{
			"sessions", "transcript_revision",
			"ALTER TABLE sessions ADD COLUMN transcript_revision TEXT NOT NULL DEFAULT '0'",
		},
		{
			"sessions", "is_automated",
			"ALTER TABLE sessions ADD COLUMN is_automated INTEGER NOT NULL DEFAULT 0",
		},
		{
			"sessions", "tool_failure_signal_count",
			"ALTER TABLE sessions ADD COLUMN tool_failure_signal_count INTEGER NOT NULL DEFAULT 0",
		},
		{
			"sessions", "tool_retry_count",
			"ALTER TABLE sessions ADD COLUMN tool_retry_count INTEGER NOT NULL DEFAULT 0",
		},
		{
			"sessions", "edit_churn_count",
			"ALTER TABLE sessions ADD COLUMN edit_churn_count INTEGER NOT NULL DEFAULT 0",
		},
		{
			"sessions", "consecutive_failure_max",
			"ALTER TABLE sessions ADD COLUMN consecutive_failure_max INTEGER NOT NULL DEFAULT 0",
		},
		{
			"sessions", "outcome",
			"ALTER TABLE sessions ADD COLUMN outcome TEXT NOT NULL DEFAULT 'unknown'",
		},
		{
			"sessions", "outcome_confidence",
			"ALTER TABLE sessions ADD COLUMN outcome_confidence TEXT NOT NULL DEFAULT 'low'",
		},
		{
			"sessions", "ended_with_role",
			"ALTER TABLE sessions ADD COLUMN ended_with_role TEXT NOT NULL DEFAULT ''",
		},
		{
			"sessions", "final_failure_streak",
			"ALTER TABLE sessions ADD COLUMN final_failure_streak INTEGER NOT NULL DEFAULT 0",
		},
		{
			"sessions", "signals_pending_since",
			"ALTER TABLE sessions ADD COLUMN signals_pending_since TEXT",
		},
		{
			"sessions", "compaction_count",
			"ALTER TABLE sessions ADD COLUMN compaction_count INTEGER NOT NULL DEFAULT 0",
		},
		{
			"sessions", "context_pressure_max",
			"ALTER TABLE sessions ADD COLUMN context_pressure_max REAL",
		},
		{
			"sessions", "health_score",
			"ALTER TABLE sessions ADD COLUMN health_score INTEGER",
		},
		{
			"sessions", "health_grade",
			"ALTER TABLE sessions ADD COLUMN health_grade TEXT",
		},
		{
			"sessions", "has_tool_calls",
			"ALTER TABLE sessions ADD COLUMN has_tool_calls INTEGER NOT NULL DEFAULT 0",
		},
		{
			"sessions", "has_context_data",
			"ALTER TABLE sessions ADD COLUMN has_context_data INTEGER NOT NULL DEFAULT 0",
		},
		{
			"sessions", "quality_signal_version",
			"ALTER TABLE sessions ADD COLUMN quality_signal_version INTEGER NOT NULL DEFAULT 0",
		},
		{
			"sessions", "short_prompt_count",
			"ALTER TABLE sessions ADD COLUMN short_prompt_count INTEGER NOT NULL DEFAULT 0",
		},
		{
			"sessions", "unstructured_start",
			"ALTER TABLE sessions ADD COLUMN unstructured_start INTEGER NOT NULL DEFAULT 0",
		},
		{
			"sessions", "missing_success_criteria_count",
			"ALTER TABLE sessions ADD COLUMN missing_success_criteria_count INTEGER NOT NULL DEFAULT 0",
		},
		{
			"sessions", "missing_verification_count",
			"ALTER TABLE sessions ADD COLUMN missing_verification_count INTEGER NOT NULL DEFAULT 0",
		},
		{
			"sessions", "duplicate_prompt_count",
			"ALTER TABLE sessions ADD COLUMN duplicate_prompt_count INTEGER NOT NULL DEFAULT 0",
		},
		{
			"sessions", "no_code_context_count",
			"ALTER TABLE sessions ADD COLUMN no_code_context_count INTEGER NOT NULL DEFAULT 0",
		},
		{
			"sessions", "runaway_tool_loop_count",
			"ALTER TABLE sessions ADD COLUMN runaway_tool_loop_count INTEGER NOT NULL DEFAULT 0",
		},
		{
			"sessions", "data_version",
			"ALTER TABLE sessions ADD COLUMN data_version INTEGER NOT NULL DEFAULT 0",
		},
		{
			"sessions", "mid_task_compaction_count",
			"ALTER TABLE sessions ADD COLUMN mid_task_compaction_count INTEGER NOT NULL DEFAULT 0",
		},
		{
			"sessions", "start_cwd",
			sessionStartCwdMigrationSQL,
		},
		{
			"sessions", "cwd",
			"ALTER TABLE sessions ADD COLUMN cwd TEXT NOT NULL DEFAULT ''",
		},
		{
			"sessions", "git_branch",
			"ALTER TABLE sessions ADD COLUMN git_branch TEXT NOT NULL DEFAULT ''",
		},
		{
			"sessions", "source_session_id",
			"ALTER TABLE sessions ADD COLUMN source_session_id TEXT NOT NULL DEFAULT ''",
		},
		{
			"sessions", "forked_from_session_id",
			"ALTER TABLE sessions ADD COLUMN forked_from_session_id TEXT NOT NULL DEFAULT ''",
		},
		{
			"sessions", "source_version",
			"ALTER TABLE sessions ADD COLUMN source_version TEXT NOT NULL DEFAULT ''",
		},
		{
			"sessions", "agent_label",
			"ALTER TABLE sessions ADD COLUMN agent_label TEXT NOT NULL DEFAULT ''",
		},
		{
			"sessions", "entrypoint",
			"ALTER TABLE sessions ADD COLUMN entrypoint TEXT NOT NULL DEFAULT ''",
		},
		{
			"sessions", "session_kind",
			"ALTER TABLE sessions ADD COLUMN session_kind TEXT NOT NULL DEFAULT ''",
		},
		{
			"sessions", "group_key",
			"ALTER TABLE sessions ADD COLUMN group_key TEXT NOT NULL DEFAULT ''",
		},
		{
			"sessions", "transcript_fidelity",
			"ALTER TABLE sessions ADD COLUMN transcript_fidelity TEXT NOT NULL DEFAULT ''",
		},
		{
			"sessions", "parser_malformed_lines",
			"ALTER TABLE sessions ADD COLUMN parser_malformed_lines INTEGER NOT NULL DEFAULT 0",
		},
		{
			"sessions", "is_truncated",
			"ALTER TABLE sessions ADD COLUMN is_truncated INTEGER NOT NULL DEFAULT 0",
		},
		{
			// Non-destructive column add: no dataVersion bump and no
			// resync. The column defaults false and self-heals to true on
			// the next incremental write of each row; a pre-migration
			// archive simply reads false everywhere until then, which
			// keeps parse-diff scrutiny conservative (drift is reported,
			// never masked) rather than the reverse.
			"sessions", "last_write_incremental",
			"ALTER TABLE sessions ADD COLUMN last_write_incremental INTEGER NOT NULL DEFAULT 0",
		},
		{
			"sessions", "file_inode",
			"ALTER TABLE sessions ADD COLUMN file_inode INTEGER",
		},
		{
			"sessions", "file_device",
			"ALTER TABLE sessions ADD COLUMN file_device INTEGER",
		},
		{
			"sessions", "next_ordinal",
			"ALTER TABLE sessions ADD COLUMN next_ordinal INTEGER NOT NULL DEFAULT 0",
		},
		{
			"sessions", "last_entry_uuid",
			"ALTER TABLE sessions ADD COLUMN last_entry_uuid TEXT",
		},
		{
			// Whether the Claude full parser fell back to linear
			// processing for this file (NULL = unknown/legacy or
			// non-Claude). Read by the incremental parser to skip
			// fork detection on linear-bound transcripts.
			"sessions", "claude_linear_parse",
			"ALTER TABLE sessions ADD COLUMN claude_linear_parse INTEGER",
		},
		{
			"sessions", "grok_legacy_turns",
			"ALTER TABLE sessions ADD COLUMN grok_legacy_turns INTEGER NOT NULL DEFAULT 0",
		},
		{
			"messages", "thinking_text",
			"ALTER TABLE messages ADD COLUMN thinking_text TEXT NOT NULL DEFAULT ''",
		},
		{
			"messages", "provider_id",
			"ALTER TABLE messages ADD COLUMN provider_id TEXT NOT NULL DEFAULT ''",
		},
		{
			"sessions", "termination_status",
			"ALTER TABLE sessions ADD COLUMN termination_status TEXT",
		},
		{
			"sessions", "secret_leak_count",
			"ALTER TABLE sessions ADD COLUMN secret_leak_count INTEGER NOT NULL DEFAULT 0",
		},
		{
			"sessions", "secrets_rules_version",
			"ALTER TABLE sessions ADD COLUMN secrets_rules_version TEXT NOT NULL DEFAULT ''",
		},
		{
			"sessions", "friction_count",
			"ALTER TABLE sessions ADD COLUMN friction_count INTEGER NOT NULL DEFAULT 0",
		},
		{
			"sessions", "friction_rules_version",
			"ALTER TABLE sessions ADD COLUMN friction_rules_version TEXT NOT NULL DEFAULT ''",
		},
		{
			"sessions", "friction_hash",
			"ALTER TABLE sessions ADD COLUMN friction_hash TEXT NOT NULL DEFAULT ''",
		},
		{
			"friction_findings", "error_group_key",
			"ALTER TABLE friction_findings ADD COLUMN error_group_key TEXT",
		},
		{
			"recall_extract_progress", "content_stamped_at",
			"ALTER TABLE recall_extract_progress ADD COLUMN content_stamped_at TEXT NOT NULL DEFAULT ''",
		},
		{
			"insights", "kind",
			"ALTER TABLE insights ADD COLUMN kind TEXT NOT NULL DEFAULT ''",
		},
		{
			"insights", "schema_version",
			"ALTER TABLE insights ADD COLUMN schema_version TEXT NOT NULL DEFAULT ''",
		},
		{
			"insights", "template_id",
			"ALTER TABLE insights ADD COLUMN template_id TEXT NOT NULL DEFAULT ''",
		},
		{
			"insights", "template_version",
			"ALTER TABLE insights ADD COLUMN template_version TEXT NOT NULL DEFAULT ''",
		},
		{
			"insights", "aggregate_hash",
			"ALTER TABLE insights ADD COLUMN aggregate_hash TEXT NOT NULL DEFAULT ''",
		},
		{
			"insights", "cache_key",
			"ALTER TABLE insights ADD COLUMN cache_key TEXT NOT NULL DEFAULT ''",
		},
		{
			"insights", "cache_status",
			"ALTER TABLE insights ADD COLUMN cache_status TEXT NOT NULL DEFAULT ''",
		},
		{
			"insights", "provenance_json",
			"ALTER TABLE insights ADD COLUMN provenance_json TEXT NOT NULL DEFAULT ''",
		},
		{
			"insights", "structured_json",
			"ALTER TABLE insights ADD COLUMN structured_json TEXT NOT NULL DEFAULT ''",
		},
		{
			"tool_calls", "result_content",
			"ALTER TABLE tool_calls ADD COLUMN result_content TEXT",
		},
		{
			"tool_calls", "file_path",
			"ALTER TABLE tool_calls ADD COLUMN file_path TEXT",
		},
		{
			"tool_call_occurrence_agent_state", "latest_evidence_event_index",
			"ALTER TABLE tool_call_occurrence_agent_state ADD COLUMN latest_evidence_event_index INTEGER DEFAULT -1",
		},
		{
			"tool_calls", "observed_outcome",
			"ALTER TABLE tool_calls ADD COLUMN observed_outcome TEXT",
		},
		{
			"tool_calls", "observed_repeat",
			"ALTER TABLE tool_calls ADD COLUMN observed_repeat TEXT",
		},
		{
			"tool_calls", "sequence_ending",
			"ALTER TABLE tool_calls ADD COLUMN sequence_ending TEXT",
		},
		{
			"tool_calls", "call_index",
			"ALTER TABLE tool_calls ADD COLUMN call_index INTEGER",
		},
		{
			"tool_calls", "repository_touches",
			"ALTER TABLE tool_calls ADD COLUMN repository_touches TEXT",
		},
		{
			"worktree_project_mappings", "layout",
			"ALTER TABLE worktree_project_mappings ADD COLUMN layout TEXT NOT NULL DEFAULT 'explicit'",
		},
		{
			"worktree_project_mappings", "original_project",
			"ALTER TABLE worktree_project_mappings ADD COLUMN original_project TEXT NOT NULL DEFAULT ''",
		},
		{
			"worktree_project_mappings", "pattern",
			"ALTER TABLE worktree_project_mappings ADD COLUMN pattern TEXT NOT NULL DEFAULT ''",
		},
		{
			"project_identity_observations", "session_id",
			"ALTER TABLE project_identity_observations ADD COLUMN session_id TEXT NOT NULL DEFAULT ''",
		},
		{
			"project_identity_observations", "source_archive_id",
			"ALTER TABLE project_identity_observations ADD COLUMN source_archive_id TEXT NOT NULL DEFAULT ''",
		},
		{
			"project_identity_observations", "source_archive_salt",
			"ALTER TABLE project_identity_observations ADD COLUMN source_archive_salt TEXT NOT NULL DEFAULT ''",
		},
		{
			"project_identity_observations", "repository_path",
			"ALTER TABLE project_identity_observations ADD COLUMN repository_path TEXT NOT NULL DEFAULT ''",
		},
		{
			"project_identity_observations", "worktree_relationship",
			"ALTER TABLE project_identity_observations ADD COLUMN worktree_relationship TEXT NOT NULL DEFAULT 'unknown'",
		},
		{
			"project_identity_observations", "checkout_state",
			"ALTER TABLE project_identity_observations ADD COLUMN checkout_state TEXT NOT NULL DEFAULT 'unknown'",
		},
		{
			"project_identity_observations", "git_branch",
			"ALTER TABLE project_identity_observations ADD COLUMN git_branch TEXT NOT NULL DEFAULT ''",
		},
		{
			"project_identity_observations", "remote_resolution",
			"ALTER TABLE project_identity_observations ADD COLUMN remote_resolution TEXT NOT NULL DEFAULT 'unknown'",
		},
		{
			"project_identity_observations", "remote_candidate_count",
			"ALTER TABLE project_identity_observations ADD COLUMN remote_candidate_count INTEGER NOT NULL DEFAULT 0",
		},
		{
			"sessions", "sync_marker",
			"ALTER TABLE sessions ADD COLUMN sync_marker TEXT",
		},
		{
			"session_project_identity_snapshots", "recorded_git_remote",
			"ALTER TABLE session_project_identity_snapshots ADD COLUMN recorded_git_remote TEXT NOT NULL DEFAULT ''",
		},
		{
			"session_project_identity_snapshots", "path_exact",
			"ALTER TABLE session_project_identity_snapshots ADD COLUMN path_exact INTEGER NOT NULL DEFAULT 0",
		},
		{
			// These follow the columns their backfills read. Backfill once
			// when the column is added; later writes compute it.
			"sessions", "relationship_inferred",
			"ALTER TABLE sessions ADD COLUMN relationship_inferred INTEGER NOT NULL DEFAULT 0;" +
				" UPDATE sessions SET relationship_inferred = 1 WHERE " + legacyRelationshipInferredSQL,
		},
		{
			// Backfill once from current links; later linking sets it.
			"sessions", "spawn_linked",
			"ALTER TABLE sessions ADD COLUMN spawn_linked INTEGER NOT NULL DEFAULT 0;" +
				" UPDATE sessions SET spawn_linked = 1 WHERE " + legacySpawnLinkedSQL,
		},
	}
}

// CROSS JOIN keeps tool_calls outermost, so a batch reads only its id range.
const toolCallFilesSelect = `
SELECT tc.id, tc.category, tc.file_path, tc.session_id, tc.call_index, tc.tool_name, tc.tool_use_id, m.ordinal, m.timestamp
FROM tool_calls tc CROSS JOIN messages m ON m.id = tc.message_id AND m.session_id = tc.session_id
WHERE tc.file_path IS NOT NULL AND tc.file_path <> ''`

const toolCallFilesSchemaSQL = `
CREATE TABLE IF NOT EXISTS tool_call_files (
    tool_call_id INTEGER PRIMARY KEY,
    category TEXT NOT NULL,
    file_path TEXT NOT NULL,
    session_id TEXT NOT NULL,
    call_index INTEGER,
    tool_name TEXT NOT NULL,
    tool_use_id TEXT,
    ordinal INTEGER NOT NULL,
    timestamp TEXT
);
CREATE INDEX IF NOT EXISTS idx_tool_call_files_activity
    ON tool_call_files(category, file_path, session_id, ordinal, call_index, tool_name, tool_use_id, timestamp);
CREATE TRIGGER IF NOT EXISTS tool_call_files_insert AFTER INSERT ON tool_calls
WHEN NEW.file_path IS NOT NULL AND NEW.file_path <> '' BEGIN
    INSERT INTO tool_call_files ` + toolCallFilesSelect + ` AND tc.id = NEW.id;
END;
CREATE TRIGGER IF NOT EXISTS tool_call_files_delete AFTER DELETE ON tool_calls BEGIN
    DELETE FROM tool_call_files WHERE tool_call_id = OLD.id;
END;
CREATE TRIGGER IF NOT EXISTS tool_call_files_update AFTER UPDATE OF
    id, category, file_path, session_id, call_index, tool_name, tool_use_id, message_id ON tool_calls BEGIN
    DELETE FROM tool_call_files WHERE tool_call_id = OLD.id;
    INSERT INTO tool_call_files ` + toolCallFilesSelect + ` AND tc.id = NEW.id;
END;
CREATE TRIGGER IF NOT EXISTS tool_call_files_message AFTER UPDATE OF ordinal, timestamp ON messages
WHEN OLD.ordinal IS NOT NEW.ordinal OR OLD.timestamp IS NOT NEW.timestamp BEGIN
    UPDATE tool_call_files SET ordinal = NEW.ordinal, timestamp = NEW.timestamp
    WHERE tool_call_id IN (SELECT id FROM tool_calls WHERE message_id = NEW.id);
END;`

const toolCallFilesReady = `(EXISTS (SELECT 1 FROM stats WHERE key = 'tool_call_files_v1' AND value = 1)
    AND EXISTS (SELECT 1 FROM sqlite_master WHERE type = 'index' AND name = 'idx_sessions_file_activity'))`

const toolCallFilesCursorKey = "tool_call_files_cursor"

var toolCallFilesBatchSize = 5000

func backfillToolCallFilesLocked(ctx context.Context, w *writerHandle) error {
	for done := false; !done; {
		var err error
		if done, err = backfillToolCallFilesBatchLocked(ctx, w); err != nil {
			return err
		}
	}
	return nil
}

// backfillToolCallFilesBatchLocked copies one bounded id range of tool calls
// and saves its position, so a stopped copy resumes and other writers can run
// between batches.
func backfillToolCallFilesBatchLocked(ctx context.Context, w *writerHandle) (bool, error) {
	var done bool
	if err := w.QueryRow(ctx, "SELECT "+toolCallFilesReady).Scan(&done); err != nil {
		return false, fmt.Errorf("checking file activity copy: %w", err)
	}
	if done {
		return true, nil
	}
	var cursor, maxID int64
	var count int
	if err := w.QueryRow(ctx, "SELECT COALESCE((SELECT value FROM stats WHERE key = ?), 0)",
		toolCallFilesCursorKey).Scan(&cursor); err != nil {
		return false, fmt.Errorf("reading file activity copy position: %w", err)
	}
	if err := w.QueryRow(ctx, `SELECT COALESCE(MAX(id), 0), COUNT(*) FROM (
		SELECT id FROM tool_calls WHERE id > ? ORDER BY id LIMIT ?
	)`, cursor, toolCallFilesBatchSize).Scan(&maxID, &count); err != nil {
		return false, fmt.Errorf("scanning file activity batch: %w", err)
	}
	tx, err := w.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO tool_call_files "+toolCallFilesSelect+
		" AND tc.id > ? AND tc.id <= ?", cursor, maxID); err != nil {
		return false, fmt.Errorf("copying file activity: %w", err)
	}
	key, value := toolCallFilesCursorKey, maxID
	done = count < toolCallFilesBatchSize
	if done {
		key, value = "tool_call_files_v1", 1
		if _, err := tx.ExecContext(ctx, "DELETE FROM stats WHERE key = ?", toolCallFilesCursorKey); err != nil {
			return false, fmt.Errorf("clearing file activity copy position: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO stats(key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`, key, value); err != nil {
		return false, fmt.Errorf("saving file activity copy progress: %w", err)
	}
	return done, tx.Commit()
}

// A random generation distinguishes transcript histories after restoring a backup.
const trendsGenerationSchemaSQL = `
CREATE TRIGGER IF NOT EXISTS sessions_trends_generation_insert AFTER INSERT ON sessions BEGIN
    UPDATE sessions SET trends_generation=lower(hex(randomblob(16))) WHERE id=NEW.id;
END;
CREATE TRIGGER IF NOT EXISTS sessions_trends_generation_update AFTER UPDATE OF transcript_revision ON sessions
WHEN OLD.transcript_revision IS NOT NEW.transcript_revision BEGIN
    UPDATE sessions SET trends_generation=lower(hex(randomblob(16))) WHERE id=NEW.id;
END;
CREATE TRIGGER IF NOT EXISTS messages_dashboard_generation_insert AFTER INSERT ON messages BEGIN
    UPDATE sessions SET tools_generation=NULL WHERE id=NEW.session_id AND tools_generation IS NOT NULL;
END;
CREATE TRIGGER IF NOT EXISTS messages_dashboard_generation_update AFTER UPDATE OF content_length ON messages
WHEN OLD.content_length IS NOT NEW.content_length BEGIN
    UPDATE sessions SET tools_generation=NULL WHERE id=NEW.session_id AND tools_generation IS NOT NULL;
END;
CREATE TRIGGER IF NOT EXISTS trends_parts_messages_insert AFTER INSERT ON messages BEGIN
    UPDATE sessions SET trends_generation=lower(hex(randomblob(16))) WHERE id=NEW.session_id;
END;
CREATE TRIGGER IF NOT EXISTS trends_parts_messages_delete AFTER DELETE ON messages BEGIN
    UPDATE sessions SET trends_generation=lower(hex(randomblob(16))) WHERE id=OLD.session_id;
END;
CREATE TRIGGER IF NOT EXISTS trends_parts_messages_update AFTER UPDATE OF session_id, ordinal, role, timestamp, content_length, source_subtype, is_system, has_thinking ON messages BEGIN
    UPDATE sessions SET trends_generation=lower(hex(randomblob(16))) WHERE id IN (OLD.session_id, NEW.session_id);
END;
CREATE TRIGGER IF NOT EXISTS trends_parts_tools_insert AFTER INSERT ON tool_calls BEGIN
    UPDATE sessions SET trends_generation=lower(hex(randomblob(16))) WHERE id=NEW.session_id;
END;
CREATE TRIGGER IF NOT EXISTS trends_parts_tools_delete AFTER DELETE ON tool_calls BEGIN
    UPDATE sessions SET trends_generation=lower(hex(randomblob(16))) WHERE id=OLD.session_id;
END;
CREATE TRIGGER IF NOT EXISTS trends_parts_tools_update AFTER UPDATE OF session_id ON tool_calls BEGIN
    UPDATE sessions SET trends_generation=lower(hex(randomblob(16))) WHERE id IN (OLD.session_id, NEW.session_id);
END;
`

const toolsGenerationSchemaSQL = `
DROP TRIGGER IF EXISTS sessions_tools_generation_insert;
DROP TRIGGER IF EXISTS tool_calls_tools_generation_insert;
DROP TRIGGER IF EXISTS tool_calls_tools_generation_delete;
DROP TRIGGER IF EXISTS tool_calls_tools_generation_update;
CREATE TRIGGER sessions_tools_generation_insert AFTER INSERT ON sessions
WHEN NEW.tools_generation IS NULL BEGIN
    UPDATE sessions SET tools_generation=lower(hex(randomblob(16))) WHERE id=NEW.id AND tools_generation IS NULL;
END;
CREATE TRIGGER tool_calls_tools_generation_insert AFTER INSERT ON tool_calls BEGIN
    UPDATE sessions SET tools_generation=NULL WHERE id=NEW.session_id AND tools_generation IS NOT NULL;
END;
CREATE TRIGGER tool_calls_tools_generation_delete AFTER DELETE ON tool_calls BEGIN
    UPDATE sessions SET tools_generation=NULL WHERE id=OLD.session_id AND tools_generation IS NOT NULL;
END;
CREATE TRIGGER tool_calls_tools_generation_update
AFTER UPDATE OF message_id, session_id, category, tool_name, observed_outcome, observed_repeat, sequence_ending ON tool_calls
WHEN NEW.message_id IS NOT OLD.message_id OR NEW.session_id IS NOT OLD.session_id OR
     NEW.category IS NOT OLD.category OR NEW.tool_name IS NOT OLD.tool_name OR
     NEW.observed_outcome IS NOT OLD.observed_outcome OR NEW.observed_repeat IS NOT OLD.observed_repeat OR
     NEW.sequence_ending IS NOT OLD.sequence_ending
BEGIN
    UPDATE sessions SET tools_generation=NULL WHERE id IN (OLD.session_id, NEW.session_id) AND tools_generation IS NOT NULL;
END;
`

// A tail append preserves the generation. Every change to an existing usage
// input invalidates the prefix retained by incremental usage-cache fills.
const usageGenerationSchemaSQL = `
CREATE TRIGGER IF NOT EXISTS messages_usage_generation_delete AFTER DELETE ON messages BEGIN
    UPDATE sessions SET usage_generation=lower(hex(randomblob(8))) WHERE id=OLD.session_id;
END;
CREATE TRIGGER IF NOT EXISTS messages_usage_generation_update
AFTER UPDATE OF session_id, ordinal, role, timestamp, model, provider_id, token_usage, claude_message_id, claude_request_id, source_uuid ON messages
WHEN NEW.session_id IS NOT OLD.session_id OR
     NEW.ordinal IS NOT OLD.ordinal OR
     NEW.role IS NOT OLD.role OR
     NEW.timestamp IS NOT OLD.timestamp OR
     NEW.model IS NOT OLD.model OR
     NEW.provider_id IS NOT OLD.provider_id OR
     NEW.token_usage IS NOT OLD.token_usage OR
     NEW.claude_message_id IS NOT OLD.claude_message_id OR
     NEW.claude_request_id IS NOT OLD.claude_request_id OR
     NEW.source_uuid IS NOT OLD.source_uuid
BEGIN
    UPDATE sessions SET usage_generation=lower(hex(randomblob(8))) WHERE id IN (OLD.session_id, NEW.session_id);
END;
` + messagesUsageGenerationInsertTriggerSQL

// messagesUsageGenerationInsertTriggerSQL gives a session its first generation
// and replaces it when an insert lands at or before an existing ordinal.
// DropBulkImportIndexes suspends it during a resync bulk load and
// RebuildBulkImportIndexes reinstalls it.
const messagesUsageGenerationInsertTriggerSQL = `
CREATE TRIGGER IF NOT EXISTS messages_usage_generation_insert BEFORE INSERT ON messages
WHEN (SELECT usage_generation FROM sessions WHERE id=NEW.session_id) IS NULL
  OR EXISTS (SELECT 1 FROM messages WHERE session_id=NEW.session_id AND ordinal>=NEW.ordinal)
BEGIN
    UPDATE sessions SET usage_generation=lower(hex(randomblob(8))) WHERE id=NEW.session_id;
END;
`

const secretScanCandidateIndexSQL = `CREATE INDEX IF NOT EXISTS idx_sessions_secret_scan_version ON sessions(COALESCE(secrets_rules_version, ''))`

func applySchemaColumnMigrations(ctx context.Context, w *writerHandle, progress OpenProgressFunc) error {
	tx, err := w.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("starting column migration transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, usageChangeJournalTriggerDropsSQL); err != nil {
		return fmt.Errorf("dropping usage change journal triggers: %w", err)
	}
	if _, err := tx.ExecContext(ctx, provider_freshnessDDL); err != nil {
		return fmt.Errorf(
			"creating provider_freshness side-table: %w", err)
	}

	if _, err := make(migrationColumns).applyColumnMigrations(
		schemaColumnMigrations(),
		func(query string, args ...any) rowScanner {
			return tx.QueryRowContext(ctx, query, args...)
		},
		tx.Exec,
		progress,
	); err != nil {
		return err
	}
	if err := installSessionPRLinksTriggersTx(ctx, tx); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, secretScanCandidateIndexSQL); err != nil {
		return fmt.Errorf("installing secret scan candidate index: %w", err)
	}
	if _, err := tx.ExecContext(ctx, trendsGenerationSchemaSQL); err != nil {
		return fmt.Errorf("installing trends generation triggers: %w", err)
	}
	if _, err := tx.ExecContext(ctx, toolsGenerationSchemaSQL); err != nil {
		return fmt.Errorf("installing tools generation triggers: %w", err)
	}
	if _, err := tx.ExecContext(ctx, usageGenerationSchemaSQL); err != nil {
		return fmt.Errorf("installing usage generation triggers: %w", err)
	}
	if _, err := tx.ExecContext(ctx, sessionClassificationJournalTriggerSQL); err != nil {
		return fmt.Errorf("installing classification journal trigger: %w", err)
	}
	if _, err := tx.ExecContext(ctx, usageChangeJournalTriggerSQL); err != nil {
		return fmt.Errorf("installing usage change journal triggers: %w", err)
	}
	if _, err := tx.ExecContext(ctx, dashboardGenerationTriggerSQL); err != nil {
		return fmt.Errorf("installing dashboard generation triggers: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("committing column migrations: %w", err)
	}
	return nil
}

type migrationColumns map[string][]string

func (columns migrationColumns) applyColumnMigrations(
	migrations []schemaColumnMigration,
	queryRow func(string, ...any) rowScanner,
	exec func(string, ...any) (sql.Result, error),
	progress OpenProgressFunc,
) (map[string]bool, error) {
	var added map[string]bool
	for _, m := range migrations {
		names, checked := columns[m.table]
		if !checked {
			var err error
			names, err = columnNames(queryRow, m.table)
			if err != nil {
				return nil, err
			}
			columns[m.table] = names
		}
		if len(names) > 0 && !slices.Contains(names, m.column) {
			progress.report(fmt.Sprintf("Adding column %s.%s", m.table, m.column))
			if _, err := exec(m.ddl); err != nil {
				return nil, fmt.Errorf(
					"adding %s.%s: %w",
					m.table, m.column, err,
				)
			}
			columns[m.table] = append(names, m.column)
			if added == nil {
				added = make(map[string]bool)
			}
			added[m.table+"."+m.column] = true
			if m.table == "session_project_identity_snapshots" && m.column == "path_exact" {
				if err := republishPathEvidenceMigration(queryRow, exec); err != nil {
					return nil, err
				}
			}
			log.Printf(
				"migration: added column %s.%s",
				m.table, m.column,
			)
		}
	}
	return added, nil
}

// pathEvidenceRepublishSQL republishes session paths and all tool summaries.
var pathEvidenceRepublishSQL = []string{
	`INSERT INTO archive_metadata(key, value) VALUES ('conversation_publication_revision', '0') ON CONFLICT(key) DO NOTHING`,
	`INSERT INTO conversation_session_changes(session_id, revision, deleted)
	 SELECT s.id, CAST(m.value AS INTEGER) + ROW_NUMBER() OVER (ORDER BY s.id), s.deleted_at IS NOT NULL
	 FROM sessions s JOIN session_project_identity_snapshots p ON p.session_id = s.id, archive_metadata m
	 WHERE m.key = 'conversation_publication_revision'
	 ON CONFLICT(session_id) DO UPDATE SET revision = excluded.revision, deleted = excluded.deleted`,
	`UPDATE archive_metadata SET value = CAST(value AS INTEGER) +
	 (SELECT count(*) FROM sessions s JOIN session_project_identity_snapshots p ON p.session_id = s.id)
	 WHERE key = 'conversation_publication_revision'`,
	`INSERT INTO archive_metadata(key, value) VALUES ('` + conversationToolRevisionKey + `', '0') ON CONFLICT(key) DO NOTHING`,
	`INSERT INTO conversation_tool_changes(session_id, revision)
	 SELECT s.id, CAST(m.value AS INTEGER) + ROW_NUMBER() OVER (ORDER BY s.id)
	 FROM sessions s, archive_metadata m
	 WHERE m.key = '` + conversationToolRevisionKey + `'
	 ON CONFLICT(session_id) DO UPDATE SET revision = excluded.revision`,
	`UPDATE archive_metadata SET value = CAST(value AS INTEGER) +
	 (SELECT count(*) FROM sessions s)
	 WHERE key = '` + conversationToolRevisionKey + `'`,
}

// republishPathEvidenceMigration refreshes active conversation exports when
// previously published paths become unverified. Each session gets a revision.
func republishPathEvidenceMigration(queryRow func(string, ...any) rowScanner, exec func(string, ...any) (sql.Result, error)) error {
	var tables int
	if err := queryRow(`SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name IN ('archive_metadata', 'conversation_session_changes', 'conversation_tool_changes')`).Scan(&tables); err != nil {
		return fmt.Errorf("checking conversation export tables: %w", err)
	}
	if tables < 2 {
		return nil
	}
	var active bool
	if err := queryRow(`SELECT EXISTS(SELECT 1 FROM archive_metadata WHERE key = 'conversation_export_initialized')`).Scan(&active); err != nil {
		return fmt.Errorf("checking conversation export state: %w", err)
	}
	if !active {
		return nil
	}
	// Without the tool journal, its schema later journals every session.
	for _, query := range pathEvidenceRepublishSQL[:(tables-1)*3] {
		if _, err := exec(query); err != nil {
			return fmt.Errorf("republishing path evidence: %w", err)
		}
	}
	return nil
}

// repairLegacySchemaBeforeInit adds legacy columns before schema initialization.
// The stale data marker is committed in the same transaction so a restart
// cannot skip the required full resync.
func repairLegacySchemaBeforeInit(ctx context.Context, w *writerHandle, progress OpenProgressFunc) error {
	tx, err := w.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("starting schema repair transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := make(migrationColumns).applyColumnMigrations(
		legacySchemaColumnMigrations(),
		func(query string, args ...any) rowScanner {
			return tx.QueryRowContext(ctx, query, args...)
		},
		func(query string, args ...any) (sql.Result, error) {
			return tx.ExecContext(ctx, query, args...)
		},
		progress,
	); err != nil {
		return err
	}
	version, _, err := readUserVersion(ctx, tx)
	if err != nil {
		return fmt.Errorf("reading repaired archive version: %w", err)
	}
	if err := writeUserVersion(ctx, tx, min(version, fullRebuildDataVersion()-1)); err != nil {
		return fmt.Errorf("marking repaired archive stale: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("committing schema repair: %w", err)
	}
	return nil
}

// artifactSessionQueueTriggerDropsSQL and artifactSessionQueueTriggerCreatesSQL
// together keep the three sessions-table triggers that populate
// artifact_export_queue upgradable across releases. They are applied here
// rather than in schema.sql because the CREATE bodies reference columns added
// by applySchemaColumnMigrations; running them at schema-init time would fire
// "no such column" errors against a legacy archive before those columns
// exist.
//
// The drops run BEFORE applySchemaColumnMigrations and the creates run AFTER:
// a trigger left over from a previous release must not still be attached to
// the sessions table while column migrations run, because a future
// migration that rebuilds the table (rather than a plain ALTER TABLE ADD
// COLUMN) would fail against a trigger body referencing columns mid-rebuild.
// Splitting the DDL this way keeps the table trigger-free for the duration
// of the migration step regardless of what a later migration needs to do.
//
// Every trigger additionally gates on the presence of an artifact origin
// (pg_sync_state key artifact_origin_id) so that archives which have never
// created or adopted an artifact origin never populate the export queue.
const artifactSessionQueueTriggerDropsSQL = `
DROP TRIGGER IF EXISTS artifact_sessions_insert_queue;
DROP TRIGGER IF EXISTS artifact_sessions_update_queue;
DROP TRIGGER IF EXISTS artifact_sessions_delete_queue;
`

const artifactSessionQueueTriggerCreatesSQL = `
CREATE TRIGGER IF NOT EXISTS artifact_sessions_insert_queue
AFTER INSERT ON sessions WHEN (
    NEW.machine = 'local' OR EXISTS (
        SELECT 1 FROM pg_sync_state
        WHERE key IN ('artifact_local_machine_name', 'artifact_local_installation_id')
          AND value = NEW.machine
    )
) AND EXISTS (
    SELECT 1 FROM pg_sync_state WHERE key = 'artifact_origin_id'
) BEGIN
    INSERT INTO artifact_export_queue(session_id) VALUES (NEW.id)
    ON CONFLICT(session_id) DO UPDATE SET
        enqueued_at = CASE WHEN pending = 0
            THEN strftime('%Y-%m-%dT%H:%M:%fZ','now') ELSE enqueued_at END,
        generation = generation + 1,
        pending = 1,
        rejected_generation = NULL,
        last_error = '',
        rejected_at = NULL;
END;

CREATE TRIGGER IF NOT EXISTS artifact_sessions_update_queue
AFTER UPDATE ON sessions
WHEN (
    OLD.machine = 'local' OR NEW.machine = 'local' OR EXISTS (
        SELECT 1 FROM pg_sync_state
        WHERE key IN ('artifact_local_machine_name', 'artifact_local_installation_id')
          AND (value = OLD.machine OR value = NEW.machine)
    )
) AND EXISTS (
    SELECT 1 FROM pg_sync_state WHERE key = 'artifact_origin_id'
) AND (
    OLD.project IS NOT NEW.project OR
    OLD.machine IS NOT NEW.machine OR
    OLD.agent IS NOT NEW.agent OR
    OLD.agent_label IS NOT NEW.agent_label OR
    OLD.entrypoint IS NOT NEW.entrypoint OR
    OLD.session_kind IS NOT NEW.session_kind OR
    OLD.first_message IS NOT NEW.first_message OR
    OLD.display_name IS NOT NEW.display_name OR
    OLD.session_name IS NOT NEW.session_name OR
    OLD.started_at IS NOT NEW.started_at OR
    OLD.ended_at IS NOT NEW.ended_at OR
    OLD.message_count IS NOT NEW.message_count OR
    OLD.user_message_count IS NOT NEW.user_message_count OR
    OLD.transcript_revision IS NOT NEW.transcript_revision OR
    OLD.parent_session_id IS NOT NEW.parent_session_id OR
    OLD.relationship_type IS NOT NEW.relationship_type OR
    OLD.total_output_tokens IS NOT NEW.total_output_tokens OR
    OLD.peak_context_tokens IS NOT NEW.peak_context_tokens OR
    OLD.has_total_output_tokens IS NOT NEW.has_total_output_tokens OR
    OLD.has_peak_context_tokens IS NOT NEW.has_peak_context_tokens OR
    OLD.is_automated IS NOT NEW.is_automated OR
    OLD.tool_failure_signal_count IS NOT NEW.tool_failure_signal_count OR
    OLD.tool_retry_count IS NOT NEW.tool_retry_count OR
    OLD.edit_churn_count IS NOT NEW.edit_churn_count OR
    OLD.consecutive_failure_max IS NOT NEW.consecutive_failure_max OR
    OLD.outcome IS NOT NEW.outcome OR
    OLD.outcome_confidence IS NOT NEW.outcome_confidence OR
    OLD.ended_with_role IS NOT NEW.ended_with_role OR
    OLD.final_failure_streak IS NOT NEW.final_failure_streak OR
    OLD.signals_pending_since IS NOT NEW.signals_pending_since OR
    OLD.compaction_count IS NOT NEW.compaction_count OR
    OLD.mid_task_compaction_count IS NOT NEW.mid_task_compaction_count OR
    OLD.context_pressure_max IS NOT NEW.context_pressure_max OR
    OLD.health_score IS NOT NEW.health_score OR
    OLD.health_grade IS NOT NEW.health_grade OR
    OLD.has_tool_calls IS NOT NEW.has_tool_calls OR
    OLD.has_context_data IS NOT NEW.has_context_data OR
    OLD.quality_signal_version IS NOT NEW.quality_signal_version OR
    OLD.short_prompt_count IS NOT NEW.short_prompt_count OR
    OLD.unstructured_start IS NOT NEW.unstructured_start OR
    OLD.missing_success_criteria_count IS NOT NEW.missing_success_criteria_count OR
    OLD.missing_verification_count IS NOT NEW.missing_verification_count OR
    OLD.duplicate_prompt_count IS NOT NEW.duplicate_prompt_count OR
    OLD.no_code_context_count IS NOT NEW.no_code_context_count OR
    OLD.runaway_tool_loop_count IS NOT NEW.runaway_tool_loop_count OR
    OLD.data_version IS NOT NEW.data_version OR
    OLD.cwd IS NOT NEW.cwd OR
    OLD.git_branch IS NOT NEW.git_branch OR
    OLD.structured_pr_links IS NOT NEW.structured_pr_links OR
    OLD.source_session_id IS NOT NEW.source_session_id OR
    OLD.source_version IS NOT NEW.source_version OR
    OLD.group_key IS NOT NEW.group_key OR
    OLD.transcript_fidelity IS NOT NEW.transcript_fidelity OR
    OLD.parser_malformed_lines IS NOT NEW.parser_malformed_lines OR
    OLD.is_truncated IS NOT NEW.is_truncated OR
    OLD.deleted_at IS NOT NEW.deleted_at OR
    OLD.created_at IS NOT NEW.created_at OR
    OLD.termination_status IS NOT NEW.termination_status
) BEGIN
    INSERT INTO artifact_export_queue(session_id) VALUES (NEW.id)
    ON CONFLICT(session_id) DO UPDATE SET
        enqueued_at = CASE WHEN pending = 0
            THEN strftime('%Y-%m-%dT%H:%M:%fZ','now') ELSE enqueued_at END,
        generation = generation + 1,
        pending = 1,
        rejected_generation = NULL,
        last_error = '',
        rejected_at = NULL;
END;

CREATE TRIGGER IF NOT EXISTS artifact_sessions_delete_queue
BEFORE DELETE ON sessions WHEN (
    OLD.machine = 'local' OR EXISTS (
        SELECT 1 FROM pg_sync_state
        WHERE key IN ('artifact_local_machine_name', 'artifact_local_installation_id')
          AND value = OLD.machine
    )
) AND EXISTS (
    SELECT 1 FROM pg_sync_state WHERE key = 'artifact_origin_id'
) BEGIN
    INSERT INTO artifact_export_queue(session_id) VALUES (OLD.id)
    ON CONFLICT(session_id) DO UPDATE SET
        enqueued_at = CASE WHEN pending = 0
            THEN strftime('%Y-%m-%dT%H:%M:%fZ','now') ELSE enqueued_at END,
        generation = generation + 1,
        pending = 1,
        rejected_generation = NULL,
        last_error = '',
        rejected_at = NULL;
END;
`

// migrateColumns adds columns introduced by this branch to databases created
// by older releases, then runs the data repairs required by a normal writable
// startup. When deferMaintenance is true on a populated archive, secondary
// index builds, index widenings, statistics optimization, and O(N) backfills
// are deferred to RunDeferredMaintenance so daemon HTTP startup stays O(1).
// Schema-only callers use applySchemaColumnMigrations directly.
func (db *DB) migrateColumns(ctx context.Context, progress OpenProgressFunc, deferMessageFTSRepair, deferMaintenance bool) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	w := db.getWriter()
	if err := ctx.Err(); err != nil {
		return err
	}
	progress.report("Migrating database columns")
	if err := migrateMoneyColumnsLocked(ctx, w); err != nil {
		return err
	}
	if _, err := w.ExecContext(ctx, modelPricingBandsSchemaSQL); err != nil {
		return fmt.Errorf("creating model pricing bands: %w", err)
	}
	if _, err := w.ExecContext(ctx, genAIPricingSchemaSQL); err != nil {
		return fmt.Errorf("creating GenAI pricing storage: %w", err)
	}
	if err := movePricingMetaLocked(ctx, w); err != nil {
		return err
	}
	if _, err := w.ExecContext(ctx, artifactSessionQueueTriggerDropsSQL); err != nil {
		return fmt.Errorf("dropping artifact session queue triggers: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := applySchemaColumnMigrations(ctx, w, progress); err != nil {
		return err
	}
	deferWork := false
	if deferMaintenance {
		populated, err := hasArchiveRowsLocked(ctx, w)
		if err != nil {
			return fmt.Errorf("checking archive rows for deferred maintenance: %w", err)
		}
		deferWork = populated
	}
	if err := addDialogueIsContent(ctx, w, progress, deferWork); err != nil {
		return err
	}
	if err := addMessageUsageCounters(ctx, w, progress); err != nil {
		return err
	}
	pending, err := usageCounterFillPending(w.QueryRowContext(ctx, usageCounterFillPendingSQL))
	if err != nil {
		return err
	}
	if !deferMessageFTSRepair && pending {
		progress.report("Filling message usage counters")
		if err := fillMessageUsageCounters(ctx, w); err != nil {
			return fmt.Errorf("filling message usage counters: %w", err)
		}
	}
	if _, err := w.ExecContext(ctx, artifactSessionQueueTriggerCreatesSQL); err != nil {
		return fmt.Errorf("installing artifact session queue triggers: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	progress.report("Updating database indexes and triggers")
	if err := installSyncMarkerSchemaLocked(ctx, w); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if deferWork {
		// Required by INDEXED BY and OpenReadOnly; secondary indexes and
		// widenings run in RunDeferredMaintenance after HTTP readiness.
		if _, err := w.Exec(ctx, `CREATE INDEX IF NOT EXISTS idx_messages_assistant_model
			ON messages(session_id, ordinal) WHERE role = 'assistant' AND model != ''`); err != nil {
			return fmt.Errorf("creating idx_messages_assistant_model: %w", err)
		}
		if err := ensureUsageIndexesLocked(ctx, w); err != nil {
			return err
		}
	} else {
		if err := db.createPartialIndexesLocked(ctx, w); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	deferred, err := ensureSubstringIndex(ctx, w, progress, deferMessageFTSRepair)
	if err != nil {
		return err
	}
	if deferred {
		db.searchIndexRepairPending.Store(true)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, err := w.ExecContext(ctx, toolCallFilesSchemaSQL); err != nil {
		return fmt.Errorf("creating file activity copy: %w", err)
	}
	if !deferWork {
		progress.report("Backfilling database metadata")
		if err := db.backfillIsAutomatedLocked(ctx, w); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := db.backfillToolCallFieldsLocked(ctx, w); err != nil {
			return err
		}
		if err := backfillToolCallReadFilePathsLocked(ctx, w); err != nil {
			return err
		}
		if err := db.backfillCommitLinksLocked(ctx, w); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	// Normalize legacy Devin message IDs synchronously before any background
	// rebuild copies pinned messages and recall evidence from this archive.
	// This is a no-op once user_version >= devinSourceUUIDScopeVersion.
	if err := scopeLegacyDevinSourceUUIDsLocked(ctx, w); err != nil {
		return err
	}
	if err := ensureConversationSchemaOptionsLocked(ctx, w, deferWork, db.usageOnlyStorage()); err != nil {
		return err
	}
	if err := restoreClaudeFastPricingLocked(ctx, w); err != nil {
		return err
	}
	if err := scopeLegacyPiSourceUUIDsLocked(ctx, w); err != nil {
		return err
	}

	if !deferWork {
		for _, spec := range deferredMigrationIndexSpecs {
			if _, err := w.ExecContext(ctx, spec.ddl); err != nil {
				return fmt.Errorf("creating %s: %w", spec.name, err)
			}
		}
		if err := backfillToolCallFilesLocked(ctx, w); err != nil {
			return err
		}
	}

	if _, err := w.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS remote_skipped_files (
			host       TEXT NOT NULL,
			path       TEXT NOT NULL,
			file_mtime INTEGER NOT NULL,
			PRIMARY KEY (host, path)
		)`,
	); err != nil {
		return fmt.Errorf(
			"creating post-migration tables and indexes: %w", err,
		)
	}

	if _, err := w.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS worktree_project_mappings (
			id          INTEGER PRIMARY KEY,
			machine     TEXT NOT NULL,
			path_prefix TEXT NOT NULL,
			layout      TEXT NOT NULL DEFAULT 'explicit',
			project     TEXT NOT NULL,
			pattern     TEXT NOT NULL DEFAULT '',
			original_project TEXT NOT NULL DEFAULT '',
			enabled     INTEGER NOT NULL DEFAULT 1,
			created_at  TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
			updated_at  TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
			UNIQUE(machine, path_prefix)
		);
		CREATE INDEX IF NOT EXISTS idx_worktree_project_mappings_match
			ON worktree_project_mappings(machine, enabled, path_prefix);
		CREATE INDEX IF NOT EXISTS idx_worktree_project_mappings_project
			ON worktree_project_mappings(machine, project);
		CREATE TABLE IF NOT EXISTS session_project_assignments (
			session_id       TEXT PRIMARY KEY,
			project          TEXT NOT NULL,
			original_project TEXT NOT NULL,
			inherited        INTEGER NOT NULL DEFAULT 0,
			created_at       TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
			updated_at       TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
		);
		CREATE TRIGGER IF NOT EXISTS trg_sessions_apply_project_assignment_insert
		AFTER INSERT ON sessions
		WHEN EXISTS (
			SELECT 1 FROM session_project_assignments WHERE session_id = NEW.id
		)
		BEGIN
			UPDATE sessions
			SET project = (
				SELECT project FROM session_project_assignments WHERE session_id = NEW.id
			)
			WHERE id = NEW.id;
		END;
		CREATE TRIGGER IF NOT EXISTS trg_sessions_apply_project_assignment_update
		AFTER UPDATE OF project ON sessions
		WHEN EXISTS (
			SELECT 1 FROM session_project_assignments
			WHERE session_id = NEW.id AND project != NEW.project
		)
		BEGIN
			UPDATE sessions
			SET project = (
				SELECT project FROM session_project_assignments WHERE session_id = NEW.id
			)
			WHERE id = NEW.id;
		END;
	`); err != nil {
		return fmt.Errorf(
			"creating project mapping tables: %w", err,
		)
	}
	if _, err := w.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS archive_metadata (
			key        TEXT PRIMARY KEY,
			value      TEXT NOT NULL,
			created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
			updated_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
		);
		CREATE TABLE IF NOT EXISTS project_identity_observations (
			session_id         TEXT NOT NULL DEFAULT '',
			source_archive_id   TEXT NOT NULL DEFAULT '',
			source_archive_salt TEXT NOT NULL DEFAULT '',
			project            TEXT NOT NULL,
			machine            TEXT NOT NULL,
			root_path          TEXT NOT NULL DEFAULT '',
			git_remote         TEXT NOT NULL DEFAULT '',
			git_remote_name    TEXT NOT NULL DEFAULT '',
			repository_path    TEXT NOT NULL DEFAULT '',
			worktree_name      TEXT NOT NULL DEFAULT '',
			worktree_root_path TEXT NOT NULL DEFAULT '',
			worktree_relationship TEXT NOT NULL DEFAULT 'unknown',
			checkout_state     TEXT NOT NULL DEFAULT 'unknown',
			git_branch         TEXT NOT NULL DEFAULT '',
			remote_resolution  TEXT NOT NULL DEFAULT 'unknown',
			remote_candidate_count INTEGER NOT NULL DEFAULT 0,
			observed_at        TEXT NOT NULL,
			normalized_remote  TEXT NOT NULL DEFAULT '',
			key_source         TEXT NOT NULL DEFAULT '',
			key                TEXT NOT NULL DEFAULT '',
			PRIMARY KEY (project, machine, root_path, git_remote)
		);
		CREATE INDEX IF NOT EXISTS idx_project_identity_observations_project
			ON project_identity_observations(project);
		CREATE TABLE IF NOT EXISTS session_project_identity_snapshots (
			session_id         TEXT PRIMARY KEY,
			project            TEXT NOT NULL,
			machine            TEXT NOT NULL,
			root_path          TEXT NOT NULL DEFAULT '',
			git_remote         TEXT NOT NULL DEFAULT '',
			git_remote_name    TEXT NOT NULL DEFAULT '',
			recorded_git_remote TEXT NOT NULL DEFAULT '',
			repository_path    TEXT NOT NULL DEFAULT '',
			worktree_name      TEXT NOT NULL DEFAULT '',
			worktree_root_path TEXT NOT NULL DEFAULT '',
			worktree_relationship TEXT NOT NULL DEFAULT 'unknown',
			checkout_state     TEXT NOT NULL DEFAULT 'unknown',
			git_branch         TEXT NOT NULL DEFAULT '',
			remote_resolution  TEXT NOT NULL DEFAULT 'unknown',
			remote_candidate_count INTEGER NOT NULL DEFAULT 0,
			observed_at        TEXT NOT NULL,
			normalized_remote  TEXT NOT NULL DEFAULT '',
			key_source         TEXT NOT NULL DEFAULT '',
			key                TEXT NOT NULL DEFAULT '',
			path_exact         INTEGER NOT NULL DEFAULT 0,
			FOREIGN KEY (session_id) REFERENCES sessions(id) ON DELETE CASCADE
		);
		CREATE INDEX IF NOT EXISTS idx_session_project_identity_snapshots_evidence
			ON session_project_identity_snapshots(
				machine, root_path, git_remote, observed_at DESC, session_id
			);
		CREATE INDEX IF NOT EXISTS idx_session_project_identity_snapshots_root_obs
			ON session_project_identity_snapshots(
				machine, root_path, observed_at DESC
			) WHERE root_path != '';
		CREATE INDEX IF NOT EXISTS idx_session_project_identity_snapshots_repo
			ON session_project_identity_snapshots(
				machine, repository_path, observed_at DESC
			) WHERE repository_path != '';
	`); err != nil {
		return fmt.Errorf(
			"creating project identity metadata: %w", err,
		)
	}
	if _, err := w.ExecContext(ctx, projectIdentityRevisionSchemaSQL); err != nil {
		return fmt.Errorf("creating project identity revision triggers: %w", err)
	}
	if _, err := w.ExecContext(ctx, projectIdentitySnapshotInvariantSchemaSQL); err != nil {
		return fmt.Errorf("creating project identity snapshot trigger: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if !deferWork {
		if err := db.scrubProjectIdentityGitRemoteCredentialsLocked(ctx, w); err != nil {
			return err
		}
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	if err := db.ensureUsageEventsSchemaLocked(ctx, w); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := db.ensureCursorUsageEventsSchemaLocked(ctx, w, deferWork); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if deferWork {
		needed, err := db.deferredMaintenanceNeededLocked(ctx, w)
		if err != nil {
			return err
		}
		db.deferredMaintenancePending.Store(needed)
		return nil
	}
	if err := requeueInvalidArtifactPublicationsLocked(ctx, w); err != nil {
		return err
	}

	runRepair, err := db.shouldRunTokenCoverageRepairLocked(ctx, w)
	if err != nil {
		return err
	}
	if runRepair {
		if err := db.backfillTokenCoverageFlagsLocked(ctx, w); err != nil {
			return err
		}
		if err := db.markTokenCoverageRepairDoneLocked(ctx, w); err != nil {
			return err
		}
	}
	if err := db.backfillSessionGitBranchFromSnapshotsLocked(ctx, w); err != nil {
		return err
	}
	return db.markDeferredMaintenanceDoneLocked(ctx, w)
}

const modelPricingBandsSchemaSQL = `
CREATE TABLE IF NOT EXISTS model_pricing_bands (
    model_pattern TEXT NOT NULL
        REFERENCES model_pricing(model_pattern) ON DELETE CASCADE,
    above_input_tokens INTEGER NOT NULL,
    input_microdollars_per_mtok INTEGER NOT NULL,
    output_microdollars_per_mtok INTEGER NOT NULL,
    cache_creation_microdollars_per_mtok INTEGER NOT NULL,
    cache_creation_1h_microdollars_per_mtok INTEGER NOT NULL DEFAULT 0,
    cache_read_microdollars_per_mtok INTEGER NOT NULL,
    updated_at TEXT NOT NULL
        DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
    PRIMARY KEY (model_pattern, above_input_tokens)
);`

const genAIPricingSchemaSQL = `
CREATE TABLE IF NOT EXISTS genai_pricing (
    singleton INTEGER PRIMARY KEY,
    version TEXT NOT NULL,
    source_ref TEXT NOT NULL DEFAULT '',
    source TEXT NOT NULL,
    data_json BLOB NOT NULL,
    updated_at TEXT NOT NULL
        DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
);`

const (
	bootstrapArtifactExportQueueSQL = `
		INSERT OR IGNORE INTO artifact_export_queue(session_id)
		SELECT id FROM sessions
		WHERE (
			machine = 'local' OR machine IN (
				SELECT value FROM pg_sync_state
				WHERE key IN ('artifact_local_machine_name', 'artifact_local_installation_id')
			)
		) AND deleted_at IS NULL`
	requeueArtifactExportsSQL = `
		INSERT INTO artifact_export_queue(session_id)
		SELECT id FROM sessions
		WHERE (
			machine = 'local' OR machine IN (
				SELECT value FROM pg_sync_state
				WHERE key IN ('artifact_local_machine_name', 'artifact_local_installation_id')
			)
		) AND deleted_at IS NULL
		ON CONFLICT(session_id) DO UPDATE SET
			enqueued_at = CASE WHEN pending = 0
				THEN strftime('%Y-%m-%dT%H:%M:%fZ','now') ELSE enqueued_at END,
			generation = generation + 1,
			pending = 1,
			rejected_generation = NULL,
			last_error = '',
			rejected_at = NULL`
	requeueArtifactOriginExportsSQL = `
		INSERT INTO artifact_export_queue(session_id)
		SELECT id FROM sessions
		WHERE (
			machine = 'local' OR machine IN (
				SELECT value FROM pg_sync_state
				WHERE key IN ('artifact_local_machine_name', 'artifact_local_installation_id')
			)
		) AND deleted_at IS NULL
		UNION
		SELECT session_id FROM artifact_publications
		WHERE origin = ?
		ON CONFLICT(session_id) DO UPDATE SET
			enqueued_at = CASE WHEN pending = 0
				THEN strftime('%Y-%m-%dT%H:%M:%fZ','now') ELSE enqueued_at END,
			generation = generation + 1,
			pending = 1,
			rejected_generation = NULL,
			last_error = '',
			rejected_at = NULL`
)

func requeueInvalidArtifactPublicationsLocked(ctx context.Context, w *writerHandle) error {
	_, err := w.Exec(ctx, `
		INSERT INTO artifact_export_queue(session_id)
		SELECT session_id
		FROM artifact_publications
		WHERE origin = (
			SELECT value FROM pg_sync_state WHERE key = 'artifact_origin_id'
		) AND (session_id = '' OR instr(session_id, '~') > 0)
		ON CONFLICT(session_id) DO UPDATE SET
			enqueued_at = strftime('%Y-%m-%dT%H:%M:%fZ','now'),
			generation = artifact_export_queue.generation + 1,
			pending = 1,
			rejected_generation = NULL,
			last_error = '',
			rejected_at = NULL
		WHERE artifact_export_queue.pending = 0`)
	if err != nil {
		return fmt.Errorf("requeueing invalid artifact publications: %w", err)
	}
	return nil
}

var populateArtifactOriginQueueTx = func(ctx context.Context, tx *sql.Tx, origin string, requeue bool) error {
	statement := bootstrapArtifactExportQueueSQL
	action := "bootstrapping"
	args := []any(nil)
	if requeue {
		statement = requeueArtifactOriginExportsSQL
		action = "requeueing"
		args = append(args, origin)
	}
	if _, err := tx.ExecContext(ctx, statement, args...); err != nil {
		return fmt.Errorf("%s artifact export queue: %w", action, err)
	}
	return nil
}

// EnsureArtifactOrigin atomically persists candidate when no origin exists and
// bootstraps every pre-existing local session into the export queue. A
// concurrent initializer's committed origin wins and is returned unchanged.
func (db *DB) EnsureArtifactOrigin(ctx context.Context, candidate string) (string, error) {
	return db.setArtifactOrigin(ctx, candidate, false)
}

// AdoptArtifactOrigin atomically persists an authoritative configured origin
// and populates its export queue. Replacing an established origin re-dirties
// every live local session so clean rows from the previous origin are
// published again.
func (db *DB) AdoptArtifactOrigin(ctx context.Context, origin string) error {
	_, err := db.setArtifactOrigin(ctx, origin, true)
	return err
}

func (db *DB) setArtifactOrigin(ctx context.Context, origin string, adopt bool) (string, error) {
	resolved := origin
	err := db.Update(ctx, func(tx *sql.Tx) error {
		if err := lockArtifactPublicationTx(ctx, tx); err != nil {
			return err
		}
		var existing string
		err := tx.QueryRowContext(ctx,
			`SELECT value FROM pg_sync_state WHERE key = 'artifact_origin_id'`,
		).Scan(&existing)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("reading artifact origin: %w", err)
		}
		if err == nil && existing != "" {
			if !adopt || existing == origin {
				resolved = existing
				return nil
			}
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO pg_sync_state (key, value)
			 VALUES ('artifact_origin_id', ?)
			 ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
			origin,
		); err != nil {
			return fmt.Errorf("persisting artifact origin: %w", err)
		}
		if err := populateArtifactOriginQueueTx(ctx, tx, origin, true); err != nil {
			return err
		}
		resolved = origin
		return nil
	})
	if err != nil {
		return "", err
	}
	return resolved, nil
}

// BootstrapArtifactExportQueue enqueues every live locally-owned session
// once. Called by maintenance and tests that already own origin lifecycle;
// normal origin initialization uses EnsureArtifactOrigin so the origin and
// queue commit atomically.
func (db *DB) BootstrapArtifactExportQueue(ctx context.Context) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	_, err := db.getWriter().Exec(ctx, bootstrapArtifactExportQueueSQL)
	if err != nil {
		return fmt.Errorf("bootstrapping artifact export queue: %w", err)
	}
	return nil
}

// RequeueAllArtifactExports forces every live locally-owned session pending
// with a bumped generation. Called when a divergent artifact origin is
// adopted: BootstrapArtifactExportQueue is INSERT OR IGNORE, so a session
// already acknowledged (pending=0) under the previous origin would be skipped
// and never re-verified under the new origin. This re-dirties the ledger so
// the new origin publishes every owned session. The ON CONFLICT clause matches
// the session queue triggers' generation semantics.
func (db *DB) RequeueAllArtifactExports(ctx context.Context) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	_, err := db.getWriter().Exec(ctx, requeueArtifactExportsSQL)
	if err != nil {
		return fmt.Errorf("requeueing artifact export queue: %w", err)
	}
	return nil
}

// syncMarkerSchemaSQL creates the sync_marker index and the triggers that
// keep it equal to the max of created_at, local_modified_at, ended_at,
// started_at, and file_mtime, normalized to ms-precision UTC text. This is
// the SQL twin of the max-of-signals sync marker computation; the
// PostgreSQL push computes the same value in Go (see internal/postgres).
// MAX(a,b,...) returns NULL if any argument is NULL, hence the COALESCEs.
// Every signal, including created_at, falls back to the empty string when
// missing or unparseable — there is deliberately NO raw-string fallback for
// created_at: the raw value would participate in MAX, and because letters
// sort above digits a malformed created_at like "not-a-timestamp" would
// permanently beat every normalized "2026-..." timestamp, become the
// session's marker, advance the push cutoff, and exclude all future real
// changes from the incremental window. The Go computation drops an
// unparseable CreatedAt from its max the same way. A session whose ONLY
// signal is a malformed created_at therefore gets marker ” and is
// invisible to incremental windows, matching the PG push's window
// semantics; a full rebuild still covers it.
// AFTER UPDATE OF only fires on the five source columns, and the trigger
// body writes only sync_marker, so it cannot recurse.
// Annotation writes advance sync_marker directly and leave these signals alone.
//
// This lives here rather than in schema.sql because schema.sql runs
// unconditionally on every Open() (via db.init) before
// applySchemaColumnMigrations has a chance to add sync_marker to a
// pre-existing sessions table, and a trigger body referencing a column that
// doesn't exist yet fails to create. Running it here, right after the
// column migration, guarantees the column is present first.
//
// The unconditional DROP followed by CREATE IF NOT EXISTS mirrors the
// project-identity journal triggers in schema.sql: the DROP propagates
// trigger-body updates on the next Open, while IF NOT EXISTS keeps two
// concurrent Opens from colliding when both pass the DROP before either
// CREATE runs (see TestMigrationRace).
const syncMarkerSchemaSQL = `
CREATE INDEX IF NOT EXISTS idx_sessions_sync_marker ON sessions(sync_marker);

DROP TRIGGER IF EXISTS trg_sessions_sync_marker_insert;
CREATE TRIGGER IF NOT EXISTS trg_sessions_sync_marker_insert
AFTER INSERT ON sessions
BEGIN
    UPDATE sessions SET sync_marker = MAX(
        COALESCE(strftime('%Y-%m-%dT%H:%M:%fZ', NEW.created_at), ''),
        COALESCE(strftime('%Y-%m-%dT%H:%M:%fZ', NEW.local_modified_at), ''),
        COALESCE(strftime('%Y-%m-%dT%H:%M:%fZ', NEW.ended_at), ''),
        COALESCE(strftime('%Y-%m-%dT%H:%M:%fZ', NEW.started_at), ''),
        COALESCE(strftime('%Y-%m-%dT%H:%M:%fZ', NEW.file_mtime / 1000000000.0, 'unixepoch'), '')
    ) WHERE id = NEW.id;
END;

DROP TRIGGER IF EXISTS trg_sessions_sync_marker_update;
CREATE TRIGGER IF NOT EXISTS trg_sessions_sync_marker_update
AFTER UPDATE OF created_at, local_modified_at, ended_at, started_at, file_mtime ON sessions
BEGIN
    UPDATE sessions SET sync_marker = MAX(
        COALESCE(strftime('%Y-%m-%dT%H:%M:%fZ', NEW.created_at), ''),
        COALESCE(strftime('%Y-%m-%dT%H:%M:%fZ', NEW.local_modified_at), ''),
        COALESCE(strftime('%Y-%m-%dT%H:%M:%fZ', NEW.ended_at), ''),
        COALESCE(strftime('%Y-%m-%dT%H:%M:%fZ', NEW.started_at), ''),
        COALESCE(strftime('%Y-%m-%dT%H:%M:%fZ', NEW.file_mtime / 1000000000.0, 'unixepoch'), '')
    ) WHERE id = NEW.id;
END;
`

const automationAuditSchemaSQL = `
DROP TRIGGER IF EXISTS trg_sessions_automation_audit;
CREATE TRIGGER IF NOT EXISTS trg_sessions_automation_audit
AFTER UPDATE OF session_kind, entrypoint, first_message, user_message_count, is_automated, transcript_revision ON sessions
WHEN NEW.session_kind IS NOT OLD.session_kind
  OR NEW.entrypoint IS NOT OLD.entrypoint
  OR NEW.first_message IS NOT OLD.first_message
  OR NEW.user_message_count IS NOT OLD.user_message_count
  OR NEW.is_automated IS NOT OLD.is_automated
  OR NEW.transcript_revision IS NOT OLD.transcript_revision
BEGIN
    UPDATE sessions SET automation_audit = 1
    WHERE id = NEW.id AND automation_audit <> 1;
END;
`

// backfillSyncMarkerSQL computes sync_marker for rows written before
// the column existed. It is the SQL twin of the trigger bodies above:
// the max of created_at, local_modified_at, ended_at, started_at, and
// file_mtime, normalized to ms-precision UTC text; both the PostgreSQL and
// ClickHouse pushes select their candidates against it (see
// ListSessionsForMirrorWindow).
// Every field, including created_at, falls back to the empty string
// when missing or unparseable; see syncMarkerSchemaSQL for why created_at
// must not fall back to its raw value (a malformed string would poison the
// MAX and permanently advance the push cutoff past every real timestamp).
// The WHERE clause makes it idempotent and cheap once every row has a
// marker.
const backfillSyncMarkerSQL = `UPDATE sessions SET sync_marker = MAX(
    COALESCE(strftime('%Y-%m-%dT%H:%M:%fZ', created_at), ''),
    COALESCE(strftime('%Y-%m-%dT%H:%M:%fZ', local_modified_at), ''),
    COALESCE(strftime('%Y-%m-%dT%H:%M:%fZ', ended_at), ''),
    COALESCE(strftime('%Y-%m-%dT%H:%M:%fZ', started_at), ''),
    COALESCE(strftime('%Y-%m-%dT%H:%M:%fZ', file_mtime / 1000000000.0, 'unixepoch'), '')
) WHERE sync_marker IS NULL`

// installSyncMarkerSchemaLocked applies syncMarkerSchemaSQL and the
// sync_marker backfill in ONE write transaction. The DROP/CREATE trigger
// pairs must not be split across transactions: with a trigger absent,
// another handle on the same archive (a CLI command racing the daemon's
// startup, or a second concurrent Open) could update a session without
// refreshing sync_marker, leaving a stale marker that permanently hides
// the change from incremental mirror windows. The backfill rides in the
// same transaction so no writer can observe triggers without markers.
// Safe to run on every startup: the CREATE IF NOT EXISTS statements and
// the backfill's WHERE sync_marker IS NULL clause make it a no-op once
// the archive is caught up.
func installSyncMarkerSchemaLocked(ctx context.Context, w *writerHandle) error {
	tx, err := w.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("beginning sync_marker schema transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, syncMarkerSchemaSQL); err != nil {
		return fmt.Errorf("creating sync_marker index and triggers: %w", err)
	}
	// Install column-dependent triggers after migrations in the same transaction.
	if _, err := tx.ExecContext(ctx, automationAuditSchemaSQL); err != nil {
		return fmt.Errorf("creating automation audit trigger: %w", err)
	}
	if _, err := tx.ExecContext(ctx, backfillSyncMarkerSQL); err != nil {
		return fmt.Errorf("backfilling sync_marker: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("committing sync_marker schema: %w", err)
	}
	return nil
}

func execSchemaBatches(ctx context.Context, exec func(context.Context, string, ...any) (sql.Result, error)) error {
	// The driver copies the remaining SQL after each statement. Split only
	// at explicit boundaries so semicolons inside triggers stay intact.
	for batch := range strings.SplitSeq(schemaSQL, "\n-- schema batch\n") {
		if _, err := exec(ctx, batch); err != nil {
			return err
		}
	}
	return nil
}

// execSchemaScriptLocked applies schema.sql inside one write transaction.
// The script drops and recreates the deletion-journal and identity-journal
// triggers to propagate trigger-body updates on upgrade; without a
// transaction, another process's session delete could land in the window
// where a trigger is absent, skipping the journal row that incremental
// replica consumers (PG tombstones) rely on.
func execSchemaScriptLocked(ctx context.Context, w *writerHandle) error {
	tx, err := w.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("beginning schema script transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var legacyImageText bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='image_text_cache') AND NOT EXISTS(SELECT 1 FROM pragma_table_info('image_text_cache') WHERE name='id')`).Scan(&legacyImageText); err != nil {
		return fmt.Errorf("checking legacy image text schema: %w", err)
	}
	if legacyImageText {
		// Unreleased builds stored image text in a separate, rebuildable index.
		if err := markImageTextSessionsModifiedTx(ctx, tx); err != nil {
			return fmt.Errorf("marking legacy image text sessions modified: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM stats WHERE key=?`, imageTextBackfillKey); err != nil {
			return fmt.Errorf("resetting legacy image text backfill: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `
			DROP TRIGGER IF EXISTS image_text_session_delete;
			DROP TABLE IF EXISTS image_text_fts;
			DROP TABLE IF EXISTS image_text_cjk_fts;
			DROP TABLE IF EXISTS image_text_occurrences;
			DROP TABLE image_text_cache;
		`); err != nil {
			return fmt.Errorf("removing legacy image text schema: %w", err)
		}
	}
	if err := execSchemaBatches(ctx, tx.ExecContext); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("committing schema script: %w", err)
	}
	return nil
}

func (db *DB) scrubProjectIdentityGitRemoteCredentialsLocked(ctx context.Context,
	w *writerHandle,
) error {
	var completed string
	err := w.QueryRow(ctx, `SELECT value FROM stats WHERE key = ?`,
		projectIdentityRemoteScrubCompletedKey).Scan(&completed)
	if err == nil && completed == "1" {
		return nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("checking project identity remote scrub marker: %w", err)
	}
	tx, err := w.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("starting project identity remote scrub: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM project_identity_observations
		WHERE git_remote = ''
		  AND EXISTS (
			SELECT 1 FROM project_identity_observations remote
			WHERE remote.project = project_identity_observations.project
			  AND remote.machine = project_identity_observations.machine
			  AND remote.root_path = project_identity_observations.root_path
			  AND remote.git_remote != ''
		  )`); err != nil {
		return fmt.Errorf("removing stale project identity root fallbacks: %w", err)
	}
	if err := scrubProjectIdentityGitRemoteCredentialsTx(
		ctx, tx,
	); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO stats (key, value) VALUES (?, '1')
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
		projectIdentityRemoteScrubCompletedKey,
	); err != nil {
		return fmt.Errorf("marking project identity remote scrub complete: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("committing project identity remote scrub: %w", err)
	}
	return nil
}

// createPartialIndexesLocked creates partial indexes that are not
// covered by the initial schema DDL. Idempotent via IF NOT EXISTS.
func (db *DB) createPartialIndexesLocked(ctx context.Context, w *writerHandle) error {
	var terminalIndexExists bool
	if err := w.QueryRow(ctx, `SELECT EXISTS (
		SELECT 1 FROM sqlite_master WHERE type = 'index'
		AND name = 'idx_tool_result_events_terminal'
	)`).Scan(&terminalIndexExists); err != nil {
		return fmt.Errorf("checking activity terminal index: %w", err)
	}
	if !terminalIndexExists {
		log.Print("building SQLite activity index; startup waits for the tool-result scan to finish")
	}
	if err := dropLegacyClaudeSnapshotIndexLocked(ctx, w); err != nil {
		return err
	}
	for _, spec := range deferredPartialIndexSpecs {
		if _, err := w.ExecContext(ctx, spec.ddl); err != nil {
			return fmt.Errorf("creating index %s: %w", spec.name, err)
		}
	}
	if _, err := w.ExecContext(ctx, assistantModelIndexSQL); err != nil {
		return fmt.Errorf("creating idx_messages_assistant_model: %w", err)
	}
	if err := ensureUsageIndexesLocked(ctx, w); err != nil {
		return err
	}
	for _, spec := range widenedArchiveIndexSpecs {
		if err := ensureIndexColumnsLocked(ctx, w, spec.name, spec.columns, spec.ddl); err != nil {
			return err
		}
	}
	if err := ensureAnalyticsIndexLocked(ctx, w); err != nil {
		return err
	}
	return ensureActiveSessionSourceAndInsightIndexesLocked(ctx, w)
}

var messageSessionRoleIndexColumns = []string{
	"session_id", "role", "is_system", "has_thinking", "has_tool_use", "source_subtype",
}

var messageVelocityIndexColumns = []string{
	"session_id", "ordinal", "role", "timestamp", "content_length",
	"model", "is_system", "source_subtype", "source_type", "has_thinking",
}

var usageSessionCoveringIndexColumns = []string{
	"session_id", "ordinal", "timestamp", "role", "model",
	"provider_id", "claude_message_id", "claude_request_id", "token_usage", "source_uuid",
	"usage_output_tokens", "usage_web_search_requests",
}

func ensureUsageIndexesLocked(ctx context.Context, w *writerHandle) error {
	var supersededUsageIndex int
	if err := w.QueryRow(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM sqlite_master
			WHERE type = 'index' AND name = 'idx_messages_usage_covering'
		)`).Scan(&supersededUsageIndex); err != nil {
		return fmt.Errorf("probing superseded usage covering index: %w", err)
	}
	if supersededUsageIndex != 0 {
		log.Printf("rebuilding SQLite usage indexes; startup continues after the archive index migration completes")
	}
	if _, err := w.Exec(ctx, `DROP INDEX IF EXISTS idx_messages_usage_covering`); err != nil {
		return fmt.Errorf("dropping superseded usage covering index: %w", err)
	}
	if err := ensureIndexColumnsLocked(ctx,
		w, "idx_messages_usage_timestamp", []string{"timestamp", "session_id"},
		`CREATE INDEX IF NOT EXISTS idx_messages_usage_timestamp
		 ON messages(timestamp, session_id)
		 WHERE token_usage != '' AND model != '' AND model != '<synthetic>'`,
	); err != nil {
		return err
	}
	if err := ensureIndexColumnsLocked(ctx,
		w, "idx_messages_usage_session_covering", usageSessionCoveringIndexColumns,
		`CREATE INDEX IF NOT EXISTS idx_messages_usage_session_covering
		 ON messages(session_id, ordinal, timestamp, role, model, provider_id,
		             claude_message_id, claude_request_id, token_usage, source_uuid,
		             usage_output_tokens, usage_web_search_requests)
		 WHERE token_usage != '' AND model != '' AND model != '<synthetic>'`,
	); err != nil {
		return err
	}
	if err := ensureIndexColumnsLocked(ctx,
		w, "idx_messages_activity_timestamp",
		[]string{"timestamp", "session_id", "ordinal", "model"},
		`CREATE INDEX IF NOT EXISTS idx_messages_activity_timestamp
		 ON messages(timestamp, session_id, ordinal, model)
		 WHERE role = 'assistant' AND model != '<synthetic>'`,
	); err != nil {
		return err
	}
	return nil
}

// dropLegacyClaudeSnapshotIndexLocked drops the older Claude snapshot index
// that also required a request ID. Claude Agent SDK transcripts omit
// requestId, so snapshot lookups now match on the message ID alone and the
// older predicate no longer covers them. The caller recreates the index.
func dropLegacyClaudeSnapshotIndexLocked(ctx context.Context, w *writerHandle) error {
	var ddl sql.NullString
	if err := w.QueryRow(ctx, `
		SELECT sql FROM sqlite_master
		WHERE type = 'index' AND name = 'idx_messages_claude_snapshot'
	`).Scan(&ddl); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return fmt.Errorf("probing Claude snapshot index: %w", err)
	}
	normalized := strings.Join(strings.Fields(ddl.String), " ")
	if !strings.Contains(normalized, "claude_request_id != ''") {
		return nil
	}
	populated, err := tableHasRowsLocked(ctx, w, "messages")
	if err != nil {
		return fmt.Errorf("checking rows for Claude snapshot index: %w", err)
	}
	if populated {
		log.Printf("rebuilding stale SQLite index idx_messages_claude_snapshot; " +
			"startup continues after the archive index migration completes")
	}
	if _, err := w.Exec(ctx, `DROP INDEX IF EXISTS idx_messages_claude_snapshot`); err != nil {
		return fmt.Errorf("dropping stale Claude snapshot index: %w", err)
	}
	return nil
}

func ensureIndexColumnsLocked(ctx context.Context,
	w *writerHandle, name string, want []string, ddl string,
) error {
	return ensureIndexColumnsWithHookLocked(ctx, w, name, want, ddl, nil)
}

func ensureIndexColumnsWithHookLocked(ctx context.Context,
	w *writerHandle, name string, want []string, ddl string, afterDrop func(),
) error {
	// Read the columns and table together so a concurrent rebuild cannot
	// drop the index between the two reads.
	var columns, table sql.NullString
	if err := w.QueryRow(ctx, `SELECT `+indexColumnsSQL+`,
		(SELECT tbl_name FROM sqlite_master WHERE type = 'index' AND name = ?)`,
		name, name).Scan(&columns, &table); err != nil {
		return fmt.Errorf("probing index %s: %w", name, err)
	}
	if columns.String != strings.Join(want, ",") {
		populated := false
		if columns.Valid && columns.String != "" && table.Valid {
			var err error
			if populated, err = tableHasRowsLocked(ctx, w, table.String); err != nil {
				return fmt.Errorf("checking rows for index %s: %w", name, err)
			}
		}
		// Fresh archives rebuild schema.sql's older form instantly; only populated ones wait.
		if populated {
			log.Printf(
				"rebuilding stale SQLite index %s; startup continues after the archive index migration completes",
				name,
			)
		}
		// Run DROP and CREATE in one transaction so concurrent WAL readers
		// using INDEXED BY never observe a window where the index is absent.
		tx, err := w.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("starting index %s rebuild: %w", name, err)
		}
		defer func() { _ = tx.Rollback() }()
		if _, err := tx.ExecContext(ctx,
			`DROP INDEX IF EXISTS `+name,
		); err != nil {
			return fmt.Errorf("dropping stale index %s: %w", name, err)
		}
		if afterDrop != nil {
			afterDrop()
		}
		if _, err := tx.ExecContext(ctx, ddl); err != nil {
			return fmt.Errorf("creating index %s: %w", name, err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("committing index %s rebuild: %w", name, err)
		}
	}
	return nil
}

func tableHasRowsLocked(ctx context.Context, w *writerHandle, table string) (bool, error) {
	var populated bool
	if err := w.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM "`+table+`")`,
	).Scan(&populated); err != nil {
		return false, err
	}
	return populated, nil
}

const clearAutomationAuditSQL = `UPDATE sessions SET automation_audit = 0 WHERE automation_audit = 1`

// backfillIsAutomatedLocked audits stale sessions, or all sessions when the
// classifier changes. The writer is exclusively owned during the audit, and
// interrupted audits leave stale rows for retry.
func (db *DB) backfillIsAutomatedLocked(ctx context.Context, w *writerHandle) error {
	current := ClassifierHash()
	var stored string
	err := w.QueryRow(ctx,
		`SELECT value FROM stats WHERE key = ?`,
		ClassifierHashKey,
	).Scan(&stored)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf(
			"probing classifier hash: %w", err,
		)
	}
	matchingHash := stored == current
	if db.usageOnlyStorage() {
		if err := applyUsageOnlyMetadataAutomation(ctx, w, matchingHash); err != nil {
			return err
		}
		if err := reconcileParentlessWorkers(ctx, w, matchingHash); err != nil {
			return err
		}
		if _, err := w.Exec(ctx, clearAutomationAuditSQL); err != nil {
			return fmt.Errorf("marking automation audit rows fresh: %w", err)
		}
		// Usage-only archives deliberately discard the text this migration
		// audits. Session writes classify while raw parser/importer data is
		// still available, so the stored flag is the durable authority here.
		_, err := w.Exec(ctx,
			`INSERT INTO stats (key, value) VALUES (?, ?)
			 ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
			ClassifierHashKey, current,
		)
		if err != nil {
			return fmt.Errorf("storing classifier hash: %w", err)
		}
		return nil
	}

	patterns := snapshotAutomationPatterns()
	var setIDs, clearIDs []string
	if matchingHash {
		setIDs, clearIDs, err = auditAutomatedMatchingHash(ctx, w, patterns)
	} else {
		setIDs, clearIDs, err = auditAutomatedFull(ctx, w, patterns)
	}
	if err != nil {
		return err
	}

	if err := batchUpdateAutomated(ctx,
		w, setIDs, 1,
	); err != nil {
		return err
	}
	if err := batchUpdateAutomated(ctx,
		w, clearIDs, 0,
	); err != nil {
		return err
	}
	if err := reconcileParentlessWorkers(ctx, w, matchingHash); err != nil {
		return err
	}
	if _, err := w.Exec(ctx,
		clearAutomationAuditSQL,
	); err != nil {
		return fmt.Errorf("marking automation audit rows fresh: %w", err)
	}

	if len(setIDs) > 0 || len(clearIDs) > 0 {
		log.Printf(
			"migration: recomputed is_automated"+
				" (set %d, cleared %d)",
			len(setIDs), len(clearIDs),
		)
	}

	// stats.value is INTEGER affinity; SQLite stores hex text
	// here verbatim. Switching to STRICT tables would require
	// moving this row to a TEXT-typed table.
	if _, err := w.Exec(ctx,
		`INSERT INTO stats (key, value) VALUES (?, ?)
		 ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
		ClassifierHashKey, current,
	); err != nil {
		return fmt.Errorf(
			"storing classifier hash: %w", err,
		)
	}
	return nil
}

// The original field backfill covered only edits and writes. Recover reads
// from archived input even when the provider's recording is gone.
func backfillToolCallReadFilePathsLocked(ctx context.Context, w *writerHandle) error {
	var done bool
	if err := w.QueryRow(ctx, `SELECT EXISTS(
		SELECT 1 FROM stats WHERE key = ? AND value = 1)`,
		toolCallReadFilePathBackfillStatsKey).Scan(&done); err != nil {
		return fmt.Errorf("checking read path backfill: %w", err)
	}
	if done {
		return nil
	}
	tx, err := w.Begin(ctx)
	if err != nil {
		return fmt.Errorf("beginning read path backfill: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := repairReadPathsTx(ctx, tx, ""); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO stats (key, value) VALUES (?, 1)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`, toolCallReadFilePathBackfillStatsKey); err != nil {
		return fmt.Errorf("marking read path backfill: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("committing read path backfill: %w", err)
	}
	return nil
}

// A replacement archive runs migrations before it has any sessions. Repair
// each batch of preserved sessions in its copy transaction, independently
// of the archive-wide completion marker.
func repairReadPathsTx(ctx context.Context, tx *sql.Tx, tempIDsTable string) error {
	var scope string
	if tempIDsTable != "" {
		scope = " AND session_id IN (SELECT id FROM " + tempIDsTable + ")"
	}
	// Keep the exact repair set for both updates, excluding calls without a
	// usable path.
	if _, err := tx.ExecContext(ctx, `
		CREATE TEMP TABLE read_path_repairs AS
		WITH paths AS MATERIALIZED (
			SELECT id, session_id, agentsview_read_path((SELECT agent FROM sessions WHERE id = tool_calls.session_id), input_json) AS path
			FROM tool_calls
			WHERE category = 'Read' AND (file_path IS NULL OR file_path = '')
			  AND input_json IS NOT NULL`+scope+`
		)
		SELECT id, session_id, path
		FROM paths WHERE path <> '';
		UPDATE tool_calls SET file_path = r.path FROM read_path_repairs r
		WHERE tool_calls.id = r.id`); err != nil {
		return fmt.Errorf("backfilling read paths: %w", err)
	}
	// Advance the mirror cursor even for same-millisecond or future markers.
	if _, err := tx.ExecContext(ctx, `
		UPDATE sessions SET local_modified_at = MAX(
			strftime('%Y-%m-%dT%H:%M:%fZ', 'now'),
			COALESCE(strftime('%Y-%m-%dT%H:%M:%fZ', sync_marker, '+0.001 seconds'), ''),
			COALESCE(strftime('%Y-%m-%dT%H:%M:%fZ', local_modified_at, '+0.001 seconds'), '')
		) WHERE id IN (SELECT DISTINCT session_id FROM read_path_repairs);
		DROP TABLE temp.read_path_repairs`); err != nil {
		return fmt.Errorf("marking sessions with repaired read paths: %w", err)
	}
	return nil
}

// backfillToolCallFieldsLocked fills file_path and call_index on tool_calls
// rows that predate those columns. file_path is extracted from valid JSON
// only (raw-diff inputs stay NULL); call_index is the 0-based position within
// the message by insertion id. Both UPDATEs touch only NULL rows, so the work
// is idempotent, but a stats sentinel makes it run once per database: after a
// resync (or the first populate) every row already carries the columns, so
// later Opens skip the unindexed full-table NULL scan. Caller holds db.mu.
func (db *DB) backfillToolCallFieldsLocked(ctx context.Context, w *writerHandle) error {
	should, err := db.shouldRunToolCallFieldBackfillLocked(ctx, w)
	if err != nil {
		return err
	}
	if !should {
		return nil
	}
	if _, err := w.Exec(ctx, `
		UPDATE tool_calls
		SET file_path = COALESCE(
			json_extract(input_json,'$.file_path'),
			json_extract(input_json,'$.path'),
			json_extract(input_json,'$.filePath'),
			json_extract(input_json,'$.file'))
		WHERE category IN ('Edit','Write')
		  AND file_path IS NULL
		  AND input_json IS NOT NULL
		  AND json_valid(input_json)`); err != nil {
		return fmt.Errorf("backfilling tool_calls.file_path: %w", err)
	}
	if _, err := w.Exec(ctx, `
		UPDATE tool_calls
		SET call_index = (
			SELECT COUNT(*) FROM tool_calls t2
			WHERE t2.message_id = tool_calls.message_id
			  AND t2.id < tool_calls.id)
		WHERE call_index IS NULL`); err != nil {
		return fmt.Errorf("backfilling tool_calls.call_index: %w", err)
	}
	return db.markToolCallFieldBackfillDoneLocked(ctx, w)
}

// shouldRunToolCallFieldBackfillLocked reports whether the one-time
// tool_calls file_path/call_index backfill still needs to run. Caller holds
// db.mu.
func (db *DB) shouldRunToolCallFieldBackfillLocked(ctx context.Context,
	w *writerHandle,
) (bool, error) {
	var done int
	if err := w.QueryRow(ctx,
		`SELECT count(*)
		 FROM stats
		 WHERE key = ? AND value != 0`,
		toolCallFieldBackfillStatsKey,
	).Scan(&done); err != nil {
		return false, fmt.Errorf(
			"probing tool_call field backfill marker: %w", err,
		)
	}
	return done == 0, nil
}

// markToolCallFieldBackfillDoneLocked records that the one-time tool_calls
// field backfill has completed so later Opens skip it. Caller holds db.mu.
func (db *DB) markToolCallFieldBackfillDoneLocked(ctx context.Context,
	w *writerHandle,
) error {
	if _, err := w.Exec(ctx,
		`INSERT INTO stats (key, value)
		 VALUES (?, 1)
		 ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
		toolCallFieldBackfillStatsKey,
	); err != nil {
		return fmt.Errorf(
			"storing tool_call field backfill marker: %w", err,
		)
	}
	return nil
}

// ForceBackfillIsAutomated reclassifies is_automated across
// every session, ignoring any cached classifier hash. ResyncAll
// calls this after CopyOrphanedDataFrom because orphan-copied
// rows carry is_automated values computed against the *old* DB's
// classifier set; the temp DB's at-Open backfill already ran on
// an empty table and stamped the current hash, so without this
// call those rows would be permanently stuck with stale flags.
func (db *DB) ForceBackfillIsAutomated(ctx context.Context) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	w := db.getWriter()
	if _, err := w.Exec(ctx,
		`DELETE FROM stats WHERE key = ?`,
		ClassifierHashKey,
	); err != nil {
		return fmt.Errorf(
			"clearing classifier hash: %w", err,
		)
	}
	return db.backfillIsAutomatedLocked(ctx, w)
}

func batchUpdateAutomated(ctx context.Context,
	w *writerHandle, ids []string, val int,
) error {
	const batchSize = 500
	now := time.Now().UTC()
	for i := 0; i < len(ids); i += batchSize {
		batch := ids[i:min(i+batchSize, len(ids))]
		if err := applyAutomatedBatchLocked(ctx, w, batch, val, now); err != nil {
			return err
		}
	}
	return nil
}

type automatedSignalRefresh struct {
	id  string
	res SessionSignalRefreshResult
}

func applyAutomatedBatchLocked(
	ctx context.Context, w *writerHandle, batch []string, val int, now time.Time,
) error {
	tx, err := w.Begin(ctx)
	if err != nil {
		return fmt.Errorf("starting automation update transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	args := make([]any, len(batch)+1)
	phs := make([]string, len(batch))
	args[0] = val
	for j, id := range batch {
		args[j+1] = id
		phs[j] = "?"
	}
	if _, err := tx.ExecContext(ctx,
		"UPDATE sessions"+
			" SET is_automated = ?,"+
			"     local_modified_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')"+
			" WHERE id IN ("+
			strings.Join(phs, ",")+
			")",
		args...,
	); err != nil {
		return fmt.Errorf("updating is_automated: %w", err)
	}

	updates, err := loadAutomatedSignalRefreshesTx(ctx, tx, batch, now)
	if err != nil {
		return err
	}
	for _, u := range updates {
		if _, err := tx.ExecContext(ctx,
			`UPDATE sessions
			 SET outcome = ?,
			     outcome_confidence = ?,
			     signals_pending_since = ?,
			     health_score = ?,
			     health_grade = ?,
			     local_modified_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
			 WHERE id = ?`,
			u.res.Outcome, u.res.OutcomeConfidence,
			u.res.SignalsPendingSince, u.res.HealthScore,
			u.res.HealthGrade, u.id,
		); err != nil {
			return fmt.Errorf("refreshing signals for automated session %s: %w", u.id, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("committing automation update batch: %w", err)
	}
	return nil
}

func loadAutomatedSignalRefreshesTx(
	ctx context.Context, tx *sql.Tx, batch []string, now time.Time,
) ([]automatedSignalRefresh, error) {
	args := make([]any, len(batch))
	phs := make([]string, len(batch))
	for j, id := range batch {
		args[j] = id
		phs[j] = "?"
	}
	rows, err := tx.QueryContext(ctx,
		`SELECT s.id, s.is_automated, s.message_count, s.ended_at,
		        s.ended_with_role, s.final_failure_streak,
		        s.signals_pending_since, s.has_tool_calls,
		        s.tool_failure_signal_count, s.tool_retry_count,
		        s.edit_churn_count, s.consecutive_failure_max,
		        s.has_context_data, s.compaction_count,
		        s.mid_task_compaction_count, s.context_pressure_max,
		        s.short_prompt_count, s.unstructured_start,
		        s.missing_success_criteria_count,
		        s.missing_verification_count, s.duplicate_prompt_count,
		        s.no_code_context_count, s.runaway_tool_loop_count,
		        s.outcome, s.outcome_confidence,
		        s.health_score, s.health_grade,
		        COALESCE((
		            SELECT m.role FROM messages m
		            WHERE m.session_id = s.id
		              AND m.is_system = 0
		              AND m.source_subtype NOT IN ('tool_result', 'local_command')
		            ORDER BY m.ordinal DESC
		            LIMIT 1
		        ), '') AS last_role,
		        COALESCE((
		            SELECT m.content FROM messages m
		            WHERE m.session_id = s.id
		              AND m.is_system = 0
		              AND m.source_subtype NOT IN ('tool_result', 'local_command')
		            ORDER BY m.ordinal DESC
		            LIMIT 1
		        ), '') AS last_content
		 FROM sessions s
		 WHERE s.id IN (`+strings.Join(phs, ",")+`)
		   AND NOT (
		       s.outcome = '' AND s.outcome_confidence = ''
		       AND s.health_score IS NULL AND s.health_grade IS NULL
		       AND s.signals_pending_since IS NULL
		   )
		   AND (
		       s.quality_signal_version > 0
		       OR s.outcome <> 'unknown'
		       OR s.outcome_confidence <> 'low'
		       OR s.health_score IS NOT NULL
		       OR s.health_grade IS NOT NULL
		       OR s.signals_pending_since IS NOT NULL
		   )`,
		args...,
	)
	if err != nil {
		return nil, fmt.Errorf("loading changed sessions for signal refresh: %w", err)
	}
	defer rows.Close()
	var updates []automatedSignalRefresh
	for rows.Next() {
		var (
			id, curOutcome, curConfidence string
			lastRole, lastContent         string
			isAutomated, hasToolCalls     int
			hasContextData, unstructured  int
			curScore                      *int
			curGrade                      *string
			in                            SessionSignalRefreshInput
		)
		if err := rows.Scan(
			&id, &isAutomated, &in.MessageCount, &in.EndedAt,
			&in.EndedWithRole, &in.FinalFailureStreak,
			&in.SignalsPendingSince, &hasToolCalls,
			&in.ToolFailureSignalCount, &in.ToolRetryCount,
			&in.EditChurnCount, &in.ConsecutiveFailureMax,
			&hasContextData, &in.CompactionCount,
			&in.MidTaskCompactionCount, &in.ContextPressureMax,
			&in.ShortPromptCount, &unstructured,
			&in.MissingSuccessCriteriaCount,
			&in.MissingVerificationCount, &in.DuplicatePromptCount,
			&in.NoCodeContextCount, &in.RunawayToolLoopCount,
			&curOutcome, &curConfidence,
			&curScore, &curGrade,
			&lastRole, &lastContent,
		); err != nil {
			return nil, fmt.Errorf("scanning changed session for signal refresh: %w", err)
		}
		in.IsAutomated = isAutomated != 0
		in.HasToolCalls = hasToolCalls != 0
		in.HasContextData = hasContextData != 0
		in.UnstructuredStart = unstructured != 0
		if next, changed := in.RefreshIfChanged(
			lastRole, lastContent, curOutcome, curConfidence, curScore, curGrade, now,
		); changed {
			updates = append(updates, automatedSignalRefresh{id: id, res: next})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading changed sessions for signal refresh: %w", err)
	}
	return updates, nil
}

func (db *DB) deferredMaintenanceNeededLocked(ctx context.Context, w *writerHandle) (bool, error) {
	var needed bool
	if err := w.QueryRow(ctx, `SELECT
		NOT EXISTS (SELECT 1 FROM stats WHERE key = ? AND value = 1)
		OR NOT EXISTS (SELECT 1 FROM stats WHERE key = ? AND value = 1)
		OR NOT EXISTS (SELECT 1 FROM stats WHERE key = ? AND value = 1)
		OR EXISTS (SELECT 1 FROM stats WHERE key = ?)
		OR EXISTS (SELECT 1 FROM archive_metadata WHERE key IN (?, ?))
		OR NOT EXISTS (SELECT 1 FROM sqlite_master WHERE type = 'index' AND name = 'idx_cursor_usage_events_account_time')
		OR NOT EXISTS (SELECT 1 FROM sqlite_master WHERE type = 'index' AND name = 'idx_cursor_usage_events_cache_source')
		OR NOT EXISTS (SELECT 1 FROM sqlite_master WHERE type = 'index' AND name = 'idx_sessions_activity')
		OR NOT EXISTS (SELECT 1 FROM sqlite_master WHERE type = 'index' AND name = 'idx_sessions_recent_utc')
		OR NOT EXISTS (SELECT 1 FROM sqlite_master WHERE type = 'index' AND name = 'idx_sessions_without_end')
		OR NOT EXISTS (SELECT 1 FROM sqlite_master WHERE type = 'index' AND name = 'idx_sessions_source_freshness')
		OR NOT EXISTS (SELECT 1 FROM sqlite_master WHERE type = 'index' AND name = 'idx_sessions_signals_pending')
		OR NOT EXISTS (SELECT 1 FROM sqlite_master WHERE type = 'index' AND name = 'idx_tool_calls_category_file_path')
		OR NOT `+toolCallFilesReady+`
		OR NOT EXISTS (SELECT 1 FROM sqlite_master WHERE type = 'index' AND name = 'idx_messages_claude_output')
		OR NOT EXISTS (SELECT 1 FROM sqlite_master WHERE type = 'index' AND name = 'idx_messages_claude_snapshot')
		OR NOT `+reportingHourIndexesPresent,
		deferredMaintenanceStatsKey, sessionGitBranchBackfillStatsKey, toolCallReadFilePathBackfillStatsKey,
		dialogueDedupeCursorKey, conversationVisibleBackfillPendingKey, conversationUsageKeyBackfillPendingKey).Scan(&needed); err != nil {
		return false, fmt.Errorf("probing deferred maintenance: %w", err)
	}
	if needed {
		return true, nil
	}
	wide, err := indexHasColumns(ctx, w, "idx_messages_velocity", messageVelocityIndexColumns)
	if err != nil || !wide {
		return !wide, err
	}
	wide, err = indexHasColumns(ctx, w, "idx_sessions_search_recency", searchRecencyIndexColumns)
	if err != nil || !wide {
		return !wide, err
	}
	wide, err = indexHasColumns(ctx, w, "idx_tool_calls_session_category", toolCategoryIndexColumns)
	if err != nil || !wide {
		return !wide, err
	}
	wide, err = indexHasColumns(ctx, w, "idx_sessions_message_count", sessionMessageCountIndexColumns)
	return !wide, err
}

func (db *DB) backfillSessionGitBranchFromSnapshotsLocked(ctx context.Context,
	w *writerHandle,
) error {
	var done int
	if err := w.QueryRow(ctx,
		`SELECT count(*)
		 FROM stats
		 WHERE key = ? AND value != 0`,
		sessionGitBranchBackfillStatsKey,
	).Scan(&done); err != nil {
		return fmt.Errorf("probing session git_branch backfill marker: %w", err)
	}
	if done != 0 {
		return nil
	}

	tx, err := w.Begin(ctx)
	if err != nil {
		return fmt.Errorf("beginning session git_branch backfill: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// Only backfill branchless providers: branch-emitting providers own
	// sessions.git_branch directly from their parser. Bump local_modified_at so
	// sync_marker advances and replica push targets (PostgreSQL and ClickHouse)
	// re-select the backfilled sessions.
	supportedAgents := parser.GitBranchSupportingAgents()
	args := make([]any, 0, len(supportedAgents))
	agentExclusion := ""
	if len(supportedAgents) > 0 {
		placeholders := make([]string, len(supportedAgents))
		for i, a := range supportedAgents {
			placeholders[i] = "?"
			args = append(args, string(a))
		}
		agentExclusion = " AND agent NOT IN (" + strings.Join(placeholders, ",") + ")"
	}
	res, err := tx.ExecContext(ctx, `
		UPDATE sessions
		SET git_branch = (
				SELECT snap.git_branch
				FROM session_project_identity_snapshots snap
				WHERE snap.session_id = sessions.id
			),
			local_modified_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
		WHERE git_branch = ''`+agentExclusion+`
		  AND EXISTS (
			SELECT 1
			FROM session_project_identity_snapshots snap
			WHERE snap.session_id = sessions.id
			  AND snap.git_branch != ''
		  )`, args...)
	if err != nil {
		return fmt.Errorf("backfilling session git_branch from snapshots: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO stats (key, value) VALUES (?, 1)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
		sessionGitBranchBackfillStatsKey,
	); err != nil {
		return fmt.Errorf("storing session git_branch backfill marker: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("committing session git_branch backfill: %w", err)
	}
	if n, err := res.RowsAffected(); err == nil && n > 0 {
		log.Printf("migration: backfilled git_branch from project identity snapshots (%d sessions)", n)
	}
	return nil
}

func (db *DB) markDeferredMaintenanceDoneLocked(ctx context.Context, w *writerHandle) error {
	if _, err := w.Exec(ctx, `INSERT INTO stats (key, value) VALUES (?, 1)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`, deferredMaintenanceStatsKey); err != nil {
		return fmt.Errorf("storing deferred maintenance marker: %w", err)
	}
	return nil
}

func (db *DB) shouldRunTokenCoverageRepairLocked(ctx context.Context,
	w *writerHandle,
) (bool, error) {
	var done int
	if err := w.QueryRow(ctx,
		`SELECT count(*)
		 FROM stats
		 WHERE key = ? AND value != 0`,
		tokenCoverageRepairStatsKey,
	).Scan(&done); err != nil {
		return false, fmt.Errorf(
			"probing token coverage repair marker: %w", err,
		)
	}
	return done == 0, nil
}

func (db *DB) markTokenCoverageRepairDoneLocked(ctx context.Context,
	w *writerHandle,
) error {
	if _, err := w.Exec(ctx,
		`INSERT INTO stats (key, value)
		 VALUES (?, 1)
		 ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
		tokenCoverageRepairStatsKey,
	); err != nil {
		return fmt.Errorf(
			"storing token coverage repair marker: %w", err,
		)
	}
	return nil
}

func (db *DB) backfillTokenCoverageFlagsLocked(ctx context.Context,
	w *writerHandle,
) error {
	msgUpdates, err := db.backfillMessageTokenCoverageLocked(ctx, w)
	if err != nil {
		return err
	}
	sessUpdates, err := db.backfillSessionTokenCoverageLocked(ctx, w)
	if err != nil {
		return err
	}
	if msgUpdates > 0 || sessUpdates > 0 {
		log.Printf(
			"migration: backfilled token coverage flags (%d messages, %d sessions)",
			msgUpdates, sessUpdates,
		)
	}
	return nil
}

func (db *DB) backfillMessageTokenCoverageLocked(ctx context.Context,
	w *writerHandle,
) (int, error) {
	candidates, err := db.messageTokenCoverageBackfillCandidatesLocked(ctx, w)
	if err != nil {
		return 0, err
	}
	if len(candidates) == 0 {
		return 0, nil
	}

	tx, err := w.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf(
			"beginning message token backfill transaction: %w", err,
		)
	}
	defer func() { _ = tx.Rollback() }()

	stmt, err := tx.PrepareContext(ctx,
		`UPDATE messages
		 SET has_context_tokens = ?, has_output_tokens = ?
		 WHERE id = ?`,
	)
	if err != nil {
		return 0, fmt.Errorf(
			"preparing message token backfill update: %w", err,
		)
	}
	defer stmt.Close()

	sessions := make(map[string]struct{})
	for _, candidate := range candidates {
		if _, err := stmt.ExecContext(ctx,
			candidate.hasContext, candidate.hasOutput, candidate.id,
		); err != nil {
			return 0, fmt.Errorf(
				"updating message token backfill %d: %w",
				candidate.id, err,
			)
		}
		sessions[candidate.sessionID] = struct{}{}
	}
	for sessionID := range sessions {
		if err := enqueueArtifactExportTx(tx, sessionID); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf(
			"committing message token backfill transaction: %w",
			err,
		)
	}
	return len(candidates), nil
}

func (db *DB) messageTokenCoverageBackfillCandidatesLocked(ctx context.Context,
	w *writerHandle,
) ([]messageTokenCoverageBackfillCandidate, error) {
	rows, err := w.Query(ctx,
		`SELECT id, session_id, token_usage, context_tokens, output_tokens,
			has_context_tokens, has_output_tokens
		 FROM messages
		 WHERE (has_context_tokens = 0 OR has_output_tokens = 0)
		   AND (token_usage != ''
			OR context_tokens != 0
			OR output_tokens != 0)`,
	)
	if err != nil {
		return nil, fmt.Errorf(
			"querying message token backfill candidates: %w", err,
		)
	}
	defer rows.Close()

	var candidates []messageTokenCoverageBackfillCandidate
	for rows.Next() {
		var id int64
		var sessionID string
		var tokenUsage string
		var contextTokens, outputTokens int
		var hasContextTokens, hasOutputTokens bool
		if err := rows.Scan(
			&id, &sessionID, &tokenUsage, &contextTokens,
			&outputTokens, &hasContextTokens,
			&hasOutputTokens,
		); err != nil {
			return nil, fmt.Errorf(
				"scanning message token backfill candidate: %w", err,
			)
		}
		hasContext, hasOutput := parser.InferTokenPresence(
			[]byte(tokenUsage), contextTokens, outputTokens,
			hasContextTokens, hasOutputTokens,
		)
		if hasContext == hasContextTokens &&
			hasOutput == hasOutputTokens {
			continue
		}
		candidates = append(candidates, messageTokenCoverageBackfillCandidate{
			id:         id,
			sessionID:  sessionID,
			hasContext: hasContext,
			hasOutput:  hasOutput,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return candidates, nil
}

type messageTokenCoverageBackfillCandidate struct {
	id         int64
	sessionID  string
	hasContext bool
	hasOutput  bool
}

const tokenCoverageBackfillBatchSize = 1000

func (db *DB) backfillSessionTokenCoverageLocked(ctx context.Context,
	w *writerHandle,
) (int, error) {
	candidates, err := db.loadSessionCoverageCandidates(ctx, w)
	if err != nil {
		return 0, err
	}
	if len(candidates) == 0 {
		return 0, nil
	}

	msgCoverage, err := db.batchLoadMessageCoverage(ctx,
		w, candidates,
	)
	if err != nil {
		return 0, err
	}

	updates := ComputeSessionCoverageUpdates(
		candidates, msgCoverage,
	)
	if len(updates) == 0 {
		return 0, nil
	}
	return db.applySessionCoverageUpdates(ctx, w, updates)
}

func (db *DB) loadSessionCoverageCandidates(ctx context.Context,
	w *writerHandle,
) ([]SessionCoverageCandidate, error) {
	rows, err := w.Query(ctx,
		`SELECT id, total_output_tokens, peak_context_tokens,
			has_total_output_tokens, has_peak_context_tokens
		 FROM sessions
		 WHERE has_total_output_tokens = 0
		    OR has_peak_context_tokens = 0`,
	)
	if err != nil {
		return nil, fmt.Errorf(
			"querying session token backfill candidates: %w", err,
		)
	}
	defer rows.Close()

	var candidates []SessionCoverageCandidate
	for rows.Next() {
		var c SessionCoverageCandidate
		if err := rows.Scan(
			&c.ID, &c.TotalOutputTokens,
			&c.PeakContextTokens, &c.HasTotal, &c.HasPeak,
		); err != nil {
			return nil, fmt.Errorf(
				"scanning session token backfill candidate: %w",
				err,
			)
		}
		candidates = append(candidates, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return candidates, nil
}

func (db *DB) batchLoadMessageCoverage(ctx context.Context,
	w *writerHandle,
	candidates []SessionCoverageCandidate,
) (map[string][2]bool, error) {
	coverage := map[string][2]bool{}
	for start := 0; start < len(candidates); start += tokenCoverageBackfillBatchSize {
		if err := func() error {
			end := min(
				start+tokenCoverageBackfillBatchSize,
				len(candidates),
			)
			batch := candidates[start:end]
			args := make([]any, len(batch))
			placeholders := make([]string, len(batch))
			for i, c := range batch {
				args[i] = c.ID
				placeholders[i] = "?"
			}
			rows, err := w.Query(ctx,
				`SELECT session_id, has_context_tokens,
				has_output_tokens
			 FROM messages
			 WHERE session_id IN (`+strings.Join(placeholders, ",")+`)`,
				args...,
			)
			if err != nil {
				return fmt.Errorf(
					"querying message coverage: %w", err,
				)
			}
			defer rows.Close()
			for rows.Next() {
				var sessionID string
				var hasContext, hasOutput bool
				if err := rows.Scan(
					&sessionID, &hasContext, &hasOutput,
				); err != nil {
					rows.Close()
					return fmt.Errorf(
						"scanning message coverage: %w", err,
					)
				}
				entry := coverage[sessionID]
				entry[0] = entry[0] || hasContext
				entry[1] = entry[1] || hasOutput
				coverage[sessionID] = entry
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return err
			}
			if err := rows.Close(); err != nil {
				return err
			}

			return nil
		}(); err != nil {
			return nil, err
		}
	}
	return coverage, nil
}

func (db *DB) applySessionCoverageUpdates(ctx context.Context,
	w *writerHandle,
	updates []SessionCoverageUpdate,
) (int, error) {
	tx, err := w.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf(
			"beginning session token backfill transaction: %w",
			err,
		)
	}
	defer func() { _ = tx.Rollback() }()

	// local_modified_at is bumped so the sync_marker trigger fires and push
	// targets (PostgreSQL and ClickHouse) re-select the repaired
	// sessions: both has_* columns are mirrored, but neither is a
	// sync_marker signal, so this one-time repair would otherwise leave
	// already-pushed rows stale until an unrelated change re-selected them
	// (see updateSessionSignalsTx for the same pattern).
	stmt, err := tx.PrepareContext(ctx,
		`UPDATE sessions
		 SET has_total_output_tokens = ?,
		     has_peak_context_tokens = ?,
		     local_modified_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
		 WHERE id = ?`,
	)
	if err != nil {
		return 0, fmt.Errorf(
			"preparing session token backfill update: %w", err,
		)
	}
	defer stmt.Close()

	for _, u := range updates {
		if _, err := stmt.ExecContext(ctx,
			u.HasTotal, u.HasPeak, u.ID,
		); err != nil {
			return 0, fmt.Errorf(
				"updating session token backfill %s: %w",
				u.ID, err,
			)
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf(
			"committing session token backfill transaction: %w",
			err,
		)
	}
	return len(updates), nil
}

// NeedsResync reports whether the archive needs parser work before use. A
// writable open sets it only when a full rebuild is required; scoped upgrades
// are promoted during the open and reparsed by ordinary sync. A read-only open
// also sets it while a scoped upgrade waits for its first full sync pass,
// because a read-only caller cannot run that pass.
func (db *DB) NeedsResync() bool {
	return db.dataStale.Load()
}

// ScopedUpgradeReadable reports the read-only open's scoped-upgrade decision.
// It stays stable if the pending marker clears after the open.
func (db *DB) ScopedUpgradeReadable() bool {
	return db.scopedUpgradeReadable
}

// MarkDataCurrent records that a successful full resync has rebuilt the
// archive at the current parser data version.
func (db *DB) MarkDataCurrent() {
	db.dataStale.Store(false)
}

// CurrentDataVersion returns the current parser data version.
func CurrentDataVersion() int {
	return dataVersion
}

// Vacuum runs VACUUM on the database to reclaim space.
//
// Note: entries uses a TEXT primary key, so its rowids are not an INTEGER
// PRIMARY KEY alias, and the SQLite docs warn VACUUM "may change" such
// rowids -- which would detach the external-content recall_entries_fts index
// (joined on rowid). The bundled SQLite preserves rowids through VACUUM, so
// no FTS rebuild is needed; TestVacuumPreservesRecallEntriesFTSSearchable guards
// that assumption and will fail if a future SQLite bump changes it.
func (db *DB) Vacuum(ctx context.Context) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	_, err := db.getWriter().Exec(ctx, "VACUUM")
	return err
}

func openAndInit(
	ctx context.Context,
	path string,
	schemaRepairNeeded bool,
	options openOptions,
	progress OpenProgressFunc,
) (*DB, error) {
	return openAndInitDSN(ctx, path, schemaRepairNeeded, options, progress, "", "")
}

func openAndInitDSN(
	ctx context.Context,
	path string,
	schemaRepairNeeded bool,
	options openOptions,
	progress OpenProgressFunc,
	writerDSN, readerDSN string,
) (*DB, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var writer *sql.DB
	if writerDSN != "" {
		writer = openArchiveWriterDSN(writerDSN)
	} else {
		writer = openArchiveWriter(path)
	}
	if err := writer.PingContext(ctx); err != nil {
		writer.Close()
		return nil, fmt.Errorf("configuring wal: %w", err)
	}

	db := &DB{
		path: path, usageCache: newUsageCacheManager(path),
		deferToolIndex:     options.deferToolIndex,
		searchRepairQueued: make(chan struct{}, 1),
		usageKept:          newDailyUsageMemo(),
		activityKept:       newActivityKeptMemo(),
		sessionStatsFacts:  newSessionStatsFactsMemo(),
	}
	db.analyticsKept.Hold = db.holdFill
	var reader *sql.DB
	if readerDSN != "" {
		reader = db.openReaderDSN(readerDSN)
	} else {
		reader = db.openReader(path)
	}
	db.usageCache.attachArchive(db)
	db.writer.Store(writer)
	db.reader.Store(reader)

	db.cursorSecret = make([]byte, 32)
	if _, err := rand.Read(db.cursorSecret); err != nil {
		writer.Close()
		reader.Close()
		return nil, fmt.Errorf(
			"generating cursor secret: %w", err,
		)
	}
	var err error
	if schemaRepairNeeded {
		progress.report("Repairing database schema")
		if err := ctx.Err(); err != nil {
			_ = db.CloseContext(ctx)
			return nil, err
		}
		db.mu.Lock()
		err = repairLegacySchemaBeforeInit(ctx, db.getWriter(), progress)
		db.mu.Unlock()
		if err != nil {
			_ = db.CloseContext(ctx)
			return nil, fmt.Errorf(
				"repairing legacy schema before initialization: %w", err,
			)
		}
	}

	if err := ctx.Err(); err != nil {
		_ = db.CloseContext(ctx)
		return nil, err
	}
	db.mu.Lock()
	err = migrateRecallReviewStateConstraintLocked(ctx, db.getWriter())
	db.mu.Unlock()
	if err != nil {
		_ = db.CloseContext(ctx)
		return nil, fmt.Errorf(
			"migrating recall review state: %w", err,
		)
	}

	if err := db.init(ctx, progress, options.deferMessageFTSRepair); err != nil {
		_ = db.CloseContext(ctx)
		return nil, fmt.Errorf("initializing schema: %w", err)
	}
	if options.backgroundMaintenance {
		db.startWALCheckpointLoop()
	}
	return db, nil
}

// CheckpointWALTruncate runs a best-effort truncate checkpoint on the writer
// connection. It is safe to call while the app is running; SQLite reports
// ErrWALCheckpointBusy instead of blocking indefinitely when readers pin pages.
func (db *DB) CheckpointWALTruncate(ctx context.Context) error {
	db.mu.Lock()
	defer db.mu.Unlock()

	var busy, logPages, checkpointedPages int
	err := db.getWriter().QueryRowContext(
		ctx, "PRAGMA wal_checkpoint(TRUNCATE)",
	).Scan(&busy, &logPages, &checkpointedPages)
	if err != nil {
		return fmt.Errorf("wal checkpoint truncate: %w", err)
	}
	if busy != 0 {
		return ErrWALCheckpointBusy
	}
	return nil
}

// CheckpointWALTruncateWithRetry gives short-lived readers a chance to release
// pages after large rewrites such as a full resync. Persistent readers simply
// leave the WAL for the next periodic attempt.
func (db *DB) CheckpointWALTruncateWithRetry(ctx context.Context) error {
	_, err := backoff.Retry(ctx, func() (struct{}, error) {
		err := db.CheckpointWALTruncate(ctx)
		if err != nil && !errors.Is(err, ErrWALCheckpointBusy) {
			err = backoff.Permanent(err)
		}
		return struct{}{}, err
	}, backoff.WithBackOff(backoff.NewConstantBackOff(walCheckpointRetryDelay)),
		backoff.WithMaxTries(walCheckpointAttempts), backoff.WithMaxElapsedTime(0))
	if err == nil {
		return nil
	}
	retryErr := backoff.AsRetryError(err)
	if errors.Is(retryErr.Cause, backoff.ErrPermanent) || errors.Is(retryErr.Cause, backoff.ErrExhausted) {
		return retryErr.LastErr
	}
	return ctx.Err()
}

// MaybeCheckpointLargeWAL attempts a truncate checkpoint only when the WAL file
// has grown past the configured threshold.
func (db *DB) MaybeCheckpointLargeWAL(ctx context.Context) (bool, error) {
	info, err := os.Stat(db.path + "-wal")
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, fmt.Errorf("stat wal: %w", err)
	}
	if info.Size() < walCheckpointThreshold {
		return false, nil
	}
	return true, db.CheckpointWALTruncate(ctx)
}

func (db *DB) startWALCheckpointLoop() {
	db.checkpointMu.Lock()
	defer db.checkpointMu.Unlock()
	if db.checkpointStop != nil {
		return
	}
	stop := make(chan struct{})
	done := make(chan struct{})
	db.checkpointStop = stop
	db.checkpointDone = done

	go func() {
		defer close(done)
		ticker := time.NewTicker(walCheckpointInterval)
		defer ticker.Stop()
		var diag walDiagnostics
		for {
			select {
			case <-ticker.C:
				// Ticks have no caller; stopWALCheckpointLoop ends the loop.
				db.walMaintenanceTick(context.Background(), &diag)
			case <-stop:
				return
			}
		}
	}()
}

func (db *DB) stopWALCheckpointLoop() {
	db.checkpointMu.Lock()
	stop := db.checkpointStop
	done := db.checkpointDone
	db.checkpointStop = nil
	db.checkpointDone = nil
	db.checkpointMu.Unlock()

	if stop == nil {
		return
	}
	close(stop)
	<-done
}

// DropFTS drops the FTS tables and their triggers. This makes
// bulk message delete+reinsert fast by avoiding per-row FTS
// index updates. Call RebuildFTS after to restore search.
func (db *DB) DropFTS(ctx context.Context) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	stmts := []string{
		"DROP TRIGGER IF EXISTS image_text_cjk_ai", "DROP TRIGGER IF EXISTS image_text_cjk_ad", "DROP TRIGGER IF EXISTS image_text_cjk_au",
		"DROP TRIGGER IF EXISTS messages_cjk_ai",
		"DROP TRIGGER IF EXISTS messages_cjk_ad",
		"DROP TRIGGER IF EXISTS messages_cjk_au",
		"DROP TRIGGER IF EXISTS sessions_cjk_pending_ai",
		"DROP TRIGGER IF EXISTS sessions_cjk_pending_au",
		"DROP TRIGGER IF EXISTS sessions_cjk_pending_ad",
		"DROP TABLE IF EXISTS messages_cjk_fts",
	}
	stmts = append(stmts, messageFTSDrops...)
	stmts = append(stmts, dropSubstringIndexSQL...)
	stmts = append(stmts, dropToolSubstringSQL()...)
	// One transaction, so an interrupted drop cannot leave the index without
	// its triggers while the corpus marker still says it is current.
	tx, err := db.getWriter().BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("drop fts: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, s := range stmts {
		if _, err := tx.ExecContext(ctx, s); err != nil {
			return fmt.Errorf("drop fts (%s): %w", s, err)
		}
	}
	if _, err := tx.ExecContext(ctx,
		"DELETE FROM stats WHERE key IN (?, ?, ?)", cjkFTSFingerprintStatsKey, searchCorpusVersionStatsKey, toolSubstringStateKey,
	); err != nil {
		return fmt.Errorf("clearing FTS versions: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	db.toolSubstringRepairPending.Store(false)
	return nil
}

// RebuildFTS recreates the FTS tables, triggers, and
// repopulates the indexes from the messages table.
func (db *DB) RebuildFTS(ctx context.Context) error {
	pending, err := func() (bool, error) {
		db.mu.Lock()
		defer db.mu.Unlock()
		w := db.getWriter()
		if err := rebuildMessageFTS(ctx, w, nil, false); err != nil {
			return false, err
		}
		db.messageFTSRepairPending.Store(false)
		if err := rebuildSubstringIndex(ctx, w); err != nil {
			return false, err
		}
		pending, err := prepareToolSubstringIndex(ctx, w)
		if err != nil {
			return false, err
		}
		db.toolSubstringRepairPending.Store(pending)
		if _, err := ensureCJKFTS(ctx, w, true, false); err != nil {
			return false, fmt.Errorf("rebuild CJK fts index: %w", err)
		}
		db.searchIndexRepairPending.Store(false)
		return pending, nil
	}()
	if err != nil {
		return err
	}
	if pending {
		return db.RepairMessageFTS(ctx)
	}
	return nil
}

// bulkImportWALAutocheckpointBytes is the WAL growth between automatic
// checkpoints in a disposable resync archive. Tests shrink it.
var bulkImportWALAutocheckpointBytes = 128 << 20

func bulkImportWALAutocheckpointPages(pageSize int) int {
	return max(1, bulkImportWALAutocheckpointBytes/pageSize)
}

// DropBulkImportIndexes omits derived index maintenance in a disposable
// full-resync archive and defers its automatic WAL checkpoints. It also drops
// the usage generation insert trigger: any row trigger makes SQLite stage each
// multi-row message INSERT through a temporary table, and with the search
// triggers already dropped this one carried that cost alone.
// RebuildBulkImportIndexes and CheckpointWALTruncate must succeed before the swap.
func (db *DB) DropBulkImportIndexes(ctx context.Context) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	w := db.getWriter()
	var pageSize int
	if err := w.QueryRow(ctx, "PRAGMA page_size").Scan(&pageSize); err != nil {
		return fmt.Errorf("reading page_size: %w", err)
	}
	// This policy belongs to the disposable writer connection and ends on close.
	if _, err := w.Exec(ctx, fmt.Sprintf("PRAGMA wal_autocheckpoint = %d",
		bulkImportWALAutocheckpointPages(pageSize))); err != nil {
		return fmt.Errorf("setting wal_autocheckpoint: %w", err)
	}
	for _, name := range []string{
		"idx_messages_usage_timestamp",
		"idx_messages_usage_session_covering",
		"idx_messages_activity_timestamp",
		"idx_messages_analytics_metadata",
		"idx_tool_calls_session_tool_use",
		"idx_tool_result_events_identity",
		"idx_tool_result_events_summary",
	} {
		if _, err := w.Exec(ctx, `DROP INDEX IF EXISTS `+name); err != nil {
			return fmt.Errorf("dropping bulk import index %s: %w", name, err)
		}
	}
	if _, err := w.Exec(ctx,
		`DROP TRIGGER IF EXISTS messages_usage_generation_insert`); err != nil {
		return fmt.Errorf("dropping usage generation insert trigger: %w", err)
	}
	return nil
}

// RebuildBulkImportIndexes creates each deferred B-tree once after the bulk
// load. Source archives and live incremental writers never drop these indexes.
func (db *DB) RebuildBulkImportIndexes(ctx context.Context) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	if err := restoreUsageGenerationsLocked(ctx, db.getWriter()); err != nil {
		return err
	}
	if err := ensureUsageIndexesLocked(ctx, db.getWriter()); err != nil {
		return err
	}
	for _, query := range []string{
		`CREATE INDEX IF NOT EXISTS idx_tool_calls_session_tool_use
		 ON tool_calls(session_id, tool_use_id) WHERE tool_use_id IS NOT NULL`,
		`CREATE INDEX IF NOT EXISTS idx_tool_result_events_identity
		 ON tool_result_events(session_id, tool_call_message_ordinal, call_index,
		 agent_id, status, raw_content_digest) WHERE raw_content_digest IS NOT NULL`,
		`CREATE INDEX IF NOT EXISTS idx_tool_result_events_summary
		 ON tool_result_events(session_id, tool_call_message_ordinal, call_index,
		 (summary_participates IS NULL OR raw_content_digest IS NULL),
		 summary_participates, event_index)`,
	} {
		if _, err := db.getWriter().Exec(ctx, query); err != nil {
			return fmt.Errorf("rebuilding tool result import indexes: %w", err)
		}
	}
	return ensureAnalyticsIndexLocked(ctx, db.getWriter())
}

// restoreUsageGenerationsLocked reinstalls the usage generation insert trigger
// and gives every session a new generation. Inserts made while the trigger was
// dropped may have landed before an existing ordinal, so no generation from
// that window may vouch for a cached usage prefix. The replacement has a new
// database ID and starts with an empty usage cache, so the only prefixes this
// discards were filled from the replacement during the load.
func restoreUsageGenerationsLocked(ctx context.Context, w *writerHandle) error {
	tx, err := w.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("starting usage generation restore: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, messagesUsageGenerationInsertTriggerSQL); err != nil {
		return fmt.Errorf("reinstalling usage generation insert trigger: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE sessions SET usage_generation=lower(hex(randomblob(8)))`); err != nil {
		return fmt.Errorf("renewing usage generations: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("committing usage generation restore: %w", err)
	}
	return nil
}

const messageFTSProbe = "SELECT 1 FROM messages_fts WHERE messages_fts MATCH 'agentsviewprobe' LIMIT 1"

// checkFTSModuleLoads fails when messages_fts is in the schema but this
// executable's SQLite cannot load its virtual table module. Writes to
// messages fire triggers into messages_fts, so such an archive is
// read-only for this build no matter how the open succeeds.
func (db *DB) checkFTSModuleLoads(
	ctx context.Context, w *writerHandle,
) error {
	_, err := w.ExecContext(ctx, messageFTSProbe)
	if err == nil {
		return nil
	}
	// The statement is fixed and the table row exists, so a generic
	// SQLITE_ERROR here is the schema failing to load its module. I/O,
	// corruption, and busy failures carry their own codes.
	sqliteErr, ok := errors.AsType[sqlite3.Error](err)
	if !ok || sqliteErr.Code != sqlite3.ErrError {
		return nil
	}
	return fmt.Errorf(
		"archive %s has a full-text index this executable cannot load"+
			" (%w); rebuild agentsview with CGO_ENABLED=1 -tags fts5"+
			" so SQLite is compiled with SQLITE_ENABLE_FTS5",
		db.path, err,
	)
}

// CanSuspendFTSForImport reports whether a first import can build search in bulk.
// A pending scoped upgrade prevents RebuildFTS from recreating tool indexes.
func (db *DB) CanSuspendFTSForImport(ctx context.Context) bool {
	var empty bool
	if err := db.getReader().QueryRowContext(ctx, "SELECT NOT EXISTS(SELECT 1 FROM sessions)").Scan(&empty); err != nil || !empty {
		return false
	}
	pending, err := db.ScopedUpgradePending(ctx)
	return err == nil && !pending && db.HasFTS(ctx)
}

// HasFTS checks if Full Text Search is available.
func (db *DB) HasFTS(ctx context.Context) bool {
	if db.messageFTSRepairPending.Load() {
		return false
	}
	// We need to actually query the table, because it might exist in
	// sqlite_master but fail to load if the fts5 module is missing in the
	// current runtime. A MATCH reads the index instead of scanning rows, and
	// succeeds whether or not any row matches.
	_, err := db.getReader().Exec(ctx, messageFTSProbe)
	return err == nil
}

// HasCJKFTS reports whether the optional simple-tokenized message index is
// loaded and queryable on this database connection.
func (db *DB) HasCJKFTS(ctx context.Context) (available bool) {
	if !simpleFTSRuntimeConfig.available() {
		return false
	}
	defer func() {
		if !available {
			db.cjkFTSUnavailableLog.Do(func() {
				log.Print("CJK FTS unavailable or stale; using standard FTS5 unless index repair is pending")
			})
		}
	}()
	var storedFingerprint string
	if err := db.getReader().QueryRow(ctx,
		"SELECT CAST(value AS TEXT) FROM stats WHERE key = ?",
		cjkFTSFingerprintStatsKey,
	).Scan(&storedFingerprint); err != nil ||
		storedFingerprint != simpleFTSRuntimeConfig.fingerprint {
		return false
	}
	var hasPendingSessions bool
	if err := db.getReader().QueryRow(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM messages_cjk_fts_pending_sessions LIMIT 1
		)`,
	).Scan(&hasPendingSessions); err != nil || hasPendingSessions {
		return false
	}
	_, err := db.getReader().Exec(ctx,
		"SELECT 1 FROM messages_cjk_fts LIMIT 1",
	)
	return err == nil
}

func (db *DB) setDataVersion(ctx context.Context) error {
	return db.setDataVersionWithOptions(ctx, false)
}

func (db *DB) setDataVersionWithOptions(ctx context.Context, deferPRLinksBackfill bool) error {
	return db.Update(ctx, func(tx *sql.Tx) error {
		if err := db.upgradePRLinksOptionsTx(ctx, tx, deferPRLinksBackfill); err != nil {
			return err
		}
		if err := backfillSessionPRLinksTx(ctx, tx); err != nil {
			return err
		}
		return advanceDataVersionForArchive(ctx, tx, dataVersion, db.usageOnlyStorage())
	})
}

func (db *DB) init(ctx context.Context, progress OpenProgressFunc, deferMessageFTSRepair bool) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	w := db.getWriter()
	progress.report("Updating database schema and indexes")
	if err := execSchemaScriptLocked(ctx, w); err != nil {
		return err
	}

	// Add result_content column to tool_calls if not present
	// (non-destructive migration for existing databases).
	var rcCount int
	if err := w.QueryRowContext(ctx,
		`SELECT count(*) FROM pragma_table_info('tool_calls')`+
			` WHERE name = 'result_content'`,
	).Scan(&rcCount); err != nil {
		return fmt.Errorf("probing result_content column: %w", err)
	}
	if rcCount == 0 {
		if _, err := w.ExecContext(ctx,
			`ALTER TABLE tool_calls ADD COLUMN result_content TEXT`,
		); err != nil {
			return fmt.Errorf("adding result_content column: %w", err)
		}
	}

	// This additive search column requires no schema-repair rebuild.
	if _, err := make(migrationColumns).applyColumnMigrations(
		[]schemaColumnMigration{{"messages", "dialogue_text", "ALTER TABLE messages ADD COLUMN dialogue_text TEXT"}},
		func(query string, args ...any) rowScanner { return w.QueryRowContext(ctx, query, args...) },
		func(query string, args ...any) (sql.Result, error) { return w.ExecContext(ctx, query, args...) },
		progress,
	); err != nil {
		return err
	}

	progress.report("Initializing full-text search")
	var fts5Available bool
	if err := w.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM pragma_module_list WHERE name = 'fts5')`,
	).Scan(&fts5Available); err != nil {
		return fmt.Errorf("checking full-text search modules: %w", err)
	}

	// Check if FTS table exists before trying to create it
	var ftsCount int
	if err := w.QueryRowContext(ctx,
		"SELECT count(*) FROM sqlite_master"+
			" WHERE type='table' AND name='messages_fts'",
	).Scan(&ftsCount); err != nil {
		return fmt.Errorf("checking fts table: %w", err)
	}
	hadFTS := ftsCount > 0
	if hadFTS {
		if err := db.checkFTSModuleLoads(ctx, w); err != nil {
			return err
		}
	}
	if fts5Available {
		needsRepair := !hadFTS
		if hadFTS {
			var err error
			if needsRepair, err = refreshDialogueFTS(ctx, w); err != nil {
				return err
			}
		}
		if needsRepair {
			if deferMessageFTSRepair {
				if err := prepareMessageFTSRepair(ctx, w); err != nil {
					return err
				}
				db.messageFTSRepairPending.Store(true)
			} else if err := rebuildMessageFTS(ctx, w, progress, false); err != nil {
				return err
			}
		}
	}

	deferred, err := ensureCJKFTS(ctx, w, false, deferMessageFTSRepair)
	if err != nil {
		return fmt.Errorf("initializing CJK FTS: %w", err)
	}
	if deferred {
		db.searchIndexRepairPending.Store(true)
	}

	deferredRecall, err := ensureRecallFTSLocked(ctx, w, deferMessageFTSRepair)
	if err != nil {
		return err
	}
	if deferredRecall {
		db.recallFTSRepairPending.Store(true)
	}

	return nil
}

// Close closes both writer and reader connections, plus any retired pools
// left over from previous Reopen calls and any pools a failed CloseWriter or
// CloseConnections left undrained.
//
// Like those methods, Close waits (bounded by closeDrainTimeout) for every
// closed pool to actually drain: callers such as closeWriteDB release the
// write-owner flock once Close returns, so reporting success while a
// connection still holds the SQLite file would let another process acquire
// writer ownership alongside the surviving connection. A drain timeout is an
// error, and the undrained pools are retained so a retry cannot succeed
// before they actually drain.
func (db *DB) Close() error {
	return db.CloseContext(context.Background())
}

// CloseContext closes the database and bounds connection draining by ctx.
// It still closes every pool before returning a deadline error so no new work
// can start after cancellation.
func (db *DB) CloseContext(ctx context.Context) error {
	_, callerBounded := ctx.Deadline()
	if !callerBounded {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, closeDrainTimeout)
		defer cancel()
	}
	db.StopUsageCacheBackfill()
	flightErr := errors.Join(
		db.analyticsKept.Stop(ctx),
		db.searchKept.Stop(ctx),
		db.dashboardFlights.Stop(ctx),
		db.usageFlights.Stop(ctx),
	)
	// A detached fill can reach the cache after its last query. Finish or
	// prevent lazy initialization before disabling disk access.
	db.trendsDiskOnce.Do(func() {})
	db.trendsDisk.Close()
	var cacheErr error
	if db.usageCache != nil {
		cacheErr = db.usageCache.Close()
	}
	db.stopWALCheckpointLoop()
	db.mu.Lock()
	db.connMu.Lock()
	w := db.rawWriter()
	r := db.rawReader()
	retired := db.retired
	db.retired = nil
	undrained := db.undrainedPools
	db.undrainedPools = nil
	db.connMu.Unlock()
	db.mu.Unlock()

	// Close the writer last: SQLite checkpoints and removes the WAL when
	// the final connection closes, and the reader pool is mode=ro so its
	// close cannot perform that checkpoint.
	errs := []error{cacheErr, flightErr}
	closed := make([]*sql.DB, 0, len(retired)+len(undrained)+2)
	for _, p := range retired {
		errs = append(errs, p.Close())
		closed = append(closed, p)
	}
	// Pools a failed close left undrained are already closed; they still
	// hold the file until drained, so Close must wait for them like every
	// other pool.
	closed = append(closed, undrained...)
	if r != nil {
		errs = append(errs, r.Close())
		closed = append(closed, r)
	}
	if w != nil && w != r {
		errs = append(errs, w.Close())
		closed = append(closed, w)
	}
	if stillOpen := drainPoolsContext(ctx, closed); len(stillOpen) > 0 {
		db.retainUndrainedPools(stillOpen)
		closeErr := errors.New("database connection drain timed out")
		if callerBounded {
			closeErr = ctx.Err()
		}
		errs = append(errs, fmt.Errorf(
			"db connections still in use at close deadline; "+
				"write ownership is not safe to release: %w", closeErr))
	}
	return errors.Join(errs...)
}

// closeDrainTimeout bounds how long CloseConnections and CloseWriter wait
// for in-flight queries to release their pooled connections after the pools
// are closed. The drain normally completes in microseconds; the bound only
// limits a pathological stuck query. A variable so tests can exercise the
// timeout path without waiting out the production bound.
var closeDrainTimeout = 5 * time.Second

// SetCloseDrainTimeoutForTest overrides closeDrainTimeout so tests outside
// this package can exercise the drain-timeout failure path without waiting
// out the production bound. It returns a func restoring the previous value.
func SetCloseDrainTimeoutForTest(d time.Duration) (restore func()) {
	prev := closeDrainTimeout
	closeDrainTimeout = d
	return func() { closeDrainTimeout = prev }
}

// pauseReadsLocked holds new readerHandle queries until reopenLockedWithBarrier
// installs a fresh reader pool or the returned resume function runs. The caller
// must hold db.mu for the entire paused interval so no other db.mu-holding
// method can block on paused reads and deadlock Reopen. In-flight queries that
// already leased a connection keep running and drain in closeConnectionsLocked.
func (db *DB) pauseReadsLocked() func() {
	ch := make(chan struct{})
	db.connMu.Lock()
	if prev := db.readPause.Swap(&ch); prev != nil {
		close(*prev)
	}
	db.connMu.Unlock()
	return sync.OnceFunc(func() {
		db.connMu.Lock()
		if db.readPause.CompareAndSwap(&ch, nil) {
			close(ch)
		}
		db.connMu.Unlock()
	})
}

func (db *DB) clearReadPause() {
	db.connMu.Lock()
	if prev := db.readPause.Swap(nil); prev != nil {
		close(*prev)
	}
	db.connMu.Unlock()
}

// ArchiveSwap exposes locked close and reopen operations inside
// WithArchiveSwap.
type ArchiveSwap struct {
	db       *DB
	reopened bool
}

// Close closes and drains both connection pools while db.mu is held.
func (s *ArchiveSwap) Close(ctx context.Context) error {
	return s.db.closeConnectionsLocked(ctx)
}

// Reopen reopens both connection pools and wakes paused readers while db.mu is
// held.
func (s *ArchiveSwap) Reopen() error {
	if err := s.db.reopenLocked(); err != nil {
		return err
	}
	s.db.startWALCheckpointLoop()
	s.reopened = true
	return nil
}

// WithArchiveSwap pauses new readerHandle queries while holding db.mu across
// fn's close, file replacement, and reopen sequence. Holding db.mu for the
// entire paused interval guarantees no db.mu-holding caller can block on
// paused reads and deadlock Reopen. If fn reopened the pools, post-reopen
// cache retirement and backfill restart run after db.mu is released.
func (db *DB) WithArchiveSwap(
	_ context.Context,
	fn func(*ArchiveSwap) error,
) error {
	if db.readOnly {
		return ErrReadOnly
	}
	db.StopUsageCacheBackfill()
	db.stopWALCheckpointLoop()
	db.mu.Lock()
	resumeReads := db.pauseReadsLocked()
	swap := &ArchiveSwap{db: db}
	err := func() error {
		defer db.mu.Unlock()
		defer resumeReads()
		return fn(swap)
	}()
	if !swap.reopened {
		return err
	}
	finishErr := db.finishReopen()
	if err != nil {
		return errors.Join(err, finishErr)
	}
	return finishErr
}

// CloseConnections closes both connections without reopening,
// releasing file locks so the database file can be renamed.
// Also drains any retired pools from previous Reopen calls.
// Callers must call Reopen afterwards to restore service.
//
// sql.DB.Close does not wait for in-use connections: a query started before
// the close keeps its driver connection (and file handle) until its rows are
// released. On Windows SQLite opens the database without FILE_SHARE_DELETE,
// so renaming over the file fails while any such handle survives. Because
// this method's contract is that the file can be renamed afterwards, it
// waits (bounded) for every closed pool to drain before returning.
func (db *DB) CloseConnections(ctx context.Context) error {
	if db.readOnly {
		return ErrReadOnly
	}
	db.StopUsageCacheBackfill()
	db.stopWALCheckpointLoop()
	db.mu.Lock()
	defer db.mu.Unlock()
	return db.closeConnectionsLocked(ctx)
}

// closeConnectionsLocked closes both connection pools without acquiring
// db.mu. The caller must hold db.mu for the whole close-and-drain interval.
// Keeping that lock held is important for staged database replacement: no
// writer can reopen a fresh pool between the close and the file swap.
func (db *DB) closeConnectionsLocked(ctx context.Context) error {
	db.cancelHeldFills()
	db.connMu.Lock()

	// Close the writer last: SQLite checkpoints and removes the WAL when
	// the final connection closes, and the reader pool is mode=ro so its
	// close cannot perform that checkpoint. Callers rename or delete the
	// WAL file after this returns, so a skipped checkpoint would lose
	// every write still sitting in the log.
	var errs []error
	closed := make([]*sql.DB, 0,
		len(db.retired)+len(db.undrainedPools)+2)
	for _, p := range db.retired {
		errs = append(errs, p.Close())
		closed = append(closed, p)
	}
	// Pools a failed close left undrained are already closed; they still
	// hold the file until drained, so the rename must wait for them like
	// every other pool.
	closed = append(closed, db.undrainedPools...)
	db.undrainedPools = nil
	r := db.rawReader()
	errs = append(errs, r.Close())
	closed = append(closed, r)
	// The writer pool is nil when a worker maintenance pass has it closed.
	// Guard the close so this lifecycle path can never nil-deref.
	w := db.rawWriter()
	if w != nil {
		errs = append(errs, w.Close())
		closed = append(closed, w)
	}
	db.retired = nil
	db.connMu.Unlock()

	// Drain with connMu released: queries racing the close fail fast on
	// the closed pools instead of blocking behind connMu, and releasing an
	// in-flight row never needs either lock. A drain timeout is an error:
	// proceeding would let the caller delete the WAL and rename the
	// database file while a connection still holds it, which breaks the
	// swap on Windows and risks discarding uncheckpointed WAL data. The
	// undrained pools are retained so a retry cannot succeed before they
	// actually drain.
	if undrained := drainPools(closed); len(undrained) > 0 {
		db.retainUndrainedPools(undrained)
		errs = append(errs, fmt.Errorf(
			"db connections still in use %v after close; "+
				"database file is not safe to replace",
			closeDrainTimeout))
	}

	// A write barrier (CloseWriter) may have closed the writer pool earlier,
	// leaving only read-only connections for this close — and a read-only
	// close cannot perform the final checkpoint. Callers are entitled to
	// rename the database file and delete its WAL sidecars afterwards, so any
	// committed writes still sitting in the log must be folded into the main
	// file before this method reports success.
	if w == nil && errors.Join(errs...) == nil {
		if cerr := checkpointWALWithoutWriter(ctx, db.path); cerr != nil {
			errs = append(errs, cerr)
		}
	}
	return errors.Join(errs...)
}

// checkpointWALWithoutWriter folds any remaining WAL into the main database
// file via a short-lived writable connection, for a CloseConnections whose
// writer pool was already closed by a write barrier. Closing the connection
// afterwards removes the truncated sidecars, restoring the writer-last close
// posture the method's contract promises.
func checkpointWALWithoutWriter(ctx context.Context, path string) error {
	if _, err := os.Stat(path + "-wal"); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("stat wal before final checkpoint: %w", err)
	}
	conn, err := sql.Open(sqliteArchiveDriverName, makeDSN(path, false))
	if err != nil {
		return fmt.Errorf("opening final checkpoint connection: %w", err)
	}
	defer conn.Close()
	var busy, logPages, checkpointedPages int
	if err := conn.QueryRowContext(ctx,
		"PRAGMA wal_checkpoint(TRUNCATE)",
	).Scan(&busy, &logPages, &checkpointedPages); err != nil {
		return fmt.Errorf("final wal checkpoint: %w", err)
	}
	if busy != 0 {
		return fmt.Errorf("final wal checkpoint: %w", ErrWALCheckpointBusy)
	}
	return nil
}

// drainPools waits until every connection in the already-closed pools has
// been released, so the underlying file handles are gone and the database
// file can be renamed on every platform. Gives up after closeDrainTimeout
// and returns the pools that still had connections checked out.
func drainPools(pools []*sql.DB) []*sql.DB {
	// The drain ignores caller cancellation: callers may rename the file only
	// after every closed pool has drained, so only the bound ends the wait.
	ctx, cancel := context.WithTimeout(context.Background(), closeDrainTimeout)
	defer cancel()
	return drainPoolsContext(ctx, pools)
}

func drainPoolsContext(ctx context.Context, pools []*sql.DB) []*sql.DB {
	var undrained []*sql.DB
	for _, p := range pools {
		if !drainPoolContext(ctx, p) {
			undrained = append(undrained, p)
		}
	}
	return undrained
}

func drainPoolContext(ctx context.Context, p *sql.DB) bool {
	for p.Stats().OpenConnections > 0 {
		select {
		case <-ctx.Done():
			return false
		case <-time.After(2 * time.Millisecond):
		}
	}
	return true
}

// Reopen closes and reopens both connections to the same
// path. Used after an atomic file swap to pick up the new
// database contents. Preserves cursorSecret.
func (db *DB) Reopen() error {
	if db.readOnly {
		return ErrReadOnly
	}
	db.StopUsageCacheBackfill()
	db.mu.Lock()
	if err := db.reopenLocked(); err != nil {
		db.mu.Unlock()
		return err
	}
	db.startWALCheckpointLoop()
	db.mu.Unlock()
	return db.finishReopen()
}

func (db *DB) finishReopen() error {
	// Reopen can follow a full archive replacement. Retire cache generations
	// tied to the old database ID so their notification workers do not keep
	// querying the replacement archive or retain SQLite pools indefinitely.
	databaseID, err := db.GetDatabaseID(context.Background())
	if err != nil {
		return fmt.Errorf("reading reopened database ID: %w", err)
	}
	if err := db.usageCache.RetireExcept(databaseID); err != nil {
		return fmt.Errorf("retiring old usage cache generation: %w", err)
	}
	return db.restartUsageCacheBackfillIfEnabled()
}

// reopenLocked performs the reopen while db.mu is already
// held. New connections are opened before closing old ones
// so the struct never points at closed handles on failure.
func (db *DB) reopenLocked() error {
	return db.reopenLockedWithBarrier(false)
}

// reopenLockedWithBarrier reopens both pools and leaves writerClosed in the
// requested state. Staged compaction reopens the installed archive with the
// barrier kept up so no write can land before the replacement commits; every
// other caller clears the barrier.
func (db *DB) reopenLockedWithBarrier(keepWriterBarrier bool) error {
	writer := openArchiveWriter(db.path)
	if err := installCJKFTSTriggers(writer, db.searchIndexRepairPending.Load()); err != nil {
		writer.Close()
		return fmt.Errorf("configuring reopened writer: %w", err)
	}

	reader := db.openReader(db.path)

	db.connMu.Lock()
	retired := append([]*sql.DB(nil), db.retired...)
	oldWriter := db.writer.Swap(writer)
	var oldReader *sql.DB
	db.activityKept.DeleteSlots(func(string) bool { return true })
	db.analyticsKept.Clear()
	db.searchKept.Clear()
	db.usageKept.DeleteSlots(func(string) bool { return true })
	db.activityMemo.swap(func() {
		db.frustrationMemo.Swap(func() { db.sessionStatsFacts.Swap(func() { oldReader = db.reader.Swap(reader) }) })
	})
	// Reopen fully restores the writer pool, so clear any writer-closed barrier
	// a prior CloseWriter set unless the caller keeps it. Without the clear a
	// resync swap that ran behind the worker write barrier would reopen the
	// pool yet keep rejecting writes.
	db.writerClosed.Store(keepWriterBarrier)
	// Resume readers paused for a live swap now that the replacement reader
	// pool is installed.
	if paused := db.readPause.Swap(nil); paused != nil {
		close(*paused)
	}

	// Retire the just-swapped pools. Concurrent readers that
	// loaded the old pointer before the swap may still have
	// in-flight queries; these pools will be closed on the
	// next Reopen, CloseConnections, or Close call. Skip a nil
	// old writer: a Reopen that follows CloseWriter swaps out a
	// nil pool, and retiring it would nil-deref on the next close.
	var freshRetired []*sql.DB
	if oldWriter != nil {
		freshRetired = append(freshRetired, oldWriter)
	}
	if oldReader != nil {
		freshRetired = append(freshRetired, oldReader)
	}
	db.retired = freshRetired
	db.connMu.Unlock()

	// Close pools from earlier reopens outside connMu. database/sql
	// may wait for active rows to finish, and that wait must not
	// block new reads from acquiring the guarded current reader.
	for _, p := range retired {
		if err := p.Close(); err != nil {
			log.Printf(
				"warning: closing retired db pool: %v", err,
			)
		}
	}
	return nil
}

// CloseWriter closes the writer pool without touching the reader pool, so
// read-only queries keep serving while a sync-worker owns the archive for a
// maintenance pass. Writes attempted while closed return ErrWriterClosed. The
// reader pool is mode=ro and cannot checkpoint, so it holds the WAL open across
// the handoff; the worker attaches to the same WAL. Callers must call
// ReopenWriter to restore write service.
//
// Failure posture: the writer pointer is swapped to nil (marking the barrier
// active) before the old pool is closed, so if the close or drain fails the
// barrier stays up and the undrained pool is retained. The caller must keep
// the write-owner flock and must not hand ownership to a worker — a possible
// double-writer racing the worker over the same archive is worse than a
// failed pass. Because ownership is never released on this path, the caller
// may restore write service with ReopenWriter: the surviving connection
// belongs to this process, and a later CloseWriter must drain the retained
// pool before it can succeed.
func (db *DB) CloseWriter() error {
	if db.readOnly {
		return ErrReadOnly
	}
	db.stopWALCheckpointLoop()
	db.mu.Lock()
	defer db.mu.Unlock()
	db.connMu.Lock()
	old := db.writer.Swap(nil)
	db.writerClosed.Store(true)
	pending := db.undrainedPools
	db.undrainedPools = nil
	db.connMu.Unlock()

	if old != nil {
		if err := old.Close(); err != nil {
			db.retainUndrainedPools(append(pending, old))
			return fmt.Errorf("closing writer pool: %w", err)
		}
		pending = append(pending, old)
	}
	// sql.DB.Close does not wait for checked-out connections: a stats or
	// git-cache query that snapshotted the writer handle may still hold the
	// single writer connection. The caller releases write ownership (the
	// flock) once this returns, so an undrained connection would overlap
	// with the worker's writes. Per the failure posture above, a drain
	// timeout is an error: the pools that failed to drain are retained so a
	// retry cannot report success while their connections survive, and the
	// caller keeps the flock rather than risking a double writer.
	if undrained := drainPools(pending); len(undrained) > 0 {
		db.retainUndrainedPools(undrained)
		return fmt.Errorf(
			"writer connection still in use %v after close; "+
				"keeping write ownership", closeDrainTimeout)
	}
	return nil
}

// retainUndrainedPools records closed-but-undrained pools so a later
// CloseWriter or CloseConnections drains them before it may succeed.
func (db *DB) retainUndrainedPools(pools []*sql.DB) {
	db.connMu.Lock()
	db.undrainedPools = append(db.undrainedPools, pools...)
	db.connMu.Unlock()
}

// ReopenWriter reopens the writer pool after a worker maintenance pass. It
// re-runs the writer-open half of Reopen (writable DSN, single connection,
// connection setup) and restarts the WAL checkpoint loop. The reader pool is left
// untouched.
func (db *DB) ReopenWriter() error {
	if db.readOnly {
		return ErrReadOnly
	}
	db.mu.Lock()
	defer db.mu.Unlock()

	writer := openArchiveWriter(db.path)
	if err := installCJKFTSTriggers(writer, db.searchIndexRepairPending.Load()); err != nil {
		writer.Close()
		return fmt.Errorf("configuring reopened writer: %w", err)
	}

	db.connMu.Lock()
	old := db.writer.Swap(writer)
	db.writerClosed.Store(false)
	db.connMu.Unlock()

	if old != nil {
		if err := old.Close(); err != nil {
			log.Printf("warning: closing stale writer pool: %v", err)
		}
	}
	db.startWALCheckpointLoop()
	return nil
}

// WriterClosed reports whether the writer pool is currently closed for a
// maintenance pass. Callers that conditionally own the write barrier check it to
// avoid double-closing or reopening a barrier an outer owner holds.
func (db *DB) WriterClosed() bool {
	return db.writerClosed.Load()
}

// Update executes fn within a write lock and transaction.
// The transaction is committed if fn returns nil, rolled back
// otherwise. It stops waiting for the lock when ctx ends.
func (db *DB) Update(ctx context.Context, fn func(tx *sql.Tx) error) error {
	if err := db.lockWriterCtx(ctx); err != nil {
		return err
	}
	defer db.mu.Unlock()

	// Fail fast before handing out a raw *sql.Tx: while the writer is closed
	// for a worker maintenance pass the pool pointer is nil, and a caller must
	// see ErrWriterClosed rather than a transaction from a torn-down pool.
	if db.writerClosed.Load() {
		return ErrWriterClosed
	}
	tx, err := db.getWriter().Begin(ctx)
	if err != nil {
		return fmt.Errorf("beginning transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// Reader returns guarded read-only query access.
func (db *DB) Reader() Reader {
	return db.getReader()
}

const (
	getSyncStateQuery = "SELECT value FROM pg_sync_state WHERE key = ?"
	setSyncStateQuery = `INSERT INTO pg_sync_state (key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`
	deleteSyncStateQuery = "DELETE FROM pg_sync_state WHERE key = ?"
)

// GetSyncState reads a value from the pg_sync_state table.
func (db *DB) GetSyncState(ctx context.Context, key string) (string, error) {
	return scanSyncState(db.getReader().QueryRow(ctx, getSyncStateQuery, key))
}

func scanSyncState(row *sql.Row) (string, error) {
	var value string
	err := row.Scan(&value)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return value, err
}

// SetSyncState writes a value to the pg_sync_state table.
func (db *DB) SetSyncState(ctx context.Context, key, value string) error {
	if err := db.lockWriterCtx(ctx); err != nil {
		return err
	}
	defer db.mu.Unlock()
	_, err := db.getWriter().Exec(ctx,
		setSyncStateQuery,
		key, value,
	)
	return err
}

// ErrDatabaseReplaced reports that the archive was rebuilt since the caller
// read its database ID.
var ErrDatabaseReplaced = errors.New("the local archive was rebuilt")

// SetSyncStatesForDatabase writes values to the pg_sync_state table in one
// transaction, and only while the archive's database ID is still databaseID.
// An archive swap cannot land between the writes, and a caller whose archive
// was rebuilt gets ErrDatabaseReplaced instead of writing into the
// replacement.
func (db *DB) SetSyncStatesForDatabase(
	ctx context.Context, databaseID string, values map[string]string,
) error {
	return db.Update(ctx, func(tx *sql.Tx) error {
		var current string
		if err := tx.QueryRowContext(ctx,
			`SELECT value FROM archive_metadata WHERE key = ?`,
			archiveMetadataDatabaseIDKey,
		).Scan(&current); err != nil {
			return fmt.Errorf("reading database id: %w", err)
		}
		if strings.TrimSpace(current) != databaseID {
			return ErrDatabaseReplaced
		}
		for key, value := range values {
			if _, err := tx.ExecContext(ctx, setSyncStateQuery, key, value); err != nil {
				return fmt.Errorf("writing sync state %s: %w", key, err)
			}
		}
		return nil
	})
}

// DeleteSyncStateByPrefix removes every pg_sync_state row whose key starts
// with prefix. prefix is escaped so LIKE metacharacters in it (%, _) match literally.
func (db *DB) DeleteSyncStateByPrefix(ctx context.Context, prefix string) error {
	if err := db.lockWriterCtx(ctx); err != nil {
		return err
	}
	defer db.mu.Unlock()
	escaped := escapeSyncStatePrefix(prefix)
	_, err := db.getWriter().Exec(ctx,
		"DELETE FROM pg_sync_state WHERE key LIKE ? ESCAPE '\\'",
		escaped+"%",
	)
	return err
}

// DeleteSyncState removes the pg_sync_state row for exactly key, if present.
func (db *DB) DeleteSyncState(ctx context.Context, key string) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	_, err := db.getWriter().Exec(ctx,
		deleteSyncStateQuery, key,
	)
	return err
}

// GetSyncStateTx reads sync metadata inside the caller's transaction.
func GetSyncStateTx(ctx context.Context, tx *sql.Tx, key string) (string, error) {
	return scanSyncState(tx.QueryRowContext(ctx, getSyncStateQuery, key))
}

// SetSyncStateTx writes sync metadata inside the caller's transaction.
func SetSyncStateTx(ctx context.Context, tx *sql.Tx, key, value string) error {
	_, err := tx.ExecContext(ctx, setSyncStateQuery, key, value)
	return err
}

// DeleteSyncStateTx removes exactly one key inside the caller's transaction.
func DeleteSyncStateTx(ctx context.Context, tx *sql.Tx, key string) error {
	_, err := tx.ExecContext(ctx, deleteSyncStateQuery, key)
	return err
}

// ListSyncStateKeysByPrefixTx returns literal-prefix matches in the caller's transaction.
func ListSyncStateKeysByPrefixTx(ctx context.Context, tx *sql.Tx, prefix string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, "SELECT key FROM pg_sync_state WHERE key LIKE ? ESCAPE '\\'", escapeSyncStatePrefix(prefix)+"%")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var keys []string
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		keys = append(keys, key)
	}
	return keys, rows.Err()
}

func escapeSyncStatePrefix(prefix string) string {
	return strings.NewReplacer("\\", "\\\\", "%", "\\%", "_", "\\_").Replace(prefix)
}

// GetOrCreateSyncState returns a sync-state value, atomically creating it
// with defaultValue when absent.
func (db *DB) GetOrCreateSyncState(ctx context.Context, key, defaultValue string) (string, error) {
	if err := db.lockWriterCtx(ctx); err != nil {
		return "", err
	}
	defer db.mu.Unlock()
	w := db.getWriter()
	var value string
	err := w.QueryRow(ctx,
		`INSERT INTO pg_sync_state (key, value)
		 VALUES (?, ?)
		 ON CONFLICT(key) DO NOTHING
		 RETURNING value`,
		key, defaultValue,
	).Scan(&value)
	if err == nil {
		return value, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	err = w.QueryRow(ctx,
		"SELECT value FROM pg_sync_state WHERE key = ?", key,
	).Scan(&value)
	return value, err
}

// SetExtractCandidateFindingsAllowed selects the secret-findings tier that
// gates recall extraction on this archive: false (default) excludes a session
// on any recorded finding, true on definite-confidence findings only. The
// extraction manager sets it from configuration; the eligibility, guard,
// activation and reconciliation queries all read it.
func (db *DB) SetExtractCandidateFindingsAllowed(allow bool) {
	db.extractAllowCandidateFindings.Store(allow)
}

// ExtractCandidateFindingsAllowed reports the current policy; see
// SetExtractCandidateFindingsAllowed.
func (db *DB) ExtractCandidateFindingsAllowed() bool {
	return db.extractAllowCandidateFindings.Load()
}
