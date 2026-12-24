package openclaw

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/sourceset"
)

var (
	_ parser.Provider = (*openClawProvider)(nil)
	_ parser.Provider = (*qClawProvider)(nil)
)

type clawProviderSpec struct {
	agent       parser.AgentType
	sessionFile func(string) bool
	sessionID   func(string) string
}

type openClawProviderFactory struct {
	def parser.AgentDef
}

func NewProviderFactory(def parser.AgentDef) parser.ProviderFactory {
	return openClawProviderFactory{def: parser.CloneAgentDef(def)}
}

func (f openClawProviderFactory) Definition() parser.AgentDef {
	return parser.CloneAgentDef(f.def)
}

func (f openClawProviderFactory) Capabilities() parser.Capabilities {
	return openClawProviderCapabilities()
}

func (f openClawProviderFactory) NewProvider(cfg parser.ProviderConfig) parser.Provider {
	cfg = cfg.Clone()
	return &openClawProvider{
		Def:     parser.CloneAgentDef(f.def),
		Caps:    openClawProviderCapabilities(),
		Config:  cfg,
		sources: newOpenClawSourceSet(cfg.Roots),
	}
}

type openClawProvider struct {
	parser.ProviderBase
	sources openClawSourceSet
}

func (p *openClawProvider) Discover(ctx context.Context) ([]parser.SourceRef, error) {
	return p.sources.Discover(ctx)
}

func (p *openClawProvider) DiscoverEach(ctx context.Context, yield func(parser.SourceRef) error) error {
	return p.sources.DiscoverEach(ctx, yield)
}

func (p *openClawProvider) WatchPlan(ctx context.Context) (parser.WatchPlan, error) {
	return p.sources.WatchPlan(ctx)
}

func (p *openClawProvider) SourcesForChangedPath(
	ctx context.Context,
	req parser.ChangedPathRequest,
) ([]parser.SourceRef, error) {
	return p.sources.SourcesForChangedPath(ctx, req)
}

func (p *openClawProvider) StoredSourceHintScopes(
	req parser.ChangedPathRequest,
) []parser.StoredSourceHintScope {
	return p.sources.StoredSourceHintScopes(req)
}

func (p *openClawProvider) FindSource(
	ctx context.Context,
	req parser.FindSourceRequest,
) (parser.SourceRef, bool, error) {
	req = parser.ProviderFindRequestWithRawSessionID(p.Def, req)
	return p.sources.FindSource(ctx, req)
}

func (p *openClawProvider) Fingerprint(
	ctx context.Context,
	source parser.SourceRef,
) (parser.SourceFingerprint, error) {
	return p.sources.Fingerprint(ctx, source)
}

func (p *openClawProvider) ReconciliationSourceRank(
	source parser.SourceRef,
) parser.ReconciliationSourceRank {
	return p.sources.ReconciliationSourceRank(source)
}

func (p *openClawProvider) SourceForReconciliation(
	ctx context.Context, path, project string,
) (parser.SourceRef, bool, error) {
	return p.sources.SourceForReconciliation(ctx, path, project)
}

func (p *openClawProvider) PersistentArchiveSource(
	path, fullSessionID string,
) (string, bool) {
	return p.sources.PersistentArchiveSource(path, fullSessionID)
}

func (p *openClawProvider) ReconciliationMemberIdentity(
	fullSessionID string,
) string {
	return p.sources.ReconciliationMemberIdentity(fullSessionID)
}

func (p *openClawProvider) ResolveReconciliationScopes(
	ctx context.Context, req parser.ReconciliationScopeRequest,
) (parser.ReconciliationScopePlan, error) {
	if err := parser.ValidateReconciliationScopeRoots(
		p.Def.Type, p.Config.Roots, req.Roots,
	); err != nil {
		return parser.ReconciliationScopePlan{}, err
	}
	return parser.ContainerAwareReconciliationScopePlan(
		p.Config.Roots, req.Roots, p.sources.ReconciliationContainer,
	), nil
}

func (p *openClawProvider) Parse(
	ctx context.Context,
	req parser.ParseRequest,
) (parser.ParseOutcome, error) {
	if err := ctx.Err(); err != nil {
		return parser.ParseOutcome{}, err
	}
	machine := parser.FirstNonEmptyJSONLString(req.Machine, p.Config.Machine)
	req.Machine = machine
	return p.sources.Parse(ctx, req)
}

type openClawSourceSet struct {
	legacy clawSourceSet
	sqlite sourceset.MultiSessionContainerSourceSet
}

func newOpenClawSourceSet(roots []string) openClawSourceSet {
	return openClawSourceSet{
		legacy: newClawSourceSet(roots, openClawProviderSpec()),
		sqlite: newOpenClawSQLiteSourceSet(roots),
	}
}

func (s openClawSourceSet) Discover(ctx context.Context) ([]parser.SourceRef, error) {
	winners := make(map[string]parser.SourceRef)
	err := s.DiscoverEach(ctx, func(source parser.SourceRef) error {
		previous, exists := winners[source.Key]
		if !exists || openClawLegacySourcePreferred(source, previous) {
			winners[source.Key] = source
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sources := make([]parser.SourceRef, 0, len(winners))
	for _, source := range winners {
		sources = append(sources, source)
	}
	parser.SortJSONLSources(sources)
	return sources, nil
}

func (s openClawSourceSet) DiscoverEach(
	ctx context.Context, yield func(parser.SourceRef) error,
) error {
	sqliteIDs := make(map[string]struct{})
	var incomplete error
	for _, root := range s.sqlite.Roots {
		if err := ctx.Err(); err != nil {
			return err
		}
		var yieldErr error
		err := s.sqlite.Cfg.DiscoverEach(ctx, root, func(
			match sourceset.MultiSessionMatch,
		) error {
			source := s.sqlite.SourceRef(root, match)
			if logicalID, ok := openClawLogicalSourceID(source); ok {
				if _, exists := sqliteIDs[logicalID]; exists {
					return nil
				}
				sqliteIDs[logicalID] = struct{}{}
			}
			yieldErr = yield(source)
			return yieldErr
		})
		if yieldErr != nil {
			return yieldErr
		}
		if err == nil {
			continue
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if errors.Is(err, context.Canceled) || errors.Is(
			err, context.DeadlineExceeded,
		) {
			return err
		}
		if _, ok := errors.AsType[parser.DiscoveryIncompleteError](err); ok {
			incomplete = errors.Join(incomplete, err)
			continue
		}
		return err
	}

	// Reconciliation already ranks candidates in its disk-backed spool.
	// Yield legacy entries directly; Discover selects winners for collecting callers.
	var yieldErr error
	legacyErr := s.legacy.DiscoverEach(ctx, func(source parser.SourceRef) error {
		logicalID, ok := openClawLogicalSourceID(source)
		if !ok {
			return nil
		}
		if _, shadowed := sqliteIDs[logicalID]; shadowed {
			return nil
		}
		yieldErr = yield(source)
		return yieldErr
	})
	if yieldErr != nil {
		return yieldErr
	}
	if legacyErr != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if errors.Is(legacyErr, context.Canceled) || errors.Is(
			legacyErr, context.DeadlineExceeded,
		) {
			return legacyErr
		}
		if _, ok := errors.AsType[parser.DiscoveryIncompleteError](legacyErr); ok {
			incomplete = errors.Join(incomplete, legacyErr)
		} else {
			return legacyErr
		}
	}
	return incomplete
}

func openClawLogicalSourceID(source parser.SourceRef) (string, bool) {
	switch src := source.Opaque.(type) {
	case clawSource:
		return source.Key, source.Key != ""
	case *clawSource:
		return source.Key, src != nil && source.Key != ""
	case sourceset.MultiSessionSource:
		return src.MemberID, src.MemberID != ""
	case *sourceset.MultiSessionSource:
		return src.MemberID, src != nil && src.MemberID != ""
	default:
		return "", false
	}
}

func openClawLegacySourcePreferred(a, b parser.SourceRef) bool {
	aRank := clawSourceRank(a)
	bRank := clawSourceRank(b)
	if aRank.Class != bRank.Class {
		return aRank.Class > bRank.Class
	}
	if aRank.Recency != bRank.Recency {
		return aRank.Recency > bRank.Recency
	}
	return a.DisplayPath < b.DisplayPath
}

func clawSourceRank(source parser.SourceRef) parser.ReconciliationSourceRank {
	path := source.DisplayPath
	if src, ok := source.Opaque.(clawSource); ok {
		path = src.Path
	}
	return clawReconciliationSourceRank(filepath.Base(path), source.DiscoveryMTimeNS)
}

func (s openClawSourceSet) WatchPlan(
	ctx context.Context,
) (parser.WatchPlan, error) {
	legacy, err := s.legacy.WatchPlan(ctx)
	if err != nil {
		return parser.WatchPlan{}, err
	}
	sqlite, err := s.sqlite.WatchPlan(ctx)
	if err != nil {
		return parser.WatchPlan{}, err
	}
	merged := make(map[string]parser.WatchRoot, len(legacy.Roots)+len(sqlite.Roots))
	for _, root := range append(legacy.Roots, sqlite.Roots...) {
		key := filepath.Clean(root.Path) + "\x00" + strconv.FormatBool(root.Recursive)
		previous, exists := merged[key]
		if !exists {
			merged[key] = root
			continue
		}
		previous.IncludeGlobs = appendUniqueStrings(
			previous.IncludeGlobs, root.IncludeGlobs,
		)
		previous.ExcludeGlobs = appendUniqueStrings(
			previous.ExcludeGlobs, root.ExcludeGlobs,
		)
		merged[key] = previous
	}
	paths := make([]string, 0, len(merged))
	for key := range merged {
		paths = append(paths, key)
	}
	sort.Strings(paths)
	plan := parser.WatchPlan{Roots: make([]parser.WatchRoot, 0, len(paths))}
	for _, key := range paths {
		plan.Roots = append(plan.Roots, merged[key])
	}
	return plan, nil
}

func appendUniqueStrings(base, extra []string) []string {
	seen := make(map[string]struct{}, len(base)+len(extra))
	for _, value := range base {
		seen[value] = struct{}{}
	}
	for _, value := range extra {
		if _, exists := seen[value]; exists {
			continue
		}
		seen[value] = struct{}{}
		base = append(base, value)
	}
	return base
}

func (s openClawSourceSet) SourcesForChangedPath(
	ctx context.Context, req parser.ChangedPathRequest,
) ([]parser.SourceRef, error) {
	for _, root := range s.sqlite.Roots {
		if req.WatchRoot != "" && !parser.SamePath(req.WatchRoot, root) {
			continue
		}
		if _, ok := s.sqlite.Cfg.ClassifyPath(root, req.Path, true); ok {
			sources, err := s.sqlite.SourcesForChangedPath(ctx, req)
			if err != nil {
				return nil, err
			}
			return s.canonicalizeSQLiteChangedSources(ctx, sources)
		}
	}
	legacy, err := s.legacy.SourcesForChangedPath(ctx, req)
	if err != nil {
		return nil, err
	}
	return s.filterLegacySQLiteDuplicates(ctx, legacy)
}

func (s openClawSourceSet) canonicalizeSQLiteChangedSources(
	ctx context.Context, sources []parser.SourceRef,
) ([]parser.SourceRef, error) {
	if len(sources) == 0 {
		return sources, nil
	}
	out := make([]parser.SourceRef, 0, len(sources))
	seen := make(map[string]struct{}, len(sources))
	add := func(source parser.SourceRef) {
		if logicalID, ok := openClawLogicalSourceID(source); ok {
			if _, exists := seen[logicalID]; exists {
				return
			}
			seen[logicalID] = struct{}{}
		}
		out = append(out, source)
	}
	for _, source := range sources {
		src, ok := s.sqlite.SourceFromRef(source)
		if !ok || src.MemberID == "" {
			if !ok {
				add(source)
				continue
			}
			expanded, err := s.expandSQLiteChangedContainer(
				ctx, source, openClawSQLiteSessionIDsEach,
			)
			if err != nil {
				return nil, err
			}
			for _, expandedSource := range expanded {
				add(expandedSource)
			}
			continue
		}
		canonical, found, err := s.findSQLiteMember(ctx, src.MemberID)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, ctxErr
			}
			return nil, err
		}
		if found {
			add(canonical)
			continue
		}
		add(source)
	}
	return out, nil
}

func (s openClawSourceSet) expandSQLiteChangedContainer(
	ctx context.Context,
	container parser.SourceRef,
	enumerate openClawSQLiteSessionEnumerator,
) ([]parser.SourceRef, error) {
	src, ok := s.sqlite.SourceFromRef(container)
	if !ok || src.Container == "" {
		return []parser.SourceRef{container}, nil
	}
	agentID, ok := openClawSQLiteAgentForDB(src.Root, src.Container)
	if !ok {
		return []parser.SourceRef{container}, nil
	}
	sources := make([]parser.SourceRef, 0)
	var callbackErr error
	emitted := 0
	err := enumerate(ctx, src.Container, func(
		sessionID string, fingerprint parser.SourceFingerprint,
	) error {
		memberID := agentID + ":" + sessionID
		winner, found, err := s.findSQLiteMember(ctx, memberID)
		if err != nil {
			callbackErr = err
			return err
		}
		if !found {
			return nil
		}
		if member, ok := s.sqlite.SourceFromRef(winner); ok && member.Container == src.Container {
			member.DiscoveryFingerprint = &fingerprint
			winner.Opaque = member
			winner.DiscoveryMTimeNS = fingerprint.MTimeNS
		}
		winner.ProjectHint = agentID
		sources = append(sources, winner)
		emitted++
		return nil
	})
	if callbackErr != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return sources, ctxErr
		}
		return sources, callbackErr
	}
	if err == nil {
		return sources, nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return sources, ctxErr
	}
	if errors.Is(err, context.Canceled) || errors.Is(
		err, context.DeadlineExceeded,
	) {
		return sources, err
	}
	if emitted == 0 {
		return []parser.SourceRef{container}, nil
	}
	return sources, parser.IncompleteDiscoveryError(
		parser.AgentOpenClaw,
		"enumerate OpenClaw SQLite changed container "+src.Container,
		err,
	)
}

func (s openClawSourceSet) filterLegacySQLiteDuplicates(
	ctx context.Context, sources []parser.SourceRef,
) ([]parser.SourceRef, error) {
	if len(sources) == 0 {
		return sources, nil
	}
	filtered := make([]parser.SourceRef, 0, len(sources))
	for _, source := range sources {
		rawID, ok := openClawLogicalSourceID(source)
		if !ok {
			filtered = append(filtered, source)
			continue
		}
		_, found, err := s.findSQLiteMember(ctx, rawID)
		if err != nil {
			if ctx.Err() != nil {
				return nil, err
			}
			filtered = append(filtered, source)
			continue
		}
		if !found {
			filtered = append(filtered, source)
		}
	}
	return filtered, nil
}

func (s openClawSourceSet) StoredSourceHintScopes(
	req parser.ChangedPathRequest,
) []parser.StoredSourceHintScope {
	for _, root := range s.sqlite.Roots {
		if req.WatchRoot != "" && !parser.SamePath(req.WatchRoot, root) {
			continue
		}
		if _, ok := s.sqlite.Cfg.ClassifyPath(root, req.Path, true); ok {
			return s.sqlite.StoredSourceHintScopes(req)
		}
	}
	return nil
}

func (s openClawSourceSet) FindSource(
	ctx context.Context, req parser.FindSourceRequest,
) (parser.SourceRef, bool, error) {
	if err := ctx.Err(); err != nil {
		return parser.SourceRef{}, false, err
	}
	var preferredLegacy parser.SourceRef
	preferredLegacyFound := false
	for _, path := range []string{req.StoredFilePath, req.FingerprintKey} {
		if path == "" {
			continue
		}
		var memberID string
		for _, root := range s.sqlite.Roots {
			match, ok := s.sqlite.Cfg.ClassifyPath(root, path, true)
			if !ok || match.MemberID == "" {
				continue
			}
			if req.RawSessionID != "" && match.MemberID != req.RawSessionID {
				continue
			}
			memberID = match.MemberID
			break
		}
		if memberID != "" {
			source, found, err := s.findSQLiteMember(ctx, memberID)
			if err != nil {
				if ctxErr := ctx.Err(); ctxErr != nil {
					return parser.SourceRef{}, false, ctxErr
				}
			} else if found {
				return source, true, nil
			}
		}
		if req.PreferStoredSource {
			legacy, found := s.legacy.sourceForExactStoredPath(path)
			if found {
				rawID, valid := openClawLogicalSourceID(legacy)
				if valid && (req.RawSessionID == "" || rawID == req.RawSessionID) {
					if source, found, err := s.findSQLiteMember(ctx, rawID); err != nil {
						if ctxErr := ctx.Err(); ctxErr != nil {
							return parser.SourceRef{}, false, ctxErr
						}
					} else if found {
						return source, true, nil
					}
					preferredLegacy = legacy
					preferredLegacyFound = true
				}
			}
		}
	}
	if req.RawSessionID != "" {
		if source, found, err := s.findSQLiteMember(ctx, req.RawSessionID); err != nil {
			if ctx.Err() != nil {
				return parser.SourceRef{}, false, err
			}
		} else if found {
			return source, true, nil
		}
	}
	if preferredLegacyFound {
		return preferredLegacy, true, nil
	}
	if req.RawSessionID != "" {
		// Valid preferred hints were handled above. Other hints must not
		// override the requested session's identity during legacy lookup.
		req.StoredFilePath = ""
		req.FingerprintKey = ""
	}
	legacy, found, err := s.legacy.FindSource(ctx, req)
	if err != nil || !found {
		return legacy, found, err
	}
	rawID, ok := openClawLogicalSourceID(legacy)
	if !ok {
		return legacy, true, nil
	}
	if sqlite, found, err := s.findSQLiteMember(ctx, rawID); err != nil {
		if ctx.Err() != nil {
			return parser.SourceRef{}, false, err
		}
	} else if found {
		return sqlite, true, nil
	}
	var winner parser.SourceRef
	for _, root := range s.legacy.roots {
		if err := ctx.Err(); err != nil {
			return parser.SourceRef{}, false, err
		}
		path := s.legacy.sourcePathForRawID(root, rawID)
		source, ok := s.legacy.sourceRef(root, path)
		if !ok {
			continue
		}
		if info, err := os.Lstat(path); err == nil {
			source.DiscoveryMTimeNS = info.ModTime().UnixNano()
		}
		if winner.Key == "" || openClawLegacySourcePreferred(source, winner) {
			winner = source
		}
	}
	if winner.Key != "" {
		return winner, true, nil
	}
	return legacy, true, nil
}

func (s openClawSourceSet) findSQLiteMember(
	ctx context.Context, rawID string,
) (parser.SourceRef, bool, error) {
	var lookupErr error
	for _, root := range s.sqlite.Roots {
		if err := ctx.Err(); err != nil {
			return parser.SourceRef{}, false, err
		}
		match, found, err := openClawSQLiteFindMemberChecked(
			ctx, root, rawID,
		)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return parser.SourceRef{}, false, ctxErr
			}
			lookupErr = errors.Join(lookupErr, err)
			continue
		}
		if found {
			return s.sqlite.SourceRef(root, match), true, nil
		}
	}
	if err := ctx.Err(); err != nil {
		return parser.SourceRef{}, false, err
	}
	return parser.SourceRef{}, false, lookupErr
}

func (s openClawSourceSet) Fingerprint(
	ctx context.Context, source parser.SourceRef,
) (parser.SourceFingerprint, error) {
	if s.isSQLiteSource(source) {
		return s.sqlite.Fingerprint(ctx, source)
	}
	return s.legacy.Fingerprint(ctx, source)
}

func (s openClawSourceSet) Parse(
	ctx context.Context, req parser.ParseRequest,
) (parser.ParseOutcome, error) {
	if s.isSQLiteSource(req.Source) {
		return s.sqlite.Parse(ctx, req)
	}
	path, ok := s.legacy.pathFromSource(req.Source)
	if !ok {
		return parser.ParseOutcome{}, fmt.Errorf("%s source path unavailable", parser.AgentOpenClaw)
	}
	sess, msgs, err := parseOpenClawSessionWithMachine(
		ctx, path, "", req.Machine,
	)
	outcome, err := clawParseOutcome(req, sess, msgs, err)
	if err == nil && len(outcome.Results) > 0 {
		outcome.ForceReplace = true
	}
	return outcome, err
}

func parseOpenClawSessionWithMachine(
	ctx context.Context, path, project, machine string,
) (*parser.ParsedSession, []parser.ParsedMessage, error) {
	provider := &openClawProvider{}
	return provider.parseSession(ctx, path, project, machine)
}

func openClawSQLiteSource(source parser.SourceRef) bool {
	switch source.Opaque.(type) {
	case sourceset.MultiSessionSource, *sourceset.MultiSessionSource:
		return true
	default:
		return false
	}
}

func (s openClawSourceSet) isSQLiteSource(source parser.SourceRef) bool {
	if openClawSQLiteSource(source) {
		return true
	}
	for _, candidate := range []string{
		source.DisplayPath, source.FingerprintKey, source.Key,
	} {
		if candidate == "" {
			continue
		}
		for _, root := range s.sqlite.Roots {
			if _, ok := s.sqlite.Cfg.ClassifyPath(root, candidate, true); ok {
				return true
			}
		}
	}
	return false
}

func (s openClawSourceSet) ReconciliationSourceRank(
	source parser.SourceRef,
) parser.ReconciliationSourceRank {
	if s.isSQLiteSource(source) {
		return parser.ReconciliationSourceRank{
			Class:   3,
			Recency: source.DiscoveryMTimeNS,
		}
	}
	// Changed-path and stored sources have no discovery timestamp.
	if path, ok := s.legacy.pathFromSource(source); ok && source.DiscoveryMTimeNS == 0 {
		if info, err := os.Lstat(path); err == nil {
			source.DiscoveryMTimeNS = info.ModTime().UnixNano()
		}
	}
	rank := s.legacy.reconciliationSourceRank(source)
	rank.Path = source.DisplayPath
	return rank
}

func (s openClawSourceSet) SourceForReconciliation(
	ctx context.Context, path, project string,
) (parser.SourceRef, bool, error) {
	if err := ctx.Err(); err != nil {
		return parser.SourceRef{}, false, err
	}
	for _, root := range s.sqlite.Roots {
		if err := ctx.Err(); err != nil {
			return parser.SourceRef{}, false, err
		}
		match, ok := s.sqlite.Cfg.ClassifyPath(root, path, true)
		if !ok || match.MemberID == "" {
			continue
		}
		winner, found, err := s.findSQLiteMember(ctx, match.MemberID)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return parser.SourceRef{}, false, ctxErr
			}
			return parser.SourceRef{}, false, err
		}
		if found {
			if project != "" {
				winner.ProjectHint = project
			}
			if s.sqlite.Cfg.ReconciliationIdentity != nil {
				identity, err := s.sqlite.Cfg.ReconciliationIdentity(ctx, match)
				if err != nil {
					return parser.SourceRef{}, false, err
				}
				winner.ReconciliationIdentity = identity
			}
			return winner, true, nil
		}
		if project != "" {
			match.ProjectHint = project
		}
		if s.sqlite.Cfg.ReconciliationIdentity != nil {
			identity, err := s.sqlite.Cfg.ReconciliationIdentity(ctx, match)
			if err != nil {
				return parser.SourceRef{}, false, err
			}
			match.ReconciliationIdentity = identity
		}
		return s.sqlite.SourceRef(root, match), true, nil
	}
	if err := ctx.Err(); err != nil {
		return parser.SourceRef{}, false, err
	}
	for _, root := range s.legacy.roots {
		if source, ok := s.legacy.sourceForPathInRoot(root, path); ok {
			if project != "" {
				source.ProjectHint = project
			}
			return source, true, nil
		}
	}
	return parser.SourceRef{}, false, nil
}

func (s openClawSourceSet) PersistentArchiveSource(
	path, fullSessionID string,
) (string, bool) {
	return s.sqlite.PersistentArchiveSource(path, fullSessionID)
}

func (s openClawSourceSet) ReconciliationMemberIdentity(
	fullSessionID string,
) string {
	return parser.ProviderRawSessionIDFromFull(
		parser.AgentDef{IDPrefix: "openclaw:"}, fullSessionID,
	)
}

func (s openClawSourceSet) ReconciliationContainer(
	requested string,
) (string, bool) {
	return s.sqlite.ReconciliationContainer(requested)
}

type qClawProviderFactory struct {
	def parser.AgentDef
}

func NewQClawProviderFactory(def parser.AgentDef) parser.ProviderFactory {
	return qClawProviderFactory{def: parser.CloneAgentDef(def)}
}

func (f qClawProviderFactory) Definition() parser.AgentDef {
	return parser.CloneAgentDef(f.def)
}

func (f qClawProviderFactory) Capabilities() parser.Capabilities {
	return qClawProviderCapabilities()
}

func (f qClawProviderFactory) NewProvider(cfg parser.ProviderConfig) parser.Provider {
	cfg = cfg.Clone()
	return &qClawProvider{
		Def:     parser.CloneAgentDef(f.def),
		Caps:    qClawProviderCapabilities(),
		Config:  cfg,
		sources: newClawSourceSet(cfg.Roots, qClawProviderSpec()),
	}
}

type qClawProvider struct {
	parser.ProviderBase
	sources clawSourceSet
}

func (p *qClawProvider) Discover(ctx context.Context) ([]parser.SourceRef, error) {
	return p.sources.Discover(ctx)
}

func (p *qClawProvider) DiscoverEach(ctx context.Context, yield func(parser.SourceRef) error) error {
	return p.sources.DiscoverEach(ctx, yield)
}

func (p *qClawProvider) WatchPlan(ctx context.Context) (parser.WatchPlan, error) {
	return p.sources.WatchPlan(ctx)
}

func (p *qClawProvider) SourcesForChangedPath(
	ctx context.Context,
	req parser.ChangedPathRequest,
) ([]parser.SourceRef, error) {
	return p.sources.SourcesForChangedPath(ctx, req)
}

func (p *qClawProvider) FindSource(
	ctx context.Context,
	req parser.FindSourceRequest,
) (parser.SourceRef, bool, error) {
	req = parser.ProviderFindRequestWithRawSessionID(p.Def, req)
	return p.sources.FindSource(ctx, req)
}

func (p *qClawProvider) Fingerprint(
	ctx context.Context,
	source parser.SourceRef,
) (parser.SourceFingerprint, error) {
	return p.sources.Fingerprint(ctx, source)
}

func (p *qClawProvider) ReconciliationSourceRank(
	source parser.SourceRef,
) parser.ReconciliationSourceRank {
	return p.sources.reconciliationSourceRank(source)
}

func (p *qClawProvider) Parse(
	ctx context.Context,
	req parser.ParseRequest,
) (parser.ParseOutcome, error) {
	if err := ctx.Err(); err != nil {
		return parser.ParseOutcome{}, err
	}
	path, ok := p.sources.pathFromSource(req.Source)
	if !ok {
		return parser.ParseOutcome{}, fmt.Errorf("%s source path unavailable", p.Def.Type)
	}
	machine := parser.FirstNonEmptyJSONLString(req.Machine, p.Config.Machine)
	sess, msgs, err := p.parseSession(ctx, path, "", machine)
	return clawParseOutcome(req, sess, msgs, err)
}

type clawSource struct {
	Root string
	Path string
}

type clawSourceSet struct {
	roots []string
	spec  clawProviderSpec
}

func newClawSourceSet(roots []string, spec clawProviderSpec) clawSourceSet {
	return clawSourceSet{
		roots: sourceset.CleanJSONLRoots(roots),
		spec:  spec,
	}
}

func (s clawSourceSet) Discover(ctx context.Context) ([]parser.SourceRef, error) {
	var sources []parser.SourceRef
	seen := make(map[string]struct{})
	for _, root := range s.roots {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		for _, source := range s.discoverRoot(root) {
			key := string(source.Provider) + "\x00" + source.Key
			if _, exists := seen[key]; exists {
				continue
			}
			seen[key] = struct{}{}
			sources = append(sources, source)
		}
	}
	sort.Slice(sources, func(i, j int) bool {
		if sources[i].DisplayPath != sources[j].DisplayPath {
			return sources[i].DisplayPath < sources[j].DisplayPath
		}
		return sources[i].Key < sources[j].Key
	})
	return sources, nil
}

func (s clawSourceSet) DiscoverEach(ctx context.Context, yield func(parser.SourceRef) error) error {
	for _, root := range s.roots {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := parser.StreamDirectoryEntries(ctx, root, func(agent os.DirEntry) error {
			if !parser.IsValidSessionID(agent.Name()) {
				return nil
			}
			isAgentDir, dirErr := parser.StreamingDirCandidateOrIncomplete(
				s.spec.agent, "agent directory", agent, root,
			)
			if dirErr != nil {
				return dirErr
			}
			if !isAgentDir {
				return nil
			}
			dir := filepath.Join(root, agent.Name(), "sessions")
			return parser.StreamDirectoryEntries(ctx, dir, func(entry os.DirEntry) error {
				if entry.IsDir() || !s.spec.sessionFile(entry.Name()) ||
					!parser.IsValidSessionID(s.spec.sessionID(entry.Name())) {
					return nil
				}
				source, ok := s.sourceRef(root, filepath.Join(dir, entry.Name()))
				if !ok {
					return nil
				}
				if info, infoErr := entry.Info(); infoErr == nil {
					source.DiscoveryMTimeNS = info.ModTime().UnixNano()
				}
				return yield(source)
			})
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func (s clawSourceSet) WatchPlan(context.Context) (parser.WatchPlan, error) {
	roots := make([]parser.WatchRoot, 0, len(s.roots))
	for _, root := range s.roots {
		roots = append(roots, parser.WatchRoot{
			Path:         root,
			Recursive:    true,
			IncludeGlobs: []string{"*.jsonl", "*.jsonl.*"},
			DebounceKey:  string(s.spec.agent) + ":claw:" + root,
		})
	}
	return parser.WatchPlan{Roots: roots}, nil
}

func (s clawSourceSet) SourcesForChangedPath(
	ctx context.Context,
	req parser.ChangedPathRequest,
) ([]parser.SourceRef, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if req.WatchRoot != "" {
		for _, root := range s.roots {
			if !parser.SamePath(root, req.WatchRoot) {
				continue
			}
			source, ok := s.sourceForChangedPathInRoot(root, req)
			if !ok {
				return nil, nil
			}
			return []parser.SourceRef{source}, nil
		}
		return nil, nil
	}
	source, ok := s.sourceForChangedPath(req)
	if !ok {
		return nil, nil
	}
	return []parser.SourceRef{source}, nil
}

func (s clawSourceSet) FindSource(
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
		if source, ok := s.sourceForStoredPath(path); ok {
			return source, true, nil
		}
	}
	if req.RawSessionID == "" {
		return parser.SourceRef{}, false, nil
	}
	for _, root := range s.roots {
		path := s.sourcePathForRawID(root, req.RawSessionID)
		if path == "" {
			continue
		}
		if source, ok := s.sourceRef(root, path); ok {
			return source, true, nil
		}
	}
	return parser.SourceRef{}, false, nil
}

func (s clawSourceSet) Fingerprint(
	ctx context.Context,
	source parser.SourceRef,
) (parser.SourceFingerprint, error) {
	if err := ctx.Err(); err != nil {
		return parser.SourceFingerprint{}, err
	}
	path, ok := s.pathFromSource(source)
	if !ok {
		return parser.SourceFingerprint{}, fmt.Errorf("%s source path unavailable", s.spec.agent)
	}
	info, err := os.Stat(path)
	if err != nil {
		return parser.SourceFingerprint{}, fmt.Errorf("stat %s: %w", path, err)
	}
	if info.IsDir() {
		return parser.SourceFingerprint{}, fmt.Errorf("stat %s: source is a directory", path)
	}
	// Legacy processOpenClaw/processQClaw persisted a full-file content hash
	// (file_hash). Without it here the parse outcome leaves Session.File.Hash
	// empty and a resync clears the stored hash to NULL.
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

func (s clawSourceSet) pathFromSource(source parser.SourceRef) (string, bool) {
	switch src := source.Opaque.(type) {
	case clawSource:
		return src.Path, src.Path != ""
	case *clawSource:
		if src != nil && src.Path != "" {
			return src.Path, true
		}
	}
	for _, candidate := range []string{
		source.DisplayPath,
		source.FingerprintKey,
		source.Key,
	} {
		if ref, ok := s.sourceForPath(candidate); ok {
			src := ref.Opaque.(clawSource)
			return src.Path, true
		}
	}
	return "", false
}

func (s clawSourceSet) sourceForPath(path string) (parser.SourceRef, bool) {
	for _, root := range s.roots {
		if source, ok := s.sourceForPathInRoot(root, path); ok {
			return source, true
		}
	}
	return parser.SourceRef{}, false
}

func (s clawSourceSet) sourceForChangedPath(req parser.ChangedPathRequest) (parser.SourceRef, bool) {
	for _, root := range s.roots {
		if source, ok := s.sourceForChangedPathInRoot(root, req); ok {
			return source, true
		}
	}
	return parser.SourceRef{}, false
}

func (s clawSourceSet) sourceForChangedPathInRoot(
	root string,
	req parser.ChangedPathRequest,
) (parser.SourceRef, bool) {
	if source, ok := s.sourceForPathInRoot(root, req.Path); ok {
		return source, true
	}
	if !sourceset.JSONLMissingPathFallbackAllowed(req) {
		return parser.SourceRef{}, false
	}
	return s.sourceForStoredPathInRoot(root, req.Path)
}

func (s clawSourceSet) sourceForStoredPath(path string) (parser.SourceRef, bool) {
	for _, root := range s.roots {
		if source, ok := s.sourceForStoredPathInRoot(root, path); ok {
			return source, true
		}
	}
	return parser.SourceRef{}, false
}

func (s clawSourceSet) sourceForExactStoredPath(path string) (parser.SourceRef, bool) {
	path = filepath.Clean(path)
	if !parser.IsRegularFile(path) {
		return parser.SourceRef{}, false
	}
	for _, root := range s.roots {
		if _, ok := s.rawIDFromPath(root, path); !ok {
			continue
		}
		return s.sourceRef(root, path)
	}
	return parser.SourceRef{}, false
}

func (s clawSourceSet) sourceForStoredPathInRoot(
	root string,
	path string,
) (parser.SourceRef, bool) {
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	rawID, ok := s.rawIDFromPath(root, path)
	if !ok {
		return parser.SourceRef{}, false
	}
	best := s.sourcePathForRawID(root, rawID)
	if best == "" {
		return parser.SourceRef{}, false
	}
	return s.sourceRef(root, best)
}

func (s clawSourceSet) sourceForPathInRoot(root string, path string) (parser.SourceRef, bool) {
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	rawID, ok := s.rawIDFromPath(root, path)
	if !ok {
		return parser.SourceRef{}, false
	}
	best := s.sourcePathForRawID(root, rawID)
	if best == "" || !parser.SamePath(best, path) {
		return parser.SourceRef{}, false
	}
	return s.sourceRef(root, best)
}

func (s clawSourceSet) sourceRef(root string, path string) (parser.SourceRef, bool) {
	rawID, ok := s.rawIDFromPath(root, path)
	if !ok {
		return parser.SourceRef{}, false
	}
	return parser.SourceRef{
		Provider:       s.spec.agent,
		Key:            rawID,
		DisplayPath:    path,
		FingerprintKey: path,
		ProjectHint:    clawAgentIDFromRawID(rawID),
		Opaque: clawSource{
			Root: filepath.Clean(root),
			Path: filepath.Clean(path),
		},
	}, true
}

func (s clawSourceSet) rawIDFromPath(root string, path string) (string, bool) {
	rel, err := filepath.Rel(filepath.Clean(root), filepath.Clean(path))
	if err != nil {
		return "", false
	}
	parts := strings.Split(rel, string(filepath.Separator))
	if len(parts) != 3 || parts[1] != "sessions" {
		return "", false
	}
	if !parser.IsValidSessionID(parts[0]) || !s.spec.sessionFile(parts[2]) {
		return "", false
	}
	sessionID := s.spec.sessionID(parts[2])
	if !parser.IsValidSessionID(sessionID) {
		return "", false
	}
	return parts[0] + ":" + sessionID, true
}

func (s clawSourceSet) discoverRoot(root string) []parser.SourceRef {
	if root == "" {
		return nil
	}

	agentEntries, err := os.ReadDir(root)
	if err != nil {
		return nil
	}

	var sources []parser.SourceRef
	for _, agentEntry := range agentEntries {
		if !parser.IsDirOrSymlink(agentEntry, root) {
			continue
		}
		if !parser.IsValidSessionID(agentEntry.Name()) {
			continue
		}

		sessionsDir := filepath.Join(root, agentEntry.Name(), "sessions")
		entries, err := os.ReadDir(sessionsDir)
		if err != nil {
			continue
		}

		best := make(map[string]os.DirEntry)
		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}
			name := entry.Name()
			if !s.spec.sessionFile(name) {
				continue
			}
			sessionID := s.spec.sessionID(name)
			if !parser.IsValidSessionID(sessionID) {
				continue
			}
			prev, exists := best[sessionID]
			if !exists {
				best[sessionID] = entry
				continue
			}
			best[sessionID] = s.bestEntry(prev, entry)
		}

		for _, entry := range best {
			source, ok := s.sourceRef(root, filepath.Join(sessionsDir, entry.Name()))
			if ok {
				sources = append(sources, source)
			}
		}
	}
	return sources
}

func (s clawSourceSet) sourcePathForRawID(root, rawID string) string {
	if root == "" {
		return ""
	}
	agentID, sessionID, ok := strings.Cut(rawID, ":")
	if !ok || !parser.IsValidSessionID(agentID) || !parser.IsValidSessionID(sessionID) {
		return ""
	}

	sessionsDir := filepath.Join(root, agentID, "sessions")
	active := filepath.Join(sessionsDir, sessionID+".jsonl")
	if _, err := os.Stat(active); err == nil {
		return active
	}

	entries, err := os.ReadDir(sessionsDir)
	if err != nil {
		return ""
	}

	var best os.DirEntry
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !s.spec.sessionFile(name) {
			continue
		}
		if s.spec.sessionID(name) != sessionID {
			continue
		}
		if best == nil {
			best = entry
			continue
		}
		best = s.bestEntry(best, entry)
	}
	if best == nil {
		return ""
	}
	return filepath.Join(sessionsDir, best.Name())
}

func (s clawSourceSet) bestEntry(a, b os.DirEntry) os.DirEntry {
	aRank := clawDirEntryReconciliationRank(a)
	bRank := clawDirEntryReconciliationRank(b)
	if bRank.Class > aRank.Class ||
		(bRank.Class == aRank.Class && bRank.Recency > aRank.Recency) {
		return b
	}
	return a
}

func (s clawSourceSet) reconciliationSourceRank(
	source parser.SourceRef,
) parser.ReconciliationSourceRank {
	path, ok := s.pathFromSource(source)
	if !ok {
		return parser.ReconciliationSourceRank{}
	}
	return clawReconciliationSourceRank(
		filepath.Base(path), source.DiscoveryMTimeNS,
	)
}

func clawDirEntryReconciliationRank(entry os.DirEntry) parser.ReconciliationSourceRank {
	mtime := int64(0)
	if info, err := entry.Info(); err == nil {
		mtime = info.ModTime().UnixNano()
	}
	return clawReconciliationSourceRank(entry.Name(), mtime)
}

func clawReconciliationSourceRank(name string, mtime int64) parser.ReconciliationSourceRank {
	if strings.HasSuffix(name, ".jsonl") {
		return parser.ReconciliationSourceRank{Class: 2, Recency: mtime}
	}
	archiveTime := clawArchiveNameTime(name)
	if !archiveTime.IsZero() {
		return parser.ReconciliationSourceRank{Class: 1, Recency: archiveTime.UnixNano()}
	}
	return parser.ReconciliationSourceRank{Recency: mtime}
}

func clawArchiveNameTime(name string) time.Time {
	idx := strings.Index(name, ".jsonl.")
	if idx <= 0 {
		return time.Time{}
	}
	suffix := name[idx+len(".jsonl."):]
	_, tsStr, ok := strings.Cut(suffix, ".")
	if !ok {
		return time.Time{}
	}
	if tIdx := strings.IndexByte(tsStr, 'T'); tIdx >= 0 {
		datePart := tsStr[:tIdx+1]
		timePart := tsStr[tIdx+1:]
		timePart = strings.Replace(timePart, "-", ":", 1)
		timePart = strings.Replace(timePart, "-", ":", 1)
		tsStr = datePart + timePart
	}
	t, err := time.Parse("2006-01-02T15:04:05.000Z", tsStr)
	if err != nil {
		t, err = time.Parse("2006-01-02T15:04:05Z", tsStr)
	}
	if err != nil {
		return time.Time{}
	}
	return t
}

func clawParseOutcome(
	req parser.ParseRequest,
	sess *parser.ParsedSession,
	msgs []parser.ParsedMessage,
	err error,
) (parser.ParseOutcome, error) {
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

func openClawProviderSpec() clawProviderSpec {
	return clawProviderSpec{
		agent:       parser.AgentOpenClaw,
		sessionFile: IsOpenClawSessionFile,
		sessionID:   OpenClawSessionID,
	}
}

func qClawProviderSpec() clawProviderSpec {
	return clawProviderSpec{
		agent:       parser.AgentQClaw,
		sessionFile: IsQClawSessionFile,
		sessionID:   QClawSessionID,
	}
}

func clawAgentIDFromRawID(rawID string) string {
	agentID, _, ok := strings.Cut(rawID, ":")
	if !ok {
		return ""
	}
	return agentID
}

func openClawProviderCapabilities() parser.Capabilities {
	source := clawProviderCapabilities().Source
	source.StreamingDiscovery = parser.CapabilitySupported
	source.MultiSessionSource = parser.CapabilitySupported
	source.SharedContainerSource = parser.CapabilitySupported
	source.PerSessionErrors = parser.CapabilitySupported
	source.ForceReplaceOnParse = parser.CapabilitySupported
	source.PersistentArchive = parser.CapabilitySupported
	source.StoredSourceHints = parser.CapabilitySupported
	return parser.Capabilities{
		Source: source,
		Content: parser.ContentCapabilities{
			FirstMessage:         parser.CapabilitySupported,
			SessionName:          parser.CapabilitySupported,
			Thinking:             parser.CapabilitySupported,
			ToolCalls:            parser.CapabilitySupported,
			ToolResults:          parser.CapabilitySupported,
			PerMessageTokenUsage: parser.CapabilitySupported,
			Model:                parser.CapabilitySupported,
		},
		Sync: parser.ProviderSyncSemantics{
			FingerprintHashInCacheKey:           true,
			FingerprintHashRequiredForFreshness: true,
		},
	}
}

func qClawProviderCapabilities() parser.Capabilities {
	return clawProviderCapabilities()
}

func clawProviderCapabilities() parser.Capabilities {
	source := sourceset.JSONLFileProviderSourceCapabilities()
	source.StreamingDiscovery = parser.CapabilitySupported
	return parser.Capabilities{
		Source: source,
		Content: parser.ContentCapabilities{
			FirstMessage:         parser.CapabilitySupported,
			Thinking:             parser.CapabilitySupported,
			ToolCalls:            parser.CapabilitySupported,
			ToolResults:          parser.CapabilitySupported,
			PerMessageTokenUsage: parser.CapabilitySupported,
			Model:                parser.CapabilitySupported,
		},
	}
}
