//go:build pgtest

package postgres

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/rawtest"
)

func TestModelSourcePostgresPushAndRepush(t *testing.T) {
	t.Parallel()
	syncer, local, pg, ctx := newSessionProvenancePushSync(t, pgPushTestSchema)
	const id = "model-source"
	require.NoError(t, local.UpsertSession(ctx, db.Session{ID: id, Agent: "claude", Project: "sample", Machine: "machine", MessageCount: 1, DataVersion: db.CurrentDataVersion()}))
	messages := []db.Message{{SessionID: id, Ordinal: 0, Role: "assistant", Content: "answer", Model: "model-a", ModelSource: ""}}
	require.NoError(t, local.InsertMessages(ctx, messages))
	result, err := syncer.Push(ctx, true, nil)
	require.NoError(t, err)
	assert.Zero(t, result.Errors)
	store := &Store{pg: pg}
	got, err := store.GetAllMessages(ctx, id)
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Empty(t, got[0].ModelSource)
	assert.Equal(t, "0|7:model-a|0:|0:|0:|0|0|false|false|||0:|0:|0:|0:|0:|false|false;", func() string {
		out := map[string]string{}
		q := pushMessageTokenQuery([]string{id}, out)
		rows, err := pg.QueryContext(ctx, q.sql, q.args...)
		require.NoError(t, err)
		defer rows.Close()
		require.NoError(t, q.scan(rows))
		return out[id]
	}())
	messages[0].ModelSource = "inherited"
	require.NoError(t, local.ReplaceSessionMessages(ctx, id, messages))
	result, err = syncer.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, result.SessionsPushed)
	got, err = store.GetAllMessages(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, "inherited", got[0].ModelSource)
	result, err = syncer.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.Zero(t, result.SessionsPushed)
	require.NoError(t, CheckSchemaCompat(ctx, pg))
}

func TestModelSourceHostedProjection(t *testing.T) {
	t.Parallel()
	f := newHostedFixture(t, "model-source")
	root := t.TempDir()
	rawtest.Claude(t, root)
	captureAndProjectToHosted(t, f, "model-source-v1", parser.AgentClaude, root)
	var sources []string
	rows, err := f.runtime.QueryContext(t.Context(), `SELECT model_source FROM messages WHERE role='assistant' AND model<>'' ORDER BY ordinal`)
	require.NoError(t, err)
	defer rows.Close()
	for rows.Next() {
		var source string
		require.NoError(t, rows.Scan(&source))
		sources = append(sources, source)
	}
	require.NoError(t, rows.Err())
	require.NotEmpty(t, sources)
	for _, source := range sources {
		assert.Equal(t, "entry", source)
	}
}
