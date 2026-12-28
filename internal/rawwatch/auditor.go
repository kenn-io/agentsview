// Package rawwatch captures provider watcher events and repairs missed events
// with bounded periodic audits, without invoking normalized parsing.
package rawwatch

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"reflect"
	"slices"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/rawcapture"
	"go.kenn.io/agentsview/internal/rawcheckpoint"
	"go.kenn.io/agentsview/internal/rawsync"
)

// AuditResult summarizes bounded work for one provider pass.
type AuditResult struct {
	Candidates       int
	Changed          int
	Unsupported      int
	PassFinished     bool
	Visited          int
	Captured         int
	Unchanged        int
	Tombstoned       int
	Degraded         int
	Complete         bool
	IncompleteReason string
	omittedSources   bool
}

// Auditor rotates capture work and repairs sources missed by watcher events.
type Auditor struct {
	runID         string
	store         *rawcheckpoint.Store
	capturer      *rawcapture.Capturer
	maxWork       int
	scans         map[parser.AgentType]*auditDiscoveryScan
	nextKnownRoot map[parser.AgentType]int
	knownAfter    map[string]string
}

// NewAuditor constructs a bounded auditor. maxWork must be positive.
func NewAuditor(
	store *rawcheckpoint.Store,
	capturer *rawcapture.Capturer,
	maxWork int,
) *Auditor {
	if maxWork <= 0 {
		maxWork = 1
	}
	return &Auditor{
		store: store, capturer: capturer, maxWork: maxWork,
		scans:         make(map[parser.AgentType]*auditDiscoveryScan),
		nextKnownRoot: make(map[parser.AgentType]int),
		knownAfter:    make(map[string]string),
	}
}

// AuditProvider reconciles at most maxWork source captures or tombstones.
func (a *Auditor) AuditProvider(
	ctx context.Context,
	provider parser.Provider,
) (AuditResult, error) {
	return a.auditProviderBounded(ctx, provider)
}

// AuditProviderFull reconciles every currently discovered or absent source.
// It is reserved for explicit full-sync markers; periodic audits stay bounded.
func (a *Auditor) AuditProviderFull(
	ctx context.Context,
	provider parser.Provider,
) (AuditResult, error) {
	a.stopDiscoveryScan(provider.Definition().Type)
	return a.auditProviderFull(ctx, provider)
}

type auditDiscoveryEvent struct {
	source   parser.SourceRef
	complete bool
	err      error
	terminal bool
	progress bool
	resume   chan struct{}
}

type auditDiscoveryScan struct {
	done          chan struct{}
	roots         []parser.WatchRoot
	checkedBefore int
	checkedAfter  int
	failed        bool
	rejected      bool
	events        <-chan auditDiscoveryEvent
	cancel        context.CancelFunc
	resume        chan struct{}
	terminal      *auditDiscoveryEvent
	known         []rawcheckpoint.SourceCheckpoint
	presentKnown  map[string]bool
	knownRoot     *parser.WatchRoot
	// unidentified means that a source could not be matched to a known one, so
	// a known source that was not seen may still exist.
	unidentified bool
}

// skipUnusableSource reports whether err belongs to one source, such as a file
// name that the format cannot hold or a file that cannot be read. The audit skips
// such a source, so it does not stop the others. Unless the source is identified,
// a scan under way no longer takes a missing source for a removed one, because
// this one may be it.
func (a *Auditor) skipUnusableSource(source parser.SourceRef, identified bool, err error) bool {
	// More errors mean that the cleanup failed too, which is not the source's fault.
	if severalErrors(err) {
		return false
	}
	switch {
	case slices.ContainsFunc(sourceErrors, func(kind error) bool { return errors.Is(err, kind) }):
	case errors.Is(err, fs.ErrPermission) && unreadable(source.DisplayPath):
		// The spool folder can lack permission too, and that stops every source.
	default:
		return false
	}
	log.Printf("raw capture skipped %s source %q: %v", source.Provider, source.Key, err)
	if scan := a.scans[source.Provider]; scan != nil {
		scan.failed, scan.rejected = true, true
		scan.unidentified = scan.unidentified || !identified
	}
	return true
}

// sourceErrors are the kinds of error that belong to one source.
var sourceErrors = []error{parser.ErrInvalidRawCapturePlan, rawsync.ErrInvalid, rawcapture.ErrSourceUnreadable}

// joinedErrors is the type that errors.Join returns, whose members have equal rank.
var joinedErrors = reflect.TypeOf(errors.Join(fs.ErrInvalid))

func severalErrors(err error) bool {
	for {
		joined, ok := errors.AsType[interface {
			error
			Unwrap() []error
		}](err)
		if !ok {
			return false
		}
		members := joined.Unwrap()
		if reflect.TypeOf(joined) != joinedErrors && slices.Contains(sourceErrors, members[0]) {
			// fmt.Errorf("%w: %w") put the kind before its cause. That is one error.
			members = members[len(members)-1:]
		}
		if len(members) != 1 {
			return len(members) > 1
		}
		err = members[0]
	}
}

func unreadable(path string) bool {
	f, err := os.Open(path)
	if err == nil {
		_ = f.Close()
	}
	return errors.Is(err, fs.ErrPermission)
}

func (a *Auditor) auditProviderBounded(
	ctx context.Context,
	provider parser.Provider,
) (AuditResult, error) {
	result := AuditResult{}
	providerType := provider.Definition().Type
	traversalRemaining := a.maxWork
	scan, err := a.discoveryScan(ctx, provider, &traversalRemaining)
	if err != nil {
		return result, err
	}
	if a.runID != "" && scan.failed && scan.events == nil {
		result.PassFinished = true
		a.stopDiscoveryScan(providerType)
		return result, nil
	}
	if scan.events == nil {
		return result, nil
	}
	if scan.resume != nil {
		close(scan.resume)
		scan.resume = nil
		traversalRemaining--
		if traversalRemaining == 0 {
			return result, nil
		}
	}

	remaining := a.maxWork
	seenPhysical := make(map[string]struct{}, a.maxWork)
	if scan.terminal != nil {
		event := *scan.terminal
		scan.terminal = nil
		return a.finishDiscoveryScan(
			ctx, providerType, scan, event, result, remaining, &traversalRemaining,
		)
	}
	for {
		if traversalRemaining == 0 {
			return result, nil
		}
		var event auditDiscoveryEvent
		var ok bool
		select {
		case <-ctx.Done():
			a.stopDiscoveryScan(providerType)
			return result, ctx.Err()
		case event, ok = <-scan.events:
		}
		if !ok {
			result.PassFinished = true
			a.stopDiscoveryScan(providerType)
			return result, nil
		}
		if event.terminal {
			return a.finishDiscoveryScan(
				ctx, providerType, scan, event, result, remaining, &traversalRemaining,
			)
		}
		if event.progress {
			traversalRemaining--
			if traversalRemaining == 0 {
				scan.resume = event.resume
				return result, nil
			}
			close(event.resume)
			continue
		}
		result.Candidates++
		// Backfill charges every candidate so resume skips cannot bypass the
		// batch bound; watch charges only capture attempts.
		if a.runID != "" {
			remaining--
		}
		identity, supported, err := a.rawCaptureSourceIdentity(ctx, provider, event.source)
		if err != nil && a.skipUnusableSource(event.source, false, err) {
			result.countCapture(rawcapture.StatusRejected, scan)
			if a.runID != "" && remaining == 0 {
				return result, nil
			}
			continue
		}
		if err != nil {
			a.stopDiscoveryScan(providerType)
			return result, err
		}
		if !supported {
			result.Unsupported++
			scan.failed = true
			if a.runID != "" && remaining == 0 {
				return result, nil
			}
			continue
		}
		key := auditSourceIdentityKey(identity)
		if _, tracked := scan.presentKnown[key]; tracked {
			scan.presentKnown[key] = true
		}
		physicalKey := rawWatchSourceDedupKey(event.source)
		if _, duplicate := seenPhysical[physicalKey]; duplicate {
			if a.runID != "" && remaining == 0 {
				return result, nil
			}
			continue
		}
		seenPhysical[physicalKey] = struct{}{}
		var capture rawcapture.Result
		if a.runID != "" {
			member, found, lookupErr := a.store.BackfillSource(ctx, a.runID, identity)
			if lookupErr != nil {
				a.stopDiscoveryScan(providerType)
				return result, lookupErr
			}
			if found {
				if member.Status == "invalidated" {
					a.stopDiscoveryScan(providerType)
					return result, rawcheckpoint.ErrBackfillIncomplete
				}
				capture = rawcapture.Result{Status: rawcapture.StatusUnchanged, CaptureID: member.CaptureID, Source: identity}
			} else {
				capture, err = a.capturer.CaptureForBackfill(ctx, provider, event.source, a.runID)
			}
		} else {
			capture, err = a.capturer.Capture(ctx, provider, event.source)
			remaining--
		}
		result.Visited++
		if errors.Is(err, rawcapture.ErrSourceChanged) {
			result.Changed++
			scan.failed = true
			if remaining == 0 {
				return result, nil
			}
			continue
		}
		if err != nil && a.skipUnusableSource(event.source, true, err) {
			capture.Status, err = rawcapture.StatusRejected, nil
		}
		if err != nil {
			a.stopDiscoveryScan(providerType)
			return result, err
		}
		result.countCapture(capture.Status, scan)
		if remaining == 0 {
			return result, nil
		}
	}
}

// countCapture records one capture outcome. A degraded or rejected source
// leaves the scan incomplete; only degraded also ends a backfill attempt, and
// a rejected one makes a bounded watch pass report incomplete without changing
// which absent sources reconcile.
func (r *AuditResult) countCapture(status rawcapture.Status, scan *auditDiscoveryScan) {
	switch status {
	case rawcapture.StatusCaptured:
		r.Captured++
	case rawcapture.StatusUnchanged:
		r.Unchanged++
	case rawcapture.StatusDegraded:
		scan.failed = true
		r.Degraded++
	case rawcapture.StatusRejected:
		scan.failed = true
		scan.rejected = true
	}
}

func (a *Auditor) discoveryScan(
	ctx context.Context,
	provider parser.Provider,
	traversalRemaining *int,
) (*auditDiscoveryScan, error) {
	providerType := provider.Definition().Type
	if scan := a.scans[providerType]; scan != nil {
		if a.runID != "" {
			return a.prepareBackfillScan(ctx, provider, scan, traversalRemaining), nil
		}
		if scan.events == nil && *traversalRemaining > 0 {
			a.startDiscoveryScan(ctx, provider, scan)
		}
		return scan, nil
	}
	if a.runID != "" {
		roots, err := a.store.BackfillRoots(ctx, a.runID, providerType)
		if err != nil {
			return nil, err
		}
		scan := &auditDiscoveryScan{}
		for _, root := range roots {
			scan.roots = append(scan.roots, parser.WatchRoot{Path: root.LocalPath})
		}
		if len(roots) == 0 {
			scan.failed = true
		}
		a.scans[providerType] = scan
		return a.prepareBackfillScan(ctx, provider, scan, traversalRemaining), nil
	}
	watchPlan, err := provider.WatchPlan(ctx)
	if err != nil {
		return nil, err
	}
	known, knownRoot, err := a.nextKnownSourcePage(
		ctx, providerType, watchPlan.Roots, traversalRemaining,
	)
	if err != nil {
		return nil, err
	}
	presentKnown := make(map[string]bool, len(known))
	for _, source := range known {
		presentKnown[auditSourceIdentityKey(source.Source)] = false
	}

	scan := &auditDiscoveryScan{
		known: known, presentKnown: presentKnown,
		knownRoot: knownRoot,
	}
	a.scans[providerType] = scan
	if *traversalRemaining > 0 {
		a.startDiscoveryScan(ctx, provider, scan)
	}
	return scan, nil
}

func (a *Auditor) startDiscoveryScan(
	ctx context.Context,
	provider parser.Provider,
	scan *auditDiscoveryScan,
) {
	scanCtx, cancel := context.WithCancel(ctx)
	events := make(chan auditDiscoveryEvent)
	scan.events = events
	scan.cancel = cancel
	scan.done = make(chan struct{})
	go func() {
		defer close(scan.done)
		defer close(events)
		progressCtx := parser.WithRawCaptureDiscoveryProgress(scanCtx, func() error {
			resume := make(chan struct{})
			select {
			case events <- auditDiscoveryEvent{progress: true, resume: resume}:
			case <-scanCtx.Done():
				return scanCtx.Err()
			}
			select {
			case <-resume:
				return nil
			case <-scanCtx.Done():
				return scanCtx.Err()
			}
		})
		complete, discoveryErr := parser.StreamRawCaptureSources(
			progressCtx, provider, func(source parser.SourceRef) error {
				select {
				case events <- auditDiscoveryEvent{source: source}:
				case <-scanCtx.Done():
					return scanCtx.Err()
				}
				return nil
			},
		)
		select {
		case events <- auditDiscoveryEvent{
			complete: complete, err: discoveryErr, terminal: true,
		}:
		case <-scanCtx.Done():
		}
	}()
}

func (a *Auditor) finishDiscoveryScan(
	ctx context.Context,
	providerType parser.AgentType,
	scan *auditDiscoveryScan,
	event auditDiscoveryEvent,
	result AuditResult,
	remaining int,
	traversalRemaining *int,
) (AuditResult, error) {
	if a.runID != "" {
		for scan.checkedAfter < len(scan.roots) {
			if *traversalRemaining == 0 {
				scan.terminal = &event
				return result, nil
			}
			*traversalRemaining--
			if !rawAuditRootsComplete(ctx, scan.roots[scan.checkedAfter:scan.checkedAfter+1]) {
				result.PassFinished = true
				a.stopDiscoveryScan(providerType)
				return result, event.err
			}
			scan.checkedAfter++
		}
		result.PassFinished = true
		result.Complete = event.complete && event.err == nil && !scan.failed
		result.omittedSources = (scan.rejected && event.complete && event.err == nil) ||
			parser.OnlyRawCaptureOmissions(event.err)
		a.stopDiscoveryScan(providerType)
		return result, event.err
	}
	discoveryComplete := event.complete && !scan.unidentified
	if _, ok := errors.AsType[parser.DiscoveryIncompleteError](event.err); ok {
		discoveryComplete = false
	} else if errors.Is(event.err, os.ErrNotExist) {
		discoveryComplete = false
	} else if event.err != nil {
		a.stopDiscoveryScan(providerType)
		return result, event.err
	}
	if discoveryComplete && len(scan.known) != 0 {
		if *traversalRemaining == 0 {
			scan.terminal = &event
			return result, nil
		}
		*traversalRemaining--
		if !rawAuditRootsComplete(ctx, []parser.WatchRoot{*scan.knownRoot}) {
			discoveryComplete = false
		}
	}
	result.PassFinished = true
	result.Complete = discoveryComplete && !scan.rejected
	if !result.Complete {
		result.IncompleteReason = classifyAuditIncompleteReason(event.err, scan.rejected)
	}
	if discoveryComplete {
		for _, checkpoint := range scan.known {
			if remaining == 0 {
				break
			}
			if scan.presentKnown[auditSourceIdentityKey(checkpoint.Source)] {
				continue
			}
			remaining--
			_, queued, err := a.store.QueueTombstoneIfLatest(
				ctx, checkpoint.Source, checkpoint.CaptureID,
				checkpoint.ObservationRevision,
			)
			if errors.Is(err, rawcheckpoint.ErrOutboxFull) {
				result.Degraded++
				continue
			}
			if err != nil {
				a.stopDiscoveryScan(providerType)
				return result, fmt.Errorf("rawwatch: queue tombstone: %w", err)
			}
			if queued {
				result.Tombstoned++
			}
		}
	}
	a.stopDiscoveryScan(providerType)
	return result, nil
}

func (a *Auditor) stopDiscoveryScan(provider parser.AgentType) {
	if scan := a.scans[provider]; scan != nil {
		if scan.cancel != nil {
			scan.cancel()
		}
		if scan.done != nil {
			<-scan.done
		}
		delete(a.scans, provider)
	}
}

func (a *Auditor) rawCaptureSourceIdentity(
	ctx context.Context,
	provider parser.Provider,
	source parser.SourceRef,
) (rawcheckpoint.SourceIdentity, bool, error) {
	plan, supported, err := parser.ResolveRawCapturePlan(ctx, provider, source)
	if err != nil || !supported {
		return rawcheckpoint.SourceIdentity{}, supported, err
	}
	root, err := a.store.ResolveConfiguredRoot(
		ctx, source.Provider, plan.ConfiguredRoot,
	)
	if err != nil {
		return rawcheckpoint.SourceIdentity{}, false, err
	}
	return rawcheckpoint.SourceIdentity{
		Provider: source.Provider, ConfiguredRootID: root.ID,
		SourceKey: plan.SourceKey,
	}, true, nil
}

func (a *Auditor) nextKnownSourcePage(
	ctx context.Context,
	provider parser.AgentType,
	roots []parser.WatchRoot,
	traversalRemaining *int,
) ([]rawcheckpoint.SourceCheckpoint, *parser.WatchRoot, error) {
	if len(roots) == 0 {
		return nil, nil, nil
	}
	start := a.nextKnownRoot[provider] % len(roots)
	for offset := 0; offset < len(roots) && *traversalRemaining > 0; offset++ {
		rootIndex := (start + offset) % len(roots)
		a.nextKnownRoot[provider] = (rootIndex + 1) % len(roots)
		*traversalRemaining--
		if roots[rootIndex].Optional {
			if _, err := os.Stat(roots[rootIndex].Path); errors.Is(err, os.ErrNotExist) {
				continue
			} else if err != nil {
				return nil, nil, err
			}
		}
		if !rawAuditRootsComplete(ctx, []parser.WatchRoot{roots[rootIndex]}) {
			continue
		}
		root, err := a.store.ResolveConfiguredRoot(
			ctx, provider, roots[rootIndex].Path,
		)
		if err != nil {
			return nil, nil, err
		}
		after := a.knownAfter[root.ID]
		sources, err := a.store.ConfiguredRootSourcesPage(
			ctx, root.Provider, root.ID, after, a.maxWork,
		)
		if err != nil {
			return nil, nil, err
		}
		if len(sources) == 0 {
			continue
		}
		a.knownAfter[root.ID] = sources[len(sources)-1].Source.SourceKey
		selectedRoot := roots[rootIndex]
		return sources, &selectedRoot, nil
	}
	return nil, nil, nil
}

func auditSourceIdentityKey(source rawcheckpoint.SourceIdentity) string {
	return string(source.Provider) + "\x00" + source.ConfiguredRootID + "\x00" + source.SourceKey
}

func (a *Auditor) auditProviderFull(
	ctx context.Context,
	provider parser.Provider,
) (AuditResult, error) {
	result := AuditResult{}
	discovery, discoveryErr := parser.DiscoverRawCaptureSources(ctx, provider)
	if _, ok := errors.AsType[parser.DiscoveryIncompleteError](discoveryErr); ok {
		discovery.Complete = false
	} else if errors.Is(discoveryErr, os.ErrNotExist) {
		discovery.Complete = false
	} else if discoveryErr != nil {
		return result, discoveryErr
	}
	sources := discovery.Sources
	type discoveredSource struct {
		source parser.SourceRef
		rootID string
	}
	discovered := make([]discoveredSource, 0, len(sources))
	present := make(map[string]map[string]struct{})
	var rejected bool
	for _, source := range sources {
		plan, supported, err := parser.ResolveRawCapturePlan(ctx, provider, source)
		if err != nil && a.skipUnusableSource(source, false, err) {
			rejected = true
			discovery.Complete = false
			result.Degraded++
			continue
		}
		if err != nil {
			return AuditResult{}, err
		}
		if !supported {
			continue
		}
		root, err := a.store.ResolveConfiguredRoot(ctx, source.Provider, plan.ConfiguredRoot)
		if err != nil {
			return AuditResult{}, err
		}
		if present[root.ID] == nil {
			present[root.ID] = make(map[string]struct{})
		}
		present[root.ID][plan.SourceKey] = struct{}{}
		discovered = append(discovered, discoveredSource{source: source, rootID: root.ID})
	}

	watchPlan, err := provider.WatchPlan(ctx)
	if err != nil {
		return result, err
	}
	discovery.Complete = discovery.Complete && rawAuditRootsComplete(ctx, watchPlan.Roots)
	result.Complete = discovery.Complete
	var absent []rawcheckpoint.SourceIdentity
	reconciledRootIDs := make(map[string]struct{}, len(watchPlan.Roots))
	degradedRootIDs := make(map[string]struct{})
	if discovery.Complete {
		for _, watchRoot := range watchPlan.Roots {
			if watchRoot.Optional {
				if _, err := os.Stat(watchRoot.Path); errors.Is(err, os.ErrNotExist) {
					continue
				} else if err != nil {
					return result, err
				}
			}
			root, err := a.store.ResolveConfiguredRoot(
				ctx, provider.Definition().Type, watchRoot.Path,
			)
			if err != nil {
				return result, err
			}
			reconciledRootIDs[root.ID] = struct{}{}
			known, err := a.store.ConfiguredRootSources(ctx, root.Provider, root.ID)
			if err != nil {
				return result, err
			}
			for _, source := range known {
				if _, exists := present[root.ID][source.SourceKey]; exists {
					continue
				}
				absent = append(absent, source)
			}
		}
	}
	for _, source := range absent {
		_, queued, err := a.store.QueueTombstone(ctx, source)
		if errors.Is(err, rawcheckpoint.ErrOutboxFull) {
			result.Degraded++
			degradedRootIDs[source.ConfiguredRootID] = struct{}{}
			continue
		}
		if err != nil {
			return result, fmt.Errorf("rawwatch: queue tombstone: %w", err)
		}
		if queued {
			result.Tombstoned++
		}
	}
	for _, item := range discovered {
		capture, err := a.capturer.Capture(ctx, provider, item.source)
		result.Visited++
		if errors.Is(err, rawcapture.ErrSourceChanged) {
			result.Degraded++
			degradedRootIDs[item.rootID] = struct{}{}
			continue
		}
		if err != nil && a.skipUnusableSource(item.source, true, err) {
			capture.Status, err = rawcapture.StatusRejected, nil
		}
		if err != nil {
			return result, err
		}
		switch capture.Status {
		case rawcapture.StatusCaptured:
			result.Captured++
		case rawcapture.StatusUnchanged:
			result.Unchanged++
		case rawcapture.StatusDegraded:
			result.Degraded++
			degradedRootIDs[item.rootID] = struct{}{}
		case rawcapture.StatusRejected:
			rejected = true
			result.Degraded++
			degradedRootIDs[item.rootID] = struct{}{}
		}
	}
	for rootID := range reconciledRootIDs {
		if _, degraded := degradedRootIDs[rootID]; degraded {
			continue
		}
		if err := a.store.CompleteRootReconciliation(ctx, rootID); err != nil {
			return result, fmt.Errorf(
				"rawwatch: complete root reconciliation: %w", err,
			)
		}
	}
	result.PassFinished = true
	if !result.Complete || rejected {
		result.IncompleteReason = classifyAuditIncompleteReason(discoveryErr, rejected)
	}
	return result, nil
}

func classifyAuditIncompleteReason(err error, rejected bool) string {
	switch {
	case rejected:
		return "capture skipped rejected sources"
	case errors.Is(err, parser.ErrInvalidRawCapturePlan):
		return "capture skipped sources exceeding limits"
	case err != nil && !onlyNotExistError(err):
		if reason := ClassifyError(err); reason != "" {
			return reason
		}
		return "capture discovery incomplete"
	default:
		return ""
	}
}

func onlyNotExistError(err error) bool {
	if err == nil {
		return false
	}
	//nolint:errorlint // Inspect every branch of a joined error tree so a non-ENOENT sibling is never masked.
	switch current := err.(type) {
	case interface{ Unwrap() []error }:
		foundNonMarker := false
		for _, member := range current.Unwrap() {
			if _, isMarker := member.(parser.DiscoveryIncompleteError); isMarker {
				continue
			}
			foundNonMarker = true
			if !onlyNotExistError(member) {
				return false
			}
		}
		return foundNonMarker
	case interface{ Unwrap() error }:
		if inner := current.Unwrap(); inner != nil {
			return onlyNotExistError(inner)
		}
	}
	return errors.Is(err, os.ErrNotExist)
}

func rawAuditRootsComplete(ctx context.Context, roots []parser.WatchRoot) bool {
	for _, root := range roots {
		if ctx.Err() != nil {
			return false
		}
		dir, err := os.Open(root.Path)
		if err != nil {
			if root.Optional && errors.Is(err, os.ErrNotExist) {
				continue
			}
			return false
		}
		info, statErr := dir.Stat()
		_, readErr := dir.Readdirnames(1)
		closeErr := dir.Close()
		if statErr != nil || !info.IsDir() || closeErr != nil ||
			(readErr != nil && !errors.Is(readErr, io.EOF)) {
			return false
		}
	}
	return true
}

// Close cancels and joins all suspended discovery workers. The caller must not
// call Close concurrently with an audit batch.
func (a *Auditor) Close() {
	for provider := range a.scans {
		a.stopDiscoveryScan(provider)
	}
}

func (a *Auditor) prepareBackfillScan(ctx context.Context, provider parser.Provider, scan *auditDiscoveryScan, remaining *int) *auditDiscoveryScan {
	if scan.events != nil || scan.failed {
		return scan
	}
	for scan.checkedBefore < len(scan.roots) {
		if *remaining == 0 {
			return scan
		}
		*remaining--
		if !rawAuditRootsComplete(ctx, scan.roots[scan.checkedBefore:scan.checkedBefore+1]) {
			scan.failed = true
			return scan
		}
		scan.checkedBefore++
	}
	if *remaining > 0 {
		a.startDiscoveryScan(ctx, provider, scan)
	}
	return scan
}
