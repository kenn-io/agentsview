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

// Worker serializes watcher capture, audit, and upload work so hosted raw mode
// has one bounded laptop-side work stream.
type Worker struct {
	mu        sync.Mutex
	providers []parser.Provider
	capturer  *rawcapture.Capturer
	auditor   *Auditor
	uploader  generationUploader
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
		providers: append([]parser.Provider(nil), providers...),
		capturer:  capturer, auditor: auditor, uploader: uploader,
	}
}

// WorkReport summarizes provider scan completion and capture failure from one
// worker batch or periodic audit call.
type WorkReport struct {
	// CompletedProviders lists each supported provider whose bounded or full
	// scan finished a complete discovery pass cleanly during this call.
	CompletedProviders []parser.AgentType
	// IncompleteProviders records each supported provider whose scan finished
	// without error but was incomplete (or rejected a source during capture).
	// A non-empty value is a path-free warning; an empty value indicates the
	// pass finished with no omission/rejection/permission warning (for example,
	// an unused missing root). Scans still in progress are omitted.
	IncompleteProviders map[parser.AgentType]string
	// FailedProvider names the provider whose capture or audit returned an
	// error, if any. It stays empty when only upload draining fails.
	FailedProvider parser.AgentType
}

func (r *WorkReport) recordIncomplete(providerType parser.AgentType, reason string) {
	if r.IncompleteProviders == nil {
		r.IncompleteProviders = make(map[parser.AgentType]string)
	}
	r.IncompleteProviders[providerType] = reason
}

func (r *WorkReport) recordAuditResult(providerType parser.AgentType, result AuditResult) {
	if !result.PassFinished {
		return
	}
	if result.Complete && result.IncompleteReason == "" {
		r.CompletedProviders = append(r.CompletedProviders, providerType)
		return
	}
	r.recordIncomplete(providerType, result.IncompleteReason)
}

// HandleBatch captures physical sources named by one watcher batch, promotes
// uncertain or removal-shaped batches to bounded audit, then drains uploads.
func (w *Worker) HandleBatch(
	ctx context.Context,
	batch syncpkg.WatchBatch,
) error {
	_, err := w.HandleBatchReport(ctx, batch)
	return err
}

// HandleBatchReport runs HandleBatch and reports which providers completed a
// clean scan or failed capture/audit during the batch.
func (w *Worker) HandleBatchReport(
	ctx context.Context,
	batch syncpkg.WatchBatch,
) (WorkReport, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if batch.FullSync {
		status, report, err := w.auditAllFullLocked(ctx)
		if err != nil {
			return report, err
		}
		if err := w.drainLocked(ctx); err != nil {
			return report, err
		}
		if status.degraded != 0 || !status.complete {
			return report, fmt.Errorf(
				"%w: degraded=%d discovery_complete=%t",
				ErrFullSyncIncomplete, status.degraded, status.complete,
			)
		}
		return report, nil
	}
	if len(batch.ReconcileRoots) != 0 || len(batch.Renames) != 0 {
		report, err := w.auditAllLocked(ctx)
		if err != nil {
			return report, err
		}
		return report, w.drainLocked(ctx)
	}
	var report WorkReport
	failProvider := func(providerType parser.AgentType, err error) (WorkReport, error) {
		if w.auditor != nil {
			w.auditor.stopDiscoveryScan(providerType)
		}
		report.FailedProvider = providerType
		return report, err
	}
	for _, provider := range w.providers {
		if provider.Capabilities().RawCapture.Support != parser.CapabilitySupported {
			continue
		}
		providerType := provider.Definition().Type
		plan, err := provider.WatchPlan(ctx)
		if err != nil {
			return failProvider(providerType, err)
		}
		needsAudit := false
		seen := make(map[string]struct{})
		for _, path := range batch.Paths {
			for _, root := range plan.Roots {
				if !rawWatchPathWithin(root.Path, path) {
					continue
				}
				if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
					needsAudit = true
					break
				} else if err != nil {
					return failProvider(providerType, fmt.Errorf("rawwatch: inspect changed source: %w", err))
				}
				sources, err := parser.RawCaptureSourcesForChangedPath(
					ctx, provider, parser.ChangedPathRequest{
						Path: path, EventKind: "change", WatchRoot: root.Path,
					},
				)
				if err != nil {
					return failProvider(providerType, err)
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
						return failProvider(providerType, fmt.Errorf("rawwatch: capture changed source: %w", err))
					}
					if capture.Status == rawcapture.StatusRejected {
						report.recordIncomplete(providerType, "capture skipped rejected sources")
					}
				}
			}
		}
		if needsAudit {
			result, err := w.auditor.AuditProvider(ctx, provider)
			if err != nil {
				return failProvider(providerType, err)
			}
			if _, alreadyWarned := report.IncompleteProviders[providerType]; !alreadyWarned {
				report.recordAuditResult(providerType, result)
			}
		}
	}
	return report, w.drainLocked(ctx)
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
	_, err := w.AuditAllReport(ctx)
	return err
}

// AuditAllReport runs one bounded repair pass per supported provider, reports
// which providers finished a complete pass or failed during audit, and drains
// any newly ready generations.
func (w *Worker) AuditAllReport(ctx context.Context) (WorkReport, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	report, err := w.auditAllLocked(ctx)
	if err != nil {
		return report, err
	}
	return report, w.drainLocked(ctx)
}

// Drain uploads all currently ready generations until the durable retry fence
// or an empty outbox stops work.
func (w *Worker) Drain(ctx context.Context) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.drainLocked(ctx)
}

func (w *Worker) auditAllLocked(ctx context.Context) (WorkReport, error) {
	var report WorkReport
	for _, provider := range w.providers {
		if provider.Capabilities().RawCapture.Support != parser.CapabilitySupported {
			continue
		}
		providerType := provider.Definition().Type
		result, err := w.auditor.AuditProvider(ctx, provider)
		if err != nil {
			report.FailedProvider = providerType
			return report, fmt.Errorf("rawwatch: audit %s: %w", providerType, err)
		}
		report.recordAuditResult(providerType, result)
	}
	return report, nil
}

func (w *Worker) auditAllFullLocked(ctx context.Context) (fullAuditStatus, WorkReport, error) {
	status := fullAuditStatus{complete: true}
	var report WorkReport
	for _, provider := range w.providers {
		if provider.Capabilities().RawCapture.Support != parser.CapabilitySupported {
			continue
		}
		providerType := provider.Definition().Type
		result, err := w.auditor.AuditProviderFull(ctx, provider)
		if err != nil {
			report.FailedProvider = providerType
			return status, report, fmt.Errorf(
				"rawwatch: full audit %s: %w", providerType, err,
			)
		}
		status.degraded += result.Degraded
		status.complete = status.complete && result.Complete
		report.recordAuditResult(providerType, result)
	}
	return status, report, nil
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
			return fmt.Errorf("rawwatch: upload generation: %w", err)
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
