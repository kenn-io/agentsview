package sync

import (
	"path/filepath"
	"strings"

	"go.kenn.io/agentsview/internal/parser"
)

func (e *Engine) sourceExcluded(file parser.DiscoveredFile) bool {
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
	return shouldExcludeForRoot(e.excludeSourcePatterns, path, root)
}
