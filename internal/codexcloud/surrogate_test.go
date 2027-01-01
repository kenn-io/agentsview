package codexcloud

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/codexcloud/codexcloudtest"
	"go.kenn.io/agentsview/internal/codexcloud/mirror"
	"go.kenn.io/agentsview/internal/jsonutil"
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
	// Confirm the raw wire item received from the fake host still carried the
	// lone surrogate escape (so a strict decoder would have rejected it).
	var rawWireItem []byte
	for _, rec := range result.Records {
		if rec.Kind == mirror.KindItem {
			rawWireItem = rec.Data
		}
	}
	require.NotEmpty(t, rawWireItem)
	var strictCheck any
	require.Error(t, json.Unmarshal(rawWireItem, &strictCheck), "fixture must transmit an actual lone surrogate escape")

	_, _, err = commitThread(store, fetchKey, "thread-surrogate", result.Next, result.Records, fetchNow)
	require.NoError(t, err)

	path, err := store.MirrorPath(fetchKey, "thread-surrogate")
	require.NoError(t, err)
	records, err := mirror.ReadAll(t.Context(), path)
	require.NoError(t, err)
	var itemData []byte
	for _, rec := range records {
		if rec.Kind == mirror.KindItem {
			itemData = rec.Data
		}
	}
	require.NotEmpty(t, itemData)

	var decoded struct {
		Item struct {
			Text string `json:"text"`
		} `json:"item"`
	}
	require.NoError(t, jsonutil.Unmarshal(itemData, &decoded))
	assert.Equal(t, "bad \ufffd surrogate", decoded.Item.Text)
}

func TestFetchThreadRejectsDamagedIdentifiers(t *testing.T) {
	t.Parallel()

	t.Run("damaged_item_id", func(t *testing.T) {
		t.Parallel()
		host := codexcloudtest.NewHost(t)
		threads := codexcloudtest.NewThreads()
		threads.Set(codexcloudtest.Thread{
			ID: "thread-bad-item",
			Turns: []codexcloudtest.Turn{{
				ID:          "turn-1",
				Status:      "completed",
				StartedAt:   ago(100),
				CompletedAt: ago(10),
			}},
		})
		host.ServeThreads(threads)
		host.Handle("thread/items/list", func(jsontext.Value) (any, *codexcloudtest.Error) {
			return jsontext.Value(`{"data":[{"id":"item-\ud83d","turnId":"turn-1","item":{"type":"agentMessage","id":"msg-1","text":"ok"}}],"nextCursor":null}`), nil
		})

		conn := listConn(t, host)
		_, err := fetchThread(t.Context(), conn, "thread-bad-item", ThreadState{}, listingRecord("thread-bad-item", ago(10)), fetchNow)
		require.ErrorIs(t, err, ErrProtocolChange)
	})

	t.Run("damaged_turn_id", func(t *testing.T) {
		t.Parallel()
		host := codexcloudtest.NewHost(t)
		host.Handle("thread/turns/list", func(jsontext.Value) (any, *codexcloudtest.Error) {
			return jsontext.Value(`{"data":[{"id":"turn-\ud83d","status":"completed","startedAt":100,"completedAt":110}],"nextCursor":null}`), nil
		})

		conn := listConn(t, host)
		_, err := fetchThread(t.Context(), conn, "thread-bad-turn", ThreadState{}, listingRecord("thread-bad-turn", ago(10)), fetchNow)
		require.ErrorIs(t, err, ErrProtocolChange)
	})
}
