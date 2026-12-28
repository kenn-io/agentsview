package parser

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"go.kenn.io/agentsview/internal/rawpath"
)

const ProviderFeatureRawCapture = "raw capture"

const ProviderFeatureRawSnapshotSessions = "raw snapshot sessions"

// RawCaptureMaxEntries is the default manifest entry limit. rawsync initializes
// DefaultManifestLimits().MaxEntries from it; custody may be given explicit
// ManifestLimits, and providers that treat a source as one atomic manifest stop
// planning past this default.
const RawCaptureMaxEntries = 4096

var ErrInvalidRawCapturePlan = errors.New("invalid raw capture plan")

// ErrRawCaptureDeferred leaves a shared-file change to the periodic audit.
var ErrRawCaptureDeferred = errors.New("raw capture deferred to audit")

// RawCaptureShape describes the physical shape a provider exposes for raw
// capture. The zero value is unsupported.
type RawCaptureShape uint8

const (
	RawCaptureShapeUnsupported RawCaptureShape = iota
	RawCaptureShapeFiles
	RawCaptureShapeSQLite
	// RawCaptureShapeSQLiteArchive combines an optional SQLite backup with files.
	RawCaptureShapeSQLiteArchive
)

// RawCaptureAppendPolicy declares which entries can safely extend while
// retaining the prior generation's ordered object references.
type RawCaptureAppendPolicy uint8

const (
	RawCaptureAppendReplaceOnly RawCaptureAppendPolicy = iota
	RawCaptureAppendOne
	RawCaptureAppendMany
)

// RawCaptureSnapshotRequirement declares how capture obtains a consistent
// source view. The zero value requires no provider-specific snapshot.
type RawCaptureSnapshotRequirement uint8

const (
	RawCaptureSnapshotNone RawCaptureSnapshotRequirement = iota
	RawCaptureSnapshotOnlineBackup
)

// RawCaptureCapabilities declares a provider's raw source shape. Providers
// default to unsupported and must implement RawCaptureProvider when enabled.
type RawCaptureCapabilities struct {
	Support  CapabilitySupport
	Shape    RawCaptureShape
	Append   RawCaptureAppendPolicy
	Snapshot RawCaptureSnapshotRequirement
}

// RawCaptureEntry maps one provider-owned local file to its logical manifest
// path. Path always uses slash separators and is relative to CaptureRoot.
type RawCaptureEntry struct {
	Path       string
	LocalPath  string
	Appendable bool
}

// RawCapturePlan is the complete physical membership of one logical source.
type RawCapturePlan struct {
	ConfiguredRoot string
	CaptureRoot    string
	SourceKey      string
	Entries        []RawCaptureEntry
	// SidecarRoots lists additional local directories whose files a
	// provider reads as inputs for this source, such as a second Codex
	// home's session_index.jsonl. Entries may live under any of them.
	SidecarRoots []string
	// SnapshotPath names the SQLite archive entry requiring online backup.
	// Empty means the archive currently contains files only.
	SnapshotPath string
}

// RawCaptureDiscovery reports physical sources and whether every configured
// root was enumerated successfully. Incomplete results may still be captured,
// but callers must not infer deletions from omitted sources.
type RawCaptureDiscovery struct {
	Sources  []SourceRef
	Complete bool
}

// RawCaptureProvider is the optional provider-owned physical source contract.
type RawCaptureProvider interface {
	PlanRawCapture(context.Context, SourceRef) (RawCapturePlan, error)
}

// RawCaptureSourceProvider optionally exposes physical raw sources separately
// from the provider's normalized per-session discovery surface.
type RawCaptureSourceProvider interface {
	RawCaptureSourcesForChangedPath(
		context.Context, ChangedPathRequest,
	) ([]SourceRef, error)
}

// RawSnapshotSessionProvider fans one physical raw-capture source out to its
// logical session sources. Providers whose ordinary Fingerprint and Parse
// operate on session-scoped virtual sources -- a single shared SQLite store
// captured as one physical file -- implement it so raw-snapshot parsing can
// enumerate and parse every logical session inside a materialized copy of
// that file through the provider's own per-session contract.
type RawSnapshotSessionProvider interface {
	RawSnapshotSessions(context.Context, SourceRef) ([]SourceRef, error)
}

// ResolveRawSnapshotSessions returns the logical session sources of one
// physical raw-capture source when the provider fans SQLite raw snapshots out
// to session-scoped virtual sources. File-shaped sources keep the caller's
// single-source flow and report supported=false without an error.
func ResolveRawSnapshotSessions(
	ctx context.Context,
	provider Provider,
	source SourceRef,
) ([]SourceRef, bool, error) {
	shape := provider.Capabilities().RawCapture.Shape
	if shape != RawCaptureShapeSQLite && shape != RawCaptureShapeSQLiteArchive {
		return nil, false, nil
	}
	fanout, ok := provider.(RawSnapshotSessionProvider)
	if !ok {
		return nil, false, UnsupportedProviderFeatureError{
			Provider: provider.Definition().Type,
			Feature:  ProviderFeatureRawSnapshotSessions,
		}
	}
	sessions, err := fanout.RawSnapshotSessions(ctx, source)
	if err != nil {
		return nil, true, err
	}
	SortJSONLSources(sessions)
	return sessions, true, nil
}

// StreamingRawCaptureSourceProvider emits physical raw sources without
// retaining the provider's complete discovery result in memory.
type StreamingRawCaptureSourceProvider interface {
	DiscoverRawCaptureSourcesEach(
		context.Context, func(SourceRef) error,
	) (complete bool, err error)
}

type rawCaptureDiscoveryProgressContextKey struct{}

// WithRawCaptureDiscoveryProgress installs the periodic auditor's bounded
// traversal handshake. Raw-capture providers report each filesystem entry or
// configured root before examining it so the auditor can suspend the scan.
func WithRawCaptureDiscoveryProgress(
	ctx context.Context,
	progress func() error,
) context.Context {
	return context.WithValue(ctx, rawCaptureDiscoveryProgressContextKey{}, progress)
}

// ReportRawCaptureDiscoveryProgress reports one physical discovery step when
// a bounded traversal handshake is installed. Other discovery callers pay no
// callback cost beyond the context lookup.
func ReportRawCaptureDiscoveryProgress(ctx context.Context) error {
	progress, _ := ctx.Value(rawCaptureDiscoveryProgressContextKey{}).(func() error)
	if progress == nil {
		return nil
	}
	return progress()
}

// StreamRawCaptureSources discovers physical raw sources through the bounded
// callback surface required by raw-capture providers.
func StreamRawCaptureSources(
	ctx context.Context,
	provider Provider,
	yield func(SourceRef) error,
) (bool, error) {
	if streaming, ok := provider.(StreamingRawCaptureSourceProvider); ok {
		return streaming.DiscoverRawCaptureSourcesEach(ctx, yield)
	}
	return false, UnsupportedProviderFeatureError{
		Provider: provider.Definition().Type,
		Feature:  ProviderFeatureRawCapture,
	}
}

// DiscoverRawCaptureSources discovers physical raw sources without parsing.
func DiscoverRawCaptureSources(
	ctx context.Context,
	provider Provider,
) (RawCaptureDiscovery, error) {
	if _, ok := provider.(StreamingRawCaptureSourceProvider); ok {
		var sources []SourceRef
		complete, err := StreamRawCaptureSources(ctx, provider, func(source SourceRef) error {
			sources = append(sources, source)
			return nil
		})
		SortJSONLSources(sources)
		return RawCaptureDiscovery{Sources: sources, Complete: complete}, err
	}
	if provider.Capabilities().RawCapture.Support == CapabilitySupported {
		return RawCaptureDiscovery{}, UnsupportedProviderFeatureError{
			Provider: provider.Definition().Type,
			Feature:  ProviderFeatureRawCapture,
		}
	}
	if streaming, ok := provider.(StreamingDiscoverer); ok {
		return collectRawCaptureDiscovery(ctx, streaming.DiscoverEach)
	}
	sources, err := provider.Discover(ctx)
	return RawCaptureDiscovery{Sources: sources, Complete: err == nil}, err
}

func collectRawCaptureDiscovery(
	ctx context.Context,
	discover func(context.Context, func(SourceRef) error) error,
) (RawCaptureDiscovery, error) {
	var sources []SourceRef
	seen := make(map[string]struct{})
	err := discover(ctx, func(source SourceRef) error {
		AddJSONLSource(source, &sources, seen)
		return nil
	})
	SortJSONLSources(sources)
	return RawCaptureDiscovery{Sources: sources, Complete: err == nil}, err
}

// RawCaptureOmittedSourceError reports why discovery skips a home and what to change.
type RawCaptureOmittedSourceError struct{ Reason string }

func (err RawCaptureOmittedSourceError) Error() string {
	return fmt.Sprintf("%v: %s", ErrInvalidRawCapturePlan, err.Reason)
}

func (RawCaptureOmittedSourceError) Unwrap() error { return ErrInvalidRawCapturePlan }

// OnlyRawCaptureOmissions reports whether err describes only sources
// intentionally omitted by their planner. An unavailable root or a fatal
// sibling in a joined error must still stop backfill.
func OnlyRawCaptureOmissions(err error) bool {
	//nolint:errorlint // Match each error node separately so a fatal joined sibling is never hidden.
	switch current := err.(type) {
	case nil:
		return false
	case RawCaptureOmittedSourceError:
		return true
	case discoveryIncompleteError:
		return OnlyRawCaptureOmissions(current.cause)
	case interface{ Unwrap() []error }:
		members := current.Unwrap()
		for _, member := range members {
			if !OnlyRawCaptureOmissions(member) {
				return false
			}
		}
		return len(members) != 0
	default:
		return OnlyRawCaptureOmissions(errors.Unwrap(err))
	}
}

func RawCaptureIncompleteRootError(
	provider AgentType,
	root string,
	err error,
) (error, bool) {
	if _, ok := errors.AsType[DiscoveryIncompleteError](err); ok {
		return err, true
	}
	if errors.Is(err, ErrStreamingDirectoryChanged) {
		return IncompleteDiscoveryError(
			provider, "discover raw capture root "+root, err,
		), true
	}
	if _, ok := errors.AsType[*os.PathError](err); ok {
		return IncompleteDiscoveryError(
			provider, "discover raw capture root "+root, err,
		), true
	}
	return err, false
}

// RawCaptureSourcesForChangedPath maps a watcher event to physical raw
// sources without routing database events through per-session discovery.
func RawCaptureSourcesForChangedPath(
	ctx context.Context,
	provider Provider,
	req ChangedPathRequest,
) ([]SourceRef, error) {
	if physical, ok := provider.(RawCaptureSourceProvider); ok {
		return physical.RawCaptureSourcesForChangedPath(ctx, req)
	}
	return provider.SourcesForChangedPath(ctx, req)
}

// ResolveRawCapturePlan returns and validates a provider-owned raw source plan.
// Generic callers never inspect SourceRef.Opaque.
func ResolveRawCapturePlan(
	ctx context.Context,
	provider Provider,
	source SourceRef,
) (RawCapturePlan, bool, error) {
	if provider.Capabilities().RawCapture.Support != CapabilitySupported {
		return RawCapturePlan{}, false, nil
	}
	providerType := provider.Definition().Type
	if source.Provider != providerType {
		return RawCapturePlan{}, false, InvalidRawCapturePlan(
			"source provider %q does not match %q", source.Provider, providerType,
		)
	}
	planner, ok := provider.(RawCaptureProvider)
	if !ok {
		return RawCapturePlan{}, false, UnsupportedProviderFeatureError{
			Provider: providerType,
			Feature:  ProviderFeatureRawCapture,
		}
	}
	plan, err := planner.PlanRawCapture(ctx, source)
	if err != nil {
		return RawCapturePlan{}, false, err
	}
	validated, err := validateRawCapturePlan(provider.Capabilities().RawCapture, source, plan)
	if err != nil {
		return RawCapturePlan{}, false, err
	}
	return validated, true, nil
}

func validateRawCapturePlan(
	capabilities RawCaptureCapabilities,
	source SourceRef,
	plan RawCapturePlan,
) (RawCapturePlan, error) {
	switch {
	case capabilities.Shape == RawCaptureShapeFiles &&
		capabilities.Snapshot == RawCaptureSnapshotNone:
	case (capabilities.Shape == RawCaptureShapeSQLite || capabilities.Shape == RawCaptureShapeSQLiteArchive) &&
		capabilities.Snapshot == RawCaptureSnapshotOnlineBackup &&
		capabilities.Append == RawCaptureAppendReplaceOnly:
	default:
		return RawCapturePlan{}, InvalidRawCapturePlan("unsupported source shape or snapshot requirement")
	}
	if plan.SourceKey == "" || plan.SourceKey != source.Key {
		return RawCapturePlan{}, InvalidRawCapturePlan("source key does not match provider source")
	}
	configuredRoot, err := ValidateRawCaptureRoot("configured", plan.ConfiguredRoot)
	if err != nil {
		return RawCapturePlan{}, err
	}
	captureRoot, err := ValidateRawCaptureRoot("capture", plan.CaptureRoot)
	if err != nil {
		return RawCapturePlan{}, err
	}
	if len(plan.Entries) == 0 {
		return RawCapturePlan{}, InvalidRawCapturePlan("source has no entries")
	}
	sidecarRoots := make([]string, 0, len(plan.SidecarRoots))
	for _, root := range plan.SidecarRoots {
		validated, err := ValidateRawCaptureRoot("sidecar", root)
		if err != nil {
			return RawCapturePlan{}, err
		}
		sidecarRoots = append(sidecarRoots, validated)
	}

	entries := append([]RawCaptureEntry(nil), plan.Entries...)
	seen := make(map[string]struct{}, len(entries))
	appendable := 0
	for i := range entries {
		logical := entries[i].Path
		if err := rawpath.Validate(logical, rawpath.DefaultMaxBytes); err != nil {
			return RawCapturePlan{}, InvalidRawCapturePlan("entry path %q is not a safe relative path", logical)
		}
		if _, exists := seen[logical]; exists {
			return RawCapturePlan{}, InvalidRawCapturePlan("entry path %q is duplicated", logical)
		}
		seen[logical] = struct{}{}

		localPath := filepath.Clean(entries[i].LocalPath)
		if !filepath.IsAbs(localPath) {
			return RawCapturePlan{}, InvalidRawCapturePlan("entry %q path must be absolute", logical)
		}
		resolvedPath, err := filepath.EvalSymlinks(localPath)
		if err != nil {
			return RawCapturePlan{}, InvalidRawCapturePlan(
				"resolve entry %q: %s", logical, RawCaptureFilesystemError(err),
			)
		}
		if !RawCapturePathWithin(captureRoot, resolvedPath) &&
			!RawCapturePathWithin(configuredRoot, resolvedPath) &&
			!slices.ContainsFunc(sidecarRoots, func(root string) bool {
				return RawCapturePathWithin(root, resolvedPath)
			}) {
			return RawCapturePlan{}, InvalidRawCapturePlan("entry %q escapes provider roots", logical)
		}
		info, err := os.Stat(resolvedPath)
		if err != nil {
			return RawCapturePlan{}, InvalidRawCapturePlan(
				"stat entry %q: %s", logical, RawCaptureFilesystemError(err),
			)
		}
		if !info.Mode().IsRegular() {
			return RawCapturePlan{}, InvalidRawCapturePlan("entry %q is not a regular file", logical)
		}
		entries[i].LocalPath = filepath.Clean(resolvedPath)
		if entries[i].Appendable {
			appendable++
		}
	}
	switch capabilities.Append {
	case RawCaptureAppendReplaceOnly:
		if appendable != 0 {
			return RawCapturePlan{}, InvalidRawCapturePlan("replace-only source has an appendable entry")
		}
	case RawCaptureAppendOne:
		if appendable != 1 {
			return RawCapturePlan{}, InvalidRawCapturePlan("source must have exactly one appendable entry")
		}
	case RawCaptureAppendMany:
		if appendable == 0 {
			return RawCapturePlan{}, InvalidRawCapturePlan("source must have an appendable entry")
		}
	default:
		return RawCapturePlan{}, InvalidRawCapturePlan("unknown append policy %d", capabilities.Append)
	}
	if capabilities.Shape == RawCaptureShapeSQLite && len(entries) != 1 {
		return RawCapturePlan{}, InvalidRawCapturePlan("SQLite source must have exactly one entry")
	}
	if plan.SnapshotPath != "" {
		if capabilities.Shape != RawCaptureShapeSQLiteArchive {
			return RawCapturePlan{}, InvalidRawCapturePlan("snapshot path requires a SQLite archive")
		}
		if _, ok := seen[plan.SnapshotPath]; !ok {
			return RawCapturePlan{}, InvalidRawCapturePlan("snapshot path does not name an archive entry")
		}
	}
	slices.SortFunc(entries, func(a, b RawCaptureEntry) int {
		return strings.Compare(a.Path, b.Path)
	})
	return RawCapturePlan{
		ConfiguredRoot: configuredRoot,
		CaptureRoot:    captureRoot,
		SourceKey:      plan.SourceKey,
		Entries:        entries,
		SidecarRoots:   sidecarRoots,
		SnapshotPath:   plan.SnapshotPath,
	}, nil
}

func ValidateRawCaptureRoot(kind, root string) (string, error) {
	root = filepath.Clean(root)
	if !filepath.IsAbs(root) {
		return "", InvalidRawCapturePlan("%s root must be absolute", kind)
	}
	resolved, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", InvalidRawCapturePlan(
			"resolve %s root: %s", kind, RawCaptureFilesystemError(err),
		)
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", InvalidRawCapturePlan(
			"stat %s root: %s", kind, RawCaptureFilesystemError(err),
		)
	}
	if !info.IsDir() {
		return "", InvalidRawCapturePlan("%s root is not a directory", kind)
	}
	return filepath.Clean(resolved), nil
}

// RawCapturePathWithin reports whether candidate is root or lies below it,
// comparing cleaned paths with filepath.Rel's platform rules.
func RawCapturePathWithin(root, candidate string) bool {
	rel, err := filepath.Rel(filepath.Clean(root), filepath.Clean(candidate))
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func InvalidRawCapturePlan(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalidRawCapturePlan, fmt.Sprintf(format, args...))
}

func RawCaptureFilesystemError(err error) string {
	switch {
	case errors.Is(err, os.ErrNotExist):
		return "not found"
	case errors.Is(err, os.ErrPermission):
		return "permission denied"
	case errors.Is(err, os.ErrInvalid):
		return "invalid path"
	default:
		return "filesystem error"
	}
}
