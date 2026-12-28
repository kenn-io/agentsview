package usagedb

import (
	"context"
	"fmt"

	"go.kenn.io/agentsview/internal/db"
)

// ReplaceSessionUsageEvents replaces all usage events for one session
// in a single transaction.
func (store *Usage) ReplaceSessionUsageEvents(ctx context.Context,
	sessionID string, events []db.UsageEvent,
) error {
	store.Mu.Lock()
	defer store.Mu.Unlock()

	tx, err := store.Writer().Begin(ctx)
	if err != nil {
		return fmt.Errorf("beginning usage events tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := db.CheckSessionPushReservationTx(ctx, tx, sessionID); err != nil {
		return err
	}

	if err := db.ReplaceSessionUsageEventsTx(tx, sessionID, events, true); err != nil {
		return err
	}

	if err := tx.Commit(); err != nil {
		return err
	}
	store.NotifyUsageSessions([]string{sessionID})
	return nil
}

// UsageEventFingerprints returns exact ordered fingerprints of
// stored usage events keyed by session ID.
func (store *Usage) UsageEventFingerprints(
	ctx context.Context, sessionIDs []string,
) (map[string]string, error) {
	return db.UsageEventFingerprintsWithQuerier(
		ctx, store.Reader(), sessionIDs, nil, false,
	)
}

// SortedUsageEventFingerprints returns usage fingerprints keyed by session
// ID after applying normalizeTimestamp to each occurred_at value. Normalized
// timestamps no longer follow the stored text order, so the encoded records
// are sorted and the fingerprint ignores row order.
func (store *Usage) SortedUsageEventFingerprints(
	ctx context.Context, sessionIDs []string,
	normalizeTimestamp func(string) string,
) (map[string]string, error) {
	return db.UsageEventFingerprintsWithQuerier(
		ctx, store.Reader(), sessionIDs, normalizeTimestamp, true,
	)
}

// GetUsageEvents returns usage events for one session in stable order.
func (store *Usage) GetUsageEvents(
	ctx context.Context, sessionID string,
) ([]db.UsageEvent, error) {
	return db.UsageEventsWithQuerier(ctx, store.Reader(), sessionID, 0)
}
