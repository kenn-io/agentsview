package annotationdb

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/artifactdb"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/db/listingdb"
	"go.kenn.io/agentsview/internal/db/usagedb"
)

// seedReplaceSession stores a renamed three-message session with a tool call, two pins, and a usage event.
func seedReplaceSession(t *testing.T, d *Annotation) []db.Message {
	t.Helper()
	ctx := t.Context()
	write := coretest.MessageCountWrite("replace", 3)
	write.Session.Agent = "chatgpt"
	write.Session.FilePath = coretest.Ptr("/exports/replace.json")
	write.Messages[1].HasToolUse = true
	write.Messages[1].ToolCalls = []db.ToolCall{{
		ToolName: "Bash", Category: "Bash", ToolUseID: "tool-use-1",
		ResultContent: "build output", ResultContentLength: 12,
	}}
	_, err := d.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{write})
	require.NoError(t, err)
	require.NoError(t, d.RenameSession(ctx, "replace", coretest.Ptr("Saved title")))
	require.NoError(t, usagedb.New(d.DB).ReplaceSessionUsageEvents(ctx, "replace", []db.UsageEvent{{
		Source: "session", Model: "gpt-test", InputTokens: 10,
		OccurredAt: "2026-10-01T00:00:00Z", DedupKey: "usage-1",
	}}))
	stored, err := d.GetAllMessages(ctx, "replace")
	require.NoError(t, err)
	for _, m := range stored[:2] {
		_, err := d.PinMessage(ctx, "replace", m.ID, coretest.Ptr("note"))
		require.NoError(t, err)
	}
	return stored
}

func replaceWrite(contents ...string) db.SessionBatchWrite {
	write := coretest.MessageCountWrite("replace", len(contents))
	write.Session.Agent = "chatgpt"
	for i, c := range contents {
		write.Messages[i].Content = c
		write.Messages[i].ContentLength = len(c)
	}
	return write
}

func TestReplaceSessionKeepingTrashedCopy(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	before := seedReplaceSession(t, d)
	d.SetBlockedResultFilter(func(messages []db.Message) []db.Message {
		for i := range messages {
			for j := range messages[i].ToolCalls {
				messages[i].ToolCalls[j].ResultContent = ""
			}
		}
		return messages
	}, nil)

	copyID, err := d.ReplaceSessionKeepingTrashedCopy(ctx, replaceWrite("new first", "new second"))
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(copyID, "replace:replaced:"), copyID)
	assert.Equal(t, []string{copyID}, coretest.TrashedSessionIDs(t, listingdb.New(d.DB)))

	live, err := d.GetAllMessages(ctx, "replace")
	require.NoError(t, err)
	require.Len(t, live, 2)
	assert.Equal(t, "new second", live[1].Content)

	full, err := d.GetSessionFull(ctx, copyID)
	require.NoError(t, err)
	require.NotNil(t, full)
	assert.Equal(t, "Saved title", *full.DisplayName)
	assert.Equal(t, db.CurrentDataVersion(), full.DataVersion,
		"the copy keeps the source data version so readers do not subtract duplicates twice")
	assert.Nil(t, full.FilePath, "the copy must not share the source file identity")
	old, err := d.GetAllMessages(ctx, copyID)
	require.NoError(t, err)
	require.Len(t, old, 3)
	for i := range old {
		assert.Equal(t, before[i].Content, old[i].Content)
	}
	require.Len(t, old[1].ToolCalls, 1)
	assert.Equal(t, "build output", old[1].ToolCalls[0].ResultContent)
	pins, err := d.ListPinnedMessages(ctx, copyID, "")
	require.NoError(t, err)
	require.Len(t, pins, 2)
	assert.ElementsMatch(t, []int{0, 1}, []int{pins[0].Ordinal, pins[1].Ordinal})
	assert.Equal(t, "note", *pins[0].Note)

	for _, id := range []string{"replace", copyID} {
		events, err := usagedb.New(d.DB).GetUsageEvents(ctx, id)
		require.NoError(t, err)
		require.Len(t, events, 1, id)
		assert.Equal(t, "usage-1", events[0].DedupKey, id)
	}

	restored, err := d.RestoreSession(ctx, copyID)
	require.NoError(t, err)
	assert.Equal(t, int64(1), restored)
}

func TestReplaceSessionKeepingTrashedCopyPreservesLauncherParent(t *testing.T) {
	for _, prior := range []string{"", "subagent"} {
		t.Run(prior, func(t *testing.T) {
			d := testDB(t)
			ctx := t.Context()
			seedReplaceSession(t, d)
			original, err := d.GetSessionFull(ctx, "replace")
			require.NoError(t, err)
			original.RelationshipType = prior
			require.NoError(t, d.UpsertSession(ctx, *original))
			coretest.InsertSession(t, d.DB, "manager", "proj")
			link, err := d.SetSessionExternalParent(ctx, "replace", "manager")
			require.NoError(t, err)
			require.True(t, link.Applied)

			copyID, err := d.ReplaceSessionKeepingTrashedCopy(ctx, replaceWrite("new transcript"))
			require.NoError(t, err)
			for _, id := range []string{"replace", copyID} {
				session, err := d.GetSessionFull(ctx, id)
				require.NoError(t, err)
				require.NotNil(t, session)
				assert.Equal(t, coretest.Ptr("manager"), session.ParentSessionID, id)
				assert.Equal(t, "subagent", session.RelationshipType, id)
			}
			_, err = d.RestoreSession(ctx, copyID)
			require.NoError(t, err)
			link, err = d.GetSessionExternalParent(ctx, copyID)
			require.NoError(t, err)
			assert.True(t, link.Applied)
			exported, err := d.GetArtifactExportSession(ctx, copyID)
			require.NoError(t, err)
			assert.Nil(t, exported.ParentSessionID)
			assert.Equal(t, prior, exported.RelationshipType)
		})
	}
}

func TestReplaceSessionKeepingTrashedCopyRollsBack(t *testing.T) {
	for _, tt := range []struct {
		name    string
		pinLoss bool
	}{
		{"invalid ordinals", false},
		{"pin loss after copy", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d := testDB(t)
			ctx := t.Context()
			before := seedReplaceSession(t, d)

			write := replaceWrite("first", "second")
			if tt.pinLoss {
				_, err := d.Writer().Exec(ctx, `CREATE TRIGGER reject_replacement_copy BEFORE INSERT ON messages
			WHEN NEW.session_id LIKE 'replace:replaced:%' AND EXISTS(SELECT 1 FROM messages WHERE session_id = 'replace' AND content = 'Changed pinned turn')
			BEGIN SELECT RAISE(ABORT, 'replacement rejected'); END`)
				require.NoError(t, err)
				write = replaceWrite("Changed pinned turn", "Changed reply")
				write.KeepTrashedCopyOnlyOnPinLoss = true
			} else {
				write.Messages[1].Ordinal = 0
			}
			_, err := d.ReplaceSessionKeepingTrashedCopy(ctx, write)
			require.Error(t, err)
			if tt.pinLoss {
				require.ErrorContains(t, err, "replacement rejected")
			}

			assert.Empty(t, coretest.TrashedSessionIDs(t, listingdb.New(d.DB)))
			after, err := d.GetAllMessages(ctx, "replace")
			require.NoError(t, err)
			assert.Equal(t, before, after)
			pins, err := d.ListPinnedMessages(ctx, "replace", "")
			require.NoError(t, err)
			require.Len(t, pins, 2)
			assert.Equal(t, coretest.Ptr("note"), pins[0].Note)
		})
	}
}

func TestReplaceSessionKeepingTrashedCopyOnlyOnPinLoss(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	before := seedReplaceSession(t, d)
	write := replaceWrite(before[0].Content, before[1].Content, "Changed unpinned turn")
	write.Messages[0] = before[0]
	write.Messages[1] = before[1]
	write.KeepTrashedCopyOnlyOnPinLoss = true
	copyID, err := d.ReplaceSessionKeepingTrashedCopy(t.Context(), write)
	require.NoError(t, err)
	assert.Empty(t, copyID)
	assert.Empty(t, coretest.TrashedSessionIDs(t, listingdb.New(d.DB)))
	pins, err := d.ListPinnedMessages(t.Context(), "replace", "")
	require.NoError(t, err)
	require.Len(t, pins, 2)
	assert.Equal(t, coretest.Ptr("note"), pins[0].Note)
	stored, err := d.GetAllMessages(t.Context(), "replace")
	require.NoError(t, err)
	require.Len(t, stored, 3)
	assert.Equal(t, "Changed unpinned turn", stored[2].Content)
}

func TestReplaceSessionKeepingTrashedCopyRefusals(t *testing.T) {
	t.Run("unchanged", func(t *testing.T) {
		d := testDB(t)
		write := replaceWrite()
		write.Messages = seedReplaceSession(t, d)
		_, err := d.ReplaceSessionKeepingTrashedCopy(t.Context(), write)
		require.ErrorIs(t, err, db.ErrReplaceUnchanged)
		assert.Empty(t, coretest.TrashedSessionIDs(t, listingdb.New(d.DB)))
	})
	t.Run("trashed", func(t *testing.T) {
		d := testDB(t)
		seedReplaceSession(t, d)
		require.NoError(t, d.SoftDeleteSession(t.Context(), "replace"))
		_, err := d.ReplaceSessionKeepingTrashedCopy(t.Context(), replaceWrite("first"))
		require.ErrorIs(t, err, db.ErrSessionTrashed)
		assert.Equal(t, []string{"replace"}, coretest.TrashedSessionIDs(t, listingdb.New(d.DB)))
	})
}

func TestReplaceSessionKeepingTrashedCopyPinIdentities(t *testing.T) {
	t.Parallel()
	msg := func(uuid, content string) db.Message {
		return db.Message{SourceUUID: uuid, Role: "user", Content: content, ContentLength: len(content)}
	}
	d := testDB(t)
	write := replaceWrite()
	write.Session.Agent = "claude-ai"
	write.Session.MessageCount = 2
	write.Messages = []db.Message{msg("a", "same"), msg("", "other")}
	for i := range write.Messages {
		write.Messages[i].SessionID = "replace"
		write.Messages[i].Ordinal = i
	}
	_, err := d.WriteSessionBatchAtomic(t.Context(), []db.SessionBatchWrite{write})
	require.NoError(t, err)
	stored, err := d.GetAllMessages(t.Context(), "replace")
	require.NoError(t, err)
	for _, i := range []int{0, 1} {
		_, err := d.PinMessage(t.Context(), "replace", stored[i].ID, coretest.Ptr("saved note"))
		require.NoError(t, err)
	}
	write.Messages = []db.Message{msg("a", "other")}
	write.Session.MessageCount = 1
	write.KeepTrashedCopyOnlyOnPinLoss = true
	for i := range write.Messages {
		write.Messages[i].SessionID = "replace"
		write.Messages[i].Ordinal = i
	}
	copyID, err := d.ReplaceSessionKeepingTrashedCopy(t.Context(), write)
	require.NoError(t, err)
	require.NotEmpty(t, copyID)
	pins, err := d.ListPinnedMessages(t.Context(), "replace", "")
	require.NoError(t, err)
	var ordinals []int
	for _, pin := range pins {
		ordinals = append(ordinals, pin.Ordinal)
		assert.Equal(t, coretest.Ptr("saved note"), pin.Note)
	}
	assert.Equal(t, []int{0}, ordinals)

	oldPins, err := d.ListPinnedMessages(t.Context(), copyID, "")
	require.NoError(t, err)
	require.Len(t, oldPins, 2)
	assert.Equal(t, coretest.Ptr("saved note"), oldPins[0].Note)
}

// A usage-only replace that only drops the trailing user turn leaves every retained row unchanged. The live pin survives because its row is untouched, and the trashed copy must carry it too.
func TestReplaceSessionKeepingTrashedCopyKeepsPinsWhenRetainedRowsUnchanged(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	d.SetArchiveContent(config.ArchiveContentUsage)
	ctx := t.Context()
	build := func(count int) db.SessionBatchWrite {
		write := replaceWrite("prompt", "reply", "follow-up")
		write.Messages = write.Messages[:count]
		write.Session.MessageCount = count
		write.Messages[1].Role = "assistant"
		write.Messages[1].Model = "model-a"
		write.Messages[1].TokenUsage = []byte(`{"input_tokens":10,"output_tokens":2}`)
		return write
	}
	_, err := d.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{build(3)})
	require.NoError(t, err)
	stored, err := d.GetAllMessages(ctx, "replace")
	require.NoError(t, err)
	require.Len(t, stored, 1, "usage-only storage keeps only the billed assistant row")
	_, err = d.PinMessage(ctx, "replace", stored[0].ID, coretest.Ptr("keep me"))
	require.NoError(t, err)

	copyID, err := d.ReplaceSessionKeepingTrashedCopy(ctx, build(2))
	require.NoError(t, err)
	require.NotEmpty(t, copyID)

	live, err := d.ListPinnedMessages(ctx, "replace", "")
	require.NoError(t, err)
	require.Len(t, live, 1)
	copied, err := d.ListPinnedMessages(ctx, copyID, "")
	require.NoError(t, err)
	require.Len(t, copied, 1, "the trashed copy must keep the pin")
	assert.Equal(t, stored[0].Ordinal, copied[0].Ordinal)
	assert.Equal(t, live[0].Note, copied[0].Note, "usage-only storage may clear the note, but both sides must agree")
}

// A replacement whose rows only gain source IDs keeps the live rows and their
// pins, and the trashed copy of the old transcript still gets the pins.
func TestReplaceSessionKeepingTrashedCopyWhenRowsGainSourceUUIDs(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	before := seedReplaceSession(t, d)
	write := coretest.MessageCountWrite("replace", 3)
	write.Session.Agent = "chatgpt"
	write.Session.FilePath = coretest.Ptr("/exports/replace.json")
	write.Messages[1].HasToolUse = true
	write.Messages[1].ToolCalls = []db.ToolCall{{
		ToolName: "Bash", Category: "Bash", ToolUseID: "tool-use-1",
		ResultContent: "build output", ResultContentLength: 12,
	}}
	for i := range write.Messages {
		write.Messages[i].SourceUUID = "native-" + string(rune('a'+i))
	}

	copyID, err := d.ReplaceSessionKeepingTrashedCopy(ctx, write)
	require.NoError(t, err)
	require.NotEmpty(t, copyID)

	live, err := d.GetAllMessages(ctx, "replace")
	require.NoError(t, err)
	require.Len(t, live, 3)
	for i := range live {
		assert.Equal(t, before[i].ID, live[i].ID, "live row %d stays in place", i)
		assert.Equal(t, write.Messages[i].SourceUUID, live[i].SourceUUID)
	}
	livePins, err := d.ListPinnedMessages(ctx, "replace", "")
	require.NoError(t, err)
	assert.Len(t, livePins, 2)
	copyPins, err := d.ListPinnedMessages(ctx, copyID, "")
	require.NoError(t, err)
	require.Len(t, copyPins, 2)
	assert.ElementsMatch(t, []int{0, 1}, []int{copyPins[0].Ordinal, copyPins[1].Ordinal})
	require.NotNil(t, copyPins[0].Note)
	assert.Equal(t, "note", *copyPins[0].Note)
}

func TestRewindCopyNotifications(t *testing.T) {
	for _, path := range []string{"artifact", "atomic", "stale"} {
		t.Run(path, func(t *testing.T) {
			d := testDB(t)
			ctx := t.Context()
			const id = "peer~session"
			write := coretest.MessageCountWrite(id, 2)
			write.Session.Machine = "peer"
			_, err := d.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{write})
			require.NoError(t, err)
			msgs, err := d.GetAllMessages(ctx, id)
			require.NoError(t, err)
			_, err = d.PinMessage(ctx, id, msgs[1].ID, coretest.Ptr("local note"))
			require.NoError(t, err)
			usage := usagedb.New(d.DB)
			fill := &usagedb.UsageFillCoordinator{Archive: usage, Ctx: ctx}
			old := usage.UsageCache
			usage.UsageCache = &usagedb.UsageCacheManager{Generations: map[string]*usagedb.UsageCache{"test": {Fill: fill}}}
			defer func() { usage.UsageCache = old }()
			write = coretest.MessageCountWrite(id, 1)
			write.Session.Machine = "peer"
			write.KeepTrashedCopyOnlyOnPinLoss = path != "artifact"
			switch path {
			case "stale":
				_, err = d.Writer().Exec(ctx, "UPDATE sessions SET data_version = ? WHERE id = ?", db.CurrentDataVersion()-1, id)
				require.NoError(t, err)
				write.ReplaceMessages = false
				write.ReplaceIfStale = true
				_, err = d.WriteSessionBatchContext(ctx, []db.SessionBatchWrite{write})
			case "artifact":
				_, err = artifactdb.New(d.DB).ApplyArtifactImportedSession(ctx, artifactdb.ArtifactImportedSession{
					Origin: "peer", GID: id, ImportedSessionID: id, ManifestHash: strings.Repeat("a", 64),
				}, write)
			case "atomic":
				_, err = d.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{write})
			}
			require.NoError(t, err)
			ids := coretest.TrashedSessionIDs(t, listingdb.New(d.DB))
			require.Len(t, ids, 1)
			pins, err := d.ListPinnedMessages(ctx, ids[0], "")
			require.NoError(t, err)
			require.Len(t, pins, 1)
			assert.Equal(t, coretest.Ptr("local note"), pins[0].Note)
			assert.Contains(t, fill.Overflow, ids[0])
		})
	}
}
