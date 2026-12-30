package rebuilddb

import (
	"path/filepath"
	"testing"

	"go.kenn.io/agentsview/internal/db/annotationdb"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestCopySessionMetadataFromPreservesLabelsAndExternalParents(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := t.TempDir()
	sourcePath := filepath.Join(dir, "source.db")
	source, err := db.Open(ctx, sourcePath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = source.Close() })
	coretest.InsertSession(t, source, "manager", "proj")
	coretest.InsertSession(t, source, "worker", "proj")
	_, err = source.SetSessionLabels(ctx, "worker", []string{"role=reviewer"})
	require.NoError(t, err)
	_, err = source.SetSessionLabels(ctx, "not-synced-yet", []string{"queued"})
	require.NoError(t, err)
	_, err = source.SetSessionExternalParent(ctx, "worker", "manager")
	require.NoError(t, err)

	destinationPath := filepath.Join(dir, "destination.db")
	destinationCore, err := db.Open(ctx, destinationPath)
	require.NoError(t, err)
	destination := New(destinationCore)
	t.Cleanup(func() { _ = destination.Close() })
	coretest.InsertSession(t, destination.DB, "manager", "proj")
	coretest.InsertSession(t, destination.DB, "worker", "proj")

	require.NoError(t, destination.CopySessionMetadataFrom(t.Context(), sourcePath))

	worker, err := destination.GetSession(ctx, "worker")
	require.NoError(t, err)
	assert.Equal(t, []string{"role=reviewer"}, worker.Labels)
	require.NotNil(t, worker.ParentSessionID)
	assert.Equal(t, "manager", *worker.ParentSessionID)
	pending, err := db.QuerySessionLabels(ctx, destination.Reader(), "not-synced-yet")
	require.NoError(t, err)
	assert.Equal(t, []string{"queued"}, pending)
}

func TestRebuildLauncherRelationshipProvenance(t *testing.T) {
	for _, tc := range []struct {
		name, saved, fresh       string
		pending, copied, trashed bool
	}{
		{name: "pending worker first parsed", fresh: "subagent", pending: true},
		{name: "reparsed native worker", fresh: "subagent"},
		{name: "reparsed ordinary worker", saved: "subagent"},
		{name: "orphan", copied: true},
		{name: "native orphan", saved: "subagent", copied: true},
		{name: "trash", copied: true, trashed: true},
		{name: "native trash", saved: "subagent", copied: true, trashed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			source := testDB(t)
			coretest.InsertSession(t, source.DB, "manager", "proj")
			if !tc.pending {
				coretest.InsertSession(t, source.DB, "worker", "proj", func(s *db.Session) { s.RelationshipType = tc.saved })
			}
			_, err := source.SetSessionExternalParent(ctx, "worker", "manager")
			require.NoError(t, err)
			_, err = source.SetSessionExternalParent(ctx, "absent", "manager")
			require.NoError(t, err)
			if tc.trashed {
				_, err = source.Writer().ExecContext(ctx, "UPDATE sessions SET deleted_at = '2026-10-01T00:00:00Z' WHERE id = 'worker'")
				require.NoError(t, err)
			}
			destination := testDB(t)
			_, err = destination.CopyTrashedDataFrom(t.Context(), source.Path())
			require.NoError(t, err)
			coretest.InsertSession(t, destination.DB, "manager", "proj")
			if !tc.copied {
				coretest.InsertSession(t, destination.DB, "worker", "proj", func(s *db.Session) {
					s.Agent = "grok"
					s.RelationshipType = tc.fresh
				})
				if !tc.pending {
					_, err = destination.SetSessionExternalParent(ctx, "worker", "manager")
					require.NoError(t, err)
					coretest.InsertSession(t, destination.DB, "worker", "proj", func(s *db.Session) { s.RelationshipType = tc.fresh })
				}
			}
			_, err = destination.CopyOrphanedDataFrom(t.Context(), source.Path())
			require.NoError(t, err)
			for range 2 {
				require.NoError(t, destination.CopySessionMetadataFrom(t.Context(), source.Path()))
			}
			link, err := destination.GetSessionExternalParent(ctx, "worker")
			require.NoError(t, err)
			assert.True(t, link.Applied)
			pending, err := destination.GetSessionExternalParent(ctx, "absent")
			require.NoError(t, err)
			assert.False(t, pending.Applied)
			want := tc.fresh
			if tc.copied {
				want = tc.saved
			}
			var parserRelationship string
			require.NoError(t, destination.Reader().QueryRowContext(ctx, "SELECT parser_relationship_type FROM sessions WHERE id = 'worker'").Scan(&parserRelationship))
			assert.Equal(t, want, parserRelationship)
			if !tc.trashed {
				exported, err := destination.GetArtifactExportSession(ctx, "worker")
				require.NoError(t, err)
				assert.Nil(t, exported.ParentSessionID)
				assert.Equal(t, want, exported.RelationshipType)
			}
			_, err = destination.ClearSessionExternalParent(ctx, "worker")
			require.NoError(t, err)
			var relationship string
			var parent *string
			require.NoError(t, destination.Reader().QueryRowContext(ctx, "SELECT relationship_type, parent_session_id FROM sessions WHERE id = 'worker'").Scan(&relationship, &parent))
			assert.Nil(t, parent)
			assert.Equal(t, want, relationship)
		})
	}
}

func TestVSCodeLegacyReplyPinConversion(t *testing.T) {
	for _, scenario := range []string{"shifted", "duplicate-old", "duplicate-new", "changed-prompt", "zero-time"} {
		writers := []string{"replace"}
		if scenario == "shifted" {
			writers = append(writers, "copy")
		}
		for _, writer := range writers {
			t.Run(scenario+"/"+writer, func(t *testing.T) {
				d := testDB(t)
				coretest.InsertSession(t, d.DB, "s1", "project", func(s *db.Session) { s.Agent = "vscode-copilot" })
				stamp := "2026-08-06T05:51:31.425Z"
				if scenario == "zero-time" {
					stamp = ""
				}
				old := []db.Message{
					{SessionID: "s1", Ordinal: 0, Role: "user", Content: "Which release?", Timestamp: stamp},
					{SessionID: "s1", Ordinal: 1, Role: "assistant", Content: "Let me check.", Timestamp: stamp},
				}
				incoming := []db.Message{
					{SessionID: "s1", Ordinal: 0, Role: "user", Content: "Earlier question", Timestamp: stamp, SourceUUID: "vscode-copilot:user:earlier"},
					{SessionID: "s1", Ordinal: 1, Role: "assistant", Content: "Earlier answer", Timestamp: stamp, SourceUUID: "vscode-copilot:assistant:earlier"},
					{SessionID: "s1", Ordinal: 2, Role: "user", Content: "Which release?", Timestamp: stamp, SourceUUID: "vscode-copilot:user:r1"},
					{SessionID: "s1", Ordinal: 3, Role: "assistant", Content: "[Tool: fetch]\nThe newest release is v2.", Timestamp: stamp, SourceUUID: "vscode-copilot:assistant:r1"},
				}
				switch scenario {
				case "shifted":
					// Matching the old text must not pin this unrelated reply too.
					incoming[1].Content = "Let me check."
				case "duplicate-old":
					extra := append([]db.Message(nil), old...)
					extra[0].Ordinal, extra[1].Ordinal = 2, 3
					old = append(old, extra...)
				case "duplicate-new":
					incoming[0].Content = "Which release?"
				case "changed-prompt":
					incoming[2].Content = "A different question"
				}
				coretest.InsertMessages(t, d.DB, old...)
				stored, err := d.GetAllMessages(t.Context(), "s1")
				require.NoError(t, err)
				note := "Release notes"
				_, err = annotationdb.New(d.DB).PinMessage(t.Context(), "s1", stored[1].ID, &note)
				require.NoError(t, err)
				beforePins, err := annotationdb.New(d.DB).ListPinnedMessages(t.Context(), "", "")
				require.NoError(t, err)
				require.Len(t, beforePins, 1)
				if writer == "copy" {
					fresh := testDB(t)
					coretest.InsertSession(t, fresh.DB, "s1", "project", func(s *db.Session) { s.Agent = "vscode-copilot" })
					coretest.InsertMessages(t, fresh.DB, incoming...)
					path := d.Path()
					require.NoError(t, d.Close())
					require.NoError(t, fresh.CopySessionMetadataFrom(t.Context(), path))
					d = fresh
				} else {
					require.NoError(t, d.ReplaceSessionMessages(t.Context(), "s1", incoming))
				}
				pins, err := annotationdb.New(d.DB).ListPinnedMessages(t.Context(), "", "")
				require.NoError(t, err)
				if scenario != "shifted" {
					assert.Empty(t, pins)
					return
				}
				require.Len(t, pins, 1)
				assert.Equal(t, 3, pins[0].Ordinal)
				assert.Equal(t, &note, pins[0].Note)
				assert.Equal(t, beforePins[0].CreatedAt, pins[0].CreatedAt)
				require.NotNil(t, pins[0].Content)
				assert.Contains(t, *pins[0].Content, "The newest release is v2.")
			})
		}
	}
}
