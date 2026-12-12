---
last_edited: 2026-12-11
---

# Conversation-memory verification

AgentsView verifies conversation recall in three layers. The ordinary Go suites
cover the shared SQLite and PostgreSQL search/read contracts, revision-bound
evidence, filters, multi-concept retrieval, target selection, lifecycle
behavior, and generated native package contents. The plugin tests render the
Claude Code and Codex artifacts into temporary directories and verify ownership
and upgrade rules without reading a user's client home.

The final layer is an opt-in live gate. It creates an isolated project and
AgentsView data directory for each client, asks that client to record synthetic
decisions in one session, syncs only that transcript, and starts a no-sync
AgentsView server over loopback. Fresh client sessions then use the native skill
and focused MCP profile to retrieve the evidence. The harness never scans the
operator's AgentsView archive and never copies authentication files.

Run the complete release gate with authenticated Claude Code and Codex CLIs:

```bash
make memory-e2e
```

The default uses `claude-sonnet-5` for Claude Code and `gpt-5.6-luna` for Codex,
both at medium reasoning effort. It runs the explicit decision, implicit
failure, later correction, and current-context exception three times per client.
Every historical run must call both `search_content` and `get_messages`, use the
expected evidence, and cite a resolvable session and message range. The
current-context case must answer without either history tool. All three attempts
must pass.

For a bounded diagnostic run, pass arguments through the Make variable:

```bash
make memory-e2e MEMORY_E2E_ARGS='--client codex --runs 1 --case explicit-decision'
```

The command consumes the caller's configured model quota. Each agent invocation
has a five-minute default timeout. Raw source and behavior JSONL, stderr, the
isolated database, and `aggregate-result.json` are written beneath an ignored
`.test-data-memory-e2e-<timestamp>` directory. Keep those artifacts local
because agent traces may contain environment context. A public verification
record must contain only revisions, versions, configured models, trace-reported
models when available, aggregate outcomes, latency, token totals, and known
limitations.

This gate measures native-client behavior on a synthetic local archive. It does
not replace the PostgreSQL contract suite, prove behavior for every model, or
publish results from a private archive. A private hosted-archive pilot remains a
separate deployment check whose prompts, traces, and findings stay outside the
repository.

## Comparing builds

`compare` asks Claude Code and Codex the history questions in
`scripts/memory-e2e/testdata/questions.json` against one or two AgentsView
builds and reports, per question, per set (`tune`, `heldout`), and in total,
each build's right answers, finished runs with no direct reads, failed runs,
median tool calls, and tokens:

```bash
make memory-e2e-compare MEMORY_E2E_COMPARE_ARGS='--build ./main-agentsview --build ./emptied-agentsview --runs 3 --set tune'
```

Use 3 runs on `tune` while editing tool descriptions or skills, and 10 runs on
`all` for a final comparison. The `heldout` questions rest on sessions no `tune`
question touches. With no `--build`, it builds the checkout.

Each build indexes the archive into its own scratch data directory, serves it,
and installs its own skills into a scratch project. Agents get the full MCP
profile plus their file and shell tools, and the build's `agentsview` comes
first on `PATH`. The prompt says the sessions are searchable in AgentsView and
names the archive's transcript directory. Codex runs with
`--ignore-user-config` and a scratch `CODEX_HOME` that holds only a link to the
caller's `auth.json`, so the caller's Codex and Claude Code instructions stay
out of every run. Only `CLAUDE.md` files in `--output` or the directories above
it still apply. Builds alternate which runs first on each attempt.

The prompt asks for a final line `ANSWER: value | value`. A run is right when
that line holds exactly the expected values, in order, ignoring case and
surrounding quotes, backticks, `#`, a list marker, a trailing `()`, and trailing
punctuation. Punctuation inside
a value counts: `idx_x` and `idx-x` differ.

A run has a direct read when any traced process other than the build's own
`agentsview` took bytes from a file in the archive or the build's session
database: a `cat`, a
`grep -c`, a script that prints only a number, `sqlite3`, or the client's own
file tools. Listing a directory or piping `agentsview` output is no read. The
harness traces each agent's process tree with `strace`, so `compare` needs
Linux, `strace` on `PATH`, and a `kernel.yama.ptrace_scope` that lets you trace
your own children; macOS and Windows users need a Linux host. It checks this
before any model runs. A read mapping counts as a read, so the count can run
high. The trace refuses io_uring setup, so clients read files with calls strace
shows. A run whose reads the trace can't show is unobserved and counts as
failed, never as read-free: a missing or empty log, a line for a protected file
that doesn't parse, or any io_uring submission. A crashed, timed-out,
answerless, or unobserved run is listed after the table.

`--archive` takes a home-shaped copy that holds only session data, with
transcripts in each agent's default location, such as `.claude/projects`,
`.codex/sessions`, `.hermes/profiles`, and `.t3/userdata/providers/antigravity`.
A read counts when it takes bytes from any file in the archive, whether or not
the build indexed it, from any file in the directory of a source the build
indexed, skipped, or failed on that a symlink leads out of the archive, or from
the build's own database. Those directories count whole, unrelated files
included. Copy in nothing you'd accept an agent reading directly.
`compare` refuses a build whose database is newer than the checkout running it, since
its source paths may decode differently. You make the copy and decide what it holds; the only check is that
it doesn't contain your own Claude Code or Codex config directory. `--questions`
takes a file shaped like the checked-in one. Artifacts, including
`compare-result.json`, go to a new `memory-e2e-*` temp directory, or to
`--output`, which must not exist yet. Each run's result is appended to `results.jsonl`
as it finishes, so a batch that fails or is interrupted keeps the runs it
finished.

To build the emptied-descriptions control, check out the build to compare in a
throwaway worktree, set every MCP tool's `Description` in `internal/mcp` to
`""`, build it, and pass that binary as the second `--build`.

See the
[2026-09-21 verification record](2026-09-21-agent-memory-verification.md) for
the first measured release-gate result and its limits.
