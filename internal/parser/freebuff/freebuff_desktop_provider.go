package freebuff

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/sourceset"
)

type freebuffDesktopProviderFactory struct {
	def     parser.AgentDef
	tracker *sourceset.SqliteChangeTracker
}

func NewProviderFactory(def parser.AgentDef) parser.ProviderFactory {
	return &freebuffDesktopProviderFactory{
		def: parser.CloneAgentDef(def),
		tracker: &sourceset.SqliteChangeTracker{
			Agent:  parser.AgentFreebuffDesktop,
			Open:   openFreebuffDesktopDB,
			Schema: freebuffDesktopCursorSchema,
		},
	}
}

func (f *freebuffDesktopProviderFactory) Definition() parser.AgentDef {
	return parser.CloneAgentDef(f.def)
}

func (f *freebuffDesktopProviderFactory) Capabilities() parser.Capabilities {
	return sourceset.WithDBBackedRawCapture(freebuffDesktopProviderCapabilities())
}

func (f *freebuffDesktopProviderFactory) NewProvider(cfg parser.ProviderConfig) parser.Provider {
	cfg = cfg.Clone()
	originalRoots := append([]string(nil), cfg.Roots...)
	expandedRoots, configuredRoot := normalizeFreebuffDesktopRoots(cfg.Roots)
	cfg.Roots = expandedRoots

	spec := freebuffDesktopProviderSpec(cfg.StableSourceSnapshots)
	base := &sourceset.DBBackedProvider{
		Def:     parser.CloneAgentDef(f.def),
		Caps:    sourceset.WithDBBackedRawCapture(spec.Caps),
		Config:  cfg,
		Spec:    spec,
		Sources: sourceset.NewDBBackedSourceSet(spec, cfg.Roots),
	}
	base.Sources.Tracker = f.tracker
	base.Sources.StableSnapshot = cfg.StableSourceSnapshots

	return &freebuffDesktopProvider{
		DBBackedProvider: base,
		originalRoots:    originalRoots,
		configuredRoot:   configuredRoot,
	}
}

type freebuffDesktopProvider struct {
	*sourceset.DBBackedProvider
	originalRoots  []string
	configuredRoot map[string]string
}

var _ parser.StreamingRawCaptureSourceProvider = (*freebuffDesktopProvider)(nil)

func freebuffDesktopProviderCapabilities() parser.Capabilities {
	source := sourceset.DBBackedSourceCapabilities(parser.CapabilityNotApplicable)
	source.StoredSourceHints = parser.CapabilityUnsupported
	// Preserve archived sessions if Freebuff Desktop deletes a thread.
	source.ExplicitDeletionOnly = parser.CapabilitySupported
	return parser.Capabilities{
		Source: source,
		Content: parser.ContentCapabilities{
			FirstMessage:         parser.CapabilitySupported,
			SessionName:          parser.CapabilitySupported,
			Cwd:                  parser.CapabilitySupported,
			GitBranch:            parser.CapabilitySupported,
			Thinking:             parser.CapabilitySupported,
			ToolCalls:            parser.CapabilitySupported,
			ToolResults:          parser.CapabilitySupported,
			ToolResultEvents:     parser.CapabilitySupported,
			Model:                parser.CapabilitySupported,
			PerMessageTokenUsage: parser.CapabilitySupported,
			TerminationStatus:    parser.CapabilitySupported,
			Relationships:        parser.CapabilityNotApplicable,
			MalformedLineCount:   parser.CapabilityNotApplicable,
		},
		Sync: parser.ProviderSyncSemantics{
			FingerprintHashInCacheKey:           true,
			FingerprintHashRequiredForFreshness: true,
		},
	}
}

func freebuffDesktopProviderSpec(stableSnapshot bool) sourceset.DBBackedProviderSpec {
	return sourceset.DBBackedProviderSpec{
		Agent:  parser.AgentFreebuffDesktop,
		DBName: FreebuffDesktopDBName,
		FindDB: freebuffDesktopDBPath,
		StreamMeta: func(
			ctx context.Context, dbPath string, yield func(sourceset.DBBackedSessionMeta) error,
		) error {
			return forEachFreebuffDesktopSessionMeta(ctx, dbPath, stableSnapshot, yield)
		},
		MetaForID: func(
			ctx context.Context, dbPath, id string,
		) (sourceset.DBBackedSessionMeta, bool, error) {
			return freebuffDesktopSessionMeta(ctx, dbPath, id, stableSnapshot)
		},
		Parse: func(
			ctx context.Context, dbPath, sessionID, machine string,
		) ([]parser.ParseResult, error) {
			sess, msgs, err := parseFreebuffDesktopSession(
				ctx, dbPath, sessionID, machine, stableSnapshot,
			)
			if err != nil || sess == nil {
				return nil, err
			}
			return []parser.ParseResult{{Session: *sess, Messages: msgs}}, nil
		},
		Caps: freebuffDesktopProviderCapabilities(),
	}
}

func (p *freebuffDesktopProvider) withConfiguredRoot(source parser.SourceRef) parser.SourceRef {
	if source.ConfiguredRoot != "" {
		return source
	}
	if src, ok := source.Opaque.(sourceset.DBBackedSource); ok {
		if configured, found := p.configuredRoot[src.Root]; found {
			source.ConfiguredRoot = configured
		}
	}
	return source
}

func (p *freebuffDesktopProvider) Discover(ctx context.Context) ([]parser.SourceRef, error) {
	sources, err := p.DBBackedProvider.Discover(ctx)
	if err != nil {
		return nil, err
	}
	for i := range sources {
		sources[i] = p.withConfiguredRoot(sources[i])
	}
	return sources, nil
}

func (p *freebuffDesktopProvider) DiscoverEach(
	ctx context.Context, yield func(parser.SourceRef) error,
) error {
	return p.DBBackedProvider.DiscoverEach(ctx, func(source parser.SourceRef) error {
		return yield(p.withConfiguredRoot(source))
	})
}

func (p *freebuffDesktopProvider) SourcesForChangedPath(
	ctx context.Context, req parser.ChangedPathRequest,
) ([]parser.SourceRef, error) {
	sources, err := p.DBBackedProvider.SourcesForChangedPath(ctx, req)
	if err != nil {
		return nil, err
	}
	for i := range sources {
		sources[i] = p.withConfiguredRoot(sources[i])
	}
	return sources, nil
}

// ResolveReconciliationScopes widens a desktop-v2.db path, one of its sidecar
// files, or a <db>#<thread> session to the project folder that holds it, so a
// database-file root covers the sessions inside it. Traversal keeps the
// configured database-file spelling so the scoped provider attributes sources
// to the same configured root as a full sync.
func (p *freebuffDesktopProvider) ResolveReconciliationScopes(
	_ context.Context, req parser.ReconciliationScopeRequest,
) (parser.ReconciliationScopePlan, error) {
	if err := parser.ValidateReconciliationScopeRoots(
		p.Def.Type, p.Config.Roots, req.Roots,
	); err != nil {
		return parser.ReconciliationScopePlan{}, err
	}
	plan := parser.ContainerAwareReconciliationScopePlan(
		p.Config.Roots, req.Roots, freebuffDesktopReconciliationContainer,
	)
	for i := range plan.Scopes {
		for j, root := range plan.Scopes[i].TraversalRoots {
			configured := p.configuredRoot[filepath.Clean(root)]
			if filepath.Base(configured) == FreebuffDesktopDBName {
				plan.Scopes[i].TraversalRoots[j] = configured
			}
		}
	}
	return plan, nil
}

// freebuffDesktopReconciliationContainer maps a database path, a sidecar
// matching the watch globs, or a virtual session to its project folder. It
// does not stat, so a deleted database still resolves. A session split is
// accepted only when its container is a desktop-v2.db, because a parent
// folder name may contain '#'.
func freebuffDesktopReconciliationContainer(requested string) (string, bool) {
	physical := requested
	if container, _, ok := parser.ParseVirtualSourcePathForBase(requested, FreebuffDesktopDBName); ok {
		physical = container
	}
	base := filepath.Base(physical)
	if base != FreebuffDesktopDBName && !strings.HasPrefix(base, FreebuffDesktopDBName+"-") {
		return "", false
	}
	return filepath.Dir(physical), true
}

func (p *freebuffDesktopProvider) FindSource(
	ctx context.Context, req parser.FindSourceRequest,
) (parser.SourceRef, bool, error) {
	source, found, err := p.DBBackedProvider.FindSource(ctx, req)
	if err != nil || !found {
		return source, found, err
	}
	return p.withConfiguredRoot(source), true, nil
}

// Fingerprint computes both the thread's logical mtime and full content hash in
// one read-only SQLite transaction so warm syncs do not open the store twice.
func (p *freebuffDesktopProvider) Fingerprint(
	ctx context.Context, source parser.SourceRef,
) (parser.SourceFingerprint, error) {
	if err := ctx.Err(); err != nil {
		return parser.SourceFingerprint{}, err
	}
	src, ok := p.Sources.SourceFromRef(source)
	if !ok {
		return parser.SourceFingerprint{}, fmt.Errorf("%s source path unavailable", parser.AgentFreebuffDesktop)
	}
	key := parser.FirstNonEmptyJSONLString(source.FingerprintKey, source.Key, src.VirtualPath())
	if _, err := os.Stat(src.DBPath); err != nil {
		if os.IsNotExist(err) {
			return parser.SourceFingerprint{Key: key}, nil
		}
		return parser.SourceFingerprint{}, fmt.Errorf("stat %s: %w", src.DBPath, err)
	}
	mtimeNS, hash, found, err := freebuffDesktopThreadFingerprint(
		ctx, src.DBPath, src.SessionID, p.Config.StableSourceSnapshots,
	)
	if err != nil {
		return parser.SourceFingerprint{}, err
	}
	fp := parser.SourceFingerprint{Key: key}
	if found {
		fp.MTimeNS = mtimeNS
		fp.Hash = hash
	}
	return fp, nil
}

// freebuffDesktopRawCaptureKey reports raw capture identity for one project
// store. Raw capture roots must be directories, so a desktop-v2.db root
// captures from the folder that holds it.
func freebuffDesktopRawCaptureKey(configuredRoot map[string]string, raw sourceset.DBBackedRawSource) (configured, captureRoot, key string) {
	configured = configuredRoot[raw.Root]
	if configured == "" || filepath.Base(configured) == FreebuffDesktopDBName {
		configured = raw.Root
	}
	if !parser.SamePath(configured, raw.Root) {
		return configured, configured, filepath.ToSlash(filepath.Join(filepath.Base(raw.Root), FreebuffDesktopDBName))
	}
	return configured, raw.Root, FreebuffDesktopDBName
}

// currentRawCapture expands the configured roots again. Raw sync builds its
// providers once and reuses them for every audit, so the project list from
// startup would miss projects created later. Source keys come from the
// projects folder and each project folder's name, so they do not change.
//
// The watch plan still holds the project folders found at startup, so a
// project created later is captured by the next periodic audit, not on file
// events. That eventual consistency is acceptable for raw sync.
func (p *freebuffDesktopProvider) currentRawCapture() (*sourceset.DBBackedProvider, map[string]string) {
	roots, configured := normalizeFreebuffDesktopRoots(p.originalRoots)
	base := *p.DBBackedProvider
	base.Sources = sourceset.NewDBBackedSourceSet(p.Spec, roots)
	base.Sources.Tracker = p.Sources.Tracker
	base.Sources.StableSnapshot = p.Sources.StableSnapshot
	return &base, configured
}

// planConfiguredRoot maps one project folder to the configured root that
// covers it without listing the projects folder, because each audit plans
// every store. A configured root covers the folder when it is the folder, its
// desktop-v2.db, or the projects folder above it; the first match wins, as in
// normalizeFreebuffDesktopRoots.
func (p *freebuffDesktopProvider) planConfiguredRoot(projectDir string) map[string]string {
	for _, root := range sourceset.CleanJSONLRoots(p.originalRoots) {
		root = filepath.Clean(root)
		if parser.SamePath(root, projectDir) ||
			parser.SamePath(root, filepath.Join(projectDir, FreebuffDesktopDBName)) ||
			parser.SamePath(root, filepath.Dir(projectDir)) {
			return map[string]string{projectDir: root}
		}
	}
	return nil
}

func decorateFreebuffDesktopRawCaptureSource(configuredRoot map[string]string, source parser.SourceRef) parser.SourceRef {
	raw, ok := source.Opaque.(sourceset.DBBackedRawSource)
	if !ok {
		return source
	}
	configured, _, key := freebuffDesktopRawCaptureKey(configuredRoot, raw)
	source.Key = key
	source.ConfiguredRoot = configured
	return source
}

func (p *freebuffDesktopProvider) DiscoverRawCaptureSourcesEach(
	ctx context.Context, yield func(parser.SourceRef) error,
) (bool, error) {
	provider, configured := p.currentRawCapture()
	return provider.DiscoverRawCaptureSourcesEach(ctx, func(source parser.SourceRef) error {
		return yield(decorateFreebuffDesktopRawCaptureSource(configured, source))
	})
}

func (p *freebuffDesktopProvider) RawCaptureSourcesForChangedPath(
	ctx context.Context, req parser.ChangedPathRequest,
) ([]parser.SourceRef, error) {
	provider, configured := p.currentRawCapture()
	sources, err := provider.RawCaptureSourcesForChangedPath(ctx, req)
	if err != nil {
		return nil, err
	}
	for i := range sources {
		sources[i] = decorateFreebuffDesktopRawCaptureSource(configured, sources[i])
	}
	return sources, nil
}

func (p *freebuffDesktopProvider) PlanRawCapture(
	ctx context.Context, source parser.SourceRef,
) (parser.RawCapturePlan, error) {
	if err := ctx.Err(); err != nil {
		return parser.RawCapturePlan{}, err
	}
	raw, ok := source.Opaque.(sourceset.DBBackedRawSource)
	if !ok || raw.Root == "" || raw.DBPath == "" {
		return parser.RawCapturePlan{}, parser.InvalidRawCapturePlan("database source path unavailable")
	}
	configured, captureRoot, key := freebuffDesktopRawCaptureKey(p.planConfiguredRoot(raw.Root), raw)
	if source.Provider != parser.AgentFreebuffDesktop || source.Key != key ||
		!parser.SamePath(raw.DBPath, filepath.Join(raw.Root, FreebuffDesktopDBName)) ||
		!parser.IsRegularFile(raw.DBPath) {
		return parser.RawCapturePlan{}, parser.InvalidRawCapturePlan("database source does not match provider root")
	}
	return parser.RawCapturePlan{
		ConfiguredRoot: configured,
		CaptureRoot:    captureRoot,
		SourceKey:      key,
		Entries:        []parser.RawCaptureEntry{{Path: key, LocalPath: raw.DBPath}},
	}, nil
}

func (p *freebuffDesktopProvider) RawSnapshotSessions(
	ctx context.Context, source parser.SourceRef,
) ([]parser.SourceRef, error) {
	source.Key = FreebuffDesktopDBName
	return p.DBBackedProvider.RawSnapshotSessions(ctx, source)
}

// normalizeFreebuffDesktopRoots expands a projects container directory into its
// direct child directories holding desktop-v2.db, keeping a single project dir
// or direct desktop-v2.db path as its owning directory.
func normalizeFreebuffDesktopRoots(roots []string) ([]string, map[string]string) {
	cleaned := sourceset.CleanJSONLRoots(roots)
	out := make([]string, 0, len(cleaned))
	configured := make(map[string]string, len(cleaned))
	seen := make(map[string]struct{}, len(cleaned))
	add := func(dir, original string) {
		dir = filepath.Clean(dir)
		if dir == "" || dir == "." {
			return
		}
		if _, ok := seen[dir]; ok {
			return
		}
		seen[dir] = struct{}{}
		configured[dir] = original
		out = append(out, dir)
	}
	for _, root := range cleaned {
		root = filepath.Clean(root)
		if root == "" || root == "." {
			continue
		}
		if filepath.Base(root) == FreebuffDesktopDBName {
			add(filepath.Dir(root), root)
			continue
		}
		if parser.IsRegularFile(filepath.Join(root, FreebuffDesktopDBName)) {
			add(root, root)
			continue
		}
		entries, err := os.ReadDir(root)
		if err != nil {
			add(root, root)
			continue
		}
		matched := false
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			child := filepath.Join(root, entry.Name())
			if parser.IsRegularFile(filepath.Join(child, FreebuffDesktopDBName)) {
				add(child, root)
				matched = true
			}
		}
		if !matched {
			add(root, root)
		}
	}
	return out, configured
}

func freebuffDesktopDBPath(dir string) string {
	if dir == "" {
		return ""
	}
	path := filepath.Join(dir, FreebuffDesktopDBName)
	if !parser.IsRegularFile(path) {
		return ""
	}
	return path
}

const freebuffDesktopSessionMetaQuery = `
	SELECT t.id,
	       MAX(t.updated_at,
	           COALESCE((SELECT MAX(m.ts) FROM messages m WHERE m.thread_id = t.id), 0))
	  FROM threads t`

func forEachFreebuffDesktopSessionMeta(
	ctx context.Context, dbPath string, stableSnapshot bool, yield func(sourceset.DBBackedSessionMeta) error,
) error {
	if !parser.IsRegularFile(dbPath) {
		return nil
	}
	db, err := openFreebuffDesktopDB(ctx, dbPath, stableSnapshot)
	if err != nil {
		return err
	}
	defer db.Close()
	if ok, err := freebuffDesktopHasTables(ctx, db); err != nil || !ok {
		return err
	}
	rows, err := db.QueryContext(ctx, freebuffDesktopSessionMetaQuery+" ORDER BY t.created_at, t.id")
	if err != nil {
		return fmt.Errorf("listing freebuff desktop threads: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var mtime int64
		if err := rows.Scan(&id, &mtime); err != nil {
			return fmt.Errorf("scanning freebuff desktop thread meta: %w", err)
		}
		parser.ObserveStreamingDiscoveryBuffer(ctx, 1)
		if err := yield(sourceset.DBBackedSessionMeta{
			SessionID:   id,
			VirtualPath: parser.VirtualSourcePath(dbPath, id),
			FileMtime:   freebuffDesktopMtimeNS(mtime),
		}); err != nil {
			return err
		}
	}
	return rows.Err()
}

func freebuffDesktopSessionMeta(
	ctx context.Context, dbPath, threadID string, stableSnapshot bool,
) (sourceset.DBBackedSessionMeta, bool, error) {
	if !parser.IsRegularFile(dbPath) {
		return sourceset.DBBackedSessionMeta{}, false, nil
	}
	db, err := openFreebuffDesktopDB(ctx, dbPath, stableSnapshot)
	if err != nil {
		return sourceset.DBBackedSessionMeta{}, false, err
	}
	defer db.Close()
	if ok, err := freebuffDesktopHasTables(ctx, db); err != nil || !ok {
		return sourceset.DBBackedSessionMeta{}, false, err
	}
	var id string
	var mtime int64
	err = db.QueryRowContext(ctx, freebuffDesktopSessionMetaQuery+" WHERE t.id = ?", threadID).Scan(&id, &mtime)
	if errors.Is(err, sql.ErrNoRows) {
		return sourceset.DBBackedSessionMeta{}, false, nil
	}
	if err != nil {
		return sourceset.DBBackedSessionMeta{}, false, fmt.Errorf("reading freebuff desktop thread meta %s: %w", threadID, err)
	}
	return sourceset.DBBackedSessionMeta{
		SessionID:   id,
		VirtualPath: parser.VirtualSourcePath(dbPath, id),
		FileMtime:   freebuffDesktopMtimeNS(mtime),
	}, true, nil
}

// freebuffDesktopThreadFingerprint reads the thread's logical mtime and hashes
// every parsed field (excluding restamped updated_at/last_turn_finished_at) in
// one read-only transaction.
func freebuffDesktopThreadFingerprint(
	ctx context.Context, dbPath, threadID string, stableSnapshot bool,
) (int64, string, bool, error) {
	if !parser.IsRegularFile(dbPath) {
		return 0, "", false, nil
	}
	db, err := openFreebuffDesktopDB(ctx, dbPath, stableSnapshot)
	if err != nil {
		return 0, "", false, err
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return 0, "", false, err
	}
	defer func() { _ = tx.Rollback() }()
	thread, err := scanFreebuffDesktopThread(tx.QueryRowContext(
		ctx, freebuffDesktopThreadSelect+" WHERE t.id = ?", threadID,
	))
	if errors.Is(err, sql.ErrNoRows) {
		return 0, "", false, nil
	}
	if err != nil {
		return 0, "", false, fmt.Errorf("fingerprinting freebuff desktop thread %s: %w", threadID, err)
	}

	hasher := sha256.New()
	writeField := func(v string) {
		_, _ = hasher.Write([]byte(strconv.Itoa(len(v))))
		_, _ = hasher.Write([]byte{':'})
		_, _ = hasher.Write([]byte(v))
	}
	for _, v := range []string{
		thread.id, thread.projectID, thread.title, thread.status, thread.model,
		thread.branch, thread.lastTurnOutcome, strconv.FormatInt(thread.createdAt, 10),
		thread.harnessState, thread.projectPath,
	} {
		writeField(v)
	}

	rows, err := tx.QueryContext(ctx, `
		SELECT CAST(seq AS TEXT), role, parts_json, attachments_json, metrics_json, ts
		  FROM messages WHERE thread_id = ? ORDER BY seq
	`, threadID)
	if err != nil {
		return 0, "", false, fmt.Errorf("fingerprinting freebuff desktop messages for %s: %w", threadID, err)
	}
	defer rows.Close()
	var lastMsgTS int64
	for rows.Next() {
		var seq, role, parts, attachments, metrics string
		var ts int64
		if err := rows.Scan(&seq, &role, &parts, &attachments, &metrics, &ts); err != nil {
			return 0, "", false, fmt.Errorf("scanning freebuff desktop fingerprint message: %w", err)
		}
		if ts > lastMsgTS {
			lastMsgTS = ts
		}
		for _, v := range []string{seq, role, parts, attachments, metrics, strconv.FormatInt(ts, 10)} {
			writeField(v)
		}
	}
	if err := rows.Err(); err != nil {
		return 0, "", false, err
	}
	mtimeNS := freebuffDesktopMtimeNS(max(thread.updatedAt, lastMsgTS))
	return mtimeNS, hex.EncodeToString(hasher.Sum(nil)), true, nil
}

func freebuffDesktopCursorSchema(ctx context.Context, db *sql.DB) (int, []sourceset.SqliteCursorTable, error) {
	var version int
	if err := db.QueryRowContext(ctx, "PRAGMA schema_version").Scan(&version); err != nil {
		return 0, nil, fmt.Errorf("reading freebuff desktop schema version: %w", err)
	}
	ok, err := freebuffDesktopHasTables(ctx, db)
	if err != nil {
		return 0, nil, err
	}
	if !ok {
		return version, nil, nil
	}
	return version, []sourceset.SqliteCursorTable{
		{Name: "threads", RowID: "rowid", SessionID: "id", Identity: "CAST(id AS TEXT)"},
		{
			Name: "messages", RowID: "rowid", SessionID: "thread_id",
			Identity: "thread_id || char(31) || role || char(31) || CAST(ts AS TEXT)",
		},
	}, nil
}
