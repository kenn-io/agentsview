//go:build chtest

package clickhouse

import (
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/clickhouse/chtest"
	"go.kenn.io/agentsview/internal/storage"
	"testing"
)

func TestFutureSchemaRefusedByCachedPush(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local, target := seedFixture(t)
	s := newTestSync(t, local, target, storage.PusherOptions{})
	_, err := s.Push(ctx, false, nil)
	require.NoError(t, err)
	conn := chtest.Open(t, target.URL, target.Database)
	require.NoError(t, writeMetadata(ctx, conn, map[string]string{schemaVersionKey: "15"}))
	growSession(t, local, fixtureAlphaID, "new message", "2026-01-11T00:10:00.000Z")
	_, err = s.Push(ctx, false, nil)
	require.Error(t, err)
	meta, err := readMetadata(ctx, conn, schemaVersionKey)
	require.NoError(t, err)
	require.Equal(t, "15", meta[schemaVersionKey])
}
