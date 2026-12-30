package vscode

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/sourceset"
)

var _ parser.Provider = (*vscodeCopilotProvider)(nil)

type vscodeCopilotProviderFactory struct {
	def parser.AgentDef
}

func NewProviderFactory(def parser.AgentDef) parser.ProviderFactory {
	return vscodeCopilotProviderFactory{def: parser.CloneAgentDef(def)}
}

func (f vscodeCopilotProviderFactory) Definition() parser.AgentDef {
	return parser.CloneAgentDef(f.def)
}

func (f vscodeCopilotProviderFactory) Capabilities() parser.Capabilities {
	return vscodeCopilotProviderCapabilities()
}

func (f vscodeCopilotProviderFactory) NewProvider(cfg parser.ProviderConfig) parser.Provider {
	cfg = cfg.Clone()
	return &vscodeCopilotProvider{
		Def:     parser.CloneAgentDef(f.def),
		Caps:    vscodeCopilotProviderCapabilities(),
		Config:  cfg,
		sources: newVSCodeCopilotSourceSet(cfg.Roots),
	}
}

type vscodeCopilotProvider struct {
	parser.ProviderBase
	sources vscodeCopilotSourceSet
}

func (p *vscodeCopilotProvider) Discover(ctx context.Context) ([]parser.SourceRef, error) {
	return p.sources.Discover(ctx)
}

func (p *vscodeCopilotProvider) DiscoverEach(ctx context.Context, yield func(parser.SourceRef) error) error {
	return p.sources.DiscoverEach(ctx, yield)
}

func (p *vscodeCopilotProvider) WatchPlan(ctx context.Context) (parser.WatchPlan, error) {
	return p.sources.WatchPlan(ctx)
}

func (p *vscodeCopilotProvider) SourcesForChangedPath(
	ctx context.Context,
	req parser.ChangedPathRequest,
) ([]parser.SourceRef, error) {
	return p.sources.SourcesForChangedPath(ctx, req)
}

func (p *vscodeCopilotProvider) FindSource(
	ctx context.Context,
	req parser.FindSourceRequest,
) (parser.SourceRef, bool, error) {
	req = parser.ProviderFindRequestWithRawSessionID(p.Def, req)
	return p.sources.FindSource(ctx, req)
}

func (p *vscodeCopilotProvider) Fingerprint(
	ctx context.Context,
	source parser.SourceRef,
) (parser.SourceFingerprint, error) {
	return p.sources.Fingerprint(ctx, source)
}

func (p *vscodeCopilotProvider) Parse(
	ctx context.Context,
	req parser.ParseRequest,
) (parser.ParseOutcome, error) {
	if err := ctx.Err(); err != nil {
		return parser.ParseOutcome{}, err
	}
	path, project, ok := p.sources.pathFromSource(req.Source)
	if !ok {
		return parser.ParseOutcome{}, errors.New("vscode copilot source path unavailable")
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
	if req.Fingerprint.Hash != "" {
		sess.File.Hash = req.Fingerprint.Hash
		sess.File.Size = req.Fingerprint.Size
		sess.File.Mtime = req.Fingerprint.MTimeNS
	}
	return parser.ParseOutcome{
		Results: []parser.ParseResultOutcome{{
			Result: parser.ParseResult{
				Session:     *sess,
				Messages:    msgs,
				UsageEvents: sess.UsageEvents,
			},
			DataVersion: parser.DataVersionCurrent,
		}},
		ResultSetComplete: true,
	}, nil
}

type vscodeCopilotSource struct {
	Root    string
	Path    string
	Project string
}

type vscodeCopilotSourceSet struct {
	roots []string
}

func newVSCodeCopilotSourceSet(roots []string) vscodeCopilotSourceSet {
	return vscodeCopilotSourceSet{roots: sourceset.CleanJSONLRoots(roots)}
}

func (s vscodeCopilotSourceSet) Discover(ctx context.Context) ([]parser.SourceRef, error) {
	var sources []parser.SourceRef
	seen := make(map[string]struct{})
	for _, root := range s.roots {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		for _, file := range s.discoverSessionFiles(root) {
			// discoverSessionFiles already resolved the workspace project once
			// per workspace dir; thread it so sourceRef does not re-read the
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

func (s vscodeCopilotSourceSet) DiscoverEach(ctx context.Context, yield func(parser.SourceRef) error) error {
	for _, root := range s.roots {
		if err := ctx.Err(); err != nil {
			return err
		}
		yieldDir := func(dir, project string) error {
			return StreamVSCodeSessionFiles(ctx, dir, project, parser.AgentVSCodeCopilot, func(file parser.DiscoveredFile) error {
				source, ok := s.sourceRefWithProject(root, file.Path, file.Project)
				if !ok {
					return nil
				}
				source.ProjectHint = file.Project
				return yield(source)
			})
		}
		workspaceRoot := filepath.Join(root, "workspaceStorage")
		if err := parser.StreamDirectoryEntries(ctx, workspaceRoot, func(entry os.DirEntry) error {
			if !entry.IsDir() {
				return nil
			}
			hashPath := filepath.Join(workspaceRoot, entry.Name())
			project := WorkspaceManifestReader(hashPath)
			if project == "" {
				project = "unknown"
			}
			return yieldDir(filepath.Join(hashPath, "chatSessions"), project)
		}); err != nil {
			return err
		}
		for _, subdir := range []string{
			"globalStorage/emptyWindowChatSessions",
			"globalStorage/transferredChatSessions",
		} {
			if err := yieldDir(filepath.Join(root, subdir), "empty-window"); err != nil {
				return err
			}
		}
	}
	return nil
}

func StreamVSCodeSessionFiles(
	ctx context.Context, dir, project string, agent parser.AgentType,
	yield func(parser.DiscoveredFile) error,
) error {
	err := parser.StreamDirectoryEntries(ctx, dir, func(entry os.DirEntry) error {
		if entry.IsDir() {
			return nil
		}
		name := entry.Name()
		ext := filepath.Ext(name)
		if ext != ".json" && ext != ".jsonl" {
			return nil
		}
		stem := strings.TrimSuffix(name, ext)
		if !parser.IsValidSessionID(stem) {
			return nil
		}
		if ext == ".json" && parser.IsRegularFile(filepath.Join(dir, stem+".jsonl")) {
			return nil
		}
		return yield(parser.DiscoveredFile{
			Path: filepath.Join(dir, name), Project: project, Agent: agent,
		})
	})
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// discoverSessionFiles traverses the VSCode workspaceStorage directory to find
// chatSessions/*.json and *.jsonl files. When both formats exist for the same
// session UUID, the .jsonl file takes priority. It also checks
// globalStorage/emptyWindowChatSessions and transferredChatSessions. The root
// should point to e.g.
//
//	~/Library/Application Support/Code/User (macOS)
//	~/.config/Code/User (Linux)
func (s vscodeCopilotSourceSet) discoverSessionFiles(
	vscodeUserDir string,
) []parser.DiscoveredFile {
	if vscodeUserDir == "" {
		return nil
	}

	var files []parser.DiscoveredFile

	// 1. Scan workspaceStorage/<hash>/chatSessions/*.{json,jsonl}
	wsDir := filepath.Join(vscodeUserDir, "workspaceStorage")
	hashDirs, err := os.ReadDir(wsDir)
	if err == nil {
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

			// Read workspace.json to get project name
			project := WorkspaceManifestReader(hashPath)
			if project == "" {
				project = "unknown"
			}

			files = append(files,
				parser.DiscoverVSCodeSessionFiles(
					chatDir, sessionFiles, project,
					parser.AgentVSCodeCopilot,
				)...,
			)
		}
	}

	// 2. Scan globalStorage/emptyWindowChatSessions/*.{json,jsonl}
	for _, subdir := range []string{
		"globalStorage/emptyWindowChatSessions",
		"globalStorage/transferredChatSessions",
	} {
		globalDir := filepath.Join(vscodeUserDir, subdir)
		globalFiles, err := os.ReadDir(globalDir)
		if err != nil {
			continue
		}
		files = append(files,
			parser.DiscoverVSCodeSessionFiles(
				globalDir, globalFiles, "empty-window",
				parser.AgentVSCodeCopilot,
			)...,
		)
	}

	sort.Slice(files, func(i, j int) bool {
		return files[i].Path < files[j].Path
	})
	return files
}

func (s vscodeCopilotSourceSet) WatchPlan(context.Context) (parser.WatchPlan, error) {
	roots := make([]parser.WatchRoot, 0, len(s.roots)*2)
	for _, root := range s.roots {
		workspace := filepath.Join(root, "workspaceStorage")
		roots = append(roots, parser.WatchRoot{
			Path:         workspace,
			Recursive:    true,
			IncludeGlobs: []string{"*.json", "*.jsonl"},
			DebounceKey:  string(parser.AgentVSCodeCopilot) + ":workspace:" + workspace,
		})
		global := filepath.Join(root, "globalStorage")
		roots = append(roots, parser.WatchRoot{
			Path:         global,
			Recursive:    true,
			IncludeGlobs: []string{"*.json", "*.jsonl"},
			DebounceKey:  string(parser.AgentVSCodeCopilot) + ":global:" + global,
		})
	}
	return parser.WatchPlan{Roots: roots}, nil
}

func (s vscodeCopilotSourceSet) SourcesForChangedPath(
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

func (s vscodeCopilotSourceSet) FindSource(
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

// findSourceFile locates a VSCode Copilot session file by UUID (.jsonl
// preferred over .json) across workspaceStorage and the global session dirs.
func (s vscodeCopilotSourceSet) findSourceFile(
	vscodeUserDir, rawID string,
) string {
	if vscodeUserDir == "" || !parser.IsValidSessionID(rawID) {
		return ""
	}

	// Search through workspaceStorage
	wsDir := filepath.Join(vscodeUserDir, "workspaceStorage")
	hashDirs, err := os.ReadDir(wsDir)
	if err == nil {
		for _, entry := range hashDirs {
			if !entry.IsDir() {
				continue
			}
			base := filepath.Join(
				wsDir, entry.Name(), "chatSessions",
			)
			// Prefer .jsonl
			for _, ext := range []string{".jsonl", ".json"} {
				candidate := filepath.Join(
					base, rawID+ext,
				)
				if _, err := os.Stat(candidate); err == nil {
					return candidate
				}
			}
		}
	}

	// Check global dirs
	for _, subdir := range []string{
		"globalStorage/emptyWindowChatSessions",
		"globalStorage/transferredChatSessions",
	} {
		base := filepath.Join(vscodeUserDir, subdir)
		for _, ext := range []string{".jsonl", ".json"} {
			candidate := filepath.Join(base, rawID+ext)
			if _, err := os.Stat(candidate); err == nil {
				return candidate
			}
		}
	}

	return ""
}

func (s vscodeCopilotSourceSet) Fingerprint(
	ctx context.Context,
	source parser.SourceRef,
) (parser.SourceFingerprint, error) {
	if err := ctx.Err(); err != nil {
		return parser.SourceFingerprint{}, err
	}
	path, _, ok := s.pathFromSource(source)
	if !ok {
		return parser.SourceFingerprint{}, errors.New("vscode copilot source path unavailable")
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
	fingerprint.Hash, err = VSCodeCopilotSourceHash(ctx, path, workspacePath)
	if err != nil {
		return parser.SourceFingerprint{}, err
	}
	return fingerprint, nil
}

func (s vscodeCopilotSourceSet) pathFromSource(source parser.SourceRef) (string, string, bool) {
	switch src := source.Opaque.(type) {
	case vscodeCopilotSource:
		return src.Path, src.Project, src.Path != ""
	case *vscodeCopilotSource:
		if src != nil && src.Path != "" {
			return src.Path, src.Project, true
		}
	}
	for _, candidate := range []string{source.DisplayPath, source.FingerprintKey, source.Key} {
		for _, root := range s.roots {
			if ref, ok := s.sourceRef(root, candidate); ok {
				src := ref.Opaque.(vscodeCopilotSource)
				return src.Path, src.Project, true
			}
		}
	}
	return "", "", false
}

func (s vscodeCopilotSourceSet) sourceRef(root, path string) (parser.SourceRef, bool) {
	return s.sourceRefWithProject(root, path, "")
}

// sourceRefWithProject builds a SourceRef using a caller-supplied workspace
// project. Discovery resolves the project once per workspace dir and threads it
// for every session under that dir; single-path callers pass "" and the
// workspace manifest is read for that one path.
func (s vscodeCopilotSourceSet) sourceRefWithProject(
	root, path, project string,
) (parser.SourceRef, bool) {
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	rel, ok := parser.RelUnder(root, path)
	if !ok {
		return parser.SourceRef{}, false
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	if len(parts) == 4 &&
		parts[0] == "workspaceStorage" &&
		parts[2] == "chatSessions" &&
		IsVSCodeCopilotSessionPath(parts[3]) {
		if promoted := VSCodeCopilotPreferredExistingPath(path); promoted != "" {
			path = promoted
		}
		if !parser.IsRegularFile(path) {
			return parser.SourceRef{}, false
		}
		if project == "" {
			hashDir := filepath.Join(root, "workspaceStorage", parts[1])
			project = WorkspaceManifestReader(hashDir)
		}
		if project == "" {
			project = "unknown"
		}
		return s.newSourceRef(root, path, project), true
	}
	if len(parts) == 3 &&
		parts[0] == "globalStorage" &&
		(parts[1] == "emptyWindowChatSessions" ||
			parts[1] == "transferredChatSessions") &&
		IsVSCodeCopilotSessionPath(parts[2]) {
		if promoted := VSCodeCopilotPreferredExistingPath(path); promoted != "" {
			path = promoted
		}
		if !parser.IsRegularFile(path) {
			return parser.SourceRef{}, false
		}
		return s.newSourceRef(root, path, "empty-window"), true
	}
	return parser.SourceRef{}, false
}

func (s vscodeCopilotSourceSet) sourceRefForChangedPath(
	root string,
	req parser.ChangedPathRequest,
) (parser.SourceRef, bool) {
	path := req.Path
	if req.EventKind != "remove" && VSCodeCopilotJSONLPreferredOver(path) {
		return parser.SourceRef{}, false
	}
	if source, ok := s.sourceRef(root, path); ok {
		return source, true
	}
	return s.syntheticSourceRef(root, path)
}

func (s vscodeCopilotSourceSet) syntheticSourceRef(
	root, path string,
) (parser.SourceRef, bool) {
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	rel, ok := parser.RelUnder(root, path)
	if !ok {
		return parser.SourceRef{}, false
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	if len(parts) == 4 &&
		parts[0] == "workspaceStorage" &&
		parts[2] == "chatSessions" &&
		IsVSCodeCopilotSessionPath(parts[3]) {
		if promoted := VSCodeCopilotPreferredExistingPath(path); promoted != "" {
			path = promoted
		}
		hashDir := filepath.Join(root, "workspaceStorage", parts[1])
		project := ReadVSCodeWorkspaceManifest(hashDir)
		if project == "" {
			project = "unknown"
		}
		return s.newSourceRef(root, path, project), true
	}
	if len(parts) == 3 &&
		parts[0] == "globalStorage" &&
		(parts[1] == "emptyWindowChatSessions" ||
			parts[1] == "transferredChatSessions") &&
		IsVSCodeCopilotSessionPath(parts[2]) {
		if promoted := VSCodeCopilotPreferredExistingPath(path); promoted != "" {
			path = promoted
		}
		return s.newSourceRef(root, path, "empty-window"), true
	}
	return parser.SourceRef{}, false
}

func (s vscodeCopilotSourceSet) sourcesForWorkspaceManifest(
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
	project := ReadVSCodeWorkspaceManifest(hashDir)
	if project == "" {
		project = "unknown"
	}
	files := parser.DiscoverVSCodeSessionFiles(
		chatDir, entries, project, parser.AgentVSCodeCopilot,
	)
	sources := make([]parser.SourceRef, 0, len(files))
	seen := make(map[string]struct{}, len(files))
	for _, file := range files {
		source, ok := s.sourceRef(root, file.Path)
		if !ok {
			continue
		}
		source.ProjectHint = file.Project
		parser.AddJSONLSource(source, &sources, seen)
	}
	parser.SortJSONLSources(sources)
	return sources
}

func (s vscodeCopilotSourceSet) workspaceManifestForSource(path string) string {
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
			IsVSCodeCopilotSessionPath(parts[3]) {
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

func (s vscodeCopilotSourceSet) newSourceRef(root, path, project string) parser.SourceRef {
	return parser.SourceRef{
		Provider:       parser.AgentVSCodeCopilot,
		Key:            path,
		DisplayPath:    path,
		FingerprintKey: path,
		ProjectHint:    project,
		Opaque: vscodeCopilotSource{
			Root:    root,
			Path:    path,
			Project: project,
		},
	}
}

func IsVSCodeCopilotSessionPath(name string) bool {
	return strings.HasSuffix(name, ".json") || strings.HasSuffix(name, ".jsonl")
}

func VSCodeCopilotPreferredExistingPath(path string) string {
	if base, ok := strings.CutSuffix(path, ".json"); ok {
		candidate := base + ".jsonl"
		if parser.IsRegularFile(candidate) {
			return candidate
		}
	}
	if parser.IsRegularFile(path) {
		return path
	}
	if base, ok := strings.CutSuffix(path, ".jsonl"); ok {
		candidate := base + ".json"
		if parser.IsRegularFile(candidate) {
			return candidate
		}
	}
	return ""
}

func VSCodeCopilotJSONLPreferredOver(path string) bool {
	base, ok := strings.CutSuffix(path, ".json")
	if !ok {
		return false
	}
	return parser.IsRegularFile(base + ".jsonl")
}

func VSCodeCopilotSourceHash(ctx context.Context, path, workspacePath string) (string, error) {
	hash, err := sourceset.HashJSONLSourceFileContext(ctx, path)
	if err != nil {
		return "", err
	}
	if workspacePath == "" {
		return hash, nil
	}
	workspaceHash, err := sourceset.HashJSONLSourceFileContext(ctx, workspacePath)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	_, _ = h.Write([]byte("chat\x00" + hash + "\x00workspace\x00" + workspaceHash))
	return hex.EncodeToString(h.Sum(nil)), nil
}

func vscodeCopilotProviderCapabilities() parser.Capabilities {
	return parser.Capabilities{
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
