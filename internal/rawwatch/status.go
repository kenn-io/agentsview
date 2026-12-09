package rawwatch

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"strings"
	"sync"
	"syscall"
	"time"

	"go.kenn.io/agentsview/internal/rawcheckpoint"
	"go.kenn.io/agentsview/internal/rawclient"
	"go.kenn.io/agentsview/internal/rawupload"
)

// StallThreshold is how long retryable pending generations may wait without a
// successful upload before status flags the uploader as stalled.
const StallThreshold = 6 * time.Hour

// UploadState describes the operational state of daemon-managed raw capture.
type UploadState string

const (
	StateDisabled    UploadState = "disabled"
	StateOffNoSync   UploadState = "off_no_sync"
	StateOffArchive  UploadState = "off_archive_only"
	StateConfigError UploadState = "config_error"
	StateStarting    UploadState = "starting"
	StateRunning     UploadState = "running"
	StateRetrying    UploadState = "retrying"
	StateStalled     UploadState = "stalled"
	StateError       UploadState = "error"
)

// UploadStatus is the safe, path-free operational snapshot of daemon-managed
// hosted raw capture and upload.
type UploadStatus struct {
	Enabled            bool                      `json:"enabled"`
	State              UploadState               `json:"state"`
	DeviceID           string                    `json:"device_id,omitempty"`
	LastCaptureAt      *time.Time                `json:"last_capture_at,omitempty"`
	LastAcceptedAt     *time.Time                `json:"last_accepted_at,omitempty"`
	PendingGenerations int                       `json:"pending_generations"`
	Outbox             rawcheckpoint.OutboxUsage `json:"outbox"`
	RetryAt            *time.Time                `json:"retry_at,omitempty"`
	PermanentFailures  int                       `json:"permanent_failures"`
	LastError          string                    `json:"last_error,omitempty"`
	LastErrorAt        *time.Time                `json:"last_error_at,omitempty"`
	Stalled            bool                      `json:"stalled"`
	StalledHours       int                       `json:"stalled_hours,omitempty"`
	Message            string                    `json:"message,omitempty"`
}

// RetryablePending returns the number of queued generations that remain
// eligible for retry (excluding permanent rejections).
func (s UploadStatus) RetryablePending() int {
	return max(s.PendingGenerations-s.PermanentFailures, 0)
}

// StatusBoard holds live raw-capture status for the daemon's API and CLI.
type StatusBoard struct {
	mu                      sync.Mutex
	now                     func() time.Time
	enabled                 bool
	state                   UploadState
	message                 string
	deviceID                string
	lastCaptureAt           *time.Time
	lastAcceptedAt          *time.Time
	oldestPendingCapturedAt *time.Time
	pendingGenerations      int
	outbox                  rawcheckpoint.OutboxUsage
	retryAt                 *time.Time
	permanentFailures       int
	lastError               string
	lastErrorAt             *time.Time
	degradedReason          string
	degradedAt              *time.Time
}

// NewStatusBoard constructs a status board for daemon raw capture.
func NewStatusBoard(enabled bool) *StatusBoard {
	return NewStatusBoardWithClock(enabled, time.Now)
}

// NewStatusBoardWithClock constructs a status board using now as its clock.
func NewStatusBoardWithClock(enabled bool, now func() time.Time) *StatusBoard {
	if now == nil {
		now = time.Now
	}
	state := StateDisabled
	if enabled {
		state = StateStarting
	}
	return &StatusBoard{
		now:     now,
		enabled: enabled,
		state:   state,
	}
}

// SetState updates the lifecycle state and optional human-readable message.
func (b *StatusBoard) SetState(state UploadState, message string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.state = state
	b.message = message
}

// SetDeviceID records the configured device identifier.
func (b *StatusBoard) SetDeviceID(deviceID string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.deviceID = deviceID
}

// RecordError saves a classified, path-free operational failure reason.
func (b *StatusBoard) RecordError(reason string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if strings.TrimSpace(reason) == "" {
		reason = "upload failed"
	}
	now := b.now().UTC()
	b.lastError = reason
	b.lastErrorAt = &now
}

// ClearError clears the last operational failure after work recovers.
func (b *StatusBoard) ClearError() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.lastError = ""
	b.lastErrorAt = nil
}

// UpdateCheckpoint refreshes durable outbox, timestamp, and degraded-coverage
// metrics from the local checkpoint snapshot.
func (b *StatusBoard) UpdateCheckpoint(status rawcheckpoint.ClientStatus) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if status.DeviceID != "" {
		b.deviceID = status.DeviceID
	}
	b.lastCaptureAt = cloneTimePtr(status.LastCaptureAt)
	b.lastAcceptedAt = cloneTimePtr(status.LastAcceptedAt)
	b.oldestPendingCapturedAt = cloneTimePtr(status.OldestPendingCapturedAt)
	b.pendingGenerations = status.PendingGenerations
	b.outbox = status.Outbox
	b.retryAt = cloneTimePtr(status.RetryAt)
	b.permanentFailures = status.PermanentFailures
	b.degradedReason = ""
	b.degradedAt = nil
	for _, cov := range status.Coverage {
		if cov.State != rawcheckpoint.CoverageDegraded {
			continue
		}
		reason := classifyCoverageReason(cov.Reason)
		at := cov.DegradedAt
		if at == nil && !cov.UpdatedAt.IsZero() {
			t := cov.UpdatedAt.UTC()
			at = &t
		}
		if b.degradedReason == "" || (at != nil && (b.degradedAt == nil || at.After(*b.degradedAt))) {
			b.degradedReason = reason
			b.degradedAt = cloneTimePtr(at)
		}
	}
}

func classifyCoverageReason(reason string) string {
	switch strings.TrimSpace(reason) {
	case "outbox_full":
		return "local outbox is full"
	case "capture_interrupted":
		return "previous capture was interrupted"
	default:
		if code := sanitizeErrorCode(reason); code != "" {
			return "capture degraded (" + code + ")"
		}
		return "capture degraded"
	}
}

// Snapshot returns a consistent status snapshot with stall detection evaluated
// against the board's current time.
func (b *StatusBoard) Snapshot() UploadStatus {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now().UTC()
	out := UploadStatus{
		Enabled:            b.enabled,
		State:              b.state,
		DeviceID:           b.deviceID,
		LastCaptureAt:      cloneTimePtr(b.lastCaptureAt),
		LastAcceptedAt:     cloneTimePtr(b.lastAcceptedAt),
		PendingGenerations: b.pendingGenerations,
		Outbox:             b.outbox,
		PermanentFailures:  b.permanentFailures,
		LastError:          b.lastError,
		LastErrorAt:        cloneTimePtr(b.lastErrorAt),
		Message:            b.message,
	}
	if b.retryAt != nil && b.retryAt.After(now) {
		out.RetryAt = cloneTimePtr(b.retryAt)
	}
	if !out.Enabled {
		out.State = StateDisabled
		return out
	}

	retryablePending := out.RetryablePending()
	if out.State == StateRunning || out.State == StateRetrying || out.State == StateError {
		if retryablePending > 0 && b.oldestPendingCapturedAt != nil {
			ref := *b.oldestPendingCapturedAt
			if out.LastAcceptedAt != nil && out.LastAcceptedAt.After(ref) {
				ref = *out.LastAcceptedAt
			}
			if elapsed := now.Sub(ref); elapsed >= StallThreshold {
				out.Stalled = true
				out.StalledHours = int(elapsed / time.Hour)
				if out.State == StateRunning || out.State == StateRetrying {
					out.State = StateStalled
				}
			}
		}
		if !out.Stalled && out.State == StateRunning && retryablePending > 0 &&
			(b.retryAt != nil || b.lastError != "") {
			out.State = StateRetrying
		}
		if b.degradedReason != "" {
			if out.LastError == "" ||
				(b.degradedAt != nil && (out.LastErrorAt == nil || b.degradedAt.After(*out.LastErrorAt))) {
				out.LastError = b.degradedReason
				out.LastErrorAt = cloneTimePtr(b.degradedAt)
			}
			if out.State == StateRunning {
				out.State = StateError
			}
		}
		if out.State == StateRunning && out.LastError != "" && retryablePending == 0 {
			out.State = StateError
		}
	}
	return out
}

// ClassifyError maps an operational error to a safe, path-free, secret-free
// reason suitable for logs, daemon status, and UI tooltips. Unrecognized plain
// errors return "" so arbitrary local paths or payloads are never leaked.
func ClassifyError(err error) string {
	if err == nil || errors.Is(err, context.Canceled) {
		return ""
	}
	var apiErr rawclient.APIError
	if rawclient.AsAPIError(err, &apiErr) {
		code := sanitizeErrorCode(apiErr.Code)
		if code != "" {
			return fmt.Sprintf("HTTP %d (%s)", apiErr.Status, code)
		}
		return fmt.Sprintf("HTTP %d", apiErr.Status)
	}
	switch {
	case errors.Is(err, rawcheckpoint.ErrOutboxFull):
		return "local outbox is full"
	case errors.Is(err, rawcheckpoint.ErrStoreLocked):
		return "checkpoint or spool is already in use"
	case errors.Is(err, rawcheckpoint.ErrDeviceMismatch):
		return "checkpoint device does not match"
	case errors.Is(err, rawcheckpoint.ErrDeviceNotConfigured):
		return "checkpoint device is not configured"
	case errors.Is(err, rawcheckpoint.ErrDestinationMismatch):
		return "server URL does not match checkpoint destination"
	case errors.Is(err, rawcheckpoint.ErrDestinationUnknown):
		return "checkpoint has uploads with no recorded destination"
	case errors.Is(err, rawcheckpoint.ErrSpoolMismatch):
		return "checkpoint spool does not match"
	case errors.Is(err, rawcheckpoint.ErrHeadConflict):
		return "source head conflict"
	case errors.Is(err, rawupload.ErrPermanentFailure):
		return "upload permanently rejected by server"
	case errors.Is(err, ErrFullSyncIncomplete):
		return "full audit incomplete"
	case errors.Is(err, context.DeadlineExceeded):
		return "request timed out"
	}
	if _, ok := errors.AsType[*net.DNSError](err); ok {
		return "DNS lookup failed"
	}
	if netErr, ok := errors.AsType[net.Error](err); ok && netErr.Timeout() {
		return "request timed out"
	}
	if errors.Is(err, syscall.ECONNREFUSED) {
		return "connection refused"
	}
	if errors.Is(err, syscall.ECONNRESET) {
		return "connection reset"
	}
	if isTLSError(err) {
		return "TLS verification failed"
	}
	if urlErr, ok := errors.AsType[*url.Error](err); ok {
		if inner := ClassifyError(urlErr.Err); inner != "" {
			return inner
		}
		return "network request failed"
	}
	switch {
	case errors.Is(err, os.ErrPermission):
		return "permission denied"
	case errors.Is(err, os.ErrNotExist):
		return "file not found"
	case errors.Is(err, syscall.ENOSPC):
		return "no space left on device"
	}
	if _, ok := errors.AsType[*os.PathError](err); ok {
		return "local filesystem error"
	}
	return ""
}

func isTLSError(err error) bool {
	if _, ok := errors.AsType[x509.UnknownAuthorityError](err); ok {
		return true
	}
	if _, ok := errors.AsType[x509.CertificateInvalidError](err); ok {
		return true
	}
	if _, ok := errors.AsType[x509.HostnameError](err); ok {
		return true
	}
	if _, ok := errors.AsType[tls.RecordHeaderError](err); ok {
		return true
	}
	return false
}

func sanitizeErrorCode(code string) string {
	code = strings.TrimSpace(code)
	if code == "" || len(code) > 64 {
		return ""
	}
	for _, r := range code {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '_' && r != '-' {
			return ""
		}
	}
	return code
}

// StatusLines formats daemon raw-sync health for `daemon status` and
// `serve status`. Disabled raw sync emits no lines.
func StatusLines(status UploadStatus) []string {
	if !status.Enabled {
		return nil
	}
	var lines []string
	lines = append(lines, "raw-sync: "+formatStateLine(status))
	isSetupRetry := status.State == StateRetrying &&
		status.PendingGenerations == 0 &&
		status.LastCaptureAt == nil &&
		status.LastAcceptedAt == nil &&
		status.Message != ""
	if status.State != StateOffNoSync && status.State != StateOffArchive &&
		status.State != StateConfigError && !isSetupRetry {
		lines = append(lines, fmt.Sprintf(
			"  capture: last capture %s, last accepted %s",
			formatLocalTime(status.LastCaptureAt),
			formatLocalTime(status.LastAcceptedAt),
		))
		if status.Outbox.LimitBytes > 0 || status.PendingGenerations > 0 ||
			status.PermanentFailures > 0 {
			outbox := fmt.Sprintf(
				"  outbox:  %s / %s (%d pending",
				formatBytes(status.Outbox.UsedBytes),
				formatBytes(status.Outbox.LimitBytes),
				status.PendingGenerations,
			)
			if status.PermanentFailures > 0 {
				outbox += fmt.Sprintf(", %d permanent failures", status.PermanentFailures)
			}
			outbox += ")"
			lines = append(lines, outbox)
		}
	}
	if status.LastError != "" {
		errLine := "  error:   " + status.LastError
		if status.LastErrorAt != nil {
			errLine += " (" + formatLocalTime(status.LastErrorAt) + ")"
		}
		lines = append(lines, errLine)
	}
	return lines
}

func formatStateLine(status UploadStatus) string {
	switch status.State {
	case StateStalled:
		return fmt.Sprintf("stalled (no successful upload in %d hours)", status.StalledHours)
	case StateRetrying:
		if status.PendingGenerations == 0 && status.Message != "" {
			return "retrying setup: " + status.Message
		}
		if status.RetryAt != nil {
			return fmt.Sprintf("retrying (%d pending, next retry %s)",
				status.PendingGenerations, formatLocalTime(status.RetryAt))
		}
		return fmt.Sprintf("retrying (%d pending)", status.PendingGenerations)
	case StateRunning:
		retryablePending := status.RetryablePending()
		if status.PermanentFailures > 0 {
			if retryablePending > 0 {
				return fmt.Sprintf("uploading (%d pending, %d permanent failures)",
					retryablePending, status.PermanentFailures)
			}
			return fmt.Sprintf("running (%d permanent failures)", status.PermanentFailures)
		}
		if retryablePending > 0 {
			return fmt.Sprintf("uploading (%d pending)", retryablePending)
		}
		if status.LastError != "" {
			return "error: " + status.LastError
		}
		return "no queued uploads"
	case StateStarting:
		return "starting"
	case StateConfigError:
		if status.Message != "" {
			return "config error: " + status.Message + " (uploads disabled; fix config and restart daemon)"
		}
		return "config error (uploads disabled; fix config and restart daemon)"
	case StateOffNoSync:
		return "off (--no-sync)"
	case StateOffArchive:
		return "off (archive-only)"
	case StateError:
		if status.Message != "" {
			return "error: " + status.Message
		}
		return "error"
	default:
		return string(status.State)
	}
}

func formatLocalTime(t *time.Time) string {
	if t == nil {
		return "never"
	}
	return t.Local().Format("Jan 2 15:04")
}

func formatBytes(n int64) string {
	const (
		kib = 1024
		mib = 1024 * kib
		gib = 1024 * mib
	)
	switch {
	case n >= gib:
		return fmt.Sprintf("%.1f GiB", float64(n)/gib)
	case n >= mib:
		return fmt.Sprintf("%.1f MiB", float64(n)/mib)
	case n >= kib:
		return fmt.Sprintf("%.1f KiB", float64(n)/kib)
	default:
		return fmt.Sprintf("%d B", n)
	}
}

func cloneTimePtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	cp := *t
	return &cp
}
