package sourceset

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"go.kenn.io/agentsview/internal/parser"
)

type DBBackedSessionMeta struct {
	SessionID   string
	VirtualPath string
	FileMtime   int64
}

type DBBackedProviderSpec struct {
	Agent           parser.AgentType
	DBName          string
	FindDB          func(string) string
	StreamMeta      func(context.Context, string, func(DBBackedSessionMeta) error) error
	MetaForID       func(context.Context, string, string) (DBBackedSessionMeta, bool, error)
	FingerprintHash func(context.Context, string, string) (string, bool, error)
	Parse           func(context.Context, string, string, string) ([]parser.ParseResult, error)
	NormalizeRaw    func(string) string
	Caps            parser.Capabilities
}

type DBBackedProviderFactory struct {
	Def            parser.AgentDef
	Spec           func(bool) DBBackedProviderSpec
	NormalizeRoots func([]string) []string
	Tracker        *SqliteChangeTracker
}

func (f DBBackedProviderFactory) Definition() parser.AgentDef {
	return parser.CloneAgentDef(f.Def)
}

func (f DBBackedProviderFactory) Capabilities() parser.Capabilities {
	return f.capabilities(f.Spec(false))
}

// capabilities leaves raw capture out for an agent whose database must not
// leave the device.
func (f DBBackedProviderFactory) capabilities(spec DBBackedProviderSpec) parser.Capabilities {
	if f.Def.RemoteSyncExcluded {
		return spec.Caps
	}
	return WithDBBackedRawCapture(spec.Caps)
}

func (f DBBackedProviderFactory) NewProvider(cfg parser.ProviderConfig) parser.Provider {
	cfg = cfg.Clone()
	if f.NormalizeRoots != nil {
		cfg.Roots = f.NormalizeRoots(cfg.Roots)
	}
	spec := f.Spec(cfg.StableSourceSnapshots)
	sources := NewDBBackedSourceSet(spec, cfg.Roots)
	sources.Tracker = f.Tracker
	sources.StableSnapshot = cfg.StableSourceSnapshots
	return &DBBackedProvider{
		Def:     parser.CloneAgentDef(f.Def),
		Caps:    f.capabilities(spec),
		Config:  cfg,
		Spec:    spec,
		Sources: sources,
	}
}

type DBBackedProvider struct {
	parser.ProviderBase
	Spec    DBBackedProviderSpec
	Sources dbBackedSourceSet
}

var _ parser.StreamingRawCaptureSourceProvider = (*DBBackedProvider)(nil)

type DBBackedRawSource struct {
	Root   string
	DBPath string
}

func WithDBBackedRawCapture(capabilities parser.Capabilities) parser.Capabilities {
	capabilities.RawCapture = parser.RawCaptureCapabilities{
		Support:  parser.CapabilitySupported,
		Shape:    parser.RawCaptureShapeSQLite,
		Append:   parser.RawCaptureAppendReplaceOnly,
		Snapshot: parser.RawCaptureSnapshotOnlineBackup,
	}
	return capabilities
}

func (p *DBBackedProvider) DiscoverRawCaptureSourcesEach(
	ctx context.Context,
	yield func(parser.SourceRef) error,
) (bool, error) {
	complete := true
	for _, root := range p.Sources.roots {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if err := parser.ReportRawCaptureDiscoveryProgress(ctx); err != nil {
			return false, err
		}
		dbPath := p.Spec.FindDB(root)
		if dbPath == "" {
			complete = complete && rawCaptureDBRootComplete(root, p.Spec.DBName)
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

func (p *DBBackedProvider) RawCaptureSourcesForChangedPath(
	ctx context.Context,
	req parser.ChangedPathRequest,
) ([]parser.SourceRef, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	for _, root := range p.Sources.roots {
		if req.WatchRoot != "" && !parser.SamePath(req.WatchRoot, root) {
			continue
		}
		dbPath, ok := p.Sources.dbPathForEvent(root, req.Path)
		if !ok || !parser.IsRegularFile(dbPath) {
			continue
		}
		return []parser.SourceRef{p.newRawCaptureSource(root, dbPath)}, nil
	}
	return nil, nil
}

func (p *DBBackedProvider) PlanRawCapture(
	ctx context.Context,
	source parser.SourceRef,
) (parser.RawCapturePlan, error) {
	if err := ctx.Err(); err != nil {
		return parser.RawCapturePlan{}, err
	}
	raw, ok := source.Opaque.(DBBackedRawSource)
	if !ok || raw.Root == "" || raw.DBPath == "" {
		return parser.RawCapturePlan{}, parser.InvalidRawCapturePlan("database source path unavailable")
	}
	if source.Provider != p.Spec.Agent || source.Key != p.Spec.DBName ||
		!parser.SamePath(raw.DBPath, filepath.Join(raw.Root, p.Spec.DBName)) ||
		!parser.IsRegularFile(raw.DBPath) {
		return parser.RawCapturePlan{}, parser.InvalidRawCapturePlan("database source does not match provider root")
	}
	return parser.RawCapturePlan{
		ConfiguredRoot: raw.Root,
		CaptureRoot:    raw.Root,
		SourceKey:      source.Key,
		Entries: []parser.RawCaptureEntry{{
			Path:      p.Spec.DBName,
			LocalPath: raw.DBPath,
		}},
	}, nil
}

func (p *DBBackedProvider) newRawCaptureSource(root, dbPath string) parser.SourceRef {
	return parser.SourceRef{
		Provider:       p.Spec.Agent,
		Key:            p.Spec.DBName,
		DisplayPath:    dbPath,
		FingerprintKey: dbPath,
		Opaque: DBBackedRawSource{
			Root: root, DBPath: dbPath,
		},
	}
}

// RawSnapshotSessions enumerates every logical session inside one physical
// database snapshot, preserving the session-scoped virtual sources the
// provider's ordinary Fingerprint and Parse contract consumes.
func (p *DBBackedProvider) RawSnapshotSessions(
	ctx context.Context,
	source parser.SourceRef,
) ([]parser.SourceRef, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	raw, ok := source.Opaque.(DBBackedRawSource)
	if !ok || raw.Root == "" || raw.DBPath == "" {
		return nil, parser.InvalidRawCapturePlan("database source path unavailable")
	}
	if source.Provider != p.Spec.Agent || source.Key != p.Spec.DBName ||
		!parser.SamePath(raw.DBPath, filepath.Join(raw.Root, p.Spec.DBName)) ||
		!parser.IsRegularFile(raw.DBPath) {
		return nil, parser.InvalidRawCapturePlan("database source does not match provider root")
	}
	var sessions []parser.SourceRef
	seen := make(map[string]struct{})
	err := p.Spec.StreamMeta(ctx, raw.DBPath, func(meta DBBackedSessionMeta) error {
		ref := p.Sources.newSourceRef(raw.Root, raw.DBPath, meta.SessionID, meta.VirtualPath)
		ref.DiscoveryMTimeNS = meta.FileMtime
		parser.AddJSONLSource(ref, &sessions, seen)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return sessions, nil
}

func (p *DBBackedProvider) Discover(ctx context.Context) ([]parser.SourceRef, error) {
	return p.Sources.Discover(ctx)
}

func (p *DBBackedProvider) DiscoverEach(
	ctx context.Context, yield func(parser.SourceRef) error,
) error {
	return p.Sources.DiscoverEach(ctx, yield)
}

func (p *DBBackedProvider) WatchPlan(ctx context.Context) (parser.WatchPlan, error) {
	return p.Sources.WatchPlan(ctx)
}

func (p *DBBackedProvider) SourcesForChangedPath(
	ctx context.Context,
	req parser.ChangedPathRequest,
) ([]parser.SourceRef, error) {
	return p.Sources.SourcesForChangedPath(ctx, req)
}

func (p *DBBackedProvider) StoredSourceHintScopes(
	req parser.ChangedPathRequest,
) []parser.StoredSourceHintScope {
	return p.Sources.StoredSourceHintScopes(req)
}

func (p *DBBackedProvider) FindSource(
	ctx context.Context,
	req parser.FindSourceRequest,
) (parser.SourceRef, bool, error) {
	req = parser.ProviderFindRequestWithRawSessionID(p.Def, req)
	if p.Spec.NormalizeRaw != nil {
		req.RawSessionID = p.Spec.NormalizeRaw(req.RawSessionID)
	}
	return p.Sources.FindSource(ctx, req)
}

func (p *DBBackedProvider) Fingerprint(
	ctx context.Context,
	source parser.SourceRef,
) (parser.SourceFingerprint, error) {
	return p.Sources.Fingerprint(ctx, source)
}

func (p *DBBackedProvider) PersistentArchiveSource(
	path string, fullSessionID string,
) (string, bool) {
	rawSessionID := parser.ProviderRawSessionIDFromFull(p.Def, fullSessionID)
	if p.Spec.NormalizeRaw != nil {
		rawSessionID = p.Spec.NormalizeRaw(rawSessionID)
	}
	for _, root := range p.Sources.roots {
		source, ok := p.Sources.sourceRef(root, path, true)
		if !ok {
			continue
		}
		src, ok := p.Sources.SourceFromRef(source)
		if ok && rawSessionID != "" && src.SessionID == rawSessionID {
			return src.DBPath, true
		}
	}
	return "", false
}

func (p *DBBackedProvider) Parse(
	ctx context.Context,
	req parser.ParseRequest,
) (parser.ParseOutcome, error) {
	if err := ctx.Err(); err != nil {
		return parser.ParseOutcome{}, err
	}
	src, ok := p.Sources.SourceFromRef(req.Source)
	if !ok {
		return parser.ParseOutcome{}, fmt.Errorf("%s source path unavailable", p.Spec.Agent)
	}
	if _, err := os.Stat(src.DBPath); err != nil {
		if os.IsNotExist(err) {
			// The entire backing DB file is gone. The SQLite store is a
			// persistent archive: sessions must be preserved even when their
			// source file no longer exists on disk. Skip without ForceReplace
			// so the engine keeps the stored sessions instead of deleting them.
			// A present DB is normally authoritative for missing members below;
			// ExplicitDeletionOnly providers preserve those members as well.
			return parser.ParseOutcome{
				ResultSetComplete: true,
				SkipReason:        parser.SkipNoSession,
			}, nil
		}
		return parser.ParseOutcome{}, fmt.Errorf("stat %s: %w", src.DBPath, err)
	}
	machine := parser.FirstNonEmptyJSONLString(req.Machine, p.Config.Machine)
	if p.Config.StableSourceSnapshots {
		// A stable-snapshot config parses a materialized copy of another
		// host's tree (hosted raw derivation or bounded capture), so working
		// directories recorded inside the store are foreign metadata. Keep
		// project attribution lexical so cwd helpers that never consult the
		// context still cannot walk the local filesystem from an untrusted
		// path.
		ctx = parser.WithoutFilesystemProjectDiscovery(ctx)
	}
	results, err := p.Spec.Parse(ctx, src.DBPath, src.SessionID, machine)
	if errors.Is(err, sql.ErrNoRows) {
		return p.missingMemberOutcome(), nil
	}
	if err != nil {
		return parser.ParseOutcome{}, err
	}
	if len(results) == 0 {
		return p.missingMemberOutcome(), nil
	}
	out := make([]parser.ParseResultOutcome, 0, len(results))
	for _, result := range results {
		if req.Fingerprint.Hash != "" {
			result.Session.File.Hash = req.Fingerprint.Hash
		}
		out = append(out, parser.ParseResultOutcome{
			Result:      result,
			DataVersion: parser.DataVersionCurrent,
		})
	}
	return parser.ParseOutcome{
		Results:           out,
		ResultSetComplete: true,
		ForceReplace:      true,
	}, nil
}

func (p *DBBackedProvider) missingMemberOutcome() parser.ParseOutcome {
	return parser.ParseOutcome{
		ResultSetComplete: true,
		ForceReplace: p.Caps.Source.ExplicitDeletionOnly !=
			parser.CapabilitySupported,
		SkipReason: parser.SkipNoSession,
	}
}

type DBBackedSource struct {
	Root      string
	DBPath    string
	SessionID string
}

type dbBackedSourceSet struct {
	spec  DBBackedProviderSpec
	roots []string
	// A tracker opts into insert-only watcher work. Edits and deletions still
	// rely on reconciliation; providers without one keep full event listings.
	Tracker        *SqliteChangeTracker
	StableSnapshot bool
}

func NewDBBackedSourceSet(
	spec DBBackedProviderSpec,
	roots []string,
) dbBackedSourceSet {
	return dbBackedSourceSet{
		spec:  spec,
		roots: CleanJSONLRoots(roots),
	}
}

func (s dbBackedSourceSet) Discover(ctx context.Context) ([]parser.SourceRef, error) {
	return parser.CollectDiscoveredSources(ctx, s.DiscoverEach)
}

func (s dbBackedSourceSet) DiscoverEach(
	ctx context.Context, yield func(parser.SourceRef) error,
) error {
	// Capture each root's watermark before enumeration and publish only the
	// roots that finished cleanly so rows written during discovery stay
	// visible to watchers while one unreadable root cannot hide sibling roots.
	var watermarks []sqliteDiscoveryWatermark
	var incomplete error
	for _, root := range s.roots {
		if err := ctx.Err(); err != nil {
			return err
		}
		dbPath := s.spec.FindDB(root)
		if dbPath == "" {
			if s.spec.DBName != "" {
				candidate := filepath.Join(root, s.spec.DBName)
				if _, statErr := os.Stat(candidate); statErr != nil && !os.IsNotExist(statErr) && !errors.Is(statErr, syscall.ENOTDIR) {
					incomplete = errors.Join(incomplete, parser.IncompleteDiscoveryScope(
						s.spec.Agent,
						parser.DiscoveryScope{Root: root, Path: root, Subtree: true},
						"stat "+s.spec.DBName,
						statErr,
					))
				}
			}
			continue
		}
		var watermark *sqliteDiscoveryWatermark
		if s.Tracker != nil {
			state, err := s.Tracker.read(ctx, dbPath, s.StableSnapshot)
			if err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				incomplete = errors.Join(incomplete, parser.IncompleteDiscoveryScope(
					s.spec.Agent,
					parser.DiscoveryScope{Root: root, Path: dbPath, Subtree: true},
					"read "+s.spec.DBName,
					err,
				))
				continue
			}
			watermark = &sqliteDiscoveryWatermark{dbPath: dbPath, state: state}
		}
		err := s.spec.StreamMeta(ctx, dbPath, func(meta DBBackedSessionMeta) error {
			ref := s.newSourceRef(root, dbPath, meta.SessionID, meta.VirtualPath)
			// Carry the per-session mtime captured here so parse-diff's --limit
			// sampler can order these virtual "<db>#<sessionID>" sources by each
			// session's real mtime rather than stat'ing a path that has no
			// on-disk existence. Ordering metadata only: skip-cache and
			// data-version freshness still resolve through Fingerprint.
			ref.DiscoveryMTimeNS = meta.FileMtime
			if err := yield(ref); err != nil {
				return parser.DiscoveryYieldError{Cause: err}
			}
			return nil
		})
		if err != nil {
			if yieldErr, ok := parser.DiscoveryYieldCause(err); ok {
				return yieldErr
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			incomplete = errors.Join(incomplete, parser.IncompleteDiscoveryScope(
				s.spec.Agent,
				parser.DiscoveryScope{Root: root, Path: dbPath, Subtree: true},
				"list "+s.spec.DBName,
				err,
			))
			continue
		}
		if watermark != nil {
			watermarks = append(watermarks, *watermark)
		}
	}
	if s.Tracker != nil && len(watermarks) > 0 {
		s.Tracker.storeDiscoveryWatermarks(watermarks)
	}
	return incomplete
}

func (s dbBackedSourceSet) WatchPlan(context.Context) (parser.WatchPlan, error) {
	roots := make([]parser.WatchRoot, 0, len(s.roots))
	for _, root := range s.roots {
		roots = append(roots, parser.WatchRoot{
			Path:         root,
			Recursive:    false,
			IncludeGlobs: []string{s.spec.DBName, s.spec.DBName + "-*"},
			DebounceKey:  string(s.spec.Agent) + ":db:" + root,
		})
	}
	return parser.WatchPlan{Roots: roots}, nil
}

func (s dbBackedSourceSet) SourcesForChangedPath(
	ctx context.Context,
	req parser.ChangedPathRequest,
) ([]parser.SourceRef, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	for _, root := range s.roots {
		if req.WatchRoot != "" && !parser.SamePath(req.WatchRoot, root) {
			continue
		}
		if ref, ok := s.sourceRef(root, req.Path, true); ok {
			return []parser.SourceRef{ref}, nil
		}
		dbPath, ok := s.dbPathForEvent(root, req.Path)
		if !ok {
			continue
		}
		var snapshot sqliteTrackedDatabase
		storedPaths := req.StoredSourcePaths
		if s.Tracker != nil {
			if !parser.IsRegularFile(dbPath) {
				// A vanished database cannot prove that its archived members
				// were deleted. Keep them without enumerating stored hints.
				return nil, nil
			}
			ids, cold, state, err := s.Tracker.changedSessionIDs(ctx, dbPath, s.StableSnapshot)
			if err != nil {
				return nil, err
			}
			if !cold {
				sources := make([]parser.SourceRef, 0, len(ids))
				for _, id := range ids {
					meta, found, err := s.spec.MetaForID(ctx, dbPath, id)
					if err != nil {
						return nil, err
					}
					if found {
						sources = append(sources, s.newSourceRef(root, dbPath, meta.SessionID, meta.VirtualPath))
					}
				}
				parser.SortJSONLSources(sources)
				return sources, nil
			}
			snapshot = state
			storedPaths = nil
		}
		var sources []parser.SourceRef
		seen := make(map[string]struct{})
		err := s.spec.StreamMeta(ctx, dbPath, func(meta DBBackedSessionMeta) error {
			parser.AddJSONLSource(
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
			src := ref.Opaque.(DBBackedSource)
			if !parser.SamePath(src.DBPath, dbPath) {
				continue
			}
			parser.AddJSONLSource(ref, &sources, seen)
		}
		parser.SortJSONLSources(sources)
		if s.Tracker != nil {
			s.Tracker.commit(dbPath, snapshot)
		}
		return sources, nil
	}
	return nil, nil
}

func (s dbBackedSourceSet) StoredSourceHintScopes(
	req parser.ChangedPathRequest,
) []parser.StoredSourceHintScope {
	for _, root := range s.roots {
		if req.WatchRoot != "" && !parser.SamePath(req.WatchRoot, root) {
			continue
		}
		if ref, ok := s.sourceRef(root, req.Path, true); ok {
			return []parser.StoredSourceHintScope{{Path: ref.DisplayPath}}
		}
		if dbPath, ok := s.dbPathForEvent(root, req.Path); ok {
			return []parser.StoredSourceHintScope{{
				Path: dbPath, IncludeVirtualMembers: true,
			}}
		}
	}
	return nil
}

func (s dbBackedSourceSet) FindSource(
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
			if source, ok := s.sourceRef(root, path, true); ok {
				src := source.Opaque.(DBBackedSource)
				if req.RawSessionID != "" && src.SessionID != req.RawSessionID {
					continue
				}
				if req.RequireFreshSource {
					fresh, err := s.sourceExists(ctx, src)
					if err != nil {
						return parser.SourceRef{}, false, err
					}
					if !fresh {
						continue
					}
				}
				return source, true, nil
			}
		}
	}
	if req.RawSessionID == "" {
		return parser.SourceRef{}, false, nil
	}
	for _, root := range s.roots {
		dbPath := s.spec.FindDB(root)
		if dbPath == "" {
			continue
		}
		meta, found, err := s.spec.MetaForID(ctx, dbPath, req.RawSessionID)
		if err != nil {
			return parser.SourceRef{}, false, err
		}
		if found {
			return s.newSourceRef(root, dbPath, meta.SessionID, meta.VirtualPath), true, nil
		}
	}
	return parser.SourceRef{}, false, nil
}

func (s dbBackedSourceSet) sourceExists(ctx context.Context, src DBBackedSource) (bool, error) {
	if !parser.IsRegularFile(src.DBPath) {
		return false, nil
	}
	_, found, err := s.spec.MetaForID(ctx, src.DBPath, src.SessionID)
	if err != nil {
		return false, err
	}
	return found, nil
}

func (s dbBackedSourceSet) Fingerprint(
	ctx context.Context,
	source parser.SourceRef,
) (parser.SourceFingerprint, error) {
	if err := ctx.Err(); err != nil {
		return parser.SourceFingerprint{}, err
	}
	src, ok := s.SourceFromRef(source)
	if !ok {
		return parser.SourceFingerprint{}, fmt.Errorf("%s source path unavailable", s.spec.Agent)
	}
	key := parser.FirstNonEmptyJSONLString(source.FingerprintKey, source.Key, src.VirtualPath())
	if _, err := os.Stat(src.DBPath); err != nil {
		if os.IsNotExist(err) {
			return parser.SourceFingerprint{Key: key}, nil
		}
		return parser.SourceFingerprint{}, fmt.Errorf("stat %s: %w", src.DBPath, err)
	}
	meta, found, err := s.spec.MetaForID(ctx, src.DBPath, src.SessionID)
	if err != nil {
		return parser.SourceFingerprint{}, err
	}
	fingerprint := parser.SourceFingerprint{Key: key}
	if found {
		fingerprint.MTimeNS = meta.FileMtime
	}
	if s.spec.FingerprintHash != nil && parser.IsRegularFile(src.DBPath) {
		hash, found, err := s.spec.FingerprintHash(ctx, src.DBPath, src.SessionID)
		if err != nil {
			return parser.SourceFingerprint{}, err
		}
		if found {
			fingerprint.Hash = hash
		}
	}
	return fingerprint, nil
}

func (s dbBackedSourceSet) SourceFromRef(source parser.SourceRef) (DBBackedSource, bool) {
	switch src := source.Opaque.(type) {
	case DBBackedSource:
		return src, src.DBPath != "" && src.SessionID != ""
	case *DBBackedSource:
		if src != nil && src.DBPath != "" && src.SessionID != "" {
			return *src, true
		}
	}
	for _, candidate := range []string{source.DisplayPath, source.FingerprintKey, source.Key} {
		for _, root := range s.roots {
			if ref, ok := s.sourceRef(root, candidate, true); ok {
				src := ref.Opaque.(DBBackedSource)
				return src, true
			}
		}
	}
	return DBBackedSource{}, false
}

func (s dbBackedSourceSet) sourceRef(
	root, path string,
	allowMissing bool,
) (parser.SourceRef, bool) {
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	dbPath, sessionID, ok := parseDBBackedVirtualPath(path)
	if !ok {
		return parser.SourceRef{}, false
	}
	if filepath.Base(dbPath) != s.spec.DBName {
		return parser.SourceRef{}, false
	}
	if !parser.SamePath(dbPath, filepath.Join(root, s.spec.DBName)) {
		return parser.SourceRef{}, false
	}
	if !allowMissing && !parser.IsRegularFile(dbPath) {
		return parser.SourceRef{}, false
	}
	return s.newSourceRef(root, dbPath, sessionID, path), true
}

func (s dbBackedSourceSet) dbPathForEvent(root, path string) (string, bool) {
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	rel, ok := parser.RelUnder(root, path)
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
	// Cursor IDE apply the same rule through ClassifySQLiteContainerPath.
	if rel == s.spec.DBName || rel == s.spec.DBName+"-wal" {
		dbPath := filepath.Join(root, s.spec.DBName)
		return dbPath, true
	}
	return "", false
}

func (s dbBackedSourceSet) newSourceRef(
	root, dbPath, sessionID, virtualPath string,
) parser.SourceRef {
	return parser.SourceRef{
		Provider:       s.spec.Agent,
		Key:            virtualPath,
		DisplayPath:    virtualPath,
		FingerprintKey: virtualPath,
		Opaque: DBBackedSource{
			Root:      root,
			DBPath:    dbPath,
			SessionID: sessionID,
		},
	}
}

func (s DBBackedSource) VirtualPath() string {
	return s.DBPath + "#" + s.SessionID
}

func parseDBBackedVirtualPath(path string) (string, string, bool) {
	return parser.ParseVirtualSourcePath(path)
}

func DBBackedSourceCapabilities(multiSession parser.CapabilitySupport) parser.SourceCapabilities {
	source := JSONLFileProviderSourceCapabilities()
	source.StreamingDiscovery = parser.CapabilitySupported
	source.StoredSourceHints = parser.CapabilitySupported
	source.MultiSessionSource = multiSession
	source.ForceReplaceOnParse = parser.CapabilitySupported
	source.PersistentArchive = parser.CapabilitySupported
	return source
}
