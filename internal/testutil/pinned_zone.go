package testutil

import (
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/consolewindow"
)

// pinnedZoneEnv holds the UTC offset in hours that a child test process uses as
// time.Local.
const pinnedZoneEnv = "AGENTSVIEW_PARSER_TEST_UTC_OFFSET"

// InPinnedZone reports whether this process already has time.Local set offset
// hours from UTC. Otherwise it reruns the calling top-level test in a child
// process that does, fails t if the child fails, and returns false. Writing
// time.Local during a test races with goroutines left by earlier tests.
func InPinnedZone(t *testing.T, offset int) bool {
	t.Helper()

	if os.Getenv(pinnedZoneEnv) != "" {
		return true
	}
	exe, err := os.Executable()
	require.NoError(t, err)
	args := []string{"-test.run=^" + t.Name() + "$", "-test.count=1"}
	if testing.Verbose() {
		args = append(args, "-test.v")
	}
	if deadline, ok := t.Deadline(); ok {
		args = append(args, "-test.timeout="+time.Until(deadline).String())
	}
	cmd := consolewindow.CommandContext(t.Context(), exe, args...)
	cmd.Env = append(os.Environ(), pinnedZoneEnv+"="+strconv.Itoa(offset))
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "child test process:\n%s", out)
	if testing.Verbose() {
		t.Logf("child test process:\n%s", out)
	}
	return false
}

// SetPinnedZone initializes a child process's local zone. Call it from TestMain
// before tests or their background workers start.
func SetPinnedZone() {
	// Set the zone before m.Run starts any goroutine that could read it.
	if value := os.Getenv(pinnedZoneEnv); value != "" {
		offset, err := strconv.Atoi(value)
		if err != nil {
			panic(err)
		}
		time.Local = time.UTC //nolint:forbidigo // Exercise parsing of source timestamps recorded in local wall-clock time.
		if offset != 0 {
			time.Local = time.FixedZone("pinned", offset*3600) //nolint:forbidigo // Exercise parsing of source timestamps recorded in local wall-clock time.
		}
	}
}
