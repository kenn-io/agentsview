package recalldb

import (
	"testing"

	"go.kenn.io/agentsview/internal/db/annotationdb"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/money"
)

func requireReadOnlyOp(t *testing.T, name string, op func() error) {
	t.Helper()
	t.Run(name, func(t *testing.T) {
		t.Helper()
		require.ErrorIs(t, op(), db.ErrReadOnly)
	})
}

func testModelPricing(pattern string) db.ModelPricing {
	return db.ModelPricing{
		ModelPattern:         pattern,
		InputPerMTok:         money.MustParseDollars("1"),
		OutputPerMTok:        money.MustParseDollars("2"),
		CacheCreationPerMTok: money.MustParseDollars("3"),
		CacheReadPerMTok:     money.MustParseDollars("4"),
	}
}

func TestOpenReadOnlyWriteMethodsReturnErrReadOnly(t *testing.T) {
	pricing := testModelPricing("model-a")
	path := coretest.CreateClosedTestDB(t, coretest.TempDBPath(t, "sessions.db"), func(d *db.DB) {
		require.NoError(t, d.UpsertModelPricing([]db.ModelPricing{pricing}))
	})
	readonly := New(coretest.OpenReadOnlyTestDB(t, path))

	requireReadOnlyOp(t, "UpsertSession", func() error {
		return readonly.UpsertSession(t.Context(), db.Session{ID: "s", Agent: "codex"})
	})
	requireReadOnlyOp(t, "WriteSessionBatch", func() error {
		_, err := readonly.WriteSessionBatch(nil)
		return err
	})
	requireReadOnlyOp(t, "WriteSessionBatchAtomic", func() error {
		_, err := readonly.WriteSessionBatchAtomic(t.Context(), nil)
		return err
	})
	requireReadOnlyOp(t, "UpsertModelPricing nil", func() error {
		return readonly.UpsertModelPricing(nil)
	})
	requireReadOnlyOp(t, "UpsertModelPricing populated", func() error {
		return readonly.UpsertModelPricing([]db.ModelPricing{pricing})
	})
	requireReadOnlyOp(t, "InsertMessages", func() error {
		return readonly.InsertMessages(t.Context(), nil)
	})
	requireReadOnlyOp(t, "BulkStarSessions", func() error {
		return annotationdb.New(readonly.DB).BulkStarSessions(t.Context(), nil)
	})
	requireReadOnlyOp(t, "DeleteParserExcludedSessions", func() error {
		_, err := readonly.DeleteParserExcludedSessions(t.Context(), nil)
		return err
	})
	requireReadOnlyOp(t, "DeleteEmptyPlaceholderSessions", func() error {
		_, err := readonly.DeleteEmptyPlaceholderSessions(t.Context(), nil)
		return err
	})
	requireReadOnlyOp(t, "DeleteSessions", func() error {
		_, err := readonly.DeleteSessions(t.Context(), nil)
		return err
	})
	requireReadOnlyOp(t, "InsertMissingModelPricing", func() error {
		return readonly.InsertMissingModelPricing(t.Context(), []db.ModelPricing{{
			ModelPattern: "x",
		}})
	})
	requireReadOnlyOp(t, "ReplaceSkippedFiles", func() error {
		return readonly.ReplaceSkippedFiles(t.Context(), map[string]int64{"x": 1})
	})
	requireReadOnlyOp(t, "ClearRemoteSkippedFiles", func() error {
		return readonly.ClearRemoteSkippedFiles(t.Context(), "remote-host")
	})
	requireReadOnlyOp(t, "UpdateSessionIncremental", func() error {
		return readonly.UpdateSessionIncremental(t.Context(), "s", db.IncrementalSessionUpdate{})
	})
	requireReadOnlyOp(t, "RecordRecallQueryEvent", func() error {
		_, err := readonly.RecordRecallQueryEvent(
			t.Context(), RecallQueryEvent{Surface: "query"},
		)
		return err
	})
}
