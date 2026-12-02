package sync

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/parser"
)

func TestReconciliationSpoolSelectsPreferredCandidateInSQL(t *testing.T) {
	t.Parallel()
	archivePath := filepath.Join(t.TempDir(), "sessions.db")
	spool, err := newReconciliationSpool(t.Context(), archivePath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, spool.CloseAndRemove(t.Context())) })

	ctx := t.Context()
	require.NoError(t, spool.Add(ctx, reconciliationCandidate{
		Provider: parser.AgentClaude, Identity: "same", Path: "/sessions/old.jsonl",
		StoredPath: "remote:/sessions/old.jsonl", Machine: "old-machine",
		Preference1: 100, Preference2: 1,
	}))
	require.NoError(t, spool.Add(ctx, reconciliationCandidate{
		Provider: parser.AgentClaude, Identity: "same", Path: "/sessions/new.jsonl",
		StoredPath: "remote:/sessions/new.jsonl", MemberIdentity: "stable",
		Machine:     "new-machine",
		Preference1: 200, Preference2: 2,
	}))
	assert.False(t, spool.LastAddWon(),
		"a winner replacement must not count as a new discovered identity")
	replaced, ok := spool.LastAddReplaced()
	require.True(t, ok)
	assert.Equal(t, "/sessions/old.jsonl", replaced.Path)
	require.NoError(t, spool.Add(ctx, reconciliationCandidate{
		Provider: parser.AgentCodex, Identity: "uuid", Path: "/archived/rollout-uuid.jsonl",
		Preference1: 0,
	}))
	require.NoError(t, spool.Add(ctx, reconciliationCandidate{
		Provider: parser.AgentCodex, Identity: "uuid", Path: "/sessions/2026/07/14/rollout-uuid.jsonl",
		Preference1: 1,
	}))
	require.NoError(t, spool.Add(ctx, reconciliationCandidate{
		Provider: parser.AgentClaude, Identity: "same", Path: "/sessions/old.jsonl",
		StoredPath: "remote:/sessions/old.jsonl", Machine: "old-machine",
		Preference1: 100, Preference2: 1,
	}))
	assert.False(t, spool.LastAddWon(),
		"a lower-ranked duplicate must not count as a discovered winner")

	page, err := spool.Page(ctx, reconciliationCursor{}, reconciliationPageSize)
	require.NoError(t, err)
	require.Len(t, page, 2)
	assert.Equal(t, "/sessions/new.jsonl", page[0].Path)
	assert.Equal(t, "remote:/sessions/new.jsonl", page[0].StoredPath)
	assert.Equal(t, "new-machine", page[0].Machine)
	assert.Equal(t, "/sessions/2026/07/14/rollout-uuid.jsonl", page[1].Path)
	present, err := spool.ContainsSource(
		ctx, parser.AgentClaude, "remote:/sessions/new.jsonl",
	)
	require.NoError(t, err)
	assert.True(t, present)
	present, err = spool.ContainsSource(
		ctx, parser.AgentClaude, "remote:/sessions/old.jsonl",
	)
	require.NoError(t, err)
	assert.False(t, present,
		"membership must follow the preferred candidate selected by the spool")
	present, err = spool.ContainsSourceIdentity(
		ctx, parser.AgentClaude, "remote:/sessions/new.jsonl", "stable",
	)
	require.NoError(t, err)
	assert.True(t, present)
	present, err = spool.ContainsSourceIdentity(
		ctx, parser.AgentClaude, "remote:/sessions/new.jsonl", "different",
	)
	require.NoError(t, err)
	assert.False(t, present,
		"path reuse by a different identity must not prove source membership")
}

func TestReconciliationSpoolCarriesWinningSourceState(t *testing.T) {
	t.Parallel()
	archivePath := filepath.Join(t.TempDir(), "sessions.db")
	spool, err := newReconciliationSpool(t.Context(), archivePath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, spool.CloseAndRemove(t.Context())) })

	ctx := t.Context()
	oldState := parser.ReconciliationSourceState{
		Version: 1,
		Payload: []byte("old"),
	}
	newState := parser.ReconciliationSourceState{
		Version: 1,
		Payload: []byte("new"),
	}
	require.NoError(t, spool.Add(ctx, reconciliationCandidate{
		Provider: parser.AgentOpenCode, Identity: "same", Path: "/old",
		SourceState: oldState, Preference1: 1,
	}))
	require.NoError(t, spool.Add(ctx, reconciliationCandidate{
		Provider: parser.AgentOpenCode, Identity: "same", Path: "/new",
		SourceState: newState, Preference1: 2,
	}))

	page, err := spool.Page(ctx, reconciliationCursor{}, reconciliationPageSize)
	require.NoError(t, err)
	require.Len(t, page, 1)
	assert.Equal(t, "/new", page[0].Path)
	assert.Equal(t, newState.Version, page[0].SourceState.Version)
	assert.Equal(t, newState.Payload, page[0].SourceState.Payload)
}

func TestReconciliationSpoolFallsBackForOversizedSourceState(t *testing.T) {
	t.Parallel()
	spool, err := newReconciliationSpool(t.Context(), filepath.Join(t.TempDir(), "sessions.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, spool.CloseAndRemove(t.Context())) })

	err = spool.Add(t.Context(), reconciliationCandidate{
		Provider: parser.AgentOpenCode, Identity: "large", Path: "/large",
		SourceState: parser.ReconciliationSourceState{
			Version: 1,
			Payload: make([]byte, maxReconciliationSourceStateBytes+1),
		},
	})
	require.NoError(t, err)
	page, err := spool.Page(t.Context(), reconciliationCursor{}, reconciliationPageSize)
	require.NoError(t, err)
	require.Len(t, page, 1)
	assert.Zero(t, page[0].SourceState.Version,
		"oversized optional state must fall back to authoritative rehydration")
	assert.Empty(t, page[0].SourceState.Payload)
}

func TestSQLiteScratchDSNEscapesPortablePaths(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		path string
		want string
	}{
		{
			name: "posix special characters",
			path: "/tmp/archive #?%/reconcile.db",
			want: "file:/tmp/archive%20%23%3F%25/reconcile.db?_stmt_cache_size=64",
		},
		{
			name: "windows drive",
			path: `C:\Data\archive #?%\reconcile.db`,
			want: "file:/C:/Data/archive%20%23%3F%25/reconcile.db?_stmt_cache_size=64",
		},
		{
			name: "windows UNC",
			path: `\\server\share\archive #%\reconcile.db`,
			want: `\\server\share\archive #%\reconcile.db?_stmt_cache_size=64`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, sqliteScratchDSN(tc.path))
		})
	}
}

func TestReconciliationSpoolPagesStayBoundedAndCleanup(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	spool, err := newReconciliationSpool(t.Context(), filepath.Join(dir, "sessions.db"))
	require.NoError(t, err)
	path := spool.path
	assert.Equal(t, dir, filepath.Dir(path))

	for i := range reconciliationPageSize*3 + 17 {
		require.NoError(t, spool.Add(t.Context(), reconciliationCandidate{
			Provider: parser.AgentClaude,
			Identity: assertSessionIdentity(i),
			Path:     filepath.Join(dir, assertSessionIdentity(i)+".jsonl"),
		}))
	}

	var cursor reconciliationCursor
	var total int
	for {
		page, err := spool.Page(t.Context(), cursor, reconciliationPageSize)
		require.NoError(t, err)
		assert.LessOrEqual(t, len(page), reconciliationPageSize)
		if len(page) == 0 {
			break
		}
		total += len(page)
		cursor = page[len(page)-1].Cursor()
	}
	assert.Equal(t, reconciliationPageSize*3+17, total)
	assert.Equal(t, reconciliationPageSize, spool.Metrics().MaxSpoolPageRows)

	require.NoError(t, spool.CloseAndRemove(t.Context()))
	for _, suffix := range []string{"", "-wal", "-shm"} {
		_, err := os.Stat(path + suffix)
		assert.ErrorIs(t, err, os.ErrNotExist)
	}
}

func TestReconciliationSpoolNonAuthoritativeScopesStayPageBounded(t *testing.T) {
	t.Parallel()
	spool, err := newReconciliationSpool(t.Context(), filepath.Join(t.TempDir(), "sessions.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, spool.CloseAndRemove(t.Context())) })

	ctx := t.Context()
	require.NoError(t, spool.Add(ctx, reconciliationCandidate{
		Provider: parser.AgentTrae,
		Identity: "candidate",
		Path:     "/trae/candidate/state.vscdb",
	}))
	_, err = spool.Page(ctx, reconciliationCursor{}, reconciliationPageSize)
	require.NoError(t, err, "candidate paging must seal the discovery transaction")

	const scopeCount = reconciliationPageSize*3 + 17
	for start := 0; start < scopeCount; start += reconciliationPageSize {
		end := min(start+reconciliationPageSize, scopeCount)
		scopes := make([]reconciliationSourceScope, 0, end-start)
		for i := start; i < end; i++ {
			scopes = append(scopes, reconciliationSourceScope{
				Provider: parser.AgentTrae,
				Path:     filepath.Join("/trae", assertSessionIdentity(i), "state.vscdb"),
			})
		}
		require.NoError(t, spool.AddNonAuthoritativeScopes(ctx, scopes))
	}

	for _, i := range []int{0, reconciliationPageSize, scopeCount - 1} {
		present, queryErr := spool.ContainsNonAuthoritativeScope(
			ctx, parser.AgentTrae,
			filepath.Join("/trae", assertSessionIdentity(i), "state.vscdb"),
		)
		require.NoError(t, queryErr)
		assert.True(t, present, "scope %d must remain queryable from disk", i)
	}
	present, err := spool.ContainsNonAuthoritativeScope(
		ctx, parser.AgentTrae, filepath.Join("/trae", "absent", "state.vscdb"),
	)
	require.NoError(t, err)
	assert.False(t, present)
	assert.Equal(t, reconciliationPageSize,
		spool.Metrics().MaxNonAuthoritativeScopeRows,
		"disk-backed cardinality may grow, but one retained write batch must stay page-bounded")
}

func TestReconciliationSpoolProtectsOnlyBlockedDescendants(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	spool, err := newReconciliationSpool(t.Context(), filepath.Join(root, "sessions.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, spool.CloseAndRemove(t.Context())) })
	const agent parser.AgentType = "filesystem"
	blocked := filepath.Join(root, "blocked")
	leaf := filepath.Join(root, "source.jsonl")
	require.NoError(t, spool.AddNonAuthoritativeScopes(t.Context(), []reconciliationSourceScope{
		{Provider: agent, Path: blocked, Subtree: true},
		{Provider: agent, Path: leaf},
	}))
	require.NoError(t, spool.AddNonAuthoritativeScopes(t.Context(), []reconciliationSourceScope{
		{Provider: agent, Path: blocked},
	}))
	for _, tc := range []struct {
		path string
		want bool
	}{
		{blocked, true},
		{filepath.Join(blocked, "child", "session.jsonl"), true},
		{blocked + "-sibling", false},
		{blocked + "#sibling.jsonl", false},
		{filepath.Join(blocked+"#sibling", "session.jsonl"), false},
		{leaf, true},
		{leaf + "#sibling", false},
		{filepath.Join(leaf, "child.jsonl"), false},
		{filepath.Join(root, "healthy.jsonl"), false},
	} {
		got, err := spool.ContainsNonAuthoritativeScope(t.Context(), agent, tc.path)
		require.NoError(t, err)
		assert.Equal(t, tc.want, got, tc.path)
	}
}

func TestReconciliationSpoolRelativeSubtreeExclusions(t *testing.T) {
	t.Parallel()
	cwd, err := os.Getwd()
	require.NoError(t, err)
	windows := runtime.GOOS == "windows"
	for _, tc := range []struct {
		name, root, path string
		want             bool
	}{
		{"native relative", filepath.Join("sessions", "blocked"), filepath.Join("sessions", "blocked", "session.jsonl"), true},
		{"relative scope absolute source", filepath.Join("sessions", "blocked"), filepath.Join(cwd, "sessions", "blocked", "session.jsonl"), true},
		{"Windows separators", `sessions\blocked`, `sessions\blocked\session.jsonl`, windows},
		{"mixed separators", `sessions\blocked`, "sessions/blocked/session.jsonl", windows},
		{"Windows case variants", `Sessions\Blocked`, "SESSIONS/blocked/session.jsonl", windows},
		{"literal backslash component", `sessions\blocked`, filepath.Join(`sessions\blocked`, "session.jsonl"), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			spool, err := newReconciliationSpool(t.Context(), filepath.Join(t.TempDir(), "sessions.db"))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, spool.CloseAndRemove(t.Context())) })
			const agent parser.AgentType = "filesystem"
			require.NoError(t, spool.AddNonAuthoritativeScopes(t.Context(), []reconciliationSourceScope{{
				Provider: agent, Path: tc.root, Subtree: true,
			}}))
			var protected []bool
			for _, path := range []string{tc.root, tc.path} {
				got, err := spool.ContainsNonAuthoritativeScope(t.Context(), agent, path)
				require.NoError(t, err)
				protected = append(protected, got)
			}
			assert.Equal(t, []bool{true, tc.want}, protected)
		})
	}
}

func TestReconciliationSpoolCancellationAndClosedErrors(t *testing.T) {
	t.Parallel()
	spool, err := newReconciliationSpool(t.Context(), filepath.Join(t.TempDir(), "sessions.db"))
	require.NoError(t, err)
	path := spool.path

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, spool.Add(ctx, reconciliationCandidate{
		Provider: parser.AgentClaude, Identity: "cancelled", Path: "/cancelled",
	}), context.Canceled)

	require.NoError(t, spool.closeDB(ctx))
	err = spool.Add(t.Context(), reconciliationCandidate{
		Provider: parser.AgentClaude, Identity: "closed", Path: "/closed",
	})
	require.Error(t, err)
	require.NotErrorIs(t, err, context.Canceled)
	_, err = spool.Page(t.Context(), reconciliationCursor{}, reconciliationPageSize)
	require.Error(t, err)

	require.NoError(t, spool.CloseAndRemove(ctx))
	_, err = os.Stat(path)
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func assertSessionIdentity(i int) string {
	return fmt.Sprintf("session-%06d", i)
}
