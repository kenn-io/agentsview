package db_test

import (
	"database/sql"
	"fmt"
	"testing"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestArchiveOnlyPreservesPendingRebuild(t *testing.T) {
	for _, tc := range []struct {
		name        string
		version     int
		archiveOnly bool
		wantRaw     int
		stale       bool
	}{
		{"pending archive", db.DataVersion - 1, true, (1 << 20) + db.DataVersion - 1, true},
		{"current archive", db.DataVersion, true, (1 << 20) + db.DataVersion, false},
		{"ordinary archive", db.DataVersion, false, db.DataVersion, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := coretest.Open(t)
			ctx := t.Context()
			require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", tc.version))
				return err
			}))
			if tc.archiveOnly {
				require.NoError(t, d.EnableArchiveOnly(ctx))
				require.NoError(t, d.EnableArchiveOnly(ctx))
			}
			path := d.Path()
			require.NoError(t, d.Close())
			reopened, err := db.OpenIsolatedContext(ctx, path)
			require.NoError(t, err)
			defer reopened.Close()
			assert.Equal(t, tc.stale, reopened.NeedsResync())
			var raw int
			require.NoError(t, reopened.Reader().QueryRow(ctx, "PRAGMA user_version").Scan(&raw))
			assert.Equal(t, tc.wantRaw, raw)
			if tc.archiveOnly {
				require.ErrorIs(t, reopened.RequireSourceSync(ctx), db.ErrArchiveOnly)
				assert.Greater(t, raw, db.DataVersion, "readers without archive-only support reject the encoded version")
			} else {
				assert.NoError(t, reopened.RequireSourceSync(ctx))
			}
		})
	}
}
