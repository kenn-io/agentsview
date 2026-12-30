package workbuddy

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
)

func TestWorkBuddyProviderSourceMethods(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sessionID := "11111111-1111-4111-8111-111111111111"
	subagentID := "agent-123"
	projectDir := filepath.Join(root, "proj")
	sourcePath := filepath.Join(projectDir, sessionID+".jsonl")
	subagentPath := filepath.Join(
		projectDir, sessionID, "subagents", subagentID+".jsonl",
	)
	nonIDSubagentPath := filepath.Join(
		projectDir, sessionID, "subagents", "2025.01.01.jsonl",
	)
	testkit.WriteSourceFile(t, sourcePath, workBuddyProviderFixture("hello"))
	testkit.WriteSourceFile(t, subagentPath, workBuddyProviderFixture("sub task"))
	testkit.WriteSourceFile(t, nonIDSubagentPath, workBuddyProviderFixture("dated sub task"))
	testkit.WriteSourceFile(t, filepath.Join(projectDir, "2025.01.01.jsonl"), "{}\n")
	testkit.WriteSourceFile(t, filepath.Join(projectDir, sessionID, "tool-results", "tool_123.txt"), "{}\n")
	testkit.WriteSourceFile(t, filepath.Join(root, sessionID+".jsonl"), "{}\n")
	testkit.WriteSourceFile(t, filepath.Join(projectDir, sessionID, "subagents", "nested", "deep.jsonl"), "{}\n")

	provider, ok := newTestProvider(parser.AgentWorkBuddy, parser.ProviderConfig{
		Roots:   []string{root},
		Machine: "devbox",
	})
	require.True(t, ok)

	discovered, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, discovered, 3)
	assert.Equal(t,
		[]string{sourcePath, nonIDSubagentPath, subagentPath},
		parsertest.SourceDisplayPaths(discovered),
	)
	assert.Equal(t, []string{"proj", "proj", "proj"}, parsertest.SourceProjects(discovered))

	plan, err := provider.WatchPlan(t.Context())
	require.NoError(t, err)
	require.Len(t, plan.Roots, 1)
	assert.Equal(t, root, plan.Roots[0].Path)
	assert.True(t, plan.Roots[0].Recursive)
	assert.Equal(t, []string{"*.jsonl"}, plan.Roots[0].IncludeGlobs)

	found, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		FullSessionID: "host~workbuddy:" + sessionID,
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, sourcePath, found.DisplayPath)

	fingerprint, err := provider.Fingerprint(t.Context(), found)
	require.NoError(t, err)
	assert.Equal(t, sourcePath, fingerprint.Key)
	assert.NotZero(t, fingerprint.Size)
	assert.NotZero(t, fingerprint.MTimeNS)

	found, ok, err = provider.FindSource(t.Context(), parser.FindSourceRequest{
		RawSessionID: sessionID + ":subagent:" + subagentID,
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, subagentPath, found.DisplayPath)

	_, ok, err = provider.FindSource(t.Context(), parser.FindSourceRequest{
		RawSessionID: sessionID + ":subagent:../agent-123",
	})
	require.NoError(t, err)
	assert.False(t, ok)

	_, ok, err = provider.FindSource(t.Context(), parser.FindSourceRequest{
		RawSessionID: sessionID + ":subagent:2025.01.01",
	})
	require.NoError(t, err)
	assert.False(t, ok)

	found, ok, err = provider.FindSource(t.Context(), parser.FindSourceRequest{
		StoredFilePath: subagentPath,
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, subagentPath, found.DisplayPath)

	require.NoError(t, os.Remove(subagentPath))
	changed, err := provider.SourcesForChangedPath(
		t.Context(),
		parser.ChangedPathRequest{Path: subagentPath, EventKind: "remove", WatchRoot: root},
	)
	require.NoError(t, err)
	require.Len(t, changed, 1)
	assert.Equal(t, subagentPath, changed[0].DisplayPath)
}

func TestWorkBuddyProviderDiscoversSymlinkedProjectDirectory(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	targetDir := t.TempDir()
	sessionID := "11111111-1111-4111-8111-111111111111"
	linkDir := filepath.Join(root, "proj")
	sourcePath := filepath.Join(linkDir, sessionID+".jsonl")
	testkit.WriteSourceFile(t, filepath.Join(targetDir, sessionID+".jsonl"), workBuddyProviderFixture("hello"))
	if err := os.Symlink(targetDir, linkDir); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}

	provider, ok := newTestProvider(parser.AgentWorkBuddy, parser.ProviderConfig{
		Roots:   []string{root},
		Machine: "devbox",
	})
	require.True(t, ok)

	discovered, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, discovered, 1)
	assert.Equal(t, sourcePath, discovered[0].DisplayPath)

	found, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		FullSessionID: "host~workbuddy:" + sessionID,
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, sourcePath, found.DisplayPath)
}

func TestWorkBuddyProviderParseMainAndSubagent(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sessionID := "11111111-1111-4111-8111-111111111111"
	subagentID := "agent-123"
	sourcePath := filepath.Join(root, "proj", sessionID+".jsonl")
	subagentPath := filepath.Join(root, "proj", sessionID, "subagents", subagentID+".jsonl")
	mainContent := workBuddyProviderFixture("hello")
	subContent := workBuddyProviderFixture("sub task")
	testkit.WriteSourceFile(t, sourcePath, mainContent)
	testkit.WriteSourceFile(t, subagentPath, subContent)

	provider, ok := newTestProvider(parser.AgentWorkBuddy, parser.ProviderConfig{
		Roots:   []string{root},
		Machine: "devbox",
	})
	require.True(t, ok)

	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 2)

	mainFingerprint, err := provider.Fingerprint(t.Context(), sources[0])
	require.NoError(t, err)
	mainOutcome, err := provider.Parse(t.Context(), parser.ParseRequest{
		Source:      sources[0],
		Fingerprint: mainFingerprint,
	})
	require.NoError(t, err)
	require.True(t, mainOutcome.ResultSetComplete)
	require.Len(t, mainOutcome.Results, 1)
	mainResult := mainOutcome.Results[0]
	assert.Equal(t, parser.DataVersionCurrent, mainResult.DataVersion)
	assert.Equal(t, "workbuddy:"+sessionID, mainResult.Result.Session.ID)
	assert.Equal(t, "devbox", mainResult.Result.Session.Machine)
	assert.Equal(t, fmt.Sprintf("%x", sha256.Sum256([]byte(mainContent))),
		mainResult.Result.Session.File.Hash,
	)
	assert.Len(t, mainResult.Result.Messages, 3)
	assert.Equal(t, "hello", mainResult.Result.Session.FirstMessage)
	assert.True(t, mainResult.Result.Session.HasTotalOutputTokens)

	subFingerprint, err := provider.Fingerprint(t.Context(), sources[1])
	require.NoError(t, err)
	subOutcome, err := provider.Parse(t.Context(), parser.ParseRequest{
		Source:      sources[1],
		Fingerprint: subFingerprint,
	})
	require.NoError(t, err)
	require.True(t, subOutcome.ResultSetComplete)
	require.Len(t, subOutcome.Results, 1)
	subResult := subOutcome.Results[0]
	assert.Equal(t, parser.DataVersionCurrent, subResult.DataVersion)
	assert.Equal(t,
		"workbuddy:"+sessionID+":subagent:"+subagentID,
		subResult.Result.Session.ID,
	)
	assert.Equal(t, "workbuddy:"+sessionID, subResult.Result.Session.ParentSessionID)
	assert.Equal(t, parser.RelSubagent, subResult.Result.Session.RelationshipType)
	assert.Equal(t, fmt.Sprintf("%x", sha256.Sum256([]byte(subContent))),
		subResult.Result.Session.File.Hash,
	)
}

func workBuddyProviderFixture(firstMessage string) string {
	return fmt.Sprintf(
		`{"id":"u1","timestamp":1778749186168,"type":"message","role":"user","content":[{"type":"input_text","text":%q}],"cwd":"/tmp/cwd-project"}
{"id":"a1","timestamp":1778749187168,"type":"message","role":"assistant","content":[{"type":"output_text","text":"hi"}],"providerData":{"model":"gpt-5.5","usage":{"inputTokens":20,"outputTokens":4,"cacheReadInputTokens":5}}}
{"id":"fc1","timestamp":1778749188168,"type":"function_call","name":"Bash","callId":"call_1","arguments":"{\"command\":\"pwd\"}"}
`, firstMessage)
}
