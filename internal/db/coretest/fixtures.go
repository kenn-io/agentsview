package coretest

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/export"
)

func AssertFrictionRulesVersion(t *testing.T, d *db.DB, sessionID, want string) {
	t.Helper()
	session, err := d.GetSessionFull(t.Context(), sessionID)
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.Equal(t, want, session.FrictionRulesVersion)
}

// AsstMsg creates an assistant message with the given content.
func AsstMsg(sid string, ordinal int, content string) db.Message {
	return db.Message{
		SessionID:     sid,
		Ordinal:       ordinal,
		Role:          "assistant",
		Content:       content,
		ContentLength: len(content),
		Timestamp:     TsZero,
	}
}

func CreateClosedTestDB(
	t *testing.T,
	path string,
	seed func(*db.DB),
) string {
	t.Helper()
	d := OpenUnmanaged(t, path, "closed test db")
	if seed != nil {
		seed(d)
	}
	require.NoError(t, d.Close())
	return path
}

const DefaultAgent = "claude"

const DefaultMachine = "local"

func ExecRawSQLite(t *testing.T, path, query string, args ...any) {
	t.Helper()

	raw, err := sql.Open(db.SQLiteArchiveDriverName, path)
	require.NoError(t, err)
	_, err = raw.ExecContext(t.Context(), query, args...)
	require.NoError(t, err)
	require.NoError(t, raw.Close())
}

// ExplainQueryPlan returns the flattened EXPLAIN QUERY PLAN detail lines for
// query.
func ExplainQueryPlan(t *testing.T, d *db.DB, query string, args ...any) []string {
	t.Helper()

	rows, err := d.Reader().QueryContext(
		t.Context(), "EXPLAIN QUERY PLAN "+query, args...)
	require.NoError(t, err)
	defer rows.Close()

	var details []string
	for rows.Next() {
		var id, parent, notUsed int
		var detail string
		require.NoError(t, rows.Scan(&id, &parent, &notUsed, &detail))
		details = append(details, detail)
	}
	require.NoError(t, rows.Err())
	require.NotEmpty(t, details)
	return details
}

// ExplainQueryPlanDetails scans the detail column of an EXPLAIN QUERY PLAN
// result set.
func ExplainQueryPlanDetails(t *testing.T, rows *sql.Rows) []string {
	t.Helper()
	var details []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		require.NoError(t, rows.Scan(&id, &parent, &notused, &detail))
		details = append(details, detail)
	}
	require.NoError(t, rows.Err())
	return details
}

func FrictionFixture(sessionID string) []db.FrictionFinding {
	ord, call := 3, 0
	at := time.Date(2026, 9, 16, 1, 35, 0, 120000000, time.UTC)
	findings := []db.FrictionFinding{
		{
			SessionID: sessionID, Kind: "correction",
			Detector: "correction.coding", MessageOrdinal: &ord,
			Text: "no, use the other config file", OccurredAt: &at,
			Title:       "[friction/correction] " + sessionID + ": no, use the other config file",
			Fingerprint: "fl1:aa", Seq: 0,
		},
		{
			SessionID: sessionID, Kind: "error", Detector: "error",
			MessageOrdinal: &ord, CallIndex: &call, ToolName: "Bash",
			Text:  `{"error":"boom","success":false}`,
			Title: "[friction/error] Bash: boom", Fingerprint: "fl1:bb",
			Seq: 1,
		},
		{
			SessionID: sessionID, Kind: "pattern",
			Detector:    "pattern.iteration_runaway",
			Label:       "iteration_runaway",
			Text:        "iteration runaway: 150 tool calls with no intervening user message",
			Evidence:    "150 tool calls without a user message 09:00-09:40",
			Title:       "[friction/pattern] " + sessionID + ": iteration runaway",
			Fingerprint: "fl1:cc", Seq: 2,
		},
	}
	return findings
}

// InsertMessages is a helper that inserts messages and fails
// the test on error.
func InsertMessages(tb testing.TB, d *db.DB, msgs ...db.Message) {
	tb.Helper()
	require.NoError(tb, d.InsertMessages(tb.Context(), msgs), "insertMessages")
}

func InsertSession(
	tb testing.TB, d *db.DB, id, project string,
	opts ...func(*db.Session),
) {
	tb.Helper()
	s := db.Session{
		ID:           id,
		Project:      project,
		Machine:      DefaultMachine,
		Agent:        DefaultAgent,
		MessageCount: 1,
	}
	for _, opt := range opts {
		opt(&s)
	}
	require.NoError(tb, d.UpsertSession(tb.Context(), s), "insertSession %s", id)
}

func LegacyPageFile(rollout string) *string {
	p := "/sessions/rollout-2026-09-25T12-00-00-" + LegacyThread + "_" + rollout + ".jsonl"
	return &p
}

const LegacyRoll1 = "22222222-2222-4222-8222-222222222222"

const LegacyThread = "11111111-1111-4111-8111-111111111111"

func MessageCountWrite(id string, count int) db.SessionBatchWrite {
	messages := make([]db.Message, count)
	for i := range messages {
		content := fmt.Sprintf("message-%03d", i)
		messages[i] = db.Message{
			SessionID:     id,
			Ordinal:       i,
			Role:          "user",
			Content:       content,
			ContentLength: len(content),
			Timestamp:     time.Unix(int64(i), 0).UTC().Format(time.RFC3339),
		}
	}
	return db.SessionBatchWrite{
		Session: db.Session{
			ID: id, Project: "project", Machine: DefaultMachine,
			Agent: "claude", MessageCount: count, UserMessageCount: count,
		},
		Messages:        messages,
		DataVersion:     db.CurrentDataVersion(),
		ReplaceMessages: true,
	}
}

// Ptr returns a pointer to v.
func Ptr[T any](v T) *T { return new(v) }

func ReplaceSessionFriction(
	ctx context.Context, d *db.DB, sessionID string,
	findings []db.FrictionFinding, rulesVersion, hash string,
) error {
	return d.UpdateSessionSignals(ctx, sessionID, db.SessionSignalUpdate{
		Friction: &db.SessionFrictionUpdate{
			Findings: findings, RulesVersion: rulesVersion, Hash: hash,
		},
	})
}

// SavedTouchLabels returns the final touch label of each call with evidence,
// keyed by message ordinal.
func SavedTouchLabels(t *testing.T, d *db.DB, sessionID string) map[int]string {
	t.Helper()
	rows, err := d.Reader().QueryContext(t.Context(), `SELECT m.ordinal,COALESCE(t.tool_use_id,''),t.tool_name,COALESCE(t.input_json,''),COALESCE(t.file_path,''),t.repository_touches FROM tool_calls t JOIN messages m ON m.id=t.message_id WHERE t.session_id=? AND t.repository_touches IS NOT NULL`, sessionID)
	require.NoError(t, err)
	defer rows.Close()
	labels := map[int]string{}
	for rows.Next() {
		var ordinal int
		var call db.ToolCall
		var raw string
		require.NoError(t, rows.Scan(&ordinal, &call.ToolUseID, &call.ToolName, &call.InputJSON, &call.FilePath, &raw))
		refs, err := db.DecodeRepositoryTouches(raw)
		require.NoError(t, err)
		if len(refs) > 0 {
			labels[ordinal] = refs[len(refs)-1].DisplayLabel
		}
	}
	require.NoError(t, rows.Err())
	return labels
}

func TempDBPath(t *testing.T, name string) string {
	t.Helper()
	return filepath.Join(t.TempDir(), name)
}

// TestTouch returns a valid catalog-safe reference for a remote repository.
func TestTouch(name string) []export.ProjectReference {
	digest := sha256.Sum256([]byte(name))
	key := hex.EncodeToString(digest[:])
	return []export.ProjectReference{{DisplayLabel: name, Resolution: export.ProjectResolutionResolved, Identity: &export.ProjectIdentity{Key: "p1:sha256:" + key, RepositoryKey: "repo1:sha256:" + key, Kind: export.ProjectKindGitRemote, NormalizedRemote: "example.com/" + name}}}
}

// Timestamp constants for test data.
const TsZero = "2024-01-01T00:00:00Z"

// UserMsg creates a user message with the given content.
func UserMsg(sid string, ordinal int, content string) db.Message {
	return db.Message{
		SessionID:     sid,
		Ordinal:       ordinal,
		Role:          "user",
		Content:       content,
		ContentLength: len(content),
		Timestamp:     TsZero,
	}
}
