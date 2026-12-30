package daemonctl

import (
	"context"

	"go.kenn.io/agentsview/internal/cli/runtimestate"
)

// Names for the tests in package daemonctl_test, which use daemontest. That
// package imports this one, so tests inside this package cannot use it.
var (
	PersistDaemonRuntime = persistDaemonRuntime
	ProbeDaemonRecord    = probeDaemonRecord
	RunDaemonStart       = runDaemonStart
)

// SetWritableRuntime replaces the lookup of the running writable daemon.
func (d *DaemonCommandDeps) SetWritableRuntime(
	find func(context.Context, string, string) *runtimestate.DaemonRuntime,
) {
	d.writableRuntime = find
}
