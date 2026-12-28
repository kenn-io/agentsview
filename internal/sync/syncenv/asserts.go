package syncenv

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	stdsync "sync"
	"testing"

	"go.kenn.io/agentsview/internal/archivedb"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/sync"
)

// MutateDB executes a single statement against the archive to
// simulate stored-row drift.
func MutateDB(
	t *testing.T, env *Env, query string, args ...any,
) {
	t.Helper()
	err := env.DB.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), query, args...)
		return err
	})
	require.NoError(t, err, "mutate db: %s", query)
}

const TsZero = "2024-01-01T00:00:00Z"

const TsZeroS1 = "2024-01-01T00:00:01Z"

const TsEarly = "2024-01-01T10:00:00Z"

const TsEarlyS1 = "2024-01-01T10:00:01Z"

const TsEarlyS5 = "2024-01-01T10:00:05Z"

func AssertSessionState(t *testing.T, database *archivedb.DB, sessionID string, check func(*db.Session)) {
	t.Helper()
	sess, err := database.GetSession(t.Context(), sessionID)
	require.NoError(t, err, "GetSession(%q)", sessionID)
	require.NotNil(t, sess, "Session %q not found", sessionID)
	if check != nil {
		check(sess)
	}
}

func AssertSessionMessageCount(t *testing.T, database *archivedb.DB, sessionID string, want int) {
	t.Helper()
	AssertSessionState(t, database, sessionID, func(sess *db.Session) {
		assert.Equal(t, want, sess.MessageCount, "session %q message_count", sessionID)
	})
}

func RunSyncAndAssert(t *testing.T, engine *sync.Engine, want sync.SyncStats) sync.SyncStats {
	t.Helper()
	stats := engine.SyncAll(t.Context(), nil)
	diff := cmp.Diff(want, stats,
		cmpopts.IgnoreUnexported(sync.SyncStats{}),
		cmpopts.IgnoreFields(sync.SyncStats{}, "FileFailure"),
	)
	require.Empty(t, diff, "SyncAll() mismatch (-want +got):\n%s", diff)
	return stats
}

func FetchMessages(t *testing.T, database *archivedb.DB, sessionID string) []db.Message {
	t.Helper()
	msgs, err := database.GetAllMessages(t.Context(), sessionID)
	require.NoError(t, err, "GetAllMessages(%q)", sessionID)
	return msgs
}

func CopySQLiteSchemaTemplate(
	t *testing.T,
	path, label string,
	once *stdsync.Once,
	templateBytes *[]byte,
	templateErr *error,
	schema string,
) {
	t.Helper()
	bytes := sqliteSchemaTemplateBytes(
		t, label, once, templateBytes, templateErr, schema,
	)
	require.NoError(t, os.WriteFile(path, bytes, 0o644),
		"copy %s schema template", label)
}

func sqliteSchemaTemplateBytes(
	t *testing.T,
	label string,
	once *stdsync.Once,
	templateBytes *[]byte,
	templateErr *error,
	schema string,
) []byte {
	t.Helper()
	once.Do(func() {
		dir := t.TempDir()

		path := filepath.Join(dir, "template.db")
		d, err := sql.Open("sqlite3", path)
		if err != nil {
			*templateErr = fmt.Errorf("open %s schema template: %w", label, err)
			return
		}
		if _, err = d.ExecContext(t.Context(), schema); err != nil {
			_ = d.Close()
			*templateErr = fmt.Errorf("create %s schema template: %w", label, err)
			return
		}
		if err = d.Close(); err != nil {
			*templateErr = fmt.Errorf("close %s schema template: %w", label, err)
			return
		}
		*templateBytes, err = os.ReadFile(path)
		if err != nil {
			*templateErr = fmt.Errorf("read %s schema template: %w", label, err)
		}
	})
	require.NoError(t, *templateErr, "prepare %s schema template", label)
	require.NotEmpty(t, *templateBytes, "prepare %s schema template", label)
	return *templateBytes
}
