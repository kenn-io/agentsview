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
		{"unchanged upsert", func() { insertSession(t, d, "one", "project") }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := d.getWriter().Exec(ctx, `INSERT INTO archive_metadata(key,value) VALUES ('mirror_clock_high_water', ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`, time.Now().UTC().Add(24*time.Hour).Format(mirrorWindowBoundLayout))
			require.NoError(t, err)
			_, err = d.getWriter().Exec(ctx, `UPDATE archive_metadata SET value = 'old' WHERE key = 'mirror_clock_back_at'`)
			require.NoError(t, err)
			tc.write()
			token, err := d.MirrorClockBackAt(ctx)
			require.NoError(t, err)
			assert.NotEqual(t, "old", token)
			_, err = d.getWriter().Exec(ctx, `UPDATE archive_metadata SET value = 'old' WHERE key = 'mirror_clock_back_at'`)
			require.NoError(t, err)
			_, err = d.getWriter().Exec(ctx, `UPDATE sessions SET sync_marker = sync_marker WHERE id = 'one'`)
			require.NoError(t, err)
			token, err = d.MirrorClockBackAt(ctx)
			require.NoError(t, err)
			assert.Equal(t, "old", token)
		})
	}
}

func TestClockBackQuietOnNormalClock(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	insertSession(t, d, "one", "project")
	token, err := d.MirrorClockBackAt(ctx)
	require.NoError(t, err)
	assert.Equal(t, "upgrade", token)
	_, err = d.getWriter().Exec(ctx, `INSERT INTO archive_metadata(key,value) VALUES ('mirror_clock_high_water', ?)`, time.Now().UTC().Add(-24*time.Hour).Format(mirrorWindowBoundLayout))
	require.NoError(t, err)
	_, err = d.getWriter().Exec(ctx, `UPDATE sessions SET sync_marker = sync_marker WHERE id = 'one'`)
	require.NoError(t, err)
	token, err = d.MirrorClockBackAt(ctx)
	require.NoError(t, err)
	assert.Equal(t, "upgrade", token)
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
	_, err = d.getWriter().Exec(t.Context(), `UPDATE archive_metadata SET value = 'existing' WHERE key = 'mirror_clock_back_at'`)
	require.NoError(t, err)
	require.NoError(t, d.Close())
	d, err = Open(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.Close()) })
	token, err := d.MirrorClockBackAt(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "existing", token)
}
