package sync

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/secrets"
)

// persistProbeContext reports cancellation the moment probe() first returns
// true, without ever closing a Done channel: context-aware DB reads proceed
// normally while the engine's explicit ctx.Err() checks observe the
// cancellation. It pins timing windows — cancellation landing inside one
// unit of work — that a real cancel cannot hit deterministically.
type persistProbeContext struct {
	mu       sync.Mutex
	probe    func() (bool, error)
	stopped  bool
	canceled bool
	err      error
}

func (*persistProbeContext) Deadline() (time.Time, bool) { return time.Time{}, false }
func (*persistProbeContext) Done() <-chan struct{}       { return nil }
func (*persistProbeContext) Value(any) any               { return nil }
func (c *persistProbeContext) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.canceled {
		return context.Canceled
	}
	if c.stopped {
		return nil
	}
	persisted, err := c.probe()
	if err != nil {
		c.err = err
	}
	if persisted {
		c.canceled = true
		return context.Canceled
	}
	return nil
}

func (c *persistProbeContext) stop() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stopped = true
	return c.err
}

// TestScanSecretsCountsSessionPersistedBeforeCancellation pins the summary
// contract on cancellation: a session whose scan result was committed before
// the cancellation was observed must be counted in the returned summary.
// Callers use Scanned to decide whether session eligibility may have
// changed — an undercount would suppress the extraction-scheduler
// notification for work that did commit.
func TestScanSecretsCountsSessionPersistedBeforeCancellation(t *testing.T) {
	t.Parallel()
	fx := newEngineFixture(t)
	require.NoError(t, fx.db.UpsertSession(t.Context(), db.Session{
		ID: "s1", Project: "proj", Machine: "m", Agent: "claude",
		MessageCount: 1, UserMessageCount: 1,
	}))
	require.NoError(t, fx.db.ReplaceSessionMessages(t.Context(), "s1", []db.Message{
		{
			SessionID: "s1", Ordinal: 0, Role: "user",
			Content: "no secrets here, just prose",
		},
	}))

	ver := secrets.RulesVersion()
	probe := &persistProbeContext{probe: func() (bool, error) {
		s, err := fx.db.GetSession(t.Context(), "s1")
		if err != nil {
			return false, err
		}
		if s == nil {
			return false, errors.New("session s1 is missing")
		}
		return s.SecretsRulesVersion == ver, nil
	}}
	// database/sql may call Err on a background goroutine. Stop the probe
	// before fixture cleanup closes the database, even if an assertion fails.
	defer probe.stop()
	// The context reads as canceled once s1's scan result commits.
	sum, err := fx.engine.ScanSecrets(probe, SecretScanInput{Backfill: true}, nil)
	require.NoError(t, probe.stop())
	require.ErrorIs(t, err, context.Canceled)
	session, err := fx.db.GetSession(t.Context(), "s1")
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.Equal(t, ver, session.SecretsRulesVersion)
	assert.Equal(t, 1, sum.Scanned,
		"a session persisted before the cancellation was observed must be counted")
}
