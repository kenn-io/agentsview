package db

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"go.kenn.io/agentsview/internal/config"
)

// The names below let tests in package db_test reach private parts of the core.

const (
	ArtifactLocalInstallationStateKeyForTest          = artifactLocalInstallationStateKey
	AttachToolCallBatchSizeForTest                    = attachToolCallBatchSize
	FlaggedAutomationIDsSQLForTest                    = flaggedAutomationIDsSQL
	BackfillSyncMarkerSQLForTest                      = backfillSyncMarkerSQL
	ClearAutomationAuditSQLForTest                    = clearAutomationAuditSQL
	DeferredMaintenanceStatsKeyForTest                = deferredMaintenanceStatsKey
	LegacyRelationshipInferredSQLForTest              = legacyRelationshipInferredSQL
	ListSessionSummaryIdentitiesUnderPathQueryForTest = listSessionSummaryIdentitiesUnderPathQuery
	RawSuffixLookupSQLForTest                         = rawSuffixLookupSQL
	RecallEvidenceOrdinalBySourceUUIDSQLForTest       = recallEvidenceOrdinalBySourceUUIDSQL
	ScopedUpgradePendingKeyForTest                    = scopedUpgradePendingKey
	SearchTokenSQLForTest                             = searchTokenSQL
	SessionGitBranchBackfillStatsKeyForTest           = sessionGitBranchBackfillStatsKey
	SourceFreshnessSessionsQueryForTest               = sourceFreshnessSessionsQuery
	SqliteSessionIDTailExprForTest                    = sqliteSessionIDTailExpr
	StagedAttachNameForTest                           = stagedAttachName
	MessageFTSBatchSQLForTest                         = messageFTSBatchSQL
	SubstringBuildCursorKeyForTest                    = substringBuildCursorKey
	ToolCallFieldBackfillStatsKeyForTest              = toolCallFieldBackfillStatsKey
	ToolCallFilesSelectForTest                        = toolCallFilesSelect
	ToolCallReadFilePathBackfillStatsKeyForTest       = toolCallReadFilePathBackfillStatsKey
	ToolPRLinksDataVersionForTest                     = toolPRLinksDataVersion
	UnitExtentChunkForTest                            = unitExtentChunk
	UnitSessionChunkForTest                           = unitSessionChunk
	UsageCounterFillPendingSQLForTest                 = usageCounterFillPendingSQL
	WALStallLogAttemptsForTest                        = walStallLogAttempts
	WriterHandoffNoticeAfterForTest                   = writerHandoffNoticeAfter
)

var (
	ApplySignalDeltaTxForTest                           = applySignalDeltaTx
	AuditAutomatedBatchLockedForTest                    = (*DB).auditAutomatedBatchLocked
	ApplyToolCallResultUpdateTxForTest                  = (*DB).applyToolCallResultUpdateTx
	BackfillPRLinksBatchForTest                         = (*DB).backfillPRLinksBatch
	BackfillSessionTokenCoverageLockedForTest           = (*DB).backfillSessionTokenCoverageLocked
	BackfillToolCallAgentStateTxForTest                 = backfillToolCallAgentStateTx
	BackfillToolCallFieldsLockedForTest                 = (*DB).backfillToolCallFieldsLocked
	BuildSubstringIndexBatchForTest                     = buildSubstringIndexBatch
	BulkImportWALAutocheckpointPagesForTest             = bulkImportWALAutocheckpointPages
	CheckFTSModuleLoadsForTest                          = (*DB).checkFTSModuleLoads
	CommitLinkCandidateForTest                          = commitLinkCandidate
	DedupeDialogueBatchLockedForTest                    = dedupeDialogueBatchLocked
	DeferredMaintenanceNeededLockedForTest              = (*DB).deferredMaintenanceNeededLocked
	DetachStagedConnForTest                             = detachStagedConn
	EmbeddableUnitsQueryForTest                         = embeddableUnitsQuery
	EnsureUsageIndexesLockedForTest                     = ensureUsageIndexesLocked
	ExcludeSessionIDTxForTest                           = excludeSessionIDTx
	FillMessageUsageCounterBatchForTest                 = fillMessageUsageCounterBatch
	InsertToolCallsChunkTxForTest                       = insertToolCallsChunkTx
	IsUsageCounterFillVersionForTest                    = isUsageCounterFillVersion
	LinkSubagentSessionsForSessionsQueryForTest         = linkSubagentSessionsForSessionsQuery
	LinkSubagentSessionsQueryForTest                    = linkSubagentSessionsQuery
	MessagePinIdentityStableForTest                     = messagePinIdentityStable
	MessageTokenCoverageBackfillCandidatesLockedForTest = (*DB).messageTokenCoverageBackfillCandidatesLocked
	PurgeExcludedSessionsTxForTest                      = purgeExcludedSessionsTx
	QueueToolIndexRepairForTest                         = (*DB).queueToolIndexRepair
	RecallEvidenceAuthorizationDigestForTest            = recallEvidenceAuthorizationDigest
	ReconcileParentlessWorkersForTest                   = reconcileParentlessWorkers
	RefreshDialogueFTSForTest                           = refreshDialogueFTS
	SearchRecencyIndexColumnsForTest                    = searchRecencyIndexColumns
	SessionMessageCountIndexColumnsForTest              = sessionMessageCountIndexColumns
	SessionParentIndexColumnsForTest                    = sessionParentIndexColumns
	SetWriterStepForTest                                = (*writerMutex).setStep
	ShouldRunToolCallFieldBackfillLockedForTest         = (*DB).shouldRunToolCallFieldBackfillLocked
	SourcePathPrefixBoundsForTest                       = sourcePathPrefixBounds
	SqliteMemoryUsedForTest                             = sqliteMemoryUsed
	StagedSessionContentDigestTxForTest                 = stagedSessionContentDigestTx
	StagedSessionHasStoredMessagesTxForTest             = stagedSessionHasStoredMessagesTx
	SubstringBuildSchemaForTest                         = substringBuildSchema
	TermsTrigramSafeForTest                             = termsTrigramSafe
	TranscriptMessagesGainSourceIDsForTest              = transcriptMessagesGainSourceIDs
	UploadedIntoForTest                                 = uploadedInto
	UsageCounterFillPendingForTest                      = usageCounterFillPending
	UsageSessionCoveringIndexColumnsForTest             = usageSessionCoveringIndexColumns
	ValidateDataVersionScopesForTest                    = validateDataVersionScopes
	WriterHoldLogAfterForTest                           = &writerHoldLogAfter
)

// UseSmallLimitsForTest keeps the limits that tests cross with real data small.
func UseSmallLimitsForTest() {
	walJournalSizeLimitBytes = 4 << 20
	prLinksBackfillBatchSize = 8
}

func WALJournalSizeLimitBytesForTest() int { return walJournalSizeLimitBytes }

func (db *DB) RetirePoolForTest(pool *sql.DB) {
	db.ConnMu.Lock()
	defer db.ConnMu.Unlock()
	db.retired = append(db.retired, pool)
}

func (db *DB) RetiredPoolCountForTest() int {
	db.Mu.Lock()
	defer db.Mu.Unlock()
	return len(db.retired)
}

// SetRelationshipProvenanceForTest sets the relationship values that a read
// takes from the archive.
func (s *Session) SetRelationshipProvenanceForTest(inferred bool, parserType string) {
	s.relationshipInferred = &inferred
	s.storedParserRelationshipType = &parserType
}

func (s *SourceFreshnessSnapshot) SizesForTest() (statHashes, rows int) {
	return len(s.statHash), len(s.rows)
}

func NewSignalTxQueryForTest(tx *sql.Tx, sessionID string) SignalQuery {
	return signalTxQuery{tx: tx, sessionID: sessionID}
}

func (db *DB) UpgradePRLinksTxForTest(ctx context.Context, tx *sql.Tx) error {
	return db.upgradePRLinksTx(ctx, tx)
}

func (db *DB) UpsertParserCheckpointTxForTest(
	ctx context.Context, tx *sql.Tx, cp ParserCheckpoint, blobs ParserCheckpointBlobs,
) error {
	return db.upsertParserCheckpointTx(ctx, tx, cp, blobs)
}

func (b ParserCheckpointBlobs) KeptUnderForTest(content config.ArchiveContent) bool {
	return b.keptUnder(content)
}

// MaterializedSubstringFilterForTest is a filter whose candidate rows were stored
// under the given session query.
func MaterializedSubstringFilterForTest(sessions string, rows int64) SubstringFilter {
	return SubstringFilter{sessions: sessions, rows: rows}
}

// PRLinksBackfillBatchSizeForTest is a function because TestMain changes the size.
func PRLinksBackfillBatchSizeForTest() int { return prLinksBackfillBatchSize }

func SetBulkImportWALAutocheckpointBytesForTest(n int) (restore func()) {
	return swapForTest(&bulkImportWALAutocheckpointBytes, n)
}

func SetToolCallFilesBatchSizeForTest(n int) (restore func()) {
	return swapForTest(&toolCallFilesBatchSize, n)
}

func SetUsageCounterFillBatchSizeForTest(n int) (restore func()) {
	return swapForTest(&usageCounterFillBatchSize, n)
}

func SetWriterMaxOpenConnsForTest(d *DB, n int) { d.writer.Load().SetMaxOpenConns(n) }

func swapForTest[T any](p *T, v T) (restore func()) {
	previous := *p
	*p = v
	return func() { *p = previous }
}

func (s *SourceFreshnessSnapshot) RowsForTest() any { return s.rows }

func (w *WriteHandle) CurrentForTest() (*sql.DB, error) { return w.current() }

func (db *DB) FileHistoryForTest(ctx context.Context, p FileHistoryParams, batchSize int) (FileHistoryResult, error) {
	return db.fileHistory(ctx, p, batchSize)
}

func (db *DB) LoadSessionMirrorSnapshotForTest(ctx context.Context, id string, afterSession func()) (*SessionMirrorSnapshot, error) {
	return db.loadSessionMirrorSnapshot(ctx, id, afterSession)
}

func (db *DB) LogOpenReadsForTest() { db.reads.logOpenReads() }

func SetToolSubstringSmallBatchBytesForTest(n int64) (restore func()) {
	return swapForTest(&toolSubstringSmallBatchBytes, n)
}

func SetToolSubstringLargeBatchBytesForTest(n int64) (restore func()) {
	return swapForTest(&toolSubstringLargeBatchBytes, n)
}

func SetToolSubstringPackedBatchBytesForTest(n int) (restore func()) {
	return swapForTest(&toolSubstringPackedBatchBytes, n)
}

// WALProgressForTest is a walCheckpointProgress with readable fields.
type WALProgressForTest struct {
	LogPages, CheckpointedPages, UnmovedPages int
	Generation                                uint64
	progress                                  walCheckpointProgress
}

func (db *DB) CheckpointWALPassiveForTest(ctx context.Context) (WALProgressForTest, error) {
	p, err := db.checkpointWALPassive(ctx)
	return WALProgressForTest{p.logPages, p.checkpointedPages, p.unmovedPages(), p.generation, p}, err
}

// WALStallForTest is a walStall with readable fields.
type WALStallForTest struct{ Attempts, LogPages, UnmovedPages int }

type WALStallTrackerForTest struct{ tracker walStallTracker }

func (t *WALStallTrackerForTest) Observe(p WALProgressForTest) (WALStallForTest, bool) {
	stall, ok := t.tracker.observe(p.progress)
	return WALStallForTest{stall.attempts, stall.logPages, stall.unmovedPages}, ok
}

func (db *DB) StampUnaffectedSessionsForTest(ctx context.Context, ids []string, from int) (bool, error) {
	return db.stampUnaffectedSessions(ctx, ids, from)
}

func ShortenBackupDrainForTest(t *testing.T) {
	t.Helper()
	drain, retry := backupDrainTimeout, backupDrainRetryDelay
	backupDrainTimeout, backupDrainRetryDelay = 10*time.Millisecond, time.Millisecond
	t.Cleanup(func() { backupDrainTimeout, backupDrainRetryDelay = drain, retry })
}
