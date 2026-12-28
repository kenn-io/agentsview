package clitest

import (
	"context"
	"errors"
	"testing"
	"time"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/cli/runtimestate"
	"go.kenn.io/agentsview/internal/config"
)

// Swap sets *target to value for the test and restores it on cleanup. Tests
// pass the variable of a command package, which this package cannot import.
func Swap[T any](t *testing.T, target *T, value T) {
	t.Helper()
	previous := *target
	*target = value
	t.Cleanup(func() { *target = previous })
}

// RefuseBackgroundServe returns a background-serve hook that fails with msg.
func RefuseBackgroundServe(msg string) func(
	context.Context, *config.Config, time.Duration, bool,
) (*runtimestate.DaemonRuntime, error) {
	return func(context.Context, *config.Config, time.Duration, bool) (*runtimestate.DaemonRuntime, error) {
		return nil, errors.New(msg)
	}
}

// StubPGReadStore replaces open, which is &query.OpenPGReadStore, with one that
// returns store, records the PGConfig it was called with, and restores the
// original on cleanup. The caller owns the lifecycle of store; the stub's
// cleanup only flags CleanupCalled so tests can assert the service released the
// store.
func StubPGReadStore(
	t *testing.T,
	open *func(context.Context, config.Config, config.PGConfig) (archivedb.Store, func(), error),
	store archivedb.Store,
) *PGReadStoreStub {
	t.Helper()
	stub := &PGReadStoreStub{}
	Swap(t, open, func(
		_ context.Context, _ config.Config, pgCfg config.PGConfig,
	) (archivedb.Store, func(), error) {
		stub.Opened = true
		stub.OpenCount++
		stub.PG = pgCfg
		return store, func() { stub.CleanupCalled = true }, nil
	})
	return stub
}
