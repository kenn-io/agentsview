package sync

import (
	"context"
	"os"
	"path/filepath"
	"strings"

	"go.kenn.io/agentsview/internal/parser"
)

func (e *Engine) sourceExcluded(ctx context.Context, file parser.DiscoveredFile) bool {
	excluded, err := e.checkSourceExcluded(ctx, file)
	return excluded || err != nil
}

func (e *Engine) checkSourceExcluded(ctx context.Context, file parser.DiscoveredFile) (bool, error) {
	if len(e.excludeSourcePatterns) == 0 {
		return false, nil
	}
	path := file.Path
	if strings.HasPrefix(path, "s3://") {
		return false, nil
	}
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
	if shouldExcludeForRoot(e.excludeSourcePatterns, path, root) {
		return true, nil
	}
	if file.ProviderSource == nil {
		return false, nil
	}
	matches := func(companion string) bool {
		if !shouldExcludeForRoot(e.excludeSourcePatterns, companion, root) {
			return false
		}
		_, err := os.Lstat(companion)
		return !os.IsNotExist(err)
	}
	if file.ProviderSource.ContentPaths != nil {
		paths, err := file.ProviderSource.ContentPaths(ctx)
		if err != nil {
			return false, err
		}
		for _, path := range paths {
			if matches(path) {
				return true, nil
			}
		}
	}
	if file.ProviderSource.ContentExcluded != nil {
		return file.ProviderSource.ContentExcluded(ctx, matches)
	}
	return false, nil
}
