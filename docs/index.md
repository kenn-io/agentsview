---
title: AgentsView Documentation
description: Find the guide for browsing, searching, reporting on, and maintaining your agent session archive
---

# AgentsView documentation

AgentsView lets you browse, search, and track costs across your AI coding
sessions. A background server imports recorded sessions into a SQLite database
on your machine, and the web interface, desktop app, command line, and APIs read
from that archive.

If you are new to AgentsView, the [product overview](/){target=_self} explains
what it is for, and the [five-minute guide](/guide/){target=_self} walks through
the whole loop with screenshots. The pages here explain how to use and maintain
each feature.

These guides follow `main` and may include changes newer than the latest
release, **v0.50.0**. Check the [changelog](/docs/changelog/) to see what each
release includes.

<p class="hero-actions">
  <a class="md-button md-button--primary" href="/docs/quickstart/">Quick Start</a>
  <a class="md-button" href="https://github.com/kenn-io/agentsview">View on GitHub</a>
</p>

## Guides by task

### Getting Started

- **[Quick Start](/docs/quickstart/)** — Install the desktop app, CLI, or Docker image and see your sessions in under a minute.
- **[Usage Guide](/docs/usage/)** — Learn the web interface: session browser, message viewer, search, dashboard charts, and settings.
- **[Configuration](/docs/configuration/)** — Configure the data directory, session discovery, retention policies, [Codex Cloud](/docs/configuration/#codex-cloud), and runtime settings.
- **[Data](/docs/data/)** — Fix project names with worktree mapping rules, use the opt-in project workspace, and compact or clean up archive storage.

### Browsing & Search

- **[Recent Edits](/docs/recent-edits/)** — Browse the files your agents edited most recently across every session.
- **[Semantic Search](/docs/semantic-search/)** — Search transcripts by meaning using local or OpenAI-compatible embeddings alongside keyword search.
- **[Semantic Search Internals](/docs/semantic-search-internals/)** — Architecture and invariants of the `vectors.db` index for maintainers.
- **[Recall (Experimental)](/docs/recall/)** — Browse extracted, provenance-linked lessons, generated insights, and tool-effectiveness reports.

### Costs, Activity & Quality

- **[Token Usage & Costs](/docs/token-usage/)** — Daily token and cost reports, custom model pricing, and Cursor or xAI billing imports.
- **[Activity](/docs/activity/)** — See when agents ran, how much work overlapped, and what each period cost by project, model, or agent.
- **[Session Intelligence](/docs/session-intelligence/)** — Per-session health grades, outcome classification, tool-health signals, and observed tool sequences.
- **[Quality](/docs/quality/)** — Deterministic quality patterns, rule-based recommendations, and the daily [Friction Log](/docs/quality/#friction-log).
- **[Stats](/docs/stats/)** — Experimental CLI workspace analytics, session archetypes, and optional Git or GitHub outcome counts.

### Agents & Integrations

- **[MCP Server](/docs/mcp/)** — Connect coding assistants to your session archive over MCP with the full or memory profile.
- **[Chat Import](/docs/chat-import/)** — Sync Claude.ai, ChatGPT, Gemini Apps, and Grok web chats through Chrome or import export archives.
- **[Kata](/docs/kata/)** — Connect to a Kata issue tracker and file Friction Log patterns as issues by hand or automatically.
- **[One-shot CI Capture](/docs/one-shot-capture/)** — Measure exact token and cost usage from a single non-interactive Claude or Codex run in CI.

### CLI, API & Exports

- **[CLI Reference](/docs/commands/)** — Look up every command, flag, environment variable, exit code, and [local archive](/docs/commands/#agentsview-archive) workflow.
- **[Session API](/docs/session-api/)** — Read and script session data through `agentsview session` and the HTTP REST and SSE endpoints.
- **[Session Export](/docs/session-export/)** — Export content-free session summaries with pricing and project evidence as JSON or NDJSON.
- **[Conversation Export](/docs/conversation-export/)** — Export stored user and assistant messages incrementally or follow the live change stream.
- **[Reporting Export](/docs/reporting-export/)** — Export canonical UTC hourly and daily activity and usage reports with content digests.

### Sync & Multi-Machine

- **[Remote Access](/docs/remote-access/)** — Enable bearer-token auth, serve behind a proxy, and collect sessions over HTTP or [SSH](/docs/remote-access/#ssh-remote-sync).
- **[PostgreSQL Sync](/docs/pg-sync/)** — Push local sessions to PostgreSQL and serve a read-only team dashboard.
- **[ClickHouse Sync](/docs/clickhouse-sync/)** — Push the SQLite archive into ClickHouse and serve a read-only web UI.
- **[Hosted Raw Sync](/docs/hosted-raw-sync/)** — Upload original provider files to an operator-managed server with isolated PostgreSQL projection.
- **[Filesystem Session Sync](/docs/filesystem-sync/)** — Transport native agent directories over Git, rsync, or NFS into one primary viewer.
- **[Artifact Folder Sync](/docs/artifact-sync/)** — Exchange normalized sessions manually between machines through a trusted shared folder.

### Project

- **[Changelog](/docs/changelog/)** — Release history, new features, and upgrade notes.
- **[Contributing](/docs/contributing/)** — Engineering standards, validation commands, and pull-request workflow for human contributors.

## How the archive fits together

**The daemon imports your sessions.** This background server owns the writable
archive and watches your agents' directories for new messages. The desktop app
and commands that need the server start it when required, and some diagnostic
commands can read the archive directly. See
[`agentsview daemon`](/docs/commands/#agentsview-daemon).

**SQLite keeps your session history.** Parsed sessions live in `~/.agentsview/`
with full-text indexes. Optional backends extend it with a remote read-only copy
pushed from SQLite to [PostgreSQL](/docs/pg-sync/) or
[ClickHouse](/docs/clickhouse-sync/). Alternatively,
[hosted raw sync](/docs/hosted-raw-sync/) can retain original provider files and
parse them into PostgreSQL without a local SQLite archive or a separate push.

<img src="/docs/assets/static/architecture.svg" alt="AgentsView architecture: agent sessions sync into SQLite with FTS5 search, served via REST API, SSE events, and embedded Svelte SPA" style="width: 100%; max-width: 960px; margin: 1.5rem auto; display: block;" />

To choose source directories and how much content to retain, see
[Configuration](/docs/configuration/). To manage archive size, see
[Data](/docs/data/#storage-maintenance).

## Privacy

Session data stays on your machine by default. The server binds to `127.0.0.1`
unless you explicitly configure [remote access](/docs/remote-access/), and data
leaves your machine only for features you choose, such as hosted raw sync, a
PostgreSQL or ClickHouse target, Generated Insights, or publishing a session to
GitHub.

## Human and machine-readable pages

Every page has both an HTML URL and a Markdown twin. For example:

- `https://agentsview.io/docs/token-usage/`
- `https://agentsview.io/docs/token-usage.md`

You can find the complete machine-readable index at
[`https://agentsview.io/llms.txt`](https://agentsview.io/llms.txt).
