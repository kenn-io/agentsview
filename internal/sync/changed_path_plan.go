package sync

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
	"go.kenn.io/agentsview/internal/sync/sourcefile"
)

// ChangedPathPlan is the bounded import projection for a set of physical
// mirror paths. Attribution remains private because paths are debug-only data.
type ChangedPathPlan struct {
	Files             []parser.DiscoveredFile
	FallbackProviders []parser.AgentType
	attribution       map[string]changedPathAttribution
}

type changedPathAttribution struct {
	files               []parser.DiscoveredFile
	fallbackProviders   []parser.AgentType
	failedSummaryStores []string
	resolvedRemoval     bool
}

// RecognizesPath reports whether the path mapped to a session source or
// required provider discovery. A removed transcript can still have archived
// sessions even when no copy remains to import.
func (plan *ChangedPathPlan) RecognizesPath(path string) bool {
	a := plan.attribution[filepath.Clean(path)]
	return a.resolvedRemoval || len(a.files) != 0 || len(a.fallbackProviders) != 0
}

// ChangedPathPruneScope is the cache-invalidation projection of a plan.
type ChangedPathPruneScope struct {
	Files             []parser.DiscoveredFile
	FallbackProviders []parser.AgentType
}

// PlanChangedPathsContext classifies physical mirror paths without widening a
// provider-local uncertainty into an all-provider import.
func (e *Engine) PlanChangedPathsContext(
	ctx context.Context,
	physicalPaths []string,
) (ChangedPathPlan, error) {
	plan := ChangedPathPlan{attribution: make(map[string]changedPathAttribution, len(physicalPaths))}
	for _, rawPath := range physicalPaths {
		path, err := normalizeChangedPhysicalPath(rawPath)
		if err != nil {
			return ChangedPathPlan{}, err
		}
		if _, exists := plan.attribution[path]; exists {
			continue
		}
		attribution, err := e.planOneChangedPath(ctx, path)
		if err != nil {
			return ChangedPathPlan{}, err
		}
		plan.attribution[path] = attribution
	}
	if err := e.resolveClaudeDuplicateAttribution(ctx, &plan); err != nil {
		return ChangedPathPlan{}, err
	}
	plan.rebuildAggregates()
	return plan, nil
}

func normalizeChangedPhysicalPath(path string) (string, error) {
	if path == "" || strings.IndexByte(path, 0) >= 0 || !filepath.IsAbs(path) {
		return "", errors.New("changed path is not a trusted absolute physical path")
	}
	return filepath.Clean(path), nil
}

func (e *Engine) planOneChangedPath(
	ctx context.Context,
	path string,
) (changedPathAttribution, error) {
	var attribution changedPathAttribution
	agents := e.sortedAuthoritativeProviderAgents()
	for _, agent := range agents {
		roots := e.writer.Sources().AgentDirs[agent]
		if len(roots) == 0 {
			continue
		}
		factory := e.writer.Sources().ProviderFactories[agent]
		if factory == nil {
			continue
		}
		if factory.Definition().Type != agent {
			return changedPathAttribution{}, fmt.Errorf(
				"changed-path provider ownership mismatch for %s", agent,
			)
		}
		provider := factory.NewProvider(parser.ProviderConfig{
			Roots: roots, Machine: e.writer.Machine,
			SourceMachines: e.writer.Sources().SourceMachines[agent], PathRewriter: e.writer.PathRewriter,
		})
		watchRoots, err := e.providerChangedPathWatchRoots(ctx, agent, provider, roots)
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return changedPathAttribution{}, err
			}
			if changedPathWithinAnyRoot(path, roots) {
				attribution.addFallback(agent)
			}
			continue
		}
		if !changedPathWithinAnyRoot(path, roots) &&
			!changedPathWithinAnyRoot(path, watchRoots) {
			continue
		}
		if agent == parser.AgentCodex &&
			filepath.Base(path) == parser.CodexSessionIndexFilename {
			// The index is global to every Codex rollout. Reuse the DB-aware
			// classifier so title-only changes select only changed sessions and
			// preserve the live/archive copy already tracked by the archive.
			attribution.files = append(
				attribution.files, e.classifyCodexIndexPath(ctx, path)...,
			)
			continue
		}
		if isAntigravitySummariesEventPath(agent, path) {
			// Titles reconcile after the plan runs, while workspace or parent
			// changes in conversation_summaries.db select only the sessions
			// whose stored summary fingerprint digest no longer matches.
			files, summaryReadErr, fallbackErr, summaryErr := e.classifyAntigravitySummariesPath(
				ctx, agent, provider, roots, path,
			)
			if summaryErr != nil {
				return changedPathAttribution{}, summaryErr
			}
			attribution.files = append(attribution.files, files...)
			if summaryReadErr != nil {
				store := strings.TrimSuffix(filepath.Clean(path), "-wal")
				attribution.failedSummaryStores = watchAppendUniqueString(
					attribution.failedSummaryStores, store,
				)
			}
			if fallbackErr != nil {
				attribution.addFallback(agent)
			}
			continue
		}
		if isAntigravityTitleOnlyAnnotationEventPath(agent, roots, path) {
			continue
		}
		matchingWatchRoots := matchingChangedPathRoots(path, watchRoots)
		if len(matchingWatchRoots) == 0 {
			matchingWatchRoots = matchingChangedPathRoots(path, roots)
		}
		if len(matchingWatchRoots) == 0 {
			return changedPathAttribution{}, fmt.Errorf(
				"cannot determine %s provider ownership for changed path", agent,
			)
		}
		providerUnproven := false
		for _, watchRoot := range matchingWatchRoots {
			request := parser.ChangedPathRequest{
				Path: path, EventKind: providerChangedPathEventKind(path), WatchRoot: watchRoot,
				AllowWatermarkOnlySources: true,
			}
			relevance, relevanceErr := parser.ResolveChangedPathRelevance(ctx, provider, request)
			if errors.Is(relevanceErr, context.Canceled) ||
				errors.Is(relevanceErr, context.DeadlineExceeded) {
				return changedPathAttribution{}, relevanceErr
			}
			if relevanceErr != nil {
				providerUnproven = true
				continue
			}
			if relevance == parser.ChangedPathNonData {
				continue
			}
			// Relevance classification is an optional prefilter. An
			// unclassified path may still map exactly through the provider's
			// changed-path source classifier.
			ok, hintErr := e.addPhysicalStoredSourceHints(ctx, provider, &request)
			if errors.Is(hintErr, context.Canceled) ||
				errors.Is(hintErr, context.DeadlineExceeded) {
				return changedPathAttribution{}, hintErr
			}
			if hintErr != nil || !ok {
				providerUnproven = true
				continue
			}
			sources, sourceErr := provider.SourcesForChangedPath(ctx, request)
			if errors.Is(sourceErr, context.Canceled) ||
				errors.Is(sourceErr, context.DeadlineExceeded) {
				return changedPathAttribution{}, sourceErr
			}
			if sourceErr != nil {
				providerUnproven = true
				continue
			}
			if len(sources) == 0 {
				providerUnproven = true
				continue
			}
			if agent == parser.AgentOmnigent {
				sources, sourceErr = e.expandOmnigentInheritedMetadataSources(
					ctx, provider, sources,
				)
				if errors.Is(sourceErr, context.Canceled) ||
					errors.Is(sourceErr, context.DeadlineExceeded) {
					return changedPathAttribution{}, sourceErr
				}
				if sourceErr != nil {
					providerUnproven = true
					continue
				}
			}
			exactSources := 0
			for _, source := range sources {
				if file, ok := e.changedPathDiscoveredFile(provider, source); ok {
					// A removal can name a transcript that moved between listing
					// and download. Resolve just that session before widening the
					// plan. A surviving companion owner remains exact work.
					if relevance == parser.ChangedPathUnclassified && request.EventKind == "remove" &&
						(filepath.Clean(file.Path) == request.Path ||
							(agent == parser.AgentAntigravity || agent == parser.AgentAntigravityCLI) &&
								providerChangedPathEventKind(file.Path) == "remove") {
						replacement, resolved, err := e.removedTranscript(ctx, provider, source)
						if err != nil {
							return changedPathAttribution{}, err
						}
						if resolved {
							attribution.resolvedRemoval = true
							exactSources++
							if replacement.Path != "" {
								attribution.files = append(attribution.files, replacement)
							}
						}
						continue
					}
					attribution.files = append(attribution.files, file)
					exactSources++
				}
			}
			if exactSources == 0 {
				providerUnproven = true
			}
		}
		if providerUnproven {
			// Unclassified is uncertainty, not proof that the path is metadata.
			attribution.addFallback(agent)
		}
	}
	attribution.files = DedupeDiscoveredFiles(attribution.files)
	attribution.normalize()
	return attribution, nil
}

// removedTranscript uses the file's primary session ID to locate a surviving
// copy. With no copy left, the archive keeps all sessions from that path,
// including forks. An unknown path still needs provider discovery.
func (e *Engine) removedTranscript(ctx context.Context, provider parser.Provider, source parser.SourceRef) (parser.DiscoveredFile, bool, error) {
	def := provider.Definition()
	path := sourcefile.ProviderDiscoveredPath(source)
	var id string
	switch def.Type {
	case parser.AgentCodex:
		id = parser.CodexSessionUUIDFromPath(path)
		if source.Key != parser.CodexSourceKey(def.Type, id) {
			return parser.DiscoveredFile{}, false, nil
		}
	case parser.AgentClaude:
		id = sourcefile.ClaudeSessionIDFromPath(path)
	case parser.AgentAntigravityCLI:
		id = source.Key
	case parser.AgentAntigravity:
		if filepath.Ext(path) == ".db" {
			id = strings.TrimSuffix(filepath.Base(path), ".db")
		}
	default:
		return parser.DiscoveredFile{}, false, nil
	}
	if !parser.IsValidSessionID(id) {
		return parser.DiscoveredFile{}, false, nil
	}
	fullID := sessionwrite.ApplyIDPrefixToID(e.writer.IDPrefix, def.IDPrefix+id)
	stored := e.writer.DB.GetSessionFilePath(ctx, fullID)
	if stored != "" && e.writer.PathRewriter != nil {
		if e.files.StoredPathResolver != nil {
			stored, _ = e.files.StoredPathResolver(stored)
		} else {
			stored = ""
		}
	}
	if stored != "" && (stored == path || !parser.IsRegularFile(stored)) {
		stored = ""
	}
	candidate, found, err := provider.FindSource(ctx, parser.FindSourceRequest{
		StoredFilePath: stored, RawSessionID: id, RequireFreshSource: true, PreferStoredSource: true,
	})
	if err != nil {
		return parser.DiscoveredFile{}, false, err
	}
	if !found {
		return parser.DiscoveredFile{}, true, nil
	}
	file, ok := e.changedPathDiscoveredFile(provider, candidate)
	return file, ok, nil
}

func (e *Engine) resolveClaudeDuplicateAttribution(
	ctx context.Context,
	plan *ChangedPathPlan,
) error {
	var files []parser.DiscoveredFile
	for _, attribution := range plan.attribution {
		files = append(files, attribution.files...)
	}
	expanded, err := e.expandAffectedClaudeDuplicateCandidates(ctx, files)
	if err != nil {
		return err
	}
	expanded = DedupeDiscoveredFiles(expanded)
	preferredFiles := e.dedupeClaudeDiscoveredFiles(ctx, expanded)
	preferredBySession := make(map[string]parser.DiscoveredFile)
	for _, file := range preferredFiles {
		if !sourcefile.IsClaudeFormatTranscriptFile(file) {
			continue
		}
		sessionID := sourcefile.ClaudeSessionIDFromPath(file.Path)
		if sessionID == "" {
			continue
		}
		preferredBySession[claudeDiscoveredFileKey(file, sessionID)] = file
	}
	if len(preferredBySession) == 0 {
		return nil
	}
	for path, attribution := range plan.attribution {
		for i, file := range attribution.files {
			if !sourcefile.IsClaudeFormatTranscriptFile(file) {
				continue
			}
			sessionID := sourcefile.ClaudeSessionIDFromPath(file.Path)
			key := claudeDiscoveredFileKey(file, sessionID)
			preferred, ok := preferredBySession[key]
			if ok {
				attribution.files[i] = preferred
			}
		}
		attribution.files = DedupeDiscoveredFiles(attribution.files)
		attribution.normalize()
		plan.attribution[path] = attribution
	}
	return nil
}

// expandAffectedClaudeDuplicateCandidates resolves the archive's stored source
// for each exact Claude-compatible session in the plan. The changed source and stored
// source are sufficient for DB-aware preference without invoking corpus-wide
// project or nested-subagent discovery.
func (e *Engine) expandAffectedClaudeDuplicateCandidates(
	ctx context.Context,
	files []parser.DiscoveredFile,
) ([]parser.DiscoveredFile, error) {
	providers := make(map[parser.AgentType]parser.Provider)
	for _, agent := range []parser.AgentType{parser.AgentClaude, parser.AgentIcodemate} {
		factory := e.writer.Sources().ProviderFactories[agent]
		roots := e.writer.Sources().AgentDirs[agent]
		if factory == nil || len(roots) == 0 {
			continue
		}
		providers[agent] = factory.NewProvider(parser.ProviderConfig{
			Roots: roots, Machine: e.writer.Machine,
			SourceMachines: e.writer.Sources().SourceMachines[agent],
			PathRewriter:   e.writer.PathRewriter,
		})
	}
	if len(providers) == 0 {
		return files, nil
	}
	out := append([]parser.DiscoveredFile(nil), files...)
	seenSources := make(map[string]struct{}, len(files))
	seenSessions := make(map[string]struct{})
	for _, file := range files {
		seenSources[changedPathSourceKey(file)] = struct{}{}
	}
	for _, file := range files {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !sourcefile.IsClaudeFormatTranscriptFile(file) {
			continue
		}
		provider := providers[file.Agent]
		if provider == nil {
			continue
		}
		sessionID := sourcefile.ClaudeSessionIDFromPath(file.Path)
		if sessionID == "" {
			continue
		}
		idPrefix := e.writer.IDPrefix
		if sessionwrite.IsS3SourcePath(file.Path) {
			idPrefix = sourcefile.S3SessionIDPrefix(file.Machine)
		}
		fullID := sessionwrite.ApplyIDPrefixToID(
			idPrefix, sourcefile.ClaudeFormatArchiveSessionID(file.Agent, sessionID),
		)
		sessionKey := discoveredFileIDPrefix(file) + "\x00" + fullID
		if _, seen := seenSessions[sessionKey]; seen {
			continue
		}
		seenSessions[sessionKey] = struct{}{}

		storedPath := e.writer.DB.GetSessionFilePath(ctx, fullID)
		if storedPath == "" {
			continue
		}
		physicalStoredPath := storedPath
		if e.writer.PathRewriter != nil {
			if e.files.StoredPathResolver == nil {
				continue
			}
			var resolved bool
			physicalStoredPath, resolved = e.files.StoredPathResolver(storedPath)
			if !resolved {
				continue
			}
		}
		if physicalStoredPath == "" {
			continue
		}
		request := parser.FindSourceRequest{
			StoredFilePath:     physicalStoredPath,
			RequireFreshSource: true, PreferStoredSource: true,
		}
		source, found, findErr := provider.FindSource(ctx, request)
		if errors.Is(findErr, context.Canceled) ||
			errors.Is(findErr, context.DeadlineExceeded) {
			return nil, findErr
		}
		if findErr != nil || !found {
			continue
		}
		candidate, ok := e.changedPathDiscoveredFile(provider, source)
		if !ok {
			continue
		}
		key := changedPathSourceKey(candidate)
		if _, seen := seenSources[key]; seen {
			continue
		}
		seenSources[key] = struct{}{}
		out = append(out, candidate)
	}
	return out, nil
}

func (e *Engine) sortedAuthoritativeProviderAgents() []parser.AgentType {
	agents := make([]parser.AgentType, 0, len(e.writer.Sources().ProviderFactories))
	for agent := range e.writer.Sources().ProviderFactories {
		if e.files.ProviderMigrationModes[agent] == parser.ProviderMigrationProviderAuthoritative {
			agents = append(agents, agent)
		}
	}
	slices.SortFunc(agents, func(a, b parser.AgentType) int {
		return strings.Compare(string(a), string(b))
	})
	return agents
}

func matchingChangedPathRoots(path string, roots []string) []string {
	matching := make([]string, 0, len(roots))
	for _, root := range roots {
		if changedPathWithinRoot(path, root) {
			matching = append(matching, root)
		}
	}
	return matching
}

func (e *Engine) addPhysicalStoredSourceHints(
	ctx context.Context,
	provider parser.Provider,
	request *parser.ChangedPathRequest,
) (bool, error) {
	if provider.Capabilities().Source.StoredSourceHints != parser.CapabilitySupported {
		return true, nil
	}
	resolver, ok := provider.(parser.StoredSourceHintScopeProvider)
	if !ok {
		return false, nil
	}
	scopes := sourcefile.StoredSourceDBHintScopes(resolver.StoredSourceHintScopes(*request))
	if len(scopes) == 0 {
		return true, nil
	}
	if e.writer.PathRewriter != nil {
		for i := range scopes {
			scopes[i].Path = e.writer.PathRewriter(scopes[i].Path)
		}
	}
	stored, err := e.writer.DB.ListStoredSourcePathHintsContext(
		ctx, string(provider.Definition().Type), scopes,
	)
	if err != nil {
		return false, err
	}
	physical := make([]string, 0, len(stored))
	for _, storedPath := range stored {
		if e.files.StoredPathResolver == nil {
			return false, nil
		}
		path, translated := e.files.StoredPathResolver(storedPath)
		if !translated {
			return false, nil
		}
		normalized, normalizeErr := normalizeChangedPhysicalPath(path)
		if normalizeErr != nil {
			return false, normalizeErr
		}
		physical = append(physical, normalized)
	}
	request.StoredSourcePaths = physical
	return true, nil
}

func (e *Engine) changedPathDiscoveredFile(
	provider parser.Provider,
	source parser.SourceRef,
) (parser.DiscoveredFile, bool) {
	path := sourcefile.ProviderDiscoveredPath(source)
	if path == "" {
		return parser.DiscoveredFile{}, false
	}
	agent := source.Provider
	if agent == "" {
		agent = provider.Definition().Type
	}
	sourceCopy := source
	file := parser.DiscoveredFile{
		Path: path, Project: source.ProjectHint, Agent: agent,
		ProviderSource: &sourceCopy, ProviderProcess: true,
	}
	if !sessionwrite.IsS3SourcePath(path) {
		file.Machine = e.files.MachineForProviderSource(agent, source, path)
	}
	return file, true
}

func (a *changedPathAttribution) addFallback(agent parser.AgentType) {
	if !slices.Contains(a.fallbackProviders, agent) {
		a.fallbackProviders = append(a.fallbackProviders, agent)
	}
}

func (a *changedPathAttribution) normalize() {
	a.files = sortAndDedupeChangedPathFiles(a.files)
	slices.SortFunc(a.fallbackProviders, func(x, y parser.AgentType) int {
		return strings.Compare(string(x), string(y))
	})
}

func (plan *ChangedPathPlan) rebuildAggregates() {
	var files []parser.DiscoveredFile
	var providers []parser.AgentType
	for _, attribution := range plan.attribution {
		files = append(files, attribution.files...)
		providers = append(providers, attribution.fallbackProviders...)
	}
	plan.Files = DedupeDiscoveredFiles(sortAndDedupeChangedPathFiles(files))
	slices.SortFunc(providers, func(a, b parser.AgentType) int {
		return strings.Compare(string(a), string(b))
	})
	plan.FallbackProviders = slices.Compact(providers)
}

func (plan *ChangedPathPlan) failedSummaryStores() []string {
	var stores []string
	for _, attribution := range plan.attribution {
		stores = append(stores, attribution.failedSummaryStores...)
	}
	if len(stores) == 0 {
		return nil
	}
	slices.Sort(stores)
	return slices.Compact(stores)
}

func sortAndDedupeChangedPathFiles(files []parser.DiscoveredFile) []parser.DiscoveredFile {
	merged := make(map[string]parser.DiscoveredFile, len(files))
	keys := make([]string, 0, len(files))
	for _, file := range files {
		key := changedPathSourceKey(file)
		if current, ok := merged[key]; ok {
			merged[key] = mergeChangedPathDiscoveredFile(current, file)
			continue
		}
		merged[key] = file
		keys = append(keys, key)
	}
	slices.Sort(keys)
	out := make([]parser.DiscoveredFile, 0, len(keys))
	for _, key := range keys {
		out = append(out, merged[key])
	}
	return out
}

func changedPathSourceKey(file parser.DiscoveredFile) string {
	return string(file.Agent) + "\x00" + file.Path
}

// PruneScope projects only armed input attribution into invalidation work.
func (plan *ChangedPathPlan) PruneScope(
	armedPhysicalPaths map[string]struct{},
) ChangedPathPruneScope {
	armedPhysicalPaths = normalizeChangedPathSet(armedPhysicalPaths)
	var files []parser.DiscoveredFile
	var providers []parser.AgentType
	for path, attribution := range plan.attribution {
		if _, armed := armedPhysicalPaths[filepath.Clean(path)]; !armed {
			continue
		}
		files = append(files, attribution.files...)
		providers = append(providers, attribution.fallbackProviders...)
	}
	files = sortAndDedupeChangedPathFiles(files)
	slices.SortFunc(providers, func(a, b parser.AgentType) int {
		return strings.Compare(string(a), string(b))
	})
	return ChangedPathPruneScope{Files: files, FallbackProviders: slices.Compact(providers)}
}

// CountCachedSuppressedInputs maps cached source results back to distinct
// disarmed pending inputs without exposing their paths.
func (plan *ChangedPathPlan) CountCachedSuppressedInputs(
	armedPhysicalPaths map[string]struct{},
	cachedSourceKeys map[string]struct{},
	cachedFallbackProviders map[parser.AgentType]int,
) int {
	armedPhysicalPaths = normalizeChangedPathSet(armedPhysicalPaths)
	count := 0
	paths := make([]string, 0, len(plan.attribution))
	for path := range plan.attribution {
		paths = append(paths, path)
	}
	slices.Sort(paths)
	for _, path := range paths {
		if _, armed := armedPhysicalPaths[path]; armed {
			continue
		}
		attribution := plan.attribution[path]
		suppressed := false
		for _, file := range attribution.files {
			if _, ok := cachedSourceKeys[changedPathSourceKey(file)]; ok {
				suppressed = true
				break
			}
		}
		if !suppressed {
			for _, agent := range attribution.fallbackProviders {
				if cachedFallbackProviders[agent] > 0 {
					suppressed = true
					break
				}
			}
		}
		if suppressed {
			count++
		}
	}
	return count
}

func normalizeChangedPathSet(paths map[string]struct{}) map[string]struct{} {
	normalized := make(map[string]struct{}, len(paths))
	for path := range paths {
		if clean, err := normalizeChangedPhysicalPath(path); err == nil {
			normalized[clean] = struct{}{}
		}
	}
	return normalized
}

type changedPathFallbackDiscovery struct {
	files      []parser.DiscoveredFile
	counts     map[parser.AgentType]int
	incomplete []error
}

func (discovery changedPathFallbackDiscovery) applyFailures(stats *SyncStats) {
	stats.providerFailures += len(discovery.incomplete)
	for _, err := range discovery.incomplete {
		stats.RecordFailed()
		stats.Warnings = append(stats.Warnings, err.Error())
	}
}

func (e *Engine) discoverChangedPathFallbackProviders(
	ctx context.Context,
	agents []parser.AgentType,
) (changedPathFallbackDiscovery, error) {
	selected := append([]parser.AgentType(nil), agents...)
	slices.SortFunc(selected, func(a, b parser.AgentType) int {
		return strings.Compare(string(a), string(b))
	})
	selected = slices.Compact(selected)
	discovery := changedPathFallbackDiscovery{counts: make(map[parser.AgentType]int, len(selected))}
	for _, agent := range selected {
		if e.files.ProviderMigrationModes[agent] != parser.ProviderMigrationProviderAuthoritative {
			return changedPathFallbackDiscovery{}, fmt.Errorf("fallback provider %s is not authoritative", agent)
		}
		factory := e.writer.Sources().ProviderFactories[agent]
		roots := e.writer.Sources().AgentDirs[agent]
		if factory == nil || len(roots) == 0 {
			return changedPathFallbackDiscovery{}, fmt.Errorf("fallback provider %s is not configured", agent)
		}
		provider := factory.NewProvider(parser.ProviderConfig{
			Roots: roots, Machine: e.writer.Machine, PathRewriter: e.writer.PathRewriter,
			SourceMachines: e.writer.Sources().SourceMachines[agent],
		})
		sources, err := provider.Discover(ctx)
		if err != nil {
			wrapped := fmt.Errorf("discover fallback provider %s: %w", agent, err)
			_, incomplete := errors.AsType[parser.DiscoveryIncompleteError](err)
			if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return changedPathFallbackDiscovery{}, wrapped
			}
			discovery.incomplete = append(discovery.incomplete, wrapped)
			if !incomplete || !provider.Capabilities().Sync.PartialDiscovery {
				// Keep the journal pending, but let independent providers run.
				continue
			}
		}
		var providerFiles []parser.DiscoveredFile
		for _, source := range sources {
			if file, ok := e.changedPathDiscoveredFile(provider, source); ok {
				providerFiles = append(providerFiles, file)
			}
		}
		providerFiles = sortAndDedupeChangedPathFiles(providerFiles)
		providerFiles = e.dedupeClaudeDiscoveredFiles(ctx, providerFiles)
		providerFiles = sortAndDedupeChangedPathFiles(providerFiles)
		discovery.counts[agent] = len(providerFiles)
		discovery.files = append(discovery.files, providerFiles...)
	}
	discovery.files = sortAndDedupeChangedPathFiles(discovery.files)
	return discovery, nil
}
