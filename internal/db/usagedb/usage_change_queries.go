package usagedb

import (
	"context"

	"go.kenn.io/agentsview/internal/db"
)

// UsageChangeRevision returns the trigger-maintained revision for usage facts,
// session filter dimensions, Activity session columns, and pricing catalog
// writes. Revision 0 means no history. Readers must pair it with database_id
// because rebuilt archives restart the counter.
func (store *Usage) UsageChangeRevision(ctx context.Context) (int64, error) {
	return store.ArchiveJournalRevision(ctx, db.ArchiveMetadataUsageChangeRevisionKey, "usage change")
}

// LoadUsageChanges returns the IDs with a latest usage change in
// (afterRevision, throughRevision], including hard-deleted sessions.
// Pricing writes advance the revision without journaling a session.
// A window with afterRevision greater than throughRevision is rejected.
func (store *Usage) LoadUsageChanges(ctx context.Context, afterRevision, throughRevision int64) ([]string, error) {
	return store.LoadSessionJournalChanges(ctx, "usage_session_changes", "usage", afterRevision, throughRevision)
}
