package codexcloud

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"os"
	"testing"
	"time"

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

	t.Run("damaged_list_thread_id", func(t *testing.T) {
		t.Parallel()
		host := codexcloudtest.NewHost(t)
		host.Handle("thread/list", func(jsontext.Value) (any, *codexcloudtest.Error) {
			return jsontext.Value(`{"data":[{"id":"m-\ud83d","updatedAt":1700000000,"status":{"type":"idle"}}],"nextCursor":null}`), nil
		})
		conn := listConn(t, host)
		_, err := listChanged(t.Context(), conn, ListDefaultActive, 0, func(string) (int64, bool, error) { return 0, false, nil })
		require.ErrorIs(t, err, ErrProtocolChange)
	})

	t.Run("damaged_warm_resume_thread_id", func(t *testing.T) {
		t.Parallel()
		store := NewStore(t.TempDir())
		m := &Monitor{Store: store, Now: func() time.Time { return fetchNow }}
		for i, badID := range []string{`m-\ud83d`, `m-\ud83e`} {
			threadKeyID := fmt.Sprintf("thread-file-%d", i)
			raw := jsontext.Value(`{"id":"` + badID + `","preview":"hi","updatedAt":1700000000}`)
			err := m.writeResumeMetadata(fetchKey, threadKeyID, raw)
			require.ErrorIs(t, err, ErrProtocolChange)
			path, pathErr := store.MirrorPath(fetchKey, threadKeyID)
			require.NoError(t, pathErr)
			_, statErr := os.Stat(path)
			require.ErrorIs(t, statErr, os.ErrNotExist)
		}
	})

	t.Run("anchor_filtering_does_not_alias_damaged_item_ids", func(t *testing.T) {
		t.Parallel()
		rows := []jsontext.Value{
			jsontext.Value(`{"id":"r1","turnId":"t1","item":{"id":"m-\ud83d"}}`),
			jsontext.Value(`{"id":"r2","turnId":"t1","item":{"id":"m-clean"}}`),
		}
		assert.Len(t, withoutItem(rows, "m-\ufffd"), 2)
		assert.Len(t, afterItem(rows, "m-\ufffd"), 2)
		assert.Len(t, withoutItem(rows, "m-clean"), 1)
	})

	t.Run("damaged_discovery_row_id", func(t *testing.T) {
		t.Parallel()
		var row discoveryRow
		err := jsonutil.Unmarshal([]byte(`{"id":"m-\ud83d","updatedAt":1700000000}`), &row)
		require.ErrorIs(t, err, jsonutil.ErrInvalidStrictString)
	})

	t.Run("damaged_thread_parent_and_fork_ids", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name string
			raw  string
		}{
			{name: "parentThreadId", raw: `{"id":"t-1","parentThreadId":"p-\ud83d","updatedAt":1700000000}`},
			{name: "forkedFromId", raw: `{"id":"t-1","forkedFromId":"f-\ud83d","updatedAt":1700000000}`},
			{name: "spawn_parent", raw: `{"id":"t-1","source":{"subAgent":{"thread_spawn":{"parent_thread_id":"p-\ud83d"}}},"updatedAt":1700000000}`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				err := validateThreadRecordIDs(jsontext.Value(tc.raw))
				require.ErrorIs(t, err, jsonutil.ErrInvalidStrictString)
			})
		}
		// String-shaped source and string-shaped subAgent remain valid.
		require.NoError(t, validateThreadRecordIDs(jsontext.Value(`{"id":"t-1","source":"cli"}`)))
		require.NoError(t, validateThreadRecordIDs(jsontext.Value(`{"id":"t-1","source":{"subAgent":"review"}}`)))
	})

	t.Run("damaged_list_parent_id_rejected_before_retry_persistence", func(t *testing.T) {
		t.Parallel()
		host := codexcloudtest.NewHost(t)
		host.Handle("thread/list", func(jsontext.Value) (any, *codexcloudtest.Error) {
			return jsontext.Value(`{"data":[{"id":"child-1","parentThreadId":"parent-\ud83d","updatedAt":1700000000,"status":{"type":"idle"}}],"nextCursor":null}`), nil
		})
		conn := listConn(t, host)
		_, err := listChanged(t.Context(), conn, ListDefaultActive, 0, func(string) (int64, bool, error) { return 0, false, nil })
		require.ErrorIs(t, err, ErrProtocolChange)
	})

	t.Run("damaged_plan_usage_thread_id", func(t *testing.T) {
		t.Parallel()
		_, err := decodeUsageReply([]byte(`{"data_as_of":"2026-01-01T00:00:00Z","threads":[{"thread_id":"t-\ud83d","credits":"1.0"}]}`))
		require.ErrorIs(t, err, ErrProtocolChange)
	})

	t.Run("damaged_saved_descendants_quarantined_and_rebuilt", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		store := NewStore(root)
		require.NoError(t, store.SaveThread(fetchKey, "child-a", ThreadState{CountedUnder: "root-1"}))
		require.NoError(t, store.SaveThread(fetchKey, "child-b", ThreadState{CountedUnder: "root-1"}))
		descPath, err := store.path(fetchKey, "root-1", ".descendants.json")
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(descPath, []byte(`["child-\ud83d","child-\ud83e"]`), 0o600))

		ids, err := store.LoadDescendants(fetchKey, "root-1")
		require.NoError(t, err)
		assert.Equal(t, []string{"child-a", "child-b"}, ids)
		assert.FileExists(t, descPath+".corrupt")
	})

	t.Run("damaged_saved_account_refresh_key_quarantined", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		store := NewStore(root)
		require.NoError(t, store.SaveAccount(fetchKey, AccountState{AccountID: "acct-1"}))
		acctPath, err := store.path(fetchKey, "account", ".json")
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(acctPath, []byte(`{"account_id":"acct-1","refresh":{"root-\ud83d":{}}}`), 0o600))

		acct, err := store.LoadAccount(fetchKey)
		require.NoError(t, err)
		assert.Empty(t, acct.Refresh)
		assert.FileExists(t, acctPath+".corrupt")
	})

	t.Run("saved_thread_listing_with_lone_surrogate_round_trips_strictly", func(t *testing.T) {
		t.Parallel()
		store := NewStore(t.TempDir())
		st := ThreadState{
			UpdatedAt: 1700000000,
			Listing:   jsontext.Value(`{"id":"thread-1","preview":"bad \ud83d title","updatedAt":1700000000}`),
		}
		require.NoError(t, store.SaveThread(fetchKey, "thread-1", st))
		loaded, err := store.LoadThread(fetchKey, "thread-1")
		require.NoError(t, err)
		assert.Equal(t, int64(1700000000), loaded.UpdatedAt)
		assert.True(t, loaded.Listing.IsValid())
		assert.Contains(t, string(loaded.Listing), "\ufffd")
	})
}
