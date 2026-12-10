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

// RetryablePending returns queued generations still eligible for retry.
func (s UploadStatus) RetryablePending() int {
	return max(s.PendingGenerations-s.PermanentFailures, 0)
}

// StatusBoard holds live raw-capture status for the daemon's API and CLI.
type StatusBoard struct {
	mu                      sync.Mutex
	now                     func() time.Time
	status                  UploadStatus
	oldestPendingCapturedAt *time.Time
	retryAt                 *time.Time
	captureError            string
	captureErrorAt          *time.Time
	degradedReason          string
	degradedAt              *time.Time
}

func NewStatusBoard(enabled bool) *StatusBoard {
	return NewStatusBoardWithClock(enabled, time.Now)
}

func NewStatusBoardWithClock(enabled bool, now func() time.Time) *StatusBoard {
	if now == nil {
		now = time.Now
	}
	state := StateDisabled
	if enabled {
		state = StateStarting
	}
	return &StatusBoard{now: now, status: UploadStatus{Enabled: enabled, State: state}}
}

func (b *StatusBoard) SetState(state UploadState, message string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.status.State, b.status.Message = state, message
}

func (b *StatusBoard) SetDeviceID(deviceID string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.status.DeviceID = deviceID
}

func (b *StatusBoard) RecordError(reason string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if strings.TrimSpace(reason) == "" {
		reason = "upload failed"
	}
	now := b.now().UTC()
	b.status.LastError, b.status.LastErrorAt = reason, &now
}

func (b *StatusBoard) ClearError() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.status.LastError, b.status.LastErrorAt = "", nil
}

// SetCaptureError records or clears a path-free local capture or incomplete-scan
// warning independently from upload errors so empty or successful upload retries
// never hide an unresolved capture problem.
func (b *StatusBoard) SetCaptureError(reason string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	reason = strings.TrimSpace(reason)
	if reason == "" {
		b.captureError, b.captureErrorAt = "", nil
		return
	}
	if b.captureError == reason {
		return
	}
	now := b.now().UTC()
	b.captureError, b.captureErrorAt = reason, &now
}

// UpdateCheckpoint refreshes durable outbox, timestamp, and degraded-coverage
// metrics from the local checkpoint snapshot.
func (b *StatusBoard) UpdateCheckpoint(cs rawcheckpoint.ClientStatus) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if cs.DeviceID != "" {
		b.status.DeviceID = cs.DeviceID
	}
	b.status.LastCaptureAt = cloneTimePtr(cs.LastCaptureAt)
	b.status.LastAcceptedAt = cloneTimePtr(cs.LastAcceptedAt)
	b.status.PendingGenerations = cs.PendingGenerations
	b.status.Outbox = cs.Outbox
	b.status.PermanentFailures = cs.PermanentFailures
	b.oldestPendingCapturedAt = cloneTimePtr(cs.OldestPendingCapturedAt)
	b.retryAt = cloneTimePtr(cs.RetryAt)
	b.degradedReason, b.degradedAt = latestDegradedCoverage(cs.Coverage)
}

func latestDegradedCoverage(coverage []rawcheckpoint.CoverageState) (string, *time.Time) {
	var reason string
	var at *time.Time
	for _, cov := range coverage {
		if cov.State != rawcheckpoint.CoverageDegraded {
			continue
		}
		curAt := cov.DegradedAt
		if curAt == nil && !cov.UpdatedAt.IsZero() {
			t := cov.UpdatedAt.UTC()
			curAt = &t
		}
		if reason == "" || (curAt != nil && (at == nil || curAt.After(*at))) {
			reason = classifyCoverageReason(cov.Reason)
			at = cloneTimePtr(curAt)
		}
	}
	return reason, at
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
	if !b.status.Enabled {
		return UploadStatus{Enabled: false, State: StateDisabled}
	}
	now := b.now().UTC()
	out := b.status
	out.LastCaptureAt = cloneTimePtr(b.status.LastCaptureAt)
	out.LastAcceptedAt = cloneTimePtr(b.status.LastAcceptedAt)
	out.LastErrorAt = cloneTimePtr(b.status.LastErrorAt)
	if b.retryAt != nil && b.retryAt.After(now) {
		out.RetryAt = cloneTimePtr(b.retryAt)
	}
	if out.State != StateRunning && out.State != StateRetrying && out.State != StateError {
		return out
	}

	retryable := out.RetryablePending()
	if out.LastError == "" && b.captureError != "" {
		out.LastError, out.LastErrorAt = b.captureError, cloneTimePtr(b.captureErrorAt)
	}
	if b.degradedReason != "" && (out.LastError == "" ||
		(b.degradedAt != nil && (out.LastErrorAt == nil || b.degradedAt.After(*out.LastErrorAt)))) {
		out.LastError, out.LastErrorAt = b.degradedReason, cloneTimePtr(b.degradedAt)
	}
	if retryable > 0 && b.oldestPendingCapturedAt != nil {
		ref := *b.oldestPendingCapturedAt
		if out.LastAcceptedAt != nil && out.LastAcceptedAt.After(ref) {
			ref = *out.LastAcceptedAt
		}
		if elapsed := now.Sub(ref); elapsed >= StallThreshold {
			out.Stalled, out.StalledHours = true, int(elapsed/time.Hour)
			if out.State != StateError {
				out.State = StateStalled
			}
			return out
		}
	}
	if out.State == StateRunning {
		switch {
		case retryable > 0 && (b.retryAt != nil || out.LastError != ""):
			out.State = StateRetrying
		case out.LastError != "":
			out.State = StateError
		}
	}
	return out
}

var classifiedErrors = []struct {
	target error
	reason string
}{
	{rawcheckpoint.ErrOutboxFull, "local outbox is full"},
	{rawcheckpoint.ErrStoreLocked, "checkpoint or spool is already in use"},
	{rawcheckpoint.ErrDeviceMismatch, "checkpoint device does not match"},
	{rawcheckpoint.ErrDeviceNotConfigured, "checkpoint device is not configured"},
	{rawcheckpoint.ErrDestinationMismatch, "server URL does not match checkpoint destination"},
	{rawcheckpoint.ErrDestinationUnknown, "checkpoint has uploads with no recorded destination"},
	{rawcheckpoint.ErrSpoolMismatch, "checkpoint spool does not match"},
	{rawcheckpoint.ErrHeadConflict, "source head conflict"},
	{rawupload.ErrPermanentFailure, "upload permanently rejected by server"},
	{ErrFullSyncIncomplete, "full audit incomplete"},
	{context.DeadlineExceeded, "request timed out"},
	{syscall.ECONNREFUSED, "connection refused"},
	{syscall.ECONNRESET, "connection reset"},
	{os.ErrPermission, "permission denied"},
	{os.ErrNotExist, "file not found"},
	{syscall.ENOSPC, "no space left on device"},
}

// ClassifyError maps an operational error to a safe, path-free, secret-free
// reason suitable for logs, daemon status, and API responses. Unrecognized
// plain errors return "" so local paths or payloads are never leaked.
func ClassifyError(err error) string {
	if err == nil || errors.Is(err, context.Canceled) {
		return ""
	}
	var apiErr rawclient.APIError
	if rawclient.AsAPIError(err, &apiErr) {
		if code := sanitizeErrorCode(apiErr.Code); code != "" {
			return fmt.Sprintf("HTTP %d (%s)", apiErr.Status, code)
		}
		return fmt.Sprintf("HTTP %d", apiErr.Status)
	}
	if urlErr, ok := errors.AsType[*url.Error](err); ok {
		if inner := ClassifyError(urlErr.Err); inner != "" {
			return inner
		}
		return "network request failed"
	}
	for _, entry := range classifiedErrors {
		if errors.Is(err, entry.target) {
			return entry.reason
		}
	}
	if _, ok := errors.AsType[*net.DNSError](err); ok {
		return "DNS lookup failed"
	}
	if netErr, ok := errors.AsType[net.Error](err); ok && netErr.Timeout() {
		return "request timed out"
	}
	if _, ok := errors.AsType[x509.UnknownAuthorityError](err); ok {
		return "TLS verification failed"
	}
	if _, ok := errors.AsType[x509.CertificateInvalidError](err); ok {
		return "TLS verification failed"
	}
	if _, ok := errors.AsType[x509.HostnameError](err); ok {
		return "TLS verification failed"
	}
	if _, ok := errors.AsType[tls.RecordHeaderError](err); ok {
		return "TLS verification failed"
	}
	if _, ok := errors.AsType[*os.PathError](err); ok {
		return "local filesystem error"
	}
	return ""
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
	lines := []string{"raw-sync: " + formatStateLine(status)}
	if status.State == StateRunning || status.State == StateStalled ||
		status.State == StateError || (status.State == StateRetrying && status.PendingGenerations > 0) {
		lines = append(lines, fmt.Sprintf("  capture: last capture %s, last accepted %s",
			formatLocalTime(status.LastCaptureAt), formatLocalTime(status.LastAcceptedAt)))
		if status.Outbox.LimitBytes > 0 || status.PendingGenerations > 0 || status.PermanentFailures > 0 {
			outbox := fmt.Sprintf("  outbox:  %s / %s (%d pending",
				formatBytes(status.Outbox.UsedBytes), formatBytes(status.Outbox.LimitBytes), status.PendingGenerations)
			if status.PermanentFailures > 0 {
				outbox += fmt.Sprintf(", %d permanent failures", status.PermanentFailures)
			}
			lines = append(lines, outbox+")")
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
			return fmt.Sprintf("retrying (%d pending, next retry %s)", status.PendingGenerations, formatLocalTime(status.RetryAt))
		}
		return fmt.Sprintf("retrying (%d pending)", status.PendingGenerations)
	case StateRunning:
		retryable := status.RetryablePending()
		switch {
		case status.PermanentFailures > 0 && retryable > 0:
			return fmt.Sprintf("uploading (%d pending, %d permanent failures)", retryable, status.PermanentFailures)
		case status.PermanentFailures > 0:
			return fmt.Sprintf("running (%d permanent failures)", status.PermanentFailures)
		case retryable > 0:
			return fmt.Sprintf("uploading (%d pending)", retryable)
		default:
			return "no queued uploads"
		}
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
	const kib, mib, gib = 1024, 1024 * 1024, 1024 * 1024 * 1024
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
