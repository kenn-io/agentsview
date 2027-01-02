---
last_edited: 2026-12-29
---

# Session Format Source Inventory

This inventory records the best reproducible evidence currently available for
the session formats consumed by Agentsview. It is a maintainer research aid, not
a compatibility guarantee. Source links are pinned; documentation links are
moving first-party pages and include the date checked.

Evidence classes:

- `source`: public producer, persistence, schema, or migration source.
- `documentation`: first-party format documentation without suitable public
  producer source.
- `no-public-source`: no usable public source or authoritative format
  documentation was found after the searches recorded in the entry.

Usage notes distinguish values persisted by the provider from costs Agentsview
computes later with its pricing catalog. A compatible upstream implementation,
independent parser, or recorded fixture is useful evidence for a format, but is
called out when it is not the product's own producer source.

## Pricing Catalog Evidence

Agentsview uses Pydantic GenAI Prices v2 as its historical and conditional
pricing source. The embedded snapshot pins upstream
[`data.json`](https://github.com/pydantic/genai-prices/blob/83a49e8b386176a1e28e9d9aedeea5e2b4abc586/prices/new_data/v2/data.json)
and its generated
[`JSON Schema`](https://github.com/pydantic/genai-prices/blob/83a49e8b386176a1e28e9d9aedeea5e2b4abc586/prices/new_data/v2/data.schema.json)
at commit `83a49e8b386176a1e28e9d9aedeea5e2b4abc586`. Agentsview preserves the
complete upstream JSON in its embedded artifact and refreshed singleton row. It
compiles the provider and model match rules, ordered start-date and UTC
time-window conditions, token prices, and whole-request tier thresholds at
runtime. The upstream v2 schema permits generic JSON numbers for prices;
Agentsview rejects negative scalar, tier base, and tier prices while accepting
zero. Reverified 2026-08-26 against the pinned data, schema, typed Python
source, and parser boundary.

For a usage event with a valid timestamp, pricing precedence is a user custom
rate resolved from the reported or caller-supplied canonical model, a matching
Pydantic conditional rate at that timestamp, then the existing flat catalog. An
exact custom rate for the reported model takes precedence over canonicalization.
Events without a valid timestamp skip Pydantic because choosing its oldest
conditional record would invent a historical date. Pydantic currently carries
both GPT-5.6 Luna price periods but not Grok 4.6, so the flat fallback remains
necessary.

Agentsview's flat fallback prices come from LiteLLM's
[`model_prices_and_context_window.json`](https://github.com/BerriAI/litellm/blob/7d50a31eb5b080c29438f97be7701e117938ce88/model_prices_and_context_window.json)
at pinned commit `7d50a31eb5b080c29438f97be7701e117938ce88`. Models retired from
that catalog retain their last embedded rates from
[`418c7c6012d7c39a9d4a28c72cabe1995595ad2b`](https://github.com/BerriAI/litellm/blob/418c7c6012d7c39a9d4a28c72cabe1995595ad2b/model_prices_and_context_window.json).
Current rows always win; the previous source fills only missing model keys. The
generated bundle records both immutable refs as `source_ref` and
`retained_source_ref`. This keeps older archived usage priceable without
replacing current rates with stale ones.

The embedded catalog includes LiteLLM's service-tier rows. For `gpt-6.1-sol`,
priority costs $4 input, $0.20 cache read, and $20 output per million tokens.
Reverified 2026-10-27 against the pinned
[`get_cost_per_unit` calculator](https://github.com/BerriAI/litellm/blob/7d50a31eb5b080c29438f97be7701e117938ce88/litellm/litellm_core_utils/llm_cost_calc/utils.py#L804-L842):
each missing tier field uses its standard counterpart; within a published tier
band, missing fields try the standard rate at the same threshold before the base
rate. At request thresholds, a published priority band wins and a standard band
fills a missing priority band. Fast base rates stay flat only when neither row
publishes bands.

The current catalog prices plain `gpt-6-astra` at $10 input, $50 output,
$12.50 cache write, and $1 cache read per million tokens. Above 272k request
input tokens those rates become $20, $75, $25, and $2. `gpt-6-sol` uses $2, $10,
$2.50, and $0.20, with $4, $15, $5, and $0.40 above 272k. `gpt-6.1-sol` uses the
same input, output, and write rates as Sol, but cache reads cost
$0.10 below or at 272k and $0.20 above it. The current flat `gpt-5.6-sol` row
uses $4 input and $20 output; timestamped usage still uses matching GenAI price
history first.

LiteLLM's
[`cost_per_token` implementation](https://github.com/BerriAI/litellm/blob/7d50a31eb5b080c29438f97be7701e117938ce88/litellm/litellm_core_utils/llm_cost_calc/utils.py)
shows that these catalog fields are request-pricing thresholds rather than
model-name conventions. Reverified 2026-10-02 against both pinned catalogs, the
current cost implementation, and embedded fallback/CLI regression tests.

Agentsview recognizes the anchored standard field shape
`input_cost_per_token_above_<N>[k]_tokens`, including the published 200K and
272K bands, and reads output, cache-creation, 1h cache-creation, and cache-read
companions with the same suffix. The base
`cache_creation_input_token_cost_above_1hr` key is the 1-hour-TTL cache-write
rate (2x input for Anthropic models), not a request-pricing band; its own banded
variants such as `cache_creation_input_token_cost_above_1hr_above_200k_tokens`
follow the companion-suffix shape. Reverified 2026-08-25 against the pinned
catalog: `claude-fable-5` publishes `cache_creation_input_token_cost` 1.25e-05
and `cache_creation_input_token_cost_above_1hr` 2e-05 per token.

A band applies only when whole-request input is strictly greater than its
threshold; when several bands exist, the highest eligible threshold wins. Batch,
Flex, and regional suffixes are excluded because stored usage does not identify
those variants. For entries whose `litellm_provider` is `openai`, Agentsview
imports `_priority` fields and their `_above_272k_tokens` bands as
`<model>@priority` rows for Codex Fast billing. The billing resolver keeps
standard thresholds where LiteLLM has no matching priority band. Data version
155 reparses Codex, TraeX, and Augure Code sources in place to add the billing
identity.

[Anthropic fast mode](https://platform.claude.com/docs/en/build-with-claude/fast-mode#pricing)
requests record `usage.speed: "fast"`. For entries whose `litellm_provider` is
`anthropic`, Agentsview multiplies every rate, including cache and band rates,
by `provider_specific_entry.fast` and imports the result as a `<model>@priority`
row. Data version 277 sets the billing identity from archived usage, without
reparsing source files.

Claude and Codex session artifacts provide normalized input, output,
cache-creation, and cache-read token categories, but they do not supply this
pricing metadata. Agentsview therefore uses their request boundaries and token
counts with the catalog bands; it does not infer thresholds from provider or
model names.

Unless an entry states otherwise, entries were last verified on 2026-07-19. A
pinned revision is a reproducible research snapshot, not a claim that it
produced every historical artifact that Agentsview accepts. Where an entry
covers several generations, its **Format** and **Agentsview** fields identify
that boundary; the parser, its colocated tests, and `internal/parser/testdata`
remain the implementation evidence for observed legacy or closed-source
artifacts. Add a producer release or format-version range when one can be tied
confidently to an artifact.

An evidence class names the strongest public authority in an entry, not every
claim in that section. Source links may prove a current producer or migration
while an explicitly labeled limitation remains based on observed files. Generic
standards or documentation that only proves an export exists do not establish
the complete persisted schema.

For `no-public-source` entries, the repeatable search used the first-party
pages, organizations, or pinned public repositories named in the entry, plus
repository and code searches for `<display name> session format`,
`<display name> persistence`, and `<display name> token usage cost`, including
likely JSONL and SQLite names. Reverify an entry during provider-release
investigations, when a new artifact generation appears, for parser or
usage-accounting bug reports, and during periodic inventory review. Record newly
discovered exact URLs, releases, and queries in the provider entry. If a
repository or document disappears, retain its original URL and commit hash and
add an archived or maintained mirror without replacing the original identity.

## Tool Sequence Evidence

The sequence extractor uses provider failure statuses and the empty-result
observations recorded below. Its completed-with-empty-body rule is analyzer
policy, not a provider format guarantee: a `completed` or `success` status, zero
retained content length, and an empty body count as empty for the `Read`,
`Grep`, and `Glob` categories, or tools named `search`, `WebSearch`,
`search_web`, and `web_search`. Categories use the shared tool normalization, so
`Read` includes tools such as `fetch`, `read_web_page`, and `list_files`.
Missing status alone does not satisfy this rule. In particular, ordinary Claude
Code `WebSearch` results do not gain a completion status from their name.

Ingestion marks image-only and staged results from individual result events,
before the display summary adds agent labels. When no events exist, it checks
the retained result body. Missing content, nonterminal statuses, and these
non-text results remain unknown. These classifications describe retained
evidence; they do not establish whether a tool helped the task.

## Harness Deliveries

A harness can store its own text as a user message. The Claude and Codex
parsers, and the providers that share them, mark a message `harness_message`
when its first line opens a Codex stop-hook reply
(`<hook_prompt hook_run_id="stop:`), a T3 Code sender note
(`[T3 Code: ... not the user.]`), a T3 delegated-task report
(`Delegated task node:delegated-task:`), or a T3 Code pull-request watch notice.
Only the opening line counts, read unchanged: a leading space, BOM, or
`Context handoff` prefix keeps a message typed, as does a quoted marker later in
a prompt. Only the Activity chart reads the mark; transcripts, search, and
session counts keep these messages. The web page does its own matching in
`frontend/src/lib/utils/deliveries.ts`: it recognizes the same headers plus T3
Code's other task, subagent, and background command notices, and shows matches
after the session's first prompt as cards. Commands and skills an agent sends
through T3 Code carry no header and count as typed.

## Claude Code (`claude`)

- **Claude Code 2.0 flat subagent transcripts (checked 2027-01-01):** Claude
  Code 2.0 saved sidechain subagents directly inside
  `<project>/agent-<id>.jsonl` beside the main session instead of
  `<project>/<session>/subagents/agent-<id>.jsonl` (observed in anonymized
  v2.0.31–2.0.55 transcripts in
  [claude-code-log](https://github.com/daaain/claude-code-log/blob/f01e961a44140cd90a0cce560a8cd303d2aa7966/test/test_data/real_projects/-Users-dain-workspace-JSSoundRecorder/agent-3430b97e.jsonl)).
  Each entry carries `isSidechain: true` and `sessionId` naming the parent
  session. Agentsview discovers flat `<project>/agent-*.jsonl` files, links
  them to their parent as `subagent`, and excludes warmup-only files (a sole
  `"Warmup"` prompt or a sole sidechain greeting with no tool calls).

- **Recorded rewinds (Claude Code 2.1.357):** In an interactive recording, both
  a rewind to the first prompt and a later-turn rewind wrote a `last-prompt`
  record with `explicit: true` and an all-zero `leafUuid` after the
  replacement prompt and its attachments. The replacement shared the discarded
  prompt’s parent, including a null parent for the first prompt.

- **Typed skills:** In 11 recorded invocations, a hidden user record beginning
  with `Base directory for this skill:` had the command’s UUID as `parentUuid`
  and the same timestamp. Expansions from the Skill tool have
  `sourceToolUseID` instead of representing another invocation.

- **Local commands (Claude Code 2.1.301–2.1.354):** A local slash command starts
  with `<command-name>` after a `<local-command-caveat>` record. A skill
  prompt starts with `<command-message>` instead. Data version 253 marks local
  slash commands and `<bash-input>` as `local_command` so they don't determine
  the final turn.

- **Shell output (checked 2026-12-22):** Claude Code stores the output of a `!`
  command as its own `type:"user"` record, separate from the `<bash-input>`
  command, as reported in
  [#4335](https://github.com/kenn-io/agentsview/issues/4335). Five local
  records, three of them distinct, from Claude Code 2.1.301 and 2.1.337 have
  string content that opens with `<bash-stdout>`, followed by a
  `<bash-stderr>` block, and no `isMeta`. When the whole record is a stdout
  block, a stderr block, or stdout followed by stderr, Agentsview stores it as
  a searchable tool row with `source_subtype` `tool_result`, outside prompt
  counts and first messages. The command stays a prompt, and so does a message
  that only quotes an opening tag. Cowork, Qoder, and iCodeMate share the
  parser, but their transcripts were not checked for this record. Data version
  249 reparses their sources in place. `TestTypedPrompt` covers full and
  incremental parsing.

- **Failed-run ending (observed 2026-12-10):** `claude -p` on Claude Code
  2.1.341 with an empty config directory exits 1, and its last assistant
  record has `model: "<synthetic>"`, `stop_reason: "stop_sequence"`,
  `isApiErrorMessage: true`, and `error: "authentication_failed"`. An
  unreachable API with retries off ends the same way with
  `error: "server_error"`. The parser counts a `<synthetic>` `stop_sequence`
  as a finished turn and leaves the stored stop reason as written. A model's
  own `stop_sequence` stays `clean`. Cowork, Qoder, and iCodemate share the
  parser, but none of them was observed writing this record, so the rule
  applies to Claude Code only. See `claudeStopReason` in
  `internal/parser/claude/claude.go`.

- **Starting folder:** Claude-format transcript records can carry a top-level
  `cwd`, as in `internal/parser/testdata/claude/valid_session.jsonl`. The
  producer format has no public source; the fixture records the shape the
  parser accepts. AgentsView takes the `cwd` of the first parsed entry in each
  session or fork. If that entry has no `cwd`, the starting folder is unknown;
  a later entry does not fill it. `TestClaudeSubagentContinuationMetadata`
  covers continuation handling.

- **Tool paths (rechecked 2026-11-29):** The
  [hooks reference](https://code.claude.com/docs/en/hooks#pretooluse-input)
  describes `file_path` as an absolute path for Read, Write, and Edit. The
  checked-in `claude/valid_session.jsonl` fixture exercises the transcript's
  `tool_use.input.file_path` shape; reporting sync retains this structured
  path for repository attribution.

- **Launched runs (checked 2026-11-27):** The
  [CLI reference](https://code.claude.com/docs/en/cli-reference) documents
  `-p`, `--session-id`, and `--output-format json`, whose result carries
  `session_id`. The parser reads a run's ID only from the Bash `tool_use` that
  started it and that call's own `tool_result`; the
  `data-version-corpus/claude/project/launched_run.jsonl` fixture covers both.

- **Modified-time refresh without a write (observed 2026-11-15):** On a machine
  running Claude Code 2.1.325, four transcripts of open sessions received new
  modified times exactly 3,600 seconds apart while their size and SHA-256
  stayed the same. The producer code that does this was not identified, and no
  public source was searched. Sync therefore treats a same-size transcript
  whose content hash equals the stored hash as unchanged: it records the new
  modified time on the session row and parser checkpoint and does not parse. A
  same-size transcript whose hash differs is still parsed in full. See
  `sourceOnlyTouched` in `internal/sync/sourcefile/incremental.go` and
  `internal/sync/claude_touch_test.go`.

- **Native resume (checked 2026-11-11):** Claude Code 2.1.322's installed
  producer resolves the checkout through realpath when possible and replaces
  each non-ASCII-alphanumeric UTF-16 unit with `-` without Unicode
  normalization. For paths over 200 units it appends a base-36 signed 32-bit
  hash after the first 200 encoded units. `CLAUDE_CODE_PROJECT_DIR_NAME` is
  accepted in local mode only with a nonempty `CLAUDE_CONFIG_DIR` and a valid
  non-reserved name. The producer reads `worktree-state` records last-wins per
  session and recognizes `worktreeSession: null` as an explicit clear.
  Materialization appends that native clear only for a selected session whose
  final binding is non-null; the rest of the source bytes remain unchanged.
  The [official session documentation](https://code.claude.com/docs/en/sessions)
  describes project storage and resume behavior.

- **Hook output (checked 2026-11-04):** The parser reads the `hook_success`
  attachment shape reported in
  [#2456](https://github.com/kenn-io/agentsview/issues/2456) with `content`,
  and in two first-hand reports with `stdout` and `stderr`:
  [claude-code#88086](https://github.com/anthropics/claude-code/issues/88086),
  [claude-code#85951](https://github.com/anthropics/claude-code/issues/85951).
  It accepts only a JSON object whose `type` is `attachment` and whose
  `attachment.type` is `hook_success`, `hook_additional_context`, or
  `hook_cancelled`, reads the optional `hookName`, `hookEvent`, `command`,
  `toolUseID`, `content`, `stdout`, and `stderr` string members, and keeps
  each channel's text as written. Null optional strings are treated as absent;
  other non-string values reject the hook. For `hook_additional_context`, it
  joins the `content` string array with newlines and skips empty output.
  Cancelled hooks keep their metadata even without output. Typed `timedOut`
  and `timeoutMs` fields distinguish timeouts from explicit cancellation. Hook
  error attachments are still not imported. The parser also imports `system`
  records with subtype `stop_hook_summary`, retaining `hookLabel` as the Hook
  event line, `hookCount`, each `hookInfos` command and optional `promptText`,
  the `hookAdditionalContext` string array joined with newlines, string
  elements of `hookErrors`, `preventedContinuation`, `stopReason`, and
  `toolUseID` as labeled body sections. Non-string error elements are skipped
  individually. A summary needs errors, prompt text, additional context, a
  stop reason, or `preventedContinuation: true` to become a card; commands
  alone add no card. Claude Code 2.1.301's installed producer constructs this
  summary with `Lhs`, including `hookLabel`; its `wno` schema defines each
  hook info's `command` and optional `promptText` strings, and `Cno` validates
  `hookAdditionalContext` as a string array. Its HTTP, MCP, and command
  cancellation constructors supply boolean `timedOut` and numeric `timeoutMs`.
  These are installed producer evidence, rather than a public persistence
  schema. The [hooks documentation](https://code.claude.com/docs/en/hooks)
  defines the hook protocol's stdout and stderr, not transcript persistence.
  Full and incremental parsing emit system rows with a null dialogue field,
  like queued system rows and compact boundaries, so content search can find
  hook text when system messages are included in substring, regex, and
  full-text search. The plain body separates hook name, hook event, command,
  tool-use id, content, stdout, and stderr without trimming or interpreting
  their text. Native identity fields are retained only when supplied. Claude
  Code 2.1.301's installed bundle routes all seven `hook_success` constructors
  through `en`, whose attachment envelope stamps hooks with
  `new Date().toISOString()`. Its other attachment constructors also supply or
  preserve timestamps. The same bundle has eight `hook_cancelled` constructors
  with `hookName`, `hookEvent`, and `toolUseID`. Three also carry `command`;
  none require output text. The timestamp-free example in the original report
  is explicitly synthetic. Each owner's attachments sort stably by timestamp
  before merging, with undated attachments last. File order can differ from
  timestamp order when a queued prompt is persisted after a later hook.
  Incremental parsing falls back to a full parse when any dated appended
  attachment precedes the stored tail's timestamp. Timestamp ordering can
  place a hook after an assistant even when its source bytes precede the
  response. A continuation of the same message ID uses a full parse when
  stored hooks trail the last assistant, so suffix replacement cannot discard
  those earlier attachments. Runs with only trailing queued prompts keep the
  bounded suffix reparse. Hooks follow their native parent into the main
  conversation or a fork, including parents hidden by `isMeta` and attachment
  chains through skipped empty hooks, cancelled hooks, and other attachment
  types. Hooks attached to discarded retry branches are dropped. Unresolved
  parents and linear parsing use the original conversation timeline, alongside
  queued prompts. Linear parsing skips parent lookup because all hooks use
  that timeline. This parser stage uses existing message fields. Deferred hook
  identities stay on stored rows but do not advance the ordinary entry-chain
  resume cursor for any imported hook subtype. In normal transcript mode, hook
  rows use a collapsed Hook output card and an independent Hooks filter.
  Cancelled hooks have a Hook cancelled label. Focused mode hides these rows
  without treating them as new prompts. The card preserves escaped body text.
  Data version 167 reparses readable Claude, Cowork, Qoder, and iCodeMate CLI
  sources in place. The upgrade preserves session and public message
  identities, pins, notes, names, stars, and retained rows whose sources are
  gone; archive-only archives retain their pending state without source sync.
  The messages API preserves the existing system/source fields and body.
  PostgreSQL preserves source identity, the system flag, and dialogue
  projection fields. ClickHouse runtime behavior remains unverified.

- **Protected skill paths (2026-10-28):** Reverified against a local Claude
  transcript containing a `tool_use` block named `Read` with `input.file_path`
  pointing to a `SKILL.md` in Downloads. Shared local skill inference applies
  the macOS protected-path policy before reading frontmatter, including
  through directory symlinks. `TestSkillInferenceSkipsProtectedPaths` covers
  this with synthetic files, the explicit opt-in, and ordinary unprotected
  paths. No producer format changed.

- **Blank thinking usage (2026-10-27):** Reverified against the synthetic
  transcript in [#2469](https://github.com/kenn-io/agentsview/issues/2469),
  kept in `internal/parser/testdata/claude/blank_thinking_usage.jsonl`. An
  assistant record can carry only
  `{"type":"thinking","thinking":"","signature":"..."}` under its own
  `message.id` with nonzero `message.usage`. Same-`message.id` chunks merge
  before extraction, so a record that still renders no text is its own
  response. It is stored as a hidden system row that keeps its usage; a blank
  record with all-zero usage is still skipped. Data version 150 reparses
  Claude-format sources in place.

- **Screenshot intake (checked 2026-10-24):** A frozen native-file selection
  retained JSONL envelopes, message and tool identifiers, subagent
  transcripts, and companion text files. Decoded-string sanitization followed
  by ordinary sync into a fresh archive retained thinking, tool-result events,
  and parent relationships. This is local parser evidence, not a new producer
  format. The [corpus guide](../screenshots/corpus.md) owns the sanitization
  procedure.

- **Channel messages (2026-10-23):** Reverified against the synthetic Claude
  Code 2.1.305 Telegram transcript in
  [#2400](https://github.com/kenn-io/agentsview/issues/2400), kept in
  `internal/parser/testdata/claude/channel_messages.jsonl`. Inbound channel
  questions are `user` entries with `isMeta: true` and `origin.kind: channel`.
  They remain user turns. Peer-origin meta entries are system messages, and
  other `isMeta` entries stay hidden. Transcript text retains the `<channel>`
  envelope, while session previews show its body.

- **Dialogue projection:** Reverified 2026-10-17 against the shared block parser
  and ingest fixtures. Text blocks retain literal thinking and tool markers;
  separate thinking blocks remain available as reasoning. Cowork, iCodeMate
  CLI, and Qoder share this parser. Amp and OpenClaude use the same block
  extraction. Hosted changes to dialogue derivation alone preserve session
  identity and content revisions. Parser changes to other fields, such as Pi
  reasoning text, still produce a new revision.

- **Launch evidence (2026-10-07):** Claude Code 2.1.293's bundled CLI launch
  initializer records `entrypoint=sdk-cli` for print-mode launches and `cli`
  for interactive terminal launches; SDK libraries use `sdk-py` or `sdk-ts`.
  Worker prompts record `turnOrigin=sdk`; relayed human prompts record
  `turnOrigin=human` and `origin.kind=human`, even when `promptSource=sdk`.
  AgentsView records `parser_relationship_type=subagent` for parentless
  `sdk-cli` sessions with no existing relationship when the first real
  normalized prompt has SDK origin, after queued prompts merge. When such a
  parentless headless run is classified as automated, AgentsView leaves
  `relationship_type` empty so it counts as Automated instead of Subagents,
  and restores `relationship_type=subagent` if automation clears (for example,
  on a second user turn or after removing a user `[automated]` pattern).
  Sessions with `entrypoint=roborev` (from `CLAUDE_CODE_ENTRYPOINT=roborev`,
  which Claude Code preserves verbatim on `-p` launches) count as automated
  directly via `IsAutomatedSessionMetadata` without subagent promotion. SDK
  ingress discards queued SDK origin before attachments are persisted. A
  queued first prompt supplies no SDK evidence and blocks later-turn inference.
  Human origin wins conflicting markers; missing origin remains ambiguous.
  Explicit provider kinds remain intact. Data version 127 reparses readable
  sources once. Reverified 2026-10-08 against parser fixtures, user-line
  entrypoints in sync fixtures, and context-first appends in usage-only
  archives. The first real prompt reparses an `sdk-cli` session with zero
  stored user messages and no explicit provider kind, replacing stored
  streaming messages. Assistant appends stay incremental. Reverified
  2026-10-08 against first-prompt streaming fixtures in full and usage-only
  archives. Deleted transcripts prevent historical origin repair; stored
  entrypoints alone do not distinguish workers from human SDK conversations.
  The original evidence came from the installed producer and local
  transcripts. Public source is unavailable. Queued fixtures follow the
  bundled ingress and persistence path; no native queued-origin transcript has
  been captured.

Rechecked 2026-09-11 against the existing provider parser and its metadata
fixtures: the first nonempty JSONL `sessionId` supplies `SourceSessionID`. A
filename alone does not supply that provider identity. Hosted multi-device
fixtures retain this field; missing identities remain source-local.

- **Performance fixture check (2026-09-04):** Rechecked the pinned Codeburn
  format notes below for project-scoped JSONL. `cmd/perfsim` uses the shared
  Claude fixture builder to emit user/assistant pairs with message/request
  identities and usage, then checks actual parsed counts. These synthetic
  records are a measured subset, not an authoritative or exhaustive schema.

- **Format:** Project-scoped JSONL transcripts, including subagent JSONL, with
  `user`, `assistant`, `system`, and progress records.

- **Pull request links (2026-10-07):** Checked against local Claude Code 2.1.x
  transcripts. The CLI appends top-level records shaped
  `{"type":"pr-link","prNumber":123,"prUrl":"https://github.com/owner/repo/pull/123","prRepository":"owner/repo","sessionId":"...","timestamp":"..."}`.
  Claude Code PR-link records carry no message `uuid` and are re-appended,
  so PR links apply to every split of a forked transcript. One transcript can
  repeat the same link hundreds of times, so Agentsview requires the recorded
  repository and number and keeps every distinct normalized URL. Parser
  fixtures reverified on 2026-10-13 cover more than 100 links, incremental
  reparsing only for new URLs, and rejection when a recognized PR URL
  disagrees with its repository or number. The record does not say whether the
  session opened the pull request. Undocumented upstream; evidence is
  `no-public-source`. See `claudePRLink` in `internal/parser/claude/claude.go`
  and `internal/parser/pr_links.go`. AgentsView also extracts URLs from
  retained user prompts across providers; a mention does not establish active
  work.

- **Continuation parsing (2026-10-01):** Rechecked the native provider with the
  synthetic two-parent fixture in
  `internal/parser/claude/claude_subagent_parent_test.go`. An unreadable
  companion fails the parse instead of returning a partial session for
  replacement. Directory enumeration and candidate stat errors also fail full
  and incremental parsing; restoring access lets a retry include both
  transcripts. Joined transcripts use the native metadata and title precedence
  rules, and companion forks remain separate sessions. Companion discovery
  matches the agent filename across different workflow folders beneath other
  parents in the same project; synthetic fixtures verify both flat and nested
  layouts. The sync retention regression in
  `internal/sync/parse_retention_test.go` checks that admission and pending
  writes account for both files without changing the stored transcript size.
  Sync regressions also verify that newly discovered earlier messages replace
  the saved ordinal stream, and that recorded contributor paths preserve
  archived messages across missing files, restarts, and rebuilds. Restoring
  the files permits readable corrections to replace the saved transcript. This
  verifies Agentsview behavior, not Claude's persistence format. Rechecked
  2026-10-06 with the archive reparse fixtures: local archive capture groups
  the native parser's verified continuations and their companions into one
  source. Reparse preserves either seed transcript's stored path and refuses
  replacement if a recorded contributor is absent. Hosted capture plans and
  watcher discovery are unchanged. Scoped discovery covers each affected
  project under its configured root so companion transcripts remain in scope.
  Rechecked 2026-10-14 with discovery fixtures: a project that vanishes or
  becomes a file during raw-capture enumeration makes discovery incomplete
  even if it returns before enumeration ends. Scoped reconciliation accepts
  missing paths as absence.

- **Title evidence (2026-09-13):** A local corpus measure sampled 768 files and
  found 12,261 `ai-title` records, with a mean of 15.96 records per file and a
  maximum of 454. No sampled `aiTitle` value was empty. `custom-title`
  occurred in 7 files, and `sessionName` did not occur. Native Claude parsing
  adopts non-empty `aiTitle` when no user rename is present and leaves
  `sessionName` to compatible producer parsing. A title appended after the
  session is stored is persisted by one escalating full parse while the stored
  name is still empty, and repeated records stay incremental after that parse.
  A transcript that is no longer being written is not re-read, so it re-titles
  on its next full parse.

- **User rename evidence (2026-09-30):** Claude Code 2.1.285 records a user
  rename as
  `{"type":"custom-title","customTitle":"<name>","sessionId":"<id>"}` appended
  to the session transcript. The installed bundle's `saveCustomTitle` writes
  that record, its rename handler rejects an empty name, and its session
  metadata re-append writes the current title again after later turns; one
  local renamed transcript carried 18 copies. The bundle's resume picker
  displays `customTitle ?? aiTitle`. Native parsing treats a non-empty
  `customTitle` like a `/rename` command, where the last rename record in file
  order wins, and both outrank `aiTitle`. An appended `custom-title` escalates
  to a full parse only when it differs from the stored session name, so the
  repeated copies stay incremental. The same release also writes
  `{"type":"agent-name","agentName":...}` beside each rename, but the bundle
  also sets that agent name automatically, so it is not treated as a user
  title. Data version 118 reparses existing sessions once, so renames made
  before the upgrade appear.

- **Peer message evidence (2026-10-04):** Claude Code 2.1.280 persists a message
  from another local session in the receiving transcript as
  `{"type":"attachment","attachment":{"type":"queued_command","commandMode":"prompt","isMeta":true,"prompt":"<cross-session-message from=... from-name=... from-mode=...>\nBODY\n</cross-session-message>","origin":{"kind":"peer","name":...,"body":...}}}`,
  with `queue-operation` `enqueue` and `remove` records around it. The
  harness may also write a `type:"user"` record with `isMeta:true` and
  `promptSource:"system"` carrying a delivery notice. Native parsing
  classifies a prompt that starts with `<cross-session-message` as a system
  row with `source_subtype` `peer_message`, keeping the wrapper so the sender
  stays visible. That parser version dropped non-channel `isMeta` user
  records. Task notifications in the same release are `type:"user"` records
  with `origin:{"kind":"task-notification"}` and a `<task-notification>` body,
  which the existing `task_notification` rule already covers. Checked against
  a local transcript corpus; the synthetic fixture
  `internal/parser/testdata/claude/queued_peer_messages.jsonl` mirrors these
  shapes. Data version 126 reparses existing sessions once.

- **Peer user records (2026-11-06):** The Claude Code 2.1.310 transcript excerpt
  in [#2718](https://github.com/kenn-io/agentsview/issues/2718) contains
  inbound `type:"user"` records with `isMeta:true`, `promptSource:"system"`,
  `turnOrigin:"peer"`, and `origin.kind:"peer"`. Their content starts with
  `Another Claude session sent a message:` before the cross-session wrapper.
  This is a reported artifact, not a capture made for this change. Static
  inspection of the installed 2.1.314 producer corroborates peer-origin queue
  entries with `isMeta:true` and preservation of `origin` in user messages.
  Its turn-origin classifier also maps channels and other origins to `peer`,
  so `turnOrigin` alone does not identify a cross-session message. No live
  delivery was run. Searches for
  `"cross-session-message" repo:anthropics/claude-code` and
  `"turnOrigin" repo:anthropics/claude-code` returned no code hits. The public
  tree at `90380efca7f9d73e206fac453f841b6acd664f4d` does not expose the
  persistence implementation. The evidence class remains `no-public-source`.
  Agentsview retains peer-origin user records as system `peer_message` rows,
  preserving their text and excluding them from human turn counts and
  previews. Synthetic regressions in
  `internal/parser/claude/claude_peer_test.go` cover full and incremental
  parsing, content blocks, delivery notices, and rewind identity. Data version
  166 reparses Claude, Cowork, Qoder, and iCodeMate sources in place. The
  archive regression checks that unchanged sources recover the message without
  changing session identity. Deleted sources cannot recover messages omitted
  by the previous parser.

- **Evidence:** `no-public-source`.

- **Upstream:** The public
  [Claude Code repository](https://github.com/anthropics/claude-code) at
  `015170d3fd84fb57ef4685a64b673fadd0690dc1` and the
  [Claude Code documentation](https://docs.anthropic.com/en/docs/claude-code)
  were checked 2026-07-19. The repository does not publish the CLI persistence
  implementation or an authoritative transcript schema. As independent
  corroboration, clone `https://github.com/getagentseal/codeburn.git` at
  `3472885629c41725b40c19c0780ecce148b067bf` and inspect its
  [Claude format notes](https://github.com/getagentseal/codeburn/blob/3472885629c41725b40c19c0780ecce148b067bf/docs/providers/claude.md)
  and
  [parser](https://github.com/getagentseal/codeburn/blob/3472885629c41725b40c19c0780ecce148b067bf/src/providers/claude.ts);
  these are consumer observations, not Anthropic authority.

- **Tool-result failures (2026-09-28):** Anthropic's
  [tool-result documentation](https://platform.claude.com/docs/en/agents-and-tools/tool-use/handle-tool-calls)
  defines `is_error: true` for failed tool results. This documents the API
  field, not the CLI's persistence schema. Local transcript inspection also
  found this field on persisted tool results. Agentsview retains it as an
  `errored` result event during full parsing and incremental result pairing;
  an absent or false flag does not invent a success status. Data version 116
  reparses stored sources to recover the previously discarded status. Late
  result events inherit the call's resolved subagent session ID when they do
  not carry an explicit one, matching full imports. Reverified with full and
  incremental Claude imports into separate temporary archives, including a
  repeated result whose child identity arrives later. Deduplication fills
  missing event links without replacing existing explicit links.

- **Empty search replies (2026-09-28):** The contributor to
  [PR #1859](https://github.com/kenn-io/agentsview/pull/1859) reported `Grep`
  results containing `No matches found` or `No files found`, and `Glob`
  results containing `No files found`. The extractor recognizes these exact
  bodies after trimming whitespace. These are contributor-reported corpus
  observations, not a documented producer contract; a bounded local corpus
  check did not independently reproduce those replies. The completed-empty
  rule above is separate analyzer policy.

- **Persisted tool output cleanup (2026-10-14):** The
  [`.claude` directory documentation](https://code.claude.com/docs/en/claude-directory#cleaned-up-automatically),
  section "Cleaned up automatically", checked 2026-10-14, lists
  `projects/<project>/<session>/tool-results/` among the paths Claude Code
  deletes once they are older than `cleanupPeriodDays` (30 days by default),
  beside the session transcript itself. The cutoff applies to each file's own
  age, so a transcript that is still being written can outlive the side files
  its placeholders name. Evidence for the cleanup is `documentation`; the page
  does not describe the placeholder text. Agentsview marks a tool_result only
  when it genuinely tried and failed to resolve a `persistedOutputPath` side
  file, never from the placeholder text's own shape
  (`parser.ParsedToolResult.PersistedOutputUnresolved`,
  `TestParseClaudeSession_PersistedOutputUnresolvedOnlyOnUnresolvedOccurrence`).
  Claude fingerprints hash only the transcript, so a deleted side file shows
  only on a full parse; `ingest.ReconcileProviderHistory` then restores the
  archived result instead of storing the placeholder over it, for both Claude
  Code and iCodeMate CLI.

- **Usage and cost:** Assistant messages persist input, output, cache-creation,
  and cache-read tokens. Model IDs are present. No authoritative persisted USD
  cost field is consumed; Agentsview prices the tokens from its catalog.
  Claude Code also persists Anthropic's nested cache-write TTL breakdown
  verbatim: `message.usage.cache_creation` carries `ephemeral_1h_input_tokens`
  and `ephemeral_5m_input_tokens`, whose sum matches the flat
  `cache_creation_input_tokens` counter. Verified 2026-08-25 against Claude
  Code 2.1.231 transcripts with 1h prompt caching:
  `claude -p --output-format json` `total_cost_usd` matches hand math only
  when the `ephemeral_1h_input_tokens` subset bills at the catalog's 1h
  cache-write rate (2x input), so Agentsview prices that subset at
  `cache_creation_input_token_cost_above_1hr` and the remainder at the 5m
  rate. The flat counter stays authoritative: the nested subset is clamped to
  it, and an absent or malformed breakdown falls back to the 5m rate for the
  whole write total (issue #1452).

- **Session cost total (`cost-state`, checked 2026-11-11):** Claude Code appends
  `cost-state` records with `totalCostUSD`, `hasUnknownModelCost`, and
  per-model `modelUsage` (`inputTokens`, `outputTokens`, `thinkingTokens`,
  `cacheReadInputTokens`, `cacheCreationInputTokens`, `webSearchRequests`,
  `costUSD`). No public producer source exists; this is observed evidence from
  1,480 records in 917 local Claude Code 2.1 transcripts. The records are
  cumulative snapshots: every record in a file shares one `startTime`, and no
  total decreases, so the last record is the file's total. Subagent
  transcripts never carry one. The total includes subagent calls: across 81
  sessions with subagents, transcript output was 49% of `outputTokens` for the
  parent file alone and 103.5% with its subagent files, while 817 sessions
  without subagents matched within 1-3%. It also includes side calls that are
  never written to the transcript: 130 of the 131 sessions whose transcript
  output is more than 10% below the total have an `ai-title` record, and
  titled sessions run a median of 31 output and 1,520 input tokens above their
  transcripts while untitled ones match. Agentsview keeps the last record with
  usage as the session total, with subagent scope `included`, in
  `session_usage_totals` (data version 177). It is never added to usage or cost;
  `session usage` shows it as `session_total` and an `Agent total:` line. An
  appended record with usage makes the incremental parser fall back to a full
  parse.

- **Server tool use (web search):** Anthropic bills server-side web search at
  $10 per 1,000 requests on top of tokens and reports the count in
  `message.usage.server_tool_use.web_search_requests`, which Claude Code
  persists verbatim inside the stored usage object. Verified 2026-07-30
  against two local web-search sessions: when the search is driven by the
  **CLI's** `WebSearch` tool, every assistant record carries
  `server_tool_use: {"web_search_requests": 0, "web_fetch_requests": 0}` — the
  search itself runs in an out-of-band side call that is **not written to the
  transcript at all**. The only surviving evidence is the tool-result record's
  `toolUseResult` object (`{query, results, durationSeconds, searchCount}`),
  whose `searchCount` matched the wire-billed `web_search_requests` (1 == 1)
  in both sessions. Agentsview therefore credits the assistant message that
  issued the `WebSearch` `tool_use` with its linked result's `searchCount`,
  and uses the message's own counter instead whenever that counter is nonzero
  (which is what sessions driving the API directly report), so a search is
  never counted twice. **Known undercount:** the side call's own token usage —
  tens of thousands of input tokens on `claude-haiku-4-5` per search — is not
  persisted anywhere in the transcript and is not recoverable, so it is
  neither recorded nor estimated. `web_fetch_requests` is recorded when
  present but is not priced. Data version 82 reparses existing Claude archives
  so persisted side-call counts receive the flat fee.

- **Subagent attribution:** Task-tool subagents are written to their own
  transcripts under `<project>/<parent-session-id>/subagents/`, named
  `agent-<id>.jsonl` (nested one more level under `workflows/<workflow-id>/`
  for workflow tools) with an `agent-<id>.meta.json` sidecar. Every record in
  those files carries `isSidechain: true` and the **parent's** `sessionId`,
  and assistant records carry the same full per-message `usage` object as a
  root transcript, so subagent spend is real billed spend that the parent's
  own file does not record. Agentsview ingests each file as its own session
  (id = filename stem) linked to the parent with
  `relationship_type = 'subagent'`, and attributes it to the parent at
  presentation time only — `session usage` and `?subagents=true` combine them,
  while daily and activity aggregates keep counting the child sessions
  directly. Verified 2026-11-29 against 1,661 local Claude Code subagent
  sidecars (Claude Code 2.1.332): subagent `.jsonl` files omit `custom-title`
  and `ai-title` records, while each sibling `agent-<id>.meta.json` carries a
  short `description` string (the parent `Agent` tool call's `description`
  argument, up to 59 bytes observed). When a Claude subagent transcript has no
  title of its own, AgentsView reads `description` from the sibling
  `.meta.json` into `session_name`, includes the sidecar in raw capture,
  watch/changed-path classification, stat-hash freshness, and S3 sidecar
  hydration, and reparses Claude sources in place at data version 196. Fork
  branches created inside a subagent subtree remain delegated usage and are
  included in that presentation-time total; root-level forks are still
  traversed only to discover nested subagents. Verified 2026-07-30 against
  wire-captured billing for three local Claude Code sessions: parents with
  subagents under-reported cost by 45-77% before the presentation-time rollup.
  Reverified 2026-07-30 with Claude Code 2.1.220: a streaming tool turn can
  persist several assistant records with one `(message.id, requestId)` pair
  while `usage.output_tokens` grows from an early partial count to the final
  billed count (observed examples included `5` then `631` and `6` then `798`).
  Usage reporting therefore keeps the greatest output-token snapshot for each
  message/request identity across the included sessions, attributes it to the
  earliest transcript, and then applies cross-session replay deduplication.
  Reverified 2026-11-09 against local transcripts written by Claude Code
  2.1.300 through 2.1.319 and
  [#2917](https://github.com/kenn-io/agentsview/issues/2917): records written
  through the Claude Agent SDK (`entrypoint: "sdk-ts"`) and other embedding
  hosts omit `requestId`, and a `tool_result` record can separate assistant
  records of one `message.id`, so the parser cannot coalesce them. No
  `message.id` appeared with more than one `requestId`. The `message.id` alone
  therefore identifies the response; `requestId` joins the identity only when
  the transcript records it. Session-owned dimensions and display metadata
  also come from that earliest transcript. Numeric-string token values remain
  accepted as compatibility input and are normalized before snapshot
  comparison on every backend. The SQLite and PostgreSQL read the exact
  top-level token path and nested server-tool path even in supported malformed
  legacy JSON. Reverified 2026-08-06 with end-truncated objects containing
  earlier nested decoy keys; PostgreSQL and its Cockroach-compatible helper
  repair the truncated object before extracting the requested path, while
  irreparable input contributes no counter rather than an ambiguously scoped
  value. Equal snapshots are selected deterministically by timestamp, session
  id, and message ordinal; equivalent RFC3339 spellings use the semantic
  tie-breakers rather than raw timestamp text. Reverified 2026-08-04 against
  the cross-backend stored-usage fixtures. Replaying the three captured sessions
  after this correction matched all transcript-visible output; each full-wire
  total remained 15 output tokens higher because Claude Code's separate
  session-title request is not persisted. Reverified 2026-08-06 that
  session-summary export loads matching snapshots across excluded sessions and
  pagination before applying the same snapshot, attribution, web-search, and
  generic deduplication rules. These accounting semantics are exposed by
  usage, activity, and session-summary schema version 5 and reporting schema
  version 2; reporting version 1 retains its frozen first-seen, token-only
  semantics. Reverified 2026-08-22 that activity buckets carry the selected
  Claude input-token snapshots identically across SQLite and PostgreSQL.

- **Agentsview:** `internal/parser/claude/claude.go` and
  `internal/parser/claude/claude_provider.go`; local observations and fixtures
  are the implementation evidence for fields not documented upstream.
  Reverified 2026-07-22 against local CLI transcripts: `type=attachment`
  records with `attachment.type=queued_command` are written mid-stream, in
  file order between consecutive `assistant` records that share one
  `message.id`, so a queued command can fall inside a streaming run that
  straddles an incremental sync boundary. Reverified 2026-12-17 against local
  transcripts: pasted images are `type=image` blocks with `source.type=base64`
  and `source.data` in `message.content`. A queued prompt with a pasted image
  uses the same content blocks in the `attachment.prompt` array. Reverified
  2026-07-23 against the transcript shape reported in
  [#1238](https://github.com/kenn-io/agentsview/issues/1238): Claude Code for
  VS Code writes standalone `user` records wrapped in `ide_opened_file` or
  `ide_selection` tags for editor context rather than operator prompts.
  Reverified 2026-07-24 against local CLI transcripts: current transcripts
  carry two top-level launch/prompt-provenance keys that the parser now
  captures — `sessionKind` (session-level, e.g. `"bg"`; present on
  background/headless sessions and absent on interactive ones) and
  `promptSource` (per user turn, e.g. `"typed"`, `"queued"`, `"system"`,
  `"sdk"`). Neither key is documented upstream or covered by the codeburn
  notes; the evidence remains local observation under `no-public-source`.
  Claude Code 2.1.341 and 2.1.345 write `planContent` when a user accepts a
  plan and clears context (local transcripts, `no-public-source`). The parser
  records `source_subtype` `accepted_plan`; built-in automation patterns are
  skipped, and user rules apply. Reverified 2026-07-31 against the transcript
  shape reported in [#1265](https://github.com/kenn-io/agentsview/pull/1265):
  the extension can also prepend one `ide_opened_file`/`ide_selection` wrapper
  directly onto a real operator prompt inside a single `user` record (envelope
  first, prompt text after the closing tag, one shared `uuid` for the whole
  record); the parser splits these into a hidden system-metadata message plus
  the visible prompt. Reverified 2026-08-09 against controlled
  `--resume <session> --fork-session` reproductions and inspection of the
  Claude Code 2.1.226 bundle
  ([#1370](https://github.com/kenn-io/agentsview/issues/1370)): the background
  handoff (left-arrow picker, Ctrl+B, `/background`) spawns
  `claude --resume <transcript> --fork-session` with
  `CLAUDE_CODE_SESSION_KIND=bg`. The forked process re-persists the entire
  prior message chain into a new transcript in the same project directory;
  replayed chain entries are byte-identical to the originals (same `uuid`,
  `parentUuid`, `timestamp`, `requestId`, `message.id`, and usage) except for
  a rewritten `sessionId` and, when spawned by the background launcher, an
  injected `sessionKind:"bg"` on every chain entry. Older Claude Code versions
  write no pointer back to the original session (no Codex-style
  `forked_from_id`) into the new transcript, so
  `internal/parser/claude/claude_lineage.go` establishes lineage from sibling
  content overlap anchored on the asymmetric `bg` stamp. Verified 2026-11-27
  against Claude Code 2.1.332 by forking a transcript with
  `--resume <session> --fork-session`: ahead of the replayed chain, the fork
  writes a uuid-less
  `{"type":"derived-from","v":1,"sessionId":...,"sessions":[...]}` record
  whose entries list inherited links first; the last `via:"fork"` entry,
  `{"id":"<original>","via":"fork"}`, names the original, and launcher
  (`subprocess`) entries can follow it. The parser takes the last `fork` entry
  in a version 1 record before the first chain entry as the parent, unless a
  later `clear` entry started unrelated work, finds its transcript in the
  fork's project directory or another one under the same root, and skips the
  sibling election. A fork whose own entries carry `forkedFrom.sessionId`
  needs none of that: the leading run of marked entries, up to the first
  unmarked entry, is copied history, and the last marker in it names the
  parent when no record does. The trim drops that run, so copied rows reach no
  table, and re-roots the first own entry. A version 1 `subprocess` entry
  whose `started` field names the current session identifies its launcher;
  entries inherited from an earlier session do not. Reverified 2026-08-09 by
  fork-resuming a transcript containing a uuid-less `queued_command`
  attachment: only uuid-bearing chain entries are replayed into the fork;
  uuid-less records (queued commands, queue-operations, ai-title, mode) never
  appear in the replay region, so every uuid-less line in a fork transcript is
  the fork's own. Reverified 2026-08-09 by forking a fully bg-marked transcript
  with a plain non-bg `--fork-session` process: every replayed line in the new
  transcript carries no `sessionKind` — the writer re-stamps the current
  process's kind on each persisted line, overwriting the copied value, so the
  bg marker reflects the forking process and cannot be inherited through
  replayed entries. Evidence remains `no-public-source`. Reverified 2026-09-10
  against local parser fixtures: equal-length replay candidates with the same
  background flag leave lineage unresolved when their complete UUID sets
  differ. Identical sets elect the smallest stem, retaining one copy across
  three background transcripts. An interactive original still wins a tie with
  a background sibling. A background sibling holding any UUID outside the
  fork's replayed leading run, such as another fork of the same original whose
  original transcript is gone, elects by stem like an equal twin: the larger
  stem trims against the smaller, so the shared opening is stored once.
  Reverified 2026-09-11 against the local lineage fixtures: replacing the
  background marker or root UUID in a same-size transcript updates the parsed
  lineage after its file-change timestamp advances, even when its modification
  time is restored. Also reverified 2026-09-11 with same-size sibling rewrites
  that restore mtime: filesystem ctime can also remain unchanged. Cached head
  metadata therefore requires a bounded leading-byte digest check before reusing
  the root UUID or background stamp. Full parsing retains the verified parent
  and trims only the replayed prefix; no provider format changed. Reverified
  2026-08-16 with Claude Code 2.1.233 using a controlled
  `claude -p --session-id <uuid>` probe under an isolated `CLAUDE_CONFIG_DIR`.
  Before the deliberately bounded probe was terminated during its API retry,
  Claude had created the exact UUID transcript under
  `projects/<sanitized-cwd>/`. A working directory containing spaces, `.`,
  `_`, `@`, and separators confirmed that the producer preserves ASCII
  letters, digits, and `-` and replaces every other character with `-`. The
  transcript existed before process exit, so an interrupted wrapper can retain
  exact recovery evidence. One-shot capture copies the exact root and bounded
  subagent tree after an unchanged-file interval, requires every persisted
  child reference to have a captured transcript, and includes every captured
  subagent file even when interruption prevented its link record from being
  flushed. Parser termination remains separate assurance; an interrupted
  transcript can still contain usable token records. Because an unparseable
  middle record may hide usage, one-shot capture marks assurance partial when
  any included session reports parser-malformed lines. One-shot correlation
  reserves the provider root, encoded working directory, and explicit UUID
  across processes until finalization ends. The final usage read keeps SQLite
  ordering, snapshot selection, deduplication, pricing, and token projection
  under the same bounded finalization context. Reverified 2026-08-20 that a
  child-start failure is persisted as a terminal capture state: later
  `capture report` retries do not discover or attribute a matching transcript
  for an execution that never started. Reverified 2026-08-21 that recovery
  refuses to seal when the wrapper did not durably record execution
  completion, even if the transcript is temporarily quiescent and receives
  more usage later. Reverified 2026-08-21 that exact token projection compares
  canonical output and context coverage separately for every included session,
  while crediting a deduplicated snapshot to each source session that
  contained its equivalent row. It also requires the materialized breakdown
  length to match its recorded count. A larger context row from another
  session therefore cannot hide missing delegated input or cache usage.
  Reverified 2026-08-22 that an incomplete category breakdown, malformed
  included transcript, or unfinished included session withholds computed or
  mixed cost; provider-reported cost remains authoritative. Reverified
  2026-08-27 that raw-capture membership mirrors persisted tool output
  resolution: it includes regular files at any depth in the session's
  `tool-results/` directory and, for subagents, the enclosing parent session's
  `tool-results/` directory. These immutable companions are captured with the
  appendable transcript so a reconstructed tree preserves the parser's
  physical inputs. Reverified 2026-09-16 against the persisted-output reader
  and `TestClaudePersistedToolResultUTF8`: the 16 MiB display cap backs up to
  a UTF-8 boundary before appending its truncation notice. This is an
  Agentsview limit, not a producer-format limit. The shared first-message
  preview helper retains its rune-count limit, whitespace trimming, and
  trailing `...`, as covered by `TestTruncateRespectsRuneBoundaries`. Reverified
  2026-09-10 that hosted tool parsing derives skill names from recorded paths
  without consulting worker-local `SKILL.md` frontmatter or the local parse
  cache; local parsing retains frontmatter lookup.
  `TestHostedSkillInferenceKeepsNamesLexical` covers this boundary. Reverified
  2026-08-22 against local sessions launched from repository-local
  `REPO/.claude/worktrees/<generated-name>` worktrees: the transcript retains
  the generated worktree path after that checkout is deleted, so Agentsview
  recognizes the anchored layout and attributes it to `REPO`. Evidence remains
  `no-public-source`.

    The launcher replaces the fork source as the parent, so a launched fork keeps
    its source in `forked_from_session_id`. Reverified 2026-12-10 with Claude
    Code 2.1.345: a launched fork records its `fork` entry before its
    `subprocess` entry, and a fresh process that the fork launches records only
    its own `subprocess` entry.

- **PowerShell tool (checked 2026-12-23):** The first-party
  [tools reference](https://code.claude.com/docs/en/tools-reference#powershell-tool)
  names the tool `PowerShell` and gives it the same input fields as `Bash`,
  with the command in `command`. Agentsview puts it in the `Bash` category. No
  `PowerShell` call was found in local Linux transcripts under 30 MB, so no
  recorded call was checked.

- **`absolute_path` on `Read` (checked 2026-12-23):** No evidence was found that
  Claude Code writes this key: no local `Read` call in transcripts under 30 MB
  has it as its first input key. Agentsview accepts it because all providers
  share one path lookup; the evidence for it is in the `gemini`, `qwen`, and
  `iflow` entries.

## OpenClaude (`openclaude`)

- **Format:** OpenClaude JSONL with Claude-compatible message content and usage
  objects.

- **Evidence:** `source`.

- **Upstream:** Clone `https://github.com/Gitlawb/openclaude.git` at
  `1ddb7d68399a2cd5028d4c5f487676f941879eae`. The pinned
  [session JSONL writer](https://github.com/Gitlawb/openclaude/blob/1ddb7d68399a2cd5028d4c5f487676f941879eae/src/utils/sessionStorage.ts)
  records the session. The
  [project-directory resolver](https://github.com/Gitlawb/openclaude/blob/1ddb7d68399a2cd5028d4c5f487676f941879eae/src/utils/envUtils.ts)
  maps its project directory. The
  [assistant message type](https://github.com/Gitlawb/openclaude/blob/1ddb7d68399a2cd5028d4c5f487676f941879eae/src/types/message.ts)
  defines assistant content.

- **Usage and cost:** Claude-style input, output, cache-creation, and cache-read
  tokens are persisted in each assistant message's API usage object. The
  [API client](https://github.com/Gitlawb/openclaude/blob/1ddb7d68399a2cd5028d4c5f487676f941879eae/src/services/api/claude.ts#L3266)
  preserves `usage.speed` for fast mode billing. Agentsview derives money
  from its pricing catalog; no provider-reported cost is consumed.

- **Agentsview:** `internal/parser/openclaude/openclaude.go` plus the shared
  Claude parsing code in `internal/parser/claude/claude.go`; the producer
  writes the same project-scoped JSONL family that the parser consumes.

- **Project-directory layout reverified 2026-07-23:** the pinned session writer
  creates project directories itself with `mkdir(recursive: true)` under
  `<config home>/projects/<sanitized cwd>` and never creates symlinks.
  Symlinked project directories are therefore a user-side arrangement, and
  streaming discovery follows them only to match the legacy `Discover` walk
  (`isDirOrSymlink`), not because the producer emits them.

- **PowerShell tool (checked 2026-12-23 at the pinned commit):**
  [toolName.ts](https://github.com/Gitlawb/openclaude/blob/1ddb7d68399a2cd5028d4c5f487676f941879eae/src/tools/PowerShellTool/toolName.ts)
  names the tool `PowerShell`. No recorded call was checked.

## Cowork (`cowork`)

- **Format:** A workspace metadata JSON file plus nested Claude-compatible
  project and subagent JSONL transcripts.

- **Evidence:** `no-public-source`.

- **Upstream:** Anthropic's moving
  [Cowork documentation](https://support.anthropic.com/en/collections/14464166-cowork)
  and the public Claude Code repository were checked 2026-07-19. They
  explain the product but do not publish a Cowork disk schema, so the local
  layout and transcript fields remain implementation evidence.

- **Usage and cost:** Nested assistant records carry Claude-style input, output,
  cache-creation, and cache-read tokens with model IDs. Agentsview
  catalog-prices them; no persisted USD total is consumed.

- **Agentsview:** `internal/parser/cowork/cowork.go`,
  `internal/parser/cowork_paths.go`, and
  `internal/parser/cowork/cowork_provider.go`.

- **Merge into Claude (checked 2026-12-07):** Anthropic merged Cowork into the
  main Claude chat starting
  [2026-09-16](https://claude.com/resources/articles/cowork-is-now-claude). On
  macOS with Claude Desktop 18.35363.2, two agentic test chats in the merged
  chat both ran in Anthropic's cloud: one with an attached Mac folder (reached
  through a `mcp__remote-devices__device_bash` tool), one without. Neither
  wrote a `local_<uuid>.json`, a transcript under `local-agent-mode-sessions`
  or `claude-code-sessions`, or anything under `~/.claude`. Each became an
  ordinary `claude.ai/chat/<uuid>` conversation, which the
  [Claude.ai export](#claudeai-export-claude-ai) provider imports. This
  provider still reads sessions created before the merge. A Windows
  contributor on [#1324](https://github.com/kenn-io/agentsview/issues/1324)
  reported a second on-disk layout,
  `<org>/<ws>/<8-hex>/.claude/projects/session/<id>.jsonl`, that this provider
  does not read; it was not present on the macOS machine checked.

- **PowerShell tool (checked 2026-12-23):** Whether Cowork writes `PowerShell`
  calls is unverified: no source or recording was checked. It gets the `Bash`
  category through the shared Claude parser.

## Codex (`codex`)

- **Repository instructions:**
  [Codex UserInstructions](https://github.com/openai/codex/blob/eb8a1ed/codex-rs/core/src/context/user_instructions.rs)
  writes `# AGENTS.md instructions`, optionally followed by
  ` for <directory>`, then a block delimited by `<INSTRUCTIONS>` and
  `</INSTRUCTIONS>`. Prompt extraction preserves other headings that start
  with the same words.

- **Rollbacks:** Codex keeps the old turns in the file and writes a
  `thread_rolled_back` event. AgentsView drops the last `num_turns` turns from
  the active conversation. It counts each `agent_message` and each user
  message unless any input text matches
  [context Codex injected](https://github.com/openai/codex/blob/eb8a1ed/codex-rs/core/src/context/contextual_user_message.rs),
  such as a shell command, a hook prompt, or a warning. Like
  [Codex rollback replay](https://github.com/openai/codex/blob/eb8a1ed/codex-rs/core/src/context_manager/history.rs),
  it counts message items even when the corresponding events are missing.

- **Search and shell calls (checked 2026-12-22):** The
  [Codex response item definitions](https://github.com/openai/codex/blob/main/codex-rs/protocol/src/models.rs)
  put web searches in `web_search_call.action` (`query`, `queries`, or a
  page URL and optional pattern), shell arguments in
  `local_shell_call.action.command` (an array), and tool searches in
  `tool_search_call.arguments`. The parser prefers `call_id` to `id` and keeps
  only the command from a shell action, which can also carry environment
  variables.

- **Shell commands and review results (checked 2026-12-22):** Codex writes both
  as `user` messages, as reported in
  [#4335](https://github.com/kenn-io/agentsview/issues/4335). A `!` command
  produces one
  [`<user_shell_command>`](https://github.com/openai/codex/blob/d6c6f22530c73876f73165ad3d03c29418d6977e/codex-rs/core/src/context/user_shell_command.rs)
  record that holds the command, exit code, duration, and output. When a
  `/review` ends,
  [`exit_review_mode`](https://github.com/openai/codex/blob/d6c6f22530c73876f73165ad3d03c29418d6977e/codex-rs/core/src/tasks/review.rs#L207)
  writes a
  [`<user_action>`](https://github.com/openai/codex/blob/d6c6f22530c73876f73165ad3d03c29418d6977e/codex-rs/prompts/templates/review/exit_success.xml)
  record with the findings, then an assistant message with the review text.
  An interrupted review writes the same pair with a fixed notice. Agentsview
  splits a complete shell record in two: the command, stored as `!<command>`,
  counts as a prompt and can be the first message, and the full record follows
  as a searchable tool row with `source_subtype` `tool_result`, which does not
  count. It keeps a complete `<user_action>` record as a hidden system row
  outside prompt counts and first messages. A message that only quotes an
  opening tag stays a prompt. Shapes come from the producer source and
  synthetic fixtures; no local rollout with either record was found. TraeX,
  Augure Code, and Open Interpreter share the parser. Data version 249
  reparses their sources in place (`TestTypedPrompt`, `TestQuotedShellMarkers`).

- **Command exits (checked 2026-12-29):** Local Codex rollouts record a
  `CommandExecution` item in an `event_msg` of type `item_completed`. Its
  `id`, `command` array and numeric `exit_code` describe one command. A
  command inside an `exec` script has its own ID and can fail even when the
  script succeeds. AgentsView counts each nonzero exit once per ID and
  preserves the output of a matching direct call. The synthetic rollouts in
  `data-version-corpus/codex/2026/12/28` cover both cases. Data version 292
  reparses affected Codex-format sessions.

- **Completed patch events (checked 2026-12-13):** Codex records completed
  `FileChange` items with an ID, status, and a path-keyed change map; legacy
  `patch_apply_end` events carry the call ID, success, and the same map. The
  [item definition](https://github.com/openai/codex/blob/52c2762786b45d64fad34cde2c0611208e4af008/codex-rs/protocol/src/items.rs)
  and
  [event definition](https://github.com/openai/codex/blob/52c2762786b45d64fad34cde2c0611208e4af008/codex-rs/protocol/src/protocol.rs)
  describe their fields and statuses. Data version 227 reparses affected
  sessions.

- **Code-mode tool paths (checked 2026-12-08):** Local Codex code-mode rollouts
  record `exec` `custom_tool_call` inputs as JavaScript scripts calling
  `tools.exec_command({...})`, `tools.apply_patch(...)`, and
  `tools.view_image({...})`, including literal `const` bindings passed to
  those calls. Reporting sync extracts literal `workdir`/`cwd`, file-path, and
  `apply_patch` file headers from those structured `tools.*` arguments without
  inspecting `cmd`/`command` shell text. Data version 213 reparses Codex
  sources in place.

- **Native resume materialization (checked 2026-11-12 at
  `6b9826e3aa83b1a5947db50f4332cb9c65f1b340`):** The
  [resolver](https://github.com/openai/codex/blob/6b9826e3aa83b1a5947db50f4332cb9c65f1b340/codex-rs/thread-store/src/local/thread_rollout_resolver.rs)
  selects native rollout paths, including paths already known to a running
  writer or the state database. The
  [lineage reader](https://github.com/openai/codex/blob/6b9826e3aa83b1a5947db50f4332cb9c65f1b340/codex-rs/thread-store/src/local/rollout_lineage.rs)
  follows `history_base` across rollout IDs and checks cutoff bounds. The
  [rollout list](https://github.com/openai/codex/blob/6b9826e3aa83b1a5947db50f4332cb9c65f1b340/codex-rs/rollout/src/list.rs)
  supplies the dated filename layout, selects the newest thread rollout by
  timestamp and ID, and searches live before archived rollouts. Its filesystem
  traversal follows an explicitly linked native root, but skips linked
  descendant directories and files. The
  [compression reader](https://github.com/openai/codex/blob/6b9826e3aa83b1a5947db50f4332cb9c65f1b340/codex-rs/rollout/src/compression.rs)
  chooses a plain file before its compressed sibling. The
  [prefix reader](https://github.com/openai/codex/blob/6b9826e3aa83b1a5947db50f4332cb9c65f1b340/codex-rs/rollout/src/seekable_reader.rs)
  checks the cutoff against decoded bytes. Materialization preserves the
  original bytes and installs the newest available page and its ancestors
  without modifying Codex state or launching Codex. The pinned
  [CLI resume arguments](https://github.com/openai/codex/blob/6b9826e3aa83b1a5947db50f4332cb9c65f1b340/codex-rs/cli/src/cli_main.rs#L348-L370)
  and
  [resume test](https://github.com/openai/codex/blob/6b9826e3aa83b1a5947db50f4332cb9c65f1b340/codex-rs/cli/src/cli_main.rs#L4222-L4261)
  establish the session ID and `-C` checkout arguments.

- **Imported Claude Code sessions (rechecked 2026-12-05 at
  `c0d47262f33fdb866e2012baad52cf6584e37c03`):** Codex imports sessions from
  other agents as native rollouts. For a Claude Code transcript, the pinned
  [record reader](https://github.com/openai/codex/blob/c0d47262f33fdb866e2012baad52cf6584e37c03/codex-rs/external-agent-migration/src/sessions/records_cla.rs)
  keeps each `user` and `assistant` record that is not `isMeta` or
  `isSidechain`. The
  [exporter](https://github.com/openai/codex/blob/c0d47262f33fdb866e2012baad52cf6584e37c03/codex-rs/external-agent-migration/src/sessions/export.rs)
  writes that record's text unchanged as a `message` response item with one
  `input_text` or `output_text` block. It also writes a `user_message` or
  `agent_message` event with the same text, and numbers the turns
  `external-import-turn-N`. Codex removes leading control wrappers such as
  `<command-name>`, `<local-command-stdout>`, and `<system-reminder>` only
  when it derives the thread title
  ([title.rs](https://github.com/openai/codex/blob/c0d47262f33fdb866e2012baad52cf6584e37c03/codex-rs/external-agent-migration/src/sessions/title.rs));
  the rollout keeps them. An imported session can therefore open with a
  Claude Code slash-command envelope and that command's
  `<local-command-stdout>` record as ordinary Codex user messages. Claude Code
  has no public producer source; these are the shapes the Claude parser
  already reads. AgentsView keeps these messages in the transcript as written,
  and they still count as user messages. AgentsView removes Codex's ten
  leading
  [control wrappers](https://github.com/openai/codex/blob/10a8d4ff/codex-rs/external-agent-migration/src/sessions/title.rs)
  from imported titles, including when a prompt follows in the same message.
  Imported Claude continuation records are skipped. Native Codex text,
  including typed slash commands, remains eligible. Cursor version 11 retains
  the active import context across incremental sync and restart. Data version
  210 reparses Codex, TraeX, Augure Code, and Open Interpreter sources in
  place. The corpus uses synthetic text. `TestCodexPreviewText`,
  `TestParseCodexSession_SlashCommandEnvelopes`, and
  `TestCodexForkReviewPreviewSkipsSlashCommand` cover this behavior.

- Codex writes a separate rolling `logs_2.sqlite` store. The installed Codex CLI
  bundle contains the `core/src/responses_retry.rs` tracing event metadata;
  the live SQLite `logs` schema provides `id`, `ts`, `ts_nanos`, `thread_id`,
  `level`, `target` and `feedback_log_body`. For the `WARN` retry event
  described in [#3656](https://github.com/kenn-io/agentsview/issues/3656), the
  codex-cli 0.173.0 binary declares the event at `responses_retry.rs:188` with
  fields `retries`, `max_retries` and `sampling_error`; the wait appears only
  in the message, `retrying sampling request (N/M in <Duration Debug>)...`, so
  the body reads
  `...(1/5 in 183ms)... retries=1 max_retries=5 sampling_error=...`. The
  owning thread comes from the SQLite column and the turn, when present, comes
  from the tracing span. This input is not part of the rollout parser or its
  data-version digest, and adding it needed no data version. See
  `TestReadCodexRetryLogWAL` for the synthetic replay fixture.

- **Launched runs (rechecked 2026-11-30):** The pinned
  [exec event schema](https://github.com/openai/codex/blob/87b7bdbf2efb9cb6fb15d821ef535061012c0138/codex-rs/exec/src/exec_events.rs)
  defines `thread.started` and its `thread_id`, and the
  [human-output processor](https://github.com/openai/codex/blob/87b7bdbf2efb9cb6fb15d821ef535061012c0138/codex-rs/exec/src/event_processor_with_human_output.rs)
  prints the session ID in the startup summary. The parser reads either only
  from the shell call that started the run; the `data-version-corpus/codex`
  rollout `88888888-…` covers an `exec_command` result.

- **Reasoning, compaction, and usage repeats (checked 2026-11-11 at
  `87b7bdbf2efb9cb6fb15d821ef535061012c0138`):** The pinned
  [response schema](https://github.com/openai/codex/blob/87b7bdbf2efb9cb6fb15d821ef535061012c0138/codex-rs/protocol/src/models.rs)
  defines `reasoning` items with a `summary` array of `summary_text` parts,
  an optional `content` array of `reasoning_text` or `text` parts, and
  `encrypted_content`. The
  [rollout policy](https://github.com/openai/codex/blob/87b7bdbf2efb9cb6fb15d821ef535061012c0138/codex-rs/rollout/src/policy.rs)
  persists reasoning items and top-level `compacted` records. A
  [`compacted` record](https://github.com/openai/codex/blob/87b7bdbf2efb9cb6fb15d821ef535061012c0138/codex-rs/history/src/rollout_payload.rs)
  carries `message` and `replacement_history`. Local compaction stores its
  summary in `message`
  ([compact.rs](https://github.com/openai/codex/blob/87b7bdbf2efb9cb6fb15d821ef535061012c0138/codex-rs/core/src/compact.rs)),
  and remote compaction leaves it empty. A read-only scan of 17,779 local
  rollouts found 230,292 reasoning items: 27,822 had summary text, none had
  raw `content`, and the rest were encrypted only. It also found 177
  `compacted` records, 160 with a summary. Local compaction writes the summary
  model's reply as an ordinary assistant message, followed by its
  `token_count`, before the `compacted` record. Agentsview stores readable
  reasoning as an assistant thinking row: summary text first, raw content only
  when there is no summary, and no row for encrypted-only reasoning. Each
  `compacted` record becomes a system compact-boundary row whose content is
  `message`. When remote compaction leaves it empty, the row has no content,
  because the transcript divider already labels every compaction.
  `replacement_history` is not replayed. Usage attachment skips boundary rows.
  A reasoning row takes usage only while it is the newest assistant row of the
  turn, so the message or call that follows it in the same response keeps that
  response's usage. In the scan, 9 `token_count` events from responses that
  produced only reasoning used to be dropped and now count, and 57 move from
  an older assistant message to their own response. Native
  `token_usage_record` rows carry `response_id`, per-response `usage`, and
  running turn and thread totals
  ([protocol.rs](https://github.com/openai/codex/blob/87b7bdbf2efb9cb6fb15d821ef535061012c0138/codex-rs/protocol/src/protocol.rs)).
  Many have a matching `token_count` (291,310 records against 292,444
  `token_count` events with usage in a second scan of the same corpus).
  Repeated `token_count` events are now recognized by their whole `info`
  object, including the cumulative `total_token_usage`, so two calls with
  equal per-call counts both count. The scan suppressed the same 753 repeats
  under both keys. Usage that still finds no row stays unattached. Data
  version 174 reparses Codex, TraeX, Augure Code, Open Interpreter, and Codex
  Cloud sources in place, and the parser checkpoint moves to version 6, so a
  stored cursor makes the next append a full parse. Covered by
  `TestCodexReasoningKeptAsThinking`, `TestCodexReasoningUsageAttachment`,
  `TestCodexCompactedRecordBecomesBoundary`,
  `TestCodexTokenCountDedupUsesCumulativeTotal`,
  `TestCodexFidelityUsageReachesCost`,
  `TestCodexFidelityAppendMatchesFullParse`, and
  `TestCodexTranscriptFidelityUpgradeReparsesInPlace`.

- **Unmirrored usage records (rechecked 2026-12-06 at
  `57a86aa4a619b4df16421777106c529f88d16776`):** The parser counts
  `token_usage_record` and skips the next `token_count` in the same turn when
  its per-response counters match and its cumulative total fits the records
  counted since the previous `token_count` (growth at most the sum of counted
  records since that `token_count`). Before the first `token_count` in a file
  (such as a fresh session, fork, or revert page), the record's
  `thread_token_usage.total_tokens` bounds the mirror
  (`total_token_usage <= thread_token_usage`). A larger total means a separate
  response, so both count. The parser does not seed the mirror baseline from
  `history_base` ancestors, so on a revert page or referenced fork that starts
  after a compaction, a separate count-only response whose counters equal an
  unmirrored record's before the page's first `token_count` counts once.
  Checking the `token_count` delta first keeps matching mirrors after
  foreground remote compaction, where
  [compact_remote_v2.rs](https://github.com/openai/codex/blob/57a86aa4a619b4df16421777106c529f88d16776/codex-rs/core/src/compact_remote_v2.rs#L534-L543)
  calls `record_observed_response_completed` (advancing
  `thread_token_usage`) without calling `update_token_usage_info`, and
  [recompute_token_usage](https://github.com/openai/codex/blob/57a86aa4a619b4df16421777106c529f88d16776/codex-rs/core/src/session/mod.rs#L6364-L6407)
  later emits a zero-counter `token_count` with the unchanged cumulative
  total; it also handles resumed legacy sessions whose `thread_token_usage`
  starts at zero behind `total_token_usage`
  ([session.rs](https://github.com/openai/codex/blob/57a86aa4a619b4df16421777106c529f88d16776/codex-rs/core/src/state/session.rs#L279-L285)).
  With neither total, matching counters are a mirror. The parser skips an
  unchanged `token_count` repeat and leaves a pending record in place.
  Repeated records use the counters and `response_id` when present, so
  distinct responses with equal counters can still count. The parser stores
  `reasoning_output_tokens` separately. `output_tokens` already includes those
  tokens, so billing counts them once. A `compacted` record removes an
  unmirrored compaction record's tokens from the pending `token_count` delta
  budget so missing `recompute_token_usage` snapshots cannot inflate mirror
  limits, and suppressed fork-replay usage records, `compacted` lines, and
  `token_count` events seed the cumulative baseline for the child's first turn
  without affecting dedup keys. Checkpoint version 10 retains this state
  across appends. Data version 201 reparses Codex, TraeX, Augure Code, and
  Open Interpreter. Data version 209 reparses Codex-family sessions whose
  transcripts contain `token_usage_record` in place.
  `TestCodexTokenUsageRecordAndMirror`,
  `TestCodexRecordMirrorUsesRecordThreadTotal`,
  `TestCodexRecordMirrorAfterCompactionCountsEachResponseOnce`, and
  `TestCodexPostCompactionIncrementalMatchesFullParse` cover these cases.

- **Archived shell argv:** Older Codex shell calls record `command` as an
  argument array, including `bash -lc` scripts. Commit links read these arrays
  as shell words. Data version 170 reparses Codex sources.

- **Code-mode wait output (checked 2026-11-03):** A local rollout records `wait`
  arguments with `cell_id`, `yield_time_ms`, and `max_tokens`. Its
  `function_call_output.output` is an array of `input_text` blocks containing
  completion timing and script output; running polls return plain text.
  Agentsview treats `wait` calls with a non-empty `cell_id` and no `ids` or
  `targets` arguments as code-mode polls and stores their output as normal
  tool results. Subagent waits keep their existing `status` handling,
  including empty timeout statuses. They add no result event when `status` is
  absent, except when the output is plain text. Synthetic coverage in
  `TestParseCodexSession_FunctionCalls` and
  `TestCodexCodeModeWaitOutputUpgradeReparsesInPlace` verifies the result and an
  in-place reparse for Codex at data version 164.

- **Refused agent launches and aborted waits (checked 2026-12-21):** When Codex
  refuses a `spawn_agent` call or aborts a `wait_agent` call,
  `function_call_output.output` can be plain text giving the reason instead of
  a JSON object, as
  [issue #4193](https://github.com/kenn-io/agentsview/issues/4193) reports.
  Agentsview stores plain text from `spawn_agent`, `wait`, and `wait_agent` as
  a normal tool result with no status or agent link. JSON results keep their
  existing handling. Data version 240 reparses Codex, TraeX, Augure Code, and
  Open Interpreter sources in place. The corpus uses synthetic text.
  `TestParseCodexSession_FunctionCalls` covers the stored results, and
  `TestCodexCodeModeWaitOutputUpgradeReparsesInPlace` checks which agents
  version 240 reparses.

- **Code-mode waits (checked 2026-11-03 at
  `b34808060a51e98b8cb3dcf77824703757737cda`):** The pinned
  [wait handler](https://github.com/openai/codex/blob/b34808060a51e98b8cb3dcf77824703757737cda/codex-rs/core/src/tools/code_mode/wait_handler.rs)
  resumes an exec cell using a string `cell_id`. The pinned
  [response schema](https://github.com/openai/codex/blob/b34808060a51e98b8cb3dcf77824703757737cda/codex-rs/protocol/src/models.rs)
  stores function-call arguments as a JSON string. The
  [output formatter](https://github.com/openai/codex/blob/b34808060a51e98b8cb3dcf77824703757737cda/codex-rs/core/src/tools/code_mode/output.rs)
  emits text blocks with script status, wall time, and output. These polls
  stay on the incremental parse path when they bind no agent IDs through `ids`
  or `targets`. Subagent waits still require a full parse, including the empty
  `status` object returned on timeout by the
  [subagent wait handler](https://github.com/openai/codex/blob/b34808060a51e98b8cb3dcf77824703757737cda/codex-rs/core/src/tools/handlers/multi_agents/wait.rs).
  Covered by `TestParseCodexSessionFrom_CodeModeWaitStaysIncremental` and
  `TestParseCodexSessionFrom_WaitOutputRequiresFullParse`. TraeX and Augure
  Code share this parser. Parsed content and cursor encoding are unchanged.

- **Hosted capacity (reverified 2026-11-01):** The pinned
  [message schema](https://github.com/openai/codex/blob/3535c22b43e5d7a67322f6e85b267ef65577c227/codex-rs/protocol/src/models.rs)
  stores text strings in response items; the
  [rollout policy](https://github.com/openai/codex/blob/3535c22b43e5d7a67322f6e85b267ef65577c227/codex-rs/rollout/src/policy.rs)
  persists message items. `TestSandboxCodexOutcomesAboveFormerLimit` scales
  this existing shape synthetically through native capture, materialization
  and the isolated parser, with one large string and many smaller messages. It
  verifies lossless outcomes above the former transport ceiling, not a
  producer size limit or a new provider format.

- **Generated images (checked 2026-10-29 at
  `3535c22b43e5d7a67322f6e85b267ef65577c227`):** The pinned
  [response schema](https://github.com/openai/codex/blob/3535c22b43e5d7a67322f6e85b267ef65577c227/codex-rs/protocol/src/models.rs)
  defines `ImageGenerationCall`, serialized as `image_generation_call` with
  an optional `id`, `status`, an optional `revised_prompt`, and a string
  `result`. The
  [rollout policy](https://github.com/openai/codex/blob/3535c22b43e5d7a67322f6e85b267ef65577c227/codex-rs/rollout/src/policy.rs)
  persists that response item in every history mode, and in legacy mode also
  keeps an `image_generation_end` event that repeats `call_id`, `status`,
  `revised_prompt`, and `result` and adds `saved_path`. A field-shape check of
  local rollouts on 2026-10-29 matched both records; `result` held base64 PNG
  data of about 2.7 MB. Agentsview reads only the response item. It stores the
  item without `result` as the call input and the image as one `input_image`
  block in the call's result, so the storage image policy owns the payload and
  the session viewer shows the image. A `result` that is not strict base64 of
  a PNG, JPEG, WebP, or GIF image stays in the input, and an item with no `id`
  keeps no result. TraeX and Augure Code share this parser. Data version 153
  reparses these providers in place. Covered by
  `TestCodexGeneratedImageStoredAsImageResult` and
  `TestCodexGeneratedImageUpgradeReparsesUnchangedSource`.

- **Service-tier billing (checked 2026-10-27):** Rollouts record the tier in
  `event_msg` / `thread_settings_applied` / `thread_settings.service_tier`
  (observed `default`, `priority`, `ultrafast`), per the pinned
  [snapshot schema](https://github.com/openai/codex/blob/36021e1ad500d328471aae26573d1fa0c872b335/codex-rs/protocol/src/protocol.rs#L2418-L2433).
  Forks append the child's snapshot after replayed history
  ([fork persistence](https://github.com/openai/codex/blob/36021e1ad500d328471aae26573d1fa0c872b335/codex-rs/core/src/session/mod.rs#L1783-L1810)).
  `turn_context` carries no tier. Codex
  [filters unsupported tiers before sending a request](https://github.com/openai/codex/blob/36021e1ad500d328471aae26573d1fa0c872b335/codex-rs/protocol/src/openai_models.rs#L1040-L1044).
  Agentsview estimates Fast when the latest settings record
  `model_provider_id` as `openai` and `service_tier` as `priority`; Codex can
  omit that selected tier from requests for models that do not advertise
  support.

- **Screenshot intake (checked 2026-10-24):** Ordinary sync accepted sanitized
  native JSONL with `encrypted_content` explicitly omitted. The local parser's
  `extractCodexInboundAgentMessage` also accepts plaintext under that field
  and distinguishes opaque Fernet envelopes. Omitting the field therefore
  removes readable agent content as well as opaque values; retain the recipe
  and review that loss when curating a screenshot generation. The corpus
  procedure does not change the parser or claim complete conversation
  retention.

- **Repository attribution (checked 2026-10-28):** The pinned
  [GitInfo schema](https://github.com/openai/codex/blob/6b9826e3aa83b1a5947db50f4332cb9c65f1b340/codex-rs/protocol/src/protocol.rs)
  carries optional `repository_url` and `branch` fields in session metadata.
  A working directory can name a temporary worktree while the recorded URL
  still identifies its repository. The parser retains both values. SQLite
  ingestion now uses the recorded URL to resolve an otherwise unidentified
  checkout's effective project, without probing the source machine's paths.
  `TestCodexRemoteWorktreeProjectSurvivesAppendAndRebuild` exercises sibling,
  nested, managed, and scratch worktrees through import, append, and rebuild.
  This is an archive attribution policy, not a provider format change.

- **Dialogue classification (checked 2026-10-22):** The pinned
  [response schema](https://github.com/openai/codex/blob/c71297b9a9b3f7995445eff8d768837814ac06f8/codex-rs/protocol/src/models.rs#L31-L96)
  distinguishes message text, reasoning and tool operations. The existing
  parser extracts only text blocks from user and assistant messages. It now
  records that result in the shared dialogue field, including intermediate
  assistant updates; tool renderings carry an explicitly empty projection.
  Literal tool and thinking markers in authored text remain unchanged. TraeX
  and Augure Code share this parser. The scoped parser upgrade keeps session
  identities and reparses available sources; retained messages whose source is
  missing keep their prior classification, which may be unknown.

- **Repeated session metadata (checked 2026-10-17 at rust-v0.47.0,
  `c71297b9a9b3f7995445eff8d768837814ac06f8`):** The
  [reader](https://github.com/openai/codex/blob/c71297b9a9b3f7995445eff8d768837814ac06f8/codex-rs/core/src/rollout/recorder.rs#L223-L229)
  uses the first `session_meta` as the canonical conversation identity.
  [Fork initialization](https://github.com/openai/codex/blob/c71297b9a9b3f7995445eff8d768837814ac06f8/codex-rs/core/src/codex.rs#L571-L585)
  persists copied rollout items, including metadata allowed by the
  [persistence policy](https://github.com/openai/codex/blob/c71297b9a9b3f7995445eff8d768837814ac06f8/codex-rs/core/src/rollout/policy.rs#L6-L15).
  Its
  [metadata schema](https://github.com/openai/codex/blob/c71297b9a9b3f7995445eff8d768837814ac06f8/codex-rs/protocol/src/protocol.rs#L971-L980)
  has no `forked_from_id`. AgentsView keeps the first nonempty metadata ID
  and ignores later metadata with a different or empty ID. Same-thread
  metadata can still update the working directory and branch; existing fork
  replay filtering and revert-page identities remain in effect. This
  establishes a producer path for the shape reported in
  [issue #2248](https://github.com/kenn-io/agentsview/issues/2248); the
  particular file's history remains unverified.
  `TestCodexMisfiledPageUpgradeRetainsTranscriptMetadata` verifies that a
  proven page correction preserves transcript metadata during upgrade. For the
  starting folder, AgentsView keeps the `cwd` from the first accepted
  `session_meta`, even when it is empty. The pinned
  [session metadata schema](https://github.com/openai/codex/blob/6b9826e3aa83b1a5947db50f4332cb9c65f1b340/codex-rs/protocol/src/protocol.rs#L3040-L3055)
  includes `cwd`. The
  `internal/parser/testdata/codex/standard_session.jsonl` fixture shows the
  metadata shape, and `TestCodexStartCwdFirstOwnerRecord` covers selection.

- **Ordinary fork lineage (checked 2026-10-27 at
  `6b9826e3aa83b1a5947db50f4332cb9c65f1b340`):** Current Codex
  [session metadata](https://github.com/openai/codex/blob/6b9826e3aa83b1a5947db50f4332cb9c65f1b340/codex-rs/protocol/src/protocol.rs#L3040-L3051)
  carries an optional `forked_from_id` beside the subagent
  `parent_thread_id`. When a thread is forked, the
  [thread manager](https://github.com/openai/codex/blob/6b9826e3aa83b1a5947db50f4332cb9c65f1b340/codex-rs/core/src/thread_manager.rs#L1413-L1419)
  takes the source thread from the history being forked, and
  [thread creation](https://github.com/openai/codex/blob/6b9826e3aa83b1a5947db50f4332cb9c65f1b340/codex-rs/thread-store/src/local/create_thread.rs#L28-L50)
  records it in the new rollout's metadata. AgentsView links a rollout with
  `forked_from_id` to `codex:<forked_from_id>` as a `fork`. A subagent parent
  takes precedence, and revert pages keep their continuation parent. Data
  version 148 reparses Codex, TraeX, and Augure Code sources in place.
  `TestParseCodexSessionForkLineage` and
  `TestCodexOrdinaryForkLinkSurvivesSyncAndUpgrade` cover the link and the
  upgrade, using the shape reported in
  [issue #2468](https://github.com/kenn-io/agentsview/issues/2468). Rechecked
  the pinned fork writer and subagent snapshot path on 2026-11-05: copied
  forks retain their inherited prefix. Synthetic fixtures reproduce frozen
  appends and copied usage after PR #2698. Fork writes now commit replay
  membership and message origins with the transcript. Available messages keep
  updating when the parent is missing. Previously observed parent turns filter
  replay; otherwise sync warns about possible inherited messages and withholds
  unverified token usage. Parent recovery removes confirmed replay and
  restores child usage. `TestRebuildMissingParentRemainsRetryableAcrossRestart`,
  `TestMissingParentForkPreservesShortenedHistoryAcrossReopen`, and
  `TestCodexForkProvenanceFailureRollsBackContent` cover delayed recovery,
  permanently unresolved retries, real database reopen, source truncation,
  retained tool results and usage, staged publication, and atomic rollback.
  `TestMissingParentForkPreservesLegacySourceHistory` also retains history
  stored under the pre-version-40 source identity. Follow-up synthetic
  fixtures in `TestCodexForkReview*` verify content-checked occurrence
  matching, shared TraeX record origins, idless child turns, restored result
  events, category filtering, retained activity bounds and previews, usage
  ownership and ordinals, and provenance after archive policy projection.
  These shortened-source fixtures exercise AgentsView's preservation policy;
  they do not establish that Codex rewrites a rollout in that shape.
  `TestCodexForkRetainsSpawnLinkWithoutOutput` covers the spawn output's link
  metadata without result events.
  `TestCodexForkStagedRetryKeepsPayloadsInScratch` checks the staged retry's
  bounded payload representation, including when the source shrinks below the
  staging threshold. Result-order and summary-participation fixtures cover
  restored prefixes and sanitized empty updates. The accounting fixtures
  exercise independently imported usage accepted by
  `ApplyArtifactImportedSession`; current native Codex rollouts still provide
  message usage rather than these archive event rows.
  `TestCodexForkRetainsSummaryWithoutOutput` covers summary-only archived output
  and blocked length retention with the call present or absent.
  `TestCodexForkArchivedIdlessAfterChildBoundary` and
  `TestCodexForkArchivedPreTurnReplayRecovery` cover saved replay boundaries
  and the resulting transcript and preview.
  `TestCodexForkLegacyDuplicateUsageOwnership` seeds pre-provenance rows
  through the real parser, row preparation, and archive writer. Identical
  parent and child occurrences retain unknown usage until source evidence
  identifies it; complete occurrence sets, distinct timestamps, and current
  usage are controls. `TestCodexForkMessageFreeChildBoundary` distinguishes
  the parser's correct boundary from reconciliation, with named-parent and
  message-bearing controls. `TestCodexForkReorderedArchivedReplay` covers
  child-only then replay-only snapshots.
  `TestCodexForkMessageFreeBoundarySurvivesShortening` preserves that source
  context through a shortened source and archive rebuild.
  `TestCodexForkRestoredOrderKeepsUsage` exercises descending match indices in
  unresolved and resolved writes. `TestCodexForkImportedResultOccurrences`
  reaches nullable raw event metadata through `ApplyArtifactImportedSession`;
  repeated blocked retries retain summary lengths, image projection preserves
  unknown identities, and archived calls without IDs retain output. Native
  digests remain a separate control in `TestCodexForkNativeResultIdentity`.
  `TestCodexForkMatchedMessageKeepsSourceBoundary` covers a matching child
  whose earlier message-free boundary disappears, followed by parent recovery.
  `TestCodexForkMatchedContextSurvivesResolvedRefreshes` retains context-only
  evidence through resolved refreshes before a delayed idless parent page.
  `TestCodexForkReplayCannotClaimIdlessChild` distinguishes identical pre-turn
  or idless parent replay and idless child messages through unresolved
  shortened-source retries; their separate 40- and 5-token fixtures recover
  only the child's five tokens. `TestCodexForkImportedMultiAgentSummaryLength`
  preserves imported participant evidence through blocked retries, an orphan
  archive copy, database reopen, a partial agent update, and parent recovery,
  without changing raw NULL metadata. Reordered, length-only, and
  participation-only artifact replacements clear saved contributor hints
  atomically while preserving other fork provenance.
  `TestCodexForkNativeResultIdentity` also verifies that archive copies retain
  known raw metadata and deduplicate returning source events after a rebuild.
  `TestCodexForkRebuildBeforeProvenanceSchema` covers older archives without
  local fork provenance, orphan preservation, and delayed parent recovery.
  `TestCodexForkIdlessResultSignalsKeepOccurrences` preserves distinct result
  outcomes for calls without provider IDs.
  `TestCodexForkImportedOrdinalUsageSurvivesResolvedShortening` retains a
  message referenced by imported usage after resolved refreshes and source
  shortening. These synthetic archive cases were rechecked on 2026-11-05 in
  both publication paths; they do not describe additional producer fields.

- **Compressed rollouts (checked 2026-10-16, source at commit
  `6b991972c5b539198dcea9bac4fc14e57559c3af`):** A background worker started
  by the Codex app compresses rollouts whose modification time is at least
  seven days old to `rollout-<ts>-<uuid>.jsonl.zst`. Undo pages become
  `rollout-<ts>-<thread>_<rollout>.jsonl.zst`. It writes one zstd frame at
  level 3, removes the plain file, and preserves its modification time and
  permissions
  ([compression.rs](https://github.com/openai/codex/blob/6b991972c5b539198dcea9bac4fc14e57559c3af/codex-rs/rollout/src/compression.rs#L846-L973)).
  Codex prefers the plain file while both forms exist and restores it before
  appending to a compressed thread
  ([materialize_rollout_for_append_blocking](https://github.com/openai/codex/blob/6b991972c5b539198dcea9bac4fc14e57559c3af/codex-rs/rollout/src/compression.rs#L121-L185)).
  Successful restoration removes the compressed file before returning for
  append. Read resolution explicitly checks the plain file before its
  compressed sibling
  ([path_metadata.rs](https://github.com/openai/codex/blob/6b991972c5b539198dcea9bac4fc14e57559c3af/codex-rs/rollout/src/compression/path_metadata.rs#L11-L17)).
  The worker scans `sessions` and `archived_sessions` beneath one
  `codex_home`
  ([worker](https://github.com/openai/codex/blob/6b991972c5b539198dcea9bac4fc14e57559c3af/codex-rs/rollout/src/compression.rs#L492-L503)).
  Compression changes the representation of the existing JSONL bytes. It
  does not copy a session into another configured root or generate an
  independent transcript history. New frames declare the decoded size
  ([encoder](https://github.com/openai/codex/blob/6b991972c5b539198dcea9bac4fc14e57559c3af/codex-rs/rollout/src/compression.rs#L1011-L1018));
  Codex still reads older frames without it
  ([prefix reader](https://github.com/openai/codex/blob/6b991972c5b539198dcea9bac4fc14e57559c3af/codex-rs/rollout/src/seekable_reader.rs#L140-L179)).
  AgentsView treats both names as one session and prefers the plain file,
  including raw-capture audits, watcher events and streaming reconciliation.
  Changed-path batches and S3 imports apply the same duplicate ranking across
  configured roots: dated layouts before flat archives, then plain files, then
  the lexically smaller path. A compressed-only local event checks the known
  rollout filename in the dated and flat layouts across roots, without
  scanning directories by UUID. Because compression removes the plain file
  after AgentsView may have recorded it, reconciliation, watcher events,
  stored-source lookups, fingerprinting and parsing check the selected path's
  other form directly: a plain path follows its `.zst` sibling when only that
  exists, and a compressed path follows a restored plain file. Quick sync
  prefers the newest modification time before applying that ranking.
  Cross-root ranking is AgentsView's import policy; a file suffix alone does
  not establish recency between independently imported stores. Full parses and
  replay-parent reads stream decoded bytes through an `io.Reader` without a
  temporary decompressed copy. Compressed rollouts are parsed in full, without
  resumable checkpoints or decoded-byte offsets. Local scheduling and S3
  imports after download read the frame's declared decoded size without a
  decoding pass. Frames without a declared size use scratch staging and
  reserve the full parse memory budget. Stored fingerprints retain the
  original compressed file's size, modification time, identity and hash. A
  decoding error prevents partial results from replacing the archive.

- **Fork usage boundaries (checked 2026-12-20):** The `HistoryPosition` in
  [protocol.rs](https://github.com/openai/codex/blob/6b9826e3aa83b1a5947db50f4332cb9c65f1b340/codex-rs/protocol/src/protocol.rs#L3018-L3032)
  requires `end_byte_offset`. AgentsView compares a fork's first unattached
  cumulative count with counts ending inside its named base file and cutoff.
  Original rollouts also accept ordinal-only boundaries. Ordinal-only pages
  and missing parents retain their usage when the parser cannot establish that
  they were inherited. A base naming an older ancestor's rollout follows
  `forked_from_id` until that rollout is found, and raw capture and S3 imports
  fetch the same ancestors. Only a missing or unreadable direct parent
  triggers a retry. If an older ancestor is unreadable, the chain ends or
  loops without the base, or a revert page names its own thread, the fork
  keeps its usage. A count dropped as inherited after a missing parent returns
  also removes the usage-only row an earlier parse kept for it. Forks with
  recorded boundaries reparse in full until their first count is classified;
  later counts resume from stored cursor state.

- **Revert rollouts (checked 2026-09-29 at rust-v0.154.0):** Only
  `thread/revert` writes a rollout named
  `rollout-<ts>-<thread>_<rollout>.jsonl`
  ([revert_thread.rs](https://github.com/openai/codex/blob/6b9826e3aa83b1a5947db50f4332cb9c65f1b340/codex-rs/thread-store/src/local/revert_thread.rs#L160-L177)
  and
  [rollout_file_name.rs](https://github.com/openai/codex/blob/6b9826e3aa83b1a5947db50f4332cb9c65f1b340/codex-rs/rollout/src/rollout_file_name.rs#L62-L73)).
  History length never creates one. Its `session_meta` keeps the thread id
  in `id`, sets `history_mode: "paginated"`, and carries a `history_base`
  whose `thread_id` names a rollout id
  ([protocol.rs](https://github.com/openai/codex/blob/6b9826e3aa83b1a5947db50f4332cb9c65f1b340/codex-rs/protocol/src/protocol.rs#L3018-L3032)).
  The base is absent when the revert goes back to before the first turn
  ([paginated_fork.rs](https://github.com/openai/codex/blob/6b9826e3aa83b1a5947db50f4332cb9c65f1b340/codex-rs/thread-store/src/local/paginated_fork.rs#L136-L177)).
  Older files stay intact, undone turns included
  ([revert_thread.rs](https://github.com/openai/codex/blob/6b9826e3aa83b1a5947db50f4332cb9c65f1b340/codex-rs/thread-store/src/local/revert_thread.rs#L15-L18)).
  Codex copies nothing forward and rebuilds the live thread by walking bases
  back from the newest file
  ([rollout_lineage.rs](https://github.com/openai/codex/blob/6b9826e3aa83b1a5947db50f4332cb9c65f1b340/codex-rs/thread-store/src/local/rollout_lineage.rs#L65-L188)),
  so several pages can share one base. Each page lands in the dated folder
  for the day of the undo, and archiving moves every file of the thread into
  `archived_sessions/`
  ([archive_thread.rs](https://github.com/openai/codex/blob/6b9826e3aa83b1a5947db50f4332cb9c65f1b340/codex-rs/thread-store/src/local/archive_thread.rs#L42-L113)).
  Codex stores the current rollout path in `state_5.sqlite` and updates it
  after a revert persists the replacement page
  ([state database](https://github.com/openai/codex/blob/6b9826e3aa83b1a5947db50f4332cb9c65f1b340/codex-rs/state/src/sqlite.rs#L25-L50)
  and
  [revert](https://github.com/openai/codex/blob/6b9826e3aa83b1a5947db50f4332cb9c65f1b340/codex-rs/thread-store/src/local/revert_thread.rs#L783-L799)).
  Codex looks up `threads.rollout_path` by thread ID
  ([threads.rs](https://github.com/openai/codex/blob/6b9826e3aa83b1a5947db50f4332cb9c65f1b340/codex-rs/state/src/runtime/threads.rs)).
  Its `sqlite_home` configuration chooses the database directory, falling
  back to `CODEX_SQLITE_HOME` and then `CODEX_HOME`
  ([config_toml.rs](https://github.com/openai/codex/blob/6b9826e3aa83b1a5947db50f4332cb9c65f1b340/codex-rs/config/src/config_toml.rs)).
  Resume and thread lookup take the thread id and open its newest file
  ([list.rs](https://github.com/openai/codex/blob/6b9826e3aa83b1a5947db50f4332cb9c65f1b340/codex-rs/rollout/src/list.rs#L1602-L1616)).
  A reported archive written by Codex `0.153.4` and `0.155.0-alpha.16.3`
  held five such files for one thread across five dated folders. AgentsView
  stores each file as `codex:<thread>_<rollout>`, a continuation of the
  session for its base rollout, or of the thread's session when the base is
  absent. A forked thread's page carries the fork cutoff as
  `forked_from_ordinal_exclusive`, the smaller of the source cutoff and the
  base's end
  ([revert_thread.rs](https://github.com/openai/codex/blob/6b9826e3aa83b1a5947db50f4332cb9c65f1b340/codex-rs/thread-store/src/local/revert_thread.rs#L103-L109)),
  so a base ending at that cutoff lies in inherited history and the page
  continues the thread it was forked from. A page without the cutoff keeps
  every message but its parent link may not resolve. Resume commands and index
  titles use the thread id. A subagent forked from a thread copies the
  thread's full live history, pages included
  ([thread_manager.rs](https://github.com/openai/codex/blob/6b9826e3aa83b1a5947db50f4332cb9c65f1b340/codex-rs/core/src/thread_manager.rs#L1040-L1073)),
  so the replay filter reads turn ids from the thread's rollout and every
  page. Raw capture carries those same parent files across configured roots,
  including nested custom roots, so hosted parsing also drops copied messages
  and usage. Reverified these producer paths on 2026-09-30 at the same commit.
  Raw capture resolves local path aliases before deduplicating parent files
  found through overlapping roots. Reverified on 2026-10-13 with
  `TestCodexProviderPlansForkWithAliasedReplayParent`; a linked parent
  directory and its original path contribute one captured copy of each
  transcript. Parent lookup shares a file inventory across providers from the
  same factory. Sync batches refresh each root's inventory at the start and
  end; warm fork parses check only their parent's files, avoiding a directory
  walk per fork. The thread index survives across batches, and only changed
  directories replace their contributions. If parent pages appear or move
  during a batch, affected forks lose their stored freshness and retry on the
  next sync, including after restart. Temporary materializations use
  standalone lookups, so removing downloaded files does not create retry work.
  Standalone parses refresh the inventory on every lookup. Directory identity,
  modification time, and metadata change time refresh changed folders when
  pages appear or move, while file identity still validates cached turn IDs.
  Linux can retain both directory timestamps for changes within one kernel
  clock tick
  ([kernel timestamp documentation](https://docs.kernel.org/filesystems/multigrain-ts.html)).
  Reverified the pinned archival producer and inventory regressions on
  2026-11-01: Linux reads native directory-name notifications synchronously,
  sharing one descriptor across the factory's cached roots. Only notified
  directories refresh their filenames. Overflow rebuilds the notification
  instance; notification read failures keep forks eligible for retry. If
  notification initialization or registration fails, readable directories are
  enumerated on every lookup and registration is retried later. Invalidation,
  eviction and runtime cleanup release descriptors. Stable source snapshots
  enumerate once per parse without notifications, including inside the
  read-only hosted parser sandbox. Data version 162 reparses Codex, TraeX and
  Augure Code sources in place to repair already-current forks that missed a
  parent page. The persisted archive upgrade regression keeps child bytes and
  their saved stat digest unchanged, and verifies repaired messages, stable
  session and source identities, and retained answer pins. Reverified on
  2026-10-11 with 10 and 1,000 unrelated files and dated directories, page
  discovery across batches, and parent edits and removal within a batch. On
  Windows, directory metadata comes from one open handle, but both timestamps
  can remain unchanged after entries move or appear, as observed in the Windows
  inventory test on 2026-10-10. Each cached directory therefore owns a
  [name-change notification](https://learn.microsoft.com/en-us/windows/win32/api/fileapi/nf-fileapi-findfirstchangenotificationw).
  Long drive and UNC paths use extended Windows syntax because this API can
  retain the `MAX_PATH` limit even when Go's file APIs can read the directory.
  Rechecked the API's path requirement on 2026-10-10. A signaled notification
  refreshes only that directory's entries; rearming before enumeration
  preserves changes during the scan. Microsoft documents that
  [changes before rearming remain recorded](https://learn.microsoft.com/en-us/windows/win32/api/fileapi/nf-fileapi-findnextchangenotification).
  Unchanged directories reuse their filenames, and notification failures
  keep the fork eligible for retry. Handles scale with cached directories and
  close when directories disappear or their roots are evicted or invalidated;
  abandoned factories release them through runtime cleanup. The producer's
  archival rename path was reverified at the pinned commit on 2026-10-10.
  Native Windows CI passed the notification, long-path, page-move, and
  inventory scaling tests on 2026-10-11. A bounded cache retains the combined
  turn IDs for each parent inventory, so forks reuse the set even when the
  parent has more than 64 rollouts. Any changed file identity rebuilds that
  set. This avoids listing every unchanged rollout or rebuilding its turn set
  for each fork. Verified page creation, archival moves, and removal of the
  original on 2026-10-02. If only pages remain and the parent's original
  rollout is missing, the fork keeps its retry marker and drops the
  inventories so the next parse rediscovers an original restored within the
  same filesystem timestamp tick. Directory read failures also keep the fork
  eligible for retry, and raw capture rejects an incomplete parent inventory.
  Reverified cold and warm inventories through denied and restored directory
  access on 2026-10-09. If the original exists but an archived parent page is
  missing, copied turns from that page can still be imported and counted again
  if those turns were never observed. Fork provenance now retains previously
  observed parent turn IDs across source removal. When upgrading an archive
  older than data version 131, newly split pages inherit the thread's
  permanent deletion or trash state. Permanent deletions and trash retain
  their whole-thread scope, including pages whose files return at another path
  after the upgrade. Restoring a thread or one of its pages clears the
  inherited trash scope; purging the thread transfers it to permanent
  exclusions. New deletions affect only the selected file. Pins follow the
  page named by the old row's file. PostgreSQL also moves remote-only pins and
  notes before replacing the thread's messages. When the original rollout is
  absent, PostgreSQL retires its duplicate transcript and usage after
  preserving page curation; an empty thread row retains any inherited trash
  scope. Empty thread rows preserve page curation across push batch
  boundaries, including when a local restore has already cleared their trash
  scope. Verified through a real archive upgrade, repeated pushes, and trash
  restore/purge on 2026-10-06. PostgreSQL also synchronizes an owned thread's
  source trash scope when a filtered push includes its restored page but
  excludes the thread's project. It preserves independent remote trash
  decisions and leaves the excluded transcript untouched. Reverified filtered
  restores, later unfiltered pushes, purge, and archive ownership on
  2026-10-11. PostgreSQL initializes source deletion baselines before legacy
  trash scope, so restoring locally before the first upgraded push keeps later
  trash and purge actions per-file. Reverified older schemas and unfinished
  baseline initialization through repeated pushes and local or remote trash on
  2026-10-09. PostgreSQL purge and restore apply the same owner and agent
  checks as inherited trash. New thread-wide exclusions retain that identity.
  Pages with different recorded owners keep their own trash and import state;
  old exclusions without ownership retain their original global scope.
  Concurrent PostgreSQL restore and purge retry transaction conflicts,
  including hosted legacy operations. Reverified both request orders against
  real PostgreSQL transactions on 2026-10-10. Reverified purge, empty trash,
  restore, and later pushes across two archives and legacy machine renames on
  2026-10-09. Saved names and stars follow the page when the original thread
  row is gone. Explicit project assignments also follow the retained page when
  the original is absent, including when an empty thread row holds trash
  scope. Reverified assignment persistence through identity restoration, later
  syncs, and folder rules on 2026-10-06. Saved parser-source project
  identities follow their page without overwriting the original thread's
  identity. Archived pages whose files are absent keep their messages, tool
  results, usage, and export identities under the page ID, even if the
  original file is reparsed. Trashed archived pages move the same way, retaining
  their saved names, stars, and pins; an empty thread row holds the inherited
  trash scope. Reverified upgrade, restore, and rebuild with an absent page
  on 2026-10-04. Their base cannot be recovered from disk, so they link to the
  thread. Recall entries, evidence, extraction progress, and conversation
  export identities and session state move to the page even when its file was
  reparsed. The upgrade batches these ID mappings before joining them to
  retained data. A Codex rollout with no UUID in its filename still uses its
  file path to exclude a stale parent-ID row after the fork is reparsed. Later
  rebuilds keep metadata scoped to each file. Activity hints still find the
  newest surviving page without an original thread row. Reverified these
  archive and activity paths on 2026-10-02. Other Codex versions may differ.
  Earlier builds, `0.148.0-alpha.15` through `0.154.0-alpha.6.2`, wrote the
  header the other way round: the page's own rollout id in `session_meta.id`
  and the thread id in `session_meta.session_id`. The writer at
  [recorder.rs](https://github.com/openai/codex/blob/rust-v0.148.0-alpha.15/codex-rs/rollout/src/recorder.rs#L818-L820)
  (rust-v0.148.0-alpha.15, checked 2026-10-04) only writes the thread id as
  `conversation_id`. It does not produce this reversed header, so the reversed
  shape and its version range come from local files and are
  `no-public-source`. The `id` rule in the entry above describes rust-v0.154.0
  and later. AgentsView accepts the older header only when the file name is
  `<session_id>_<id>`, and stores the page under the file-name key like any
  other revert page. Data version 134 rebuilds archives that stored such pages
  as `codex:<rollout>`, moving curation, trash, and deletions to the canonical
  page whether its file is present or gone. Tests:
  `TestCodexOlderHeaderRevertPageUpgradeMovesCuration`,
  `TestCodexOlderHeaderRevertPageSecondSyncReparsesNothing`,
  `TestCodexOlderHeaderRevertPageTitleAndSubagent`,
  `TestCodexLegacyHeaderPageMovesToCanonicalPostgresRow`,
  `TestCodexPurgedRolloutExclusionBlocksCanonicalPage`,
  `TestPGSessionTombstoneIDsIncludeRetiredCodexRollout`,
  `TestCodexRevertPageSessionsThroughAPI`, `TestCodexRevertPagesFormATree`,
  `TestCodexRevertPagesRetainDailyUsage`,
  `TestCodexRevertPageUpgradeReplacesStaleThreadRow`,
  `TestCopySessionMetadataFrom_CodexPagePins`,
  `TestCodexPageUpgradePreservesPostgresPins`,
  `TestCodexPageUpgradeRetiresMissingPostgresHead`,
  `TestCopySessionMetadataFromCodexPageProjectSnapshot`,
  `TestCodexPageUpgradePreservesProjectAssignment`,
  `TestCopyExcludedSessionsFromRetainsCodexThreadScope`,
  `TestCopyOrphanedCodexPagePreservesArchivedContent`,
  `TestCodexPageUpgradeRetainsRecallEvidence`,
  `TestCodexPageUpgradeRetainsReparsedConversationIDs`,
  `TestCodexPageUpgradeRetainsColdConversationState`,
  `TestLegacyCodexTrashScopeSurvivesReturningPage`,
  `TestCodexTrashScopeRespectsArchiveOwnership`,
  `TestCodexTrashConcurrentRestoreAndPurge`,
  `TestCodexForkUpgradeDoesNotRestoreReparsedParentIdentity`,
  `TestLegacyCodexTrashRestorePreservesArchivedPage`,
  `TestLiveActivityLookupFollowsNewestCodexRevertPage`,
  `TestCodexForkOfRevertedThreadDropsReplayedPageTurns`,
  `TestCodexForkWithOnlyParentPageNeedsRetry`,
  `TestCodexForkInventoryFindsNewAndMovedPages`,
  `TestCodexForkInventoryParsesAndValidatesBatch`,
  `BenchmarkCodexForkParentInventory`,
  `TestCodexForkParentTurnsCombinesPages`, `BenchmarkCodexForkParentTurns`,
  `TestCodexRevertPageRebuildPreservesDeletionState`,
  `TestProviderParserHostedParseMatchesLocalCodexForkLineage`.

- **Prompt images (2026-12-17):** A local Codex CLI 0.177.4 `codex exec -i`
  rollout recorded an `input_image` block with a base64 data URL in the user
  message's `content` array. The CLI surrounded the block with two
  `input_text` markers, `<image name=... path=...>` and `</image>`, separate
  from the typed prompt. The
  [Codex protocol](https://github.com/openai/codex/blob/rust-v0.115.0/codex-rs/protocol/src/models.rs)
  also defines a bare `<image>` opening marker. The archive drops these
  markers when they bracket an image block and puts the image before the typed
  text so a code example cannot swallow it. Older Codex rollouts
  [injected nested `view_image` results as user messages](https://github.com/openai/codex/pull/12948).
  Skip user image records without an `input_text` block when no
  `input_image` block has a `detail` field, so these tool results don't count
  as prompts. Image wrappers count as text blocks for this check.

- **Tool-result image check (2026-09-08):** Reverified the pinned
  [output payload types and array tests](https://github.com/openai/codex/blob/406dc9239492aff6d295cca5eebe2a548548d42f/codex-rs/protocol/src/models.rs).
  `function_call_output.output` accepts a string or a content-item array.
  `FunctionCallOutputContentItem::InputImage` serializes as `input_image` with
  a string `image_url`; upstream's MCP conversion tests cover inline
  `data:image/png;base64,...` URLs alongside `input_text` blocks. The
  archive's drop policy projects supported inline images in these stored
  arrays, including staged full imports and late results. Claude's text-block
  decoding is unchanged; this evidence does not establish Claude emitting
  Codex image blocks. Reverified archive summary handling on 2026-09-09
  against `summarizeToolCallFromStateTx`: multiple named results get agent
  labels; an anonymous result is appended without a label. The image
  projection handles both forms, including JSON arrays with internal blank
  lines. These summary labels are added by Agentsview, not by the provider.

- **Performance fixture check (2026-09-04):** Rechecked the pinned rollout
  recorder below for session metadata and rollout-item persistence.
  `cmd/perfsim` generates dated rollouts with session metadata, turn context,
  response items and token-count events through the shared fixture builder.
  Its integration test checks parsed messages and aggregate output tokens.

- **Format:** Rollout JSONL files, with a separate JSONL session index for
  thread names. Current releases keep thread metadata in SQLite and still
  append an `{"id","thread_name","updated_at"}` entry to `session_index.jsonl`
  each time a thread is renamed; see `append_thread_name` in
  [session_index.rs](https://github.com/openai/codex/blob/92bc601ad60542c92bf0bb1e7a2eb70b84ac49d2/codex-rs/rollout/src/session_index.rs)
  and its caller in
  [update_thread_metadata.rs](https://github.com/openai/codex/blob/92bc601ad60542c92bf0bb1e7a2eb70b84ac49d2/codex-rs/thread-store/src/local/update_thread_metadata.rs).
  A Codex home where no thread was ever renamed has no index, so an absent
  index is the normal state, not a rename signal. Reverified 2026-09-30: a
  local `~/.codex` used by codex-cli 0.159.2 had both a
  `thread_history_1.sqlite` and a `session_index.jsonl` written that day. The
  TUI also maintains an append-oriented `history.jsonl` whose records contain
  `session_id`, Unix-seconds `ts`, and submitted prompt `text`; configured
  size enforcement can rewrite a retained tail in place. Agentsview consumes
  only the first two fields as a live-activity hint. Subagent rollouts carry a
  structural `source.subagent` marker and a top-level `parent_thread_id`; that
  pair defines the parent edge. `thread_source` is a legacy fallback, and
  `session_id` identifies the root or tree rather than the parent.

- **Home directory files (observed 2026-11-15, codex-cli 0.167.0):** Besides the
  transcript roots, `session_index.jsonl`, and `history.jsonl`, a local Codex
  home held Codex's own SQLite databases with their `-wal` and `-shm` files
  (`logs_2.sqlite`, `state_5.sqlite`, `goals_1.sqlite`, `memories_1.sqlite`,
  `queue_1.sqlite`), lock files such as `session_index.jsonl.lock` and
  `auth.json.lock`, `installation_id`, configuration, caches, and tool
  directories. Watching the directory showed the log, state, and memory
  databases, lock files, and `installation_id` changing constantly with no
  session activity. Agentsview watches the home directory without recursion
  only for the title index, so its Codex provider classifies every other
  direct child as non-data, except a transcript root. `history.jsonl` is
  non-data for the watch because the live-activity poller reads it on its own
  schedule, and the daemon reads `logs_2.sqlite` for retry diagnostics on a
  one-minute timer. Observational evidence from one installation, not a
  pinned-source guarantee.

- **Roborev run homes (verified 2026-11-23):**
  [Roborev's Codex sandbox](https://github.com/kenn-io/roborev/pull/1845)
  creates a `.codex-run-v1-*` home beneath the caller's label path and
  reserves that prefix in labels. Codex writes dated rollouts under the home's
  `sessions` directory and its `session_index.jsonl` beside that directory.
  The sandbox omits `--thread-source`, so Agentsview identifies parentless
  `codex_exec` sessions in these homes as roborev runs from their path. Raw
  capture keeps the marked home in its paths so replay preserves that
  classification.

- **Roborev recorded labels (2026-11-26):**
  [Roborev's recorded-label change](https://github.com/kenn-io/roborev/pull/1865)
  makes `CodexSandbox.prepare` in `internal/agent/codex_sandbox.go` write
  `roborev.json` in the retained `.codex-run-v1-*` home before the run starts,
  with a `label` string. AgentsView reads it from the parent of the rollout's
  `sessions` directory on a full parse; `docs/configuration.md` lists what can
  replace it later. A missing, malformed, or empty label leaves the project
  derived from the configured folder or the session's working directory; a
  read error fails the parse for retry. `TestCodexLabeledRunDiscoveryAndParse`
  covers the missing and malformed fallbacks, and
  `TestCodexRecordedLabelReadErrorRetries` covers the read error.

- **Launch classification (reverified 2026-10-08):**
  `session_meta.payload.originator=codex_exec` is durable producer evidence of
  a non-interactive `codex exec` invocation. Agentsview persists that as
  `session_kind = non-interactive` and assigns parentless runs with no
  existing relationship to Subagents. Automation requires a roborev tag or a
  matching built-in or user prompt pattern. Reverified against exec and native
  child parser fixtures and stored-row classification audits. When
  `thread_source` is `roborev` (from `codex exec --thread-source roborev`),
  Agentsview stores `session_kind = roborev` instead so roborev reviews stay
  identifiable as code review while remaining automated. Reverified metadata
  ordering against parser fixtures: the roborev tag survives later untagged
  metadata, and parentless promotion uses the final session kind. Native
  `spawn_agent` children still use `source.subagent` plus `parent_thread_id`
  for `relationship_type = subagent`; do not pass `--thread-source subagent`
  from roborev. Reverified against an isolated
  `codex-proxy exec --thread-source roborev` rollout.

- **apply_patch file paths (rechecked 2026-11-29):** The pinned Codex
  [response model](https://github.com/openai/codex/blob/87b7bdbf2efb9cb6fb15d821ef535061012c0138/codex-rs/protocol/src/models.rs)
  retains custom tool input, and its
  [patch parser](https://github.com/openai/codex/blob/87b7bdbf2efb9cb6fb15d821ef535061012c0138/codex-rs/apply-patch/src/parser.rs)
  defines file and move markers. Issue
  [#1899](https://github.com/kenn-io/agentsview/issues/1899) reports that
  `apply_patch` calls carry no `file_path`, so file-keyed views such as Recent
  Edits omit every Codex edit. The patch body names each touched file with
  `*** Add File:`, `*** Update File:`, `*** Delete File:`, or `*** Move to:`
  markers; Agentsview maps those to `tool_calls.file_path` and emits one tool
  call per file. `custom_tool_call` items carry the same patch text under
  `input` instead of a JSON `patch` argument. Older rollouts and gpt-oss
  models send a function call whose JSON arguments hold the patch under
  `input` ([#4345](https://github.com/kenn-io/agentsview/issues/4345)).

- **apply_patch outcomes (rechecked 2026-12-08):** A Codex CLI
  `0.174.0-alpha.17` rollout from synthetic local patch attempts recorded
  `custom_tool_call_output` without `status` for both a verification failure
  (`apply_patch verification failed: …`) and a write failure (`Exit code: 1`,
  `Wall time: … seconds`, `Output:`). The recorded success shape reproduced in
  the parser fixture has the same envelope with `Exit code: 0`. The Codex
  parser defaults these events to `completed`. Friction reads the outcome from
  the final event for Codex `apply_patch` only, so backfill can recover
  failures without rewriting archived events or needing the original rollout.

- **Tool working directories (rechecked 2026-11-29):** The Codex
  [`exec_command` schema](https://github.com/openai/codex/blob/main/codex-rs/core/src/tools/handlers/shell_spec.rs)
  defines `cmd` and `workdir`; `TestParseCodexSession_FunctionCalls`
  exercises retained input. The regression combining a working directory and a
  file path in one call is synthetic; it covers inputs that contain both
  explicit locations.

- **Git metadata (branch checked 2026-10-09, repository URL checked
  2026-10-15):** Issue
  [#2161](https://github.com/kenn-io/agentsview/issues/2161) reports that Codex
  sessions never store `git_branch`. The pinned recorder's
  [`write_session_meta`](https://github.com/openai/codex/blob/406dc9239492aff6d295cca5eebe2a548548d42f/codex-rs/rollout/src/recorder.rs#L1806-L1823)
  writes a
  [`SessionMetaLine`](https://github.com/openai/codex/blob/406dc9239492aff6d295cca5eebe2a548548d42f/codex-rs/protocol/src/protocol.rs#L3157-L3161)
  whose optional `git` object is a
  [`GitInfo`](https://github.com/openai/codex/blob/406dc9239492aff6d295cca5eebe2a548548d42f/codex-rs/protocol/src/protocol.rs#L3398-L3404)
  with an optional `branch`. The recorder omits `git` when the cwd is not
  inside a repository, and
  [`collect_git_info`](https://github.com/openai/codex/blob/406dc9239492aff6d295cca5eebe2a548548d42f/codex-rs/git-utils/src/info.rs#L84-L112)
  omits `branch` on a detached HEAD. Agentsview stores
  `session_meta.payload.git.branch` as `git_branch`, paired with the `cwd`
  from the same record, so a later `session_meta` with a new cwd and no branch
  clears it. When the branch is absent, project identity falls back to probing
  the local checkout. Reverified the same
  [`GitInfo` shape on upstream `main`](https://github.com/openai/codex/blob/5fe4fc8f7cd16688b5c661d8cdb76e2a340b046d/codex-rs/protocol/src/protocol.rs#L3534-L3549).
  The optional
  [`repository_url`](https://github.com/openai/codex/blob/6b9826e3aa83b1a5947db50f4332cb9c65f1b340/codex-rs/protocol/src/protocol.rs#L3106-L3121)
  records the remote available at session time. AgentsView keeps its
  sanitized URL and uses it for session project identity, even when that
  checkout has since disappeared or changed remotes. A later metadata record
  without `git` keeps the URL, matching
  [Codex replay](https://github.com/openai/codex/blob/b5115cdd669d37a8635a9742851e97ba4fb1d42c/codex-rs/thread-store/src/local/update_thread_metadata.rs#L198-L206),
  which keeps the previous git info when a memory-mode marker omits the
  field. A later `git` object replaces it, and clears it when that object has
  no `repository_url`. Data version 138 reparses Codex, TraeX, and Augure Code
  sources in place to recover this evidence without changing source or session
  IDs.

- **Evidence:** `source`.

- **Upstream:** Clone `https://github.com/openai/codex.git` at
  `406dc9239492aff6d295cca5eebe2a548548d42f`; see the pinned
  [rollout recorder](https://github.com/openai/codex/blob/406dc9239492aff6d295cca5eebe2a548548d42f/codex-rs/rollout/src/recorder.rs)
  and
  [protocol types](https://github.com/openai/codex/blob/406dc9239492aff6d295cca5eebe2a548548d42f/codex-rs/protocol/src/protocol.rs).
  The current producer source at commit
  `a44454656459437fc8e2ffa9eca0646537b1fdfd` keeps the subagent source marker
  and parent while serializing guardian reviews as `guardian_review`; see
  [codex_delegate.rs](https://github.com/openai/codex/blob/a44454656459437fc8e2ffa9eca0646537b1fdfd/codex-rs/core/src/codex_delegate.rs#L76-L110).
  The pinned
  [message-history implementation](https://github.com/openai/codex/blob/406dc9239492aff6d295cca5eebe2a548548d42f/codex-rs/message-history/src/lib.rs)
  defines the `session_id`/`ts`/`text` schema, append behavior, file
  location, and the no-write path for `HistoryPersistence::None`. The
  [TUI input-submission path](https://github.com/openai/codex/blob/406dc9239492aff6d295cca5eebe2a548548d42f/codex-rs/tui/src/chatwidget/input_submission.rs)
  emits accepted submitted text to the
  [TUI history append route](https://github.com/openai/codex/blob/406dc9239492aff6d295cca5eebe2a548548d42f/codex-rs/tui/src/app/thread_routing.rs).
  The
  [configuration schema](https://github.com/openai/codex/blob/406dc9239492aff6d295cca5eebe2a548548d42f/codex-rs/core/config.schema.json)
  defines `save-all` (the default) and `none`.

- **Usage and cost:** `token_count` records include total and last usage with
  input, cached input, cache-write input, output, reasoning output, and total
  tokens. Agentsview subtracts cached input and cache-write input from
  upstream's inclusive input total, maps cached input to cache-read and
  cache-write input to cache-creation, and ignores reasoning-output. The
  [`TokenUsage` struct](https://github.com/openai/codex/blob/ca466061d64f0b44f416135c7fd06aa7af850bbc/codex-rs/protocol/src/protocol.rs#L2241-L2260)
  defaults `cache_write_input_tokens` to 0, and the
  [Responses parser test](https://github.com/openai/codex/blob/ca466061d64f0b44f416135c7fd06aa7af850bbc/codex-rs/codex-api/src/sse/responses.rs#L802-L828)
  shows writes counted inside `input_tokens`. OpenAI's
  [prompt-caching guide](https://developers.openai.com/api/docs/guides/prompt-caching)
  bills GPT-5.6 and later cache writes at 1.25x the uncached input rate.
  Reverified 2026-10-02. Catalog pricing therefore covers only the normalized
  fields the parser emits. Codex Luna Reserve turns persist
  `turn_context.payload.model` as `gpt-reserve`. That reported name is stored
  unchanged; pricing resolves it to the `gpt-5.6-luna` catalog row (Luna list
  rates, not an OpenAI invoice). An exact `[custom_model_pricing."gpt-reserve"]`
  row still wins. Reverified 2026-09-06 against OpenAI's Luna Reserve help
  article
    <https://help.openai.com/en/articles/20001499-luna-reserve-in-codex-and-chatgpt-work>
    and Codex `turn_context` model seeding in
    `internal/parser/codex/codex.go`. With the `amazon-bedrock` provider, Codex
    reports `openai.gpt-5.4`, `openai.gpt-5.6-luna`, `openai.gpt-5.6-terra`, and
    `openai.gpt-6-astra`. Reverified 2026-09-10 against Codex's
    [provider model IDs](https://github.com/openai/codex/blob/713caa89f389acd9cbcd77016edbb607273826af/codex-rs/model-provider-info/src/lib.rs#L45-L53)
    and
    [Bedrock catalog](https://github.com/openai/codex/blob/713caa89f389acd9cbcd77016edbb607273826af/codex-rs/model-provider/src/amazon_bedrock/catalog.rs).
    Agentsview retains these reported names and maps them to the corresponding
    `bedrock_mantle/openai.gpt-*` pricing names. Only the full reported IDs
    match these aliases; provider- and region-qualified catalog keys pass
    through unchanged. Exact custom pricing still wins. For timestamped usage,
    GenAI Prices' `aws/openai.*` entries take precedence over flat LiteLLM rows
    when available, including Luna and Terra prices before the 2026-07-30
    reduction. Usage without a valid timestamp uses the flat catalog. The
    embedded GenAI document uses the pinned
    [AWS price history](https://github.com/pydantic/genai-prices/blob/83a49e8b386176a1e28e9d9aedeea5e2b4abc586/prices/providers/aws.yml).
    The embedded LiteLLM snapshot supplies `bedrock_mantle/openai.gpt-6-astra`
    directly, replacing its temporary supplemental row. It uses $11 input,
    $55 output, $13.75 cache write, and $1.10 cache read per million tokens;
    above 272k input tokens these become $22, $82.50, $27.50, and $2.20.
    Reverified 2026-10-02 against
    [LiteLLM's Bedrock row](https://github.com/BerriAI/litellm/blob/7d50a31eb5b080c29438f97be7701e117938ce88/model_prices_and_context_window.json)
    and namespaced-Astra fallback/CLI tests. Codex auto-review threads persist
    `turn_context.payload.model` as `codex-auto-review`, a name Codex's default
    provider writes when it is not using API-key auth (ChatGPT sign-in is one
    case), leaving the reviewer model to the server. Under API-key auth Codex
    runs the same role on `gpt-5.6-luna`, and Bedrock providers use their
    GPT-5.6 Luna ids. AgentsView keeps the reported name and prices it at the
    `gpt-5.6-luna` catalog row, an estimate rather than an OpenAI invoice. An
    exact `[custom_model_pricing."codex-auto-review"]` row still wins.
    Reverified 2026-10-02 against Codex's
    [review model selection](https://github.com/openai/codex/blob/ca466061d64f0b44f416135c7fd06aa7af850bbc/codex-rs/model-provider/src/provider.rs#L122-L126)
    and
    [Bedrock override](https://github.com/openai/codex/blob/ca466061d64f0b44f416135c7fd06aa7af850bbc/codex-rs/model-provider/src/amazon_bedrock/mod.rs#L290-L295).

- **Usage-only records (checked 2026-11-11 at
  `3535c22b43e5d7a67322f6e85b267ef65577c227`):**
  [turn.rs](https://github.com/openai/codex/blob/3535c22b43e5d7a67322f6e85b267ef65577c227/codex-rs/core/src/session/turn.rs#L3238-L3278)
  sends a `token_count` on every completed response, including a
  reasoning-only one, and
  [compact.rs](https://github.com/openai/codex/blob/3535c22b43e5d7a67322f6e85b267ef65577c227/codex-rs/core/src/compact.rs#L898-L918)
  sends one for a compaction request.
  [policy.rs](https://github.com/openai/codex/blob/3535c22b43e5d7a67322f6e85b267ef65577c227/codex-rs/rollout/src/policy.rs#L128-L141)
  always persists `TokenCount`. A response whose reasoning has readable text
  keeps its usage on its thinking row. When no row in the turn can take the
  usage, Agentsview stores it as a hidden usage-only row. Examples are
  encrypted-only reasoning, a compaction request, or a later call after the
  reasoning row has stopped taking usage. Rate-limit updates resend the
  previous usage, and the existing digest check drops the repeat. An
  incremental parse with no stored target still falls back to a full parse.
  The prefix seed applies the same attach rule as the full parse, so later
  ordinals do not shift. TraeX, Augure Code, and Open Interpreter share this
  decoder.

- **Agentsview:** `internal/parser/codex/codex.go` and
  `internal/parser/codex/codex_provider.go`; usage is taken from the last-turn
  counters rather than repeatedly counting cumulative totals. Reverified
  2026-09-20 against the pinned protocol types and
  `TestCodexUserTextMixedInjectedBlocks`: recognized injected context is
  removed per user text block before storage and prompt classification.
  Prompts survive when context comes before or after them, with or without a
  recommended-plugins envelope. Ordinary prose quoting an envelope remains
  unchanged. Data version 113 triggers the normal full resync so unchanged
  sources update stored content, first-message previews, and user-message
  counts. `TestCodexUserTextUpgradeReparsesUnchangedSource` covers archives at
  versions 111 and 112 and verifies that source-less sessions survive. Fork
  and subagent rollouts can begin with a re-stamped copy of the parent's
  transcript, including its `token_count` records. Agentsview follows the
  explicit parent id, compares the ordered `turn_context.turn_id` sequence as
  opaque identifiers, and discards the leading turns also present in the
  parent. UUID versions and identifier bytes carry no chronological meaning;
  the first turn id absent from the parent begins child-owned usage. Missing
  parents fail open, and child-only subagent transcripts are left unchanged. A
  local corpus measured 2026-09-07 contained 2,044 Codex JSONL files, with
  1,565 carrying `source.subagent` and none carrying `guardian_review`; the
  published producer source supplies the guardian format evidence. Legacy
  `session_index.jsonl` files from aliased homes also travel through remote
  archive export and import. Reverified on 2026-09-07 with
  `TestRemoteCodexAliasTitleSurvivesArchiveImport`, which checks the imported
  title while another provider retains its own metadata configuration.
  Reverified hosted replay on 2026-09-10 with
  `TestProviderParserHostedCodexAliasHomeMetadata`: captured primary and alias
  indexes merge by their original modification times, with later configured
  homes winning ties. Missing indexes preserve the remaining aliases' logical
  paths and precedence, including generations without a primary index.
  `TestProviderParserHostedCodexSkillNameStaysLexical` also verifies that hosted
  skill inference ignores worker-local frontmatter and cached local names. A
  bare `SKILL.md` reference without a lexical skill name remains unnamed in
  hosted replay. Metadata paths are resolved at configuration load and belong
  to provider instances; imports do not change process-wide configuration. S3
  imports list the child's configured Codex root for its explicitly named
  parent and materialize only that one parent beside the child. When the
  parent is not yet available, the child remains visible but is stored below
  the current data version so a later unchanged-object sync retries and
  corrects the overcount. Reverified 2026-08-13 against the materialized-S3
  parser-to-SQLite path: the first missing-parent pass kept replayed content
  as retryable, and the next pass fetched only the named parent and replaced
  it with child-owned messages and usage. A readable parent with no turns
  resolves as current, whether or not the child carries copied parent metadata.
  Reverified 2026-09-06 against the provider parse path with both metadata
  shapes when integrating the single-pass retry gate with the turnless-parent
  fix from #1578. Reverified 2026-09-10 that raw capture also preserves an
  orphaned child's full transcript when its named parent is unavailable,
  matching local parsing. When available, the explicitly named parent travels
  with the captured fork so hosted parsing applies the local replay boundary.
  Rechecked 2026-09-11 against the pinned protocol's `forked_from_id` field
  and synthetic registered-provider fixtures: an absent parent reports
  `DataVersionNeedsRetry` while retaining the child messages; a later captured
  readable turnless parent resolves the same child as current. The hosted
  integration exercises finite retry exhaustion and new-generation recovery
  without changing these provider semantics. Reverified on 2026-09-10 with
  `TestProviderParserHostedParseMatchesLocalCodexForkLineage`: parents in
  other configured homes, archives, and custom roots also travel with the
  child. Capture keeps local root precedence when roots contain differing
  parent copies; hosted replay discovers the selected external parent in its
  own flat root. An appended `session_meta` after an incremental-sync offset
  forces an authoritative replacement of that derived session, because the
  metadata can be the copied parent record that activates replay filtering.
  The original parent session remains valid and is not reparsed. Reverified
  2026-08-12 against locally observed multi-agent rollouts that replayed
  differently shaped opaque turn ids before the first child-owned turn, and
  against the pinned format sources; the pinned TUI is the evidenced
  `history.jsonl` producer. No `append_entry` producer call exists under the
  pinned `app-server` or `exec` trees, so this evidence does not establish
  IDE, desktop, or `codex exec` activity-hint coverage. Locally observed Codex
  app builds can write the same schema, but that is observational evidence
  rather than a public compatibility guarantee. A missing
  `session_index.jsonl` is verified as normal absence; read or scan failures
  remain unverified and cannot earn persisted freshness trust, so a transient
  failure cannot pin a stale stored title. Agentsview derives the hint path as
  `<configured-sessions-root>/../history.jsonl`. Restart bootstrap reads at
  most the newest 4 MiB and accepts records from the preceding 24 hours.
  Independently of hints, the poller also checks up to 256 Codex sessions
  whose stored `ended_at` falls within the last 24 hours and whose machine is
  this installation or the label of a configured Codex root. A custom sessions
  root without the sibling hint file, `HistoryPersistence::None`, a producer
  that writes no hints, or a daemon restart during a long autonomous run
  therefore still gets 30-second freshness while the stored session is recent.
  A session whose stored `ended_at` is older than 24 hours and that gets no
  hint falls back to ordinary watcher behavior, degraded-coverage polling when
  applicable, and the daily archive audit. So does a session stored under a
  machine label that is no longer configured, such as one admitted before its
  root was relabeled or an unadopted pre-installation hostname, because a row
  keeps the label it was admitted under. Reported 2026-09-26, observational
  and not reverified against pinned sources: Codex Desktop on macOS writes no
  `history.jsonl` and keeps the active rollout open, and FSEvents reports that
  rollout when it is created and closed, not as it grows. On macOS, such a
  session that resumes after more than 24 hours idle stays stale until Codex
  closes the rollout. Reverified 2026-08-16 with Codex CLI 0.147.0:
  `codex exec --json` emitted a `thread.started` record carrying one UUID,
  followed by turn and item records and a terminal usage record, while its
  dated rollout began with a `session_meta.id` equal to that UUID and ended
  with `task_complete`. One-shot capture therefore accepts only this
  structured mode, tees its bytes without interpreting formatted stderr, and
  validates the ID against filenames and `session_meta` inside the
  wrapper-start local and UTC days, each plus or minus one day. It copies and
  ingests that exact rollout first, then uses parsed `spawn_agent` links and
  their message timestamps to repeat the same bounded day-shard lookup around
  each child's spawn time. Final accounting uses only the provider-shaped
  copies in the capture directory. Malformed JSONL records are counted on both
  root and delegated sessions so one-shot capture marks otherwise usable
  accounting as partial instead of silently treating the transcript as complete.
  Reverified 2026-08-20 that this includes an unterminated invalid final
  record after `task_complete`; ordinary live parsing still defers that tail
  while its writer can complete it. This bounded lookup is deliberately
  separate from the provider's general full-archive UUID discovery. Hosted raw
  discovery and event-driven capture preserve each physical transcript under
  its configured root; duplicate ranking remains limited to normalized
  discovery. Reverified 2026-08-29 with live and archived copies sharing one
  UUID.

- **HTTP import verification (2026-09-07):**
  `TestRemoteCodexAliasTitleSurvivesArchiveImport` also checks that unrelated
  indexes cannot override explicit or empty metadata associations.
  `TestHTTPMirrorCodexIndexRemoval` exercises persisted mirror deletion,
  truncation, home removal, and journal replay. Remaining indexes supply the
  title; absence of all titles preserves the stored name.

- **Import-path parity reverified 2026-09-07:** staged and collecting imports
  retain the same malformed-line count for an immutable transcript ending in
  an incomplete JSON record. A mutable transcript may still have a partial
  record in flight. The streaming entry point now receives the sync context,
  so cancellation reaches the parser while it emits staged events. These are
  Agentsview integration checks; they do not change the producer format.

- **Archive import integration reverified 2026-09-08:** collecting and staged
  Codex imports apply the archive content policy before storing result
  payloads or computing signals. Restricted archives omit resumable hash
  state, which can contain trailing source bytes. This is an Agentsview
  storage change; the pinned producer format is unchanged.

- **Commit result evidence reverified 2026-11-02:** the pinned
  [tool result formatter](https://github.com/openai/codex/blob/406dc9239492aff6d295cca5eebe2a548548d42f/codex-rs/core/src/tools/context.rs)
  emits `session_id` beside `output` in code mode and
  `Process running with session ID N` in text mode. A read-only archive query
  confirmed code-mode JSON inside `input_text` blocks; that archive contained
  only `Bash`, `bash`, and `exec` shell tool names. Native `write_stdin`
  arguments keep `session_id` and `chars` separately from the tool name, as
  verified against `codex/fc_stdin.jsonl` and the parser's function-call path.
  `TestCommitLinksNativePollOwnership` writes both representations through the
  public archive API and checks the originating commit call's location.
  Reverified 2026-11-05 with `TestCommitLinksCodeModeWithoutExecutionID` and
  `TestCommitLinksNativePollOwnership`: scripts with exactly one tool call and
  a fixed command literal can link commits without an output process ID.
  `TestCommitLinksCodeModeFixedCommand` covers command decoding, workdir,
  loops, and subjects mentioning tool names. Call syntax determines the number
  of tool calls; bare tool names in commit subjects don't count. Command
  literals containing `${` produce no links. A single-call `write_stdin`
  script can poll an earlier commit execution without an output process ID.
  Scripts with several tool calls cannot start new commit links. Their polls
  need output process IDs matching earlier commit calls. The reused-process-ID
  case checks that a new native commit execution owns its repository and
  prompt after a batch poll. An archived `shell` call records `command` as an
  array. Scripts passed to `sh`, `bash`, or `zsh` with `-c` or `-lc` are read
  as-is; direct Git arguments are quoted word by word. Other executables are
  not classified.

- **Pending calls reverified 2026-09-07:** the pinned upstream
  [task abort path](https://github.com/openai/codex/blob/406dc9239492aff6d295cca5eebe2a548548d42f/codex-rs/core/src/tasks/mod.rs#L846-L915)
  cancels work, allows a short grace period, and emits `turn_aborted`; it
  does not establish that every pending call has received its last output. The
  [response types](https://github.com/openai/codex/blob/406dc9239492aff6d295cca5eebe2a548548d42f/codex-rs/protocol/src/models.rs#L809-L857)
  use opaque string call IDs. Agentsview retains unresolved metadata across
  aborts. Synthetic repeated-ID fixtures preserve its existing latest-call
  attachment behavior; the schema alone does not establish that the producer
  emits repeated IDs.

- **Archive projection (2026-09-04):** Rechecked the pre-version-100
  `flushPendingAgentResultsContext` in `internal/parser/codex/codex.go`: it
  emitted unpaired agent results as unmarked user rows. Archive copies under
  `transcripts` discard those legacy user rows, including indistinguishable
  prompts; version-100 rows use the tool-result marker. Reverified 2026-09-05
  against the parser and archive classification paths: orphan notifications
  retain their result text in full archives but do not count as user prompts
  or supply the first-user text used for automation classification.

- **Hosted resume integration reverified 2026-09-24:** The Codex, TraeX, and
  Augure Code providers leave `SourceSessionID` empty and put the rollout's
  native ID in the agent-prefixed parser session ID. Hosted resume reads that
  original ID from captured source membership. The real parser-to-PostgreSQL
  HTTP regression `TestHostedResumeUsesCapturedProviderIdentity` checks
  commands for both base and variant URLs. This is an Agentsview integration
  check; the producer format is unchanged.

## TraeX (`traex`)

- **Format:** Codex-format rollout JSONL under a dated `YYYY/MM/DD` tree,
  written by TRAE CLI 2.0, plus the flat `archived_sessions/` directory that
  `traex archive <id>` moves a rollout into. Some observed rollouts keep the
  user-facing transcript in Codex-compatible `response_item` rows. Newer
  observed rollouts keep the same session envelope but carry transcript
  changes in append-only `history_mutation.payload.items[]`; applied mutations
  accept version 1 or an absent version and refuse other versions or
  operations, or a present `items` value that isn't an array. Token deltas
  appear in `token_usage_record.payload.usage`. The sibling `history.jsonl`
  carries the same `session_id`/Unix-seconds `ts`/prompt `text` records, and
  agentsview consumes it as the same live-activity hint. No
  `session_index.jsonl` sidecar is produced, so titles come from the rollout
  head alone.
- **Evidence:** `no-public-source`.
- **Upstream:** TRAE CLI 2.0 ships only as a closed-source binary; the observed
  builds report themselves as `traecli 0.200.x`. Trae's first-party
  [product site](https://www.trae.ai/) and the official
  `https://github.com/Trae-AI/Trae.git` repository were searched 2026-08-04
  and publish neither the producer nor a session schema. The first supported
  fixture is field-for-field Codex-shaped (`session_meta`, `event_msg`,
  `response_item`, and `token_count`, including
  `source.subagent.thread_spawn.parent_thread_id` and an `originator` of
  `codex-tui`). A later de-identified fixture preserves the same envelope
  while moving message, reasoning, tool call, and tool result items into
  `history_mutation.payload.items[]`. These fixtures identify TraeX as a Codex
  format fork with producer-specific transcript extensions, not a fully
  independent archive format.
- **Usage and cost:** `token_count` records carry the Codex fields. Newer
  rollouts can instead write the same per-response usage shape at
  `token_usage_record.payload.usage`. Both paths use Codex normalization,
  mirror detection, and catalog pricing, and retain reasoning output. The
  record deduplication key includes `response_id` when present, so equal
  counts for different responses remain distinct.
  `cache_creation_input_tokens` is unread on purpose; the only capture has 0
  and no source shows whether it sits inside `input_tokens`. Empty usage
  objects leave the response available for a later valid record.
- **Agentsview:** `internal/parser/codex/traex.go` relabels the shared Codex
  parser (`internal/parser/codex/codex.go`,
  `internal/parser/codex/codex_provider.go`) onto the `traex:` ID namespace,
  and `internal/sync` gates the format-shaped branches on
  `isCodexFormatAgent`. The `session_index.jsonl` and S3 branches stay
  Codex-only because TraeX writes no index file and has no archive layout.
- **Archive projection (2026-09-04):** Rechecked `relabelCodexResultAsTraeX` in
  `internal/parser/codex/traex.go`: the shared Codex parser produces the same
  unmarked legacy notification rows. Transcript-only archive copies apply the
  same pre-version-100 user-row removal as Codex.

## Augure Code (`augure-code`)

- **Format:** Codex-compatible rollout JSONL under a dated `YYYY/MM/DD` tree at
  `~/.augure/sessions` (one home-relative root on all platforms). Newer
  rollouts add a top-level `ordinal` on every record; older files omit it. The
  `event_msg:thread_settings_applied` record carries the applied
  `model`/`reasoning_effort`/provider id, while `turn_context` remains the
  parser's model source. No `archived_sessions/` directory, `history.jsonl`,
  or `session_index.jsonl` sidecar has been observed under `~/.augure`.
- **Evidence:** `no-public-source`.
- **Upstream:** Augure publishes no producer source; https://augureai.ca was
  checked 2026-09-11 and offers no public repo. The equivalence to Codex rests
  on local Augure CLI 1.0.2-1.0.6 rollouts with `originator: "codex-tui"`,
  `rate_limits.limit_id: "codex"`, Codex field shapes throughout
  (`session_meta`, `response_item`, `event_msg:token_count`, `turn_context`),
  plus Augure's own `legacy_migration.json` documenting a one-time import from
  a stock `~/.codex` layout, which identifies it as a fork of the evidenced
  codex-rs recorder rather than an independent format. A de-identified rollout
  is retained as a fixture. The companion `~/.augure/state_5.sqlite` and
  `thread_history_1.sqlite` projection databases are redundant for parsing and
  are deliberately not consumed; their `_sqlx_migrations` bookkeeping tables
  are not format markers.
- **Usage and cost:** `token_count` records carry the Codex fields, so
  normalization follows the Codex entry. Models observed are proprietary
  Augure slugs (`ossington-5`, `ossington-4-1`, `rosedale-1`) absent from the
  pricing catalog, so their events price as unpriced until catalog coverage
  appears.
- **Agentsview:** `internal/parser/codex/augure.go` relabels the shared Codex
  parser (`internal/parser/codex/codex.go`,
  `internal/parser/codex/codex_provider.go`) onto the `augure-code:` ID
  namespace, and `internal/sync` gates the format-shaped branches on
  `isCodexFormatAgent`. The `session_index.jsonl` and S3 branches stay
  Codex-only because Augure Code writes no index file and has no archive
  layout.
- **Archive projection (2026-09-13):** Augure Code sessions share the Codex
  unmarked-notification shape, so the archive curation user-row removal that
  covers Codex and TraeX also covers `augure-code`.

## Open Interpreter (`open-interpreter`)

- **Format:** Codex rollout JSONL under a dated `YYYY/MM/DD` tree at
  `~/.openinterpreter/sessions`, plus the flat `archived_sessions` directory.
  `INTERPRETER_HOME` replaces `~/.openinterpreter`; the fork deliberately
  ignores `CODEX_HOME`. Records carry a top-level `ordinal`, and rollouts add
  `world_state` snapshots, `event_msg:item_completed` items, and
  `session_meta` fields such as `session_id`, `runtime_workspace_roots`, and
  `history_mode: "paginated"`. The parser reads the same `session_meta`,
  `turn_context`, `response_item`, and `event_msg` records as Codex and skips
  the rest without counting them as malformed. A failed turn ends in
  `task_complete` with an `error` object and no assistant message.
- **Evidence:** `source`.
- **Upstream:** Clone `https://github.com/openinterpreter/openinterpreter.git`
  at `771f9ef1e8a04db21f3c0925aa6df24f32339916` (checked 2026-11-07). The
  [home directory resolver](https://github.com/openinterpreter/openinterpreter/blob/771f9ef1e8a04db21f3c0925aa6df24f32339916/codex-rs/utils/home-dir/src/lib.rs#L25)
  picks `INTERPRETER_HOME` or `~/.openinterpreter`, the
  [rollout crate](https://github.com/openinterpreter/openinterpreter/blob/771f9ef1e8a04db21f3c0925aa6df24f32339916/codex-rs/rollout/src/lib.rs#L84)
  names the `sessions` and `archived_sessions` subdirectories, the
  [rollout line](https://github.com/openinterpreter/openinterpreter/blob/771f9ef1e8a04db21f3c0925aa6df24f32339916/codex-rs/history/src/lib.rs#L277)
  adds the optional `ordinal`, and the
  [rollout item enum](https://github.com/openinterpreter/openinterpreter/blob/771f9ef1e8a04db21f3c0925aa6df24f32339916/codex-rs/history/src/rollout_payload.rs#L48)
  defines `world_state`. The
  [product identity](https://github.com/openinterpreter/openinterpreter/blob/771f9ef1e8a04db21f3c0925aa6df24f32339916/codex-rs/product-info/src/lib.rs#L3)
  names the `interpreter` command used for resume. A rollout from Open
  Interpreter 0.0.59 attached to agentsview issue 2745 has
  `originator: "codex-tui"` and the Codex record shapes.
- **Usage and cost:** Each model response persists both a `token_count` event
  and a `token_usage_record` with the same per-response usage. The shared
  Codex parser counts the record and skips its matching `token_count`. Open
  Interpreter targets open models through third-party providers. The sample
  used `glm-5.2`. Slugs absent from the pricing catalog stay unpriced.
- **Agentsview:** `internal/parser/codex/openinterpreter.go` relabels the shared
  Codex parser (`internal/parser/codex/codex.go`,
  `internal/parser/codex/codex_provider.go`) onto the `open-interpreter:` ID
  namespace, and `parser.IsCodexFormatAgent` gates the Codex-format branches
  in sync, archive rebuilds, and the PostgreSQL mirror. The fork writes
  `session_index.jsonl`, but thread titles from it are read for Codex only, so
  Open Interpreter sessions are titled by their first prompt. S3 import and
  raw capture also stay Codex-only. Fixture:
  `internal/parser/testdata/openinterpreter/rollout_session.jsonl`, covered by
  `TestOpenInterpreterProviderParsesRollout`.

## Augure Desktop v3 (`augure-desktop`)

- **Format:** Hermes Agent state.db schema at `~/.augure-desktop/state.db`
  (`sessions`, `messages`, `messages_fts*`, `session_model_usage`,
  `session_turn_leases`, `gateway_routing`, `async_delegations`,
  `compression_locks`, `system_prompts`, `state_meta`, `schema_version`) plus
  the `sessions/` transcript sibling. Timestamps are REAL epoch seconds;
  observed rows carry `source = "desktop"`. Hermes-style
  (`20260910_075655_ca54ab`) and UUID session ids coexist in one store.
- **Evidence:** `no-public-source`.
- **Upstream:** The app is closed and publishes no producer source; it was
  checked 2026-09-11. Its `install-stamp.json` names branch
  `release/desktop-v3-candidate`, commit `d419438f`, built 2026-09-09 (Augure
  Desktop 3.0.0-beta.7). The data root comes from the bundled
  `hermes_constants.py`: `DEFAULT_HERMES_HOME_DIRNAME = ".augure-desktop"`,
  `DEFAULT_HERMES_HOME_DIRNAME_WINDOWS = "augure-desktop"`,
  `LEGACY_HERMES_HOME_DIRNAME = ".hermes"`, plus a 340-file `hermes_*` Python
  runtime in the app bundle, identifying a Hermes Agent fork. The fork's
  `schema_version` was 26 the same day stock `~/.hermes/state.db` measured 30:
  same table family, independent version lines. The fork marker is the store's
  own root name (`.augure-desktop` / `%LOCALAPPDATA%\augure-desktop`), never
  the schema shape or `schema_version` number.
- **Usage and cost:** the state DB's own authoritative session columns
  (`input_tokens`, `output_tokens`, cache columns, `reasoning_tokens`,
  `estimated_cost_usd`, `actual_cost_usd`, `cost_status`, `cost_source`),
  decoded exactly like stock Hermes: `actual_cost_usd` 0 (SQL 0, not NULL) is
  a present-zero, estimated 0 does not masquerade as $0. Models observed are
  proprietary Augure slugs (`ossington-5`), absent from the pricing catalog,
  so their events price as unpriced until catalog coverage appears.
- **Agentsview:** `internal/parser/hermes/augure_desktop.go` relabels the shared
  Hermes provider (`internal/parser/hermes/hermes.go`,
  `internal/parser/hermes/hermes_provider.go`) onto the `augure-desktop:` ID
  prefix through the `hermesProviderSpec` seam; `internal/sync` treats it like
  Hermes for fingerprint-hash freshness and provider fingerprint file info.
  The default roots are marker-named, which keeps default discovery disjoint
  from Hermes without a runtime gate; explicitly configured roots are accepted
  as given (TraeX precedent). Remote sync is excluded for the same
  raw-state.db/WAL reasons the registry entry documents.

## GitHub Copilot CLI (`copilot`)

- **Format:** Flat session JSONL or a session directory containing
  `events.jsonl`.

- **Evidence:** `documentation`.

- **Upstream:** The public
  [Copilot CLI repository](https://github.com/github/copilot-cli) at
  `fd24cea5cb11da4e630485ff2d9269318b8c2a4e` and
  [Copilot CLI session-data documentation](https://docs.github.com/en/copilot/concepts/agents/copilot-cli/chronicle)
  were checked 2026-07-19. GitHub documents complete per-session files under
  `~/.copilot/session-state/` and the derived `~/.copilot/session-store.db`,
  including reindex behavior, but not the event or database schema. The
  [configuration-directory reference](https://docs.github.com/en/copilot/reference/copilot-cli-reference/cli-config-dir-reference)
  further identifies `events.jsonl` and workspace artifacts. No
  producer-side serializer is public. For independent legacy CLI and sibling
  Copilot-store observations, clone
  `https://github.com/getagentseal/codeburn.git` at
  `3472885629c41725b40c19c0780ecce148b067bf` and inspect its
  [Copilot format notes](https://github.com/getagentseal/codeburn/blob/3472885629c41725b40c19c0780ecce148b067bf/docs/providers/copilot.md)
  and
  [parser](https://github.com/getagentseal/codeburn/blob/3472885629c41725b40c19c0780ecce148b067bf/src/providers/copilot.ts).

- **Working directory:** `data.context.cwd` on `session.start`; subagent
  sessions inherit the parent's.

- **Subagents:** Reverified 2026-12-14 against local Copilot CLI 1.0.81-9
  through 1.0.125-2 recordings and the read-only session store. A
  `subagent.started` event precedes the child's messages. Its top-level
  `agentId` identifies the child's messages, tools, model changes, and
  receipts. `data.toolCallId` matches the launching `task` request.
  `data.agentDisplayName` and `data.model` describe the child. AgentsView
  stores each child with messages as `copilot:<session>:subagent:<agentId>`
  and links it to the launching tool. All share the same transcript and resume
  the original conversation. Data version 231 reparses available Copilot
  sources in place. If a pin cannot stay on the parent after the split, the
  original transcript and pins remain in Trash.

- **Skills:** Reverified 2026-12-17 against local Copilot CLI 1.0.35 through
  1.0.129-2 recordings. Agent-invoked skills emit an `assistant.message` tool
  request with `name: "skill"` and `arguments.skill` (stringified JSON or
  object), followed by `tool.execution_complete` (with top-level `id` and
  `data.toolCallId`) and a `skill.invoked` or `skill.invoked_ref` event whose
  top-level `parentId` matches that completion event's `id` and whose
  `data.name` matches `arguments.skill` (older recordings through 1.0.45 omit
  `data.trigger`; later recordings emit `data.trigger: "agent-invoked"`).
  Subagent invocations carry the child's top-level `agentId`. User-invoked
  slash commands emit standalone `skill.invoked` (with `data.content`) or
  `skill.invoked_ref` (metadata-only with `contentId`/`contentLength`) with
  `data.trigger: "user-invoked"` and no `skill` tool call. Delivery records
  (`skill.context_delivered_ref` and synthetic `user.message` rows with
  `data.source` starting with `skill-` or content starting with
  `<skill-context`) follow an invocation and are ignored. AgentsView sets
  `SkillName` on explicit `skill` tool calls, correlates paired
  `skill.invoked` and `skill.invoked_ref` events by `parentId` without
  double-counting (backfilling `SkillName` when the tool request omits
  `arguments.skill`), and stores standalone names and event times on the next
  prompt or reply. These uses add no transcript rows or tool executions. Data
  version 237 reparses available Copilot CLI sources in place.

- **Subagent usage:** Store rows identify the child by `agent_id`. Requests
  without a matching child and shutdown-only totals stay on the parent.
  Receipts can precede their messages, so AgentsView compares output by model
  for each owner without a time cutoff. When ownership is ambiguous, it
  compares the whole transcript instead. Shutdown cost includes children.
  AgentsView subtracts the children's recorded `total_nano_aiu` (store) or
  `data.usage.copilotUsage.totalNanoAiu` (receipts) from the parent when
  assigning those charges. A later receipt or store request, or child charges
  above the shutdown total, invalidates the split cost but not the tokens.

- **Usage and cost:** Per-call store rows take precedence over
  `session.usage_record` receipts and replace all shutdown token rollups. A
  receipt precedes its reply, which is included in its recorded output.
  Shutdown token rows before the first usable receipt are summed, just as in
  sessions without receipts. Shutdowns written after that receipt are
  cumulative snapshots of what receipts already record, so their token rows
  are dropped. See the published schema evidence below. Receipts preserve each
  request's timestamp, input, output, cache-read, cache-write, and reasoning
  tokens. Without per-call usage, shutdown metrics supply totals, then known
  per-message output is the fallback. Known-model tokens use catalog
  estimates. A usable receipt after the latest reported-cost shutdown clears
  that stale cost when receipts supply the per-call usage or the session has
  linked subagents.

- **Resumed charges:** `data.totalNanoAiu` on `session.shutdown` is cumulative
  and covers work up to that event's position in the file. Without store rows
  or receipts, and when the latest charge has model rows, a parent reply with
  output or an uncharged shutdown's token rows after it turn the single
  `copilot-reported` cost into one `exact` cost per covered token row, with
  source `copilot-settled`. Each charged shutdown's rows get the increase over
  the previous charge. Earlier totals are capped at later ones, so the rows
  add up to the latest total. Each row's estimated cost in the embedded
  catalog determines its share of the increase. If any row can't be priced,
  AgentsView weights all rows by input, output, cache-read, and cache-write
  token counts. If all weights are zero, it splits the increase evenly. Later
  replies and later uncharged shutdowns keep catalog estimates. A shutdown
  that repeats the previous charge without model rows keeps its breakdown. If
  the latest charge has no usable model rows, its total stays as the single
  `copilot-reported` cost, which suppresses catalog estimates for the whole
  session, later usage included. A later subagent reply alone leaves the
  parent's `copilot-reported` cost in place. With store rows or receipts, later
  replies never settle the charge; the next charged shutdown includes them.
  Verified 2026-12-22 against the generated types in the published
  [Copilot SDK 1.0.34 package](https://registry.npmjs.org/@github/copilot-sdk/-/copilot-sdk-1.0.34.tgz)
  (SHA1 `9ed6badff2f79aeea7c0a8f6c439c1a281070c73`): `ShutdownData`
  describes its `totalNanoAiu` as "Session-wide accumulated nano-AI units
  cost", and `ShutdownModelMetric` has an optional, experimental
  `totalNanoAiu`, "Accumulated nano-AI units cost for this model".

- **Session output totals:** With store rows or receipts, the session total
  counts the usage rows plus uncovered replies. Without them or subagents, it
  is the larger of the reply counts (`data.outputTokens`) added up and the
  shutdown output plus later replies not covered by a shutdown. A shutdown
  with usable model rows covers all earlier parent and subagent replies. With
  subagents, those rows belong to the parent, which counts them plus its
  uncovered replies, and each subagent session counts only its own uncovered
  replies. Data version 279 reparses available Copilot CLI sources in place
  for these totals and resumed charges.

- **Receipt schema:** Reverified 2026-10-31 against the published
  [Copilot CLI 1.0.105 Linux x64 package](https://registry.npmjs.org/@github/copilot-linux-x64/-/copilot-linux-x64-1.0.105.tgz)
  (SHA1 `43322d0817b8564afcfe00f3929c00b033bca116`). The embedded schema
  describes `tokenDetails` and `totalNanoAiu` as "Session-wide accumulated"
  and `accountingSnapshot` as "captured atomically with receipt watermarks".
  It defines `session.usage_checkpoint` for "reconstructing aggregate
  accounting on resume". It defines `session.usage_record` with
  `data.usage.model` and token fields under `data.usage`: `inputTokens`,
  `outputTokens`, `cacheReadTokens`, `cacheWriteTokens`, and
  `reasoningTokens`. Fresh input subtracts cache reads and writes. Receipts
  use request pricing and their event timestamp without a message ordinal.
  Data version 163 reparses available Copilot CLI sources in place without
  changing session or source identities.

- **Agentsview:** `internal/parser/copilot/copilot.go` and
  `internal/parser/copilot/copilot_provider.go`. Reverified 2026-07-28 against
  local Copilot CLI 1.0.76-0 transcripts: `tool.execution_start` and
  `tool.execution_complete` carry the same `data.toolCallId` and independent
  RFC3339 `timestamp` values, providing an exact execution interval even when
  the next user message arrives after a long resumed-session idle gap.
  Reverified 2026-09-04 against current local transcripts: an
  `assistant.message` can carry `data.model` and `data.outputTokens` when no
  usable `session.shutdown` metrics are present.

- **Tool calls (2026-12-22):** The Copilot SDK's generated
  [`ToolExecutionCompleteData`](https://github.com/github/copilot-sdk/blob/8db76d4eb77d3e26f4df8ae3d86d2d51cac086d2/nodejs/src/generated/session-events.ts)
  at `8db76d4eb77d3e26f4df8ae3d86d2d51cac086d2` defines `result.content` as
  potentially truncated text for the model, optional `result.detailedContent`
  as the fuller display text, and `error.message` for failures. A tool list
  logged by CLI 0.0.365 in
  [copilot-cli#693](https://github.com/github/copilot-cli/issues/693) defines
  `create` as creating a new file from `path` and `file_text`.
  [copilot-cli#4327](https://github.com/github/copilot-cli/issues/4327) shows
  CLI 1.0.78-2 streaming `apply_patch` input as a raw patch string.

- **Session names (2026-09-30):** A directory session's `workspace.yaml` carries
  `name: <text>` and `user_named: <bool>`. The Copilot CLI
  [changelog](https://github.com/github/copilot-cli/blob/8dfa6009c4a04b3a22a5ca4a7c36a056edd718dd/changelog.md)
  at `8dfa6009c4a04b3a22a5ca4a7c36a056edd718dd` documents user naming
  through `--name`, `/session rename`, and its `/rename` alias, and says
  `/session rename` without an argument generates a name. The Copilot SDK's
  generated
  [`SessionWorkspacesGetWorkspaceResult`](https://github.com/github/copilot-sdk/blob/a2b2c18eb5a20417fc613eaaa93199f55ad22ea4/java/sdk/src/generated/java/com/github/copilot/generated/rpc/SessionWorkspacesGetWorkspaceResult.java)
  at `a2b2c18eb5a20417fc613eaaa93199f55ad22ea4` describes `user_named` as
  whether the user chose the name, and public `workspace.yaml` files show both
  keys. No local Copilot session was available to check. Agentsview uses the
  name as the session name whether the user chose it or Copilot generated it.
  The first message falls back to the name only when the session has no user
  message. Copilot writes `name` as a YAML scalar, so a name containing a
  colon is quoted and a multi-line name uses a block scalar such as `|-`
  ([#4383](https://github.com/kenn-io/agentsview/issues/4383)). Agentsview
  decodes the file as YAML and turns line breaks in the name into spaces. If
  the YAML is unreadable or the name is blank, the session has no name. Data
  version 276 reparses available Copilot CLI sources in place.

- **Store evidence:** Reverified 2026-09-10 against the published Copilot CLI
  1.0.83
  [native package](https://registry.npmjs.org/@github/copilot-darwin-arm64/-/copilot-darwin-arm64-1.0.83.tgz)
  (SHA1 `8b8f67a38e893b61e6cef9c011a6fe22d8fdcd4d`). Native tracking writes
  one usage row per model call, including multiple calls in one turn. Store
  rows therefore use request pricing without a message ordinal. The native
  emitter supplies ISO timestamps. A controlled SQLite writer lock rejected an
  earlier usage insert; a later insert succeeded, and flush did not replay the
  failed insert. A maximum row timestamp is not proof of complete transcript
  coverage. The package's embedded schema and tracking handoff confirm the
  queried token fields and explicit event timestamp.

- **Optional store schema:** Reverified 2026-09-10 against the published
  [Copilot CLI 1.0.60 package](https://registry.npmjs.org/@github/copilot/-/copilot-1.0.60.tgz)
  (SHA1 `8c3a6ae7f9b98986092a9adcb6a2e4d42d915ae3`). Its `app.js`
  initializes session-store schema version 4 without `assistant_usage_events`.
  Running that initialization SQL in isolated SQLite reproduced the missing
  table. A store without the required usage schema leaves transcript and
  shutdown usage available. Missing or incomplete usage schemas are cached as
  empty usage for the current SQLite state. Reverified 2026-09-10 with
  isolated syncs of 8 and 800 sessions: metadata-only writes do not reparse
  transcripts, unchanged states reuse the cached result while the store is
  locked, and a completed schema imports new usage for only the affected
  session.

- **Store refresh:** Store database and WAL writes participate in incremental
  sync cutoff filtering without changing session activity timestamps. Parent
  directory timestamps and available file change times also retain deleted or
  replaced stores whose mtimes are old. Non-missing stat errors retain the
  source for worker verification; operational read failures preserve the
  archived result and remain retryable. Reverified 2026-09-10 with isolated
  sync tests for store-only writes in both journal modes, deletion,
  replacement with an older mtime, database/WAL stat errors, and a lock
  followed by a retry without another store write.

- **Store marker capture:** Reverified 2026-09-10 with isolated SQLite writes
  and connection closes. WAL cleanup racing a marker read can leave usage
  readable while the marker capture fails. Failed captures remain retryable;
  only a confirmed missing database uses the absent-store fingerprint. Parser
  regressions cover failed database/WAL captures, recovery, and an absent
  store.

- **Store accounting:** For sessions starting June 1, 2026 or later, observed
  store tokens replace shutdown token estimates. The latest shutdown reported
  cost remains authoritative; store tokens use catalog estimates, not inferred
  invoice prices. Overlapping transcript output contributes only its positive
  per-model excess over store output. This is a lower bound: extra store-only
  calls can mask missing output, and missing input or request bands cannot be
  recovered. A recovered row replaces that excess without adding it twice.

- **Store refresh:** The native usage insert leaves `sessions.updated_at`
  unchanged. Its `(session_id, id)` usage index supports per-session
  maximum-ID lookups. Agentsview hashes changed sessions' usage rows once per
  store update and reuses unchanged transcript hashes across provider and
  engine restarts. Session timestamps still come from the transcript. Startup
  rebuilds store hashes; runtime refresh follows appends and latest-row
  removal. Historical edits below an unchanged maximum ID wait for a new
  engine or CLI sync.

## Gemini CLI (`gemini`)

- **Rewinds:** When someone rewinds a session,
  [Gemini CLI](https://github.com/google-gemini/gemini-cli/blob/2c4e541/packages/core/src/services/chatRecordingService.ts)
  leaves the old records in the file and adds one with a `$rewindTo` field.
  That field holds the ID of the first record to drop, and every record after
  it is dropped too.

- [File processing](https://github.com/google-gemini/gemini-cli/blob/acae7124bdd849e554eaa5e090199a0cf08cd782/packages/core/src/utils/fileUtils.ts#L602-L610)
  emits image parts with `inlineData.mimeType`. The
  [Gen AI part format](https://github.com/googleapis/js-genai/blob/main/src/types.ts)
  also allows `fileData.mimeType`. A user turn with `functionResponse`
  carries tool output.

- **Format:** Project chat recordings written as JSONL, with older JSON
  recordings also accepted.

- **Evidence:** `source`.

- **Upstream:** Clone `https://github.com/google-gemini/gemini-cli.git` at
  `acae7124bdd849e554eaa5e090199a0cf08cd782`; see
  [chatRecordingService.ts](https://github.com/google-gemini/gemini-cli/blob/acae7124bdd849e554eaa5e090199a0cf08cd782/packages/core/src/services/chatRecordingService.ts)
  and
  [session management](https://github.com/google-gemini/gemini-cli/blob/acae7124bdd849e554eaa5e090199a0cf08cd782/docs/cli/session-management.md).

- **Subagents:** Gemini CLI writes each subagent's recording to
  `tmp/<project>/chats/<parent>/<id>.jsonl`; see
  [chatRecordingService.ts](https://github.com/google-gemini/gemini-cli/blob/2c4e541/packages/core/src/services/chatRecordingService.ts).
  Agentsview takes the subagent's session ID from the recording and its
  parent's ID from the `<parent>` directory name.

- **Working directory:** The path in `projects.json` whose name or SHA-256 hash
  matches the recording's `tmp/<project>/` folder. When no mapping exists, the
  last stored path is kept, or the field is empty if none was stored.

- **Usage and cost:** Message usage stores input, output, cached, thoughts,
  tool, and total tokens derived from Gemini API usage metadata.
  [`recordMessageTokens`](https://github.com/google-gemini/gemini-cli/blob/153967b395520a79fb9c1839eaa47c0fb73764c0/packages/core/src/services/chatRecordingService.ts#L1171)
  saves the counts of one request, and
  [Gemini's own totals](https://github.com/google-gemini/gemini-cli/blob/153967b395520a79fb9c1839eaa47c0fb73764c0/packages/core/src/telemetry/uiTelemetry.ts#L237-L246)
  add them up. `input` includes `cached`, so Agentsview subtracts it. The
  context size is `input`. Data version 294 replaced an earlier reading of
  these counts as running totals. Model IDs are available; monetary cost is
  catalog-derived.

- **Usage-only records (checked 2026-11-11 at the pinned commit, low
  priority):**
  [geminiChat.ts](https://github.com/google-gemini/gemini-cli/blob/acae7124bdd849e554eaa5e090199a0cf08cd782/packages/core/src/core/geminiChat.ts#L1306-L1322)
  records a thoughts-only or empty reply as a `gemini` message with empty
  `content`, and the queued tokens attach to it. Agentsview stores it as a
  hidden usage-only row.

- **Tool failures:** In
  [tool-executor.ts](https://github.com/google-gemini/gemini-cli/blob/153967b/packages/core/src/scheduler/tool-executor.ts#L471-L662),
  `createErrorResponse` writes `functionResponse.response.error`.
  `createCancelledResult` writes the same field and keeps `output` alongside
  it when the tool produced output before cancellation. `toCancelled` in
  [state-manager.ts](https://github.com/google-gemini/gemini-cli/blob/153967b/packages/core/src/scheduler/state-manager.ts)
  also writes `response.error`.

- **Skills (checked 2026-12-23 at `v0.74.1`):** An `activate_skill` tool call
  names the skill in `args.name`; see
  [activate-skill.ts](https://github.com/google-gemini/gemini-cli/blob/b562fd5bb55fe49ecd85f68a8d96c9e14d81f2a0/packages/core/src/tools/activate-skill.ts#L29-L34).
  Agentsview records it as the call's skill name. Data version 271 reparses
  Gemini sources (`TestGeminiSkillName`).

- **Agentsview:** `internal/parser/gemini/gemini.go` and
  `internal/parser/gemini/gemini_provider.go`; both JSON and JSONL generations
  remain supported. Reverified the pinned recording source on 2026-09-11:
  token metadata is attached separately from message content; its writer emits
  zero defaults when usage arrives. Hosted transport preserves the parser’s
  explicit coverage state, including absent usage and partially populated
  older records, rather than inferring coverage from normalized zero-valued
  keys. The provider-wire-preparation regression is
  `TestSandboxGeminiWirePreservesTokenCoverage`.

- **Session names (2026-09-30):** `saveSummary` records a generated `summary` in
  the recording's metadata, as a top-level JSON field or a
  `{"$set":{"summary":...}}` JSONL record where the latest wins. Gemini CLI
  has no rename command and lists a session under its summary, falling back to
  the first user message. See
  [chatRecordingService.ts](https://github.com/google-gemini/gemini-cli/blob/38700b4b38bf387dafded6c97c3f190d084b49e9/packages/core/src/services/chatRecordingService.ts)
  and
  [sessionUtils.ts](https://github.com/google-gemini/gemini-cli/blob/38700b4b38bf387dafded6c97c3f190d084b49e9/packages/cli/src/utils/sessionUtils.ts)
  at `38700b4b38bf387dafded6c97c3f190d084b49e9`. No local Gemini session was
  available to check. Agentsview uses the summary as the session name. The
  first message falls back to it only when there is no user message.

- **Change detection (checked 2026-10-20):** Gemini reads only chat recordings
  under `tmp/` and the root `projects.json` and `trustedFolders.json`. Any
  other change under a Gemini root is non-data for Gemini, so the nested
  `antigravity`, `antigravity-ide`, and `antigravity-cli` trees never trigger
  a Gemini rescan. A separately configured Gemini root inside one of those
  trees still owns its own recordings.

- **Injected context and typed text (checked 2026-12-22 at `v0.74.1`):** Gemini
  CLI opens a session with a `user` turn that holds
  [`<session_context>`](https://github.com/google-gemini/gemini-cli/blob/b562fd5bb55fe49ecd85f68a8d96c9e14d81f2a0/packages/core/src/utils/environmentContext.ts#L69),
  and a session-start hook can add one that holds
  [`<hook_context>`](https://github.com/google-gemini/gemini-cli/blob/b562fd5bb55fe49ecd85f68a8d96c9e14d81f2a0/packages/cli/src/ui/AppContainer.tsx#L631).
  Its own
  [history view](https://github.com/google-gemini/gemini-cli/blob/b562fd5bb55fe49ecd85f68a8d96c9e14d81f2a0/packages/cli/src/utils/sessionUtils.ts#L697-L711)
  skips records that open with either tag. For an `@file` prompt, `content`
  holds the query as its first part and the file text in
  [later parts](https://github.com/google-gemini/gemini-cli/blob/b562fd5bb55fe49ecd85f68a8d96c9e14d81f2a0/packages/cli/src/ui/hooks/atCommandProcessor.ts#L739-L759).
  The
  [recorder](https://github.com/google-gemini/gemini-cli/blob/b562fd5bb55fe49ecd85f68a8d96c9e14d81f2a0/packages/core/src/core/geminiChat.ts#L601-L618)
  adds `displayContent` with the typed text only when it differs from
  `content`. Agentsview stores a record as a hidden system row when either tag
  wraps all of its text; an opening tag without its closing tag stays a
  prompt. Only when `content` contains `--- Content from referenced files ---`
  does it store `displayContent` as the prompt and the text parts after the
  first in a searchable row with role `tool` and `source_subtype`
  `tool_result`; when `content` has one text part, that row holds the whole
  part. Prompt counts and first messages skip both kinds of row. Records
  without `displayContent` keep their full `content` as the prompt. Reported
  in [#4335](https://github.com/kenn-io/agentsview/issues/4335) and
  [#4336](https://github.com/kenn-io/agentsview/issues/4336) from synthetic
  sessions; no real recording was checked. Data version 249 reparses Gemini
  sources in place (`TestTypedPrompt`, `TestQuotedShellMarkers`).

- **Subagent calls (checked 2026-12-23 at the pinned commit):**
  [tool-names.ts](https://github.com/google-gemini/gemini-cli/blob/acae7124bdd849e554eaa5e090199a0cf08cd782/packages/core/src/tools/tool-names.ts#L191)
  names the subagent tool `invoke_agent`,
  [agent-tool.ts](https://github.com/google-gemini/gemini-cli/blob/acae7124bdd849e554eaa5e090199a0cf08cd782/packages/core/src/agents/agent-tool.ts#L47-L75)
  registers it with `agent_name` and `prompt`, and `recordToolCalls` in
  [chatRecordingService.ts](https://github.com/google-gemini/gemini-cli/blob/acae7124bdd849e554eaa5e090199a0cf08cd782/packages/core/src/services/chatRecordingService.ts#L699-L712)
  keeps each call's name. Agentsview puts it in the `Task` category. No
  recorded call was checked.

- **Read paths (checked 2026-12-23):** `read_file` took `absolute_path` until
  [`f05d937f39`](https://github.com/google-gemini/gemini-cli/commit/f05d937f39188d241b8533193f215b166375704e)
  renamed it to `file_path` on 2025-11-06. Agentsview reads both. No
  recorded `absolute_path` call was checked.

## Gemini Apps (`gemini-apps`)

- **Format:** Google Takeout `My Activity` HTML, normally
  `Takeout/My Activity/Gemini Apps/MyActivity.html`. Each record is an
  `outer-cell` whose `header-cell` holds the product name in
  `<p class="mdl-typography--title">Gemini Apps<br></p>`. The body content
  cell (`content-cell mdl-typography--body-1`) holds, as direct children
  separated by `<br>`, the activity line (`Prompted&nbsp;<prompt>`, with
  further prompt lines after it), the timestamp line, and then the response
  HTML. An empty right-aligned content cell and a caption cell listing
  products follow.
- **Mapping:** each `Prompted` record becomes one session with a user message
  for the prompt and, when the record has a response, one assistant message
  with its visible plain text. Other activity lines count as skipped, and
  cells from other products are ignored. Inline code stays inline text;
  preformatted text keeps authored spaces, tabs, newlines, and backticks.
  Session IDs use the canonical UTC timestamp plus a zero-based occurrence
  index among `Prompted` records sharing that timestamp. Records with other
  timestamps can be inserted or reordered without changing existing IDs; order
  remains a tie-breaker only for exact timestamp collisions.
- **Timestamps:** English rendering such as `Nov 9, 2026, 9:15:42 PM PST`, with
  a plain or narrow no-break space before `AM`/`PM`. The zone is an
  abbreviation for the account's zone when the export ran, so a summer
  abbreviation can label a winter record. When the importing machine's zone
  uses the same abbreviation in the record's year, its offset wins; this
  resolves abbreviations such as `IST` and `CST` that name different zones in
  different countries. Otherwise the fixed US and UTC/GMT names and complete
  `GMT±H`, `GMT±HH`, `GMT±H:MM`, and `GMT±HH:MM` forms apply. Unknown
  abbreviations, malformed zones, declared non-English documents, and
  date-and-clock lines in other renderings fail the whole import before any
  session is written, and the error tells the user to rerun with `TZ` set. The
  zone comes from `timeutil.LocalLocation`, which honors `TZ` on every platform.
  A record with more than one line matching the timestamp format is counted
  as an error, because a prompt can contain such a line and the markup does not
  mark which one is metadata.
- **Evidence:** `no-public-source`.
- **Upstream:** Google publishes no schema for this HTML; public references were
  searched 2026-08-01 and again 2026-11-12. Two independent parsers of real
  exports agree on the cell layout:
  [`google_takeout_parser` `_parse_activity_div`](https://github.com/purarue/google_takeout_parser/blob/aebb2dcade4b9156c59ea04a4ced6063dc209c82/google_takeout_parser/parse_html/activity.py#L271-L330)
  and its recorded
  [`My Activity` fixture](https://github.com/purarue/google_takeout_parser/blob/aebb2dcade4b9156c59ea04a4ced6063dc209c82/tests/testdata/HtmlTakeout/My%20Activity/Chrome/MyActivity.html)
  show the header title paragraph and the body, right-aligned, and caption
  content cells.
  [`split-gemini-activities-by-chats` `parseContentCell`](https://github.com/spookyrunt/split-gemini-activities-by-chats/blob/2153a01d7fb00f3591a47a1b48d058793be0391d/main.go#L517-L589)
  reads Gemini Apps records as prompt lines, a timestamp line, then response
  nodes, and its
  [timestamp pattern](https://github.com/spookyrunt/split-gemini-activities-by-chats/blob/2153a01d7fb00f3591a47a1b48d058793be0391d/main.go#L45)
  expects zone abbreviations.
  [`parse_html_dt`](https://github.com/purarue/google_takeout_parser/blob/aebb2dcade4b9156c59ea04a4ced6063dc209c82/google_takeout_parser/parse_html/html_time_utils.py#L43-L71)
  documents that the abbreviation reflects the export-time offset. Issue
  [#2947](https://github.com/kenn-io/agentsview/issues/2947) confirmed this
  layout on real `Takeout/My Activity/Gemini Apps/MyActivity.html` exports
  (2026-11-10 and 2026-11-22), including `\u00a0` after `Prompted`, `\u202f`
  before `AM`/`PM`, and skipped non-prompt activities such as `Created`,
  `Cleared`, and `Used`, that the earlier parser written against an assumed
  `<h3>` header layout rejected. Activity labels other than `Prompted` and
  translated vocabulary are not documented; the scrubbed fixture at
  `internal/parser/testdata/gemini-apps/MyActivity.html` follows the layout
  above.
- **Usage and cost:** Takeout activity records expose no authoritative token,
  cache, reasoning, credit, or monetary-cost fields to Agentsview.
- **Agentsview:** `internal/parser/webchat/gemini_apps_takeout.go` and
  `internal/importer/gemini_apps.go`; the CLI-only import path does not affect
  Gemini CLI discovery or parsing.
- **Chrome Sync format:** gemini.google.com answers batchexecute POSTs to
  `/_/BardChatUi/data/batchexecute` with a `)]}'` prefix, length lines, and
  chunks whose `["wrb.fr", <rpc>, "<payload JSON>", ...]` entry carries the
  result. `MaZiqc` lists chats: payload `[_, cursor, [entry...]]`, entry `[0]`
  is the `c_` chat ID, `[1]` the title, and `[5]` the `[seconds, nanos]`
  update time. `hNvQHb` returns `[turns, cursor, ...]` with turns newest
  first; turn `[0]` is `[chat, response]`, `[2][0][0]` the prompt, `[3][0]`
  the reply drafts (`[id, [text, ...], ...]`), `[3][3]` the shown draft's ID,
  and the last `[seconds, nanos]` child the turn time. Turn `[1]` names the
  previous turn, not this one. Cursors are base64 text with `+` and `/`. A
  `wrb.fr` entry with a null payload is Gemini refusing the call; Sync counts
  that chat as failed without counting it toward the two-failures stop
  (`TestSyncGeminiRefusedConversationsDoNotEndRound`).
- **Chrome Sync evidence:** `no-public-source`. A read-only probe of a signed-in
  web app (build `boq_gemini-web-uiserver_20261020.01_p0`) on 2026-10-21
  checked the RPC IDs `MaZiqc` and `hNvQHb`, every position above, list and
  turn paging with real cursors, and that the list update time equals the
  newest turn time. Sanitized captures with the real array layout are
  `internal/importer/testdata/gemini_web/`, exercised by
  `TestSyncGeminiCapturedPages` and `TestGeminiRPCPayload`. Gemini publishes
  no schema; RPC names and positions can change with any web app build.
- **Chrome Sync requests:** `internal/importer/browser_requests/gemini-apps.txt`
  names the two RPCs with `chat` and `cursor` parameters. The server never
  sends a request body. `frontend/chrome-extension/gemini_fetch.js` builds
  each RPC's `f.req` argument from those parameters inside the page, adds the
  page's `SNlM0e` request token, and posts through `pageFetch`. The token
  never leaves the page. Signed-out pages have no token, which reads as HTTP
  401\.
- **Pending replies:** A newest turn with no reply text, including a turn with
  only an attachment, is written but its freshness is not recorded, so the
  next Sync fetches it again. This applies only while the chat's list update
  time is within 24 hours of the current time
  (`TestSyncGeminiRefetchesReplyInProgress`,
  `TestSyncGeminiRefetchesAttachmentOnlyTurn`, `TestSyncGeminiPendingWindow`).
- **Identities and history:** User rows carry the turn's response ID and reply
  rows the shown draft ID as source identities. Appends and completed replies
  keep message IDs and pins (`TestSyncGeminiKeepsPinsInPlace`). Another draft,
  a regenerated reply, or a shorter chat replaces the chat and keeps the
  previous version in Trash, also when the stored text is equal
  (`TestSyncGeminiIncrementalAndHistory`,
  `TestSyncGeminiDraftSwitchKeepsHistory`,
  `TestSyncGeminiSameTextDraftSwitchKeepsPins`). Under usage-only storage, a
  chat with fewer messages than stored also keeps a Trash copy when its stored
  replies still match as a prefix
  (`TestSyncGeminiUsageArchiveShorterChatKeepsTrashedCopy`).
- **Chrome Sync evidence limits:** The account probed had no pinned chats, so
  whether pinned chats appear in the default list is unchecked. Attachments,
  images, and Canvas content are not imported. Takeout and Sync sessions use
  different IDs and are not deduplicated. Whether the list update time moves
  when a reply completes is unverified; the 24-hour pending bound keeps a
  reply that never completes from being fetched forever. The live probe
  predates the 2026-11-17 move onto the shared Sync runner; the move was
  verified with synthetic tests and the sanitized captures only.
- **Chrome Sync code:** `internal/parser/webchat/gemini_apps_web.go`,
  `internal/importer/gemini_apps_sync.go`, and
  `frontend/chrome-extension/gemini_fetch.js`.

## Grok Web (`grok-web`)

- **Format:** grok.com REST JSON read by Chrome Sync.
  `GET /rest/app-chat/conversations?pageSize=100` lists chats newest first as
  `{conversations, nextPageToken}`; later pages add `&pageToken=<uuid>`, an
  empty token is rejected with HTTP 400, and the last page omits
  `nextPageToken`. Entries carry `conversationId` (UUID), `title`, and RFC
  3339 `createTime` and `modifyTime`.
  `GET /rest/app-chat/conversations/{id}/responses` returns
  `{responses, inflightResponses}` with every branch in one body. Each
  response has `responseId`, `parentResponseId` (absent on the root), `sender`
  (`human`, `assistant`, `ASSISTANT`, or `model`), Markdown `message`,
  `createTime`, `model`, and `partial`. A failed regeneration is an assistant
  response with an empty `message`.
- **Evidence:** `no-public-source`.
- **Upstream:** xAI publishes no schema for the grok.com web API; public
  references were searched 2026-10-21. A read-only probe of a signed-in web
  app checked 2026-10-21 listed 79 chats (23 with branches, up to 74 responses
  and 287 KB in one unpaged `/responses` body) and compared two branched chats
  with the rendered page: every rendered response lay on the path from the
  newest non-empty leaf, and its older siblings were not shown. Earlier turns
  were not rendered by the virtualized page, so the rule is inferred for them.
  No reply was in progress during the probe, and signed-out responses were not
  observed. Sanitized captures with the real keys and branch structure are
  `internal/importer/testdata/grok_web/`, exercised by
  `TestSyncGrokCapturedPages`. `responses-branched.json` keeps the captured
  branch points but was trimmed on 2026-11-17: two linear prompt-and-reply
  pairs were cut, so the next prompt now follows the reply before them, and
  each array keeps its first entry.
- **Usage and cost:** responses name a `model` but expose no token, credit, or
  monetary-cost fields.
- **Agentsview:** `internal/parser/webchat/grok_web.go` and
  `internal/importer/grok_web_sync.go`. The `grok-web` type is import-only and
  does not affect Grok Build discovery or parsing.
- **Chrome Sync requests:** `internal/importer/browser_requests/grok-web.txt`
  names the first list page, a later list page by `pageToken`, and one chat's
  `/responses`. The extension's `grok-web` entry in
  `frontend/chrome-extension/platforms.js` pins chat IDs and page tokens to
  UUIDs and adds `Accept: application/json` to plain cookie GETs through
  `pageFetch`.
- **Shown branch:** Sync stores the path from the root to the newest response
  with text that has no descendant with text. Failed regenerations are empty,
  so they never end the shown branch (`TestParseGrokWebConversation`,
  `TestSyncGrokCapturedPages`).
- **Pending replies:** A chat with an entry in `inflightResponses`, a `partial`
  response that ends the shown branch, or an empty `partial` reply directly
  below the end of the shown branch is written but its freshness is not
  recorded, so the next Sync fetches it again. A chat with an empty `partial`
  reply below an earlier response of the shown branch is pending too while
  that reply is newer than the end of the shown branch, because that is how a
  regeneration looks while Grok writes it. An older one is a failed
  regeneration the chat has moved past, and one below a branch no longer shown
  does not count. A `partial` response with later turns below it on the shown
  branch is finished history and does not count either. The capture holds a
  failed regeneration that stayed `partial` with no text, so a regeneration
  that fails as the newest response is refetched until the bound below. This
  applies only while the chat's list `modifyTime` is within 24 hours of the
  current time. A missing or unreadable `modifyTime` counts as within that
  window and gives freshness no list marker, so a finished chat with one is
  fetched once (`TestGrokWebPending`, `TestSyncGrokRefetchesReplyInProgress`,
  `TestSyncGrokRefetchesRegeneration`, `TestSyncGrokPendingWindow`,
  `TestSyncGrokUnreadableListTime`).
- **Sign-in:** HTTP 401 and 403 both read as an expired sign-in and end Sync
  (`TestSyncGrokStops`).
- **Identities and history:** Each message carries its `responseId` as the
  source identity. Appends and completed replies keep message IDs and pins
  (`TestSyncGrokIncrementalAndHistory`, `TestSyncGrokCompletionFillsModel`). A
  changed shown branch replaces the chat and keeps the previous version in
  Trash, also when the new branch repeats the stored text.
- **Chrome Sync evidence limits:** The branch rule was checked on two chats.
  Earlier turns were not rendered by the virtualized page, so the rule is
  inferred for them. No reply was in progress and no signed-out response was
  observed during the probe, so the pending rule follows the `partial` and
  `inflightResponses` field names and the sign-in rule follows the HTTP status
  codes. `/responses` was not seen to page: the largest body held 74 responses
  and 287 KB. Whether `modifyTime` moves when a reply completes is unverified;
  the 24-hour pending bound keeps a reply that never completes from being
  fetched forever. Reasoning steps, attachments, images, search results, and
  workspaces are not imported. The live probe predates the 2026-11-17 move
  onto the shared Sync runner; the move was verified with synthetic tests and
  the sanitized captures only.

## Grok Build (`grok`)

- **Account CSV export (observed 2026-11-06):** A user-supplied xAI unified
  usage export has `Billing Item ID`, `Event Time`, `Product`,
  `Charge Category`, `Usage Type`, `Principal Type`, `Principal ID`, `Usage`,
  `Pricing Currency`, `Pricing Contracted`, `Model`, and `User Email` columns.
  This is observed export evidence, separate from the native session format
  below. Synthetic examples are tested in `internal/xaiusage/csv_test.go`.
  `Usage` is a JSON object of string-valued integer counters. Observed names
  include `Prompt text tokens`, `Cached prompt text tokens`,
  `Completion text tokens`, and the hyphenated forms `prompt-text-tokens`,
  `cached-prompt-text-tokens`, `completion-text-tokens`, and
  `cache-write-text-tokens`. Missing counters mean zero. Account counters may
  aggregate many requests and are preserved without the native request-level
  plausibility cap. `Event Time` is RFC3339; `Pricing Contracted` is a decimal
  USD amount, including authoritative zero for included usage. Products
  observed are `grok-build`, `grok-bot`, and `cursor`. Grok models can be
  blank. Billing IDs identify account events, with no native session or
  request identity for cross-source reconciliation. Unknown per-request
  context sizes keep cache savings estimates at base model rates.
  `agentsview usage grok` imports these events without reconstructing
  conversations or inferring models.

- **Format:** Workspace-scoped session directories containing `summary.json`, a
  derived `chat_history.jsonl` model-message cache, and an authoritative
  `updates.jsonl` stream of timestamped ACP and xAI session notifications.

- **Compaction (reverified 2026-11-12):** A compaction appends a
  `compaction_checkpoint` record to `updates.jsonl`, writes
  `compaction_checkpoints/<id>.json`, and replaces `chat_history.jsonl` with
  the compacted history. The pinned
  [chat rebuild reducer](https://github.com/xai-org/grok-build/blob/2bdd1d6a6369de0e8c68132ea4539e9abd9e14a8/crates/codegen/xai-grok-shell/src/session/storage/mod.rs#L256-L620)
  truncates the cache at each checkpoint, so only `updates.jsonl` keeps the
  turns before it. The
  [compacted history](https://github.com/xai-org/grok-build/blob/2bdd1d6a6369de0e8c68132ea4539e9abd9e14a8/crates/codegen/xai-chat-state/src/compaction_utils.rs#L920-L1000)
  opens with the system prompt, a user-info `compaction_meta` row, the
  carried user query, and recent messages, then the summary row. That row is
  the `compaction_meta` row whose text starts with the
  [continuation preamble](https://github.com/xai-org/grok-build/blob/2bdd1d6a6369de0e8c68132ea4539e9abd9e14a8/crates/codegen/xai-chat-state/src/compaction_utils.rs#L811-L819);
  the checkpoint file's `compacted_history` holds the same rows. Agentsview
  rebuilds each pre-checkpoint segment from `updates.jsonl` with the reducer's
  turn rules: a switch between user and agent output closes the open item, and
  a finished tool call closes the agent item before its result. Unlike the
  reducer, it keeps `agent_thought_chunk` text as thinking. It names calls
  from `_meta["x.ai/tool"].name`, because later updates replace `title` with
  display text. Chunks marked `hostTurn` close the open items, and user chunks
  marked `syntheticPrompt` are dropped. Each checkpoint becomes a compact
  boundary carrying its summary. The replayed prefix before the summary row in
  `chat_history.jsonl` is dropped when the stream supplied those turns. Local
  sessions written from 2026-09-20 to 2026-11-12 match this shape: 11
  compacted sessions with up to 8 checkpoints each, every checkpoint file
  present, and only the latest compaction's rows in `chat_history.jsonl`.
  Sessions do not record the Grok Build version that wrote them. A fresh
  session from Grok Build 1.0.77, the latest stable release on 2026-11-12,
  compacted twice with `/compact`, matches the same shape and parses to 23
  rows with 2 boundaries. The `syntheticPrompt` marker was observed in the
  older sessions and is absent from the pinned source.

- **Rebuilt models and web searches (observed 2026-11-12):** Agent output in
  `updates.jsonl` carries no model. Each turn's `turn_completed` record names
  its model as the one key of `usage.modelUsage`, such as `grok-4.7-build`,
  the name `chat_history.jsonl` writes as `model_id`. Agentsview stamps that
  model on the turn's rebuilt assistant rows, including rows before a
  checkpoint the turn ran across. User chunks carry `_meta.modelId` without
  the `-build` suffix, so it is not used. In local sessions, 310 of 311 turns
  name one model; a turn naming several leaves its rows without one. A backend
  web search starts with title `Web search:` and `rawInput`
  `{"variant":"WebSearch","backend":true}`; its query arrives in the finished
  update's `rawOutput.action`. Agentsview rebuilds it as `web_search` with
  that action as input, as `chat_history.jsonl` records it.

- **Archive writes:** Later records change rows an earlier sync stored: a result
  pairs onto a stored call, and a compaction renumbers rebuilt rows. A Grok
  parse with every source file present therefore replaces the stored
  transcript. A parse missing `chat_history.jsonl`, `updates.jsonl` after a
  compaction, or a needed checkpoint file appends instead and keeps the
  archived rows.

- **Tool rows:** Assistant rows keep their calls in `tool_calls` and add a
  rendered block per call to the row text, as Claude rows do. Results pair
  onto their calls by `tool_call_id`. This matches the Claude and Codex
  layout, so Grok emits no standalone tool-role rows.

- **Evidence:** `source`.

- **Upstream:** Clone `https://github.com/xai-org/grok-build.git` at
  `d71f6e0c1f5acc5469e503e192fe14824e6f8c90`. The
  [session guide](https://github.com/xai-org/grok-build/blob/d71f6e0c1f5acc5469e503e192fe14824e6f8c90/crates/codegen/xai-grok-pager/docs/user-guide/17-sessions.md)
  identifies `updates.jsonl` as the authoritative conversation log. The
  [storage reducer](https://github.com/xai-org/grok-build/blob/d71f6e0c1f5acc5469e503e192fe14824e6f8c90/crates/codegen/xai-grok-shell/src/session/storage/mod.rs)
  rebuilds `chat_history.jsonl` from that stream, while the
  [JSONL adapter](https://github.com/xai-org/grok-build/blob/d71f6e0c1f5acc5469e503e192fe14824e6f8c90/crates/codegen/xai-grok-shell/src/session/storage/jsonl/mod.rs)
  wraps each persisted update in a Unix-second timestamp envelope. The
  [conversation types](https://github.com/xai-org/grok-build/blob/d71f6e0c1f5acc5469e503e192fe14824e6f8c90/crates/codegen/xai-grok-sampling-types/src/conversation.rs)
  confirm that the derived chat rows themselves carry no message timestamps.
  Agentsview maps timestamped `tool_call` and terminal `tool_call_update`
  records to the existing tool-result event model, so Activity can use tool
  completion time. Transcript rows after the last compaction come from
  `chat_history.jsonl`; earlier rows are rebuilt from the stream, as the
  compaction entry below describes.

- **Usage and cost:** Durable `turn_completed` updates may carry per-model
  input, output, cache-read, cache-creation, and reasoning tokens plus
  optional `costUsdTicks` (10^10 ticks per USD), as defined by the
  [notification schema](https://github.com/xai-org/grok-build/blob/d71f6e0c1f5acc5469e503e192fe14824e6f8c90/crates/codegen/xai-grok-shell/src/extensions/notification.rs).
  Agentsview emits one usage event per prompt and model, subtracts cache
  reads from the full input count, and uses reported cost ticks when present.

- **Subagent usage (checked 2026-12-31 in source, no recorded sample):** Grok
  [adds a subagent's usage](https://github.com/xai-org/grok-build/blob/2bdd1d6a6369de0e8c68132ea4539e9abd9e14a8/crates/codegen/xai-chat-state/src/actor/mutations.rs#L473-L493)
  to the prompt that started it only if that prompt is still open. The
  [ledger](https://github.com/xai-org/grok-build/blob/2bdd1d6a6369de0e8c68132ea4539e9abd9e14a8/crates/codegen/xai-chat-state/src/usage.rs#L116-L140)
  counts such calls in `modelCalls` but not in `numTurns`, so the difference
  is how many subagent calls a prompt includes. Agentsview matches it with the
  `subagent_spawned` and `subagent_finished` updates and takes the usage in
  the subagent's own `updates.jsonl` out of the prompt. If `numTurns` or the
  subagent's file is missing, the prompt keeps its full usage. If the archive
  took the subagent's part out before its file was deleted, that stays.

- **Launch classification:** The first-party
  [headless guide](https://github.com/xai-org/grok-build/blob/d92c5b0b8582fda358de1f97446aa74af44a464f/crates/codegen/xai-grok-pager/docs/user-guide/14-headless-mode.md)
  defines prompt flags as non-interactive invocation. The producer
  propagates that startup mode into
  [`PromptContext.is_non_interactive`](https://github.com/xai-org/grok-build/blob/d92c5b0b8582fda358de1f97446aa74af44a464f/crates/codegen/xai-grok-shell/src/session/acp_session_impl/spawn.rs#L936-L944),
  whose
  [schema](https://github.com/xai-org/grok-build/blob/d92c5b0b8582fda358de1f97446aa74af44a464f/crates/codegen/xai-grok-agent/src/prompt/context.rs#L145-L150)
  identifies headless, SDK, stdio, and generic ACP execution. Its
  [default implementation](https://github.com/xai-org/grok-build/blob/d92c5b0b8582fda358de1f97446aa74af44a464f/crates/codegen/xai-grok-agent/src/prompt/context.rs#L177-L199)
  defaults false for interactive or older contexts. The
  [persistence implementation](https://github.com/xai-org/grok-build/blob/d92c5b0b8582fda358de1f97446aa74af44a464f/crates/codegen/xai-grok-shell/src/session/acp_session.rs#L1384-L1404)
  writes that context to the same session directory as
  `prompt_context.json`, and the
  [spawn call](https://github.com/xai-org/grok-build/blob/d92c5b0b8582fda358de1f97446aa74af44a464f/crates/codegen/xai-grok-shell/src/session/acp_session_impl/spawn.rs#L1049-L1055)
  supplies it. Agentsview retains an explicit true value in a valid,
  session-associated file as `session_kind=non-interactive` and assigns
  parentless runs with no existing relationship to Subagents. Reverified
  2026-10-08 against the prompt-context parser and sync fixtures; automation
  requires script evidence rather than non-interactive launch mode.

- **Agent messages (checked 2027-01-01):** `chat_history.jsonl` writes completed
  subagent reports and peer agent handoffs as `role: "user"` rows with
  `synthetic_reason: "agent_message"`. Agentsview preserves them as searchable
  system rows (`source_subtype = 'agent_message'`) so they stay visible
  without incrementing `user_message_count` or replacing `first_message`. Data
  version 297 reparses stored Grok Build sessions.

- **Subagent attribution (reverified 2026-10-09):** Grok Build stores each
  `spawn_subagent` child as a sibling session directory in the normal sessions
  tree. The parent also writes `subagents/<id>/meta.json` with
  `parent_session_id`, `child_session_id` (equal to `subagent_id`), and
  optional `resumed_from`. The child is not nested under `subagents/`. A
  worktree-isolated child can land in a different encoded cwd group;
  `meta.json` still lives under the parent. Child `summary.json` uses
  `session_kind` values `subagent`, `subagent_resume`, or `subagent_fork`.
  `summary.json` `parent_session_id` remains the source session for a fork or
  restore, including resume-from copies that point at the previous child
  rather than the spawning parent. Agentsview parents a child from the parent's
  `meta.json` as `relationship_type = 'subagent'` with parent id
  `grok:<parent-id>`. The three native child kinds retain `subagent` without
  that metadata; only exact `subagent_fork` retains an explicit summary parent
  as `grok:<parent-id>`, since the pinned
  [live-fork caller](https://github.com/xai-org/grok-build/blob/d71f6e0c1f5acc5469e503e192fe14824e6f8c90/crates/codegen/xai-grok-shell/src/agent/subagent/mod.rs#L1276-L1283)
  and
  [copied-fork path](https://github.com/xai-org/grok-build/blob/d71f6e0c1f5acc5469e503e192fe14824e6f8c90/crates/codegen/xai-grok-shell/src/agent/subagent/mod.rs#L1287-L1306)
  both use `ctx.parent_session_id` as source and spawner. Ordinary fork or
  restore sessions with only `parent_session_id` remain `fork`. Spawn tool
  results that include `subagent_id` attach that child on the parent's
  `spawn_subagent` call. Reverified against the pinned session guide
  (`17-sessions.md`), the `SubagentMeta` writer, and
  [live-fork](https://github.com/xai-org/grok-build/blob/d71f6e0c1f5acc5469e503e192fe14824e6f8c90/crates/codegen/xai-grok-shell/src/agent/subagent/mod.rs#L1136-L1143),
  [resume][grok-subagent-resume], and
  [copied-fork](https://github.com/xai-org/grok-build/blob/d71f6e0c1f5acc5469e503e192fe14824e6f8c90/crates/codegen/xai-grok-shell/src/agent/subagent/mod.rs#L1291-L1306)
  summary writes in `subagent/mod.rs` at the commit above.

- **Grok CLI 2.x unified agent-host layout (checked 2026-12-13):** Grok CLI 2.x
  ("unified" build, reported on `grok 2.0.15` in
  [#3888](https://github.com/kenn-io/agentsview/issues/3888)) stores sessions
  under `~/.grok/agent-host/sessions/<session-uuid>/` (re-rooted by
  `GROK_HOME`) with `meta.json`, `usage.json`, and `session.sqlite` (WAL
  mode). `usage.json` follows the `SessionUsageFile` schema pinned in
  [`usage_file.rs`](https://github.com/xai-org/grok-build/blob/2bdd1d6a6369de0e8c68132ea4539e9abd9e14a8/crates/codegen/xai-grok-shell/src/session/usage_file.rs)
  (first-party `source` evidence): per-turn deltas in `turns[]` carry unique
  `turnNumber`, `endedAt`, and per-model `modelUsage` (the sample in #3888
  also includes an optional `turnId`), where both `cachedReadTokens` and
  `cacheCreationTokens` are subsets of `inputTokens` per
  [`notification.rs`](https://github.com/xai-org/grok-build/blob/2bdd1d6a6369de0e8c68132ea4539e9abd9e14a8/crates/codegen/xai-grok-shell/src/extensions/notification.rs)
  and `reasoningTokens` is not added on top of `outputTokens`. Turns with an
  empty `modelUsage` object (`{}`) carry no model attribution and are skipped.
  A manual `/compact` in 2.0.15 wrote a zero-token turn without `modelUsage`.
  If `usage.json` is missing or blank, a refresh keeps archived billing while
  updating the transcript and title. A valid snapshot replaces those records
  even when its turn list is empty.

- **Unified transcripts (verified 2026-12-13):** Local Linux captures from Grok
  CLI 2.0.15 and 2.0.21 confirm the `meta.json` fields `createdAtMs`,
  `updatedAtMs`, `title`, `origin`, and `workspacePaths`. In `session.sqlite`,
  `ItemTable` holds `agentHost:sessionManifest` and `agentHost:turnModel`. The
  manifest's `latestRootBlobIdHex` selects a protobuf root under
  `cursorDiskKV` key `agentKv:blob:<sha256>`. Root field 1 references AI-SDK
  JSON messages, and field 8 references turns. Identical native replies had
  distinct message IDs. Earlier consumer observations are in
  [Grok Build for VS Code](https://github.com/phuryn/grok-build-vscode/blob/ccb977c2b47a77e169759e0236829021c89aacd9/research/grok-unified-history.md)
  and
  [Atuin](https://github.com/atuinsh/atuin/blob/8af7607e42b622ffe7a07b0e7eeebd8ebe41c125/crates/atuin-common/src/harnesstools/grok/host/store.rs).
  AgentsView keeps the title and usage when SQLite is absent or the root is
  empty. If a referenced message is missing or unreadable, the refresh fails
  before it can replace the archived transcript or its pins.

- **Turn timing (verified 2026-12-15):** In seven snapshots the JSON messages
  carried no timestamps. Grok recorded times on protobuf prompts and steps.
  Request IDs link prompts to turns and call IDs link tools to results. Three
  requests produced the same answer with distinct message IDs and times.
  Within one request, AgentsView consumes matching text steps in order.
  Parallel tools keep their recorded finish times even if their result rows
  appear in a different order. A message with no recorded time inherits the
  previous message time or the session start.

- **Protobuf bindings (checked 2026-12-15):** The Linux Grok 2.0.15 and 2.0.21
  binaries contain the generated Rust path
  `xai-cursor-proto/.../out/agent.v1.rs` and message names including
  `ConversationStateStructure` and `ConversationSummaryArchive`. No complete
  descriptor was found. All 21 fields in `internal/parser/grokpb/store.proto`
  occur across seven Grok SQLite snapshots. We followed the SHA-256
  references, matched request IDs, replies and tool IDs against the JSON
  messages, and checked 54 millisecond timestamps against Grok's microsecond
  fields. Grok writes `providerOptions.cursor` in those messages, including
  `requestId`, `modelName` and `highLevelToolCallResult`. The Cursor CLI
  `2026.09.18-9a7762b` bundle's `index.js` supplied matching names and type
  information that wire bytes alone cannot establish, such as unsigned integer
  types. Regeneration uses only the checked-in schema, `protoc` and
  `protoc-gen-go`. The decoder discards unused fields.

- **Unified compaction:** Running `/compact` in 2.0.15, continuing the session
  and compacting it again in 2.0.21 produced two ordered field-13 references
  on the root. Each record lists the displaced message hashes in field 1 and
  its summary message hash in field 4. The live list starts its conversation
  with the latest summary and replays the preceding user prompt with the same
  hash. Restoring the records in order recovers the prompts, replies and tool
  calls shown by `grok export` on first import. See
  `TestGrokAgentHostFirstImportAfterTwoCompactions`.

- **Migration:** Resuming separate 1.0.112 sessions with 2.0.15 and 2.0.21
  preserved their UUIDs and transcripts. Both builds wrote
  `origin: "migrated-from-renderer-cas"` and restarted `usage.json` at turn 1.
  The original usage remained in the legacy directory, in both `usage.json`
  and `updates.jsonl`. AgentsView uses the legacy usage file once, reads the
  1.x update stream when it has no events, and keeps those turn keys separate
  from unified turns. Both 1.0.112 sessions recorded `userMessageCount` in
  `signals.json`. If the legacy usage file is missing, summary-only imports
  use that count before falling back to distinct billed prompts across models.
  A valid usage file takes precedence, even with zero turns. The fallback uses
  the legacy summary model for unattributed usage. If the legacy files
  disappear, a refresh retains the archived 1.x usage events. Without a legacy
  usage file or detailed output rows, imports use the output total from
  `signals.json` or the saved 1.x total if the file is gone. For summary-only
  sessions, SQLite keeps the 1.x share of the total turn count so turns
  without billing rows still count as 2.x usage grows. AgentsView matches 1.x
  messages in order using the archive's tool redaction policy. This keeps pins
  on the original replies when later replies have identical text, even before
  compaction. See `TestGrokAgentHostDeduplicatesMigratedLegacySession` and
  `TestGrokAgentHostMigratedUpdateCounts`.

- **Agentsview:** `internal/parser/grok/grok.go`,
  `internal/parser/grok/grok_agent_host.go`,
  `internal/parser/grok/grok_compaction.go`,
  `internal/parser/grok/grok_provider.go`, colocated tests, and the sanitized
  fixtures in `internal/parser/testdata/grok-build`. The `compacted` fixture
  follows the record shapes of local Grok Build sessions with invented
  content.

- **Watcher evidence (2026-09-20):** Rechecked the pinned session guide above:
  `summary.json` indexes the session, while transcript and signal files are
  separate inputs. Grok watcher events use the complete content fingerprint
  instead of forcing a parse. Regression coverage in
  `internal/sync/grok_watcher_retry_test.go` verifies retry suppression for
  missing summaries after companion removal, immediate recovery when the
  summary appears, and same-size, same-mtime companion edits. Parsed formats
  and usage accounting are unchanged.

## MiMo Code (`mimocode`)

- **Format:** OpenCode-compatible SQLite or legacy `storage/session`,
  `storage/message`, and `storage/part` JSON stores.
- **Evidence:** `source`.
- **Upstream:** Clone `https://github.com/XiaomiMiMo/MiMo-Code.git` at
  `f24ce4eb7341bfba6bb608436c1d27a843508adf`; see the SQLite
  [session/message/part tables](https://github.com/XiaomiMiMo/MiMo-Code/blob/f24ce4eb7341bfba6bb608436c1d27a843508adf/packages/opencode/src/session/session.sql.ts),
  persisted
  [message usage shape](https://github.com/XiaomiMiMo/MiMo-Code/blob/f24ce4eb7341bfba6bb608436c1d27a843508adf/packages/opencode/src/session/message.ts),
  and
  [usage normalization and cost calculation](https://github.com/XiaomiMiMo/MiMo-Code/blob/f24ce4eb7341bfba6bb608436c1d27a843508adf/packages/opencode/src/session/session.ts).
- **Usage and cost:** Assistant message data persists input, output, reasoning,
  cache-read, cache-write, model, and a calculated currency cost. Agentsview
  catalog-prices the normalized usage. Reverified 2026-11-11: `getUsage`
  estimates each step's cost from models.dev rates (0 when unpriced) and
  writes it on the `step-finish` part; in max mode the message `cost` also
  includes losing candidates and the judge
  ([processor](https://github.com/XiaomiMiMo/MiMo-Code/blob/f24ce4eb7341bfba6bb608436c1d27a843508adf/packages/opencode/src/session/processor.ts#L982)).
  Agentsview keeps the sum of the `step-finish` costs as a recorded cost, as
  for OpenCode. The pinned `getUsage` stores `output` as the SDK output minus
  reasoning and bills `reasoning` separately at the output rate. Every tagged
  release from v0.1.1 through v0.1.16 (where the file moved to `packages/cli`)
  and the 2026-11-09 default branch do the same. Stored output adds reasoning
  back; see the shared rule in the `opencode` entry.
- MiMo's
  [task tool](https://github.com/XiaomiMiMo/MiMo-Code/blob/f24ce4eb7341bfba6bb608436c1d27a843508adf/packages/opencode/src/tool/task.ts)
  manages a to-do list. Actors in subagent mode share the parent's session,
  but
  [peer actors](https://github.com/XiaomiMiMo/MiMo-Code/blob/f24ce4eb7341bfba6bb608436c1d27a843508adf/packages/opencode/src/actor/spawn.ts#L670-L676)
  create a session with `parentID`. AgentsView counts these sessions and
  [checkpoint-writer, ask-tool fork, and workflow children](https://github.com/XiaomiMiMo/MiMo-Code/blob/f24ce4eb7341bfba6bb608436c1d27a843508adf/packages/opencode/src/session/session.ts#L528-L533)
  as subagents based on their recorded parent.
- **Shared-session subagent messages (checked 2027-01-01):**
  [MiMo-Code](https://github.com/XiaomiMiMo/MiMo-Code/blob/44ba96d6c4eb6d15a79889995be752dda9499f2a/packages/cli/src/session/session.sql.ts#L87-L103)
  adds `agent_id TEXT NOT NULL DEFAULT 'main'` to `message` and shows only
  `agent_id = 'main'` in the main chat. When that column is present,
  Agentsview keeps `main` rows in the parent session and emits each distinct
  non-`main` `agent_id` as a linked `subagent` session
  (`mimocode:<session>:agent:<id>`) whose helper prompts are marked `IsSystem`
  (`source_subtype = 'agent_message'`) so helper prompts do not inflate user
  prompt counts while assistant token usage and cost stay counted. Data
  version 297 reparses stored MiMo Code sessions.
- **Agentsview:** `internal/parser/opencode/mimocode.go` delegates to
  `internal/parser/opencode/opencode.go`; compare MiMo's pinned schema with
  OpenCode whenever their shared parser changes.

## Open Code Review (`opencodereview`)

- **Format:** One JSONL session file per review under an encoded project
  directory below `.opencodereview/sessions`. Records include review metadata,
  request and response history, tool results, resume lineage, and a terminal
  run manifest.
- **Evidence:** `source`.
- **Upstream:** Clone `https://github.com/alibaba/open-code-review.git` at
  `966f976e24b09e2a3691d3919c9833adcd03642f`; see
  [session writer](https://github.com/alibaba/open-code-review/blob/966f976e24b09e2a3691d3919c9833adcd03642f/internal/session/persist.go)
  and
  [session history](https://github.com/alibaba/open-code-review/blob/966f976e24b09e2a3691d3919c9833adcd03642f/internal/session/history.go).
  The public issue sample was also preserved as a sanitized fixture in the
  AgentsView parser tests.
- **Usage encoding reverified (2026-09-16):** The pinned session history
  declares prompt, completion, cache-read, and cache-write token fields.
  AgentsView serializes their normalized map with sorted keys so reparsing
  unchanged usage preserves the bytes used by message comparison.
- **Reverified (2026-09-10):** Checked the pinned writer and history code plus
  [tool execution](https://github.com/alibaba/open-code-review/blob/966f976e24b09e2a3691d3919c9833adcd03642f/internal/llmloop/loop.go)
  and
  [compression](https://github.com/alibaba/open-code-review/blob/966f976e24b09e2a3691d3919c9833adcd03642f/internal/llmloop/compression.go),
  together with the
  [comment schema](https://github.com/alibaba/open-code-review/blob/966f976e24b09e2a3691d3919c9833adcd03642f/internal/model/review.go).
  `task_done` is a control signal and writes no tool result. `session_end`
  closes the file and is its last physical record. Main and plan requests
  append conversation messages; compression rewrites the initial user prompt
  and removes older messages. AgentsView tracks each stream's previous message
  count and tail digest, emits new user turns, and excludes auxiliary task
  prompts. The tail digest preserves grace prompts appended immediately after
  compression. Successful `task_done` calls reset request history for
  subsequent
  [review rounds](https://github.com/alibaba/open-code-review/blob/966f976e24b09e2a3691d3919c9833adcd03642f/internal/agent/agent.go)
  on the same stream. Review checkpoints retain the complete comment objects
  and reuse source ID.
- **Usage and cost:** Response records persist prompt, completion, cache-read,
  and cache-write token counts plus model identity. The
  [OpenAI usage resolver](https://github.com/alibaba/open-code-review/blob/966f976e24b09e2a3691d3919c9833adcd03642f/internal/llm/usage_resolver.go)
  treats cached tokens as part of the prompt total, and the
  [native Anthropic adapter](https://github.com/alibaba/open-code-review/blob/966f976e24b09e2a3691d3919c9833adcd03642f/internal/llm/client.go)
  adds cache reads and writes to its prompt total. AgentsView subtracts both
  cache counts for uncached input pricing and uses the prompt total for
  context size. The raw resolver's Anthropic-style fallback can instead leave
  cache counts outside the prompt total. JSONL usage records omit that
  distinction, so those fallback or proxy records may undercount. AgentsView
  does not consume a producer-reported monetary total.
- **Agentsview:** `internal/parser/opencodereview/opencodereview.go` and
  `internal/parser/opencodereview/opencodereview_provider.go`.

## OpenCode (`opencode`)

- [Message conversion](https://github.com/anomalyco/opencode/blob/67caf894e0843ee370e72839e8265e483233479b/packages/opencode/src/session/message-v2.ts)
  reads a user file part’s `mime` and optional `filename`. Images need no
  filename to identify them.

The
[task tool](https://github.com/anomalyco/opencode/blob/67caf894e0843ee370e72839e8265e483233479b/packages/opencode/src/tool/task.ts#L159-L187)
sets the child's `parentID` and reports `metadata.sessionId`. A
[fork](https://github.com/anomalyco/opencode/blob/67caf894e0843ee370e72839e8265e483233479b/packages/opencode/src/session/session.ts#L693-L705)
copies messages without setting a parent. Use the session parent for cost
attribution and the tool metadata for navigation. The
[v2 subagent tool](https://github.com/anomalyco/opencode/blob/44aed4fd144611879046ae923c25541f913780ad/packages/core/src/tool/plugin/subagent.ts#L176-L222)
reports `metadata.sessionID`. The child's recorded parent gets the cost, and
forks keep their copied links.

**Synthetic text and attached files check (2026-12-22):** OpenCode's v1 tables
mark text the program wrote with
[`synthetic: true`](https://github.com/anomalyco/opencode/blob/cb7d8b2f5e44876ef98b661dc10590c915af3a9f/packages/schema/src/v1/session.ts#L106)
on the text part. At `v1.18.25`, shell mode saves a user message whose only text
is a
[synthetic notice](https://github.com/anomalyco/opencode/blob/cb7d8b2f5e44876ef98b661dc10590c915af3a9f/packages/opencode/src/session/prompt.ts#L480-L487),
and an `@file` mention adds
[synthetic parts](https://github.com/anomalyco/opencode/blob/cb7d8b2f5e44876ef98b661dc10590c915af3a9f/packages/opencode/src/session/prompt.ts#L855-L879)
with the file text beside the typed text. The v2 user row instead stores
attachments in `files`, each with base64 `data`, `mime`, and an optional `name`
([schema](https://github.com/anomalyco/opencode/blob/44aed4fd144611879046ae923c25541f913780ad/packages/schema/src/prompt.ts#L31),
checked at the v2.4.0 release commit). Agentsview keeps the typed text as the
prompt. It moves v1 synthetic text, and v2 `text/*` files that decode as UTF-8,
to a searchable row with role `tool`, `source_subtype` `tool_result`, and the
source ID `<message ID>:attached`. That row carries no usage. An all-synthetic
v1 message becomes one hidden system row under its own ID. A v2 message with
only decoded text files keeps their `[Attachment: name]` labels as the prompt,
and the file text goes to the attached row. Other v2 attachments keep their
`[Attachment: name]` label in the prompt. Prompt counts and first messages skip
the hidden and attached rows. Reported in
[#4335](https://github.com/kenn-io/agentsview/issues/4335) and
[#4336](https://github.com/kenn-io/agentsview/issues/4336). Kilo, MiMo Code, and
ICodeMate share this decoder. Data version 249 reparses all four in place.
`TestTypedPrompt` covers both layouts with the synthetic corpus input
`opencode-typed.db`.

**Patch file paths (2026-12-22, issue #4345):** The v1 `apply_patch` tool
[takes the patch in `patchText`](https://github.com/anomalyco/opencode/blob/0afceeb6baa0a3fce32a61ab2f961b4351d5fd13/services/site/src/docs/v1/content/tools.mdx#L194).
V2
[names the tool `patch`](https://github.com/anomalyco/opencode/blob/0afceeb6baa0a3fce32a61ab2f961b4351d5fd13/packages/core/src/tool/plugin/patch.ts#L20)
with the same field. AgentsView records every file named in either version’s
patch.

**V2 cost check (2026-12-08, issue #3686):** Cloned upstream at
`0afceeb6baa0a3fce32a61ab2f961b4351d5fd13`. Each v2 assistant row holds one
model request. When the step ends, the
[message updater](https://github.com/anomalyco/opencode/blob/0afceeb6baa0a3fce32a61ab2f961b4351d5fd13/packages/core/src/session/message-updater.ts#L276)
copies the step's `cost` and `tokens` onto the row.
[`SessionUsage.record`](https://github.com/anomalyco/opencode/blob/0afceeb6baa0a3fce32a61ab2f961b4351d5fd13/packages/core/src/session/usage.ts#L57)
uses the endpoint's reported charge when there is one, a reported $0 included.
GitHub Copilot's charge comes from its `total_nano_aiu`
([billing](https://github.com/anomalyco/opencode/blob/0afceeb6baa0a3fce32a61ab2f961b4351d5fd13/packages/ai/src/protocols/shared.ts#L74)). Other endpoints
get the catalog estimate. ChatGPT subscription models have no rates
([chatgpt.ts](https://github.com/anomalyco/opencode/blob/0afceeb6baa0a3fce32a61ab2f961b4351d5fd13/packages/core/src/plugin/provider/chatgpt.ts#L344)), so
they record $0. Completed and failed compaction rows store the summary request's
`cost` and `tokens` in
[`CompactionUsage`](https://github.com/anomalyco/opencode/blob/0afceeb6baa0a3fce32a61ab2f961b4351d5fd13/packages/schema/src/session-message.ts#L259).
Completed ones also store its `model`
([compaction.ts](https://github.com/anomalyco/opencode/blob/0afceeb6baa0a3fce32a61ab2f961b4351d5fd13/packages/core/src/session/compaction.ts#L976)).
OpenCode adds compaction usage only to session totals, never to an assistant
row.

Older v2 rows can hold a placeholder `0`. Before v2.0.27, the dev branch
publishes
[`cost: 0`](https://github.com/anomalyco/opencode/blob/dff8fbc149fb7492e4f07b713ac31ea70d9a541c/packages/core/src/session/runner/llm.ts#L338)
for every step. Builds from v2.0.27 (`5caf1f9f6f5f30e13fc50a788ad953d97ae3748f`,
"promote v2 to dev") compute the catalog cost. Builds from v2.2.0
(`4cba1b7f5ded9b9fb3a3336baa1510b1ed3378aa`) prefer the reported charge. Kilo's
current v2 writer still
[hardcodes 0](https://github.com/Kilo-Org/kilocode/blob/1f7d26fa15a776228f1e51668d606bae74b56790/packages/core/src/session/runner/llm.ts#L344).
`time.streamed` separates the two kinds of row. The
[updater](https://github.com/anomalyco/opencode/blob/0afceeb6baa0a3fce32a61ab2f961b4351d5fd13/packages/core/src/session/message-updater.ts#L268)
stamps it when a step streams. It first appears at
`91028a690be4ae763141878b6c3f57b43c585d80` on the v2 branch, where the step cost
is
[already calculated](https://github.com/anomalyco/opencode/blob/91028a690be4ae763141878b6c3f57b43c585d80/packages/core/src/session/runner/llm.ts#L397).
Neither the hardcoding writers nor Kilo ever set it. Agentsview therefore keeps
an assistant row's `cost` as a recorded cost when it is above zero, or when it
is zero on a row with `time.streamed`. Rows the
[v1 migration](https://github.com/anomalyco/opencode/blob/0afceeb6baa0a3fce32a61ab2f961b4351d5fd13/packages/core/src/database/v1-migration.bun.ts#L430)
copied carry the legacy message cost and no `time.streamed`, so their positive
costs are kept and their zeros are not. A completed compaction with a model
becomes a hidden usage-only assistant row placed before its boundary, carrying
that request's tokens and recorded cost. A failed compaction names no model, so
its usage is left out. As for v1, a recorded cost prices a row only when the
catalog has no rate. Data version 215 reparses the four OpenCode-family
providers in place. `TestOpenCodeV2RecordedCost`,
`TestOpenCodeV2CompactionUsage`, and `TestOpenCodeV2RecordedCostsReachUsage`
cover parsing through pricing. The synthetic corpus input `opencode-v2-cost.db`
guards the stored output.

**Part rows check (2026-12-01):** OpenCode
[v2.4.0](https://github.com/anomalyco/opencode/releases/tag/v2.4.0) saves each
assistant text, reasoning, and tool item as its own `session_part` row and
leaves the message's inline `content` empty (issue #3509). Checked at
`44aed4fd144611879046ae923c25541f913780ad`, the v2.4.0 release commit: the
[migration](https://github.com/anomalyco/opencode/blob/44aed4fd144611879046ae923c25541f913780ad/packages/core/src/database/migration/20261029002625_session_part.ts)
and
[table](https://github.com/anomalyco/opencode/blob/44aed4fd144611879046ae923c25541f913780ad/packages/core/src/session/sql.ts#L107)
key rows by `(message_id, ordinal)`, with `session_id`, `type`, `call_id`,
`time_created`, `time_updated`, and `data`. `data` is the same JSON item that
inline `content` holds, including its `type`. Token usage and cost stay on the
message row. The
[reader](https://github.com/anomalyco/opencode/blob/44aed4fd144611879046ae923c25541f913780ad/packages/core/src/session/history.ts#L96)
shows a message's part rows in `ordinal` order, then any inline items. The
[projector](https://github.com/anomalyco/opencode/blob/44aed4fd144611879046ae923c25541f913780ad/packages/core/src/session/projector.ts#L608)
explains why both can exist: an older build can write inline content to a
message whose parts already moved. Every part insert and rewrite stamps
`time_updated`, and a shrinking message deletes its trailing parts. Agentsview
reads parts the same way, and adds each part's `message_id`, `ordinal`, and
`time_updated` to the freshness fingerprint. Sessions without part rows keep
their previous fingerprint. Parser tests use the upstream table definition with
constructed rows; no real 2.4 database has been captured.

**Empty-search reply check (2026-09-27):** The pinned
[`grep` tool](https://github.com/anomalyco/opencode/blob/dff8fbc149fb7492e4f07b713ac31ea70d9a541c/packages/core/src/tool/grep.ts#L39)
and
[`glob` tool](https://github.com/anomalyco/opencode/blob/dff8fbc149fb7492e4f07b713ac31ea70d9a541c/packages/core/src/tool/glob.ts#L33)
emit the exact text `No files found` when their result lists are empty.
Agentsview's v2 parser preserves these lowercase tool names and text replies.
The sequence extractor treats these specific replies as empty results; category
aliases alone do not establish that a provider uses the same reply text.

**Projection detail check (2026-09-12):** Rechecked the pinned
[beta read tool](https://github.com/anomalyco/opencode/blob/d461154a8d2b24c4ad24a89b589069cf08ab168c/packages/core/src/tool/plugin/read.ts#L169),
[tool content schema](https://github.com/anomalyco/opencode/blob/d461154a8d2b24c4ad24a89b589069cf08ab168c/packages/schema/src/tool.ts#L73),
and
[message updater](https://github.com/anomalyco/opencode/blob/d461154a8d2b24c4ad24a89b589069cf08ab168c/packages/core/src/session/message-updater.ts#L322).
The read tool puts image and PDF bytes in base64 data URIs, alongside their MIME
type and filename. Tool success copies that content into the projection; tool
errors may also retain content. Agentsview stores file-bearing results as
ordered JSON blocks. Inline images use `input_image`/`image_url` so the existing
image keep/drop policy owns their only payload copy. PDFs and other files keep
their `file` records, including the full URI, MIME type, and optional name, in
raw result JSON. Remote and filesystem URIs remain references and are not
fetched. Text-only results retain their existing plain-text format.

`testdata/opencode_v2/tool_files.json` is a synthetic fixture shaped from these
producer sources, with a valid one-pixel PNG and a one-page PDF; it is not a
captured CLI conversation. Parser tests cover successful and failed results.
Normal sync tests use the captured beta database schema and check archived
payloads, image keep/drop behavior, unchanged PDF/text files and references, and
an unchanged second sync. Data version 108 makes existing imports eligible to
recover omitted file payloads. This adds retention, not a PDF previewer.
`TestRetainedToolResultFilesProducerFixture` uses `tool_files.json` to check
PDF/text sizes and the text digest. Service and UI tests use separate inputs.
Reverified the retained-file decoder on 2026-10-22 against the parser's
unchanged `file.uri` retention. Constructed service and API regressions cover
empty base64 bodies and MIME parameters before the base64 marker, asserting
decoded-byte digests and visible file occurrences.

**V2 projection check (2026-09-08):** Cloned upstream at
`dff8fbc149fb7492e4f07b713ac31ea70d9a541c` and checked the
[SQL schema](https://github.com/anomalyco/opencode/blob/dff8fbc149fb7492e4f07b713ac31ea70d9a541c/packages/core/src/session/sql.ts),
[message schema](https://github.com/anomalyco/opencode/blob/dff8fbc149fb7492e4f07b713ac31ea70d9a541c/packages/schema/src/session-message.ts),
[projector](https://github.com/anomalyco/opencode/blob/dff8fbc149fb7492e4f07b713ac31ea70d9a541c/packages/core/src/session/projector.ts),
and
[message updater](https://github.com/anomalyco/opencode/blob/dff8fbc149fb7492e4f07b713ac31ea70d9a541c/packages/core/src/session/message-updater.ts).
The event log is `event`. The `session_message` table stores complete projected
messages, with `id`, `session_id`, `type`, `seq`, `time_created`,
`time_updated`, and JSON `data`. Inserts retain their initial event sequence;
later text, tool, and step events update the same row. Read rows in `seq` order
without replaying the event log. Revert commits delete rows after the chosen
sequence.

Metadata still lives in `session`. Neither this checkout nor a fresh database
created by the installed OpenCode 1.18.25 has the `session_v2` table described
in issue #1642. The installed CLI's `run` command writes v1 messages, while its
`POST /api/session` and `/api/session/:id/prompt` APIs write v2 projections in
the same database. Both paths were exercised in an isolated scratch project with
a three-line text file. The captured v2 rows are retained in
`internal/parser/testdata/opencode_v2/messages.json`, with temporary paths
replaced by `/workspace/project-a`.

**Released beta check (2026-09-09):** Downloaded the macOS ARM64 asset from
[OpenCode beta 19381](https://github.com/anomalyco/opencode-beta/releases/tag/v0.0.0-beta-19381).
Its bundled CLI reports `opencode2 v0.0.0-beta-19381` and describes itself as
"OpenCode 2.0 preview". The separate `anomalyco/opencode-beta` release channel
carries newer v2 builds than npm's `beta` tag. The exact `2.0.0-beta.7` label in
the issue remains unverified.

Four prompts ran with `run --standalone --model opencode/big-pickle` against
fresh scratch data: a text reply, reading a three-line file, a follow-up
recalling the second word, and a shell command exiting with code 7. The database
contains `session_v2` and `session_message`, with no `session`, `message`, or
`part` tables. Metadata uses `time_created`, `time_updated`, and terminal
`time_idle`; projections retain the `type`, `seq`, and JSON `data` shape above.
The three sessions, ten messages, four user prompts, two tool calls, and one
failed tool were imported through the Agentsview provider. Sanitized producer
tables, indexes, and rows are retained in
`internal/parser/testdata/opencode_v2/beta.sql`.

The beta branch at `d461154a8d2b24c4ad24a89b589069cf08ab168c` corroborates the
[session tables](https://github.com/anomalyco/opencode/blob/d461154a8d2b24c4ad24a89b589069cf08ab168c/packages/core/src/session/sql.ts)
and
[message types](https://github.com/anomalyco/opencode/blob/d461154a8d2b24c4ad24a89b589069cf08ab168c/packages/schema/src/session-message.ts).
This is a source cross-check, not a verified release-to-commit mapping. For IDs
in `session_v2`, metadata and freshness queries aggregate only projections,
without requiring v1 child tables. Empty beta sessions remain empty. The
simulator uses this beta schema, including its published indexes.

**Upgrade and mixed-history audit (2026-09-09):** The beta's
[v1 migration](https://github.com/anomalyco/opencode/blob/d461154a8d2b24c4ad24a89b589069cf08ab168c/packages/core/src/database/v1-migration.bun.ts)
copies each session's metadata and projections in one transaction and retains
old tables. Discovery therefore includes legacy-only IDs until copied, prefers
v2 for duplicate IDs, and reads OpenCode's `kv` migration cursor to exclude
retained legacy copies after migration. This matters for deletion: the beta's
[delete projector](https://github.com/anomalyco/opencode/blob/d461154a8d2b24c4ad24a89b589069cf08ab168c/packages/core/src/session/projector.ts#L541)
deletes only v2 metadata. A real scratch upgrade started with a 1.18.25 CLI
prompt and continued the same session in beta 19381. Both replies retained the
requested phrase. The parser imported four messages and two prompts without
duplicating the retained v1 rows. Deleting that session through the beta API on
a scratch database copy returned HTTP 204 and left one legacy session with two
messages, zero v2 sessions, and a completed migration marker. Those retained
rows must not become a new source session.

A separate 1.18.25 reproduction reused a CLI-created session through its v2
prompt API. The HTTP 200 request left four v1 messages and appended two
projections. For these earlier databases, the parser merges unmatched v1 rows by
creation time while preserving projection `seq` order. A matching message ID
takes its projected representation. The real session imports all six messages
and both prompts.

The beta's
[idle projector](https://github.com/anomalyco/opencode/blob/d461154a8d2b24c4ad24a89b589069cf08ab168c/packages/core/src/session/projector.ts#L402)
advances `time_idle` while explicitly retaining `time_updated`. The parser
includes terminal idle time in `EndedAt`, passive metadata watermarks, and
active fingerprints. A regression check advances idle time alone and observes
both freshness paths change.

The beta's `read` result uses `state.content`. Its command tool is named
`shell`; the observed exit code 7 is in `state.metadata.exit`. The
[shell plugin](https://github.com/anomalyco/opencode/blob/d461154a8d2b24c4ad24a89b589069cf08ab168c/packages/core/src/tool/plugin/shell.ts)
confirms that metadata. Streaming tool input has status `streaming` and is not
yet a complete JSON object. Standalone shell messages use `shellID` and an
`output` object containing the text, cursor, size, and truncation flag.

V2 user text and ordered assistant content carry text, reasoning, and tools.
Model identity is `model.id`; tokens retain the `input`, `output`, and
`cache.{read,write}` shape. A completed assistant step with usage but no visible
text still contributes usage. System, synthetic, skill, and compaction rows are
system messages and do not count as user prompts. Completed compactions mark
context boundaries; running or failed compactions do not. Earlier previews
without compaction status also mark a boundary. Shell rows retain their commands
and completed output. Agent/model switch rows are omitted.

The beta prompt API also produced an attachment-only prompt, followed by a
completed manual compaction. Stored files use base64 `data`, as specified by the
[prompt schema](https://github.com/anomalyco/opencode/blob/d461154a8d2b24c4ad24a89b589069cf08ab168c/packages/schema/src/prompt.ts).
The sanitized producer rows are retained in
`internal/parser/testdata/opencode_v2/attachment_compaction.json`. The real
session imports four messages, one prompt, the three-line attachment text, and a
compaction boundary. Inline UTF-8 `text/*` attachments retain decoded text.
Binary and URI-only files retain a named attachment placeholder; the parser does
not dereference file or network locations.

Tool IDs and names are `content[].id` and `content[].name`. Results use
`state.content` text items; the captured `read` tool instead returns a UTF-8
file in `state.structured.content`. Failed tools use `state.status = error`, and
completed bash calls also expose nonzero exits in `state.structured.exit`. The
latter is verified against the upstream
[bash tool](https://github.com/anomalyco/opencode/blob/dff8fbc149fb7492e4f07b713ac31ea70d9a541c/packages/core/src/tool/bash.ts).

OpenCode timing uses the native dispatch fields. Legacy tool parts store
`state.time.start` and `state.time.end`; v2 tool items store `time.ran` and
`time.completed`. AgentsView measures dispatch through completion, so time spent
waiting for approval is included. `time.created` is not a fallback. A missing,
zero, or reversed dispatch boundary leaves the duration unknown. An interrupted
legacy record with `state.metadata.interrupted=true` and equal positive bounds
is synthetic and also remains unknown; equal positive bounds without that flag
are valid zero duration. Standalone shell rows have no `ran` field and retain
unknown timing. The legacy start is written before the producer's permission
request in the
[v1 processor](https://github.com/anomalyco/opencode/blob/67caf894e0843ee370e72839e8265e483233479b/packages/opencode/src/session/processor.ts#L331-L378).
The v2 updater records `ran` when the tool is called in the
[message updater](https://github.com/anomalyco/opencode/blob/dff8fbc149fb7492e4f07b713ac31ea70d9a541c/packages/core/src/session/message-updater.ts#L271-L281).
The waiting-call regression uses constructed timestamps because OpenCode does
not persist the approval instant.

V2 change detection includes projection timestamps, row counts, and ordered
`id/seq/time_updated` identities. Earlier previews add these to the v1 composite
described below; current beta databases combine them with the session timestamp
and project folder. Per-session queries use the producer's `session_id` indexes.
Watermark-only discovery reads only session rows. Child edits and folder changes
that leave the session timestamp unchanged wait for the complete check described
below. `cmd/perfsim` accepts `--source-format opencode-v2` to exercise
projection inserts, finalization, child-only updates, archive parsing, and usage
queries. This simulator models the persisted projector output; it does not
implement OpenCode's event engine. Data version 104 makes existing imports and
skipped sources eligible for parsing again without requiring a producer write.

**Performance fixture check (2026-09-04):** Rechecked the pinned commit's
[session tables](https://github.com/anomalyco/opencode/blob/67caf894e0843ee370e72839e8265e483233479b/packages/core/src/session/sql.ts),
[project tables](https://github.com/anomalyco/opencode/blob/67caf894e0843ee370e72839e8265e483233479b/packages/core/src/project/sql.ts),
[timestamp defaults](https://github.com/anomalyco/opencode/blob/67caf894e0843ee370e72839e8265e483233479b/packages/core/src/database/schema.sql.ts),
and
[event projector](https://github.com/anomalyco/opencode/blob/67caf894e0843ee370e72839e8265e483233479b/packages/core/src/session/projector.ts).
The projector inserts/upserts JSON message and part data; updates stamp
`time_updated` through the shared column definition. `cmd/perfsim` preserves the
four provider-consumed tables and their indexes in a synthetic WAL database,
writes usage-bearing messages, and edits text parts without advancing session
metadata. Parsed message, usage, and edited-content assertions verify the
fixture. This subset omits the newer `session_message` projection and does not
establish support for that layout. A successfully resolved virtual member is no
longer treated as a missing filesystem path during changed-path preparation;
missing members still follow normal source-missing reconciliation. The retained
recovery workload also closes the producer writer and sends WAL-sidecar events.
A vanished sidecar beside a captured existing database does not imply missing
sessions; an absent database still follows source-missing reconciliation. Member
deletions inside a surviving OpenCode-family container are detected by the next
successful authoritative root/container reconciliation, not promised by a
sidecar event. The retained integration scenario checks that eventual state and
preservation of archived messages for OpenCode, Kilo, MiMoCode, and Icodemate.

- **Format:** Current SQLite-backed session/message/part records and the legacy
  JSON storage tree.

- **Evidence:** `source`.

- **Upstream:** Clone `https://github.com/anomalyco/opencode.git` at
  `67caf894e0843ee370e72839e8265e483233479b`; see
  [message-v2.ts](https://github.com/anomalyco/opencode/blob/67caf894e0843ee370e72839e8265e483233479b/packages/opencode/src/session/message-v2.ts)
  and
  [session.ts](https://github.com/anomalyco/opencode/blob/67caf894e0843ee370e72839e8265e483233479b/packages/opencode/src/session/session.ts).
  Channel database naming was reverified 2026-08-27 against `database.ts`.

- **Session names (2026-09-30):** `session.title` holds both the name a user
  sets in the TUI rename dialog and the title OpenCode generates while the
  title is still a `New session - <ISO>` or `Child session - <ISO>`
  placeholder; nothing marks which one it is. See
  [dialog-session-rename.tsx](https://github.com/anomalyco/opencode/blob/2fa3363c924c5c3e367b84a87ae478296a0ed59b/packages/tui/src/component/dialog-session-rename.tsx)
  and `ensureTitle` in
  [prompt.ts](https://github.com/anomalyco/opencode/blob/2fa3363c924c5c3e367b84a87ae478296a0ed59b/packages/opencode/src/session/prompt.ts)
  at `2fa3363c924c5c3e367b84a87ae478296a0ed59b`. Agentsview uses a
  non-placeholder title as the session name. The first message is the first
  user message and falls back to the title only when there is none. Kilo and
  MiMo Code share this parser.

- **Usage and cost:** Assistant messages persist input, output, reasoning,
  cache-read, and cache-write tokens, plus model/provider identity. Agentsview
  computes price from those tokens. Reverified 2026-11-11 at the pinned
  commit: each `step-finish` part stores the `cost` of one model request,
  which
  [`Session.getUsage`](https://github.com/anomalyco/opencode/blob/dff8fbc149fb7492e4f07b713ac31ea70d9a541c/packages/opencode/src/session/session.ts#L338)
  estimates in USD from models.dev or configured rates (0 when a model has
  no rate; GitHub Copilot responses use the provider's nano-AIU charge). The
  [processor](https://github.com/anomalyco/opencode/blob/dff8fbc149fb7492e4f07b713ac31ea70d9a541c/packages/opencode/src/session/processor.ts#L458)
  adds each step's cost to the message `cost` but overwrites the message
  `tokens` with the last step's, so a multi-step message's tokens cover only
  its last request. Agentsview keeps the sum of the message's `step-finish`
  costs as a recorded cost (data version 176), which prices the message only
  when the catalog has no rate for its model. The message `cost` is not used,
  because Kilo and MiMo Code add costs that belong to other requests to it.
  The v2 path's recorded costs are described in the V2 cost check above.
  Reverified 2026-09-07: the pinned `message-v2.ts` hydrates message data
  independently of its part rows. Agentsview retains model identity even when
  no recognized token fields are available; usage-only resync guards check
  model loss before checking token counts.

- **Usage-only records (checked 2026-11-11 at `v1.19.5`, the last release that
  writes the v1 tables):** On every `step-finish`,
  [processor.ts](https://github.com/anomalyco/opencode/blob/810c0eba1a7348036f8bdf61e6632d0c36c6876c/packages/opencode/src/session/processor.ts#L435-L470)
  saves the step's tokens on the assistant message, whatever parts the step
  produced. A v1 message can therefore carry usage with no text, reasoning
  text, or tool part. Agentsview stores it as a hidden usage-only row, as the
  v2 projection already did. Kilo, MiMo Code, and ICodeMate share this
  decoder.

- **Reasoning tokens (2026-11-11):** The `tokens.output` convention changed.
  Through v1.3.15, `getUsage` stored the SDK output count, which includes
  reasoning. Commit
  [`280eb16e`](https://github.com/anomalyco/opencode/commit/280eb16e7704791b031481bc5415fbecfdec0319)
  (#21047, first released in v1.3.16) stores output minus reasoning and
  bills reasoning separately; the pinned
  [session.ts](https://github.com/anomalyco/opencode/blob/67caf894e0843ee370e72839e8265e483233479b/packages/opencode/src/session/session.ts#L338)
  still does. The v2 `session_message` writer,
  [publish-llm-event.ts](https://github.com/anomalyco/opencode/blob/67caf894e0843ee370e72839e8265e483233479b/packages/core/src/session/runner/publish-llm-event.ts#L18),
  stores `visibleOutputTokens`, also output minus reasoning, and first
  shipped in v1.16.0; its tokens carry no `total`. Since v1.1.57 (commit
  `0fd6f365`) v1 records also persist `tokens.total`, the SDK
  input-plus-output total. Agentsview stores `output_tokens` with reasoning
  included and `reasoning_tokens` as the subset, which pricing bills once. For
  a v1 record it adds reasoning back only when `total` equals input,
  cache-read, cache-write, output, and reasoning combined; a record without
  `total` (all older than the change) or matching neither sum keeps its stored
  output. v2 projections always add it. Kilo, MiMo Code, and ICodeMate share
  this rule. `TestParseOpenCodeDB_ReasoningTokens` and
  `TestOpenCodeFamilyReasoningTokensArePricedOnce` cover both conventions
  through parse, storage, and cost. Data version 179 reparses the four
  providers in place.

- **Working directory:** SQLite sessions store a per-session `directory` and a
  `project_id`. The synthetic `global` project uses `worktree=/`. Agentsview
  prefers a concrete `session.directory` over `project.worktree` when
  resolving cwd/project (verified against live `opencode.db` rows under
  `project_id=global` on 2026-07-23; see #1236).

- **Invalid tool calls:** Model calls to unknown or malformed tools are recorded
  as a synthetic `invalid` tool part whose `execute` succeeds
  (`packages/opencode/src/tool/invalid.ts`, registered in
  `packages/opencode/src/tool/registry.ts` at the pinned commit), so
  `state.status` is `completed` with the error text in the output. Agentsview
  attaches an errored result event to `tool:"invalid"` parts so tool health
  counts them as failures (verified 2026-07-24; see #1254).

- **Bash exit codes:** The `bash` tool declares a structured output of
  `{exit, truncated, timeout}` and returns the child process exit code as
  `exit`
  ([bash.ts](https://github.com/anomalyco/opencode/blob/67caf894e0843ee370e72839e8265e483233479b/packages/core/src/tool/bash.ts)
  at the pinned commit). That structured output is persisted as the tool
  part's `state.metadata`, so `state.metadata.exit` is the authoritative
  failure signal. The tool's own output text carries no `exit status N`
  marker, and the shell is `COMSPEC`/`cmd.exe` on Windows, so text-pattern
  matching alone misses these failures on every platform. Agentsview treats a
  non-zero `state.metadata.exit` on a `bash` tool part as a failure and
  attaches an errored result event. Only `bash` parts record `exit`; other
  tools omit the key. Verified 2026-07-24 against a live `opencode.db` where
  all 24 bash parts with `exit` in `{1, 127, 128}` had output text without an
  `exit status` marker, and the 81 successful parts recorded `exit=0`. Known
  gaps: a command that legitimately exits non-zero (`grep` with no match)
  counts as a failure, matching the existing `exit status N` heuristic, and a
  timed-out command records `timeout: true` with no `exit` key, so it is not
  detected here. See #1256.

- **Change detection (SQLite layout):** every session in a root shares one
  physical `opencode.db`, so the container's own size and mtime move whenever
  any single session is written and cannot discriminate between sessions.
  Agentsview instead builds a per-session composite from
  `session.time_updated`, `MAX(message.time_updated)`, and
  `MAX(part.time_updated)` (`openCodeCompositeMtimeExpr`), and omits the
  container size from the per-session fingerprint. Verified 2026-07-27 against
  an isolated clone of a production container (13.5 GB, 5,981 sessions, 104k
  messages, 508k parts): 432,779 of 508,400 parts (86%) carry
  `time_updated != time_created`, so in-place child edits do move the signal;
  437 sessions have `MAX(part.time_updated) > session.time_updated`, so the
  session row alone is insufficient. OpenCode 1.19.6 updates
  [`project.time_updated`](https://github.com/anomalyco/opencode/blob/v1.19.6/packages/opencode/src/project/project.ts)
  on launch, even when the folder stays the same. AgentsView hashes
  `project.worktree` in each session's digest instead. If only the folder
  changes, sessions can keep the old project name until the daily audit.
  Restarting the daemon or syncing manually picks up the change if at least
  five minutes have passed since the last complete check. OpenCode has no
  15-minute reconciliation pass. The child scans cost ~0.6s warm on that
  container because `part.data` lives in SQLite overflow pages, so scanning
  `(session_id, time_updated)` does not read transcript bytes. A deletion can
  leave the maximum unchanged, so the digest also includes child counts and
  ordered pairs of IDs and update times. Freshness requires a matching digest
  (`FingerprintHashRequiredForFreshness`). An in-place edit that preserves the
  row ID and update time can go undetected. Containers without the child
  `time_updated` columns (older OpenCode, Kilo, MiMoCode, ICodeMate) fall back
  to the session-only mtime plus the container size and emit an empty digest,
  preserving prior behavior. Watcher events do not pay the container-wide
  child scan: changed-path classification lists sessions through a bounded
  session-row watermark (`session.time_updated`,
  `forEachOpenCodeSessionWatermarkMeta`, ordered by session id), compares it
  per session and like-for-like against the stored session metadata watermark
  recovered from the persisted child digest
  (`OpenCodeChildDigestMetadataWatermarkNS`; rows without a parseable digest
  fall back to the stored composite), merged in ascending virtual-path order
  against a paged stored-freshness cursor
  (`ListVirtualContainerMemberFreshnessPage` through
  `storedMemberFreshnessPager` and `changedWatermarkSources`), and drops
  covered sessions during the stream — only the changed batch is ever
  materialized, peak memory per event is one stored page plus that batch, and
  the surviving sources resolve the full composite and digest through the
  indexed per-session lookup. The merge trusts stored authority only while a
  container capture taken before the listing still matches a recapture
  afterwards; a stale capture re-lists unfiltered and leaves the decision to
  the per-file gates. The comparison must be like-for-like: the stored
  composite can be dominated by a newer child timestamp, and comparing the
  session-row watermark against it would hide a metadata update (title,
  directory) whose stamp lands below that child maximum. A session row that
  advances past its own stored metadata watermark is always a candidate,
  wherever other sessions' watermarks or its own child timestamps sit.

    When a turn fails or is interrupted, OpenCode
    [saves the reply last](https://github.com/anomalyco/opencode/blob/v1.19.6/packages/opencode/src/session/processor.ts#L609-L610)
    with `time.completed` set, and can leave `session.time_updated` alone. The
    watcher listing therefore also reads `message.time_updated` from the newest
    message with `time.completed` in each v1 session whose
    `session.time_updated` is in the last 24 hours, and keeps the session when
    that time is above the stored composite. The read needs composite support
    and a `message` index starting with `(session_id, time_created)`. A turn
    that finishes more than 24 hours after the session row's last update waits
    for a complete check or the session's next prompt. So does a reply saved in
    the same millisecond as the newest archived time. Other child-only edits
    still wait as described below.

    Workers restore prior SQLite state and the original verification time from
    durable sync metadata. Native identity and counter rollback checks reject
    replacements and restores; Windows reads identity and the database header
    from the same handle. Verification permits timestamp-first discovery for
    five minutes, including after ordinary writes and restarts. Child-only edits
    wait for a complete pass after that original deadline. Each pass atomically
    consumes durable authority before processing, opening a write transaction
    only when a record still holds authority. Preparation errors abort the pass,
    cheap successes restore the original deadline, and failures leave authority
    revoked. A container write during a pass blocks promotion and advancement
    but restores the prior authority, so active use keeps timestamp-first
    discovery until the original deadline. Expired and failed verification
    history survives restarts so deferred edits remain eligible despite
    advancing quick-sync cutoffs until complete recovery succeeds. Due quick
    syncs compare full fingerprints with paged archive freshness: unchanged
    members finish before workers, while changed or unresolved members retry.
    Ephemeral engines leave durable records untouched. Every member of an
    unchanged container gate-skips before fingerprinting, so a child identity
    scan would do archive-sized work nothing reads. Watermark-only skips require
    the pass's container capture to still be valid
    (`sqliteContainerPassCaptureValid`) — a container that changes between
    listing and the recapture check resolves full per-session digests instead,
    so a concurrent child-only write cannot hide beneath an unchanged metadata
    watermark. A complete check bypasses the container skip and compares every
    session's digest, catching child edits and folder changes that left the
    session row untouched. Platforms without stable file identity always use full
    verification. Actively watched sessions also poll the per-session composite
    for edits. Per-event work is bounded by the changed batch plus one
    O(session-count) scan of the session table and the paged stored-member
    reads, and an indexed walk back to the newest finished reply in each v1
    session updated in the last 24 hours, which reads every message when none
    has finished. The scan is irreducible without a watermark index, which
    OpenCode's schema does not have and which is not agentsview's to add — but
    only the changed batch and one stored page are ever held in memory.

- **Archive message identity:** Reverified 2026-09-05 against `message-v2.ts` at
  the pinned revision: hydrated messages expose the persisted message row ID
  as `info.id`. Agentsview's pre-version-100 parsers did not retain that ID in
  `source_uuid`. Usage archive comparisons match those stored rows by ordinal
  and role until a complete source rewrite records the ID; rows that already
  have an ID require an exact identity match.

- **Ollama Cloud model tags and cost (2026-09-10):** An assistant message's
  `data.modelID` is the model key from the user's OpenCode provider config,
  recorded verbatim. A custom `@ai-sdk/openai-compatible` provider that points
  at a local Ollama server therefore yields Ollama tags such as
  `kimi-k2.7-code:cloud`, and `data.providerID` is that config's own key
  rather than a catalog provider, so the parser does not retain it. OpenCode
  writes `cost: 0` for such models because it has no rate for them. A recorded
  $0 never prices a row, so every such turn is priced by
  agentsview. Ollama's [pricing page](https://ollama.com/pricing) bills cloud
  models per million tokens; on the check date it listed `kimi-k2.7-code` at
  $0.95 input, $0.19 cached input, and $4.00 output, equal to the
  `moonshotai` row in the embedded GenAI Prices document.
  `PricingResolver.ResolveAt` therefore retries the untagged name
  (`pricing.OllamaCloudBaseModel`) only after every exact, custom, historical,
  and canonical attempt on the tagged name fails. The pinned LiteLLM snapshot
  lists `ollama/*-cloud` rows at $0; those exact rows still win, and local tags
  such as `:27b-mlx` or `:latest` stay unpriced.

- **Agentsview:** `internal/parser/opencode/opencode.go`,
  `internal/parser/opencode/opencode_provider.go`, and
  `internal/parser/opencode/opencode_storage_state.go`; legacy and database
  layouts are both intentional compatibility targets. File-backed snapshots
  retain the session JSON byte length in parsed session metadata so persisted
  `file_size` matches the provider fingerprint and an unchanged cold-start
  sync stops after fingerprinting instead of parsing the storage tree again.
  Reverified 2026-08-19 that legacy project-metadata events use the indexed
  sessions whose cwd depends on that project. A malformed session path keeps
  the directory fallback active only until that exact path is successfully
  re-indexed or deleted.

## Kilo Code (`kilo`)

- **Format:** Kilo's current session store and OpenCode-compatible legacy
  session/message/part data.
- **Evidence:** `source`.
- **Upstream:** Clone `https://github.com/Kilo-Org/kilocode.git` at
  `938919ab72e3977d1512e0363417270e3337c7b1`; see
  [session.ts](https://github.com/Kilo-Org/kilocode/blob/938919ab72e3977d1512e0363417270e3337c7b1/packages/core/src/session.ts)
  and
  [message.ts](https://github.com/Kilo-Org/kilocode/blob/938919ab72e3977d1512e0363417270e3337c7b1/packages/core/src/session/message.ts).
- **Usage and cost:** Compatible message data includes input, output,
  cache-read, and cache-write tokens with model identity. Agentsview
  catalog-prices tokens. Reverified 2026-11-11: Kilo's `getUsage` prefers the
  provider's reported charge (OpenRouter, the Kilo gateway, Vercel AI Gateway)
  and otherwise estimates from rates, and the stored value does not say which.
  [`KiloCostPropagation`](https://github.com/Kilo-Org/kilocode/blob/938919ab72e3977d1512e0363417270e3337c7b1/packages/opencode/src/kilocode/session/cost-propagation.ts#L63)
  adds child subagent session costs into the parent message `cost`, so
  Agentsview keeps only the sum of the message's `step-finish` costs as a
  recorded cost, as for OpenCode. Kilo merged OpenCode's reasoning change
  (`280eb16e`) in v7.2.6; v7.2.5 and earlier store output with reasoning
  included. The pinned
  [session.ts](https://github.com/Kilo-Org/kilocode/blob/938919ab72e3977d1512e0363417270e3337c7b1/packages/opencode/src/session/session.ts#L443)
  subtracts reasoning, and its v2 writer stores `visibleOutputTokens`. Kilo
  had no `session_message` writer before v7.2.6. The `opencode` entry's
  reasoning rule applies. Kilo's v2 writer stores `cost: 0` and no
  `time.streamed`, so its v2 rows record no cost (see the `opencode` V2 cost
  check).
- **Agentsview:** `internal/parser/opencode/kilo.go` uses the OpenCode family
  parser. Kilo migrations mean the pinned current source must be compared with
  legacy fixtures when changing compatibility.

**Projection ordering check (2026-09-14):** The
[released reader](https://github.com/Kilo-Org/kilocode/blob/2266489ef8b5a0dba701bf335c7fa6406a72f6cd/packages/opencode/src/v2/session.ts)
orders `session_message` rows by `time_created`, then `id`. The pinned
[projection-order migration](https://github.com/Kilo-Org/kilocode/blob/938919ab72e3977d1512e0363417270e3337c7b1/packages/core/migration/20260603040000_session_message_projection_order/migration.sql)
adds `seq` to that existing table. A `data` column alone therefore does not
identify the sequenced format. Discovery and parsing inspect the ordering
column, retain populated projections without `seq`, and still import unmatched
legacy message/part rows when the projection table is empty or partially used.
Projection fingerprints include the applicable ordering column. The regression
`TestKiloSQLiteProjectionWithoutSequence` covers discovery, message ordering,
legacy message retention, and detection of reordered projections. Sequenced
schemas keep their existing ordering behavior.

## Kilo (legacy) (`kilo-legacy`)

- **Format:** Pre-OpenCode Kilo VSCode extension (`kilocode.kilo-code`) task
  directories under VSCode `globalStorage`. Each session holds
  `task_metadata.json` (files-in-context only), the Claude-shaped
  `api_conversation_history.json`, and the Cline-shaped `ui_messages.json`.
- **Evidence:** `source`.
- **Upstream:** Clone `https://github.com/Kilo-Org/kilocode-legacy.git` at
  `ae046acafd17993bdf12dce0f81d9ac948e17ee8`; the legacy extension source
  moved to this archived repository. Its
  [API history persistence](https://github.com/Kilo-Org/kilocode-legacy/blob/ae046acafd17993bdf12dce0f81d9ac948e17ee8/src/core/task-persistence/apiMessages.ts)
  owns `api_conversation_history.json`, and its
  [UI message persistence](https://github.com/Kilo-Org/kilocode-legacy/blob/ae046acafd17993bdf12dce0f81d9ac948e17ee8/src/core/task-persistence/taskMessages.ts)
  owns `ui_messages.json`. Links rechecked 2026-09-30; the previous pins
  pointed at a `Kilo-Org/kilocode` commit from the OpenCode-based rebuild,
  which does not contain these files. The extension was superseded by the
  OpenCode-based rebuild (public beta 2026-03-10, GA 2026-04-02); new sessions
  stopped appearing around 2026-03-21.
- **Usage and cost:** `ui_messages.json` carries per-request `api_req_started`
  metadata with input, output, cache-read, and cache-write tokens, explicit
  USD cost, and `usageMissing` flag. `task_metadata.json` does not carry the
  RooCode-style ID/token/cost wiring; token and cost totals are derived from
  the transcript itself.
- **Input includes cache:**
  [Task.ts](https://github.com/Kilo-Org/kilocode-legacy/blob/ae046acafd17993bdf12dce0f81d9ac948e17ee8/src/core/task/Task.ts#L2895)
  stores `totalInputTokens` as `tokensIn`, and
  [cost.ts](https://github.com/Kilo-Org/kilocode-legacy/blob/ae046acafd17993bdf12dce0f81d9ac948e17ee8/src/shared/cost.ts#L78)
  includes cache reads and writes in it. Agentsview subtracts both. Before
  [commit 416fa5727e](https://github.com/Kilo-Org/kilocode-legacy/commit/416fa5727e66178e4bd18548325bf8bdc9d6adab)
  (2025-10-31), `tokensIn` held the provider's own count, which excludes
  cache for Anthropic-style providers. Agentsview keeps `tokensIn` unchanged
  when it is below the cache total or the request predates that commit and
  records `apiProtocol: "anthropic"`. Later requests from older installations
  can still be undercounted when input is at least the cache total.
- **Agentsview:** `internal/parser/kilolegacy/kilo_legacy.go` and
  `internal/parser/kilolegacy/kilo_legacy_provider.go`; the parser borrows
  RooCode's Cline message handling (tool-call pairing, reasoning, compact
  boundaries, error linking). New sessions stopped after the OpenCode
  migration. Reverified 2026-09-16 against the parser and
  `TestKiloLegacySessionNameUTF8`: Agentsview derives the display title from
  the first user message and clips it on a UTF-8 boundary within the existing
  80-byte budget, including `...`. This does not change the recorded format.

## Roo Code (`roocode`)

- **Format:** One task directory per session with `history_item.json` metadata
  and a `ui_messages.json` array of UI transcript records.
- **Evidence:** `source`.
- **Upstream:** Clone `https://github.com/RooCodeInc/Roo-Code.git` at
  `b867ec9145750d0ae1ff7f02d35406e9bf2a0b16`. The pinned
  [per-task history store](https://github.com/RooCodeInc/Roo-Code/blob/b867ec9145750d0ae1ff7f02d35406e9bf2a0b16/src/core/task-persistence/TaskHistoryStore.ts)
  persists `history_item.json`, while the
  [UI message reader and writer](https://github.com/RooCodeInc/Roo-Code/blob/b867ec9145750d0ae1ff7f02d35406e9bf2a0b16/src/core/task-persistence/taskMessages.ts)
  owns `ui_messages.json`. The
  [history-item construction](https://github.com/RooCodeInc/Roo-Code/blob/b867ec9145750d0ae1ff7f02d35406e9bf2a0b16/src/core/task-persistence/taskMetadata.ts)
  derives the persisted usage totals.
- **Usage and cost:** `history_item.json` persists cumulative input, output,
  cache-write, and cache-read tokens plus `totalCost` and optional API profile
  identity. Agentsview consumes the reported cost, including explicit zero,
  instead of replacing it with catalog pricing.
- **Input includes cache:**
  [Task.ts](https://github.com/RooCodeInc/Roo-Code/blob/b867ec9145750d0ae1ff7f02d35406e9bf2a0b16/src/core/task/Task.ts#L2662)
  stores `totalInputTokens` as `tokensIn`, and
  [cost.ts](https://github.com/RooCodeInc/Roo-Code/blob/b867ec9145750d0ae1ff7f02d35406e9bf2a0b16/src/shared/cost.ts#L78)
  includes cache reads and writes in it. Agentsview subtracts both. Before
  [commit 416fa5727e](https://github.com/RooCodeInc/Roo-Code/commit/416fa5727e66178e4bd18548325bf8bdc9d6adab)
  (2025-10-31), `tokensIn` held the provider's own count, which excludes
  cache for Anthropic-style providers. Agentsview keeps `tokensIn` unchanged
  when it is below the cache total or the request predates that commit and
  records `apiProtocol: "anthropic"`. Later requests from older installations
  can still be undercounted when input is at least the cache total. Agentsview
  subtracts only the cache included in the task total, excluding cache from
  both kinds of legacy requests.
- **Agentsview:** `internal/parser/roocode/roocode.go` and
  `internal/parser/roocode/roocode_provider.go`; observed older Roo/Cline
  message variants remain covered by the parser's colocated fixtures.

## Cline CLI (`cline`)

- [The message types](https://github.com/cline/cline/blob/595f1dbf2ea819e987afeadb4ed4dd9a0ae9a55e/sdk/packages/shared/src/llms/messages.ts#L29-L44)
  distinguish image blocks from file blocks with a `path`.

- **Patch file paths (2026-12-22):** `apply_patch`
  [takes the patch in `input`](https://github.com/cline/cline/blob/595f1dbf2ea819e987afeadb4ed4dd9a0ae9a55e/sdk/packages/core/src/extensions/tools/schemas.ts#L229-L237).
  Agentsview emits one tool call per file named in it.

- **Tool-result images (2026-09-28):** Rechecked the parser with synthetic
  image-only and mixed text/image results through ingestion and SQLite.
  Decoded result events retain an `[image]` marker for each image block,
  including single-object results. Image-only outcomes remain unknown;
  ordinary text and empty results keep their classifications. Data version 116
  reparses stored sources to restore this evidence.

- **Format:** One session directory per task under
  `~/.cline/data/sessions/<id>/` containing `<id>.json` (session metadata and
  aggregate usage) and `<id>.messages.json` (transcript array with text,
  thinking, tool_use, and tool_result blocks).

- **Evidence:** `source`.

- **Upstream:** Clone `https://github.com/cline/cline.git` at
  `595f1dbf2ea819e987afeadb4ed4dd9a0ae9a55e`. The pinned
  [session persistence](https://github.com/cline/cline/blob/595f1dbf2ea819e987afeadb4ed4dd9a0ae9a55e/sdk/packages/core/src/session/services/persistence-service.ts)
  and
  [conversation store](https://github.com/cline/cline/blob/595f1dbf2ea819e987afeadb4ed4dd9a0ae9a55e/sdk/packages/core/src/session/stores/conversation-store.ts)
  persist metadata to `<sessionId>/<sessionId>.json` and structured messages
  to `<sessionId>/<sessionId>.messages.json`.

- **Usage and cost:** `<id>.json` persists cumulative `inputTokens`,
  `outputTokens`, `cacheReadTokens`, and `cacheWriteTokens` along with
  `totalCost` in the `metadata.usage` / `metadata.aggregateUsage` object.
  Individual assistant messages also carry per-turn `metrics` (input, output,
  cache read/write tokens). Agentsview consumes the reported cost, including
  explicit zero, and tracks the peak context window across turns. When
  messages carry metrics, the reported cost replaces their catalog estimates
  through the `copilot-reported` cost source, which Copilot CLI also uses for
  whole-session totals. Model filters, and date ranges that end before the
  session does, show the estimates; a range holding only the session's end
  shows the whole total. Data version 260 reparses stored Cline sessions to
  apply this.

- **Input includes cache:**
  [ai-sdk.ts](https://github.com/cline/cline/blob/595f1dbf2ea819e987afeadb4ed4dd9a0ae9a55e/sdk/packages/llms/src/providers/ai-sdk.ts#L1113)
  subtracts cache reads and writes from `inputTokens` before pricing the
  uncached part. Agentsview subtracts both too.

- **Usage-only records (checked 2026-11-11 at the pinned commit):**
  [agent-runtime.ts](https://github.com/cline/cline/blob/595f1dbf2ea819e987afeadb4ed4dd9a0ae9a55e/sdk/packages/agents/src/agent-runtime.ts#L745-L761)
  keeps an assistant message with empty `content` when the turn was only
  provider-executed tool activity, which lives in
  `metadata.modelToolActivities`. Every assistant message carries `metrics`.
  Agentsview stores such a message as a hidden usage-only row. When any
  message carries metrics, the session aggregate event keeps only the reported
  cost, so the row does not double count.

- **Agentsview:** `internal/parser/cline/cline.go` and
  `internal/parser/cline/cline_provider.go`. User input in
  `<id>.messages.json` is wrapped in `<user_input mode="...">` envelopes and
  can contain internal `<mode_notice>` blocks upon mode switching. Agentsview
  strips these wrapper and notice tags across all turns so operator prompts
  and session names remain clean human text and empty approvals do not persist
  empty bubbles. Teammate transcripts live in
  `<sessionDir>/<subagent>__<taskSuffix>.messages.json`, one file per
  `team_run_task` run. Each file becomes one subagent session whose ID is the
  `sessionId` Cline writes into the payload
  (`<parent>__teamtask__<subagent>__<nonce>`), linked to the parent through
  `origin.parentThreadId`. A continued run writes a new file that repeats the
  earlier messages; both files stay separate sessions, matching Cline's own
  session store. A `team_run_task` call is linked to its teammate session only
  when that subagent has a single transcript. Single-agent subagent
  transcripts written as `<sessionDir>/agent_<uuid>.messages.json` are
  archived alongside teammates as linked `subagent` sessions
  (`<parent>__subagent__agent_<uuid>`). Deleted teammate and subagent
  transcripts are tombstoned through complete-source ownership reconciliation.
  Data version 297 reparses stored Cline sessions.

## OpenHands (`openhands`)

- **Action event shape:** Reverified 2026-10-17 against the SDK's
  [ActionEvent](https://github.com/OpenHands/software-agent-sdk/blob/main/openhands-sdk/openhands/sdk/event/llm_convertible/action.py).
  `thought` contains text blocks; `reasoning_content` and `thinking_blocks`
  carry reasoning, and `action` and `tool_call` carry the tool invocation.
- **Dialogue projection:** Reverified 2026-10-17 against parser fixtures.
  Structured text blocks retain literal markers separately from reasoning and
  tool calls. Unpaired observations retain their stored-content `message`
  search behavior and add no tool call. The `thinking` source on SQLite,
  PostgreSQL, and ClickHouse searches reasoning with substring or regex mode;
  source-less sessions and v4 imports retain their stored-content fallback.
- **Format:** A CLI conversation directory containing `base_state.json` and one
  JSON file per event under `events/`; Agentsview also fingerprints optional
  legacy `TASKS.json` files.
- **Evidence:** `source`.
- **Upstream:** Clone `https://github.com/OpenHands/software-agent-sdk.git` at
  `4fe565663af2b4f1130a6e0dac7566b002bfe9b4`. Inspect the
  [persistence constants](https://github.com/OpenHands/software-agent-sdk/blob/4fe565663af2b4f1130a6e0dac7566b002bfe9b4/openhands-sdk/openhands/sdk/conversation/persistence_const.py)
  for filenames, the
  [base-state writer](https://github.com/OpenHands/software-agent-sdk/blob/4fe565663af2b4f1130a6e0dac7566b002bfe9b4/openhands-sdk/openhands/sdk/conversation/state.py)
  for event-log attachment, and the
  [metrics model](https://github.com/OpenHands/software-agent-sdk/blob/4fe565663af2b4f1130a6e0dac7566b002bfe9b4/openhands-sdk/openhands/sdk/llm/utils/metrics.py)
  for persisted usage and cost fields. The public CLI clone
  `https://github.com/OpenHands/OpenHands-CLI.git` at
  `2df8a2835d3f1bd2f2eadf5a7a2e1ad0dfb0d271` supplies the matching
  [conversation store](https://github.com/OpenHands/OpenHands-CLI/blob/2df8a2835d3f1bd2f2eadf5a7a2e1ad0dfb0d271/openhands_cli/conversations/store/local.py).
- **Usage and cost:** `base_state.json` persists per-model prompt, completion,
  cache-read, cache-write, reasoning, context-window, per-call and accumulated
  token data, plus per-call and accumulated cost. Agentsview currently reads
  transcript events only and exposes none of those persisted metrics; that is
  a parser limitation.
- **Subagent conversations (checked 2027-01-01):** Delegated OpenHands subagents
  persist as nested conversation directories under
  `<parent_conversation>/subagents/<subagent_conversation>/` with the same
  `base_state.json` and `events/` layout. Agentsview discovers them
  recursively, links each to its parent conversation as `subagent`, and
  inherits the parent's working directory when the child records none. Data
  version 297 reparses stored OpenHands sources.
- **Agentsview:** `internal/parser/openhands/openhands.go` and
  `internal/parser/openhands/openhands_provider.go`; `TASKS.json` is legacy
  supplemental state rather than a requirement of the pinned current producer.
- **Project discovery reverified 2026-09-08:** The pinned SDK's
  [terminal observation](https://github.com/OpenHands/software-agent-sdk/blob/4fe565663af2b4f1130a6e0dac7566b002bfe9b4/openhands-tools/openhands/tools/terminal/definition.py)
  carries `metadata.working_dir`. Remote imports derive project names from
  recorded paths without inspecting those directories on the receiving
  machine; local sessions retain filesystem-based Git project discovery.
- **Archive projection (2026-09-04):** Rechecked `formatOpenHandsAction` in
  `internal/parser/openhands/openhands.go`: terminal and custom-tool headers
  embed the event summary, which is not stored separately in tool-call rows.
  Transcript-only archive copies discard the tail from a summary-bearing
  header, retaining the preceding prose and tool label. Appended thinking is
  also discarded because the summary boundaries cannot be recovered.

## Cursor (`cursor`)

- **Team usage:** The
  [Admin API](https://cursor.com/docs/account/teams/admin-api), reverified
  2026-11-24, documents numeric user IDs in paginated daily usage data and as
  a filter for usage events and an optional `conversationId` identifying the
  originating conversation; its usage-event example does not include a user
  ID. An unfiltered sync uses member-filtered responses to match accounts and
  records the matched account and unfiltered fetch completion time in separate
  columns. Events absent from that unfiltered fetch wait for a later sync. A
  later empty poll replaces an earlier covered account-hour with zero usage.
  Archives with account stamps require data version 185 or newer. The event's
  original `user_id` and `user_email` remain unchanged. Colliding
  conversations receive distinct stored dedup keys. Reporting schema 7 exports
  event identities and account poll times for cross-archive reconciliation and
  includes the conversation ID when available.

- **Dialogue projection:** Reverified 2026-10-17 against the JSONL parser and
  shared block fixtures. Assistant text and thinking blocks remain separate.
  Cursor IDE uses a different parser.

- **Format:** Legacy text and newer JSONL transcripts under per-project
  `agent-transcripts` directories in three layouts: flat (`<id>.ext`), nested
  (`<id>/<id>.ext`), and subagent (`<parent>/subagents/<id>.ext`), where a
  delegated subagent's transcript sits one level below the session that
  spawned it. Cursor CLI also writes a per-session SQLite store at
  `~/.cursor/chats/<workspace-hash>/<agent-id>/store.db`, with `blobs` and
  `meta` tables. Metadata key `0` is hex-encoded UTF-8 JSON carrying `agentId`
  and `latestRootBlobId`. The selected root's protobuf field-8 turn index
  supplies assistant reasoning and producer epoch-millisecond timestamps;
  field-1 system/context blobs are not transcript messages.

- **Turn timestamps:** Cursor user messages can carry a leading metadata tag in
  the form
  `<timestamp>Weekday, Mon D, YYYY, H:MM AM|PM (UTC±H[:MM])</timestamp>`
  immediately before `<user_query>`. Agentsview parses the explicit offset and
  stores a UTC instant with zero seconds and nanoseconds. The source has
  minute precision, so the encoded `:00` does not provide second precision.

- **Session bounds:** Agentsview uses the earliest and latest usable tagged user
  turns. A transcript with no usable tag retains the file modification time
  for both bounds. The latest user turn gives a lower bound for assistant
  completion because the Cursor format supplies no assistant completion time.

- **Evidence:** `documentation`.

- **Upstream:** Cursor's first-party
  [history documentation](https://docs.cursor.com/en/agent/chat/history)
  confirms local chat persistence and the separate SQLite history index.
  Cursor support on the official forum documents the
  [`~/.cursor/projects/<project>/agent-transcripts` layout](https://forum.cursor.com/t/chat-history-gone-after-pc-restart-agent-transcripts-files-emptied-how-to-recover/158251/5)
  and identifies `state.vscdb` as metadata **for this CLI producer**. That
  characterization does not extend to Cursor IDE (the GUI editor, see below):
  for the GUI, `state.vscdb` is the only transcript store, not metadata beside
  one. Cursor's public GitHub organization was also searched 2026-07-19; no
  transcript schema or producer source was found. CLI store evidence comes
  from a structural capture of one Windows install on 2026-09-07, which
  recorded the store shape without private prompts, paths, IDs, or
  encryption-key values. A directory measure found one store among 18
  transcript IDs, one overlapping ID, and no store-only sessions. No published
  `.proto` or store schema was found; field numbers remain provisional for
  that captured producer version. Its main database was a 4096-byte header
  while schema and rows lived in `store.db-wal`, so the reader must keep the
  WAL attached.

- **Legacy result evidence (rechecked 2026-09-09):**
  [Issue #1627](https://github.com/kenn-io/agentsview/issues/1627), based on
  read-only inspection of live transcripts on 2026-09-04, reports discarded
  legacy `[Tool result]` blocks. It supplies no raw legacy excerpt or producer
  version. The parser retains its existing assumption that result bodies are
  indented: a nonempty line at column zero ends the body and becomes assistant
  prose. Transcript role delimiters also start at column zero; indented
  `user:` and `assistant:` lines remain in the result body. The issue and
  linked first-party material do not establish that indentation contract; the
  regression inputs are synthetic, not captured producer fixtures. A redacted
  legacy excerpt is still needed to verify it. The first-party
  [JSONL discussion](https://forum.cursor.com/t/accessing-the-full-agent-transcript-in-cursor/157311)
  reports missing tool outputs in JSONL, which does not establish legacy
  text boundaries. The history documentation link above now redirects to the
  docs landing page and supplies no legacy format details. The archive
  regression also exercises incremental S3 sync from data version 101 with an
  unchanged object, verifying recovered output and a skipped fetch on the next
  pass. This uses synthetic input, not additional format evidence.

- **Subagent evidence:** The subagent layout comes from direct inspection of a
  live local `~/.cursor/projects` tree (macOS, 2026-09-04): a delegating
  session records a `Subagent` `tool_use` block whose input carries
  `description`, `prompt`, `subagent_type`, and `run_in_background`; every
  observed `tool_use` block has `"id": null` and no file contains a
  `tool_result` block, so directory placement is the only parent link. In 835
  of 933 checked children the opening `<user_query>` equals a parent
  `Subagent` `prompt` byte for byte, which corroborates that placement. Every
  user message opens with a `<timestamp>` tag at minute resolution with a UTC
  offset, and every file ends with a `{"type":"turn_ended","status":...}`
  record. Two independent readers derive subagent parentage from the same path
  shape:
  [agent-sessions](https://github.com/jazzyalex/agent-sessions/blob/7a3f1f402ed9a2cf6c47aa04c1ed87a0c35fa391/AgentSessions/Services/CursorSessionParser.swift)
  and
  [cc_transcript_viewer](https://github.com/tim-hua-01/cc_transcript_viewer/blob/4157ac3575c4c0e9d742048f494be7ee10c589fc/cursor_parser.py).

- **Usage and cost:** The consumed text/JSONL transcripts have no reliable
  per-message token, cache, reasoning, credit, or monetary-cost fields. The
  captured store adds no priced usage fields consumed by agentsview.

- **Agentsview:** `internal/parser/cursor/cursor.go`,
  `internal/parser/cursor/cursor_paths.go`, and
  `internal/parser/cursor/cursor_provider.go`; workspace identity uses a
  filesystem-backed unique-match resolver, while role and attribution
  boundaries are reconstructed from Markdown. A subagent's parent link is
  derived from its path at parse time.
  `internal/parser/cursor/cursor_store.go` enriches the matching transcript
  UUID by following only the selected root's turn tree in one deferred
  read-only transaction (`mode=ro`), without mutating SQL. Discovery and archive
  identity remain the transcript source (`cursor:<agentId>`). The chats
  directory is local provider metadata, automatically associated only with a
  resolved `.cursor/projects` root, with case-insensitive matching on Windows.
  Custom roots such as `.cursor/archive` remain transcript-only. The chats
  directory stays outside HTTP and S3 transfer targets. Store-only discovery,
  native tool-call/result joining, encrypted blob payloads, and cross-version
  field-number stability remain unsupported; the capture contained no tool
  result and the reader ignores `blobEncryptionKey`. Unknown reachable blobs
  do not discard decoded siblings. Missing required tables or columns,
  unsupported metadata, missing roots or turn indexes, and stores with no
  decodable turns leave the transcript usable, with a warning. Store open/read
  errors remain retryable source errors without replacing archived content.
  Store fingerprint failures prevent freshness skips, and temporary
  path-access failures retain cached stores and newly observed store
  candidates for retry. A failed chats scan warns and preserves cached store
  locations; otherwise sync uses transcripts alone. The next discovery pass
  retries the scan, and store changes invalidate the composite fingerprint.
  Reverified 2026-09-09 with synthetic parser and SQLite archive fixtures
  covering initial import and subsequent transcript updates when store
  enrichment is unavailable, missing store tables or columns, and recovery
  after access failures for cached or newly observed stores. A custom root
  fixture keeps reasoning from sibling live stores out of archived
  transcripts.

- **Duplicate transcripts:** Reverified 2026-09-10 with local parser and sync
  fixtures: a child filename can appear under multiple parents. Changed-path
  and stored-path lookup compare that filename across the project, using the
  same selection rules as discovery. This is an Agentsview policy, not a
  producer guarantee that child IDs are unique. A synthetic fixture also
  verifies that a symlinked nested transcript cannot hide a regular child
  transcript with the same filename in either discovery mode. Broken nested
  links still abort streaming scans as file-access errors, as verified by the
  archive reconciliation fixture. The official support post linked above still
  documents the `agent-transcripts` location; the history documentation link
  now redirects to the Agent overview. Synthetic S3 fixtures verify that
  discovery preserves same-ID sources in different projects and sync applies
  the local collision policy, including continuation relationships. These are
  archive policies, not producer guarantees of globally unique IDs. Reverified
  2026-10-10 with synthetic S3 fixtures: separately imported roots retain
  their saved IDs and stars through same-root format and layout changes.

## Alma (`alma`)

- **Format:** One SQLite database, `chat_threads.db`, directly in Alma's data
  folder. `chat_threads` has one row per thread, and `chat_messages` holds
  each message as an AI SDK `UIMessage` in JSON. `metadata.activePath` on the
  thread names the selected branch. A subagent run is one assistant row whose
  metadata has `subagentTaskId` and whose `parent_tool_call_id` names the
  `Task` call. A compaction is an assistant row with `isCompactionIndicator`
  and, when the summary succeeded, `compactionSummary`.
- **Evidence:** `source`.
- **Upstream:** Clone `https://github.com/yetone/alma.git` at revision
  `007150e3e8e2582ac43768856fd96dfdd469d896`, checked 2026-12-29.
  [`database-sqlite.ts`](https://github.com/yetone/alma/blob/007150e3e8e2582ac43768856fd96dfdd469d896/electron/database-sqlite.ts)
  creates and migrates the tables, and
  [`database-schema.ts`](https://github.com/yetone/alma/blob/007150e3e8e2582ac43768856fd96dfdd469d896/electron/database-schema.ts)
  types the metadata.
  [`server.ts`](https://github.com/yetone/alma/blob/007150e3e8e2582ac43768856fd96dfdd469d896/electron/server.ts)
  writes messages, subagent runs, and compactions.
  [`recoveryMessage.ts`](https://github.com/yetone/alma/blob/007150e3e8e2582ac43768856fd96dfdd469d896/shared/lib/recoveryMessage.ts)
  defines the prompts Alma injects after a restart, and
  [`electron-shim.ts`](https://github.com/yetone/alma/blob/007150e3e8e2582ac43768856fd96dfdd469d896/electron/headless/electron-shim.ts)
  reads `ALMA_DATA_DIR` and otherwise puts the server's data in `alma/`
  inside `XDG_DATA_HOME` or `~/.local/share`. Turns run on the published
  server image, version 0.4.3196, matched this source on 2026-12-29.
- **Usage and cost:** `usage_records` has one row per message, summed over the
  model calls of that turn. `aux_usage_records` holds spend without a message
  row of its own, such as subagents, titles, and stopped turns; see
  [usage tracking](https://github.com/yetone/alma/blob/007150e3e8e2582ac43768856fd96dfdd469d896/electron/usage-tracking.ts).
  Input counts include cached and cache-write tokens. Models are stored as
  `providerId:modelId`, where the first part names a user's settings entry, so
  Agentsview drops it. Auxiliary rows carry a thread ID but no task ID, so
  subagent spend counts toward the thread. The server also wrote rows with
  purpose `tool` and no thread ID, which Agentsview cannot place. Alma
  [deletes auxiliary rows after 90 days](https://github.com/yetone/alma/blob/007150e3e8e2582ac43768856fd96dfdd469d896/electron/services/activityRotator.ts);
  the archive keeps rows it already imported. Agentsview computes costs. It
  stores both kinds of row as session totals, so price tiers for a single
  request do not apply to a turn's sum.
- **Agentsview:** `internal/parser/alma/`. Subagent parts that an ACP agent
  nests inside its parent message stay in the parent's transcript.

## Cursor IDE (`cursor-ide`)

- **Format:** A shared VS Code-style global-state SQLite database
  (`state.vscdb`), whose `cursorDiskKV` key-value table holds one JSON blob
  per key: `composerData:<uuid>` is one chat session, and
  `bubbleId:<composerId>:<bubbleUuid>` is one turn of that session. This is a
  distinct product and store from Cursor Agent (the CLI, above): the GUI
  writes no `agent-transcripts` files at all.
- **Evidence:** `no-public-source`.
- **Upstream:** Cursor's public GitHub organization and first-party docs were
  searched 2026-08-25; no `cursorDiskKV`, `composerData`, or `bubbleId` schema
  was found. This is consistent with two independent local-history tools
  hitting the same wall (see agentsview issue #1515): a VS Code local-history
  extension states it does not decode Cursor's DB-only chat blobs, and `ctx`
  (`https://github.com/ctxrs/ctx`, checked at `8c6d670`) reads only
  `agent-transcripts` and contains none of those three strings. Evidence here
  is instead direct inspection of a live local `state.vscdb` (macOS, 86MB,
  `PRAGMA quick_check` = `ok`): `composerData` documents observed at `_v: 16`
  and bubble documents at `_v: 3`. `composerData.createdAt` and
  `.lastUpdatedAt` are epoch milliseconds; bubble `.createdAt` is a separate
  ISO-8601 string encoding. `composerData.fullConversationHeadersOnly` is the
  session's turn order (`bubbleId` + `type`: `1` user, `2` assistant); the
  sibling `conversationMap` field, structurally an alternative inline-message
  store, was observed empty (`{}`) on every real conversation inspected,
  including multi-hundred-KB ones, so it is not a usable source at this schema
  version. An assistant bubble's tool call is inline on that bubble's
  `toolFormerData` (name, `rawArgs`, `result`), unlike Claude's separate
  call/result blocks. `workspaceIdentifier.uri.fsPath` and
  `trackedGitRepos[].{repoPath,branches[].branchName}` give cwd and git
  branch. The issue's reporter additionally documents that a Cursor version
  update (3.16.29) has shrunk or wiped some users' `cursorDiskKV` rows, so the
  parser tolerates a `fullConversationHeadersOnly` entry whose `bubbleId` row
  is missing rather than failing the whole session.
- **Chunked headers:**
  [Issue #2863](https://github.com/kenn-io/agentsview/issues/2863) reports a
  `_v: 18` composer with an empty inline header list and a `headerLog`
  containing `count` and `chunkCount`. Its ordered headers live in
  `composerConvHeaders:<composerId>:<six-digit index>` rows. The synthetic
  parser and sync tests reproduce this reported shape. Agentsview reads only
  the declared chunks and marks missing, empty, or short sets truncated.
  Malformed chunk JSON fails the chat.
- **Tool results:**
  [Issue #1798](https://github.com/kenn-io/agentsview/issues/1798) supplies
  one redacted `todo_write` bubble with an object-valued
  `toolFormerData.result`, rechecked 2026-09-16. The Cursor version is
  unconfirmed. The checked-in
  `internal/parser/testdata/cursor-ide-object-tool-result.json` replaces the
  capture placeholders with synthetic values and keeps `rawArgs` and `params`
  as JSON-encoded strings. This sample establishes the object shape only, with
  no frequency or all-version claim. The parser preserves the existing string
  result text and renders other valid non-null JSON values as raw JSON text.
  Absent, null, and empty-string results emit no tool result. Nonempty
  malformed bubble JSON still errors.
- **NULL values:**
  [Issue #1676](https://github.com/kenn-io/agentsview/issues/1676) (reported
  2026-09-08; rechecked 2026-09-10) records 64 SQL NULL values among 2,189
  `cursorDiskKV` rows: 2 `composerData:` rows and 62 `bubbleId:` rows. What
  created those NULLs remains unknown. The synthetic fixture
  `internal/parser/testdata/cursor-ide-null-values.sql` reproduces both row
  types. Tests also cover zero-length BLOBs as synthetic boundary cases; the
  report establishes SQL NULLs only. Agentsview treats either zero-length
  value as absent: a composer yields no session result, preserving any
  archived transcript in the recoverable source-missing state; a bubble
  becomes a gap and marks the transcript truncated. Nonempty malformed JSON
  still errors.
- **Session bounds:**
  [Issue #2003](https://github.com/kenn-io/agentsview/issues/2003):
  `composerData.createdAt` is not a reliable conversation start. Read-only
  inspection of one live Windows `state.vscdb` on 2026-09-27 found 735
  composers with both a nonzero `createdAt` and at least one timestamped
  bubble. In 93 of them `createdAt` was more than an hour from the earliest
  bubble, in 30 more than a day, and in 7 more than a week, up to about 235
  days. It preceded the earliest bubble in 25 of the day-plus cases and
  followed it in 5; 6 composers had `createdAt` after their last bubble.
  Header order also differed from chronological order in 38 composers.
  Agentsview therefore starts a session at its earliest timestamped message
  and uses `createdAt` only when no bubble carries a timestamp. The session
  ends at the later of `lastUpdatedAt` and the latest message timestamp.
- **Usage and cost:** No per-message or per-session token, cache, reasoning,
  credit, or monetary-cost fields were observed in `composerData` or bubble
  documents. Agentsview emits no usage events for this agent; cost is
  unpriced.
- **Agentsview:** `internal/parser/cursor/cursor_ide.go` and
  `internal/parser/cursor/cursor_ide_provider.go`, built on the shared
  `multiSessionContainerSourceSet` framework (see Zed, below). Fingerprinting
  never hashes the full database (86MB+ locally, 500MB+ reported in the wild):
  a container-level fingerprint uses whole-file size, composite mtime, and a
  SQLite transaction-state hash over just the database and WAL headers, so a
  rewrite that leaves size and mtime unchanged still misses the skip cache; a
  member-level fingerprint digests every parse input of that one composer (the
  raw `composerData` document plus its bubble and header rows' keys and
  values), so an equal-length bubble rewrite, a header reorder, or a rename
  that leaves `lastUpdatedAt` untouched still reads as changed. A chat deleted
  inside Cursor IDE is retired through stored-source-hint tombstones on
  `state.vscdb` change events and through complete-container ownership
  reconciliation. A `state.vscdb` watcher event hashes each composer's
  `composerData` document and parses only composers whose hash differs from
  the archived one; chats trashed or permanently deleted in agentsview are
  skipped. Edits confined to bubble or header rows, composers whose value
  became NULL or headerless, and a replacement database whose composer
  documents are byte-identical wait for the 15-minute scheduled reconciliation,
  which reparses the whole database whenever its container fingerprint
  moved. A malformed `composerData` value fails that scheduled pass until it
  is fixed.

## Amp (`amp`)

- **Format:** One JSON thread document per session.
- **Evidence:** `no-public-source`.
- **Tool-result status (2026-09-28):** Rechecked the existing parser and
  synthetic regression fixtures for `tool_result` blocks: `run.status` of
  `error` and `run.result.success: false` now retain an `errored` event;
  `run.status: cancelled` retains `cancelled`. Result text such as `failed` is
  preserved alongside that status. Explicit `run.status: done` retains
  `completed`, including empty string and array results; failure metadata
  takes precedence. Missing status does not invent success. Reverified these
  cases through the provider parser, ingestion, and SQLite. These fields are
  consumer evidence, not a newly verified producer schema. Data version 116
  reparses stored sources.
- **Upstream:** The first-party [Amp manual](https://ampcode.com/manual), its
  [appendix](https://ampcode.com/manual/appendix), the
  [CLI guide](https://github.com/sourcegraph/amp-examples-and-guides/blob/main/guides/cli/README.md),
  and public Sourcegraph/Amp repositories were searched 2026-07-19 and again
  2026-08-08; no session-file producer or authoritative disk schema was found.
  `amp threads export`, which produces the complete thread documents, is
  itself undocumented. `amp threads raw` is permission-gated (HTTP 403) for
  non-maintainer accounts.
- **Usage and cost:** Complete thread documents carry a per-inference `usage`
  object on assistant messages: `inputTokens`, `outputTokens`,
  `cacheCreationInputTokens`, `cacheReadInputTokens`, `totalInputTokens`,
  `maxInputTokens`, and optionally `model`, `timestamp`, and `thinkingBudget`.
  Amp persists no USD or credit field per thread; `amp threads usage` reports
  Amp credits only and returns `$0` for customer-managed provider keys, so
  Agentsview computes cost from tokens. `totalInputTokens` equals the sum of
  the three input buckets across every record observed (172/172, four threads,
  three model families), and the parser asserts nothing beyond that shape.
- **Field availability:** `model` and `timestamp` are absent from older threads
  — one observed thread carries 67 usage records with no `model` on any of
  them, and no thread-level fallback (`agentMode` is null and no
  `debug.lastInferenceUsage` key exists in exports). Those records are
  recorded as tokens without cost rather than attributed to a guessed model.
  Only the six token and window counters were present in every observed
  record. Usage reporting requires a model, so those rows are stored and
  visible per session but excluded from daily totals and model breakdowns.
  `timestamp` is likewise absent on older threads; those messages fall back to
  the session start for date bucketing.
- **Subagent usage:** Not represented. Threads that invoke `oracle`,
  `librarian`, or subagents record only main-thread inference; tool results
  carry no nested usage and no child thread ID, and subagent threads do not
  appear in `amp threads list`. Those tokens are therefore not counted.
- **Independent parser:** `illegalstudio/lazyagent` (`internal/amp/process.go`)
  reads the same `model`, `inputTokens`, `outputTokens`,
  `cacheCreationInputTokens`, and `cacheReadInputTokens` fields, corroborating
  the field names from outside this project. It is not Amp's own producer
  source.
- **Session names (2026-09-30):** The thread document's top-level `title` is the
  thread title. The [threads documentation](https://ampcode.com/docs/threads),
  checked 2026-09-30, says Rename "replaces the title the agent chose" and
  lists `amp threads rename`; it does not say whether a rename made elsewhere
  reaches the local thread file. Agentsview uses `title` as the session name.
  The first message is the first user message and falls back to the title only
  when there is none.
- **Agentsview:** `internal/parser/amp/amp.go` and
  `internal/parser/amp/amp_provider.go`.

## VS Code Copilot (`vscode-copilot`)

- **Format:** VS Code `chatSessions/<uuid>.json` snapshots and JSONL operation
  logs containing serialized chat requests and responses.
- **Evidence:** `source`.
- **Upstream:** Clone `https://github.com/microsoft/vscode.git` at
  `693614c9f239b49f6d13d55da7f1a851d5b82c36`; see
  [chatModel.ts](https://github.com/microsoft/vscode/blob/693614c9f239b49f6d13d55da7f1a851d5b82c36/src/vs/workbench/contrib/chat/common/model/chatModel.ts)
  and
  [chatSessionStore.ts](https://github.com/microsoft/vscode/blob/693614c9f239b49f6d13d55da7f1a851d5b82c36/src/vs/workbench/contrib/chat/common/model/chatSessionStore.ts).
- **Thinking:** VS Code includes
  [`IChatThinkingPart` in serialized responses](https://github.com/microsoft/vscode/blob/66debb55d571fc7f9c96608e3dddc9813bb341d3/src/vs/workbench/contrib/chat/common/model/chatModel.ts#L2277).
  Its
  [optional `value`](https://github.com/microsoft/vscode/blob/66debb55d571fc7f9c96608e3dddc9813bb341d3/src/vs/workbench/contrib/chat/common/chatService/chatService.ts#L721-L724)
  is a string or an array of string chunks. The
  [chat model](https://github.com/microsoft/vscode/blob/66debb55d571fc7f9c96608e3dddc9813bb341d3/src/vs/workbench/contrib/chat/common/model/chatModel.ts#L1101-L1155)
  joins chunks without a separator and treats empty or missing text as a
  boundary between thinking blocks.
- **Usage and cost:** Request metadata can persist prompt and output tokens plus
  the resolved model, but has no cache split or provider-reported USD cost in
  the consumed shape. Copilot credits are not treated as currency.
- **Agentsview:** `internal/parser/vscode/vscode_copilot.go` and
  `internal/parser/vscode/vscode_copilot_provider.go`; both compact snapshots
  and operation logs are supported. Reverified 2026-08-12 against the VS Code
  1.132 JSONL artifact from
  [#1351](https://github.com/kenn-io/agentsview/issues/1351): completed tools
  can persist object-valued `isConfirmed`, terminal commands under
  `toolSpecificData.commandLine.original`, and ordered `inlineReference`
  response items.
  [IChatContentInlineReference](https://github.com/microsoft/vscode/blob/693614c9f239b49f6d13d55da7f1a851d5b82c36/src/vs/workbench/contrib/chat/common/chatService/chatService.ts)
  carries a URI, location, or workspace symbol and an optional display name.
  Agentsview consumes the final response array, which also preserves display
  order, rather than the duplicate tool calls under
  `result.metadata.toolCallRounds`. Each assistant message records the model
  that served its turn (`result.metadata.resolvedModel`, falling back to the
  request's prefixed `modelId`).
- **Terminal results (2026-12-22):** A terminal call's `toolSpecificData` can
  hold printed output in `terminalCommandOutput.text` and the exit code in
  `terminalCommandState.exitCode`
  ([#4365](https://github.com/kenn-io/agentsview/issues/4365)). Both are
  optional in
  [chatService.ts](https://github.com/microsoft/vscode/blob/9cb567748fa42cace991458e43017d3648e7a930/src/vs/workbench/contrib/chat/common/chatService/chatService.ts)
  at `9cb567748fa42cace991458e43017d3648e7a930`. At the same commit,
  [terminalCommandArtifactCollector.ts](https://github.com/microsoft/vscode/blob/9cb567748fa42cace991458e43017d3648e7a930/src/vs/workbench/contrib/terminalContrib/chatAgentTools/browser/tools/terminalCommandArtifactCollector.ts)
  saves partial output with no exit code when it can't find a finished
  command. Its partial capture calls `getRangeAsVT`, so the text can contain
  color codes, `\r\n`, and `ESC[nC` cursor moves in place of blank cells.
  Agentsview turns those moves into spaces, strips the other escape codes, and
  normalizes line endings. It marks output as truncated when VS Code sets
  `terminalCommandOutput.truncated`. It stores one result event per call that
  has output or an exit code: `completed` for exit code 0, `errored` for any
  other code, and no status when the code is missing. Positron and Windsurf
  share this decoding. Data version 276 reparses all three in place.
- **Shared tool call IDs (2026-10-26):** One tool call can persist as two
  `toolInvocationSerialized` items with the same `toolCallId`. A web fetch
  stores a `presentation: "hidden"` `copilot_fetchWebPage` placeholder and the
  `vscode_fetchWebPage_internal` invocation that carries the URL
  ([#2454](https://github.com/kenn-io/agentsview/issues/2454), GitHub Copilot
  Chat 0.54.0). `ToolInvocationPresentation.Hidden` in
  [languageModelToolsService.ts](https://github.com/microsoft/vscode/blob/357b0857281c7c0c8673e8eba78ecc8ed9469e5a/src/vs/workbench/contrib/chat/common/tools/languageModelToolsService.ts)
  at `357b0857281c7c0c8673e8eba78ecc8ed9469e5a` also marks real calls whose
  output VS Code renders elsewhere, such as file edits and todo lists, so
  Agentsview keeps hidden calls and only collapses repeated IDs. It keeps one
  call per `toolCallId`, preferring a visible invocation over a hidden one.
- **Growing responses (2026-10-29):** A request's response can grow through
  successive `kind: 2` pushes after its first sync, as reported in
  [agentsview#2455](https://github.com/kenn-io/agentsview/issues/2455).
  Reverified against `requestSchema.response` in the pinned
  [chatSessionOperationLog.ts](https://github.com/microsoft/vscode/blob/693614c9f239b49f6d13d55da7f1a851d5b82c36/src/vs/workbench/contrib/chat/common/model/chatSessionOperationLog.ts),
  which tracks the response array's mutations. VS Code Copilot and Positron
  sync replace existing messages; data version 154 reparses their sources in
  place to repair replies already stored before completion. Nonempty native
  `requestId` values identify user and assistant messages with distinct
  provider and role prefixes, so pins survive changing tool summaries. Older
  replies gain that pin identity only when the unchanged user prompt and
  nonzero request timestamp identify one request in both transcripts and the
  incoming assistant ID is unique. Ordinary sync, full rebuilds, and
  PostgreSQL pushes share that guarded conversion. PostgreSQL pushes match
  remote pins against the incoming publication snapshot, preserving
  remote-only pins and their notes. Windsurf's synthesized request IDs remain
  excluded from message identity.
- **Session names (2026-09-30):** The session's `customTitle` holds both a name
  set with `/rename` and the title VS Code generates after the first request;
  nothing marks which one it is. See `setSessionTitle` and
  `generateInitialChatTitleIfNeeded` in
  [chatServiceImpl.ts](https://github.com/microsoft/vscode/blob/dbe8e0c73259d428bc817f504a47fba232b95aa1/src/vs/workbench/contrib/chat/common/chatService/chatServiceImpl.ts)
  at `dbe8e0c73259d428bc817f504a47fba232b95aa1`. Agentsview uses
  `customTitle` as the session name. The first message falls back to it only
  when the session has no user text. Positron and Windsurf share this
  decoding.
- **System-initiated requests (checked 2026-12-22):** VS Code sends a chat
  request itself when a background terminal finishes, exits, or may need
  input, and marks it `isSystemInitiated: true`
  ([runInTerminalTool.ts](https://github.com/microsoft/vscode/blob/1c91914aed890a383db08033967cda600038c34a/src/vs/workbench/contrib/terminalContrib/chatAgentTools/browser/tools/runInTerminalTool.ts#L3226-L3233)).
  Both the
  [snapshot](https://github.com/microsoft/vscode/blob/1c91914aed890a383db08033967cda600038c34a/src/vs/workbench/contrib/chat/common/model/chatModel.ts#L3938)
  and the
  [operation log](https://github.com/microsoft/vscode/blob/1c91914aed890a383db08033967cda600038c34a/src/vs/workbench/contrib/chat/common/model/chatSessionOperationLog.ts#L179)
  persist the flag. Agentsview stores the request text as a hidden system
  row, outside prompt counts and first messages. The reply and its usage stay.
  Reported in [#4335](https://github.com/kenn-io/agentsview/issues/4335) from
  a synthetic session; no real artifact was checked. Positron and Windsurf
  share this decoding, but neither was checked for the flag. Data version 249
  reparses all three in place (`TestTypedPrompt`).

## Windsurf (`windsurf`)

- **Format:** VS Code-compatible workspace `state.vscdb` rows whose keys and
  values encode Windsurf tabs and conversation bubbles.
- **Evidence:** `no-public-source`.
- **Upstream:** The first-party
  [Windsurf documentation](https://docs.windsurf.com/) and public Codeium
  repositories were searched 2026-07-19; no producer source or authoritative
  workspace-state schema was found. For a reproducible independent reader,
  clone `https://github.com/veverke/chatwizard.git` at
  `d5d4eebb610da04cdd656be83016973281d82eff`; its pinned
  [workspace discovery](https://github.com/veverke/chatwizard/blob/d5d4eebb610da04cdd656be83016973281d82eff/src/readers/windsurfWorkspace.ts)
  and
  [`cascade.sessionData` parser](https://github.com/veverke/chatwizard/blob/d5d4eebb610da04cdd656be83016973281d82eff/src/parsers/windsurf.ts)
  document the cross-platform `state.vscdb` locations and a directly
  observed key/value shape. This is consumer evidence, not Windsurf authority.
- **Usage and cost:** The consumed state exposes no reliable token, cache,
  reasoning, or USD fields. Windsurf credit accounting is not converted to
  monetary cost.
- **Agentsview:** `internal/parser/windsurf/windsurf_provider.go` and the shared
  VS Code-state helpers; database keys are reverse-engineered implementation
  evidence. A tab's `chatTitle` becomes the shared `customTitle` and so the
  session name; whether Windsurf ever sets it from a user rename is unknown.

## Trae (`trae`)

- **Format:** VS Code-compatible workspace and global `state.vscdb` files with a
  JSON session list stored under the `memento/icube-ai-agent-storage`
  `ItemTable` key.
- **Evidence:** `no-public-source`.
- **Upstream:** Trae's first-party [product site](https://www.trae.ai/) and the
  official `https://github.com/Trae-AI/Trae.git` repository at
  `d9386061fd45805f00fd74e09f35566deb4d5a79` were searched 2026-07-21. The
  repository contains product notices rather than the desktop producer, and
  neither source publishes the `state.vscdb` key or an authoritative session
  schema.
- **Usage and cost:** The consumed session list provides optional model identity
  but no token, cache, reasoning, credit, or USD fields. Agentsview leaves
  usage and cost unavailable rather than estimating them.
- **Agentsview:** `internal/parser/trae/trae_provider.go`; the storage key and
  JSON shape are based on observed local databases and controlled fixtures.
  Reverified 2026-08-19 with a controlled two-session database reduced to one
  session and then zero sessions, plus a deleted container: complete parses
  retain emitted members and mark removed members source-missing, missing
  whole containers preserve archived members, and unsupported encrypted
  layouts remain non-authoritative for archive reconciliation.
- **Sessions without messages (2026-12-10):** Legacy stores list title-only
  drafts (`sessionId`, `title`, `createdAt`, `updatedAt`, `messages: []`) next
  to real sessions; issue #3813 found one or more in each of 35 legacy
  workspace stores. A draft holds no transcript, so the parser omits it and
  still reports a complete store, and a store that lists only drafts is a
  valid empty store. The encrypted layout leaves stubs of the same shape
  (`isCurrent`, `sessionId`, `messages: []`, per issue #1210) and keeps their
  transcripts in an encrypted `ModularData/ai-agent/database.db` beside the
  profile. When that file is present, whatever the profile directories are
  named, a stub keeps its store incomplete, so it never lets sync mark an
  archived chat missing, and a store that lists only stubs under a default
  profile root stays the unsupported layout. Coverage:
  `TestTraeLegacyDraftsKeepContainerComplete`,
  `TestTraeEncryptedStubKeepsArchivedMemberPresent`, and
  `TestSyncTraeLegacyDraftsDoNotFailPasses`.

## Visual Studio Copilot (`visualstudio-copilot`)

- **Format:** OpenTelemetry JSONL spans exported by Visual Studio's GitHub
  Copilot integration.
- **Evidence:** `no-public-source`.
- **Upstream:** GitHub's
  [Copilot usage metrics documentation](https://docs.github.com/en/copilot/reference/copilot-usage-metrics)
  and the OpenTelemetry
  [generative-AI semantic conventions](https://opentelemetry.io/docs/specs/semconv/gen-ai/)
  were checked 2026-07-19. They are supplemental usage-semantics references;
  Visual Studio's emitting implementation, persisted exporter format, and
  on-disk configuration are not public.
- **Usage and cost:** Spans persist `gen_ai.usage.input_tokens` and
  `gen_ai.usage.output_tokens`, with model attributes when emitted. Cache and
  reasoning splits are absent in the consumed data. Copilot credits are not
  USD; Agentsview does not synthesize a currency value from them.
- **Agentsview:** `internal/parser/visualstudio/visualstudio_copilot.go`,
  `internal/parser/visualstudio/visualstudio_copilot_provider.go`, and
  `docs/internal/visual-studio-copilot-traces.md`.

## Pi (`pi`)

- **Provider errors:** When `message.stopReason` is `"error"`, prefix the
  assistant reply and dialogue with `API Error: ` and `message.errorMessage`
  so the outcome classifier sees the failure even after a partial reply. See
  `AssistantMessage` in
  [Pi's types](https://github.com/earendil-works/pi/blob/acaa253cc8e3f159e6100b6f3874861b1f0bfc99/packages/ai/src/types.ts),
  the same file in the pinned Oh My Pi, OMO (senpi), and Prime Agent
  sources, and StepCode's pinned session format below.

- [UserMessage](https://github.com/earendil-works/pi/blob/f1c587dde39025c75d7397bc14532d8fa5c001d9/packages/ai/src/types.ts)
  accepts a string or an array of text and image blocks. Images can accompany
  a skill expansion.

- **Tool results (2026-12-19):** Pi's
  [agent loop](https://github.com/earendil-works/pi/blob/f1c587dde39025c75d7397bc14532d8fa5c001d9/packages/agent/src/agent-loop.ts#L774-L787)
  writes `isError` on each `toolResult`. The
  [session manager](https://github.com/earendil-works/pi/blob/f1c587dde39025c75d7397bc14532d8fa5c001d9/packages/coding-agent/src/core/session-manager.ts#L1053-L1061)
  stores it under `message`. Data version 241 reparses the Pi family so
  explicit success or failure takes precedence over text in tool output.
  Results without a flag keep content-based detection.

- **Raw capture (2026-12-09):** Reverified against the pinned upstream sources
  and synthetic capture, upload, and hosted replay fixtures across Pi, Oh My
  Pi, OMO, StepCode, and Prime Agent. Raw plans preserve primary physical
  JSONL bytes (including malformed files) and include valid in-root parent
  transcripts consulted for fork or subagent lineage, omitting non-session,
  unreadable, out-of-root, unsafe symlink, and case-colliding dependencies.
  Hosted replay confines parent header reads via `os.Root` and derives project
  and skill metadata lexically without touching worker filesystems. Coverage:
  `TestPiRawCaptureFamily`, `TestPiRawCaptureDiscoveryErrorsAndSymlinkCycles`,
  `TestPiRawCaptureParentSafetyAndValidation`,
  `TestProviderParserHostedPiFamilyParents`,
  `TestProviderParserHostedStoredParentReference`,
  `TestLocalReparseKeepsPiParentLinks`, `TestImporterKeepsPiParentLinks`, and
  `TestPiRawSyncCaptureUploadDeriveLifecycle`.

- **Dialogue projection:** Reverified 2026-10-17 against Pi block-order and
  ingest fixtures. Text blocks retain quoted markers, thinking blocks populate
  `thinking_text`, and tool calls retain their separate inputs and results.
  OMP, OMO, Prime Agent, and StepCode share this parser.

- **Format:** A tree-structured JSONL log with a session header and entries
  connected by `id` and `parentId`.

- **Evidence:** `source`.

- **Upstream:** Clone `https://github.com/earendil-works/pi.git` at
  `f1c587dde39025c75d7397bc14532d8fa5c001d9`; see the pinned
  [session format](https://github.com/earendil-works/pi/blob/f1c587dde39025c75d7397bc14532d8fa5c001d9/packages/coding-agent/docs/session-format.md)
  and
  [session manager](https://github.com/earendil-works/pi/blob/f1c587dde39025c75d7397bc14532d8fa5c001d9/packages/coding-agent/src/core/session-manager.ts),
  plus the
  [skill documentation](https://github.com/earendil-works/pi/blob/f1c587dde39025c75d7397bc14532d8fa5c001d9/packages/coding-agent/docs/skills.md)
  and
  [skill loader](https://github.com/earendil-works/pi/blob/f1c587dde39025c75d7397bc14532d8fa5c001d9/packages/coding-agent/src/core/skills.ts).

- **Message identity (2026-12-14):** In
  [pi-coding-agent 1.10.0](https://registry.npmjs.org/@earendil-works/pi-coding-agent/-/pi-coding-agent-1.10.0.tgz),
  `generateId` in `dist/core/session-manager.js` checks eight-hex-digit IDs
  against the current session. `appendMessage` records the entry timestamp.
  Both `createBranchedSession` and `forkFrom` copy the ID and timestamp.
  AgentsView uses `id@timestamp` so forks share usage and unrelated replies
  with the same ID at different times count separately. Data version 238
  updates stored Pi messages and reparses available Pi files. V1 and pre-52
  rows without stored IDs stay unscoped unless a reparse supplies an ID.

- **Usage and cost:** Assistant messages persist input and output tokens plus
  cache-read and cache-write/creation values in nested or historical flat
  shapes. Model IDs are present. Agentsview catalog-prices the tokens. Data
  version 81 reparses existing Pi-family archives after adding the flat
  `cacheWrite` spelling. Each assistant message also stores `usage.cost.total`
  in USD, which
  [`calculateCost`](https://github.com/earendil-works/pi/blob/f1c587dde39025c75d7397bc14532d8fa5c001d9/packages/ai/src/models.ts#L639)
  estimates from the model registry; custom models have zero rates and
  record $0. Agentsview keeps it as a recorded cost (data version 176), which
  prices the message only when the catalog has no rate for its model.
  Reverified 2026-11-11.

- **Usage entries (2026-12-14):** Checked against Pi at
  `45d5f6a1baca386fd61604767c8e5ec76c6fa8a5`: `UsageEntry` and `appendUsage`
  in `packages/coding-agent/src/core/session-manager.ts`, the writer in
  `packages/coding-agent/src/core/cache-warmer.ts`, and the `UsageEntry`
  section of `packages/coding-agent/docs/session-format.md`. Since v0.86.0
  (upstream commit `c596d09d9`, "add prompt cache warming"), Pi appends a
  `{"type":"usage","kind","provider","model","usage"}` entry for each model
  request that is not an assistant message. Cache warming writes `kind`
  `cache_warm`, and extensions can write other kinds. The entry advances the
  tree leaf, so the next entry names it as `parentId`. Pi hides these entries
  from the conversation but adds them to session token and cost totals, and
  its format doc says consumers should count unknown kinds as normal usage. Pi
  1.9.1 warms only models that declare a `promptCache` lifetime, which its
  bundled catalog gives only to Claude models. A `modelOverrides` lifetime
  enables warming for others. A local Pi 1.9.1 run of an OpenAI model with
  such an override wrote one `cache_warm` entry during a five-minute tool
  call, with the same `usage` shape as assistant messages. Agentsview stores
  each entry as a hidden usage-only row with the entry's model, timestamp,
  tokens, and recorded cost, and bridges later entries to the nearest visible
  ancestor. It does not store `kind`. Data version 230 reparses Pi-family
  sources whose transcripts hold a usage entry.

- **Usage of compactions, summaries, and tools (checked 2026-12-31 in source, no
  recorded sample):**
  [Pi's totals](https://github.com/earendil-works/pi/blob/0e3a2b51a152dfcd348be1abfb057ecfe44f9ac8/packages/coding-agent/src/core/usage-totals.ts#L66-L83)
  include `usage` on `compaction` and `branch_summary` entries and on tool
  results. None names a model, so Agentsview uses the session's current one
  and Pi's recorded cost. A compaction keeps its usage on its own row, and a
  branch summary becomes a hidden usage-only row. Pi asks tools to return the
  [combined usage](https://github.com/earendil-works/pi/blob/0e3a2b51a152dfcd348be1abfb057ecfe44f9ac8/packages/coding-agent/docs/extensions.md)
  of their model calls, so that is a session total. In a fork whose parent
  file is gone, the totals of copied tool results count again. Tool results
  are read for Pi only, because Prime Agent already adds child usage to a
  reply. A result with a `details.results[].sessionFile`, as pi-subagents
  writes, is left out: that child has its own session, which counts when it is
  in a configured folder.

- **Reasoning effort:** Assistant messages store the Pi thinking level as
  `message.thinkingLevel`, written since Pi v0.99.0 (2026-09-29, upstream
  commit `540e174c72`, "Virtual models"). Older logs carry only
  `thinking_level_change` entries (`thinkingLevel`), which Pi has written
  since its first releases and appends on every effective change, including
  model switches. Pi types the stored value as a plain string, so Agentsview
  keeps whatever string Pi wrote (`off` through `max` today) in
  `reasoning_effort`. The inline value wins. Otherwise the latest
  `thinking_level_change` value applies, which backfills older logs; logs with
  neither leave it empty. Only assistant messages carry it. OMP writes the same
  entry type but may add a `configured` selector and a null `thinkingLevel`;
  null is ignored. Data version 151 reparses Pi-family archives to pick this
  up.

- **Directory configuration:** Reverified 2026-09-09 against
  [config.ts](https://github.com/earendil-works/pi/blob/acaa253cc8e3f159e6100b6f3874861b1f0bfc99/packages/coding-agent/src/config.ts)
  and
  [main.ts](https://github.com/earendil-works/pi/blob/acaa253cc8e3f159e6100b6f3874861b1f0bfc99/packages/coding-agent/src/main.ts).
  `PI_CODING_AGENT_DIR` replaces `~/.pi/agent`, with default sessions under
  `sessions/`. `PI_CODING_AGENT_SESSION_DIR` supplies the session directory
  directly and takes precedence over that default. Both accept tilde paths.
  The pinned
  [session manager](https://github.com/earendil-works/pi/blob/acaa253cc8e3f159e6100b6f3874861b1f0bfc99/packages/coding-agent/src/core/session-manager.ts)
  writes files directly into an explicit session directory; default sessions
  live one encoded project directory below the session root. Agentsview
  discovers both layouts. Reverified 2026-09-22 against
  [pi-subagents](https://github.com/nicobailon/pi-subagents) v0.70.1 at
  `9b8356d4351747a7108695344e0c26a7c85e84de`: the extension's
  `getSubagentSessionRoot` puts a child session under the parent transcript's
  stem (`<project>/<parent>/<runId>/run-N/session.jsonl`), forked children
  land one level over in `<parent>/forks/`, and a delegated child repeats the
  same shape below its own `session.jsonl`. Releases through v0.70.1 write
  fresh children with no `parentSession` header; forked children record the
  parent path as usual. Reverified 2026-10-29 against v0.77.0 at
  `1ac9b964eb9cda1662507c52f5277764637daccc`
  (`src/runs/shared/child-session.ts`, `parentSessionFile`): fresh children
  now record the launching session's file as `parentSession`, the same field
  Pi uses for forks, so the header alone cannot tell a subagent from a fork.
  Agentsview indexes a transcript at any depth. It links a fresh child at
  `<parent>/<runId>/run-N/session.jsonl` to `<parent>.jsonl` as a subagent
  when that parent is a Pi transcript, whether or not the header names a
  parent. The header's parent wins when both are present, and the run directory
  decides the type. A `parentSession` header outside that layout, such as a
  `/fork` or a run under an explicit `sessionDir` with no parent transcript
  above it, stays a fork or unlinked. A delegated child's own header names the
  child's `session.jsonl`, so the parent lookup ignores a sibling that is the
  child's own file. Checked 2026-09-23 against two local pi-subagents runs:
  the parent's `subagent` tool result records each child's path in
  `details.results[].sessionFile`, matching that layout. Checked 2026-10-29
  against 133 local run directories, with and without the header: all type as
  subagents with a parent, none resolve to themselves, and the other Pi
  sessions keep their fork type. Data version 156 reparses Pi-format archives.

- **Scoped recovery:** Reverified 2026-11-10 against the shared JSONL source set
  and Pi's streaming discovery adapter. Pi forwards requested scopes to the
  shared walker, so inaccessible session paths use
  [scoped retries][pi-scoped-retries] without changing configured source
  identities. The transcript format, parsed output, and data version are
  unchanged.

- **Artifact directories:** Reverified 2026-11-12 against pi-subagents at
  `7e2794efba0b727af51d08c36614ea939f1a827b`: the
  [artifact writer](https://github.com/nicobailon/pi-subagents/blob/7e2794efba0b727af51d08c36614ea939f1a827b/src/shared/artifacts.ts),
  the
  [session-root helper](https://github.com/nicobailon/pi-subagents/blob/7e2794efba0b727af51d08c36614ea939f1a827b/src/extension/index.ts),
  and the
  [child launcher](https://github.com/nicobailon/pi-subagents/blob/7e2794efba0b727af51d08c36614ea939f1a827b/src/runs/foreground/subagent-executor.ts).
  Session-local outputs go into a `subagent-artifacts` directory beside the
  transcript. Child transcripts use the parent transcript's stem as their
  directory, separately from artifacts. A local reproduction with a dangling
  package-cache symlink inside an artifact output caused incomplete Pi
  discovery and repeated reconciliation. Pi, OMO, and StepCode exclude
  `subagent-artifacts` descendants from discovery, changed-path mapping, and
  source lookup. They classify excluded changes as non-data so remote delta
  planning does not scan the provider. An explicitly configured root with that
  basename remains supported, including when a broader root also contains it.
  Nested child transcripts outside artifact directories remain discoverable,
  and unreadable session directories still report incomplete discovery. The
  transcript format, parsed output, and data version are unchanged.

- **Skill expansion (2026-11-20):** Reverified against the published
  [pi-coding-agent 1.5.2 npm tarball](https://registry.npmjs.org/@earendil-works/pi-coding-agent/-/pi-coding-agent-1.5.2.tgz),
  published 2026-11-10, SHA1 `26300ab187a9b5a6db0efc8dd4d41a6c6bfcd610`, in
  `dist/core/agent-session.js` (`parseSkillBlock` near line 63,
  `_expandSkillCommand` near line 1811); the source is
  [badlogic/pi-mono](https://github.com/badlogic/pi-mono) at
  `packages/coding-agent/src/core/agent-session.ts`. When the user types
  `/skill:NAME args`, `_expandSkillCommand` replaces the message text with
  `<skill name="NAME" location="PATH">\nReferences are relative to DIR.\n\nBODY\n</skill>`,
  appending `\n\nARGS` only when args are present. Pi's own parser matches
  `^<skill name="([^"]+)" location="([^"]+)">\n([\s\S]*?)\n<\/skill>(?:\n\n([\s\S]+))?$`,
  and Pi's TUI and HTML export render the block as a collapsed skill entry
  followed by the user's text. Across roughly 3,500 local Pi session files,
  all 101 `/skill:` expansions matched that regex and no other skill-injection
  format appeared in user messages. OhMyPi uses a separate custom message
  built from prompt templates, so it does not produce this format. Agentsview
  splits a matching user message (`internal/parser/pi/pi.go`,
  `piSkillExpansionRE` / `parsePiUserMessages`) into a `skill_invocation`
  system row (`[Skill: NAME]\nBODY\n[/Skill]`, source UUID `<entry id>:skill`)
  and a user row with the trimmed args, or `/skill:NAME` when there are none
  (source UUID `<entry id>`). Non-matching text is unchanged. Data version 188
  reparses Pi, OMP, OMO, StepCode, Direct API, and Prime Agent in place. Data
  version 237 also records the expansion name on the user row so each
  invocation counts once, independently of the system row.

- **User shell commands (2026-12-22):** Checked against Pi's
  [message types](https://github.com/earendil-works/pi/blob/fae3cd3f980d74370c01f2e8569d2dd4bc48bad7/packages/coding-agent/src/core/messages.ts)
  at `fae3cd3f980d74370c01f2e8569d2dd4bc48bad7` (`BashExecutionMessage`,
  `bashExecutionToText`, `bashTruncationNote`). A `!` command is a `message`
  entry with role `bashExecution` and the fields `command`, `output`,
  `exitCode`, `cancelled`, `truncated`, `fullOutputPath`, `fullOutputError`,
  and `excludeFromContext`. Pi sets `excludeFromContext` for `!!` commands and
  keeps them from the model, so Agentsview omits them and links their children
  to the nearest visible ancestor. Data version 241 reparses OMP, OMO,
  StepCode, Direct API, and Prime Agent archives, and Pi sessions whose
  transcripts may contain `bashExecution`.

- **Agentsview:** `internal/parser/pi/pi.go` and
  `internal/parser/pi/pi_provider.go`; alternate branches remain in the file
  but only the active ancestry is a conversation. Reverified 2026-09-03
  against 156 local Pi transcripts: the parser attributed 1,316 `read` calls
  whose `path` or `file_path` named a concrete `SKILL.md`, while shell
  commands that only mentioned the filename without reading it stayed
  unattributed. Reverified 2026-09-14 against the pinned
  [session format](https://github.com/earendil-works/pi/blob/f1c587dde39025c75d7397bc14532d8fa5c001d9/packages/coding-agent/docs/session-format.md)
  and
  [session manager](https://github.com/earendil-works/pi/blob/f1c587dde39025c75d7397bc14532d8fa5c001d9/packages/coding-agent/src/core/session-manager.ts):
  native Pi persists the parent of `/fork`, `/clone`, and
  `newSession({ parentSession })` sessions as a `parentSession` file path to
  the parent transcript, whose header UUID is authoritative even where the
  filename stem diverges (explicit `--session` paths skip the default
  `timestamp_session-id` naming). Agentsview resolves that path against the
  referenced sibling's header UUID, falls back to the filename stem when the
  referenced file is unavailable, and classifies native Pi sessions with a
  parent as forks. Because the default filename does not contain the header
  UUID, identity lookup that arrives with only a bare header UUID and no
  stored path or fingerprint hint scans discovered session headers after the
  filename and directory lookups miss. Data version 109 reparses stored native
  Pi sessions to repair lineage edges and fork classification.

- **Copied fork messages:** A Pi fork gets a new header timestamp and keeps the
  original timestamps on copied entries. When the parent named by
  `parentSession` or legacy `branchedFrom` has a session header with valid
  JSON, Agentsview treats messages timestamped before the fork's header as
  copied: it stores them with `source_type = 'inherited'` and no usage, and
  skips copied usage entries. Otherwise copied entries keep their usage, since
  they may be its only record. A parent that appears or disappears later
  doesn't trigger a reparse of the fork. When the parent is readable but
  outside the configured Pi folders, the copied messages aren't counted until
  that folder is added. Other Pi-family agents are unaffected. Data version
  252 reparses existing Pi sessions.

## Pi Roam (`pi-roam`)

- **Format:** One SQLite database per session at
  `<root>/<pi>/workers/<session>/store.sqlite`, in WAL mode while the session
  runs. `pi.harness.durable:conversations` holds the main conversation (ID 1)
  and one per subagent, whose `owner_conversation_id` names its parent. A
  forked conversation refers to its parent's entries and does not copy them.
  `pi.harness.durable:entries` is append-only and ordered by `id`; compaction
  (`pi.compaction`) and reset (`pi.reset`) keep earlier entries. Entry IDs are
  unique only within one store. `record.model` holds messages in the shape of
  Pi's session messages. An input's `data.author.kind` says who wrote it. Its
  first content block is the `<sender>` tag Pi Roam adds for the model,
  followed by a digest of people's chat when `data.chat` is set. The `$v` and
  `record$v` columns carry the row and record versions.
- **Evidence:** `source`.
- **Upstream:** Clone `https://github.com/earendil-works/pi.git` at
  `a6f957f279b5ae6285b0e72070719d962ba17c20`.
    - [Data directory](https://github.com/earendil-works/pi/blob/a6f957f279b5ae6285b0e72070719d962ba17c20/packages/env/src/paths.ts)
    - [Session directory](https://github.com/earendil-works/pi/blob/a6f957f279b5ae6285b0e72070719d962ba17c20/apps/roam/plugins/runner/local-runner.ts)
    - [Tables](https://github.com/earendil-works/pi/blob/a6f957f279b5ae6285b0e72070719d962ba17c20/packages/durable/src/storage/store/tables.ts)
    - [Input entries](https://github.com/earendil-works/pi/blob/a6f957f279b5ae6285b0e72070719d962ba17c20/apps/roam/plugins/harness/contract.ts)
    - [Version policy](https://github.com/earendil-works/pi/blob/a6f957f279b5ae6285b0e72070719d962ba17c20/apps/roam/docs/data.md)
- **Fixture:** The store in
  `internal/parser/testdata/data-version-corpus/pi-roam` was written by that
  revision with a scripted model, then reduced to these two tables with
  synthetic text.
- **Usage and cost:** Assistant messages carry Pi's `usage` object, including
  `cost.total` in USD, and follow the Pi rules above. Compaction requests,
  failed ones included, and cache refreshes are recorded only in the
  [`pi.usage` totals](https://github.com/earendil-works/pi/blob/a6f957f279b5ae6285b0e72070719d962ba17c20/packages/durable/src/harness/usage.ts),
  which have no request times. AgentsView reads neither these totals nor the
  optional `usage` of tool results, so its costs can be lower than Pi Roam's.
- **Agentsview:** `internal/parser/pi/pi_roam.go` and
  `internal/parser/pi/pi_roam_provider.go`. Any row or record version other
  than 1 fails the parse and preserves the stored session. Names, folders, and
  archive state live in `<root>/<pi>/server/store.sqlite`, which also holds
  credentials; AgentsView never opens it, and Pi Roam roots stay out of remote
  sync. The text of mentioned files and things stays at the end of a user
  message. A reset without handoff text adds no boundary.

## Prime Agent (`prime-agent`)

- **Raw capture (2026-12-09):** Reverified for flat session roots and
  path-valued fork parents using the shared Pi-family raw capture planner
  (`internal/parser/pi/pi_raw_capture.go`). Coverage:
  `TestPiRawCaptureFamily`, `TestProviderParserHostedPiFamilyParents`, and
  `TestPiRawSyncCaptureUploadDeriveLifecycle`.

- **Format:** Pi-family, tree-structured JSONL with current saved sessions
  stored directly under a flat session directory.

- **Evidence:** `source`.

- **Upstream:** Clone `https://github.com/PrimeIntellect-ai/prime-agent.git` at
  `0e0d23391bcd879f1aea70dbda4d07dda7970b34`; see the pinned

    [session format](https://github.com/PrimeIntellect-ai/prime-agent/blob/0e0d23391bcd879f1aea70dbda4d07dda7970b34/packages/coding-agent/docs/session-format.md),

    [session types and persistence](https://github.com/PrimeIntellect-ai/prime-agent/blob/0e0d23391bcd879f1aea70dbda4d07dda7970b34/packages/coding-agent/src/core/session-manager.ts),
    and
    [configuration paths](https://github.com/PrimeIntellect-ai/prime-agent/blob/0e0d23391bcd879f1aea70dbda4d07dda7970b34/packages/coding-agent/src/config.ts).

- **Usage and cost:** Assistant messages persist input, output, cache-read, and
  cache-write tokens with model IDs. `child_usage_attributed` entries replace
  a target assistant message's usage with the persisted aggregate that
  includes RLM child work. Agentsview consumes that aggregate and
  catalog-prices the normalized tokens rather than trusting the producer's
  persisted cost object. Attribution is applied in file order: records for an
  unknown target are ignored, and the last aggregate for a known target wins.
  Prime Agent full parses replace stored messages because a later append can
  retroactively update an earlier assistant message.

- **RLM child sessions (checked 2027-01-01):** Current Prime Agent releases
  write RLM child sessions under sibling
  `~/.prime/agent/session-artifacts/<parent_session_id>/<child_id>/*.jsonl`
  ([`rlm_host.rs`](https://github.com/PrimeIntellect-ai/prime-agent/blob/1e2bfc6b204c0e788a5d029886ce68ce9935b8fa/crates/pa-core/src/session_engine/rlm_host.rs#L389-L404))
  and no longer write `child_usage_attributed` to the parent. Agentsview
  adds `.prime/agent/session-artifacts` to the default roots, archives each
  child linked to its parent as `subagent`, and suppresses child token totals
  when the parent transcript already carries `child_usage_attributed` so older
  archives never double-count usage. Data version 297 covers Prime Agent.

- **Agentsview:** Prime Agent is registered through the Pi-family parser in
  `internal/parser/pi/pi.go` and `internal/parser/pi/pi_provider.go`, with its
  own flat-root discovery, `prime-agent:` session identity, and
  `parentSession` path handling. Reverified 2026-08-06 against a live Prime
  Agent v0.7.0 session: the flat transcript filename UUID can differ from the
  session header UUID, so canonical ID lookup falls back to scanning session
  headers. Stored file and fingerprint hints remain advisory during
  identity-based lookup: Agentsview accepts one only when its header identity
  matches the requested Prime Agent session. Parent lineage accepts both POSIX
  and Windows separators and resolves the referenced sibling transcript's
  header UUID from the configured session root before trying the original
  persisted path; when neither file is available, the filename UUID remains
  the explicit fallback. Upstream defines `parentSession` for sessions derived
  through `/fork`, `/clone`, or `newSession({ parentSession })`, so Agentsview
  records that lineage as a fork. The same artifact persisted OpenAI Codex
  model identity and per-message input and output usage in the documented
  Pi-family fields. Support targets v0.7.0's current flat layout; that
  producer migrates older per-project sessions before normal session listing.

## OMO (`omo`)

- **Raw capture (2026-12-09):** Reverified for recursive sessions, structural
  subagent parents, and Pi-compatible fork headers using the shared Pi-family
  raw capture planner. Coverage: `TestPiRawCaptureFamily`,
  `TestProviderParserHostedPiFamilyParents`, and
  `TestPiRawSyncCaptureUploadDeriveLifecycle`.

- **Format:** Pi-family, tree-structured JSONL, one file per session under an
  encoded working-directory folder below `~/.omo/agent/sessions/`.

- **Evidence:** `source`.

- **Upstream:** Clone `https://github.com/code-yeongyu/senpi.git` at
  `b50f58c8a21b0e94b12c4269a9a8c608e03d308c` (tag `v2026.9.28-7`, the engine
  omo-ai 5.1.0 pins). The `omo` command from oh-my-openagent runs senpi, a Pi
  fork, under an OMO brand profile. See the pinned
  [session format](https://github.com/code-yeongyu/senpi/blob/b50f58c8a21b0e94b12c4269a9a8c608e03d308c/packages/coding-agent/docs/session-format.md),
  [session manager][omo-session-manager], and
  [configuration paths][omo-configuration-paths]. The brand profile comes from
  `https://github.com/code-yeongyu/oh-my-openagent.git` at
  `d69d696acb3a2fddffc6a4a8bdfa7b94c6f4aef0`: its
  [launcher](https://github.com/code-yeongyu/oh-my-openagent/blob/d69d696acb3a2fddffc6a4a8bdfa7b94c6f4aef0/packages/omo-native/bin/lib/launcher.js)
  sets config directory `.omo`, the nested `agent` layout, and environment
  prefix `OMO`, and its
  [package manifest](https://github.com/code-yeongyu/oh-my-openagent/blob/d69d696acb3a2fddffc6a4a8bdfa7b94c6f4aef0/packages/omo-native/package.json)
  pins the senpi version.

- **Usage and cost:** Assistant messages persist input, output, cache-read, and
  cache-write tokens with a model ID and a producer cost object, the same
  shape as Pi. Agentsview catalog-prices the tokens.

- **Delegated child sessions (checked 2027-01-01):** OMO stores delegated child
  transcripts under
  `~/.omo/agent/projects/<project>/senpi-task/children/<task_id>/sessions/<task_id>/*.jsonl`;
  see
  [session-dir.ts](https://github.com/code-yeongyu/oh-my-openagent/blob/e07718f5bbb015cb02a9a13982a9674b22803193/packages/senpi-task/src/tools/output/transcript/session-dir.ts#L8-L14)
  and
  [project-state-directory.ts](https://github.com/code-yeongyu/oh-my-openagent/blob/e07718f5bbb015cb02a9a13982a9674b22803193/packages/senpi-task/src/store/project-state-directory.ts#L85-L110).
  Task metadata lives in `senpi-task/tasks/<task_id>.json`
  (`parent_session_id`, `root_session_id`, `name`). Agentsview adds
  `.omo/agent/projects` to the default roots, discovers delegated child
  transcripts, and links each to its parent as `subagent`. Data version 297
  covers OMO.

- **Agentsview:** OMO is registered through the Pi-family provider in
  `internal/parser/pi/pi.go` and `internal/parser/pi/pi_provider.go` with its
  own `omo:` session identity, so its sessions never share the Pi or Oh My Pi
  agent. It reuses Pi's recursive discovery, header-ID lookup, and
  `parentSession` fork and subagent lineage. `OMO_DIR` or `omo_dirs` override
  the default directory. Sessions indexed earlier through a `PI_DIR` override
  that pointed at `~/.omo` keep their `pi:` rows.

## Oh My Pi (`omp`)

- **Raw capture (2026-12-09):** Reverified for project sessions, nested
  structural subagent parents, leading title slots, and explicit path-valued
  parents using the shared Pi-family raw capture planner. Coverage:
  `TestPiRawCaptureFamily`, `TestProviderParserHostedPiFamilyParents`,
  `TestProviderParserHostedStoredParentReference`, and
  `TestPiRawSyncCaptureUploadDeriveLifecycle`.

- **Format:** Pi-family JSONL with Oh My Pi session entry and persistence
  extensions.

- **Evidence:** `source`.

- **Upstream:** Clone `https://github.com/can1357/oh-my-pi.git` at
  `39c95e5e29b1c8b082059f57421ce445c3dffdd4`; see
  [session-entries.ts](https://github.com/can1357/oh-my-pi/blob/39c95e5e29b1c8b082059f57421ce445c3dffdd4/packages/coding-agent/src/session/session-entries.ts),

    [session-persistence.ts](https://github.com/can1357/oh-my-pi/blob/39c95e5e29b1c8b082059f57421ce445c3dffdd4/packages/coding-agent/src/session/session-persistence.ts),
    and
    [usage.ts](https://github.com/can1357/oh-my-pi/blob/39c95e5e29b1c8b082059f57421ce445c3dffdd4/packages/ai/src/usage.ts).
    Skill attribution follows the pinned
    [skill protocol](https://github.com/can1357/oh-my-pi/blob/39c95e5e29b1c8b082059f57421ce445c3dffdd4/packages/coding-agent/src/internal-urls/skill-protocol.ts)
    and
    [shell URL resolver](https://github.com/can1357/oh-my-pi/blob/39c95e5e29b1c8b082059f57421ce445c3dffdd4/packages/coding-agent/src/tools/bash-skill-urls.ts).

- **Parent format (2026-10-29):** Reverified against the producer change at
  [the source commit](https://github.com/can1357/oh-my-pi/commit/ababe481f1d3137b681b5c61f89f67541628507b).
  The change was merged in
  [the mainline commit](https://github.com/can1357/oh-my-pi/commit/34f8df5103ecbb63838b0af7aaf5b0818383f7a8).
  It shipped in
  [v18.2.1](https://github.com/can1357/oh-my-pi/releases/tag/v18.2.1).
  Ordinary task children previously omitted `parentSession`; fresh children
  with a persisted parent now store the parent transcript's path. Reopening a
  child preserves its existing header. The session format stays at version 3.
  Other fork and context-copy paths can store a raw parent ID, as shown by the
  pinned
  [session manager](https://github.com/can1357/oh-my-pi/blob/39c95e5e29b1c8b082059f57421ce445c3dffdd4/packages/coding-agent/src/session/session-manager.ts).

- **Lineage resolution:** Agentsview preserves raw parent IDs and resolves
  path-valued parents through valid transcript headers, including leading
  title slots and V1 filename identities. Matching local parents can resolve
  stale paths after a session tree moves. Nested transcripts with a valid
  structural parent are classified as subagents whether their header supplies
  a parent or not; explicit lineage takes precedence over directory evidence.
  Missing, malformed, or non-session path targets stay unresolved instead of
  becoming filename-derived IDs, and the child transcript is retained. Data
  version 158 reparses available OMP sources in place without changing session
  or source identities. Sources that are unavailable stay preserved.

- **Usage and cost:** Pi-family usage persists input, output, cache-read, and
  cache-write tokens with a model. Agentsview derives monetary cost from the
  catalog; provider reporting notes are not treated as exact persisted USD.

- **Agentsview:** Oh My Pi is registered through the Pi-family provider in
  `internal/parser/pi/pi.go` and `internal/parser/pi/pi_provider.go`.
  Reverified 2026-09-03 that OMP exposes on-demand skill content through
  `read` calls with a `skill://<name>` path, percent-decodes namespaced skill
  names, and accepts a relative resource path after the name. Agentsview
  attributes only the URI in the Pi-family read path and decodes the name
  before storing it.

## StepCode (`stepcode`)

- **Raw capture (2026-12-09):** Reverified for recursive project sessions and
  Pi-compatible parent headers using the shared Pi-family raw capture planner.
  Coverage: `TestPiRawCaptureFamily`,
  `TestProviderParserHostedPiFamilyParents`, and
  `TestPiRawSyncCaptureUploadDeriveLifecycle`.

- **Format:** Pi-family JSONL. StepCode distributes the Pi coding-agent harness
  as a product, so it reuses Pi's session file, entry types, and tree
  structure without modification.

- **Evidence:** `source`.

- **Upstream:** Clone `https://github.com/stepfun-ai/Step-Code.git` at
  `519e4de4ed2162d3667be1821cb92ada6b884e5a`; see the pinned
  [session format](https://github.com/stepfun-ai/Step-Code/blob/519e4de4ed2162d3667be1821cb92ada6b884e5a/packages/coding-agent/docs/session-format.md)
  and
  [Step integration](https://github.com/stepfun-ai/Step-Code/blob/519e4de4ed2162d3667be1821cb92ada6b884e5a/packages/coding-agent/docs/step-integration.md),
  plus
  [third-party notices](https://github.com/stepfun-ai/Step-Code/blob/519e4de4ed2162d3667be1821cb92ada6b884e5a/THIRD_PARTY_NOTICES.md).
  The integration page states that the product entrypoint is an adapter over
  the Pi coding-agent runtime that keeps Pi's `SessionManager` class, JSONL
  format, and tree operations unchanged while binding that manager to the
  StepCode agent root. The session-format page documents
  `~/.stepcode/agent/sessions/<encoded-cwd>/` and the
  `<timestamp>_<session-id>.jsonl` naming. StepCode is public and MIT-licensed;
  its notices state that it is derived from Pi, which is also MIT.

- **Usage and cost:** Pi-family usage persists input, output, cache-read, and
  cache-write tokens with a model. Agentsview derives monetary cost from the
  catalog.

- **Agentsview:** StepCode reuses the Pi-family provider in
  `internal/parser/pi/pi.go` and `internal/parser/pi/pi_provider.go`; no
  separate parser is needed. Its registry entry supplies its own agent root
  (`.stepcode/agent/sessions`) and its own session-ID prefix, so StepCode
  transcripts never merge into Pi's. `STEP_CODING_AGENT_DIR` re-roots the
  default sessions path and `STEP_CODING_AGENT_SESSION_DIR` replaces it
  outright, mirroring how Pi resolves the same pair of overrides;
  `STEPCODE_DIR` or `stepcode_dirs` override both. Because default filenames
  are timestamp-prefixed rather than header-UUID-named, identity lookup that
  arrives with only a bare header UUID falls back to a header scan. StepCode's
  own subagent and workflow runners spawn a child with
  `--session-id subagent-<uuid>` or `workflow-<run>-<agent>`
  ([helpers.ts](https://github.com/stepfun-ai/Step-Code/blob/519e4de4ed2162d3667be1821cb92ada6b884e5a/packages/coding-agent/src/features/subagent/helpers.ts)),
  so the child lands beside its parent in the same project directory with no
  `parentSession`. Agentsview classifies those IDs as subagents, the same
  prefix StepCode's resume picker hides, and leaves them unlinked because the
  parent transcript doesn't record the child ID.

## Direct API (`direct-api`)

- **Format:** A body-free subset of Pi v3 JSONL, written by tools that call
  model APIs directly instead of through a coding agent. Producers never write
  prompts, documents, or replies.

- **Evidence:** `no-public-source`.

- **Upstream:** None. AgentsView owns this contract, a subset of the Pi v3
  session format documented under Pi above; checked 2026-11-13.

- **Usage and cost:** Each assistant line carries input, output, cache-read, and
  cache-write tokens with a provider and model. Agentsview derives monetary
  cost from the catalog.

- **Contract:** The public line shapes and usage meaning are in
  [Direct API Sessions](../token-usage.md#direct-api-sessions).

- **Agentsview:** Direct API reuses the Pi-family provider in
  `internal/parser/pi/pi.go` and `internal/parser/pi/pi_provider.go`; no
  separate parser is needed. Its registry entry supplies the default directory
  (`.agentsview/direct-api`), the `DIRECT_API_DIR` override, the
  `direct_api_dirs` config key, and the `direct-api:` session-ID prefix, so
  these sessions never merge into Pi's. Sessions are found at any depth below
  the directory, and a bare header UUID falls back to a header scan. Cost is
  derived from the catalog.

## Qwen Code (`qwen`)

- **Rewinds:** When someone rewinds a session,
  [Qwen Code](https://github.com/QwenLM/qwen-code/blob/db5af06d/packages/core/src/services/chatRecordingService.ts)
  leaves the old records in the file and adds a `system` record with the
  subtype `rewind`. Its `parentUuid` holds the ID of the last record to keep,
  and everything between that record and the rewind is dropped. A null
  `parentUuid` drops everything before the rewind. AgentsView shows one
  assistant turn as one message, so a rewind to a point inside a turn hides
  the whole turn.

- [File processing](https://github.com/QwenLM/qwen-code/blob/076427650d363ce9e9a0962f389361b474c170dc/packages/core/src/utils/fileUtils.ts#L1415-L1417)
  uses the Gemini part format for images. The recorder saves these parts and
  tool responses under `message.parts`.

- **Format:** Gemini-derived project chat-record JSONL.

- **Evidence:** `source`.

- **Upstream:** Clone `https://github.com/QwenLM/qwen-code.git` at
  `076427650d363ce9e9a0962f389361b474c170dc`; see
  [chatRecordingService.ts](https://github.com/QwenLM/qwen-code/blob/076427650d363ce9e9a0962f389361b474c170dc/packages/core/src/services/chatRecordingService.ts)
  and
  [tokenUsageService.ts](https://github.com/QwenLM/qwen-code/blob/076427650d363ce9e9a0962f389361b474c170dc/packages/core/src/services/tokenUsageService.ts).

- **Subagents:** Qwen Code writes each background subagent's transcript to
  `<project>/subagents/<parent>/agent-<id>.jsonl`; see
  [agent-transcript.ts](https://github.com/QwenLM/qwen-code/blob/0a4b9d4f/packages/core/src/agents/agent-transcript.ts).
  Its records carry the parent's session ID, so Agentsview builds a separate
  ID from the path, `qwen:<parent>:subagent:agent-<id>`, and links it to
  `qwen:<parent>` unless the sidecar names a `parentAgentId`. In that case,
  the parent is `qwen:<parent>:subagent:agent-<parentAgentId>`, with
  characters outside `[A-Za-z0-9_-]` replaced by underscores as in Qwen’s
  filenames. When an assistant message has no model, Agentsview uses `model`
  from the `agent-<id>.meta.json` beside the transcript, or
  `persistedCliFlags.model` if that is empty. Token usage from a record with
  no text, thought, or tool call counts toward the assistant turn around it. A
  turn made only of such records becomes a hidden usage-only row.

- **Tool results:**
  [coreToolScheduler.ts](https://github.com/QwenLM/qwen-code/blob/076427650d363ce9e9a0962f389361b474c170dc/packages/core/src/core/coreToolScheduler.ts#L897-L934)
  writes failures and cancellations to `functionResponse.response.error`.
  Agentsview reads that text when `response.output` is absent.

- **Usage and cost:** `usageMetadata` supplies prompt, candidate/output,
  cached-content, thoughts, and total tokens. Price is catalog-derived. Qwen's
  [OpenAI converter](https://github.com/QwenLM/qwen-code/blob/076427650d363ce9e9a0962f389361b474c170dc/packages/core/src/core/openaiContentGenerator/converter.ts#L1253-L1285)
  includes thoughts in candidates. Agentsview adds thoughts to output only
  when prompt, candidates, and thoughts sum to the reported total. A missing
  prompt or candidate count is zero in that sum. Requests with no prompt,
  candidate, or cached count are skipped.

- **Request boundaries (2026-12-22 at the pinned commit):**
  [geminiChat.ts](https://github.com/QwenLM/qwen-code/blob/076427650d363ce9e9a0962f389361b474c170dc/packages/core/src/core/geminiChat.ts#L3944-L3984)
  records one assistant turn after each model stream ends, with the last
  usage the stream reported. Each assistant record with token counts and with
  text, thought, or a tool call is therefore one request. Agentsview stores it
  as one usage record with that request's model and timestamp, even when a
  visible reply combines several requests. The record's `uuid` identifies the
  request, so a shortened transcript keeps the usage records already archived
  and a returning request counts once. The reply keeps the summed output and
  largest prompt for display. Data version 279 reparses available Qwen Code
  sources in place; sessions whose source is gone keep their combined usage.

- **Requests without a reply (checked 2026-12-31 in source, no recorded
  sample):** Qwen Code saves
  [every request](https://github.com/QwenLM/qwen-code/blob/ad398b484dc0205973f673b0a51847d72c2beee9/packages/core/src/telemetry/loggers.ts#L191-L216)
  as a `ui_telemetry` record. A reply is also an assistant record, so
  Agentsview reads from telemetry only compressions (`timing_excluded`, or a
  `compress-` prompt ID) and permission checks (`permission_classifier`). It
  stores each as a usage record keyed by the telemetry record's `uuid`. An
  automatic compression from a version without `timing_excluded` looks like a
  reply and is not counted.

- **Usage-only records (checked 2026-11-11 at the pinned commit):**
  [geminiChat.ts](https://github.com/QwenLM/qwen-code/blob/076427650d363ce9e9a0962f389361b474c170dc/packages/core/src/core/geminiChat.ts#L3906-L3931)
  throws before recording a reply with no text, thought, or function call,
  so that version doesn’t write usage-only replies to main chats. Older
  versions such as v0.12.0 did. AgentsView skips those records in main chats
  to preserve archived message positions, keeps their token counts in subagent
  transcripts, and keeps thought-only replies in both.

- **Session names (2026-09-30):** `/rename` and the title generator append
  `{"type":"system","subtype":"custom_title","systemPayload":{"customTitle":"<name>","titleSource":"manual"|"auto"}}`
  to the same chat JSONL, and the last record wins. Records written before
  `titleSource` existed omit it, and upstream treats them as user renames. See
  `renameSession` in
  [sessionService.ts](https://github.com/QwenLM/qwen-code/blob/17a9c84dfbbc208e984cf82c4f9487bdefc7e83a/packages/core/src/services/sessionService.ts)
  and `readSessionTitleInfoFromFileSync` in
  [sessionStorageUtils.ts](https://github.com/QwenLM/qwen-code/blob/17a9c84dfbbc208e984cf82c4f9487bdefc7e83a/packages/core/src/utils/sessionStorageUtils.ts)
  at `17a9c84dfbbc208e984cf82c4f9487bdefc7e83a`. Agentsview uses the latest
  user title as the session name, else the latest generated title. The first
  message falls back to that title only when the session has no user message.
  Managed sessions keep their title in a resource-store `session_metadata`
  record, which Agentsview does not read.

- **Skills (checked 2026-12-23):** A `skill` tool call names the skill in
  `args.skill`; see
  [skill.ts](https://github.com/QwenLM/qwen-code/blob/ca5487e19d5a415befe58e7c7025c98c65b18034/packages/core/src/tools/skill.ts#L36-L41).
  Agentsview records it as the call's skill name. A call with `args.query`
  instead only reads skill descriptions, so it has no skill name and isn't
  counted. Data version 271 reparses Qwen sources (`TestQwenSkillName`).

- **Agentsview:** `internal/parser/qwen/qwen.go` and
  `internal/parser/qwen/qwen_provider.go`.

- **Notifications, cron, and `@` mentions (checked 2026-12-22):** Qwen Code
  stores background notifications and scheduled prompts as `type:"user"`
  records with `subtype` `notification` or `cron`; see
  `createNotificationRecord` in
  [chatRecordingService.ts](https://github.com/QwenLM/qwen-code/blob/ca5487e19d5a415befe58e7c7025c98c65b18034/packages/core/src/services/chatRecordingService.ts#L4291).
  For an `@file` prompt,
  [`handleAtCommand`](https://github.com/QwenLM/qwen-code/blob/ca5487e19d5a415befe58e7c7025c98c65b18034/packages/cli/src/ui/hooks/atCommandProcessor.ts#L1340)
  writes a `system` record with `subtype: "at_command"` before the user
  record. Its
  [payload](https://github.com/QwenLM/qwen-code/blob/ca5487e19d5a415befe58e7c7025c98c65b18034/packages/core/src/services/user-input-record-payloads.ts#L67)
  has `status` (`success` or `error`) and the typed query in `userText`,
  which older records can omit. The user record's first text part is the
  query, and later parts hold the file text. Agentsview stores `notification`
  and `cron` records as hidden system rows. After a successful `at_command`,
  it splits the next user text record if it’s visible and has multiple text
  parts. It keeps the first as the prompt and stores the rest in a searchable
  row with role `tool` and `source_subtype` `tool_result`. Any user text
  record clears the flag, and a failed mention never sets it. Prompt counts
  and first messages skip the hidden and attached rows. Reported in
  [#4335](https://github.com/kenn-io/agentsview/issues/4335) and
  [#4336](https://github.com/kenn-io/agentsview/issues/4336) from synthetic
  sessions; no real recording was checked. Data version 249 reparses Qwen
  sources in place (`TestTypedPrompt`, `TestQwenFailedMention`).

- **Read paths (checked 2026-12-23):** `read_file` took `absolute_path` until
  [`9824e395a8`](https://github.com/QwenLM/qwen-code/commit/9824e395a8001ace455cb2f8df35f6ca7314a3ab)
  renamed it to `file_path` on 2026-03-20. Agentsview reads both. No
  recorded `absolute_path` call was checked.

## Command Code (`commandcode`)

- **Format:** Session JSONL with an optional `.meta.json` sidecar. v2 stores
  `role` and `content` at the entry root; v3 nests them under `message`.
- **Evidence:** `documentation`.
- **Upstream:**
  [command-code 1.88.0 npm tarball](https://registry.npmjs.org/command-code/-/command-code-1.88.0.tgz),
  published 2026-10-23, checked 2026-10-25, SHA1
  `6b20ae053f19878df6dc15d82b36aa4a4bbecd2a`. In `dist/cli.mjs`,
  `createSessionStoreV3` writes a `session` header with `version: 3`, `id`,
  `timestamp`, `cwd`, and optional `parentSession`, then entries with `id`,
  `parentId`, and `timestamp`. `appendMessage` stores
  `message: {role, content}`, with optional assistant `usage`, `model`, and
  `effort` at the entry root. Blocks include `text`, `thinking`, `tool_use`,
  and `tool_result`. `latestSessionInfoName` takes the last `session_info`
  name, falling back to the sidecar title when that name is empty.
  `model_change` applies to later turns; effort comes only from a turn's
  inline value because `recordEffortChange` stores effort per model. The
  sidecar model is not consumed; it describes the latest selection, and
  `migrateToV3` copies it only to the last assistant turn. `migrateToV3` and
  `migrationWriteBack` rewrite v2 in place, merging a tool turn with the
  following user turn. Agentsview shows abandoned branches of a rewound
  conversation in file order.
- **Usage and cost:** `toSessionUsage` writes `inputTokens`, `outputTokens`,
  `cacheReadTokens`, and `cacheWriteTokens`, with optional
  `cacheWriteTokens1h` and `costUsd`. Finish handlers take input from
  `totalUsage.inputTokens` and cache counts from `inputTokenDetails`. In
  [ai 6.0.116](https://registry.npmjs.org/ai/-/ai-6.0.116.tgz),
  `src/types/usage.ts` defines input as the total; in
  [@ai-sdk/anthropic 3.0.77](https://registry.npmjs.org/@ai-sdk/anthropic/-/anthropic-3.0.77.tgz),
  `src/convert-anthropic-messages-usage.ts` adds uncached, cache-read, and
  cache-write input. Agentsview uses
  `max(inputTokens - cacheReadTokens - cacheWriteTokens, 0)` for uncached
  input. `estimateCatalogCostUsd` treats `cacheWriteTokens` as the total and
  clamps the one-hour subset to that total; the remaining writes use the
  five-minute rate. Agentsview preserves the total and one-hour subset for
  model pricing. `costUsd` is not consumed. All four fork paths write
  `parentSessionId` and `forkedAt` in the sidecar. `cloneSessionFile`,
  `createBranchedSession`, and `forkFromV3` copy earlier turns with their
  original usage and timestamps under a new header timestamped at fork time.
  The CLI's `forkSession` copies the old header too, adding `sessionId` to
  each line; it keeps the parent's header timestamp and does not add a header
  `parentSession`. Agentsview links through the sidecar parent, falling back
  to the header parent path. In a session with a parent, it treats messages at
  or before the later of the header timestamp and sidecar `forkedAt` as copied:
  it stores them with `source_type = 'inherited'` and no usage. Messages
  without a timestamp count as the fork's own. Data version 252 reparses
  existing sessions.
- **Agentsview:** `internal/parser/commandcode/commandcode.go` and
  `internal/parser/commandcode/commandcode_provider.go`.

## DeepSeek TUI (`deepseek-tui`)

- **Format:** Per-session JSON documents, excluding transient latest-session and
  offline-queue artifacts.
- **Evidence:** `source`.
- **Upstream:** Clone `https://github.com/Hmbown/DeepSeek-TUI.git` at
  `7e845f3bf409d2eb06a2f4764c0b332b4190b0c3`; the project is now branded
  CodeWhale. See the
  [saved-session schema and atomic writer](https://github.com/Hmbown/DeepSeek-TUI/blob/7e845f3bf409d2eb06a2f4764c0b332b4190b0c3/crates/tui/src/session_manager.rs)
  and
  [message/content-block schema](https://github.com/Hmbown/DeepSeek-TUI/blob/7e845f3bf409d2eb06a2f4764c0b332b4190b0c3/crates/tui/src/models.rs).
- **Usage and cost:** Session metadata persists aggregate `total_tokens`, model
  and provider identity, plus separate parent-session and subagent USD/CNY
  cost snapshots and displayed high-water marks. It does not persist a
  dependable input/output/cache/reasoning token split. Agentsview currently
  emits no usage event from this metadata; that is a parser limitation.
- **Agentsview:** `internal/parser/deepseektui/deepseek_tui.go` and
  `internal/parser/deepseektui/deepseek_tui_provider.go`; both `.codewhale`
  and legacy `.deepseek` roots are intentional.

## DeepSeek Harness (`deepseek-harness`)

- **Format:** Released session generations `0` through `4` are stored as JSONL
  under `<sessions-root>/<project>/<encoded-session-id>/`. Generation zero
  uses the suffix-only `session.jsonl` (or the default multi-frame zstd
  encoding at `session.jsonl.zstd`); generation `N > 0` carries a lowercase
  numeric component at `session.vN.jsonl[.zstd]`. One session directory can
  retain several immutable generations; the numerically newest canonical
  generation is current. The immutable header records session identity, cwd,
  creation time, seed lineage, delegation origin, and agent preset. Event rows
  carry a contiguous `seq`. Generations 0 and 1 may encode runs of assistant
  deltas with the `text-chunks`, `reasoning-chunks`, and `tool-call-chunks`
  packed storage rows, and their `sourceEventSeqs` uses non-negative safe
  integers and inclusive `[start, end]` ranges, mixed entry by entry:
  `[[138, 144]]` represents seven sequences. This provenance compression was
  introduced in upstream commit
  [df76bc6](https://github.com/deepseek-ai/deepseek-harness/commit/df76bc695b4bdff093369ab22a506cd37ca087c1).
  Generation 2 embeds the timed assistant stream in `assistant/message` and
  records settled non-surface attempts as `assistant/attempt`; generation 3
  additionally promotes the system prompt to a `system/message` surface event,
  renames the PTC dispatch tags to `tool/ptc-dispatch[-start]`, and spells
  replacement coordinates as `startSeq`/`endSeq`. Generation 4 promotes tool
  results to `role: tool` messages with direct content, `toolCallId`, and
  optional `isError`, and adds `developer/message` for incremental
  instructions and named tool additions/removals. Harness builds from
  `0.2.1-rc.2` onward also append one `job/registered` and one `job/settled`
  pair for every `pwsh` tool execution. Both are log-only bookkeeping for live
  job control: they carry no transcript content, they are not surface events,
  and the upstream type notes state that collecting model output from them is
  not required. They are in the known-event inventory and are ignored when a
  session is rebuilt. Builds from `0.2.2-rc.2` onward record the root
  session's Agent Teams on/off selection as a required `team/mode` event. It
  carries no transcript content, so Agentsview lists it as known and ignores
  it. Session IDs are arbitrary non-empty strings and are injectively encoded
  before use as a directory name. A sessions root belongs to one physical
  encoding; the upstream backend rejects an opposite-suffix artifact rather
  than providing mixed-root fallback or migration.

- **Evidence:** `source`.

- **Upstream:** Clone `https://github.com/deepseek-ai/deepseek-harness.git` at
  `56c4c3e47c195ff5edbfe3d307bdef81f3de348b` (reverified 2026-09-14). The
  [frozen version-0 codec](https://github.com/deepseek-ai/deepseek-harness/blob/56c4c3e47c195ff5edbfe3d307bdef81f3de348b/packages/session/session-format-v0-to-v1/src/codec.ts),

    [released event inventory](https://github.com/deepseek-ai/deepseek-harness/blob/56c4c3e47c195ff5edbfe3d307bdef81f3de348b/packages/session/session-format-v0-to-v1/src/dispositions.ts),
    and
    [version-0 envelope validation](https://github.com/deepseek-ai/deepseek-harness/blob/56c4c3e47c195ff5edbfe3d307bdef81f3de348b/packages/session/session-format-v0-to-v1/src/validation.ts)
    define the generation this parser reads. The codec accepts mixed
    provenance ranges, bounds their expanded count by the owning event sequence,
    and requires strictly increasing sequences when ranges occur. Agentsview
    validates those rules without allocating an unused expanded list. Version 0
    retains `assistant/chunk` and `tool/code-dispatch*`, allows assistant
    provenance, and uses `start`/`end` for surface replacements.

    In `dsh-v0.4.0-alpha.1`, the
    [session header](https://github.com/deepseek-ai/deepseek-harness/blob/e018ed8b99eca2bef24dcd5299146e4e9ab002c4/packages/core/session/src/types.ts#L114-L145)
    allows three origins. AgentsView links `side` and `rewind` sessions to
    `parentSession` as forks. Only `subagent` marks a delegated session. A
    rewind replaces its source and names the archived session as its parent.

    The original format evidence remains pinned at
    `47f943859bef60e4160492346772ded9b24f765a` for the
    [JSONL layout, header, and scanner](https://github.com/deepseek-ai/deepseek-harness/blob/47f943859bef60e4160492346772ded9b24f765a/packages/session/session-persistence-jsonl/src/format.ts),

    [multi-frame zstd backend](https://github.com/deepseek-ai/deepseek-harness/blob/47f943859bef60e4160492346772ded9b24f765a/packages/session/session-persistence-jsonl/src/index.ts),

    [packed chunk codec](https://github.com/deepseek-ai/deepseek-harness/blob/47f943859bef60e4160492346772ded9b24f765a/packages/core/session/src/chunk-rows.ts),

    [session event and seed schema](https://github.com/deepseek-ai/deepseek-harness/blob/47f943859bef60e4160492346772ded9b24f765a/packages/core/session/src/types.ts),

    [turn and step production order](https://github.com/deepseek-ai/deepseek-harness/blob/47f943859bef60e4160492346772ded9b24f765a/packages/core/agent-loop/src/agent.ts#L245-L292),

    [turn and step invariants](https://github.com/deepseek-ai/deepseek-harness/blob/47f943859bef60e4160492346772ded9b24f765a/packages/core/session/src/invariant.ts),

    [agent preset reconstruction](https://github.com/deepseek-ai/deepseek-harness/blob/47f943859bef60e4160492346772ded9b24f765a/packages/preset/agent-presets/src/session.ts),

    [compaction model-call facts](https://github.com/deepseek-ai/deepseek-harness/blob/47f943859bef60e4160492346772ded9b24f765a/packages/compaction/compaction/src/types.ts),
    and the
    [message/content schema](https://github.com/deepseek-ai/deepseek-harness/blob/47f943859bef60e4160492346772ded9b24f765a/packages/llm/llm/src/message.ts)
    plus the
    [usage schema](https://github.com/deepseek-ai/deepseek-harness/blob/47f943859bef60e4160492346772ded9b24f765a/packages/llm/llm/src/types.ts).

    Generation 4 was reverified 2026-10-09 against release `dsh-v0.2.0-rc.2`,
    commit `639ed015397290b3745d163aafe02ffee4aa3f84`: the
    [v4 migration](https://github.com/deepseek-ai/deepseek-harness/blob/639ed015397290b3745d163aafe02ffee4aa3f84/packages/session/session-format-v3-to-v4/README.md),
    the
    [tool-role conversion](https://github.com/deepseek-ai/deepseek-harness/blob/639ed015397290b3745d163aafe02ffee4aa3f84/packages/session/session-format-v3-to-v4/src/tool-role.ts),
    and
    [event schema](https://github.com/deepseek-ai/deepseek-harness/blob/639ed015397290b3745d163aafe02ffee4aa3f84/packages/core/session/src/types.ts).
    Dense sequences and physical framing remain unchanged.
    [`workspace/changes` and `image/offload`](https://github.com/deepseek-ai/deepseek-harness/blob/639ed015397290b3745d163aafe02ffee4aa3f84/packages/core/session/src/known-event-types.ts)
    are metadata. Release `dsh-v0.2.1-alpha.2`, commit
    `d743267388641bc76f17c45ce8b4c231aed1d32c`, retains generation 4 and adds
    [working-directory changes](https://github.com/deepseek-ai/deepseek-harness/blob/d743267388641bc76f17c45ce8b4c231aed1d32c/packages/session/working-directory/src/index.ts),
    also metadata; the producer separately emits readable directory-change
    text. Release `dsh-v0.2.1-alpha.3`, commit
    `2fbf4359b82fb94c03dcce0b831660d87f12ea5c`, retains generation 4 and adds
    paired `job/registered` and `job/settled` events for jobs such as shell
    commands. Release `dsh-v0.2.1-rc.2`, commit
    `687f282e8625c6b8d11ff58211a90524be2e4317`, defines them as log-only
    [job lifecycle records](https://github.com/deepseek-ai/deepseek-harness/blob/687f282e8625c6b8d11ff58211a90524be2e4317/packages/jobs/jobs/src/types.ts)
    in its
    [known event types](https://github.com/deepseek-ai/deepseek-harness/blob/687f282e8625c6b8d11ff58211a90524be2e4317/packages/core/session/src/known-event-types.ts).
    They carry job identity, the creating tool call, timing, and the terminal
    status, but no model-visible output, so they are metadata. The tool output
    remains in the paired `tool/result`. Release `dsh-v0.2.2-rc.2`, commit
    `ddac96760b6edf8fa0fe17cbdcf0b512f4c12b2c`, retains generation 4 and adds
    `team/mode` to its
    [known event types](https://github.com/deepseek-ai/deepseek-harness/blob/ddac96760b6edf8fa0fe17cbdcf0b512f4c12b2c/packages/core/session/src/known-event-types.ts).
    Its
    [persistence change](https://github.com/deepseek-ai/deepseek-harness/blob/ddac96760b6edf8fa0fe17cbdcf0b512f4c12b2c/docs/persistence-changes/2026-10-19-session-team-mode.md)
    declares the event required and keeps the header version, so readers that
    do not know it refuse the session. Reverified 2026-12-01 against
    `dsh-v0.2.3-alpha.3`, commit `841f76d3c51966375ebed9b25512ebce4ac02079`.

    Release `dsh-v0.4.0-alpha.1` keeps generation 4. On 2026-12-24, we verified
    its
    [persistence catalog](https://github.com/deepseek-ai/deepseek-harness/blob/e018ed8b99eca2bef24dcd5299146e4e9ab002c4/docs/persistence-catalog.md)
    includes three more log-only events:
    [`environment/change`](https://github.com/deepseek-ai/deepseek-harness/blob/e018ed8b99eca2bef24dcd5299146e4e9ab002c4/docs/persistence-changes/2026-12-10-environment-change-event.md),
    the
    [`workspace-root/change`](https://github.com/deepseek-ai/deepseek-harness/blob/e018ed8b99eca2bef24dcd5299146e4e9ab002c4/docs/persistence-changes/2026-11-13-workspace-root-change.md),
    and
    [`action-cards/decision`](https://github.com/deepseek-ai/deepseek-harness/blob/e018ed8b99eca2bef24dcd5299146e4e9ab002c4/docs/persistence-changes/2026-11-17-action-card-decision-event.md).
    Readers must recognize all three. AgentsView skips them when rebuilding
    the transcript. Harness records any visible card notice as a separate
    `user/message`.

    Physical framing was reverified 2026-11-02 at commit
    `ce7073d51254c26cd63b22a60835b8f948deb447`. The
    [frame writer](https://github.com/deepseek-ai/deepseek-harness/blob/ce7073d51254c26cd63b22a60835b8f948deb447/packages/session/session-persistence-jsonl/src/zstd.ts#L18-L20)
    requests a content checksum, but the
    [frame scanner](https://github.com/deepseek-ai/deepseek-harness/blob/ce7073d51254c26cd63b22a60835b8f948deb447/packages/session/session-persistence-jsonl/src/zstd.ts#L69-L98)
    reads the checksum flag frame by frame and accepts frames without one.
    Users report v4 logs whose frames carry no checksum, so Agentsview also
    treats the checksum as optional per frame.

    Message identity was reverified 2026-11-09 against release `dsh-v0.2.2-rc.1`,
    commit `66491b05e3f05ad35bcdd4f6cd7ed26041d9e3db`, which still writes
    generation 4. Every
    [message](https://github.com/deepseek-ai/deepseek-harness/blob/66491b05e3f05ad35bcdd4f6cd7ed26041d9e3db/packages/llm/llm/src/message.ts#L138-L141)
    carries an `id` that the producer
    [creates once as a random UUID](https://github.com/deepseek-ai/deepseek-harness/blob/66491b05e3f05ad35bcdd4f6cd7ed26041d9e3db/packages/llm/llm/src/message.ts#L216-L229)
    and keeps across every representation, including generation migrations.

- **Usage and cost:** Each model response and summarizing compaction can persist
  input, output, cache-read, cache-write, and reasoning token counts.
  [Uncached input, cache reads, and cache writes are separate buckets](https://github.com/deepseek-ai/deepseek-harness/blob/66491b05e3f05ad35bcdd4f6cd7ed26041d9e3db/packages/llm/llm/src/types.ts#L177-L180).
  Per the producer,
  [reasoning is a subset of output](https://github.com/deepseek-ai/deepseek-harness/blob/66491b05e3f05ad35bcdd4f6cd7ed26041d9e3db/packages/llm/token-meter/src/turn-usage.ts#L23-L24),
  and the producer's usage normalizer
  [rejects reasoning greater than output](https://github.com/deepseek-ai/deepseek-harness/blob/66491b05e3f05ad35bcdd4f6cd7ed26041d9e3db/packages/llm/token-meter/src/turn-usage.ts#L88-L90),
  so adding reasoning to output counts it twice. Assistant provenance,
  request headers, and compaction summaries carry model IDs. Harness persists
  no USD amount; Agentsview prices recognized models from its catalog.

- **Agentsview:** `internal/parser/deepseekharness/deepseek_harness.go`,
  `internal/parser/deepseekharness/deepseek_harness_format.go`, and
  `internal/parser/deepseekharness/deepseek_harness_provider.go`. Released
  generations 0 through 4 are accepted, and discovery prefers the newest
  canonical generation in a session directory. Only events at or after a
  child's inherited cut contribute transcript rows and usage, while the full
  log validates event and turn/step structure and folds the latest title and
  agent preset. Surface replacements are excluded from the human transcript; a
  chunk-only generation-0 or generation-1 live response is positioned from its
  first assistant chunk and reconstructed until a final assistant message
  replaces it on the next authoritative parse. Generation-2 and later messages
  read embedded stream usage and finish reasons when the outer data omits
  them, and system and developer messages join the transcript as system rows.
  Developer tool changes retain their recorded names without rebuilding
  schemas. User, assistant, tool-result, system, and developer rows keep the
  native message `id` as their source UUID, so rescans of an appended log keep
  stored rows and pins. A chunk-only live response has no native id until its
  final assistant message arrives. Agentsview reversibly escapes `%` and the
  reserved remote-host separator `~` in canonical session IDs. Explicit raw-ID
  lookups remain literal; canonical escaping is decoded only when lookup
  starts from a full session ID. Per-response usage events are the sole
  analytics rows, while messages retain explicit context/output token fields
  without duplicating the raw Harness usage blob into `token_usage`. Plain and
  zstd artifacts in one session directory are treated as one logical source
  and rejected while both exist; a change maps directly to the surviving
  sibling once that conflict is removed. The version-0 inventory accepts all
  released event names, including `model/selection`, delivery tracking,
  subagent model policy, and team events; those metadata events do not add
  transcript rows. The version-0 provenance validator accepts mixed
  safe-integer and inclusive-range entries without allocating an expanded
  list. Model-selection reasoning effort is not imported. The optional Harness
  SQLite persistence backend is not supported.

- **Later formats:** Agentsview reads the on-disk generations directly and does
  not run upstream's v0-to-v4 migrations. Generation-1 rows keep the version-0
  packed assistant chunks. Generation-2 rows carry the embedded assistant
  stream and `assistant/attempt`; Agentsview imports final stream usage and
  finish reasons but does not reconstruct an assistant message from a failed
  attempt that produced none. Generation-2 request-header `system` prompts are
  not imported as transcript rows. Generation-3 seeded sessions use the last
  `session/end-seed {inherited:true}` marker as the inherited cut, and
  replacement coordinates use `startSeq`/`endSeq`.

## OpenClaw (`openclaw`)

- **Dialogue projection:** Reverified 2026-10-17 against parser fixtures.
  Structured text blocks retain literal markers separately from reasoning and
  tool calls.
- **Format:** Per-agent session JSONL managed by the OpenClaw session store.
- **Evidence:** `source`.
- **Upstream:** Clone `https://github.com/openclaw/openclaw.git` at
  `40d31f34813c2a01284b097c0d0d785fbb173400`; see
  [session-store.ts](https://github.com/openclaw/openclaw/blob/40d31f34813c2a01284b097c0d0d785fbb173400/src/agents/command/session-store.ts)
  and
  [usage-accumulator.ts](https://github.com/openclaw/openclaw/blob/40d31f34813c2a01284b097c0d0d785fbb173400/src/agents/embedded-agent-runner/usage-accumulator.ts).
- **Usage and cost:** Messages persist input, output, cache-read, cache-write,
  model identity, and sometimes `usage.cost.total`. Agentsview catalog-prices
  normalized token fields and keeps `usage.cost.total` as a recorded cost
  (data version 176), which prices the message only when the catalog has no
  rate for its model. Reverified 2026-11-11:
  [`calculateCost`](https://github.com/openclaw/openclaw/blob/40d31f34813c2a01284b097c0d0d785fbb173400/packages/ai/src/model-utils.ts#L9)
  estimates it from catalog or configured rates (0 when unpriced), and
  [`applyProviderReportedUsageCost`](https://github.com/openclaw/openclaw/blob/40d31f34813c2a01284b097c0d0d785fbb173400/packages/ai/src/model-utils.ts#L23)
  replaces only `total` with the provider's charge and sets
  `cost.totalOrigin` to `provider-billed`.
- **Usage-only records (checked 2026-11-11 at the pinned commit):** The agent
  loop emits the provider's final message, usage included, as `message_end`
  without checking its content
  ([agent-loop.ts](https://github.com/openclaw/openclaw/blob/40d31f34813c2a01284b097c0d0d785fbb173400/packages/agent-core/src/agent-loop.ts#L528-L542)),
  and
  [agent-session-base.ts](https://github.com/openclaw/openclaw/blob/40d31f34813c2a01284b097c0d0d785fbb173400/src/agents/sessions/agent-session-base.ts#L345-L367)
  appends every assistant `message_end`. Agentsview stores an assistant
  message with usage and no text or tool call, such as `content: []`, as a
  hidden usage-only row. QClaw's own decoder applies the same rule.
- **SQLite layout:** OpenClaw 2026.9.5 also stores each agent's transcript in
  `agent/openclaw-agent.sqlite`. Agentsview reads the ordered
  `transcript_events(session_id, seq, event_json, created_at)` rows and sends
  the event JSON through the same decoder as JSONL. This layout was measured
  on 2026-09-22; a database missing required columns is reported as
  unsupported.
- **Agentsview:** `internal/parser/openclaw/openclaw.go` and
  `internal/parser/openclaw/openclaw_sqlite.go`.
- **Source selection (rechecked 2026-09-27):** Isolated duplicate-file fixtures
  verify that discovery and session-ID lookup select the same legacy copy
  across configured roots: live files before archives, then the newer copy.
  Changed-file sync also checks file timestamps and breaks ties by path, so an
  older or equally dated lower-ranked duplicate cannot replace the preferred
  copy's saved messages. Explicit stored-source requests retain their existing
  preference. A stored hint cannot override a requested session ID. Legacy
  streaming discovery yields candidates as directories are read; collecting
  discovery and reconciliation still select the preferred copy.
- **Legacy JSONL retention (rechecked 2026-09-27):** Sync keeps archived
  messages when the same file parses to fewer messages than were saved. A
  newer, different copy can still replace the saved transcript. A shorter
  reset at the same path is treated as incomplete history too.
- **SQLite freshness (rechecked 2026-09-27):** Isolated fixtures with 2 and 50
  sessions verify that appending to one member syncs only that member.
  Discovery carries each member's content size, latest event time, and hash.
  It still scans event payloads once per discovery to detect edits and
  deletions that leave event timestamps unchanged. Quick sync retains SQLite
  members through timestamp filtering and compares their fingerprints, so old
  event times cannot hide changed content. Unchanged members still skip
  parsing and writes.
- **SQLite retention:** While configured roots and remote-path mappings still
  identify the stored SQLite source, a JSONL copy cannot replace it, even if
  the database disappears. Returning to a JSONL-writing OpenClaw version then
  leaves that session at its last SQLite snapshot; later JSONL messages for
  the same ID are not imported.
- **Session names (2026-09-30):** In the SQLite layout, `session_nodes.label`
  holds the name a user sets with `/name` or the web UI rename, and
  `session_nodes.display_name` holds a generated title. Each transcript
  `session_windows.session_id` maps to its node through `session_key`. The
  tables are in
  [openclaw-agent-schema.sql](https://github.com/openclaw/openclaw/blob/03e179c755c987aaaf748a62a1d9dd90b8646642/src/state/openclaw-agent-schema.sql)
  at `03e179c755c987aaaf748a62a1d9dd90b8646642`. The same commit sets the
  label in
  [commands-name.ts](https://github.com/openclaw/openclaw/blob/03e179c755c987aaaf748a62a1d9dd90b8646642/src/auto-reply/reply/commands-name.ts)
  for `/name` and in
  [session-rename.ts](https://github.com/openclaw/openclaw/blob/03e179c755c987aaaf748a62a1d9dd90b8646642/ui/src/lib/session-rename.ts)
  for the web UI. Agentsview uses the node's label as the session name for
  every window of that node, else its generated `display_name`. The first
  message falls back to that title only when a session has no user message. A
  non-empty title is part of the member digest, so a rename or new generated
  title reparses that session; untitled members keep their event-only digest.
  Databases without these tables have no titles. The legacy JSONL layout keeps
  `label` in the `sessions.json` store, which Agentsview does not read.

## QClaw (`qclaw`)

- **Dialogue projection:** Reverified 2026-10-17 against parser fixtures.
  Structured text blocks retain literal markers separately from reasoning and
  tool calls.
- **Format:** OpenClaw-compatible agent session JSONL with QClaw-specific root
  discovery.
- **Evidence:** `no-public-source`.
- **Upstream:** QClaw's product pages and public repository search were checked
  2026-07-19. Tencent's first-party
  [launch description](https://www.tencent.com/tencent-launches-qclaw-globally-lowering-barriers-to-ai-agent-deployment/)
  confirms that QClaw is built on OpenClaw, but publishes neither the exact
  embedded OpenClaw revision nor its wrapper's persistence changes. The public
  OpenClaw producer source pinned in the `openclaw` entry therefore describes
  the compatible format family, not the exact QClaw build.
- **Usage and cost:** Compatible records can contain input, output, cache-read,
  cache-write, model, and reported total cost. As for OpenClaw, Agentsview
  catalog-prices tokens and keeps `usage.cost.total` as a recorded cost.
- **Agentsview:** `internal/parser/openclaw/qclaw.go` has its own decoder for
  the OpenClaw record shape. Like OpenClaw, it keeps an assistant message with
  usage and no text or tool call as a hidden usage-only row (rechecked
  2026-11-11).

## Kimi CLI (`kimi`)

- **Legacy prompts:**
  [TurnBegin and SteerInput](https://github.com/MoonshotAI/kimi-cli/blob/9ab1286b8fe4e6bcd116949a27ce5e0ac3389c82/src/kimi_cli/wire/types.py)
  both carry `user_input` as a string or a list of content parts.

- **Format:** Session directories containing `wire.jsonl`, with both current and
  legacy wire layouts.

- **Working directory:** Native Kimi Code `config.update` records can carry the
  provider-emitted absolute `cwd`; Agentsview preserves the last non-empty
  value for sync filtering. The exact issue artifact is covered by
  `internal/parser/testdata/kimi-config-update-cwd.jsonl`.

- **Evidence:** `source`.

- **Upstream:** Clone `https://github.com/MoonshotAI/kimi-cli.git` at
  `4a550effdfcb29a25a5d325bf935296cc50cd417`; see
  [session.py](https://github.com/MoonshotAI/kimi-cli/blob/4a550effdfcb29a25a5d325bf935296cc50cd417/src/kimi_cli/session.py),

    [wire-mode.md](https://github.com/MoonshotAI/kimi-cli/blob/4a550effdfcb29a25a5d325bf935296cc50cd417/docs/en/customization/wire-mode.md),
    and the
    [Kimi provider usage mapping](https://github.com/MoonshotAI/kimi-cli/blob/4a550effdfcb29a25a5d325bf935296cc50cd417/packages/kosong/src/kosong/chat_provider/kimi.py).

- **Subagents:** Kimi CLI writes each subagent's transcript to
  `<workspace>/<session>/subagents/<agent>/wire.jsonl`; see
  [store.py](https://github.com/MoonshotAI/kimi-cli/blob/9ab1286/src/kimi_cli/subagents/store.py).
  Agentsview stores it as `kimi:<workspace>:subagents:<session>:<agent>` and
  links it to `kimi:<workspace>:<session>`. Transcripts under
  `<session>/agents/<agent>/` are also read, but get no parent link.

- **Usage and cost:** When no message carries its own usage, Agentsview sums
  [StatusUpdate.token_usage](https://github.com/MoonshotAI/kimi-cli/blob/9ab1286b8fe4e6bcd116949a27ce5e0ac3389c82/src/kimi_cli/wire/types.py)
  across the session and prices the total.
  [TokenUsage](https://github.com/MoonshotAI/kimi-cli/blob/9ab1286b8fe4e6bcd116949a27ce5e0ac3389c82/packages/kosong/src/kosong/chat_provider/__init__.py)
  counts `input_other`, `input_cache_read`, `input_cache_creation`, and
  `output` separately, so no tokens are counted twice.

- **Kimi Code requests outside turns (checked 2026-12-31 in source, no recorded
  sample):** A `usage.record` has a
  [`usageScope`](https://github.com/MoonshotAI/kimi-code/blob/1b73a9375bbed05b94b26ba5257190504c17ecea/packages/agent-core-v2/src/features/usage/session/usageAgentModel.ts#L44-L48).
  `turn` repeats the usage in `step.end`. `session`, such as a compaction,
  and `prediction` are recorded nowhere else, so Agentsview stores each as its
  own usage event.

- **Usage-only records (checked 2026-11-11 at the pinned commit):**
  [\_generate.py](https://github.com/MoonshotAI/kimi-cli/blob/4a550effdfcb29a25a5d325bf935296cc50cd417/packages/kosong/src/kosong/_generate.py#L81-L96)
  rejects empty and thinking-only replies before any usage is written. The
  pinned source has no `step.end` or `usage.record`, so the Kimi Code wire
  layout that carries per-step usage has no public producer to show a
  usage-only step. Agentsview does not add hidden usage rows for Kimi.

- **Agentsview:** `internal/parser/kimi/kimi.go` and
  `internal/parser/kimi/kimi_provider.go`.

- **Session names (2026-09-30):** Kimi CLI keeps a session's title in
  `custom_title` in the `state.json` beside `wire.jsonl`. `/title` (alias
  `/rename`) sets it, and the title generator fills it while it is still null;
  `title_generated` does not reliably tell the two apart. Sessions not opened
  since that change still carry a `title` in `metadata.json`, where `Untitled`
  is the placeholder. See `SessionState` and `_migrate_legacy_metadata` in
  [session_state.py](https://github.com/MoonshotAI/kimi-cli/blob/9ab1286b8fe4e6bcd116949a27ce5e0ac3389c82/src/kimi_cli/session_state.py)
  at `9ab1286b8fe4e6bcd116949a27ce5e0ac3389c82`. No local Kimi session was
  available to check. Agentsview uses `custom_title`, else the legacy `title`,
  as the session name, and watches both files so a rename resyncs the
  transcript. The first message falls back to the title only when there is no
  user text. The `.kimi-code` agents layout and Kimi Work have no known title
  file.

- **Archive projection (2026-09-04):** Rechecked `formatKimiToolUse` in
  `internal/parser/kimi/kimi.go`: its Glob header embeds the raw pattern.
  Copied transcript-only rows now use that formatter with path-only inputs to
  remove arguments while retaining tool labels and file paths. The shared
  decoder gives Kimi Work the same rendering and copy behavior.

## Kimi Work (`kimi-work`)

- **Format:** Kimi Desktop's `daimon` runtime stores each user conversation as a
  Kimi Code kernel session with a `wire.jsonl` transcript. Current files use
  `<workspace>/conv-*/agents/<agent>/wire.jsonl`; the legacy
  `<workspace>/conv-*/wire.jsonl` layout is also accepted. Sibling `ctitle-*`,
  `sklsum-*`, and `dvlt-*` runtime sessions are internal work and are
  excluded.
- **Evidence:** `no-public-source`.
- **Upstream:** Kimi's first-party
  [Kimi Work overview](https://www.kimi.com/en-cn/help/kimi-work/overview) was
  checked 2026-07-27. It confirms that Kimi Work is the local agent in the
  macOS and Windows desktop client and uses Kimi Code as its agent kernel, but
  it does not publish the desktop persistence schema or pin the embedded
  kernel revision. The pinned Kimi CLI producer sources in the `kimi` entry
  establish the shared wire-format family, while observed Kimi Work artifacts
  establish the desktop directory wrapper and auxiliary-session prefixes.
- **Usage and cost:** The shared wire records expose input, output, cache-read,
  and cache-creation token counts. Kimi Work can report the internal model
  aliases `daimon-kimi-code`, `daimon-kimi-messages`, `k2d6-agent`, and
  `k3-agent`; Agentsview catalog-prices those tokens. The explicit
  `k2d6-agent` alias resolves to K2.6. The date-ambiguous `daimon-*` aliases
  resolve to K2.6 before the 2026-07-19 UTC cutoff and K3 at or after it. When
  a transcript omits model metadata, Agentsview uses the date-ambiguous
  `daimon-kimi-code` alias so the same timestamp rule applies instead of
  assuming one model era. No authoritative persisted USD cost is consumed.
- **Event ordering reverified 2026-08-03:** observed protocol-1.4 transcripts
  can persist `tool.call`, then `tool.result`, then `step.end` for one model
  step. The following `usage.record` repeats the same native usage values.
  Agentsview keeps the assistant tool-call message as the pending usage target
  across the user-role tool result, attaches the trailing `step.end` usage,
  and treats `usage.record` only as a fallback so the step is counted once.
- **Agentsview:** `internal/parser/kimi/kimi_work_provider.go` constrains
  discovery to user conversations, delegates wire decoding to
  `internal/parser/kimi/kimi.go`, and rewrites the provider identity and
  aggregate usage-event keys to `kimi-work`.

## Claude.ai Export (`claude-ai`)

- **Format:** The `conversations.json` artifact from a Claude.ai data export.
- **Evidence:** `documentation`.
- **Upstream:** Anthropic's first-party
  [data export instructions](https://support.anthropic.com/en/articles/9450526-how-can-i-export-my-claude-ai-data)
  were checked 2026-07-19. They establish the export artifact but do not
  publish its complete JSON schema.
- **Usage and cost:** The export contains conversation content and timestamps,
  not authoritative token, cache, reasoning, credit, or USD accounting.
- **Tool blocks (2026-12-07):** Agentic chats, including Cowork work since the
  merge into Claude, keep their tools inside the assistant message: `text`,
  `tool_use` (`id`, `name`, `input`), `tool_result` (`tool_use_id`,
  `is_error`, a `content` array of text blocks), then `text`. The `tool_use`
  `id` is a `cblk_` block ID that the `tool_result` repeats. This shape comes
  from Claude Desktop 18.35363.2's IndexedDB cache of two synthetic chats; the
  conversation-detail API response was not captured, so its field names are
  unverified. The parser turns each named `tool_use` into a tool call with its
  rendering inlined at its position in the text, and records each
  `tool_result` with a matching ID earlier in the same message as a result
  event, `errored` when `is_error` is true. Unmatched results and unnamed
  calls are dropped. The transcript view shows a message's tool calls after
  its prose, as it does for every provider. Claude.ai keeps a whole agentic
  turn in one message, so its calls appear after all of the turn's text.
  `TestParseClaudeAIDetail_ToolBlocks` and `TestImportClaudeAIStoresToolCalls`
  cover this. Sync freshness does not change, so already-synced chats gain
  tool calls only after Resync or a re-imported export;
  `TestSyncClaudeAIResyncAddsToolCalls` covers the Resync path. A fetched chat
  counts as unchanged only when its text and each tool call's name, category,
  input, and result match, so a result that arrives after its call is stored
  even though the text is the same (`TestImportClaudeAIStoresLateToolResult`,
  `TestSyncClaudeAIStoresLateToolResult`).
- **Unreadable conversations:** Imports are untrusted input. An exported
  conversation whose `created_at` or `updated_at` is not RFC 3339 counts as an
  error and the rest of the export still imports
  (`TestImportClaudeAIContinuesPastUnreadableConversation`). No captured
  export contains one.
- **Agentsview:** `internal/parser/webchat/claude_ai.go` parses exports;
  `internal/importer/claude_ai_sync.go` imports browser-fetched chats through
  the shared runner in `internal/importer/browser_sync.go`.
- **Browser sync:** The browser reads organizations, paginated conversation
  summaries, and selected conversation trees from Claude.ai's private API.
  Request shapes are shared by Go, Rust, and the Chrome extension in
  `internal/importer/browser_requests/claude-ai.txt`;
  `internal/importer/testdata/browser_paths/claude-ai.txt` lists the exact
  paths Go builds, and the extension tests accept each one. Lists use `data`
  and `has_more` and include active, archived, and starred chats. Details
  select `current_leaf_message_uuid` and follow string `parent_message_uuid`
  links to the root sentinel `00000000-0000-4000-8000-000000000000`. A browser
  sync failure on a selected branch also prompted handling a null or omitted
  parent as the end of the walk. The failure did not distinguish the two
  encodings. `TestParseClaudeAIDetail_NullableRoot` reconstructs both with
  synthetic messages. A string naming a missing message still fails. Message
  text comes from `content[].text` and thinking blocks. Malformed selected
  paths and mismatched conversation UUIDs fail before writes. Exports preserve
  their original message order.
- **Chrome transport:** Reverified 2026-10-09 against the canonical request file
  and reconstructed fixtures in `TestChromeHostSyncPrivateReplies`. Native
  messaging sends replies through a private Unix socket to the server; Chrome
  Sync's HTTP stream contains only progress, done, and error events. Setup
  pins the extension's public-key-derived ID. Native frames are capped at 64
  MiB; oversized serialized replies become status 413. Protocol revision 2
  covers encoding and request shapes. The server requires revision 2 on every
  reply; the extension does not check the request revision and stamps each
  reply with its own. Revision 2 (2026-11-17) adds a `platform` field to each
  request. An extension that does not know the platform replies
  `unsupported: true`; the server fails only that request with the update
  message and keeps the connection, checked by
  `TestChromeHostUnsupportedPlatformReply`. A revision 1 extension still
  answers with revision 1, so the server disconnects and asks for the same
  update. `TestChromeHostLocalOnly` refuses remote-auth, bind-all, and
  forwarded requests before Chrome fetches. `TestChromeHostIncompatibleReply`
  checks mismatched replies during organization, list, and detail fetches
  before status or body consumption without imports. Sync cancels on
  compatibility errors and returns `chrome_host_update_required`. Recovery is
  to restart AgentsView if upgraded, rerun setup, reload the extension, then
  Sync. `TestClaudeAIChromeStatus` verifies live connection status through the
  local-only GET route. Registration is per OS user; the last setup wins.
  `TestChromeHostKeepsLiveConnection` checks that a second profile is rejected
  and subsequent fetches still reach the first profile. Reverified 2026-10-11
  against the Unix socket test. The worker tests refuse unknown platforms with
  `unsupported` and disallowed paths with an error before touching tabs, and
  stamp every reply with the worker's own revision whatever revision the
  request carried. `TestChromeSyncResults` checks the generated CLI operation
  with a base path, Origin, bearer token, partial summaries, and pre-stream
  error messages, including `chrome_host_required` and `chrome_sync_running`.
  These codes and `browser_sync_auth_required` replaced the `claude_ai_` codes
  on 2026-11-17; `claude_ai_config_invalid` is unchanged.
- **Freshness:** Sync stores an FNV-64a hash of the list's `updated_at`, visible
  leaf, stored message count, transcript revision, title, and end time in
  `provider_freshness`, keyed by `claude-ai` and session ID.
  `TestClaudeAIFreshnessGolden` pins the hash bytes, so moving Claude.ai onto
  the shared runner on 2026-11-17 did not invalidate stored hashes. Resync and
  `ResetAllMtimes` clear it. The hash includes a selected-branch-counts marker
  to refresh older cached counts once. A zip re-import that changes stored
  text, count, or title triggers a detail fetch. Title-only repairs count as
  updates and send session refresh notifications. Reverified 2026-10-11 with
  reconstructed fixtures in `TestSyncClaudeAIZipTitleFreshness` and
  `TestClaudeAISyncMutationNotifications`. Sync stores messages in the same
  shape as zip import, with source UUIDs. Pins match by UUID, or on older rows
  by turn or text. Reverified 2026-10-08 against the reconstructed list and
  detail fixtures and `TestSyncClaudeAIResyncRestoresTranscript`,
  `TestSyncClaudeAIZipFreshness`, `TestSyncClaudeAIZipSameCountFreshness`, and
  `TestSyncClaudeAIBranchSwitch`. Usage-only message and user-turn counts
  follow the selected branch, including shorter branches. Verified 2026-10-22
  with the reconstructed fixture in
  `TestSyncClaudeAIUsageArchiveShorterBranchUpdatesCounts`, rather than a live
  observation of count behavior. Shorter zip exports remain refused. See
  [Sync Claude.ai chats](https://agentsview.io/docs/chat-import/#sync-claudeai-chats)
  for branch updates and Trash copies.
- **Limits:** Browser reads and decoded relay responses are capped at 32 MiB.
  The JSON relay body allows twice that size plus 64 KiB for escaping and
  metadata. Detail 404 responses count as skipped; 401 or
  `error.details.error_code` equal to `account_session_invalid` in a non-2xx
  response stop Sync with a sign-in error. Other detail failures stop Sync
  after five chats fail in a row. Unchanged and skipped chats, successful
  writes, 404s, and oversized responses reset the streak. See
  [Sync Claude.ai chats](https://agentsview.io/docs/chat-import/#sync-claudeai-chats)
  for failure handling. Organization responses must decode to an array; null
  and other shapes fail. Organization and list failures, cancellation, and an
  empty page with `has_more: true` stop Sync. Null, absent, and root-sentinel
  list leaves skip detail fetches; malformed leaves count as errors.
- **Observed 2026-10-07:** Authenticated Team and personal account checks found
  `current_leaf_message_uuid` on list items and byte-identical list and detail
  `updated_at` values with microseconds. Branch switches changed the leaf
  without changing that timestamp. `archived=false` returned active chats,
  `archived=true` returned archived chats, and omitting it returned both.
  [List](https://github.com/kenn-io/agentsview/blob/main/internal/importer/testdata/claude_ai_sync/list_all.json)
  and
  [detail](https://github.com/kenn-io/agentsview/blob/main/internal/importer/testdata/claude_ai_sync/detail.json)
  are sanitized reconstructions of observed fields with synthetic identities
  and content.
- **Observed 2026-10-08:** With `render_all_tools=true`, an artifact's file text
  arrived only in `tool_use(create_file).input.file_text`. Its `tool_result`
  and `Artifact` blocks held creation and publication status. The importer,
  like zip import on main, stores text and thinking blocks only. Signed-out
  organization, list, and detail requests returned HTTP 403 with
  `error.details.error_code` equal to `account_session_invalid`.
- **Observed 2026-11-13:** A contributor's live Sync runs found about five list
  items per run with no `current_leaf_message_uuid` field at all. They have no
  message tree to fetch, so Sync skips them like a null leaf. No fixture
  captures them; the list-leaf test covers the absent case.
- **Evidence limits:** Existing selected-path and Sync fixtures cover these
  shapes. Multiple chat organizations, web-search blocks, unanswered final
  prompts, and tree fields in official exports still need live verification.

## Codex Cloud (`codex-cloud`)

- **Format:** AgentsView-written mirror files,
  `{dataDir}/sources/codex-cloud/<accountKey>/<threadId>.jsonl.zstd`. Each
  file holds JSON lines in independent zstd frames with content checksums.
  Each line is `{kind, fetched_at, data}`, where `data` is a thread, turn, or
  item object exactly as OpenAI's hosted Codex app-server returned it, or a
  token usage, turn completion, or plan usage record AgentsView writes.
- **Evidence:** `no-public-source`.
- **Upstream:** The hosted service at `codex-cloud-backend.chatgpt.com` speaks
  the Codex app-server JSON-RPC protocol over a websocket. It has no public
  documentation or source. The thread, turn, and item shapes and the handshake
  were checked 2026-10-12 with read-only probes against the maintainer's own
  login; recorded replies were replaced by synthetic fixtures. The open-source
  Codex app-server shares the protocol types but not the hosted defaults: the
  hosted turn listing returns every item unless `itemsView` is sent, and every
  probed thread had `historyMode: "legacy"`. A read-only gate probe on
  2026-10-13 found: `thread/turns/list` accepts `itemsView: "notLoaded"` and
  returns turns with no items, but rejects `summary`; `thread/list` with
  `sortKey: "updated_at"` and `sortDirection: "desc"` returns rows whose
  `updatedAt` never increases, within and across pages; `thread/list` rejects
  `modelProviders` with `-32602` ("unsupported thread/list parameter(s):
  model_providers"), so AgentsView sends no provider filter and gets the
  server's default (`modelProvider: "local"` on every probed thread); the
  server accepts `codex-client.agentsview` and selects `codex-app-server`; the
  sub-agent listings (`sourceKinds`) are accepted and returned no threads for
  that account. A read-only probe on 2026-10-13 found that ChatGPT dot's
  delegated threads name one parent thread with `threadSource: "aeon"`. That
  parent is the dot orchestrator: `thread/read` returns it with no turns and
  an empty preview, and the default `thread/list` never returns it. AgentsView
  never imports it, so its delegated threads show as top-level sessions whose
  parent is not in the archive.
- **Tool items:** A read-only survey of the maintainer's mirror files on
  2026-10-29 found every `commandExecution` item's `command` is one string,
  such as `/bin/bash -lc "..."`, next to a `cwd` string. Each `fileChange`
  entry in `changes` is `{path, kind, diff}`, where `kind` is `{type}` or
  `{type, move_path}`. Every `update` diff starts with a `@@` hunk header; no
  `add` diff does. The parser stores each entry as its file's call input. Each
  tool item's message text is the codex parser's tool marker, such as `[Bash]`
  and `$ <command>`, which the viewer hides behind the tool block.
- **Usage and cost:** The hosted thread history carries no token counts. Token
  counts come only from `thread/tokenUsage/updated` notifications while
  AgentsView is joined to a running thread; counters arrive as JSON numbers
  such as `4603049.0`. Plan usage (weekly and five-hour percentages, credits)
  comes from `wham/usage/thread_usage/query_v2` per root thread and has no
  token or dollar figures. On 2026-10-13 the report answered `unavailable` for
  the dot orchestrator thread alone. With its 26 delegated threads as
  descendants it answered one `partial` row whose weekly percentage equals the
  sum of the delegated threads' own rows, so the orchestrator carries no usage
  of its own and asking for each delegated thread as its own root loses
  nothing. Each token record stores the notification's `total` (the chat's
  running total) and `last` (the latest model call). The parser reads the
  records in file order and turns each increase in `total`, field by field,
  into one usage event dated when the record was observed. A record with no
  increase adds nothing. An increase equal to `last` is one model call: it
  gets the `codex-cloud-request` source, so request price bands apply. Any other
  increase spans several calls, such as the chat's first recorded total or a
  record after updates were missed while AgentsView was not listening in. It
  is a chat-level `session` event priced at base rates, which can understate
  the cost of long-context calls inside it. A fall in any counter starts a new
  baseline, and that baseline's first record adds its whole total; no negative
  event is recorded. A record that exactly repeats an earlier one (same join
  ID, turn ID, observation time, and counts) is skipped, because a retried
  save can write one batch twice. Counters map as for
  [Codex (`codex`)](#codex-codex): input includes cached reads and cache
  writes. Uncached input is input minus cached input, floored at zero; cache
  writes are capped at that amount; the input field is uncached input minus
  those cache writes. Cached input becomes cache-read tokens, and reasoning
  stays inside output. That entry holds the upstream evidence for the mapping.
  The hosted-only behavior (`total` as a chat-wide running total, `last` as
  one call, and whole-number counters written as JSON floats such as
  `4603049.0`; a true fraction is rejected) is `no-public-source`: it comes
  from the 2026-10-12 read-only probes. These rules were written down on
  2026-10-13. No probe has shown a counter restart, so the baseline rule is a
  guard, not observed behavior.
- **Resume side effects:** Checked 2026-10-16 against open-source Codex at
  `openai/codex@b5115cd`. `thread/resume` sends its reply and then runs the
  thread's idle step whenever no turn is running, on the cold path
  (`codex-rs/app-server/src/request_processors/thread_processor.rs`) and the
  loaded path (`thread_lifecycle.rs`); `excludeTurns` does not skip it. The
  goal extension then continues an active goal with a new turn
  (`codex-rs/ext/goal/src/runtime.rs`, `continue_if_idle`), and the queue
  extension sends queued user input unless the turn was interrupted
  (`codex-rs/ext/queue/src/service.rs`). `thread/goal/get` returns
  `{"goal": null}` or a goal whose `status` is `active`, `paused`, `blocked`,
  `usageLimited`, `budgetLimited`, or `complete`, and answers `-32600` "goals
  feature is disabled" when goals are off. `thread/queue/list` is experimental
  and refused without the experimental API. The hosted server is
  `no-public-source`. A read-only probe on 2026-10-16 with the maintainer's
  login found it answers `thread/goal/get`: both chats it listed returned
  `{"goal": null}`. AgentsView assumes the hosted resume runs the same idle
  step.
- **Items with no text:** A read-only survey of the maintainer's mirror files on
  2026-10-29 found `agentMessage` items with `phase: "final_answer"` and an
  empty `text`. Four of the five ended a turn whose last tool item was
  `imageGeneration`. It also found one `userMessage` whose only content part
  was `{"type": "text", "text": "", "text_elements": []}`, with no image part.
  AgentsView stores items as the server returned them, so the server sent
  these items empty. The parser keeps each one as a message because each marks
  a real turn. The transcript shows a run of consecutive empty messages as one
  collapsed row.
- **Compaction items (2026-11-11):** A `contextCompaction` item carries no
  summary text. The parser stores it as a system compact-boundary row with no
  content; the transcript divider supplies the "Context compacted" label.
  Before data version 174 the row repeated that label as its content, so the
  divider showed it twice. Covered by `TestCodexCloudMappingEveryItemType`.
- **Generated images (2026-10-29):** An `imageGeneration` item carries `id`,
  `status`, `revisedPrompt`, and `result`, where `result` is base64 image data
  (`no-public-source`; the shape came from a session the maintainer viewed).
  Agentsview handles it like the local Codex `image_generation_call`: the item
  without `result` becomes the call input, and the image becomes one
  `input_image` result block. A `result` that is not a supported image stays
  in the input. Data version 153 reparses Codex Cloud mirrors in place.
  Covered by `TestCodexCloudGeneratedImageBecomesImageResult`.
- **Agentsview:** `internal/codexcloud/` fetches and mirrors threads;
  `internal/parser/codex/codex_cloud_provider.go` discovers mirror files.
  Design, limits, and open probes:
  [codex-cloud-source.md](codex-cloud-source.md).

## ChatGPT Export (`chatgpt`)

- **Format:** `conversations.json` and numbered `conversations-*.json` export
  artifacts containing a conversation DAG and message mapping.
- **Evidence:** `documentation`.
- **Upstream:** OpenAI's first-party
  [ChatGPT data export instructions](https://help.openai.com/en/articles/7260999-how-do-i-export-my-chatgpt-history-and-data)
  were checked 2026-07-19. The help page does not publish a versioned JSON
  schema.
- **Python programs:**
  [The export report](https://github.com/kenn-io/agentsview/issues/4348)
  describes an assistant message with `recipient: "python"` and
  `content.content_type: "code"`, followed by a tool message with
  `content.content_type: "execution_output"`. The parser also accepts
  `python_user_visible` in a synthetic test
  (`TestParseChatGPTConversation_AssistantCodeRecipient`).
- **Tool requests:** A nonempty assistant message addressed to a recipient other
  than `all` sends input to that tool. Synthetic export and Chrome Sync
  fixtures cover JSON in `code` for `web` and plain `text` for `bio`
  (`TestChatGPTRecoverToolRequests`). Re-importing moves the former reply text
  into the call. Chrome Sync fetches chats cached before this change.
- **Usage and cost:** Export messages may include `model_slug`, but the artifact
  does not provide authoritative token, cache, reasoning, credit, or cost
  data. A reply without `model_slug` stays unattributed; the parser does not
  take a model from other replies (`TestImportChatGPTUnknownModels`,
  2026-12-22).
- **Agentsview:** `internal/parser/webchat/chatgpt.go`; graph ancestry is
  flattened for display and the importer does not claim billing completeness.
  Imports are untrusted input, so a parent chain that revisits a node stops at
  the repeat and keeps the nodes reached before it
  (`TestParseChatGPTConversation_ParentCycle`).
- **Chrome Sync:** `internal/importer/chatgpt_sync.go`, with request shapes in
  `internal/importer/browser_requests/chatgpt.txt` and
  `frontend/chrome-extension/chatgpt_fetch.js`. The contributor reports live
  use of the private session, conversation list, and detail endpoints in
  [agentsview#2226](https://github.com/kenn-io/agentsview/issues/2226),
  checked 2026-10-17. The page fetches `/api/auth/session` for a short-lived
  access token and sends it as a bearer header; the token never leaves the
  page. Sync uses the export conversation parser. List timestamps accept ISO
  strings or Unix seconds; detail timestamps use Unix seconds.
- **Timestamps:** One supplied signed-in capture had a detail timestamp 0.68 s
  after the list timestamp. Sync records freshness only when the two differ by
  at most 5 s in either direction; a larger difference leaves the chat to be
  fetched again on the next run, even if neither copy changed. Checked by
  `TestSyncChatGPTEquivalentTimestampsSkipSecondDetail` (2026-10-18). ChatGPT
  has no signal for a reply still being written, so a chat synced mid-reply
  keeps that reply until the list timestamp moves.
- **Lists:** The
  [txcript ChatGPT format notes](https://github.com/skillsynchq/txcript/blob/main/docs/formats/chatgpt.md),
  checked 2026-10-17, document separate active (`is_archived=false`) and
  archived (`is_archived=true`) lists. Sync pages both lists every run,
  checked by `TestSyncChatGPTPagesActiveAndArchivedLists`.
- **Detail format:** The
  [conversation export format notes](https://github.com/ThierryAbalea/chatgpt-conversation-export/blob/main/docs/format.md),
  checked 2026-10-17, describe a newer flat `messages` array with
  `page_info` pagination. Sync does not parse it. A detail without a `mapping`
  object or without both `conversation_id` and `id` counts as one failed chat
  toward the two-failures stop, and the run then reports that AgentsView needs
  an update (`TestSyncChatGPTUnsupportedFormatCountsTowardDetailStop`,
  `TestSyncChatGPTSingleUnsupportedDetail`). A detail that parses to no
  messages records freshness and is not fetched again until the list timestamp
  changes (`TestSyncChatGPTEmptyConversationFreshness`, 2026-11-17). Before
  2026-11-17 such chats were fetched on every run.
- **Identities and history:** The parser stores each user message's ChatGPT ID
  and parent ID as source identities, for ZIP imports and Sync alike.
  Assistant rows merge several nodes and carry no source identity, so a
  regenerated reply with identical text keeps pins matched by role, text, and
  occurrence rank. Sync and ZIP re-imports fill missing models in place, but
  ZIP re-imports skip existing chats in usage-only archives; only Sync fills
  missing identities (`TestImportChatGPTReimportLegacyRows`). A turn whose
  stored and incoming IDs differ is an edit. Appends, completed tool results,
  and extended text keep message IDs and pins. Edits, regenerations, and
  shorter chats replace the chat and keep the previous version in Trash under
  full, transcripts, and usage storage
  (`TestSyncChatGPTAppendFreshnessAndBranchChanges`,
  `TestSyncChatGPTReplacesShorterBranchAndPreservesLostPins`,
  `TestSyncChatGPTBackfillsLegacyIdentityBeforeReplacingEditedTurn`,
  `TestSyncChatGPTUsageArchiveShorterBranchKeepsTrashedCopy`). Since
  2026-11-17, a usage-only chat whose stored rows still match as a prefix but
  that has fewer messages also keeps a Trash copy
  (`TestSyncChatGPTUsageArchiveShorterCompatiblePrefixKeepsTrashedCopy`).
  Stored models stay when the same reply arrives with another model or none
  (`TestSyncChatGPTArchiveUpdatesAppendedTurns`,
  `TestSyncChatGPTUpdatesRetainedModelAndCachesFreshness`,
  `TestSyncChatGPTUsageArchiveFillsModelWithUnchangedTimestamp`).
- **Answer markup:** Assistant text parts carry rich-content markup in two
  forms: private-use markers (U+E200 kind, U+E202-separated fields, U+E201)
  for citations, entities, links, and widgets, and, since ChatGPT shipped
  Intelligent UI on 2026-10-07
  ([MacRumors](https://www.macrumors.com/2026/10/07/chatgpt-intelligent-ui/),
  checked 2026-12-08), JSX-like components such as `<Cite/>`, `<Entity/>`,
  `<Link/>`, `<CodeBlock>`, and layout widgets (`<box>`, `<grid>`, `<text>`).
  The parser converts both to markdown
  (`internal/parser/webchat/chatgpt_markup.go`). A private-use citation
  resolves through the message's `content_references` `grouped_webpages` entry
  whose `items[].refs` list the same result types and indices (the text's turn
  number differs from the metadata's `turn_index`); its `alt` is the markdown
  link. `<Cite>` tags had no matching entries in the exports examined, so they
  are dropped. Visuals without text in the export are dropped, widgets keep
  their text, tag and attribute names match without regard to case, a tag is
  component markup only when it has a known component name or a JSX `{...}`
  attribute value (other tags, such as HTML, stay), `<col>` (also an HTML void
  element, with no closing tag) is a widget only with a JSX attribute value or
  inside another widget, `<Link>` is the component only with a `url` attribute
  or a JSX value (HTML `<link>` has an `href`), markdown code (fenced and
  indented blocks and inline code, as goldmark parses the answer without HTML
  blocks) is untouched, consecutive text parts are converted together, and
  user text is not converted (`TestCleanChatGPTMarkup`,
  `TestAssembleTextPartsCleansAcrossParts`). The parser reports unconverted
  text as `PriorContent`. A re-import can update a non-empty row whose text
  matches that source or is a strict prefix of it. The update keeps the row's
  ID and pins (`TestImportChatGPTReimportConvertsOlderParse`).
- **Empty replies:** Thinking-model turns in Sync details examined on 2026-12-08
  carried, before each answer, a `reasoning_recap` node and often a `thoughts`
  node with no thought text; both assembled to empty assistant rows in nearly
  every synced chat. The parser drops assistant rows with no text and no
  attached tool after attaching tool nodes, then renumbers the rest. Empty
  user turns (attachment-only prompts) stay. Re-imports and Sync keep archived
  rows that match omitted replies at the same position, including rows with no
  timestamp. A matching archived markup-only reply is converted in place.
  Usage-only Sync matches the metadata that survives storage at each retained
  ordinal. These updates preserve row IDs and pins as the conversation grows
  (`TestParseChatGPTConversation_DropsEmptyReplies`,
  `TestImportChatGPTReimportKeepsLegacyEmptyReplies`).
- **Images and start time:** Browser details carry no asset identity, so images
  show as `[image unavailable]`. Sync keeps a ZIP-imported upload on a user
  turn whose position, role, timestamp, sanitized surrounding text, and saved
  IDs (when present) match (`TestSyncChatGPTZipImageReconciliation`).
  Generated images become placeholders even when unchanged, so the first Sync
  of a chat with a ZIP-imported generated image replaces it and keeps the
  original in Trash. When detail `create_time` is null or absent, Sync keeps
  the stored start time or uses the first dated message
  (`TestSyncChatGPTMissingCreateTime`).
- **ChatGPT Sync errors:** Before streaming, `chrome_host_required` reports a
  disconnected host and `chrome_sync_running` an active Chrome Sync. Stream
  errors use `browser_sync_auth_required` for an HTTP 401 and
  `chrome_host_update_required` for an incompatible extension. HTTP 429 that
  outlasts five tries, or a `Retry-After` over 60 s, ends the run
  (`TestSyncChatGPTLongRetryAfterKeepsEarlierWrites`).
- **Evidence limits:** The 5 s skew comes from one capture. Whether the list
  timestamp moves when a reply finishes is unverified. Project chats, Business
  workspaces, and the flat detail format are unverified. The live checks above
  predate the 2026-11-17 move onto the shared Sync runner; the move was
  verified with synthetic tests only. A live run on the moved code is still
  needed.
- **Hidden custom instructions (checked 2026-12-22):**
  [#4335](https://github.com/kenn-io/agentsview/issues/4335) reports that an
  export can hold the custom-instructions message as a `user` node with
  `metadata.is_visually_hidden_from_conversation: true`, which Agentsview
  showed as an empty first turn. OpenAI publishes no schema for the flag, and
  no real export was checked. The parser stores a flagged user message that
  has no text as an empty system row, outside prompt counts and first
  messages. A flagged message with text stays a prompt. Chats already imported
  are not reparsed. Importing or syncing one again is accepted but leaves its
  archived empty row and prompt count as they were
  (`TestChatGPTReimportHiddenInstructions`).

## Kiro CLI (`kiro`)

- **Format:** Legacy JSONL plus companion metadata JSON, and newer SQLite
  session databases.

    The issue-reported current layout uses
    `~/.kiro/sessions/<workspace>/sess_<id>/messages.jsonl` or the direct
    `sess_<id>/messages.jsonl` form, with optional `session.json`. Agentsview
    admits only these exact producer-relative shapes: one workspace segment, no
    `.history` or `snapshots` workspace, a valid `sess_<id>` directory, and no
    nested session directory. It preserves the literal `sess_<id>` identity and
    maps user, assistant, tool-call, and tool-result envelope fields; unknown
    and malformed records are ignored. This observed layout has no pinned
    producer schema source. For duplicate IDs, SQLite outranks current JSONL,
    current outranks legacy JSONL, configured root order breaks ties within a
    class, and recency then canonical path provide deterministic ties.

    kiro-cli writes each subagent's transcript, including subagents spawned by
    other subagents, flat at `sess_<id>/sub-executions/<subSessionId>.jsonl` in
    the same envelope as `messages.jsonl`. The spawning transcript records a
    `sub_agent_start` (`subSessionId`, `subAgentName`, `prompt`, `explanation`)
    and a `sub_agent_complete` (`subSessionId`, `status`, `response`,
    `errorMessage`); it writes no `tool_call` for the spawn, and record `id`
    values can repeat, so `subSessionId` is the pairing key. This layout was
    observed in local kiro-cli 2.34.1 output on 2026-10-27: every
    `sub_agent_start` had a matching sub-executions file, `response` was always
    a string, and failed spawns could also set `errorMessage`. Rechecked against
    local kiro-cli 2.34.2 output the same day: every `sub_agent_complete`
    `status` was `success` or `error`, and every ordinary `tool_result` record
    carried a `success` boolean or null. There is no producer schema.

- **Evidence:** `documentation`.

- **Upstream:** Kiro's first-party [license page](https://kiro.dev/license/) and
  [conversation-persistence documentation](https://kiro.dev/docs/cli/chat/#conversation-persistence)
  were checked 2026-07-19: current Kiro CLI is proprietary. The
  documentation confirms automatic per-directory database persistence,
  resume-by-ID, and manual JSON save/load, but does not publish either
  database generation's schema. The open-source predecessor can be cloned from
  `https://github.com/aws/amazon-q-developer-cli.git` at
  `15cc8f3cd18c4272925ce1c7053268eedff1ea0a`, but its pinned
  [conversation migration](https://github.com/aws/amazon-q-developer-cli/blob/15cc8f3cd18c4272925ce1c7053268eedff1ea0a/crates/chat-cli/src/database/sqlite_migrations/007_conversations_table.sql)
  does not establish either Kiro generation. For SQLite user turns, the
  parser follows Amazon Q Developer CLI’s
  [message types](https://github.com/aws/amazon-q-developer-cli/blob/15cc8f3cd18c4272925ce1c7053268eedff1ea0a/crates/chat-cli/src/cli/chat/message.rs)
  for `ToolUseResults`, `CancelledToolUses`, and the `Success` and `Error`
  statuses. Its
  [shell tool](https://github.com/aws/amazon-q-developer-cli/blob/15cc8f3cd18c4272925ce1c7053268eedff1ea0a/crates/chat-cli/src/cli/chat/tools/execute/mod.rs#L150-L164)
  returns `exit_status`, `stdout`, and `stderr` in a `Json` block. No output
  from a current Kiro release was checked for these SQLite fields. Useful
  independent format evidence can be cloned from
  `https://github.com/ingo-eichhorst/Irrlicht.git` at
  `12375a273a289c131a45b4fd3eb1ad6483b4e9d4`; see its pinned
  [Kiro JSONL parser](https://github.com/ingo-eichhorst/Irrlicht/blob/12375a273a289c131a45b4fd3eb1ad6483b4e9d4/core/adapters/inbound/agents/kirocli/parser.go),

    [sidecar metrics reader](https://github.com/ingo-eichhorst/Irrlicht/blob/12375a273a289c131a45b4fd3eb1ad6483b4e9d4/core/adapters/inbound/agents/kirocli/sidecar_metrics.go),
    and recorded
    [token-accounting assessment](https://github.com/ingo-eichhorst/Irrlicht/blob/12375a273a289c131a45b4fd3eb1ad6483b4e9d4/replaydata/agents/kiro-cli/scenarios/5-1_token-accounting/metadata.json).
    These are consumer observations, not Kiro producer authority, and they do
    not cover the newer `conversations_v2` writer.

- **Usage and cost:** JSONL events contain no model, token, cache, credit, or
  USD fields. The companion state can contain model/window metadata, context
  percentage, and per-turn credit metering; the recorded Kiro 2.5.1 evidence
  found input/output counters present but zero and no cache split. Agentsview
  currently consumes none of those sidecar usage fields, so it emits no Kiro
  usage or cost metrics.

- **Agentsview:** `internal/parser/kiro/kiro.go`,
  `internal/parser/kiro/kiro_sqlite.go`, and
  `internal/parser/kiro/kiro_provider.go`; both generations must remain
  discoverable. SQLite project attribution uses `conversations_v2.key`, with
  recorded environment metadata as the fallback when the key is empty. Bulk
  and single-session parsing honor the caller's filesystem-discovery policy;
  `TestKiroProviderSQLiteProjectDiscoveryPolicy` verifies project names and
  filesystem probes with discovery enabled and disabled. Both the current
  `session.json` and the legacy JSONL sidecar carry a `title`, which
  Agentsview uses as the session name; the SQLite generation carries none. The
  first message falls back to the title only when there is no user message.

    Each sub-executions file is its own source; only regular `<id>.jsonl` files
    directly inside `sub-executions` count. A `subSessionId` shaped like a
    session directory (`sess_<id>`) is ignored in spawn records and file names,
    because `kiro:sess_<id>` would collide with that session. Each spawn becomes
    an `invoke_subagent` Task tool call and result; the result records `success`
    as `completed` and `error` as `errored`, so a failed delegation counts in
    tool health, and leaves any other value unknown. Ordinary `tool_result`
    records' `success` is not read. Each subagent becomes session
    `kiro:<subSessionId>`, parsed from its own transcript only, with the project
    and working directory of its session's `session.json`. The parser links it
    to the session whose directory holds it; the subagent linker then moves a
    nested subagent onto the subagent whose Task call names it. Subagent
    sessions carry no name, because `subAgentName` lives only in the spawning
    transcript. Data version 151 reparses Kiro sources in place so archived
    sessions gain their Task calls. Limit: a session whose SQLite duplicate
    outranks its current JSONL source is parsed from SQLite, which is not read
    for spawns, so it records no Task calls; its subagents still sync from their
    own transcripts.

## Kiro IDE (`kiro-ide`)

- **Format:** Historical `.chat` files and newer workspace-session JSON data.
- **Evidence:** `no-public-source`.
- **Upstream:** Kiro's first-party [license page](https://kiro.dev/license/),
  [documentation](https://kiro.dev/docs/), and the public
  [kirodotdev/Kiro repository](https://github.com/kirodotdev/Kiro/tree/e8daa058590dd58efb14f6d41ddb3ba1a26cfba3)
  were checked 2026-07-19. The IDE is proprietary, and the public repository
  contains community and issue infrastructure rather than the IDE persistence
  serializer or a versioned disk schema.
- **Usage and cost:** Model metadata may be present, but the consumed format
  exposes no authoritative token, cache, reasoning, credit, or monetary cost.
- **Agentsview:** `internal/parser/kiro/kiro_ide.go` and
  `internal/parser/kiro/kiro_ide_provider.go`.

## Cortex (`cortex`)

- **Format:** A session JSON document with an optional `.history.jsonl`
  companion.
- **Evidence:** `documentation`.
- **Upstream:** Snowflake's first-party
  [CoCo session-replay guide](https://www.snowflake.com/en/developers/guides/create-shareable-coco-session-replays-with-cortex-replay/)
  was checked 2026-09-06 and documents automatic JSON transcript storage at
  `~/.snowflake/cortex/conversations/<session-id>.json`. It links an
  independent open-source reader: clone
  `https://github.com/dataprofessor/cortex-replay.git` at
  `d61d46a7acbe55b3367f695a04e56eca24871320` and inspect the pinned
  [session parser](https://github.com/dataprofessor/cortex-replay/blob/d61d46a7acbe55b3367f695a04e56eca24871320/src/parser.mjs).
  Rechecked the pinned reader on 2026-09-06: it supports the split-history
  companion and treats user rows containing only tool results and internal
  text as tool responses, not new prompts. This is consumer-side evidence;
  Snowflake does not publish the producer or a versioned schema.
- **Usage and cost:** The consumed files expose transcript content but no token,
  cache, reasoning, credit, or USD accounting.
- **Agentsview:** `internal/parser/cortex/cortex.go` and
  `internal/parser/cortex/cortex_provider.go`.

## Hermes Agent (`hermes`)

- **Format:** `state.db` for indexed state and usage, with JSONL/JSON session
  transcripts retained for compatibility.
- **Skills:** For state, JSON and JSONL messages, AgentsView retains the quoted
  skill name from the existing `[SYSTEM: The user has invoked the` prefix as a
  direct use alongside the displayed user instruction.
- **Evidence:** `source`.
- **Upstream:** Clone `https://github.com/NousResearch/hermes-agent.git` at
  `299e409f15aa5615a8a64be488580be92cda351e`; see
  [hermes_state.py](https://github.com/NousResearch/hermes-agent/blob/299e409f15aa5615a8a64be488580be92cda351e/hermes_state.py)
  and
  [usage_pricing.py](https://github.com/NousResearch/hermes-agent/blob/299e409f15aa5615a8a64be488580be92cda351e/agent/usage_pricing.py).
- **Windows root check (2026-09-22).** The pinned
  [Hermes constants](https://github.com/NousResearch/hermes-agent/blob/2182f51d7ce7073b61a91ffc110e1ccb68a877cc/hermes_constants.py)
  select `%LOCALAPPDATA%/hermes`, fall back to `~/AppData/Local/hermes`, and
  place `state.db` directly under that home. The
  [session-storage guide](https://github.com/NousResearch/hermes-agent/blob/2182f51d7ce7073b61a91ffc110e1ccb68a877cc/website/docs/developer-guide/session-storage.md)
  documents the same sibling database layout.
- **Timestamp check (2026-09-10):** Reverified the pinned `hermes_state.py`:
  `end_session` writes `ended_at` from `time.time()` only when closing a
  session. `append_message` and `_insert_message_rows` persist message times
  independently and accept explicit timestamps. Agentsview keeps the latest
  transcript or recorded end time and advances it when a state message is
  newer than both that value and `started_at`. The aggregate usage event still
  uses the recorded `ended_at`, falling back to `started_at`.
- **Incremental sync check (2026-10-14):** Reverified the pinned
  `hermes_state.py`: the `sessions` table has no modification timestamp, and
  message contents, titles and usage can change without updating `ended_at`.
  Agentsview therefore syncs each session as a virtual `state.db#<session ID>`
  source and compares that session's content fingerprint before parsing it.
  Hermes opens `state.db` in WAL mode and falls back to a rollback journal on
  filesystems without WAL support. In WAL mode a commit can change only
  `state.db-wal`, so session freshness includes the WAL file's modification
  time while the WAL contains frames. Fingerprints name each file by its path
  under the Hermes folder (`state.db`, `state.db-wal`, `sessions/<name>`)
  rather than its absolute local path, so an archive unpacked into a fresh
  folder keeps its fingerprints (`TestHermesFingerprintsIgnoreTheLocalFolder`).
- **Watcher change check (2026-11-10):** Reverified the entire producer tree at
  [Hermes `aca4f1df`](https://github.com/NousResearch/hermes-agent/tree/aca4f1df).
  Stores with a positive integer schema version at most 33,
  `transcript_revision`, and complete native message-update triggers use a
  per-session token to skip unchanged members on database and WAL events. The
  token includes parsed session fields, model usage ledger rows, transcript
  revision, and a checksum over every message ID, timestamp, and finish
  reason. The checksum scans message history. Tokens also include whether
  rewrite tracking was verified when they were created, in both direct and
  bulk fingerprint passes. Enabling tracking after an untracked edit therefore
  requires a full check. Tokens created before this provenance was included
  also receive one full check. The native `messages_transcript_revision_update`
  and `messages_display_revision_update` definitions in
  [hermes_state_common.py](https://github.com/NousResearch/hermes-agent/blob/aca4f1df/hermes_state_common.py)
  cover payload and display rewrites. Coverage is rechecked on every event:
  an older writer can recreate shorter triggers. Invalid or future schema
  versions and incomplete trigger coverage retain full checks.
  [Native recovery](https://github.com/NousResearch/hermes-agent/blob/aca4f1df/hermes_cli/session_recovery.py)
  repairs all out-of-window timestamps in fresh recovery output. Installing
  that output changes the timestamp checksum even when revision and live count
  stay unchanged. No replacement tracker is used. Reverify these couplings
  when the producer changes: additive changes can occur without a
  schema-version bump. The pinned tree has no independent message session-ID
  reassignment. A finish-reason change in
  [transcript repair](https://github.com/NousResearch/hermes-agent/blob/aca4f1df/agent/transcript_repair.py#L317-L328)
  names content and display metadata in the update, advancing the revision.
  [Prune rewrites](https://github.com/NousResearch/hermes-agent/blob/aca4f1df/hermes_state_prune_rewrite.py#L225-L249)
  first insert a retained row with a new ID, advancing the greatest message
  ID. Transcript-file edits use their own `sessions/` events. Listing costs
  session metadata, distinct lifetime ledger keys, and message history, not
  only changed sessions. Auxiliary same-key ledger UPSERTs can leave session
  fields/revision unchanged, so the full ledger read remains necessary under
  the current producer contract. Ledger keys aggregate route/task usage; their
  lifetime count has no verified constant bound per session. Database events
  also scan transcript directory entries and check membership in the same read
  snapshot, so transcripts for missing or unreadable rows remain discoverable.
  Unchanged members need only indexed session lookups; selected members also
  check message readability. Cron members still receive full fingerprint
  checks because an ancestor can change their resolved job. Other selected
  members read transcript payloads. The new fingerprint format causes one
  reparse of previously imported sessions as they are checked.
- **Raw capture check (2026-11-02):** Reverified
  [hermes_state.py](https://github.com/NousResearch/hermes-agent/blob/489c1ac298f8ed13ccd688c97e4097f161046c0b/hermes_state.py)
  and
  [hermes_state_dbfile.py](https://github.com/NousResearch/hermes-agent/blob/489c1ac298f8ed13ccd688c97e4097f161046c0b/hermes_state_dbfile.py),
  and
  [hermes_state_wal.py](https://github.com/NousResearch/hermes-agent/blob/489c1ac298f8ed13ccd688c97e4097f161046c0b/hermes_state_wal.py).
  The database lives at `get_hermes_home()/state.db`; a replaced database
  can fall back to appending `HERMES_HOME/sessions/<id>.jsonl`. WAL/SHM belong
  to the live database generation. AgentsView captures a standalone online
  backup with committed WAL content and the JSONL/legacy JSON companions its
  parser reads. Each configured home/profile keeps its own source identity,
  including homes temporarily lacking a database. Hosted snapshots preserve
  omitted archived members. See
  [Hermes raw capture](../hosted-raw-sync.md#hermes-homes-and-profiles) for
  root availability, retention and timezone limits.
- **Profiles and backfill check (2026-11-03):** Reverified the pinned
  [profiles guide](https://github.com/NousResearch/hermes-agent/blob/c4b2beea778ceca1462b91282589338b5e80781f/website/docs/user-guide/profiles.md)
  and
  [session-storage guide](https://github.com/NousResearch/hermes-agent/blob/c4b2beea778ceca1462b91282589338b5e80781f/website/docs/developer-guide/session-storage.md):
  named profiles are separate Hermes homes below
  `~/.hermes/profiles/<name>/`, and each home stores its own `state.db`.
  `HERMES_HOME` identifies the selected profile home. The parent `profiles`
  directory is a dynamic container, so a configured symlink to that container
  must retain its container role after raw backfill canonicalizes and resumes
  saved roots.
- **Configured sessions path check (2026-11-04, revised 2026-11-28):** A Hermes
  home keeps `state.db` beside its `sessions/` directory, so raw capture takes
  a root's role from its configured spelling rather than from link targets or
  current contents. See
  [Hermes homes and profiles](../hosted-raw-sync.md#hermes-homes-and-profiles).
- **Raw capture limit check (2026-11-28):** Reverified the
  [profiles guide](https://github.com/NousResearch/hermes-agent/blob/aca4f1df/website/docs/user-guide/profiles.md),
  the
  [session-storage guide](https://github.com/NousResearch/hermes-agent/blob/aca4f1df/website/docs/developer-guide/session-storage.md)
  and
  [hermes_state.py](https://github.com/NousResearch/hermes-agent/blob/aca4f1df/hermes_state.py)
  at Hermes `aca4f1df`. `state.db` holds message history and replaces the
  earlier per-session JSONL files. `divert_session_transcript_jsonl` still
  appends `HERMES_HOME/sessions/<id>.jsonl`, but only when `state.db` was
  replaced under a live process, and nothing at this revision writes
  `session_*.json`. Transcript files in a home therefore come mostly from
  older releases. Named profiles are directories under `~/.hermes/profiles/`;
  clones are staged beside that container and published with one rename, and
  the guide describes no symlinked profile directories. Raw capture skips
  symlinks and files directly inside the container, as local parsing does, and
  counts `state.db` plus each transcript against the 4,096-entry manifest
  limit per home. Upstream recognizes a profile only when it has identity
  files; AgentsView still treats every child directory as a profile. See
  [Hermes home size limits](../hosted-raw-sync.md#hermes-home-size-limits).
- **Model usage check (2026-10-22):**
  [hermes_state_usage.py](https://github.com/NousResearch/hermes-agent/blob/3ba2b0787ed3a73ec3b08085ed0137f235209cf4/hermes_state_usage.py)
  records per-model and billing-route deltas in `session_model_usage`.
  Task-empty and `voice_chat` rows also update the session summary. Auxiliary
  tasks, including background review and title generation, update only the
  ledger. Cumulative gateway updates write only the summary. Agentsview counts
  ledger rows plus each token bucket's uncovered summary remainder, so calls
  count once and keep their recorded model. Missing ledgers retain summary
  accounting; ledgers without `task` describe main usage. Member fingerprints
  include ordered ledger keys and accounting fields for both Hermes and Augure
  Desktop. Reverified the producer's delta transaction: main ledger costs use
  the summary's cost basis, leaving only positive uncovered cost on its model.
  Unknown summary cost preserves known ledger costs and lets catalog pricing
  fill unknown costs. Sourced actual and included zeros remain known; default
  zero estimates remain unknown. Malformed numeric rows warn and are omitted,
  preserving valid rows and leaving uncovered main usage in the session
  summary. Nullable ledger token counters count as zero.
- **Usage and cost:** State records distinguish input, output, cache-read,
  cache-write, and reasoning tokens and can retain estimated or actual cost
  with status/source metadata. Agentsview uses provider-reported cost when it
  is meaningfully identified; otherwise it falls back to catalog pricing.
- **Cron identity:**
  [hermes_state_ids.py](https://github.com/NousResearch/hermes-agent/blob/489c1ac298f8ed13ccd688c97e4097f161046c0b/hermes_state_ids.py)
  recognizes `cron_<job ID>_<YYYYMMDD>_<HHMMSS>` with job IDs matching
  `[A-Za-z0-9][A-Za-z0-9._-]*`.
  [cron/scheduler.py](https://github.com/NousResearch/hermes-agent/blob/489c1ac298f8ed13ccd688c97e4097f161046c0b/cron/scheduler.py)
  records `source = "cron"` and titles as the job name followed by `·` and
  the run timestamp. `_title_base` falls back to `cron {job_id}` for a blank
  job name. Agentsview treats that generated title as unnamed and stores
  `group_key` as the job ID plus a hash of the source home path. Usage groups
  by project, machine, home and job ID. The pinned recognizer's legacy `job-1`
  example was reverified on 2026-10-09. The `home scopes` subtest of
  `TestHermesCronStateGroups` verifies that rewritten Windows paths keep
  distinct homes separate by accepting both path separators. Names derive from
  the recorded `session_name`; the usage cache stores the derived label and
  journals name changes on grouped runs. Usage-only archives show job IDs
  because their titles are discarded. Resync copies preserve stored job IDs,
  including imported sessions. Archived runs whose sources were gone before
  upgrading stay individual sessions unless they already have a stored job ID.
- **Agentsview:** `internal/parser/hermes/hermes.go` and
  `internal/parser/hermes/hermes_provider.go`; database and file generations
  are both recognized. Transcript projects use `platform`. A non-empty
  `state.db` source takes precedence over transcript platform for grouping as
  well as project. Explicit non-cron sources clear the job and its retention
  flag; absent sources keep transcript evidence. Cron continuations follow
  `state.db` parent links with cycle detection; transcript runs group by their
  run ID only. All cron runs retain the `hermes-cron` project.
  `delete_session` in
  [hermes_state_sessions.py](https://github.com/NousResearch/hermes-agent/blob/489c1ac298f8ed13ccd688c97e4097f161046c0b/hermes_state_sessions.py)
  and `prune_sessions` in
  [hermes_state_maintenance.py](https://github.com/NousResearch/hermes-agent/blob/489c1ac298f8ed13ccd688c97e4097f161046c0b/hermes_state_maintenance.py)
  clear surviving children's parent links. A cron continuation whose
  ancestors were pruned keeps its stored job, including transcript-only parses
  and Augure Desktop. Cron member fingerprints include the resolved job ID in
  direct and cached reads for both providers. Scoped reconciliation recognises
  virtual state members from membership proofs or configured archive paths,
  including after a profile disappears. Reverified 2026-11-12 with a state
  session moved between two configured roots: syncing its former root, even
  after removing the old profile, preserves the complete archived session as
  source-present. This includes profiles named `sessions` or `state.db`.

## Factory Droid (`factory`)

- **Format:** One `<uuid>.jsonl` transcript per session under
  `~/.factory/sessions/<cwd-slug>/` (the working directory with `/` replaced
  by `-`), plus a `<uuid>.settings.json` sidecar. The transcript opens with a
  `session_start` record (`id`, `title`, `cwd`, `owner`, and, for a session
  started by another session's tool call, `callingSessionId` and
  `callingToolUseId`) followed by `message` records whose `message.content`
  uses Anthropic-shaped blocks (`text`, `thinking`, `tool_use`, `tool_result`,
  `image`); `todo_state`, `agent_turn_outcome`, `compaction_state`, and
  `session_end` records carry no transcript content. Assistant messages carry
  `modelId` and `reasoningEffort`.
- **Visibility:** User records with `visibility: "llm_only"` are Droid-injected
  `<system-reminder>` context. `visibility: "user_only"` marks three things:
  hook runs (`hookEventName` with empty `content`), UI notices such as
  provider errors and MCP status (user text), and nested Script tool calls
  (assistant `tool_use` and user `tool_result` pairs). A prompt with pasted
  images carries `image` blocks and an "Attached image local file paths"
  `<system-reminder>` text block ahead of the typed text.
- **Evidence:** `no-public-source`.
- **Upstream:** The [Factory documentation](https://docs.factory.ai) was checked
  2026-09-02; the Droid CLI is closed source and no persistence schema is
  published. The format above is recorded from local observation of
  `version: 2` transcripts, rechecked 2026-11-16 against current Droid output;
  see kenn-io/agentsview#1358.
- **Usage and cost:** The transcript carries no per-message usage. The
  `settings.json` sidecar keeps session-cumulative `tokenUsage`
  (`inputTokens`, `outputTokens`, `cacheCreationTokens`, `cacheReadTokens`,
  `thinkingTokens`) plus a proprietary `factoryCredits` figure that Agentsview
  does not use, the session `model`, and the provider in `providerLock`
  (earlier releases wrote `apiProviderLock`). `inclusiveTokenUsage` equals
  `tokenUsage` plus every entry in `childInclusiveTokenUsageBySessionId`,
  which holds the totals of subagent sessions this session started. Most
  subagents leave no transcript; a persisted one sits beside its parent with a
  `session_start.callingSessionId` link and matching totals in its own
  sidecar. Agentsview emits one aggregate usage event from `tokenUsage`, plus
  one event per child, priced as the parent's model because the sidecar does
  not record the child's model. A session with `callingSessionId` emits no
  usage, so each child is counted once, on its parent, whether or not its
  transcript exists. All Factory events use the `session` source because they
  are cumulative totals, so per-request token bounds do not apply and peak
  context stays unknown. Bring-your-own-key models are recorded as
  `custom:<name>-<index>` and stay unpriced without a custom pricing entry.
- **Agentsview:** `internal/parser/factory/factory.go` and
  `internal/parser/factory/factory_provider.go`.

## Forge (`forge`)

- **Format:** A `.forge.db` SQLite database containing conversations, context
  messages, and usage records.
- **Evidence:** `source`.
- **Upstream:** Clone `https://github.com/tailcallhq/forgecode.git` at
  `c5698103bce973d1c569ae905bca6f34ba85c1d0`; see
  [conversation_record.rs](https://github.com/tailcallhq/forgecode/blob/c5698103bce973d1c569ae905bca6f34ba85c1d0/crates/forge_repo/src/conversation/conversation_record.rs)
  and the pinned
  [conversation migration](https://github.com/tailcallhq/forgecode/blob/c5698103bce973d1c569ae905bca6f34ba85c1d0/crates/forge_repo/src/database/migrations/2025-09-12-065405_create_conversations_table/up.sql).
- **Usage and cost:** Usage records distinguish actual prompt, completion, and
  cached tokens. Although Forge domain data can discuss cost, Agentsview does
  not consume a direct persisted currency total from this store and instead
  catalog-prices normalized tokens.
- **Compaction usage:** Forge
  [moves the usage of removed messages](https://github.com/tailcallhq/forgecode/blob/c5698103bce973d1c569ae905bca6f34ba85c1d0/crates/forge_app/src/compact.rs#L136-L148)
  to the summary, which has no model. Agentsview stores it as a session
  total (`internal/ingest/forge_summary_usage.go`), because it adds up many
  requests. Its model is that of the next reply, or of the one before. If the
  removed replies used several models, their tokens all count for that one.
- **Input includes cache:**
  [response.rs](https://github.com/tailcallhq/forgecode/blob/c5698103bce973d1c569ae905bca6f34ba85c1d0/crates/forge_app/src/dto/anthropic/response.rs#L177-L187)
  adds cache reads and writes to `prompt_tokens`, while `cached_tokens`
  holds reads only. Agentsview subtracts `cached_tokens`, so cache writes stay
  in input.
  [Bedrock](https://github.com/tailcallhq/forgecode/blob/c5698103bce973d1c569ae905bca6f34ba85c1d0/crates/forge_repo/src/provider/bedrock.rs#L418-L429)
  excludes cache reads and writes from the prompt. When the total equals
  prompt plus completion plus cache, Agentsview adds cache to context only.
- **Usage-only records (checked 2026-11-11 at the pinned commit):**
  [result_stream_ext.rs](https://github.com/tailcallhq/forgecode/blob/c5698103bce973d1c569ae905bca6f34ba85c1d0/crates/forge_domain/src/result_stream_ext.rs#L270-L277)
  rejects an empty completion only when it has no finish reason. A `stop` or
  `length` reply with no text, reasoning, or tool call is stored as an
  assistant message with usage and `content: ""`. Agentsview stores it as a
  hidden usage-only row.
- **Agentsview:** `internal/parser/forge/forge.go`. Reverified 2026-09-10 with
  isolated SQLite fixtures: hosted WAL snapshots use immutable reads in
  read-only materializations; live reads retain uncheckpointed WAL rows.
  Producer schema and usage semantics are unchanged.

## Devin CLI (`devin`)

- **Dialogue projection:** Reverified 2026-10-17 against parser fixtures.
  Structured text blocks retain literal markers separately from reasoning and
  tool calls.
- **Format:** `cli/sessions.db` for session metadata plus transcript JSON
  artifacts. The `sessions.created_at`, `sessions.last_activity_at`, and
  `message_nodes.created_at` columns are Unix epoch seconds (not
  milliseconds). Verified against a live Devin CLI database 2026-07-31, and
  reverified independently against CLI 3000.3.22 the same day. Because the
  unit is observed rather than documented, the parser rejects values outside
  the nanosecond-representable epoch-second range instead of converting them,
  so a future unit change surfaces as missing timestamps rather than as a
  silently overflowed far-future mtime that would wedge resync.
- **Empty sessions:** Devin Desktop can create a session row before it writes
  any message nodes or a transcript (see
  [issue #3419](https://github.com/kenn-io/agentsview/issues/3419)). Verified
  with synthetic SQLite fixtures: AgentsView skips such rows until a node
  yields a message or a transcript is exported.
- **Evidence:** `no-public-source`.
- **Upstream:** Cognition's first-party
  [Devin documentation](https://docs.devin.ai/) and public repositories were
  searched 2026-07-19; no CLI database schema or transcript serializer was
  published. The transcript generation follows the public Agent Trajectory
  Interchange Format: clone `https://github.com/harbor-framework/harbor.git`
  at `071281b3d931aafd6a5375fa7d5933e23054d784` and see the pinned
  [ATIF specification](https://github.com/harbor-framework/harbor/blob/071281b3d931aafd6a5375fa7d5933e23054d784/rfcs/0001-trajectory-format.md).
  Devin-specific field aliases and the SQLite enrichment store are
  independently documented by `https://github.com/getagentseal/codeburn.git`
  at `3472885629c41725b40c19c0780ecce148b067bf` in its
  [Devin format notes](https://github.com/getagentseal/codeburn/blob/3472885629c41725b40c19c0780ecce148b067bf/docs/providers/devin.md).
  The pinned
  [Devin parser](https://github.com/getagentseal/codeburn/blob/3472885629c41725b40c19c0780ecce148b067bf/src/providers/devin.ts)
  makes the observed aliases reproducible. Neither project is Cognition's
  producer source.
- **Usage and cost:** Message or aggregate metrics can persist prompt,
  completion, and cached tokens. The parser handles multiple observed field
  names; no authoritative provider-reported USD value is consumed, so pricing
  is catalog-derived when model attribution is possible. Transcript JSON is
  written only by an explicit session export, so most sessions have none; for
  those the parser reads per-assistant-message counters from the
  `message_nodes` fallback at `chat_message -> metadata.metrics`
  (`input_tokens`, `output_tokens`, `cache_read_tokens`,
  `cache_creation_tokens`, any of which may be JSON null). `message_nodes` is
  a forest, so totals are summed only along the main chain
  (`sessions.main_chain_id` walked up via `parent_node_id`); summing every row
  double-counts retries and edits. Older databases that predate
  `sessions.main_chain_id` keep that field invalid and fall back to all
  message nodes in creation order. Verified against a live Devin CLI database.
  Each message-node request is attributed to the concrete model at
  `metadata.generation_model` (falling back to the session-level
  `sessions.model` alias), because the session column is often empty or a
  coarse alias. Devin reports the base model with a reasoning-effort or speed
  tier appended (`-thinking`, `-high`, `-medium`, `-low`, `-xhigh`, `-max`,
  and `-*-fast` combinations); those tiers do not change per-token price, so
  the shared pricing resolver strips them to the base model as a last-resort
  match (see `EffortTierBaseModel` in `internal/pricing/normalize.go`). Truly
  opaque names (`adaptive`, `compactor`, `MODEL_PRIVATE_*`, Devin codenames
  such as `claude-5-fable-*`) have no catalog entry and remain unpriced.
  `message_nodes.node_id` and transcript `step_id` are per-session sequences
  (`UNIQUE(session_id, node_id)` in the Devin DDL), so message source
  identities are prefixed with the session id to stay unique under
  cross-session usage deduplication. Verified against a live Devin CLI
  database 2026-09-17.
- **Subagent chains (checked 2027-01-01):** Newer Devin CLI databases record
  each `run_subagent` chain in
  `subagent_heads(session_id, agent_id, chain_node_id, updated_at)` pointing
  into `message_nodes` (independently documented in
  [deja-vu](https://github.com/vshulcz/deja-vu/blob/88a3f2fc74168098929287d7093f161c63536df3/internal/sources/devin.go#L48-L52)).
  Agentsview walks each declared subagent chain (skipping any node already
  on the main chain) and emits a linked `subagent` session
  `devin:<session_id>:<agent_id>` so subagent messages and tokens are archived
  once. Data version 297 reparses stored Devin sessions.
- **Agentsview:** `internal/parser/devin/devin.go` and
  `internal/parser/devin/devin_provider.go`; metric aliases are implementation
  evidence because the upstream schema is unavailable.

## Piebald (`piebald`)

- **Format:** An `app.db` SQLite database containing chats, projects, and
  messages.
- **Evidence:** `source`.
- **Upstream:** Clone `https://github.com/Piebald-AI/splitrail.git` at
  `e2f195906dc7bf80d0faf16281cf9544e6413d01`; its first-party
  [Piebald analyzer](https://github.com/Piebald-AI/splitrail/blob/e2f195906dc7bf80d0faf16281cf9544e6413d01/src/analyzers/piebald.rs)
  defines the database location, `chats`/`projects`/`messages` joins, token
  columns, service-tier joins, and normalization. This is a read-only
  first-party schema consumer rather than the application serializer, but it
  is maintained by the product company and directly targets the current store.
- **Usage and cost:** Messages can persist input, output, reasoning, cache-read,
  cache-write, model, and service-tier data. The official analyzer derives
  price from those fields; it does not read a persisted provider USD total.
  Agentsview likewise normalizes the counters and catalog-prices the result.
- **Agentsview:** `internal/parser/piebald/piebald.go`. Reverified 2026-09-17
  with isolated SQLite fixtures: hosted WAL snapshots use immutable reads in
  read-only materializations; live reads retain uncheckpointed WAL rows. The
  parser probes `chats` and uses an empty SQL literal when `current_directory`
  is absent. Issue [#1819](https://github.com/kenn-io/agentsview/issues/1819)
  reports an older schema, but no database was attached, so that
  release-specific claim is unverified. The pinned analyzer reads the current
  store and does not prove the historical schema. Reverified 2026-09-20: the
  pinned analyzer joins `chats` to `projects` without selecting
  `chats.current_directory`. Sync remembers schema failures until database or
  WAL state changes. Reverified 2026-09-24: the pinned analyzer reads integer
  chat and message row IDs from each local database. An isolated SQLite
  fixture parsed through the provider and projected into PostgreSQL confirms
  that equal chat IDs from independent capture sources need separate hosted
  identities. Hosted groups and public base aliases include the capture source;
  fork groups also include the parsed member ID because forks share their
  parent chat's `SourceSessionID`. Original parser IDs remain available for
  source-owned links.

## Warp (`warp`)

- **Format:** A `warp.sqlite` database whose conversation records include
  transcript metadata and aggregate usage counters.

- **Evidence:** `source`.

- **Upstream:** Clone `https://github.com/warpdotdev/warp.git` at
  `69ce3728acae0b01c2f457b65a90c144664686aa`; see the pinned
  [agent conversation migration](https://github.com/warpdotdev/warp/blob/69ce3728acae0b01c2f457b65a90c144664686aa/crates/persistence/migrations/2025-06-09-013710_create_agent_conversations_table/up.sql),

    [persistence writer](https://github.com/warpdotdev/warp/blob/69ce3728acae0b01c2f457b65a90c144664686aa/app/src/persistence/agent.rs),
    and
    [conversation usage types](https://github.com/warpdotdev/warp/blob/69ce3728acae0b01c2f457b65a90c144664686aa/crates/persistence/src/model.rs).

- **Usage and cost:** The consumed metadata has aggregate `warp_tokens` and
  `byok_tokens` by model and category, plus custom-endpoint tokens and credit
  fields upstream. Agentsview consumes only the Warp/BYOK aggregates; they are
  not attributable per-request billing tokens, cache splits, or reasoning, so
  it reports them as session metrics and does not derive USD from them.

- **Agentsview:** `internal/parser/warp/warp.go` and
  `internal/parser/warp_paths.go`. Reverified 2026-09-10 with isolated SQLite
  fixtures: hosted WAL snapshots use immutable reads in read-only
  materializations; live reads retain uncheckpointed WAL rows. Producer schema
  and usage semantics are unchanged.

## Positron (`positron`)

- **Format:** VS Code-derived `chatSessions` JSON snapshots or JSONL operation
  logs in Positron workspace storage.
- **Evidence:** `source`.
- **Upstream:** Clone `https://github.com/posit-dev/positron.git` at
  `61345078cc1833b740fda2b1fe1aabc8472d2249`; see
  [chatModel.ts](https://github.com/posit-dev/positron/blob/61345078cc1833b740fda2b1fe1aabc8472d2249/src/vs/workbench/contrib/chat/common/model/chatModel.ts)
  and
  [chatSessionStore.ts](https://github.com/posit-dev/positron/blob/61345078cc1833b740fda2b1fe1aabc8472d2249/src/vs/workbench/contrib/chat/common/model/chatSessionStore.ts).
- **Usage and cost:** The underlying VS Code shape can carry prompt/output
  metadata and model identity, but the Positron provider currently exposes no
  usage events. Cache, reasoning, and monetary cost are therefore absent from
  Agentsview analytics for this provider.
- **Agentsview:** `internal/parser/positron/positron_provider.go` and the shared
  decoding in `internal/parser/vscode/vscode_copilot.go`; the lack of usage
  export is a parser limitation, not proof that upstream never records
  metadata. Session names follow the VS Code Copilot `customTitle` rule, and
  terminal results follow its `toolSpecificData` rule.

## Posit Assistant (`posit-assistant`)

- **Format:** Workspace conversation directories containing `conversation.json`,
  `lm-messages.jsonl`, `ui-messages.jsonl`, and an optional
  `usage-events.jsonl` sidecar of auxiliary per-request usage.
- **Evidence:** `no-public-source`.
- **Upstream:** Posit's product documentation and the
  [posit-dev GitHub organization](https://github.com/posit-dev) were searched
  2026-07-19. Clone the public Positron repository
  `https://github.com/posit-dev/positron.git` at
  `61345078cc1833b740fda2b1fe1aabc8472d2249`; its current tree includes an
  older
  [Copilot conversation store](https://github.com/posit-dev/positron/blob/61345078cc1833b740fda2b1fe1aabc8472d2249/extensions/copilot/src/extension/conversationStore/node/conversationStore.ts),
  but contains no producer for `.posit/assistant/workspaces`,
  `conversation.json`, or `lm-messages.jsonl`. Demo and feedback repositories
  were also public, but no matching producer or authoritative
  persisted-session schema was found.
- **Usage and cost:** Language-model messages can persist input, output,
  cache-read, and cache-write tokens with model identity. Observed GLM, Gemma,
  and Kimi records use the Anthropic-shaped `cacheWriteTokens` field for the
  uncached prompt remainder while leaving `inputTokens` at zero; these model
  families do not expose a separately billed cache-write category in the
  pricing catalog. Claude records retain real cache-write semantics.
  Agentsview catalog-prices these values; no provider-reported USD total is
  consumed. Auxiliary usage that never appears in the transcript —
  cache-keepalive pings and classifier calls — is appended to
  `usage-events.jsonl` as
  `{"type":"usage","kind":"keepalive"|"classifier", "timestamp":…,"anchorMessageId":…,"providerId":…,"modelId":…, "inputTokens":…,"outputTokens":…,"totalTokens":…,"cacheReadTokens":…, "cacheWriteTokens":…}`
  lines; subagent conversations carry their own sidecar. Observed on real
  idle sessions: repeated keepalive pings whose spend is invisible in
  `lm-messages.jsonl`. Assistant messages additionally carry a billing
  provider identity at `providerOptions.providerMetadata.positai.providerId`,
  and sidecar lines carry the same identity as their top-level `providerId`.
  Observed values are `positai` for requests billed through the managed Posit
  AI service and `anthropic` for bring-your-own-provider requests; both can
  appear within one session. These serialized values are implementation
  evidence from observed session artifacts, not published schema. Separately,
  Posit's public [FAQ](https://docs.posit.co/posit-ai/user/faq/) states that
  managed credit usage "is calculated at a 10% premium over model provider
  rates" (checked 2026-08-29); the FAQ substantiates the premium but does not
  define the `providerId` field. Agentsview applies the 11/10 billing
  adjustment only to rows whose provider ID is exactly `positai`. Empty and
  other values, including `anthropic`, price at base catalog rates, custom
  pricing overrides are never adjusted, and explicit reported costs stay
  authoritative.
- **Agentsview:** `internal/parser/positassistant/posit_assistant_provider.go`;
  current schema details are based on observed files and fixtures. Reverified
  2026-08-22 against the samples reported in
  [#1466](https://github.com/kenn-io/agentsview/issues/1466): the parser folds
  the persisted cache-write remainder into uncached input only for recognized
  GLM, Gemma, and Kimi model families. Missing and unrecognized model
  identities preserve Posit Assistant's original buckets, and full context
  remains the sum of the persisted input, cache-read, and cache-write fields.
  Data version 91 reparses existing Posit Assistant archives through the
  normal non-destructive resync path. `usage-events.jsonl` lines are ingested
  as request-scoped usage events (`posit-assistant-` + kind) with the same
  model-family token normalization; the sidecar participates in the composite
  fingerprint and changed-path classification so keepalive appends on
  otherwise idle sessions trigger resync. Data version 92 reparses existing
  archives to pick up sidecar spend. Conversations with valid sidecar usage
  are retained even when they have no renderable transcript messages, and
  newer sidecar timestamps extend the session end time. Data version 95 reparses
  existing archives so message and usage-event rows persist the row-level
  provider identity that drives the billing adjustment.
- **Reasoning effort:** Assistant messages in `lm-messages.jsonl` store the
  thinking effort the request used as
  `message.providerOptions.providerMetadata.positai.thinkingEffort`. The field
  is a plain string; the writer's current vocabulary is `off`, `minimal`,
  `low`, `medium`, `high`, `xhigh`, and `max`, and model-specific levels such
  as `adaptive` are also honored. Agentsview keeps whatever string was written
  in `reasoning_effort`, including `off`. The value is resolved against the
  selected model's supported levels before the request, so it reflects the
  effective level, and it can change between messages. Only assistant messages
  carry it; the field is omitted for models without thinking support and for
  logs written before it existed, which leave `reasoning_effort` empty. There
  is no fallback: `conversation.json` root `metadata.model.thinkingEffort`
  holds only the latest preference for the whole conversation and has existed
  only since the same change, so it would misdate mid-session changes. The
  field was added to the Posit Assistant message metadata type in the
  `posit-dev/databot` change "Make model preferences persistent
  per-conversation and restructure settings" (#1081, commit `495f493cf`,
  2026-04-21), first shipped in the Positron release `v0.3.3` (2026-04-24).
  This is from a private repository, so the evidence level is unchanged. Data
  version 161 reparses Posit Assistant archives to pick this up.

## Z Code (`zcode`)

- **Format:** A `db.sqlite` database, including a `model_usage` table.
- **Evidence:** `no-public-source`.
- **Upstream:** Z Code's first-party product pages, documentation, and public
  GitHub organization surfaces were searched 2026-07-19. Its
  [usage documentation](https://zcode.z.ai/en/docs/usage-stats) confirms that
  the application reads local ZCode session records and presents token,
  session, message, and model totals, but does not publish the database
  schema. For a reproducible independent schema observation, clone
  `https://github.com/getagentseal/codeburn.git` at
  `3472885629c41725b40c19c0780ecce148b067bf` and inspect the pinned
  [ZCode format notes](https://github.com/getagentseal/codeburn/blob/3472885629c41725b40c19c0780ecce148b067bf/docs/providers/zcode.md)
  and
  [parser](https://github.com/getagentseal/codeburn/blob/3472885629c41725b40c19c0780ecce148b067bf/src/providers/zcode.ts).
  No producer migration or source was found.
- **Usage and cost:** `model_usage` rows persist input, output, reasoning,
  cache-creation, cache-read, computed total, and model data. `input_tokens`
  includes cache reads and writes, according to the third-party
  [ZCode format notes](https://github.com/getagentseal/codeburn/blob/3472885629c41725b40c19c0780ecce148b067bf/docs/providers/zcode.md)
  pinned above, so Agentsview subtracts both to get uncached input. It emits
  usage events and derives monetary price from its catalog rather than a
  provider-reported USD value.
- **Agentsview:** `internal/parser/zcode/zcode.go`; table and column semantics
  remain reverse-engineered implementation evidence. Rechecked 2026-09-10
  against isolated SQLite fixtures: stable WAL snapshots parse read-only, live
  WAL rows remain visible, and a damaged usage-table page preserves session
  discovery while parsing reports the per-session error. Cancellation still
  aborts usage-mtime lookup. Hosted tool skill inference uses recorded path
  names without reading worker-local frontmatter, as checked by
  `TestHostedSkillInferenceKeepsNamesLexical`. Captured WAL fixtures also pass
  through capture, object storage, PostgreSQL job leases, and the hosted
  worker to its projection boundary in
  `TestRawCapturedSourcesReachHostedWorker`. No producer schema change is
  inferred.

## Goose (`goose`)

- **Format:** A shared SQLite `sessions.db`. Schema version 15 stores session
  metadata in `sessions`, ordered role messages with tagged JSON content in
  `messages`, and request-scoped token and cost records in `usage_ledger`.

- **Evidence:** `source`.

- **Upstream:** Clone `https://github.com/aaif-goose/goose.git` at
  `5ab0e6df34e69444f6f2016de40717a9f54bf816`; see the pinned

    [session manager](https://github.com/aaif-goose/goose/blob/5ab0e6df34e69444f6f2016de40717a9f54bf816/crates/goose/src/session/session_manager.rs),

    [message model](https://github.com/aaif-goose/goose/blob/5ab0e6df34e69444f6f2016de40717a9f54bf816/crates/goose-provider-types/src/conversation/message.rs),

    [tool-result serialization](https://github.com/aaif-goose/goose/blob/5ab0e6df34e69444f6f2016de40717a9f54bf816/crates/goose-provider-types/src/conversation/tool_result_serde.rs),
    and
    [path resolution](https://github.com/aaif-goose/goose/blob/5ab0e6df34e69444f6f2016de40717a9f54bf816/crates/goose/src/config/paths.rs).

    `Paths::data_dir()` uses etcetera 0.11 `choose_app_strategy` (XDG on macOS and
    Linux; the Windows strategy appends a `data` subfolder under
    `%APPDATA%\Block\goose\`), and `GOOSE_PATH_ROOT` overrides it with
    `<root>/data`. The first-party
    [session-management guide](https://goose-docs.ai/docs/guides/sessions/session-management/)
    and an isolated observed schema-version-15 database were also checked
    2026-08-03.

- **Usage and cost:** `usage_ledger` rows provide model, input, output,
  cache-read, cache-write, compaction, cost, and cost-source data without a
  stable message ordinal. Agentsview emits them as `goose-request`
  request-scoped usage events so aggregate reporting reads the ledger token
  columns without attaching rows to arbitrary messages, and preserves reported
  or estimated costs. Older schemas without the ledger fall back to the
  session's accumulated counters and cost.

- **Input includes cache:**
  [token_usage.rs](https://github.com/aaif-goose/goose/blob/5ab0e6df34e69444f6f2016de40717a9f54bf816/crates/goose-provider-types/src/conversation/token_usage.rs#L66-L73)
  defines `input_tokens` as the total input including cache reads and
  writes. Agentsview subtracts both.

- **Agentsview:** `internal/parser/goose/goose.go` and
  `internal/parser/goose/goose_provider.go`; the provider uses per-session
  content fingerprints and bounded SQLite row cursors for watcher events,
  while a periodic full reconciliation covers metadata-only edits and row
  deletes. Rechecked 2026-09-10: the pinned session manager enables WAL, and a
  SQLite backup retains its WAL header. Stable snapshots use `immutable=1` so
  the read-only materialized directory needs no WAL/SHM writes. Live reads
  retain `immutable=0`; isolated provider fixtures verify both paths.
  Reverified 2026-09-10 with `TestHostedSkillInferenceKeepsNamesLexical` that
  hosted tool parsing derives skill names from recorded paths without reading
  worker-local frontmatter; local parsing retains frontmatter lookup.

## Zed (`zed`)

- **Format:** `threads/threads.db`, whose thread payload is JSON or zstd-
  compressed JSON depending on generation.
- **Compatibility:** Agentsview accepts the legacy five-column `threads` table
  (`id`, `summary`, `updated_at`, `data_type`, and `data`). Modern lineage and
  metadata columns are optional; threads with a non-empty `parent_id` are
  archived and linked to `zed:<parent_id>` as `subagent` sessions (data
  version 297).
- **Evidence:** `source`.
- **Upstream:** Clone `https://github.com/zed-industries/zed.git` at
  `f14fea9bf3c93797d5161f7440ed418655bc6c57`; see
  [thread_store.rs](https://github.com/zed-industries/zed/blob/f14fea9bf3c93797d5161f7440ed418655bc6c57/crates/agent/src/thread_store.rs)
  and
  [thread.rs](https://github.com/zed-industries/zed/blob/f14fea9bf3c93797d5161f7440ed418655bc6c57/crates/agent/src/thread.rs).
- **User mentions:** Zed stores the label fields in the tagged `Mention.uri`
  object and the attached context in `Mention.content`. Keep the label inline
  with surrounding text and omit the context. See
  [MentionUri::name](https://github.com/zed-industries/zed/blob/f8d55a03a6e2e625a8e26b69aee45035e07a6e0f/crates/acp_thread/src/mention.rs).
- **Usage and cost:** Thread metadata can persist aggregate input and output
  token usage with model identity. It does not provide per-message cache or
  reasoning splits in the consumed shape. Agentsview emits one aggregate usage
  event and catalog-prices it.
- **Agentsview:** `internal/parser/zed/zed.go`,
  `internal/parser/zed/zed_helpers.go`, and
  `internal/parser/zed/zed_provider.go`.

## Antigravity IDE (`antigravity`)

- **Format:** Per-session SQLite databases, optionally supplemented by
  trajectory JSON sidecars, plus the agent brain's plaintext
  `brain/<uuid>/.system_generated/logs/transcript.jsonl`, which is the session
  itself for a conversation with no database.

- **Evidence:** `no-public-source`.

- **Upstream:** Google's first-party Antigravity product and documentation
  surfaces and public repositories were searched 2026-07-19; no application
  database schema or protobuf definition for `gen_metadata` was published. For
  an independent implementation that queries Antigravity's local
  language-server RPC and documents the protobuf-derived token fields, clone
  `https://github.com/getagentseal/codeburn.git` at
  `3472885629c41725b40c19c0780ecce148b067bf` and inspect its
  [Antigravity format notes](https://github.com/getagentseal/codeburn/blob/3472885629c41725b40c19c0780ecce148b067bf/docs/providers/antigravity.md)
  and
  [parser](https://github.com/getagentseal/codeburn/blob/3472885629c41725b40c19c0780ecce148b067bf/src/providers/antigravity.ts).

- **Orca homes (checked 2026-12-21):** Orca 1.4.214 resolves its
  [desktop profile](https://github.com/stablyai/orca/blob/8db3827bb1cecb9d7a25855cbc0dcc1181b142a0/src/cli/runtime/profile/metadata.ts#L72-L102)
  and
  [headless profile](https://github.com/stablyai/orca/blob/8db3827bb1cecb9d7a25855cbc0dcc1181b142a0/src/main/orcad/host-runtime/orcad-app-paths.ts#L17-L24)
  separately. Its
  [session store](https://github.com/stablyai/orca/blob/8db3827bb1cecb9d7a25855cbc0dcc1181b142a0/src/main/antigravity/antigravity-session-store.ts#L129-L144)
  runs `agy acp` with a per-chat `--app-data-dir` under
  [`agy-sessions`](https://github.com/stablyai/orca/blob/8db3827bb1cecb9d7a25855cbc0dcc1181b142a0/src/main/antigravity/agy-stranded-login.ts#L239-L240).
  Its
  [history scanner](https://github.com/stablyai/orca/blob/8db3827bb1cecb9d7a25855cbc0dcc1181b142a0/src/main/ai-vault/discovery/ai-vault-scan-roots.ts#L96-L98)
  includes the
  [shared ACP home](https://github.com/stablyai/orca/blob/8db3827bb1cecb9d7a25855cbc0dcc1181b142a0/src/main/antigravity/antigravity-chat-home.ts)
  and the
  [Windows cross-drive fallback](https://github.com/stablyai/orca/blob/8db3827bb1cecb9d7a25855cbc0dcc1181b142a0/src/main/antigravity/antigravity-session-slot-lookup.ts#L72-L89).
  AgentsView uses the Antigravity IDE provider for these homes, matching the
  [reported imports](https://github.com/kenn-io/agentsview/issues/4032) and
  preserving their session IDs. Orca's source establishes the directory layout
  only.

- **Usage and cost:** Decoded generation metadata or sidecars provide uncached
  input, output (including thinking), cache-read, and model data. There is no
  separate reliable reasoning counter or reported USD cost; Agentsview
  catalog-prices tokens. Decode failures are surfaced explicitly.

- **Step schema (checked 2026-12-01):** `steps.step_payload` is a
  `gemini_coder.Step` (`third_party/gemini_coder/proto/trajectory.proto`). Its
  serialized descriptors, with those of the 40 files it imports, are embedded
  in the Antigravity CLI 1.5.15 Linux amd64 binary (SHA-256
  `7b004d26c3fdea25a7c9d456de4bfaccef4be1e4cc7fd6db628859c5c941fa2d`).
  Protobuf-go keeps each file's raw descriptor as a byte slice whose length
  sits beside its address in the initializer, so each file can be extracted
  exactly and loaded into a descriptor pool. Every one of 26,314 steps in 185
  local conversations decoded against it, with the type and status matching
  the `step_type` and `status` columns. Field 1 is the `CortexStepType`, 4 the
  status, and 5 `CortexStepMetadata` (`created_at` 1, `tool_call` 4). The
  `step` oneof holds the body: `user_input` 19 (`items` 3 → `text` 1,
  `user_response` 2), `planner_response` 20 (`response` 1, `thinking` 3,
  `tool_calls` 7 as `ChatToolCall` with `id` 1, `name` 2, `arguments_json` 3),
  `error_message` 24 (`error` 3 → `user_error_message` 1), `checkpoint` 30
  (`captured_user_requests` 30 → `text` 1, `session_summary` 5, a compaction
  summary), `system_message` 114 (`message` 1), and `generic` 140 (`result` 2
  → `result` 1, the tool's output). A slash command in a prompt is an `items`
  entry of its own (`item` 2 → `slash_command` 27 → `info` 1 → `name` 1) and
  is written as `/name`. A step that ran a call repeats that call in
  `metadata.tool_call`. None of the 35 error-message steps in these
  conversations carries a tool call. Agentsview reads the fields by number.

- **Cleared steps (rechecked 2026-12-02):** Antigravity clears old steps'
  content from the database (status `CLEARED`) while the brain transcript
  keeps it. In one local conversation it cleared the output of 531 tool steps,
  the thinking of 122 planner steps, the planners' `tool_calls`, and the body
  of 38 system messages. Prompts and planner replies stayed. Each lost call
  returns to the latest planner in its turn from the tool step's
  `metadata.tool_call`. The brain transcript line with the same `step_index`
  supplies missing output, thinking, or system text. Across 185 local
  conversations this restores 532 calls and fills 561 tool outputs, leaving 35
  cancelled commands with no output anywhere. Older builds' typed tool steps
  also take missing output from the brain transcript when the database
  identifies the call. Data version 199 reparses `antigravity` and
  `antigravity-cli` sources in place.

- **Agentsview:** `internal/parser/antigravity/antigravity.go`,
  `internal/parser/protobuf_fields.go`,
  `internal/parser/antigravity/antigravity_brain_transcript.go`, and
  `internal/parser/antigravity/antigravity_provider.go`. The database decode,
  with brain transcript fills, is the transcript whenever the database decodes
  on its own. When the database yields nothing, the IDE uses a trajectory
  sidecar that covers every database step, or falls back to the brain
  transcript. If a brain transcript cannot be read, the parse fails only when
  it needs that fallback.
  [agentsview#3135](https://github.com/kenn-io/agentsview/issues/3135) reports
  `USER_INPUT` field 19 → 3 → 1 as typed text and 19 → 3 → 2 → 27 → 1 → 2 as
  the skill expansion; the schema names these `items[].text` and a scope item,
  and the parser takes the first text item with any slash commands before it.
  In the 133 local prompts with two text items, the second was always T3
  Code's `<runtime_info>` wrapper. The brain transcript needs no protobuf
  decoding: it is line-delimited JSON with named fields, verified 2026-09-26
  against transcripts two Antigravity builds wrote, and it is read as
  untrusted structured input. Rechecked 2026-09-29 with synthetic transcripts
  through the parser and SQLite sync: read failures preserve archived
  messages, and database creation/removal keeps one conversation ID and
  selects the surviving source. Copies with the same conversation UUID across
  configured roots share that ID. An unreadable database still reports an
  error instead of replacing archived content with a potentially incomplete
  transcript.

- **Title evidence:**
  [antigravity-cli#1042](https://github.com/google-antigravity/antigravity-cli/issues/1042)
  records `conversation_summaries.db` under `~/.gemini/antigravity/` and
  `~/.gemini/antigravity-ide/`. The
  [contributor confirmed Antigravity 2.22.0 on macOS](https://github.com/kenn-io/agentsview/pull/2190#issuecomment-6120251760)
  uses `~/.gemini/antigravity/conversation_summaries.db` with
  `conversation_summaries(conversation_id PRIMARY KEY, title, ...)` in the
  desktop app. The IDE root is read the same way but remains unconfirmed;
  `antigravity-cli` shares the same title store table and reconciliation path
  (reverified 2026-12-03 against local `antigravity-acp` profiles under
  `~/.t3/userdata/providers/antigravity/<hash>/antigravity-acp`, where
  `conversation_summaries.title` holds generated conversation titles, and
  standalone `~/.gemini/antigravity-cli/conversation_summaries.db`, where
  `title` was empty `""`). When `conversation_summaries.title` is NULL, empty
  `""`, or has no row, AgentsView falls back to
  `<root>/annotations/<uuid>.pbtxt` (`title:"..."`; reverified 2026-12-04: all
  1,333 local `antigravity-cli` and `antigravity-acp` annotation files have a
  `title:"..."` line). IDE annotation titles are read the same way but remain
  unconfirmed. Parsing copies the resolved title, and each sync pass copies
  changed titles onto stored sessions, including those whose transcript is
  gone. CLI titles stay out of the transcript fingerprint. For IDE sessions
  backed by `conversations/<uuid>.db`, the annotation file is a fingerprint
  companion (it also carries `last_user_view_time`), so an annotation change
  reparses the session; for brain-only IDE sessions it updates only the title.
  An unreadable store keeps the stored title. A blank summary title clears it
  only when the annotations directory can be listed and holds no title for the
  conversation; an unreadable annotation file or directory keeps the stored
  title of each affected conversation. Rechecked 2026-10-13 with synthetic
  stores: missing tables or columns preserve archived titles; 17 roots retain
  applied title states; checkpointed renames with matching markers refresh on
  main-file or framed-WAL events, full sync, or after five minutes.
  Reader-created frameless WAL events cause no reread; watcher failures retry
  only the affected title stores. HTTP snapshots ignore frameless WAL
  timestamps; unrelated-provider deltas reuse applied mirror title states
  without reading stores or querying their archived sessions. Title renames
  respect the archived session's working-directory filter during sync and
  rebuilds, rechecked with synthetic stores on 2026-10-13.

- **Workspace and parent evidence (checked 2026-10-26):** The summary store also
  records each conversation's `workspace_uris`, a JSON array of folder URIs,
  and `parent_conversation_id`, the conversation that started a sub-agent
  conversation. Verified against conversations Antigravity CLI 1.4.7 wrote on
  Linux, whose store has the same `conversation_summaries` table: every row
  held `["file:///<folder>"]`, and a `research` sub-agent the main
  conversation invoked wrote its own `conversations/<uuid>.db` and a row
  naming the main conversation, with `nesting_depth` 1. Top-level rows hold
  `''`. The Antigravity app and IDE read the same table for titles, but their
  values for these columns remain unconfirmed.

- **Workspace and parent handling:** Agentsview takes the first `file:` URI as
  the session CWD and derives the project from it. Windows drive URIs become
  backslash paths, and a URI with a host becomes a UNC path. A non-`file:`
  URI, such as a remote development folder, leaves CWD empty; a remote root
  keeps the folder only as a project hint, as for the CLI. A parent that is a
  conversation UUID other than the conversation itself links the session as a
  sub-agent. A missing row or column changes nothing.

- **Keeping archived sessions current:** Both values are part of each source's
  fingerprint, and both providers require the fingerprint hash for freshness,
  so a full sync reparses exactly the conversations whose store values
  changed. A store write is not routed on its own: the change arrives with the
  conversation's next file change or the next full sync, such as the periodic
  sync. Data version 168 reparses existing `antigravity` and `antigravity-cli`
  sources once in place, which also reaches remote mirrors that are otherwise
  unchanged. Remote archives snapshot both providers' stores, so a checkpoint
  during transfer cannot mix versions.

- **Unreadable store:** The handling is eventually consistent, and an unreadable
  store never blocks a transcript. A failed read stands for 15 seconds, so one
  sync pass does not wait on a locked store once per conversation, and the
  next pass reads again. While the store cannot be read, each source keeps its
  stored working directory, and a reparse in that window can drop a parent or
  a store-derived project. Each source hash ends with a digest of the
  conversation's summary values. A parse that read different values than its
  fingerprint, because the store became unreadable, disappeared, or changed in
  between, leaves its source hash unset, so the next sync reparses it. Once
  the store reads again, the digest changes back and the dropped values
  return.

- **Change detection (checked 2026-10-20):** Parsing opens conversation
  databases and the title store read-only, which rewrites their `-shm` WAL
  index. Those `-shm` events, including removals, are non-data, matching the
  CLI rule below. Without this, an HTTP remote re-imported every session after
  the collector read its own mirror. Main-database and WAL changes still
  resolve to their conversation or title refresh.

- **Read paths (checked 2026-12-23):** The `antigravity-cli` entry records the
  evidence for path keys and quoted paths. No IDE-written transcript was
  checked for either; the IDE shares the decoder.

## Antigravity CLI (`antigravity-cli`)

- **Hosted raw capture:** Capture `conversations/*.db`, `conversations/*.pb`,
  and `implicit/*.pb` with their parser companions, without a decryption key.
  Each capture carries `history.jsonl`, `cache/last_conversations.json`,
  `conversation_summaries.db`, and `conversation_summaries.db-wal` whole. A
  damaged conversation database is logged and skipped. The hosted parser child
  runs without `ANTIGRAVITY_KEY`, so it never adds the decrypted `.pb`
  preview; an `implicit/*.pb` source with no other content yields no session.

- **Format:** Newer per-session SQLite databases or older encrypted protobuf
  files, with trajectory/history/brain sidecars when present.

- **Evidence:** `no-public-source`.

- **Upstream:** Google's Antigravity product documentation and public
  repositories were searched 2026-07-19; no CLI persistence source, encryption
  specification, or authoritative protobuf schema was found. The independent
  CodeBurn evidence pinned in the `antigravity` entry also covers CLI
  discovery, live RPC metadata, and the shorter capture window, but not the
  encrypted producer format. Reverified 2026-09-02 against Google's official
  [Antigravity CLI 1.1.24 macOS ARM64 release](https://github.com/google-antigravity/antigravity-cli/releases/tag/1.1.24),
  asset SHA-256
  `189af288ed9527f567ab3a53b35a6da2fc0c3812c6245f266c75a2a3604bdec3`. Its Go
  binary embeds `FileDescriptorProto` records for
  `third_party/jetski/cortex_pb/cortex.proto` and
  `third_party/jetski/codeium_common_pb/codeium_common.proto`. These compiled
  descriptors name the fields consumed below, but the persistence writer
  remains closed source, so the evidence class remains `no-public-source`.

- **Usage and cost:** SQLite `gen_metadata` and trajectory sidecars can carry
  input, output, thinking-output, cache-read, and model fields; output already
  includes thinking. In CLI 1.1.5 SQLite,
  `CortexStepGeneratorMetadata.step_indices` (field 2) contains packed step
  indices and `ChatModelMetadata.response_model` (field 19) can contain the
  base model slug, and in CLI 1.1.24 can contain an experimental serving
  variant such as `gemini-3.7-flash-exp-b`. The matching
  `ExecutorMetadata.last_step_idx` range carries the effort-qualified model at
  `cascade_config.planner_config.model_name` (fields 10, 1, and 28).
  Reverified 2026-11-23 against local Antigravity CLI conversation databases:
  `ChatModelMetadata.model_display_name` (field 21) records human display
  labels with parenthesized reasoning levels such as `Gemini 4 Neon (High)`,
  `Gemini 4 Neon (Low)`, and `Gemini 3.5 Flash (High)`, while `response_model`
  (field 19) records `gemini-4-neon` for Gemini 4 Neon and internal serving
  aliases (`gemini-3-flash-a`, `gemini-default`) for Gemini 3.5 Flash.
  Agentsview normalizes display labels and effort-qualified slugs into a base
  model slug (`gemini-4-neon`, `gemini-3.5-flash`, `gemini-3.7-flash`) and
  stores the reasoning level (`high`, `low`, `medium`, `minimal`, `xhigh`,
  `max`, `thinking`) in `messages.reasoning_effort`. Reverified 2026-12-19
  against local Antigravity CLI 1.5.31 and 1.6.1 conversation databases:
  `model_display_name` dropped the `4` from Gemini 4 labels
  (`Gemini Neon (High)`, `Gemini Carbon (Medium)`, `Gemini Hydrogen (High)`)
  while `response_model` continues to record the versioned slug
  (`gemini-4-neon`, `gemini-4-carbon`, `gemini-4-hydrogen`), and
  `Gemini Helium (High)` records `gemini-helium`. When `response_model`
  inserts one numeric generation token after the family prefix of a
  versionless display slug, Agentsview adopts `response_model` so multi-day
  sessions do not split across versionless and versioned slugs. Data version
  235 reparses existing `antigravity` and `antigravity-cli` sources in place.
  Observed serving canary suffixes (such as `-exp-b`) still normalize against
  the covering executor model while preserving distinct product models ending
  in generic `-exp` (such as `gemini-2.0-flash-exp`). Data version 186
  reparses existing `antigravity` and `antigravity-cli` sources in place.
  Agentsview avoids double counting and catalog-prices usage. No provider USD
  cost is consumed.

- **Prompt envelope (checked 2026-11-01):** The brain transcript reported in
  [agentsview#2548](https://github.com/kenn-io/agentsview/issues/2548) wraps
  CLI prompts in `<USER_REQUEST>` alongside injected `<ADDITIONAL_METADATA>`
  and `<USER_SETTINGS_CHANGE>` blocks. CLI-owned cleanup recognizes a complete
  leading request with an `<ADDITIONAL_METADATA>` tail and optional complete
  `<USER_SETTINGS_CHANGE>`. It removes these blocks from producer user
  messages and derived titles before history matching. Fixtures cover selected
  brain, SQLite, and sidecar messages; sidecar fixtures establish consumer
  behavior, rather than an observed producer emission. Raw history, system
  rows, literal tags, incomplete envelopes, and empty requests retain their
  text. Evidence remains `no-public-source`. Ordinary sync repairs existing
  CLI messages and titles in place, even when source files are unchanged.

- **T3 Code request envelope (checked 2026-12-27):** Through 0.1.18,
  [`t3AcpPromptWithInstructions`](https://github.com/pingdotgg/t3code/blob/54edf6af83e72fefa86c2977afdd762b9075101c/packages/provider-core/src/server/orchestrationInstructions.ts)
  sends `<t3_code_instructions>`, then the prompt in `<user_request>`. Since
  [69307b0](https://github.com/pingdotgg/t3code/commit/69307b065cd78530e48f894d11c2c8946fda8196)
  (2026-12-26, after 0.1.18), the request comes first. Antigravity can wrap
  both in `<USER_REQUEST>`. For a message that opens with either order,
  Agentsview derives `first_message` from the request, which can itself quote
  `</user_request>`, and drops an opening T3 Code sender note
  (`[T3 Code: ... not the user.]`); message text is unchanged. Blank requests,
  missing tags, tags after other text, and envelopes followed by anything but
  another tag keep the name taken from the whole message. Sessions that open
  with either order ignore a saved title containing `T3 Code`, so the name is
  an AgentsView rename, else a clean `conversation_summaries.title`, else a
  clean annotation title, else the request. Data version 287 reparses existing
  `antigravity` and `antigravity-cli` sources in place; listed sessions whose
  source files are gone keep their old names.

- **Headless no-tool-call nudge (checked 2026-12-05):** Antigravity CLI 1.5.22
  reported in
  [agentsview#3625](https://github.com/kenn-io/agentsview/issues/3625) injects
  a fixed `step_type` 14 user step (`You did not call any tools. ...`) when a
  headless model turn answers without calling a tool. Agentsview marks a
  normalized match as a system row with no visible dialogue unless it matches
  a `history.jsonl` entry for the conversation (by `conversationId`, or for
  untagged CLI 1.4.7 rows by text, workspace, and 60-second timestamp
  proximity), so injected nudges do not raise `user_message_count` or bypass
  automated-session classification. Evidence remains `no-public-source`. Data
  version 214 reparses existing `antigravity-cli` sources in place.

- **Agentsview:** `internal/parser/antigravity/antigravity_cli.go`,
  `internal/parser/antigravity/antigravity_crypto.go`,
  `internal/parser/antigravity/antigravity_brain_transcript.go`, and
  `internal/parser/antigravity/antigravity_cli_provider.go`. Plaintext brain
  transcripts at `brain/<uuid>/.system_generated/logs/transcript.jsonl` stand
  in for the SQLite decode only when that decode yields no transcript, as
  described under the `antigravity` step schema. The brain transcript is then
  used only when every SQLite step has a transcript line at the same
  `step_index`, and every decoded, user, or planner step's line has content;
  otherwise it is a partial fallback, and `history.jsonl` prompts it lacks are
  added back. Generation metadata moves only onto the model's own transcript
  entries. Checkpointed WAL databases on read-only mounts without `.db-shm` or
  framed `-wal` sidecars fall back to `immutable=1`. An unreadable database
  fails the parse and keeps the archived session unless a trajectory sidecar
  supplies the transcript. The CLI `history.jsonl` `workspace` value and the
  current CLI's `cache/last_conversations.json` workspace-to-conversation
  mapping are authoritative session CWD sources when the workspace is an
  absolute path. Agentsview prefers the first valid current-cache folder for
  an exact conversation ID. The cache keeps only each folder's latest
  conversation, and CLI 1.4.7 `history.jsonl` rows carry no `conversationId`
  (checked 2026-10-26), so conversations neither maps take their folder from
  the root's `conversation_summaries.db`, as described in the `antigravity`
  entry. Its `parent_conversation_id` links a sub-agent conversation when the
  reader sidecar names no `parentCascadeId`. Agentsview retains the strict
  prompt/time fallback for older untagged history rows, and leaves CWD empty
  when the value is missing or relative. The exact absolute workspace remains
  the CWD. The project label is derived from the path text without probing the
  recorded folder when filesystem discovery is disabled.

- **Brain transcript tool outputs (checked 2026-12-01):** Antigravity CLI 1.5.15
  brain transcripts written under T3 Code ACP profiles and
  `~/.gemini/antigravity-cli/` log each tool call's output as its own
  `source: "MODEL"` step with type `GENERIC` and no `tool_calls`. The content
  starts with `Created At:` and `Completed At:` lines. A planner step that
  makes N calls is followed by N such steps. Across 185 local transcripts,
  every output followed its planner step in call order. The transcript names
  no call IDs, but the conversation database does.
  `CortexStepPlannerResponse.tool_calls` (planner payload field 20, field 7)
  carries each `ChatToolCall.id`, and the `CORTEX_STEP_TYPE_GENERIC` (132)
  step that ran the call repeats it in `CortexStepMetadata.tool_call` (payload
  field 5, field 4). The nested names come from the descriptors embedded in
  the 1.5.15 binary. The top-level field numbers 5 and 20 match T3 Code's
  Antigravity reader. Agentsview stores each output as the result of the call
  the database names, falls back to call order when no database is readable,
  and strips leading `Created At:`/`Completed At:` lines whose value is a
  timestamp. The transcript leaves out `CORTEX_STEP_TYPE_ERROR_MESSAGE` (17)
  steps, such as quota errors, and names no call IDs, so with a database it
  supplies only the content of cleared steps, as described under the
  `antigravity` entry.

- **Change detection (checked 2026-10-20):** SQLite's
  [WAL-index format](https://sqlite.org/walformat.html#the_wal_index_or_shm_file)
  describes `-shm` as a transient index rather than database content.
  Conversation `-shm` events, including removals, are non-data, so they never
  select a session or trigger a provider-wide rescan during remote imports.
  Main-database and WAL changes still resolve to their conversation. These are
  import-routing rules; the closed producer format and its evidence
  classification are unchanged.

- **Shared files (checked 2026-12-31):** All conversations in a root share
  `history.jsonl` and `cache/last_conversations.json`. As reported in
  [agentsview#5135](https://github.com/kenn-io/agentsview/issues/5135), CLI
  1.6.3 adds a history row for a prompt, and writes rows without a
  `conversationId` for some slash commands and as an extra copy of a first
  prompt. Local history files also hold untagged `slash_command` rows. A
  conversation's hash covers its own files, its workspace, its own history
  rows, and untagged rows that repeat the runner nudge. A conversation with no
  recorded workspace also hashes the other untagged rows, because one of them
  can supply its project. A change to a shared file reparses only the
  conversations whose hash changed.

- **Tool paths (checked 2026-12-08):** Local Antigravity CLI tool calls record
  file and directory paths in structured JSON arguments (`Path` on
  `read_file`, `edit_file`, and `write_file`; `TargetFile` on `write_to_file`,
  `replace_file_content`, and `multi_replace_file_content`; `AbsolutePath` /
  `AbsolutePathURI` on `view_file`; `DirectoryPath` / `DirectoryPathURI` on
  `list_dir`; `SearchPath` / `SearchPathURI` on `grep_search`; and `Cwd` when
  a working directory is specified). In plaintext brain transcripts
  (`transcript.jsonl`), Antigravity JSON-encodes each path argument value.
  AgentsView decodes it once to recover the path. Reporting sync extracts
  these structured paths for repository touch observation. Data version 213
  reparses Antigravity CLI sources in place.

- **Quoted paths (checked 2026-12-23):** Brain `transcript.jsonl` files encode
  each path as a JSON string inside a string, such as `"Path": "\"/w/a.go\""`.
  In local transcripts dated 2026-12-02 through 2026-12-21, every `Path` on
  `read_file` (28,131 calls), `write_file` (8,974), and `edit_file` (2,880) is
  quoted this way. The sibling `transcript_full.jsonl` files hold the same
  calls unquoted, and so do the `arguments_json` values sampled from the
  conversation databases. Agentsview removes the extra quoting from read paths
  only for `antigravity` and `antigravity-cli`. These files have no
  `view_file` calls, so no quoted `AbsolutePath` or `AbsolutePathURI` was
  observed, and neither was a `file://` URI. Agentsview handles those by
  inference from `Path`.

- **Meta-harness ACP isolation (checked 2026-11-23):** Verified on Linux and
  macOS against T3 Code 0.1.11 launching `agy acp` (`cli-1.5.13`) with
  `--gemini-dir <stateDir>/providers/antigravity/<sha256(instanceId)>` and
  `--app-data-dir antigravity-acp`, where `<stateDir>` is
  `$T3CODE_HOME/userdata` (default `~/.t3/userdata`). Each isolated
  `antigravity-acp/` directory uses the same SQLite schema (`1.0.7-1.0.10`),
  `conversations/<uuid>.db`, `implicit/<uuid>.pb`,
  `brain/<uuid>/.system_generated/logs/transcript.jsonl`, and
  `conversation_summaries.db` (`app_data_dir = 'antigravity-acp'`, populated
  `workspace_uris` and `title`), without `history.jsonl` or
  `cache/last_conversations.json`. Agentsview includes
  `$T3CODE_HOME/userdata/providers/antigravity` (default
  `~/.t3/userdata/providers/antigravity`) as a default container root for
  `antigravity-cli`, expands per-instance roots dynamically across both T3
  Code and user-configured meta-harness containers
  (`internal/config/meta_harnesses.go`,
  `internal/parser/sourceset/instance_container.go`, and
  `internal/parser/antigravity/antigravity_cli_provider.go`), and imports
  titles into `session_name` on parse and native-title reconciliation
  (excluding `implicit/` sessions) with precedence
  `conversation_summaries.title`, then `annotations/<uuid>.pbtxt`. Evidence
  remains `no-public-source`.

- **T3 Code delegation links (checked 2026-12-10):** Verified against T3 Code
  0.1.14 and a local `~/.t3/userdata/statev2.sqlite`. Its delegate tool writes
  `orchestration_v2_projection_subagents` rows (`origin = 'app_owned'`,
  `run_id`, `child_thread_id`, `started_at`), whose run and thread resolve
  through `orchestration_v2_projection_runs` and
  `orchestration_v2_projection_provider_threads.payload_json`
  (`nativeThreadRef.driver` and `nativeId`). Observed drivers on disk are
  `claudeAgent`, `codex`, and `antigravity`. The 0.1.14 binary also names
  `kiro`, `cursor`, `grok`, `muse`, `opencode`, `pi`, `acpRegistry`,
  `openaiCompatible`, `fx`, and `remote` drivers; `parser.T3SessionID` maps
  every driver that has an AgentsView agent and leaves `acpRegistry`,
  `openaiCompatible`, `fx`, and `remote` runs top-level. The native ID shape
  of the `kiro`, `cursor`, `grok`, `muse`, `opencode`, and `pi` drivers is
  unverified against recorded data. Evidence remains `no-public-source`.

- **T3 Code prompt screenshots (checked 2026-12-17):** The server's
  `attachmentPrompt.ts` emits `[Attached image "name" is saved at: PATH]` for
  prompt images. Its message projection stores attachment IDs in
  `orchestration_v2_projection_messages.payload_json` under `attachments`;
  files are named for those IDs in the `userdata/attachments` directory. Local
  Claude, Codex, and Antigravity CLI sessions capture matching files only when
  the thread belongs to that session. Missing, oversized, non-image, and
  symlinked files remain as text. Images already in the prompt suppress
  matching path lines when there are enough images for all matching lines.

- **T3 Code thread lookup (checked 2026-12-10):** Verified against T3 Code
  0.1.13 and a local `userdata/statev2.sqlite` (11,337 provider-thread rows).
  `orchestration_v2_projection_provider_threads` holds one row per run, with
  `thread_id` (stored verbatim, including literal `%3A` in delegated-task IDs
  such as `thread:delegated-task:command%3Amcp%3A...`), a nullable
  `last_run_ordinal`, and `payload_json` whose `nativeThreadRef.nativeId` is
  the agent's own session ID. T3 also queues a placeholder row for a resumed
  thread's next run (`isQueuedProviderThreadPlaceholder` in T3's
  `packages/contracts/src/orchestrationV2.ts`: status `not_loaded`, null
  `firstRunOrdinal`, null `nativeThreadRef`, null `providerSessionId`); it has
  a NULL ordinal and no native ID and sits beside the real runs. The local
  database shows a different NULL-ordinal state: 2,485 rows (all codex) each
  hold a native ID and sit alone in their thread, and no row lacks a native
  ID. The lookup reads both, so a lone NULL-ordinal row resolves to its native
  ID, and the placeholder-beside-runs case is taken from the producer source.
  T3's client builds thread links as
  `/threads/<encodeURIComponent(environmentId)>/<encodeURIComponent(threadId)>`
  and decodes the thread segment once, so a delegated-task link carries
  `%253A`. `internal/t3code/threads.go` unescapes the segment once and reads
  the row with the highest ordinal (NULL last), live and read-only. Evidence
  remains `no-public-source`.

## iFlow CLI (`iflow`)

- **Dialogue projection:** Reverified 2026-10-17 against the observed-format
  ingest fixture. Assistant thinking blocks populate `thinking_text`; text
  blocks supply dialogue. This adds no upstream format claim.

- **Format:** Claude-like JSONL with UUID/parent UUID links and streaming
  message records.

- **Evidence:** `no-public-source`.

- **Upstream:** The public
  [iFlow CLI repository](https://github.com/iflow-ai/iflow-cli) at
  `4642808afbc6580ac117d930f6c64ac0d84955c7` and its first-party documentation
  were checked 2026-07-19. The repository publishes documentation and release
  material but no usable session persistence implementation or schema. As
  independent compatible-format evidence, clone
  `https://github.com/chenhg5/tape.git` at
  `c40d46d16a32295da63221629293a000b0675df2` and inspect its pinned
  [iFlow source adapter](https://github.com/chenhg5/tape/blob/c40d46d16a32295da63221629293a000b0675df2/internal/source/iflow/iflow.go),
  which records discovery paths and delegates the observed wire shape to its
  Gemini-family parser.

- **Usage and cost:** Although records may resemble Claude streaming events,
  Agentsview does not expose token, cache, reasoning, credit, or USD
  accounting for iFlow.

- **Agentsview:** `internal/parser/iflow/iflow.go` and
  `internal/parser/iflow/iflow_provider.go`; field interpretation is based on
  observed files rather than upstream authority.

- **Read paths (checked 2026-12-23):** All 10 `read_file` calls in the fixture
  `internal/parser/testdata/iflow/session-5de701fc-7454-4858-a249-95cac4fd3b51.jsonl`
  keep the path in `absolute_path`. The fixture came with the iFlow parser
  in [#73](https://github.com/kenn-io/agentsview/pull/73). No producer source
  for the key was found.

## ICodeMate (`icodemate`)

- **Format:** Two storage families under one agent, matched by on-disk layout:
  the VSCode-extension OpenCode-compatible SQLite or legacy
  session/message/part storage, and the terminal CLI Claude-format projects
  JSONL (`<projectsRoot>/<project>/<session>.jsonl`).

- **Evidence:** `no-public-source`.

- **Upstream:** ICodeMate's first-party product pages, documentation, and public
  GitHub repository search were checked 2026-07-19 without finding producer
  source or an authoritative disk schema. The OpenCode source pinned in the
  `opencode` entry is compatible-family evidence for the VSCode path only; the
  terminal CLI path's Claude-format transcript schema (type/user/assistant
  records carrying uuid, parentUuid, sessionId, cwd, gitBranch, timestamp, and
  message.usage token fields) is compatible-family evidence from the `claude`
  entry.

- **Usage and cost:** Compatible messages can persist input, output, cache-read,
  cache-write, and model identity. Agentsview catalog-prices these values. On
  the VSCode OpenCode path, a `step-finish` part `cost` is kept as a recorded
  cost through the shared OpenCode parser, which prices a message only when
  the catalog has no rate. No iCodeMate store with step costs was inspected.
  Without producer source, the `opencode` entry's reasoning rule applies by
  inference: a v1 record adds reasoning to output only when its own
  `tokens.total` shows output excludes it, and a v2 projection always adds it.

- **Agentsview:** `internal/parser/opencode/icodemate.go` delegates to
  `internal/parser/opencode/opencode.go` for the VSCode OpenCode path;
  `internal/parser/icodemate/icodemate_cli.go` parses the Claude-format CLI
  projects transcripts, and `internal/parser/icodemate/icodemate_provider.go`
  fans the configured roots out to whichever layout each root owns.
  Product-specific divergence is a known limitation. Reverified 2026-08-22
  with controlled compatible-format fixtures: the CLI parser uses the Claude
  UUID/parent UUID graph, coalesces repeated assistant message snapshots by
  message ID, and resolves local and S3-materialized persisted tool-result
  sidecars before extracting content. Local sidecar writes map back to their
  owning transcript and participate in its content-based,
  extraction-root-independent freshness fingerprint. Remote imports resolve
  persisted paths against their extracted sidecars before parsing. CLI project
  attribution uses transcript cwd and branch metadata to resolve repository
  subdirectories and managed worktrees. Transcript identity is the filename
  session ID across configured roots, so duplicate or moved copies reconcile
  as one `icodemate:` session. Branch reconciliation follows that identity
  across prior and current source paths and archive rebuilds. S3 subagent
  refreshes retain archived parent provider and machine metadata instead of
  importing ICodeMate children as Claude. S3 discovery also preserves
  transcript-only size and mtime separately from composite sidecar freshness.
  A trailing partial local or S3 JSONL record stays incomplete and retryable
  without replacing archived branch content. Polling includes local and S3
  sidecar mtimes, shortened CLI transcripts replace archived messages, and
  duplicate ranking uses transcript metadata rather than sidecar volume.
  Complete CLI parses reconcile the transcript's current branch membership,
  and source freshness is recorded only after every emitted branch commits;
  unchanged S3 transcripts use that persisted all-branch state to skip object
  downloads.

- **PowerShell tool (checked 2026-12-23):** Whether the terminal CLI writes
  `PowerShell` calls is unverified: no source or recording was checked. It
  gets the `Bash` category through the shared Claude parser.

## WorkBuddy (`workbuddy`)

- **Format:** Session JSONL with provider-specific raw usage embedded under
  message provider data. Issue
  [#1860](https://github.com/kenn-io/agentsview/issues/1860) reports
  `ai-title` records with an `aiTitle` string. Agentsview selects the last
  nonblank value after trimming whitespace. Synthetic parser tests cover the
  reported shape and boundary values; they do not verify a producer.
- **Evidence:** `no-public-source`.
- **Upstream:** WorkBuddy's first-party product site, documentation, and public
  repositories were searched 2026-07-19; no authoritative persistence producer
  or versioned schema was found. Issue
  [#1860](https://github.com/kenn-io/agentsview/issues/1860) is reporter
  evidence for the `ai-title` shape, without producer-version evidence. For
  reproducible independent format and accounting evidence, clone
  `https://github.com/mm7894215/TokenTracker.git` at
  `eaf6048b07729f3ae1224def6011ea22f80cd035` and inspect its pinned
  [WorkBuddy reader](https://github.com/mm7894215/TokenTracker/blob/eaf6048b07729f3ae1224def6011ea22f80cd035/src/lib/rollout.js),
  which documents the recursive JSONL layout, raw usage variants, cache and
  reasoning normalization, model fallback, and newer `workbuddy.db` aggregate
  fallback. These are consumer observations, not Tencent authority.
- **Usage and cost:** Usage may contain input, output, cache, and reasoning
  counters. Upstream prompt totals include cache, so Agentsview subtracts
  cache to obtain uncached input and keeps reasoning separate. Monetary cost
  is catalog-derived.
- **Agentsview:** `internal/parser/workbuddy/workbuddy.go` and
  `internal/parser/workbuddy/workbuddy_provider.go`; counter semantics are
  implementation evidence.

## CodeBuddy (`codebuddy`)

- **Format:** One provider reads two storage families. CLI and IDE 5.x write
  Claude-layout CBC JSONL transcripts at
  `<home>/projects/<project>/<session>.jsonl`, with subagents at
  `<session>/subagents/agent-*.jsonl` and large tool outputs at
  `<session>/tool-results/`. Items are `message`, `reasoning`,
  `function_call`, and `function_call_result` linked by `parentId` (and
  `logicalParentId` across compaction), plus custom items (`custom-title`,
  `ai-title`, `topic`, `resend-fork-notice`, `model-usage`,
  `acp-terminal-state`). Optional `<home>/codebuddy.db` supplies local IDE
  `title`, `custom_title`, and `fork_source_id` metadata. IDE 4.x keeps a
  hierarchical session manifest (`index.json`) and individual message files
  (`messages/*.json`) under `CodeBuddyExtension/Data/history`, with workspace
  metadata in the parent `index.json`.
- **Evidence:** `no-public-source`.
- **Upstream:** Tencent publishes no authoritative persistence producer source
  or versioned schema (product site and public repositories searched
  2026-09-17). The 4.x layout was verified against local CodeBuddy IDE and
  CodeBuddyExtension session data under `CodeBuddyExtension/Data/history`. The
  5.x CBC JSONL layout, replay rules, and `codebuddy.db` catalog schema were
  documented from local CodeBuddy Code CLI 2.184.0 and CodeBuddy CN 1.122.1
  installations in PR #3435.
- **Usage and cost:** Monetary cost is catalog-derived for both families. For
  CLI and IDE 5.x, `providerData.rawUsage` takes precedence over normalized
  `providerData.usage`: `prompt_tokens` is inclusive input, cache-read and
  cache-write tokens are subtracted (floored at zero), and reasoning tokens
  are clamped to output tokens. Explicit zeros remain known while missing or
  negative counters do not, and responses carry a billing identity
  (`cb:<requestId>:<messageId>:<stepSeq>`) as `source_uuid`. For IDE 4.x,
  `lastStepInputTokens` is inclusive input minus `lastStepCachedInputTokens`
  (floored at zero), preserving `lastStepOutputTokens` and
  `statsSnapshot.thinkingTokens` separately.
- **Verification boundary:** CBC 5.x parsing, active replay, compaction,
  persisted tool-result sidecars, subagents, `codebuddy.db` metadata, and
  coexistence with 4.x manifests are covered by synthetic regression fixtures
  in `internal/parser/codebuddy/codebuddy_cbc_test.go` and
  `internal/sync/codebuddy_integration_test.go`. IDE 4.x behavior was
  reverified on 2026-09-17 with `internal/parser/codebuddy/codebuddy_test.go`
  and `internal/sync/codebuddy_integration_test.go` (composite fingerprints,
  equal-size/same-mtime rewrites, workspace metadata changes, empty/invalid
  manifests, deleted messages). Neither family has an upstream public schema;
  do not treat counter semantics as audited billing parity.
- **Agentsview:** `internal/parser/codebuddy/codebuddy_provider.go` composes the
  shared `claudeSourceSet` (5.x) with the legacy `codeBuddySourceSet` (4.x);
  `internal/parser/codebuddy/codebuddy_cbc.go` parses 5.x CBC transcripts and
  optional `codebuddy.db` metadata; `internal/parser/codebuddy/codebuddy.go`
  parses 4.x manifests. Counter semantics are implementation evidence.

## Zencoder (`zencoder`)

- **Format:** Per-session JSONL transcripts.
- **Evidence:** `no-public-source`.
- **Upstream:** The first-party
  [Zencoder documentation](https://docs.zencoder.ai/) and public repositories
  were searched 2026-07-19. Zencoder publishes an organization-level
  [Analytics API](https://docs.zencoder.ai/features/analytics-api), but it
  does not document the local JSONL transcript or its fields. No local
  transcript serializer or authoritative schema was found.
- **Usage and cost:** The consumed JSONL exposes no reliable token, cache,
  reasoning, credit, or monetary-cost fields to Agentsview.
- **Skills:** AgentsView records each named `type: "skill"` block in a user
  message as a direct use, in block order. The existing system row keeps the
  skill body.
- **Agentsview:** `internal/parser/zencoder/zencoder.go` and
  `internal/parser/zencoder/zencoder_provider.go`.
- **Archive projection (2026-09-04):** Rechecked the pre-version-100
  `internal/parser/zencoder/zencoder.go`: system blocks inside tool results
  became unmarked, system-flagged user rows. Transcript-only archive copies
  discard these legacy system-flagged rows, including indistinguishable
  notices; version-100 rows use the tool-result marker.

## gptme (`gptme`)

- **Format:** Conversation `conversation.jsonl` files containing typed message
  records and metadata.
- **Evidence:** `source`.
- **Upstream:** Clone `https://github.com/gptme/gptme.git` at
  `8f71713f3d1151b3141927aa014db62b9d756117`; see
  [conversations.py](https://github.com/gptme/gptme/blob/8f71713f3d1151b3141927aa014db62b9d756117/gptme/logmanager/conversations.py)
  and
  [message.py](https://github.com/gptme/gptme/blob/8f71713f3d1151b3141927aa014db62b9d756117/gptme/message.py).
- **Usage and cost:** Assistant metadata can persist input, output, cache-read,
  and cache-creation tokens with model data. Agentsview catalog-prices the
  normalized usage unless `metadata.cost_source` is `"provider"` and
  `metadata.cost` is a valid non-negative USD amount. In that case it imports
  an exact-cost usage event, retaining message token display fields but not a
  duplicate billable message token row. Reverified 2026-10-20 against gptme
  commit `54c3a29fc3d5089f211528e206b50d7ee3f775c8`:
  [`_record_usage`](https://github.com/gptme/gptme/blob/54c3a29fc3d5089f211528e206b50d7ee3f775c8/gptme/llm/llm_openai.py#L317-L398)
  writes this marker only for reported direct OpenRouter costs, including
  zero; estimates, BYOK fees and proxied routes do not receive the marker.
  Parser data version 141 reparses unchanged gptme sources in place to import
  these events without changing source or session identities. Reverified
  2026-10-20 at the pinned commit: assistant metadata stores the requested
  model ID, including any `@host` provider pin
  ([metadata](https://github.com/gptme/gptme/blob/8f71713f3d1151b3141927aa014db62b9d756117/gptme/llm/llm_openai.py#L357)).
  The suffix is a comma-separated OpenRouter host allowlist
  ([routing](https://github.com/gptme/gptme/blob/8f71713f3d1151b3141927aa014db62b9d756117/gptme/llm/llm_openai.py#L1579-L1588))
  that gptme removes before sending the model to the API. Agentsview strips
  it before pricing. Parser data version 140 reparses unchanged gptme sources
  in place without changing source or session identities.
- **Timestamps (2026-12-22):**
  [message.py](https://github.com/gptme/gptme/blob/e7a5e4edf97a7d7b92d08a24c7f81fcffe3a75b5/gptme/message.py)
  uses `datetime.now` and writes `isoformat()`. Version 262 reparses gptme
  logs in local time unless the timestamp includes an offset.
- **Tool output:** gptme writes tool output as `system` messages; its only roles
  are `system`, `user`, and `assistant`. Injected `system` messages can carry
  `pinned`, `hide`, or `ui_only`, each written only when true. Agentsview
  skips `system` messages with any of these flags and stores the rest as tool
  output, including notices gptme leaves unmarked. Verified 2026-12-22 against
  gptme commit `e7a5e4edf97a7d7b92d08a24c7f81fcffe3a75b5`:
  [roles](https://github.com/gptme/gptme/blob/e7a5e4edf97a7d7b92d08a24c7f81fcffe3a75b5/gptme/message.py#L563),
  the
  [flags](https://github.com/gptme/gptme/blob/e7a5e4edf97a7d7b92d08a24c7f81fcffe3a75b5/gptme/message.py#L658-L679),
  and
  [tool results](https://github.com/gptme/gptme/blob/e7a5e4edf97a7d7b92d08a24c7f81fcffe3a75b5/gptme/tools/base.py#L1043).
  Parser data version 242 reparses unchanged gptme sources in place to
  import this output without changing source or session identities.
- **Agentsview:** `internal/parser/gptme/gptme.go` and
  `internal/parser/gptme/gptme_provider.go`.

## Qoder (`qoder`)

- **Format:** Project JSONL transcripts, `-session.json` metadata, and related
  subagent artifacts.

- **Evidence:** `no-public-source`.

- **Upstream:** The first-party [Qoder documentation](https://docs.qoder.com/)
  and public repositories were searched 2026-07-19; no producer-side session
  serializer or authoritative local schema was found. The official scoped npm
  package currently names a GitHub repository that is not publicly clonable.
  For independent reproducible evidence, clone
  `https://github.com/chenhg5/tape.git` at
  `c40d46d16a32295da63221629293a000b0675df2` and inspect its pinned
  [Qoder source adapter](https://github.com/chenhg5/tape/blob/c40d46d16a32295da63221629293a000b0675df2/internal/source/qoder/qoder.go),
  which documents the transcript/metadata pair and shared Qwen `ChatRecord`
  shape. Agentsview issue
  [#1405](https://github.com/kenn-io/agentsview/issues/1405), checked
  2026-08-28, reports Qoder CLI CN 1.1.21 storing the same project-scoped JSONL
  family under `~/.qoder-cn/projects/<project-slug>/`, including
  `<session-id>.jsonl`. This is a user-reported local observation, not
  producer-side evidence, and does not establish storage behavior for all
  Qoder CN releases or platforms.

- **Title evidence:** Both macOS builds keep session titles in a `chat_sessions`
  table inside the app's Electron user-data database:
  `~/Library/Application Support/com.qoder.app.stable/main.sqlite` titles
  `~/.qoder/projects`, and `…com.qodercn.app.stable/main.sqlite` titles
  `~/.qoder-cn/projects`. `chat_sessions.session_id` is the transcript file's
  name without `.jsonl`. The table has more columns than Agentsview reads, and
  the two builds' column sets differ, so only `session_id` and `title` are
  selected. The database is read with ordinary read-only locking, like every
  other live app database. The installed-app schema and paths above are
  single-machine user-side observations, not producer-side evidence, and do
  not establish behavior for other Qoder releases. A root is bound to its
  database only by a canonical absolute home-anchored path. Each title lookup
  resolves the default-root symlinks to match the configured canonical root.
  Transcript membership is lexical under either the unresolved or resolved
  default root. No title store is confirmed for `~/.qoderwork/projects` or the
  three `SharedClientCache/cli/projects` roots. See the
  [usage guide](https://agentsview.io/docs/usage/#session-browser) for title
  precedence and sync behavior.

- **Title store on Linux and Windows:** The Linux package
  `https://download.qoder.com/qoder-app/releases/latest/Qoder-linux-amd64.deb`
  (version 0.4.9, inspected 2026-10-22 without running it) ships
  `resources/product.json` with `"dataDirectoryName": "com.qoder.app.stable"`.
  Its Electron bundle names `main.sqlite` and `chat_sessions` and resolves
  `appData` with `XDG_CONFIG_HOME`, `.config`, and `APPDATA`. A
  [Qoder forum report](https://forum.qoder.com/t/qoder/12133) for Qoder CN
  0.1.0 on Windows gives the data path as `%APPDATA%\com.qodercn.app.stable\`.
  Agentsview therefore resolves the store under Electron's `appData`
  directory, which `os.UserConfigDir` matches: `$XDG_CONFIG_HOME` or
  `~/.config` on Linux and `%APPDATA%` on Windows. The Linux path is inferred
  from the package and the Electron convention, not observed on an installed
  machine. The bundle also lets a user move the data directory, and Agentsview
  does not follow a moved directory.

- **Usage and cost:** Replies carry Claude-style `message.usage`. In Qoder's own
  records, `input_tokens` is the whole prompt, cached part included. A
  [user report](https://github.com/junhoyeo/tokscale/issues/1768) found it
  equal to `context_usage_ratio` times the context window in 491 of 491
  records, and never below the cache reads. Agentsview subtracts the cached
  tokens from records with `context_usage_ratio`. Imported Claude Code records
  lack that field and keep Claude's meaning. No credit or USD amount is read.

- **Agentsview:** `internal/parser/qoder/qoder.go` and
  `internal/parser/qoder/qoder_provider.go`, with titles read through
  `internal/parser/qoder/qoder_titles.go` and applied per sync pass in
  `internal/sync/native_titles.go`.

- **PowerShell tool (checked 2026-12-23):** Whether Qoder writes `PowerShell`
  calls is unverified: no source or recording was checked. It gets the `Bash`
  category through the shared Claude parser.

## QwenPaw (`qwenpaw`)

- **Format:** QwenPaw 2 saves messages in `agent.state.context` in each
  workspace `sessions/<name>.json` file. When state is absent or null, QwenPaw
  reads the 1.x `[message, marks]` pairs in `agent.memory.content`.
- **Evidence:** `source`.
- **Upstream:** Clone `https://github.com/agentscope-ai/QwenPaw.git` at
  `a15a69fca73e67c17dc47326e933eaa259fa0d8d`:
  [state writer and loader](https://github.com/agentscope-ai/QwenPaw/blob/a15a69fca73e67c17dc47326e933eaa259fa0d8d/src/qwenpaw/agents/react_agent.py#L200-L253),
  the
  [legacy converter](https://github.com/agentscope-ai/QwenPaw/blob/a15a69fca73e67c17dc47326e933eaa259fa0d8d/src/qwenpaw/_compat/message.py),
  and
  [scroll manager](https://github.com/agentscope-ai/QwenPaw/blob/a15a69fca73e67c17dc47326e933eaa259fa0d8d/src/qwenpaw/agents/context/scroll/manager.py).
  The
  [AgentScope 2.0.4.post1](https://pypi.org/project/agentscope/2.0.4.post1/#files)
  package defines messages in `message/_base.py` and blocks in
  `message/_block.py`. New messages use `created_at` and `tool_call` blocks
  with JSON string inputs.
- **Usage and cost:** AgentsView doesn't read token counts or calculate costs.
- **Agentsview:** `internal/parser/qwenpaw/qwenpaw.go` and
  `internal/parser/qwenpaw/qwenpaw_provider.go` read only the saved
  conversation window. Sync keeps archived messages when QwenPaw 2 compacts or
  clears that window. Sync matches messages by ID. For older messages without
  IDs, the role, timestamp, and tool call IDs must match, and each saved line
  must appear in order in the converted text. Conversion can insert a line for
  an attached file. Sync uses the latest text and keeps each tool call's
  longest output, ignoring scroll placeholders. It doesn't read `history.db`.
  Usage-only archives match older rows by role and timestamp. Sync adds
  messages newer than the archived end time to the stored totals, counting
  only non-system user messages toward the user total. Each total is at least
  the count in the current file. AgentScope hints contain a string or text and
  data blocks. The
  [memory manager](https://github.com/agentscope-ai/QwenPaw/blob/a15a69fca73e67c17dc47326e933eaa259fa0d8d/src/qwenpaw/agents/context/scroll/memoryspace.py#L47)
  treats `loop_continuation` and `auto_continue` as synthetic user messages.
  QwenPaw uses `~/.copaw` if it exists and `~/.qwenpaw` otherwise.

## Shelley (`shelley`)

- **Format:** A `shelley.db` SQLite database containing conversations, messages,
  and JSON usage data.
- **Evidence:** `source`.
- **Upstream:** Clone `https://github.com/boldsoftware/shelley.git` at
  `4c77f06f2b5596a01acca12eeee82e81a83481c1` (found 2026-11-11); see the
  [messages schema](https://github.com/boldsoftware/shelley/blob/4c77f06f2b5596a01acca12eeee82e81a83481c1/db/schema/002-messages.sql)
  and the
  [`Usage` type](https://github.com/boldsoftware/shelley/blob/4c77f06f2b5596a01acca12eeee82e81a83481c1/llm/llm.go#L786).
  The first-party
  [launch and storage documentation](https://blog.exe.dev/shelley) identifies
  the SQLite store at `~/.config/shelley/shelley.db`.
- **Usage and cost:** `usage_data` persists input, cache-creation, cache-read,
  output, model, and `cost_usd`. `cost_usd` is the exe.dev gateway's
  `Exedev-Gateway-Cost` response header, or 0 when the header is missing
  ([`CostUSDFromResponse`](https://github.com/boldsoftware/shelley/blob/4c77f06f2b5596a01acca12eeee82e81a83481c1/llm/llm.go#L769)).
  Agentsview catalog-prices the tokens and keeps `cost_usd` as a recorded
  cost (data version 176), which prices the message only when the catalog has
  no rate for its model. Indirect calls in `other_usage_data` are not read.
- **Agentsview:** `internal/parser/shelley/shelley.go` and
  `internal/parser/shelley/shelley_provider.go`.

## Mistral Vibe (`vibe`)

- [The shell tool](https://github.com/mistralai/mistral-vibe/blob/4ae5c5955da8e761318916bdb1a7f46f0b50c7d0/harness/runtimes/python/python/mistralai_vibe_local_harness/vibe/_shell_tools.py#L43-L62)
  records numeric `structured_content.returncode` independently of the effect
  status. A completed command can return 1 with empty stdout and stderr.

- **Format:** Legacy sessions are a directory containing `messages.jsonl` and
  `meta.json`. Since the CLI's unified harness rollout (around September 2026)
  sessions are written under `unified/<session-id>/`. Agentsview reads store
  v1 at any minor, manifest v1, projection v1, and journal record v1. Missing
  store, manifest, and projection versions default to v1; a missing store
  minor defaults to 1. A different store format, manifest, projection, or
  journal record version returns an error. The producer bumps the store minor
  for changes an older writer must not attempt; minors 9 and 10 (Vibe 3.1)
  changed runtime and checkpoint baselines that Agentsview does not read, so
  the minor is not a compatibility gate for a read-only consumer.
  `runtime-state.json` is not version-checked, because Agentsview reads only
  its identity and session metadata. The session directory holds these files:

    - `CURRENT` names the newest generation and pins its `manifest.json` by
      `manifest_sha256`, the SHA-256 of the document without its trailing
      newline. Agentsview rejects a mismatch, as the producer does.
    - `generations/<sequence>/manifest.json` lists the projection chunks and the
      `recovery_journal_segment` that extends the generation.
      `projection-state.json` holds the public session envelope, including
      aggregate `tokenUsage` and `contextUsage`.
    - `chunks/<sha256>.json` are content-addressed JSON arrays of public history
      entries. A null or missing manifest `chunks` keeps the transcript inline
      in `snapshot.history.entries`, as before chunk pooling.
    - `journal/<sequence>.jsonl` holds digest-chained records. The producer
      journals every durable projection change as a `projection_delta`
      (`append_entry`, `replace_entry`, `remove_entry`, `set_history_entries`,
      `set_envelope`) or `projection_advanced` record. Since store minor 9 a
      session move journals `session_relocated`, which replaces the session
      metadata and applies its own projection delta, usually a `checkpoint`
      entry. Only `cwd` changes: `relocate_session` in `_runtime.py` copies
      `active_model` from the stored runtime state. It folds the journal into a
      new generation only when the session settles, so a running turn exists
      only in the journal. Agentsview replays these records like
      `_apply_journal`, lets the relocated `cwd` supersede `runtime-state.json`
      and `meta.json`, ignores other runtime records, and skips a final record
      without its newline.

- **Evidence:** `source`.

- **Upstream:** Clone `https://github.com/mistralai/mistral-vibe.git` at
  `0685654a40a4035966891289065379a751a7e617`; see
  [session_logger.py](https://github.com/mistralai/mistral-vibe/blob/0685654a40a4035966891289065379a751a7e617/vibe/core/session/session_logger.py)
  and
  [history_manager.py](https://github.com/mistralai/mistral-vibe/blob/0685654a40a4035966891289065379a751a7e617/vibe/cli/history_manager.py).
  The unified store is verified against v2.26.1, commit
  `4ae5c5955da8e761318916bdb1a7f46f0b50c7d0`, and store minors 9–10 against
  v3.1.2, commit `b20313e01d6926d4191da89c32d5da11e3a0a060`
  ([\_storage.py](https://github.com/mistralai/mistral-vibe/blob/b20313e01d6926d4191da89c32d5da11e3a0a060/harness/runtimes/python/python/mistralai_vibe_local_harness/vibe/_storage.py)
  for `STORE_FORMAT_MINOR` and `SessionRelocatedRecordV1`). See
  [\_storage.py](https://github.com/mistralai/mistral-vibe/blob/4ae5c5955da8e761318916bdb1a7f46f0b50c7d0/harness/runtimes/python/python/mistralai_vibe_local_harness/vibe/_storage.py)
  for `apply_projection_delta` at line 893 and `_apply_journal` at line
  3631,
  [\_runtime.py](https://github.com/mistralai/mistral-vibe/blob/4ae5c5955da8e761318916bdb1a7f46f0b50c7d0/harness/runtimes/python/python/mistralai_vibe_local_harness/vibe/_runtime.py#L1788)
  for the settle-time journal fold,
  [\_projection.py](https://github.com/mistralai/mistral-vibe/blob/4ae5c5955da8e761318916bdb1a7f46f0b50c7d0/harness/runtimes/python/python/mistralai_vibe_local_harness/vibe/_projection.py),
  and
  [vibe_schema.py](https://github.com/mistralai/mistral-vibe/blob/4ae5c5955da8e761318916bdb1a7f46f0b50c7d0/vibe/core/config/vibe_schema.py).

- **Usage and cost:** Legacy metadata stores aggregate session prompt/completion
  and context/last-turn/total statistics; the unified projection state stores
  session `tokenUsage` (input, output, cached input) and `contextUsage`.
  Neither stores per-message cache-creation or cost data. Agentsview emits one
  aggregate usage event for recorded tokens and splits cached input out as
  cache reads. Each unified session uses its recorded `runtime-state.json`
  `session_metadata.active_model`, the alias the producer pins at each turn
  start in
  [\_pin_session_model_choice](https://github.com/mistralai/mistral-vibe/blob/4ae5c5955da8e761318916bdb1a7f46f0b50c7d0/vibe/app_server/_unified_harness_backend_adapter.py#L6452).
  Mid-session switches appear as `checkpoint` entries with
  `kind: model_change`; Agentsview skips them and labels the whole aggregate
  with the latest alias, which matches how Vibe prices the session. The
  producer builds subagent metadata without a model in
  [\_host.py](https://github.com/mistralai/mistral-vibe/blob/4ae5c5955da8e761318916bdb1a7f46f0b50c7d0/harness/runtimes/python/python/mistralai_vibe_local_harness/vibe/_host.py#L1545),
  so a subagent uses its direct parent's recorded model, read when the
  subagent itself is parsed. Later parent turns and parent removal leave the
  archived subagent unchanged. Sessions with no recorded model keep their
  tokens with an empty model, which usage reports exclude from pricing and
  totals. Context size is `contextUsage` input plus output tokens, matching
  `_context_tokens` in
  [\_unified_harness_backend_adapter.py](https://github.com/mistralai/mistral-vibe/blob/4ae5c5955da8e761318916bdb1a7f46f0b50c7d0/vibe/app_server/_unified_harness_backend_adapter.py#L9300).

- **Transcript:** Message and reasoning entries with `outcome.type: discarded`
  keep their visible content, which Agentsview archives. Reasoning entries
  with empty `text` use the `summary` string list, concatenated without a
  separator. `_projection.py` copies `vibe.userDisplayContent` metadata into
  `userDisplayContent` and preserves resource blocks with nested
  `resource.text`. `PublicMessageEntry` roles are `system`, `user`, or
  `assistant`; steering uses a user message with `source: turn_steer`. Message
  images remain text placeholders.

- **Tool results:** Effect states use `running`, `completed`, `failed`,
  `skipped`, or `cancelled`. A settled state carries the serialized tool
  result as `output`, plus `outputText`, `reason`, and `error.message`.
  `outputText` joins only the result's text content blocks in
  [\_projection.py](https://github.com/mistralai/mistral-vibe/blob/4ae5c5955da8e761318916bdb1a7f46f0b50c7d0/harness/runtimes/python/python/mistralai_vibe_local_harness/vibe/_projection.py#L1556).
  Builtin tools return only `structured_content` in
  [\_file_tools.py](https://github.com/mistralai/mistral-vibe/blob/4ae5c5955da8e761318916bdb1a7f46f0b50c7d0/harness/runtimes/python/python/mistralai_vibe_local_harness/vibe/_file_tools.py#L296)
  and
  [\_shell_tools.py](https://github.com/mistralai/mistral-vibe/blob/4ae5c5955da8e761318916bdb1a7f46f0b50c7d0/harness/runtimes/python/python/mistralai_vibe_local_harness/vibe/_shell_tools.py#L162),
  so Agentsview renders it when the content blocks are empty: `bash` as
  `stdout` followed by `stderr`, `read_file` as its `content`, and other tools
  as their JSON object. Tool-result images use `data` and `mimeType` in
  `RustImageContentBlock` from
  [protocol.py](https://github.com/mistralai/mistral-vibe/blob/4ae5c5955da8e761318916bdb1a7f46f0b50c7d0/harness/runtimes/python/python/mistralai_vibe_local_harness/protocol.py#L422).
  Agentsview stores those results as text and `input_image` blocks so the
  storage image policy handles their payloads.

- **Project identity:** Metadata records `session_id`, `git_branch`, and
  `environment.working_directory`. Agentsview recovers those independent
  fields even when another optional metadata field is malformed, so a partial
  parse cannot replace repository classification with generic fallbacks.
  Unified session IDs come from directory names. Legacy lookup scans session
  directories for the matching `meta.json` session ID. Unified sessions keep a
  legacy-shaped `meta.json` sidecar; subagent sessions have none and fall back
  to the projection snapshot and runtime identity. Runtime identity
  distinguishes forks and subagents. Imports and forks link to their source
  and keep inherited entries. Imports get a fresh session ID and use
  continuation links. Imported history copies text without token usage, so
  only text repeats.

- **Change detection:** Fingerprints hash `CURRENT` and `meta.json` and add the
  journal segment's size and mtime, because the journal grows by appends and
  can reach tens of megabytes. Within a session directory only `CURRENT`,
  `meta.json`, and journal segments are data-bearing; publication temporaries,
  generation directories, chunks, and the `active/` session leases are not.
  Reverified 2026-10-16 with `TestVibeUnifiedProviderParseJournal` and
  `TestSyncVibeUnifiedJournalAppends`. Reverified 2026-11-16 by syncing a
  session the Vibe 3.1.2 CLI wrote at store minor 10, before and after a
  `session_relocated` record written through the producer's
  `UnifiedSessionStore.relocate_session`.

- **Legacy subagent directories (checked 2027-01-01):** Vibe 2 session
  directories can hold delegated subagents under
  `<session_dir>/agents/<subagent_dir>/messages.jsonl` with a sibling
  `meta.json`. Agentsview discovers these directories, links each child to its
  parent session as `subagent`, and inherits the parent's working directory
  and project when the child omits them. Data version 297 covers Vibe.

- **Agentsview:** `internal/parser/vibe/vibe.go`,
  `internal/parser/vibe/vibe_unified.go`, and
  `internal/parser/vibe/vibe_provider.go`.

## Aider (`aider`)

- **Format:** Repository-local `.aider.chat.history.md`; multiple runs can be
  reconstructed from one Markdown history.
- **Evidence:** `source`.
- **Upstream:** Clone `https://github.com/Aider-AI/aider.git` at
  `5dc9490bb35f9729ef2c95d00a19ccd30c26339c`; see
  [history.py](https://github.com/Aider-AI/aider/blob/5dc9490bb35f9729ef2c95d00a19ccd30c26339c/aider/history.py)
  and the first-party
  [usage documentation](https://github.com/Aider-AI/aider/blob/5dc9490bb35f9729ef2c95d00a19ccd30c26339c/aider/website/docs/usage.md).
- **Usage and cost:** The Markdown transcript does not persist authoritative
  per-message tokens, cache, reasoning, credits, or USD cost. Aider may
  display runtime cost elsewhere, but Agentsview does not infer it from this
  history.
- **Working directory:** The folder containing `.aider.chat.history.md`; the
  parser does not read one from the Markdown.
- **Agentsview:** `internal/parser/aider/aider.go` and
  `internal/parser/aider/aider_provider.go`; roles and run boundaries are
  reconstructed from Markdown.

## Poolside Agent CLI (`poolside`)

- **Format:** Single NDJSON trajectory file per session under
  `<root>/trajectories/trajectory-<type>_<uuid>.ndjson`. Events include
  `session.start`, `session.input`, `assistant_message.start/end`,
  `tool_call.parsed`, `tool_call.result`, `thought.start/end`, and
  `tool_call.inference.start/end`.
- **Evidence:** `documentation`.
- **Upstream:** The public
  [pool release repository](https://github.com/poolsideai/pool) (README,
  changelog, and third-party notices only; no source code) and the
  [Poolside Agent CLI documentation](https://docs.poolside.ai/cli/pool) were
  checked 2026-07-23. Upstream confirms sessions are saved automatically and
  that per-session trajectory files exist (`pool config` prints the trajectory
  directory; `pool history trajectories` browses them), but publishes neither
  the on-disk paths nor the NDJSON event schema. The event format was
  characterized from real trajectory files.
- **Usage and cost:** Per-inference token counts (`input_tokens`,
  `output_tokens`, `cache_read_input_tokens`, `cache_write_input_tokens`) are
  persisted in `tool_call.inference.end` events. The model is recorded in
  `tool_call.inference.start` and paired by `step_id`. No authoritative USD
  cost is persisted; Agentsview computes cost from its pricing catalog.
- **Agentsview:** `internal/parser/poolside/poolside.go` and
  `internal/parser/poolside/poolside_provider.go`; single-file provider with
  NDJSON line-by-line parsing.

## Reasonix (`reasonix`)

- **Format:** Each session is a `<id>.jsonl` checkpoint with a `.jsonl.meta`
  sidecar and, since `v1.17.0`, a `<id>.events.jsonl` event log, across live,
  archive, project, and subagent roots. Upstream treats the event log as
  authoritative, since the checkpoint can lag behind it. Each log record
  carries `schema_version`, `type`, `message_index`, `messages`, and
  `created_at`. `replace` restates the whole transcript, and `append` adds
  messages at `message_index`. The log's schema versions are:
    - 1: the original `replace` and `append` records.
    - 2: an append-only graph of messages, written only by the 1.x line from
      `v1.38.2`, which also refreshes the checkpoint.
    - 3: schema 1 with images stored outside the log, from `v2.28.0`.
    - 4: schema 1 with messages bound to an agent composition, from `v2.46.0`.
    - 5: schema 4 with a live composition, from `v2.47.0`.
- **Evidence:** `source`.
- **Upstream:** Clone `https://github.com/esengine/DeepSeek-Reasonix.git` at
  `cd20bb50be3b1eac5fad0648373a158c35767ae4` (`v2.61.0`), checked 2026-12-22;
  see
  [event records and replay](https://github.com/esengine/DeepSeek-Reasonix/blob/cd20bb50be3b1eac5fad0648373a158c35767ae4/internal/state/sessionstore/session_events.go),
  the
  [schemas 4 and 5](https://github.com/esengine/DeepSeek-Reasonix/blob/cd20bb50be3b1eac5fad0648373a158c35767ae4/internal/state/sessionstore/composition_events.go),
  the
  [log ownership](https://github.com/esengine/DeepSeek-Reasonix/blob/cd20bb50be3b1eac5fad0648373a158c35767ae4/internal/state/sessionstore/session_event_probe.go),
  the
  [message times](https://github.com/esengine/DeepSeek-Reasonix/blob/cd20bb50be3b1eac5fad0648373a158c35767ae4/internal/state/sessionstore/session_content.go),
  and the
  [message type](https://github.com/esengine/DeepSeek-Reasonix/blob/cd20bb50be3b1eac5fad0648373a158c35767ae4/internal/contract/provider/provider.go).
  Schema 2 was checked in the 1.x writer at
  `e81658de81ab957d8f9f6277f6a7b48b8400261f` (`v1.39.11`); see
  [session_dag.go](https://github.com/esengine/DeepSeek-Reasonix/blob/e81658de81ab957d8f9f6277f6a7b48b8400261f/internal/agent/session_dag.go)
  and
  [save_dag.go](https://github.com/esengine/DeepSeek-Reasonix/blob/e81658de81ab957d8f9f6277f6a7b48b8400261f/internal/agent/save_dag.go).
  The event log arrived in
  [`564afe198`](https://github.com/esengine/DeepSeek-Reasonix/commit/564afe1981239b52ca63a635f2883e3f84dcf98a),
  schema 3 in
  [`2c619312b`](https://github.com/esengine/DeepSeek-Reasonix/commit/2c619312b30e2fc473bc14392b511efe1feb4506),
  schema 4 in
  [`4fe345ec4`](https://github.com/esengine/DeepSeek-Reasonix/commit/4fe345ec44e8d1f659c6d5a6d44e73323de2bc9b),
  and schema 5 in
  [`073079d67`](https://github.com/esengine/DeepSeek-Reasonix/commit/073079d675506700efc79304cd7964929dfc460e).
- **Timestamps:** Messages carry an optional `createdAt` in Unix milliseconds
  since `v1.17.15`
  ([`0afcea408`](https://github.com/esengine/DeepSeek-Reasonix/commit/0afcea408d7952600eec3a9b68f87655658f5eb3)).
  The pinned source stamps it on user messages when a turn starts. As
  upstream does for user messages, Agentsview prefers `createdAt`, then the
  `created_at` of the `append` record. A `replace` record's `created_at` is
  when the transcript was rewritten, so its messages keep only their own
  `createdAt`. Without metadata times, session bounds come from the message
  times, then the checkpoint's modification time.
- **Usage and cost:** The consumed session records do not currently yield
  authoritative per-message token, cache, reasoning, credit, or monetary-cost
  events to Agentsview.
- **Project subagents (checked 2027-01-01):** Reasonix persists project
  subagents at `projects/<project>/sessions/subagents/<ref>.jsonl` with a
  sibling `<ref>.meta.json` carrying `parentSession`, `parentToolCallId`,
  `workspaceRoot`, `name`, `model`, `createdAt`, and `updatedAt`
  ([`subagent_records.go`](https://github.com/esengine/DeepSeek-Reasonix/blob/cd20bb50be3b1eac5fad0648373a158c35767ae4/internal/state/sessionstore/subagent_records.go#L40-L137)).
  Agentsview discovers these files, includes `<ref>.meta.json` in source
  fingerprints and watch roots, and links each subagent to
  `reasonix:<parentSession>` as `subagent`. Data version 297 covers Reasonix.
- **Agentsview:** `internal/parser/reasonix/reasonix.go` and
  `internal/parser/reasonix/reasonix_provider.go`; discovery spans multiple
  roots and uses metadata sidecars for identity. The parser replays schemas 1,
  3, 4, and 5 in place of the checkpoint, without loading schema 3's external
  images. A torn or corrupt record, or a mismatched `message_index`, stops the
  replay and keeps the messages before it. It reads the checkpoint when the
  log is missing, has no decodable record, or starts with an unknown record
  type or a record without `schema_version`, which covers schema 2 and the
  v0.x event streams that legacy imports leave at the same path. A schema
  above 5, or an unknown type or missing `schema_version` after a replayed
  record, is an error, so newer turns aren't silently dropped.

## Octop (`octop`)

- **Format:** A shared SQLite `octop.db` in `OCTOP_HOME`, which defaults to
  `~/.octop`. Each `threads` row is one conversation. `thread_messages` holds
  its messages in `seq` order, with each `message_json` a LangChain
  `message_to_dict` document (`type` and `data`). The `role` column is
  `human`, `ai`, or `tool`; Octop does not store system prompts or its
  synthetic media messages. Timestamps are Unix seconds. `title` and
  `message_id` can be NULL.

- **Evidence:** `source`.

- **Upstream:** Clone `https://github.com/TencentCloud/Octop.git` at
  `ba107b303fd5e539f0a7fadb72e378f5bde28f13`, checked 2026-12-29 along with a
  recorded database. The
  [initial schema](https://github.com/TencentCloud/Octop/blob/ba107b303fd5e539f0a7fadb72e378f5bde28f13/src/octop/infra/db/migrations/001_initial.sql)
  and
  [message migration](https://github.com/TencentCloud/Octop/blob/ba107b303fd5e539f0a7fadb72e378f5bde28f13/src/octop/infra/db/migrations/010_thread_message_projection.sql)
  define the tables. The
  [message repository](https://github.com/TencentCloud/Octop/blob/ba107b303fd5e539f0a7fadb72e378f5bde28f13/src/octop/infra/db/repos/thread_messages.py)
  only appends rows, or replaces a thread's rows with new `AUTOINCREMENT`
  ids. The
  [one-time v2 history import](https://github.com/TencentCloud/Octop/blob/ba107b303fd5e539f0a7fadb72e378f5bde28f13/src/octop/infra/history/retire_v2.py)
  also moves `seq` while it inserts rows. A thread's newest row and its
  projection `updated_at` therefore change with its transcript. Octop reads a
  thread only when `thread_history_projection.status` is `ready`, because an
  import writes its messages in separate transactions before setting that
  status. The
  [history serializer](https://github.com/TencentCloud/Octop/blob/ba107b303fd5e539f0a7fadb72e378f5bde28f13/src/octop/api/routers/chat/serialize.py)
  shows that a reply can carry reasoning in
  `additional_kwargs.reasoning_content`, in `thinking` or `reasoning` content
  blocks, and in inline `<think>` text. The
  [scheduled delivery](https://github.com/TencentCloud/Octop/blob/ba107b303fd5e539f0a7fadb72e378f5bde28f13/src/octop/infra/cron/delivery.py)
  writes its own `human` message under a `cron:` message ID, so AgentsView
  marks it as a system message. Attached images are stored in the agent
  workspace, not in the database.

- **Regeneration:** In a container with `octop==1.0.3`, run `octop init`, add an
  OpenAI-compatible provider that points at a local stub, create an agent, and
  send turns with `octop chats send`. Never use a live Octop home directory.

- **Usage and cost:** `ai` messages carry LangChain `usage_metadata`, where
  `input_tokens` includes `input_token_details.cache_read` and
  `cache_creation`. LangChain prefixes those detail keys with the service tier
  for priority and flex requests. `usage_log` totals the same calls per turn,
  so AgentsView does not read it. Octop records no cost; prices come from the
  catalog.

- **Agentsview:** `internal/parser/octop`. HTTP and SSH remote sync stay
  disabled because `octop.db` also stores accounts and provider credentials.

## Omnigent (`omnigent`)

- **Format:** A shared SQLite `chat.db` containing conversations and ordered
  conversation items, with session metadata and usage stored alongside each
  conversation.

- **Evidence:** `source`.

- **Upstream:** The first-party
  [database documentation](https://omnigent.ai/docs/deploy/database)
  identifies SQLite `chat.db` as the local persistence store and was checked
  2026-07-27. Clone `https://github.com/omnigent-ai/omnigent.git` at
  `61fd72350ea4c4aba776fbc01c40774079d352e8`. The pinned
  [conversation schema](https://github.com/omnigent-ai/omnigent/blob/61fd72350ea4c4aba776fbc01c40774079d352e8/omnigent/db/db_models.py),
  and
  [store decoding](https://github.com/omnigent-ai/omnigent/blob/61fd72350ea4c4aba776fbc01c40774079d352e8/omnigent/stores/conversation_store/sqlalchemy_store.py)
  describe persistence. The current schema indexes conversation changes by
  `(workspace_id, archived, updated_at, id)` rather than a bare `updated_at`
  index. `session_usage` lives on `omnigent_conversation_metadata`, and both
  `set_session_usage` and `increment_session_usage` update that metadata row
  without changing `conversations.updated_at`. The metadata table has runner
  and project lookup indexes but no modification timestamp or change index.
  Consequently, the immediate filesystem-event sync can defer a metadata-only
  edit. The next scheduled reconciliation pass, an explicit resync, or an
  archive audit reparses the whole changed container and is not limited to a
  bounded candidate set, so it picks up the edit regardless of how long ago it
  was made. The pinned
  [message entity](https://github.com/omnigent-ai/omnigent/blob/61fd72350ea4c4aba776fbc01c40774079d352e8/omnigent/entities/conversation.py)
  and
  [deterministic benchmark seeder](https://github.com/omnigent-ai/omnigent/blob/61fd72350ea4c4aba776fbc01c40774079d352e8/dev/benchmarks/omnigent/seed.py)
  were inspected. The seeder runs the Alembic lineage to head before
  inserting model-backed rows. Agentsview supports two schema generations
  observed at that lineage head: the split text-ID generation (session
  metadata in `omnigent_conversation_metadata`, model overrides in a separate
  `agent_configuration` table) and the current split binary-UUID generation
  (16-byte `BLOB` ids, `session_overrides` JSON on `conversations`). The
  earlier single-table generation, where session metadata columns (including
  `kind`) lived directly on `conversations` with no separate metadata table,
  predates that split and is detected-unsupported: Agentsview fails closed
  with a nonfatal `ErrOmnigentUnsupportedSchema`, skips the container, and
  preserves any archive rows already synced from it.

- **Regeneration:** From that checkout, run
  `uv run dev/benchmarks/omnigent/seed.py --database-uri sqlite:////absolute/temp/path/chat.db --sessions 3 --items-per-session 4 --projects 1 --filed-fraction 1`,
  then set `OMNIGENT_SOURCE_DB` to the generated file for the opt-in parser
  test. Never use a live Omnigent data directory.

- **Usage and cost:** Session usage can contain input, output, cache-read, and
  cache-creation tokens, per-model breakdowns, and an optional authoritative
  USD total.
  [Input leaves out both cache counts](https://github.com/omnigent-ai/omnigent/blob/61fd72350ea4c4aba776fbc01c40774079d352e8/omnigent/runtime/policies/engine.py#L644-L664).
  An absent cost remains unset so Agentsview can use catalog pricing.

- **Agentsview:** `internal/parser/omnigent/omnigent.go` and
  `internal/parser/omnigent/omnigent_provider.go`; fixtures under
  `internal/parser/testdata/omnigent/` provide observed event-shape evidence.

- **Shell tool (checked 2026-12-23 at the pinned commit):**
  [os_env.py](https://github.com/omnigent-ai/omnigent/blob/61fd72350ea4c4aba776fbc01c40774079d352e8/omnigent/tools/builtins/os_env.py#L334-L340)
  names the shell tool `sys_os_shell` and requires a `command` string. The
  fixture `internal/parser/testdata/omnigent/function_call.json` has that
  shape. Agentsview puts the tool in the `Bash` category.

## Codebuff (`codebuff`)

- **Format:** Per-session JSON files under
  `<config-dir>/projects/<project>/chats/<timestamp>/`. The config directory
  is `~/.config/manicode` unless `FREEBUFF_CONFIG_DIR` is set; the Codebuff
  and Freebuff builds share this code, so the variable moves both.
  `chat-messages.json` is a JSON array of user/ai/agent/error messages with
  text, tool, agent, mode-divider, plan, ask-user (with answers), image,
  sponsored-proposal, and agent-list blocks. Messages may also carry
  `userError`, `validationErrors`, and image/text/file attachment lists.
  `run-state.json` holds the agent type, context token count, credits used,
  cwd, `fileContext.gitChanges.branch` (absent without git), and the skill
  catalog. Optional `chat-meta.json` holds a message count and first prompt.
  Freebuff sessions share the layout; their `agentType` contains `"free"`.
- **Subagents:** an agent block's nested `blocks` use the same block union,
  recursively. `agentId` is always set and unique within a transcript
  (`cli/src/utils/sdk-event-handlers.ts`). Nested blocks carry no timestamps.
- **Evidence:** `source`.
- **Upstream:** Clone `https://github.com/CodebuffAI/freebuff.git` at
  `ab18ec9d88d449e8766f9c25db52cf5c5ae3c869`, checked 2026-09-26. The snapshot
  SHA is rewritten over time, so re-verify before quoting. See
  [chat.ts](https://github.com/CodebuffAI/freebuff/blob/ab18ec9d88d449e8766f9c25db52cf5c5ae3c869/cli/src/types/chat.ts)
  for `ChatMessage` and `ContentBlock`,
  [session-state.ts](https://github.com/CodebuffAI/freebuff/blob/ab18ec9d88d449e8766f9c25db52cf5c5ae3c869/common/src/types/session-state.ts)
  for `AgentState`,
  [file.ts](https://github.com/CodebuffAI/freebuff/blob/ab18ec9d88d449e8766f9c25db52cf5c5ae3c869/common/src/util/file.ts)
  for `ProjectFileContext`,
  [run-state.ts](https://github.com/CodebuffAI/freebuff/blob/ab18ec9d88d449e8766f9c25db52cf5c5ae3c869/sdk/src/run-state.ts)
  for `RunState`, and
  [config-dir.ts](https://github.com/CodebuffAI/freebuff/blob/ab18ec9d88d449e8766f9c25db52cf5c5ae3c869/cli/src/utils/config-dir.ts)
  for `FREEBUFF_CONFIG_DIR`.
- **Usage and cost:** `creditsUsed` resets at each user prompt, so
  `run-state.json` holds only the last prompt's spend. Each completed AI
  message carries its prompt's `credits` and a `metadata.runState` snapshot. 1
  credit = $0.01. BYOK runs record the model in
  `metadata.runState.inference.model`; hosted runs record no model, and the
  agent template (`agentType`, e.g. `base2-deepseek`) names only a model
  family. `contextTokenBaseline.model` is a context anchor, not a billing model.
  `contextTokenCount` is context occupancy, not billed tokens. No per-message
  input/output/cache tokens are persisted. Freebuff has no credits.
- **Agentsview:** `internal/parser/codebuff/codebuff.go` and
  `internal/parser/codebuff/codebuff_provider.go`. Each positive per-message
  `credits` becomes a reported-cost event; transcripts without them fall back
  to `creditsUsed`. Each nested agent block becomes a linked subagent session
  that shares the transcript's source identity. Attachments are stored as
  marker lines, never their paths or full pasted content; sponsored-proposal
  payloads are not stored. The sidecar supplies a missing first prompt and,
  for an empty transcript, the message count. Termination status is
  `tool_call_pending` or `clean`. Watch events on `log.jsonl`, `trace.jsonl`,
  and `.tmp` siblings are ignored.

## Freebuff Desktop (`freebuff-desktop`)

- **Format:** One WAL-mode SQLite store per project at
  `<config-root>/freebuff-desktop/projects/<project-slug>-<project-uuid>/desktop-v2.db`,
  beside a `project.json` that repeats the project root. Tables read:
  `threads` (`id`, `project_id`, `project_path`, `title`, `status`, `model`,
  `branch`, `last_turn_outcome`, `created_at`, `updated_at`, `harness_state`)
  and `messages` (`seq`, `thread_id`, `role`, `parts_json`,
  `attachments_json`, `metrics_json`, `ts`). `messages.seq` is
  `INTEGER PRIMARY KEY AUTOINCREMENT` (v0.0.209), so it is unique within one
  store and restarts in each project's store. The schema declares every
  `messages` column NOT NULL, and declares `threads.id`, `project_id`,
  `project_path`, `title` (default `New thread`), `status`, `created_at`, and
  `updated_at` NOT NULL. Timestamps are epoch milliseconds from `Date.now()`.
  Each time the app opens a store, `ensureProject` keeps one `projects` row
  and rewrites every thread's `project_path` to the project root. The app also
  rewrites `threads.updated_at` when opening or migrating a store without a
  new turn. The app creates `desktop-v2.db` before it runs its schema, so a
  new store can briefly have no tables. `parts_json` kinds are `text`,
  `reasoning`, `tool`, `changes`, `compaction`, `notice`, and `ad` (dropped).
  Tool parts always carry `id` (the model's `toolCallId`, or a generated ID)
  and `toolName`. Compaction parts always carry a `receipt` with a `trigger`.
  Attachment entries have `kind` `image`, `directory`, or `file`, and `name`
  set to the path's base name.
- **Evidence:** `no-public-source`.
- **Upstream:** Observed from a local install of `com.freebuff.desktop` v0.0.156
  (`Freebuff.app/Contents/Resources/orchestrator/orchestrator.js`, checked
  2026-10-04). The public
  [`CodebuffAI/freebuff`](https://github.com/CodebuffAI/freebuff) repository
  holds only shared Desktop constants, not the store code. The Linux package
  `https://github.com/CodebuffAI/codebuff-community/releases/download/freebuff-desktop-v0.0.208/Freebuff-0.0.208-linux-amd64.deb`
  (linked from `https://freebuff.com/api/desktop/download/linux`, inspected
  2026-12-02 without running it) ships the same store in
  `resources/orchestrator/orchestrator.js`. Re-inspect a current build before
  assuming schema stability.
- **Thread IDs:** In v0.0.208, `createThread` assigns `crypto.randomUUID()`
  unless the caller passes an ID. New tabs and forks pass a fresh
  `crypto.randomUUID()`. Restored draft tabs reuse their saved ID, and the
  v1-to-v2 import copies IDs from the same project's older store with
  `ON CONFLICT DO NOTHING`. Cloud chats keep the server's chat ID and are
  stored under the current project. No code path writes one thread ID into two
  project stores, so Agentsview treats thread IDs as unique across stores.
- **Usage and cost:** Assistant `metrics_json.usage` records per-turn
  `inputTokens` (inclusive of `cachedInputTokens`), `cachedInputTokens`,
  `cacheCreationInputTokens`, `outputTokens`, and `reasoningOutputTokens`,
  plus top-level `costUsd` and integer/boolean `usageIncomplete`.
  `metrics_json.context.usedTokens` is window occupancy, not billed tokens.
  Incomplete turns emit no token usage.
- **Tool results:** Agentsview reads results from `threads.harness_state` under
  `sessionState.mainAgentState.messageHistory` (`role: "tool"` keyed by
  `toolCallId`), which is a pruned recent window. In v0.0.208 the app also
  stores `output`, `status`, and `exitCode` on the tool part itself for run
  tools, `ask_questions`, `generate_image`, `move_to_cloud`,
  `continue_locally`, and coordinator transcript tools, and some tool parts
  carry `result`. Agentsview does not read those part fields yet.
- **Subagents:** v0.0.208 threads have `fork_source_thread_id` and
  `coordinator_thread_id` columns. Agentsview does not record these
  relationships yet.
- **Agentsview:** `internal/parser/freebuff/freebuff_desktop.go` and
  `internal/parser/freebuff/freebuff_desktop_provider.go`. Roots default to
  the `projects` directory so `state.json` auth material one level up stays
  out of discovery and raw capture. Per-turn tokens and optional `costUsd` are
  stored in `ParsedMessage.TokenUsage` (with `recorded_cost_microdollars` via
  `SetRecordedCost`, so catalog pricing applies to known models and non-zero
  recorded costs act as fallback) and rolled up with
  `accumulateMessageTokenUsageContext`. Message source IDs are
  `<thread-id>:<seq>`, because usage reports dedupe on agent and source ID
  across sessions. `Cwd` is `threads.project_path`. `EndedAt` uses the newest
  `messages.ts` (or `created_at` when empty). Model resolution checks
  `threads.model`, BYOK `harness_state.inference.model`, and
  `agentTemplates[agentType].model`, skipping `fbm1.*` ciphertext blobs and
  reporting opaque `m-<hex>` keys verbatim (fallback `agentType`). Deleted
  threads remain archived (`ExplicitDeletionOnly`).

## Evener (`evener`)

- **Format:** newline-framed semantic transcript v2; header followed by entries
  containing a sequence number and semantic turn. Optional metadata is a
  sibling `<session-id>.meta.json`.
- **Evidence:** `source`.
- **Upstream:** Clone `https://github.com/prime-radiant-inc/evener.git`,
  producer revision `da7c06396c9848abfae362dcffce3861a6a0c95a`, checked
  2026-09-05 (tool-result types reverified 2026-09-08), includes structured
  model-switch facts from PR #889. Earlier v2 records need not contain those
  facts. See
  [transcript.go](https://github.com/prime-radiant-inc/evener/blob/da7c06396c9848abfae362dcffce3861a6a0c95a/agent/transcript/transcript.go),
  [turn schema][evener-source-2],
  [message and usage types][evener-source-3], [metadata][evener-source-4], and
  [fork writer][evener-source-5].
- **Usage and cost:** assistant turns persist uncached input and output plus
  optional cache reads, 5-minute cache writes, 1-hour cache writes, and
  reasoning counts. Reasoning is part of output, not an additional output
  total. Metadata running totals and API logs are not added to these per-turn
  facts. Catalog pricing is computed by Agentsview, not supplied by the
  transcript.
- **Forks:** the producer copies complete turns before the 1-based divergence
  index; verify that prefix against the parent before suppressing replayed
  child history. Missing parents retain child history, like Codex.
- **Model switches:** structured values identify configured provider/model
  transitions, not automatic fallbacks or response aliases. Per-response
  identities take precedence; do not parse display prose for billing facts.
- **Agentsview:** `internal/parser/evener/evener.go` and `evener_provider.go`.
  Fixtures are synthetic and cover semantic content, usage, metadata and fork
  behavior. Empty compaction labels and literal text matching those labels
  carry distinct source types while retaining their transcript text. Capture
  discovery uses bounded directory batches and the raw-audit progress
  contract. Remote imports verify content hashes rather than trusting copied
  filesystem timestamps. Remote Evener imports derive project names from the
  recorded path without probing that directory on the receiving machine. The
  shared remote-import engine applies this policy during parsing and project
  metadata preservation. This can use a subdirectory name instead of the Git
  repository name; local discovery is unchanged. Tool-result bodies are stored
  through the existing category filter, without an unfiltered copy in message
  text; result lengths remain available. Reverified 2026-09-10 with
  `TestProviderParserHostedEvenerMatchesLocal` that captures from both home
  and directly configured sessions roots replay with the local session
  identity and messages. Capture plans retain the sessions directory in their
  logical entry paths so hosted discovery sees the provider's layout, and
  include the immediate parent transcript and metadata needed to filter copied
  fork history. Missing or invalid parent evidence preserves the child's
  history, matching local parsing. The pinned transcript writer appends framed
  entries and resumes at EOF after trimming a partial tail (see the pinned
  [transcript writer][evener-source-1]).
  `TestCapturerEvenerLineageParentGrowthReusesFork` verifies incremental
  parent capture with unchanged fork-object reuse; metadata remains
  replaceable.

## Tau (`tau`)

- **Format:** Tau stores one JSONL transcript per session below
  `<root>/<project>/`, beside a metadata-only `index.jsonl`. Entries use an
  `id` and `parent_id` tree, and the latest `leaf.entry_id` selects the active
  path. Outer timestamps use fractional Unix seconds; nested message
  timestamps use Unix milliseconds.
- **Evidence:** `source`.
- **Upstream:** Tau source is pinned to
  [`93bfc761b43e0a5a646b0e5ac808b3a15918e74d`](https://github.com/huggingface/tau/tree/93bfc761b43e0a5a646b0e5ac808b3a15918e74d).
  Clone `https://github.com/huggingface/tau.git` at that revision. The issue
  transcript attachment has 33 records and SHA256
  `f0d95655c08002655c7e727afe7249bebd8077c58ec017d76a703d785dddb3bd`. The
  index attachment has SHA256
  `069e87052a6fb448f2588669ec6cd31c2456e7a8f7bdee15083d9308197cd3d1`.
  `internal/parser/testdata/tau/issue-session.jsonl` is a sanitized derivative
  of the transcript. It changes paths and names but retains IDs, parents,
  timestamps, models, tools, and usage values. A private Tau 0.4.1 capture
  used during PR validation exercises an active-leaf branch and compaction.
  The public fixture and the committed branch and compaction tests remain
  separate from that private capture. The entry models are in
  [`entries.py`](https://github.com/huggingface/tau/blob/93bfc761b43e0a5a646b0e5ac808b3a15918e74d/src/tau_agent/session/entries.py),
  message models are in
  [`messages.py`](https://github.com/huggingface/tau/blob/93bfc761b43e0a5a646b0e5ac808b3a15918e74d/src/tau_agent/messages.py),
  ancestry is in
  [`tree.py`](https://github.com/huggingface/tau/blob/93bfc761b43e0a5a646b0e5ac808b3a15918e74d/src/tau_agent/session/tree.py),
  persistence is in
  [`storage.py`](https://github.com/huggingface/tau/blob/93bfc761b43e0a5a646b0e5ac808b3a15918e74d/src/tau_agent/session/storage.py),
  paths are in
  [`paths.py`](https://github.com/huggingface/tau/blob/93bfc761b43e0a5a646b0e5ac808b3a15918e74d/src/tau_coding/paths.py),
  and the session manager is in
  [`session_manager.py`](https://github.com/huggingface/tau/blob/93bfc761b43e0a5a646b0e5ac808b3a15918e74d/src/tau_coding/session_manager.py).
- **Usage and cost:** AgentsView maps only `input`, `output`, `cacheRead`, and
  `cacheWrite` to its existing per-message token fields. Tau's `cacheWrite`
  already contains total cache creation, so AgentsView counts it once and
  ignores `cacheWrite1h`, `reasoning`, and the stored cost object. Catalog
  pricing supplies cost when a model has a rate. The private live capture also
  contained `reasoning`, `totalTokens`, and cost objects, which AgentsView
  ignores. A producer-derived test covers 25 total cache-write tokens and a
  10-token one-hour subset. `compaction` and `branch_summary` entries carry
  the
  [usage and model](https://github.com/huggingface/tau/blob/0fb7f9ca2f9d41262bba6c9872fe14af9b4b5aa9/src/tau_agent/session/entries.py#L74-L103)
  of the request that wrote them, which AgentsView counts on their rows.
- **Usage encoding reverified (2026-09-16):** The pinned message model still
  exposes input, output, cache-read, and cache-write usage. AgentsView keeps
  its normalized JSON keys sorted so unchanged usage compares byte-for-byte
  equal after reparsing.
- **Agentsview:** `internal/parser/tau/tau.go` and
  `internal/parser/tau/tau_provider.go` read each transcript once, exclude the
  exact `index.jsonl` basename, use the filename for ordinary session
  identity, and encode the project directory plus a stable hash of the
  canonical configured root into `default.jsonl` session IDs. They replay the
  selected ancestry and return a zero-message result for an explicit empty
  leaf. A missing parent detaches the selected path. Messages with roles
  `bashExecution` (user-run shell commands), `custom`, `branchSummary`, and
  `compactionSummary` are skipped; separate `branch_summary` and `compaction`
  entries are rendered. These roles and the native
  `default-<project-directory>` ID were reverified against the pinned message
  models and session manager on 2026-09-08. The root hash keeps default sessions
  from distinct configured roots separate; it does not distinguish machines
  with identical root paths. No legacy Tau v1 conversion, native transfer, or
  index metadata synchronization is included.

## Charm Crush (`crush`)

- **Format:** One SQLite `crush.db` per project under the project's `.crush`
  data directory (configurable with `options.data_directory` or `--data-dir`).
  Session metadata, cumulative token totals, and cost live in `sessions`;
  ordered role messages with a JSON `parts` array (`text`, `reasoning`,
  `tool_call`, `tool_result`, `finish`) live in `messages`. A project registry
  at the global data directory maps project paths to data directories.

- **Evidence:** `source`.

- **Upstream:** Clone `https://github.com/charmbracelet/crush.git` at
  `ce980ada68444b7591d8dfa631af7e94b2aba0b3`; see the pinned
  [initial schema](https://github.com/charmbracelet/crush/blob/ce980ada68444b7591d8dfa631af7e94b2aba0b3/internal/db/migrations/20250424200609_initial.sql),

    [project registry](https://github.com/charmbracelet/crush/blob/ce980ada68444b7591d8dfa631af7e94b2aba0b3/internal/projects/projects.go),
    and
    [data-directory resolution](https://github.com/charmbracelet/crush/blob/ce980ada68444b7591d8dfa631af7e94b2aba0b3/internal/config/load.go).
    The registry is `projects.json` next to the global config file:
    `~/.local/share/crush/projects.json` (or `$XDG_DATA_HOME/crush/`,
    `$CRUSH_GLOBAL_DATA/`) on macOS and Linux and
    `%LOCALAPPDATA%\crush\projects.json` on Windows. Timestamps are Unix seconds
    despite older schema comments claiming milliseconds; the `updated_at`
    triggers write `strftime('%s','now')`. Later migrations add
    `summary_message_id`, `todos`, `provider`, `is_summary_message`,
    `read_files`, and Prism/Hyper metadata columns. The schema was reverified
    against a live 2026-09 Crush store on 2026-09-11.

- **Usage and cost:** `sessions.prompt_tokens` and `sessions.completion_tokens`
  are cumulative session totals and `sessions.cost` is a recorded provider
  cost, with no per-request breakdown and no per-message token fields.
  Agentsview emits exactly one aggregate `session` usage event per session,
  tagged with the most recent assistant message's model, and reports no
  per-message token data. Crush
  [adds a subagent's cost to its parent](https://github.com/charmbracelet/crush/blob/ce980ada68444b7591d8dfa631af7e94b2aba0b3/internal/agent/coordinator.go#L1537-L1599)
  after a successful run, so Agentsview subtracts the cost of each child
  whose tool result is saved, down to zero. A failed run adds nothing, and its
  result starts with `Failed to generate response: `. Tokens are not added to
  the parent.

- **Agentsview:** `internal/parser/crush/crush.go` and
  `internal/parser/crush/crush_provider.go` require the `messages.parts`
  column as the format marker (the `goose_db_version` table belongs to Crush's
  vendored goose migration tool and proves nothing), expand `projects.json`
  entries into provider roots, attribute each session to the project directory
  above the store, pair `tool_result` parts into system tool-result messages
  keyed by call ID, emit `is_summary_message` rows as compact-boundary system
  messages, and fingerprint the session and message rows so same-second edits
  still invalidate freshness (`FingerprintHashRequiredForFreshness`). Watcher
  events use bounded rowid cursors over `sessions` and `messages` so work
  stays proportional to inserted rows, with a periodic reconciliation pass
  covering metadata-only edits. Raw-sync audits re-read the project registry,
  and raw snapshots carry the registry-derived project path in the database's
  logical manifest path because the database does not store it. Finite
  backfills save that project path with each resolved root and restore it on
  resume, independently of later registry additions, removal, or read/decode
  errors. New backfills reject an existing registry that cannot be read or
  decoded instead of completing with its project databases omitted. The pinned
  registry's separate `path` and `data_dir` fields were reverified on
  2026-10-02. Source row deletion is not authoritative. Crush's pinned
  [session deletion service](https://github.com/charmbracelet/crush/blob/ce980ada68444b7591d8dfa631af7e94b2aba0b3/internal/session/session.go#L138-L168)
  physically removes session messages, files, and the session row
  (reverified 2026-09-16). Raw derivation requests full content replacement
  for emitted sessions separately from membership replacement, including when
  the next snapshot is empty. Archived sessions remain active until the user
  deletes them in AgentsView. A malformed `parts` value fails that session's
  parse rather than degrading silently, matching the goose parser's policy.

## JetBrains Junie (`junie`)

- **Format:** Junie CLI stores one append-only `events.jsonl` stream per session
  below `${JUNIE_HOME:-~/.junie}/sessions/<session-id>/`. The sibling
  `sessions/index.jsonl` contains `sessionId`, `createdAt`, `updatedAt`,
  `projectDir`, `taskName`, and `status` summary records. Event records use a
  polymorphic `kind` discriminator and a producer-added `timestampMs` Unix
  millisecond field.

- **Evidence:** `no-public-source`.

- **Upstream:** The first-party
  [Junie CLI Quickstart](https://junie.jetbrains.com/docs/junie-cli.html),
  [slash-command reference](https://junie.jetbrains.com/docs/slash-commands.html),
  and
  [JetBrains Marketplace listing](https://plugins.jetbrains.com/plugin/26104-junie-the-ai-coding-agent-by-jetbrains)
  were searched 2026-09-24; no public persistence source or authoritative
  event schema was found. Use the public
  [Linux amd64 archive for release 2285.4](https://github.com/JetBrains/junie/releases/download/2285.4/junie-release-2285.4-linux-amd64.zip)
  to reproduce this entry. Its `junie-app/lib/app/junie-release-2285.4.jar`
  has SHA-256
  `e7f7fdccb50ca32981c58f671ed60622f29790f4fa9f65d5b9644f8624b7b75a`. Storage
  paths, index replacement, model usage, and shared step IDs were reverified
  from this artifact on 2026-09-28. Extract the jar with `jar xf`, read
  `agent-skills/junie-cli-docs/junie-cli-user-disk-storage.md`, and inspect
  `com.intellij.ml.llm.matterhorn.ej.app.cli.standalone.tui.app.state.SessionStore`,
  `SessionSummary`, `SessionEvent`,
  `org.jetbrains.a2ux.api.LlmResponseMetadataEvent`, and
  `org.jetbrains.a2ux.api.ModelUsage` with CFR 0.152 or `javap -p -c`. The
  bundled storage document defines `JUNIE_HOME`; `SessionStore` bytecode
  defines `sessions/index.jsonl`, `sessions/<sessionId>/events.jsonl`, and the
  timestamp append. `SessionStore` atomically replaces the complete index
  rather than appending changed rows, so the filesystem event does not
  identify which summary row changed.

    The initial investigation used an installed CLI 26.7.13 jar with the same
    filename and SHA-256
    `51548cbe893b5e69e53ff49d5deaa1aa0ac6ebff8017b4ffc228a41681811323`. Its
    distribution archive was not recorded, so the reason for the different bytes
    is unknown. That hash is historical evidence; use the public Linux artifact
    above for reproduction. The initial producer serializers generated
    representative `UserPromptEvent`, `UserResponseEvent`,
    `UserAsyncResponseEvent`, `SessionTitleSetEvent`, and nested
    `SessionA2uxEvent` records.

    Decompile `com.intellij.ml.llm.matterhorn.a2ux.server.steps.StepEventData`
    with CFR 0.152: `post` emits `MarkdownBlockUpdatedEvent` for `details`, but
    emits `ResultBlockUpdatedEvent` instead when `result` is set. Both use the
    same `stepId`. `JunieSessionSteps.post` also keys active blocks by `stepId`,
    rather than event kind.

- **Conversation mapping:** `UserPromptEvent` prefers `presentablePrompt` over
  its internal prompt. Synchronous and asynchronous user-response events
  become user messages. History committed, dropped, and failed records
  reconcile queued prompts by `requestId`. Nested A2UX
  `MarkdownBlockUpdatedEvent` and `ResultBlockUpdatedEvent` records become
  assistant messages; repeated block updates replace the prior content with
  the same `stepId`, so active streaming text remains visible without
  duplicating the final answer. A result replaces earlier markdown for that
  step, matching the producer's block model; markdown with a different step ID
  remains a separate message. The index supplies session creation and update
  times; events supply message times. Tool calls, tool results, and file edits
  are not imported. AgentsView counts and skips malformed event lines,
  including truncated JSON and records over its 64 MiB limit. It keeps messages
  on either side of a skipped record. If an oversized record leaves no
  recoverable messages, sync preserves any archived transcript. A record over
  the limit in `index.jsonl` still invalidates the entire snapshot and leaves
  the cached index intact. When the index is absent, both full and direct
  session syncs remove cached index metadata and use event data.

- **IDE boundary:** The JetBrains ACP registry and local `junie-chronicles.csv`
  files were inspected on 2026-09-24. Chronicles contain project edit
  activity, not conversations, and no separate IDE transcript source was
  found. This provider therefore ingests the shared Junie CLI `SessionStore`
  only. It does not claim support for IDE-only conversations until JetBrains
  exposes a reproducible conversation artifact.

- **Usage and cost:** Nested A2UX `LlmResponseMetadataEvent.modelUsage` records
  persist the model, producer-reported USD cost, uncached input, cache-read,
  cache-creation, and output tokens for each model response. Agentsview emits
  one aggregate usage row per record and uses the producer-reported cost
  rather than catalog pricing. `SessionCostTrajectorySnapshotEvent` totals and
  `completion.taskCostUsd` overlap those response records, so they are not
  emitted separately. An invalid reported cost rejects the session parse,
  matching the Goose policy; it is not silently replaced with zero or an
  estimate.

- **Agentsview:** `internal/parser/junie/junie.go` and
  `internal/parser/junie/junie_provider.go` discover only direct
  `sessions/<session-id>/events.jsonl` members, use content hashing for
  freshness, normalize final messages and model usage, and treat discovery as
  authoritative for provider membership. Missing roots do not block discovery
  in other configured roots. A corrupt index keeps its last complete cached
  snapshot and does not block healthy roots. Without a cached snapshot, that
  root's sessions wait for a valid index; their archived data remains intact.
  Direct session lookups and index watcher updates still report invalid
  indexes. With an in-memory baseline, index watcher events select only
  changed sessions. A fresh engine selects every session listed in the index.
  Remote delta imports create a fresh planning engine each time, so an index
  change re-hashes all listed transcripts even if only one summary changed.
  The local daemon's startup sync establishes its baseline first. Failed
  metadata-only updates recover on the next full sync (normally within 15
  minutes) or transcript write. Direct session lookups refresh metadata
  without consuming the watcher baseline, including ID-only and unsuccessful
  lookups. Reverified 2026-11-11 against two-session metadata edits and
  metadata-only reconciliation fixtures: full and scoped discovery use shared
  preparation for selected roots. Descendant scans refresh their active index
  snapshot without acknowledging pending metadata changes for other sessions;
  whole-root discovery still establishes the watcher baseline.

## fx (`fx`)

- **Format:** Schema 4 `session.json` holds the title, workspace, model, and
  timestamps. `events.jsonl` stores version 3 frames. The
  [event union](https://github.com/vercel-labs/fx/blob/b9ca60d0102cf84cea061456c41206f66149b311/src/core/session/session_event.zig)
  defines prompts, replies, steering, tool calls and results, interruptions,
  and context checkpoints. Larger results use plain `.txt` filenames in
  `tool-results/`, capped at 16 MiB with a truncation notice. AgentsView uses
  regular UTF-8 files in a real directory whose length matches `stored_bytes`
  or reaches the cap. Symlinked directories and Windows reparse points keep
  the preview. Other artifacts keep the stored preview, up to 4 KB. Only
  assistant replay records supply historical model and provider identities.
  Tool calls share them when attached to that assistant row; separate
  tool-call rows and interrupted text leave those identities unknown.
  [Provider IDs](https://github.com/vercel-labs/fx/blob/b9ca60d0102cf84cea061456c41206f66149b311/src/core/config/model_provider.zig)
  are strings for built-in providers or objects with `name` and `binding`
  for configured providers. Model names retain publisher prefixes for pricing.
  Skill names percent-decode the location leaf.
  [Built-in tools](https://github.com/vercel-labs/fx/blob/b9ca60d0102cf84cea061456c41206f66149b311/src/builtins/tools.zig)
  define the native names mapped to shared tool categories, including
  `grep_files` as Grep and `glob_files` as Glob.
  [Context compaction](https://github.com/vercel-labs/fx/blob/b9ca60d0102cf84cea061456c41206f66149b311/src/core/session/session_log.zig)
  appends a `context_checkpoint` frame and preserves earlier messages.
  [Log-size compaction](https://github.com/vercel-labs/fx/blob/b9ca60d0102cf84cea061456c41206f66149b311/src/core/session/session_compaction.zig)
  copies unchanged frames verbatim and moves oversized inline file snapshots
  to artifacts before atomically replacing the log. Every change reparses the
  complete transcript.
  [Child state](https://github.com/vercel-labs/fx/blob/b9ca60d0102cf84cea061456c41206f66149b311/src/core/subagent/child_state.zig)
  records `subagent/owner.json` with `parent_id`. AgentsView imports that
  link as a child session.
  [Session layout](https://github.com/vercel-labs/fx/blob/b9ca60d0102cf84cea061456c41206f66149b311/src/core/session/session_layout.zig)
  allows 1 to 255 ASCII letters, digits, dots, underscores, or hyphens in
  session and parent IDs, excluding `.` and `..` and the reserved `v2` name in
  any case.
- **v2:** fx 0.0.15 writes `v2/<id>/log.jsonl` with version 1 or 2 line
  envelopes. The
  [adapter](https://github.com/vercel-labs/fx/blob/7f2383af70984197ac29f6f5ab3240efc25f8e1c/src/core/session/session_adapter.zig)
  maps items to the legacy event payloads, renaming `turn_completed` to
  `turn_end` and `interrupted` to `interruption`. Session creation and
  settings supply workspace, title, and parent links. `$blob` payloads and
  result artifact hashes name files in `blobs/`; converted handles resolve
  through the `moved_files` map, which can follow the result lines. Missing
  tool bodies retain previews; missing message blobs fail the parse and
  preserve the archive. v2 takes precedence over a legacy source with the same
  ID. Finished items in open turns remain visible, and superseded turns are
  rolled back. Running placeholders are ignored. Complete invalid or oversized
  lines and unsupported versions reject the parse. An unterminated invalid
  final line is ignored as a torn write. fx 0.0.20 writes cumulative
  `set usage` totals; the newest value becomes one usage event dated at session
  end, using the legacy token mapping. Previously archived v1 usage is
  retained alongside v2 usage; a v1 usage file left beside a converted session
  is imported and tracked for changes. A continuation shows the stopped turn
  once: a copy replaces it, and an extending turn's repeated prompt is
  skipped. Usage and continuation markers verified against
  [v0.0.20](https://github.com/vercel-labs/fx/blob/v0.0.20/src/core/session/session_adapter.zig).
- **Evidence:** `source`.
- **Upstream:** Clone `https://github.com/vercel-labs/fx.git` at
  `b9ca60d0102cf84cea061456c41206f66149b311`. Reverified 2026-10-13. Fixtures
  were captured with fx v0.0.13. Shell result `output_delta` reverified
  2026-11-02 against
  `internal/parser/testdata/fx/parent-session/events.jsonl`. File-tool outcomes
  and completeness reverified against that capture: the frame records
  `status`, `completeness`, `provider_native`, `stored_bytes`, and
  `output_bytes` independently of the preview text. The retry fixture in
  `internal/parser/testdata/fx-retry` pairs those captured result shapes with
  controlled missing, failed, and clipped outcomes.
- **Usage and cost:**
  [Session usage](https://github.com/vercel-labs/fx/blob/b9ca60d0102cf84cea061456c41206f66149b311/src/core/session/session_usage.zig)
  stores cumulative per-model totals in `usage-v2.json` under
  `snapshot.models`. fx removed the file at
  [bc968ad](https://github.com/vercel-labs/fx/commit/bc968ad),
  [vercel-labs/fx#1226](https://github.com/vercel-labs/fx/pull/1226), so only
  older sessions have it. Input includes cache reads and writes. AgentsView
  subtracts those tokens from fresh input and prices the separate token counts
  from its catalog. Each model entry's `total_cost` is the Vercel AI Gateway
  charge
  ([gateway client](https://github.com/vercel-labs/fx/blob/b9ca60d0102cf84cea061456c41206f66149b311/src/gateway/client.zig#L3359)),
  and 0 for Codex and Grok subscription runs. Agentsview keeps it as a
  recorded cost (data version 176) only when `snapshot.billing` is `complete`,
  the same condition fx uses before it reports a cost; it prices the model's
  usage only when the catalog has no rate. Reverified 2026-11-11. Cumulative
  totals leave peak context unknown. Usage dates use the earlier of the latest
  transcript event and the usage file's modification time, falling back to the
  latest event or session start when the modification time is unavailable.
  Optional counts can be null, which AgentsView treats as unknown with zero
  tokens.
- **Agentsview:** Sessions require schema 4. Event frames support schemas 1 to
  3, usage envelopes and owner markers schema 1, and usage snapshots schema 3.
  Unsupported session, event, or owner versions skip the source. Encrypted
  reasoning is excluded. Changes to `session.json`, `usage-v2.json`,
  `subagent/owner.json`, or `tool-results/` refresh their owning transcript.
  Tool-result entry names, sizes, modes, and modification times contribute to
  freshness, including files restored after import. This suffices because fx
  names result files by content hash, as defined by the
  [result store](https://github.com/vercel-labs/fx/blob/b9ca60d0102cf84cea061456c41206f66149b311/src/core/session/result_store.zig).
  Retention sizing charges each tool-result artifact reference up to the
  read cap. Companion content hashes detect equal-length rewrites. A torn
  final line without a newline is ignored. Empty events and null known event
  types fail parsing; unknown event types and sibling fields are skipped. Two
  known event types in one object fail parsing. JSON fields match
  case-sensitively; unknown object fields are ignored. Other invalid frames
  fail parsing, preserving the stored session for retry. Malformed,
  mismatched, duplicate-model, unsupported-version, or unreadable usage is
  skipped with a log while the transcript imports. Unreadable usage contributes
  a stable fingerprint marker so restoring access triggers a reparse. Tool
  results and status attach to calls without separate transcript rows. For
  Friction Log retry links, data version 222 marks the result source only for
  local `read_file` and `edit_file` calls with a unique valid call identity,
  valid JSON arguments, and a single matching explicit success or failure. The
  complete nonempty text must fit in the recorded preview and match both byte
  counts. Sidecar-only text, ambiguous events, and existing unmarked results
  stay ineligible until a source reparse supplies evidence.

## Muse Code (`muse`)

- **Format:** Muse Code writes one append-only event log per session at
  `${XDG_DATA_HOME:-~/.local/share}/muse/sessions/YYYY/MM/DD/<session-id>/session.jsonl`.
  The date is the local creation date. Subagent, reminder, and verifier runs
  log to `<session-dir>/subagent/<child-id>/session.jsonl`. Only one level of
  subagent has been observed. Each line is an envelope with
  `stream.{kind,id}`, a contiguous `sequence`, `recorded_at` in Unix
  microseconds, `payload_type`, and `payload`. A `retained_frame` line wraps
  several envelopes as JSON-encoded `children[].record_json` strings. A
  `retained_marker` line stands in for an omitted live-only record and carries
  no content. The conversation is the `runtime.session` records with
  `payload.kind` `run`: `started` (with a `prompt` for a user turn),
  `model_response_created`, `reasoning_summary_committed`,
  `assistant_message_committed`, `assistant_tool_calls_committed` (`args` is a
  JSON-encoded string), `tool_result_batch_committed` (failures are text
  starting `tool failed: `), and `model_completed`. Session facts come from
  `runtime.session.metadata`, `runtime.session.route_facts`,
  `session.workspace_branch.observed`, `session.name.changed`, and
  `run.model.configured`. The session directory also holds `tool-outputs/`,
  `approval-review/` logs, SQLite side stores, and lock files; the data root
  holds a `session-index.db` and a derived `sessions/.msp-view-v1/` cache.
- **Evidence:** `no-public-source`.
- **Upstream:** Muse Code is distributed as a closed binary. Meta's
  [Muse Code documentation](https://dev.meta.ai/docs/muse-code) and the
  [Muse Session Protocol schema](https://github.com/meta-models/muse-code-sdk/blob/a0c8611b382584eb5091942b477f30e92e1c8d18/schema/msp/stable/msp.schema.json)
  were searched 2026-10-13; neither documents the on-disk log. The record
  shapes come from independent readers and captures: a sanitized real Muse
  0.2.1 capture in
  [session-migrate](https://github.com/xhluca/session-migrate/blob/a3b0fae4a38bbe0c0c89876f2f2ee6ee0ad154c4/tests/native_corpus/v1/sources/muse/0.2.1/portable-rich/native/session.jsonl),
  observations of a Muse 1.4.2 install and its bundled `read-session` skill
  in
  [doubleagent](https://github.com/seanthegeek/doubleagent/blob/b94564f88681e6ef839b5bb06eceb54d126b4be8/analyzer/research/muse-code.md),
  the usage readers in
  [tokscale](https://github.com/junhoyeo/tokscale/blob/bd62b8c4e07269e5314fac06c6d23262dc714633/crates/tokscale-core/src/sessions/muse.rs)
  and
  [CodexBar](https://github.com/steipete/CodexBar/blob/848096328b61b9d20959d41185d972af98474209/Sources/CodexBarCore/Providers/Muse/MuseLocalUsageReader.swift),
  and the transcript reader in
  [agent-session-kit](https://github.com/AstroQore/agent-session-kit/blob/d0cc5355aa3ec8a841aaf92edffbdcdeb06fd086/implementations/swift/Sources/AgentSessionKit/Sessions/MuseSessionAdapter.swift).
  The capture shows the ordering this parser depends on: a response's
  `model_response_created` comes first, `model_completed` follows its text,
  and a tool-only response logs `model_completed` before its tool calls. A
  Muse 1.4.7 install checked 2026-10-14 matched that ordering in all 17
  `model_completed` records, had `reasoning_tokens` at or below
  `output_tokens` in each, and had no subagent nested inside another.
  `internal/parser/testdata/muse/` is a synthetic fixture written for these
  tests in those shapes.
- **Usage and cost:** Only `model_completed` usage is counted. The same step
  repeats in `goal_usage_attribution`, a parent's `workflow_child_lifecycle`
  events roll up its children's logs, and `resource_usage_sampled` reports CPU
  and memory, so all three are ignored. `input_tokens` includes cached tokens
  (Meta prices cached input as a discounted part of the prompt), so AgentsView
  stores uncached input as
  `input_tokens - cache_read_tokens - cache_write_tokens`, falling back to
  `cached_tokens` when `cache_read_tokens` is absent. `output_tokens` already
  includes `reasoning_tokens`, which is kept as a breakdown on both message
  usage and usage events. Usage attaches to the assistant message of the
  response that was open when it arrived. A live log read between a tool-only
  response's usage and its tool calls stores that usage as a standalone usage
  event keyed by its `sequence`; the next parse moves it onto the reply. Usage
  with no open response, or a second record for the same response, also
  becomes a standalone event, but neither has appeared in a real log. Muse
  records no cost. Bare Muse Spark ids match both the `meta/` and
  `openrouter/meta/` LiteLLM rows, so fixed pricing aliases send them to the
  `meta/` rows; `muse-wonder-1.0` is absent from the snapshot and uses a
  supplemental row. Both match Meta's
  [published rates](https://dev.meta.ai/docs/pricing-rate-limits), checked
  2026-10-13. `-internal` model ids have no published rate and stay unpriced.
  Approval-review usage (`automated_review_completed` and the
  `approval-review/` logs) is not counted.
- **Agentsview:** `internal/parser/muse/muse.go` and
  `internal/parser/muse/muse_provider.go` discover only the date tree and
  `subagent/<child-id>` chains, so `tool-outputs/`, `approval-review/`, and
  `.msp-view-v1/` are never read. Each log is its own session with ID
  `muse:<directory-name>`. Records from other streams mirrored into a parent
  log are skipped. A subagent log links to the session whose `subagent/`
  directory holds it and inherits that session's workspace, which subagent
  logs omit. A subagent's first prompt is the parent's instruction and is
  shown as its user turn. Automatic session names such as `quiet-lyra` are
  ignored; a name with any other `source` becomes the session name. Task
  events, `runtime.user_intent.*`, and bookkeeping events are skipped. Rewind
  and fork records, compaction checkpoints, and mid-run steering prompts have
  not been observed in a published log and are not rendered.
  `session-index.db` is not read.

## Muse Personal (`muse-personal`)

- **Format:** Meta's personal assistant writes version-1 transcripts under
  `~/agents/agent-<uuid>/sessions/<session-uuid>.jsonl`, with an optional
  sibling `sessions.json` index. This is a different product and persistence
  format from Muse Code. The first record is `session_header` with `version`,
  `session_id`, `agent_id` and RFC 3339 `created_at`. Each `item` has a
  non-negative integer `seq`, open-ended `source`, RFC 3339 `created_at` and
  typed `item`. Supported variants are `message`, `message_parts`, `thinking`,
  `commentary_text`, `function_call` and `function_call_output`. Output
  `metadata` is an optional JSON string. `compaction_checkpoint.created_at` is
  integer Unix epoch seconds; its summary is visible and its nested
  `details_json` history is opaque. The version-1 index has a `sessions` array
  with identity, timestamps, transcript path, sequence-space counts and
  optional context-window snapshots. Unknown index keys are ignored. Its
  `transcript_path` is never a filesystem authority.
- **Evidence:** `no-public-source`.
- **Upstream:** Meta documentation was checked 2026-11-02. Searches of Meta's
  public product and developer documentation did not locate this persistence
  schema. The [Muse product page](https://ai.meta.com/muse/) identifies the
  personal assistant only; it is not format evidence. Muse Code's public SDK
  schema does not describe these files. Shapes were independently checked
  against two private byte-preserved native captures on 2026-11-02: 7 and 92
  items, 1 and 27 call/output pairs, and one compaction. These captures are
  not repository fixtures. `internal/parser/testdata/muse_personal/` contains
  only developer-authored synthetic examples; their six transcript/index
  SHA-256 hashes were checked against the synthetic source packet on
  2026-11-02. The captures confirmed out-of-order physical writes for late
  finalized thinking, output records without metadata and additional unknown
  index keys.
- **Usage and cost:** None emitted. `context_window_usage` is a context
  snapshot, not per-message usage. Internal `model_id` is not exposed as a
  public model name. Titles remain unknown, and the format has no structured
  parent field; see run classification for the derived subagent parent link.
- **Run classification:** every `item` line carries a top-level `source`; the
  header has none. A private check of all 3,939 transcripts from one Muse
  Personal installation on 2026-11-25 found `source` on every item line.
  Classified by the first user-role item's `source`: `scheduler.cron`,
  `runtime.action`, `runtime.self_improvement`, `runtime.feed` and
  `runtime.proactivity` covered 3,536 sessions; `runtime.browser_input` (88),
  plain-`runtime` subagent envelopes (128) and plain-`runtime` delegated
  assignments (82) covered 298; 100 stayed interactive; five had no user item.
  None of the first two groups was a conversation. The delegated assignments
  have `Carry out this assignment end to end, then report the result.` (45) or
  `## Task and updates` (37) as their whole first line; every user item in
  them is stamped `runtime`, and none carries chat context, voice items or a
  parent reference. Conversations open with plain `runtime`, a voice source
  such as `runtime.voice_audio`, or `runtime.onboarding`. Plain `runtime` also
  opens subagent runs, whose first user item opens with a `[Subagent Context]`
  envelope. Its first line had one shape in all 128:
  `[Subagent Context] You are running as a subagent (depth N/M); your completed results are delivered to your parent agent automatically, so do not busy-poll for status.`
  The check found no structured parent field: every header had `session_id`
  equal to `agent_id`. Envelope fields sit one per line as `- Field: value.`
  after the opening line. All 128 subagent envelopes carried
  `- Requester agent id: <UUID>.`, and every one named an existing session.
  The envelope's `Your session` field named the run itself in only 87 of 128,
  so it is not used. `runtime.browser_input` runs and delegated assignments
  carry no parent reference. Context items such as
  `runtime.skill_invalidation` and `runtime.chats` can come first with a
  different role, so the first item is not the signal. Scheduled runs can
  receive injected user items, such as approvals (half of the 1,520
  `scheduler.cron` sessions had two user items), so message count does not
  separate them from conversations.
  `internal/parser/testdata/muse_personal/sources/` holds one synthetic sample
  per first-user source; none is a capture.
  `TestMusePersonalSessionKindUsesFirstUserItem` covers sessions with no user
  item and other edge cases inline.
- **Agentsview:** `internal/parser/muse/muse_personal.go` and
  `internal/parser/muse/muse_personal_provider.go` require UUID layout and
  matching version-1 header identity. Recognized future transcript versions
  and duplicate session identities leave discovery incomplete so they cannot
  authorize raw custody tombstones. Sessions use `muse-personal:<session_id>`.
  Visible assistant commentary participates in dialogue search and export. The
  first user item, in sequence order, classifies the session. Scheduled and
  upkeep sources are stored as `session_kind` `muse-background` and count as
  automated at any message count. `runtime.browser_input`, plain-`runtime`
  sessions whose first line is one of the two assignment openers and
  plain-`runtime` subagent envelopes are stored as `non-interactive`, which
  makes them Subagent workers. A subagent envelope needs the whole banner as
  its first line. The envelope is that line plus the `- Field: value.` lines
  after it. When its `- Requester agent id:` lines name exactly one other
  session, the run links to it as its parent; otherwise the worker stays
  parentless. All other sessions keep an empty kind. Items are sorted by
  sequence before pairing; ties keep physical order. Only byte-identical
  same-sequence records are deduplicated. A checkpoint is anchored after the
  highest preceding physical item sequence; it does not replay nested history
  or discard previous rows. Outputs attach only to a unique preceding
  unmatched call ID; sequential reuse works, ambiguity leaves outputs
  unpaired. Source/sequence occurrence provenance distinguishes retained rows.
  Unknown variants retain a bounded sanitized type marker even when their body
  fields have unfamiliar JSON shapes; their bodies stay raw-only. Unknown
  records accept the RFC3339 and integer epoch-second timestamp shapes already
  used by known records. Null or invalid record timestamps count as malformed.
  File parts retain inert recorded references. Thinking signatures, output
  metadata, checkpoint details and context snapshots stay in raw custody. An
  unterminated final line defers publication. Raw capture includes the
  original transcript and regular index, even when the index version cannot
  enrich the session. Reverified against synthetic fixtures on 2026-11-10:
  index freshness uses the matching session ID, agent ID and normalized creation
  instant, with update timestamps in row order (the first eligible row extends
  end time). Each verified index generation is decoded once per sync pass.
  Arrival, edits and removal refresh only affected session projections;
  unrelated fields, whitespace and sibling rows do not force replacement. The
  complete index remains in raw custody, including malformed or opaque bytes.
  Local and hosted parsing use the same provider; logical hosted paths remain
  stable across generations. Nonregular transcripts are rejected before
  opening; unreadable owned directories and observed cancellation cannot
  authorize a complete discovery or replacement. An unfinished header also
  defers parsing and makes discovery nonauthoritative until the rewrite
  completes.

## Rovo CLI (`rovo`)

- **Format:** Rovo CLI keeps one folder per session under
  `~/.rovo/sessions/<session-id>/`; the Rovo Dev CLI it replaces used
  `~/.rovodev/sessions/`. `session_context.json` is rewritten whole every
  turn. It holds a Unix-seconds `timestamp`, `workspace_path`, `prompts` (the
  text the user typed), the title in `deps.artifacts["metadata.json"]`, and
  `message_history`, which is pydantic-ai's message serialization.
- **Evidence:** `source`.
- **Upstream:** Rovo's own code is not public. Release 202612.18.1 bundles
  `pydantic_ai_slim` 1.96.1, so the source cited here is that public library.
  Clone `https://github.com/pydantic/pydantic-ai.git` at
  `c5a0bbaa7e1d2ed19bbf580e0bee0e8720c58ea6` (tag `v1.96.1`) and read
  [`messages.py`](https://github.com/pydantic/pydantic-ai/blob/c5a0bbaa7e1d2ed19bbf580e0bee0e8720c58ea6/pydantic_ai_slim/pydantic_ai/messages.py)
  and
  [`usage.py`](https://github.com/pydantic/pydantic-ai/blob/c5a0bbaa7e1d2ed19bbf580e0bee0e8720c58ea6/pydantic_ai_slim/pydantic_ai/usage.py).
  The launcher written by the
  [installer](https://acli.atlassian.com/plugins/rovodev/install) reads both
  folders. Other shapes were counted on 2026-12-26 in one machine's 1,599
  recorded sessions, without copying content. The repository fixture is
  synthetic.
- **Conversation mapping:** Rovo sends reminders, iteration counters and
  tool-returned images as `user-prompt` parts, so only a part whose text is in
  `prompts` is a user message; the rest are system messages. `outcome` sets a
  tool result's status and is absent before about October 2026. A
  `retry-prompt` with a `tool_name` is that call's errored result. Results
  that are objects or lists are kept as JSON text. `compaction` parts become
  compact boundaries; the document keeps the earlier messages.
- **Usage and cost:** `input_tokens` includes cache reads and writes (true of
  all 55,491 Anthropic responses with a provider breakdown), so both are
  subtracted to get uncached input. Releases before pydantic-ai 1.0 wrote
  `request_tokens` and `response_tokens` with no cache split. The session
  total `usage` is not read: it includes subagent and compaction requests that
  no stored response records.
- **Agentsview:** `internal/parser/rovo/` imports each session as
  `rovo:<session-id>` and replaces its messages on every parse. Subagent
  histories are not imported. Rovo CLI copies Rovo Dev sessions under the same
  id (471 were in both folders), so the first configured root that holds an id
  wins, even when a pass covers only some roots. If that copy is deleted, a
  shorter copy does not replace the archived messages.

[evener-source-1]: https://github.com/prime-radiant-inc/evener/blob/da7c06396c9848abfae362dcffce3861a6a0c95a/agent/transcript/transcript.go
[evener-source-2]: https://github.com/prime-radiant-inc/evener/blob/da7c06396c9848abfae362dcffce3861a6a0c95a/agent/schema/turn.go
[evener-source-3]: https://github.com/prime-radiant-inc/evener/blob/da7c06396c9848abfae362dcffce3861a6a0c95a/llm/types.go
[evener-source-4]: https://github.com/prime-radiant-inc/evener/blob/da7c06396c9848abfae362dcffce3861a6a0c95a/agent/schema/snapshot.go
[evener-source-5]: https://github.com/prime-radiant-inc/evener/blob/da7c06396c9848abfae362dcffce3861a6a0c95a/agent/fork.go
[grok-subagent-resume]: https://github.com/xai-org/grok-build/blob/d71f6e0c1f5acc5469e503e192fe14824e6f8c90/crates/codegen/xai-grok-shell/src/agent/subagent/mod.rs#L1180-L1195
[omo-configuration-paths]: https://github.com/code-yeongyu/senpi/blob/b50f58c8a21b0e94b12c4269a9a8c608e03d308c/packages/coding-agent/src/config.ts
[omo-session-manager]: https://github.com/code-yeongyu/senpi/blob/b50f58c8a21b0e94b12c4269a9a8c608e03d308c/packages/coding-agent/src/core/session-manager.ts
[pi-scoped-retries]: ../configuration.md#sync-behavior
