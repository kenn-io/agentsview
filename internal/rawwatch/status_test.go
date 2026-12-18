package rawwatch

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/rawcheckpoint"
	"go.kenn.io/agentsview/internal/rawclient"
	"go.kenn.io/agentsview/internal/rawupload"
)

func TestClassifyError(t *testing.T) {
	tests := []struct {
		name           string
		err            error
		want           string
		mustNotContain string
	}{
		{name: "nil", err: nil, want: ""},
		{name: "canceled", err: context.Canceled, want: ""},
		{
			name:           "api error with code redacts message",
			err:            fmt.Errorf("upload: %w", &rawclient.APIError{Status: http.StatusUnauthorized, Code: rawclient.CodeUnauthorized, Message: "secret-body-text"}),
			want:           "HTTP 401 (unauthorized)",
			mustNotContain: "secret-body-text",
		},
		{
			name: "api error with unsafe code drops code",
			err:  &rawclient.APIError{Status: http.StatusBadGateway, Code: "bad/code with spaces"},
			want: "HTTP 502",
		},
		{name: "outbox full", err: fmt.Errorf("cap: %w", rawcheckpoint.ErrOutboxFull), want: "local outbox is full"},
		{name: "store locked", err: rawcheckpoint.ErrStoreLocked, want: "checkpoint or spool is already in use"},
		{name: "device mismatch", err: rawcheckpoint.ErrDeviceMismatch, want: "checkpoint device does not match"},
		{name: "destination mismatch", err: rawcheckpoint.ErrDestinationMismatch, want: "server URL does not match checkpoint destination"},
		{name: "permanent failure", err: rawupload.ErrPermanentFailure, want: "upload permanently rejected by server"},
		{name: "deadline exceeded", err: context.DeadlineExceeded, want: "request timed out"},
		{name: "connection refused", err: &url.Error{Op: "Post", URL: "https://private.host/secret", Err: syscall.ECONNREFUSED}, want: "connection refused", mustNotContain: "private.host"},
		{name: "dns error", err: &url.Error{Op: "Post", URL: "https://private.host", Err: &net.DNSError{Name: "private.host"}}, want: "DNS lookup failed", mustNotContain: "private.host"},
		{name: "path error permission redacts path", err: &os.PathError{Op: "open", Path: "/Users/alice/.claude/secret.jsonl", Err: os.ErrPermission}, want: "permission denied", mustNotContain: "alice"},
		{name: "plain error with path redacted", err: errors.New("open /Users/alice/private.jsonl: failed"), want: "", mustNotContain: "alice"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ClassifyError(tc.err)
			assert.Equal(t, tc.want, got)
			if tc.mustNotContain != "" {
				assert.NotContains(t, got, tc.mustNotContain)
			}
		})
	}
}

func TestStatusBoardStallDetection(t *testing.T) {
	base := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	now := base
	board := NewStatusBoardWithClock(true, func() time.Time { return now })
	board.SetState(StateRunning, "")

	t.Run("no pending generations is never stalled", func(t *testing.T) {
		oldAccepted := base.Add(-48 * time.Hour)
		board.UpdateCheckpoint(rawcheckpoint.ClientStatus{
			DeviceID:       "dev-1",
			LastCaptureAt:  &oldAccepted,
			LastAcceptedAt: &oldAccepted,
		})
		snap := board.Snapshot()
		assert.Equal(t, StateRunning, snap.State)
		assert.False(t, snap.Stalled)
		assert.Zero(t, snap.StalledHours)
	})

	t.Run("fresh capture after sleep is not stalled", func(t *testing.T) {
		oldAccepted := base.Add(-48 * time.Hour)
		freshCapture := base.Add(-5 * time.Minute)
		board.UpdateCheckpoint(rawcheckpoint.ClientStatus{
			DeviceID:                "dev-1",
			LastCaptureAt:           &freshCapture,
			LastAcceptedAt:          &oldAccepted,
			OldestPendingCapturedAt: &freshCapture,
			PendingGenerations:      1,
		})
		snap := board.Snapshot()
		assert.Equal(t, StateRunning, snap.State)
		assert.False(t, snap.Stalled)
	})

	t.Run("retryable pending older than threshold flags stalled", func(t *testing.T) {
		oldPending := base.Add(-12 * time.Hour)
		oldAccepted := base.Add(-24 * time.Hour)
		retryAt := base.Add(time.Minute)
		board.UpdateCheckpoint(rawcheckpoint.ClientStatus{
			DeviceID:                "dev-1",
			LastCaptureAt:           &base,
			LastAcceptedAt:          &oldAccepted,
			OldestPendingCapturedAt: &oldPending,
			PendingGenerations:      42,
			RetryAt:                 &retryAt,
			Outbox: rawcheckpoint.OutboxUsage{
				UsedBytes:  512 << 20,
				LimitBytes: 1 << 30,
			},
		})
		board.RecordError("HTTP 503 (internal_error)")

		snap := board.Snapshot()
		assert.Equal(t, StateStalled, snap.State)
		assert.True(t, snap.Stalled)
		assert.Equal(t, 12, snap.StalledHours)
		assert.Equal(t, "HTTP 503 (internal_error)", snap.LastError)

		lines := StatusLines(snap)
		require.GreaterOrEqual(t, len(lines), 4)
		assert.Contains(t, lines[0], "stalled (no successful upload in 12 hours)")
		assert.Contains(t, lines[2], "512.0 MiB / 1.0 GiB (42 pending)")
		assert.Contains(t, lines[3], "HTTP 503 (internal_error)")
	})

	t.Run("recent accepted upload prevents stall even when one older pending exists", func(t *testing.T) {
		oldPending := base.Add(-12 * time.Hour)
		recentAccepted := base.Add(-10 * time.Minute)
		retryAt := base.Add(time.Minute)
		board.UpdateCheckpoint(rawcheckpoint.ClientStatus{
			DeviceID:                "dev-1",
			LastCaptureAt:           &base,
			LastAcceptedAt:          &recentAccepted,
			OldestPendingCapturedAt: &oldPending,
			PendingGenerations:      2,
			RetryAt:                 &retryAt,
		})
		snap := board.Snapshot()
		assert.Equal(t, StateRetrying, snap.State)
		assert.False(t, snap.Stalled)
	})

	t.Run("past retry_at keeps retrying state without reporting a past timestamp", func(t *testing.T) {
		freshBoard := NewStatusBoardWithClock(true, func() time.Time { return now })
		freshBoard.SetState(StateRunning, "")
		pastRetry := base.Add(-2 * time.Minute)
		recentAccepted := base.Add(-10 * time.Minute)
		oldPending := base.Add(-5 * time.Minute)
		freshBoard.UpdateCheckpoint(rawcheckpoint.ClientStatus{
			DeviceID:                "dev-1",
			LastCaptureAt:           &oldPending,
			LastAcceptedAt:          &recentAccepted,
			OldestPendingCapturedAt: &oldPending,
			PendingGenerations:      1,
			RetryAt:                 &pastRetry,
		})
		snap := freshBoard.Snapshot()
		assert.Empty(t, snap.LastError)
		assert.Equal(t, StateRetrying, snap.State)
		assert.Nil(t, snap.RetryAt)
		lines := StatusLines(snap)
		require.NotEmpty(t, lines)
		assert.NotContains(t, lines[0], "next retry")
	})

	t.Run("permanent rejections are not hidden by pending count", func(t *testing.T) {
		freshBoard := NewStatusBoardWithClock(true, func() time.Time { return now })
		freshBoard.SetState(StateRunning, "")
		freshBoard.UpdateCheckpoint(rawcheckpoint.ClientStatus{
			DeviceID:           "dev-1",
			PendingGenerations: 1,
			PermanentFailures:  1,
		})
		snap := freshBoard.Snapshot()
		assert.Equal(t, StateRunning, snap.State)
		lines := StatusLines(snap)
		require.NotEmpty(t, lines)
		assert.Contains(t, lines[0], "1 permanent failures")
		assert.NotContains(t, lines[0], "uploading")
	})

	t.Run("degraded outbox_full coverage surfaces error until coverage recovers", func(t *testing.T) {
		freshBoard := NewStatusBoardWithClock(true, func() time.Time { return now })
		freshBoard.SetState(StateRunning, "")
		degradedAt := base.Add(-time.Minute)
		freshBoard.UpdateCheckpoint(rawcheckpoint.ClientStatus{
			DeviceID: "dev-1",
			Coverage: []rawcheckpoint.CoverageState{{
				Provider:         "claude",
				ConfiguredRootID: "root-1",
				State:            rawcheckpoint.CoverageDegraded,
				Reason:           "outbox_full",
				DegradedAt:       &degradedAt,
			}},
		})

		snap := freshBoard.Snapshot()
		assert.Equal(t, StateError, snap.State)
		assert.Equal(t, "local outbox is full", snap.LastError)

		freshBoard.UpdateCheckpoint(rawcheckpoint.ClientStatus{DeviceID: "dev-1"})
		snap = freshBoard.Snapshot()
		assert.Equal(t, StateRunning, snap.State)
		assert.Empty(t, snap.LastError)
	})

	t.Run("disabled board produces no status lines", func(t *testing.T) {
		disabled := NewStatusBoard(false)
		assert.Nil(t, StatusLines(disabled.Snapshot()))
	})

	t.Run("permanent config error explains uploads are disabled until restart", func(t *testing.T) {
		cfgBoard := NewStatusBoardWithClock(true, func() time.Time { return now })
		cfgBoard.SetState(StateConfigError, "[raw_sync] server is required")
		cfgBoard.RecordError("[raw_sync] server is required")

		lines := StatusLines(cfgBoard.Snapshot())
		require.Len(t, lines, 2)
		assert.Equal(t,
			"raw-sync: config error: [raw_sync] server is required (uploads disabled; fix config and restart daemon)",
			lines[0],
		)
		assert.Contains(t, lines[1], "[raw_sync] server is required")

		// Empty message still warns that uploads stay disabled until restart.
		bare := StatusLines(UploadStatus{Enabled: true, State: StateConfigError})
		require.Len(t, bare, 1)
		assert.Equal(t,
			"raw-sync: config error (uploads disabled; fix config and restart daemon)",
			bare[0],
		)
	})

	t.Run("startup credential retry is distinct from permanent config error", func(t *testing.T) {
		retryBoard := NewStatusBoardWithClock(true, func() time.Time { return now })
		retryBoard.SetState(StateRetrying, "credential_file is unreadable or not owner-only (0600)")
		retryBoard.RecordError("credential_file is unreadable or not owner-only (0600)")

		snap := retryBoard.Snapshot()
		assert.Equal(t, StateRetrying, snap.State)
		lines := StatusLines(snap)
		require.Len(t, lines, 2)
		assert.Equal(t,
			"raw-sync: retrying setup: credential_file is unreadable or not owner-only (0600)",
			lines[0],
		)
		assert.NotContains(t, lines[0], "config error")
		assert.NotContains(t, lines[0], "restart daemon")
	})

	t.Run("capture error stays visible across upload recovery until cleared", func(t *testing.T) {
		sepBoard := NewStatusBoardWithClock(true, func() time.Time { return now })
		sepBoard.SetState(StateRunning, "")
		sepBoard.SetCaptureError("permission denied")
		sepBoard.RecordError("HTTP 503 (internal_error)")

		assert.Equal(t, "HTTP 503 (internal_error)", sepBoard.Snapshot().LastError)

		sepBoard.ClearError()
		snap := sepBoard.Snapshot()
		assert.Equal(t, StateError, snap.State)
		assert.Equal(t, "permission denied", snap.LastError)

		sepBoard.SetCaptureError("")
		snap = sepBoard.Snapshot()
		assert.Equal(t, StateRunning, snap.State)
		assert.Empty(t, snap.LastError)
	})
}
