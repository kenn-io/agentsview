package zed

import (
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
)

type sharedZedProviderFixture struct {
	Root           string
	DBPath         string
	FirstThreadID  string
	SecondThreadID string
}

var sharedZedProviderReadFixture = struct {
	sync.Once
	fixture sharedZedProviderFixture
	err     error
}{}

func zedProviderReadFixture(t *testing.T) sharedZedProviderFixture {
	t.Helper()

	sharedZedProviderReadFixture.Do(func() {
		root := filepath.Join(testkit.SharedDir, "zed-provider-fixture")
		err := os.MkdirAll(root, 0o700)
		if err != nil {
			sharedZedProviderReadFixture.err = err
			return
		}
		testkit.RegisterSharedRoot(root)

		dbPath := filepath.Join(root, zedThreadsDBRelPath)
		if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
			sharedZedProviderReadFixture.err = err
			return
		}

		firstThreadID := "10431c84-c47b-4e6c-b2df-f9f3b9ad025b"
		secondThreadID := "20431c84-c47b-4e6c-b2df-f9f3b9ad025b"
		createZedThreadsDBAt(t, dbPath, []zedTestThread{
			{
				id:        firstThreadID,
				summary:   "First thread",
				createdAt: "2026-06-08T09:12:41Z",
				updatedAt: "2026-06-08T09:14:10Z",
				dataType:  "json",
				data:      []byte(`{"messages":[{"User":{"content":[{"Text":"First"}]}}]}`),
			},
			{
				id:        secondThreadID,
				summary:   "Second thread",
				createdAt: "2026-06-08T09:15:41Z",
				updatedAt: "2026-06-08T09:16:10Z",
				dataType:  "json",
				data:      []byte(`{"messages":[{"User":{"content":[{"Text":"Second"}]}}]}`),
			},
		})
		sharedZedProviderReadFixture.fixture = sharedZedProviderFixture{
			Root:           root,
			DBPath:         dbPath,
			FirstThreadID:  firstThreadID,
			SecondThreadID: secondThreadID,
		}
	})
	require.NoError(t, sharedZedProviderReadFixture.err,
		"create shared zed provider fixture")
	fixture := sharedZedProviderReadFixture.fixture
	root, dbPath := testkit.CopyShared(t, fixture.DBPath, zedThreadsDBRelPath)
	return sharedZedProviderFixture{
		Root:           root,
		DBPath:         dbPath,
		FirstThreadID:  fixture.FirstThreadID,
		SecondThreadID: fixture.SecondThreadID,
	}
}
