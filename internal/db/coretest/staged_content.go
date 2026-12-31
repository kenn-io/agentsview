package coretest

import (
	"context"
	"database/sql"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
)

func NewScratchStagedResults(t *testing.T) *ScratchStagedResults {
	t.Helper()

	f, err := os.CreateTemp(t.TempDir(), "staged-*.sqlite")
	require.NoError(t, err)
	path := f.Name()
	require.NoError(t, f.Close())
	db, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	_, err = db.ExecContext(t.Context(), `
		CREATE TABLE stage_events (
		    seq INTEGER PRIMARY KEY,
		    tool_use_id TEXT NOT NULL,
		    agent_id TEXT NOT NULL DEFAULT '',
		    subagent_session_id TEXT NOT NULL DEFAULT '',
		    source TEXT NOT NULL,
		    status TEXT NOT NULL,
		    content TEXT NOT NULL,
		    content_length INTEGER NOT NULL,
		    timestamp TEXT NOT NULL DEFAULT '',
		    blanked INTEGER NOT NULL DEFAULT 0
		)`)
	require.NoError(t, err)
	return &ScratchStagedResults{File: path, DB: db}
}

type ScratchStagedResults struct {
	File   string
	DB     *sql.DB
	Seq    int64
	Closed bool
}

func (s *ScratchStagedResults) AddEvent(
	t *testing.T, toolUseID, content string,
) {
	t.Helper()
	s.Seq++
	_, err := s.DB.ExecContext(t.Context(),
		`INSERT INTO stage_events (
		     seq, tool_use_id, agent_id, subagent_session_id,
		     source, status, content, content_length, timestamp, blanked
		 ) VALUES (?, ?, '', '', 'function_call_output', '',
		           ?, ?, '', 0)`,
		s.Seq, toolUseID, content, len(content),
	)
	require.NoError(t, err)
}

func (s *ScratchStagedResults) PublishToolResultImages(context.Context) error { return nil }

func (s *ScratchStagedResults) Close() error {
	s.Closed = true
	return nil
}

func (s *ScratchStagedResults) InsertEventsTx(
	ctx context.Context, tx db.StagedWriteTx, sessionID string,
	positions map[string]db.StagedToolCallPosition,
) error {
	for _, pos := range positions {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO `+tx.ToolResultEventsTable()+` (
				session_id, tool_call_message_ordinal, call_index,
				tool_use_id, agent_id, subagent_session_id,
				source, status, content, content_length,
				timestamp, event_index
			)
			SELECT ?, ?, ?, tool_use_id,
			       CASE WHEN agent_id = '' THEN NULL ELSE agent_id END,
			       CASE WHEN subagent_session_id = ''
			            THEN NULL ELSE subagent_session_id END,
			       source, status, content, content_length,
			       CASE WHEN timestamp = '' THEN NULL ELSE timestamp END,
			       row_number() OVER (ORDER BY seq) - 1
			FROM codex_staging.stage_events
			WHERE tool_use_id = ?
			ORDER BY seq`,
			sessionID, pos.Ordinal, pos.CallIndex, pos.ToolUseID,
		); err != nil {
			return err
		}
	}
	return nil
}

func (s *ScratchStagedResults) Path() string { return s.File }

func (s *ScratchStagedResults) ResolveSummary(
	context.Context, db.SessionExportQuerier, string,
) (string, int, error) {
	return "", 0, nil
}
