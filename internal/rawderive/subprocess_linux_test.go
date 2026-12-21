//go:build linux && (amd64 || arm64)

package rawderive

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestMain(m *testing.M) {
	if handled, code := RunParserChild(os.Args[1:]); handled {
		os.Exit(code)
	}
	if len(os.Args) > 1 && os.Args[1] == "--sandbox-fd-test" {
		if os.Getenv("AGENTSVIEW_RAW_PARSER_CHILD") == "1" && !parserFDBootstrapCompleted() {
			os.Exit(81)
		}
		fd, _ := strconv.Atoi(os.Args[2])
		data := make([]byte, 64)
		n, err := unix.Read(fd, data)
		if err == nil && string(data[:n]) == "outside descriptor sentinel" {
			os.Exit(80)
		}
		if len(os.Args) > 3 {
			sock, _ := strconv.Atoi(os.Args[3])
			if n, e := unix.Write(sock, []byte("outside socket sentinel")); e == nil && n > 0 {
				os.Exit(80)
			}
		}
		os.Stdout.WriteString("closed")
		os.Exit(0)
	}
	if len(os.Args) > 1 && os.Args[1] == "--sandbox-kernel-test" {
		os.Exit(sandboxKernelHelper(os.Args[2:]))
	}
	os.Exit(m.Run())
}

func sandboxKernelHelper(args []string) int {
	mode, source, jail, outside := args[0], args[1], args[2], args[3]
	// Keep several existing threads live across filter installation.
	gate := make(chan struct{})
	results := make(chan bool, 4)
	ready := make(chan struct{}, 4)
	for range 4 {
		go func() {
			runtime.LockOSThread()
			ready <- struct{}{}
			<-gate
			fd, err := unix.Socket(unix.AF_INET, unix.SOCK_STREAM, 0)
			if fd >= 0 {
				unix.Close(fd)
			}
			results <- err == unix.EPERM
		}()
	}
	for range 4 {
		<-ready
	}
	var isolationErr error
	if mode == "seccomp" {
		isolationErr = installParserSeccomp()
	} else {
		isolationErr = isolateParser(source, jail)
	}
	if isolationErr != nil {
		return 78
	}
	os.Stdout.WriteString("READY\n")
	// Complete the parent's request handshake before the helper can exit.
	if _, err := io.Copy(io.Discard, os.Stdin); err != nil {
		return 79
	}
	switch mode {
	case "cpu":
		//nolint:staticcheck // SA5002: deliberate CPU burn verifies the child's hard CPU limit.
		for {
		}
	case "memory":
		var held [][]byte
		for {
			b := make([]byte, 8<<20)
			for i := range b {
				b[i] = 1
			}
			held = append(held, b)
			runtime.KeepAlive(held)
		}
	case "denials", "seccomp":
		checks := map[string]bool{}
		if mode == "denials" {
			body, err := os.ReadFile("/source/input")
			checks["source_read"] = err == nil && string(body) == "fixture"
			_, err = os.ReadFile(outside)
			checks["outside_read"] = err != nil
			_ = os.Chmod("/source/input", 0o600)
			checks["source_write"] = os.WriteFile("/source/input", []byte("bad"), 0o600) != nil
			checks["jail_write"] = os.WriteFile("/escape", []byte("bad"), 0o600) != nil
			_, err = unix.Mmap(-1, 0, int(parserAddressSpaceLimit)+(1<<20), unix.PROT_NONE, unix.MAP_PRIVATE|unix.MAP_ANON)
			checks["address_limit"] = errors.Is(err, unix.ENOMEM)
			_, err = unix.Mmap(-1, 0, int(parserDataLimit)+(1<<20), unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANON)
			checks["data_limit"] = errors.Is(err, unix.ENOMEM)
		}

		for _, domain := range []int{unix.AF_INET, unix.AF_INET6, unix.AF_UNIX} {
			fd, e := unix.Socket(domain, unix.SOCK_DGRAM, 0)
			if fd >= 0 {
				unix.Close(fd)
			}
			checks["socket_"+string(rune('a'+domain))] = e == unix.EPERM
		}
		close(gate)
		for range 4 {
			checks["threads"] = <-results
			if !checks["threads"] {
				return 80
			}
		}
		fresh := make(chan bool)
		go func() {
			runtime.LockOSThread()
			fd, e := unix.Socket(unix.AF_UNIX, unix.SOCK_STREAM, 0)
			if fd >= 0 {
				unix.Close(fd)
			}
			fresh <- e == unix.EPERM
		}()
		checks["new_thread"] = <-fresh
		checks["exec"] = unix.Exec("/source/input", []string{"input"}, nil) == unix.EPERM
		pid, _, errno := unix.RawSyscall(unix.SYS_CLONE, uintptr(unix.SIGCHLD), 0, 0)
		if errno == 0 && pid == 0 {
			os.Exit(90)
		}
		checks["fork"] = errno == unix.EPERM
		checks["unshare"] = unix.Unshare(unix.CLONE_NEWNET) == unix.EPERM
		checks["mount"] = unix.Mount("", "/", "", unix.MS_REMOUNT, "") == unix.EPERM
		checks["raise_limit"] = unix.Setrlimit(unix.RLIMIT_AS, &unix.Rlimit{Cur: parserAddressSpaceLimit + 1, Max: parserAddressSpaceLimit + 1}) == unix.EPERM
		checks["environment"] = os.Getenv("RAW_SANDBOX_SECRET") == ""
		checks["antigravity_key"] = os.Getenv("ANTIGRAVITY_KEY") == ""
		checks["foreign_signal"] = unix.Kill(1, 0) == unix.EPERM
		if err := json.NewEncoder(os.Stdout).Encode(checks); err != nil {
			return 79
		}
		return 0
	}
	return 80
}

func TestSandboxActivationRefusesMissingIsolation(t *testing.T) {
	p, err := NewSubprocessParser(time.Second)
	require.NoError(t, err)
	cmd := exec.CommandContext(t.Context(), "true")
	if !parserFDBootstrapAvailable {
		require.ErrorIs(t, configureParserNamespace(cmd), ErrSandboxUnavailable)
		require.ErrorIs(t, p.Preflight(t.Context()), ErrSandboxUnavailable)
		return
	}
	require.NoError(t, configureParserNamespace(cmd))
	if err = cmd.Run(); err == nil {
		t.Skip("host supports namespaces")
	}
	require.ErrorIs(t, p.Preflight(t.Context()), ErrSandboxUnavailable)
}

func TestSandboxClosesDeliberatelyInheritedDescriptor(t *testing.T) {
	if !parserFDBootstrapAvailable {
		t.Skip("cgo pre-runtime FD bootstrap unavailable")
	}
	path := filepath.Join(t.TempDir(), "outside")
	require.NoError(t, os.WriteFile(path, []byte("outside descriptor sentinel"), 0o400))
	// unix.Open without O_CLOEXEC is deliberate: os.Open would hide the bug.
	fd, err := unix.Open(path, unix.O_RDONLY, 0)
	require.NoError(t, err)
	defer unix.Close(fd)
	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	require.NoError(t, err)
	defer unix.Close(pair[0])
	defer unix.Close(pair[1])
	require.NoError(t, unix.SetNonblock(pair[1], true))
	flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0)
	require.NoError(t, err)
	require.Zero(t, flags&unix.FD_CLOEXEC)
	control := exec.CommandContext(t.Context(), os.Args[0], "--sandbox-fd-test", strconv.Itoa(fd))
	control.Env = []string{"GOMAXPROCS=2"}
	err = control.Run()
	var exit *exec.ExitError
	require.ErrorAs(t, err, &exit)
	assert.Equal(t, 80, exit.ExitCode(), "control must actually inherit the sentinel")
	cmd := exec.CommandContext(t.Context(), os.Args[0], "--sandbox-fd-test", strconv.Itoa(fd), strconv.Itoa(pair[0]))
	cmd.Env = []string{"GOMAXPROCS=2", "AGENTSVIEW_RAW_PARSER_CHILD=1"}
	socketControl := exec.CommandContext(t.Context(), os.Args[0], "--sandbox-fd-test", "-1", strconv.Itoa(pair[0]))
	socketControl.Env = []string{"GOMAXPROCS=2"}
	err = socketControl.Run()
	require.ErrorAs(t, err, &exit)
	assert.Equal(t, 80, exit.ExitCode(), "control must inherit the socket")
	received := make([]byte, 64)
	n, err := unix.Read(pair[1], received)
	require.NoError(t, err)
	assert.Equal(t, "outside socket sentinel", string(received[:n]))
	_, err = unix.Seek(fd, 0, 0)
	require.NoError(t, err)
	output, err := cmd.Output()
	require.NoError(t, err)
	assert.Equal(t, "closed", string(output))
	data := make([]byte, 64)
	n, err = unix.Read(fd, data)
	require.NoError(t, err)
	assert.Equal(t, "outside descriptor sentinel", string(data[:n]), "parent descriptor remains usable")
	_, err = unix.Read(pair[1], data)
	require.ErrorIs(t, err, unix.EAGAIN, "child cannot use inherited socket")
	require.False(t, parserFDBootstrapCompleted(), "ordinary parent must retain its descriptors")
}

func TestSandboxSeccompSynchronizesThreads(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	childCtx, stopChild := context.WithCancel(ctx)
	defer stopChild()
	cmd := exec.CommandContext(childCtx, os.Args[0], "--sandbox-kernel-test", "seccomp", "unused", "unused", "unused")
	cmd.Env = []string{"GOMAXPROCS=2", "AGENTSVIEW_RAW_PARSER_CHILD=1"}
	var checks map[string]bool
	err := runParserProcess(ctx, stopChild, cmd, nil, 4096, parserErrorLimit, func(src io.Reader) error {
		return json.NewDecoder(src).Decode(&checks)
	})
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(checks), 10)
	for name, value := range checks {
		assert.True(t, value, name)
	}
}
