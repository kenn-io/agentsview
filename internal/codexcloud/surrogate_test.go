package codexcloud

import (
	"encoding/json/jsontext"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/codexcloud/codexcloudtest"
	"go.kenn.io/agentsview/internal/codexcloud/mirror"
)

func TestFetchThreadHandlesLoneUTF16SurrogateInWireItems(t *testing.T) {
	t.Parallel()
	host := codexcloudtest.NewHost(t)
	threads := codexcloudtest.NewThreads()
	threads.Set(codexcloudtest.Thread{
		ID: "thread-surrogate",
		Turns: []codexcloudtest.Turn{{
			ID:          "turn-1",
			Status:      "completed",
			StartedAt:   ago(100),
			CompletedAt: ago(10),
		}},
	})
	host.ServeThreads(threads)
	// Override thread/items/list to emit a raw JSON payload containing a lone
	// UTF-16 surrogate escape (\ud83d) across the WebSocket wire.
	host.Handle("thread/items/list", func(jsontext.Value) (any, *codexcloudtest.Error) {
		return jsontext.Value(`{"data":[{"id":"item-1","turnId":"turn-1","item":{"type":"agentMessage","id":"msg-1","text":"bad \ud83d surrogate"}}],"nextCursor":null}`), nil
	})

	conn := listConn(t, host)
	store := NewStore(t.TempDir())
	result, err := fetchThread(t.Context(), conn, "thread-surrogate", ThreadState{}, listingRecord("thread-surrogate", ago(10)), fetchNow)
	require.NoError(t, err)
	_, _, err = commitThread(store, fetchKey, "thread-surrogate", result.Next, result.Records, fetchNow)
	require.NoError(t, err)

	path, err := store.MirrorPath(fetchKey, "thread-surrogate")
	require.NoError(t, err)
	records, err := mirror.ReadAll(t.Context(), path)
	require.NoError(t, err)
	var itemData string
	for _, rec := range records {
		if rec.Kind == mirror.KindItem {
			itemData = string(rec.Data)
		}
	}
	assert.Contains(t, itemData, "bad")
}
