// Package t3test builds synthetic T3 Code state databases for tests.
package t3test

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/require"
)

// Row is one provider-thread run in the synthetic database.
type Row struct {
	ThreadID    string
	Ordinal     int
	NullOrdinal bool
	UpdatedAt   string
	NativeID    string
	NoNativeID  bool
	// Payload replaces the generated payload_json when set.
	Payload string
}

// Subagent is one subagent row; ChildThreadID is the thread T3 shows for it.
// Provider is the provider instance ID, which may differ from Driver.
type Subagent struct {
	ChildThreadID string
	Driver        string
	Provider      string
	Origin        string
	TaskID        string
	// Payload replaces the generated payload_json when set.
	Payload string
}

// Write creates `<home>/userdata/statev2.sqlite` holding rows and returns its path.
// The columns mirror T3's own: thread_id and last_run_ordinal are nullable.
func Write(tb testing.TB, home string, rows ...Row) string {
	tb.Helper()
	path := filepath.Join(home, "userdata", "statev2.sqlite")
	require.NoError(tb, os.MkdirAll(filepath.Dir(path), 0o755))
	db, err := sql.Open("sqlite3", path)
	require.NoError(tb, err)
	defer db.Close()
	_, err = db.ExecContext(tb.Context(), `CREATE TABLE orchestration_v2_projection_provider_threads (
		provider_thread_id TEXT PRIMARY KEY,
		thread_id TEXT,
		last_run_ordinal INTEGER,
		updated_at TEXT NOT NULL,
		payload_json TEXT NOT NULL
	);
	CREATE INDEX orchestration_v2_projection_provider_threads_thread_idx
		ON orchestration_v2_projection_provider_threads(thread_id);
	CREATE TABLE orchestration_v2_projection_subagents (
		subagent_id TEXT PRIMARY KEY,
		thread_id TEXT NOT NULL,
		provider TEXT NOT NULL,
		child_thread_id TEXT,
		origin TEXT NOT NULL,
		updated_at TEXT NOT NULL,
		payload_json TEXT NOT NULL
	);
	CREATE INDEX orchestration_v2_projection_subagents_child_thread_idx
		ON orchestration_v2_projection_subagents(child_thread_id)`)
	require.NoError(tb, err)
	for i, r := range rows {
		id, err := json.Marshal(r.NativeID)
		require.NoError(tb, err)
		payload := `{"nativeThreadRef":{"nativeId":` + string(id) + `}}`
		if r.NoNativeID {
			payload = `{}`
		}
		if r.Payload != "" {
			payload = r.Payload
		}
		var ordinal any = r.Ordinal
		if r.NullOrdinal {
			ordinal = nil
		}
		_, err = db.ExecContext(tb.Context(),
			`INSERT INTO orchestration_v2_projection_provider_threads VALUES (?,?,?,?,?)`,
			"pt-"+string(rune('a'+i)), r.ThreadID, ordinal, r.UpdatedAt, payload,
		)
		require.NoError(tb, err)
	}
	return path
}

// AddSubagents inserts subagent rows into the database Write created at path.
func AddSubagents(tb testing.TB, path string, subs ...Subagent) {
	tb.Helper()
	db, err := sql.Open("sqlite3", path)
	require.NoError(tb, err)
	defer db.Close()
	for i, s := range subs {
		if s.Provider == "" {
			s.Provider = s.Driver
		}
		payload := s.Payload
		if payload == "" {
			ref, err := json.Marshal(map[string]map[string]string{
				"nativeTaskRef": {"driver": s.Driver, "nativeId": s.TaskID},
			})
			require.NoError(tb, err)
			payload = string(ref)
		}
		_, err = db.ExecContext(tb.Context(),
			`INSERT INTO orchestration_v2_projection_subagents VALUES (?,?,?,?,?,?,?)`,
			"sub-"+string(rune('a'+i)), "parent-thread", s.Provider, s.ChildThreadID,
			s.Origin, "2026-01-01", payload,
		)
		require.NoError(tb, err)
	}
}

// Walk is the multi-thread fixture shared by the service, server and MCP
// lookup tests. Each Cases entry maps an input to the archived session ID it
// must open; "" means the input must not resolve.
type Walk struct {
	Cases []WalkCase
	// PiPath is the Pi transcript T3 recorded; it holds session PiID.
	PiPath, PiID string
	// Archived lists the session IDs a test must seed for the cases to hit.
	Archived []string
}

// WalkCase is one lookup input and the session it opens.
type WalkCase struct{ Name, Input, Want string }

// WriteWalk sets T3CODE_HOME to home, writes the state database and the Pi
// transcript, and returns the cases. Pi's archived row (PiPath, agent "pi")
// is for the caller to seed, since it needs the caller's DB type.
func WriteWalk(tb testing.TB, home string) Walk {
	tb.Helper()
	tb.Setenv("T3CODE_HOME", home)
	const (
		thread    = "04d9fffc-1111-4222-8333-444455556666"
		native    = "ed025b1d-aaaa-4bbb-8ccc-ddddeeeeffff"
		delegated = "thread:delegated-task:command%3Amcp%3Aabc"
		resumed   = "9f3b1c2d-0000-4000-8000-000000000001"
		subThread = "7c1e2f3a-0000-4000-8000-00000000c1d0"
		task      = "agent-ab0d788a9cd0dc3f1"
		piID      = "pi-real"
	)
	piPath := filepath.Join(home, "pi.jsonl")
	require.NoError(tb, os.WriteFile(piPath, []byte(
		`{"type":"session","id":"`+piID+`","cwd":"/x","timestamp":"2026-01-01T00:00:00Z"}`+"\n"), 0o644))
	path := Write(tb, home,
		Row{ThreadID: thread, Ordinal: 1, UpdatedAt: "2026-01-01", NativeID: native},
		Row{ThreadID: delegated, Ordinal: 1, UpdatedAt: "2026-01-02", NativeID: "older"},
		Row{ThreadID: delegated, Ordinal: 2, UpdatedAt: "2026-01-03", NativeID: resumed},
		Row{ThreadID: "pi-thread", Ordinal: 1, UpdatedAt: "2026-01-01", NativeID: piPath},
		Row{ThreadID: "unarchived", Ordinal: 1, UpdatedAt: "2026-01-01", NativeID: "never-synced"},
	)
	AddSubagents(tb, path, Subagent{
		ChildThreadID: subThread, Driver: "claudeAgent", Origin: "provider_native", TaskID: task[len("agent-"):],
	})
	link := "https://app.t3.codes/threads/56b46e7a-0000-0000-0000-000000000000/"
	return Walk{
		PiPath: piPath, PiID: piID,
		Archived: []string{"antigravity-cli:" + native, "claude:" + resumed, task},
		Cases: []WalkCase{
			{"link", link + thread, "antigravity-cli:" + native},
			{"bare thread", thread, "antigravity-cli:" + native},
			{"resumed delegated", delegated, "claude:" + resumed},
			{"claude subagent", subThread, task},
			{"pi", "pi-thread", "pi:" + piID},
			{"unarchived", "unarchived", ""},
			{"unknown", "unknown-thread", ""},
		},
	}
}
