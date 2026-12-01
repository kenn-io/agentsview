package parser

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

type dbBackedSessionMeta struct {
	SessionID   string
	VirtualPath string
	FileMtime   int64
}

type dbBackedProviderSpec struct {
	agent           AgentType
	dbName          string
	findDB          func(string) string
	streamMeta      func(context.Context, string, func(dbBackedSessionMeta) error) error
	metaForID       func(context.Context, string, string) (dbBackedSessionMeta, bool, error)
	fingerprintHash func(context.Context, string, string) (string, bool, error)
	parse           func(context.Context, string, string, string) ([]ParseResult, error)
	normalizeRaw    func(string) string
	// storeSupported reports whether an existing store is one this
	// provider reads. A false result skips the root before any
	// tracking or membership query runs, so a foreign or future
	// schema cannot fail discovery for its siblings. Nil means every
	// regular store file is readable.
	storeSupported func(context.Context, string) (bool, error)
	// noRawCapture keeps the provider out of raw capture. It is set by
	// a store whose parse inputs include sibling metadata files that
	// SQLite capture cannot carry.
	noRawCapture bool
	caps         Capabilities
}

// capabilities returns the provider's declared capabilities, adding
// the shared SQLite raw-capture contract only for stores whose whole
// parse input is the database file.
func (spec dbBackedProviderSpec) capabilities() Capabilities {
	if spec.noRawCapture {
		return spec.caps
	}
	return withDBBackedRawCapture(spec.caps)
}

type dbBackedProviderFactory struct {
	def  AgentDef
	spec func(bool) dbBackedProviderSpec
	// normalizeRoots expands configured roots into the directories that hold
	// a store. It also reports, for each expanded directory whose configured
	// spelling names the store file itself, the configured location that
	// produced it, so a machine label on that location keeps matching its
	// sessions after the root collapses onto its parent directory.
	normalizeRoots func([]string) ([]string, map[string]string)
	tracker        *sqliteChangeTracker
}

func (f dbBackedProviderFactory) Definition() AgentDef {
	return cloneAgentDef(f.def)
}

func (f dbBackedProviderFactory) Capabilities() Capabilities {
	return f.spec(false).capabilities()
}

func (f dbBackedProviderFactory) NewProvider(cfg ProviderConfig) Provider {
	cfg = cfg.Clone()
	// Keep the roots as the operator spelled them. Expansion drops a
	// container once its last visible store disappears, but an archived
	// store beneath that container still proves its database vanished
	// rather than its threads.
	configuredRoots := cleanJSONLRoots(cfg.Roots)
	var origins map[string]string
	if f.normalizeRoots != nil {
		cfg.Roots, origins = f.normalizeRoots(cfg.Roots)
	}
	spec := f.spec(cfg.StableSourceSnapshots)
	sources := newDBBackedSourceSet(spec, cfg.Roots)
	sources.configuredRoots = configuredRoots
	sources.origins = origins
	sources.tracker = f.tracker
	sources.stableSnapshot = cfg.StableSourceSnapshots
	return &dbBackedProvider{
		Def:     cloneAgentDef(f.def),
		Caps:    spec.capabilities(),
		Config:  cfg,
		spec:    spec,
		sources: sources,
	}
}

type dbBackedProvider struct {
	ProviderBase
	spec    dbBackedProviderSpec
	sources dbBackedSourceSet
}

var _ StreamingRawCaptureSourceProvider = (*dbBackedProvider)(nil)

type dbBackedRawSource struct {
	Root   string
	DBPath string
}

func withDBBackedRawCapture(capabilities Capabilities) Capabilities {
	capabilities.RawCapture = RawCaptureCapabilities{
		Support:  CapabilitySupported,
		Shape:    RawCaptureShapeSQLite,
		Append:   RawCaptureAppendReplaceOnly,
		Snapshot: RawCaptureSnapshotOnlineBackup,
	}
	return capabilities
}

func (p *dbBackedProvider) DiscoverRawCaptureSourcesEach(
	ctx context.Context,
	yield func(SourceRef) error,
) (bool, error) {
	complete := true
	for _, root := range p.sources.roots {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if err := ReportRawCaptureDiscoveryProgress(ctx); err != nil {
			return false, err
		}
		dbPath := p.spec.findDB(root)
		if dbPath == "" {
			complete = complete && rawCaptureDBRootComplete(root, p.spec.dbName)
			continue
		}
		if !rawCaptureDBPathRegular(dbPath) {
			complete = false
			continue
		}
		if err := yield(p.newRawCaptureSource(root, dbPath)); err != nil {
			return false, err
		}
	}
	return complete, nil
}

func rawCaptureDBPathRegular(path string) bool {
	info, err := os.Lstat(path)
	if err != nil {
		return false
	}
	return info.Mode().IsRegular()
}

func rawCaptureDBRootComplete(root, dbName string) bool {
	info, err := os.Stat(root)
	if err != nil || !info.IsDir() {
		return false
	}
	dbInfo, err := os.Lstat(filepath.Join(root, dbName))
	if err == nil {
		return dbInfo.Mode().IsRegular()
	}
	if !errors.Is(err, os.ErrNotExist) {
		return false
	}
	return true
}

func (p *dbBackedProvider) RawCaptureSourcesForChangedPath(
	ctx context.Context,
	req ChangedPathRequest,
) ([]SourceRef, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	for _, root := range p.sources.roots {
		if req.WatchRoot != "" && !samePath(req.WatchRoot, root) {
			continue
		}
		dbPath, ok := p.sources.dbPathForEvent(root, req.Path)
		if !ok || !IsRegularFile(dbPath) {
			continue
		}
		return []SourceRef{p.newRawCaptureSource(root, dbPath)}, nil
	}
	return nil, nil
}

func (p *dbBackedProvider) PlanRawCapture(
	ctx context.Context,
	source SourceRef,
) (RawCapturePlan, error) {
	if err := ctx.Err(); err != nil {
		return RawCapturePlan{}, err
	}
	raw, ok := source.Opaque.(dbBackedRawSource)
	if !ok || raw.Root == "" || raw.DBPath == "" {
		return RawCapturePlan{}, invalidRawCapturePlan("database source path unavailable")
	}
	if source.Provider != p.spec.agent || source.Key != p.spec.dbName ||
		!samePath(raw.DBPath, filepath.Join(raw.Root, p.spec.dbName)) ||
		!IsRegularFile(raw.DBPath) {
		return RawCapturePlan{}, invalidRawCapturePlan("database source does not match provider root")
	}
	return RawCapturePlan{
		ConfiguredRoot: raw.Root,
		CaptureRoot:    raw.Root,
		SourceKey:      source.Key,
		Entries: []RawCaptureEntry{{
			Path:      p.spec.dbName,
			LocalPath: raw.DBPath,
		}},
	}, nil
}

func (p *dbBackedProvider) newRawCaptureSource(root, dbPath string) SourceRef {
	return SourceRef{
		Provider:       p.spec.agent,
		Key:            p.spec.dbName,
		DisplayPath:    dbPath,
		FingerprintKey: dbPath,
		Opaque: dbBackedRawSource{
			Root: root, DBPath: dbPath,
		},
	}
}

// RawSnapshotSessions enumerates every logical session inside one physical
// database snapshot, preserving the session-scoped virtual sources the
// provider's ordinary Fingerprint and Parse contract consumes.
func (p *dbBackedProvider) RawSnapshotSessions(
	ctx context.Context,
	source SourceRef,
) ([]SourceRef, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	raw, ok := source.Opaque.(dbBackedRawSource)
	if !ok || raw.Root == "" || raw.DBPath == "" {
		return nil, invalidRawCapturePlan("database source path unavailable")
	}
	if source.Provider != p.spec.agent || source.Key != p.spec.dbName ||
		!samePath(raw.DBPath, filepath.Join(raw.Root, p.spec.dbName)) ||
		!IsRegularFile(raw.DBPath) {
		return nil, invalidRawCapturePlan("database source does not match provider root")
	}
	var sessions []SourceRef
	seen := make(map[string]struct{})
	err := p.spec.streamMeta(ctx, raw.DBPath, func(meta dbBackedSessionMeta) error {
		ref := p.sources.newSourceRef(raw.Root, raw.DBPath, meta.SessionID, meta.VirtualPath)
		ref.DiscoveryMTimeNS = meta.FileMtime
		addJSONLSource(ref, &sessions, seen)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return sessions, nil
}

func (p *dbBackedProvider) Discover(ctx context.Context) ([]SourceRef, error) {
	return p.sources.Discover(ctx)
}

// ResolveReconciliationScopes maps a request that names a store file or one
// of its virtual members to the directory that holds it, so a scheduled scope
// enumerates the store's threads instead of traversing one file and finding no
// members.
func (p *dbBackedProvider) ResolveReconciliationScopes(
	_ context.Context, req ReconciliationScopeRequest,
) (ReconciliationScopePlan, error) {
	requested := make([]string, 0, len(req.Roots))
	for _, root := range req.Roots {
		root = filepath.Clean(root)
		if dbPath, _, virtual := ParseVirtualSourcePath(root); virtual {
			root = filepath.Dir(dbPath)
		} else if filepath.Base(root) == p.spec.dbName {
			root = filepath.Dir(root)
		}
		requested = append(requested, root)
	}
	if err := ValidateReconciliationScopeRoots(
		p.Def.Type, p.Config.Roots, requested,
	); err != nil {
		return ReconciliationScopePlan{}, err
	}
	plan := containerAwareReconciliationScopePlan(
		p.Config.Roots, requested, nil,
	)
	// Config.Roots is expanded onto the directories that hold the stores, so a
	// scope traverses the directory even when the operator configured the store
	// file itself. The engine rebuilds the discovery provider from the scope's
	// traversal roots, and discovery stamps SourceRef.ConfiguredRoot from that
	// configuration, so handing back the directory would drop the configured
	// spelling that carries the operator's machine label. Restore it here.
	for i := range plan.Scopes {
		for j, root := range plan.Scopes[i].TraversalRoots {
			if origin := p.sources.configuredRoot(root); origin != "" {
				plan.Scopes[i].TraversalRoots[j] = origin
			}
		}
	}
	return plan, nil
}

func (p *dbBackedProvider) DiscoverEach(
	ctx context.Context, yield func(SourceRef) error,
) error {
	return p.sources.DiscoverEach(ctx, yield)
}

func (p *dbBackedProvider) WatchPlan(ctx context.Context) (WatchPlan, error) {
	return p.sources.WatchPlan(ctx)
}

func (p *dbBackedProvider) SourcesForChangedPath(
	ctx context.Context,
	req ChangedPathRequest,
) ([]SourceRef, error) {
	return p.sources.SourcesForChangedPath(ctx, req)
}

func (p *dbBackedProvider) StoredSourceHintScopes(
	req ChangedPathRequest,
) []StoredSourceHintScope {
	return p.sources.StoredSourceHintScopes(req)
}

func (p *dbBackedProvider) FindSource(
	ctx context.Context,
	req FindSourceRequest,
) (SourceRef, bool, error) {
	req = ProviderFindRequestWithRawSessionID(p.Def, req)
	if p.spec.normalizeRaw != nil {
		req.RawSessionID = p.spec.normalizeRaw(req.RawSessionID)
	}
	return p.sources.FindSource(ctx, req)
}

func (p *dbBackedProvider) Fingerprint(
	ctx context.Context,
	source SourceRef,
) (SourceFingerprint, error) {
	return p.sources.Fingerprint(ctx, source)
}

func (p *dbBackedProvider) PersistentArchiveSource(
	path string, fullSessionID string,
) (string, bool) {
	rawSessionID := ProviderRawSessionIDFromFull(p.Def, fullSessionID)
	if p.spec.normalizeRaw != nil {
		rawSessionID = p.spec.normalizeRaw(rawSessionID)
	}
	dbPath, sessionID, ok := ParseVirtualSourcePath(path)
	if !ok || rawSessionID == "" {
		return "", false
	}
	if p.spec.caps.Source.SharedSessionIDs == CapabilitySupported {
		// Stores can hold independent threads with the same id; the
		// archived alternate carries a path-derived suffix that names the
		// same thread in a different store.
		sessionID = BaseSessionID(sessionID)
		rawSessionID = BaseSessionID(rawSessionID)
	}
	if sessionID != rawSessionID || filepath.Base(dbPath) != p.spec.dbName {
		return "", false
	}
	if !p.sources.archivePathRecognized(dbPath) {
		return "", false
	}
	return dbPath, true
}

// archivePathRecognized reports whether dbPath is a store this provider reads:
// one the expanded roots produced, or one beneath the roots as the operator
// configured them. Expansion drops a container once its last visible store
// disappears, so the configured spelling is what keeps a vanished sibling's
// archived threads resolvable while another store still exists.
func (s dbBackedSourceSet) archivePathRecognized(dbPath string) bool {
	for _, roots := range [][]string{s.roots, s.configuredRoots} {
		for _, root := range roots {
			root = filepath.Clean(root)
			// A root can be the store's own directory, the projects container
			// above it, the store file itself, or a separate project
			// directory. Recognizing any store below the root keeps its
			// archived threads resolvable after the app removes the project
			// directory itself.
			_, below := relUnder(root, dbPath)
			if samePath(dbPath, root) ||
				samePath(dbPath, filepath.Join(root, s.spec.dbName)) || below {
				return true
			}
		}
	}
	return false
}

func (p *dbBackedProvider) Parse(
	ctx context.Context,
	req ParseRequest,
) (ParseOutcome, error) {
	if err := ctx.Err(); err != nil {
		return ParseOutcome{}, err
	}
	src, ok := p.sources.sourceFromRef(req.Source)
	if !ok {
		return ParseOutcome{}, fmt.Errorf("%s source path unavailable", p.spec.agent)
	}
	if _, err := os.Stat(src.DBPath); err != nil {
		if os.IsNotExist(err) {
			// The entire backing DB file is gone. The SQLite store is a
			// persistent archive: sessions must be preserved even when their
			// source file no longer exists on disk. Skip without ForceReplace
			// so the engine keeps the stored sessions instead of deleting them.
			// A present DB is normally authoritative for missing members below;
			// ExplicitDeletionOnly providers preserve those members as well.
			return ParseOutcome{
				ResultSetComplete: true,
				SkipReason:        SkipNoSession,
			}, nil
		}
		return ParseOutcome{}, fmt.Errorf("stat %s: %w", src.DBPath, err)
	}
	machine := firstNonEmptyJSONLString(req.Machine, p.Config.Machine)
	if p.Config.StableSourceSnapshots {
		// A stable-snapshot config parses a materialized copy of another
		// host's tree (hosted raw derivation or bounded capture), so working
		// directories recorded inside the store are foreign metadata. Keep
		// project attribution lexical so cwd helpers that never consult the
		// context still cannot walk the local filesystem from an untrusted
		// path.
		ctx = WithoutFilesystemProjectDiscovery(ctx)
	}
	results, err := p.spec.parse(ctx, src.DBPath, src.SessionID, machine)
	if errors.Is(err, sql.ErrNoRows) {
		return p.missingMemberOutcome(), nil
	}
	if err != nil {
		return ParseOutcome{}, err
	}
	if len(results) == 0 {
		return p.missingMemberOutcome(), nil
	}
	out := make([]ParseResultOutcome, 0, len(results))
	for _, result := range results {
		if req.Fingerprint.Hash != "" {
			result.Session.File.Hash = req.Fingerprint.Hash
		}
		out = append(out, ParseResultOutcome{
			Result:      result,
			DataVersion: DataVersionCurrent,
		})
	}
	return ParseOutcome{
		Results:           out,
		ResultSetComplete: true,
		ForceReplace:      true,
	}, nil
}

func (p *dbBackedProvider) missingMemberOutcome() ParseOutcome {
	return ParseOutcome{
		ResultSetComplete: true,
		ForceReplace: p.Caps.Source.ExplicitDeletionOnly !=
			CapabilitySupported,
		SkipReason: SkipNoSession,
	}
}

type dbBackedSource struct {
	Root      string
	DBPath    string
	SessionID string
}

type dbBackedSourceSet struct {
	spec  dbBackedProviderSpec
	roots []string
	// configuredRoots keeps the roots as the operator spelled them, before
	// expansion replaced a container with the project directories that held
	// a store. An archived store beneath a container stays resolvable even
	// after expansion stops listing it.
	configuredRoots []string
	// origins maps an expanded root to the configured location it collapsed
	// from. Only roots whose configured spelling named a store file carry
	// one; a root that did not move keeps no configured root.
	origins map[string]string
	// A tracker opts into insert-only watcher work. Edits and deletions still
	// rely on reconciliation; providers without one keep full event listings.
	tracker        *sqliteChangeTracker
	stableSnapshot bool
	gaps           *discoveryGapLog
}

// discoveryGapLog records the stores one discovery pass could not read. The
// log is shared by copies of the source set, which use value receivers.
type discoveryGapLog struct {
	mu     sync.Mutex
	byPath map[string]DiscoveryScope
}

func (log *discoveryGapLog) add(root, path string) {
	if log == nil {
		return
	}
	log.mu.Lock()
	defer log.mu.Unlock()
	if log.byPath == nil {
		log.byPath = make(map[string]DiscoveryScope)
	}
	log.byPath[path] = DiscoveryScope{Root: root, Path: path}
}

func (log *discoveryGapLog) reset() {
	if log == nil {
		return
	}
	log.mu.Lock()
	defer log.mu.Unlock()
	log.byPath = nil
}

func (log *discoveryGapLog) list() []DiscoveryScope {
	if log == nil {
		return nil
	}
	log.mu.Lock()
	defer log.mu.Unlock()
	out := make([]DiscoveryScope, 0, len(log.byPath))
	for _, gap := range log.byPath {
		out = append(out, gap)
	}
	return out
}

func newDBBackedSourceSet(
	spec dbBackedProviderSpec,
	roots []string,
) dbBackedSourceSet {
	return dbBackedSourceSet{
		spec:  spec,
		roots: cleanJSONLRoots(roots),
		gaps:  &discoveryGapLog{},
	}
}

func (s dbBackedSourceSet) Discover(ctx context.Context) ([]SourceRef, error) {
	return collectDiscoveredSources(ctx, s.DiscoverEach)
}

func (s dbBackedSourceSet) DiscoverEach(
	ctx context.Context, yield func(SourceRef) error,
) error {
	s.gaps.reset()
	// Capture every root before enumeration, and publish only after the whole
	// pass succeeds. Rows written during discovery remain visible to watchers.
	var watermarks []sqliteDiscoveryWatermark
	if s.tracker != nil {
		for _, root := range s.roots {
			if dbPath := s.spec.findDB(root); dbPath != "" {
				supported, err := s.storeSupported(ctx, dbPath)
				if err != nil {
					return err
				}
				if !supported {
					continue
				}
				state, err := s.tracker.read(ctx, dbPath, s.stableSnapshot)
				if err != nil {
					return err
				}
				watermarks = append(watermarks, sqliteDiscoveryWatermark{dbPath: dbPath, state: state})
			}
		}
	}
	for _, root := range s.roots {
		if err := ctx.Err(); err != nil {
			return err
		}
		dbPath := s.spec.findDB(root)
		if dbPath == "" {
			continue
		}
		supported, err := s.storeSupported(ctx, dbPath)
		if err != nil {
			return err
		}
		if !supported {
			// The store is present but not this provider's shape. It
			// contributes no members and no watermark: an unreadable
			// schema must never read as an empty, authoritative store
			// and retire the sessions archived from it.
			s.gaps.add(root, dbPath)
			continue
		}
		err = s.spec.streamMeta(ctx, dbPath, func(meta dbBackedSessionMeta) error {
			ref := s.newSourceRef(root, dbPath, meta.SessionID, meta.VirtualPath)
			// Carry the per-session mtime captured here so parse-diff's --limit
			// sampler can order these virtual "<db>#<sessionID>" sources by each
			// session's real mtime rather than stat'ing a path that has no
			// on-disk existence. Ordering metadata only: skip-cache and
			// data-version freshness still resolve through Fingerprint.
			ref.DiscoveryMTimeNS = meta.FileMtime
			return yield(ref)
		})
		if err != nil {
			return err
		}
	}
	if s.tracker != nil {
		s.tracker.storeDiscoveryWatermarks(watermarks)
	}
	return nil
}

// storeSupported applies the provider's optional schema gate. A
// provider without one accepts every store, which is the behavior
// every db-backed agent except Freebuff Desktop relies on.
func (s dbBackedSourceSet) storeSupported(ctx context.Context, dbPath string) (bool, error) {
	if s.spec.storeSupported == nil {
		return true, nil
	}
	return s.spec.storeSupported(ctx, dbPath)
}

func (s dbBackedSourceSet) discoveryGaps() []DiscoveryScope {
	return s.gaps.list()
}

// DiscoveryGaps exposes the stores this pass skipped as unreadable so the
// caller can withhold deletion authority for their archived threads.
func (p *dbBackedProvider) DiscoveryGaps() []DiscoveryScope {
	return p.sources.discoveryGaps()
}

func (s dbBackedSourceSet) WatchPlan(context.Context) (WatchPlan, error) {
	roots := make([]WatchRoot, 0, len(s.roots))
	for _, root := range s.roots {
		roots = append(roots, WatchRoot{
			Path:         root,
			Recursive:    false,
			IncludeGlobs: []string{s.spec.dbName, s.spec.dbName + "-*"},
			DebounceKey:  string(s.spec.agent) + ":db:" + root,
		})
	}
	return WatchPlan{Roots: roots}, nil
}

func (s dbBackedSourceSet) SourcesForChangedPath(
	ctx context.Context,
	req ChangedPathRequest,
) ([]SourceRef, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	for _, root := range s.roots {
		if req.WatchRoot != "" && !samePath(req.WatchRoot, root) {
			continue
		}
		if ref, ok := s.sourceRef(root, req.Path, true); ok {
			return []SourceRef{ref}, nil
		}
		dbPath, ok := s.dbPathForEvent(root, req.Path)
		if !ok {
			continue
		}
		var snapshot sqliteTrackedDatabase
		storedPaths := req.StoredSourcePaths
		if s.tracker != nil {
			supported, err := s.storeSupported(ctx, dbPath)
			if err != nil {
				return nil, err
			}
			if !supported {
				return nil, nil
			}
			if !IsRegularFile(dbPath) {
				// A vanished database cannot prove that its archived members
				// were deleted. Keep them without enumerating stored hints.
				return nil, nil
			}
			ids, cold, state, err := s.tracker.changedSessionIDs(ctx, dbPath, s.stableSnapshot)
			if err != nil {
				return nil, err
			}
			if !cold {
				sources := make([]SourceRef, 0, len(ids))
				for _, id := range ids {
					meta, found, err := s.spec.metaForID(ctx, dbPath, id)
					if err != nil {
						return nil, err
					}
					if found {
						sources = append(sources, s.newSourceRef(root, dbPath, meta.SessionID, meta.VirtualPath))
					}
				}
				sortJSONLSources(sources)
				return sources, nil
			}
			snapshot = state
			storedPaths = nil
		}
		var sources []SourceRef
		seen := make(map[string]struct{})
		err := s.spec.streamMeta(ctx, dbPath, func(meta dbBackedSessionMeta) error {
			addJSONLSource(
				s.newSourceRef(root, dbPath, meta.SessionID, meta.VirtualPath),
				&sources,
				seen,
			)
			return nil
		})
		if err != nil {
			return nil, err
		}
		for _, path := range storedPaths {
			ref, ok := s.sourceRef(root, path, true)
			if !ok {
				continue
			}
			src := ref.Opaque.(dbBackedSource)
			if !samePath(src.DBPath, dbPath) {
				continue
			}
			addJSONLSource(ref, &sources, seen)
		}
		sortJSONLSources(sources)
		if s.tracker != nil {
			s.tracker.commit(dbPath, snapshot)
		}
		return sources, nil
	}
	return nil, nil
}

func (s dbBackedSourceSet) StoredSourceHintScopes(
	req ChangedPathRequest,
) []StoredSourceHintScope {
	for _, root := range s.roots {
		if req.WatchRoot != "" && !samePath(req.WatchRoot, root) {
			continue
		}
		if ref, ok := s.sourceRef(root, req.Path, true); ok {
			return []StoredSourceHintScope{{Path: ref.DisplayPath}}
		}
		if dbPath, ok := s.dbPathForEvent(root, req.Path); ok {
			return []StoredSourceHintScope{{
				Path: dbPath, IncludeVirtualMembers: true,
			}}
		}
	}
	return nil
}

func (s dbBackedSourceSet) FindSource(
	ctx context.Context,
	req FindSourceRequest,
) (SourceRef, bool, error) {
	if err := ctx.Err(); err != nil {
		return SourceRef{}, false, err
	}
	alternate := false
	if s.spec.caps.Source.SharedSessionIDs == CapabilitySupported {
		base := BaseSessionID(req.RawSessionID)
		alternate = base != req.RawSessionID
		req.RawSessionID = base
	}
	for _, path := range []string{req.StoredFilePath, req.FingerprintKey} {
		if path == "" {
			continue
		}
		for _, root := range s.roots {
			if source, ok := s.sourceRef(root, path, true); ok {
				src := source.Opaque.(dbBackedSource)
				if req.RawSessionID != "" && src.SessionID != req.RawSessionID {
					continue
				}
				if req.RequireFreshSource {
					fresh, err := s.sourceExists(ctx, src)
					if err != nil {
						return SourceRef{}, false, err
					}
					if !fresh {
						continue
					}
				}
				return source, true, nil
			}
		}
	}
	if alternate || req.RawSessionID == "" {
		return SourceRef{}, false, nil
	}
	for _, root := range s.roots {
		dbPath := s.spec.findDB(root)
		if dbPath == "" {
			continue
		}
		meta, found, err := s.spec.metaForID(ctx, dbPath, req.RawSessionID)
		if err != nil {
			return SourceRef{}, false, err
		}
		if found {
			return s.newSourceRef(root, dbPath, meta.SessionID, meta.VirtualPath), true, nil
		}
	}
	return SourceRef{}, false, nil
}

func (s dbBackedSourceSet) sourceExists(ctx context.Context, src dbBackedSource) (bool, error) {
	if !IsRegularFile(src.DBPath) {
		return false, nil
	}
	_, found, err := s.spec.metaForID(ctx, src.DBPath, src.SessionID)
	if err != nil {
		return false, err
	}
	return found, nil
}

func (s dbBackedSourceSet) Fingerprint(
	ctx context.Context,
	source SourceRef,
) (SourceFingerprint, error) {
	if err := ctx.Err(); err != nil {
		return SourceFingerprint{}, err
	}
	src, ok := s.sourceFromRef(source)
	if !ok {
		return SourceFingerprint{}, fmt.Errorf("%s source path unavailable", s.spec.agent)
	}
	key := firstNonEmptyJSONLString(source.FingerprintKey, source.Key, src.virtualPath())
	if _, err := os.Stat(src.DBPath); err != nil {
		if os.IsNotExist(err) {
			return SourceFingerprint{Key: key}, nil
		}
		return SourceFingerprint{}, fmt.Errorf("stat %s: %w", src.DBPath, err)
	}
	meta, found, err := s.spec.metaForID(ctx, src.DBPath, src.SessionID)
	if err != nil {
		return SourceFingerprint{}, err
	}
	fingerprint := SourceFingerprint{Key: key}
	if found {
		fingerprint.MTimeNS = meta.FileMtime
	}
	if s.spec.fingerprintHash != nil && IsRegularFile(src.DBPath) {
		hash, found, err := s.spec.fingerprintHash(ctx, src.DBPath, src.SessionID)
		if err != nil {
			return SourceFingerprint{}, err
		}
		if found {
			fingerprint.Hash = hash
		}
	}
	return fingerprint, nil
}

func (s dbBackedSourceSet) sourceFromRef(source SourceRef) (dbBackedSource, bool) {
	switch src := source.Opaque.(type) {
	case dbBackedSource:
		return src, src.DBPath != "" && src.SessionID != ""
	case *dbBackedSource:
		if src != nil && src.DBPath != "" && src.SessionID != "" {
			return *src, true
		}
	}
	for _, candidate := range []string{source.DisplayPath, source.FingerprintKey, source.Key} {
		for _, root := range s.roots {
			if ref, ok := s.sourceRef(root, candidate, true); ok {
				src := ref.Opaque.(dbBackedSource)
				return src, true
			}
		}
	}
	return dbBackedSource{}, false
}

func (s dbBackedSourceSet) sourceRef(
	root, path string,
	allowMissing bool,
) (SourceRef, bool) {
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	dbPath, sessionID, ok := parseDBBackedVirtualPath(path)
	if !ok {
		return SourceRef{}, false
	}
	if filepath.Base(dbPath) != s.spec.dbName {
		return SourceRef{}, false
	}
	if !samePath(dbPath, filepath.Join(root, s.spec.dbName)) {
		return SourceRef{}, false
	}
	if !allowMissing && !IsRegularFile(dbPath) {
		return SourceRef{}, false
	}
	return s.newSourceRef(root, dbPath, sessionID, path), true
}

func (s dbBackedSourceSet) dbPathForEvent(root, path string) (string, bool) {
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	rel, ok := relUnder(root, path)
	if !ok {
		return "", false
	}
	if strings.Contains(rel, string(filepath.Separator)) {
		return "", false
	}
	// A bare "-shm" event never resolves to the container. Every write to a
	// WAL-mode database lands in the main file or its -wal sibling; the -shm
	// index is also rewritten by readers, including this process's own scan,
	// so honoring it would make each scan schedule the next one. Omnigent and
	// Cursor IDE apply the same rule through classifySQLiteContainerPath.
	if rel == s.spec.dbName || rel == s.spec.dbName+"-wal" {
		dbPath := filepath.Join(root, s.spec.dbName)
		return dbPath, true
	}
	return "", false
}

// configuredRoot returns the configured location an expanded root collapsed
// from, or "" when the repository holds the store directly. A root that did
// not move keeps no configured root, so existing scope and preference rules
// see exactly what they saw before.
func (s dbBackedSourceSet) configuredRoot(root string) string {
	origin := s.origins[filepath.Clean(root)]
	if origin == "" || origin == filepath.Clean(root) {
		return ""
	}
	return origin
}

func (s dbBackedSourceSet) newSourceRef(
	root, dbPath, sessionID, virtualPath string,
) SourceRef {
	return SourceRef{
		Provider:       s.spec.agent,
		ConfiguredRoot: s.configuredRoot(root),
		Key:            virtualPath,
		DisplayPath:    virtualPath,
		FingerprintKey: virtualPath,
		Opaque: dbBackedSource{
			Root:      root,
			DBPath:    dbPath,
			SessionID: sessionID,
		},
	}
}

func (s dbBackedSource) virtualPath() string {
	return s.DBPath + "#" + s.SessionID
}

func parseDBBackedVirtualPath(path string) (string, string, bool) {
	return ParseVirtualSourcePath(path)
}

func newForgeProviderFactory(def AgentDef) ProviderFactory {
	return dbBackedProviderFactory{
		def:  cloneAgentDef(def),
		spec: forgeProviderSpec,
	}
}

func forgeProviderSpec(stableSnapshot bool) dbBackedProviderSpec {
	return dbBackedProviderSpec{
		agent:  AgentForge,
		dbName: ForgeDBFilename,
		findDB: forgeDBPath,
		streamMeta: func(
			ctx context.Context, dbPath string, yield func(dbBackedSessionMeta) error,
		) error {
			return ForEachForgeSessionMeta(ctx, dbPath, stableSnapshot, func(meta ForgeSessionMeta) error {
				return yield(dbBackedSessionMeta(meta))
			})
		},
		metaForID: func(
			ctx context.Context, dbPath, id string,
		) (dbBackedSessionMeta, bool, error) {
			meta, found, err := forgeSessionMeta(ctx, dbPath, id, stableSnapshot)
			return dbBackedSessionMeta(meta), found, err
		},
		parse: func(
			ctx context.Context, dbPath, sessionID, machine string,
		) ([]ParseResult, error) {
			sess, msgs, err := parseForgeSession(ctx, dbPath, sessionID, machine, stableSnapshot)
			if err != nil || sess == nil {
				return nil, err
			}
			return []ParseResult{{Session: *sess, Messages: msgs}}, nil
		},
		caps: forgeProviderCapabilities(),
	}
}

func newPiebaldProviderFactory(def AgentDef) ProviderFactory {
	return dbBackedProviderFactory{
		def:  cloneAgentDef(def),
		spec: piebaldProviderSpec,
	}
}

func piebaldProviderSpec(stableSnapshot bool) dbBackedProviderSpec {
	return dbBackedProviderSpec{
		agent:  AgentPiebald,
		dbName: PiebaldDBFilename,
		findDB: piebaldDBPath,
		streamMeta: func(
			ctx context.Context, dbPath string, yield func(dbBackedSessionMeta) error,
		) error {
			return ForEachPiebaldSessionMeta(ctx, dbPath, stableSnapshot, func(meta PiebaldSessionMeta) error {
				return yield(dbBackedSessionMeta(meta))
			})
		},
		metaForID: func(
			ctx context.Context, dbPath, id string,
		) (dbBackedSessionMeta, bool, error) {
			meta, found, err := piebaldSessionMeta(ctx, dbPath, id, stableSnapshot)
			return dbBackedSessionMeta(meta), found, err
		},
		parse: func(
			ctx context.Context, dbPath, sessionID, machine string,
		) ([]ParseResult, error) {
			return parsePiebaldSessionResults(ctx, dbPath, sessionID, machine, stableSnapshot)
		},
		normalizeRaw: func(raw string) string {
			chatID, _, _ := strings.Cut(raw, "-")
			return chatID
		},
		caps: piebaldProviderCapabilities(),
	}
}

func newWarpProviderFactory(def AgentDef) ProviderFactory {
	return dbBackedProviderFactory{
		def:  cloneAgentDef(def),
		spec: warpProviderSpec,
	}
}

func warpProviderSpec(stableSnapshot bool) dbBackedProviderSpec {
	return dbBackedProviderSpec{
		agent:  AgentWarp,
		dbName: WarpDBFilename,
		findDB: warpDBPath,
		streamMeta: func(
			ctx context.Context, dbPath string, yield func(dbBackedSessionMeta) error,
		) error {
			return ForEachWarpSessionMeta(ctx, dbPath, stableSnapshot, func(meta WarpSessionMeta) error {
				return yield(dbBackedSessionMeta(meta))
			})
		},
		metaForID: func(
			ctx context.Context, dbPath, id string,
		) (dbBackedSessionMeta, bool, error) {
			meta, found, err := warpSessionMeta(ctx, dbPath, id, stableSnapshot)
			return dbBackedSessionMeta(meta), found, err
		},
		parse: func(
			ctx context.Context, dbPath, sessionID, machine string,
		) ([]ParseResult, error) {
			sess, msgs, err := parseWarpSession(ctx, dbPath, sessionID, machine, stableSnapshot)
			if err != nil || sess == nil {
				return nil, err
			}
			return []ParseResult{{Session: *sess, Messages: msgs}}, nil
		},
		caps: warpProviderCapabilities(),
	}
}

func dbBackedSourceCapabilities(multiSession CapabilitySupport) SourceCapabilities {
	source := jsonlFileProviderSourceCapabilities()
	source.StreamingDiscovery = CapabilitySupported
	source.StoredSourceHints = CapabilitySupported
	source.MultiSessionSource = multiSession
	source.ForceReplaceOnParse = CapabilitySupported
	source.PersistentArchive = CapabilitySupported
	return source
}

func forgeProviderCapabilities() Capabilities {
	return Capabilities{
		Source: dbBackedSourceCapabilities(CapabilityNotApplicable),
		Content: ContentCapabilities{
			FirstMessage:         CapabilitySupported,
			SessionName:          CapabilitySupported,
			Cwd:                  CapabilitySupported,
			Thinking:             CapabilitySupported,
			ToolCalls:            CapabilitySupported,
			ToolResults:          CapabilitySupported,
			PerMessageTokenUsage: CapabilitySupported,
			Model:                CapabilitySupported,
		},
	}
}

func piebaldProviderCapabilities() Capabilities {
	return Capabilities{
		Source: dbBackedSourceCapabilities(CapabilitySupported),
		Content: ContentCapabilities{
			FirstMessage:         CapabilitySupported,
			SessionName:          CapabilitySupported,
			Cwd:                  CapabilitySupported,
			GitBranch:            CapabilitySupported,
			Relationships:        CapabilitySupported,
			ToolCalls:            CapabilitySupported,
			ToolResults:          CapabilitySupported,
			PerMessageTokenUsage: CapabilitySupported,
			AggregateUsageEvents: CapabilitySupported,
			Model:                CapabilitySupported,
			StopReason:           CapabilitySupported,
		},
	}
}

func warpProviderCapabilities() Capabilities {
	return Capabilities{
		Source: dbBackedSourceCapabilities(CapabilityNotApplicable),
		Content: ContentCapabilities{
			FirstMessage: CapabilitySupported,
			Cwd:          CapabilitySupported,
			ToolCalls:    CapabilitySupported,
			Model:        CapabilitySupported,
		},
	}
}
