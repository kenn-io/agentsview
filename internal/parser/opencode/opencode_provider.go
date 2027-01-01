package opencode

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/sourceset"
)

var _ sourceset.SourceSet = OpenCodeFormatSourceSet{}

func NewProviderFactory(def parser.AgentDef) parser.ProviderFactory {
	return newOpenCodeFormatProviderFactory(def, parser.AgentOpenCode)
}

func NewKiloProviderFactory(def parser.AgentDef) parser.ProviderFactory {
	return newOpenCodeFormatProviderFactory(def, parser.AgentKilo)
}

func NewMiMoCodeProviderFactory(def parser.AgentDef) parser.ProviderFactory {
	return newOpenCodeFormatProviderFactory(def, parser.AgentMiMoCode)
}

func newOpenCodeFormatProviderFactory(def parser.AgentDef, agent parser.AgentType) parser.ProviderFactory {
	spec := OpenCodeProviderSpecForAgent(agent)
	index := newOpenCodeFormatSourceIndex()
	caps := OpenCodeFormatProviderCapabilities()
	if agent == parser.AgentMiMoCode {
		caps.Source.MultiSessionSource = parser.CapabilitySupported
	}
	return sourceset.NewSourceSetFactory(def, caps,
		func(cfg parser.ProviderConfig) sourceset.SourceSet {
			return NewOpenCodeFormatSourceSet(
				cfg.Roots, spec, cfg.SQLiteContainerListsWatermarkOnly, index,
			)
		},
	)
}

func (s OpenCodeFormatSourceSet) Parse(
	ctx context.Context,
	req parser.ParseRequest,
) (parser.ParseOutcome, error) {
	if err := ctx.Err(); err != nil {
		return parser.ParseOutcome{}, err
	}
	path, ok := s.pathFromSource(ctx, req.Source)
	if !ok {
		return parser.ParseOutcome{}, fmt.Errorf("%s source path unavailable", s.spec.agent)
	}

	machine := req.Machine
	var (
		results []parser.ParseResult
		err     error
	)
	dbPath, sessionID, sqliteSource := s.spec.parseVirtual(path)
	if sqliteSource {
		results, err = s.spec.parseSQLiteResults(ctx, dbPath, sessionID, machine)
	} else {
		var sess *parser.ParsedSession
		var msgs []parser.ParsedMessage
		sess, msgs, err = s.spec.parseFile(ctx, path, machine)
		if err == nil && sess != nil {
			results = []parser.ParseResult{{Session: *sess, Messages: msgs}}
		}
	}
	if err != nil {
		return parser.ParseOutcome{}, err
	}
	if len(results) == 0 {
		return parser.ParseOutcome{
			ResultSetComplete: true,
			SkipReason:        parser.SkipNoSession,
		}, nil
	}
	outcomes := make([]parser.ParseResultOutcome, len(results))
	for i := range results {
		if sqliteSource && req.Fingerprint.Hash != "" {
			results[i].Session.File.Hash = req.Fingerprint.Hash
		}
		outcomes[i] = parser.ParseResultOutcome{
			Result:      results[i],
			DataVersion: parser.DataVersionCurrent,
		}
	}
	return parser.ParseOutcome{
		Results:           outcomes,
		ResultSetComplete: true,
	}, nil
}

// openCodeProviderSpec parameterizes the one shared OpenCode-format
// provider implementation for OpenCode and its Kilo and MiMoCode forks.
// All three reuse the same discovery, source-lookup, fingerprinting,
// and parsing code; they differ only in the per-agent SQLite filename,
// the storage/<sessionSubdir> that holds session JSON, and the agent
// label/ID prefix applied via relabel. Kilo and MiMoCode parse through
// the OpenCode storage and SQLite readers, then relabel the result onto
// their own agent and ID prefix.
type openCodeProviderSpec struct {
	agent      parser.AgentType
	format     parser.OpenCodeFormat
	dbName     string
	listSQLite func(context.Context, string) ([]OpenCodeSessionMeta, error)
	// listSQLiteWatermark is the bounded form of listSQLite for changed paths
	// without stored freshness. It carries only the session-row watermark and
	// no child digest, and reads no child tables.
	listSQLiteWatermark func(context.Context, string) ([]OpenCodeSessionMeta, error)
	streamSQLite        func(context.Context, string, func(OpenCodeSessionMeta) error) error
	// streamSQLiteWatermark also checks finished replies when the watcher
	// supplies stored freshness. Reconciliation only needs session rows.
	streamSQLiteWatermark func(context.Context, string, bool, func(OpenCodeSessionMeta) error) error
	sourceMtime           func(context.Context, string) (int64, error)
	relabel               func(*parser.ParsedSession)
}

func OpenCodeProviderSpecForAgent(agent parser.AgentType) openCodeProviderSpec {
	switch agent {
	case parser.AgentOpenCode:
		return openCodeProviderSpec{
			agent:                 parser.AgentOpenCode,
			format:                parser.OpenCodeFmt,
			dbName:                parser.OpenCodeFmt.DBName,
			listSQLite:            ListOpenCodeSessionMeta,
			listSQLiteWatermark:   ListOpenCodeSessionWatermarkMeta,
			streamSQLite:          ForEachOpenCodeSessionMeta,
			streamSQLiteWatermark: forEachOpenCodeSessionWatermarkMeta,
			sourceMtime:           OpenCodeSourceMtime,
		}
	case parser.AgentKilo:
		return openCodeProviderSpec{
			agent:                 parser.AgentKilo,
			format:                parser.KiloFmt,
			dbName:                parser.KiloFmt.DBName,
			listSQLite:            ListKiloSessionMeta,
			listSQLiteWatermark:   listOpenCodeSessionWatermarkMetaAs(KiloSQLiteVirtualPath),
			streamSQLite:          streamOpenCodeSessionMetaAs(KiloSQLiteVirtualPath),
			streamSQLiteWatermark: streamOpenCodeSessionWatermarkMetaAs(KiloSQLiteVirtualPath),
			sourceMtime:           KiloSourceMtime,
			relabel:               relabelOpenCodeSessionAsKilo,
		}
	case parser.AgentMiMoCode:
		return openCodeProviderSpec{
			agent:                 parser.AgentMiMoCode,
			format:                parser.MimoFmt,
			dbName:                parser.MimoFmt.DBName,
			listSQLite:            ListMiMoCodeSessionMeta,
			listSQLiteWatermark:   listOpenCodeSessionWatermarkMetaAs(MiMoCodeSQLiteVirtualPath),
			streamSQLite:          streamOpenCodeSessionMetaAs(MiMoCodeSQLiteVirtualPath),
			streamSQLiteWatermark: streamOpenCodeSessionWatermarkMetaAs(MiMoCodeSQLiteVirtualPath),
			sourceMtime:           MiMoCodeSourceMtime,
			relabel:               relabelOpenCodeSessionAsMiMoCode,
		}
	case parser.AgentIcodemate:
		return openCodeProviderSpec{
			agent:                 parser.AgentIcodemate,
			format:                parser.IcodemateFmt,
			dbName:                parser.IcodemateFmt.DBName,
			listSQLite:            ListIcodemateSessionMeta,
			listSQLiteWatermark:   listOpenCodeSessionWatermarkMetaAs(IcodemateSQLiteVirtualPath),
			streamSQLite:          streamOpenCodeSessionMetaAs(IcodemateSQLiteVirtualPath),
			streamSQLiteWatermark: streamOpenCodeSessionWatermarkMetaAs(IcodemateSQLiteVirtualPath),
			sourceMtime:           IcodemateSourceMtime,
			relabel:               relabelOpenCodeSessionAsIcodemate,
		}
	default:
		return openCodeProviderSpec{}
	}
}

func streamOpenCodeSessionMetaAs(
	virtualPath func(string, string) string,
) func(context.Context, string, func(OpenCodeSessionMeta) error) error {
	return func(
		ctx context.Context, dbPath string, yield func(OpenCodeSessionMeta) error,
	) error {
		return ForEachOpenCodeSessionMeta(ctx, dbPath, func(meta OpenCodeSessionMeta) error {
			meta.VirtualPath = virtualPath(dbPath, meta.SessionID)
			return yield(meta)
		})
	}
}

func streamOpenCodeSessionWatermarkMetaAs(
	virtualPath func(string, string) string,
) func(context.Context, string, bool, func(OpenCodeSessionMeta) error) error {
	return func(
		ctx context.Context, dbPath string, checkReplies bool, yield func(OpenCodeSessionMeta) error,
	) error {
		return forEachOpenCodeSessionWatermarkMeta(
			ctx, dbPath, checkReplies,
			func(meta OpenCodeSessionMeta) error {
				meta.VirtualPath = virtualPath(dbPath, meta.SessionID)
				return yield(meta)
			},
		)
	}
}

func listOpenCodeSessionWatermarkMetaAs(
	virtualPath func(string, string) string,
) func(context.Context, string) ([]OpenCodeSessionMeta, error) {
	return func(ctx context.Context, dbPath string) ([]OpenCodeSessionMeta, error) {
		metas, err := ListOpenCodeSessionWatermarkMeta(ctx, dbPath)
		if err != nil {
			return nil, err
		}
		for i := range metas {
			metas[i].VirtualPath = virtualPath(dbPath, metas[i].SessionID)
		}
		return metas, nil
	}
}

// resolve detects the OpenCode storage backend for a root.
func (spec openCodeProviderSpec) resolve(root string) parser.OpenCodeSource {
	return parser.ResolveOpenCodeFormatSource(spec.format, root)
}

// discover lists file-backed storage session JSON files under a root.
func (spec openCodeProviderSpec) discover(root string) []parser.DiscoveredFile {
	return discoverOpenCodeFormatSessions(spec.format, root)
}

// find locates a session source path (storage JSON or SQLite virtual
// path) by raw session ID under a root.
func (spec openCodeProviderSpec) find(ctx context.Context, root, sessionID string) string {
	return findOpenCodeFormatSourceFile(ctx, spec.format, root, sessionID)
}

// storageIDs returns the set of session IDs present as storage JSON
// under a root, used to skip duplicate SQLite metas in hybrid roots.
func (spec openCodeProviderSpec) storageIDs(root string) map[string]struct{} {
	return openCodeFormatStorageSessionIDs(spec.format, root)
}

// parseVirtual splits an opencode-format SQLite virtual path
// (<dbPath>#<sessionID>) when the DB base name matches this agent.
func (spec openCodeProviderSpec) parseVirtual(
	sourcePath string,
) (dbPath, sessionID string, ok bool) {
	return parser.ParseOpenCodeFormatVirtualPath(spec.dbName, sourcePath)
}

func (spec openCodeProviderSpec) containerGlobs() []string {
	if spec.agent == parser.AgentOpenCode {
		return []string{"opencode*.db", "opencode*.db-wal"}
	}
	return []string{spec.dbName, spec.dbName + "-wal"}
}

func (spec openCodeProviderSpec) relabelSession(sess *parser.ParsedSession, msgs []parser.ParsedMessage) {
	if spec.relabel == nil {
		return
	}
	spec.relabel(sess)
	for _, msg := range msgs {
		for i := range msg.ToolCalls {
			call := &msg.ToolCalls[i]
			if call.SubagentSessionID != "" {
				call.SubagentSessionID = strings.Replace(call.SubagentSessionID, "opencode:", string(spec.agent)+":", 1)
			}
		}
	}
}

// parseFile parses a file-backed storage session and relabels it onto
// this agent's ID prefix when the agent is a fork of OpenCode.
func (spec openCodeProviderSpec) parseFile(
	ctx context.Context, sessionPath, machine string,
) (*parser.ParsedSession, []parser.ParsedMessage, error) {
	sess, msgs, err := parseOpenCodeStorageFileContext(ctx, sessionPath, machine)
	if err != nil || sess == nil {
		return sess, msgs, err
	}
	spec.relabelSession(sess, msgs)
	return sess, msgs, nil
}

// parseSQLite parses a single SQLite-backed session and relabels it
// onto this agent's ID prefix when the agent is a fork of OpenCode.
func (spec openCodeProviderSpec) parseSQLite(
	ctx context.Context, dbPath, sessionID, machine string,
) (*parser.ParsedSession, []parser.ParsedMessage, error) {
	results, err := spec.parseSQLiteResults(ctx, dbPath, sessionID, machine)
	if err != nil || len(results) == 0 {
		return nil, nil, err
	}
	sess := results[0].Session
	return &sess, results[0].Messages, nil
}

// parseSQLiteResults parses a SQLite-backed session (plus any embedded
// MiMo Code helper sessions distinguished by message.agent_id) and relabels
// each result onto this agent's ID prefix when the agent is a fork of OpenCode.
func (spec openCodeProviderSpec) parseSQLiteResults(
	ctx context.Context, dbPath, sessionID, machine string,
) ([]parser.ParseResult, error) {
	results, err := parseOpenCodeDBSessionResultsContext(ctx, dbPath, sessionID, machine)
	if err != nil || len(results) == 0 {
		return results, err
	}
	for i := range results {
		spec.relabelSession(&results[i].Session, results[i].Messages)
	}
	return results, nil
}

type OpenCodeFormatSource struct {
	Root string
	Path string
	// MTimeNS carries the session's change signal (already listed during
	// SQLite discovery, scaled to nanoseconds) so Fingerprint does not
	// reopen the shared DB once per session. Zero means unknown and makes
	// Fingerprint fall back to querying the DB.
	MTimeNS int64
	// CompositeMTime reports that MTimeNS is the per-session composite
	// (session and child message/part time_updated) rather than
	// the session row's own time_updated. It gates dropping the shared
	// container's size from the fingerprint.
	CompositeMTime bool
	// ChildDigest carries the deletion-sensitive per-session identity into
	// Fingerprint.Hash.
	ChildDigest string
	// WatermarkOnly marks MTimeNS as a session or reply timestamp from a
	// bounded changed-path listing (see OpenCodeSessionMeta.WatermarkOnly).
	// The engine may skip such a source against its stored composite
	// watermark without resolving the child digest.
	WatermarkOnly bool
	// ReplyListed means a watcher listing found a finished-reply time.
	ReplyListed bool
}

const (
	openCodeReconciliationSourceStateVersion = 1
	openCodeReconciliationSourceStateHeader  = 8 + 1 + 2
)

type openCodeFormatSourceIndex struct {
	projectMetadataSessions map[string]map[string]struct{}
	projectMetadataIndexed  map[string]struct{}
	projectMetadataErrors   map[string]map[openCodeMetadataErrorPathKey]struct{}
	projectMetadataMu       *sync.RWMutex
}

// openCodeMetadataErrorPathKey keeps per-path recovery state bounded without
// retaining archive-sized path strings in the factory-owned index.
type openCodeMetadataErrorPathKey [sha256.Size / 2]byte

func newOpenCodeFormatSourceIndex() *openCodeFormatSourceIndex {
	return &openCodeFormatSourceIndex{
		projectMetadataSessions: make(map[string]map[string]struct{}),
		projectMetadataIndexed:  make(map[string]struct{}),
		projectMetadataErrors:   make(map[string]map[openCodeMetadataErrorPathKey]struct{}),
		projectMetadataMu:       &sync.RWMutex{},
	}
}

type OpenCodeFormatSourceSet struct {
	roots []string
	spec  openCodeProviderSpec
	// containerListsWatermarkOnly, when non-nil, authorizes a shared container
	// to use the complete-membership watermark listing for the current pass.
	containerListsWatermarkOnly func(dbPath string) bool
	// projectMetadataSessions indexes only sessions whose cwd resolution uses
	// project metadata, so project events do not rescan concrete sessions.
	projectMetadataSessions map[string]map[string]struct{}
	projectMetadataIndexed  map[string]struct{}
	projectMetadataErrors   map[string]map[openCodeMetadataErrorPathKey]struct{}
	projectMetadataMu       *sync.RWMutex
}

func NewOpenCodeFormatSourceSet(
	roots []string,
	spec openCodeProviderSpec,
	containerListsWatermarkOnly func(dbPath string) bool,
	sharedIndex ...*openCodeFormatSourceIndex,
) OpenCodeFormatSourceSet {
	index := (*openCodeFormatSourceIndex)(nil)
	if len(sharedIndex) > 0 {
		index = sharedIndex[0]
	}
	if index == nil {
		index = newOpenCodeFormatSourceIndex()
	}
	return OpenCodeFormatSourceSet{
		roots:                       sourceset.CleanJSONLRoots(roots),
		spec:                        spec,
		containerListsWatermarkOnly: containerListsWatermarkOnly,
		projectMetadataSessions:     index.projectMetadataSessions,
		projectMetadataIndexed:      index.projectMetadataIndexed,
		projectMetadataErrors:       index.projectMetadataErrors,
		projectMetadataMu:           index.projectMetadataMu,
	}
}

func (s OpenCodeFormatSourceSet) Discover(ctx context.Context) ([]parser.SourceRef, error) {
	var sources []parser.SourceRef
	var incomplete error
	seen := make(map[string]struct{})
	for _, root := range s.roots {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		src := s.spec.resolve(root)
		storageIDs := map[string]struct{}{}
		if src.Mode == parser.OpenCodeSourceStorage {
			for _, file := range s.spec.discover(root) {
				s.indexStorageSession(root, file.Path)
				source, ok := s.sourceRef(ctx, root, file.Path, false)
				if !ok {
					continue
				}
				source.ProjectHint = file.Project
				parser.AddJSONLSource(source, &sources, seen)
			}
			s.markDiscoveredProjectMetadata(root)
			storageIDs = s.spec.storageIDs(root)
		}
		for _, dbPath := range src.DBPaths {
			watermarkOnly := s.containerListsWatermarkOnly != nil &&
				s.containerListsWatermarkOnly(dbPath)
			dbSources, err := s.sqliteSources(
				ctx, root, dbPath, storageIDs, watermarkOnly,
			)
			if err != nil {
				if ctx.Err() != nil {
					return nil, err
				}
				if src.Mode == parser.OpenCodeSourceStorage {
					log.Printf("sync %s: skipping unreadable %s: %v",
						s.spec.agent, dbPath, err)
					continue
				}
				incomplete = errors.Join(incomplete, parser.IncompleteDiscoveryError(
					s.spec.agent, "read SQLite "+dbPath, err,
				))
				continue
			}
			for _, source := range dbSources {
				parser.AddJSONLSource(source, &sources, seen)
				_, id, _ := s.spec.parseVirtual(source.Key)
				storageIDs[id] = struct{}{}
			}
		}
	}
	parser.SortJSONLSources(sources)
	return sources, incomplete
}

func (s OpenCodeFormatSourceSet) DiscoverEach(
	ctx context.Context, yield func(parser.SourceRef) error,
) error {
	var incomplete error
	wrappedYield := func(source parser.SourceRef) error {
		if err := yield(source); err != nil {
			return parser.DiscoveryYieldError{Cause: err}
		}
		return nil
	}
	for _, root := range s.roots {
		if err := ctx.Err(); err != nil {
			return err
		}
		continuable, err := s.discoverRootEach(ctx, root, wrappedYield)
		if err == nil {
			continue
		}
		if cause, ok := parser.DiscoveryYieldCause(err); ok {
			return cause
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if continuable {
			incomplete = errors.Join(incomplete, err)
			continue
		}
		if incomplete == nil {
			return err
		}
		return errors.Join(incomplete, err)
	}
	return incomplete
}

type openCodeDiscoveryMapError struct{ cause error }

func (err openCodeDiscoveryMapError) Error() string { return err.cause.Error() }
func (err openCodeDiscoveryMapError) Unwrap() error { return err.cause }

func (s OpenCodeFormatSourceSet) discoverRootEach(
	ctx context.Context, root string, yield func(parser.SourceRef) error,
) (continuable bool, retErr error) {
	src := s.spec.resolve(root)
	hasSQLite := len(src.DBPaths) > 0
	var storageIDs *parser.DiscoveryDiskMap
	if hasSQLite && (src.Mode == parser.OpenCodeSourceStorage || len(src.DBPaths) > 1) {
		var err error
		storageIDs, err = parser.NewDiscoveryDiskMapForContext(ctx)
		if err != nil {
			return false, err
		}
		defer func() {
			if cleanupErr := storageIDs.Close(); cleanupErr != nil {
				continuable = false
				retErr = errors.Join(retErr, cleanupErr)
			}
		}()
	}
	if src.Mode == parser.OpenCodeSourceStorage {
		if err := s.discoverStorageEach(ctx, root, src, storageIDs, yield); err != nil {
			if _, ok := errors.AsType[openCodeDiscoveryMapError](err); ok {
				return false, err
			}
			return true, parser.IncompleteDiscoveryError(
				s.spec.agent, "stream storage "+src.SessionRoot, err,
			)
		}
	}
	if !hasSQLite {
		return false, nil
	}
	var incomplete error
	for _, dbPath := range src.DBPaths {
		var callbackErr error
		var membershipErr error
		stream := s.spec.streamSQLite
		if s.containerListsWatermarkOnly != nil &&
			s.containerListsWatermarkOnly(dbPath) &&
			s.spec.streamSQLiteWatermark != nil {
			stream = func(ctx context.Context, path string, yield func(OpenCodeSessionMeta) error) error {
				return s.spec.streamSQLiteWatermark(ctx, path, false, yield)
			}
		}
		err := stream(ctx, dbPath, func(meta OpenCodeSessionMeta) error {
			if storageIDs != nil {
				_, exists, err := storageIDs.Get(ctx, meta.SessionID)
				if err != nil {
					membershipErr = err
					return err
				}
				if exists {
					return nil
				}
			}
			source, ok := s.sqliteSourceRefFromMeta(root, meta)
			if !ok {
				return nil
			}
			callbackErr = yield(source)
			if callbackErr == nil && storageIDs != nil {
				callbackErr = storageIDs.Put(
					ctx, meta.SessionID, meta.SessionID, false,
				)
			}
			return callbackErr
		})
		if callbackErr != nil {
			return false, callbackErr
		}
		if membershipErr != nil {
			return false, membershipErr
		}
		if err != nil {
			incomplete = errors.Join(
				incomplete,
				parser.IncompleteDiscoveryError(
					s.spec.agent, "stream SQLite "+dbPath, err,
				),
			)
		}
	}
	if incomplete != nil {
		return true, incomplete
	}
	return false, nil
}

func (s OpenCodeFormatSourceSet) discoverStorageEach(
	ctx context.Context,
	root string,
	src parser.OpenCodeSource,
	storageIDs *parser.DiscoveryDiskMap,
	yield func(parser.SourceRef) error,
) error {
	var callbackErr error
	err := parser.StreamDirectoryEntries(ctx, src.SessionRoot, func(project os.DirEntry) error {
		isProjectDir, dirErr := parser.StreamingDirCandidateOrIncomplete(
			s.spec.agent, "project directory", project, src.SessionRoot,
		)
		if dirErr != nil {
			return dirErr
		}
		if !isProjectDir {
			return nil
		}
		projectDir := filepath.Join(src.SessionRoot, project.Name())
		err := parser.StreamDirectoryEntries(ctx, projectDir, func(entry os.DirEntry) error {
			if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
				return nil
			}
			path := filepath.Join(projectDir, entry.Name())
			s.indexStorageSession(root, path)
			source, ok := s.sourceRef(ctx, root, path, false)
			if !ok {
				return nil
			}
			if storageIDs != nil {
				id := strings.TrimSuffix(entry.Name(), ".json")
				if id != "" {
					if err := storageIDs.Put(ctx, id, id, false); err != nil {
						return openCodeDiscoveryMapError{cause: err}
					}
				}
			}
			source.ProjectHint = openCodeSessionProject(path)
			callbackErr = yield(source)
			return callbackErr
		})
		if callbackErr != nil {
			return callbackErr
		}
		if err != nil {
			return err
		}
		s.markProjectMetadataIndexed(root, project.Name())
		return nil
	})
	if callbackErr != nil {
		return callbackErr
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	return err
}

func (s OpenCodeFormatSourceSet) WatchPlan(context.Context) (parser.WatchPlan, error) {
	roots := make([]parser.WatchRoot, 0, 2*len(s.roots))
	for _, root := range s.roots {
		roots = append(roots, s.watchUnits(root)...)
	}
	return parser.WatchPlan{Roots: roots}, nil
}

// watchUnits returns the coverage units for one configured root. The database
// and its WAL are direct children of the root, so a shallow container unit
// covers them, and a shallow watch never draws on the shared recursive budget.
// Under one recursive unit the archive and the container shared that budget:
// once earlier roots had spent it, the whole root registered with no native
// watch at all, so a large archive elsewhere in the plan could leave a live
// SQLite container uncovered. Exhaustion inside this root's own walk also
// marked the container's coverage degraded along with the archive's, although
// the root's watch had already been installed.
func (s OpenCodeFormatSourceSet) watchUnits(root string) []parser.WatchRoot {
	if !s.splitsCoverageUnits(root) {
		return []parser.WatchRoot{{
			Path:         root,
			Recursive:    true,
			IncludeGlobs: append([]string{"*.json"}, s.spec.containerGlobs()...),
			DebounceKey:  string(s.spec.agent) + ":opencode:" + root,
		}}
	}
	return []parser.WatchRoot{
		{
			Path:         root,
			Recursive:    false,
			IncludeGlobs: s.spec.containerGlobs(),
			DebounceKey:  string(s.spec.agent) + ":container:" + root,
		},
		{
			Path:         openCodeStorageWatchDir(root),
			Recursive:    true,
			IncludeGlobs: []string{"*.json"},
			DebounceKey:  string(s.spec.agent) + ":storage:" + root,
		},
	}
}

// splitsCoverageUnits reports whether a configured root plans separate
// container and storage units.
//
// The split needs an existing storage directory. Naming an absent one would
// plan a watch root that cannot be established, and its polling obligation
// probes a path that may never appear, which defers every other obligation on
// the same configured dir. While storage is absent the single recursive unit
// costs one native watch and still covers the tree if it is created later, and
// the root's own watch is installed first so a growing archive can no longer
// starve the database.
//
// A symlinked root also keeps the single unit. The daemon refuses to watch a
// recursive root through a symlink and gates the configured dir's
// reconciliation on the link target instead, and that check reads the unit's
// Recursive flag: a shallow container unit would slip past it while the
// storage unit walked the link's target anyway.
//
// The split is forfeited when another provider plans a recursive root at the
// same path. The daemon keeps one watch root per path and merges a shallow
// unit into a recursive one, so the merged root's walk covers the archive
// again and the two share a budget once more. The merged root still gets its
// own native watch, so nothing is left uncovered; only the isolation is lost,
// and only for a directory two providers were configured to share.
func (s OpenCodeFormatSourceSet) splitsCoverageUnits(root string) bool {
	return !isSymlinkWatchPath(root) &&
		isDirWatchPath(openCodeStorageWatchDir(root))
}

// isSymlinkWatchPath reports whether path is itself a symbolic link, without
// resolving it.
func isSymlinkWatchPath(path string) bool {
	info, err := os.Lstat(path)
	if err != nil || info == nil {
		return false
	}
	return info.Mode()&os.ModeSymlink != 0
}

// isDirWatchPath reports whether path resolves to a directory.
func isDirWatchPath(path string) bool {
	info, err := os.Stat(path)
	if err != nil || info == nil {
		return false
	}
	return info.IsDir()
}

// openCodeStorageWatchDir is the recursive storage unit's path for a
// configured root.
func openCodeStorageWatchDir(root string) string {
	return filepath.Join(root, "storage")
}

// ReconciliationContainer maps a requested path to the SQLite container that
// atomically owns it, without statting: a deleted database must still resolve
// so its members remain reclaimable through the container proof. A virtual
// spelling splits at the raw separator instead of parseVirtual, whose exact
// basename check would let a Windows case variant of the database name skip
// widening and admit a single member; the alias comparison below already
// carries the platform's case rule.
func (s OpenCodeFormatSourceSet) ReconciliationContainer(
	requested string,
) (string, bool) {
	physical := requested
	if idx := strings.LastIndex(requested, "#"); idx > 0 && idx < len(requested)-1 {
		physical = requested[:idx]
	}
	for _, root := range s.roots {
		if db, ok := s.spec.dbPathForEvent(root, physical); ok {
			return parser.CleanReconciliationScopeRoot(db), true
		}
	}
	return "", false
}

func (s OpenCodeFormatSourceSet) SourcesForChangedPath(
	ctx context.Context,
	req parser.ChangedPathRequest,
) ([]parser.SourceRef, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !s.unitScopeAllows(req) {
		return nil, nil
	}
	if dbPath, _, virtual := s.spec.parseVirtual(req.Path); virtual {
		for _, root := range s.roots {
			if _, under := parser.RelUnder(root, dbPath); !under {
				continue
			}
			source, ok, err := s.canonicalVirtualSource(ctx, root, req.Path)
			if err != nil || !ok {
				return nil, err
			}
			return []parser.SourceRef{source}, nil
		}
		return nil, nil
	}
	pathExists := true
	if _, err := os.Stat(req.Path); err != nil {
		if !os.IsNotExist(err) {
			return nil, nil
		}
		pathExists = false
	}
	for _, root := range s.roots {
		sources, ok, err := s.sourcesForChangedPathInRoot(
			ctx, root, req, pathExists,
		)
		if err != nil || ok {
			return sources, err
		}
	}
	return nil, nil
}

// unitScopeAllows scopes changed-path classification to the coverage units of
// the configured root that owns the path. The engine calls
// SourcesForChangedPath once per emitted watch root per event, so with two
// units per configured root an unscoped WAL event would run the whole SQLite
// fan-out twice. A request whose path (or, for a virtual path, its physical
// database path) lies outside req.WatchRoot belongs to another unit and yields
// no sources, and configured roots can nest, so only the most specific
// containing root's units claim it.
//
// The container unit does not defer storage paths to the storage unit, even
// though only one of the two watches them. Whether the storage unit exists is
// a filesystem fact, and the engine resolves each provider's watch roots once
// and reuses that set for the life of the process: a storage tree created
// after that set was cached would be dispatched only against the container
// root while the scope rule had already handed it to a root the caller never
// passes, so no unit would claim it at all. Classifying a storage path twice
// costs one repeated source lookup. The expensive claim, the shared
// container's session listing, still cannot double, because a storage watch
// root never contains the database or its WAL.
//
// An empty req.WatchRoot preserves unscoped behavior for callers that do not
// dispatch per watch root.
func (s OpenCodeFormatSourceSet) unitScopeAllows(req parser.ChangedPathRequest) bool {
	if req.WatchRoot == "" {
		return true
	}
	path := req.Path
	if dbPath, _, virtual := s.spec.parseVirtual(req.Path); virtual {
		path = dbPath
	}
	if !pathAtOrUnder(req.WatchRoot, path) {
		return false
	}
	owner, owned := s.mostSpecificRootFor(path)
	if !owned {
		return true
	}
	return parser.ReconciliationScopeSamePath(req.WatchRoot, owner) ||
		parser.ReconciliationScopeSamePath(req.WatchRoot, openCodeStorageWatchDir(owner))
}

// mostSpecificRootFor returns the deepest configured root containing path.
func (s OpenCodeFormatSourceSet) mostSpecificRootFor(path string) (string, bool) {
	best := ""
	for _, root := range s.roots {
		clean := filepath.Clean(root)
		if !pathAtOrUnder(clean, path) {
			continue
		}
		if len(clean) > len(best) {
			best = clean
		}
	}
	return best, best != ""
}

// pathAtOrUnder reports whether path is root itself or lies within it.
func pathAtOrUnder(root, path string) bool {
	if filepath.Clean(root) == filepath.Clean(path) {
		return true
	}
	_, under := parser.RelUnder(root, path)
	return under
}

func (s OpenCodeFormatSourceSet) SourceForReconciliation(
	ctx context.Context, path, project string,
) (parser.SourceRef, bool, error) {
	if err := ctx.Err(); err != nil {
		return parser.SourceRef{}, false, err
	}
	for _, root := range s.roots {
		source, ok := s.sourceRef(ctx, root, path, true)
		if !ok {
			continue
		}
		sourcePath, sourcePathOK := s.pathFromSource(ctx, source)
		if sourcePathOK {
			if dbPath, sessionID, sqlite := s.spec.parseVirtual(sourcePath); sqlite &&
				s.containerListsWatermarkOnly != nil &&
				s.containerListsWatermarkOnly(dbPath) {
				watermark, composite, found, err := openCodeSQLiteSessionWatermarkOnly(ctx, dbPath, sessionID)
				if err != nil {
					return parser.SourceRef{}, false, err
				}
				if !found {
					return parser.SourceRef{}, false, nil
				}
				if composite {
					if src, ok := source.Opaque.(OpenCodeFormatSource); ok {
						src.MTimeNS = watermark * 1_000_000
						src.CompositeMTime = true
						src.WatermarkOnly = true
						source.Opaque = src
					}
				}
			}
		}
		if project != "" {
			source.ProjectHint = project
		}
		return source, true, nil
	}
	return parser.SourceRef{}, false, nil
}

func (s OpenCodeFormatSourceSet) SourceForReconciliationWithState(
	ctx context.Context, path, project string, state parser.ReconciliationSourceState,
) (parser.SourceRef, bool, error) {
	if state.Version == 0 {
		return s.SourceForReconciliation(ctx, path, project)
	}
	if err := ctx.Err(); err != nil {
		return parser.SourceRef{}, false, err
	}
	for _, root := range s.roots {
		source, ok := s.sourceRefForReconciliationState(root, path)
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

func (s OpenCodeFormatSourceSet) sourceRefForReconciliationState(
	root, path string,
) (parser.SourceRef, bool) {
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	if dbPath, sessionID, ok := s.spec.parseVirtual(path); ok {
		if _, under := parser.RelUnder(root, dbPath); !under {
			return parser.SourceRef{}, false
		}
		if selected := s.storageSessionPathForReconciliation(root, sessionID); selected != "" {
			return s.sourceRefFromStoragePath(root, selected)
		}
		return s.newSourceRef(root, path, ""), true
	}
	if !s.isStorageSessionPath(root, path, true) {
		return parser.SourceRef{}, false
	}
	return s.newSourceRef(root, path, openCodeSessionProject(path)), true
}

func (s OpenCodeFormatSourceSet) storageSessionPathForReconciliation(
	root, sessionID string,
) string {
	src := s.spec.resolve(root)
	if src.Mode != parser.OpenCodeSourceStorage {
		return ""
	}
	entries, err := os.ReadDir(src.SessionRoot)
	if err != nil {
		return ""
	}
	for _, entry := range entries {
		if !parser.IsDirOrSymlink(entry, src.SessionRoot) {
			continue
		}
		path := filepath.Join(src.SessionRoot, entry.Name(), sessionID+".json")
		// Same validation as discovery's isStorageSessionPath: a symlinked
		// session file must not resolve, or reconciliation would ingest
		// content outside the configured source root.
		if parser.IsRegularFile(path) {
			return path
		}
	}
	return ""
}

// openCodeSQLiteSessionWatermarkOnly carries the same session
// watermark as a watermark discovery row without resolving child tables.
// Streamed reconciliation rehydrates sources from their paths, so it needs
// this bounded form to preserve the discovery decision before the freshness
// gate decides whether a child digest is necessary.
func openCodeSQLiteSessionWatermarkOnly(
	ctx context.Context, dbPath, sessionID string,
) (watermark int64, composite, found bool, err error) {
	if err := ctx.Err(); err != nil {
		return 0, false, false, err
	}
	db, err := openOpenCodeDB(dbPath)
	if err != nil {
		return 0, false, false, err
	}
	defer db.Close()
	composite, err = openCodeCompositeMtimeSupportedCached(ctx, db, dbPath)
	if err != nil {
		return 0, false, false, err
	}
	table, err := openCodeSessionTableCached(ctx, db, dbPath, sessionID)
	if err != nil {
		return 0, false, false, err
	}
	from, err := openCodeSessionFromCached(ctx, db, dbPath, table)
	if err != nil {
		return 0, false, false, err
	}

	query := "SELECT " + openCodeSessionRowWatermarkExpr + " FROM " + from + " s WHERE s.id = ?"
	err = db.QueryRowContext(ctx, query, sessionID).Scan(&watermark)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, composite, false, nil
	}
	if err != nil {
		return 0, composite, false, fmt.Errorf(
			"loading opencode session watermark %s#%s: %w",
			dbPath, sessionID, err,
		)
	}
	return watermark, composite, true, nil
}

var errOpenCodeCanonicalSourceFound = errors.New("opencode canonical source found")

func (s OpenCodeFormatSourceSet) canonicalVirtualSource(
	ctx context.Context, root, virtualPath string,
) (parser.SourceRef, bool, error) {
	_, sessionID, ok := s.spec.parseVirtual(virtualPath)
	if !ok {
		return parser.SourceRef{}, false, nil
	}
	src := s.spec.resolve(root)
	if src.Mode == parser.OpenCodeSourceStorage {
		var found parser.SourceRef
		err := parser.StreamDirectoryEntries(ctx, src.SessionRoot, func(project os.DirEntry) error {
			if !parser.IsDirOrSymlink(project, src.SessionRoot) {
				return nil
			}
			path := filepath.Join(src.SessionRoot, project.Name(), sessionID+".json")
			if source, ok := s.sourceRef(ctx, root, path, false); ok {
				found = source
				return errOpenCodeCanonicalSourceFound
			}
			return nil
		})
		switch {
		case errors.Is(err, errOpenCodeCanonicalSourceFound):
			return found, true, nil
		case ctx.Err() != nil:
			return parser.SourceRef{}, false, ctx.Err()
		}
	}
	source, ok := s.sourceRef(ctx, root, virtualPath, false)
	return source, ok, nil
}

func (s OpenCodeFormatSourceSet) FindSource(
	ctx context.Context,
	req parser.FindSourceRequest,
) (parser.SourceRef, bool, error) {
	if err := ctx.Err(); err != nil {
		return parser.SourceRef{}, false, err
	}
	var subagentID string
	rawID := req.RawSessionID
	if s.spec.agent == parser.AgentMiMoCode {
		if base, agent, ok := strings.Cut(rawID, ":agent:"); ok && base != "" && agent != "" {
			rawID = base
			subagentID = agent
		}
	}
	subagentPresent := func(source parser.SourceRef) bool {
		if subagentID == "" || !req.RequireFreshSource {
			return true
		}
		path, ok := s.pathFromSource(ctx, source)
		if !ok {
			return false
		}
		dbPath, sessionID, isSQLite := s.spec.parseVirtual(path)
		if !isSQLite {
			return false
		}
		return OpenCodeSQLiteMessageAgentExists(ctx, dbPath, sessionID, subagentID)
	}
	for _, path := range []string{req.StoredFilePath, req.FingerprintKey} {
		if path == "" {
			continue
		}
		for _, root := range s.roots {
			if source, ok := s.sourceRef(ctx, root, path, true); ok && subagentPresent(source) {
				return source, true, nil
			}
		}
	}
	if rawID == "" {
		return parser.SourceRef{}, false, nil
	}
	for _, root := range s.roots {
		path := s.spec.find(ctx, root, rawID)
		if path == "" {
			continue
		}
		if source, ok := s.sourceRef(ctx, root, path, false); ok && subagentPresent(source) {
			return source, true, nil
		}
	}
	return parser.SourceRef{}, false, nil
}

// sourceMtimeWithComposite resolves a source's change signal when discovery did
// not carry one (FindSource lookups, storage sessions), reporting whether the
// value is the per-session composite.
func (s OpenCodeFormatSourceSet) sourceMtimeWithComposite(ctx context.Context,
	path string,
) (int64, string, bool, error) {
	if dbPath, sessionID, ok := s.spec.parseVirtual(path); ok {
		return openCodeSQLiteSessionMtimeComposite(ctx, dbPath, sessionID)
	}
	mtime, err := s.spec.sourceMtime(ctx, path)
	return mtime, "", false, err
}

func (s OpenCodeFormatSourceSet) Fingerprint(
	ctx context.Context,
	source parser.SourceRef,
) (parser.SourceFingerprint, error) {
	if err := ctx.Err(); err != nil {
		return parser.SourceFingerprint{}, err
	}
	path, ok := s.pathFromSource(ctx, source)
	if !ok {
		return parser.SourceFingerprint{}, fmt.Errorf("%s source path unavailable", s.spec.agent)
	}
	mtime := sourceCarriedMTimeNS(source)
	composite := sourceCarriedCompositeMTime(source)
	digest := sourceCarriedChildDigest(source)
	dbPath, _, sqliteSource := s.spec.parseVirtual(path)
	var storageSnapshot *openCodeStorageSnapshot
	if !sqliteSource && mtime == 0 {
		snapshot, err := loadOpenCodeStorageSnapshot(ctx, path, true)
		if err != nil {
			return parser.SourceFingerprint{}, err
		}
		storageSnapshot = &snapshot
		mtime = snapshot.fileMtime
	}
	// Only re-open the container when a digest is actually expected. A legacy
	// container reports composite=false and carries an empty digest by design,
	// so treating "empty" alone as "missing" would reopen and re-query the
	// shared database once per session on every cold or changed-container pass.
	if sqliteSource && (mtime == 0 || (composite && digest == "")) {
		// Sources rebuilt by FindSource or reconciliation carry no discovery
		// metadata, and watermark-only changed-path sources carry a
		// deliberately unresolved digest. Without this the hash would be
		// empty, and an empty hash is treated as no constraint by the
		// freshness gate — so a deletion-only change would pass unnoticed on
		// every non-discovery path.
		lookupMtime, lookupDigest, lookupComposite, err := s.sourceMtimeWithComposite(ctx, path)
		if err != nil {
			return parser.SourceFingerprint{}, err
		}
		// Adopt the looked-up watermark alongside the digest: a
		// watermark-only source carries a session or reply timestamp, which can
		// sit below the composite the digest folds in. The stored MTimeNS
		// must always be the composite, or the next full-discovery pass
		// would see a mismatched watermark and re-parse an unchanged session.
		if lookupMtime != 0 {
			mtime, composite = lookupMtime, lookupComposite
		} else if mtime == 0 {
			composite = lookupComposite
		}
		if digest == "" {
			digest = lookupDigest
		}
	}
	fingerprint := parser.SourceFingerprint{
		Key:     parser.FirstNonEmptyJSONLString(source.FingerprintKey, source.Key, path),
		MTimeNS: mtime,
	}
	if sqliteSource {
		info, err := os.Stat(dbPath)
		if err != nil {
			return parser.SourceFingerprint{}, fmt.Errorf("stat %s: %w", dbPath, err)
		}
		// The watermark alone cannot see a deleted child, because the session
		// row may already hold the higher timestamp. The
		// digest folds in the child row counts so a delete changes the
		// fingerprint; FingerprintHashRequiredForFreshness makes the gate
		// compare it against the stored value.
		fingerprint.Hash = digest
		// Every session in this root shares one physical container, so the
		// container's size moves whenever any single session is written.
		// Stamping it onto a per-session fingerprint made one session's
		// append change the fingerprint of every other session in the
		// container, dropping their freshness skip and re-parsing the whole
		// root for one changed session. When MTimeNS is the per-session
		// composite, the timestamp and digest together cover in-place
		// child edits and project worktree renames, so the container stat
		// is existence-only. Legacy containers whose schema cannot produce
		// the composite keep the size as their conservative fallback.
		if !composite {
			fingerprint.Size = info.Size()
		}
		return fingerprint, nil
	}
	info, err := os.Stat(path)
	if err != nil {
		return parser.SourceFingerprint{}, fmt.Errorf("stat %s: %w", path, err)
	}
	if info.IsDir() {
		return parser.SourceFingerprint{}, fmt.Errorf("stat %s: source is a directory", path)
	}
	fingerprint.Size = info.Size()
	// Storage sessions must expose the same content fingerprint that Parse
	// persists. Project metadata is part of that fingerprint, so a metadata
	// rewrite still invalidates a row whose session size and mtime are stable.
	if storageSnapshot == nil {
		snapshot, snapshotErr := loadOpenCodeStorageSnapshot(ctx, path, false)
		if snapshotErr != nil {
			return parser.SourceFingerprint{}, snapshotErr
		}
		storageSnapshot = &snapshot
	}
	fingerprint.Hash, err = openCodeStorageFingerprintFromSnapshot(*storageSnapshot)
	if err != nil {
		return parser.SourceFingerprint{}, err
	}
	return fingerprint, nil
}

// sourceCarriedMTimeNS returns the discovery-listed session mtime carried on
// a SQLite-backed source, or zero when the source was built without one
// (storage sessions, FindSource lookups).
func sourceCarriedChildDigest(source parser.SourceRef) string {
	switch src := source.Opaque.(type) {
	case OpenCodeFormatSource:
		return src.ChildDigest
	case *OpenCodeFormatSource:
		if src != nil {
			return src.ChildDigest
		}
	}
	return ""
}

// SourceWatermarkOnlyMTimeNS returns the carried session or reply timestamp for a
// shared-container source listed by a watermark-only changed-path scan, and
// whether the source is such a listing. Full-discovery sources carry the
// composite watermark and child digest instead and report false, as do
// legacy containers without composite support.
func SourceWatermarkOnlyMTimeNS(source parser.SourceRef) (int64, bool) {
	switch src := source.Opaque.(type) {
	case OpenCodeFormatSource:
		if src.WatermarkOnly {
			return src.MTimeNS, true
		}
	case *OpenCodeFormatSource:
		if src != nil && src.WatermarkOnly {
			return src.MTimeNS, true
		}
	}
	return 0, false
}

func sourceCarriedCompositeMTime(source parser.SourceRef) bool {
	switch src := source.Opaque.(type) {
	case OpenCodeFormatSource:
		return src.CompositeMTime
	case *OpenCodeFormatSource:
		if src != nil {
			return src.CompositeMTime
		}
	}
	return false
}

func sourceCarriedMTimeNS(source parser.SourceRef) int64 {
	switch src := source.Opaque.(type) {
	case OpenCodeFormatSource:
		return src.MTimeNS
	case *OpenCodeFormatSource:
		if src != nil {
			return src.MTimeNS
		}
	}
	return 0
}

func (s OpenCodeFormatSourceSet) pathFromSource(ctx context.Context, source parser.SourceRef) (string, bool) {
	switch src := source.Opaque.(type) {
	case OpenCodeFormatSource:
		return src.Path, src.Path != ""
	case *OpenCodeFormatSource:
		if src != nil && src.Path != "" {
			return src.Path, true
		}
	}
	for _, candidate := range []string{
		source.DisplayPath,
		source.FingerprintKey,
		source.Key,
	} {
		for _, root := range s.roots {
			if ref, ok := s.sourceRef(ctx, root, candidate, false); ok {
				src := ref.Opaque.(OpenCodeFormatSource)
				return src.Path, true
			}
		}
	}
	return "", false
}

func (s OpenCodeFormatSourceSet) sqliteSources(
	ctx context.Context,
	root string,
	dbPath string,
	storageIDs map[string]struct{},
	watermarkOnly bool,
) ([]parser.SourceRef, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	lister := s.spec.listSQLite
	if watermarkOnly && s.spec.listSQLiteWatermark != nil {
		lister = s.spec.listSQLiteWatermark
	}
	metas, err := lister(ctx, dbPath)
	if err != nil {
		return nil, err
	}
	sources := make([]parser.SourceRef, 0, len(metas))
	for _, meta := range metas {
		if _, exists := storageIDs[meta.SessionID]; exists {
			continue
		}
		// meta was just read from this DB, so the session row is known to
		// exist. Build the SourceRef directly instead of routing through
		// sourceRef, which reopens the same SQLite DB once per row via
		// OpenCodeSQLiteSessionExists (O(n) opens for n sessions, and it would
		// silently drop a row whose redundant probe failed).
		source, ok := s.sqliteSourceRefFromMeta(root, meta)
		if !ok {
			continue
		}
		sources = append(sources, source)
	}
	return sources, nil
}

// SourceUsesOpenCodeCompositeMTime reports whether a discovered SQLite source
// carries the full composite watermark. The sync owner uses this fidelity bit
// to stamp verification only after a digest-listed pass.
func SourceUsesOpenCodeCompositeMTime(source parser.SourceRef) bool {
	switch src := source.Opaque.(type) {
	case OpenCodeFormatSource:
		return src.CompositeMTime && !src.WatermarkOnly
	case *OpenCodeFormatSource:
		return src != nil && src.CompositeMTime && !src.WatermarkOnly
	default:
		return false
	}
}

// OpenCodeCompositeFingerprint returns the complete fingerprint carried by discovery.
func OpenCodeCompositeFingerprint(source parser.SourceRef) (parser.SourceFingerprint, bool) {
	digest := sourceCarriedChildDigest(source)
	if !SourceUsesOpenCodeCompositeMTime(source) || digest == "" {
		return parser.SourceFingerprint{}, false
	}
	return parser.SourceFingerprint{MTimeNS: sourceCarriedMTimeNS(source), Hash: digest}, true
}

// changedWatermarkSources answers a shared-container change event with only
// the members whose session or newest finished reply is not covered by
// the caller's stored freshness. The watermark listing streams in ascending
// virtual-path order and the stored side arrives through a paged cursor in
// the same order, so peak memory is one stored page plus the changed batch —
// never the container's full membership. A pager failure fails open: the
// remaining stream is kept unfiltered and the caller's per-file gate decides.
// Legacy rows without composite support (WatermarkOnly false) are always
// kept; their conservative container-size fingerprint must not be bypassed.
func (s OpenCodeFormatSourceSet) changedWatermarkSources(
	ctx context.Context,
	root string,
	dbPath string,
	storageIDs map[string]struct{},
	freshness parser.StoredMemberFreshnessPager,
) ([]parser.SourceRef, error) {
	cursor := sourceset.StoredMemberFreshnessCursor{Pager: freshness}
	var sources []parser.SourceRef
	err := s.spec.streamSQLiteWatermark(ctx, dbPath, true, func(meta OpenCodeSessionMeta) error {
		if _, exists := storageIDs[meta.SessionID]; exists {
			return nil
		}
		if meta.WatermarkOnly && !cursor.Failed {
			row, found, err := cursor.Lookup(ctx, meta.VirtualPath)
			if err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				cursor.Failed = true
			} else if found && (row.Suppressed ||
				(meta.FileMtime <= row.CoveredThroughNS && meta.ReplyMtime <= row.MTimeNS)) {
				return nil
			}
		}
		// The per-source check also needs the reply time when paging fails.
		meta.FileMtime = max(meta.FileMtime, meta.ReplyMtime)
		source, ok := s.sqliteSourceRefFromMeta(root, meta)
		if !ok {
			return nil
		}
		sources = append(sources, source)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return sources, nil
}

// NewStoredMemberFreshnessCursor joins ascending virtual paths with stored freshness pages.
func NewStoredMemberFreshnessCursor(pager parser.StoredMemberFreshnessPager) *sourceset.StoredMemberFreshnessCursor {
	return &sourceset.StoredMemberFreshnessCursor{Pager: pager}
}

// sqliteSourceRefFromMeta builds a SourceRef for a session row already listed
// from the SQLite DB at root. It validates the virtual path parses and that its
// DB lives under root, but unlike sourceRef it skips the per-row
// OpenCodeSQLiteSessionExists probe because the caller read the row from that
// same DB moments earlier. The listed time_updated rides along so Fingerprint
// does not reopen the DB per session.
func (s OpenCodeFormatSourceSet) sqliteSourceRefFromMeta(
	root string,
	meta OpenCodeSessionMeta,
) (parser.SourceRef, bool) {
	root = filepath.Clean(root)
	path := filepath.Clean(meta.VirtualPath)
	dbPath, _, ok := s.spec.parseVirtual(path)
	if !ok {
		return parser.SourceRef{}, false
	}
	if _, under := parser.RelUnder(root, dbPath); !under {
		return parser.SourceRef{}, false
	}
	ref := s.newSourceRef(root, path, "")
	if !meta.WatermarkOnly {
		ref.DiscoveryMTimeNS = meta.FileMtime
	}
	if src, ok := ref.Opaque.(OpenCodeFormatSource); ok {
		src.MTimeNS = meta.FileMtime
		src.CompositeMTime = meta.CompositeMtime
		src.ChildDigest = meta.ChildDigest
		src.WatermarkOnly, src.ReplyListed = meta.WatermarkOnly, meta.ReplyMtime > 0
		ref.Opaque = src
	}
	return ref, true
}

func (s OpenCodeFormatSourceSet) ReconciliationSourceState(ctx context.Context,
	source parser.SourceRef,
) (parser.ReconciliationSourceState, bool) {
	path, ok := s.pathFromSource(ctx, source)
	if !ok {
		return parser.ReconciliationSourceState{}, false
	}
	if _, _, ok := s.spec.parseVirtual(path); !ok {
		return parser.ReconciliationSourceState{}, false
	}
	src, ok := openCodeSourceValue(source)
	if !ok || len(src.ChildDigest) > 0xffff {
		return parser.ReconciliationSourceState{}, false
	}
	payload := make([]byte, openCodeReconciliationSourceStateHeader+len(src.ChildDigest))
	binary.BigEndian.PutUint64(payload, uint64(src.MTimeNS))
	var flags byte
	if src.CompositeMTime {
		flags |= 1 << 0
	}
	if src.WatermarkOnly {
		flags |= 1 << 1
	}
	payload[8] = flags
	binary.BigEndian.PutUint16(payload[9:], uint16(len(src.ChildDigest)))
	copy(payload[openCodeReconciliationSourceStateHeader:], src.ChildDigest)
	return parser.ReconciliationSourceState{
		Version: openCodeReconciliationSourceStateVersion,
		Payload: payload,
	}, true
}

func (s OpenCodeFormatSourceSet) ApplyReconciliationSourceState(ctx context.Context,
	source *parser.SourceRef, state parser.ReconciliationSourceState,
) error {
	if source == nil || state.Version == 0 {
		return nil
	}
	path, ok := s.pathFromSource(ctx, *source)
	if !ok {
		return fmt.Errorf("%s reconciliation source path unavailable", s.spec.agent)
	}
	if _, _, sqlite := s.spec.parseVirtual(path); !sqlite {
		// Source resolution may have promoted the virtual member to its
		// canonical storage shadow. SQLite-only state must not follow it.
		return nil
	}
	if state.Version != openCodeReconciliationSourceStateVersion {
		return fmt.Errorf("unsupported %s reconciliation source state version %d",
			s.spec.agent, state.Version)
	}
	if len(state.Payload) < openCodeReconciliationSourceStateHeader {
		return fmt.Errorf("invalid %s reconciliation source state", s.spec.agent)
	}
	digestLen := int(binary.BigEndian.Uint16(state.Payload[9:]))
	if len(state.Payload) != openCodeReconciliationSourceStateHeader+digestLen {
		return fmt.Errorf("invalid %s reconciliation source state length", s.spec.agent)
	}
	if state.Payload[8]&^(byte(1<<0)|byte(1<<1)) != 0 {
		return fmt.Errorf("invalid %s reconciliation source state flags", s.spec.agent)
	}
	if state.Payload[8]&(1<<1) != 0 && state.Payload[8]&(1<<0) == 0 {
		return fmt.Errorf("invalid %s reconciliation source state flags", s.spec.agent)
	}
	src, ok := openCodeSourceValue(*source)
	if !ok {
		return fmt.Errorf("%s reconciliation source state target unavailable", s.spec.agent)
	}
	src.MTimeNS = int64(binary.BigEndian.Uint64(state.Payload))
	flags := state.Payload[8]
	src.CompositeMTime = flags&(1<<0) != 0
	src.WatermarkOnly = flags&(1<<1) != 0
	src.ChildDigest = string(state.Payload[openCodeReconciliationSourceStateHeader:])
	source.Opaque = src
	return nil
}

func openCodeSourceValue(source parser.SourceRef) (OpenCodeFormatSource, bool) {
	switch src := source.Opaque.(type) {
	case OpenCodeFormatSource:
		return src, true
	case *OpenCodeFormatSource:
		if src != nil {
			return *src, true
		}
	}
	return OpenCodeFormatSource{}, false
}

func (s OpenCodeFormatSourceSet) sourcesForChangedPathInRoot(
	ctx context.Context,
	root string,
	req parser.ChangedPathRequest,
	pathExists bool,
) ([]parser.SourceRef, bool, error) {
	path := req.Path
	rel, ok := parser.RelUnder(root, path)
	if !ok {
		return nil, false, nil
	}
	relevance, dbPath := s.sqliteChangeRelevance(root, path, rel)
	if dbPath != "" && relevance == parser.ChangedPathNonData {
		return nil, true, nil
	}

	if dbPath != "" {
		if !parser.IsRegularFile(dbPath) {
			return nil, true, nil
		}
		storageIDs := map[string]struct{}{}
		if s.spec.resolve(root).Mode == parser.OpenCodeSourceStorage {
			storageIDs = s.spec.storageIDs(root)
		}
		for _, candidate := range s.spec.resolve(root).DBPaths {
			if parser.ReconciliationScopeSamePath(candidate, dbPath) {
				break
			}
			metas, err := s.spec.listSQLite(ctx, candidate)
			if err != nil {
				return nil, true, err
			}
			for _, meta := range metas {
				storageIDs[meta.SessionID] = struct{}{}
			}
		}
		if req.AllowWatermarkOnlySources &&
			req.StoredMemberFreshnessPage != nil &&
			s.spec.streamSQLiteWatermark != nil {
			sources, err := s.changedWatermarkSources(
				ctx, root, dbPath, storageIDs, req.StoredMemberFreshnessPage,
			)
			return sources, true, err
		}
		sources, err := s.sqliteSources(
			ctx, root, dbPath, storageIDs, req.AllowWatermarkOnlySources,
		)
		return sources, true, err
	}
	src := s.spec.resolve(root)
	if src.Mode != parser.OpenCodeSourceStorage {
		return nil, false, nil
	}
	if projectID, ok := openCodeProjectIDFromPath(root, path); ok {
		sources, err := s.sourcesForProject(root, projectID)
		return sources, true, err
	}
	parts := strings.Split(rel, string(filepath.Separator))
	sessionSubdir := filepath.Base(src.SessionRoot)
	switch {
	case pathExists &&
		len(parts) == 4 &&
		parts[0] == "storage" &&
		parts[1] == sessionSubdir &&
		strings.HasSuffix(parts[3], ".json"):
		s.indexStorageSession(root, path)
		source, ok := s.sourceRef(ctx, root, path, false)
		if !ok {
			return nil, true, nil
		}
		return []parser.SourceRef{source}, true, nil
	case !pathExists &&
		len(parts) == 4 &&
		parts[0] == "storage" &&
		parts[1] == sessionSubdir &&
		strings.HasSuffix(parts[3], ".json"):
		s.removeStorageSession(root, path)
		source, ok := s.sourceRefFromStoragePath(root, path)
		if !ok {
			return nil, true, nil
		}
		return []parser.SourceRef{source}, true, nil
	case len(parts) == 4 &&
		parts[0] == "storage" &&
		parts[1] == "message" &&
		strings.HasSuffix(parts[3], ".json"):
		source, ok := s.sourceForRawID(ctx, root, parts[2])
		if !ok {
			return nil, false, nil
		}
		return []parser.SourceRef{source}, true, nil
	case len(parts) == 4 &&
		parts[0] == "storage" &&
		parts[1] == "part" &&
		strings.HasSuffix(parts[3], ".json"):
		sessionID := ""
		if pathExists {
			sessionID = readOpenCodeProviderStorageSessionID(path)
		}
		if sessionID == "" {
			sessionID = findOpenCodeProviderStorageSessionIDByMessageID(root, parts[2])
		}
		if sessionID == "" {
			return nil, false, nil
		}
		source, ok := s.sourceForRawID(ctx, root, sessionID)
		if !ok {
			return nil, false, nil
		}
		return []parser.SourceRef{source}, true, nil
	case !pathExists &&
		len(parts) == 3 &&
		parts[0] == "storage" &&
		parts[1] == "message":
		source, ok := s.sourceForRawID(ctx, root, parts[2])
		if !ok {
			return nil, false, nil
		}
		return []parser.SourceRef{source}, true, nil
	case !pathExists &&
		len(parts) == 3 &&
		parts[0] == "storage" &&
		parts[1] == "part":
		sessionID := findOpenCodeProviderStorageSessionIDByMessageID(root, parts[2])
		if sessionID == "" {
			return nil, false, nil
		}
		source, ok := s.sourceForRawID(ctx, root, sessionID)
		if !ok {
			return nil, false, nil
		}
		return []parser.SourceRef{source}, true, nil
	}
	return nil, false, nil
}

func (s OpenCodeFormatSourceSet) sourcesForProject(
	root, projectID string,
) ([]parser.SourceRef, error) {
	if projectID == "" {
		return nil, nil
	}
	src := s.spec.resolve(root)
	if src.Mode != parser.OpenCodeSourceStorage {
		return nil, nil
	}
	if err := s.ensureProjectMetadataIndex(root, src.SessionRoot, projectID); err != nil {
		return nil, err
	}
	key := projectMetadataIndexKey(root, projectID)
	s.projectMetadataMu.RLock()
	paths := make([]string, 0, len(s.projectMetadataSessions[key]))
	for path := range s.projectMetadataSessions[key] {
		paths = append(paths, path)
	}
	hasErrors := len(s.projectMetadataErrors[key]) > 0
	s.projectMetadataMu.RUnlock()
	sort.Strings(paths)
	sources := make([]parser.SourceRef, 0, len(paths))
	for _, path := range paths {
		if !parser.IsRegularFile(path) {
			s.removeStorageSession(root, path)
			continue
		}
		if source, ok := s.sourceRefFromStoragePath(root, path); ok {
			sources = append(sources, source)
		}
	}
	if hasErrors {
		var err error
		sources, err = s.appendProjectMetadataErrorSources(
			root, src.SessionRoot, projectID, sources,
		)
		if err != nil {
			return nil, err
		}
		sort.Slice(sources, func(i, j int) bool {
			return sources[i].DisplayPath < sources[j].DisplayPath
		})
	}
	return sources, nil
}

func (s OpenCodeFormatSourceSet) appendProjectMetadataErrorSources(
	root, sessionRoot, projectID string, sources []parser.SourceRef,
) ([]parser.SourceRef, error) {
	dir := filepath.Join(sessionRoot, projectID)
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return sources, nil
		}
		return nil, fmt.Errorf("reading opencode session project %s: %w", dir, err)
	}
	known := make(map[string]struct{}, len(sources))
	for _, source := range sources {
		known[source.DisplayPath] = struct{}{}
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		if _, ok := known[path]; ok ||
			!openCodeStorageSessionUsesProjectMetadata(path) {
			continue
		}
		if source, ok := s.sourceRefFromStoragePath(root, path); ok {
			sources = append(sources, source)
			known[path] = struct{}{}
		}
	}
	return sources, nil
}

func projectMetadataIndexKey(root, projectID string) string {
	return filepath.Clean(root) + "\x00" + projectID
}

func projectMetadataErrorPathKey(path string) openCodeMetadataErrorPathKey {
	digest := sha256.Sum256([]byte(filepath.Clean(path)))
	var key openCodeMetadataErrorPathKey
	copy(key[:], digest[:])
	return key
}

func (s OpenCodeFormatSourceSet) indexStorageSession(root, path string) {
	projectID := filepath.Base(filepath.Dir(path))
	if projectID == "." || projectID == "" {
		return
	}
	key := projectMetadataIndexKey(root, projectID)
	errorPathKey := projectMetadataErrorPathKey(path)
	usesProject, malformed := openCodeStorageSessionIndexState(path)
	s.projectMetadataMu.Lock()
	paths := s.projectMetadataSessions[key]
	if paths == nil {
		paths = make(map[string]struct{})
		s.projectMetadataSessions[key] = paths
	}
	if malformed {
		errors := s.projectMetadataErrors[key]
		if errors == nil {
			errors = make(map[openCodeMetadataErrorPathKey]struct{})
			s.projectMetadataErrors[key] = errors
		}
		errors[errorPathKey] = struct{}{}
		delete(paths, path)
	} else {
		errors := s.projectMetadataErrors[key]
		delete(errors, errorPathKey)
		if len(errors) == 0 {
			delete(s.projectMetadataErrors, key)
		}
		if usesProject {
			paths[path] = struct{}{}
		} else {
			delete(paths, path)
		}
	}
	s.projectMetadataMu.Unlock()
}

func (s OpenCodeFormatSourceSet) removeStorageSession(root, path string) {
	projectID := filepath.Base(filepath.Dir(path))
	key := projectMetadataIndexKey(root, projectID)
	errorPathKey := projectMetadataErrorPathKey(path)
	s.projectMetadataMu.Lock()
	delete(s.projectMetadataSessions[key], path)
	errors := s.projectMetadataErrors[key]
	delete(errors, errorPathKey)
	if len(errors) == 0 {
		delete(s.projectMetadataErrors, key)
	}
	s.projectMetadataMu.Unlock()
}

func (s OpenCodeFormatSourceSet) markProjectMetadataIndexed(
	root, projectID string,
) {
	s.projectMetadataMu.Lock()
	s.projectMetadataIndexed[projectMetadataIndexKey(root, projectID)] = struct{}{}
	s.projectMetadataMu.Unlock()
}

func (s OpenCodeFormatSourceSet) markDiscoveredProjectMetadata(root string) {
	s.projectMetadataMu.Lock()
	defer s.projectMetadataMu.Unlock()
	for projectID := range s.projectMetadataSessions {
		prefix := filepath.Clean(root) + "\x00"
		if strings.HasPrefix(projectID, prefix) {
			s.projectMetadataIndexed[projectID] = struct{}{}
		}
	}
}

func (s OpenCodeFormatSourceSet) ensureProjectMetadataIndex(
	root, sessionRoot, projectID string,
) error {
	key := projectMetadataIndexKey(root, projectID)
	s.projectMetadataMu.RLock()
	_, indexed := s.projectMetadataIndexed[key]
	s.projectMetadataMu.RUnlock()
	if indexed {
		return nil
	}
	dir := filepath.Join(sessionRoot, projectID)
	info, err := os.Stat(dir)
	if err != nil {
		if os.IsNotExist(err) {
			s.markProjectMetadataIndexed(root, projectID)
			return nil
		}
		return fmt.Errorf("stat opencode session project %s: %w", dir, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("opencode session project %s is not a directory", dir)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			s.markProjectMetadataIndexed(root, projectID)
			return nil
		}
		return fmt.Errorf("reading opencode session project %s: %w", dir, err)
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		s.indexStorageSession(root, filepath.Join(dir, entry.Name()))
	}
	s.markProjectMetadataIndexed(root, projectID)
	return nil
}

// Project changes only affect sessions that need project metadata for cwd.
// Keep unreadable or malformed sessions so their parse errors stay visible.
func openCodeStorageSessionUsesProjectMetadata(path string) bool {
	usesProject, _ := openCodeStorageSessionIndexState(path)
	return usesProject
}

func openCodeStorageSessionIndexState(path string) (usesProject, malformed bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return true, true
	}
	var session struct {
		ID        string `json:"id"`
		Directory string `json:"directory"`
	}
	if json.Unmarshal(raw, &session) != nil {
		return true, true
	}
	if session.ID == "" {
		return true, true
	}
	return !openCodeUsableWorktree(strings.TrimSpace(session.Directory)), false
}

func openCodeProjectIDFromPath(root, path string) (string, bool) {
	rel, ok := parser.RelUnder(root, path)
	if !ok {
		return "", false
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	if len(parts) != 3 || parts[0] != "storage" ||
		parts[1] != "project" || !strings.HasSuffix(parts[2], ".json") {
		return "", false
	}
	projectID := strings.TrimSuffix(parts[2], ".json")
	return projectID, projectID != ""
}

func (s OpenCodeFormatSourceSet) ChangedPathRelevance(
	ctx context.Context,
	req parser.ChangedPathRequest,
) (parser.ChangedPathRelevance, error) {
	if err := ctx.Err(); err != nil {
		return parser.ChangedPathUnclassified, err
	}
	if req.WatchRoot != "" {
		watchRoot := filepath.Clean(req.WatchRoot)
		for _, root := range s.roots {
			if parser.SamePath(watchRoot, root) ||
				parser.SamePath(watchRoot, openCodeStorageWatchDir(root)) {
				return s.changedPathRelevanceInRoot(root, req.Path), nil
			}
		}
		return parser.ChangedPathUnclassified, nil
	}
	for _, root := range s.roots {
		if relevance := s.changedPathRelevanceInRoot(root, req.Path); relevance != parser.ChangedPathUnclassified {
			return relevance, nil
		}
	}
	return parser.ChangedPathUnclassified, nil
}

func (s OpenCodeFormatSourceSet) changedPathRelevanceInRoot(
	root, path string,
) parser.ChangedPathRelevance {
	rel, ok := parser.RelUnder(root, path)
	if !ok {
		return parser.ChangedPathUnclassified
	}
	src := s.spec.resolve(root)
	if src.Mode == parser.OpenCodeSourceStorage {
		if _, ok := openCodeProjectIDFromPath(root, path); ok {
			return parser.ChangedPathDataBearing
		}
	}
	relevance, _ := s.sqliteChangeRelevance(root, path, rel)
	return relevance
}

func (s OpenCodeFormatSourceSet) sqliteChangeRelevance(
	root, path, rel string,
) (parser.ChangedPathRelevance, string) {
	dbPath, ok := s.spec.dbPathForEvent(root, path)
	if !ok {
		return parser.ChangedPathUnclassified, ""
	}
	switch {
	case strings.HasSuffix(rel, "-shm"):
		// SHM is only SQLite's WAL index. WAL frames or the checkpointed main
		// database carry the source changes, so SHM events are redundant.
		return parser.ChangedPathNonData, dbPath
	case strings.HasSuffix(rel, "-wal"):
		// A read-only connection can create an empty WAL while inspecting a
		// quiet database. Ignore it, as well as WAL removal after a checkpoint;
		// the corresponding main-database write is watched separately.
		if !parser.SqliteWALHasFrames(path) {
			return parser.ChangedPathNonData, dbPath
		}
		return parser.ChangedPathDataBearing, dbPath
	default:
		// A missing main database is still a data-bearing change. It can mean
		// the container moved or was removed, so the watch push must remain.
		return parser.ChangedPathDataBearing, dbPath
	}
}

func (spec openCodeProviderSpec) dbPathForEvent(root, path string) (string, bool) {
	path = filepath.Clean(path)
	for _, suffix := range []string{"-wal", "-shm"} {
		path = strings.TrimSuffix(path, suffix)
	}
	name := filepath.Base(path)
	if !parser.ReconciliationScopeSamePath(
		parser.CleanReconciliationScopeRoot(filepath.Dir(path)),
		parser.CleanReconciliationScopeRoot(root),
	) || !spec.format.MatchesDBName(name) {
		return "", false
	}
	if strings.EqualFold(name, spec.format.DBName) {
		name = spec.format.DBName
	}
	return filepath.Join(root, name), true
}

func (s OpenCodeFormatSourceSet) sourceForRawID(ctx context.Context, root, sessionID string) (parser.SourceRef, bool) {
	path := s.spec.find(ctx, root, sessionID)
	if path == "" {
		return parser.SourceRef{}, false
	}
	return s.sourceRef(ctx, root, path, false)
}

func (s OpenCodeFormatSourceSet) sourceRef(ctx context.Context,
	root string,
	path string,
	promoteVirtual bool,
) (parser.SourceRef, bool) {
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	if dbPath, sessionID, ok := s.spec.parseVirtual(path); ok {
		if _, under := parser.RelUnder(root, dbPath); !under {
			return parser.SourceRef{}, false
		}
		if promoteVirtual {
			if selected := s.spec.find(ctx, root, sessionID); selected != "" &&
				selected != path {
				return s.sourceRef(ctx, root, selected, false)
			}
		}
		if !OpenCodeSQLiteSessionExists(ctx, dbPath, sessionID) {
			return parser.SourceRef{}, false
		}
		return s.newSourceRef(root, path, ""), true
	}
	if !s.isStorageSessionPath(root, path, true) {
		return parser.SourceRef{}, false
	}
	return s.sourceRefFromStoragePath(root, path)
}

func (s OpenCodeFormatSourceSet) sourceRefFromStoragePath(
	root string,
	path string,
) (parser.SourceRef, bool) {
	if !s.isStorageSessionPath(root, path, false) {
		return parser.SourceRef{}, false
	}
	return s.newSourceRef(root, path, openCodeSessionProject(path)), true
}

func (s OpenCodeFormatSourceSet) newSourceRef(
	root string,
	path string,
	project string,
) parser.SourceRef {
	return parser.SourceRef{
		Provider:       s.spec.agent,
		Key:            path,
		DisplayPath:    path,
		FingerprintKey: path,
		ProjectHint:    project,
		Opaque: OpenCodeFormatSource{
			Root: root,
			Path: path,
		},
	}
}

func (s OpenCodeFormatSourceSet) isStorageSessionPath(
	root string,
	path string,
	requireExisting bool,
) bool {
	rel, ok := parser.RelUnder(root, path)
	if !ok {
		return false
	}
	src := s.spec.resolve(root)
	if src.Mode != parser.OpenCodeSourceStorage {
		return false
	}
	parts := strings.Split(rel, string(filepath.Separator))
	return len(parts) == 4 &&
		parts[0] == "storage" &&
		parts[1] == filepath.Base(src.SessionRoot) &&
		strings.HasSuffix(parts[3], ".json") &&
		(!requireExisting || parser.IsRegularFile(path))
}

func readOpenCodeProviderStorageSessionID(path string) string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	var data struct {
		SessionID string `json:"sessionID"`
	}
	if err := json.Unmarshal(raw, &data); err != nil {
		return ""
	}
	return data.SessionID
}

func findOpenCodeProviderStorageSessionIDByMessageID(
	openCodeDir, messageID string,
) string {
	messageRoot := filepath.Join(openCodeDir, "storage", "message")
	entries, err := os.ReadDir(messageRoot)
	if err != nil {
		return ""
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		path := filepath.Join(messageRoot, entry.Name(), messageID+".json")
		if info, err := os.Stat(path); err == nil && !info.IsDir() {
			return entry.Name()
		}
	}
	return ""
}

func OpenCodeFormatProviderCapabilities() parser.Capabilities {
	return parser.Capabilities{
		Source: parser.SourceCapabilities{
			DiscoverSources:       parser.CapabilitySupported,
			StreamingDiscovery:    parser.CapabilitySupported,
			WatchSources:          parser.CapabilitySupported,
			ClassifyChangedPath:   parser.CapabilitySupported,
			ChangedPathRelevance:  parser.CapabilitySupported,
			FindSource:            parser.CapabilitySupported,
			CompositeFingerprint:  parser.CapabilitySupported,
			IncrementalAppend:     parser.CapabilityNotApplicable,
			MultiSessionSource:    parser.CapabilityNotApplicable,
			SharedContainerSource: parser.CapabilitySupported,
			PerSessionErrors:      parser.CapabilityNotApplicable,
			ExcludedSessions:      parser.CapabilityNotApplicable,
			ForceReplaceOnParse:   parser.CapabilityNotApplicable,
		},
		Content: parser.ContentCapabilities{
			FirstMessage:         parser.CapabilitySupported,
			SessionName:          parser.CapabilitySupported,
			Cwd:                  parser.CapabilitySupported,
			Relationships:        parser.CapabilitySupported,
			Thinking:             parser.CapabilitySupported,
			ToolCalls:            parser.CapabilitySupported,
			PerMessageTokenUsage: parser.CapabilitySupported,
			Model:                parser.CapabilitySupported,
		},
		Sync: parser.ProviderSyncSemantics{
			UnchangedResults: parser.UnchangedResultMTimeAndHash,
			// The per-session digest is the only signal that sees a deleted
			// child, so freshness must consult it. Containers without
			// composite support produce an empty hash, which the gate treats
			// as no constraint, preserving their previous behavior.
			FingerprintHashRequiredForFreshness: true,
		},
	}
}

// OpenCodeFormatDatabaseEntry reports whether name is the session database of an
// OpenCode-family agent.
func OpenCodeFormatDatabaseEntry(agent parser.AgentType, name string) bool {
	format := OpenCodeProviderSpecForAgent(agent).format
	return format.DBName != "" && format.MatchesDBName(name)
}
