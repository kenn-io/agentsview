package shelley

import (
	"database/sql"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
)

type sharedShelleyProviderFixture struct {
	Root   string
	DBPath string
}

var sharedShelleyProviderReadFixture = struct {
	sync.Once
	fixture sharedShelleyProviderFixture
	err     error
}{}

func shelleyProviderReadFixture(t *testing.T) sharedShelleyProviderFixture {
	t.Helper()

	sharedShelleyProviderReadFixture.Do(func() {
		root := filepath.Join(testkit.SharedDir, "shelley-provider-fixture")
		err := os.MkdirAll(root, 0o700)
		if err != nil {
			sharedShelleyProviderReadFixture.err = err
			return
		}
		testkit.RegisterSharedRoot(root)

		dbPath := filepath.Join(root, shelleyDBName)
		db, err := sql.Open("sqlite3", dbPath)
		if err != nil {
			sharedShelleyProviderReadFixture.err = err
			return
		}
		defer db.Close()
		if _, err := db.ExecContext(t.Context(), shelleySchema); err != nil {
			sharedShelleyProviderReadFixture.err = err
			return
		}
		seedShelleyMainConversation(t, db)
		seedShelleyConversation(
			t, db, "cAUX1", "Auxiliary", "/home/user/dev/aux",
			"claude-sonnet-4-6", "", true,
			"2026-06-15T11:00:00Z", "2026-06-15T11:03:00Z",
		)
		seedShelleyMessage(t, db, "cAUX1", 1, 1, "user",
			`{"Role":0,"Content":[{"Type":2,"Text":"Aux request"}]}`,
			"", "", "2026-06-15T11:00:00Z")

		sharedShelleyProviderReadFixture.fixture = sharedShelleyProviderFixture{
			Root:   root,
			DBPath: dbPath,
		}
	})
	require.NoError(t, sharedShelleyProviderReadFixture.err,
		"create shared shelley provider fixture")
	fixture := sharedShelleyProviderReadFixture.fixture
	root, dbPath := testkit.CopyShared(t, fixture.DBPath, shelleyDBName)
	return sharedShelleyProviderFixture{
		Root:   root,
		DBPath: dbPath,
	}
}
