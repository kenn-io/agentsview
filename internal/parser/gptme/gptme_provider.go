package gptme

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/sourceset"
)

type gptmeProviderFactory struct {
	def parser.AgentDef
}

func NewProviderFactory(def parser.AgentDef) parser.ProviderFactory {
	return gptmeProviderFactory{def: parser.CloneAgentDef(def)}
}

func (f gptmeProviderFactory) Definition() parser.AgentDef {
	return parser.CloneAgentDef(f.def)
}

func (f gptmeProviderFactory) Capabilities() parser.Capabilities {
	return gptmeProviderCapabilities()
}

func (f gptmeProviderFactory) NewProvider(cfg parser.ProviderConfig) parser.Provider {
	cfg = cfg.Clone()
	return &gptmeProvider{
		Def:     parser.CloneAgentDef(f.def),
		Caps:    gptmeProviderCapabilities(),
		Config:  cfg,
		sources: newGptmeSourceSet(cfg.Roots),
	}
}

type gptmeProvider struct {
	parser.ProviderBase
	sources sourceset.JSONLSourceSet
}

func (p *gptmeProvider) Discover(ctx context.Context) ([]parser.SourceRef, error) {
	sources, err := p.sources.Discover(ctx)
	if err != nil {
		return nil, err
	}
	return p.filterSources(sources), nil
}

func (p *gptmeProvider) DiscoverEach(ctx context.Context, yield func(parser.SourceRef) error) error {
	return p.sources.DiscoverEach(ctx, func(source parser.SourceRef) error {
		if !p.isSource(source) {
			return nil
		}
		return yield(source)
	})
}

func (p *gptmeProvider) WatchPlan(ctx context.Context) (parser.WatchPlan, error) {
	return p.sources.WatchPlan(ctx)
}

func (p *gptmeProvider) SourcesForChangedPath(
	ctx context.Context,
	req parser.ChangedPathRequest,
) ([]parser.SourceRef, error) {
	sources, err := p.sources.SourcesForChangedPath(ctx, req)
	if err != nil {
		return nil, err
	}
	filtered := p.filterSources(sources)
	if len(filtered) > 0 {
		return filtered, nil
	}
	source, ok := p.sourceForEventPath(req)
	if !ok {
		return nil, nil
	}
	return []parser.SourceRef{source}, nil
}

func (p *gptmeProvider) FindSource(
	ctx context.Context,
	req parser.FindSourceRequest,
) (parser.SourceRef, bool, error) {
	if err := ctx.Err(); err != nil {
		return parser.SourceRef{}, false, err
	}
	for _, path := range []string{
		req.StoredFilePath,
		req.FingerprintKey,
	} {
		if path == "" {
			continue
		}
		if source, ok, err := p.sourceForExistingPath(ctx, path); err != nil {
			return parser.SourceRef{}, false, err
		} else if ok {
			return source, true, nil
		}
	}
	for _, id := range []string{
		req.RawSessionID,
		p.rawSessionIDFromFull(req.FullSessionID),
	} {
		if id == "" {
			continue
		}
		if source, ok, err := p.sourceForSessionID(ctx, id); err != nil {
			return parser.SourceRef{}, false, err
		} else if ok {
			return source, true, nil
		}
	}
	return parser.SourceRef{}, false, nil
}

func (p *gptmeProvider) sourceForExistingPath(
	ctx context.Context,
	path string,
) (parser.SourceRef, bool, error) {
	source, ok, err := p.sources.SourceForPath(ctx, path)
	if err != nil {
		return parser.SourceRef{}, false, err
	}
	if ok && p.isSource(source) {
		return source, true, nil
	}
	return parser.SourceRef{}, false, nil
}

func (p *gptmeProvider) sourceForSessionID(
	ctx context.Context,
	id string,
) (parser.SourceRef, bool, error) {
	for _, root := range p.Config.Roots {
		path := filepath.Join(root, id, "conversation.jsonl")
		if source, ok, err := p.sourceForExistingPath(ctx, path); err != nil {
			return parser.SourceRef{}, false, err
		} else if ok {
			return source, true, nil
		}
	}
	return parser.SourceRef{}, false, nil
}

func (p *gptmeProvider) rawSessionIDFromFull(id string) string {
	if id == "" {
		return ""
	}
	_, rawID := parser.StripHostPrefix(id)
	if !strings.HasPrefix(rawID, p.Def.IDPrefix) {
		return ""
	}
	return strings.TrimPrefix(rawID, p.Def.IDPrefix)
}

func (p *gptmeProvider) sourceForEventPath(req parser.ChangedPathRequest) (parser.SourceRef, bool) {
	if req.Path == "" {
		return parser.SourceRef{}, false
	}
	if req.WatchRoot != "" {
		root := filepath.Clean(req.WatchRoot)
		if !p.hasRoot(root) {
			return parser.SourceRef{}, false
		}
		return gptmeSourceRef(root, filepath.Clean(req.Path))
	}
	for _, root := range p.Config.Roots {
		if source, ok := gptmeSourceRef(root, filepath.Clean(req.Path)); ok {
			return source, true
		}
	}
	return parser.SourceRef{}, false
}

func (p *gptmeProvider) hasRoot(root string) bool {
	for _, configured := range p.Config.Roots {
		if parser.SamePath(configured, root) {
			return true
		}
	}
	return false
}

func (p *gptmeProvider) Fingerprint(
	ctx context.Context,
	source parser.SourceRef,
) (parser.SourceFingerprint, error) {
	return p.sources.Fingerprint(ctx, source)
}

func (p *gptmeProvider) Parse(
	ctx context.Context,
	req parser.ParseRequest,
) (parser.ParseOutcome, error) {
	if err := ctx.Err(); err != nil {
		return parser.ParseOutcome{}, err
	}
	path, ok, err := p.sources.PathFromSource(ctx, req.Source)
	if err != nil {
		return parser.ParseOutcome{}, err
	}
	if !ok {
		return parser.ParseOutcome{}, errors.New("gptme source path unavailable")
	}
	machine := parser.FirstNonEmptyJSONLString(req.Machine, p.Config.Machine)
	sess, msgs, events, err := p.parseSession(ctx, path, machine)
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
				Session:     *sess,
				Messages:    msgs,
				UsageEvents: events,
			},
			DataVersion: parser.DataVersionCurrent,
		}},
		ResultSetComplete: true,
	}, nil
}

func (p *gptmeProvider) filterSources(sources []parser.SourceRef) []parser.SourceRef {
	if len(sources) == 0 {
		return nil
	}
	filtered := sources[:0]
	for _, source := range sources {
		if p.isSource(source) {
			filtered = append(filtered, source)
		}
	}
	return filtered
}

func (p *gptmeProvider) isSource(source parser.SourceRef) bool {
	src, ok := source.Opaque.(sourceset.JSONLSource)
	if !ok {
		return false
	}
	return isGptmeConversationPath(src.Root, src.Path)
}

func newGptmeSourceSet(roots []string) sourceset.JSONLSourceSet {
	return sourceset.NewJSONLSourceSet(parser.AgentGptme, roots,
		sourceset.WithRecursive(),
		sourceset.WithContentHashing(),
		sourceset.WithSymlinkFollowing(),
		sourceset.WithInclude(func(path string, info os.FileInfo) bool {
			return !info.IsDir() && filepath.Base(path) == "conversation.jsonl"
		}),
		sourceset.WithProjectHint(func(root, path string) string {
			sessionID := gptmeSessionIDFromPath(root, path)
			if sessionID == "" {
				return ""
			}
			return gptmeProjectFromSessionName(sessionID)
		}),
		sourceset.WithSessionIDFromPath(gptmeSessionIDFromPath),
	)
}

func gptmeProviderCapabilities() parser.Capabilities {
	return sourceset.WithPollMetadataScan(parser.Capabilities{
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
			FirstMessage:         parser.CapabilitySupported,
			Model:                parser.CapabilitySupported,
			PerMessageTokenUsage: parser.CapabilitySupported,
			AggregateUsageEvents: parser.CapabilitySupported,
		},
	})
}

func isGptmeConversationPath(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}
	parts := strings.Split(rel, string(filepath.Separator))
	return len(parts) == 2 && parts[1] == "conversation.jsonl" &&
		parts[0] != "." && parts[0] != ".." && parts[0] != ""
}

func gptmeSessionIDFromPath(root, path string) string {
	if !isGptmeConversationPath(root, path) {
		return ""
	}
	return filepath.Base(filepath.Dir(path))
}

func gptmeSourceRef(root, path string) (parser.SourceRef, bool) {
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	if !isGptmeConversationPath(root, path) {
		return parser.SourceRef{}, false
	}
	sessionID := gptmeSessionIDFromPath(root, path)
	return parser.SourceRef{
		Provider:       parser.AgentGptme,
		Key:            path,
		DisplayPath:    path,
		FingerprintKey: path,
		ProjectHint:    gptmeProjectFromSessionName(sessionID),
		Opaque: sourceset.JSONLSource{
			Root:    root,
			Path:    path,
			RelPath: filepath.Join(sessionID, "conversation.jsonl"),
		},
	}, true
}
