package sync

import (
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/codex"
	"go.kenn.io/agentsview/internal/parser/visualstudio"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
	"go.kenn.io/agentsview/internal/sync/sourcefile"
)

func DedupeDiscoveredFiles(
	files []parser.DiscoveredFile,
) []parser.DiscoveredFile {
	return dedupeDiscoveredFilesByPreference(files, preferDiscoveredFile)
}

func dedupeDiscoveredFilesByPreference(
	files []parser.DiscoveredFile,
	prefer func(candidate, current parser.DiscoveredFile) bool,
) []parser.DiscoveredFile {
	if len(files) < 2 {
		return files
	}

	bestByKey := make(map[string]parser.DiscoveredFile, len(files))
	for _, file := range files {
		key := discoveredFileKey(file)
		if current, ok := bestByKey[key]; ok {
			if prefer(file, current) {
				bestByKey[key] = file
			}
			continue
		}
		bestByKey[key] = file
	}

	out := make([]parser.DiscoveredFile, 0, len(bestByKey))
	for _, file := range files {
		key := discoveredFileKey(file)
		chosen, ok := bestByKey[key]
		if !ok || chosen.Path != file.Path || chosen.Agent != file.Agent {
			continue
		}
		out = append(out, file)
		delete(bestByKey, key)
	}
	return out
}

func discoveredFileKey(file parser.DiscoveredFile) string {
	if sessionwrite.IsCodexFormatAgent(file.Agent) {
		if id := parser.CodexSessionUUIDFromFilename(filepath.Base(file.Path)); id != "" {
			return string(file.Agent) + "\x00" +
				discoveredFileIDPrefix(file) + "\x00" + id
		}
	}
	return string(file.Agent) + "\x00" + file.Path
}

func discoveredFileIDPrefix(file parser.DiscoveredFile) string {
	if sessionwrite.IsS3SourcePath(file.Path) {
		return sourcefile.S3SessionIDPrefix(file.Machine)
	}
	return ""
}

func preferDiscoveredFile(
	candidate, current parser.DiscoveredFile,
) bool {
	if candidate.Agent == current.Agent && sessionwrite.IsCodexFormatAgent(candidate.Agent) {
		if candidate.Agent == parser.AgentCodex && candidate.ProviderSource != nil && current.ProviderSource != nil {
			if preferred, compared := codex.PreferLabeledCodexSource(*candidate.ProviderSource, *current.ProviderSource); compared {
				return preferred
			}
		}
		if candidate.Agent == parser.AgentCodex {
			if later, compared := codex.LaterRolloutCopy(candidate.Path, current.Path); compared {
				return later
			}
		}
		// Keep import ranking consistent with parser.preferCodexSource.
		// Across roots this is a selection policy, not evidence of freshness.
		candLayout := codexLayoutForPath(candidate.Path)
		currLayout := codexLayoutForPath(current.Path)
		if candLayout != currLayout {
			return candLayout == parser.CodexLayoutDated
		}
		candCompressed := strings.HasSuffix(candidate.Path, ".jsonl.zst")
		currCompressed := strings.HasSuffix(current.Path, ".jsonl.zst")
		if candCompressed != currCompressed {
			return !candCompressed
		}
		return candidate.Path < current.Path
	}
	return false
}

func discoveredFileMTime(path string) (int64, bool) {
	info, err := os.Stat(path)
	if err != nil {
		return 0, false
	}
	return info.ModTime().UnixNano(), true
}

// slowProviderDiscoveryThreshold is the per-provider discovery duration above
// which discovery timing is logged. Most providers finish in well under a
// millisecond; a provider over this bound is doing real per-source work worth
// surfacing.
const slowProviderDiscoveryThreshold = 100 * time.Millisecond

// discoverProviderSources runs full-sync discovery through the provider facade
// for every concrete provider that is authoritative. It is the sole on-disk
// discovery path: every file-based agent owns discovery through its provider.
type providerDiscoveryFailure struct {
	agent parser.AgentType
	err   error
}

type providerPermissionDenial struct {
	agent  parser.AgentType
	scopes []parser.DiscoveryScope
	err    error
}

// discoverProviderSources collects file-based session sources across all
// provider-authoritative agents.
func (e *Engine) discoverProviderSources(
	ctx context.Context,
	scope *rootSyncScope,
	preContainerStates map[string]parser.SQLiteContainerState,
) ([]parser.DiscoveredFile, []providerDiscoveryFailure, []providerPermissionDenial, error) {
	var files []parser.DiscoveredFile
	var failures []providerDiscoveryFailure
	var permDenials []providerPermissionDenial

	agents := make([]parser.AgentType, 0, len(e.writer.Sources().ProviderFactories))
	for agent := range e.writer.Sources().ProviderFactories {
		agents = append(agents, agent)
	}
	slices.SortFunc(agents, func(a, b parser.AgentType) int {
		return strings.Compare(string(a), string(b))
	})

	reqs := make([]discoveryRequest, 0, len(agents))
	for _, agentType := range agents {
		mode := e.files.ProviderMigrationModes[agentType]
		if mode != parser.ProviderMigrationProviderAuthoritative {
			continue
		}
		if !scope.matchesAgent(agentType) {
			continue
		}
		roots := e.writer.Sources().AgentDirs[agentType]
		if len(roots) == 0 {
			continue
		}
		filteredRoots := make([]string, 0, len(roots))
		for _, root := range roots {
			if scope.includes(root) {
				filteredRoots = append(filteredRoots, root)
			}
		}
		if len(filteredRoots) == 0 {
			continue
		}
		factory, ok := e.writer.Sources().ProviderFactories[agentType]
		if !ok || factory == nil {
			continue
		}
		providerRoots := filteredRoots
		if arbitratesAcrossRoots(agentType) {
			// Arbitrate against out-of-scope roots before scoped admission,
			// otherwise a lower-ranked in-scope copy is imported.
			providerRoots = roots
		}
		// Shared-database providers are streamed source-by-source by their
		// dedicated sync phase. Calling Discover here would build an archive-sized
		// slice only to discard it, then traverse the same database again.
		if sourcefile.ProcessFileUsesProvider(agentType) {
			continue
		}
		cfg := parser.ProviderConfig{
			Roots: providerRoots, Machine: e.writer.Machine,
			SourceMachines: e.writer.Sources().SourceMachines[agentType], PathRewriter: e.writer.PathRewriter,
		}
		var plan discoveryPlan
		if arbitratesAcrossRoots(agentType) && scope != nil {
			plan.scope = scope.roots
		}
		if !e.writer.ForceParse && slices.Contains(sourcefile.OpenCodeFamilySQLiteAgents, agentType) {
			plan.capture = func() map[string]parser.SQLiteContainerState {
				states := make(map[string]parser.SQLiteContainerState)
				captureAgentSQLiteContainerStates(agentType, providerRoots, nil, states)
				return states
			}
		}
		plan.prepare = func(states map[string]parser.SQLiteContainerState) error {
			if err := e.files.PrepareSQLiteContainerVerification(ctx, states); err != nil {
				return err
			}
			cfg.SQLiteContainerListsWatermarkOnly = e.files.SqliteContainerListsWatermarkOnly(states)
			return nil
		}
		plan.list = func(ctx context.Context, result *discoveryResult) {
			result.provider = factory.NewProvider(cfg)
			ctx, listings := parser.WithS3ListingErrors(ctx)
			result.sources, result.err = result.provider.Discover(ctx)
			result.s3ListingErrors = listings()
			if arbitratesAcrossRoots(agentType) && scope != nil {
				result.sources = filterProviderSourcesToScope(result.sources, scope)
			}
			if agentType == parser.AgentVSCopilot {
				missing, force := e.visualStudioCopilotMissingVS2026PollSources(
					ctx, result.provider, filteredRoots, providerSourcePathSet(result.sources),
				)
				result.sources = append(result.sources, missing...)
				result.forceParse = force
			}
		}
		reqs = append(reqs, discoveryRequest{agentType, providerRoots, fmt.Sprint(cfg.SourceMachines), plan})
	}
	results, err := e.discovery.discoverAll(ctx, reqs)
	if err != nil {
		return nil, nil, nil, err
	}
	for i, result := range results {
		agentType := reqs[i].agent
		parser.RecordS3ListingErrors(ctx, result.s3ListingErrors...)
		maps.Copy(preContainerStates, result.pre)
		provider, sources, err := result.provider, result.sources, result.err
		// Log only providers whose discovery is slow enough to matter, so a
		// single pathological provider (e.g. a per-source map rebuild) stands
		// out instead of hiding inside the aggregate discovery timing.
		if d := result.duration; d >= slowProviderDiscoveryThreshold {
			log.Printf(
				"discovery: %s returned %d sources in %s",
				agentType, len(sources), d.Round(time.Millisecond),
			)
		}
		if err != nil {
			permScopes, permErr, otherErr := parser.SplitDiscoveryPermissionErrors(err)
			if permErr != nil {
				e.warnPermissionDeniedOnce(agentType, permScopes, permErr)
				permDenials = append(permDenials, providerPermissionDenial{
					agent:  agentType,
					scopes: permScopes,
					err:    permErr,
				})
			}
			if otherErr != nil {
				log.Printf("%s provider discovery: %v", agentType, otherErr)
				failures = append(failures, providerDiscoveryFailure{
					agent: agentType,
					err:   otherErr,
				})
				_, incomplete := errors.AsType[parser.DiscoveryIncompleteError](otherErr)
				if !incomplete || ctx.Err() != nil || !provider.Capabilities().Sync.PartialDiscovery {
					continue
				}
			} else if ctx.Err() != nil {
				continue
			}
		}
		if result.late && result.err == nil {
			failures = append(failures, providerDiscoveryFailure{agent: agentType, err: errors.New("used a listing that finished after its pass; the next pass lists again")})
		}
		def := provider.Definition()
		for _, source := range sources {
			sourcePath := sourcefile.ProviderDiscoveredPath(source)
			if sourcePath == "" {
				continue
			}
			agent := source.Provider
			if agent == "" {
				agent = def.Type
			}
			sourceCopy := source
			discovered := parser.DiscoveredFile{
				Path:            sourcePath,
				Project:         source.ProjectHint,
				Agent:           agent,
				ProviderSource:  &sourceCopy,
				ProviderProcess: true,
			}
			if !sessionwrite.IsS3SourcePath(sourcePath) {
				discovered.Machine = e.files.MachineForProviderSource(
					agent, source, sourcePath,
				)
			}
			if _, force := result.forceParse[filepath.Clean(sourcePath)]; force {
				discovered.ForceParse = true
			}
			// S3-aware source sets carry the durable object metadata in the
			// Opaque payload. Thread it into the DiscoveredFile so the S3 sync
			// path (object fetch, fingerprinting, machine-ID namespacing) and the
			// freshness/dedup/mtime-cutoff logic see the same source identity the
			// legacy s3:// discovery emitted directly. Providers read local files,
			// so clear ProviderProcess for s3:// objects: ProcessProviderFile must
			// decline them so they route through ProcessS3Session rather than the
			// provider Fingerprint/Parse path, which cannot read a remote object.
			if s3, ok := source.Opaque.(parser.S3DiscoveredSource); ok {
				discovered.Machine = s3.Machine
				discovered.SourceSize = s3.Size
				discovered.SourceMtime = s3.MtimeNS
				discovered.SourceFingerprint = s3.Fingerprint
				discovered.TranscriptSize = s3.TranscriptSize
				discovered.TranscriptMtime = s3.TranscriptMtimeNS
				discovered.ProviderProcess = false
				if discovered.Project == "" {
					discovered.Project = s3.Project
				}
			}
			files = append(files, discovered)
		}
	}
	return files, failures, permDenials, nil
}

// arbitratesAcrossRoots reports whether an agent can hold copies of one session
// in several configured roots and its provider picks the copy to import. Such a
// provider needs every root even when a pass covers only some of them.
func arbitratesAcrossRoots(agent parser.AgentType) bool {
	return agent == parser.AgentKiro || agent == parser.AgentRovo
}

func filterProviderSourcesToScope(
	sources []parser.SourceRef,
	scope *rootSyncScope,
) []parser.SourceRef {
	filtered := sources[:0]
	for _, source := range sources {
		// Overlapping roots can attribute a winner to an out-of-scope
		// ancestor; a physically in-scope source stays admitted.
		if scope.includes(source.ConfiguredRoot) ||
			scope.includes(sourcefile.ValidatedProviderSourceStatPath(
				sourcefile.ProviderDiscoveredPath(source),
			)) {
			filtered = append(filtered, source)
		}
	}
	return filtered
}

func providerSourcePathSet(sources []parser.SourceRef) map[string]struct{} {
	seen := make(map[string]struct{}, len(sources))
	for _, source := range sources {
		path := sourcefile.ProviderDiscoveredPath(source)
		if path == "" {
			continue
		}
		seen[filepath.Clean(path)] = struct{}{}
	}
	return seen
}

func (e *Engine) visualStudioCopilotMissingVS2026PollSources(
	ctx context.Context,
	provider parser.Provider,
	roots []string,
	currentSources map[string]struct{},
) ([]parser.SourceRef, map[string]struct{}) {
	var out []parser.SourceRef
	seenHints := make(map[string]struct{})
	forceParseSources := make(map[string]struct{})
	// Do not use providerChangedPathWatchRoots: a stuck ResolveWatchRoots would
	// hold providerWatchRootsMu and block reconfiguration and changed-path planning.
	resolved, err := parser.ResolveWatchRoots(ctx, provider)
	if err != nil {
		log.Printf("%s provider poll watch roots: %v", parser.AgentVSCopilot, err)
		return out, forceParseSources
	}
	watchRoots := watchRootPaths(normalizedProviderWatchRoots(resolved))
	if len(watchRoots) == 0 {
		watchRoots = roots
	}
	for _, watchRoot := range watchRoots {
		hints, err := e.writer.DB.ListStoredSourcePathHintsContext(ctx,
			string(parser.AgentVSCopilot), []db.StoredSourcePathHintScope{{Path: watchRoot}},
		)
		if err != nil {
			log.Printf(
				"%s provider poll stored hints: %v",
				parser.AgentVSCopilot, err,
			)
			continue
		}
		for _, hint := range hints {
			hint = filepath.Clean(hint)
			if _, seen := seenHints[hint]; seen {
				continue
			}
			seenHints[hint] = struct{}{}
			container, conversationID, ok := visualstudio.SplitVisualStudioCopilotVirtualPath(hint)
			if !ok ||
				!visualstudio.IsVisualStudioCopilotVS2026SessionPath(container) {
				continue
			}
			if _, ok := currentSources[hint]; ok {
				continue
			}
			if current, ok := e.visualStudioCopilotCurrentPollSource(
				ctx, provider, conversationID,
			); ok {
				sourcePath := sourcefile.ProviderDiscoveredPath(current)
				if sourcePath == "" {
					continue
				}
				path := filepath.Clean(sourcePath)
				forceParseSources[path] = struct{}{}
				if _, exists := currentSources[path]; !exists {
					currentSources[path] = struct{}{}
					out = append(out, current)
				}
				continue
			}
			if !visualStudioCopilotVS2026PollCanTombstone(
				roots, container,
			) {
				continue
			}
			tombstones, err := provider.SourcesForChangedPath(
				ctx,
				parser.ChangedPathRequest{
					Path:              hint,
					EventKind:         "remove",
					WatchRoot:         watchRoot,
					StoredSourcePaths: []string{hint},
				},
			)
			if err != nil {
				log.Printf(
					"%s provider poll tombstone: %v",
					parser.AgentVSCopilot, err,
				)
				continue
			}
			for _, tombstone := range tombstones {
				sourcePath := sourcefile.ProviderDiscoveredPath(tombstone)
				if sourcePath == "" {
					continue
				}
				path := filepath.Clean(sourcePath)
				if _, exists := currentSources[path]; exists {
					continue
				}
				currentSources[path] = struct{}{}
				forceParseSources[path] = struct{}{}
				out = append(out, tombstone)
			}
		}
	}
	return out, forceParseSources
}

func visualStudioCopilotVS2026PollCanTombstone(
	roots []string,
	container string,
) bool {
	if container == "" {
		return false
	}
	container = filepath.Clean(container)
	if parser.IsRegularFile(container) {
		return false
	}
	if !reachableDir(filepath.Dir(container)) {
		return false
	}
	return slices.ContainsFunc(roots, func(root string) bool {
		root = filepath.Clean(root)
		return samePathOrDescendant(container, root) && reachableDir(root)
	})
}

func reachableDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info != nil && info.IsDir()
}

func (e *Engine) visualStudioCopilotCurrentPollSource(
	ctx context.Context,
	provider parser.Provider,
	conversationID string,
) (parser.SourceRef, bool) {
	current, ok, err := provider.FindSource(
		ctx,
		parser.FindSourceRequest{
			RawSessionID:       conversationID,
			RequireFreshSource: true,
		},
	)
	if err != nil {
		log.Printf(
			"%s provider poll source lookup: %v",
			parser.AgentVSCopilot, err,
		)
		return parser.SourceRef{}, false
	}
	return current, ok
}
