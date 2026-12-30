package readbase

import (
	"context"
	"io"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/annotationdb"
	"go.kenn.io/agentsview/internal/db/recalldb"
)

// ReadOnlyStubs supplies unsupported archive writes for remote stores.
type ReadOnlyStubs struct{}

func (ReadOnlyStubs) ListRecallEntries(
	_ context.Context, _ recalldb.RecallQuery,
) ([]recalldb.RecallEntry, error) {
	return nil, db.ErrReadOnly
}

func (ReadOnlyStubs) GetRecallEntry(
	_ context.Context, _ string,
) (*recalldb.RecallEntry, error) {
	return nil, db.ErrReadOnly
}

func (ReadOnlyStubs) ReviewRecallEntry(
	_ context.Context, _ string, _ recalldb.RecallReviewAction,
) (recalldb.RecallEntry, error) {
	return recalldb.RecallEntry{}, db.ErrReadOnly
}

func (ReadOnlyStubs) QueryRecallEntries(
	_ context.Context, _ recalldb.RecallQuery,
) (recalldb.RecallPage, error) {
	return recalldb.RecallPage{}, db.ErrReadOnly
}

func (ReadOnlyStubs) RecordRecallQueryEvent(
	_ context.Context, _ recalldb.RecallQueryEvent,
) (string, error) {
	return "", db.ErrReadOnly
}

func (ReadOnlyStubs) InsertRecallEntry(ctx context.Context, _ recalldb.RecallEntry) (string, error) {
	return "", db.ErrReadOnly
}

func (ReadOnlyStubs) ImportAcceptedRecallEntriesJSONL(
	_ context.Context, _ io.Reader,
) (recalldb.RecallImportResult, error) {
	return recalldb.RecallImportResult{}, db.ErrReadOnly
}

func (ReadOnlyStubs) ImportAcceptedRecallEntriesJSONLWithOptions(
	_ context.Context, _ io.Reader, _ recalldb.RecallImportOptions,
) (recalldb.RecallImportResult, error) {
	return recalldb.RecallImportResult{}, db.ErrReadOnly
}

func (ReadOnlyStubs) IngestEvalTrajectory(
	_ context.Context, _ recalldb.EvalTrajectoryIngest,
) (recalldb.EvalTrajectoryIngestResult, error) {
	return recalldb.EvalTrajectoryIngestResult{}, db.ErrReadOnly
}

func (ReadOnlyStubs) UpsertSession(ctx context.Context, _ db.Session) error { return db.ErrReadOnly }

func (ReadOnlyStubs) UpsertSessionWithMessages(ctx context.Context, _ db.Session, _ []db.Message) error {
	return db.ErrReadOnly
}

func (ReadOnlyStubs) ReplaceSessionMessages(ctx context.Context, _ string, _ []db.Message) error {
	return db.ErrReadOnly
}

func (ReadOnlyStubs) WriteSessionBatchAtomic(ctx context.Context,
	_ []db.SessionBatchWrite, _ ...func() error,
) (db.SessionBatchResult, error) {
	return db.SessionBatchResult{}, db.ErrReadOnly
}

// MirrorStubs supplies unsupported curation and insight operations.
type MirrorStubs struct{ ReadOnlyStubs }

func (MirrorStubs) InsertInsight(ctx context.Context, _ annotationdb.Insight) (int64, error) {
	return 0, db.ErrReadOnly
}

func (MirrorStubs) DeleteInsight(ctx context.Context, _ int64) error { return db.ErrReadOnly }

func (MirrorStubs) ListInsights(_ context.Context, _ annotationdb.InsightFilter) ([]annotationdb.Insight, error) {
	return []annotationdb.Insight{}, nil
}

func (MirrorStubs) GetInsight(_ context.Context, _ int64) (*annotationdb.Insight, error) {
	return nil, nil
}

func (MirrorStubs) GetCachedInsight(_ context.Context, _ string) (*annotationdb.Insight, error) {
	return nil, nil
}

func (MirrorStubs) RenameSession(ctx context.Context, _ string, _ *string) error {
	return db.ErrReadOnly
}

func (MirrorStubs) SoftDeleteSession(ctx context.Context, _ string) error { return db.ErrReadOnly }

func (MirrorStubs) SoftDeleteSessions(ctx context.Context, _ []string) (int, error) {
	return 0, db.ErrReadOnly
}

func (MirrorStubs) RestoreSession(ctx context.Context, _ string) (int64, error) {
	return 0, db.ErrReadOnly
}

func (MirrorStubs) DeleteSessionIfTrashed(ctx context.Context, _ string) (int64, error) {
	return 0, db.ErrReadOnly
}

func (MirrorStubs) EmptyTrash(ctx context.Context) (int, error) { return 0, db.ErrReadOnly }

func (MirrorStubs) StarSession(ctx context.Context, sessionID string) (bool, error) {
	return false, db.ErrReadOnly
}

func (MirrorStubs) UnstarSession(ctx context.Context, sessionID string) error {
	return db.ErrReadOnly
}

func (MirrorStubs) BulkStarSessions(ctx context.Context, sessionIDs []string) error {
	return db.ErrReadOnly
}

func (MirrorStubs) PinMessage(ctx context.Context, sessionID string, messageID int64, note *string) (int64, error) {
	return 0, db.ErrReadOnly
}

func (MirrorStubs) UnpinMessage(ctx context.Context, sessionID string, messageID int64) error {
	return db.ErrReadOnly
}
