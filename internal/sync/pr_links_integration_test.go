package sync_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/sync/syncenv"
	"go.kenn.io/agentsview/internal/testjsonl"
	"go.kenn.io/agentsview/internal/testutil"
)

func storedPRURLs(t *testing.T, d *archivedb.DB, id string) []string {
	t.Helper()
	sess, err := d.GetSessionFull(t.Context(), id)
	require.NoError(t, err)
	require.NotNil(t, sess)
	urls := make([]string, 0, len(sess.PRLinks))
	for _, link := range sess.PRLinks {
		urls = append(urls, link.URL)
	}
	return urls
}

func TestIncrementalSync_ClaudePRLinkAppends(t *testing.T) {
	logs := testutil.CaptureLog(t)
	env := syncenv.Setup(t)
	prLink := func(n string) string {
		return `{"type":"pr-link","prNumber":` + n +
			`,"prUrl":"https://github.com/owner/repo/pull/` + n +
			`","prRepository":"owner/repo","timestamp":"2024-01-01T00:00:02Z"}`
	}
	initial := testjsonl.JoinJSONL(
		testjsonl.ClaudeUserJSON("Open a PR", syncenv.TsZero),
		testjsonl.ClaudeAssistantJSON("Opened", syncenv.TsZeroS1),
		prLink("1"),
	)
	path := env.WriteClaudeSession(t, "proj", "pr-link-append.jsonl", initial)
	require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Synced)
	assert.Equal(t,
		[]string{"https://github.com/owner/repo/pull/1"},
		storedPRURLs(t, env.DB, "pr-link-append"))

	// A new link is merged into the stored session incrementally without a full reparse.
	logs.Take()
	appendClaudeSplitLines(t, path, prLink("2"))
	env.Engine.SyncPaths([]string{path})
	assert.NotContains(t, logs.String(), "full parse claude")
	assert.Equal(t, []string{
		"https://github.com/owner/repo/pull/1",
		"https://github.com/owner/repo/pull/2",
	}, storedPRURLs(t, env.DB, "pr-link-append"))
	sess, err := env.DB.GetSessionFull(t.Context(), "pr-link-append")
	require.NoError(t, err)
	require.NotNil(t, sess)
	assert.True(t, sess.LastWriteIncremental)
	syncenv.AssertSessionMessageCount(t, env.DB, "pr-link-append", 2)
	logs.Take()
	appendClaudeSplitLines(t, path, testjsonl.ClaudeUserJSON("Continue", "2024-01-01T00:00:03Z"))
	env.Engine.SyncPaths([]string{path})
	assert.NotContains(t, logs.String(), "full parse claude")
}

func TestCodexPromptPRLinks(t *testing.T) {
	t.Parallel()
	const id = "019f0000-0000-7000-8000-000000000004"
	env := syncenv.Setup(t)
	env.WriteCodexSession(t, "2026/07/29", "rollout-2026-07-29T14-55-00-"+id+".jsonl", testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(id, "/workspace/project", "user", syncenv.TsZero),
		testjsonl.CodexMsgJSON("user", "$pr https://github.com/owner/repo/pull/123", syncenv.TsZero),
	))
	require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Synced)
	assert.Equal(t, []string{"https://github.com/owner/repo/pull/123"}, storedPRURLs(t, env.DB, "codex:"+id))
}

func TestClaudePRLinkOrderAcrossAppends(t *testing.T) {
	t.Parallel()
	const id = "link-order"
	const base = "https://github.com/example/project/pull/"
	initial := testjsonl.JoinJSONL(
		testjsonl.ClaudeUserJSON("Inspect the changes", syncenv.TsZero),
		`{"type":"assistant","timestamp":"2024-01-01T00:00:01Z","message":{"content":[{"type":"tool_use","name":"Bash","id":"check","input":{"command":"gh pr view 5 -R example/project"}}]}}`,
	)
	added := testjsonl.JoinJSONL(
		`{"type":"pr-link","prNumber":7,"prRepository":"example/project","prUrl":"`+base+`7"}`,
		testjsonl.ClaudeUserJSON("Now check "+base+"3", "2024-01-01T00:00:03Z"),
	)
	env := syncenv.Setup(t)
	path := env.WriteClaudeSession(t, "project", id+".jsonl", initial)
	require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Synced)
	require.Equal(t, []string{base + "5"}, storedPRURLs(t, env.DB, id))
	appendClaudeSplitLines(t, path, added)
	require.NoError(t, env.Engine.SyncPathsContext(t.Context(), []string{path}))
	fresh := syncenv.Setup(t)
	fresh.WriteClaudeSession(t, "project", id+".jsonl", initial+added)
	require.Equal(t, 1, fresh.Engine.SyncAll(t.Context(), nil).Synced)
	require.Equal(t, []string{base + "7", base + "3", base + "5"}, storedPRURLs(t, fresh.DB, id))
	require.Equal(t, storedPRURLs(t, fresh.DB, id), storedPRURLs(t, env.DB, id))
}

func TestIncrementalSync_PromptPRLinks(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)
	path := env.WriteClaudeSession(t, "proj", "prompt-append.jsonl", testjsonl.JoinJSONL(
		testjsonl.ClaudeUserJSON("Start", syncenv.TsZero),
		testjsonl.ClaudeAssistantJSON("Working", syncenv.TsZeroS1),
	))
	require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Synced)
	appendClaudeSplitLines(t, path, testjsonl.ClaudeUserJSON("https://github.com/owner/repo/pull/1", "2024-01-01T00:00:02Z"))
	env.Engine.SyncPaths([]string{path})
	sess, err := env.DB.GetSessionFull(t.Context(), "prompt-append")
	require.NoError(t, err)
	require.NotNil(t, sess)
	assert.True(t, sess.LastWriteIncremental)
	assert.Equal(t, []string{"https://github.com/owner/repo/pull/1"}, storedPRURLs(t, env.DB, "prompt-append"))
}

func TestIncrementalStructuredLinkAlsoInPrompt(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)
	path := env.WriteClaudeSession(t, "proj", "shared-pr.jsonl", testjsonl.JoinJSONL(
		testjsonl.ClaudeUserJSON("Review https://github.com/owner/repo/pull/1", syncenv.TsZero),
		testjsonl.ClaudeAssistantJSON("Working", syncenv.TsZeroS1),
		`{"type":"pr-link","prNumber":2,"prUrl":"https://github.com/owner/repo/pull/2","prRepository":"owner/repo","timestamp":"2024-01-01T00:00:02Z"}`,
	))
	require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Synced)
	appendClaudeSplitLines(t, path, `{"type":"pr-link","prNumber":1,"prUrl":"https://github.com/owner/repo/pull/1","prRepository":"owner/repo","timestamp":"2024-01-01T00:00:03Z"}`)
	env.Engine.SyncPaths([]string{path})
	links, err := env.DB.GetSessionStructuredPRLinks(t.Context(), "shared-pr")
	require.NoError(t, err)
	require.Len(t, links, 2)
	assert.Equal(t, "https://github.com/owner/repo/pull/2", links[0].URL)
	assert.Equal(t, "https://github.com/owner/repo/pull/1", links[1].URL)
}
