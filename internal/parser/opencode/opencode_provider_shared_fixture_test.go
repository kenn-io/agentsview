package opencode

import (
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest"
	"go.kenn.io/agentsview/internal/parsertest/opencodefixture"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
)

type sharedOpenCodeSQLiteProviderFixture struct {
	Root              string
	DBPath            string
	TargetSessionID   string
	SessionIDs        []string
	SQLiteVirtualPath string
	AllVirtualPaths   []string
}

var sharedOpenCodeSQLiteProviderReadFixture = struct {
	sync.Once
	fixture sharedOpenCodeSQLiteProviderFixture
	err     error
}{}

func openCodeSQLiteProviderReadFixture(
	t *testing.T,
) sharedOpenCodeSQLiteProviderFixture {
	t.Helper()

	sharedOpenCodeSQLiteProviderReadFixture.Do(func() {
		root := filepath.Join(testkit.SharedDir, "opencode-sqlite-provider-fixture")
		err := os.MkdirAll(root, 0o700)
		if err != nil {
			sharedOpenCodeSQLiteProviderReadFixture.err = err
			return
		}
		testkit.RegisterSharedRoot(root)

		dbPath, seeder, db := opencodefixture.NewDBAt(t, filepath.Join(root, "opencode-local.db"))
		defer db.Close()
		seeder.AddProject("prj_1", "/home/user/code/sqlite-app")

		targetSessionID := "ses_sqlite"
		sessionIDs := []string{targetSessionID, "ses_aux_a", "ses_aux_b"}
		for i, sessionID := range sessionIDs {
			start := int64(1700000000000 + i*1000)
			seeder.AddSession(
				sessionID, "prj_1", "", "Session "+sessionID, start, start+60000,
			)
		}
		seeder.AddMessage("msg_1", targetSessionID, 1700000000000, 1700000000000,
			`{"role":"user"}`)
		seeder.AddPart(
			"prt_1", "msg_1", targetSessionID, 1700000000000, 1700000000000,
			`{"type":"text","text":"Hello from sqlite"}`,
		)

		virtualPaths := make([]string, 0, len(sessionIDs))
		for _, sessionID := range sessionIDs {
			virtualPaths = append(virtualPaths, OpenCodeSQLiteVirtualPath(dbPath, sessionID))
		}
		sharedOpenCodeSQLiteProviderReadFixture.fixture = sharedOpenCodeSQLiteProviderFixture{
			Root:              root,
			DBPath:            dbPath,
			TargetSessionID:   targetSessionID,
			SessionIDs:        sessionIDs,
			SQLiteVirtualPath: OpenCodeSQLiteVirtualPath(dbPath, targetSessionID),
			AllVirtualPaths:   virtualPaths,
		}
	})
	require.NoError(t, sharedOpenCodeSQLiteProviderReadFixture.err,
		"create shared opencode sqlite provider fixture")

	fixture := sharedOpenCodeSQLiteProviderReadFixture.fixture
	root, dbPath := testkit.CopyShared(t, fixture.DBPath, "opencode.db")
	virtualPaths := make([]string, 0, len(fixture.SessionIDs))
	for _, sessionID := range fixture.SessionIDs {
		virtualPaths = append(virtualPaths, OpenCodeSQLiteVirtualPath(dbPath, sessionID))
	}
	return sharedOpenCodeSQLiteProviderFixture{
		Root:              root,
		DBPath:            dbPath,
		TargetSessionID:   fixture.TargetSessionID,
		SessionIDs:        append([]string(nil), fixture.SessionIDs...),
		SQLiteVirtualPath: OpenCodeSQLiteVirtualPath(dbPath, fixture.TargetSessionID),
		AllVirtualPaths:   virtualPaths,
	}
}

func newRemovedOpenCodeDBPath(t *testing.T) (string, string) {
	t.Helper()

	root := t.TempDir()
	dbPath, _, db := opencodefixture.NewDBAt(t, filepath.Join(root, "opencode.db"))
	require.NoError(t, db.Close())
	require.NoError(t, os.Remove(dbPath), "remove sqlite db")
	return root, dbPath
}

func requireContainsSourcePath(t *testing.T, sources []parser.SourceRef, path string) {
	t.Helper()

	require.Contains(t, parsertest.SourceDisplayPaths(sources), path)
}

func requireSourcePathsMatch(t *testing.T, sources []parser.SourceRef, paths []string) {
	t.Helper()

	require.ElementsMatch(t, paths, parsertest.SourceDisplayPaths(sources))
}
