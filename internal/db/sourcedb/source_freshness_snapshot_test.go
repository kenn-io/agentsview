package sourcedb

import (
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/parser"
)

// The snapshot must answer exactly what the per-file queries it replaces
// answer, for rows that are active, user-deleted, source-missing, or shared
// between agents.
func TestSourceFreshnessSnapshotMatchesLiveQueries(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	dir := t.TempDir()
	paths := map[string]string{
		"active":        dir + "/active.jsonl",
		"twoRows":       dir + "/two.jsonl",
		"deleted":       dir + "/deleted.jsonl",
		"missing":       dir + "/missing.jsonl",
		"shared":        dir + "/shared.jsonl",
		"unknown":       dir + "/unknown.jsonl",
		"staleOnly":     dir + "/stale.jsonl",
		"nullSize":      dir + "/null-size.jsonl",
		"nullMtime":     dir + "/null-mtime.jsonl",
		"negativeMtime": dir + "/negative-mtime.jsonl",
		"freebuff":      dir + "/freebuff.jsonl",
	}
	var lookupPaths []string
	for _, path := range paths {
		lookupPaths = append(lookupPaths, path)
	}
	coretest.InsertSessionWithSourcePath(t, d.DB, "a", "claude", paths["active"])
	coretest.InsertSessionWithSourcePath(t, d.DB, "t1", "claude", paths["twoRows"])
	coretest.InsertSessionWithSourcePath(t, d.DB, "t2", "claude", paths["twoRows"])
	coretest.InsertSessionWithSourcePath(t, d.DB, "d", "claude", paths["deleted"])
	coretest.InsertSessionWithSourcePath(t, d.DB, "m", "claude", paths["missing"])
	coretest.InsertSessionWithSourcePath(t, d.DB, "s1", "codex", paths["shared"])
	coretest.InsertSessionWithSourcePath(t, d.DB, "s2", "traex", paths["shared"])
	coretest.InsertSessionWithSourcePath(t, d.DB, "st", "claude", paths["staleOnly"])
	coretest.InsertSessionWithSourcePath(t, d.DB, "ns", "claude", paths["nullSize"])
	coretest.InsertSessionWithSourcePath(t, d.DB, "nm", "claude", paths["nullMtime"])
	coretest.InsertSessionWithSourcePath(t, d.DB, "neg-null", "claude", paths["negativeMtime"])
	coretest.InsertSessionWithSourcePath(t, d.DB, "neg", "claude", paths["negativeMtime"])
	coretest.InsertSessionWithSourcePath(t, d.DB, "fb", "freebuff", paths["freebuff"])
	for _, q := range []string{
		`UPDATE sessions SET file_size=NULL, file_mtime=100 WHERE id='ns'`,
		`UPDATE sessions SET file_size=10, file_mtime=NULL WHERE id IN ('nm','neg-null')`,
		`UPDATE sessions SET project='negative', file_size=10, file_mtime=-1 WHERE id='neg'`,
		`UPDATE sessions SET project='p', file_size=10, file_mtime=100, data_version=` + strconv.Itoa(db.CurrentDataVersion()) + ` WHERE id IN ('a','d','m','s1','st','fb')`,
		`UPDATE sessions SET project='old', file_size=10, file_mtime=50,  data_version=` + strconv.Itoa(db.CurrentDataVersion()) + ` WHERE id='t1'`,
		`UPDATE sessions SET project='new', file_size=10, file_mtime=200, data_version=1 WHERE id='t2'`,
		`UPDATE sessions SET project='p', file_size=10, file_mtime=100, data_version=` + strconv.Itoa(db.CurrentDataVersion()) + ` WHERE id='s2'`,
		`UPDATE sessions SET deleted_at='2026-01-01T00:00:00Z' WHERE id='d'`,
		`UPDATE sessions SET source_missing_at='2026-01-01T00:00:00Z' WHERE id='m'`,
		`UPDATE sessions SET data_version=1 WHERE id='st'`,
	} {
		_, err := d.Writer().Exec(ctx, q)
		require.NoError(t, err, q)
	}
	_, err := d.Writer().Exec(ctx,
		`INSERT INTO provider_freshness (agent, file_path, stat_hash, updated_at)
		 VALUES ('claude', ?, 42, '2026-01-01T00:00:00Z')`, paths["active"])
	require.NoError(t, err)
	require.NoError(t, d.UpsertProviderStatHash(ctx, parser.AgentCodebuff, paths["freebuff"], 84))

	snap, err := d.LoadSourceFreshnessSnapshot(ctx, []parser.AgentType{parser.AgentClaude, parser.AgentCodex, parser.AgentTraeX, parser.AgentCodebuff}, lookupPaths)
	require.NoError(t, err)

	for name, path := range paths {
		for _, agent := range []string{"claude", "codex", "traex", "codebuff", "freebuff"} {
			_, _, liveFound := d.GetFileInfoByAgentPath(ctx, path, agent)
			project, version, _, _, liveActive := d.GetSourceRepairStateByAgentPath(ctx, path, agent)
			snapProject, snapVersion, active, found := snap.State(agent, path)
			require.Equal(t, liveFound, found, "%s/%s row presence", name, agent)
			if !found {
				continue
			}
			assert.Equal(t, liveActive, active, "%s/%s active", name, agent)
			assert.Equal(t, project, snapProject, "%s/%s project", name, agent)
			assert.Equal(t, version, snapVersion, "%s/%s data version", name, agent)
		}
	}
	// Ties can choose different projects under SQLite's query plans. The caller
	// must query live instead of imposing a new tie order.
	_, err = d.Writer().Exec(ctx, `UPDATE sessions SET file_mtime=100 WHERE id IN ('t1','t2')`)
	require.NoError(t, err)
	snapTie, err := d.LoadSourceFreshnessSnapshot(ctx, []parser.AgentType{parser.AgentClaude}, lookupPaths)
	require.NoError(t, err)
	_, _, _, okTie := snapTie.State("claude", paths["twoRows"])
	assert.False(t, okTie)
	filtered, err := d.LoadSourceFreshnessSnapshot(ctx, []parser.AgentType{parser.AgentCodex}, lookupPaths)
	require.NoError(t, err)
	_, okFiltered := filtered.StatHash("claude", paths["active"])
	assert.False(t, okFiltered)
	_, _, _, okFiltered = filtered.State("claude", paths["active"])
	assert.False(t, okFiltered)

	h, ok := snap.StatHash("claude", paths["active"])
	assert.True(t, ok)
	assert.EqualValues(t, 42, h)
	_, ok = snap.StatHash("codex", paths["active"])
	assert.False(t, ok)
	h, ok = snap.StatHash("codebuff", paths["freebuff"])
	assert.True(t, ok)
	liveHash, livePresent, err := d.GetProviderStatHash(ctx, parser.AgentCodebuff, paths["freebuff"])
	require.NoError(t, err)
	assert.Equal(t, livePresent, ok)
	assert.Equal(t, liveHash, h)
	_, ok = snap.StatHash("freebuff", paths["freebuff"])
	assert.False(t, ok)
	var nilSnap *db.SourceFreshnessSnapshot
	_, _, _, ok = nilSnap.State("claude", paths["active"])
	assert.False(t, ok)
}
