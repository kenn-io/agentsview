package sync

import (
	"context"
	"os"
	"path/filepath"
	"strings"

	"go.kenn.io/agentsview/internal/parser"
)

func sourceShouldExcludeForRoot(patterns []string, path, root string) bool {
	for _, pattern := range patterns {
		candidate := filepath.Clean(path)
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

// CheckSessionSourceExcluded checks the archived source path.
func (e *Engine) CheckSessionSourceExcluded(ctx context.Context, sessionID string) (bool, error) {
	if len(e.excludeSourcePatterns) == 0 {
		return false, nil
	}
	host, _ := parser.StripHostPrefix(sessionID)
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
	return e.checkSourceExcludedCheap(ctx, file)
}

// CheckPathSourceExcluded checks a local source path.
func (e *Engine) CheckPathSourceExcluded(ctx context.Context, path string) (bool, error) {
	if len(e.excludeSourcePatterns) == 0 || !filepath.IsAbs(path) {
		return false, nil
	}
	return e.checkRecognizedPathExcluded(ctx, path)
}

func (e *Engine) checkRecognizedPathExcluded(ctx context.Context, path string) (bool, error) {
	files, err := e.classifyProviderChangedPath(parser.WithSourcePathCheckOnly(e.parsePolicyContext(ctx)), path)
	if err != nil {
		return false, err
	}
	for _, file := range files {
		excluded, err := e.checkSourceExcludedCheap(ctx, file)
		if excluded || err != nil {
			return excluded, err
		}
	}
	return false, nil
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
	if file.Agent == parser.AgentVSCopilot {
		return parser.VisualStudioCopilotTraceExcluded(ctx, root, path, func(sibling string) bool {
			return sourceShouldExcludeForRoot(e.excludeSourcePatterns, sibling, root)
		})
	}
	switch strings.ToLower(filepath.Ext(path)) {
	case ".db", ".sqlite", ".sqlite3", ".vscdb":
		for _, sibling := range parser.SQLiteDBJournalPaths(path)[1:] {
			if e.sourceCompanionMatches(sibling, root) {
				return true, nil
			}
		}
	}

	return false, nil
}

func (e *Engine) sourceExclusionPathRoot(file parser.DiscoveredFile) (string, string) {
	path := parser.SourcePhysicalPath(file.Agent, file.Path)
	root := ""
	rootAgent := file.Agent
	if rootAgent == parser.AgentFreebuff {
		rootAgent = parser.AgentCodebuff
	}
	for _, candidate := range e.sources().agentDirs[rootAgent] {
		if samePathOrDescendant(path, candidate) && (root == "" || len(filepath.Clean(candidate)) > len(filepath.Clean(root))) {
			root = candidate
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
	if !sourceShouldExcludeForRoot(e.excludeSourcePatterns, path, root) {
		return false
	}
	_, err := os.Lstat(path)
	return !os.IsNotExist(err)
}
