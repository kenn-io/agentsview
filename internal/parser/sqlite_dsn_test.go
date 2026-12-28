package parser

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
)

func TestSQLiteURIPath(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{name: "plain", in: "/data/opencode.db", want: "/data/opencode.db"},
		{name: "hash", in: "/data/pro#ject/x.db", want: "/data/pro%23ject/x.db"},
		{name: "question mark", in: "/data/a?b/x.db", want: "/data/a%3Fb/x.db"},
		{name: "percent", in: "/data/100%/x.db", want: "/data/100%25/x.db"},
		{
			name: "percent sequence stays literal",
			in:   "/data/a%3Fb/x.db",
			want: "/data/a%253Fb/x.db",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, SqliteURIPath(tc.in))
		})
	}
}

func TestOpenSQLiteReadOnlyStableSnapshot(t *testing.T) {
	t.Parallel()
	dbPath := filepath.Join(t.TempDir(), "snapshot.db")
	writer, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	_, err = writer.ExecContext(t.Context(), `PRAGMA journal_mode=WAL;
		CREATE TABLE messages (content TEXT);
		INSERT INTO messages VALUES ('snapshot content')`)
	require.NoError(t, err)
	require.NoError(t, writer.Close())

	reader, err := OpenSQLite(dbPath, SqliteReadOptions{
		StableSnapshot: true,
		BusyTimeoutMS:  3000,
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reader.Close()) })
	var content string
	require.NoError(t, reader.QueryRowContext(t.Context(), "SELECT content FROM messages").Scan(&content))
	assert.Equal(t, "snapshot content", content)
	// Immutable archive copies must not create live WAL coordination files.
	assert.NoFileExists(t, dbPath+"-wal")
	assert.NoFileExists(t, dbPath+"-shm")
	_, err = reader.ExecContext(t.Context(), "DELETE FROM messages")
	require.Error(t, err)
}

func newWALSource(t *testing.T) (string, *sql.DB) {
	t.Helper()
	live := filepath.Join(t.TempDir(), "live.db")
	writer, err := sql.Open("sqlite3", live)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, writer.Close()) })
	writer.SetMaxOpenConns(1)
	testkit.MustExec(t, writer, `PRAGMA journal_mode=WAL; PRAGMA wal_autocheckpoint=0;
		CREATE TABLE messages (content TEXT); INSERT INTO messages VALUES ('checkpointed');
		PRAGMA wal_checkpoint(TRUNCATE); INSERT INTO messages VALUES ('only in the WAL')`)
	return live, writer
}

func TestOpenSQLiteReadOnlyWithoutSharedMemory(t *testing.T) {
	live, _ := newWALSource(t)
	require.NoError(t, os.WriteFile(live+"-journal", []byte("journal"), 0o600))

	for _, tc := range []struct {
		name, left string
		besideLink bool
		want       int
	}{
		{name: "checkpointed database", want: 1},
		{name: "commit left in the WAL is an error", left: "-wal"},
		{name: "unfinished transaction is an error", left: "-journal"},
		{name: "commit left in the WAL beside the link is an error", left: "-wal", besideLink: true},
		{name: "unfinished transaction beside the link is an error", left: "-journal", besideLink: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			copied, link := filepath.Join(t.TempDir(), "copy.db"), filepath.Join(t.TempDir(), "link.db")
			leftTo := copied + tc.left
			if tc.besideLink {
				leftTo = link + tc.left
			}
			for from, to := range map[string]string{live: copied, live + tc.left: leftTo} {
				data, err := os.ReadFile(from)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(to, data, 0o600))
			}
			testkit.BlockSQLiteSharedMemory(t, copied)
			require.NoError(t, os.Symlink(copied, link))
			// Windows looks for the shared memory file beside the link.
			testkit.BlockSQLiteSharedMemory(t, link)
			db, err := OpenSQLite(link, SqliteReadOptions{})
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, db.Close()) })
			var count int
			err = db.QueryRowContext(t.Context(), "SELECT count(*) FROM messages").Scan(&count)
			assert.Equal(t, tc.want == 0, err != nil, "%v", err)
			assert.Equal(t, tc.want, count)
		})
	}
}

func readWALMessages(t *testing.T, path string) {
	t.Helper()
	db, err := OpenSQLite(path, SqliteReadOptions{ReadOnlySharedMemory: true})
	require.NoError(t, err)
	defer db.Close()
	var content string
	require.NoError(t, db.QueryRowContext(t.Context(), "SELECT content FROM messages ORDER BY rowid DESC LIMIT 1").Scan(&content))
	require.Equal(t, "only in the WAL", content)
}

func assertSharedMemoryUnchanged(t *testing.T, path string) {
	t.Helper()
	old := time.Unix(1700000000, 0)
	require.NoError(t, os.Chtimes(path+"-shm", old, old))
	readWALMessages(t, path)
	info, err := os.Stat(path + "-shm")
	require.NoError(t, err)
	assert.True(t, info.ModTime().Equal(old), "read rewrote shared memory")
}

func TestOpenSQLiteReadOnlySharedMemory(t *testing.T) {
	t.Parallel()
	live, writer := newWALSource(t)
	copied := filepath.Join(t.TempDir(), "copy.db")
	for _, suffix := range []string{"", "-wal", "-shm"} {
		data, err := os.ReadFile(live + suffix)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(copied+suffix, data, 0o600))
	}
	require.NoError(t, writer.Close())

	t.Run("clean close", func(t *testing.T) {
		t.Parallel()
		readWALMessages(t, live)
		assertSharedMemoryUnchanged(t, live)
	})
	t.Run("uncheckpointed WAL", func(t *testing.T) {
		t.Parallel()
		assertSharedMemoryUnchanged(t, copied)
		require.NoError(t, os.Remove(copied+"-shm"))
		readWALMessages(t, copied)
	})
}
