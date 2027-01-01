package sync

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A push can be canceled while it flushes deferred signal recomputes. The
// flush must stop, and the recompute must stay queued for a later flush.
func TestCanceledPushFlushKeepsSignalRecomputeQueued(t *testing.T) {
	t.Parallel()
	fx := newEngineFixture(t)
	path := fx.writeClaudeSession(t, "proj", "sig-flush-cancel.jsonl", "hello")
	fx.engine.SyncAll(t.Context(), nil)
	sid := fx.sessionIDFor(t, path)

	fx.appendClaudeMessage(t, path, "key AKIA7QHWN2DKR4FYPLJM leaked")
	fx.engine.SyncPaths([]string{path})
	require.Equal(t, 1, secretLeakCount(t, fx, sid))
	fx.appendClaudeMessage(t, path, "key AKIA9XKQV3ZTN8WMB2RC leaked")
	fx.engine.SyncPaths([]string{path})
	require.Equal(t, 1, secretLeakCount(t, fx, sid),
		"second write within interval should defer the recompute")

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	seen := -1
	require.NoError(t, fx.engine.RunExclusiveFlushed(canceled, "artifact_folder_sync", func() error {
		seen = secretLeakCount(t, fx, sid)
		return nil
	}))
	assert.Equal(t, 1, seen, "a canceled push must stop the flush")

	fx.engine.FlushSignals()
	assert.Equal(t, 2, secretLeakCount(t, fx, sid),
		"the canceled recompute must stay queued for the next flush")
}
