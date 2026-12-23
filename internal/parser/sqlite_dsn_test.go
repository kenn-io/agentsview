package parser

import (
	"database/sql"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
			assert.Equal(t, tc.want, sqliteURIPath(tc.in))
		})
	}
}

func TestOpenSQLiteWithSpecialCharPath(t *testing.T) {
	t.Parallel()
	// '#' would end the URI path (dropping mode=ro into the fragment) and
	// '%41' would percent-decode to 'A' if the path were not escaped.
	dir := filepath.Join(t.TempDir(), "pro#ject %41")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	dbPath := filepath.Join(dir, "opencode.db")

	writer, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	_, err = writer.ExecContext(t.Context(), "CREATE TABLE t (x INTEGER); INSERT INTO t VALUES (1)")
	require.NoError(t, err)
	require.NoError(t, writer.Close())

	db, err := openOpenCodeDB(dbPath)
	require.NoError(t, err)
	defer db.Close()

	var n int
	require.NoError(t, db.QueryRowContext(t.Context(), "SELECT count(*) FROM t").Scan(&n))
	assert.Equal(t, 1, n)

	_, err = db.ExecContext(t.Context(), "INSERT INTO t VALUES (2)")
	require.Error(t, err, "mode=ro must survive special characters in the path")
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

	reader, err := openSQLiteReadOnly(dbPath, sqliteReadOptions{
		stableSnapshot: true,
		busyTimeoutMS:  3000,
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

// blockSQLiteSharedMemory makes the directory of dbPath read-only, so SQLite
// cannot create the -wal and -shm files it needs to read a WAL database. The
// broken link in place of -shm keeps that true for a test run as root.
func blockSQLiteSharedMemory(t *testing.T, dbPath string) {
	t.Helper()
	dir := filepath.Dir(dbPath)
	require.NoError(t, os.Symlink(filepath.Join(dir, "missing", "shm"), dbPath+"-shm"))
	require.NoError(t, os.Chmod(dir, 0o555))
	t.Cleanup(func() { require.NoError(t, os.Chmod(dir, 0o755)) })
}

func TestOpenSQLiteReadOnlyWithoutSharedMemory(t *testing.T) {
	live := filepath.Join(t.TempDir(), "live.db")
	writer, err := sql.Open("sqlite3", live)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, writer.Close()) })
	writer.SetMaxOpenConns(1)
	mustExec(t, writer, `PRAGMA journal_mode=WAL; PRAGMA wal_autocheckpoint=0;
		CREATE TABLE messages (content TEXT); INSERT INTO messages VALUES ('checkpointed');
		PRAGMA wal_checkpoint(TRUNCATE); INSERT INTO messages VALUES ('only in the WAL')`)
	require.NoError(t, os.WriteFile(live+"-journal", []byte("journal"), 0o600))

	for _, tc := range []struct {
		name, left string
		besideLink bool
		want       int
	}{
		{name: "checkpointed database", want: 1},
		{name: "commit left in the WAL is an error", left: "-wal"},
		{name: "unfinished transaction is an error", left: "-journal"},
		{name: "unfinished transaction beside the link is an error", left: "-journal", besideLink: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			copied, link := filepath.Join(t.TempDir(), "copy.db"), filepath.Join(t.TempDir(), "link.db")
			leftTo, opened := copied+tc.left, link
			if tc.besideLink {
				leftTo = link + tc.left
			}
			if runtime.GOOS == "windows" {
				// SQLite would keep its files beside the link, where nothing blocks them.
				if tc.besideLink {
					t.Skip("the shared memory file beside the link is not blocked")
				}
				opened = copied
			}
			for from, to := range map[string]string{live: copied, live + tc.left: leftTo} {
				data, err := os.ReadFile(from)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(to, data, 0o600))
			}
			blockSQLiteSharedMemory(t, copied)
			require.NoError(t, os.Symlink(copied, link))
			db, err := openSQLiteReadOnly(opened, sqliteReadOptions{})
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, db.Close()) })
			var count int
			err = db.QueryRowContext(t.Context(), "SELECT count(*) FROM messages").Scan(&count)
			assert.Equal(t, tc.want == 0, err != nil, "%v", err)
			assert.Equal(t, tc.want, count)
		})
	}
}
