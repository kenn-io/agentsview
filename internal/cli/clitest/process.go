package clitest

import (
	"bufio"
	"encoding/json/v2"
	"io"
	"net"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/buildinfo"
	"go.kenn.io/kit/daemon"
)

func StartExternalLockHolderForHardKill(t *testing.T, lockPath string) func() {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(lockPath), 0o700))

	cmd := exec.CommandContext(t.Context(), os.Args[0])
	cmd.Env = append(
		os.Environ(),
		"AGENTSVIEW_TEST_REAL_CLI=",
		HeldLockVar+"="+lockPath,
	)
	stdin, err := cmd.StdinPipe()
	require.NoError(t, err)
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)
	cmd.Stderr = os.Stderr
	require.NoError(t, cmd.Start())

	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	var killOnce sync.Once
	killAndWait := func() {
		killOnce.Do(func() {
			_ = cmd.Process.Kill()
			_ = stdin.Close()
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				require.FailNow(t, "external lock holder did not exit after kill")
			}
		})
	}
	t.Cleanup(killAndWait)

	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		killAndWait()
		require.NoError(t, err)
	}
	if strings.TrimSpace(line) != "ready" {
		killAndWait()
		require.Equal(t, "ready", strings.TrimSpace(line))
	}
	return killAndWait
}

// RequirePOSIXSignals skips the test on platforms without POSIX signal
// semantics, such as graceful SIGTERM termination.
func RequirePOSIXSignals(t *testing.T, reason string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip(reason)
	}
}

// StartSleepProcess starts a long-lived child process and reaps it during
// cleanup. Once signalled, the child becomes a zombie until cleanup reaps it.
func StartSleepProcess(t *testing.T) int {
	t.Helper()
	return startProcessKilledOnCleanup(t, exec.CommandContext(t.Context(), "sleep", "60"))
}

// StartReapedTERMIgnoringProcess starts a child that has installed its SIGTERM
// disposition before returning. The child is reaped concurrently so a test can
// distinguish a running process from one that stopDaemonProcess force-killed.
func StartReapedTERMIgnoringProcess(t *testing.T) (int, <-chan struct{}) {
	t.Helper()

	cmd := exec.CommandContext(t.Context(), "sh", "-c", "trap '' TERM; echo ready; exec sleep 60")
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	ready, err := bufio.NewReader(stdout).ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "ready", strings.TrimSpace(ready))

	reaped := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(reaped)
	}()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		<-reaped
	})
	return cmd.Process.Pid, reaped
}

func startProcessKilledOnCleanup(t *testing.T, cmd *exec.Cmd) int {
	t.Helper()
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	return cmd.Process.Pid
}

// StartReapedSleepProcess starts a long-lived child and reaps it concurrently,
// so the returned channel closes once the signalled child has been reaped.
func StartReapedSleepProcess(t *testing.T) (int, <-chan struct{}) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "sleep", "60")
	require.NoError(t, cmd.Start())
	reaped := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(reaped)
	}()
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	return cmd.Process.Pid, reaped
}

// DeadPID returns a PID that daemon.ProcessAlive reports as dead. Reaping a
// just-started process is not portable here: on Windows, OpenProcess can still
// succeed briefly for a terminated process object.
func DeadPID(t *testing.T) int {
	t.Helper()
	for _, pid := range []int{99999999, 999999999, 1 << 30} {
		if !daemon.ProcessAlive(pid) {
			return pid
		}
	}
	t.Skip("could not find an unused PID for stale runtime test")
	return 0
}

type DaemonEndpoint struct {
	Host string
	Port int
	Addr string
}

// RuntimeRecordOption mutates a daemon.RuntimeRecord built by
// DaemonRuntimeRecord.
type RuntimeRecordOption func(*daemon.RuntimeRecord)

func WithRuntimeVersion(v string) RuntimeRecordOption {
	return func(rec *daemon.RuntimeRecord) { rec.Version = v }
}

func WithRuntimePID(pid int) RuntimeRecordOption {
	return func(rec *daemon.RuntimeRecord) { rec.PID = pid }
}

func WithRuntimeMetadata(key, value string) RuntimeRecordOption {
	return func(rec *daemon.RuntimeRecord) {
		rec.Metadata[key] = value
	}
}

func MismatchedProcessIdentity(
	t *testing.T, identity daemon.ProcessIdentity,
) daemon.ProcessIdentity {
	t.Helper()
	if runtime.GOOS == "linux" {
		fields := strings.Split(string(identity), ":")
		require.Len(t, fields, 4)
		startTicks, err := strconv.ParseUint(fields[3], 10, 64)
		require.NoError(t, err)
		fields[3] = strconv.FormatUint(startTicks+1, 10)
		return daemon.ProcessIdentity(strings.Join(fields, ":"))
	}
	created, err := strconv.ParseUint(string(identity), 10, 64)
	require.NoError(t, err)
	return daemon.ProcessIdentity(strconv.FormatUint(created+1, 10))
}

func StartExternalDaemonStartLockHelper(t *testing.T, lockPath string) io.Closer {
	t.Helper()

	cmd := exec.CommandContext(t.Context(), os.Args[0])
	cmd.Env = append(
		os.Environ(),
		HeldLockVar+"="+lockPath,
	)
	stdin, err := cmd.StdinPipe()
	require.NoError(t, err)
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)
	cmd.Stderr = os.Stderr
	require.NoError(t, cmd.Start())

	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	t.Cleanup(func() {
		_ = stdin.Close()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			_ = cmd.Process.Kill()
			<-done
		}
	})

	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		_ = cmd.Process.Kill()
		require.NoError(t, err)
	}
	if strings.TrimSpace(line) != "ready" {
		_ = cmd.Process.Kill()
		require.Equal(t, "ready", strings.TrimSpace(line))
	}
	return stdin
}

func ServerEndpoint(t *testing.T, ts *httptest.Server) DaemonEndpoint {
	t.Helper()

	u, err := url.Parse(ts.URL)
	require.NoError(t, err)
	host, portText, err := net.SplitHostPort(u.Host)
	require.NoError(t, err)
	port, err := strconv.Atoi(portText)
	require.NoError(t, err)
	return DaemonEndpoint{
		Host: host,
		Port: port,
		Addr: net.JoinHostPort(host, portText),
	}
}

func ReadRuntimeRecord(t *testing.T, path string) daemon.RuntimeRecord {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var rec daemon.RuntimeRecord
	require.NoError(t, json.Unmarshal(data, &rec))
	return rec
}

func AssertPathRemoved(t *testing.T, path string, msgAndArgs ...any) {
	t.Helper()
	_, err := os.Stat(path)
	assert.True(t, os.IsNotExist(err), msgAndArgs...)
}

type DaemonLaunchLock struct {
	Unlocked bool
}

func (l *DaemonLaunchLock) Unlock() error {
	l.Unlocked = true
	return nil
}

func HeldLoopbackPort(t *testing.T) (net.Listener, int) {
	t.Helper()
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := listener.Addr().(*net.TCPAddr).Port
	return listener, port
}

// FakeClock returns a now func that advances only via the returned
// step function, keeping throttle tests deterministic.
func FakeClock(start time.Time) (now func() time.Time, step func(time.Duration)) {
	current := start
	return func() time.Time { return current },
		func(d time.Duration) { current = current.Add(d) }
}

func DaemonRuntimeDir(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "runtime")
}

// FreeTCPListener binds to a free loopback port and returns the
// listener (caller closes) and the port number.
func FreeTCPListener(t *testing.T) (net.Listener, int) {
	t.Helper()
	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { l.Close() })
	port := l.Addr().(*net.TCPAddr).Port
	return l, port
}

// SetTestVersion overrides the package build version for the duration of
// the test and restores it on cleanup.
func SetTestVersion(t *testing.T, value string) {
	t.Helper()
	old := buildinfo.Version
	buildinfo.Version = value
	t.Cleanup(func() { buildinfo.Version = old })
}
