package sync

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/ingest"
	"go.kenn.io/agentsview/internal/parser"
)

type providerHistoryReadSpy struct {
	db.Store
	getSessionCalls int
	getMessageCalls int
	session         *db.Session
	err             error
}

func (s *providerHistoryReadSpy) GetSessionFull(
	context.Context, string,
) (*db.Session, error) {
	s.getSessionCalls++
	return s.session, nil
}

func (s *providerHistoryReadSpy) GetAllMessages(
	context.Context, string,
) ([]db.Message, error) {
	s.getMessageCalls++
	return nil, s.err
}

func TestReconcileProviderHistorySkipsPriorReadForICodeMateCLI(t *testing.T) {
	t.Parallel()
	archive := &providerHistoryReadSpy{}
	engine := &Engine{db: openTestDB(t), archiveStore: archive}
	candidate := ingest.Candidate{
		Session: db.Session{
			ID: "icodemate:session-1", Agent: string(parser.AgentIcodemate),
		},
		Parsed: parser.ParseResult{Session: parser.ParsedSession{
			ID: "session-1", Agent: parser.AgentIcodemate,
			File: parser.FileInfo{Path: "/synthetic/project/session-1.jsonl"},
		}},
	}

	result, err := engine.reconcileProviderHistoryContext(
		t.Context(), candidate,
	)
	require.NoError(t, err)
	assert.Equal(t, ingest.HistoryReplace, result.Action)
	assert.Zero(t, archive.getSessionCalls)
	assert.Zero(t, archive.getMessageCalls)
}

// TestReconcileProviderHistoryPropagatesTransientArchiveReadError covers a
// transient failure reading the archived session: it must stop the write
// rather than silently proceeding as if no archived output existed, which
// would let the current parse's placeholder overwrite it.
func TestReconcileProviderHistoryPropagatesTransientArchiveReadError(t *testing.T) {
	t.Parallel()
	readErr := errors.New("transient read failure")
	archive := &providerHistoryReadSpy{
		session: &db.Session{ID: "claude:session-1"}, err: readErr,
	}
	engine := &Engine{db: openTestDB(t), archiveStore: archive}
	candidate := ingest.Candidate{
		Session: db.Session{ID: "claude:session-1", Agent: string(parser.AgentClaude)},
		Parsed: parser.ParseResult{
			Session: parser.ParsedSession{
				ID: "session-1", Agent: parser.AgentClaude,
				File: parser.FileInfo{Path: "/synthetic/project/session-1.jsonl"},
			},
			Messages: []parser.ParsedMessage{{
				Ordinal: 0, Timestamp: time.Now(),
				ToolResults: []parser.ParsedToolResult{{
					ToolUseID: "toolu_1", Source: "tool_result",
					PersistedOutputUnresolved: true,
				}},
			}},
		},
	}

	_, err := engine.reconcileProviderHistoryContext(t.Context(), candidate)
	require.Error(t, err)
	assert.ErrorIs(t, err, readErr)
}

// TestClaudeForcedReparseKeepsArchivedToolResultAfterSidecarDeleted covers a
// local Claude Code session whose large tool output moved to a tool-results
// side file: the first sync archives the real output, and a later forced
// full reparse, run after Claude Code deletes the side file, must keep the
// archived output rather than store the placeholder over it.
func TestClaudeForcedReparseKeepsArchivedToolResultAfterSidecarDeleted(
	t *testing.T,
) {
	t.Parallel()
	root := t.TempDir()
	projectDir := filepath.Join(root, "project")
	sessionPath := filepath.Join(projectDir, "parent-session.jsonl")
	sidecarPath := filepath.Join(
		projectDir, "parent-session", "tool-results", "output.txt",
	)
	require.NoError(t, os.MkdirAll(filepath.Dir(sidecarPath), 0o755))
	require.NoError(t, os.WriteFile(
		sidecarPath, []byte("full persisted output\n"), 0o644,
	))

	placeholder := "<persisted-output>\nOutput too large. Full output saved to: " +
		sidecarPath + "\n</persisted-output>"
	content := strings.Join([]string{
		`{"type":"user","timestamp":"2024-01-01T00:00:00Z","uuid":"u1","message":{"content":"run it"}}`,
		`{"type":"assistant","timestamp":"2024-01-01T00:00:01Z","uuid":"a1","parentUuid":"u1","message":{"content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"make logs"}}]}}`,
		`{"type":"user","timestamp":"2024-01-01T00:00:02Z","uuid":"u2","parentUuid":"a1","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_1","content":` +
			mustSyncJSONString(t, placeholder) +
			`}]},"toolUseResult":{"persistedOutputPath":` +
			mustSyncJSONString(t, sidecarPath) + `}}`,
	}, "\n") + "\n"
	require.NoError(t, os.WriteFile(sessionPath, []byte(content), 0o644))

	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {root},
		},
		Machine: "local",
	})
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	var sessionID string
	require.NoError(t, database.Reader().QueryRow(
		t.Context(), "SELECT id FROM sessions WHERE agent='claude'",
	).Scan(&sessionID))
	initialMessages, err := database.GetAllMessages(
		t.Context(), sessionID,
	)
	require.NoError(t, err)
	require.Len(t, initialMessages, 2)
	require.Len(t, initialMessages[1].ToolCalls, 1)
	require.Equal(t, "full persisted output\n",
		initialMessages[1].ToolCalls[0].ResultContent)

	require.NoError(t, os.RemoveAll(filepath.Dir(filepath.Dir(sidecarPath))))

	stats := engine.SyncAllForceParse(t.Context(), nil)
	require.Zero(t, stats.Failed)
	messages, err := database.GetAllMessages(
		t.Context(), sessionID,
	)
	require.NoError(t, err)
	require.Len(t, messages, 2)
	require.Len(t, messages[1].ToolCalls, 1)
	assert.Equal(t, "full persisted output\n",
		messages[1].ToolCalls[0].ResultContent)
}

func TestReconcileProviderHistoryGrokAgentHostArchiveReads(t *testing.T) {
	t.Parallel()
	const metaPath = "/synthetic/grok/agent-host/sessions/00000000-0000-4000-8000-000000005001/meta.json"

	t.Run("full parse skips historyStore reads", func(t *testing.T) {
		t.Parallel()
		archive := &providerHistoryReadSpy{}
		engine := &Engine{db: openTestDB(t), archiveStore: archive}
		candidate := ingest.Candidate{
			Session: db.Session{
				ID:                 "grok:00000000-0000-4000-8000-000000005001",
				Agent:              string(parser.AgentGrok),
				TranscriptFidelity: parser.TranscriptFidelityFull,
			},
			Parsed: parser.ParseResult{Session: parser.ParsedSession{
				ID:                 "grok:00000000-0000-4000-8000-000000005001",
				Agent:              parser.AgentGrok,
				TranscriptFidelity: parser.TranscriptFidelityFull,
				File:               parser.FileInfo{Path: metaPath},
			}},
		}
		res, err := engine.reconcileProviderHistoryContext(t.Context(), candidate)
		require.NoError(t, err)
		assert.Equal(t, ingest.HistoryReplace, res.Action)
		assert.Zero(t, archive.getSessionCalls)
		assert.Zero(t, archive.getMessageCalls)
	})

	t.Run("summary parse propagates transient archive read error", func(t *testing.T) {
		t.Parallel()
		readErr := errors.New("transient grok archive error")
		archive := &providerHistoryReadSpy{
			session: &db.Session{
				ID:                 "grok:00000000-0000-4000-8000-000000005001",
				Agent:              string(parser.AgentGrok),
				TranscriptFidelity: parser.TranscriptFidelityFull,
			},
			err: readErr,
		}
		engine := &Engine{db: openTestDB(t), archiveStore: archive}
		candidate := ingest.Candidate{
			Session: db.Session{
				ID:                 "grok:00000000-0000-4000-8000-000000005001",
				Agent:              string(parser.AgentGrok),
				TranscriptFidelity: parser.TranscriptFidelitySummary,
			},
			Parsed: parser.ParseResult{Session: parser.ParsedSession{
				ID:                 "grok:00000000-0000-4000-8000-000000005001",
				Agent:              parser.AgentGrok,
				TranscriptFidelity: parser.TranscriptFidelitySummary,
				File:               parser.FileInfo{Path: metaPath},
			}},
		}
		_, err := engine.reconcileProviderHistoryContext(t.Context(), candidate)
		require.ErrorIs(t, err, readErr)
		assert.Equal(t, 1, archive.getSessionCalls)
		assert.Equal(t, 1, archive.getMessageCalls)
	})

	t.Run("forced remote write preserves archived transcript on summary-only update", func(t *testing.T) {
		t.Parallel()
		database := openTestDB(t)
		engine := &Engine{db: database, machine: "central"}
		const remotePath = "s3://bucket/laptop/raw/grok/agent-host/sessions/00000000-0000-4000-8000-000000005002/meta.json"
		const sid = "laptop~grok:00000000-0000-4000-8000-000000005002"
		ts1 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
		ts2 := time.Date(2026, 12, 1, 10, 2, 0, 0, time.UTC)

		initial := pendingWrite{
			sess: parser.ParsedSession{
				ID:                 sid,
				Project:            "remote_app",
				Machine:            "laptop",
				Agent:              parser.AgentGrok,
				Cwd:                "/workspace/remote-app",
				SourceVersion:      "grok-agent-host-v1",
				TranscriptFidelity: parser.TranscriptFidelityFull,
				FirstMessage:       "Remote question",
				SessionName:        "Remote initial",
				StartedAt:          ts1,
				EndedAt:            ts2,
				MessageCount:       2,
				UserMessageCount:   1,
				File:               parser.FileInfo{Path: remotePath, Size: 100, Mtime: ts1.UnixNano()},
			},
			msgs: []parser.ParsedMessage{
				{Ordinal: 0, Role: parser.RoleUser, Content: "Remote question", ContentLength: len("Remote question"), Timestamp: ts1},
				{Ordinal: 1, Role: parser.RoleAssistant, Content: "Remote answer", ContentLength: len("Remote answer"), Timestamp: ts2},
			},
			forceReplace: true,
		}
		written, _, failed, _ := engine.writeBatch([]pendingWrite{initial}, syncWriteDefault, false)
		require.Equal(t, 1, written)
		require.Zero(t, failed)

		// Remote re-import arrives with forceReplace: true (as S3 forced re-imports
		// do) after session.sqlite disappeared from the remote bucket.
		ts3 := time.Date(2026, 12, 1, 10, 5, 0, 0, time.UTC)
		summaryOnly := pendingWrite{
			sess: parser.ParsedSession{
				ID:                  sid,
				Project:             "remote_app",
				Machine:             "laptop",
				Agent:               parser.AgentGrok,
				Cwd:                 "/workspace/remote-app",
				SourceVersion:       "grok-agent-host-summary-v1",
				TranscriptFidelity:  parser.TranscriptFidelitySummary,
				FirstMessage:        "Remote renamed",
				SessionName:         "Remote renamed",
				StartedAt:           ts1,
				EndedAt:             ts3,
				MessageCount:        2,
				UserMessageCount:    1,
				CountsAuthoritative: true,
				File:                parser.FileInfo{Path: remotePath, Size: 120, Mtime: ts3.UnixNano()},
			},
			msgs: []parser.ParsedMessage{
				{Ordinal: 0, Role: parser.RoleUser, Content: "Remote renamed", ContentLength: len("Remote renamed"), Timestamp: ts1},
			},
			usageEvents: []parser.ParsedUsageEvent{{
				SessionID: sid, Source: "session", Model: "grok-example",
				InputTokens: 300, OutputTokens: 45, OccurredAt: ts3.Format(time.RFC3339),
				DedupKey: "session:" + sid + ":1:grok-example",
			}},
			forceReplace: true,
		}
		written, _, failed, _ = engine.writeBatch([]pendingWrite{summaryOnly}, syncWriteDefault, false)
		require.Equal(t, 1, written)
		require.Zero(t, failed)

		msgs, err := database.GetAllMessages(t.Context(), sid)
		require.NoError(t, err)
		require.Len(t, msgs, 2, "forced remote summary-only import must preserve archived messages")
		assert.Equal(t, "Remote question", msgs[0].Content)
		assert.Equal(t, "Remote answer", msgs[1].Content)

		sess, err := database.GetSessionFull(t.Context(), sid)
		require.NoError(t, err)
		require.NotNil(t, sess)
		assert.Equal(t, parser.TranscriptFidelityFull, sess.TranscriptFidelity)
		require.NotNil(t, sess.DisplayName)
		assert.Equal(t, "Remote renamed", *sess.DisplayName)

		events, err := database.GetUsageEvents(t.Context(), sid)
		require.NoError(t, err)
		require.Len(t, events, 1)
		assert.Equal(t, 45, events[0].OutputTokens)
	})

	for _, tc := range []struct {
		name string
		mode syncWriteMode
	}{
		{name: "default batch writer", mode: syncWriteDefault},
		{name: "bulk batch writer", mode: syncWriteBulk},
	} {
		t.Run(tc.name+" replaces renamed summary-only stub without forceReplace", func(t *testing.T) {
			t.Parallel()
			database := openTestDB(t)
			engine := &Engine{db: database, machine: "local"}
			const localPath = "/synthetic/grok/agent-host/sessions/00000000-0000-4000-8000-000000005003/meta.json"
			const sid = "grok:00000000-0000-4000-8000-000000005003"
			ts1 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
			ts2 := time.Date(2026, 12, 1, 10, 5, 0, 0, time.UTC)

			makeSummaryWrite := func(title string, endedAt time.Time) pendingWrite {
				return pendingWrite{
					sess: parser.ParsedSession{
						ID:                  sid,
						Project:             "summary_app",
						Machine:             "local",
						Agent:               parser.AgentGrok,
						Cwd:                 "/workspace/summary-app",
						SourceVersion:       "grok-agent-host-summary-v1",
						TranscriptFidelity:  parser.TranscriptFidelitySummary,
						FirstMessage:        title,
						SessionName:         title,
						StartedAt:           ts1,
						EndedAt:             endedAt,
						MessageCount:        2,
						UserMessageCount:    1,
						CountsAuthoritative: true,
						File:                parser.FileInfo{Path: localPath, Size: int64(len(title)), Mtime: endedAt.UnixNano()},
					},
					msgs: []parser.ParsedMessage{{
						Ordinal: 0, Role: parser.RoleUser, Content: title, ContentLength: len(title), Timestamp: ts1,
					}},
				}
			}

			written, _, failed, _ := engine.writeBatch([]pendingWrite{makeSummaryWrite("Initial cobalt stub", ts1)}, tc.mode, false)
			require.Equal(t, 1, written)
			require.Zero(t, failed)

			written, _, failed, _ = engine.writeBatch([]pendingWrite{makeSummaryWrite("Renamed amber stub", ts2)}, tc.mode, false)
			require.Equal(t, 1, written)
			require.Zero(t, failed)

			msgs, err := database.GetAllMessages(t.Context(), sid)
			require.NoError(t, err)
			require.Len(t, msgs, 1)
			assert.Equal(t, "Renamed amber stub", msgs[0].Content)

			found, err := database.Search(t.Context(), db.SearchFilter{Query: "amber"})
			require.NoError(t, err)
			require.Len(t, found.Results, 1)
			assert.Equal(t, sid, found.Results[0].SessionID)

			stale, err := database.Search(t.Context(), db.SearchFilter{Query: "cobalt"})
			require.NoError(t, err)
			assert.Empty(t, stale.Results)
		})
	}
}
