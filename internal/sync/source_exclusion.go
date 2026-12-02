package sync

import (
	"context"
	"os"
	"path/filepath"
	"strings"

	"go.kenn.io/agentsview/internal/parser"
)

func (e *Engine) sourceExcluded(ctx context.Context, file parser.DiscoveredFile) bool {
	excluded, err := e.checkSourceExcludedCheap(ctx, file)
	return excluded || err != nil
}

func (e *Engine) checkSourceExcludedCheap(ctx context.Context, file parser.DiscoveredFile) (bool, error) {
	if len(e.excludeSourcePatterns) == 0 {
		return false, nil
	}
	if strings.HasPrefix(file.Path, "s3://") {
		return false, nil
	}
	path, root := e.sourceExclusionPathRoot(file)
	if shouldExcludeForRoot(e.excludeSourcePatterns, path, root) {
		return true, nil
	}
	for _, sibling := range parser.SQLiteDBJournalPaths(path)[1:] {
		if e.sourceCompanionMatches(sibling, root) {
			return true, nil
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
	path := file.Path
	if container, _, ok := parser.ParseVirtualSourcePath(path); ok {
		path = container
	}
	root := ""
	if file.ProviderSource != nil {
		root = file.ProviderSource.ConfiguredRoot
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
	if !shouldExcludeForRoot(e.excludeSourcePatterns, path, root) {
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
	return file.ProviderSource.ContentExcluded(ctx, func(companion string) bool {
		return e.sourceCompanionMatches(companion, root)
	})
}

func (e *Engine) checkLookupSourceExcludedContent(ctx context.Context, file parser.DiscoveredFile) (bool, error) {
	state, _, ok := e.openCodeStorageSessionGateState(file)
	if ok && e.openCodeStorageSessionFresh(file.Path, state) {
		return false, nil
	}
	return e.checkSourceExcludedContent(ctx, file)
}
