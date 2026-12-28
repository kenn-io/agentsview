package rawwatch

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/sourceset"
	"go.kenn.io/agentsview/internal/rawcapture"
	"go.kenn.io/agentsview/internal/rawupload"
	syncpkg "go.kenn.io/agentsview/internal/sync"
)

// ErrFullSyncIncomplete keeps a full-sync marker retryable when outbox
// backpressure prevents the current pass from reconciling every source.
var ErrFullSyncIncomplete = errors.New("rawwatch: full audit incomplete")

type generationUploader interface {
	UploadNext(context.Context) (rawupload.Result, bool, error)
}

type rawUploadStepError struct{ err error }

func (e rawUploadStepError) Error() string { return e.err.Error() }
func (e rawUploadStepError) Unwrap() error { return e.err }

// IsUploadError reports whether an error returned by Worker came from upload
// draining rather than local source capture or discovery.
func IsUploadError(err error) bool {
	_, ok := errors.AsType[rawUploadStepError](err)
	return ok
}

// Worker serializes watcher capture, audit, and upload work so hosted raw mode
// has one bounded laptop-side work stream.
type Worker struct {
	mu              sync.Mutex
	providers       []parser.Provider
	capturer        *rawcapture.Capturer
	auditor         *Auditor
	uploader        generationUploader
	captureWarnings map[parser.AgentType]string
}

type fullAuditStatus struct {
	degraded int
	complete bool
}

// NewWorker constructs one serialized raw-capture worker.
func NewWorker(
	providers []parser.Provider,
	capturer *rawcapture.Capturer,
	auditor *Auditor,
	uploader generationUploader,
) *Worker {
	return &Worker{
		providers:       append([]parser.Provider(nil), providers...),
		capturer:        capturer,
		auditor:         auditor,
		uploader:        uploader,
		captureWarnings: make(map[parser.AgentType]string),
	}
}

// CaptureWarning returns the active path-free capture or incomplete-scan
// warning across providers, or "" when every provider's latest completed scan
// succeeded without omissions or errors.
func (w *Worker) CaptureWarning() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	var selected parser.AgentType
	var reason string
	for provider, msg := range w.captureWarnings {
		if msg == "" {
			continue
		}
		if reason == "" || provider < selected {
			selected, reason = provider, msg
		}
	}
	return reason
}

func (w *Worker) recordCaptureErrorLocked(ctx context.Context, provider parser.AgentType, err error) {
	if err == nil || ctx.Err() != nil || errors.Is(err, context.Canceled) {
		return
	}
	reason := ClassifyError(err)
	if reason == "" {
		reason = "capture failed"
	}
	w.captureWarnings[provider] = reason
}

func (w *Worker) recordAuditResultLocked(provider parser.AgentType, result AuditResult) {
	if !result.PassFinished {
		return
	}
	if result.IncompleteReason != "" {
		w.captureWarnings[provider] = result.IncompleteReason
		return
	}
	delete(w.captureWarnings, provider)
}

// HandleBatch captures physical sources named by one watcher batch, promotes
// uncertain or removal-shaped batches to bounded audit, then drains uploads.
func (w *Worker) HandleBatch(
	ctx context.Context,
	batch syncpkg.WatchBatch,
) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if batch.FullSync {
		status, err := w.auditAllFullLocked(ctx)
		if err != nil {
			return err
		}
		if err := w.drainLocked(ctx); err != nil {
			return err
		}
		if status.degraded != 0 || !status.complete {
			return fmt.Errorf(
				"%w: degraded=%d discovery_complete=%t",
				ErrFullSyncIncomplete, status.degraded, status.complete,
			)
		}
		return nil
	}
	if len(batch.ReconcileRoots) != 0 || len(batch.Renames) != 0 {
		if err := w.auditAllLocked(ctx); err != nil {
			return err
		}
		return w.drainLocked(ctx)
	}
	paths := make([]string, 0, len(batch.Paths))
	for _, path := range batch.Paths {
		// Our own read-only SQLite backup creates or touches -shm and an
		// empty -wal; real commits reach the database file or a -wal with
		// frames.
		if sqliteReaderEvent(path) {
			continue
		}
		paths = append(paths, path)
	}
	for _, provider := range w.providers {
		if provider.Capabilities().RawCapture.Support != parser.CapabilitySupported {
			continue
		}
		providerType := provider.Definition().Type
		plan, err := provider.WatchPlan(ctx)
		if err != nil {
			w.recordCaptureErrorLocked(ctx, providerType, err)
			return err
		}
		needsAudit := false
		rejected := false
		seen := make(map[string]struct{})
		for _, path := range paths {
			for _, root := range plan.Roots {
				if !rawWatchPathWithin(root.Path, path) {
					continue
				}
				if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
					needsAudit = true
					break
				} else if err != nil {
					w.recordCaptureErrorLocked(ctx, providerType, err)
					return fmt.Errorf("rawwatch: inspect changed source: %w", err)
				}
				sources, err := parser.RawCaptureSourcesForChangedPath(
					ctx, provider, parser.ChangedPathRequest{
						Path: path, EventKind: "change", WatchRoot: root.Path,
					},
				)
				if errors.Is(err, parser.ErrRawCaptureDeferred) {
					continue
				}
				if err != nil {
					w.recordCaptureErrorLocked(ctx, providerType, err)
					return err
				}
				if len(sources) == 0 {
					needsAudit = true
				}
				for _, source := range sources {
					key := rawWatchSourceDedupKey(source)
					if _, exists := seen[key]; exists {
						continue
					}
					seen[key] = struct{}{}
					capture, err := w.capturer.Capture(ctx, provider, source)
					if err != nil {
						if errors.Is(err, rawcapture.ErrSourceChanged) ||
							rawWatchPathMissing(path) {
							needsAudit = true
							continue
						}
						if !w.auditor.skipUnusableSource(source, false, err) {
							w.recordCaptureErrorLocked(ctx, providerType, err)
							return fmt.Errorf("rawwatch: capture changed source: %w", err)
						}
						capture.Status = rawcapture.StatusRejected
					}
					if capture.Status == rawcapture.StatusRejected {
						rejected = true
						w.captureWarnings[providerType] = "capture skipped rejected sources"
					}
				}
			}
		}
		if needsAudit {
			result, err := w.auditor.AuditProvider(ctx, provider)
			if err != nil {
				w.recordCaptureErrorLocked(ctx, providerType, err)
				return err
			}
			if !rejected {
				w.recordAuditResultLocked(providerType, result)
			}
		}
	}
	return w.drainLocked(ctx)
}

func rawWatchSourceDedupKey(source parser.SourceRef) string {
	physical := source.FingerprintKey
	if physical == "" {
		physical = source.DisplayPath
	}
	return string(source.Provider) + "\x00" + source.Key + "\x00" + physical
}

func rawWatchPathMissing(path string) bool {
	_, err := os.Lstat(path)
	return errors.Is(err, os.ErrNotExist)
}

// AuditAll runs one bounded repair pass per supported provider and drains any
// newly ready generations.
func (w *Worker) AuditAll(ctx context.Context) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.auditAllLocked(ctx); err != nil {
		return err
	}
	return w.drainLocked(ctx)
}

// Drain uploads all currently ready generations until the durable retry fence
// or an empty outbox stops work.
func (w *Worker) Drain(ctx context.Context) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.drainLocked(ctx)
}

// auditAllLocked audits every provider, so an error in one does not hold up the
// others, and returns all errors together.
func (w *Worker) auditAllLocked(ctx context.Context) error {
	var errs []error
	for _, provider := range w.providers {
		if provider.Capabilities().RawCapture.Support != parser.CapabilitySupported {
			continue
		}
		providerType := provider.Definition().Type
		result, err := w.auditor.AuditProvider(ctx, provider)
		if err != nil {
			w.recordCaptureErrorLocked(ctx, providerType, err)
			errs = append(errs, fmt.Errorf("rawwatch: audit %s: %w", providerType, err))
			if ctx.Err() != nil {
				break
			}
			continue
		}
		w.recordAuditResultLocked(providerType, result)
	}
	return errors.Join(errs...)
}

func (w *Worker) auditAllFullLocked(ctx context.Context) (fullAuditStatus, error) {
	status := fullAuditStatus{complete: true}
	var errs []error
	for _, provider := range w.providers {
		if provider.Capabilities().RawCapture.Support != parser.CapabilitySupported {
			continue
		}
		providerType := provider.Definition().Type
		result, err := w.auditor.AuditProviderFull(ctx, provider)
		if err != nil {
			w.recordCaptureErrorLocked(ctx, providerType, err)
			errs = append(errs, fmt.Errorf("rawwatch: full audit %s: %w", providerType, err))
			if ctx.Err() != nil {
				break
			}
			continue
		}
		w.recordAuditResultLocked(providerType, result)
		status.degraded += result.Degraded
		status.complete = status.complete && result.Complete
	}
	return status, errors.Join(errs...)
}

func (w *Worker) drainLocked(ctx context.Context) error {
	if w.uploader == nil {
		return nil
	}
	for {
		_, found, err := w.uploader.UploadNext(ctx)
		if err != nil {
			if errors.Is(err, rawupload.ErrPermanentFailure) {
				continue
			}
			return rawUploadStepError{err: fmt.Errorf("rawwatch: upload generation: %w", err)}
		}
		if !found {
			return nil
		}
	}
}

func rawWatchPathWithin(root, path string) bool {
	relative, err := filepath.Rel(filepath.Clean(root), filepath.Clean(path))
	return err == nil && relative != ".." &&
		!strings.HasPrefix(relative, ".."+string(filepath.Separator))
}

func sqliteReaderEvent(path string) bool {
	if dbPath, ok := strings.CutSuffix(path, "-shm"); ok {
		return parser.IsRegularFile(dbPath)
	}
	if dbPath, ok := strings.CutSuffix(path, "-wal"); ok {
		_, match := sourceset.SQLiteContainerPathForEvent(
			filepath.Dir(dbPath), path, filepath.Base(dbPath), true,
		)
		return !match
	}
	return false
}
