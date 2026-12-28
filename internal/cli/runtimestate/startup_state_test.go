package runtimestate_test

import (
	"os"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/cli/runtimestate"
)

func TestStartupStateRoundTrip(t *testing.T) {
	clitest.SetTestVersion(t, "v1.2.3-test")
	dir := t.TempDir()
	base := time.Date(2026, 7, 2, 22, 0, 0, 0, time.UTC)
	now, _ := clitest.FakeClock(base)

	w := runtimestate.NewStartupStateWriter(dir, now)
	w.SetPhase("opening database")

	st := runtimestate.ReadStartupState(dir)
	require.NotNil(t, st, "state must be readable after SetPhase")
	assert.Equal(t, os.Getpid(), st.PID)
	assert.Equal(t, "v1.2.3-test", st.Version)
	assert.NotEmpty(t, st.CreateTime)
	assert.True(t, runtimestate.ProcessCreateTimeMatches(st.PID, st.CreateTime))
	assert.Equal(t, "opening database", st.Phase)
	assert.Empty(t, st.Detail)
	assert.True(t, st.StartedAt.Equal(base), "started_at = %v", st.StartedAt)
	assert.True(t, st.UpdatedAt.Equal(base), "updated_at = %v", st.UpdatedAt)
}

func TestStartupStateDetailThrottle(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	now, step := clitest.FakeClock(time.Date(2026, 7, 2, 22, 0, 0, 0, time.UTC))

	w := runtimestate.NewStartupStateWriter(dir, now)
	w.SetPhase("full resync")

	// The first detail for a phase is immediately useful and persists even
	// though the phase snapshot was just written.
	w.SetDetail("1/100 sessions")
	st := runtimestate.ReadStartupState(dir)
	require.NotNil(t, st)
	assert.Equal(t, "1/100 sessions", st.Detail)

	// Repeating a phase must not clear its detail or bypass the throttle for a
	// counter-only update.
	w.SetPhase("full resync")
	w.SetDetail("2/100 sessions")
	st = runtimestate.ReadStartupState(dir)
	require.NotNil(t, st)
	assert.Equal(t, "1/100 sessions", st.Detail)

	// Past the window the next detail persists.
	step(runtimestate.StartupDetailThrottle)
	w.SetDetail("50/100 sessions")
	st = runtimestate.ReadStartupState(dir)
	require.NotNil(t, st)
	assert.Equal(t, "50/100 sessions", st.Detail)

	// A phase change bypasses the throttle and clears the detail.
	w.SetDetail("60/100 sessions")
	w.SetPhase("starting HTTP server")
	st = runtimestate.ReadStartupState(dir)
	require.NotNil(t, st)
	assert.Equal(t, "starting HTTP server", st.Phase)
	assert.Empty(t, st.Detail)
}

func TestStartupStatePublishesManagedCaddyIdentity(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	w := runtimestate.NewStartupStateWriter(dir, time.Now)
	w.SetCaddyProcess(os.Getpid())

	st := runtimestate.ReadStartupState(dir)
	require.NotNil(t, st)
	assert.Equal(t, os.Getpid(), st.CaddyPID)
	assert.NotEmpty(t, st.CaddyCreateTime)
	assert.True(t, runtimestate.ProcessCreateTimeMatches(st.CaddyPID, st.CaddyCreateTime))
}

func TestReadStartupStateMissingOrCorrupt(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	assert.Nil(t, runtimestate.ReadStartupState(dir), "missing file must read as nil")

	require.NoError(t, os.WriteFile(
		runtimestate.StartupStatePath(dir), []byte("{not json"), 0o600,
	))
	assert.Nil(t, runtimestate.ReadStartupState(dir), "corrupt file must read as nil")
}

func TestStartupStateConcurrentReaders(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	w := runtimestate.NewStartupStateWriter(dir, time.Now)
	w.SetPhase("opening archive")
	stop := make(chan struct{})
	var readers sync.WaitGroup
	for range 4 {
		readers.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
					assert.NotNil(t, runtimestate.ReadStartupState(dir))
				}
			}
		})
	}
	defer func() { close(stop); readers.Wait() }()
	for i := range 100 {
		phase := strconv.Itoa(i)
		w.SetPhase(phase)
		state := runtimestate.ReadStartupState(dir)
		require.NotNil(t, state)
		require.Equal(t, phase, state.Phase, "readers must allow snapshot replacement")
	}
}

func TestRemoveStartupState(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	now, _ := clitest.FakeClock(time.Now())
	w := runtimestate.NewStartupStateWriter(dir, now)
	w.SetPhase("opening database")
	require.NotNil(t, runtimestate.ReadStartupState(dir))

	runtimestate.RemoveStartupState(dir)
	assert.Nil(t, runtimestate.ReadStartupState(dir))
	assert.NoFileExists(t, runtimestate.StartupStatePath(dir))
}

func TestStartupStateWriterNilReceiver(t *testing.T) {
	t.Parallel()
	var w *runtimestate.StartupStateWriter
	assert.NotPanics(t, func() {
		w.SetPhase("opening database")
		w.SetDetail("1/2 sessions")
	})
}
