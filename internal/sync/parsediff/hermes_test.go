package parsediff

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/sync/syncfixture"
)

// TestParseDiffHermesLimitScopesPerSession is the per-session-keying acid
// test for Hermes/Augure Desktop's "state.db#<sessionID>" virtual path. A
// shared state.db holds two sessions; --limit 1 samples one and cuts the
// other. Before isPerSessionDBVirtualSource recognized "state.db", the cut
// sibling's virtual path collapsed to the bare state.db path and the
// --limit sample (or a parse failure) would fan out across both sessions.
func TestParseDiffHermesLimitScopesPerSession(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	stateDB := syncfixture.WriteHermesArchiveStateDB(t, root)
	syncfixture.ExecHermesState(t, stateDB, `INSERT INTO sessions
		(id, source, model, started_at, ended_at, message_count)
		VALUES ('sibling', 'cli', 'model', 1778767300, 1778767900, 1)`)
	syncfixture.ExecHermesState(t, stateDB, `INSERT INTO messages
		(session_id, role, content, timestamp)
		VALUES ('sibling', 'user', 'sibling message', 1778767310)`)

	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentHermes: {root}}, Machine: "local",
	})
	t.Cleanup(engine.Close)
	require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)

	diffEngine := sync.NewDiffEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentHermes: {root}}, Machine: "local",
	})
	t.Cleanup(diffEngine.Close)
	report, err := Run(t.Context(), diffEngine, Options{
		Agents: []parser.AgentType{parser.AgentHermes},
		Limit:  1,
	})
	require.NoError(t, err)

	assert.True(t, report.FilesLimited, "files limited")
	assert.Equal(t, Totals{
		Examined: 1, Identical: 1, Skipped: 1,
	}, report.Totals, "one session sampled, one cut")
	assert.Zero(t, report.Totals.Changed,
		"the untouched sibling must not be reported as changed")

	var skipped []SessionDiff
	for _, s := range report.Sessions {
		if s.Class == DiffSkipped {
			skipped = append(skipped, s)
		}
	}
	require.Len(t, skipped, 1, "exactly one skipped session listed")
	assert.Contains(t, skipped[0].Reason, "limit",
		"cut sibling must read as not-sampled, not as 'database-backed agent'")
}

// TestParseDiffHermesLimitOrdersByMemberRecency proves a --limit sample
// orders a Hermes database member by its own real freshness instead of an
// arbitrary zero: DiscoveredFileMtime's os.Stat fallback can't see a
// virtual "state.db#<id>" member path's on-disk existence, so every
// member used to land on mtime zero, and --limit could cut a just-changed
// session in favor of an old standalone transcript. The database member's
// row timestamp (stamped onto SourceRef.DiscoveryMTimeNS during discovery)
// now gives it a real recency to order by.
func TestParseDiffHermesLimitOrdersByMemberRecency(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	syncfixture.WriteHermesArchiveStateDB(t, root)
	stateDB := filepath.Join(root, "state.db")
	// A standalone transcript with an old file mtime: no database row, so
	// its ordering value still comes from DiscoveredFileMtime's os.Stat.
	syncfixture.WriteHermesTranscriptFile(t, filepath.Join(root, "sessions"), "old")
	oldPath := filepath.Join(root, "sessions", "old.jsonl")
	oldTime := time.Date(2020, time.January, 1, 0, 0, 0, 0, time.UTC)
	require.NoError(t, os.Chtimes(oldPath, oldTime, oldTime))

	// A database member just "changed": its row timestamp is real wall
	// time, always newer than the standalone transcript's 2020 mtime.
	fresh := time.Now()
	syncfixture.ExecHermesState(t, stateDB, fmt.Sprintf(`INSERT INTO sessions
		(id, source, model, started_at, ended_at, message_count)
		VALUES ('fresh', 'cli', 'model', %d, %d, 1)`,
		fresh.Unix(), fresh.Unix()))
	syncfixture.ExecHermesState(t, stateDB, `INSERT INTO messages
		(session_id, role, content, timestamp)
		VALUES ('fresh', 'user', 'fresh message', 1778767210)`)

	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentHermes: {root}}, Machine: "local",
	})
	t.Cleanup(engine.Close)
	require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)

	diffEngine := sync.NewDiffEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentHermes: {root}}, Machine: "local",
	})
	t.Cleanup(diffEngine.Close)
	report, err := Run(t.Context(), diffEngine, Options{
		Agents: []parser.AgentType{parser.AgentHermes},
		Limit:  1,
	})
	require.NoError(t, err)
	require.True(t, report.FilesLimited, "files limited")

	var skipped []string
	for _, s := range report.Sessions {
		if s.Class == DiffSkipped {
			skipped = append(skipped, s.SessionID)
		}
	}
	assert.NotContains(t, skipped, "hermes:fresh",
		"the just-changed database member must be the one sampled, not cut")
}

// TestParseDiffHermesPerSessionParseErrorStaysScoped proves a malformed
// session inside a shared state.db surfaces as DiffParseError attributed to
// its own "state.db#<sessionID>" virtual path, leaving an unrelated sibling
// session Identical. Before isPerSessionDBVirtualSource recognized
// "state.db", both sessions' virtual paths collapsed to the bare state.db
// path and the failure would have attributed to the sibling too.
func TestParseDiffHermesPerSessionParseErrorStaysScoped(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	stateDB := syncfixture.WriteHermesArchiveStateDB(t, root)
	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentHermes: {root}}, Machine: "local",
	})
	t.Cleanup(engine.Close)
	require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)

	// Never synced: a session row whose non-numeric started_at is listed
	// for fan-out but fails the per-session parse afterward.
	syncfixture.ExecHermesState(t, stateDB, `INSERT INTO sessions
		(id, source, model, started_at, ended_at, message_count)
		VALUES ('broken', 'cli', 'model', 'not-a-number', 1778767900, 1)`)

	diffEngine := sync.NewDiffEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentHermes: {root}}, Machine: "local",
	})
	t.Cleanup(diffEngine.Close)
	report, err := Run(t.Context(), diffEngine, Options{
		Agents: []parser.AgentType{parser.AgentHermes},
	})
	require.NoError(t, err)

	assert.Equal(t, Totals{
		Examined: 1, Identical: 1, ParseErrors: 1,
	}, report.Totals,
		"the good session compares clean; the malformed session is a parse error")

	var errEntry *SessionDiff
	for i := range report.Sessions {
		if report.Sessions[i].Class == DiffParseError {
			errEntry = &report.Sessions[i]
		}
	}
	require.NotNil(t, errEntry, "parse error entry listed")
	assert.Contains(t, errEntry.FilePath, "state.db#broken",
		"error attributed to the per-session virtual path")

	var childEntry *SessionDiff
	for i := range report.Sessions {
		if report.Sessions[i].SessionID == "hermes:child" {
			childEntry = &report.Sessions[i]
		}
	}
	if childEntry != nil {
		assert.Equal(t, DiffIdentical, childEntry.Class,
			"the sibling session must not be reported as failed")
	}
}
