package parser

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"go.kenn.io/agentsview/internal/ctxio"
)

// The checkpoint, event log, and metadata describe one session.
func NewReasonixProviderFactory(def AgentDef) ProviderFactory {
	watchSubdirs := append([]string(nil), def.WatchSubdirs...)
	return NewSingleFileProviderFactory(
		def,
		reasonixProviderCapabilities(),
		func(cfg ProviderConfig) singleFileSourceSet {
			return NewSingleFileSourceSet(
				AgentReasonix,
				cfg.Roots,
				WithStreamingFileDiscovery(reasonixDiscoverEach),
				WithFileWatchRoots(
					func(roots []string) []WatchRoot {
						return reasonixWatchRoots(roots, watchSubdirs)
					},
				),
				WithFileChangedPathClassifier(reasonixClassifyPath),
				WithFileLookup(func(_ context.Context, root, rawID string) (singleFileMatch, bool) {
					return reasonixFindFile(root, rawID)
				}),
				WithFileFingerprint(reasonixFingerprintSource),
				WithFileParse(reasonixParseFile),
			)
		},
	)
}

func reasonixDiscoverEach(
	ctx context.Context, root string, yield func(singleFileMatch) error,
) error {
	return streamDirectoryTree(ctx, root, func(path string, entry os.DirEntry) error {
		if !strings.HasSuffix(entry.Name(), ".jsonl") || strings.HasSuffix(entry.Name(), ".events.jsonl") {
			return nil
		}
		if match, ok := reasonixClassifyPath(root, path, false); ok {
			return yield(match)
		}
		return nil
	})
}

func reasonixWatchRoots(roots, watchSubdirs []string) []WatchRoot {
	subdirs := watchSubdirs
	if len(subdirs) == 0 {
		subdirs = []string{""}
	}
	out := make([]WatchRoot, 0, len(roots)*len(subdirs))
	for _, root := range roots {
		for _, sub := range subdirs {
			watchPath := root
			if sub != "" {
				watchPath = filepath.Join(root, sub)
			}
			out = append(out, WatchRoot{
				Path:         watchPath,
				Recursive:    true,
				IncludeGlobs: []string{"*.jsonl", "*.jsonl.meta"},
				DebounceKey:  string(AgentReasonix) + ":" + sub + ":" + watchPath,
			})
		}
	}
	return out
}

// ReasonixCheckpoint maps sidecar notifications, including removals, to the checkpoint.
func ReasonixCheckpoint(path string) (string, bool) {
	if stem, ok := strings.CutSuffix(path, ".events.jsonl"); ok {
		path = stem + ".jsonl"
	} else if strings.HasSuffix(path, ".jsonl.meta") {
		path = strings.TrimSuffix(path, ".meta")
	} else {
		return path, strings.HasSuffix(path, ".jsonl")
	}
	_, err := os.Stat(path)
	return path, err == nil
}

func reasonixClassifyPath(
	root, path string, _ bool,
) (singleFileMatch, bool) {
	path, ok := ReasonixCheckpoint(path)
	if !ok {
		return singleFileMatch{}, false
	}
	rel, ok := relUnder(filepath.Clean(root), filepath.Clean(path))
	if !ok {
		return singleFileMatch{}, false
	}
	project, ok := reasonixLayoutProject(
		strings.Split(rel, string(filepath.Separator)),
	)
	if !ok {
		return singleFileMatch{}, false
	}
	return singleFileMatch{
		Path:        filepath.Clean(path),
		ProjectHint: project,
	}, true
}

func reasonixFindFile(root, rawID string) (singleFileMatch, bool) {
	path := findReasonixSourceFile(root, rawID)
	if path == "" {
		return singleFileMatch{}, false
	}
	return reasonixClassifyPath(root, path, false)
}

// ReasonixSourceStat includes sidecar writes in both sync and provider freshness checks.
func ReasonixSourceStat(path string, info os.FileInfo) (int64, int64) {
	size, mtime := info.Size(), info.ModTime().UnixNano()
	for _, sidecar := range []string{path + ".meta", reasonixEventPath(path)} {
		if stat, err := os.Stat(sidecar); err == nil && !stat.IsDir() {
			size += stat.Size()
			mtime = max(mtime, stat.ModTime().UnixNano())
		}
	}
	return size, mtime
}

func reasonixFingerprintSource(
	ctx context.Context, src singleFileSource,
) (SourceFingerprint, error) {
	info, err := os.Stat(src.Path)
	if err != nil {
		return SourceFingerprint{}, fmt.Errorf("stat %s: %w", src.Path, err)
	}
	if info.IsDir() {
		return SourceFingerprint{}, fmt.Errorf(
			"stat %s: source is a directory", src.Path,
		)
	}
	size, mtime := ReasonixSourceStat(src.Path, info)
	hash, err := hashReasonixSourceFile(ctx, src.Path)
	if err != nil {
		return SourceFingerprint{}, err
	}
	return SourceFingerprint{
		Size:    size,
		MTimeNS: mtime,
		Hash:    hash,
	}, nil
}

func reasonixParseFile(
	ctx context.Context, src singleFileSource, req ParseRequest,
) ([]ParseResult, []string, error) {
	sess, msgs, usageEvents, err := parseReasonixSession(ctx, src.Path, req.Machine)
	if err != nil {
		return nil, nil, err
	}
	if sess == nil {
		return nil, nil, nil
	}
	// Use the discovered project only when metadata did not supply one via
	// workspace_root, matching the legacy processReasonix behavior.
	if req.Source.ProjectHint != "" && sess.Project == "" {
		sess.Project = req.Source.ProjectHint
	}
	// Keep the stored file identity in sync with the composite fingerprint.
	if req.Fingerprint.Size > 0 {
		sess.File.Size = req.Fingerprint.Size
	}
	if req.Fingerprint.MTimeNS > 0 {
		sess.File.Mtime = req.Fingerprint.MTimeNS
	}
	if req.Fingerprint.Hash != "" {
		sess.File.Hash = req.Fingerprint.Hash
	}
	return []ParseResult{{
		Session:     *sess,
		Messages:    msgs,
		UsageEvents: usageEvents,
	}}, nil, nil
}

func hashReasonixSourceFile(ctx context.Context, path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("open %s: %w", path, err)
	}
	defer f.Close()

	h := sha256.New()
	if _, err := io.Copy(h, ctxio.Reader{Context: ctx, Reader: f}); err != nil {
		return "", fmt.Errorf("hash %s: %w", path, err)
	}

	for _, sidecar := range []struct{ path, marker string }{
		{path + ".meta", "\x00reasonix-meta\x00"},
		{reasonixEventPath(path), "\x00reasonix-events\x00"},
	} {
		file, err := os.Open(sidecar.path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return "", err
		}
		defer file.Close()
		_, _ = io.WriteString(h, sidecar.marker)
		if _, err := io.Copy(h, ctxio.Reader{Context: ctx, Reader: file}); err != nil {
			return "", fmt.Errorf("hash %s: %w", sidecar.path, err)
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// reasonixLayoutProject validates a root-relative transcript path against the
// recognized Reasonix layouts and returns the owning project (empty for global,
// archive, and subagent sessions).
func reasonixLayoutProject(parts []string) (string, bool) {
	// Project sessions: projects/{project}/sessions/{id}.jsonl
	if len(parts) == 4 && parts[0] == "projects" && parts[2] == "sessions" &&
		strings.HasSuffix(parts[3], ".jsonl") {
		return parts[1], true
	}
	// Project sessions: projects/{project}/sessions/{id}/{id}.jsonl
	if len(parts) == 5 && parts[0] == "projects" && parts[2] == "sessions" {
		base := strings.TrimSuffix(parts[4], ".jsonl")
		if base != "" && parts[3] == base {
			return parts[1], true
		}
	}
	// Global or archive sessions: sessions/{id}.jsonl or archive/{id}.jsonl
	if len(parts) == 2 {
		if (parts[0] == "sessions" || parts[0] == "archive") &&
			strings.HasSuffix(parts[1], ".jsonl") {
			return "", true
		}
	}
	// Nested global or subagent: sessions/{id}/{id}.jsonl or
	// sessions/subagents/{id}.jsonl
	if len(parts) == 3 {
		base := strings.TrimSuffix(parts[2], ".jsonl")
		if parts[0] == "sessions" && (parts[1] == "subagents" || parts[1] == base) {
			if base != "" {
				return "", true
			}
		}
	}
	return "", false
}

func reasonixProviderCapabilities() Capabilities {
	return Capabilities{
		Source: SourceCapabilities{
			DiscoverSources:      CapabilitySupported,
			StreamingDiscovery:   CapabilitySupported,
			WatchSources:         CapabilitySupported,
			ClassifyChangedPath:  CapabilitySupported,
			FindSource:           CapabilitySupported,
			CompositeFingerprint: CapabilitySupported,
			MultiSessionSource:   CapabilityNotApplicable,
			PerSessionErrors:     CapabilityNotApplicable,
			ExcludedSessions:     CapabilityNotApplicable,
			ForceReplaceOnParse:  CapabilityNotApplicable,
		},
		Content: ContentCapabilities{
			FirstMessage:         CapabilitySupported,
			SessionName:          CapabilitySupported,
			Cwd:                  CapabilitySupported,
			Thinking:             CapabilitySupported,
			ToolCalls:            CapabilitySupported,
			ToolResults:          CapabilitySupported,
			PerMessageTokenUsage: CapabilitySupported,
			Model:                CapabilitySupported,
		},
	}
}
