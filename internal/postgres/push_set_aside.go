package postgres

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"go.kenn.io/agentsview/internal/db"
)

const (
	setAsideStateKey = "push_set_aside_sessions_v1"
	setAsideLimit    = 3
	// setAsideCleanupKey holds the deletion-journal revision after which this
	// scope still owes PostgreSQL cleanup. It exists only while set-aside
	// recovery needs that cleanup.
	setAsideCleanupKey = "push_set_aside_cleanup_revision_v1"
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
		entry.CodexThread = db.CodexThreadSessionID(db.Session{ID: id, Agent: "codex"})
	}
	entries[id] = entry
}

func (entries setAsideSessions) isSetAside(id, fingerprint string) bool {
	entry := entries[id]
	return entry.Failures >= setAsideLimit && entry.Fingerprint == runFingerprintHash(fingerprint)
}

// skipHeld removes set-aside sessions from a push. One refused during a Codex
// migration stays when another session of its thread is being pushed and is not
// itself set aside, since that change may have removed the cause. A sibling that
// a resumed run already committed counts as pushed.
func (entries setAsideSessions) skipHeld(sessions map[string]db.Session, fingerprints map[string]string, committed []db.Session) {
	retryThreads := make(map[string]bool)
	for _, sess := range slices.AppendSeq(slices.Clone(committed), maps.Values(sessions)) {
		if !entries.isSetAside(sess.ID, fingerprints[sess.ID]) {
			retryThreads[db.CodexThreadSessionID(sess)] = true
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
// GetSessionForMirror reads the listing's columns, so fingerprints stay comparable.
func (s *Sync) listPushWindow(ctx context.Context, since string, entries setAsideSessions) ([]db.Session, error) {
	window, err := s.local.ListSessionsForMirrorWindow(ctx, since, s.projects, s.excludeProjects)
	if err != nil {
		return nil, err
	}
	listed := make(map[string]bool, len(window))
	threads := make(map[string]bool, len(window))
	for _, sess := range window {
		listed[sess.ID] = true
		threads[db.CodexThreadSessionID(sess)] = true
	}
	for id, entry := range entries {
		if entry.Failures < setAsideLimit || listed[id] || !threads[entry.CodexThread] {
			continue
		}
		sess, err := s.local.GetSessionForMirror(ctx, id)
		if err != nil {
			return nil, err
		}
		if sess != nil && !projectFailsFilter(sess.Project, s.projects, s.excludeProjects) {
			window = append(window, *sess)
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
		return pgErr.ConstraintName == "idx_sessions_cwd" || pgErr.ConstraintName == "idx_sessions_project_git_branch"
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
	if !ok || pgErr.Code != "23514" || pgErr.ConstraintName == "" ||
		pgErr.ColumnName != "" {
		return false, nil
	}
	// A CHECK is a session refusal when it constrains sessions.id or
	// messages.session_id; the catalog says which columns it references.
	var column string
	switch pgErr.TableName {
	case "sessions":
		column = "id"
	case "messages":
		column = "session_id"
	default:
		return false, nil
	}
	var hasColumns bool
	err = s.pg.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM pg_catalog.pg_constraint c
			JOIN pg_catalog.pg_attribute a
			  ON a.attrelid = c.conrelid AND a.attnum = ANY (c.conkey)
			WHERE c.conrelid = $1::regclass AND c.contype = 'c'
			  AND c.conname = $2 AND ($3 = '' OR a.attname = $3))`,
		pgErr.TableName, pgErr.ConstraintName, column,
	).Scan(&hasColumns)
	if err != nil {
		return false, fmt.Errorf("checking PostgreSQL %s constraint %q: %w", pgErr.TableName, pgErr.ConstraintName, err)
	}
	return hasColumns, nil
}

func (entries setAsideSessions) holds() bool {
	for _, entry := range entries {
		if entry.Failures >= setAsideLimit {
			return true
		}
	}
	return false
}

// pruneSetAside drops records for sessions that left this push's scope. Pruning
// a held record can be the only sign that its session was deleted, so it first
// saves the cleanup the deletion owes PostgreSQL.
func (s *Sync) pruneSetAside(ctx context.Context, state syncStateStore, entries setAsideSessions) error {
	held := entries.holds()
	if err := entries.prune(ctx, s.local, s.projects, s.excludeProjects); err != nil || !held {
		return err
	}
	pending, err := state.GetSyncState(ctx, setAsideCleanupKey)
	if err != nil || pending != "" {
		return err
	}
	return state.SetSyncState(ctx, setAsideCleanupKey, "0")
}

// reconcilePGDeletedSessions checks every owned row on a full push. Other
// pushes remove sessions deleted since the saved cleanup revision, if any. A
// failure, or a deletion deferred for a failed replacement, leaves the revision
// for the next push. Otherwise the state clears after a full cleanup or once no
// session is set aside.
func (s *Sync) reconcilePGDeletedSessions(
	ctx context.Context, full bool, state syncStateStore, entries setAsideSessions,
	ownerMarker string, legacyMarkerMachines []string, failed map[string]struct{},
) error {
	var ids []string
	next := ""
	if !full {
		pending, err := state.GetSyncState(ctx, setAsideCleanupKey)
		if err != nil || pending == "" {
			return err
		}
		after, err := strconv.ParseInt(pending, 10, 64)
		if err != nil {
			return fmt.Errorf("decoding %s: %w", setAsideCleanupKey, err)
		}
		through, err := s.local.SessionDeletionPublicationRevision(ctx)
		if err != nil {
			return err
		}
		tombstones, err := s.local.LoadSessionDeletionDelta(ctx, after, through, s.projects, s.excludeProjects)
		if err != nil {
			return err
		}
		for _, tombstone := range tombstones {
			ids = append(ids, tombstone.SessionID)
		}
		if entries.holds() {
			next = strconv.FormatInt(through, 10)
		}
	}
	if full || len(ids) > 0 {
		before := len(failed)
		if err := s.reconcilePGMissingSessions(ctx, ownerMarker, legacyMarkerMachines, failed, ids...); err != nil || len(failed) > before {
			return err
		}
	}
	return state.SetSyncState(ctx, setAsideCleanupKey, next)
}

func (entries setAsideSessions) prune(ctx context.Context, local *db.DB, projects, excludeProjects []string) error {
	present, err := local.SessionProjectsByIDs(ctx, slices.Collect(maps.Keys(entries)))
	if err != nil {
		return err
	}
	for id := range entries {
		project, ok := present[id]
		if !ok || projectFailsFilter(project, projects, excludeProjects) {
			delete(entries, id)
		}
	}
	return nil
}
