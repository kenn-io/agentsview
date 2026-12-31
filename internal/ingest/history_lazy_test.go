package ingest_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/ingest"
	"go.kenn.io/agentsview/internal/parser"
)

func TestReconcileProviderHistoryLazyContent(t *testing.T) {
	const fingerprint = `opencode-storage:v1:{"messages":[{"id":"message-1","time":1,"hash":"old"}]}`
	storedPath := "/synthetic/storage/session/session-1.json"
	stored := ingest.PriorSession{
		Session:  db.Session{SessionName: new("retained title"), GroupKey: "retained group", FilePath: &storedPath, FileHash: new(fingerprint)},
		Messages: []db.Message{{Ordinal: 0, Role: "assistant", SourceUUID: "message-1", Content: "complete answer", ContentLength: len("complete answer")}},
	}
	candidate := func(agent parser.AgentType, messages bool) ingest.Candidate {
		c := ingest.Candidate{
			Session: db.Session{Agent: string(agent), PreserveSessionName: true},
			Parsed:  parser.ParseResult{Session: parser.ParsedSession{Agent: agent, KeepStoredGroupKey: true}},
		}
		if messages {
			c.Messages = []db.Message{{Ordinal: 0, Role: "user", Content: "new prompt"}}
		}
		return c
	}
	claude := candidate(parser.AgentClaude, true)
	claude.Parsed.Session.File.Path = "/synthetic/session.jsonl"
	icodemate := claude
	icodemate.Parsed.Session.Agent = parser.AgentIcodemate
	for _, tc := range []struct {
		name      string
		candidate ingest.Candidate
		loads     int
	}{
		{"codex metadata", candidate(parser.AgentCodex, true), 0},
		{"complete claude", claude, 0},
		{"claude format dispatch", icodemate, 0},
		{"nonempty roo", candidate(parser.AgentRooCode, true), 0},
		{"empty roo", candidate(parser.AgentRooCode, false), 1},
		{"empty kilo", candidate(parser.AgentKiloLegacy, false), 1},
		{"empty cline", candidate(parser.AgentCline, false), 1},
		{"copilot archive", candidate(parser.AgentVSCopilot, false), 1},
		{"opencode archive", openCodeHistoryCandidate("", "short"), 1},
		{"opencode complete fingerprint", openCodeHistoryCandidate(fingerprint, "short"), 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eager, err := ingest.ReconcileProviderHistory(t.Context(), tc.candidate, &stored, ingest.ContentOptions{})
			require.NoError(t, err)
			lazy := stored
			// A supplied loader is authoritative; stale eager rows must not win.
			lazy.Messages = []db.Message{{Content: "stale content"}}
			calls := 0
			lazy.LoadMessages = func(ctx context.Context) ([]db.Message, error) {
				calls++
				require.NoError(t, ctx.Err())
				return stored.Messages, nil
			}
			got, err := ingest.ReconcileProviderHistory(t.Context(), tc.candidate, &lazy, ingest.ContentOptions{})
			require.NoError(t, err)
			assert.Equal(t, eager, got)
			assert.Equal(t, tc.loads, calls)
			assert.Equal(t, "stale content", lazy.Messages[0].Content, "reconciliation must not mutate retained input")
			if tc.name == "codex metadata" {
				assert.Equal(t, stored.Session.SessionName, got.Candidate.Session.SessionName)
				assert.Equal(t, stored.Session.GroupKey, got.Candidate.Session.GroupKey)
			}
			readErr := errors.New("retained content unavailable")
			lazy.LoadMessages = func(context.Context) ([]db.Message, error) { return nil, readErr }
			_, err = ingest.ReconcileProviderHistory(t.Context(), tc.candidate, &lazy, ingest.ContentOptions{})
			if tc.loads == 0 {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, readErr)
			}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			_, err = ingest.ReconcileProviderHistory(ctx, tc.candidate, &lazy, ingest.ContentOptions{})
			require.ErrorIs(t, err, context.Canceled)
		})
	}
}

func TestReconcileProviderHistoryLazyClaudeToolResult(t *testing.T) {
	ts := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	stamp := ts.Format(time.RFC3339)
	const archived = "retained tool output"
	priorRows := []db.Message{{
		Ordinal: 0, Role: "user", Timestamp: stamp,
		ToolCalls: []db.ToolCall{{
			ToolUseID: "call-1", Category: "bash",
			ResultEvents: []db.ToolResultEvent{{
				ToolUseID: "call-1", Source: "tool_result", Timestamp: stamp,
				Content: archived, ContentLength: len(archived),
			}},
		}},
	}}
	for _, agent := range []parser.AgentType{parser.AgentClaude, parser.AgentIcodemate} {
		t.Run(string(agent), func(t *testing.T) {
			candidate := func() ingest.Candidate {
				return ingest.Candidate{
					Session: db.Session{Agent: string(agent)},
					Messages: []db.Message{{
						Ordinal: 0, Role: "user", Timestamp: stamp,
						ToolCalls: []db.ToolCall{{
							ToolUseID: "call-1", Category: "bash",
							ResultEvents: []db.ToolResultEvent{{
								ToolUseID: "call-1", Source: "tool_result", Timestamp: stamp,
								Content: "unresolved placeholder", ContentLength: len("unresolved placeholder"),
							}},
						}},
					}},
					Parsed: parser.ParseResult{
						Session: parser.ParsedSession{Agent: agent, File: parser.FileInfo{Path: "/synthetic/session.jsonl"}},
						Messages: []parser.ParsedMessage{{
							Ordinal: 0, Timestamp: ts,
							ToolResults: []parser.ParsedToolResult{{
								ToolUseID: "call-1", Source: "tool_result", PersistedOutputUnresolved: true,
							}},
						}},
					},
				}
			}
			eager, err := ingest.ReconcileProviderHistory(t.Context(), candidate(), &ingest.PriorSession{Messages: priorRows}, ingest.ContentOptions{})
			require.NoError(t, err)
			calls := 0
			lazy := &ingest.PriorSession{LoadMessages: func(context.Context) ([]db.Message, error) {
				calls++
				return priorRows, nil
			}}
			got, err := ingest.ReconcileProviderHistory(t.Context(), candidate(), lazy, ingest.ContentOptions{})
			require.NoError(t, err)
			assert.Equal(t, eager, got)
			assert.Equal(t, 1, calls)
			assert.Nil(t, lazy.Messages)
			assert.Equal(t, ingest.HistoryMerge, got.Action)
			assert.True(t, got.PriorContributed)
			require.Len(t, got.Candidate.Messages, 1)
			require.Len(t, got.Candidate.Messages[0].ToolCalls, 1)
			assert.Equal(t, archived, got.Candidate.Messages[0].ToolCalls[0].ResultContent)
			readErr := errors.New("retained tool result unavailable")
			lazy.LoadMessages = func(context.Context) ([]db.Message, error) { return nil, readErr }
			_, err = ingest.ReconcileProviderHistory(t.Context(), candidate(), lazy, ingest.ContentOptions{})
			require.ErrorIs(t, err, readErr)

			// When a truncated candidate falls through to persisted tool-result
			// restoration, the lazy loader must still be invoked at most once.
			truncated := candidate()
			truncated.Session.IsTruncated = true
			truncated.Parsed.Session.IsTruncated = true
			truncated.Messages = append(truncated.Messages, db.Message{
				Ordinal: 1, Role: "assistant", Timestamp: stamp, Content: "new reply",
			})
			calls = 0
			lazy = &ingest.PriorSession{LoadMessages: func(context.Context) ([]db.Message, error) {
				calls++
				return priorRows, nil
			}}
			got, err = ingest.ReconcileProviderHistory(t.Context(), truncated, lazy, ingest.ContentOptions{})
			require.NoError(t, err)
			assert.Equal(t, 1, calls)
			assert.Equal(t, ingest.HistoryMerge, got.Action)
			assert.Equal(t, archived, got.Candidate.Messages[0].ToolCalls[0].ResultContent)
		})
	}
}
