package parser

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// deltaFakeCLI is a stand-in `delta` executable backed by JSON fixtures. The
// provider reads Delta conversations only through the CLI, so the fixtures
// replace the running Delta app.
type deltaFakeCLI struct {
	t        *testing.T
	root     string
	store    string
	fixtures string
}

func newDeltaFakeCLI(t *testing.T) *deltaFakeCLI {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the fake delta CLI is a POSIX shell script")
	}
	root := t.TempDir()
	require.NoError(t, os.WriteFile(
		filepath.Join(root, deltaCurrentUserFile), []byte("user_test\n"), 0o644,
	))
	storeDir := filepath.Join(root, "user_test")
	require.NoError(t, os.MkdirAll(storeDir, 0o755))
	store := filepath.Join(storeDir, deltaStoreDBName)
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
if [ "$1" != "thread" ]; then
  echo "delta: unsupported fake call: $*" >&2
  exit 2
fi
id=""
prev=""
for arg in "$@"; do
  if [ "$prev" = "--" ]; then id="$arg"; fi
  prev="$arg"
done
case "$2" in
list) cat "$dir/list.json" ;;
search)
  if [ -f "$dir/search-hang" ]; then sleep 3; fi
  if [ -f "$dir/search-fail" ]; then echo "delta: search unavailable" >&2; exit 1; fi
  if [ -f "$dir/search.json" ]; then cat "$dir/search.json"; else printf '{"hits":[]}'; fi ;;
tree)
  if [ -f "$dir/hang-tree" ]; then sleep 3; fi
  if [ -f "$dir/tree-$id.json" ]; then cat "$dir/tree-$id.json"
  elif [ -f "$dir/tree.json" ]; then cat "$dir/tree.json"
  else echo "delta: thread \"$id\" not found" >&2; exit 1; fi ;;
show)
  if [ -f "$dir/hang-show-$id" ]; then sleep 3; fi
  if [ -f "$dir/show-$id.json" ]; then cat "$dir/show-$id.json"; else echo "delta: thread \"$id\" not found" >&2; exit 1; fi ;;
watch)
  if [ -f "$dir/hang-watch-$id" ]; then sleep 3; fi
  if [ -f "$dir/noisy-watch-$id" ]; then
    echo "delta: noisy start" >&2
    printf 'not json\n'
    i=0
    while [ $i -lt 400 ]; do echo "delta: noisy $i" >&2; i=$((i+1)); sleep 0.005; done
    exit 3
  fi
  if [ -f "$dir/stale-watch-$id" ]; then
    cat "$dir/stale-watch-$id.items"
    mv "$dir/stale-show-$id.json" "$dir/show-$id.json"
    mv "$dir/stale-watch-$id.items.next" "$dir/watch-$id.jsonl"
    touch -t 3001010000 "$DELTA_FAKE_ROOT/user_test/data.sqlite"
    rm -f "$dir/stale-watch-$id"
    printf '{"type":"live"}\n'
    exit 0
  fi
  if [ -f "$dir/gone-watch-$id" ]; then
    printf '[]' > "$dir/list.json"
    touch -t 3001010000 "$DELTA_FAKE_ROOT/user_test/data.sqlite"
    echo "delta: thread \"$id\" not found" >&2
    exit 1
  fi
  if [ -f "$dir/drop-watch-$id" ]; then
    printf '[]' > "$dir/list.json"
    touch -t 3001010000 "$DELTA_FAKE_ROOT/user_test/data.sqlite"
  fi
  if [ -f "$dir/watch-$id.jsonl" ]; then cat "$dir/watch-$id.jsonl"; else echo "delta: thread \"$id\" not found" >&2; exit 1; fi ;;
*)
  echo "delta: unsupported fake call: $*" >&2; exit 2 ;;
esac
`
	require.NoError(t, os.WriteFile(script, []byte(body), 0o755))
	t.Setenv("DELTA_FAKE_DIR", fixtures)
	t.Setenv("DELTA_FAKE_ROOT", root)
	t.Setenv(deltaCLIEnvOverride, script)

	fake := &deltaFakeCLI{t: t, root: root, store: store, fixtures: fixtures}
	fake.setList()
	return fake
}

func (f *deltaFakeCLI) writeFixture(name string, payload []byte) {
	f.t.Helper()
	require.NoError(f.t, os.WriteFile(filepath.Join(f.fixtures, name), payload, 0o644))
}

func (f *deltaFakeCLI) writeJSON(name string, value any) {
	f.t.Helper()
	payload, err := json.Marshal(value)
	require.NoError(f.t, err)
	f.writeFixture(name, payload)
}

func (f *deltaFakeCLI) setList(threads ...deltaThreadMeta) {
	f.writeJSON("list.json", threads)
}

func (f *deltaFakeCLI) setSearch(hits ...deltaSearchHit) {
	f.writeJSON("search.json", deltaSearchResponse{Hits: hits})
}

func (f *deltaFakeCLI) setTree(page deltaTreePage) {
	f.writeJSON("tree.json", page)
}

// setTreeFor serves a tree only for the named thread, pinning that Delta's tree
// projection answers with the whole tree containing the requested thread.
func (f *deltaFakeCLI) setTreeFor(threadID string, page deltaTreePage) {
	f.writeJSON("tree-"+threadID+".json", page)
}

func (f *deltaFakeCLI) setTranscript(threadID string, messages ...deltaFullMsg) {
	f.writeJSON("show-"+threadID+".json", []deltaThreadTranscript{{
		ID: threadID, Messages: messages,
	}})
}

func (f *deltaFakeCLI) setWatch(threadID string, items ...deltaWatchItem) {
	f.t.Helper()
	f.writeWatchFixture("watch-"+threadID+".jsonl", true, items...)
}

// writeWatchFixture writes a watch replay under an explicit file name. The live
// frame is optional so a test can stage a replay that a command emits halfway
// through a store write.
func (f *deltaFakeCLI) writeWatchFixture(
	name string, live bool, items ...deltaWatchItem,
) {
	f.t.Helper()
	var lines []string
	for _, item := range items {
		entry, err := json.Marshal(deltaWatchEntry{Type: "item", Item: &item})
		require.NoError(f.t, err)
		lines = append(lines, string(entry))
	}
	if live {
		lines = append(lines, `{"type":"live"}`)
	}
	f.writeFixture(name, []byte(strings.Join(lines, "\n")+"\n"))
}

// touch advances the store's mtime so the provider rebuilds its per-store
// snapshot, mirroring a Delta app write.
func (f *deltaFakeCLI) touch() {
	f.t.Helper()
	later := time.Now().Add(time.Duration(len(f.fixtures)) * time.Second)
	require.NoError(f.t, os.Chtimes(f.store, later, later))
}

func deltaTestItem(
	kind, turnID, author string, createdAt int64, content string,
) deltaWatchItem {
	return deltaWatchItem{
		ID:        "item-" + kind,
		Kind:      kind,
		TurnID:    turnID,
		Author:    deltaWatchAuthor{Name: author},
		CreatedAt: createdAt,
		Content:   jsontext.Value(content),
	}
}

func TestDeltaConversationFromItemsNormalizesTurns(t *testing.T) {
	const model = "openai-subscribed/gpt-6.2-sol"
	items := []deltaWatchItem{
		deltaTestItem("user_message", "", "owner", 1000, `{"text":"delegate the work"}`),
		deltaTestItem("agent_thought", "turn-1", model, 2000, `{"text":"plan the change"}`),
		deltaTestItem(
			"tool_call", "turn-1", model, 2000,
			`{"toolCallId":"call_1","name":"read_file","kind":"read",`+
				`"status":"completed","rawInput":{"path":"a.go"},`+
				`"rawOutput":"file body","locations":[{"path":"/repo/a.go"}]}`,
		),
		deltaTestItem("agent_message", "turn-1", model, 2000, `{"text":"done"}`),
		deltaTestItem(
			"cross_agent_message", "turn-1", model, 3000,
			`{"sender":"child thread","text":"received report"}`,
		),
		deltaTestItem("harness_notice", "turn-2", model, 4000, `{"text":"notice"}`),
		deltaTestItem("agent_message", "turn-2", model, 5000, `{"text":"follow-up"}`),
	}

	conversation := deltaConversationFromItems(items)
	require.Len(t, conversation.Messages, 4)
	assert.Equal(t, RoleUser, conversation.Messages[0].Role)
	assert.Equal(t, "delegate the work", conversation.Messages[0].Content)
	assert.Equal(t, 0, conversation.Messages[0].Ordinal)
	assert.Equal(t, "delegate the work", conversation.FirstMessage)

	assistant := conversation.Messages[1]
	assert.Equal(t, RoleAssistant, assistant.Role)
	assert.Equal(t, "done", assistant.Content)
	assert.Equal(t, "plan the change", assistant.ThinkingText)
	assert.True(t, assistant.HasThinking)
	assert.True(t, assistant.HasToolUse)
	assert.Equal(t, model, assistant.Model)
	require.Len(t, assistant.ToolCalls, 1)
	assert.Equal(t, "call_1", assistant.ToolCalls[0].ToolUseID)
	assert.Equal(t, "read_file", assistant.ToolCalls[0].ToolName)
	assert.Equal(t, `{"path":"a.go"}`, assistant.ToolCalls[0].InputJSON)
	assert.Empty(t, assistant.ToolCalls[0].FilePath,
		"a read tool call does not name a written file")
	require.Len(t, assistant.ToolResults, 1)
	assert.Equal(t, "call_1", assistant.ToolResults[0].ToolUseID)
	assert.Equal(t, "file body", DecodeContent(assistant.ToolResults[0].ContentRaw))

	system := conversation.Messages[2]
	assert.Equal(t, RoleSystem, system.Role)
	assert.True(t, system.IsSystem)
	assert.Equal(t, "received report", system.Content)

	// The harness notice ends the assistant group, so the follow-up message is
	// its own assistant message rather than a continuation of turn-1.
	assert.Equal(t, RoleAssistant, conversation.Messages[3].Role)
	assert.Equal(t, "follow-up", conversation.Messages[3].Content)
	assert.Equal(t, 1, conversation.UserMessages)
	assert.Equal(t, time.UnixMilli(1000).UTC(), conversation.StartedAt)
	assert.Equal(t, time.UnixMilli(5000).UTC(), conversation.EndedAt)
}

func TestDeltaAssistantGroupSplitsOnModelChange(t *testing.T) {
	items := []deltaWatchItem{
		deltaTestItem("agent_message", "t1", "provider/first", 1000, `{"text":"one"}`),
		deltaTestItem("agent_message", "t1", "provider/second", 2000, `{"text":"two"}`),
	}
	conversation := deltaConversationFromItems(items)
	require.Len(t, conversation.Messages, 2)
	assert.Equal(t, "provider/first", conversation.Messages[0].Model)
	assert.Equal(t, "one", conversation.Messages[0].Content)
	assert.Equal(t, "provider/second", conversation.Messages[1].Model)
	assert.Equal(t, "two", conversation.Messages[1].Content)
}

func TestDeltaAssistantGroupSplitsOnTurnChange(t *testing.T) {
	items := []deltaWatchItem{
		deltaTestItem("agent_message", "turn-1", "provider/model", 1000, `{"text":"first turn"}`),
		deltaTestItem("tool_call", "turn-1", "provider/model", 1000,
			`{"toolCallId":"call_1","name":"read_file","rawOutput":"one"}`),
		deltaTestItem("agent_message", "turn-2", "provider/model", 2000, `{"text":"second turn"}`),
	}
	conversation := deltaConversationFromItems(items)
	require.Len(t, conversation.Messages, 2,
		"a new turn ID starts a new assistant message even with the same model")
	assert.Equal(t, "first turn", conversation.Messages[0].Content)
	require.Len(t, conversation.Messages[0].ToolCalls, 1)
	assert.Equal(t, "second turn", conversation.Messages[1].Content)
}

func TestDeltaSpawnSubthreadRecordsSubagentSession(t *testing.T) {
	const childID = "ksChildThreadId"
	tests := []struct {
		name    string
		content string
		want    string
	}{
		{
			name: "structured output",
			content: `{"toolCallId":"call_1","name":"spawn_subthread",` +
				`"rawInput":{"profile":"worker"},` +
				`"rawOutput":{"thread_id":"` + childID + `","status":"started"}}`,
			want: deltaIDPrefix + childID,
		},
		{
			name: "string output",
			content: `{"toolCallId":"call_1","name":"spawn_subthread",` +
				`"rawOutput":"{\"thread_id\":\"` + childID + `\"}"}`,
			want: deltaIDPrefix + childID,
		},
		{
			name: "invalid thread id",
			content: `{"toolCallId":"call_1","name":"spawn_subthread",` +
				`"rawOutput":{"thread_id":"../escape"}}`,
			want: "",
		},
		{
			name: "other tool",
			content: `{"toolCallId":"call_1","name":"read_file",` +
				`"rawOutput":{"thread_id":"` + childID + `"}}`,
			want: "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			item := deltaTestItem("tool_call", "turn", "model", 1000, tt.content)
			call, _, ok := deltaToolCallFromItem(item)
			require.True(t, ok)
			assert.Equal(t, tt.want, call.SubagentSessionID)
		})
	}
}

func TestDeltaWriteToolRecordsFilePath(t *testing.T) {
	item := deltaTestItem(
		"tool_call", "turn", "model", 1000,
		`{"toolCallId":"call_2","name":"edit_file","kind":"edit",`+
			`"rawInput":{"path":"a.go"},"rawOutput":"ok",`+
			`"locations":[{"path":"/repo/a.go"}]}`,
	)
	call, _, ok := deltaToolCallFromItem(item)
	require.True(t, ok)
	assert.Equal(t, "/repo/a.go", call.FilePath)
	assert.Equal(t, NormalizeToolCategory("edit_file"), call.Category)
}

func TestDeltaCrossAgentMessageFallsBackToSender(t *testing.T) {
	message := deltaTestItem("cross_agent_message", "turn", "model", 1000, `{"sender":"child thread"}`)
	assert.Equal(t, "child thread", deltaCrossAgentText(message),
		"a message with no text is identified by its sender")
	assert.Equal(t, "body", deltaCrossAgentText(
		deltaTestItem("cross_agent_message", "turn", "model", 1000, `{"sender":"child","text":"body"}`),
	))
	assert.Empty(t, deltaCrossAgentText(
		deltaTestItem("cross_agent_message", "turn", "model", 1000, `not json`),
	))
}

func TestDeltaToolOutputFallsBackToContentBlocks(t *testing.T) {
	tool := deltaWatchToolCall{
		ToolCallID: "call_1",
		Name:       "read_file",
		Content: []deltaWatchToolContent{{
			Type:    "content",
			Content: deltaWatchToolInner{Type: "text", Text: "block body"},
		}},
	}
	assert.Equal(t, "block body", deltaToolOutput(tool),
		"a tool record with no raw output is read from its content blocks")

	tool.RawOutput = jsontext.Value(`"raw body"`)
	assert.Equal(t, "raw body", deltaToolOutput(tool))
}

func TestDeltaRelationshipType(t *testing.T) {
	tests := []struct {
		name         string
		parentID     string
		agentSpawned bool
		want         RelationshipType
	}{
		{"root thread", "", false, RelNone},
		{"spawned subagent", "parent", true, RelSubagent},
		{"forked subthread", "parent", false, RelContinuation},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, deltaRelationshipType(tt.parentID, tt.agentSpawned))
		})
	}
}

func TestDeltaStorePathResolution(t *testing.T) {
	t.Run("current user marker", func(t *testing.T) {
		fake := newDeltaFakeCLI(t)
		assert.Equal(t, fake.store, deltaStorePath(fake.root))
	})

	t.Run("single account without marker", func(t *testing.T) {
		root := t.TempDir()
		store := filepath.Join(root, "user_only", deltaStoreDBName)
		require.NoError(t, os.MkdirAll(filepath.Dir(store), 0o755))
		require.NoError(t, os.WriteFile(store, []byte("store"), 0o644))
		assert.Equal(t, store, deltaStorePath(root))
	})

	t.Run("no store", func(t *testing.T) {
		assert.Empty(t, deltaStorePath(t.TempDir()))
		assert.Empty(t, deltaStorePath(""))
	})

	t.Run("marker without store", func(t *testing.T) {
		root := t.TempDir()
		require.NoError(t, os.WriteFile(
			filepath.Join(root, deltaCurrentUserFile), []byte("user_missing"), 0o644,
		))
		assert.Empty(t, deltaStorePath(root))
	})

	t.Run("marker naming a non-account directory", func(t *testing.T) {
		root := t.TempDir()
		require.NoError(t, os.WriteFile(
			filepath.Join(root, deltaCurrentUserFile), []byte("foo\n"), 0o644,
		))
		store := filepath.Join(root, "foo", deltaStoreDBName)
		require.NoError(t, os.MkdirAll(filepath.Dir(store), 0o755))
		require.NoError(t, os.WriteFile(store, []byte("store"), 0o644))
		assert.Empty(t, deltaStorePath(root),
			"only an account directory the store path lookups accept can be selected")
	})
}

func TestDeltaClassifyPath(t *testing.T) {
	fake := newDeltaFakeCLI(t)
	virtual := VirtualSourcePath(fake.store, "thread-1")

	match, ok := deltaClassifyPath(fake.root, virtual, false)
	require.True(t, ok)
	assert.Equal(t, virtual, match.Path)
	assert.Equal(t, fake.store, match.Container)
	assert.Equal(t, "thread-1", match.MemberID)

	match, ok = deltaClassifyPath(fake.root, fake.store, false)
	require.True(t, ok)
	assert.Empty(t, match.MemberID)
	assert.Equal(t, fake.store, match.Container)

	match, ok = deltaClassifyPath(fake.root, fake.store+"-wal", true)
	require.True(t, ok)
	assert.Equal(t, fake.store, match.Container)

	_, ok = deltaClassifyPath(fake.root, fake.store+"-wal", false)
	assert.False(t, ok, "an unchanged-path lookup does not classify a journal sibling")

	other := filepath.Join(fake.root, "user_other", deltaStoreDBName)
	_, ok = deltaClassifyPath(fake.root, VirtualSourcePath(other, "thread-1"), true)
	assert.False(t, ok, "another account directory is not the active store")

	_, ok = deltaClassifyPath(fake.root, VirtualSourcePath(fake.store, "../escape"), true)
	assert.False(t, ok)

	_, ok = deltaClassifyPath(fake.root, filepath.Join(fake.root, "unrelated.txt"), true)
	assert.False(t, ok)

	// A store that vanished classifies so archived sessions can be reconciled
	// against the gone container.
	require.NoError(t, os.Remove(fake.store))
	match, ok = deltaClassifyPath(fake.root, fake.store, true)
	require.True(t, ok)
	assert.Equal(t, fake.store, match.Container)
	assert.Empty(t, match.MemberID)
	match, ok = deltaClassifyPath(fake.root, fake.store+"-wal", true)
	require.True(t, ok)
	assert.Equal(t, fake.store, match.Container)
}

func TestDeltaCLIErrorsAndTimeouts(t *testing.T) {
	fake := newDeltaFakeCLI(t)
	fake.setList(deltaThreadMeta{ID: "thread-1", Name: "Thread"})
	fake.setWatch("thread-1")

	ctx := context.Background()
	dataDir := deltaDataDir(fake.store)
	_, err := deltaThreadTranscriptSummary(ctx, dataDir, "missing")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not found",
		"the CLI's stderr text reaches the error")

	// A hanging request fails with the sentinel error instead of blocking.
	previous := deltaCLIRequestTimeout
	deltaCLIRequestTimeout = 100 * time.Millisecond
	t.Cleanup(func() { deltaCLIRequestTimeout = previous })
	require.NoError(t, os.WriteFile(
		filepath.Join(fake.fixtures, "hang-show-thread-1"), nil, 0o644,
	))
	_, err = deltaThreadTranscriptSummary(ctx, dataDir, "thread-1")
	require.Error(t, err)
	assert.True(t, errors.Is(err, errDeltaCLITimeout),
		"timeout must be recognizable: %v", err)
}

// A thread whose projection is an empty array is still listed, so the empty
// answer is malformed rather than a deletion.
func TestDeltaThreadShowEmptyResponseIsAnError(t *testing.T) {
	fake := newDeltaFakeCLI(t)
	fake.writeJSON("show-empty.json", []deltaThreadTranscript{})

	_, err := deltaThreadTranscriptSummary(
		context.Background(), deltaDataDir(fake.store), "empty",
	)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "empty response")
}

// The watch process keeps writing stderr while its stream is being decoded. The
// error path must stop the child and reap it before reading that buffer, or it
// reads a buffer exec's copy goroutine is still writing.
func TestDeltaWatchErrorPathSurfacesStderr(t *testing.T) {
	fake := newDeltaFakeCLI(t)
	require.NoError(t, os.WriteFile(
		filepath.Join(fake.fixtures, "noisy-watch-noisy"), nil, 0o644,
	))

	_, err := deltaWatchThread(
		context.Background(), deltaDataDir(fake.store), "noisy",
	)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "delta: noisy start",
		"the CLI's stderr text reaches the error: %v", err)
}

func TestDeltaWatchStreamRequiresLiveFrame(t *testing.T) {
	fake := newDeltaFakeCLI(t)
	fake.writeFixture("watch-truncated.jsonl", []byte(
		`{"type":"item","item":{"id":"a","kind":"agent_message",`+
			`"author":{"name":"model"},"created_at":1000,`+
			`"content":{"text":"partial"}}}`+"\n",
	))

	_, err := deltaWatchThread(context.Background(), deltaDataDir(fake.store), "truncated")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "live frame")
}

// The replay cap bounds the whole stream, not one line: two lines that each fit
// under the cap must still fail when their sum exceeds it.
func TestDeltaWatchStreamByteCapBoundsTheWholeReplay(t *testing.T) {
	fake := newDeltaFakeCLI(t)
	line := `{"type":"item","item":{"id":"a","kind":"agent_message",` +
		`"author":{"name":"model"},"created_at":1000,` +
		`"content":{"text":"0123456789012345678901234567890123456789"}}}` + "\n"
	const capBytes = 200
	require.Less(t, len(line), capBytes, "one line must fit under the cap")
	fake.writeFixture("watch-wide.jsonl", []byte(line+line+`{"type":"live"}`+"\n"))

	path := filepath.Join(fake.fixtures, "watch-wide.jsonl")
	file, err := os.Open(path)
	require.NoError(t, err)
	defer file.Close()
	_, err = readDeltaWatchStream(file, capBytes)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "exceeded")

	file2, err := os.Open(path)
	require.NoError(t, err)
	defer file2.Close()
	items, err := readDeltaWatchStream(file2, 4096)
	require.NoError(t, err)
	assert.Len(t, items, 2)
}
