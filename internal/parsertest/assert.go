package parsertest

import (
	"context"
	"path/filepath"
	"sort"
	"testing"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/money"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
)

func AssertDBBackedWatchPlan(
	t *testing.T,
	provider parser.Provider,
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

func AssertDBBackedDiscoverFindFingerprint(
	t *testing.T,
	provider parser.Provider,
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
		parser.ChangedPathRequest{Path: dbPath + "-wal", EventKind: "write", WatchRoot: root},
	)
	require.NoError(t, err)
	require.Len(t, changed, 1)
	assert.Equal(t, virtualPath, changed[0].DisplayPath)

	unrelated, err := provider.SourcesForChangedPath(
		t.Context(),
		parser.ChangedPathRequest{Path: dbPath + "-backup", EventKind: "write", WatchRoot: root},
	)
	require.NoError(t, err)
	assert.Empty(t, unrelated)

	found, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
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

// AssertDiscoveredFiles verifies that the discovered files match the expected filenames and agent type.
func AssertDiscoveredFiles(t *testing.T, got []parser.DiscoveredFile, wantFilenames []string, wantAgent parser.AgentType) {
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

func SourceKeys(sources []parser.SourceRef) []string {
	keys := make([]string, 0, len(sources))
	for _, source := range sources {
		keys = append(keys, source.Key)
	}
	return keys
}

func SourceProjects(sources []parser.SourceRef) []string {
	projects := make([]string, 0, len(sources))
	for _, source := range sources {
		projects = append(projects, source.ProjectHint)
	}
	return projects
}

func SourceDisplayPaths(sources []parser.SourceRef) []string {
	paths := make([]string, 0, len(sources))
	for _, source := range sources {
		paths = append(paths, source.DisplayPath)
	}
	return paths
}

// MemoryFreshnessPager serves rows in ascending path order, honoring afterPath
// and limit, and never more than pageSize rows per call when pageSize > 0.
func MemoryFreshnessPager(
	rows []parser.StoredMemberFreshness, pageSize int,
) parser.StoredMemberFreshnessPager {
	sorted := append([]parser.StoredMemberFreshness(nil), rows...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Path < sorted[j].Path })
	return func(
		_ context.Context, afterPath string, limit int,
	) ([]parser.StoredMemberFreshness, bool, error) {
		if pageSize > 0 && pageSize < limit {
			limit = pageSize
		}
		start := sort.Search(len(sorted), func(i int) bool {
			return sorted[i].Path > afterPath
		})
		end := min(start+limit, len(sorted))
		return append([]parser.StoredMemberFreshness(nil), sorted[start:end]...),
			end == len(sorted), nil
	}
}

func CollectParseEach(
	t *testing.T, provider parser.Provider, req parser.ParseRequest,
) (parser.ParseOutcome, []parser.ParseResultOutcome, error) {
	t.Helper()
	var got []parser.ParseResultOutcome
	outcome, err := parser.ParseEach(t.Context(), provider, req, func(r parser.ParseResultOutcome) error {
		got = append(got, r)
		return nil
	})
	return outcome, got, err
}

func RequireRecordedCost(t *testing.T, msg parser.ParsedMessage, want int64) {
	t.Helper()
	cost, ok := msg.RecordedCost()
	require.True(t, ok, "recorded cost missing from %s", msg.TokenUsage)
	assert.Equal(t, money.Money{Microdollars: want}, cost)
}

func AssertSessionMeta(t *testing.T, s *parser.ParsedSession, wantID, wantProject string, wantAgent parser.AgentType) {
	t.Helper()

	require.NotNil(t, s, "session is nil")
	assert.Equal(t, wantID, s.ID, "session ID")
	assert.Equal(t, wantProject, s.Project, "project")
	assert.Equal(t, wantAgent, s.Agent, "agent")
}

func AssertMessage(t *testing.T, m parser.ParsedMessage, wantRole parser.RoleType, wantContentSnippet string) {
	t.Helper()
	assert.Equal(t, wantRole, m.Role, "role")
	if wantContentSnippet != "" {
		assert.Contains(t, m.Content, wantContentSnippet)
	}
}

func assertToolCall(t *testing.T, i int, got, want parser.ParsedToolCall) {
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

func AssertToolCalls(
	t *testing.T, got, want []parser.ParsedToolCall,
) {
	t.Helper()
	if !assert.Len(t, got, len(want), "tool calls count") {
		return
	}
	for i := range want {
		assertToolCall(t, i, got[i], want[i])
	}
}
