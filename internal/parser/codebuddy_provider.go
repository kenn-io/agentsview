package parser

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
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
// The 5.x source set reuses the shared claudeSourceSet for discovery,
// watching, tool-result sidecar mapping, lookup, and composite fingerprinting.

var (
	_ Provider                  = (*codebuddyProvider)(nil)
	_ StreamingDiscoverer       = (*codebuddyProvider)(nil)
	_ ScopedStreamingDiscoverer = (*codebuddyProvider)(nil)
	_ WatchRootPlanner          = (*codebuddyProvider)(nil)
	_ ParseSourceSizer          = (*codebuddyProvider)(nil)
)

type codebuddyProviderFactory struct {
	def AgentDef
}

func newCodeBuddyProviderFactory(def AgentDef) ProviderFactory {
	return codebuddyProviderFactory{def: cloneAgentDef(def)}
}

func (f codebuddyProviderFactory) Definition() AgentDef {
	return cloneAgentDef(f.def)
}

func (f codebuddyProviderFactory) Capabilities() Capabilities {
	return codeBuddyProviderCapabilities()
}

func (f codebuddyProviderFactory) NewProvider(cfg ProviderConfig) Provider {
	cfg = cfg.Clone()
	legacyRoots, cbcRoots := splitCodeBuddyRoots(cfg.Roots)
	p := &codebuddyProvider{
		legacy: newCodeBuddySourceSet(legacyRoots),
		cbc:    newCodeBuddyCBCSourceSet(cbcRoots),
	}
	p.ProviderBase = ProviderBase{
		Def:    cloneAgentDef(f.def),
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
	ProviderBase
	legacy codeBuddySourceSet
	cbc    codebuddyCBCSourceSet
}

func (p *codebuddyProvider) Discover(ctx context.Context) ([]SourceRef, error) {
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
	ctx context.Context, yield func(SourceRef) error,
) error {
	cbcErr := p.cbc.DiscoverEach(ctx, yield)
	if cbcErr != nil {
		if _, incomplete := errors.AsType[DiscoveryIncompleteError](cbcErr); !incomplete || ctx.Err() != nil {
			return cbcErr
		}
	}
	return errors.Join(cbcErr, p.legacy.DiscoverEach(ctx, yield))
}

func (p *codebuddyProvider) DiscoverScopesEach(
	ctx context.Context, scopes []ReconciliationScope, yield func(SourceRef) error,
) error {
	cbcErr := p.cbc.DiscoverScopesEach(ctx, scopes, yield)
	if cbcErr != nil {
		if _, incomplete := errors.AsType[DiscoveryIncompleteError](cbcErr); !incomplete || ctx.Err() != nil {
			return cbcErr
		}
	}
	return errors.Join(cbcErr, p.legacy.DiscoverScopesEach(ctx, scopes, yield))
}

func (p *codebuddyProvider) WatchPlan(ctx context.Context) (WatchPlan, error) {
	cbcPlan, err := p.cbc.WatchPlan(ctx)
	if err != nil {
		return WatchPlan{}, err
	}
	legacyPlan, err := p.legacy.WatchPlan(ctx)
	if err != nil {
		return WatchPlan{}, err
	}
	return WatchPlan{Roots: append(cbcPlan.Roots, legacyPlan.Roots...)}, nil
}

func (p *codebuddyProvider) WatchRoots(ctx context.Context) ([]WatchRoot, error) {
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
	return append(watchRootMetadata(cbcPlan.Roots), legacyRoots...), nil
}

func (p *codebuddyProvider) SourcesForChangedPath(
	ctx context.Context, req ChangedPathRequest,
) ([]SourceRef, error) {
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
	ctx context.Context, req FindSourceRequest,
) (SourceRef, bool, error) {
	req = ProviderFindRequestWithRawSessionID(p.Def, req)
	if src, ok, err := p.cbc.FindSource(ctx, req); ok || err != nil {
		return src, ok, err
	}
	return p.legacy.FindSource(ctx, req)
}

func (p *codebuddyProvider) isCBC(source SourceRef) bool {
	switch source.Opaque.(type) {
	case claudeSource, *claudeSource:
		return true
	case JSONLSource, *JSONLSource:
		return false
	case MaterializedFileSource:
		return strings.HasSuffix(source.DisplayPath, ".jsonl") ||
			strings.HasSuffix(source.Key, ".jsonl")
	default:
		_, ok := p.cbc.pathFromSource(source)
		return ok
	}
}

func (p *codebuddyProvider) Fingerprint(
	ctx context.Context, source SourceRef,
) (SourceFingerprint, error) {
	if p.isCBC(source) {
		return p.cbc.Fingerprint(ctx, source)
	}
	return p.legacy.Fingerprint(ctx, source)
}

func (p *codebuddyProvider) ParseSourceSize(
	ctx context.Context, source SourceRef,
) (int64, error) {
	if !p.isCBC(source) {
		return 0, ErrUseDefaultParseSourceSize
	}
	path, ok := p.cbc.pathFromSource(source)
	if !ok {
		return 0, errors.New("codebuddy source path unavailable")
	}
	return claudeLayoutParseSourceSize(ctx, []string{path})
}

func (p *codebuddyProvider) Parse(
	ctx context.Context, req ParseRequest,
) (ParseOutcome, error) {
	req.Machine = firstNonEmptyJSONLString(req.Machine, p.Config.Machine)
	if p.isCBC(req.Source) {
		return p.cbc.Parse(ctx, req)
	}
	if p.legacySuperseded(ctx, req.Source) {
		return ParseOutcome{ResultSetComplete: true, SkipReason: SkipNoSession}, nil
	}
	return p.legacy.Parse(ctx, req)
}

// legacySuperseded reports whether a non-empty 5.x transcript with the same
// conversation ID already exists on disk, so a converted 4.x manifest does not
// compete with it for the same session ID.
func (p *codebuddyProvider) legacySuperseded(ctx context.Context, source SourceRef) bool {
	if len(p.cbc.roots) == 0 {
		return false
	}
	path, ok, err := p.legacy.pathFromSource(ctx, source)
	if err != nil || !ok || filepath.Base(path) != "index.json" {
		return false
	}
	id := filepath.Base(filepath.Dir(path))
	cbcSrc, found, err := p.cbc.FindSource(ctx, FindSourceRequest{RawSessionID: id})
	if err != nil || !found {
		return false
	}
	cbcPath, ok := p.cbc.pathFromSource(cbcSrc)
	if !ok {
		return false
	}
	info, err := os.Stat(cbcPath)
	return err == nil && info != nil && info.Mode().IsRegular() && info.Size() > 0
}

func (p *codebuddyProvider) ResolveReconciliationScopes(
	_ context.Context, req ReconciliationScopeRequest,
) (ReconciliationScopePlan, error) {
	roots := append(append([]string(nil), p.cbc.roots...), p.legacy.roots...)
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
	if err := ValidateReconciliationScopeRoots(p.Def.Type, roots, requested); err != nil {
		return ReconciliationScopePlan{}, err
	}
	return directoryReconciliationScopePlan(roots, requested), nil
}

// --- CodeBuddy CLI / IDE 5.x (Claude projects layout) ---

type codebuddyCBCSourceSet struct {
	claudeSourceSet
}

func newCodeBuddyCBCSourceSet(roots []string) codebuddyCBCSourceSet {
	return codebuddyCBCSourceSet{
		claudeSourceSet: newClaudeLayoutSourceSet(claudeLayoutSpecCodeBuddyCBC(), roots),
	}
}

func claudeLayoutSpecCodeBuddyCBC() claudeLayoutSpec {
	return claudeLayoutSpec{
		agent:          AgentCodeBuddy,
		dirLabel:       "CodeBuddy project directory",
		debounceScope:  "cbc-projects",
		listFiles:      CodeBuddyCBCProjectSessionFiles,
		sidecarSources: true,
	}
}

func (s codebuddyCBCSourceSet) FindSource(
	ctx context.Context, req FindSourceRequest,
) (SourceRef, bool, error) {
	if err := ctx.Err(); err != nil {
		return SourceRef{}, false, err
	}
	if sessionID, agentID, isSubagent := strings.Cut(req.RawSessionID, ":subagent:"); isSubagent {
		if !IsValidSessionID(sessionID) || !IsValidSessionID(agentID) {
			return SourceRef{}, false, nil
		}
		for _, root := range s.roots {
			projects, err := os.ReadDir(root)
			if err != nil {
				continue
			}
			for _, project := range projects {
				if !isDirOrSymlink(project, root) {
					continue
				}
				candidate := filepath.Join(root, project.Name(), sessionID, "subagents", agentID+".jsonl")
				if source, ok := s.sourceRef(root, candidate); ok {
					return source, true, nil
				}
			}
		}
		return SourceRef{}, false, nil
	}
	return s.claudeSourceSet.FindSource(ctx, req)
}

func (s codebuddyCBCSourceSet) Parse(
	ctx context.Context, req ParseRequest,
) (ParseOutcome, error) {
	if err := ctx.Err(); err != nil {
		return ParseOutcome{}, err
	}
	path, ok := s.pathFromSource(req.Source)
	if !ok {
		return ParseOutcome{}, errors.New("codebuddy source path unavailable")
	}
	var root string
	if src, ok := req.Source.Opaque.(claudeSource); ok {
		root = src.Root
	} else if src, ok := req.Source.Opaque.(*claudeSource); ok && src != nil {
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
		raw, ok, err := readClaudePersistedToolResultContext(ctx, path, p)
		return string(raw), ok, err
	}
	result, ok, err := parseCodeBuddyCBCFile(ctx, codebuddyCBCParseInput{
		root:      root,
		path:      path,
		project:   req.Source.ProjectHint,
		machine:   req.Machine,
		persisted: persisted,
	})
	if err != nil {
		return ParseOutcome{}, err
	}
	if !ok {
		return ParseOutcome{ResultSetComplete: true, SkipReason: SkipNoSession}, nil
	}
	// Do not replace an archived conversation with an empty parse when only an
	// unfinished first line has been flushed to disk.
	if result.Session.IsTruncated && len(result.Messages) == 0 {
		return ParseOutcome{ResultSetComplete: false}, nil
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
	return ParseOutcome{
		Results: []ParseResultOutcome{{
			Result:      result,
			DataVersion: DataVersionCurrent,
		}},
		ResultSetComplete: true,
		ForceReplace:      true,
	}, nil
}

// --- CodeBuddy IDE 4.x (legacy manifest layout) ---

type codeBuddySourceSet struct {
	JSONLSourceSet
}

func newCodeBuddySourceSet(roots []string) codeBuddySourceSet {
	return codeBuddySourceSet{NewJSONLSourceSet(AgentCodeBuddy, roots,
		WithRecursive(),
		WithExtensions(".json"),
		WithContentHashing(),
		WithIncludePath(isCodeBuddySourcePath),
		WithProjectHint(codeBuddyProjectHintFromPath),
		WithSessionIDFromPath(codeBuddySessionIDFromPath),
		WithLookupIDValid(isCodeBuddyLookupID),
		WithParseFile(codeBuddyParseFile),
		WithForceReplace(),
		WithCompanionFiles(codeBuddyCompanionFiles),
		WithCompanionTranscript(codeBuddyCompanionTranscript),
	)}
}

// SourcesForChangedPath resolves workspace metadata to its immediate session
// children, and message files to their owning manifest, even after a file is
// gone.
func (s codeBuddySourceSet) SourcesForChangedPath(ctx context.Context, req ChangedPathRequest) ([]SourceRef, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	path := filepath.Clean(req.Path)
	allowed := false
	for _, root := range s.roots {
		if s.pathAllowedByRoot(root, path) && (req.WatchRoot == "" || samePath(root, req.WatchRoot)) {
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
		var sources []SourceRef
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
	ctx context.Context, path string, req ParseRequest,
) ([]ParseResult, []string, error) {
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
	return []ParseResult{{Session: *sess, Messages: msgs}}, nil, nil
}

func isCodeBuddySourcePath(root, path string) bool {
	if filepath.Base(path) != "index.json" {
		return false
	}
	sessionDir := filepath.Dir(path)
	sessionID := filepath.Base(sessionDir)
	if !IsValidSessionID(sessionID) {
		return false
	}
	wsDir := filepath.Dir(sessionDir)
	wsID := filepath.Base(wsDir)
	if !IsValidSessionID(wsID) {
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
	return IsValidSessionID(rawID)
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

func codeBuddyProviderCapabilities() Capabilities {
	src := jsonlFileProviderSourceCapabilities()
	src.StreamingDiscovery = CapabilitySupported
	src.WatchRoots = CapabilitySupported
	src.ForceReplaceOnParse = CapabilitySupported
	return Capabilities{
		Source: src,
		Sync: ProviderSyncSemantics{
			FingerprintHashRequiredForFreshness: true,
			FingerprintHashInCacheKey:           true,
		},
		Content: ContentCapabilities{
			FirstMessage:         CapabilitySupported,
			SessionName:          CapabilitySupported,
			Cwd:                  CapabilitySupported,
			Relationships:        CapabilitySupported,
			Subagents:            CapabilitySupported,
			Thinking:             CapabilitySupported,
			ToolCalls:            CapabilitySupported,
			ToolResults:          CapabilitySupported,
			PerMessageTokenUsage: CapabilitySupported,
			TerminationStatus:    CapabilitySupported,
			MalformedLineCount:   CapabilitySupported,
			TruncationStatus:     CapabilitySupported,
			Model:                CapabilitySupported,
			StopReason:           CapabilitySupported,
		},
	}
}
