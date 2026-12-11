package main

import (
	"context"
	"encoding/json/v2"
	"errors"
	"os"
	"path/filepath"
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

	for _, name := range []string{"", "../a", "a/b", ".."} {
		_, err = loadQuestions(writeQuestions(t, `[{"name": "`+name+`", "set": "tune", "prompt": "p", "expected": ["1"]}]`), "all")
		require.ErrorContains(t, err, "not a plain file name", name)
	}
}

func TestCheckedInQuestionsLoad(t *testing.T) {
	tune, err := loadQuestions(filepath.Join("testdata", "questions.json"), "tune")
	require.NoError(t, err)
	heldout, err := loadQuestions(filepath.Join("testdata", "questions.json"), "heldout")
	require.NoError(t, err)
	assert.Len(t, tune, 12)
	assert.Len(t, heldout, 8)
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
				found = found || strings.Contains(sessionText(id), strings.ToLower(want))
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
	tests := []struct {
		name   string
		answer string
		want   bool
	}{
		{"right", "Found it.\nANSWER: 7c1e4a92 | 214", true},
		{"spaced slots", "ANSWER:  7c1e4a92|214 ", true},
		{"punctuation only", "ANSWER: `7C1E4A92` | #214.", true},
		{"bold label", "**ANSWER:** 7c1e4a92 | 214", true},
		{"list item", "- ANSWER: 7c1e4a92 | 214", true},
		{"longer number", "ANSWER: 7c1e4a92 | 2140", false},
		{"negated", "ANSWER: 7c1e4a92 | not PR 214", false},
		{"extra words", "ANSWER: 7c1e4a92 | PR 214", false},
		{"wrong slot count", "ANSWER: 7c1e4a92", false},
		{"missing line", "The session was 7c1e4a92 and it opened PR 214.", false},
		{"last line wins", "ANSWER: 7c1e4a92 | 214\nCorrection:\nANSWER: 7c1e4a92 | 215", false},
		{"last line wins when right", "ANSWER: 1 | 2\nANSWER: 7c1e4a92 | 214", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, gradeRun(tt.answer, expected))
		})
	}
}

func TestGradeRunKeepsIdentifierPunctuation(t *testing.T) {
	expected := []string{"idx_orders_customer_created"}
	assert.True(t, gradeRun("ANSWER: `idx_orders_customer_created`.", expected))
	assert.True(t, gradeRun("ANSWER: **IDX_ORDERS_CUSTOMER_CREATED**", expected))
	assert.False(t, gradeRun("ANSWER: idx-orders-customer-created", expected))
	assert.False(t, gradeRun("ANSWER: idx orders customer created", expected))
	assert.False(t, gradeRun("ANSWER: idxorderscustomercreated", expected))
}

func TestGradeRunTrimsCallParentheses(t *testing.T) {
	assert.True(t, gradeRun("ANSWER: `fetchall()`", []string{"fetchall"}))
	assert.False(t, gradeRun("ANSWER: fetchall(1)", []string{"fetchall"}))
}

func TestPrintReportRatesReadsOverFinishedRuns(t *testing.T) {
	var out strings.Builder
	printReport(&out, compareReport{
		Builds: []buildInfo{{Label: "x"}},
		Rows: []scopeRow{{Client: clientClaude, Scope: "total", Builds: []tally{
			{Runs: 3, Right: 1, NoDirectReads: 1, Failed: 1},
		}}},
	})
	fields := strings.Fields(strings.Split(out.String(), "\n")[3])
	assert.Equal(t, []string{"claude", "total", "1/3", "1/2", "1"}, fields[:5])
}

func TestPreflight(t *testing.T) {
	found := func(string) (string, error) { return "/usr/bin/strace", nil }
	writeLog := func(argv []string) error {
		return os.WriteFile(argv[slices.Index(argv, "-o")+1], []byte("1<true> read() = 1\n"), 0o600)
	}
	archive := t.TempDir()
	clientDirs := []string{filepath.Join(t.TempDir(), ".claude")}

	err := preflight("darwin", found, writeLog, filepath.Join(t.TempDir(), "p.log"), archive, clientDirs)
	require.ErrorContains(t, err, "needs Linux")

	missing := func(string) (string, error) { return "", errors.New("not found") }
	err = preflight("linux", missing, writeLog, filepath.Join(t.TempDir(), "p.log"), archive, clientDirs)
	require.ErrorContains(t, err, "strace is not on PATH")

	failing := func([]string) error { return errors.New("ptrace denied") }
	err = preflight("linux", found, failing, filepath.Join(t.TempDir(), "p.log"), archive, clientDirs)
	require.ErrorContains(t, err, "cannot trace")

	silent := func([]string) error { return nil }
	err = preflight("linux", found, silent, filepath.Join(t.TempDir(), "p.log"), archive, clientDirs)
	require.ErrorContains(t, err, "no log")

	err = preflight("linux", found, writeLog, filepath.Join(t.TempDir(), "p.log"), archive,
		[]string{filepath.Join(archive, ".claude")})
	require.ErrorContains(t, err, "contains client config")

	var probed []string
	log := filepath.Join(t.TempDir(), "p.log")
	record := func(argv []string) error { probed = argv; return writeLog(argv) }
	require.NoError(t, preflight("linux", found, record, log, archive, clientDirs))
	agent := []string{"claude", "-p", "question"}
	run := traceArgs(log, agent)
	assert.Equal(t, run[:len(run)-len(agent)], probed[:len(probed)-1])
	assert.Equal(t, "true", probed[len(probed)-1])
}

func TestClientConfigDirs(t *testing.T) {
	env := map[string]string{"CODEX_HOME": "/opt/codex"}
	got := clientConfigDirs(func(k string) string { return env[k] }, "/home/u")
	assert.Equal(t, []string{"/home/u/.claude", "/opt/codex"}, got)
}

func TestParseRealTraces(t *testing.T) {
	claude, err := os.ReadFile(filepath.Join("testdata", "traces", "claude.jsonl"))
	require.NoError(t, err)
	got, err := parseAgentTrace(clientClaude, claude)
	require.NoError(t, err)
	assert.Equal(t, 5, got.Calls)
	assert.True(t, gradeRun(got.FinalAnswer, []string{"7c1e4a92", "214"}))
	assert.Equal(t, int64(388608), tokensUsed(clientClaude, got))

	codex, err := os.ReadFile(filepath.Join("testdata", "traces", "codex.jsonl"))
	require.NoError(t, err)
	got, err = parseAgentTrace(clientCodex, codex)
	require.NoError(t, err)
	assert.Equal(t, 3, got.Calls)
	assert.True(t, gradeRun(got.FinalAnswer, []string{"7c1e4a92", "214"}))
	assert.Equal(t, int64(123736), tokensUsed(clientCodex, got))
}

func TestSummarize(t *testing.T) {
	questions := []question{{Name: "a", Set: "tune"}, {Name: "b", Set: "heldout"}}
	runs := []attemptResult{
		{Client: clientClaude, Question: "a", Set: "tune", Build: "x", Right: true, NoDirectReads: true, Calls: 2, Tokens: 10},
		{Client: clientClaude, Question: "a", Set: "tune", Build: "x", Calls: 6, Tokens: 10},
		{Client: clientClaude, Question: "a", Set: "tune", Build: "x", Failed: "agent: timeout", Calls: 40, Tokens: 5},
		{Client: clientClaude, Question: "b", Set: "heldout", Build: "x", Right: true, Calls: 3, Tokens: 1},
		{Client: clientClaude, Question: "a", Set: "tune", Build: "y", Right: true, NoDirectReads: true, Calls: 1},
	}
	rows := summarize(runs, []string{"x", "y"}, []clientName{clientClaude}, questions)
	scopes := make([]string, 0, len(rows))
	for _, row := range rows {
		scopes = append(scopes, row.Scope)
	}
	assert.Equal(t, []string{"a", "b", "set tune", "set heldout", "total"}, scopes)
	assert.Equal(t, tally{Runs: 3, Right: 1, NoDirectReads: 1, Failed: 1, MedianCalls: 4, Tokens: 25}, rows[0].Builds[0])
	assert.Equal(t, tally{Runs: 1, Right: 1, NoDirectReads: 1, MedianCalls: 1}, rows[0].Builds[1])
	assert.Equal(t, tally{Runs: 4, Right: 2, NoDirectReads: 1, Failed: 1, MedianCalls: 3, Tokens: 26}, rows[4].Builds[0])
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
		"PATH=/usr/bin", "HOME=/home/u", "AGENTSVIEW_DATA_DIR=/home/u/.agentsview",
		"CODEX_HOME=/x", "CLAUDE_CONFIG_DIR=/x", "T3CODE_HOME=/x", "XDG_DATA_HOME=/x",
	}
	env := syncEnv(base, "/archive", "/scratch/data", "/scratch")
	assert.ElementsMatch(t, []string{
		"PATH=/usr/bin", "HOME=/archive", "AGENTSVIEW_DATA_DIR=/scratch/data",
		"AGENTSVIEW_NO_DAEMON=1", "DO_NOT_TRACK=1",
		"XDG_CACHE_HOME=/scratch/cache", "XDG_CONFIG_HOME=/scratch/config",
	}, env)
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
}

func TestBuildEnvsAreSeparate(t *testing.T) {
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

		env := append([]string{"AGENTSVIEW_DATA_DIR=/home/u/.agentsview"}, agentEnv(b, "/usr/bin")...)
		path, _ := envValue(env, "PATH")
		assert.Equal(t, b.binDir, filepath.SplitList(path)[0])
		data, _ := envValue(env, "AGENTSVIEW_DATA_DIR")
		assert.Equal(t, b.dataDir, data)
	}
	assert.NotEqual(t, envs[0].dataDir, envs[1].dataDir)
	assert.NotEqual(t, envs[0].binDir, envs[1].binDir)
}

// A rerun into the same output directory is refused before it touches
// either input build.
func TestBuildEnvRefusesExistingDirectory(t *testing.T) {
	root := t.TempDir()
	out := filepath.Join(root, "out")
	inputs := map[string]string{}
	for i, name := range []string{"main", "branch"} {
		bin := filepath.Join(root, name)
		require.NoError(t, os.WriteFile(bin, []byte(name+" build"), 0o700))
		inputs[bin] = name + " build"
		if i == 0 {
			require.NoError(t, os.Mkdir(out, 0o700))
		}
		_, err := newBuildEnv(filepath.Join(out, "build-"+name), name, bin)
		require.NoError(t, err)
	}
	for _, name := range []string{"branch", "main"} {
		_, err := newBuildEnv(filepath.Join(out, "build-"+name), name, filepath.Join(root, name))
		require.ErrorIs(t, err, os.ErrExist)
	}
	for bin, want := range inputs {
		got, err := os.ReadFile(bin)
		require.NoError(t, err)
		assert.Equal(t, want, string(got))
	}
}

func TestRunAttemptsKeepsFinishedResultsWhenARunFails(t *testing.T) {
	dir := t.TempDir()
	cfg := compareConfig{config: config{outputDir: dir, runs: 2}, parallel: 1}
	builds := []*buildEnv{{label: "b"}}
	questions := []question{{Name: "q", Set: "tune"}}
	run := func(_ context.Context, _ compareConfig, client clientName, q question, attempt int, b *buildEnv) (attemptResult, error) {
		if attempt == 2 {
			return attemptResult{}, errors.New("disk full")
		}
		return attemptResult{Client: client, Question: q.Name, Attempt: attempt, Build: b.label, Right: true}, nil
	}
	_, err := runAttempts(context.Background(), cfg, []clientName{clientClaude}, questions, builds, run)
	require.ErrorContains(t, err, "disk full")
	body, err := os.ReadFile(filepath.Join(dir, "results.jsonl"))
	require.NoError(t, err)
	lines := strings.Split(strings.TrimSpace(string(body)), "\n")
	require.Len(t, lines, 1)
	var got attemptResult
	require.NoError(t, json.Unmarshal([]byte(lines[0]), &got))
	assert.Equal(t, attemptResult{Client: clientClaude, Question: "q", Attempt: 1, Build: "b", Right: true}, got)
}

func TestAgentEnvHidesCallerCodexInstructions(t *testing.T) {
	callerHome := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(callerHome, "auth.json"), []byte(`{"token":"t"}`), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(callerHome, "AGENTS.md"), []byte("Use AgentsView first."), 0o600))
	t.Setenv("CODEX_HOME", callerHome)
	b, err := newBuildEnv(filepath.Join(t.TempDir(), "build"), "b", "/bin/true")
	require.NoError(t, err)
	b.server = &fixtureServer{url: "http://127.0.0.1:1"}
	var codexHome string
	for _, kv := range agentEnv(b, "/usr/bin") {
		if v, ok := strings.CutPrefix(kv, "CODEX_HOME="); ok {
			codexHome = v
		}
	}
	require.NotEmpty(t, codexHome, "agent env must set its own CODEX_HOME")
	assert.NotEqual(t, resolvePath(callerHome), resolvePath(codexHome))
	auth, err := os.ReadFile(filepath.Join(codexHome, "auth.json"))
	require.NoError(t, err, "the agent's CODEX_HOME must still carry the caller's sign-in")
	assert.JSONEq(t, `{"token":"t"}`, string(auth))
	assert.NoFileExists(t, filepath.Join(codexHome, "AGENTS.md"))
}

func TestLoadQuestionsRejectsUnknownSet(t *testing.T) {
	for _, set := range []string{`"set": "held-out", `, ``} {
		_, err := loadQuestions(writeQuestions(t, `[
			{"name": "a", "set": "heldout", "prompt": "p", "expected": ["1"]},
			{"name": "b", `+set+`"prompt": "p", "expected": ["2"]}
		]`), "heldout")
		require.ErrorContains(t, err, `question "b"`, set)
	}
}

func TestParseCompareConfigRejectsPositionalArguments(t *testing.T) {
	_, err := parseCompareConfig([]string{"--live", "typo", "--client", "codex", "--runs", "1"})
	require.ErrorContains(t, err, `"typo"`)
}
