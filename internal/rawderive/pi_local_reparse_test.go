package rawderive

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	syncer "go.kenn.io/agentsview/internal/sync"
)

// Archive reparses and attached archive sources sync a materialized manifest
// through the sync engine, which supplies the stored-path resolver with each
// parse rather than in the provider configuration. A header parent and a
// pi-subagents directory parent captured beside the child keep their links
// and labels there, as they do in hosted replay.
func TestLocalReparseKeepsPiParentLinks(t *testing.T) {
	const parent = `{"type":"session","id":"parent-header","timestamp":"2026-01-01T00:00:00Z","cwd":"/work/project"}` + "\n"
	const message = `{"type":"message","id":"u1","timestamp":"2026-01-01T00:00:01Z","message":{"role":"user","content":"archived lineage"}}` + "\n"
	for _, tc := range []struct {
		child, header, relationship string
	}{
		{
			child:        "project/parent/task/run-0/session.jsonl",
			header:       `{"type":"session","id":"delegated","timestamp":"2026-01-01T00:00:00Z","cwd":"/work/project"}`,
			relationship: "subagent",
		},
		{
			child:        "project/fork.jsonl",
			header:       `{"type":"session","id":"fork","timestamp":"2026-01-01T00:00:00Z","cwd":"/work/project","parentSession":"/captures/project/parent.jsonl"}`,
			relationship: "fork",
		},
	} {
		t.Run(tc.relationship, func(t *testing.T) {
			ctx := t.Context()
			manifest, objects := hostedCaseManifest(t, parser.AgentPi, "/captures/"+tc.child, map[string]string{
				tc.child:               tc.header + "\n" + message,
				"project/parent.jsonl": parent + message,
			})
			tree, err := (Materializer{Store: &materializerStore{objects: objects}, BaseDir: t.TempDir(), MaxTotalBytes: 1 << 20}).Materialize(ctx, manifest)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, tree.Cleanup()) })
			local, err := PrepareLocalSource(ctx, manifest, tree, "fixture", manifest.Manifest.SourceKey)
			require.NoError(t, err)
			database := dbtest.OpenTestDB(t)
			engine := syncer.NewEngine(ctx, database, local.Config)
			t.Cleanup(engine.Close)
			require.NoError(t, engine.ReparsePathsContext(ctx, []string{local.Path}))
			id := "pi:delegated"
			if tc.relationship == "fork" {
				id = "pi:fork"
			}
			session, err := database.GetSessionFull(ctx, id)
			require.NoError(t, err)
			require.NotNil(t, session)
			require.NotNil(t, session.ParentSessionID)
			assert.Equal(t, "pi:parent-header", *session.ParentSessionID)
			assert.Equal(t, tc.relationship, session.RelationshipType)
		})
	}
}
