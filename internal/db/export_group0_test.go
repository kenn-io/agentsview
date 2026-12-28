package db

import "database/sql"

// The names below let tests in package db_test reach private parts of the core.

const (
	AttachToolCallBatchSizeForTest              = attachToolCallBatchSize
	RecallEvidenceOrdinalBySourceUUIDSQLForTest = recallEvidenceOrdinalBySourceUUIDSQL
	StagedAttachNameForTest                     = stagedAttachName
	SubstringBuildCursorKeyForTest              = substringBuildCursorKey
	ToolCallFieldBackfillStatsKeyForTest        = toolCallFieldBackfillStatsKey
	ToolCallReadFilePathBackfillStatsKeyForTest = toolCallReadFilePathBackfillStatsKey
)

var (
	SessionMessageCountIndexColumnsForTest = sessionMessageCountIndexColumns
	SubstringBuildSchemaForTest            = substringBuildSchema

	ApplySignalDeltaTxForTest           = applySignalDeltaTx
	BackfillToolCallAgentStateTxForTest = backfillToolCallAgentStateTx
	BuildSubstringIndexBatchForTest     = buildSubstringIndexBatch
	DetachStagedConnForTest             = detachStagedConn

	BackfillSessionTokenCoverageLockedForTest           = (*DB).backfillSessionTokenCoverageLocked
	BackfillToolCallFieldsLockedForTest                 = (*DB).backfillToolCallFieldsLocked
	CheckFTSModuleLoadsForTest                          = (*DB).checkFTSModuleLoads
	MessageTokenCoverageBackfillCandidatesLockedForTest = (*DB).messageTokenCoverageBackfillCandidatesLocked
	QueueToolIndexRepairForTest                         = (*DB).queueToolIndexRepair
	ShouldRunToolCallFieldBackfillLockedForTest         = (*DB).shouldRunToolCallFieldBackfillLocked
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
