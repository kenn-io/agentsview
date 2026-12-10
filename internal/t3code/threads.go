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

// IsLink reports whether input is a T3 Code thread link, `…/threads/{install}/{thread}`.
// T3 can be self-hosted, so any host matches.
func IsLink(input string) bool {
	return linkThread(strings.TrimSpace(input)) != ""
}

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

// LatestSession returns the agent's own session ID for the latest run of the
// thread named by input (a link or a thread ID). A missing database, missing
// table, or unknown thread reports false with no error.
func LatestSession(
	ctx context.Context, statePath, input string,
) (string, bool, error) {
	if statePath == "" {
		return "", false, nil
	}
	if _, err := os.Stat(statePath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", false, nil
		}
		return "", false, err
	}
	thread := ThreadID(input)
	if thread == "" {
		return "", false, nil
	}
	db, err := parser.OpenSQLiteReadOnly(statePath, busyTimeoutMS)
	if err != nil {
		return "", false, err
	}
	defer db.Close()
	// The newest run decides: when it has no native session ID yet, report
	// not found rather than opening an older resume.
	var native sql.NullString
	err = db.QueryRowContext(ctx, `
		SELECT json_extract(payload_json, '$.nativeThreadRef.nativeId')
		FROM orchestration_v2_projection_provider_threads
		WHERE thread_id = ?
		ORDER BY last_run_ordinal DESC, updated_at DESC
		LIMIT 1`, thread).Scan(&native)
	if errors.Is(err, sql.ErrNoRows) || (err != nil && strings.Contains(err.Error(), "no such table")) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return native.String, native.Valid && native.String != "", nil
}
