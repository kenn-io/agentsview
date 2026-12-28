package antigravity

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/sourceset"
)

var _ parser.Provider = (*antigravityCLIProvider)(nil)

type antigravityCLIProviderFactory struct {
	def parser.AgentDef
}

func NewAntigravityCLIProviderFactory(def parser.AgentDef) parser.ProviderFactory {
	return antigravityCLIProviderFactory{def: parser.CloneAgentDef(def)}
}

func (f antigravityCLIProviderFactory) Definition() parser.AgentDef {
	return parser.CloneAgentDef(f.def)
}

func (f antigravityCLIProviderFactory) Capabilities() parser.Capabilities {
	return antigravityCLIProviderCapabilities()
}

func (f antigravityCLIProviderFactory) NewProvider(cfg parser.ProviderConfig) parser.Provider {
	cfg = cfg.Clone()
	return &antigravityCLIProvider{
		Def:     parser.CloneAgentDef(f.def),
		Caps:    antigravityCLIProviderCapabilities(),
		Config:  cfg,
		sources: newAntigravityCLISourceSet(cfg),
	}
}

type antigravityCLIProvider struct {
	parser.ProviderBase
	sources antigravityCLISourceSet
}

func (p *antigravityCLIProvider) Discover(ctx context.Context) ([]parser.SourceRef, error) {
	return p.sources.Discover(ctx)
}

func (p *antigravityCLIProvider) DiscoverEach(ctx context.Context, yield func(parser.SourceRef) error) error {
	return p.sources.DiscoverEach(ctx, yield)
}

func (p *antigravityCLIProvider) WatchPlan(ctx context.Context) (parser.WatchPlan, error) {
	return p.sources.WatchPlan(ctx)
}

func (p *antigravityCLIProvider) SourcesForChangedPath(
	ctx context.Context,
	req parser.ChangedPathRequest,
) ([]parser.SourceRef, error) {
	return p.sources.SourcesForChangedPath(ctx, req)
}

func (p *antigravityCLIProvider) ChangedPathRelevance(
	ctx context.Context,
	req parser.ChangedPathRequest,
) (parser.ChangedPathRelevance, error) {
	if err := ctx.Err(); err != nil {
		return parser.ChangedPathUnclassified, err
	}
	for _, configured := range p.sources.roots {
		sessionRoot, ok := antigravityChangedRoot(configured, req, antigravityCLIContainerSpec, antigravityCLIWatchRootMatches)
		if !ok {
			continue
		}
		rel, ok := parser.RelUnder(sessionRoot, filepath.Clean(req.Path))
		if ok && (antigravityConversationIndexPath(rel) ||
			rel == parser.AntigravitySummariesDBName+"-shm") {
			return parser.ChangedPathNonData, nil
		}
	}
	return parser.ChangedPathUnclassified, nil
}

func (p *antigravityCLIProvider) FindSource(
	ctx context.Context,
	req parser.FindSourceRequest,
) (parser.SourceRef, bool, error) {
	req = parser.ProviderFindRequestWithRawSessionID(p.Def, req)
	return p.sources.FindSource(ctx, req)
}

func (p *antigravityCLIProvider) Fingerprint(
	ctx context.Context,
	source parser.SourceRef,
) (parser.SourceFingerprint, error) {
	return p.sources.Fingerprint(ctx, source)
}

func (p *antigravityCLIProvider) Parse(
	ctx context.Context,
	req parser.ParseRequest,
) (parser.ParseOutcome, error) {
	if err := ctx.Err(); err != nil {
		return parser.ParseOutcome{}, err
	}
	src, ok := p.sources.sourceFromRef(req.Source)
	if !ok {
		return parser.ParseOutcome{}, errors.New("antigravity cli source path unavailable")
	}
	if _, err := os.Stat(src.Path); err != nil {
		if os.IsNotExist(err) {
			return parser.ParseOutcome{
				ResultSetComplete: true,
				ForceReplace:      true,
				SkipReason:        parser.SkipNoSession,
			}, nil
		}
		return parser.ParseOutcome{}, fmt.Errorf("stat %s: %w", src.Path, err)
	}
	machine := parser.FirstNonEmptyJSONLString(req.Machine, p.Config.Machine)
	cwd := ""
	if req.Source.CwdResolution.State == parser.SourceCwdResolved {
		cwd = req.Source.CwdResolution.Path
	}
	if p.sources.isRemoteRoot(src.Root) || req.Source.CwdResolution.State == parser.SourceCwdRemote {
		ctx = parser.WithoutFilesystemProjectDiscovery(ctx)
	}
	sess, msgs, usageEvents, status, err := p.parseSessionWithStatus(
		ctx,
		src.Path,
		req.Source.ProjectHint,
		cwd,
		machine,
	)
	if err != nil {
		return parser.ParseOutcome{}, err
	}
	if sess == nil {
		return parser.ParseOutcome{
			EmptyPlaceholderSessionIDs: []string{antigravityCLIIDPrefix + src.ID},
			ResultSetComplete:          true,
			SkipReason:                 parser.SkipNoSession,
		}, nil
	}
	if !strings.HasPrefix(src.ID, antigravityImplicitTag) {
		applyAntigravityTitle(ctx, sess, msgs, src.Root, src.ID)
	}
	if antigravityHashCoversSummary(req.Fingerprint.Hash, status.summaryDigest) {
		sess.File.Hash = req.Fingerprint.Hash
	}
	result := parser.ParseResultOutcome{
		Result: parser.ParseResult{
			Session:     *sess,
			Messages:    msgs,
			UsageEvents: usageEvents,
		},
		DataVersion: parser.DataVersionCurrent,
	}
	if status.NeedsRetry {
		result.DataVersion = parser.DataVersionNeedsRetry
		result.RetryReason = "antigravity cli source needs high-fidelity retry"
	}
	return parser.ParseOutcome{
		Results:           []parser.ParseResultOutcome{result},
		ResultSetComplete: true,
		ForceReplace:      true,
	}, nil
}

type antigravityCLISource struct {
	Root      string
	Path      string
	ID        string
	Project   string
	Workspace string
}

type antigravityCLISourceSet struct {
	roots       []string
	rewritePath func(string) string
	remoteRoots map[string]bool
}

func newAntigravityCLISourceSet(cfg parser.ProviderConfig) antigravityCLISourceSet {
	return antigravityCLISourceSet{
		roots:       sourceset.CleanJSONLRoots(cfg.Roots),
		rewritePath: cfg.PathRewriter,
		remoteRoots: antigravityRemoteRoots(cfg),
	}
}

// antigravityRemoteRoots returns the configured roots that hold another
// machine's sessions.
func antigravityRemoteRoots(cfg parser.ProviderConfig) map[string]bool {
	roots := make(map[string]bool)
	for root, machine := range cfg.SourceMachines {
		if machine != "" && machine != cfg.Machine {
			roots[filepath.Clean(root)] = true
		}
	}
	return roots
}

var antigravityCLIContainerSpec = sourceset.InstanceContainerSpec{
	Agent:         parser.AgentAntigravityCLI,
	DirectMarkers: []string{"conversations", "implicit"},
	AppDataDirs:   []string{"antigravity-acp", "antigravity-cli"},
	SessionRootEntries: []string{
		"annotations",
		"conversations",
		"implicit",
		"brain",
		"cache",
		"history.jsonl",
		parser.AntigravitySummariesDBName,
		parser.AntigravitySummariesDBName + "-wal",
		parser.AntigravitySummariesDBName + "-shm",
	},
	IsKnownContainer: isKnownAntigravityCLIContainer,
}

// isKnownAntigravityCLIContainer recognizes meta-harness Antigravity provider
// container paths such as ~/.t3/userdata/providers/antigravity even before any
// instance subdirectories exist, so live watching catches the first session.
func isKnownAntigravityCLIContainer(root string) bool {
	clean := filepath.Clean(root)
	return filepath.Base(clean) == "antigravity" &&
		filepath.Base(filepath.Dir(clean)) == "providers"
}

// ExpandAntigravityCLIRoot resolves a configured Antigravity CLI root into its
// concrete leaf session root(s), expanding meta-harness instance containers
// (such as T3 Code's providers/antigravity directory) into per-instance roots.
func ExpandAntigravityCLIRoot(root string) ([]string, error) {
	roots, _, err := antigravityCLIContainerSpec.ExpandRoot(root)
	return roots, err
}

func (s antigravityCLISourceSet) expandedRoots() ([]string, error) {
	return expandedAntigravityRoots(s.roots, antigravityCLIContainerSpec)
}

func (s antigravityCLISourceSet) isRemoteRoot(root string) bool {
	return s.rewritePath != nil || antigravityRemoteRoot(s.remoteRoots, root)
}

func antigravityRemoteRoot(remoteRoots map[string]bool, root string) bool {
	clean := filepath.Clean(root)
	if remoteRoots[clean] {
		return true
	}
	for configured := range remoteRoots {
		if parser.SamePath(configured, clean) {
			return true
		}
		if _, inside := parser.RelUnder(configured, clean); inside {
			return true
		}
	}
	return false
}

func (s antigravityCLISourceSet) Discover(ctx context.Context) ([]parser.SourceRef, error) {
	var sources []parser.SourceRef
	seen := make(map[string]struct{})
	roots, expandErr := s.expandedRoots()
	for _, root := range roots {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		files, projects := s.discoverSessionsAndProjects(root)
		for _, file := range files {
			// Thread the prebuilt project map so per-source resolution does not
			// re-read and re-parse history.jsonl for every project-less source.
			source, ok := s.sourceRefWithProjects(
				root, file.Path, file.Project, projects, false,
			)
			if ok {
				parser.AddJSONLSource(source, &sources, seen)
			}
		}
	}
	parser.SortJSONLSources(sources)
	if expandErr != nil {
		return sources, parser.IncompleteDiscoveryError(
			parser.AgentAntigravityCLI, "expand container root", expandErr,
		)
	}
	return sources, nil
}

func (s antigravityCLISourceSet) DiscoverEach(ctx context.Context, yield func(parser.SourceRef) error) error {
	roots, incompleteErr := s.expandedRoots()
	for _, root := range roots {
		if err := ctx.Err(); err != nil {
			return err
		}
		rootIncomplete, err := s.discoverRootEach(ctx, root, yield)
		if err != nil {
			return err
		}
		if rootIncomplete != nil {
			incompleteErr = errors.Join(incompleteErr, rootIncomplete)
		}
	}
	if incompleteErr != nil {
		return parser.IncompleteDiscoveryError(
			parser.AgentAntigravityCLI, "discover antigravity cli roots", incompleteErr,
		)
	}
	return nil
}

func (s antigravityCLISourceSet) discoverRootEach(
	ctx context.Context,
	root string,
	yield func(parser.SourceRef) error,
) (rootIncomplete error, fatalErr error) {
	var projects *parser.DiscoveryDiskMap
	if !parser.RawCaptureTraversal(ctx) {
		var err error
		projects, err = parser.NewDiscoveryDiskMapForContext(ctx)
		if err != nil {
			return nil, err
		}
		defer func() {
			if closeErr := projects.Close(); closeErr != nil && fatalErr == nil {
				fatalErr = closeErr
			}
		}()

		if err := projects.LoadJSONL(
			ctx, filepath.Join(root, "history.jsonl"), "conversationId", "workspace",
		); err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			rootIncomplete = errors.Join(rootIncomplete, err)
		}
		for id, workspace := range antigravityProjectMapFromLastConversations(
			filepath.Join(root, "cache", "last_conversations.json"),
		) {
			if err := projects.Put(ctx, id, workspace, true); err != nil {
				return nil, err
			}
		}
		// Matches buildAntigravityCLIProjectMap: the summary store only
		// fills conversations the history and cache leave unmapped.
		for id, summary := range loadAntigravitySummaries(ctx, root).byID {
			if summary.workspace == "" {
				continue
			}
			if err := projects.Put(ctx, id, summary.workspace, false); err != nil {
				return nil, err
			}
		}
	}
	for _, subdir := range []string{"conversations", "implicit"} {
		dir := filepath.Join(root, subdir)
		var callbackErr error
		err := parser.StreamDirectoryEntries(ctx, dir, func(entry os.DirEntry) error {
			if entry.IsDir() {
				return nil
			}
			_, ext, ok := antigravityCLIPathID(entry.Name())
			if !ok || subdir == "implicit" && ext != ".pb" {
				return nil
			}
			path := filepath.Join(dir, entry.Name())
			rawID, ok := antigravityCLISessionIDForPath(root, path)
			if !ok {
				return nil
			}
			var project string
			var err error
			if projects != nil {
				project, _, err = projects.Get(ctx, strings.TrimPrefix(rawID, antigravityImplicitTag))
			}
			if err != nil {
				callbackErr = err
				return err
			}
			if err := yield(s.newSourceRef(root, path, rawID, project, project)); err != nil {
				callbackErr = err
				return err
			}
			return nil
		})
		if callbackErr != nil {
			return nil, callbackErr
		}
		// Raw capture traversal stats directories before reading them; a captured
		// conversation need not have the other session directory.
		if errors.Is(err, os.ErrNotExist) && !errors.Is(err, parser.ErrStreamingDirectoryChanged) {
			continue
		}
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			rootIncomplete = errors.Join(rootIncomplete, err)
		}
	}
	return rootIncomplete, nil
}

// discoverSessions enumerates conversations/*.db, conversations/*.pb, and
// implicit/*.pb under the CLI root and tags each with its workspace (resolved
// via history.jsonl). It owns the on-disk discovery the package-level
// DiscoverAntigravityCLISessions free function used to provide. The result
// keeps the legacy DiscoveredFile shape so the project hint travels with each
// path.
func (s antigravityCLISourceSet) discoverSessions(root string) []parser.DiscoveredFile {
	files, _ := s.discoverSessionsAndProjects(root)
	return files
}

// discoverSessionsAndProjects enumerates sessions and also returns the project
// map it built from the current cache plus legacy history, so callers can
// thread the same map into per-source resolution instead of rebuilding it.
func (s antigravityCLISourceSet) discoverSessionsAndProjects(
	root string,
) ([]parser.DiscoveredFile, map[string]string) {
	if root == "" {
		return nil, nil
	}
	projects := buildAntigravityCLIProjectMap(root)
	var files []parser.DiscoveredFile
	for _, sub := range []string{"conversations", "implicit"} {
		dir := filepath.Join(root, sub)
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		byID := make(map[string]string)
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			name := e.Name()
			id, ext, ok := antigravityCLIPathID(name)
			if !ok || (sub == "implicit" && ext != ".pb") {
				continue
			}
			// Prefer the new SQLite source when both old and new files
			// exist for a conversation. They share a storage ID.
			if prev := byID[id]; prev == "" ||
				(strings.HasSuffix(prev, ".pb") && ext == ".db") {
				byID[id] = filepath.Join(dir, name)
			}
		}
		for id, path := range byID {
			files = append(files, parser.DiscoveredFile{
				Path:    path,
				Project: projects[id],
				Agent:   parser.AgentAntigravityCLI,
			})
		}
	}
	sort.Slice(files, func(i, j int) bool {
		return files[i].Path < files[j].Path
	})
	return files, projects
}

// findSourceFile locates the source file for a session id (without the agent
// prefix). An "implicit-" prefix routes to the implicit/ subdir; bare ids
// resolve under conversations/. It owns the lookup the package-level
// FindAntigravityCLISourceFile free function used to provide.
func (s antigravityCLISourceSet) findSourceFile(root, id string) string {
	if root == "" {
		return ""
	}
	if uuid, ok := strings.CutPrefix(id, antigravityImplicitTag); ok {
		if !parser.IsValidSessionID(uuid) {
			return ""
		}
		for _, ext := range []string{".pb"} {
			p := filepath.Join(root, "implicit", uuid+ext)
			if _, err := os.Stat(p); err == nil {
				return p
			}
		}
		return ""
	}
	if !parser.IsValidSessionID(id) {
		return ""
	}
	for _, ext := range []string{".db", ".pb"} {
		p := filepath.Join(root, "conversations", id+ext)
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return ""
}

func (s antigravityCLISourceSet) WatchPlan(context.Context) (parser.WatchPlan, error) {
	roots := make([]parser.WatchRoot, 0, len(s.roots)*6)
	for _, root := range s.roots {
		if antigravityCLIContainerSpec.IsContainer(root) {
			roots = append(roots, antigravityCLIContainerWatchRoot(root))
			continue
		}
		// annotations/ appears only once Antigravity writes a title. A missing
		// watch root sends the whole configured root to polling on watcher
		// backends that cannot claim missing roots, so watch it only when it
		// exists. Title reconciliation still reads a later annotations/,
		// because its state is part of the native-title cache key.
		annotations := filepath.Join(root, "annotations")
		if info, err := os.Stat(annotations); err == nil && info.IsDir() {
			roots = append(roots, parser.WatchRoot{
				Path:         annotations,
				Recursive:    false,
				IncludeGlobs: []string{"*.pbtxt"},
				DebounceKey:  string(parser.AgentAntigravityCLI) + ":annotations:" + root,
			})
		}
		roots = append(roots,
			// brain/<id>/*.md and the plaintext transcript at
			// brain/<id>/.system_generated/logs/transcript.jsonl are parsed.
			parser.WatchRoot{
				Path:      filepath.Join(root, "brain"),
				Recursive: true,
				MaxDepth:  1,
				ExtraDirectories: []string{
					"*/" + antigravityBrainGeneratedDir + "/" + antigravityBrainLogsDir,
				},
				IncludeGlobs: []string{
					"*.md",
					"*.md.metadata.json",
					antigravityBrainTranscriptName,
				},
				DebounceKey: string(parser.AgentAntigravityCLI) + ":brain:" + root,
			},
			parser.WatchRoot{
				Path:         filepath.Join(root, "conversations"),
				Recursive:    false,
				IncludeGlobs: []string{"*.db", "*.db-wal", "*.pb", "*.trajectory.json"},
				DebounceKey:  string(parser.AgentAntigravityCLI) + ":conversations:" + root,
			},
			parser.WatchRoot{
				Path:      root,
				Recursive: false,
				IncludeGlobs: []string{
					"history.jsonl",
					parser.AntigravitySummariesDBName,
					parser.AntigravitySummariesDBName + "-wal",
				},
				DebounceKey: string(parser.AgentAntigravityCLI) + ":history:" + root,
			},
			parser.WatchRoot{
				Path:         filepath.Join(root, "cache"),
				Recursive:    false,
				IncludeGlobs: []string{"last_conversations.json"},
				DebounceKey:  string(parser.AgentAntigravityCLI) + ":workspace-cache:" + root,
			},
			parser.WatchRoot{
				Path:         filepath.Join(root, "implicit"),
				Recursive:    false,
				IncludeGlobs: []string{"*.pb", "*.trajectory.json"},
				DebounceKey:  string(parser.AgentAntigravityCLI) + ":implicit:" + root,
			},
		)
	}
	return parser.WatchPlan{Roots: roots}, nil
}

// antigravityCLIContainerWatchRoot bounds recursive watching under a
// meta-harness container (such as T3 Code's providers/antigravity directory) to
// the session subdirectories while excluding high-churn generated trees such
// as brain/<id>/scratch, .system_generated/steps, logs/chunks, builtin, and
// log. Both brain/<id> (for *.md / *.md.metadata.json artifacts) and
// brain/<id>/.system_generated/logs (for transcript.jsonl) are explicitly
// listed so files in both stay visible while intermediate directories such as
// brain/ and .system_generated/ stay quiet.
func antigravityCLIContainerWatchRoot(root string) parser.WatchRoot {
	brainLogsSuffix := "brain/*/" + antigravityBrainGeneratedDir + "/" + antigravityBrainLogsDir
	return parser.WatchRoot{
		Path:      root,
		Recursive: true,
		MaxDepth:  1,
		ExtraDirectories: []string{
			// Single-profile (<root>/antigravity-{acp,cli}/...) and
			// direct-instance (<root>/<instance>/...) containers:
			"*/annotations",
			"*/conversations",
			"*/implicit",
			"*/cache",
			"*/brain/*",
			"*/" + brainLogsSuffix,
			// Nested-instance (<root>/<instance>/antigravity-{acp,cli}/...) containers:
			"*/antigravity-acp",
			"*/antigravity-acp/annotations",
			"*/antigravity-acp/conversations",
			"*/antigravity-acp/implicit",
			"*/antigravity-acp/cache",
			"*/antigravity-acp/brain/*",
			"*/antigravity-acp/" + brainLogsSuffix,
			"*/antigravity-cli",
			"*/antigravity-cli/annotations",
			"*/antigravity-cli/conversations",
			"*/antigravity-cli/implicit",
			"*/antigravity-cli/cache",
			"*/antigravity-cli/brain/*",
			"*/antigravity-cli/" + brainLogsSuffix,
		},
		IncludeGlobs: []string{
			"*.db",
			"*.db-wal",
			"*.pb",
			"*.pbtxt",
			"*.trajectory.json",
			"*.md",
			"*.md.metadata.json",
			antigravityBrainTranscriptName,
			"history.jsonl",
			"last_conversations.json",
		},
		DebounceKey: string(parser.AgentAntigravityCLI) + ":container:" + root,
	}
}

func (s antigravityCLISourceSet) SourcesForChangedPath(
	ctx context.Context,
	req parser.ChangedPathRequest,
) ([]parser.SourceRef, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	for _, configured := range s.roots {
		sessionRoot, ok := antigravityChangedRoot(configured, req, antigravityCLIContainerSpec, antigravityCLIWatchRootMatches)
		if !ok {
			continue
		}
		if sources := s.sourcesForChangedPath(sessionRoot, req); len(sources) > 0 {
			return sources, nil
		}
	}
	return nil, nil
}

func (s antigravityCLISourceSet) FindSource(
	ctx context.Context,
	req parser.FindSourceRequest,
) (parser.SourceRef, bool, error) {
	if err := ctx.Err(); err != nil {
		return parser.SourceRef{}, false, err
	}
	roots, expandErr := s.expandedRoots()
	notFound := func() (parser.SourceRef, bool, error) {
		if expandErr != nil {
			return parser.SourceRef{}, false, parser.IncompleteDiscoveryError(
				parser.AgentAntigravityCLI, "expand container root", expandErr,
			)
		}
		return parser.SourceRef{}, false, nil
	}
	freshStoredSource := req.RequireFreshSource &&
		(req.StoredFilePath != "" || req.FingerprintKey != "")
	for _, path := range []string{req.StoredFilePath, req.FingerprintKey} {
		if path == "" {
			continue
		}
		for _, root := range roots {
			if source, ok := s.storedSourceRef(
				root, path, req.RawSessionID, req.RequireFreshSource,
			); ok {
				return source, true, nil
			}
		}
	}
	if freshStoredSource {
		return notFound()
	}
	if req.RawSessionID == "" {
		return notFound()
	}
	projects := make(map[string]map[string]string)
	for _, root := range roots {
		path := s.findSourceFile(root, req.RawSessionID)
		if path == "" {
			continue
		}
		var project string
		id := strings.TrimPrefix(req.RawSessionID, antigravityImplicitTag)
		if projects[root] == nil {
			projects[root] = buildAntigravityCLIProjectMap(root)
		}
		project = projects[root][id]
		if source, ok := s.sourceRef(root, path, project, false); ok {
			return source, true, nil
		}
	}
	return notFound()
}

func (s antigravityCLISourceSet) Fingerprint(
	ctx context.Context,
	source parser.SourceRef,
) (parser.SourceFingerprint, error) {
	if err := ctx.Err(); err != nil {
		return parser.SourceFingerprint{}, err
	}
	src, ok := s.sourceFromRef(source)
	if !ok {
		return parser.SourceFingerprint{}, errors.New("antigravity cli source path unavailable")
	}
	key := parser.FirstNonEmptyJSONLString(source.FingerprintKey, source.Key, src.Path)
	info, err := AntigravityCLIFileInfo(src.Path)
	if err != nil {
		if os.IsNotExist(err) {
			return parser.SourceFingerprint{Key: key}, nil
		}
		return parser.SourceFingerprint{}, err
	}
	hash, err := antigravityCLICompositeHash(ctx, src.Path, src.ID, src.Workspace, s.rewritePath)
	if err != nil {
		return parser.SourceFingerprint{}, err
	}
	return parser.SourceFingerprint{
		Key:     key,
		Size:    info.Size(),
		MTimeNS: info.ModTime().UnixNano(),
		Hash:    hash,
	}, nil
}

func (s antigravityCLISourceSet) sourceFromRef(
	source parser.SourceRef,
) (antigravityCLISource, bool) {
	switch src := source.Opaque.(type) {
	case antigravityCLISource:
		return src, src.Path != ""
	case *antigravityCLISource:
		if src != nil && src.Path != "" {
			return *src, true
		}
	}
	roots, _ := s.expandedRoots()
	for _, candidate := range []string{source.DisplayPath, source.FingerprintKey, source.Key} {
		for _, root := range roots {
			if ref, ok := s.sourceRef(root, candidate, source.ProjectHint, true); ok {
				src := ref.Opaque.(antigravityCLISource)
				return src, true
			}
		}
	}
	return antigravityCLISource{}, false
}

func (s antigravityCLISourceSet) sourcesForChangedPath(
	root string,
	req parser.ChangedPathRequest,
) []parser.SourceRef {
	root = filepath.Clean(root)
	path := filepath.Clean(req.Path)
	if parser.SamePath(path, filepath.Join(root, "history.jsonl")) {
		return s.sourcesForHistoryChange(root, req)
	}
	if parser.SamePath(path, filepath.Join(root, "cache", "last_conversations.json")) {
		return s.sourcesForHistoryChange(root, req)
	}
	if sourcePath, id, ok := antigravityCLISourcePathForEvent(root, path); ok {
		if source, ok := s.sourceRef(root, sourcePath, s.projectForID(root, id), true); ok {
			return []parser.SourceRef{source}
		}
	}
	id, ok := antigravityBrainID(root, path)
	if !ok {
		if transcriptRoot, transcriptID, okTranscript := antigravityBrainTranscriptConversation(path); okTranscript &&
			parser.SamePath(transcriptRoot, root) {
			id = transcriptID
			ok = true
		}
	}
	if ok {
		var sources []parser.SourceRef
		for _, sourcePath := range []string{
			antigravityCLIConversationSource(root, id),
			filepath.Join(root, "implicit", id+".pb"),
		} {
			if sourcePath == "" || !parser.IsRegularFile(sourcePath) {
				continue
			}
			source, ok := s.sourceRef(root, sourcePath, s.projectForID(root, id), false)
			if ok {
				sources = append(sources, source)
			}
		}
		parser.SortJSONLSources(sources)
		return sources
	}
	return nil
}

func (s antigravityCLISourceSet) sourcesForHistoryChange(
	root string,
	_ parser.ChangedPathRequest,
) []parser.SourceRef {
	return s.sourcesForUntaggedHistoryChange(root)
}

func (s antigravityCLISourceSet) sourcesForUntaggedHistoryChange(root string) []parser.SourceRef {
	var sources []parser.SourceRef
	seen := make(map[string]struct{})
	files, projects := s.discoverSessionsAndProjects(root)
	for _, file := range files {
		source, ok := s.sourceRefWithProjects(
			root, file.Path, file.Project, projects, false,
		)
		if ok {
			parser.AddJSONLSource(source, &sources, seen)
		}
	}
	parser.SortJSONLSources(sources)
	return sources
}

func (s antigravityCLISourceSet) storedSourceRef(
	root, path, rawSessionID string,
	requireFresh bool,
) (parser.SourceRef, bool) {
	id, ok := antigravityCLISessionIDForPath(root, path)
	if !ok {
		return parser.SourceRef{}, false
	}
	if rawSessionID != "" && id != rawSessionID {
		return parser.SourceRef{}, false
	}
	projectID := strings.TrimPrefix(id, antigravityImplicitTag)
	if currentPath := s.findSourceFile(root, id); currentPath != "" {
		return s.sourceRef(root, currentPath, s.projectForID(root, projectID), false)
	}
	if requireFresh {
		return parser.SourceRef{}, false
	}
	return s.sourceRef(root, path, s.projectForID(root, projectID), true)
}

func (s antigravityCLISourceSet) sourceRef(
	root, path, project string,
	allowMissing bool,
) (parser.SourceRef, bool) {
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	id, ok := antigravityCLISessionIDForPath(root, path)
	if !ok {
		return parser.SourceRef{}, false
	}
	if !allowMissing && !parser.IsRegularFile(path) {
		return parser.SourceRef{}, false
	}
	workspace := s.projectForID(root, strings.TrimPrefix(id, antigravityImplicitTag))
	if project == "" {
		project = workspace
	}
	return s.newSourceRef(root, path, id, project, workspace), true
}

// sourceRefWithProjects is sourceRef but resolves a missing project from a
// prebuilt project map instead of rebuilding it from history.jsonl per call.
// Discovery builds the map once per root and threads it for every source.
func (s antigravityCLISourceSet) sourceRefWithProjects(
	root, path, project string,
	projects map[string]string,
	allowMissing bool,
) (parser.SourceRef, bool) {
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	id, ok := antigravityCLISessionIDForPath(root, path)
	if !ok {
		return parser.SourceRef{}, false
	}
	if !allowMissing && !parser.IsRegularFile(path) {
		return parser.SourceRef{}, false
	}
	workspace := projects[strings.TrimPrefix(id, antigravityImplicitTag)]
	if project == "" {
		project = workspace
	}
	return s.newSourceRef(root, path, id, project, workspace), true
}

func (s antigravityCLISourceSet) newSourceRef(
	root, path, id, project, workspace string,
) parser.SourceRef {
	cwd := normalizeAntigravityCLIWorkspace(workspace)
	resolution := parser.SourceCwdResolution{}
	if workspace != "" && cwd == "" {
		resolution.State = parser.SourceCwdAmbiguous
	} else if cwd != "" {
		resolution = parser.SourceCwdResolution{State: parser.SourceCwdResolved, Path: cwd}
	} else if loadAntigravitySummaries(context.Background(), root).err != nil {
		// The summary store may hold the only workspace for this
		// conversation, so an unreadable store must not clear a stored one.
		resolution.State = parser.SourceCwdUnavailable
	}
	return parser.SourceRef{
		Provider:       parser.AgentAntigravityCLI,
		Key:            id,
		DisplayPath:    path,
		FingerprintKey: path,
		ProjectHint:    project,
		CwdResolution:  resolution,
		Opaque: antigravityCLISource{
			Root:      root,
			Path:      path,
			ID:        id,
			Project:   project,
			Workspace: workspace,
		},
	}
}

func (s antigravityCLISourceSet) projectForID(root, id string) string {
	return buildAntigravityCLIProjectMap(root)[id]
}

func antigravityCLISourcePathForEvent(root, path string) (string, string, bool) {
	rel, ok := parser.RelUnder(filepath.Clean(root), filepath.Clean(path))
	if !ok {
		return "", "", false
	}
	parts := strings.Split(rel, string(filepath.Separator))
	if len(parts) != 2 || (parts[0] != "conversations" && parts[0] != "implicit") {
		return "", "", false
	}
	name := parts[1]
	switch {
	// A bare ".db-shm" event never resolves to the session: every parse's
	// read-only open rewrites that index, so honoring it would make each
	// parse schedule the next one. Committed writes land in the main file
	// or the -wal.
	case strings.HasSuffix(name, ".db") ||
		strings.HasSuffix(name, ".db-wal"):
		if parts[0] != "conversations" {
			return "", "", false
		}
		id := strings.TrimSuffix(strings.TrimSuffix(name, "-wal"), ".db")
		if !parser.IsValidSessionID(id) {
			return "", "", false
		}
		return filepath.Join(root, "conversations", id+".db"), id, true
	case strings.HasSuffix(name, ".pb"):
		id := strings.TrimSuffix(name, ".pb")
		if !parser.IsValidSessionID(id) {
			return "", "", false
		}
		if parts[0] == "conversations" {
			if dbPath := antigravityCLIConversationSource(root, id); dbPath != "" {
				return dbPath, id, true
			}
		}
		return filepath.Join(root, parts[0], id+".pb"), id, true
	case strings.HasSuffix(name, ".trajectory.json"):
		id := strings.TrimSuffix(name, ".trajectory.json")
		if !parser.IsValidSessionID(id) {
			return "", "", false
		}
		if parts[0] == "conversations" {
			sourcePath := antigravityCLIConversationSource(root, id)
			if sourcePath == "" {
				return "", "", false
			}
			return sourcePath, id, true
		}
		sourcePath := filepath.Join(root, parts[0], id+".pb")
		if !parser.IsRegularFile(sourcePath) {
			return "", "", false
		}
		return sourcePath, id, true
	default:
		return "", "", false
	}
}

func antigravityCLIConversationSource(root, id string) string {
	for _, path := range []string{
		filepath.Join(root, "conversations", id+".db"),
		filepath.Join(root, "conversations", id+".pb"),
	} {
		if parser.IsRegularFile(path) {
			return path
		}
	}
	return ""
}

func antigravityCLISessionIDForPath(root, path string) (string, bool) {
	rel, ok := parser.RelUnder(filepath.Clean(root), filepath.Clean(path))
	if !ok {
		return "", false
	}
	parts := strings.Split(rel, string(filepath.Separator))
	if len(parts) != 2 || (parts[0] != "conversations" && parts[0] != "implicit") {
		return "", false
	}
	id, ext, ok := antigravityCLIPathID(parts[1])
	if !ok {
		return "", false
	}
	if parts[0] == "implicit" {
		if ext != ".pb" {
			return "", false
		}
		return antigravityImplicitTag + id, true
	}
	return id, true
}

func antigravityCLIWatchRootMatches(root, watchRoot string) bool {
	watchRoot = filepath.Clean(watchRoot)
	for _, subdir := range []string{"annotations", "brain", "cache", "conversations", "implicit"} {
		if parser.SamePath(watchRoot, filepath.Join(root, subdir)) {
			return true
		}
	}
	return parser.SamePath(watchRoot, filepath.Clean(root))
}

func antigravityCLIProviderCapabilities() parser.Capabilities {
	source := sourceset.JSONLFileProviderSourceCapabilities()
	source.StreamingDiscovery = parser.CapabilitySupported
	source.ForceReplaceOnParse = parser.CapabilitySupported
	source.ChangedPathRelevance = parser.CapabilitySupported
	return parser.Capabilities{
		Source:     source,
		RawCapture: parser.RawCaptureCapabilities{Support: parser.CapabilitySupported, Shape: parser.RawCaptureShapeSQLiteArchive, Append: parser.RawCaptureAppendReplaceOnly, Snapshot: parser.RawCaptureSnapshotOnlineBackup},
		Content: parser.ContentCapabilities{
			FirstMessage:         parser.CapabilitySupported,
			SessionName:          parser.CapabilitySupported,
			Cwd:                  parser.CapabilitySupported,
			Relationships:        parser.CapabilitySupported,
			Thinking:             parser.CapabilitySupported,
			ToolCalls:            parser.CapabilitySupported,
			ToolResults:          parser.CapabilitySupported,
			PerMessageTokenUsage: parser.CapabilitySupported,
			AggregateUsageEvents: parser.CapabilitySupported,
			Model:                parser.CapabilitySupported,
		},
		// The fingerprint covers the summary store's workspace and parent,
		// which change without touching the conversation's own files.
		// SkipCacheFreshWithoutStoredRow keeps skipped empty implicit
		// placeholders cached while no row exists; any companion change alters
		// the composite hash in the cache key and invalidates the skip entry.
		// PartialDiscovery lets healthy standalone or sibling-instance roots
		// keep syncing when another container or instance is unreadable, while
		// still reporting DiscoveryIncompleteError so nothing is tombstoned.
		Sync: parser.ProviderSyncSemantics{
			FingerprintHashInCacheKey:           true,
			FingerprintHashRequiredForFreshness: true,
			SkipCacheFreshWithoutStoredRow:      true,
			PartialDiscovery:                    true,
		},
	}
}
