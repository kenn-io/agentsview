package windsurf

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	_ "github.com/mattn/go-sqlite3"
	"go.kenn.io/agentsview/internal/jsonutil"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/sourceset"
	"go.kenn.io/agentsview/internal/parser/vscode"
	"go.kenn.io/agentsview/internal/stringutil"
)

const (

	// WindsurfStateDBName is the shared SQLite store used by Windsurf workspace chat.
	WindsurfStateDBName = parser.WindsurfStateDBName
)

var windsurfChatDataKeys = []string{
	"workbench.panel.aichat.view.aichat.chatdata",
	"aiChat.chatdata",
}

var _ parser.Provider = (*windsurfProvider)(nil)

type windsurfProviderFactory struct {
	def parser.AgentDef
}

func NewProviderFactory(def parser.AgentDef) parser.ProviderFactory {
	return windsurfProviderFactory{def: parser.CloneAgentDef(def)}
}

func (f windsurfProviderFactory) Definition() parser.AgentDef {
	return parser.CloneAgentDef(f.def)
}

func (f windsurfProviderFactory) Capabilities() parser.Capabilities {
	return WindsurfProviderCapabilities()
}

func (f windsurfProviderFactory) NewProvider(cfg parser.ProviderConfig) parser.Provider {
	cfg = cfg.Clone()
	return &windsurfProvider{
		Def:     parser.CloneAgentDef(f.def),
		Caps:    WindsurfProviderCapabilities(),
		Config:  cfg,
		sources: newWindsurfSourceSet(cfg.Roots),
	}
}

type windsurfProvider struct {
	parser.ProviderBase
	sources windsurfSourceSet
}

func (p *windsurfProvider) Discover(ctx context.Context) ([]parser.SourceRef, error) {
	return p.sources.Discover(ctx)
}

func (p *windsurfProvider) DiscoverEach(ctx context.Context, yield func(parser.SourceRef) error) error {
	return p.sources.DiscoverEach(ctx, yield)
}

func (p *windsurfProvider) WatchPlan(ctx context.Context) (parser.WatchPlan, error) {
	return p.sources.WatchPlan(ctx)
}

func (p *windsurfProvider) SourcesForChangedPath(
	ctx context.Context,
	req parser.ChangedPathRequest,
) ([]parser.SourceRef, error) {
	return p.sources.SourcesForChangedPath(ctx, req)
}

func (p *windsurfProvider) StoredSourceHintScopes(
	req parser.ChangedPathRequest,
) []parser.StoredSourceHintScope {
	return p.sources.StoredSourceHintScopes(req)
}

func (p *windsurfProvider) SourceForReconciliation(
	ctx context.Context, path, project string,
) (parser.SourceRef, bool, error) {
	return p.sources.SourceForReconciliation(ctx, path, project)
}

func (p *windsurfProvider) FindSource(
	ctx context.Context,
	req parser.FindSourceRequest,
) (parser.SourceRef, bool, error) {
	req = parser.ProviderFindRequestWithRawSessionID(p.Def, req)
	return p.sources.FindSource(ctx, req)
}

func (p *windsurfProvider) Fingerprint(
	ctx context.Context,
	source parser.SourceRef,
) (parser.SourceFingerprint, error) {
	return p.sources.Fingerprint(ctx, source)
}

func (p *windsurfProvider) Parse(
	ctx context.Context,
	req parser.ParseRequest,
) (parser.ParseOutcome, error) {
	if err := ctx.Err(); err != nil {
		return parser.ParseOutcome{}, err
	}
	src, ok := p.sources.sourceFromRef(req.Source)
	if !ok {
		return parser.ParseOutcome{}, errors.New("windsurf source path unavailable")
	}
	if _, err := os.Stat(src.DBPath); err != nil {
		if os.IsNotExist(err) {
			return parser.ParseOutcome{
				ResultSetComplete: true,
				SkipReason:        parser.SkipNoSession,
			}, nil
		}
		return parser.ParseOutcome{}, fmt.Errorf("stat %s: %w", src.DBPath, err)
	}
	machine := parser.FirstNonEmptyJSONLString(req.Machine, p.Config.Machine)
	sess, msgs, err := parseWindsurfSessionContext(
		ctx, src.DBPath, src.SessionID, src.Project, machine, src.VirtualPath,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return parser.ParseOutcome{
			ResultSetComplete: true,
			ForceReplace:      true,
			SkipReason:        parser.SkipNoSession,
		}, nil
	}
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
	return windsurfSourceSet{roots: sourceset.CleanJSONLRoots(roots)}
}

func (s windsurfSourceSet) Discover(ctx context.Context) ([]parser.SourceRef, error) {
	var sources []parser.SourceRef
	seen := make(map[string]struct{})
	var discoveryErr error
	for _, root := range s.roots {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		dbs := s.workspaceDBs(root)
		for _, db := range dbs {
			records, err := listWindsurfSessionRecords(ctx, db.DBPath)
			if err != nil {
				if errors.Is(err, jsonutil.ErrInvalidStrictString) {
					discoveryErr = errors.Join(
						discoveryErr,
						parser.IncompleteDiscoveryError(
							parser.AgentWindsurf,
							fmt.Sprintf("damaged windsurf chat record in %s", db.DBPath),
							err,
						),
					)
				} else {
					return nil, err
				}
			}
			for _, record := range records {
				ref := s.newSourceRef(root, db.DBPath, record.SessionID, db.Project)
				ref.DiscoveryMTimeNS = db.MTimeNS
				parser.AddJSONLSource(ref, &sources, seen)
			}
		}
	}
	parser.SortJSONLSources(sources)
	return sources, discoveryErr
}

func (s windsurfSourceSet) DiscoverEach(ctx context.Context, yield func(parser.SourceRef) error) error {
	var discoveryErr error
	for _, root := range s.roots {
		if err := ctx.Err(); err != nil {
			return err
		}
		workspaceRoot := windsurfWorkspaceRoot(root)
		if err := parser.StreamDirectoryEntries(ctx, workspaceRoot, func(entry os.DirEntry) error {
			if !entry.IsDir() {
				return nil
			}
			dbPath := filepath.Join(workspaceRoot, entry.Name(), parser.WindsurfStateDBName)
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
			manifestPath := WindsurfWorkspaceManifestPath(dbPath)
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
			parser.ObserveStreamingRetainedBytes(ctx, manifestRetained)
			defer parser.ObserveStreamingRetainedBytes(ctx, -manifestRetained)
			var manifestInfo os.FileInfo
			if manifestExists {
				manifestInfo, err = os.Stat(manifestPath)
				if err != nil {
					return err
				}
			}
			ids, err := parser.NewDiscoveryDiskMapForContext(ctx)
			if err != nil {
				return err
			}
			recordErr := forEachWindsurfSessionRecord(ctx, dbPath, func(record windsurfSessionRecord) error {
				inserted, err := ids.PutIfAbsent(ctx, record.SessionID, record.SessionID)
				if err != nil {
					return err
				}
				if !inserted {
					return nil
				}
				if err := parser.ReconciliationCachePut(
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
				encoded, err := jsonutil.Marshal(parser.SourceFingerprint{
					Size: int64(len(record.Data) + len(manifest)), MTimeNS: mtime,
					Hash: hex.EncodeToString(h.Sum(nil)),
				})
				if err != nil {
					return err
				}
				if err := parser.ReconciliationCachePut(
					ctx, windsurfCachedFingerprintKey(dbPath, record.SessionID), string(encoded),
				); err != nil {
					return err
				}
				return nil
			})
			var yieldErr error
			if recordErr == nil || errors.Is(recordErr, jsonutil.ErrInvalidStrictString) {
				yieldErr = ids.ForEach(ctx, func(id, _ string) error {
					ref := s.newSourceRef(root, dbPath, id, project)
					ref.DiscoveryMTimeNS = info.ModTime().UnixNano()
					return yield(ref)
				})
			}
			closeErr := ids.Close()
			if yieldErr != nil || closeErr != nil {
				return errors.Join(yieldErr, closeErr)
			}
			if recordErr != nil {
				if errors.Is(recordErr, jsonutil.ErrInvalidStrictString) {
					discoveryErr = errors.Join(
						discoveryErr,
						parser.IncompleteDiscoveryError(
							parser.AgentWindsurf,
							fmt.Sprintf("damaged windsurf chat record in %s", dbPath),
							recordErr,
						),
					)
					return nil
				}
				return recordErr
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return discoveryErr
}

func (s windsurfSourceSet) WatchPlan(context.Context) (parser.WatchPlan, error) {
	roots := make([]parser.WatchRoot, 0, len(s.roots))
	for _, root := range s.roots {
		workspace := windsurfWorkspaceRoot(root)
		roots = append(roots, parser.WatchRoot{
			Path:         workspace,
			Recursive:    true,
			IncludeGlobs: []string{parser.WindsurfStateDBName, parser.WindsurfStateDBName + "-wal", "workspace.json"},
			DebounceKey:  string(parser.AgentWindsurf) + ":workspace:" + workspace,
		})
	}
	return parser.WatchPlan{Roots: roots}, nil
}

func (s windsurfSourceSet) SourcesForChangedPath(
	ctx context.Context,
	req parser.ChangedPathRequest,
) ([]parser.SourceRef, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	for _, root := range s.roots {
		if ref, ok := s.sourceRef(root, req.Path); ok {
			src := ref.Opaque.(windsurfSource)
			exists, err := windsurfDBHasSession(ctx, src.DBPath, src.SessionID)
			if err != nil {
				return nil, err
			}
			if exists {
				return []parser.SourceRef{ref}, nil
			}
			return nil, nil
		}
		dbPath, ok := s.dbPathForEvent(root, req)
		if !ok {
			continue
		}
		if _, err := os.Stat(dbPath); err != nil {
			if os.IsNotExist(err) {
				return nil, nil
			}
			return nil, fmt.Errorf("stat %s: %w", dbPath, err)
		}
		sources, err := s.sourcesForDB(ctx, root, dbPath)
		var discoveryErr error
		if err != nil {
			if errors.Is(err, jsonutil.ErrInvalidStrictString) {
				discoveryErr = parser.IncompleteDiscoveryError(
					parser.AgentWindsurf,
					fmt.Sprintf("damaged windsurf chat record in %s", dbPath),
					err,
				)
			} else {
				return nil, err
			}
		}
		seen := make(map[string]struct{}, len(sources))
		for _, ref := range sources {
			seen[ref.DisplayPath] = struct{}{}
		}
		for _, path := range req.StoredSourcePaths {
			ref, ok := s.sourceRef(root, path)
			if !ok {
				continue
			}
			src := ref.Opaque.(windsurfSource)
			if parser.SamePath(src.DBPath, dbPath) {
				parser.AddJSONLSource(ref, &sources, seen)
			}
		}
		parser.SortJSONLSources(sources)
		return sources, discoveryErr
	}
	return nil, nil
}

func (s windsurfSourceSet) StoredSourceHintScopes(
	req parser.ChangedPathRequest,
) []parser.StoredSourceHintScope {
	for _, root := range s.roots {
		if ref, ok := s.sourceRef(root, req.Path); ok {
			return []parser.StoredSourceHintScope{{Path: ref.DisplayPath}}
		}
		if dbPath, ok := s.dbPathForEvent(root, req); ok {
			return []parser.StoredSourceHintScope{{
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
) (parser.SourceRef, bool, error) {
	if err := ctx.Err(); err != nil {
		return parser.SourceRef{}, false, err
	}
	for _, root := range s.roots {
		dbPath, sessionID, ok := s.splitMemberPath(root, path)
		if !ok {
			continue
		}
		// Discovery already read the workspace manifest. Reading it again here
		// would parse it once for every member.
		if project == "" {
			project = windsurfWorkspaceProject(dbPath)
		}
		return s.newSourceRef(root, dbPath, sessionID, project), true, nil
	}
	return parser.SourceRef{}, false, nil
}

func (s windsurfSourceSet) FindSource(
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
				return parser.SourceRef{}, false, err
			}
			if exists {
				return ref, true, nil
			}
		}
	}
	if req.RawSessionID == "" {
		return parser.SourceRef{}, false, nil
	}
	for _, root := range s.roots {
		for _, db := range s.workspaceDBs(root) {
			exists, err := windsurfDBHasSession(ctx, db.DBPath, req.RawSessionID)
			if err != nil {
				return parser.SourceRef{}, false, err
			}
			if exists {
				return s.newSourceRef(root, db.DBPath, req.RawSessionID, db.Project), true, nil
			}
		}
	}
	return parser.SourceRef{}, false, nil
}

func (s windsurfSourceSet) Fingerprint(
	ctx context.Context,
	source parser.SourceRef,
) (parser.SourceFingerprint, error) {
	if err := ctx.Err(); err != nil {
		return parser.SourceFingerprint{}, err
	}
	src, ok := s.sourceFromRef(source)
	if !ok {
		return parser.SourceFingerprint{}, errors.New("windsurf source path unavailable")
	}
	info, err := os.Stat(src.DBPath)
	if err != nil {
		if os.IsNotExist(err) {
			return parser.SourceFingerprint{
				Key: parser.FirstNonEmptyJSONLString(
					source.FingerprintKey,
					source.Key,
					src.VirtualPath,
				),
			}, nil
		}
		return parser.SourceFingerprint{}, fmt.Errorf("stat %s: %w", src.DBPath, err)
	}
	if encoded, found, err := parser.ReconciliationCacheGet(
		ctx, windsurfCachedFingerprintKey(src.DBPath, src.SessionID),
	); err != nil {
		return parser.SourceFingerprint{}, err
	} else if found {
		var fingerprint parser.SourceFingerprint
		if err := jsonutil.Unmarshal([]byte(encoded), &fingerprint); err != nil {
			return parser.SourceFingerprint{}, fmt.Errorf("decode cached windsurf fingerprint: %w", err)
		}
		fingerprint.Key = parser.FirstNonEmptyJSONLString(
			source.FingerprintKey, source.Key, src.VirtualPath,
		)
		return fingerprint, nil
	}
	workspacePath := WindsurfWorkspaceManifestPath(src.DBPath)
	record, err := loadWindsurfSessionRecord(ctx, src.DBPath, src.SessionID)
	if errors.Is(err, sql.ErrNoRows) {
		return parser.SourceFingerprint{Key: source.FingerprintKey}, nil
	}
	if err != nil {
		return parser.SourceFingerprint{}, err
	}
	h := sha256.New()
	_, _ = h.Write(record.Data)
	size := int64(len(record.Data))
	mtime := info.ModTime().UnixNano()
	if parser.IsRegularFile(workspacePath) {
		manifestInfo, err := os.Stat(workspacePath)
		if err != nil {
			return parser.SourceFingerprint{}, err
		}
		manifest, err := os.Open(workspacePath)
		if err != nil {
			return parser.SourceFingerprint{}, err
		}
		_, copyErr := io.Copy(h, manifest)
		closeErr := manifest.Close()
		if copyErr != nil {
			return parser.SourceFingerprint{}, copyErr
		}
		if closeErr != nil {
			return parser.SourceFingerprint{}, closeErr
		}
		size += manifestInfo.Size()
		mtime = max(mtime, manifestInfo.ModTime().UnixNano())
	}
	return parser.SourceFingerprint{
		Key:     parser.FirstNonEmptyJSONLString(source.FingerprintKey, source.Key, src.VirtualPath),
		Size:    size,
		MTimeNS: mtime,
		Hash:    hex.EncodeToString(h.Sum(nil)),
	}, nil
}

func (s windsurfSourceSet) sourceFromRef(source parser.SourceRef) (windsurfSource, bool) {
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

func (s windsurfSourceSet) sourceRef(root, virtualPath string) (parser.SourceRef, bool) {
	dbPath, sessionID, ok := s.splitMemberPath(root, virtualPath)
	if !ok {
		return parser.SourceRef{}, false
	}
	return s.newSourceRef(
		root,
		dbPath,
		sessionID,
		windsurfWorkspaceProject(dbPath),
	), true
}

// splitMemberPath splits a virtual member path whose database is under root.
func (s windsurfSourceSet) splitMemberPath(
	root, virtualPath string,
) (dbPath, sessionID string, ok bool) {
	dbPath, sessionID, ok = parser.SplitWindsurfVirtualPath(virtualPath)
	if !ok || sessionID == "" || !s.dbBelongsToRoot(root, dbPath) {
		return "", "", false
	}
	return dbPath, sessionID, true
}

func (s windsurfSourceSet) newSourceRef(
	root, dbPath, sessionID, project string,
) parser.SourceRef {
	virtualPath := windsurfVirtualPath(dbPath, sessionID)
	return parser.SourceRef{
		Provider:       parser.AgentWindsurf,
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

func (s windsurfSourceSet) sourcesForDB(ctx context.Context, root, dbPath string) ([]parser.SourceRef, error) {
	records, err := listWindsurfSessionRecords(ctx, dbPath)
	if err != nil && !errors.Is(err, jsonutil.ErrInvalidStrictString) {
		return nil, err
	}
	project := windsurfWorkspaceProject(dbPath)
	sources := make([]parser.SourceRef, 0, len(records))
	seen := make(map[string]struct{}, len(records))
	for _, record := range records {
		parser.AddJSONLSource(
			s.newSourceRef(root, dbPath, record.SessionID, project),
			&sources,
			seen,
		)
	}
	return sources, err
}

func (s windsurfSourceSet) dbPathForEvent(
	root string,
	req parser.ChangedPathRequest,
) (string, bool) {
	if req.WatchRoot != "" {
		want := windsurfWorkspaceRoot(root)
		if !parser.SamePath(req.WatchRoot, want) {
			return "", false
		}
	}
	workspaceRoot := windsurfWorkspaceRoot(root)
	path := filepath.Clean(req.Path)
	rel, ok := parser.RelUnder(workspaceRoot, path)
	if !ok {
		return "", false
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	if len(parts) != 2 {
		return "", false
	}
	switch parts[1] {
	case parser.WindsurfStateDBName, parser.WindsurfStateDBName + "-wal", "workspace.json":
		return filepath.Join(workspaceRoot, parts[0], parser.WindsurfStateDBName), true
	default:
		return "", false
	}
}

func (s windsurfSourceSet) dbBelongsToRoot(root, dbPath string) bool {
	workspaceRoot := windsurfWorkspaceRoot(root)
	rel, ok := parser.RelUnder(workspaceRoot, filepath.Clean(dbPath))
	if !ok {
		return false
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	return len(parts) == 2 && parts[1] == parser.WindsurfStateDBName
}

type windsurfWorkspaceDB struct {
	DBPath  string
	Project string
	MTimeNS int64
}

func (s windsurfSourceSet) workspaceDBs(root string) []windsurfWorkspaceDB {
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
		dbPath := filepath.Join(workspaceRoot, entry.Name(), parser.WindsurfStateDBName)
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
	var firstStrictErr error
	for _, value := range values {
		next, err := windsurfRecordsFromValue(
			[]byte(value.Value),
			windsurfFallbackSessionID(dbPath),
		)
		if err != nil {
			if errors.Is(err, jsonutil.ErrInvalidStrictString) {
				if firstStrictErr == nil {
					firstStrictErr = err
				}
			} else {
				return nil, err
			}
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
	return records, firstStrictErr
}

func readWindsurfChatValues(ctx context.Context, dbPath string) ([]windsurfChatValue, error) {
	if _, err := os.Stat(dbPath); os.IsNotExist(err) {
		return nil, nil
	}
	db, err := OpenWindsurfDB(dbPath)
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
	parser.ObserveSharedContainerScan(ctx)
	if _, err := os.Stat(dbPath); os.IsNotExist(err) {
		return nil
	}
	db, err := OpenWindsurfDB(dbPath)
	if err != nil {
		return err
	}
	defer db.Close()
	var firstStrictErr error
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
			if errors.Is(err, jsonutil.ErrInvalidStrictString) {
				if firstStrictErr == nil {
					firstStrictErr = err
				}
				continue
			}
			return err
		}
	}
	return firstStrictErr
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
	parser.ObserveStreamingRetainedBytes(reader.ctx, int64(len(chunk)))
	n := copy(p, chunk)
	parser.ObserveStreamingRetainedBytes(reader.ctx, -int64(len(chunk)))
	reader.offset += int64(n)
	return n, nil
}

func forEachWindsurfRecordFromReader(
	ctx context.Context, reader io.Reader, fallbackSessionID string,
	yield func(windsurfSessionRecord) error,
) error {
	dec := jsonutil.NewDecoder(reader)
	delim, err := dec.ReadToken()
	if err != nil {
		return fmt.Errorf("parse windsurf chatdata: %w", err)
	}
	if delim.Kind() != jsontext.KindBeginObject {
		return errors.New("parse windsurf chatdata: expected object")
	}
	var session vscode.VSCodeCopilotSession
	hasRequests := false
	seen := make(map[string]struct{})
	var firstStrictErr error
	for dec.PeekKind() != jsontext.KindEndObject {
		rawKey, err := dec.ReadValue()
		if err != nil {
			return err
		}
		preserved, ok := jsonutil.UnescapeJSONStringPreservingInvalid(rawKey)
		if !ok {
			return errors.New("parse windsurf chatdata: invalid key")
		}
		if _, dup := seen[preserved]; dup {
			return fmt.Errorf("parse windsurf chatdata: duplicate member %q", preserved)
		}
		seen[preserved] = struct{}{}
		var name string
		if err := jsonutil.Unmarshal(rawKey, &name); err != nil {
			return err
		}
		switch name {
		case "version":
			err = jsonutil.UnmarshalDecode(dec, &session.Version)
		case "sessionId":
			err = jsonutil.UnmarshalDecode(dec, &session.SessionID)
		case "creationDate":
			err = jsonutil.UnmarshalDecode(dec, &session.CreationDate)
		case "lastMessageDate":
			err = jsonutil.UnmarshalDecode(dec, &session.LastMessageDate)
		case "customTitle":
			err = jsonutil.UnmarshalDecode(dec, &session.CustomTitle)
		case "requests":
			hasRequests = true
			err = jsonutil.UnmarshalDecode(dec, &session.Requests)
		case "tabs":
			err = decodeWindsurfTabs(ctx, dec, yield)
		default:
			if err := parser.SkipJSONValue(dec); err != nil {
				return err
			}
		}
		if err != nil {
			if name == "tabs" && errors.Is(err, jsonutil.ErrInvalidStrictString) {
				if firstStrictErr == nil {
					firstStrictErr = fmt.Errorf("parse windsurf chatdata %s: %w", name, err)
				}
				continue
			}
			return fmt.Errorf("parse windsurf chatdata %s: %w", name, err)
		}
	}
	if _, err := dec.ReadToken(); err != nil {
		return err
	}
	if !hasRequests || len(session.Requests) == 0 {
		return firstStrictErr
	}
	if err := vscode.ValidateVSCodeCopilotResponseIDs(session.Requests); err != nil {
		return fmt.Errorf("parse windsurf chatdata response: %w", err)
	}
	if session.SessionID == "" {
		session.SessionID = jsonutil.StrictString(fallbackSessionID)
	}
	payload, err := jsonutil.Marshal(session)
	if err != nil {
		return err
	}
	parser.ObserveStreamingDiscoveryBuffer(ctx, 1)
	parser.ObserveStreamingRetainedBytes(ctx, int64(len(payload)))
	defer parser.ObserveStreamingRetainedBytes(ctx, -int64(len(payload)))
	if err := yield(windsurfSessionRecord{SessionID: string(session.SessionID), Data: payload}); err != nil {
		return err
	}
	return firstStrictErr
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
	var firstStrictErr error
	defer func() { parser.ObserveStreamingRetainedBytes(ctx, -decoderRetained) }()
	for dec.PeekKind() != jsontext.KindEndArray {
		if err := ctx.Err(); err != nil {
			return err
		}
		start := dec.InputOffset()
		rawTab, err := dec.ReadValue()
		if err != nil {
			return fmt.Errorf("parse windsurf chat tab: %w", err)
		}
		encodedBytes := dec.InputOffset() - start
		if encodedBytes > decoderRetained {
			parser.ObserveStreamingRetainedBytes(ctx, encodedBytes-decoderRetained)
			decoderRetained = encodedBytes
		}
		var tab windsurfChatTab
		if err := jsonutil.Unmarshal(rawTab, &tab); err != nil {
			if errors.Is(err, jsonutil.ErrInvalidStrictString) {
				if firstStrictErr == nil {
					firstStrictErr = fmt.Errorf("parse windsurf chat tab: %w", err)
				}
				continue
			}
			return fmt.Errorf("parse windsurf chat tab: %w", err)
		}
		decodedRetained := parser.ConservativeDecodedRetainedBytes(encodedBytes)
		parser.ObserveStreamingRetainedBytes(ctx, decodedRetained)
		session, ok := tab.toVSCodeSession()
		if !ok {
			parser.ObserveStreamingRetainedBytes(ctx, -decodedRetained)
			continue
		}
		payload, err := jsonutil.Marshal(session)
		if err != nil {
			parser.ObserveStreamingRetainedBytes(ctx, -decodedRetained)
			return err
		}
		parser.ObserveStreamingDiscoveryBuffer(ctx, 1)
		parser.ObserveStreamingRetainedBytes(ctx, int64(len(payload)))
		if err := yield(windsurfSessionRecord{SessionID: string(session.SessionID), Data: payload}); err != nil {
			parser.ObserveStreamingRetainedBytes(ctx, -int64(len(payload)))
			parser.ObserveStreamingRetainedBytes(ctx, -decodedRetained)
			return err
		}
		parser.ObserveStreamingRetainedBytes(ctx, -int64(len(payload)))
		parser.ObserveStreamingRetainedBytes(ctx, -decodedRetained)
	}
	if _, err := dec.ReadToken(); err != nil {
		return err
	}
	return firstStrictErr
}

func windsurfDBHasSession(ctx context.Context, dbPath, sessionID string) (bool, error) {
	_, err := loadWindsurfSessionRecord(ctx, dbPath, sessionID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func windsurfCachedRecordKey(dbPath, sessionID string) string {
	return "windsurf:record:" + parser.VirtualSourcePath(filepath.Clean(dbPath), sessionID)
}

func windsurfCachedFingerprintKey(dbPath, sessionID string) string {
	return "windsurf:fingerprint:" + parser.VirtualSourcePath(filepath.Clean(dbPath), sessionID)
}

func parseWindsurfSessionContext(
	ctx context.Context, dbPath, sessionID, project, machine, virtualPath string,
) (*parser.ParsedSession, []parser.ParsedMessage, error) {
	encoded, found, err := parser.ReconciliationCacheGet(
		ctx, windsurfCachedRecordKey(dbPath, sessionID),
	)
	var record windsurfSessionRecord
	if err != nil {
		return nil, nil, err
	}
	if found {
		record = windsurfSessionRecord{SessionID: sessionID, Data: []byte(encoded)}
		retained := parser.ConservativeDecodedRetainedBytes(int64(len(encoded)))
		parser.ObserveStreamingRetainedBytes(ctx, retained)
		defer parser.ObserveStreamingRetainedBytes(ctx, -retained)
		parser.ObserveReconciliationRetainedMember(ctx, parser.AgentWindsurf, retained)
	} else {
		record, err = loadWindsurfSessionRecord(ctx, dbPath, sessionID)
	}
	if err != nil {
		return nil, nil, err
	}
	sess, msgs, err := vscode.ParseVSCodeCopilotData(
		record.Data,
		virtualPath,
		project,
		machine,
		parser.AgentWindsurf,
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
	combined := parser.AntigravityCLICombinedFileInfo(
		info,
		dbPath+"-wal",
		WindsurfWorkspaceManifestPath(dbPath),
	)
	sess.Agent = parser.AgentWindsurf
	sess.ID = "windsurf:" + strings.TrimPrefix(sess.ID, "windsurf:")
	sess.File = parser.FileInfo{
		Path:  virtualPath,
		Size:  combined.Size(),
		Mtime: combined.ModTime().UnixNano(),
	}
	for i := range sess.UsageEvents {
		sess.UsageEvents[i].SessionID = sess.ID
		sess.UsageEvents[i].Source = string(parser.AgentWindsurf)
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

func OpenWindsurfDB(dbPath string) (*sql.DB, error) {
	db, err := parser.OpenSQLite(dbPath, parser.SqliteReadOptions{BusyTimeoutMS: 3000})
	if err != nil {
		return nil, fmt.Errorf("open windsurf db %s: %w", dbPath, err)
	}
	return db, nil
}

func windsurfRecordsFromValue(
	data []byte,
	fallbackSessionID string,
) ([]windsurfSessionRecord, error) {
	var session vscode.VSCodeCopilotSession
	if err := jsonutil.Unmarshal(data, &session); errors.Is(err, jsonutil.ErrInvalidStrictString) {
		return nil, fmt.Errorf("parse windsurf chatdata: %w", err)
	} else if err == nil && len(session.Requests) > 0 {
		if err := vscode.ValidateVSCodeCopilotResponseIDs(session.Requests); err != nil {
			return nil, fmt.Errorf("parse windsurf chatdata response: %w", err)
		}
		id := string(session.SessionID)
		if id == "" {
			id = fallbackSessionID
			session.SessionID = jsonutil.StrictString(id)
			payload, err := jsonutil.Marshal(session)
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

	var rawChatData struct {
		Tabs []jsontext.Value `json:"tabs"`
	}
	if err := jsonutil.Unmarshal(data, &rawChatData); err != nil {
		return nil, fmt.Errorf("parse windsurf chatdata: %w", err)
	}
	records := make([]windsurfSessionRecord, 0, len(rawChatData.Tabs))
	var firstStrictErr error
	for _, rawTab := range rawChatData.Tabs {
		var tab windsurfChatTab
		if err := jsonutil.Unmarshal(rawTab, &tab); err != nil {
			if errors.Is(err, jsonutil.ErrInvalidStrictString) {
				if firstStrictErr == nil {
					firstStrictErr = fmt.Errorf("parse windsurf chat tab: %w", err)
				}
				continue
			}
			return nil, fmt.Errorf("parse windsurf chat tab: %w", err)
		}
		session, ok := tab.toVSCodeSession()
		if !ok {
			continue
		}
		payload, err := jsonutil.Marshal(session)
		if err != nil {
			return nil, err
		}
		records = append(records, windsurfSessionRecord{
			SessionID: string(session.SessionID),
			Data:      payload,
		})
	}
	return records, firstStrictErr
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
	TabID     jsonutil.StrictString `json:"tabId"`
	ChatTitle string                `json:"chatTitle"`
	Bubbles   []windsurfChatBubble  `json:"bubbles"`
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
	if err := jsonutil.Unmarshal(data, &value); err == nil {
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

func (t windsurfChatTab) toVSCodeSession() (vscode.VSCodeCopilotSession, bool) {
	id := strings.TrimSpace(string(t.TabID))
	if id == "" || len(t.Bubbles) == 0 {
		return vscode.VSCodeCopilotSession{}, false
	}
	session := vscode.VSCodeCopilotSession{
		Version:     1,
		SessionID:   jsonutil.StrictString(id),
		CustomTitle: t.ChatTitle,
	}
	var current *vscode.VSCodeCopilotRequest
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
				current = &vscode.VSCodeCopilotRequest{
					RequestID: vscode.VSCodeRequestID{Value: fmt.Sprintf("%s-%d", id, i)},
				}
			}
			current.Response = append(current.Response, windsurfResponseItem(content))
			continue
		}
		flush()
		current = &vscode.VSCodeCopilotRequest{
			RequestID: vscode.VSCodeRequestID{Value: fmt.Sprintf("%s-%d", id, i)},
			Message: vscode.VSCodeCopilotMessage{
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
	return jsontext.Value(stringutil.JSONObject([2]string{"value", content}))
}

func windsurfVirtualPath(dbPath, sessionID string) string {
	return dbPath + "#" + sessionID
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
		"file:"+parser.SqliteURIPath(dstPath)+"?mode=rwc&_busy_timeout=3000",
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

func WindsurfWorkspaceManifestPath(dbPath string) string {
	return filepath.Join(filepath.Dir(dbPath), "workspace.json")
}

func windsurfWorkspaceProject(dbPath string) string {
	project := vscode.WorkspaceManifestReader(filepath.Dir(dbPath))
	if project == "" {
		return "unknown"
	}
	return project
}

func WindsurfProviderCapabilities() parser.Capabilities {
	return parser.Capabilities{
		Source: parser.SourceCapabilities{
			DiscoverSources:       parser.CapabilitySupported,
			StreamingDiscovery:    parser.CapabilitySupported,
			WatchSources:          parser.CapabilitySupported,
			ClassifyChangedPath:   parser.CapabilitySupported,
			StoredSourceHints:     parser.CapabilitySupported,
			FindSource:            parser.CapabilitySupported,
			CompositeFingerprint:  parser.CapabilitySupported,
			IncrementalAppend:     parser.CapabilityNotApplicable,
			MultiSessionSource:    parser.CapabilityNotApplicable,
			SharedContainerSource: parser.CapabilitySupported,
			PerSessionErrors:      parser.CapabilityNotApplicable,
			ExcludedSessions:      parser.CapabilityNotApplicable,
			ForceReplaceOnParse:   parser.CapabilitySupported,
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
		Sync: parser.ProviderSyncSemantics{
			FingerprintHashInCacheKey:           true,
			FingerprintHashRequiredForFreshness: true,
			PartialDiscovery:                    true,
		},
	}
}
