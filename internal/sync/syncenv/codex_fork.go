package syncenv

import (
	"path/filepath"
	"testing"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/testjsonl"
)

// Session IDs and the timestamp of the fork that NewCodexFork prepares.
const (
	CodexForkParent = "11111111-1111-4111-8111-111111111111"
	CodexForkChild  = "22222222-2222-4222-8222-222222222222"
	CodexForkTime   = "2026-09-01T10:00:00Z"
)

// NewCodexFork returns an engine over an empty root, its archive, the child
// and parent rollout paths, and the session meta line of the child. The caller
// writes the rollouts. Codex rollouts of at least stage bytes are staged.
func NewCodexFork(t *testing.T, stage int64, agent parser.AgentType) (engine *sync.Engine, archive *archivedb.DB, childPath, parentPath, childMeta string) {
	t.Helper()
	root := t.TempDir()
	childPath = filepath.Join(root, "rollout-2026-09-01T11-00-00-"+CodexForkChild+".jsonl")
	parentPath = filepath.Join(root, "rollout-2026-09-01T10-00-00-"+CodexForkParent+".jsonl")
	childMeta = testjsonl.JoinJSONL(testjsonl.CodexForkedSessionMetaJSON(CodexForkChild, CodexForkParent, "/work/project", "user", CodexForkTime))
	archive = dbtest.OpenTestDB(t)
	engine = sync.NewEngine(t.Context(), archive, sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{agent: {root}}, Machine: "local", DisableFilesystemProjectDiscovery: true, StagedCodexParseMinBytes: stage})
	t.Cleanup(engine.Close)
	return engine, archive, childPath, parentPath, childMeta
}
