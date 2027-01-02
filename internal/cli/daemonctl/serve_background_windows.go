//go:build windows

package daemonctl

import (
	"context"
	"errors"
	"log"
	"os"
	"os/exec"
	"strconv"
	"syscall"

	"golang.org/x/sys/windows"
)

const (
	createNewProcessGroup = 0x00000200
	createNoWindow        = 0x08000000
)

func configureServeBackgroundCommand(cmd *exec.Cmd) {
	// Use CREATE_NO_WINDOW rather than DETACHED_PROCESS. A detached
	// process has no console at all, so every console child it spawns
	// (notably git, invoked while resolving a session's repo during
	// sync) forces Windows to allocate a brand-new console window that
	// flashes on screen. CREATE_NO_WINDOW instead gives the daemon a
	// hidden console that those children inherit, so they run without
	// popping a window. CREATE_NEW_PROCESS_GROUP still isolates it from
	// the launching terminal's Ctrl-C.
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: createNoWindow | createNewProcessGroup,
	}
}

func stopEventName(pid int) *uint16 {
	// A stop over SSH can come from a different Windows session.
	name, _ := windows.UTF16PtrFromString(`Global\agentsview-stop-` + strconv.Itoa(pid))
	return name
}

// NotifyStop cancels the server context when serve stop signals its event.
// Console signals can't reach the background server's separate console.
func NotifyStop(ctx context.Context) (context.Context, func()) {
	event, err := windows.CreateEvent(nil, 0, 0, stopEventName(os.Getpid()))
	if err != nil {
		if event != 0 {
			_ = windows.CloseHandle(event)
		}
		log.Printf("creating server stop event: %v", err)
		return ctx, func() {}
	}
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		if _, err := windows.WaitForSingleObject(event, windows.INFINITE); err != nil {
			log.Printf("waiting for server stop event: %v", err)
			return
		}
		cancel()
	}()
	return ctx, func() {
		_ = windows.SetEvent(event)
		<-done
		_ = windows.CloseHandle(event)
		cancel()
	}
}

// Older servers and managed Caddy have no stop event. Kill them immediately.
func terminateProcess(proc *os.Process) error {
	event, err := windows.OpenEvent(windows.EVENT_MODIFY_STATE, false, stopEventName(proc.Pid))
	if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
		return proc.Kill()
	}
	if err == nil {
		err = windows.SetEvent(event)
		_ = windows.CloseHandle(event)
	}
	if err != nil {
		// Let the caller wait and recheck process identity before forcing exit.
		log.Printf("signalling server stop event: %v", err)
	}
	return nil
}
