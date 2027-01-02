---
last_edited: 2026-12-31
title: Changelog
description: Release history for AgentsView
---

The latest release is
[0.53.0](https://github.com/kenn-io/agentsview/releases/tag/v0.53.0).

## Unreleased

**Upgrade notes**

- **Breaking change:** Most [MCP session and report tools](/docs/mcp/) now keep
  each response within 12,000 bytes and split longer answers into pages. Follow
  the returned cursors to get every row. A row larger than the limit comes back
  alone, over the limit.
  - Session lists show up to three pull request links per session and a
    `pull_request_count`. Page through `get_session_overview` for every link.
  - `get_session_overview` previews up to 350 characters of the opening message
    and each recent message. Use `get_messages` to read them in full.
  - `get_activity_report` pages through models, agents, and projects before
    sessions. Follow `sessions_next_cursor` even on pages without sessions.
  - `get_compaction_summaries` with `active_since` defaults to 12,000 bytes.
    Read each ID in `omitted_sessions` with `session_id`, or set `max_bytes: 0`
    for no limit. The first session with summaries always comes back whole.
  - `get_usage_summary` removes `modelsUsed`, `unpricedModels`, and model,
    project, agent, machine, and branch breakdowns from `daily`. Days with missing
    prices show `unpriced: true`. Set `from` and `to` to one date for that day's
    totals and unpriced models. Read
    `machineTotals` for machines and set `by_branch: true` for branches. To
    compare days, filter by `project`, `agent`, `machine`, or the new `model`
    option. The counts in `sessionCounts.byProject` cover only projects on the
    page. It also removes `totals.copilotUnpricedModels`, whose models are in
    `unpricedModels`, and `pricing`. The new `cost_source` says whether costs
    were computed, reported, or mixed. The `projects` map is now empty. Use
    `GET /api/v1/usage/summary` for the full `pricing` block and `projects`.
- **Breaking change:** `GET /api/v1/recent-edits` and MCP `get_recent_edits`
  replace `edit_count`, `edits`, `edits_truncated`, and `last_edited_at` with
  `call_count`, `calls`, `calls_truncated`, and `last_activity_at`, and add
  `session_count`. Both `get_recent_edits` and `get_recent_reads` require daemon
  API version 77 or later over HTTP. See [Recent Edits](/docs/recent-edits/) and
  [MCP Server](/docs/mcp/).
- The Claude Code memory plugin and `agentsview agent setup` now register the
  full MCP tool set (`agentsview mcp`) instead of `--profile memory` so agents
  can resolve the current project before searching history (`--profile memory`
  stays available as an opt-in for clients that preload every tool definition,
  and rerunning `agentsview agent setup` migrates earlier `--profile memory`
  entries without `--force`). `AGENTSVIEW_MEMORY_SERVER`,
  `AGENTSVIEW_MEMORY_SERVER_TOKEN_FILE`, and `AGENTSVIEW_MEMORY_PG` now select
  the archive under any profile unless an explicit target flag (`--server`,
  `--server-token-file`, `--pg`, or `--local`) overrides them.
- **Breaking change:** The container image now runs as UID and GID 1000. Root owns
  existing data volumes, so the new image stops with a permission error until you
  stop the container and run this once, with your volume name in place of
  `agentsview-data`:
  `docker run --rm -v agentsview-data:/data debian:stable-slim chown -R 1000:1000 /data`.
  Docker Compose puts the project name in front of the volume name;
  `docker volume ls` prints it. If your sessions belong to another UID, start the
  container with `--user "$(id -u):$(id -g)"`, or set `user:` in Docker Compose,
  and use that owner in the command. If you use SSH hosts, mount the key directory
  at `/home/agentsview/.ssh`, owned by the same user. If your
  UID is not 1000 or 0, SSH also needs a
  [passwd entry](/docs/configuration/#ssh-hosts-from-a-container). `--user 0:0`
  keeps the old behavior, and SSH then reads its keys from `/root/.ssh`. See
  [Container user](/docs/configuration/#container-user).
- The container image is now distroless: it has no package manager and no tools
  such as `grep` or `apt-get`. Read the generated token with
  `docker cp <container>:/data/config.toml - | tar -xO | grep auth_token`.
  Images built from this one need to add programs with `COPY --from`.
- Hybrid history search in the command palette and the bundled memory
  skill/agent now excludes automated sessions by default, matching the search
  API. In the command palette, Hybrid follows the sidebar's **Include automated
  sessions** toggle.
- The Activity page removes the always-on **Branch** breakdown panel, leaving
  **Project**, **Model**, and **Agent**. Activity keeps its **Branch** filter,
  Usage keeps **Group by Branch**, and `/api/v1/activity/report` and
  `agentsview report activity` keep `by_branch`.
- Restricted runtime roles on hosted PostgreSQL archives now need
  `UPDATE (dialogue_text, dialogue_is_content)` on `messages` (previously
  `dialogue_text` only) so pushes and provisioning can restore dialogue markers.
  See [Hosted Raw Sync](/docs/hosted-raw-sync/).
- `agentsview git-hook install` now pins installed hooks to the installing
  binary's path instead of looking up `agentsview` on `PATH`; if you move the
  binary later, update the hook line or reinstall.
- ClickHouse mirrors advance to schema version 15 (direct skill invocations),
  the HTTP API advances from 69 to 81 (`70` friction skipped sessions, `71`
  reporting `--mark-start-folder`, `72` `include_dialogue`, `73` project
  resolution and `project_key`, `74` friction error groups, `75`
  `/api/v1/usage/hourly`, `76` `setup.recall_auto_enabled`, `77` shared file
  activity fields, `79` palette local-day filtering, `80` `prompt_skills`, `81`
  `call_fingerprint`), the local usage cache upgrades in place from format 24 to
  25, and the parser data version advances from 228 to 239 with scoped in-place
  reparses on upgrade.

**New features**

- `agentsview backup` backs up the session archive while AgentsView runs, stores
  only what changed since the last backup, and restores it. See
  [CLI Reference](/docs/commands/#agentsview-backup).
- Turn on screenshot search in **Settings > Screenshot search**, see the download size and how many screenshots are left, and pause or resume reading without editing `config.toml` or restarting.
- Local screenshot search uses the faster PP-OCRv6 tiny reader on Windows and Linux computers without a visible NVIDIA card.
- Screenshot search reads images from the last 24 hours first and waits for AC power to read older ones.
- Browse and search Pi Roam sessions, including thinking and tool calls, with
  subagent runs as child sessions and token use and cost for the agents' replies.
  Session names and folders are not shown yet: each session appears under its
  first message, in the `pi_roam` project. See
  [Configuration](/docs/configuration/#session-discovery).
- `agentsview session search --operation read|write` searches only calls
  that read or wrote files. With `--json`, each match includes its tool name,
  file path, and outcome. HTTP and MCP search take the same filter.
- **Prompt screenshots, search, export, and storage cap:** Pasted PNG, JPEG,
  WebP, and GIF screenshots (up to 20 MiB) from Claude, Codex, and local T3 Code
  sessions now render inline in transcripts and open full size on click (remote
  URLs are never fetched). Enable `[image_text]` (supported with
  `archive_content = "full"` or `"transcripts"`) to search text inside pasted
  screenshots alongside tool-result images, and pass `--images` to
  `agentsview export conversations message|session` plus
  `agentsview export conversations image <sha256>` to export exact unmasked
  image bytes. Cap `{dataDir}/assets/` storage with `assets_max_mb` in
  `config.toml` (default `0`, unlimited; applies after restart; evicts oldest
  images to 90% of the cap while showing `[image unavailable]` and keeping all
  text), and use `tool_result_images = "drop"`, `agentsview db strip --images`,
  or **Settings > Privacy & storage** to remove pasted screenshots along with
  tool-result images. See [Data](/docs/data/#ingest-time-image-offload) and
  [Conversation Export](/docs/conversation-export/).
- **File history and exact session pruning:** Inspect recorded tool calls and
  archived diffs for any file—even outside a Git repository—with
  `agentsview file history <path>` (`--writes-only`, `--since`, `--limit`,
  `--offset`, `--json`; works while the server is stopped; matches paths
  lexically without following symlinks and skips shell commands that don't
  record a file path). Remove specific sessions with repeatable
  `agentsview session prune --id <session-id>` (works with `--dry-run` and other
  filters, includes trashed sessions, aborts without changes if any named ID or
  descendant fails a filter, and keeps source files shared with remaining
  sessions). See [CLI Reference](/docs/commands/#agentsview-file-history).
- **Project resolution and `project_key` filtering:** Resolve a local working
  directory (including linked Git worktrees and active mapping rules) to its
  project label and `project_key` with `agentsview project resolve [path]`,
  `GET /api/v1/projects/resolve?cwd=<path>`, or MCP `resolve_project` (same
  machine only; refused on read-only mirrors and bearer-authenticated MCP HTTP
  listeners), and filter session lists and searches by `project_key` /
  `--project-key` (cannot be combined with `project`; requires API version 73 or
  later). See [Session API](/docs/session-api/) and [MCP Server](/docs/mcp/).
- **New MCP tools and filters:** The full MCP profile adds `get_recent_reads`
  (backed by `GET /api/v1/recent-edits?category=Read`, API 77+),
  `get_session_commits`, `get_commit_sessions`, `get_skill_usage`, and
  `list_friction_error_groups` (backed by `GET /api/v1/friction/groups` and
  `agentsview friction groups --server`, API 74+; unavailable on hosted
  PostgreSQL and restricted ingress). `get_messages` adds `text_mode: "visible"`
  (backed by `include_dialogue=true`, API 72+) to spend the byte budget on
  conversation dialogue, and `search_content` adds `sources` (for example
  `["tool_result"]`) when searching with a pattern or concepts. See
  [MCP Server](/docs/mcp/).
- **Agent and provider coverage:** Import Grok CLI 2.x agent-host sessions
  (including compacted history and resumed 1.x usage), fx 0.0.15+ v2 log
  sessions (`~/.fx/sessions/v2/<id>/log.jsonl`), and Orca's per-chat Antigravity
  homes automatically—or point `agents.antigravity.dirs` / `ANTIGRAVITY_DIR` at
  a parent folder containing per-chat child homes (auto-discovered Orca homes
  are excluded from whole-directory remote sync). Copilot CLI delegated
  subagents now appear as separate child sessions linked from their launching
  `task` call with their own transcripts and usage (data version 231). See
  [Configuration](/docs/configuration/#session-discovery).
- **Per-prompt skill tracking:** Track direct skill invocations (Copilot CLI
  slash commands, Pi expansions, Hermes prefixes, Zencoder skill blocks)
  alongside tool-backed calls in Top Skills, usage trends, conversation exports,
  and per-prompt `prompt_skills` on `GET /api/v1/sessions/{id}/timing` and
  `session.timing` events (API 80+, ClickHouse schema 15, data version 237;
  direct uses have no model and are excluded by model filters).
- **Hourly usage API and reporting exports:** Query usage-cache-backed hourly
  totals across SQLite, PostgreSQL, and ClickHouse with
  `GET /api/v1/usage/hourly` (API 75+, defaults to today in the requested
  timezone, up to 31 inclusive calendar days), and check
  `setup.recall_auto_enabled` in embeddings status (API 76+). In
  `agentsview export day --by-machine`, reporting schema 9 adds
  `--mark-start-folder <path>` to set `start_folder_only: true` on projects
  whose work all started in that folder, and schema 10 splits each session into
  its own cell tagged with `session_id`. See
  [Token Usage & Costs](/docs/token-usage/#hourly-usage-api) and
  [Reporting Export](/docs/reporting-export/).
- **Sync, embeddings, and ClickHouse tuning:** Set
  `disable_commit_trailer_scan = true` in `config.toml` (takes effect after
  restart) to stop periodic `git log` commit-trailer scans while keeping
  previously recorded links; set `[vector.embed] settle_after` (for example
  `"10m"`, default `"0s"`) to wait for growing replies to settle before
  re-embedding them (pending replies can delay `pg push --embed`); and tune
  ClickHouse Activity reads and pools with `max_open_conns`, `max_threads`,
  `activity_pairing_max_slices`, `activity_pairing_slice_sessions`, and
  `activity_session_memo_mib` (or `AGENTSVIEW_CLICKHOUSE_*`). See
  [Configuration](/docs/configuration/), [Semantic Search](/docs/semantic-search/),
  and [ClickHouse Sync](/docs/clickhouse-sync/).
- **Web UI capabilities:** Command palette full-text search now loads pages past
  the first 30 results via **Show more results**, `diff` code fences highlight
  removed and added lines with inline word diffs, and Friction Log digests list
  sessions skipped by the review budget (API 70+).
- Rovo CLI sessions now appear beside your other agents, with tool calls and
  results, compaction summaries, and per-reply token usage. AgentsView reads
  `~/.rovo/sessions/` and the older Rovo Dev CLI folder `~/.rovodev/sessions/`,
  and shows a session copied into both once. See
  [Rovo CLI](/docs/configuration/#session-discovery).

- `agentsview serve`, `agentsview daemon start`, or the web UI now mentions the
  Kenn app private beta once per data directory. Set `KENN_NO_PROMO=1` or
  `disable_promo = true` to never see it.

- Opening AgentsView while it updates a large archive now shows the current step
  and its elapsed time instead of a page that does not load. Tabs that were
  already open show the step in the status bar and reload their data when the
  archive is ready.

**Bug fixes**

- The Friction Log now reviews your longest sessions. It skips a session only
  above 100,000 message, tool-call, and result-event rows or 128 MiB of text, up
  from 2,000 rows or 4 MiB. After the upgrade, AgentsView reviews every session
  again once in the background, including the ones it skipped before.
- Keep saved chats, pins, stars, and names while a transcript holds no messages.
  New messages Claude or Codex later write to that file can replace the saved
  ones. Factory, CodeBuddy, Grok, Junie, Tau, and the Hermes and Augure Desktop
  databases still follow their own rules.
- Hosted raw upload no longer recopies unchanged Goose, Crush, or other
  SQLite-backed databases every two seconds while the agent is closed.
- Claude fast mode requests now cost what fast mode charges, including in
  sessions already in your archive. If a model has no fast price, the daily
  report names it and uses its standard price.
- `agentsview session prune` now skips and names chats whose own transcript file
  changed since the last sync, such as one you resumed, and keeps their parent
  and subagent sessions. With `--id`, a changed chat stops the prune with an
  error. For chats split across several files, prune checks only the main file.
  Run `AGENTSVIEW_NO_DAEMON=1 agentsview source sync --full` before retrying
  skipped chats or pruning chats split across files or stored in a shared file
  or database. See [`session prune`](/docs/commands/#agentsview-prune).
- AgentsView Desktop remembers your remote server or your choice to disconnect
  when the local server restarts on another port, preventing silent switches
  back to the local archive. It also keeps your theme, high contrast, sidebar
  width and grouping, message layout, reading width, and read progress. If the
  port changed during an upgrade, you may need to connect once more.
- Security: MCP `get_tool_calls` now masks secrets inside JSON text carried in
  tool call inputs; ZIP chat imports reject path-traversal, absolute, and
  drive-prefixed entries and skip symlinks (while allowing valid `./` root
  entries); Kata rejects `.`, `..`, and backslash issue refs; SSH remote
  provisioning rejects dot-prefixed binary identities; and raw-sync paths reject
  Windows-forbidden characters and spaced DOS device names.
- `agentsview report stats` Outcomes and Cache Economics now count every agent
  rather than Claude Code only (Adoption stays Claude-only; `claude_only`
  remains in JSON as `false`).
- Usage and cost accuracy: Antigravity versionless Gemini models normalize to
  versioned IDs and price at Google catalog rates (data version 235), OpenCode
  `amazon/ergo-1.0` prices at Amazon Bedrock Global cross-Region list rates
  instead of `$0`, Copilot CLI sessions without subagents or per-call store rows
  no longer double-count the last reply's output tokens (data version 236), and
  Pi usage now counts prompt cache-warm requests (data version 230) and
  unrelated replies that share a short entry ID (data version 238).
- Branch and archive totals: sessions from providers that omit Git branch
  metadata (such as `antigravity-cli`, `opencode`, and `pi`) inherit their
  checkout branch from `.git/HEAD` snapshots across Activity, Usage, session
  lists, and mirrors (remaining empty branches are labeled `(unknown branch)`),
  local-only repository edits count under their repository (data version 229),
  and status bar totals include orphaned subagent sessions.
- Transcript and sync recovery: late WorkBuddy tool results apply to
  already-synced calls (data version 239); edited Claude transcripts that grow
  reparse instead of keeping stale text (within the 128 KiB checkpoint tail);
  Codex follows rollouts compressed to `.zst` after discovery; Claude.ai browser
  sync keeps branches whose root message has a null or missing parent; and
  restoring a watched local Claude session refreshes messages written while it
  was in Trash.
- Scrolling up at the top of a long session now loads older messages; Windows
  config reads and saves open `config.toml` with delete sharing to avoid sharing
  violations; local `serve` daemons shut down within five minutes if their
  runtime record is removed; `--no-sync` servers with Friction Log enabled
  review sessions after manual syncs; and semantic search stops polling
  non-Ollama loopback servers (such as LM Studio or llama-swap) for `/api/ps`
  and skips full archive rescans while a configured embeddings endpoint is
  unreachable.

## 0.52.0

<small>2026-12-14</small>

**Upgrade notes**

- The built-in semantic search model changes from Nomic to Granite 30M. Existing
  users of the default Nomic recipe get the new 63 MB model and index in the
  background while keyword search stays available. Besides the model, this
  migration may download the local server and, on supported NVIDIA machines, a
  GPU pack of up to about 825 MB. Configs that name a model or customize the
  recipe stay on their current model. After migration, a PostgreSQL replica that
  adopts the recipe needs its endpoint to serve Granite 30M and its old Nomic
  generation removed with `agentsview replica pg vectors drop <id>`. See
  [Semantic Search](/docs/semantic-search/).
- Request signing now applies AgentsView's shared secret-file safety checks to
  signing keys, the policy file, and the replay database. On upgrade, remove
  group and other write access from folders holding a key or policy file
  (`chmod go-w`), remove Linux ACLs with `setfacl -b`, and on Windows reset
  copied key, policy, and replay database files with `icacls`. See
  [Native HTTP request signing](/docs/hosted-raw-sync/#native-http-request-signing).
- `agentsview agent setup` now writes its SessionStart hook with an absolute
  path to `agentsview` instead of a bare command name. Rerun
  `agentsview agent setup` to rewrite existing hooks so agents launched with a
  minimal `PATH` (such as from the Dock or Start menu) no longer exit 127.
- On `agentsview export sessions`, `--start-folders` and `--include-locality`
  are deprecated and cannot be combined with `--fields`; list `start_folder` or
  `locality` in `--fields` instead. Export cursors carrying `--start-folder`
  use versions 9 and 10, which older builds reject. See
  [Session Export](/docs/session-export/).
- ClickHouse mirrors advance to schema version 14 (`forked_from_session_id`),
  the HTTP API advances to version 69 (model filtering needs 59+, Claude fork
  sources need 61+, Friction dry-run pending counts need 63+, usage by branch
  needs 68+, and Codex code-mode `commands` needs 69+), and the parser data
  version advances to 228 with scoped in-place reparses on upgrade.

**New features**

- Filter sessions, [Activity](/docs/activity/), and
  [Usage](/docs/token-usage/#usage-dashboard) by Git branch, and group the
  Activity breakdown and the Usage chart and attribution panel by branch. The
  CLI adds `--branch` (with `--project`) to `session list`, `session search`,
  and `report activity`, and MCP adds branch filtering to `list_sessions` and
  `get_usage_summary` (which can also return cost per branch). Works on SQLite,
  PostgreSQL, and ClickHouse; usage by branch from a remote daemon requires API
  version 68 or later.
- The writable `agentsview` daemon can now run hosted raw capture and upload
  when `[raw_sync] upload = true`, `server`, `device_id`, and a `0600`
  `credential_file` are configured in `config.toml` (plus optional
  `allow_insecure_http`), removing the need for a separate `source raw watch`
  service. Uploader health (last capture, last accepted upload, outbox use, last
  error reason, and a 6-hour stall warning) appears in `agentsview daemon status`,
  `agentsview serve status`, and `GET /api/v1/daemon/raw-sync`. Stop the daemon
  before running a manual `source raw backfill` while `upload = true`, and
  restart it after config changes. See
  [Laptop raw watch daemon](/docs/hosted-raw-sync/#laptop-raw-watch-daemon).
- Save a default remote hub under `[remote]` (`url`, `token_file`,
  `allow_insecure_http`) or with `AGENTSVIEW_REMOTE_URL` and
  `AGENTSVIEW_REMOTE_TOKEN_FILE` so CLI session reads, reports, recall,
  insights, and MCP route there without `--server`, while `--local` reads local
  data instead. Explicit `memory session-start --mode hosted-reader` also takes
  its read target (including a named PostgreSQL target) from the memory
  environment variables. The Docker image now includes an SSH client for
  [SSH remote hosts](/docs/remote-access/#ssh-remote-sync) without a custom
  build, and `replica pg push --watch` collects scheduled SSH and HTTP remote
  hosts before its first push and on their intervals. See
  [Default remote reads](/docs/configuration/#default-remote-reads).
- Resume an archived Codex thread on a machine that never recorded it with
  `agentsview session materialize <id> --cwd <checkout>`. The command installs
  the thread's rollout files and earlier history pages with their original names
  and prints the `codex resume` command, returning a conflict error instead of
  overwriting local history if Codex has appended new turns.
  `session materialize` can also recover a Claude or Codex session whose
  original transcript survives only in the local retained archive or an owning
  directory attachment, trying configured local originals first and never
  replacing existing files. See
  [CLI Reference](/docs/commands/#agentsview-session).
- Turn on automatic Recall extraction in **Settings > Recall** instead of
  editing `[recall.extract]` in `config.toml`. Enter a model server, click
  **Test** to list its models, pick one, and click **Test** again to verify it;
  changes apply after AgentsView restarts. See
  [Turn on extraction in Settings](/docs/recall/#turn-on-extraction-in-settings).
- Set up Chrome Sync for Claude.ai or ChatGPT from the **Import** window with
  **Set up Chrome**—no terminal or restart required. The dialog shows the
  extension folder with a Copy button and the remaining Chrome steps, and
  **Update needed** offers the same flow after an extension update. See
  [Chat Import](/docs/chat-import/).
- Add a GitHub token directly from the Analytics **Outcomes** panel with
  **Add GitHub token** so pull request totals start loading right away (pull
  request totals require the GitHub CLI). See
  [Git and pull-request totals](/docs/usage/#git-and-pull-request-totals).
- The Usage **Total Cost** card now shows a muted `+$66.00 hidden` line when the
  session list's automated or one-shot filters hide spend. Click it to include
  those sessions in Usage and the session list, and click **Hide** to restore
  the filters; no line appears when hidden sessions cost nothing. See
  [Usage summary cards](/docs/token-usage/#summary-cards).
- Filter session lists by model with `agentsview session list --model <name>`,
  MCP `list_sessions`, or the sessions API. Each listed session now reports its
  `models`; remote filtering requires API version 59 or later. See
  [Session API](/docs/session-api/).
- Narrow `get_compaction_summaries` in MCP and `agentsview session compactions`
  with `include_automated`, `include_one_shot`, `include_children`,
  `exclude_labels`, `latest_only`, and `max_bytes` (CLI flags:
  `--include-automated`, `--include-one-shot`, `--include-children`, repeatable
  `--exclude-label`, `--latest-only`, and `--max-bytes`). `max_bytes` caps the
  response by whole sessions and lists dropped IDs in `omitted_sessions`. None
  of these filters combine with `session_id`. See
  [MCP Server](/docs/mcp/) and [Session API](/docs/session-api/).
- MCP `search_content` accepts `query` as an alias for `pattern` (setting both
  to different text returns an error), and `get_session_overview` now returns
  `last_message_at` and a `status` of `ended`, `waiting_on_user`,
  `possibly_working` (active in the last 10 minutes), or `unknown` so agents can
  tell finished subagents from active ones. See [MCP Server](/docs/mcp/).
- Friction Log findings for failed `fx` `read_file` and `edit_file` calls now
  link to the first later retry in the same session that succeeded (`retry` in
  the API and a `RETRY` column in `agentsview friction findings`; data version
  222 reparses `fx` sessions in place).
- Find the conversation a Claude fork copied when another agent launched it with
  `claude -p --resume X --fork-session`: `agentsview session get` prints
  `Forked From`, and MCP and HTTP API session results include
  `forked_from_session_id` (API version 61, ClickHouse schema 14, data version
  221).
- Paste a T3 Code thread link or thread ID into **Open a session by ID**
  (`Cmd/Ctrl+G`), MCP `search_sessions`, or a `/sessions/` URL to open the
  session that ran in that thread on the machine running T3 Code. Sessions that
  T3 delegated to other agents now appear as children of their orchestrator
  session while keeping existing or manually edited parent links. See
  [Open a session by ID](/docs/usage/#open-a-session-by-id).
- Select exact columns in `agentsview export sessions` with `--fields` (for
  example `--fields id,start_folder,last_activity_at`), add `project_root` to
  read the local path behind a `machine_root` project identity (reporting a
  linked worktree's main checkout when recorded), and filter exports to sessions
  started in specific local folders with repeatable `--start-folder` (plus
  `--include-children`). See [Session Export](/docs/session-export/).
- Back up and watch Pi, Oh My Pi, OMO, StepCode, and Prime Agent sessions in
  hosted archives through native raw sync, including parent transcripts inside
  the configured root. See
  [Pi-family agents](/docs/hosted-raw-sync/#pi-family-agents).
- On Windows, a local session's **Open in** menu now offers **Explorer** and
  **Windows Terminal** (when `wt.exe` is on `PATH`) instead of Linux file
  managers. On macOS, **Open in** detects VS Code, Cursor (including
  `Grok Build.app`), Zed, and Sublime Text installed in `/Applications` without
  a command on `PATH`, launching them via `open -a` and reporting failed
  launches. See [Session resume menu](/docs/usage/#session-resume-menu).

**Improvements**

- Turn off scheduled full embedding rebuilds with `backstop_interval = "off"`
  (or `"0s"`) in `[vector.embed]`, or scheduled full Recall scans in
  `[recall.extract]`. Negative durations still work; in `[vector.embed]`,
  `run_after_sync = false` alone leaves the periodic full rebuild on. See
  [Semantic Search](/docs/semantic-search/) and [Recall](/docs/recall/).
- A config-file Ollama server on `localhost` or a loopback IP on port `11434`
  now sends 8 embedding inputs per request, one request at a time, unless
  `batch_size`, `concurrency`, or `ollama_cpu_fallback = true` is set, keeping
  interactive semantic and hybrid queries responsive during CPU index fills. On
  a GPU, set `batch_size = 32` and `concurrency = 4` to restore the previous
  throughput.
- Analytics error states, **Keyboard shortcuts**, Settings navigation, and the
  delete undo popup now use shared `kit-ui` components: matching chart failures
  collapse into one **Can't load analytics** banner with the error code, **Try
  again**, and **Copy details**; **Keyboard shortcuts** adds a search box;
  Settings lists sections by name only; and host apps hide the AgentsView logo.
  Embedding host apps can also set `window.__KIT_UI_HOST_APP_LINK_BASE__` for
  copied session and message links, `window.__EMBED_HOST_LOCAL_ORIGIN__` for
  fetchable Markdown export links, and `window.__KIT_UI_HOST_LOCAL_APP__ = true`
  to show the local setup card and detected-agent wording.
- `agentsview friction run` prompts `Turn on Friction Log? [y/N]` in interactive
  terminals when Friction Log is off (naming the UI switch or `config.toml`
  setting instead of `HTTP 503` in non-interactive runs), and `--dry-run` now
  reports when sessions waiting for review are left out (on stderr with
  `--json`; requires API version 63 or later).
- AgentsView's memory hook now tells Claude Code and Codex to call
  `search_content` with their `session_id` after compaction, and to search
  parent sessions for turns before a fork or revert.
- Looking up a recently started local session through MCP or session tools now
  asks the server to index its transcript on disk on a cache miss (except on
  read-only and `--no-sync` servers). `POST /api/v1/sessions/sync` returns HTTP
  409 `session_not_found` instead of 500 when a transcript is missing.
- Grok sessions run in a Grok-created worktree now record the main checkout as
  their repository and link to it as a linked worktree once confirmed (data
  version 226 reparses Grok sessions once).
- Five load errors now offer an in-place **Retry** button (Settings embeddings
  status and failed index builds, Data worktree rules and session previews, and
  "remote server unreachable" in the status bar). Filter chips in Activity,
  Quality, and Usage hold a steady width for their widest option, and Activity
  and Quality chips show only the chosen value once selected.
- Major search and sidebar speedups on large archives: the browser keeps
  connections free for search while dashboard charts load three at a time; the
  Sessions sidebar loads its first page and top-level counts from dedicated
  indexes; archive-wide substring, regex (now using the tool index), one-word
  keyword, two-word hybrid, all-words, `scope: subordinate`, rare-word title
  (backed by a new background FTS table), and project- or date-filtered
  newest-first and relevance searches all avoid full-archive scans and return
  first pages in seconds; and hybrid search builds its session list once and
  splits vector index scans across CPU cores.
- Analytics precomputes the four standard date windows for the activity chart
  and tools panel in the background, and Trends searches for uncached terms run
  faster.
- Full `agentsview export sessions --all` exports keep using the usage cache
  while the daemon writes, and `agentsview export range` uses less CPU to find
  the first reportable date once maintenance builds its indexes.
- PostgreSQL incremental pushes resume from saved progress after interruptions,
  retry dropped connections, and batch updates to existing sessions whose
  transcripts and usage events are unchanged.
- Waiting sync diagnostics in `debug.log` now name every holder of the engine
  lock, including maintenance work and uninstrumented callers, along with
  `active_running` duration.

**Bug fixes**

- Codex sessions with code mode enabled now show each script's commands, output,
  and file edits as separate rows, and each edited file appears in Recent Edits
  (API version 69 adds `commands`; data version 228 reparses Codex, TraeX,
  Augure Code, and Open Interpreter sessions mentioning patches).
- On macOS and Linux, distinct folders such as `/work/a\b` and `/work/a/b`, or
  trailing-space names, remain separate repositories so session exports no
  longer attribute work to the wrong folder; local-only or unknown-remote
  touches show an unknown repository while keeping their usage (data version
  225).
- Request signing fixes non-cgo macOS builds (which previously rejected every
  signing key) and rejects keys stored in world-writable folders.
- Accepted Claude Code plan sessions remain in the default session list even
  when their first prompt matches a built-in automation rule (user rules still
  apply; data version 223). Claude Code runs that end on a sign-in or service
  error now show "Waiting on user input" instead of "Working" (data version
  224), and Agent Analysis treats Claude CLI error results as failed runs rather
  than saving the error text as a report.
- The Activity page's **User messages** chart no longer counts Codex stop-hook
  replies, T3 Code relayed deliveries and watch updates, Claude helper sessions
  launched by another agent (which now link as subagents), or prompts a Claude
  fork copied from its parent (data versions 219 and 220). Transcripts, search,
  and session counts keep every message.
- SQLite usage reports no longer miscount dates where midnight does not exist
  due to a clock change, and concurrent usage requests or live sync no longer
  trigger intermittent HTTP 500 errors on `usage daily` and the usage summary
  API.
- Sync scheduling and data-safety fixes: live handoffs no longer starve full
  syncs or watch-root reconciliations; `sync_interval` and
  `background_sync_interval` hold during long passes; folder rechecks after
  missed events finish while agents keep writing; active sessions show new
  messages within seconds while startup recomputes quality signals; background
  collectors clear `startup_pending` and `upgrade_pending` when session files
  vanish mid-scan; truncated mid-write Claude transcripts no longer overwrite or
  delete archived transcripts or mark forks missing; and symlinked checkouts
  preserve project paths in exports (data version 227).
- Legacy Trae workspaces listing title-only draft chats no longer fail every
  sync pass (drafts are skipped while real chats import), and Junie sessions
  containing an event over 64 MiB skip the oversized event (counted in the
  malformed-records badge) instead of failing every sync.
- Chrome Sync stays connected after restarting the Linux AppImage, replaces the
  extension atomically so a write failure keeps the previous copy intact, warns
  when the generated launcher points to a missing program, and caches unchanged
  ChatGPT conversations older than 24 hours instead of re-downloading them on
  every sync.
- OpenCode, Kilo, MiMo Code, and ICodeMate messages now populate `thinking_text`
  with their reasoning (data version 217 reparses available sources in place).
- With `[vector] enabled = true` and an unapproved local model download, the
  daemon no longer rescans the archive or repeats the approval error on every
  sync, and picks up the model without a restart once downloaded.
- On SQLite, timed-out Analytics Tools, Velocity, Signals, and Trends panels
  continue computing in the background (up to two at a time) and save their
  result for the next reload.
- Web UI and OS fixes: file links in messages, skill blocks, and pinned messages
  render as code instead of broken links (with differing targets shown in gray);
  the top bar fits on one row at 640px and narrower by moving secondary links
  into **More actions**; blocked browser storage falls back to defaults without
  throwing; button labels sit centered; Windows **Resume** with **Default
  terminal** (and Claude **Fork from here**) opens PowerShell in the session
  folder; **Copy command** produces PowerShell `Set-Location -LiteralPath` for
  Windows folders; and Recent Edits shortens Windows paths to their last two
  segments.
- Security and dependency updates: Go toolchain updated to 1.27.5,
  `golang.org/x/net` updated to v0.64.0, `@kenn-io/kit-ui` updated to `68cd231`,
  `go.kenn.io/kit` updated to `v0.67.0`, plus routine Go module updates.

**Acknowledgements**

- [@rodboev](https://github.com/rodboev) for Settings Recall extraction,
  Import-window Chrome Sync setup and AppImage/atomic-extension fixes, Outcomes
  GitHub token setup, Usage hidden-spend callouts, model filtering on session
  lists, MCP `query` alias, `get_session_overview` status, and on-demand session
  indexing, T3 Code thread lookup and delegated subagent linking, Claude fork
  source tracking, plan-session and error-stop fixes, Codex code-mode parsing,
  Grok worktree main-checkout detection, Activity user-message accuracy, `export
  sessions` `project_root` and `--start-folder`, Friction Log interactive enable
  and dry-run pending warnings, Granite 30M default semantic search model,
  loopback Ollama throttling, request signing file-safety unification, Windows
  and macOS Open in / Resume / Recent Edits fixes, `kit-ui` alignment, file-link
  code rendering, timed-out Analytics background completion, and search,
  sidebar, and sync speedups.
- [@wesm](https://github.com/wesm) for Git branch filtering and grouping across
  sessions, Activity, Usage, CLI, and MCP, daemon-managed hosted raw capture and
  upload, saved remote hub target config, SSH Docker image, and `pg push
  --watch` remote collection, Codex `session materialize`, Pi-family hosted raw
  sync, `backstop_interval = "off"`, PostgreSQL resumable incremental pushes and
  batched metadata updates, usage cache write serialization and join-order
  tuning, faster `export range` start-date lookup, PyPI install docs, Go 1.27.5
  upgrade, and CI improvements.
- [@mariusvniekerk](https://github.com/mariusvniekerk) for sync handoff
  anti-starvation and `sync_interval` enforcement during long passes, unapproved
  vector-download backoff, legacy Trae draft-chat skipping, `GOROOT` build
  fixes, Make pricing-snapshot automation, and parallelized, deterministic
  screenshot capture tooling.
- [@cpcloud](https://github.com/cpcloud) for `agentsview export sessions
  --fields` and live usage-cache reuse, deprecation of `--start-folders` and
  `--include-locality`, Claude truncated-rewrite transcript preservation, and CI
  and screenshot build fixes.
- [@salmonumbrella](https://github.com/salmonumbrella) for recovering retained
  and directory-attachment originals in `agentsview session materialize` and
  fixing SQLite usage day alignment across missing-midnight clock changes.
- Fluoxetine Roselle for `get_compaction_summaries` / `session compactions`
  session filtering and `max_bytes` capping, and linking `fx` file retries in
  Friction Log findings.
- [@cxrxhz](https://github.com/cxrxhz) for caching unchanged older ChatGPT
  conversations in Chrome Sync.
- [@Pandorym](https://github.com/Pandorym) for preserving Junie sessions with
  oversized (>64 MiB) event records.
- Prateek Rungta for co-authoring Git branch filtering and grouping.
- [@jorgeHernandez1](https://github.com/jorgeHernandez1) for co-authoring
  OpenCode-family reasoning `thinking_text` population.
- Madeline for co-authoring engine lock-owner diagnostics in `debug.log`.

## 0.51.0

<small>2026-12-09</small>

**Upgrade notes**

- If you installed a PostgreSQL or ClickHouse auto-push service from Homebrew
  before this release, rerun `agentsview replica pg service install` or
  `agentsview replica clickhouse service install` after upgrading so the service
  unit points at the stable Homebrew binary symlink instead of a versioned
  Cellar path.
- Opening an archive upgrades its schema to archive version 207 (to preserve
  same-instant Cursor Admin usage events from separate conversations), so older
  AgentsView binaries will refuse to open the upgraded database.

**New features**

- Inspect Codex reconnect retries, such as rate limits and transport
  disconnects, with `agentsview session retries`. The daemon saves retry
  warnings from Codex's `logs_2.sqlite` once a minute and after each full sync,
  so they stay available after Codex rotates its log. Filter by session,
  `--turn`, `--error`, `--since`, and `--until`, or use `--group-by-error` and
  `--json`. Retries are stored only in local SQLite archives with full archive
  content and are not available through `--server` or `--pg`. See
  [CLI Reference](/docs/commands/#agentsview-session).
- Configure what AgentsView collects and stores in **Settings > Privacy &
  storage**, which replaces the Tool-result images page. Choose which project
  folders to collect from, pick a content level (full content, transcripts only,
  or usage only), and omit results from selected tool categories such as Read,
  Bash, or MCP. Before saving, the page explains how the change affects stored
  sessions; policy changes apply after a restart. See
  [Usage Guide](/docs/usage/#settings) and
  [Data](/docs/data/#storage-maintenance).
- Resume an archived Claude Code or Pi session in a local checkout with
  `agentsview session materialize <id> --cwd <path>`. For Claude Code, the
  command installs the original transcript and companions from configured local
  roots, remote mirrors, S3 roots, or configured snapshots; for Pi, it installs
  the native transcript for the chosen checkout (resolving symlinks the way Pi
  does) and prints the resume command. Identical files at the destination are
  reused, and conflicting files stop the command. See
  [CLI Reference](/docs/commands/#agentsview-session).
- Freebuff Desktop sessions now sync under their own `freebuff-desktop` agent
  with transcripts, thinking, tool activity, and per-turn token counts. Set
  `FREEBUFF_DESKTOP_DIR` or `agents.freebuff-desktop.dirs` if the app stores
  projects outside `~/.config/freebuff-desktop/projects/`. Tool results exist
  only for each thread's recent window, so older tool calls can appear without
  output. Opaque gateway model keys (`m-<hex>`) are reported verbatim and can be
  grouped or priced through `[model_aliases]` and `[custom_model_pricing]` in
  `config.toml`. See [Configuration](/docs/configuration/#session-discovery).
- Filter content searches to failed tool results or one exact tool name across
  SQLite, PostgreSQL, and ClickHouse in substring and regex modes. Pass
  `--failed` and `--tool <name>` to `agentsview session search`, `failed_only`
  and `tool` to `GET /api/v1/search/content`, or `failed` and `tool` to MCP
  `search_content` (remote servers require API version 55 or later). See
  [Session API](/docs/session-api/#agentsview-session-search) and
  [MCP Server](/docs/mcp/).
- Rank archived Friction Log tool failures that repeat across sessions with
  `agentsview friction groups`, showing call and session counts and where each
  group last occurred on SQLite and PostgreSQL. See
  [CLI Reference](/docs/commands/#agentsview-friction).
- Limit automatic Recall extraction to selected projects with `projects`, or
  exclude projects with `exclude_projects`, under `[recall.extract]`. Narrowing
  the filter removes unreviewed extracted entries for excluded sessions while
  preserving approved and rejected ones, and `recall extract status` reports
  `project_excluded_sessions`. See
  [Limit extraction to selected projects](/docs/recall/#limit-extraction-to-selected-projects).
- Sync conversations inside ChatGPT Projects through Chrome Sync. Save project
  links on the ChatGPT import card and choose which projects and whether
  **Regular conversations** to include under **Sync scope**; selections are
  stored under `[agents.chatgpt]` in `config.toml` and shared with
  `agentsview source import --type chatgpt --sync`. See
  [Sync ChatGPT chats](/docs/chat-import/#sync-chatgpt-chats).
- Resume Antigravity CLI sessions from the session page. **Resume** offers
  terminals that run `agy --conversation <id>` in the session's recorded
  workspace, along with **Copy command**; if the local workspace folder no
  longer exists, the menu shows **Failed**. See
  [Session resume menu](/docs/usage/#session-resume-menu).
- Resume local sessions in [Rex](https://www.superlogical.com/rex) from the
  **Resume** menu on macOS. When a Claude Code session is already open in a Rex
  pane and Rex's agent hook is installed, AgentsView focuses that pane instead
  of opening a duplicate; otherwise it starts the session in a new tab. Enable
  **Remote Control** in Rex under **Settings > General > Client Info** so Rex
  switches to that tab automatically. See
  [Session resume menu](/docs/usage/#session-resume-menu).
- Stop local parsing, embedding, Recall extraction, Friction review, image OCR,
  archive maintenance, and replica pushes on workstations using hosted raw sync
  by setting `[raw_sync] hosted = true` (or `AGENTSVIEW_RAW_SYNC_HOSTED=true`)
  while `agentsview source raw watch` and `source raw backfill` keep uploading.
  `agentsview source raw status` reports enabled providers with raw-capture
  coverage gaps in `unsupported_enabled_providers`. See
  [Stop local derivation](/docs/hosted-raw-sync/#stop-local-derivation).
- Verify that hosted raw-sync projections match a legacy `replica pg push`
  PostgreSQL schema before cutover with `agentsview replica pg raw-parity`.
  The command runs in read-only `REPEATABLE READ` transactions, compares every
  persisted session table and link without printing transcript text or paths,
  and exits `0` on pass or `2` on drift. See
  [Verify parity before cutover](/docs/hosted-raw-sync/#verify-parity-before-cutover).
- Hermes sessions can now reach hosted archives through native raw sync. Set
  `hermes_sessions_dirs` to existing homes or profiles roots, then run
  `agentsview source raw backfill --provider hermes` and
  `agentsview source raw watch`. Each Hermes home or profile uploads as one
  source: a consistent backup of its database plus its transcripts. Sessions
  stay archived after Hermes prunes them. A home with more than 4,096 files,
  counting its database, is skipped and keeps the backfill incomplete while the
  other homes still upload; see
  [Hermes homes and profiles](/docs/hosted-raw-sync/#hermes-homes-and-profiles).
- Push one archived session to another authenticated AgentsView instance with
  `agentsview push`. Enable `accept_session_push` on the receiving instance
  (which must require bearer authentication and use writable SQLite). See
  [Push one archived session](/docs/remote-access/#push-one-archived-session).
- Follow a shared embedding server that lists AgentsView to enable **Search by
  meaning** automatically after restart where the built-in choice applies;
  **Settings > Search by meaning** displays the shared server's host and port.
  Explicit local provider settings, opt-out, or vector-push targets still take
  precedence. See [Semantic Search](/docs/semantic-search/).
- Report whether each exported session started on this computer (`local`), came
  from another machine (`foreign`), or is `unknown` by passing
  `--include-locality` to `agentsview export sessions` or
  `agentsview export conversations changes` (repeat the flag on session cursor
  pages). See [Session Export](/docs/session-export/) and
  [Conversation Export](/docs/conversation-export/).
- Conversation exports can say which machine each session started on and give
  each session's display name, so a copy can keep only this machine's sessions
  and show readable titles. Pass `--machines` and `--display-names` to
  `agentsview export conversations changes` or `session`. See
  [Conversation Export](/docs/conversation-export/).
- Sessions copied from another machine through filesystem session sources can
  keep the repositories that machine resolved. Export them with
  `agentsview project identities --out <file>` and name the file in the
  source's `identities` setting. See
  [Keep repository identities](/docs/filesystem-sync/#keep-repository-identities).
- A new installation's empty Sessions page lists the coding agents whose
  session folders exist on this computer (or says none were found), lists every
  folder AgentsView checks, offers ChatGPT and Claude.ai export and browser
  imports, and provides a prompt to copy into a coding agent along with links
  to setup docs. Folder paths moved to **Settings > Session providers**. See
  [Usage Guide](/docs/usage/).

**Improvements**

- Sidebar session titles render as one line of inline Markdown instead of raw
  tags and marks, and each row shows agents as logos (or letter tiles) along
  with the prompt count. Collapsed groups show up to three agent logos and a
  `+N` tile for the rest. See [Session browser](/docs/usage/#session-browser).
- Long runs of tool calls in a transcript show the first 8 calls with buttons
  to **show 8 more**, **show all**, or **show fewer**. Message link buttons now
  use a link icon inside the card, and copy buttons appear only when hovering
  their own row or message. See [Tool call groups](/docs/usage/#tool-call-groups).
- T3 Code instruction blocks in Antigravity CLI, Copilot, Grok, and Muse user
  messages fold into one clickable line while both **User messages** and
  **System boundaries** are enabled; in-session find skips them.
- Copying a command, ID, token, URL, or path uses shared controls that report
  whether the copy succeeded in all eight languages.
- Apps that embed AgentsView can switch live among `kit-ui`'s workspace themes
  (`quiet`, `slate`, `manila`, and `evergreen`) or supply custom token themes
  while keeping dark mode, high contrast, and bundled fonts working.
- Activity and the session page group model names through `[model_aliases]`
  like Usage does, and the session usage API (API version 53) returns
  `model_aliases`. Activity's session table and model breakdown, and a
  session's header badge, off-model message chip, inline subagent badges, and
  usage breakdown, show the group name, so a gateway key such as `m-<hex>`
  reads as the model it selects. See
  [Model aliases](/docs/token-usage/#model-aliases).
- Upgrading to 0.50 no longer forces a full PostgreSQL push to backfill
  external parents, relationship provenance, and commit links. Targeted SQL
  updates run after the normal incremental push, unfiltered nodes with an
  interrupted 0.50 full push switch to them on upgrade, and `pg status` shows
  live push progress instead of a stale failure or false stall.
- Initial `agentsview replica pg push` into an empty PostgreSQL database defers
  content-search index creation until after rows load and builds the indexes
  concurrently, cutting first-push time more than in half (CockroachDB and
  populated databases keep the existing setup). See
  [PostgreSQL Sync](/docs/pg-sync/).
- The Usage page shows saved totals for your browser's timezone with a
  catching-up status while changed sessions rebuild instead of waiting for a
  cold recalculation, and the usage cache catches up on changed sessions in the
  background every 15 seconds. See
  [Usage Dashboard](/docs/token-usage/#usage-dashboard).
- Active sessions show new messages within seconds during large sync passes
  and startup catch-up instead of waiting for the full pass to finish.
- Scheduled `[[remote_hosts]]` pulls fetch and parse without holding the
  archive lock, so local session updates, imports, and insight saves run
  between remote batches instead of waiting for the network transfer.
- Faster search and smoother browsing under load: newest-first searches for
  common words shortlist recent sessions, multi-word content searches avoid
  full-archive scans and return multi-week pages faster, multi-word substring
  searches look up candidate rows once instead of twice, project-scoped concept
  searches run faster, filtered semantic and hybrid searches reuse one vector
  scan across candidate expansion, plain-word hybrid previews build only for
  shown results, pull-request session lookups (`session list --pr` and MCP
  `list_sessions`) use a dedicated index (data version 211), and archive-wide
  content scans use dedicated reader lanes so session pages and analytics
  panels stay responsive during search bursts.
- Local Ollama semantic search keeps the query embedding model loaded between
  searches when Ollama's retention is at its five-minute default or longer,
  avoiding reload delays after idle minutes without overriding shorter
  `OLLAMA_KEEP_ALIVE` settings. See [Semantic Search](/docs/semantic-search/).
- `agentsview export sessions` is substantially faster on large archives while
  keeping flags, schemas, and cursors unchanged.
- `agentsview session usage --wait` and `agentsview session get` resolve bare
  session IDs with a single suffix lookup instead of polling each provider
  prefix separately.
- Diagnostic logging for slow syncs, watcher passes, and content searches:
  syncs running 30 seconds or longer write heartbeats every 30 seconds and
  final totals to `debug.log` without paths or transcript text, the watcher log
  names the authoritative cause of each full sync (including backend event
  loss, fallback startup, native recovery, and capacity limits), and the server
  log writes one line per content search with its mode, date filters, timezone,
  reader-slot wait, elapsed time, and outcome (without logging patterns or
  concepts).

**Bug fixes**

- MCP monthly activity reports fetch all report sessions in one request so they
  finish reliably while new sessions arrive instead of retrying until failure.
- PostgreSQL semantic search no longer matches outdated embeddings to changed
  document text when machines use different embedding configurations. Vectors
  that went stale before this fix need `pg push --full --embed` under each
  affected config; see
  [shared generations](/docs/semantic-search/#shared-generations-across-machines).
- Schema-8 reporting exports reconcile renamed or transferred `origin` remotes
  instead of splitting a session's activity and usage across the old and new
  remotes, ignore read-only file touches while tracking Codex code-mode `exec`
  and Antigravity CLI cross-repository edits (data version 213), and keep
  distinct folder display labels for non-repository local projects instead of
  labeling them all "Local repository".
- Direct API sessions no longer count false token-drop compactions that lowered
  their health score, and context pressure recognizes 2026 model context
  windows including Claude 5, GPT-5.x, GPT-6, and Gemini 3 and 4 (recomputed on
  startup).
- Headless Antigravity CLI runs that receive the "You did not call any tools"
  nudge are classified as automated again and stay out of the default session
  list (data version 214 reparses Antigravity CLI sessions in place).
- Codex sessions that Codex imported from Claude Code now show their first real
  prompt as the title instead of raw markup such as `<command-name>/model</command-name>`.
  Leading markup is also removed when the prompt follows it in the same
  message, while the transcript is unchanged. The next sync reparses Codex,
  TraeX, Augure Code, and Open Interpreter sessions in place.
- A Cursor agent transcript larger than 10 MiB no longer makes the whole local
  sync report failed. Sync skips it with a warning, keeps any session already
  archived from it, and imports everything else. To import larger
  transcripts, raise `cursor_max_transcript_mb` (whole MiB, default `10`, max
  `4096`) and restart the daemon; see
  [Config File](/docs/configuration/#config-file).
- Cursor Admin usage sync keeps same-instant usage events from separate
  conversations instead of dropping one, across Usage, PostgreSQL, ClickHouse,
  and exports. Rerun `agentsview source cursor sync-usage --since <date> --until <date>`
  over a past window to recover dropped events without counting stored ones
  twice.
- Claude.ai chats from Sync and export imports now show the tools Claude ran
  and their output, including failed runs. Chats already in the archive gain
  their tool calls when you import a new Claude.ai export or run **Full
  Resync** followed by Sync; see
  [Sync Claude.ai chats](/docs/chat-import/#sync-claudeai-chats).
- Imported ChatGPT answers convert `<Cite/>`, `<Entity/>`, layout widgets, and
  citation markers to Markdown, and uploaded images saved as `.dat` files in
  recent ChatGPT exports are stored instead of showing `[image unavailable]`.
  Re-importing an export updates archived conversations in place while keeping
  message IDs and pins.
- VS Code Copilot, Positron, Windsurf, and Trae sessions from a folder like
  `My Project` or `Café` now show under that name instead of `My%20Project`.
  Sessions already imported update on upgrade while their files are on disk.
- OpenCode 2.x sessions preserve the per-request cost OpenCode records,
  including completed compactions (data version 215 reparses OpenCode, Kilo,
  MiMo Code, and ICodeMate sessions in place).
- Codex sessions no longer double-count token usage and cost or create extra
  empty assistant rows after a context compaction (data version 209 reparses
  affected Codex-family sessions in place).
- `gemini-3.1-pro` usage is now priced at Google's rates, and Antigravity CLI
  sync skips and removes empty `implicit-*` placeholder sessions that have no
  messages, usage, or curation.
- Antigravity CLI subagent delegation messages now appear as expandable
  **Message from another session** cards (searchable within the session and
  controlled by the System filter), including for sessions already in the
  archive.
- A provider root that permissions deny access to (such as Warp's database
  under macOS privacy controls) logs a warning and degrades cleanly instead of
  failing daemon startup, blocking archive upgrades, or stalling
  `pg push --watch`, while keeping sessions already imported from that root.
- `agentsview replica pg service install` and
  `agentsview replica clickhouse service install` now record the stable
  Homebrew symlink path (`<prefix>/bin/agentsview` or
  `<prefix>/opt/<formula>/bin/agentsview`) instead of a versioned Cellar path,
  so auto-push services keep running after `brew upgrade` and cleanup.
- Startup ingestion finishes cleanly instead of staying marked incomplete when
  an agent deletes a session file mid-startup.
- OpenClaw SQLite databases using schema 43 `navigation_json` events now decode
  their transcripts cleanly.
- Retrying `agentsview replica pg index-tool-search` or PostgreSQL serve index
  maintenance right after a canceled run no longer fails with a stale
  advisory-lock error.
- PostgreSQL vector sync and semantic search now accept pgvector extension
  versions with extra numeric revision components (such as `0.8.1.3` on Alibaba
  Cloud ApsaraDB RDS) while still requiring pgvector 0.8.0 or later.
- Raised the Git repository discovery subprocess timeout from 5 seconds to 30
  seconds so slow hosts (such as Windows under cold start or antivirus
  scanning) do not silently drop repositories from outcome statistics.
- Launcher links that cannot be written while AgentsView restarts retry once a
  minute for up to seven days; setting or clearing the parent cancels the
  waiting link.
- Charts and the treemap follow host theme changes, dark-mode group headers
  match the sidebar background, dark-mode page, sidebar, and mobile drawer
  colors match `kit-ui`'s shared palette, and pane dividers beside the sidebar,
  vitals panel, session list, and Analysis panel sit flush with no background
  gap.

**Acknowledgements**

- [@rodboev](https://github.com/rodboev) for **Settings > Privacy & storage**,
  Antigravity CLI session resume, empty-archive imports, shared embedding
  server auto-discovery, export locality, Usage background catch-up and
  catching-up totals, mid-pass and startup active-session visibility,
  non-blocking remote pulls, bare-ID suffix lookups, search performance and
  logging improvements, deferred initial PostgreSQL search indexes, Ollama
  keep-warm, shared copy controls, MCP activity report batching, VS Code
  escaped folder decoding, Cursor same-instant usage preservation, launcher
  link retries, and dark-mode and divider polish.
- [@wesm](https://github.com/wesm) for the empty-archive detected-agent view
  and coding-agent setup prompt, hosted raw-sync parity verification
  (`replica pg raw-parity`), hosted raw mode (`[raw_sync] hosted = true`),
  filesystem session-source repository identities, conversation export machine
  IDs and display names, targeted SQL backfills replacing the 0.50 forced
  PostgreSQL full push, permission-denied provider root resilience, stable
  Homebrew service paths, multi-part pgvector version support, Pi materialize
  symlink resolution, Codex post-compaction token accounting, 30-second Git
  discovery timeout, canceled PostgreSQL index teardown, and multi-word search
  optimizations.
- [@mariusvniekerk](https://github.com/mariusvniekerk) for Freebuff Desktop
  sync, OpenCode 2.x per-request cost accounting, Claude.ai tool call and
  result import, configurable Cursor transcript size caps, T3 Code instruction
  block folding, tool call group paging and inline message link buttons,
  live `kit-ui` workspace theme switching, and docs and release maintenance.
- [@cpcloud](https://github.com/cpcloud) for inline Markdown sidebar titles and
  agent logos, faster session summary exports, schema-8 reporting fixes
  (renamed remotes, read-only touches, Codex/Antigravity CLI edits, and
  non-repository local project labels), `gemini-3.1-pro` pricing, and skipping
  empty Antigravity `implicit-*` sessions.
- [@salmonumbrella](https://github.com/salmonumbrella) for
  `agentsview session materialize` (Claude Code, snapshots, and Pi),
  `agentsview push`, native Hermes raw capture and hosted parsing, and
  PostgreSQL stale cross-generation vector cleanup.
- Fluoxetine Roselle for Codex reconnect retry diagnostics
  (`agentsview session retries`), `--failed` and `--tool` content search
  filters, `agentsview friction groups`, and Recall project extraction filters.
- [@leesj-dev](https://github.com/leesj-dev) for ChatGPT export Markdown
  conversion and `.dat` uploaded image storage and restoration.
- Madeline for slow-sync lock-wait and recovery heartbeat diagnostics and
  authoritative watcher sync cause logging.
- [@scross01](https://github.com/scross01) for `[model_aliases]` grouping on
  Activity and session pages.
- [@N4M3Z](https://github.com/N4M3Z) for titling Claude-imported Codex sessions
  by their first real prompt.
- [@cxrxhz](https://github.com/cxrxhz) for ChatGPT Project sync through Chrome
  Sync.
- [@logwright](https://github.com/logwright) for classifying headless
  Antigravity CLI no-tool-call nudge runs as automated.
- Kamal Muradov for macOS Rex session resume and pane focusing.
- Imad Eddine for OpenClaw schema 43 `navigation_json` transcript decoding.
- Nader Kirrish for skipping false Direct API compactions and adding 2026 model
  context windows.

## 0.50.0

<small>2026-12-05</small>

**Upgrade notes**

- The MCP tool that lists and reads bundled conversation-history guides is
  renamed from `agentsview.skills` to `agentsview_skills` so clients that reject
  tool names containing periods (such as Antigravity) can call it. Clients
  calling the old name must switch to `agentsview_skills`. See
  [MCP Server](/docs/mcp/).
- Commit-to-session links (`agentsview why`, `POST /api/v1/commits/sessions`,
  and `GET /api/v1/sessions/{id}/commits`) now come strictly from full 40- or
  64-character `Agent-Session` Git commit trailers rather than scraped
  `git commit` output. On archive open, legacy scraped commit links are cleared;
  install the commit hook with `agentsview git-hook install` to link new
  commits. See [CLI Reference](/docs/commands/#agentsview-why) and
  [Session API](/docs/session-api/).
- If `agentsview index embeddings list` reports an incompatible daemon after an
  upgrade, restart the daemon.

**New features**

- CodeBuddy CLI and CodeBuddy IDE 5.x conversations now sync alongside 4.x
  history under the existing `codebuddy` agent, including nested subagents,
  persisted tool outputs, token usage, and optional `codebuddy.db` titles and
  fork links. AgentsView discovers `~/.codebuddy/projects` by default and honors
  `CODEBUDDY_CONFIG_DIR`. See
  [Configuration](/docs/configuration/#session-discovery).
- Edit each supported agent's primary scan folders under **Settings > Session
  providers** and configure **While open** and **When nobody is watching** sync
  intervals under **Settings > Sync** without editing `config.toml` or
  restarting. Changes apply after the current sync finishes; environment-set
  folders and `[[session_sources]]` entries remain read-only. See
  [Usage Guide](/docs/usage/#settings) and
  [Configuration](/docs/configuration/#session-discovery).
- Move inline PNG, JPEG, WebP, and GIF tool-result images out of SQLite into
  files (**Move to files**) and reclaim free space (**Compact archive**)
  directly from **Settings > Tool-result images** on a writable local archive,
  without opening a terminal. See [Data](/docs/data/#storage-maintenance).
- **Settings > General** now groups **Language**, **Date ranges**, and
  **Terminal** onto one page, and the **Embeddings** settings page is renamed to
  **Search by meaning**. Old settings URLs (`/settings?panel=language`,
  `date-ranges`, `terminal`) and Settings searches for the previous names still
  open the right page.
- Turn on the **Friction Log** directly from its empty state with **Turn on**,
  which saves `[friction] enabled = true`, restarts AgentsView, and returns to
  the page. See [Friction Log](/docs/quality/#friction-log).
- One worktree mapping rule can now group every worktree on a machine under its
  repository. A `pattern` rule such as `{repo}.*` or `{repo}/*` takes the
  project name from the folder names below the rule's prefix. Rules can also
  live in `config.toml` under `[[worktree_mappings]]`, for example on a push
  container that has no web UI. The Data page lists these rules read-only. See
  [Data](/docs/data/#rules).
- Sync links `codex exec` and `claude -p` runs under the Claude Code or Codex
  session that started them directly from the recorded tool call and output,
  including archived runs, without requiring `agentsview agent setup`. See
  [Session API](/docs/session-api/).
- Remote sync over HTTP and SSH transfers each remote session's stored Git
  repository and worktree identity to the collector, keeping synced sessions in
  linked worktrees grouped under their project without local filesystem lookups.
  Collector-side project assignments and worktree rules still take precedence.
  See [Remote Access](/docs/remote-access/).
- MCP `search_content` now leaves out archived system messages, such as hook
  output, by default, so agents searching past work no longer mistake injected
  context for what the user typed. Pass `exclude_system: false` to include them.
  Content search results from MCP and the HTTP API mark a match on such a
  message with `is_system: true`. See [MCP Server](/docs/mcp/).
- Scope commit-to-session lookups by repository origin with
  `agentsview why --origin` or the optional `origin` field on
  `POST /api/v1/commits/sessions`. See
  [CLI Reference](/docs/commands/#agentsview-why).
- Session summary exports can include the folder where each local Claude Code or
  Codex session started. Pass `agentsview export sessions --start-folders` to
  add it. See [Session Export](/docs/session-export/).
- Conversation exports can list repositories each session worked in, in
  first-touch order. See [Conversation Export](/docs/conversation-export/).
- `agentsview index embeddings list --format json` and
  `GET /api/v1/embeddings/generations` report `search_endpoint` (without
  credentials) on the active generation so callers can identify which embedding
  server search uses. See [Semantic Search](/docs/semantic-search/).

**Improvements**

- `agentsview db compact` shows live step progress and cuts the write pause on
  large archives nearly in thirds by verifying the compacted copy before swap
  and hard-linking backups on Unix. `POST /api/v1/data/compact` streams progress
  over SSE when requested with `Accept: text/event-stream`. See
  [CLI Reference](/docs/commands/#agentsview-db-compact).
- Startup opens the web UI sooner by moving heavy resyncs and archive
  maintenance off the startup path, reparsing recently changed sessions first,
  restricting data-version upgrades to matching sessions, and batching in-place
  diffs during scoped upgrades. Restarts skip background maintenance that has
  already finished.
- Substring search is faster: PostgreSQL indexes tool inputs and results for
  substring search, and local substring search ranks matches before loading
  message bodies.
- Incremental sync attaches late Codex token counts without a full reread more
  often, and Claude S3 sidecar matching avoids rescanning the bucket listing.
- Hosted PostgreSQL servers refresh model prices at startup and daily when the
  runtime role has the pricing grants in
  [Hosted Raw Sync](/docs/hosted-raw-sync/).
- Dark-mode transcript cards sit on `--bg-surface` with recessed code blocks for
  clearer separation, and the update notice directs users back to the source
  they used to install AgentsView.

**Bug fixes**

- The status bar now highlights failed `[[remote_hosts]]` syncs in red (with
  **Sync failed** on narrow screens). Click, tap, or press Enter to view the
  failure cause and last successful sync time, which is also reported by
  `GET /api/v1/sync/status`. See [Remote Access](/docs/remote-access/).
- CLI commands, MCP tools, and HTTP responses warn when a running daemon is not
  collecting new sessions (for example when started with `--no-sync`).
- An archive restored on another computer with `reporting_machine_id` set now
  stores that computer's new sessions under its own machine for every agent,
  including folders AgentsView finds by default. Before, only folders listed in
  `[[session_sources]]` with a `machine` were credited to the new computer, so
  per-machine reports counted other agents' work as the original computer's.
  Sessions stored before the upgrade keep their recorded machine.
- Foreground `serve` replaces a same-version temporary background daemon, so a
  service can start after a command launched that daemon, including one with
  `daemon_idle_timeout = "0s"`. Sessions continue to be collected after a
  `--no-sync` lookup starts or foreground `serve` replaces a no-sync daemon.
- Containerized servers recover after a hard kill, such as an OOM kill or
  `docker kill`, when the replacement container starts in a new PID namespace.
  `agentsview daemon stop` also clears the stale runtime record.
- Archive capture works on Windows ReFS volumes whose directory entries lack
  file identity information.
- Claude Code and Codex can start the AgentsView MCP server when agentsview is
  installed in a folder that isn't on `PATH`, as app managers often do on
  Windows. `agentsview agent setup` now registers the server with agentsview's
  full path unless `PATH` already finds the same binary, in which case the entry
  keeps the bare `agentsview`. Rerun setup to update an entry that an earlier
  release wrote with the bare name; it doesn't need `--force`.
- Re-reading a growing or edited Codex session keeps export IDs for unchanged
  messages before and after an edit, and keeps checkpoint hashes aligned with
  parsed bytes. Readers receive the edited message and any new reply without
  replacement records for unchanged messages.
- `replica pg push --watch` and `replica clickhouse push --watch` no longer
  retry a failing push about once a minute while the database is down. Each
  retry waits twice as long as the last, starting at the debounce window and
  capped at `--interval` (30 seconds up to 15 minutes by default). The first
  successful push restores the normal pace. A push to an unreachable PostgreSQL
  or ClickHouse server now fails at the connection check, before AgentsView
  scans your local session files, so an outage no longer means a full scan on
  every retry.
- Local sync continues when an HTTP remote stalls, and temporary remote delta
  errors no longer trigger full archive downloads.
- Removed the redundant **Restart now** button from the remote-access auth
  notice in Settings (auth changes already apply on save).
- `agentsview report usage statusline` returns immediately while startup sync is
  running instead of blocking.
- Search by meaning continues building while a session keeps syncing, new
  sessions remain searchable while the tool search index rebuilds, and Recall
  search recovers after interrupted index builds.
- Chrome browser sync continues past individual chats that fail instead of
  aborting the whole run; cancelled imports keep search working, and import
  write failures keep conversations intact.
- Paged session exports keep advancing when sessions gain activity, the first
  conversation export index build finishes even if the caller disconnects,
  exports wait cleanly during archive upgrades, and visible exports return
  archived dialogue before maintenance finishes.
- Antigravity sessions show tool outputs under their tool calls instead of as
  standalone replies, populate visible dialogue text for conversation exports,
  read titles from annotations when summaries are blank, and preserve recorded
  working directories for remote sources.
- Copilot reporting totals allocate across session days, unmirrored Codex usage
  records are counted, OpenCode v2 assistant parts load from `session_part`,
  DeepSeek Harness team/mode events are recognized, and junk skill names from
  shell reads and Nix store paths are ignored.
- Phone-width session headers no longer overlap metadata, and settings files and
  migrations are written atomically.
- Chinese, Japanese, and Korean search keeps finding new messages after a
  canceled write, without restarting the daemon.
- A Claude Code session that stopped updating because its stored message
  numbers drifted from the file catches up on the next sync, without a full
  resync.
- Cursor usage sync names the failed request and exits 1 when Cursor refuses
  the roster or member lookup, so scheduled runs no longer report success; a
  rerun retries only that range. After an archive rebuild, the next unfiltered
  ClickHouse push resends Cursor and xAI usage so the mirror shows full totals.
- The pull request link for a session appears on the next lookup pass after a
  push, even when GitHub refuses lookups for many older branches.
- Updated the bundled DOMPurify sanitizer to 3.5.0 for upstream security fixes.

**Acknowledgements**

- [@rodboev](https://github.com/rodboev) for editing scan folders and sync
  timing in Settings, moving tool-result images and compacting the archive from
  Settings, the reorganized **Settings > General** page, turning on the Friction
  Log from its empty state, linking launched runs, the MCP skills tool rename,
  export and import reliability, remote-host sync failure reporting, and many
  sync, search, and startup fixes.
- [@mariusvniekerk](https://github.com/mariusvniekerk) for CodeBuddy 5.x
  support, full-SHA commit trailers with `--origin` lookups, starting the MCP
  server from agentsview's own path, and Antigravity tool output placement.
- [@wesm](https://github.com/wesm) for syncing remote session project identity,
  crediting restored archives' new sessions to `reporting_machine_id`, faster
  scoped archive upgrades, dark-mode transcript cards, and container recovery
  after a hard kill.
- [@cpcloud](https://github.com/cpcloud) for moving heavy resyncs off the
  startup path and Antigravity conversation export and title fixes.
- [@Shallow-dusty](https://github.com/Shallow-dusty) for declarative worktree
  project mappings and atomic settings writes.
- [@NicholasLea](https://github.com/NicholasLea) for hiding system messages from
  MCP `search_content` by default.
- [@m3lonxd](https://github.com/m3lonxd) for backing off failed watch pushes and
  checking replica reachability before local sync.
- [@smazurov](https://github.com/smazurov) for refreshing hosted PostgreSQL
  model prices.
- [@sjwasko](https://github.com/sjwasko) for the phone-width session header fix.
- [@0xble](https://github.com/0xble) for counting unmirrored Codex usage
  records.
- [@aloneangel45](https://github.com/aloneangel45) for loading OpenCode v2
  assistant parts.
- [@bsbofmusic](https://github.com/bsbofmusic) for recognizing DeepSeek Harness
  team and mode events.

## 0.49.1

<small>2026-12-01</small>

**New features**

- Reporting schema 8 (`--schema-version 8` with `--by-machine`) credits each
  Claude Code and Codex reply's tokens, cost, and agent time to the last
  repository its tools touched, and includes touched repositories in the project
  catalog. Only tool working directories and explicit file paths count as
  repository evidence; replies without that evidence count under the session's
  starting project. See [Reporting Export](/docs/reporting-export/).
- Apps that embed AgentsView can select a bundled `kit-ui` theme such as `quiet`
  by setting `data-kit-theme` on `<html>`.

**Improvements**

- Startup sync after a parser upgrade finishes sooner on archives with large
  tool results. On an archive of 120 Claude sessions with three 8 MiB tool log
  results each, startup sync took 7.1 s instead of 84.1 s.
- Reparsing Claude Code sessions after a parser upgrade uses less memory when
  they have large saved tool outputs. In a replay of 120 sessions with three
  8 MiB saved outputs each, peak memory fell from 379 MiB to 323 MiB.

**Bug fixes**

- `agentsview agent setup` registers its SessionStart hook with `agentsview`'s
  own path when `PATH` does not resolve the same binary, fixing hook execution
  on Windows installs outside `PATH` where setup previously failed with
  `Can't find a usable hook command "agentsview"`. Installs where `PATH` finds
  `agentsview` keep the bare name.
- Conversation exports no longer resend a whole growing Codex session after each
  sync. When sync re-reads the whole session, messages before the first changed
  message keep their export IDs instead of generating replacement records and
  tombstones.
- Remote sync stages SQLite snapshots in the user cache by default and tries
  the platform temp directory first if explicitly set. If the first directory
  cannot hold the snapshot, remote sync falls back to the other.
- Controls on the main pages work from the keyboard and expose accessible names
  for screen readers and speech input. Move between cells in the hour-of-week
  heatmap with arrow keys, or pick a cell with the Day and Hour selectors.

**Acknowledgements**

- [@cpcloud](https://github.com/cpcloud) for faster startup upgrades and lower
  peak memory on archives with large saved Claude tool results, disabling SQLite
  memory statistics, and test parallelization.
- [@mariusvniekerk](https://github.com/mariusvniekerk) for keyboard and
  screen-reader accessibility across the main pages, bundling the `kit-ui` theme
  pack for embedded hosts, and registering the SessionStart hook with
  `agentsview`'s own path.
- [@rodboev](https://github.com/rodboev) for reporting schema 8 per-reply
  repository credit and preserving Codex conversation export IDs across
  full-session rereads.
- [@kvnloo](https://github.com/kvnloo) for staging remote-sync SQLite snapshots
  in the user cache with temp-directory fallback.

## 0.49.0

<small>2026-11-30</small>

**Upgrade notes**

- Activity report schema moves to version 9 so interactive sessions stay in
  concurrency peaks while runs they launched are working. On ClickHouse, upgrade
  the serving client and all pushing clients together; each archive's first push
  republishes session rows once.
- Reporting schema 7 keeps Codex Cloud account keys across
  [artifact folder sync](/docs/artifact-sync/). Upgrade every computer that
  imports from a shared artifact folder; older versions skip those chats until
  upgraded.
- Local Muse Personal archives reclassify scheduled jobs and upkeep runs on
  restart or `agentsview sync`. A machine running an older build against a
  shared PostgreSQL database can clear the automated flag until every machine
  upgrades. Hosted operators run a parser rollout with a fresh run ID until the
  output contains `complete=true`; see
  [Reparse and rollback](/docs/hosted-raw-sync/#reparse-and-rollback).

**New features**

- Write one session's whole conversation as JSON lines with
  `agentsview export conversations session SESSION_ID`. The stream includes a
  header with the archive revision, session and message changes, an optional
  tool summary, and a trailer repeating the message count. Secrets are masked
  unless you pass `--reveal`, and the command exits with code 6 when the session
  is not found. See [Conversation Export](/docs/conversation-export/).
- Find sessions that pushed commits to a pull request's branch in PR search,
  even when they never named the PR. Enable lookup with
  `resolve_push_links = true`, which sends repository and branch names to GitHub
  through `gh`. A push links only when its `git push --porcelain` output shows a
  successful branch update while the PR is open. See
  [Configuration](/docs/configuration/#config-file) and
  [Session API](/docs/session-api/#pull-request-links).
- Embed only prompts or only replies for local search by meaning with
  `roles = ["user"]` or `roles = ["assistant"]` under `[vector]`, and limit
  local message embeddings to chosen agents with `agents = ["claude"]`. Skipped
  messages remain in keyword search. Changing `roles` re-embeds only newly
  scoped messages; removing an agent deletes its vectors and adding one back
  backfills older sessions. See [Semantic Search](/docs/semantic-search/).
- Name a restored archive's new host in per-machine reports with
  `reporting_machine_id` (a 32-character hexadecimal identity) in `config.toml`.
  `hour`, `day`, and `digest` with `--by-machine` report it as
  `local_machine_id`, while the restored history stays under the original
  installation's key. See [Reporting Export](/docs/reporting-export/).
- Reporting schema 7 `--by-machine` exports add Cursor event keys, conversation
  IDs where available, and poll times so integrations can count shared Cursor
  events once across overlapping archives. Codex Cloud chats report under a
  `codex-cloud-account:<key>` origin shared across computers syncing the same
  ChatGPT login so each chat counts once per account. See
  [Reporting Export](/docs/reporting-export/).
- MCP clients in the full and memory profiles can call `agentsview.skills`
  (renamed to `agentsview_skills` after 0.49.1) to list bundled guides and read
  the `agentsview-finding-history` guide for reading messages around a search
  hit and paging through partial reads. See [MCP Server](/docs/mcp/).
- Switch semantic search to a new embedding server with
  `agentsview index embeddings switch <url>`, with no config edits or restarts.
  Select a Kit embedding server with `--api kit`, and clear saved query prefix,
  document prefix, and input suffix with `--reset-recipe`. Switching to Nomic
  v1.5 or Gemini 2 models saves their prefix defaults. See
  [Semantic Search](/docs/semantic-search/).
- Copy a direct link to any message with the link button beside the pin in its
  header. Opening the link scrolls to that message and temporarily reveals it if
  filters hide it. See [Usage Guide](/docs/usage/#direct-session-links).
- Choose **Default**, **Wider**, or **Full** reading width from the session
  **View** menu, sharing the saved setting with **Settings > Appearance**. See
  [Usage Guide](/docs/usage/#message-layouts).
- Close session diagnostics with the **Hide diagnostics** button beside Session
  health. Focus returns to the grade badge, or to session actions for an
  ungraded session.
- Hover a day on the Usage page's **Cost over time** chart to see the day's
  total cost or tokens above the per-series breakdown (counting only the series
  drawn on the chart). See [Token Usage & Costs](/docs/token-usage/).
- Copy a stopped archive for previews with `agentsview archive copy <new-dir>`.
  The copy keeps session history, assets, custom model pricing, and the newest
  supported usage cache, generates a fresh auth token, clears source paths,
  credentials, and replica connections, and starts in archive-only mode. See
  [CLI Reference](/docs/commands/#agentsview-archive).
- On Linux and Windows, `claude -p` and `codex exec` runs started from Claude
  Code or Codex nest under their launcher in the sidebar and
  `get_child_sessions`. Run `agentsview agent setup` to install the SessionStart
  hook, then trust it in Codex's `/hooks`.
- List Roborev's labeled Codex review runs under their caller labels as projects
  by pointing a Codex sessions folder at the log folder. Labels stay intact when
  nested log folders come first or configured folders move.

**Improvements**

- New users can read their recent sessions while the first import runs:
  AgentsView imports the 100 most recently modified sources first (in a
  500-session synthetic test, the server was ready in 0.45 s instead of 30 s).
- Warm restarts with a current archive listen before startup sync so saved
  sessions open sooner, and upgrading a large SQLite archive opens Sessions
  sooner by filling pull request links and message usage counters in the
  background after the daemon starts listening.
- During a scoped upgrade that reparses one agent, the web app and MCP server
  serve saved sessions immediately; the status bar and archive-data API
  responses note that results may be stale, and writes return HTTP 503 with
  `Retry-After` while paused.
- `agentsview serve` serves pages while rebuilding a missing or stale standard
  search index or repairing CJK or substring indexes.
- Substring searches of saved tool activity on local SQLite archives use a new
  index, including multiword searches. Regex searches narrow candidates by
  required fixed text across SQLite, PostgreSQL, and ClickHouse. Broad SQLite
  relevance searches return the first page sooner, and local substring, regex,
  and terms searches time out after two minutes (returning HTTP 504 on the API,
  or the first page without a total in MCP).
- `replica pg push` sends new sessions in pipelined batches of up to 50,
  cutting round trips over high-latency links (in a 100 ms latency test, 100 new
  sessions pushed in 5.5 s instead of 225 s). Changed sessions and `--full`
  re-pushes keep the previous path.
- The Usage page opens sooner after restarts when its cache covers every
  timezone, PostgreSQL Dashboard and Signals load faster on cold start, SQLite
  Dashboard Activity and Velocity stay readable during sync writes, and 30-day
  `agentsview export digest` uses less peak memory.
- With `archive_content = "transcripts"`, once a session has a checkpoint,
  appends to long Claude Code sessions and Codex rollouts avoid re-reading the
  whole file (for `"usage"`, this applies to Claude only).
- Search by meaning reuses embeddings for unchanged chunks when a message grows
  and for identical chunks across messages and sessions.
- Antigravity CLI and ACP sessions display their saved titles in the session
  list, search, and usage views, and Antigravity sessions run through T3 Code's
  ACP harness are discovered automatically.
- MCP server instructions route common session questions to the right tools, and
  PR owner lookups include references found in tool results as well as `gh pr`
  commands with a full URL or `-R`/`--repo` and PR URLs passed to child agents.
- Activity keeps an interactive session in concurrency peaks while runs it
  launched are working, even when filters hide those runs.
- Scrollable panes use zero-gutter overlay scrollbars from `kit-ui`, unchanged
  session tabs skip redundant refetches on BroadcastChannel handoff, failed
  renames preserve drafts with an error message, and the Dashboard no longer
  shows the **Get started** checklist.

**Bug fixes**

- The startup sync worker stays within its memory budget after a parser upgrade
  on archives with large Claude tool results or long Codex sessions and logs
  progress every 30 seconds.
- `agentsview source sync --full` exits non-zero and reports why when another
  connection (such as an open `sqlite3` shell) blocks swapping the rebuilt
  archive, and direct `source sync` failures exit non-zero instead of only
  logging to `debug.log`.
- `agentsview memory session-start --hook` skips the refresh and exits 0 when no
  server is running, so it no longer starts a server that can block a managed
  service restart.
- `agentsview daemon restart` and `agentsview daemon stop` right after a
  background start wait for the start lock instead of failing with
  `startup is still in progress`, and `no_daemon_autostart` is honored reliably.
- Reads during a SQLite archive swap (rebuild or compaction) wait for the
  replacement database instead of failing with HTTP 500.
- The daemon no longer burns a CPU core or polls every watched root when a Codex
  fork's parent rollout is missing; the fork updates when the parent arrives.
- Antigravity sessions using different reasoning levels of one model group under
  one model name in usage reports and the Usage page, with the reasoning level
  shown on the model badge.
- Per-machine reporting exports name a `[[remote_hosts]]` host's sessions by its
  installation identity so one machine no longer appears under two names,
  collector-only archives with `[[remote_hosts]]` finish upgrade rebuilds
  instead of looping on full remote downloads, and remote sync skips unreadable
  child files and subdirectories instead of failing the sync.
- Open tabs using BroadcastChannel live updates no longer open duplicate streams
  or reload transcripts twice, hosted session watches send one update per
  change, and a revision change in one watched hosted session no longer closes
  the shared stream for other tabs.
- The Usage treemap's **Linear**, **Sqrt**, and **Log** scale buttons resize
  tiles rather than only labels (resetting saved old scale values to Linear
  once).
- Claude Code subagent sessions without transcript titles pick up readable
  titles from `.meta.json` (and fall back to the nearest named parent in
  Activity), and forked Claude Code sessions link to their source session and
  store copied messages once.
- Automated headless Claude Code and Codex runs (such as Roborev review panels)
  count as **Automated** in Activity instead of Subagents, and Muse Personal
  scheduled jobs and upkeep runs classify as **Automated** while subagent and
  delegated runs classify as **Subagents**.
- `agentsview source import --type gemini-apps` imports real Google Takeout
  exports and resolves local time zone abbreviations (such as `IST`), with a
  hint to set `TZ` for unknown zones.
- Pi `/skill:` invocations render as a collapsed skill row followed by the typed
  prompt, compacted Hermes sessions skip archived rows and detect em-dash
  compaction boundaries, Anthropic base64 tool-result images are stored and
  indexed for OCR, OpenCode v2 lone UTF-16 surrogates import cleanly, and Devin
  Desktop sessions without messages yet no longer log `missing devin transcript`
  errors.
- Sync stays responsive during online pricing catalog downloads, the
  SessionStart launcher hook waits while Codex initializes its state index,
  ClickHouse Activity reports refresh after session trash/restore or
  relationship changes, Retry stays clickable during background retries on
  failed transcript or Quality loads, and hosted parse workers report startup
  cancellations and timeouts as context errors.

**Acknowledgements**

- [@rodboev](https://github.com/rodboev) for PR search and push-branch links,
  `agentsview index embeddings switch` (with `--api kit` and `--reset-recipe`),
  role and agent embedding filters, chunk embedding reuse, `agentsview archive
  copy`, message link copy, View-menu reading width, launcher nesting for
  `claude -p` and `codex exec`, labeled Roborev Codex runs, Cursor ledger
  exports, MCP routing instructions, startup and search indexing performance,
  removing the Get started checklist, and Claude fork and Activity fixes.
- [@cpcloud](https://github.com/cpcloud) for single-session conversation JSONL
  exports, Codex Cloud account deduplication in schema 7, zero-gutter overlay
  scrollbars, Antigravity CLI/ACP titles, Claude subagent `.meta.json` titles,
  bounded startup worker memory, SQLite archive swap locking, headless review
  classification, BroadcastChannel and Quality retry fixes, and digest memory
  reductions.
- [@mariusvniekerk](https://github.com/mariusvniekerk) for Gemini Apps Takeout
  import fixes, `source sync --full` error handling, deferred PR link backfill,
  Codex missing-parent fork handling, Antigravity ACP discovery in meta-harness
  containers, Usage treemap scaling, and ClickHouse grant documentation.
- [@wesm](https://github.com/wesm) for `reporting_machine_id` host naming on
  restored archives, remote-sync installation identity in exports, Antigravity
  reasoning-level normalization, transcript retry stability, and `0.48.0`
  release documentation.
- [@aloneangel45](https://github.com/aloneangel45) for Hermes compaction and
  archived-row fixes, Anthropic base64 tool-result image normalization,
  collector-only remote-sync rebuilds, skipping unreadable remote entries, and
  OpenCode v2 lone-surrogate tolerance.
- [@freivokh](https://github.com/freivokh) for pipelined PostgreSQL `pg push`
  batches and Muse Personal automated/subagent run classification.
- [@salmonumbrella](https://github.com/salmonumbrella) for serving the bundled
  conversation-history guide over MCP.
- [@Shallow-dusty](https://github.com/Shallow-dusty) for skipping empty Devin
  Desktop sessions until transcript messages appear.
- [@Zaehyeon2](https://github.com/Zaehyeon2) for preserving incremental append
  checkpoints when `archive_content` is restricted.
- [@AurenQY](https://github.com/AurenQY) for showing daily totals in the Usage
  Cost over time tooltip.
- [@gadenbuie](https://github.com/gadenbuie) for rendering Pi `/skill:`
  invocations as a skill row followed by the typed prompt.
- [@timoguin](https://github.com/timoguin) for the labeled **Hide diagnostics**
  close button in session diagnostics.

## 0.48.0

<small>2026-11-22</small>

**Upgrade notes**

- Usage telemetry is off unless you opt in or set `TELEMETRY_ENABLED=1`.
- PostgreSQL semantic search requires pgvector 0.8 or later. On pgvector 0.7,
  `pg serve` reports semantic search unavailable, and CLI and MCP hybrid
  searches return keyword matches. Upgrade pgvector to restore semantic results
  without rebuilding vectors.
- If you turned on built-in search by meaning in another app that uses Kit,
  AgentsView turns it on too. Set `[vector] enabled = false` to keep it off.
  See [Turned on in another app](/docs/semantic-search/#turned-on-in-another-app).
- The **Trends** page is removed from the web UI, and old `/trends` links open
  Sessions. Agent harnesses that read term counts can call the
  `get_term_trends` MCP tool, and `GET /api/v1/trends/terms` still works.
- Chrome Sync users must rerun `agentsview source chrome setup` and reload the
  extension at `chrome://extensions` once. The extension and AgentsView now
  speak a new protocol version, and the extension requests access to
  `chatgpt.com`, `gemini.google.com`, and `grok.com`.
- API clients that read Chrome Sync error codes need the renamed codes:
  `chrome_host_required`, `chrome_sync_running`, `chrome_host_update_required`,
  and `browser_sync_auth_required` replace the `claude_ai_` names
  (`claude_ai_config_invalid` is unchanged). Sync uses
  `POST /api/v1/import/{platform}/sync`; the Claude.ai path stays the same.
- The DuckDB mirror is removed, along with `agentsview replica duckdb` and
  `agentsview duckdb`. You can delete `.duckdb` files; `[duckdb]` in
  `config.toml` and `AGENTSVIEW_DUCKDB_*` variables have no effect. For a
  read-only copy of your archive, use the [PostgreSQL](/docs/pg-sync/) or
  [ClickHouse](/docs/clickhouse-sync/) replica.
- Hosted raw sync operators: the runtime role needs `SELECT, INSERT` on
  `session_usage_totals` and `INSERT, UPDATE` on `excluded_sessions`. Grant them
  as the owner before upgrading, or startup fails with
  `hosted runtime projection privileges for ... are incomplete`. See
  [Provision a hosted instance](/docs/hosted-raw-sync/#provision-a-hosted-instance).
- ClickHouse: upgrade `clickhouse serve` together with pushing clients, because
  pushes now upload only new messages and reuse unchanged session content. Large
  pushes that rewrite at least a quarter of the mirror compact rewritten tables
  when the push user has `GRANT OPTIMIZE ON <database>.*` and
  `GRANT SELECT ON system.parts`. See
  [Compaction after a large push](/docs/clickhouse-sync/#compaction-after-a-large-push).
- ClickHouse: before upgrading, grant the push user
  `SELECT ON system.data_skipping_indices`, along with `system.parts` and
  `system.projections` if it lacks them. Without it, every push fails with
  `reading clickhouse skipping indexes`, the schema upgrade never runs, and
  `clickhouse serve` can refuse to start with an error saying a table "comes
  from an older agentsview version". A serve role that can create tables needs
  the same grant. For XML-managed users, add the `<query>` line to `<grants>`
  and run `SYSTEM RELOAD USERS`. See
  [Required grants](/docs/clickhouse-sync/#required-grants).

**New features**

- Sync ChatGPT history through Chrome from the Import dialog or with
  `agentsview source import --type chatgpt --sync`. Later runs fetch only chats
  whose update time changed, and edited or shortened chats keep their previous
  version in Trash. See
  [Sync ChatGPT chats](/docs/chat-import/#sync-chatgpt-chats).
- Sync text from signed-in Gemini Apps chats through Chrome with
  `agentsview source import --type gemini-apps --sync`. Each chat imports as one
  session. See
  [Sync Gemini Apps chats](/docs/chat-import/#sync-gemini-apps-chats).
- Sync Grok web chats through Chrome while signed in with
  `agentsview source import --type grok-web --sync`. Each import contains the
  text of the branch shown on grok.com. See
  [Sync Grok web chats](/docs/chat-import/#sync-grok-web-chats).
- Press `t` in a session to search typed prompts and jump to one, even in
  transcript history that has not loaded yet. The picker follows the
  transcript's block filters. See
  [Jump to a prompt](/docs/usage/#jump-to-a-prompt).
- Find messages by words in any order on SQLite with FTS5 and on PostgreSQL and
  ClickHouse mirrors. Natural multi-word queries rank exact text first, then
  matches with every word, then partial matches. On SQLite, word matching
  applies to non-CJK queries. See
  [`session search`](/docs/session-api/#agentsview-session-search).
- Find sessions by text inside tool-result images from the search palette or
  `agentsview session search`. Enable `[image_text]` with a loopback GLM-OCR
  endpoint and restart the daemon to index new and retained images. See
  [Image text](/docs/configuration/#image-text).
- Use the PR filter to find sessions whose prompts name a pull request. Local
  archives pick up retained prompt mentions when opened after upgrade. For
  hosted sessions, run
  `agentsview replica pg raw-reparse hosted --run-id <id> --batch-size 64`. See
  [Pull request links](/docs/session-api/#pull-request-links).
- Browse Factory Droid sessions from `~/.factory/sessions/` with subagent links
  when the transcript identifies the parent. Token usage comes from the settings
  sidecar, and subagent usage appears on the parent session. See
  [Session discovery](/docs/configuration/#session-discovery).
- Browse Muse Personal sessions with thinking, tool calls and results, and
  compaction summaries. Have Muse install the AgentsView CLI on its hosted
  machine, sync there, and push to a shared PostgreSQL database. See
  [Muse Personal](/docs/configuration/#muse-personal).
- Report token usage for tools that call model APIs directly with the
  `direct-api` provider (`~/.agentsview/direct-api/`). AgentsView reads
  body-free usage records and counts them on the Usage page. See
  [Direct API sessions](/docs/token-usage/#direct-api-sessions).
- Install conversation search skills and register the MCP server for Claude Code
  and Codex with `agentsview agent setup`. Pass `--check` to inspect setup or
  `--mcp=false` to manage skills while keeping a custom MCP entry. See
  [`agentsview agent setup`](/docs/commands/#agentsview-agent-setup).
- Install AgentsView Memory from the AgentsView repository marketplace for
  Claude Code and choose the server each project uses. The plugin's search agent
  can search past conversations and read source sessions in its own context. See
  [Choose an installation route](/docs/mcp/#choose-an-installation-route).
- First-time users with session history see a **Get started** checklist on the
  Dashboard for opening sessions, searching history, viewing token use, and
  exploring insights. It goes away when completed or dismissed.
- Choose **Match device** in **Settings > Appearance > Theme** to follow the
  light or dark setting reported by your browser or desktop app, switching live
  when that setting changes. See [Theme](/docs/usage/#theme).
- Turn on **Always show year** in **Settings > Appearance** to include the year
  in sidebar dates, message timestamps, the session header, and command palette
  results.
- Apply a saved tool-result image policy with **Restart now** in Settings.
  Servers that cannot restart themselves show manual steps, and remote access
  auth changes apply when saved. See
  [`agentsview daemon`](/docs/commands/#agentsview-daemon).
- Read saved tool results through MCP with `include_results` on
  `get_tool_calls`. Results mask detected secrets, and `result_cursor` reads the
  next chunk of an unchanged result. See [MCP Server](/docs/mcp/).
- Page through large MCP pattern searches, message reads, and tool-call results
  within the response budget. Responses report omitted content and return a
  cursor where paging is supported; for truncated semantic or hybrid searches,
  retry with a smaller `limit`.
- Check MCP call counts, error rates, truncation rates, and empty first-page
  search rates by tool with `agentsview mcp calls`. See
  [Review call outcomes](/docs/mcp/#review-call-outcomes).
- Read compaction summaries with `agentsview session compactions` or MCP
  `get_compaction_summaries`, looking up one session or listing sessions active
  since a timestamp. Daemon-backed reads require API 19 or later, and RooCode
  and legacy Kilo sessions are excluded. See
  [`session compactions`](/docs/session-api/#agentsview-session-compactions).
- List Recall entries by timestamp without a text query using
  `recall list --updated-since` or `--created-since`, or MCP `list_recall`.
  Time-bounded lists include archived entries unless filtered by status. See
  [Recall](/docs/recall/#current-surface).
- Read term counts through MCP `get_term_trends` on daemon, PostgreSQL, and
  hosted backends.
- Wait for startup ingestion or an archive rebuild with
  `agentsview session usage <id> --wait` through the daemon. Archive-only waits
  work with API 15, and waits that refresh require API 17. See
  [`session usage`](/docs/session-api/#agentsview-session-usage).
- Wait for project identification before exporting with
  `agentsview export sessions --wait`. The command starts the local daemon when
  needed and shows progress.
- Include per-session tool summaries (counts, errors, time by tool category, and
  invoked skills) in `agentsview export conversations changes --tool-summaries`.
  Archives last written by an older version need a writable open before listing
  summaries. See
  [Session tool summaries](/docs/conversation-export/#session-tool-summaries).
- Follow session and message changes live over
  `GET /api/v1/changes/stream?after=<cursor>`. The stream resumes from a saved
  cursor and carries token and cost totals and origin machine IDs when
  available. See
  [Follow changes live](/docs/conversation-export/#follow-changes-live).
- Export Cursor account usage with
  `agentsview export hour --schema-version 6 --by-machine <hour>`. Only
  closed-hour events in the unfiltered poll that appear in exactly one numeric
  member query receive account IDs. See
  [Reporting Export](/docs/reporting-export/).
- Search hosted raw-sync uploads by meaning with
  `agentsview session search --pg --semantic` after server-side embedding. Set
  `[vector]` and `[vector.embeddings]` on the server, run
  `agentsview replica pg hosted-provision provision`, and grant the runtime role
  access to the embedding tables. See
  [Provision a hosted instance](/docs/hosted-raw-sync/#provision-a-hosted-instance).
- Read connection secrets from private files with `[kata] token_file`,
  `api_key_file` for Docbank, insights, embeddings, or Recall extraction, and
  `cursor_admin_api_key_file` for Cursor. Configure one source per secret and
  restart the server after replacing a file. See
  [Read secrets from files](/docs/configuration/#read-secrets-from-files).
- Map a gateway model name to a catalog model with `price_as` under
  `[custom_model_pricing."<model>"]`, inheriting that model's rates and pricing
  tiers unless an exact custom rate applies. See
  [Custom model pricing](/docs/token-usage/#custom-model-pricing).
- Connect to Docbank over plaintext HTTP on a trusted private network with
  `integrations.docbank.allow_http = true`.
- Record script and background job failures outside an agent session in the
  daily Friction Log with `agentsview diagnostics append` on SQLite or
  PostgreSQL. Repeated failures with the same source and message group into one
  entry with a count for the day. See
  [`agentsview diagnostics append`](/docs/commands/#agentsview-diagnostics-append).
- With automatic Friction Log filing on, linked Kata issues closed as `done`
  reopen when a saved digest within `backfill_days` records a recurrence after
  the close. The hourly job comments with the recurrence date.
- Add an `Agent-Session` trailer to commits made from a detected agent session
  with `agentsview git-hook install`. If a `commit-msg` hook already exists, the
  installer prints the line to add. See
  [`agentsview git-hook`](/docs/commands/#agentsview-git-hook).
- Compare recorded request costs from supported agents with AgentsView's
  calculations in `agentsview session usage`. Positive recorded costs fill in
  when the catalog has no rate, and Claude Code's recorded session total appears
  separately as **Agent total** when available. See
  [Costs the agent records itself](/docs/token-usage/#costs-the-agent-records-itself).
- Turn on search by meaning and build its index on a fresh install with
  `agentsview index embeddings build`. The command asks for approval before
  setup and requires a writable daemon.
- Capture a CPU profile with `--pprof` when serving the web UI from a PostgreSQL
  or ClickHouse replica.

**Improvements**

- Transcripts show tighter tool-call rows and share a consistent reading column
  across layouts. Choose **Default**, **Wider**, or **Full** in **Settings >
  Appearance > Reading width**.
- Browser tab titles name the open screen, such as Activity or Usage, and open
  sessions include a short identifier in the title.
- Reopening `Cmd+K` after picking a command palette result restores the query
  and filters until you reload the page, highlights your pick if results had
  finished loading, and lets the clear button start a fresh search.
- HTML and Markdown session exports, published gists, and CLI exports with
  message text mask detected secrets by default. Pass `--reveal` for CLI message
  exports or `reveal=true` for local, unproxied API requests. See
  [Secrets in exports](/docs/usage/#secrets-in-exports) and
  [Conversation Export](/docs/conversation-export/#secrets-are-masked-by-default).
- AgentsView sends usage events only after opt-in or an explicit
  `TELEMETRY_ENABLED=1`. Changes to the shared preference take effect on the
  next start.
- The search index check at restart runs much faster on large archives: on a
  148 GB archive, it dropped from over 200 seconds to 0.07 seconds.
- The Dashboard and its agent filter finish sooner after first load on long
  histories. On a synthetic archive of 91,711 sessions and 2,897,301 messages,
  the Dashboard finished in 7.5 seconds instead of 13 seconds after a message
  write (median of five paired runs).
- Saved Tools, Velocity, and Signals panels appear sooner on repeat Dashboard
  visits on SQLite and PostgreSQL, and SQLite and native PostgreSQL reuse them
  after restart when inputs match and no active-since filter is set. SQLite
  Dashboard Tools refreshes only changed sessions after a small sync, and
  PostgreSQL fills frustration counts at startup.
- Unchanged Usage ranges reopen faster on SQLite, and Usage and Activity load
  sooner from an empty cache. Upgrading from 0.47.0 or later to cache format 24
  reuses compatible facts from formats 21 through 23.
- All-time Usage loads faster on native PostgreSQL after a restart or sync once
  the priced cache is ready (on journals newer than version 1). On ClickHouse,
  unchanged prepared Usage selections within cache limits reopen faster after a
  same-day restart, and the all-history range keeps this benefit after a
  next-day restart.
- Activity queries run faster on SQLite and ClickHouse. PostgreSQL month and
  year views reopen sooner when saved report data is available after a graceful
  restart, including after pushes while the server was stopped.
- Repeat global search pages reopen sooner across restarts on SQLite, native
  PostgreSQL, and ClickHouse when query, filters, sort, paging, and searchable
  data are unchanged. PostgreSQL also refreshes saved matches after a sync when
  the saved checkpoint remains usable.
- On SQLite, `session search` stops scanning older sessions once recent exact
  matches fill the page, and filtered multi-word searches rank only matches in
  scope.
- While nobody is watching the archive, the daemon syncs changed session files
  at most once per `background_sync_interval` (default 10 minutes). A CLI or MCP
  read through the daemon keeps the live sync pace for two minutes, so repeated
  reads skip a new catch-up. See [Config File](/docs/configuration/#config-file).
- `agentsview sync` is back in root help with no deprecation warning. With a
  running daemon and up-to-date watcher coverage, manual sync applies watched
  local changes; pass `--rescan` for a full pass.
- When native file watching fails, fallback polling syncs only changed source
  files for Claude, Codex, and supported single-file JSONL providers. See
  [Large Watch Trees](/docs/configuration/#large-watch-trees).
- Remote sync downloads only appended bytes of growing JSONL transcripts when
  both ends support it and the saved tail matches. Offline HTTP remotes now time
  out after 10 seconds instead of 30. See
  [How a sync works](/docs/remote-access/#how-a-sync-works).
- ClickHouse pushes upload only new messages and usage when a session grows, and
  reuse unchanged session content after rebuilds and resyncs.
- File-triggered ClickHouse watch pushes skip writes when the archive has no
  changes for the replica, and daemon-backed PostgreSQL pushes skip repeated
  schema checks while the target schema still matches.
- Help output for `agentsview serve stop` and `agentsview serve restart` now
  names read-only ClickHouse servers.

**Bug fixes**

- AgentsView starts on x86-64-v2 CPUs older than x86-64-v3, such as Ivy Bridge,
  Atom, Pentium Silver, and virtual machines that hide AVX2, BMI2, or FMA.
- Open session tabs share live updates over HTTP/1.1 without blocking new pages.
  Selected-session live updates require API 28, and reloading shows new messages
  on API 27.
- MCP session tools accept an unambiguous plain UUID, and opening a session by
  that URL keeps it in the address bar. Older remote servers before API 29 still
  require full stored IDs for required MCP lookups.
- MCP content search accepts `concepts` with `mode: "hybrid"` and lists a
  session's messages in order when given `session_id` without `pattern` or
  `concepts`.
- MCP errors for unknown arguments list the accepted names. Empty session search
  pages caused by matches active in the last 10 minutes report their count and
  suggest `include_active: true`.
- Failed page and transcript loads show an error message and **Retry** instead
  of an empty page. The command palette retries a transient full-text search
  error once and offers **Retry** if it still fails.
- Live transcript refreshes no longer jump back to the current find match when
  new messages arrive.
- Pages served from PostgreSQL, including hosted PostgreSQL, wait for a
  connection when the pool is busy and stay within the login role's connection
  limit. Broad PostgreSQL session searches from MCP server mode and the command
  palette can complete past `--write-timeout`.
- ClickHouse global search uses less per-query memory so large searches return
  results instead of failing with an HTTP 500.
- CockroachDB 25.4.6 finishes schema setup and accepts session pushes.
- Hosted raw sync accepts uploads when the published container runs as a
  non-root UID with no passwd entry (`DOCBANK_LOCK_DIR=/data/docbank-locks`).
  Non-container installs with such a UID still need `DOCBANK_LOCK_DIR` set.
- Daemon-backed PostgreSQL and ClickHouse push watches follow committed archive
  changes on API 27 or later, even when daemon and client source roots differ.
- Remote syncs requested through the daemon finish even if the requesting client
  disconnects. On Windows, refused or unreachable remotes are skipped and
  reported as offline.
- On macOS, live sessions keep updating after FSEvents drops events, and watches
  on folders one level deep avoid a failure that could hang the daemon.
- Daemon restarts on Windows wait for the old process's archive write lock and
  reopen the archive while an old shared-memory mapping lingers.
- AgentsView Desktop on Windows can unpack Deflate-compressed in-app updates
  again. On affected Windows releases starting with 0.43.0, quit AgentsView and
  run the release's `AgentsView_<version>_x64-setup.exe` once by hand.
- The desktop loading screen shows database preparation and initial sync
  progress during background startup.
- `agentsview serve` keeps its chosen port bound through startup when using
  `--port 0` or when the default port is occupied.
- Claude.ai Chrome Sync skips chats whose list entry is missing the current leaf
  field instead of reporting an error for each one.
- `agentsview source cursor sync-usage` paces requests and retries rate-limited
  (`429`) or server-error pages, printing each wait to stderr. See
  [`source cursor sync-usage`](/docs/commands/#agentsview-source-cursor-sync-usage).
- Cursor IDE chats in the `_v: 18` format import again, and Mistral Vibe 3.1
  sessions sync from their unified stores.
- Compacted Grok Build sessions keep earlier turns, show a divider with each
  compaction summary when source history is available, and display tool calls.
- Codex transcripts show readable reasoning summaries as thinking blocks and
  compaction dividers, and separate model calls with identical token counts no
  longer collapse into one.
- Antigravity sessions read workspace folders for project and working directory
  from `conversation_summaries.db` and nest sub-agent conversations under their
  parent. Antigravity CLI summary imports keep the typed prompt when a skill
  expands in the same step.
- DeepSeek Harness messages keep their native IDs, so pins and exported message
  IDs survive live rescans.
- Sessions from `<repo>.<branch>` sibling worktrees group under their repository
  when the checkout is missing from disk and the suffix matches the recorded
  non-default branch.
- OpenCode, Kilo, and MiMo Code usage counts reasoning tokens at the output rate
  when output excludes them, reparsing existing sources in place.
- Usage totals include recorded tokens from replies with no visible text or tool
  call for Codex, OpenCode, Kilo, MiMo Code, iCodeMate, OpenClaw, QClaw, Forge,
  Cline, and Gemini CLI. Claude responses with a message ID count once when
  split by tool results, even without `requestId`.
- Gemini 4 display names in Antigravity, bare `gemini-4-*` model IDs, and older
  Antigravity display names such as `Gemini 3.5 Flash (High)` match Google's
  catalog rates. Exact custom rates still win.
- Activity reports pick up changes when pricing refreshes.
- Built-in local embedding server builds retry timed-out batches in smaller
  pieces, and concurrent SQLite Message and Recall embedding builds can publish
  without locking errors.
- PostgreSQL pushes stop if the local embedding index contains an all-zero
  vector; run `agentsview index embeddings build --repair-invalid` and retry.
- In managed Caddy mode with `require_auth`, failed stream requests no longer
  leave bearer tokens from request URLs in the daemon log, and bearer tokens are
  compared in constant time. See [SSE Endpoints](/docs/remote-access/#sse-endpoints).
- Growing Codex sessions no longer add deletion records for unchanged messages
  on in-place updates. The daemon prunes expired records without native message
  IDs, and `agentsview db compact` reclaims space on disk.
- Commit links recover from older Codex shell calls that recorded Git commands
  as argument lists. In PostgreSQL and ClickHouse replicas, a retained link
  pushed by another archive no longer replaces a live session's prompts for the
  same commit.
- Prune removes matching parent and child session chains in one pass.
- Full transcript parses count dropped oversized JSONL records (over 64 MiB) and
  undecodable OpenCode, Shelley, and Forge rows in the session's malformed-lines
  badge and sync summary.
- `capture report` returns `finalization_timeout` when the wait expires before
  the first session lookup completes.
- Shared JSONL discovery isolates inaccessible subtrees during scoped traversal,
  and Pi, OMO, and StepCode discovery skips `subagent-artifacts`.
- The AgentsView Memory plugin's search agent starts cleanly in Claude Code.
- A busy daemon logs a held-WAL warning only when three consecutive checkpoints
  stop at the same point.
- Usage → Projects labels sessions without a project as "Unassigned project",
  and full resyncs preserve project identity for sessions that gained a working
  directory.

**Acknowledgements**

- [@rodboev](https://github.com/rodboev) for word-order search across SQLite and
  mirrors, PR prompt links, MCP paging, `get_tool_calls` results,
  `agentsview mcp calls`, plain UUID resolution, compaction summaries, Recall
  timestamp listing, `session usage --wait`, Cursor account reporting, hosted
  server-side embeddings, Get started checklist, Settings restart, Always show
  year, browser tab titles, the Claude Code marketplace plugin, and Dashboard,
  Usage, Activity, and search performance.
- [@cpcloud](https://github.com/cpcloud) for x86-64-v2 CPU compatibility and
  removing DuckDB, ClickHouse incremental message and usage pushes, Activity and
  search speedups, `--pprof` on replica serve commands, and `serve` port binding
  and help updates.
- [@mariusvniekerk](https://github.com/mariusvniekerk) for ChatGPT, Gemini
  Apps, and Grok web Chrome Sync, the `t` prompt picker, Match device theme, the
  calmer transcript layout and Reading width, secret masking in exports, reading
  secrets from files, removing the Trends page and adding `get_term_trends`,
  parser and usage accounting fixes across Codex, Grok, Vibe, Cursor, and
  Antigravity, Windows updater and macOS sync fixes, and documentation editing.
- [@wesm](https://github.com/wesm) for per-session tool summaries in
  conversation exports, background sync cadence and daemon-backed manual sync,
  incremental remote transcript downloads, Gemini 4 pricing, and release
  documentation and screenshots.
- [@salmonumbrella](https://github.com/salmonumbrella) for Muse Personal
  sessions, `agentsview git-hook` session trailers, Docbank `allow_http`,
  skipping unchanged Hermes sessions, and the Go toolchain update.
- [@iainlane](https://github.com/iainlane) for daemon-backed push watch
  notifications, isolating inaccessible discovery scopes, and excluding Pi
  subagent artifacts from discovery.
- [@biggestbinary](https://github.com/biggestbinary) for Direct API sessions and
  `price_as` custom model pricing.
- [@andrew05060414](https://github.com/andrew05060414) for Chrome Sync across
  ChatGPT, Gemini Apps, and Grok web, the Claude.ai leaf-field fix, and
  Antigravity workspace and sub-agent parent support.
- [@harryy2510](https://github.com/harryy2510) for finishing and updating the
  Factory Droid session provider.
- [@sra](https://github.com/sra) for the original Factory Droid session provider
  implementation.
- [@nachocab](https://github.com/nachocab) for restoring the last search in the
  command palette after picking a result.
- [@durandom](https://github.com/durandom) for grouping dot-separated sibling
  worktrees under their repository.
- [@coagmano](https://github.com/coagmano) for retrying rate-limited Cursor
  usage sync requests.
- [@reidliu41](https://github.com/reidliu41) for showing startup progress in the
  desktop loading screen.
- [@gordonwoodhull](https://github.com/gordonwoodhull) for preserving scroll
  position during live refreshes while using in-session find.
- [@azylman](https://github.com/azylman) for keeping only push-window
  fingerprints in PostgreSQL push boundary state.
- [@lokkju](https://github.com/lokkju) for updating hosted PostgreSQL runtime
  role grant documentation.

## 0.47.0

<small>2026-11-09</small>

**Upgrade notes**

- The first local startup builds a new search index before serving requests.
  Allow about a minute per 2 GB of message text. The index adds about a fifth of
  the message text size to the archive.
- PostgreSQL and ClickHouse rewrite stored message text once on their next push.
  ClickHouse also reprices its usage once during that push, so Usage reads are
  slower until it finishes.
- Sessions from affected agents are reprocessed automatically. Run
  `agentsview source sync` before using offline reports, so Codex Fast sessions
  get Fast prices.
- PostgreSQL archives now keep a change journal. It needs `CREATE` on the schema
  and `TRIGGER` on the watched tables. Roles without these privileges keep
  working without it.
- Commands now live under `source`, `report`, `replica`, and `index`. Older
  names keep working for at least one release and print their replacements. See
  the [command migration](/docs/commands/#command-migration).
- `agentsview serve` in the foreground now exits with status 1 when another
  server is already running, so service managers retry.
- Under `AGENTSVIEW_MODE`, a `[vector]` server that reads its key from
  `AGENTSVIEW_EMBEDDINGS_API_KEY` through `api_key_env` now stops startup.
  Rename that variable.
- After upgrading a hosted deployment, schedule retained sources with
  `agentsview replica pg raw-reparse` under a new run ID to import sources that
  were too large before.

**New features**

- Review daily problems in the [Friction Log](/docs/quality/#friction-log),
  including corrections, tool errors, and recurring patterns linked to exact
  messages. Browse dates, download Markdown, or read findings through the CLI
  and MCP. Enable it with `[friction] enabled = true`.
- Turn Friction Log patterns into [Kata](/docs/kata/#file-friction-log-patterns)
  issues, link existing issues, or remove links from the page or CLI. Enable
  hourly automatic filing with `[friction.kata] auto_file = true`.
- Generate an optional model-written Friction Log summary with your configured
  insights provider. Summaries run only when requested and stay attached to the
  reviewed digest.
- Find the recorded session and prompt behind code with
  [`agentsview why file.go:120-140`](/docs/commands/#agentsview-why) or
  `agentsview why --commit <sha>`. List a session's recorded commits with
  `agentsview session commits <id>`.
- Turn on [search by meaning](/docs/semantic-search/) from Settings or the
  search palette without editing configuration or restarting. Local
  installations use an available Ollama server or download the built-in
  embedding server with progress.
- Find sessions covering two to five concepts through MCP or the content search
  API. Results include a supporting passage for each concept.
- Browse saved Claude and Codex history from
  [Docbank archives or backup snapshots](/docs/configuration/#history-from-a-saved-archive)
  alongside local sessions. Imported history remains searchable when the archive
  is disconnected.
- Find matching
  [Docbank file versions](/docs/configuration/#find-transcript-images-in-docbank)
  beneath retained transcript images and attachments. The optional integration
  also exposes matches through the API and MCP.
- Import Open Interpreter sessions with their own label, usage totals, and
  resume commands. Command Code v3 sessions also import with thinking, tool
  calls, and token usage.
- Browse Kiro CLI subagent runs beneath their launching sessions, including
  nested subagents. The launching transcript shows each delegation's prompt and
  result.
- Choose [message colors](/docs/usage/#message-colors) and a Color-blind safe
  chart palette in Settings > Appearance. Optional message markers, chart
  patterns, and dashed trend lines distinguish content beyond color alone.
- Diagnose an expensive session with
  [`agentsview session diagnose <id>`](/docs/session-api/#agentsview-session-diagnose).
  The report combines usage, context growth, compactions, large tool results,
  retry runs, and child-session links.
- Inspect per-session tokens and costs through MCP `get_session_usage`,
  including model totals and request breakdowns. Batch CLI lookups use
  [`agentsview session usage-batch <id>...`](/docs/session-api/#agentsview-session-usage-batch).
- Import xAI billing CSV files with
  [`agentsview usage grok <csv>`](/docs/token-usage/#xai-account-usage-csv).
  Reimports deduplicate billing records, but overlapping local sessions or
  Cursor billing imports may double count usage.
- Filter hosted sessions, searches, analytics, and usage by contributing source
  devices. Sessions supplied by several selected devices count once.
- Run PostgreSQL serving and watched local ingestion together with
  `agentsview replica pg serve --push-watch`. Add `--embed` to build and publish
  embeddings in the same process.
- Export visible dialogue with
  [`--text-mode visible`](/docs/conversation-export/#export-classified-dialogue),
  omitting structured tool and reasoning content. Reporting exports support
  [hourly snapshots by originating machine](/docs/reporting-export/#report-an-archive-that-contains-several-machines)
  with `--schema-version 5 --by-machine`.
- Discover commands from a task description with
  [`agentsview cli search`](/docs/commands/#find-a-command-by-task). Inspect
  supported agents, session folders, and captured details with
  [`agentsview source list`](/docs/commands/#agentsview-source-list), without a
  daemon or archive.
- Retry failed hosted parse jobs after fixing their cause with
  `agentsview replica pg raw-reparse --repair`.
- Run PostgreSQL and ClickHouse push services beside your own collector with
  `service install --no-start-daemon`.
- Pass the embeddings API key to containers through
  `AGENTSVIEW_EMBEDDINGS_API_KEY`.

**Improvements**

- Usage loads faster on large archives. In separate 30,000-session benchmarks,
  repeat visits drop from about 24 seconds to under a second on PostgreSQL.
- Activity, Signals, Trends, and session statistics load faster through reduced
  reads and reuse of unchanged results. ClickHouse session navigation also stays
  responsive while dashboard queries run.
- Session lists and long transcripts open and scroll with fewer stalls. Sidebar
  rows appear before their titles finish loading, and code highlighting blocks
  the page less.
- Sidebar and content searches return sooner, including substring, regex, and
  multi-term searches.
- Archives take less space. Message text is stored once when its search text is
  identical. On a test archive with 1.05 million messages, the messages table
  shrank from 3.0 GiB to 2.0 GiB.
- Imports, archive rebuilds, and live Claude and Codex updates finish sooner.
  PostgreSQL pushes preserve unchanged transcript sections, and S3 sync reuses
  shared Codex parent downloads.
- Usage charts refresh automatically while visible and catch up when you return.
  Hidden tabs cancel pending Usage queries instead of holding browser
  connections.
- Usage charts omit zero-value tooltip rows and group positive series below 0.5%
  into Other. Token Attribution adds Linear, Sqrt, and Log choices for treemap
  label sizes.
- Activity timelines merge narrow bars into readable time intervals on smaller
  screens while preserving totals and selection accuracy.
- Read Claude hook-command output in collapsible cards controlled by the Hooks
  filter. Hook text is searchable and appears in HTML and Markdown exports.
- See recorded reasoning effort on Pi-family and Posit Assistant messages.
- Failed commands include specific recovery hints and structured JSON
  diagnostics where supported.
- Reduce background work while idle or on battery. Local sync pauses after ten
  idle minutes and resumes on archive access; scheduled embedding builds, Recall
  model passes, and archive audits wait for AC power. Set `sync_interval` to
  adjust watcher-triggered sync frequency.
- Keep using AgentsView while Claude.ai Sync runs by closing its dialog; only
  Stop cancels the run within the page. Closing or reloading the page still ends
  Sync. An
  [organization allowlist](/docs/chat-import/#choose-which-organizations-sync-imports)
  also limits future imports after a restart.
- Recover useful search results when search by meaning is unavailable. Hybrid
  CLI and MCP searches return keyword matches with an explanation, and empty
  searches report matches hidden by session filters.
- Check stalled PostgreSQL and ClickHouse push watchers with status
  `--max-stale`. Status reports failed, overdue, or unfinished pushes with a
  nonzero exit code.
- See what each watcher-triggered sync read and why sessions were held for retry
  in `debug.log`.
- Homebrew builds tell you to run `brew upgrade agentsview` instead of replacing
  themselves.

**Bug fixes**

- Usage totals include blank Claude thinking responses, unfinished Copilot CLI
  sessions, and Hermes or Augure Desktop background model calls.
- Codex Fast-tier sessions use Fast rate estimates. ClickHouse uses the latest
  Copilot-reported session cost.
- VS Code Copilot and Positron replies keep updating as they grow, preserve pins
  and notes through rebuilds and pushes, and render without duplicate-tool-call
  failures.
- DeepSeek Harness sessions import when logs contain job lifecycle events or
  compressed frames without checksums.
- Claude channel and peer messages remain visible and searchable. Slash commands
  containing `<` in their arguments no longer disappear or leave answers beneath
  the wrong prompt.
- Codex forks link to their source sessions. Pi subagent runs and OMP parent
  links also receive the correct relationships.
- Archive rebuilds complete despite unavailable Codex fork parents while
  preserving saved child history. The Sync button performs required rebuilds and
  reports failures.
- Remote and temporary worktree sessions reuse established repository project
  names when recorded repository evidence supports the match. Explicit
  assignments and mapping rules retain priority.
- All-history Usage opens during startup price refreshes without internal
  errors. Concurrent Usage requests in a new time zone avoid database-lock
  failures.
- Analytics panels remain usable when another panel fails. Failed panels show
  their own error and Retry control, and old filter results no longer appear
  current.
- Activity's Sessions table keeps its selected sort order and column widths
  after syncs.
- Desktop windows reconnect after daemon exits or endpoint changes, accept
  localhost and IPv6 loopback endpoints, and avoid reloads caused by archive
  contention. The Linux AppImage also starts on affected Wayland systems.
- Explicitly started daemons stay running until stopped. Daemon restart also
  completes in Linux containers whose exited children remain unreaped.
- Claude and Codex Cloud transcripts show generated images inline with full-size
  viewing. Codex code-mode `wait` calls show their returned output, and Codex
  Cloud tool calls no longer appear twice.
- Hosted search and session browsing remain consistent during incoming uploads
  and publication. Empty source files upload successfully, and permanent upload
  rejections stop retrying indefinitely.
- Background skill discovery avoids protected macOS folders by default. Live
  watches recover after macOS session folders are recreated, and large Linux
  archives retain watches beyond 8,192 folders.
- Transcript-only archives stop reporting retries based solely on repeated tool
  names. Session links using an unambiguous raw UUID also open correctly.
- PostgreSQL `fts` searches honor `AND`, `OR`, `NOT`, and parentheses in quoted
  queries.

**Acknowledgements**

- [@rodboev](https://github.com/rodboev) for finding the prompt behind code,
  search by meaning setup, idle and battery behavior, faster Usage and Activity,
  and sync, daemon, and Copilot fixes.
- [@cpcloud](https://github.com/cpcloud) for the faster search index, smaller
  archives, ClickHouse and Activity performance, generated images in
  transcripts, and viewer fixes.
- [@mariusvniekerk](https://github.com/mariusvniekerk) for Open Interpreter
  support, message colors and the color-blind palette, multi-concept search,
  `get_session_usage`, xAI billing import, stalled-push checks, and Codex fork
  fixes.
- [@salmonumbrella](https://github.com/salmonumbrella) for Friction Log digests,
  Docbank file lookup, `session diagnose`, grouped commands and recovery hints,
  `cli search`, and combined PostgreSQL serving and ingestion.
- [@wesm](https://github.com/wesm) for the Friction Log page, CLI, and Kata
  filing, Docbank archive browsing, classified dialogue and by-machine exports,
  and reproducible documentation screenshots.
- [@reidliu41](https://github.com/reidliu41) for desktop reconnection and
  startup fixes and shell completion docs.
- [@vzd3v](https://github.com/vzd3v) for source-device filters and consistent
  hosted reads.
- [@tpn](https://github.com/tpn) for faster Usage cache fills and PostgreSQL
  pushes.
- [@andrew05060414](https://github.com/andrew05060414) for DeepSeek Harness
  imports, PostgreSQL `fts` query handling, and keeping tests off wildcard
  listeners.
- [@gadenbuie](https://github.com/gadenbuie) for reasoning effort on Pi and
  Posit Assistant messages.
- [@Michal-Fularz](https://github.com/Michal-Fularz) for Command Code v3
  sessions.
- [@hskiba](https://github.com/hskiba) for Kiro CLI subagent sessions.
- [@Eldorado-ling](https://github.com/Eldorado-ling) for Claude hook output
  cards.
- [@Devehab](https://github.com/Devehab) for treemap label sizing.
- [@Zaehyeon2](https://github.com/Zaehyeon2) for the Claude.ai organization
  allowlist.
- [@zerone0x](https://github.com/zerone0x) for sharing S3 Codex parent
  downloads.
- [@gezerui888](https://github.com/gezerui888) for preserving peer messages.
- [@nachocab](https://github.com/nachocab) for slash commands containing `<`.
- [@biggestbinary](https://github.com/biggestbinary) for Copilot usage receipts.
- [@chikei](https://github.com/chikei) for OMP subagent parent links.
- [@ianpittwood](https://github.com/ianpittwood) for pi-subagents relationships.
- [@orshih6](https://github.com/orshih6) for DeepSeek Harness job events.
- [@mvanhorn](https://github.com/mvanhorn) for the Linux AppImage Wayland fix.
- [@MaxFreedomPollard](https://github.com/MaxFreedomPollard) for accurate search
  counts in tool summaries.
- [@macollins27](https://github.com/macollins27) for the portable docs build.

## 0.46.1

<small>2026-10-22</small>

**Improvements**

- Antigravity CLI sessions show plaintext transcripts with model and token usage
  attached to the matching model replies.

**Bug fixes**

- Antigravity sessions parse again on read-only mounts, including read-only
  Docker volumes.
- Archived Antigravity CLI replies stay intact when the session database cannot
  be read.
- Repeated prompts remain separate turns in Antigravity CLI sessions. Existing
  archives are reprocessed to recover missing turns.
- Docker builds no longer fail because a required Claude.ai Chrome extension
  file is missing.

**Contributors**

Thanks to [@azylman](https://github.com/azylman) for the Antigravity fixes in
[#2337](https://github.com/kenn-io/agentsview/pull/2337), and
[@wesm](https://github.com/wesm) for the container build fix in
[#2404](https://github.com/kenn-io/agentsview/pull/2404).

## 0.46.0

<small>2026-10-22</small>

**Upgrade notes**

- The first startup rebuilds affected archives to preserve Codex undo history
  and repair session identities. Existing history remains browsable with a
  stale-data warning during full rebuilds; changes pause until the replacement
  is ready. Allow time for the rebuild and subsequent mirror pushes. See
  [archive upgrades](/docs/configuration/#database).
- PostgreSQL and ClickHouse mirrors need refreshed dialogue search data.
  Hosted deployments must apply the new runtime grants before upgrading.
  Follow [message search](/docs/session-api/#agentsview-session-search) and
  [hosted provisioning](/docs/hosted-raw-sync/#provision-a-hosted-instance).
- Containers now require a bearer token. Set `auth_token` in `/data/config.toml`
  or mount a token file with `AGENTSVIEW_AUTH_TOKEN_FILE`. See
  [container deployment](/docs/configuration/#container-deployment).
- Reporting schema 3 remains the default. Schema 5 replaces the unreleased
  schema 4; integrations adopting it must fetch new project keys and refresh
  saved digests. See [reporting exports](/docs/reporting-export/).
- Session summary exports now use schema 7. Consumers must accept
  `model_usage: null` when Codex cloud token counts are unknown. Upgrade
  [artifact folder sync](/docs/artifact-sync/) importers as well.
- Older Hermes cron sessions whose original sources are gone remain individual
  sessions unless they already have a stored job ID.
- Restart MCP content searches begun before upgrading; use the new
  continuation's `activity_cutoff` with its cursor.
- On Windows, stop the daemon before downgrading to 0.45.x or earlier.

**New features**

- Sync Claude.ai chats through Chrome, including Google sign-in. Run
  `agentsview chrome setup`, load the printed extension folder at
  `chrome://extensions`, and restart AgentsView before using Import >
  Claude.ai.

- Import ChatGPT dot, Codex web, and Codex cloud task chats as searchable
  sessions with the opt-in `codex-cloud` source. Chats without token counts
  show OpenAI's plan usage figures. Configure this source on one machine only.

- Record Codex cloud token usage with optional `live_tokens = true`. Capture
  covers only turns heard live, and connecting can send queued messages.
  Sessions with incomplete capture show a "partly captured" note.

- Preserve a retired computer's Claude and Codex history with `archive capture`
  and `archive import --seed`, including stars, pins, names, and original
  files. Archive commands also extract originals and verify backups. Use a
  separate data directory for new local sessions.

- Sync remote Linux and macOS machines over SSH without manually installing
  AgentsView or running a remote daemon. Set `transport = "ssh"` in the remote
  host configuration. SSH authentication must work without a prompt.

- Browse and search Muse Code sessions, including tool output, child sessions,
  token usage, and costs.

- Browse and search fx schema 4 sessions with tool output and child sessions.
  Costs appear when an older fx version saved usage data.

- Find sessions by label, linked pull request, or launcher. Claude Code pull
  request links appear on session pages and in CLI, API, and MCP results.
  Linked workers contribute to their launcher's total cost.

- Group model variants in Usage with `[model_aliases]` in `config.toml`. Each
  variant retains its own pricing before totals combine. Restart AgentsView
  after editing the groups.

- Narrow Usage totals and charts by selecting an item in the cost breakdown
  panel. Open `hermes-cron` to compare individual jobs, with renamed jobs and
  continued runs grouped together.

- Analyze a session's tool effectiveness from its actions menu. Reports mark
  conclusions as helped, did not help, or unclear and link each conclusion to
  the calls it cites.

- Compare empty-result, repeat-call, and recovery rates in Tool Usage under
  project and date filters. Click a nonzero rate to inspect contributing
  sessions and calls.

- Ask connected assistants about file edits, tool calls, child sessions,
  Activity reports, tool usage, and cost comparisons through eight new
  read-only MCP tools. Built-in guide search works offline. `list_sessions`
  also accepts `include_one_shot: true` for single-prompt sessions.

- Remove an agent's archived history with `agentsview prune --agent <name>`. The
  filter combines with project and date filters and includes matching sessions
  in Trash. Prune also deletes matched source files, except shared app-owned
  stores.

- Sort Activity reports by Session or Model across pages. Cleanup, worktree
  mapping, and session health tables also support sorting by their data
  columns.

- Build and push embeddings in one process with `pg push --embed`. Containers
  accept deployment and embedding settings directly through environment
  variables, and the container image now requires a bearer token.

- Sign native HTTP reader and raw-sync requests with an independent HMAC key. A
  separate machine listener enforces signatures, existing authentication, and
  reader or contributor grants.

- Export repository-scoped activity and usage with reporting schema 5. Known
  repositories remain selectable when other sessions share their project name.
  Integrations adopting schema 5 must fetch new project keys and refresh saved
  digests. Schema 3 remains the default.

- Record corrections, tool errors, workarounds, and repeated patterns with the
  opt-in [Friction Log](/docs/configuration/#friction-log). Background review
  stores findings for later reporting; it is off by default.

**Improvements**

- Browse and search the existing archive while a full rebuild runs. Results
  carry a stale-data warning, and changes pause until the replacement is
  ready. Failed startup rebuilds retry automatically.
- Keep new local sessions arriving in the archive and UI while a PostgreSQL or
  ClickHouse push runs.
- Resume interrupted full PostgreSQL and ClickHouse pushes.
  Recent sessions transfer first, and summaries show resumed progress and why
  a full transfer runs. Passing `--full` discards unfinished progress and
  starts over.
- Load Usage and Activity faster on large archives. The daemon prepares daily
  usage totals after sync, and the Usage page starts its model comparison
  alongside totals.
- Keep quick page reads responsive while slow SQLite analytics run. Large
  session trees also load faster instead of remaining at "0 SESSIONS" or
  "LOADING".
- Keep semantic indexing up with long-running sessions by re-embedding only the
  newest portion of an assistant run. The first build after upgrading
  re-embeds oversized runs once.
- Transfer less data during HTTP remote sync by leaving unchanged transcripts
  out of downloads. Updated peers use Zstandard compression, and combined
  rebuilds prepare several remote hosts at once.
- Push ClickHouse embeddings in batches to reduce transfer time. Large archives
  also support a configurable `push_batch_size` for session transfers, with
  higher values using more memory.
- Sync only changed Hermes and Augure Desktop sessions instead of rewriting
  every session in their shared database. Unchanged remote imports also avoid
  repeated parsing after a one-time refresh.
- Show Antigravity IDE and local Qoder sessions by their app-saved titles,
  including existing sessions. Names set in AgentsView take precedence. Qoder
  renames appear at the next sync.
- Show the recorded starting branch for Codex, TraeX, and Augure Code sessions.
  Recorded repository identity also survives a missing checkout or changed
  remote.
- Use provider-reported billed costs for gptme messages when available,
  including zero. Estimate-only messages retain catalog pricing, and
  provider-routed model names resolve catalog prices.
- Return stored session usage without waiting for full startup ingestion.
  Targeted refresh failures retain those totals with a warning.
- Reuse MCP daemon connections to reduce repeated discovery delays.
- Refresh open session lists after imports, uploads, and restores.

**Bug fixes**

- Preserve Codex undo history and daily usage as linked continuations instead of
  letting rollout files replace one another. Older Desktop undo files also
  link back to their thread. The upgrade rebuilds existing archives and
  preserves supported saved annotations.
- Keep Codex rollouts under their own thread when a file contains another
  thread's metadata, preventing one transcript from replacing another.
- Read older Codex rollouts after Codex compresses them to `.jsonl.zst`.
  Decoding failures leave archived messages intact.
- Import current Mistral Vibe sessions from its unified store, including running
  turns, tool output, child sessions, and token usage.
- Import DeepSeek Harness v4 and newer TraeX transcripts with their messages,
  tools, and usage. OpenClaw databases with compressed events also sync
  without blocking healthy sessions.
- Preserve both Cursor conversations when S3 imports contain the same session ID
  in different projects.
- Keep archived Claude and iCodeMate CLI tool output after Claude Code deletes
  its external tool-result files.
- Preserve Hermes and Augure Desktop's shared app database when pruning
  sessions. Dry-run and deletion summaries report source files left in place.
- Keep message jumps in view while nearby rows finish rendering. Background tabs
  also release browser connections so new session tabs no longer hang at
  "Loading messages...".
- Limit SQLite message matches and snippets to conversation text after reparse.
  Use `--in messages` for dialogue and `--in thinking` for reasoning. Ordinary
  session search still includes the full transcript.
- Fill MCP content-search pages with eligible older matches instead of excluding
  active sessions after applying the limit. Restart searches begun before
  upgrading.
- Accept displayed machine names in filters across the web UI, CLI, API, and
  MCP. Unknown or ambiguous names return an explanatory error.
- Allow chart palette and zoom changes on read-only servers without editing
  configuration files by hand.
- Keep archive commands working when unrelated configuration sections are
  invalid. SSH remote sync also ignores server-only configuration errors.
- Stop repeated Antigravity and Gemini imports caused only by SQLite bookkeeping
  changes. Recovered file watchers also stop rescanning the entire Claude
  folder.
- Avoid rewriting unchanged PostgreSQL messages and usage events during
  metadata-only pushes. Shared PostgreSQL mirrors also stop reporting other
  machines' unrelated vector sessions as conflicts.
- Prepare ClickHouse usage totals on filesystems that cannot exchange tables,
  including NFS. Unsupported-exchange errors appear once per server start
  instead of on every push.
- Produce stable reporting digests when several checkouts or worktrees share a
  repository.
- Wait through concurrent daemon restarts and preserve host daemon discovery
  across process namespaces. Auto-starting commands report a held archive lock
  instead of launching a server that cannot open it.
- Keep Windows daemon commands from marking the entire data directory as changed
  for backup and sync tools. Stop the daemon before downgrading to 0.45.x or
  earlier.
- Honor `DO_NOT_TRACK=1` and suppress telemetry in CI and non-release builds.
  Browser telemetry also waits for the selected server's response before
  sending further reports.
- Reject compromised eMudhra/emSign certificate chains in HTTPS connections and
  desktop updates. Linux and Windows desktop builds also update their bundled
  trust roots.

**Acknowledgements**

- [@rodboev](https://github.com/rodboev) for Chrome Sync, fx support,
  tool-effectiveness reports and rates, model aliases, Hermes cron costs,
  faster reports, and archive and telemetry fixes.
- [@cpcloud](https://github.com/cpcloud) for Codex cloud chats and live token
  capture, resumable mirror pushes, continued local sync during pushes, and
  ClickHouse transfer improvements.
- [@wesm](https://github.com/wesm) for local archive capture and recovery, SSH
  sync, Codex undo history, reporting repository identity, faster HTTP
  transfers, and daemon fixes.
- [@mariusvniekerk](https://github.com/mariusvniekerk) for Muse Code support,
  session labels and pull-request links, launcher relationships, stable
  reporting digests, and display settings on read-only servers.
- [@salmonumbrella](https://github.com/salmonumbrella) for the expanded MCP
  tools, native HTTP request signing, container deployment settings, Friction
  Log processing, and dialogue-only message search.
- [@suatkocar](https://github.com/suatkocar) for stable message jumps, releasing
  hidden-tab connections, and faster session trees.
- [@NicholasLea](https://github.com/NicholasLea) for Antigravity and Qoder
  session titles.
- [@EwenQuim](https://github.com/EwenQuim) for Mistral Vibe unified-store
  support.
- [@TimeToBuildBob](https://github.com/TimeToBuildBob) for gptme billed costs
  and provider-routed model pricing.
- [@godlockin](https://github.com/godlockin) for preserving shared app databases
  during pruning and configuration lock handling.
- [@iainlane](https://github.com/iainlane) for the Hermes per-session sync work
  and avoiding PostgreSQL usage rewrites caused by timestamp formatting.
- [@amahpour](https://github.com/amahpour) for excluding other machines' vector
  sessions from PostgreSQL conflict counts.
- [@macollins27](https://github.com/macollins27) for compressed Codex rollout
  support.
- [@hx-dl](https://github.com/hx-dl) for current TraeX transcript and
  token-usage support.
- [@rudycelekli](https://github.com/rudycelekli) for compressed OpenClaw
  transcript events.
- [@laugustyniak](https://github.com/laugustyniak) for recorded Codex starting
  branches.
- [@patrickzzz](https://github.com/patrickzzz) for single-prompt sessions in MCP
  list results.
- [@pascalwhoop](https://github.com/pascalwhoop) for Claude.ai usage counts
  after shorter branch imports.
- [@Uddoo](https://github.com/Uddoo) for avoiding Antigravity remote imports
  triggered by WAL index changes.

## 0.45.0

<small>2026-10-09</small>

**New features**

- Choose Español in Settings. Browsers set to Spanish use it on first load.
- Browse Junie CLI, OMO, and StepCode sessions with their usage and costs. Junie
  ingestion excludes tool calls and IDE-only conversations. If you previously
  used `PI_DIR` for OMO, remove that override to avoid indexing new sessions
  twice.
- Read Antigravity conversations from plaintext transcripts when no session
  database exists, without a decryption key. These transcripts include reasoning
  and tool calls but no token usage or cost.
- See commits, lines added and removed, and files changed on the dashboard for
  the selected dates. Load pull-request totals on demand after GitHub setup.
- Switch the Activity timeline between concurrency, user-message frequency, and
  assistant-message frequency.
- Compare user, assistant, and other message counts in the Analytics timeline
  with Absolute and Percent views. Other includes system entries and tool
  results.
- See all prompt tokens in the Usage page's Total Input card, including cache
  reads and writes. The previous Input Tokens count is labeled Uncached Input.
- Choose Smooth, Lines, or Bars for Cost Over Time. The chart remembers your
  choice, shows zero-spend days, and supports dragging to select a date range.
- Follow tool errors, retries, switches, and recovery in a session's tool
  sequences panel. Each step links to its transcript call and shows available
  timing and evidence. Opening the panel adds no token charges.
- Give Claude Code and Codex access to past conversations through native
  conversation-memory plugins. Session-start refresh and readiness diagnostics
  help identify missing setup or search coverage.
- Install proactive conversation recall with `agentsview skills install`. The
  package guides agents to search relevant history, distinguish proposals from
  accepted decisions, and cite transcript evidence.
- Approve or archive extracted entries in Recall, the collection of memories
  extracted from sessions. Review decisions survive later extraction changes.
- Activate the first Recall collection before the initial backlog finishes, once
  a session is complete and usable entries exist. Recent sessions extract first,
  and later passes add to the active collection.
- Extract Recall entries from several sessions at once by setting `concurrency`
  on an extraction server. The default remains 1.
- Choose the default CLI for generated insights with `[insights] default_agent`.
  Leaving it unset keeps Claude as the default.
- Replace selected ChatGPT or Claude.ai imports with
  `agentsview import --replace <session-id>`. The old transcript moves to Trash
  as a restorable copy, while the live session keeps its name and pins on
  matching messages.
- Identify refused ChatGPT and Claude.ai imports by session ID and reason. CLI
  summaries separate changed history, shorter exports, trashed sessions, and
  temporary failures.
- Use semantic and hybrid search on ClickHouse mirrors. Embeddings upload with
  `clickhouse push` when vector search is enabled; `--no-vectors` or
  `push_vectors = false` opts out.
- Browse hosted raw-sync uploads after the server parses them into PostgreSQL
  sessions. This opt-in mode removes the need for a local SQLite archive or a
  separate `pg push`.
- Upload existing sources in a finite, resumable run with
  `raw-sync backfill --run-id ID --provider NAME`. Start `raw-sync watch` after
  the run completes to upload later changes.
- Inspect hosted uploads and parsing with `raw-sync server-status` and the
  raw-sync health API. Run `raw-sync clean-uploads` to expire upload sessions
  and remove orphaned temporary files without starting the server.
- Serve AgentsView under a reverse-proxy subpath with `serve --base-path`. Keep
  `--public-url` origin-only.
- Search several literal terms within one user/assistant exchange over MCP on
  SQLite and PostgreSQL. Narrow results by session, branch, project, agent, or
  date.
- Read MCP search evidence from the same transcript revision, and continue
  reading messages beyond the previous 20,000-character limit. Revision checks
  report when the source changed.
- Build clients for multiple machines with host keys and session titles in
  search results, batch session lookup, and optional source size and
  archive-update metadata.

**Improvements**

- Load Activity, Usage, and Analytics reports faster on ClickHouse with lower
  memory use. Opened past-day reports survive restarts, and new pushes refresh
  only changed sessions where possible. Upgraded deployments need a push to
  complete new report data and access to `system.parts` for serving.
- Load Tool Usage and Top Skills analytics faster on PostgreSQL, with less
  memory use on large archives.
- Load dashboard metadata with less database work on large SQLite archives. The
  first writable startup builds an index before serving, so that startup takes
  longer.
- Open Usage after a price update without waiting for a full cache rebuild. Only
  sessions using changed models rebuild, and rebuilding starts in the
  background. The first startup after upgrading rebuilds the usage cache once.
- Sync and rebuild large archives with less retained transcript data and less
  repeated processing. Fresh archives defer the conversation export index until
  the first export, and full resync removes the redundant stored copy of message
  text.
- Update Cursor IDE chats with less parsing and memory use. A database change
  reparses only chats whose saved documents changed.
- Keep file watching responsive on large Antigravity installs by skipping
  generated directory trees. Windows watchers also use smaller change buffers,
  reducing memory use.
- Build hourly `export day` and `export digest` reports faster, especially for
  long sessions.
- See the current sync stage, subagent-repair counts, and notices when a sync
  waits for another operation. Refresh controls show elapsed query time and a
  live request timeline.
- Load more Activity sessions as you scroll. New pages append to the table, and
  failed loads offer a retry.
- See agent-provided session titles consistently, with user-chosen names taking
  precedence. First-message previews retain the user's actual prompt.
- Read fuller Codebuff and Freebuff transcripts, including attachment markers,
  errors, and answers to agent questions. Nested agents appear as linked
  subagent sessions, and costs include every prompt's reported credits.
- See OpenCode tool durations from dispatch to result, including permission
  waits. Calls without a dispatch timestamp retain an unknown duration.
- Extract fewer Recall procedure entries from work an agent only proposed.
  Procedure extraction requires tool evidence in the relevant action window.
  Upgrading re-extracts existing sessions.
- Keep Recall vector and hybrid queries available while extraction adds entries.
  The index may trail by 256 changes by default; hybrid search still finds newer
  entries by keyword.
- Configure embedding endpoints with HTTPS for public IP addresses and without
  query strings. Builds leave documents pending when configuration, credentials,
  or server failures prevent embedding.
- Sync remote hosts over HTTP. SSH sync is removed; configure each remote with a
  daemon URL and token. Existing archived sessions remain available.
- Measure app opens, screen visits, core actions, and visible visit duration
  through the existing telemetry opt-out. Daily daemon activity counts at most
  once per installation per UTC day.
- Diagnose desktop startup and database delays with logs that show backend port
  selection, readiness results, stalled database checkpoints, and connection or
  write-lock waits.

**Bug fixes**

- Re-import ChatGPT exports to append new messages, fill previously empty tool
  results, and restore truncated message text while preserving existing message
  IDs and pins.
- Keep saved Claude.ai turns when a stale export contains fewer messages.
  Shorter exports are refused unless you explicitly request replacement.
- View, search, and copy raw Codex and Grok tool inputs. Codex patch edits also
  appear in Recent Edits.
- Keep both transcripts when Gemini CLI or Cursor files share a session ID,
  instead of letting one overwrite the other.
- Read Claude subagent continuations saved under another parent session. Pi
  subagents in nested directories also appear and link to their parent when the
  recorded layout identifies it.
- Keep Claude messages from other sessions out of human prompt counts and
  session-title selection. The transcript labels them "Message from another
  session".
- Count workers launched by another agent as Subagents on Activity, rather than
  inflating the Interactive peak.
- Price Codex cache writes at the cache-write rate and estimate auto-review
  costs using GPT-5.6 Luna rates. Offline reports and exports also include
  pricing for GPT-6 Astra, GPT-6 Sol, and GPT-6.1 Sol.
- Retain reported costs when model filters contain spaces between model names or
  are blank on SQLite and PostgreSQL.
- Count every message in term trends for time zones where daylight saving time
  skips local midnight.
- Remove permanently deleted sessions from semantic search on the next embedding
  build. Sessions removed by sync and later imported again receive embeddings
  again.
- Keep Cursor and Antigravity idle instead of repeatedly syncing unchanged
  SQLite databases.
- Show Cursor IDE sessions on the date of their earliest timestamped message.
- Update active Codex Desktop sessions on macOS within about 30 seconds, even
  without Codex history hints.
- Start background serving on macOS without hanging on permission prompts for
  external volumes. Enable `scan_protected_paths = true` to include Git details
  from those locations.
- Keep macOS file identities stable across reboots, avoiding repeated archive
  reparses. Upgrading performs one initial reparse and raw-source capture.
- Apply session-provider changes made in Settings without restarting the daemon.
  Separate push-watch processes still require a restart.
- Keep local sessions and reachable remotes syncing when another remote's
  hostname cannot resolve. Sync failures retain their actionable error details.
- Keep Linux servers discoverable after clock corrections, and let Windows
  startup progress update while commands read it.
- Detect same-size file replacements on Windows and sync Positron project
  changes when file timestamps stay the same.
- Open the desktop app against an authenticated local daemon without a readiness
  timeout. The app also recovers after an observed backend outage while hidden
  and avoids stale startup errors during an in-app update.
- Load current SQLite-backed OpenClaw sessions and discover Hermes Agent
  sessions in the default Windows location.
- Report incomplete Git and pull-request totals in `agentsview stats`, and wait
  beyond the former 30-second client timeout for slow results.
- Count repositories once across clones and worktrees, and count each commit
  once while retaining work from diverged branches.
- Clear the minimum-prompt filter by clicking its selected value again. Usage
  cards grow to contain wrapped text, and password-manager menus no longer cover
  typeahead search boxes.
- Refuse writable archives when the build cannot load their existing FTS5 index,
  with an error that explains how to fix the executable.

**Acknowledgements**

- [@rodboev](https://github.com/rodboev) for session tool sequences,
  message-role analytics, import replacement and refusal handling, hosted sync
  diagnostics, and faster archive processing.
- [@cpcloud](https://github.com/cpcloud) for Spanish localization, ClickHouse
  semantic search and reporting performance, session titles, live query timing,
  and Activity scrolling.
- [@wesm](https://github.com/wesm) for Recall review, Activity message
  frequency, sync progress, archive rebuilds, and daemon and remote sync fixes.
- [@mariusvniekerk](https://github.com/mariusvniekerk) for faster dashboard and
  PostgreSQL analytics, lower sync memory use, provider settings that apply
  without a restart, and layout fixes.
- [@salmonumbrella](https://github.com/salmonumbrella) for native conversation
  memory, proactive recall, revision-bound MCP evidence, hosted session parsing,
  resumable backfills, and fleet search APIs.
- [@andrew05060414](https://github.com/andrew05060414) for ChatGPT and Claude.ai
  re-import fixes, concurrent Recall extraction, preserving colliding session
  files, and quieter Antigravity syncing.
- [@macollins27](https://github.com/macollins27) for dashboard Git and
  pull-request totals, Antigravity plaintext transcripts, earlier Recall
  availability, Claude subagent continuations, and desktop recovery.
- [@tunglambk](https://github.com/tunglambk) for nested Pi subagent discovery,
  Codex patch paths in Recent Edits, more efficient Claude syncing, and a
  clearable minimum-prompt filter.
- [@prateek](https://github.com/prateek) for faster hosted upload
  acknowledgements and preserving hosted sessions after their source leaves a
  device.
- [@alexkarpandrus](https://github.com/alexkarpandrus) for Junie CLI support.
- [@kvnloo](https://github.com/kvnloo) for indexing OMO sessions as their own
  agent.
- [@BUKOWSKIREAL](https://github.com/BUKOWSKIREAL) for StepCode support.
- [@scross01](https://github.com/scross01) for fuller Codebuff and Freebuff
  transcripts and usage accounting.
- [@mslynch](https://github.com/mslynch) for Smooth, Lines, and Bars styles in
  Cost Over Time.
- [@dcreager](https://github.com/dcreager) for serving AgentsView under
  reverse-proxy subpaths.
- [@LeonidasLux](https://github.com/LeonidasLux) for a configurable default
  insight-generation agent.
- [@danielhernik](https://github.com/danielhernik) for keeping Recall vector and
  hybrid search available while extraction adds entries.
- [@Technophobe01](https://github.com/Technophobe01) for keeping macOS file
  identities stable across reboots.
- [@colinmollenhour](https://github.com/colinmollenhour) for bounding idle
  watcher work and retries of failed sources.
- [@jerenrich](https://github.com/jerenrich) for updating active Codex sessions
  without history hints.
- [@kquinsland01](https://github.com/kquinsland01) for showing raw Codex tool
  inputs.
- [@pb3975](https://github.com/pb3975) for keeping Claude cross-session messages
  out of human prompt counts.
- [@gwtaylor](https://github.com/gwtaylor) for keeping password-manager menus
  out of typeahead searches.
- [@icesarani](https://github.com/icesarani) for restoring homepage navigation
  from the documentation.

## 0.44.0

<small>2026-09-21</small>

**New features**

- Filter searches by project and date directly in the command palette. Switch to
  All Projects without changing the sidebar, or choose relative, calendar, or
  custom dates.
- Open a session by ID or UUID with Ctrl/Cmd+G.
- Push your archive to ClickHouse with `agentsview clickhouse push`, then serve
  the read-only dashboard with `agentsview clickhouse serve`. Keep the copy
  current with `push --watch` or `clickhouse service`. Session edits remain in
  SQLite. Vector search and hosted raw sync are not included. See
  [ClickHouse Sync](/docs/clickhouse-sync/).
- Browse Cline CLI sessions with transcripts, token usage, costs, and remote
  sync. Teammate runs appear beneath their parent; continued runs remain
  separate sessions. Cline VS Code extension sessions are not included.
- Browse Charm Crush and Tencent CodeBuddy CN sessions with their recorded
  conversations and usage. Crush reports session totals without per-message
  token or cache breakdowns.
- Track Augure Code separately from Codex and resume sessions through the Augure
  CLI. Proprietary Augure models remain unpriced.
- Browse, search, and export Augure Desktop 3 beta sessions with recorded usage
  and cost information. Remote sync is not supported for this agent.
- Read DeepSeek Harness session formats through version 3, including compressed
  logs. AgentsView selects the newest supported generation and excludes
  inherited parent transcripts from child sessions.
- Resume Pi sessions from AgentsView or copy a complete `pi --session` command.
- Export changes to stored user and assistant messages with
  `export conversations changes`, then fetch selected text with
  `export conversations message`. Save a checkpoint to retrieve later
  additions, edits, and deletions, including from imported archives or
  sessions whose source files are gone. Only the latest message version is
  retained. After an archive rebuild, start a new export. See
  [Conversation Export](/docs/conversation-export/).
- Find the earliest recorded activity and latest complete reporting hour with
  `export range`.
- Generate and inspect Activity Insights from scripts with
  `agentsview insight generate`, `insight list`, and `insight get`.
- Query archived usage without refreshing source files with
  `session usage --no-sync`.
- Look up sessions by UUID through MCP `search_sessions`, including active
  sessions. MCP `search_content` also accepts `include_one_shot` and
  `include_automated` to include single-prompt runs and automated sessions.
- Require several literal terms within one user/assistant exchange when
  searching conversation history through MCP `search_content`. Exact session,
  branch, and current-session filters narrow recall before the result limit,
  and each response reports the effective search mode, scope, and default
  exclusions.
- Include transcript paths in session-list JSON with
  `session list --include-source`.
- Inspect hosted raw sync through `GET /api/v1/raw-sync/status`, which reports
  source versions, parse-job counts, active devices, and upload backlog.
- Choose Azerbaijani in language settings.
- Hide AgentsView from the macOS Dock and Cmd-Tab when its window is closed
  using a new tray option. The setting is off by default and persists across
  relaunches. The app also adds a standard Window menu.
- Preview a project mapping workspace in builds made with
  `VITE_PROJECT_MAPPING_WORKSPACE=true`. Review folder suggestions and session
  previews, filter by date, and correct individual sessions or whole groups.
  This workspace is disabled in default builds.

**Improvements**

- Session Vitals, the session timing view, separates measured tool execution
  from time that cannot be assigned to a phase. Activity rows link to the
  corresponding transcript entries; the view does not infer thinking or
  response-generation time.
- Export large session archives and multi-day digests with fewer repeated
  database reads.
- ClickHouse daily usage reports calculate totals in the database instead of
  transferring every usage event to AgentsView.
- Load Activity reports without scanning unrelated SQLite usage history.
- Startup sync and usage-cache backfills use less background CPU.
- Database upgrades show opening, schema, index, and migration progress before
  session syncing begins.
- Session list, detail, sync, and search JSON include browser links when
  connected to a server. MCP session results preserve those links.
- Session links give the provider and UUID separate URL segments, so replacing
  the UUID is easier. Existing encoded links still open.
- JSON output from `session list --json` and `usage daily --json --breakdown`
  includes machine labels. The Activity machine filter keeps friendly labels
  visible and adds a short ID only when labels collide.
- Failed pricing refreshes retry after about 1.5 hours, with increasing delays
  after further failures, instead of waiting a full day.
- Repeated requests for image files reuse cached data to reduce disk reads. The
  cache has size and age limits.
- Profile `export sessions`, `export hour`, `export day`, and `export digest`
  with `--cpuprofile`, `--memprofile`, and `--trace`.

**Improvements**

- The Activity report served from ClickHouse returns the same results with far
    less database work. Usage tokens are read from stored columns instead of
    parsed JSON, tool events are paired per session, and candidate sessions are
    sent once as native data. The first push or serve after upgrading fills the
    new derived tables before serving and resumes if interrupted; a read-only
    serve role reports the pending fill until a push with a capable role
    finishes it.

**Bug fixes**

- Devin usage totals no longer discard messages from different sessions that
  share the same message number. Startup corrects stored message identities
  and then runs the usual full resync.
- StepFun `step-5-preview` sessions receive cost estimates, including in
  existing archives without a resync.
- Codex prompts no longer mix user text with injected context. Startup resync
  refreshes affected text, previews, and message counts when source files
  remain available. Sessions whose sources are gone retain their archived
  content.
- Session previews skip complete leading injected-context blocks. WorkBuddy
  sessions also use their generated titles when present.
- `codex exec` sessions are classified as automated. Roborev-tagged sessions are
  identified as automated code reviews. Restart or run `agentsview sync` to
  update existing sessions.
- Grok child sessions appear beneath their spawning parent and count as subagent
  activity. Native Pi branches regain parent links when the parent session can
  be resolved.
- Pi subagent sessions written by the `pi-subagents` extension now appear
  beneath the session that started them and count as subagent activity. The
  extension keeps each run's transcript in a subdirectory of the sessions
  directory, which discovery previously skipped. Run `agentsview sync` to pick
  up existing subagent sessions.
- Older Piebald and Kilo databases import despite missing columns that
  previously caused discovery or parsing failures.
- Cursor IDE imports accept structured tool results, including object-valued
  `todo_write` results.
- VS Code Copilot assistant messages retain the model used for each request,
  including model changes within a session.
- Healthy archived sessions continue copying to PostgreSQL when daemon-managed
  incremental pushes encounter a local ingestion failure.
- Sync avoids repeatedly parsing unchanged malformed or missing source files
  where failure caching applies. Unrelated file events no longer bypass retry
  delays, and temporary lock-file changes no longer trigger session syncing.
- The session list refreshes when sync repairs a subagent parent link, including
  older self-parent links, even when no transcript changed.
- Canceled syncs that saved session data retry unfinished parent links on the
  next poll.
- Configuration loading rejects unknown keys under `[vector]`, including
  misspelled or misplaced settings. Previously accepted configurations may now
  fail; correct or remove the named keys, even if vector search is disabled.
- An explicit nonzero `--port` fails when occupied instead of silently choosing
  another port. Updates preserve the explicit port choice.
- PostgreSQL servers mounted under `--base-path` are discoverable, and API
  requests retain the path prefix.
- Version-mismatch errors identify whether to restart the daemon or upgrade and
  restart a stale command or background service.
- Clicking the macOS Dock icon or activating AgentsView through Cmd-Tab restores
  a hidden main window.
- Copying a session's directory path works after the directory has been deleted.
- Quality-page excerpts preserve complete Unicode characters when shortened.
- Activity concurrency tooltips clear when the date changes or the report
  refreshes.
- The Analysis panel header stays on one line.
- ClickHouse analytics summaries return zeros when no sessions match, instead of
  failing the request.
- Remote ClickHouse URLs that skip TLS certificate checks (`skip_verify=true`)
  are rejected unless `allow_insecure` is set.
- Codex `apply_patch` edits appear in Recent Edits. Codex patches now record
  every file they touch, one tool call per file. Startup reparses available
  Codex sessions; sessions whose sources are gone keep their archived tool
  calls.
- Clicking the selected value in the session filter's minimum-prompts row clears
  the filter instead of leaving it set, so it can be turned off without
  clearing the other filters.
- Transcripts that grow while a sync is reading them no longer cause a full
  re-parse on the next sync. The incremental path now stores the file size and
  modification time from the same read.

**Acknowledgements**

- Thanks to [@rodboev](https://github.com/rodboev) for Session Vitals timing,
  session navigation and Pi resume, CLI insights, MCP search, faster exports,
  hosted raw-sync status, and parser and sync fixes.
- Thanks to [@mariusvniekerk](https://github.com/mariusvniekerk) for project
  mapping, search filters, browser links, ClickHouse usage performance, server
  discovery, and Codex automation classification.
- Thanks to [@cpcloud](https://github.com/cpcloud) for ClickHouse support,
  Activity query improvements, Grok subagent links, and concurrency tooltips.
- Thanks to [@wesm](https://github.com/wesm) for conversation and
  reporting-range exports, database upgrade progress, and lower startup and
  Activity overhead.
- Thanks to [@scross01](https://github.com/scross01) for Crush, Augure Code, and
  Augure Desktop support.
- Thanks to [@brynjmsdlnn](https://github.com/brynjmsdlnn) for Cline CLI
  support.
- Thanks to [@tunglambk](https://github.com/tunglambk) for StepFun pricing,
  vector configuration checks, and VS Code Copilot model attribution.
- Thanks to [@dqtz5vpvj9-create](https://github.com/dqtz5vpvj9-create) for
  DeepSeek Harness version 3 support.
- Thanks to [@prateek](https://github.com/prateek) for macOS window restoration
  and the optional hidden-window Dock setting.
- Thanks to [@jamalkamaladdin](https://github.com/jamalkamaladdin) for the
  Azerbaijani translation.
- Thanks to [@greenz138](https://github.com/greenz138) for Tencent CodeBuddy CN
  support.
- Thanks to [@BUKOWSKIREAL](https://github.com/BUKOWSKIREAL) for correcting
  Devin usage totals.
- Thanks to [@jzila](https://github.com/jzila) for shared background scheduling
  and faster pricing-refresh retries.
- Thanks to [@AshleyJackson](https://github.com/AshleyJackson) for preventing
  transient lock files from triggering sync.
- Thanks to [@nathanloisel](https://github.com/nathanloisel) for restoring
  native Pi parent links.
- Thanks to [@oeggl](https://github.com/oeggl) for clearer stale-client errors.
- Thanks to [@MaxFreedomPollard](https://github.com/MaxFreedomPollard) for
  preserving Unicode characters in Quality excerpts.
- Thanks to [@shunkakinoki](https://github.com/shunkakinoki) for querying
  session usage without syncing source files.
- Thanks to [@kidonng](https://github.com/kidonng) for the macOS Window menu.

______________________________________________________________________

## 0.43.0

<small>2026-09-14</small>

**New features**

- Browse and search Tau, Evener v2, and Open Code Review sessions, including
    recorded reasoning, tool results, and token usage. Open Code Review also
    includes structured review comments and resume links.
- Import OpenCode 2.0 beta conversations while preserving history across
    upgrades. Tool results retain embedded images and files. PDFs remain
    available in raw results without a preview.
- View Cursor CLI subagent transcripts under the session that launched them,
    including transcripts imported from S3. Run `agentsview sync` to import
    existing children if you normally run only usage commands.
- Open desktop sessions through `agentsview://sessions/<session-id>` links. Add
    `?msg=<ordinal|last>` to jump to a message.
- Copy a supported remote session's resume command with "Copy command", then
    paste it into a shell on the machine that owns the transcript.
- Choose how much content to archive with `archive_content` in `config.toml`.
    `full` remains the default, `transcripts` omits tool inputs and outputs, and
    `usage` keeps accounting without conversation text. Apply stricter retention
    to existing data by restarting the daemon and running
    `agentsview sync --full`. Recovering removed content requires the source
    files.
- Choose Keep, Drop, or Offload for tool-result images in Settings. Offload
    stores supported images as separate assets while preserving local image
    access. Restart the daemon after changing the setting, and back up the asset
    directory with the archive.
- Preview and remove archived inline images in Settings, with project and date
    filters. Use `agentsview db migrate --images` to move images into separate
    assets instead of removing them.
- Reclaim unused archive space with `agentsview db compact`. Preview savings
    with `--dry-run` or retain the original with `--keep-backup`. To choose a
    staging directory with `--staging-dir`, stop the daemon first.
- Register additional Claude, Codex, and Pi home directories in Settings or
    configuration. Directory settings now use `[agents.<id>]` tables, and
    startup converts older keys automatically. Upgrade both HTTP sync peers
    together.
- Discover Pi sessions through `PI_CODING_AGENT_DIR` and
    `PI_CODING_AGENT_SESSION_DIR`, locally and over SSH. `PI_DIR` retains
    priority.
- Search Chinese, Japanese, and Korean messages with optional SQLite CJK
    full-text search, installed through `make install-cjk-fts`. Chinese queries
    use word segmentation, while Japanese kana and Korean queries preserve
    character order and adjacency.
- Export usage grouped jointly by project, model, and agent with opt-in
    reporting schema 4. Select projects with `--project-key` and choose the
    activity interval with `--bucket`. Intervals must be whole-minute divisors
    of one hour; the default is `5m`. Exports include repository identity
    information. Schema 3 remains the default; integrations using schemas 1 or 2
    must update and refresh saved digests.
- Filter MCP `search_sessions` results by inclusive activity dates using
    `date_from` and `date_to`.
- Discover running HTTP MCP listeners with `agentsview mcp status --json`,
    including their bound ports, backend targets, and token-file paths.

**Improvements**

- In-session search reveals the selected text inside collapsed blocks and nested
    scroll panes. Counts and navigation follow the active filters, and a result
    list and overview show each match's location. The underlined `ab` toggle
    enables whole-word matching.

- Sync sessions faster by reusing Git repository lookups for repeated working
    directories within each sync operation. OpenCode and its Kilo and MiMoCode
    forks, Command Code, and Kiro CLI now respect disabled filesystem discovery
    during remote imports and capture. These sessions use recorded paths to name
    projects, so their project names may change when re-parsed. (#1759)

- Expand a **Cursor CLI** session in the sidebar to read the transcripts of the
    subagents it delegated to. Transcripts stored in a parent session's
    `subagents` directory are now discovered, synced, and linked to the
    delegating session, including from S3 roots. Cursor's `Subagent` tool call
    now counts as a Task call in transcripts and analytics, but it does not yet
    link to the child session inline. Existing archives re-parse on the next
    sync to apply the new category. A machine that only runs `agentsview usage`
    needs one `agentsview sync` to pick up subagent transcripts that already
    exist.

- Activity separates interactive conversations, subagents, and automated
    sessions across counts, minutes, costs, and badges. Its concurrency chart
    stacks their simultaneous activity in one bar per time interval.

- View recorded reasoning effort beside the model in Claude Code and Codex
    session headers. Upgrading resyncs existing sessions to populate it, which
    takes time on large archives.

- Adjust one Zoom preference through Appearance, desktop shortcuts, or the
    desktop status bar. Set `zoom_level` in `config.toml` to supply a default
    while preserving each client's local choice.

- Hide continuation, resume, interruption, and task-notification cards with the
    "System boundaries" block filter.

- Preserve tags, whitespace, and literal lines inside unknown XML blocks by
    enabling "Render unknown XML blocks as preformatted text" in Appearance.

- Read assistant reasoning and recorded timestamps in local Cursor CLI sessions
    when matching chat databases are available.

- Track exported sessions across database rebuilds with `archive_id`. Session
    exports also include `transcript_revision` and `local_modified_at` to
    distinguish corrections from session activity.

- Exclude specific sessions from content search with repeatable
    `--exclude-session` options.

- Keep configured remote-server commands in installed history-search skills
    across reinstalls.

- See preparation phases and elapsed time while `agentsview usage daily` builds
    its cache. Daily reports use saved archive data; run `agentsview sync` first
    to include new source changes.

- Load Activity reports and tool and skill analytics with less work on large
    archives. The first startup may take longer while the archive builds an
    index.

- Avoid storing a second copy of tool output when a call has one result event,
    reducing archive size and read work. Direct database readers should use
    `tool_result_events` for content previously duplicated in
    `tool_calls.result_content`. Existing archives resync, and PostgreSQL
    mirrors re-push each session once.

- Sync growing Codex and Claude sessions with less repeated parsing. Large
    imports retain less data in memory, and shared OpenCode databases allow more
    sessions to parse concurrently.

- Refresh the semantic search index after sync without rereading unrelated
    message content. Linux daemons using glibc also retain less memory during
    repeated queries.

- Recover disk space from inactive usage caches after upgrades without removing
    caches still in use.

- Reduce idle CPU use while usage caches fill on large archives by checking only
    the sessions in each batch.

- Explain missing database privileges at hosted raw-sync startup. Existing
    runtime roles also need `SELECT` and `UPDATE` on `raw_ingest_jobs`; see
    [Hosted Raw Sync](/docs/hosted-raw-sync/#http-control-plane). The internal
    parse worker still needs server startup and PostgreSQL output support before
    it can provide hosted browsing.

**Bug fixes**

- Usage reports complete while live sessions continue writing. Summary,
    comparison, and top-session requests also allow longer cache preparation
    without the normal server timeout.

- Windows daily usage and activity reports use the correct local timezone
    instead of failing or applying the wrong calendar dates.

- Copilot usage includes observed per-call tokens before shutdown and known
    output tokens when shutdown summaries are absent. Overlapping store and
    transcript records no longer count the same output twice.

- Cost estimates recognize Codex `gpt-reserve` as GPT-5.6 Luna, apply Bedrock
    rates to Bedrock model names, and resolve Ollama Cloud tags to base-model
    prices. Existing custom overrides retain priority.

- Antigravity CLI usage keeps the recorded effort-qualified model for the
    observed experimental serving variant, preventing one model's accounting
    from splitting into separate entries.

- The Usage model picker and charts agree on visibility. Clicking a model hides
    it, and checking it restores it. Older inclusion-only `model` links no
    longer restrict the view.

- Focused mode preserves Codex and TraeX answers followed by tool calls. Claude
    task notifications and stop-hook feedback no longer split an exchange or
    turn progress updates into final answers.

- Filtered code blocks remain as expandable placeholders. Code-only messages
    stay visible, and each block retains rendering and raw copy when expanded.

- Retained tool-result images render inside formatted output instead of
    appearing as enormous text strings that overflow the pane.

- Keep the command palette open when text-selection drags end outside it.

- Search the archive with two-character Chinese, Japanese, and Korean queries
    instead of seeing only recent sessions.

- Generate reports and session analyses over HTTP outside localhost.

- Filter Recall's Generated insights by session agent without rejecting the
    request.

- Selective hybrid Recall searches return results instead of failing when
    project or working-directory filters reach the vector search limit.

- Ollama embedding recovery reloads a failing Metal runner before falling back
    to CPU.

- Cursor imports preserve legacy tool-result text and use recorded user-turn
    timestamps when available. Empty Cursor IDE database rows no longer abort
    the entire sync.

- Claude sessions use the latest generated title when no `/rename` is present.
    Explicit renames, including an empty clear, retain priority.

- Codex guardian review sessions appear under their parent thread. Forks of
    readable parents with no prompts no longer retry indefinitely.

- Update Hermes session activity times as messages arrive.

- Include Pi skill loads in Top Skills analytics.

- DeepSeek Harness v0 sessions accept valid compressed source-event ranges.

- Remote imports for OpenHands, OpenCode, Kilo, MiMoCode, Command Code, and Kiro
    derive project names from recorded paths instead of unrelated local
    repositories.

- Keep local history together across updates, restarts, and hostname changes
    with a saved installation ID. Saved hostname filters and URLs continue to
    resolve. Older archives without recorded ownership need
    `agentsview db adopt-machine` to select local history. Remove old `machine`
    values from local `session_sources` entries.

- Recover startup automatically from stale state left by a crashed startup
    process.

- Show a retryable not-found message for missing sessions instead of a blank
    pane.

- SQLite-backed sessions stop resyncing in a loop because of AgentsView's own
    database reads.

- Wait with visible status when the daemon is busy during local incremental
    sync. Canceling the wait leaves the existing work running.

- Keep redirected sync output readable without terminal control sequences.

- Position archive search snippets around the matching text.

- Keep remotely imported project names independent of local repositories when
    importing changed files, matching full-import behavior. (#1759)

- Generate insights and session analyses when opening AgentsView over HTTP
    outside localhost. Starting a report no longer requires a browser UUID API
    that is unavailable on those origins. (#1742)

- Show costs for OpenCode turns served through Ollama Cloud, such as
    `kimi-k2.7-code:cloud` or `gpt-oss:120b-cloud`, which previously showed as
    $0.00. Ollama bills these models per token at the upstream model's published
    rate, so a tagged name now uses the untagged model's catalog price when
    nothing matches the tagged name itself. Usage breakdowns keep the tagged
    name, local Ollama tags such as `:27b-mlx` or `:latest` stay unpriced, and
    cached usage totals recalculate on the next start.

- Show Bedrock costs for Codex turns reported as `openai.gpt-5.4`,
    `openai.gpt-5.6-luna`, `openai.gpt-5.6-terra`, and `openai.gpt-6-astra`,
    while keeping those names in usage breakdowns. Dated usage uses AWS rates
    from GenAI Prices when available, including Luna and Terra prices before the
    July 30 cut. Astra gains offline pricing at Bedrock rates. Full
    region-qualified catalog names retain their own pricing.

**Acknowledgements**

- Thanks to [@rodboev](https://github.com/rodboev) for Tau and Open Code Review
    support, Cursor imports, image retention and cleanup, reasoning effort,
    remote resume commands, and transcript and sync fixes.
- Thanks to [@dqtz5vpvj9-create](https://github.com/dqtz5vpvj9-create) for
    in-session search, Chinese full-text search, archive compaction, Codex
    import performance, focused transcripts, and lower archive memory and
    storage use.
- Thanks to [@mariusvniekerk](https://github.com/mariusvniekerk) for OpenCode
    2.0 imports, Copilot usage accounting, alternate agent homes, Japanese and
    Korean search, MCP discovery and date filters, and model visibility.
- Thanks to [@wesm](https://github.com/wesm) for joint reporting exports,
    Activity classification and performance, stable archive identity, usage
    progress, HTTP insight generation, and sync reliability.
- Thanks to [@naveenspark](https://github.com/naveenspark) for archive content
    policies, usage-cache cleanup, and incremental Claude queue links.
- Thanks to [@prateek](https://github.com/prateek) for desktop session deep
    links and Cursor CLI subagent transcripts.
- Thanks to [@obra](https://github.com/obra) for Evener v2 session support.
- Thanks to [@salmonumbrella](https://github.com/salmonumbrella) for the hosted
    parse-worker foundation and more reliable captured-session replay.
- Thanks to [@cpcloud](https://github.com/cpcloud) for the stacked Activity
    concurrency chart.
- Thanks to [@BUKOWSKIREAL](https://github.com/BUKOWSKIREAL) for Codex Reserve
    pricing and Antigravity CLI model accounting.
- Thanks to [@primshnick](https://github.com/primshnick) for Codex pricing on
    Amazon Bedrock.
- Thanks to [@hughdbrown](https://github.com/hughdbrown) for Ollama Cloud model
    pricing.
- Thanks to [@yaner-here](https://github.com/yaner-here) for preserving OpenCode
    tool-result images and files.
- Thanks to [@durandom](https://github.com/durandom) for session-search
    exclusions and remote history-search skill commands.
- Thanks to [@gtheys](https://github.com/gtheys) for Pi skill attribution.
- Thanks to [@scross01](https://github.com/scross01) for DeepSeek Harness
    source-range validation and portable Codex capture tests.
- Thanks to [@srosro](https://github.com/srosro) for reducing usage-cache
    backfill work on large archives.
- Thanks to [@aashish00021](https://github.com/aashish00021) for recovery from
    stale daemon startup locks.
- Thanks to [@MaxFreedomPollard](https://github.com/MaxFreedomPollard) for
    correctly positioned search-result snippets.

______________________________________________________________________

## 0.42.0

<small>2026-09-01</small>

**New features**

- Test continuous uploads of raw session files from several machines with
    `agentsview raw-sync watch`. Uploads resume after interruption and keep
    local checkpoints. This remains an operator-provisioned preview: device
    enrollment, server-side parsing, and server-owned embeddings are not
    available in this release. See [Hosted Raw Sync](/docs/hosted-raw-sync/) for
    its limits.
- Measure usage for one automated Claude or Codex run with
    `agentsview capture run`. The command preserves source files and the child
    process's exit status, then writes a versioned usage report. Recover an
    interrupted report with `agentsview capture report`.
- Browse sessions from **Cursor IDE** and **IcodeMate CLI**.
- Include Posit Assistant's background cache-warming and classifier requests in
    usage costs when its `usage-events.jsonl` file records them.
- Read more session formats from S3-compatible storage. Providers can now opt in
    beyond Claude and Codex; support still depends on whether each session fits
    in one object.
- Use the web interface in **Japanese**.
- Estimate costs for more models using OpenRouter's pricing catalog.
- Estimate historical costs using the rate in effect when each usage event
    occurred, when a dated catalog rate is available.
- Include session source paths in API responses with `include_source=true`.
    Responses omit those paths by default.
- Let Recall extraction continue past uncertain secret findings with
    `[recall.extract] candidate_findings = "allow"`. Definite findings still
    block extraction. The default `"block"` policy continues to block both
    classes. (#1404)

**Improvements**

- Get daily usage reports faster on large SQLite archives. A rebuildable cache
    keeps daily totals current. The first query after an install, upgrade, or
    cache deletion takes longer while the cache builds.
- Sync active OpenCode archives faster by parsing only changed sessions inside a
    shared database.
- Keep embedding builds running through temporary provider rate limits.
- Avoid oversized embedding requests by limiting batches by both token count and
    item count.
- Resize the analysis panel to give reports or transcripts more room.
- Require explicit consent before an upload replaces a session with a shorter
    copy.
- Continue syncing local and reachable sources when a configured HTTP host is
    offline.
- Choose remote sync targets more consistently for editor sessions.
- Keep container builds moving when a Debian mirror fails by spreading downloads
    across mirrors and switching mirrors on failure.
- Build from source with Go 1.27 or later. Serialized JSON now follows Go's JSON
    v2 behavior.

**Bug fixes**

- Keep archived sessions available after their source files disappear.
- Finish archive reconciliation when a source must wait for a later pass.
- Show progress while a full resync finishes its final archive work.
- Discover OpenCode channel databases.
- Recover working directories from older OpenCode project metadata.
- Recover Antigravity working directories, generation usage, and model effort.
- Group Antigravity sessions from multiple Git worktrees under one project.
- Read current Kiro CLI session layouts.
- Discover Qoder CN sessions.
- Skip incomplete Gemini sessions without failing the surrounding sync.
- Stop retrying Trae sessions already identified as using an unsupported
    encrypted format.
- Include Devin sessions in Usage reports.
- Apply the correct price to Claude one-hour cache writes.
- Count Posit Assistant cache-write tokens correctly.
- Preserve UTC offsets when reading older PostgreSQL timestamps.
- Restore Grok agent-minute totals in Activity.
- Classify Grok's non-interactive sessions as automated.
- Keep waiting for daemon readiness while startup progress advances, avoiding a
    false timeout.
- Keep transcript rows aligned after changing sort order.
- Send arrow-key navigation to the pane that has focus.
- Keep Usage project filters stable across updates.
- Stop password managers from treating the project picker as a credential field.

**Acknowledgements**

- Thanks to [Rusty Shackleford](https://github.com/salmonumbrella) for hosted
    raw custody, device authentication, resumable uploads, durable checkpoints,
    and continuous watching.
- Thanks to [Wes McKinney](https://github.com/wesm) for exact one-shot capture,
    the daily usage cache, source-path opt-in, sync resilience, and release and
    website documentation.
- Thanks to [Rod Boev](https://github.com/rodboev) for OpenCode, Kiro, Trae, and
    remote-sync fixes; shorter-upload consent; and focused-pane navigation.
- Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for
    historical pricing, Go 1.27 JSON v2 behavior, container reliability, the
    resizable analysis panel, and frontend stability fixes.
- Thanks to [Angel Hermon](https://github.com/anhermon) for Cursor IDE,
    Antigravity recovery, and resilient, token-bounded embedding builds.
- Thanks to [Takuro Onoue](https://github.com/kusanaginoturugi) for Japanese
    localization.
- Thanks to [Michael Chow](https://github.com/machow) for Posit Assistant usage
    events and correct Claude one-hour cache-write pricing.
- Thanks to [Phillip Cloud](https://github.com/cpcloud) for Grok activity and
    classification fixes and safer activity charts.
- Thanks to [Daniel Hernik](https://github.com/danielhernik) for the Recall
    candidate-finding policy.
- Thanks to [Sam Odio](https://github.com/srosro) for keeping daemon readiness
    waiting active through startup progress.
- Thanks to [Tom](https://github.com/tomb3214) for recovering Antigravity CLI
    working directories.
- Thanks to [John Riviello](https://github.com/JohnRiv) for showing Devin
    sessions in Usage.
- Thanks to [Enoch](https://github.com/bferanmi806-sketch) for Qoder CN
    discovery.
- Thanks to [Jorge Pinto Sousa](https://github.com/sousajo-cc) for clearer
    platform installation commands.
- Thanks to [Prateek Rungta](https://github.com/prateek) for stronger Windows
    desktop coverage.
- Thanks to [Trent Nelson](https://github.com/tpn) for preserving PostgreSQL
    timestamp offsets and safely skipping incomplete Gemini sessions.
- Thanks to [Matt Van Horn](https://github.com/mvanhorn) for Posit Assistant
    cache-write accounting.
- Thanks to [loong](https://github.com/LeonidasLux) for IcodeMate CLI support.
- Thanks to [Marcel Hild](https://github.com/durandom) for extending S3 session
    discovery beyond Claude and Codex.
- Thanks to [godlockin](https://github.com/godlockin) for OpenRouter pricing.
- Thanks to [Jessie.H](https://github.com/jchuder) for preserving Antigravity
    effort metadata.

______________________________________________________________________

## 0.41.1

<small>2026-08-18</small>

**New features**

- Keep AgentsView running in the Windows system tray after closing its window.
    Use the tray to reopen or quit the app.

**Bug fixes**

- Keep oversized VS Code Copilot snapshots searchable and indexable.
- Return consistent daily usage totals regardless of how the database plans the
    query.
- Ignore invalid links that mark a session as its own subagent.

**Acknowledgements**

- Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for Windows
    system tray support.
- Thanks to [Rod Boev](https://github.com/rodboev) for keeping oversized VS Code
    Copilot snapshots indexable and ignoring self-referential subagent links.
- Thanks to [Wes McKinney](https://github.com/wesm) for reliable daily usage
    snapshots and release documentation.

______________________________________________________________________

## 0.41.0

<small>2026-08-16</small>

**New features**

- Browse sessions from **DeepSeek Harness**, **TraeX (TRAE CLI 2.0)**,
    **Codebuff and Freebuff**, **Prime Agent**, and **Goose**. Each provider
    keeps the reasoning, tools, session relationships, usage, and costs its
    format records. Prime Agent also preserves Pi-family forks and usage from
    recursive language model calls.
- Import **Gemini Apps** activity from English Google Takeout exports with
    `agentsview import --type gemini-apps`. Each `Prompted` record becomes a
    one-turn session with its exported timezone preserved.
- Find **Qoder IDE** sessions in the platform-specific
    `SharedClientCache/cli/projects` store as well as legacy export directories.
- Generate insights through an OpenAI-compatible `/chat/completions` endpoint.
- Switch expanded tool results between raw text and rendered Markdown.
- Find model-written reports under **Recall → Generated insights** and
    rule-based findings on the separate **Quality** page.
- See how much Recall extraction has processed and manage the generations of
    extracted knowledge it stores.
- Keep Amp usage accurate across model switches by recording the model and token
    counts for each inference.
- See the cost of all delegated work in `agentsview session usage <id>`. Add
    `--own-only` to report only that session's direct usage.
- Read versioned JSON for shell prompts and status integrations with
    `agentsview usage statusline --json`.

**Improvements**

- Keep large Activity reports responsive by processing results in bounded pages
    and avoiding repeated scans of the same data.
- Load daily usage reports faster through narrower database queries.
- Find duplicate prompts faster using an index for comparisons.
- Transfer and parse only changed source files during HTTP sync.
- Use less CPU while idle. Set `disabled_agents` to stop scanning unused local
    sources while keeping their archived sessions. Restart the daemon after
    changing this setting.
- Avoid reparsing unchanged Claude and Codex sessions after a daemon restart.
- Keep startup work bounded on large archives so the daemon can become ready.
- See daemon identity, source coverage, and sync health in status output.
- Recover from invalid Ollama embedding responses on CPU systems by retrying
    through Ollama's native endpoint.

**Bug fixes**

- Show the correct working directory for Kimi sessions.
- Read older Zed thread schemas.
- Restore response items from current VS Code Copilot session files.
- Keep Codex tool output when parsing newly appended transcript content.
- Attach forked Codex turns to their actual parents.
- Avoid counting replayed Codex subagent usage twice.
- Stop repeatedly parsing titled Codex sessions when `session_index.jsonl` is
    missing.
- Remove duplicated history from backgrounded Claude sessions.
- Keep Claude editor context out of session previews.
- Remove stale Claude session rows when a complete parse confirms the source no
    longer contains them.
- Honor explicitly empty agent-directory arrays instead of restoring default
    discovery roots.
- Avoid macOS folder-permission prompts during Git discovery in Documents,
    Downloads, Desktop, iCloud Drive, and cloud-provider folders. Sessions there
    use their recorded paths to identify projects. Set `scan_protected_paths` to
    opt in to Git remote, worktree, and branch details in those folders.
- Keep OpenCode's shared session database from using up recursive file-watcher
    capacity.
- Return from a child session to its root without leaving an accidental filter
    active.
- Report failed interface actions as failures.
- Start reliably when IPv4 and IPv6 listeners encounter port collisions.
- Mark stalled synchronization as unhealthy.

**Acknowledgements**

- Thanks to [Wes McKinney](https://github.com/wesm) for Recall extraction
    progress and generation management; Generated insights and Quality;
    protected path discovery; Codex and Claude freshness, parsing, and cleanup
    fixes; daemon identity and health; HTTP sync, bounded startup, and activity
    scaling; usage performance; and release documentation.
- Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for Prime
    Agent support, Ollama CPU recovery, Codex replay and fork fixes, accurate
    frontend action outcomes, bounded activity scans, lower idle CPU, and
    agent-source controls.
- Thanks to [Rod Boev](https://github.com/rodboev) for Gemini Apps import,
    OpenCode watcher capacity, explicitly empty directory settings, raw and
    formatted tool output, legacy Zed support, OpenAI-compatible insight
    endpoints, Kimi working directories, and related documentation.
- Thanks to [Matthew Jacobs](https://github.com/mjacobs) for complete delegated
    session cost attribution.
- Thanks to [Stephen Cross](https://github.com/scross01) for Codebuff and
    Freebuff support.
- Thanks to [Joonas Bergius](https://github.com/joonas) for Goose support.
- Thanks to [GhostFlying](https://github.com/GhostFlying) for TraeX support.
- Thanks to [Shrivatsa](https://github.com/shrivatsas) for Amp per-inference
    model and token usage.
- Thanks to [Wahaj Ahmed](https://github.com/wahajahmed010) for Qoder
    SharedClientCache discovery.
- Thanks to [Weng Jialin](https://github.com/Stool233) for DeepSeek Harness
    support.
- Thanks to [kai](https://github.com/dpanbug) for JSON statusline output.
- Thanks to [Adam Malcontenti-Wilson](https://github.com/adammw) for keeping
    Claude IDE context out of session previews.
- Thanks to [Naveen Jain](https://github.com/naveenspark) for indexed duplicate
    prompt comparisons.
- Thanks to [Phillip Cloud](https://github.com/cpcloud) for stronger end-to-end
    request failure reporting and more reliable Windows CI coverage.
- Thanks to [Elliot Murphy](https://github.com/statik) for Windows-compatible
    parser fixtures.

______________________________________________________________________

## 0.40.1

<small>2026-08-04</small>

**Bug fixes**

- Keep Kimi Work token totals complete when protocol 1.4 writes a tool result
    before its usage record. Existing affected sessions are corrected on resync.
- Price Kimi Work's `k2d6-agent` model alias at K2.6 rates in SQLite and
    PostgreSQL. Existing affected sessions are corrected on resync.
- Start `agentsview pg serve` successfully on PostgreSQL minor releases whose
    text slicing could fail during the startup audit. The audit now reads
    explicit UTF-8 byte prefixes from compressed session text.

**Acknowledgements**

- Thanks to [Cafeynman](https://github.com/Cafeynman) for preserving Kimi Work
    tool-step usage and correcting K2.6 alias pricing.
- Thanks to [Wes McKinney](https://github.com/wesm) for PostgreSQL startup
    compatibility and release documentation.

______________________________________________________________________

## 0.40.0

<small>2026-08-02</small>

**New features**

- Inspect known projects in the top-level **Data** workspace. Open their
    recorded folders, preview project reassignment across the archive, and
    manage worktree mappings for each machine.
- Browse extracted knowledge in the experimental **Recall corpus**. Filter by
    project, type, generation, or review state; check extraction coverage; and
    follow evidence links back to transcripts. Recall remains local and
    SQLite-only. See [Recall](/docs/recall/) for its limits.
- Exchange parsed sessions through a trusted shared folder with
    `agentsview sync --target`. Each archive tracks progress and imports
    revisions published by its peers. This early workflow is manual: it excludes
    raw provider files and mutable curation, and has no continuous scheduler or
    hosted transport. See [Artifact Folder Sync](/docs/artifact-sync/).
- Build reporting workflows with versioned `agentsview export hour`, `day`, and
    `digest` output. The JSON uses closed UTC hours and content digests, so
    clients can detect corrections and replace an affected hour's report.
- Label filesystem roots by source machine with `[[session_sources]]`. Sessions
    retain the label from their first import through local resync and PostgreSQL
    mirroring.
- Browse **Omnigent** SQLite conversations and **Kimi Work** desktop wire logs.
    Kimi Work sessions include usage metrics when the logs provide them.
- Choose the server-wide **Agentsview** or **Matplotlib** chart palette under
    **Settings > Appearance**.
- Preserve Claude Code's session kind (`sessionKind`) and prompt source
    (`promptSource`) in the archive and when exchanging artifacts.

**Improvements**

- Keep usage totals consistent across reports with shared aggregation rules.
- Avoid floating-point rounding in stored costs by using integer microdollars
    (millionths of a dollar). Human-facing tables still show dollars; versioned
    JSON reports use microdollar objects.
- Find language choices by their native names.
- Use Taiwan-specific terminology in Traditional Chinese (`zh-TW`).
- Reach settings through compact section navigation.
- Find the session-sidebar toggle beside the filters it affects.
- Read repository and worktree paths more easily, with clearer labels and a
    wider tooltip for long or mixed-direction paths.
- Keep Recall extraction API keys in named environment variables instead of
    `config.toml`.
- Keep the daemon's LiteLLM pricing catalog current with daily refreshes.
- Apply input-size pricing thresholds to each usage request before adding up
    costs.

**Bug fixes**

- Preserve nested subagent hierarchies by linking each subagent to the session
    that spawned it.
- Keep active Codex sessions current when sync must retry missing or stale
    source paths.
- Limit reconciliation, recovery polling, and remote sync to the provider roots
    selected for that operation.
- Group sessions launched from Git worktrees under their repositories.
- Read Devin CLI timestamps as epoch seconds instead of milliseconds.
- Use Copilot execution events to measure tool duration.
- Include Mistral Vibe cache-hit tokens in usage statistics.
- Mark terminal API failures as errored outcomes.
- Skip blank embedding inputs without reporting them as rejected records.
- Keep retrying active sessions when sync repeatedly finds stale source paths.

**Acknowledgements**

- Thanks to [Wes McKinney](https://github.com/wesm) for the Data and Recall
    workspaces; artifact publication, peer import, and folder transport;
    Omnigent support; nested-subagent, Codex freshness, repository attribution,
    and remote-root fixes; and release documentation.
- Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for exact
    microdollar accounting, chart palettes, compact Settings navigation, the
    relocated sidebar toggle, path presentation, daily pricing refresh,
    request-band pricing, and blank-embedding handling.
- Thanks to [Matthew Jacobs](https://github.com/mjacobs) for versioned reporting
    exports.
- Thanks to [Erik Krogen](https://github.com/xkrogen) for machine-labeled
    filesystem session sources.
- Thanks to [潦草学者](https://github.com/liaocaoxuezhe) for unified usage metrics
    and Kimi Work support.
- Thanks to [Christo Wilken](https://github.com/TweedBeetle) for Claude Code
    session-kind and prompt-source metadata.
- Thanks to [BoX Fan](https://github.com/coffee0127) for native language names
    and Taiwan-specific Traditional Chinese localization.
- Thanks to [Rod Boev](https://github.com/rodboev) for scoped reconciliation,
    degraded-coverage polling, and remote roots; and terminal error outcomes.
- Thanks to [John Riviello](https://github.com/JohnRiv) for correcting Devin
    timestamps.
- Thanks to [Grégoire](https://github.com/verdie-g) for Mistral Vibe cache-hit
    usage.
- Thanks to [Christina7](https://github.com/Christina7) for accurate Copilot
    tool timing.
- Thanks to [nb213](https://github.com/binyangzhu000-sudo) for Recall extraction
    API-key environment variables.
- Thanks to [Alex Kreidler](https://github.com/alexkreidler) for bounding
    persisted Claude tool-result reads.

______________________________________________________________________

## 0.39.0

<small>2026-07-27</small>

**New features**

- Browse sessions from **Poolside Agent CLI**, **RooCode**, the **Kilo
    (legacy)** VS Code extension, and **Trae**. Trae supports legacy inline
    messages; modern encrypted layouts receive an unsupported-format message.
- Turn selected sessions into searchable knowledge linked to transcript evidence
    with experimental **Recall extraction**. It offers opt-in scheduled
    local-model processing, generation management, evidence validation, and
    keyword, semantic, or combined search. A read-only evidence panel shows the
    source material. Recall remains local and SQLite-only; see
    [Recall](/docs/recall/) for its limits.
- Use the application in **French**.
- Set up semantic search from the command palette. Follow its configuration and
    restart steps, start an embedding build, and watch progress. The palette
    retries the query when the index is ready.
- Break down daily usage by machine with
    `agentsview usage daily --json --breakdown`.
- Include recorded subagent costs in the parent session's total.
- See repository and worktree context in **Session Vital Signs**.
- See session age in human-readable `agentsview session search` results.
- The experimental portable-session format and local store provide a foundation
    for archive exchange. This release has no user-facing import or export
    command for that format.

**Improvements**

- Keep background sync memory and work proportional to changed files and
    affected Gemini roots.
- Improve semantic matching with distinct embedding prefixes for queries and
    documents.
- Detect and repair invalid stored embedding vectors automatically.
- Update PostgreSQL vectors incrementally as sessions change.
- Start analysis **Calls** details collapsed.
- Label inline teammate messages distinctly.
- Give active attribution chart series stable, distinct colors.
- Preserve Claude session identity metadata.
- Include the recorded model in generated resume commands.
- Configure the API write timeout and get clearer details when a request times
    out.

**Bug fixes**

- Apply session date filters correctly across browser time zones.
- Keep saved rolling date ranges current as time passes.
- Allow project selection when a project has an empty name.
- Preserve project names when opening sessions from search results.
- Mark failed and invalid OpenCode tool calls correctly.
- Use OpenCode's recorded session directory in preference to its project's
    worktree path.
- Read current Grok Build persistence formats.
- Include Grok usage from `updates.jsonl` and count each turn's usage instead of
    treating the final snapshot as the whole session.
- Use Copilot-reported billing as the authoritative session cost.
- Preserve remote Markdown export links.
- Keep legacy archives intact during schema repair.
- Report daemon startup progress until it is ready.
- Preserve detailed progress messages during a full resync.
- Use the correct default Poolside directory on Linux.
- Avoid discovering the same resolved Poolside target twice over SSH.

**Acknowledgements**

- Thanks to [Wes McKinney](https://github.com/wesm) for Recall extraction,
    retrieval, and evidence work; the portable artifact foundation; bounded
    daemon sync and Gemini reconciliation; and release documentation.
- Thanks to [Matthew Jacobs](https://github.com/mjacobs) for guided semantic
    setup, the session-search age column, Poolside target deduplication, daemon
    startup reliability, and Antigravity parent links.
- Thanks to [Tyler Gibbs](https://github.com/tylergibbs1) for keeping Claude IDE
    context out of generated session titles.
- Thanks to [ajinkyajacob](https://github.com/ajinkyajacob) for detecting
    invalid and failed OpenCode tool calls.
- Thanks to [Stephen Cross](https://github.com/scross01) for Poolside Agent CLI,
    RooCode, Kilo legacy, and the corrected Poolside Linux directory.
- Thanks to [Berend de Boer](https://github.com/berenddeboer) for using
    OpenCode's actual session directory.
- Thanks to [Gabriel Mitelman Tkacz](https://github.com/gtkacz) for fixing
    browser-timezone session date filters.
- Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for
    collapsed analysis call details, repository context, Grok format alignment,
    invalid-vector repair, and provider-format provenance.
- Thanks to [Rod Boev](https://github.com/rodboev) for Trae support, teammate
    labels, subagent cost rollups, project-selection fixes, Claude identity and
    resume-model preservation, server timeout detail, Grok usage ingestion,
    incremental PostgreSQL vector reconciliation, and attribution colors.
- Thanks to [Daniel Delattre](https://github.com/delattre1) for correcting
    Grok's per-turn usage accounting.
- Thanks to [TzeKei Lee](https://github.com/chikei) for parsing OhMyPi subagent
    transcripts as nested sessions.
- Thanks to [Erik Krogen](https://github.com/xkrogen) for using Copilot-reported
    billing as the authoritative session cost.
- Thanks to [David Riordan](https://github.com/riordan) for role-aware embedding
    prefixes.
- Thanks to [serverless83](https://github.com/serverless83) for tracking Hermes
    `skill_view` usage.
- Thanks to [kai](https://github.com/dpanbug) for French localization and the
    localized analytics model filter.
- Thanks to [Phillip Cloud](https://github.com/cpcloud) for canceling obsolete
    frontend reads and refreshing pricing before PostgreSQL pushes.
- Thanks to [Kushida](https://github.com/ShiroKSH) for preserving legacy
    archives during schema repair and preserving remote Markdown export links.
- Thanks to [TechnoPhobe01](https://github.com/Technophobe01) for making API
    write timeouts configurable.
- Thanks to [bangddong](https://github.com/bangddong) for fixing stale rolling
    session date bounds.
- Thanks to [jahabdank](https://github.com/jahabdank) for Hermes profile
    snapshots and the SSH-sync deprecation.
- Thanks to [matt wilkie](https://github.com/maphew) for collaboration on the
    portable artifact foundation.

______________________________________________________________________

## 0.38.1

<small>2026-07-13</small>

**Bug fixes**

- Restore correct **parent-child lineage and titles for Codex subagent
    sessions**, including current multi-agent metadata and addressed agent
    messages. Opaque encrypted tool payloads remain excluded from transcripts
    and search.

**Acknowledgements**

- Thanks to [Wes McKinney](https://github.com/wesm) for restoring Codex subagent
    lineage and titles and for release documentation.

______________________________________________________________________

## 0.38.0

<small>2026-07-13</small>

**New features**

- Open local Codex threads in Codex Desktop and Claude workspaces in Claude Code
    through **desktop deep links**. On macOS, closing the desktop window now
    keeps AgentsView available from a menu-bar status item with actions to show
    the window, open logs, check for updates, and quit.
- Manage the writable SQLite daemon with
    **`agentsview daemon start|status|restart|stop`**. The commands use the
    effective `config.toml`, leave read-only PostgreSQL servers alone, and
    report startup state, URL, PID, live daemon version, and uptime.
- Store and review provenance-linked durable knowledge with experimental
    **Recall**. Recall supports lexical query and task briefs, exact
    transcript-evidence validation, host-owned review states, supersession,
    measurement events, dry-run extraction, and guarded reviewed imports.
- Search a shared PostgreSQL archive by meaning with pgvector-backed semantic
    and hybrid search. `pg push` copies changed chunks from the active local
    embedding generation, `pg serve` and `--pg` reads search a matching
    generation, and `pg vectors list|drop` manages stored generations.
- Choose **Semantic** and **Hybrid** modes from the web command palette
    alongside Full text search, with remembered mode selection and actionable
    index or configuration errors.
- Resume reading where you left off. The browser tracks transcript progress,
    marks sessions with new content, places a boundary at the first unread
    message, and supports `Shift+J`/`Shift+K` navigation between user prompts.
- Follow an active **embedding build** from Settings, including phase, model,
    dimensions, chunk progress, throughput, elapsed time, estimated completion,
    and local generations.
- Use `request_dimensions` with embedding models and endpoints that support
    **Matryoshka-reduced vectors**, keeping the requested dimension in the
    generation fingerprint and validating every response.
- Explore **skill usage trends** in Analytics by day, week, or month, with
    per-skill series controls.
- Browse **Grok Build** sessions with messages, thinking, tool calls, and usage
    when `chat_history.jsonl` and `signals.json` are available.
- Browse **ZCode** messages, thinking, tool calls, results, and usage from its
    local SQLite archive.
- Read version details from the stable v1 **`agentsview version --json`**
    contract.
- Export richer content-free session evidence as JSON or NDJSON with
    privacy-bounded project, repository, worktree, checkout, pricing, usage,
    cursor, and archive-generation evidence without transcript text. Releases
    0.38.0 and 0.38.1 mislabeled this incompatible shape as v1; current builds
    report it as v2.

**Improvements**

- Speed up configured HTTP **full remote syncs** by rebuilding local and remote
    sessions together with FTS suspended, while avoiding retransfers of
    unchanged files from manifest-capable remotes.
- Bound **passive daemon memory and background sync work** by changed paths and
    provider capabilities instead of repeatedly materializing archive-wide
    session state.
- Reuse JSONL reader workspaces, apply **Codex appends** incrementally, and
    update **Claude subagent linkage** incrementally to reduce parser and sync
    work on active transcripts.
- Let Analytics, Usage, Activity, Trends, and Insights date ranges be linked
    globally or controlled independently from Settings.
- Keep **`daemon restart` startup progress** attached to the terminal until the
    replacement daemon is ready, with periodic phase and elapsed-time updates
    during long migrations or initial syncs.

**Bug fixes**

- Keep Activity's calendar-relative views current when the local date changes
    without requiring a page refresh.
- Align `agentsview stats` session totals with the default visibility rules used
    by session lists, including one-shot, automated, child, and deleted
    sessions.
- Report the running daemon's **actual live version** in lifecycle status output
    instead of trusting a possibly stale runtime-record value.
- Recover safely when a writable daemon still owns the archive but its runtime
    record is missing, and surface runtime-record publication warnings in server
    logs.
- Retry desktop backend shutdown before installing an update, avoiding failed
    updates while the sidecar is still exiting.
- Replay replaced JSONL segments from **VS Code Copilot** instead of treating
    same-length splices as append-only transcript growth.
- Export only the requested **Hermes** session when one transcript file contains
    multiple sessions.
- Prevent missing hashed SPA assets from falling back to stale HTML content.
- Recognize trusted **Windows directory owners** correctly through the updated
    filesystem trust checks.

**Acknowledgements**

- Thanks to [i.an](https://github.com/randomradio) for desktop deep links and
    the macOS menu-bar status item.
- Thanks to [Rod Boev](https://github.com/rodboev) for transcript reading
    progress, user-prompt navigation, Grok and ZCode ingestion, stats visibility
    parity, Hermes export fixes, Claude linkage performance, and daemon
    recovery.
- Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for the
    stable version and session-evidence contracts, embedding build status,
    reduced output dimensions, and JSONL parser workspace reuse.
- Thanks to [ArBing Xie](https://github.com/arbing) for full Grok Build
    transcript ingestion.
- Thanks to [Kajetan Świerk](https://github.com/k0zmo) for VS Code Copilot
    splice-replacement replay.
- Thanks to [Leuconoe](https://github.com/Leuconoe) for reliable desktop update
    installation while the backend exits.
- Thanks to [Wes McKinney](https://github.com/wesm) for Recall, PostgreSQL and
    command-palette semantic search, skill trends, daemon lifecycle and
    progress, independent date ranges, remote-sync and background-memory
    improvements, Codex append performance, Activity date rollover, live daemon
    version reporting, SPA fallback and Windows owner fixes, and release
    documentation.

______________________________________________________________________

## 0.37.5

<small>2026-07-09</small>

**New features**

- Show richer Antigravity IDE sessions when **`agy-reader` trajectory sidecars**
    are available, while falling back to the existing heuristic decode when a
    sidecar is missing, malformed, or incomplete.

**Bug fixes**

- Identify locally ingested sessions by the machine's hostname instead of the
    ambiguous `local` label, and keep full-rebuild safety independent when a
    configured remote has the same hostname as the collector.

- Remove **recommended-plugin context injected into Codex sessions** from parsed
    transcripts so it no longer appears as user-authored content.

- Include **overnight session activity** in date-filtered results by matching
    dates against session activity windows instead of only session start dates.

**Acknowledgements**

- Thanks to [Matthew Jacobs](https://github.com/mjacobs) for `agy-reader`
    trajectory sidecar support in Antigravity IDE sessions.
- Thanks to [Wes McKinney](https://github.com/wesm) for Codex recommended-plugin
    filtering, overnight date-filter support, and release documentation.

______________________________________________________________________

## 0.37.4

<small>2026-07-09</small>

**New features**

- Transfer only changed remote files after the first HTTP sync. The collector
    compares a remote manifest with a persistent per-host mirror and requests
    only changed files when fewer than half need fetching. Deleted remote files
    leave the mirror without deleting sessions already stored in the archive.

**Improvements**

- Include **GPT-5.6 model pricing** for the base alias and the Sol, Terra, and
    Luna variants in the embedded fallback catalog, so fresh installs and
    offline usage reports can estimate their costs without a network fetch.
- Explain **default `session list` exclusions** on stderr when one-shot or
    automated sessions are hidden, including the number in each category and the
    flags that include them. Structured stdout remains unchanged for scripts.

**Acknowledgements**

- Thanks to [Wes McKinney](https://github.com/wesm) for incremental HTTP remote
    sync, GPT-5.6 fallback pricing, and release documentation.
- Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for making
    the `session list` default exclusions visible.

______________________________________________________________________

## 0.37.3

<small>2026-07-09</small>

**Bug fixes**

- Restore **optimized SQLite builds for Linux release binaries and Docker
    images** by preserving Go's default `-O2 -g` cgo flags when overriding
    `CGO_CFLAGS`, improving full-text search and query performance in those
    artifacts.

**Acknowledgements**

- Thanks to [Wes McKinney](https://github.com/wesm) for restoring optimized
    release and Docker SQLite builds.

______________________________________________________________________

## 0.37.2

<small>2026-07-08</small>

**Improvements**

- Speed up **periodic syncs for unchanged OpenCode-family SQLite containers**.
    Once a full pass has verified every session in a shared OpenCode-format
    SQLite database, later idle passes can skip the container before per-session
    fingerprinting by comparing SQLite write markers for the database and WAL.
- Reduce **heap retention after large sync backfills** by periodically returning
    memory to the operating system while archived signal and secret
    recomputations walk large message and tool-result payloads.

**Bug fixes**

- Show **OpenCode tool-call skill names** in tool analytics by extracting the
    dedicated `skill` tool input and applying the existing `SKILL.md` inference
    heuristics to OpenCode read and shell calls.
- Shut down **watcher-triggered syncs** cleanly by threading the server run
    context through changed-path syncs, prioritizing watcher stop signals, and
    making unwatched-directory polling exit on cancellation.
- Fix **desktop app icon spacing** by insetting the shared icon artwork and
    regenerating the checked-in PNG, ICNS, and ICO assets.

**Acknowledgements**

- Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for speeding
    up unchanged OpenCode-family SQLite container syncs.
- Thanks to [Rod Boev](https://github.com/rodboev) for OpenCode skill-name
    extraction and large-backfill memory reductions.
- Thanks to [Wes McKinney](https://github.com/wesm) for watcher shutdown fixes,
    desktop icon spacing, and release documentation.

______________________________________________________________________

## 0.37.1

<small>2026-07-08</small>

**New features**

- Find sessions by meaning with **semantic and hybrid search** backed by an
    opt-in local embeddings index. AgentsView embeds conversation units,
    supports `agentsview embeddings build|list|activate|retire`, adds
    `session search --semantic` and `--hybrid`, and returns citation ranges with
    lineage metadata for sidechain and subagent matches.
- Export content-free session summaries through a v1 JSON/NDJSON contract.
    `agentsview export sessions` emits session metadata, usage totals, pricing
    provenance, project identity, stable cursors, and reset errors without
    transcript text.
- Analyze one session from its header and store the report with other insights.
    The analysis uses that session's messages, timing, and usage.
- Browse **Posit Assistant, Windsurf workspace chat, Qoder, and ZCode
    sessions**. These providers cover Posit Assistant workspace conversations,
    Windsurf `workspaceStorage` chat state, Qoder project transcripts and
    sidecars, and ZCode's local SQLite session database.
- Use the application in **Korean (`ko`)**, alongside English, Simplified
    Chinese, and Traditional Chinese.
- Render **Mermaid fenced code blocks** in markdown messages while keeping the
    source readable if the Mermaid runtime cannot load.
- Show **session context and detailed token breakdowns** in usage views,
    including session-level output-token and peak-context details.
- Copy tool input and output separately with **tool-block copy buttons**.
- Map sessions back to repositories with **worktree layout mappings** in
    Settings. Use explicit path-prefix mappings or the `repo_dot_worktrees`
    layout for paths like `<prefix>/<repo>.worktrees/<branch>/...`.
- Limit local ingestion to approved working-directory prefixes with
    **`sync_include_cwd_prefixes`** in `config.toml`, so sync can ingest only
    sessions whose working directory falls under an allowed path prefix.

**Improvements**

- Render **CLI session search results as an aligned table** for the default
    no-context human output, with terminal-width-aware truncation.
- Reduce **push sync churn** by ignoring volatile stat fields when deciding
    PostgreSQL push candidates.
- Keep **unchanged OpenCode-family container sessions** out of sync updates, so
    container rows that did not change no longer churn during sync.

**Bug fixes**

- Parse **Codex custom tool calls** correctly so custom tool invocations are
    preserved as tool blocks instead of falling through malformed paths.
- Apply **`config.toml` port settings** to the active server config before
    startup, so configured ports affect the runtime server just like CLI flags.
- Preserve **calendar range picker selections** after range changes in the
    frontend.
- Apply **agent exclusions consistently in usage filters**, including Usage API
    and frontend paths that previously missed the exclusion set.
- Include **subagent sessions in activity report cost totals**, matching the
    session rows that contribute to the report.
- Map **OhMyPi `parentSession` headers** to `parent_session_id`, preserving
    parent-child lineage for OMP transcripts.
- Skip **local git discovery for sessions from other machines**, avoiding
    host-local repository probes for synced foreign-machine sessions.
- Fix **Linux release builds** by compiling the sqlite-vec cgo bindings against
    the SQLite header bundled with `mattn/go-sqlite3`. This is why the release
    ships as 0.37.1: the 0.37.0 tag never produced binaries.

**Acknowledgements**

- Thanks to [Wes McKinney](https://github.com/wesm) for semantic search, session
    summary export, activity cost fixes, foreign-machine git-discovery
    safeguards, the Linux release-build fix, and release documentation.
- Thanks to [Rod Boev](https://github.com/rodboev) for Windsurf workspace chat,
    Qoder and ZCode support, Mermaid rendering, usage context and token
    breakdowns, worktree layout mappings, tool-block copy buttons,
    single-session insight analysis, and the Codex custom tool-call fix.
- Thanks to [Matthew Jacobs](https://github.com/mjacobs) for aligned CLI session
    search output and OMP parent-session lineage mapping.
- Thanks to [Elliot Murphy](https://github.com/statik) for Posit Assistant
    session support.
- Thanks to [Rob Schilder](https://github.com/RobSchilderr) for
    `sync_include_cwd_prefixes` ingestion filtering.
- Thanks to [Phillip Cloud](https://github.com/cpcloud) for PostgreSQL
    push-churn reductions, OpenCode-family sync churn fixes, and calendar
    range picker preservation.
- Thanks to [Mr Koala](https://github.com/Mr-Koala) for applying configured port
    settings to the active runtime config.
- Thanks to [Prateek Rungta](https://github.com/prateek) for consistent usage
    agent-exclusion filtering.
- Thanks to [Leuconoe](https://github.com/Leuconoe) for the Korean (`ko`)
    localization.
- Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for
    recurring sync and database performance benchmark gates.

______________________________________________________________________

## 0.36.1

<small>2026-07-03</small>

**New features**

- Browse **Devin CLI sessions**. AgentsView discovers Devin CLI roots, reads
    local session data from the `cli/` subtree, parses Devin messages and tool
    activity, includes Devin in supported-agent metadata, and documents the safe
    root to share when filing bug reports.
- Get accurate **`parse-diff` diagnostics** for sessions last written through
    the incremental-append path. These rows are now classified as
    `incremental_skew`, excluded from `--fail-on-change`, and accompanied by
    guidance to run a full resync for a clean parser-drift baseline.
- Report **Antigravity `gen_metadata` without usage anomalies** in sync
    summaries, so operators can spot Antigravity records that contain generation
    metadata but did not produce normalized usage totals.

**Improvements**

- Show clearer **startup and resync state** while AgentsView initializes.
    Background startup now publishes the daemon PID, elapsed time, current
    phase, progress detail, and log path for `agentsview serve status`, while
    full resyncs print durable phase and completion lines.
- Improve **remote sync configuration and error reporting**. HTTP remote sync
    now validates configured hosts more directly, keeps ad hoc HTTP remotes
    unsupported, and maps common failures such as token rejection, missing
    remote endpoints, connection refusal, DNS failures, and timeouts to
    actionable messages.
- Refresh **frontend controls and dialogs** by migrating the Svelte UI to the
    shared `@kenn-io/kit-ui` components, making filters, range pickers, dialogs,
    settings controls, copy buttons, refresh controls, and related interaction
    states more consistent across pages.

**Bug fixes**

- Discover **OhMyPi sessions with a leading title slot**, matching the current
    OMP/Pi-style transcript shape instead of skipping those files.
- Reparse **in-place Claude rewrites** even when the source file size and mtime
    are unchanged, so same-length edits no longer leave stale stored messages.
- Fix **data-version resync completion** so preserved orphaned sessions and
    sessions copied through an aborted-resync fallback still receive the
    backfills they need instead of being treated as fully rewritten.
- Scope **PostgreSQL session-alias backfill markers per push target**, so one
    PostgreSQL destination cannot incorrectly satisfy or block the required full
    alias backfill for another target.

**Acknowledgements**

- Thanks to [Aaron Florey](https://github.com/aaronflorey) for Devin CLI session
    discovery and parsing.
- Thanks to [Matthew Jacobs](https://github.com/mjacobs) for `parse-diff`
    incremental-skew diagnostics, OMP leading-title discovery, Antigravity
    `gen_metadata` anomaly reporting, and the same-size same-mtime Claude
    rewrite fix.
- Thanks to [Wes McKinney](https://github.com/wesm) for startup transparency,
    resync consistency fixes, and remote sync configuration and error reporting.
- Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for the
    frontend migration to shared UI controls and dialogs.
- Thanks to [Rod Boev](https://github.com/rodboev) for scoping PostgreSQL
    session-alias backfill markers by target.

______________________________________________________________________

## 0.36.0

<small>2026-07-02</small>

**New features**

- Compare the cost of any two project or model slices from the Usage page or
    API. The comparison uses the current date and filter window, and reports
    cost, sessions, tokens, per-session averages, and absolute and percentage
    changes. The REST endpoint is `GET /api/v1/usage/pairwise-comparison`.
- See a **malformed-line badge** when AgentsView recovered a session but skipped
    malformed source lines. The persisted `parser_malformed_lines` count makes
    partially recovered transcripts visible without opening CLI sync logs.
- Use the application in **Traditional Chinese (`zh-TW`)**, alongside English
    and Simplified Chinese.
- Fork a **Claude session from any selected message**. Claude message headers
    now expose a fork action that renders the transcript through the selected
    ordinal into a temporary prompt and launches `claude` from the session
    working directory, or returns a copyable command when launch is not
    available.
- Filter sessions, search, analytics, activity, and usage by Git branch. The
    `GET /api/v1/branches` endpoint returns distinct `(project, branch)` pairs
    with opaque filter tokens, and session, search, analytics, activity, and
    usage endpoints accept those tokens as `git_branch`. Project-scoped tokens
    keep same-named branches in different repositories distinct and preserve
    empty branch values.
- See an **Unverified schema** badge when an Antigravity session came from an
    unrecognized schema. Antigravity IDE and CLI parsers fingerprint SQLite
    schemas into `source_version`; unknown fingerprints get an
    `agy-schema:<prefix>` marker, session details expose
    `decode_confidence: "low"`, sync summaries count the affected sessions,
    `doctor sync` reports them, and the UI shows an **Unverified schema** badge.

**Improvements**

- Improve **Cursor attribution in stats** so `agentsview stats` and the stats
    service read the host-local Cursor attribution database with parity between
    direct and daemon-backed execution. Cursor attribution remains machine-local
    and reports unsupported project filters explicitly.
- Extend **`parse-diff` coverage** to DB-backed Warp, Forge, and Piebald
    sessions by allowing provider-authoritative sources, not only file-backed
    parsers.
- Reduce **daemon sync CPU usage while sessions are actively streaming** by
    avoiding repeated skip-check work on hot files that are still being written.
- Improve **unsupported usage reporting** from agent capabilities. Agents now
    advertise whether they lack per-message token data and whether their costs
    are denominated in AI credits (surfaced as "Copilot AI Credits" for Copilot
    agents) as separate capabilities, so Copilot-family filters keep
    Copilot-specific wording while other no-token agents get generic guidance.
- Publish a **`stable` Docker image tag** on tagged releases. `stable` always
    points at the most recent tagged release, while `latest` continues to track
    `main` and exact version tags remain immutable.

**Bug fixes**

- Fix **Visual Studio 2026 Copilot session parsing** for the current trace
    layout while preserving the existing Visual Studio Copilot agent identity
    and discovery paths.
- Surface **unsupported Copilot usage filters** correctly in the Usage page and
    API instead of showing an empty report without the Copilot no-token-data
    note.
- Backfill **worktree mappings** for sessions that have empty working-directory
    rows but can be matched from sibling sessions under the same mapping.
- Prevent **OpenCode WAL watcher feedback loops** by reading OpenCode-family
    SQLite databases through read-only file URIs, ignoring transient `-shm`
    events, and only treating main database or data-bearing WAL changes as
    meaningful.
- Remove **outdated Copilot billing wording** from CLI usage output. The note
    now says Copilot records do not include token or cost data AgentsView can
    total, rather than referring to old billing terminology.

**Acknowledgements**

- Thanks to [Rod Boev](https://github.com/rodboev) for pairwise usage
    comparisons, Cursor attribution parity, Claude message-point session
    forking, worktree-mapping backfills, unsupported usage capability metadata,
    usage filter fixes, Visual Studio 2026 Copilot session parsing, and the
    `stable` Docker image tag.
- Thanks to [Matthew Jacobs](https://github.com/mjacobs) for parser
    malformed-line badges, Antigravity schema-confidence reporting,
    provider-backed `parse-diff` coverage, the Copilot CLI wording fix, and MCP
    schema documentation.
- Thanks to [Linus](https://github.com/Playgrand-by-linus) for the Traditional
    Chinese (`zh-TW`) localization.
- Thanks to [Prateek Rungta](https://github.com/prateek) for the project-scoped
    branch filter foundation.
- Thanks to [Trent Nelson](https://github.com/tpn) for preventing OpenCode WAL
    watcher feedback loops.
- Thanks to [Wes McKinney](https://github.com/wesm) for daemon sync CPU
    reduction, Windows test-suite fixture reuse, and release documentation.

______________________________________________________________________

## 0.35.2

<small>2026-06-30</small>

**Bug fixes**

- Fix **PostgreSQL push sync** so skipped ownership conflicts no longer block
    the session-alias backfill marker.

**Acknowledgements**

- Thanks to [leejuhanKr](https://github.com/leejuhanKr) for fixing PostgreSQL
    push sync behavior around skipped ownership conflicts.

______________________________________________________________________

## 0.35.1

<small>2026-06-30</small>

**New features**

- Add **OpenClaude session support** so AgentsView can discover, import, and
    display OpenClaude JSONL sessions alongside Claude Code and other local
    agents.
- Add **Copilot CLI usage guidance** for records that include aggregate usage
    metadata but do not include per-message token counts.

**Bug fixes**

- Require **daemon transport** for CLI read commands that depend on
    daemon-backed data.
- Surface **desktop backend startup failures** clearly instead of hiding the
    underlying error.
- Validate **desktop updater signatures** before applying updates.

**Acknowledgements**

- Thanks to [Rod Boev](https://github.com/rodboev) for OpenClaude session
    support.
- Thanks to [Matthew Jacobs](https://github.com/mjacobs) for Copilot CLI usage
    guidance when usage records do not include per-message token counts.
- Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for the
    daemon-transport requirement on CLI read commands.
- Thanks to [Wes McKinney](https://github.com/wesm) for desktop backend error
    surfacing, desktop updater signature validation, and release documentation.

______________________________________________________________________

## 0.35.0

<small>2026-06-29</small>

**New features**

- Add **HTTP daemon remote sync** so configured remote hosts can sync through
    the local daemon instead of requiring each CLI invocation to perform the
    work directly.
- Add **PostgreSQL serve support for curation and insights**.
    `agentsview pg serve` can now back starred, trashed, renamed, and insight
    workflows from the shared PostgreSQL store.
- Add a read-only **`agentsview mcp` server** for MCP-capable assistants to
    search sessions, inspect message windows, and summarize usage from the
    AgentsView archive. See [MCP Server](/docs/mcp/).
- Add **Recent Edits**, a top-level feed for reviewing file edits across
    sessions and jumping back to the exact message that made each change. See
    [Recent Edits](/docs/recent-edits/).
- Add **batch session selection and deletion** in the sidebar.
- Add **S3-compatible object storage discovery** for Claude and Codex session
    roots, so a central AgentsView instance can sync raw session files from S3,
    MinIO, R2, OSS, and similar stores. See
    [S3-Compatible Session Sources](/docs/configuration/#s3-compatible-session-sources).
- Add **Chinese localization** plus language settings across the frontend.
- Add **UI text-size scaling** and **high-contrast** appearance mode.
- Add an **Analytics dashboard model filter** that scopes dashboard panels to
    selected models. See [Model Filter](/docs/usage/#model-filter).
- Add **export and publish actions for generated insights**.
- Add **IcodeMate** agent support.
- Add **Cursor admin usage ingestion** to the Usage board.
- Add **Kimi cost estimation** from aggregate token usage.
- Add **per-remote sync intervals** for configured remote hosts.
- Add **named PostgreSQL push targets** so separate destinations can keep their
    own connection and watermark state.
- Add **offline LiteLLM pricing fallback data** for usage and cost reporting.

**Improvements**

- Make **local CLI and desktop workflows daemon-first**, aligning commands with
    the long-running local service used by the desktop app.
- Standardize **`--format` and `--json` output flags** across commands.
- Surface **parser anomaly signals** in sync summaries so malformed or
    suspicious parser output is easier to notice.
- Stream **remote sync progress through the daemon** with per-phase elapsed
    time.
- Improve **daemon replacement handling** for `agentsview serve`.
- Preserve **Pi message tree lineage**.
- Preserve **XML-style prompt tags** in rendered markdown.
- Show **summary-mode Antigravity CLI sessions** and record Antigravity
    producing-version metadata.
- Enrich **tool summaries** and add a **skim layout** for session reading.
- Add an **in-page help affordance** for Insights.
- Add **right-side axis labels** to the concurrency timeline.
- Require **opt-in Aider discovery** to avoid scanning large or sensitive
    directory trees unexpectedly.
- Add `substrings` and `exact_matches` to **automated session detection**
    configuration.
- Publish **raw markdown route companions** for docs pages.
- Deprecate **Amp support documentation** now that current Amp releases may keep
    complete threads server-side.

**Bug fixes**

- Include **Claude.ai export attachments** during import.
- Honor **`CLAUDE_CONFIG_DIR`** for Claude session discovery.
- Support **explicit WSL paths** in desktop environment settings.
- Persist **desktop sidecar logs** for desktop builds.
- Use **native webview zoom** in the desktop app, fixing Windows zoom rendering.
- Repair the **AppImage DirIcon** after bundling.
- Fix **remote daemon progress reporting** so each sync phase stays visible with
    elapsed time.
- Fix a **resync discovery performance regression** and correct its
    mis-attributed phase timing.
- Detect **Codex title-only renames** during full sync.
- Repair **persisted Codex goal-context rows**.
- Treat Codex **`/goal` continuation context** as system content.
- Fix **Gemini per-turn context token** calculation.
- Fix **Gemini insight generation** by no longer forcing a sandboxed Gemini CLI
    run.
- Count **subagent sessions** in analytics totals.
- Clamp **analytics top-session active duration** by idle gaps.
- Scope **filtered PostgreSQL push watermarks** correctly.
- Reset **push watermarks** when PostgreSQL targets change.
- Fail **blocked PostgreSQL pushes** and surface push errors.
- Accept duration syntax for **`usage daily --since` and `--until`**.
- Deduplicate **replayed continued-session usage rows**.
- Suppress the **Local reporter timezone sentinel** in stats.
- Fall back to `AGENTSVIEW_GITHUB_TOKEN` and the GitHub CLI auth token for local
    **Gist publishing**.
- Install the binary with an **atomic rename** in `make install`.
- Skip compatible PostgreSQL push schema DDL where it is not needed.

**Acknowledgements**

- Thanks to [Wes McKinney](https://github.com/wesm) for HTTP daemon remote sync,
    daemon-first CLI and desktop workflows, Recent Edits, UI text-size scaling
    and high-contrast mode, remote sync progress fixes, daemon replacement
    handling, raw markdown docs routes, Amp documentation deprecation,
    PostgreSQL push watermark fixes, and installer hardening.
- Thanks to [Rod Boev](https://github.com/rodboev) for PostgreSQL serve curation
    and insight persistence, generated insight export and publishing, Cursor
    admin usage ingestion, per-remote sync intervals, named PostgreSQL push
    targets, offline LiteLLM pricing fallback data, Pi lineage preservation,
    Insights help, desktop fixes, Claude import/config fixes, and usage/stat
    fixes.
- Thanks to [Matthew Jacobs](https://github.com/mjacobs) for the MCP server,
    parser anomaly signals, Codex rename and `/goal` handling fixes, Antigravity
    summary-mode sessions, blocked PostgreSQL push error handling, and parser
    validation work.
- Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for the
    provider source-set migration work, frontend control chrome guard, localized
    reading-control pluralization, and analytics active-duration correction.
- Thanks to [icatw](https://github.com/icatw) for Chinese localization and
    frontend localization coverage.
- Thanks to [Prateek Rungta](https://github.com/prateek) for standardized CLI
    output flags and duration syntax for `usage daily`.
- Thanks to [DanielMao](https://github.com/DanielMao1) for S3-compatible session
    discovery.
- Thanks to [huaiyuWangh](https://github.com/huaiyuWangh) for batch sidebar
    selection and deletion.
- Thanks to Leonidas Lux for IcodeMate agent support.
- Thanks to [Junt184](https://github.com/Junt184) for Kimi cost estimation.
- Thanks to [Jesse Robbins](https://github.com/jesserobbins) for counting
    subagent sessions in analytics totals.
- Thanks to Trent Nelson for repairing persisted Codex goal-context rows.
- Thanks to [Martin Wimpress](https://github.com/flexiondotorg) for compatible
    PostgreSQL push schema handling.

______________________________________________________________________

## 0.34.5

<small>2026-06-23</small>

**Bug fixes**

- Keep **PostgreSQL session reads** opt-in instead of enabling them
    unexpectedly.

**Documentation**

- Refresh **command and session API docs** for current behavior.

______________________________________________________________________

## 0.34.4

<small>2026-06-22</small>

**New features**

- Reject **exported archives from newer AgentsView versions** so incompatible
    imports fail safely.

**Improvements**

- Refresh **daily usage totals** correctly while reducing repeated pricing
    lookup work.
- Group **GitHub Actions Renovate updates** in CI dependency automation.

**Bug fixes**

- Avoid **macOS Photos permission prompts** while scanning Aider sessions.
- Avoid **macOS Music permission prompts** while scanning Aider sessions.
- Reparse **stale Roborev CI projects** so updated session data appears
    correctly.

______________________________________________________________________

## 0.34.3

<small>2026-06-22</small>

**Improvements**

- Make **full resync rebuilds** more efficient, reducing sync cost for large
    archives.
- Update documentation for the latest **command, usage, and session API**
    changes.

**Bug fixes**

- Recognize **embedded security review prompts** correctly in stored messages.

______________________________________________________________________

## 0.34.2

<small>2026-06-22</small>

**New features**

- Show **detailed resync progress** while full resyncs are running, so the UI
    can report the current phase instead of only showing a generic syncing
    state.
- Add a **resume-focused session table** to `agentsview session list`, including
    `--resume` and `--active` modes for quickly finding recently active
    sessions.

**Improvements**

- Add **native session links in the sidebar** when an agent exposes a supported
    resume target.
- Redesign the **supported agents docs grid** as uniform clickable chips.

**Bug fixes**

- Handle **search terms with operator characters** without returning server
    errors.
- Parse **native Kimi Code records** correctly.
- Improve **incremental JSONL resume reliability**.
- Make **large-session deletes safer** for full-text search cleanup.
- Prevent **Ctrl+K command palette input** from reselecting text on every
    keystroke.

**Acknowledgements**

- Thanks to [Wes McKinney](https://github.com/wesm) for detailed resync
    progress, native Kimi Code record parsing, and the supported agents docs
    grid redesign.
- Thanks to [Matthew Jacobs](https://github.com/mjacobs) for the resume-focused
    session table and search operator-character fix.
- Thanks to [Rod Boev](https://github.com/rodboev) for native sidebar session
    links, incremental JSONL resume reliability, safer large-session full-text
    cleanup, and the Ctrl+K palette input fix.

______________________________________________________________________

## 0.34.1

<small>2026-06-21</small>

**New features**

- Add the **AgentsView documentation site**, including quickstart, commands,
    configuration, usage, stats, token usage, API, remote access, and PostgreSQL
    sync docs.
- Add **documentation build and deployment support**, including validation,
    asset hydration, screenshot handling, and Vercel deployment configuration.

**Improvements**

- Clarify **forwarded development access** instructions for public origins,
    tunnels, WSL2, Codespaces, Coder, and reverse proxy setups.
- Move **internal-only documentation** into an internal docs area so it stays
    available without publishing as user documentation.
- Add automated checks for **docs sources, built site output, redirects, and
    docs assets**.

**Bug fixes**

- Avoid scanning **protected home directories** during Aider session discovery.

______________________________________________________________________

## 0.34.0

<small>2026-06-20</small>

**New features**

- Add the **Activity** reporting dashboard. The new top-level page reports
    active time, idle time, peak concurrency, agent-minutes, cost, output
    tokens, projects, models, machine filters, automation filters, clickable
    concurrency buckets, session rows, project/model/agent breakdowns, and
    range-scoped Activity Insights. See [Activity](/docs/activity/).
- Add **session quality scoring and insight patterns**. Session intelligence now
    has a richer scoring basis for recurring quality patterns, and the Activity
    page can generate a daily or range activity insight for the currently
    resolved range.
- Add a **Top Skills** analytics panel that ranks skill-backed tool calls by
    call count, sessions, recency, agent mix, project mix, and weekly trend.
    Skill names come from explicit tool metadata and are inferred from
    `SKILL.md` reads for agents (such as Codex and Cursor) that do not record
    them. See [Top Skills](/docs/usage/#top-skills).
- Add new session sources: **OhMyPi**, **Reasonix**, **aider**, **Mistral
    Vibe**, **Visual Studio Copilot**, **Shelley**, **QwenPaw**, **MiMoCode**,
    **Claude Cowork** sessions from Claude Desktop local-agent mode, **Kilo**,
    **DeepSeek TUI**, and **gptme**. Each source has a matching environment
    variable and `config.toml` directory-array key. See
    [Session Discovery](/docs/configuration/#session-discovery).
- Add **background `serve` mode**. `agentsview serve --background` starts the
    web UI as a managed local service, writes logs to `~/.agentsview/serve.log`,
    and records enough runtime metadata for `agentsview serve status` and
    `agentsview serve stop` to inspect or stop the daemon later. See
    [CLI Reference](/docs/commands/#background-mode).
- Route `agentsview session` **read commands through PostgreSQL**. When
    `AGENTSVIEW_PG_URL` or `[pg].url` is configured, read-only session commands
    use the shared PostgreSQL store by default; pass `--pg` to require that path
    explicitly. Mutating commands continue to use the local archive.
- Target an **explicit session server** from the `agentsview session` CLI with
    `--server <url>`, authenticated by `AGENTSVIEW_SERVER_TOKEN` or
    `--server-token-file`; a discovered local daemon's token is never sent to an
    explicit URL. See [Session API](/docs/session-api/).
- Add **session list sorting** to CLI and HTTP surfaces with
    `agentsview session list --sort`, `--reverse`, `order_by`, `descending`, and
    per-key direction suffixes such as `messages:desc,started:asc`. See
    [Session API](/docs/session-api/#agentsview-session-list).
- Add `agentsview doctor sync`, a **sync diagnostics** report for checking
    database readability, data-version counts, agent roots, and recent
    sync-debug lines. See [CLI Reference](/docs/commands/#agentsview-doctor-sync).
- Add `agentsview parse-diff`, a parser QA report that re-parses source files
    from the current archive and reports differences from the stored SQLite rows
    without rewriting sessions. See
    [CLI Reference](/docs/commands/#agentsview-parse-diff).
- Surface **Copilot AI credits** in usage reporting when Copilot-family sessions
    have priced usage.
- Add **Copy source file path** to the session export menu when the active
    session has a backing source file.

**Improvements**

- Use one shared **range picker** and keep date ranges synchronized across the
    Analytics dashboard, Usage page, and Activity page.
- Improve **SQLite dashboard performance** by reducing heavy analytics refetches
    during sync, adding more deliberate freshness handling, improving large
    sidebar index loading, adding usage-query indexes, compressing API
    responses, and bounding WAL checkpoints.
- Batch **PostgreSQL push comparison reads** for faster sync.
- Preserve **source machine metadata** during PostgreSQL push instead of
    replacing it with the pushing machine.
- Persist **Codex and OpenCode working directories** so Git worktree mappings
    can classify more sessions by their real project root.
- Streamline the **Analytics and Usage refresh control**: a single refresh
    button paired with a relative "Updated…" timestamp, where a manual refresh
    also resets the automatic refresh timer.
- Show **agent-provided display names in the dashboard "Top sessions"** list
    instead of the first message, matching the session sidebar.
- Extract **token usage and cost from VS Code Copilot** sessions when their
    persisted request metadata includes `promptTokens`, `outputTokens`, and
    resolved model names. See
    [VS Code Copilot Token Metrics](/docs/token-usage/#vs-code-copilot-token-metrics).
- Improve **Antigravity** parsing: IDE role detection now recognizes newer step
    types, model-name extraction filters noisy prose and URLs, token extraction
    is more complete, and tool-call metadata is richer.
- Import **Codex renamed session titles** from `session_index.jsonl` and
    re-parse **Codex sessions when token counts arrive late**, so sidebar titles
    and usage rows catch up without a manual workaround.
- Promote **orphan subagent sessions** into sidebar roots instead of hiding them
    behind missing parents.
- Fill in **working directory metadata for Pi** sessions when the Pi transcript
    header provides it.
- Refresh frontend glyphs with **lucide icons**.
- Strengthen **selected session styling** in the sidebar so the active row
    remains visible across themes and agent colors.
- Improve **Activity refresh controls**, filter controls, selected sidebar rows,
    and read-only UI states.
- Advertise the WSL **`eth0` URL** when `agentsview serve --host 0.0.0.0` runs
    inside WSL and no explicit `--public-url` was supplied.
- Migrate frontend tooling to **Vite+** while preserving the existing Svelte app
    behavior.

**Bug fixes**

- Prevent **PostgreSQL push collisions** for same-ID sessions from different
    machines.
- Deduplicate **duplicate Claude sync sources** so the same transcript is not
    indexed from overlapping roots.
- Support the **Claude companion session layout**, including subagent parent
    inference from companion directories and externalized tool result content.
- Support the newer **`.kimi-code` session layout** and add **`.kimi_openclaw`**
    to OpenClaw's default discovery paths.
- Parse **OpenClaw and QClaw `toolCall`/`toolResult` blocks**, whose camelCase
    names the shared content extractor previously dropped, so tool calls and
    tool-only assistant turns no longer vanish from those transcripts.
- Render Cursor **`ApplyPatch` tool calls** as patch/diff content in the message
    viewer and markdown/export paths.
- Fix **nested fenced code block** parsing.
- Pin CSP resource origins to the configured **public origin**, fixing
    deployments behind a trusted public URL or proxy.
- Classify **single-turn automation from session transcripts**, not just the
    stored first-message preview, so automated review sessions are filtered
    correctly even when their preview is a generated title.
- Base **skill analytics** on message timestamps.
- Route **command palette session picks** correctly from non-session pages.
- Skip **local-only frontend calls in read-only mode**, including
    PostgreSQL-backed `pg serve` deployments.
- Tolerate **NULL message timestamps** in velocity analytics.
- Keep **usage chart date labels** within bounds.
- Show **hour-of-week heatmap** rows starting on Sunday.
- Use **`CREATE_NO_WINDOW`** for the Windows background daemon.
- Update **DOMPurify** for security.

**Acknowledgements**

- Thanks to [Wes McKinney](https://github.com/wesm) for the Activity dashboard,
    SQLite dashboard performance, sync diagnostics, explicit session-server
    targets, Claude companion session linking, Cursor `ApplyPatch` rendering,
    nested fence parsing, the WSL `eth0` URL, copy-source-path support, and
    assorted CLI and frontend fixes.
- Thanks to [Nitin Gupta](https://github.com/g-nitin) for background `serve`
    mode.
- Thanks to [Luiz Ferraz](https://github.com/Fryuni) for OhMyPi support.
- Thanks to [Frank Zhu](https://github.com/gkld) for QwenPaw support.
- Thanks to [Rod Boev](https://github.com/rodboev) for Reasonix support, Codex
    renamed titles, PostgreSQL source-machine preservation, PostgreSQL push
    batching, Copilot AI credits, orphan subagent promotion, and MiMoCode
    support.
- Thanks to [SyedaAnshrahGillani](https://github.com/SyedaAnshrahGillani) for
    Antigravity role and model extraction improvements.
- Thanks to [Justin Cauchon](https://github.com/Cauchon) for Claude Cowork
    indexing.
- Thanks to [stephan379](https://github.com/stephan379) for VS Code Copilot
    token and cost extraction.
- Thanks to [Matthew Jacobs](https://github.com/mjacobs) for `parse-diff`
    reporting, Shelley support, session sorting, the NULL timestamp velocity
    fix, OpenClaw/QClaw tool-call parsing, and parser registry coverage.
- Thanks to [matt wilkie](https://github.com/maphew) for Kilo support.
- Thanks to [yuna](https://github.com/yunasora) for DeepSeek TUI support.
- Thanks to [Matt Van Horn](https://github.com/mvanhorn) for PostgreSQL-backed
    CLI reads.
- Thanks to [潦草学者](https://github.com/liaocaoxuezhe) for Kimi `.kimi-code` and
    `.kimi_openclaw` support.
- Thanks to [Douglas Creager](https://github.com/dcreager) for Pi
    working-directory metadata and dashboard display names.
- Thanks to [Bob](https://github.com/TimeToBuildBob) for the gptme parser.
- Thanks to [Trần Quốc Việt](https://github.com/charlieviettq) for the Top
    Skills analytics panel and `SKILL.md` skill-name inference.
- Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for session
    quality scoring and insight patterns, the Vite+ migration, and the Codex
    late-token-count fix.
- Thanks to [vikram bhandoh](https://github.com/vikram) for Antigravity token
    extraction and richer tool-call metadata.
- Thanks to [Phillip Cloud](https://github.com/cpcloud) for synchronized date
    ranges, the shared range picker, lucide icon migration, transcript-based
    automation classification, refresh and filter polish, read-only UI fixes,
    and usage chart label fixes.
- Thanks to [liyi0x0](https://github.com/liyi0x0) for the Windows background
    daemon window fix.
- Thanks to [Jesse Vincent](https://github.com/obra) for duplicate Claude
    sync-source deduplication and unwatched-root polling improvements.
- Thanks to [Berend de Boer](https://github.com/berenddeboer) for Codex and
    OpenCode working-directory persistence.
- Thanks to [KBS](https://github.com/youdie006) for aider support.
- Thanks to [Amjad Saadeh](https://github.com/amjadsaadeh) for Mistral Vibe
    support.
- Thanks to [mtucker-virtra](https://github.com/mtucker-virtra) for Visual
    Studio Copilot support.

______________________________________________________________________

## 0.33.1

<small>2026-06-12</small>

**New features**

- Show **user-assigned Pi session names**. The Pi parser now extracts names
    assigned with Pi's `/name` command, so those sessions appear in the sidebar
    under their given name alongside other agent-provided session names.

**Bug fixes**

- Stop **double-counting forked Codex sessions**. `codex fork` copies the
    parent's rollout history — session metadata, turns, messages, and token
    counts — into the top of the new file, and the parser counted that replayed
    prefix as the fork's own activity, billing the shared history in both the
    parent and the fork; the replayed parent metadata could also overwrite the
    fork's session ID, storing the fork under the parent's identity. Forked
    sessions now skip the replayed history and keep their own identity.
- Render **tool call groups** reliably when message identifiers repeat. Sessions
    read through the [PostgreSQL backend](/docs/pg-sync/)'s `pg serve` leave
    message IDs unset (its messages table keys on session and ordinal), so a
    tool call group holding more than one message produced duplicate render keys
    and tore down the message panel. Groups now key messages by their ordinal,
    which is unique within a session on every backend.

**Acknowledgements**

- Thanks to [Douglas Creager](https://github.com/dcreager) for the Pi session
    name extraction.
- Thanks to [nyxst4ck](https://github.com/nyxst4ck) for the forked Codex session
    fix.
- Thanks to [Matthew Jacobs](https://github.com/mjacobs) for the tool call group
    rendering fix.

______________________________________________________________________

## 0.33.0

<small>2026-06-12</small>

**New features**

- Add **Command Code** session support. Sessions are discovered under
    `~/.commandcode/projects/` as one JSONL file per session, with an optional
    `.meta.json` sidecar for metadata; structured tool calls, tool results, and
    thinking blocks are parsed from the message content. Configure custom paths
    with `COMMANDCODE_PROJECTS_DIR` or `commandcode_project_dirs`. See
    [Session Discovery](/docs/configuration/#session-discovery).
- Add **Zed** AI assistant session support. AgentsView reads Zed's
    `threads/threads.db` SQLite database from the platform data directory
    (`~/Library/Application Support/Zed` on macOS, `~/.local/share/zed` on
    Linux, `~/AppData/Local/Zed` on Windows), extracting messages, model names,
    and per-request token usage, so Zed sessions also contribute to
    [usage and cost reports](/docs/token-usage/). Configure custom paths with
    `ZED_DIR` or `zed_dirs`.
- Allow publishing sessions as **secret GitHub gists**. The publish button in
    the session header is now a dropdown with **Publish public Gist** and
    **Publish secret Gist** entries, backed by an optional `secret` parameter on
    the publish endpoint. Note that secret gists are unlisted, not
    access-controlled — anyone with the URL can read them. The `p` shortcut
    still publishes publicly.
- Ship **native Windows ARM64 builds**: release archives now include a native
    `windows_arm64` binary (built with the aarch64 llvm-mingw toolchain, with
    full CGO/FTS5 support) and PyPI gains a `win_arm64` wheel. The PowerShell
    installer prefers the native build automatically. See
    [Quick Start](/docs/quickstart/#install).
- Add **configurable remote hosts** for
    [`agentsview sync`](/docs/commands/#agentsview-sync). Declare a fleet of
    machines as `[[remote_hosts]]` entries in `config.toml` (each with `host`
    and optional `user` / `port`) and a bare `agentsview sync` runs the local
    sync, then syncs every configured host over SSH in order. Failed hosts are
    reported and skipped rather than aborting the run; `sync --host X` continues
    to ignore the configured list.
- Show the **session cost** in the session header. Next to the token summary,
    the header now displays the estimated cost of the open session (`<$0.01`
    floor, two decimals up to $100, whole dollars above), computed from the same
    per-session usage endpoint that powers `agentsview session usage`. The badge
    is hidden when the session has no token data or its models have no pricing.
- Add **syntax highlighting** for fenced code blocks, powered by Shiki. Twelve
    common languages are bundled (JavaScript, TypeScript, Python, Bash, JSON,
    YAML, Markdown, HTML, CSS, Rust, Go, SQL); unlabeled or unknown languages
    render as plain text. Highlighting is skipped for blocks over 50 KB or 800
    lines to keep large sessions fast, and the highlighter loads lazily in
    code-split chunks so it costs nothing until the first code fence renders.
    See [Code Blocks](/docs/usage/#code-blocks).

**Improvements**

- Show **agent-provided session names** in the sidebar. Several agents record a
    session title (Claude Code's `/rename`, Claude.ai and ChatGPT conversation
    names, Forge, Hermes, Kiro, Piebald, Cortex Code, and Command Code's
    `.meta.json` titles); the session list now shows these titles instead of the
    first-message preview. Manual in-app renames always win and are never
    overwritten by agent-provided names. The release bumps the parser data
    version, so existing sessions backfill their names on the next resync.
- Leave **session labels** untruncated. Sidebar labels were hard-truncated at 50
    characters; the full label is now placed in the DOM and CSS ellipsis
    clipping adapts to the actual sidebar width instead of a fixed character
    count.
- Extract **Antigravity CLI token usage**. The parser now reads token counts
    from trajectory `gen_metadata` blobs and from sidecar `generatorMetadata`
    arrays, with precedence rules that prevent double-counting, so Antigravity
    CLI sessions contribute to the
    [Usage dashboard](/docs/token-usage/#usage-dashboard) and `agentsview usage`
    after the 0.33.0 resync.
- Prefer **agy-reader trajectory sidecars** when they are at least as complete
    as the raw Antigravity CLI source: for SQLite sessions the richer source
    wins by step count, and for encrypted `.pb` sessions the sidecar is used
    whenever present.
- Infer the **Antigravity CLI project** when `history.jsonl` rows lack a
    conversation ID, by matching the conversation's first user prompt against
    history entries — previously those sessions grouped under `unknown`.
- Discover **nested Claude workflow subagents**. Subagent transcripts written
    under nested `subagents/` paths (as produced by workflow orchestration) are
    now found by a recursive walk instead of a flat directory listing, so they
    appear in the [sub-agent tree](/docs/usage/#sub-agent-tree).
- Keep the app usable when the **PostgreSQL sync backend is degraded**. A 5xx
    from the backend no longer forces a full page reload (which could loop while
    the database was down) — the UI stays interactive with a compact status-bar
    warning, and recovers once a real data read succeeds. True network failures
    still use the reload-based recovery path.
- Improve **PostgreSQL and CockroachDB analytics performance**: usage-window
    queries push their filters down into the source tables, tool-call category
    aggregation moved from Go into SQL, and model-pricing writes are batched and
    skipped when unchanged. Aggregation semantics are unchanged across SQLite,
    PostgreSQL, and CockroachDB.
- Ship fallback pricing for **`claude-fable-5`** ($10 input,
    $50 output, $12.50 cache creation, $1 cache read per million tokens), so
    Fable 5 sessions are priced before the LiteLLM catalog catches up. See
    [Pricing Source](/docs/token-usage/#pricing-source).
- Fall back to the **system browser on Linux** when the desktop WebView cannot
    render. On GPU/driver/compositor combinations where WebKitGTK aborts with an
    EGL error and leaves a blank window, the desktop app now detects the dead
    WebView, opens the UI in your default browser, and explains what happened —
    the backend keeps running either way.
- Add **anonymous daemon telemetry**. The server now sends a daily liveness ping
    (version, commit, OS, architecture, and a random per-machine install ID — no
    session data, paths, hostnames, or prompts). Disable it with
    `AGENTSVIEW_TELEMETRY_ENABLED=0`. See
    [Privacy and Telemetry](/docs/configuration/#privacy-and-telemetry).

**Bug fixes**

- Include **non-Claude agents** in the peak context token distribution. The
    stats bucketing was gated to Claude sessions even though other parsers
    (Hermes, Kimi, Forge, Zed) record peak context tokens; the gate now keys on
    whether the data exists.
- Create the PostgreSQL **content trigram index** with `fastupdate = off`. With
    the GIN default, continuous ingest buffered inserts into a pending list that
    only VACUUM merges, bloating the index by orders of magnitude on large
    archives. New indexes are created with `fastupdate = off` and existing ones
    are altered on startup; run `REINDEX INDEX idx_messages_content_trgm;` once
    to reclaim space already consumed.
- Fix the **Windows PowerShell 5.x installer**, which aborted with "maximum
    redirection count exceeded" while resolving the latest release; the
    installer now follows the redirect with a HEAD request that works on both
    PowerShell 5.x and 7+. On Windows ARM64 it also probes for the native
    `arm64` asset and falls back to `amd64` under emulation only when no native
    build exists.

**Acknowledgements**

- Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for the
    secret gist publishing, nested workflow subagent discovery, untruncated
    session labels, and daemon telemetry.
- Thanks to [Matthew Jacobs](https://github.com/mjacobs) for the Antigravity CLI
    sidecar token usage, trajectory-sidecar preference, project inference, and
    parser fuzz hardening.
- Thanks to [vikram bhandoh](https://github.com/vikram) for Antigravity CLI
    token usage extraction.
- Thanks to [Aaron Florey](https://github.com/aaronflorey) for Command Code
    session support.
- Thanks to [ArBing Xie](https://github.com/arbing) for Zed session support.
- Thanks to [Josix](https://github.com/josix) for Shiki syntax highlighting.
- Thanks to [chrislee3408](https://github.com/chrislee3408) for the session cost
    display in the session header.
- Thanks to [Gordon Woodhull](https://github.com/gordonwoodhull) for
    agent-provided session names in the sidebar.
- Thanks to [Phillip Cloud](https://github.com/cpcloud) for degraded-backend
    resilience and the CockroachDB analytics performance work.
- Thanks to [Martin Wimpress](https://github.com/flexiondotorg) for the trigram
    index fix.
- Thanks to [matt wilkie](https://github.com/maphew) for the Linux
    system-browser fallback.
- Thanks to [nyxst4ck](https://github.com/nyxst4ck) for the peak context token
    distribution fix.

______________________________________________________________________

## 0.32.1

<small>2026-06-05</small>

**New features**

- Show the **full content of tool calls** in the message viewer. Long tool
    parameters — Bash commands and heredocs, large `Write` payloads — were
    truncated at 200 characters with no way to reach the rest, even though the
    complete text was already stored. The collapsed
    [tool block](/docs/usage/#tool-blocks) now previews the first 20 lines with
    a *Show more* / *Show less* toggle, Bash calls render their `description`
    and `command` fields in full, content is capped at 200 lines to keep the DOM
    light, and a search match inside a collapsed block expands it automatically.

**Improvements**

- Skip **`/usage` probe sessions** from session lists and usage reporting.
    Content-free probes whose only real turn is the `/usage` command — such as
    CodexBar's ClaudeProbe, which runs `claude /usage` to read usage stats — are
    now dropped during parsing, while sessions that also contain a genuine
    prompt are kept.
- Recognize **Codex code-review sessions** as
    [automated activity](/docs/configuration/#automated-session-detection).
    Codex re-emits the initial prompt verbatim when it continues a task across
    turns, which pushed the user-message count past the single-turn gate and
    left review sessions (`"You are a code reviewer."` and
    `"You are a security code reviewer."`) unflagged. The parser now drops a
    verbatim replay of the first prompt until a distinct user turn appears, so
    these sessions classify as automated and stay out of session lists and
    analytics by default. Both this and the `/usage` skip ship with a
    `dataVersion` bump, so existing archives correct themselves on the next
    resync.

**Bug fixes**

- Resolve **dotted model names** to the dashed pricing-catalog keys so usage
    costs compute correctly. Some agents report model ids with dots (such as
    OpenCode's `claude-opus-4.7`) while the LiteLLM table keys them by the
    dashed API string (`claude-opus-4-7`), so
    [`agentsview usage daily`](/docs/token-usage/#agentsview-usage-daily) priced
    those sessions at `$0.00`. Every cost lookup now falls back to the
    dot-to-dash form.
- Speed up **sync project resolution** by avoiding unnecessary `git`
    subprocesses. Resolving a session's project now prefers a cheap filesystem
    `.git` walk for normal repos and linked worktrees instead of shelling out to
    `git` per session, keeping the previous git-based lookup as a fallback for
    rare live-repo layouts. On a ~35.7k-session archive this brings cold-sync
    time back from about 4m31s to about 1m14s.

**Acknowledgements**

- Thanks to [Nat Torkington](https://github.com/njt) for showing the full
    content of tool calls with a show-more toggle.
- Thanks to [Daniel Grenner](https://github.com/dgrenner) for resolving dotted
    model names to dashed pricing keys.

______________________________________________________________________

## 0.32.0

<small>2026-06-03</small>

**New features**

- Add support for newer **Antigravity CLI SQLite sessions** stored as
    `~/.gemini/antigravity-cli/conversations/<uuid>.db`. AgentsView discovers
    the SQLite files directly, prefers them over same-ID encrypted `.pb` files,
    parses the trajectory steps through the shared Antigravity SQLite/protobuf
    path, and includes `.db-wal` / `.db-shm` metadata in change detection so
    live updates resync reliably. The existing encrypted `.pb`, `agy-reader`
    sidecar, and plaintext summary flows remain in place for older Antigravity
    CLI sessions. See [Session Discovery](/docs/configuration/#session-discovery).
- Add **Copilot CLI token usage tracking**. The parser now reads assistant
    output tokens from `assistant.message` events and model-level input, output,
    cache-read, cache-write, and reasoning totals from `session.shutdown`
    `modelMetrics`. Claude model IDs reported with dotted versions are
    normalized to the pricing-catalog form, so Copilot CLI rows now contribute
    to the [Usage dashboard](/docs/token-usage/#usage-dashboard),
    `agentsview usage`, and per-session usage reports after the 0.32.0 resync.
- Add `GET /api/v1/sessions/{id}/usage`, a per-session usage REST endpoint that
    returns the same stable JSON fields as
    [`agentsview session usage --format json`](/docs/session-api/#agentsview-session-usage),
    including cost status, model lists, and unpriced models. The endpoint
    works under both local SQLite-backed `agentsview serve` and read-only
    [`agentsview pg serve`](/docs/pg-sync/#agentsview-pg-serve).
- Add an automatic PostgreSQL push daemon. Run `agentsview pg push --watch` for
    a foreground watcher that performs an initial catch-up push, coalesces file
    changes with `--debounce`, pushes at a periodic `--interval` floor, and
    reconnects after transient PostgreSQL failures. The new
    `agentsview pg service` command installs and manages that watcher as a
    per-user launchd service on macOS or `systemd --user` service on Linux. See
    [PostgreSQL Sync](/docs/pg-sync/#automatic-push-watcher).
- Ship fallback pricing for `claude-opus-4-7` at the current Opus 4.6 / 4.8 tier
    (`$5` input, `$25` output, `$6.25` cache creation, `$0.50` cache read per
    million tokens), so offline reports and fresh installs no longer leave Opus
    4.7 rows unpriced before the LiteLLM catalog is available locally.

**Improvements**

- Replace the custom daemon state-file and PID-lock code with the shared
    `go.kenn.io/kit` daemon runtime. CLI commands now use kit runtime records
    and start locks for daemon discovery, and the server exposes a shared
    `/api/ping` liveness endpoint.
- Switch git repository discovery and author lookup paths onto `go.kenn.io/kit`
    helpers, thread caller contexts through git outcome collection, and pin the
    Go toolchain consistently in source and Docker builds.
- Improve the PostgreSQL push/watch path so the watcher uses the same `[pg]`
    config, project filters, classifier wiring, and result-content blocking
    rules as one-shot `pg push` and normal `serve`.
- Replace custom frontend UI glyphs with shared lucide Svelte icons for more
    consistent controls, with focused icon export tests to guard the mappings.
- Improve forwarded-host rejection handling. When AgentsView is reached through
    SSH port forwarding, a reverse proxy, or a remote dev environment with an
    untrusted `Host`, the server now returns a descriptive `403` body and logs a
    breadcrumb; the frontend Settings load surfaces the same actionable
    `--public-url` hint instead of a generic forbidden error. See
    [Remote Access](/docs/remote-access/#forwarded-dev-environments).
- Update `agy-reader` install documentation to the current module root command:
    `go install github.com/mjacobs/agy-reader@latest`.

**Bug fixes**

- Stop benign `tar` warnings from aborting SSH remote sync. The local extractor
    now uses Go's `archive/tar`, skips only known self-referential hardlinks,
    and still fails on malformed, truncated, or path-escaping archives. Remote
    `tar` non-zero exits are tolerated only when every stderr line matches known
    "file changed/removed while reading" warnings.
- Rename the private frontend npm package from the old working name to
    `agentsview-frontend`, matching the current project identity and avoiding
    package-name conflicts.

**Acknowledgements**

- Thanks to [Matthew Jacobs](https://github.com/mjacobs) for self-explaining
    forwarded-host 403 responses, Antigravity CLI SQLite session support, and
    updated `agy-reader` install guidance.
- Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for the
    lucide icon migration, shared kit daemon runtime, kit git-helper migration,
    and Go toolchain pinning.
- Thanks to [Max Feinberg](https://github.com/mxfeinberg) for the PostgreSQL
    push watcher and macOS/Linux service management.
- Thanks to [Michael Chapman](https://github.com/MCBoarder289) for Copilot CLI
    token usage tracking.
- Thanks to [Phillip Cloud](https://github.com/cpcloud) for the per-session
    usage REST endpoint.
- Thanks to [Charley Wu](https://github.com/akunzai) for catching the broken
    `agy-reader` install command path.

______________________________________________________________________

## 0.31.1

<small>2026-05-28</small>

**Bug fixes**

- Add fallback pricing for **Claude Opus 4.8** so cost estimates stay accurate
    before the model reaches the LiteLLM catalog. Opus 4.8 launched at the same
    rates as Opus 4.6 / 4.7 ($5 input / $25 output per million tokens,
    $6.25 / $0.50 cache create / read), but with no catalog entry yet the
    exact-match cost lookup priced its messages at $0 in `agentsview usage`.
    AgentsView now seeds a `claude-opus-4-8` fallback row at the current Opus
    tier; the background LiteLLM refresh takes over automatically once the
    upstream catalog adds the model.

______________________________________________________________________

## 0.31.0

<small>2026-05-28</small>

**New features**

- Parse **decrypted Antigravity CLI trajectory sidecars** for richer Antigravity
    session imports. When a `<uuid>.trajectory.json` file sits next to the
    existing AES-encrypted `<uuid>.pb` transcript (under
    `~/.gemini/antigravity-cli/conversations/` or `implicit/`), AgentsView uses
    it as the source of truth for messages, tool calls, and tool results,
    falling back to the `history.jsonl` + `brain/` artifact path when no sidecar
    is present. The sidecars are produced out-of-process by
    [agy-reader](https://github.com/mjacobs/agy-reader), which performs the
    decryption and writes plain JSON — so this path needs no `ANTIGRAVITY_KEY`.
    AgentsView treats the sidecar as untrusted input: unknown step types are
    skipped and reads are size-capped. The in-process `ANTIGRAVITY_KEY` decrypt
    path is preserved as a fallback. See
    [Session Discovery](/docs/configuration/#session-discovery).
- Expand **[secret scanning](/docs/session-api/#secret-scanning)** with six more
    well-anchored vendor rules: OpenAI (`sk-proj-`, `sk-svcacct-`, `sk-admin-`),
    GitLab personal access tokens (`glpat-…`), npm tokens (`npm_…`), PyPI API
    tokens (`pypi-…` macaroons), Hugging Face tokens (`hf_…`), and SendGrid keys
    (`SG.…`). The CLI summary now splits counts into definite vs. candidate
    findings — `N findings (X definite, Y candidate)` — and points you at
    [`agentsview secrets list --confidence all`](/docs/commands/#agentsview-secrets)
    when candidate-tier matches exist. JSON consumers get the new count fields
    automatically.

**Improvements**

- Give the right-column [Session Vital Signs](/docs/usage/#session-vital-signs)
    panel a sticky **Analysis** title bar with an explicit close button, and
    make the header toggle read *Show / Hide session analysis* based on the
    panel's current state.
- Add hover and title hints plus accessible labels across the compact title bar,
    session breadcrumb, sidebar group headers, and modal controls, improving the
    experience for assistive-technology users.
- Document the project's current security posture — threat model, trust
    boundaries, outbound channels, data-at-rest sensitivity, and open questions
    — in a new
    [`SECURITY.md`](https://github.com/kenn-io/agentsview/blob/main/SECURITY.md).
- Update frontend dependencies and the Docker / CI GitHub Actions.

**Bug fixes**

- Treat only `401 Unauthorized` from a settings load as a token-auth challenge.
    A `403 Forbidden` response now surfaces as a settings error instead of
    triggering a misleading auth-token prompt.
- Use the GitHub release **redirect endpoint** in the installers and the
    in-binary updater (`install.sh`, `install.ps1`, and `agentsview update`),
    reading the `releases/latest` 302 target instead of calling
    `api.github.com`. Users behind shared NAT, VPN, or CGNAT no longer exhaust
    the unauthenticated API's 60-request hourly quota during install or update.

**Acknowledgements**

- Thanks to [Matthew Jacobs](https://github.com/mjacobs) for the SECURITY.md
    describing the project security posture and parsing decrypted Antigravity
    CLI trajectory sidecars.
- Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for header
    accessibility hints and labels.

______________________________________________________________________

## 0.30.1

<small>2026-05-25</small>

**Bug fixes**

- Refresh pricing from LiteLLM when
    [`agentsview session usage`](/docs/session-api/#agentsview-session-usage)
    hits an unpriced model. The command previously reported
    `Cost: n/a (unpriced: <model>)` for a newly released model even when LiteLLM
    already had the rate — running `agentsview serve` once was enough to fix it,
    because the server's background refresh populated the catalog, while the CLI
    path only seeded the embedded fallback. The CLI now triggers a one-shot
    LiteLLM fetch when it encounters an unpriced model and no daemon is running,
    then re-queries. A one-hour cooldown keeps repeated invocations — or
    persistent fetch failures when offline — from pinging LiteLLM on every call.

______________________________________________________________________

## 0.30.0

<small>2026-05-24</small>

**New features**

- Add full **session content search** across stored transcripts — substring, RE2
    regex, or FTS5 tokenized modes — over message bodies, tool inputs, and tool
    result content. Exposed as `agentsview session search <pattern>` with the
    standard session filters (`--project`, `--agent`, `--date-from`, etc.) plus
    `--regex`, `--fts`, and `--in messages,tool_input,tool_result`, and over
    HTTP at `GET /api/v1/search/content`. Snippets are returned with ~60
    characters of context on each side, snapped to rune boundaries, and any
    value that matches a secret-scanner rule is masked unless the caller passes
    `--reveal` from localhost.
- Add **secret scanning** for session content. A new `internal/secrets` rule
    pack flags definite vendor formats (AWS access keys, `sk-ant-…`, `ghp_…`,
    `github_pat_…`, `xoxb/xoxa/xoxp/xoxr/xoxs`, Stripe `sk_live_…` /
    `rk_live_…`, Google `AIza…` keys, PEM private-key blocks) plus an opt-in
    candidate tier (basic-auth URLs, JWTs, high-entropy assignments). Definite
    findings are scored inline during sync; the new
    [`agentsview secrets`](/docs/commands/#agentsview-secrets) command group
    lists them (redacted by default) and re-scans the archive for the candidate
    tier on demand. Sessions carry a `secret_leak_count` summary that surfaces
    in [`session get`](/docs/session-api/#agentsview-session-get) and a new
    [`session list --has-secret`](/docs/session-api/#agentsview-session-list)
    filter; the same shape is mirrored in PostgreSQL sync.
- Add
    [`agentsview session usage <id>`](/docs/session-api/#agentsview-session-usage),
    a per-session token-and-cost report. Prints output and peak-context totals
    plus a `~$X.XX` model-pricing estimate, with `--format json` for scripting.
    Reuses the same LiteLLM pricing table and `custom_model_pricing` overrides
    as `agentsview usage daily`, and runs an on-demand sync for the target
    session when no daemon is running. Replaces the older `token-use`
    subcommand, which remains as a deprecated alias.
- Add support for **Google Antigravity** IDE and CLI sessions
    ([Antigravity](https://antigravity.google), Google's agentic IDE). The IDE
    parser opens per-session SQLite databases under
    `~/.gemini/antigravity/conversations/` and decodes the protobuf step
    payloads; the CLI parser reads `~/.gemini/antigravity-cli/` and surfaces the
    plaintext `brain/` artifacts and `history.jsonl`. Setting `ANTIGRAVITY_KEY`
    to the base64-encoded AES key additionally decrypts the `.pb` transcripts,
    mirroring the strategy used by the upstream
    [`antigravity_decryptor`](https://github.com/arashz/antigravity_decryptor)
    Python tool. Override the directories with `ANTIGRAVITY_DIR` /
    `antigravity_dirs` and `ANTIGRAVITY_CLI_DIR` / `antigravity_cli_dirs`.
- Add support for **[Qwen Code](https://github.com/QwenLM/qwen-code)**
    (`~/.qwen/projects/`, override with `QWEN_PROJECTS_DIR` or
    `qwen_project_dirs`), **QClaw** (`~/.qclaw/assets/static/agents/`, override
    with `QCLAW_DIR` or `qclaw_dirs`), and **WorkBuddy**
    (`~/.workbuddy/projects/`, override with `WORKBUDDY_PROJECTS_DIR` or
    `workbuddy_project_dirs`). WorkBuddy includes inline subagent linking via
    `<sessionId>:subagent:<subagentId>` IDs.
- Add support for the **current Kiro CLI SQLite store** at
    `~/.local/share/kiro-cli/data.sqlite3`. The Kiro CLI parser now reads both
    the legacy `~/.kiro/sessions/cli/` JSONL layout and the SQLite
    `conversations_v2` table; when the same conversation exists in both, the
    SQLite record wins.
- Add **PostgreSQL curation metadata** to `pg push`. Starred sessions and pinned
    messages now sync to two new tables (`starred_sessions`, `pinned_messages`)
    so curation state is shared across machines through the same push. Pinned
    messages are reconciled by `source_uuid`, so pins survive message-ordinal
    shifts after a re-parse.
- Add
    [configurable insight agent binaries](/docs/recall/#configuring-agent-binaries).
    Set `[agent.<name>] binary = "..."` in `~/.agentsview/config.toml` to
    point each insight-generation agent (Claude, Codex, Copilot, Gemini, Kiro)
    at a specific executable. When unset, AgentsView falls through to the
    default `PATH` lookup.

**Improvements**

- Add a [follow latest message toggle](/docs/usage/#follow-latest-message) to
    the session header. While active, the message list auto-scrolls to the
    newest message as updates stream in; clicking a specific message or
    scrolling up cancels the follow. The preference is persisted in
    localStorage.
- Honor the
    [Normal and Focused transcript modes](/docs/usage/#focused-transcript-mode)
    in the standalone HTML export. The exported file now ships with a Normal /
    Focused radio toggle in the document header, so a recipient who only wants
    the user-and-final view can flip into Focused mode without re-running the
    export.
- Add **copy buttons to code blocks** in session messages, matching the
    per-message copy action. The button appears on hover/focus over the code
    block and copies the raw code (no fences).
- Import richer **Hermes** state-database metadata — parent-continuation chains,
    titles, per-message token usage, and inline cost — and classify Hermes
    compaction handoffs as compact-boundary system messages. Hermes now
    contributes to `agentsview usage` totals.
- Normalize **Gemini** per-message token usage into the same `input_tokens` /
    `output_tokens` / `cache_creation_input_tokens` / `cache_read_input_tokens`
    shape used by Claude and Codex, with Gemini thoughts counted toward output
    tokens and cached prefix toward cache reads. Gemini sessions now produce
    real cost rows in `agentsview usage` instead of showing up only in the
    models-used list.
- Note Homebrew Cask in the README install section:
    `brew install --cask agentsview` is the recommended desktop-app install on
    macOS.
- Rename the upstream repository to
    [`github.com/kenn-io/agentsview`](https://github.com/kenn-io/agentsview),
    publish the container image at `ghcr.io/kenn-io/agentsview`, and adopt the
    `go.kenn.io/agentsview` vanity Go module path. All references in the docs
    site have been updated to match.

**Bug fixes**

- Load the sidebar from a new skinny session-index endpoint so large refreshes
    no longer trip a render storm against the full session payload — the index
    returns lightweight rows and the visible rows hydrate on demand.
- Widen the server's CSP `connect-src` to allow `http:`, `https:`, `ws:`, and
    `wss:` origins so the desktop app's **Connect to Remote Server** action can
    reach external AgentsView instances. Other CSP directives stay pinned to
    `'self'`.
- Skip slash-command first messages (`/login`, `/plan`, `/clear`, …) when
    computing the sidebar preview text, instead of the previous allowlist that
    only covered `/clear` and `/effort`. The slash-prefix heuristic matches any
    `/<word>` followed by end-of-string or whitespace, so absolute file paths in
    user messages still surface normally.
- Fix a Windows desktop sidecar lock during in-place updates — the bundled Go
    server is now stopped only immediately before the Tauri updater swaps the
    binary, so the download phase no longer races against the running
    `agentsview.exe`.
- Harden temporary-directory cleanup in tests against open SQLite handles on
    Windows by forcing a GC and retrying `RemoveAll` with exponential backoff.
    CI-only change.

**Acknowledgements**

- Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for fixing a
    Windows desktop update sidecar lock, supporting configured insight agent
    binaries, importing Hermes state-database metadata and usage, the copy
    action on session code blocks, and the go.kenn.io vanity module path.
- Thanks to [Trent Nelson](https://github.com/tpn) for clarifying insight
    generation in read-only mode and Normal/Focused transcript modes in HTML
    exports.
- Thanks to [Matej Sychra](https://github.com/suculent) for Qwen Code agent
    support.
- Thanks to [Muescha](https://github.com/muescha) for the Homebrew Cask install
    note in the README.
- Thanks to [Bob N](https://github.com/danxtshake) for reading the current Kiro
    CLI SQLite session store.
- Thanks to [Christopher Swingley](https://github.com/cswingle) for skipping any
    slash command when computing the session preview.
- Thanks to [Evgenii Terekhov](https://github.com/nergal-perm) for normalizing
    Gemini token usage for cost tracking.
- Thanks to [Matthew Jacobs](https://github.com/mjacobs) for supporting Google
    Antigravity IDE and CLI sessions.
- Thanks to [ArBing Xie](https://github.com/arbing) for QClaw agent support and
    WorkBuddy agent support.
- Thanks to [lisiyuan656](https://github.com/lisiyuan656) for PostgreSQL
    curation metadata sync.

______________________________________________________________________

## 0.29.0

<small>2026-05-10</small>

**New features**

- Add session support for [Piebald](https://piebald.ai), a database-backed
    coding agent. AgentsView discovers Piebald's `app.db` SQLite file under
    `~/.local/share/piebald/` (override with `PIEBALD_DIR` or `piebald_dirs`),
    opens it read-only, and parses each chat on demand into the standard
    user/assistant/tool model. Reasoning parts are surfaced as
    `[Thinking]…[/Thinking]` blocks, tool calls are mapped onto AgentsView's
    taxonomy, and Piebald's `sub_agent_chat_id` links parent tool calls to the
    spawned child chat so subagent expansion works inline. Per-chat incremental
    sync only re-parses rows whose `updated_at` changed.
- Add user-configurable
    [worktree project mappings](/docs/configuration/#worktree-project-mappings).
    AgentsView normally infers a session's project from its `cwd`, which doesn't
    recognize custom worktree layouts like
    `~/code/{project}.worktrees/feat/<branch>/` — those sessions end up grouped
    under the branch name instead of the parent repo. The new **Worktree Project
    Mappings** section in Settings lets you register a path-prefix → project
    mapping per machine, applied to new sessions as they sync and, via an
    **Apply** button, retroactively to already-imported sessions. Mappings live
    in a `worktree_project_mappings` SQLite table scoped to the host machine, so
    mappings created on one machine never leak into another's view of synced
    sessions.

**Improvements**

- Add Piebald to the
    [supported-agents reference table](/docs/configuration/#session-discovery)
    in the README and to the docs.
- Fix sync progress accounting for database-backed agents (Piebald, OpenCode,
    Warp, Forge): the terminal `PhaseDone` callback was overwriting the
    cumulative `MessagesIndexed` count with the file-only total, so the
    post-sync log line under-reported indexed messages.
- Validate Piebald fork session IDs (`piebald:<chat>-<row>`). Stale or typoed
    fork IDs that resolved to a real base chat but not a real fork row
    previously returned mtimes and succeeded silently; they now require an exact
    `Session.ID` match in the parsed results.
- Drop the hard-coded agent list from `agentsview --help`. The list went stale
    every time a new agent was added; the README's supported-agents table and
    the per-agent env vars below it stay authoritative.
- Update GitHub Actions, Go, and frontend dependencies.

**Bug fixes**

- Discover and import Codex sessions from `~/.codex/archived_sessions/` in
    addition to `~/.codex/sessions/`, supporting both the dated live-session
    layout and the flat archived layout. Sessions are deduplicated by canonical
    session ID, with live paths preferred when a session exists in both
    locations.
- Link Claude `Task` and `Agent` tool calls to their child subagent sessions
    when result-side `toolUseResult.agentId` is the only signal available
    (queue/progress mapping absent). The parser also preserves sibling subagent
    tool calls when Claude emits additive same-`message.id` assistant chunks, so
    parallel subagents under one parent message all link inline. Existing Claude
    archives need a full resync to pick up the populated `subagent_session_id`
    on historical rows.

**Acknowledgements**

- Thanks to [Matthew Jacobs](https://github.com/mjacobs) for documenting Forge
    in the supported-agents table.
- Thanks to [Kevin Roberts](https://github.com/basekevin) for adding Piebald
    support.
- Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for
    importing archived Codex sessions and adding configurable worktree project
    mappings.

______________________________________________________________________

## 0.28.0

<small>2026-05-06</small>

**New features**

- Add session support for [Forge](https://forgecode.dev), a database-backed
    coding agent. AgentsView discovers `.forge.db` SQLite files under `~/.forge`
    (override with `FORGE_DIR` or `forge_dirs`), opens them read-only, and
    parses each conversation on demand into the standard user/assistant/tool
    model. Reasoning traces are surfaced as `[Thinking]…[/Thinking]` blocks, and
    Forge's nine agent-specific tool names (`fs_search`, `patch`, `multi_patch`,
    `undo`, `remove`, `fetch`, `todo_write`, `todo_read`, `parallel`) are mapped
    onto AgentsView's taxonomy. Per-conversation incremental sync only re-parses
    rows whose `updated_at` changed.

**Improvements**

- Preview common tool inputs in the collapsed
    [tool block](/docs/usage/#tool-blocks) header so the most meaningful field
    shows without expanding. `TodoWrite` surfaces the in-progress todo (or last
    todo) with a `→` prefix; `TaskCreate` shows the subject; `TaskUpdate` shows
    `#<id> · <status> · <subject>`; `Skill` shows the skill name; `ToolSearch`
    shows the first line of the query; and `Task`/`Agent`/subagent calls show
    the description (falling back to the prompt). These previews take precedence
    over the first line of `content`, which for these tools is a generic header
    that hides the useful information.
- Link Codex `spawn_agent` tool calls to the spawned subagent's session, so the
    inline subagent expander in the message viewer works the same way for Codex
    sessions as it already did for Claude `Task` calls.
- Make git outcome metrics opt-in for [`agentsview stats`](/docs/stats/).
    Outcome aggregation walks every session's working directory and shells out
    to `git`, which is slow on large repos and brittle when the cwd has moved or
    the repo is unavailable. Add `--include-git-outcomes` to opt into local
    commit, LOC, and files-changed totals, and `--include-github-outcomes` to
    additionally include GitHub PR counts via `gh` (this implies
    `--include-git-outcomes`). The `GHToken` is only resolved when GitHub
    outcomes are requested.

**Bug fixes**

- Link Codex App subagent spawn events to the corresponding child session. The
    Codex parser now consumes both `spawn_agent` outputs and
    `collab_agent_spawn_end.new_thread_id` events, recognizes `wait_agent` calls
    with `targets`, and accepts subagent notifications that identify children
    via `agent_path` alongside the legacy `agent_id`. Without this, related
    Codex App subagent sessions did not resolve in the transcript or in the
    sidebar's child list.

**Acknowledgements**

- Thanks to [Matthew Jacobs](https://github.com/mjacobs) for adding Forge agent
    support.
- Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for linking
    Codex spawn calls to subagent sessions and linking Codex app subagents.
- Thanks to [Mike Baik](https://github.com/wbaik) for linking Claude subagent
    tool calls.

______________________________________________________________________

## 0.27.0

<small>2026-05-04</small>

**New features**

- Publish official Docker images. The
    [`ghcr.io/kenn-io/agentsview`](https://github.com/kenn-io/agentsview/pkgs/container/agentsview)
    multi-arch image (linux/amd64, linux/arm64) is built on tagged releases
    and pushes to main, and the repo ships a `Dockerfile`,
    `docker-entrypoint.sh`, and a `docker-compose.prod.yaml` example. The same
    image runs both `agentsview serve` (default) and `agentsview pg serve` (set
    `PG_SERVE=1`). See the [Quick Start](/docs/quickstart/#docker) for usage.
- Add a [session status indicator](/docs/usage/#session-status-indicator) that
    classifies each session by recency and termination state and surfaces six
    visual states (working, waiting, idle, stale, unclean, quiet) on the sidebar
    dot and the dashboard's Top Sessions table. Backed by a new
    `termination_status` column on the `sessions` table populated by the Claude
    Code and Codex parsers from per-message stop reasons. Sessions can now be
    filtered by status from the [filter dropdown](/docs/usage/#session-filters)
    or via the new `?termination=` URL parameter.
- Use Copilot CLI's `workspace.yaml` `name` field as the session title when
    present, falling back to the first user message otherwise. Copilot itself
    writes a short generated or user-set name to that file, so sessions now show
    meaningful titles like *"Fix login authentication bug"* instead of the
    verbatim first prompt. Existing AgentsView display-name overrides still win.

**Improvements**

- Degrade large watch trees instead of failing server startup. When the
    recursive file watcher hits its 8192-directory budget or the OS
    inotify/file-descriptor limit (`EMFILE`/`ENOSPC`), the affected root falls
    back to the existing 15-minute periodic sync plus a new 2-minute poll loop,
    and the server logs which roots are watched vs. polled. The HTTP listener
    now binds before the watcher is registered, so users hitting these limits no
    longer see startup abort with `socket: too many open files`.
- Sessions, Usage, and the Analytics dashboard now share a single filter store:
    machine, agent, project, min user-message, and one-shot/automated toggles
    applied in the sidebar carry across to the Usage page header and the
    dashboard panels. The Usage page reuses the same `SessionFilterControl`
    widget with searchable agent and machine multi-selects (the sidebar's
    **Status** pills are sidebar- and dashboard-only).
- Fix the README `agentsview stats` reference (the README previously showed the
    non-existent `agentsview session stats` form).

**Bug fixes**

- Return `409 Conflict` when uploading a session that is already excluded by
    config or sitting in the trash, instead of silently dropping the upload.
- Allow compaction-boundary summary cards to expand in the message viewer. Long
    or multi-line summaries get a "Show full summary" toggle; short summaries
    stay inline.
- Read the `model` and `usage` fields from OpenClaw assistant turns so
    `agentsview usage daily --agent openclaw` reports actual cost and token
    totals instead of `$0.00`.
- Synthesize `Message.ID` from the message ordinal in
    [`pg serve`](/docs/pg-sync/) responses. PG's `messages` table has a
    composite primary key (`session_id`, `ordinal`) and no `id` column, which
    previously left every row with `id = 0` and broke Svelte's keyed `{#each}`
    rendering in the message viewer.

**Acknowledgements**

- Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for fixing
    session and usage filter behavior and tests covering Codex assistant
    blockquotes.
- Thanks to [Michael Chapman](https://github.com/MCBoarder289) for using the
    Copilot workspace.yaml name as the session title.
- Thanks to [zerone0x](https://github.com/zerone0x) for fixing the README stats
    command reference, allowing compaction-boundary summaries to expand, and
    returning 409 for excluded or trashed uploads.
- Thanks to [juno02139](https://github.com/juno02139) for extracting OpenClaw
    per-message token usage and model.
- Thanks to [Phillip Cloud](https://github.com/cpcloud) for adding session
    termination status detection and StatusDot UI.
- Thanks to [Aaron Florey](https://github.com/aaronflorey) for the Docker
    deployment workflow.

______________________________________________________________________

## 0.26.1

<small>2026-04-30</small>

**Improvements**

- Refresh the filter controls and active-filter displays on the Sessions, Usage,
    and Analytics views for clearer state and more consistent behavior across
    the three pages.
- Add launchd support for running the PostgreSQL helper service on macOS.
- Update frontend and Go dependencies.

**Bug fixes**

- Fix session filter behavior in the sidebar.
- Fix Usage page filter behavior and the selected-filter state.
- Keep timing API response arrays non-null.
- Disable the WebKit DMABUF renderer on Linux desktop builds to avoid rendering
    issues.

______________________________________________________________________

## 0.26.0

<small>2026-04-29</small>

**New features**

- Add a Trends page for ad-hoc term-frequency line charts
    over your session history. Plot up to 12 terms — each with optional
    pipe-separated variants like `cat|cats` — at day, week, or month
    granularity, and optionally normalize counts by message volume. Backed by
    both SQLite and PostgreSQL, so the page works under local `agentsview serve`
    and shared [`pg serve`](/docs/pg-sync/) deployments.
- Replace the right-column activity minimap with a richer
    [Session Vital Signs](/docs/usage/#session-vital-signs) panel covering total
    wall-clock, slowest call, per-category time spent, a per-category timeline,
    and a chronological calls list with parallel groups bracketed and sub-agents
    expandable inline. Each tool block in the conversation now also shows a
    duration badge, and each assistant message shows a per-turn summary line.
- Make the default date range on the Usage and Analytics dashboards *rolling* —
    pages left open across midnight roll the window forward at the next refresh
    tick, sync event, or manual refresh, instead of staying anchored to the day
    they loaded. Manual date edits or `?from=…&to=…` URL parameters pin the
    window; preset buttons (`7d`, `30d`, `90d`, `1y`) return to rolling mode.

**Improvements**

- Scale call duration bars in the Vital Signs Calls list relative to the longest
    call in scope rather than total session wall-clock, so call-vs-call
    comparison stays legible in long sessions.
- Lower the progressive-load threshold from 20,000 to 3,000 messages so large
    sessions render the message viewer faster — older pages lazy-load on scroll
    instead of all loading on session open.
- Reuse the shared `DateRangeSelector` component on the Usage page for
    consistent presets and behavior between Analytics and Usage.
- Faster full resync: batched SQLite writes with per-session savepoints,
    multi-row inserts for messages and tool calls, and a single FTS rebuild on
    the temp database before the atomic swap. On a 26.7k-session workload,
    full-resync wall-clock improved from about 1m17s to about 34s.
- Expand [Gemini ingestion](/docs/configuration/#session-discovery) to discover
    and parse the newer streamed `session-*.jsonl` format alongside the legacy
    `.json` Gemini session files.
- Render Claude Code `!cmd` bash shortcut wrappers (`<bash-input>`,
    `<bash-stdout>`, `<bash-stderr>`) as code blocks in message bodies and as
    inline `<code>` in sidebar previews and breadcrumbs, instead of leaking the
    literal pseudo-HTML into the UI.

**Bug fixes**

- Recognize managed worktree project paths — Middleman GitHub worktrees and
    Codex App's `~/.codex/worktrees/<id>/<repo>` layout — as the owning repo, so
    sessions land under the right project instead of the worktree id.
- Sync OpenCode SQLite sessions when `opencode.db` and the per-file `storage/`
    layout coexist in the same root. SQLite virtual paths are used as a fallback
    for source lookup and single-session sync in those hybrid roots.
- Surface Claude Code `queued_command` attachments — the user prompts submitted
    while a tool call is still running — as regular user messages in the
    transcript instead of dropping them. The embedded `dataVersion` bumps from
    19 to 20 so existing databases re-parse on next startup and recover any
    previously missed mid-flight messages.
- Run remote [SSH sync](/docs/commands/#agentsview-sync) commands through
    `sh -c` so command parsing is independent of the remote login shell and
    embedded single quotes are escaped safely.
- Atomically swap the binary during self-update by staging the new binary at
    `dstPath + ".new"` (with the executable bit already set) and renaming it
    into place, so concurrent `agentsview` invocations during an update no
    longer hit a partially written or non-executable file.

**Acknowledgements**

- Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for reusing
    the shared date-range selector on the Usage page and recognizing managed
    worktree project paths.
- Thanks to [Phillip Cloud](https://github.com/cpcloud) for the rolling default
    date range for the Usage and Analytics dashboards, gating the frontend with
    svelte-check and vitest, the session-duration UX, and rendering Claude Code
    bash shortcut wrappers as code blocks.
- Thanks to [Aaron Florey](https://github.com/aaronflorey) for syncing OpenCode
    SQLite sessions in hybrid roots and running remote SSH sync commands through
    a POSIX shell.
- Thanks to [Christopher Swingley](https://github.com/cswingle) for the Gemini
    JSONL import fix.

______________________________________________________________________

## 0.25.0

<small>2026-04-25</small>

**Improvements**

- Use `is_automated` consistently across [`agentsview stats`](/docs/stats/)
    totals, archetypes, distributions, and agent portfolio metrics, so the stats
    report uses the stored automation classification instead of mixing in older
    user-message-count heuristics.
- Rename the data directory environment variable to `AGENTSVIEW_DATA_DIR`. The
    legacy `AGENT_VIEWER_DATA_DIR` name is still accepted as a fallback when the
    canonical variable is unset.
- Build and test against Go 1.26. Source builds now require Go 1.26+ with CGO.

**Bug fixes**

- Filter synthetic Copilot skill messages from parsed conversations, so injected
    skill context no longer affects stored transcripts, first messages, or
    user-message counts.

**Acknowledgements**

- Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for NilAway
    lint checks and updating the build to Go 1.26 and fixing an arm64 desktop
    test flake.
- Thanks to [Tim O'Guin](https://github.com/timoguin) for filtering synthetic
    Copilot skill messages.

______________________________________________________________________

## 0.24.0

<small>2026-04-23</small>

**New features**

- Add OpenCode storage-backed session support. AgentsView now auto-detects when
    an OpenCode root uses the per-file `storage/` layout (`storage/session`,
    `storage/message`, `storage/part`) and parses the JSON files directly. The
    legacy `opencode.db` SQLite backend is still read transparently when that's
    what's present — see
    [Session Discovery](/docs/configuration/#session-discovery).
- Add [custom model pricing](/docs/token-usage/#custom-model-pricing) via
    `[custom_model_pricing.<model>]` tables in `~/.agentsview/config.toml`, for
    models not in the LiteLLM catalog or when you want to override the catalog's
    rates.
- Add configurable
    [automation patterns](/docs/configuration/#automated-session-detection) via
    `[automated] prefixes`, `substrings`, and `exact_matches` in
    `~/.agentsview/config.toml`, so single-turn sessions with first-message
    patterns unique to your own automation get filtered from session lists and
    analytics alongside the built-in roborev patterns.

**Improvements**

- Broaden built-in automated-session detection to cover Claude Code
    conversation-title generation, warmup pings, roborev review combiner
    prompts, and AgentsView's own changelog generator.
- Refresh the `is_automated` classification at startup, using a classifier hash
    that covers built-in patterns and configured `[automated]` patterns, so
    edits to automation rules and rows imported from other archives get
    re-labeled without a manual resync.
- Improve Claude first-message selection in the sidebar by skipping leading
    `/clear` and `/effort` command envelopes so the session preview shows the
    next real user message instead.

**Bug fixes**

- Narrow OpenCode's storage-mode file-watch root to the `storage/` subtree,
    reducing inotify pressure and spurious watch events on binaries, logs, and
    caches. SQLite mode continues to watch the `opencode.db` parent.
- Stop orphaned subagent/fork rows from surfacing as top-level groups in the
    sidebar when their parent session has been filtered or rotated off disk.
- Fix Codex parser handling so `codex exec` sessions interrupted mid-run (which
    emit a synthetic `<turn_aborted>` user message) are classified and counted
    correctly.

**Acknowledgements**

- Thanks to [Eran Sandler](https://github.com/erans) for adding OpenCode
    storage-backed session support.
- Thanks to [Antoine](https://github.com/anth2o) for custom model pricing via
    config.

______________________________________________________________________

## 0.23.5

<small>2026-04-20</small>

**Improvements**

- Coalesce rapid dashboard update events to cap refetch frequency and keep the
    UI smoother under heavy activity.

______________________________________________________________________

## 0.23.1

<small>2026-04-19</small>

**Bug fixes**

- Usage reporting excludes cached Codex tokens from `input_tokens`, making token
    totals more accurate.

______________________________________________________________________

## 0.23.0

<small>2026-04-19</small>

**New features**

- Add live dashboard refresh via Server-Sent Events so the Sessions and Usage
    views update without a full page reload when new sync data lands.
- Add [session intelligence](/docs/session-intelligence/) with health signals,
    outcome classification, score/grade badges, a per-session signal panel, and
    aggregated dashboard health analytics.
- Add the [`agentsview session`](/docs/session-api/) CLI as a programmatic
    surface for listing, inspecting, exporting, syncing, and watching session
    data.
- Add markdown export for sessions via `/api/v1/sessions/{id}/md`, including
    optional child-session depth controls.
- Add SSH remote sync to [`agentsview sync`](/docs/commands/#agentsview-sync) so
    a local archive can pull session data from a remote machine over SSH.
- Add PostgreSQL-backed usage reporting so the Usage dashboard and related
    endpoints work under [`agentsview pg serve`](/docs/pg-sync/).
- Add [`agentsview stats`](/docs/stats/), an experimental window-scoped reporter
    for session, git, and outcome activity across the local archive.

**Improvements**

- Require the explicit `serve` subcommand to start the server; plain
    `agentsview` now shows help.
- Show session names in the Usage page's Top Sessions by Cost table.
- Preserve active filters when switching between the Sessions and Usage tabs.
- Link the Usage page's `Project | Model | Agent` group-by selectors so the
    chart and attribution panel stay in sync.
- Make incremental parsing more reliable by validating files with inode and
    device tracking in addition to size and mtime.
- Rewrite the project README as a clearer user-facing guide.

**Bug fixes**

- Surface the underlying login-shell probe failure reason for arm64 desktop
    flake cases instead of hiding the root cause.
- Only self-heal the frontend events store on transient failures, avoiding
    permanent retry loops against unsupported event streams.
- Accept raw session IDs in `agentsview token-use` in addition to canonical
    stored IDs.
- Resolve ephemeral `serve` port handling correctly.
- Parse Claude Code CLI JSON array output correctly in insight generation.
- Recognize the `"helpful assistant"` prefix as an automated session.
- Skip git-root walking for foreign-OS working directories.

**Acknowledgements**

- Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for linking
    usage group-by selectors, migrating command tree to Cobra, adding markdown
    session export, resolving ephemeral serve port, showing session name in Top
    Sessions by Cost, and preserving filters when switching between the Sessions
    and Usage tabs.
- Thanks to [Jesse Robbins](https://github.com/jesserobbins) for correctly
    parsing Claude Code CLI JSON array output in insight generation.
- Thanks to [Trent Nelson](https://github.com/tpn) for PostgreSQL-backed usage
    reporting.
- Thanks to [Phillip Cloud](https://github.com/cpcloud) for live dashboard
    refresh via Server-Sent Events and self-healing the frontend events store
    only on transient failures.
- Thanks to [AO](https://github.com/andrewwowens) for inode/device tracking to
    validate incremental parses.

______________________________________________________________________

## 0.22.2

<small>2026-04-13</small>

**Bug fixes**

- Correct fallback pricing for Claude Opus 4.6 so usage cost estimates use the
    proper `$5` input and `$25` output rates.

______________________________________________________________________

## 0.22.1

<small>2026-04-13</small>

**Bug fixes**

- Keep Codex model detection consistent during incremental syncs so usage
    reporting stays accurate.

______________________________________________________________________

## 0.22.0

<small>2026-04-13</small>

**Improvements**

- Extend usage cost tracking to
    [OpenCode and Pi](/docs/token-usage/#agent-coverage) sessions alongside
    Claude Code and Codex. Their token counts now flow into the
    [Usage dashboard](/docs/token-usage/#usage-dashboard) and `agentsview usage`
    CLI reports.
- Refine the Usage dashboard summary cards and cost-over-time chart for clearer
    cost reporting.

**Bug fixes**

- Sync Codex `exec` sessions so execution activity appears reliably in
    AgentsView.
- Fix usage accounting so total cost data stays complete across supported
    providers.

______________________________________________________________________

## 0.21.0

<small>2026-04-13</small>

**New features**

- Add a [token usage dashboard](/docs/token-usage/#usage-dashboard) to the web
    UI for exploring cost and token totals across your agent sessions. The new
    `/usage` page shows summary cards, a cost-over-time chart, a cost
    attribution treemap with project/model/agent toggles, top sessions by cost,
    and a cache efficiency panel. Filter by project, agent, model, and date
    range — filter state is written back to the URL so views are shareable and
    bookmarkable.
- Add backing API endpoints for the usage dashboard so scripts and external
    tools can fetch the same summary, time series, and attribution data the UI
    uses.

**Bug fixes**

- Prevent some Claude usage records from being double-counted in cost and token
    totals.
- Correct Opus 4.6 pricing in usage cost calculations.

______________________________________________________________________

## 0.20.0

<small>2026-04-12</small>

**New features**

- Add [`agentsview usage daily`](/docs/token-usage/#agentsview-usage-daily) and
    [`agentsview usage statusline`](/docs/token-usage/#agentsview-usage-statusline)
    commands that report token usage and estimated cost by day or for the
    current day, scoped to Claude Code and Codex sessions. Pricing is pulled
    from the LiteLLM catalog with an embedded fallback for offline use. See
    [Token Usage & Costs](/docs/token-usage/) for the full reporting model and
    coverage details.
- Add [OpenHands CLI](/docs/configuration/#session-discovery) session support.
    Local OpenHands conversations under `~/.openhands/conversations` are
    discovered, synced, and rendered alongside other agents. A new shallow-watch
    mode is used for agents that store each conversation in its own
    subdirectory, so file watchers don't exhaust inotify limits.
- Add [Positron Assistant](/docs/configuration/#session-discovery) session
    support. Positron is a VS Code–based IDE; chat sessions under
    `workspaceStorage/*/chatSessions/` are parsed using the VSCode Copilot
    format. Built-in discovery covers macOS only in 0.20.0 — Linux and Windows
    users need to set `POSITRON_DIR` or `positron_dirs`.
- Filter pinned messages by the currently selected project. The
    [Pinned](/docs/usage/#pinned-messages) page only shows pins from the active
    project, the count badge reflects the filtered total, and a dedicated empty
    state is shown when the filter yields no results.

**Improvements**

- Drop the Intel macOS desktop builds regression. Release artifacts now include
    `.dmg` files for both Apple Silicon (`aarch64`) and Intel (`x86_64`) Macs, a
    Linux `arm64` AppImage for PR artifact coverage, plus the existing Linux
    `x86_64` AppImage and Windows `.exe`.
- Stop enumerating agent names in CLI help text so the `--agent` flag and
    one-line descriptions don't go stale every time a new agent lands.

**Bug fixes**

- Auto-recover the macOS desktop app when WKWebView's content process is killed
    during sleep/wake. A Rust-side focus probe detects a dead WebView and
    force-reloads it; a JavaScript `visibilitychange` handler pings the backend
    and reloads if unreachable.
- Honor `pi_dirs`, `cursor_project_dirs`, and `amp_dirs` from `config.toml`.
    These arrays were previously dropped by the loader because the registry
    entries for Pi, Cursor, and Amp were missing `ConfigKey`.
- Claude Code streaming messages were being recorded multiple times by the
    parser, inflating historical input-token totals by roughly 2×. The parser
    now deduplicates them. After upgrading, the first `agentsview usage`
    invocation triggers a full resync so historical totals are recomputed with
    the fix.
- Codex sessions now capture the per-request `token_count` events embedded in
    `event_msg` entries, so Codex messages populate token usage (and therefore
    show up in [`agentsview usage daily`](/docs/token-usage/)) where they
    previously reported zero.

**Acknowledgements**

- Thanks to [kinglau66](https://github.com/kinglau66) for fixing the stale
    synced-status label and showing the exact sync time on hover.
- Thanks to [Srujun Thanmay Gupta](https://github.com/srujun) for adding Hermes
    Agent session support.
- Thanks to [Mario Witte](https://github.com/mariow) for adding Warp agent
    support.
- Thanks to [nodivbyzero](https://github.com/nodivbyzero) for adding Positron
    Assistant session support.
- Thanks to [Michael Chapman](https://github.com/MCBoarder289) for filtering
    pinned messages by the selected project.
- Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for
    restoring the Intel macOS desktop build.
- Thanks to [Rajiv Shah](https://github.com/rajshah4) for adding OpenHands CLI
    session support and shallow watch mode.

______________________________________________________________________

## 0.19.0

<small>2026-04-08</small>

**New features**

- Add Warp agent session support, reading AI conversations from Warp's local
    SQLite database with tool call breakdowns and token usage.
- Add Hermes Agent session support across CLI, Discord, webhook, and cron
    platforms, with per-platform project grouping and skill prefix handling.
- Add Cortex Code session support for Snowflake's AI coding agent, parsing both
    embedded-history and split-file formats.
- Add Kiro CLI and Kiro IDE session support for Amazon's AI coding assistant,
    including unified diff rendering for edit actions.
- Add Cursor session history with resume (`cursor agent --resume`) and automatic
    workspace recovery via `--workspace`.
- Add the ability to resume Claude sessions in Claude Desktop via the session
    resume menu (macOS).

**Improvements**

- Add [project filtering](/docs/pg-sync/#project-filtering) to `pg push` with
    `--projects`, `--exclude-projects`, and `--all-projects` flags plus config
    file equivalents. A new
    [`agentsview projects`](/docs/commands/#agentsview-projects) command lists
    all projects with session counts.
- Add an opt-out for the update check via `disable_update_check` in config,
    `AGENTSVIEW_DISABLE_UPDATE_CHECK=1` environment variable, or
    `--no-update-check` CLI flag.

**Bug fixes**

- Fix the synced status label staying stale after a sync completes. The relative
    time now refreshes every 10 seconds, and hovering shows the exact sync
    timestamp.

**Acknowledgements**

- Thanks to [Jacob Struzik](https://github.com/jstruzik) for resuming Claude
    sessions in Claude Desktop.
- Thanks to [Christian Bush](https://github.com/cbb330) for Cursor session
    history with resume and workspace recovery.
- Thanks to [AO](https://github.com/andrewwowens) for adding Cortex Code session
    support.

______________________________________________________________________

## 0.18.0

<small>2026-04-02</small>

**New features**

- Import [Claude.ai and ChatGPT conversations](/docs/chat-import/) into
    AgentsView. Upload the zip file export from either service via the UI or CLI
    to bring your full conversation history — including ChatGPT images — into
    your local database alongside your agent coding sessions.
- Show token usage metrics across sessions, analytics views, and exports.
    Session breadcrumbs display peak context and output tokens, the analytics
    dashboard includes output token summary cards and heatmap metrics, and CSV
    exports include token totals.

**Improvements**

- Detect automated roborev sessions and filter them out of session lists,
    counts, and analytics by default. An "Include automated" toggle in the
    session filter dropdown opts back in.

**Bug fixes**

- Keep pinned messages pinned after a session resync. Previously, re-syncing a
    session's messages could silently remove all pins due to cascade deletes;
    pins are now preserved by matching on message ordinal.
- Reduce WebView memory usage when rendering message content by rekeying
    content-parser caches on message ID instead of full message text and
    lowering cache capacity.

**Acknowledgements**

- Thanks to [Trent Nelson](https://github.com/tpn) for token-usage metrics
    across sessions, analytics, and exports.
- Thanks to [Michael Chapman](https://github.com/MCBoarder289) for preserving
    pinned messages after a session resync.

______________________________________________________________________

## 0.17.1

<small>2026-03-29</small>

**Bug fixes**

- `pg serve` automatically applies pending PostgreSQL schema migrations on
    startup, reducing upgrade friction and startup failures.

**Acknowledgements**

- Thanks to [Thomas Maloney](https://github.com/tlmaloney) for auto-migrating
    the PostgreSQL schema on pg serve startup.

______________________________________________________________________

## 0.17.0

<small>2026-03-28</small>

**New features**

- Add a session activity minimap with click-to-navigate support for quickly
    jumping to activity hotspots within a session.
- Add a resizable session sidebar so you can drag the divider to adjust the
    layout to fit your workflow.
- Capture and display Codex subagent result events in session transcripts, with
    an expandable history of status updates per tool call.

**Improvements**

- Support Cursor's nested transcript directory layout for more reliable
    transcript discovery.

**Bug fixes**

- Restore Copilot as an insight-generation agent alongside Claude, Codex, and
    Gemini.
- Fix transcript strip pill spacing in WebKit browsers.

**Acknowledgements**

- Thanks to [Trent Nelson](https://github.com/tpn) for a resizable session
    sidebar and modeling Codex subagent result events.
- Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for fixing
    transcript-strip pill spacing in WebKit.
- Thanks to [Christian Bush](https://github.com/cbb330) for supporting Cursor's
    nested transcript directory layout.

______________________________________________________________________

## 0.16.2

<small>2026-03-25</small>

**Bug fixes**

- Detect Claude conversation forks across the full reply subtree so branched
    threads display correctly.

______________________________________________________________________

## 0.16.1

<small>2026-03-25</small>

**Bug fixes**

- Fix Linux container builds by disabling VCS stamping in the Go build.

**Acknowledgements**

- Thanks to [Trent Nelson](https://github.com/tpn) for adding managed Caddy
    support to pg serve and adding multi-host machine filtering and labels.
- Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for adding
    URL-based session linking.

______________________________________________________________________

## 0.16.0

<small>2026-03-24</small>

**New features**

- Add direct URL links for opening specific sessions, enabling bookmarks and
    sharing of session deep links.
- Add machine labels and multi-host filtering to separate sessions by source
    machine in shared deployments.
- Add focused transcript mode with a responsive header that strips intermediate
    tool calls and thinking blocks for easier reading.
- Add `Del` as a keyboard shortcut to delete or archive the selected session.
- Add Kimi (Moonshot AI) session support for importing and viewing Kimi
    conversations.
- Add PostgreSQL push sync and a read-only server mode (`pg push`, `pg serve`)
    for shared multi-user deployments backed by a central PostgreSQL database.

**Improvements**

- Group command palette search results by session, add a relevance/recency sort
    toggle, and match against session names in addition to message content.
- Show model information in the session UI, including Codex session models,
    displayed in message headers.
- Use OpenCode session titles as display names in the session list.
- Improve the mobile layout for smaller screens with a responsive sidebar and
    viewport-aware keyboard shortcuts.
- Add managed Caddy support to `pg serve` for simpler TLS-terminated shared
    deployments.
- Publish platform-specific wheels to PyPI for easier installation via
    `pip install agentsview`.
- Add standard macOS app menu actions for Hide and Hide Others.

**Bug fixes**

- Show user messages that begin with skill or command invocations (e.g.
    `[Skill: name]`) in transcripts instead of hiding them.
- Prevent Linux desktop app freezes with improved runtime CSP handling in the
    Tauri configuration.
- Restore desktop copy, paste, and cut keyboard shortcuts through the Edit menu.
- Fix pinned message navigation in very large sessions where the virtualizer
    could stop mid-scroll before reaching the target message.
- Surface insight generation errors directly in the UI with error status and
    message display instead of silently failing.

**Acknowledgements**

- Thanks to [Thomas Maloney](https://github.com/tlmaloney) for PostgreSQL push
    sync and read-only server mode and showing user messages that begin with
    skill or command invocations.
- Thanks to [CL Kao](https://github.com/clkao) for showing which model Codex
    sessions use.
- Thanks to [Adam Hjerpe](https://github.com/hjerpe) for using the OpenCode
    session title as the display name.
- Thanks to [Gary Ritchie](https://github.com/gtritchie) for Hide and Hide
    Others actions in the macOS app menu.
- Thanks to [0xjjjjjj](https://github.com/0xjjjjjj) for the mobile responsive
    layout.
- Thanks to [Michael Chapman](https://github.com/MCBoarder289) for repairing
    pinned-message navigation in large sessions.
- Thanks to [Li Ye](https://github.com/liye71023326) for adding Kimi (Moonshot
    AI) agent support.
- Thanks to [Maxim Khailo](https://github.com/mempko) for fixing a Linux desktop
    app freeze with layered CSP and runtime port pinning.
- Thanks to [Trent Nelson](https://github.com/tpn) for a focused transcript mode
    with a responsive header.
- Thanks to [Stan Rosenberg](https://github.com/srosenberg) for a Del-key
    shortcut to delete or archive sessions.

______________________________________________________________________

## 0.15.0

<small>2026-03-17</small>

**New features**

- Add `agentsview token-use`, a CLI command that outputs machine-readable token
    usage data for scripts and automation.

**Improvements**

- Improve cross-platform token usage reporting on macOS, Linux, and Windows.
- Make token usage insights more consistent across application and system
    restarts.

**Bug fixes**

- Fix cases where token usage can be attributed to the wrong process after PID
    reuse or restarts.

______________________________________________________________________

## 0.14.0

<small>2026-03-15</small>

**New features**

- Add in-session search with `Cmd+F` / `Ctrl+F` and keyboard navigation between
    matches for finding text within a session's messages.
- Display token usage for each session, showing input and output token counts in
    the session detail header.
- Add Zencoder CLI session support for importing and viewing Zencoder
    conversations.
- Add GitHub Copilot CLI resume support in the session dropdown, letting you
    reopen Copilot CLI sessions directly.
- Ship Linux desktop builds as AppImages, adding Linux to the desktop app
    platform matrix alongside macOS `.dmg` and Windows `.exe`.

**Improvements**

- Improve insight agent detection for sandboxed sessions and GitHub Copilot,
    producing more accurate and relevant insights.
- Speed up session resync for larger histories, reducing the time to re-parse
    all session files.

**Bug fixes**

- Fix updater output so the verify step starts on a new line after download
    progress.

**Acknowledgements**

- Thanks to [Aleksei Sotov](https://github.com/asotov-zen) for adding Zencoder
    CLI agent support.
- Thanks to [Michael Chapman](https://github.com/MCBoarder289) for adding
    Copilot CLI resume support to session dropdown and in-session search with
    keyboard navigation, plus a resync performance fix.
- Thanks to [CL Kao](https://github.com/clkao) for collecting and displaying
    per-session token usage.

______________________________________________________________________

## 0.13.0

<small>2026-03-12</small>

**New features**

- Add a Settings page for appearance, terminal, GitHub, agent directory, and
    remote access options — centralizing configuration that was previously
    spread across individual modals and config file edits.
- Add remote access with bearer token authentication, trusted public origins,
    and managed Caddy reverse proxy mode for secure multi-device access.
- Organize sub-agents and teams in a collapsible tree view in the sidebar,
    making complex multi-agent sessions easier to navigate.
- Update live sessions incrementally as new activity arrives, replacing full
    refreshes for faster real-time updates.
- Add desktop zoom controls for adjusting the interface scale.

**Improvements**

- Skip common dependency and build folders (e.g. `node_modules`, `__pycache__`,
    `.git`) during recursive watching to reduce noise and overhead.
- Show release information in a new About dialog accessible from the header.
- Shut down cleanly on `Ctrl+C` and stop auto-opening the browser on startup by
    default.

**Bug fixes**

- Preserve original project name casing in group headers.
- Resolve project names correctly for deleted nested worktrees.
- Fix navigation issues in the Windows desktop app.

**Acknowledgements**

- Thanks to [Trent Nelson](https://github.com/tpn) for adding trusted public
    origins and managed Caddy mode.
- Thanks to [Ben Sedat](https://github.com/bsedat) for excluding common
    dependency and build directories from the recursive watcher.
- Thanks to [TalesOfThales](https://github.com/userFRM) for a centralized
    settings page with remote-access authentication and a configurable API base
    URL, the sub-agent and team tree view with collapsible hierarchy, and
    preserving project-name casing in group headers.

______________________________________________________________________

## 0.12.0

<small>2026-03-10</small>

**New features**

- Add iFlow agent support for importing and viewing iFlow conversations,
    including JSONL session parsing and tool calls.
- Add a session resume menu with three actions: reopen a session, launch a
    terminal in its working directory, and open the directory in
    Finder/Explorer.
- Ship packaged desktop releases (`.dmg` for macOS, `.exe` for Windows) as the
    recommended install path, with built-in auto-update support.

**Improvements**

- Replace the single-select agent filter with a multi-select agent filter,
    allowing multiple agents to be selected at once.
- Improve cross-platform path handling for more reliable session discovery on
    Windows and WSL.

**Bug fixes**

- Fix Amp tool output rendering so tool results display correctly in expanded
    tool blocks.

**Acknowledgements**

- Thanks to [Michael Chapman](https://github.com/MCBoarder289) for surfacing
    Copilot reasoningText as thinking blocks.
- Thanks to [CL Kao](https://github.com/clkao) for category-based tool-metadata
    dispatch for cross-agent consistency.
- Thanks to [Song Li](https://github.com/boltomli) for iFlow agent support, the
    multi-select agent filter, and cross-platform path handling fixes.
- Thanks to [Luis Colunga](https://github.com/sinnet3000) for fixing missing Amp
    tool output in the UI.

______________________________________________________________________

## 0.11.0

<small>2026-03-08</small>

**New features**

- Add Pi agent support for importing and viewing Pi conversations, including
    JSONL session parsing, thinking blocks, and tool calls.
- Add an `agentsview sync` command to populate the database without starting the
    HTTP server. Supports a `--full` flag to force a complete resync.
- Add session renaming (double-click or right-click context menu), soft delete
    with trash and undo, and pinned messages with a gallery view.
- Persist starred sessions in SQLite so stars survive server restarts. Existing
    localStorage stars are automatically migrated on first load.

**Improvements**

- Exclude single-turn sessions (one or fewer user messages) by default in
    session lists and analytics views to reduce noise. A new "Include
    single-turn" toggle in the sidebar filter dropdown opts back in.
- Normalize tool metadata across agents so tool calls from Gemini, Pi, and other
    agents display with the same metadata tags as their Claude equivalents.

**Bug fixes**

- Align timestamps between message headers and grouped tool call headers so they
    sit at the same right edge in all layouts.
- Show Copilot `reasoningText` as thinking blocks instead of discarding it.
- Extract Gemini tool results more reliably and recognize additional Gemini tool
    names (`replace`, `run_shell_command`, `grep_search`, `glob`,
    `list_directory`).

**Acknowledgements**

- Thanks to [TalesOfThales](https://github.com/userFRM) for OpenClaw agent
    support, removing the redundant toggle-thinking button, persisting starred
    sessions in SQLite, and session management with rename, trash/undo, and
    pinned messages.
- Thanks to [CL Kao](https://github.com/clkao) for storing tool-result content
    with a category blocklist, the sync subcommand that populates data without
    serving, and extracting Gemini tool-result content and expanding tool-name
    coverage.
- Thanks to [Cesar Arze](https://github.com/carze) for adding Pi agent support.

______________________________________________________________________

## 0.10.0

<small>2026-03-04</small>

**New features**

- Add Amp, VS Code Copilot, and OpenClaw agent support, including session
    parsing, filtering, and agent-colored display.
- Add a Tauri-based desktop app wrapper that runs the web UI in a native window
    (in development, not yet released).
- Add session starring with `s` key toggle and a starred-only filter for quick
    access to important sessions.
- Add switchable message layouts — Default, Compact, and Stream — cycled with
    the `l` key.
- Add collapsible sidebar grouping by agent to organize sessions by tool.
- Add block-type filtering to toggle visibility of user messages, assistant
    responses, thinking blocks, tool calls, and code blocks.
- Add a copy button on message headers to copy message content to the clipboard.
- Add inline subagent transcript viewing for Task and Agent tool calls, loading
    the full subagent conversation on demand.

**Improvements**

- Enrich Codex tool call display with structured formatting for bash,
    write_stdin, and apply_patch calls.
- Store tool result content alongside tool calls, with configurable category
    blocklists to control database size.
- Use a non-destructive database resync flow that preserves existing session
    data instead of dropping the database.
- Simplify the message viewer header by removing the dedicated toggle-thinking
    button (use block-type filtering instead).

**Bug fixes**

- Return an empty array instead of `null` from the sessions API when no sessions
    match.
- Fix dashboard date handling in analytics and insights views for consistent
    date-range filtering.

**Acknowledgements**

- Thanks to [Luis Colunga](https://github.com/sinnet3000) for Amp agent support
    and centralizing the agent registry.
- Thanks to [Christoph Deil](https://github.com/cdeil) for returning an empty
    array instead of null from the sessions API and adding VSCode Copilot agent
    support.
- Thanks to [thellert](https://github.com/thellert) for subagent transcript
    viewing for Task and Agent tool calls.
- Thanks to [TalesOfThales](https://github.com/userFRM) for the per-message copy
    button, block-type filtering by content category, collapsible sidebar
    grouping by agent, switchable message layouts (default, compact, stream),
    and session starring with localStorage persistence.

______________________________________________________________________

## 0.9.0

<small>2026-02-27</small>

**New features**

- Add Cursor agent support, including parsing Cursor sessions and filtering them
    in the UI.

**Improvements**

- Show tool call parameters in expanded tool blocks for better execution
    visibility.
- Restrict CORS to `localhost` origin to improve local security defaults.

**Bug fixes**

- Fix `install.sh` version parsing so installs work correctly with minified
    release JSON.

**Acknowledgements**

- Thanks to [procrypt](https://github.com/procrypto) for restricting CORS to the
    localhost origin.

______________________________________________________________________

## 0.8.0

<small>2026-02-26</small>

**New features**

- Replace the project dropdown with a filterable typeahead to find and switch
    projects faster.

**Improvements**

- Improve resync reliability so session data stays in sync more consistently.
- Polish startup UX to make initial loading clearer and smoother.

**Bug fixes**

- Fix Gemini message parsing and display for thinking blocks.
- Fix text selection inside tool call blocks.

**Acknowledgements**

- Thanks to [CL Kao](https://github.com/clkao) for the session DAG view with
    fork detection and subagent linking.
- Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for fixing
    text selection inside tool-call blocks and the filterable project typeahead.

______________________________________________________________________

## 0.7.0

<small>2026-02-25</small>

**New features**

- Add a session DAG view that detects forks and shows branch relationships.
- Add inline subagent linking so parent and subagent conversations are connected
    in context.
- Add an `All` option to the Analytics date range picker.
- Add a `Hide unknown` filter to reduce noise from unclassified items.

**Improvements**

- Improve Gemini project resolution for more accurate project attribution.
- Update Gemini model handling to support newer model variants.

**Bug fixes**

- Fix Analytics message counting so totals match actual message data.
- Fix agent color assignment for more consistent visual identification.

______________________________________________________________________

## 0.6.0

<small>2026-02-25</small>

**New features**

- Support multiple Claude project directories, including mixed Windows/WSL
    setups.
- Add session filters to quickly narrow the session list and analytics views.
- Add in-app resync so you can refresh data without restarting AgentsView.
- Support theme control via `postMessage` when embedding AgentsView in an
    iframe.

**Improvements**

- Condense watcher warnings to reduce noisy sync notifications.
- Add a polling fallback for unwatchable directories to keep sync running
    reliably.

**Bug fixes**

- Fix an app freeze when search returns no results.
- Fix Gemini project detection so sessions map to the correct project.

______________________________________________________________________

## 0.5.0

<small>2026-02-25</small>

**New features**

- Add Copilot CLI session support so Copilot CLI conversations appear in
    AgentsView.
- Add OpenCode session history support so OpenCode conversations can be synced
    and viewed.
- Show a copyable Session ID in the session detail header for quicker sharing
    and lookup.

**Improvements**

- Improve session source classification and sync coverage for newly supported
    tools.
- Follow symlinks during project discovery so linked workspaces are detected
    correctly.
- Improve interrupted-run recovery so valid sync results are preserved more
    reliably.

**Acknowledgements**

- Thanks to [Shreyas Karnik](https://github.com/shreyaskarnik) for the copyable
    Session ID in the session detail header.
- Thanks to [CL Kao](https://github.com/clkao) for following symlinks when
    discovering project directories.
- Thanks to [thellert](https://github.com/thellert) for theme control via
    postMessage for iframe embedding.
- Thanks to [Nat Torkington](https://github.com/njt) for multi-directory Claude
    project support (including mixed Windows/WSL), condensed watcher warnings,
    and a polling fallback for unwatchable directories.

______________________________________________________________________

## 0.4.1

<small>2026-02-24</small>

**Improvements**

- Speed up sync to reduce startup and refresh time.
- Improve startup logging to make initialization progress clearer.

**Bug fixes**

- Fix insights generation/store behavior to improve stability and accuracy.
- Restore `CLAUDE_NO_SOUND=1` for Claude subprocesses to keep background runs
    silent.

______________________________________________________________________

## 0.4.0

<small>2026-02-24</small>

**New features**

- Add AI-powered Insights with multi-agent generation for session analysis.
- Introduce an Insights page to view and manage generated insights.
- Add structured tool-call metadata for clearer, richer tool output display.

**Improvements**

- Normalize worktree project names so sessions stay grouped consistently across
    worktrees.
- Improve message and tool block presentation for better readability.

**Bug fixes**

- Fix insight generation authentication failures.
- Skip oversized JSONL lines during ingest so one bad line no longer fails the
    whole session.
- Embed the IANA timezone database to improve timezone support on Windows.

______________________________________________________________________

## 0.3.2

<small>2026-02-23</small>

**New features**

- Add session continuity via `sessionId` chaining, so resumed conversations stay
    linked as one ongoing session across sync/import.

**Improvements**

- Improve sidebar session list and item behavior to better represent continued
    sessions.
- Make session list state updates and virtualization smoother for larger
    histories.

**Bug fixes**

- Fix cases where continued conversation segments appear as separate sessions
    instead of a single chain.
- Fix Claude parsing/sync edge cases so session links persist reliably.

______________________________________________________________________

## 0.3.1

<small>2026-02-22</small>

**Bug fixes**

- Keep exported and gist HTML styling in sync with current app design tokens for
    consistent visuals.

______________________________________________________________________

## 0.3.0

<small>2026-02-22</small>

**New features**

- Add an Activity Timeline in Analytics to visualize session activity over time.

**Improvements**

- Improve the message viewer with clearer rendering for code blocks, tool calls,
    and thinking content.
- Refine the analytics experience for easier session exploration and
    readability.
- Improve sync performance to load and refresh data faster.
- Update project dependencies to improve compatibility and stability.
- Standardize session count formatting with explicit `en-US` locale handling for
    consistent display.

______________________________________________________________________

## 0.2.2

<small>2026-02-22</small>

**Improvements**

- Reduce Hour-of-Week heatmap cell size by 20% for a denser, easier-to-scan
    analytics view.

**Bug fixes**

- Fix available-port probing to bind the correct host, improving startup
    reliability.
- Ensure builds compile without frontend assets by providing `go:embed` stubs.

______________________________________________________________________

## 0.2.1

<small>2026-02-21</small>

**Improvements**

- Improve Codex output parsing so edge cases are handled more reliably.

**Bug fixes**

- Make installer exit on `SHA256SUMS` download failures to prevent incomplete or
    unverified installs.

______________________________________________________________________

## 0.2.0

<small>2026-02-21</small>

**New features**

- Render Codex function calls as informative tool blocks in session views and
    exports.

**Improvements**

- Make the activity calendar full-width and centered for a cleaner analytics
    layout.
- Increase heatmap cell size (about 20%) to improve readability.
- Combine day and hour activity charts into a more streamlined analytics view.
- Default analytics to a 1-year date range instead of 30 days.
- Match gist/export styling with the app's visual theme for consistent output.
- Filter out system-injected user messages from the message list display.

______________________________________________________________________

## 0.1.0

<small>2026-02-21</small>

**New features**

- Launch AgentsView with an integrated Go backend and Svelte frontend.
- Add analytics as the home screen with a persistent sidebar.
- Add rich dashboard views, including summary cards, activity timeline, project
    breakdown, top sessions, and session shape metrics.
- Add hour-of-week heatmap analytics with timezone display and interactive
    filtering.
- Add tool-aware analytics, including tool usage, thinking/tool counts, velocity
    metrics, and agent comparison.
- Add analytics permalinks, drill-down navigation, transitions, and CSV export.
- Add Gemini CLI session ingestion.
- Add tool-call ingestion and parsing (including Codex function calls) for
    deeper analytics.
- Add self-update support and cross-platform install scripts.
- Add frontend/backend version tracking with mismatch detection.

**Improvements**

- Improve dashboard usability with centralized active filter badges, project
    filtering, top sessions, and layout updates.
- Improve session pane performance and virtualized list stability for deep
    scrolling.
- Load sessions and selected session messages fully by default for smoother
    browsing.
- Improve search UX by scrolling to and highlighting the matched message.
- Keep sessions newest-first while showing messages in chronological order.
- Refresh branding with the AgentsView name, periscope logo, and favicon.
- Update assistant message colors to a warmer, higher-contrast palette.

**Bug fixes**

- Fix analytics drill-down behavior so heatmap and project clicks filter and
    navigate correctly.
- Fix `prune --max-messages` so it counts user messages correctly.
- Fix Claude parsing to skip system-injected user messages.
- Fix chart panels so they stay within dashboard grid bounds.
- Fix route and query handling to reject invalid routes and empty filters.
- Fix concurrent load/search race conditions to keep results consistent.
- Harden markdown sanitization to prevent XSS and preserve escaped content.
- Fix theme persistence when browser `localStorage` is unavailable.
- Fix session-loading edge cases, including short session IDs and empty Gemini
    directories.
- Fix Darwin release builds by targeting the macOS 15 runner.
