package rebuilddb

import "context"

// FreezeForBackup is db.DB.HoldForBackup for an archive that can hold an
// unfinished compaction.
func (store *Rebuild) FreezeForBackup(ctx context.Context) (release func(), err error) {
	return store.HoldForBackup(ctx, func() (bool, error) { return CompactRecoveryPending(store.Path()) })
}
