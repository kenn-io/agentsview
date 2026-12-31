# Build and Dependency Rules

Read this file before changing build commands, toolchain setup, CI build tags,
or frontend dependencies. Use the `Makefile` as the command reference.

## CI path filters

Update the CI path filters when adding a reader of files in another lane. Pushes
to `main` compare against the last passing `main` push run (falling back to all
lanes when unavailable or on forced pushes), so frontend-only and docs-only
merges skip unchanged Go and Windows shards without hiding an earlier failing or
cancelled push.

## Merge queue checks

Every PR runs the CI suite, except the
[checks that wait for `main`](#checks-that-wait-for-main), before it can join
the merge queue, and every push to `main` runs all of it. A merge group
therefore runs only the checks that two PRs, each green on its own, are likely
to break together:

- `lint` (golangci-lint with the Huma API contract check, and NilAway)
- `frontend` (formatting, type checks, design-system checks, unit tests)
- `Docs and scripts`
- the Linux `test` job: every Go package (including the SQLite schema and
  data-version tests in `internal/db` and `internal/parser`), the eval-ingest
  build tag, and the simulator
- `e2e (chromium)`

Two PRs that bump a version to the same number make the same edit, so Git merges
them without a conflict. For the SQLite data version, the merge group catches
this: `TestParsedOutputMatchesDataVersion` fails when one version has two bump
records, and two `DataVersionScopes` entries for one version do not compile.

Merge groups skip `test-extended` (Windows and macOS), the x86-64-v2 startup
check, the race detector, the PostgreSQL, CockroachDB, and ClickHouse
integration suites, WebKit e2e, desktop unit tests, and the released-command
check. PostgreSQL and ClickHouse schema changes therefore rely on the
integration suites that run on every PR and on `main`. A break that only a
skipped suite catches surfaces in `main` CI after the merge.

When you add a job, decide which group it belongs to. A job skips merge groups
when its `if` includes `github.event_name != 'merge_group'`. A matrix cannot
drop an `include` entry by event, so split queue entries into their own job (as
`test` and `test-extended` share steps through a YAML anchor), or list the
matrix values in an expression (as `e2e` does). Branch protection requires
`CI gate`, not individual CI jobs, so these changes need no ruleset update.

## Checks that wait for main

The race detector (`test-race`), WebKit e2e, and the x86-64-v2 startup check
(`test-startup`) run on pushes to `main`, not on pull requests or merge groups,
so a failure shows up after the merge. A newer push cancels a running `main`
run, and the newer run then covers both. Nothing sends an alert: a failure
appears as a failed `CI` run on the `main` commit. Before merging a change to
goroutines, locking, or browser-specific behavior, run every job on its branch:

```bash
gh workflow run ci.yml --ref <branch>
```

A test that builds only with the `race` tag does not run on pull requests, so
give it a second tag that a regular job builds.

## Go test jobs

Each Go test job spends several minutes on checkout, cache restore, and
compilation before its first test. Prefer adding tests to an existing job over
adding a job or splitting one by test name. If a job approaches its time limit
because a package runs its tests one at a time, run that package through
[testpool](testing.md#testpool) first.

When a job tests packages that its cache owner does not, add those packages to
the owner's step that warms test builds, or every pull request recompiles them.

The race detector jobs set `GORACE=atexit_sleep_ms=50`. By default a race binary
sleeps for a second before it exits, and CLI tests start hundreds of child
processes.

## CI runner policy

Outside the merge queue, CI jobs use standard GitHub-hosted runners, including
fork pull requests, scheduled checks, and desktop builds. Select labels from
[GitHub's supported runners](https://docs.github.com/en/actions/reference/runners/github-hosted-runners).
Keep the explicit architecture labels for Linux ARM64 and macOS desktop builds.

Merge group jobs run on `namespace-profile-linux-4cpu`, so a shortage of
GitHub-hosted runners cannot stall the queue. Other events stay on GitHub-hosted
runners because Namespace costs more. Give each job that runs on `merge_group`
the shared `*linux-runner` value in `ci.yml`. The 4-CPU profile has 8 GB of
memory, which is too little for `lint`, so that job uses
`namespace-profile-linux-8cpu`. The `internal/rawderive` sandbox tests run on
Namespace but skip on `ubuntu-latest`, where kernel isolation is unavailable, so
a sandbox failure can first appear in the merge queue. Pull request checks do
not exercise the Namespace path, so test a change to it with a manual run from a
throwaway branch that replaces `merge_group` with `workflow_dispatch` in
`ci.yml`.

The other exceptions are the seconds-long `CI gate`, `changes`, and
`Sibling pins on main` jobs. They run on the Namespace profile
`namespace-profile-linux-1cpu` so they do not wait in the GitHub-hosted queue.
These profiles use Namespace's
[Restricted access level](https://namespace.so/docs/solutions/github-actions/runner-controls/access-levels),
which disables workload access to Namespace features and APIs; GitHub fork
approvals, token permissions, and secrets remain separate controls.

Check out only the commits that a job reads. `fetch-depth: 0` downloads every
branch and tag. Jobs that run the `cmd/agentsview` tests use `fetch-depth: 2`,
because the API version test compares with `HEAD^1`. Other jobs keep the default
of one commit. A new workflow that checks out the repository should also set
`GIT_HTTP_LOW_SPEED_LIMIT` and `GIT_HTTP_LOW_SPEED_TIME`, as `ci.yml` does, so
that a stalled download is retried.

Use the local `go-cache-restore` and `go-cache-save` actions for Go caches and
disable the built-in cache in `actions/setup-go`. Use `oven-sh/setup-bun` for
Bun. Desktop jobs cache Rust dependencies through `Swatinem/rust-cache` with the
GitHub cache backend. Pull-request workflow callers set `cache-mode: read` so
jobs can restore caches without saving copies. Cache owners opt in with
`owner: true` to keep build entries used during the run and outputs referenced
by fresh action records when refreshing a daily cache. Module caches stay on
their existing restore and save paths, with all modules retained, except in the
[lint cache](#lint-cache). Playwright jobs run browsers in Microsoft's public
MCR image through a remote server.

`desktop-artifacts.yml` builds the frontend once on Linux and packages those
assets in its Windows, Linux, and Linux ARM64 desktop builds.

Go builds and tests use `-trimpath` everywhere: the `Makefile` exports it in
`GOFLAGS`, the Go workflows set `GOFLAGS: -trimpath`, and desktop sidecar builds
pass it unless `AGENTSVIEW_SIDECAR_TRIMPATH=false`. Matching flags let desktop
builds reuse compile results from test jobs and let local worktrees share one
build cache. See the [README](../../README.md#shared-go-build-cache) for opting
out and debugging.

Windows Go test jobs in `ci.yml` put caches and temp files under `RUNNER_TEMP`.
Capture tests use a private system-drive temporary directory so ancestor
permissions satisfy their checks.

## Go and SQLite

- Build with `CGO_ENABLED=1`; the SQLite driver requires CGO.
- Use the `fts5` build tag for full-text search.
- Release builds must start on x86-64-v2 CPUs. CI builds the `fts5` binary and
  starts it under QEMU on a Nehalem CPU model (x86-64-v2), so a dependency
  that needs a newer CPU at startup fails CI. Check a new cgo or prebuilt
  native library against that baseline before adding it.
- Keep the Makefile's release-only link settings out of test and e2e builds.
- The Linux and Windows test steps in `ci.yml` add `-DSQLITE_NO_SYNC` to
  `CGO_CFLAGS`, which turns SQLite's `fsync` and `FlushFileBuffers` calls into
  no-ops. Restate `-O2 -g` on Windows, where `CGO_CFLAGS` is otherwise unset
  and setting it replaces Go's default. Add the flag only where every build is
  a test build, never where a job or step builds a binary someone runs, such
  as the x86-64-v2 startup check or desktop sidecar. It does not speed up
  macOS, where `fsync` returns without flushing the disk cache.
- Keep the flag out of the race detector job. Slow checkpoints make other
  connections hit busy retries and cancellation while SQLite holds its lock,
  and the race detector can only check code paths that run.
- The flag changes the cache key of every cgo package and the packages that
  import them. A cache owner whose tests use the flag must also build with the
  default flags before saving, as the Linux and Windows test jobs do, or jobs
  that restore its cache rebuild SQLite.
- Jobs that restore the Linux test cache must compile with the exact flags its
  owner used: the `fts5` tag, `-trimpath`, and `CGO_CFLAGS` from the
  `Prepare SQLite header` step, with or without `-DSQLITE_NO_SYNC`. Go keys
  its cache on these strings, so a missing tag or a repeated flag recompiles
  SQLite and most of the module. The Makefile leaves `CGO_CFLAGS` alone when
  it already holds these flags.
- `DISTRIBUTION` identifies who ships the binary. Official direct downloads use
  `kenn` and keep self-updating, like builds with no value. Any other value
  names a package manager: those builds refuse `agentsview update` installs
  and point users at the package manager. `make homebrew` is the release build
  with `DISTRIBUTION=homebrew`, written to `$(BINDIR)/agentsview`.

## Kit checkers

`tools/go.mod` pins the kit checkers that CI and the hooks run: `kennlint` and
`huma-check`. Makefile targets run them with `go tool -modfile=tools/go.mod`, so
`tools/go.sum` verifies them.

Do not run kit tools as `go run go.kenn.io/kit/cmd/...@version`. That form also
fetches the newest kit `go.mod` to look for a deprecation notice and verifies it
against the checksum database. A kit release the checksum database has not
recorded yet then fails every such command.

`kennlint config -check` compares `.golangci.yml` with the config from the kit
version in `tools/go.mod`. That config must match the kit golangci plugin in
`.custom-gcl.yml`. Bump both together with
`go -C tools get -tool go.kenn.io/kit/cmd/kennlint@<version>` and
`go -C tools mod tidy`. Renovate skips `tools/go.mod` for this reason.

## Windows lint

The Linux `lint` job runs the linters twice: for Linux, and with
`make lint-golangci-windows` for Windows, so `_windows.go` files need no Windows
runner. Merge groups skip the Windows run.

- The run needs a C compiler for Windows (`gcc-mingw-w64-x86-64-win32` on Debian
  and Ubuntu). Without one, Go turns cgo off for the other system,
  `go-sqlite3` then lacks names such as `sqlite3.Error`, and every package
  above it fails to type check.
- It is a complete second run instead of `custom-gcl platforms`. That command
  passes one `CC` to every system, and it misses findings that differ only
  because the standard library or a dependency does.
- Linting macOS files that use cgo needs Apple's SDK, so the macOS jobs lint
  those packages.

## NilAway

`make nilaway` runs [NilAway](https://github.com/uber-go/nilaway), which finds
code paths that can dereference nil. It runs as a golangci-lint module plugin
built into `./custom-gcl`, the same binary that carries the kit analyzers.

- `.custom-gcl.yml` pins the NilAway and kit plugin versions.
  `make nilaway-golangci-build` builds `./custom-gcl` with
  [fastgcl](https://github.com/kenn-io/fastgcl), and rebuilds it when that
  file or the `Makefile` is newer than the binary.
- `FASTGCL_VERSION` in the `Makefile` pins fastgcl. Each release supports one
  golangci-lint version, so change it together with `version` in
  `.custom-gcl.yml`.
- The kit plugin also requires a NilAway version, and Go builds the newer of the
  two. Check the version in use with
  `go version -m custom-gcl | grep nilaway`.
- `.golangci.nilaway.yml` enables only NilAway, skips test files, and limits
  reports to packages under `go.kenn.io/agentsview`.
- The target is one `./custom-gcl run --config .golangci.nilaway.yml ./...` over
  the whole module.

golangci-lint stores each package's NilAway facts and results in
`GOLANGCI_LINT_CACHE`. The Makefile sets it to `.golangci-cache` in the
checkout, so sibling worktrees do not share stale results. With a warm cache, a
run reanalyzes only the packages that changed and the packages that import them.

## Lint cache

The Linux `lint` CI job saves one cache with its linter results, the
`custom-gcl` binary, and the Go caches. Pushes to `main` save it at most once an
hour, because every run lints again what changed since the last save. Pull
requests only restore it.

- The job sets `GOLANGCI_LINT_CACHE` to `.golangci-cache` and lists the same
  directory in the `extra-path` of `go-cache-restore`. If they differ, every
  run starts cold.
- The key names the fastgcl version and the hash of `.custom-gcl.yml`, so a
  restored binary always fits. The job runs `touch` on it, or `make` would
  build it again.
- The cache actions do not delete linter results. golangci-lint drops what no
  run has used for five days. Deleting what one run did not read made the next
  edit in `internal/db` take 17 instead of 5 seconds to lint.
- `trim-modules` in `go-cache-save` drops module versions that neither `go.mod`
  nor `tools/go.mod` selects, and all module zip files. Without it, the cache
  grows with every dependency update. A tool that the job runs from another
  `go.mod` is downloaded again on each run.

## Release signing key

`agentsview update` installs only a release whose `SHA256SUMS.sig` was made by a
key in `internal/releasesig/keys/`. It always installs the latest release, so an
installed copy that does not know the current key can no longer update itself.
Its user has to run the installer again. To replace the key without that:

1. Add the new public key as a new file in `internal/releasesig/keys/`, and
   update the key and fingerprint in [Quickstart](../quickstart.md). Keep the
   old file. Ship this in a release that is still signed with the old key.
1. Keep signing with the old key for at least 90 days after that release, so
   most installed copies learn the new key.
1. Sign releases with the new key. Remove the old file in a later release.

If the old key is stolen or lost, skip the wait: remove its file, sign with the
new key at once, and tell users to run the installer again.

## Frontend

- Bun installs dependencies and builds the embedded Svelte frontend. Run
  `make test-frontend` for Vitest through Vite+ and `make e2e` for Playwright.
  Both test runners use Node.js (26.12.1 in CI). Read `frontend/AGENTS.md`
  before working in that directory.
- `@kenn-io/kit-ui` is a public git dependency pinned to a commit in
  `frontend/package.json`.
- Use `bun install --frozen-lockfile` in `frontend/` and `desktop/`. Both
  packages require a seven-day release age for newly resolved versions.
- To update kit-ui, change the commit hash in `frontend/package.json` and run
  `bun install` in `frontend/`. Keep Git dependencies direct. CI checks the
  frontend lockfile because Bun lacks npm's `allow-git=root` setting.
