package parsediff_test

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"go.kenn.io/agentsview/internal/archivedb"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/sync/parsediff"
)

func TestParseDiffAntigravityCLIImplicitPlaceholders(t *testing.T) {
	t.Parallel()
	const (
		emptyID     = "a1a1aaaa-1111-2222-3333-444455556666"
		curatedID   = "b2b2bbbb-1111-2222-3333-555566667777"
		populatedID = "c3c3cccc-1111-2222-3333-666677778888"
	)
	root := t.TempDir()
	implDir := filepath.Join(root, "implicit")
	require.NoError(t, os.MkdirAll(implDir, 0o755))

	emptyPath := filepath.Join(implDir, emptyID+".pb")
	curatedPath := filepath.Join(implDir, curatedID+".pb")
	populatedPath := filepath.Join(implDir, populatedID+".pb")
	for _, p := range []string{emptyPath, curatedPath, populatedPath} {
		require.NoError(t, os.WriteFile(p, []byte("opaque-encrypted-pb"), 0o600))
	}
	historyPath := filepath.Join(root, "history.jsonl")
	require.NoError(t, os.WriteFile(historyPath, []byte(
		`{"conversationId":"`+populatedID+`","workspace":"/tmp/proj-diff","display":"kept prompt","timestamp":1785232800000}`+"\n",
	), 0o600))

	archivePath := filepath.Join(t.TempDir(), "archive.db")
	database, err := archivedb.Wrap(db.OpenIsolated(t.Context(), archivePath))
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, database.Close()) })

	cfg := sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentAntigravityCLI: {root}},
		Machine:   "local",
	}
	engine := sync.NewEngine(t.Context(), database, cfg)
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

	emptySessionID := "antigravity-cli:implicit-" + emptyID
	curatedSessionID := "antigravity-cli:implicit-" + curatedID
	populatedSessionID := "antigravity-cli:implicit-" + populatedID

	raw, err := sql.Open("agentsview_archive_sqlite3", archivePath)
	require.NoError(t, err)
	_, err = raw.ExecContext(t.Context(), `
		INSERT INTO sessions(id, project, machine, agent, display_name, message_count, started_at, ended_at, file_path, data_version)
		VALUES
			(?, '', 'local', 'antigravity-cli', NULL, 0, '2026-07-28T09:00:00Z', '2026-07-28T09:00:00Z', ?, ?),
			(?, '', 'local', 'antigravity-cli', 'Keep in diff', 0, '2026-07-28T09:00:00Z', '2026-07-28T09:00:00Z', ?, ?)`,
		emptySessionID, emptyPath, db.CurrentDataVersion(),
		curatedSessionID, curatedPath, db.CurrentDataVersion())
	require.NoError(t, err)
	require.NoError(t, raw.Close())

	require.NoError(t, os.Remove(historyPath))

	report, err := parsediff.Run(t.Context(), engine, parsediff.Options{})
	require.NoError(t, err)
	assert.Zero(t, report.Totals.Changed, "kept and eligible placeholders must not report parser drift")
	assert.Equal(t, 1, report.Totals.ExcludedByParser)
	assert.Equal(t, 2, report.Totals.Skipped)

	byID := make(map[string]parsediff.DiffClass, len(report.Sessions))
	for _, s := range report.Sessions {
		byID[s.SessionID] = s.Class
	}
	assert.Equal(t, parsediff.DiffExcluded, byID[emptySessionID])
	assert.Equal(t, parsediff.DiffSkipped, byID[curatedSessionID])
	assert.Equal(t, parsediff.DiffSkipped, byID[populatedSessionID])
}

func TestSyncAntigravityCLIImplicitPlaceholderPreservesExternalParentLinks(t *testing.T) {
	t.Parallel()
	const (
		childLinkID  = "d1d1aaaa-1111-2222-3333-444455556666"
		parentLinkID = "d2d2bbbb-1111-2222-3333-555566667777"
		emptyID      = "d3d3cccc-1111-2222-3333-666677778888"
	)
	root := t.TempDir()
	implDir := filepath.Join(root, "implicit")
	require.NoError(t, os.MkdirAll(implDir, 0o755))

	childLinkPath := filepath.Join(implDir, childLinkID+".pb")
	parentLinkPath := filepath.Join(implDir, parentLinkID+".pb")
	emptyPath := filepath.Join(implDir, emptyID+".pb")
	for _, p := range []string{childLinkPath, parentLinkPath, emptyPath} {
		require.NoError(t, os.WriteFile(p, []byte("opaque-encrypted-pb"), 0o600))
	}

	archivePath := filepath.Join(t.TempDir(), "archive.db")
	database, err := archivedb.Wrap(db.OpenIsolated(t.Context(), archivePath))
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, database.Close()) })

	childLinkSessionID := "antigravity-cli:implicit-" + childLinkID
	parentLinkSessionID := "antigravity-cli:implicit-" + parentLinkID
	emptySessionID := "antigravity-cli:implicit-" + emptyID

	raw, err := sql.Open("agentsview_archive_sqlite3", archivePath)
	require.NoError(t, err)
	_, err = raw.ExecContext(t.Context(), `
		INSERT INTO sessions(id, project, machine, agent, message_count, started_at, ended_at, file_path, data_version)
		VALUES
			(?, '', 'local', 'antigravity-cli', 0, '2026-07-28T09:00:00Z', '2026-07-28T09:00:00Z', ?, 211),
			(?, '', 'local', 'antigravity-cli', 0, '2026-07-28T09:00:00Z', '2026-07-28T09:00:00Z', ?, 211),
			(?, '', 'local', 'antigravity-cli', 0, '2026-07-28T09:00:00Z', '2026-07-28T09:00:00Z', ?, 211),
			('claude:parent-owner', 'proj', 'local', 'claude', 1, '2026-07-28T09:00:00Z', '2026-07-28T09:01:00Z', NULL, 212),
			('claude:populated-child', 'proj', 'local', 'claude', 1, '2026-07-28T09:02:00Z', '2026-07-28T09:03:00Z', NULL, 212)`,
		childLinkSessionID, childLinkPath,
		parentLinkSessionID, parentLinkPath,
		emptySessionID, emptyPath)
	require.NoError(t, err)
	_, err = raw.ExecContext(t.Context(), `
		INSERT INTO session_external_parents(session_id, parent_session_id)
		VALUES
			(?, 'claude:parent-owner'),
			('claude:populated-child', ?)`,
		childLinkSessionID, parentLinkSessionID)
	require.NoError(t, err)
	require.NoError(t, raw.Close())

	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentAntigravityCLI: {root}},
		Machine:   "local",
	})
	t.Cleanup(engine.Close)

	diffReport, err := parsediff.Run(t.Context(), engine, parsediff.Options{
		Agents: []parser.AgentType{parser.AgentAntigravityCLI},
	})
	require.NoError(t, err)
	diffByID := make(map[string]parsediff.SessionDiff, len(diffReport.Sessions))
	for _, s := range diffReport.Sessions {
		diffByID[s.SessionID] = s
	}
	assert.Equal(t, parsediff.DiffSkipped, diffByID[childLinkSessionID].Class)
	assert.Equal(t, parsediff.DiffSkipped, diffByID[parentLinkSessionID].Class)
	assert.Equal(t, parsediff.DiffExcluded, diffByID[emptySessionID].Class)

	stats := engine.SyncAll(t.Context(), nil)
	assert.Equal(t, 1, stats.PlaceholdersDeleted())

	for _, keptID := range []string{childLinkSessionID, parentLinkSessionID} {
		kept, getErr := database.GetSession(t.Context(), keptID)
		require.NoError(t, getErr)
		assert.NotNil(t, kept, "external-parent linked session %s must be preserved", keptID)
	}
	gone, err := database.GetSession(t.Context(), emptySessionID)
	require.NoError(t, err)
	assert.Nil(t, gone, "unannotated empty placeholder must be deleted")
}
