package sourceset

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"go.kenn.io/agentsview/internal/parser"
)

// multi_session_container.go provides a reusable source-set, provider, and
// factory for agents whose physical source is a *container* of many sessions
// surfaced to the engine as virtual per-member paths. Shelley (one SQLite DB ->
// many conversations) and Aider (one history file -> many runs) are the first
// two providers built on it; Zed, Kiro, OpenCode, and the other multi-session
// containers can follow.
//
// All agent-specific behavior is supplied through functional options (with*()),
// so a new special case is added as a new option rather than by widening a
// constructor or growing an interface.

// MultiSessionSource is the engine-visible Opaque payload for a container
// source. MemberID == "" means the source is the whole container (fan out every
// member on parse); a non-empty MemberID identifies a single member.
type MultiSessionSource struct {
	Root      string
	Path      string
	Container string
	MemberID  string
	// DiscoveryFingerprint is the member snapshot captured during discovery.
	// Path-only sources leave it nil and resolve their fingerprint on demand.
	DiscoveryFingerprint *parser.SourceFingerprint
}

// MultiSessionMatch is what a classifier or member lookup resolves to: the
// canonical source path (a container path or a virtual member path) plus the
// physical container and, for a member, its ID. ProjectHint is surfaced on the
// SourceRef for providers that attribute a project at discovery time.
type MultiSessionMatch struct {
	Path                   string
	Container              string
	MemberID               string
	ReconciliationIdentity string
	ProjectHint            string
	DiscoveryMTimeNS       int64
	DiscoveryFingerprint   *parser.SourceFingerprint
}

// MultiSessionMemberToken is one member's virtual path, raw ID, and cheap
// change token.
type MultiSessionMemberToken struct {
	Path     string
	MemberID string
	Token    string
}

// ClassifySQLiteContainerPath maps a stored or changed path to its database
// container and member, shared by every multi-session provider whose
// sessions live in one shared SQLite database (Zed, Shelley, Omnigent).
// dbRelPath is the container's path relative to a provider root (e.g.
// "shelley.db", "threads/threads.db"); parseVirtual splits a virtual member
// path into its physical container path and raw member ID. allowMissing
// relaxes the regular-file requirement so a database delete (or its WAL/SHM
// sibling) still classifies for tombstones. rejectShmSiblingEvents refuses to
// resolve a bare "-shm" sibling event to the container; Omnigent and Cursor
// IDE set it, because opening their own read connections updates that file's
// mtime and would otherwise make every scan trigger the next one.
func ClassifySQLiteContainerPath(
	root, path, dbRelPath string,
	allowMissing, rejectShmSiblingEvents bool,
	parseVirtual func(path string) (dbPath, memberID string, ok bool),
) (MultiSessionMatch, bool) {
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	requireRegular := !allowMissing
	if dbPath, memberID, ok := parseVirtual(path); ok {
		if !sqliteContainerUnderRoot(root, dbPath, dbRelPath, requireRegular) {
			return MultiSessionMatch{}, false
		}
		return MultiSessionMatch{
			Path:      path,
			Container: dbPath,
			MemberID:  memberID,
		}, true
	}
	if sqliteContainerUnderRoot(root, path, dbRelPath, requireRegular) {
		return MultiSessionMatch{Path: path, Container: path}, true
	}
	if allowMissing {
		if dbPath, ok := SQLiteContainerPathForEvent(
			root, path, dbRelPath, rejectShmSiblingEvents,
		); ok {
			return MultiSessionMatch{Path: dbPath, Container: dbPath}, true
		}
	}
	return MultiSessionMatch{}, false
}

// sqliteContainerUnderRoot reports whether dbPath is the provider's shared
// database at its expected location under root.
func sqliteContainerUnderRoot(
	root, dbPath, dbRelPath string, requireRegular bool,
) bool {
	root = filepath.Clean(root)
	dbPath = filepath.Clean(dbPath)
	rel, ok := parser.RelUnder(root, dbPath)
	if !ok || filepath.ToSlash(rel) != dbRelPath {
		return false
	}
	return !requireRegular || parser.IsRegularFile(dbPath)
}

// SQLiteContainerPathForEvent ignores frameless WALs because SQLite readers create them.
func SQLiteContainerPathForEvent(
	root, path, dbRelPath string, rejectShmSiblingEvents bool,
) (string, bool) {
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	if rejectShmSiblingEvents && strings.HasSuffix(path, "-shm") {
		return "", false
	}
	rel, ok := parser.RelUnder(root, path)
	if !ok {
		return "", false
	}
	dbDir := filepath.ToSlash(filepath.Dir(dbRelPath))
	dbBase := filepath.Base(dbRelPath)
	if filepath.ToSlash(rel) == dbRelPath ||
		(filepath.ToSlash(filepath.Dir(rel)) == dbDir &&
			strings.HasPrefix(filepath.Base(rel), dbBase+"-")) {
		dbPath := filepath.Join(root, filepath.FromSlash(dbRelPath))
		if strings.HasSuffix(path, "-wal") && !parser.SqliteWALHasFrames(path) &&
			parser.IsRegularFile(dbPath) {
			return "", false
		}
		return dbPath, true
	}
	return "", false
}

type MultiSessionConfig struct {
	// DiscoverContainers returns the physical container paths under one root;
	// each becomes a whole-container source that fans out on parse.
	DiscoverContainers func(root string) []string
	// discoverSources returns fully-formed matches under one root, for providers
	// that surface individual members (or a mix of members and containers) at
	// discovery time rather than one source per container. Mutually exclusive
	// with DiscoverContainers.
	discoverSources func(root string) []MultiSessionMatch
	DiscoverEach    func(context.Context, string, func(MultiSessionMatch) error) error
	// WatchRoots returns the provider WatchPlan roots for the configured roots.
	WatchRoots func(roots []string) []parser.WatchRoot
	// ClassifyPath maps a stored or changed path to its container/member.
	// allowMissing relaxes existence checks so a deleted container (or a sibling
	// such as a SQLite WAL file) still classifies for changed-path tombstones.
	ClassifyPath func(root, path string, allowMissing bool) (MultiSessionMatch, bool)
	// FindMember resolves a raw session ID to its member match under one root.
	FindMember func(ctx context.Context, root, rawID string) (MultiSessionMatch, bool)
	// ReconciliationIdentity restores the stable SourceRef key for an exact
	// member reconstructed from its stored path. Optional; positional sources
	// use the reconciliation cache to avoid rescanning their container.
	ReconciliationIdentity func(context.Context, MultiSessionMatch) (string, error)
	// storedReconciliationIdentity derives the matching identity from a stored
	// full session ID. It is paired with ReconciliationIdentity so the engine
	// does not need provider-specific identity policy.
	storedReconciliationIdentity func(string) string
	// storedPathFallback resolves a stored path that ClassifyPath could not
	// match directly (for example a canonical remote-sync path that must be
	// mapped back onto a local container). Optional.
	storedPathFallback func(root, path string) (MultiSessionMatch, bool)
	// fingerprint returns the source freshness fingerprint (Size/MTime/Hash);
	// the base supplies the Key.
	fingerprint        func(src MultiSessionSource) (parser.SourceFingerprint, error)
	FingerprintContext func(context.Context, MultiSessionSource) (parser.SourceFingerprint, error)
	// parseContainerOutcome optionally builds the full container outcome
	// directly, for providers that need container-level completeness or
	// no-session semantics beyond a flat []ParseResult.
	parseContainerOutcome func(ctx context.Context, src MultiSessionSource, req parser.ParseRequest) (parser.ParseOutcome, error)
	// parseContainer parses every member of a container into one result each.
	// The full ParseRequest is passed so a closure can read req.Machine and
	// per-request hints such as req.Source.ProjectHint.
	parseContainer        func(src MultiSessionSource, req parser.ParseRequest) ([]parser.ParseResult, error)
	parseContainerContext func(context.Context, MultiSessionSource, parser.ParseRequest) ([]parser.ParseResult, error)
	// parseContainerEach parses one member at a time, handing each result to
	// yield before reading the next; a yield error stops the parse and is
	// returned unchanged.
	parseContainerEach func(context.Context, MultiSessionSource, parser.ParseRequest, func(parser.ParseResult) error) error
	// parseContainerEachOutcome streams one member at a time while returning
	// container-level outcome metadata (such as SourceErrors and
	// ResultSetComplete) so a damaged member does not silently mark the
	// container complete or block clean siblings.
	parseContainerEachOutcome func(context.Context, MultiSessionSource, parser.ParseRequest, func(parser.ParseResult) error) (parser.ParseOutcome, error)
	// parseMember parses a single member; a nil result is a clean no-session.
	parseMember        func(src MultiSessionSource, req parser.ParseRequest) (*parser.ParseResult, error)
	parseMemberContext func(context.Context, MultiSessionSource, parser.ParseRequest) (*parser.ParseResult, error)
	// memberPresent reports whether a source still exists for RequireFreshSource
	// lookups. Optional; the default treats every source as present.
	MemberPresent func(ctx context.Context, src MultiSessionSource) bool
	// batchMemberPresence reports current membership for the stored members of one
	// changed container during a single tombstone pass. Optional; when nil the
	// base falls back to calling memberPresent per member.
	batchMemberPresence func(ctx context.Context, container MultiSessionSource, members []MultiSessionSource) map[string]bool
	// memberTokens streams every listable member of one container in ascending
	// virtual-path order with its change token. Nil keeps every changed-path
	// event on the whole-container source.
	memberTokens func(ctx context.Context, container MultiSessionSource, yield func(MultiSessionMemberToken) error) error
	// storedMemberToken recovers the comparable token from a stored
	// fingerprint hash; false when the hash cannot vouch.
	storedMemberToken func(fileHash string) (string, bool)
	// freshStoredMember reports whether a stored member source still resolves to
	// the requested raw session ID under RequireFreshSource. Providers with
	// positional member IDs (Aider's run index) set this so a stored path whose
	// index now points at a different run is rejected and re-resolved by raw ID.
	// Optional; when nil only memberPresent gates freshness.
	freshStoredMember func(src MultiSessionSource, rawID string) bool
	// stampContainerHash stamps the request fingerprint hash onto every fanned
	// out container result (used when all members share the container's content
	// hash). Member parses are always stamped.
	stampContainerHash bool
}

type MultiSessionOption func(*MultiSessionConfig)

func MultiSessionContainerSourceCapabilities(
	compositeFingerprint parser.CapabilitySupport,
	storedSourceHints parser.CapabilitySupport,
) parser.SourceCapabilities {
	return parser.SourceCapabilities{
		DiscoverSources:       parser.CapabilitySupported,
		StreamingDiscovery:    parser.CapabilitySupported,
		WatchSources:          parser.CapabilitySupported,
		ClassifyChangedPath:   parser.CapabilitySupported,
		StoredSourceHints:     storedSourceHints,
		FindSource:            parser.CapabilitySupported,
		CompositeFingerprint:  compositeFingerprint,
		IncrementalAppend:     parser.CapabilityNotApplicable,
		MultiSessionSource:    parser.CapabilitySupported,
		SharedContainerSource: parser.CapabilitySupported,
		PerSessionErrors:      parser.CapabilityNotApplicable,
		ExcludedSessions:      parser.CapabilityNotApplicable,
		ForceReplaceOnParse:   parser.CapabilitySupported,
	}
}

func WithContainerDiscovery(fn func(root string) []string) MultiSessionOption {
	return func(c *MultiSessionConfig) { c.DiscoverContainers = fn }
}

func WithSourceDiscovery(
	fn func(root string) []MultiSessionMatch,
) MultiSessionOption {
	return func(c *MultiSessionConfig) { c.discoverSources = fn }
}

func WithStreamingSourceDiscovery(
	fn func(context.Context, string, func(MultiSessionMatch) error) error,
) MultiSessionOption {
	return func(c *MultiSessionConfig) { c.DiscoverEach = fn }
}

func WithWatchRoots(fn func(roots []string) []parser.WatchRoot) MultiSessionOption {
	return func(c *MultiSessionConfig) { c.WatchRoots = fn }
}

func WithChangedPathClassifier(
	fn func(root, path string, allowMissing bool) (MultiSessionMatch, bool),
) MultiSessionOption {
	return func(c *MultiSessionConfig) { c.ClassifyPath = fn }
}

func WithMemberLookup(
	fn func(ctx context.Context, root, rawID string) (MultiSessionMatch, bool),
) MultiSessionOption {
	return func(c *MultiSessionConfig) { c.FindMember = fn }
}

func WithReconciliationIdentity(
	fn func(context.Context, MultiSessionMatch) (string, error),
	stored func(string) string,
) MultiSessionOption {
	return func(c *MultiSessionConfig) {
		c.ReconciliationIdentity = fn
		c.storedReconciliationIdentity = stored
	}
}

func WithStoredPathFallback(
	fn func(root, path string) (MultiSessionMatch, bool),
) MultiSessionOption {
	return func(c *MultiSessionConfig) { c.storedPathFallback = fn }
}

func WithFingerprint(
	fn func(src MultiSessionSource) (parser.SourceFingerprint, error),
) MultiSessionOption {
	return func(c *MultiSessionConfig) { c.fingerprint = fn }
}

func WithContextFingerprint(
	fn func(context.Context, MultiSessionSource) (parser.SourceFingerprint, error),
) MultiSessionOption {
	return func(c *MultiSessionConfig) { c.FingerprintContext = fn }
}

func WithContainerParse(
	fn func(src MultiSessionSource, req parser.ParseRequest) ([]parser.ParseResult, error),
) MultiSessionOption {
	return func(c *MultiSessionConfig) { c.parseContainer = fn }
}

func WithContextContainerParse(
	fn func(context.Context, MultiSessionSource, parser.ParseRequest) ([]parser.ParseResult, error),
) MultiSessionOption {
	return func(c *MultiSessionConfig) { c.parseContainerContext = fn }
}

func WithContextContainerParseEach(
	fn func(context.Context, MultiSessionSource, parser.ParseRequest, func(parser.ParseResult) error) error,
) MultiSessionOption {
	return func(c *MultiSessionConfig) { c.parseContainerEach = fn }
}

func WithContextContainerParseEachOutcome(
	fn func(context.Context, MultiSessionSource, parser.ParseRequest, func(parser.ParseResult) error) (parser.ParseOutcome, error),
) MultiSessionOption {
	return func(c *MultiSessionConfig) { c.parseContainerEachOutcome = fn }
}

func WithContainerParseOutcome(
	fn func(ctx context.Context, src MultiSessionSource, req parser.ParseRequest) (parser.ParseOutcome, error),
) MultiSessionOption {
	return func(c *MultiSessionConfig) { c.parseContainerOutcome = fn }
}

func WithMemberParse(
	fn func(src MultiSessionSource, req parser.ParseRequest) (*parser.ParseResult, error),
) MultiSessionOption {
	return func(c *MultiSessionConfig) { c.parseMember = fn }
}

func WithContextMemberParse(
	fn func(context.Context, MultiSessionSource, parser.ParseRequest) (*parser.ParseResult, error),
) MultiSessionOption {
	return func(c *MultiSessionConfig) { c.parseMemberContext = fn }
}

func WithMemberPresence(fn func(ctx context.Context, src MultiSessionSource) bool) MultiSessionOption {
	return func(c *MultiSessionConfig) { c.MemberPresent = fn }
}

func WithBatchMemberPresence(
	fn func(ctx context.Context, container MultiSessionSource, members []MultiSessionSource) map[string]bool,
) MultiSessionOption {
	return func(c *MultiSessionConfig) { c.batchMemberPresence = fn }
}

func WithMemberChangeTokens(
	list func(context.Context, MultiSessionSource, func(MultiSessionMemberToken) error) error,
	stored func(string) (string, bool),
) MultiSessionOption {
	return func(c *MultiSessionConfig) {
		c.memberTokens = list
		c.storedMemberToken = stored
	}
}

func WithFreshStoredMember(
	fn func(src MultiSessionSource, rawID string) bool,
) MultiSessionOption {
	return func(c *MultiSessionConfig) { c.freshStoredMember = fn }
}

func WithContainerHashStamping() MultiSessionOption {
	return func(c *MultiSessionConfig) { c.stampContainerHash = true }
}

func NewMultiSessionContainerSourceSet(
	agent parser.AgentType,
	roots []string,
	opts ...MultiSessionOption,
) MultiSessionContainerSourceSet {
	cfg := MultiSessionConfig{}
	for _, opt := range opts {
		opt(&cfg)
	}
	switch {
	case cfg.DiscoverContainers == nil && cfg.discoverSources == nil && cfg.DiscoverEach == nil:
		panic("multi-session container: missing WithContainerDiscovery or WithSourceDiscovery")
	case cfg.WatchRoots == nil:
		panic("multi-session container: missing WithWatchRoots")
	case cfg.ClassifyPath == nil:
		panic("multi-session container: missing WithChangedPathClassifier")
	case cfg.FindMember == nil:
		panic("multi-session container: missing WithMemberLookup")
	case cfg.fingerprint == nil && cfg.FingerprintContext == nil:
		panic("multi-session container: missing WithFingerprint")
	case cfg.parseContainer == nil && cfg.parseContainerContext == nil && cfg.parseContainerEach == nil && cfg.parseContainerEachOutcome == nil && cfg.parseContainerOutcome == nil:
		panic("multi-session container: missing WithContainerParse, WithContextContainerParseEach, or WithContainerParseOutcome")
	case cfg.parseMember == nil && cfg.parseMemberContext == nil:
		panic("multi-session container: missing WithMemberParse")
	case (cfg.memberTokens == nil) != (cfg.storedMemberToken == nil):
		panic("multi-session container: WithMemberChangeTokens needs both callbacks")
	}
	return MultiSessionContainerSourceSet{
		Agent: agent,
		Roots: CleanJSONLRoots(roots),
		Cfg:   cfg,
	}
}

type MultiSessionContainerSourceSet struct {
	Agent parser.AgentType
	Roots []string
	Cfg   MultiSessionConfig
}

// ReconciliationContainer maps a requested reconciliation root to the
// physical container that atomically owns it: the container file itself, a
// member's virtual spelling, or a sidecar event path (SQLite WAL/SHM). The
// scope planner widens such a request to the container's whole virtual
// membership; the generic descendant proof would name only the bare path,
// which admits no "<container>#<member>" source and pages no member row — a
// successful no-op over the sessions the caller asked about. Classification
// runs with allowMissing so a deleted container still resolves and its
// members remain reclaimable. Requests arrive absolutized, so a relative
// configured root is also tried in its absolute spelling.
func (s MultiSessionContainerSourceSet) ReconciliationContainer(
	requested string,
) (string, bool) {
	for _, root := range s.Roots {
		spellings := []string{root}
		if abs := parser.CleanReconciliationScopeRoot(root); abs != filepath.Clean(root) {
			spellings = append(spellings, abs)
		}
		for _, spelling := range spellings {
			if match, ok := s.Cfg.ClassifyPath(spelling, requested, true); ok &&
				match.Container != "" {
				return match.Container, true
			}
		}
	}
	return "", false
}

// StoredMemberFreshnessContainer resolves the container a changed path names,
// with the classification SourcesForChangedPath applies, for providers
// configured with a member change-token listing.
func (s MultiSessionContainerSourceSet) StoredMemberFreshnessContainer(
	path string,
) (string, bool) {
	if s.Cfg.memberTokens == nil {
		return "", false
	}
	for _, root := range s.Roots {
		if match, ok := s.Cfg.ClassifyPath(root, path, true); ok &&
			match.Container != "" && match.MemberID == "" {
			return match.Container, true
		}
	}
	return "", false
}

func (s MultiSessionContainerSourceSet) Discover(
	ctx context.Context,
) ([]parser.SourceRef, error) {
	var sources []parser.SourceRef
	seen := make(map[string]struct{})
	for _, root := range s.Roots {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		for _, match := range s.discoverMatches(root) {
			if match.Path != "" {
				parser.AddJSONLSource(s.SourceRef(root, match), &sources, seen)
			}
		}
	}
	parser.SortJSONLSources(sources)
	return sources, nil
}

func (s MultiSessionContainerSourceSet) DiscoverEach(
	ctx context.Context, yield func(parser.SourceRef) error,
) error {
	for _, root := range s.Roots {
		if err := ctx.Err(); err != nil {
			return err
		}
		if s.Cfg.DiscoverEach != nil {
			if err := s.Cfg.DiscoverEach(ctx, root, func(match MultiSessionMatch) error {
				if match.Path == "" {
					return nil
				}
				return yield(s.SourceRef(root, match))
			}); err != nil {
				return err
			}
			continue
		}
		for _, match := range s.discoverMatches(root) {
			if match.Path == "" {
				continue
			}
			if err := yield(s.SourceRef(root, match)); err != nil {
				return err
			}
		}
	}
	return nil
}

// discoverMatches yields the discovery matches for one root: either the
// member-level matches from WithSourceDiscovery, or one whole-container match
// per path from WithContainerDiscovery.
func (s MultiSessionContainerSourceSet) discoverMatches(
	root string,
) []MultiSessionMatch {
	if s.Cfg.discoverSources != nil {
		return s.Cfg.discoverSources(root)
	}
	containers := s.Cfg.DiscoverContainers(root)
	out := make([]MultiSessionMatch, 0, len(containers))
	for _, container := range containers {
		if container == "" {
			continue
		}
		if match, ok := s.Cfg.ClassifyPath(root, container, false); ok {
			out = append(out, match)
			continue
		}
		out = append(out, MultiSessionMatch{Path: container, Container: container})
	}
	return out
}

func (s MultiSessionContainerSourceSet) WatchPlan(
	context.Context,
) (parser.WatchPlan, error) {
	return parser.WatchPlan{Roots: s.Cfg.WatchRoots(s.Roots)}, nil
}

func (s MultiSessionContainerSourceSet) SourcesForChangedPath(
	ctx context.Context,
	req parser.ChangedPathRequest,
) ([]parser.SourceRef, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	for _, root := range s.Roots {
		match, ok := s.Cfg.ClassifyPath(root, req.Path, true)
		if !ok {
			continue
		}
		tombstones := s.changedPathTombstones(ctx, root, match, req.StoredSourcePaths)
		members, listed, err := s.changedTokenMembers(ctx, root, match, req)
		if err != nil {
			return nil, err
		}
		if listed {
			return append(members, tombstones...), nil
		}
		sources := make([]parser.SourceRef, 0, 1+len(tombstones))
		if req.EventKind != "remove" ||
			len(tombstones) == 0 ||
			parser.IsRegularFile(match.Container) {
			sources = append(sources, s.SourceRef(root, match))
		}
		sources = append(sources, tombstones...)
		return sources, nil
	}
	return nil, nil
}

func (s MultiSessionContainerSourceSet) StoredSourceHintScopes(
	req parser.ChangedPathRequest,
) []parser.StoredSourceHintScope {
	for _, root := range s.Roots {
		match, ok := s.Cfg.ClassifyPath(root, req.Path, true)
		if !ok || match.Container == "" {
			continue
		}
		if match.MemberID != "" && match.Path != "" {
			return []parser.StoredSourceHintScope{{Path: match.Path}}
		}
		return []parser.StoredSourceHintScope{{
			Path: match.Container, IncludeVirtualMembers: true,
		}}
	}
	return nil
}

func (s MultiSessionContainerSourceSet) SourceForReconciliation(
	ctx context.Context, path, project string,
) (parser.SourceRef, bool, error) {
	if err := ctx.Err(); err != nil {
		return parser.SourceRef{}, false, err
	}
	for _, root := range s.Roots {
		match, ok := s.Cfg.ClassifyPath(root, path, false)
		if !ok {
			continue
		}
		if project != "" {
			match.ProjectHint = project
		}
		if s.Cfg.ReconciliationIdentity != nil {
			identity, err := s.Cfg.ReconciliationIdentity(ctx, match)
			if err != nil {
				return parser.SourceRef{}, false, err
			}
			match.ReconciliationIdentity = identity
		}
		return s.SourceRef(root, match), true, nil
	}
	return parser.SourceRef{}, false, nil
}

func (s MultiSessionContainerSourceSet) PersistentArchiveSource(
	path string, fullSessionID string,
) (string, bool) {
	def, ok := parser.AgentByType(s.Agent)
	if !ok {
		return "", false
	}
	rawSessionID := parser.ProviderRawSessionIDFromFull(def, fullSessionID)
	for _, root := range s.Roots {
		match, ok := s.Cfg.ClassifyPath(root, path, true)
		if ok && match.MemberID != "" && match.MemberID == rawSessionID &&
			match.Container != "" {
			return match.Container, true
		}
	}
	return "", false
}

func (s MultiSessionContainerSourceSet) ReconciliationMemberIdentity(
	fullSessionID string,
) string {
	if s.Cfg.storedReconciliationIdentity == nil {
		return ""
	}
	return s.Cfg.storedReconciliationIdentity(fullSessionID)
}

// changedPathTombstones emits a per-member source for every stored member that
// belongs to the changed container, is no longer present, yet whose container
// file still exists. The whole-container source re-writes the surviving
// members; without these, a member row deleted from a still-present container
// is never force-replaced and a stale session lingers, diverging from the
// db-backed providers that drop it. A vanished shared container still yields no
// tombstones, preserving the archive when the whole source file disappears; a
// vanished one-file-per-member container emits the stored member tombstone so
// the deleted row is force-replaced instead of lingering forever.
func (s MultiSessionContainerSourceSet) changedPathTombstones(ctx context.Context,
	root string,
	changed MultiSessionMatch,
	storedPaths []string,
) []parser.SourceRef {
	if changed.MemberID != "" || changed.Container == "" {
		return nil
	}
	containerExists := parser.IsRegularFile(changed.Container)
	var tombstones []parser.SourceRef
	seen := make(map[string]struct{})
	var members []MultiSessionMatch
	for _, stored := range storedPaths {
		match, ok := s.Cfg.ClassifyPath(root, stored, true)
		if !ok || match.MemberID == "" {
			continue
		}
		if !parser.SamePath(match.Container, changed.Container) {
			continue
		}
		if !containerExists {
			if !multiSessionMatchOwnsContainer(match) {
				continue
			}
			if current, ok := s.Cfg.FindMember(ctx, root, match.MemberID); ok &&
				!parser.SamePath(current.Container, match.Container) {
				if _, dup := seen[current.Path]; dup {
					continue
				}
				seen[current.Path] = struct{}{}
				tombstones = append(tombstones, s.SourceRef(root, current))
				continue
			}
			if _, dup := seen[match.Path]; dup {
				continue
			}
			seen[match.Path] = struct{}{}
			tombstones = append(tombstones, s.SourceRef(root, match))
			continue
		}
		members = append(members, match)
	}
	present := s.batchMemberPresence(ctx, changed.toSource(root), members)
	for _, match := range members {
		if s.memberPresentForTombstone(ctx, match.toSource(root), present) {
			continue
		}
		if _, dup := seen[match.Path]; dup {
			continue
		}
		seen[match.Path] = struct{}{}
		tombstones = append(tombstones, s.SourceRef(root, match))
	}
	return tombstones
}

// changedTokenMembers answers a write to a present container with only the
// members whose listed change token differs from the one in their stored
// hash. listed=false keeps the whole-container source: no listing seam or
// stored authority, a member or removal event, a missing container, an
// empty stored side (the complete parse reconciles membership), or a failed
// listing or pager. Suppressed rows alone count as an empty stored side.
func (s MultiSessionContainerSourceSet) changedTokenMembers(
	ctx context.Context, root string, match MultiSessionMatch,
	req parser.ChangedPathRequest,
) ([]parser.SourceRef, bool, error) {
	if s.Cfg.memberTokens == nil || !req.AllowWatermarkOnlySources ||
		req.StoredMemberFreshnessPage == nil || match.MemberID != "" ||
		match.Container == "" || req.EventKind == "remove" ||
		!parser.IsRegularFile(match.Container) {
		return nil, false, nil
	}
	cursor, found, err := FirstUnsuppressedStoredPage(ctx, req.StoredMemberFreshnessPage)
	if err != nil || !found {
		return nil, false, ctx.Err()
	}
	var sources []parser.SourceRef
	err = s.Cfg.memberTokens(ctx, match.toSource(root),
		func(member MultiSessionMemberToken) error {
			row, ok, err := cursor.Lookup(ctx, member.Path)
			if err != nil {
				return err
			}
			if SkipStoredTokenMember(row, ok, member.Token, false, s.Cfg.storedMemberToken) {
				return nil
			}
			sources = append(sources, s.SourceRef(root, MultiSessionMatch{
				Path:      member.Path,
				Container: match.Container,
				MemberID:  member.MemberID,
			}))
			return nil
		})
	if err != nil {
		return nil, false, ctx.Err()
	}
	return sources, true, nil
}

func SkipStoredTokenMember(row parser.StoredMemberFreshness, found bool, token string, force bool, storedToken func(string) (string, bool)) bool {
	if !found {
		return false
	}
	if row.Suppressed {
		return true
	}
	if force {
		return false
	}
	stored, ok := storedToken(row.FingerprintHash)
	return ok && stored == token
}

// FirstUnsuppressedStoredPage pages the stored side, one page at a time, until
// a row that is not Suppressed turns up. It returns a cursor positioned at the
// start of the stored side, reusing the first page when that page holds one.
func FirstUnsuppressedStoredPage(
	ctx context.Context, pager parser.StoredMemberFreshnessPager,
) (StoredMemberFreshnessCursor, bool, error) {
	after := ""
	for {
		rows, done, err := pager(ctx, after, StoredMemberFreshnessPageSize)
		if err != nil {
			return StoredMemberFreshnessCursor{}, false, err
		}
		for _, row := range rows {
			if row.Suppressed {
				continue
			}
			if after != "" {
				return StoredMemberFreshnessCursor{Pager: pager}, true, nil
			}
			return StoredMemberFreshnessCursor{
				Pager: pager,
				rows:  rows,
				after: rows[len(rows)-1].Path,
				done:  done,
			}, true, nil
		}
		if done || len(rows) == 0 {
			return StoredMemberFreshnessCursor{}, false, nil
		}
		after = rows[len(rows)-1].Path
	}
}

func (s MultiSessionContainerSourceSet) batchMemberPresence(ctx context.Context,
	container MultiSessionSource,
	members []MultiSessionMatch,
) map[string]bool {
	if s.Cfg.batchMemberPresence == nil || len(members) == 0 {
		return nil
	}
	batch := make([]MultiSessionSource, 0, len(members))
	for _, member := range members {
		batch = append(batch, member.toSource(container.Root))
	}
	return s.Cfg.batchMemberPresence(ctx, container, batch)
}

func (s MultiSessionContainerSourceSet) memberPresentForTombstone(ctx context.Context,
	src MultiSessionSource,
	present map[string]bool,
) bool {
	if present != nil {
		if ok, found := present[src.Path]; found {
			return ok
		}
	}
	return s.memberPresent(ctx, src)
}

func multiSessionMatchOwnsContainer(
	match MultiSessionMatch,
) bool {
	return multiSessionMemberOwnsContainer(match.MemberID, match.Container)
}

func (s MultiSessionContainerSourceSet) FindSource(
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
		for _, root := range s.Roots {
			match, ok := s.Cfg.ClassifyPath(root, path, false)
			if !ok {
				continue
			}
			memberSrc := match.toSource(root)
			if req.RequireFreshSource && !s.memberPresent(ctx, memberSrc) {
				continue
			}
			if s.staleStoredMember(memberSrc, req) {
				continue
			}
			return s.SourceRef(root, match), true, nil
		}
		if s.Cfg.storedPathFallback != nil {
			for _, root := range s.Roots {
				if match, ok := s.Cfg.storedPathFallback(root, path); ok {
					if s.staleStoredMember(match.toSource(root), req) {
						continue
					}
					return s.SourceRef(root, match), true, nil
				}
			}
		}
	}
	if req.RawSessionID == "" {
		return parser.SourceRef{}, false, nil
	}
	for _, root := range s.Roots {
		if err := ctx.Err(); err != nil {
			return parser.SourceRef{}, false, err
		}
		if match, ok := s.Cfg.FindMember(ctx, root, req.RawSessionID); ok {
			return s.SourceRef(root, match), true, nil
		}
	}
	return parser.SourceRef{}, false, nil
}

func (s MultiSessionContainerSourceSet) Fingerprint(
	ctx context.Context,
	source parser.SourceRef,
) (parser.SourceFingerprint, error) {
	if err := ctx.Err(); err != nil {
		return parser.SourceFingerprint{}, err
	}
	src, ok := s.SourceFromRef(source)
	if !ok {
		return parser.SourceFingerprint{}, fmt.Errorf("%s source path unavailable", s.Agent)
	}
	var fingerprint parser.SourceFingerprint
	var err error
	if s.Cfg.FingerprintContext != nil {
		fingerprint, err = s.Cfg.FingerprintContext(ctx, src)
	} else {
		fingerprint, err = s.Cfg.fingerprint(src)
	}
	if err != nil {
		if errors.Is(err, os.ErrNotExist) &&
			multiSessionSourceOwnsContainer(src) {
			fingerprint = parser.SourceFingerprint{}
		} else {
			return parser.SourceFingerprint{}, err
		}
	}
	fingerprint.Key = parser.FirstNonEmptyJSONLString(
		source.FingerprintKey, source.Key, src.Path,
	)
	return fingerprint, nil
}

// parseInto parses src and hands every result to yield in order. The returned
// outcome carries the source-level fields and no Results.
func (s MultiSessionContainerSourceSet) parseInto(
	ctx context.Context, src MultiSessionSource, req parser.ParseRequest,
	yield func(parser.ParseResultOutcome) error,
) (parser.ParseOutcome, error) {
	fingerprintHash := req.Fingerprint.Hash
	if src.MemberID != "" {
		var result *parser.ParseResult
		var err error
		if s.Cfg.parseMemberContext != nil {
			result, err = s.Cfg.parseMemberContext(ctx, src, req)
		} else {
			result, err = s.Cfg.parseMember(src, req)
		}
		if err != nil {
			return parser.ParseOutcome{}, err
		}
		if result == nil {
			return s.SkipOutcome(src), nil
		}
		// A member parser can hash the same snapshot as its messages. Keep
		// that digest when the source changed after discovery.
		if result.Session.File.Hash == "" && fingerprintHash != "" {
			result.Session.File.Hash = fingerprintHash
		}
		if err := yield(parser.ParseResultOutcome{
			Result:      *result,
			DataVersion: parser.DataVersionCurrent,
		}); err != nil {
			return parser.ParseOutcome{}, err
		}
		return parser.ParseOutcome{
			ResultSetComplete: true,
			ForceReplace:      true,
		}, nil
	}

	if s.Cfg.parseContainerOutcome != nil {
		outcome, err := s.Cfg.parseContainerOutcome(ctx, src, req)
		if err != nil {
			return parser.ParseOutcome{}, err
		}
		for i := range outcome.Results {
			if fingerprintHash != "" && s.Cfg.stampContainerHash {
				outcome.Results[i].Result.Session.File.Hash = fingerprintHash
			}
			if err := yield(outcome.Results[i]); err != nil {
				return parser.ParseOutcome{}, err
			}
		}
		outcome.Results = nil
		return outcome, nil
	}

	if s.Cfg.parseContainerEachOutcome != nil {
		yielded := 0
		outcome, err := s.Cfg.parseContainerEachOutcome(ctx, src, req, func(r parser.ParseResult) error {
			if fingerprintHash != "" && s.Cfg.stampContainerHash {
				r.Session.File.Hash = fingerprintHash
			}
			yielded++
			return yield(parser.ParseResultOutcome{
				Result:      r,
				DataVersion: parser.DataVersionCurrent,
			})
		})
		if err != nil {
			return parser.ParseOutcome{}, err
		}
		if yielded == 0 && len(outcome.SourceErrors) == 0 && outcome.SkipReason == parser.SkipNone {
			return s.SkipOutcome(src), nil
		}
		outcome.Results = nil
		return outcome, nil
	}

	if s.Cfg.parseContainerEach != nil {
		yielded := 0
		err := s.Cfg.parseContainerEach(ctx, src, req, func(r parser.ParseResult) error {
			if fingerprintHash != "" && s.Cfg.stampContainerHash {
				r.Session.File.Hash = fingerprintHash
			}
			yielded++
			return yield(parser.ParseResultOutcome{
				Result:      r,
				DataVersion: parser.DataVersionCurrent,
			})
		})
		if err != nil {
			return parser.ParseOutcome{}, err
		}
		if yielded == 0 {
			return s.SkipOutcome(src), nil
		}
		return parser.ParseOutcome{
			ResultSetComplete: true,
			ForceReplace:      true,
		}, nil
	}

	var results []parser.ParseResult
	var err error
	if s.Cfg.parseContainerContext != nil {
		results, err = s.Cfg.parseContainerContext(ctx, src, req)
	} else {
		results, err = s.Cfg.parseContainer(src, req)
	}
	if err != nil {
		return parser.ParseOutcome{}, err
	}
	if len(results) == 0 {
		return s.SkipOutcome(src), nil
	}
	for i := range results {
		if fingerprintHash != "" && s.Cfg.stampContainerHash {
			results[i].Session.File.Hash = fingerprintHash
		}
		if err := yield(parser.ParseResultOutcome{
			Result:      results[i],
			DataVersion: parser.DataVersionCurrent,
		}); err != nil {
			return parser.ParseOutcome{}, err
		}
	}
	return parser.ParseOutcome{
		ResultSetComplete: true,
		ForceReplace:      true,
	}, nil
}

func (s MultiSessionContainerSourceSet) parse(
	ctx context.Context, src MultiSessionSource, req parser.ParseRequest,
) (parser.ParseOutcome, error) {
	var results []parser.ParseResultOutcome
	outcome, err := s.parseInto(ctx, src, req, func(r parser.ParseResultOutcome) error {
		results = append(results, r)
		return nil
	})
	if err != nil {
		return parser.ParseOutcome{}, err
	}
	outcome.Results = results
	return outcome, nil
}

func UnsupportedMultiSessionOutcome() parser.ParseOutcome {
	return parser.ParseOutcome{
		ResultSetComplete: true,
		SkipReason:        parser.SkipUnsupportedSource,
	}
}

// SkipOutcome builds the "no session" outcome for a container/member that
// produced no results. When the backing container file is gone, whole-container
// sources preserve the stored sessions because the archive survives a vanished
// source file. Member tombstones for one-file-per-member layouts still
// force-replace so a deleted session row does not linger forever.
func (s MultiSessionContainerSourceSet) SkipOutcome(src MultiSessionSource) parser.ParseOutcome {
	if src.Container != "" && !parser.IsRegularFile(src.Container) {
		if multiSessionSourceOwnsContainer(src) {
			return parser.ParseOutcome{
				ResultSetComplete: true,
				ForceReplace:      true,
				SkipReason:        parser.SkipNoSession,
			}
		}
		return parser.ParseOutcome{
			ResultSetComplete: true,
			SkipReason:        parser.SkipNoSession,
		}
	}
	return parser.ParseOutcome{
		ResultSetComplete: true,
		ForceReplace:      true,
		SkipReason:        parser.SkipNoSession,
	}
}

func multiSessionSourceOwnsContainer(src MultiSessionSource) bool {
	return multiSessionMemberOwnsContainer(src.MemberID, src.Container)
}

func multiSessionMemberOwnsContainer(memberID, container string) bool {
	if memberID == "" {
		return false
	}
	base := filepath.Base(container)
	if memberID == base {
		return true
	}
	return parser.IsVisualStudioCopilotVS2026SessionID(memberID) &&
		parser.IsVisualStudioCopilotVS2026SessionID(base) &&
		strings.EqualFold(memberID, base)
}

func (s MultiSessionContainerSourceSet) memberPresent(ctx context.Context, src MultiSessionSource) bool {
	if s.Cfg.MemberPresent == nil {
		return true
	}
	return s.Cfg.MemberPresent(ctx, src)
}

// staleStoredMember reports whether a RequireFreshSource lookup must reject a
// stored member source because it no longer resolves to the requested raw
// session ID. It only fires when the provider supplies freshStoredMember and a
// raw ID is available, so providers with stable member IDs are unaffected.
func (s MultiSessionContainerSourceSet) staleStoredMember(
	src MultiSessionSource, req parser.FindSourceRequest,
) bool {
	if !req.RequireFreshSource || req.RawSessionID == "" {
		return false
	}
	if s.Cfg.freshStoredMember == nil {
		return false
	}
	return !s.Cfg.freshStoredMember(src, req.RawSessionID)
}

func (s MultiSessionContainerSourceSet) SourceRef(
	root string, match MultiSessionMatch,
) parser.SourceRef {
	return parser.SourceRef{
		Provider:               s.Agent,
		Key:                    match.Path,
		DisplayPath:            match.Path,
		FingerprintKey:         match.Path,
		ReconciliationIdentity: match.ReconciliationIdentity,
		ProjectHint:            match.ProjectHint,
		DiscoveryMTimeNS:       match.DiscoveryMTimeNS,
		Opaque:                 match.toSource(root),
	}
}

func (m MultiSessionMatch) toSource(root string) MultiSessionSource {
	return MultiSessionSource{
		Root:                 root,
		Path:                 m.Path,
		Container:            m.Container,
		MemberID:             m.MemberID,
		DiscoveryFingerprint: m.DiscoveryFingerprint,
	}
}

func (s MultiSessionContainerSourceSet) SourceFromRef(
	source parser.SourceRef,
) (MultiSessionSource, bool) {
	switch src := source.Opaque.(type) {
	case MultiSessionSource:
		return src, src.Container != "" && src.Path != ""
	case *MultiSessionSource:
		if src != nil && src.Container != "" && src.Path != "" {
			return *src, true
		}
	}
	for _, candidate := range []string{
		source.DisplayPath, source.FingerprintKey, source.Key,
	} {
		if candidate == "" {
			continue
		}
		for _, root := range s.Roots {
			if match, ok := s.Cfg.ClassifyPath(root, candidate, false); ok {
				return match.toSource(root), true
			}
		}
	}
	return MultiSessionSource{}, false
}

var _ SourceSet = MultiSessionContainerSourceSet{}

// Parse resolves the request's source and parses it: a member source yields one
// result, a container source fans out every member. It satisfies the SourceSet
// interface; SourceSetProvider applies the request/config machine fallback
// before calling in, so req.Machine is already resolved here.
func (s MultiSessionContainerSourceSet) Parse(
	ctx context.Context,
	req parser.ParseRequest,
) (parser.ParseOutcome, error) {
	if err := ctx.Err(); err != nil {
		return parser.ParseOutcome{}, err
	}
	src, ok := s.SourceFromRef(req.Source)
	if !ok {
		return parser.ParseOutcome{}, fmt.Errorf("%s source path unavailable", s.Agent)
	}
	return s.parse(ctx, src, req)
}

// multiSessionStreamingSourceSet is the source set NewMultiSessionProviderFactory
// returns. parseEach lives only here so a source set that embeds the base and
// overrides Parse never gains a streaming path that skips its override.
type multiSessionStreamingSourceSet struct {
	MultiSessionContainerSourceSet
}

func (s multiSessionStreamingSourceSet) parseEach(
	ctx context.Context, req parser.ParseRequest, yield func(parser.ParseResultOutcome) error,
) (parser.ParseOutcome, error) {
	if err := ctx.Err(); err != nil {
		return parser.ParseOutcome{}, err
	}
	src, ok := s.SourceFromRef(req.Source)
	if !ok {
		return parser.ParseOutcome{}, fmt.Errorf("%s source path unavailable", s.Agent)
	}
	return s.parseInto(ctx, src, req, yield)
}

// NewMultiSessionProviderFactory builds a ProviderFactory for a multi-session
// container provider. It is a thin adapter over the generic SourceSetFactory;
// the build closure constructs the agent's configured source set.
func NewMultiSessionProviderFactory(
	def parser.AgentDef,
	caps parser.Capabilities,
	build func(cfg parser.ProviderConfig) MultiSessionContainerSourceSet,
) parser.ProviderFactory {
	return NewSourceSetFactory(
		def, caps,
		func(cfg parser.ProviderConfig) SourceSet { return multiSessionStreamingSourceSet{build(cfg)} },
	)
}

// StoredMemberFreshnessPageSize bounds one page of stored freshness. Tests
// lower it to cross pages with a few members.
var StoredMemberFreshnessPageSize = 512

// StoredMemberFreshnessCursor advances through the caller's paged stored
// freshness in step with an ascending virtual-path stream, retaining one page
// at a time.
type StoredMemberFreshnessCursor struct {
	Pager  parser.StoredMemberFreshnessPager
	rows   []parser.StoredMemberFreshness
	index  int
	after  string
	done   bool
	Failed bool
}

// Lookup returns the stored row for path, if the stored side has one. Paths
// must arrive in ascending order across calls.
func (c *StoredMemberFreshnessCursor) Lookup(
	ctx context.Context, path string,
) (parser.StoredMemberFreshness, bool, error) {
	for {
		for c.index < len(c.rows) {
			row := c.rows[c.index]
			if row.Path < path {
				c.index++
				continue
			}
			if row.Path > path {
				return parser.StoredMemberFreshness{}, false, nil
			}
			return row, true, nil
		}
		if c.done {
			return parser.StoredMemberFreshness{}, false, nil
		}
		rows, done, err := c.Pager(ctx, c.after, StoredMemberFreshnessPageSize)
		if err != nil {
			return parser.StoredMemberFreshness{}, false, err
		}
		c.rows, c.index, c.done = rows, 0, done
		if len(rows) > 0 {
			c.after = rows[len(rows)-1].Path
		} else if !done {
			// A pager reporting neither rows nor completion cannot make
			// progress; treat the stored side as exhausted.
			c.done = true
		}
	}
}
