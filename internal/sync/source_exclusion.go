package sync

import (
	"context"
	"os"
	"path/filepath"
	"strings"

	"go.kenn.io/agentsview/internal/parser"
)

func (e *Engine) sourceExcluded(ctx context.Context, file parser.DiscoveredFile) bool {
	if len(e.excludeSourcePatterns) == 0 {
		return false
	}
	path := file.Path
	if strings.HasPrefix(path, "s3://") {
		return false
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
		return true
	}
	if file.ProviderSource == nil {
		return false
	}
	matches := func(companion string) bool {
		if !shouldExcludeForRoot(e.excludeSourcePatterns, companion, root) {
			return false
		}
		_, err := os.Lstat(companion)
		return !os.IsNotExist(err)
	}
	if file.ProviderSource.ContentPaths != nil {
		for _, companion := range file.ProviderSource.ContentPaths(ctx) {
			if matches(companion) {
				return true
			}
		}
	}
	if file.ProviderSource.AdditionalContentPaths != nil {
		for _, companion := range file.ProviderSource.AdditionalContentPaths(ctx) {
			if matches(companion) {
				return true
			}
		}
	}
	return file.ProviderSource.ContentExcluded != nil && file.ProviderSource.ContentExcluded(ctx, matches)
}
