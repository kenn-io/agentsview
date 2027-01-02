# Testing Rules

Read this file before adding or changing tests.

## Coverage

- Add unit tests for every new feature and bug fix.
- Run the smallest relevant test set before committing. State which checks you
  could not run.
- Keep tests fast and isolated.

## Go Tests

- Prefer table-driven tests.
- Use `github.com/stretchr/testify` for assertions.
- Use `require.X` when failure must stop the test, such as setup errors, nil
  values, or length checks before indexing.
- Use `assert.X` for independent checks that can continue after failure.
- Do not add `if got != want { t.Fatalf(...) }` comparisons.
- Test helpers must use testify for their own assertions.
- Open a test archive with `testDB(t)` in the area packages below `internal/db`,
  and with `coretest.Open(t)` in the tests of `internal/db` itself.
- Keep a helper that several `internal/db` packages use in
  `internal/db/coretest`, once. Package `db` cannot import `coretest`, so a
  core test that needs a helper belongs in package `db_test` and reaches
  private names through `internal/db/export_test.go`.
- Write property tests with Hegel (`hegel.dev/go/hegel`), not `testing/quick` or
  another library. Hegel has no engine for macOS amd64, so put them in a
  `*_property_test.go` file with the build constraint the existing ones use,
  and keep deterministic tests in files that build on every platform.
- Use `t.TempDir()` for temporary directories.
- Register `t.Cleanup` to close a Docbank vault, artifact repository, or raw
  archive right after opening it, even when the test also closes it
  explicitly. A failed `require` skips the explicit close, and `t.TempDir()`
  then removes the directory under the open vault. Docbank keeps its
  upload-directory lock in a per-user registry keyed by directory inode, so
  the next directory that reuses that inode cannot open a vault in any test
  process until the leaked vault exits.
- Never locate files from a path returned by `runtime.Caller` or a stack trace;
  builds use `-trimpath`, so those paths are module-relative. Tests run from
  their package directory, so use paths relative to it, such as `testdata/...`
  or `filepath.Join("..", "..", "docs")`.
- Put a test that exercises the macOS file watcher in a `watch*_test.go` or
  `*_darwin_test.go` file, or give its file a build constraint that names
  darwin. On pull requests, the macOS FSEvents job runs only the tests that
  `scripts/macos-watcher-tests.sh` selects by those rules.
- A package whose tests load IANA timezone names, such as `America/New_York`,
  keeps a `tzdata_test.go` that imports `time/tzdata`. Trimmed test binaries
  cannot read the zone database in `GOROOT`, and Windows has no system copy.
- Tests must bind loopback (`127.0.0.1:0` or `[::1]:0`, or `httptest`, which
  already does). A wildcard listen (`0.0.0.0`, `[::]`, bare `:0`) makes the
  host firewall prompt for the test binary, and because `go test` relinks it
  into a fresh temporary directory every run, the prompt returns every run. A
  test that genuinely needs wildcard bind semantics must call
  `internal/testutil.RequireWildcardListen(t)` first, which skips it on local
  Windows runs unless `CI=true`. `AGENTSVIEW_TEST_WILDCARD_LISTEN=1` enables
  these tests; `0` skips them on every platform.

### Parallel tests

Call `t.Parallel()` in every test that does not change something the whole
process shares. CI runners have three or four CPUs, and a serial test leaves the
others idle. These changes keep a test serial:

- `t.Setenv`, `t.Chdir`, or a helper that calls them, such as
  `testutil.IsolateGit`
- replacing a package variable, `http.DefaultTransport`, `os.Args`, or
  `time.Local`, or calling a setter such as `db.SetUserAutomationPrefixes`
- reading the state of the whole process, such as its goroutines, memory, or a
  trace

Pass configuration in instead of changing the environment.
`config.From(environ.Of(vars))` loads configuration from a fixed set of
variables, so tests that use it can run in parallel.

### testpool

Most tests in `cmd/agentsview` and below `internal/cli` still change the
environment or package variables, so they cannot run in parallel. CI runs those
packages with `internal/testutil/cmd/testpool`, which builds the test binary
once and runs batches of tests in several processes at a time. The other large
packages share the pool, because the CLI tests spend much of their time waiting
and leave CPUs idle when they run alone:

```bash
go run ./internal/testutil/cmd/testpool -tags fts5 ./cmd/agentsview ./internal/cli/... ./internal/db
```

The output is `go test -json` events, which `gotestsum --raw-command` can print.
The seed that CI prints as `-shuffle` reproduces the same batches when `-p` also
matches.

Keep each line that a test logs or prints under 4 KiB. Another test's result
line can land inside a longer one, and testpool then fails that other test with
"did not run".

For ClickHouse read tests that need the standard populated mirror, use
`newClonedReadStore(t)`. Choose the fixture for each test using the
[ClickHouse storage guide](storage.md#clickhouse-test-fixtures).

### Timing budgets

The kit `deadlinetest` analyzer, run by `kennlint` in `make lint` and
`make lint-ci`, rejects sub-second constant budgets in tests outside a
`testing/synctest` bubble, such as `context.WithTimeout`, `time.After`, timers,
and testify `Eventually`. It also checks configuration fields, same-module
helper arguments, and standalone `time.Now().Add` deadlines. Wait on a real
event, run the test under `synctest.Test`, or use a long hang guard on a
`select` that already waits for the event. Mutex acquisition does not durably
block in a synctest bubble.

Mark a site `//nolint:kennlint // deadlinetest: <reason>` only when the asserted
result is the deadline or cancellation expiring, or when a `select` on a timer
shows that an event does not happen. The reason names which case applies and
what holds the wait.

The check sees only the `fts5` test files each lint run compiles: Linux and
Windows in full, and on macOS only the packages the macOS job lints. Tests
behind `pgtest`, `chtest`, or `s3test` go unchecked. It skips short positive
`Never` windows, which cannot fail.

## Frontend and End-to-End Tests

- Keep frontend unit tests beside the code in `*.test.ts` files.
- Put Playwright tests in `frontend/e2e/`.

## Shell Tests

Run scripts against controlled input and assert their output, exit code, or side
effects. Do not read a script and assert that it contains an implementation
line, flag, or snippet.
