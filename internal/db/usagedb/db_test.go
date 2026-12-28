package usagedb

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/db/projectdb"
	"go.kenn.io/agentsview/internal/money"
)

func TestUpgradeExportSchemaInPlaceOnlyAddsExportIdentitySchema(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "test.db")
	d := New(coretest.OpenUnmanaged(t, path, "schema-only upgrade db"))
	coretest.InsertSession(t, d.DB, "schema-only", "project")
	require.NoError(t, d.InsertCursorUsageEvents(t.Context(), []db.CursorUsageEvent{{OccurredAt: "2026-07-28T10:00:00Z", Model: "a", OutputTokens: 7}}))
	coretest.RequireNoError(t, d.Close(), "close schema-only upgrade db")

	conn, err := sql.Open(db.SQLiteArchiveDriverName, path)
	coretest.RequireNoError(t, err, "open schema-only upgrade fixture")
	_, err = conn.ExecContext(t.Context(), `
		UPDATE sessions
		SET first_message = 'ordinary interactive request',
			user_message_count = 1,
			is_automated = 1
		WHERE id = 'schema-only';
		ALTER TABLE sessions DROP COLUMN start_cwd;
		DELETE FROM archive_metadata;
		ALTER TABLE project_identity_observations DROP COLUMN checkout_state;
		DROP TABLE remote_skipped_files;
		DROP TABLE cursor_account_polls;
		DROP INDEX idx_cursor_usage_events_account_time;
		ALTER TABLE cursor_usage_events DROP COLUMN account_user_id;
		ALTER TABLE cursor_usage_events DROP COLUMN account_polled_at;
		ALTER TABLE cursor_usage_events DROP COLUMN conversation_id;
		DROP TABLE session_project_identity_snapshots;
	`)
	coretest.RequireNoError(t, err, "prepare schema-only upgrade fixture")
	coretest.RequireNoError(t, conn.Close(), "close schema-only upgrade fixture")

	coretest.RequireNoError(t, db.UpgradeExportSchemaInPlace(t.Context(), path,
		&db.SchemaUpgradeRequiredError{
			Table:  "session_project_identity_snapshots",
			Column: "session_id",
		}), "upgrade export schema in place")

	conn, err = sql.Open("sqlite3", path)
	coretest.RequireNoError(t, err, "reopen schema-only upgrade fixture")
	defer conn.Close()
	var folder string
	require.NoError(t, conn.QueryRowContext(t.Context(), `SELECT start_cwd FROM sessions WHERE id='schema-only'`).Scan(&folder))
	assert.Empty(t, folder)
	var isAutomated int
	coretest.RequireNoError(t, conn.QueryRowContext(t.Context(),
		`SELECT is_automated FROM sessions WHERE id = 'schema-only'`,
	).Scan(&isAutomated), "read preserved session classification")
	assert.Equal(t, 1, isAutomated,
		"schema-only upgrade must not reclassify existing sessions")
	var tableCount int
	coretest.RequireNoError(t, conn.QueryRowContext(t.Context(), `
		SELECT count(*) FROM sqlite_master
		WHERE type = 'table' AND name = 'session_project_identity_snapshots'
	`).Scan(&tableCount), "read upgraded schema")
	assert.Equal(t, 1, tableCount)
	coretest.RequireNoError(t, conn.QueryRowContext(t.Context(), `
		SELECT count(*) FROM sqlite_master
		WHERE type = 'table' AND name = 'remote_skipped_files'
	`).Scan(&tableCount), "read unrelated schema")
	assert.Zero(t, tableCount,
		"export upgrade must not initialize unrelated schema")
	var columnCount int
	coretest.RequireNoError(t, conn.QueryRowContext(t.Context(), `
		SELECT count(*) FROM pragma_table_info('project_identity_observations')
		WHERE name = 'checkout_state'
	`).Scan(&columnCount), "read upgraded observation schema")
	assert.Equal(t, 1, columnCount)
	var metadataCount int
	coretest.RequireNoError(t, conn.QueryRowContext(t.Context(), `
		SELECT count(*) FROM archive_metadata
		WHERE key IN ('database_id', 'archive_id', 'archive_salt')
		  AND trim(value) != ''
	`).Scan(&metadataCount), "read initialized export metadata")
	assert.Equal(t, 3, metadataCount)
	var tokens int
	var account, stamp, conversation string
	require.NoError(t, conn.QueryRowContext(t.Context(), `SELECT output_tokens, account_user_id, account_polled_at, conversation_id FROM cursor_usage_events WHERE model='a'`).Scan(&tokens, &account, &stamp, &conversation))
	assert.Equal(t, 7, tokens)
	assert.Empty(t, account)
	assert.Empty(t, stamp)
	assert.Empty(t, conversation)
	require.NoError(t, conn.QueryRowContext(t.Context(), `SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 'cursor_account_polls'`).Scan(&tableCount))
	assert.Equal(t, 1, tableCount)
	require.NoError(t, conn.QueryRowContext(t.Context(), `SELECT count(*) FROM sqlite_master WHERE type = 'index' AND name = 'idx_cursor_account_polls_hour'`).Scan(&tableCount))
	assert.Equal(t, 1, tableCount)
}

func TestWithArchiveSwapDoesNotDeadlockPreviewOrWriteLockedReaders(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	coretest.SeedReclassificationSession(t, d.DB, "wt-1", "archive.example", "/worktrees/service/app", "branch")

	draft := projectdb.WorktreeReclassificationDraft{
		Machine:    "archive.example",
		PathPrefix: "/worktrees/service",
		Project:    "service",
		Enabled:    true,
	}

	closed := make(chan struct{})
	allowReopen := make(chan struct{})
	swapDone := make(chan error, 1)
	go func() {
		swapDone <- d.WithArchiveSwap(ctx, func(swap *db.ArchiveSwap) error {
			if err := swap.Close(ctx); err != nil {
				return err
			}
			close(closed)
			<-allowReopen
			return swap.Reopen()
		})
	}()

	<-closed

	type previewResult struct {
		preview projectdb.WorktreeReclassificationPreview
		err     error
	}
	previewDone := make(chan previewResult, 1)
	go func() {
		p, err := projectdb.New(d.DB).PreviewWorktreeReclassification(ctx, draft)
		previewDone <- previewResult{preview: p, err: err}
	}()

	// InsertMissingModelPricing acquires db.Mu and reads via db.Reader();
	// because WithArchiveSwap holds db.Mu for the entire paused window, it
	// blocks on db.Mu rather than entering paused reads while holding db.Mu.
	pricingDone := make(chan error, 1)
	go func() {
		pricingDone <- d.InsertMissingModelPricing(ctx, []db.ModelPricing{{
			ModelPattern: "swap-regression-model",
		}})
	}()

	select {
	case res := <-previewDone:
		require.Failf(t, "preview returned while swap paused reads", "preview=%+v err=%v", res.preview, res.err)
	case err := <-pricingDone:
		require.Failf(t, "write-locked reader returned while swap held db.Mu", "err=%v", err)
	case <-time.After(100 * time.Millisecond): //nolint:kennlint // deadlinetest: absence check; concurrent preview and write-locked reader must wait without returning early or deadlocking
	}

	close(allowReopen)

	select {
	case err := <-swapDone:
		require.NoError(t, err, "WithArchiveSwap")
	case <-time.After(5 * time.Second):
		require.Fail(t, "WithArchiveSwap stalled waiting for concurrent preview or write-locked reader")
	}

	select {
	case res := <-previewDone:
		require.NoError(t, res.err, "PreviewWorktreeReclassification")
		assert.Equal(t, 1, res.preview.MatchedSessions)
		assert.Equal(t, 1, res.preview.UpdatedSessions)
	case <-time.After(5 * time.Second):
		require.Fail(t, "PreviewWorktreeReclassification did not complete after Reopen")
	}

	select {
	case err := <-pricingDone:
		require.NoError(t, err, "InsertMissingModelPricing")
	case <-time.After(5 * time.Second):
		require.Fail(t, "InsertMissingModelPricing did not complete after WithArchiveSwap")
	}
}

func TestCopyModelPricingFrom(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	// Source DB with pricing rows and a pricing metadata value.
	srcPath := filepath.Join(dir, "src.db")
	srcDB := New(coretest.OpenUnmanaged(t, srcPath, "src"))
	require.NoError(t, srcDB.UpsertModelPricing([]db.ModelPricing{
		{
			ModelPattern:         "claude-opus-4-8",
			InputPerMTok:         money.MustParseDollars("15"),
			OutputPerMTok:        money.MustParseDollars("75"),
			CacheCreationPerMTok: money.MustParseDollars("18.75"),
			CacheReadPerMTok:     money.MustParseDollars("1.5"),
			Bands: []db.PricingBand{{
				AboveInputTokens: 200_000,
				InputPerMTok:     money.MustParseDollars("30"),
			}},
		},
	}), "UpsertModelPricing")
	require.NoError(t, srcDB.SetPricingMeta("_fallback_version", "v42"),
		"SetPricingMeta")
	srcDB.Close()

	// Destination DB with a stale row for the same pattern.
	dstPath := filepath.Join(dir, "dst.db")
	dstDB := New(coretest.OpenUnmanaged(t, dstPath, "dst"))
	defer dstDB.Close()
	require.NoError(t, dstDB.UpsertModelPricing([]db.ModelPricing{
		{ModelPattern: "claude-opus-4-8", InputPerMTok: money.MustParseDollars("1")},
	}), "UpsertModelPricing stale row")

	require.NoError(t, dstDB.CopyModelPricingFrom(t.Context(), srcPath),
		"CopyModelPricingFrom")

	copied, err := dstDB.GetModelPricing("claude-opus-4-8")
	require.NoError(t, err, "GetModelPricing")
	require.NotNil(t, copied, "copied pattern present")
	assert.Equal(t, money.MustParseDollars("15.0"), copied.InputPerMTok,
		"source row replaces stale destination row")
	assert.Equal(t, money.MustParseDollars("75.0"), copied.OutputPerMTok, "output rate")
	require.Len(t, copied.Bands, 1)
	assert.Equal(t, 200_000, copied.Bands[0].AboveInputTokens)
	assert.Equal(t, money.MustParseDollars("30"), copied.Bands[0].InputPerMTok)

	meta, err := dstDB.GetPricingMeta("_fallback_version")
	require.NoError(t, err, "GetPricingMeta")
	assert.Equal(t, "v42", meta, "pricing metadata copied")
}

func TestCopyModelPricingFromRollsBackParentWhenBandCopyFails(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	srcPath := filepath.Join(dir, "legacy.db")
	src := New(coretest.OpenUnmanaged(t, srcPath, "src"))
	require.NoError(t, src.UpsertModelPricing([]db.ModelPricing{{
		ModelPattern: "model",
		InputPerMTok: money.MustParseDollars("1"),
	}}))
	require.NoError(t, src.Close())
	coretest.ExecRawSQLite(t, srcPath, `DROP TABLE model_pricing_bands`)

	dst := New(coretest.OpenUnmanaged(t, filepath.Join(dir, "destination.db"), "dst"))
	defer dst.Close()
	require.NoError(t, dst.UpsertModelPricing([]db.ModelPricing{{
		ModelPattern: "model",
		InputPerMTok: money.MustParseDollars("9"),
	}}))

	err := dst.CopyModelPricingFrom(t.Context(), srcPath)
	require.Error(t, err)
	got, getErr := dst.GetModelPricing("model")
	require.NoError(t, getErr)
	require.NotNil(t, got)

	assert.Equal(t, money.MustParseDollars("9"), got.InputPerMTok)
}
