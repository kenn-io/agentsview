package sync

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"go.kenn.io/agentsview/internal/parser"
)

func (e *Engine) constructionSourceExcluded(agent parser.AgentType, root, path string) bool {
	_, root = e.sourceExclusionPathRoot(parser.DiscoveredFile{Agent: agent, Path: path, ProviderSource: &parser.SourceRef{ConfiguredRoot: root}})
	return sourceShouldExcludeForRoot(e.excludeSourcePatterns, path, root)
}

func sourceShouldExcludeForRoot(patterns []string, path, root string) bool {
	for _, pattern := range patterns {
		candidate := filepath.Clean(path)
		if trimmed, directoryOnly := strings.CutSuffix(pattern, string(filepath.Separator)); directoryOnly {
			pattern = trimmed
			if info, err := os.Stat(candidate); err != nil || !info.IsDir() {
				candidate = filepath.Dir(candidate)
			}
		}
		for pathAtOrBelow(root, candidate) {
			rel, err := filepath.Rel(root, candidate)
			if err != nil || rel == "." {
				break
			}
			if shouldExcludeForRoot([]string{pattern}, candidate, root) {
				return true
			}
			candidate = filepath.Dir(candidate)
		}
	}
	return false
}

func (e *Engine) sourceExcluded(ctx context.Context, file parser.DiscoveredFile) bool {
	excluded, err := e.checkSourceExcludedCheap(ctx, file)
	return excluded || err != nil
}

// CheckSessionSourceExcluded checks the archived source and its provider inputs.
func (e *Engine) CheckSessionSourceExcluded(ctx context.Context, sessionID string) (bool, error) {
	if len(e.excludeSourcePatterns) == 0 {
		return false, nil
	}
	host, raw := parser.StripHostPrefix(sessionID)
	if host != "" {
		return false, nil
	}
	def, ok := parser.AgentByPrefix(sessionID)
	if !ok {
		return false, nil
	}
	path := e.db.GetSessionFilePath(ctx, sessionID)
	file := parser.DiscoveredFile{Agent: def.Type, Path: path}
	if path == "" || strings.HasPrefix(path, "s3://") {
		return false, nil
	}
	if excluded, err := e.checkSourceExcludedCheap(ctx, file); excluded || err != nil {
		return excluded, err
	}
	factory := e.sources().providerFactories[def.Type]
	if factory == nil {
		return false, nil
	}
	provider := factory.NewProvider(parser.ProviderConfig{Roots: e.sources().agentDirs[def.Type], Machine: e.machine, SourceMachines: e.sources().sourceMachines[def.Type], PathRewriter: e.pathRewriter})
	source, found, err := provider.FindSource(e.parsePolicyContext(ctx), parser.FindSourceRequest{RawSessionID: strings.TrimPrefix(raw, def.IDPrefix), FullSessionID: sessionID, StoredFilePath: path, FingerprintKey: path, RequireFreshSource: true, PreferStoredSource: true})
	if err != nil || !found {
		return false, err
	}
	file.Path = providerDiscoveredPath(source)
	file.ProviderSource = &source
	if excluded, err := e.checkSourceExcludedCheap(ctx, file); excluded || err != nil {
		return excluded, err
	}
	return e.checkSourceExcludedContent(ctx, file)
}

// CheckPathSourceExcluded checks a local path and the inputs of its sources.
func (e *Engine) CheckPathSourceExcluded(ctx context.Context, path string) (bool, error) {
	if len(e.excludeSourcePatterns) == 0 || !filepath.IsAbs(path) {
		return false, nil
	}
	for agent, roots := range e.sources().agentDirs {
		for _, root := range roots {
			if samePathOrDescendant(path, root) && e.sourceExcluded(ctx, parser.DiscoveredFile{Agent: agent, Path: path}) {
				return true, nil
			}
		}
	}
	plan, err := e.PlanChangedPathsContext(e.parsePolicyContext(ctx), []string{path})
	if err != nil || len(plan.Files) == 0 || len(plan.FallbackProviders) > 0 {
		return false, err
	}
	for _, file := range plan.Files {
		excluded, err := e.checkSourceExcludedCheap(ctx, file)
		if err != nil {
			return false, err
		}
		if !excluded {
			excluded, err = e.checkSourceExcludedContent(ctx, file)
			if err != nil {
				return false, err
			}
		}
		if !excluded {
			return false, nil
		}
	}
	return true, nil
}

func (e *Engine) checkSourceExcludedCheap(ctx context.Context, file parser.DiscoveredFile) (bool, error) {
	if len(e.excludeSourcePatterns) == 0 {
		return false, nil
	}
	if strings.HasPrefix(file.Path, "s3://") {
		return false, nil
	}
	path, root := e.sourceExclusionPathRoot(file)
	if sourceShouldExcludeForRoot(e.excludeSourcePatterns, path, root) {
		return true, nil
	}
	switch strings.ToLower(filepath.Ext(path)) {
	case ".db", ".sqlite", ".sqlite3", ".vscdb":
		for _, sibling := range parser.SQLiteDBJournalPaths(path)[1:] {
			if e.sourceCompanionMatches(sibling, root) {
				return true, nil
			}
		}
	}
	if file.ProviderSource == nil {
		return false, nil
	}
	if file.ProviderSource.ContentPaths != nil {
		paths, err := file.ProviderSource.ContentPaths(ctx)
		if err != nil {
			return false, err
		}
		for _, path := range paths {
			if e.sourceCompanionMatches(path, root) {
				return true, nil
			}
		}
	}
	return false, nil
}

func (e *Engine) sourceExclusionPathRoot(file parser.DiscoveredFile) (string, string) {
	path := parser.SourcePhysicalPath(file.Agent, file.Path)
	root := ""
	if file.ProviderSource != nil {
		root = file.ProviderSource.ConfiguredRoot
	}
	if root != "" && !slices.ContainsFunc(e.sources().agentDirs[file.Agent], func(candidate string) bool { return filepath.Clean(candidate) == filepath.Clean(root) }) {
		for _, candidate := range e.sources().agentDirs[file.Agent] {
			if samePathOrDescendant(root, candidate) && samePathOrDescendant(path, candidate) {
				root = candidate
				break
			}
		}
	}
	if root == "" {
		for _, candidate := range e.sources().agentDirs[file.Agent] {
			if samePathOrDescendant(path, candidate) {
				root = candidate
				break
			}
		}
	}
	if root == "" {
		root = filepath.Dir(path)
	}
	if filepath.Clean(path) == filepath.Clean(root) {
		if info, err := os.Stat(path); err != nil || !info.IsDir() {
			root = filepath.Dir(root)
		}
	}
	return path, root
}

func (e *Engine) sourceCompanionMatches(path, root string) bool {
	if !pathAtOrBelow(root, path) {
		root = filepath.Dir(path)
	}
	if !sourceShouldExcludeForRoot(e.excludeSourcePatterns, path, root) {
		return false
	}
	_, err := os.Lstat(path)
	return !os.IsNotExist(err)
}

func (e *Engine) checkSourceExcludedContent(ctx context.Context, file parser.DiscoveredFile) (bool, error) {
	if len(e.excludeSourcePatterns) == 0 || strings.HasPrefix(file.Path, "s3://") || file.ProviderSource == nil || file.ProviderSource.ContentExcluded == nil {
		return false, nil
	}
	_, root := e.sourceExclusionPathRoot(file)
	if e.storedPathResolver != nil {
		machine := file.Machine
		if file.ProviderSource.ConfiguredRoot != "" {
			if configured, ok := e.configuredMachineForPath(file.Agent, file.ProviderSource.ConfiguredRoot); ok {
				machine = configured
			}
		} else if machine == "" {
			machine = e.machineForProviderSource(file.Agent, *file.ProviderSource, file.Path)
		}
		if machine == "" {
			machine = e.machine
		}
		ctx = parser.WithExcludedContentPathResolver(ctx, func(path string) (string, bool) {
			if local, ok := e.storedPathResolver(path); ok {
				return local, true
			}
			return e.storedPathResolver(machine + ":" + path)
		})
	}
	return file.ProviderSource.ContentExcluded(ctx, func(companion string) bool {
		return e.sourceCompanionMatches(companion, root)
	})
}

func (e *Engine) checkLookupSourceExcludedContent(ctx context.Context, file parser.DiscoveredFile) (bool, error) {
	if len(e.excludeSourcePatterns) == 0 {
		return false, nil
	}
	state, _, ok := e.openCodeStorageSessionGateState(file)
	if ok && e.openCodeStorageSessionFresh(file.Path, state) {
		return false, nil
	}
	return e.checkSourceExcludedContent(ctx, file)
}
