package kilolegacy

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/sourceset"
)

// NewProviderFactory creates a provider factory for
// Kilo (legacy). Kilo stores sessions as task directories under
// <root>/tasks/<taskId>/ with task_metadata.json (always
// present), ui_messages.json (transcript), and
// api_conversation_history.json (Claude-format). The primary
// source is task_metadata.json; the other two are folded into
// the composite fingerprint via kiloLegacyFingerprintSource.
func NewProviderFactory(def parser.AgentDef) parser.ProviderFactory {
	return sourceset.NewSingleFileProviderFactory(
		def,
		kiloLegacyProviderCapabilities(),
		func(cfg parser.ProviderConfig) sourceset.SingleFileSourceSet {
			return sourceset.NewSingleFileSourceSet(
				def.Type,
				cfg.Roots,
				sourceset.WithStreamingFileDiscovery(kiloLegacyDiscoverEach),
				sourceset.WithFileWatchRoots(func(roots []string) []parser.WatchRoot {
					return kiloLegacyWatchRoots(roots)
				}),
				sourceset.WithFileChangedPathClassifier(
					func(root, path string, allowMissing bool) (
						sourceset.SingleFileMatch, bool,
					) {
						return kiloLegacyClassifyPath(
							root, path, allowMissing,
						)
					},
				),
				sourceset.WithFileLookup(func(_ context.Context, root, rawID string) (sourceset.SingleFileMatch, bool) {
					return kiloLegacyFindFile(root, rawID)
				}),
				sourceset.WithFileFingerprint(func(ctx context.Context, src sourceset.SingleFileSource) (parser.SourceFingerprint, error) {
					return kiloLegacyFingerprintSource(ctx, src.Path)
				}),
				sourceset.WithFileParse(func(ctx context.Context, src sourceset.SingleFileSource, req parser.ParseRequest) ([]parser.ParseResult, []string, error) {
					return kiloLegacyParseFile(ctx, src, req)
				}),
			)
		},
	)
}

// kiloLegacyDiscoverEach streams the Kilo (legacy) session sources
// under a root. root is the globalStorage directory (e.g.
// ~/Library/.../kilocode.kilo-code). Sessions live under
// <root>/tasks/<taskId>/, identified by the presence of
// task_metadata.json. A missing tasks directory is a legitimately
// empty scope, but any other traversal failure propagates so an
// unreadable directory cannot present an authoritative empty
// enumeration.
func kiloLegacyDiscoverEach(
	ctx context.Context, root string, yield func(sourceset.SingleFileMatch) error,
) error {
	tasksDir := filepath.Join(root, "tasks")
	return parser.StreamDirectoryEntries(ctx, tasksDir, func(entry os.DirEntry) error {
		if !entry.IsDir() {
			return nil
		}
		// Reject symlinked task directories. Symlinks can
		// resolve outside the configured root, so remote sync
		// must not archive files from an unexpected location.
		if entry.Type()&os.ModeSymlink != 0 {
			return nil
		}
		// Skip _index.json and other underscore-prefixed
		// metadata files. Sessions are timestamped UUIDs.
		if strings.HasPrefix(entry.Name(), "_") ||
			strings.HasPrefix(entry.Name(), ".") {
			return nil
		}
		metadataPath := filepath.Join(tasksDir, entry.Name(), "task_metadata.json")
		info, err := os.Lstat(metadataPath)
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return fmt.Errorf("stat kilo legacy session %s: %w", metadataPath, err)
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		return yield(sourceset.SingleFileMatch{Path: metadataPath})
	})
}

// kiloLegacyWatchRoots returns the watch plan for the configured
// roots. Each root watches its `tasks/` subtree for any change
// to the three Kilo session files. A single watch per root keeps
// debouncing simple.
func kiloLegacyWatchRoots(roots []string) []parser.WatchRoot {
	out := make([]parser.WatchRoot, 0, len(roots))
	for _, root := range roots {
		tasksDir := filepath.Join(root, "tasks")
		out = append(out, parser.WatchRoot{
			Path:      tasksDir,
			Recursive: true,
			IncludeGlobs: []string{
				"task_metadata.json",
				"ui_messages.json",
				"api_conversation_history.json",
			},
			DebounceKey: "kilo-legacy:sessions:" + root,
		})
	}
	return out
}

// kiloLegacyClassifyPath maps a changed file path back to the
// owning task's task_metadata.json. Paths are shaped like
//
//	<root>/tasks/<taskId>/task_metadata.json
//	<root>/tasks/<taskId>/ui_messages.json
//	<root>/tasks/<taskId>/api_conversation_history.json
//
// All three names accept; we resolve them to the same
// task_metadata.json anchor so a single reparse picks up the
// freshest snapshot of the session.
func kiloLegacyClassifyPath(
	root, path string, allowMissing bool,
) (sourceset.SingleFileMatch, bool) {
	root = filepath.Clean(root)
	path = filepath.Clean(path)

	tasksRoot := filepath.Join(root, "tasks")
	rel, err := filepath.Rel(tasksRoot, path)
	if err != nil || strings.HasPrefix(rel, "..") {
		return sourceset.SingleFileMatch{}, false
	}
	parts := strings.Split(rel, string(filepath.Separator))
	// <taskId>/<file>
	if len(parts) != 2 {
		return sourceset.SingleFileMatch{}, false
	}
	taskID := parts[0]
	filename := parts[1]
	switch filename {
	case "task_metadata.json",
		"ui_messages.json",
		"api_conversation_history.json":
	default:
		return sourceset.SingleFileMatch{}, false
	}
	if strings.HasPrefix(taskID, "_") ||
		strings.HasPrefix(taskID, ".") {
		return sourceset.SingleFileMatch{}, false
	}
	metadataPath := filepath.Join(
		tasksRoot, taskID, "task_metadata.json",
	)
	if allowMissing {
		return sourceset.SingleFileMatch{Path: metadataPath}, true
	}
	if parser.IsRegularFile(metadataPath) {
		return sourceset.SingleFileMatch{Path: metadataPath}, true
	}
	return sourceset.SingleFileMatch{}, false
}

// kiloLegacyFindFile resolves a raw task ID (the UUID basename of
// the task directory) to its task_metadata.json source.
func kiloLegacyFindFile(root, rawID string) (sourceset.SingleFileMatch, bool) {
	metadataPath := filepath.Join(
		root, "tasks", rawID, "task_metadata.json",
	)
	if parser.IsRegularFile(metadataPath) {
		return sourceset.SingleFileMatch{Path: metadataPath}, true
	}
	return sourceset.SingleFileMatch{}, false
}

// kiloLegacyParseFile parses a single Kilo (legacy) session from a
// task directory. The source anchor is task_metadata.json;
// ui_messages.json and api_conversation_history.json are
// folded into the composite fingerprint but parsed by
// parseKiloLegacySession.
func kiloLegacyParseFile(
	ctx context.Context, src sourceset.SingleFileSource, req parser.ParseRequest,
) ([]parser.ParseResult, []string, error) {
	taskDir := filepath.Dir(src.Path)
	sess, msgs, err := parseKiloLegacySession(
		ctx, taskDir, req.Source.ProjectHint, req.Machine,
	)
	if err != nil {
		return nil, nil, err
	}
	if sess == nil {
		return nil, nil, nil
	}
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

func kiloLegacyProviderCapabilities() parser.Capabilities {
	return parser.Capabilities{
		Source: sourceset.JSONLFileProviderSourceCapabilities(),
		Content: parser.ContentCapabilities{
			FirstMessage:         parser.CapabilitySupported,
			SessionName:          parser.CapabilitySupported,
			Cwd:                  parser.CapabilitySupported,
			Thinking:             parser.CapabilitySupported,
			Model:                parser.CapabilityNotApplicable,
			ToolCalls:            parser.CapabilitySupported,
			ToolResults:          parser.CapabilitySupported,
			ToolResultEvents:     parser.CapabilitySupported,
			Subagents:            parser.CapabilityNotApplicable,
			AggregateUsageEvents: parser.CapabilitySupported,
			Relationships:        parser.CapabilityNotApplicable,
			TerminationStatus:    parser.CapabilitySupported,
			MalformedLineCount:   parser.CapabilityNotApplicable,
		},
	}
}
