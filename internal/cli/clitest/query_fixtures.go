package clitest

import (
	"database/sql"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.kenn.io/agentsview/internal/archivedb"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser/codex"
)

// ExportFakeAWSKey is an obviously fake AWS access key ID, split so this file
// does not hold the whole token.
const ExportFakeAWSKey = "AKIA" + "7QHWN2DKR4FYPLJM"

func InitGitRepoOnBranch(t *testing.T, branch string) string {
	t.Helper()
	dir := t.TempDir()
	RunGit(t, dir, "init")
	RunGit(t, dir, "checkout", "-b", branch)
	return dir
}

func RunGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %s: %s", strings.Join(args, " "), string(out))
}

func ClearSavedRemoteEnv(t *testing.T) {
	t.Helper()
	// An explicitly empty remote URL disables the config file target.
	t.Setenv("AGENTSVIEW_REMOTE_URL", "")
	require.NoError(t, os.Unsetenv("AGENTSVIEW_REMOTE_URL"))
	for _, name := range []string{
		"AGENTSVIEW_REMOTE_TOKEN_FILE", "AGENTSVIEW_SERVER_TOKEN",
		"AGENTSVIEW_MEMORY_MODE", "AGENTSVIEW_MEMORY_SERVER", "AGENTSVIEW_MEMORY_SERVER_TOKEN_FILE",
		"AGENTSVIEW_MEMORY_PG", "AGENTSVIEW_MEMORY_TARGET",
	} {
		t.Setenv(name, "")
	}
}

func CountingHub(t *testing.T, handler http.HandlerFunc) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if handler != nil {
			handler(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

func NewSessionRetryLog(t *testing.T, home string) *sql.DB {
	t.Helper()
	store, err := sql.Open("sqlite3", filepath.Join(home, codex.CodexRetryLogFilename))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	_, err = store.ExecContext(t.Context(), `CREATE TABLE logs (id INTEGER PRIMARY KEY, ts INTEGER, ts_nanos INTEGER,
		level TEXT, target TEXT, feedback_log_body TEXT, thread_id TEXT)`)
	require.NoError(t, err)
	return store
}

func WriteSessionRetryWarning(t *testing.T, store *sql.DB, thread, turn, reason string, at time.Time) {
	t.Helper()
	body := `turn{turn.id="` + turn + `"}: stream disconnected - retrying sampling request (1/5 in 183ms)... retries=1 max_retries=5 sampling_error=` + reason
	_, err := store.ExecContext(t.Context(), `INSERT INTO logs (ts, ts_nanos, level, target, feedback_log_body, thread_id)
		VALUES (?, 1, 'WARN', 'codex_core::responses_retry', ?, ?)`, at.Unix(), body, thread)
	require.NoError(t, err)
}

// DecodeCLIJSON unmarshals CLI stdout into T, failing the test with the
// raw output when the bytes are not valid JSON. Centralizes the
// "stdout should be valid JSON" diagnostic used across the CLI tests.
func DecodeCLIJSON[T any](t *testing.T, out string) T {
	t.Helper()
	var got T
	require.NoError(t, json.Unmarshal([]byte(out), &got),
		"stdout should be valid JSON: %q", out)
	return got
}

// CLISessionList mirrors the JSON shape emitted by `session list`. Unused
// fields stay at their zero value, so tests that only inspect Sessions or
// NextCursor can decode into the same type.
type CLISessionList struct {
	Sessions   []map[string]any `json:"sessions"`
	NextCursor string           `json:"next_cursor"`
	Total      int              `json:"total"`
}

// SeedUsageSession upserts a session carrying total-output-token data so
// the offline `session usage` path has something to report.
func SeedUsageSession(
	t *testing.T, d *archivedb.DB, id, project, agent string, outputTokens int,
) {
	t.Helper()
	RecordFixtureInstallation(t, d)
	require.NoError(t, d.UpsertSession(t.Context(), db.Session{
		ID:                   id,
		Project:              project,
		Machine:              "usage-host",
		Agent:                agent,
		MessageCount:         2,
		UserMessageCount:     2,
		TotalOutputTokens:    outputTokens,
		HasTotalOutputTokens: true,
	}))
}

func IsolateDirectCLISources(t *testing.T) {
	t.Helper()
	IsolateCLISources(t, t.TempDir())
}
