package sessionwrite_test

import (
	"path/filepath"
	"testing"

	"go.kenn.io/agentsview/internal/archivedb"

	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/testjsonl"
)

// The *_sync_test.go files check what a whole sync writes to the archive, so
// they run the engine from outside this package.

const (
	forkReviewParent = "11111111-1111-4111-8111-111111111111"
	forkReviewChild  = "22222222-2222-4222-8222-222222222222"
	forkReviewTime   = "2026-09-01T10:00:00Z"
)

func openTestDB(tb testing.TB) *archivedb.DB {
	tb.Helper()
	return dbtest.OpenTestDB(tb)
}

func forkReviewEngine(t *testing.T, stage int64, agent parser.AgentType) (*sync.Engine, *archivedb.DB, string, string, string) {
	t.Helper()
	root := t.TempDir()
	cp := filepath.Join(root, "rollout-2026-09-01T11-00-00-"+forkReviewChild+".jsonl")
	pp := filepath.Join(root, "rollout-2026-09-01T10-00-00-"+forkReviewParent+".jsonl")
	meta := testjsonl.JoinJSONL(testjsonl.CodexForkedSessionMetaJSON(forkReviewChild, forkReviewParent, "/work/project", "user", forkReviewTime))
	d := openTestDB(t)
	e := sync.NewEngine(t.Context(), d, sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{agent: {root}}, Machine: "local", DisableFilesystemProjectDiscovery: true, StagedCodexParseMinBytes: stage})
	t.Cleanup(e.Close)
	return e, d, cp, pp, meta
}
