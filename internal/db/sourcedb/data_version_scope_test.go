package sourcedb

import (
	"context"
	"database/sql"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/parser"
)

func TestAdvanceScopedDataVersion(t *testing.T) {
	t.Cleanup(coretest.InstallDataVersionScopesForTest(map[int][]parser.AgentType{131: {parser.AgentCodebuff}}))
	for _, rollback := range []bool{false, true} {
		t.Run(strconv.FormatBool(rollback), func(t *testing.T) {
			d := testDB(t)
			ctx := t.Context()
			coretest.SeedArtifactOrigin(t, d.DB)
			versions := map[string]int{"codebuff": 130, "freebuff": 130, "claude": 130, "retry": 129}
			for id, version := range versions {
				coretest.InsertSession(t, d.DB, id, "example", func(s *db.Session) {
					s.Agent = id
					if id == "retry" {
						s.Agent = "claude"
					}
				})
				require.NoError(t, d.SetSessionDataVersion(ctx, id, version))
			}
			_, err := d.Writer().ExecContext(ctx, `UPDATE sessions SET created_at='2000-01-01T00:00:00Z', local_modified_at='2000-01-01T00:00:00Z'`)
			require.NoError(t, err)
			skips := map[string]int64{"legacy": 1, "p?agent=codebuff": 1, "p?agent=freebuff": 1, "p?agent=claude": 1}
			require.NoError(t, d.ReplaceSkippedFiles(ctx, skips))
			require.NoError(t, d.ReplaceSourceFailures(ctx, map[string]db.SourceFailure{"p?agent=freebuff": {MTimeNS: 1}, "p?agent=claude": {MTimeNS: 1}}))
			require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error { return db.WriteUserVersion(ctx, tx, 130) }))
			coretest.ClearArtifactExportQueue(t, d.DB)
			err = d.Update(ctx, func(tx *sql.Tx) error {
				if err := db.AdvanceDataVersion(ctx, tx, 131); err != nil {
					return err
				}
				if rollback {
					return context.Canceled
				}
				return nil
			})
			if rollback {
				require.ErrorIs(t, err, context.Canceled)
			} else {
				require.NoError(t, err)
				versions["claude"] = 131
			}
			for id, version := range versions {
				assert.Equal(t, version, d.GetSessionDataVersion(ctx, id))
			}
			got, err := d.LoadSkippedFiles(ctx)
			require.NoError(t, err)
			failures, err := d.LoadSourceFailures(ctx)
			require.NoError(t, err)
			if rollback {
				assert.Equal(t, skips, got)
			} else {
				var pending int
				require.NoError(t, d.Reader().QueryRow(ctx, "SELECT value FROM stats WHERE key='scoped_upgrade_pending'").Scan(&pending))
				assert.Equal(t, 131, pending)
				assert.Equal(t, map[string]int64{"p?agent=claude": 1}, got)
				assert.Len(t, failures, 1)
				assert.Equal(t, []string{"claude"}, coretest.ArtifactExportQueueIDs(t, d.DB))
				candidates, err := d.ListSessionsForMirrorWindow(ctx, "2001-01-01T00:00:00Z", nil, nil)
				require.NoError(t, err)
				assert.Empty(t, candidates, "parser bookkeeping leaves unaffected mirror candidates unchanged")
			}
		})
	}
}

func TestConditionedUpgradeInvalidatesStaleSourceCaches(t *testing.T) {
	t.Cleanup(coretest.InstallDataVersionScopesForTest(map[int][]parser.AgentType{131: {parser.AgentCursorIDE, parser.AgentCodebuff}, 132: {parser.AgentCodex}}))
	t.Cleanup(coretest.InstallDataVersionSessionScopesForTest(map[int]string{131: "id IN ('matched', 'file-matched', 'lookalike')"}))
	ctx := t.Context()
	d := testDB(t)
	for id, path := range map[string]string{"matched": "/a/state.vscdb#match", "unmatched": "/b#2/state.vscdb#other", "lookalike": "/boundary/state.vscdb2/state.vscdb#x"} {
		coretest.InsertSession(t, d.DB, id, "example", func(s *db.Session) { s.Agent = string(parser.AgentCursorIDE); s.FilePath = &path })
		require.NoError(t, d.SetSessionDataVersion(ctx, id, 130))
	}
	for id, path := range map[string]string{"file-matched": "/transcript", "file-unmatched": "/other", "windows": `C:\project#2\session.jsonl`} {
		coretest.InsertSession(t, d.DB, id, "example", func(s *db.Session) { s.Agent = string(parser.AgentFreebuff); s.FilePath = &path })
		require.NoError(t, d.SetSessionDataVersion(ctx, id, 130))
	}
	skips := map[string]int64{"/a/state.vscdb?agent=cursor-ide?source_hash=abc&data_version=1": 1, "/b#2/state.vscdb?agent=cursor-ide?source_hash=def&data_version=1": 1, "/transcript?agent=codebuff": 1, "/other?agent=codebuff": 1, "/codex?agent=codex": 1, "/boundary/state.vscdb?agent=cursor-ide": 1}
	failures := make(map[string]db.SourceFailure)
	for key := range skips {
		failures[key] = db.SourceFailure{MTimeNS: 1}
	}
	failures["/no-session?agent=codebuff"] = db.SourceFailure{MTimeNS: 1}
	require.NoError(t, d.ReplaceSkippedFiles(ctx, skips))
	require.NoError(t, d.ReplaceSourceFailures(ctx, failures))
	require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
		if err := db.WriteUserVersion(ctx, tx, 130); err != nil {
			return err
		}
		return db.AdvanceDataVersion(ctx, tx, 132)
	}))
	delete(skips, "/a/state.vscdb?agent=cursor-ide?source_hash=abc&data_version=1")
	delete(skips, "/transcript?agent=codebuff")
	delete(skips, "/other?agent=codebuff")
	assert.Equal(t, 130, d.GetSessionDataVersion(ctx, "file-unmatched"))
	assert.Equal(t, 130, d.GetSessionDataVersion(ctx, "windows"))
	assert.Equal(t, 132, d.GetSessionDataVersion(ctx, "unmatched"))
	require.NoError(t, d.UpdateCwdByAgentPath(ctx, "/other", string(parser.AgentFreebuff), "/new"))
	assert.Equal(t, db.DataVersion-1, d.GetSessionDataVersion(ctx, "file-unmatched"))
	delete(skips, "/codex?agent=codex")
	for key := range failures {
		if strings.Contains(key, "?agent=cursor-ide") || strings.Contains(key, "?agent=codebuff") || strings.Contains(key, "?agent=codex") {
			delete(failures, key)
		}
	}
	got, err := d.LoadSkippedFiles(ctx)
	require.NoError(t, err)
	assert.Equal(t, skips, got)
	gotFailures, err := d.LoadSourceFailures(ctx)
	require.NoError(t, err)
	assert.Equal(t, failures, gotFailures)
}

func TestCodexUsageVersionScope(t *testing.T) {
	for _, usageOnly := range []bool{false, true} {
		t.Run(strconv.FormatBool(usageOnly), func(t *testing.T) {
			d := testDB(t)
			for _, agent := range []parser.AgentType{parser.AgentCodex, parser.AgentTraeX, parser.AgentAugureCode, parser.AgentInterpreter, parser.AgentClaude} {
				id := string(agent)
				coretest.InsertSession(t, d.DB, id, "example", func(s *db.Session) { s.Agent = id })
				require.NoError(t, d.SetSessionDataVersion(t.Context(), id, 203))
			}
			skips := map[string]int64{"path?agent=codex": 1, "path?agent=claude": 1}
			failures := map[string]db.SourceFailure{"path?agent=codex": {MTimeNS: 1}, "path?agent=claude": {MTimeNS: 1}}
			require.NoError(t, d.ReplaceSkippedFiles(t.Context(), skips))
			require.NoError(t, d.ReplaceSourceFailures(t.Context(), failures))
			require.NoError(t, d.Update(t.Context(), func(tx *sql.Tx) error {
				if err := db.WriteUserVersion(t.Context(), tx, 203); err != nil {
					return err
				}
				return db.AdvanceDataVersionForArchive(t.Context(), tx, 204, usageOnly)
			}))
			pending, err := d.ScopedUpgradePending(t.Context())
			require.NoError(t, err)
			assert.Equal(t, usageOnly, pending)
			if usageOnly {
				delete(skips, "path?agent=codex")
				delete(failures, "path?agent=codex")
			}
			gotSkips, err := d.LoadSkippedFiles(t.Context())
			require.NoError(t, err)
			assert.Equal(t, skips, gotSkips)
			gotFailures, err := d.LoadSourceFailures(t.Context())
			require.NoError(t, err)
			assert.Equal(t, failures, gotFailures)
			for _, agent := range []parser.AgentType{parser.AgentCodex, parser.AgentTraeX, parser.AgentAugureCode, parser.AgentInterpreter, parser.AgentClaude} {
				want := 204
				if usageOnly && parser.IsCodexFormatAgent(agent) {
					want = 203
				}
				assert.Equal(t, want, d.GetSessionDataVersion(t.Context(), string(agent)), string(agent))
			}
		})
	}
}

func TestCodexUsageVersionScopeKeepsEarlierUpgrade(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	for _, agent := range []parser.AgentType{parser.AgentCodex, parser.AgentAntigravity} {
		id := string(agent)
		coretest.InsertSession(t, d.DB, id, "example", func(s *db.Session) { s.Agent = id })
		require.NoError(t, d.SetSessionDataVersion(ctx, id, 202))
	}
	require.NoError(t, d.ReplaceSkippedFiles(ctx, map[string]int64{"path?agent=codex": 1, "path?agent=antigravity": 1}))
	require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
		if err := db.WriteUserVersion(ctx, tx, 202); err != nil {
			return err
		}
		return db.AdvanceDataVersionForArchive(ctx, tx, 204, false)
	}))
	pending, err := d.ScopedUpgradePending(ctx)
	require.NoError(t, err)
	assert.True(t, pending)
	assert.Equal(t, 204, d.GetSessionDataVersion(ctx, string(parser.AgentCodex)))
	assert.Equal(t, 202, d.GetSessionDataVersion(ctx, string(parser.AgentAntigravity)))
	skips, err := d.LoadSkippedFiles(ctx)
	require.NoError(t, err)
	assert.Equal(t, map[string]int64{"path?agent=codex": 1}, skips)
}

func TestRepositoryTouchReadOnlyUpgradeScope(t *testing.T) {
	for _, usageOnly := range []bool{false, true} {
		t.Run("usageOnly="+strconv.FormatBool(usageOnly), func(t *testing.T) {
			d := testDB(t)
			ctx := t.Context()
			agents := []parser.AgentType{
				parser.AgentClaude,
				parser.AgentCodex,
				parser.AgentAntigravityCLI,
				parser.AgentCursor,
			}
			for _, agent := range agents {
				id := string(agent)
				coretest.InsertSession(t, d.DB, id, "example", func(s *db.Session) { s.Agent = id })
				require.NoError(t, d.SetSessionDataVersion(ctx, id, 212))
			}
			skips := map[string]int64{
				"path?agent=claude":          1,
				"path?agent=codex":           1,
				"path?agent=antigravity-cli": 1,
				"path?agent=cursor":          1,
			}
			require.NoError(t, d.ReplaceSkippedFiles(ctx, skips))
			require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
				if err := db.WriteUserVersion(ctx, tx, 212); err != nil {
					return err
				}
				return db.AdvanceDataVersionForArchive(ctx, tx, 213, usageOnly)
			}))
			gotSkips, err := d.LoadSkippedFiles(ctx)
			require.NoError(t, err)
			assert.NotContains(t, gotSkips, "path?agent=codex")
			assert.NotContains(t, gotSkips, "path?agent=antigravity-cli")
			assert.Contains(t, gotSkips, "path?agent=cursor")
			if usageOnly {
				assert.NotContains(t, gotSkips, "path?agent=claude")
				assert.Equal(t, 212, d.GetSessionDataVersion(ctx, string(parser.AgentClaude)))
			} else {
				assert.Contains(t, gotSkips, "path?agent=claude")
				assert.Equal(t, 213, d.GetSessionDataVersion(ctx, string(parser.AgentClaude)))
			}
			assert.Equal(t, 212, d.GetSessionDataVersion(ctx, string(parser.AgentCodex)))
			assert.Equal(t, 212, d.GetSessionDataVersion(ctx, string(parser.AgentAntigravityCLI)))
			assert.Equal(t, 213, d.GetSessionDataVersion(ctx, string(parser.AgentCursor)))
		})
	}
}
