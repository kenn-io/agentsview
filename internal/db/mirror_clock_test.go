//go:build fts5

package db

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestClockBackTriggerFires(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	insertSession(t, d, "one", "project")
	insertSession(t, d, "parent", "project")
	cases := []struct {
		name  string
		write func()
	}{
		{"insert", func() { insertSession(t, d, "two", "project") }},
		{"rename", func() { name := "renamed"; require.NoError(t, d.RenameSession(ctx, "one", &name)) }},
		{"label", func() { _, err := d.SetSessionLabels(ctx, "one", []string{"label"}); require.NoError(t, err) }},
		{"external parent", func() { _, err := d.SetSessionExternalParent(ctx, "one", "parent"); require.NoError(t, err) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := d.getWriter().Exec(ctx, `INSERT INTO archive_metadata(key,value) VALUES ('mirror_clock_high_water', ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`, time.Now().UTC().Add(24*time.Hour).Format(mirrorWindowBoundLayout))
			require.NoError(t, err)
			_, err = d.getWriter().Exec(ctx, `UPDATE archive_metadata SET value = '1' WHERE key = 'mirror_clock_back_generation'`)
			require.NoError(t, err)
			tc.write()
			token, err := d.MirrorClockBackGeneration(ctx)
			require.NoError(t, err)
			assert.NotEqual(t, "1", token)
			_, err = d.getWriter().Exec(ctx, `UPDATE archive_metadata SET value = '1' WHERE key = 'mirror_clock_back_generation'`)
			require.NoError(t, err)
			_, err = d.getWriter().Exec(ctx, `UPDATE sessions SET sync_marker = sync_marker WHERE id = 'one'`)
			require.NoError(t, err)
			token, err = d.MirrorClockBackGeneration(ctx)
			require.NoError(t, err)
			assert.Equal(t, "1", token)
		})
	}
}

func TestClockBackUnchangedUpsert(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	insertSession(t, d, "one", "project")
	_, err := d.getWriter().Exec(ctx, `INSERT INTO archive_metadata(key,value) VALUES ('mirror_clock_high_water', '9999-01-01T00:00:00.000Z')`)
	require.NoError(t, err)
	before, err := d.MirrorClockBackGeneration(ctx)
	require.NoError(t, err)
	insertSession(t, d, "one", "project")
	after, err := d.MirrorClockBackGeneration(ctx)
	require.NoError(t, err)
	assert.Equal(t, before, after)
}

func TestClockBackChangedSessionKeepsEqualMarker(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	insertSession(t, d, "one", "project")
	_, err := d.getWriter().Exec(ctx, `UPDATE sessions SET file_mtime = 4102444800000000000 WHERE id = 'one'`)
	require.NoError(t, err)
	_, err = d.getWriter().Exec(ctx, `INSERT INTO archive_metadata(key,value) VALUES ('mirror_clock_high_water', '9999-01-01T00:00:00.000Z')`)
	require.NoError(t, err)
	before, err := d.MirrorClockBackGeneration(ctx)
	require.NoError(t, err)
	insertSession(t, d, "one", "project", func(s *Session) { s.MessageCount = 2; s.FileMtime = new(int64(4102444800000000000)) })
	after, err := d.MirrorClockBackGeneration(ctx)
	require.NoError(t, err)
	assert.NotEqual(t, before, after)
}

func TestClockBackQuietOnNormalClock(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	insertSession(t, d, "one", "project")
	token, err := d.MirrorClockBackGeneration(ctx)
	require.NoError(t, err)
	assert.Equal(t, "1", token)
	_, err = d.getWriter().Exec(ctx, `INSERT INTO archive_metadata(key,value) VALUES ('mirror_clock_high_water', ?)`, time.Now().UTC().Add(-24*time.Hour).Format(mirrorWindowBoundLayout))
	require.NoError(t, err)
	_, err = d.getWriter().Exec(ctx, `UPDATE sessions SET sync_marker = sync_marker WHERE id = 'one'`)
	require.NoError(t, err)
	token, err = d.MirrorClockBackGeneration(ctx)
	require.NoError(t, err)
	assert.Equal(t, "1", token)
}

func TestMirrorPushCutoffRaisesHighWaterNeverLowers(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	cutoff, err := d.MirrorPushCutoff(ctx)
	require.NoError(t, err)
	var high string
	require.NoError(t, d.getReader().QueryRow(ctx, `SELECT value FROM archive_metadata WHERE key = 'mirror_clock_high_water'`).Scan(&high))
	assert.Equal(t, cutoff, high)
	future := time.Now().UTC().Add(24 * time.Hour).Format(mirrorWindowBoundLayout)
	_, err = d.getWriter().Exec(ctx, `UPDATE archive_metadata SET value = ? WHERE key = 'mirror_clock_high_water'`, future)
	require.NoError(t, err)
	_, err = d.MirrorPushCutoff(ctx)
	require.NoError(t, err)
	require.NoError(t, d.getReader().QueryRow(ctx, `SELECT value FROM archive_metadata WHERE key = 'mirror_clock_high_water'`).Scan(&high))
	assert.Equal(t, future, high)
}

func TestOpenKeepsExistingToken(t *testing.T) {
	path := filepath.Join(t.TempDir(), "archive.db")
	d, err := Open(t.Context(), path)
	require.NoError(t, err)
	_, err = d.getWriter().Exec(t.Context(), `UPDATE archive_metadata SET value = '42' WHERE key = 'mirror_clock_back_generation'`)
	require.NoError(t, err)
	require.NoError(t, d.Close())
	d, err = Open(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.Close()) })
	token, err := d.MirrorClockBackGeneration(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "42", token)
}

func TestClockBackGenerationDistinguishesSameMillisecond(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	insertSession(t, d, "a", "project")
	insertSession(t, d, "b", "project")
	_, err := d.getWriter().Exec(ctx, `
		CREATE TABLE rollback_events(value TEXT);
		CREATE TRIGGER test_high_water BEFORE UPDATE OF sync_marker ON sessions BEGIN
			INSERT INTO archive_metadata(key, value) VALUES ('mirror_clock_high_water', '9999-01-01T00:00:00.000Z') ON CONFLICT(key) DO UPDATE SET value=excluded.value;
		END;
		CREATE TRIGGER test_rollback_events AFTER UPDATE OF value ON archive_metadata WHEN NEW.key='mirror_clock_back_generation' BEGIN
			INSERT INTO rollback_events(value) VALUES (NEW.value);
		END;
		UPDATE sessions SET sync_marker=sync_marker WHERE id IN ('a', 'b');`)
	require.NoError(t, err)
	rows, err := d.getReader().QueryContext(ctx, `SELECT value FROM rollback_events`)
	require.NoError(t, err)
	defer rows.Close()
	var values []string
	for rows.Next() {
		var value string
		require.NoError(t, rows.Scan(&value))
		values = append(values, value)
	}
	require.NoError(t, rows.Err())
	require.Len(t, values, 2)
	assert.NotEqual(t, values[0], values[1], "each rollback must have a distinct identity even within one SQLite statement")
}

func TestClockBackDataVersion200Scope(t *testing.T) {
	require.Equal(t, 200, CurrentDataVersion())
	assert.Empty(t, ScopedDataVersionProviders(199, 200))
	_, ok := dataVersionScopes[200]
	assert.True(t, ok)
}

func TestClockBackUpgradeFrom199PreservesSessions(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "archive.db")
	d, err := Open(ctx, path)
	require.NoError(t, err)
	insertSession(t, d, "one", "project")
	_, err = d.getWriter().Exec(ctx, `UPDATE sessions SET data_version=199 WHERE id='one'; PRAGMA user_version=199`)
	require.NoError(t, err)
	require.NoError(t, d.Close())
	needsSync, full, _, err := ArchiveResyncState(ctx, path)
	require.NoError(t, err)
	assert.False(t, needsSync)
	assert.False(t, full)
	d, err = Open(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.Close()) })
	var version, sessionVersion int
	require.NoError(t, d.getReader().QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version))
	require.NoError(t, d.getReader().QueryRowContext(ctx, `SELECT data_version FROM sessions WHERE id='one'`).Scan(&sessionVersion))
	assert.Equal(t, 200, version)
	assert.Equal(t, 200, sessionVersion)
	pending, err := d.ScopedUpgradePending(ctx)
	require.NoError(t, err)
	assert.False(t, pending)
}
