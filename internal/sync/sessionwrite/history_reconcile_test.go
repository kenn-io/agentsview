package sessionwrite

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

type providerHistoryReadSpy struct {
	db.Store
	getSessionCalls int
	getMessageCalls int
	session         *db.Session
	sessionErr      error
	err             error
}

func (s *providerHistoryReadSpy) GetSessionFull(
	context.Context, string,
) (*db.Session, error) {
	s.getSessionCalls++
	return s.session, s.sessionErr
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
	writer := &Writer{DB: openTestDB(t), ArchiveStore: archive}
	candidate := ingest.Candidate{
		Session: db.Session{
			ID: "icodemate:session-1", Agent: string(parser.AgentIcodemate),
		},
		Parsed: parser.ParseResult{Session: parser.ParsedSession{
			ID: "session-1", Agent: parser.AgentIcodemate,
			File: parser.FileInfo{Path: "/synthetic/project/session-1.jsonl"},
		}},
	}

	result, err := writer.reconcileProviderHistoryContext(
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
	writer := &Writer{DB: openTestDB(t), ArchiveStore: archive}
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

	_, err := writer.reconcileProviderHistoryContext(t.Context(), candidate)
	require.Error(t, err)
	assert.ErrorIs(t, err, readErr)
}

// TestReconcileProviderHistoryStopsWhenSavedMessagesCannotBeRead covers agents
// whose source can hold less than the archive. If the saved copy cannot be
// read, the sync must fail for that session instead of replacing the archived
// conversation with the shorter one.
func TestReconcileProviderHistoryStopsWhenSavedMessagesCannotBeRead(t *testing.T) {
	t.Parallel()
	readErr := errors.New("transient read failure")
	messagesUnreadable := func(id string) *providerHistoryReadSpy {
		return &providerHistoryReadSpy{session: &db.Session{ID: id}, err: readErr}
	}
	tests := []struct {
		name    string
		agent   parser.AgentType
		id      string
		path    string
		archive *providerHistoryReadSpy
	}{
		{
			name: "RooCode messages", agent: parser.AgentRooCode,
			id: "roocode:task-1", path: "/synthetic/tasks/task-1/ui_messages.json",
			archive: messagesUnreadable("roocode:task-1"),
		},
		{
			name: "legacy Kilo messages", agent: parser.AgentKiloLegacy,
			id: "kilo-legacy:task-1", path: "/synthetic/tasks/task-1/ui_messages.json",
			archive: messagesUnreadable("kilo-legacy:task-1"),
		},
		{
			name: "Cline messages", agent: parser.AgentCline,
			id: "cline:task-1", path: "/synthetic/tasks/task-1/ui_messages.json",
			archive: messagesUnreadable("cline:task-1"),
		},
		{
			name: "OpenCode messages", agent: parser.AgentOpenCode,
			id: "opencode:ses_1", path: "/synthetic/storage/session/global/ses_1.json",
			archive: messagesUnreadable("opencode:ses_1"),
		},
		{
			name: "OpenCode session", agent: parser.AgentOpenCode,
			id: "opencode:ses_1", path: "/synthetic/storage/session/global/ses_1.json",
			archive: &providerHistoryReadSpy{sessionErr: readErr},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			writer := &Writer{DB: openTestDB(t), ArchiveStore: tt.archive}
			_, err := writer.reconcileProviderHistoryContext(t.Context(), ingest.Candidate{
				Session: db.Session{ID: tt.id, Agent: string(tt.agent)},
				Parsed: parser.ParseResult{Session: parser.ParsedSession{
					ID: tt.id, Agent: tt.agent, File: parser.FileInfo{Path: tt.path},
				}},
			})
			assert.ErrorIs(t, err, readErr)
		})
	}
}
