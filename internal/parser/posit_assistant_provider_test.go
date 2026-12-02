package parser

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Fixture directory names are short stand-ins for the UUIDs and workspace
// hashes Posit Assistant writes in production. Full-length IDs pushed the
// deepest testdata path past the Windows 260-character MAX_PATH limit when
// the repository is checked out under a deep CI workspace prefix.
const (
	positAssistantTestMainID = "11111111"
	positAssistantTestSubID  = "22222222"
)

func positAssistantTestRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs(
		filepath.Join("testdata", "posit-assistant", "workspaces"),
	)
	require.NoError(t, err)
	return root
}

func positAssistantTestConvPath(root string, elem ...string) string {
	return filepath.Join(append([]string{root}, elem...)...)
}

func TestPositAssistantExcludedWorkspaceAndCompanions(t *testing.T) {
	root := t.TempDir()
	workspace := filepath.Join(root, "a1b2c3d4")
	manifest := filepath.Join(workspace, "workspace.json")
	conversation := filepath.Join(workspace, positAssistantTestMainID, "conversation.json")
	writeSourceFile(t, manifest, `{"path":"/private/project"}`)
	writeSourceFile(t, conversation, `{}`)
	ctx := WithSourcePathExcluded(t.Context(), func(_ AgentType, _, path string) bool { return path == manifest })
	provider, ok := NewProvider(AgentPositAssistant, ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	sources, err := provider.Discover(ctx)
	require.NoError(t, err)
	require.Len(t, sources, 1)
	assert.NotEqual(t, "project", sources[0].ProjectHint)
	require.NotNil(t, sources[0].ContentPaths)
	paths, err := sources[0].ContentPaths(ctx)
	require.NoError(t, err)
	assert.Contains(t, paths, manifest)
	assert.Contains(t, paths, filepath.Join(filepath.Dir(conversation), "lm-messages.jsonl"))
	assert.Contains(t, paths, filepath.Join(filepath.Dir(conversation), "usage-events.jsonl"))
}

func TestPositAssistantProviderDiscoverAndWatch(t *testing.T) {
	root := positAssistantTestRoot(t)
	provider, ok := NewProvider(AgentPositAssistant, ProviderConfig{
		Roots: []string{root},
	})
	require.True(t, ok)

	plan, err := provider.WatchPlan(t.Context())
	require.NoError(t, err)
	require.Len(t, plan.Roots, 1)
	assert.Equal(t, root, plan.Roots[0].Path)
	assert.True(t, plan.Roots[0].Recursive)

	discovered, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, discovered, 3)

	byPath := make(map[string]SourceRef, len(discovered))
	for _, source := range discovered {
		byPath[source.DisplayPath] = source
	}
	mainPath := positAssistantTestConvPath(
		root, "a1b2c3d4", positAssistantTestMainID,
		"conversation.json",
	)
	subPath := positAssistantTestConvPath(
		root, "a1b2c3d4", positAssistantTestMainID,
		"subagents", positAssistantTestSubID, "conversation.json",
	)
	defaultPath := positAssistantTestConvPath(
		root, "default", "33333333",
		"conversation.json",
	)
	require.Contains(t, byPath, mainPath)
	require.Contains(t, byPath, subPath)
	require.Contains(t, byPath, defaultPath)
	assert.Equal(t, "sales-dashboard", byPath[mainPath].ProjectHint)
	assert.Equal(t, "sales-dashboard", byPath[subPath].ProjectHint)
	assert.Equal(t, "unknown", byPath[defaultPath].ProjectHint)
}

func TestPositAssistantProviderFindSource(t *testing.T) {
	root := positAssistantTestRoot(t)
	provider, ok := NewProvider(AgentPositAssistant, ProviderConfig{
		Roots: []string{root},
	})
	require.True(t, ok)

	tests := []struct {
		name     string
		req      FindSourceRequest
		wantPath string
		wantOK   bool
	}{
		{
			name: "main conversation by full session ID",
			req: FindSourceRequest{
				FullSessionID: "host~posit-assistant:" + positAssistantTestMainID,
			},
			wantPath: positAssistantTestConvPath(
				root, "a1b2c3d4", positAssistantTestMainID,
				"conversation.json",
			),
			wantOK: true,
		},
		{
			name: "nested subagent by raw session ID",
			req:  FindSourceRequest{RawSessionID: positAssistantTestSubID},
			wantPath: positAssistantTestConvPath(
				root, "a1b2c3d4", positAssistantTestMainID,
				"subagents", positAssistantTestSubID, "conversation.json",
			),
			wantOK: true,
		},
		{
			name:   "unknown session ID",
			req:    FindSourceRequest{RawSessionID: "99999999-9999-4999-8999-999999999999"},
			wantOK: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			source, ok, err := provider.FindSource(t.Context(), tt.req)
			require.NoError(t, err)
			require.Equal(t, tt.wantOK, ok)
			if tt.wantOK {
				assert.Equal(t, tt.wantPath, source.DisplayPath)
			}
		})
	}
}

func TestPositAssistantProviderClassifiesChangedPaths(t *testing.T) {
	root := positAssistantTestRoot(t)
	provider, ok := NewProvider(AgentPositAssistant, ProviderConfig{
		Roots: []string{root},
	})
	require.True(t, ok)

	mainConvPath := positAssistantTestConvPath(
		root, "a1b2c3d4", positAssistantTestMainID,
		"conversation.json",
	)
	mainConvDir := filepath.Dir(mainConvPath)

	tests := []struct {
		name      string
		path      string
		wantPaths []string
	}{
		{
			name:      "lm-messages append maps to its conversation",
			path:      filepath.Join(mainConvDir, "lm-messages.jsonl"),
			wantPaths: []string{mainConvPath},
		},
		{
			name:      "usage-events append maps to its conversation",
			path:      filepath.Join(mainConvDir, "usage-events.jsonl"),
			wantPaths: []string{mainConvPath},
		},
		{
			name:      "ui-messages write does not affect stored session data",
			path:      filepath.Join(mainConvDir, "ui-messages.jsonl"),
			wantPaths: nil,
		},
		{
			name: "workspace manifest re-emits all workspace conversations",
			path: filepath.Join(root, "a1b2c3d4", "workspace.json"),
			wantPaths: []string{
				mainConvPath,
				positAssistantTestConvPath(
					root, "a1b2c3d4", positAssistantTestMainID,
					"subagents", positAssistantTestSubID, "conversation.json",
				),
			},
		},
		{
			name:      "workspace index is not a session source",
			path:      filepath.Join(root, "a1b2c3d4", "index.json"),
			wantPaths: nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sources, err := provider.SourcesForChangedPath(
				t.Context(),
				ChangedPathRequest{Path: tt.path, EventKind: "write"},
			)
			require.NoError(t, err)
			paths := make([]string, 0, len(sources))
			for _, source := range sources {
				paths = append(paths, source.DisplayPath)
			}
			assert.ElementsMatch(t, tt.wantPaths, paths)
		})
	}
}

func TestPositAssistantProviderParseMainConversation(t *testing.T) {
	root := positAssistantTestRoot(t)
	provider, ok := NewProvider(AgentPositAssistant, ProviderConfig{
		Roots:   []string{root},
		Machine: "devbox",
	})
	require.True(t, ok)

	source, ok, err := provider.FindSource(t.Context(), FindSourceRequest{
		RawSessionID: positAssistantTestMainID,
	})
	require.NoError(t, err)
	require.True(t, ok)

	fingerprint, err := provider.Fingerprint(t.Context(), source)
	require.NoError(t, err)
	convInfo, err := os.Stat(source.DisplayPath)
	require.NoError(t, err)
	lmInfo, err := os.Stat(
		filepath.Join(filepath.Dir(source.DisplayPath), "lm-messages.jsonl"),
	)
	require.NoError(t, err)
	wsInfo, err := os.Stat(
		filepath.Join(root, "a1b2c3d4", "workspace.json"),
	)
	require.NoError(t, err)
	assert.Equal(t, source.DisplayPath, fingerprint.Key)
	assert.Equal(t, convInfo.Size()+lmInfo.Size()+wsInfo.Size(), fingerprint.Size)
	assert.NotEmpty(t, fingerprint.Hash)

	outcome, err := provider.Parse(t.Context(), ParseRequest{
		Source:      source,
		Fingerprint: fingerprint,
	})
	require.NoError(t, err)
	require.True(t, outcome.ResultSetComplete)
	require.Len(t, outcome.Results, 1)
	result := outcome.Results[0]
	assert.Equal(t, DataVersionCurrent, result.DataVersion)

	sess := result.Result.Session
	assert.Equal(t, "posit-assistant:"+positAssistantTestMainID, sess.ID)
	assert.Equal(t, AgentPositAssistant, sess.Agent)
	assert.Equal(t, "sales-dashboard", sess.Project)
	assert.Equal(t, "/home/dev/projects/sales-dashboard", sess.Cwd)
	assert.Equal(t, "feature/quarterly-report", sess.GitBranch)
	assert.Equal(t, "devbox", sess.Machine)
	assert.Equal(t, "Sales data loading", sess.SessionName)
	assert.Equal(t, "How do I load the sales data?", sess.FirstMessage)
	assert.Equal(t, 6, sess.MessageCount)
	assert.Equal(t, 2, sess.UserMessageCount)
	assert.Equal(t, time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC), sess.StartedAt)
	assert.Equal(t, time.Date(2025, 1, 1, 0, 0, 40, 0, time.UTC), sess.EndedAt)
	assert.Equal(t, 34+20+5, sess.TotalOutputTokens)
	assert.True(t, sess.HasTotalOutputTokens)
	assert.Equal(t, 12+100+100, sess.PeakContextTokens)
	assert.True(t, sess.HasPeakContextTokens)
	assert.Equal(t, fingerprint.Hash, sess.File.Hash)
	assert.Empty(t, sess.ParentSessionID)
	assert.Equal(t, 0, sess.MalformedLines)

	msgs := result.Result.Messages
	require.Len(t, msgs, 6)

	assert.Equal(t, RoleUser, msgs[0].Role)
	assert.Equal(t, "How do I load the sales data?", msgs[0].Content)
	assert.Equal(t, time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC), msgs[0].Timestamp)

	first := msgs[1]
	assert.Equal(t, RoleAssistant, first.Role)
	assert.Equal(t, "Let me look at the data folder.", first.Content,
		"MESSAGESUMMARY tag must be stripped from displayed text")
	assert.Equal(t, "The user wants to load data.", first.ThinkingText)
	assert.True(t, first.HasThinking)
	assert.True(t, first.HasToolUse)
	assert.Equal(t, "claude-sonnet-4-6", first.Model)
	assert.Equal(t, "positai", first.ProviderID)
	assert.Equal(t, 212, first.ContextTokens)
	assert.Equal(t, 34, first.OutputTokens)
	assert.JSONEq(t, `{
			"input_tokens": 12,
			"output_tokens": 34,
			"cache_creation_input_tokens": 100,
			"cache_read_input_tokens": 100
		}`,
		string(first.TokenUsage))
	require.Len(t, first.ToolCalls, 1)
	assert.Equal(t, "toolu_01", first.ToolCalls[0].ToolUseID)
	assert.Equal(t, "read", first.ToolCalls[0].ToolName)
	assert.Equal(t, "Read", first.ToolCalls[0].Category)
	assert.Equal(t, "data/sales.csv", first.ToolCalls[0].FilePath)
	assert.JSONEq(t, `{"file_path":"data/sales.csv"}`,
		first.ToolCalls[0].InputJSON)

	toolMsg := msgs[2]
	assert.Equal(t, RoleTool, toolMsg.Role)
	require.Len(t, toolMsg.ToolResults, 1)
	assert.Equal(t, "toolu_01", toolMsg.ToolResults[0].ToolUseID)
	assert.Equal(t, len("region,amount\nwest,100\n"),
		toolMsg.ToolResults[0].ContentLength)

	assert.Equal(t, RoleAssistant, msgs[3].Role)
	assert.Equal(t, `Use read.csv("data/sales.csv") to load it.`, msgs[3].Content)
	assert.Equal(t, RoleUser, msgs[4].Role)
	assert.Equal(t, "thanks", msgs[4].Content)
	assert.Equal(t, RoleAssistant, msgs[5].Role)
	assert.Equal(t, "You're welcome!", msgs[5].Content)

	for _, msg := range msgs {
		assert.NotEqual(t, "This branch was abandoned.", msg.Content,
			"inactive tree branches must not appear in the transcript")
	}
}

func TestPositAssistantProviderParseSubagentConversation(t *testing.T) {
	root := positAssistantTestRoot(t)
	provider, ok := NewProvider(AgentPositAssistant, ProviderConfig{
		Roots: []string{root},
	})
	require.True(t, ok)

	source, ok, err := provider.FindSource(t.Context(), FindSourceRequest{
		RawSessionID: positAssistantTestSubID,
	})
	require.NoError(t, err)
	require.True(t, ok)

	fingerprint, err := provider.Fingerprint(t.Context(), source)
	require.NoError(t, err)
	outcome, err := provider.Parse(t.Context(), ParseRequest{
		Source:      source,
		Fingerprint: fingerprint,
	})
	require.NoError(t, err)
	require.Len(t, outcome.Results, 1)

	sess := outcome.Results[0].Result.Session
	assert.Equal(t, "posit-assistant:"+positAssistantTestSubID, sess.ID)
	assert.Equal(t, "posit-assistant:"+positAssistantTestMainID, sess.ParentSessionID)
	assert.Equal(t, RelSubagent, sess.RelationshipType)
	assert.Equal(t, "sales-dashboard", sess.Project)
	assert.Equal(t, "Explore the data folder and report its layout", sess.FirstMessage)

	msgs := outcome.Results[0].Result.Messages
	require.Len(t, msgs, 2)
	assert.Equal(t, "claude-haiku-4-5", msgs[1].Model)
}

func TestPositAssistantProviderParseDefaultWorkspace(t *testing.T) {
	root := positAssistantTestRoot(t)
	provider, ok := NewProvider(AgentPositAssistant, ProviderConfig{
		Roots: []string{root},
	})
	require.True(t, ok)

	source, ok, err := provider.FindSource(t.Context(), FindSourceRequest{
		RawSessionID: "33333333",
	})
	require.NoError(t, err)
	require.True(t, ok)

	fingerprint, err := provider.Fingerprint(t.Context(), source)
	require.NoError(t, err)
	outcome, err := provider.Parse(t.Context(), ParseRequest{
		Source:      source,
		Fingerprint: fingerprint,
	})
	require.NoError(t, err)
	require.Len(t, outcome.Results, 1)

	sess := outcome.Results[0].Result.Session
	assert.Equal(t, "unknown", sess.Project)
	assert.Empty(t, sess.Cwd)
	assert.Empty(t, sess.SessionName)
	assert.Empty(t, sess.GitBranch,
		"conversations without recorded gitBranch metadata must parse cleanly")
	assert.Equal(t, "hello", sess.FirstMessage)
}

func TestPositAssistantProviderParseEdgeCases(t *testing.T) {
	convJSON := `{
		"schemaVersion": "3",
		"root": {"id": "44444444-4444-4444-8444-444444444444",
			"timestamp": 1735689600000, "metadata": {"kind": "main"}},
		"messages": [
			{"id": "n1", "parentId": "root", "isActive": true,
				"lmMessageIds": [0], "timestamp": 1735689600000},
			{"id": "n2", "parentId": "n1", "isActive": true,
				"lmMessageIds": [1, 99], "timestamp": 1735689601000}
		],
		"files": []
	}`

	tests := []struct {
		name          string
		conversation  string
		lmMessages    string
		wantSkip      bool
		wantMessages  int
		wantMalformed int
	}{
		{
			name:         "missing lm-messages transcript yields no session",
			conversation: convJSON,
			lmMessages:   "",
			wantSkip:     true,
		},
		{
			name:         "empty conversation file yields no session",
			conversation: "",
			lmMessages:   `{"id":0,"message":{"role":"user","content":"hi"}}` + "\n",
			wantSkip:     true,
		},
		{
			name:         "missing lm IDs and malformed lines are counted",
			conversation: convJSON,
			lmMessages: `{"id":0,"message":{"role":"user","content":"hi"}}` + "\n" +
				"not json\n" +
				`{"id":1,"message":{"role":"assistant","content":[{"type":"text","text":"hello"}]}}` + "\n",
			wantMessages:  2,
			wantMalformed: 2,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			convDir := filepath.Join(
				root, "ws1", "44444444-4444-4444-8444-444444444444",
			)
			writeSourceFile(t,
				filepath.Join(convDir, "conversation.json"), tt.conversation)
			if tt.lmMessages != "" {
				writeSourceFile(t,
					filepath.Join(convDir, "lm-messages.jsonl"), tt.lmMessages)
			}

			provider, ok := NewProvider(AgentPositAssistant, ProviderConfig{
				Roots: []string{root},
			})
			require.True(t, ok)
			discovered, err := provider.Discover(t.Context())
			require.NoError(t, err)
			require.Len(t, discovered, 1)

			outcome, err := provider.Parse(t.Context(), ParseRequest{
				Source: discovered[0],
			})
			require.NoError(t, err)
			if tt.wantSkip {
				assert.Empty(t, outcome.Results)
				assert.Equal(t, SkipNoSession, outcome.SkipReason)
				return
			}
			require.Len(t, outcome.Results, 1)
			result := outcome.Results[0].Result
			assert.Len(t, result.Messages, tt.wantMessages)
			assert.Equal(t, tt.wantMalformed, result.Session.MalformedLines)
		})
	}
}

func TestPositAssistantProviderParseSparseTokenUsage(t *testing.T) {
	root := t.TempDir()
	convDir := filepath.Join(root, "ws1", "88888888-8888-4888-8888-888888888888")
	writeSourceFile(t, filepath.Join(convDir, "conversation.json"), `{
		"schemaVersion": "3",
		"root": {"id": "88888888-8888-4888-8888-888888888888",
			"timestamp": 1735689600000, "metadata": {"kind": "main"}},
		"messages": [
			{"id": "n1", "parentId": "88888888-8888-4888-8888-888888888888",
				"isActive": true, "lmMessageIds": [0, 1, 2],
				"timestamp": 1735689600000}
		],
		"files": []
	}`)
	writeSourceFile(t, filepath.Join(convDir, "lm-messages.jsonl"),
		`{"id":0,"message":{"role":"user","content":"hi"}}`+"\n"+
			`{"id":1,"message":{"role":"assistant","content":[{"type":"text","text":"partial"}],"providerOptions":{"providerMetadata":{"positai":{"timestamp":1735689601000,"modelId":"claude-haiku-4-5","usage":{"outputTokens":17}}}}}}`+"\n"+
			`{"id":2,"message":{"role":"assistant","content":[{"type":"text","text":"empty"}],"providerOptions":{"providerMetadata":{"positai":{"timestamp":1735689602000,"modelId":"claude-haiku-4-5","usage":{}}}}}}`+"\n")

	provider, ok := NewProvider(AgentPositAssistant, ProviderConfig{
		Roots: []string{root},
	})
	require.True(t, ok)
	discovered, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, discovered, 1)

	outcome, err := provider.Parse(t.Context(), ParseRequest{
		Source: discovered[0],
	})
	require.NoError(t, err)
	require.Len(t, outcome.Results, 1)
	msgs := outcome.Results[0].Result.Messages
	require.Len(t, msgs, 3)

	partial := msgs[1]
	assert.Equal(t, 17, partial.OutputTokens)
	assert.True(t, partial.HasOutputTokens)
	assert.False(t, partial.HasContextTokens)
	assert.JSONEq(t, `{"output_tokens":17}`, string(partial.TokenUsage))

	empty := msgs[2]
	assert.Empty(t, empty.TokenUsage,
		"usage objects without recognized token fields must not mark coverage")
	assert.False(t, empty.HasOutputTokens)
	assert.False(t, empty.HasContextTokens)
}

func TestPositAssistantProviderNormalizesInferredCacheWrites(t *testing.T) {
	tests := []struct {
		name        string
		positai     string
		wantModel   string
		wantUsage   string
		wantContext int
		wantOutput  int
	}{
		{
			name:        "GLM inferred cache write",
			positai:     `"modelId":"glm-4.7","usage":{"inputTokens":0,"outputTokens":7,"cacheReadTokens":20,"cacheWriteTokens":80}`,
			wantModel:   "glm-4.7",
			wantUsage:   `{"input_tokens":80,"output_tokens":7,"cache_read_input_tokens":20}`,
			wantContext: 100,
			wantOutput:  7,
		},
		{
			name:        "provider-qualified Gemma inferred cache write",
			positai:     `"modelId":"google/gemma-3-27b-it","usage":{"inputTokens":5,"outputTokens":7,"cacheReadTokens":20,"cacheWriteTokens":80}`,
			wantModel:   "google/gemma-3-27b-it",
			wantUsage:   `{"input_tokens":85,"output_tokens":7,"cache_read_input_tokens":20}`,
			wantContext: 105,
			wantOutput:  7,
		},
		{
			name:        "provider-qualified Kimi inferred cache write",
			positai:     `"modelId":"moonshotai/kimi-k2.5","usage":{"inputTokens":0,"outputTokens":7,"cacheReadTokens":20,"cacheWriteTokens":80}`,
			wantModel:   "moonshotai/kimi-k2.5",
			wantUsage:   `{"input_tokens":80,"output_tokens":7,"cache_read_input_tokens":20}`,
			wantContext: 100,
			wantOutput:  7,
		},
		{
			name:        "Claude real cache write",
			positai:     `"modelId":"claude-sonnet-4-6","usage":{"inputTokens":5,"outputTokens":7,"cacheReadTokens":20,"cacheWriteTokens":80}`,
			wantModel:   "claude-sonnet-4-6",
			wantUsage:   `{"input_tokens":5,"output_tokens":7,"cache_read_input_tokens":20,"cache_creation_input_tokens":80}`,
			wantContext: 105,
			wantOutput:  7,
		},
		{
			name:        "missing model preserves producer buckets",
			positai:     `"usage":{"inputTokens":5,"outputTokens":7,"cacheReadTokens":20,"cacheWriteTokens":80}`,
			wantUsage:   `{"input_tokens":5,"output_tokens":7,"cache_read_input_tokens":20,"cache_creation_input_tokens":80}`,
			wantContext: 105,
			wantOutput:  7,
		},
		{
			name:        "unrecognized model preserves producer buckets",
			positai:     `"modelId":"custom-auto-model","usage":{"inputTokens":5,"outputTokens":7,"cacheReadTokens":20,"cacheWriteTokens":80}`,
			wantModel:   "custom-auto-model",
			wantUsage:   `{"input_tokens":5,"output_tokens":7,"cache_read_input_tokens":20,"cache_creation_input_tokens":80}`,
			wantContext: 105,
			wantOutput:  7,
		},
		{
			name:        "fully cached zero-valued prompt split",
			positai:     `"modelId":"glm-4.7","usage":{"inputTokens":0,"outputTokens":0,"cacheReadTokens":100,"cacheWriteTokens":0}`,
			wantModel:   "glm-4.7",
			wantUsage:   `{"input_tokens":0,"output_tokens":0,"cache_read_input_tokens":100}`,
			wantContext: 100,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			convDir := filepath.Join(root, "ws1", "99999999-9999-4999-8999-999999999999")
			writeSourceFile(t, filepath.Join(convDir, "conversation.json"), `{
				"schemaVersion":"3",
				"root":{"id":"99999999-9999-4999-8999-999999999999","timestamp":1735689600000,"metadata":{"kind":"main"}},
				"messages":[{"id":"n1","parentId":"99999999-9999-4999-8999-999999999999","isActive":true,"lmMessageIds":[0,1],"timestamp":1735689600000}]
			}`)
			writeSourceFile(t, filepath.Join(convDir, "lm-messages.jsonl"),
				`{"id":0,"message":{"role":"user","content":"hi"}}`+"\n"+
					`{"id":1,"message":{"role":"assistant","content":[{"type":"text","text":"done"}],"providerOptions":{"providerMetadata":{"positai":{`+tt.positai+`}}}}}`+"\n")

			provider, ok := NewProvider(AgentPositAssistant, ProviderConfig{
				Roots: []string{root},
			})
			require.True(t, ok)
			discovered, err := provider.Discover(t.Context())
			require.NoError(t, err)
			require.Len(t, discovered, 1)
			outcome, err := provider.Parse(t.Context(), ParseRequest{
				Source: discovered[0],
			})
			require.NoError(t, err)
			require.Len(t, outcome.Results, 1)
			messages := outcome.Results[0].Result.Messages
			require.Len(t, messages, 2)
			assistant := messages[1]

			assert.Equal(t, tt.wantModel, assistant.Model)
			assert.JSONEq(t, tt.wantUsage, string(assistant.TokenUsage))
			assert.Equal(t, tt.wantContext, assistant.ContextTokens)
			assert.True(t, assistant.HasContextTokens)
			assert.Equal(t, tt.wantOutput, assistant.OutputTokens)
			assert.True(t, assistant.HasOutputTokens)
		})
	}
}

func TestPositAssistantProviderClassifiesDeletedPaths(t *testing.T) {
	root := t.TempDir()
	convDir := filepath.Join(root, "ws1", "55555555-5555-4555-8555-555555555555")
	convPath := filepath.Join(convDir, "conversation.json")
	lmPath := filepath.Join(convDir, "lm-messages.jsonl")
	writeSourceFile(t, convPath, `{"schemaVersion":"3","root":{},"messages":[]}`)
	writeSourceFile(t, lmPath,
		`{"id":0,"message":{"role":"user","content":"hi"}}`+"\n")

	provider, ok := NewProvider(AgentPositAssistant, ProviderConfig{
		Roots: []string{root},
	})
	require.True(t, ok)

	// A removed transcript must map back to the surviving conversation
	// source so the session reparses without the deleted messages.
	require.NoError(t, os.Remove(lmPath))
	sources, err := provider.SourcesForChangedPath(
		t.Context(),
		ChangedPathRequest{Path: lmPath, EventKind: "remove"},
	)
	require.NoError(t, err)
	require.Len(t, sources, 1)
	assert.Equal(t, convPath, sources[0].DisplayPath)

	// A fully deleted conversation still classifies structurally; the engine
	// owns the decision to keep the stored session archived.
	require.NoError(t, os.RemoveAll(convDir))
	sources, err = provider.SourcesForChangedPath(
		t.Context(),
		ChangedPathRequest{Path: convPath, EventKind: "remove"},
	)
	require.NoError(t, err)
	require.Len(t, sources, 1)
	assert.Equal(t, convPath, sources[0].DisplayPath)
}

func TestPositAssistantProviderFingerprintTracksTranscriptAppends(t *testing.T) {
	root := t.TempDir()
	convDir := filepath.Join(root, "ws1", "66666666-6666-4666-8666-666666666666")
	convPath := filepath.Join(convDir, "conversation.json")
	lmPath := filepath.Join(convDir, "lm-messages.jsonl")
	writeSourceFile(t, convPath, `{"schemaVersion":"3","root":{},"messages":[]}`)
	writeSourceFile(t, lmPath,
		`{"id":0,"message":{"role":"user","content":"hi"}}`+"\n")

	provider, ok := NewProvider(AgentPositAssistant, ProviderConfig{
		Roots: []string{root},
	})
	require.True(t, ok)
	discovered, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, discovered, 1)

	before, err := provider.Fingerprint(t.Context(), discovered[0])
	require.NoError(t, err)

	f, err := os.OpenFile(lmPath, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err)
	_, err = f.WriteString(
		`{"id":1,"message":{"role":"assistant","content":[{"type":"text","text":"hello"}]}}` + "\n",
	)
	require.NoError(t, err)
	require.NoError(t, f.Close())

	after, err := provider.Fingerprint(t.Context(), discovered[0])
	require.NoError(t, err)
	assert.NotEqual(t, before.Hash, after.Hash,
		"appending to lm-messages.jsonl must change the composite fingerprint")
	assert.Greater(t, after.Size, before.Size)
}

func TestPositAssistantProviderFingerprintTracksWorkspaceManifest(t *testing.T) {
	root := t.TempDir()
	wsPath := filepath.Join(root, "ws1", "workspace.json")
	convDir := filepath.Join(root, "ws1", "77777777-7777-4777-8777-777777777777")
	writeSourceFile(t, filepath.Join(convDir, "conversation.json"),
		`{"schemaVersion":"3","root":{},"messages":[]}`)
	writeSourceFile(t, filepath.Join(convDir, "lm-messages.jsonl"),
		`{"id":0,"message":{"role":"user","content":"hi"}}`+"\n")

	provider, ok := NewProvider(AgentPositAssistant, ProviderConfig{
		Roots: []string{root},
	})
	require.True(t, ok)
	discovered, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, discovered, 1)

	// Creating the manifest after the fact must invalidate freshness so the
	// session picks up its project and cwd instead of staying "unknown".
	before, err := provider.Fingerprint(t.Context(), discovered[0])
	require.NoError(t, err)
	writeSourceFile(t, wsPath, `{"path":"/home/dev/projects/created-later"}`)
	created, err := provider.Fingerprint(t.Context(), discovered[0])
	require.NoError(t, err)
	assert.NotEqual(t, before.Hash, created.Hash,
		"creating workspace.json must change the composite fingerprint")

	writeSourceFile(t, wsPath, `{"path":"/home/dev/projects/renamed-app"}`)
	edited, err := provider.Fingerprint(t.Context(), discovered[0])
	require.NoError(t, err)
	assert.NotEqual(t, created.Hash, edited.Hash,
		"editing workspace.json must change the composite fingerprint")
}

func TestPositAssistantProviderParseUsageEventsSidecar(t *testing.T) {
	root := t.TempDir()
	convDir := filepath.Join(root, "ws1", "99999999-9999-4999-8999-999999999999")
	writeSourceFile(t, filepath.Join(convDir, "conversation.json"), `{
		"schemaVersion": "3",
		"root": {"id": "99999999-9999-4999-8999-999999999999",
			"timestamp": 1735689600000, "metadata": {"kind": "main"}},
		"messages": [
			{"id": "n1", "parentId": "root", "isActive": true,
				"lmMessageIds": [0, 1], "timestamp": 1735689600000}
		],
		"files": []
	}`)
	writeSourceFile(t, filepath.Join(convDir, "lm-messages.jsonl"),
		`{"id":0,"message":{"role":"user","content":"hi"}}`+"\n"+
			`{"id":1,"message":{"role":"assistant","content":[{"type":"text","text":"hello"}],"providerOptions":{"providerMetadata":{"positai":{"timestamp":1735689601000,"modelId":"claude-sonnet-4-5","usage":{"inputTokens":10,"outputTokens":5,"cacheReadTokens":0,"cacheWriteTokens":100}}}}}}`+"\n")
	writeSourceFile(t, filepath.Join(convDir, "usage-events.jsonl"),
		`{"type":"usage","kind":"keepalive","timestamp":1735689900000,"anchorMessageId":"n1","providerId":"anthropic","modelId":"claude-sonnet-4-5","inputTokens":3,"outputTokens":2,"totalTokens":24655,"cacheReadTokens":24600,"cacheWriteTokens":50,"cacheWrite5mTokens":50}`+"\n"+
			`{"type":"usage","kind":"classifier","timestamp":1735689910000,"anchorMessageId":"missing-node","providerId":"positai","modelId":"claude-haiku-4-5","inputTokens":400,"outputTokens":10,"totalTokens":410,"cacheReadTokens":0,"cacheWriteTokens":0}`+"\n"+
			`{"type":"usage","kind":"keepalive","timestamp":1735689920000,"anchorMessageId":"n1","providerId":"positai","modelId":"zai-org/GLM-4.7","inputTokens":0,"outputTokens":1,"totalTokens":901,"cacheReadTokens":600,"cacheWriteTokens":300}`+"\n"+
			`{"type":"usage","kind":"classifier","timestamp":0,"anchorMessageId":"n1","providerId":"anthropic","modelId":"claude-haiku-4-5","inputTokens":7,"outputTokens":1,"totalTokens":8,"cacheReadTokens":0,"cacheWriteTokens":0}`+"\n"+
			"not json\n")

	provider, ok := NewProvider(AgentPositAssistant, ProviderConfig{
		Roots: []string{root},
	})
	require.True(t, ok)
	assert.Equal(t, CapabilitySupported,
		provider.Capabilities().Content.AggregateUsageEvents)

	discovered, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, discovered, 1)

	outcome, err := provider.Parse(t.Context(), ParseRequest{
		Source: discovered[0],
	})
	require.NoError(t, err)
	require.Len(t, outcome.Results, 1)
	result := outcome.Results[0].Result

	events := result.UsageEvents
	require.Len(t, events, 4)

	keepalive := events[0]
	assert.Equal(t, "posit-assistant:99999999-9999-4999-8999-999999999999",
		keepalive.SessionID)
	assert.Equal(t, "posit-assistant-keepalive", keepalive.Source)
	assert.Equal(t, "claude-sonnet-4-5", keepalive.Model)
	assert.Equal(t, "anthropic", keepalive.ProviderID)
	assert.Equal(t, 3, keepalive.InputTokens)
	assert.Equal(t, 2, keepalive.OutputTokens)
	assert.Equal(t, 50, keepalive.CacheCreationInputTokens)
	assert.Equal(t, 24600, keepalive.CacheReadInputTokens)
	require.NotNil(t, keepalive.MessageOrdinal)
	assert.Equal(t, 0, *keepalive.MessageOrdinal,
		"anchorMessageId must map to the anchor node's first message ordinal")
	assert.Equal(t, "2025-01-01T00:05:00Z", keepalive.OccurredAt)
	assert.Nil(t, keepalive.Cost, "cost is catalog-priced downstream")

	classifier := events[1]
	assert.Equal(t, "posit-assistant-classifier", classifier.Source)
	assert.Equal(t, "claude-haiku-4-5", classifier.Model)
	assert.Equal(t, "positai", classifier.ProviderID)
	assert.Nil(t, classifier.MessageOrdinal,
		"unknown anchor nodes must not fabricate an ordinal")

	glm := events[2]
	assert.Equal(t, 300, glm.InputTokens,
		"auto-cache families fold the cache-write remainder into input")
	assert.Zero(t, glm.CacheCreationInputTokens)
	assert.Equal(t, 600, glm.CacheReadInputTokens)
	assert.Equal(t, "positai", glm.ProviderID)

	assert.Equal(t, "2025-01-01T00:00:01Z", events[3].OccurredAt,
		"missing event timestamps fall back to the session end")

	seen := make(map[string]struct{}, len(events))
	for _, event := range events {
		require.NotEmpty(t, event.DedupKey)
		_, dup := seen[event.DedupKey]
		require.False(t, dup, "dedup keys must be unique per sidecar line")
		seen[event.DedupKey] = struct{}{}
	}

	sess := result.Session
	assert.Equal(t, 1, sess.MalformedLines,
		"unparseable sidecar lines must be counted")
	assert.Equal(t, 5, sess.TotalOutputTokens,
		"sidecar events are supplementary; session totals stay message-derived")
	assert.Equal(t, 110, sess.PeakContextTokens)
}

func TestPositAssistantProviderPreservesUsageOnlySession(t *testing.T) {
	root := t.TempDir()
	conversationID := "88888888-8888-4888-8888-888888888888"
	convDir := filepath.Join(root, "ws1", conversationID)
	writeSourceFile(t, filepath.Join(convDir, "conversation.json"), `{
		"schemaVersion": "3",
		"root": {
			"id": "88888888-8888-4888-8888-888888888888",
			"timestamp": 1735689600000,
			"metadata": {"kind": "main"}
		},
		"messages": []
	}`)
	writeSourceFile(t, filepath.Join(convDir, "usage-events.jsonl"),
		`{"type":"usage","kind":"classifier","timestamp":1735689900000,"providerId":"positai","modelId":"claude-haiku-4-5","inputTokens":400,"outputTokens":10,"totalTokens":410,"cacheReadTokens":0,"cacheWriteTokens":0}`+"\n")

	provider, ok := NewProvider(AgentPositAssistant, ProviderConfig{
		Roots: []string{root},
	})
	require.True(t, ok)
	discovered, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, discovered, 1)

	outcome, err := provider.Parse(t.Context(), ParseRequest{
		Source: discovered[0],
	})
	require.NoError(t, err)
	require.Len(t, outcome.Results, 1)
	result := outcome.Results[0].Result

	assert.Equal(t, positAssistantIDPrefix+conversationID, result.Session.ID)
	assert.Zero(t, result.Session.MessageCount)
	assert.Empty(t, result.Messages)
	require.Len(t, result.UsageEvents, 1)
	assert.Equal(t, "posit-assistant-classifier", result.UsageEvents[0].Source)
	assert.Equal(t, "claude-haiku-4-5", result.UsageEvents[0].Model)
	assert.Equal(t, 400, result.UsageEvents[0].InputTokens)
	assert.Equal(t, 10, result.UsageEvents[0].OutputTokens)
	assert.Equal(t, "2025-01-01T00:05:00Z", result.UsageEvents[0].OccurredAt)
	assert.Equal(t, "2025-01-01T00:05:00Z",
		result.Session.EndedAt.Format(time.RFC3339Nano))
}

func TestPositAssistantProviderFingerprintTracksUsageEventsSidecar(t *testing.T) {
	root := t.TempDir()
	convDir := filepath.Join(root, "ws1", "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa")
	uePath := filepath.Join(convDir, "usage-events.jsonl")
	writeSourceFile(t, filepath.Join(convDir, "conversation.json"),
		`{"schemaVersion":"3","root":{},"messages":[]}`)
	writeSourceFile(t, filepath.Join(convDir, "lm-messages.jsonl"),
		`{"id":0,"message":{"role":"user","content":"hi"}}`+"\n")

	provider, ok := NewProvider(AgentPositAssistant, ProviderConfig{
		Roots: []string{root},
	})
	require.True(t, ok)
	discovered, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, discovered, 1)

	// Creating the sidecar after the fact must invalidate freshness: idle
	// sessions receive keepalive appends without any transcript change.
	before, err := provider.Fingerprint(t.Context(), discovered[0])
	require.NoError(t, err)
	writeSourceFile(t, uePath,
		`{"type":"usage","kind":"keepalive","timestamp":1735689900000,"anchorMessageId":"n1","providerId":"anthropic","modelId":"claude-sonnet-4-5","inputTokens":3,"outputTokens":2,"totalTokens":5,"cacheReadTokens":0,"cacheWriteTokens":0}`+"\n")
	created, err := provider.Fingerprint(t.Context(), discovered[0])
	require.NoError(t, err)
	assert.NotEqual(t, before.Hash, created.Hash,
		"creating usage-events.jsonl must change the composite fingerprint")
	assert.Greater(t, created.Size, before.Size)

	f, err := os.OpenFile(uePath, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err)
	_, err = f.WriteString(
		`{"type":"usage","kind":"keepalive","timestamp":1735689960000,"anchorMessageId":"n1","providerId":"anthropic","modelId":"claude-sonnet-4-5","inputTokens":3,"outputTokens":2,"totalTokens":5,"cacheReadTokens":0,"cacheWriteTokens":0}` + "\n",
	)
	require.NoError(t, err)
	require.NoError(t, f.Close())

	appended, err := provider.Fingerprint(t.Context(), discovered[0])
	require.NoError(t, err)
	assert.NotEqual(t, created.Hash, appended.Hash,
		"appending to usage-events.jsonl must change the composite fingerprint")
	assert.Greater(t, appended.Size, created.Size)

	// The engine's incremental-sync cutoff reads MTimeNS, so the sidecar's
	// mtime must drive the composite even when no other file changes —
	// otherwise fallback polling would never resync a sidecar-only append.
	future := time.Now().Add(2 * time.Hour)
	require.NoError(t, os.Chtimes(uePath, future, future))
	touched, err := provider.Fingerprint(t.Context(), discovered[0])
	require.NoError(t, err)
	assert.Equal(t, future.UnixNano(), touched.MTimeNS,
		"sidecar mtime must drive the composite fingerprint MTimeNS")
}

func TestPositAssistantProviderReasoningEffort(t *testing.T) {
	const convID = "99999999-9999-4999-8999-999999999999"
	assistant := func(id int, extra string) string {
		return fmt.Sprintf(
			`{"id":%d,"message":{"role":"assistant","content":[{"type":"text","text":"a%d"}],"providerOptions":{"providerMetadata":{"positai":{"timestamp":%d,"modelId":"claude-sonnet-4-6"%s}}}}}`,
			id, id, 1735689600000+int64(id)*1000, extra,
		) + "\n"
	}
	user := `{"id":0,"message":{"role":"user","content":"hi","providerOptions":{"providerMetadata":{"positai":{"timestamp":1735689600000,"thinkingEffort":"high"}}}}}` + "\n"

	tests := []struct {
		name string
		lm   string
		want []string // effort of each assistant message, in order
	}{
		{
			name: "inline value",
			lm:   user + assistant(1, `,"thinkingEffort":"medium"`),
			want: []string{"medium"},
		},
		{
			name: "stored verbatim without normalization",
			lm: user +
				assistant(1, `,"thinkingEffort":"off"`) +
				assistant(2, `,"thinkingEffort":"xhigh"`) +
				assistant(3, `,"thinkingEffort":"adaptive"`),
			want: []string{"off", "xhigh", "adaptive"},
		},
		{
			name: "mid-session change",
			lm: user +
				assistant(1, `,"thinkingEffort":"low"`) +
				assistant(2, `,"thinkingEffort":"max"`) +
				assistant(3, `,"thinkingEffort":"low"`),
			want: []string{"low", "max", "low"},
		},
		{
			name: "absent field stays empty",
			lm:   user + assistant(1, ""),
			want: []string{""},
		},
		{
			name: "no carry over from earlier message",
			lm: user +
				assistant(1, `,"thinkingEffort":"high"`) +
				assistant(2, ""),
			want: []string{"high", ""},
		},
		{
			name: "non-string value ignored",
			lm: user +
				assistant(1, `,"thinkingEffort":null`) +
				assistant(2, `,"thinkingEffort":3`),
			want: []string{"", ""},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			convDir := filepath.Join(root, "ws1", convID)
			writeSourceFile(t, filepath.Join(convDir, "conversation.json"),
				fmt.Sprintf(`{
				"schemaVersion": "3",
				"root": {"id": %q, "timestamp": 1735689600000,
					"metadata": {"kind": "main"}},
				"messages": [
					{"id": "n1", "parentId": %q, "isActive": true,
						"lmMessageIds": [0,1,2,3], "timestamp": 1735689600000}
				],
				"files": []
			}`, convID, convID))
			writeSourceFile(t, filepath.Join(convDir, "lm-messages.jsonl"), tt.lm)

			provider, ok := NewProvider(AgentPositAssistant, ProviderConfig{
				Roots: []string{root},
			})
			require.True(t, ok)
			discovered, err := provider.Discover(t.Context())
			require.NoError(t, err)
			require.Len(t, discovered, 1)
			outcome, err := provider.Parse(t.Context(), ParseRequest{
				Source: discovered[0],
			})
			require.NoError(t, err)
			require.Len(t, outcome.Results, 1)

			var got []string
			for _, m := range outcome.Results[0].Result.Messages {
				if m.Role == RoleAssistant {
					got = append(got, m.ReasoningEffort)
					continue
				}
				assert.Empty(t, m.ReasoningEffort,
					"only assistant messages carry effort")
			}
			assert.Equal(t, tt.want, got)
		})
	}
}
