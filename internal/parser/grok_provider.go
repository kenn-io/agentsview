package parser

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

func newGrokProviderFactory(def AgentDef) ProviderFactory {
	return NewSingleFileProviderFactory(
		def,
		grokProviderCapabilities(),
		func(cfg ProviderConfig) singleFileSourceSet {
			return NewSingleFileSourceSet(
				AgentGrok,
				cfg.Roots,
				WithStreamingFileDiscovery(grokDiscoverEach),
				WithFileWatchRoots(grokWatchRoots),
				WithFileChangedPathClassifier(grokClassifyPath),
				WithFileLookup(func(_ context.Context, root, rawID string) (singleFileMatch, bool) {
					return grokFindFile(root, rawID)
				}),
				WithFileFingerprint(grokFingerprintSource),
				WithFileContentPaths(func(path string) []string {
					var paths []string
					for _, companion := range grokCompanionFiles(path) {
						paths = append(paths, companion)
					}
					if meta := grokParentSubagentMetaPath(path); meta != "" {
						paths = append(paths, meta)
					}
					return paths
				}),
				WithFileContentExcluded(func(ctx context.Context, path string, matches func(string) bool) (bool, error) {
					dir := filepath.Dir(path)
					updates, err := parseGrokUpdateTimestampAnchors(ctx, filepath.Join(dir, "updates.jsonl"))
					if errors.Is(err, os.ErrNotExist) {
						return false, nil
					}
					if err != nil {
						return false, err
					}
					for _, checkpoint := range updates.checkpoints {
						rel := filepath.FromSlash(strings.TrimSpace(checkpoint.file))
						if rel != "" && filepath.IsLocal(rel) && matches(filepath.Join(dir, rel)) {
							return true, nil
						}
					}
					return false, nil
				}),
				WithFileParse(grokParseFile),
			)
		},
	)
}

func grokDiscoverEach(
	ctx context.Context, root string, yield func(singleFileMatch) error,
) error {
	return streamDirectoryEntries(ctx, root, func(cwd os.DirEntry) error {
		isCwdDir, dirErr := streamingDirCandidateOrIncomplete(
			AgentGrok, "Grok cwd directory", cwd, root,
		)
		if dirErr != nil {
			return dirErr
		}
		if !isCwdDir {
			return nil
		}
		cwdRoot := filepath.Join(root, cwd.Name())
		return streamDirectoryEntries(ctx, cwdRoot, func(session os.DirEntry) error {
			if !IsValidSessionID(session.Name()) {
				return nil
			}
			isSessionDir, sessionErr := streamingDirCandidateOrIncomplete(
				AgentGrok, "Grok session directory", session, cwdRoot,
			)
			if sessionErr != nil {
				return sessionErr
			}
			if !isSessionDir {
				return nil
			}
			if match, ok := grokStrictMatch(
				root, filepath.Join(cwdRoot, session.Name(), "summary.json"),
			); ok {
				return yield(match)
			}
			return nil
		})
	})
}

func grokWatchRoots(roots []string) []WatchRoot {
	out := make([]WatchRoot, 0, len(roots))
	for _, root := range roots {
		out = append(out, WatchRoot{
			Path:      root,
			Recursive: true,
			IncludeGlobs: []string{
				"summary.json",
				"signals.json",
				"chat_history.jsonl",
				"updates.jsonl",
				"prompt_context.json",
				"meta.json",
			},
			DebounceKey: string(AgentGrok) + ":sessions:" + root,
		})
	}
	return out
}

func grokClassifyPath(
	root, path string, allowMissing bool,
) (singleFileMatch, bool) {
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return singleFileMatch{}, false
	}
	parts := strings.Split(rel, string(filepath.Separator))
	if match, ok := grokClassifySubagentMeta(root, path, parts, allowMissing); ok {
		return match, true
	}
	if len(parts) != 3 || !IsValidSessionID(parts[1]) ||
		!grokTrackedFileName(parts[2]) {
		return singleFileMatch{}, false
	}
	summaryPath := filepath.Join(root, parts[0], parts[1], "summary.json")
	if allowMissing {
		return singleFileMatch{
			Path:        summaryPath,
			ProjectHint: parts[0],
		}, true
	}
	return grokStrictMatch(root, summaryPath)
}

func grokFindFile(root, rawID string) (singleFileMatch, bool) {
	if !IsValidSessionID(rawID) {
		return singleFileMatch{}, false
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return singleFileMatch{}, false
	}
	for _, entry := range entries {
		if !isDirOrSymlink(entry, root) {
			continue
		}
		summaryPath := filepath.Join(root, entry.Name(), rawID, "summary.json")
		if match, ok := grokStrictMatch(root, summaryPath); ok {
			return match, true
		}
	}
	return singleFileMatch{}, false
}

func grokStrictMatch(root, path string) (singleFileMatch, bool) {
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return singleFileMatch{}, false
	}
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return singleFileMatch{}, false
	}
	parts := strings.Split(rel, string(filepath.Separator))
	if len(parts) != 3 || parts[2] != "summary.json" ||
		!IsValidSessionID(parts[1]) {
		return singleFileMatch{}, false
	}
	return singleFileMatch{
		Path:        path,
		ProjectHint: parts[0],
	}, true
}

func grokTrackedFileName(name string) bool {
	switch name {
	case "summary.json", "signals.json", "chat_history.jsonl", "updates.jsonl",
		"prompt_context.json":
		return true
	default:
		return false
	}
}

func grokClassifySubagentMeta(
	root, path string, parts []string, allowMissing bool,
) (singleFileMatch, bool) {
	if len(parts) != 5 || parts[2] != "subagents" || parts[4] != "meta.json" {
		return singleFileMatch{}, false
	}
	if !IsValidSessionID(parts[1]) || !IsValidSessionID(parts[3]) {
		return singleFileMatch{}, false
	}
	childID := parts[3]
	if _, child, ok := readGrokSubagentMeta(path); ok && child != "" {
		childID = child
	}
	summaryPath := filepath.Join(root, parts[0], childID, "summary.json")
	if match, ok := grokStrictMatch(root, summaryPath); ok {
		return match, true
	}
	if match, ok := grokFindFile(root, childID); ok {
		return match, true
	}
	if allowMissing {
		return singleFileMatch{
			Path:        summaryPath,
			ProjectHint: parts[0],
		}, true
	}
	return singleFileMatch{}, false
}

func grokFingerprintSource(ctx context.Context, src singleFileSource) (SourceFingerprint, error) {
	info, err := os.Stat(src.Path)
	if err != nil {
		return SourceFingerprint{}, fmt.Errorf("stat %s: %w", src.Path, err)
	}
	if info.IsDir() {
		return SourceFingerprint{}, fmt.Errorf(
			"stat %s: source is a directory", src.Path,
		)
	}
	size := info.Size()
	mtime := info.ModTime().UnixNano()
	h := sha256.New()
	if err := addSiblingMetadataFingerprintPart(
		ctx, h, "summary", src.Path, info,
	); err != nil {
		return SourceFingerprint{}, err
	}
	companions := grokCompanionFiles(src.Path)
	labels := make([]string, 0, len(companions))
	for label := range companions {
		labels = append(labels, label)
	}
	sort.Strings(labels)
	for _, label := range labels {
		companion := companions[label]
		companionInfo, err := siblingMetadataFileInfo(companion)
		if err != nil {
			return SourceFingerprint{}, err
		}
		if companionInfo == nil {
			continue
		}
		size += companionInfo.Size()
		if ts := companionInfo.ModTime().UnixNano(); ts > mtime {
			mtime = ts
		}
		if err := addSiblingMetadataFingerprintPart(
			ctx, h, label, companion, companionInfo,
		); err != nil {
			return SourceFingerprint{}, err
		}
	}
	if metaPath := grokParentSubagentMetaPath(src.Path); metaPath != "" {
		metaInfo, err := siblingMetadataFileInfo(metaPath)
		if err != nil {
			return SourceFingerprint{}, err
		}
		if metaInfo != nil {
			size += metaInfo.Size()
			if ts := metaInfo.ModTime().UnixNano(); ts > mtime {
				mtime = ts
			}
			if err := addSiblingMetadataFingerprintPart(
				ctx, h, "subagent_parent_meta", metaPath, metaInfo,
			); err != nil {
				return SourceFingerprint{}, err
			}
		}
	}
	return SourceFingerprint{
		Size:    size,
		MTimeNS: mtime,
		Hash:    hex.EncodeToString(h.Sum(nil)),
	}, nil
}

func grokCompanionFiles(summaryPath string) map[string]string {
	dir := filepath.Dir(summaryPath)
	return map[string]string{
		"signals":        filepath.Join(dir, "signals.json"),
		"chat_history":   filepath.Join(dir, "chat_history.jsonl"),
		"updates":        filepath.Join(dir, "updates.jsonl"),
		"prompt_context": filepath.Join(dir, "prompt_context.json"),
	}
}

func grokParseFile(
	ctx context.Context, src singleFileSource, req ParseRequest,
) ([]ParseResult, []string, error) {
	result, err := ParseGrokSummary(ctx, src.Path, req.Source.ProjectHint, req.Machine)
	if err != nil {
		return nil, nil, err
	}
	if req.Fingerprint.Size > 0 {
		result.Session.File.Size = req.Fingerprint.Size
	}
	if req.Fingerprint.MTimeNS > 0 {
		result.Session.File.Mtime = req.Fingerprint.MTimeNS
	}
	if req.Fingerprint.Hash != "" {
		result.Session.File.Hash = req.Fingerprint.Hash
	}
	return []ParseResult{result}, nil, nil
}

func grokProviderCapabilities() Capabilities {
	return Capabilities{
		Source: jsonlFileProviderSourceCapabilities(),
		Sync: ProviderSyncSemantics{
			FingerprintHashInCacheKey:           true,
			FingerprintHashRequiredForFreshness: true,
		},
		Content: ContentCapabilities{
			FirstMessage:         CapabilitySupported,
			SessionName:          CapabilitySupported,
			ToolResultEvents:     CapabilitySupported,
			TerminationStatus:    CapabilityNotApplicable,
			MalformedLineCount:   CapabilityNotApplicable,
			AggregateUsageEvents: CapabilitySupported,
		},
	}
}
