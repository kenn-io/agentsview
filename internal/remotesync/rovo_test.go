package remotesync

import (
	"bytes"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
)

// A remote import carries only Rovo's session documents, and a Rovo CLI copy
// replaces a longer Rovo Dev copy imported earlier.
func TestRovoRemoteImport(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	base := t.TempDir()
	cli, legacy := filepath.Join(base, ".rovo", "sessions"), filepath.Join(base, ".rovodev", "sessions")
	cfg := config.Config{AgentDirs: map[parser.AgentType][]string{parser.AgentRovo: {cli, legacy}}}
	const id = "11111111-2222-4333-8444-555555555555"
	const reply = `{"kind":"response","parts":[{"part_kind":"text","content":"`
	write := func(root, history string) string {
		path := filepath.Join(root, id, "session_context.json")
		testkit.WriteSourceFile(t, path, `{"timestamp":1796115600,"prompts":[],"message_history":[`+history+`]}`)
		return path
	}
	testkit.WriteSourceFile(t, filepath.Join(cli, "empty", "metadata.json"), loginMarker)
	testkit.WriteSourceFile(t, filepath.Join(legacy, id, "subagents", "a", "session_context.json"), loginMarker)
	db := dbtest.OpenTestDB(t)
	importContents := func(want []string, contents ...string) {
		targets := resolveTargetsForTest(t, cfg)
		m, err := ServeManifest(ctx, cfg, targets)
		require.NoError(t, err)
		assert.ElementsMatch(t, want, manifestPaths(m))
		plan, err := PlanArchive(ctx, cfg, ArchiveRequest{TargetSet: targets})
		require.NoError(t, err)
		var archive bytes.Buffer
		require.NoError(t, plan.Write(ctx, &archive))
		mirror := t.TempDir()
		_, err = ExtractTarStream(ctx, &archive, mirror)
		require.NoError(t, err)
		_, err = Importer{Host: "devbox", DB: db}.ImportExtracted(ctx, targets, mirror)
		require.NoError(t, err)
		messages, err := db.GetAllMessages(ctx, "devbox~rovo:"+id)
		require.NoError(t, err)
		var got []string
		for _, message := range messages {
			got = append(got, message.Content)
		}
		assert.Equal(t, contents, got)
	}

	devCopy := write(legacy, reply+`first"}]},`+reply+`second"}]}`)
	importContents([]string{devCopy}, "first", "second")
	cliCopy := write(cli, reply+`after prune"}]}`)
	importContents([]string{devCopy, cliCopy}, "after prune")
}
