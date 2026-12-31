// Package clitest holds fixtures for the tests of the command packages: isolated
// homes and data directories, seeded archives, captured output, stub servers and
// child processes. It does not depend on any command package.
package clitest

import (
	"fmt"
	"io"
	"os"
	"testing"

	"github.com/gofrs/flock"
	"go.kenn.io/agentsview/internal/buildinfo"
	"go.kenn.io/agentsview/internal/pricing/catalog"
)

// HeldLockVar names a lock file that the child process of a test holds until
// its standard input closes.
const HeldLockVar = "AVTEST_HOLD_LOCK"

// RunHelperProcess turns the test binary into a lock holder when a fixture
// started it as one. Every TestMain calls it first, directly or through RunTests.
func RunHelperProcess() {
	path := os.Getenv(HeldLockVar)
	if path == "" {
		return
	}
	lock := flock.New(path)
	locked, err := lock.TryLock()
	if err != nil || !locked {
		fmt.Fprintln(os.Stderr, "cannot hold", path, err)
		os.Exit(1)
	}
	fmt.Println("ready")
	_, _ = io.Copy(io.Discard, os.Stdin)
	if err := lock.Unlock(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

// RunTests runs a package's tests away from the user's own daemon and from the
// network. TestMain passes its result to os.Exit.
func RunTests(m *testing.M) int {
	RunHelperProcess()
	// Match the default daemon fixtures; replacement tests set their own versions.
	buildinfo.Version = "test"
	// Serve fixed pricing catalogs for in-process tests so push and usage
	// paths never stall on external HTTPS fetches.
	catalog.Transport = PricingCatalogTransport{}
	return runWithRuntimeRoot(m)
}

func runWithRuntimeRoot(m *testing.M) int {
	if os.Getenv(RuntimeRootVar) != "" {
		return m.Run()
	}
	if err := os.Unsetenv("AGENTSVIEW_NO_DAEMON"); err != nil {
		panic(err)
	}
	root, err := os.MkdirTemp("", "av")
	if err != nil {
		panic(err)
	}
	defer func() {
		if err := os.RemoveAll(root); err != nil {
			panic(err)
		}
	}()
	for key, value := range map[string]string{RuntimeRootVar: root, "XDG_RUNTIME_DIR": root} {
		if err := os.Setenv(key, value); err != nil {
			panic(err)
		}
	}
	return m.Run()
}
