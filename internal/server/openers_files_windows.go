//go:build windows

package server

import (
	"context"
	"os/exec"
	"syscall"

	"go.kenn.io/kit/consolewindow"
)

// filesOpenerCommand runs Explorer with the folder in double quotes.
// Go quotes an argument only when it has spaces, and Explorer reads an
// unquoted comma as a separator, so it would open C:\work\a for the
// folder C:\work\a,b.
func filesOpenerCommand(ctx context.Context, bin, dir string) *exec.Cmd {
	cmd := consolewindow.CommandContext(ctx, bin)
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CmdLine = syscall.EscapeArg(bin) + ` "` + dir + `"`
	return cmd
}
