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
// Like multiSessionContainerSourceSet, all agent-specific behavior is supplied
// through functional options (withFile*()), and the type implements SourceSet
// so it plugs into NewSourceSetFactory. The composite/sidecar fingerprint
// variance lives entirely inside each provider's WithFileFingerprint closure,
// so the base stays agnostic about sidecars until a shared helper is warranted.

// singleFileSource is the engine-visible Opaque payload for a single-file
// source: one physical file under a configured root.
type singleFileSource struct {
	Root string
	Path string
}

// singleFileMatch is what discovery, classification, and lookup resolve to: the
// canonical source path plus an optional project hint surfaced on the SourceRef.
type singleFileMatch struct {
	Path        string
	ProjectHint string
}

func (m singleFileMatch) toSource(root string) singleFileSource {
	return singleFileSource{Root: root, Path: m.Path}
}

type singleFileConfig struct {
	// discoverFiles returns the source files under one root.
	discoverFiles func(root string) []singleFileMatch
	discoverEach  func(context.Context, string, func(singleFileMatch) error) error
	// watchRoots returns the provider WatchPlan roots for the configured roots.
	watchRoots func(roots []string) []WatchRoot
	// classifyPath maps a stored or changed path (including a sidecar event) to
	// its source. allowMissing relaxes existence checks for changed-path
	// tombstones.
	classifyPath        func(root, path string, allowMissing bool) (singleFileMatch, bool)
	classifyPathContext func(context.Context, string, string, bool) (singleFileMatch, bool)
	// findFile resolves a raw session ID to its source under one root.
	findFile func(ctx context.Context, root, rawID string) (singleFileMatch, bool)
	// fingerprint returns the source freshness fingerprint (Size/MTime/Hash);
	// the base supplies the Key. Sidecar/composite folding lives here.
	fingerprint func(ctx context.Context, src singleFileSource) (SourceFingerprint, error)
	// parseFile parses the single file into zero or more sessions plus the IDs
	// of any sessions to exclude (remove). Empty results with no exclusions is a
	// clean no-session. The full ParseRequest is passed so the closure can apply
	// its own fingerprint stamping and project-hint fallback.
	parseFile             func(ctx context.Context, src singleFileSource, req ParseRequest) ([]ParseResult, []string, error)
	contentPaths          func(path string) []string
	contentPathsWithError func(context.Context, string) ([]string, error)
	contentExcluded       func(context.Context, string, func(string) bool) (bool, error)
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
	fn func(root string) []singleFileMatch,
) SingleFileOption {
	return func(c *singleFileConfig) { c.discoverFiles = fn }
}

func WithStreamingFileDiscovery(
	fn func(context.Context, string, func(singleFileMatch) error) error,
) SingleFileOption {
	return func(c *singleFileConfig) { c.discoverEach = fn }
}

func WithFileWatchRoots(
	fn func(roots []string) []WatchRoot,
) SingleFileOption {
	return func(c *singleFileConfig) { c.watchRoots = fn }
}

func WithFileChangedPathClassifier(
	fn func(root, path string, allowMissing bool) (singleFileMatch, bool),
) SingleFileOption {
	return func(c *singleFileConfig) { c.classifyPath = fn }
}

func WithContextFileChangedPathClassifier(fn func(context.Context, string, string, bool) (singleFileMatch, bool)) SingleFileOption {
	return func(c *singleFileConfig) { c.classifyPathContext = fn }
}

func WithFileLookup(
	fn func(ctx context.Context, root, rawID string) (singleFileMatch, bool),
) SingleFileOption {
	return func(c *singleFileConfig) { c.findFile = fn }
}

func WithFileFingerprint(
	fn func(ctx context.Context, src singleFileSource) (SourceFingerprint, error),
) SingleFileOption {
	return func(c *singleFileConfig) { c.fingerprint = fn }
}

func WithFileContentPaths(fn func(string) []string) SingleFileOption {
	return func(c *singleFileConfig) { c.contentPaths = fn }
}

func WithFileContentPathsWithError(fn func(context.Context, string) ([]string, error)) SingleFileOption {
	return func(c *singleFileConfig) { c.contentPathsWithError = fn }
}

func WithFileContentExcluded(fn func(context.Context, string, func(string) bool) (bool, error)) SingleFileOption {
	return func(c *singleFileConfig) { c.contentExcluded = fn }
}

func WithFileParse(
	fn func(ctx context.Context, src singleFileSource, req ParseRequest) ([]ParseResult, []string, error),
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
) singleFileSourceSet {
	cfg := singleFileConfig{}
	for _, opt := range opts {
		opt(&cfg)
	}
	switch {
	case cfg.discoverFiles == nil && cfg.discoverEach == nil:
		panic("single-file source set: missing WithFileDiscovery")
	case cfg.watchRoots == nil:
		panic("single-file source set: missing WithFileWatchRoots")
	case cfg.classifyPath == nil && cfg.classifyPathContext == nil:
		panic("single-file source set: missing WithFileChangedPathClassifier")
	case cfg.findFile == nil:
		panic("single-file source set: missing WithFileLookup")
	case cfg.fingerprint == nil:
		panic("single-file source set: missing WithFileFingerprint")
	case cfg.parseFile == nil:
		panic("single-file source set: missing WithFileParse")
	}
	return singleFileSourceSet{
		agent: agent,
		roots: cleanJSONLRoots(roots),
		cfg:   cfg,
	}
}

type singleFileSourceSet struct {
	agent AgentType
	roots []string
	cfg   singleFileConfig
}

var _ SourceSet = singleFileSourceSet{}

func (s singleFileSourceSet) Discover(
	ctx context.Context,
) ([]SourceRef, error) {
	return collectDiscoveredSources(ctx, s.DiscoverEach)
}

func (s singleFileSourceSet) DiscoverEach(
	ctx context.Context, yield func(SourceRef) error,
) error {
	for _, root := range s.roots {
		if err := ctx.Err(); err != nil {
			return err
		}
		if s.cfg.discoverEach != nil {
			if err := s.cfg.discoverEach(ctx, root, func(match singleFileMatch) error {
				if match.Path == "" {
					return nil
				}
				return yield(s.sourceRef(root, match))
			}); err != nil {
				return err
			}
			continue
		}
		for _, match := range s.cfg.discoverFiles(root) {
			if match.Path == "" {
				continue
			}
			if err := yield(s.sourceRef(root, match)); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s singleFileSourceSet) WatchPlan(
	context.Context,
) (WatchPlan, error) {
	return WatchPlan{Roots: s.cfg.watchRoots(s.roots)}, nil
}

func (s singleFileSourceSet) WatchRoots(
	ctx context.Context,
) ([]WatchRoot, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return watchRootMetadata(s.cfg.watchRoots(s.roots)), nil
}

// StoredSourceHintScopes implements StoredSourceHintScopeProvider for
// single-file providers with the optional WithFileStoredSourceHintScope hook
// (Cline). Sources without the hook return nothing so the engine keeps its
// existing exact-file ownership scope.
func (s singleFileSourceSet) StoredSourceHintScopes(
	req ChangedPathRequest,
) []StoredSourceHintScope {
	if s.cfg.storedSourceHintScope == nil {
		return nil
	}
	for _, root := range s.roots {
		if scope, ok := s.cfg.storedSourceHintScope(root, req.Path); ok {
			return []StoredSourceHintScope{scope}
		}
	}
	return nil
}

func (s singleFileSourceSet) SourcesForChangedPath(
	ctx context.Context,
	req ChangedPathRequest,
) ([]SourceRef, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	allowMissing := jsonlMissingPathFallbackAllowed(req)
	// A watch event may originate from a configured root or one of its watched
	// subdirectories; resolve it back to the owning configured root before
	// classifying, so per-subdir watches attribute correctly.
	if req.WatchRoot != "" {
		watchRoot := filepath.Clean(req.WatchRoot)
		for _, configured := range s.roots {
			if watchRoot == configured || samePath(watchRoot, configured) ||
				pathUnderRoot(configured, watchRoot) {
				if match, ok := s.classifyPath(ctx, configured, req.Path, allowMissing); ok {
					return []SourceRef{s.sourceRef(configured, match)}, nil
				}
				return nil, nil
			}
		}
		return nil, nil
	}
	for _, root := range s.roots {
		if match, ok := s.classifyPath(ctx, root, req.Path, allowMissing); ok {
			return []SourceRef{s.sourceRef(root, match)}, nil
		}
	}
	return nil, nil
}

func (s singleFileSourceSet) FindSource(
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
		for _, root := range s.roots {
			match, ok := s.classifyPath(ctx, root, path, false)
			if !ok {
				continue
			}
			// classifyPath accepts a stored single-file path by shape, without
			// confirming it still exists. A fresh-source lookup must not return a
			// moved or deleted transcript: fall through to raw-ID re-resolution
			// instead, mirroring the multiSessionContainerSourceSet.FindSource
			// freshness guard. Only RequireFreshSource gates this, so
			// PreferStoredSource semantics for still-present paths are unchanged.
			if req.RequireFreshSource && !IsRegularFile(match.Path) {
				continue
			}
			return s.sourceRef(root, match), true, nil
		}
	}
	if req.RawSessionID == "" {
		return SourceRef{}, false, nil
	}
	for _, root := range s.roots {
		if err := ctx.Err(); err != nil {
			return SourceRef{}, false, err
		}
		if match, ok := s.cfg.findFile(ctx, root, req.RawSessionID); ok {
			return s.sourceRef(root, match), true, nil
		}
	}
	return SourceRef{}, false, nil
}

func (s singleFileSourceSet) classifyPath(ctx context.Context, root, path string, allowMissing bool) (singleFileMatch, bool) {
	if s.cfg.classifyPathContext != nil {
		return s.cfg.classifyPathContext(ctx, root, path, allowMissing)
	}
	return s.cfg.classifyPath(root, path, allowMissing)
}

func (s singleFileSourceSet) Fingerprint(
	ctx context.Context,
	source SourceRef,
) (SourceFingerprint, error) {
	if err := ctx.Err(); err != nil {
		return SourceFingerprint{}, err
	}
	src, ok := s.sourceFromRef(ctx, source)
	if !ok {
		return SourceFingerprint{}, fmt.Errorf(
			"%s source path unavailable", s.agent,
		)
	}
	fingerprint, err := s.cfg.fingerprint(ctx, src)
	if err != nil {
		return SourceFingerprint{}, err
	}
	fingerprint.Key = firstNonEmptyJSONLString(
		source.FingerprintKey, source.Key, src.Path,
	)
	return fingerprint, nil
}

// Parse resolves the request's source and parses its single file into one
// session. It satisfies the SourceSet interface; SourceSetProvider applies the
// request/config machine fallback before calling in, so req.Machine is already
// resolved here.
func (s singleFileSourceSet) Parse(
	ctx context.Context,
	req ParseRequest,
) (ParseOutcome, error) {
	if err := ctx.Err(); err != nil {
		return ParseOutcome{}, err
	}
	src, ok := s.sourceFromRef(ctx, req.Source)
	if !ok {
		return ParseOutcome{}, fmt.Errorf("%s source path unavailable", s.agent)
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
		replace = replace && results[i].replacesStored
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

func (s singleFileSourceSet) sourceRef(
	root string, match singleFileMatch,
) SourceRef {
	var companions func(context.Context) ([]string, error)
	if s.cfg.contentPaths != nil {
		companions = func(context.Context) ([]string, error) { return s.cfg.contentPaths(match.Path), nil }
	}
	if s.cfg.contentPathsWithError != nil {
		companions = func(ctx context.Context) ([]string, error) { return s.cfg.contentPathsWithError(ctx, match.Path) }
	}
	var excluded func(context.Context, func(string) bool) (bool, error)
	if s.cfg.contentExcluded != nil {
		excluded = func(ctx context.Context, matches func(string) bool) (bool, error) {
			return s.cfg.contentExcluded(ctx, match.Path, matches)
		}
	}
	return SourceRef{
		Provider:        s.agent,
		ConfiguredRoot:  root,
		ContentPaths:    companions,
		ContentExcluded: excluded,
		Key:             match.Path,
		DisplayPath:     match.Path,
		FingerprintKey:  match.Path,
		ProjectHint:     match.ProjectHint,
		Opaque:          match.toSource(root),
	}
}

func (s singleFileSourceSet) sourceFromRef(
	ctx context.Context, source SourceRef,
) (singleFileSource, bool) {
	switch src := source.Opaque.(type) {
	case singleFileSource:
		return src, src.Path != ""
	case *singleFileSource:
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
		for _, root := range s.roots {
			if match, ok := s.classifyPath(ctx, root, candidate, false); ok {
				return match.toSource(root), true
			}
		}
	}
	return singleFileSource{}, false
}

// NewSingleFileProviderFactory builds a ProviderFactory for a single-file
// provider. It is a thin adapter over the generic SourceSetFactory; the build
// closure constructs the agent's configured source set.
func NewSingleFileProviderFactory(
	def AgentDef,
	caps Capabilities,
	build func(cfg ProviderConfig) singleFileSourceSet,
) ProviderFactory {
	return NewSourceSetFactory(
		def, caps,
		func(cfg ProviderConfig) SourceSet { return build(cfg) },
	)
}

// pathUnderRoot reports whether candidate is root itself or nested under it.
func pathUnderRoot(root, candidate string) bool {
	_, ok := relUnder(filepath.Clean(root), filepath.Clean(candidate))
	return ok
}
