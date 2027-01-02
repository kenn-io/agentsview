package openhands

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/sourceset"
)

var _ parser.Provider = (*openHandsProvider)(nil)

type openHandsProviderFactory struct {
	def parser.AgentDef
}

func NewProviderFactory(def parser.AgentDef) parser.ProviderFactory {
	return openHandsProviderFactory{def: parser.CloneAgentDef(def)}
}

func (f openHandsProviderFactory) Definition() parser.AgentDef {
	return parser.CloneAgentDef(f.def)
}

func (f openHandsProviderFactory) Capabilities() parser.Capabilities {
	return openHandsProviderCapabilities()
}

func (f openHandsProviderFactory) NewProvider(cfg parser.ProviderConfig) parser.Provider {
	cfg = cfg.Clone()
	return &openHandsProvider{
		Def:     parser.CloneAgentDef(f.def),
		Caps:    openHandsProviderCapabilities(),
		Config:  cfg,
		sources: newOpenHandsSourceSet(cfg.Roots),
	}
}

type openHandsProvider struct {
	parser.ProviderBase
	sources openHandsSourceSet
}

func (p *openHandsProvider) Discover(ctx context.Context) ([]parser.SourceRef, error) {
	return p.sources.Discover(ctx)
}

func (p *openHandsProvider) DiscoverEach(ctx context.Context, yield func(parser.SourceRef) error) error {
	return p.sources.DiscoverEach(ctx, yield)
}

func (p *openHandsProvider) WatchPlan(ctx context.Context) (parser.WatchPlan, error) {
	return p.sources.WatchPlan(ctx)
}

func (p *openHandsProvider) SourcesForChangedPath(
	ctx context.Context,
	req parser.ChangedPathRequest,
) ([]parser.SourceRef, error) {
	return p.sources.SourcesForChangedPath(ctx, req)
}

func (p *openHandsProvider) FindSource(
	ctx context.Context,
	req parser.FindSourceRequest,
) (parser.SourceRef, bool, error) {
	req = parser.ProviderFindRequestWithRawSessionID(p.Def, req)
	return p.sources.FindSource(ctx, req)
}

func (p *openHandsProvider) ComputeMultiFileStatHash(path string) uint64 {
	sessionDir, err := normalizeOpenHandsSessionPath(path)
	if err != nil {
		return 0
	}
	if info, err := os.Lstat(sessionDir); err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return 0
	}
	eventsDir := filepath.Join(sessionDir, "events")
	if info, err := os.Lstat(eventsDir); err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return 0
	}
	eventEntries, err := os.ReadDir(eventsDir)
	if err != nil {
		return 0
	}
	paths := []string{
		sessionDir,
		filepath.Join(sessionDir, "base_state.json"),
		filepath.Join(sessionDir, "TASKS.json"),
		eventsDir,
	}
	for _, entry := range eventEntries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		paths = append(paths, filepath.Join(eventsDir, entry.Name()))
	}
	for cur := sessionDir; filepath.Base(filepath.Dir(cur)) == "subagents"; {
		parentDir := filepath.Dir(filepath.Dir(cur))
		paths = append(paths, filepath.Join(parentDir, "base_state.json"))
		cur = parentDir
	}
	for _, p := range paths {
		if p == sessionDir || p == eventsDir {
			continue
		}
		if info, err := os.Lstat(p); err == nil && !info.Mode().IsRegular() {
			return 0
		}
	}
	return parser.FileStatTupleDigest(0x48, paths...)
}

func (p *openHandsProvider) Fingerprint(
	ctx context.Context,
	source parser.SourceRef,
) (parser.SourceFingerprint, error) {
	return p.sources.Fingerprint(ctx, source)
}

func (p *openHandsProvider) Parse(
	ctx context.Context,
	req parser.ParseRequest,
) (parser.ParseOutcome, error) {
	if err := ctx.Err(); err != nil {
		return parser.ParseOutcome{}, err
	}
	path, ok := p.sources.pathFromSource(req.Source)
	if !ok {
		return parser.ParseOutcome{}, errors.New("openhands source path unavailable")
	}
	machine := parser.FirstNonEmptyJSONLString(req.Machine, p.Config.Machine)
	sess, msgs, err := p.parseSession(ctx, path, machine)
	if err != nil {
		return parser.ParseOutcome{}, err
	}
	if sess == nil {
		return parser.ParseOutcome{
			ResultSetComplete: true,
			SkipReason:        parser.SkipNoSession,
		}, nil
	}
	if req.Fingerprint.Hash != "" {
		sess.File.Hash = req.Fingerprint.Hash
	}
	return parser.ParseOutcome{
		Results: []parser.ParseResultOutcome{{
			Result: parser.ParseResult{
				Session:  *sess,
				Messages: msgs,
			},
			DataVersion: parser.DataVersionCurrent,
		}},
		ResultSetComplete: true,
	}, nil
}

type openHandsSource struct {
	Root string
	Path string
}

type openHandsSourceSet struct {
	roots []string
}

func newOpenHandsSourceSet(roots []string) openHandsSourceSet {
	return openHandsSourceSet{roots: sourceset.CleanJSONLRoots(roots)}
}

func (s openHandsSourceSet) Discover(ctx context.Context) ([]parser.SourceRef, error) {
	var sources []parser.SourceRef
	seen := make(map[string]struct{})
	for _, root := range s.roots {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := s.discoverSessionDirTree(ctx, root, root, func(source parser.SourceRef) error {
			parser.AddJSONLSource(source, &sources, seen)
			return nil
		}); err != nil {
			return nil, err
		}
	}
	parser.SortJSONLSources(sources)
	return sources, nil
}

func (s openHandsSourceSet) discoverSessionDirTree(
	ctx context.Context, root, parentDir string, yield func(parser.SourceRef) error,
) error {
	entries, err := os.ReadDir(parentDir)
	if err != nil {
		return nil //nolint:nilerr // Missing or unreadable optional subagent directories are skipped during discovery.
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !entry.IsDir() || !parser.IsValidSessionID(entry.Name()) {
			continue
		}
		sessionDir := filepath.Join(parentDir, entry.Name())
		if source, ok := s.sourceRef(root, sessionDir); ok {
			if err := yield(source); err != nil {
				return err
			}
		}
		subagentsDir := filepath.Join(sessionDir, "subagents")
		if err := s.discoverSessionDirTree(ctx, root, subagentsDir, yield); err != nil {
			return err
		}
	}
	return nil
}

func (s openHandsSourceSet) DiscoverEach(ctx context.Context, yield func(parser.SourceRef) error) error {
	for _, root := range s.roots {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := s.streamSessionDirTree(ctx, root, root, yield); err != nil {
			return err
		}
	}
	return nil
}

func (s openHandsSourceSet) streamSessionDirTree(
	ctx context.Context, root, parentDir string, yield func(parser.SourceRef) error,
) error {
	return parser.StreamDirectoryEntries(ctx, parentDir, func(entry os.DirEntry) error {
		if !entry.IsDir() || !parser.IsValidSessionID(entry.Name()) {
			return nil
		}
		sessionDir := filepath.Join(parentDir, entry.Name())
		if source, ok := s.sourceRef(root, sessionDir); ok {
			if err := yield(source); err != nil {
				return err
			}
		}
		return s.streamSessionDirTree(ctx, root, filepath.Join(sessionDir, "subagents"), yield)
	})
}

func (s openHandsSourceSet) WatchPlan(context.Context) (parser.WatchPlan, error) {
	roots := make([]parser.WatchRoot, 0, len(s.roots))
	for _, root := range s.roots {
		roots = append(roots, parser.WatchRoot{
			Path:        root,
			Recursive:   true,
			DebounceKey: string(parser.AgentOpenHands) + ":dir:" + root,
		})
	}
	return parser.WatchPlan{Roots: roots}, nil
}

func (s openHandsSourceSet) SourcesForChangedPath(
	ctx context.Context,
	req parser.ChangedPathRequest,
) ([]parser.SourceRef, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	collect := func(root string) ([]parser.SourceRef, bool) {
		var out []parser.SourceRef
		if source, ok := s.sourceForPathInRoot(root, req.Path); ok {
			out = append(out, source)
		}
		// A parent base_state.json update can populate inherited cwd or parent
		// ID for nested subagent conversations beneath it even when the parent
		// directory itself has no events directory.
		if filepath.Base(filepath.Clean(req.Path)) == "base_state.json" {
			if sessionDir, ok := openHandsSessionDirForPath(root, req.Path); ok {
				_ = s.discoverSessionDirTree(ctx, root, filepath.Join(sessionDir, "subagents"), func(child parser.SourceRef) error {
					out = append(out, child)
					return nil
				})
			}
		}
		if len(out) == 0 {
			return nil, false
		}
		return out, true
	}
	if req.WatchRoot != "" {
		root := filepath.Clean(req.WatchRoot)
		if !s.hasRoot(root) {
			return nil, nil
		}
		sources, _ := collect(root)
		return sources, nil
	}
	for _, root := range s.roots {
		if sources, ok := collect(root); ok {
			return sources, nil
		}
	}
	return nil, nil
}

func (s openHandsSourceSet) FindSource(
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
		if source, ok := s.sourceForPath(path); ok {
			return source, true, nil
		}
	}
	if req.RawSessionID == "" {
		return parser.SourceRef{}, false, nil
	}
	for _, root := range s.roots {
		path := s.sessionDirForID(root, req.RawSessionID)
		if path == "" {
			continue
		}
		if source, ok := s.sourceRef(root, path); ok {
			return source, true, nil
		}
	}
	return parser.SourceRef{}, false, nil
}

// sessionDirForID locates an OpenHands conversation directory under
// root by its raw session ID. It first tries the raw ID and its
// dash-stripped form as literal directory names, then falls back to
// matching any session directory whose normalized ID equals the
// normalized raw ID.
func (s openHandsSourceSet) sessionDirForID(root, rawID string) string {
	if root == "" || !parser.IsValidSessionID(rawID) {
		return ""
	}

	candidates := []string{rawID}
	stripped := strings.ReplaceAll(rawID, "-", "")
	if stripped != rawID {
		candidates = append(candidates, stripped)
	}
	for _, cand := range candidates {
		sessionDir := filepath.Join(root, cand)
		if isOpenHandsSessionDir(sessionDir) {
			return sessionDir
		}
	}

	wantNorm := normalizeOpenHandsSessionID(rawID)
	return findOpenHandsSessionDirRecursive(root, wantNorm)
}

func findOpenHandsSessionDirRecursive(parentDir, wantNorm string) string {
	entries, err := os.ReadDir(parentDir)
	if err != nil {
		return ""
	}
	for _, entry := range entries {
		if !entry.IsDir() || !parser.IsValidSessionID(entry.Name()) {
			continue
		}
		sessionDir := filepath.Join(parentDir, entry.Name())
		if isOpenHandsSessionDir(sessionDir) {
			if normalizeOpenHandsSessionID(entry.Name()) == wantNorm {
				return sessionDir
			}
			if baseID := readOpenHandsJSON(filepath.Join(sessionDir, "base_state.json")).Get("id").Str; baseID != "" &&
				normalizeOpenHandsSessionID(baseID) == wantNorm {
				return sessionDir
			}
		}
		if found := findOpenHandsSessionDirRecursive(filepath.Join(sessionDir, "subagents"), wantNorm); found != "" {
			return found
		}
	}
	return ""
}

func (s openHandsSourceSet) Fingerprint(
	ctx context.Context,
	source parser.SourceRef,
) (parser.SourceFingerprint, error) {
	if err := ctx.Err(); err != nil {
		return parser.SourceFingerprint{}, err
	}
	path, ok := s.pathFromSource(source)
	if !ok {
		return parser.SourceFingerprint{}, errors.New("openhands source path unavailable")
	}
	snapshot, err := OpenHandsSnapshot(path)
	if err != nil {
		return parser.SourceFingerprint{}, err
	}
	return parser.SourceFingerprint{
		Key:     parser.FirstNonEmptyJSONLString(source.FingerprintKey, source.Key, path),
		Size:    snapshot.Size,
		MTimeNS: snapshot.Mtime,
		Hash:    snapshot.Hash,
	}, nil
}

func (s openHandsSourceSet) pathFromSource(source parser.SourceRef) (string, bool) {
	switch src := source.Opaque.(type) {
	case openHandsSource:
		return src.Path, src.Path != ""
	case *openHandsSource:
		if src != nil && src.Path != "" {
			return src.Path, true
		}
	}
	for _, candidate := range []string{
		source.DisplayPath,
		source.FingerprintKey,
		source.Key,
	} {
		if ref, ok := s.sourceForPath(candidate); ok {
			src := ref.Opaque.(openHandsSource)
			return src.Path, true
		}
	}
	return "", false
}

func (s openHandsSourceSet) sourceForPath(path string) (parser.SourceRef, bool) {
	for _, root := range s.roots {
		if source, ok := s.sourceForPathInRoot(root, path); ok {
			return source, true
		}
	}
	return parser.SourceRef{}, false
}

func (s openHandsSourceSet) sourceForPathInRoot(
	root string,
	path string,
) (parser.SourceRef, bool) {
	sessionDir, ok := openHandsSessionDirForPath(root, path)
	if !ok {
		return parser.SourceRef{}, false
	}
	return s.sourceRef(root, sessionDir)
}

func (s openHandsSourceSet) sourceRef(root, path string) (parser.SourceRef, bool) {
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	if !isOpenHandsSessionDir(path) {
		return parser.SourceRef{}, false
	}
	rel, err := filepath.Rel(root, path)
	if err != nil || rel == "." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return parser.SourceRef{}, false
	}
	parts := strings.Split(rel, string(filepath.Separator))
	if !isOpenHandsRelativeSessionParts(parts) {
		return parser.SourceRef{}, false
	}
	return parser.SourceRef{
		Provider:       parser.AgentOpenHands,
		Key:            path,
		DisplayPath:    path,
		FingerprintKey: path,
		Opaque: openHandsSource{
			Root: root,
			Path: path,
		},
	}, true
}

func isOpenHandsRelativeSessionParts(parts []string) bool {
	if len(parts) == 0 || len(parts)%2 == 0 {
		return false
	}
	for i := 0; i < len(parts); i += 2 {
		if !parser.IsValidSessionID(parts[i]) {
			return false
		}
		if i+1 < len(parts) && parts[i+1] != "subagents" {
			return false
		}
	}
	return true
}

func (s openHandsSourceSet) hasRoot(root string) bool {
	for _, configured := range s.roots {
		if parser.SamePath(root, configured) {
			return true
		}
	}
	return false
}

func openHandsSessionDirForPath(root, path string) (string, bool) {
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	rel, err := filepath.Rel(root, path)
	if err != nil || rel == "." || rel == ".." ||
		strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	parts := strings.Split(rel, string(filepath.Separator))
	if len(parts) == 0 {
		return "", false
	}
	// Walk any number of <conv>/subagents/<child> hops, then validate the
	// optional trailing file (<conv>/base_state.json, TASKS.json, or events/*.json).
	i := 0
	for i < len(parts) {
		if !parser.IsValidSessionID(parts[i]) {
			return "", false
		}
		sessionParts := parts[:i+1]
		rem := len(parts) - (i + 1)
		switch rem {
		case 0:
			return filepath.Join(append([]string{root}, sessionParts...)...), true
		case 1:
			if parts[i+1] == "base_state.json" || parts[i+1] == "TASKS.json" {
				return filepath.Join(append([]string{root}, sessionParts...)...), true
			}
			return "", false
		case 2:
			if parts[i+1] == "events" && filepath.Ext(parts[i+2]) == ".json" {
				return filepath.Join(append([]string{root}, sessionParts...)...), true
			}
			if parts[i+1] == "subagents" {
				i += 2
				continue
			}
			return "", false
		default:
			if parts[i+1] == "subagents" {
				i += 2
				continue
			}
			return "", false
		}
	}
	return "", false
}

func openHandsProviderCapabilities() parser.Capabilities {
	return parser.Capabilities{
		Source: parser.SourceCapabilities{
			DiscoverSources:      parser.CapabilitySupported,
			StreamingDiscovery:   parser.CapabilitySupported,
			WatchSources:         parser.CapabilitySupported,
			ClassifyChangedPath:  parser.CapabilitySupported,
			FindSource:           parser.CapabilitySupported,
			CompositeFingerprint: parser.CapabilitySupported,
			MultiFileStatHash:    parser.CapabilitySupported,
			MultiSessionSource:   parser.CapabilityNotApplicable,
			PerSessionErrors:     parser.CapabilityNotApplicable,
			ExcludedSessions:     parser.CapabilityNotApplicable,
			ForceReplaceOnParse:  parser.CapabilityNotApplicable,
		},
		Content: parser.ContentCapabilities{
			FirstMessage: parser.CapabilitySupported,
			Cwd:          parser.CapabilitySupported,
			Thinking:     parser.CapabilitySupported,
			ToolCalls:    parser.CapabilitySupported,
			ToolResults:  parser.CapabilitySupported,
			Model:        parser.CapabilitySupported,
		},
		Sync: parser.ProviderSyncSemantics{
			FingerprintHashRequiredForFreshness: true,
		},
	}
}
