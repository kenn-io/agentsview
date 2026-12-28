package db

import (
	"context"
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"
)

// Names that the external tests of this package need.

const (
	BackfillSyncMarkerSQL                = backfillSyncMarkerSQL
	DeferredMaintenanceStatsKey          = deferredMaintenanceStatsKey
	ScopedUpgradePendingKey              = scopedUpgradePendingKey
	SessionGitBranchBackfillStatsKey     = sessionGitBranchBackfillStatsKey
	ToolCallFieldBackfillStatsKey        = toolCallFieldBackfillStatsKey
	ToolCallFilesSelect                  = toolCallFilesSelect
	ToolCallReadFilePathBackfillStatsKey = toolCallReadFilePathBackfillStatsKey
	ToolPRLinksDataVersion               = toolPRLinksDataVersion
	UsageCounterFillPendingSQL           = usageCounterFillPendingSQL
	WriterHandoffNoticeAfter             = writerHandoffNoticeAfter
)

var (
	BackfillPRLinksBatch             = (*DB).backfillPRLinksBatch
	BulkImportWALAutocheckpointPages = bulkImportWALAutocheckpointPages
	DeferredMaintenanceNeededLocked  = (*DB).deferredMaintenanceNeededLocked
	EnsureUsageIndexesLocked         = ensureUsageIndexesLocked
	ExcludeSessionIDTx               = excludeSessionIDTx
	FillMessageUsageCounterBatch     = fillMessageUsageCounterBatch
	InsertToolCallsChunkTx           = insertToolCallsChunkTx
	IsUsageCounterFillVersion        = isUsageCounterFillVersion
	PurgeExcludedSessionsTx          = purgeExcludedSessionsTx
	UsageCounterFillPending          = usageCounterFillPending
	UsageSessionCoveringIndexColumns = usageSessionCoveringIndexColumns
	ValidateDataVersionScopes        = validateDataVersionScopes
)

// SignalTxQuery reads signal facts of one session inside a transaction.
type SignalTxQuery = signalTxQuery

func NewSignalTxQuery(tx *sql.Tx, sessionID string) SignalTxQuery {
	return signalTxQuery{tx: tx, sessionID: sessionID}
}

// MaterializedSubstringFilter is a filter whose candidate rows were stored
// under the given session query.
func MaterializedSubstringFilter(sessions string, rows int64) SubstringFilter {
	return SubstringFilter{sessions: sessions, rows: rows}
}

// PRLinksBackfillBatchSize is a function because TestMain changes the size.
func PRLinksBackfillBatchSize() int { return prLinksBackfillBatchSize }

func SetBulkImportWALAutocheckpointBytes(n int) (restore func()) {
	return swapForTest(&bulkImportWALAutocheckpointBytes, n)
}

func SetToolCallFilesBatchSize(n int) (restore func()) {
	return swapForTest(&toolCallFilesBatchSize, n)
}

func SetUsageCounterFillBatchSize(n int) (restore func()) {
	return swapForTest(&usageCounterFillBatchSize, n)
}

func SetWriterMaxOpenConns(d *DB, n int) { d.writer.Load().SetMaxOpenConns(n) }

func swapForTest[T any](p *T, v T) (restore func()) {
	previous := *p
	*p = v
	return func() { *p = previous }
}

// The rest are copies of coretest helpers that internal tests still use.

func seedArtifactOrigin(t *testing.T, database *DB) {
	t.Helper()
	require.NoError(t, database.SetSyncState(t.Context(), "artifact_origin_id", "desktop-a1b2c3"))
}

func artifactExportQueueIDs(t *testing.T, database *DB) []string {
	t.Helper()

	rows, err := database.Reader().Query(t.Context(),
		`SELECT session_id FROM artifact_export_queue
		 WHERE pending = 1 ORDER BY session_id`,
	)
	require.NoError(t, err)
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		require.NoError(t, rows.Scan(&id))
		ids = append(ids, id)
	}
	require.NoError(t, rows.Err())
	return ids
}

func replaceSessionFriction(
	ctx context.Context, d *DB, sessionID string,
	findings []FrictionFinding, rulesVersion, hash string,
) error {
	return d.UpdateSessionSignals(ctx, sessionID, SessionSignalUpdate{
		Friction: &SessionFrictionUpdate{
			Findings: findings, RulesVersion: rulesVersion, Hash: hash,
		},
	})
}
