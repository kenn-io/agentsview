package parser

import (
	"context"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/codexcloud/mirror"
)

func TestAntigravityWorkspacePathRecordedURI(t *testing.T) {
	for _, tc := range []struct{ uri, want string }{
		{"file:///work/proj%20", "/work/proj "},
		{"file:///work/a%5Cb", `/work/a\b`},
		{"file:///C:/work/proj/", `C:\work\proj`},
		{"file://server/share/dir", `\\server\share\dir`},
	} {
		t.Run(tc.uri, func(t *testing.T) { assert.Equal(t, tc.want, antigravityWorkspacePath(tc.uri)) })
	}
}

func TestJunieRecordedWorkspacePath(t *testing.T) {
	for _, tc := range []struct{ recorded, want string }{
		{"/work/proj ", "/work/proj "},
		{"/work/a/../b/", "/work/a/../b/"},
		{" /work/proj", ""},
		{"   ", ""},
	} {
		t.Run(tc.recorded, func(t *testing.T) {
			state := junieParserState{sessionNameFound: true}
			session, _, err := state.session(context.Background(), "", "machine", "session", 0, 0, junieSessionSummary{projectDir: tc.recorded}, true)
			require.NoError(t, err)
			require.NotNil(t, session)
			assert.Equal(t, tc.want, session.Cwd)
		})
	}
}

func TestRecordedWorkspacePaths(t *testing.T) {
	for _, tc := range []struct{ name, recorded, want string }{
		{"trailing", "/work/proj ", "/work/proj "},
		{"leading", " /work/proj", " /work/proj"},
		{"blank", "   ", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "trailing" {
				t.Run("antigravity cli", func(t *testing.T) {
					root := t.TempDir()
					writeAntigravityCLIProviderFixture(t, root, summaryTestCLIID)
					require.NoError(t, os.Remove(filepath.Join(root, "history.jsonl")))
					cache, err := json.Marshal(map[string]string{tc.recorded: summaryTestCLIID})
					require.NoError(t, err)
					cachePath := filepath.Join(root, "cache", "last_conversations.json")
					require.NoError(t, os.MkdirAll(filepath.Dir(cachePath), 0755))
					require.NoError(t, os.WriteFile(cachePath, cache, 0600))
					provider, ok := NewProvider(AgentAntigravityCLI, ProviderConfig{Roots: []string{root}, Machine: "machine"})
					require.True(t, ok)
					sources, err := provider.Discover(t.Context())
					require.NoError(t, err)
					source := antigravitySourceAt(t, sources, filepath.Join(root, "conversations", summaryTestCLIID+".db"))
					source.CwdResolution = SourceCwdResolution{}
					source.ProjectHint = ""
					outcome, err := provider.Parse(t.Context(), ParseRequest{Source: source})
					require.NoError(t, err)
					require.Len(t, outcome.Results, 1)
					assert.Equal(t, tc.want, outcome.Results[0].Result.Session.Cwd)
				})
			}
			t.Run("shelley", func(t *testing.T) {
				_, dbPath, database := newShelleyTestDB(t)
				seedShelleyMainConversation(t, database)
				_, err := database.ExecContext(t.Context(), "UPDATE conversations SET cwd = ? WHERE conversation_id = ?", tc.recorded, "cMAIN1")
				require.NoError(t, err)
				result, err := parseShelleyConversationDirectForTest(t, dbPath, "cMAIN1", "machine", nil)
				require.NoError(t, err)
				require.NotNil(t, result)
				assert.Equal(t, tc.want, result.Session.Cwd)
			})
			t.Run("grok", func(t *testing.T) {
				path := grokSummaryPath(t.TempDir(), "workspace", "019f5000-0000-7000-8000-000000000000")
				data, err := json.Marshal(map[string]any{"cwd": tc.recorded})
				require.NoError(t, err)
				writeGrokFixtureFile(t, path, string(data))
				result, err := ParseGrokSummary(t.Context(), path, "", "machine")
				require.NoError(t, err)
				assert.Equal(t, tc.want, result.Session.Cwd)
			})
			t.Run("codex cloud", func(t *testing.T) {
				listing, err := json.Marshal(map[string]any{"id": "thread-a", "cwd": tc.recorded})
				require.NoError(t, err)
				result := parseCodexCloud(t, writeCodexCloudMirror(t, "thread-a", ccRecord(mirror.KindThread, string(listing))))
				assert.Equal(t, tc.want, result.Session.Cwd)
			})
			t.Run("devin", func(t *testing.T) {
				workspace, err := json.Marshal([]map[string]string{{"root_path": tc.recorded}})
				require.NoError(t, err)
				transcript, err := json.Marshal(map[string]any{"working_directory": tc.recorded, "steps": []map[string]string{{"step_id": "a", "source": "user", "message": "hello"}}})
				require.NoError(t, err)
				dbPath, _ := newDevinSessionFixture(t, devinSessionRow{ID: "session", WorkspaceJSON: string(workspace)}, string(transcript))
				sess, _, err := parseDevinSession(t.Context(), dbPath, "session", "local")
				require.NoError(t, err)
				require.NotNil(t, sess)
				assert.Equal(t, tc.want, sess.Cwd)
			})
			t.Run("zencoder", func(t *testing.T) {
				header := `{"id":"abc","chatId":"chat","createdAt":"2024-01-01T00:00:00Z"}`
				system, err := json.Marshal(map[string]any{"role": "system", "content": "Working directory: " + tc.recorded + "\nOS: linux"})
				require.NoError(t, err)
				sess, _, err := runZencoderParserTest(t, header+"\n"+string(system)+"\n"+`{"role":"user","content":[{"type":"text","text":"hello"}]}`)
				require.NoError(t, err)
				require.NotNil(t, sess)
				assert.Equal(t, tc.want, sess.Cwd)
			})
			t.Run("openclaude", func(t *testing.T) {
				line := buildMetadataLine(map[string]any{"type": "user", "timestamp": tsEarly, "uuid": "u1", "cwd": tc.recorded, "message": map[string]any{"role": "user", "content": "hello"}})
				path := createTestFile(t, "session.jsonl", line+"\n")
				sess, _, err := parseOpenClaudeSession(t.Context(), path, "project", "machine")
				require.NoError(t, err)
				require.NotNil(t, sess)
				assert.Equal(t, tc.want, sess.Cwd)
			})
			t.Run("reasonix", func(t *testing.T) {
				path := writeReasonixJSONL(t, `{"role":"user","content":"hello"}`)
				writeReasonixMetadata(t, path, reasonixMetadata{WorkspaceRoot: tc.recorded})
				sess, _, _, err := parseReasonixSession(t.Context(), path, "machine")
				require.NoError(t, err)
				require.NotNil(t, sess)
				assert.Equal(t, tc.want, sess.Cwd)
			})
			t.Run("codebuddy", func(t *testing.T) {
				index := writeCodeBuddyFixture(t, t.TempDir(), "workspace", "session")
				msg := filepath.Join(filepath.Dir(index), "messages", "u1.json")
				raw, err := json.Marshal(map[string]any{"role": "user", "message": map[string]any{"content": []map[string]string{{"type": "text", "text": "Workspace Folder: " + tc.recorded + "\n<user_query>hello</user_query>"}}}})
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(msg, raw, 0600))
				sess, _, err := parseCodeBuddySession(t.Context(), index, "workspace", "machine")
				require.NoError(t, err)
				require.NotNil(t, sess)
				assert.Equal(t, tc.want, sess.Cwd)
			})
		})
	}
}
