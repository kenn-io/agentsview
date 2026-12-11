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
	// seccomp_data layout: nr@0, arch@4, ip@8, args[0..5]@16 (8 bytes each).
	// renameat2 arg[4] (flags) is at offset 16+4*8=48; BPF_W loads low 32 bits.
	f := []unix.SockFilter{
		{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_ABS, K: 4},
		{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, K: chromeTestAuditArch, Jt: 1, Jf: 0},
		{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_ALLOW},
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

// TestPublishChromeExtensionNoRenameFlags proves that:
//  1. atomicfile.RenameNoReplace (which calls renameat2 RENAME_NOREPLACE) fails
//     with EINVAL when flagged renameat2 is blocked — the old code path's failure mode.
//  2. publishChromeExtension succeeds in the same environment because it uses
//     os.Rename (which calls rename(2), not renameat2) instead.
//
// The filter runs in a subprocess so TSYNC does not affect the parent test process.
func TestPublishChromeExtensionNoRenameFlags(t *testing.T) {
	if os.Getenv(chromeSeccompChildEnv) != "1" {
		cmd := exec.CommandContext(t.Context(), os.Args[0],
			"-test.run=^TestPublishChromeExtensionNoRenameFlags$",
			"-test.timeout=30s",
			"-test.v",
		)
		for _, entry := range os.Environ() {
			key, _, _ := strings.Cut(entry, "=")
			if strings.HasPrefix(key, "AGENTSVIEW_") || key == testRuntimeRootVar {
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

	// RenameNoReplace calls renameat2(RENAME_NOREPLACE) → EINVAL under filter.
	// This is the failure mode that broke first-install on NFS and under some seccomp policies.
	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	require.NoError(t, os.WriteFile(src, []byte("x"), 0o600))
	err := atomicfile.RenameNoReplace(src, filepath.Join(dir, "dst"))
	require.Error(t, err, "RenameNoReplace must fail under flagged-rename filter")
	var linkErr *os.LinkError
	require.ErrorAs(t, err, &linkErr)
	assert.ErrorIs(t, linkErr.Err, syscall.EINVAL, "expected EINVAL from flagged renameat2 rejection")

	// publishChromeExtension uses os.Rename → calls rename(2), not renameat2 → succeeds.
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
