package recalldb

import (
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/annotationdb"
	"go.kenn.io/agentsview/internal/db/conversationdb"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/db/projectdb"
	"go.kenn.io/agentsview/internal/db/rebuilddb"
)

func TestCodexPageUpgradeRetainsRecallEvidence(t *testing.T) {
	const thread = "codex:11111111-1111-4111-8111-111111111111"
	const page = thread + "_22222222-2222-4222-8222-222222222222"
	for _, headPresent := range []bool{false, true} {
		t.Run(strconv.FormatBool(headPresent), func(t *testing.T) {
			ctx := t.Context()
			src := testDB(t)
			coretest.SeedRecallEvidenceWindow(t, src.DB, thread, 10, "page", "")
			path := filepath.Join(t.TempDir(), "rollout-2026-09-01T10-00-00-"+page[len("codex:"):]+".jsonl")
			_, err := src.Writer().Exec(ctx, `UPDATE sessions SET agent='codex', file_path=? WHERE id=?`, path, thread)
			require.NoError(t, err)
			original := insertVerifiedRecallSelection(t, src, "saved-fact", thread, 10, 11, []string{"tool-a"})
			_, err = src.EnsureExtractGeneration(ctx, ExtractGeneration{Fingerprint: "generation", Model: "model", Segmenter: "turns-v1"})
			require.NoError(t, err)
			_, err = src.UpsertExtractProgress(ctx, ExtractProgressUpsert{
				SessionID: thread, Fingerprint: "generation", ContentDigest: "page-digest", UnitsTotal: 4, StampedAt: time.Now(),
			})
			require.NoError(t, err)
			require.NoError(t, src.AdvanceExtractCursor(ctx, thread, "generation", "page-digest", 2))
			messages := shiftedRecallMessages(t, src, thread, 0)
			_, err = src.Writer().Exec(ctx, "PRAGMA user_version=130")
			require.NoError(t, err)
			dst := testDB(t)
			coretest.InsertSession(t, dst.DB, page, "project")
			for i := range messages {
				messages[i].SessionID = page
			}
			coretest.InsertMessages(t, dst.DB, messages...)
			if headPresent {
				coretest.SeedRecallEvidenceWindow(t, dst.DB, thread, 10, "head", "changed")
			}
			require.NoError(t, dst.CopyRecallEntriesFrom(t.Context(), src.Path()))
			got, err := dst.GetRecallEntry(ctx, "saved-fact")
			require.NoError(t, err)
			require.NotNil(t, got)
			assert.Equal(t, page, got.SourceSessionID)
			assert.True(t, got.ProvenanceOK)
			require.Len(t, got.Evidence, 1)
			assert.Equal(t, page, got.Evidence[0].SessionID)
			assert.Equal(t, original.ContentDigest, got.Evidence[0].ContentDigest)
			progress, found, err := dst.ExtractProgress(ctx, page, "generation")
			require.NoError(t, err)
			require.True(t, found)
			assert.Equal(t, 2, progress.UnitCursor)
			_, found, err = dst.ExtractProgress(ctx, thread, "generation")
			require.NoError(t, err)
			assert.False(t, found, "the page cursor must not resume against the head")
		})
	}
}

func TestCodexMisfiledPageUpgradeRetainsTranscriptMetadata(t *testing.T) {
	const oldID = "codex:33333333-3333-4333-8333-333333333333"
	const page = "codex:11111111-1111-4111-8111-111111111111_22222222-2222-4222-8222-222222222222"
	for _, version := range []int{134, 135, 136} {
		t.Run(strconv.Itoa(version), func(t *testing.T) {
			ctx := t.Context()
			src := testDB(t)
			path := filepath.Join(t.TempDir(), "rollout-2026-09-01T10-00-00-"+page[len("codex:"):]+".jsonl")
			coretest.InsertSession(t, src.DB, oldID, "project", func(s *db.Session) {
				s.Agent, s.FilePath = "codex", &path
			})
			coretest.InsertMessages(t, src.DB, db.Message{SessionID: oldID, Role: "user", Content: "Page question"})
			messages, err := src.GetAllMessages(ctx, oldID)
			require.NoError(t, err)
			require.Len(t, messages, 1)
			_, err = annotationdb.New(src.DB).PinMessage(ctx, oldID, messages[0].ID, new("Saved page note"))
			require.NoError(t, err)
			insertVerifiedRecallSelection(t, src, "saved-page", oldID, 0, 0, nil)
			before, err := conversationdb.New(src.DB).ExportConversationChanges(ctx, conversationdb.ConversationExportOptions{})
			require.NoError(t, err)
			require.Len(t, before.Changes, 1)
			_, err = src.Writer().Exec(ctx, "PRAGMA user_version="+strconv.Itoa(version))
			require.NoError(t, err)

			dst := testDB(t)
			rebuilt := rebuilddb.New(dst.DB)
			require.NoError(t, projectdb.New(dst.DB).CopyArchiveIdentityFrom(t.Context(), src.Path()))
			coretest.InsertSession(t, dst.DB, page, "project", func(s *db.Session) {
				s.Agent, s.FilePath = "codex", &path
			})
			coretest.InsertMessages(t, dst.DB, db.Message{SessionID: page, Role: "user", Content: "Page question"})
			_, err = rebuilt.CopyOrphanedDataFrom(t.Context(), src.Path())
			require.NoError(t, err)
			require.NoError(t, dst.CopyRecallEntriesFrom(t.Context(), src.Path()))
			require.NoError(t, rebuilt.CopySessionMetadataFrom(t.Context(), src.Path()))
			pins, err := annotationdb.New(dst.DB).ListPinnedMessages(ctx, page, "")
			require.NoError(t, err)
			assert.Len(t, pins, 1)
			recall, err := dst.GetRecallEntry(ctx, "saved-page")
			require.NoError(t, err)
			require.NotNil(t, recall)
			assert.Equal(t, page, recall.SourceSessionID)
			require.Len(t, recall.Evidence, 1)
			assert.Equal(t, page, recall.Evidence[0].SessionID)
			after, err := conversationdb.New(dst.DB).ExportConversationChanges(ctx, conversationdb.ConversationExportOptions{})
			require.NoError(t, err)
			require.Len(t, after.Changes, 1)
			assert.Equal(t, before.Changes[0].MessageID, after.Changes[0].MessageID)
			assert.Equal(t, page, after.Changes[0].SessionID)
			assert.False(t, after.Changes[0].Deleted)
		})
	}
}
