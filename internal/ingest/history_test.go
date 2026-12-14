package ingest_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/ingest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/timeutil"
)

func TestReconcileProviderHistoryPreservesEmptyRooArchive(t *testing.T) {
	prior := &ingest.PriorSession{
		Session: db.Session{ID: "roocode:task-1", Agent: string(parser.AgentRooCode)},
		Messages: []db.Message{{
			SessionID: "roocode:task-1", Ordinal: 0, Role: "user",
			Content: "keep this", ContentLength: len("keep this"),
		}},
	}
	candidate := ingest.Candidate{
		Session: db.Session{ID: "roocode:task-1", Agent: string(parser.AgentRooCode)},
		Parsed: parser.ParseResult{Session: parser.ParsedSession{
			ID: "task-1", Agent: parser.AgentRooCode,
		}},
	}

	result, err := ingest.ReconcileProviderHistory(
		t.Context(), candidate, prior, ingest.ContentOptions{},
	)
	require.NoError(t, err)
	assert.Equal(t, ingest.HistoryPreserve, result.Action)
	assert.True(t, result.PriorContributed)
	require.Len(t, result.Candidate.Messages, 1)
	assert.Equal(t, "keep this", result.Candidate.Messages[0].Content)
}

func TestReconcileProviderHistoryHermesGroupKey(t *testing.T) {
	tests := []struct {
		name          string
		keepStored    bool
		noPrior       bool
		fresh, stored string
		want          string
	}{
		{name: "pruned ancestry", keepStored: true, stored: "job-a", want: "job-a"},
		{name: "no preservation intent", stored: "job-a"},
		{name: "resolved job", fresh: "job-b", stored: "job-a", want: "job-b"},
		{name: "first seen after prune", keepStored: true, noPrior: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			candidate := ingest.Candidate{
				Session: db.Session{ID: "hermes:middle", Agent: "hermes", Project: "ops", GroupKey: tt.fresh},
				Parsed: parser.ParseResult{Session: parser.ParsedSession{
					Agent: parser.AgentHermes, KeepStoredGroupKey: tt.keepStored,
				}},
			}
			prior := &ingest.PriorSession{Session: db.Session{GroupKey: tt.stored}}
			if tt.noPrior {
				prior = nil
			}
			result, err := ingest.ReconcileProviderHistory(t.Context(), candidate, prior, ingest.ContentOptions{})
			require.NoError(t, err)
			assert.Equal(t, tt.want, result.Candidate.Session.GroupKey)
			assert.Equal(t, "ops", result.Candidate.Session.Project)
			assert.Equal(t, ingest.HistoryReplace, result.Action)
			assert.Equal(t, tt.keepStored && !tt.noPrior, result.PriorContributed)
		})
	}
}

func TestReconcileProviderHistoryOpenCodeFingerprintAndContent(t *testing.T) {
	const storedFingerprint = `opencode-storage:v1:{"messages":[{"id":"message-1","time":1,"hash":"old"}]}`
	const currentFingerprint = `opencode-storage:v1:{"messages":[{"id":"message-1","time":1,"hash":"new"}]}`
	storedPath := "/synthetic/storage/session/session-1.json"
	prior := &ingest.PriorSession{
		Session: db.Session{
			ID: "opencode:session-1", Agent: string(parser.AgentOpenCode),
			FilePath: &storedPath, FileHash: new(storedFingerprint),
		},
		Messages: []db.Message{{
			Ordinal: 0, Role: "assistant", SourceUUID: "message-1",
			Content: "complete answer", ContentLength: len("complete answer"),
		}},
	}

	t.Run("missing fingerprint and weaker content preserves", func(t *testing.T) {
		candidate := openCodeHistoryCandidate("", "short")
		result, err := ingest.ReconcileProviderHistory(
			t.Context(), candidate, prior, ingest.ContentOptions{},
		)
		require.NoError(t, err)
		assert.Equal(t, ingest.HistoryPreserve, result.Action)
		assert.True(t, result.PriorContributed)
		assert.Equal(t, "complete answer", result.Candidate.Messages[0].Content)
	})

	t.Run("changed fingerprint with complete rewrite replaces", func(t *testing.T) {
		candidate := openCodeHistoryCandidate(currentFingerprint, "a longer rewritten answer")
		result, err := ingest.ReconcileProviderHistory(
			t.Context(), candidate, prior, ingest.ContentOptions{},
		)
		require.NoError(t, err)
		assert.Equal(t, ingest.HistoryReplace, result.Action)
		assert.False(t, result.PriorContributed)
		assert.Equal(t, "a longer rewritten answer", result.Candidate.Messages[0].Content)
	})
}

func TestReconcileProviderHistoryOpenCodeUsageOnlyComparesUsage(t *testing.T) {
	storedPath := "/synthetic/storage/session/session-1.json"
	prior := &ingest.PriorSession{
		Session: db.Session{
			ID: "opencode:session-1", Agent: string(parser.AgentOpenCode),
			FilePath: &storedPath,
		},
		Messages: []db.Message{{
			Ordinal: 0, Role: "assistant", SourceUUID: "message-1",
			Model:      "model-a",
			TokenUsage: []byte(`{"input_tokens":300,"output_tokens":200}`),
		}},
	}
	candidate := openCodeHistoryCandidate("", "content is projected away")
	candidate.Messages[0].Model = "model-a"
	candidate.Messages[0].TokenUsage = []byte(
		`{"input_tokens":300,"output_tokens":199}`,
	)

	result, err := ingest.ReconcileProviderHistory(
		t.Context(), candidate, prior, ingest.ContentOptions{
			ArchiveContent: config.ArchiveContentUsage,
		},
	)
	require.NoError(t, err)
	assert.Equal(t, ingest.HistoryPreserve, result.Action)
	assert.True(t, result.PriorContributed)
	assert.JSONEq(t, `{"input_tokens":300,"output_tokens":200}`,
		string(result.Candidate.Messages[0].TokenUsage))
}

func TestReconcileProviderHistoryMergesVisualStudioCopilotArchive(t *testing.T) {
	archivedFirst := "Archived prompt"
	archivedName := "Archived title"
	archivedStart := "2026-09-11T09:00:00Z"
	archivedEnd := "2026-09-11T09:30:00Z"
	prior := &ingest.PriorSession{
		Session: db.Session{
			ID: "copilot:conversation-1", Agent: string(parser.AgentVSCopilot),
			FirstMessage: &archivedFirst, SessionName: &archivedName,
			StartedAt: &archivedStart, EndedAt: &archivedEnd,
		},
		Messages: []db.Message{
			{
				SessionID: "copilot:conversation-1", Ordinal: 0, Role: "user",
				Content: archivedFirst, ContentLength: len(archivedFirst),
				Timestamp: archivedStart,
			},
			{
				SessionID: "copilot:conversation-1", Ordinal: 1, Role: "assistant",
				Content: "running", ContentLength: len("running"),
				Timestamp: "2026-09-11T09:10:00Z",
				ToolCalls: []db.ToolCall{{
					ToolUseID: "call-1", ToolName: "run_command_in_terminal",
				}},
			},
		},
	}
	candidate := ingest.Candidate{
		Session: db.Session{
			ID: "copilot:conversation-1", Agent: string(parser.AgentVSCopilot),
			StartedAt: new("2026-09-11T09:10:00Z"),
			EndedAt:   new("2026-09-11T09:20:00Z"),
		},
		Messages: []db.Message{
			{
				SessionID: "copilot:conversation-1", Ordinal: 0, Role: "assistant",
				Content: "running", ContentLength: len("running"),
				Timestamp: "2026-09-11T09:10:00Z", OutputTokens: 10,
				HasOutputTokens: true,
				ToolCalls: []db.ToolCall{{
					ToolUseID: "call-1", ToolName: "run_command_in_terminal",
					ResultEvents: []db.ToolResultEvent{{
						ToolUseID: "call-1", Status: "completed",
						Content: "passed", ContentLength: len("passed"),
					}},
				}},
			},
			{
				SessionID: "copilot:conversation-1", Ordinal: 1, Role: "assistant",
				Content: "new answer", ContentLength: len("new answer"),
				Timestamp: "2026-09-11T09:20:00Z", OutputTokens: 5,
				HasOutputTokens: true,
			},
		},
		Parsed: parser.ParseResult{Session: parser.ParsedSession{
			ID: "conversation-1", Agent: parser.AgentVSCopilot,
		}},
	}

	result, err := ingest.ReconcileProviderHistory(
		t.Context(), candidate, prior, ingest.ContentOptions{},
	)
	require.NoError(t, err)
	assert.Equal(t, ingest.HistoryMerge, result.Action)
	assert.True(t, result.PriorContributed)
	require.Len(t, result.Candidate.Messages, 3)
	assert.Equal(t, archivedFirst, result.Candidate.Messages[0].Content)
	require.Len(t, result.Candidate.Messages[1].ToolCalls, 1)
	require.Len(t, result.Candidate.Messages[1].ToolCalls[0].ResultEvents, 1)
	assert.Equal(t, "passed",
		result.Candidate.Messages[1].ToolCalls[0].ResultEvents[0].Content)
	assert.Equal(t, "new answer", result.Candidate.Messages[2].Content)
	assert.Equal(t, &archivedFirst, result.Candidate.Session.FirstMessage)
	assert.Equal(t, &archivedName, result.Candidate.Session.SessionName)
	assert.Equal(t, &archivedStart, result.Candidate.Session.StartedAt)
	assert.Equal(t, &archivedEnd, result.Candidate.Session.EndedAt)
	assert.Equal(t, 3, result.Candidate.Session.MessageCount)
	assert.Equal(t, 1, result.Candidate.Session.UserMessageCount)
	assert.Equal(t, 15, result.Candidate.Session.TotalOutputTokens)
	assert.True(t, result.Candidate.Session.HasTotalOutputTokens)
}

func TestProviderHistorySourceClassifiers(t *testing.T) {
	tests := []struct {
		name          string
		agent         parser.AgentType
		path          string
		claude        bool
		storage       bool
		sqliteVirtual bool
	}{
		{
			name: "claude transcript", agent: parser.AgentClaude,
			path: "/synthetic/project/session-1.jsonl", claude: true,
		},
		{
			name: "icodemate cli transcript", agent: parser.AgentIcodemate,
			path: "/synthetic/project/session-1.jsonl", claude: true,
		},
		{
			name: "icodemate storage json", agent: parser.AgentIcodemate,
			path: "/synthetic/storage/session/session-1.json", storage: true,
		},
		{
			name: "opencode sqlite member", agent: parser.AgentOpenCode,
			path: "/synthetic/opencode.db#session-1", sqliteVirtual: true,
		},
		{
			name: "kilo sqlite member", agent: parser.AgentKilo,
			path: "/synthetic/kilo.db#session-1", sqliteVirtual: true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			assert.Equal(t, test.claude,
				ingest.IsClaudeFormatTranscript(test.agent, test.path))
			assert.Equal(t, test.storage,
				ingest.IsOpenCodeFormatStoragePath(test.agent, test.path))
			assert.Equal(t, test.sqliteVirtual,
				ingest.IsOpenCodeFormatSQLiteVirtualPath(test.agent, test.path))
		})
	}
}

func TestReconcileProviderHistoryClaudeRestoresSingleOccurrence(t *testing.T) {
	ts := time.Date(2026, 9, 11, 9, 0, 0, 0, time.UTC)
	tsStr := timeutil.Format(ts)
	otherTsStr := timeutil.Format(time.Date(2026, 9, 11, 10, 0, 0, 0, time.UTC))
	placeholder := "Full output saved to: /x/tool-results/a.txt"
	// Captured under a "keep" policy before this session's archive was
	// written under the live "drop" policy some cases below use.
	withImage := `[{"type":"input_image","image_url":"data:image/png;base64,aGVsbG8="}]`

	tests := []struct {
		name                 string
		priorTimestamp       string
		priorContent         string
		priorContentLength   int
		options              ingest.ContentOptions
		wantAction           ingest.HistoryAction
		wantPriorContributed bool
		check                func(t *testing.T, call db.ToolCall)
	}{
		{
			name: "plain restore", priorTimestamp: tsStr,
			priorContent: "full archived output", priorContentLength: len("full archived output"),
			wantAction: ingest.HistoryMerge, wantPriorContributed: true,
			check: func(t *testing.T, call db.ToolCall) {
				t.Helper()
				require.Len(t, call.ResultEvents, 1)
				assert.Equal(t, "full archived output", call.ResultEvents[0].Content)
				assert.Equal(t, len("full archived output"), call.ResultEvents[0].ContentLength)
				assert.Equal(t, "full archived output", call.ResultContent)
				assert.Equal(t, len("full archived output"), call.ResultContentLength)
			},
		},
		{
			// Accepted limit: when the archive held only a length
			// (ArchiveContentUsage/ArchiveContentTranscripts, or a blocked
			// category), restoration leaves the reparsed event alone rather
			// than reproducing "blank content, kept length" — that shape
			// already means something else (a deduped summary) to every
			// reader, so there's no way to restore just a length without
			// colliding with it. The placeholder stands and its length is
			// not recovered.
			name: "length only for blocked category: nothing to restore", priorTimestamp: tsStr,
			priorContent: "", priorContentLength: 500,
			options: ingest.ContentOptions{
				BlockedResultCategories: map[string]bool{"bash": true},
				ArchiveContent:          config.ArchiveContentUsage,
			},
			wantAction: ingest.HistoryReplace,
			check: func(t *testing.T, call db.ToolCall) {
				t.Helper()
				assert.Equal(t, placeholder, call.ResultEvents[0].Content)
			},
		},
		{
			name: "no unique match leaves it alone", priorTimestamp: otherTsStr,
			priorContent:       "archived under a different timestamp",
			priorContentLength: len("archived under a different timestamp"),
			wantAction:         ingest.HistoryReplace,
			check: func(t *testing.T, call db.ToolCall) {
				t.Helper()
				assert.Equal(t, placeholder, call.ResultEvents[0].Content)
			},
		},
		{
			name: "image policy reapplied after restore", priorTimestamp: tsStr,
			priorContent: withImage, priorContentLength: len(withImage),
			options:    ingest.ContentOptions{ToolResultImages: config.ToolResultImagesDrop},
			wantAction: ingest.HistoryMerge, wantPriorContributed: true,
			check: func(t *testing.T, call db.ToolCall) {
				t.Helper()
				assert.NotContains(t, call.ResultEvents[0].Content, "input_image")
				assert.NotContains(t, call.ResultEvents[0].Content, "aGVsbG8")
				assert.NotContains(t, call.ResultContent, "input_image")
				assert.NotContains(t, call.ResultContent, "aGVsbG8")
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			prior := &ingest.PriorSession{
				Messages: []db.Message{{
					Ordinal: 0, Role: "user", Timestamp: tc.priorTimestamp,
					ToolCalls: []db.ToolCall{{
						ToolUseID: "toolu_1", Category: "bash",
						ResultEvents: []db.ToolResultEvent{{
							ToolUseID: "toolu_1", Source: "tool_result", Timestamp: tc.priorTimestamp,
							Content: tc.priorContent, ContentLength: tc.priorContentLength,
						}},
					}},
				}},
			}
			candidate := ingest.Candidate{
				Session: db.Session{ID: "claude:session-1", Agent: string(parser.AgentClaude)},
				Messages: []db.Message{{
					Ordinal: 0, Role: "user", Timestamp: tsStr,
					ToolCalls: []db.ToolCall{{
						ToolUseID: "toolu_1", Category: "bash",
						ResultEvents: []db.ToolResultEvent{{
							ToolUseID: "toolu_1", Source: "tool_result", Timestamp: tsStr,
							Content: placeholder, ContentLength: len(placeholder),
						}},
					}},
				}},
				Parsed: parser.ParseResult{
					Session: parser.ParsedSession{
						ID: "session-1", Agent: parser.AgentClaude,
						File: parser.FileInfo{Path: "/synthetic/project/session-1.jsonl"},
					},
					Messages: []parser.ParsedMessage{{
						Ordinal: 0, Timestamp: ts,
						ToolResults: []parser.ParsedToolResult{{
							ToolUseID: "toolu_1", Source: "tool_result",
							PersistedOutputUnresolved: true,
						}},
					}},
				},
			}

			result, err := ingest.ReconcileProviderHistory(
				t.Context(), candidate, prior, tc.options,
			)
			require.NoError(t, err)
			assert.Equal(t, tc.wantAction, result.Action)
			assert.Equal(t, tc.wantPriorContributed, result.PriorContributed)
			tc.check(t, result.Candidate.Messages[0].ToolCalls[0])
		})
	}
}

func TestReconcileProviderHistoryClaudeRestoresOnlyFlaggedOccurrence(t *testing.T) {
	t1 := time.Date(2026, 9, 11, 9, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 9, 11, 9, 5, 0, 0, time.UTC)
	t1Str, t2Str := timeutil.Format(t1), timeutil.Format(t2)
	placeholder := "Full output saved to: /x/tool-results/a.txt"

	prior := &ingest.PriorSession{
		Messages: []db.Message{
			{
				Ordinal: 0, Role: "user", Timestamp: t1Str,
				ToolCalls: []db.ToolCall{{
					ToolUseID: "toolu_1", Category: "bash",
					ResultEvents: []db.ToolResultEvent{{
						ToolUseID: "toolu_1", Source: "tool_result", Timestamp: t1Str,
						Content: "archived first occurrence", ContentLength: len("archived first occurrence"),
					}},
				}},
			},
			{
				// A real archived counterpart at t2 with stale content. The
				// candidate's own t2 occurrence is unflagged (already
				// resolved with a correction), so this must never surface:
				// restoring it would silently undo a correction the current
				// parse already made.
				Ordinal: 1, Role: "user", Timestamp: t2Str,
				ToolCalls: []db.ToolCall{{
					ToolUseID: "toolu_1", Category: "bash",
					ResultEvents: []db.ToolResultEvent{{
						ToolUseID: "toolu_1", Source: "tool_result", Timestamp: t2Str,
						Content:       "stale archived second occurrence",
						ContentLength: len("stale archived second occurrence"),
					}},
				}},
			},
		},
	}
	candidate := ingest.Candidate{
		Session: db.Session{ID: "claude:session-1", Agent: string(parser.AgentClaude)},
		Messages: []db.Message{
			{
				Ordinal: 0, Role: "user", Timestamp: t1Str,
				ToolCalls: []db.ToolCall{{
					ToolUseID: "toolu_1", Category: "bash",
					ResultEvents: []db.ToolResultEvent{{
						ToolUseID: "toolu_1", Source: "tool_result", Timestamp: t1Str,
						Content: placeholder, ContentLength: len(placeholder),
					}},
				}},
			},
			{
				Ordinal: 1, Role: "user", Timestamp: t2Str,
				ToolCalls: []db.ToolCall{{
					ToolUseID: "toolu_1", Category: "bash",
					ResultEvents: []db.ToolResultEvent{{
						ToolUseID: "toolu_1", Source: "tool_result", Timestamp: t2Str,
						Content: "corrected retry output", ContentLength: len("corrected retry output"),
					}},
				}},
			},
		},
		Parsed: parser.ParseResult{
			Session: parser.ParsedSession{
				ID: "session-1", Agent: parser.AgentClaude,
				File: parser.FileInfo{Path: "/synthetic/project/session-1.jsonl"},
			},
			Messages: []parser.ParsedMessage{
				{
					Ordinal: 0, Timestamp: t1,
					ToolResults: []parser.ParsedToolResult{{
						ToolUseID: "toolu_1", Source: "tool_result",
						PersistedOutputUnresolved: true,
					}},
				},
				{
					Ordinal: 1, Timestamp: t2,
					ToolResults: []parser.ParsedToolResult{{
						ToolUseID: "toolu_1", Source: "tool_result",
						PersistedOutputUnresolved: false,
					}},
				},
			},
		},
	}

	result, err := ingest.ReconcileProviderHistory(
		t.Context(), candidate, prior, ingest.ContentOptions{},
	)
	require.NoError(t, err)
	assert.Equal(t, ingest.HistoryMerge, result.Action)
	require.Len(t, result.Candidate.Messages, 2)
	assert.Equal(t, "archived first occurrence",
		result.Candidate.Messages[0].ToolCalls[0].ResultEvents[0].Content)
	assert.Equal(t, "corrected retry output",
		result.Candidate.Messages[1].ToolCalls[0].ResultEvents[0].Content)
}

func TestReconcileProviderHistoryClaudeRestoreGuards(t *testing.T) {
	ts := time.Date(2026, 9, 11, 9, 0, 0, 0, time.UTC)
	tsStr := timeutil.Format(ts)
	placeholder := "Full output saved to: /x/tool-results/a.txt"
	event := func(id, content string, length int) db.ToolResultEvent {
		return db.ToolResultEvent{
			ToolUseID: id, Source: "tool_result", Timestamp: tsStr,
			Content: content, ContentLength: length,
		}
	}
	flaggedResult := parser.ParsedToolResult{
		ToolUseID: "toolu_1", Source: "tool_result",
		PersistedOutputUnresolved: true,
	}
	prior := &ingest.PriorSession{Messages: []db.Message{{
		Ordinal: 0, Role: "user", Timestamp: tsStr,
		ToolCalls: []db.ToolCall{{
			ToolUseID: "toolu_1", Category: "bash",
			ResultEvents: []db.ToolResultEvent{
				event("toolu_1", "full archived output", len("full archived output")),
			},
		}},
	}}}

	tests := []struct {
		name    string
		calls   []db.ToolCall
		options ingest.ContentOptions
		check   func(t *testing.T, calls []db.ToolCall)
	}{
		{
			name: "two current events sharing one identity are not restored",
			calls: []db.ToolCall{
				{ToolUseID: "toolu_1", Category: "bash", ResultEvents: []db.ToolResultEvent{
					event("toolu_1", placeholder, len(placeholder)),
				}},
				{ToolUseID: "toolu_1", Category: "bash", ResultEvents: []db.ToolResultEvent{
					event("toolu_1", placeholder, len(placeholder)),
				}},
			},
			check: func(t *testing.T, calls []db.ToolCall) {
				t.Helper()
				for _, call := range calls {
					assert.Equal(t, placeholder, call.ResultEvents[0].Content)
				}
			},
		},
		{
			name: "restore leaves an unrelated blocked call's length alone",
			calls: []db.ToolCall{
				{ToolUseID: "toolu_1", Category: "bash", ResultEvents: []db.ToolResultEvent{
					event("toolu_1", placeholder, len(placeholder)),
				}},
				{
					ToolUseID: "toolu_2", Category: "Read",
					ResultContentLength: 300,
					ResultEvents: []db.ToolResultEvent{
						event("toolu_2", "", 300),
					},
				},
			},
			options: ingest.ContentOptions{
				BlockedResultCategories: map[string]bool{"Read": true},
			},
			check: func(t *testing.T, calls []db.ToolCall) {
				t.Helper()
				assert.Equal(t, "full archived output", calls[0].ResultEvents[0].Content)
				assert.Equal(t, 300, calls[1].ResultContentLength)
				assert.Empty(t, calls[1].ResultContent)
				assert.Empty(t, calls[1].ResultEvents[0].Content)
			},
		},
		{
			name: "restore under the drop-images policy recomputes the returned call",
			calls: []db.ToolCall{
				{ToolUseID: "toolu_1", Category: "bash", ResultEvents: []db.ToolResultEvent{
					event("toolu_1", placeholder, len(placeholder)),
				}},
			},
			options: ingest.ContentOptions{
				ToolResultImages: config.ToolResultImagesDrop,
			},
			check: func(t *testing.T, calls []db.ToolCall) {
				t.Helper()
				assert.Equal(t, "full archived output", calls[0].ResultEvents[0].Content)
				assert.Equal(t, "full archived output", calls[0].ResultContent)
				assert.Equal(t, len("full archived output"), calls[0].ResultContentLength)
			},
		},
		{
			name: "restore on a blocked call keeps its pre-reconcile length",
			calls: []db.ToolCall{
				{
					ToolUseID: "toolu_1", Category: "Read",
					ResultContentLength: 777,
					ResultEvents: []db.ToolResultEvent{
						event("toolu_1", placeholder, len(placeholder)),
						{
							ToolUseID: "toolu_1", Source: "tool_result",
							Timestamp: timeutil.Format(ts.Add(time.Second)),
							Content:   "", ContentLength: 777,
						},
					},
				},
			},
			options: ingest.ContentOptions{
				BlockedResultCategories: map[string]bool{"Read": true},
			},
			check: func(t *testing.T, calls []db.ToolCall) {
				t.Helper()
				assert.Equal(t, 777, calls[0].ResultContentLength)
				assert.Empty(t, calls[0].ResultContent)
				for _, ev := range calls[0].ResultEvents {
					assert.Empty(t, ev.Content)
				}
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			candidate := ingest.Candidate{
				Session: db.Session{ID: "claude:session-1", Agent: string(parser.AgentClaude)},
				Messages: []db.Message{{
					Ordinal: 0, Role: "user", Timestamp: tsStr, ToolCalls: tc.calls,
				}},
				Parsed: parser.ParseResult{
					Session: parser.ParsedSession{
						ID: "session-1", Agent: parser.AgentClaude,
						File: parser.FileInfo{Path: "/synthetic/project/session-1.jsonl"},
					},
					Messages: []parser.ParsedMessage{{
						Ordinal: 0, Timestamp: ts,
						ToolResults: []parser.ParsedToolResult{flaggedResult},
					}},
				},
			}
			result, err := ingest.ReconcileProviderHistory(
				t.Context(), candidate, prior, tc.options,
			)
			require.NoError(t, err)
			tc.check(t, result.Candidate.Messages[0].ToolCalls)
		})
	}
}

func openCodeHistoryCandidate(hash, content string) ingest.Candidate {
	return ingest.Candidate{
		Session: db.Session{
			ID: "opencode:session-1", Agent: string(parser.AgentOpenCode),
		},
		Messages: []db.Message{{
			Ordinal: 0, Role: "assistant", SourceUUID: "message-1",
			Content: content, ContentLength: len(content),
		}},
		Parsed: parser.ParseResult{Session: parser.ParsedSession{
			ID: "session-1", Agent: parser.AgentOpenCode,
			File: parser.FileInfo{
				Path: "/synthetic/storage/session/session-1.json", Hash: hash,
			},
		}},
	}
}

func TestReconcileProviderHistoryClaudeIncompleteRewrite(t *testing.T) {
	session := db.Session{ID: "session", Agent: "claude"}
	user := db.Message{Role: "user", Content: "question", SourceUUID: "user-1"}
	assistant := db.Message{Role: "assistant", Content: "partial response\n[Bash]\n$ echo secret", SourceUUID: "chunk-2", ClaudeMessageID: "message-1", ToolCalls: []db.ToolCall{{ToolName: "Bash", InputJSON: `{"command":"echo secret"}`, Rendering: "[Bash]\n$ echo secret"}}}
	tail := db.Message{Role: "user", Content: "later", SourceUUID: "user-2"}
	for _, tc := range []struct {
		name      string
		policy    config.ArchiveContent
		messages  []db.Message
		truncated bool
		want      ingest.HistoryAction
	}{
		{"empty", config.ArchiveContentFull, nil, true, ingest.HistoryPreserve},
		{"prefix", config.ArchiveContentFull, []db.Message{user}, true, ingest.HistoryPreserve},
		{"split assistant", config.ArchiveContentFull, []db.Message{user, {Role: "assistant", Content: "partial", SourceUUID: "chunk-1", ClaudeMessageID: "message-1"}}, true, ingest.HistoryPreserve},
		{"changed prefix", config.ArchiveContentFull, []db.Message{{Role: "user", Content: "changed", SourceUUID: "user-1"}}, true, ingest.HistoryReplace},
		{"complete edit", config.ArchiveContentFull, []db.Message{user}, false, ingest.HistoryReplace},
		{"usage", config.ArchiveContentUsage, []db.Message{user, assistant}, true, ingest.HistoryPreserve},
		{"transcripts", config.ArchiveContentTranscripts, []db.Message{user, assistant}, true, ingest.HistoryPreserve},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, stored := db.ProjectSessionForStoragePolicy(session, []db.Message{user, assistant, tail}, tc.policy)
			candidate := ingest.Candidate{Session: session, Messages: tc.messages, Parsed: parser.ParseResult{Session: parser.ParsedSession{Agent: parser.AgentClaude, IsTruncated: tc.truncated}}}
			result, err := ingest.ReconcileProviderHistory(t.Context(), candidate, &ingest.PriorSession{Session: session, Messages: stored}, ingest.ContentOptions{ArchiveContent: tc.policy})
			require.NoError(t, err)
			assert.Equal(t, tc.want, result.Action)
		})
	}
}

func TestClaudeIncompleteRewriteEqualCount(t *testing.T) {
	user := db.Message{Role: "user", Content: "question", SourceUUID: "u1"}
	old := db.Message{Role: "assistant", Content: "partial response", SourceUUID: "a2", ClaudeMessageID: "m1", TokenUsage: []byte(`{"output_tokens":20}`)}
	partial := db.Message{Role: "assistant", Content: "partial", SourceUUID: "a1", ClaudeMessageID: "m1", TokenUsage: []byte(`{"output_tokens":10}`)}
	session := db.Session{ID: "session", Agent: "claude"}
	for _, tc := range []struct {
		name      string
		policy    config.ArchiveContent
		messages  []db.Message
		truncated bool
		want      ingest.HistoryAction
	}{
		{"partial", config.ArchiveContentFull, []db.Message{user, partial}, true, ingest.HistoryPreserve},
		{"usage only", config.ArchiveContentUsage, []db.Message{user, partial}, true, ingest.HistoryPreserve},
		{"transcripts", config.ArchiveContentTranscripts, []db.Message{user, partial}, true, ingest.HistoryPreserve},
		{"complete edit", config.ArchiveContentFull, []db.Message{user, partial}, false, ingest.HistoryReplace},
		{"changed prefix", config.ArchiveContentFull, []db.Message{{Role: "user", Content: "changed", SourceUUID: "u1"}, partial}, true, ingest.HistoryReplace},
		{"changed response", config.ArchiveContentFull, []db.Message{user, {Role: "assistant", Content: "different", SourceUUID: "a1", ClaudeMessageID: "m1"}}, true, ingest.HistoryReplace},
		{"identical", config.ArchiveContentFull, []db.Message{user, old}, true, ingest.HistoryReplace},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, stored := db.ProjectSessionForStoragePolicy(session, []db.Message{user, old}, tc.policy)
			candidate := ingest.Candidate{Session: session, Messages: tc.messages, Parsed: parser.ParseResult{Session: parser.ParsedSession{Agent: parser.AgentClaude, IsTruncated: tc.truncated}}}
			result, err := ingest.ReconcileProviderHistory(t.Context(), candidate, &ingest.PriorSession{Session: session, Messages: stored}, ingest.ContentOptions{ArchiveContent: tc.policy})
			require.NoError(t, err)
			assert.Equal(t, tc.want, result.Action)
		})
	}
}

func TestClaudeIncompleteRewriteRetainsEvidence(t *testing.T) {
	user := db.Message{Role: "user", Content: "question", SourceUUID: "u1"}
	old := db.Message{Role: "assistant", Content: "Working on it\n[Task: inspect schema]", SourceUUID: "a2", ClaudeMessageID: "m1", OutputTokens: 20, HasOutputTokens: true, ToolCalls: []db.ToolCall{{ToolUseID: "tool1", ToolName: "Agent", InputJSON: `{"description":"inspect schema"}`, ResultContent: "complete output", ResultContentLength: 15, ResultEvents: []db.ToolResultEvent{{ToolUseID: "tool1", Content: "complete output", ContentLength: 15}}}}}
	partial := old
	partial.Content = "Work\n[Task: insp]"
	partial.SourceUUID = "a1"
	partial.OutputTokens = 10
	partial.ToolCalls = []db.ToolCall{{ToolUseID: "tool1", ToolName: "Agent", InputJSON: `{"description":"insp"}`}}
	missingResult := old
	missingResult.ToolCalls = []db.ToolCall{{ToolUseID: "tool1", ToolName: "Agent", InputJSON: old.ToolCalls[0].InputJSON}}
	changed := partial
	changed.Content = "Work\n[Task: delete]"
	changed.ToolCalls = []db.ToolCall{{ToolUseID: "tool1", ToolName: "Agent", InputJSON: `{"description":"delete"}`}}
	newUsage := old
	newUsage.SourceUUID = "a3"
	newUsage.OutputTokens = 30
	size := int64(1000)
	for _, tc := range []struct {
		name           string
		prior, current db.Message
		size           int64
		truncated      bool
		want           ingest.HistoryAction
	}{
		{"missing result", old, missingResult, 500, true, ingest.HistoryPreserve},
		{"complete missing result", old, missingResult, 500, false, ingest.HistoryReplace},
		{"growing file missing result", old, missingResult, 1500, true, ingest.HistoryReplace},
		{"progressive tool input", old, partial, 500, true, ingest.HistoryPreserve},
		{"progressive growth", partial, old, 1500, true, ingest.HistoryReplace},
		{"changed tool input", old, changed, 500, true, ingest.HistoryReplace},
		{"usage growth", old, newUsage, 1500, true, ingest.HistoryReplace},
		{"usage rollback", newUsage, old, 500, true, ingest.HistoryPreserve},
		{"same record usage rollback", old, func() db.Message { m := old; m.OutputTokens = 10; return m }(), 500, true, ingest.HistoryPreserve},
	} {
		t.Run(tc.name, func(t *testing.T) {
			session := db.Session{ID: "session", Agent: "claude", FileSize: &size}
			candidate := ingest.Candidate{Session: session, Messages: []db.Message{user, tc.current}, Parsed: parser.ParseResult{Session: parser.ParsedSession{Agent: parser.AgentClaude, IsTruncated: tc.truncated, File: parser.FileInfo{Size: tc.size}}}}
			result, err := ingest.ReconcileProviderHistory(t.Context(), candidate, &ingest.PriorSession{Session: session, Messages: []db.Message{user, tc.prior}}, ingest.ContentOptions{})
			require.NoError(t, err)
			assert.Equal(t, tc.want, result.Action)
		})
	}
}

func TestClaudeIncompleteRewriteTranscriptToolPath(t *testing.T) {
	oldSize := int64(1000)
	session := db.Session{ID: "session", Agent: "claude", FileSize: &oldSize}
	oldDialogue, partialDialogue, changedDialogue := "inspect the file", "inspect", "delete"
	old := db.Message{Role: "assistant", Content: "inspect the file\n[Read]", DialogueText: &oldDialogue, SourceUUID: "a2", ClaudeMessageID: "m1", OutputTokens: 20, ToolCalls: []db.ToolCall{{ToolUseID: "tool1", ToolName: "Read", FilePath: "/synthetic/file.go"}}}
	partial := db.Message{Role: "assistant", Content: "inspect\n[Read]", DialogueText: &partialDialogue, SourceUUID: "a1", ClaudeMessageID: "m1", OutputTokens: 10, ToolCalls: []db.ToolCall{{ToolUseID: "tool1", ToolName: "Read", FilePath: "/synthetic/file.go"}}}
	changedPath := partial
	changedPath.ToolCalls = []db.ToolCall{{ToolUseID: "tool1", ToolName: "Read", FilePath: "/synthetic/other.go"}}
	changedText := partial
	changedText.DialogueText = &changedDialogue
	for _, tc := range []struct {
		name      string
		message   db.Message
		truncated bool
		want      ingest.HistoryAction
	}{
		{"partial", partial, true, ingest.HistoryPreserve},
		{"changed path", changedPath, true, ingest.HistoryReplace},
		{"changed dialogue", changedText, true, ingest.HistoryReplace},
		{"complete", partial, false, ingest.HistoryReplace},
	} {
		t.Run(tc.name, func(t *testing.T) {
			candidate := ingest.Candidate{Session: session, Messages: []db.Message{tc.message}, Parsed: parser.ParseResult{Session: parser.ParsedSession{Agent: parser.AgentClaude, IsTruncated: tc.truncated, File: parser.FileInfo{Size: 500}}}}
			result, err := ingest.ReconcileProviderHistory(t.Context(), candidate, &ingest.PriorSession{Session: session, Messages: []db.Message{old}}, ingest.ContentOptions{ArchiveContent: config.ArchiveContentTranscripts})
			require.NoError(t, err)
			assert.Equal(t, tc.want, result.Action)
		})
	}
}

func TestClaudeIncompleteRewriteChecksRetainedEvidenceWithContentPrefix(t *testing.T) {
	size := int64(1000)
	session := db.Session{ID: "session", Agent: "claude", FileSize: &size}
	old := db.Message{Role: "assistant", Content: "start", DialogueText: new("start and finish"), SourceUUID: "a2", ClaudeMessageID: "m1", OutputTokens: 20, ToolCalls: []db.ToolCall{{ToolUseID: "tool1", ToolName: "Agent", InputJSON: `{"description":"inspect"}`}}}
	for _, tc := range []struct{ name, input, dialogue string }{
		{"changed input", `{"description":"delete"}`, "start"},
		{"changed dialogue", `{"description":"inspect"}`, "different"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			current := old
			current.SourceUUID = "a1"
			current.OutputTokens = 10
			current.DialogueText = &tc.dialogue
			current.ToolCalls = []db.ToolCall{{ToolUseID: "tool1", ToolName: "Agent", InputJSON: tc.input}}
			candidate := ingest.Candidate{Session: session, Messages: []db.Message{current}, Parsed: parser.ParseResult{Session: parser.ParsedSession{Agent: parser.AgentClaude, IsTruncated: true, File: parser.FileInfo{Size: 500}}}}
			result, err := ingest.ReconcileProviderHistory(t.Context(), candidate, &ingest.PriorSession{Session: session, Messages: []db.Message{old}}, ingest.ContentOptions{ArchiveContent: config.ArchiveContentFull})
			require.NoError(t, err)
			assert.Equal(t, ingest.HistoryReplace, result.Action)
		})
	}
}

func TestClaudeIncompleteRewriteStoragePolicies(t *testing.T) {
	oldSize := int64(1000)
	session := db.Session{ID: "session", Agent: "claude", FileSize: &oldSize}
	old := db.Message{Role: "assistant", Content: "Working on it\n[Task: inspect schema]", SourceUUID: "a2", ClaudeMessageID: "m1", OutputTokens: 20, HasOutputTokens: true, ToolCalls: []db.ToolCall{{ToolUseID: "tool1", ToolName: "Agent", InputJSON: `{"description":"inspect schema"}`, Rendering: "[Task: inspect schema]"}}}
	partial := db.Message{Role: "assistant", Content: "Work\n[Task: insp]", SourceUUID: "a1", ClaudeMessageID: "m1", OutputTokens: 10, HasOutputTokens: true, ToolCalls: []db.ToolCall{{ToolUseID: "tool1", ToolName: "Agent", InputJSON: `{"description":"insp"}`, Rendering: "[Task: insp]"}}}
	for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentTranscripts, config.ArchiveContentUsage} {
		t.Run(string(policy), func(t *testing.T) {
			_, stored := db.ProjectSessionForStoragePolicy(session, []db.Message{old}, policy)
			candidate := ingest.Candidate{Session: session, Messages: []db.Message{partial}, Parsed: parser.ParseResult{Session: parser.ParsedSession{Agent: parser.AgentClaude, IsTruncated: true, File: parser.FileInfo{Size: 500}}}}
			result, err := ingest.ReconcileProviderHistory(t.Context(), candidate, &ingest.PriorSession{Session: session, Messages: stored}, ingest.ContentOptions{ArchiveContent: policy})
			require.NoError(t, err)
			assert.Equal(t, ingest.HistoryPreserve, result.Action)
		})
	}
}

// cancelOnCheck cancels a real context during reconciliation, without relying
// on timing or a large allocation to race the comparison.
type cancelOnCheck struct {
	context.Context
	cancel context.CancelFunc
	checks int
	limit  int
}

func (c *cancelOnCheck) Err() error {
	c.checks++
	if c.checks == c.limit {
		c.cancel()
	}
	return c.Context.Err()
}

func TestClaudeIncompleteRewriteComparisonPropagatesCancellation(t *testing.T) {
	base, cancel := context.WithCancel(t.Context())
	defer cancel()
	ctx := &cancelOnCheck{Context: base, cancel: cancel, limit: 8}
	size := int64(1000)
	session := db.Session{ID: "session", Agent: "claude", FileSize: &size}
	message := db.Message{Role: "assistant", Content: "response", SourceUUID: "a1"}
	for i := range 100 {
		message.ToolCalls = append(message.ToolCalls, db.ToolCall{ToolUseID: fmt.Sprintf("tool-%d", i)})
	}
	candidate := ingest.Candidate{Session: session, Messages: []db.Message{message}, Parsed: parser.ParseResult{Session: parser.ParsedSession{Agent: parser.AgentClaude, IsTruncated: true, File: parser.FileInfo{Size: 500}}}}
	_, err := ingest.ReconcileProviderHistory(ctx, candidate, &ingest.PriorSession{Session: session, Messages: []db.Message{message}}, ingest.ContentOptions{})
	require.ErrorIs(t, err, context.Canceled)
	assert.ErrorIs(t, base.Err(), context.Canceled)
}
