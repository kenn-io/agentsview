package parser

// These helpers repeat the ones in parsertest, which imports this package.
// They go away with the last agent parser that still lives here.

import (
	"context"
	"path/filepath"
	"sort"
	"testing"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/money"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
)

func assertDBBackedWatchPlan(
	t *testing.T,
	provider Provider,
	root string,
	dbName string,
) {
	t.Helper()

	plan, err := provider.WatchPlan(t.Context())
	require.NoError(t, err)
	require.Len(t, plan.Roots, 1)
	assert.Equal(t, root, plan.Roots[0].Path)
	assert.False(t, plan.Roots[0].Recursive)
	assert.Contains(t, plan.Roots[0].IncludeGlobs, dbName)
	assert.Contains(t, plan.Roots[0].IncludeGlobs, dbName+"-*")
}

func assertDBBackedDiscoverFindFingerprint(
	t *testing.T,
	provider Provider,
	root, dbPath, rawID string,
) {
	t.Helper()

	virtualPath := dbPath + "#" + rawID
	discovered, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, discovered, 1)
	assert.Equal(t, virtualPath, discovered[0].DisplayPath)
	assert.Equal(t, virtualPath, discovered[0].FingerprintKey)

	changed, err := provider.SourcesForChangedPath(
		t.Context(),
		ChangedPathRequest{Path: dbPath + "-wal", EventKind: "write", WatchRoot: root},
	)
	require.NoError(t, err)
	require.Len(t, changed, 1)
	assert.Equal(t, virtualPath, changed[0].DisplayPath)

	unrelated, err := provider.SourcesForChangedPath(
		t.Context(),
		ChangedPathRequest{Path: dbPath + "-backup", EventKind: "write", WatchRoot: root},
	)
	require.NoError(t, err)
	assert.Empty(t, unrelated)

	found, ok, err := provider.FindSource(t.Context(), FindSourceRequest{
		StoredFilePath: virtualPath,
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, virtualPath, found.DisplayPath)

	fingerprint, err := provider.Fingerprint(t.Context(), found)
	require.NoError(t, err)
	assert.Equal(t, virtualPath, fingerprint.Key)
	assert.NotZero(t, fingerprint.MTimeNS)
	assert.Empty(t, fingerprint.Hash)
}

// assertDiscoveredFiles verifies that the discovered files match the expected filenames and agent type.
func assertDiscoveredFiles(t *testing.T, got []DiscoveredFile, wantFilenames []string, wantAgent AgentType) {
	t.Helper()

	want := make(map[string]bool)
	for _, f := range wantFilenames {
		want[f] = true
	}

	gotMap := make(map[string]bool)
	for _, f := range got {
		base := filepath.Base(f.Path)
		gotMap[base] = true
		assert.Equalf(t, wantAgent, f.Agent, "file %q: agent", base)
	}

	assert.Len(t, got, len(want), "files total")

	for file := range want {
		assert.Truef(t, gotMap[file], "missing expected file: %q", file)
	}

	// Check for unexpected files
	for file := range gotMap {
		assert.Truef(t, want[file], "got unexpected file: %q", file)
	}
}

func sourceKeys(sources []SourceRef) []string {
	keys := make([]string, 0, len(sources))
	for _, source := range sources {
		keys = append(keys, source.Key)
	}
	return keys
}

func sourceProjects(sources []SourceRef) []string {
	projects := make([]string, 0, len(sources))
	for _, source := range sources {
		projects = append(projects, source.ProjectHint)
	}
	return projects
}

func sourceDisplayPaths(sources []SourceRef) []string {
	paths := make([]string, 0, len(sources))
	for _, source := range sources {
		paths = append(paths, source.DisplayPath)
	}
	return paths
}

// memoryFreshnessPager serves rows in ascending path order, honoring afterPath
// and limit, and never more than pageSize rows per call when pageSize > 0.
func memoryFreshnessPager(
	rows []StoredMemberFreshness, pageSize int,
) StoredMemberFreshnessPager {
	sorted := append([]StoredMemberFreshness(nil), rows...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Path < sorted[j].Path })
	return func(
		_ context.Context, afterPath string, limit int,
	) ([]StoredMemberFreshness, bool, error) {
		if pageSize > 0 && pageSize < limit {
			limit = pageSize
		}
		start := sort.Search(len(sorted), func(i int) bool {
			return sorted[i].Path > afterPath
		})
		end := min(start+limit, len(sorted))
		return append([]StoredMemberFreshness(nil), sorted[start:end]...),
			end == len(sorted), nil
	}
}

func collectParseEach(
	t *testing.T, provider Provider, req ParseRequest,
) (ParseOutcome, []ParseResultOutcome, error) {
	t.Helper()
	var got []ParseResultOutcome
	outcome, err := ParseEach(t.Context(), provider, req, func(r ParseResultOutcome) error {
		got = append(got, r)
		return nil
	})
	return outcome, got, err
}

func requireRecordedCost(t *testing.T, msg ParsedMessage, want int64) {
	t.Helper()
	cost, ok := msg.RecordedCost()
	require.True(t, ok, "recorded cost missing from %s", msg.TokenUsage)
	assert.Equal(t, money.Money{Microdollars: want}, cost)
}

func assertSessionMeta(t *testing.T, s *ParsedSession, wantID, wantProject string, wantAgent AgentType) {
	t.Helper()

	require.NotNil(t, s, "session is nil")
	assert.Equal(t, wantID, s.ID, "session ID")
	assert.Equal(t, wantProject, s.Project, "project")
	assert.Equal(t, wantAgent, s.Agent, "agent")
}

func assertMessage(t *testing.T, m ParsedMessage, wantRole RoleType, wantContentSnippet string) {
	t.Helper()
	assert.Equal(t, wantRole, m.Role, "role")
	if wantContentSnippet != "" {
		assert.Contains(t, m.Content, wantContentSnippet)
	}
}

func assertToolCall(t *testing.T, i int, got, want ParsedToolCall) {
	t.Helper()
	testkit.AssertToolCallField(t, i, "ToolName", got.ToolName, want.ToolName)
	testkit.AssertToolCallField(t, i, "Category", got.Category, want.Category)
	if want.ToolUseID != "" {
		testkit.AssertToolCallField(t, i, "ToolUseID", got.ToolUseID, want.ToolUseID)
	}
	if want.InputJSON != "" {
		testkit.AssertToolCallField(t, i, "InputJSON", got.InputJSON, want.InputJSON)
	}
	if want.SkillName != "" {
		testkit.AssertToolCallField(t, i, "SkillName", got.SkillName, want.SkillName)
	}
	testkit.AssertToolCallField(t, i, "SubagentSessionID", got.SubagentSessionID, want.SubagentSessionID)
}

func assertToolCalls(
	t *testing.T, got, want []ParsedToolCall,
) {
	t.Helper()
	if !assert.Len(t, got, len(want), "tool calls count") {
		return
	}
	for i := range want {
		assertToolCall(t, i, got[i], want[i])
	}
}
