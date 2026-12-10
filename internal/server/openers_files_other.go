//go:build !windows

package server

import (
	"context"
	"os/exec"

	"go.kenn.io/kit/consolewindow"
)

func filesOpenerCommand(ctx context.Context, bin, dir string) *exec.Cmd {
	return consolewindow.CommandContext(ctx, bin, dir)
}
