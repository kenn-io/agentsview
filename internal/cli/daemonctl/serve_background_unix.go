//go:build !windows

package daemonctl

import (
	"context"
	"os"
	"os/exec"
	"syscall"
)

func configureServeBackgroundCommand(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}

// NotifyStop needs no extra listener because the server already traps SIGTERM.
func NotifyStop(ctx context.Context) (context.Context, func()) {
	return ctx, func() {}
}

// terminateProcess asks the server to shut down gracefully. The server traps
// SIGTERM and exits cleanly, removing its runtime record.
func terminateProcess(proc *os.Process) error {
	return proc.Signal(syscall.SIGTERM)
}
