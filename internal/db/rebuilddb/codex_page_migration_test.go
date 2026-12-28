package rebuilddb

import (
	"path/filepath"
	"strconv"
	"testing"

	"go.kenn.io/agentsview/internal/db/projectdb"

	"go.kenn.io/agentsview/internal/db/annotationdb"
	"go.kenn.io/agentsview/internal/db/conversationdb"

	"go.kenn.io/agentsview/internal/db/recalldb"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestCodexPageUpgradeKeepsPageWithBareRolloutFilename(t *testing.T) {
	t.Parallel()
	const rollout = "22222222-2222-4222-8222-222222222222"
	const page = "codex:11111111-1111-4111-8111-111111111111_" + rollout
	ctx := t.Context()
	src := testDB(t)
	path := filepath.Join(t.TempDir(), "rollout-2026-09-01T10-00-00-"+rollout+".jsonl")
	coretest.InsertSession(t, src.DB, page, "project", func(s *db.Session) {
		s.Agent, s.FilePath = "codex", &path
	})
	coretest.InsertMessages(t, src.DB, db.Message{SessionID: page, Role: "user", Content: "Archived page question"})
	messages, err := src.GetAllMessages(ctx, page)
	require.NoError(t, err)
	require.Len(t, messages, 1)
	_, err = annotationdb.New(src.DB).PinMessage(ctx, page, messages[0].ID, new("Page note"))
	require.NoError(t, err)
	_, err = src.Writer().Exec(ctx, "PRAGMA user_version=135")
	require.NoError(t, err)

	dst := testDB(t)
	coretest.InsertSession(t, dst.DB, page, "project", func(s *db.Session) {
		s.Agent, s.FilePath = "codex", &path
	})
	coretest.InsertMessages(t, dst.DB, db.Message{SessionID: page, Role: "user", Content: "Archived page question"})
	otherPath := filepath.Join(t.TempDir(), filepath.Base(path))
	coretest.InsertSession(t, dst.DB, "codex:"+rollout, "project", func(s *db.Session) {
		s.Agent, s.FilePath = "codex", &otherPath
	})
	coretest.InsertMessages(t, dst.DB, db.Message{SessionID: "codex:" + rollout, Role: "user", Content: "Other rollout question"})
	_, err = dst.CopyOrphanedDataFrom(t.Context(), src.Path())
	require.NoError(t, err)
	require.NoError(t, dst.CopySessionMetadataFrom(t.Context(), src.Path()))
	got, err := dst.GetAllMessages(ctx, page)
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, "Archived page question", got[0].Content)
	pins, err := annotationdb.New(dst.DB).ListPinnedMessages(ctx, page, "")
	require.NoError(t, err)
	assert.Len(t, pins, 1)
	pins, err = annotationdb.New(dst.DB).ListPinnedMessages(ctx, "codex:"+rollout, "")
	require.NoError(t, err)
	assert.Empty(t, pins)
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
			insertVerifiedRecallSelection(t, src.DB, "saved-page", oldID, 0, 0, nil)
			before, err := conversationdb.New(src.DB).ExportConversationChanges(ctx, conversationdb.ConversationExportOptions{})
			require.NoError(t, err)
			require.Len(t, before.Changes, 1)
			_, err = src.Writer().Exec(ctx, "PRAGMA user_version="+strconv.Itoa(version))
			require.NoError(t, err)

			dst := testDB(t)
			require.NoError(t, projectdb.New(dst.DB).CopyArchiveIdentityFrom(t.Context(), src.Path()))
			coretest.InsertSession(t, dst.DB, page, "project", func(s *db.Session) {
				s.Agent, s.FilePath = "codex", &path
			})
			coretest.InsertMessages(t, dst.DB, db.Message{SessionID: page, Role: "user", Content: "Page question"})
			_, err = dst.CopyOrphanedDataFrom(t.Context(), src.Path())
			require.NoError(t, err)
			require.NoError(t, recalldb.New(dst.DB).CopyRecallEntriesFrom(t.Context(), src.Path()))
			require.NoError(t, dst.CopySessionMetadataFrom(t.Context(), src.Path()))
			pins, err := annotationdb.New(dst.DB).ListPinnedMessages(ctx, page, "")
			require.NoError(t, err)
			assert.Len(t, pins, 1)
			recall, err := recalldb.New(dst.DB).GetRecallEntry(ctx, "saved-page")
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

func TestCodexPageUpgradeRetainsColdConversationState(t *testing.T) {
	t.Parallel()
	const thread = "codex:11111111-1111-4111-8111-111111111111"
	const page = thread + "_22222222-2222-4222-8222-222222222222"
	ctx := t.Context()
	src := testDB(t)
	src.SetArchiveContent(config.ArchiveContentUsage)
	coretest.InsertSession(t, src.DB, thread, "project", func(s *db.Session) {
		s.Agent = "codex"
		s.FilePath = new(filepath.Join(t.TempDir(), "rollout-2026-09-01T10-00-00-"+page[len("codex:"):]+".jsonl"))
	})
	coretest.InsertMessages(t, src.DB, db.Message{SessionID: thread, Role: "assistant", Content: "Not retained"})
	_, err := src.Writer().Exec(ctx, "PRAGMA user_version=130")
	require.NoError(t, err)
	dst := testDB(t)
	require.NoError(t, projectdb.New(dst.DB).CopyArchiveIdentityFrom(t.Context(), src.Path()))
	coretest.InsertSession(t, dst.DB, page, "project")
	coretest.InsertSession(t, dst.DB, thread, "project")
	coretest.InsertMessages(t, dst.DB, db.Message{SessionID: thread, Role: "assistant", Content: "Head answer", SourceUUID: "head-answer"})
	_, err = dst.CopyOrphanedDataFrom(t.Context(), src.Path())
	require.NoError(t, err)
	rows, active := coretest.ConversationProjectionState(t, dst.DB)
	assert.Zero(t, rows)
	assert.False(t, active)
	got, err := conversationdb.New(dst.DB).ExportConversationChanges(ctx, conversationdb.ConversationExportOptions{})
	require.NoError(t, err)
	var pageState *db.ConversationChange
	for _, change := range got.Changes {
		if change.Type == "session" && change.SessionID == page {
			pageState = &change
		}
		if change.SessionID == thread {
			assert.Empty(t, change.Gap, "the head must not inherit the page's content policy")
		}
	}
	require.NotNil(t, pageState)
	assert.Equal(t, "archive_content_excluded", pageState.Gap)
}

func TestCodexPageUpgradeRetainsReparsedConversationIDs(t *testing.T) {
	const thread = "codex:11111111-1111-4111-8111-111111111111"
	const page = thread + "_22222222-2222-4222-8222-222222222222"
	for _, headPresent := range []bool{false, true} {
		t.Run(strconv.FormatBool(headPresent), func(t *testing.T) {
			ctx := t.Context()
			src := testDB(t)
			coretest.InsertSession(t, src.DB, thread, "project", func(s *db.Session) {
				s.Agent = "codex"
				s.FilePath = new(filepath.Join(t.TempDir(), "rollout-2026-09-01T10-00-00-"+page[len("codex:"):]+".jsonl"))
			})
			messages := []db.Message{
				{SessionID: thread, Ordinal: 0, Role: "assistant", Content: "Page answer", SourceUUID: "kept"},
				{SessionID: thread, Ordinal: 1, Role: "assistant", Content: "Removed answer", SourceUUID: "removed"},
			}
			coretest.InsertMessages(t, src.DB, messages...)
			original, err := conversationdb.New(src.DB).ExportConversationChanges(ctx, conversationdb.ConversationExportOptions{})
			require.NoError(t, err)
			require.Len(t, original.Changes, 2)
			require.NoError(t, src.ReplaceSessionMessages(ctx, thread, messages[:1]))
			_, err = src.Writer().Exec(ctx, "PRAGMA user_version=130")
			require.NoError(t, err)
			dst := testDB(t)
			require.NoError(t, projectdb.New(dst.DB).CopyArchiveIdentityFrom(t.Context(), src.Path()))
			coretest.InsertSession(t, dst.DB, page, "project")
			coretest.InsertMessages(t, dst.DB, db.Message{SessionID: page, Role: "assistant", Content: "Page answer", SourceUUID: "kept"})
			if headPresent {
				coretest.InsertSession(t, dst.DB, thread, "project")
				coretest.InsertMessages(t, dst.DB, db.Message{SessionID: thread, Role: "assistant", Content: "Head answer", SourceUUID: "kept"})
			}
			_, err = dst.CopyOrphanedDataFrom(t.Context(), src.Path())
			require.NoError(t, err)
			rebuilt, err := conversationdb.New(dst.DB).ExportConversationChanges(ctx, conversationdb.ConversationExportOptions{})
			require.NoError(t, err)
			byID := make(map[string]db.ConversationChange)
			for _, change := range rebuilt.Changes {
				byID[change.MessageID] = change
			}
			for i, old := range original.Changes {
				got, found := byID[old.MessageID]
				require.True(t, found, "the exported ID must survive the upgrade")
				assert.Equal(t, page, got.SessionID)
				assert.Equal(t, i == 1, got.Deleted)
			}
		})
	}
}
