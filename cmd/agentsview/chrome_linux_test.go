//go:build linux && (amd64 || arm64)

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/kit/atomicfile"
	"golang.org/x/sys/unix"
)

const chromeSeccompChildEnv = "AGENTSVIEW_CHROME_SECCOMP_CHILD"

// installChromeNoRenameFlagsSeccomp installs a BPF seccomp filter that returns
// EINVAL for renameat2 syscalls with nonzero flags. Zero-flag renameat2 and all
// other syscalls pass through, so only flagged renames (like RENAME_NOREPLACE)
// are rejected — matching the behavior of NFS and kernels that reject the flag.
func installChromeNoRenameFlagsSeccomp() error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	// seccomp_data holds the syscall number at offset 0 and args from 16, 8
	// bytes each, so renameat2's flags (arg 4) start at 48. The filter skips an
	// arch check because it only runs in this 64-bit test binary.
	f := []unix.SockFilter{
		{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_ABS, K: 0},
		{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, K: uint32(unix.SYS_RENAMEAT2), Jt: 1, Jf: 0},
		{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_ALLOW},
		{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_ABS, K: 48},
		{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, K: 0, Jt: 1, Jf: 0},
		{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_ERRNO | 22},
		{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_ALLOW},
	}
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return err
	}
	program := unix.SockFprog{Len: uint16(len(f)), Filter: &f[0]}
	_, _, errno := unix.Syscall(unix.SYS_SECCOMP, unix.SECCOMP_SET_MODE_FILTER,
		unix.SECCOMP_FILTER_FLAG_TSYNC, uintptr(unsafe.Pointer(&program)))
	runtime.KeepAlive(f)
	if errno != 0 {
		return errno
	}
	return nil
}

// TestPublishChromeExtensionNoRenameFlags swaps the extension where flagged
// renames fail, as on NFS. It runs in a child so the filter spares this process.
func TestPublishChromeExtensionNoRenameFlags(t *testing.T) {
	t.Parallel()
	if os.Getenv(chromeSeccompChildEnv) != "1" {
		cmd := exec.CommandContext(t.Context(), os.Args[0],
			"-test.run=^TestPublishChromeExtensionNoRenameFlags$",
			"-test.timeout=30s",
			"-test.v",
		)
		for _, entry := range os.Environ() {
			key, _, _ := strings.Cut(entry, "=")
			if strings.HasPrefix(key, "AGENTSVIEW_") || key == clitest.RuntimeRootVar {
				continue
			}
			cmd.Env = append(cmd.Env, entry)
		}
		cmd.Env = append(cmd.Env, chromeSeccompChildEnv+"=1", "AGENTSVIEW_NO_DAEMON=1")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", out)
		assert.Contains(t, string(out), "--- PASS: TestPublishChromeExtensionNoRenameFlags")
		return
	}

	require.NoError(t, installChromeNoRenameFlagsSeccomp())

	// The filter is active: a flagged rename fails.
	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	require.NoError(t, os.WriteFile(src, []byte("x"), 0o600))
	require.ErrorIs(t, atomicfile.RenameNoReplace(src, filepath.Join(dir, "dst")), syscall.EINVAL)

	base := t.TempDir()
	tmp := filepath.Join(base, "ext-stage")
	folder := filepath.Join(base, "extension")
	require.NoError(t, os.MkdirAll(filepath.Join(tmp, "new"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(tmp, "new", "a.js"), []byte("fixed"), 0o600))
	require.NoError(t, publishChromeExtension(tmp, folder))
	content, err := os.ReadFile(filepath.Join(folder, "a.js"))
	require.NoError(t, err)
	assert.Equal(t, "fixed", string(content))
}
