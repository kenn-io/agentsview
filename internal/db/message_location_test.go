package db

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMessageLocationPersists(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	insertSession(t, d, "loc-persist", "proj")
	insertMessages(t, d,
		Message{SessionID: "loc-persist", Ordinal: 0, Role: "user", Content: "first", Cwd: "/work/app", GitBranch: "main"},
		Message{SessionID: "loc-persist", Ordinal: 1, Role: "assistant", Content: "reply", Cwd: "/work/app-fix", GitBranch: "fix/login"},
		// Other agents and older rows leave both empty.
		Message{SessionID: "loc-persist", Ordinal: 2, Role: "user", Content: "plain"},
	)
	msgs, err := d.GetMessages(ctx, "loc-persist", 0, 10, true)
	require.NoError(t, err)
	require.Len(t, msgs, 3)
	assert.Equal(t, [2]string{"/work/app", "main"}, [2]string{msgs[0].Cwd, msgs[0].GitBranch})
	assert.Equal(t, [2]string{"/work/app-fix", "fix/login"}, [2]string{msgs[1].Cwd, msgs[1].GitBranch})
	assert.Equal(t, [2]string{"", ""}, [2]string{msgs[2].Cwd, msgs[2].GitBranch})
}

func TestMessageLocationChangesRowAndFingerprint(t *testing.T) {
	base := Message{SessionID: "s", Ordinal: 3, Role: "assistant", Content: "reply", Model: "m"}
	for _, tc := range []struct {
		name      string
		cwd       string
		gitBranch string
	}{
		{name: "cwd", cwd: "/work/app"},
		{name: "branch", gitBranch: "main"},
		{name: "both", cwd: "/work/app", gitBranch: "main"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			located := base
			located.Cwd, located.GitBranch = tc.cwd, tc.gitBranch
			assert.False(t, messageRowEqual(base, located), "a location change must rewrite the row")
			assert.NotEqual(t,
				MessageComparisonRow(base, nil).Token,
				MessageComparisonRow(located, nil).Token,
				"a location change must change the token fingerprint")
		})
	}
	// A row without a location keeps the encoding it had before the columns existed.
	token := MessageComparisonRow(base, nil).Token
	assert.True(t, strings.HasSuffix(token, "|false|false;"), token)
}

func TestCopyOrphanedDataPreservesMessageLocation(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	srcPath := filepath.Join(dir, "old.db")
	srcDB := testDBAtPath(t, srcPath, "src")
	insertSession(t, srcDB, "loc-orphan", "proj", func(s *Session) { s.MessageCount = 1 })
	insertMessages(t, srcDB, Message{
		SessionID: "loc-orphan", Ordinal: 0, Role: "user", Content: "first",
		Cwd: "/work/app", GitBranch: "main",
	})
	require.NoError(t, srcDB.Close())

	dstDB := testDBAtPath(t, filepath.Join(dir, "new.db"), "dst")
	t.Cleanup(func() { _ = dstDB.Close() })
	count, err := dstDB.CopyOrphanedDataFrom(ctx, srcPath)
	require.NoError(t, err)
	require.Equal(t, 1, count)
	msgs, err := dstDB.GetMessages(ctx, "loc-orphan", 0, 10, true)
	require.NoError(t, err)
	require.Len(t, msgs, 1)
	assert.Equal(t, [2]string{"/work/app", "main"}, [2]string{msgs[0].Cwd, msgs[0].GitBranch})
}
