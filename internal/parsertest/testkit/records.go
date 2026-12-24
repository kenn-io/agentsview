package testkit

import (
	"bytes"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func ClaudeTranscript(firstMessage string) string {
	return testjsonl.JoinJSONL(
		testjsonl.ClaudeUserJSON(firstMessage, TimeEarly),
		testjsonl.ClaudeAssistantJSON("Done.", TimeEarlyS1),
	)
}

// ClaudeMetadataLine builds a single Claude JSONL line with all
// metadata fields used by the metadata extraction tests.
func ClaudeMetadataLine(m map[string]any) string {
	b, err := json.Marshal(m)
	if err != nil {
		panic(err)
	}
	return string(b)
}

func VSCodeCopilotJSONL(sessionID, prompt string) string {
	return strings.Join([]string{
		`{"kind":0,"v":{"version":3,"sessionId":"` + sessionID + `","creationDate":1770650022790,"requests":[]}}`,
		`{"kind":2,"k":["requests"],"v":[{"requestId":"req1","timestamp":1770650031889,"message":{"text":"` + prompt + `","parts":[]},"response":[{"value":"Hi from VS Code"}],"modelId":"copilot/gpt-4o"}]}`,
	}, "\n") + "\n"
}

func WriteWorkspaceManifestSessions(t *testing.T, root string, ids ...string) {
	t.Helper()
	hashDir := filepath.Join(root, "workspaceStorage", "ws-hash")
	chatDir := filepath.Join(hashDir, "chatSessions")
	WriteSourceFile(t, filepath.Join(hashDir, "workspace.json"),
		`{"folder":"file:///Users/alice/code/myproj"}`)
	for _, id := range ids {
		WriteSourceFile(t, filepath.Join(chatDir, id+".jsonl"),
			VSCodeCopilotJSONL(id, "hi"))
	}
}

// JSONObjectSeeds are objects, well formed and not, that forEachObjectMember
// must read as gjson does or decline.
var JSONObjectSeeds = []string{
	`{}`,
	` { } `,
	`{"content":"x"}`,
	`{"type":"tool_result","tool_use_id":"t","content":"a\"}\\","is_error":false}`,
	`{"a":{"content":"nested"},"content":[1,{"b":"]}"},"c"],"z":null}`,
	`{"a":1,"content":-1.5e+3,"content":"second"}`,
	`{ "a" : true , "content" : "spaced" }`,
	`{"cont\u0065nt":"escaped name"}`,
	`{"a":tru"content":1,"content":2}`,
	`{"a":truex,"content":1}`,
	`{"a":1 "content":2}`,
	`{"a":1,}`,
	`{"a":(1),"content":2}`,
	`{"a":[(],"content":2}`,
	`{"a":"unterminated`,
	`{"a":[1,2`,
	`{"a":NaN,"content":1}`,
	`{"a":,"content":1}`,
	`{"content":}`,
	`{"a":1}trailing`,
	`{}""000`,
	`{"":.}`,
	`{"a":01,"b":-0.5e-3,"c":1E+2,"d":-,"e":1.}`,
	`{"a":1}"content":2`,
	`{"a":1} `,
	`["content"]`,
	`"content"`,
	``,
}

const (
	LaunchedID    = "12345678-1234-1234-1234-123456789abc"
	LaunchedOther = "abcdefab-1234-1234-1234-123456789abc"
)

func CodexBannerFor(id string) string {
	return "OpenAI Codex v0.1.0\n--------\nworkdir: /tmp\nsession id: " + id + "\n--------\nuser\nhello\n"
}

const CorpusDir = "../testdata/data-version-corpus/"

func FirstRecordEnd(t *testing.T, path string) int64 {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	return int64(bytes.IndexByte(data, '\n') + 1)
}

var HarnessDeliveries = []string{
	`<hook_prompt hook_run_id="stop:abc">Keep working</hook_prompt>`,
	`[T3 Code: the agent in T3 thread "abc" sent this message, not the user.]` + "\nhello",
	`[T3 Code: the agent in T3 thread "abc" on linked environment "work" sent this message, not the user.]` + "\nhello",
	`[T3 Code: scheduled task "daily" sent this prompt, not the user typing in this chat.]` + "\nhello",
	`[T3 Code: this message came through T3 Code's tools, not from the user typing in this chat.]` + "\nhello",
	`Delegated task node:delegated-task:abc in child thread xyz [completed]: done`,
	`Delegated tasks node:delegated-task:abc need input`,
	`Update on pull request #1 (https://example.com/pull/1), which T3 Code is watching for you:` + "\nupdated",
	`Pull request #1 (https://example.com/pull/1) was merged into main, so T3 Code stopped watching it.`,
	`Pull request #2 (https://example.com/pull/2) was closed without merging, so T3 Code stopped watching it. If it is reopened, call watch_pull_request to watch it again.`,
	`T3 Code stopped watching pull request #3 (https://example.com/pull/3) because it failed to read it from the host 5 times in a row.`,
}

// HarnessTexts is one typed prompt followed by harness deliveries.
func HarnessTexts() []string {
	return []string{
		"A typed prompt",
		HarnessDeliveries[0],
		HarnessDeliveries[1],
		HarnessDeliveries[3],
		HarnessDeliveries[5],
		HarnessDeliveries[7],
	}
}
