package parser

import (
	"context"
	"fmt"
	"path/filepath"
)

// single_file_source_set.go provides a reusable SourceSet for providers whose
// physical source is a single file. That file parses into one or more sessions
// (Cowork fans a single file into multiple sessions) but exposes no virtual
// member paths: lookup and fingerprinting address the physical file, and any
// fan-out happens inside the provider's parse closure. Reasonix (transcript +
// .jsonl.meta sidecar) is the first provider built on it; the other
// sidecar-fingerprint providers (vibe, commandcode, ...) can follow.
//
// Like MultiSessionContainerSourceSet, all agent-specific behavior is supplied
// through functional options (withFile*()), and the type implements SourceSet
// so it plugs into NewSourceSetFactory. The composite/sidecar fingerprint
// variance lives entirely inside each provider's WithFileFingerprint closure,
// so the base stays agnostic about sidecars until a shared helper is warranted.

// SingleFileSource is the engine-visible Opaque payload for a single-file
// source: one physical file under a configured root.
type SingleFileSource struct {
	Root string
	Path string
}

// SingleFileMatch is what discovery, classification, and lookup resolve to: the
// canonical source path plus an optional project hint surfaced on the SourceRef.
type SingleFileMatch struct {
	Path        string
	ProjectHint string
}

func (m SingleFileMatch) toSource(root string) SingleFileSource {
	return SingleFileSource{Root: root, Path: m.Path}
}

type singleFileConfig struct {
	// discoverFiles returns the source files under one root.
	discoverFiles func(root string) []SingleFileMatch
	discoverEach  func(context.Context, string, func(SingleFileMatch) error) error
	// watchRoots returns the provider WatchPlan roots for the configured roots.
	watchRoots func(roots []string) []WatchRoot
	// classifyPath maps a stored or changed path (including a sidecar event) to
	// its source. allowMissing relaxes existence checks for changed-path
	// tombstones.
	classifyPath func(root, path string, allowMissing bool) (SingleFileMatch, bool)
	// findFile resolves a raw session ID to its source under one root.
	findFile func(ctx context.Context, root, rawID string) (SingleFileMatch, bool)
	// fingerprint returns the source freshness fingerprint (Size/MTime/Hash);
	// the base supplies the Key. Sidecar/composite folding lives here.
	fingerprint func(ctx context.Context, src SingleFileSource) (SourceFingerprint, error)
	// parseFile parses the single file into zero or more sessions plus the IDs
	// of any sessions to exclude (remove). Empty results with no exclusions is a
	// clean no-session. The full ParseRequest is passed so the closure can apply
	// its own fingerprint stamping and project-hint fallback.
	parseFile func(ctx context.Context, src SingleFileSource, req ParseRequest) ([]ParseResult, []string, error)
	// alwaysComplete reports the result set as complete even when parseFile
	// yields nothing, instead of emitting SkipNoSession. Providers whose parse
	// drives session removal through exclusions (cowork) set this.
	alwaysComplete bool
	// storedSourceHintScope is the optional stored-source-hint-scope hook
	// (WithFileStoredSourceHintScope). When unset, StoredSourceHintScopes
	// resolves to nothing and the engine keeps its existing exact-file
	// ownership scope.
	storedSourceHintScope func(root, path string) (StoredSourceHintScope, bool)
}

type SingleFileOption func(*singleFileConfig)

func WithFileDiscovery(
	fn func(root string) []SingleFileMatch,
) SingleFileOption {
	return func(c *singleFileConfig) { c.discoverFiles = fn }
}

func WithStreamingFileDiscovery(
	fn func(context.Context, string, func(SingleFileMatch) error) error,
) SingleFileOption {
	return func(c *singleFileConfig) { c.discoverEach = fn }
}

func WithFileWatchRoots(
	fn func(roots []string) []WatchRoot,
) SingleFileOption {
	return func(c *singleFileConfig) { c.watchRoots = fn }
}

func WithFileChangedPathClassifier(
	fn func(root, path string, allowMissing bool) (SingleFileMatch, bool),
) SingleFileOption {
	return func(c *singleFileConfig) { c.classifyPath = fn }
}

func WithFileLookup(
	fn func(ctx context.Context, root, rawID string) (SingleFileMatch, bool),
) SingleFileOption {
	return func(c *singleFileConfig) { c.findFile = fn }
}

func WithFileFingerprint(
	fn func(ctx context.Context, src SingleFileSource) (SourceFingerprint, error),
) SingleFileOption {
	return func(c *singleFileConfig) { c.fingerprint = fn }
}

func WithFileParse(
	fn func(ctx context.Context, src SingleFileSource, req ParseRequest) ([]ParseResult, []string, error),
) SingleFileOption {
	return func(c *singleFileConfig) { c.parseFile = fn }
}

// WithFileStoredSourceHintScope registers the optional stored-source-hint
// scope hook that maps a changed or stored path back to the bounded
// stored-source scope the source owns. Cline enables it with its session
// directory; other single-file providers leave it unset and keep their
// existing exact-file ownership.
func WithFileStoredSourceHintScope(
	fn func(root, path string) (StoredSourceHintScope, bool),
) SingleFileOption {
	return func(c *singleFileConfig) { c.storedSourceHintScope = fn }
}

// WithAlwaysCompleteResultSet reports the result set as complete even when a
// parse yields no sessions, instead of skipping. Used by providers whose parse
// removes sessions via exclusions.
func WithAlwaysCompleteResultSet() SingleFileOption {
	return func(c *singleFileConfig) { c.alwaysComplete = true }
}

func NewSingleFileSourceSet(
	agent AgentType,
	roots []string,
	opts ...SingleFileOption,
) SingleFileSourceSet {
	cfg := singleFileConfig{}
	for _, opt := range opts {
		opt(&cfg)
	}
	switch {
	case cfg.discoverFiles == nil && cfg.discoverEach == nil:
		panic("single-file source set: missing WithFileDiscovery")
	case cfg.watchRoots == nil:
		panic("single-file source set: missing WithFileWatchRoots")
	case cfg.classifyPath == nil:
		panic("single-file source set: missing WithFileChangedPathClassifier")
	case cfg.findFile == nil:
		panic("single-file source set: missing WithFileLookup")
	case cfg.fingerprint == nil:
		panic("single-file source set: missing WithFileFingerprint")
	case cfg.parseFile == nil:
		panic("single-file source set: missing WithFileParse")
	}
	return SingleFileSourceSet{
		Agent: agent,
		Roots: CleanJSONLRoots(roots),
		cfg:   cfg,
	}
}

type SingleFileSourceSet struct {
	Agent AgentType
	Roots []string
	cfg   singleFileConfig
}

var _ SourceSet = SingleFileSourceSet{}

func (s SingleFileSourceSet) Discover(
	ctx context.Context,
) ([]SourceRef, error) {
	return CollectDiscoveredSources(ctx, s.DiscoverEach)
}

func (s SingleFileSourceSet) DiscoverEach(
	ctx context.Context, yield func(SourceRef) error,
) error {
	for _, root := range s.Roots {
		if err := ctx.Err(); err != nil {
			return err
		}
		if s.cfg.discoverEach != nil {
			if err := s.cfg.discoverEach(ctx, root, func(match SingleFileMatch) error {
				if match.Path == "" {
					return nil
				}
				return yield(s.SourceRef(root, match))
			}); err != nil {
				return err
			}
			continue
		}
		for _, match := range s.cfg.discoverFiles(root) {
			if match.Path == "" {
				continue
			}
			if err := yield(s.SourceRef(root, match)); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s SingleFileSourceSet) WatchPlan(
	context.Context,
) (WatchPlan, error) {
	return WatchPlan{Roots: s.cfg.watchRoots(s.Roots)}, nil
}

func (s SingleFileSourceSet) WatchRoots(
	ctx context.Context,
) ([]WatchRoot, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return WatchRootMetadata(s.cfg.watchRoots(s.Roots)), nil
}

// StoredSourceHintScopes implements StoredSourceHintScopeProvider for
// single-file providers with the optional WithFileStoredSourceHintScope hook
// (Cline). Sources without the hook return nothing so the engine keeps its
// existing exact-file ownership scope.
func (s SingleFileSourceSet) StoredSourceHintScopes(
	req ChangedPathRequest,
) []StoredSourceHintScope {
	if s.cfg.storedSourceHintScope == nil {
		return nil
	}
	for _, root := range s.Roots {
		if scope, ok := s.cfg.storedSourceHintScope(root, req.Path); ok {
			return []StoredSourceHintScope{scope}
		}
	}
	return nil
}

func (s SingleFileSourceSet) SourcesForChangedPath(
	ctx context.Context,
	req ChangedPathRequest,
) ([]SourceRef, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	allowMissing := JSONLMissingPathFallbackAllowed(req)
	// A watch event may originate from a configured root or one of its watched
	// subdirectories; resolve it back to the owning configured root before
	// classifying, so per-subdir watches attribute correctly.
	if req.WatchRoot != "" {
		watchRoot := filepath.Clean(req.WatchRoot)
		for _, configured := range s.Roots {
			if watchRoot == configured || SamePath(watchRoot, configured) ||
				PathUnderRoot(configured, watchRoot) {
				if match, ok := s.cfg.classifyPath(configured, req.Path, allowMissing); ok {
					return []SourceRef{s.SourceRef(configured, match)}, nil
				}
				return nil, nil
			}
		}
		return nil, nil
	}
	for _, root := range s.Roots {
		if match, ok := s.cfg.classifyPath(root, req.Path, allowMissing); ok {
			return []SourceRef{s.SourceRef(root, match)}, nil
		}
	}
	return nil, nil
}

func (s SingleFileSourceSet) FindSource(
	ctx context.Context,
	req FindSourceRequest,
) (SourceRef, bool, error) {
	if err := ctx.Err(); err != nil {
		return SourceRef{}, false, err
	}
	for _, path := range []string{req.StoredFilePath, req.FingerprintKey} {
		if path == "" {
			continue
		}
		for _, root := range s.Roots {
			match, ok := s.cfg.classifyPath(root, path, false)
			if !ok {
				continue
			}
			// classifyPath accepts a stored single-file path by shape, without
			// confirming it still exists. A fresh-source lookup must not return a
			// moved or deleted transcript: fall through to raw-ID re-resolution
			// instead, mirroring the MultiSessionContainerSourceSet.FindSource
			// freshness guard. Only RequireFreshSource gates this, so
			// PreferStoredSource semantics for still-present paths are unchanged.
			if req.RequireFreshSource && !IsRegularFile(match.Path) {
				continue
			}
			return s.SourceRef(root, match), true, nil
		}
	}
	if req.RawSessionID == "" {
		return SourceRef{}, false, nil
	}
	for _, root := range s.Roots {
		if err := ctx.Err(); err != nil {
			return SourceRef{}, false, err
		}
		if match, ok := s.cfg.findFile(ctx, root, req.RawSessionID); ok {
			return s.SourceRef(root, match), true, nil
		}
	}
	return SourceRef{}, false, nil
}

func (s SingleFileSourceSet) Fingerprint(
	ctx context.Context,
	source SourceRef,
) (SourceFingerprint, error) {
	if err := ctx.Err(); err != nil {
		return SourceFingerprint{}, err
	}
	src, ok := s.SourceFromRef(source)
	if !ok {
		return SourceFingerprint{}, fmt.Errorf(
			"%s source path unavailable", s.Agent,
		)
	}
	fingerprint, err := s.cfg.fingerprint(ctx, src)
	if err != nil {
		return SourceFingerprint{}, err
	}
	fingerprint.Key = FirstNonEmptyJSONLString(
		source.FingerprintKey, source.Key, src.Path,
	)
	return fingerprint, nil
}

// Parse resolves the request's source and parses its single file into one
// session. It satisfies the SourceSet interface; SourceSetProvider applies the
// request/config machine fallback before calling in, so req.Machine is already
// resolved here.
func (s SingleFileSourceSet) Parse(
	ctx context.Context,
	req ParseRequest,
) (ParseOutcome, error) {
	if err := ctx.Err(); err != nil {
		return ParseOutcome{}, err
	}
	src, ok := s.SourceFromRef(req.Source)
	if !ok {
		return ParseOutcome{}, fmt.Errorf("%s source path unavailable", s.Agent)
	}
	results, excluded, err := s.cfg.parseFile(ctx, src, req)
	if err != nil {
		return ParseOutcome{}, err
	}
	if !s.cfg.alwaysComplete && len(results) == 0 && len(excluded) == 0 {
		return ParseOutcome{
			ResultSetComplete: true,
			SkipReason:        SkipNoSession,
		}, nil
	}
	out := make([]ParseResultOutcome, 0, len(results))
	replace := len(results) > 0
	for i := range results {
		replace = replace && results[i].ReplacesStored
		out = append(out, ParseResultOutcome{
			Result:      results[i],
			DataVersion: DataVersionCurrent,
		})
	}
	return ParseOutcome{
		Results:            out,
		ExcludedSessionIDs: excluded,
		ResultSetComplete:  true,
		ForceReplace:       replace,
	}, nil
}

func (s SingleFileSourceSet) SourceRef(
	root string, match SingleFileMatch,
) SourceRef {
	return SourceRef{
		Provider:       s.Agent,
		Key:            match.Path,
		DisplayPath:    match.Path,
		FingerprintKey: match.Path,
		ProjectHint:    match.ProjectHint,
		Opaque:         match.toSource(root),
	}
}

func (s SingleFileSourceSet) SourceFromRef(
	source SourceRef,
) (SingleFileSource, bool) {
	switch src := source.Opaque.(type) {
	case SingleFileSource:
		return src, src.Path != ""
	case *SingleFileSource:
		if src != nil && src.Path != "" {
			return *src, true
		}
	}
	for _, candidate := range []string{
		source.DisplayPath, source.FingerprintKey, source.Key,
	} {
		if candidate == "" {
			continue
		}
		for _, root := range s.Roots {
			if match, ok := s.cfg.classifyPath(root, candidate, false); ok {
				return match.toSource(root), true
			}
		}
	}
	return SingleFileSource{}, false
}

// NewSingleFileProviderFactory builds a ProviderFactory for a single-file
// provider. It is a thin adapter over the generic SourceSetFactory; the build
// closure constructs the agent's configured source set.
func NewSingleFileProviderFactory(
	def AgentDef,
	caps Capabilities,
	build func(cfg ProviderConfig) SingleFileSourceSet,
) ProviderFactory {
	return NewSourceSetFactory(
		def, caps,
		func(cfg ProviderConfig) SourceSet { return build(cfg) },
	)
}

// PathUnderRoot reports whether candidate is root itself or nested under it.
func PathUnderRoot(root, candidate string) bool {
	_, ok := RelUnder(filepath.Clean(root), filepath.Clean(candidate))
	return ok
}
