package parser

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// JavaScript apps write half of a surrogate pair as an escape when they cut a
// text inside an emoji. One such text must not stop the import of its database.
func TestProvidersReadHalfASurrogatePair(t *testing.T) {
	t.Parallel()
	const marker, half, want = "HALF", `\ud83d`, "\ufffd"
	for _, tt := range []struct {
		name  string
		agent AgentType
		root  func(t *testing.T) string
	}{
		{"Cursor IDE", AgentCursorIDE, func(t *testing.T) string {
			t.Helper()
			raw := `{"bubbleId":"b1","type":1,"text":"cut ` + half + `","createdAt":"2026-06-21T07:27:29.606Z"}`
			return filepath.Dir(createCursorIDEDB(t, []cursorIDETestComposer{{
				id: "composer-1", name: "chat", createdAt: 1782026756842, updatedAt: 1782026791522,
				bubbles: []cursorIDETestBubble{{id: "b1", bubbleType: cursorIDEBubbleTypeUser, raw: []byte(raw)}},
			}}))
		}},
		{"Trae", AgentTrae, func(t *testing.T) string {
			t.Helper()
			root := t.TempDir()
			value := traeStoreValue(t, []any{map[string]any{
				"sessionId": "s1", "createdAt": 1715340600000, "updatedAt": 1715340900000,
				"messages": []any{map[string]any{"role": "user", "content": "cut " + marker, "turnIndex": 0}},
			}})
			writeTraeDB(t, filepath.Join(root, "globalStorage", traeStateDBName), strings.Replace(value, marker, half, 1), "unrelated")
			return root
		}},
		{"Windsurf", AgentWindsurf, func(t *testing.T) string {
			t.Helper()
			root, _ := windsurfProviderFixture(t, strings.Replace(
				windsurfVSCodeSessionJSON("s1", "cut "+marker, "answer"), marker, half, 1))
			return root
		}},
		{"Kiro", AgentKiro, func(t *testing.T) string {
			t.Helper()
			root := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(root, "s1.jsonl"),
				[]byte(`{"version":"v1","kind":"Prompt","data":{"content":[{"kind":"text","data":"cut `+half+`"}]}}`+"\n"), 0o600))
			require.NoError(t, os.WriteFile(filepath.Join(root, "s1.json"), []byte(`{"title":"cut `+half+`"}`), 0o600))
			return root
		}},
		{"Kiro current layout", AgentKiro, func(t *testing.T) string {
			t.Helper()
			root := t.TempDir()
			dir := filepath.Join(root, "project-a", "sess_0123456789abcdef")
			writeSourceFile(t, filepath.Join(dir, "messages.jsonl"), `{"payload":{"type":"user","content":"cut `+half+`"}}`+"\n")
			writeSourceFile(t, filepath.Join(dir, "session.json"), `{"title":"cut `+half+`"}`)
			return root
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			provider, ok := NewProvider(tt.agent, ProviderConfig{Roots: []string{tt.root(t)}, Machine: "m"})
			require.True(t, ok)
			sources, err := provider.Discover(t.Context())
			require.NoError(t, err)
			require.Len(t, sources, 1)
			outcome, err := provider.Parse(t.Context(), ParseRequest{Source: sources[0], Machine: "m"})
			require.NoError(t, err)
			require.Len(t, outcome.Results, 1)
			require.NotEmpty(t, outcome.Results[0].Result.Messages)
			assert.Equal(t, "cut "+want, outcome.Results[0].Result.Messages[0].Content)
		})
	}
}
