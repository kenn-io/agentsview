package codebuddy

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/claude"
	"go.kenn.io/agentsview/internal/parser/sourceset"
)

// CodeBuddy hosts two storage families under one provider and the codebuddy:
// ID prefix:
//
//   - IDE 4.x keeps each conversation as history/<ws>/<id>/index.json plus
//     messages/<msg>.json under CodeBuddyExtension/Data.
//   - CLI and IDE 5.x keep Claude-layout CBC JSONL transcripts under
//     <home>/projects/<project>/<session>.jsonl, with optional subagents/
//     and tool-results/ directories and an IDE catalog at <home>/codebuddy.db.
//
// The 5.x source set reuses the shared ClaudeSourceSet for discovery,
// watching, tool-result sidecar mapping, lookup, and composite fingerprinting.

var (
	_ parser.Provider                  = (*codebuddyProvider)(nil)
	_ parser.StreamingDiscoverer       = (*codebuddyProvider)(nil)
	_ parser.ScopedStreamingDiscoverer = (*codebuddyProvider)(nil)
	_ parser.WatchRootPlanner          = (*codebuddyProvider)(nil)
	_ parser.ParseSourceSizer          = (*codebuddyProvider)(nil)
)

type codebuddyProviderFactory struct {
	def parser.AgentDef
}

func NewProviderFactory(def parser.AgentDef) parser.ProviderFactory {
	return codebuddyProviderFactory{def: parser.CloneAgentDef(def)}
}

func (f codebuddyProviderFactory) Definition() parser.AgentDef {
	return parser.CloneAgentDef(f.def)
}

func (f codebuddyProviderFactory) Capabilities() parser.Capabilities {
	return codeBuddyProviderCapabilities()
}

func (f codebuddyProviderFactory) NewProvider(cfg parser.ProviderConfig) parser.Provider {
	cfg = cfg.Clone()
	legacyRoots, cbcRoots := splitCodeBuddyRoots(cfg.Roots)
	p := &codebuddyProvider{
		legacy: newCodeBuddySourceSet(legacyRoots),
		cbc:    newCodeBuddyCBCSourceSet(cbcRoots),
	}
	p.ProviderBase = parser.ProviderBase{
		Def:    parser.CloneAgentDef(f.def),
		Caps:   codeBuddyProviderCapabilities(),
		Config: cfg,
	}
	return p
}

// splitCodeBuddyRoots assigns each configured root to a storage family. A
// directory named projects is a CBC root; a directory holding projects/ is a
// CodeBuddy home whose transcripts live in projects/ (and also stays a 4.x
// root when it holds history/); every other root keeps the 4.x layout.
func splitCodeBuddyRoots(roots []string) (legacy, cbc []string) {
	for _, root := range roots {
		if strings.HasPrefix(root, "s3://") {
			legacy = append(legacy, root)
			continue
		}
		clean := filepath.Clean(root)
		switch {
		case filepath.Base(clean) == "projects":
			cbc = append(cbc, clean)
		case isDirPath(filepath.Join(clean, "projects")):
			cbc = append(cbc, filepath.Join(clean, "projects"))
			if isDirPath(filepath.Join(clean, "history")) {
				legacy = append(legacy, root)
			}
		default:
			legacy = append(legacy, root)
		}
	}
	return legacy, cbc
}

func isDirPath(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info != nil && info.IsDir()
}

type codebuddyProvider struct {
	parser.ProviderBase
	legacy codeBuddySourceSet
	cbc    codebuddyCBCSourceSet
}

func (p *codebuddyProvider) Discover(ctx context.Context) ([]parser.SourceRef, error) {
	cbcSources, err := p.cbc.Discover(ctx)
	if err != nil {
		return nil, err
	}
	legacySources, err := p.legacy.Discover(ctx)
	if err != nil {
		return nil, err
	}
	return append(cbcSources, legacySources...), nil
}

func (p *codebuddyProvider) DiscoverEach(
	ctx context.Context, yield func(parser.SourceRef) error,
) error {
	cbcErr := p.cbc.DiscoverEach(ctx, yield)
	if cbcErr != nil {
		if _, incomplete := errors.AsType[parser.DiscoveryIncompleteError](cbcErr); !incomplete || ctx.Err() != nil {
			return cbcErr
		}
	}
	return errors.Join(cbcErr, p.legacy.DiscoverEach(ctx, yield))
}

func (p *codebuddyProvider) DiscoverScopesEach(
	ctx context.Context, scopes []parser.ReconciliationScope, yield func(parser.SourceRef) error,
) error {
	cbcErr := p.cbc.DiscoverScopesEach(ctx, scopes, yield)
	if cbcErr != nil {
		if _, incomplete := errors.AsType[parser.DiscoveryIncompleteError](cbcErr); !incomplete || ctx.Err() != nil {
			return cbcErr
		}
	}
	return errors.Join(cbcErr, p.legacy.DiscoverScopesEach(ctx, scopes, yield))
}

func (p *codebuddyProvider) WatchPlan(ctx context.Context) (parser.WatchPlan, error) {
	cbcPlan, err := p.cbc.WatchPlan(ctx)
	if err != nil {
		return parser.WatchPlan{}, err
	}
	legacyPlan, err := p.legacy.WatchPlan(ctx)
	if err != nil {
		return parser.WatchPlan{}, err
	}
	return parser.WatchPlan{Roots: append(cbcPlan.Roots, legacyPlan.Roots...)}, nil
}

func (p *codebuddyProvider) WatchRoots(ctx context.Context) ([]parser.WatchRoot, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cbcPlan, err := p.cbc.WatchPlan(ctx)
	if err != nil {
		return nil, err
	}
	legacyRoots, err := p.legacy.WatchRoots(ctx)
	if err != nil {
		return nil, err
	}
	return append(parser.WatchRootMetadata(cbcPlan.Roots), legacyRoots...), nil
}

func (p *codebuddyProvider) SourcesForChangedPath(
	ctx context.Context, req parser.ChangedPathRequest,
) ([]parser.SourceRef, error) {
	cbcSources, err := p.cbc.SourcesForChangedPath(ctx, req)
	if err != nil {
		return nil, err
	}
	if len(cbcSources) > 0 {
		return cbcSources, nil
	}
	return p.legacy.SourcesForChangedPath(ctx, req)
}

func (p *codebuddyProvider) FindSource(
	ctx context.Context, req parser.FindSourceRequest,
) (parser.SourceRef, bool, error) {
	req = parser.ProviderFindRequestWithRawSessionID(p.Def, req)
	if src, ok, err := p.cbc.FindSource(ctx, req); ok || err != nil {
		return src, ok, err
	}
	return p.legacy.FindSource(ctx, req)
}

func (p *codebuddyProvider) isCBC(source parser.SourceRef) bool {
	switch source.Opaque.(type) {
	case claude.ClaudeSource, *claude.ClaudeSource:
		return true
	case sourceset.JSONLSource, *sourceset.JSONLSource:
		return false
	case sourceset.MaterializedFileSource:
		return strings.HasSuffix(source.DisplayPath, ".jsonl") ||
			strings.HasSuffix(source.Key, ".jsonl")
	default:
		_, ok := p.cbc.PathFromSource(source)
		return ok
	}
}

func (p *codebuddyProvider) Fingerprint(
	ctx context.Context, source parser.SourceRef,
) (parser.SourceFingerprint, error) {
	if p.isCBC(source) {
		return p.cbc.Fingerprint(ctx, source)
	}
	return p.legacy.Fingerprint(ctx, source)
}

func (p *codebuddyProvider) ParseSourceSize(
	ctx context.Context, source parser.SourceRef,
) (int64, error) {
	if !p.isCBC(source) {
		return 0, parser.ErrUseDefaultParseSourceSize
	}
	path, ok := p.cbc.PathFromSource(source)
	if !ok {
		return 0, errors.New("codebuddy source path unavailable")
	}
	return claude.ClaudeLayoutParseSourceSize(ctx, []string{path})
}

func (p *codebuddyProvider) Parse(
	ctx context.Context, req parser.ParseRequest,
) (parser.ParseOutcome, error) {
	req.Machine = parser.FirstNonEmptyJSONLString(req.Machine, p.Config.Machine)
	if p.isCBC(req.Source) {
		return p.cbc.Parse(ctx, req)
	}
	if p.legacySuperseded(ctx, req.Source) {
		return parser.ParseOutcome{ResultSetComplete: true, SkipReason: parser.SkipNoSession}, nil
	}
	return p.legacy.Parse(ctx, req)
}

// legacySuperseded reports whether a non-empty 5.x transcript with the same
// conversation ID already exists on disk, so a converted 4.x manifest does not
// compete with it for the same session ID.
func (p *codebuddyProvider) legacySuperseded(ctx context.Context, source parser.SourceRef) bool {
	if len(p.cbc.Roots) == 0 {
		return false
	}
	path, ok, err := p.legacy.PathFromSource(ctx, source)
	if err != nil || !ok || filepath.Base(path) != "index.json" {
		return false
	}
	id := filepath.Base(filepath.Dir(path))
	cbcSrc, found, err := p.cbc.FindSource(ctx, parser.FindSourceRequest{RawSessionID: id})
	if err != nil || !found {
		return false
	}
	cbcPath, ok := p.cbc.PathFromSource(cbcSrc)
	if !ok {
		return false
	}
	info, err := os.Stat(cbcPath)
	return err == nil && info != nil && info.Mode().IsRegular() && info.Size() > 0
}

func (p *codebuddyProvider) ResolveReconciliationScopes(
	_ context.Context, req parser.ReconciliationScopeRequest,
) (parser.ReconciliationScopePlan, error) {
	roots := append(append([]string(nil), p.cbc.Roots...), p.legacy.Roots...)
	requested := make([]string, 0, len(req.Roots))
	for _, root := range req.Roots {
		legacy, cbc := splitCodeBuddyRoots([]string{root})
		if len(cbc) == 0 {
			requested = append(requested, root)
			continue
		}
		requested = append(requested, cbc...)
		requested = append(requested, legacy...)
	}
	if err := parser.ValidateReconciliationScopeRoots(p.Def.Type, roots, requested); err != nil {
		return parser.ReconciliationScopePlan{}, err
	}
	return parser.DirectoryReconciliationScopePlan(roots, requested), nil
}

// --- CodeBuddy CLI / IDE 5.x (Claude projects layout) ---

type codebuddyCBCSourceSet struct {
	claude.ClaudeSourceSet
}

func newCodeBuddyCBCSourceSet(roots []string) codebuddyCBCSourceSet {
	return codebuddyCBCSourceSet{
		ClaudeSourceSet: claude.NewClaudeLayoutSourceSet(claudeLayoutSpecCodeBuddyCBC(), roots),
	}
}

func claudeLayoutSpecCodeBuddyCBC() claude.ClaudeLayoutSpec {
	return claude.ClaudeLayoutSpec{
		Agent:          parser.AgentCodeBuddy,
		DirLabel:       "CodeBuddy project directory",
		DebounceScope:  "cbc-projects",
		ListFiles:      CodeBuddyCBCProjectSessionFiles,
		SidecarSources: true,
	}
}

func (s codebuddyCBCSourceSet) FindSource(
	ctx context.Context, req parser.FindSourceRequest,
) (parser.SourceRef, bool, error) {
	if err := ctx.Err(); err != nil {
		return parser.SourceRef{}, false, err
	}
	if sessionID, agentID, isSubagent := strings.Cut(req.RawSessionID, ":subagent:"); isSubagent {
		if !parser.IsValidSessionID(sessionID) || !parser.IsValidSessionID(agentID) {
			return parser.SourceRef{}, false, nil
		}
		for _, root := range s.Roots {
			projects, err := os.ReadDir(root)
			if err != nil {
				continue
			}
			for _, project := range projects {
				if !parser.IsDirOrSymlink(project, root) {
					continue
				}
				candidate := filepath.Join(root, project.Name(), sessionID, "subagents", agentID+".jsonl")
				if source, ok := s.SourceRef(root, candidate); ok {
					return source, true, nil
				}
			}
		}
		return parser.SourceRef{}, false, nil
	}
	return s.ClaudeSourceSet.FindSource(ctx, req)
}

func (s codebuddyCBCSourceSet) Parse(
	ctx context.Context, req parser.ParseRequest,
) (parser.ParseOutcome, error) {
	if err := ctx.Err(); err != nil {
		return parser.ParseOutcome{}, err
	}
	path, ok := s.PathFromSource(req.Source)
	if !ok {
		return parser.ParseOutcome{}, errors.New("codebuddy source path unavailable")
	}
	var root string
	if src, ok := req.Source.Opaque.(claude.ClaudeSource); ok {
		root = src.Root
	} else if src, ok := req.Source.Opaque.(*claude.ClaudeSource); ok && src != nil {
		root = src.Root
	}
	persisted := func(ctx context.Context, p string) (string, bool, error) {
		if req.StoredPathResolver != nil {
			if local, ok := req.StoredPathResolver(p); ok {
				p = local
			} else if req.Machine != "" {
				if local, ok := req.StoredPathResolver(req.Machine + ":" + p); ok {
					p = local
				}
			}
		}
		return claude.ReadClaudePersistedToolResultContext(ctx, path, p)
	}
	result, ok, err := parseCodeBuddyCBCFile(ctx, codebuddyCBCParseInput{
		root:      root,
		path:      path,
		project:   req.Source.ProjectHint,
		machine:   req.Machine,
		persisted: persisted,
	})
	if err != nil {
		return parser.ParseOutcome{}, err
	}
	if !ok {
		return parser.ParseOutcome{ResultSetComplete: true, SkipReason: parser.SkipNoSession}, nil
	}
	// Do not replace an archived conversation with an empty parse when only an
	// unfinished first line has been flushed to disk.
	if result.Session.IsTruncated && len(result.Messages) == 0 {
		return parser.ParseOutcome{ResultSetComplete: false}, nil
	}
	if req.Fingerprint.Hash != "" {
		result.Session.File.Hash = req.Fingerprint.Hash
	}
	if req.Fingerprint.Size > 0 {
		result.Session.File.Size = req.Fingerprint.Size
	}
	if req.Fingerprint.MTimeNS > 0 {
		result.Session.File.Mtime = req.Fingerprint.MTimeNS
	}
	return parser.ParseOutcome{
		Results: []parser.ParseResultOutcome{{
			Result:      result,
			DataVersion: parser.DataVersionCurrent,
		}},
		ResultSetComplete: true,
		ForceReplace:      true,
	}, nil
}

// --- CodeBuddy IDE 4.x (legacy manifest layout) ---

type codeBuddySourceSet struct {
	sourceset.JSONLSourceSet
}

func newCodeBuddySourceSet(roots []string) codeBuddySourceSet {
	return codeBuddySourceSet{sourceset.NewJSONLSourceSet(parser.AgentCodeBuddy, roots,
		sourceset.WithRecursive(),
		sourceset.WithExtensions(".json"),
		sourceset.WithContentHashing(),
		sourceset.WithIncludePath(isCodeBuddySourcePath),
		sourceset.WithProjectHint(codeBuddyProjectHintFromPath),
		sourceset.WithSessionIDFromPath(codeBuddySessionIDFromPath),
		sourceset.WithLookupIDValid(isCodeBuddyLookupID),
		sourceset.WithParseFile(codeBuddyParseFile),
		sourceset.WithForceReplace(),
		sourceset.WithCompanionFiles(codeBuddyCompanionFiles),
		sourceset.WithCompanionTranscript(codeBuddyCompanionTranscript),
	)}
}

// SourcesForChangedPath resolves workspace metadata to its immediate session
// children, and message files to their owning manifest, even after a file is
// gone.
func (s codeBuddySourceSet) SourcesForChangedPath(ctx context.Context, req parser.ChangedPathRequest) ([]parser.SourceRef, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	path := filepath.Clean(req.Path)
	allowed := false
	for _, root := range s.Roots {
		if s.PathAllowedByRoot(root, path) && (req.WatchRoot == "" || parser.SamePath(root, req.WatchRoot)) {
			allowed = true
			break
		}
	}
	if !allowed {
		return nil, nil
	}
	if filepath.Ext(path) == ".json" && filepath.Base(filepath.Dir(path)) == "messages" {
		req.Path = filepath.Join(filepath.Dir(filepath.Dir(path)), "index.json")
		return s.JSONLSourceSet.SourcesForChangedPath(ctx, req)
	}
	wsDir := filepath.Dir(path)
	if filepath.Base(path) == "index.json" && filepath.Base(filepath.Dir(wsDir)) == "history" {
		entries, err := os.ReadDir(wsDir)
		if os.IsNotExist(err) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		var sources []parser.SourceRef
		for _, entry := range entries {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if !entry.IsDir() {
				continue
			}
			child := req
			child.Path = filepath.Join(wsDir, entry.Name(), "index.json")
			// Only existing sessions own workspace metadata; a metadata event
			// must not manufacture tombstones for unrelated directories.
			if _, err := os.Stat(child.Path); os.IsNotExist(err) {
				continue
			}
			found, err := s.JSONLSourceSet.SourcesForChangedPath(ctx, child)
			if err != nil {
				return nil, err
			}
			sources = append(sources, found...)
		}
		return sources, nil
	}
	return s.JSONLSourceSet.SourcesForChangedPath(ctx, req)
}

func codeBuddyParseFile(
	ctx context.Context, path string, req parser.ParseRequest,
) ([]parser.ParseResult, []string, error) {
	sess, msgs, err := parseCodeBuddySession(ctx, path, req.Source.ProjectHint, req.Machine)
	if err != nil {
		return nil, nil, err
	}
	if sess == nil {
		return nil, nil, nil
	}
	if req.Fingerprint.Hash != "" {
		sess.File.Hash = req.Fingerprint.Hash
	}
	if req.Fingerprint.Size > 0 {
		sess.File.Size = req.Fingerprint.Size
	}
	if req.Fingerprint.MTimeNS > 0 {
		sess.File.Mtime = req.Fingerprint.MTimeNS
	}
	return []parser.ParseResult{{Session: *sess, Messages: msgs}}, nil, nil
}

func isCodeBuddySourcePath(root, path string) bool {
	if filepath.Base(path) != "index.json" {
		return false
	}
	sessionDir := filepath.Dir(path)
	sessionID := filepath.Base(sessionDir)
	if !parser.IsValidSessionID(sessionID) {
		return false
	}
	wsDir := filepath.Dir(sessionDir)
	wsID := filepath.Base(wsDir)
	if !parser.IsValidSessionID(wsID) {
		return false
	}
	historyDir := filepath.Dir(wsDir)
	return filepath.Base(historyDir) == "history"
}

func codeBuddyProjectHintFromPath(root, path string) string {
	sessionDir := filepath.Dir(path)
	wsDir := filepath.Dir(sessionDir)
	return filepath.Base(wsDir)
}

func codeBuddySessionIDFromPath(root, path string) string {
	sessionDir := filepath.Dir(path)
	return filepath.Base(sessionDir)
}

func isCodeBuddyLookupID(rawID string) bool {
	rawID = strings.TrimPrefix(rawID, "codebuddy:")
	return parser.IsValidSessionID(rawID)
}

func codeBuddyCompanionFiles(indexPath string) []string {
	sessionDir := filepath.Dir(indexPath)
	wsDir := filepath.Dir(sessionDir)
	var companions []string

	wsIndex := filepath.Join(wsDir, "index.json")
	if _, err := os.Stat(wsIndex); err == nil {
		companions = append(companions, wsIndex)
	}

	msgDir := filepath.Join(sessionDir, "messages")
	entries, err := os.ReadDir(msgDir)
	if err == nil {
		for _, e := range entries {
			if !e.IsDir() && strings.HasSuffix(e.Name(), ".json") {
				companions = append(companions, filepath.Join(msgDir, e.Name()))
			}
		}
	}
	return companions
}

func codeBuddyCompanionTranscript(companionPath string) (string, bool) {
	dir := filepath.Dir(companionPath)
	if filepath.Base(dir) == "messages" {
		sessionDir := filepath.Dir(dir)
		transcript := filepath.Join(sessionDir, "index.json")
		if _, err := os.Stat(transcript); err == nil {
			return transcript, true
		}
	}
	return "", false
}

func codeBuddyProviderCapabilities() parser.Capabilities {
	src := sourceset.JSONLFileProviderSourceCapabilities()
	src.StreamingDiscovery = parser.CapabilitySupported
	src.WatchRoots = parser.CapabilitySupported
	src.ForceReplaceOnParse = parser.CapabilitySupported
	return parser.Capabilities{
		Source: src,
		Sync: parser.ProviderSyncSemantics{
			FingerprintHashRequiredForFreshness: true,
			FingerprintHashInCacheKey:           true,
		},
		Content: parser.ContentCapabilities{
			FirstMessage:         parser.CapabilitySupported,
			SessionName:          parser.CapabilitySupported,
			Cwd:                  parser.CapabilitySupported,
			Relationships:        parser.CapabilitySupported,
			Subagents:            parser.CapabilitySupported,
			Thinking:             parser.CapabilitySupported,
			ToolCalls:            parser.CapabilitySupported,
			ToolResults:          parser.CapabilitySupported,
			PerMessageTokenUsage: parser.CapabilitySupported,
			TerminationStatus:    parser.CapabilitySupported,
			MalformedLineCount:   parser.CapabilitySupported,
			TruncationStatus:     parser.CapabilitySupported,
			Model:                parser.CapabilitySupported,
			StopReason:           parser.CapabilitySupported,
		},
	}
}
