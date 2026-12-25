//go:build chtest

package clickhouse

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/storage"
)

func TestClickHouseDialogueSearchParity(t *testing.T) {
	t.Parallel()
	local, target := seedFixture(t)
	dbtest.SeedDialogueSearch(t, local)
	syncer := newTestSync(t, local, target, storage.PusherOptions{})
	_, err := syncer.Push(t.Context(), false, nil)
	require.NoError(t, err)
	store, err := NewStore(t.Context(), target)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	dbtest.AssertDialogueSearchParity(t, local, store, "substring", "regex", "fts")
}

func TestClickHouseWordSearchParity(t *testing.T) {
	t.Parallel()
	local, target := seedFixture(t)
	dbtest.SeedWordSearch(t, local)
	syncer := newTestSync(t, local, target, storage.PusherOptions{})
	_, err := syncer.Push(t.Context(), false, nil)
	require.NoError(t, err)
	store, err := NewStore(t.Context(), target)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	dbtest.AssertWordSearch(t, store)
	dbtest.AssertMirrorWordAccents(t, store, true)
	dbtest.AssertMirrorWordAsTyped(t, store)
	dbtest.AssertExplicitMirrorFTS(t, store)
}

func TestClickHouseSearchFollowsTextMatchExamples(t *testing.T) {
	t.Parallel()
	local, target := seedFixture(t)
	dbtest.SeedTextMatch(t, local)
	syncer := newTestSync(t, local, target, storage.PusherOptions{})
	_, err := syncer.Push(t.Context(), false, nil)
	require.NoError(t, err)
	store, err := NewStore(t.Context(), target)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	dbtest.AssertTextMatch(t, store, "substring")

	// A mirror from before the fold indexes still answers, both before and
	// after schema maintenance reaches it.
	for _, ddl := range []string{
		"ALTER TABLE messages DROP INDEX dialogue_fold_pieces, DROP INDEX thinking_fold_pieces",
		"ALTER TABLE messages ADD INDEX dialogue_pieces lowerUTF8(COALESCE(dialogue_text, content)) TYPE text(tokenizer = ngrams(3))",
		"ALTER TABLE messages MATERIALIZE INDEX dialogue_pieces",
		"ALTER TABLE image_text DROP INDEX text_fold_pieces",
	} {
		_, err = store.DB().ExecContext(t.Context(), ddl+" SETTINGS mutations_sync=2")
		require.NoError(t, err)
	}
	dbtest.AssertTextMatch(t, store, "substring")
	require.NoError(t, EnsureSchemaOn(t.Context(), store.DB()))
	indexes, err := readSkipIndexes(t.Context(), store.DB())
	require.NoError(t, err)
	assert.NotContains(t, indexes["messages"], "dialogue_pieces")
	assert.Contains(t, indexes["messages"], "dialogue_fold_pieces")
	dbtest.AssertTextMatch(t, store, "substring")
}

func TestClickHouseSearchAcceptsLongQueries(t *testing.T) {
	t.Parallel()
	store, _, _ := newPushedStore(t)
	words := make([]string, 50) // enough to pass the default max_query_size
	for i := range words {
		words[i] = fmt.Sprintf("отсутствует%02d", i)
	}
	query := strings.Join(words, " ")
	_, err := store.Search(t.Context(), db.SearchFilter{Query: query, Limit: 5})
	require.NoError(t, err)
	for _, mode := range []string{"substring", "fts"} {
		page, err := store.SearchContent(t.Context(), db.ContentSearchFilter{Pattern: query, Mode: mode, Limit: 5})
		require.NoError(t, err, mode)
		assert.Empty(t, page.Matches, mode)
	}
}

func TestDialogueClickHouseBackfillsExistingPushCursor(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	store, syncer, local := newPushedStore(t)
	messages, err := local.GetAllMessages(ctx, fixtureAlphaID)
	require.NoError(t, err)
	require.Len(t, messages, 2)
	messages[0].DialogueText = new("answerneedle")
	require.NoError(t, local.ReplaceSessionMessages(ctx, fixtureAlphaID, messages))
	_, err = syncer.Push(ctx, false, nil)
	require.NoError(t, err)

	// Model rows pushed before dialogue was stored.
	_, err = store.DB().ExecContext(ctx, "ALTER TABLE messages UPDATE dialogue_text = NULL WHERE session_id = ? SETTINGS mutations_sync=2", fixtureAlphaID)
	require.NoError(t, err)
	_, err = store.DB().ExecContext(ctx, "DELETE FROM sync_metadata WHERE key = ? SETTINGS mutations_sync=2", syncer.archiveKey(messageDialogueReadyKeyBase))
	require.NoError(t, err)

	result, err := syncer.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.True(t, result.Full)
	assert.Zero(t, result.Errors)
	assert.Equal(t, 3, result.SessionsPushed, "a fresh full push rewrites every fixture session")
	assert.Zero(t, result.SkippedUnchanged)
	var dialogue string
	require.NoError(t, store.DB().QueryRowContext(ctx, "SELECT dialogue_text FROM messages WHERE session_id = ? AND ordinal = 0", fixtureAlphaID).Scan(&dialogue))
	assert.Equal(t, "answerneedle", dialogue)
	result, err = syncer.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.False(t, result.Full)
	assert.Zero(t, result.Errors)
	assert.Zero(t, result.SessionsPushed)
}

func TestDialogueClickHouseHybridKeywordSnippets(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	store, syncer, local := newPushedStore(t)
	messages, err := local.GetAllMessages(ctx, fixtureAlphaID)
	require.NoError(t, err)
	require.Len(t, messages, 2)
	store.SetVectorSearcher(&activityVectorSearcher{})
	privateDialogue := "answerneedle -----BEGIN RSA PRIVATE KEY-----\n" +
		strings.Repeat("MIIBSECRETKEYMATERIAL0123456789ABCDEF\n", 10) +
		"-----END RSA PRIVATE KEY-----"
	for _, tc := range []struct {
		name, pattern, dialogue string
		want                    int
		private, reveal         bool
	}{
		{name: "dialogue", pattern: "answerneedle", dialogue: "answerneedle", want: 1},
		{name: "reasoning", pattern: "reasoningneedle", dialogue: "answerneedle"},
		{name: "tool", pattern: "toolneedle", dialogue: "answerneedle"},
		{name: "redacted", pattern: "answerneedle", dialogue: privateDialogue, want: 1, private: true},
		{name: "revealed", pattern: "answerneedle", dialogue: privateDialogue, want: 1, private: true, reveal: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			messages[0].Content = tc.dialogue + "\n[Thinking] reasoningneedle\n[Bash] $ toolneedle"
			messages[0].ThinkingText = "reasoningneedle"
			messages[0].DialogueText = new(tc.dialogue)
			require.NoError(t, local.ReplaceSessionMessages(ctx, fixtureAlphaID, messages))
			_, err := syncer.Push(ctx, false, nil)
			require.NoError(t, err)
			page, err := store.SearchContent(ctx, db.ContentSearchFilter{
				Pattern: tc.pattern, Mode: "hybrid", IncludeOneShot: true, RevealSecrets: tc.reveal,
			})
			require.NoError(t, err)
			require.Len(t, page.Matches, tc.want)
			if tc.want > 0 {
				assert.Equal(t, fixtureAlphaID, page.Matches[0].SessionID)
				snippet := page.Matches[0].Snippet
				assert.Contains(t, snippet, "answerneedle")
				assert.NotContains(t, snippet, "[Thinking]")
				assert.NotContains(t, snippet, "[Bash]")
				if tc.private {
					if tc.reveal {
						assert.Contains(t, snippet, "SECRETKEYMATERIAL")
					} else {
						assert.NotContains(t, snippet, "SECRETKEYMATERIAL")
					}
				}
			}
		})
	}
}

func TestDialogueReparseClickHouseRepushesSession(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	store, syncer, local := newPushedStore(t)
	require.NoError(t, local.SetSessionDataVersion(ctx, fixtureAlphaID, 139))
	_, err := syncer.Push(ctx, false, nil)
	require.NoError(t, err)

	// The source file and rendered content stay unchanged during a scoped
	// reparse. Ordinary sync writes messages before stamping the parser version.
	messages, err := local.GetAllMessages(ctx, fixtureAlphaID)
	require.NoError(t, err)
	messages[0].DialogueText = new("answerneedle")
	require.NoError(t, local.ReplaceSessionMessages(ctx, fixtureAlphaID, messages))
	require.NoError(t, local.SetSessionDataVersion(ctx, fixtureAlphaID, db.CurrentDataVersion()))

	result, err := syncer.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.False(t, result.Full)
	assert.Zero(t, result.Errors)
	assert.Equal(t, 1, result.SessionsPushed)
	var dialogue string
	require.NoError(t, store.DB().QueryRowContext(ctx, "SELECT dialogue_text FROM messages WHERE session_id = ? AND ordinal = 0", fixtureAlphaID).Scan(&dialogue))
	assert.Equal(t, "answerneedle", dialogue)
}

// storedDialogueBytes reports whether a row's dialogue_text is NULL and how
// many bytes its column still holds. ClickHouse keeps a nested value under
// the null mask, so a NULL can still occupy the old copy's bytes.
func storedDialogueBytes(t *testing.T, store *Store, sessionID string, ordinal int) (bool, int64) {
	t.Helper()
	var isNull bool
	var size int64
	require.NoError(t, store.DB().QueryRowContext(t.Context(),
		"SELECT dialogue_text IS NULL, length(assumeNotNull(dialogue_text)) FROM messages FINAL WHERE session_id = ? AND ordinal = ?",
		sessionID, ordinal).Scan(&isNull, &size))
	return isNull, size
}

func TestDialogueClickHouseStoresContentCopyOnce(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	store, syncer, local := newPushedStore(t)
	messages, err := local.GetAllMessages(ctx, fixtureAlphaID)
	require.NoError(t, err)
	require.Len(t, messages, 2)
	require.Equal(t, "alpha first", messages[0].Content)
	messages[0].DialogueText = new("alpha first")
	require.NoError(t, local.ReplaceSessionMessages(ctx, fixtureAlphaID, messages))
	// A dialogue-only replacement leaves the session's sync marker alone, so
	// only a full push rewrites the row through StoredDialogue.
	result, err := syncer.Push(ctx, true, nil)
	require.NoError(t, err)
	require.Positive(t, result.SessionsPushed)

	isNull, size := storedDialogueBytes(t, store, fixtureAlphaID, 0)
	assert.True(t, isNull)
	assert.Zero(t, size)

	// Model a mirror an older release pushed: the copy in dialogue_text and
	// no record of the one-time rewrite.
	_, err = store.DB().ExecContext(ctx, "ALTER TABLE messages UPDATE dialogue_text = content WHERE session_id = ? AND ordinal = 0 SETTINGS mutations_sync=2", fixtureAlphaID)
	require.NoError(t, err)
	_, err = store.DB().ExecContext(ctx, "DELETE FROM sync_metadata WHERE key = ? SETTINGS mutations_sync=2", dialogueDedupedKey)
	require.NoError(t, err)
	isNull, _ = storedDialogueBytes(t, store, fixtureAlphaID, 0)
	require.False(t, isNull)

	require.NoError(t, EnsureSchemaOn(ctx, store.DB()))
	require.Eventually(t, func() bool {
		var pending uint64
		require.NoError(t, store.DB().QueryRowContext(ctx,
			"SELECT count() FROM system.mutations WHERE database = currentDatabase() AND table = 'messages' AND NOT is_done").Scan(&pending))
		return pending == 0
	}, 30*time.Second, 100*time.Millisecond)

	isNull, size = storedDialogueBytes(t, store, fixtureAlphaID, 0)
	assert.True(t, isNull)
	assert.Zero(t, size, "the rewrite must drop the copy's bytes, not only mask them")
	got, err := store.SearchContent(ctx, db.ContentSearchFilter{
		Pattern: `"alpha first"`, Mode: "substring", Sources: []string{"messages"}, IncludeOneShot: true,
	})
	require.NoError(t, err)
	require.Len(t, got.Matches, 1)
	assert.Equal(t, "alpha first", got.Matches[0].Snippet)
}

func TestClickHouseLongRequiredTextToolResults(t *testing.T) {
	store, _, _ := newPushedStore(t)
	page, err := store.SearchContent(t.Context(), db.ContentSearchFilter{
		Pattern: `\b` + strings.Repeat("a", 70000), Mode: "regex", Sources: []string{"tool_result"}, Limit: 10,
	})
	require.NoError(t, err)
	assert.Empty(t, page.Matches)
}

func TestClickHouseHybridLongKeywordPreview(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	store, syncer, local := newPushedStore(t)
	messages, err := local.GetAllMessages(ctx, fixtureAlphaID)
	require.NoError(t, err)
	prefix := "startmarker " + strings.Repeat("padding ", 80)
	body := prefix + "needle " + strings.Repeat("padding ", 80) + "target" + strings.Repeat(" padding", 80) + " endmarker"
	messages[0].Content = body
	messages[0].DialogueText = new(body)
	require.NoError(t, local.ReplaceSessionMessages(ctx, fixtureAlphaID, messages))
	_, err = syncer.Push(ctx, false, nil)
	require.NoError(t, err)
	store.SetVectorSearcher(&activityVectorSearcher{})
	page, err := store.SearchContent(ctx, db.ContentSearchFilter{Pattern: "needle target", Mode: "hybrid", IncludeOneShot: true})
	require.NoError(t, err)
	require.Len(t, page.Matches, 1)
	assert.Contains(t, page.Matches[0].Snippet, "needle")
	assert.NotContains(t, page.Matches[0].Snippet, "startmarker")
	assert.NotContains(t, page.Matches[0].Snippet, "endmarker")
}

func TestClickHousePromptImageSearch(t *testing.T) {
	local, target := seedFixture(t)
	dbtest.SeedDialogueSearch(t, local)
	messages, err := local.GetAllMessages(t.Context(), "dialogue-search")
	require.NoError(t, err)
	messages[0].Content = "![image](asset://uniqueimagehash.png)\n\ntypedpromptword"
	messages[0].DialogueText = new("typedpromptword")
	require.NoError(t, local.ReplaceSessionMessages(t.Context(), "dialogue-search", messages))
	syncer := newTestSync(t, local, target, storage.PusherOptions{})
	_, err = syncer.Push(t.Context(), false, nil)
	require.NoError(t, err)
	store, err := NewStore(t.Context(), target)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	dbtest.AssertPromptImageSearch(t, store, "dialogue-search")
}
