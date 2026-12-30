package annotationdb

import (
	"context"
	"database/sql"
	"fmt"

	"go.kenn.io/agentsview/internal/db"
)

// ReplaceSessionSecretFindings atomically replaces all secret findings for a
// session and updates the summary columns on the sessions row.
func (store *Annotation) ReplaceSessionSecretFindings(ctx context.Context,
	sessionID string, findings []db.SecretFinding, leakCount int, rulesVersion string,
) error {
	_, err := store.replaceSessionSecretFindings(
		ctx, sessionID, findings, leakCount, rulesVersion, nil, false)
	return err
}

// ReplaceSessionSecretFindingsAtRevision is ReplaceSessionSecretFindings for
// a scan that read the transcript at revision. It saves nothing and returns
// false when the transcript has changed since, so a session re-uploaded
// mid-scan is not marked scanned from its old text; a later scan retries.
func (store *Annotation) ReplaceSessionSecretFindingsAtRevision(ctx context.Context,
	sessionID string, findings []db.SecretFinding, leakCount int, rulesVersion string,
	revision *string,
) (bool, error) {
	return store.replaceSessionSecretFindings(
		ctx, sessionID, findings, leakCount, rulesVersion, revision, true)
}

func (store *Annotation) replaceSessionSecretFindings(ctx context.Context,
	sessionID string, findings []db.SecretFinding, leakCount int, rulesVersion string,
	revision *string, guarded bool,
) (bool, error) {
	store.Mu.Lock()
	defer store.Mu.Unlock()

	tx, err := store.Writer().Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("beginning tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if guarded {
		var current sql.NullString
		if err := tx.QueryRowContext(ctx,
			"SELECT transcript_revision FROM sessions WHERE id = ?", sessionID,
		).Scan(&current); err != nil {
			return false, fmt.Errorf("reading transcript revision for %s: %w", sessionID, err)
		}
		if !db.NullableStringEqual(current, revision) {
			return false, nil
		}
	}
	if store.UsageOnlyStorage() {
		err = db.SettleUsageOnlySignalsTx(tx, sessionID)
	} else {
		err = db.ReplaceSecretFindingsTx(
			tx, sessionID, findings, leakCount, rulesVersion,
		)
	}
	if err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// SecretFindingSource returns the full source text a finding was detected in,
// reconstructed via GetAllMessages so the stored MatchStart/MatchEnd offsets
// remain valid. ok is false when the coordinates no longer resolve (the source
// was changed or removed), which --reveal treats as "source changed".
func (store *Annotation) SecretFindingSource(
	ctx context.Context, f db.SecretFinding,
) (string, bool, error) {
	msgs, err := store.GetAllMessages(ctx, f.SessionID)
	if err != nil {
		return "", false, err
	}
	text, ok := FindingSourceFromMessages(msgs, f)
	return text, ok, nil
}

// FindingSourceFromMessages returns the source text that finding f points at,
// reconstructed from msgs exactly as the scanner saw it. ok is false when the
// coordinates no longer resolve. Shared by the SQLite and PostgreSQL stores so
// the --reveal re-validation path stays identical.
func FindingSourceFromMessages(msgs []db.Message, f db.SecretFinding) (string, bool) {
	msg := findMessageByOrdinal(msgs, f.MessageOrdinal)
	if msg == nil {
		return "", false
	}
	if f.LocationKind == "message" {
		return msg.Content, true
	}
	text, ok := toolCallSource(msg.ToolCalls, f)
	return text, ok
}

func findMessageByOrdinal(msgs []db.Message, ordinal int) *db.Message {
	for i := range msgs {
		if msgs[i].Ordinal == ordinal {
			return &msgs[i]
		}
	}
	return nil
}

func toolCallAt(calls []db.ToolCall, idx *int) (db.ToolCall, bool) {
	if idx == nil {
		return db.ToolCall{}, false
	}
	tc := db.FindToolCallByIndex(calls, *idx)
	if tc == nil {
		return db.ToolCall{}, false
	}
	return *tc, true
}

func toolCallSource(calls []db.ToolCall, f db.SecretFinding) (string, bool) {
	tc, ok := toolCallAt(calls, f.CallIndex)
	if !ok {
		return "", false
	}
	switch f.LocationKind {
	case "tool_input":
		return tc.InputJSON, true
	case "tool_result":
		if len(tc.ResultEvents) > 0 {
			return "", false
		}
		return tc.ResultContent, true
	case "tool_result_event":
		return resultEventContent(tc.ResultEvents, f.EventIndex)
	}
	return "", false
}

func resultEventContent(events []db.ToolResultEvent, idx *int) (string, bool) {
	if idx == nil {
		return "", false
	}
	for _, ev := range events {
		if ev.EventIndex == *idx {
			return ev.Content, true
		}
	}
	return "", false
}

// SessionSecretFindings returns all secret findings for a session ordered by
// natural position (ordinal, start offset, match index).
func (store *Annotation) SessionSecretFindings(
	ctx context.Context, sessionID string,
) ([]db.SecretFinding, error) {
	return db.SessionSecretFindingsWithQuerier(ctx, store.Reader(), sessionID)
}
