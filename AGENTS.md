# Agent Instructions

AgentsView is a local-first archive, daemon, CLI, and web UI (plus a Tauri
desktop wrapper) for developers who run multiple AI coding agents. Upstream
agents store transcripts, tool calls, and token usage in scattered,
tool-specific formats and often prune or rotate old files. AgentsView
continuously discovers, parses, indexes, and serves that history on the user's
machine so developers can browse sessions, search transcripts, and track costs
across agents, models, and projects without uploading local work to a hosted
service.

## System Architecture and Boundaries

- **SQLite is the durable archive (`internal/db/`):** Because upstream agent
  logs can disappear, the local SQLite database is persistent user data, not a
  disposable cache. Schema and parser changes must migrate in place and resync
  selectively—never delete, drop, truncate, or recreate SQLite to handle
  data-version changes.
- **Archive packages (`internal/archivedb/`, `internal/db/`):** `archivedb.DB`
  is the open archive that the daemon and CLI pass around. It combines the
  core in `internal/db` with query areas such as `internal/db/usagedb` and
  `internal/db/searchdb`. Put a query in its area, and only connections,
  schema, and session writes in the core; see
  [Archive packages](docs/agents/storage.md#archive-packages).
- **Single-process daemon (`cmd/agentsview/`, `internal/sync/`,
  `internal/filewatch/`, `internal/parser/`, `internal/server/`):** Session discovery, file watching,
  fallback polling, incremental parsing, usage-cache backfill, and the
  HTTP/SSE API share one process. The embedded Svelte 5 UI (`frontend/`), CLI
  commands, MCP tools, and Tauri desktop app (`desktop/`) talk to this daemon
  rather than maintaining competing writers.
- **Source instances and read-only mirrors (`internal/readbase/`,
  `internal/postgres/`, `internal/clickhouse/`):** A local source instance
  owns ingestion and project corrections (see [domain terms](CONTEXT.md)) and
  can replicate to PostgreSQL/CockroachDB or ClickHouse for multi-machine
  read-only serving. Shared replica catalog, analytics, and transcript read
  contracts live in `internal/readbase/` so mirror backends stay aligned with
  SQLite behavior.
- **Full-text and semantic search (`internal/db/searchdb/`,
  `internal/vector/`):** Full-text search relies on SQLite FTS5
  (`-tags fts5`), with optional local embeddings for semantic and hybrid
  search.
- **Local-first trust and privacy:** The daemon binds loopback by default and
  validates `Host` headers against DNS rebinding. Because real archives hold
  private codebases, prompts, and credentials, tracked code, tests, fixtures,
  documentation, commit messages, and PR text must use synthetic data only.

Requests to review, analyze, or explain are read-only unless changes are also
requested. More specific guides override broader ones. Rely on hooks and linters
(`prek run`, `prek run --stage pre-push`, `make lint`, `make docs-check`) for
mechanical checks, and read every matching owning guide below before editing.
Keep `CLAUDE.md` as a symlink to this file, record new durable rules here or in
the matching owning guide, and treat `README.md` and `Makefile` as the sources
for project facts, setup, and commands.

## Where to Read Next

| When touching...                                                                        | Read first                                                                                    |
| --------------------------------------------------------------------------------------- | --------------------------------------------------------------------------------------------- |
| Features, bug fixes, tests, or test helpers (loopback listen, `deadlinetest`)           | [Testing rules](docs/agents/testing.md)                                                       |
| SQLite, PostgreSQL, CockroachDB, ClickHouse, archive resync, or storage/backend tuning  | [Storage rules](docs/agents/storage.md)                                                       |
| Watchers, polling, sync scheduling, background work, or memory investigations           | [Background work](docs/agents/background-work.md)                                             |
| Build commands, toolchains, CI build tags, CI runner policy, merge queue, or deps       | [Build rules](docs/agents/build.md)                                                           |
| S3 ingest, `S3Provider`, or `Source.S3Discovery`                                        | [S3 provider rules](docs/agents/s3-providers.md)                                              |
| Any frontend file                                                                       | [Frontend instructions](frontend/AGENTS.md)                                                   |
| Frontend controls, styling, accessibility, or reusable components                       | [Frontend instructions](frontend/AGENTS.md), [Design guide](DESIGN.md), [Product](PRODUCT.md) |
| Domain terminology (projects, mapping rules, observed folders, mirrors)                 | [Domain language](CONTEXT.md)                                                                 |
| Provider formats, parsers, usage/cost accounting, or new providers (reverify in change) | [Session format sources](docs/internal/session-format-sources.md)                             |
| Public/internal docs, writing style, changelogs, release notes, screenshots, deploy     | [Docs maintainer guide](docs/README.md), [Capture guide](docs/screenshots/README.md)          |

## Build and Checks

Run checks and retries with the inherited `PATH`. If a tool is missing, tell the
user which command needs it. Do not locate another executable, change `PATH`, or
source the Go toolchain helper in your shell. The Makefile and test fixtures
handle their own toolchain setup.

- **Go** (Go 1.27+, `CGO_ENABLED=1`, `-tags fts5`, `-trimpath`): run focused
  tests with
  `make test TEST_PACKAGES=./internal/<pkg> TEST_ARGS='-run <Name>'` (or
  `make test-short`, `make test`, `make build-go`). The `make` targets restore
  the LiteLLM pricing snapshot and stage the SQLite header automatically;
  direct `go` commands need `make pricing-snapshot` once in a fresh checkout.
  After changing Go code, run `go fmt ./...` and `make vet` before committing.
- **Test cleanup order**: stop a worker, watcher, or server and wait for it to
  exit in a `t.Cleanup` registered after the cleanups that remove its temp
  directory and close its database, so it runs before them. Remove that
  directory and close that database in a `t.Cleanup` too, since a `defer` runs
  before every cleanup.
- **Lint, hooks, and docs**: `make lint` (`golangci-lint`, `kennlint`,
  `nilaway`), `make docs-check`, `prek run` (pre-commit: lint config/SQL
  checks, `mdformat`, and frontmatter), and `prek run --stage pre-push`.
- Follow
  [Kit's OKF profile](https://github.com/kenn-io/kit/blob/main/docs/adopting-docs.md)
  for Markdown. Stage new files, then run `make docs-frontmatter` to compare
  the working tree with HEAD. Set `DOCS_BASE` to compare with a PR base SHA.
- **Frontend**: `make test-frontend` (Node.js), `bun run --cwd frontend check`,
  and `bun run --cwd frontend check:vp`.
- Run relevant checks before committing when practical; state in handoff any
  check that could not run. Preserve observable behavior and update
  documentation when behavior changes.

## Code Conventions

- Prefer the standard library over new dependencies, and keep emojis out of code
  and output so CLI, logs, and UI stay technical and predictable.
- **Text truncation**: in Go, cut to a byte or rune limit with
  `go.kenn.io/kit/textcut` (`PrefixBytes`, `PrefixRunes`), which keeps whole
  characters. Use `internal/stringutil.TruncateRunes` to add a suffix to a
  rune-limited cut; its limit excludes the suffix. In the frontend, use
  `truncate` from `frontend/src/lib/utils/format.ts`; its limit includes the
  ellipsis.
- **Go contexts**: any function that does I/O, queries a database, calls a
  process or service, sleeps, retries, or waits on a channel takes
  `ctx context.Context` first and forwards it. Cobra commands start from
  `cmd.Context()`; give callers the context-taking function rather than adding
  `context.Background()` wrappers. Pass contexts as arguments—only interface
  adapters (such as `internal/ctxio`) and lifetime owners (server base
  context, background coordinators) may store one. Detach only work that must
  outlive its caller: use `context.WithoutCancel(ctx)` for caller cleanup and
  `t.Cleanup`, and `context.Background()` for shared work belonging to no
  single caller (see
  [usage cache backfill](docs/agents/background-work.md#usage-cache-backfill));
  bound detached work and comment why. Because `make lint` compiles only
  `fts5` files, review `pgtest`, `chtest`, and `s3test` files by hand.
- **Parser packages**: each agent parser has its own package below
  `internal/parser/`, with its tests, and is registered in
  `internal/parser/providers`. Only that package may import all of them. Code
  that needs session types or registry facts imports `internal/parser`.
- **Provider parsers**: parse what the producer writes. Read the producer's
  source, shipped bundle, or a recorded artifact before handling a field: a
  NOT NULL column needs no NULL handling, a field the producer always sets
  needs no fallback, and an enum needs only the values the producer emits. Add
  a fallback, default, clamp, or skip only for a state that evidence shows the
  producer writes, and cite it in the provider's
  [format provenance](docs/internal/session-format-sources.md) entry.
- **Session and event IDs**: treat session, thread, message, and event IDs as
  unique. Coding agents mint them as UUIDs or other random IDs, so one ID
  names one conversation or event across every store a provider reads. Declare
  `SharedSessionIDs` or add ID-collision handling only when producer source
  shows two stores holding the same ID, and record that source in the
  provenance entry.

## Operational Safety

- **SQLite archive**: read [Storage rules](docs/agents/storage.md) before any
  archive, database, parser-resync, or storage change.
- **Live systems and local work**: do not revert user work or unrelated local
  changes or run destructive git commands unless asked. Never install over a
  live binary, run migrations against production, or write to live data
  directories without permission; use isolated scratch data (such as
  `make dev-snapshot`) for branch builds and profiling. For login or OAuth,
  give the user the exact command instead of driving the interactive flow.
- **Private data boundary**: keep private project names, hostnames, personal
  identities, infrastructure details, and absolute user paths out of code,
  tests, fixtures, documentation, commit messages, and pull request text, and
  scrub private data before publishing.
- **Roborev**: never run `roborev review` or invoke a roborev skill (including
  `roborev-fix` or `roborev-design-review-branch`) unless the user asks for
  it. Other `roborev` commands may be used when they fit the task.

## Git and Pull Requests

1. Check branch state before editing; do not create or switch branches without
   permission (a Codex-managed detached worktree may receive commits; leave
   branch creation to the user or app).
1. Commit every turn that changes tracked files (no empty commits; if a turn is
   read-only or changes only ignored files, say that no commit was made). Do
   not amend, squash, rebase, push, or pull unless asked.
1. Deliver changes through pull requests from feature branches; never merge a
   PR. Keep PR titles and descriptions in sync with the current diff, and do
   not post PR or issue comments unless asked.
1. Use Conventional Commits (`type(scope): summary`; types: `feat`, `fix`,
   `perf`, `refactor`, `test`, `docs`, `build`, `ci`, `chore`; `!` before `:`
   plus a `BREAKING CHANGE:` footer for breaking changes) for commits and PR
   titles. PRs squash-merge and drive releases, version bumps, and release
   notes.
1. End every commit message with a `Co-authored-by:` trailer naming the agent,
   and end every PR description with `Model used:` and `Co-authored-by:` per
   [Contributing](docs/contributing.md#ai-assisted-contributions).
1. Write issues and PRs in English. State whether the PR has a user-facing
   benefit or improves developer experience. Write summary-only PR
   descriptions explaining what the code does now, why it changed, tradeoffs,
   limits, and where reviewers should look; do not add test plans, checklists,
   command transcripts, or sections named `Tests`, `Testing`, `Verification`,
   or `Test plan`.
1. Do not poll or watch GitHub Actions checks or use `gh api` to watch CI jobs
   unless explicitly asked.
1. **Before opening a PR**: build for a real use and run it on real data where
   applicable (and say in the body what it did; don't open if nothing needs it
   yet); make the PR useful if nothing after it merges; start from and extend
   the closest existing command, importer, query, or library and name it in
   the body (or explain why not); add only what the change uses now (no unused
   options, states, paging, flags, or API surface); review your diff as a
   maintainer to cut duplicate or uncalled code; rethink the design when
   review findings cluster in the same code; before each push, check that
   schema, API, and protocol version numbers are still the next ones free on
   `main`.
1. **Fork PRs only** (not branches in this repo): keep at most one unreviewed PR
   per stack and at most 10 open PRs total; at 10, hold the next PR and tell
   the user.
