package grok

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/sourceset"
)

const (
	grokSubagentParentID   = "019f6000-0000-7000-8000-000000000010"
	grokSubagentChildID    = "019f6000-0000-7000-8000-000000000011"
	grokSubagentResumeID   = "019f6000-0000-7000-8000-000000000012"
	grokSubagentForkID     = "019f6000-0000-7000-8000-000000000013"
	grokSubagentOrphanID   = "019f6000-0000-7000-8000-000000000014"
	grokSubagentWorktreeID = "019f6000-0000-7000-8000-000000000015"
)

func parseGrokSubagentFixture(t *testing.T) map[string]parser.ParseResult {
	t.Helper()
	root := t.TempDir()
	fixtureRoot := filepath.Join("..", "testdata", "grok-build", "subagents")
	require.NoError(t, os.CopyFS(root, os.DirFS(fixtureRoot)))
	provider := newGrokTestProvider(t, root)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 6)
	results := make(map[string]parser.ParseResult, len(sources))
	for _, source := range sources {
		outcome, err := provider.Parse(t.Context(), parser.ParseRequest{
			Source: source,
		})
		require.NoError(t, err)
		require.Len(t, outcome.Results, 1)
		result := outcome.Results[0].Result
		results[result.Session.SourceSessionID] = result
	}
	return results
}

func TestGrokSubagentFixtureParentsSiblingChild(t *testing.T) {
	t.Parallel()
	results := parseGrokSubagentFixture(t)
	child, ok := results[grokSubagentChildID]
	require.True(t, ok)
	assert.Equal(t, parser.RelSubagent, child.Session.RelationshipType)
	assert.Equal(t, "grok:"+grokSubagentParentID, child.Session.ParentSessionID)
	assert.Equal(t, parser.RelNone, results[grokSubagentParentID].Session.RelationshipType)
	assert.Empty(t, results[grokSubagentParentID].Session.ParentSessionID)
}

func TestGrokSubagentResumeFromKeepsSpawningParent(t *testing.T) {
	t.Parallel()
	results := parseGrokSubagentFixture(t)
	resume, ok := results[grokSubagentResumeID]
	require.True(t, ok)
	assert.Equal(t, parser.RelSubagent, resume.Session.RelationshipType)
	assert.Equal(t, "grok:"+grokSubagentParentID, resume.Session.ParentSessionID)
	assert.NotEqual(t, "grok:"+grokSubagentChildID, resume.Session.ParentSessionID)
}

func TestGrokSubagentForkWithoutMetaStaysFork(t *testing.T) {
	t.Parallel()
	results := parseGrokSubagentFixture(t)
	fork, ok := results[grokSubagentForkID]
	require.True(t, ok)
	assert.Equal(t, parser.RelFork, fork.Session.RelationshipType)
	assert.Equal(t, "grok:"+grokSubagentParentID, fork.Session.ParentSessionID)
}

func TestGrokSubagentMissingMetadataStaysTopLevel(t *testing.T) {
	t.Parallel()
	results := parseGrokSubagentFixture(t)
	orphan, ok := results[grokSubagentOrphanID]
	require.True(t, ok)
	assert.Equal(t, parser.RelNone, orphan.Session.RelationshipType)
	assert.Empty(t, orphan.Session.ParentSessionID)
}

func TestGrokSubagentKindsWithoutMetadata(t *testing.T) {
	for _, tc := range []struct {
		kind       string
		want       parser.RelationshipType
		wantParent string
	}{
		{"subagent", parser.RelSubagent, ""},
		{"subagent_resume", parser.RelSubagent, ""},
		{"subagent_fork", parser.RelSubagent, "grok:source-session"},
		{"subagent_unknown", parser.RelFork, "grok:source-session"},
		{"restore", parser.RelFork, "grok:source-session"},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			path := grokSummaryPath(t.TempDir(), "cwd-key", "child-session")
			writeGrokFixtureFile(t, path, fmt.Sprintf(`{"session_kind":%q,"parent_session_id":"source-session"}`, tc.kind))
			result, err := ParseGrokSummary(t.Context(), path, "project", "test-machine")
			require.NoError(t, err)
			assert.Equal(t, tc.want, result.Session.RelationshipType)
			assert.Equal(t, tc.wantParent, result.Session.ParentSessionID)
		})
	}
}

func TestGrokSubagentWorktreeChildFindsParentInOtherCWD(t *testing.T) {
	t.Parallel()
	results := parseGrokSubagentFixture(t)
	child, ok := results[grokSubagentWorktreeID]
	require.True(t, ok)
	assert.Equal(t, parser.RelSubagent, child.Session.RelationshipType)
	assert.Equal(t, "grok:"+grokSubagentParentID, child.Session.ParentSessionID)
	assert.Equal(t, "/workspace/worktree-child", child.Session.Cwd)
}

func TestGrokSpawnSubagentAttachesChildSessionID(t *testing.T) {
	t.Parallel()
	results := parseGrokSubagentFixture(t)
	parent, ok := results[grokSubagentParentID]
	require.True(t, ok)
	var spawn *parser.ParsedToolCall
	for i := range parent.Messages {
		for j := range parent.Messages[i].ToolCalls {
			if parent.Messages[i].ToolCalls[j].ToolName == "spawn_subagent" {
				spawn = &parent.Messages[i].ToolCalls[j]
			}
		}
	}
	require.NotNil(t, spawn)
	assert.Equal(t, "Task", spawn.Category)
	assert.Equal(t, "grok:"+grokSubagentChildID, spawn.SubagentSessionID)
}

func TestGrokSubagentParentsWhenParentSessionIsNotParsed(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	fixtureRoot := filepath.Join("..", "testdata", "grok-build", "subagents")
	require.NoError(t, os.CopyFS(root, os.DirFS(fixtureRoot)))
	parsed, err := ParseGrokSummary(t.Context(),
		grokSummaryPath(root, "%2Fworkspace%2Fproject", grokSubagentChildID),
		"project",
		"test-machine",
	)
	require.NoError(t, err)
	assert.Equal(t, parser.RelSubagent, parsed.Session.RelationshipType)
	assert.Equal(t, "grok:"+grokSubagentParentID, parsed.Session.ParentSessionID)
}

func TestGrokMalformedSubagentMetaDoesNotParent(t *testing.T) {
	for _, tc := range []struct {
		name, meta string
	}{
		{"malformed", `{not-json`},
		{"missing-parent", `{"subagent_id":"child-session","child_session_id":"child-session","status":"running"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			parentID := "parent-session"
			childID := "child-session"
			writeGrokFixtureFile(t, grokSummaryPath(root, "cwd-key", parentID), `{
		"info":{"id":"parent-session","cwd":"/workspace/project"},
		"session_summary":"parent"
	}`)
			writeGrokFixtureFile(
				t,
				filepath.Join(root, "cwd-key", parentID, "subagents", childID, "meta.json"),
				tc.meta,
			)
			writeGrokFixtureFile(t, grokSummaryPath(root, "cwd-key", childID), `{
		"info":{"id":"child-session","cwd":"/workspace/project"},
		"session_kind":"subagent",
		"session_summary":"child"
	}`)

			result, err := ParseGrokSummary(t.Context(),
				grokSummaryPath(root, "cwd-key", childID), "project", "test-machine",
			)
			require.NoError(t, err)
			assert.Equal(t, parser.RelSubagent, result.Session.RelationshipType)
			assert.Empty(t, result.Session.ParentSessionID)
		})
	}
}

func TestGrokChangedPathReparentsFromSubagentMeta(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	parentID := "parent-session"
	childID := "child-session"
	childSummary := grokSummaryPath(root, "cwd-key", childID)
	writeGrokFixtureFile(t, grokSummaryPath(root, "cwd-key", parentID), `{
		"info":{"id":"parent-session","cwd":"/workspace/project"},
		"session_summary":"parent"
	}`)
	writeGrokFixtureFile(t, childSummary, `{
		"info":{"id":"child-session","cwd":"/workspace/project"},
		"session_kind":"subagent",
		"session_summary":"child"
	}`)
	provider := newGrokTestProvider(t, root)

	before, err := ParseGrokSummary(t.Context(), childSummary, "project", "test-machine")
	require.NoError(t, err)
	assert.Equal(t, parser.RelSubagent, before.Session.RelationshipType)
	assert.Empty(t, before.Session.ParentSessionID)

	metaPath := filepath.Join(
		root, "cwd-key", parentID, "subagents", childID, "meta.json",
	)
	writeGrokFixtureFile(t, metaPath, `{
		"subagent_id":"child-session",
		"parent_session_id":"parent-session",
		"child_session_id":"child-session",
		"status":"running"
	}`)

	changed, err := provider.SourcesForChangedPath(t.Context(), parser.ChangedPathRequest{
		Path: metaPath,
	})
	require.NoError(t, err)
	require.Len(t, changed, 1)
	assert.Equal(t, filepath.Clean(childSummary), filepath.Clean(changed[0].FingerprintKey))

	after, err := ParseGrokSummary(t.Context(), childSummary, "project", "test-machine")
	require.NoError(t, err)
	assert.Equal(t, parser.RelSubagent, after.Session.RelationshipType)
	assert.Equal(t, "grok:"+parentID, after.Session.ParentSessionID)
}

func TestGrokFingerprintIncludesParentSubagentMeta(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	parentID := "parent-session"
	childID := "child-session"
	writeGrokFixtureFile(t, grokSummaryPath(root, "cwd-key", parentID), `{
		"info":{"id":"parent-session","cwd":"/workspace/project"},
		"session_summary":"parent"
	}`)
	writeGrokFixtureFile(t, grokSummaryPath(root, "cwd-key", childID), `{
		"info":{"id":"child-session","cwd":"/workspace/project"},
		"session_kind":"subagent",
		"session_summary":"child"
	}`)
	provider := newGrokTestProvider(t, root)
	source, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		RawSessionID: childID,
	})
	require.NoError(t, err)
	require.True(t, ok)

	before, err := provider.Fingerprint(t.Context(), source)
	require.NoError(t, err)

	writeGrokFixtureFile(
		t,
		filepath.Join(root, "cwd-key", parentID, "subagents", childID, "meta.json"),
		`{"subagent_id":"child-session","parent_session_id":"parent-session","child_session_id":"child-session","status":"running"}`,
	)
	after, err := provider.Fingerprint(t.Context(), source)
	require.NoError(t, err)
	assert.NotEqual(t, before.Hash, after.Hash)
}

func TestGrokChangedPathFindsWorktreeChildFromParentMeta(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	parentID := "parent-session"
	childID := "child-session"
	parentCWD := "project-cwd"
	childCWD := "worktree-cwd"
	childSummary := grokSummaryPath(root, childCWD, childID)
	writeGrokFixtureFile(t, grokSummaryPath(root, parentCWD, parentID), `{
		"info":{"id":"parent-session","cwd":"/workspace/project"},
		"session_summary":"parent"
	}`)
	writeGrokFixtureFile(t, childSummary, `{
		"info":{"id":"child-session","cwd":"/workspace/worktree"},
		"session_kind":"subagent",
		"session_summary":"child"
	}`)
	metaPath := filepath.Join(
		root, parentCWD, parentID, "subagents", childID, "meta.json",
	)
	writeGrokFixtureFile(t, metaPath, `{
		"subagent_id":"child-session",
		"parent_session_id":"parent-session",
		"child_session_id":"child-session",
		"status":"completed"
	}`)
	provider := newGrokTestProvider(t, root)

	changed, err := provider.SourcesForChangedPath(t.Context(), parser.ChangedPathRequest{
		Path: metaPath,
	})
	require.NoError(t, err)
	require.Len(t, changed, 1)
	assert.Equal(t, filepath.Clean(childSummary), filepath.Clean(changed[0].FingerprintKey))
}

func TestGrokCountsSubagentTokensOnce(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	turn := func(prompt string, calls, own, input, output int) string {
		usage := fmt.Sprintf(`"inputTokens":%d,"outputTokens":%d,"cachedReadTokens":0,"modelCalls":%d,"costUsdTicks":%d`, input, output, calls, input*10000)
		return fmt.Sprintf(`{"timestamp":1784575476,"params":{"update":{"sessionUpdate":"turn_completed","prompt_id":%q,"usage":{%s,"numTurns":%d,"modelUsage":{"grok":{%s}}}}}}`, prompt, usage, own, usage)
	}
	spawned := func(child, prompt string) string {
		return fmt.Sprintf(`{"params":{"update":{"sessionUpdate":"subagent_spawned","subagent_id":%q,"child_session_id":%q,"parent_session_id":"parent","parent_prompt_id":%q}}}`, child, child, prompt)
	}
	finished := func(child string) string {
		return fmt.Sprintf(`{"params":{"update":{"sessionUpdate":"subagent_finished","subagent_id":%q,"child_session_id":%q,"status":"completed"}}}`, child, child)
	}
	write := func(cwd, id string, lines ...string) string {
		dir := filepath.Join(root, cwd, id)
		writeGrokFixtureFile(t, filepath.Join(dir, "summary.json"), `{"info":{"id":"`+id+`"}}`)
		writeGrokFixtureFile(t, filepath.Join(dir, "updates.jsonl"), strings.Join(lines, "\n"))
		return filepath.Join(dir, "summary.json")
	}
	write("cwd", "nested", turn("n", 1, 1, 5000, 500))
	child := write("cwd", "child", spawned("nested", "c"), finished("nested"), turn("c", 3, 2, 30000, 3000))
	write("worktree", "elsewhere", turn("e", 1, 1, 10000, 1000))
	write("cwd", "late", turn("l", 2, 2, 7000, 700))
	parent := write("cwd", "parent",
		spawned("child", "p1"), spawned("elsewhere", "p1"), spawned("late", "p1"),
		finished("child"), finished("elsewhere"),
		// 6 calls of its own, 4 of the two subagents that ended before it did.
		turn("p1", 10, 6, 100000, 10000),
		finished("late"),
		turn("p2", 1, 1, 1000, 100),
	)

	result, err := ParseGrokSummary(t.Context(), parent, "cwd", "local")
	require.NoError(t, err)
	require.Len(t, result.UsageEvents, 2)
	assert.Equal(t, 60000, result.UsageEvents[0].InputTokens)
	assert.Equal(t, 6000, result.UsageEvents[0].OutputTokens)
	assert.Equal(t, int64(60000), result.UsageEvents[0].Cost.Microdollars)
	assert.Equal(t, 1000, result.UsageEvents[1].InputTokens)
	assert.Equal(t, 6100, result.Session.TotalOutputTokens)

	result, err = ParseGrokSummary(t.Context(), child, "cwd", "local")
	require.NoError(t, err)
	require.Len(t, result.UsageEvents, 1)
	assert.Equal(t, 25000, result.UsageEvents[0].InputTokens)

	// Without the log of an included subagent, the late one must not take its
	// place. When the log comes back, the parent is read again.
	provider := newGrokTestProvider(t, root)
	fingerprint := func() string {
		t.Helper()
		sources, err := provider.Discover(t.Context())
		require.NoError(t, err)
		at := slices.IndexFunc(sources, func(source parser.SourceRef) bool { return source.DisplayPath == parent })
		require.GreaterOrEqual(t, at, 0)
		got, err := provider.Fingerprint(t.Context(), sources[at])
		require.NoError(t, err)
		return got.Hash
	}
	writeGrokFixtureFile(t, filepath.Join(filepath.Dir(parent), "subagents", "child", "meta.json"),
		`{"parent_session_id":"parent","child_session_id":"child"}`)
	complete := fingerprint()
	childLog := filepath.Join(filepath.Dir(child), "updates.jsonl")
	require.NoError(t, os.Rename(childLog, childLog+".away"))
	result, err = ParseGrokSummary(t.Context(), parent, "cwd", "local")
	require.NoError(t, err)
	assert.Equal(t, 90000, result.UsageEvents[0].InputTokens)
	assert.NotEqual(t, complete, fingerprint())
	require.NoError(t, os.Rename(childLog+".away", childLog))
	assert.Equal(t, complete, fingerprint())
	body, err := os.ReadFile(childLog)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(childLog, append(body, "\n{}"...), 0o644))
	assert.NotEqual(t, complete, fingerprint(), "a log that was completed later")
}

// Sync must correct the main session when a subagent's log arrives late, also
// for a session that Grok migrated to its new layout.
func TestGrokFingerprintCoversSubagentLogsOfMigratedSession(t *testing.T) {
	t.Parallel()
	const parent, child = "00000000-0000-4000-8000-000000000041", "00000000-0000-4000-8000-000000000042"
	root := t.TempDir()
	meta := filepath.Join(root, parent, "meta.json")
	writeGrokFixtureFile(t, meta, `{"origin":"migrated-from-renderer-cas"}`)
	old := filepath.Join(root, "workspace", parent)
	writeGrokFixtureFile(t, filepath.Join(old, "summary.json"), `{}`)
	writeGrokFixtureFile(t, filepath.Join(old, "subagents", child, "meta.json"), `{}`)
	fingerprint := func() string {
		t.Helper()
		got, err := grokFingerprintSource(t.Context(), sourceset.SingleFileSource{Path: meta}, []string{root})
		require.NoError(t, err)
		return got.Hash
	}
	before := fingerprint()
	writeGrokFixtureFile(t, filepath.Join(root, "workspace", child, "updates.jsonl"), `{}`)
	assert.NotEqual(t, before, fingerprint())
}
