package parser

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/tidwall/gjson"
)

func newGrokProviderFactory(def AgentDef) ProviderFactory {
	return NewSourceSetFactory(
		def,
		grokProviderCapabilities(),
		func(cfg ProviderConfig) SourceSet {
			roots := cleanJSONLRoots(cfg.Roots)
			return grokSourceSet{NewSingleFileSourceSet(
				AgentGrok,
				cfg.Roots,
				WithStreamingFileDiscovery(grokDiscoverEach),
				WithFileWatchRoots(grokWatchRoots),
				WithFileChangedPathClassifier(grokClassifyPath),
				WithFileLookup(func(_ context.Context, root, rawID string) (singleFileMatch, bool) {
					return grokFindFile(root, rawID)
				}),
				WithFileFingerprint(func(ctx context.Context, src singleFileSource) (SourceFingerprint, error) {
					return grokFingerprintSource(ctx, src, roots)
				}),
				WithFileParse(func(ctx context.Context, src singleFileSource, req ParseRequest) ([]ParseResult, []string, error) {
					return grokParseFile(ctx, src, req, roots)
				}),
			)}
		},
	)
}

// grokSourceSet wraps singleFileSourceSet so Grok CLI 2.x agent-host sessions
// (<root>/<id>/meta.json) take precedence over legacy 1.x copies
// (<root>/<cwd>/<id>/summary.json) sharing the same session UUID across
// configured roots.
type grokSourceSet struct {
	singleFileSourceSet
}

func (s grokSourceSet) Discover(ctx context.Context) ([]SourceRef, error) {
	return collectDiscoveredSources(ctx, s.DiscoverEach)
}

func (s grokSourceSet) DiscoverEach(
	ctx context.Context, yield func(SourceRef) error,
) error {
	for i, root := range s.roots {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := grokDiscoverEach(ctx, root, func(match singleFileMatch) error {
			if match.Path == "" {
				return nil
			}
			rawID := grokRawIDFromSourcePath(match.Path)
			if grokIsAgentHostSourcePath(match.Path) {
				if grokHasAgentHostSession(s.roots[:i], rawID) {
					return nil
				}
			} else if grokHasAgentHostSession(s.roots, rawID) {
				return nil
			}
			return yield(s.sourceRef(root, match))
		}); err != nil {
			return err
		}
	}
	return nil
}

func (s grokSourceSet) SourcesForChangedPath(
	ctx context.Context, req ChangedPathRequest,
) ([]SourceRef, error) {
	sources, err := s.singleFileSourceSet.SourcesForChangedPath(ctx, req)
	if err != nil || len(sources) == 0 {
		return sources, err
	}
	kept := sources[:0]
	for _, src := range sources {
		if !grokIsAgentHostSourcePath(src.DisplayPath) {
			root, match, found := grokFindAgentHostAcrossRoots(s.roots, grokRawIDFromSourcePath(src.DisplayPath))
			if found {
				if filepath.Base(req.Path) == "usage.json" || filepath.Base(req.Path) == "updates.jsonl" {
					kept = append(kept, s.sourceRef(root, match))
				}
				continue
			}
			if filepath.Base(req.Path) == "usage.json" {
				continue
			}
		}
		kept = append(kept, src)
	}
	return kept, nil
}

func (s grokSourceSet) FindSource(
	ctx context.Context, req FindSourceRequest,
) (SourceRef, bool, error) {
	if err := ctx.Err(); err != nil {
		return SourceRef{}, false, err
	}
	if req.RawSessionID != "" {
		if ahRoot, ahMatch, found := grokFindAgentHostAcrossRoots(s.roots, req.RawSessionID); found {
			return s.sourceRef(ahRoot, ahMatch), true, nil
		}
	}
	ref, ok, err := s.singleFileSourceSet.FindSource(ctx, req)
	if err != nil || !ok {
		return ref, ok, err
	}
	if !grokIsAgentHostSourcePath(ref.DisplayPath) {
		if ahRoot, ahMatch, found := grokFindAgentHostAcrossRoots(
			s.roots, grokRawIDFromSourcePath(ref.DisplayPath),
		); found {
			return s.sourceRef(ahRoot, ahMatch), true, nil
		}
	}
	return ref, true, nil
}

// IsGrokAgentHostSourcePath reports whether path is a Grok CLI 2.x agent-host
// session source (anchored by meta.json) rather than a legacy 1.x summary.json.
func IsGrokAgentHostSourcePath(path string) bool {
	return grokIsAgentHostSourcePath(path)
}

func grokIsAgentHostSourcePath(path string) bool {
	return filepath.Base(path) == "meta.json"
}

func grokRawIDFromSourcePath(path string) string {
	return filepath.Base(filepath.Dir(filepath.Clean(path)))
}

func grokHasAgentHostSession(roots []string, rawID string) bool {
	_, _, ok := grokFindAgentHostAcrossRoots(roots, rawID)
	return ok
}

func grokFindAgentHostAcrossRoots(
	roots []string, rawID string,
) (string, singleFileMatch, bool) {
	if !IsValidSessionID(rawID) {
		return "", singleFileMatch{}, false
	}
	for _, root := range roots {
		if match, ok := grokFindAgentHostFile(root, rawID); ok {
			return root, match, true
		}
	}
	return "", singleFileMatch{}, false
}

func grokDiscoverEach(
	ctx context.Context, root string, yield func(singleFileMatch) error,
) error {
	return streamDirectoryEntries(ctx, root, func(entry os.DirEntry) error {
		isDir, dirErr := streamingDirCandidateOrIncomplete(
			AgentGrok, "Grok directory", entry, root,
		)
		if dirErr != nil || !isDir {
			return dirErr
		}
		name := entry.Name()
		entryPath := filepath.Join(root, name)

		// Grok CLI 2.x sessions root: <root>/<session-uuid>/meta.json.
		if IsValidSessionID(name) {
			if match, ok := grokStrictAgentHostMatch(
				root, filepath.Join(entryPath, "meta.json"),
			); ok {
				return yield(match)
			}
		}

		// Grok CLI 1.x sessions root: <root>/<encoded-cwd>/<session-uuid>/summary.json.
		return grokDiscoverLegacyCWDDir(ctx, root, entryPath, yield)
	})
}

func grokDiscoverLegacyCWDDir(
	ctx context.Context, root, cwdRoot string, yield func(singleFileMatch) error,
) error {
	return streamDirectoryEntries(ctx, cwdRoot, func(session os.DirEntry) error {
		if !IsValidSessionID(session.Name()) {
			return nil
		}
		isSessionDir, sessionErr := streamingDirCandidateOrIncomplete(
			AgentGrok, "Grok session directory", session, cwdRoot,
		)
		if sessionErr != nil || !isSessionDir {
			return sessionErr
		}
		if match, ok := grokStrictMatch(
			root, filepath.Join(cwdRoot, session.Name(), "summary.json"),
		); ok {
			return yield(match)
		}
		return nil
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
				"usage.json",
				"session.sqlite",
				"session.sqlite-wal",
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
	if err != nil || rel == "." || rel == ".." ||
		strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return singleFileMatch{}, false
	}
	parts := strings.Split(rel, string(filepath.Separator))

	// Grok CLI 2.x directly under agent-host/sessions root: <id>/<file>.
	if len(parts) == 2 && IsValidSessionID(parts[0]) &&
		grokAgentHostTrackedFileName(parts[1]) {
		metaPath := filepath.Join(root, parts[0], "meta.json")
		if allowMissing {
			return singleFileMatch{Path: metaPath}, true
		}
		return grokStrictAgentHostMatch(root, metaPath)
	}

	// Grok CLI 1.x subagent meta: <cwd>/<parent>/subagents/<child>/meta.json.
	if match, ok := grokClassifySubagentMeta(root, path, parts, allowMissing); ok {
		return match, true
	}

	// Grok CLI 1.x under sessions root: <cwd>/<id>/<file>.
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
	if match, ok := grokFindAgentHostFile(root, rawID); ok {
		return match, true
	}
	return grokFindLegacyFile(root, rawID)
}

func grokFindAgentHostFile(root, rawID string) (singleFileMatch, bool) {
	if !IsValidSessionID(rawID) {
		return singleFileMatch{}, false
	}
	return grokStrictAgentHostMatch(root, filepath.Join(root, rawID, "meta.json"))
}

func grokFindLegacyFile(root, rawID string) (singleFileMatch, bool) {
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

func grokStrictAgentHostMatch(root, path string) (singleFileMatch, bool) {
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return singleFileMatch{}, false
	}
	rel, err := filepath.Rel(root, path)
	if err != nil || rel == "." || rel == ".." ||
		strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return singleFileMatch{}, false
	}
	parts := strings.Split(rel, string(filepath.Separator))
	if len(parts) == 2 && parts[1] == "meta.json" && IsValidSessionID(parts[0]) {
		return singleFileMatch{Path: path}, true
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
	if err != nil || rel == "." || rel == ".." ||
		strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return singleFileMatch{}, false
	}
	parts := strings.Split(rel, string(filepath.Separator))
	if len(parts) == 3 && parts[2] == "summary.json" && IsValidSessionID(parts[1]) {
		return singleFileMatch{
			Path:        path,
			ProjectHint: parts[0],
		}, true
	}
	return singleFileMatch{}, false
}

func grokTrackedFileName(name string) bool {
	switch name {
	case "summary.json", "signals.json", "chat_history.jsonl", "updates.jsonl", "usage.json",
		"prompt_context.json":
		return true
	default:
		return false
	}
}

func grokAgentHostTrackedFileName(name string) bool {
	switch name {
	case "meta.json", "usage.json", "session.sqlite", "session.sqlite-wal":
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
	if match, ok := grokFindLegacyFile(root, childID); ok {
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

type grokCompanionSpec struct {
	label            string
	path             string
	statOnly         bool
	requireWALFrames bool
}

// Migrated sessions keep the original billing records in the legacy store.
// Restrict the lookup to configured roots and the same session UUID.
func grokMigratedDir(ctx context.Context, roots []string, rawID string, meta []byte) string {
	if gjson.GetBytes(meta, "origin").Str != "migrated-from-renderer-cas" {
		return ""
	}
	// Try the recorded workspace first so a normal refresh does not walk
	// the agent-host sessions tree. A resumed workspace may have moved.
	cwd := url.PathEscape(gjson.GetBytes(meta, "workspacePaths.0").Str)
	if cwd != "" && cwd != "." && cwd != ".." {
		for _, root := range roots {
			dir := filepath.Join(root, cwd, rawID)
			if IsRegularFile(filepath.Join(dir, "summary.json")) {
				return dir
			}
		}
	}
	for _, root := range roots {
		if ctx.Err() != nil {
			break
		}
		if legacy, found := grokFindLegacyFile(root, rawID); found {
			return filepath.Dir(legacy.Path)
		}
	}
	return ""
}

func grokFingerprintSource(ctx context.Context, src singleFileSource, roots []string) (SourceFingerprint, error) {
	dir := filepath.Dir(src.Path)
	if grokIsAgentHostSourcePath(src.Path) {
		companions := []grokCompanionSpec{
			{label: "session_sqlite", path: filepath.Join(dir, "session.sqlite"), statOnly: true},
			{label: "session_sqlite_wal", path: filepath.Join(dir, "session.sqlite-wal"), statOnly: true, requireWALFrames: true},
			{label: "usage", path: filepath.Join(dir, "usage.json")},
		}
		meta, err := os.ReadFile(src.Path)
		if err != nil {
			return SourceFingerprint{}, err
		}
		if legacy := grokMigratedDir(ctx, roots, filepath.Base(dir), meta); legacy != "" {
			companions = append(companions,
				grokCompanionSpec{label: "legacy_usage", path: filepath.Join(legacy, "usage.json")},
				grokCompanionSpec{label: "legacy_updates", path: filepath.Join(legacy, "updates.jsonl")},
			)
		}
		return grokFingerprintWithCompanions(ctx, src.Path, "meta", companions)
	}
	companions := []grokCompanionSpec{
		{label: "chat_history", path: filepath.Join(dir, "chat_history.jsonl")},
		{label: "prompt_context", path: filepath.Join(dir, "prompt_context.json")},
		{label: "signals", path: filepath.Join(dir, "signals.json")},
		{label: "updates", path: filepath.Join(dir, "updates.jsonl")},
	}
	if metaPath := grokParentSubagentMetaPath(src.Path); metaPath != "" {
		companions = append(companions, grokCompanionSpec{
			label: "subagent_parent_meta", path: metaPath,
		})
	}
	return grokFingerprintWithCompanions(ctx, src.Path, "summary", companions)
}

func grokFingerprintWithCompanions(
	ctx context.Context,
	primaryPath, primaryLabel string,
	companions []grokCompanionSpec,
) (SourceFingerprint, error) {
	info, err := os.Stat(primaryPath)
	if err != nil {
		return SourceFingerprint{}, fmt.Errorf("stat %s: %w", primaryPath, err)
	}
	if info.IsDir() {
		return SourceFingerprint{}, fmt.Errorf(
			"stat %s: source is a directory", primaryPath,
		)
	}
	size := info.Size()
	mtime := info.ModTime().UnixNano()
	h := sha256.New()
	if err := addSiblingMetadataFingerprintPart(
		ctx, h, primaryLabel, primaryPath, info,
	); err != nil {
		return SourceFingerprint{}, err
	}
	for _, spec := range companions {
		companionInfo, err := siblingMetadataFileInfo(spec.path)
		if err != nil {
			return SourceFingerprint{}, err
		}
		if companionInfo == nil {
			continue
		}
		// Read-only SQLite opens can materialize an empty or header-only WAL;
		// ignore WALs without committed frames so reads never invalidate their
		// own fingerprint on the next sync.
		if spec.requireWALFrames && !SQLiteWALInfoHasFrames(companionInfo) {
			continue
		}
		if spec.statOnly {
			_, _ = fmt.Fprintf(
				h, "%s:%s:%d:%d\n",
				spec.label, filepath.Base(spec.path),
				companionInfo.Size(), companionInfo.ModTime().UnixNano(),
			)
		} else if err := addSiblingMetadataFingerprintPart(
			ctx, h, spec.label, spec.path, companionInfo,
		); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return SourceFingerprint{}, err
		}
		size += companionInfo.Size()
		if ts := companionInfo.ModTime().UnixNano(); ts > mtime {
			mtime = ts
		}
	}
	return SourceFingerprint{
		Size:    size,
		MTimeNS: mtime,
		Hash:    hex.EncodeToString(h.Sum(nil)),
	}, nil
}

func grokParseFile(
	ctx context.Context, src singleFileSource, req ParseRequest, roots []string,
) ([]ParseResult, []string, error) {
	var (
		result ParseResult
		err    error
	)
	if grokIsAgentHostSourcePath(src.Path) {
		result, err = ParseGrokAgentHostSession(ctx, src.Path, req.Machine, roots...)
	} else {
		result, err = ParseGrokSummary(ctx, src.Path, req.Source.ProjectHint, req.Machine)
	}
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
