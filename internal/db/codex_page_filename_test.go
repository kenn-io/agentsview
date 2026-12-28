package db_test

import (
	"path/filepath"
	"strconv"
	"testing"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCodexPageUpgradeSkipsFilenameOnlyMetadataMappings(t *testing.T) {
	for _, version := range []int{134, 135, 136} {
		t.Run(strconv.Itoa(version), func(t *testing.T) {
			ctx := t.Context()
			src := coretest.Open(t)
			path := filepath.Join(t.TempDir(), "rollout-2026-09-01T10-00-00-22222222-2222-4222-8222-222222222222.jsonl")
			coretest.InsertSession(t, src, "codex:11111111-1111-4111-8111-111111111111_22222222-2222-4222-8222-222222222222", "project", func(s *db.Session) {
				s.Agent, s.FilePath = "codex", &path
			})
			_, err := src.Writer().Exec(ctx, "PRAGMA user_version="+strconv.Itoa(version))
			require.NoError(t, err)
			dst := coretest.Open(t)
			coretest.InsertSession(t, dst, "codex:22222222-2222-4222-8222-222222222222", "project", func(s *db.Session) {
				s.Agent = "codex"
				s.FilePath = new(filepath.Join(t.TempDir(), filepath.Base(path)))
			})
			conn, err := dst.Writer().Conn(ctx)
			require.NoError(t, err)
			defer conn.Close()
			_, err = conn.ExecContext(ctx, "ATTACH DATABASE ? AS old_db", src.Path())
			require.NoError(t, err)
			_, err = db.PrepareCodexSessionIDMap(ctx, conn, false)
			require.NoError(t, err)
			var mappings int
			require.NoError(t, conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM _codex_session_ids").Scan(&mappings))
			assert.Zero(t, mappings, "a filename alone cannot prove a thread correction")
			_, err = conn.ExecContext(ctx, db.DropCodexSessionIDMapSQL+"; DETACH DATABASE old_db")
			require.NoError(t, err)
		})
	}
}
