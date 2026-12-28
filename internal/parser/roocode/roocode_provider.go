package roocode

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"go.kenn.io/agentsview/internal/parser"
)

// NewProviderFactory creates a provider factory for RooCode.
// RooCode stores sessions as task directories under <root>/tasks/<taskId>/
// with history_item.json (metadata) and ui_messages.json (transcript).
func NewProviderFactory(def parser.AgentDef) parser.ProviderFactory {
	return parser.NewSingleFileProviderFactory(
		def,
		rooCodeProviderCapabilities(),
		func(cfg parser.ProviderConfig) parser.SingleFileSourceSet {
			return parser.NewSingleFileSourceSet(
				def.Type,
				cfg.Roots,
				parser.WithStreamingFileDiscovery(rooCodeDiscoverEach),
				parser.WithFileWatchRoots(func(roots []string) []parser.WatchRoot {
					return rooCodeWatchRoots(roots)
				}),
				parser.WithFileChangedPathClassifier(
					func(root, path string, allowMissing bool) (parser.SingleFileMatch, bool) {
						return rooCodeClassifyPath(root, path, allowMissing)
					},
				),
				parser.WithFileLookup(func(_ context.Context, root, rawID string) (parser.SingleFileMatch, bool) {
					return rooCodeFindFile(root, rawID)
				}),
				parser.WithFileFingerprint(func(ctx context.Context, src parser.SingleFileSource) (parser.SourceFingerprint, error) {
					return rooCodeFingerprintSource(ctx, src.Path)
				}),
				parser.WithFileParse(func(ctx context.Context, src parser.SingleFileSource, req parser.ParseRequest) ([]parser.ParseResult, []string, error) {
					return rooCodeParseFile(ctx, src, req)
				}),
			)
		},
	)
}

// rooCodeDiscoverEach streams the RooCode session sources under a root.
// root is the globalStorage directory; sessions live under
// <root>/tasks/<taskId>/history_item.json. A missing tasks directory is a
// legitimately empty scope, but any other traversal failure propagates so the
// sync engine treats the scope as incomplete instead of tombstoning every
// baselined session against an authoritative empty enumeration.
func rooCodeDiscoverEach(
	ctx context.Context, root string, yield func(parser.SingleFileMatch) error,
) error {
	tasksDir := filepath.Join(root, "tasks")
	return parser.StreamDirectoryEntries(ctx, tasksDir, func(entry os.DirEntry) error {
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), "_") {
			return nil
		}
		historyPath := filepath.Join(tasksDir, entry.Name(), "history_item.json")
		info, err := os.Lstat(historyPath)
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return fmt.Errorf("stat roocode session %s: %w", historyPath, err)
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		return yield(parser.SingleFileMatch{Path: historyPath})
	})
}

// rooCodeWatchRoots creates watch plans for each root.
// Watches the tasks/ subdirectory recursively for history_item.json
// and ui_messages.json changes.
func rooCodeWatchRoots(roots []string) []parser.WatchRoot {
	out := make([]parser.WatchRoot, 0, len(roots))
	for _, root := range roots {
		tasksDir := filepath.Join(root, "tasks")
		out = append(out, parser.WatchRoot{
			Path:         tasksDir,
			Recursive:    true,
			IncludeGlobs: []string{"history_item.json", "ui_messages.json"},
			DebounceKey:  "roocode:sessions:" + root,
		})
	}
	return out
}

// rooCodeClassifyPath maps a changed path back to its source
// history_item.json. Paths are shaped like:
// <root>/tasks/<taskId>/history_item.json or .../ui_messages.json
func rooCodeClassifyPath(
	root, path string, allowMissing bool,
) (parser.SingleFileMatch, bool) {
	root = filepath.Clean(root)
	path = filepath.Clean(path)

	// The path should be under root/tasks/.
	tasksRoot := filepath.Join(root, "tasks")
	rel, err := filepath.Rel(tasksRoot, path)
	if err != nil || strings.HasPrefix(rel, "..") {
		return parser.SingleFileMatch{}, false
	}

	parts := strings.Split(rel, string(filepath.Separator))
	// Expected: <taskId>/<filename>
	if len(parts) != 2 {
		return parser.SingleFileMatch{}, false
	}

	taskID := parts[0]
	filename := parts[1]
	if filename != "history_item.json" && filename != "ui_messages.json" {
		return parser.SingleFileMatch{}, false
	}

	// Skip _index.json and other underscore-prefixed metadata files.
	if strings.HasPrefix(taskID, "_") {
		return parser.SingleFileMatch{}, false
	}

	historyPath := filepath.Join(tasksRoot, taskID, "history_item.json")

	if allowMissing {
		return parser.SingleFileMatch{Path: historyPath}, true
	}

	if parser.IsRegularFile(historyPath) {
		return parser.SingleFileMatch{Path: historyPath}, true
	}
	return parser.SingleFileMatch{}, false
}

// rooCodeFindFile finds a session by raw task ID under the root.
func rooCodeFindFile(root, rawID string) (parser.SingleFileMatch, bool) {
	historyPath := filepath.Join(root, "tasks", rawID, "history_item.json")
	if parser.IsRegularFile(historyPath) {
		return parser.SingleFileMatch{Path: historyPath}, true
	}
	return parser.SingleFileMatch{}, false
}

// rooCodeParseFile parses a single RooCode session from a task directory.
func rooCodeParseFile(
	ctx context.Context, src parser.SingleFileSource, req parser.ParseRequest,
) ([]parser.ParseResult, []string, error) {
	taskDir := filepath.Dir(src.Path)

	sess, msgs, err := parseRooCodeSession(
		ctx, taskDir, req.Source.ProjectHint, req.Machine,
	)
	if err != nil {
		return nil, nil, err
	}
	if sess == nil {
		return nil, nil, nil
	}

	// Apply fingerprint metadata.
	if req.Fingerprint.Size > 0 {
		sess.File.Size = req.Fingerprint.Size
	}
	if req.Fingerprint.MTimeNS > 0 {
		sess.File.Mtime = req.Fingerprint.MTimeNS
	}
	if req.Fingerprint.Hash != "" {
		sess.File.Hash = req.Fingerprint.Hash
	}

	return []parser.ParseResult{{
		Session:     *sess,
		Messages:    msgs,
		UsageEvents: sess.UsageEvents,
	}}, nil, nil
}

func rooCodeProviderCapabilities() parser.Capabilities {
	return parser.Capabilities{
		Source: parser.JSONLFileProviderSourceCapabilities(),
		Content: parser.ContentCapabilities{
			FirstMessage:         parser.CapabilitySupported,
			SessionName:          parser.CapabilitySupported,
			Cwd:                  parser.CapabilitySupported,
			Thinking:             parser.CapabilitySupported,
			Model:                parser.CapabilitySupported,
			ToolCalls:            parser.CapabilitySupported,
			ToolResults:          parser.CapabilitySupported,
			ToolResultEvents:     parser.CapabilitySupported,
			Subagents:            parser.CapabilitySupported,
			AggregateUsageEvents: parser.CapabilitySupported,
			Relationships:        parser.CapabilitySupported,
			TerminationStatus:    parser.CapabilitySupported,
			MalformedLineCount:   parser.CapabilityNotApplicable,
		},
	}
}
