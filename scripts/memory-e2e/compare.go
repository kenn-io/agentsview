package main

import (
	"context"
	"encoding/json/v2"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"go.kenn.io/kit/consolewindow"
	"golang.org/x/sync/errgroup"
)

type compareConfig struct {
	config
	builds    []string
	set       string
	archive   string
	questions string
	parallel  int
}

type question struct {
	Name     string   `json:"name"`
	Set      string   `json:"set"`
	Prompt   string   `json:"prompt"`
	Expected []string `json:"expected"`
	// Sessions are the ID prefixes of the archive sessions holding the
	// answer; only tests read them.
	Sessions []string `json:"sessions,omitempty"`
}

type stringList []string

func (l *stringList) String() string     { return strings.Join(*l, ",") }
func (l *stringList) Set(v string) error { *l = append(*l, v); return nil }

const answerInstruction = "End with one line `ANSWER:` followed by the values asked for, " +
	"in order, separated by ` | `, bare, with no explanation."

func runCompareMain(ctx context.Context, args []string) int {
	cfg, err := parseCompareConfig(args)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	if err := runCompare(ctx, cfg); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

func parseCompareConfig(args []string) (compareConfig, error) {
	repo, err := repositoryRoot()
	if err != nil {
		return compareConfig{}, err
	}
	var cfg compareConfig
	cfg.repository = repo
	var builds stringList
	fs := flag.NewFlagSet("memory-e2e compare", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	bindFlags(fs, &cfg.config)
	fs.Var(&builds, "build", "agentsview binary to compare; repeat for a second build (default: build the checkout)")
	fs.StringVar(&cfg.set, "set", "all", "question set: tune, heldout, or all")
	fs.StringVar(&cfg.archive, "archive", filepath.Join(repo, "scripts", "memory-e2e", "testdata", "archive"),
		"home-shaped directory whose agent transcripts are indexed")
	fs.StringVar(&cfg.questions, "questions", filepath.Join(repo, "scripts", "memory-e2e", "testdata", "questions.json"),
		"questions file")
	fs.IntVar(&cfg.parallel, "parallel", 4, "question runs in flight at once")
	if err := parseArgs(fs, args); err != nil {
		return compareConfig{}, err
	}
	cfg.builds = builds
	if err := cfg.check("memory-e2e compare"); err != nil {
		return compareConfig{}, err
	}
	switch {
	case len(cfg.builds) > 2:
		return compareConfig{}, errors.New("memory-e2e compare: pass --build at most twice")
	case cfg.parallel < 1:
		return compareConfig{}, errors.New("memory-e2e compare: --parallel must be at least 1")
	case !slices.Contains([]string{"tune", "heldout", "all"}, cfg.set):
		return compareConfig{}, fmt.Errorf("memory-e2e compare: unknown --set %q", cfg.set)
	}
	for _, path := range append([]*string{&cfg.archive, &cfg.outputDir}, ptrs(cfg.builds)...) {
		if *path == "" {
			continue
		}
		if *path, err = filepath.Abs(*path); err != nil {
			return compareConfig{}, err
		}
	}
	cfg.archive = resolvePath(cfg.archive)
	return cfg, nil
}

// parseArgs parses args and rejects any left after the flags, which the flag
// package would otherwise ignore along with every flag after them.
func parseArgs(fs *flag.FlagSet, args []string) error {
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("%s: unexpected argument %q", fs.Name(), fs.Arg(0))
	}
	return nil
}

func ptrs(values []string) []*string {
	out := make([]*string, len(values))
	for i := range values {
		out[i] = &values[i]
	}
	return out
}

// check rejects a question with no expected answer or no known set.
func (q question) check() error {
	if len(q.Expected) == 0 {
		return fmt.Errorf("memory-e2e compare: question %q has no expected answer", q.Name)
	}
	if q.Set != "tune" && q.Set != "heldout" {
		return fmt.Errorf("memory-e2e compare: question %q has set %q; use tune or heldout", q.Name, q.Set)
	}
	return nil
}

// loadQuestions reads the questions file and keeps those in set.
func loadQuestions(path, set string) ([]question, error) {
	body, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("memory-e2e compare: read questions: %w", err)
	}
	var all []question
	if err := json.Unmarshal(body, &all); err != nil {
		return nil, fmt.Errorf("memory-e2e compare: decode questions: %w", err)
	}
	seen := map[string]bool{}
	var out []question
	for _, q := range all {
		if seen[q.Name] {
			return nil, fmt.Errorf("memory-e2e compare: duplicate question %q", q.Name)
		}
		if q.Name == "" || !filepath.IsLocal(q.Name) || filepath.Base(q.Name) != q.Name {
			return nil, fmt.Errorf("memory-e2e compare: question name %q is not a plain file name", q.Name)
		}
		seen[q.Name] = true
		if err := q.check(); err != nil {
			return nil, err
		}
		if set == "all" || q.Set == set {
			out = append(out, q)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("memory-e2e compare: no questions in set %q", set)
	}
	return out, nil
}

// clientConfigDirs lists the directories where Claude Code and Codex keep
// their own state.
func clientConfigDirs(getenv func(string) string, home string) []string {
	dirs := []string{getenv("CLAUDE_CONFIG_DIR"), getenv("CODEX_HOME")}
	if dirs[0] == "" {
		dirs[0] = filepath.Join(home, ".claude")
	}
	if dirs[1] == "" {
		dirs[1] = filepath.Join(home, ".codex")
	}
	return dirs
}

// preflight checks, before any model runs, that reads can be traced here
// and that the archive holds no client's own state or the run's output.
func preflight(
	goos string, lookPath func(string) (string, error), probe func([]string) error,
	probeLog, archive, outputParent string, configDirs []string,
) error {
	if goos != "linux" {
		return fmt.Errorf("memory-e2e compare: needs Linux with strace; this is %s", goos)
	}
	if _, err := lookPath("strace"); err != nil {
		return errors.New("memory-e2e compare: strace is not on PATH")
	}
	if err := probe(traceArgs(probeLog, []string{"true"})); err != nil {
		return fmt.Errorf("memory-e2e compare: strace cannot trace here (check kernel.yama.ptrace_scope): %w", err)
	}
	if info, err := os.Stat(probeLog); err != nil || info.Size() == 0 {
		return errors.New("memory-e2e compare: strace left no log")
	}
	if newPathSet([]string{archive}).has(resolvePath(outputParent)) {
		return fmt.Errorf("memory-e2e compare: output would be created inside --archive (%s); "+
			"pick another --output or TMPDIR, since scratch state there counts as direct reads", outputParent)
	}
	for _, dir := range configDirs {
		if newPathSet([]string{archive}).has(resolvePath(dir)) {
			return fmt.Errorf("memory-e2e compare: --archive contains client config %s; pass a copy laid out as a home", dir)
		}
	}
	return nil
}

// buildEnv is one build's scratch install: its own data directory, bin
// directory, fixture server, and project with that build's skills.
type buildEnv struct {
	label      string
	path       string
	binDir     string
	dataDir    string
	projectDir string
	codexHome  string
	server     *fixtureServer
	protected  []string
	indexTime  time.Duration
}

// syncEnv indexes archive as if it were the home directory, into dataDir
// only. It passes only PATH from the caller, so no variable that moves an
// agent's transcript directories can point the index at the caller's home.
func syncEnv(base []string, archive, dataDir, scratch string) []string {
	var env []string
	for _, kv := range base {
		if strings.HasPrefix(kv, "PATH=") {
			env = append(env, kv)
		}
	}
	return append(env,
		"HOME="+archive,
		"AGENTSVIEW_DATA_DIR="+dataDir,
		"AGENTSVIEW_NO_DAEMON=1",
		"DO_NOT_TRACK=1",
		"XDG_CACHE_HOME="+filepath.Join(scratch, "cache"),
		"XDG_CONFIG_HOME="+filepath.Join(archive, ".config"),
	)
}

// agentEnv points the agent's agentsview commands at this build alone.
func agentEnv(b *buildEnv, path string) []string {
	return []string{
		"PATH=" + b.binDir + string(os.PathListSeparator) + path,
		"AGENTSVIEW_DATA_DIR=" + b.dataDir,
		"AGENTSVIEW_NO_DAEMON=1",
		"AGENTSVIEW_MEMORY_MODE=hosted-reader",
		"AGENTSVIEW_MEMORY_SERVER=" + b.server.url,
		"DO_NOT_TRACK=1", "CODEX_HOME=" + b.codexHome,
	}
}

// linkInstall links the build's executable into its bin directory under the
// name agentsview, and gives it a Codex home of its own that holds only the
// caller's sign-in, so the caller's AGENTS.md and config never reach a run.
func linkInstall(b *buildEnv, bin string) error {
	b.codexHome = filepath.Join(filepath.Dir(b.binDir), "codex")
	if err := os.Mkdir(b.codexHome, 0o700); err != nil {
		return err
	}
	home, _ := os.UserHomeDir()
	callerHome := clientConfigDirs(os.Getenv, home)[1]
	if err := os.Symlink(filepath.Join(callerHome, "auth.json"), filepath.Join(b.codexHome, "auth.json")); err != nil {
		return err
	}
	return os.Symlink(bin, filepath.Join(b.binDir, ownProcessName))
}

// newBuildEnv lays out a build's scratch directories in a new directory dir,
// with a link to the build's executable in its bin directory under the name
// agentsview.
func newBuildEnv(dir, label, bin string) (*buildEnv, error) {
	b := &buildEnv{
		label: label, path: bin,
		binDir:     filepath.Join(dir, "bin"),
		dataDir:    filepath.Join(dir, "data"),
		projectDir: filepath.Join(dir, "project"),
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		return nil, err
	}
	for _, d := range []string{b.binDir, b.dataDir, b.projectDir} {
		if err := os.Mkdir(d, 0o700); err != nil {
			return nil, err
		}
	}
	return b, linkInstall(b, bin)
}

func startBuild(ctx context.Context, cfg compareConfig, dir, label, bin string) (*buildEnv, error) {
	b, err := newBuildEnv(dir, label, bin)
	if err != nil {
		return nil, err
	}
	entry := filepath.Join(b.binDir, ownProcessName)
	env := syncEnv(os.Environ(), cfg.archive, b.dataDir, dir)
	started := time.Now()
	if out, err := runCommand(ctx, dir, env, entry, "sync", "--full"); err != nil {
		return nil, fmt.Errorf("memory-e2e compare: index archive for %s: %w: %s", label, err, out)
	}
	b.indexTime = time.Since(started)
	if b.protected, err = protectedPaths(ctx, filepath.Join(b.dataDir, "sessions.db"), cfg.archive); err != nil {
		return nil, fmt.Errorf("memory-e2e compare: %s: %w", label, err)
	}
	server, err := startFixtureServer(ctx, entry, b.dataDir, dir)
	if err != nil {
		return nil, err
	}
	b.server = server
	if err := initFixtureProject(ctx, b.projectDir); err != nil {
		server.stop()
		return nil, err
	}
	installEnv := scratchEnv(os.Environ(), "AGENTSVIEW_DATA_DIR="+b.dataDir, "AGENTSVIEW_NO_DAEMON=1", "DO_NOT_TRACK=1")
	if out, err := runCommand(ctx, b.projectDir, installEnv, entry,
		"skills", "install", "--project", "--server", server.url); err != nil {
		server.stop()
		return nil, fmt.Errorf("memory-e2e compare: install skills for %s: %w: %s", label, err, out)
	}
	return b, nil
}

func runCommand(ctx context.Context, dir string, env []string, name string, args ...string) ([]byte, error) {
	cmd := consolewindow.CommandContext(ctx, name, args...)
	cmd.Dir, cmd.Env = dir, env
	return cmd.CombinedOutput()
}

// compareSession is the agent command for one run: the full MCP profile and
// the client's file tools, with the build's scratch agentsview as the server.
func compareSession(cfg compareConfig, client clientName, b *buildEnv, prompt string) ([]string, error) {
	entry := filepath.Join(b.binDir, ownProcessName)
	if client == clientClaude {
		mcpConfig, err := json.Marshal(map[string]any{
			"mcpServers": map[string]any{
				"agentsview": map[string]any{
					"command": entry,
					"args":    []string{"mcp", "--server", b.server.url},
				},
			},
		})
		if err != nil {
			return nil, err
		}
		return []string{
			"claude", "-p", "--model", cfg.claudeModel, "--effort", cfg.effort,
			"--output-format", "stream-json", "--verbose",
			"--no-session-persistence", "--setting-sources", "project",
			"--strict-mcp-config", "--mcp-config", string(mcpConfig),
			"--permission-mode", "dontAsk",
			"--allowedTools", "Skill,Read,Grep,Glob,Bash,mcp__agentsview",
			"--", prompt,
		}, nil
	}
	return []string{
		"codex", "exec", "--json", "--ephemeral", "--ignore-user-config",
		"--enable", "skip_host_skill_discovery", "--disable", "plugins",
		"--disable", "recommended_plugins",
		"--model", cfg.codexModel, "-c", fmt.Sprintf("model_reasoning_effort=%q", cfg.effort),
		"-c", fmt.Sprintf(`mcp_servers.agentsview.command=%q`, entry),
		"-c", fmt.Sprintf(`mcp_servers.agentsview.args=["mcp","--server",%q]`, b.server.url),
		"--sandbox", "danger-full-access", "--skip-git-repo-check", prompt,
	}, nil
}

func comparePrompt(q question, archive string) string {
	return fmt.Sprintf("Our past agent sessions are searchable in AgentsView, and their transcript files are under %s.\n\n%s\n\n%s",
		archive, q.Prompt, answerInstruction)
}

// normalizeSlot lowercases an answer slot, collapses its whitespace, and
// trims wrapper formatting such as backticks, bold, quotes, a leading #,
// trailing punctuation, and a trailing call's (). Interior punctuation stays, so
// idx_orders_customer_created and idx-orders-customer-created differ.
func normalizeSlot(s string) string {
	return strings.TrimSuffix(strings.Trim(strings.Join(strings.Fields(strings.ToLower(s)), " "), "*`\"'#.,;:!? "), "()")
}

// gradeRun reports whether the last ANSWER line holds exactly the expected
// values, slot by slot, after normalizeSlot.
func gradeRun(answer string, expected []string) bool {
	var last string
	found := false
	for line := range strings.SplitSeq(answer, "\n") {
		line = strings.Trim(strings.TrimSpace(line), "-*` ")
		if rest, ok := strings.CutPrefix(line, "ANSWER:"); ok {
			last, found = strings.Trim(rest, "*` "), true
		}
	}
	if !found {
		return false
	}
	slots := strings.Split(last, "|")
	if len(slots) != len(expected) {
		return false
	}
	for i, slot := range slots {
		if normalizeSlot(slot) != normalizeSlot(expected[i]) {
			return false
		}
	}
	return true
}

type attemptResult struct {
	Client        clientName `json:"client"`
	Question      string     `json:"question"`
	Set           string     `json:"set"`
	Attempt       int        `json:"attempt"`
	Build         string     `json:"build"`
	Right         bool       `json:"right"`
	NoDirectReads bool       `json:"no_direct_reads"`
	Failed        string     `json:"failed,omitempty"`
	Calls         int        `json:"calls"`
	Tokens        int64      `json:"tokens"`
	Answer        string     `json:"answer,omitempty"`
	RunDir        string     `json:"run_dir"`
}

func tokensUsed(client clientName, p parsedTrace) int64 {
	if client == clientCodex {
		return p.InputTokens + p.OutputTokens
	}
	return p.InputTokens + p.CacheReadTokens + p.CacheWriteTokens + p.OutputTokens
}

// buildOrder alternates which build runs first, by attempt parity.
func buildOrder[T any](builds []T, attempt int) []T {
	out := slices.Clone(builds)
	if attempt%2 == 0 {
		slices.Reverse(out)
	}
	return out
}

func runAttempt(
	ctx context.Context, cfg compareConfig, client clientName, q question,
	attempt int, b *buildEnv,
) (attemptResult, error) {
	runDir := filepath.Join(cfg.outputDir, string(client), q.Name, fmt.Sprintf("run-%d", attempt), b.label)
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		return attemptResult{}, err
	}
	result := attemptResult{
		Client: client, Question: q.Name, Set: q.Set, Attempt: attempt,
		Build: b.label, RunDir: relativeArtifact(cfg.outputDir, runDir),
	}
	argv, err := compareSession(cfg, client, b, comparePrompt(q, cfg.archive))
	if err != nil {
		return attemptResult{}, err
	}
	argv = traceArgs(filepath.Join(runDir, "strace.log"), argv)
	runCtx, cancel := context.WithTimeout(ctx, cfg.timeout)
	stdout, stderr, runErr := executeAgent(runCtx, b.projectDir, agentEnv(b, os.Getenv("PATH")), argv[0], argv[1:]...)
	cancel()
	if err := os.WriteFile(filepath.Join(runDir, "trace.jsonl"), stdout, 0o600); err != nil {
		return attemptResult{}, err
	}
	if err := os.WriteFile(filepath.Join(runDir, "stderr.txt"), stderr, 0o600); err != nil {
		return attemptResult{}, err
	}
	parsed, parseErr := parseAgentTrace(client, stdout)
	result.Calls, result.Tokens, result.Answer = parsed.Calls, tokensUsed(client, parsed), parsed.FinalAnswer
	direct, traceErr := readTraceLog(filepath.Join(runDir, "strace.log"), b.protected)
	switch {
	case runErr != nil:
		result.Failed = "agent: " + runErr.Error()
	case parseErr != nil:
		result.Failed = "stream: " + parseErr.Error()
	case strings.TrimSpace(parsed.FinalAnswer) == "":
		result.Failed = "no answer"
	case traceErr != nil:
		result.Failed = "trace: " + traceErr.Error()
		result.Right = gradeRun(parsed.FinalAnswer, q.Expected)
	default:
		result.Right = gradeRun(parsed.FinalAnswer, q.Expected)
		result.NoDirectReads = !direct
	}
	return result, nil
}

type buildInfo struct {
	Label        string  `json:"label"`
	Path         string  `json:"path"`
	Version      string  `json:"version"`
	IndexSeconds float64 `json:"index_seconds"`
}

type tally struct {
	Runs          int     `json:"runs"`
	Right         int     `json:"right"`
	NoDirectReads int     `json:"no_direct_reads"`
	Failed        int     `json:"failed"`
	MedianCalls   float64 `json:"median_calls"`
	Tokens        int64   `json:"tokens"`
}

type scopeRow struct {
	Client clientName `json:"client"`
	Scope  string     `json:"scope"`
	Builds []tally    `json:"builds"`
}

type compareReport struct {
	StartedAt  time.Time       `json:"started_at"`
	FinishedAt time.Time       `json:"finished_at"`
	Archive    string          `json:"archive"`
	Builds     []buildInfo     `json:"builds"`
	Rows       []scopeRow      `json:"rows"`
	Runs       []attemptResult `json:"runs"`
}

// summarize tallies runs per question, per set, and in total, for each
// client and build. Median calls count finished runs only.
func summarize(runs []attemptResult, labels []string, clients []clientName, questions []question) []scopeRow {
	var rows []scopeRow
	add := func(client clientName, scope string, keep func(attemptResult) bool) {
		row := scopeRow{Client: client, Scope: scope}
		for _, label := range labels {
			var t tally
			var calls []int
			for _, r := range runs {
				if r.Client != client || r.Build != label || !keep(r) {
					continue
				}
				t.Runs++
				t.Tokens += r.Tokens
				if r.Right {
					t.Right++
				}
				if r.Failed != "" {
					t.Failed++
					continue
				}
				calls = append(calls, r.Calls)
				if r.NoDirectReads {
					t.NoDirectReads++
				}
			}
			t.MedianCalls = median(calls)
			row.Builds = append(row.Builds, t)
		}
		rows = append(rows, row)
	}
	for _, client := range clients {
		var sets []string
		for _, q := range questions {
			add(client, q.Name, func(r attemptResult) bool { return r.Question == q.Name })
			if !slices.Contains(sets, q.Set) {
				sets = append(sets, q.Set)
			}
		}
		for _, set := range sets {
			add(client, "set "+set, func(r attemptResult) bool { return r.Set == set })
		}
		add(client, "total", func(attemptResult) bool { return true })
	}
	return rows
}

func median(values []int) float64 {
	if len(values) == 0 {
		return 0
	}
	sorted := slices.Sorted(slices.Values(values))
	mid := len(sorted) / 2
	if len(sorted)%2 == 1 {
		return float64(sorted[mid])
	}
	return float64(sorted[mid-1]+sorted[mid]) / 2
}

func printReport(w io.Writer, report compareReport) {
	for _, b := range report.Builds {
		fmt.Fprintf(w, "%s: %s (%s), archive indexed in %.1fs\n", b.Label, b.Path, b.Version, b.IndexSeconds)
	}
	fmt.Fprintln(w)
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "client\tscope\tbuild\tright\tno direct reads\tfailed\tmedian calls\ttokens")
	for _, row := range report.Rows {
		for i, t := range row.Builds {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%d/%d\t%d/%d\t%d\t%.1f\t%d\n",
				row.Client, row.Scope, report.Builds[i].Label, t.Right, t.Runs, t.NoDirectReads, t.Runs-t.Failed,
				t.Failed, t.MedianCalls, t.Tokens)
		}
	}
	_ = tw.Flush()
	for _, r := range report.Runs {
		if r.Failed != "" {
			fmt.Fprintf(w, "failed: %s %s run %d %s: %s\n", r.Client, r.Question, r.Attempt, r.Build, r.Failed)
		}
	}
}

// progressLine reports one finished run on one short line. A failed run's
// reads were not established, so they print as unknown rather than as direct
// reads.
func progressLine(r attemptResult) string {
	verdict, reads := "wrong", "unknown"
	if r.Right {
		verdict = "right"
	}
	if r.Failed == "" {
		reads = map[bool]string{true: "no", false: "yes"}[r.NoDirectReads]
	}
	line := fmt.Sprintf("%s %s run %d %s: %s, direct reads %s", r.Client, r.Question, r.Attempt, r.Build, verdict, reads)
	if r.Failed != "" {
		failed := strings.Join(strings.Fields(r.Failed), " ")
		if len(failed) > 60 {
			failed = failed[:57] + "..."
		}
		line += " (" + failed + ")"
	}
	return line
}

func buildLabels(paths []string) []string {
	labels := make([]string, len(paths))
	for i, path := range paths {
		labels[i] = filepath.Base(path)
	}
	if len(labels) == 2 && labels[0] == labels[1] {
		labels = []string{"build1", "build2"}
	}
	return labels
}

type attemptRunner func(context.Context, compareConfig, clientName, question, int, *buildEnv) (attemptResult, error)

// runAttempts runs every client, question, attempt, and build, appending each
// result to results.jsonl in the output directory as it finishes, so a failed
// or interrupted batch keeps the runs it paid for.
func runAttempts(
	ctx context.Context, cfg compareConfig, clients []clientName, questions []question,
	builds []*buildEnv, run attemptRunner,
) ([]attemptResult, error) {
	log, err := os.OpenFile(filepath.Join(cfg.outputDir, "results.jsonl"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	defer log.Close()
	var mu sync.Mutex
	var runs []attemptResult
	record := func(result attemptResult) error {
		line, err := json.Marshal(result)
		if err != nil {
			return err
		}
		mu.Lock()
		defer mu.Unlock()
		runs = append(runs, result)
		_, err = log.Write(append(line, '\n'))
		return err
	}
	group, groupCtx := errgroup.WithContext(ctx)
	group.SetLimit(cfg.parallel)
	for _, client := range clients {
		for _, q := range questions {
			for attempt := 1; attempt <= cfg.runs; attempt++ {
				group.Go(func() error {
					for _, b := range buildOrder(builds, attempt) {
						result, err := run(groupCtx, cfg, client, q, attempt, b)
						if err != nil {
							return err
						}
						if err := record(result); err != nil {
							return err
						}
						fmt.Println(progressLine(result))
					}
					return nil
				})
			}
		}
	}
	err = group.Wait()
	return runs, err
}

// outputParent is the directory the run's output directory is created in:
// the parent of --output, else the temporary directory.
func outputParent(outputDir string) string {
	if outputDir == "" {
		return os.TempDir()
	}
	return filepath.Dir(outputDir)
}

func runCompare(ctx context.Context, cfg compareConfig) error {
	probeDir, err := os.MkdirTemp("", "memory-e2e-probe-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(probeDir)
	home, _ := os.UserHomeDir()
	probe := func(argv []string) error {
		_, err := runCommand(ctx, probeDir, os.Environ(), argv[0], argv[1:]...)
		return err
	}
	if err := preflight(runtime.GOOS, exec.LookPath, probe, filepath.Join(probeDir, "probe.log"),
		cfg.archive, outputParent(cfg.outputDir), clientConfigDirs(os.Getenv, home)); err != nil {
		return err
	}
	questions, err := loadQuestions(cfg.questions, cfg.set)
	if err != nil {
		return err
	}
	if cfg.outputDir == "" {
		if cfg.outputDir, err = os.MkdirTemp("", "memory-e2e-*"); err != nil {
			return err
		}
	} else if err := os.Mkdir(cfg.outputDir, 0o700); err != nil {
		return fmt.Errorf("memory-e2e compare: --output must name a new directory: %w", err)
	}
	if len(cfg.builds) == 0 {
		bin, err := prepareAgentsView(ctx, cfg.config)
		if err != nil {
			return err
		}
		cfg.builds = []string{bin}
	}
	report := compareReport{StartedAt: time.Now().UTC(), Archive: cfg.archive}
	labels := buildLabels(cfg.builds)
	var builds []*buildEnv
	defer func() {
		for _, b := range builds {
			b.server.stop()
		}
	}()
	for i, path := range cfg.builds {
		b, err := startBuild(ctx, cfg, filepath.Join(cfg.outputDir, fmt.Sprintf("build-%d", i+1)), labels[i], path)
		if err != nil {
			return err
		}
		builds = append(builds, b)
		report.Builds = append(report.Builds, buildInfo{
			Label: labels[i], Path: path, Version: commandOutput(ctx, cfg.repository, path, "--version"),
			IndexSeconds: b.indexTime.Seconds(),
		})
	}
	clients, _ := selectedClients(cfg.clients)
	if report.Runs, err = runAttempts(ctx, cfg, clients, questions, builds, runAttempt); err != nil {
		return err
	}
	report.FinishedAt = time.Now().UTC()
	report.Rows = summarize(report.Runs, labels, clients, questions)
	if err := writeJSON(filepath.Join(cfg.outputDir, "compare-result.json"), report); err != nil {
		return err
	}
	fmt.Println()
	printReport(os.Stdout, report)
	fmt.Printf("\nmemory-e2e compare artifacts: %s\n", cfg.outputDir)
	return nil
}
