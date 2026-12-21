package db

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResolveRecordedPath(t *testing.T) {
	for _, tc := range []struct{ p, c, w string }{
		{"cfg.toml", "/w", "/w/cfg.toml"}, {"./cfg.toml", "/w", "/w/cfg.toml"}, {"../cfg.toml", "/w/sub", "/w/cfg.toml"}, {"/w/./cfg.toml", "", "/w/cfg.toml"}, {`/w/a\b`, "", `/w/a\b`}, {`a\b`, `C:\w`, "c:/w/a/b"}, {`C:\w\CFG.toml`, "", "c:/w/cfg.toml"}, {`C:\w\..\..\cfg`, "", "c:/cfg"}, {`\\host\share\a\..\..\cfg`, "", "//host/share/cfg"}, {"cfg.toml", "", "cfg.toml"},
	} {
		assert.Equal(t, tc.w, ResolveRecordedPath(tc.p, tc.c), "%s", tc.p)
	}
}

func TestFileHistory(t *testing.T) {
	d := testDB(t)
	for i := 0; i < 25; i++ {
		seedEdit(t, d, "project", fmt.Sprintf("s%02d", i), 1, 0, "cfg.toml", "2024-01-01T10:00:05Z")
		_, err := d.getWriter().Exec(t.Context(), `UPDATE sessions SET cwd='/w' WHERE id=?`, fmt.Sprintf("s%02d", i))
		require.NoError(t, err)
	}
	seedEdit(t, d, "other", "new", 1, 0, "/w/cfg.toml", "2024-01-01T10:00:05.5Z")
	seedEdit(t, d, "other", "old", 1, 0, "/w/cfg.toml", "2024-01-01T12:00:04.5+02:00")
	seedEdit(t, d, "other", "wrong", 1, 0, "/other/cfg.toml", "2024-01-01T12:00:00Z")
	seedEditTrashed(t, d, "other", "trashed", 1, 0, "/w/cfg.toml", "2024-01-01T12:00:00Z")
	p := FileHistoryParams{Path: "/w/cfg.toml", Limit: 20}
	a, err := d.FileHistory(t.Context(), p)
	require.NoError(t, err)
	assert.Equal(t, 27, a.Total)
	assert.Equal(t, 27, a.EditCount)
	assert.True(t, a.HasMore)
	assert.Equal(t, "new", a.Calls[0].SessionID)
	p.Offset = 20
	b, err := d.FileHistory(t.Context(), p)
	require.NoError(t, err)
	assert.Len(t, b.Calls, 7)
	assert.False(t, b.HasMore)
	assert.Equal(t, "old", b.Calls[6].SessionID)
	p.Offset = 0
	p.Since = time.Date(2024, 1, 1, 10, 0, 5, 0, time.UTC)
	c, err := d.FileHistory(t.Context(), p)
	require.NoError(t, err)
	assert.Equal(t, 26, c.Total)
}

func TestFileHistoryWindowsPaths(t *testing.T) {
	d := testDB(t)
	seedEdit(t, d, "project", "network", 1, 0, `\\server\share\config.toml`, "2024-01-01T10:00:00Z")
	seedEdit(t, d, "project", "unicode", 1, 0, `C:\work\K.txt`, "2024-01-01T10:00:00Z")
	for _, tc := range []struct{ path, session string }{
		{"//server/share/config.toml", "network"},
		{`C:\work\k.txt`, "unicode"},
	} {
		t.Run(tc.session, func(t *testing.T) {
			result, err := d.FileHistory(t.Context(), FileHistoryParams{Path: tc.path, Limit: 20})
			require.NoError(t, err)
			require.Len(t, result.Calls, 1)
			assert.Equal(t, tc.session, result.Calls[0].SessionID)
		})
	}
}

func TestResolveRecordedPathDoubleSlashPOSIX(t *testing.T) {
	assert.Equal(t, "/Tmp/Foo.txt", ResolveRecordedPath("//Tmp/Foo.txt", "/work"))
}
