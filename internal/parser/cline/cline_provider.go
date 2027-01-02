package cline

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/sourceset"
)

type clineSourceSet struct {
	sourceset.SingleFileSourceSet
}

func (s clineSourceSet) ComputeMultiFileStatHash(path string) uint64 {
	cleanPath := filepath.Clean(path)
	info, err := os.Lstat(cleanPath)
	if err != nil || !info.Mode().IsRegular() {
		return 0
	}
	sessionDir := filepath.Dir(cleanPath)
	dirInfo, err := os.Lstat(sessionDir)
	if err != nil || dirInfo.Mode()&os.ModeSymlink != 0 || !dirInfo.IsDir() {
		return 0
	}
	sessionID := filepath.Base(sessionDir)
	if !ValidClineSessionID(sessionID) {
		return 0
	}
	metaPath := filepath.Join(sessionDir, sessionID+".json")
	if metaInfo, err := os.Lstat(metaPath); err != nil || !metaInfo.Mode().IsRegular() {
		return 0
	}
	msgPath := filepath.Join(sessionDir, sessionID+".messages.json")
	if msgInfo, err := os.Lstat(msgPath); err == nil && !msgInfo.Mode().IsRegular() {
		return 0
	}
	paths := []string{sessionDir, metaPath, msgPath}
	entries, err := os.ReadDir(sessionDir)
	if err != nil {
		return 0
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !IsClineTeammateMessagesFile(sessionID, name) {
			continue
		}
		teammatePath := filepath.Join(sessionDir, name)
		if tInfo, err := os.Lstat(teammatePath); err != nil || !tInfo.Mode().IsRegular() {
			return 0
		}
		paths = append(paths, teammatePath)
	}
	return parser.FileStatTupleDigest(0x43, paths...)
}

func (s clineSourceSet) FindSource(
	ctx context.Context,
	req parser.FindSourceRequest,
) (parser.SourceRef, bool, error) {
	source, ok, err := s.SingleFileSourceSet.FindSource(ctx, req)
	if err != nil || !ok {
		return source, ok, err
	}
	if !req.RequireFreshSource || req.RawSessionID == "" {
		return source, true, nil
	}
	if !strings.Contains(req.RawSessionID, "__subagent__") &&
		!strings.Contains(req.RawSessionID, "__teamtask__") {
		return source, true, nil
	}
	src, ok := source.Opaque.(sourceset.SingleFileSource)
	if !ok || src.Path == "" {
		return parser.SourceRef{}, false, nil
	}
	if !clineChildMemberExists(filepath.Dir(src.Path), req.RawSessionID) {
		return parser.SourceRef{}, false, nil
	}
	return source, true, nil
}

func clineChildMemberExists(sessionDir, rawID string) bool {
	parentID := filepath.Base(sessionDir)
	if before, suffix, found := strings.Cut(rawID, "__subagent__"); found {
		if before != parentID || suffix == "" {
			return false
		}
		return clineTeammateIDPresentInDir(sessionDir, parentID, rawID)
	}
	if before, suffix, found := strings.Cut(rawID, "__teamtask__"); found {
		if before != parentID || suffix == "" {
			return false
		}
		return clineTeammateIDPresentInDir(sessionDir, parentID, rawID)
	}
	return true
}

func clineTeammateIDPresentInDir(sessionDir, parentID, wantRawID string) bool {
	entries, err := os.ReadDir(sessionDir)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if entry.IsDir() || !IsClineTeammateMessagesFile(parentID, entry.Name()) {
			continue
		}
		p := filepath.Join(sessionDir, entry.Name())
		if _, err := clineRegularFileInfo(p, false); err != nil {
			continue
		}
		data, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		var rawFile clineMessagesFile
		if err := json.Unmarshal(data, &rawFile); err != nil {
			continue
		}
		if clineTeammateSessionID(parentID, entry.Name(), rawFile) == wantRawID {
			return true
		}
	}
	return false
}

// NewProviderFactory creates a provider factory for Cline CLI.
// Cline stores sessions as directories under <root>/data/sessions/<sessionId>/
// with <sessionId>.json (metadata) and <sessionId>.messages.json (transcript).
// Roots may point directly to ~/.cline or to ~/.cline/data/sessions.
func NewProviderFactory(def parser.AgentDef) parser.ProviderFactory {
	return sourceset.NewSourceSetFactory(
		def,
		clineProviderCapabilities(),
		func(cfg parser.ProviderConfig) sourceset.SourceSet {
			return clineSourceSet{
				SingleFileSourceSet: sourceset.NewSingleFileSourceSet(
					def.Type,
					cfg.Roots,
					sourceset.WithStreamingFileDiscovery(clineDiscoverEach),
					sourceset.WithFileWatchRoots(func(roots []string) []parser.WatchRoot {
						return clineWatchRoots(roots)
					}),
					sourceset.WithFileChangedPathClassifier(
						func(root, path string, allowMissing bool) (sourceset.SingleFileMatch, bool) {
							return clineClassifyPath(root, path, allowMissing)
						},
					),
					sourceset.WithFileLookup(func(_ context.Context, root, rawID string) (sourceset.SingleFileMatch, bool) {
						return clineFindFile(root, rawID)
					}),
					sourceset.WithFileFingerprint(func(ctx context.Context, src sourceset.SingleFileSource) (parser.SourceFingerprint, error) {
						if _, ok := clineClassifyPath(src.Root, src.Path, false); !ok {
							return parser.SourceFingerprint{}, fmt.Errorf(
								"cline source is outside the configured session root: %s",
								src.Path,
							)
						}
						return clineFingerprintSource(ctx, src.Path)
					}),
					sourceset.WithFileStoredSourceHintScope(clineStoredSourceHintScope),
					sourceset.WithFileParse(func(ctx context.Context, src sourceset.SingleFileSource, req parser.ParseRequest) ([]parser.ParseResult, []string, error) {
						return clineParseFile(ctx, src, req)
					}),
				),
			}
		},
	)
}

// ValidClineSessionID reports whether sessionID is a safe, valid Cline
// session ID that does not escape directories, traverse paths, or contain
// injection characters.
func ValidClineSessionID(sessionID string) bool {
	if sessionID == "" || strings.HasPrefix(sessionID, "_") || strings.HasPrefix(sessionID, ".") ||
		strings.ContainsAny(sessionID, "\\/:\x00") || !parser.IsSafeSinglePathComponent(sessionID) {
		return false
	}
	return true
}

// IsClineTeammateMessagesFile reports whether filename represents a Cline
// teammate or subagent transcript (e.g. "<agentId>__<suffix>.messages.json" or
// "agent_<uuid>.messages.json") belonging to the session directory.
func IsClineTeammateMessagesFile(sessionID, filename string) bool {
	if !strings.HasSuffix(filename, ".messages.json") {
		return false
	}
	if filename == sessionID+".messages.json" {
		return false
	}
	base := strings.TrimSuffix(filename, ".messages.json")
	if base == "" || strings.HasPrefix(base, ".") || strings.HasPrefix(base, "_") ||
		strings.ContainsAny(base, "\\/:\x00") || !parser.IsSafeSinglePathComponent(base) {
		return false
	}
	if rest, ok := strings.CutPrefix(base, "agent_"); ok && rest != "" && !strings.Contains(rest, "__") {
		return true
	}
	idx := strings.Index(base, "__")
	if idx <= 0 || idx+2 >= len(base) || strings.HasSuffix(base, "__") {
		return false
	}
	return true
}

// ClineResolveSessionsDir resolves the directory containing Cline session
// folders. If root is already a direct sessions directory (named "sessions"
// or ending with "data/sessions"), root is returned; otherwise, "data/sessions"
// under root is returned.
func ClineResolveSessionsDir(root string) string {
	clean := filepath.Clean(root)
	if strings.HasSuffix(filepath.ToSlash(clean), "data/sessions") || filepath.Base(clean) == "sessions" {
		return clean
	}
	return filepath.Join(clean, "data", "sessions")
}

func clineResolveSessionsDir(root string) string {
	return ClineResolveSessionsDir(root)
}

func clineDiscoverEach(
	ctx context.Context, root string, yield func(sourceset.SingleFileMatch) error,
) error {
	sessionsDir := clineResolveSessionsDir(root)
	return parser.StreamDirectoryEntries(ctx, sessionsDir, func(entry os.DirEntry) error {
		if !entry.IsDir() || !ValidClineSessionID(entry.Name()) {
			return nil
		}
		sessionID := entry.Name()
		sessionDir := filepath.Join(sessionsDir, sessionID)
		if !clineSessionDirectoryWithinRoot(root, sessionDir, false) {
			return nil
		}
		metaPath := filepath.Join(sessionsDir, sessionID, sessionID+".json")
		info, err := clineRegularFileInfo(metaPath, true)
		if err != nil || info == nil {
			return nil //nolint:nilerr // Missing or unreadable optional session companions are skipped during discovery.
		}

		messagesPath := filepath.Join(
			filepath.Dir(metaPath), sessionID+".messages.json",
		)
		if _, err := clineRegularFileInfo(messagesPath, true); err != nil {
			return nil //nolint:nilerr // Missing or unreadable optional session companions are skipped during discovery.
		}
		return yield(sourceset.SingleFileMatch{Path: metaPath})
	})
}

// clineRegularFileInfo accepts only real regular files. Cline primary files
// must not be read through symlinks because the target is outside the source
// fingerprint and could otherwise be archived as an unrelated session.
func clineRegularFileInfo(path string, allowMissing bool) (os.FileInfo, error) {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) && allowMissing {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("stat %s: %w", path, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, fmt.Errorf("stat %s: source is not a regular file", path)
	}
	return info, nil
}

// clineSessionDirectoryWithinRoot validates the directory component that
// owns a Cline session. The lexical check prevents traversal, and Lstat on
// every component from the configured root through the session directory
// rejects symlinks before any Cline file is read. Walking the components also
// avoids relying on EvalSymlinks, which can fail with Access Denied on Windows
// even for ordinary directories when symlink privileges are unavailable.
// A missing session directory remains valid only for changed-path tombstone
// classification.
func clineSessionDirectoryWithinRoot(
	root, sessionDir string, allowMissing bool,
) bool {
	root = filepath.Clean(root)
	sessionsDir := clineResolveSessionsDir(root)
	sessionDir = filepath.Clean(sessionDir)
	if !parser.IsWithinRoot(sessionsDir, sessionDir) || sessionDir == sessionsDir {
		return false
	}

	rel, err := filepath.Rel(root, sessionDir)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false
	}
	current := root
	for component := range strings.SplitSeq(rel, string(filepath.Separator)) {
		if component == "" || component == "." {
			continue
		}
		current = filepath.Join(current, component)
		info, err := os.Lstat(current)
		if os.IsNotExist(err) {
			return allowMissing && filepath.Clean(current) == sessionDir
		}
		if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return false
		}
	}
	return true
}

func clineWatchRoots(roots []string) []parser.WatchRoot {
	out := make([]parser.WatchRoot, 0, len(roots))
	for _, root := range roots {
		sessionsDir := clineResolveSessionsDir(root)
		out = append(out, parser.WatchRoot{
			Path:         sessionsDir,
			Recursive:    true,
			IncludeGlobs: []string{"*.json"},
			DebounceKey:  "cline:sessions:" + root,
		})
	}
	return out
}

func clineClassifyPath(
	root, path string, allowMissing bool,
) (sourceset.SingleFileMatch, bool) {
	sessionDir, sessionID, filename, ok := clineSessionPathParts(
		root, path, allowMissing,
	)
	if !ok || !isClineSessionFileName(sessionID, filename) {
		return sourceset.SingleFileMatch{}, false
	}

	metaPath := filepath.Join(sessionDir, sessionID+".json")
	info, err := clineRegularFileInfo(metaPath, allowMissing)
	if err == nil && info != nil {
		return sourceset.SingleFileMatch{Path: metaPath}, true
	}
	return sourceset.SingleFileMatch{}, false
}

func clineSessionPathParts(
	root, path string, allowMissing bool,
) (sessionDir, sessionID, filename string, ok bool) {
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	sessionsDir := clineResolveSessionsDir(root)

	rel, err := filepath.Rel(sessionsDir, path)
	if err != nil || strings.HasPrefix(rel, "..") {
		return "", "", "", false
	}
	parts := strings.Split(rel, string(filepath.Separator))
	if len(parts) != 2 {
		return "", "", "", false
	}

	sessionID = parts[0]
	filename = parts[1]
	if !ValidClineSessionID(sessionID) {
		return "", "", "", false
	}
	sessionDir = filepath.Join(sessionsDir, sessionID)
	if !clineSessionDirectoryWithinRoot(root, sessionDir, allowMissing) {
		return "", "", "", false
	}
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return "", "", "", false
		}
	} else if !os.IsNotExist(err) {
		return "", "", "", false
	}
	return sessionDir, sessionID, filename, true
}

func isClineSessionFileName(sessionID, filename string) bool {
	return filename == sessionID+".json" ||
		filename == sessionID+".messages.json" ||
		IsClineTeammateMessagesFile(sessionID, filename)
}

// clineStoredSourceHintScope is the single-file stored-source-hint-scope hook
// for Cline: for any changed metadata or teammate transcript path, classify
// the path (allowing missing tombstone paths), resolve the owning session
// directory, and return it as the complete-result ownership scope. Teammate
// paths are ordinary descendants of the session directory, not path#member
// virtual paths, so IncludeVirtualMembers stays false.
func clineStoredSourceHintScope(root, path string) (parser.StoredSourceHintScope, bool) {
	sessionDir, sessionID, filename, ok := clineSessionPathParts(root, path, true)
	if !ok || !isClineSessionFileName(sessionID, filename) {
		return parser.StoredSourceHintScope{}, false
	}
	return parser.StoredSourceHintScope{
		Path:                  sessionDir,
		IncludeVirtualMembers: false,
	}, true
}

// clineFindFile resolves a raw Cline session ID back to the owning session
// metadata file. Accepted shapes are the parent ID "<id>" and the teammate ID
// "<id>__teamtask__<suffix>" that Cline writes into teammate transcripts.
func clineFindFile(root, rawID string) (sourceset.SingleFileMatch, bool) {
	if !parser.IsSafeSinglePathComponent(rawID) || strings.ContainsAny(rawID, "\\/:\x00") {
		return sourceset.SingleFileMatch{}, false
	}
	sessionID := rawID
	if before, suffix, found := strings.Cut(rawID, "__teamtask__"); found {
		if suffix == "" {
			return sourceset.SingleFileMatch{}, false
		}
		sessionID = before
	} else if before, suffix, found := strings.Cut(rawID, "__subagent__"); found {
		if suffix == "" {
			return sourceset.SingleFileMatch{}, false
		}
		sessionID = before
	}
	if !ValidClineSessionID(sessionID) {
		return sourceset.SingleFileMatch{}, false
	}
	sessionsDir := clineResolveSessionsDir(root)
	sessionDir := filepath.Join(sessionsDir, sessionID)
	if !clineSessionDirectoryWithinRoot(root, sessionDir, false) {
		return sourceset.SingleFileMatch{}, false
	}
	metaPath := filepath.Join(sessionDir, sessionID+".json")
	if !parser.IsWithinRoot(sessionsDir, metaPath) {
		return sourceset.SingleFileMatch{}, false
	}
	if _, err := clineRegularFileInfo(metaPath, false); err == nil {
		return sourceset.SingleFileMatch{Path: metaPath}, true
	}
	return sourceset.SingleFileMatch{}, false
}

func clineParseFile(
	ctx context.Context, src sourceset.SingleFileSource, req parser.ParseRequest,
) ([]parser.ParseResult, []string, error) {
	if _, ok := clineClassifyPath(src.Root, src.Path, false); !ok {
		return nil, nil, fmt.Errorf(
			"cline source is outside the configured session root: %s", src.Path,
		)
	}
	results, err := parseClineSessionWithTeammates(
		ctx, src.Path, req.Source.ProjectHint, req.Machine,
	)
	if err != nil {
		return nil, nil, err
	}
	if len(results) == 0 {
		return nil, nil, nil
	}

	if req.Fingerprint.Size > 0 {
		results[0].Session.File.Size = req.Fingerprint.Size
	}
	if req.Fingerprint.MTimeNS > 0 {
		results[0].Session.File.Mtime = req.Fingerprint.MTimeNS
	}
	if req.Fingerprint.Hash != "" {
		for i := range results {
			results[i].Session.File.Hash = req.Fingerprint.Hash
		}
	}

	return results, nil, nil
}

func clineProviderCapabilities() parser.Capabilities {
	sourceCaps := sourceset.JSONLFileProviderSourceCapabilities()
	sourceCaps.StoredSourceHints = parser.CapabilitySupported
	sourceCaps.MultiFileStatHash = parser.CapabilitySupported
	return parser.Capabilities{
		Source: sourceCaps,
		Content: parser.ContentCapabilities{
			FirstMessage:         parser.CapabilitySupported,
			SessionName:          parser.CapabilitySupported,
			Cwd:                  parser.CapabilitySupported,
			GitBranch:            parser.CapabilitySupported,
			Thinking:             parser.CapabilitySupported,
			Model:                parser.CapabilitySupported,
			ToolCalls:            parser.CapabilitySupported,
			ToolResults:          parser.CapabilitySupported,
			ToolResultEvents:     parser.CapabilitySupported,
			PerMessageTokenUsage: parser.CapabilitySupported,
			AggregateUsageEvents: parser.CapabilitySupported,
			TerminationStatus:    parser.CapabilitySupported,
			MalformedLineCount:   parser.CapabilityNotApplicable,
		},
		Sync: parser.ProviderSyncSemantics{
			FingerprintHashRequiredForFreshness: true,
		},
	}
}
