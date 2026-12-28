package positron

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/sourceset"
	"go.kenn.io/agentsview/internal/parser/vscode"
)

var _ parser.Provider = (*positronProvider)(nil)

type positronProviderFactory struct {
	def parser.AgentDef
}

func NewProviderFactory(def parser.AgentDef) parser.ProviderFactory {
	return positronProviderFactory{def: parser.CloneAgentDef(def)}
}

func (f positronProviderFactory) Definition() parser.AgentDef {
	return parser.CloneAgentDef(f.def)
}

func (f positronProviderFactory) Capabilities() parser.Capabilities {
	return positronProviderCapabilities()
}

func (f positronProviderFactory) NewProvider(cfg parser.ProviderConfig) parser.Provider {
	cfg = cfg.Clone()
	return &positronProvider{
		Def:     parser.CloneAgentDef(f.def),
		Caps:    positronProviderCapabilities(),
		Config:  cfg,
		sources: newPositronSourceSet(cfg.Roots),
	}
}

type positronProvider struct {
	parser.ProviderBase
	sources positronSourceSet
}

func (p *positronProvider) Discover(ctx context.Context) ([]parser.SourceRef, error) {
	return p.sources.Discover(ctx)
}

func (p *positronProvider) DiscoverEach(ctx context.Context, yield func(parser.SourceRef) error) error {
	return p.sources.DiscoverEach(ctx, yield)
}

func (p *positronProvider) WatchPlan(ctx context.Context) (parser.WatchPlan, error) {
	return p.sources.WatchPlan(ctx)
}

func (p *positronProvider) SourcesForChangedPath(
	ctx context.Context,
	req parser.ChangedPathRequest,
) ([]parser.SourceRef, error) {
	return p.sources.SourcesForChangedPath(ctx, req)
}

func (p *positronProvider) FindSource(
	ctx context.Context,
	req parser.FindSourceRequest,
) (parser.SourceRef, bool, error) {
	req = parser.ProviderFindRequestWithRawSessionID(p.Def, req)
	return p.sources.FindSource(ctx, req)
}

func (p *positronProvider) Fingerprint(
	ctx context.Context,
	source parser.SourceRef,
) (parser.SourceFingerprint, error) {
	return p.sources.Fingerprint(ctx, source)
}

func (p *positronProvider) Parse(
	ctx context.Context,
	req parser.ParseRequest,
) (parser.ParseOutcome, error) {
	if err := ctx.Err(); err != nil {
		return parser.ParseOutcome{}, err
	}
	path, project, ok := p.sources.pathFromSource(req.Source)
	if !ok {
		return parser.ParseOutcome{}, errors.New("positron source path unavailable")
	}
	if req.Source.ProjectHint != "" {
		project = req.Source.ProjectHint
	}
	machine := parser.FirstNonEmptyJSONLString(req.Machine, p.Config.Machine)
	sess, msgs, err := p.parseSession(path, project, machine)
	if err != nil {
		return parser.ParseOutcome{}, err
	}
	if sess == nil {
		return parser.ParseOutcome{
			ResultSetComplete: true,
			SkipReason:        parser.SkipNoSession,
		}, nil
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

// parseSession parses a Positron Assistant chat session file. The format is
// identical to VSCode Copilot sessions. Returns (nil, nil, nil) if the file is
// empty or contains no meaningful content.
func (p *positronProvider) parseSession(
	path, project, machine string,
) (*parser.ParsedSession, []parser.ParsedMessage, error) {
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil, nil
		}
		return nil, nil, fmt.Errorf("stat %s: %w", path, err)
	}

	var data []byte
	if strings.HasSuffix(path, ".jsonl") {
		data, err = vscode.ReconstructJSONL(path)
	} else {
		data, err = os.ReadFile(path)
	}
	if err != nil {
		return nil, nil, fmt.Errorf("read %s: %w", path, err)
	}
	if len(data) == 0 {
		return nil, nil, nil
	}

	// Reuse VSCode Copilot parsing logic since formats are identical.
	sess, msgs, err := vscode.ParseVSCodeCopilotData(data, path, project, machine, parser.AgentPositron)
	if err != nil {
		return nil, nil, err
	}
	if sess == nil {
		return nil, nil, nil
	}

	// Override agent type and ID prefix for Positron.
	sess.Agent = parser.AgentPositron
	sess.ID = "positron:" + sess.ID

	sess.File = parser.FileInfo{
		Path:  path,
		Size:  info.Size(),
		Mtime: info.ModTime().UnixNano(),
	}

	return sess, msgs, nil
}

type positronSource struct {
	Root    string
	Path    string
	Project string
}

type positronSourceSet struct {
	roots []string
}

func newPositronSourceSet(roots []string) positronSourceSet {
	return positronSourceSet{roots: sourceset.CleanJSONLRoots(roots)}
}

func (s positronSourceSet) Discover(ctx context.Context) ([]parser.SourceRef, error) {
	var sources []parser.SourceRef
	seen := make(map[string]struct{})
	for _, root := range s.roots {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		for _, file := range s.discoverSessions(root) {
			// discoverSessions already resolved the workspace project once per
			// workspace dir; thread it so sourceRef does not re-read the
			// workspace manifest for every session.
			source, ok := s.sourceRefWithProject(root, file.Path, file.Project)
			if !ok {
				continue
			}
			source.ProjectHint = file.Project
			parser.AddJSONLSource(source, &sources, seen)
		}
	}
	parser.SortJSONLSources(sources)
	return sources, nil
}

func (s positronSourceSet) DiscoverEach(ctx context.Context, yield func(parser.SourceRef) error) error {
	for _, root := range s.roots {
		if err := ctx.Err(); err != nil {
			return err
		}
		workspaceRoot := filepath.Join(root, "workspaceStorage")
		err := parser.StreamDirectoryEntries(ctx, workspaceRoot, func(entry os.DirEntry) error {
			if !entry.IsDir() {
				return nil
			}
			project := positronWorkspaceProject(root, entry.Name())
			chatDir := filepath.Join(workspaceRoot, entry.Name(), "chatSessions")
			return vscode.StreamVSCodeSessionFiles(ctx, chatDir, project, parser.AgentPositron, func(file parser.DiscoveredFile) error {
				source, ok := s.sourceRefWithProject(root, file.Path, file.Project)
				if !ok {
					return nil
				}
				source.ProjectHint = file.Project
				return yield(source)
			})
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// discoverSessions finds all chat session files under a Positron User
// directory. The structure mirrors VSCode:
// <userDir>/workspaceStorage/<hash>/chatSessions/<uuid>.{json,jsonl}. When a
// .jsonl and .json sibling exist for the same UUID, the .jsonl is preferred.
func (s positronSourceSet) discoverSessions(userDir string) []parser.DiscoveredFile {
	if userDir == "" {
		return nil
	}

	var files []parser.DiscoveredFile

	// Scan workspaceStorage/<hash>/chatSessions/*.{json,jsonl}.
	wsDir := filepath.Join(userDir, "workspaceStorage")
	hashDirs, err := os.ReadDir(wsDir)
	if err != nil {
		return nil
	}

	for _, entry := range hashDirs {
		if !entry.IsDir() {
			continue
		}

		hashPath := filepath.Join(wsDir, entry.Name())
		chatDir := filepath.Join(hashPath, "chatSessions")
		sessionFiles, err := os.ReadDir(chatDir)
		if err != nil {
			continue
		}

		project := positronWorkspaceProject(userDir, entry.Name())
		files = append(files,
			parser.DiscoverVSCodeSessionFiles(
				chatDir, sessionFiles, project, parser.AgentPositron,
			)...,
		)
	}

	return files
}

// findSourceFile locates a Positron session file by its raw ID (prefix already
// stripped), preferring .jsonl over .json. Returns "" when no matching file
// exists.
func (s positronSourceSet) findSourceFile(userDir, rawID string) string {
	if userDir == "" || !parser.IsValidSessionID(rawID) {
		return ""
	}

	wsDir := filepath.Join(userDir, "workspaceStorage")
	hashDirs, err := os.ReadDir(wsDir)
	if err != nil {
		return ""
	}

	for _, entry := range hashDirs {
		if !entry.IsDir() {
			continue
		}
		base := filepath.Join(wsDir, entry.Name(), "chatSessions")
		// Prefer .jsonl over .json.
		for _, ext := range []string{".jsonl", ".json"} {
			candidate := filepath.Join(base, rawID+ext)
			if _, err := os.Stat(candidate); err == nil {
				return candidate
			}
		}
	}

	return ""
}

func (s positronSourceSet) WatchPlan(context.Context) (parser.WatchPlan, error) {
	roots := make([]parser.WatchRoot, 0, len(s.roots))
	for _, root := range s.roots {
		workspace := filepath.Join(root, "workspaceStorage")
		roots = append(roots, parser.WatchRoot{
			Path:         workspace,
			Recursive:    true,
			IncludeGlobs: []string{"*.json", "*.jsonl"},
			DebounceKey:  string(parser.AgentPositron) + ":workspace:" + workspace,
		})
	}
	return parser.WatchPlan{Roots: roots}, nil
}

func (s positronSourceSet) SourcesForChangedPath(
	ctx context.Context,
	req parser.ChangedPathRequest,
) ([]parser.SourceRef, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	for _, root := range s.roots {
		sources := s.sourcesForWorkspaceManifest(root, req.Path)
		if len(sources) > 0 {
			return sources, nil
		}
		source, ok := s.sourceRefForChangedPath(root, req)
		if ok {
			return []parser.SourceRef{source}, nil
		}
	}
	return nil, nil
}

func (s positronSourceSet) FindSource(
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

func (s positronSourceSet) Fingerprint(
	ctx context.Context,
	source parser.SourceRef,
) (parser.SourceFingerprint, error) {
	if err := ctx.Err(); err != nil {
		return parser.SourceFingerprint{}, err
	}
	path, _, ok := s.pathFromSource(source)
	if !ok {
		return parser.SourceFingerprint{}, errors.New("positron source path unavailable")
	}
	info, err := os.Stat(path)
	if err != nil {
		return parser.SourceFingerprint{}, fmt.Errorf("stat %s: %w", path, err)
	}
	if info.IsDir() {
		return parser.SourceFingerprint{}, fmt.Errorf("stat %s: source is a directory", path)
	}
	fingerprint := parser.SourceFingerprint{
		Key:     parser.FirstNonEmptyJSONLString(source.FingerprintKey, source.Key, path),
		Size:    info.Size(),
		MTimeNS: info.ModTime().UnixNano(),
	}
	workspacePath := s.workspaceManifestForSource(path)
	if workspacePath != "" {
		if workspaceInfo, err := os.Stat(workspacePath); err == nil {
			fingerprint.Size += workspaceInfo.Size()
			if mtime := workspaceInfo.ModTime().UnixNano(); mtime > fingerprint.MTimeNS {
				fingerprint.MTimeNS = mtime
			}
		}
	}
	fingerprint.Hash, err = vscode.VSCodeCopilotSourceHash(ctx, path, workspacePath)
	if err != nil {
		return parser.SourceFingerprint{}, err
	}
	return fingerprint, nil
}

func (s positronSourceSet) pathFromSource(source parser.SourceRef) (string, string, bool) {
	switch src := source.Opaque.(type) {
	case positronSource:
		return src.Path, src.Project, src.Path != ""
	case *positronSource:
		if src != nil && src.Path != "" {
			return src.Path, src.Project, true
		}
	}
	for _, candidate := range []string{source.DisplayPath, source.FingerprintKey, source.Key} {
		for _, root := range s.roots {
			if ref, ok := s.sourceRef(root, candidate); ok {
				src := ref.Opaque.(positronSource)
				return src.Path, src.Project, true
			}
		}
	}
	return "", "", false
}

func (s positronSourceSet) sourceRef(root, path string) (parser.SourceRef, bool) {
	return s.sourceRefWithProject(root, path, "")
}

// sourceRefWithProject builds a SourceRef using a caller-supplied workspace
// project. Discovery resolves the project once per workspace dir and threads it
// for every session under that dir; single-path callers pass "" and the
// workspace manifest is read for that one path.
func (s positronSourceSet) sourceRefWithProject(
	root, path, project string,
) (parser.SourceRef, bool) {
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	rel, ok := parser.RelUnder(root, path)
	if !ok {
		return parser.SourceRef{}, false
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	if len(parts) != 4 ||
		parts[0] != "workspaceStorage" ||
		parts[2] != "chatSessions" ||
		!vscode.IsVSCodeCopilotSessionPath(parts[3]) {
		return parser.SourceRef{}, false
	}
	if promoted := vscode.VSCodeCopilotPreferredExistingPath(path); promoted != "" {
		path = promoted
	}
	if !parser.IsRegularFile(path) {
		return parser.SourceRef{}, false
	}
	if project == "" {
		project = positronWorkspaceProject(root, parts[1])
	}
	return s.newSourceRef(root, path, project), true
}

func (s positronSourceSet) sourceRefForChangedPath(
	root string,
	req parser.ChangedPathRequest,
) (parser.SourceRef, bool) {
	path := req.Path
	if req.EventKind != "remove" && vscode.VSCodeCopilotJSONLPreferredOver(path) {
		return parser.SourceRef{}, false
	}
	if source, ok := s.sourceRef(root, path); ok {
		return source, true
	}
	return s.syntheticSourceRef(root, path)
}

func (s positronSourceSet) syntheticSourceRef(
	root, path string,
) (parser.SourceRef, bool) {
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	rel, ok := parser.RelUnder(root, path)
	if !ok {
		return parser.SourceRef{}, false
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	if len(parts) != 4 ||
		parts[0] != "workspaceStorage" ||
		parts[2] != "chatSessions" ||
		!vscode.IsVSCodeCopilotSessionPath(parts[3]) {
		return parser.SourceRef{}, false
	}
	if promoted := vscode.VSCodeCopilotPreferredExistingPath(path); promoted != "" {
		path = promoted
	}
	project := positronWorkspaceProject(root, parts[1])
	return s.newSourceRef(root, path, project), true
}

func (s positronSourceSet) sourcesForWorkspaceManifest(
	root, path string,
) []parser.SourceRef {
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	rel, ok := parser.RelUnder(root, path)
	if !ok {
		return nil
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	if len(parts) != 3 ||
		parts[0] != "workspaceStorage" ||
		parts[2] != "workspace.json" {
		return nil
	}
	hashDir := filepath.Join(root, "workspaceStorage", parts[1])
	chatDir := filepath.Join(hashDir, "chatSessions")
	entries, err := os.ReadDir(chatDir)
	if err != nil {
		return nil
	}
	project := positronWorkspaceProject(root, parts[1])
	files := parser.DiscoverVSCodeSessionFiles(chatDir, entries, project, parser.AgentPositron)
	sources := make([]parser.SourceRef, 0, len(files))
	seen := make(map[string]struct{}, len(files))
	for _, file := range files {
		source, ok := s.sourceRef(root, file.Path)
		if !ok {
			continue
		}
		source.Provider = parser.AgentPositron
		source.ProjectHint = file.Project
		parser.AddJSONLSource(source, &sources, seen)
	}
	parser.SortJSONLSources(sources)
	return sources
}

func (s positronSourceSet) workspaceManifestForSource(path string) string {
	for _, root := range s.roots {
		root = filepath.Clean(root)
		rel, ok := parser.RelUnder(root, path)
		if !ok {
			continue
		}
		parts := strings.Split(filepath.ToSlash(rel), "/")
		if len(parts) == 4 &&
			parts[0] == "workspaceStorage" &&
			parts[2] == "chatSessions" &&
			vscode.IsVSCodeCopilotSessionPath(parts[3]) {
			workspacePath := filepath.Join(
				root,
				"workspaceStorage",
				parts[1],
				"workspace.json",
			)
			if parser.IsRegularFile(workspacePath) {
				return workspacePath
			}
		}
	}
	return ""
}

func (s positronSourceSet) newSourceRef(root, path, project string) parser.SourceRef {
	return parser.SourceRef{
		Provider:       parser.AgentPositron,
		Key:            path,
		DisplayPath:    path,
		FingerprintKey: path,
		ProjectHint:    project,
		Opaque: positronSource{
			Root:    root,
			Path:    path,
			Project: project,
		},
	}
}

func positronWorkspaceProject(root, hash string) string {
	hashDir := filepath.Join(root, "workspaceStorage", hash)
	project := vscode.WorkspaceManifestReader(hashDir)
	if project == "" {
		project = "unknown"
	}
	return project
}

func positronProviderCapabilities() parser.Capabilities {
	return parser.Capabilities{
		Sync: parser.ProviderSyncSemantics{
			FingerprintHashRequiredForFreshness: true,
		},
		Source: parser.SourceCapabilities{
			DiscoverSources:      parser.CapabilitySupported,
			StreamingDiscovery:   parser.CapabilitySupported,
			WatchSources:         parser.CapabilitySupported,
			ClassifyChangedPath:  parser.CapabilitySupported,
			FindSource:           parser.CapabilitySupported,
			CompositeFingerprint: parser.CapabilitySupported,
			IncrementalAppend:    parser.CapabilityNotApplicable,
			MultiSessionSource:   parser.CapabilityNotApplicable,
			PerSessionErrors:     parser.CapabilityNotApplicable,
			ExcludedSessions:     parser.CapabilityNotApplicable,
			ForceReplaceOnParse:  parser.CapabilityNotApplicable,
		},
		Content: parser.ContentCapabilities{
			FirstMessage:         parser.CapabilitySupported,
			SessionName:          parser.CapabilitySupported,
			ToolCalls:            parser.CapabilitySupported,
			ToolResults:          parser.CapabilitySupported,
			ToolResultEvents:     parser.CapabilitySupported,
			Thinking:             parser.CapabilitySupported,
			AggregateUsageEvents: parser.CapabilitySupported,
			Model:                parser.CapabilitySupported,
		},
	}
}
