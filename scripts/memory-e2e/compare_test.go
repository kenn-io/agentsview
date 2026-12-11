package main

import (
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
}

func TestCheckedInQuestionsLoad(t *testing.T) {
	tune, err := loadQuestions(filepath.Join("testdata", "questions.json"), "tune")
	require.NoError(t, err)
	heldout, err := loadQuestions(filepath.Join("testdata", "questions.json"), "heldout")
	require.NoError(t, err)
	assert.Len(t, tune, 12)
	assert.Len(t, heldout, 8)
}

func TestGradeRun(t *testing.T) {
	expected := []string{"7c1e4a92", "214"}
	tests := []struct {
		name   string
		answer string
		want   bool
	}{
		{"right", "Found it.\nANSWER: 7c1e4a92 | 214", true},
		{"punctuation only", "ANSWER: `7C1E4A92` | #214.", true},
		{"bold label", "**ANSWER:** 7c1e4a92 | 214", true},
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
	names := make([]string, 0, len(got.Calls))
	for _, call := range got.Calls {
		names = append(names, call.Name)
	}
	assert.Equal(t, []string{"Bash", "Bash", "Bash", "Grep", "Bash"}, names)
	assert.True(t, gradeRun(got.FinalAnswer, []string{"7c1e4a92", "214"}))
	assert.Equal(t, int64(388608), tokensUsed(clientClaude, got))

	codex, err := os.ReadFile(filepath.Join("testdata", "traces", "codex.jsonl"))
	require.NoError(t, err)
	got, err = parseAgentTrace(clientCodex, codex)
	require.NoError(t, err)
	names = names[:0]
	for _, call := range got.Calls {
		names = append(names, call.Name)
	}
	assert.Equal(t, []string{"command_execution", "search_content", "get_messages"}, names)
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

func TestSyncEnvIndexesArchiveAsHome(t *testing.T) {
	base := []string{
		"PATH=/usr/bin", "HOME=/home/u", "AGENTSVIEW_DATA_DIR=/home/u/.agentsview",
		"CODEX_SESSIONS_DIR=/x", "CODEX_HOME=/x", "CLAUDE_PROJECTS_DIR=/x",
		"CLAUDE_CONFIG_DIR=/x", "T3CODE_HOME=/x",
	}
	env := syncEnv(base, "/archive", "/scratch/data", "/scratch")
	for _, name := range []string{"CODEX_SESSIONS_DIR", "CODEX_HOME", "CLAUDE_PROJECTS_DIR", "CLAUDE_CONFIG_DIR", "T3CODE_HOME"} {
		_, ok := envValue(env, name)
		assert.False(t, ok, name)
	}
	for name, want := range map[string]string{
		"HOME": "/archive", "AGENTSVIEW_DATA_DIR": "/scratch/data",
		"AGENTSVIEW_NO_DAEMON": "1", "PATH": "/usr/bin",
	} {
		got, _ := envValue(env, name)
		assert.Equal(t, want, got, name)
	}
}

func TestBuildEnvsAreSeparate(t *testing.T) {
	root := t.TempDir()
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

func TestBuildEnvRefusesExistingEntry(t *testing.T) {
	tests := []struct {
		name  string
		setup func(t *testing.T, entry, sentinel string) string
	}{
		{"symlink to an earlier build", func(t *testing.T, entry, sentinel string) string {
			t.Helper()
			require.NoError(t, os.Symlink(sentinel, entry))
			return filepath.Join(filepath.Dir(sentinel), "new")
		}},
		{"regular file", func(t *testing.T, entry, sentinel string) string {
			t.Helper()
			require.NoError(t, os.WriteFile(entry, []byte("user file"), 0o700))
			return sentinel
		}},
		{"input is the entry", func(t *testing.T, entry, _ string) string {
			t.Helper()
			require.NoError(t, os.WriteFile(entry, []byte("user file"), 0o700))
			return entry
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			sentinel := filepath.Join(root, "old")
			require.NoError(t, os.WriteFile(sentinel, []byte("old build"), 0o700))
			require.NoError(t, os.WriteFile(filepath.Join(root, "new"), []byte("new build"), 0o700))
			dir := filepath.Join(root, "out", "build-1")
			entry := filepath.Join(dir, "bin", "agentsview")
			require.NoError(t, os.MkdirAll(filepath.Dir(entry), 0o700))
			bin := tt.setup(t, entry, sentinel)
			before, err := os.ReadFile(entry)
			require.NoError(t, err)

			_, err = newBuildEnv(dir, "b", bin)
			require.ErrorContains(t, err, "use a new --output")
			after, err := os.ReadFile(entry)
			require.NoError(t, err)
			assert.Equal(t, before, after)
			old, err := os.ReadFile(sentinel)
			require.NoError(t, err)
			assert.Equal(t, "old build", string(old))
		})
	}
}
