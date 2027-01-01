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
		entries, err := os.ReadDir(root)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if !entry.IsDir() || !parser.IsValidSessionID(entry.Name()) {
				continue
			}
			sessionDir := filepath.Join(root, entry.Name())
			if source, ok := s.sourceRef(root, sessionDir); ok {
				parser.AddJSONLSource(source, &sources, seen)
			}
			subagentsDir := filepath.Join(sessionDir, "subagents")
			subEntries, err := os.ReadDir(subagentsDir)
			if err != nil {
				continue
			}
			for _, sub := range subEntries {
				if !sub.IsDir() || !parser.IsValidSessionID(sub.Name()) {
					continue
				}
				if source, ok := s.sourceRef(root, filepath.Join(subagentsDir, sub.Name())); ok {
					parser.AddJSONLSource(source, &sources, seen)
				}
			}
		}
	}
	parser.SortJSONLSources(sources)
	return sources, nil
}

func (s openHandsSourceSet) DiscoverEach(ctx context.Context, yield func(parser.SourceRef) error) error {
	for _, root := range s.roots {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := parser.StreamDirectoryEntries(ctx, root, func(entry os.DirEntry) error {
			if !entry.IsDir() || !parser.IsValidSessionID(entry.Name()) {
				return nil
			}
			sessionDir := filepath.Join(root, entry.Name())
			if source, ok := s.sourceRef(root, sessionDir); ok {
				if err := yield(source); err != nil {
					return err
				}
			}
			subagentsDir := filepath.Join(sessionDir, "subagents")
			return parser.StreamDirectoryEntries(ctx, subagentsDir, func(sub os.DirEntry) error {
				if !sub.IsDir() || !parser.IsValidSessionID(sub.Name()) {
					return nil
				}
				if source, ok := s.sourceRef(root, filepath.Join(subagentsDir, sub.Name())); ok {
					return yield(source)
				}
				return nil
			})
		})
		if err != nil {
			return err
		}
	}
	return nil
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
	if req.WatchRoot != "" {
		root := filepath.Clean(req.WatchRoot)
		if !s.hasRoot(root) {
			return nil, nil
		}
		source, ok := s.sourceForPathInRoot(root, req.Path)
		if !ok {
			return nil, nil
		}
		return []parser.SourceRef{source}, nil
	}
	for _, root := range s.roots {
		source, ok := s.sourceForPathInRoot(root, req.Path)
		if ok {
			return []parser.SourceRef{source}, nil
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

	entries, err := os.ReadDir(root)
	if err != nil {
		return ""
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		sessionDir := filepath.Join(root, entry.Name())
		if isOpenHandsSessionDir(sessionDir) &&
			normalizeOpenHandsSessionID(entry.Name()) ==
				normalizeOpenHandsSessionID(rawID) {
			return sessionDir
		}
		subagentsDir := filepath.Join(sessionDir, "subagents")
		for _, cand := range candidates {
			subDir := filepath.Join(subagentsDir, cand)
			if isOpenHandsSessionDir(subDir) {
				return subDir
			}
		}
		subEntries, err := os.ReadDir(subagentsDir)
		if err != nil {
			continue
		}
		for _, sub := range subEntries {
			if !sub.IsDir() {
				continue
			}
			subDir := filepath.Join(subagentsDir, sub.Name())
			if isOpenHandsSessionDir(subDir) &&
				normalizeOpenHandsSessionID(sub.Name()) ==
					normalizeOpenHandsSessionID(rawID) {
				return subDir
			}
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
	switch len(parts) {
	case 1:
		if !parser.IsValidSessionID(parts[0]) {
			return parser.SourceRef{}, false
		}
	case 3:
		if parts[1] != "subagents" || !parser.IsValidSessionID(parts[0]) || !parser.IsValidSessionID(parts[2]) {
			return parser.SourceRef{}, false
		}
	default:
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
	if len(parts) == 0 || !parser.IsValidSessionID(parts[0]) {
		return "", false
	}
	if len(parts) >= 3 && parts[1] == "subagents" {
		if !parser.IsValidSessionID(parts[2]) {
			return "", false
		}
		switch len(parts) {
		case 3:
		case 4:
			if parts[3] != "base_state.json" && parts[3] != "TASKS.json" {
				return "", false
			}
		case 5:
			if parts[3] != "events" || filepath.Ext(parts[4]) != ".json" {
				return "", false
			}
		default:
			return "", false
		}
		return filepath.Join(root, parts[0], "subagents", parts[2]), true
	}
	switch len(parts) {
	case 1:
	case 2:
		if parts[1] != "base_state.json" && parts[1] != "TASKS.json" {
			return "", false
		}
	case 3:
		if parts[1] != "events" || filepath.Ext(parts[2]) != ".json" {
			return "", false
		}
	default:
		return "", false
	}
	return filepath.Join(root, parts[0]), true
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
	}
}
