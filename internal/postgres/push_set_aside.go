package postgres

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"go.kenn.io/agentsview/internal/db"
)

const setAsideStateKey = "push_set_aside_sessions_v1"
const setAsideLimit = 3

type setAsideSession struct {
	Fingerprint string    `json:"Fingerprint"`
	Failures    int       `json:"Failures"`
	Since       time.Time `json:"Since"`
	LastError   string    `json:"LastError"`
}

type setAsideSessions map[string]setAsideSession

func readSetAsideSessions(ctx context.Context, state syncStateStore) (setAsideSessions, error) {
	raw, err := state.GetSyncState(ctx, setAsideStateKey)
	if err != nil {
		return nil, err
	}
	entries := make(setAsideSessions)
	if raw != "" {
		if err := json.Unmarshal([]byte(raw), &entries, json.RejectUnknownMembers(true)); err != nil {
			return nil, fmt.Errorf("decoding PostgreSQL set-aside session state: %w", err)
		}
		if entries == nil {
			entries = make(setAsideSessions)
		}
	}
	return entries, nil
}

// The caller writes refusal state with the completed push watermark.
func writeSetAsideSessions(ctx context.Context, state syncStateStore, entries setAsideSessions) error {
	raw, err := json.Marshal(entries)
	if err != nil {
		return fmt.Errorf("encoding PostgreSQL set-aside session state: %w", err)
	}
	if err := state.SetSyncState(ctx, setAsideStateKey, string(raw)); err != nil {
		return fmt.Errorf("saving PostgreSQL set-aside session state: %w", err)
	}
	return nil
}

func (entries setAsideSessions) recordFailure(id, fingerprint string, failure error, now time.Time) {
	hash := runFingerprintHash(fingerprint)
	entry := entries[id]
	if entry.Fingerprint != hash {
		entry = setAsideSession{Fingerprint: hash, Since: now}
	}
	entry.Failures++
	entry.LastError = failure.Error()
	entries[id] = entry
}

func (entries setAsideSessions) isSetAside(id, fingerprint string) bool {
	entry := entries[id]
	return entry.Failures >= setAsideLimit && entry.Fingerprint == runFingerprintHash(fingerprint)
}

// Only PostgreSQL errors with diagnostics identifying a sessions row can set
// that session aside. Generic constraints and trigger errors may affect every
// row, while the cwd index has a row-specific program limit.
func isSessionRefusal(err error) bool {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return false
	}
	if pgErr.TableName != "sessions" {
		return false
	}
	if pgErr.Code == "54000" {
		return pgErr.ConstraintName == "idx_sessions_cwd"
	}
	if pgErr.Code == "23514" || strings.HasPrefix(pgErr.Code, "22") {
		return pgErr.ColumnName != ""
	}
	return strings.HasPrefix(pgErr.Code, "23") &&
		(pgErr.ColumnName != "" || pgErr.ConstraintName != "")
}

func (s *Sync) isSessionRefusal(ctx context.Context, err error) (bool, error) {
	if isSessionRefusal(err) {
		return true, nil
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23514" ||
		pgErr.TableName != "sessions" || pgErr.ConstraintName == "" ||
		pgErr.ColumnName != "" {
		return false, nil
	}
	var hasColumns bool
	err = s.pg.QueryRowContext(ctx, `
		SELECT COALESCE(cardinality(conkey), 0) > 0
		FROM pg_catalog.pg_constraint
		WHERE conrelid = 'sessions'::regclass AND conname = $1`,
		pgErr.ConstraintName,
	).Scan(&hasColumns)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("checking PostgreSQL session constraint %q: %w", pgErr.ConstraintName, err)
	}
	return hasColumns, nil
}

func (entries setAsideSessions) prune(ctx context.Context, local *db.DB, projects, excludeProjects []string) error {
	ids := make([]string, 0, len(entries))
	for id := range entries {
		ids = append(ids, id)
	}
	return db.QueryChunkedSize(ids, pushComparisonBatchSize, func(chunk []string) error {
		present, err := local.SessionProjectsByIDs(ctx, chunk)
		if err != nil {
			return err
		}
		for _, id := range chunk {
			project, ok := present[id]
			if !ok || projectFailsFilter(project, projects, excludeProjects) {
				delete(entries, id)
			}
		}
		return nil
	})
}
