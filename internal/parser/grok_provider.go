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
	return NewSourceSetFactory(
		def,
		grokProviderCapabilities(),
		func(cfg ProviderConfig) SourceSet {
			return grokSourceSet{NewSingleFileSourceSet(
				AgentGrok,
				cfg.Roots,
				WithStreamingFileDiscovery(grokDiscoverEach),
				WithFileWatchRoots(grokWatchRoots),
				WithFileChangedPathClassifier(grokClassifyPath),
				WithFileLookup(func(_ context.Context, root, rawID string) (singleFileMatch, bool) {
					return grokFindFile(root, rawID)
				}),
				WithFileFingerprint(grokFingerprintSource),
				WithFileParse(grokParseFile),
			)}
		},
	)
}

// grokSourceSet wraps singleFileSourceSet so Grok CLI 2.x agent-host sessions
// (<root>/<id>/meta.json or <root>/agent-host/sessions/<id>/meta.json) take
// precedence over legacy 1.x copies (<root>/<cwd>/<id>/summary.json) sharing
// the same session UUID across configured roots.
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
		if !grokIsAgentHostSourcePath(src.DisplayPath) &&
			grokHasAgentHostSession(s.roots, grokRawIDFromSourcePath(src.DisplayPath)) {
			continue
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
	for _, path := range []string{req.StoredFilePath, req.FingerprintKey} {
		if path == "" {
			continue
		}
		for _, root := range s.roots {
			match, ok := s.cfg.classifyPath(root, path, false)
			if !ok {
				continue
			}
			if !grokIsAgentHostSourcePath(match.Path) {
				rawID := grokRawIDFromSourcePath(match.Path)
				if ahRoot, ahMatch, found := grokFindAgentHostAcrossRoots(s.roots, rawID); found {
					return s.sourceRef(ahRoot, ahMatch), true, nil
				}
			}
			if req.RequireFreshSource && !IsRegularFile(match.Path) {
				continue
			}
			return s.sourceRef(root, match), true, nil
		}
	}
	if req.RawSessionID == "" {
		return SourceRef{}, false, nil
	}
	if ahRoot, ahMatch, found := grokFindAgentHostAcrossRoots(s.roots, req.RawSessionID); found {
		return s.sourceRef(ahRoot, ahMatch), true, nil
	}
	for _, root := range s.roots {
		if err := ctx.Err(); err != nil {
			return SourceRef{}, false, err
		}
		if match, ok := grokFindLegacyFile(root, req.RawSessionID); ok {
			return s.sourceRef(root, match), true, nil
		}
	}
	return SourceRef{}, false, nil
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
		if dirErr != nil {
			return dirErr
		}
		if !isDir {
			return nil
		}
		name := entry.Name()
		entryPath := filepath.Join(root, name)

		// Support a Grok home root (e.g. GROK_DIR=~/.grok) containing
		// agent-host/sessions/<uuid>/meta.json and/or
		// sessions/<encoded-cwd>/<uuid>/summary.json.
		if name == "agent-host" {
			ahSessions := filepath.Join(entryPath, "sessions")
			if info, err := os.Stat(ahSessions); err == nil && info.IsDir() {
				if err := grokDiscoverAgentHostDir(ctx, root, ahSessions, yield); err != nil {
					return err
				}
			}
		}
		if name == "sessions" {
			if err := grokDiscoverLegacyDir(ctx, root, entryPath, yield); err != nil {
				return err
			}
		}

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

func grokDiscoverAgentHostDir(
	ctx context.Context, root, sessionsDir string, yield func(singleFileMatch) error,
) error {
	return streamDirectoryEntries(ctx, sessionsDir, func(session os.DirEntry) error {
		if !IsValidSessionID(session.Name()) {
			return nil
		}
		isSessionDir, sessionErr := streamingDirCandidateOrIncomplete(
			AgentGrok, "Grok agent-host session directory", session, sessionsDir,
		)
		if sessionErr != nil {
			return sessionErr
		}
		if !isSessionDir {
			return nil
		}
		if match, ok := grokStrictAgentHostMatch(
			root, filepath.Join(sessionsDir, session.Name(), "meta.json"),
		); ok {
			return yield(match)
		}
		return nil
	})
}

func grokDiscoverLegacyDir(
	ctx context.Context, root, sessionsDir string, yield func(singleFileMatch) error,
) error {
	return streamDirectoryEntries(ctx, sessionsDir, func(cwd os.DirEntry) error {
		isCwdDir, dirErr := streamingDirCandidateOrIncomplete(
			AgentGrok, "Grok cwd directory", cwd, sessionsDir,
		)
		if dirErr != nil {
			return dirErr
		}
		if !isCwdDir {
			return nil
		}
		return grokDiscoverLegacyCWDDir(
			ctx, root, filepath.Join(sessionsDir, cwd.Name()), yield,
		)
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
				"grok-session-model",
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

	// Grok CLI 2.x under a Grok home root: agent-host/sessions/<id>/<file>.
	if len(parts) == 4 && parts[0] == "agent-host" && parts[1] == "sessions" &&
		IsValidSessionID(parts[2]) && grokAgentHostTrackedFileName(parts[3]) {
		metaPath := filepath.Join(root, "agent-host", "sessions", parts[2], "meta.json")
		if allowMissing {
			return singleFileMatch{Path: metaPath}, true
		}
		return grokStrictAgentHostMatch(root, metaPath)
	}

	// Grok CLI 1.x subagent meta under sessions root or Grok home root.
	if match, ok := grokClassifySubagentMeta(root, path, parts, allowMissing); ok {
		return match, true
	}
	if len(parts) == 6 && parts[0] == "sessions" {
		if match, ok := grokClassifySubagentMeta(
			filepath.Join(root, "sessions"), path, parts[1:], allowMissing,
		); ok {
			return match, true
		}
	}

	// Grok CLI 1.x under a Grok home root: sessions/<cwd>/<id>/<file>.
	if len(parts) == 4 && parts[0] == "sessions" &&
		IsValidSessionID(parts[2]) && grokTrackedFileName(parts[3]) {
		summaryPath := filepath.Join(root, "sessions", parts[1], parts[2], "summary.json")
		if allowMissing {
			return singleFileMatch{
				Path:        summaryPath,
				ProjectHint: parts[1],
			}, true
		}
		return grokStrictMatch(root, summaryPath)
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
	if match, ok := grokStrictAgentHostMatch(
		root, filepath.Join(root, rawID, "meta.json"),
	); ok {
		return match, true
	}
	if match, ok := grokStrictAgentHostMatch(
		root, filepath.Join(root, "agent-host", "sessions", rawID, "meta.json"),
	); ok {
		return match, true
	}
	return singleFileMatch{}, false
}

func grokFindLegacyFile(root, rawID string) (singleFileMatch, bool) {
	if !IsValidSessionID(rawID) {
		return singleFileMatch{}, false
	}
	if match, ok := grokFindLegacyFileInSessionsDir(root, root, rawID); ok {
		return match, true
	}
	sessionsDir := filepath.Join(root, "sessions")
	if info, err := os.Stat(sessionsDir); err == nil && info.IsDir() {
		return grokFindLegacyFileInSessionsDir(root, sessionsDir, rawID)
	}
	return singleFileMatch{}, false
}

func grokFindLegacyFileInSessionsDir(
	root, sessionsDir, rawID string,
) (singleFileMatch, bool) {
	entries, err := os.ReadDir(sessionsDir)
	if err != nil {
		return singleFileMatch{}, false
	}
	for _, entry := range entries {
		if !isDirOrSymlink(entry, sessionsDir) {
			continue
		}
		summaryPath := filepath.Join(sessionsDir, entry.Name(), rawID, "summary.json")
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
	if len(parts) == 4 && parts[0] == "agent-host" && parts[1] == "sessions" &&
		parts[3] == "meta.json" && IsValidSessionID(parts[2]) {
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
	if len(parts) == 4 && parts[0] == "sessions" &&
		parts[3] == "summary.json" && IsValidSessionID(parts[2]) {
		return singleFileMatch{
			Path:        path,
			ProjectHint: parts[1],
		}, true
	}
	return singleFileMatch{}, false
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

func grokAgentHostTrackedFileName(name string) bool {
	switch name {
	case "meta.json", "usage.json", "session.sqlite", "session.sqlite-wal",
		"grok-session-model":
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
	if match, ok := grokFindLegacyFileInSessionsDir(root, root, childID); ok {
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
	if grokIsAgentHostSourcePath(src.Path) {
		return grokFingerprintAgentHostSource(ctx, src)
	}
	return grokFingerprintLegacySource(ctx, src)
}

func grokFingerprintAgentHostSource(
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
	size := info.Size()
	mtime := info.ModTime().UnixNano()
	h := sha256.New()
	if err := addSiblingMetadataFingerprintPart(
		ctx, h, "meta", src.Path, info,
	); err != nil {
		return SourceFingerprint{}, err
	}
	companions := grokAgentHostCompanionFiles(src.Path)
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
		// Opening a WAL-mode SQLite file read-only can materialize a 0-byte
		// -wal file with no frames; treat an empty WAL identically to an
		// absent one so reading session.sqlite does not invalidate its own
		// fingerprint on the next sync.
		if label == "session_sqlite_wal" && companionInfo.Size() == 0 {
			continue
		}
		if err := addSiblingMetadataFingerprintPart(
			ctx, h, label, companion, companionInfo,
		); err != nil {
			// A WAL file can vanish mid-checkpoint between stat and read.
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

func grokFingerprintLegacySource(ctx context.Context, src singleFileSource) (SourceFingerprint, error) {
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

func grokAgentHostCompanionFiles(metaPath string) map[string]string {
	dir := filepath.Dir(metaPath)
	return map[string]string{
		"usage":              filepath.Join(dir, "usage.json"),
		"session_sqlite":     filepath.Join(dir, "session.sqlite"),
		"session_sqlite_wal": filepath.Join(dir, "session.sqlite-wal"),
		"session_model":      filepath.Join(dir, "grok-session-model"),
	}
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
	var (
		result ParseResult
		err    error
	)
	if grokIsAgentHostSourcePath(src.Path) {
		result, err = ParseGrokAgentHostSession(ctx, src.Path, req.Machine)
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
