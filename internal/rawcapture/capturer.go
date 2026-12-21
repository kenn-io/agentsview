// Package rawcapture captures provider-owned source files into the durable raw
// upload outbox without parsing their content.
package rawcapture

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"math"
	"os"
	"slices"
	"time"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/rawcheckpoint"
	"go.kenn.io/agentsview/internal/rawsync"
)

var (
	ErrSourceChanged       = errors.New("rawcapture: source changed during capture")
	ErrUnsupportedSnapshot = errors.New("rawcapture: provider snapshot requirement is not implemented")
	ErrUnsupportedProvider = errors.New("rawcapture: provider does not support raw capture")
	errCleanupIncomplete   = errors.New("rawcapture: cleanup incomplete")
)

// Status is the observable outcome of one capture request.
type Status string

const (
	StatusCaptured  Status = "captured"
	StatusUnchanged Status = "unchanged"
	StatusDegraded  Status = "degraded"
	// StatusRejected means the shared validator refused the source for
	// exceeding the canonical manifest byte limit. Nothing was uploaded.
	StatusRejected Status = "rejected"
)

type captureMode uint8

const (
	captureFull captureMode = iota
	captureAppend
)

type observedCaptureEntry struct {
	planned            parser.RawCaptureEntry
	root               *os.Root
	relative           string
	info               os.FileInfo
	identity           string
	checkpointIdentity string
}

type capturedFileState struct {
	length       int64
	modTimeNS    int64
	fileIdentity string
	prefixSHA256 string
}

type captureAssessment struct {
	mode        captureMode
	objectBytes int64
	entries     []rawcheckpoint.CapturedEntry
	appendBases []rawcheckpoint.CapturedEntry
	unchanged   bool
}

// Result identifies the durable source generation created by Capture.
type Result struct {
	Status    Status
	CaptureID string
	Source    rawcheckpoint.SourceIdentity
}

type capturePhase uint8

const (
	capturePhaseBeforeRead capturePhase = iota + 1
	capturePhaseAfterRead
)

// Capturer turns one provider source into a stable durable generation.
type Capturer struct {
	store          *rawcheckpoint.Store
	files          fileOperations
	manifestLimits rawsync.ManifestLimits
	sqliteBackup   func(context.Context, *sql.Conn, string, int64) error
	capturePhase   func(capturePhase, string)
	discardObjects func(context.Context, []rawsync.ObjectRef) error
}

// New constructs a capturer over one durable checkpoint store.
func New(store *rawcheckpoint.Store) *Capturer {
	return &Capturer{
		store: store, files: defaultFileOperations(),
		manifestLimits: rawsync.DefaultManifestLimits(),
		sqliteBackup:   sqliteOnlineBackup,
		discardObjects: store.DiscardUnreferencedObjects,
	}
}

// Capture captures one complete provider source without invoking its parser.
func (c *Capturer) Capture(
	ctx context.Context,
	provider parser.Provider,
	source parser.SourceRef,
) (result Result, resultErr error) {
	return c.capture(ctx, provider, source, "")
}

// CaptureForBackfill uses the ordinary capture pipeline and binds membership at
// publication. Already-bound sources keep their exact generation after appends.
func (c *Capturer) CaptureForBackfill(ctx context.Context, provider parser.Provider, source parser.SourceRef, runID string) (Result, error) {
	if runID == "" {
		return Result{}, rawcheckpoint.ErrBackfillConflict
	}
	return c.capture(ctx, provider, source, runID)
}

func (c *Capturer) capture(ctx context.Context, provider parser.Provider, source parser.SourceRef, runID string) (result Result, resultErr error) {
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	capabilities := provider.Capabilities().RawCapture
	plan, supported, err := parser.ResolveRawCapturePlan(ctx, provider, source)
	if err != nil {
		return Result{}, err
	}
	if !supported {
		return Result{}, ErrUnsupportedProvider
	}
	originalPlan := plan
	var derivedEntries []parser.RawCaptureEntry
	if _, ok := provider.(parser.RawCaptureDeriver); ok {
		dir, err := os.MkdirTemp(c.store.CaptureTempDir(), "derived-")
		if err != nil {
			return Result{}, err
		}
		defer func() {
			resultErr = errors.Join(resultErr, c.files.removeAll(dir))
			if resultErr != nil {
				result = Result{}
			}
		}()
		plan, derivedEntries, err = parser.ResolveDerivedRawCaptureEntries(ctx, provider, source, plan, dir)
		if errors.Is(err, parser.ErrRawCaptureSourceChanged) {
			return Result{}, ErrSourceChanged
		}
		if err != nil {
			return Result{}, err
		}
	}
	derivedRootCount := len(plan.SidecarRoots) - len(originalPlan.SidecarRoots)
	root, err := c.store.ResolveConfiguredRoot(ctx, source.Provider, originalPlan.ConfiguredRoot)
	if err != nil {
		return Result{}, err
	}
	identity := rawcheckpoint.SourceIdentity{
		Provider:         source.Provider,
		ConfiguredRootID: root.ID,
		SourceKey:        plan.SourceKey,
	}
	if runID != "" {
		member, found, err := c.store.BackfillSource(ctx, runID, identity)
		if err != nil {
			return Result{}, err
		}
		if found {
			if member.Status == "invalidated" {
				return Result{}, rawcheckpoint.ErrBackfillIncomplete
			}
			return Result{Status: StatusUnchanged, CaptureID: member.CaptureID, Source: identity}, nil
		}
	}
	var reservation rawcheckpoint.Reservation
	committed := false
	cleanupIncomplete := false
	var installed []rawsync.ObjectRef
	finishPublication := func() {}
	defer func() {
		if !committed {
			// Cleanup runs even when ctx ended so installed objects and the
			// reservation do not leak.
			cleanupCtx := context.WithoutCancel(ctx)
			cleanupErr := c.discardObjects(cleanupCtx, installed)
			if cleanupErr == nil && !cleanupIncomplete {
				cleanupErr = c.store.ReleaseReservation(
					cleanupCtx, reservation.ID,
				)
			}
			resultErr = errors.Join(resultErr, cleanupErr)
			if resultErr != nil {
				result = Result{}
			}
		}
		finishPublication()
	}()
	var snapshotPaths []string
	verifyOriginal := func() error { return nil }
	snapshotSourceModTimeNS := map[string]int64{}
	observationRecorded := false
	var removeSnapshot func() error
	switch {
	case capabilities.Shape == parser.RawCaptureShapeFiles &&
		capabilities.Snapshot == parser.RawCaptureSnapshotNone:
	case capabilities.Shape == parser.RawCaptureShapeSQLiteArchive && len(plan.SnapshotPaths) == 0:
	case (capabilities.Shape == parser.RawCaptureShapeSQLite || capabilities.Shape == parser.RawCaptureShapeSQLiteArchive) &&
		capabilities.Snapshot == parser.RawCaptureSnapshotOnlineBackup:
		snapshotPaths = plan.SnapshotPaths
		if len(snapshotPaths) == 0 {
			snapshotPaths = []string{plan.Entries[0].Path}
		}
		sourcePaths := make(map[string]string, len(snapshotPaths))
		for _, entry := range plan.Entries {
			sourcePaths[entry.Path] = entry.LocalPath
		}
		if c.capturePhase != nil {
			for _, snapshotPath := range snapshotPaths {
				c.capturePhase(capturePhaseBeforeRead, sourcePaths[snapshotPath])
			}
		}
		sourceScope, scopeErr := openCapturePlanScope(plan)
		if scopeErr != nil {
			return Result{}, scopeErr
		}
		defer func() {
			resultErr = errors.Join(resultErr, sourceScope.Close())
			if resultErr != nil {
				result = Result{}
			}
		}()
		sourceObserved, originalBytes, observeErr := c.observePlan(sourceScope)
		if observeErr != nil {
			return Result{}, observeErr
		}
		databaseEntries := make(map[string]observedCaptureEntry, len(snapshotPaths))
		for _, entry := range sourceObserved {
			databaseEntries[entry.planned.Path] = entry
		}
		targets := make([]sqliteSnapshotTarget, 0, len(snapshotPaths))
		var snapshotBytes, databaseBytes int64
		// Pin every database before sizing or backing up any of them, so a
		// replacement of a later one is caught before work starts.
		for _, snapshotPath := range snapshotPaths {
			databaseEntry := databaseEntries[snapshotPath]
			if databaseEntry.info == nil {
				return Result{}, ErrSourceChanged
			}
			snapshotSourceModTimeNS[snapshotPath] = databaseEntry.info.ModTime().UnixNano()
			sqliteSource, openErr := openSQLiteSnapshotSource(
				ctx, sourcePaths[snapshotPath], databaseEntry.info,
			)
			if openErr != nil {
				return Result{}, openErr
			}
			defer func() {
				resultErr = errors.Join(resultErr, sqliteSource.Close())
				if resultErr != nil {
					result = Result{}
				}
			}()
			bytes, sizeErr := sqliteOnlineBackupSize(ctx, sqliteSource.connection)
			if sizeErr != nil {
				return Result{}, sizeErr
			}
			if bytes > math.MaxInt64-snapshotBytes {
				return Result{}, rawcheckpoint.ErrOutboxFull
			}
			snapshotBytes += bytes
			databaseBytes += databaseEntry.info.Size()
			targets = append(targets, sqliteSnapshotTarget{
				path: snapshotPath, source: sqliteSource, bytes: bytes,
			})
		}
		if err := c.store.RecordSourceObservation(ctx, identity); err != nil {
			return Result{}, err
		}
		observationRecorded = true
		companionBytes := originalBytes - databaseBytes
		reservationBytes := sqliteArchiveReservationBytes(snapshotBytes, companionBytes, len(sourceObserved))
		reservation, err = c.store.ReserveSourceCapture(ctx, identity, reservationBytes)
		if errors.Is(err, rawcheckpoint.ErrOutboxFull) {
			return Result{Status: StatusDegraded, Source: identity}, nil
		}
		if err != nil {
			return Result{}, err
		}
		plan, removeSnapshot, err = c.snapshotSQLitePlan(ctx, plan, targets)
		if errors.Is(err, rawcheckpoint.ErrOutboxFull) {
			return Result{Status: StatusDegraded, Source: identity}, nil
		}
		if err != nil {
			return Result{}, err
		}
		defer func() {
			cleanupErr := removeSnapshot()
			if committed {
				return
			}
			resultErr = errors.Join(resultErr, cleanupErr)
			if resultErr != nil {
				result = Result{}
			}
		}()
		for _, target := range targets {
			if err := target.source.verifyCurrent(); err != nil {
				return Result{}, err
			}
		}
		verifyOriginal = func() error {
			if err := validateCapturePlanStillCurrent(ctx, provider, source, originalPlan, sourceScope, derivedRootCount); err != nil {
				return err
			}
			for _, target := range targets {
				if err := target.source.verifyCurrent(); err != nil {
					return err
				}
			}
			for _, entry := range sourceObserved {
				if slices.Contains(snapshotPaths, entry.planned.Path) {
					continue
				}
				current, err := entry.root.Lstat(entry.relative)
				if err != nil || !os.SameFile(entry.info, current) || !stableFileInfo(entry.info, current) {
					return ErrSourceChanged
				}
			}
			return nil
		}
	default:
		return Result{}, ErrUnsupportedSnapshot
	}
	scope, err := openCapturePlanScope(plan)
	if err != nil {
		return Result{}, err
	}
	defer func() {
		resultErr = errors.Join(resultErr, scope.Close())
		if resultErr != nil {
			result = Result{}
		}
	}()
	observed, sourceBytes, err := c.observePlan(scope)
	if err != nil {
		return Result{}, err
	}
	if !observationRecorded {
		if err := c.store.RecordSourceObservation(ctx, identity); err != nil {
			return Result{}, err
		}
	}
	base, hasBase, err := c.store.CaptureBase(ctx, identity)
	if err != nil {
		return Result{}, err
	}
	for i := range observed {
		for _, entry := range derivedEntries {
			if observed[i].planned.Path == entry.Path {
				observed[i].checkpointIdentity = "derived:" + entry.Path
			}
		}
		if slices.Contains(snapshotPaths, observed[i].planned.Path) {
			observed[i].checkpointIdentity = "sqlite-online-backup:" + observed[i].planned.Path
		}
	}
	provisional := c.provisionalAssessment(observed, sourceBytes, base, hasBase)
	if base.PermanentlyRejected {
		provisional = c.fullAssessment(observed, sourceBytes)
	}
	reservationBytes := captureReservationBytes(provisional)
	if reservation.ID == "" {
		reservation, err = c.store.ReserveSourceCapture(ctx, identity, reservationBytes)
		if errors.Is(err, rawcheckpoint.ErrOutboxFull) {
			return Result{Status: StatusDegraded, Source: identity}, nil
		}
		if err != nil {
			return Result{}, err
		}
	}
	assessment, err := c.assessCapture(ctx, observed, sourceBytes, base, hasBase)
	if err != nil {
		return Result{}, err
	}
	if assessment.unchanged && !base.PermanentlyRejected {
		// A file-only SQLite archive checks its membership once, after its
		// files are verified below.
		if len(snapshotPaths) == 0 && capabilities.Shape != parser.RawCaptureShapeSQLiteArchive {
			if err := validateCapturePlanStillCurrent(ctx, provider, source, originalPlan, scope, derivedRootCount); err != nil {
				return Result{}, err
			}
		}
		for i := range observed {
			if err := c.verifyCapturedFile(ctx, observed[i], capturedFileState{
				length:       observed[i].info.Size(),
				modTimeNS:    observed[i].info.ModTime().UnixNano(),
				fileIdentity: observed[i].identity,
				prefixSHA256: assessment.entries[i].PrefixSHA256,
			}); err != nil {
				return Result{}, err
			}
		}
		if capabilities.Shape == parser.RawCaptureShapeSQLiteArchive && len(snapshotPaths) == 0 {
			if err := validateCapturePlanStillCurrent(ctx, provider, source, originalPlan, scope, derivedRootCount); err != nil {
				return Result{}, err
			}
		}
		if err := verifyOriginal(); err != nil {
			return Result{}, err
		}
		var publishErr error
		if runID == "" {
			publishErr = c.store.CompleteUnchangedCapture(ctx, reservation.ID, identity, base.CaptureID, base.ObservationRevision)
		} else {
			publishErr = c.store.CompleteUnchangedCaptureForBackfill(ctx, reservation.ID, identity, base.CaptureID, base.ObservationRevision, runID)
		}
		if publishErr != nil {
			return Result{}, publishErr
		}
		committed = true
		unchanged := Result{Status: StatusUnchanged, Source: identity}
		if runID != "" {
			unchanged.CaptureID = base.CaptureID
		}
		return unchanged, nil
	}
	if base.PermanentlyRejected {
		assessment = c.fullAssessment(observed, sourceBytes)
	}
	captureID, err := newCaptureID()
	if err != nil {
		return Result{}, err
	}
	capturedAt := c.storeNow()
	if err := c.validateForUpload(identity, captureID, capturedAt, assessment.entries); err != nil {
		if assessment.mode != captureAppend {
			return rejectOversizedManifest(identity, err)
		}
		assessment = c.fullAssessment(observed, sourceBytes)
		if err := c.validateForUpload(identity, captureID, capturedAt, assessment.entries); err != nil {
			return rejectOversizedManifest(identity, err)
		}
	}
	requiredBytes := captureReservationBytes(assessment)
	if requiredBytes > reservation.ReservedBytes {
		if err := c.store.ReleaseReservation(ctx, reservation.ID); err != nil {
			return Result{}, err
		}
		reservation = rawcheckpoint.Reservation{}
		reservation, err = c.store.ReserveSourceCapture(ctx, identity, requiredBytes)
		if errors.Is(err, rawcheckpoint.ErrOutboxFull) {
			return Result{Status: StatusDegraded, Source: identity}, nil
		}
		if err != nil {
			return Result{}, err
		}
	}
	finishPublication = c.store.BeginObjectPublication()
	if c.capturePhase != nil {
		c.capturePhase(capturePhaseBeforeRead, "")
	}

	entries := make([]rawcheckpoint.CapturedEntry, 0, len(plan.Entries))
	capturedFiles := make([]capturedFileState, 0, len(plan.Entries))
	for i := range observed {
		planned := observed[i].planned
		var entry rawcheckpoint.CapturedEntry
		var newlyInstalled bool
		if assessment.mode == captureAppend && planned.Appendable &&
			observed[i].info.Size() > assessment.appendBases[i].Length {
			entry, newlyInstalled, err = c.captureAppendFile(
				ctx, observed[i], assessment.appendBases[i],
			)
		} else if assessment.mode == captureAppend {
			entry, err = c.captureReusedFile(ctx, observed[i], assessment.appendBases[i])
		} else {
			entry, newlyInstalled, err = c.captureFile(ctx, observed[i])
		}
		if newlyInstalled && len(entry.Objects) != 0 {
			installed = append(installed, entry.Objects[len(entry.Objects)-1])
		}
		if err != nil {
			cleanupIncomplete = errors.Is(err, errCleanupIncomplete)
			return Result{}, err
		}
		capturedIdentity := entry.FileIdentity
		capturedModTimeNS := entry.ModTimeNS
		entry.FileIdentity = observed[i].checkpointIdentity
		if modTimeNS, ok := snapshotSourceModTimeNS[planned.Path]; ok {
			entry.ModTimeNS = modTimeNS
		}
		entries = append(entries, entry)
		capturedFiles = append(capturedFiles, capturedFileState{
			length:       entry.Length,
			modTimeNS:    capturedModTimeNS,
			fileIdentity: capturedIdentity,
			prefixSHA256: entry.PrefixSHA256,
		})
	}
	for i := range observed {
		if err := c.verifyCapturedFile(ctx, observed[i], capturedFiles[i]); err != nil {
			return Result{}, err
		}
	}
	if len(snapshotPaths) == 0 {
		if err := validateCapturePlanStillCurrent(ctx, provider, source, originalPlan, scope, derivedRootCount); err != nil {
			return Result{}, err
		}
	}
	if err := verifyOriginal(); err != nil {
		return Result{}, err
	}
	if err := c.validateForUpload(identity, captureID, capturedAt, entries); err != nil {
		return rejectOversizedManifest(identity, err)
	}
	predecessor := ""
	if hasBase {
		predecessor = base.CaptureID
	}
	generation := rawcheckpoint.CapturedGeneration{
		CaptureID:            captureID,
		Source:               identity,
		PredecessorCaptureID: predecessor,
		CapturedAt:           capturedAt,
		Kind:                 rawsync.ManifestSnapshot,
		Entries:              entries,
	}
	var publishErr error
	if runID == "" {
		publishErr = c.store.CommitCapture(ctx, reservation.ID, generation)
	} else {
		publishErr = c.store.CommitCaptureForBackfill(ctx, reservation.ID, generation, runID)
	}
	if publishErr != nil {
		return Result{}, publishErr
	}
	committed = true
	finishPublication()
	finishPublication = func() {}
	if base.PermanentlyRejected {
		if _, err := c.store.CollectGarbage(ctx); err != nil {
			return Result{}, err
		}
	}
	return Result{
		Status: StatusCaptured, CaptureID: captureID, Source: identity,
	}, nil
}

func (c *Capturer) provisionalAssessment(
	observed []observedCaptureEntry,
	sourceBytes int64,
	base rawcheckpoint.CaptureBaseState,
	hasBase bool,
) captureAssessment {
	full := c.fullAssessment(observed, sourceBytes)
	if !hasBase || len(observed) != len(base.Entries) {
		return full
	}
	byPath := make(map[string]rawcheckpoint.CapturedEntry, len(base.Entries))
	for _, entry := range base.Entries {
		byPath[entry.Path] = entry
	}
	prospective := make([]rawcheckpoint.CapturedEntry, 0, len(observed))
	var suffixBytes int64
	for _, current := range observed {
		previous, ok := byPath[current.planned.Path]
		if !ok || previous.Appendable != current.planned.Appendable ||
			previous.FileIdentity != captureCheckpointIdentity(current) {
			return full
		}
		entry := cloneCapturedEntry(previous)
		if current.planned.Appendable {
			if current.info.Size() < previous.Length {
				return full
			}
			entry.Length = current.info.Size()
			entry.ModTimeNS = current.info.ModTime().UnixNano()
			if current.info.Size() > previous.Length {
				growth := current.info.Size() - previous.Length
				suffixBytes += growth
				entry.Objects = append(entry.Objects,
					placeholderObjectRef(len(entry.Objects), growth))
			}
		} else if current.info.Size() != previous.Length {
			return full
		}
		prospective = append(prospective, entry)
	}
	return captureAssessment{
		mode: captureAppend, objectBytes: suffixBytes, entries: prospective,
	}
}

func captureReservationBytes(assessment captureAssessment) int64 {
	objectReferences := 0
	for _, entry := range assessment.entries {
		objectReferences += len(entry.Objects)
	}
	metadataBytes := rawcheckpoint.CaptureMetadataCharge(
		len(assessment.entries), objectReferences,
	)
	if assessment.objectBytes > math.MaxInt64-metadataBytes {
		return math.MaxInt64
	}
	return assessment.objectBytes + metadataBytes
}

func validateCapturePlanStillCurrent(
	ctx context.Context,
	provider parser.Provider,
	source parser.SourceRef,
	initial parser.RawCapturePlan,
	scope *capturePlanScope,
	derivedRootCount int,
) error {
	current, supported, err := parser.ResolveRawCapturePlan(ctx, provider, source)
	if err != nil {
		return err
	}
	if !supported || !sameCapturePlan(initial, current) || !scope.MatchesRoots(current, derivedRootCount) {
		return ErrSourceChanged
	}
	return nil
}

func (c *Capturer) observePlan(
	scope *capturePlanScope,
) ([]observedCaptureEntry, int64, error) {
	observed := make([]observedCaptureEntry, 0, len(scope.entries))
	var sourceBytes int64
	for _, entry := range scope.entries {
		pathInfo, err := c.files.stat(entry.planned.LocalPath)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil, 0, ErrSourceChanged
			}
			return nil, 0, fmt.Errorf(
				"rawcapture: stat %q: %w", entry.planned.Path, sanitizeFilesystemError(err),
			)
		}
		rootedInfo, err := entry.root.Lstat(entry.relative)
		if err != nil || !rootedInfo.Mode().IsRegular() {
			return nil, 0, ErrSourceChanged
		}
		file, err := c.files.openRoot(entry.root, entry.relative)
		if err != nil {
			// A path can be replaced between the rooted check and open. Check
			// its identity again instead of classifying an upstream error by text.
			currentInfo, statErr := entry.root.Lstat(entry.relative)
			if errors.Is(err, os.ErrNotExist) || statErr != nil || !os.SameFile(rootedInfo, currentInfo) {
				return nil, 0, ErrSourceChanged
			}
			return nil, 0, fmt.Errorf(
				"rawcapture: open %q: %w", entry.planned.Path, sanitizeFilesystemError(err),
			)
		}
		info, err := file.Stat()
		if err != nil {
			file.Close()
			return nil, 0, fmt.Errorf(
				"rawcapture: stat %q: %w", entry.planned.Path, sanitizeFilesystemError(err),
			)
		}
		currentInfo, err := entry.root.Lstat(entry.relative)
		if !info.Mode().IsRegular() || info.Size() < 0 ||
			err != nil || !currentInfo.Mode().IsRegular() ||
			!os.SameFile(rootedInfo, info) || !os.SameFile(currentInfo, info) ||
			!pathInfo.Mode().IsRegular() || !os.SameFile(pathInfo, info) ||
			sourceBytes > int64(^uint64(0)>>1)-info.Size() {
			file.Close()
			return nil, 0, ErrSourceChanged
		}
		identity := stableFileIdentity(file, info)
		if identity == "" {
			file.Close()
			return nil, 0, ErrSourceChanged
		}
		checkpointIdentity := checkpointFileIdentity(file, info)
		if err := file.Close(); err != nil {
			return nil, 0, fmt.Errorf(
				"rawcapture: close %q: %w", entry.planned.Path, sanitizeFilesystemError(err),
			)
		}
		sourceBytes += info.Size()
		observed = append(observed, observedCaptureEntry{
			planned: entry.planned, root: entry.root, relative: entry.relative,
			info: info, identity: identity, checkpointIdentity: checkpointIdentity,
		})
	}
	return observed, sourceBytes, nil
}

func (c *Capturer) openObservedFile(observed observedCaptureEntry) (*os.File, error) {
	file, err := c.files.openRoot(observed.root, observed.relative)
	if err != nil {
		current, statErr := observed.root.Lstat(observed.relative)
		if errors.Is(err, os.ErrNotExist) || statErr != nil || !os.SameFile(observed.info, current) {
			return nil, ErrSourceChanged
		}
		return nil, fmt.Errorf(
			"rawcapture: open %q: %w", observed.planned.Path, sanitizeFilesystemError(err),
		)
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, fmt.Errorf(
			"rawcapture: stat %q: %w", observed.planned.Path, sanitizeFilesystemError(err),
		)
	}
	current, err := observed.root.Lstat(observed.relative)
	identity := stableFileIdentity(file, info)
	if err != nil || !info.Mode().IsRegular() || !stableFileInfo(observed.info, info) ||
		!os.SameFile(current, info) || identity == "" || identity != observed.identity {
		_ = file.Close()
		return nil, ErrSourceChanged
	}
	return file, nil
}

func (c *Capturer) hashObservedFile(
	ctx context.Context,
	observed observedCaptureEntry,
	prefixLength *int64,
) (string, int64, error) {
	file, err := c.openObservedFile(observed)
	if err != nil {
		return "", 0, err
	}
	defer file.Close()
	if prefixLength != nil {
		return hashOpenFilePrefixContext(ctx, file, *prefixLength)
	}
	return hashOpenFileContext(ctx, file)
}

func (c *Capturer) assessCapture(
	ctx context.Context,
	observed []observedCaptureEntry,
	sourceBytes int64,
	base rawcheckpoint.CaptureBaseState,
	hasBase bool,
) (captureAssessment, error) {
	full := c.fullAssessment(observed, sourceBytes)
	if !hasBase || len(observed) != len(base.Entries) {
		return full, nil
	}
	byPath := make(map[string]rawcheckpoint.CapturedEntry, len(base.Entries))
	for _, entry := range base.Entries {
		byPath[entry.Path] = entry
	}
	prospective := make([]rawcheckpoint.CapturedEntry, 0, len(observed))
	appendBases := make([]rawcheckpoint.CapturedEntry, 0, len(observed))
	var suffixBytes int64
	for _, current := range observed {
		previous, ok := byPath[current.planned.Path]
		if !ok || previous.Appendable != current.planned.Appendable ||
			previous.FileIdentity != captureCheckpointIdentity(current) {
			return full, nil
		}
		appendBases = append(appendBases, cloneCapturedEntry(previous))
		if current.planned.Appendable {
			if current.info.Size() < previous.Length {
				return full, nil
			}
			prefixLength := previous.Length
			digest, length, err := c.hashObservedFile(ctx, current, &prefixLength)
			if err != nil {
				return captureAssessment{}, fmt.Errorf(
					"rawcapture: hash %q: %w", current.planned.Path,
					sanitizeFilesystemError(err),
				)
			}
			if length != previous.Length || digest != previous.PrefixSHA256 {
				return full, nil
			}
			entry := cloneCapturedEntry(previous)
			entry.Length = current.info.Size()
			entry.ModTimeNS = current.info.ModTime().UnixNano()
			if current.info.Size() > previous.Length {
				growth := current.info.Size() - previous.Length
				suffixBytes += growth
				entry.Objects = append(entry.Objects, placeholderObjectRef(len(entry.Objects), growth))
			}
			prospective = append(prospective, entry)
			continue
		}
		digest, length, err := c.hashObservedFile(ctx, current, nil)
		if err != nil {
			return captureAssessment{}, fmt.Errorf(
				"rawcapture: hash %q: %w", current.planned.Path,
				sanitizeFilesystemError(err),
			)
		}
		if length != previous.Length || digest != previous.PrefixSHA256 {
			return full, nil
		}
		prospective = append(prospective, cloneCapturedEntry(previous))
	}
	if suffixBytes == 0 {
		return captureAssessment{entries: prospective, unchanged: true}, nil
	}
	return captureAssessment{
		mode: captureAppend, objectBytes: suffixBytes, entries: prospective,
		appendBases: appendBases,
	}, nil
}

func (c *Capturer) fullAssessment(
	observed []observedCaptureEntry,
	sourceBytes int64,
) captureAssessment {
	entries := make([]rawcheckpoint.CapturedEntry, 0, len(observed))
	for i, current := range observed {
		entries = append(entries, rawcheckpoint.CapturedEntry{
			Path:         current.planned.Path,
			Length:       current.info.Size(),
			ModTimeNS:    current.info.ModTime().UnixNano(),
			FileIdentity: captureCheckpointIdentity(current),
			PrefixSHA256: placeholderObjectRef(i, current.info.Size()).SHA256,
			Appendable:   current.planned.Appendable,
			Objects:      []rawsync.ObjectRef{placeholderObjectRef(i, current.info.Size())},
		})
	}
	return captureAssessment{mode: captureFull, objectBytes: sourceBytes, entries: entries}
}

func captureCheckpointIdentity(entry observedCaptureEntry) string {
	if entry.checkpointIdentity != "" {
		return entry.checkpointIdentity
	}
	return entry.identity
}

func placeholderObjectRef(index int, length int64) rawsync.ObjectRef {
	return rawsync.ObjectRef{SHA256: fmt.Sprintf("%064x", index+1), Length: length}
}

func (c *Capturer) validateForUpload(
	identity rawcheckpoint.SourceIdentity,
	captureID string,
	capturedAt time.Time,
	entries []rawcheckpoint.CapturedEntry,
) error {
	manifestEntries := make([]rawsync.Entry, 0, len(entries))
	for _, entry := range entries {
		manifestEntries = append(manifestEntries, rawsync.Entry{
			Path: entry.Path, Type: "file", Length: entry.Length,
			ModTimeNS: entry.ModTimeNS,
			Objects:   append([]rawsync.ObjectRef(nil), entry.Objects...),
		})
	}
	return rawsync.ValidateManifestForUpload(rawsync.Manifest{
		SchemaVersion:    rawsync.ManifestSchemaVersion,
		Provider:         identity.Provider,
		ConfiguredRootID: identity.ConfiguredRootID,
		SourceKey:        identity.SourceKey,
		CaptureID:        captureID,
		CapturedAt:       capturedAt,
		Kind:             rawsync.ManifestSnapshot,
		Entries:          manifestEntries,
	}, c.manifestLimits)
}

// rejectOversizedManifest turns the shared validator's canonical manifest
// byte-limit failure into a rejected result so one source cannot stop its
// siblings. The deferred cleanup in capture still runs, and a cleanup failure
// replaces the result with its error. Every other error stays fatal.
func rejectOversizedManifest(
	identity rawcheckpoint.SourceIdentity,
	err error,
) (Result, error) {
	if !errors.Is(err, rawsync.ErrCanonicalTooLarge) {
		return Result{}, err
	}
	log.Printf(
		"raw capture rejected %s source %q: %v; manifest size measures entry metadata "+
			"(paths and object references), so it is not uploaded until it has fewer entries or shorter paths",
		identity.Provider, identity.SourceKey, err,
	)
	return Result{Status: StatusRejected, Source: identity}, nil
}

func (c *Capturer) storeNow() time.Time {
	return time.Now().UTC()
}

func newCaptureID() (string, error) {
	var value [16]byte
	if _, err := rand.Read(value[:]); err != nil {
		return "", fmt.Errorf("rawcapture: generate capture ID: %w", err)
	}
	return hex.EncodeToString(value[:]), nil
}

func cloneCapturedEntry(entry rawcheckpoint.CapturedEntry) rawcheckpoint.CapturedEntry {
	entry.Objects = append([]rawsync.ObjectRef(nil), entry.Objects...)
	return entry
}

func sameCapturePlan(a, b parser.RawCapturePlan) bool {
	if a.ConfiguredRoot != b.ConfiguredRoot || a.CaptureRoot != b.CaptureRoot ||
		a.SourceKey != b.SourceKey || !slices.Equal(a.SnapshotPaths, b.SnapshotPaths) || len(a.Entries) != len(b.Entries) ||
		!slices.Equal(a.SidecarRoots, b.SidecarRoots) {
		return false
	}
	for i := range a.Entries {
		if a.Entries[i] != b.Entries[i] {
			return false
		}
	}
	return true
}
