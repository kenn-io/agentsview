package parser

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	_ "github.com/mattn/go-sqlite3"
)

const (
	windsurfStateDBName = "state.vscdb"

	// WindsurfStateDBName is the shared SQLite store used by Windsurf workspace chat.
	WindsurfStateDBName = windsurfStateDBName
)

var windsurfChatDataKeys = []string{
	"workbench.panel.aichat.view.aichat.chatdata",
	"aiChat.chatdata",
}

var _ Provider = (*windsurfProvider)(nil)

type windsurfProviderFactory struct {
	def AgentDef
}

func newWindsurfProviderFactory(def AgentDef) ProviderFactory {
	return windsurfProviderFactory{def: cloneAgentDef(def)}
}

func (f windsurfProviderFactory) Definition() AgentDef {
	return cloneAgentDef(f.def)
}

func (f windsurfProviderFactory) Capabilities() Capabilities {
	return windsurfProviderCapabilities()
}

func (f windsurfProviderFactory) NewProvider(cfg ProviderConfig) Provider {
	cfg = cfg.Clone()
	return &windsurfProvider{
		Def:     cloneAgentDef(f.def),
		Caps:    windsurfProviderCapabilities(),
		Config:  cfg,
		sources: newWindsurfSourceSet(cfg.Roots),
	}
}

type windsurfProvider struct {
	ProviderBase
	sources windsurfSourceSet
}

func (p *windsurfProvider) Discover(ctx context.Context) ([]SourceRef, error) {
	return p.sources.Discover(ctx)
}

func (p *windsurfProvider) DiscoverEach(ctx context.Context, yield func(SourceRef) error) error {
	return p.sources.DiscoverEach(ctx, yield)
}

func (p *windsurfProvider) WatchPlan(ctx context.Context) (WatchPlan, error) {
	return p.sources.WatchPlan(ctx)
}

func (p *windsurfProvider) SourcesForChangedPath(
	ctx context.Context,
	req ChangedPathRequest,
) ([]SourceRef, error) {
	return p.sources.SourcesForChangedPath(ctx, req)
}

func (p *windsurfProvider) StoredSourceHintScopes(
	req ChangedPathRequest,
) []StoredSourceHintScope {
	return p.sources.StoredSourceHintScopes(req)
}

func (p *windsurfProvider) SourceForReconciliation(
	ctx context.Context, path, project string,
) (SourceRef, bool, error) {
	return p.sources.SourceForReconciliation(ctx, path, project)
}

func (p *windsurfProvider) FindSource(
	ctx context.Context,
	req FindSourceRequest,
) (SourceRef, bool, error) {
	req = ProviderFindRequestWithRawSessionID(p.Def, req)
	return p.sources.FindSource(ctx, req)
}

func (p *windsurfProvider) Fingerprint(
	ctx context.Context,
	source SourceRef,
) (SourceFingerprint, error) {
	return p.sources.Fingerprint(ctx, source)
}

func (p *windsurfProvider) Parse(
	ctx context.Context,
	req ParseRequest,
) (ParseOutcome, error) {
	if err := ctx.Err(); err != nil {
		return ParseOutcome{}, err
	}
	src, ok := p.sources.sourceFromRef(req.Source)
	if !ok {
		return ParseOutcome{}, errors.New("windsurf source path unavailable")
	}
	if _, err := os.Stat(src.DBPath); err != nil {
		if os.IsNotExist(err) {
			return ParseOutcome{
				ResultSetComplete: true,
				SkipReason:        SkipNoSession,
			}, nil
		}
		return ParseOutcome{}, fmt.Errorf("stat %s: %w", src.DBPath, err)
	}
	machine := firstNonEmptyJSONLString(req.Machine, p.Config.Machine)
	sess, msgs, err := parseWindsurfSessionContext(
		ctx, src.DBPath, src.SessionID, src.Project, machine, src.VirtualPath,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return ParseOutcome{
			ResultSetComplete: true,
			ForceReplace:      true,
			SkipReason:        SkipNoSession,
		}, nil
	}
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
	if req.Fingerprint.Hash != "" {
		sess.File.Hash = req.Fingerprint.Hash
		sess.File.Size = req.Fingerprint.Size
		sess.File.Mtime = req.Fingerprint.MTimeNS
	}
	return ParseOutcome{
		Results: []ParseResultOutcome{{
			Result: ParseResult{
				Session:     *sess,
				Messages:    msgs,
				UsageEvents: sess.UsageEvents,
			},
			DataVersion: DataVersionCurrent,
		}},
		ResultSetComplete: true,
		ForceReplace:      true,
	}, nil
}

type windsurfSource struct {
	Root        string
	DBPath      string
	SessionID   string
	Project     string
	VirtualPath string
}

type windsurfSourceSet struct {
	roots []string
}

func newWindsurfSourceSet(roots []string) windsurfSourceSet {
	return windsurfSourceSet{roots: cleanJSONLRoots(roots)}
}

func (s windsurfSourceSet) Discover(ctx context.Context) ([]SourceRef, error) {
	if hasSourcePathExclusion(ctx) {
		return collectDiscoveredSources(ctx, s.DiscoverEach)
	}
	var sources []SourceRef
	seen := make(map[string]struct{})
	for _, root := range s.roots {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		dbs := s.workspaceDBs(ctx, root)
		for _, db := range dbs {
			records, err := listWindsurfSessionRecords(ctx, db.DBPath)
			if err != nil {
				return nil, err
			}
			for _, record := range records {
				ref := s.newSourceRef(root, db.DBPath, record.SessionID, db.Project)
				ref.DiscoveryMTimeNS = db.MTimeNS
				addJSONLSource(ref, &sources, seen)
			}
		}
	}
	sortJSONLSources(sources)
	return sources, nil
}

func (s windsurfSourceSet) DiscoverEach(ctx context.Context, yield func(SourceRef) error) error {
	for _, root := range s.roots {
		if err := ctx.Err(); err != nil {
			return err
		}
		workspaceRoot := windsurfWorkspaceRoot(root)
		if err := streamDirectoryEntries(ctx, workspaceRoot, func(entry os.DirEntry) error {
			if !entry.IsDir() {
				return nil
			}
			dbPath := filepath.Join(workspaceRoot, entry.Name(), windsurfStateDBName)
			if s.excluded(ctx, root, dbPath) {
				return yield(s.excludedSource(root, dbPath))
			}
			info, err := os.Stat(dbPath)
			if os.IsNotExist(err) {
				return nil
			}
			if err != nil {
				return err
			}
			if info.IsDir() {
				return nil
			}
			project := windsurfWorkspaceProject(dbPath)
			manifestPath := windsurfWorkspaceManifestPath(dbPath)
			manifest, err := os.ReadFile(manifestPath)
			manifestExists := err == nil
			if errors.Is(err, os.ErrNotExist) {
				manifest = nil
				err = nil
			}
			if err != nil {
				return err
			}
			manifestRetained := int64(len(manifest))
			observeStreamingRetainedBytes(ctx, manifestRetained)
			defer observeStreamingRetainedBytes(ctx, -manifestRetained)
			var manifestInfo os.FileInfo
			if manifestExists {
				manifestInfo, err = os.Stat(manifestPath)
				if err != nil {
					return err
				}
			}
			ids, err := newDiscoveryDiskMapForContext(ctx)
			if err != nil {
				return err
			}
			err = forEachWindsurfSessionRecord(ctx, dbPath, func(record windsurfSessionRecord) error {
				inserted, err := ids.putIfAbsent(ctx, record.SessionID, record.SessionID)
				if err != nil {
					return err
				}
				if !inserted {
					return nil
				}
				if err := reconciliationCachePut(
					ctx, windsurfCachedRecordKey(dbPath, record.SessionID), string(record.Data),
				); err != nil {
					return err
				}
				h := sha256.New()
				_, _ = h.Write(record.Data)
				_, _ = h.Write(manifest)
				mtime := info.ModTime().UnixNano()
				if manifestInfo != nil {
					mtime = max(mtime, manifestInfo.ModTime().UnixNano())
				}
				encoded, err := json.Marshal(SourceFingerprint{
					Size: int64(len(record.Data) + len(manifest)), MTimeNS: mtime,
					Hash: hex.EncodeToString(h.Sum(nil)),
				})
				if err != nil {
					return err
				}
				if err := reconciliationCachePut(
					ctx, windsurfCachedFingerprintKey(dbPath, record.SessionID), string(encoded),
				); err != nil {
					return err
				}
				return nil
			})
			if err == nil {
				err = ids.forEach(ctx, func(id, _ string) error {
					ref := s.newSourceRef(root, dbPath, id, project)
					ref.DiscoveryMTimeNS = info.ModTime().UnixNano()
					return yield(ref)
				})
			}
			err = errors.Join(err, ids.close())
			return err
		}); err != nil {
			return err
		}
	}
	return nil
}

func (s windsurfSourceSet) WatchPlan(context.Context) (WatchPlan, error) {
	roots := make([]WatchRoot, 0, len(s.roots))
	for _, root := range s.roots {
		workspace := windsurfWorkspaceRoot(root)
		roots = append(roots, WatchRoot{
			Path:         workspace,
			Recursive:    true,
			IncludeGlobs: []string{windsurfStateDBName, windsurfStateDBName + "-wal", "workspace.json"},
			DebounceKey:  string(AgentWindsurf) + ":workspace:" + workspace,
		})
	}
	return WatchPlan{Roots: roots}, nil
}

func (s windsurfSourceSet) SourcesForChangedPath(
	ctx context.Context,
	req ChangedPathRequest,
) ([]SourceRef, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	for _, root := range s.roots {
		if dbPath, id, ok := splitWindsurfVirtualPath(req.Path); ok && s.dbBelongsToRoot(root, dbPath) && s.excluded(ctx, root, dbPath) {
			return []SourceRef{s.newSourceRef(root, dbPath, id, "")}, nil
		}
		if ref, ok := s.sourceRef(root, req.Path); ok {
			src := ref.Opaque.(windsurfSource)
			exists, err := windsurfDBHasSession(ctx, src.DBPath, src.SessionID)
			if err != nil {
				return nil, err
			}
			if exists {
				return []SourceRef{ref}, nil
			}
			return nil, nil
		}
		dbPath, ok := s.dbPathForEvent(root, req)
		if !ok {
			continue
		}
		if s.excluded(ctx, root, dbPath) {
			return []SourceRef{s.excludedSource(root, dbPath)}, nil
		}
		if _, err := os.Stat(dbPath); err != nil {
			if os.IsNotExist(err) {
				return nil, nil
			}
			return nil, fmt.Errorf("stat %s: %w", dbPath, err)
		}
		sources, err := s.sourcesForDB(ctx, root, dbPath)
		if err != nil {
			return nil, err
		}
		for _, path := range req.StoredSourcePaths {
			ref, ok := s.sourceRef(root, path)
			if !ok {
				continue
			}
			src := ref.Opaque.(windsurfSource)
			if samePath(src.DBPath, dbPath) {
				sources = append(sources, ref)
			}
		}
		sortJSONLSources(sources)
		return sources, nil
	}
	return nil, nil
}

func (s windsurfSourceSet) StoredSourceHintScopes(
	req ChangedPathRequest,
) []StoredSourceHintScope {
	for _, root := range s.roots {
		if ref, ok := s.sourceRef(root, req.Path); ok {
			return []StoredSourceHintScope{{Path: ref.DisplayPath}}
		}
		if dbPath, ok := s.dbPathForEvent(root, req); ok {
			return []StoredSourceHintScope{{
				Path: dbPath, IncludeVirtualMembers: true,
			}}
		}
	}
	return nil
}

// SourceForReconciliation reconstructs an already-discovered virtual member
// without reopening or scanning the shared workspace database. Discovery is
// authoritative for member existence and populates the reconciliation cache;
// parsing consumes that exact cached member later in the same operation.
func (s windsurfSourceSet) SourceForReconciliation(
	ctx context.Context, path, project string,
) (SourceRef, bool, error) {
	if err := ctx.Err(); err != nil {
		return SourceRef{}, false, err
	}
	for _, root := range s.roots {
		ref, ok := s.sourceRef(root, path)
		if !ok {
			continue
		}
		if project != "" {
			ref.ProjectHint = project
			source := ref.Opaque.(windsurfSource)
			source.Project = project
			ref.Opaque = source
		}
		return ref, true, nil
	}
	return SourceRef{}, false, nil
}

func (s windsurfSourceSet) FindSource(
	ctx context.Context,
	req FindSourceRequest,
) (SourceRef, bool, error) {
	if err := ctx.Err(); err != nil {
		return SourceRef{}, false, err
	}
	for _, path := range []string{req.StoredFilePath, req.FingerprintKey} {
		if path == "" {
			continue
		}
		for _, root := range s.roots {
			if dbPath, id, ok := splitWindsurfVirtualPath(path); ok && s.dbBelongsToRoot(root, dbPath) && s.excluded(ctx, root, dbPath) {
				return s.newSourceRef(root, dbPath, id, ""), true, nil
			}
			ref, ok := s.sourceRef(root, path)
			if !ok {
				continue
			}
			if !req.RequireFreshSource {
				return ref, true, nil
			}
			src := ref.Opaque.(windsurfSource)
			exists, err := windsurfDBHasSession(ctx, src.DBPath, src.SessionID)
			if err != nil {
				return SourceRef{}, false, err
			}
			if exists {
				return ref, true, nil
			}
		}
	}
	if req.RawSessionID == "" {
		return SourceRef{}, false, nil
	}
	for _, root := range s.roots {
		for _, db := range s.workspaceDBs(ctx, root) {
			if s.excluded(ctx, root, db.DBPath) {
				continue
			}
			exists, err := windsurfDBHasSession(ctx, db.DBPath, req.RawSessionID)
			if err != nil {
				return SourceRef{}, false, err
			}
			if exists {
				return s.newSourceRef(root, db.DBPath, req.RawSessionID, db.Project), true, nil
			}
		}
	}
	return SourceRef{}, false, nil
}

func (s windsurfSourceSet) Fingerprint(
	ctx context.Context,
	source SourceRef,
) (SourceFingerprint, error) {
	if err := ctx.Err(); err != nil {
		return SourceFingerprint{}, err
	}
	src, ok := s.sourceFromRef(source)
	if !ok {
		return SourceFingerprint{}, errors.New("windsurf source path unavailable")
	}
	info, err := os.Stat(src.DBPath)
	if err != nil {
		if os.IsNotExist(err) {
			return SourceFingerprint{
				Key: firstNonEmptyJSONLString(
					source.FingerprintKey,
					source.Key,
					src.VirtualPath,
				),
			}, nil
		}
		return SourceFingerprint{}, fmt.Errorf("stat %s: %w", src.DBPath, err)
	}
	if encoded, found, err := reconciliationCacheGet(
		ctx, windsurfCachedFingerprintKey(src.DBPath, src.SessionID),
	); err != nil {
		return SourceFingerprint{}, err
	} else if found {
		var fingerprint SourceFingerprint
		if err := json.Unmarshal([]byte(encoded), &fingerprint); err != nil {
			return SourceFingerprint{}, fmt.Errorf("decode cached windsurf fingerprint: %w", err)
		}
		fingerprint.Key = firstNonEmptyJSONLString(
			source.FingerprintKey, source.Key, src.VirtualPath,
		)
		return fingerprint, nil
	}
	workspacePath := windsurfWorkspaceManifestPath(src.DBPath)
	record, err := loadWindsurfSessionRecord(ctx, src.DBPath, src.SessionID)
	if errors.Is(err, sql.ErrNoRows) {
		return SourceFingerprint{Key: source.FingerprintKey}, nil
	}
	if err != nil {
		return SourceFingerprint{}, err
	}
	h := sha256.New()
	_, _ = h.Write(record.Data)
	size := int64(len(record.Data))
	mtime := info.ModTime().UnixNano()
	if IsRegularFile(workspacePath) {
		manifestInfo, err := os.Stat(workspacePath)
		if err != nil {
			return SourceFingerprint{}, err
		}
		manifest, err := os.Open(workspacePath)
		if err != nil {
			return SourceFingerprint{}, err
		}
		_, copyErr := io.Copy(h, manifest)
		closeErr := manifest.Close()
		if copyErr != nil {
			return SourceFingerprint{}, copyErr
		}
		if closeErr != nil {
			return SourceFingerprint{}, closeErr
		}
		size += manifestInfo.Size()
		mtime = max(mtime, manifestInfo.ModTime().UnixNano())
	}
	return SourceFingerprint{
		Key:     firstNonEmptyJSONLString(source.FingerprintKey, source.Key, src.VirtualPath),
		Size:    size,
		MTimeNS: mtime,
		Hash:    hex.EncodeToString(h.Sum(nil)),
	}, nil
}

func (s windsurfSourceSet) sourceFromRef(source SourceRef) (windsurfSource, bool) {
	switch src := source.Opaque.(type) {
	case windsurfSource:
		return src, src.DBPath != "" && src.SessionID != ""
	case *windsurfSource:
		if src != nil && src.DBPath != "" && src.SessionID != "" {
			return *src, true
		}
	}
	for _, candidate := range []string{source.DisplayPath, source.FingerprintKey, source.Key} {
		for _, root := range s.roots {
			if ref, ok := s.sourceRef(root, candidate); ok {
				return ref.Opaque.(windsurfSource), true
			}
		}
	}
	return windsurfSource{}, false
}

func (s windsurfSourceSet) sourceRef(root, virtualPath string) (SourceRef, bool) {
	dbPath, sessionID, ok := splitWindsurfVirtualPath(virtualPath)
	if !ok || sessionID == "" {
		return SourceRef{}, false
	}
	if !s.dbBelongsToRoot(root, dbPath) {
		return SourceRef{}, false
	}
	return s.newSourceRef(
		root,
		dbPath,
		sessionID,
		windsurfWorkspaceProject(dbPath),
	), true
}

func (s windsurfSourceSet) newSourceRef(
	root, dbPath, sessionID, project string,
) SourceRef {
	virtualPath := windsurfVirtualPath(dbPath, sessionID)
	return SourceRef{
		Provider:       AgentWindsurf,
		ConfiguredRoot: root,
		ContentPaths: func(context.Context) ([]string, error) {
			return []string{windsurfWorkspaceManifestPath(dbPath)}, nil
		},
		Key:            virtualPath,
		DisplayPath:    virtualPath,
		FingerprintKey: virtualPath,
		ProjectHint:    project,
		Opaque: windsurfSource{
			Root:        root,
			DBPath:      dbPath,
			SessionID:   sessionID,
			Project:     project,
			VirtualPath: virtualPath,
		},
	}
}

func (s windsurfSourceSet) excluded(ctx context.Context, root, dbPath string) bool {
	if sourcePathExcluded(ctx, AgentWindsurf, root, dbPath) {
		return true
	}
	manifest := windsurfWorkspaceManifestPath(dbPath)
	if !sourcePathExcluded(ctx, AgentWindsurf, root, manifest) {
		return false
	}
	_, err := os.Lstat(manifest)
	return !os.IsNotExist(err)
}

func (s windsurfSourceSet) excludedSource(root, dbPath string) SourceRef {
	return SourceRef{
		Provider: AgentWindsurf, ConfiguredRoot: root, Key: dbPath, DisplayPath: dbPath,
		ContentPaths: func(context.Context) ([]string, error) { return []string{windsurfWorkspaceManifestPath(dbPath)}, nil },
	}
}

func (s windsurfSourceSet) sourcesForDB(ctx context.Context, root, dbPath string) ([]SourceRef, error) {
	records, err := listWindsurfSessionRecords(ctx, dbPath)
	if err != nil {
		return nil, err
	}
	project := windsurfWorkspaceProject(dbPath)
	sources := make([]SourceRef, 0, len(records))
	seen := make(map[string]struct{}, len(records))
	for _, record := range records {
		addJSONLSource(
			s.newSourceRef(root, dbPath, record.SessionID, project),
			&sources,
			seen,
		)
	}
	return sources, nil
}

func (s windsurfSourceSet) dbPathForEvent(
	root string,
	req ChangedPathRequest,
) (string, bool) {
	if req.WatchRoot != "" {
		want := windsurfWorkspaceRoot(root)
		if !samePath(req.WatchRoot, want) {
			return "", false
		}
	}
	workspaceRoot := windsurfWorkspaceRoot(root)
	path := filepath.Clean(req.Path)
	rel, ok := relUnder(workspaceRoot, path)
	if !ok {
		return "", false
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	if len(parts) != 2 {
		return "", false
	}
	switch parts[1] {
	case windsurfStateDBName, windsurfStateDBName + "-wal", "workspace.json":
		return filepath.Join(workspaceRoot, parts[0], windsurfStateDBName), true
	default:
		return "", false
	}
}

func (s windsurfSourceSet) dbBelongsToRoot(root, dbPath string) bool {
	workspaceRoot := windsurfWorkspaceRoot(root)
	rel, ok := relUnder(workspaceRoot, filepath.Clean(dbPath))
	if !ok {
		return false
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	return len(parts) == 2 && parts[1] == windsurfStateDBName
}

type windsurfWorkspaceDB struct {
	DBPath  string
	Project string
	MTimeNS int64
}

func (s windsurfSourceSet) workspaceDBs(ctx context.Context, root string) []windsurfWorkspaceDB {
	workspaceRoot := windsurfWorkspaceRoot(root)
	entries, err := os.ReadDir(workspaceRoot)
	if err != nil {
		return nil
	}
	dbs := make([]windsurfWorkspaceDB, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		dbPath := filepath.Join(workspaceRoot, entry.Name(), windsurfStateDBName)
		if s.excluded(ctx, root, dbPath) {
			continue
		}
		info, err := os.Stat(dbPath)
		if err != nil || info.IsDir() {
			continue
		}
		dbs = append(dbs, windsurfWorkspaceDB{
			DBPath:  dbPath,
			Project: windsurfWorkspaceProject(dbPath),
			MTimeNS: info.ModTime().UnixNano(),
		})
	}
	sort.Slice(dbs, func(i, j int) bool {
		return dbs[i].DBPath < dbs[j].DBPath
	})
	return dbs
}

func windsurfWorkspaceRoot(root string) string {
	clean := filepath.Clean(root)
	if filepath.Base(clean) == "workspaceStorage" {
		return clean
	}
	return filepath.Join(clean, "workspaceStorage")
}

type windsurfSessionRecord struct {
	SessionID string
	Data      []byte
}

type windsurfChatValue struct {
	Key   string
	Value string
}

func listWindsurfSessionRecords(ctx context.Context, dbPath string) ([]windsurfSessionRecord, error) {
	values, err := readWindsurfChatValues(ctx, dbPath)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]struct{})
	var records []windsurfSessionRecord
	for _, value := range values {
		next, err := windsurfRecordsFromValue(
			[]byte(value.Value),
			windsurfFallbackSessionID(dbPath),
		)
		if err != nil {
			return nil, err
		}
		for _, record := range next {
			if _, ok := seen[record.SessionID]; ok {
				continue
			}
			seen[record.SessionID] = struct{}{}
			records = append(records, record)
		}
	}
	sort.Slice(records, func(i, j int) bool {
		return records[i].SessionID < records[j].SessionID
	})
	return records, nil
}

func readWindsurfChatValues(ctx context.Context, dbPath string) ([]windsurfChatValue, error) {
	if _, err := os.Stat(dbPath); os.IsNotExist(err) {
		return nil, nil
	}
	db, err := openWindsurfDB(dbPath)
	if err != nil {
		return nil, err
	}
	defer db.Close()

	values := make([]windsurfChatValue, 0, len(windsurfChatDataKeys))
	for _, key := range windsurfChatDataKeys {
		var value string
		err := db.QueryRowContext(ctx,
			`SELECT value FROM ItemTable WHERE key = ?`,
			key,
		).Scan(&value)
		if err == sql.ErrNoRows {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("read windsurf chat data: %w", err)
		}
		values = append(values, windsurfChatValue{
			Key:   key,
			Value: value,
		})
	}
	return values, nil
}

func forEachWindsurfSessionRecord(
	ctx context.Context, dbPath string, yield func(windsurfSessionRecord) error,
) error {
	observeSharedContainerScan(ctx)
	if _, err := os.Stat(dbPath); os.IsNotExist(err) {
		return nil
	}
	db, err := openWindsurfDB(dbPath)
	if err != nil {
		return err
	}
	defer db.Close()
	for _, key := range windsurfChatDataKeys {
		if err := ctx.Err(); err != nil {
			return err
		}
		var exists int
		err := db.QueryRowContext(ctx,
			`SELECT 1 FROM ItemTable WHERE key = ?`, key,
		).Scan(&exists)
		if err == sql.ErrNoRows {
			continue
		}
		if err != nil {
			return fmt.Errorf("read windsurf chat data: %w", err)
		}
		reader := &windsurfSQLiteValueReader{ctx: ctx, db: db, key: key}
		if err := forEachWindsurfRecordFromReader(
			ctx, reader, windsurfFallbackSessionID(dbPath), yield,
		); err != nil {
			return err
		}
	}
	return nil
}

const windsurfSQLiteReadChunk = 64 * 1024

type windsurfSQLiteValueReader struct {
	ctx    context.Context
	db     *sql.DB
	key    string
	offset int64
}

func (reader *windsurfSQLiteValueReader) Read(p []byte) (int, error) {
	if err := reader.ctx.Err(); err != nil {
		return 0, err
	}
	if len(p) == 0 {
		return 0, nil
	}
	limit := min(len(p), windsurfSQLiteReadChunk)
	var chunk []byte
	err := reader.db.QueryRowContext(
		reader.ctx,
		`SELECT substr(CAST(value AS BLOB), ?, ?) FROM ItemTable WHERE key = ?`,
		reader.offset+1, limit, reader.key,
	).Scan(&chunk)
	if errors.Is(err, sql.ErrNoRows) || err == nil && len(chunk) == 0 {
		return 0, io.EOF
	}
	if err != nil {
		return 0, fmt.Errorf("read windsurf chat data chunk: %w", err)
	}
	observeStreamingRetainedBytes(reader.ctx, int64(len(chunk)))
	n := copy(p, chunk)
	observeStreamingRetainedBytes(reader.ctx, -int64(len(chunk)))
	reader.offset += int64(n)
	return n, nil
}

func forEachWindsurfRecordFromReader(
	ctx context.Context, reader io.Reader, fallbackSessionID string,
	yield func(windsurfSessionRecord) error,
) error {
	dec := jsontext.NewDecoder(reader)
	delim, err := dec.ReadToken()
	if err != nil {
		return fmt.Errorf("parse windsurf chatdata: %w", err)
	}
	if delim.Kind() != jsontext.KindBeginObject {
		return errors.New("parse windsurf chatdata: expected object")
	}
	var session vscodeCopilotSession
	hasRequests := false
	for dec.PeekKind() != jsontext.KindEndObject {
		nameToken, err := dec.ReadToken()
		if err != nil {
			return err
		}
		name := nameToken.String()
		switch name {
		case "version":
			err = json.UnmarshalDecode(dec, &session.Version)
		case "sessionId":
			err = json.UnmarshalDecode(dec, &session.SessionID)
		case "creationDate":
			err = json.UnmarshalDecode(dec, &session.CreationDate)
		case "lastMessageDate":
			err = json.UnmarshalDecode(dec, &session.LastMessageDate)
		case "customTitle":
			err = json.UnmarshalDecode(dec, &session.CustomTitle)
		case "requests":
			hasRequests = true
			err = json.UnmarshalDecode(dec, &session.Requests)
		case "tabs":
			err = decodeWindsurfTabs(ctx, dec, yield)
		default:
			if err := skipJSONValue(dec); err != nil {
				return err
			}
		}
		if err != nil {
			return fmt.Errorf("parse windsurf chatdata %s: %w", name, err)
		}
	}
	if _, err := dec.ReadToken(); err != nil {
		return err
	}
	if !hasRequests || len(session.Requests) == 0 {
		return nil
	}
	if session.SessionID == "" {
		session.SessionID = fallbackSessionID
	}
	payload, err := json.Marshal(session)
	if err != nil {
		return err
	}
	observeStreamingDiscoveryBuffer(ctx, 1)
	observeStreamingRetainedBytes(ctx, int64(len(payload)))
	defer observeStreamingRetainedBytes(ctx, -int64(len(payload)))
	return yield(windsurfSessionRecord{SessionID: session.SessionID, Data: payload})
}

func decodeWindsurfTabs(
	ctx context.Context, dec *jsontext.Decoder,
	yield func(windsurfSessionRecord) error,
) error {
	open, err := dec.ReadToken()
	if err != nil || open.Kind() != jsontext.KindBeginArray {
		return errors.New("expected array")
	}
	var decoderRetained int64
	defer func() { observeStreamingRetainedBytes(ctx, -decoderRetained) }()
	for dec.PeekKind() != jsontext.KindEndArray {
		if err := ctx.Err(); err != nil {
			return err
		}
		start := dec.InputOffset()
		var tab windsurfChatTab
		if err := json.UnmarshalDecode(dec, &tab); err != nil {
			return fmt.Errorf("parse windsurf chat tab: %w", err)
		}
		encodedBytes := dec.InputOffset() - start
		if encodedBytes > decoderRetained {
			observeStreamingRetainedBytes(ctx, encodedBytes-decoderRetained)
			decoderRetained = encodedBytes
		}
		decodedRetained := conservativeDecodedRetainedBytes(encodedBytes)
		observeStreamingRetainedBytes(ctx, decodedRetained)
		session, ok := tab.toVSCodeSession()
		if !ok {
			observeStreamingRetainedBytes(ctx, -decodedRetained)
			continue
		}
		payload, err := json.Marshal(session)
		if err != nil {
			observeStreamingRetainedBytes(ctx, -decodedRetained)
			return err
		}
		observeStreamingDiscoveryBuffer(ctx, 1)
		observeStreamingRetainedBytes(ctx, int64(len(payload)))
		if err := yield(windsurfSessionRecord{SessionID: session.SessionID, Data: payload}); err != nil {
			observeStreamingRetainedBytes(ctx, -int64(len(payload)))
			observeStreamingRetainedBytes(ctx, -decodedRetained)
			return err
		}
		observeStreamingRetainedBytes(ctx, -int64(len(payload)))
		observeStreamingRetainedBytes(ctx, -decodedRetained)
	}
	_, err = dec.ReadToken()
	return err
}

func skipJSONValue(dec *jsontext.Decoder) error {
	return dec.SkipValue()
}

func windsurfDBHasSession(ctx context.Context, dbPath, sessionID string) (bool, error) {
	_, err := loadWindsurfSessionRecord(ctx, dbPath, sessionID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func windsurfCachedRecordKey(dbPath, sessionID string) string {
	return "windsurf:record:" + VirtualSourcePath(filepath.Clean(dbPath), sessionID)
}

func windsurfCachedFingerprintKey(dbPath, sessionID string) string {
	return "windsurf:fingerprint:" + VirtualSourcePath(filepath.Clean(dbPath), sessionID)
}

func parseWindsurfSessionContext(
	ctx context.Context, dbPath, sessionID, project, machine, virtualPath string,
) (*ParsedSession, []ParsedMessage, error) {
	encoded, found, err := reconciliationCacheGet(
		ctx, windsurfCachedRecordKey(dbPath, sessionID),
	)
	var record windsurfSessionRecord
	if err != nil {
		return nil, nil, err
	}
	if found {
		record = windsurfSessionRecord{SessionID: sessionID, Data: []byte(encoded)}
		retained := conservativeDecodedRetainedBytes(int64(len(encoded)))
		observeStreamingRetainedBytes(ctx, retained)
		defer observeStreamingRetainedBytes(ctx, -retained)
		observeReconciliationRetainedMember(ctx, AgentWindsurf, retained)
	} else {
		record, err = loadWindsurfSessionRecord(ctx, dbPath, sessionID)
	}
	if err != nil {
		return nil, nil, err
	}
	sess, msgs, err := parseVSCodeCopilotData(
		record.Data,
		virtualPath,
		project,
		machine,
		AgentWindsurf,
	)
	if err != nil {
		return nil, nil, err
	}
	if sess == nil {
		return nil, nil, nil
	}
	info, err := os.Stat(dbPath)
	if err != nil {
		return nil, nil, fmt.Errorf("stat %s: %w", dbPath, err)
	}
	combined := antigravityCLICombinedFileInfo(
		info,
		dbPath+"-wal",
		windsurfWorkspaceManifestPath(dbPath),
	)
	sess.Agent = AgentWindsurf
	sess.ID = "windsurf:" + strings.TrimPrefix(sess.ID, "windsurf:")
	sess.File = FileInfo{
		Path:  virtualPath,
		Size:  combined.Size(),
		Mtime: combined.ModTime().UnixNano(),
	}
	for i := range sess.UsageEvents {
		sess.UsageEvents[i].SessionID = sess.ID
		sess.UsageEvents[i].Source = string(AgentWindsurf)
	}
	return sess, msgs, nil
}

func loadWindsurfSessionRecord(
	ctx context.Context, dbPath, sessionID string,
) (windsurfSessionRecord, error) {
	var found windsurfSessionRecord
	errFound := errors.New("windsurf session found")
	err := forEachWindsurfSessionRecord(ctx, dbPath, func(record windsurfSessionRecord) error {
		if record.SessionID != sessionID {
			return nil
		}
		found = record
		return errFound
	})
	if errors.Is(err, errFound) {
		return found, nil
	}
	if err != nil {
		return windsurfSessionRecord{}, err
	}
	return windsurfSessionRecord{}, sql.ErrNoRows
}

func openWindsurfDB(dbPath string) (*sql.DB, error) {
	db, err := openSQLiteReadOnly(dbPath, sqliteReadOptions{busyTimeoutMS: 3000})
	if err != nil {
		return nil, fmt.Errorf("open windsurf db %s: %w", dbPath, err)
	}
	return db, nil
}

func windsurfRecordsFromValue(
	data []byte,
	fallbackSessionID string,
) ([]windsurfSessionRecord, error) {
	var session vscodeCopilotSession
	if err := json.Unmarshal(data, &session); err == nil &&
		len(session.Requests) > 0 {
		id := session.SessionID
		if id == "" {
			id = fallbackSessionID
			session.SessionID = id
			payload, err := json.Marshal(session)
			if err != nil {
				return nil, err
			}
			data = payload
		}
		return []windsurfSessionRecord{{
			SessionID: id,
			Data:      append([]byte(nil), data...),
		}}, nil
	}

	var chatData windsurfChatData
	if err := json.Unmarshal(data, &chatData); err != nil {
		return nil, fmt.Errorf("parse windsurf chatdata: %w", err)
	}
	records := make([]windsurfSessionRecord, 0, len(chatData.Tabs))
	for _, tab := range chatData.Tabs {
		session, ok := tab.toVSCodeSession()
		if !ok {
			continue
		}
		payload, err := json.Marshal(session)
		if err != nil {
			return nil, err
		}
		records = append(records, windsurfSessionRecord{
			SessionID: session.SessionID,
			Data:      payload,
		})
	}
	return records, nil
}

func windsurfFallbackSessionID(dbPath string) string {
	workspaceID := strings.TrimSpace(filepath.Base(filepath.Dir(dbPath)))
	if workspaceID == "" || workspaceID == "." || workspaceID == string(filepath.Separator) {
		hash := sha256.Sum256([]byte(filepath.ToSlash(dbPath)))
		return fmt.Sprintf("workspace-%x", hash[:8])
	}
	return "workspace-" + workspaceID
}

type windsurfChatData struct {
	Tabs []windsurfChatTab `json:"tabs"`
}

type windsurfChatTab struct {
	TabID     string               `json:"tabId"`
	ChatTitle string               `json:"chatTitle"`
	Bubbles   []windsurfChatBubble `json:"bubbles"`
}

type windsurfChatBubble struct {
	Type     windsurfBubbleType `json:"type"`
	Text     string             `json:"text"`
	RawText  string             `json:"rawText"`
	InitText string             `json:"initText"`
}

type windsurfBubbleType string

func (t *windsurfBubbleType) UnmarshalJSON(data []byte) error {
	var value string
	if err := json.Unmarshal(data, &value); err == nil {
		*t = windsurfBubbleType(value)
		return nil
	}
	number := jsontext.Value(data)
	if number.Kind() == jsontext.KindNumber {
		*t = windsurfBubbleType(number)
		return nil
	}
	*t = ""
	return nil
}

func (t windsurfChatTab) toVSCodeSession() (vscodeCopilotSession, bool) {
	id := strings.TrimSpace(t.TabID)
	if id == "" || len(t.Bubbles) == 0 {
		return vscodeCopilotSession{}, false
	}
	session := vscodeCopilotSession{
		Version:     1,
		SessionID:   id,
		CustomTitle: t.ChatTitle,
	}
	var current *vscodeCopilotRequest
	flush := func() {
		if current == nil {
			return
		}
		session.Requests = append(session.Requests, *current)
		current = nil
	}
	for i, bubble := range t.Bubbles {
		content := strings.TrimSpace(bubble.content())
		if content == "" {
			continue
		}
		if bubble.isAssistant() {
			if current == nil {
				current = &vscodeCopilotRequest{
					RequestID: fmt.Sprintf("%s-%d", id, i),
				}
			}
			current.Response = append(current.Response, windsurfResponseItem(content))
			continue
		}
		flush()
		current = &vscodeCopilotRequest{
			RequestID: fmt.Sprintf("%s-%d", id, i),
			Message: vscodeCopilotMessage{
				Text: content,
			},
		}
	}
	flush()
	return session, len(session.Requests) > 0
}

func (b windsurfChatBubble) content() string {
	for _, value := range []string{b.Text, b.RawText, b.InitText} {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func (b windsurfChatBubble) isAssistant() bool {
	switch strings.ToLower(strings.TrimSpace(string(b.Type))) {
	case "2", "ai", "assistant":
		return true
	default:
		return false
	}
}

func windsurfResponseItem(content string) jsontext.Value {
	data, _ := json.Marshal(map[string]string{"value": content})
	return data
}

func windsurfVirtualPath(dbPath, sessionID string) string {
	return dbPath + "#" + sessionID
}

func SplitWindsurfVirtualPath(path string) (string, string, bool) {
	return splitWindsurfVirtualPath(path)
}

func splitWindsurfVirtualPath(path string) (string, string, bool) {
	return ParseVirtualSourcePathForBase(path, windsurfStateDBName)
}

func WriteWindsurfSessionJSON(ctx context.Context, w io.Writer, dbPath, sessionID string) error {
	record, err := loadWindsurfSessionRecord(ctx, dbPath, sessionID)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf(
			"windsurf session %s not found in %s: %w",
			sessionID, dbPath, os.ErrNotExist,
		)
	}
	if err != nil {
		return err
	}
	_, err = w.Write(record.Data)
	return err
}

func WriteSanitizedWindsurfStateDB(ctx context.Context, dstPath, dbPath string) error {
	values, err := readWindsurfChatValues(ctx, dbPath)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
		return fmt.Errorf("create windsurf export dir: %w", err)
	}
	if err := os.Remove(dstPath); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("replace windsurf export db %s: %w", dstPath, err)
	}

	dst, err := sql.Open(
		"sqlite3",
		"file:"+sqliteURIPath(dstPath)+"?mode=rwc&_busy_timeout=3000",
	)
	if err != nil {
		return fmt.Errorf("open sanitized windsurf db %s: %w", dstPath, err)
	}
	complete := false
	defer func() {
		_ = dst.Close()
		if !complete {
			_ = os.Remove(dstPath)
		}
	}()

	if _, err := dst.ExecContext(ctx, `PRAGMA journal_mode=DELETE`); err != nil {
		return fmt.Errorf("configure sanitized windsurf db: %w", err)
	}
	if _, err := dst.ExecContext(ctx, `CREATE TABLE ItemTable (key TEXT PRIMARY KEY, value TEXT)`); err != nil {
		return fmt.Errorf("create sanitized windsurf ItemTable: %w", err)
	}
	tx, err := dst.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin sanitized windsurf export: %w", err)
	}
	stmt, err := tx.PrepareContext(ctx, `INSERT INTO ItemTable (key, value) VALUES (?, ?)`)
	if err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("prepare sanitized windsurf export: %w", err)
	}
	defer stmt.Close()
	for _, value := range values {
		if _, err := stmt.ExecContext(ctx, value.Key, value.Value); err != nil {
			_ = stmt.Close()
			_ = tx.Rollback()
			return fmt.Errorf("write sanitized windsurf chat key: %w", err)
		}
	}
	if err := stmt.Close(); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("close sanitized windsurf export: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit sanitized windsurf export: %w", err)
	}
	if err := dst.Close(); err != nil {
		return fmt.Errorf("close sanitized windsurf db: %w", err)
	}
	complete = true
	return nil
}

func windsurfWorkspaceManifestPath(dbPath string) string {
	return filepath.Join(filepath.Dir(dbPath), "workspace.json")
}

func windsurfWorkspaceProject(dbPath string) string {
	project := readVSCodeWorkspaceManifest(filepath.Dir(dbPath))
	if project == "" {
		return "unknown"
	}
	return project
}

func windsurfProviderCapabilities() Capabilities {
	return Capabilities{
		Source: SourceCapabilities{
			DiscoverSources:       CapabilitySupported,
			StreamingDiscovery:    CapabilitySupported,
			WatchSources:          CapabilitySupported,
			ClassifyChangedPath:   CapabilitySupported,
			StoredSourceHints:     CapabilitySupported,
			FindSource:            CapabilitySupported,
			CompositeFingerprint:  CapabilitySupported,
			IncrementalAppend:     CapabilityNotApplicable,
			MultiSessionSource:    CapabilityNotApplicable,
			SharedContainerSource: CapabilitySupported,
			PerSessionErrors:      CapabilityNotApplicable,
			ExcludedSessions:      CapabilityNotApplicable,
			ForceReplaceOnParse:   CapabilitySupported,
		},
		Content: ContentCapabilities{
			FirstMessage:         CapabilitySupported,
			SessionName:          CapabilitySupported,
			ToolCalls:            CapabilitySupported,
			ToolResults:          CapabilitySupported,
			Thinking:             CapabilitySupported,
			AggregateUsageEvents: CapabilitySupported,
			Model:                CapabilitySupported,
		},
		Sync: ProviderSyncSemantics{
			FingerprintHashInCacheKey:           true,
			FingerprintHashRequiredForFreshness: true,
		},
	}
}
