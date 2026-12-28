package query

import (
	"context"
	"testing"
	"time"

	"go.kenn.io/agentsview/internal/archivedb"

	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/config"
)

// stubPGReadStore replaces OpenPGReadStore with one that returns store,
// records the PGConfig it was called with, and restores the original on
// cleanup. The caller owns the lifecycle of store; the stub's cleanup only
// flags CleanupCalled so tests can assert the service released the store.
func stubPGReadStore(t *testing.T, store archivedb.Store) *clitest.PGReadStoreStub {
	t.Helper()
	stub := &clitest.PGReadStoreStub{}
	orig := OpenPGReadStore
	OpenPGReadStore = func(
		_ context.Context, _ config.Config, pgCfg config.PGConfig,
	) (archivedb.Store, func(), error) {
		stub.Opened = true
		stub.OpenCount++
		stub.PG = pgCfg
		return store, func() { stub.CleanupCalled = true }, nil
	}
	t.Cleanup(func() { OpenPGReadStore = orig })
	return stub
}

func shortenSessionUsagePoll(t *testing.T) {
	t.Helper()
	previous := SessionUsagePollInterval
	SessionUsagePollInterval = 10 * time.Millisecond
	t.Cleanup(func() { SessionUsagePollInterval = previous })
}
