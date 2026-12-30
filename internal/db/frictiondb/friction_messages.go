package frictiondb

import (
	"context"
	"database/sql"
	"fmt"

	"go.kenn.io/agentsview/internal/db"
)

// The friction review budget bounds the memory one review holds, and how long
// it holds the sync lock. Detectors are linear: a 66,000-row, 39 MiB session
// loads and reviews in about 0.4s with a 164 MiB heap peak. Raising a limit
// needs a friction.RulesVersion bump so sessions already skipped are reviewed.
// Variables so tests can cross it with little data.
var (
	frictionMaxRows  = 100_000
	FrictionMaxBytes = 128 << 20
)

// FrictionInputFits applies the friction review budget to loaded rows:
// 100,000 message, tool-call and result-event rows and 128 MiB of their text.
// Every friction path checks it, so a session is reviewed or settled empty
// the same way whether sync, backfill or hosted ingest sees it.
func FrictionInputFits(msgs []db.Message) bool {
	rows, bytes := 0, 0
	for _, m := range msgs {
		rows++
		bytes += len(m.Content) + len(m.ThinkingText)
		for _, tc := range m.ToolCalls {
			rows++
			// Count the summary as storage keeps it, so a restored copy of a
			// sole result event is not counted twice.
			bytes += len(tc.InputJSON) + len(db.DedupToolCallResultSummary(tc.ResultContent, tc.ResultEvents))
			for _, ev := range tc.ResultEvents {
				rows++
				bytes += len(ev.Content)
			}
		}
		if rows > frictionMaxRows || bytes > FrictionMaxBytes {
			return false
		}
	}
	return true
}

// GetFrictionMessages loads a complete transcript only when it fits the
// friction budget. Oversized sessions return ok=false without loading text.
func (store *Friction) GetFrictionMessages(ctx context.Context, sessionID string) (msgs []db.Message, ok bool, err error) {
	tx, err := store.Reader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = tx.Rollback() }()
	// Check and hydrate the same snapshot so concurrent appends cannot exceed the budget.
	ok, err = frictionInputWithinBudget(ctx, tx, sessionID)
	if err != nil || !ok {
		return nil, false, err
	}
	store.MessagesLoads.Add(1)
	msgs, err = db.AllMessagesWithQuerier(ctx, tx, sessionID, db.SelectTranscriptMessageCols)
	if err != nil {
		return nil, false, err
	}
	return msgs, true, nil
}

// frictionInputWithinBudget is FrictionInputFits measured in SQL, so an
// oversized transcript is rejected without loading its text.
func frictionInputWithinBudget(ctx context.Context, tx *sql.Tx, sessionID string) (bool, error) {
	remainingRows, remainingBytes := frictionMaxRows, FrictionMaxBytes
	// octet_length reads SQLite record metadata without loading TEXT payloads.
	for _, table := range []struct{ name, length string }{
		{"messages", "octet_length(content) + octet_length(thinking_text)"},
		{"tool_calls", "COALESCE(octet_length(input_json), 0) + COALESCE(octet_length(result_content), 0)"},
		{"tool_result_events", "octet_length(content)"},
	} {
		var rows, bytes int
		query := "SELECT count(*), COALESCE(sum(n), 0) FROM (SELECT " + table.length + " AS n FROM " + table.name + " WHERE session_id = ? LIMIT ?)"
		if err := tx.QueryRowContext(ctx, query, sessionID, remainingRows+1).Scan(&rows, &bytes); err != nil {
			return false, fmt.Errorf("checking friction input size: %w", err)
		}
		remainingRows -= rows
		remainingBytes -= bytes
		if remainingRows < 0 || remainingBytes < 0 {
			return false, nil
		}
	}
	return true, nil
}
