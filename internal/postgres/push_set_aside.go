package postgres

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
)

const (
	setAsideStateKey = "push_set_aside_sessions_v1"
	setAsideLimit    = 3
)

type setAsideSession struct {
	Fingerprint string    `json:"Fingerprint"`
	Failures    int       `json:"Failures"`
	Since       time.Time `json:"Since"`
	LastError   string    `json:"LastError"`
	// CodexThread is set when migrating the thread's pages was refused, which
	// another session of the thread may have caused.
	CodexThread string `json:"CodexThread,omitempty"`
}

// codexMigrationError marks a refusal raised while migrating Codex pages.
type codexMigrationError struct{ error }

func (e codexMigrationError) Unwrap() error { return e.error }

func codexThreadID(id string) string {
	prefixEnd := strings.LastIndex(id, ":") + 1
	return id[:prefixEnd] + parser.CodexThreadIDFromSessionKey(id[prefixEnd:])
}

type setAsideSessions map[string]setAsideSession

func readSetAsideSessions(ctx context.Context, state syncStateStore) (setAsideSessions, error) {
	raw, err := state.GetSyncState(ctx, setAsideStateKey)
	if err != nil {
		return nil, err
	}
	entries := make(setAsideSessions)
	if raw != "" {
		if err := json.Unmarshal([]byte(raw), &entries); err != nil {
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
	entry.CodexThread = ""
	if _, ok := errors.AsType[codexMigrationError](failure); ok {
		entry.CodexThread = codexThreadID(id)
	}
	entries[id] = entry
}

func (entries setAsideSessions) isSetAside(id, fingerprint string) bool {
	entry := entries[id]
	return entry.Failures >= setAsideLimit && entry.Fingerprint == runFingerprintHash(fingerprint)
}

// skipHeld removes set-aside sessions from a push. One refused during a Codex
// migration stays when another session of its thread is being pushed and is not
// itself set aside, since that change may have removed the cause.
func (entries setAsideSessions) skipHeld(sessions map[string]db.Session, fingerprints map[string]string) {
	retryThreads := make(map[string]bool)
	for id := range sessions {
		if !entries.isSetAside(id, fingerprints[id]) {
			retryThreads[codexThreadID(id)] = true
		}
	}
	for id := range sessions {
		if entries.isSetAside(id, fingerprints[id]) && !retryThreads[entries[id].CodexThread] {
			delete(sessions, id)
			log.Printf("pgsync: session %s set aside after repeated failures", id)
		}
	}
}

// listPushWindow lists the push window, adding sessions set aside during a Codex
// migration whose thread has another session in it, so skipHeld can retry them.
// They come from the same listing so their fingerprints stay comparable.
func (s *Sync) listPushWindow(ctx context.Context, since string, entries setAsideSessions) ([]db.Session, error) {
	window, err := s.local.ListSessionsForMirrorWindow(ctx, since, s.projects, s.excludeProjects)
	if err != nil {
		return nil, err
	}
	listed := make(map[string]bool, len(window))
	threads := make(map[string]bool, len(window))
	for _, sess := range window {
		listed[sess.ID] = true
		threads[codexThreadID(sess.ID)] = true
	}
	siblings := make(map[string]bool)
	for id, entry := range entries {
		if entry.Failures >= setAsideLimit && !listed[id] && threads[entry.CodexThread] {
			siblings[id] = true
		}
	}
	if len(siblings) == 0 {
		return window, nil
	}
	all, err := s.local.ListSessionsForMirrorWindow(ctx, "", s.projects, s.excludeProjects)
	if err != nil {
		return nil, err
	}
	for _, sess := range all {
		if siblings[sess.ID] {
			window = append(window, sess)
		}
	}
	return window, nil
}

// Only PostgreSQL errors identifying a sessions row, or a Codex migration
// ownership conflict, can set that session aside.
func isSessionRefusal(err error) bool {
	if errors.Is(err, errSessionOwnershipConflict) {
		return true
	}
	pgErr, ok := errors.AsType[*pgconn.PgError](err)
	if !ok {
		return false
	}
	if pgErr.TableName != "sessions" {
		return false
	}
	if pgErr.Code == "54000" {
		return pgErr.ConstraintName == "idx_sessions_cwd"
	}
	if pgErr.Code == "23514" {
		return pgErr.ColumnName != ""
	}
	return strings.HasPrefix(pgErr.Code, "23") &&
		(pgErr.ColumnName != "" || pgErr.ConstraintName != "")
}

func (s *Sync) isSessionRefusal(ctx context.Context, err error) (bool, error) {
	if isSessionRefusal(err) {
		return true, nil
	}
	pgErr, ok := errors.AsType[*pgconn.PgError](err)
	if !ok || pgErr.Code != "23514" ||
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
