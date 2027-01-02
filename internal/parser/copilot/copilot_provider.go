package copilot

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/sourceset"
)

var _ parser.Provider = (*copilotProvider)(nil)

type copilotProviderFactory struct {
	def   parser.AgentDef
	cache *copilotSourceCache
}

func NewProviderFactory(def parser.AgentDef) parser.ProviderFactory {
	return copilotProviderFactory{def: parser.CloneAgentDef(def), cache: newCopilotSourceCache()}
}

func (f copilotProviderFactory) Definition() parser.AgentDef {
	return parser.CloneAgentDef(f.def)
}

func (f copilotProviderFactory) Capabilities() parser.Capabilities {
	return copilotProviderCapabilities()
}

func (f copilotProviderFactory) NewProvider(cfg parser.ProviderConfig) parser.Provider {
	cfg = cfg.Clone()
	return &copilotProvider{
		Def:     parser.CloneAgentDef(f.def),
		Caps:    copilotProviderCapabilities(),
		Config:  cfg,
		sources: newCopilotSourceSet(cfg.Roots, f.cache),
	}
}

type copilotProvider struct {
	parser.ProviderBase
	sources copilotSourceSet
}

func (p *copilotProvider) Discover(ctx context.Context) ([]parser.SourceRef, error) {
	return p.sources.Discover(ctx)
}

func (p *copilotProvider) DiscoverEach(ctx context.Context, yield func(parser.SourceRef) error) error {
	return p.sources.DiscoverEach(ctx, yield)
}

func (p *copilotProvider) WatchPlan(ctx context.Context) (parser.WatchPlan, error) {
	return p.sources.WatchPlan(ctx)
}

func (p *copilotProvider) SourcesForChangedPath(
	ctx context.Context,
	req parser.ChangedPathRequest,
) ([]parser.SourceRef, error) {
	return p.sources.SourcesForChangedPath(ctx, req)
}

func (p *copilotProvider) FindSource(
	ctx context.Context,
	req parser.FindSourceRequest,
) (parser.SourceRef, bool, error) {
	req = parser.ProviderFindRequestWithRawSessionID(p.Def, req)
	return p.sources.FindSource(ctx, req)
}

func (p *copilotProvider) Fingerprint(
	ctx context.Context,
	source parser.SourceRef,
) (parser.SourceFingerprint, error) {
	return p.sources.Fingerprint(ctx, source)
}

func (p *copilotProvider) FingerprintWithStored(ctx context.Context, source parser.SourceRef, load parser.StoredFingerprintLookup) (parser.SourceFingerprint, error) {
	return p.sources.fingerprint(ctx, source, load)
}

func (p *copilotProvider) Parse(
	ctx context.Context,
	req parser.ParseRequest,
) (parser.ParseOutcome, error) {
	if err := ctx.Err(); err != nil {
		return parser.ParseOutcome{}, err
	}
	path, ok := p.sources.pathFromSource(req.Source)
	if !ok {
		return parser.ParseOutcome{}, errors.New("copilot source path unavailable")
	}
	machine := parser.FirstNonEmptyJSONLString(req.Machine, p.Config.Machine)
	results, err := p.parseSessions(ctx, path, machine, filepath.Join(copilotRootForEventsPath(path), "session-store.db"))
	if err != nil {
		return parser.ParseOutcome{}, err
	}
	if len(results) == 0 {
		return parser.ParseOutcome{
			ResultSetComplete: true,
			SkipReason:        parser.SkipNoSession,
		}, nil
	}
	out := parser.ParseOutcome{ResultSetComplete: true}
	for _, result := range results {
		file := &result.Session.File
		file.Hash = req.Fingerprint.Hash
		if req.Fingerprint.Size > 0 {
			file.Size = req.Fingerprint.Size
		}
		if req.Fingerprint.MTimeNS > 0 {
			file.Mtime = req.Fingerprint.MTimeNS
		}
		out.Results = append(out.Results, parser.ParseResultOutcome{Result: result, DataVersion: parser.DataVersionCurrent})
	}
	return out, nil
}

type copilotSource struct {
	Root string
	Path string
}

type copilotSourceSet struct {
	roots []string
	cache *copilotSourceCache
}

func newCopilotSourceSet(roots []string, cache *copilotSourceCache) copilotSourceSet {
	return copilotSourceSet{roots: sourceset.CleanJSONLRoots(roots), cache: cache}
}

func (s copilotSourceSet) Discover(ctx context.Context) ([]parser.SourceRef, error) {
	var sources []parser.SourceRef
	seen := make(map[string]struct{})
	err := s.DiscoverEach(ctx, func(source parser.SourceRef) error {
		parser.AddJSONLSource(source, &sources, seen)
		return nil
	})
	if err != nil {
		return nil, err
	}
	parser.SortJSONLSources(sources)
	return sources, nil
}

func (s copilotSourceSet) DiscoverEach(ctx context.Context, yield func(parser.SourceRef) error) error {
	for _, root := range s.roots {
		if err := ctx.Err(); err != nil {
			return err
		}
		seen := make(map[string]bool)
		stateDir := filepath.Join(root, copilotStateDir)
		err := parser.StreamDirectoryEntries(ctx, stateDir, func(entry os.DirEntry) error {
			name := entry.Name()
			path := ""
			if entry.IsDir() {
				candidate := filepath.Join(stateDir, name, "events.jsonl")
				if parser.IsRegularFile(candidate) {
					path = candidate
				}
			} else if stem, ok := strings.CutSuffix(name, ".jsonl"); ok {
				if !parser.IsRegularFile(filepath.Join(stateDir, stem, "events.jsonl")) {
					path = filepath.Join(stateDir, name)
				}
			}
			if path != "" {
				if source, ok := s.sourceRef(root, path); ok {
					seen[path] = true
					return yield(source)
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
		s.cache.pruneTranscripts(root, seen)
	}
	return nil
}

// discoverSessionPaths finds all Copilot session file paths under
// <root>/session-state/. It supports both the bare layout (<uuid>.jsonl) and
// the directory layout (<uuid>/events.jsonl); when both exist for the same
// session, the directory layout wins and the bare file is dropped so a session
// is not discovered twice.
func (s copilotSourceSet) discoverSessionPaths(root string) []string {
	if root == "" {
		return nil
	}

	stateDir := filepath.Join(root, copilotStateDir)
	entries, err := os.ReadDir(stateDir)
	if err != nil {
		return nil
	}

	dirs := make(map[string]struct{})
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		eventsPath := filepath.Join(stateDir, entry.Name(), "events.jsonl")
		if _, err := os.Stat(eventsPath); err == nil {
			dirs[entry.Name()] = struct{}{}
		}
	}

	var paths []string
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() {
			candidate := filepath.Join(stateDir, name, "events.jsonl")
			if _, err := os.Stat(candidate); err == nil {
				paths = append(paths, candidate)
			}
			continue
		}
		if stem, ok := strings.CutSuffix(name, ".jsonl"); ok {
			if _, dup := dirs[stem]; dup {
				continue
			}
			paths = append(paths, filepath.Join(stateDir, name))
		}
	}
	return paths
}

func (s copilotSourceSet) WatchPlan(context.Context) (parser.WatchPlan, error) {
	roots := make([]parser.WatchRoot, 0, len(s.roots)*2)
	for _, root := range s.roots {
		stateDir := filepath.Join(root, copilotStateDir)
		roots = append(roots, parser.WatchRoot{
			Path:         stateDir,
			Recursive:    true,
			IncludeGlobs: []string{"*.jsonl", "workspace.yaml"},
			DebounceKey:  string(parser.AgentCopilot) + ":state:" + stateDir,
		})
		roots = append(roots, parser.WatchRoot{
			Path:         root,
			IncludeGlobs: []string{"session-store.db", "session-store.db-wal"},
			DebounceKey:  string(parser.AgentCopilot) + ":store:" + root,
		})
	}
	return parser.WatchPlan{Roots: roots}, nil
}

func (s copilotSourceSet) SourcesForChangedPath(
	ctx context.Context,
	req parser.ChangedPathRequest,
) ([]parser.SourceRef, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	for _, root := range s.roots {
		if copilotStoreChangedPath(root, req.Path) {
			var sources []parser.SourceRef
			for _, path := range s.discoverSessionPaths(root) {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				if source, ok := s.sourceRef(root, path); ok {
					sources = append(sources, source)
				}
			}
			parser.SortJSONLSources(sources)
			return sources, nil
		}
		source, ok := s.sourceForChangedPath(root, req)
		if ok {
			return []parser.SourceRef{source}, nil
		}
	}
	return nil, nil
}

func (s copilotSourceSet) FindSource(
	ctx context.Context,
	req parser.FindSourceRequest,
) (parser.SourceRef, bool, error) {
	if err := ctx.Err(); err != nil {
		return parser.SourceRef{}, false, err
	}
	for _, path := range []string{req.StoredFilePath, req.FingerprintKey} {
		if path == "" {
			continue
		}
		for _, root := range s.roots {
			if source, ok := s.sourceRef(root, path); ok {
				return source, true, nil
			}
		}
	}
	if req.RawSessionID == "" {
		return parser.SourceRef{}, false, nil
	}
	for _, root := range s.roots {
		path := s.findSourceFile(root, req.RawSessionID)
		if path == "" {
			continue
		}
		if source, ok := s.sourceRef(root, path); ok {
			return source, true, nil
		}
	}
	return parser.SourceRef{}, false, nil
}

// findSourceFile locates a Copilot session file by UUID under root. It checks
// the directory layout (<uuid>/events.jsonl) first, then the bare layout
// (<uuid>.jsonl), so the richer directory form takes precedence. Returns "" for
// invalid IDs or when no file resolves.
func (s copilotSourceSet) findSourceFile(root, rawID string) string {
	rawID, _, _ = strings.Cut(rawID, ":subagent:")
	if root == "" || !parser.IsValidSessionID(rawID) {
		return ""
	}

	stateDir := filepath.Join(root, copilotStateDir)

	dirFmt := filepath.Join(stateDir, rawID, "events.jsonl")
	if _, err := os.Stat(dirFmt); err == nil {
		return dirFmt
	}

	bare := filepath.Join(stateDir, rawID+".jsonl")
	if _, err := os.Stat(bare); err == nil {
		return bare
	}

	return ""
}

func (s copilotSourceSet) Fingerprint(
	ctx context.Context,
	source parser.SourceRef,
) (parser.SourceFingerprint, error) {
	return s.fingerprint(ctx, source, nil)
}

func (s copilotSourceSet) fingerprint(ctx context.Context, source parser.SourceRef, load parser.StoredFingerprintLookup) (parser.SourceFingerprint, error) {
	if err := ctx.Err(); err != nil {
		return parser.SourceFingerprint{}, err
	}
	path, ok := s.pathFromSource(source)
	if !ok {
		return parser.SourceFingerprint{}, errors.New("copilot source path unavailable")
	}
	info, err := os.Stat(path)
	if err != nil {
		return parser.SourceFingerprint{}, fmt.Errorf("stat %s: %w", path, err)
	}
	if info.IsDir() {
		return parser.SourceFingerprint{}, fmt.Errorf("stat %s: source is a directory", path)
	}
	transcript, err := s.cache.transcript(ctx, path, info, load)
	if err != nil {
		return parser.SourceFingerprint{}, err
	}
	storeHash := ""
	if transcript.UsesStore {
		storePath := filepath.Join(copilotRootForEventsPath(path), "session-store.db")
		if _, captured := parser.StatSQLiteContainerState(storePath); !captured {
			if _, err := os.Stat(storePath); !os.IsNotExist(err) {
				return parser.SourceFingerprint{}, fmt.Errorf("cannot capture copilot session store state %s", storePath)
			}
		}
		storeHash, err = s.cache.usageHash(ctx, storePath, transcript.SessionID)
		if err != nil {
			if ctx.Err() != nil {
				return parser.SourceFingerprint{}, ctx.Err()
			}
			// Preserve the parser's transcript-only fallback when the optional
			// store cannot be read. Failed reads are not cached, so recovery is
			// retried on the next fingerprint even without a file change.
			state, _ := parser.StatSQLiteContainerState(storePath)
			storeHash = fmt.Sprintf("unavailable:%v", state)
		}
	}
	encoded, err := transcript.encode()
	if err != nil {
		return parser.SourceFingerprint{}, err
	}
	fingerprint := parser.SourceFingerprint{
		Key:  parser.FirstNonEmptyJSONLString(source.FingerprintKey, source.Key, path),
		Size: transcript.Size, MTimeNS: transcript.Mtime,
		Hash: fmt.Sprintf("copilot-session:v5:%s:%s", encoded, storeHash),
	}
	return fingerprint, nil
}

func (s copilotSourceSet) pathFromSource(source parser.SourceRef) (string, bool) {
	switch src := source.Opaque.(type) {
	case copilotSource:
		return src.Path, src.Path != ""
	case *copilotSource:
		if src != nil && src.Path != "" {
			return src.Path, true
		}
	}
	for _, candidate := range []string{source.DisplayPath, source.FingerprintKey, source.Key} {
		for _, root := range s.roots {
			if ref, ok := s.sourceRef(root, candidate); ok {
				src := ref.Opaque.(copilotSource)
				return src.Path, true
			}
		}
	}
	return "", false
}

func (s copilotSourceSet) sourceForChangedPath(
	root string,
	req parser.ChangedPathRequest,
) (parser.SourceRef, bool) {
	path := req.Path
	if filepath.Base(path) == "workspace.yaml" {
		return s.sourceRef(root, filepath.Join(filepath.Dir(path), "events.jsonl"))
	}
	// Rotated journal segments (for example events.1.jsonl) live alongside
	// events.jsonl inside <root>/session-state/<session-id>/.
	if rel, ok := parser.RelUnder(filepath.Clean(root), filepath.Clean(path)); ok {
		parts := strings.Split(filepath.ToSlash(rel), "/")
		if len(parts) == 3 &&
			parts[0] == copilotStateDir &&
			parts[2] != "events.jsonl" &&
			strings.HasSuffix(parts[2], ".jsonl") {
			return s.sourceRef(root, filepath.Join(filepath.Dir(path), "events.jsonl"))
		}
	}
	if source, ok := s.sourceRef(root, path); ok {
		return source, true
	}
	if !sourceset.JSONLMissingPathFallbackAllowed(req) {
		return parser.SourceRef{}, false
	}
	if filepath.Base(path) == "events.jsonl" {
		barePath := filepath.Join(
			root,
			copilotStateDir,
			filepath.Base(filepath.Dir(path))+".jsonl",
		)
		if source, ok := s.sourceRef(root, barePath); ok {
			return source, true
		}
	}
	return s.sourceRefForPath(root, path, false)
}

func (s copilotSourceSet) sourceRef(root, path string) (parser.SourceRef, bool) {
	return s.sourceRefForPath(root, path, true)
}

func (s copilotSourceSet) sourceRefForPath(
	root, path string,
	requireRegular bool,
) (parser.SourceRef, bool) {
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	rel, ok := parser.RelUnder(root, path)
	if !ok || (requireRegular && !parser.IsRegularFile(path)) {
		return parser.SourceRef{}, false
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	if len(parts) == 3 &&
		parts[0] == copilotStateDir &&
		parts[2] == "events.jsonl" {
		return s.newSourceRef(root, path), true
	}
	if len(parts) == 2 &&
		parts[0] == copilotStateDir &&
		strings.HasSuffix(parts[1], ".jsonl") {
		stem := strings.TrimSuffix(parts[1], ".jsonl")
		if dirPath := s.findSourceFile(root, stem); dirPath != "" &&
			dirPath != path {
			return s.sourceRef(root, dirPath)
		}
		return s.newSourceRef(root, path), true
	}
	return parser.SourceRef{}, false
}

func (s copilotSourceSet) newSourceRef(root, path string) parser.SourceRef {
	return parser.SourceRef{
		Provider:       parser.AgentCopilot,
		Key:            path,
		DisplayPath:    path,
		FingerprintKey: path,
		Opaque: copilotSource{
			Root: root,
			Path: path,
		},
	}
}

func copilotWorkspacePath(eventsPath string) string {
	if filepath.Base(eventsPath) != "events.jsonl" {
		return ""
	}
	return filepath.Join(filepath.Dir(eventsPath), "workspace.yaml")
}

func copilotRootForEventsPath(eventsPath string) string {
	stateDir := filepath.Dir(eventsPath)
	if filepath.Base(eventsPath) == "events.jsonl" {
		stateDir = filepath.Dir(stateDir)
	}
	if filepath.Base(stateDir) != copilotStateDir {
		return ""
	}
	return filepath.Dir(stateDir)
}

// CopilotCompositeFileStat describes only this transcript and its workspace.
// Shared store writes are compared through per-session usage fingerprints.
func CopilotCompositeFileStat(eventsPath string, info os.FileInfo) (size, mtime int64) {
	return copilotCompositeFileStat(eventsPath, info, nil)
}

func copilotCompositeFileStat(eventsPath string, info os.FileInfo, extraPaths []string) (size, mtime int64) {
	size, mtime = info.Size(), info.ModTime().UnixNano()
	if workspace := copilotWorkspacePath(eventsPath); workspace != "" {
		if ws, err := os.Stat(workspace); err == nil && !ws.IsDir() {
			size += ws.Size()
			mtime = max(mtime, ws.ModTime().UnixNano())
		}
	}
	for _, extra := range extraPaths {
		if st, err := os.Lstat(extra); err == nil && st.Mode().IsRegular() {
			size += st.Size()
			mtime = max(mtime, st.ModTime().UnixNano())
		}
	}
	return size, mtime
}

func copilotStoreChangedPath(root, path string) bool {
	if !parser.SamePath(filepath.Dir(path), root) {
		return false
	}
	switch filepath.Base(path) {
	case "session-store.db", "session-store.db-wal":
		return true
	default:
		return false
	}
}

func copilotProviderCapabilities() parser.Capabilities {
	return parser.Capabilities{
		Source: parser.SourceCapabilities{
			DiscoverSources:      parser.CapabilitySupported,
			StreamingDiscovery:   parser.CapabilitySupported,
			WatchSources:         parser.CapabilitySupported,
			ClassifyChangedPath:  parser.CapabilitySupported,
			FindSource:           parser.CapabilitySupported,
			CompositeFingerprint: parser.CapabilitySupported,
			IncrementalAppend:    parser.CapabilityNotApplicable,
			MultiSessionSource:   parser.CapabilitySupported,
			PerSessionErrors:     parser.CapabilityNotApplicable,
			ExcludedSessions:     parser.CapabilityNotApplicable,
			ForceReplaceOnParse:  parser.CapabilityNotApplicable,
		},
		Content: parser.ContentCapabilities{
			FirstMessage:         parser.CapabilitySupported,
			SessionName:          parser.CapabilitySupported,
			Relationships:        parser.CapabilitySupported,
			Subagents:            parser.CapabilitySupported,
			Cwd:                  parser.CapabilitySupported,
			Thinking:             parser.CapabilitySupported,
			ToolCalls:            parser.CapabilitySupported,
			ToolResults:          parser.CapabilitySupported,
			ToolResultEvents:     parser.CapabilitySupported,
			PerMessageTokenUsage: parser.CapabilitySupported,
			AggregateUsageEvents: parser.CapabilitySupported,
			Model:                parser.CapabilitySupported,
		},
		Sync: parser.ProviderSyncSemantics{
			FingerprintHashRequiredForFreshness: true,
		},
	}
}
