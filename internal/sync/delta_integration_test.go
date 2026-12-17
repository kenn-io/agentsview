package sync_test

import (
	"encoding/json/v2"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
)

// deltaTestStore is a fake `delta` CLI plus the JSON fixtures it serves. Delta
// conversations are only readable through the CLI, so the sync integration
// test drives a fixture-backed executable instead of a Delta installation.
type deltaTestStore struct {
	root     string
	store    string
	fixtures string
}

func newDeltaTestStore(t *testing.T) *deltaTestStore {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the fake delta CLI is a POSIX shell script")
	}
	root := t.TempDir()
	require.NoError(t, os.WriteFile(
		filepath.Join(root, "current-user"), []byte("user_test\n"), 0o644,
	))
	storeDir := filepath.Join(root, "user_test")
	require.NoError(t, os.MkdirAll(storeDir, 0o755))
	store := filepath.Join(storeDir, "data.sqlite")
	require.NoError(t, os.WriteFile(store, []byte("store"), 0o644))
	fixtures := filepath.Join(root, "fixtures")
	require.NoError(t, os.MkdirAll(fixtures, 0o755))

	script := filepath.Join(root, "delta")
	const body = `#!/bin/sh
set -e
dir="$DELTA_FAKE_DIR"
if [ "$1" != "--database-dir" ]; then
  echo "delta: missing database dir: $*" >&2
  exit 64
fi
if [ "$2" != "$DELTA_FAKE_ROOT" ]; then
  echo "delta: unexpected database dir: $2" >&2
  exit 64
fi
shift 2
id=""
prev=""
for arg in "$@"; do
  if [ "$prev" = "--" ]; then id="$arg"; fi
  prev="$arg"
done
case "$2" in
list) cat "$dir/list.json" ;;
search) cat "$dir/search.json" ;;
tree)
  if [ -f "$dir/tree-$id.json" ]; then cat "$dir/tree-$id.json"; else cat "$dir/tree.json"; fi ;;
show) cat "$dir/show-$id.json" ;;
watch) cat "$dir/watch-$id.jsonl" ;;
*)
  echo "delta: unsupported fake call: $*" >&2; exit 2 ;;
esac
`
	require.NoError(t, os.WriteFile(script, []byte(body), 0o755))
	t.Setenv("DELTA_FAKE_DIR", fixtures)
	t.Setenv("DELTA_FAKE_ROOT", root)
	t.Setenv("AGENTSVIEW_DELTA_CLI", script)
	return &deltaTestStore{root: root, store: store, fixtures: fixtures}
}

func (s *deltaTestStore) write(t *testing.T, name string, payload any) {
	t.Helper()
	body, err := json.Marshal(payload)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(s.fixtures, name), body, 0o644))
}

// touch advances the store's mtime so the provider rebuilds the thread listing
// it cached for the previous store version, mirroring a Delta app write.
func (s *deltaTestStore) touch(t *testing.T) {
	t.Helper()
	later := time.Now().Add(2 * time.Second)
	require.NoError(t, os.Chtimes(s.store, later, later))
}

func TestSyncDeltaThreadsLinkSubagentsAndForks(t *testing.T) {
	store := newDeltaTestStore(t)
	store.write(t, "list.json", []map[string]any{
		{"id": "parent", "name": "Parent thread", "created_at_utc": "2026-12-16 10:00:00 UTC"},
		{"id": "subagent", "name": "Subagent thread", "created_at_utc": "2026-12-16 10:05:00 UTC"},
		{"id": "fork", "name": "Forked subthread", "created_at_utc": "2026-12-16 10:06:00 UTC"},
	})
	store.write(t, "search.json", map[string]any{"hits": []map[string]any{
		{"id": "parent", "name": "Parent thread", "repositories": []string{"agentsview"}},
	}})
	store.write(t, "tree.json", map[string]any{
		"root_id":   "parent",
		"root_name": "Parent thread",
		"threads": []map[string]any{
			{"id": "subagent", "parent_id": "parent", "name": "Subagent thread", "kind": "plain", "agent_spawned": true},
			{"id": "fork", "parent_id": "parent", "name": "Forked subthread", "kind": "plain", "agent_spawned": false},
		},
	})
	store.write(t, "show-parent.json", []map[string]any{{
		"id": "parent",
		"messages": []map[string]any{
			{"number": 1, "role": "user", "created_at_utc": "2026-12-16T10:00:01.000Z"},
			{"number": 2, "role": "assistant", "created_at_utc": "2026-12-16T10:00:05.000Z"},
		},
	}})
	store.write(t, "show-subagent.json", []map[string]any{{
		"id": "subagent",
		"messages": []map[string]any{
			{"number": 1, "role": "user", "created_at_utc": "2026-12-16T10:05:01.000Z"},
		},
	}})
	store.write(t, "show-fork.json", []map[string]any{{
		"id": "fork",
		"messages": []map[string]any{
			{"number": 1, "role": "user", "created_at_utc": "2026-12-16T10:06:01.000Z"},
		},
	}})
	writeWatch := func(id string, items ...map[string]any) {
		t.Helper()
		body := ""
		for _, item := range items {
			line, err := json.Marshal(map[string]any{"type": "item", "item": item})
			require.NoError(t, err)
			body += string(line) + "\n"
		}
		body += "{\"type\":\"live\"}\n"
		require.NoError(t, os.WriteFile(
			filepath.Join(store.fixtures, "watch-"+id+".jsonl"), []byte(body), 0o644,
		))
	}
	writeWatch("parent",
		map[string]any{
			"id": "item-1", "kind": "user_message", "author": map[string]any{"name": "owner"},
			"created_at": 1797390001000, "content": map[string]any{"text": "split the work"},
		},
		map[string]any{
			"id": "item-2", "kind": "tool_call", "turn_id": "turn-1",
			"author":     map[string]any{"name": "openai-subscribed/gpt-6.2-sol"},
			"created_at": 1797390001500,
			"content": map[string]any{
				"toolCallId": "call_spawn", "name": "spawn_subthread",
				"rawInput":  map[string]any{"profile": "worker"},
				"rawOutput": map[string]any{"thread_id": "subagent", "status": "started"},
			},
		},
		map[string]any{
			"id": "item-3", "kind": "agent_message", "turn_id": "turn-1",
			"author":     map[string]any{"name": "openai-subscribed/gpt-6.2-sol"},
			"created_at": 1797390002000, "content": map[string]any{"text": "delegated"},
		},
	)
	writeWatch("subagent",
		map[string]any{
			"id": "item-1", "kind": "user_message", "author": map[string]any{"name": "owner"},
			"created_at": 1797390301000, "content": map[string]any{"text": "do the thing"},
		},
	)
	writeWatch("fork",
		map[string]any{
			"id": "item-1", "kind": "user_message", "author": map[string]any{"name": "owner"},
			"created_at": 1797390361000, "content": map[string]any{"text": "try another way"},
		},
	)

	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentDelta: {store.root},
		},
		Machine: "local",
	})

	stats := engine.SyncAll(t.Context(), nil)
	assert.Zero(t, stats.Failed)
	assert.Equal(t, 3, stats.Synced)

	parent, err := database.GetSession(t.Context(), "delta:parent")
	require.NoError(t, err)
	require.NotNil(t, parent)
	assert.Nil(t, parent.ParentSessionID)
	assert.Equal(t, "agentsview", parent.Project)
	require.NotNil(t, parent.FirstMessage)
	assert.Equal(t, "split the work", *parent.FirstMessage)
	assert.Equal(t, store.store+"#parent", database.GetSessionFilePath(t.Context(), "delta:parent"))

	sub, err := database.GetSession(t.Context(), "delta:subagent")
	require.NoError(t, err)
	require.NotNil(t, sub)
	require.NotNil(t, sub.ParentSessionID)
	assert.Equal(t, "delta:parent", *sub.ParentSessionID)
	assert.Equal(t, "subagent", sub.RelationshipType)

	fork, err := database.GetSession(t.Context(), "delta:fork")
	require.NoError(t, err)
	require.NotNil(t, fork)
	require.NotNil(t, fork.ParentSessionID)
	assert.Equal(t, "delta:parent", *fork.ParentSessionID)
	assert.Equal(t, "continuation", fork.RelationshipType)
}

func TestSyncDeltaThreadRemovalRetiresSession(t *testing.T) {
	store := newDeltaTestStore(t)
	list := func(ids ...string) []map[string]any {
		threads := make([]map[string]any, 0, len(ids))
		for _, id := range ids {
			threads = append(threads, map[string]any{
				"id": id, "name": id, "created_at_utc": "2026-12-16 10:00:00 UTC",
			})
		}
		return threads
	}
	store.write(t, "list.json", list("kept", "removed"))
	store.write(t, "search.json", map[string]any{"hits": []map[string]any{}})
	store.write(t, "tree.json", map[string]any{
		"root_id": "kept", "root_name": "kept", "threads": []map[string]any{},
	})
	for _, id := range []string{"kept", "removed"} {
		store.write(t, "show-"+id+".json", []map[string]any{{
			"id": id,
			"messages": []map[string]any{
				{"number": 1, "role": "user", "created_at_utc": "2026-12-16T10:00:01.000Z"},
			},
		}})
		body := "{\"type\":\"item\",\"item\":{\"id\":\"item-1\",\"kind\":\"user_message\"," +
			"\"author\":{\"name\":\"owner\"},\"created_at\":1797390001000," +
			"\"content\":{\"text\":\"hello\"}}}\n{\"type\":\"live\"}\n"
		require.NoError(t, os.WriteFile(
			filepath.Join(store.fixtures, "watch-"+id+".jsonl"), []byte(body), 0o644,
		))
	}

	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentDelta: {store.root},
		},
		Machine: "local",
	})

	stats := engine.SyncAll(t.Context(), nil)
	assert.Zero(t, stats.Failed)
	assert.Equal(t, 2, stats.Synced)

	beforeDelete, err := database.GetSessionFull(t.Context(), "delta:removed")
	require.NoError(t, err)
	require.NotNil(t, beforeDelete)

	// Delta no longer lists the removed thread, and a store write classifies to
	// the deleted member only.
	store.write(t, "list.json", list("kept"))
	store.touch(t)
	require.NoError(t, engine.SyncPathsContext(t.Context(), []string{store.store}))

	kept, err := database.GetSession(t.Context(), "delta:kept")
	require.NoError(t, err)
	assert.NotNil(t, kept)

	removed, err := database.GetSession(t.Context(), "delta:removed")
	require.NoError(t, err)
	assert.NotNil(t, removed,
		"a missing source must leave the archived session browsable")
	archived, err := database.GetSessionFull(t.Context(), "delta:removed")
	require.NoError(t, err)
	assertSourceMissingState(t, archived)
	assert.Equal(t, beforeDelete.MessageCount, archived.MessageCount,
		"source loss must retain the archived transcript")
}

// The persistency of the thread freshness pair: an untouched thread is skipped
// on the next pass, while a turn that is still streaming (same boundary
// timestamp, growing boundary offsets) is re-parsed.
func TestSyncDeltaBoundaryDigestDrivesFreshness(t *testing.T) {
	store := newDeltaTestStore(t)
	store.write(t, "list.json", []map[string]any{
		{"id": "thread-1", "name": "Thread", "created_at_utc": "2026-12-16 10:00:00 UTC"},
	})
	store.write(t, "search.json", map[string]any{"hits": []map[string]any{}})
	store.write(t, "tree.json", map[string]any{
		"root_id": "thread-1", "root_name": "Thread", "threads": []map[string]any{},
	})
	setBoundaries := func(assistantEndByte int) {
		store.write(t, "show-thread-1.json", []map[string]any{{
			"id": "thread-1",
			"messages": []map[string]any{
				{"number": 1, "role": "user", "created_at_utc": "2026-12-16T10:00:01.000Z",
					"start_byte": 1, "end_byte": 100},
				{"number": 2, "role": "assistant", "created_at_utc": "2026-12-16T10:00:05.000Z",
					"start_byte": 100, "end_byte": assistantEndByte},
			},
		}})
	}
	writeDeltaWatchFixture(t, store, "thread-1", "hello")
	setBoundaries(400)

	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentDelta: {store.root},
		},
		Machine: "local",
	})
	stats := engine.SyncAll(t.Context(), nil)
	assert.Zero(t, stats.Failed)
	assert.Equal(t, 1, stats.Synced)

	// A store write that leaves the thread's boundaries alone skips the rewrite.
	store.touch(t)
	stats = engine.SyncAll(t.Context(), nil)
	assert.Zero(t, stats.Failed)
	assert.Zero(t, stats.Synced, "an unchanged thread must not be rewritten")

	// The same turn grows: both boundaries keep their timestamps and the second
	// message only gains more content, so the projection's offsets move and the
	// session is rewritten with the new streamed text.
	writeDeltaWatchFixture(t, store, "thread-1", "continued text")
	setBoundaries(900)
	store.touch(t)
	stats = engine.SyncAll(t.Context(), nil)
	assert.Zero(t, stats.Failed)
	assert.Equal(t, 1, stats.Synced, "a streaming turn must be re-parsed")
	messages, err := database.GetMessages(t.Context(), "delta:thread-1", 0, 100, true)
	require.NoError(t, err)
	require.NotEmpty(t, messages)
	assert.Equal(t, "continued text", messages[len(messages)-1].Content,
		"the rewritten session must hold the replayed transcript")

	// A rename and a project change move the digest even though no message
	// boundary changed.
	store.write(t, "list.json", []map[string]any{
		{"id": "thread-1", "name": "Renamed thread", "created_at_utc": "2026-12-16 10:00:00 UTC"},
	})
	store.write(t, "search.json", map[string]any{"hits": []map[string]any{
		{"id": "thread-1", "repositories": []string{"new-repo"}},
	}})
	store.touch(t)
	stats = engine.SyncAll(t.Context(), nil)
	assert.Zero(t, stats.Failed)
	assert.Equal(t, 1, stats.Synced, "a rename or project change must be re-parsed")
	renamed, err := database.GetSessionFull(t.Context(), "delta:thread-1")
	require.NoError(t, err)
	require.NotNil(t, renamed)
	require.NotNil(t, renamed.SessionName)
	assert.Equal(t, "Renamed thread", *renamed.SessionName)
	assert.Equal(t, "new-repo", renamed.Project)
}

// writeDeltaThreadFixture writes the listing-independent fixtures one thread
// needs: a transcript projection and a watch replay carrying one message.
func writeDeltaThreadFixture(t *testing.T, store *deltaTestStore, id, text string) {
	t.Helper()
	store.write(t, "show-"+id+".json", []map[string]any{{
		"id": id,
		"messages": []map[string]any{
			{"number": 1, "role": "user", "created_at_utc": "2026-12-16T10:00:01.000Z"},
		},
	}})
	writeDeltaWatchFixture(t, store, id, text)
}

// writeDeltaWatchFixture rewrites only a thread's watch replay, so a test can
// change the streamed content without touching the transcript projection whose
// boundaries gate freshness.
func writeDeltaWatchFixture(t *testing.T, store *deltaTestStore, id, text string) {
	t.Helper()
	body := "{\"type\":\"item\",\"item\":{\"id\":\"item-1\",\"kind\":\"user_message\"," +
		"\"author\":{\"name\":\"owner\"},\"created_at\":1797390001000," +
		"\"content\":{\"text\":\"" + text + "\"}}}\n{\"type\":\"live\"}\n"
	require.NoError(t, os.WriteFile(
		filepath.Join(store.fixtures, "watch-"+id+".jsonl"), []byte(body), 0o644,
	))
}

// The reconcile path is what refreshes Delta in the daemon (it declares no watch
// roots). A thread Delta stops listing must retire on that path, while a stored
// thread whose CLI read is a timeout keeps its archived transcript.
func TestSyncDeltaReconcileRetiresRemovedThread(t *testing.T) {
	store := newDeltaTestStore(t)
	store.write(t, "list.json", []map[string]any{
		{"id": "kept", "name": "kept", "created_at_utc": "2026-12-16 10:00:00 UTC"},
		{"id": "removed", "name": "removed", "created_at_utc": "2026-12-16 10:00:00 UTC"},
	})
	store.write(t, "search.json", map[string]any{"hits": []map[string]any{}})
	store.write(t, "tree.json", map[string]any{
		"root_id": "kept", "root_name": "kept", "threads": []map[string]any{},
	})
	writeDeltaThreadFixture(t, store, "kept", "hello")
	writeDeltaThreadFixture(t, store, "removed", "goodbye")

	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentDelta: {store.root},
		},
		Machine: "local",
	})

	stats := engine.SyncAll(t.Context(), nil)
	assert.Zero(t, stats.Failed)
	assert.Equal(t, 2, stats.Synced)

	store.write(t, "list.json", []map[string]any{
		{"id": "kept", "name": "kept", "created_at_utc": "2026-12-16 10:00:00 UTC"},
	})
	store.touch(t)
	require.NoError(t, engine.ReconcileProviderRoots(
		t.Context(), parser.AgentDelta, []string{store.root},
	))

	kept, err := database.GetSession(t.Context(), "delta:kept")
	require.NoError(t, err)
	assert.NotNil(t, kept)

	removed, err := database.GetSessionFull(t.Context(), "delta:removed")
	require.NoError(t, err)
	assertSourceMissingState(t, removed)
}

// A machine that keeps the Delta store but loses the CLI must not have its
// archived Delta sessions retired: discovery fails, so the scope is retried
// instead of read as an empty store.
func TestSyncDeltaReconcileWithoutCLIKeepsSessions(t *testing.T) {
	store := newDeltaTestStore(t)
	store.write(t, "list.json", []map[string]any{
		{"id": "thread-1", "name": "Thread", "created_at_utc": "2026-12-16 10:00:00 UTC"},
	})
	store.write(t, "search.json", map[string]any{"hits": []map[string]any{}})
	store.write(t, "tree.json", map[string]any{
		"root_id": "thread-1", "root_name": "Thread", "threads": []map[string]any{},
	})
	writeDeltaThreadFixture(t, store, "thread-1", "hello")

	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentDelta: {store.root},
		},
		Machine: "local",
	})
	stats := engine.SyncAll(t.Context(), nil)
	assert.Zero(t, stats.Failed)
	assert.Equal(t, 1, stats.Synced)

	t.Setenv("AGENTSVIEW_DELTA_CLI", filepath.Join(t.TempDir(), "no-delta"))
	store.touch(t)
	// The pass reports the incomplete scope so it is retried later.
	require.Error(t, engine.ReconcileProviderRoots(
		t.Context(), parser.AgentDelta, []string{store.root},
	))

	session, err := database.GetSessionFull(t.Context(), "delta:thread-1")
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.Nil(t, session.SourceMissingAt,
		"a missing CLI is not proof that the thread was deleted")
}
