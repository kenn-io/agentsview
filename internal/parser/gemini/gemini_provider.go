package gemini

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
	"strings"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/sourceset"
)

var _ parser.Provider = (*geminiProvider)(nil)

type geminiProviderFactory struct {
	def parser.AgentDef
}

func NewProviderFactory(def parser.AgentDef) parser.ProviderFactory {
	return geminiProviderFactory{def: parser.CloneAgentDef(def)}
}

func (f geminiProviderFactory) Definition() parser.AgentDef {
	return parser.CloneAgentDef(f.def)
}

func (f geminiProviderFactory) Capabilities() parser.Capabilities {
	return geminiProviderCapabilities()
}

func (f geminiProviderFactory) NewProvider(cfg parser.ProviderConfig) parser.Provider {
	cfg = cfg.Clone()
	return &geminiProvider{
		Def:     parser.CloneAgentDef(f.def),
		Caps:    geminiProviderCapabilities(),
		Config:  cfg,
		sources: newGeminiSourceSet(cfg.Roots),
	}
}

type geminiProvider struct {
	parser.ProviderBase
	sources geminiSourceSet
}

func (p *geminiProvider) Discover(ctx context.Context) ([]parser.SourceRef, error) {
	return p.sources.Discover(ctx)
}

func (p *geminiProvider) DiscoverEach(ctx context.Context, yield func(parser.SourceRef) error) error {
	return p.sources.DiscoverEach(ctx, yield)
}

func (p *geminiProvider) WatchPlan(ctx context.Context) (parser.WatchPlan, error) {
	return p.sources.WatchPlan(ctx)
}

func (p *geminiProvider) SourcesForChangedPath(
	ctx context.Context,
	req parser.ChangedPathRequest,
) ([]parser.SourceRef, error) {
	return p.sources.SourcesForChangedPath(ctx, req)
}

func (p *geminiProvider) ChangedPathRelevance(
	ctx context.Context,
	req parser.ChangedPathRequest,
) (parser.ChangedPathRelevance, error) {
	if err := ctx.Err(); err != nil {
		return parser.ChangedPathUnclassified, err
	}
	// Gemini reads only chat recordings under tmp/ and two root metadata
	// files. Everything else under a root, such as the nested Antigravity
	// trees, belongs to other providers or to nobody.
	outside := false
	for _, root := range p.sources.roots {
		path := filepath.Clean(req.Path)
		rel, ok := parser.RelUnder(root, path)
		if !ok {
			continue
		}
		if rel == "tmp" || strings.HasPrefix(rel, "tmp"+string(filepath.Separator)) ||
			geminiProjectMetadataPath(root, path) {
			return parser.ChangedPathUnclassified, nil
		}
		outside = true
	}
	if outside {
		return parser.ChangedPathNonData, nil
	}
	return parser.ChangedPathUnclassified, nil
}

func (p *geminiProvider) SourceForReconciliation(
	ctx context.Context,
	path, project string,
) (parser.SourceRef, bool, error) {
	return p.sources.SourceForReconciliation(ctx, path, project)
}

func (p *geminiProvider) FindSource(
	ctx context.Context,
	req parser.FindSourceRequest,
) (parser.SourceRef, bool, error) {
	req = parser.ProviderFindRequestWithRawSessionID(p.Def, req)
	return p.sources.FindSource(ctx, req)
}

func (p *geminiProvider) Fingerprint(
	ctx context.Context,
	source parser.SourceRef,
) (parser.SourceFingerprint, error) {
	return p.sources.Fingerprint(ctx, source)
}

func (p *geminiProvider) Parse(
	ctx context.Context,
	req parser.ParseRequest,
) (parser.ParseOutcome, error) {
	if err := ctx.Err(); err != nil {
		return parser.ParseOutcome{}, err
	}
	root, path, ok := p.sources.rootPathFromSource(req.Source)
	if !ok {
		return parser.ParseOutcome{}, errors.New("gemini source path unavailable")
	}
	machine := parser.FirstNonEmptyJSONLString(req.Machine, p.Config.Machine)
	sess, msgs, err := p.parseSession(path, req.Source.ProjectHint, machine)
	if err != nil {
		if errors.Is(err, errGeminiMissingSessionID) {
			// A session-shaped file without Gemini's metadata record has no
			// stable identity to archive. Treat the durable source shape as an
			// unsupported skip so reconciliation can advance without claiming
			// authority to retire previously archived sessions.
			return parser.ParseOutcome{
				ResultSetComplete: true,
				SkipReason:        parser.SkipUnsupportedSource,
			}, nil
		}
		return parser.ParseOutcome{}, err
	}
	if sess == nil {
		return parser.ParseOutcome{
			ResultSetComplete: true,
			SkipReason:        parser.SkipNoSession,
		}, nil
	}
	if rel, ok := parser.RelUnder(root, path); ok {
		if parts := strings.Split(filepath.ToSlash(rel), "/"); len(parts) == 5 {
			sess.ParentSessionID = "gemini:" + parts[3]
			sess.RelationshipType = parser.RelSubagent
		}
	}
	if req.Source.CwdResolution.State == parser.SourceCwdResolved {
		sess.Cwd = req.Source.CwdResolution.Path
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

func (p *geminiProvider) ReconciliationSourceState(_ context.Context, source parser.SourceRef) (parser.ReconciliationSourceState, bool) {
	if source.CwdResolution.State != parser.SourceCwdResolved {
		return parser.ReconciliationSourceState{}, false
	}
	return parser.ReconciliationSourceState{Version: 1, Payload: []byte(source.CwdResolution.Path)}, true
}

func (p *geminiProvider) ApplyReconciliationSourceState(_ context.Context, source *parser.SourceRef, state parser.ReconciliationSourceState) error {
	if state.Version != 1 {
		return fmt.Errorf("unsupported Gemini reconciliation state version %d", state.Version)
	}
	source.CwdResolution = parser.SourceCwdResolution{State: parser.SourceCwdResolved, Path: string(state.Payload)}
	return nil
}

type geminiSource struct {
	Root string
	Path string
}

type geminiSourceSet struct {
	roots []string
}

func newGeminiSourceSet(roots []string) geminiSourceSet {
	return geminiSourceSet{roots: sourceset.CleanJSONLRoots(roots)}
}

func (s geminiSourceSet) Discover(ctx context.Context) ([]parser.SourceRef, error) {
	var sources []parser.SourceRef
	seen := make(map[string]struct{})
	for _, root := range s.roots {
		rootSources, err := s.discoverRoot(ctx, root)
		if err != nil {
			return nil, err
		}
		for _, source := range rootSources {
			parser.AddJSONLSource(source, &sources, seen)
		}
	}
	parser.SortJSONLSources(sources)
	return sources, nil
}

func (s geminiSourceSet) DiscoverEach(ctx context.Context, yield func(parser.SourceRef) error) error {
	for _, root := range s.roots {
		if err := ctx.Err(); err != nil {
			return err
		}
		var projects *parser.DiscoveryDiskMap
		resolveProject := func(projectDir string) (GeminiProject, error) {
			if projects == nil {
				var err error
				projects, err = newGeminiDiscoveryMap(ctx)
				if err != nil {
					return GeminiProject{}, err
				}
				if err := projects.LoadGeminiConfig(ctx, root); err != nil {
					closeErr := projects.Close()
					projects = nil
					return GeminiProject{}, errors.Join(err, closeErr)
				}
			}
			cwd, found, err := projects.Get(ctx, projectDir)
			if err != nil {
				return GeminiProject{}, err
			}
			if !found {
				return ResolveGeminiProject(projectDir, nil), nil
			}
			return mappedGeminiProject(ctx, cwd), nil
		}
		tmpDir := filepath.Join(root, "tmp")
		err := parser.StreamDirectoryEntries(ctx, tmpDir, func(projectDir os.DirEntry) error {
			isProjectDir, dirErr := parser.StreamingDirCandidateOrIncomplete(
				parser.AgentGemini, "Gemini project directory", projectDir, tmpDir,
			)
			if dirErr != nil {
				return dirErr
			}
			if !isProjectDir {
				return nil
			}
			var project GeminiProject
			projectResolved := false
			chatDir := filepath.Join(tmpDir, projectDir.Name(), geminiChatsDir)
			emit := func(path string) error {
				if !projectResolved {
					var err error
					project, err = resolveProject(projectDir.Name())
					if err != nil {
						return err
					}
					projectResolved = true
				}

				source, ok := s.sourceRefForPathWithProjectMap(
					root, path, true, map[string]GeminiProject{projectDir.Name(): project},
				)
				if ok {
					return yield(source)
				}
				return nil
			}
			return parser.StreamDirectoryEntries(ctx, chatDir, func(entry os.DirEntry) error {
				return emitGeminiChatEntry(ctx, chatDir, entry, emit)
			})
		})
		if projects != nil {
			err = errors.Join(err, projects.Close())
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func emitGeminiChatEntry(ctx context.Context, chatDir string, entry os.DirEntry, emit func(string) error) error {
	path := filepath.Join(chatDir, entry.Name())
	if entry.IsDir() && parser.IsValidSessionID(entry.Name()) {
		return parser.StreamDirectoryEntries(ctx, path, func(child os.DirEntry) error {
			if !child.IsDir() && geminiChildFilename(child.Name()) {
				return emit(filepath.Join(path, child.Name()))
			}
			return nil
		})
	}
	if !entry.IsDir() && isGeminiSessionFilename(entry.Name()) {
		return emit(path)
	}
	return nil
}

func (s geminiSourceSet) discoverRoot(
	ctx context.Context,
	root string,
) ([]parser.SourceRef, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	sources := make([]parser.SourceRef, 0)
	seen := make(map[string]struct{})
	paths := s.discoverSessionPaths(ctx, root)
	if len(paths) == 0 {
		return nil, nil
	}
	// Build the project map once per root. It depends only on root, and
	// BuildGeminiProjectMap re-reads and SHA-256-hashes projects.json on every
	// call, so resolving it per source path made discovery scale with session
	// count (the dominant cost on large archives).
	projectMap := buildGeminiProjectMap(root)
	for _, path := range paths {
		source, ok := s.sourceRefForPathWithProjectMap(root, path, true, projectMap)
		if !ok {
			continue
		}
		parser.AddJSONLSource(source, &sources, seen)
	}
	parser.SortJSONLSources(sources)
	return sources, nil
}

// discoverSessionPaths finds all Gemini session file paths under the Gemini
// directory, including child JSONL files one level below chats/. <dir> is either a
// SHA-256 project hash (old layout) or a project name (new layout); symlinked
// hash directories are followed (matching the watcher). Project resolution is
// applied by sourceRef via BuildGeminiProjectMap/ResolveGeminiProject, so this
// helper only enumerates source paths.
func (s geminiSourceSet) discoverSessionPaths(ctx context.Context, root string) []string {
	if root == "" {
		return nil
	}

	tmpDir := filepath.Join(root, "tmp")
	hashDirs, err := os.ReadDir(tmpDir)
	if err != nil {
		return nil
	}

	var paths []string
	for _, hd := range hashDirs {
		if !parser.IsDirOrSymlink(hd, tmpDir) {
			continue
		}
		chatsDir := filepath.Join(tmpDir, hd.Name(), geminiChatsDir)
		entries, err := os.ReadDir(chatsDir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			// Collected discovery skips unreadable folders and keeps their siblings.
			_ = emitGeminiChatEntry(ctx, chatsDir, entry, func(path string) error {
				paths = append(paths, path)
				return nil
			})
		}
	}
	return paths
}

func (s geminiSourceSet) WatchPlan(context.Context) (parser.WatchPlan, error) {
	roots := make([]parser.WatchRoot, 0, len(s.roots))
	for _, root := range s.roots {
		tmp := filepath.Join(root, "tmp")
		roots = append(roots, parser.WatchRoot{
			Path:         tmp,
			Recursive:    true,
			IncludeGlobs: []string{"session-*.json", "*.jsonl"},
			DebounceKey:  string(parser.AgentGemini) + ":tmp:" + tmp,
		})
		roots = append(roots, parser.WatchRoot{
			Path:         root,
			Recursive:    false,
			IncludeGlobs: []string{"projects.json", "trustedFolders.json"},
			DebounceKey:  string(parser.AgentGemini) + ":projects:" + root,
		})
	}
	return parser.WatchPlan{Roots: roots}, nil
}

func (s geminiSourceSet) SourcesForChangedPath(
	ctx context.Context,
	req parser.ChangedPathRequest,
) ([]parser.SourceRef, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	for _, root := range s.roots {
		if geminiProjectMetadataPath(root, req.Path) {
			return s.discoverRoot(ctx, root)
		}
		source, ok := s.sourceRef(root, req.Path)
		if ok {
			return []parser.SourceRef{source}, nil
		}
		if sourceset.JSONLMissingPathFallbackAllowed(req) {
			source, ok = s.sourceRefForPath(root, req.Path, false)
			if ok {
				return []parser.SourceRef{source}, nil
			}
		}
	}
	return nil, nil
}

func (s geminiSourceSet) FindSource(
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

// findSourceFile locates a Gemini session file by its session UUID under root,
// searching all project hash directories. The session filename embeds the first
// eight characters of the UUID, so candidates are pre-filtered on that prefix
// before confirming the recorded sessionId matches.
func (s geminiSourceSet) findSourceFile(root, sessionID string) string {
	if root == "" || !parser.IsValidSessionID(sessionID) ||
		len(sessionID) < 8 {
		return ""
	}

	tmpDir := filepath.Join(root, "tmp")
	hashDirs, err := os.ReadDir(tmpDir)
	if err != nil {
		return ""
	}

	for _, hd := range hashDirs {
		if !parser.IsDirOrSymlink(hd, tmpDir) {
			continue
		}
		chatsDir := filepath.Join(tmpDir, hd.Name(), geminiChatsDir)
		entries, err := os.ReadDir(chatsDir)
		if err != nil {
			continue
		}
		for _, sf := range entries {
			if sf.IsDir() {
				continue
			}
			name := sf.Name()
			if !isGeminiSessionFilename(name) {
				continue
			}
			if strings.Contains(name, sessionID[:8]) {
				path := filepath.Join(chatsDir, name)
				if confirmGeminiSessionID(path, sessionID) {
					return path
				}
			}
		}
	}
	return ""
}

// confirmGeminiSessionID reads the sessionId field from a Gemini file to
// confirm it matches the expected ID.
func confirmGeminiSessionID(path, sessionID string) bool {
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	return GeminiSessionID(data) == sessionID
}

func (s geminiSourceSet) Fingerprint(
	ctx context.Context,
	source parser.SourceRef,
) (parser.SourceFingerprint, error) {
	if err := ctx.Err(); err != nil {
		return parser.SourceFingerprint{}, err
	}
	root, path, ok := s.rootPathFromSource(source)
	if !ok {
		return parser.SourceFingerprint{}, errors.New("gemini source path unavailable")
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
	h := sha256.New()
	if err := addGeminiFingerprintPart(ctx, h, "session", path, info); err != nil {
		return parser.SourceFingerprint{}, err
	}
	if _, err := fmt.Fprintf(
		h, "project\x00%s\x00",
		s.resolvedProjectForFingerprint(root, path, source),
	); err != nil {
		return parser.SourceFingerprint{}, err
	}
	fingerprint.Hash = hex.EncodeToString(h.Sum(nil))
	return fingerprint, nil
}

// geminiSessionDirHash extracts the tmp/<dirHash>/chats component that keys
// the session's project resolution.
func geminiSessionDirHash(root, path string) (string, bool) {
	rel, ok := parser.RelUnder(filepath.Clean(root), filepath.Clean(path))
	if !ok {
		return "", false
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	if (len(parts) != 4 && len(parts) != 5) || parts[0] != "tmp" || parts[2] != geminiChatsDir {
		return "", false
	}
	return parts[1], true
}

// resolvedProjectForFingerprint returns the only metadata this session's
// parse consumes: its resolved project name. Root-wide metadata files must
// not leak into unrelated sessions' fingerprints (they used to
// mass-invalidate the whole root on any edit).
func (s geminiSourceSet) resolvedProjectForFingerprint(
	root, path string, source parser.SourceRef,
) string {
	if source.ProjectHint != "" {
		return source.ProjectHint
	}
	dirHash, ok := geminiSessionDirHash(root, path)
	if !ok {
		return ""
	}
	return ResolveGeminiProject(dirHash, buildGeminiProjectMap(root)).Project
}

func (s geminiSourceSet) rootPathFromSource(source parser.SourceRef) (string, string, bool) {
	switch src := source.Opaque.(type) {
	case geminiSource:
		return src.Root, src.Path, src.Path != ""
	case *geminiSource:
		if src != nil && src.Path != "" {
			return src.Root, src.Path, true
		}
	}
	for _, candidate := range []string{source.DisplayPath, source.FingerprintKey, source.Key} {
		for _, root := range s.roots {
			if ref, ok := s.sourceRef(root, candidate); ok {
				src := ref.Opaque.(geminiSource)
				return src.Root, src.Path, true
			}
		}
	}
	return "", "", false
}

func (s geminiSourceSet) sourceRef(root, path string) (parser.SourceRef, bool) {
	return s.sourceRefForPath(root, path, true)
}

// SourceForReconciliation rebuilds an exact source already admitted by
// streaming discovery. The discovered project hint is authoritative here, so
// rehydration must not rebuild root-wide Gemini project metadata per source.
func (s geminiSourceSet) SourceForReconciliation(
	ctx context.Context, path, project string,
) (parser.SourceRef, bool, error) {
	if err := ctx.Err(); err != nil {
		return parser.SourceRef{}, false, err
	}
	for _, root := range s.roots {
		source, ok := s.sourceRefForPathWithProjectMap(
			root, path, true, map[string]GeminiProject{},
		)
		if !ok {
			continue
		}
		if project != "" {
			source.ProjectHint = project
		}
		return source, true, nil
	}
	return parser.SourceRef{}, false, nil
}

func (s geminiSourceSet) sourceRefForPath(
	root, path string,
	requireRegular bool,
) (parser.SourceRef, bool) {
	return s.sourceRefForPathWithProjectMap(root, path, requireRegular, nil)
}

// sourceRefForPathWithProjectMap builds a SourceRef using a caller-supplied
// project map. Discovery builds the map once per root and passes it for every
// source; single-path callers pass nil and the map is built for that one path.
func (s geminiSourceSet) sourceRefForPathWithProjectMap(
	root, path string,
	requireRegular bool,
	projectMap map[string]GeminiProject,
) (parser.SourceRef, bool) {
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	rel, ok := parser.RelUnder(root, path)
	if !ok || (requireRegular && !parser.IsRegularFile(path)) {
		return parser.SourceRef{}, false
	}
	sepParts := strings.Split(filepath.ToSlash(rel), "/")
	if len(sepParts) < 4 || !GeminiSessionEntry(sepParts, false) {
		return parser.SourceRef{}, false
	}
	if projectMap == nil {
		projectMap = buildGeminiProjectMap(root)
	}
	project := ResolveGeminiProject(sepParts[1], projectMap)
	resolution := parser.SourceCwdResolution{State: parser.SourceCwdUnavailable}
	if project.Cwd != "" {
		resolution = parser.SourceCwdResolution{State: parser.SourceCwdResolved, Path: project.Cwd}
	}
	return parser.SourceRef{
		Provider:       parser.AgentGemini,
		Key:            path,
		DisplayPath:    path,
		FingerprintKey: path,
		ProjectHint:    project.Project,
		CwdResolution:  resolution,
		Opaque: geminiSource{
			Root: root,
			Path: path,
		},
	}, true
}

// buildGeminiProjectMap indirects BuildGeminiProjectMap so discovery can build
// the project map once per root and tests can observe how often it runs.
var buildGeminiProjectMap = BuildGeminiProjectMap

// newGeminiDiscoveryMap indirects the disk-backed metadata map so tests can
// verify that empty Gemini roots do not initialize it.
var newGeminiDiscoveryMap = parser.NewDiscoveryDiskMapForContext

// IsGeminiProjectMetadataFile reports whether path names one of the
// root-level Gemini project-metadata files whose changes fan out to every
// session under the root. The Gemini watch plan only emits these names from
// the non-recursive root watch, so a basename check is sufficient for
// callers without the root at hand.
func IsGeminiProjectMetadataFile(path string) bool {
	base := filepath.Base(path)
	return base == "projects.json" || base == "trustedFolders.json"
}

func geminiProjectMetadataPath(root, path string) bool {
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	rel, ok := parser.RelUnder(root, path)
	if !ok {
		return false
	}
	rel = filepath.ToSlash(rel)
	return rel == "projects.json" || rel == "trustedFolders.json"
}

func addGeminiFingerprintPart(
	ctx context.Context,
	h hash.Hash,
	label string,
	path string,
	info os.FileInfo,
) error {
	if _, err := fmt.Fprintf(
		h,
		"%s\x00%s\x00%d\x00%d\x00",
		label,
		path,
		info.Size(),
		info.ModTime().UnixNano(),
	); err != nil {
		return err
	}
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open %s: %w", path, err)
	}
	defer f.Close()
	n, err := io.Copy(h, f)
	parser.RecordContentRead(ctx, n)
	if err != nil {
		return fmt.Errorf("hash %s: %w", path, err)
	}
	return nil
}

func geminiProviderCapabilities() parser.Capabilities {
	return parser.Capabilities{
		Source: parser.SourceCapabilities{
			DiscoverSources:      parser.CapabilitySupported,
			StreamingDiscovery:   parser.CapabilitySupported,
			WatchSources:         parser.CapabilitySupported,
			ClassifyChangedPath:  parser.CapabilitySupported,
			ChangedPathRelevance: parser.CapabilitySupported,
			FindSource:           parser.CapabilitySupported,
			CompositeFingerprint: parser.CapabilitySupported,
			IncrementalAppend:    parser.CapabilityNotApplicable,
			MultiSessionSource:   parser.CapabilityNotApplicable,
			PerSessionErrors:     parser.CapabilityNotApplicable,
			ExcludedSessions:     parser.CapabilityNotApplicable,
			ForceReplaceOnParse:  parser.CapabilityNotApplicable,
			SharedSessionIDs:     parser.CapabilitySupported,
		},
		Content: parser.ContentCapabilities{
			Cwd:                  parser.CapabilitySupported,
			FirstMessage:         parser.CapabilitySupported,
			SessionName:          parser.CapabilitySupported,
			Thinking:             parser.CapabilitySupported,
			ToolCalls:            parser.CapabilitySupported,
			ToolResults:          parser.CapabilitySupported,
			PerMessageTokenUsage: parser.CapabilitySupported,
			Model:                parser.CapabilitySupported,
		},
		Sync: parser.ProviderSyncSemantics{
			FingerprintHashRequiredForFreshness: true,
		},
	}
}

// GeminiSessionEntry includes project metadata and paths to chat recordings.
func GeminiSessionEntry(parts []string, dir bool) bool {
	if len(parts) == 1 && !dir {
		return IsGeminiProjectMetadataFile(parts[0])
	}
	if parts[0] != "tmp" || len(parts) > 5 || len(parts) >= 3 && parts[2] != geminiChatsDir {
		return false
	}
	if len(parts) < 4 {
		return dir
	}
	if len(parts) == 5 {
		return !dir && parser.IsValidSessionID(parts[3]) && geminiChildFilename(parts[4])
	}
	if dir {
		return parser.IsValidSessionID(parts[3])
	}
	return isGeminiSessionFilename(parts[3])
}

func geminiChildFilename(name string) bool {
	id, ok := strings.CutSuffix(name, ".jsonl")
	return ok && parser.IsValidSessionID(id)
}
