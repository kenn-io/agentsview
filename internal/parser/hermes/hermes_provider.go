package hermes

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"hash"
	"io"
	"log"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/sourceset"
)

var _ parser.Provider = (*hermesProvider)(nil)

// hermesProviderSpec parameterizes the one shared Hermes provider for Hermes
// itself and its Augure Desktop fork. Both reuse the same discovery,
// fingerprinting, and state-DB parsing code; they differ only in the agent
// label and ID prefix applied via relabel after parsing. Hermes keeps its
// stored output byte-identical because its spec carries a nil relabel.
type hermesProviderSpec struct {
	agent parser.AgentType
	// relabel rewrites a parsed Hermes-format result onto this agent's
	// identity (session IDs, agent label, usage-event session IDs), and is
	// nil for Hermes itself.
	relabel func(*parser.ParseResult)
}

func hermesProviderSpecForAgent(agent parser.AgentType) hermesProviderSpec {
	switch agent {
	case parser.AgentAugureDesktop:
		return hermesProviderSpec{
			agent:   parser.AgentAugureDesktop,
			relabel: relabelHermesResultAsAugureDesktop,
		}
	default:
		return hermesProviderSpec{agent: parser.AgentHermes}
	}
}

type hermesProviderFactory struct {
	def  parser.AgentDef
	spec hermesProviderSpec
}

func NewProviderFactory(def parser.AgentDef) parser.ProviderFactory {
	return hermesProviderFactory{
		def:  parser.CloneAgentDef(def),
		spec: hermesProviderSpecForAgent(parser.AgentHermes),
	}
}

// NewAugureDesktopProviderFactory serves Augure Desktop v3's Hermes-schema
// state.db with the shared Hermes provider, relabeling every parsed session
// onto the augure-desktop: ID prefix. Configured roots are accepted as
// given, matching the TraeX fork: the defaults are fork-marker-named by
// construction, so auto-discovery can never hand this provider a stock
// Hermes-shaped store, and an explicitly configured root — a restored
// backup or custom install dir — is the user's call.
func NewAugureDesktopProviderFactory(def parser.AgentDef) parser.ProviderFactory {
	return hermesProviderFactory{
		def:  parser.CloneAgentDef(def),
		spec: hermesProviderSpecForAgent(parser.AgentAugureDesktop),
	}
}

func (f hermesProviderFactory) Definition() parser.AgentDef {
	return parser.CloneAgentDef(f.def)
}

func (f hermesProviderFactory) Capabilities() parser.Capabilities {
	return withHermesRawCapture(f.spec.agent, hermesProviderCapabilities())
}

func (f hermesProviderFactory) NewProvider(cfg parser.ProviderConfig) parser.Provider {
	cfg = cfg.Clone()
	caps := withHermesRawCapture(f.spec.agent, hermesProviderCapabilities())
	if f.spec.agent == parser.AgentHermes && cfg.StableSourceSnapshots {
		// Hosted snapshots refresh content; omission cannot erase the archive.
		caps.Source.ExplicitDeletionOnly = parser.CapabilitySupported
	}
	return &hermesProvider{
		Def:     parser.CloneAgentDef(f.def),
		Caps:    caps,
		Config:  cfg,
		spec:    f.spec,
		sources: newHermesSourceSetWithConfig(f.spec.agent, cfg),
	}
}

type hermesProvider struct {
	parser.ProviderBase
	spec    hermesProviderSpec
	sources hermesSourceSet
}

func (p *hermesProvider) Discover(ctx context.Context) ([]parser.SourceRef, error) {
	return p.sources.Discover(ctx)
}

func (p *hermesProvider) DiscoverEach(ctx context.Context, yield func(parser.SourceRef) error) error {
	return p.sources.DiscoverEach(ctx, yield)
}

func (p *hermesProvider) WatchPlan(ctx context.Context) (parser.WatchPlan, error) {
	return p.sources.WatchPlan(ctx)
}

func (p *hermesProvider) SourcesForChangedPath(
	ctx context.Context,
	req parser.ChangedPathRequest,
) ([]parser.SourceRef, error) {
	return p.sources.SourcesForChangedPath(ctx, req)
}

// ResolveReconciliationScopes overrides the generic directory topology with
// Hermes archive topology: state.db and sessions/ are two spellings of one
// archive, a profiles container fans out to per-profile archives, and any
// requested path inside an archive resolves to that whole archive's scope.
func (p *hermesProvider) ResolveReconciliationScopes(
	_ context.Context, req parser.ReconciliationScopeRequest,
) (parser.ReconciliationScopePlan, error) {
	if err := parser.ValidateReconciliationScopeRoots(
		p.sources.agent, p.sources.roots, req.Roots,
	); err != nil {
		return parser.ReconciliationScopePlan{}, err
	}
	return p.sources.reconciliationScopePlan(req), nil
}

func (p *hermesProvider) SourceForReconciliation(
	ctx context.Context, path, project string,
) (parser.SourceRef, bool, error) {
	return p.sources.SourceForReconciliation(ctx, path, project)
}

// StoredSourceHintScopes identifies state members even after their archive or
// profile disappears. Membership spelling does not claim discovery completeness.
func (p *hermesProvider) StoredSourceHintScopes(req parser.ChangedPathRequest) []parser.StoredSourceHintScope {
	for _, root := range p.sources.roots {
		var stateDB string
		if isHermesProfilesContainer(root) {
			profileRoot, ok := hermesProfileRootForPath(root, req.Path)
			if !ok {
				continue
			}
			stateDB = filepath.Join(profileRoot, "state.db")
		} else {
			var ok bool
			stateDB, _, ok = hermesArchivePathsForEvent(root, req.Path)
			if !ok {
				continue
			}
		}
		if parser.SamePath(req.Path, stateDB) {
			return []parser.StoredSourceHintScope{{Path: stateDB, IncludeVirtualMembers: true}}
		}
	}
	return nil
}

// ReconciliationAggregateMemberPaths maps an aggregate-owned state.db row to
// the sources streamed discovery emits for that member: the virtual
// state.db#<id> path for state-backed sessions and both transcript file
// shapes for transcript-backed ones. Container discovery stamps every
// session with the container path itself (see Parse), which always exists,
// so a removed member would otherwise never trip the missing-path check.
func (p *hermesProvider) ReconciliationAggregateMemberPaths(
	path, fullSessionID string,
) []string {
	path = filepath.Clean(path)
	if filepath.Base(path) != "state.db" {
		return nil
	}
	rawID := strings.TrimPrefix(fullSessionID, string(p.sources.agent)+":")
	if rawID == fullSessionID || !isValidHermesSessionID(rawID) {
		return nil
	}
	sessionsDir := filepath.Join(filepath.Dir(path), "sessions")
	return []string{
		parser.VirtualSourcePath(path, rawID),
		filepath.Join(sessionsDir, rawID+".jsonl"),
		filepath.Join(sessionsDir, "session_"+rawID+".json"),
	}
}

func (p *hermesProvider) FindSource(
	ctx context.Context,
	req parser.FindSourceRequest,
) (parser.SourceRef, bool, error) {
	req = parser.ProviderFindRequestWithRawSessionID(p.Def, req)
	return p.sources.FindSource(ctx, req)
}

func (p *hermesProvider) Fingerprint(
	ctx context.Context,
	source parser.SourceRef,
) (parser.SourceFingerprint, error) {
	return p.sources.Fingerprint(ctx, source)
}

func WriteHermesSessionJSONL(ctx context.Context,
	w io.Writer, storedPath string, roots []string, rawSessionID string,
) error {
	var storedStateErr error
	if path := parser.ResolveSourceFilePath(storedPath); filepath.Base(path) == "state.db" {
		if _, err := os.Stat(path); err == nil {
			err = writeHermesStateSessionJSONL(ctx, w, path, rawSessionID)
			if err == nil {
				return nil
			}
			_, hasLookupErr := errors.AsType[hermesStateLookupError](err)
			if !errors.Is(err, os.ErrNotExist) &&
				!hasLookupErr {
				return err
			}
			storedStateErr = err
		}
		if transcript := findHermesSourceFile(
			filepath.Join(filepath.Dir(path), "sessions"),
			rawSessionID,
		); transcript != "" {
			return copyHermesTranscriptFile(w, transcript)
		}
	}
	def, ok := parser.AgentByType(parser.AgentHermes)
	if !ok {
		return errors.New("hermes provider unavailable")
	}
	provider := NewProviderFactory(def).NewProvider(parser.ProviderConfig{Roots: roots})
	hp, ok := provider.(*hermesProvider)
	if !ok {
		return errors.New("hermes provider unavailable")
	}
	source, found, err := hp.FindSource(
		ctx,
		parser.FindSourceRequest{RawSessionID: rawSessionID},
	)
	if err != nil {
		return err
	}
	if !found {
		if storedStateErr != nil && !errors.Is(storedStateErr, os.ErrNotExist) {
			return storedStateErr
		}
		return fmt.Errorf(
			"hermes session %s source not found: %w",
			rawSessionID, os.ErrNotExist,
		)
	}
	src, ok := hp.sources.sourceFromRef(source)
	if !ok {
		return errors.New("hermes source path unavailable")
	}
	if src.StateDB != "" && src.SessionID != "" {
		return writeHermesStateSessionJSONL(ctx, w, src.StateDB, src.SessionID)
	}
	if filepath.Base(src.Path) == "state.db" {
		return writeHermesStateSessionJSONL(ctx, w, src.Path, rawSessionID)
	}
	return copyHermesTranscriptFile(w, src.Path)
}

func (p *hermesProvider) Parse(
	ctx context.Context,
	req parser.ParseRequest,
) (outcome parser.ParseOutcome, err error) {
	if err := ctx.Err(); err != nil {
		return parser.ParseOutcome{}, err
	}
	src, ok := p.sources.sourceFromRef(req.Source)
	if !ok {
		return parser.ParseOutcome{}, errors.New("hermes source path unavailable")
	}
	path := src.Path
	defer func() {
		sourcePath := parser.FirstNonEmptyJSONLString(src.StateDB, path)
		if p.Config.PathRewriter != nil {
			sourcePath = p.Config.PathRewriter(sourcePath)
		} else if absolute, err := filepath.Abs(sourcePath); err == nil {
			sourcePath = absolute
		}
		var home string
		if p.Config.StableSourceSnapshots && p.Config.PathRewriter != nil {
			home = hermesRawClientHome(sourcePath)
		} else {
			home = hermesLocalHome(sourcePath)
		}
		// Legacy job IDs can repeat across homes on the same machine.
		hash := sha256.Sum256([]byte(home))
		for i := range outcome.Results {
			sess := &outcome.Results[i].Result.Session
			if sess.GroupKey != "" {
				sess.GroupKey = fmt.Sprintf("%s:%x", sess.GroupKey, hash[:4])
			}
		}
	}()
	machine := parser.FirstNonEmptyJSONLString(req.Machine, p.Config.Machine)
	if src.SessionID != "" {
		return p.parseStateMember(ctx, src, req.Source.ProjectHint, machine, req.Fingerprint)
	}
	if filepath.Base(path) == "state.db" {
		results, err := p.parseArchive(ctx, path, req.Source.ProjectHint, machine)
		if err != nil {
			return parser.ParseOutcome{}, err
		}
		// Mirror the legacy engine's stampHermesArchiveResults: every archive
		// session's stored file identity is the state.db path with the
		// aggregate (state.db plus transcripts) size and mtime, so a
		// transcript-only change still refreshes the archive's freshness.
		size, mtime := hermesArchiveEffectiveFileInfo(path)
		out := make([]parser.ParseResultOutcome, 0, len(results))
		for i := range results {
			results[i].Session.File.Path = path
			results[i].Session.File.Size = size
			results[i].Session.File.Mtime = mtime
			if p.spec.relabel != nil {
				p.spec.relabel(&results[i])
			}
			out = append(out, parser.ParseResultOutcome{
				Result:      results[i],
				DataVersion: parser.DataVersionCurrent,
			})
		}
		return parser.ParseOutcome{
			Results:           out,
			ResultSetComplete: true,
			ForceReplace:      true,
		}, nil
	}

	sess, msgs, err := p.parseSession(path, req.Source.ProjectHint, machine)
	if err != nil {
		return parser.ParseOutcome{}, err
	}
	if sess == nil {
		return parser.ParseOutcome{
			ResultSetComplete: true,
			SkipReason:        parser.SkipNoSession,
		}, nil
	}
	if req.Fingerprint.Hash != "" {
		sess.File.Hash = req.Fingerprint.Hash
	}
	// Beside state.db, a session's stored messages can come from the database
	// or from this transcript, so the transcript must replace them. Homes
	// without state.db keep append-only transcript writes.
	_, sessionsDir, besideStateDB := parser.HermesStatePaths(src.Root)
	forceReplace := besideStateDB && hermesPathInTranscriptDir(sessionsDir, path)
	result := parser.ParseResult{Session: *sess, Messages: msgs}
	if p.spec.relabel != nil {
		p.spec.relabel(&result)
	}
	return parser.ParseOutcome{
		Results: []parser.ParseResultOutcome{{
			Result:      result,
			DataVersion: parser.DataVersionCurrent,
		}},
		ResultSetComplete: true,
		ForceReplace:      forceReplace,
	}, nil
}

func (p *hermesProvider) parseStateMember(
	ctx context.Context,
	src hermesSource, project, machine string, fingerprint parser.SourceFingerprint,
) (parser.ParseOutcome, error) {
	conn, err := parser.OpenSQLite(src.StateDB, parser.SqliteReadOptions{})
	if err != nil {
		return parser.ParseOutcome{}, fmt.Errorf("open hermes state db: %w", err)
	}
	defer conn.Close()
	parser.ObserveSharedContainerScan(ctx)
	ss, found, err := readHermesStateSession(ctx, conn, src.SessionID)
	if err != nil {
		return parser.ParseOutcome{}, err
	}
	if !found {
		return parser.ParseOutcome{ResultSetComplete: true, ForceReplace: true, SkipReason: parser.SkipNoSession}, nil
	}

	if err := resolveHermesStateCronJobConn(ctx, conn, &ss); err != nil {
		return parser.ParseOutcome{}, err
	}
	messages, authoritative, err := readHermesStateMessagesForSession(ctx, conn, src.SessionID)
	if err != nil {
		return parser.ParseOutcome{}, err
	}
	hasArchived, err := hermesSessionHasArchivedMessages(ctx, conn, src.SessionID)
	if err != nil {
		return parser.ParseOutcome{}, err
	}
	ss.hasArchivedMessages = hasArchived || authoritative
	result, ok := buildHermesStateResult(
		ss, messages, filepath.Join(filepath.Dir(src.StateDB), "sessions"),
		src.StateDB, project, machine,
	)
	if !ok {
		return parser.ParseOutcome{ResultSetComplete: true, ForceReplace: true, SkipReason: parser.SkipNoSession}, nil
	}
	if p.spec.relabel != nil {
		p.spec.relabel(&result)
	}
	result.Session.File.Path = src.Path
	if fingerprint.Hash != "" {
		result.Session.File.Hash = fingerprint.Hash
	}
	// Store the fingerprint's freshness identity (state.db, WAL and selected
	// transcript) so the engine's stored size+mtime skip recognizes an
	// unchanged member while the container is untouched. The stat is shared
	// by every member, so after any sibling change the engine falls back to
	// the per-member content hash stored above to keep unchanged members
	// from reparsing; without either
	// identity every pass reparses every member and reconciliation work
	// scales with total member count.
	if fingerprint.Size > 0 {
		result.Session.File.Size = fingerprint.Size
	}
	if fingerprint.MTimeNS > 0 {
		result.Session.File.Mtime = fingerprint.MTimeNS
	}
	return parser.ParseOutcome{
		Results:           []parser.ParseResultOutcome{{Result: result, DataVersion: parser.DataVersionCurrent}},
		ResultSetComplete: true,
		ForceReplace:      true,
	}, nil
}

type hermesSource struct {
	Root                    string
	Path                    string
	StateDB                 string
	SessionID               string
	FingerprintSingleMember bool
}

type hermesSourceSet struct {
	// agent labels the sources this set emits. Hermes-format forks share
	// the store layout but must not share a discovery namespace: keying
	// sources by agent keeps an Augure Desktop session ID from colliding
	// with a Hermes one.
	agent              parser.AgentType
	roots              []string
	profilesContainers map[string]bool
	// useSpellings is set for raw capture only: raw sync hands each root as a
	// role-bearing selector, so a root's role and the spelled-home database
	// watch come from the root string itself. Local sync keeps the resolved
	// roots.
	useSpellings bool
	// linked maps a bare .../sessions selector that is a link to the directory
	// configuration bound it to, so a link retargeted after load never moves a
	// running provider's configured root. Raw capture only.
	linked map[string]string
}

func newHermesSourceSet(agent parser.AgentType, roots []string) hermesSourceSet {
	if agent == "" {
		agent = parser.AgentHermes
	}
	return hermesSourceSet{agent: agent, roots: sourceset.CleanJSONLRoots(roots)}
}

func newHermesSourceSetWithConfig(agent parser.AgentType, cfg parser.ProviderConfig) hermesSourceSet {
	sources := newHermesSourceSet(agent, cfg.Roots)
	sources.useSpellings = agent == parser.AgentHermes && cfg.RawCaptureHermesSpellings
	markContainer := func(root string) {
		if sources.profilesContainers == nil {
			sources.profilesContainers = make(map[string]bool)
		}
		sources.profilesContainers[filepath.Clean(root)] = true
	}
	// A root spelled as both the container and a real bare sessions directory
	// has two selectors; the container's own lexical selector carries its role,
	// so neither the saved flag nor the metadata may make the bare root one.
	colliding := make(map[string]bool)
	if sources.useSpellings {
		for root, spellings := range cfg.MetadataDirs {
			colliding[filepath.Clean(root)] = HermesRawContainerCollides(root, spellings)
		}
	}
	for root, enabled := range cfg.RawCaptureHermesProfilesContainerRoots {
		if enabled && !colliding[filepath.Clean(root)] {
			markContainer(root)
		}
	}
	if sources.useSpellings {
		// A linked profiles container resolves to a plain root, so its role
		// comes from the spelling configuration recorded before resolving it.
		for root, spellings := range cfg.MetadataDirs {
			collides := colliding[filepath.Clean(root)]
			if !collides && slices.ContainsFunc(spellings, isHermesProfilesContainer) {
				markContainer(root)
			}
			for _, spelling := range spellings {
				// Raw sync selects a contained bare link as <home>/sessions, and
				// a colliding container as its own lexical selector.
				if filepath.Base(spelling) != "sessions" && (!collides || !isHermesProfilesContainer(spelling)) {
					continue
				}
				selector := HermesRawSelector(spelling)
				if parser.SamePath(selector, root) {
					continue
				}
				if sources.linked == nil {
					sources.linked = make(map[string]string)
				}
				sources.linked[selector] = filepath.Clean(root)
			}
		}
	}
	return sources
}

// HermesRawSelector is the selector raw sync uses for a spelling whose leaf may
// be a link: the spelled leaf under its resolved parent.
func HermesRawSelector(spelling string) string {
	return filepath.Join(hermesRawEventPath(filepath.Dir(spelling)), filepath.Base(spelling))
}

// HermesRawContainerCollides reports whether root is spelled both as the
// profiles container and as a real bare sessions directory, which would
// otherwise share one selector string.
func HermesRawContainerCollides(root string, spellings []string) bool {
	return slices.ContainsFunc(spellings, isHermesProfilesContainer) &&
		slices.ContainsFunc(spellings, func(spelling string) bool {
			return filepath.Base(spelling) == "sessions" && parser.SamePath(HermesRawSelector(spelling), root)
		})
}

// physical returns the directory a raw selector was bound to at configuration
// load: a bare sessions link's target, otherwise the selector itself.
func (s hermesSourceSet) physical(root string) string {
	if target, ok := s.linked[filepath.Clean(root)]; ok {
		return target
	}
	return root
}

// IsHermesProfilesContainerPath reports whether path is spelled as the default
// Hermes profiles container, which raw sync keeps as a container selector.
func IsHermesProfilesContainerPath(path string) bool {
	return isHermesProfilesContainer(path)
}

func (s hermesSourceSet) isProfilesContainer(root string) bool {
	return isHermesProfilesContainer(root) || s.profilesContainers[filepath.Clean(root)]
}

// The default Hermes roots include the stable profiles container rather than
// its current children. Expanding direct children during discovery lets a
// long-running provider see profiles created after initialization.
func isHermesProfilesContainer(root string) bool {
	root = filepath.Clean(root)
	return filepath.Base(root) == "profiles" &&
		filepath.Base(filepath.Dir(root)) == ".hermes"
}

// IsHermesProfilesContainerRoot reports whether a configured root is a
// dynamic profiles container rather than one profile home, including a
// container whose configured spelling was resolved by configuration.
func (p *hermesProvider) IsHermesProfilesContainerRoot(root string) bool {
	if p.spec.agent != parser.AgentHermes {
		return false
	}
	// Only a selected container counts; an explicit state.db sharing the
	// directory selects that home alone.
	for _, entry := range p.hermesRawRoots() {
		if entry.Container && (parser.SamePath(entry.Dir, root) || parser.SamePath(entry.Target, root)) {
			return true
		}
	}
	return false
}

// IsHermesProfilesContainerSelector reports whether one configured selector
// string is a profiles container, unlike the root form above, which answers
// for every selector that shares the directory.
func (p *hermesProvider) IsHermesProfilesContainerSelector(selector string) bool {
	if p.spec.agent != parser.AgentHermes {
		return false
	}
	for _, entry := range p.hermesRawRoots() {
		if entry.Container && parser.SamePath(entry.Dir, selector) {
			return true
		}
	}
	return false
}

// hermesProfileArchiveRoots expands a profiles container into its current
// per-profile archive roots. A missing container simply means no profiles
// exist yet; any other ReadDir failure (permissions, transient I/O) is
// returned so callers report the expansion as incomplete discovery instead
// of silently claiming zero profiles — the resolved reconciliation scope
// still proves the whole container, so a swallowed failure would let the
// engine tombstone every stored hermes session under it as source_missing.
func hermesProfileArchiveRoots(profilesRoot string) ([]string, error) {
	entries, err := os.ReadDir(profilesRoot)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf(
			"expand hermes profiles container %s: %w", profilesRoot, err,
		)
	}
	roots := make([]string, 0, len(entries))
	for _, entry := range entries {
		if !isHermesProfileEntry(entry) {
			continue
		}
		roots = append(roots, filepath.Join(profilesRoot, entry.Name()))
	}
	return roots, nil
}

// isHermesProfileEntry reports whether a profiles-container child is a
// profile home. Symlinks and files are not followed or treated as profiles.
func isHermesProfileEntry(entry os.DirEntry) bool {
	return entry.IsDir() && entry.Type()&os.ModeSymlink == 0
}

// expandedRoots returns every discoverable archive root, expanding profiles
// containers into their children. The returned roots always include every
// root that did expand; a non-nil error joins the container expansion
// failures so callers can act on the healthy subset while reporting the
// failure as incomplete discovery rather than an authoritative empty scope.
func (s hermesSourceSet) expandedRoots() ([]string, error) {
	var roots []string
	var expandErr error
	for _, root := range s.roots {
		if s.isProfilesContainer(root) {
			profileRoots, err := hermesProfileArchiveRoots(root)
			if err != nil {
				expandErr = errors.Join(expandErr, err)
			}
			roots = append(roots, profileRoots...)
			continue
		}
		roots = append(roots, root)
	}
	return roots, expandErr
}

// incompleteProfileExpansionError wraps a profiles-container expansion
// failure in the DiscoveryIncompleteError taxonomy so the sync engine
// retains reconciliation markers and retries instead of tombstoning.
func incompleteProfileExpansionError(expandErr error) error {
	return parser.IncompleteDiscoveryError(
		parser.AgentHermes, "expand profiles container", expandErr,
	)
}

func hermesProfileRootForPath(profilesRoot, changedPath string) (string, bool) {
	profilesRoot = filepath.Clean(profilesRoot)
	changedPath = filepath.Clean(changedPath)
	rel, err := filepath.Rel(profilesRoot, changedPath)
	if err != nil || rel == "." || rel == ".." ||
		strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	name := rel
	if before, _, ok := strings.Cut(rel, string(filepath.Separator)); ok {
		name = before
	}
	if name == "" || name == "." || name == ".." {
		return "", false
	}
	return filepath.Join(profilesRoot, name), true
}

// hermesLocalHome derives the home that scopes legacy cron group keys from a
// local source path. Stored local group keys depend on this spelling, so
// hosted parsing uses hermesRawClientHome, which reproduces the client's
// result on any worker OS; the two agree on native paths.
func hermesLocalHome(sourcePath string) string {
	sourcePath = strings.ReplaceAll(sourcePath, `\`, "/")
	home := filepath.Dir(sourcePath)
	if filepath.Base(sourcePath) != "state.db" && filepath.Base(home) == "sessions" {
		home = filepath.Dir(home)
	}
	return filepath.Clean(home)
}

func (s hermesSourceSet) Discover(ctx context.Context) ([]parser.SourceRef, error) {
	var sources []parser.SourceRef
	seen := make(map[string]struct{})
	err := s.DiscoverEach(ctx, func(source parser.SourceRef) error {
		parser.AddJSONLSource(source, &sources, seen)
		return nil
	})
	parser.SortJSONLSources(sources)
	return sources, err
}

func (s hermesSourceSet) DiscoverEach(ctx context.Context, yield func(parser.SourceRef) error) error {
	var discoveryErr error
	appendDiscoveryErr := func(err error) {
		err = parser.IncompleteDiscoveryError(
			s.agent, "stream configured root", err,
		)
		if discoveryErr == nil {
			discoveryErr = err
			return
		}
		discoveryErr = errors.Join(discoveryErr, err)
	}
	discoverTranscripts := func(root, sessionsDir, stateDB string) error {
		return s.discoverTranscriptEach(
			ctx, root, sessionsDir, stateDB, func(source parser.SourceRef) error {
				if err := yield(source); err != nil {
					return parser.DiscoveryYieldError{Cause: err}
				}
				return nil
			},
		)
	}
	roots, expandErr := s.expandedRoots()
	if expandErr != nil {
		appendDiscoveryErr(expandErr)
	}
	for _, root := range roots {
		if err := ctx.Err(); err != nil {
			return err
		}
		if stateDB, sessionsDir, ok := parser.HermesStatePaths(root); ok {
			yieldedAny, err := s.discoverStateEach(ctx, root, stateDB, yield)
			if err != nil {
				if cause, ok := parser.DiscoveryYieldCause(err); ok {
					return cause
				}
				if yieldedAny || ctx.Err() != nil {
					if ctxErr := ctx.Err(); ctxErr != nil {
						return ctxErr
					}
					appendDiscoveryErr(err)
					continue
				}
				log.Printf(
					"hermes: state db discovery failed for %s: %v; "+
						"falling back to transcripts",
					stateDB, err,
				)
				stateErr := err
				fallbackErr := discoverTranscripts(root, sessionsDir, "")
				if cause, ok := parser.DiscoveryYieldCause(fallbackErr); ok {
					return cause
				}
				if ctxErr := ctx.Err(); ctxErr != nil {
					return ctxErr
				}
				appendDiscoveryErr(stateErr)
				if fallbackErr != nil {
					appendDiscoveryErr(fallbackErr)
				}
				continue
			}
			if err := discoverTranscripts(root, sessionsDir, stateDB); err != nil {
				if cause, ok := parser.DiscoveryYieldCause(err); ok {
					return cause
				}
				if ctxErr := ctx.Err(); ctxErr != nil {
					return ctxErr
				}
				appendDiscoveryErr(err)
				continue
			}
			continue
		}
		transcriptRoot := hermesTranscriptRoot(root)
		if err := discoverTranscripts(root, transcriptRoot, ""); err != nil {
			if cause, ok := parser.DiscoveryYieldCause(err); ok {
				return cause
			}
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			appendDiscoveryErr(err)
			continue
		}
	}
	return discoveryErr
}

func (s hermesSourceSet) discoverStateEach(
	ctx context.Context, root, stateDB string, yield func(parser.SourceRef) error,
) (bool, error) {
	conn, err := parser.OpenSQLite(stateDB, parser.SqliteReadOptions{})
	if err != nil {
		return false, fmt.Errorf("open hermes state db: %w", err)
	}
	defer conn.Close()
	parser.ObserveSharedContainerScan(ctx)
	if err := checkHermesStateSchema(ctx, conn); err != nil {
		return false, err
	}
	rows, err := conn.QueryContext(ctx,
		"SELECT id, started_at, ended_at FROM sessions ORDER BY id",
	)
	if err != nil {
		return false, fmt.Errorf("query hermes sessions: %w", err)
	}
	defer rows.Close()
	yieldedAny := false
	for rows.Next() {
		var id string
		// started_at/ended_at scan into `any` rather than float64: a
		// malformed value in one session's row (the per-session parse
		// error this discovery pass must stay isolated from) must not
		// fail rows.Scan and abort the whole streaming pass over every
		// sibling. hermesRowRecency tolerates whatever comes back.
		var startedAtRaw, endedAtRaw any
		if err := rows.Scan(&id, &startedAtRaw, &endedAtRaw); err != nil {
			return yieldedAny, fmt.Errorf("scan hermes session id: %w", err)
		}
		if !isValidHermesSessionID(id) {
			continue
		}
		parser.ObserveStreamingDiscoveryBuffer(ctx, 1)
		yieldedAny = true
		source := s.stateMemberSourceRef(root, stateDB, id)
		// parse-diff's --limit sampling orders discovered files by this
		// recency when a path has no on-disk existence to stat (true for
		// every state.db#<id> member). The row's own timestamps are a
		// cheap, already-fetched substitute for a full fingerprint, which
		// a streaming discovery pass can't afford to compute per member.
		if recency := hermesRowRecency(startedAtRaw, endedAtRaw); !recency.IsZero() {
			source.DiscoveryMTimeNS = recency.UnixNano()
		}
		if err := yield(source); err != nil {
			return yieldedAny, parser.DiscoveryYieldError{Cause: err}
		}
	}
	return yieldedAny, rows.Err()
}

// hermesRowRecency converts a sessions row's started_at/ended_at values,
// scanned as `any` so a malformed value can't fail the row scan, into the
// later of the two as a time. A value that isn't a usable number is
// ignored rather than treated as an error: this is a best-effort ordering
// hint for parse-diff's --limit sampling, not a correctness signal.
func hermesRowRecency(startedAtRaw, endedAtRaw any) time.Time {
	started := hermesAnyToUnixSeconds(startedAtRaw)
	ended := hermesAnyToUnixSeconds(endedAtRaw)
	return parser.HermesUnixTime(max(started, ended))
}

func hermesAnyToUnixSeconds(v any) float64 {
	switch n := v.(type) {
	case float64:
		return n
	case int64:
		return float64(n)
	case []byte:
		f, err := strconv.ParseFloat(string(n), 64)
		if err != nil {
			return 0
		}
		return f
	case string:
		f, err := strconv.ParseFloat(n, 64)
		if err != nil {
			return 0
		}
		return f
	default:
		return 0
	}
}

func (s hermesSourceSet) discoverTranscriptEach(
	ctx context.Context, root, sessionsDir, stateDB string,
	yield func(parser.SourceRef) error,
) error {
	// One read-only connection serves every membership check in the
	// pass; opening state.db per transcript file would scale
	// reconciliation work with archive size instead of the changed batch.
	// Opened lazily so transcript-free directories cost nothing.
	var membership *hermesStateMembership
	defer func() {
		if membership != nil {
			membership.Close()
		}
	}()
	return s.discoverTranscriptEachWithMembership(ctx, root, sessionsDir, func(id string) (bool, error) {
		if stateDB == "" {
			return false, nil
		}
		if membership == nil {
			opened, err := openHermesStateMembership(ctx, stateDB)
			if err != nil {
				return false, err
			}
			membership = opened
		}
		return membership.Has(ctx, id)
	}, yield)
}

func (s hermesSourceSet) discoverTranscriptEachWithMembership(
	ctx context.Context, root, sessionsDir string,
	has func(string) (bool, error), yield func(parser.SourceRef) error,
) error {
	return parser.StreamDirectoryEntries(ctx, sessionsDir, func(entry os.DirEntry) error {
		if entry.IsDir() {
			return nil
		}
		name := entry.Name()
		id := HermesSessionID(name)
		if !isValidHermesSessionID(id) {
			return nil
		}
		switch {
		case strings.HasSuffix(name, ".jsonl"):
		case strings.HasPrefix(name, "session_") && strings.HasSuffix(name, ".json"):
			if parser.IsRegularFile(filepath.Join(sessionsDir, id+".jsonl")) {
				return nil
			}
		default:
			return nil
		}
		found, err := has(id)
		if err != nil {
			return err
		}
		if found {
			return nil
		}
		ref, ok := s.transcriptSourceRef(root, filepath.Join(sessionsDir, name))
		if !ok {
			return nil
		}
		return yield(ref)
	})
}

// hermesStateMembership answers "does state.db hold a readable member for
// this session id" through one read-only connection reused for a whole
// discovery pass.
type hermesStateMembership struct {
	conn *sql.DB
}

func openHermesStateMembership(
	ctx context.Context, stateDB string,
) (*hermesStateMembership, error) {
	conn, err := parser.OpenSQLite(stateDB, parser.SqliteReadOptions{})
	if err != nil {
		return nil, fmt.Errorf("open hermes state db: %w", err)
	}
	parser.ObserveSharedContainerScan(ctx)
	return &hermesStateMembership{conn: conn}, nil
}

// Has defers to hermesStateDBHasReadableSession on this pass's shared
// connection; see that function for what "has" means here.
func (m *hermesStateMembership) Has(ctx context.Context, rawID string) (bool, error) {
	return hermesStateDBHasReadableSession(ctx, m.conn, rawID)
}

func (m *hermesStateMembership) Close() {
	m.conn.Close()
}

func (s hermesSourceSet) WatchPlan(context.Context) (parser.WatchPlan, error) {
	roots := make([]parser.WatchRoot, 0, len(s.roots))
	for _, root := range s.roots {
		if s.isProfilesContainer(root) {
			physical := s.physical(root)
			roots = append(roots, parser.WatchRoot{
				Path:         physical,
				Recursive:    true,
				IncludeGlobs: []string{"state.db", "state.db-wal", "*.jsonl", "session_*.json"},
				DebounceKey:  string(s.agent) + ":profiles:" + physical,
			})
			continue
		}
		if home, ok := s.spelledSessionsHome(root); ok {
			// Raw capture takes this home's database; watch it beside the
			// resolved transcripts.
			roots = append(roots, parser.WatchRoot{
				Path:         home,
				IncludeGlobs: []string{"state.db", "state.db-wal"},
				DebounceKey:  string(s.agent) + ":archive:" + root,
			})
		}
		if s.agent == parser.AgentHermes {
			root = hermesWatchRootPath(s.physical(root))
		}
		roots = append(roots, hermesWatchRoots(s.agent, root)...)
	}
	return parser.WatchPlan{Roots: roots}, nil
}

// spelledSessionsHome returns, for raw watch only, the spelled home of a bare
// .../sessions root that configuration resolved to another directory inside
// that home, such as a link to home/transcripts or home/x/sessions. A plain
// sessions directory already watches its home, and a target outside the home
// is selected by raw sync as that home's explicit state.db.
func (s hermesSourceSet) spelledSessionsHome(root string) (string, bool) {
	if !s.useSpellings {
		return "", false
	}
	if filepath.Base(root) != "sessions" {
		return "", false
	}
	home := hermesRawEventPath(filepath.Dir(root))
	resolved := hermesRawEventPath(s.physical(root))
	if !parser.RawCapturePathWithin(home, resolved) || parser.SamePath(resolved, filepath.Join(home, "sessions")) {
		return "", false
	}
	return home, true
}

// hermesReconciliationUnit is one atomic Hermes archive: the smallest scope a
// reconciliation request can resolve to. Every alias spelling of the archive
// resolves to the same identity and the same proof scopes, so no spelling can
// omit the state.db members or the sessions/ transcripts.
type hermesReconciliationUnit struct {
	identity string
	proofs   []parser.StoredSourceHintScope
	stateDB  string
}

// hermesArchiveReconciliationUnit derives the archive identity and physical
// proof scopes for one archive root, mirroring the ownership scopes the
// provider historically declared: virtual members of a present state.db plus
// the transcript directory. A root that is not archive-shaped falls back to a
// plain directory unit.
func hermesArchiveReconciliationUnit(archiveRoot string) hermesReconciliationUnit {
	stateDB, sessionsDir, ok := parser.HermesArchiveRootPaths(archiveRoot)
	if !ok {
		clean := filepath.Clean(archiveRoot)
		return hermesReconciliationUnit{
			identity: parser.AbsoluteHermesPath(clean),
			proofs:   []parser.StoredSourceHintScope{{Path: clean}},
		}
	}
	unit := hermesReconciliationUnit{stateDB: filepath.Clean(stateDB)}
	unit.identity = parser.AbsoluteHermesPath(filepath.Dir(unit.stateDB))
	if parser.IsRegularFile(unit.stateDB) {
		unit.proofs = append(unit.proofs, parser.StoredSourceHintScope{
			Path: unit.stateDB, IncludeVirtualMembers: true,
		})
	}
	unit.proofs = append(unit.proofs, parser.StoredSourceHintScope{
		Path: filepath.Clean(sessionsDir),
	})
	return unit
}

// hermesRequestDenotesArchive reports whether one requested root is inside or
// an alias spelling of the archive anchored at stateDB: the archive directory,
// the state.db file, the sessions/ directory, or any path beneath either.
func hermesRequestDenotesArchive(requested, stateDB string) bool {
	if stateDB == "" {
		return false
	}
	absStateDB := parser.AbsoluteHermesPath(stateDB)
	if qStateDB, _, ok := parser.HermesArchiveRootPaths(requested); ok &&
		parser.SamePath(parser.AbsoluteHermesPath(qStateDB), absStateDB) {
		return true
	}
	if hermesPathWithinOrSame(requested, absStateDB) {
		return true
	}
	sessionsDir := filepath.Join(filepath.Dir(absStateDB), "sessions")
	return hermesPathWithinOrSame(requested, sessionsDir)
}

// hermesProfileScopeRoot resolves a request inside a profiles container to one
// profile's archive root, spelled the way discovery stores it. Selection runs
// against the absolute container so any request spelling picks the right
// profile, but the returned root is always one the container enumerated, never
// anything the caller spelled. That enumeration joins the configured container
// with the on-disk directory name, which is the spelling discovery stores
// under, so proof matches and no request can mint a second identity for one
// profile by naming it differently.
//
// A request the container does not currently own returns false: a profile
// already deleted, a symlinked or non-directory child, which the enumeration
// deliberately skips, or a container that could not be read. The caller
// widens those to the container itself rather than reconstructing a root from
// the request.
func hermesProfileScopeRoot(profiles []string, requested string) (string, bool) {
	for _, candidate := range profiles {
		if hermesPathWithinOrSame(requested, parser.AbsoluteHermesPath(candidate)) {
			return candidate, true
		}
	}
	return "", false
}

func (s hermesSourceSet) reconciliationScopePlan(
	req parser.ReconciliationScopeRequest,
) parser.ReconciliationScopePlan {
	type hermesConfiguredScope struct {
		root      string // configured spelling handed back for traversal
		match     string // absolute cleaned form for containment checks
		container bool
		// profiles is the container's owned children in configured spelling,
		// empty for a directly configured archive or an unreadable container.
		profiles []string
		unit     hermesReconciliationUnit
	}
	var configured []hermesConfiguredScope
	var required []string
	for _, root := range s.roots {
		if strings.TrimSpace(root) == "" {
			continue
		}
		if strings.HasPrefix(strings.ToLower(root), "s3://") {
			required = append(required, root)
			continue
		}
		cfg := hermesConfiguredScope{
			root:  root,
			match: parser.AbsoluteHermesPath(root),
		}
		if s.isProfilesContainer(root) {
			// The container is one coverage identity: profile membership is
			// dynamic, so a pass covers it only by traversing the container
			// itself, and discovery reports an unreadable container as
			// incomplete, which withholds deletion authority.
			cfg.container = true
			cfg.unit = hermesReconciliationUnit{
				identity: cfg.match,
				proofs:   []parser.StoredSourceHintScope{{Path: filepath.Clean(root)}},
			}
			// Enumerated once per resolution rather than per request: a batch
			// of paths under one container would otherwise re-read the same
			// directory for each of them.
			cfg.profiles, _ = hermesProfileArchiveRoots(filepath.Clean(root))
		} else {
			cfg.unit = hermesArchiveReconciliationUnit(root)
		}
		configured = append(configured, cfg)
	}
	for _, cfg := range configured {
		required = append(required, cfg.unit.identity)
	}
	plan := parser.ReconciliationScopePlan{RequiredCoverageIdentities: required}
	scopeIndex := make(map[string]int)
	addScope := func(key, raw string, scope parser.ReconciliationScope) {
		index, ok := scopeIndex[key]
		if !ok {
			scope.RetryRoots = []string{raw}
			scopeIndex[key] = len(plan.Scopes)
			plan.Scopes = append(plan.Scopes, scope)
			return
		}
		// One archive can resolve through several branches — its own
		// configured root and a container's profile enumeration — in any
		// order, depending on how overlapping roots are configured and
		// requested. The colliding scopes describe the same unit, so merge
		// every authority rather than keeping the first arrival's: dropping
		// a later CoverageIdentities would leave a required identity
		// permanently uncovered and withhold aggregate-member deletion from
		// a pass that requested every configured root.
		existing := &plan.Scopes[index]
		if !slices.Contains(existing.RetryRoots, raw) {
			existing.RetryRoots = append(existing.RetryRoots, raw)
		}
		for _, root := range scope.TraversalRoots {
			if !slices.Contains(existing.TraversalRoots, root) {
				existing.TraversalRoots = append(existing.TraversalRoots, root)
			}
		}
		for _, proof := range scope.PhysicalProofScopes {
			if !slices.Contains(existing.PhysicalProofScopes, proof) {
				existing.PhysicalProofScopes = append(
					existing.PhysicalProofScopes, proof,
				)
			}
		}
		for _, identity := range scope.CoverageIdentities {
			if !slices.Contains(existing.CoverageIdentities, identity) {
				existing.CoverageIdentities = append(
					existing.CoverageIdentities, identity,
				)
			}
		}
	}
	for _, raw := range req.Roots {
		if strings.TrimSpace(raw) == "" ||
			strings.HasPrefix(strings.ToLower(raw), "s3://") {
			continue
		}
		requested := parser.AbsoluteHermesPath(raw)
		for _, cfg := range configured {
			if hermesPathWithinOrSame(cfg.match, requested) {
				// The request names the configured root or an ancestor
				// covering it: the whole configured unit is one atomic scope.
				addScope(cfg.unit.identity, raw, parser.ReconciliationScope{
					TraversalRoots:      []string{cfg.root},
					PhysicalProofScopes: cfg.unit.proofs,
					CoverageIdentities:  []string{cfg.unit.identity},
				})
				continue
			}
			if cfg.container {
				if _, inside := hermesProfileRootForPath(
					cfg.match, requested,
				); !inside {
					continue
				}
				if profileRoot, ok := hermesProfileScopeRoot(
					cfg.profiles, requested,
				); ok {
					// A request inside one profile resolves to that profile's
					// archive only. The container identity stays uncovered, so
					// sibling profiles keep their sessions and their authority.
					unit := hermesArchiveReconciliationUnit(profileRoot)
					addScope(unit.identity, raw, parser.ReconciliationScope{
						TraversalRoots:      []string{profileRoot},
						PhysicalProofScopes: unit.proofs,
					})
					continue
				}
				// The container does not own that child: it was deleted, or it
				// is a symlink or a plain file the enumeration skips, or the
				// container could not be read. Reconstructing a root from the
				// request is what four earlier rounds each got wrong, and
				// resolving nothing loses the removal: a deleted profile's
				// sessions would then stay active until the daily archive
				// audit happens to run. The container itself is the nearest
				// scope spelled entirely from configuration, so the request
				// widens to it, proving the container without covering it.
				// Deletion still requires a stat per stored row, so live
				// sibling profiles are retained, and the withheld coverage
				// identity keeps aggregate-member removal out of reach.
				addScope(cfg.unit.identity+"\x00unowned", raw,
					parser.ReconciliationScope{
						TraversalRoots:      []string{cfg.root},
						PhysicalProofScopes: cfg.unit.proofs,
					})
				continue
			}
			if hermesRequestDenotesArchive(requested, cfg.unit.stateDB) {
				// Any alias spelling or interior path of an archive resolves
				// to the identical archive scope, so no spelling can omit the
				// state.db members or the sessions/ transcripts.
				addScope(cfg.unit.identity, raw, parser.ReconciliationScope{
					TraversalRoots:      []string{cfg.root},
					PhysicalProofScopes: cfg.unit.proofs,
					CoverageIdentities:  []string{cfg.unit.identity},
				})
				continue
			}
			if cfg.unit.stateDB == "" &&
				hermesPathWithinOrSame(requested, cfg.match) {
				// A plain transcript-directory root has no archive topology
				// to widen into, so a requested descendant resolves
				// generically: traverse the configured root, prove only the
				// descendant in the configured spelling, claim no coverage.
				// Resolving nothing instead would leave a deleted
				// transcript's session active until the daily archive audit.
				proof := parser.DescendantProofSpelling(
					cfg.match, filepath.Clean(cfg.root), requested,
				)
				addScope("descendant\x00"+proof, raw, parser.ReconciliationScope{
					TraversalRoots:      []string{cfg.root},
					PhysicalProofScopes: []parser.StoredSourceHintScope{{Path: proof}},
				})
			}
		}
	}
	return plan
}

func (s hermesSourceSet) SourceForReconciliation(
	ctx context.Context, path, project string,
) (parser.SourceRef, bool, error) {
	if err := ctx.Err(); err != nil {
		return parser.SourceRef{}, false, err
	}
	path = filepath.Clean(path)
	roots, expandErr := s.expandedRoots()
	for _, root := range roots {
		var source parser.SourceRef
		var ok bool
		if _, _, virtual := parser.ParseVirtualSourcePathForBase(path, "state.db"); virtual {
			source, ok = s.sourceForChangedPath(root, path, false)
		} else if stateDB, sessionsDir, archive := parser.HermesStatePaths(root); archive {
			switch {
			case parser.SamePath(path, stateDB):
				source, ok = s.archiveSourceRef(root, stateDB)
			case hermesPathInTranscriptDir(sessionsDir, path) && parser.IsRegularFile(path):
				source, ok = s.transcriptSourceRef(root, path)
			}
		} else {
			source, ok = s.sourceRef(root, path)
		}
		if !ok {
			continue
		}
		if project != "" {
			source.ProjectHint = project
		}
		return source, true, nil
	}
	if expandErr != nil {
		// Not-found under a failed container expansion is not authoritative:
		// the engine tombstones sessions whose reconciliation source cannot
		// be resolved, so surface the failure and let it retry instead.
		return parser.SourceRef{}, false, incompleteProfileExpansionError(expandErr)
	}
	return parser.SourceRef{}, false, nil
}

func hermesPathWithinOrSame(path, root string) bool {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}
	return rel == "." || rel != ".." &&
		!strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func (s hermesSourceSet) SourcesForChangedPath(
	ctx context.Context,
	req parser.ChangedPathRequest,
) ([]parser.SourceRef, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	allowMissing := sourceset.JSONLMissingPathFallbackAllowed(req)
	for _, root := range s.roots {
		if s.isProfilesContainer(root) {
			if req.WatchRoot != "" && !parser.SamePath(root, req.WatchRoot) {
				continue
			}
			profileRoot, ok := hermesProfileRootForPath(root, req.Path)
			if !ok {
				continue
			}
			root = profileRoot
		} else if req.WatchRoot != "" && !hermesWatchRootMatches(root, req.WatchRoot) {
			continue
		}
		sources, err := s.changedPathSources(ctx, root, req, allowMissing)
		if err != nil || len(sources) > 0 {
			return sources, err
		}
	}
	return nil, nil
}

func (s hermesSourceSet) changedPathSources(
	ctx context.Context, root string, req parser.ChangedPathRequest, allowMissing bool,
) ([]parser.SourceRef, error) {
	path := req.Path
	if stateDB, sessionsDir, ok := parser.HermesStatePaths(root); ok {
		if hermesStatePathAffectsArchive(path, stateDB) {
			if parser.SamePath(path, stateDB+"-wal") && !parser.SqliteWALHasFrames(path) {
				return nil, nil
			}
			if req.AllowWatermarkOnlySources && req.StoredMemberFreshnessPage != nil && req.EventKind != "remove" && parser.IsRegularFile(stateDB) {
				sources, used, err := s.changedHermesMembers(ctx, root, stateDB, sessionsDir, req.StoredMemberFreshnessPage)
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				if used && err == nil {
					return sources, nil
				}
				// Any schema, listing or pager failure retries the full path.
			}
			var sources []parser.SourceRef
			_, err := s.discoverStateEach(ctx, root, stateDB, func(source parser.SourceRef) error {
				sources = append(sources, source)
				return nil
			})
			if err != nil {
				if ctx.Err() != nil {
					return sources, err
				}
				// Root discovery falls back to the transcripts and reports
				// the database failure as incomplete discovery.
				return newHermesSourceSet(s.agent, []string{root}).Discover(ctx)
			}
			// discoverStateEach only enumerates current rows. A session
			// whose row was deleted since the last sync, with its
			// transcript still on disk, would otherwise go unsynced by
			// this event until the next full sync notices it. Surface it
			// here too, the same way full sync's DiscoverEach does for
			// every root, scoped to just this one root.
			if transcriptErr := s.discoverTranscriptEach(
				ctx, root, sessionsDir, stateDB, func(source parser.SourceRef) error {
					sources = append(sources, source)
					return nil
				},
			); transcriptErr != nil {
				if ctx.Err() != nil {
					return sources, ctx.Err()
				}
				return sources, parser.IncompleteDiscoveryError(
					s.agent, "discover orphaned transcripts", transcriptErr,
				)
			}
			return sources, nil
		}
		if hermesPathInTranscriptDir(sessionsDir, path) {
			id := HermesSessionID(filepath.Base(path))
			if !isValidHermesSessionID(id) {
				return nil, nil
			}
			found, lookupErr := hermesStateDBHasSession(ctx, stateDB, id)
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if lookupErr != nil {
				lookupErr = parser.IncompleteDiscoveryError(s.agent, "resolve transcript membership", lookupErr)
			}
			if found {
				source := s.stateMemberSourceRef(root, stateDB, id)
				src := source.Opaque.(hermesSource)
				src.FingerprintSingleMember = true
				source.Opaque = src
				return []parser.SourceRef{source}, nil
			}
			selected := findHermesSourceFile(sessionsDir, id)
			if selected == "" {
				if !allowMissing {
					return nil, lookupErr
				}
				selected = path
			}
			source, _ := s.transcriptSourceRef(root, selected)
			return []parser.SourceRef{source}, lookupErr
		}
	}
	source, ok := s.sourceForChangedPath(root, path, allowMissing)
	if !ok {
		return nil, nil
	}
	return []parser.SourceRef{source}, nil
}

func (s hermesSourceSet) FindSource(
	ctx context.Context,
	req parser.FindSourceRequest,
) (parser.SourceRef, bool, error) {
	if err := ctx.Err(); err != nil {
		return parser.SourceRef{}, false, err
	}
	roots, expandErr := s.expandedRoots()
	// Not-found is only authoritative when every profiles container
	// expanded; otherwise return the expansion failure so callers retry
	// instead of treating the source as gone.
	notFound := func() (parser.SourceRef, bool, error) {
		if expandErr != nil {
			return parser.SourceRef{}, false, incompleteProfileExpansionError(expandErr)
		}
		return parser.SourceRef{}, false, nil
	}
	for _, path := range []string{req.StoredFilePath, req.FingerprintKey} {
		if path == "" {
			continue
		}
		stateDB, sessionID, member := parser.ParseVirtualSourcePathForBase(path, "state.db")
		if member {
			if !parser.IsRegularFile(stateDB) {
				continue
			}
			// A stored member path is only live while state.db still owns
			// that session. If the row is gone, or the db can't be read,
			// resolve the transcript by session ID instead of returning a
			// dead member result.
			if isValidHermesSessionID(sessionID) {
				found, lookupErr := hermesStateDBHasSession(ctx, stateDB, sessionID)
				if ctx.Err() != nil {
					return parser.SourceRef{}, false, ctx.Err()
				}
				if lookupErr != nil {
					log.Printf(
						"hermes: state db lookup failed for %s: %v; "+
							"falling back to transcripts", stateDB, lookupErr,
					)
				}
				if lookupErr != nil || !found {
					ownerFirst, _ := hermesRootsOwnerFirst(roots, path)
					if source, ok := s.transcriptSourceByRawID(ownerFirst, sessionID); ok {
						return source, true, nil
					}
					continue
				}
			}
			for _, root := range roots {
				source, ok := s.sourceRef(root, path)
				if !ok {
					source, ok = s.sourceForPath(root, path)
				}
				if ok {
					return source, true, nil
				}
			}
			continue
		}
		// A stored transcript path may be stale if state.db now owns the
		// session; prefer the state member so refresh picks up the
		// database's content again.
		if sessionID := HermesSessionID(filepath.Base(path)); isValidHermesSessionID(sessionID) {
			for _, root := range roots {
				stateDB, sessionsDir, ok := parser.HermesStatePaths(root)
				if !ok || !hermesPathInTranscriptDir(sessionsDir, path) {
					continue
				}
				found, lookupErr := hermesStateDBHasSession(ctx, stateDB, sessionID)
				if ctx.Err() != nil {
					return parser.SourceRef{}, false, ctx.Err()
				}
				if lookupErr != nil {
					log.Printf(
						"hermes: state db lookup failed for %s: %v; "+
							"keeping transcript", stateDB, lookupErr,
					)
					continue
				}
				if found {
					return s.stateMemberSourceRef(root, stateDB, sessionID), true, nil
				}
			}
		}
		for _, root := range roots {
			// A bare state.db hint is what pre-per-session syncs always
			// stamped. Matching it here would hand a session-specific
			// request the whole-archive source, which SyncSingleSessionContext
			// then reparses and ForceReplaces in full -- undoing every
			// sibling's per-session migration in the same archive. Fall
			// through to the RawSessionID lookup below instead, which
			// resolves this session's own member.
			if stateDB, _, ok := parser.HermesStatePaths(root); ok &&
				req.RawSessionID != "" && parser.SamePath(filepath.Clean(path), filepath.Clean(stateDB)) {
				continue
			}
			// A stored transcript path can be stale in format, not just
			// stale versus state.db (handled above): a session first
			// stored from the legacy session_<id>.json snapshot, which
			// later gained a real <id>.jsonl, must refresh from the
			// jsonl -- the same preference discovery and changed-path
			// handling already give it via findHermesSourceFile. Resolve
			// by session ID instead of trusting the stored path's exact
			// file, so refresh doesn't stay stuck rereading the
			// superseded snapshot. Only the root that owns the stored path
			// may answer here: another root can hold an unrelated session
			// with the same ID. The RawSessionID lookup below searches the
			// remaining roots when the owning root no longer has it.
			if sessionID := HermesSessionID(filepath.Base(path)); isValidHermesSessionID(sessionID) {
				if !hermesPathInTranscriptDir(hermesTranscriptRoot(root), path) {
					continue
				}
				if source, ok := s.transcriptSourceForRoot(root, sessionID); ok {
					return source, true, nil
				}
				continue
			}
			if source, ok := s.sourceRef(root, path); ok {
				return source, true, nil
			}
		}
	}
	if req.RawSessionID == "" {
		return notFound()
	}
	lookupRoots := roots
	for _, path := range []string{req.StoredFilePath, req.FingerprintKey} {
		if path == "" {
			continue
		}
		if ordered, ok := hermesRootsOwnerFirst(roots, path); ok {
			lookupRoots = ordered
			break
		}
	}
	for _, root := range lookupRoots {
		if stateDB, _, ok := parser.HermesStatePaths(root); ok &&
			isValidHermesSessionID(req.RawSessionID) {
			found, err := hermesStateDBHasSession(ctx, stateDB, req.RawSessionID)
			switch {
			case err != nil:
				// Mirror parseArchive: an unreadable or schema-incompatible
				// state.db falls back to transcripts rather than aborting the
				// lookup, so a valid transcript session next to a bad state.db
				// stays resolvable for resync.
				log.Printf(
					"hermes: state db lookup failed for %s: %v; "+
						"falling back to transcripts", stateDB, err,
				)
			case !found:
			default:
				return s.stateMemberSourceRef(root, stateDB, req.RawSessionID), true, nil
			}
		}
		if source, ok := s.transcriptSourceForRoot(root, req.RawSessionID); ok {
			return source, true, nil
		}
	}
	return notFound()
}

type hermesStateLookupError struct {
	err error
}

func (e hermesStateLookupError) Error() string {
	return e.err.Error()
}

func (e hermesStateLookupError) Unwrap() error {
	return e.err
}

func hermesStateDBHasSession(ctx context.Context, stateDB string, rawID string) (bool, error) {
	conn, err := parser.OpenSQLite(stateDB, parser.SqliteReadOptions{})
	if err != nil {
		return false, fmt.Errorf("open hermes state db: %w", err)
	}
	defer conn.Close()
	parser.ObserveSharedContainerScan(ctx)
	if err := checkHermesStateSchema(ctx, conn); err != nil {
		return false, err
	}
	return hermesStateDBHasReadableSession(ctx, conn, rawID)
}

// hermesStateDBHasReadableSession reports whether conn holds a session row
// for rawID that the per-session reader can read. A row that exists but does
// not scan, such as a malformed started_at or a message with a malformed
// timestamp, does not count: callers use this answer to decide whether the
// session's transcript should stand in for it. That row's own state.db
// member still reports the scan failure as its parse error.
//
// Only scan failures mean "not a member". A failed query, such as a busy or
// unreadable database, is returned to the caller: answering "not a member"
// would let a transient read failure swap the session's source to its
// transcript.
//
// The message check selects only timestamps. Discovery runs this check for
// every transcript beside state.db, so reading message content here would
// read the whole archive on each pass.
func hermesStateDBHasReadableSession(
	ctx context.Context, conn *sql.DB, rawID string,
) (bool, error) {
	sessionRows, err := conn.QueryContext(ctx, hermesStateSessionQuery, rawID)
	if err != nil {
		return false, fmt.Errorf("query hermes session %s: %w", rawID, err)
	}
	readable, err := hermesRowsScanCleanly(ctx, sessionRows, func(rows *sql.Rows) error {
		_, err := scanHermesStateSession(rows)
		return err
	})
	if err != nil {
		return false, fmt.Errorf("query hermes session %s: %w", rawID, err)
	}
	if !readable.scanned || readable.malformed {
		return false, nil
	}
	cols, err := readHermesMessageColumns(ctx, conn)
	if err != nil {
		return false, fmt.Errorf("inspect hermes messages for %s: %w", rawID, err)
	}
	timestampRows, err := conn.QueryContext(ctx, hermesStateMessageTimestampsQueryString(cols), rawID)
	if err != nil {
		return false, fmt.Errorf("query hermes messages for %s: %w", rawID, err)
	}
	readable, err = hermesRowsScanCleanly(ctx, timestampRows, func(rows *sql.Rows) error {
		var id int64
		var ts float64
		var displayOrder sql.NullInt64
		return rows.Scan(&id, &ts, &displayOrder)
	})
	if err != nil {
		return false, fmt.Errorf("query hermes messages for %s: %w", rawID, err)
	}
	return !readable.malformed, nil
}

type hermesRowsScanResult struct {
	scanned   bool
	malformed bool
}

// hermesRowsScanCleanly scans every row and closes rows. It reports a row
// that fails to scan as malformed, and returns query and iteration failures
// as errors.
func hermesRowsScanCleanly(
	ctx context.Context, rows *sql.Rows, scan func(*sql.Rows) error,
) (hermesRowsScanResult, error) {
	defer rows.Close()
	var result hermesRowsScanResult
	for rows.Next() {
		result.scanned = true
		if err := scan(rows); err != nil {
			// A cancelled context closes rows, so the scan fails for that
			// reason rather than because the row is malformed.
			if ctxErr := ctx.Err(); ctxErr != nil {
				return hermesRowsScanResult{}, ctxErr
			}
			result.malformed = true
			return result, nil
		}
	}
	if err := rows.Err(); err != nil {
		return hermesRowsScanResult{}, err
	}
	return result, rows.Close()
}

func (s hermesSourceSet) Fingerprint(
	ctx context.Context,
	source parser.SourceRef,
) (parser.SourceFingerprint, error) {
	if err := ctx.Err(); err != nil {
		return parser.SourceFingerprint{}, err
	}
	src, ok := s.sourceFromRef(source)
	if !ok {
		return parser.SourceFingerprint{}, errors.New("hermes source path unavailable")
	}
	path := src.Path
	if src.SessionID != "" {
		return hermesStateMemberFingerprint(ctx, source, src)
	}
	if filepath.Base(path) == "state.db" {
		return hermesArchiveFingerprint(source, path)
	}
	info, err := os.Stat(path)
	if err != nil {
		return parser.SourceFingerprint{}, fmt.Errorf("stat %s: %w", path, err)
	}
	if info.IsDir() {
		return parser.SourceFingerprint{}, fmt.Errorf("stat %s: source is a directory", path)
	}
	hash, err := sourceset.HashJSONLSourceFileContext(ctx, path)
	if err != nil {
		return parser.SourceFingerprint{}, err
	}
	return parser.SourceFingerprint{
		Key:     parser.FirstNonEmptyJSONLString(source.FingerprintKey, source.Key, path),
		Size:    info.Size(),
		MTimeNS: info.ModTime().UnixNano(),
		Hash:    hash,
	}, nil
}

func (s hermesSourceSet) sourceFromRef(source parser.SourceRef) (hermesSource, bool) {
	switch src := source.Opaque.(type) {
	case hermesSource:
		return src, src.Path != ""
	case *hermesSource:
		if src != nil && src.Path != "" {
			return *src, true
		}
	}
	// Expansion failures are not reportable through this boolean seam;
	// callers (Fingerprint, Parse) already turn "not found" into an error
	// the sync engine retries, so search only the roots that expanded.
	roots, _ := s.expandedRoots()
	for _, candidate := range []string{
		source.DisplayPath,
		source.FingerprintKey,
		source.Key,
	} {
		for _, root := range roots {
			if ref, ok := s.sourceForPath(root, candidate); ok {
				src := ref.Opaque.(hermesSource)
				return src, true
			}
		}
	}
	return hermesSource{}, false
}

// transcriptSourceForRoot resolves a session's transcript file by its raw
// session ID under one configured root, without consulting state.db.
func (s hermesSourceSet) transcriptSourceForRoot(
	root, sessionID string,
) (parser.SourceRef, bool) {
	transcriptRoot := hermesTranscriptRoot(root)
	path := findHermesSourceFile(transcriptRoot, sessionID)
	if path == "" {
		return parser.SourceRef{}, false
	}
	return s.sourceRef(root, path)
}

// transcriptSourceByRawID resolves a session's transcript file by its raw
// session ID across the configured roots, without consulting state.db.
// hermesRootsOwnerFirst moves the root that owns path to the front of roots.
// A root owns its state.db, that database's members, and its transcripts,
// even after its state.db is deleted. Another configured root can hold an
// unrelated session with the same ID, so a session-ID lookup for a stored
// path must try the owning root first. It reports false, with roots
// unchanged, when no root owns path.
func hermesRootsOwnerFirst(roots []string, path string) ([]string, bool) {
	if stateDB, _, member := parser.ParseVirtualSourcePathForBase(path, "state.db"); member {
		path = stateDB
	}
	for i, root := range roots {
		stateDB, _, isArchive := parser.HermesArchiveRootPaths(root)
		if (isArchive && parser.SamePath(path, stateDB)) ||
			hermesPathInTranscriptDir(hermesTranscriptRoot(root), path) {
			ordered := make([]string, 0, len(roots))
			ordered = append(ordered, root)
			ordered = append(ordered, roots[:i]...)
			return append(ordered, roots[i+1:]...), true
		}
	}
	return roots, false
}

func (s hermesSourceSet) transcriptSourceByRawID(
	roots []string, sessionID string,
) (parser.SourceRef, bool) {
	for _, root := range roots {
		if source, ok := s.transcriptSourceForRoot(root, sessionID); ok {
			return source, true
		}
	}
	return parser.SourceRef{}, false
}

func (s hermesSourceSet) sourceForPath(root, path string) (parser.SourceRef, bool) {
	return s.sourceForChangedPath(root, path, false)
}

func (s hermesSourceSet) sourceForChangedPath(
	root,
	path string,
	allowMissing bool,
) (parser.SourceRef, bool) {
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	if stateDB, sessionID, ok := parser.ParseVirtualSourcePathForBase(path, "state.db"); ok {
		if expected, _, valid := hermesArchivePathsForEvent(root, stateDB); valid &&
			parser.SamePath(expected, stateDB) && isValidHermesSessionID(sessionID) {
			return s.stateMemberSourceRef(root, stateDB, sessionID), true
		}
		return parser.SourceRef{}, false
	}
	if stateDB, sessionsDir, ok := parser.HermesStatePaths(root); ok {
		if hermesStatePathAffectsArchive(path, stateDB) ||
			hermesPathInTranscriptDir(sessionsDir, path) {
			return s.archiveSourceRef(root, stateDB)
		}
		return parser.SourceRef{}, false
	}
	if allowMissing {
		if stateDB, sessionsDir, ok := hermesArchivePathsForEvent(root, path); ok &&
			(hermesStatePathAffectsArchive(path, stateDB) ||
				hermesPathInTranscriptDir(sessionsDir, path)) {
			return s.archiveSourceRef(root, stateDB)
		}
		transcriptRoot := hermesTranscriptRoot(root)
		if hermesPathInTranscriptDir(transcriptRoot, path) {
			return s.transcriptSourceRef(root, path)
		}
	}
	return s.sourceRef(root, path)
}

func hermesStatePathAffectsArchive(path, stateDB string) bool {
	return sameHermesEventPath(path, stateDB) ||
		sameHermesEventPath(path, stateDB+"-wal")
}

func (s hermesSourceSet) sourceRef(root, path string) (parser.SourceRef, bool) {
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	if stateDB, _, ok := parser.HermesStatePaths(root); ok && parser.SamePath(path, stateDB) {
		return s.archiveSourceRef(root, stateDB)
	}
	transcriptRoot := hermesTranscriptRoot(root)
	if !hermesPathInTranscriptDir(transcriptRoot, path) || !parser.IsRegularFile(path) {
		return parser.SourceRef{}, false
	}
	return s.transcriptSourceRef(root, path)
}

func (s hermesSourceSet) archiveSourceRef(
	root, stateDB string,
) (parser.SourceRef, bool) {
	root = filepath.Clean(root)
	stateDB = filepath.Clean(stateDB)
	return parser.SourceRef{
		Provider:       s.agent,
		ConfiguredRoot: root,
		Key:            stateDB,
		DisplayPath:    stateDB,
		FingerprintKey: stateDB,
		Opaque: hermesSource{
			Root: root,
			Path: stateDB,
		},
	}, true
}

func (s hermesSourceSet) stateMemberSourceRef(
	root, stateDB, sessionID string,
) parser.SourceRef {
	path := parser.VirtualSourcePath(stateDB, sessionID)
	return parser.SourceRef{
		Provider:       s.agent,
		ConfiguredRoot: filepath.Clean(root),
		Key:            path,
		DisplayPath:    path,
		FingerprintKey: path,
		Opaque: hermesSource{
			Root: filepath.Clean(root), Path: path,
			StateDB: filepath.Clean(stateDB), SessionID: sessionID,
		},
	}
}

func (s hermesSourceSet) transcriptSourceRef(
	root, path string,
) (parser.SourceRef, bool) {
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	return parser.SourceRef{
		Provider:       s.agent,
		ConfiguredRoot: root,
		Key:            path,
		DisplayPath:    path,
		FingerprintKey: path,
		Opaque: hermesSource{
			Root: root,
			Path: path,
		},
	}, true
}

func hermesWatchRoots(agent parser.AgentType, root string) []parser.WatchRoot {
	root = filepath.Clean(root)
	if stateDB, sessionsDir, ok := parser.HermesArchiveRootPaths(root); ok {
		watchRoots := []parser.WatchRoot{{
			Path:         filepath.Dir(stateDB),
			Recursive:    false,
			IncludeGlobs: []string{"state.db", "state.db-wal"},
			DebounceKey:  string(agent) + ":archive:" + root,
		}}
		watchRoots = append(watchRoots, parser.WatchRoot{
			Path:         sessionsDir,
			Recursive:    true,
			Optional:     true,
			IncludeGlobs: []string{"*.jsonl", "session_*.json"},
			DebounceKey:  string(agent) + ":sessions:" + root,
		})
		return watchRoots
	}
	return []parser.WatchRoot{{
		Path:         root,
		Recursive:    true,
		IncludeGlobs: []string{"state.db", "state.db-wal", "*.jsonl", "session_*.json"},
		DebounceKey:  string(agent) + ":sessions:" + root,
	}}
}

func hermesWatchRootMatches(root, watchRoot string) bool {
	root = filepath.Clean(root)
	watchRoot = filepath.Clean(watchRoot)
	if sameHermesEventPath(root, watchRoot) {
		return true
	}
	if stateDB, sessionsDir, ok := parser.HermesArchiveRootPaths(root); ok {
		return sameHermesEventPath(watchRoot, filepath.Dir(stateDB)) ||
			sameHermesEventPath(watchRoot, sessionsDir)
	}
	switch filepath.Base(root) {
	case "state.db":
		return sameHermesEventPath(watchRoot, filepath.Dir(root)) ||
			sameHermesEventPath(watchRoot, filepath.Join(filepath.Dir(root), "sessions"))
	case "sessions":
		return sameHermesEventPath(watchRoot, filepath.Dir(root))
	default:
		return sameHermesEventPath(watchRoot, filepath.Join(root, "sessions"))
	}
}

// A configured directory symlink, such as sessions pointing into another
// home, changes which parent owns state.db, so watch its target. Other roots
// keep their configured spelling, which local changed-path routing matches by
// prefix; symlinked ancestors do not move the home.
func hermesWatchRootPath(root string) string {
	if info, err := os.Lstat(root); err != nil || info.Mode()&os.ModeSymlink == 0 {
		return root
	}
	if info, err := os.Stat(root); err != nil || !info.IsDir() {
		return root
	}
	return hermesRawEventPath(root)
}

func sameHermesEventPath(first, second string) bool {
	if parser.SamePath(first, second) {
		return true
	}
	return parser.SamePath(hermesRawEventPath(first), hermesRawEventPath(second))
}

func hermesArchivePathsForEvent(root, path string) (stateDB, sessionsDir string, ok bool) {
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	switch {
	case filepath.Base(root) == "state.db":
		stateDB = root
		sessionsDir = filepath.Join(filepath.Dir(root), "sessions")
	case filepath.Base(root) == "sessions":
		stateDB = filepath.Join(filepath.Dir(root), "state.db")
		sessionsDir = root
	case parser.SamePath(path, filepath.Join(root, "state.db")) ||
		parser.IsRegularFile(filepath.Join(root, "state.db")):
		stateDB = filepath.Join(root, "state.db")
		sessionsDir = filepath.Join(root, "sessions")
	default:
		return "", "", false
	}
	return stateDB, sessionsDir, true
}

func hermesTranscriptRoot(root string) string {
	root = filepath.Clean(root)
	if _, sessionsDir, ok := parser.HermesStatePaths(root); ok {
		return sessionsDir
	}
	childSessions := filepath.Join(root, "sessions")
	if info, err := os.Stat(childSessions); err == nil && info.IsDir() {
		return childSessions
	}
	return root
}

func hermesPathInTranscriptDir(dir, path string) bool {
	dir = filepath.Clean(dir)
	path = filepath.Clean(path)
	if !parser.SamePath(filepath.Dir(path), dir) {
		return false
	}
	name := filepath.Base(path)
	if strings.HasSuffix(name, ".jsonl") {
		return true
	}
	return strings.HasSuffix(name, ".json") && strings.HasPrefix(name, "session_")
}

func hermesArchiveFingerprint(source parser.SourceRef, stateDB string) (parser.SourceFingerprint, error) {
	stateInfo, err := os.Stat(stateDB)
	if err != nil {
		return parser.SourceFingerprint{}, fmt.Errorf("stat %s: %w", stateDB, err)
	}
	if stateInfo.IsDir() {
		return parser.SourceFingerprint{}, fmt.Errorf("stat %s: source is a directory", stateDB)
	}
	fingerprint := parser.SourceFingerprint{
		Key: parser.FirstNonEmptyJSONLString(
			source.FingerprintKey,
			source.Key,
			stateDB,
		),
		Size:    stateInfo.Size(),
		MTimeNS: stateInfo.ModTime().UnixNano(),
	}
	root := filepath.Dir(stateDB)
	h := sha256.New()
	if err := addHermesFingerprintPart(h, root, "state", stateDB, stateInfo); err != nil {
		return parser.SourceFingerprint{}, err
	}
	walPath := stateDB + "-wal"
	if walInfo, err := os.Stat(walPath); err == nil {
		if walInfo.IsDir() {
			return parser.SourceFingerprint{}, fmt.Errorf("stat %s: source is a directory", walPath)
		}
		// A WAL with no frames is created as a side effect of merely opening
		// the database read-only (the parse itself creates one). Folding its
		// mtime into the fingerprint would make the identity computed before a
		// parse never match the one computed after it, so every subsequent
		// sync re-parses an unchanged archive. Any real commit adds frames.
		if parser.SQLiteWALInfoHasFrames(walInfo) {
			fingerprint.Size += walInfo.Size()
			if mtime := walInfo.ModTime().UnixNano(); mtime > fingerprint.MTimeNS {
				fingerprint.MTimeNS = mtime
			}
			if err := addHermesFingerprintPart(h, root, "wal", walPath, walInfo); err != nil {
				return parser.SourceFingerprint{}, err
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return parser.SourceFingerprint{}, fmt.Errorf("stat %s: %w", walPath, err)
	}
	_, sessionsDir, _ := parser.HermesStatePaths(stateDB)
	for _, file := range discoverHermesTranscriptFiles(sessionsDir) {
		info, err := os.Stat(file.Path)
		if err != nil {
			return parser.SourceFingerprint{}, fmt.Errorf("stat %s: %w", file.Path, err)
		}
		fingerprint.Size += info.Size()
		if mtime := info.ModTime().UnixNano(); mtime > fingerprint.MTimeNS {
			fingerprint.MTimeNS = mtime
		}
		if err := addHermesFingerprintPart(h, root, "transcript", file.Path, info); err != nil {
			return parser.SourceFingerprint{}, err
		}
	}
	fingerprint.Hash = hex.EncodeToString(h.Sum(nil))
	return fingerprint, nil
}

func hermesStateMemberFingerprint(
	ctx context.Context, source parser.SourceRef, src hermesSource,
) (parser.SourceFingerprint, error) {
	if !parser.IsRegularFile(src.StateDB) {
		return parser.SourceFingerprint{Key: source.FingerprintKey}, nil
	}
	if parser.ReconciliationCacheAvailable(ctx) && !src.FingerprintSingleMember {
		if h, candidatePaths, token, ok := cachedHermesMemberCore(ctx, src); ok {
			return hermesStateMemberFingerprintFinish(source, src, h, candidatePaths, token)
		}
		// One bulk pass over state.db seeds every member's core, so the rest
		// of the reconciliation fingerprints without reopening the database.
		// Seeding failures fall through to the instrumented per-member open,
		// which surfaces the underlying error with its usual handling.
		if seedHermesMemberCores(ctx, src.StateDB) == nil {
			if h, candidatePaths, token, ok := cachedHermesMemberCore(ctx, src); ok {
				return hermesStateMemberFingerprintFinish(source, src, h, candidatePaths, token)
			}
		}
	}
	parser.ObserveSharedContainerScan(ctx)
	conn, err := parser.OpenSQLite(src.StateDB, parser.SqliteReadOptions{})
	if err != nil {
		return parser.SourceFingerprint{}, hermesStateLookupError{err: fmt.Errorf("open hermes state db: %w", err)}
	}
	defer conn.Close()
	token, usage, err := hermesMemberToken(ctx, conn, src.SessionID)
	if err != nil {
		return parser.SourceFingerprint{}, err
	}
	ss, messages, candidatePaths, err := readHermesStateSessionFingerprintInputs(
		ctx,
		conn, src.StateDB, src.SessionID, usage,
	)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return parser.SourceFingerprint{Key: source.FingerprintKey}, nil
		}
		return parser.SourceFingerprint{}, err
	}
	if err := resolveHermesStateCronJobConn(ctx, conn, &ss); err != nil {
		return parser.SourceFingerprint{}, err
	}
	h := sha256.New()
	if err := addHermesStateSessionFingerprint(h, ss, messages); err != nil {
		return parser.SourceFingerprint{}, err
	}
	return hermesStateMemberFingerprintFinish(source, src, h, candidatePaths, token)
}

func hermesStateMemberFingerprintFinish(
	source parser.SourceRef, src hermesSource, h hash.Hash, candidatePaths []string, token string,
) (parser.SourceFingerprint, error) {
	info, err := os.Stat(src.StateDB)
	if err != nil {
		return parser.SourceFingerprint{}, err
	}
	fingerprint := parser.SourceFingerprint{
		Key:  parser.FirstNonEmptyJSONLString(source.FingerprintKey, source.Key, src.Path),
		Size: info.Size(), MTimeNS: info.ModTime().UnixNano(),
	}
	walInfo, err := os.Stat(src.StateDB + "-wal")
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return parser.SourceFingerprint{}, err
	}
	if err == nil && parser.SQLiteWALInfoHasFrames(walInfo) {
		fingerprint.MTimeNS = max(fingerprint.MTimeNS, walInfo.ModTime().UnixNano())
	}
	root := filepath.Dir(src.StateDB)
	for _, path := range candidatePaths {
		candidateInfo, statErr := os.Stat(path)
		if statErr != nil {
			// The candidate existed when discovered but is gone or
			// unreadable now (a transient race, a permission change, or
			// corruption). session_<id>.json in particular is an
			// optional legacy snapshot; a session with a fine state.db
			// row and/or a fine .jsonl transcript must still sync, not
			// fail its whole fingerprint over one bad candidate. Fold a
			// marker into the hash instead of skipping silently, so the
			// candidate later becoming readable (or disappearing for
			// good) still invalidates this fingerprint.
			log.Printf("hermes: candidate transcript %s unreadable: %v", path, statErr)
			name, err := hermesFingerprintName(root, path)
			if err != nil {
				return parser.SourceFingerprint{}, err
			}
			if _, err := fmt.Fprintf(h, "candidate-transcript\x00%s\x00unreadable\x00", name); err != nil {
				return parser.SourceFingerprint{}, err
			}
			continue
		}
		fingerprint.Size += candidateInfo.Size()
		fingerprint.MTimeNS = max(
			fingerprint.MTimeNS, candidateInfo.ModTime().UnixNano(),
		)
		if err := addHermesFingerprintPart(
			h, root, "candidate-transcript", path, candidateInfo,
		); err != nil {
			// Stat succeeded but the read failed (e.g. permission denied
			// between stat and open). Same tolerance as above: mark it
			// unreadable rather than failing every other source this
			// session might have.
			log.Printf("hermes: candidate transcript %s unreadable: %v", path, err)
			if _, ferr := io.WriteString(h, "unreadable\x00"); ferr != nil {
				return parser.SourceFingerprint{}, ferr
			}
			continue
		}
	}
	fingerprint.Hash = "hst1:" + token + ":" + hex.EncodeToString(h.Sum(nil))
	return fingerprint, nil
}

// hermesMemberFingerprintCore is the cached per-member fingerprint seed: the
// sha256 digest state over the member's session row and messages, plus the
// selected source path. seedHermesMemberCores computes it once per pass on a
// shared state.db connection; the fingerprint path resumes the digest instead
// of reopening the database, producing byte-identical hashes either way.
type hermesMemberFingerprintCore struct {
	Token          string   `json:"token"`
	HashState      []byte   `json:"hash_state"`
	CandidatePaths []string `json:"candidate_paths"`
}

func hermesMemberCoreCacheKey(fingerprintKey string) string {
	return "hermes:member-core:" + fingerprintKey
}

// seedHermesMemberCores reads every state.db member once and caches each
// member's fingerprint core for the rest of the pass. The per-reconciliation
// once keeps the bulk read to one per state.db per pass even when parallel
// fingerprint workers miss concurrently or a member read error leaves
// individual entries unseeded.
func seedHermesMemberCores(ctx context.Context, stateDB string) error {
	return parser.ReconciliationCacheOnce(
		ctx, "hermes:member-cores-seeded:"+stateDB,
		func() error { return seedHermesMemberCoresLocked(ctx, stateDB) },
	)
}

func seedHermesMemberCoresLocked(ctx context.Context, stateDB string) error {
	idsConn, err := parser.OpenSQLite(stateDB, parser.SqliteReadOptions{})
	if err != nil {
		return fmt.Errorf("open hermes state db: %w", err)
	}
	defer idsConn.Close()
	memberConn, err := parser.OpenSQLite(stateDB, parser.SqliteReadOptions{})
	if err != nil {
		return fmt.Errorf("open hermes member state db: %w", err)
	}
	defer memberConn.Close()
	parser.ObserveSharedContainerScan(ctx)
	return listHermesMemberTokens(ctx, idsConn, "", func(id, token string, _ bool, usage []hermesModelUsage) error {
		retainedIDBytes := int64(len(id))
		parser.ObserveStreamingRetainedBytes(ctx, retainedIDBytes)
		defer parser.ObserveStreamingRetainedBytes(ctx, -retainedIDBytes)
		return cacheHermesMemberCore(ctx, memberConn, stateDB, id, parser.VirtualSourcePath(stateDB, id), token, usage)
	})
}

// cacheHermesMemberCore seeds one member's fingerprint core into the
// per-pass reconciliation cache. Member read and digest-marshal problems are
// left for the fingerprint path to surface through its established error
// handling; only cache-write failures propagate.
func cacheHermesMemberCore(
	ctx context.Context, conn *sql.DB, stateDB, id, fingerprintKey, token string, usage []hermesModelUsage,
) error {
	ss, messages, candidatePaths, err := readHermesStateSessionFingerprintInputs(
		ctx,
		conn, stateDB, id, usage,
	)
	if err != nil {
		return nil //nolint:nilerr // Failure to build the optional checkpoint forces full parsing next time.
	}
	if err := resolveHermesStateCronJobConn(ctx, conn, &ss); err != nil {
		return nil //nolint:nilerr // Failure to build the optional checkpoint forces full parsing next time.
	}
	h := sha256.New()
	if err := addHermesStateSessionFingerprint(h, ss, messages); err != nil {
		return nil //nolint:nilerr // Failure to build the optional checkpoint forces full parsing next time.
	}
	marshaler, ok := h.(encoding.BinaryMarshaler)
	if !ok {
		return nil
	}
	state, err := marshaler.MarshalBinary()
	if err != nil {
		return nil //nolint:nilerr // Failure to build the optional checkpoint forces full parsing next time.
	}
	payload, err := json.Marshal(hermesMemberFingerprintCore{
		HashState: state, CandidatePaths: candidatePaths, Token: token,
	}, jsontext.AllowInvalidUTF8(true))
	if err != nil {
		return nil //nolint:nilerr // Failure to build the optional checkpoint forces full parsing next time.
	}
	return parser.ReconciliationCachePut(
		ctx, hermesMemberCoreCacheKey(fingerprintKey), string(payload),
	)
}

// cachedHermesMemberCore resumes a member's seeded digest from the per-pass
// reconciliation cache. Any miss, decode failure, or unresumable digest falls
// back to the instrumented per-member open path.
func cachedHermesMemberCore(
	ctx context.Context, src hermesSource,
) (hash.Hash, []string, string, bool) {
	value, found, err := parser.ReconciliationCacheGet(
		ctx, hermesMemberCoreCacheKey(src.Path),
	)
	if err != nil || !found {
		return nil, nil, "", false
	}
	var core hermesMemberFingerprintCore
	if err := json.Unmarshal([]byte(value), &core, jsontext.AllowInvalidUTF8(true)); err != nil {
		return nil, nil, "", false
	}
	h := sha256.New()
	unmarshaler, ok := h.(encoding.BinaryUnmarshaler)
	if !ok || unmarshaler.UnmarshalBinary(core.HashState) != nil {
		return nil, nil, "", false
	}
	return h, core.CandidatePaths, core.Token, true
}

func addHermesStateSessionFingerprint(
	h hash.Hash, ss hermesStateSession, messages []hermesStateMessage,
) error {
	if ss.source == "cron" {
		if _, err := fmt.Fprintf(h, "cron-job\x00%q\x00", ss.cronJob); err != nil {
			return err
		}
	}
	if _, err := fmt.Fprintf(
		h,
		"state-member\x00%q\x00%q\x00%q\x00%q\x00%d\x00%d\x00%d\x00%d\x00%d\x00%d\x00%d\x00%d\x00%d\x00%t\x00%g\x00%t\x00%g\x00%q\x00%q\x00%q\x00%d\x00",
		ss.id,
		ss.source,
		ss.model,
		ss.parentSessionID,
		ss.startedAt.UnixNano(),
		ss.endedAt.UnixNano(),
		ss.messageCount,
		ss.inputTokens,
		ss.outputTokens,
		ss.cacheReadTokens,
		ss.cacheWriteTokens,
		ss.reasoningTokens,
		ss.apiCallCount,
		ss.estimatedCost.Valid,
		ss.estimatedCost.Float64,
		ss.actualCost.Valid,
		ss.actualCost.Float64,
		ss.costStatus,
		ss.costSource,
		ss.title,
		len(messages),
	); err != nil {
		return err
	}
	if err := json.MarshalWrite(h, ss.modelUsage); err != nil {
		return err
	}
	for _, hm := range messages {
		if _, err := fmt.Fprintf(
			h, "display-meta\x00%t\x00%d\x00%q\x00%q\x00%t\x00%q\x00%q\x00",
			hm.displayOrder.Valid, hm.displayOrder.Int64, hm.displayMetadata,
			hm.displayKind, hm.compressedSummary, hm.messageUID, hm.absorbedMessageUIDs,
		); err != nil {
			return err
		}
	}
	return encodeHermesStateSessionJSONL(h, ss, messages)
}

// hermesArchiveEffectiveFileInfo returns the aggregate size and mtime of a
// Hermes archive: the state.db, its WAL, and every transcript file in its
// sessions directory. WAL-only commits and transcript-only changes both shift
// the stored archive freshness even though state.db itself is unchanged. The
// transcript set matches the legacy
// hermesArchiveTranscriptFiles: every .jsonl and session_*.json file directly
// under the sessions directory, without the .jsonl/.json dedup used elsewhere.
func hermesArchiveEffectiveFileInfo(stateDB string) (int64, int64) {
	info, err := os.Stat(stateDB)
	if err != nil {
		return 0, 0
	}
	size := info.Size()
	mtime := info.ModTime().UnixNano()
	// A WAL with no frames is a read-side artifact of opening the database and
	// carries no committed frames; hermesArchiveFingerprint ignores it for the
	// same reason, and the two aggregations must agree.
	if walInfo, err := os.Stat(stateDB + "-wal"); err == nil &&
		parser.SQLiteWALInfoHasFrames(walInfo) {
		size += walInfo.Size()
		if walMtime := walInfo.ModTime().UnixNano(); walMtime > mtime {
			mtime = walMtime
		}
	}
	_, sessionsDir, ok := parser.HermesStatePaths(stateDB)
	if !ok {
		return size, mtime
	}
	for _, path := range hermesArchiveTranscriptFiles(sessionsDir) {
		fileInfo, err := os.Stat(path)
		if err != nil || fileInfo == nil || fileInfo.IsDir() {
			continue
		}
		size += fileInfo.Size()
		if fileMtime := fileInfo.ModTime().UnixNano(); fileMtime > mtime {
			mtime = fileMtime
		}
	}
	return size, mtime
}

// hermesArchiveTranscriptFiles lists every .jsonl and session_*.json file
// directly under sessionsDir, sorted by path. It mirrors the legacy engine
// helper of the same name so the provider's effective-info aggregation matches
// historical behavior exactly.
func hermesArchiveTranscriptFiles(sessionsDir string) []string {
	if sessionsDir == "" {
		return nil
	}
	entries, err := os.ReadDir(sessionsDir)
	if err != nil {
		return nil
	}
	paths := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if strings.HasSuffix(name, ".jsonl") ||
			strings.HasPrefix(name, "session_") && strings.HasSuffix(name, ".json") {
			paths = append(paths, filepath.Join(sessionsDir, name))
		}
	}
	sort.Strings(paths)
	return paths
}

// hermesFingerprintName names a file by its slash-separated path under the
// Hermes root, the folder holding state.db and sessions/. Fingerprints hash
// this name instead of the absolute path so the same files extracted under a
// different local folder, as legacy HTTP remote imports do on every import,
// keep the same fingerprint.
func hermesFingerprintName(root, path string) (string, error) {
	name, err := filepath.Rel(root, path)
	if err != nil {
		return "", fmt.Errorf("name %s under hermes root %s: %w", path, root, err)
	}
	return filepath.ToSlash(name), nil
}

// addHermesFingerprintPart hashes one file's name under root, size, mtime,
// and contents. The file is read from its absolute path.
func addHermesFingerprintPart(
	h hash.Hash,
	root string,
	label string,
	path string,
	info os.FileInfo,
) error {
	name, err := hermesFingerprintName(root, path)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(
		h,
		"%s\x00%s\x00%d\x00%d\x00",
		label,
		name,
		info.Size(),
		info.ModTime().UnixNano(),
	); err != nil {
		return err
	}
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open %s: %w", path, err)
	}
	defer f.Close()
	if _, err := io.Copy(h, f); err != nil {
		return fmt.Errorf("hash %s: %w", path, err)
	}
	return nil
}

func hermesProviderCapabilities() parser.Capabilities {
	return parser.Capabilities{
		Source: parser.SourceCapabilities{
			DiscoverSources:              parser.CapabilitySupported,
			StreamingDiscovery:           parser.CapabilitySupported,
			WatchSources:                 parser.CapabilitySupported,
			ClassifyChangedPath:          parser.CapabilitySupported,
			FindSource:                   parser.CapabilitySupported,
			CompositeFingerprint:         parser.CapabilitySupported,
			MultiSessionSource:           parser.CapabilitySupported,
			AppOwnedStore:                parser.CapabilitySupported,
			StoredMemberFreshnessListing: parser.CapabilitySupported,
			PerSessionErrors:             parser.CapabilityNotApplicable,
			ExcludedSessions:             parser.CapabilityNotApplicable,
			ForceReplaceOnParse:          parser.CapabilitySupported,
		},
		Content: parser.ContentCapabilities{
			FirstMessage:         parser.CapabilitySupported,
			SessionName:          parser.CapabilitySupported,
			Relationships:        parser.CapabilitySupported,
			Thinking:             parser.CapabilitySupported,
			ToolCalls:            parser.CapabilitySupported,
			ToolResults:          parser.CapabilitySupported,
			AggregateUsageEvents: parser.CapabilitySupported,
			Model:                parser.CapabilitySupported,
		},
		Sync: parser.ProviderSyncSemantics{
			FingerprintHashRequiredForFreshness: true,
			BatchFingerprintCache:               true,
			PartialDiscovery:                    true,
			MemberFreshnessOverridesFileForce:   true,
		},
	}
}
