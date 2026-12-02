//go:build chtest

package clickhouse

import (
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/clickhouse/chtest"
	"go.kenn.io/agentsview/internal/storage"
)

func TestRecoveryAdvancesFutureCutoff(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local, target := seedFixture(t)
	s := newTestSync(t, local, target, storage.PusherOptions{})
	_, err := s.Push(ctx, false, nil)
	require.NoError(t, err)
	conn := chtest.Open(t, target.URL, target.Database)

	before, err := local.MirrorClockBackGeneration(ctx)
	require.NoError(t, err)
	future := time.Now().UTC().Add(24 * time.Hour)
	futureCutoff := future.Format("2006-01-02T15:04:05.000Z")
	futureVersion := uint64(future.UnixNano())
	require.NoError(t, writeMetadataVersion(ctx, conn, map[string]string{
		s.archiveKey(lastPushCutoffKeyBase): futureCutoff,
		s.archiveKey(clockBackSeenKeyBase):  before,
	}, futureVersion))
	require.NoError(t, local.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`UPDATE archive_metadata SET value = ? WHERE key = 'mirror_clock_high_water'`, futureCutoff,
		)
		return err
	}))
	firstName := "published during recovery"
	require.NoError(t, local.RenameSession(ctx, fixtureBetaID, &firstName))
	after, err := local.MirrorClockBackGeneration(ctx)
	require.NoError(t, err)
	assert.NotEqual(t, before, after, "the worker write records the corrected clock")

	result, err := s.PushWithOptions(ctx, changeTriggered, nil)
	require.NoError(t, err)
	assert.True(t, result.Full, "the changed generation should force recovery")
	var recoveryName string
	require.NoError(t, conn.QueryRowContext(ctx,
		`SELECT coalesce(display_name, '') FROM sessions FINAL WHERE id = ?`, fixtureBetaID,
	).Scan(&recoveryName))
	assert.Equal(t, firstName, recoveryName, "the recovery push includes the edit that exposed the future cutoff")
	var cutoff string
	var cutoffVersion uint64
	require.NoError(t, conn.QueryRowContext(ctx,
		`SELECT value, push_version FROM sync_metadata FINAL WHERE key = ?`,
		s.archiveKey(lastPushCutoffKeyBase),
	).Scan(&cutoff, &cutoffVersion))
	assert.Less(t, cutoff, futureCutoff)
	var seen string
	var seenVersion uint64
	require.NoError(t, conn.QueryRowContext(ctx,
		`SELECT value, push_version FROM sync_metadata FINAL WHERE key = ?`,
		s.archiveKey(clockBackSeenKeyBase),
	).Scan(&seen, &seenVersion))
	assert.Equal(t, after, seen, "the mirror records the new rollback generation")
	assert.GreaterOrEqual(t, cutoffVersion, futureVersion)
	assert.GreaterOrEqual(t, seenVersion, futureVersion)

	laterName := "edited after recovery"
	require.NoError(t, local.RenameSession(ctx, fixtureAlphaID, &laterName))
	result, err = s.PushWithOptions(ctx, changeTriggered, nil)
	require.NoError(t, err)
	var mirroredName string
	require.NoError(t, conn.QueryRowContext(ctx,
		`SELECT coalesce(display_name, '') FROM sessions FINAL WHERE id = ?`, fixtureAlphaID,
	).Scan(&mirroredName))
	assert.Equal(t, laterName, mirroredName,
		"acknowledging rollback must not leave the next real edit behind the saved future cutoff")
	assert.Positive(t, result.SessionsPushed)
	var nextCutoffVersion uint64
	require.NoError(t, conn.QueryRowContext(ctx,
		`SELECT push_version FROM sync_metadata FINAL WHERE key = ?`, s.archiveKey(lastPushCutoffKeyBase),
	).Scan(&nextCutoffVersion))
	assert.Greater(t, nextCutoffVersion, cutoffVersion)
	result, err = s.PushWithOptions(ctx, changeTriggered, nil)
	require.NoError(t, err)
	assert.False(t, result.Full)
	assert.Zero(t, result.SessionsPushed)
}
