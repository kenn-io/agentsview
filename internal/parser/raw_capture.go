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
	// RootAliases are other absolute client-side spellings of CaptureRoot.
	// They are persisted as lookup prefixes so hosted replay can resolve paths
	// recorded through a configured-root symlink without probing the client.
	RootAliases []string
	// ParentOmitted records that the parent file local parsing selects for the
	// transcript is not among the plan's entries, whatever kept it out: a
	// letter-case collision, the configured root, or another unrecordable path.
	// Replay cannot tell an omitted parent from a missing one, so it leaves the
	// parent unresolved instead of resolving it to another captured file.
	ParentOmitted bool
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
	sortJSONLSources(sessions)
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
		sortJSONLSources(sources)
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
		addJSONLSource(source, &sources, seen)
		return nil
	})
	sortJSONLSources(sources)
	return RawCaptureDiscovery{Sources: sources, Complete: err == nil}, err
}

// rawCaptureOmittedSourceError reports why discovery skips a home and what to change.
type rawCaptureOmittedSourceError struct{ reason string }

func (err rawCaptureOmittedSourceError) Error() string {
	return fmt.Sprintf("%v: %s", ErrInvalidRawCapturePlan, err.reason)
}

func (rawCaptureOmittedSourceError) Unwrap() error { return ErrInvalidRawCapturePlan }

// OnlyRawCaptureOmissions reports whether err describes only sources
// intentionally omitted by their planner. An unavailable root or a fatal
// sibling in a joined error must still stop backfill.
func OnlyRawCaptureOmissions(err error) bool {
	//nolint:errorlint // Match each error node separately so a fatal joined sibling is never hidden.
	switch current := err.(type) {
	case nil:
		return false
	case rawCaptureOmittedSourceError:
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

func rawCaptureIncompleteRootError(
	provider AgentType,
	root string,
	err error,
) (error, bool) {
	if _, ok := errors.AsType[DiscoveryIncompleteError](err); ok {
		return err, true
	}
	if errors.Is(err, errStreamingDirectoryChanged) {
		return incompleteDiscoveryError(
			provider, "discover raw capture root "+root, err,
		), true
	}
	if _, ok := errors.AsType[*os.PathError](err); ok {
		return incompleteDiscoveryError(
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
		return RawCapturePlan{}, false, invalidRawCapturePlan(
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
		return RawCapturePlan{}, invalidRawCapturePlan("unsupported source shape or snapshot requirement")
	}
	if plan.SourceKey == "" || plan.SourceKey != source.Key {
		return RawCapturePlan{}, invalidRawCapturePlan("source key does not match provider source")
	}
	configuredRoot, err := validateRawCaptureRoot("configured", plan.ConfiguredRoot)
	if err != nil {
		return RawCapturePlan{}, err
	}
	captureRoot, err := validateRawCaptureRoot("capture", plan.CaptureRoot)
	if err != nil {
		return RawCapturePlan{}, err
	}
	rootAliases := make([]string, 0, len(plan.RootAliases))
	for _, alias := range plan.RootAliases {
		validated, err := validateRawCaptureRootAlias(alias, captureRoot)
		if err != nil {
			return RawCapturePlan{}, err
		}
		rootAliases = append(rootAliases, validated)
	}
	if len(plan.Entries) == 0 {
		return RawCapturePlan{}, invalidRawCapturePlan("source has no entries")
	}
	sidecarRoots := make([]string, 0, len(plan.SidecarRoots))
	for _, root := range plan.SidecarRoots {
		validated, err := validateRawCaptureRoot("sidecar", root)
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
			return RawCapturePlan{}, invalidRawCapturePlan("entry path %q is not a safe relative path", logical)
		}
		if _, exists := seen[logical]; exists {
			return RawCapturePlan{}, invalidRawCapturePlan("entry path %q is duplicated", logical)
		}
		seen[logical] = struct{}{}

		localPath := filepath.Clean(entries[i].LocalPath)
		if !filepath.IsAbs(localPath) {
			return RawCapturePlan{}, invalidRawCapturePlan("entry %q path must be absolute", logical)
		}
		resolvedPath, err := filepath.EvalSymlinks(localPath)
		if err != nil {
			return RawCapturePlan{}, invalidRawCapturePlan(
				"resolve entry %q: %s", logical, rawCaptureFilesystemError(err),
			)
		}
		if !rawCapturePathWithin(captureRoot, resolvedPath) &&
			!rawCapturePathWithin(configuredRoot, resolvedPath) &&
			!slices.ContainsFunc(sidecarRoots, func(root string) bool {
				return rawCapturePathWithin(root, resolvedPath)
			}) {
			return RawCapturePlan{}, invalidRawCapturePlan("entry %q escapes provider roots", logical)
		}
		info, err := os.Stat(resolvedPath)
		if err != nil {
			return RawCapturePlan{}, invalidRawCapturePlan(
				"stat entry %q: %s", logical, rawCaptureFilesystemError(err),
			)
		}
		if !info.Mode().IsRegular() {
			return RawCapturePlan{}, invalidRawCapturePlan("entry %q is not a regular file", logical)
		}
		entries[i].LocalPath = filepath.Clean(resolvedPath)
		if entries[i].Appendable {
			appendable++
		}
	}
	switch capabilities.Append {
	case RawCaptureAppendReplaceOnly:
		if appendable != 0 {
			return RawCapturePlan{}, invalidRawCapturePlan("replace-only source has an appendable entry")
		}
	case RawCaptureAppendOne:
		if appendable != 1 {
			return RawCapturePlan{}, invalidRawCapturePlan("source must have exactly one appendable entry")
		}
	case RawCaptureAppendMany:
		if appendable == 0 {
			return RawCapturePlan{}, invalidRawCapturePlan("source must have an appendable entry")
		}
	default:
		return RawCapturePlan{}, invalidRawCapturePlan("unknown append policy %d", capabilities.Append)
	}
	if capabilities.Shape == RawCaptureShapeSQLite && len(entries) != 1 {
		return RawCapturePlan{}, invalidRawCapturePlan("SQLite source must have exactly one entry")
	}
	if plan.SnapshotPath != "" {
		if capabilities.Shape != RawCaptureShapeSQLiteArchive {
			return RawCapturePlan{}, invalidRawCapturePlan("snapshot path requires a SQLite archive")
		}
		if _, ok := seen[plan.SnapshotPath]; !ok {
			return RawCapturePlan{}, invalidRawCapturePlan("snapshot path does not name an archive entry")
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
		RootAliases:    rootAliases,
		ParentOmitted:  plan.ParentOmitted,
		SidecarRoots:   sidecarRoots,
		SnapshotPath:   plan.SnapshotPath,
	}, nil
}

// sameRootDirectory reports whether candidate names root's directory. An exact
// match qualifies. A spelling that differs only by letter case qualifies only
// when the filesystem identifies both as one directory, so a case-distinct
// directory on a case-sensitive volume is never treated as the root.
func sameRootDirectory(candidate, root string) bool {
	if candidate == root {
		return true
	}
	if !strings.EqualFold(candidate, root) {
		return false
	}
	candidateInfo, err := os.Stat(candidate)
	if err != nil {
		return false
	}
	rootInfo, err := os.Stat(root)
	return err == nil && os.SameFile(candidateInfo, rootInfo)
}

func validateRawCaptureRootAlias(alias, captureRoot string) (string, error) {
	alias = filepath.Clean(alias)
	if !filepath.IsAbs(alias) {
		return "", invalidRawCapturePlan("root alias must be absolute")
	}
	resolved, err := filepath.EvalSymlinks(alias)
	if err != nil {
		return "", invalidRawCapturePlan(
			"resolve root alias: %s", rawCaptureFilesystemError(err),
		)
	}
	if !sameRootDirectory(filepath.Clean(resolved), captureRoot) {
		return "", invalidRawCapturePlan("root alias does not resolve to capture root")
	}
	return alias, nil
}

func validateRawCaptureRoot(kind, root string) (string, error) {
	root = filepath.Clean(root)
	if !filepath.IsAbs(root) {
		return "", invalidRawCapturePlan("%s root must be absolute", kind)
	}
	resolved, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", invalidRawCapturePlan(
			"resolve %s root: %s", kind, rawCaptureFilesystemError(err),
		)
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", invalidRawCapturePlan(
			"stat %s root: %s", kind, rawCaptureFilesystemError(err),
		)
	}
	if !info.IsDir() {
		return "", invalidRawCapturePlan("%s root is not a directory", kind)
	}
	return filepath.Clean(resolved), nil
}

// RawCapturePathWithin reports whether candidate is root or lies below it,
// comparing cleaned paths with filepath.Rel's platform rules.
func RawCapturePathWithin(root, candidate string) bool {
	return rawCapturePathWithin(root, candidate)
}

func rawCapturePathWithin(root, candidate string) bool {
	rel, err := filepath.Rel(filepath.Clean(root), filepath.Clean(candidate))
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func invalidRawCapturePlan(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalidRawCapturePlan, fmt.Sprintf(format, args...))
}

func rawCaptureFilesystemError(err error) string {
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
