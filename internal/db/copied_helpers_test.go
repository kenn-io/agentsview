package db

// Tests in package db cannot import coretest, so they use these helpers. Each
// one goes away when the last test that uses it moves to package db_test.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/export"
)

const (
	defaultMachine = "local"
	defaultAgent   = "claude"
	tsZero         = "2024-01-01T00:00:00Z"
	tsZeroS1       = "2024-01-01T00:00:01Z"
	tsZeroS2       = "2024-01-01T00:00:02Z"
	tsHour1        = "2024-01-01T01:00:00Z"
	tsMidYear      = "2024-06-01T10:00:00Z"
)

var (
	testDBTemplateOnce sync.Once
	testDBTemplatePath string
	testDBTemplateDir  string
	errTestDBTemplate  error
)

func callUpdateSessionIncrementalCompat(
	t *testing.T,
	d *DB,
	id string,
	endedAt *string,
	msgCount, userMsgCount int,
	fileSize, fileMtime int64,
	nextOrdinal int,
	lastEntryUUID string,
	totalOutputTokens, peakContextTokens int,
	hasTotalOutputTokens, hasPeakContextTokens bool,
) error {
	t.Helper()
	return d.UpdateSessionIncremental(t.Context(), id, IncrementalSessionUpdate{
		EndedAt:              endedAt,
		MsgCount:             msgCount,
		UserMsgCount:         userMsgCount,
		FileSize:             fileSize,
		FileMtime:            fileMtime,
		NextOrdinal:          nextOrdinal,
		LastEntryUUID:        lastEntryUUID,
		TotalOutputTokens:    totalOutputTokens,
		PeakContextTokens:    peakContextTokens,
		HasTotalOutputTokens: hasTotalOutputTokens,
		HasPeakContextTokens: hasPeakContextTokens,
	})
}

// requireNoError fails the test if err is not nil. Wraps testify's
// require.NoError to preserve the legacy helper signature used throughout
// the package.
func requireNoError(t *testing.T, err error, msg string) {
	t.Helper()
	require.NoError(t, err, msg)
}

// requireErrContains fails if err is nil or doesn't contain
// substr.
func requireErrContains(
	t *testing.T, err error, substr string,
) {
	t.Helper()
	require.Error(t, err, "expected error, got nil")
	assert.Contains(t, err.Error(), substr,
		"error %q does not contain %q", err.Error(), substr)
}

func testDB(tb testing.TB) *DB {
	tb.Helper()
	routeBenchmarkLogs(tb)
	dir := tb.TempDir()
	path := filepath.Join(dir, "test.db")
	d, err := openCopiedTestDB(tb, path)
	require.NoError(tb, err, "opening test db")
	tb.Cleanup(func() { require.NoError(tb, d.Close()) })
	return d
}

// routeBenchmarkLogs sends the package's global log output through the
// benchmark's own output for its duration. go test prints a benchmark's
// name before the timed loop and its numbers after, so a log line
// written straight to stderr in between (the slow InsertMessages
// warning during fixture seeding on a busy runner) splits the result
// line and the bench gate rejects the capture. Output written through
// b.Output is printed after the result line instead. Tests are left
// alone: parallel tests share the one global logger, so a per-test swap
// could point it at a test that has already finished.
func routeBenchmarkLogs(tb testing.TB) {
	tb.Helper()
	b, ok := tb.(*testing.B)
	if !ok {
		return
	}
	prev := log.Writer()
	log.SetOutput(b.Output())
	b.Cleanup(func() { log.SetOutput(prev) })
}

func testDBAtPath(t *testing.T, path, label string) *DB {
	t.Helper()
	d, err := openCopiedTestDB(t, path)
	require.NoError(t, err, "opening %s", label)
	return d
}

func openCopiedTestDB(tb testing.TB, path string) (*DB, error) {
	tb.Helper()
	return openTestDBWithTemplate(tb, path, func(dst string) error {
		return copyTestDBTemplate(tb, dst)
	})
}

func openTestDBWithTemplate(
	tb testing.TB, path string, copyTemplate func(string) error,
) (*DB, error) {
	tb.Helper()
	if err := copyTemplate(path); err != nil {
		// The shared template is only a setup-cost optimization.
		// Never let a template failure poison every test in the
		// binary; build this database from scratch instead.
		tb.Logf("db test: template unavailable, creating %s from scratch: %v",
			path, err)
		for _, suffix := range []string{"", "-wal", "-shm"} {
			_ = os.Remove(path + suffix)
		}
		return Open(tb.Context(), path)
	}
	return OpenPreparedTestDB(path)
}

func copyTestDBTemplate(tb testing.TB, dst string) error {
	tb.Helper()
	testDBTemplateOnce.Do(func() {
		testDBTemplateDir = filepath.Join(filepath.Dir(os.Getenv("CACHE_DIRECTORY")), "db-template")
		errTestDBTemplate = os.MkdirAll(testDBTemplateDir, 0o700)
		if errTestDBTemplate != nil {
			errTestDBTemplate = fmt.Errorf(
				"creating db template dir: %w",
				errTestDBTemplate,
			)
			return
		}

		testDBTemplatePath = filepath.Join(testDBTemplateDir, "test.db")
		var template *DB
		template, errTestDBTemplate = Open(tb.Context(), testDBTemplatePath)
		if errTestDBTemplate != nil {
			errTestDBTemplate = fmt.Errorf(
				"opening db template: %w",
				errTestDBTemplate,
			)
			return
		}
		// Checkpointing keeps the copied template compact, but it
		// is best-effort: the copy below carries the -wal/-shm
		// files along, so a checkpoint that cannot finish in time
		// (slow Windows CI runners) must not fail the build. The
		// timeout is generous because this runs once per binary.
		ctx, cancel := context.WithTimeout(
			tb.Context(), 30*time.Second,
		)
		defer cancel()
		if err := template.CheckpointWALTruncate(ctx); err != nil {
			tb.Logf("db test: template wal checkpoint failed, copying wal as-is: %v",
				err)
		}
		if err := template.Close(); err != nil && errTestDBTemplate == nil {
			errTestDBTemplate = fmt.Errorf(
				"closing db template: %w",
				err,
			)
		}
	})
	if errTestDBTemplate != nil {
		return errTestDBTemplate
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return fmt.Errorf("creating test db dir: %w", err)
	}
	for _, suffix := range []string{"", "-wal", "-shm"} {
		if err := copyTemplateDBFile(
			testDBTemplatePath+suffix,
			dst+suffix,
			suffix == "",
		); err != nil {
			return err
		}
	}
	return nil
}

func copyTemplateDBFile(src, dst string, required bool) error {
	data, err := os.ReadFile(src)
	if err != nil {
		if !required && errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("reading test db template %s: %w", src, err)
	}
	if err := os.WriteFile(dst, data, 0o600); err != nil {
		return fmt.Errorf("writing test db copy %s: %w", dst, err)
	}
	return nil
}

// Ptr returns a pointer to v.
func Ptr[T any](v T) *T { return new(v) }

func insertSession(
	tb testing.TB, d *DB, id, project string,
	opts ...func(*Session),
) {
	tb.Helper()
	s := Session{
		ID:           id,
		Project:      project,
		Machine:      defaultMachine,
		Agent:        defaultAgent,
		MessageCount: 1,
	}
	for _, opt := range opts {
		opt(&s)
	}
	require.NoError(tb, d.UpsertSession(tb.Context(), s), "insertSession %s", id)
}

// insertMessages is a helper that inserts messages and fails
// the test on error.
func insertMessages(tb testing.TB, d *DB, msgs ...Message) {
	tb.Helper()
	require.NoError(tb, d.InsertMessages(tb.Context(), msgs), "insertMessages")
}

// userMsg creates a user message with the given content.
func userMsg(sid string, ordinal int, content string) Message {
	return Message{
		SessionID:     sid,
		Ordinal:       ordinal,
		Role:          "user",
		Content:       content,
		ContentLength: len(content),
		Timestamp:     tsZero,
	}
}

// asstMsg creates an assistant message with the given content.
func asstMsg(sid string, ordinal int, content string) Message {
	return Message{
		SessionID:     sid,
		Ordinal:       ordinal,
		Role:          "assistant",
		Content:       content,
		ContentLength: len(content),
		Timestamp:     tsZero,
	}
}

// userMsgAt creates a user message with the given content and
// timestamp.
func userMsgAt(
	sid string, ordinal int, content, ts string,
) Message {
	m := userMsg(sid, ordinal, content)
	m.Timestamp = ts
	return m
}

// asstMsgAt creates an assistant message with the given content
// and timestamp.
func asstMsgAt(
	sid string, ordinal int, content, ts string,
) Message {
	m := asstMsg(sid, ordinal, content)
	m.Timestamp = ts
	return m
}

// requireFTS skips the test if FTS is not available.
func requireFTS(tb testing.TB, d *DB) {
	tb.Helper()
	if !d.HasFTS(tb.Context()) {
		tb.Skip("no FTS support")
	}
}

// requireSessionExists asserts that a session exists and returns it.
func requireSessionExists(t *testing.T, d *DB, id string) *Session {
	t.Helper()
	s, err := d.GetSession(t.Context(), id)
	require.NoError(t, err, "GetSession %q", id)
	require.NotNil(t, s, "session %q should exist", id)
	return s
}

// seedSessionWithMessage inserts a session and one user message (ordinal 0)
// into d. The inserted message gets the next auto-assigned integer id.
func seedSessionWithMessage(t *testing.T, d *DB, sessionID string) {
	t.Helper()
	insertSession(t, d, sessionID, "proj")
	insertMessages(t, d, userMsg(sessionID, 0, "hello"))
}

// testTouch returns a valid catalog-safe reference for a remote repository.
func testTouch(name string) []export.ProjectReference {
	digest := sha256.Sum256([]byte(name))
	key := hex.EncodeToString(digest[:])
	return []export.ProjectReference{{DisplayLabel: name, Resolution: export.ProjectResolutionResolved, Identity: &export.ProjectIdentity{Key: "p1:sha256:" + key, RepositoryKey: "repo1:sha256:" + key, Kind: export.ProjectKindGitRemote, NormalizedRemote: "example.com/" + name}}}
}

// savedTouchLabels returns the final touch label of each call with evidence,
// keyed by message ordinal.
func savedTouchLabels(t *testing.T, d *DB, sessionID string) map[int]string {
	t.Helper()
	rows, err := d.Reader().QueryContext(t.Context(), `SELECT m.ordinal,COALESCE(t.tool_use_id,''),t.tool_name,COALESCE(t.input_json,''),COALESCE(t.file_path,''),t.repository_touches FROM tool_calls t JOIN messages m ON m.id=t.message_id WHERE t.session_id=? AND t.repository_touches IS NOT NULL`, sessionID)
	require.NoError(t, err)
	defer rows.Close()
	labels := map[int]string{}
	for rows.Next() {
		var ordinal int
		var call ToolCall
		var raw string
		require.NoError(t, rows.Scan(&ordinal, &call.ToolUseID, &call.ToolName, &call.InputJSON, &call.FilePath, &raw))
		refs, err := DecodeRepositoryTouches(raw)
		require.NoError(t, err)
		if len(refs) > 0 {
			labels[ordinal] = refs[len(refs)-1].DisplayLabel
		}
	}
	require.NoError(t, rows.Err())
	return labels
}

func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var output bytes.Buffer
	previousWriter := log.Writer()
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(previousWriter) })
	return &output
}
