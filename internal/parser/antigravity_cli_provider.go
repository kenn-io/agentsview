package parser

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

var _ Provider = (*antigravityCLIProvider)(nil)

type antigravityCLIProviderFactory struct {
	def AgentDef
}

func newAntigravityCLIProviderFactory(def AgentDef) ProviderFactory {
	return antigravityCLIProviderFactory{def: cloneAgentDef(def)}
}

func (f antigravityCLIProviderFactory) Definition() AgentDef {
	return cloneAgentDef(f.def)
}

func (f antigravityCLIProviderFactory) Capabilities() Capabilities {
	return antigravityCLIProviderCapabilities()
}

func (f antigravityCLIProviderFactory) NewProvider(cfg ProviderConfig) Provider {
	cfg = cfg.Clone()
	return &antigravityCLIProvider{
		Def:     cloneAgentDef(f.def),
		Caps:    antigravityCLIProviderCapabilities(),
		Config:  cfg,
		sources: newAntigravityCLISourceSet(cfg),
	}
}

type antigravityCLIProvider struct {
	ProviderBase
	sources antigravityCLISourceSet
}

func (p *antigravityCLIProvider) Discover(ctx context.Context) ([]SourceRef, error) {
	return p.sources.Discover(ctx)
}

func (p *antigravityCLIProvider) DiscoverEach(ctx context.Context, yield func(SourceRef) error) error {
	return p.sources.DiscoverEach(ctx, yield)
}

func (p *antigravityCLIProvider) WatchPlan(ctx context.Context) (WatchPlan, error) {
	return p.sources.WatchPlan(ctx)
}

func (p *antigravityCLIProvider) SourcesForChangedPath(
	ctx context.Context,
	req ChangedPathRequest,
) ([]SourceRef, error) {
	return p.sources.SourcesForChangedPath(ctx, req)
}

func (p *antigravityCLIProvider) ChangedPathRelevance(
	ctx context.Context,
	req ChangedPathRequest,
) (ChangedPathRelevance, error) {
	if err := ctx.Err(); err != nil {
		return ChangedPathUnclassified, err
	}
	for _, root := range p.sources.roots {
		sessionRoot := root
		if instanceRoot, ok := antigravityCLIContainerSpec.InstanceRootForPath(root, req.Path); ok {
			sessionRoot = instanceRoot
			if req.WatchRoot != "" && !samePath(root, req.WatchRoot) &&
				!antigravityCLIWatchRootMatches(sessionRoot, req.WatchRoot) {
				continue
			}
		} else if req.WatchRoot != "" && !antigravityCLIWatchRootMatches(root, req.WatchRoot) {
			continue
		}
		rel, ok := relUnder(sessionRoot, filepath.Clean(req.Path))
		if ok && (antigravityConversationIndexPath(rel) ||
			rel == AntigravitySummariesDBName+"-shm") {
			return ChangedPathNonData, nil
		}
	}
	return ChangedPathUnclassified, nil
}

func (p *antigravityCLIProvider) FindSource(
	ctx context.Context,
	req FindSourceRequest,
) (SourceRef, bool, error) {
	req = ProviderFindRequestWithRawSessionID(p.Def, req)
	return p.sources.FindSource(ctx, req)
}

func (p *antigravityCLIProvider) Fingerprint(
	ctx context.Context,
	source SourceRef,
) (SourceFingerprint, error) {
	return p.sources.Fingerprint(ctx, source)
}

func (p *antigravityCLIProvider) Parse(
	ctx context.Context,
	req ParseRequest,
) (ParseOutcome, error) {
	if err := ctx.Err(); err != nil {
		return ParseOutcome{}, err
	}
	src, ok := p.sources.sourceFromRef(req.Source)
	if !ok {
		return ParseOutcome{}, errors.New("antigravity cli source path unavailable")
	}
	if _, err := os.Stat(src.Path); err != nil {
		if os.IsNotExist(err) {
			return ParseOutcome{
				ResultSetComplete: true,
				ForceReplace:      true,
				SkipReason:        SkipNoSession,
			}, nil
		}
		return ParseOutcome{}, fmt.Errorf("stat %s: %w", src.Path, err)
	}
	machine := firstNonEmptyJSONLString(req.Machine, p.Config.Machine)
	cwd := ""
	if req.Source.CwdResolution.State == SourceCwdResolved {
		cwd = req.Source.CwdResolution.Path
	}
	if req.Source.CwdResolution.State == SourceCwdRemote {
		ctx = WithoutFilesystemProjectDiscovery(ctx)
	}
	sess, msgs, usageEvents, status, err := p.parseSessionWithStatus(
		ctx,
		src.Path,
		req.Source.ProjectHint,
		cwd,
		machine,
	)
	if err != nil {
		return ParseOutcome{}, err
	}
	if sess == nil {
		return ParseOutcome{
			ResultSetComplete: true,
			ForceReplace:      true,
			SkipReason:        SkipNoSession,
		}, nil
	}
	if !strings.HasPrefix(src.ID, antigravityImplicitTag) {
		applyAntigravityTitle(ctx, sess, src.Root, src.ID)
	}
	if antigravityHashCoversSummary(req.Fingerprint.Hash, status.summaryDigest) {
		sess.File.Hash = req.Fingerprint.Hash
	}
	result := ParseResultOutcome{
		Result: ParseResult{
			Session:     *sess,
			Messages:    msgs,
			UsageEvents: usageEvents,
		},
		DataVersion: DataVersionCurrent,
	}
	if status.NeedsRetry {
		result.DataVersion = DataVersionNeedsRetry
		result.RetryReason = "antigravity cli source needs high-fidelity retry"
	}
	return ParseOutcome{
		Results:           []ParseResultOutcome{result},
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
	remote      bool
	remoteRoots map[string]bool
}

func newAntigravityCLISourceSet(cfg ProviderConfig) antigravityCLISourceSet {
	return antigravityCLISourceSet{
		roots:       cleanJSONLRoots(cfg.Roots),
		remote:      cfg.PathRewriter != nil,
		remoteRoots: antigravityRemoteRoots(cfg),
	}
}

// antigravityRemoteRoots returns the configured roots that hold another
// machine's sessions.
func antigravityRemoteRoots(cfg ProviderConfig) map[string]bool {
	roots := make(map[string]bool)
	for root, machine := range cfg.SourceMachines {
		if machine != "" && machine != cfg.Machine {
			roots[filepath.Clean(root)] = true
		}
	}
	return roots
}

var antigravityCLIContainerSpec = InstanceContainerSpec{
	Agent:         AgentAntigravityCLI,
	DirectMarkers: []string{"conversations", "implicit"},
	AppDataDirs:   []string{"antigravity-acp", "antigravity-cli"},
	SessionRootEntries: []string{
		"conversations",
		"implicit",
		"brain",
		"cache",
		"history.jsonl",
		AntigravitySummariesDBName,
		AntigravitySummariesDBName + "-wal",
		AntigravitySummariesDBName + "-shm",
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
	var roots []string
	var expandErr error
	seen := make(map[string]struct{}, len(s.roots))
	for _, root := range s.roots {
		expanded, _, err := antigravityCLIContainerSpec.ExpandRoot(root)
		if err != nil {
			expandErr = errors.Join(expandErr, err)
		}
		for _, candidate := range expanded {
			if _, dup := seen[candidate]; dup {
				continue
			}
			seen[candidate] = struct{}{}
			roots = append(roots, candidate)
		}
	}
	return roots, expandErr
}

func (s antigravityCLISourceSet) configuredRoot(root string) string {
	best := ""
	for _, candidate := range s.roots {
		instance, ok := antigravityCLIContainerSpec.InstanceRootForPath(candidate, filepath.Join(root, "conversations", "source.db"))
		if (samePath(candidate, root) || ok && samePath(instance, root)) && len(candidate) > len(best) {
			best = candidate
		}
	}
	if best == "" {
		return root
	}
	return best
}

func antigravityRemoteRoot(remoteRoots map[string]bool, root string) bool {
	clean := filepath.Clean(root)
	if remoteRoots[clean] {
		return true
	}
	for configured := range remoteRoots {
		if samePath(configured, clean) {
			return true
		}
		if _, inside := relUnder(configured, clean); inside {
			return true
		}
	}
	return false
}

func (s antigravityCLISourceSet) Discover(ctx context.Context) ([]SourceRef, error) {
	if hasSourcePathExclusion(ctx) {
		return collectDiscoveredSources(ctx, s.DiscoverEach)
	}
	var sources []SourceRef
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
				addJSONLSource(source, &sources, seen)
			}
		}
	}
	sortJSONLSources(sources)
	if expandErr != nil {
		return sources, incompleteDiscoveryError(
			AgentAntigravityCLI, "expand container root", expandErr,
		)
	}
	return sources, nil
}

func (s antigravityCLISourceSet) DiscoverEach(ctx context.Context, yield func(SourceRef) error) error {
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
		return incompleteDiscoveryError(
			AgentAntigravityCLI, "discover antigravity cli roots", incompleteErr,
		)
	}
	return nil
}

func (s antigravityCLISourceSet) discoverRootEach(
	ctx context.Context,
	root string,
	yield func(SourceRef) error,
) (rootIncomplete error, fatalErr error) {
	if s.sharedInputExcluded(ctx, root) {
		for _, subdir := range []string{"conversations", "implicit"} {
			err := streamDirectoryEntries(ctx, filepath.Join(root, subdir), func(entry os.DirEntry) error {
				id, ext, ok := antigravityCLIPathID(entry.Name())
				if entry.IsDir() || !ok || (subdir == "implicit" && ext != ".pb") {
					return nil
				}
				path := filepath.Join(root, subdir, entry.Name())
				return yield(s.excludedSharedSource(root, path, id))
			})
			if err != nil && !os.IsNotExist(err) {
				return nil, err
			}
		}
		return nil, nil
	}
	projects, err := newDiscoveryDiskMapForContext(ctx)
	if err != nil {
		return nil, err
	}
	defer func() {
		if closeErr := projects.close(); closeErr != nil && fatalErr == nil {
			fatalErr = closeErr
		}
	}()

	if err := projects.loadJSONL(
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
		if err := projects.put(ctx, id, workspace, true); err != nil {
			return nil, err
		}
	}
	// Matches buildAntigravityCLIProjectMap: the summary store only
	// fills conversations the history and cache leave unmapped.
	for id, summary := range loadAntigravitySummaries(ctx, root).byID {
		if summary.workspace == "" {
			continue
		}
		if err := projects.put(ctx, id, summary.workspace, false); err != nil {
			return nil, err
		}
	}
	for _, subdir := range []string{"conversations", "implicit"} {
		dir := filepath.Join(root, subdir)
		var callbackErr error
		err := streamDirectoryEntries(ctx, dir, func(entry os.DirEntry) error {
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
			project, _, err := projects.get(ctx, strings.TrimPrefix(rawID, antigravityImplicitTag))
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
func (s antigravityCLISourceSet) discoverSessions(root string) []DiscoveredFile {
	files, _ := s.discoverSessionsAndProjects(root)
	return files
}

// discoverSessionsAndProjects enumerates sessions and also returns the project
// map it built from the current cache plus legacy history, so callers can
// thread the same map into per-source resolution instead of rebuilding it.
func (s antigravityCLISourceSet) discoverSessionsAndProjects(
	root string,
) ([]DiscoveredFile, map[string]string) {
	if root == "" {
		return nil, nil
	}
	projects := buildAntigravityCLIProjectMap(root)
	var files []DiscoveredFile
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
			files = append(files, DiscoveredFile{
				Path:    path,
				Project: projects[id],
				Agent:   AgentAntigravityCLI,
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
		if !IsValidSessionID(uuid) {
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
	if !IsValidSessionID(id) {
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

func (s antigravityCLISourceSet) WatchPlan(context.Context) (WatchPlan, error) {
	roots := make([]WatchRoot, 0, len(s.roots)*5)
	for _, root := range s.roots {
		if antigravityCLIContainerSpec.IsContainer(root) {
			roots = append(roots, antigravityCLIContainerWatchRoot(root))
			continue
		}
		roots = append(roots,
			// brain/<id>/*.md and the plaintext transcript at
			// brain/<id>/.system_generated/logs/transcript.jsonl are parsed.
			WatchRoot{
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
				DebounceKey: string(AgentAntigravityCLI) + ":brain:" + root,
			},
			WatchRoot{
				Path:         filepath.Join(root, "conversations"),
				Recursive:    false,
				IncludeGlobs: []string{"*.db", "*.db-wal", "*.pb", "*.trajectory.json"},
				DebounceKey:  string(AgentAntigravityCLI) + ":conversations:" + root,
			},
			WatchRoot{
				Path:      root,
				Recursive: false,
				IncludeGlobs: []string{
					"history.jsonl",
					AntigravitySummariesDBName,
					AntigravitySummariesDBName + "-wal",
				},
				DebounceKey: string(AgentAntigravityCLI) + ":history:" + root,
			},
			WatchRoot{
				Path:         filepath.Join(root, "cache"),
				Recursive:    false,
				IncludeGlobs: []string{"last_conversations.json"},
				DebounceKey:  string(AgentAntigravityCLI) + ":workspace-cache:" + root,
			},
			WatchRoot{
				Path:         filepath.Join(root, "implicit"),
				Recursive:    false,
				IncludeGlobs: []string{"*.pb", "*.trajectory.json"},
				DebounceKey:  string(AgentAntigravityCLI) + ":implicit:" + root,
			},
		)
	}
	return WatchPlan{Roots: roots}, nil
}

// antigravityCLIContainerWatchRoot bounds recursive watching under a
// meta-harness container (such as T3 Code's providers/antigravity directory) to
// the session subdirectories while excluding high-churn generated trees such
// as brain/<id>/scratch, .system_generated/steps, logs/chunks, builtin, and
// log. Both brain/<id> (for *.md / *.md.metadata.json artifacts) and
// brain/<id>/.system_generated/logs (for transcript.jsonl) are explicitly
// listed so files in both stay visible while intermediate directories such as
// brain/ and .system_generated/ stay quiet.
func antigravityCLIContainerWatchRoot(root string) WatchRoot {
	brainLogsSuffix := "brain/*/" + antigravityBrainGeneratedDir + "/" + antigravityBrainLogsDir
	return WatchRoot{
		Path:      root,
		Recursive: true,
		MaxDepth:  1,
		ExtraDirectories: []string{
			// Single-profile (<root>/antigravity-{acp,cli}/...) and
			// direct-instance (<root>/<instance>/...) containers:
			"*/conversations",
			"*/implicit",
			"*/cache",
			"*/brain/*",
			"*/" + brainLogsSuffix,
			// Nested-instance (<root>/<instance>/antigravity-{acp,cli}/...) containers:
			"*/antigravity-acp",
			"*/antigravity-acp/conversations",
			"*/antigravity-acp/implicit",
			"*/antigravity-acp/cache",
			"*/antigravity-acp/brain/*",
			"*/antigravity-acp/" + brainLogsSuffix,
			"*/antigravity-cli",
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
			"*.trajectory.json",
			"*.md",
			"*.md.metadata.json",
			antigravityBrainTranscriptName,
			"history.jsonl",
			"last_conversations.json",
		},
		DebounceKey: string(AgentAntigravityCLI) + ":container:" + root,
	}
}

func (s antigravityCLISourceSet) SourcesForChangedPath(
	ctx context.Context,
	req ChangedPathRequest,
) ([]SourceRef, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	for _, root := range s.roots {
		sessionRoot := root
		if instanceRoot, ok := antigravityCLIContainerSpec.InstanceRootForPath(root, req.Path); ok {
			sessionRoot = instanceRoot
			if req.WatchRoot != "" && !samePath(root, req.WatchRoot) &&
				!antigravityCLIWatchRootMatches(sessionRoot, req.WatchRoot) {
				continue
			}
		} else if req.WatchRoot != "" && !antigravityCLIWatchRootMatches(root, req.WatchRoot) {
			continue
		}
		if s.sharedInputExcluded(ctx, sessionRoot) {
			if _, ok := relUnder(sessionRoot, req.Path); !ok {
				continue
			}
			if path, id, ok := antigravityCLISourcePathForEvent(sessionRoot, req.Path); ok {
				return []SourceRef{s.excludedSharedSource(sessionRoot, path, id)}, nil
			}
			return nil, nil
		}
		if sources := s.sourcesForChangedPath(sessionRoot, req); len(sources) > 0 {
			return sources, nil
		}
	}
	return nil, nil
}

func (s antigravityCLISourceSet) FindSource(
	ctx context.Context,
	req FindSourceRequest,
) (SourceRef, bool, error) {
	if err := ctx.Err(); err != nil {
		return SourceRef{}, false, err
	}
	roots, expandErr := s.expandedRoots()
	notFound := func() (SourceRef, bool, error) {
		if expandErr != nil {
			return SourceRef{}, false, incompleteDiscoveryError(
				AgentAntigravityCLI, "expand container root", expandErr,
			)
		}
		return SourceRef{}, false, nil
	}
	freshStoredSource := req.RequireFreshSource &&
		(req.StoredFilePath != "" || req.FingerprintKey != "")
	for _, path := range []string{req.StoredFilePath, req.FingerprintKey} {
		if path == "" {
			continue
		}
		for _, root := range roots {
			if s.sharedInputExcluded(ctx, root) {
				if id, ok := antigravityCLISessionIDForPath(root, path); ok {
					return s.excludedSharedSource(root, path, id), true, nil
				}
				continue
			}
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
		if s.sharedInputExcluded(ctx, root) {
			return s.excludedSharedSource(root, path, req.RawSessionID), true, nil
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

func (s antigravityCLISourceSet) sharedInputExcluded(ctx context.Context, root string) bool {
	return antigravityExcludedSharedInputAtRoot(ctx, AgentAntigravityCLI, root, s.configuredRoot(root)) != ""
}

func (s antigravityCLISourceSet) excludedSharedSource(root, path, id string) SourceRef {
	return SourceRef{
		Provider: AgentAntigravityCLI, ConfiguredRoot: s.configuredRoot(root), Key: id, DisplayPath: path,
		ContentPaths: func(context.Context) ([]string, error) { return antigravityCLISharedInputs(root), nil },
		Opaque:       antigravityCLISource{Root: root, Path: path, ID: id},
	}
}

func antigravityCLISharedInputs(root string) []string {
	store := filepath.Join(root, AntigravitySummariesDBName)
	return []string{filepath.Join(root, "history.jsonl"), filepath.Join(root, "cache", "last_conversations.json"), store, store + "-wal"}
}

func (s antigravityCLISourceSet) Fingerprint(
	ctx context.Context,
	source SourceRef,
) (SourceFingerprint, error) {
	if err := ctx.Err(); err != nil {
		return SourceFingerprint{}, err
	}
	src, ok := s.sourceFromRef(source)
	if !ok {
		return SourceFingerprint{}, errors.New("antigravity cli source path unavailable")
	}
	key := firstNonEmptyJSONLString(source.FingerprintKey, source.Key, src.Path)
	info, err := AntigravityCLIFileInfo(src.Path)
	if err != nil {
		if os.IsNotExist(err) {
			return SourceFingerprint{Key: key}, nil
		}
		return SourceFingerprint{}, err
	}
	hash, err := antigravityCLICompositeHash(ctx, src.Path, src.ID, src.Workspace)
	if err != nil {
		return SourceFingerprint{}, err
	}
	return SourceFingerprint{
		Key:     key,
		Size:    info.Size(),
		MTimeNS: info.ModTime().UnixNano(),
		Hash:    hash,
	}, nil
}

func (s antigravityCLISourceSet) sourceFromRef(
	source SourceRef,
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
	req ChangedPathRequest,
) []SourceRef {
	root = filepath.Clean(root)
	path := filepath.Clean(req.Path)
	if samePath(path, filepath.Join(root, "history.jsonl")) {
		return s.sourcesForHistoryChange(root, req)
	}
	if samePath(path, filepath.Join(root, "cache", "last_conversations.json")) {
		return s.sourcesForHistoryChange(root, req)
	}
	if sourcePath, id, ok := antigravityCLISourcePathForEvent(root, path); ok {
		if source, ok := s.sourceRef(root, sourcePath, s.projectForID(root, id), true); ok {
			return []SourceRef{source}
		}
	}
	id, ok := antigravityBrainID(root, path)
	if !ok {
		if transcriptRoot, transcriptID, okTranscript := antigravityBrainTranscriptConversation(path); okTranscript &&
			samePath(transcriptRoot, root) {
			id = transcriptID
			ok = true
		}
	}
	if ok {
		var sources []SourceRef
		for _, sourcePath := range []string{
			antigravityCLIConversationSource(root, id),
			filepath.Join(root, "implicit", id+".pb"),
		} {
			if sourcePath == "" || !IsRegularFile(sourcePath) {
				continue
			}
			source, ok := s.sourceRef(root, sourcePath, s.projectForID(root, id), false)
			if ok {
				sources = append(sources, source)
			}
		}
		sortJSONLSources(sources)
		return sources
	}
	return nil
}

func (s antigravityCLISourceSet) sourcesForHistoryChange(
	root string,
	_ ChangedPathRequest,
) []SourceRef {
	return s.sourcesForUntaggedHistoryChange(root)
}

func (s antigravityCLISourceSet) sourcesForUntaggedHistoryChange(root string) []SourceRef {
	var sources []SourceRef
	seen := make(map[string]struct{})
	files, projects := s.discoverSessionsAndProjects(root)
	for _, file := range files {
		source, ok := s.sourceRefWithProjects(
			root, file.Path, file.Project, projects, false,
		)
		if ok {
			addJSONLSource(source, &sources, seen)
		}
	}
	sortJSONLSources(sources)
	return sources
}

func (s antigravityCLISourceSet) storedSourceRef(
	root, path, rawSessionID string,
	requireFresh bool,
) (SourceRef, bool) {
	id, ok := antigravityCLISessionIDForPath(root, path)
	if !ok {
		return SourceRef{}, false
	}
	if rawSessionID != "" && id != rawSessionID {
		return SourceRef{}, false
	}
	projectID := strings.TrimPrefix(id, antigravityImplicitTag)
	if currentPath := s.findSourceFile(root, id); currentPath != "" {
		return s.sourceRef(root, currentPath, s.projectForID(root, projectID), false)
	}
	if requireFresh {
		return SourceRef{}, false
	}
	return s.sourceRef(root, path, s.projectForID(root, projectID), true)
}

func (s antigravityCLISourceSet) sourceRef(
	root, path, project string,
	allowMissing bool,
) (SourceRef, bool) {
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	id, ok := antigravityCLISessionIDForPath(root, path)
	if !ok {
		return SourceRef{}, false
	}
	if !allowMissing && !IsRegularFile(path) {
		return SourceRef{}, false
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
) (SourceRef, bool) {
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	id, ok := antigravityCLISessionIDForPath(root, path)
	if !ok {
		return SourceRef{}, false
	}
	if !allowMissing && !IsRegularFile(path) {
		return SourceRef{}, false
	}
	workspace := projects[strings.TrimPrefix(id, antigravityImplicitTag)]
	if project == "" {
		project = workspace
	}
	return s.newSourceRef(root, path, id, project, workspace), true
}

func (s antigravityCLISourceSet) newSourceRef(
	root, path, id, project, workspace string,
) SourceRef {
	cwd := normalizeAntigravityCLIWorkspace(workspace)
	resolution := SourceCwdResolution{}
	if s.remote || antigravityRemoteRoot(s.remoteRoots, root) {
		resolution.State = SourceCwdRemote
	} else if workspace != "" && cwd == "" {
		resolution.State = SourceCwdAmbiguous
	} else if cwd != "" {
		resolution = SourceCwdResolution{State: SourceCwdResolved, Path: cwd}
	} else if loadAntigravitySummaries(context.Background(), root).err != nil {
		// The summary store may hold the only workspace for this
		// conversation, so an unreadable store must not clear a stored one.
		resolution.State = SourceCwdUnavailable
	}
	return SourceRef{
		Provider:       AgentAntigravityCLI,
		ConfiguredRoot: s.configuredRoot(root),
		ContentPaths: func(context.Context) ([]string, error) {
			return append(antigravityCLICompanionPaths(path), antigravityCLISharedInputs(root)...), nil
		},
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
	rel, ok := relUnder(filepath.Clean(root), filepath.Clean(path))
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
		if !IsValidSessionID(id) {
			return "", "", false
		}
		return filepath.Join(root, "conversations", id+".db"), id, true
	case strings.HasSuffix(name, ".pb"):
		id := strings.TrimSuffix(name, ".pb")
		if !IsValidSessionID(id) {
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
		if !IsValidSessionID(id) {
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
		if !IsRegularFile(sourcePath) {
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
		if IsRegularFile(path) {
			return path
		}
	}
	return ""
}

func antigravityCLISessionIDForPath(root, path string) (string, bool) {
	rel, ok := relUnder(filepath.Clean(root), filepath.Clean(path))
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
	for _, subdir := range []string{"brain", "cache", "conversations", "implicit"} {
		if samePath(watchRoot, filepath.Join(root, subdir)) {
			return true
		}
	}
	return samePath(watchRoot, filepath.Clean(root))
}

func antigravityCLIProviderCapabilities() Capabilities {
	source := jsonlFileProviderSourceCapabilities()
	source.StreamingDiscovery = CapabilitySupported
	source.ForceReplaceOnParse = CapabilitySupported
	source.ChangedPathRelevance = CapabilitySupported
	return Capabilities{
		Source: source,
		Content: ContentCapabilities{
			FirstMessage:         CapabilitySupported,
			SessionName:          CapabilitySupported,
			Cwd:                  CapabilitySupported,
			Relationships:        CapabilitySupported,
			Thinking:             CapabilitySupported,
			ToolCalls:            CapabilitySupported,
			ToolResults:          CapabilitySupported,
			PerMessageTokenUsage: CapabilitySupported,
			AggregateUsageEvents: CapabilitySupported,
			Model:                CapabilitySupported,
		},
		// The fingerprint covers the summary store's workspace and parent,
		// which change without touching the conversation's own files.
		// PartialDiscovery lets healthy standalone or sibling-instance roots
		// keep syncing when another container or instance is unreadable, while
		// still reporting DiscoveryIncompleteError so nothing is tombstoned.
		Sync: ProviderSyncSemantics{
			FingerprintHashInCacheKey:           true,
			FingerprintHashRequiredForFreshness: true,
			PartialDiscovery:                    true,
		},
	}
}
