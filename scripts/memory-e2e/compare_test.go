package main

import (
	"context"
	"encoding/json/v2"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func writeQuestions(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "questions.json")
	require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
	return path
}

func TestLoadQuestions(t *testing.T) {
	path := writeQuestions(t, `[
		{"name": "a", "set": "tune", "prompt": "p", "expected": ["1"]},
		{"name": "b", "set": "heldout", "prompt": "p", "expected": ["2"]}
	]`)
	got, err := loadQuestions(path, "tune")
	require.NoError(t, err)
	assert.Equal(t, []question{{Name: "a", Set: "tune", Prompt: "p", Expected: []string{"1"}}}, got)
	got, err = loadQuestions(path, "all")
	require.NoError(t, err)
	assert.Len(t, got, 2)

	_, err = loadQuestions(writeQuestions(t, `[
		{"name": "a", "set": "tune", "prompt": "p", "expected": ["1"]},
		{"name": "a", "set": "heldout", "prompt": "p", "expected": ["2"]}
	]`), "all")
	require.ErrorContains(t, err, "duplicate question")

	_, err = loadQuestions(writeQuestions(t, `[{"name": "a", "set": "tune", "prompt": "p", "expected": []}]`), "all")
	require.ErrorContains(t, err, "no expected answer")

	_, err = loadQuestions(writeQuestions(t, `[
		{"name": "a", "set": "heldout", "prompt": "p", "expected": ["1"]},
		{"name": "b", "set": "held-out", "prompt": "p", "expected": ["2"]}
	]`), "heldout")
	require.ErrorContains(t, err, `question "b"`)

	for _, name := range []string{"", "../a", "a/b", ".."} {
		_, err = loadQuestions(writeQuestions(t, `[{"name": "`+name+`", "set": "tune", "prompt": "p", "expected": ["1"]}]`), "all")
		require.ErrorContains(t, err, "not a plain file name", name)
	}
}

// wholeWord matches want only when no letter or digit touches either side, so
// a short answer such as 37 can't match inside a longer number.
func wholeWord(want string) *regexp.Regexp {
	return regexp.MustCompile(`(?i)(^|[^[:alnum:]])` + regexp.QuoteMeta(want) + `($|[^[:alnum:]])`)
}

// Each answer must be in the sessions its question names, and held-out
// questions must rest on sessions no tuning question touches.
func TestCheckedInQuestionsMatchArchive(t *testing.T) {
	all, err := loadQuestions(filepath.Join("testdata", "questions.json"), "all")
	require.NoError(t, err)
	files := map[string]string{}
	require.NoError(t, filepath.WalkDir(filepath.Join("testdata", "archive"), func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		body, err := os.ReadFile(path)
		files[filepath.Base(path)] = strings.ToLower(string(body))
		return err
	}))
	sessionText := func(prefix string) string {
		for name, body := range files {
			if strings.Contains(name, prefix) {
				return body
			}
		}
		require.FailNow(t, "no archive file for session "+prefix)
		return ""
	}
	setOf := map[string]string{}
	for _, q := range all {
		require.NotEmpty(t, q.Sessions, q.Name)
		for _, want := range q.Expected {
			found := false
			for _, id := range q.Sessions {
				found = found || wholeWord(want).MatchString(sessionText(id))
			}
			assert.True(t, found, "%s: %q is in none of %v", q.Name, want, q.Sessions)
		}
		for _, id := range q.Sessions {
			if set, ok := setOf[id]; ok {
				assert.Equal(t, set, q.Set, "session %s is used by both sets", id)
			}
			setOf[id] = q.Set
		}
	}
}

func TestGradeRun(t *testing.T) {
	expected := []string{"7c1e4a92", "214"}
	identifier := []string{"idx_orders_customer_created"}
	call := []string{"fetchall"}
	tests := []struct {
		name     string
		answer   string
		want     bool
		expected []string
	}{
		{"right", "Found it.\nANSWER: 7c1e4a92 | 214", true, nil},
		{"spaced slots", "ANSWER:  7c1e4a92|214 ", true, nil},
		{"punctuation only", "ANSWER: `7C1E4A92` | #214.", true, nil},
		{"bold label", "**ANSWER:** 7c1e4a92 | 214", true, nil},
		{"list item", "- ANSWER: 7c1e4a92 | 214", true, nil},
		{"longer number", "ANSWER: 7c1e4a92 | 2140", false, nil},
		{"extra words", "ANSWER: 7c1e4a92 | PR 214", false, nil},
		{"wrong slot count", "ANSWER: 7c1e4a92", false, nil},
		{"missing line", "The session was 7c1e4a92 and it opened PR 214.", false, nil},
		{"last line wins", "ANSWER: 7c1e4a92 | 214\nCorrection:\nANSWER: 7c1e4a92 | 215", false, nil},
		{"last line wins when right", "ANSWER: 1 | 2\nANSWER: 7c1e4a92 | 214", true, nil},
		{"hyphens inside an identifier", "ANSWER: idx-orders-customer-created", false, identifier},
		{"spaces inside an identifier", "ANSWER: idx orders customer created", false, identifier},
		{"joined identifier", "ANSWER: idxorderscustomercreated", false, identifier},
		{"empty call parentheses", "ANSWER: `fetchall()`", true, call},
		{"call with arguments", "ANSWER: fetchall(1)", false, call},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			want := expected
			if tt.expected != nil {
				want = tt.expected
			}
			assert.Equal(t, tt.want, gradeRun(tt.answer, want))
		})
	}
}

func TestPrintReport(t *testing.T) {
	var out strings.Builder
	printReport(&out, compareReport{
		Builds: []buildInfo{{Label: "x"}, {Label: "y"}},
		Rows: []scopeRow{{Client: clientClaude, Scope: "total", Builds: []tally{
			{Runs: 3, Right: 1, NoDirectReads: 1, Failed: 1},
			{Runs: 1},
		}}},
	})
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")[4:]
	require.Len(t, lines, 2)
	assert.Equal(t, []string{"claude", "total", "x", "1/3", "1/2", "1"}, strings.Fields(lines[0])[:6])
	assert.Contains(t, lines[1], "y")
}

func TestTokensUsed(t *testing.T) {
	p := parsedTrace{InputTokens: 100, CacheReadTokens: 80, CacheWriteTokens: 15, OutputTokens: 20}
	assert.Equal(t, int64(215), tokensUsed(clientClaude, p))
	assert.Equal(t, int64(120), tokensUsed(clientCodex, p))
}

func TestProgressLineLeavesReadsUnknownForFailedRuns(t *testing.T) {
	failed := progressLine(attemptResult{Client: clientClaude, Question: "q", Attempt: 1, Build: "b", Failed: "agent: timeout\nafter 5m"})
	assert.Equal(t, "claude q run 1 b: wrong, direct reads unknown (agent: timeout after 5m)", failed)
	finished := progressLine(attemptResult{Client: clientClaude, Question: "q", Attempt: 1, Build: "b", Right: true})
	assert.Equal(t, "claude q run 1 b: right, direct reads yes", finished)
}

func TestPreflight(t *testing.T) {
	found := func(string) (string, error) { return "/usr/bin/strace", nil }
	writeLog := func(argv []string) error {
		return os.WriteFile(argv[slices.Index(argv, "-o")+1], []byte("1<true> read() = 1\n"), 0o600)
	}
	archive := resolvePath(t.TempDir())
	out := t.TempDir()
	clientDirs := []string{filepath.Join(t.TempDir(), ".claude")}

	err := preflight("darwin", found, writeLog, filepath.Join(t.TempDir(), "p.log"), archive, out, clientDirs)
	require.ErrorContains(t, err, "needs Linux")

	missing := func(string) (string, error) { return "", errors.New("not found") }
	err = preflight("linux", missing, writeLog, filepath.Join(t.TempDir(), "p.log"), archive, out, clientDirs)
	require.ErrorContains(t, err, "strace is not on PATH")

	failing := func([]string) error { return errors.New("ptrace denied") }
	err = preflight("linux", found, failing, filepath.Join(t.TempDir(), "p.log"), archive, out, clientDirs)
	require.ErrorContains(t, err, "cannot trace")

	silent := func([]string) error { return nil }
	err = preflight("linux", found, silent, filepath.Join(t.TempDir(), "p.log"), archive, out, clientDirs)
	require.ErrorContains(t, err, "no log")

	err = preflight("linux", found, writeLog, filepath.Join(t.TempDir(), "p.log"), archive, out,
		[]string{filepath.Join(archive, ".claude")})
	require.ErrorContains(t, err, "contains client config")

	link := filepath.Join(t.TempDir(), "link")
	require.NoError(t, os.Symlink(archive, link))
	for _, parent := range []string{archive, filepath.Join(archive, "nested"), link} {
		err = preflight("linux", found, writeLog, filepath.Join(t.TempDir(), "p.log"), archive, parent, clientDirs)
		require.ErrorContains(t, err, "inside --archive", parent)
	}
	for _, name := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(name, archive)
	}
	assert.Equal(t, archive, outputParent(""))
	assert.Equal(t, filepath.Join(archive, "nested"), outputParent(filepath.Join(archive, "nested", "out")))

	var probed []string
	log := filepath.Join(t.TempDir(), "p.log")
	record := func(argv []string) error { probed = argv; return writeLog(argv) }
	require.NoError(t, preflight("linux", found, record, log, archive, out, clientDirs))
	agent := []string{"claude", "-p", "question"}
	run := traceArgs(log, agent)
	assert.Equal(t, run[:len(run)-len(agent)], probed[:len(probed)-1])
	assert.Equal(t, "true", probed[len(probed)-1])
}

func TestSummarize(t *testing.T) {
	questions := []question{{Name: "a", Set: "tune"}, {Name: "b", Set: "heldout"}}
	runs := []attemptResult{
		{Client: clientClaude, Question: "a", Set: "tune", Build: "x", Right: true, NoDirectReads: true, Calls: 2, Tokens: 10},
		{Client: clientClaude, Question: "a", Set: "tune", Build: "x", Calls: 6, Tokens: 10},
		{Client: clientClaude, Question: "a", Set: "tune", Build: "x", Failed: "agent: timeout", Calls: 40, Tokens: 5},
		{Client: clientClaude, Question: "a", Set: "tune", Build: "x", Right: true, Failed: "trace: unreadable", Calls: 9, Tokens: 4},
		{Client: clientClaude, Question: "b", Set: "heldout", Build: "x", Right: true, Calls: 3, Tokens: 1},
		{Client: clientClaude, Question: "a", Set: "tune", Build: "y", Right: true, NoDirectReads: true, Calls: 1},
	}
	rows := summarize(runs, []string{"x", "y"}, []clientName{clientClaude}, questions)
	scopes := make([]string, 0, len(rows))
	for _, row := range rows {
		scopes = append(scopes, row.Scope)
	}
	assert.Equal(t, []string{"a", "b", "set tune", "set heldout", "total"}, scopes)
	assert.Equal(t, tally{Runs: 4, Right: 2, NoDirectReads: 1, Failed: 2, MedianCalls: 4, Tokens: 29}, rows[0].Builds[0])
	assert.Equal(t, tally{Runs: 1, Right: 1, NoDirectReads: 1, MedianCalls: 1}, rows[0].Builds[1])
	assert.Equal(t, tally{Runs: 5, Right: 3, NoDirectReads: 1, Failed: 2, MedianCalls: 3, Tokens: 30}, rows[4].Builds[0])
}

func TestBuildOrderAlternates(t *testing.T) {
	assert.Equal(t, []string{"a", "b"}, buildOrder([]string{"a", "b"}, 1))
	assert.Equal(t, []string{"b", "a"}, buildOrder([]string{"a", "b"}, 2))
}

func envValue(env []string, name string) (string, bool) {
	var value string
	found := false
	for _, kv := range env {
		if k, v, _ := strings.Cut(kv, "="); k == name {
			value, found = v, true
		}
	}
	return value, found
}

func TestSyncEnvPassesOnlyPath(t *testing.T) {
	base := []string{
		"PATH=/usr/bin", "HOME=/ambient/home", "AGENTSVIEW_DATA_DIR=/ambient/data",
		"CODEX_HOME=/x", "CLAUDE_CONFIG_DIR=/x", "T3CODE_HOME=/x", "XDG_DATA_HOME=/x",
	}
	env := syncEnv(base, "/archive", "/scratch/data", "/scratch")
	assert.ElementsMatch(t, []string{
		"PATH=/usr/bin", "HOME=/archive", "AGENTSVIEW_DATA_DIR=/scratch/data",
		"AGENTSVIEW_NO_DAEMON=1", "DO_NOT_TRACK=1",
		"XDG_CACHE_HOME=" + filepath.Join("/scratch", "cache"),
		"XDG_CONFIG_HOME=" + filepath.Join("/archive", ".config"),
	}, env)
}

func TestScratchEnvDropsAgentsViewSettings(t *testing.T) {
	base := []string{
		"PATH=/usr/bin", "HOME=/home/u", "AGENTSVIEW_REQUIRE_AUTH=1",
		"AGENTSVIEW_AUTH_TOKEN=secret", "AGENTSVIEW_MODE=serve", "AGENTSVIEW_DATA_DIR=/ambient/data",
	}
	env := scratchEnv(base, "AGENTSVIEW_DATA_DIR=/scratch/data", "DO_NOT_TRACK=1")
	assert.ElementsMatch(t, []string{
		"PATH=/usr/bin", "HOME=/home/u", "AGENTSVIEW_DATA_DIR=/scratch/data", "DO_NOT_TRACK=1",
	}, env)
}

func TestExecuteAgentDropsInheritedAgentsViewSettings(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs sh")
	}
	t.Setenv("AGENTSVIEW_MEMORY_SERVER", "http://ambient.invalid")
	t.Setenv("AGENTSVIEW_DATA_DIR", "/ambient/data")
	stdout, _, err := executeAgent(
		t.Context(), "", []string{"AGENTSVIEW_DATA_DIR=/scratch/data"},
		"sh", "-c", `printf '%s|%s' "$AGENTSVIEW_MEMORY_SERVER" "$AGENTSVIEW_DATA_DIR"`,
	)
	require.NoError(t, err)
	assert.Equal(t, "|/scratch/data", string(stdout))
}

func TestParseCompareConfigResolvesPaths(t *testing.T) {
	cfg, err := parseCompareConfig([]string{
		"--live", "--build", "main-agentsview", "--build", "../branch-agentsview", "--output", "out",
		"--archive", "home",
	})
	require.NoError(t, err)
	wd, err := os.Getwd()
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(wd, "out"), cfg.outputDir)
	assert.Equal(t, []string{filepath.Join(wd, "main-agentsview"), filepath.Join(filepath.Dir(wd), "branch-agentsview")}, cfg.builds)
	assert.Equal(t, filepath.Join(wd, "home"), cfg.archive)

	_, err = parseCompareConfig([]string{"--build", "a"})
	require.ErrorContains(t, err, "--live is required")
	_, err = parseCompareConfig([]string{"--live", "--build", "a", "--build", "b", "--build", "c"})
	require.ErrorContains(t, err, "at most twice")
	_, err = parseCompareConfig([]string{"--live", "--set", "other"})
	require.ErrorContains(t, err, "unknown --set")
	_, err = parseCompareConfig([]string{"--live", "typo", "--client", "codex", "--runs", "1"})
	require.ErrorContains(t, err, `"typo"`)
}

func TestRunAttemptsKeepsFinishedResultsWhenARunFails(t *testing.T) {
	dir := t.TempDir()
	cfg := compareConfig{outputDir: dir, runs: 2, parallel: 1}
	builds := []*buildEnv{{label: "b"}}
	questions := []question{{Name: "q", Set: "tune"}}
	run := func(_ context.Context, _ compareConfig, client clientName, q question, attempt int, b *buildEnv) (attemptResult, error) {
		if attempt == 2 {
			return attemptResult{}, errors.New("disk full")
		}
		return attemptResult{Client: client, Question: q.Name, Attempt: attempt, Build: b.label, Right: true}, nil
	}
	_, err := runAttempts(t.Context(), cfg, []clientName{clientClaude}, questions, builds, run)
	require.ErrorContains(t, err, "disk full")
	body, err := os.ReadFile(filepath.Join(dir, "results.jsonl"))
	require.NoError(t, err)
	lines := strings.Split(strings.TrimSpace(string(body)), "\n")
	require.Len(t, lines, 1)
	var got attemptResult
	require.NoError(t, json.Unmarshal([]byte(lines[0]), &got))
	assert.Equal(t, attemptResult{Client: clientClaude, Question: "q", Attempt: 1, Build: "b", Right: true}, got)
}

func TestNewBuildEnv(t *testing.T) {
	callerHome := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(callerHome, "auth.json"), []byte(`{"token":"t"}`), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(callerHome, "AGENTS.md"), []byte("Use AgentsView first."), 0o600))
	t.Setenv("CODEX_HOME", callerHome)

	t.Run("builds are separate", func(t *testing.T) {
		root := t.TempDir()
		require.NoError(t, os.Mkdir(filepath.Join(root, "build"), 0o700))
		var envs []*buildEnv
		for i, name := range []string{"main", "branch"} {
			bin := filepath.Join(root, name)
			require.NoError(t, os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o700))
			b, err := newBuildEnv(filepath.Join(root, "build", name), name, bin)
			require.NoError(t, err)
			b.server = &fixtureServer{url: "http://127.0.0.1:" + string(rune('1'+i))}
			envs = append(envs, b)

			target, err := filepath.EvalSymlinks(filepath.Join(b.binDir, "agentsview"))
			require.NoError(t, err)
			assert.Equal(t, resolvePath(bin), target)

			env := append([]string{"AGENTSVIEW_DATA_DIR=/ambient/data"}, agentEnv(b, "/usr/bin")...)
			path, _ := envValue(env, "PATH")
			assert.Equal(t, b.binDir, filepath.SplitList(path)[0])
			data, _ := envValue(env, "AGENTSVIEW_DATA_DIR")
			assert.Equal(t, b.dataDir, data)
		}
		assert.NotEqual(t, envs[0].dataDir, envs[1].dataDir)
		assert.NotEqual(t, envs[0].binDir, envs[1].binDir)
	})

	t.Run("refuses an existing directory", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "build")
		_, err := newBuildEnv(dir, "b", "/bin/true")
		require.NoError(t, err)
		_, err = newBuildEnv(dir, "b", "/bin/true")
		require.ErrorIs(t, err, os.ErrExist)
	})

	t.Run("hides the caller's Codex instructions", func(t *testing.T) {
		b, err := newBuildEnv(filepath.Join(t.TempDir(), "build"), "b", "/bin/true")
		require.NoError(t, err)
		b.server = &fixtureServer{url: "http://127.0.0.1:1"}
		codexHome, _ := envValue(agentEnv(b, "/usr/bin"), "CODEX_HOME")
		require.NotEmpty(t, codexHome, "agent env must set its own CODEX_HOME")
		assert.NotEqual(t, resolvePath(callerHome), resolvePath(codexHome))
		auth, err := os.ReadFile(filepath.Join(codexHome, "auth.json"))
		require.NoError(t, err, "the agent's CODEX_HOME must still carry the caller's sign-in")
		assert.JSONEq(t, `{"token":"t"}`, string(auth))
		assert.NoFileExists(t, filepath.Join(codexHome, "AGENTS.md"))
	})
}
