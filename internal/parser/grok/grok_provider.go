package grok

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
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/sourceset"
)

func NewProviderFactory(def parser.AgentDef) parser.ProviderFactory {
	return sourceset.NewSourceSetFactory(
		def,
		grokProviderCapabilities(),
		func(cfg parser.ProviderConfig) sourceset.SourceSet {
			roots := sourceset.CleanJSONLRoots(cfg.Roots)
			return grokSourceSet{sourceset.NewSingleFileSourceSet(
				parser.AgentGrok,
				cfg.Roots,
				sourceset.WithStreamingFileDiscovery(grokDiscoverEach),
				sourceset.WithFileWatchRoots(grokWatchRoots),
				sourceset.WithFileChangedPathClassifier(grokClassifyPath),
				sourceset.WithFileLookup(func(_ context.Context, root, rawID string) (sourceset.SingleFileMatch, bool) {
					return grokFindLegacyFile(root, rawID)
				}),
				sourceset.WithFileFingerprint(func(ctx context.Context, src sourceset.SingleFileSource) (parser.SourceFingerprint, error) {
					return grokFingerprintSource(ctx, src, roots)
				}),
				sourceset.WithFileParse(func(ctx context.Context, src sourceset.SingleFileSource, req parser.ParseRequest) ([]parser.ParseResult, []string, error) {
					return grokParseFile(ctx, src, req, roots)
				}),
			)}
		},
	)
}

// grokSourceSet wraps SingleFileSourceSet so Grok CLI 2.x agent-host sessions
// (<root>/<id>/meta.json) take precedence over legacy 1.x copies
// (<root>/<cwd>/<id>/summary.json) sharing the same session UUID across
// configured roots.
type grokSourceSet struct {
	sourceset.SingleFileSourceSet
}

func (s grokSourceSet) Discover(ctx context.Context) ([]parser.SourceRef, error) {
	return parser.CollectDiscoveredSources(ctx, s.DiscoverEach)
}

func (s grokSourceSet) DiscoverEach(
	ctx context.Context, yield func(parser.SourceRef) error,
) error {
	return s.SingleFileSourceSet.DiscoverEach(ctx, func(src parser.SourceRef) error {
		// The first configured 2.x copy wins over all legacy copies.
		if s.preferredSource(grokRawIDFromSourcePath(src.DisplayPath), src).Key != src.Key {
			return nil
		}
		return yield(src)
	})
}

func (s grokSourceSet) SourcesForChangedPath(
	ctx context.Context, req parser.ChangedPathRequest,
) ([]parser.SourceRef, error) {
	sources, err := s.SingleFileSourceSet.SourcesForChangedPath(ctx, req)
	if err != nil || len(sources) == 0 {
		return sources, err
	}
	src := sources[0]
	host := s.preferredSource(grokRawIDFromSourcePath(src.DisplayPath), src)
	if parser.IsGrokAgentHostSourcePath(src.DisplayPath) {
		return []parser.SourceRef{host}, nil
	}
	// A migrated session still reads billing and prompt counts from 1.x.
	name := filepath.Base(req.Path)
	if host.Key == src.Key {
		if name == "usage.json" {
			return nil, nil
		}
		return sources, nil
	}
	dir := filepath.Dir(req.Path)
	if name == "usage.json" || name == "updates.jsonl" || name == "signals.json" ||
		(name == "summary.json" && parser.IsRegularFile(filepath.Join(dir, "updates.jsonl")) &&
			!parser.IsRegularFile(filepath.Join(dir, "usage.json"))) {
		return []parser.SourceRef{host}, nil
	}
	return nil, nil
}

func (s grokSourceSet) FindSource(
	ctx context.Context, req parser.FindSourceRequest,
) (parser.SourceRef, bool, error) {
	if err := ctx.Err(); err != nil {
		return parser.SourceRef{}, false, err
	}
	if host := s.preferredSource(req.RawSessionID, parser.SourceRef{}); host.Key != "" {
		return host, true, nil
	}
	ref, ok, err := s.SingleFileSourceSet.FindSource(ctx, req)
	if err == nil && ok && req.RawSessionID == "" {
		ref = s.preferredSource(grokRawIDFromSourcePath(ref.DisplayPath), ref)
	}
	return ref, ok, err
}

func grokRawIDFromSourcePath(path string) string {
	return filepath.Base(filepath.Dir(filepath.Clean(path)))
}

// Stop at the already discovered file without probing it a second time.
func (s grokSourceSet) preferredSource(id string, fallback parser.SourceRef) parser.SourceRef {
	if !parser.IsValidSessionID(id) {
		return fallback
	}
	for _, root := range s.Roots {
		path := filepath.Join(root, id, "meta.json")
		if path == fallback.Key {
			break
		}
		if parser.IsRegularFile(path) {
			return s.SourceRef(root, sourceset.SingleFileMatch{Path: path})
		}
	}
	return fallback
}

func grokDiscoverEach(
	ctx context.Context, root string, yield func(sourceset.SingleFileMatch) error,
) error {
	return parser.StreamDirectoryEntries(ctx, root, func(entry os.DirEntry) error {
		isDir, dirErr := parser.StreamingDirCandidateOrIncomplete(
			parser.AgentGrok, "Grok directory", entry, root,
		)
		if dirErr != nil || !isDir {
			return dirErr
		}
		dir := filepath.Join(root, entry.Name())
		meta := filepath.Join(dir, "meta.json")
		if parser.IsValidSessionID(entry.Name()) && parser.IsRegularFile(meta) {
			return yield(sourceset.SingleFileMatch{Path: meta})
		}

		// Legacy sessions are grouped by encoded working directory.
		return parser.StreamDirectoryEntries(ctx, dir, func(session os.DirEntry) error {
			if !parser.IsValidSessionID(session.Name()) {
				return nil
			}
			isDir, err := parser.StreamingDirCandidateOrIncomplete(parser.AgentGrok, "Grok session directory", session, dir)
			if err != nil || !isDir {
				return err
			}
			if match, ok := grokLegacyMatch(root, entry.Name(), session.Name(), false); ok {
				return yield(match)
			}
			return nil
		})
	})
}

func grokWatchRoots(roots []string) []parser.WatchRoot {
	out := make([]parser.WatchRoot, 0, len(roots))
	for _, root := range roots {
		out = append(out, parser.WatchRoot{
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
			DebounceKey: string(parser.AgentGrok) + ":sessions:" + root,
		})
	}
	return out
}

func grokClassifyPath(
	root, path string, allowMissing bool,
) (sourceset.SingleFileMatch, bool) {
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	rel, err := filepath.Rel(root, path)
	if err != nil || rel == "." || rel == ".." ||
		strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return sourceset.SingleFileMatch{}, false
	}
	parts := strings.Split(rel, string(filepath.Separator))

	// Grok CLI 2.x directly under agent-host/sessions root: <id>/<file>.
	if len(parts) == 2 && parser.IsValidSessionID(parts[0]) &&
		grokAgentHostTrackedFileName(parts[1]) {
		metaPath := filepath.Join(root, parts[0], "meta.json")
		return sourceset.SingleFileMatch{Path: metaPath}, allowMissing || parser.IsRegularFile(metaPath)
	}

	// Grok CLI 1.x subagent meta: <cwd>/<parent>/subagents/<child>/meta.json.
	if match, ok := grokClassifySubagentMeta(root, path, parts, allowMissing); ok {
		return match, true
	}

	// Grok CLI 1.x under sessions root: <cwd>/<id>/<file>.
	if len(parts) != 3 || !parser.IsValidSessionID(parts[1]) ||
		!grokTrackedFileName(parts[2]) {
		return sourceset.SingleFileMatch{}, false
	}
	return grokLegacyMatch(root, parts[0], parts[1], allowMissing)
}

func grokFindLegacyFile(root, rawID string) (sourceset.SingleFileMatch, bool) {
	if !parser.IsValidSessionID(rawID) {
		return sourceset.SingleFileMatch{}, false
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return sourceset.SingleFileMatch{}, false
	}
	for _, entry := range entries {
		if !parser.IsDirOrSymlink(entry, root) {
			continue
		}
		if match, ok := grokLegacyMatch(root, entry.Name(), rawID, false); ok {
			return match, true
		}
	}
	return sourceset.SingleFileMatch{}, false
}

func grokLegacyMatch(root, cwd, id string, allowMissing bool) (sourceset.SingleFileMatch, bool) {
	path := filepath.Join(root, cwd, id, "summary.json")
	if !allowMissing {
		if info, err := os.Stat(path); err != nil || info.IsDir() {
			return sourceset.SingleFileMatch{}, false
		}
	}
	return sourceset.SingleFileMatch{Path: path, ProjectHint: cwd}, true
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
) (sourceset.SingleFileMatch, bool) {
	if len(parts) != 5 || parts[2] != "subagents" || parts[4] != "meta.json" {
		return sourceset.SingleFileMatch{}, false
	}
	if !parser.IsValidSessionID(parts[1]) || !parser.IsValidSessionID(parts[3]) {
		return sourceset.SingleFileMatch{}, false
	}
	childID := parts[3]
	if _, child, ok := readGrokSubagentMeta(path); ok && child != "" {
		childID = child
	}
	if match, ok := grokLegacyMatch(root, parts[0], childID, false); ok {
		return match, true
	}
	if match, ok := grokFindLegacyFile(root, childID); ok {
		return match, true
	}
	if allowMissing {
		return grokLegacyMatch(root, parts[0], childID, true)
	}
	return sourceset.SingleFileMatch{}, false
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
			if parser.IsRegularFile(filepath.Join(dir, "summary.json")) {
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

func grokFingerprintSource(ctx context.Context, src sourceset.SingleFileSource, roots []string) (parser.SourceFingerprint, error) {
	dir := filepath.Dir(src.Path)
	if parser.IsGrokAgentHostSourcePath(src.Path) {
		companions := []grokCompanionSpec{
			{label: "session_sqlite", path: filepath.Join(dir, "session.sqlite"), statOnly: true},
			{label: "session_sqlite_wal", path: filepath.Join(dir, "session.sqlite-wal"), statOnly: true, requireWALFrames: true},
			{label: "usage", path: filepath.Join(dir, "usage.json")},
		}
		meta, err := os.ReadFile(src.Path)
		if err != nil {
			return parser.SourceFingerprint{}, err
		}
		if legacy := grokMigratedDir(ctx, roots, filepath.Base(dir), meta); legacy != "" {
			companions = append(companions,
				grokCompanionSpec{label: "legacy_summary", path: filepath.Join(legacy, "summary.json")},
				grokCompanionSpec{label: "legacy_signals", path: filepath.Join(legacy, "signals.json")},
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
	fingerprint, err := grokFingerprintWithCompanions(ctx, src.Path, "summary", companions)
	if err != nil {
		return parser.SourceFingerprint{}, err
	}
	if children := grokSubagentsWithUsage(dir); len(children) > 0 {
		sum := sha256.Sum256([]byte(fingerprint.Hash + "\nsubagent_usage:" + strings.Join(children, ",")))
		fingerprint.Hash = hex.EncodeToString(sum[:])
	}
	return fingerprint, nil
}

func grokFingerprintWithCompanions(
	ctx context.Context,
	primaryPath, primaryLabel string,
	companions []grokCompanionSpec,
) (parser.SourceFingerprint, error) {
	info, err := os.Stat(primaryPath)
	if err != nil {
		return parser.SourceFingerprint{}, fmt.Errorf("stat %s: %w", primaryPath, err)
	}
	if info.IsDir() {
		return parser.SourceFingerprint{}, fmt.Errorf(
			"stat %s: source is a directory", primaryPath,
		)
	}
	size := info.Size()
	mtime := info.ModTime().UnixNano()
	h := sha256.New()
	if err := sourceset.AddSiblingMetadataFingerprintPart(
		ctx, h, primaryLabel, primaryPath, info,
	); err != nil {
		return parser.SourceFingerprint{}, err
	}
	for _, spec := range companions {
		companionInfo, err := sourceset.SiblingMetadataFileInfo(spec.path)
		if err != nil {
			return parser.SourceFingerprint{}, err
		}
		if companionInfo == nil {
			continue
		}
		// Read-only SQLite opens can materialize an empty or header-only WAL;
		// ignore WALs without committed frames so reads never invalidate their
		// own fingerprint on the next sync.
		if spec.requireWALFrames && !parser.SQLiteWALInfoHasFrames(companionInfo) {
			continue
		}
		if spec.statOnly {
			_, _ = fmt.Fprintf(
				h, "%s:%s:%d:%d\n",
				spec.label, filepath.Base(spec.path),
				companionInfo.Size(), companionInfo.ModTime().UnixNano(),
			)
		} else if err := sourceset.AddSiblingMetadataFingerprintPart(
			ctx, h, spec.label, spec.path, companionInfo,
		); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return parser.SourceFingerprint{}, err
		}
		size += companionInfo.Size()
		if ts := companionInfo.ModTime().UnixNano(); ts > mtime {
			mtime = ts
		}
	}
	return parser.SourceFingerprint{
		Size:    size,
		MTimeNS: mtime,
		Hash:    hex.EncodeToString(h.Sum(nil)),
	}, nil
}

func grokParseFile(
	ctx context.Context, src sourceset.SingleFileSource, req parser.ParseRequest, roots []string,
) ([]parser.ParseResult, []string, error) {
	var (
		result parser.ParseResult
		err    error
	)
	if parser.IsGrokAgentHostSourcePath(src.Path) {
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
	return []parser.ParseResult{result}, nil, nil
}

func grokProviderCapabilities() parser.Capabilities {
	return parser.Capabilities{
		Source: sourceset.JSONLFileProviderSourceCapabilities(),
		Sync: parser.ProviderSyncSemantics{
			FingerprintHashInCacheKey:           true,
			FingerprintHashRequiredForFreshness: true,
		},
		Content: parser.ContentCapabilities{
			FirstMessage:         parser.CapabilitySupported,
			SessionName:          parser.CapabilitySupported,
			GitBranch:            parser.CapabilitySupported,
			ToolResultEvents:     parser.CapabilitySupported,
			TerminationStatus:    parser.CapabilityNotApplicable,
			MalformedLineCount:   parser.CapabilityNotApplicable,
			AggregateUsageEvents: parser.CapabilitySupported,
		},
	}
}
