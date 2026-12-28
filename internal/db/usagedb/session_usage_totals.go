package usagedb

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"fmt"
	"strconv"
	"strings"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/money"
)

// ScanSessionUsageTotal reads one row selected with SessionUsageTotalColumns
// through scan, such as a sql.Rows Scan method.
func ScanSessionUsageTotal(scan func(dest ...any) error) (*db.SessionUsageTotal, error) {
	var t db.SessionUsageTotal
	var cost sql.NullInt64
	var modelsJSON string
	if err := scan(&t.Source, &t.SubagentScope, &cost, &t.Incomplete, &modelsJSON); err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(modelsJSON), &t.Models); err != nil {
		return nil, fmt.Errorf("decoding session total models: %w", err)
	}
	if t.Models == nil {
		t.Models = []db.SessionUsageTotalModel{}
	}
	if cost.Valid {
		t.Cost = &money.Money{Microdollars: cost.Int64}
	}
	return &t, nil
}

// SessionUsageTotalFingerprint renders t as one exact string, "" for nil.
// Push targets compare it to detect a changed total.
func SessionUsageTotalFingerprint(t *db.SessionUsageTotal) (string, error) {
	if t == nil {
		return "", nil
	}
	values, err := db.SessionUsageTotalValues(t)
	if err != nil {
		return "", err
	}
	cost := "-"
	if t.Cost != nil {
		cost = strconv.FormatInt(t.Cost.Microdollars, 10)
	}
	return strings.Join([]string{
		strconv.Quote(t.Source), strconv.Quote(t.SubagentScope), cost,
		strconv.FormatBool(t.Incomplete), values[4].(string),
	}, "|"), nil
}

// ReplaceSessionUsageTotal replaces one session's recorded total. A nil t
// removes it.
func (store *Usage) ReplaceSessionUsageTotal(
	ctx context.Context, sessionID string, t *db.SessionUsageTotal,
) error {
	store.Mu.Lock()
	defer store.Mu.Unlock()

	tx, err := store.Writer().Begin(ctx)
	if err != nil {
		return fmt.Errorf("beginning session total tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := db.CheckSessionPushReservationTx(ctx, tx, sessionID); err != nil {
		return err
	}
	if err := db.ReplaceSessionUsageTotalTx(tx, sessionID, t, true); err != nil {
		return err
	}
	return tx.Commit()
}

// GetSessionUsageTotal returns one session's recorded total, or nil when
// the session has none.
func (store *Usage) GetSessionUsageTotal(
	ctx context.Context, sessionID string,
) (*db.SessionUsageTotal, error) {
	return SessionUsageTotalWithQuerier(ctx, store.Reader(), sessionID)
}

func SessionUsageTotalWithQuerier(
	ctx context.Context, q db.MessageRowsQuerier, sessionID string,
) (*db.SessionUsageTotal, error) {
	rows, err := q.QueryContext(ctx,
		`SELECT `+db.SessionUsageTotalColumns+` FROM session_usage_totals WHERE session_id = ?`,
		sessionID,
	)
	if err != nil {
		return nil, fmt.Errorf("querying session total for %s: %w", sessionID, err)
	}
	defer rows.Close()
	if !rows.Next() {
		return nil, rows.Err()
	}
	t, err := ScanSessionUsageTotal(rows.Scan)
	if err != nil {
		return nil, fmt.Errorf("scanning session total for %s: %w", sessionID, err)
	}
	return t, rows.Err()
}

// SessionUsageTotalFingerprints returns each session's recorded total as one
// exact string, "" for a session without one. Push targets compare it as
// they do plan usage fingerprints.
func (store *Usage) SessionUsageTotalFingerprints(
	ctx context.Context, sessionIDs []string,
) (map[string]string, error) {
	out := make(map[string]string, len(sessionIDs))
	for _, id := range sessionIDs {
		out[id] = ""
	}
	const batchSize = 900
	for start := 0; start < len(sessionIDs); start += batchSize {
		batch := sessionIDs[start:min(start+batchSize, len(sessionIDs))]
		if err := store.appendSessionUsageTotalFingerprints(ctx, out, batch); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (store *Usage) appendSessionUsageTotalFingerprints(
	ctx context.Context, out map[string]string, sessionIDs []string,
) error {
	args := make([]any, len(sessionIDs))
	for i, id := range sessionIDs {
		args[i] = id
	}
	rows, err := store.Reader().QueryContext(ctx,
		`SELECT session_id, `+db.SessionUsageTotalColumns+` FROM session_usage_totals
		WHERE session_id IN (`+strings.TrimSuffix(strings.Repeat("?,", len(args)), ",")+`)`,
		args...,
	)
	if err != nil {
		return fmt.Errorf("querying session total fingerprints: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var sessionID string
		t, err := ScanSessionUsageTotal(scanAfter(rows.Scan, &sessionID))
		if err != nil {
			return fmt.Errorf("scanning session total fingerprint: %w", err)
		}
		if out[sessionID], err = SessionUsageTotalFingerprint(t); err != nil {
			return err
		}
	}
	return rows.Err()
}

// scanAfter adapts scan to read leading into dest before the columns the
// returned function is asked for.
func scanAfter(scan func(dest ...any) error, leading ...any) func(dest ...any) error {
	return func(dest ...any) error {
		return scan(append(append([]any{}, leading...), dest...)...)
	}
}
