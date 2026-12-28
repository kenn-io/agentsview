// ABOUTME: Provider for Poolside Agent CLI (`pool`) trajectory NDJSON files.
// ABOUTME: Discovers trajectories under <root>/trajectories/, watches for
// ABOUTME: changes, and fingerprints composite trajectory + session metadata.
package poolside

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/sourceset"
)

// NewProviderFactory creates a provider factory for Poolside Agent CLI.
// Poolside Agent CLI stores sessions as trajectory NDJSON files under
// <root>/trajectories/ with pattern trajectory-<type>_<uuid>.ndjson.
func NewProviderFactory(def parser.AgentDef) parser.ProviderFactory {
	return sourceset.NewSingleFileProviderFactory(
		def,
		poolsideProviderCapabilities(),
		func(cfg parser.ProviderConfig) sourceset.SingleFileSourceSet {
			return sourceset.NewSingleFileSourceSet(
				def.Type,
				cfg.Roots,
				sourceset.WithStreamingFileDiscovery(poolsideDiscoverEach),
				sourceset.WithFileWatchRoots(poolsideWatchRoots),
				sourceset.WithFileChangedPathClassifier(
					func(root, path string, allowMissing bool) (sourceset.SingleFileMatch, bool) {
						return poolsideClassifyPath(root, path, allowMissing)
					},
				),
				sourceset.WithFileLookup(func(_ context.Context, root, rawID string) (sourceset.SingleFileMatch, bool) {
					return poolsideFindFile(root, rawID)
				}),
				sourceset.WithFileFingerprint(func(_ context.Context, src sourceset.SingleFileSource) (parser.SourceFingerprint, error) {
					return poolsideFingerprintSource(src.Path)
				}),
				sourceset.WithFileParse(func(ctx context.Context, src sourceset.SingleFileSource, req parser.ParseRequest) ([]parser.ParseResult, []string, error) {
					return poolsideParseFile(ctx, src, req)
				}),
			)
		},
	)
}

// poolsideTrajectoriesDir resolves the trajectories directory from a
// provider root. The root may be either the application-data directory
// (e.g. ~/.local/state/poolside) or the trajectories/ subdirectory
// itself (e.g. when passed by remote sync). When the root already
// ends with a "trajectories" path component, it is returned as-is;
// otherwise <root>/trajectories is appended.
func poolsideTrajectoriesDir(root string) string {
	clean := filepath.Clean(root)
	if filepath.Base(clean) == "trajectories" {
		return clean
	}
	return filepath.Join(clean, "trajectories")
}

// poolsideDiscoverEach finds all trajectory NDJSON files under a root
// using streaming discovery. root may be the application-data
// directory or the trajectories/ subdirectory itself.
func poolsideDiscoverEach(
	ctx context.Context, root string, yield func(sourceset.SingleFileMatch) error,
) error {
	trajectoriesDir := poolsideTrajectoriesDir(root)
	return parser.StreamDirectoryEntries(ctx, trajectoriesDir, func(entry os.DirEntry) error {
		if entry.IsDir() {
			return nil
		}
		name := entry.Name()
		if !strings.HasPrefix(name, "trajectory-") || !strings.HasSuffix(name, ".ndjson") {
			return nil
		}
		path := filepath.Join(trajectoriesDir, name)
		return yield(sourceset.SingleFileMatch{Path: path})
	})
}

// poolsideWatchRoots creates watch plans for each root.
// Watches the trajectories/ subdirectory for .ndjson changes.
func poolsideWatchRoots(roots []string) []parser.WatchRoot {
	out := make([]parser.WatchRoot, 0, len(roots))
	for _, root := range roots {
		trajectoriesDir := poolsideTrajectoriesDir(root)
		out = append(out, parser.WatchRoot{
			Path:         trajectoriesDir,
			Recursive:    false,
			IncludeGlobs: []string{"*.ndjson"},
			DebounceKey:  "poolside:trajectories:" + root,
		})
	}
	return out
}

// poolsideClassifyPath maps a changed trajectory file path back to its source.
func poolsideClassifyPath(
	root, path string, allowMissing bool,
) (sourceset.SingleFileMatch, bool) {
	root = filepath.Clean(root)
	path = filepath.Clean(path)

	trajectoriesDir := poolsideTrajectoriesDir(root)
	rel, err := filepath.Rel(trajectoriesDir, path)
	if err != nil || strings.HasPrefix(rel, "..") {
		return sourceset.SingleFileMatch{}, false
	}

	// Must be a direct child of trajectories/.
	if strings.Contains(rel, string(filepath.Separator)) {
		return sourceset.SingleFileMatch{}, false
	}

	name := filepath.Base(rel)
	if !strings.HasPrefix(name, "trajectory-") || !strings.HasSuffix(name, ".ndjson") {
		return sourceset.SingleFileMatch{}, false
	}

	if allowMissing {
		return sourceset.SingleFileMatch{Path: path}, true
	}

	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return sourceset.SingleFileMatch{}, false
	}
	return sourceset.SingleFileMatch{Path: path}, true
}

// poolsideFindFile finds a trajectory file by raw ID under the root.
// The raw ID is the part after "poolside:" prefix (e.g. "standalone_<uuid>").
func poolsideFindFile(root, rawID string) (sourceset.SingleFileMatch, bool) {
	trajectoriesDir := poolsideTrajectoriesDir(root)
	path := filepath.Join(trajectoriesDir, "trajectory-"+rawID+".ndjson")
	if info, err := os.Stat(path); err == nil && !info.IsDir() {
		return sourceset.SingleFileMatch{Path: path}, true
	}
	return sourceset.SingleFileMatch{}, false
}

// poolsideFingerprintSource computes a fingerprint for a trajectory file.
// It performs only a stat for size/mtime — the expensive content hash is
// deferred to parse time. The engine's skip cache uses MTimeNS for
// freshness, so an empty Hash is sufficient for the sync hot path.
func poolsideFingerprintSource(sourcePath string) (parser.SourceFingerprint, error) {
	info, err := os.Stat(sourcePath)
	if err != nil {
		return parser.SourceFingerprint{}, fmt.Errorf("stat trajectory file: %w", err)
	}
	return parser.SourceFingerprint{
		Size:    info.Size(),
		MTimeNS: info.ModTime().UnixNano(),
	}, nil
}

// poolsideParseFile parses a single Poolside trajectory file.
func poolsideParseFile(
	ctx context.Context, src sourceset.SingleFileSource, req parser.ParseRequest,
) ([]parser.ParseResult, []string, error) {
	sess, msgs, usageEvents, err := parsePoolsideSession(
		ctx, src.Path, req.Source.ProjectHint, req.Machine,
	)
	if err != nil {
		return nil, nil, err
	}
	if sess == nil {
		return nil, nil, nil
	}

	// Apply fingerprint metadata. The fingerprint provides size/mtime
	// from stat; compute the content hash here since the fingerprint
	// intentionally defers it for sync hot-path performance.
	if req.Fingerprint.Size > 0 {
		sess.File.Size = req.Fingerprint.Size
	}
	if req.Fingerprint.MTimeNS > 0 {
		sess.File.Mtime = req.Fingerprint.MTimeNS
	}
	if req.Fingerprint.Hash != "" {
		sess.File.Hash = req.Fingerprint.Hash
	} else {
		hash, _, _, err := hashPoolsideSourceFile(src.Path)
		if err == nil {
			sess.File.Hash = hash
		}
	}

	return []parser.ParseResult{{
		Session:     *sess,
		Messages:    msgs,
		UsageEvents: usageEvents,
	}}, nil, nil
}

// poolsideProviderCapabilities declares what the poolside provider supports.
func poolsideProviderCapabilities() parser.Capabilities {
	return parser.Capabilities{
		Source: parser.SourceCapabilities{
			DiscoverSources:      parser.CapabilitySupported,
			WatchSources:         parser.CapabilitySupported,
			ClassifyChangedPath:  parser.CapabilitySupported,
			FindSource:           parser.CapabilitySupported,
			CompositeFingerprint: parser.CapabilitySupported,
			MultiSessionSource:   parser.CapabilityNotApplicable,
			PerSessionErrors:     parser.CapabilityNotApplicable,
			ExcludedSessions:     parser.CapabilityNotApplicable,
			ForceReplaceOnParse:  parser.CapabilityNotApplicable,
		},
		Content: parser.ContentCapabilities{
			FirstMessage:         parser.CapabilitySupported,
			SessionName:          parser.CapabilitySupported,
			Cwd:                  parser.CapabilitySupported,
			Model:                parser.CapabilitySupported,
			Thinking:             parser.CapabilitySupported,
			ToolCalls:            parser.CapabilitySupported,
			ToolResults:          parser.CapabilitySupported,
			AggregateUsageEvents: parser.CapabilitySupported,
			TerminationStatus:    parser.CapabilitySupported,
		},
	}
}
