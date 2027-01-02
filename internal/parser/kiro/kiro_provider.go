package kiro

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"go.kenn.io/agentsview/internal/jsonutil"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/sourceset"
)

var _ parser.Provider = (*kiroProvider)(nil)

type kiroProviderFactory struct {
	def parser.AgentDef
}

func NewProviderFactory(def parser.AgentDef) parser.ProviderFactory {
	return kiroProviderFactory{def: parser.CloneAgentDef(def)}
}

func (f kiroProviderFactory) Definition() parser.AgentDef {
	return parser.CloneAgentDef(f.def)
}

func (f kiroProviderFactory) Capabilities() parser.Capabilities {
	return kiroProviderCapabilities()
}

func (f kiroProviderFactory) NewProvider(cfg parser.ProviderConfig) parser.Provider {
	cfg = cfg.Clone()
	return &kiroProvider{
		Def:     parser.CloneAgentDef(f.def),
		Caps:    kiroProviderCapabilities(),
		Config:  cfg,
		sources: newKiroSourceSet(cfg.Roots),
	}
}

type kiroProvider struct {
	parser.ProviderBase
	sources kiroSourceSet
}

func (p *kiroProvider) Discover(ctx context.Context) ([]parser.SourceRef, error) {
	return p.sources.Discover(ctx)
}

func (p *kiroProvider) DiscoverEach(ctx context.Context, yield func(parser.SourceRef) error) error {
	return p.sources.DiscoverEach(ctx, yield)
}

func (p *kiroProvider) WatchPlan(ctx context.Context) (parser.WatchPlan, error) {
	return p.sources.WatchPlan(ctx)
}

func (p *kiroProvider) SourcesForChangedPath(
	ctx context.Context,
	req parser.ChangedPathRequest,
) ([]parser.SourceRef, error) {
	return p.sources.SourcesForChangedPath(ctx, req)
}

func (p *kiroProvider) StoredSourceHintScopes(
	req parser.ChangedPathRequest,
) []parser.StoredSourceHintScope {
	return p.sources.StoredSourceHintScopes(req)
}

func (p *kiroProvider) FindSource(
	ctx context.Context,
	req parser.FindSourceRequest,
) (parser.SourceRef, bool, error) {
	req = parser.ProviderFindRequestWithRawSessionID(p.Def, req)
	return p.sources.FindSource(ctx, req)
}

func (p *kiroProvider) Fingerprint(
	ctx context.Context,
	source parser.SourceRef,
) (parser.SourceFingerprint, error) {
	return p.sources.Fingerprint(ctx, source)
}

func (p *kiroProvider) ReconciliationSourceRank(
	source parser.SourceRef,
) parser.ReconciliationSourceRank {
	return p.sources.sourceRank(source)
}

func (p *kiroProvider) PreservedSessionIDs(source parser.SourceRef) []string {
	src, ok := p.sources.sourceFromRef(source)
	if !ok || len(src.PreservedIDs) == 0 {
		return nil
	}
	return append([]string(nil), src.PreservedIDs...)
}

func (p *kiroProvider) PersistentArchiveSource(
	path string, fullSessionID string,
) (string, bool) {
	rawSessionID := parser.ProviderRawSessionIDFromFull(p.Def, fullSessionID)
	for _, root := range p.sources.roots {
		source, ok := p.sources.sourceRef(root, path, true)
		if !ok {
			continue
		}
		src, ok := p.sources.sourceFromRef(source)
		if ok && src.Kind == kiroSourceSQLiteSession &&
			rawSessionID != "" && src.SessionID == rawSessionID {
			return src.DBPath, true
		}
	}
	return "", false
}

func (p *kiroProvider) Parse(
	ctx context.Context,
	req parser.ParseRequest,
) (parser.ParseOutcome, error) {
	if err := ctx.Err(); err != nil {
		return parser.ParseOutcome{}, err
	}
	src, ok := p.sources.sourceFromRef(req.Source)
	if !ok {
		return parser.ParseOutcome{}, errors.New("kiro source path unavailable")
	}
	machine := parser.FirstNonEmptyJSONLString(req.Machine, p.Config.Machine)
	switch src.Kind {
	case kiroSourceSQLiteDB:
		return p.parseSQLiteDB(ctx, src, machine)
	case kiroSourceSQLiteSession:
		return p.parseSQLiteSession(ctx, src, machine, req.Fingerprint)
	case kiroSourceCurrentJSONL, kiroSourceSubagentJSONL:
		return p.parseCurrentJSONL(ctx, src, machine, req.Fingerprint)
	default:
		return p.parseLegacyJSONL(ctx, src, machine, req.Fingerprint)
	}
}

func (p *kiroProvider) parseCurrentJSONL(
	ctx context.Context, src kiroSource, machine string,
	fingerprint parser.SourceFingerprint,
) (parser.ParseOutcome, error) {
	sess, msgs, err := p.parseCurrentSessionContext(ctx, src, machine)
	if err != nil {
		return parser.ParseOutcome{}, err
	}
	if sess == nil {
		return parser.ParseOutcome{ResultSetComplete: true, SkipReason: parser.SkipNoSession}, nil
	}
	if fingerprint.Size > 0 {
		sess.File.Size = fingerprint.Size
	}
	if fingerprint.MTimeNS > 0 {
		sess.File.Mtime = fingerprint.MTimeNS
	}
	if fingerprint.Hash != "" {
		sess.File.Hash = fingerprint.Hash
	}
	return parser.ParseOutcome{Results: []parser.ParseResultOutcome{{
		Result:      parser.ParseResult{Session: *sess, Messages: msgs},
		DataVersion: parser.DataVersionCurrent,
	}}, ResultSetComplete: true}, nil
}

func (p *kiroProvider) parseSQLiteDB(
	ctx context.Context,
	src kiroSource,
	machine string,
) (parser.ParseOutcome, error) {
	if _, err := os.Stat(src.DBPath); err != nil {
		if os.IsNotExist(err) {
			// The entire backing DB file is gone. Preserve the container's
			// stored sessions (the SQLite store is a persistent archive) by
			// skipping without ForceReplace, which would otherwise delete every
			// stored session discovered from this DB.
			return parser.ParseOutcome{
				ResultSetComplete: true,
				SkipReason:        parser.SkipNoSession,
			}, nil
		}
		return parser.ParseOutcome{}, fmt.Errorf("stat %s: %w", src.DBPath, err)
	}
	store, err := OpenKiroSQLiteStore(src.DBPath)
	if err != nil {
		return parser.ParseOutcome{}, err
	}
	defer store.Close()
	metas, err := store.ListSessionMeta(ctx)
	if err != nil {
		return parser.ParseOutcome{}, err
	}
	results := make([]parser.ParseResultOutcome, 0, len(metas))
	var sourceErrs []parser.SourceError
	for _, meta := range metas {
		if src.SessionIDsSet {
			if _, ok := src.SessionIDs[meta.SessionID]; !ok {
				continue
			}
		}
		if err := ctx.Err(); err != nil {
			return parser.ParseOutcome{}, err
		}
		sess, msgs, err := store.ParseSession(ctx, meta.SessionID, machine)
		if err != nil {
			sourceErrs = append(sourceErrs, parser.SourceError{
				SourceKey:   meta.VirtualPath,
				DisplayPath: meta.VirtualPath,
				SessionID:   "kiro:" + meta.SessionID,
				Err:         err,
				Retryable:   true,
			})
			continue
		}
		if sess == nil {
			continue
		}
		results = append(results, parser.ParseResultOutcome{
			Result: parser.ParseResult{
				Session:  *sess,
				Messages: msgs,
			},
			DataVersion: parser.DataVersionCurrent,
		})
	}
	if len(results) == 0 && len(sourceErrs) == 0 {
		return parser.ParseOutcome{
			ResultSetComplete: true,
			ForceReplace:      !src.SessionIDsSet,
			SkipReason:        parser.SkipNoSession,
		}, nil
	}
	return parser.ParseOutcome{
		Results:           results,
		SourceErrors:      sourceErrs,
		ResultSetComplete: true,
		ForceReplace:      !src.SessionIDsSet,
	}, nil
}

func (p *kiroProvider) parseSQLiteSession(
	ctx context.Context,
	src kiroSource,
	machine string,
	fingerprint parser.SourceFingerprint,
) (parser.ParseOutcome, error) {
	if _, err := os.Stat(src.DBPath); err != nil {
		if os.IsNotExist(err) {
			// The entire backing DB file is gone. Preserve the stored sessions
			// (the SQLite store is a persistent archive) by skipping without
			// ForceReplace, which would otherwise delete every stored session
			// for this source. The sql.ErrNoRows case below keeps ForceReplace
			// because the DB is present and the row was genuinely removed.
			return parser.ParseOutcome{
				ResultSetComplete: true,
				SkipReason:        parser.SkipNoSession,
			}, nil
		}
		return parser.ParseOutcome{}, fmt.Errorf("stat %s: %w", src.DBPath, err)
	}
	sess, msgs, err := parseKiroSQLiteSession(ctx, src.DBPath, src.SessionID, machine)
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
	if fingerprint.Hash != "" {
		sess.File.Hash = fingerprint.Hash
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
		ForceReplace:      true,
	}, nil
}

func (p *kiroProvider) parseLegacyJSONL(
	ctx context.Context,
	src kiroSource,
	machine string,
	fingerprint parser.SourceFingerprint,
) (parser.ParseOutcome, error) {
	sess, msgs, err := p.parseLegacySessionContext(ctx, src.Path, machine)
	if err != nil {
		return parser.ParseOutcome{}, err
	}
	if sess == nil {
		return parser.ParseOutcome{
			ResultSetComplete: true,
			SkipReason:        parser.SkipNoSession,
		}, nil
	}
	if fingerprint.Hash != "" {
		sess.File.Hash = fingerprint.Hash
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

type kiroSourceKind uint8

const (
	kiroSourceLegacyJSONL kiroSourceKind = iota
	kiroSourceSQLiteDB
	kiroSourceSQLiteSession
	kiroSourceCurrentJSONL
	// kiroSourceSubagentJSONL is a subagent transcript kiro-cli writes at
	// sess_<id>/sub-executions/<subSessionId>.jsonl. Each one is its own
	// source and session, kiro:<subSessionId>.
	kiroSourceSubagentJSONL
)

type kiroSource struct {
	Root            string
	Path            string
	DBPath          string
	SessionID       string
	Kind            kiroSourceKind
	SessionIDs      map[string]struct{}
	SessionIDsSet   bool
	SessionIDsTotal int
	PreservedIDs    []string
}

type kiroSourceSet struct {
	roots     []string
	planCache *kiroChangedPlanCache
	readDir   func(string) ([]os.DirEntry, error)
}

type kiroChangedPlanCache struct {
	mu        sync.Mutex
	key       string
	winners   map[string]parser.SourceRef
	databases []parser.SourceRef
}

func newKiroSourceSet(roots []string) kiroSourceSet {
	return kiroSourceSet{
		roots:     sourceset.CleanJSONLRoots(roots),
		planCache: &kiroChangedPlanCache{},
		readDir:   os.ReadDir,
	}
}

func (s kiroSourceSet) Discover(ctx context.Context) ([]parser.SourceRef, error) {
	winners, databases, planErr := s.sourcePlan(ctx)
	if planErr != nil {
		if _, incomplete := errors.AsType[parser.DiscoveryIncompleteError](planErr); !incomplete {
			return nil, planErr
		}
	}
	sources := make([]parser.SourceRef, 0, len(winners)+len(databases))
	seen := make(map[string]struct{})
	for _, source := range databases {
		parser.AddJSONLSource(source, &sources, seen)
	}
	for _, source := range winners {
		if src, ok := s.sourceFromRef(source); ok && src.Kind == kiroSourceSQLiteSession {
			continue
		}
		parser.AddJSONLSource(source, &sources, seen)
	}
	parser.SortJSONLSources(sources)
	return sources, planErr
}

// sourcePlan is the single Kiro authority used before normal workers are
// started. Physical SQLite sources carry the member allowlist selected here.
func (s kiroSourceSet) sourcePlan(ctx context.Context) (map[string]parser.SourceRef, []parser.SourceRef, error) {
	candidates := make(map[string][]parser.SourceRef)
	databases := make([]parser.SourceRef, 0)
	// Check every root before failing so a permission denial, which sync
	// degrades to a warning, cannot hide a corrupt database in a later root.
	// A failed plan is discarded whole, so arbitration never sees a partial
	// candidate set; isolated damaged legacy sidecars surface as
	// DiscoveryIncompleteError so clean sibling sessions still sync while
	// preventing tombstones.
	planRoot := func(root string) (error, error) {
		dbPath, dbPathErr := kiroSQLiteDBPathChecked(root)
		if dbPathErr != nil {
			return dbPathErr, nil
		}
		if dbPath != "" {
			dbSource := s.newSourceRef(root, dbPath, dbPath, "", kiroSourceSQLiteDB)
			metas, err := ListKiroSQLiteSessionMeta(ctx, dbPath)
			if err != nil {
				return fmt.Errorf("list Kiro SQLite sessions in %s: %w", dbPath, err), nil
			}
			dbSourceSrc, ok := s.sourceFromRef(dbSource)
			if !ok {
				return fmt.Errorf("kiro SQLite source unavailable: %s", dbPath), nil
			}
			dbSourceSrc.SessionIDsTotal = len(metas)
			dbSource.Opaque = dbSourceSrc
			for _, meta := range metas {
				member := s.newSourceRef(root, meta.VirtualPath, dbPath, meta.SessionID, kiroSourceSQLiteSession)
				member.DiscoveryMTimeNS = meta.FileMtime
				candidates[meta.SessionID] = append(candidates[meta.SessionID], member)
			}
			databases = append(databases, dbSource)
		}
		currentFiles, err := s.discoverCurrentJSONL(root)
		if err != nil {
			return err, nil
		}
		for _, file := range currentFiles {
			if source, ok := s.sourceRef(root, file.Path, false); ok {
				if _, id, ok := kiroCurrentPathUnderRoot(root, file.Path); ok {
					s.setSourceMTime(&source)
					candidates[id] = append(candidates[id], source)
				}
			}
			subagents, err := s.discoverSubagentJSONL(root, file.Path)
			if err != nil {
				return err, nil
			}
			for _, source := range subagents {
				s.setSourceMTime(&source)
				candidates[source.Key] = append(candidates[source.Key], source)
			}
		}
		legacyFiles, err := s.discoverLegacyJSONL(root)
		var rootPartialErr error
		if err != nil {
			if _, incomplete := errors.AsType[parser.DiscoveryIncompleteError](err); incomplete {
				rootPartialErr = err
			} else {
				return err, nil
			}
		}
		for _, file := range legacyFiles {
			id := KiroSessionIDFromPath(file.Path)
			if id == "" {
				continue
			}
			if source, ok := s.sourceRef(root, file.Path, false); ok {
				s.setSourceMTime(&source)
				candidates[id] = append(candidates[id], source)
			}
		}
		return nil, rootPartialErr
	}
	var planErr, partialErr error
	for _, root := range s.roots {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		rErr, rPartial := planRoot(root)
		planErr = errors.Join(planErr, rErr)
		partialErr = errors.Join(partialErr, rPartial)
	}
	if planErr != nil {
		return nil, nil, planErr
	}
	winners := make(map[string]parser.SourceRef, len(candidates))
	for id, list := range candidates {
		if winner, ok := s.bestSource(list); ok {
			winners[id] = winner
		}
	}
	for i := range databases {
		src, _ := s.sourceFromRef(databases[i])
		src.SessionIDs = make(map[string]struct{})
		src.PreservedIDs = nil
		for id, winner := range winners {
			winnerSrc, ok := s.sourceFromRef(winner)
			if !ok {
				continue
			}
			if winnerSrc.Kind == kiroSourceSQLiteSession && parser.SamePath(winnerSrc.DBPath, src.DBPath) {
				src.SessionIDs[id] = struct{}{}
				continue
			}
			src.PreservedIDs = append(src.PreservedIDs, "kiro:"+id)
		}
		sort.Strings(src.PreservedIDs)
		if src.SessionIDsTotal > 0 && len(src.SessionIDs) < src.SessionIDsTotal {
			src.SessionIDsSet = true
		} else {
			src.SessionIDs = nil
			src.SessionIDsSet = false
		}
		databases[i].Opaque = src
	}
	return winners, databases, partialErr
}

func (s kiroSourceSet) setSourceMTime(source *parser.SourceRef) {
	if source.DiscoveryMTimeNS != 0 {
		return
	}
	if src, ok := s.sourceFromRef(*source); ok {
		if info, err := os.Stat(src.Path); err == nil {
			source.DiscoveryMTimeNS = info.ModTime().UnixNano()
		}
	}
}

func (s kiroSourceSet) DiscoverEach(ctx context.Context, yield func(parser.SourceRef) error) error {
	// Join every root failure so a permission denial, which sync degrades
	// to a warning, cannot hide a later non-permission failure.
	var discoveryErr error
	for _, root := range s.roots {
		if err := ctx.Err(); err != nil {
			return err
		}
		dbPath, dbPathErr := kiroSQLiteDBPathChecked(root)
		if dbPathErr != nil {
			discoveryErr = errors.Join(discoveryErr, dbPathErr)
			continue
		}
		if dbPath != "" {
			store, err := OpenKiroSQLiteStore(dbPath)
			if err != nil {
				discoveryErr = errors.Join(discoveryErr, err)
				continue
			}
			err = store.ForEachSessionMeta(ctx, func(meta KiroSQLiteSessionMeta) error {
				source := s.newSourceRef(
					root, meta.VirtualPath, dbPath, meta.SessionID,
					kiroSourceSQLiteSession,
				)
				source.DiscoveryMTimeNS = meta.FileMtime
				return yield(source)
			})
			closeErr := store.Close()
			if err != nil {
				discoveryErr = errors.Join(discoveryErr, err)
				continue
			}
			if closeErr != nil {
				discoveryErr = errors.Join(discoveryErr, closeErr)
				continue
			}
		}
		if err := s.discoverLegacyJSONLEach(ctx, root, yield); err != nil {
			discoveryErr = errors.Join(discoveryErr, err)
			if _, incomplete := errors.AsType[parser.DiscoveryIncompleteError](err); !incomplete {
				continue
			}
		}
		if err := s.discoverCurrentJSONLEach(ctx, root, yield); err != nil {
			discoveryErr = errors.Join(discoveryErr, err)
			continue
		}
	}
	return discoveryErr
}

func (s kiroSourceSet) WatchPlan(context.Context) (parser.WatchPlan, error) {
	roots := make([]parser.WatchRoot, 0, len(s.roots))
	for _, root := range s.roots {
		roots = append(roots, parser.WatchRoot{
			Path:         root,
			Recursive:    true,
			IncludeGlobs: []string{"*.jsonl", "*.json", "messages.jsonl", "session.json", kiroSQLiteDBName, kiroSQLiteDBName + "-*"},
			DebounceKey:  string(parser.AgentKiro) + ":root:" + root,
		})
	}
	return parser.WatchPlan{Roots: roots}, nil
}

func (s kiroSourceSet) SourcesForChangedPath(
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
		source, ok := s.sourceRefForChangedPath(root, req.Path)
		if !ok {
			continue
		}
		winners, databases, planErr := s.sourcePlanForChangedPath(ctx, req, source)
		if planErr != nil {
			if _, incomplete := errors.AsType[parser.DiscoveryIncompleteError](planErr); !incomplete {
				return nil, planErr
			}
		}
		current, _ := s.sourceFromRef(source)
		sources := make([]parser.SourceRef, 0, 2)
		if current.Kind == kiroSourceSQLiteDB {
			for _, database := range databases {
				db, ok := s.sourceFromRef(database)
				if ok && parser.SamePath(db.DBPath, current.DBPath) {
					sources = append(sources, database)
					break
				}
			}
		} else {
			id := current.SessionID
			if id == "" {
				id = KiroSessionIDFromPath(current.Path)
			}
			if winner, ok := winners[id]; ok {
				sources = append(sources, winner)
			}
			if current.Kind == kiroSourceCurrentJSONL && filepath.Base(req.Path) == "session.json" {
				// Subagents take their working directory from session.json.
				subagents, err := s.subagentWinners(ctx, root, current.Path)
				if err != nil {
					return nil, err
				}
				sources = append(sources, subagents...)
			}
		}
		if planErr == nil {
			tombstones, err := s.changedPathTombstones(ctx, root, source, req.StoredSourcePaths, winners)
			if err != nil {
				return nil, err
			}
			sources = append(sources, tombstones...)
		}
		return sources, planErr
	}
	return nil, nil
}

func (s kiroSourceSet) sourcePlanForChangedPath(
	ctx context.Context, req parser.ChangedPathRequest, changed parser.SourceRef,
) (map[string]parser.SourceRef, []parser.SourceRef, error) {
	changedSrc, ok := s.sourceFromRef(changed)
	if !ok {
		return nil, nil, nil
	}
	if changedSrc.Kind != kiroSourceSQLiteDB {
		id := changedSrc.SessionID
		if id == "" {
			id = KiroSessionIDFromPath(changedSrc.Path)
		}
		winner, found, err := s.sourceForSession(ctx, id, changed)
		if err != nil {
			return nil, nil, err
		}
		if !found {
			return map[string]parser.SourceRef{}, nil, nil
		}
		return map[string]parser.SourceRef{id: winner}, nil, nil
	}
	if s.planCache == nil {
		return s.sourcePlan(ctx)
	}
	key := kiroChangedPlanCacheKey(req)
	s.planCache.mu.Lock()
	if s.planCache.key == key {
		winners, databases := s.planCache.winners, s.planCache.databases
		s.planCache.mu.Unlock()
		return winners, databases, nil
	}
	s.planCache.mu.Unlock()

	winners, databases, err := s.sourcePlan(ctx)
	if err != nil {
		if _, incomplete := errors.AsType[parser.DiscoveryIncompleteError](err); incomplete {
			return winners, databases, err
		}
		return nil, nil, err
	}
	s.planCache.mu.Lock()
	s.planCache.key = key
	s.planCache.winners = winners
	s.planCache.databases = databases
	s.planCache.mu.Unlock()
	return winners, databases, nil
}

func (s kiroSourceSet) sourceForSession(
	ctx context.Context, sessionID string, changed parser.SourceRef,
) (parser.SourceRef, bool, error) {
	if err := ctx.Err(); err != nil {
		return parser.SourceRef{}, false, err
	}
	if sessionID == "" {
		return parser.SourceRef{}, false, nil
	}
	var candidates []parser.SourceRef
	changedSrc, changedOK := s.sourceFromRef(changed)
	if changedOK && changedSrc.Kind != kiroSourceSQLiteDB && kiroSourceExists(ctx, changed) {
		s.setSourceMTime(&changed)
		candidates = append(candidates, changed)
	}
	// A subagent's copies in other roots sit under the same session
	// directory, which bounds the lookup.
	subagentSession := ""
	if changedOK && changedSrc.Kind == kiroSourceSubagentJSONL {
		_, subagentSession, _ = kiroSubagentPathUnderRoot(changedSrc.Root, changedSrc.Path)
	}
	for _, root := range s.roots {
		if err := ctx.Err(); err != nil {
			return parser.SourceRef{}, false, err
		}
		dbPath, err := kiroSQLiteDBPathChecked(root)
		if err != nil {
			return parser.SourceRef{}, false, err
		}
		if dbPath != "" {
			meta, found, err := KiroSQLiteSessionMetaForID(ctx, dbPath, sessionID)
			if err != nil {
				return parser.SourceRef{}, false, fmt.Errorf(
					"find Kiro SQLite session %s: %w", sessionID, err,
				)
			}
			if found {
				source := s.newSourceRef(
					root, meta.VirtualPath, dbPath, sessionID,
					kiroSourceSQLiteSession,
				)
				source.DiscoveryMTimeNS = meta.FileMtime
				candidates = append(candidates, source)
			}
		}
		currentFiles, err := s.discoverCurrentJSONLForSession(root, sessionID)
		if err != nil {
			return parser.SourceRef{}, false, err
		}
		for _, file := range currentFiles {
			if source, ok := s.sourceRef(root, file.Path, false); ok {
				s.setSourceMTime(&source)
				candidates = append(candidates, source)
			}
		}
		if subagentSession != "" {
			sessions, err := s.discoverCurrentJSONLForSession(root, subagentSession)
			if err != nil {
				return parser.SourceRef{}, false, err
			}
			for _, file := range sessions {
				path := kiroSubagentTranscriptPath(file.Path, sessionID)
				if !kiroRegularFileUnderRoot(root, path) {
					continue
				}
				if source, ok := s.sourceRef(root, path, false); ok {
					s.setSourceMTime(&source)
					candidates = append(candidates, source)
				}
			}
		}
		legacySources, err := s.legacySourcesForSession(ctx, root, sessionID, changed)
		if err != nil {
			return parser.SourceRef{}, false, err
		}
		for _, source := range legacySources {
			s.setSourceMTime(&source)
			candidates = append(candidates, source)
		}
	}
	winner, found := s.bestSource(candidates)
	return winner, found, nil
}

// legacySourcesForSession resolves the legacy transcripts that can carry
// sessionID with bounded exact-path probes: legacy identity is derived from
// the file name, so only <root>/<id>.jsonl and <root>/cli/<id>.jsonl qualify.
func (s kiroSourceSet) legacySourcesForSession(ctx context.Context,
	root, sessionID string, changed parser.SourceRef,
) ([]parser.SourceRef, error) {
	root = filepath.Clean(root)
	paths := make(map[string]struct{})
	if changedSrc, ok := s.sourceFromRef(changed); ok &&
		changedSrc.Kind == kiroSourceLegacyJSONL &&
		parser.SamePath(changedSrc.Root, root) &&
		kiroSourceExists(ctx, changed) &&
		KiroSessionIDFromPath(changedSrc.Path) == sessionID {
		paths[filepath.Clean(changedSrc.Path)] = struct{}{}
	}
	if parser.IsValidSessionID(sessionID) {
		for _, dir := range []string{root, filepath.Join(root, "cli")} {
			candidate := filepath.Join(dir, sessionID+".jsonl")
			regular, err := kiroRegularFileUnderRootChecked(root, candidate)
			if err != nil {
				return nil, fmt.Errorf(
					"probe Kiro legacy transcript %s: %w", candidate, err,
				)
			}
			if regular {
				paths[candidate] = struct{}{}
			}
		}
	}
	sources := make([]parser.SourceRef, 0, len(paths))
	for path := range paths {
		if source, ok := s.sourceRef(root, path, false); ok {
			sources = append(sources, source)
		}
	}
	return sources, nil
}

func kiroChangedPlanCacheKey(req parser.ChangedPathRequest) string {
	info, err := os.Stat(req.Path)
	if err != nil {
		return fmt.Sprintf("%s\x00%s\x00%s\x00missing", req.WatchRoot, req.Path, req.EventKind)
	}
	return fmt.Sprintf(
		"%s\x00%s\x00%s\x00%d\x00%d",
		req.WatchRoot, req.Path, req.EventKind, info.Size(), info.ModTime().UnixNano(),
	)
}

func (s kiroSourceSet) StoredSourceHintScopes(
	req parser.ChangedPathRequest,
) []parser.StoredSourceHintScope {
	for _, root := range s.roots {
		if req.WatchRoot != "" && !parser.SamePath(req.WatchRoot, root) {
			continue
		}
		source, ok := s.sourceRefForChangedPath(root, req.Path)
		if !ok {
			continue
		}
		src, ok := s.sourceFromRef(source)
		if !ok {
			return nil
		}
		switch src.Kind {
		case kiroSourceSQLiteDB:
			return []parser.StoredSourceHintScope{{
				Path: src.DBPath, IncludeVirtualMembers: true,
			}}
		case kiroSourceSQLiteSession, kiroSourceLegacyJSONL:
			return []parser.StoredSourceHintScope{{Path: src.Path}}
		case kiroSourceCurrentJSONL, kiroSourceSubagentJSONL:
			return []parser.StoredSourceHintScope{{Path: src.Path}}
		}
		return nil
	}
	return nil
}

// changedPathTombstones emits a per-session source for every stored Kiro SQLite
// member whose row is gone from a still-present database. The whole-DB source
// re-writes the surviving rows; these let a row deleted from a present database
// be force-replaced out of the archive, matching the db-backed providers.
// A vanished database file yields no tombstones, preserving the stored sessions
// (per the persistent-archive rule).
func (s kiroSourceSet) changedPathTombstones(ctx context.Context,
	root string,
	changed parser.SourceRef,
	storedPaths []string,
	winners map[string]parser.SourceRef,
) ([]parser.SourceRef, error) {
	src, ok := s.sourceFromRef(changed)
	if !ok || src.Kind != kiroSourceSQLiteDB || !parser.IsRegularFile(src.DBPath) {
		return nil, nil
	}
	var tombstones []parser.SourceRef
	seen := make(map[string]struct{})
	for _, stored := range storedPaths {
		ref, ok := s.sourceRef(root, stored, true)
		if !ok {
			continue
		}
		member, ok := ref.Opaque.(kiroSource)
		if !ok || member.Kind != kiroSourceSQLiteSession {
			continue
		}
		if !parser.SamePath(member.DBPath, src.DBPath) {
			continue
		}
		exists, err := KiroSQLiteSessionExistsWithError(ctx, member.DBPath, member.SessionID)
		if err != nil {
			return nil, fmt.Errorf("check Kiro SQLite session %s: %w", member.SessionID, err)
		}
		if exists {
			continue
		}
		if winner, ok := winners[member.SessionID]; ok {
			if winnerSrc, winnerOK := s.sourceFromRef(winner); winnerOK &&
				(winnerSrc.Kind != kiroSourceSQLiteSession || !parser.SamePath(winnerSrc.DBPath, member.DBPath)) {
				tombstones = append(tombstones, winner)
			}
			continue
		}
		if _, dup := seen[member.Path]; dup {
			continue
		}
		seen[member.Path] = struct{}{}
		tombstones = append(tombstones, ref)
	}
	return tombstones, nil
}

func (s kiroSourceSet) FindSource(
	ctx context.Context,
	req parser.FindSourceRequest,
) (parser.SourceRef, bool, error) {
	if err := ctx.Err(); err != nil {
		return parser.SourceRef{}, false, err
	}
	var hinted []parser.SourceRef
	for _, path := range []string{req.StoredFilePath, req.FingerprintKey} {
		if path == "" {
			continue
		}
		for _, root := range s.roots {
			if source, ok := s.sourceRef(root, path, true); ok {
				if req.RequireFreshSource && !kiroSourceExists(ctx, source) {
					continue
				}
				if req.RawSessionID == "" {
					return source, true, nil
				}
				if sourceMatchesKiroSession(source, req.RawSessionID) {
					if req.PreferStoredSource {
						return source, true, nil
					}
					hinted = append(hinted, source)
				}
			}
		}
	}
	if req.RawSessionID == "" {
		return parser.SourceRef{}, false, nil
	}
	var candidates []parser.SourceRef
	candidates = append(candidates, hinted...)
	for _, root := range s.roots {
		dbPath, dbPathErr := kiroSQLiteDBPathChecked(root)
		if dbPathErr != nil {
			return parser.SourceRef{}, false, dbPathErr
		}
		if dbPath != "" {
			exists, err := KiroSQLiteSessionExistsWithError(ctx, dbPath, req.RawSessionID)
			if err != nil {
				return parser.SourceRef{}, false, fmt.Errorf(
					"find Kiro SQLite session %s: %w", req.RawSessionID, err,
				)
			}
			if exists {
				candidates = append(candidates, s.newSourceRef(
					root, KiroSQLiteVirtualPath(dbPath, req.RawSessionID), dbPath,
					req.RawSessionID, kiroSourceSQLiteSession,
				))
			}
		}
		currentFiles, err := s.discoverCurrentJSONL(root)
		if err != nil {
			return parser.SourceRef{}, false, err
		}
		for _, file := range currentFiles {
			_, id, ok := kiroCurrentPathUnderRoot(root, file.Path)
			if !ok {
				continue
			}
			path := file.Path
			if id != req.RawSessionID {
				if !isKiroSubagentID(req.RawSessionID) {
					continue
				}
				path = kiroSubagentTranscriptPath(file.Path, req.RawSessionID)
				if !kiroRegularFileUnderRoot(root, path) {
					continue
				}
			}
			if source, ok := s.sourceRef(root, path, false); ok {
				candidates = append(candidates, source)
			}
		}
		if path := s.legacySourceFile(root, req.RawSessionID); path != "" {
			if source, ok := s.sourceRef(root, path, false); ok {
				candidates = append(candidates, source)
			}
		}
		legacyFiles, err := s.discoverLegacyJSONL(root)
		if err != nil {
			return parser.SourceRef{}, false, err
		}
		for _, file := range legacyFiles {
			if KiroSessionIDFromPath(file.Path) != req.RawSessionID {
				continue
			}
			if source, ok := s.sourceRef(root, file.Path, false); ok {
				candidates = append(candidates, source)
			}
		}
	}
	if source, ok := s.bestSource(candidates); ok {
		return source, true, nil
	}
	return parser.SourceRef{}, false, nil
}

func kiroSourceExists(ctx context.Context, source parser.SourceRef) bool {
	src, ok := source.Opaque.(kiroSource)
	if !ok {
		ptr, ok := source.Opaque.(*kiroSource)
		if !ok || ptr == nil {
			return false
		}
		src = *ptr
	}
	switch src.Kind {
	case kiroSourceSQLiteSession:
		return KiroSQLiteSessionExists(ctx, src.DBPath, src.SessionID)
	case kiroSourceSQLiteDB:
		return parser.IsRegularFile(src.DBPath)
	default:
		return parser.IsRegularFile(src.Path)
	}
}

func (s kiroSourceSet) Fingerprint(
	ctx context.Context,
	source parser.SourceRef,
) (parser.SourceFingerprint, error) {
	if err := ctx.Err(); err != nil {
		return parser.SourceFingerprint{}, err
	}
	src, ok := s.sourceFromRef(source)
	if !ok {
		return parser.SourceFingerprint{}, errors.New("kiro source path unavailable")
	}
	key := parser.FirstNonEmptyJSONLString(source.FingerprintKey, source.Key, src.Path)
	if src.Kind == kiroSourceSQLiteSession {
		if _, err := os.Stat(src.DBPath); err != nil {
			if os.IsNotExist(err) {
				return parser.SourceFingerprint{Key: key}, nil
			}
			return parser.SourceFingerprint{}, fmt.Errorf("stat %s: %w", src.DBPath, err)
		}
		row, err := loadKiroSQLiteRow(ctx, src.DBPath, src.SessionID)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return parser.SourceFingerprint{Key: key}, nil
			}
			return parser.SourceFingerprint{}, err
		}
		return parser.SourceFingerprint{
			Key:     key,
			Size:    int64(len(row.value)),
			MTimeNS: row.updatedAt * 1_000_000,
		}, nil
	}
	info, err := os.Stat(src.Path)
	if err != nil {
		if os.IsNotExist(err) && src.Kind == kiroSourceSQLiteDB {
			return parser.SourceFingerprint{Key: key}, nil
		}
		return parser.SourceFingerprint{}, fmt.Errorf("stat %s: %w", src.Path, err)
	}
	if info.IsDir() {
		return parser.SourceFingerprint{}, fmt.Errorf("stat %s: source is a directory", src.Path)
	}
	fingerprint := parser.SourceFingerprint{
		Key:     key,
		Size:    info.Size(),
		MTimeNS: info.ModTime().UnixNano(),
	}
	if src.Kind == kiroSourceSQLiteDB {
		if compositeMtime, err := parser.SqliteDBCompositeMtime(
			src.DBPath, parser.SqliteDBJournalSuffixes,
		); err == nil {
			fingerprint.MTimeNS = compositeMtime
		}
		return fingerprint, nil
	}
	sidecar := ""
	switch src.Kind {
	case kiroSourceCurrentJSONL:
		if sidecar, ok := kiroCurrentSidecarPath(s.roots, src.Path); ok {
			if sideInfo, err := os.Stat(sidecar); err == nil {
				fingerprint.Size += sideInfo.Size()
				if sideInfo.ModTime().UnixNano() > fingerprint.MTimeNS {
					fingerprint.MTimeNS = sideInfo.ModTime().UnixNano()
				}
			}
		}
	case kiroSourceLegacyJSONL:
		candidate, found, sidecarErr := kiroLegacySidecarPath(s.roots, src.Path)
		if sidecarErr != nil {
			return parser.SourceFingerprint{}, sidecarErr
		}
		if found {
			sidecar = candidate
			sideInfo, statErr := os.Stat(sidecar)
			if statErr != nil {
				return parser.SourceFingerprint{}, fmt.Errorf("stat %s: %w", sidecar, statErr)
			}
			fingerprint.Size += sideInfo.Size()
			if sideInfo.ModTime().UnixNano() > fingerprint.MTimeNS {
				fingerprint.MTimeNS = sideInfo.ModTime().UnixNano()
			}
		}
	case kiroSourceSubagentJSONL:
		// A subagent reads only the working directory from its session's
		// sidecar, which its hash covers.
	case kiroSourceSQLiteDB, kiroSourceSQLiteSession:
		// SQLite sources have no JSONL sidecar.
	}
	var hash string
	switch src.Kind {
	case kiroSourceSubagentJSONL:
		hash, err = hashKiroSubagentSource(ctx, s.roots, src)
	case kiroSourceCurrentJSONL:
		sidecar = ""
		if candidate, ok := kiroCurrentSidecarPath(s.roots, src.Path); ok {
			sidecar = candidate
		}
		hash, err = hashKiroJSONLSource(ctx, src.Path, sidecar)
	case kiroSourceLegacyJSONL:
		hash, err = hashKiroJSONLSource(ctx, src.Path, sidecar)
	default:
		hash, err = sourceset.HashJSONLSourceFileContext(ctx, src.Path)
	}
	if err != nil {
		return parser.SourceFingerprint{}, err
	}
	fingerprint.Hash = hash
	return fingerprint, nil
}

func hashKiroJSONLSource(ctx context.Context, transcript, sidecar string) (string, error) {
	transcriptHash, err := sourceset.HashJSONLSourceFileContext(ctx, transcript)
	if err != nil {
		return "", err
	}
	sidecarHash := "missing"
	if sidecar != "" {
		if _, err := os.Stat(sidecar); err == nil {
			sidecarHash, err = sourceset.HashJSONLSourceFileContext(ctx, sidecar)
			if err != nil {
				return "", err
			}
		} else if !os.IsNotExist(err) {
			return "", fmt.Errorf("stat %s: %w", sidecar, err)
		}
	}
	digest := sha256.Sum256([]byte("kiro-current\x00" + transcriptHash + "\x00" + sidecarHash))
	return hex.EncodeToString(digest[:]), nil
}

// hashKiroSubagentSource hashes a subagent transcript with the working
// directory it takes from its session's session.json. The rest of
// session.json, such as the title and modification time, changes as the
// session runs but does not affect the subagent, so it is left out.
func hashKiroSubagentSource(ctx context.Context, roots []string, src kiroSource) (string, error) {
	transcriptHash, err := sourceset.HashJSONLSourceFileContext(ctx, src.Path)
	if err != nil {
		return "", err
	}
	meta, err := readKiroCurrentMeta(roots, kiroSessionTranscript(src))
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256([]byte("kiro-subagent\x00" + transcriptHash + "\x00" + meta.cwd()))
	return hex.EncodeToString(digest[:]), nil
}

func (s kiroSourceSet) sourceFromRef(source parser.SourceRef) (kiroSource, bool) {
	switch src := source.Opaque.(type) {
	case kiroSource:
		return src, src.Path != ""
	case *kiroSource:
		if src != nil && src.Path != "" {
			return *src, true
		}
	}
	for _, candidate := range []string{source.DisplayPath, source.FingerprintKey, source.Key} {
		for _, root := range s.roots {
			if ref, ok := s.sourceRef(root, candidate, true); ok {
				src := ref.Opaque.(kiroSource)
				return src, true
			}
		}
	}
	return kiroSource{}, false
}

// IsKiroSQLiteSource reports whether a Kiro source is backed by the current
// SQLite store rather than one of the JSONL layouts.
func IsKiroSQLiteSource(source parser.SourceRef) bool {
	src, ok := (kiroSourceSet{}).sourceFromRef(source)
	return ok && (src.Kind == kiroSourceSQLiteDB || src.Kind == kiroSourceSQLiteSession)
}

// KiroSQLiteSourcePresent reports whether the SQLite container for a Kiro
// source still exists at parse time.
func KiroSQLiteSourcePresent(source parser.SourceRef) bool {
	src, ok := (kiroSourceSet{}).sourceFromRef(source)
	return ok && parser.IsRegularFile(src.DBPath)
}

func (s kiroSourceSet) sourceRef(
	root, path string,
	allowMissing bool,
) (parser.SourceRef, bool) {
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	if currentPath, sessionID, ok := kiroCurrentPathUnderRoot(root, path); ok {
		if _, err := os.Lstat(currentPath); err == nil {
			if !kiroRegularFileUnderRoot(root, currentPath) {
				return parser.SourceRef{}, false
			}
		} else if !allowMissing || !kiroEventPathUnderRoot(root, currentPath) {
			return parser.SourceRef{}, false
		}
		return s.newSourceRef(root, currentPath, "", sessionID, kiroSourceCurrentJSONL), true
	}
	if _, _, ok := kiroSubagentPathUnderRoot(root, path); ok {
		if _, err := os.Lstat(path); err == nil {
			if !kiroRegularFileUnderRoot(root, path) {
				return parser.SourceRef{}, false
			}
		} else if !allowMissing || !kiroEventPathUnderRoot(root, path) {
			return parser.SourceRef{}, false
		}
		subID := strings.TrimSuffix(filepath.Base(path), ".jsonl")
		return s.newSourceRef(root, path, "", subID, kiroSourceSubagentJSONL), true
	}
	if kiroLegacyPathUnderRoot(root, path) && kiroRegularFileUnderRoot(root, path) {
		return s.newSourceRef(root, path, "", "", kiroSourceLegacyJSONL), true
	}
	if dbPath, sessionID, ok := kiroSQLiteVirtualPathParts(path); ok {
		if !kiroDBUnderRoot(root, dbPath, !allowMissing) {
			return parser.SourceRef{}, false
		}
		return s.newSourceRef(root, path, dbPath, sessionID, kiroSourceSQLiteSession), true
	}
	if kiroDBUnderRoot(root, path, !allowMissing) {
		return s.newSourceRef(root, path, path, "", kiroSourceSQLiteDB), true
	}
	if !kiroLegacyPathUnderRoot(root, path) {
		return parser.SourceRef{}, false
	}
	if !allowMissing && !kiroRegularFileUnderRoot(root, path) {
		return parser.SourceRef{}, false
	}
	return s.newSourceRef(root, path, "", "", kiroSourceLegacyJSONL), true
}

func (s kiroSourceSet) sourceRefForChangedPath(root, path string) (parser.SourceRef, bool) {
	if source, ok := s.sourceRef(root, path, false); ok {
		return source, true
	}
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	if currentPath, sessionID, ok := kiroCurrentPathForEvent(root, path); ok {
		if filepath.Base(path) == "session.json" {
			if _, err := os.Lstat(path); err == nil && !kiroRegularFileUnderRoot(root, path) {
				return parser.SourceRef{}, false
			}
		}
		if !kiroEventPathUnderRoot(root, currentPath) {
			return parser.SourceRef{}, false
		}
		return s.newSourceRef(root, currentPath, "", sessionID, kiroSourceCurrentJSONL), true
	}
	if _, _, ok := kiroSubagentPathUnderRoot(root, path); ok {
		if _, err := os.Lstat(path); err == nil || !kiroEventPathUnderRoot(root, path) {
			return parser.SourceRef{}, false
		}
		subID := strings.TrimSuffix(filepath.Base(path), ".jsonl")
		return s.newSourceRef(root, path, "", subID, kiroSourceSubagentJSONL), true
	}
	if legacyPath, ok := kiroLegacyMetaPathForEvent(root, path); ok {
		if !kiroEventPathUnderRoot(root, legacyPath) {
			return parser.SourceRef{}, false
		}
		return s.newSourceRef(root, legacyPath, "", "", kiroSourceLegacyJSONL), true
	}
	if kiroLegacyPathUnderRoot(root, path) && kiroEventPathUnderRoot(root, path) {
		return s.newSourceRef(root, path, "", "", kiroSourceLegacyJSONL), true
	}
	if dbPath, sessionID, ok := kiroSQLiteVirtualPathParts(path); ok {
		if !kiroDBUnderRoot(root, dbPath, false) {
			return parser.SourceRef{}, false
		}
		return s.newSourceRef(root, path, dbPath, sessionID, kiroSourceSQLiteSession), true
	}
	if dbPath, ok := sourceset.SQLiteContainerPathForEvent(root, path, kiroSQLiteDBName, true); ok {
		if !kiroDBUnderRoot(root, dbPath, false) {
			return parser.SourceRef{}, false
		}
		return s.newSourceRef(root, dbPath, dbPath, "", kiroSourceSQLiteDB), true
	}
	return parser.SourceRef{}, false
}

func kiroLegacyMetaPathForEvent(root, path string) (string, bool) {
	if filepath.Ext(path) != ".json" {
		return "", false
	}
	legacyPath := strings.TrimSuffix(filepath.Clean(path), ".json") + ".jsonl"
	return legacyPath, kiroLegacyPathUnderRoot(root, legacyPath)
}

func (s kiroSourceSet) newSourceRef(
	root, path, dbPath, sessionID string,
	kind kiroSourceKind,
) parser.SourceRef {
	key := path
	switch kind {
	case kiroSourceSQLiteSession, kiroSourceCurrentJSONL, kiroSourceSubagentJSONL:
		key = sessionID
	case kiroSourceLegacyJSONL:
		key = KiroSessionIDFromPath(path)
	case kiroSourceSQLiteDB:
		// Whole databases retain their path as the source key.
	}
	return parser.SourceRef{
		Provider:       parser.AgentKiro,
		ConfiguredRoot: root,
		Key:            key,
		DisplayPath:    path,
		FingerprintKey: path,
		Opaque: kiroSource{
			Root:      root,
			Path:      path,
			DBPath:    dbPath,
			SessionID: sessionID,
			Kind:      kind,
		},
	}
}

func sourceMatchesKiroSession(source parser.SourceRef, rawID string) bool {
	src, ok := source.Opaque.(kiroSource)
	if !ok {
		if ptr, ptrOK := source.Opaque.(*kiroSource); ptrOK && ptr != nil {
			src, ok = *ptr, true
		}
	}
	if !ok {
		return false
	}
	if src.SessionID != "" {
		return src.SessionID == rawID
	}
	return KiroSessionIDFromPath(src.Path) == rawID
}

func (s kiroSourceSet) bestSource(sources []parser.SourceRef) (parser.SourceRef, bool) {
	if len(sources) == 0 {
		return parser.SourceRef{}, false
	}
	best := sources[0]
	bestRank := s.sourceRank(best)
	for _, source := range sources[1:] {
		rank := s.sourceRank(source)
		bestRoot, sourceRoot := s.rootIndex(best.ConfiguredRoot), s.rootIndex(source.ConfiguredRoot)
		if rank.Class > bestRank.Class ||
			(rank.Class == bestRank.Class && (sourceRoot < bestRoot ||
				(sourceRoot == bestRoot && (rank.Recency > bestRank.Recency ||
					(rank.Recency == bestRank.Recency && s.sourcePath(source) < s.sourcePath(best)))))) {
			best, bestRank = source, rank
		}
	}
	return best, true
}

func (s kiroSourceSet) rootIndex(root string) int {
	for i, configured := range s.roots {
		if parser.SamePath(configured, root) {
			return i
		}
	}
	return len(s.roots)
}

func (s kiroSourceSet) sourceRank(source parser.SourceRef) parser.ReconciliationSourceRank {
	src, ok := s.sourceFromRef(source)
	if !ok {
		return parser.ReconciliationSourceRank{}
	}
	class := kiroSourceClass(src.Kind)
	recency := source.DiscoveryMTimeNS
	if recency == 0 {
		if info, err := os.Stat(src.Path); err == nil {
			recency = info.ModTime().UnixNano()
		}
	}
	return parser.ReconciliationSourceRank{Class: class, Recency: recency}
}

func kiroSourceClass(kind kiroSourceKind) int64 {
	switch kind {
	case kiroSourceLegacyJSONL:
		return 1
	case kiroSourceCurrentJSONL, kiroSourceSubagentJSONL:
		return 2
	case kiroSourceSQLiteSession:
		return 3
	default:
		return 0
	}
}

func (s kiroSourceSet) sourcePath(source parser.SourceRef) string {
	if src, ok := s.sourceFromRef(source); ok {
		path := src.Path
		if path == "" {
			path = src.DBPath
		}
		if canonical, err := filepath.EvalSymlinks(path); err == nil {
			path = canonical
		}
		return filepath.Clean(path)
	}
	return filepath.Clean(providerSourcePathForRank(source))
}

func providerSourcePathForRank(source parser.SourceRef) string {
	for _, path := range []string{source.DisplayPath, source.FingerprintKey, source.Key} {
		if path != "" {
			return path
		}
	}
	return ""
}

func kiroDBUnderRoot(root, dbPath string, requireRegular bool) bool {
	root = filepath.Clean(root)
	dbPath = filepath.Clean(dbPath)
	rel, ok := parser.RelUnder(root, dbPath)
	if !ok || filepath.ToSlash(rel) != kiroSQLiteDBName {
		return false
	}
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return false
	}
	resolvedDB, err := filepath.EvalSymlinks(dbPath)
	if err != nil {
		if requireRegular {
			return false
		}
		_, rootErr := os.Stat(root)
		return rootErr == nil
	}
	if _, ok := parser.RelUnder(resolvedRoot, resolvedDB); !ok {
		return false
	}
	return !requireRegular || parser.IsRegularFile(dbPath)
}

func kiroLegacyPathUnderRoot(root, path string) bool {
	rel, ok := parser.RelUnder(filepath.Clean(root), filepath.Clean(path))
	if !ok {
		return false
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	if len(parts) == 2 && parts[0] != "cli" {
		return false
	}
	if len(parts) > 2 {
		return false
	}
	return strings.HasSuffix(rel, ".jsonl")
}

func (s kiroSourceSet) discoverCurrentJSONL(root string) ([]parser.DiscoveredFile, error) {
	var files []parser.DiscoveredFile
	add := func(workspace, session string) error {
		path := filepath.Join(root, workspace, session, "messages.jsonl")
		if _, _, ok := kiroCurrentPathUnderRoot(root, path); !ok {
			return nil
		}
		regular, err := kiroRegularFileUnderRootChecked(root, path)
		if err != nil {
			return fmt.Errorf("probe Kiro current transcript %s: %w", path, err)
		}
		if regular {
			files = append(files, parser.DiscoveredFile{Path: path, Agent: parser.AgentKiro})
		}
		return nil
	}
	entries, err := s.readDir(root)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		if isKiroCurrentSessionDir(entry.Name()) {
			if err := add("", entry.Name()); err != nil {
				return nil, err
			}
		}
		if !isKiroCurrentWorkspaceDir(entry.Name()) {
			continue
		}
		workspace := filepath.Join(root, entry.Name())
		children, err := s.readDir(workspace)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, err
		}
		for _, child := range children {
			if child.IsDir() && isKiroCurrentSessionDir(child.Name()) {
				if err := add(entry.Name(), child.Name()); err != nil {
					return nil, err
				}
			}
		}
	}
	return files, nil
}

func (s kiroSourceSet) discoverCurrentJSONLForSession(
	root, sessionID string,
) ([]parser.DiscoveredFile, error) {
	if !isKiroCurrentSessionDir(sessionID) {
		return nil, nil
	}
	var files []parser.DiscoveredFile
	add := func(workspace string) error {
		path := filepath.Join(root, workspace, sessionID, "messages.jsonl")
		if _, _, ok := kiroCurrentPathUnderRoot(root, path); !ok {
			return nil
		}
		regular, err := kiroRegularFileUnderRootChecked(root, path)
		if err != nil {
			return fmt.Errorf("probe Kiro current transcript %s: %w", path, err)
		}
		if regular {
			files = append(files, parser.DiscoveredFile{Path: path, Agent: parser.AgentKiro})
		}
		return nil
	}
	if err := add(""); err != nil {
		return nil, err
	}
	entries, err := s.readDir(root)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return files, nil
		}
		return nil, err
	}
	for _, entry := range entries {
		if !entry.IsDir() || !isKiroCurrentWorkspaceDir(entry.Name()) {
			continue
		}
		if err := add(entry.Name()); err != nil {
			return nil, err
		}
	}
	return files, nil
}

func (s kiroSourceSet) discoverCurrentJSONLEach(ctx context.Context, root string, yield func(parser.SourceRef) error) error {
	// yieldSession yields a session transcript and then its subagents.
	yieldSession := func(path string) error {
		regular, err := kiroRegularFileUnderRootChecked(root, path)
		if err != nil {
			return fmt.Errorf("probe Kiro current transcript %s: %w", path, err)
		}
		if !regular {
			return nil
		}
		source, ok := s.sourceRef(root, path, false)
		if !ok {
			return nil
		}
		if err := yield(source); err != nil {
			return err
		}
		subagents, err := s.discoverSubagentJSONL(root, path)
		if err != nil {
			return err
		}
		for _, source := range subagents {
			if err := yield(source); err != nil {
				return err
			}
		}
		return nil
	}
	return parser.StreamDirectoryEntries(ctx, root, func(entry os.DirEntry) error {
		if !entry.IsDir() {
			return nil
		}
		if isKiroCurrentSessionDir(entry.Name()) {
			return yieldSession(filepath.Join(root, entry.Name(), "messages.jsonl"))
		}
		if !isKiroCurrentWorkspaceDir(entry.Name()) {
			return nil
		}
		workspace := filepath.Join(root, entry.Name())
		return parser.StreamDirectoryEntries(ctx, workspace, func(child os.DirEntry) error {
			if !child.IsDir() || !isKiroCurrentSessionDir(child.Name()) {
				return nil
			}
			return yieldSession(filepath.Join(workspace, child.Name(), "messages.jsonl"))
		})
	})
}

// subagentWinners returns the preferred source of each subagent of a
// session transcript, arbitrated across configured roots.
func (s kiroSourceSet) subagentWinners(ctx context.Context, root, transcript string) ([]parser.SourceRef, error) {
	subagents, err := s.discoverSubagentJSONL(root, transcript)
	if err != nil {
		return nil, err
	}
	var winners []parser.SourceRef
	for _, subagent := range subagents {
		winner, found, err := s.sourceForSession(ctx, subagent.Key, subagent)
		if err != nil {
			return nil, err
		}
		if found {
			winners = append(winners, winner)
		}
	}
	return winners, nil
}

// kiroSubExecutionsDirName is the directory inside a current-layout session
// directory where kiro-cli writes one transcript per spawned subagent,
// including subagents spawned by other subagents.
const kiroSubExecutionsDirName = "sub-executions"

// discoverSubagentJSONL returns the sources of a session transcript's
// subagents: regular <subSessionId>.jsonl files directly inside its
// sub-executions directory that resolve inside root. A file whose probe
// fails is still returned, so fingerprinting reports the error for that
// subagent alone instead of failing discovery.
func (s kiroSourceSet) discoverSubagentJSONL(root, transcript string) ([]parser.SourceRef, error) {
	dir := filepath.Join(filepath.Dir(transcript), kiroSubExecutionsDirName)
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		if err == nil || errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("stat Kiro sub-executions %s: %w", dir, err)
	}
	entries, err := s.readDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var sources []parser.SourceRef
	for _, entry := range entries {
		path := filepath.Join(dir, entry.Name())
		if entry.IsDir() {
			continue
		}
		if _, _, ok := kiroSubagentPathUnderRoot(root, path); !ok {
			continue
		}
		regular, err := kiroRegularFileUnderRootChecked(root, path)
		if err == nil && !regular {
			continue
		}
		subID := strings.TrimSuffix(entry.Name(), ".jsonl")
		sources = append(sources, s.newSourceRef(root, path, "", subID, kiroSourceSubagentJSONL))
	}
	return sources, nil
}

// kiroSubagentTranscriptPath is where kiro-cli writes the transcript of
// subagent subID spawned within the session of transcript.
func kiroSubagentTranscriptPath(transcript, subID string) string {
	return filepath.Join(filepath.Dir(transcript), kiroSubExecutionsDirName, subID+".jsonl")
}

// kiroSubagentPathUnderRoot maps a subagent transcript at
// [<workspace>/]sess_<id>/sub-executions/<subSessionId>.jsonl to its
// session's messages.jsonl and session directory name. A session-shaped
// subSessionId is not a subagent transcript.
func kiroSubagentPathUnderRoot(root, path string) (string, string, bool) {
	rel, ok := parser.RelUnder(filepath.Clean(root), filepath.Clean(path))
	if !ok {
		return "", "", false
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	if (len(parts) != 3 && len(parts) != 4) || parts[len(parts)-2] != kiroSubExecutionsDirName {
		return "", "", false
	}
	subID, isJSONL := strings.CutSuffix(parts[len(parts)-1], ".jsonl")
	if !isJSONL || !isKiroSubagentID(subID) {
		return "", "", false
	}
	sessionDir := filepath.Dir(filepath.Dir(filepath.Clean(path)))
	return kiroCurrentPathUnderRoot(root, filepath.Join(sessionDir, "messages.jsonl"))
}

// kiroSessionTranscript returns the messages.jsonl of the session a
// current-layout source belongs to: the source itself, or the session whose
// sub-executions directory holds a subagent transcript.
func kiroSessionTranscript(src kiroSource) string {
	if src.Kind == kiroSourceSubagentJSONL {
		if transcript, _, ok := kiroSubagentPathUnderRoot(src.Root, src.Path); ok {
			return transcript
		}
	}
	return src.Path
}

func (s kiroSourceSet) discoverLegacyJSONLEach(ctx context.Context, root string, yield func(parser.SourceRef) error) error {
	var strictErr error
	for _, dir := range []string{root, filepath.Join(root, "cli")} {
		if err := parser.StreamDirectoryEntries(ctx, dir, func(entry os.DirEntry) error {
			if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".jsonl") {
				return nil
			}
			path := filepath.Join(dir, entry.Name())
			regular, err := kiroRegularFileUnderRootChecked(root, path)
			if err != nil {
				return fmt.Errorf("probe Kiro legacy transcript %s: %w", path, err)
			}
			if !regular {
				return nil
			}
			if _, err := loadKiroMetaStrict(path); err != nil {
				if errors.Is(err, jsonutil.ErrInvalidStrictString) {
					strictErr = errors.Join(strictErr, parser.IncompleteDiscoveryError(
						parser.AgentKiro,
						fmt.Sprintf("damaged Kiro legacy metadata for %s", path),
						err,
					))
					return nil
				}
				return err
			}
			if source, ok := s.sourceRef(root, path, false); ok {
				return yield(source)
			}
			return nil
		}); err != nil {
			return errors.Join(strictErr, err)
		}
	}
	return strictErr
}

func isKiroCurrentSessionDir(name string) bool {
	id := strings.TrimPrefix(name, "sess_")
	return strings.HasPrefix(name, "sess_") && parser.IsValidSessionID(id)
}

func isKiroCurrentWorkspaceDir(name string) bool {
	return name != "" && name != ".history" && name != "snapshots" &&
		!isKiroCurrentSessionDir(name)
}

func kiroCurrentPathUnderRoot(root, path string) (string, string, bool) {
	rel, ok := parser.RelUnder(filepath.Clean(root), filepath.Clean(path))
	if !ok {
		return "", "", false
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	if (len(parts) != 2 && len(parts) != 3) || parts[len(parts)-1] != "messages.jsonl" {
		return "", "", false
	}
	if len(parts) == 3 && !isKiroCurrentWorkspaceDir(parts[0]) {
		return "", "", false
	}
	session := parts[len(parts)-2]
	if !isKiroCurrentSessionDir(session) {
		return "", "", false
	}
	return filepath.Clean(path), session, true
}

func kiroCurrentPathForEvent(root, path string) (string, string, bool) {
	if current, id, ok := kiroCurrentPathUnderRoot(root, path); ok {
		return current, id, true
	}
	rel, ok := parser.RelUnder(filepath.Clean(root), filepath.Clean(path))
	if !ok {
		return "", "", false
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	if (len(parts) != 2 && len(parts) != 3) || parts[len(parts)-1] != "session.json" {
		return "", "", false
	}
	current, session, ok := kiroCurrentPathUnderRoot(root, filepath.Join(filepath.Dir(path), "messages.jsonl"))
	if !ok {
		return "", "", false
	}
	return current, session, true
}

func kiroCurrentSidecarPath(roots []string, transcript string) (string, bool) {
	for _, root := range roots {
		current, _, ok := kiroCurrentPathUnderRoot(root, transcript)
		if !ok || !parser.SamePath(current, transcript) {
			continue
		}
		sidecar := filepath.Join(filepath.Dir(transcript), "session.json")
		if kiroRegularFileUnderRoot(root, sidecar) {
			return sidecar, true
		}
	}
	return "", false
}

func kiroRegularFileUnderRoot(root, path string) bool {
	regular, _ := kiroRegularFileUnderRootChecked(root, path)
	return regular
}

func kiroRegularFileUnderRootChecked(root, path string) (bool, error) {
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	if !info.Mode().IsRegular() {
		return false, nil
	}
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	resolvedPath, err := filepath.EvalSymlinks(path)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	_, ok := parser.RelUnder(resolvedRoot, resolvedPath)
	return ok, nil
}

func kiroLegacySidecarPath(
	roots []string, transcript string,
) (string, bool, error) {
	for _, root := range roots {
		if !kiroLegacyPathUnderRoot(root, transcript) {
			continue
		}
		sidecar := strings.TrimSuffix(transcript, ".jsonl") + ".json"
		if _, err := os.Lstat(sidecar); err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return "", false, fmt.Errorf("stat %s: %w", sidecar, err)
		}
		if !kiroEventPathUnderRoot(root, sidecar) {
			continue
		}
		return sidecar, true, nil
	}
	return "", false, nil
}

// kiroEventPathUnderRoot validates an event path even when the changed file
// has already been removed; existing ancestors must resolve inside the root.
func kiroEventPathUnderRoot(root, path string) bool {
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	if _, ok := parser.RelUnder(root, path); !ok {
		return false
	}
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return false
	}
	for candidate := path; ; candidate = filepath.Dir(candidate) {
		if resolved, err := filepath.EvalSymlinks(candidate); err == nil {
			_, ok := parser.RelUnder(resolvedRoot, resolved)
			return ok
		}
		parent := filepath.Dir(candidate)
		if parent == candidate {
			return false
		}
	}
}

func kiroProviderCapabilities() parser.Capabilities {
	source := sourceset.JSONLFileProviderSourceCapabilities()
	source.StreamingDiscovery = parser.CapabilitySupported
	source.StoredSourceHints = parser.CapabilitySupported
	source.MultiSessionSource = parser.CapabilitySupported
	source.PerSessionErrors = parser.CapabilitySupported
	source.ForceReplaceOnParse = parser.CapabilitySupported
	source.PersistentArchive = parser.CapabilitySupported
	return parser.Capabilities{
		Source: source,
		Content: parser.ContentCapabilities{
			FirstMessage: parser.CapabilitySupported,
			SessionName:  parser.CapabilitySupported,
			Cwd:          parser.CapabilitySupported,
			ToolCalls:    parser.CapabilitySupported,
			ToolResults:  parser.CapabilitySupported,
		},
		Sync: parser.ProviderSyncSemantics{
			UnchangedResults:                    parser.UnchangedResultMTimeAndHash,
			FingerprintHashRequiredForFreshness: true,
			PartialDiscovery:                    true,
		},
	}
}
