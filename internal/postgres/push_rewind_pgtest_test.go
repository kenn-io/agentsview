//go:build pgtest

package postgres

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/storage"
)

func TestPushKeepsPinsOnWithdrawnMessages(t *testing.T) {
	t.Parallel()
	for _, agent := range []string{"codex", "gemini", "qwen"} {
		t.Run(agent, func(t *testing.T) { testPushRewind(t, agent) })
	}
}

func testPushRewind(t *testing.T, agent string) {
	const schema = pgPushTestSchema
	url := testPGSchemaURL(t, schema)
	if !takeFreshSchemaCopy(t, url, schema) {
		cleanNamedPGSchema(t, url, schema)
	}
	local := testDB(t)
	require.NoError(t, local.UpsertSession(t.Context(), db.Session{ID: "s1", Agent: agent, Project: "project", Machine: "machine", MessageCount: 3}))
	messages := []db.Message{
		{SessionID: "s1", Ordinal: 0, Role: "user", Content: "intro"},
		{SessionID: "s1", Ordinal: 1, Role: "user", Content: "use port 8080"},
		{SessionID: "s1", Ordinal: 2, Role: "user", Content: "use port 8080"},
	}
	require.NoError(t, local.InsertMessages(t.Context(), messages))
	syncer, err := New(t.Context(), url, schema, local, "machine", true, storage.PusherOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, syncer.Close()) })
	result, err := syncer.Push(t.Context(), true, nil)
	require.NoError(t, err)
	require.Zero(t, result.Errors)
	store := &Store{pg: syncer.pg}
	for _, ordinal := range []int{1, 2} {
		_, err = store.PinMessage(t.Context(), "s1", int64(ordinal), new("keep"))
		require.NoError(t, err)
	}

	rewrite := func(step string) {
		require.NoError(t, local.ReplaceSessionMessages(t.Context(), "s1", messages))
		result, err := syncer.Push(t.Context(), false, nil)
		require.NoError(t, err, step)
		require.Zero(t, result.Errors, step)
		pins, err := store.ListPinnedMessages(t.Context(), "s1", "")
		require.NoError(t, err, step)
		var ordinals []int
		for _, pin := range pins {
			assert.Equal(t, new("keep"), pin.Note, step)
			ordinals = append(ordinals, pin.Ordinal)
		}
		assert.ElementsMatch(t, []int{1, 2}, ordinals, step)
	}
	messages[1].IsSystem, messages[1].SourceSubtype = true, "withdrawn"
	rewrite("rewind")
	messages[0].Content = "intro, edited"
	rewrite("rewrite after rewind")
	messages[2].IsSystem, messages[2].SourceSubtype = true, "withdrawn"
	messages = append(messages, db.Message{SessionID: "s1", Ordinal: 3, Role: "user", Content: "use port 8080"})
	rewrite("rewind and retry before push")
}
