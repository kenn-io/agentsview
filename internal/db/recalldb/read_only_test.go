package recalldb

import (
	"testing"

	"go.kenn.io/agentsview/internal/db/sourcedb"

	"go.kenn.io/agentsview/internal/db/usagedb"

	"go.kenn.io/agentsview/internal/db/annotationdb"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/money"
)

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
		require.NoError(t, usagedb.New(d).UpsertModelPricing([]db.ModelPricing{pricing}))
	})
	readonly := New(coretest.OpenReadOnlyTestDB(t, path))
	readonlyUsage := usagedb.New(readonly.DB)

	coretest.RequireReadOnlyOp(t, "UpsertSession", func() error {
		return readonly.UpsertSession(t.Context(), db.Session{ID: "s", Agent: "codex"})
	})
	coretest.RequireReadOnlyOp(t, "WriteSessionBatch", func() error {
		_, err := readonly.WriteSessionBatch(nil)
		return err
	})
	coretest.RequireReadOnlyOp(t, "WriteSessionBatchAtomic", func() error {
		_, err := readonly.WriteSessionBatchAtomic(t.Context(), nil)
		return err
	})
	coretest.RequireReadOnlyOp(t, "UpsertModelPricing nil", func() error {
		return readonlyUsage.UpsertModelPricing(nil)
	})
	coretest.RequireReadOnlyOp(t, "UpsertModelPricing populated", func() error {
		return readonlyUsage.UpsertModelPricing([]db.ModelPricing{pricing})
	})
	coretest.RequireReadOnlyOp(t, "InsertMessages", func() error {
		return readonly.InsertMessages(t.Context(), nil)
	})
	coretest.RequireReadOnlyOp(t, "BulkStarSessions", func() error {
		return annotationdb.New(readonly.DB).BulkStarSessions(t.Context(), nil)
	})
	coretest.RequireReadOnlyOp(t, "DeleteParserExcludedSessions", func() error {
		_, err := readonly.DeleteParserExcludedSessions(t.Context(), nil)
		return err
	})
	coretest.RequireReadOnlyOp(t, "DeleteEmptyPlaceholderSessions", func() error {
		_, err := readonly.DeleteEmptyPlaceholderSessions(t.Context(), nil)
		return err
	})
	coretest.RequireReadOnlyOp(t, "DeleteSessions", func() error {
		_, err := readonly.DeleteSessions(t.Context(), nil)
		return err
	})
	coretest.RequireReadOnlyOp(t, "InsertMissingModelPricing", func() error {
		return readonlyUsage.InsertMissingModelPricing(t.Context(), []db.ModelPricing{{
			ModelPattern: "x",
		}})
	})
	coretest.RequireReadOnlyOp(t, "ReplaceSkippedFiles", func() error {
		return sourcedb.New(readonly.DB).ReplaceSkippedFiles(t.Context(), map[string]int64{"x": 1})
	})
	coretest.RequireReadOnlyOp(t, "ClearRemoteSkippedFiles", func() error {
		return sourcedb.New(readonly.DB).ClearRemoteSkippedFiles(t.Context(), "remote-host")
	})
	coretest.RequireReadOnlyOp(t, "UpdateSessionIncremental", func() error {
		return readonly.UpdateSessionIncremental(t.Context(), "s", db.IncrementalSessionUpdate{})
	})
	coretest.RequireReadOnlyOp(t, "RecordRecallQueryEvent", func() error {
		_, err := readonly.RecordRecallQueryEvent(
			t.Context(), RecallQueryEvent{Surface: "query"},
		)
		return err
	})
}
