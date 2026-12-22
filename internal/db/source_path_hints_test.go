package db

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestListStoredSourcePathHintsScopesByAgentAndRoot(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	root := t.TempDir()
	watchRoot := filepath.Join(root, "db")
	childPath := filepath.Join(watchRoot, "sessions", "a.jsonl")
	virtualPath := filepath.Join(watchRoot, "state.sqlite3") + "#session-a"
	uncleanPath := filepath.Join(watchRoot, "nested", "..", "nested", "b.jsonl")
	cleanPath := filepath.Join(watchRoot, "nested", "b.jsonl")
	siblingPath := filepath.Join(root, "db2", "sessions", "other.jsonl")
	otherAgentPath := filepath.Join(watchRoot, "sessions", "other-agent.jsonl")
	deletedPath := filepath.Join(watchRoot, "sessions", "deleted.jsonl")

	insertSessionWithSourcePath(t, d, "claude:child", "claude", childPath)
	insertSessionWithSourcePath(t, d, "claude:child-dup", "claude", childPath)
	insertSessionWithSourcePath(t, d, "claude:virtual", "claude", virtualPath)
	insertSessionWithSourcePath(t, d, "claude:unclean", "claude", uncleanPath)
	insertSessionWithSourcePath(t, d, "claude:sibling", "claude", siblingPath)
	insertSessionWithSourcePath(t, d, "codex:other-agent", "codex", otherAgentPath)
	insertSessionWithSourcePath(t, d, "claude:deleted", "claude", deletedPath)
	require.NoError(t, d.SoftDeleteSession(t.Context(), "claude:deleted"))

	got, err := d.ListStoredSourcePathHints("claude", storedSourcePathHintScopes(
		filepath.Join(watchRoot, "."),
		filepath.Join(root, "db2", "..", "db"),
	))

	require.NoError(t, err)
	assert.Equal(t, []string{
		cleanPath,
		childPath,
		virtualPath,
	}, got)
}

func TestListStoredSourcePathHintsHandlesHashPathsAndVirtualSuffixes(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	base := t.TempDir()

	hashRoot := filepath.Join(base, "db#prod")
	hashChild := filepath.Join(hashRoot, "sessions", "a.jsonl")
	insertSessionWithSourcePath(t, d, "claude:hash-child", "claude", hashChild)

	dbRoot := filepath.Join(base, "state.sqlite3")
	virtualPath := dbRoot + "#session-a"
	insertSessionWithSourcePath(t, d, "claude:virtual", "claude", virtualPath)

	plainRoot := filepath.Join(base, "db")
	hashSibling := filepath.Join(base, "db#backup", "sessions", "b.jsonl")
	hashVirtualSibling := plainRoot + "#session-b"
	insertSessionWithSourcePath(t, d, "claude:hash-sibling", "claude", hashSibling)
	insertSessionWithSourcePath(
		t, d, "claude:hash-virtual-sibling", "claude", hashVirtualSibling,
	)

	got, err := d.ListStoredSourcePathHints("claude", []StoredSourcePathHintScope{
		{Path: hashRoot},
		{Path: dbRoot, IncludeVirtualMembers: true},
		{Path: plainRoot},
	})

	require.NoError(t, err)
	assert.Equal(t, []string{
		hashChild,
		virtualPath,
	}, got)
}

func TestListStoredSourcePathHintsIncludesDeclaredExtensionlessVirtualMembers(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	base := t.TempDir()
	container := filepath.Join(base, "conversation")
	member := container + "#conversation-a"
	sibling := container + "-sibling#conversation-b"
	child := filepath.Join(container, "child.jsonl")
	insertSessionWithSourcePath(t, d, "visualstudio-copilot:member", "visualstudio-copilot", member)
	insertSessionWithSourcePath(t, d, "visualstudio-copilot:sibling", "visualstudio-copilot", sibling)
	insertSessionWithSourcePath(t, d, "visualstudio-copilot:child", "visualstudio-copilot", child)

	got, err := d.ListStoredSourcePathHints("visualstudio-copilot", []StoredSourcePathHintScope{{
		Path: container, IncludeVirtualMembers: true,
	}})

	require.NoError(t, err)
	assert.Equal(t, []string{member, child}, got)

	ordinary, err := d.ListStoredSourcePathHints("visualstudio-copilot", []StoredSourcePathHintScope{{
		Path: container,
	}})
	require.NoError(t, err)
	assert.Equal(t, []string{child}, ordinary,
		"ordinary prefixes must not claim hash-delimited siblings")
}

// TestListStoredSourcePathHintsLimitVirtualMembersToSingleSegments pins the
// Go re-filter (storedSourcePathHintInRoot) that trims the deliberately wide
// SQL virtual range [root+"#", root+"$") in storedSourcePathHintQuery: rows
// with an empty or nested container suffix are ordinary paths owned by other
// sources and must never surface as hints, or the changed-path force-replace
// path (providerSourceSessionOwnershipsForForceReplace) could tombstone them.
func TestListStoredSourcePathHintsLimitVirtualMembersToSingleSegments(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	root := t.TempDir()
	stateDB := filepath.Join(root, "state.db")
	member := stateDB + "#member1"
	insertSessionWithSourcePath(t, d, "hermes:member", "hermes", member)
	insertSessionWithSourcePath(
		t, d, "hermes:nested-slash", "hermes", stateDB+"#backup/session.json",
	)
	insertSessionWithSourcePath(
		t, d, "hermes:nested-backslash", "hermes", stateDB+`#a\b`,
	)
	insertSessionWithSourcePath(t, d, "hermes:empty-suffix", "hermes", stateDB+"#")

	got, err := d.ListStoredSourcePathHints("hermes", []StoredSourcePathHintScope{{
		Path: stateDB, IncludeVirtualMembers: true,
	}})

	require.NoError(t, err)
	assert.Equal(t, []string{member}, got,
		"nested and empty container suffixes are ordinary paths, not virtual members")
}

func TestListStoredSourcePathHintsEscapesLikeWildcards(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	base := t.TempDir()
	root := filepath.Join(base, "db%!_root")
	childPath := filepath.Join(root, "session.jsonl")
	insertSessionWithSourcePath(t, d, "claude:wildcard-child", "claude", childPath)

	siblingPath := filepath.Join(base, "dbX!Yroot", "session.jsonl")
	insertSessionWithSourcePath(t, d, "claude:wildcard-sibling", "claude", siblingPath)

	got, err := d.ListStoredSourcePathHints("claude", storedSourcePathHintScopes(root))

	require.NoError(t, err)
	assert.Equal(t, []string{childPath}, got)
}

func TestListStoredSourcePathHintsBatchesRootsWithoutTruncating(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	base := t.TempDir()
	var roots []string
	var seeds []storedSourcePathSeed
	var want []string
	for i := range storedSourcePathHintRootBatchSize + 17 {
		root := filepath.Join(base, fmt.Sprintf("root-%03d", i))
		roots = append(roots, root)
		if i == 0 || i == storedSourcePathHintRootBatchSize+16 {
			path := filepath.Join(root, "session.jsonl")
			seeds = append(seeds, storedSourcePathSeed{
				id:    fmt.Sprintf("claude:match-%03d", i),
				agent: "claude",
				path:  path,
			})
			want = append(want, path)
		}
	}
	for i := range 250 {
		path := filepath.Join(base, "unrelated", fmt.Sprintf("%03d.jsonl", i))
		seeds = append(seeds, storedSourcePathSeed{
			id:    fmt.Sprintf("claude:unrelated-%03d", i),
			agent: "claude",
			path:  path,
		})
	}
	insertSessionsWithSourcePaths(t, d, seeds)

	got, err := d.ListStoredSourcePathHints("claude", storedSourcePathHintScopes(roots...))

	require.NoError(t, err)
	assert.Equal(t, want, got)
}

func TestStoredSourcePathHintsLookupUsesAgentFilePathRangeSeek(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	root := t.TempDir()
	explainSQL, args := storedSourcePathHintQuery("claude", storedSourcePathHintScopes(root))
	rows, err := d.getReader().Query(t.Context(), "EXPLAIN QUERY PLAN "+explainSQL, args...)
	require.NoError(t, err)
	defer rows.Close()

	var details []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		require.NoError(t, rows.Scan(&id, &parent, &notused, &detail))
		details = append(details, detail)
	}
	require.NoError(t, rows.Err())

	plan := strings.Join(details, "\n")
	assert.Contains(t, plan, "idx_sessions_agent_file_path_active")
	assert.Contains(t, plan, "file_path>? AND file_path<?",
		"hint lookup must seek affected path ranges, not scan every source for the agent")
}

func storedSourcePathHintScopes(paths ...string) []StoredSourcePathHintScope {
	scopes := make([]StoredSourcePathHintScope, 0, len(paths))
	for _, path := range paths {
		scopes = append(scopes, StoredSourcePathHintScope{Path: path})
	}
	return scopes
}

func TestStoredSourcePathHintVirtualMemberLookupUsesBoundedRangeSeek(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	root := filepath.Join(t.TempDir(), "conversation")
	explainSQL, args := storedSourcePathHintQuery("visualstudio-copilot", []StoredSourcePathHintScope{{
		Path: root, IncludeVirtualMembers: true,
	}})
	rows, err := d.getReader().Query(t.Context(), "EXPLAIN QUERY PLAN "+explainSQL, args...)
	require.NoError(t, err)
	defer rows.Close()

	var details []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		require.NoError(t, rows.Scan(&id, &parent, &notused, &detail))
		details = append(details, detail)
	}
	require.NoError(t, rows.Err())

	plan := strings.Join(details, "\n")
	assert.Contains(t, plan, "idx_sessions_agent_file_path_active")
	assert.GreaterOrEqual(t, strings.Count(plan, "file_path>? AND file_path<?"), 2,
		"directory children and virtual members must each use bounded seeks")
}

func TestListSessionSummaryIdentitiesUnderPathUsesFilePathRangeSeek(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	root := filepath.Join(t.TempDir(), "antigravity-acp")
	lower, upper := sourcePathPrefixBounds(root)
	rows, err := d.getReader().Query(
		t.Context(),
		"EXPLAIN QUERY PLAN "+listSessionSummaryIdentitiesUnderPathQuery,
		lower, upper, "antigravity-cli",
	)
	require.NoError(t, err)
	defer rows.Close()

	var details []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		require.NoError(t, rows.Scan(&id, &parent, &notused, &detail))
		details = append(details, detail)
	}
	require.NoError(t, rows.Err())

	plan := strings.Join(details, "\n")
	assert.Contains(t, plan, "idx_sessions_file_path")
	assert.Contains(t, plan, "file_path>? AND file_path<?",
		"summary identity lookup must seek only the affected store root range")
}

func TestListSessionSummaryIdentitiesUnderPathScopesAndRetainsSessions(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	base := t.TempDir()
	storeRoot := filepath.Join(base, "antigravity-acp")
	siblingRoot := filepath.Join(base, "antigravity-acp2")

	activePath := filepath.Join(storeRoot, "conversations", "active.db")
	trashedPath := filepath.Join(storeRoot, "conversations", "trashed.db")
	missingPath := filepath.Join(storeRoot, "conversations", "missing.db")
	siblingPath := filepath.Join(siblingRoot, "conversations", "sibling.db")
	otherAgentPath := filepath.Join(storeRoot, "conversations", "other-agent.db")

	insertSessionWithSourcePath(t, d, "antigravity-cli:active", "antigravity-cli", activePath, func(s *Session) {
		s.FileHash = new("hash-active.digest")
	})
	insertSessionWithSourcePath(t, d, "antigravity-cli:trashed", "antigravity-cli", trashedPath, func(s *Session) {
		s.FileHash = new("hash-trashed.digest")
	})
	require.NoError(t, d.SoftDeleteSession(t.Context(), "antigravity-cli:trashed"))
	insertSessionWithSourcePath(t, d, "antigravity-cli:missing", "antigravity-cli", missingPath, func(s *Session) {
		s.FileHash = new("hash-missing.digest")
	})
	baselineSessionSource(t, d, defaultMachine, "antigravity-cli", missingPath)
	marked, err := d.MarkSessionSourceMissing(t.Context(), defaultMachine, "antigravity-cli", "antigravity-cli:missing", missingPath)
	require.NoError(t, err)
	require.True(t, marked)
	insertSessionWithSourcePath(t, d, "antigravity-cli:sibling", "antigravity-cli", siblingPath)
	insertSessionWithSourcePath(t, d, "antigravity:other-agent", "antigravity", otherAgentPath)

	// Remote Unix, Windows, and UNC mirrors stored under host-prefixed paths.
	remoteUnixRoot := "devbox:/home/user/.t3/userdata/providers/antigravity/h1/antigravity-acp"
	remoteUnixPath := remoteUnixRoot + "/conversations/u1.db"
	remoteUnixOtherHost := "otherbox:/home/user/.t3/userdata/providers/antigravity/h1/antigravity-acp/conversations/u2.db"
	remoteWinRoot := `winbox:C:\Users\user\.gemini\antigravity-cli`
	remoteWinPath := remoteWinRoot + `\conversations\w1.db`
	remoteUNCRoot := `winbox:\\server\share\.gemini\antigravity-cli`
	remoteUNCPath := remoteUNCRoot + `\conversations\unc1.db`
	insertSessionWithSourcePath(t, d, "devbox~antigravity-cli:u1", "antigravity-cli", remoteUnixPath, func(s *Session) {
		s.FileHash = new("hash-u1.digest")
	})
	insertSessionWithSourcePath(t, d, "otherbox~antigravity-cli:u2", "antigravity-cli", remoteUnixOtherHost)
	insertSessionWithSourcePath(t, d, "winbox~antigravity-cli:w1", "antigravity-cli", remoteWinPath, func(s *Session) {
		s.FileHash = new("hash-w1.digest")
	})
	insertSessionWithSourcePath(t, d, "winbox~antigravity-cli:unc1", "antigravity-cli", remoteUNCPath, func(s *Session) {
		s.FileHash = new("hash-unc1.digest")
	})

	gotLocal, err := d.ListSessionSummaryIdentitiesUnderPathContext(t.Context(), "antigravity-cli", storeRoot)
	require.NoError(t, err)
	assert.Equal(t, []SessionSummaryIdentity{
		{ID: "antigravity-cli:active", FilePath: activePath, FileHash: "hash-active.digest"},
		{ID: "antigravity-cli:missing", FilePath: missingPath, FileHash: "hash-missing.digest"},
		{ID: "antigravity-cli:trashed", FilePath: trashedPath, FileHash: "hash-trashed.digest"},
	}, gotLocal)

	gotUnix, err := d.ListSessionSummaryIdentitiesUnderPathContext(t.Context(), "antigravity-cli", remoteUnixRoot)
	require.NoError(t, err)
	assert.Equal(t, []SessionSummaryIdentity{
		{ID: "devbox~antigravity-cli:u1", FilePath: remoteUnixPath, FileHash: "hash-u1.digest"},
	}, gotUnix)

	gotWin, err := d.ListSessionSummaryIdentitiesUnderPathContext(t.Context(), "antigravity-cli", remoteWinRoot)
	require.NoError(t, err)
	assert.Equal(t, []SessionSummaryIdentity{
		{ID: "winbox~antigravity-cli:w1", FilePath: remoteWinPath, FileHash: "hash-w1.digest"},
	}, gotWin)

	gotUNC, err := d.ListSessionSummaryIdentitiesUnderPathContext(t.Context(), "antigravity-cli", remoteUNCRoot)
	require.NoError(t, err)
	assert.Equal(t, []SessionSummaryIdentity{
		{ID: "winbox~antigravity-cli:unc1", FilePath: remoteUNCPath, FileHash: "hash-unc1.digest"},
	}, gotUNC)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = d.ListSessionSummaryIdentitiesUnderPathContext(ctx, "antigravity-cli", storeRoot)
	require.ErrorIs(t, err, context.Canceled)
}

func TestListActiveSessionSourceOwnershipScopesPageUsesStableBoundedKeyset(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	root := t.TempDir()
	seeds := make([]storedSourcePathSeed, 0, WatchReconcileSourcePageSize+3)
	for i := range WatchReconcileSourcePageSize + 3 {
		path := filepath.Join(root, fmt.Sprintf("source-%03d.jsonl", i/2))
		seeds = append(seeds, storedSourcePathSeed{
			id: fmt.Sprintf("session-%03d", i), agent: "claude", path: path,
		})
	}
	insertSessionsWithSourcePaths(t, d, seeds)
	require.NoError(t, d.BaselineActiveSessionSourcePaths(
		t.Context(), defaultMachine, sourcePathsFromSeeds(seeds),
	))

	first, err := d.ListActiveSessionSourceOwnershipScopesPage(
		t.Context(), defaultMachine, "claude",
		[]StoredSourcePathHintScope{{Path: root}}, SessionSourceCursor{},
	)
	require.NoError(t, err)
	require.Len(t, first, WatchReconcileSourcePageSize)
	second, err := d.ListActiveSessionSourceOwnershipScopesPage(
		t.Context(), defaultMachine, "claude",
		[]StoredSourcePathHintScope{{Path: root}}, first[len(first)-1].Cursor(),
	)
	require.NoError(t, err)
	require.Len(t, second, 3)

	got := make([]SessionSourceOwnership, 0, len(first)+len(second))
	got = append(got, first...)
	got = append(got, second...)
	require.Len(t, got, len(seeds))
	for i, ownership := range got {
		assert.Equal(t, seeds[i].id, ownership.ID)
		assert.Equal(t, seeds[i].path, ownership.FilePath)
		assert.Equal(t, "claude", ownership.Agent)
	}
}

func TestListActiveSessionSourceOwnershipScopesPagePagesVirtualMembersOnce(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	root := t.TempDir()
	ownedRoot := filepath.Join(root, "z-owned")
	stateDB := filepath.Join(ownedRoot, "state.db")
	sessionsDir := filepath.Join(ownedRoot, "sessions")
	seeds := make([]storedSourcePathSeed, 0, WatchReconcileSourcePageSize+4)
	for i := range WatchReconcileSourcePageSize + 3 {
		seeds = append(seeds, storedSourcePathSeed{
			id:    fmt.Sprintf("hermes:%03d", i),
			agent: "hermes",
			path:  fmt.Sprintf("%s#member-%03d", stateDB, i),
		})
	}
	seeds = append(seeds, storedSourcePathSeed{
		id: "hermes:transcript", agent: "hermes",
		path: filepath.Join(sessionsDir, "transcript.jsonl"),
	})
	unrelated := storedSourcePathSeed{
		id: "hermes:unrelated", agent: "hermes",
		path: filepath.Join(root, "other.db") + "#member",
	}
	insertSessionsWithSourcePaths(t, d, append(seeds, unrelated))
	require.NoError(t, d.BaselineActiveSessionSourcePaths(
		t.Context(), defaultMachine,
		sourcePathsFromSeeds(append(seeds, unrelated)),
	))

	scopes := make([]StoredSourcePathHintScope, 0,
		watchReconcileOwnershipScopeBatchSize+2)
	for i := range watchReconcileOwnershipScopeBatchSize {
		scopes = append(scopes, StoredSourcePathHintScope{
			Path: filepath.Join(root, fmt.Sprintf("a-empty-scope-%02d", i)),
		})
	}
	scopes = append(scopes,
		StoredSourcePathHintScope{Path: stateDB, IncludeVirtualMembers: true},
		StoredSourcePathHintScope{Path: sessionsDir},
	)
	normalizedScopes := normalizeStoredSourcePathHintScopes(scopes)
	firstMatchingScope := len(normalizedScopes)
	for i, scope := range normalizedScopes {
		if scope.Path == stateDB || scope.Path == sessionsDir {
			firstMatchingScope = i
			break
		}
	}
	require.GreaterOrEqual(t, firstMatchingScope,
		watchReconcileOwnershipScopeBatchSize,
		"all matching scopes must be outside the first SQL batch")
	var got []SessionSourceOwnership
	var cursor SessionSourceCursor
	pageCount := 0
	for {
		page, err := d.ListActiveSessionSourceOwnershipScopesPage(
			t.Context(), defaultMachine, "hermes", scopes, cursor,
		)
		require.NoError(t, err)
		pageCount++
		got = append(got, page...)
		if len(page) < WatchReconcileSourcePageSize {
			break
		}
		cursor = page[len(page)-1].Cursor()
	}

	require.Len(t, got, len(seeds),
		"later batches must page each row once and keep sibling containers excluded")
	assert.GreaterOrEqual(t, pageCount, 2,
		"later-batch ownership must cross the global keyset page boundary")
	gotIDs := make(map[string]struct{}, len(got))
	for _, ownership := range got {
		gotIDs[ownership.ID] = struct{}{}
	}
	for _, seed := range seeds {
		assert.Contains(t, gotIDs, seed.id)
	}
	assert.NotContains(t, gotIDs, unrelated.id)
}

func TestListActiveSessionSourceOwnershipScopesPageBoundsSQLParameters(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	root := t.TempDir()
	stateDB := filepath.Join(root, "zz-state.db")
	seed := storedSourcePathSeed{
		id: "hermes:member", agent: "hermes", path: stateDB + "#member",
	}
	insertSessionsWithSourcePaths(t, d, []storedSourcePathSeed{seed})
	require.NoError(t, d.BaselineActiveSessionSourcePaths(
		t.Context(), defaultMachine, sourcePathsFromSeeds([]storedSourcePathSeed{seed}),
	))

	// Lower the reader to SQLite's older 999-variable default: each virtual
	// member scope binds six parameters, so 200 scopes need more than 1,200 in
	// one unbatched query, while each batch stays far below the limit.
	forceReaderVarLimit(t, d, 999)
	const scopeCount = 200
	scopes := make([]StoredSourcePathHintScope, 0, scopeCount)
	for i := range scopeCount - 1 {
		scopes = append(scopes, StoredSourcePathHintScope{
			Path:                  filepath.Join(root, fmt.Sprintf("aa-unrelated-%03d.db", i)),
			IncludeVirtualMembers: true,
		})
	}
	scopes = append(scopes, StoredSourcePathHintScope{
		Path: stateDB, IncludeVirtualMembers: true,
	})
	normalizedScopes := normalizeStoredSourcePathHintScopes(scopes)
	require.Equal(t, stateDB, normalizedScopes[len(normalizedScopes)-1].Path,
		"the sole matching scope must remain in the final SQL batch")

	page, err := d.ListActiveSessionSourceOwnershipScopesPage(
		t.Context(), defaultMachine, "hermes", scopes, SessionSourceCursor{},
	)
	require.NoError(t, err)
	require.Len(t, page, 1)
	assert.Equal(t, seed.id, page[0].ID)
}

func TestListActiveSessionSourceOwnershipScopesPageLimitsVirtualMembersToSingleSegments(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	root := t.TempDir()
	stateDB := filepath.Join(root, "state.db")
	member := storedSourcePathSeed{
		id: "hermes:member", agent: "hermes", path: stateDB + "#member1",
	}
	seeds := []storedSourcePathSeed{
		member,
		{id: "hermes:nested-slash", agent: "hermes", path: stateDB + "#backup/session.json"},
		{id: "hermes:nested-backslash", agent: "hermes", path: stateDB + `#a\b`},
		{id: "hermes:empty-suffix", agent: "hermes", path: stateDB + "#"},
	}
	insertSessionsWithSourcePaths(t, d, seeds)
	require.NoError(t, d.BaselineActiveSessionSourcePaths(
		t.Context(), defaultMachine, sourcePathsFromSeeds(seeds),
	))

	page, err := d.ListActiveSessionSourceOwnershipScopesPage(
		t.Context(), defaultMachine, "hermes",
		[]StoredSourcePathHintScope{{Path: stateDB, IncludeVirtualMembers: true}},
		SessionSourceCursor{},
	)

	require.NoError(t, err)
	require.Len(t, page, 1,
		"nested and empty container suffixes are ordinary paths, not virtual members")
	assert.Equal(t, member.id, page[0].ID)
	assert.Equal(t, member.path, page[0].FilePath)
}

func TestSourceBaselineRequiresObservedExactSameMachineOwnership(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	root := t.TempDir()
	observed := filepath.Join(root, "observed.jsonl")
	unobserved := filepath.Join(root, "historical.jsonl")
	foreign := filepath.Join(root, "foreign.jsonl")
	insertSessionWithSourcePath(t, d, "observed", "claude", observed)
	insertSessionWithSourcePath(t, d, "historical", "claude", unobserved)
	insertSessionWithSourcePath(t, d, "foreign", "claude", foreign, func(s *Session) {
		s.Machine = "other-machine"
	})

	require.NoError(t, d.BaselineActiveSessionSourcePaths(
		t.Context(), defaultMachine, []SessionSourcePath{
			{Agent: "claude", FilePath: observed},
			{Agent: "claude", FilePath: foreign},
		},
	))
	page, err := d.ListActiveSessionSourceOwnershipScopesPage(
		t.Context(), defaultMachine, "claude",
		[]StoredSourcePathHintScope{{Path: root}}, SessionSourceCursor{},
	)
	require.NoError(t, err)
	require.Len(t, page, 1)
	assert.Equal(t, "observed", page[0].ID)
	assert.Equal(t, defaultMachine, page[0].Machine)

	changed, err := d.MarkSessionSourceMissing(
		t.Context(), defaultMachine, "claude", "historical", unobserved,
	)
	require.NoError(t, err)
	assert.False(t, changed, "unobserved historical ownership must remain active")
	changed, err = d.MarkSessionSourceMissing(
		t.Context(), defaultMachine, "claude", "foreign", foreign,
	)
	require.NoError(t, err)
	assert.False(t, changed, "another machine cannot borrow the local baseline")
	changed, err = d.MarkSessionSourceMissing(
		t.Context(), defaultMachine, "claude", "observed", observed,
	)
	require.NoError(t, err)
	assert.True(t, changed)
}

func TestSourceBaselineDoesNotAuthorizeReassignedPath(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	root := t.TempDir()
	oldPath := filepath.Join(root, "old.jsonl")
	newPath := filepath.Join(root, "new.jsonl")
	insertSessionWithSourcePath(t, d, "session", "claude", oldPath)
	require.NoError(t, d.BaselineActiveSessionSourcePaths(
		t.Context(), defaultMachine,
		[]SessionSourcePath{{Agent: "claude", FilePath: oldPath}},
	))
	insertSessionWithSourcePath(t, d, "session", "claude", newPath)

	changed, err := d.MarkSessionSourceMissing(
		t.Context(), defaultMachine, "claude", "session", newPath,
	)
	require.NoError(t, err)
	assert.False(t, changed, "the old exact-path baseline must not authorize a new path")
	require.NoError(t, d.BaselineActiveSessionSourcePaths(
		t.Context(), defaultMachine,
		[]SessionSourcePath{{Agent: "claude", FilePath: newPath}},
	))
	changed, err = d.MarkSessionSourceMissing(
		t.Context(), defaultMachine, "claude", "session", newPath,
	)
	require.NoError(t, err)
	assert.True(t, changed)
}

func TestSourceBaselineTreatsVirtualAndLiteralHashPathsAsExact(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	root := t.TempDir()
	literal := filepath.Join(root, "project#1", "session.jsonl")
	virtual := filepath.Join(root, "container") + "#member"
	insertSessionWithSourcePath(t, d, "literal", "claude", literal)
	insertSessionWithSourcePath(t, d, "virtual", "aider", virtual)
	require.NoError(t, d.BaselineActiveSessionSourcePaths(
		t.Context(), defaultMachine, []SessionSourcePath{
			{Agent: "claude", FilePath: literal},
			{Agent: "aider", FilePath: virtual},
		},
	))

	for id, want := range map[string]string{
		"literal": literal,
		"virtual": virtual,
	} {
		var got string
		require.NoError(t, d.getReader().QueryRow(t.Context(),
			"SELECT file_path FROM local_session_source_baselines WHERE session_id = ?", id,
		).Scan(&got))
		assert.Equal(t, want, got)
	}
}

func TestSourceBaselineDoesNotRewriteAlreadyObservedOwnership(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	path := filepath.Join(t.TempDir(), "session.jsonl")
	insertSessionWithSourcePath(t, d, "session", "claude", path)
	_, err := d.getWriter().Exec(t.Context(), `
		CREATE TABLE source_baseline_update_observer (updates INTEGER NOT NULL);
		INSERT INTO source_baseline_update_observer VALUES (0);
		CREATE TRIGGER observe_source_baseline_insert
		AFTER INSERT ON local_session_source_baselines
		BEGIN
			UPDATE source_baseline_update_observer SET updates = updates + 1;
		END;
		CREATE TRIGGER observe_source_baseline_update
		AFTER UPDATE ON local_session_source_baselines
		BEGIN
			UPDATE source_baseline_update_observer SET updates = updates + 1;
		END`)
	require.NoError(t, err)
	source := []SessionSourcePath{{Agent: "claude", FilePath: path}}
	require.NoError(t, d.BaselineActiveSessionSourcePaths(
		t.Context(), defaultMachine, source,
	))
	require.NoError(t, d.BaselineActiveSessionSourcePaths(
		t.Context(), defaultMachine, source,
	))

	var updates int
	require.NoError(t, d.getReader().QueryRow(t.Context(),
		"SELECT updates FROM source_baseline_update_observer",
	).Scan(&updates))
	assert.Equal(t, 1, updates,
		"stable full syncs must not rewrite baseline rows or grow the WAL")
}

func TestRestoreSessionClearsSourceBaseline(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	path := filepath.Join(t.TempDir(), "session.jsonl")
	insertSessionWithSourcePath(t, d, "session", "claude", path)
	require.NoError(t, d.BaselineActiveSessionSourcePaths(
		t.Context(), defaultMachine,
		[]SessionSourcePath{{Agent: "claude", FilePath: path}},
	))
	require.NoError(t, d.SoftDeleteSession(t.Context(), "session"))
	restored, err := d.RestoreSession(t.Context(), "session")
	require.NoError(t, err)
	require.EqualValues(t, 1, restored)

	changed, err := d.MarkSessionSourceMissing(
		t.Context(), defaultMachine, "claude", "session", path,
	)
	require.NoError(t, err)
	assert.False(t, changed,
		"a user-restored archive row must remain visible until its source is observed again")
}

func TestMarkSessionSourceMissingRequiresExactCurrentOwner(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	root := t.TempDir()
	oldPath := filepath.Join(root, "old.jsonl")
	newPath := filepath.Join(root, "new.jsonl")
	insertSessionWithSourcePath(t, d, "same-id", "claude", newPath)
	insertSessionWithSourcePath(t, d, "other-agent", "codex", oldPath)
	baselineSessionSource(t, d, defaultMachine, "claude", newPath)
	baselineSessionSource(t, d, defaultMachine, "codex", oldPath)

	deleted, err := d.MarkSessionSourceMissing(
		t.Context(), defaultMachine, "claude", "same-id", oldPath,
	)
	require.NoError(t, err)
	assert.False(t, deleted, "a same-ID replacement at a new path is not the missing owner")
	deleted, err = d.MarkSessionSourceMissing(
		t.Context(), defaultMachine, "claude", "other-agent", oldPath,
	)
	require.NoError(t, err)
	assert.False(t, deleted, "another agent cannot be tombstoned through shared path ownership")
	deleted, err = d.MarkSessionSourceMissing(
		t.Context(), defaultMachine, "claude", "same-id", newPath,
	)
	require.NoError(t, err)
	assert.True(t, deleted)
}

func TestSourceMissingOwnershipDoesNotSatisfyFreshnessLookups(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	path := filepath.Join(t.TempDir(), "session.jsonl")
	userDeletedPath := filepath.Join(t.TempDir(), "user-deleted.jsonl")
	insertSessionWithSourcePath(t, d, "session", "claude", path)
	insertSessionWithSourcePath(t, d, "user-deleted", "claude", userDeletedPath)
	_, err := d.getWriter().Exec(t.Context(),
		`UPDATE sessions
		 SET file_size = 4096, file_mtime = 1234,
		     file_hash = 'unchanged', data_version = ?
		 WHERE id IN ('session', 'user-deleted')`,
		CurrentDataVersion(),
	)
	require.NoError(t, err)
	require.NoError(t, d.SoftDeleteSession(t.Context(), "user-deleted"))
	baselineSessionSource(t, d, defaultMachine, "claude", path)

	changed, err := d.MarkSessionSourceMissing(
		t.Context(), defaultMachine, "claude", "session", path,
	)
	require.NoError(t, err)
	require.True(t, changed)

	_, _, ok := d.GetFileInfoByPath(t.Context(), path)
	assert.False(t, ok)
	_, ok = d.GetFileHashByPath(t.Context(), path)
	assert.False(t, ok)
	assert.Zero(t, d.GetDataVersionByPath(t.Context(), path))
	_, _, _, _, ok = d.GetSourceRepairStateByPath(t.Context(), path)
	assert.False(t, ok)
	_, _, ok = d.GetSessionFileInfo(t.Context(), "session")
	assert.False(t, ok)
	_, ok = d.GetSessionFileHash(t.Context(), "session")
	assert.False(t, ok)

	storedSize, storedMtime, ok := d.GetFileInfoByPath(t.Context(), userDeletedPath)
	assert.True(t, ok, "ordinary user trash still suppresses redundant source parsing")
	assert.EqualValues(t, 4096, storedSize)
	assert.EqualValues(t, 1234, storedMtime)
	storedSize, storedMtime, ok = d.GetSessionFileInfo(t.Context(), "user-deleted")
	assert.True(t, ok, "ordinary user trash retains legacy ID freshness semantics")
	assert.EqualValues(t, 4096, storedSize)
	assert.EqualValues(t, 1234, storedMtime)
	storedHash, ok := d.GetSessionFileHash(t.Context(), "user-deleted")
	assert.True(t, ok)
	assert.Equal(t, "unchanged", storedHash)
}

func TestGetSourceRepairStateByAgentPathDoesNotBorrowAnotherAgent(
	t *testing.T,
) {
	d := testDB(t)
	path := filepath.Join(t.TempDir(), "shared.jsonl")
	insertSessionWithSourcePath(t, d, "codex:shared", "codex", path)
	_, err := d.getWriter().Exec(t.Context(),
		`UPDATE sessions
		 SET project = 'project', file_size = 64,
		     file_mtime = 128, data_version = ?
		 WHERE id = 'codex:shared'`,
		CurrentDataVersion(),
	)
	require.NoError(t, err)

	project, version, size, mtime, ok := d.GetSourceRepairStateByAgentPath(t.Context(), path, "codex")
	require.True(t, ok)
	assert.Equal(t, "project", project)
	assert.Equal(t, CurrentDataVersion(), version)
	assert.EqualValues(t, 64, size)
	assert.EqualValues(t, 128, mtime)

	_, _, _, _, ok = d.GetSourceRepairStateByAgentPath(t.Context(), path, "traex")
	assert.False(t, ok)
}

func seedSharedPathSourceOwnershipDB(tb testing.TB, count int) (*DB, string) {
	tb.Helper()
	d := testDB(tb)
	root := tb.TempDir()
	sharedPath := filepath.Join(root, "shared.jsonl")
	seeds := make([]storedSourcePathSeed, 0, count)
	for i := range count {
		seeds = append(seeds, storedSourcePathSeed{
			id: fmt.Sprintf("session-%05d", i), agent: "claude",
			path: sharedPath,
		})
	}
	insertSessionsWithSourcePaths(tb, d, seeds)
	require.NoError(tb, d.BaselineActiveSessionSourcePaths(
		tb.Context(), defaultMachine, sourcePathsFromSeeds(seeds),
	))
	return d, root
}

func TestSharedPathSourceOwnershipPageRespectsPageLimit(t *testing.T) {
	t.Parallel()
	const extra = 2
	d, root := seedSharedPathSourceOwnershipDB(t, WatchReconcileSourcePageSize+extra)
	scopes := []StoredSourcePathHintScope{{Path: root}}
	first, err := d.ListActiveSessionSourceOwnershipScopesPage(
		t.Context(), defaultMachine, "claude", scopes, SessionSourceCursor{},
	)
	require.NoError(t, err)
	require.Len(t, first, WatchReconcileSourcePageSize)

	last := first[len(first)-1]
	second, err := d.ListActiveSessionSourceOwnershipScopesPage(
		t.Context(), defaultMachine, "claude", scopes, SessionSourceCursor{
			Agent:    last.Agent,
			FilePath: last.FilePath,
			ID:       last.ID,
		},
	)
	require.NoError(t, err)
	assert.Len(t, second, extra)
}

func BenchmarkListActiveSessionSourceOwnershipScopesPage(b *testing.B) {
	for _, mult := range []int{1, 20} {
		count := WatchReconcileSourcePageSize * mult
		b.Run(fmt.Sprintf("rows_%d", count), func(b *testing.B) {
			d, root := seedSharedPathSourceOwnershipDB(b, count)
			scopes := []StoredSourcePathHintScope{{Path: root}}
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				page, err := d.ListActiveSessionSourceOwnershipScopesPage(
					b.Context(), defaultMachine, "claude", scopes, SessionSourceCursor{},
				)
				require.NoError(b, err)
				require.Len(b, page, WatchReconcileSourcePageSize)
			}
		})
	}
}

func TestActiveSessionSourceOwnershipPageUsesOrderedCoveringIndex(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	root := t.TempDir()
	likeRoot := sqliteLikeEscape(root)
	rows, err := d.getReader().Query(t.Context(), `
		EXPLAIN QUERY PLAN
		SELECT s.machine, s.agent, s.id, s.file_path
		FROM local_session_source_baselines AS b
		JOIN sessions AS s
		  ON s.id = b.session_id
		 AND s.machine = b.machine
		 AND s.agent = b.agent
		 AND s.file_path = b.file_path
		WHERE b.machine = ?
		  AND b.agent = ?
		  AND s.deleted_at IS NULL
		  AND (b.file_path = ? OR b.file_path LIKE ? ESCAPE '!')
		  AND (b.file_path > ? OR (b.file_path = ? AND b.session_id > ?))
		ORDER BY b.file_path, b.session_id
		LIMIT ?`,
		defaultMachine, "claude", root, likeRoot+string(filepath.Separator)+"%",
		"", "", "", WatchReconcileSourcePageSize,
	)
	require.NoError(t, err)
	defer rows.Close()

	var details []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		require.NoError(t, rows.Scan(&id, &parent, &notused, &detail))
		details = append(details, detail)
	}
	require.NoError(t, rows.Err())
	plan := strings.Join(details, "\n")
	assert.Contains(t, plan, "idx_local_source_baselines_ownership")
	assert.NotContains(t, plan, "USE TEMP B-TREE",
		"equal-path ownership rows must stream in id order before LIMIT")
}

func TestSessionSourceOwnershipAPIsHonorCanceledContext(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	root := t.TempDir()
	path := filepath.Join(root, "session.jsonl")
	insertSessionWithSourcePath(t, d, "session", "claude", path)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, err := d.ListActiveSessionSourceOwnershipScopesPage(
		ctx, defaultMachine, "claude",
		[]StoredSourcePathHintScope{{Path: root}}, SessionSourceCursor{},
	)
	require.ErrorIs(t, err, context.Canceled)
	_, err = d.MarkSessionSourceMissing(
		ctx, defaultMachine, "claude", "session", path,
	)
	require.ErrorIs(t, err, context.Canceled)
	active, err := d.GetSession(t.Context(), "session")
	require.NoError(t, err)
	assert.NotNil(t, active, "a canceled tombstone must not mutate the row")
}

func TestSourceMissingStateClearsThroughEverySessionUpsert(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		upsert func(*testing.T, *DB, Session) error
	}{
		{
			name: "single upsert",
			upsert: func(t *testing.T, d *DB, session Session) error {
				t.Helper()
				return d.UpsertSession(t.Context(), session)
			},
		},
		{
			name: "atomic batch upsert",
			upsert: func(t *testing.T, d *DB, session Session) error {
				t.Helper()
				result, err := d.WriteSessionBatchAtomic(t.Context(), []SessionBatchWrite{{
					Session: session, DataVersion: CurrentDataVersion(),
				}})
				require.Equal(t, 1, result.WrittenSessions)
				return err
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := testDB(t)
			root := t.TempDir()
			path := filepath.Join(root, "session.jsonl")
			insertSessionWithSourcePath(t, d, "session", "claude", path)
			baselineSessionSource(t, d, defaultMachine, "claude", path)
			changed, err := d.MarkSessionSourceMissing(
				t.Context(), defaultMachine, "claude", "session", path,
			)
			require.NoError(t, err)
			require.True(t, changed)

			var deletedAt, sourceMissingAt *string
			require.NoError(t, d.getReader().QueryRow(t.Context(),
				"SELECT deleted_at, source_missing_at FROM sessions WHERE id = ?",
				"session",
			).Scan(&deletedAt, &sourceMissingAt))
			assert.Nil(t, deletedAt)
			require.NotNil(t, sourceMissingAt)

			err = tt.upsert(t, d, Session{
				ID: "session", Project: "reappeared", Machine: defaultMachine,
				Agent: "claude", FilePath: &path,
			})
			require.NoError(t, err)
			require.NoError(t, d.getReader().QueryRow(t.Context(),
				"SELECT deleted_at, source_missing_at FROM sessions WHERE id = ?",
				"session",
			).Scan(&deletedAt, &sourceMissingAt))
			assert.Nil(t, deletedAt)
			assert.Nil(t, sourceMissingAt)
			active, err := d.GetSession(t.Context(), "session")
			require.NoError(t, err)
			require.NotNil(t, active)
			assert.Equal(t, "reappeared", active.Project)
		})
	}
}

func TestWriteSessionBatchSourceMissingRevivalReplacesRetainedMessages(
	t *testing.T,
) {
	d := testDB(t)
	path := filepath.Join(t.TempDir(), "session.jsonl")
	session := Session{
		ID: "session", Project: "project", Machine: defaultMachine,
		Agent: "claude", FilePath: &path, MessageCount: 1,
	}
	write := func(content string) {
		t.Helper()
		result, err := d.WriteSessionBatch([]SessionBatchWrite{{
			Session: session,
			Messages: []Message{{
				SessionID: "session", Ordinal: 0, Role: "user", Content: content,
			}},
			DataVersion: CurrentDataVersion(),
		}})
		require.NoError(t, err)
		require.Equal(t, 1, result.WrittenSessions)
	}

	write("old content")
	baselineSessionSource(t, d, defaultMachine, "claude", path)
	changed, err := d.MarkSessionSourceMissing(
		t.Context(), defaultMachine, "claude", "session", path,
	)
	require.NoError(t, err)
	require.True(t, changed)

	write("new content")
	messages, err := d.GetAllMessages(t.Context(), "session")
	require.NoError(t, err)
	require.Len(t, messages, 1)
	assert.Equal(t, "new content", messages[0].Content,
		"source-missing revival must override append-only batch hints")
}

func TestUserTrashRemainsRejectedByEverySessionUpsert(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	insertSession(t, d, "session", "project")
	require.NoError(t, d.SoftDeleteSession(t.Context(), "session"))

	err := d.UpsertSession(t.Context(), Session{ID: "session", Project: "changed"})
	require.ErrorIs(t, err, ErrSessionTrashed)
	result, err := d.WriteSessionBatchAtomic(t.Context(), []SessionBatchWrite{{
		Session:     Session{ID: "session", Project: "changed"},
		DataVersion: CurrentDataVersion(),
	}})
	require.ErrorIs(t, err, ErrSessionTrashed)
	assert.Equal(t, 1, result.ExcludedSessions)

	var cause *string
	require.NoError(t, d.getReader().QueryRow(t.Context(),
		"SELECT deletion_cause FROM sessions WHERE id = ?", "session",
	).Scan(&cause))
	assert.Nil(t, cause, "legacy and user trash keep the established NULL cause")
}

func TestSourceMissingTombstoneIsNotUserTrash(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	root := t.TempDir()
	missingPath := filepath.Join(root, "missing.jsonl")
	userPath := filepath.Join(root, "user.jsonl")
	insertSessionWithSourcePath(t, d, "missing", "claude", missingPath)
	insertSessionWithSourcePath(t, d, "user", "claude", userPath)
	baselineSessionSource(t, d, defaultMachine, "claude", missingPath)
	changed, err := d.MarkSessionSourceMissing(
		t.Context(), defaultMachine, "claude", "missing", missingPath,
	)
	require.NoError(t, err)
	require.True(t, changed)
	require.NoError(t, d.SoftDeleteSession(t.Context(), "user"))

	assert.False(t, d.IsSessionTrashed(t.Context(), "missing"))
	assert.True(t, d.IsSessionTrashed(t.Context(), "user"))
	assert.False(t, d.HasTrashedSessionByFilePath(t.Context(), missingPath, "claude"))
	assert.True(t, d.HasTrashedSessionByFilePath(t.Context(), userPath, "claude"))
	trashed, err := d.ListTrashedSessions(t.Context())
	require.NoError(t, err)
	require.Len(t, trashed, 1)
	assert.Equal(t, "user", trashed[0].ID)

	emptied, err := d.EmptyTrash(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, emptied)
	assert.False(t, d.IsSessionExcluded(t.Context(), "missing"))
	assertSessionState(t, d, "missing", false, true)
}

func insertSessionWithSourcePath(
	tb testing.TB,
	d *DB,
	id string,
	agent string,
	path string,
	opts ...func(*Session),
) {
	tb.Helper()
	insertSession(tb, d, id, "proj", append([]func(*Session){
		func(s *Session) {
			s.Agent = agent
			s.FilePath = &path
		},
	}, opts...)...)
}

type storedSourcePathSeed struct {
	id    string
	agent string
	path  string
}

func sourcePathsFromSeeds(seeds []storedSourcePathSeed) []SessionSourcePath {
	paths := make([]SessionSourcePath, 0, len(seeds))
	for _, seed := range seeds {
		paths = append(paths, SessionSourcePath{
			Agent: seed.agent, FilePath: seed.path,
		})
	}
	return paths
}

func baselineSessionSource(
	t *testing.T, d *DB, machine string, agent string, path string,
) {
	t.Helper()
	require.NoError(t, d.BaselineActiveSessionSourcePaths(
		t.Context(), machine,
		[]SessionSourcePath{{Agent: agent, FilePath: path}},
	))
}

// totalWriterChanges reads the writer connection's cumulative count of rows
// inserted, updated, or deleted. The writer pool holds a single connection,
// so deltas measure exactly the rows a write path touched.
func totalWriterChanges(t *testing.T, d *DB) int64 {
	t.Helper()
	var n int64
	require.NoError(t,
		d.getWriter().QueryRow(t.Context(), "SELECT total_changes()").Scan(&n))
	return n
}

// listBaselineOwnership returns every local_session_source_baselines row as
// session_id -> (agent, file_path) for the machine.
func listBaselineOwnership(
	t *testing.T, d *DB, machine string,
) map[string]SessionSourcePath {
	t.Helper()

	rows, err := d.Reader().Query(t.Context(), `
		SELECT session_id, agent, file_path
		FROM local_session_source_baselines WHERE machine = ?`, machine)
	require.NoError(t, err)
	defer rows.Close()
	ownership := make(map[string]SessionSourcePath)
	for rows.Next() {
		var id string
		var source SessionSourcePath
		require.NoError(t, rows.Scan(&id, &source.Agent, &source.FilePath))
		ownership[id] = source
	}
	require.NoError(t, rows.Err())
	return ownership
}

func TestBaselineActiveSessionSourcePathsSeeksAdmittedPaths(t *testing.T) {
	t.Parallel()
	for _, stats := range []string{"missing", "stale", "fresh"} {
		t.Run(stats, func(t *testing.T) {
			var d *DB
			if stats == "fresh" {
				path := filepath.Join(t.TempDir(), "fresh.db")
				require.NoError(t, os.WriteFile(path, nil, 0o600))
				var err error
				d, err = OpenFreshIsolatedContext(t.Context(), path)
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, d.Close()) })
			} else {
				d = testDB(t)
			}
			insertSessionWithSourcePath(t, d, "target", "claude", "target.jsonl")
			if stats == "stale" {
				_, err := d.getWriter().Exec(t.Context(), "ANALYZE sessions")
				require.NoError(t, err)
			}
			_, err := d.getWriter().Exec(t.Context(), `
				WITH RECURSIVE n(i) AS (
					VALUES(1) UNION ALL SELECT i + 1 FROM n WHERE i < 20
				)
				INSERT INTO sessions (id, project, machine, agent, file_path)
				SELECT 'unrelated-' || i, 'project', ?, 'claude', 'file-' || i || '.jsonl'
				FROM n`, defaultMachine)
			require.NoError(t, err)
			sources := []SessionSourcePath{{Agent: "claude", FilePath: "target.jsonl"}, {Agent: "codex", FilePath: "absent.jsonl"}}
			filter, args, ok := buildSourcePairFilter(sources)
			require.True(t, ok)
			rows, err := d.getWriter().Query(t.Context(), "EXPLAIN QUERY PLAN "+baselineActiveSessionSourcePathsQuery(filter), append([]any{defaultMachine}, args...)...)
			require.NoError(t, err)
			defer rows.Close()
			plan := strings.Join(explainQueryPlanDetails(t, rows), "\n")
			assert.Contains(t, plan, "idx_sessions_file_path (file_path=?)", plan)
			require.NoError(t, d.BaselineActiveSessionSourcePaths(t.Context(), defaultMachine, sources))
			assert.Equal(t, map[string]SessionSourcePath{"target": sources[0]}, listBaselineOwnership(t, d, defaultMachine))
		})
	}
}

// TestReplaceActiveSessionSourceBaselinesWarmPassWritesBounded pins the
// AGENTS.md cardinality rule for the watcher-proof table: a warm no-op full
// sync replays every unchanged source as an admitted candidate, and the
// replacement must not rewrite their baseline rows — write work scales with
// the changed batch, never the archive. Rejection (proof withdrawal) and
// tombstoned-session cleanup must keep working in the same pass.
func TestReplaceActiveSessionSourceBaselinesWarmPassWritesBounded(t *testing.T) {
	t.Parallel()
	for _, total := range []int{3, 2*baselinePairChunk + 7} {
		t.Run(fmt.Sprintf("sessions-%d", total), func(t *testing.T) {
			d := testDB(t)
			root := t.TempDir()
			seeds := make([]storedSourcePathSeed, 0, total)
			for i := range total {
				seeds = append(seeds, storedSourcePathSeed{
					id:    fmt.Sprintf("claude:s-%04d", i),
					agent: "claude",
					path:  filepath.Join(root, fmt.Sprintf("s-%04d.jsonl", i)),
				})
			}
			insertSessionsWithSourcePaths(t, d, seeds)
			sources := sourcePathsFromSeeds(seeds)
			require.NoError(t, d.ReplaceActiveSessionSourceBaselines(
				t.Context(), defaultMachine, sources, sources,
			))
			require.Len(t, listBaselineOwnership(t, d, defaultMachine), total)

			before := totalWriterChanges(t, d)
			require.NoError(t, d.ReplaceActiveSessionSourceBaselines(
				t.Context(), defaultMachine, sources, sources,
			))
			assert.Zero(t, totalWriterChanges(t, d)-before,
				"a warm no-op pass must not rewrite unchanged baseline rows")

			// One rejected source and one tombstoned session: the pass must
			// withdraw exactly those two proofs, independent of archive size.
			require.NoError(t, d.SoftDeleteSession(t.Context(), seeds[1].id))
			before = totalWriterChanges(t, d)
			require.NoError(t, d.ReplaceActiveSessionSourceBaselines(
				t.Context(), defaultMachine, sources, sources[1:],
			))
			assert.Equal(t, int64(2), totalWriterChanges(t, d)-before,
				"proof withdrawal must write only the changed rows")
			ownership := listBaselineOwnership(t, d, defaultMachine)
			assert.Len(t, ownership, total-2)
			assert.NotContains(t, ownership, seeds[0].id,
				"a rejected candidate must lose its deletion proof")
			assert.NotContains(t, ownership, seeds[1].id,
				"a tombstoned session must lose its deletion proof")
		})
	}
}

func TestReplaceActiveSessionSourceBaselinesRollsBackBroadProofWhenExceptionFails(
	t *testing.T,
) {
	d := testDB(t)
	path := filepath.Join(t.TempDir(), "mixed.jsonl")
	insertSessionWithSourcePath(t, d, "allowed", "claude", path)
	insertSessionWithSourcePath(t, d, "rejected", "claude", path)
	_, err := d.getWriter().Exec(t.Context(), `
		CREATE TRIGGER fail_rejected_baseline_removal
		BEFORE DELETE ON local_session_source_baselines
		WHEN OLD.session_id = 'rejected'
		BEGIN
			SELECT RAISE(FAIL, 'injected exact baseline failure');
		END;
	`)
	require.NoError(t, err)
	source := SessionSourcePath{Agent: "claude", FilePath: path}

	err = d.ReplaceActiveSessionSourceBaselinesWithExceptions(
		t.Context(), defaultMachine,
		[]SessionSourcePath{source}, []SessionSourcePath{source}, nil,
		[]SessionSourceOwnership{{
			ID: "rejected", Machine: defaultMachine,
			Agent: "claude", FilePath: path,
		}},
	)

	require.ErrorContains(t, err, "injected exact baseline failure")
	assert.Empty(t, listBaselineOwnership(t, d, defaultMachine),
		"a failed exception must roll back the source-wide baseline grant")
}

func TestListActiveSessionSourceAttributionsReturnsEveryMachine(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	root := t.TempDir()
	sharedPath := filepath.Join(root, "shared.db")
	unrelatedPath := filepath.Join(root, "unrelated.db")
	for _, seed := range []struct {
		id      string
		machine string
		path    string
	}{
		{id: "shared-a", machine: "machine-a", path: sharedPath},
		{id: "shared-b", machine: "machine-b", path: sharedPath},
		{id: "unrelated", machine: "machine-c", path: unrelatedPath},
	} {
		path := seed.path
		require.NoError(t, d.UpsertSession(t.Context(), Session{
			ID: seed.id, Project: "project", Machine: seed.machine,
			Agent: "shared-provider", FilePath: &path,
		}))
	}

	got, err := d.ListActiveSessionSourceAttributions(
		t.Context(), []SessionSourcePath{{
			Agent: "shared-provider", FilePath: sharedPath,
		}},
	)

	require.NoError(t, err)
	assert.Equal(t, []SessionSourceAttribution{
		{Machine: "machine-a", Agent: "shared-provider", FilePath: sharedPath},
		{Machine: "machine-b", Agent: "shared-provider", FilePath: sharedPath},
	}, got)
}

// TestReplaceActiveSessionSourceBaselinesReplacesMovedOwnership pins the
// delete-then-readmit end state for changed ownership: when a session's stored
// source moves, replacing the old and new pairs leaves exactly one baseline
// row carrying the new ownership.
func TestReplaceActiveSessionSourceBaselinesReplacesMovedOwnership(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	root := t.TempDir()
	oldPath := filepath.Join(root, "old.jsonl")
	newPath := filepath.Join(root, "new.jsonl")
	insertSessionWithSourcePath(t, d, "claude:moved", "claude", oldPath)
	oldSources := []SessionSourcePath{{Agent: "claude", FilePath: oldPath}}
	require.NoError(t, d.ReplaceActiveSessionSourceBaselines(
		t.Context(), defaultMachine, oldSources, oldSources,
	))

	insertSessionWithSourcePath(t, d, "claude:moved", "claude", newPath)
	both := []SessionSourcePath{
		{Agent: "claude", FilePath: oldPath},
		{Agent: "claude", FilePath: newPath},
	}
	require.NoError(t, d.ReplaceActiveSessionSourceBaselines(
		t.Context(), defaultMachine, both, both,
	))

	ownership := listBaselineOwnership(t, d, defaultMachine)
	require.Len(t, ownership, 1)
	assert.Equal(t, SessionSourcePath{Agent: "claude", FilePath: newPath},
		ownership["claude:moved"],
		"the baseline must follow the session to its new source")

	// A move whose destination is outside the replaced page still withdraws
	// the old proof: the row is no longer backed by a session with that
	// exact ownership.
	elsewhere := filepath.Join(root, "elsewhere.jsonl")
	insertSessionWithSourcePath(t, d, "claude:moved", "claude", elsewhere)
	require.NoError(t, d.ReplaceActiveSessionSourceBaselines(
		t.Context(), defaultMachine,
		[]SessionSourcePath{{Agent: "claude", FilePath: newPath}},
		[]SessionSourcePath{{Agent: "claude", FilePath: newPath}},
	))
	assert.Empty(t, listBaselineOwnership(t, d, defaultMachine),
		"proof for the vacated source must not outlive the move")
}

func insertSessionsWithSourcePaths(
	tb testing.TB,
	d *DB,
	seeds []storedSourcePathSeed,
) {
	tb.Helper()

	writes := make([]SessionBatchWrite, 0, len(seeds))
	for _, seed := range seeds {
		path := seed.path
		writes = append(writes, SessionBatchWrite{
			Session: Session{
				ID:           seed.id,
				Project:      "proj",
				Machine:      defaultMachine,
				Agent:        seed.agent,
				MessageCount: 1,
				FilePath:     &path,
			},
			DataVersion: CurrentDataVersion(),
		})
	}
	result, err := d.WriteSessionBatchAtomic(tb.Context(), writes)
	require.NoError(tb, err, "insert source path sessions")
	require.Equal(tb, len(seeds), result.WrittenSessions, "WrittenSessions")
}

func TestListStaleForkSessionOwnerships(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	path := "/sessions/project/transcript.jsonl"
	otherPath := "/sessions/project/other.jsonl"
	parentID := "primary"
	fork := func(id, machine, p string, opts ...func(*Session)) {
		t.Helper()
		insertSessionWithSourcePath(t, d, id, "claude", p, append([]func(*Session){
			func(s *Session) {
				s.Machine = machine
				s.ParentSessionID = &parentID
				s.RelationshipType = "fork"
			},
		}, opts...)...)
	}
	insertSessionWithSourcePath(t, d, parentID, "claude", path)
	fork("stale-a", "local", path)
	fork("stale-b", "remote", otherPath)
	fork("stale-deleted", "local", path)
	fork("stale-codex", "local", path, func(s *Session) { s.Agent = "codex" })
	fork("current", "local", path)
	for _, id := range []string{"stale-a", "stale-b", "stale-deleted", "stale-codex"} {
		require.NoError(t, d.SetSessionDataVersion(t.Context(), id, 0))
	}
	require.NoError(t, d.SoftDeleteSession(t.Context(), "stale-deleted"))
	require.NoError(t, d.SetSessionDataVersion(t.Context(), "current", CurrentDataVersion()))

	got, err := d.ListStaleForkSessionOwnerships(t.Context(), "claude")
	require.NoError(t, err)
	assert.ElementsMatch(t, []SessionSourceOwnership{
		{ID: "stale-a", Machine: "local", Agent: "claude", FilePath: path},
		{ID: "stale-b", Machine: "remote", Agent: "claude", FilePath: otherPath},
	}, got, "only active stale fork rows for the agent are listed")

	none, err := d.ListStaleForkSessionOwnerships(t.Context(), "gemini")
	require.NoError(t, err)
	assert.Empty(t, none)
}
