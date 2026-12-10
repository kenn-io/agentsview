// Package t3code reads T3 Code's own database to map one of its threads to
// the agent session that ran in it. Nothing is stored: each lookup reads the
// live database.
package t3code

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"os"
	"strings"

	"go.kenn.io/agentsview/internal/parser"
)

const busyTimeoutMS = 3000

func linkThread(input string) string {
	if !strings.Contains(input, "://") {
		return ""
	}
	u, err := url.Parse(input)
	if err != nil {
		return ""
	}
	parts := strings.Split(strings.Trim(u.EscapedPath(), "/"), "/")
	if len(parts) != 3 || parts[0] != "threads" || parts[1] == "" || parts[2] == "" {
		return ""
	}
	thread, err := url.PathUnescape(parts[2])
	if err != nil {
		return ""
	}
	return thread
}

// ThreadID returns the thread segment of a T3 link, unescaped once, or the
// trimmed input when it isn't a link.
func ThreadID(input string) string {
	input = strings.TrimSpace(input)
	if thread := linkThread(input); thread != "" {
		return thread
	}
	return input
}

// NativeSession returns the agent's own session ID for the thread named by
// input (a link or a thread ID): the newest run's native ID for a
// provider thread, or `agent-<task ID>` for a Claude subagent thread. A missing
// database, missing table, or unknown thread returns "" with no error; every
// other read error is returned.
func NativeSession(ctx context.Context, statePath, input string) (string, error) {
	if statePath == "" {
		return "", nil
	}
	if _, err := os.Stat(statePath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", nil
		}
		return "", err
	}
	thread := ThreadID(input)
	if thread == "" {
		return "", nil
	}
	db, err := parser.OpenSQLiteReadOnly(statePath, busyTimeoutMS)
	if err != nil {
		return "", err
	}
	defer db.Close()
	// T3 creates both tables in one migration; a database without them predates
	// orchestration v2.
	var exists bool
	if err := db.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'orchestration_v2_projection_provider_threads')`,
	).Scan(&exists); err != nil || !exists {
		return "", err
	}
	// A resumed thread has one row per run; the highest ordinal is the newest.
	// SQLite sorts NULL lowest, so a NULL ordinal comes last under DESC. The
	// newest run is chosen before its native ID is read: if it has none yet,
	// the thread misses rather than opening an older run.
	native, err := queryNative(ctx, db, `
		SELECT json_extract(payload_json, '$.nativeThreadRef.nativeId')
		FROM orchestration_v2_projection_provider_threads
		WHERE thread_id = ?
		ORDER BY last_run_ordinal DESC
		LIMIT 1`, thread)
	if native != "" || err != nil {
		return native, err
	}
	// A Claude subagent thread has no provider-thread row; Claude names its
	// transcript after the task ID. The provider column holds the instance ID,
	// which a custom instance renames, so the driver comes from the task ref.
	return queryNative(ctx, db, `
		SELECT 'agent-' || json_extract(payload_json, '$.nativeTaskRef.nativeId')
		FROM orchestration_v2_projection_subagents
		WHERE child_thread_id = ?
			AND json_extract(payload_json, '$.nativeTaskRef.driver') = 'claudeAgent'
			AND origin = 'provider_native'
			AND json_extract(payload_json, '$.nativeTaskRef.nativeId') IS NOT NULL
		LIMIT 1`, thread)
}

// queryNative returns the single string column of query for thread.
func queryNative(ctx context.Context, db *sql.DB, query, thread string) (string, error) {
	var native sql.NullString
	err := db.QueryRowContext(ctx, query, thread).Scan(&native)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return native.String, nil
}
