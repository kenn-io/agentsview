package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/storage"
)

const setAsideStateKey = "push_set_aside_sessions_v1"
const setAsideLimit = 3

var errInvalidSetAside = errors.New("invalid set-aside state")

type setAsideSession struct {
	Fingerprint string
	Failures    int
	Since       time.Time
	LastError   string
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
			return nil, fmt.Errorf("%w: %v", errInvalidSetAside, err)
		}
	}
	if entries == nil {
		entries = make(setAsideSessions)
	}
	return entries, nil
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

// A constraint or data error belongs to the session. Other errors, such as
// privilege, connection, and transaction failures, can affect every session.
func isSessionRefusal(err error) bool {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return false
	}
	return strings.HasPrefix(pgErr.Code, "22") || strings.HasPrefix(pgErr.Code, "23") || pgErr.Code == "P0001"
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

func ReadSetAsideSessions(ctx context.Context, local storage.SyncStateStore, target string, projects, excludeProjects []string) (setAsideSessions, error) {
	if local == nil {
		return nil, fmt.Errorf("local sync state is required")
	}
	scope := pushSyncStateScope(target, projects, excludeProjects)
	return readSetAsideSessions(ctx, newScopedSyncStateStore(local, scope, false))
}
