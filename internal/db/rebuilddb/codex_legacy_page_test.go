package rebuilddb

import (
	"net/url"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func legacyPageFile(rollout string) *string {
	p := "/sessions/rollout-2026-09-25T12-00-00-" + coretest.LegacyThread + "_" + rollout + ".jsonl"
	return &p
}

func migrateLegacySource(t *testing.T, liveSourceIDs ...string) *Rebuild {
	t.Helper()
	dir := t.TempDir()
	srcPath := filepath.Join(dir, "old.db")
	src := coretest.OpenUnmanaged(t, srcPath, "src")
	for _, rollout := range []string{coretest.LegacyRoll1, coretest.LegacyRoll2} {
		coretest.InsertSession(t, src, "codex:"+rollout, "project", func(s *db.Session) {
			s.Agent = "codex"
			s.FilePath = legacyPageFile(rollout)
		})
	}
	for _, q := range []string{
		`INSERT INTO session_labels(session_id,label) VALUES ('codex:` + coretest.LegacyRoll1 + `','keep')`,
		`PRAGMA user_version = 133`,
	} {
		_, err := src.Writer().Exec(t.Context(), q)
		require.NoError(t, err)
	}
	require.NoError(t, src.Close())

	dst := New(coretest.OpenUnmanaged(t, filepath.Join(dir, "new.db"), "dst"))
	t.Cleanup(func() { dst.Close() })
	coretest.InsertSession(t, dst.DB, "codex:"+coretest.LegacyThread, "project", func(s *db.Session) { s.Agent = "codex" })
	for _, id := range liveSourceIDs {
		coretest.InsertSession(t, dst.DB, id, "project", func(s *db.Session) { s.Agent = "codex" })
	}
	_, err := dst.CopyOrphanedDataFromExcluding(t.Context(), srcPath, nil)
	require.NoError(t, err)
	require.NoError(t, dst.CopySessionMetadataFrom(t.Context(), srcPath))
	return New(dst.DB)
}

func TestLegacyCodexPageMigrationSkipsPageParserRejected(t *testing.T) {
	t.Parallel()
	// The fresh parse kept codex:R1 as a plain session, so the source ID is
	// live and no canonical duplicate may appear.
	dst := migrateLegacySource(t, "codex:"+coretest.LegacyRoll1)
	ctx := t.Context()
	dup, err := dst.GetSession(ctx, "codex:"+coretest.LegacyThread+"_"+coretest.LegacyRoll1)
	require.NoError(t, err)
	assert.Nil(t, dup)
	var n int
	require.NoError(t, dst.Reader().QueryRow(ctx,
		`SELECT count(*) FROM session_labels WHERE session_id = ?`, "codex:"+coretest.LegacyRoll1).Scan(&n))
	assert.Equal(t, 1, n, "curation stays on the live ID")
	other, err := dst.GetSession(ctx, "codex:"+coretest.LegacyThread+"_"+coretest.LegacyRoll2)
	require.NoError(t, err)
	assert.NotNil(t, other, "unaffected page still migrates")
}

func TestLegacyCodexPageMigrationKeepsCurationAndRawArchiveBinding(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	srcPath := filepath.Join(dir, "old.db")
	src := coretest.OpenUnmanaged(t, srcPath, "src")
	canonical2 := "codex:" + coretest.LegacyThread + "_" + coretest.LegacyRoll2
	// Roll1 is a foreign raw-archive page; Roll2 has a legacy and a canonical row.
	archivePath := "archive://root1/" + url.PathEscape("2026/09/rollout-2026-09-25T12-00-00-"+coretest.LegacyThread+"_"+coretest.LegacyRoll1+".jsonl")
	coretest.InsertSession(t, src, "dev~codex:"+coretest.LegacyRoll1, "project", func(s *db.Session) {
		s.Agent = "codex"
		s.Machine = "dev"
		s.FilePath = &archivePath
	})
	for _, id := range []string{"codex:" + coretest.LegacyRoll2, canonical2} {
		coretest.InsertSession(t, src, id, "project", func(s *db.Session) {
			s.Agent = "codex"
			s.FilePath = legacyPageFile(coretest.LegacyRoll2)
		})
	}
	for _, q := range []string{
		`INSERT INTO raw_archive_roots VALUES ('root1','dev','dev','codex','/x','cfg')`,
		`INSERT INTO raw_archive_sessions VALUES ('dev','codex','codex:` + coretest.LegacyRoll1 + `','dev~codex:` + coretest.LegacyRoll1 + `','root1','k')`,
		`INSERT INTO starred_sessions(session_id) VALUES ('codex:` + coretest.LegacyRoll2 + `')`,
		`INSERT INTO session_labels(session_id,label) VALUES ('` + canonical2 + `','keep')`,
		`PRAGMA user_version = 133`,
	} {
		_, err := src.Writer().Exec(t.Context(), q)
		require.NoError(t, err)
	}
	require.NoError(t, src.Close())

	dst := New(coretest.OpenUnmanaged(t, filepath.Join(dir, "new.db"), "dst"))
	t.Cleanup(func() { dst.Close() })
	coretest.InsertSession(t, dst.DB, "codex:"+coretest.LegacyThread, "project", func(s *db.Session) { s.Agent = "codex" })
	coretest.InsertSession(t, dst.DB, canonical2, "project", func(s *db.Session) { s.Agent = "codex" })
	require.NoError(t, dst.CopySyncStateFrom(t.Context(), srcPath))
	_, err := dst.CopyOrphanedDataFromExcluding(t.Context(), srcPath, nil)
	require.NoError(t, err)
	require.NoError(t, dst.CopySessionMetadataFrom(t.Context(), srcPath))

	ctx := t.Context()
	var count int
	for query, args := range map[string][]any{
		`SELECT count(*) FROM starred_sessions WHERE session_id = ?`: {canonical2},
		`SELECT count(*) FROM session_labels WHERE session_id = ?`:   {canonical2},
		`SELECT count(*) FROM sessions WHERE id = ?`:                 {"dev~codex:" + coretest.LegacyThread + "_" + coretest.LegacyRoll1},
		`SELECT count(*) FROM raw_archive_sessions WHERE parser_id = ? AND session_id = ?`: {
			"codex:" + coretest.LegacyThread + "_" + coretest.LegacyRoll1, "dev~codex:" + coretest.LegacyThread + "_" + coretest.LegacyRoll1,
		},
	} {
		require.NoError(t, dst.Reader().QueryRow(ctx, query, args...).Scan(&count))
		assert.Equal(t, 1, count, query)
	}
}

func TestLegacyCodexTrashedPageLinksToThreadParsedAfterCopy(t *testing.T) {
	t.Parallel()
	// A trashed page whose rollout file is gone is copied before the parse and
	// never reparsed, so its thread link must not wait for the thread row.
	dir := t.TempDir()
	srcPath := filepath.Join(dir, "old.db")
	src := coretest.OpenUnmanaged(t, srcPath, "src")
	coretest.InsertSession(t, src, "codex:"+coretest.LegacyRoll1, "project", func(s *db.Session) {
		s.Agent = "codex"
		s.FilePath = legacyPageFile(coretest.LegacyRoll1)
	})
	ctx := t.Context()
	require.NoError(t, src.SoftDeleteSession(ctx, "codex:"+coretest.LegacyRoll1))
	_, err := src.Writer().Exec(ctx, `PRAGMA user_version = 133`)
	require.NoError(t, err)
	require.NoError(t, src.Close())

	dst := New(coretest.OpenUnmanaged(t, filepath.Join(dir, "new.db"), "dst"))
	t.Cleanup(func() { dst.Close() })
	_, err = dst.CopyTrashedDataFrom(t.Context(), srcPath)
	require.NoError(t, err)
	coretest.InsertSession(t, dst.DB, "codex:"+coretest.LegacyThread, "project", func(s *db.Session) { s.Agent = "codex" })

	var parent, relationship string
	require.NoError(t, dst.Reader().QueryRow(ctx,
		`SELECT COALESCE(parent_session_id, ''), relationship_type FROM sessions WHERE id = ?`,
		"codex:"+coretest.LegacyThread+"_"+coretest.LegacyRoll1).Scan(&parent, &relationship))
	assert.Equal(t, "codex:"+coretest.LegacyThread, parent)
	assert.Equal(t, "continuation", relationship)
}

func TestLegacyCodexTrashedPageDropsStaleSubagentParentKeepsLauncher(t *testing.T) {
	t.Parallel()
	// The old parser read a reverted subagent thread's page header as a
	// subagent of its launcher. The page continues its thread instead, but a
	// launcher override with no parser parent behind it stays.
	dir := t.TempDir()
	srcPath := filepath.Join(dir, "old.db")
	src := coretest.OpenUnmanaged(t, srcPath, "src")
	launcher := "codex:44444444-4444-4444-8444-444444444444"
	ctx := t.Context()
	for _, rollout := range []string{coretest.LegacyRoll1, coretest.LegacyRoll2} {
		coretest.InsertSession(t, src, "codex:"+rollout, "project", func(s *db.Session) {
			s.Agent = "codex"
			s.FilePath = legacyPageFile(rollout)
		})
		require.NoError(t, src.SoftDeleteSession(ctx, "codex:"+rollout))
	}
	for _, q := range []string{
		`UPDATE sessions SET parent_session_id = '` + launcher + `', parser_parent_session_id = '` + launcher +
			`', relationship_type = 'subagent' WHERE id = 'codex:` + coretest.LegacyRoll1 + `'`,
		`UPDATE sessions SET parent_session_id = '` + launcher + `', parser_parent_session_id = NULL ` +
			`WHERE id = 'codex:` + coretest.LegacyRoll2 + `'`,
		`PRAGMA user_version = 133`,
	} {
		_, err := src.Writer().Exec(ctx, q)
		require.NoError(t, err)
	}
	require.NoError(t, src.Close())

	dst := New(coretest.OpenUnmanaged(t, filepath.Join(dir, "new.db"), "dst"))
	t.Cleanup(func() { dst.Close() })
	_, err := dst.CopyTrashedDataFrom(t.Context(), srcPath)
	require.NoError(t, err)

	read := func(rollout string) (parent, parserParent, relationship string) {
		require.NoError(t, dst.Reader().QueryRow(ctx,
			`SELECT COALESCE(parent_session_id, ''), COALESCE(parser_parent_session_id, ''), relationship_type
			 FROM sessions WHERE id = ?`, "codex:"+coretest.LegacyThread+"_"+rollout).Scan(&parent, &parserParent, &relationship))
		return
	}
	parent, parserParent, relationship := read(coretest.LegacyRoll1)
	assert.Equal(t, "codex:"+coretest.LegacyThread, parent)
	assert.Equal(t, "codex:"+coretest.LegacyThread, parserParent)
	assert.Equal(t, "continuation", relationship)
	parent, parserParent, _ = read(coretest.LegacyRoll2)
	assert.Equal(t, launcher, parent, "launcher override stays")
	assert.Empty(t, parserParent)
}
