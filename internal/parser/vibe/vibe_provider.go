package vibe

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/sourceset"
)

// Vibe stores each session in <root>/session_<YYYYMMDD>_<HHMMSS>_<uuid>/, with a
// messages.jsonl transcript and a sibling meta.json. It is a single-file
// provider: one transcript parses into one session, with a composite fingerprint
// folding in meta.json and a fallback-ID exclusion when meta.json later supplies
// a different session_id.
func NewProviderFactory(def parser.AgentDef) parser.ProviderFactory {
	return vibeProviderFactory{sourceset.NewSourceSetFactory(
		def,
		vibeProviderCapabilities(),
		func(cfg parser.ProviderConfig) sourceset.SourceSet {
			return vibeSourceSet{sourceset.NewSingleFileSourceSet(
				parser.AgentVibe,
				cfg.Roots,
				sourceset.WithStreamingFileDiscovery(vibeDiscoverEach),
				sourceset.WithFileWatchRoots(vibeWatchRoots),
				sourceset.WithFileChangedPathClassifier(vibeClassifyPath),
				sourceset.WithFileLookup(func(_ context.Context, root, rawID string) (sourceset.SingleFileMatch, bool) {
					return vibeFindFile(root, rawID)
				}),
				sourceset.WithFileFingerprint(vibeFingerprintSource),
				sourceset.WithFileParse(vibeParseFile),
			)}
		},
	)}
}

type vibeProviderFactory struct{ parser.ProviderFactory }

func (f vibeProviderFactory) NewProvider(cfg parser.ProviderConfig) parser.Provider {
	return &vibeProvider{f.ProviderFactory.NewProvider(cfg).(*sourceset.SourceSetProvider)}
}

type vibeProvider struct{ *sourceset.SourceSetProvider }

func (p *vibeProvider) ParseSourceSize(ctx context.Context, source parser.SourceRef) (int64, error) {
	src, ok := p.Sources.(vibeSourceSet).SourceFromRef(source)
	if !ok {
		return 0, errors.New("vibe source path unavailable")
	}
	sessionDir := filepath.Dir(src.Path)
	paths := []string{src.Path, filepath.Join(sessionDir, "meta.json")}
	if _, unified := VibeUnifiedSessionID(src.Path); unified {
		var err error
		if paths, err = vibeUnifiedParseInputs(sessionDir); err != nil {
			return 0, err
		}
	}
	var size int64
	for _, path := range paths {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		info, err := os.Stat(path)
		if errors.Is(err, os.ErrNotExist) && path != src.Path {
			continue
		}
		if err != nil {
			return 0, err
		}
		size += info.Size()
	}
	return size, nil
}

type vibeSourceSet struct{ sourceset.SingleFileSourceSet }

func (s vibeSourceSet) ComputeMultiFileStatHash(path string) uint64 {
	var paths []string
	if vibeIsUnifiedAnchor(path) {
		var err error
		paths, err = vibeUnifiedParseInputs(filepath.Dir(path))
		if err != nil || len(paths) == 0 {
			return 0
		}
	} else {
		metaPath := vibeMetaPath(path)
		paths = []string{path, metaPath}
		subDir := filepath.Dir(path)
		if filepath.Base(filepath.Dir(subDir)) == "agents" {
			parentMetaPath := filepath.Join(filepath.Dir(filepath.Dir(subDir)), "meta.json")
			paths = append(paths, parentMetaPath)
		}
	}
	for _, p := range paths {
		if info, err := os.Lstat(p); err == nil && !info.Mode().IsRegular() {
			return 0
		}
	}
	return parser.FileStatTupleDigest(0x56, paths...)
}

func (s vibeSourceSet) SourcesForChangedPath(
	ctx context.Context,
	req parser.ChangedPathRequest,
) ([]parser.SourceRef, error) {
	sources, err := s.SingleFileSourceSet.SourcesForChangedPath(ctx, req)
	if err != nil {
		return nil, err
	}
	if filepath.Base(filepath.Clean(req.Path)) != "meta.json" {
		return sources, nil
	}
	// When a parent session's meta.json updates — including before the parent's
	// own messages.jsonl exists — also emit its nested subagents under
	// <parent>/agents/<subagent>/messages.jsonl so inherited parent ID and cwd
	// stay fresh.
	seen := make(map[string]struct{}, len(sources))
	for _, src := range sources {
		seen[src.Key] = struct{}{}
	}
	var extra []parser.SourceRef
	appendSubagents := func(root, parentDir string) {
		agentsDir := filepath.Join(parentDir, "agents")
		entries, readErr := os.ReadDir(agentsDir)
		if readErr != nil {
			return
		}
		for _, entry := range entries {
			if !parser.IsDirOrSymlink(entry, agentsDir) || !isVibeSubagentDirName(entry.Name()) {
				continue
			}
			subPath := filepath.Join(agentsDir, entry.Name(), "messages.jsonl")
			if match, ok := vibeStrictMatch(root, subPath); ok {
				ref := s.SourceRef(root, match)
				if _, dup := seen[ref.Key]; !dup {
					seen[ref.Key] = struct{}{}
					extra = append(extra, ref)
				}
			}
		}
	}
	for _, src := range sources {
		fileSrc, ok := s.SourceFromRef(src)
		if !ok || filepath.Base(fileSrc.Path) != "messages.jsonl" {
			continue
		}
		parentDir := filepath.Dir(fileSrc.Path)
		if filepath.Base(filepath.Dir(parentDir)) == "agents" {
			continue
		}
		appendSubagents(fileSrc.Root, parentDir)
	}
	for _, root := range s.Roots {
		rel, ok := vibeRelPath(root, req.Path)
		if !ok {
			continue
		}
		parts := strings.Split(rel, string(filepath.Separator))
		if len(parts) == 2 && isVibeSessionDirName(parts[0]) && parts[1] == "meta.json" {
			appendSubagents(root, filepath.Join(filepath.Clean(root), parts[0]))
		}
	}
	return append(sources, extra...), nil
}

// Within a unified session directory only CURRENT, meta.json, and journal
// segments change a parse; generation documents and chunks are immutable
// once CURRENT names them. Session leases live under active/.
var vibeNonDataPath = regexp.MustCompile(`^(unified/[^/]+/.+|active(/.*)?)$`)

func (s vibeSourceSet) ChangedPathRelevance(ctx context.Context, req parser.ChangedPathRequest) (parser.ChangedPathRelevance, error) {
	if err := ctx.Err(); err != nil {
		return parser.ChangedPathUnclassified, err
	}
	for _, root := range s.Roots {
		rel, ok := vibeRelPath(root, req.Path)
		if !ok {
			continue
		}
		if _, ok := vibeClassifyPath(root, req.Path, true); ok {
			return parser.ChangedPathDataBearing, nil
		}
		if vibeNonDataPath.MatchString(filepath.ToSlash(rel)) {
			return parser.ChangedPathNonData, nil
		}
	}
	return parser.ChangedPathUnclassified, nil
}

func vibeDiscoverEach(
	ctx context.Context, root string, yield func(sourceset.SingleFileMatch) error,
) error {
	if err := parser.StreamDirectoryEntries(ctx, root, func(entry os.DirEntry) error {
		if !isVibeSessionDirName(entry.Name()) {
			return nil
		}
		isSessionDir, dirErr := parser.StreamingDirCandidateOrIncomplete(
			parser.AgentVibe, "Vibe session directory", entry, root,
		)
		if dirErr != nil {
			return dirErr
		}
		if !isSessionDir {
			return nil
		}
		path := filepath.Join(root, entry.Name(), "messages.jsonl")
		if match, ok := vibeStrictMatch(root, path); ok {
			if err := yield(match); err != nil {
				return err
			}
		}
		agentsDir := filepath.Join(root, entry.Name(), "agents")
		return parser.StreamDirectoryEntries(ctx, agentsDir, func(sub os.DirEntry) error {
			if !isVibeSubagentDirName(sub.Name()) {
				return nil
			}
			isSubDir, subErr := parser.StreamingDirCandidateOrIncomplete(
				parser.AgentVibe, "Vibe subagent directory", sub, agentsDir,
			)
			if subErr != nil {
				return subErr
			}
			if !isSubDir {
				return nil
			}
			subPath := filepath.Join(agentsDir, sub.Name(), "messages.jsonl")
			if match, ok := vibeStrictMatch(root, subPath); ok {
				return yield(match)
			}
			return nil
		})
	}); err != nil {
		return err
	}

	unifiedDir := filepath.Join(root, "unified")
	return parser.StreamDirectoryEntries(ctx, unifiedDir, func(entry os.DirEntry) error {
		isSessionDir, dirErr := parser.StreamingDirCandidateOrIncomplete(
			parser.AgentVibe, "Vibe unified session directory", entry, unifiedDir,
		)
		if dirErr != nil {
			return dirErr
		}
		if !isSessionDir {
			return nil
		}
		anchor := filepath.Join(unifiedDir, entry.Name(), "CURRENT")
		if !isVibeMessagesFile(anchor) {
			return nil
		}
		return yield(sourceset.SingleFileMatch{Path: anchor, ProjectHint: entry.Name()})
	})
}

func vibeWatchRoots(roots []string) []parser.WatchRoot {
	out := make([]parser.WatchRoot, 0, len(roots))
	for _, root := range roots {
		out = append(out, parser.WatchRoot{
			Path:      root,
			Recursive: true,
			IncludeGlobs: []string{
				"messages.jsonl", "meta.json", "CURRENT", "[0-9]*.jsonl",
			},
			DebounceKey: string(parser.AgentVibe) + ":sessions:" + root,
		})
	}
	return out
}

// vibeClassifyPath maps a messages.jsonl or meta.json event path to its session
// transcript. Under allowMissing a transcript that does not (yet) exist still
// classifies via the session directory name, so a metadata-only event or a
// deletion still resolves.
func vibeClassifyPath(
	root, path string, allowMissing bool,
) (sourceset.SingleFileMatch, bool) {
	rel, ok := vibeRelPath(root, path)
	if !ok {
		return sourceset.SingleFileMatch{}, false
	}
	if sessionDir, ok := vibeUnifiedSessionDirFromRel(rel, root); ok {
		anchor := filepath.Join(sessionDir, "CURRENT")
		if !isVibeMessagesFile(anchor) && !allowMissing {
			return sourceset.SingleFileMatch{}, false
		}
		return sourceset.SingleFileMatch{
			Path: anchor, ProjectHint: filepath.Base(sessionDir),
		}, true
	}
	parts := strings.Split(rel, string(filepath.Separator))
	if len(parts) == 4 && isVibeSessionDirName(parts[0]) && parts[1] == "agents" && isVibeSubagentDirName(parts[2]) {
		messagesPath := filepath.Join(filepath.Clean(root), parts[0], "agents", parts[2], "messages.jsonl")
		switch parts[3] {
		case "messages.jsonl":
			if allowMissing {
				return sourceset.SingleFileMatch{Path: messagesPath, ProjectHint: parts[2]}, true
			}
			return vibeStrictMatch(root, messagesPath)
		case "meta.json":
			if allowMissing && !isVibeMessagesFile(messagesPath) {
				return sourceset.SingleFileMatch{Path: messagesPath, ProjectHint: parts[2]}, true
			}
			return vibeStrictMatch(root, messagesPath)
		default:
			return sourceset.SingleFileMatch{}, false
		}
	}
	if len(parts) != 2 || !isVibeSessionDirName(parts[0]) {
		return sourceset.SingleFileMatch{}, false
	}
	messagesPath := filepath.Join(filepath.Clean(root), parts[0], "messages.jsonl")
	switch parts[1] {
	case "messages.jsonl":
		if allowMissing {
			return vibeMatchFromSessionDir(parts[0], messagesPath)
		}
		return vibeStrictMatch(root, messagesPath)
	case "meta.json":
		if allowMissing && !isVibeMessagesFile(messagesPath) {
			return vibeMatchFromSessionDir(parts[0], messagesPath)
		}
		return vibeStrictMatch(root, messagesPath)
	default:
		return sourceset.SingleFileMatch{}, false
	}
}

// vibeStrictMatch requires the messages.jsonl to exist as a regular file under a
// session directory (or <session>/agents/<subagent>/) before classifying it.
func vibeStrictMatch(root, path string) (sourceset.SingleFileMatch, bool) {
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	if !isVibeMessagesFile(path) {
		return sourceset.SingleFileMatch{}, false
	}
	rel, ok := vibeRelPath(root, path)
	if !ok {
		return sourceset.SingleFileMatch{}, false
	}
	parts := strings.Split(rel, string(filepath.Separator))
	if len(parts) == 4 && isVibeSessionDirName(parts[0]) && parts[1] == "agents" &&
		isVibeSubagentDirName(parts[2]) && parts[3] == "messages.jsonl" {
		return sourceset.SingleFileMatch{Path: path, ProjectHint: parts[2]}, true
	}
	if len(parts) != 2 || !isVibeSessionDirName(parts[0]) ||
		parts[1] != "messages.jsonl" {
		return sourceset.SingleFileMatch{}, false
	}
	return vibeMatchFromSessionDir(parts[0], path)
}

func isVibeSubagentDirName(name string) bool {
	return name != "" && !strings.HasPrefix(name, ".") && parser.IsSafeSinglePathComponent(name)
}

func vibeMatchFromSessionDir(sessionDir, path string) (sourceset.SingleFileMatch, bool) {
	if !isVibeSessionDirName(sessionDir) {
		return sourceset.SingleFileMatch{}, false
	}
	return sourceset.SingleFileMatch{Path: path, ProjectHint: sessionDir}, true
}

func vibeFindFile(root, rawID string) (sourceset.SingleFileMatch, bool) {
	path := findVibeSourceFile(root, rawID)
	if path == "" {
		return sourceset.SingleFileMatch{}, false
	}
	return vibeClassifyPath(root, path, false)
}

// findVibeSourceFile locates a Vibe session by ID under root. Unified session
// directories are named by their session ID, so a direct anchor path is tried
// first. Legacy sessions are resolved through meta.json.
func findVibeSourceFile(root, sessionID string) string {
	if !parser.IsSafeSinglePathComponent(sessionID) {
		return ""
	}
	anchor := filepath.Join(root, "unified", sessionID, "CURRENT")
	if isVibeMessagesFile(anchor) {
		return anchor
	}
	if messagesPath := filepath.Join(
		root, sessionID, "messages.jsonl",
	); isVibeMessagesFile(messagesPath) {
		return messagesPath
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return ""
	}
	for _, entry := range entries {
		if !parser.IsDirOrSymlink(entry, root) ||
			!strings.HasPrefix(entry.Name(), "session_") {
			continue
		}
		messagesPath := filepath.Join(root, entry.Name(), "messages.jsonl")
		if isVibeMessagesFile(messagesPath) {
			metaPath := filepath.Join(root, entry.Name(), "meta.json")
			if meta, err := parseVibeMetadata(metaPath); err == nil &&
				meta.SessionID == sessionID {
				return messagesPath
			}
		}
		agentsDir := filepath.Join(root, entry.Name(), "agents")
		subEntries, err := os.ReadDir(agentsDir)
		if err != nil {
			continue
		}
		for _, sub := range subEntries {
			if !parser.IsDirOrSymlink(sub, agentsDir) || !isVibeSubagentDirName(sub.Name()) {
				continue
			}
			subMessages := filepath.Join(agentsDir, sub.Name(), "messages.jsonl")
			if !isVibeMessagesFile(subMessages) {
				continue
			}
			if sub.Name() == sessionID {
				return subMessages
			}
			subMeta := filepath.Join(agentsDir, sub.Name(), "meta.json")
			if meta, err := parseVibeMetadata(subMeta); err == nil && meta.SessionID == sessionID {
				return subMessages
			}
		}
	}
	return ""
}

// isVibeMessagesFile reports whether path is an existing regular file.
func isVibeMessagesFile(path string) bool {
	info, err := os.Stat(path)
	if err != nil || info == nil {
		return false
	}
	return !info.IsDir()
}

func vibeFingerprintSource(ctx context.Context, src sourceset.SingleFileSource) (parser.SourceFingerprint, error) {
	if vibeIsUnifiedAnchor(src.Path) {
		return vibeUnifiedFingerprint(ctx, filepath.Dir(src.Path))
	}
	info, err := os.Stat(src.Path)
	if err != nil {
		return parser.SourceFingerprint{}, fmt.Errorf("stat %s: %w", src.Path, err)
	}
	if info.IsDir() {
		return parser.SourceFingerprint{}, fmt.Errorf(
			"stat %s: source is a directory", src.Path,
		)
	}
	size := info.Size()
	mtime := info.ModTime().UnixNano()
	metaPath := vibeMetaPath(src.Path)
	if metaInfo, err := os.Stat(metaPath); err == nil {
		size += metaInfo.Size()
		if metaMTime := metaInfo.ModTime().UnixNano(); metaMTime > mtime {
			mtime = metaMTime
		}
	}
	hash, err := sourceset.HashJSONLSourceFileContext(ctx, src.Path)
	if err != nil {
		return parser.SourceFingerprint{}, err
	}
	// Always fold own meta.json content into the fingerprint so equal-size
	// preserved-mtime metadata writes (e.g. cwd updates) refresh both parent
	// and subagent sessions. Subagent transcripts under
	// <parent>/agents/<subagent>/messages.jsonl also inherit parent session ID
	// and cwd from <parent>/meta.json, so fold parent meta.json too.
	extraPaths := []string{metaPath}
	subDir := filepath.Dir(src.Path)
	parentMetaPath := ""
	if filepath.Base(filepath.Dir(subDir)) == "agents" {
		parentMetaPath = filepath.Join(filepath.Dir(filepath.Dir(subDir)), "meta.json")
		extraPaths = append(extraPaths, parentMetaPath)
	}
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "%s", hash)
	for _, extraPath := range extraPaths {
		var data []byte
		if extraInfo, statErr := os.Stat(extraPath); statErr == nil && !extraInfo.IsDir() {
			if extraPath == parentMetaPath {
				size += extraInfo.Size()
				if extraMTime := extraInfo.ModTime().UnixNano(); extraMTime > mtime {
					mtime = extraMTime
				}
			}
			data, _ = os.ReadFile(extraPath)
		}
		_, _ = fmt.Fprintf(h, "\x00%s=", filepath.Base(filepath.Dir(extraPath)))
		_, _ = h.Write(data)
	}
	hash = hex.EncodeToString(h.Sum(nil))
	return parser.SourceFingerprint{
		Size:    size,
		MTimeNS: mtime,
		Hash:    hash,
	}, nil
}

func vibeParseFile(
	ctx context.Context, src sourceset.SingleFileSource, req parser.ParseRequest,
) ([]parser.ParseResult, []string, error) {
	sess, msgs, usageEvents, err := parseVibeSession(ctx, src.Path, "", req.Machine)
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
	excluded := vibeProviderExcludedSessionIDs(src.Path, sess.ID)
	return []parser.ParseResult{{
		Session:     *sess,
		Messages:    msgs,
		UsageEvents: usageEvents,
	}}, excluded, nil
}

func vibeRelPath(root, path string) (string, bool) {
	rel, err := filepath.Rel(filepath.Clean(root), filepath.Clean(path))
	if err != nil || rel == "." || rel == "" {
		return "", false
	}
	if strings.HasPrefix(rel, ".."+string(filepath.Separator)) || rel == ".." {
		return "", false
	}
	for part := range strings.SplitSeq(rel, string(filepath.Separator)) {
		if part == "" || part == "." || part == ".." {
			return "", false
		}
	}
	return rel, true
}

func isVibeSessionDirName(name string) bool {
	return strings.HasPrefix(name, "session_") && strings.Contains(name, "_")
}

func vibeMetaPath(messagesPath string) string {
	return filepath.Join(filepath.Dir(messagesPath), "meta.json")
}

func vibeProviderExcludedSessionIDs(path, currentID string) []string {
	fallbackID := string(parser.AgentVibe) + ":" + filepath.Base(filepath.Dir(path))
	if currentID == "" || currentID == fallbackID {
		return nil
	}
	return []string{fallbackID}
}

func vibeProviderCapabilities() parser.Capabilities {
	return parser.Capabilities{
		Source: parser.SourceCapabilities{
			DiscoverSources:      parser.CapabilitySupported,
			StreamingDiscovery:   parser.CapabilitySupported,
			WatchSources:         parser.CapabilitySupported,
			ClassifyChangedPath:  parser.CapabilitySupported,
			ChangedPathRelevance: parser.CapabilitySupported,
			FindSource:           parser.CapabilitySupported,
			CompositeFingerprint: parser.CapabilitySupported,
			MultiFileStatHash:    parser.CapabilitySupported,
			MultiSessionSource:   parser.CapabilityNotApplicable,
			PerSessionErrors:     parser.CapabilityNotApplicable,
			ExcludedSessions:     parser.CapabilitySupported,
			ForceReplaceOnParse:  parser.CapabilityNotApplicable,
		},
		Content: parser.ContentCapabilities{
			FirstMessage:         parser.CapabilitySupported,
			SessionName:          parser.CapabilitySupported,
			Cwd:                  parser.CapabilitySupported,
			GitBranch:            parser.CapabilitySupported,
			Relationships:        parser.CapabilitySupported,
			Thinking:             parser.CapabilitySupported,
			Subagents:            parser.CapabilitySupported,
			ToolCalls:            parser.CapabilitySupported,
			ToolResults:          parser.CapabilitySupported,
			ToolResultEvents:     parser.CapabilitySupported,
			AggregateUsageEvents: parser.CapabilitySupported,
			Model:                parser.CapabilitySupported,
		},
		Sync: parser.ProviderSyncSemantics{
			FingerprintHashRequiredForFreshness: true,
		},
	}
}
