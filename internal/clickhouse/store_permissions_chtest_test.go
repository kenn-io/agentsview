//go:build chtest

package clickhouse

import (
	"context"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/clickhouse/chtest"
	"go.kenn.io/agentsview/internal/db"
)

func TestNewStoreRequiresActivityPartsRead(t *testing.T) {
	t.Parallel()
	dsn, database := chtest.FreshDatabase(t)
	admin := chtest.Open(t, dsn, database)
	ctx := t.Context()
	require.NoError(t, EnsureSchemaOn(ctx, admin))
	user := database + "_reader"
	_, err := admin.ExecContext(ctx, "CREATE USER "+user+" IDENTIFIED WITH no_password")
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := admin.ExecContext(context.WithoutCancel(t.Context()), "DROP USER "+user)
		require.NoError(t, err)
	})
	_, err = admin.ExecContext(ctx, "GRANT SELECT ON "+database+".* TO "+user)
	require.NoError(t, err)
	parsed, err := url.Parse(dsn)
	require.NoError(t, err)
	parsed.User = url.User(user)
	target := Target{URL: parsed.String(), Database: database}

	store, err := NewStore(ctx, target)
	if store != nil {
		require.NoError(t, store.Close())
	}
	require.ErrorContains(t, err, "GRANT SELECT ON system.parts")

	_, err = admin.ExecContext(ctx, "GRANT SELECT ON system.parts TO "+user)
	require.NoError(t, err)
	store, err = NewStore(ctx, target)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	_, err = store.ActivityReportSourceProbe(ctx)
	require.NoError(t, err)

	// A read-only serve role cannot inspect system.data_skipping_indices.
	_, err = admin.ExecContext(ctx, `INSERT INTO sessions (id, project, machine, agent, message_count, user_message_count)
		VALUES ('s', 'project', 'machine', 'claude', 2, 2)`)
	require.NoError(t, err)
	body := "caption (data:image/png;base64," + strings.Repeat("payloadA", 50) + ") closingword"
	_, err = admin.ExecContext(ctx, `INSERT INTO messages (id, session_id, ordinal, role, content)
		VALUES (1, 's', 0, 'user', ?)`, body)
	require.NoError(t, err)
	for _, mode := range []string{"substring", "fts", "hybrid", "regex"} {
		t.Run(mode, func(t *testing.T) {
			f := db.ContentSearchFilter{Mode: mode, Pattern: "closingword", KeywordOnly: mode == "hybrid"}
			page, err := store.SearchContent(t.Context(), f)
			require.NoError(t, err)
			require.Len(t, page.Matches, 1)
			require.Equal(t, "s", page.Matches[0].SessionID)
			require.NotContains(t, page.Matches[0].Snippet, "payloadA")
			f.Pattern = "payloadA"
			page, err = store.SearchContent(t.Context(), f)
			require.NoError(t, err)
			require.Empty(t, page.Matches)
		})
	}
}
