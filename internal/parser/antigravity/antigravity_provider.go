package antigravity

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/sourceset"
)

var _ parser.Provider = (*antigravityProvider)(nil)

type antigravityProviderFactory struct {
	def parser.AgentDef
}

func NewProviderFactory(def parser.AgentDef) parser.ProviderFactory {
	return antigravityProviderFactory{def: parser.CloneAgentDef(def)}
}

func (f antigravityProviderFactory) Definition() parser.AgentDef {
	return parser.CloneAgentDef(f.def)
}

func (f antigravityProviderFactory) Capabilities() parser.Capabilities {
	return antigravityProviderCapabilities()
}

func (f antigravityProviderFactory) NewProvider(cfg parser.ProviderConfig) parser.Provider {
	cfg = cfg.Clone()
	return &antigravityProvider{
		Def:     parser.CloneAgentDef(f.def),
		Caps:    antigravityProviderCapabilities(),
		Config:  cfg,
		sources: newAntigravitySourceSet(cfg),
	}
}

type antigravityProvider struct {
	parser.ProviderBase
	sources antigravitySourceSet
}

func (p *antigravityProvider) Discover(ctx context.Context) ([]parser.SourceRef, error) {
	return p.sources.Discover(ctx)
}

func (p *antigravityProvider) DiscoverEach(ctx context.Context, yield func(parser.SourceRef) error) error {
	return p.sources.DiscoverEach(ctx, yield)
}

func (p *antigravityProvider) WatchPlan(ctx context.Context) (parser.WatchPlan, error) {
	return p.sources.WatchPlan(ctx)
}

func (p *antigravityProvider) SourcesForChangedPath(
	ctx context.Context,
	req parser.ChangedPathRequest,
) ([]parser.SourceRef, error) {
	return p.sources.SourcesForChangedPath(ctx, req)
}

func (p *antigravityProvider) ChangedPathRelevance(
	ctx context.Context,
	req parser.ChangedPathRequest,
) (parser.ChangedPathRelevance, error) {
	if err := ctx.Err(); err != nil {
		return parser.ChangedPathUnclassified, err
	}
	for _, configured := range p.sources.roots {
		root, ok := antigravityChangedRoot(configured, req, antigravityContainerSpec, antigravityWatchRootMatches)
		if !ok {
			continue
		}
		rel, ok := parser.RelUnder(root, filepath.Clean(req.Path))
		if ok && (antigravityConversationIndexPath(rel) ||
			rel == parser.AntigravitySummariesDBName+"-shm") {
			return parser.ChangedPathNonData, nil
		}
	}
	return parser.ChangedPathUnclassified, nil
}

// antigravityConversationIndexPath reports whether rel names the WAL index of
// a conversation database. Every read-only open rewrites that index without
// changing session data; committed writes land in the main file or the -wal.
func antigravityConversationIndexPath(rel string) bool {
	name := filepath.Base(rel)
	return filepath.Dir(rel) == "conversations" &&
		strings.HasSuffix(name, ".db-shm") &&
		parser.IsValidSessionID(strings.TrimSuffix(name, ".db-shm"))
}

func (p *antigravityProvider) FindSource(
	ctx context.Context,
	req parser.FindSourceRequest,
) (parser.SourceRef, bool, error) {
	req = parser.ProviderFindRequestWithRawSessionID(p.Def, req)
	return p.sources.FindSource(ctx, req)
}

func (p *antigravityProvider) Fingerprint(
	ctx context.Context,
	source parser.SourceRef,
) (parser.SourceFingerprint, error) {
	return p.sources.Fingerprint(ctx, source)
}

func (p *antigravityProvider) Parse(
	ctx context.Context,
	req parser.ParseRequest,
) (parser.ParseOutcome, error) {
	if err := ctx.Err(); err != nil {
		return parser.ParseOutcome{}, err
	}
	src, ok := p.sources.sourceFromRef(req.Source)
	if !ok {
		return parser.ParseOutcome{}, errors.New("antigravity source path unavailable")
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
	// The parse reads the store itself rather than trusting what discovery
	// saw.
	summaries := loadAntigravitySummaries(ctx, src.Root)
	project := summaries.byID[src.ID].workspace
	if project != "" {
		// A remote workspace names a folder on another machine, so its
		// project comes from the path text alone, as for the CLI provider.
		projectCtx := ctx
		if p.sources.isRemoteRoot(src.Root) || req.Source.CwdResolution.State == parser.SourceCwdRemote || p.Config.PathRewriter != nil {
			projectCtx = parser.WithoutFilesystemProjectDiscovery(projectCtx)
		}
		if normalized := parser.ExtractProjectFromCwdWithBranchContext(projectCtx, project, ""); normalized != "" {
			project = normalized
		}
	}
	sess, msgs, usageEvents, err := p.parseSession(ctx,
		src.Path,
		project,
		machine,
	)
	if err != nil {
		return parser.ParseOutcome{}, err
	}
	if sess == nil {
		return parser.ParseOutcome{
			ResultSetComplete: true,
			ForceReplace:      true,
			SkipReason:        parser.SkipNoSession,
		}, nil
	}
	if req.Source.CwdResolution.State == parser.SourceCwdResolved {
		sess.Cwd = req.Source.CwdResolution.Path
	}
	if parent := summaries.parent(src.ID); parent != "" {
		sess.ParentSessionID = antigravityIDPrefix + parent
		sess.RelationshipType = parser.RelSubagent
	}
	applyAntigravityTitle(ctx, sess, msgs, src.Root, src.ID)
	if antigravityHashCoversSummary(req.Fingerprint.Hash, summaries.fingerprintDigest(src.ID)) {
		sess.File.Hash = req.Fingerprint.Hash
	}
	return parser.ParseOutcome{
		Results: []parser.ParseResultOutcome{{
			Result: parser.ParseResult{
				Session:     *sess,
				Messages:    msgs,
				UsageEvents: usageEvents,
			},
			DataVersion: parser.DataVersionCurrent,
		}},
		ResultSetComplete: true,
		ForceReplace:      true,
	}, nil
}

type antigravitySource struct {
	Root string
	Path string
	ID   string
}

type antigravitySourceSet struct {
	roots       []string
	remote      bool
	remoteRoots map[string]bool
}

func newAntigravitySourceSet(cfg parser.ProviderConfig) antigravitySourceSet {
	return antigravitySourceSet{
		roots:       sourceset.CleanJSONLRoots(cfg.Roots),
		remote:      cfg.PathRewriter != nil,
		remoteRoots: antigravityRemoteRoots(cfg),
	}
}

var antigravityContainerSpec = sourceset.InstanceContainerSpec{
	Agent:              parser.AgentAntigravity,
	DirectMarkers:      []string{"conversations", "brain"},
	SessionRootEntries: []string{"annotations", "conversations", "brain", parser.AntigravitySummariesDBName, parser.AntigravitySummariesDBName + "-wal", parser.AntigravitySummariesDBName + "-shm"},
	// Watch Orca's container before the first chat exists, including its
	// cross-drive fallback on Windows.
	IsKnownContainer: func(root string) bool {
		return filepath.Base(root) == "agy-sessions" ||
			(filepath.Base(root) == "sessions" && filepath.Base(filepath.Dir(root)) == ".gemini")
	},
}

// ExpandAntigravityRoot returns the IDE home or its immediate child homes.
func ExpandAntigravityRoot(root string) ([]string, error) {
	roots, _, err := antigravityContainerSpec.ExpandRoot(root)
	return roots, err
}

// ExpandAntigravityRoots expands each configured root for agent into its
// homes, joining the errors of roots that could not be fully read.
func ExpandAntigravityRoots(agent parser.AgentType, configured []string) ([]string, error) {
	spec := antigravityContainerSpec
	if agent == parser.AgentAntigravityCLI {
		spec = antigravityCLIContainerSpec
	}
	return expandedAntigravityRoots(configured, spec)
}

func antigravityChangedRoot(root string, req parser.ChangedPathRequest, spec sourceset.InstanceContainerSpec, matches func(string, string) bool) (string, bool) {
	if child, ok := spec.InstanceRootForPath(root, req.Path); ok {
		return child, req.WatchRoot == "" || parser.SamePath(root, req.WatchRoot) || matches(child, req.WatchRoot)
	}
	return root, req.WatchRoot == "" || matches(root, req.WatchRoot)
}

func expandedAntigravityRoots(configured []string, spec sourceset.InstanceContainerSpec) ([]string, error) {
	var roots []string
	var expandErr error
	seen := make(map[string]struct{}, len(configured))
	for _, root := range configured {
		expanded, _, err := spec.ExpandRoot(root)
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

func (s antigravitySourceSet) expandedRoots() ([]string, error) {
	return expandedAntigravityRoots(s.roots, antigravityContainerSpec)
}

func (s antigravitySourceSet) Discover(ctx context.Context) ([]parser.SourceRef, error) {
	var sources []parser.SourceRef
	seen := make(map[string]struct{})
	roots, incomplete := s.expandedRoots()
	for _, root := range roots {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		paths, err := s.discoverSessionPaths(root)
		if err != nil {
			incomplete = errors.Join(incomplete, err)
		}
		for _, path := range paths {
			source, ok := s.sourceRef(ctx, root, path, false)
			if ok {
				parser.AddJSONLSource(source, &sources, seen)
			}
		}
	}
	parser.SortJSONLSources(sources)
	if incomplete != nil {
		return sources, parser.IncompleteDiscoveryError(parser.AgentAntigravity, "discover antigravity roots", incomplete)
	}
	return sources, nil
}

func (s antigravitySourceSet) DiscoverEach(ctx context.Context, yield func(parser.SourceRef) error) error {
	roots, incomplete := s.expandedRoots()
	for _, root := range roots {
		if err := ctx.Err(); err != nil {
			return err
		}
		dir := filepath.Join(root, "conversations")
		err := parser.StreamDirectoryEntries(ctx, dir, func(entry os.DirEntry) error {
			name := entry.Name()
			if entry.IsDir() || !strings.HasSuffix(name, ".db") ||
				!parser.IsValidSessionID(strings.TrimSuffix(name, ".db")) {
				return nil
			}
			if source, ok := s.sourceRef(ctx, root, filepath.Join(dir, name), false); ok {
				if err := yield(source); err != nil {
					return parser.DiscoveryYieldError{Cause: err}
				}
			}
			return nil
		})
		if err != nil {
			if cause, ok := parser.DiscoveryYieldCause(err); ok {
				return cause
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			incomplete = errors.Join(incomplete, err)
		}
		err = parser.StreamDirectoryEntries(ctx, filepath.Join(root, "brain"), func(entry os.DirEntry) error {
			id := entry.Name()
			if !entry.IsDir() || !parser.IsValidSessionID(id) ||
				parser.IsRegularFile(filepath.Join(root, "conversations", id+".db")) {
				return nil
			}
			if source, ok := s.sourceRef(ctx, root, antigravityBrainTranscriptPath(root, id), false); ok {
				if err := yield(source); err != nil {
					return parser.DiscoveryYieldError{Cause: err}
				}
			}
			return nil
		})
		if err != nil {
			if cause, ok := parser.DiscoveryYieldCause(err); ok {
				return cause
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			incomplete = errors.Join(incomplete, err)
		}
	}
	if incomplete != nil {
		return parser.IncompleteDiscoveryError(parser.AgentAntigravity, "discover antigravity roots", incomplete)
	}
	return nil
}

// discoverSessionPaths returns one path per IDE session under root, sorted by
// path: every conversations/<uuid>.db, plus the brain transcript of every
// conversation that has no database of its own. It owns the on-disk discovery
// the package-level DiscoverAntigravitySessions free function used to provide.
func (s antigravitySourceSet) discoverSessionPaths(root string) ([]string, error) {
	paths, brainErr := antigravityBrainTranscriptSources(root)
	dir := filepath.Join(root, "conversations")
	entries, err := os.ReadDir(dir)
	if err != nil {
		slices.Sort(paths)
		if errors.Is(err, os.ErrNotExist) {
			err = nil
		}
		return paths, errors.Join(brainErr, err)
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if !strings.HasSuffix(name, ".db") {
			continue
		}
		id := strings.TrimSuffix(name, ".db")
		if !parser.IsValidSessionID(id) {
			continue
		}
		paths = append(paths, filepath.Join(dir, name))
	}
	slices.Sort(paths)
	return paths, brainErr
}

// findSourceFile locates the database or standalone brain transcript for a
// conversation under root. It owns the lookup the package-level
// FindAntigravitySourceFile free function used to provide.
func (s antigravitySourceSet) findSourceFile(root, id string) string {
	if root == "" || !parser.IsValidSessionID(id) {
		return ""
	}
	for _, p := range []string{
		filepath.Join(root, "conversations", id+".db"),
		antigravityBrainTranscriptPath(root, id),
	} {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return ""
}

func antigravityContainerWatchRoot(root string) parser.WatchRoot {
	return parser.WatchRoot{
		Path: root, Recursive: true, MaxDepth: 1,
		ExtraDirectories: []string{"*/annotations", "*/conversations", "*/brain/*", "*/brain/*/" + antigravityBrainGeneratedDir + "/" + antigravityBrainLogsDir},
		IncludeGlobs:     []string{"*.pbtxt", "*.db", "*.db-wal", "*.db-journal", "*.trajectory.json", "*.md", "*.md.metadata.json", antigravityBrainTranscriptName, parser.AntigravitySummariesDBName, parser.AntigravitySummariesDBName + "-wal"},
		DebounceKey:      string(parser.AgentAntigravity) + ":container:" + root,
	}
}

func (s antigravitySourceSet) WatchPlan(context.Context) (parser.WatchPlan, error) {
	roots := make([]parser.WatchRoot, 0, len(s.roots)*4)
	for _, root := range s.roots {
		if antigravityContainerSpec.IsContainer(root) {
			roots = append(roots, antigravityContainerWatchRoot(root))
			continue
		}
		roots = append(roots,
			parser.WatchRoot{
				Path:         filepath.Join(root, "annotations"),
				Recursive:    false,
				IncludeGlobs: []string{"*.pbtxt"},
				DebounceKey:  string(parser.AgentAntigravity) + ":annotations:" + root,
			},
			// brain/<id>/*.md and the plaintext transcript at
			// brain/<id>/.system_generated/logs/transcript.jsonl are parsed.
			// The other generated trees (.git, scratch, and the rest of
			// .system_generated) stay unwatched so they cannot exhaust the
			// recursive-watch budget.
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
				DebounceKey: string(parser.AgentAntigravity) + ":brain:" + root,
			},
			parser.WatchRoot{
				Path:         filepath.Join(root, "conversations"),
				Recursive:    false,
				IncludeGlobs: []string{"*.db", "*.db-wal", "*.db-journal", "*.trajectory.json"},
				DebounceKey:  string(parser.AgentAntigravity) + ":conversations:" + root,
			},
			parser.WatchRoot{
				Path:         root,
				Recursive:    false,
				IncludeGlobs: []string{parser.AntigravitySummariesDBName, parser.AntigravitySummariesDBName + "-wal"},
				DebounceKey:  string(parser.AgentAntigravity) + ":titles:" + root,
			},
		)
	}
	return parser.WatchPlan{Roots: roots}, nil
}

func (s antigravitySourceSet) SourcesForChangedPath(
	ctx context.Context,
	req parser.ChangedPathRequest,
) ([]parser.SourceRef, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	for _, configured := range s.roots {
		root, ok := antigravityChangedRoot(configured, req, antigravityContainerSpec, antigravityWatchRootMatches)
		if !ok {
			continue
		}
		source, ok := s.sourceForChangedPath(ctx, root, req.Path)
		if ok {
			return []parser.SourceRef{source}, nil
		}
	}
	return nil, nil
}

func (s antigravitySourceSet) FindSource(
	ctx context.Context,
	req parser.FindSourceRequest,
) (parser.SourceRef, bool, error) {
	if err := ctx.Err(); err != nil {
		return parser.SourceRef{}, false, err
	}
	roots, expandErr := s.expandedRoots()
	if expandErr != nil {
		expandErr = parser.IncompleteDiscoveryError(parser.AgentAntigravity, "expand container root", expandErr)
	}
	freshStoredSource := req.RequireFreshSource &&
		(req.StoredFilePath != "" || req.FingerprintKey != "")
	for _, path := range []string{req.StoredFilePath, req.FingerprintKey} {
		if path == "" {
			continue
		}
		for _, root := range roots {
			if source, ok := s.sourceRef(ctx, root, path, true); ok {
				src := source.Opaque.(antigravitySource)
				if req.RawSessionID != "" && src.ID != req.RawSessionID {
					continue
				}
				if req.RequireFreshSource && !parser.IsRegularFile(src.Path) {
					continue
				}
				return source, true, nil
			}
		}
	}
	if freshStoredSource {
		return parser.SourceRef{}, false, expandErr
	}
	if req.RawSessionID == "" {
		return parser.SourceRef{}, false, expandErr
	}
	for _, root := range roots {
		path := s.findSourceFile(root, req.RawSessionID)
		if path == "" {
			continue
		}
		if source, ok := s.sourceRef(ctx, root, path, false); ok {
			return source, true, nil
		}
	}
	return parser.SourceRef{}, false, expandErr
}

func (s antigravitySourceSet) Fingerprint(
	ctx context.Context,
	source parser.SourceRef,
) (parser.SourceFingerprint, error) {
	if err := ctx.Err(); err != nil {
		return parser.SourceFingerprint{}, err
	}
	src, ok := s.sourceFromRef(source)
	if !ok {
		return parser.SourceFingerprint{}, errors.New("antigravity source path unavailable")
	}
	key := parser.FirstNonEmptyJSONLString(source.FingerprintKey, source.Key, src.Path)
	info, err := AntigravityFileInfo(src.Path)
	if err != nil {
		if os.IsNotExist(err) {
			return parser.SourceFingerprint{Key: key}, nil
		}
		return parser.SourceFingerprint{}, err
	}
	hash, err := antigravityCompositeHash(src.Path, antigravityIDECompanionPaths(src.Path)...)
	if err != nil {
		return parser.SourceFingerprint{}, err
	}
	hash = antigravityHashWithSummary(hash, loadAntigravitySummaries(ctx, src.Root).fingerprintDigest(src.ID))
	return parser.SourceFingerprint{
		Key:     key,
		Size:    info.Size(),
		MTimeNS: info.ModTime().UnixNano(),
		Hash:    hash,
	}, nil
}

func (s antigravitySourceSet) sourceFromRef(source parser.SourceRef) (antigravitySource, bool) {
	switch src := source.Opaque.(type) {
	case antigravitySource:
		return src, src.Path != ""
	case *antigravitySource:
		if src != nil && src.Path != "" {
			return *src, true
		}
	}
	roots, _ := s.expandedRoots()
	for _, candidate := range []string{source.DisplayPath, source.FingerprintKey, source.Key} {
		for _, root := range roots {
			if src, ok := s.resolveSource(root, candidate, true); ok {
				return src, true
			}
		}
	}
	return antigravitySource{}, false
}

func (s antigravitySourceSet) sourceForChangedPath(
	ctx context.Context, root, path string,
) (parser.SourceRef, bool) {
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	if dbPath, _, ok := antigravityConversationDBForPath(root, path); ok {
		return s.sourceRef(ctx, root, dbPath, true)
	}
	if transcriptRoot, _, ok := antigravityBrainTranscriptConversation(path); ok &&
		parser.SamePath(transcriptRoot, root) {
		return s.sourceRef(ctx, root, path, true)
	}
	for _, sidecarID := range []func(string, string) (string, bool){
		antigravityIDETrajectoryID, antigravityAnnotationID, antigravityBrainID,
	} {
		if id, ok := sidecarID(root, path); ok {
			dbPath := filepath.Join(root, "conversations", id+".db")
			if !parser.IsRegularFile(dbPath) {
				return parser.SourceRef{}, false
			}
			return s.newSourceRef(ctx, antigravitySource{Root: root, Path: dbPath, ID: id}), true
		}
	}
	return parser.SourceRef{}, false
}

func (s antigravitySourceSet) sourceRef(
	ctx context.Context,
	root, path string,
	allowMissing bool,
) (parser.SourceRef, bool) {
	src, ok := s.resolveSource(root, path, allowMissing)
	if !ok {
		return parser.SourceRef{}, false
	}
	return s.newSourceRef(ctx, src), true
}

// resolveSource finds the conversation a session path belongs to and the
// file that currently holds it.
func (s antigravitySourceSet) resolveSource(
	root, path string,
	allowMissing bool,
) (antigravitySource, bool) {
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	if transcriptRoot, id, ok := antigravityBrainTranscriptConversation(path); ok &&
		parser.SamePath(transcriptRoot, root) {
		// A conversation that also has a database is that database's session;
		// the transcript joins it as a companion instead of standing alone.
		dbPath := filepath.Join(root, "conversations", id+".db")
		if parser.IsRegularFile(dbPath) {
			return antigravitySource{Root: root, Path: dbPath, ID: id}, true
		}
		if !allowMissing && !parser.IsRegularFile(path) {
			return antigravitySource{}, false
		}
		return antigravitySource{Root: root, Path: path, ID: id}, true
	}
	dbPath, id, ok := antigravityConversationDBForPath(root, path)
	if !ok || dbPath != path {
		return antigravitySource{}, false
	}
	// A removed database hands the same conversation back to its transcript.
	if _, err := os.Stat(dbPath); os.IsNotExist(err) {
		transcript := antigravityBrainTranscriptPath(root, id)
		if parser.IsRegularFile(transcript) {
			return antigravitySource{Root: root, Path: transcript, ID: id}, true
		}
	}
	if !allowMissing && !parser.IsRegularFile(path) {
		return antigravitySource{}, false
	}
	return antigravitySource{Root: root, Path: path, ID: id}, true
}

func (s antigravitySourceSet) isRemoteRoot(root string) bool {
	return s.remote || antigravityRemoteRoot(s.remoteRoots, root)
}

// newSourceRef builds the source for one conversation. Its working directory
// comes from the workspace the summary store records. Remote roots keep that
// recorded working directory while Parse skips local filesystem project
// discovery for them.
func (s antigravitySourceSet) newSourceRef(ctx context.Context, src antigravitySource) parser.SourceRef {
	summaries := loadAntigravitySummaries(ctx, src.Root)
	resolution := summaries.cwdResolution(src.ID)
	project := resolution.Path
	return parser.SourceRef{
		Provider:       parser.AgentAntigravity,
		Key:            src.Path,
		DisplayPath:    src.Path,
		FingerprintKey: src.Path,
		ProjectHint:    project,
		CwdResolution:  resolution,
		Opaque:         src,
	}
}

func antigravityConversationDBForPath(root, path string) (string, string, bool) {
	rel, ok := parser.RelUnder(filepath.Clean(root), filepath.Clean(path))
	if !ok {
		return "", "", false
	}
	parts := strings.Split(rel, string(filepath.Separator))
	if len(parts) != 2 || parts[0] != "conversations" {
		return "", "", false
	}
	return antigravityConversationDBForName(root, parts[1])
}

func antigravityConversationDBForName(root, name string) (string, string, bool) {
	// Recovery can remove the journal without rewriting the database.
	// Ignore -shm because the parser's own reads rewrite that index.
	ext := filepath.Ext(name)
	if ext != ".db" && ext != ".db-wal" && ext != ".db-journal" {
		return "", "", false
	}
	id := strings.TrimSuffix(name, ext)
	if !parser.IsValidSessionID(id) {
		return "", "", false
	}
	return filepath.Join(root, "conversations", id+".db"), id, true
}

// antigravityIDETrajectoryID reports whether path is a
// conversations/<id>.trajectory.json agy-reader sidecar under root and,
// if so, returns the session id so a sidecar write routes back to its
// .db source for re-sync.
func antigravityIDETrajectoryID(root, path string) (string, bool) {
	rel, ok := parser.RelUnder(filepath.Clean(root), filepath.Clean(path))
	if !ok {
		return "", false
	}
	parts := strings.Split(rel, string(filepath.Separator))
	if len(parts) != 2 || parts[0] != "conversations" ||
		!strings.HasSuffix(parts[1], ".trajectory.json") {
		return "", false
	}
	id := strings.TrimSuffix(parts[1], ".trajectory.json")
	return id, parser.IsValidSessionID(id)
}

func antigravityAnnotationID(root, path string) (string, bool) {
	rel, ok := parser.RelUnder(filepath.Clean(root), filepath.Clean(path))
	if !ok {
		return "", false
	}
	parts := strings.Split(rel, string(filepath.Separator))
	if len(parts) != 2 || parts[0] != "annotations" ||
		!strings.HasSuffix(parts[1], ".pbtxt") {
		return "", false
	}
	id := strings.TrimSuffix(parts[1], ".pbtxt")
	return id, parser.IsValidSessionID(id)
}

func antigravityBrainID(root, path string) (string, bool) {
	rel, ok := parser.RelUnder(filepath.Clean(root), filepath.Clean(path))
	if !ok {
		return "", false
	}
	parts := strings.Split(rel, string(filepath.Separator))
	if len(parts) != 3 || parts[0] != "brain" {
		return "", false
	}
	return parts[1], parser.IsValidSessionID(parts[1])
}

func antigravityWatchRootMatches(root, watchRoot string) bool {
	watchRoot = filepath.Clean(watchRoot)
	for _, subdir := range []string{"annotations", "brain", "conversations"} {
		if parser.SamePath(watchRoot, filepath.Join(root, subdir)) {
			return true
		}
	}
	return parser.SamePath(watchRoot, filepath.Clean(root))
}

func antigravityProviderCapabilities() parser.Capabilities {
	source := sourceset.JSONLFileProviderSourceCapabilities()
	source.StreamingDiscovery = parser.CapabilitySupported
	source.ForceReplaceOnParse = parser.CapabilitySupported
	source.ChangedPathRelevance = parser.CapabilitySupported
	return parser.Capabilities{
		Source: source,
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
		Sync: parser.ProviderSyncSemantics{
			PartialDiscovery:                    true,
			FingerprintHashInCacheKey:           true,
			FingerprintHashRequiredForFreshness: true,
		},
	}
}

// AntigravitySessionEntry reports whether a home entry holds session data.
func AntigravitySessionEntry(agent parser.AgentType, name string, dir bool) bool {
	spec := antigravityContainerSpec
	if agent == parser.AgentAntigravityCLI {
		spec = antigravityCLIContainerSpec
	}
	if !slices.Contains(spec.SessionRootEntries, name) {
		return false
	}
	switch name {
	case parser.AntigravitySummariesDBName, parser.AntigravitySummariesDBName + "-wal", parser.AntigravitySummariesDBName + "-shm", "history.jsonl":
		return !dir
	default:
		return dir
	}
}
