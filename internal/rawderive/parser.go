package rawderive

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/rawpath"
	"go.kenn.io/agentsview/internal/rawsync"
)

// ParsedManifest is the provider-owned normalized outcome for one raw source
// generation. Tombstones intentionally carry an empty outcome.
type ParsedManifest struct {
	Outcome   parser.ParseOutcome
	Tombstone bool
	// ReplaceSessionContent requests full content replacement for emitted
	// sessions only. Unlike Outcome.ForceReplace, it does not authorize
	// removing archived sessions absent from this source generation.
	ReplaceSessionContent bool
}

// ProviderParser dispatches materialized sources through registered provider
// implementations.
type ProviderParser struct {
	factories map[parser.AgentType]parser.ProviderFactory
	machine   string
}

// NewProviderParser constructs a provider dispatcher from an explicit factory
// registry.
func NewProviderParser(
	factories []parser.ProviderFactory,
	machine string,
) (*ProviderParser, error) {
	if strings.TrimSpace(machine) == "" {
		return nil, fmt.Errorf("%w: parser machine is required", rawsync.ErrInvalid)
	}
	registry := make(map[parser.AgentType]parser.ProviderFactory, len(factories))
	for _, factory := range factories {
		if factory == nil || factory.Definition().Type == "" {
			return nil, fmt.Errorf("%w: provider factory is invalid", rawsync.ErrInvalid)
		}
		providerType := factory.Definition().Type
		if _, exists := registry[providerType]; exists {
			return nil, fmt.Errorf("%w: duplicate provider factory %q", rawsync.ErrInvalid, providerType)
		}
		registry[providerType] = factory
	}
	return &ProviderParser{factories: registry, machine: machine}, nil
}

// Parse discovers the single provider source described by manifest, verifies
// its raw-capture membership, and invokes that provider's parser.
func (p *ProviderParser) Parse(
	ctx context.Context,
	manifest rawsync.CanonicalManifest,
	materialized *Materialization,
) (ParsedManifest, error) {
	if p == nil {
		return ParsedManifest{}, fmt.Errorf("%w: provider parser is missing", rawsync.ErrInvalid)
	}
	if err := rawsync.ValidateCanonicalManifest(manifest); err != nil {
		return ParsedManifest{}, err
	}
	if manifest.Manifest.Kind == rawsync.ManifestTombstone {
		return ParsedManifest{Tombstone: true}, nil
	}
	if materialized == nil || materialized.Root() == "" {
		return ParsedManifest{}, fmt.Errorf("%w: materialized source is required", rawsync.ErrInvalid)
	}
	// The materialized tree is untrusted client data: every cwd recorded in
	// transcripts and provider databases names the capturing host, never this
	// worker. Pin project attribution to transcript metadata and lexical path
	// rules for the whole hosted pipeline -- discovery, plan matching,
	// fingerprinting, and parsing -- so provider helpers cannot walk this
	// server's filesystem or read its .git metadata from an attacker-chosen
	// cwd.
	ctx = parser.WithoutFilesystemProjectDiscovery(ctx)
	provider, source, _, _, paths, err := p.prepareSource(ctx, manifest, materialized, false)
	if err != nil {
		return ParsedManifest{}, err
	}
	sessions, fanOut, err := parser.ResolveRawSnapshotSessions(ctx, provider, source)
	if err != nil {
		return ParsedManifest{}, redactMaterializedError(
			"resolving raw snapshot sessions", err, materialized.Root(),
		)
	}
	if fanOut {
		return p.parseRawSnapshotSessions(ctx, provider, paths, materialized, sessions)
	}
	fingerprint, err := provider.Fingerprint(ctx, source)
	if err != nil {
		return ParsedManifest{}, redactMaterializedError("fingerprinting provider source", err, materialized.Root())
	}
	fingerprint.Key = paths.rewrite(fingerprint.Key)
	source.Key = manifest.Manifest.SourceKey
	source.DisplayPath = paths.rewrite(source.DisplayPath)
	source.FingerprintKey = paths.rewrite(source.FingerprintKey)
	if source.DisplayPath == "" {
		source.DisplayPath = manifest.Manifest.SourceKey
	}
	if source.FingerprintKey == "" {
		source.FingerprintKey = manifest.Manifest.SourceKey
	}
	if fingerprint.Key == "" {
		fingerprint.Key = source.FingerprintKey
	}
	outcome, err := provider.Parse(ctx, parser.ParseRequest{
		Source:             source,
		Fingerprint:        fingerprint,
		Machine:            p.machine,
		ForceParse:         true,
		StoredPathResolver: paths.resolve,
	})
	if err != nil {
		return ParsedManifest{}, redactMaterializedError("parsing provider source", err, materialized.Root())
	}
	rewriteParseOutcome(&outcome, paths, materialized.Root())
	return ParsedManifest{Outcome: outcome}, nil
}

func (p *ProviderParser) prepareSource(
	ctx context.Context, manifest rawsync.CanonicalManifest, materialized *Materialization, localArchive bool,
) (parser.Provider, parser.SourceRef, []parser.SourceRef, []parser.SourceRef, *stablePathMap, error) {
	factory, ok := p.factories[manifest.Manifest.Provider]
	if !ok {
		return nil, parser.SourceRef{}, nil, nil, nil, fmt.Errorf(
			"%w: provider %q is not registered", rawsync.ErrInvalid, manifest.Manifest.Provider,
		)
	}
	// A manifest is provider-owned custody data, but the factory registry
	// is this worker's: only a factory that explicitly advertises raw-capture
	// support may construct a provider for hosted derivation. Rejecting
	// earlier keeps unvetted discovery code off the materialized tree.
	if factory.Capabilities().RawCapture.Support != parser.CapabilitySupported {
		return nil, parser.SourceRef{}, nil, nil, nil, fmt.Errorf(
			"%w: provider %q does not support %s", rawsync.ErrInvalid,
			manifest.Manifest.Provider, parser.ProviderFeatureRawCapture,
		)
	}
	paths := newStablePathMap(manifest, materialized)
	roots := materializedProviderRoots(manifest, materialized)
	provider := factory.NewProvider(parser.ProviderConfig{
		Roots:                 roots,
		MetadataDirs:          materializedProviderMetadataDirs(manifest, materialized, roots),
		Machine:               p.machine,
		StableSourceSnapshots: true,
		PathRewriter:          paths.rewrite,
		StoredPathResolver:    paths.resolve,
	})
	if provider == nil {
		return nil, parser.SourceRef{}, nil, nil, nil, fmt.Errorf("%w: provider construction failed", rawsync.ErrInvalid)
	}
	discovery, err := parser.DiscoverRawCaptureSources(ctx, provider)
	if err != nil {
		return nil, parser.SourceRef{}, nil, nil, nil, redactMaterializedError("discovering provider source", err, materialized.Root())
	}
	if !discovery.Complete {
		return nil, parser.SourceRef{}, nil, nil, nil, errors.New("provider raw-capture discovery is incomplete")
	}
	source, members, err := matchProviderSource(ctx, provider, discovery.Sources, manifest, materialized, localArchive)
	if err != nil {
		return nil, parser.SourceRef{}, nil, nil, nil, err
	}
	paths.bindSource(source, manifest.Manifest.SourceKey)
	return provider, source, discovery.Sources, members, paths, nil
}

// materializedProviderRoots reconstructs provider discovery roots inside the
// private materialization. Codex capture plans widen from a configured
// sessions or archived_sessions directory to its parent so they can carry
// session_index.jsonl. Cross-root replay parents have their own flat root.
// Recover both using the provider's recognized flat and dated layouts while
// keeping the primary transcript's root first.
func materializedProviderRoots(
	manifest rawsync.CanonicalManifest,
	materialized *Materialization,
) []string {
	root := materialized.Root()
	if manifest.Manifest.Provider == parser.AgentCrush {
		var roots []string
		for _, entry := range manifest.Manifest.Entries {
			if path.Base(entry.Path) != parser.CrushDBName {
				continue
			}
			local, err := materialized.EntryPath(entry.Path)
			if err == nil {
				roots = append(roots, filepath.Dir(local))
			}
		}
		if len(roots) != 0 {
			return roots
		}
	}
	if manifest.Manifest.Provider != parser.AgentCodex {
		return []string{root}
	}
	sourcePrefix := string(parser.AgentCodex) + ":"
	sourceID := strings.TrimPrefix(manifest.Manifest.SourceKey, sourcePrefix)
	if sourceID == manifest.Manifest.SourceKey {
		sourceID = ""
	}
	var primaryRoot string
	seen := make(map[string]struct{}, 2)
	var roots []string
	for _, entry := range manifest.Manifest.Entries {
		local := filepath.Join(root, filepath.FromSlash(entry.Path))
		candidate := root
		_, id, valid := parser.CodexSessionPathInfo(candidate, local)
		// Configured replay-parent roots may be nested anywhere inside
		// the captured home. Find the first recognized flat or dated layout.
		for remaining := entry.Path; !valid; {
			top, rest, nested := strings.Cut(remaining, "/")
			if !nested {
				break
			}
			candidate = filepath.Join(candidate, top)
			remaining = rest
			_, id, valid = parser.CodexSessionPathInfo(candidate, local)
		}
		if !valid {
			continue
		}
		if _, exists := seen[candidate]; !exists {
			seen[candidate] = struct{}{}
			roots = append(roots, candidate)
		}
		if sourceID != "" && id == sourceID {
			primaryRoot = candidate
		}
	}
	if len(roots) == 0 {
		return []string{root}
	}
	if primaryRoot == "" || roots[0] == primaryRoot {
		return roots
	}
	for i := range roots {
		if roots[i] == primaryRoot {
			roots[0], roots[i] = roots[i], roots[0]
			break
		}
	}
	return roots
}

// materializedProviderMetadataDirs restores Codex's ordered home indexes.
// The provider merges indexes by captured mtime, with later homes winning ties.
func materializedProviderMetadataDirs(
	manifest rawsync.CanonicalManifest,
	materialized *Materialization,
	roots []string,
) map[string][]string {
	if manifest.Manifest.Provider != parser.AgentCodex {
		return nil
	}
	type aliasHome struct {
		index int
		dir   string
	}
	var aliases []aliasHome
	var homeDirs []string
	for _, entry := range manifest.Manifest.Entries {
		if path.Base(entry.Path) != parser.CodexSessionIndexFilename {
			continue
		}
		ordinal, ok := strings.CutPrefix(path.Dir(entry.Path), "alias-homes/")
		index, err := strconv.Atoi(ordinal)
		if !ok || err != nil || index <= 0 || strconv.Itoa(index) != ordinal {
			homeDirs = append(homeDirs, filepath.Join(materialized.Root(), filepath.FromSlash(path.Dir(entry.Path))))
			continue
		}
		aliases = append(aliases, aliasHome{
			index: index, dir: filepath.Join(materialized.Root(), filepath.FromSlash(path.Dir(entry.Path))),
		})
	}
	slices.SortFunc(aliases, func(a, b aliasHome) int { return cmp.Compare(a.index, b.index) })
	for _, entry := range manifest.Manifest.Entries {
		local := filepath.Join(materialized.Root(), filepath.FromSlash(entry.Path))
		for dir := filepath.Dir(local); dir != materialized.Root() && filepath.Dir(dir) != dir; dir = filepath.Dir(dir) {
			if filepath.Base(dir) == "sessions" || filepath.Base(dir) == "archived_sessions" {
				if _, _, ok := parser.CodexSessionPathInfo(dir, local); ok && !slices.Contains(roots, dir) {
					roots = append(slices.Clone(roots), dir)
				}
				break
			}
		}
	}
	metadata := make(map[string][]string, len(roots))
	for _, root := range roots {
		dirs := slices.Clone(homeDirs)
		if len(dirs) == 0 {
			dirs = append(dirs, materialized.Root())
		}
		for _, alias := range aliases {
			dirs = append(dirs, alias.dir)
		}
		metadata[root] = dirs
	}
	return metadata
}

func (p *ProviderParser) parseRawSnapshotSessions(
	ctx context.Context,
	provider parser.Provider,
	paths *stablePathMap,
	materialized *Materialization,
	sessions []parser.SourceRef,
) (ParsedManifest, error) {
	// Full content snapshots are not necessarily authoritative membership
	// lists: archive providers retain sessions deleted in the source app.
	aggregate := parser.ParseOutcome{
		ResultSetComplete: true,
		ForceReplace: provider.Capabilities().Source.ExplicitDeletionOnly !=
			parser.CapabilitySupported,
	}
	if len(sessions) == 0 {
		aggregate.SkipReason = parser.SkipNoSession
		return ParsedManifest{Outcome: aggregate}, nil
	}
	for _, session := range sessions {
		if err := ctx.Err(); err != nil {
			return ParsedManifest{}, err
		}
		fingerprint, err := provider.Fingerprint(ctx, session)
		if err != nil {
			return ParsedManifest{}, redactMaterializedError(
				"fingerprinting raw snapshot session", err, materialized.Root(),
			)
		}
		fingerprint.Key = paths.rewrite(fingerprint.Key)
		source := session
		source.Key = paths.rewrite(session.Key)
		source.DisplayPath = paths.rewrite(session.DisplayPath)
		source.FingerprintKey = paths.rewrite(session.FingerprintKey)
		if source.DisplayPath == "" {
			source.DisplayPath = source.Key
		}
		if source.FingerprintKey == "" {
			source.FingerprintKey = source.Key
		}
		if fingerprint.Key == "" {
			fingerprint.Key = source.FingerprintKey
		}
		outcome, err := provider.Parse(ctx, parser.ParseRequest{
			Source:             source,
			Fingerprint:        fingerprint,
			Machine:            p.machine,
			ForceParse:         true,
			StoredPathResolver: paths.resolve,
		})
		if err != nil {
			return ParsedManifest{}, redactMaterializedError(
				"parsing raw snapshot session", err, materialized.Root(),
			)
		}
		aggregate.Results = append(aggregate.Results, outcome.Results...)
		aggregate.ExcludedSessionIDs = append(aggregate.ExcludedSessionIDs, outcome.ExcludedSessionIDs...)
		aggregate.SourceErrors = append(aggregate.SourceErrors, outcome.SourceErrors...)
		aggregate.ResultSetComplete = aggregate.ResultSetComplete && outcome.ResultSetComplete
	}
	rewriteParseOutcome(&aggregate, paths, materialized.Root())
	return ParsedManifest{Outcome: aggregate, ReplaceSessionContent: true}, nil
}

// sameMaterializedEntryFile reports whether a validated provider plan entry
// and a materialized manifest entry resolve to the same existing regular
// file. Plan validation canonicalizes spelling through symlink resolution,
// so entries can carry equivalent spellings of one file (symlinked components,
// Windows short names, and case-insensitive paths).
func sameMaterializedEntryFile(planPath, materializedPath string) bool {
	planned, err := os.Stat(planPath)
	if err != nil || !planned.Mode().IsRegular() {
		return false
	}
	materialized, err := os.Stat(materializedPath)
	if err != nil || !materialized.Mode().IsRegular() {
		return false
	}
	if os.SameFile(planned, materialized) {
		return true
	}
	// Filesystems that cannot report stable file identities fall back to
	// comparing resolved spellings.
	resolvedPlan, planErr := filepath.EvalSymlinks(planPath)
	resolvedMaterialized, materializedErr := filepath.EvalSymlinks(materializedPath)
	return planErr == nil && materializedErr == nil &&
		filepath.Clean(resolvedPlan) == filepath.Clean(resolvedMaterialized)
}

func matchProviderSource(
	ctx context.Context,
	provider parser.Provider,
	sources []parser.SourceRef,
	manifest rawsync.CanonicalManifest,
	materialized *Materialization,
	localArchive bool,
) (parser.SourceRef, []parser.SourceRef, error) {
	// Reconstruct derived membership from the captured inputs before comparing plans.
	var derivedDir string
	if _, ok := provider.(parser.RawCaptureDeriver); ok {
		var err error
		derivedDir, err = os.MkdirTemp("", "rawderive-inputs-")
		if err != nil {
			return parser.SourceRef{}, nil, err
		}
		defer os.RemoveAll(derivedDir)
	}
	wantPaths := make([]string, 0, len(manifest.Manifest.Entries))
	// The manifest's primary entry is the relative entry its source key ends
	// with. Sibling lineage plans can share the same entries, so select the
	// source whose physical path matches that primary entry.
	sourceEntry := manifestPrimaryEntry(manifest)
	for _, entry := range manifest.Manifest.Entries {
		wantPaths = append(wantPaths, entry.Path)
	}
	slices.Sort(wantPaths)
	type match struct {
		source  parser.SourceRef
		members []parser.SourceRef
	}
	var matches, primaryMatches []match
	for _, source := range sources {
		if !localArchive && parser.IsPiRawCaptureAgent(manifest.Manifest.Provider) && source.Key == source.DisplayPath {
			primaryPath, err := materialized.EntryPath(sourceEntry)
			if err != nil || filepath.Clean(source.DisplayPath) != filepath.Clean(primaryPath) {
				continue
			}
		}
		var members []parser.SourceRef
		var plan parser.RawCapturePlan
		var supported bool
		var err error
		if localArchive {
			plan, members, err = PlanLocalCapture(ctx, provider, source, sources)
			supported = err == nil
		} else {
			plan, supported, err = parser.ResolveRawCapturePlan(ctx, provider, source)
		}
		if err != nil {
			return parser.SourceRef{}, nil, redactMaterializedError(
				"resolving provider raw-capture plan", err, materialized.Root(),
			)
		}
		if supported && derivedDir != "" {
			// Each candidate gets a fresh directory for its deterministic SQLite row.
			dir, err := os.MkdirTemp(derivedDir, "source-")
			if err != nil {
				return parser.SourceRef{}, nil, err
			}
			var derived []parser.RawCaptureEntry
			plan, derived, err = parser.ResolveDerivedRawCaptureEntries(ctx, provider, source, plan, dir)
			if err != nil {
				return parser.SourceRef{}, nil, err
			}
			for _, entry := range derived {
				for i := range plan.Entries {
					if plan.Entries[i].Path == entry.Path {
						plan.Entries[i].LocalPath, err = materialized.EntryPath(entry.Path)
						if err != nil {
							return parser.SourceRef{}, nil, err
						}
					}
				}
			}
		}
		if !supported || len(plan.Entries) != len(wantPaths) {
			continue
		}
		if !rawCaptureSourceIdentityMatches(
			source, plan.SourceKey,
			manifest.Manifest.SourceKey, sourceEntry,
		) {
			continue
		}
		gotPaths := make([]string, 0, len(plan.Entries))
		valid := true
		primaryEntry := ""
		for _, entry := range plan.Entries {
			wantLocal, err := materialized.EntryPath(entry.Path)
			if err != nil || !sameMaterializedEntryFile(entry.LocalPath, wantLocal) {
				valid = false
				break
			}
			if sameMaterializedEntryFile(entry.LocalPath, source.DisplayPath) {
				primaryEntry = entry.Path
			}
			gotPaths = append(gotPaths, entry.Path)
		}
		slices.Sort(gotPaths)
		if valid && slices.Equal(gotPaths, wantPaths) {
			matches = append(matches, match{source, members})
			if sourceEntry != "" && primaryEntry == sourceEntry {
				primaryMatches = append(primaryMatches, match{source, members})
			}
		}
	}
	if len(primaryMatches) == 1 {
		return primaryMatches[0].source, primaryMatches[0].members, nil
	}
	if len(primaryMatches) > 1 || len(matches) != 1 {
		return parser.SourceRef{}, nil, fmt.Errorf(
			"%w: manifest matched %d provider sources", rawsync.ErrInvalid, len(matches),
		)
	}
	return matches[0].source, matches[0].members, nil
}

// rawCaptureSourceIdentityMatches validates the provider-owned logical source
// identity independently of its physical capture entries. Logical keys must
// survive capture exactly. A source keyed by its display path instead uses the
// primary manifest-relative entry as its portable identity.
func rawCaptureSourceIdentityMatches(
	source parser.SourceRef,
	planKey string,
	manifestKey string,
	primaryEntry string,
) bool {
	if source.Key != source.DisplayPath {
		return planKey == manifestKey
	}
	return primaryEntry != "" &&
		sourceKeyEndsWithEntry(planKey, primaryEntry) &&
		sourceKeyEndsWithEntry(manifestKey, primaryEntry)
}

type stablePathMap struct {
	root    string
	forward map[string]string
	reverse map[string]string
	// piFamily marks Pi-family providers, whose stored parent paths are
	// literal ('#' is part of the filename, never a virtual-source suffix)
	// and get a case/separator-normalized Windows lookup index.
	piFamily       bool
	windowsSource  bool
	windowsReverse map[string]string
	windowsLocal   map[string]string
	prefix         string
}

func newStablePathMap(
	manifest rawsync.CanonicalManifest,
	materialized *Materialization,
) *stablePathMap {
	piFamily := parser.IsPiRawCaptureAgent(manifest.Manifest.Provider)
	paths := &stablePathMap{
		root:          filepath.Clean(materialized.Root()),
		forward:       make(map[string]string, len(manifest.Manifest.Entries)),
		reverse:       make(map[string]string, len(manifest.Manifest.Entries)),
		piFamily:      piFamily,
		windowsSource: piFamily && isWindowsClientPath(manifest.Manifest.SourceKey),
		prefix:        "raw-manifest:" + manifest.ManifestID + ":",
	}
	sourceEntry := manifestPrimaryEntry(manifest)
	clientRoot, separator := clientSourceRoot(manifest.Manifest.SourceKey, sourceEntry)
	for _, entry := range manifest.Manifest.Entries {
		local, err := materialized.EntryPath(entry.Path)
		if err != nil {
			continue
		}
		stable := paths.prefix + entry.Path
		if manifest.Manifest.Provider == parser.AgentHermes && clientRoot != "" {
			// Cron grouping belongs to the client home, never a generation's
			// temporary materialization path or manifest ID.
			stable = joinClientSourcePath(clientRoot, separator, entry.Path)
		} else if entry.Path == sourceEntry {
			stable = manifest.Manifest.SourceKey
		}
		paths.bind(local, stable)
		if manifest.Manifest.Provider == parser.AgentHermes {
			// Hermes canonicalizes its physical homes during discovery.
			// Bind that spelling too when the temp directory has an alias.
			if canonical, err := filepath.EvalSymlinks(local); err == nil {
				paths.bind(canonical, stable)
			}
		}
	}
	paths.bindClientAliases(manifest, sourceEntry, materialized)
	paths.indexWindowsPaths()
	return paths
}

func manifestPrimaryEntry(manifest rawsync.CanonicalManifest) string {
	// File-only Hermes archives keep their absent database as a virtual
	// primary anchor so DB appearance/removal cannot change source identity.
	if manifest.Manifest.Provider == parser.AgentHermes && sourceKeyEndsWithEntry(manifest.Manifest.SourceKey, "state.db") {
		return "state.db"
	}
	primary := ""
	for _, entry := range manifest.Manifest.Entries {
		if sourceKeyEndsWithEntry(manifest.Manifest.SourceKey, entry.Path) &&
			len(entry.Path) > len(primary) {
			primary = entry.Path
		}
	}
	return primary
}

func (m *stablePathMap) bindSource(source parser.SourceRef, stable string) {
	m.bind(source.DisplayPath, stable)
	m.bind(source.FingerprintKey, stable)
	m.indexWindowsPaths()
}

// bindClientAliases registers safe lexical aliases so an absolute client
// path embedded in a transcript (the spelling the capturing host wrote, not
// any server-side location) resolves back to the materialized copy of the
// same validated manifest entry. The derivation is purely lexical: the
// manifest source key minus the primary relative entry yields the captured
// client root, and each entry rejoins that root with the client's separator
// style, including Windows-style keys parsed on a different host OS. Aliases
// are lookup keys only; they never rewrite worker-local paths and resolve
// solely to entries the materialization already validated.
func (m *stablePathMap) bindClientAliases(
	manifest rawsync.CanonicalManifest,
	sourceEntry string,
	materialized *Materialization,
) {
	if sourceEntry == "" {
		return
	}
	root, separator := clientSourceRoot(manifest.Manifest.SourceKey, sourceEntry)
	if root == "" {
		return
	}
	for _, entry := range manifest.Manifest.Entries {
		local, err := materialized.EntryPath(entry.Path)
		if err != nil {
			continue
		}
		stable := m.prefix + entry.Path
		if entry.Path == sourceEntry {
			stable = manifest.Manifest.SourceKey
		}
		for _, alias := range []string{
			joinClientSourcePath(root, separator, entry.Path),
			joinClientSourcePath(root, "/", entry.Path),
		} {
			if alias == stable {
				continue
			}
			if _, exists := m.reverse[alias]; !exists {
				m.reverse[alias] = local
			}
		}
	}
}

// clientSourceRoot removes the primary relative entry from the manifest
// source key and returns the remaining client root together with the
// separator style the capturing host used. The root is empty when no safe
// lexical derivation exists.
func clientSourceRoot(sourceKey, sourceEntry string) (string, string) {
	normalized := strings.ReplaceAll(sourceKey, "\\", "/")
	if normalized == sourceEntry {
		// A relative source key carries no client root to strip.
		return "", ""
	}
	suffix := "/" + sourceEntry
	if !strings.HasSuffix(normalized, suffix) {
		return "", ""
	}
	root := strings.TrimRight(sourceKey[:len(sourceKey)-len(suffix)], "/\\")
	if root == "" {
		if strings.HasPrefix(sourceKey, "/") {
			return "/", "/"
		}
		return "", ""
	}
	separator := "/"
	if strings.Contains(sourceKey, "\\") && !strings.HasPrefix(sourceKey, "/") {
		separator = "\\"
	}
	return root, separator
}

func joinClientSourcePath(root, separator, entryPath string) string {
	clientPath := strings.ReplaceAll(entryPath, "/", separator)
	if strings.HasSuffix(root, separator) {
		return root + clientPath
	}
	return root + separator + clientPath
}

func (m *stablePathMap) bind(local, stable string) {
	if local == "" || stable == "" {
		return
	}
	local = filepath.Clean(local)
	if previous, ok := m.forward[local]; ok {
		delete(m.reverse, previous)
	}
	m.forward[local] = stable
	m.reverse[stable] = local
}

func (m *stablePathMap) rewrite(path string) string {
	if path == "" {
		return ""
	}
	if stable, ok := m.forward[filepath.Clean(path)]; ok {
		return stable
	}
	if base, suffix, ok := parser.ParseVirtualSourcePath(path); ok {
		if stable, exists := m.forward[filepath.Clean(base)]; exists {
			return parser.VirtualSourcePath(stable, suffix)
		}
	}
	clean := filepath.Clean(path)
	relative, err := filepath.Rel(m.root, clean)
	if err == nil && relative != "." && relative != ".." &&
		!strings.HasPrefix(relative, ".."+string(filepath.Separator)) && !filepath.IsAbs(relative) {
		return m.prefix + filepath.ToSlash(relative)
	}
	return path
}

func (m *stablePathMap) resolve(stable string) (string, bool) {
	local, ok := m.reverse[stable]
	if ok {
		return local, true
	}
	if !m.piFamily {
		if base, _, hasSuffix := parser.ParseVirtualSourcePath(stable); hasSuffix {
			local, ok = m.reverse[base]
			if ok {
				return local, true
			}
		}
	}
	if m.windowsReverse != nil {
		if key, isWin := windowsLookupKey(stable); isWin {
			if local, ok := m.windowsReverse[key]; ok {
				return local, true
			}
		}
	}
	if m.windowsLocal != nil {
		if key, ok := materializedRelativeKey(m.root, stable); ok {
			local, found := m.windowsLocal[key]
			return local, found
		}
	}
	return "", false
}

func (m *stablePathMap) indexWindowsPaths() {
	if !m.windowsSource {
		return
	}
	m.windowsReverse = make(map[string]string)
	ambiguous := make(map[string]struct{})
	for stable, local := range m.reverse {
		key, isWin := windowsLookupKey(stable)
		if !isWin {
			continue
		}
		if _, dup := ambiguous[key]; dup {
			continue
		}
		if prev, exists := m.windowsReverse[key]; exists && prev != local {
			delete(m.windowsReverse, key)
			ambiguous[key] = struct{}{}
			continue
		}
		m.windowsReverse[key] = local
	}
	m.windowsLocal = make(map[string]string, len(m.forward))
	ambiguousLocal := make(map[string]struct{})
	for local := range m.forward {
		key, ok := materializedRelativeKey(m.root, local)
		if !ok {
			continue
		}
		if _, dup := ambiguousLocal[key]; dup {
			continue
		}
		if prev, exists := m.windowsLocal[key]; exists && prev != local {
			delete(m.windowsLocal, key)
			ambiguousLocal[key] = struct{}{}
			continue
		}
		m.windowsLocal[key] = local
	}
}

func materializedRelativeKey(root, candidate string) (string, bool) {
	if root == "" || candidate == "" {
		return "", false
	}
	rel, err := filepath.Rel(root, filepath.Clean(candidate))
	if err != nil || rel == "." || rel == ".." ||
		strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", false
	}
	return rawpath.PlatformKey(filepath.ToSlash(rel)), true
}

func isWindowsClientPath(value string) bool {
	if strings.HasPrefix(value, `\\`) {
		return true
	}
	return len(value) >= 3 &&
		((value[0] >= 'A' && value[0] <= 'Z') || (value[0] >= 'a' && value[0] <= 'z')) &&
		value[1] == ':' && (value[2] == '\\' || value[2] == '/')
}

func windowsLookupKey(value string) (string, bool) {
	normalized := strings.ReplaceAll(value, `\`, "/")
	isDrive := len(normalized) >= 3 &&
		((normalized[0] >= 'A' && normalized[0] <= 'Z') || (normalized[0] >= 'a' && normalized[0] <= 'z')) &&
		normalized[1] == ':' && normalized[2] == '/'
	isUNC := len(normalized) > 2 && strings.HasPrefix(normalized, "//") && normalized[2] != '/'
	if !isUNC && !isDrive {
		return "", false
	}
	cleaned := path.Clean(normalized)
	if isUNC && !strings.HasPrefix(cleaned, "//") {
		cleaned = "/" + cleaned
	}
	return strings.ToLower(cleaned), true
}

// SourceKeyEndsWithEntry checks the lexical source-key binding at a path boundary.
func SourceKeyEndsWithEntry(sourceKey, entry string) bool {
	key := strings.ReplaceAll(sourceKey, "\\", "/")
	return key == entry || strings.HasSuffix(key, "/"+entry)
}

func sourceKeyEndsWithEntry(sourceKey, entry string) bool {
	return SourceKeyEndsWithEntry(sourceKey, entry)
}

func rewriteParseOutcome(outcome *parser.ParseOutcome, paths *stablePathMap, root string) {
	for index := range outcome.Results {
		file := &outcome.Results[index].Result.Session.File
		file.Path = paths.rewrite(file.Path)
		// The materialization is worker-local: inode and device identities
		// cannot be reconstructed from the manifest, so strip values that
		// would otherwise differ on every reparse.
		file.Inode = 0
		file.Device = 0
		if strings.Contains(file.Path, root) {
			file.Path = paths.prefix + "source"
		}
	}
	for index := range outcome.SourceErrors {
		sourceErr := &outcome.SourceErrors[index]
		sourceErr.SourceKey = paths.rewrite(sourceErr.SourceKey)
		sourceErr.DisplayPath = paths.rewrite(sourceErr.DisplayPath)
		if sourceErr.Err != nil {
			sourceErr.Err = redactedProviderError{
				message: strings.ReplaceAll(sourceErr.Err.Error(), root, "<materialized>"),
				cause:   sourceErr.Err,
			}
		}
	}
}

func redactMaterializedError(operation string, err error, root string) error {
	return redactedProviderError{
		operation: operation,
		message:   strings.ReplaceAll(err.Error(), root, "<materialized>"),
		cause:     err,
	}
}

type redactedProviderError struct {
	operation string
	message   string
	cause     error
}

func (e redactedProviderError) Error() string {
	if e.operation == "" {
		return e.message
	}
	return e.operation + ": " + e.message
}

func (e redactedProviderError) Unwrap() error {
	return e.cause
}
