package db

import (
	"context"
	"database/sql"
	"fmt"

	corerecall "go.kenn.io/agentsview/internal/recall"
)

type RecallQueryRower interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func ClampRecallVectorCandidates(k, ceiling int) int {
	if ceiling <= 0 || k <= ceiling {
		return k
	}
	return ceiling
}

// ExtractTimeLayout matches the strftime('%Y-%m-%dT%H:%M:%fZ') format the
// schema stamps into session and progress timestamps, so cutoffs formatted
// with it compare correctly as strings.
const ExtractTimeLayout = "2006-01-02T15:04:05.000Z"

type ExtractProjectScope struct {
	Include, Exclude []string
}

func (db *DB) ExtractProjectScope() ExtractProjectScope {
	if scope := db.ExtractProjects.Load(); scope != nil {
		return *scope
	}
	return ExtractProjectScope{}
}

// ExtractProjectAllowed applies the same exact label matching as replica push.
func (db *DB) ExtractProjectAllowed(project string) bool {
	scope := db.ExtractProjectScope()
	return ProjectMatchesPushScope(project, scope.Include, scope.Exclude)
}

func NullableStringEqual(stored sql.NullString, expected *string) bool {
	if !stored.Valid || expected == nil {
		return !stored.Valid && expected == nil
	}
	return stored.String == *expected
}

// retractExtractSessionOutputTx is for a session the caller already knows is
// ineligible. Seek its entries directly instead of walking all generations.
func retractExtractSessionOutputTx(ctx context.Context, tx *sql.Tx, sessionID string) error {
	_, _, err := RetractExtractOutputTx(ctx, tx,
		"recall_entries INDEXED BY idx_recall_entries_source_session", "?", sessionID)
	return err
}

func RetractExtractOutputTx(
	ctx context.Context, tx *sql.Tx, entryTable, sessionIDs string, args ...any,
) (int, int, error) {
	entryArgs := make([]any, 0, len(args)+1)
	entryArgs = append(entryArgs, corerecall.ReviewStateUnreviewedAuto)
	entryArgs = append(entryArgs, args...)
	result, err := tx.ExecContext(ctx, `
		DELETE FROM `+entryTable+`
		WHERE review_state = ?
		  AND source_run_id IN
		      (SELECT fingerprint FROM recall_extract_generations)
		  AND source_session_id IN (`+sessionIDs+`)`, entryArgs...)
	if err != nil {
		return 0, 0, fmt.Errorf("deleting ineligible entries: %w", err)
	}
	entriesDeleted, err := result.RowsAffected()
	if err != nil {
		return 0, 0, fmt.Errorf("counting reconciled entries: %w", err)
	}
	result, err = tx.ExecContext(ctx, `
		DELETE FROM recall_extract_progress
		WHERE session_id IN (`+sessionIDs+`)`, args...)
	if err != nil {
		return 0, 0, fmt.Errorf("removing ineligible progress rows: %w", err)
	}
	rowsRemoved, err := result.RowsAffected()
	if err != nil {
		return 0, 0, fmt.Errorf("counting reconciled progress rows: %w", err)
	}
	return int(rowsRemoved), int(entriesDeleted), nil
}

func ValidateRecallImportPlaceholderSessionStateWithQueryer(
	ctx context.Context,
	queryer SessionExportQuerier,
	sessionID string,
) error {
	var excluded bool
	if err := queryer.QueryRowContext(ctx, sessionExcludedQuery, sessionID).Scan(&excluded); err != nil {
		return fmt.Errorf("checking excluded session %s: %w", sessionID, err)
	}
	if excluded {
		return ErrSessionExcluded
	}
	var trashed bool
	if err := queryer.QueryRowContext(ctx, sessionTrashedQuery, sessionID).Scan(&trashed); err != nil {
		return fmt.Errorf("checking trashed session %s: %w", sessionID, err)
	}
	if trashed {
		return ErrSessionTrashed
	}
	return nil
}
