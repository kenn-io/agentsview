package db

import (
	"context"
	"database/sql"

	"go.kenn.io/agentsview/internal/config"
)

const (
	AuditAutomatedMatchingHashSQLForTest = auditAutomatedMatchingHashSQL
	AutomationAuditPrefixBytesForTest    = automationAuditPrefixBytes
	ClearAutomationAuditSQLForTest       = clearAutomationAuditSQL
	LegacyRelationshipInferredSQLForTest = legacyRelationshipInferredSQL
	SourceFreshnessSessionsQueryForTest  = sourceFreshnessSessionsQuery
)

var (
	ApplyToolCallResultUpdateTxForTest     = applyToolCallResultUpdateTx
	CommitLinkCandidateForTest             = commitLinkCandidate
	EmbeddableUnitsQueryForTest            = embeddableUnitsQuery
	MessagePinIdentityStableForTest        = messagePinIdentityStable
	ReconcileParentlessWorkersForTest      = reconcileParentlessWorkers
	TranscriptMessagesGainSourceIDsForTest = transcriptMessagesGainSourceIDs
)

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
