package alma

import (
	"encoding/json/v2"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/sourceset"
	"go.kenn.io/agentsview/internal/parsertest"
	"go.kenn.io/agentsview/internal/parsertest/almafixture"
)

func newProvider(t *testing.T, root string) parser.Provider {
	t.Helper()
	provider, ok := parsertest.NewProvider(NewProviderFactory, parser.AgentAlma,
		parser.ProviderConfig{Roots: []string{root}, Machine: "devbox"})
	require.True(t, ok)
	return provider
}

func parseAll(t *testing.T, root string) map[string]parser.ParseResult {
	t.Helper()
	provider := newProvider(t, root)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)
	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: sources[0], Machine: "devbox"})
	require.NoError(t, err)
	require.True(t, outcome.ResultSetComplete)
	results := make(map[string]parser.ParseResult)
	for _, result := range outcome.Results {
		results[result.Result.Session.ID] = result.Result
	}
	return results
}

func at(clock string) time.Time {
	parsed, err := time.Parse(time.RFC3339, "2026-11-12T"+clock+"Z")
	if err != nil {
		panic(err)
	}
	return parsed
}

func user(id, clock, text string) almafixture.Message {
	return almafixture.Message{
		ID: id, ThreadID: "th", Role: "user", Timestamp: "2026-11-12T" + clock + "Z",
		Parts: []map[string]any{almafixture.Text(text)},
	}
}

func assistant(id, clock string, parts ...map[string]any) almafixture.Message {
	return almafixture.Message{
		ID: id, ThreadID: "th", Role: "assistant", Timestamp: "2026-11-12T" + clock + "Z",
		Parts: parts,
	}
}

func contents(messages []parser.ParsedMessage) []string {
	var out []string
	for _, m := range messages {
		out = append(out, m.Content)
	}
	return out
}

func TestParseThreadWithSubagent(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	db := almafixture.Open(t, root)
	db.AddTaskThread(t, "th")

	results := parseAll(t, root)
	require.Len(t, results, 2)

	thread := results["alma:th"]
	assert.Equal(t, parser.AgentAlma, thread.Session.Agent)
	assert.Equal(t, "devbox", thread.Session.Machine)
	assert.Equal(t, "Review the parser", thread.Session.SessionName)
	assert.Equal(t, "Review the parser", thread.Session.FirstMessage)
	assert.Equal(t, "/home/alice/dev/demo", thread.Session.Cwd)
	assert.Equal(t, "feat/review", thread.Session.GitBranch)
	assert.Equal(t, "demo", thread.Session.Project)
	assert.Equal(t, 1, thread.Session.UserMessageCount)
	assert.Equal(t, at("05:30:00"), thread.Session.StartedAt)
	assert.Equal(t, at("05:30:01"), thread.Session.EndedAt)

	require.Len(t, thread.Messages, 2)
	reply := thread.Messages[1]
	assert.Equal(t, "The parser is fine.", reply.Content)
	assert.Equal(t, "A subagent can do this.", reply.ThinkingText)
	assert.Equal(t, "high", reply.ReasoningEffort)
	assert.Equal(t, "claude-sonnet-4-5", reply.Model, "the user's provider entry ID is not part of the model")
	require.Len(t, reply.ToolCalls, 1)
	call := reply.ToolCalls[0]
	assert.Equal(t, "Task", call.Category)
	assert.Equal(t, "alma:th:subagent:task-th", call.SubagentSessionID)
	require.Len(t, call.ResultEvents, 1)
	assert.Equal(t, "completed", call.ResultEvents[0].Status)
	assert.Equal(t, time.UnixMilli(1794461403500).UTC(), call.ResultEvents[0].Timestamp)

	var usage map[string]int
	require.NoError(t, json.Unmarshal(reply.TokenUsage, &usage))
	assert.Equal(t, map[string]int{
		"input_tokens": 600, "output_tokens": 200, "reasoning_tokens": 50,
		"cache_read_input_tokens": 300, "cache_creation_input_tokens": 100,
	}, usage)
	assert.Equal(t, 700, reply.ContextTokens, "context is the last model call's input, not the turn's sum")

	assert.Equal(t, []parser.ParsedUsageEvent{{
		SessionID: "alma:th", Source: "aux_usage", Model: "gpt-5-mini",
		InputTokens: 400, OutputTokens: 40, CacheReadInputTokens: 100,
		OccurredAt: "2026-11-12T05:30:04.000Z", DedupKey: "aux:aux-th",
	}}, thread.Session.UsageEvents)

	child := results["alma:th:subagent:task-th"]
	assert.Equal(t, "alma:th", child.Session.ParentSessionID)
	assert.Equal(t, parser.RelSubagent, child.Session.RelationshipType)
	assert.Equal(t, "Review parser", child.Session.SessionName)
	assert.Equal(t, []string{"Read parser.go and report bugs", "No bugs found."}, contents(child.Messages))
	assert.Equal(t, "gpt-5-mini", child.Messages[1].Model)
	assert.Equal(t, "low", child.Messages[1].ReasoningEffort)
	assert.Empty(t, child.Session.UsageEvents, "the thread already counts the subagent's usage")
}

func TestResumedAndNestedSubagents(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	db := almafixture.Open(t, root)
	task := func(callID, prompt string) map[string]any {
		return map[string]any{
			"type": "tool-Task", "toolCallId": callID, "state": "output-available",
			"input":  map[string]any{"description": "Run " + callID, "prompt": prompt},
			"output": map[string]any{"status": "completed"},
		}
	}
	run := func(id, clock, taskID, callID string, parts ...map[string]any) almafixture.Message {
		m := assistant(id, clock, parts...)
		m.ParentToolCall = callID
		m.Metadata = map[string]any{"subagentTaskId": taskID}
		return m
	}
	db.AddThread(t, almafixture.Thread{ID: "th", Title: "Runs", ActivePath: []string{"m1", "m2"}})
	db.AddMessage(t, assistant("m1", "05:30:00", task("c1", "start")))
	db.AddMessage(t, run("s1", "05:30:01", "outer", "c1", almafixture.Text("started"), task("c3", "dig")))
	db.AddMessage(t, run("s3", "05:30:02", "inner", "c3", almafixture.Text("dug")))
	db.AddMessage(t, assistant("m2", "05:31:00", task("c2", "continue")))
	db.AddMessage(t, run("s2", "05:31:01", "outer", "c2", almafixture.Text("finished")))

	results := parseAll(t, root)
	outer := results["alma:th:subagent:outer"]
	assert.Equal(t, []string{"start", "started", "continue", "finished"}, contents(outer.Messages))
	assert.Equal(t, "alma:th", outer.Session.ParentSessionID)
	assert.Equal(t, "alma:th:subagent:inner", outer.Messages[1].ToolCalls[0].SubagentSessionID)
	inner := results["alma:th:subagent:inner"]
	assert.Equal(t, "alma:th:subagent:outer", inner.Session.ParentSessionID)
}

func TestActivePathSelectsBranch(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		path []string
		want []string
	}{
		{"path order", []string{"m1", "m3"}, []string{"ask", "second answer"}},
		{"path entry without a message", []string{"m1", "gone", "m3"}, []string{"ask", "second answer"}},
		{"no path yet", nil, []string{"ask", "first answer", "second answer"}},
		{"path without any message", []string{"gone"}, []string{"ask", "first answer", "second answer"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			db := almafixture.Open(t, root)
			db.AddThread(t, almafixture.Thread{ID: "th", Title: "Retry", ActivePath: tc.path})
			db.AddMessage(t, user("m1", "05:30:00", "ask"))
			db.AddMessage(t, assistant("m2", "05:30:01", almafixture.Text("first answer")))
			db.AddMessage(t, assistant("m3", "05:30:02", almafixture.Text("second answer")))
			db.AddUsage(t, "th", "m2", almafixture.Usage{Model: "p1:m", Input: 10, Output: 5, Timestamp: almafixture.Updated})
			db.AddUsage(t, "th", "m3", almafixture.Usage{Model: "p1:m", Input: 10, Output: 7, Timestamp: almafixture.Updated})

			result := parseAll(t, root)["alma:th"]
			var visible []string
			for _, m := range result.Messages {
				if !m.IsSystem {
					visible = append(visible, m.Content)
				}
			}
			assert.Equal(t, tc.want, visible)
			assert.Equal(t, 12, result.Session.TotalOutputTokens, "a replaced answer still cost tokens")
		})
	}
}

func TestMessagesTheUserDidNotWrite(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	db := almafixture.Open(t, root)
	db.AddThread(t, almafixture.Thread{ID: "th", Title: "Long chat"})
	compacted := assistant("m1", "05:30:00", almafixture.Text("Context compacted: 12 messages"))
	compacted.Metadata = map[string]any{"isCompactionIndicator": true, "compactionSummary": "We fixed login."}
	db.AddMessage(t, compacted)
	truncated := assistant("m2", "05:30:01", almafixture.Text("Context truncated: 4 messages"))
	truncated.Metadata = map[string]any{"isCompactionIndicator": true, "compactionSummary": ""}
	db.AddMessage(t, truncated)
	marked := user("m3", "05:30:02", "resume")
	marked.Metadata = map[string]any{"source": "recovery", "isRecoveryInjected": true}
	db.AddMessage(t, marked)
	db.AddMessage(t, user("m4", "05:30:03", "[System: The app was restarted mid-task. Continue.]"))
	db.AddMessage(t, user("m5", "05:30:04", "Now fix logout"))

	result := parseAll(t, root)["alma:th"]
	require.Len(t, result.Messages, 5)
	assert.True(t, result.Messages[0].IsCompactBoundary)
	assert.Equal(t, "We fixed login.", result.Messages[0].Content)
	assert.True(t, result.Messages[1].IsCompactBoundary)
	assert.Equal(t, "Context truncated: 4 messages", result.Messages[1].Content)
	assert.True(t, result.Messages[2].IsSystem)
	assert.True(t, result.Messages[3].IsSystem)
	assert.Equal(t, 1, result.Session.UserMessageCount)
	assert.Equal(t, "Now fix logout", result.Session.FirstMessage)
}

func TestToolParts(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                      string
		part                      map[string]any
		tool, category            string
		wantStatus, wantResultTxt string
	}{
		{
			name: "text output",
			part: map[string]any{"type": "tool-Read", "state": "output-available", "output": "package main"},
			tool: "Read", category: "Read", wantStatus: "completed", wantResultTxt: "package main",
		},
		{
			name: "failed call",
			part: map[string]any{"type": "tool-Edit", "state": "output-error", "errorText": "permission denied"},
			tool: "Edit", category: "Edit", wantStatus: "errored", wantResultTxt: "permission denied",
		},
		{
			name: "running call",
			part: map[string]any{"type": "tool-Bash", "state": "input-available", "input": map[string]any{"command": "ls"}},
			tool: "Bash", category: "Bash",
		},
		{
			name: "ACP title",
			part: map[string]any{"type": "dynamic-tool", "toolName": "Read main.go", "state": "input-available"},
			tool: "Read", category: "Read",
		},
		{
			name: "ACP shell command as title",
			part: map[string]any{
				"type": "tool-git status", "toolName": "git status", "state": "input-available",
				"input": map[string]any{"command": "git status"},
			},
			tool: "Bash", category: "Bash",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			db := almafixture.Open(t, root)
			db.AddThread(t, almafixture.Thread{ID: "th", Title: "Tools"})
			tc.part["toolCallId"] = "c1"
			db.AddMessage(t, assistant("m1", "05:30:00", tc.part))

			result := parseAll(t, root)["alma:th"]
			require.Len(t, result.Messages, 1)
			require.Len(t, result.Messages[0].ToolCalls, 1)
			call := result.Messages[0].ToolCalls[0]
			assert.Equal(t, tc.tool, call.ToolName)
			assert.Equal(t, tc.category, call.Category)
			if tc.wantStatus == "" {
				assert.Empty(t, call.ResultEvents)
				return
			}
			require.Len(t, call.ResultEvents, 1)
			assert.Equal(t, tc.wantStatus, call.ResultEvents[0].Status)
			assert.Equal(t, tc.wantResultTxt, call.ResultEvents[0].Content)
		})
	}
}

func TestAttachmentsStayVisible(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	db := almafixture.Open(t, root)
	db.AddThread(t, almafixture.Thread{ID: "th", Title: "Files"})
	m := user("m1", "05:30:00", "What is wrong here?")
	m.Parts = append([]map[string]any{
		{"type": "file", "mediaType": "image/png", "url": "/api/gallery/cache/a.png"},
		{"type": "file", "mediaType": "application/pdf", "filename": "report.pdf", "url": "/f/1"},
	}, m.Parts...)
	db.AddMessage(t, m)

	assert.Equal(t, []string{"[image unavailable]\n[Attached file: report.pdf]\nWhat is wrong here?"},
		contents(parseAll(t, root)["alma:th"].Messages))
}

func TestIncognitoAndEmptyThreadsAreNotSessions(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	db := almafixture.Open(t, root)
	db.AddThread(t, almafixture.Thread{ID: "empty", Title: "Empty"})
	db.AddThread(t, almafixture.Thread{ID: "th", Title: "Secret", Incognito: true})
	db.AddMessage(t, user("m1", "05:30:00", "do not archive"))
	db.AddTaskThread(t, "kept")

	results := parseAll(t, root)
	assert.Len(t, results, 2)
	assert.Contains(t, results, "alma:kept")

	_, found, err := newProvider(t, root).FindSource(t.Context(), parser.FindSourceRequest{RawSessionID: "th"})
	require.NoError(t, err)
	assert.False(t, found, "an incognito thread cannot be looked up either")
}

// TestChangeDetection pins which members each kind of write marks as changed,
// both for the cheap tokens of a database event and for the full fingerprint.
func TestChangeDetection(t *testing.T) {
	t.Parallel()
	const child = "th:subagent:task-th"
	for _, tc := range []struct {
		name            string
		change          string
		tokens, content []string
	}{
		{
			name:   "streamed reply",
			change: `UPDATE chat_messages SET message = replace(message, 'fine', 'fine so far') WHERE id = 'th--reply'`,
			tokens: []string{"th"}, content: []string{"th"},
		},
		{
			name: "streamed subagent",
			change: `UPDATE chat_messages SET message = replace(message, 'found', 'found yet')
				WHERE parent_tool_call_id IS NOT NULL`,
			tokens: []string{child}, content: []string{child},
		},
		{
			name: "same-size edit with a new update time",
			change: `UPDATE chat_messages SET message = replace(message, 'fine', 'good'),
				updated_at = '2026-11-12T05:50:00.000Z' WHERE id = 'th--reply'`,
			tokens: []string{"th"}, content: []string{"th"},
		},
		{
			name:    "same-size edit without one",
			change:  `UPDATE chat_messages SET message = replace(message, 'fine', 'good') WHERE id = 'th--reply'`,
			content: []string{"th"},
		},
		{
			name:   "usage saved after the reply",
			change: `UPDATE usage_records SET output_tokens = 201`,
			tokens: []string{"th"}, content: []string{"th"},
		},
		{
			name:   "rename",
			change: `UPDATE chat_threads SET title = 'Renamed' WHERE id = 'th'`,
			tokens: []string{"th"}, content: []string{"th"},
		},
		{
			name:   "another thread",
			change: `UPDATE chat_threads SET title = 'Renamed' WHERE id = 'other'`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			db := almafixture.Open(t, root)
			db.AddTaskThread(t, "th")
			db.AddTaskThread(t, "other")
			snapshot := func() (tokens, content map[string]string) {
				tokens, content = map[string]string{}, map[string]string{}
				members, err := membersOf(t.Context(), db.Path, "th")
				require.NoError(t, err)
				for _, m := range members {
					tokens[m.id()] = m.Token
				}
				for id, result := range parseAll(t, root) {
					hash := result.Session.File.Hash
					token, ok := storedToken(hash)
					require.True(t, ok)
					if id := id[len("alma:"):]; tokens[id] != "" {
						assert.Equal(t, tokens[id], token, "a stored hash carries the listed token")
						content[id] = hash[len(hash)-64:]
					}
				}
				return tokens, content
			}
			changed := func(before, after map[string]string) []string {
				var ids []string
				for _, id := range []string{"th", child} {
					if before[id] != after[id] {
						ids = append(ids, id)
					}
				}
				return ids
			}
			tokensBefore, contentBefore := snapshot()
			db.Run(t, tc.change)
			tokensAfter, contentAfter := snapshot()
			assert.Equal(t, tc.tokens, changed(tokensBefore, tokensAfter))
			assert.Equal(t, tc.content, changed(contentBefore, contentAfter))
		})
	}
}

func TestMemberSourceRoundTrip(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	db := almafixture.Open(t, root)
	db.AddTaskThread(t, "th")
	provider := newProvider(t, root)

	for id, whole := range parseAll(t, root) {
		source, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{FullSessionID: "devbox~" + id})
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, whole.Session.File.Path, source.DisplayPath)
		assert.False(t, IsContainerSource(source))

		fingerprint, err := provider.Fingerprint(t.Context(), source)
		require.NoError(t, err)
		assert.Equal(t, whole.Session.File.Hash, fingerprint.Hash)
		assert.Equal(t, whole.Session.File.Mtime, fingerprint.MTimeNS)

		outcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: source, Machine: "devbox"})
		require.NoError(t, err)
		require.Len(t, outcome.Results, 1)
		assert.Equal(t, whole, outcome.Results[0].Result)
	}
}

func TestUnsupportedSchemaKeepsArchive(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	db := almafixture.Open(t, root)
	db.AddTaskThread(t, "th")
	db.Run(t, `DROP TABLE aux_usage_records`)

	provider := newProvider(t, root)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)
	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: sources[0]})
	require.NoError(t, err)
	assert.Equal(t, parser.SkipUnsupportedSource, outcome.SkipReason)
	assert.False(t, outcome.ForceReplace)
	assert.True(t, memberPresent(t.Context(), sourceset.MultiSessionSource{
		Container: filepath.Join(root, DBName), MemberID: "th",
	}),
		"a database that cannot be read retires nothing")
}
