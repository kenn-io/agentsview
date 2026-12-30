package conversationdb

import (
	"encoding/json/jsontext"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func pendingUsageRewriteFixture(t *testing.T) (*Conversation, db.Session, []db.Message, map[int]string) {
	t.Helper()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "sessions.db")
	dCore, err := db.OpenIsolated(ctx, path)
	require.NoError(t, err)
	d := New(dCore)
	t.Cleanup(func() { _ = d.Close() })
	session := db.Session{ID: "chat", Project: "demo", Machine: "local", Agent: "codex"}
	msgs := []db.Message{
		{SessionID: "chat", Ordinal: 0, Role: "assistant", Content: "first", SourceUUID: "first", Model: "model-a", TokenUsage: jsontext.Value(`{"input_tokens":10}`)},
		{SessionID: "chat", Ordinal: 1, Role: "assistant", Content: "second", SourceUUID: "second", Model: "model-b", TokenUsage: jsontext.Value(`{"input_tokens":20}`)},
	}
	require.NoError(t, d.UpsertSession(ctx, session))
	require.NoError(t, d.ReplaceSessionMessages(ctx, "chat", msgs))
	_, err = d.EnsureConversationExportInitialized(ctx)
	require.NoError(t, err)
	ids := map[int]string{}
	rows, err := d.Reader().QueryContext(ctx, `SELECT ordinal, message_id FROM conversation_messages WHERE session_id='chat' AND removed=0`)
	require.NoError(t, err)
	defer rows.Close()
	for rows.Next() {
		var ordinal int
		var id string
		require.NoError(t, rows.Scan(&ordinal, &id))
		ids[ordinal] = id
	}
	require.NoError(t, rows.Err())
	_, err = d.Writer().ExecContext(ctx, `UPDATE conversation_messages SET usage_key=NULL, usage_revision=0 WHERE session_id='chat'`)
	require.NoError(t, err)
	_, err = d.Writer().ExecContext(ctx, `INSERT INTO archive_metadata(key,value) VALUES (?, '1') ON CONFLICT(key) DO UPDATE SET value=excluded.value`, db.ConversationUsageKeyBackfillPendingKey)
	require.NoError(t, err)
	require.NoError(t, d.Close())
	store, err := db.OpenDaemonWithProgress(ctx, path, config.ArchiveContentFull, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	return New(store), session, msgs, ids
}

type pendingUsageRevisionState struct {
	ordinal  int
	revision int64
	global   int64
	keyType  string
}

func pendingUsageRevision(t *testing.T, store *Conversation, id string) pendingUsageRevisionState {
	t.Helper()
	var state pendingUsageRevisionState
	require.NoError(t, store.Reader().QueryRowContext(t.Context(), `SELECT ordinal,usage_revision,typeof(usage_key) FROM conversation_messages WHERE session_id='chat' AND message_id=? AND removed=0`, id).Scan(&state.ordinal, &state.revision, &state.keyType))
	require.NoError(t, store.Reader().QueryRowContext(t.Context(), `SELECT COALESCE((SELECT CAST(value AS INTEGER) FROM archive_metadata WHERE key=?),0)`, db.ConversationUsageRevisionKey).Scan(&state.global))
	return state
}

func TestDeferredConversationUsageKeyBackfillEdgeCases(t *testing.T) {
	t.Run("unchanged touch does not publish", func(t *testing.T) {
		store, _, _, ids := pendingUsageRewriteFixture(t)
		before := pendingUsageRevision(t, store, ids[0]).global
		_, err := store.Writer().ExecContext(t.Context(), `UPDATE messages SET token_usage=token_usage WHERE session_id='chat' AND ordinal=0`)
		require.NoError(t, err)
		after := pendingUsageRevision(t, store, ids[0])
		assert.Zero(t, after.revision)
		assert.Equal(t, before, after.global)
	})

	t.Run("colliding joined keys still publish", func(t *testing.T) {
		store, _, _, ids := pendingUsageRewriteFixture(t)
		_, err := store.Writer().ExecContext(t.Context(), `UPDATE messages SET model=?,provider_id=? WHERE session_id='chat' AND ordinal=0`, "a\x1fb", "c")
		require.NoError(t, err)
		_, err = store.Writer().ExecContext(t.Context(), `UPDATE conversation_messages SET usage_key=NULL,usage_revision=0 WHERE session_id='chat' AND message_id=?`, ids[0])
		require.NoError(t, err)
		before := pendingUsageRevision(t, store, ids[0]).global
		_, err = store.Writer().ExecContext(t.Context(), `UPDATE messages SET model=?,provider_id=? WHERE session_id='chat' AND ordinal=0`, "a", "b\x1fc")
		require.NoError(t, err)
		after := pendingUsageRevision(t, store, ids[0])
		assert.Greater(t, after.revision, before)
		assert.Greater(t, after.global, before)
	})
}

func TestDeferredConversationUsageKeyRewrites(t *testing.T) {
	for _, tc := range []struct {
		name              string
		usage, swap, edit bool
	}{
		{name: "swap", swap: true},
		{name: "swap-edit", swap: true, edit: true},
		{name: "usage-truncate", usage: true},
		{name: "usage-edit", usage: true, edit: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, _, msgs, ids := pendingUsageRewriteFixture(t)
			ctx := t.Context()
			if tc.usage {
				store.SetArchiveContent(config.ArchiveContentUsage)
			}
			before := pendingUsageRevision(t, store, ids[0]).global
			wantID := ids[0]
			incoming := msgs[:1]
			if tc.swap {
				incoming = []db.Message{msgs[1], msgs[0]}
				incoming[0].Ordinal, incoming[1].Ordinal = 0, 1
				wantID = ids[1]
			}
			if tc.edit {
				incoming[0].TokenUsage = jsontext.Value(`{"input_tokens":42}`)
			}
			err := store.ReplaceSessionMessages(ctx, "chat", incoming)
			require.NoError(t, err)
			state := pendingUsageRevision(t, store, wantID)
			assert.Equal(t, 0, state.ordinal)
			assert.Equal(t, "text", state.keyType)
			if tc.edit {
				assert.Positive(t, state.revision)
				assert.Greater(t, state.global, before)
			} else {
				assert.Zero(t, state.revision)
				assert.Equal(t, before, state.global)
			}
			if tc.swap {
				state = pendingUsageRevision(t, store, ids[0])
				assert.Equal(t, "text", state.keyType)
				assert.Equal(t, 1, state.ordinal)
				assert.Zero(t, state.revision)
			}
		})
	}
	t.Run("staged writer", func(t *testing.T) {
		store, session, msgs, ids := pendingUsageRewriteFixture(t)
		before := pendingUsageRevision(t, store, ids[0]).global
		msgs[1].TokenUsage = jsontext.Value(`{"input_tokens":42}`)
		err := store.ReplaceSessionContentStaged(t.Context(), session.ID, msgs, coretest.NewScratchStagedResults(t), nil, nil)
		require.NoError(t, err)
		prefix := pendingUsageRevision(t, store, ids[0])
		changed := pendingUsageRevision(t, store, ids[1])
		assert.Zero(t, prefix.revision)
		assert.Greater(t, changed.revision, before)
	})

	t.Run("separator rewrite", func(t *testing.T) {
		for _, tc := range []struct {
			name, oldProvider, newProvider string
			changed                        bool
		}{
			{name: "settled legacy key unchanged", oldProvider: "p\x1fq", newProvider: "p\x1fq"},
			{name: "settled escaped key collision", oldProvider: "p\x1e\x1fq", newProvider: "p\x1fq", changed: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				store, _, msgs, ids := pendingUsageRewriteFixture(t)
				ctx := t.Context()
				require.NoError(t, store.RunDeferredMaintenance(ctx))
				_, err := store.Writer().ExecContext(ctx, `UPDATE messages SET provider_id=? WHERE session_id='chat' AND ordinal=0`, tc.oldProvider)
				require.NoError(t, err)
				_, err = store.Writer().ExecContext(ctx, `UPDATE conversation_messages SET usage_key=(
					SELECT m.token_usage||char(31)||m.model||char(31)||m.provider_id||char(31)||COALESCE(m.timestamp,'')||char(31)||m.claude_message_id||char(31)||m.claude_request_id||char(31)||m.source_uuid
					FROM messages m WHERE m.session_id=conversation_messages.session_id AND m.ordinal=conversation_messages.ordinal
				), usage_revision=0 WHERE session_id='chat' AND message_id=?`, ids[0])
				require.NoError(t, err)
				before := pendingUsageRevision(t, store, ids[0]).global
				msgs[0].ProviderID = tc.newProvider
				require.NoError(t, store.ReplaceSessionMessages(ctx, "chat", msgs[:1]))
				after := pendingUsageRevision(t, store, ids[0])
				if !tc.changed {
					assert.Zero(t, after.revision)
					assert.Equal(t, before, after.global)
					return
				}
				assert.Greater(t, after.revision, before)
				assert.Greater(t, after.global, before)
			})
		}
	})
}
