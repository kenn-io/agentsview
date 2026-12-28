package syncenv

import (
	"database/sql"
	"os"
	"path/filepath"
	stdsync "sync"
	"testing"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/require"
)

type kiroSQLiteTestDB struct {
	Path string
	DB   *sql.DB
}

var kiroSQLiteSchemaOnce stdsync.Once

var kiroSQLiteSchemaBytes []byte

var errKiroSQLiteSchema error

var kiroSQLiteFixtureCache stdsync.Map

const kiroSQLiteSchema = `
	CREATE TABLE conversations_v2 (
		key TEXT NOT NULL,
		conversation_id TEXT NOT NULL,
		value TEXT NOT NULL,
		created_at INTEGER NOT NULL,
		updated_at INTEGER NOT NULL,
		PRIMARY KEY (key, conversation_id)
	);
`

func CreateKiroSQLiteDB(t *testing.T, dir string) *kiroSQLiteTestDB {
	t.Helper()
	path := filepath.Join(dir, "data.sqlite3")
	CopySQLiteSchemaTemplate(
		t, path, "kiro sqlite", &kiroSQLiteSchemaOnce,
		&kiroSQLiteSchemaBytes, &errKiroSQLiteSchema,
		kiroSQLiteSchema,
	)
	d, err := sql.Open("sqlite3", path)
	require.NoError(t, err, "opening kiro sqlite test db")
	fixture := &kiroSQLiteTestDB{Path: path, DB: d}
	t.Cleanup(func() {
		if fixture.DB != nil {
			_ = fixture.DB.Close()
		}
	})
	return fixture
}

func (k *kiroSQLiteTestDB) Close(t *testing.T) {
	t.Helper()
	require.NoError(t, k.DB.Close())
	k.DB = nil
}

func ReadKiroSQLiteFixture(t *testing.T, name string) string {
	t.Helper()
	if v, ok := kiroSQLiteFixtureCache.Load(name); ok {
		return v.(string)
	}
	// Tests run in their package folder, which can be nested below internal/sync.
	path := filepath.Join("..", "parser", "testdata", "kiro_sqlite", name)
	if _, err := os.Stat(path); os.IsNotExist(err) {
		path = filepath.Join("..", path)
	}
	data, err := os.ReadFile(path)
	require.NoError(t, err, "read kiro sqlite fixture %s", name)
	value := string(data)
	v, _ := kiroSQLiteFixtureCache.LoadOrStore(name, value)
	return v.(string)
}

func (ks *kiroSQLiteTestDB) AddSession(
	t *testing.T, key, id, payload string,
	createdAt, updatedAt int64,
) {
	t.Helper()
	_, err := ks.DB.ExecContext(t.Context(),
		`INSERT INTO conversations_v2
			(key, conversation_id, value, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?)`,
		key, id, payload, createdAt, updatedAt,
	)
	require.NoError(t, err, "insert kiro sqlite session")
}

func (ks *kiroSQLiteTestDB) UpdateSession(
	t *testing.T, id, payload string, updatedAt int64,
) {
	t.Helper()
	_, err := ks.DB.ExecContext(t.Context(),
		`UPDATE conversations_v2
		    SET value = ?, updated_at = ?
		  WHERE conversation_id = ?`,
		payload, updatedAt, id,
	)
	require.NoError(t, err, "update kiro sqlite session")
}
