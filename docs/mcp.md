---
last_edited: 2026-12-30
title: MCP Server
description: Connect assistant clients to your AgentsView session history with MCP
---

Use `agentsview mcp` to run a
[Model Context Protocol](https://modelcontextprotocol.io) server for your
session archive. From any MCP-capable assistant, you can search past sessions,
preview a session before opening it, read message slices, search raw content,
inspect tool calls and edited files, view activity, tool use, and quality
signals, compare token usage, break down one session's cost, and search the
AgentsView guides without leaving your chat.

MCP tool results warn you when the archive is stale during a full parser
rebuild.

## When to use it

Machine filters accept exact IDs, aliases, comma-separated ID or alias lists, or
a unique full display label. A valid 32-hex installation ID takes precedence
even when it has no stored sessions. If you pass an unknown or ambiguous name,
the server returns an error with valid choices.

Connect the MCP server when you want your coding assistant to answer questions
like these:

- "Have I solved this error before?"
- "Find prior sessions in this repository about the deploy pipeline."
- "Open the relevant messages around this search hit."
- "Which sessions changed `internal/server/routes.go`, and what did they run?"
- "Summarize recent token usage for this project."
- "Why did yesterday's most expensive session cost so much?"
- "How much agent time and cost did this week take, and where did agents
  struggle?"

MCP tools never edit or delete session history. When you look up a session the
server hasn't indexed yet, such as one started a few minutes ago, the server
indexes it from its transcript on disk first, the same way a sync would. A
server started with `--no-sync` skips this and returns "session not found".

When a call includes an unknown argument, its error lists the accepted
arguments.

Each tool declares read-only, non-destructive, and idempotent hints to help
clients classify calls, though those hints do not authorize access. The
read-only hint stays even though a lookup may index a new session, because that
adds only what AgentsView's own sync would add. `search_content` and
`query_recall` declare open-world hints because their semantic search modes can
send queries to your configured embedding provider, and
`get_session_file_references` does the same because it queries your configured
Docbank service. All other tools advertise a closed environment of archived data
and bundled guides.

### Discover running HTTP listeners

To list HTTP MCP listeners started by this version of AgentsView, run
`agentsview mcp status --json`. It reads local runtime records without starting
a server. Each entry includes `transport`, `url`, `pid`, `backend_url` when
known, and `token_path` when the listener requires a bearer token. The status
output never prints the token itself, so read it from that private file instead.

For wildcard binds, the reported URL uses loopback (`127.0.0.1` for IPv4 or
`::1` for IPv6) so local clients can connect. Other bound addresses appear as
configured.

After startup, a listener publishes its actual bound port (including when you
start it on port zero) and removes its record during orderly shutdown. Status
omits records for listeners it can confirm have exited. A listener whose PID
AgentsView can't check, such as one on the host seen from a container, stays
listed, marked `unchecked` in text and `"pid_unchecked": true` in JSON. Stdio
sessions are not listening endpoints and never appear in this list. An empty
JSON list means AgentsView found no HTTP listeners in its configured data
directory.

## Quick Start

For local desktop MCP clients, configure the server over stdio:

```json
{
  "mcpServers": {
    "agentsview": {
      "command": "agentsview",
      "args": ["mcp"]
    }
  }
}
```

Restart or reload your MCP client after adding the entry. Once connected, your
client sees these tools:

| Tool                          | Purpose                                                                                                   |
| ----------------------------- | --------------------------------------------------------------------------------------------------------- |
| `search_sessions`             | Full-text search across recorded sessions                                                                 |
| `list_sessions`               | List recent or filtered sessions                                                                          |
| `resolve_project`             | Resolve a working directory to its project and the `project_key` that scopes other tools                  |
| `get_session_overview`        | Fetch metadata, a message preview, and whether the session may still be working                           |
| `get_compaction_summaries`    | Read compaction summaries for one or more sessions                                                        |
| `get_messages`                | Read paginated message bodies from one session                                                            |
| `get_memory_status`           | Report archive, lexical, semantic, and source readiness                                                   |
| `search_content`              | Substring, regex, terms, semantic, or hybrid search over session text                                     |
| `get_usage_summary`           | Aggregate token and cost usage                                                                            |
| `get_session_usage`           | Show one session's tokens and cost by model and by request                                                |
| `list_recall`                 | List Recall entries, optionally changed or created since a time, when the backend supports Recall queries |
| `query_recall`                | Search extracted Recall entries when the backend supports Recall queries                                  |
| `get_session_file_references` | Find retained image bytes in Docbank, including prior versions and trash                                  |
| `get_tool_calls`              | List tool calls, inputs, result sizes, and optional result text                                           |
| `get_recent_edits`            | Find which sessions edited a file, newest edit first                                                      |
| `get_recent_reads`            | Find which sessions read a path, newest read first                                                        |
| `get_session_commits`         | List Git commits linked to one session                                                                    |
| `get_commit_sessions`         | Find sessions linked to each Git commit SHA or prefix                                                     |
| `get_child_sessions`          | List the sub-agent and fork sessions started from one session                                             |
| `compare_usage`               | Compare token usage and cost between two models or two projects                                           |
| `get_activity_report`         | Report agent time, sessions, and cost for a day, week, month, or range                                    |
| `get_tool_usage`              | Count tool calls by category, agent, and tool name                                                        |
| `get_skill_usage`             | Count skill calls and sessions by skill and track usage over time                                         |
| `get_quality_signals`         | Show health grades, outcomes, failures, and example sessions                                              |
| `get_term_trends`             | Legacy term-frequency counts over time, kept for agent harnesses                                          |
| `agentsview_skills`           | List and read the bundled conversation-history guide                                                      |
| `search_docs`                 | Search the AgentsView guides bundled with this version                                                    |
| `get_friction_digest`         | Read a dated Friction Log digest as Markdown or the summary object                                        |
| `list_friction_patterns`      | List recurring friction patterns ranked by occurrences                                                    |
| `list_friction_error_groups`  | Rank groups of current tool failures by call count                                                        |

You can pass a plain UUID to any session tool. If an ID is ambiguous, the tool
lists up to five matches; if you pass a trashed exact ID, the tool reports it as
missing. Remote raw ID lookup requires server API version 29 or later.

`get_compaction_summaries` accepts either `session_id` or an RFC3339
`active_since` timestamp. Ambiguous older Evener labels appear separately with
their session ID and ordinal. With `active_since`, you can narrow the results:

- Set `include_automated`, `include_one_shot`, or `include_children` to `false`
  to skip those sessions. All three default to `true`.
- Pass `exclude_labels` to skip sessions with any of the exact labels in the
  array. AgentsView applies this filter after fetching the session page.
- Set `latest_only` to `true` for the newest valid summary per session.
- The default JSON budget is 12,000 bytes. Set `max_bytes` to change it or use
  `0` for no limit. The tool returns whole sessions in order and sets
  `truncated` if the page exceeds the budget. It always keeps the first session
  with summaries, even if that takes the result over budget. Sessions with only
  ambiguous labels use the remaining space. Dropping their labels sets
  `truncated` but does not add their IDs to `omitted_sessions`.

`limit` counts sessions before label exclusions (0 uses the default 20, max
100). `next_cursor` advances past the entire page, including `omitted_sessions`.
Read those IDs individually with `session_id`. When you resume with `cursor`,
keep the same `active_since` and filters, even if a page has no summaries.

When your backend stores the Friction Log, the server also exposes
`get_friction_digest`, `list_friction_patterns`, and
`list_friction_error_groups`. These tools are outside the `memory` profile.
`get_friction_digest` returns the latest digest by default, or you can pass
`date` (YYYY-MM-DD) and `format` (`markdown` or `summary`).
`list_friction_patterns` accepts `kind`, `since`, and `limit` (default 20, max
100). When more patterns remain, pass the returned `next_cursor` as `cursor`
with the same filters to get the next page. Each returned pattern includes its
linked [Kata](/docs/kata/) issue as `issue`, or explains why automatic filing
has not linked it in `filing`. `list_friction_error_groups` returns current
error groups with call and session counts and the most recent failed call's
location. Set `session_id` to count only calls in that session. `limit` accepts
1–100 and defaults to 20 when omitted or out of range. Daemon-backed reads of
error groups require API version 74 or later. These tools report
[Friction Log](/docs/configuration/#friction-log) heuristics rather than ground
truth.

With `list_sessions`, you can filter by `labels` (every listed label must
match), `model` (an exact model name recorded on a session's messages or usage
events; matched over the whole session, while date filters select by session
activity; each row lists its `models`), `include_children` (also return subagent
and fork sessions, each matched on its own models), and `pr` (`owner/repo`,
`owner/repo#123`, or `github.com::owner/repo#123`). Each returned row includes
the session's labels, parent session, up to three pull request links, and
`pull_request_count`. The `pr` filter checks all links. To read every link, call
`get_session_overview` and pass `pull_requests_next_cursor` back as
`pull_requests_cursor` until the response has no next cursor. The overview
previews up to 350 characters per message. If it cuts the opening message, it
sets `first_message_truncated`. It sets `truncated` on each shortened recent
message. Use `get_messages` to read the rest. For details, see
[labels](/docs/session-api/#agentsview-session-label) and
[pull request links](/docs/session-api/#pull-request-links). The response sets
`models_available` to `false` when the upstream server predates model reporting,
so an empty `models` list there means unknown. Connection instructions use the
`pr` filter before `search_content` finds references in tool results.

`resolve_project` takes an absolute `cwd`, usually the agent's working
directory, and returns `project`, `project_key`, `source`, and `has_sessions`. A
linked Git worktree resolves to its repository's project, and a project mapping
rule on this machine takes precedence. Pass `project_key` to `list_sessions`,
`search_sessions`, or `search_content` instead of guessing a `project` name from
a directory; the two cannot be combined. The path is read on the machine that
owns the archive, so a daemon on another machine or a read-only mirror refuses
the call. An HTTP listener that requires a bearer token, because it binds a
non-loopback address or `require_auth` is set, does not offer the tool, since
its callers may be on another machine. The tool is not part of the `memory`
profile.

With Docbank and all optional tools, the full tool list is about 111.8 KB.
`TestNewServer_CatalogFitsBudget` fails if it grows past 113 KB.

Call `agentsview_skills` with `{}` to list the bundled guides, or with
`{"name":"agentsview-finding-history"}` to read the conversation-history
workflow. The guide includes one-shot sessions in its searches and leaves out
automated sessions unless you ask for them. The tool serves fixed shipped text
without reading paths, querying the archive, or executing the guide. It is
available in both profiles.

### Memory profile for clients that preload tools

Every installation route below registers the full tool list. Clients such as
Claude Code and Codex load MCP tool definitions on demand, so a longer list
costs them little. If your client puts every tool definition into the model's
context up front and you only need conversation memory, you can opt in to the
smaller `memory` profile:

```json
{
  "mcpServers": {
    "agentsview": {
      "command": "agentsview",
      "args": ["mcp", "--profile", "memory"]
    }
  }
}
```

This profile exposes `agentsview_skills`, `get_memory_status`, `search_content`,
`get_messages`, and `get_compaction_summaries`. `get_memory_status` reports the
authenticated archive backend, read-only mode, server version, lexical
availability, semantic generation coverage, and whether per-source freshness
telemetry is available. Its `ready`, `partial`, `unavailable`, or `unknown`
states come from the same provider that populates the compact `coverage` object
on every successful `search_content` response, while older remote servers report
`unknown` with an `unsupported` reason. Search replies omit semantic counts.
If the active index matches the configured model, `coverage.semantic` reports
`ready` with reason `counts_unavailable` even while indexing continues. Use
`get_memory_status` for local counts and a `partial` state when passages are
missing. Overall `coverage.status` can still be `partial`, for example when
semantic search is off.

These tools use the same schemas and backend selection as the full profile over
both stdio and StreamableHTTP. If you omit `--profile` or pass `--profile full`, you get the complete tool list above.
The `memory` profile leaves out `resolve_project`, so the recall agent searches
every project instead of scoping to the current one.

`AGENTSVIEW_MEMORY_SERVER`, `AGENTSVIEW_MEMORY_SERVER_TOKEN_FILE`, and
`AGENTSVIEW_MEMORY_PG` select the archive for either profile when you pass no
`--server`, `--server-token-file`, `--pg`, or `--local` flag. Explicit command
flags always take precedence. Setting `AGENTSVIEW_MEMORY_SERVER_TOKEN_FILE`
without a server returns an error instead of falling back to the local archive,
and PostgreSQL reads use your configured `default_pg` target. The profile only
chooses which tools the client sees.

The memory profile's tool list is about 26.0 KB, and the same test holds it
under 26.2 KB.

### Choose an installation route

| Route                       | Clients               | What you get                                                                                       | When to use it                                                                                                                                                |
| --------------------------- | --------------------- | -------------------------------------------------------------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Plugin                      | Claude Code           | Recall skill, search agent, full MCP server, and SessionStart sync hook; updates through `/plugin` | Use the complete memory package in Claude Code.                                                                                                               |
| `agentsview agent setup`    | Claude Code and Codex | Recall skill, Claude search agent, full MCP server, and SessionStart hook                          | Set up memory for installed clients. Use `--agent claude` or `--agent codex` to select one, and `--check` to inspect setup.                                   |
| Plain MCP entry             | MCP clients           | Full tools, or the memory profile as an opt-in                                                     | Use the [Quick Start](#quick-start) entry for tools without a recall skill guiding proactive search.                                                          |
| `agentsview skills install` | Claude Code and Codex | Skill and Claude search agent only                                                                 | Install a skill with `--project` or `--server` and register a server named `agentsview` yourself. See the [CLI reference](/docs/commands/#agentsview-skills). |

To install the Claude Code plugin, make sure `agentsview` is on your `PATH`,
then run:

```text
/plugin marketplace add kenn-io/agentsview
/plugin install agentsview-memory@agentsview
```

Restart Claude Code and open `/mcp` to confirm the server is connected. Pick one
installation route per client: the startup diagnostic flags a standalone skill
installed alongside the plugin, and running both the plugin's server and a
standalone `agentsview` entry opens two separate connections.

When running `agent setup`, pass `--replace` to replace a different `agentsview`
MCP entry while preserving edited skills. Setup reports edited skills and leaves
them unchanged unless you pass `--force`, which also replaces a different
`agentsview` MCP entry; other MCP entries stay unchanged. To install or check
skills without touching your MCP configuration, pass `--mcp=false`, though
`--print` requires MCP setup.

To check both this server's status and your installed client integrations, run
`agentsview doctor memory`. Pass `--plugin-root` with the native package root to
inspect its skill, MCP profile, and SessionStart hook. The client check may
start the configured client and MCP process, and Codex may create its own
runtime state, though the check calls no data tools and never starts the local
archive daemon, syncs transcripts, or rebuilds vectors.

Like `list_sessions` and `search_content`, `search_sessions` accepts optional
`date_from` and `date_to` bounds in `YYYY-MM-DD` format. These bounds include
any session whose activity overlaps the requested days in
[`timezone`](#time-zones). Either bound can be omitted, and omitting both keeps
date matching unrestricted. Malformed dates or a `date_from` after `date_to`
return an error.

`search_sessions` also takes a T3 Code thread link or thread ID as `session_id`
on the machine that ran T3 Code, and returns the session that ran in that thread
(the latest one for a resumed delegated thread).

When a browser address is available, HTTP-backed session and search results
include a `web_url` field that preserves the server's base path. Use that URL
when citing a session. Direct PostgreSQL reads omit `web_url`.

When you need a specific session, pass its raw UUID or full stored session ID as
`session_id`. This lookup returns one metadata row (including active sessions),
ignores all other search arguments, and errors if the ID is missing or if a raw
suffix matches more than one session. A raw UUID matches an exact stored ID, an
agent ID ending in `:<uuid>`, or a host ID ending in `~<uuid>`. The delimiter is
part of the match, so a fork entry separated by `-` is not selected. The
returned row has an empty `snippet`, `match_ordinal` set to `0`, and no
`next_cursor`; pass that ordinal to `get_messages` to read the first message. If
you already know the full ID and want a compact message preview, use
`get_session_overview` instead. Remote bare UUID lookup requires AgentsView
0.44.0 or later on the server, so use an exact full stored ID with older
servers.

Pass `failed: true` to `search_content` to match only tool results recorded as
failed, and `tool` to match only one exact tool's inputs and results. Both work
with substring and regex mode; a remote server must report API version 55 or
later. Pass `sources` to restrict matches to `messages`, `thinking`,
`tool_input`, or `tool_result`, for example `sources: ["tool_result"]`. This
filter requires a search pattern or concepts.

By default, `search_sessions` and `search_content` exclude sessions active in
the last ten minutes, including the current conversation. `search_content`
applies that exclusion before applying the result limit so older matches fill
the page, and reports it in `exclusions.recent_active`. `search_sessions` and
older `search_content` servers apply the exclusion after pagination and report
dropped matches in `excluded_active`, which means their pages can come back
short or empty even with a `next_cursor`. Pass `include_active: true` when you
want recent work included. When `search_sessions` returns an empty page with
excluded active matches, the response includes `hints` with
`retry_with: {"include_active": true}`. If you are recalling from a known
conversation, pass a full stored ID or a raw UUID as `current_session_id` so
`search_content` excludes only that session before the result limit without
hiding other recent work. If the ID is not indexed yet, the server indexes it
first when its transcript is on disk; otherwise the search uses it as given.
Ambiguous raw UUIDs return an error.

Set `session_id` to a raw UUID or full stored session ID when you need one
session. The lookup returns one metadata row, includes active sessions, ignores
the other search arguments, and returns an error when the ID is missing or its
raw suffix matches more than one session. A raw UUID matches an exact stored ID,
an agent ID ending in `:<uuid>`, or a host ID ending in `~<uuid>`; the delimiter
is part of the match, so a fork entry separated by `-` is not selected. The row
has an empty `snippet`, `match_ordinal` set to `0`, and no `next_cursor`. Call
`get_messages` with that ordinal to read the first message.
`get_session_overview` provides a compact message preview. Use an exact full
stored ID with an older server.

`list_sessions` and `search_content` also exclude one-shot and automated
sessions by default. Set `include_one_shot: true` or `include_automated: true`
to include them, as an empty result can otherwise hide a matching one-shot or
automated session.

Archived system messages, such as hook output and context injected at session
start, are left out by default, as `get_messages` leaves them out:

- The filter is the same as `agentsview session search --exclude-system`. It
  also drops user messages that begin with a known system prefix but were
  never flagged, and it applies to `context` messages too.
- `exclusions.system` reports whether the filter applied. When it empties a
  first page, an `excluded_system` hint counts the hidden matches. If a
  session filter also hides the match, `excluded_combined` can suggest both
  the session include flag and `exclude_system: false` in `retry_with`.
- Set `exclude_system: false` to include system messages. A match or context
  message on one then reports `is_system: true`. The flag is omitted for
  ordinary conversation and for unflagged prefixed messages.
- With `--server`, `is_system` requires server API version 39 or later. An older
  server still applies the filter but never sets the flag.

For questions about past work, prefer `search_content` with `mode: "hybrid"`,
especially when you do not know the exact wording. Hybrid combines semantic
similarity with keyword matching, and you can pass `context` to include
surrounding messages. By default, if search by meaning is unavailable, hybrid
falls back to its keyword matches and returns `effective_mode: "hybrid_keyword"`
alongside a `note` next to `coverage` explaining why. After 10 seconds, local
hybrid search returns the first usable matches and says whether they came from
words alone (`hybrid_keyword`) or meaning alone (`hybrid_semantic`). Set
`require_both: true` with `mode: "hybrid"` to wait for both lookups or get an
error. Either lookup can find nothing, and the result limit can leave out
matches from one lookup.

On SQLite, PostgreSQL, and ClickHouse, keyword matches for queries without
Chinese, Japanese, or Korean text rank messages containing every query word
first, followed by messages with fewer matches. Preserve `scope`, inclusion, and
current-session filters. Disclose partial results once. For exact errors,
identifiers, or code fragments, use fully quoted substring text or a regex
instead. The default mode remains substring.

On SQLite, PostgreSQL, and ClickHouse, a multi-word substring search without
Chinese, Japanese, or Korean text lists exact-text matches from every selected
source first, then messages containing every query word, then messages
containing fewer words. Each match reports `matched_words`, which counts the
query words it contains excluding unquoted stop words (other searches report
`0`, and hybrid keyword matches report their word count too). A single word, a
fully quoted pattern, or a search that omits the `messages` source matches exact
text only, and a quoted phrase inside a longer query requires those words
together in order.

On SQLite, a multi-word substring search containing Chinese, Japanese, or Korean
text lists exact-text matches first, then only messages containing every word,
and `matched_words` counts every word, stop words included. On PostgreSQL and
ClickHouse, it matches exact text only.

`search_content` also accepts `query` as an alias for `pattern`. A call that
sets both to different text is rejected.

`search_content` supports five values for `mode`: `substring` (the default),
`regex`, `terms`, `semantic`, and `hybrid`. `terms` splits `pattern` on
whitespace and requires every literal term to appear within one exchange (a user
message and its following assistant run on the same main or sidechain branch),
even if terms appear on opposite sides of the exchange. Assistant messages
before a session's first user message belong to no exchange and never match.
`%`, `_`, and backslashes stay literal, tool and system content are outside this
mode, and `terms` currently requires a SQLite or PostgreSQL backend.

You can set `scope` to `top`, `all` (the default), or `subordinate` for
substring, regex, terms, semantic, and hybrid searches. `all` includes child
sessions and sidechain messages, `top` excludes them, and `subordinate` returns
only them. Child sessions bypass the one-shot exclusion, though top-level
one-shot sessions still require `include_one_shot: true`. Semantic mode requires
the opt-in [semantic search](/docs/semantic-search/) index and returns a "not
available" error without it. Exact `session_id`, `git_branch`, `project`,
`agent`, `date_from`, and `date_to` filters apply before the final limit. Limits
default to 10 and go up to 50, with out-of-range values falling back to the
default.

To find one past session that covered several ideas, pass two to five distinct
natural-language strings in `concepts` instead of `pattern`. No matter which
mode you request, AgentsView always uses `semantic` mode. It searches each
concept separately and keeps only sessions with evidence for every concept, even
across different exchanges, ranking results by the mean of each concept's
strongest score. Each match includes `concept_evidence` in request order with
the concept, snippet, score, ordinal, `ordinal_range`, and
`transcript_revision`. Concept searches do not paginate, so passing `cursor` is
rejected. `candidate_truncated` is true when a matching session may be missing,
either because one concept's candidate search filled up or hit its fetch cap, or
because more sessions matched than the limit allowed.

To list a session's messages in order, pass `session_id` without `pattern` or
`concepts`. This call includes active, one-shot, and automated sessions and
ignores `mode`, while any other filters you pass still apply. Results come back
as search snippets, with `...` when shortened. For the full text, use
`get_messages`. With `failed` or `tool`, it lists the matching tool inputs and
results in the session instead.

In `terms` mode, each snippet shows about 60 characters of context around the
first occurrence of each term. When terms sit far apart in a long exchange,
separate windows are joined by `...`, so snippet length scales with the number
of terms rather than the length of the exchange.

Every match carries a conversation-unit citation: an `ordinal_range` of
`[start, end]` ordinals around the match, plus `subordinate`, `relationship`,
`parent_session_id`, and `is_sidechain` to flag hits from sidechain runs and
subagent or fork sessions. The response also includes `effective_mode`,
`effective_scope` (for modes that support scope), and the `exclusions` applied
by default. When a first page comes back empty and a diagnostic search finds
hidden matches, the response includes `hints`. Each hint has `code`, `message`,
and `retry_with`, listing the arguments to change while keeping the rest of your
request. Counts report `more than N` when a bounded probe finds more results, or
`at least N` for semantic and hybrid searches or when activity filtering or
candidate limits prevent an exact count. Failed probes add no hint, and the
default scope already includes child sessions.

`search_content`, `get_messages`, and `get_tool_calls` use a 12,000-byte response
budget. Searches keep the first match even if it exceeds the budget. Searches
with `concepts` ignore the budget and return every match up to `limit`.
`omitted` tells you how many items were held back to fit the response.
Pageable searches report `total` up to 500, along with `total_capped` when
more matches exist, while message pages report `message_count`. Ranked searches
have no cursor; if results are omitted, reduce `limit`.

When another page is available, the response includes `next_cursor`. To continue
a `search_content` listing, pass `next_cursor` as the numeric `cursor` and echo
the returned RFC3339 `activity_cutoff` unchanged. Echoing the cutoff keeps the
recent-activity exclusion fixed across pages of an unchanged archive, including
on older servers. If that exclusion applies and you send a positive cursor
without the cutoff, the server returns a restart error; restart without a cursor
to get both fields. When you set `include_active: true` or pass an explicit
`current_session_id`, you can continue with the numeric cursor alone. Archive
edits keep the existing offset-pagination behavior.

`exclusions.children` tells you whether child sessions were excluded, even on
empty results. It is true for `scope: top` and for FTS searches without an exact
`session_id`, and stays false for `scope: subordinate` because that scope keeps
child sessions. `exclusions.system` is true unless you passed
`exclude_system: false`.

On SQLite and PostgreSQL, search matches also include `transcript_revision`,
captured in the same storage query as the evidence, and a `revision_bound`
response flag tells you whether every returned match carries that guarantee.
Pass a match's revision as `expected_revision` to `get_messages`. If the
transcript changed in the meantime, `get_messages` returns `source_changed`, so
repeat the search and use the updated citation.

`get_messages` returns archived message text by default (`text_mode: "stored"`).
Set `text_mode: "visible"` to read conversation text without inline thinking or
tool renderings. Messages with a known empty projection, such as tool-only
turns, count toward `filtered`. If the visible text is unavailable, the message
includes the archived text and `gap: "visible_text_unavailable"`. Skip messages
with this gap if you need dialogue only. Visible text is available through the
local daemon, `--server` with API version 72 or later, and `--pg`. Older servers
return archived text with the gap on every message. If the byte limit cuts a
visible `around` window before the anchor, continue with `next_from` as `from`
and omit `around`, `before`, and `after`.

`get_messages` also returns the revision observed for its page. If a message is
longer than `max_chars_per_message`, the response includes a `body_cursor`; keep
calling `get_messages` with that cursor until the message finishes before
following `next_from`. The cursor retains the original text mode, so you can
omit `text_mode` during body continuations. Use the same mode again when
following `next_from`. The opaque body cursor binds the archive instance,
session, message ordinal, the message's text, and next content offset. It stops
working if that message's text changes or the archive server restarts; messages
added to the session after it, as in a running session, leave it valid. Pass
`expected_revision` with the cursor to fail with `source_changed` if the session
has changed at all. If a continuation fails with `source_changed` or
`invalid body_cursor`, start a fresh `get_messages` call. Filtering can leave a
page empty or short even when it includes a `next_from` cursor that you should
follow.

### Time zones

The session search and list tools and the usage, activity, and analytics reports
count days in `timezone`, an IANA name such as `America/New_York`. It defaults
to the local zone of the machine running `agentsview mcp`, even when `--server`
or `--pg` reads an archive elsewhere, and to UTC if that zone can't be
determined. Pass `timezone` if you work in a different zone. Each response
returns the `timezone` it used, and an unknown name returns an error.

For example, work done at 8:30 pm on December 20 in New York counts toward
December 20 in `America/New_York` and December 21 in `UTC`.

`get_friction_digest` and `list_friction_patterns` take no `timezone` because
their dates are Friction Log days, set by
[`[friction] timezone`](/docs/configuration/#friction-log) when each digest is
built. `get_friction_digest` returns that zone as `timezone`.

### Session details, reports, and guides

`get_tool_calls` lists one session's tool calls in order, returning up to 50 per
page (maximum 200). You can narrow the list by setting `category` to `Edit`,
`Write`, `Bash`, or another tool category. The server masks secret-shaped values
in each input and truncates it to `max_input_chars` (default 500, maximum
10000). To read the surrounding conversation for a call, pass its `ordinal` to
`get_messages`.

If you want saved result text, set `include_results`. The server masks
secret-shaped values in results too, and each call carries two kinds of result
text:

- `result`: the call's current summary, along with `result_length` for its
  stored size in bytes.
- `result_events`: each saved event in order, with its `event_index`,
  `agent_id`, `subagent_session_id`, `status`, `content`, and
  `content_length`. The server never joins events into `result`, and a call
  omits `result_events` when its only event equals `result` and has no agent,
  subagent, or status.

With `include_results`, each page defaults to one call instead of 50. You can
follow `next_cursor` for the next call, or raise `limit` (maximum 200).
`max_result_chars` (default 1000, maximum 10000) caps `result` and each event's
`content` separately. If a summary or event is truncated, it includes its own
`result_cursor`. To read the next chunk of that one summary or event, pass the
cursor back to `get_tool_calls` with the same session ID. New messages in the
session do not invalidate a cursor, but if a result, its agent, or its child
session changes, the cursor becomes invalid and the call fails with
`source_changed`. When that happens, restart from `get_tool_calls` with
`include_results`.

`get_recent_edits` matches `path` as a case-insensitive substring of edited file
paths, ignoring accents too in a local archive, or lists every recently edited
file if you omit `path`. Files come back newest edit first at 10 per page
(maximum 50), and each file includes up to 20 of its newest Edit and Write calls
along with the session that made each one.

`get_recent_reads` uses the same path, project, and pagination options for Read
calls. Supply `path` to narrow the results because Read calls are common and
include directory listings.

Both tools require daemon API version 77 or later when connecting over HTTP. For
each project and path, `call_count` counts all matching calls and
`session_count` counts the distinct sessions that made them. `last_activity_at`
gives the latest call time when available. The `calls` list contains up to 20
calls, newest first. If `calls_truncated` is true, the counts still include the
older calls.

`get_session_commits` lists the Git commits linked to `session_id`. A session
with no links returns `{"commits": []}`. To look up sessions from commits, pass
`get_commit_sessions` a `shas` array of 1 to 200 SHAs or prefixes (7 to 64 hex
characters each). The `commits` array lists each `sha` and its `links` in
request order. An unknown SHA has an empty `links` array. Set `origin` to a Git
remote URL or `host/owner/repo` to narrow matches to one repository (server API
version 35 or later). Both tools report an error when the backend lacks
[commit links](/docs/session-api/#commit-lookups).

`get_child_sessions` returns the sub-agent and fork sessions started from
`session_id`, along with each child's `relationship`.

`get_child_sessions`, `list_sessions`, `search_sessions`, `get_usage_summary`,
`get_skill_usage`, `get_tool_usage`, `get_commit_sessions`, `get_recent_edits`,
`get_recent_reads`, `get_quality_signals`, and `get_term_trends` keep each
response within 12,000 bytes, so a page can have fewer rows than you asked for.
Pass `next_cursor` back as `cursor` with the same filters until the response has
no next cursor. Pages read live data, so a row can repeat or be skipped if the
data changes between calls. A past end date, where the tool accepts one, makes
that less likely. If you need every row and the data changed, restart from the
first page. A row larger than the limit comes back alone, over the limit.

- `get_commit_sessions` can split one commit's links across pages. Combine them
  by SHA.
- In `get_tool_usage`, `cursor` pages through `by_tool`, `by_agent`, then
  `trend`.
- `get_skill_usage` returns skills, then the trend.
- `get_quality_signals` returns example sessions, the trend, agents, and projects, in that order.
- `get_term_trends` returns the same dates for every term on each page.
- `get_activity_report` has the same size limit. Pass `sessions_next_cursor`
  back as `sessions_cursor`.

`compare_usage` compares two values across a `dimension` of `model` or
`project`. Pass a single name or comma-separated names for `left` and `right`;
both sides share any optional date range, agent, and machine filters you
provide. The response returns each side's cost, tokens, and session count along
with the differences, and like `get_usage_summary`, it includes one-shot
sessions.

`get_usage_summary` and `list_sessions` accept `git_branch` with `project` to
narrow results to one branch of one project; a branch name alone returns an
error. Pass `by_branch: true` to `get_usage_summary` to get cost per
`(project, branch)` in `branchTotals`. Usage that no session owns, such as
account-level billing rows, appears in the totals but under no branch.

Every `get_usage_summary` page repeats the numeric totals for the whole date
range, so don't add them up across pages. Pages list `modelTotals`,
`agentTotals`, `daily`, `projectTotals`, `branchTotals`, `machineTotals`, then
`unpricedModels`. The counts in `sessionCounts.byProject` cover
only the projects on that page.

Each `daily` row shows the date, token counts, and cost. If any model lacks a
price, the row includes `unpriced: true` and `totalCost` covers only priced
usage. To see one day's models, agents, projects, machines, and unpriced models,
set `from` and `to` to that date and page through the lists above. Add
`by_branch: true` for branches.
To compare days for one model, project, agent, or machine, filter the range with
`model`, `project`, `agent`, or `machine`. A
[model alias](/docs/token-usage/#model-aliases) group name in `model` includes all
its members, even when it is also a recorded model name. `modelTotals` lists the
members separately.

In place of the `pricing` block, `cost_source` says whether costs were
`computed` from token counts, `reported` by the source, or `mixed`. The
`projects` map is empty. Use `GET /api/v1/usage/summary` for the full `pricing`
block and `projects`.

`get_session_usage` reports tokens and cost for one session, matching the
figures from
[`agentsview session usage`](/docs/session-api/#agentsview-session-usage). It
pairs well with `get_activity_report` when `sessions_sort: "cost"` turns up an
expensive session. Pass a full stored ID or raw UUID as `session_id` to get:

- The CLI's JSON fields: `total_output_tokens`, `peak_context_tokens`, `cost`,
  `has_cost`, `cost_source`, `models`, `unpriced_models`, `subagent_count`,
  `plan_usage`, and `capture_coverage`.
- `by_model`: input, output, cache write, and cache read tokens and cost for
  each model, most expensive first.
- `breakdown`: one row per request, 20 at a time (maximum 200). Set
  `breakdown_sort: "cost"` to see the most expensive requests first, and pass
  `breakdown_next_cursor` back as `breakdown_cursor` for the next page. Pass a
  row's `message_ordinal` to `get_messages` as `around` to read that turn.

Totals include any subagent sessions that the session started; pass
`own_only: true` to report only its own transcript, matching `--own-only`. If
any model lacks a known price, `has_cost` is false and `unpriced_models` lists
those models, while `by_model` still shows the cost of every priced model. A
session not yet indexed is indexed first. An indexed session is read as stored,
without the CLI's refresh, like `agentsview session usage --no-sync`. It omits
the CLI's deprecated `cost_usd`, `server_running`, and `refresh_incomplete`
fields.

`get_activity_report` returns the same totals as `agentsview report activity`:
agent minutes, sessions, tokens, and cost, peak concurrent agents, and
breakdowns by project, model, and agent, without the timeline buckets. Set
`preset` to `day` (default), `week`, `month`, or `custom` with RFC3339 `from`
and `to`. `date` picks the day, week, or month and defaults to today in
[`timezone`](#time-zones). Each page has up to 20 sessions by default (maximum
100), ordered longest first or most expensive first when you set
`sessions_sort: "cost"`. Pages show models, agents, and projects before
sessions. `sessions_limit` applies only to sessions. Pass
`sessions_next_cursor` back as `sessions_cursor` until the response has no next
cursor, even if a page has no sessions.

`get_tool_usage`, `get_skill_usage`, and `get_quality_signals` share the same
filters. Narrow results by `project`, `agent`, or `machine`. `to` defaults to
today in [`timezone`](#time-zones) and `from` to 29 days before `to`. One-shot
and automated sessions are excluded unless you set `include_one_shot` or
`include_automated`.

`get_tool_usage` counts tool calls by category, agent, and tool name with a
weekly trend.

`get_skill_usage` reports total calls, distinct skills, and each skill's call
and session counts, last use, and breakdowns by agent and project. Set
`granularity` to `day`, `week` (default), or `month` to group the usage trend.

`get_quality_signals` reports health grades, outcomes, tool failures and
retries, edit churn, context pressure, and prompt quality by agent and project.
Pass a `signal` such as `tool_failure_signals` or `edit_churn` to also include
up to `examples` sessions (default 5, maximum 20) that show it.

`get_term_trends` exposes the data behind the Trends page, which shipped in
0.26.0 (April 2026) and is no longer in the web UI. It remains available for
agent harnesses that still read term counts; to find past work, use the search
tools instead. It accepts the same filters as `get_tool_usage`, plus `terms` and
`granularity`. You can pass up to 12 `terms` (one series each) and group
variants into one series with `|`, such as `"load bearing | load-bearing"`, up
to 8 variants per term. Matching is case-insensitive. Single words match on word
boundaries (so `cat` does not match `catalog`) and also count plurals formed by
adding `s`, while phrases match as substrings. The tool counts user and
assistant messages and skips system messages. Buckets are `day`, `week`
(default), or `month` in `timezone`, and each bucket includes its message count
so you can compute a rate per 1,000 messages. You can read the same data from
`GET /api/v1/trends/terms`.

`search_docs` searches the guides published at
[agentsview.io/docs](https://agentsview.io/docs/) that are bundled with your
binary, so it works offline and matches the version you run. Every query word
must appear in a section. To search a single guide, set `topic` to its name,
such as `mcp` or `recall`.

### Protocol versions

Over stdio, the server speaks MCP 2026-07-28 and still accepts clients using an
older protocol version. Because StreamableHTTP maintains per-client sessions
that MCP 2026-07-28 does not support, HTTP clients negotiate 2025-11-25 or
older, and current clients fall back to it automatically.

## Daemon-Backed Reads

In local MCP mode, the server talks to the AgentsView daemon. On the first tool
call, it finds the daemon and starts it if needed, then reuses that connection
as long as the daemon's runtime record stays unchanged and the same process is
running. If the daemon exits or another daemon replaces it, the next call finds
the daemon again.

When a tool call fails, the server returns the error to the client without
retrying. The next call finds the daemon again unless the daemon returned a 4xx
error or the client canceled the call, since both show the daemon is still
serving.

If the daemon is read-only, could not write its runtime record, or runs as a
process whose identity cannot be checked, the MCP server looks up the daemon on
every call so a writable daemon can take over as soon as one is available.

If no daemon is visible while another process holds the write lock, the MCP call
returns the lock error instead of starting a daemon that could not open the
archive. The next call checks again.

The MCP server never opens the local SQLite archive directly. That keeps MCP
reads under the same daemon policy as the desktop app and prevents a
long-running MCP process from holding its own archive handle.

Native conversation-memory packages can run `agentsview memory session-start` on
startup, resume, clear, and compact events. It makes sure the writable local
daemon is available, queues a debounced background reconciliation, and returns
within two seconds without waiting for the archive pass. With `--hook`, it skips
the request when no server is running and still records the launcher link.
Parallel starts coalesce in the daemon, while the file watcher keeps ingesting
changed transcripts normally.

Packages configured as hosted contributors run the same command with
`--mode hosted-contributor` and an optional named PostgreSQL target. That wakes
the existing push watcher without starting another writer or copying that
owner's credentials. Hosted read-only packages run `--mode hosted-reader` with
either `--server` or `--pg`. That mode only checks the selected read endpoint
and never starts a local archive or reports that the remote corpus was
refreshed. Contributor wake delivery currently works on macOS and Linux.

Set `AGENTSVIEW_DISABLE_AUTO_SYNC=1` to skip the automatic lifecycle request.
Launcher links, explicit `agentsview source sync` commands, and searches still
work. A failed hook reports the error without blocking your agent session.

If you set `AGENTSVIEW_NO_DAEMON=1` to stop general CLI commands from
auto-starting the daemon, avoid local MCP mode for that archive. Instead, start
the daemon yourself and connect with `--server`, or stop the MCP server.

## Explicit daemon URLs

When the daemon is already running or you want to reach a specific host, pass
`--server`:

```json
{
  "mcpServers": {
    "agentsview": {
      "command": "agentsview",
      "args": ["mcp", "--server", "http://127.0.0.1:8080"]
    }
  }
}
```

If that daemon requires bearer auth, set `AGENTSVIEW_SERVER_TOKEN` in your MCP
client's environment or pass `--server-token-file <path>`:

```json
{
  "mcpServers": {
    "agentsview": {
      "command": "agentsview",
      "args": [
        "mcp",
        "--server",
        "https://agents.example.com",
        "--server-token-file",
        "/Users/me/.agentsview/token"
      ]
    }
  }
}
```

AgentsView never sends your local config `auth_token` to an explicit `--server`
URL, preventing an accidental leak of your local daemon token to another host.

## PostgreSQL-backed MCP

If you have `[pg]` or `AGENTSVIEW_PG_URL` configured, pass `--pg` to read
directly from PostgreSQL:

```json
{
  "mcpServers": {
    "agentsview": {
      "command": "agentsview",
      "args": ["mcp", "--pg"]
    }
  }
}
```

Use this when you want the MCP server to read a shared PostgreSQL archive
without depending on a local SQLite daemon.

You can also serve PostgreSQL-backed session history through a read-only
PostgreSQL daemon and point MCP at it:

```bash
agentsview replica pg serve --port 8085
```

```json
{
  "mcpServers": {
    "agentsview": {
      "command": "agentsview",
      "args": ["mcp", "--server", "http://127.0.0.1:8085"]
    }
  }
}
```

For `pg push` and `pg serve` setup, see [PostgreSQL Sync](/docs/pg-sync/).

## StreamableHTTP mode

For local MCP clients, stdio is the default and safest option. Switch to
StreamableHTTP only when a client needs an HTTP MCP endpoint:

```bash
agentsview mcp --http 127.0.0.1:8085
```

Bare ports and `:PORT` values bind to loopback:

```bash
agentsview mcp --http 8085   # same as 127.0.0.1:8085
agentsview mcp --http :8085  # same as 127.0.0.1:8085
```

Binding beyond loopback requires an explicit opt-in:

```bash
agentsview mcp --http 0.0.0.0:8085 --http-allow-insecure
```

Any HTTP listener reachable beyond loopback requires a configured bearer token
and enforces `Authorization: Bearer <token>` on every request. When
`require_auth` is enabled, loopback HTTP binds also require bearer auth so
forwarded ports do not stay unauthenticated by mistake.

## Server identity

The MCP server advertises the AgentsView website and icon, embedding the icon as
a PNG data URI so both stdio and HTTP clients can display it without an external
request. Whether the icon appears depends on your client.

## Security notes

Because the MCP server can expose prompts, assistant responses, tool output,
file paths, project names, and usage totals, treat it like direct access to your
session archive:

- Prefer stdio for local assistant clients.
- Keep HTTP binds on loopback unless the endpoint sits behind a trusted network
  or authenticating proxy.
- Use bearer tokens for any non-loopback or forwarded HTTP endpoint.
- Keep in mind that MCP tools can still expose sensitive data.

For every flag, see [`agentsview mcp`](/docs/commands/#agentsview-mcp) in the
CLI reference.

## Find images in Docbank

`get_session_file_references` takes `session_id` and returns the same result as
`GET /api/v1/sessions/{id}/file-references`. It is available in the full
profile. Each occurrence includes its message ordinal, optional tool and
result-event coordinates, SHA-256 digest, and one of five states: `found`,
`not_found`, `unavailable`, `limit_exceeded`, or `bytes_not_kept`. Images
dropped by the image policy report `bytes_not_kept` with an empty digest.
Matches identify current files, prior versions, or trash, and include an exact
version link when configured. If the integration is disabled, the tool returns
an empty list. For coverage and limits, see
[Docbank configuration](/docs/configuration/#find-transcript-images-in-docbank).
Database reads and Docbank requests each have a separate five-second budget.
Claude pasted images aren't covered yet.

## Review call outcomes

To summarize calls recorded by local MCP servers, run
`agentsview mcp calls --since 7d`. You can pass `--until YYYY-MM-DD` to set the
inclusive end date and `--format json` for JSON output; dates use UTC.

Call records live under `mcp/calls/` in the data directory and do not expire.
Storing them as files lets MCP servers record calls when the archive database
belongs to a separate daemon. Each record includes the tool name, outcome,
argument names, rejected argument names (arguments the tool does not take),
result size, and duration. AgentsView does not record argument values, error
text, or results.

If a call fails, its outcome is `error`. Otherwise, it is `truncated` when a
boolean field whose name contains `truncated` is true, then `empty` when a
search returns no results, and `ok` for everything else. Empty search
percentages include `list_sessions` and exclude continuation pages. If a result
is both truncated and empty, it counts toward both percentages.

`search_content` takes `operation: "write"` or `operation: "read"` to search
only calls that wrote or read files. Each match includes the call's `tool_name`,
plus `file_path` and `outcome` when recorded. See
[Search file operations](commands.md#search-file-operations) for what each value
covers.
