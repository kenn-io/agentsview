package sourcefile

import (
	"context"
	"fmt"
	gosync "sync"

	"go.kenn.io/agentsview/internal/archivedb"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
)

// SourceAllowsParserExclusions reports whether a source's parser
// exclusions (including engine stale-row cleanup) may delete archived
// rows. When the cwd allow-list is active, a source proves it is
// inside the list by producing at least one allowed session or
// incremental update; a source with no allowed output is frozen — its
// exclusions would erase archived sessions whose replacement writes
// the filter vetoes, which the ingestion-only contract forbids.
// Zero-result exclusion carriers (e.g. a file that parses to no live
// session) have no cwd to judge, so they are frozen too.
func (fp *Processor) SourceAllowsParserExclusions(res Result) bool {
	if fp.Writer.CwdFilter.Empty() {
		return true
	}
	if res.Incremental != nil && fp.Writer.CwdFilter.Allows(res.Incremental.Cwd) {
		return true
	}
	for _, pr := range res.Results {
		if fp.Writer.CwdFilter.Allows(pr.Session.Cwd) {
			return true
		}
	}
	return false
}

// MissingMemberTombstoneAllowed reports whether the cwd allow-list
// admits retiring one vanished shared-container member. The member has
// no parsed result to judge — its source row is gone — so the decision
// uses the archived session's cwd instead of the container's surviving
// results: source-wide gating would let one allowed survivor unfreeze
// members outside the list, and an all-unchanged (dropped) survivor set
// would freeze an allowed member's deletion forever once the container
// fingerprint is cached. A missing archive row skips harmlessly (there
// is nothing to retire); a read error propagates so the container pass
// fails and retries.
func (fp *Processor) MissingMemberTombstoneAllowed(
	ctx context.Context, sessionID string,
) (bool, error) {
	if fp.Writer.CwdFilter.Empty() {
		return true, nil
	}
	store := archivedb.Store(fp.Writer.DB)
	if fp.Writer.ArchiveStore != nil {
		store = fp.Writer.ArchiveStore
	}
	sess, err := store.GetSession(ctx, sessionID)
	if err != nil {
		return false, fmt.Errorf(
			"read archived cwd for missing member %s: %w", sessionID, err,
		)
	}
	if sess == nil {
		return false, nil
	}
	return fp.Writer.CwdFilter.Allows(sess.Cwd), nil
}

// SplitResultsByCwdFilter returns the parsed sessions the cwd
// allow-list admits and the number it vetoes. With no filter
// configured it returns the input untouched.
func (fp *Processor) SplitResultsByCwdFilter(
	results []parser.ParseResult, sourceCwd SourceCwdDecision,
) ([]parser.ParseResult, int) {
	if fp.Writer.CwdFilter.Empty() || len(results) == 0 {
		return results, 0
	}
	allowed := make([]parser.ParseResult, 0, len(results))
	for _, pr := range results {
		if fp.Writer.CwdFilter.Allows(sourceCwdForFilter(
			pr.Session.Cwd, sourceCwd,
		)) {
			allowed = append(allowed, pr)
		}
	}
	return allowed, len(results) - len(allowed)
}

type sourceCwdPathKey struct {
	path  string
	agent string
}

type sourceCwdSessionKey struct {
	id    string
	path  string
	agent string
}

type sourceCwdReconciliationBatch struct {
	mu       gosync.Mutex
	sessions map[sourceCwdSessionKey]string
	paths    map[sourceCwdPathKey]string
}

func NewSourceCwdReconciliationBatch() *sourceCwdReconciliationBatch {
	return &sourceCwdReconciliationBatch{
		sessions: make(map[sourceCwdSessionKey]string),
		paths:    make(map[sourceCwdPathKey]string),
	}
}

type SourceCwdDecision struct {
	Resolution parser.SourceCwdResolution
	StoredCwd  string
	StoredOK   bool
	ForceParse bool
}

type sourceCwdReader interface {
	GetCwdByAgentPath(ctx context.Context, path, agent string) (string, bool)
}

// SourceCwdDecision compares provider-owned Cwd authority with the archive row
// before any generic freshness gate can discard the source.
func (fp *Processor) SourceCwdDecision(ctx context.Context,
	source parser.SourceRef,
) SourceCwdDecision {
	resolution := source.CwdResolution
	decision := SourceCwdDecision{Resolution: resolution}
	if resolution.State == parser.SourceCwdUnspecified || fp.Writer.DB == nil {
		return decision
	}
	path := fp.sourceCwdLookupPath(source)
	reader := sourceCwdReader(fp.Writer.DB)
	if fp.Writer.ArchiveStore != nil {
		if archived, ok := fp.Writer.ArchiveStore.(sourceCwdReader); ok {
			reader = archived
		}
	}
	decision.StoredCwd, decision.StoredOK = reader.GetCwdByAgentPath(ctx,
		path, string(source.Provider),
	)
	switch resolution.State {
	case parser.SourceCwdResolved:
		decision.ForceParse = decision.StoredOK &&
			decision.StoredCwd != resolution.Path
	case parser.SourceCwdNone, parser.SourceCwdAmbiguous,
		parser.SourceCwdRemote:
		decision.ForceParse = decision.StoredOK && decision.StoredCwd != ""
	case parser.SourceCwdUnspecified, parser.SourceCwdUnavailable:
		// Without source authority, keep the stored working directory.
	}
	return decision
}

func (fp *Processor) sourceCwdLookupPath(source parser.SourceRef) string {
	path := ProviderDiscoveredPath(source)
	if path == "" {
		path = source.FingerprintKey
	}
	if fp.Writer.PathRewriter != nil {
		path = fp.Writer.PathRewriter(path)
	}
	return path
}

func SourceCwdParticipates(resolution parser.SourceCwdResolution) bool {
	return resolution.State != parser.SourceCwdUnspecified
}

func sourceCwdForFilter(parsed string, decision SourceCwdDecision) string {
	switch decision.Resolution.State {
	case parser.SourceCwdResolved:
		return decision.Resolution.Path
	case parser.SourceCwdNone, parser.SourceCwdAmbiguous,
		parser.SourceCwdRemote:
		return ""
	case parser.SourceCwdUnavailable:
		if decision.StoredOK && decision.StoredCwd != "" {
			return decision.StoredCwd
		}
	case parser.SourceCwdUnspecified:
		return parsed
	}
	return parsed
}

func (fp *Processor) ReconcileFilteredSourceCwd(ctx context.Context,
	results []parser.ParseResult, decision SourceCwdDecision,
) (bool, error) {
	if fp.Writer.CwdFilter.Empty() || !SourceCwdParticipates(decision.Resolution) {
		return false, nil
	}
	target := sourceCwdForFilter("", decision)
	changed := false
	for _, result := range results {
		if fp.Writer.CwdFilter.Allows(sourceCwdForFilter(
			result.Session.Cwd, decision,
		)) {
			continue
		}
		id := sessionwrite.ApplyIDPrefixToID(fp.Writer.IDPrefix, result.Session.ID)
		agent := string(result.Session.Agent)
		path := fp.Writer.EffectiveSourcePath(result.Session.File.Path)
		if id == "" || agent == "" || path == "" {
			continue
		}
		key := sourceCwdSessionKey{id: id, path: path, agent: agent}
		if fp.DeferredSourceCwd != nil {
			fp.DeferredSourceCwd.mu.Lock()
			fp.DeferredSourceCwd.sessions[key] = target
			fp.DeferredSourceCwd.mu.Unlock()
		} else {
			updated, err := fp.Writer.DB.UpdateSessionCwdByIdentity(ctx,
				id, path, agent, target,
			)
			if err != nil {
				return changed, err
			}
			changed = changed || updated
		}
	}
	return changed, nil
}

func (fp *Processor) reconcileSourceCwdByPath(ctx context.Context,
	source parser.SourceRef, decision SourceCwdDecision,
) (bool, error) {
	changed, err := fp.ReconcileSourceCwdAtPath(ctx,
		fp.sourceCwdLookupPath(source), source.Provider, decision,
	)
	return changed, err
}

func (fp *Processor) ReconcileSourceCwdAtPath(ctx context.Context,
	path string, agent parser.AgentType, decision SourceCwdDecision,
) (bool, error) {
	if !SourceCwdParticipates(decision.Resolution) ||
		path == "" || fp.Writer.DB == nil {
		return false, nil
	}
	target := sourceCwdForFilter("", decision)
	// The decision already captured the stored Cwd for this source under the
	// same locked pass, so a second per-source point query is redundant.
	if !decision.StoredOK || decision.StoredCwd == target {
		return false, nil
	}
	if fp.DeferredSourceCwd != nil {
		fp.DeferredSourceCwd.mu.Lock()
		fp.DeferredSourceCwd.paths[sourceCwdPathKey{
			path: path, agent: string(agent),
		}] = target
		fp.DeferredSourceCwd.mu.Unlock()
	} else {
		updated, err := fp.Writer.DB.UpdateCwdByAgentPathCount(ctx,
			path, string(agent), target,
		)
		if err != nil {
			return false, err
		}
		return updated > 0, nil
	}
	return true, nil
}

func (fp *Processor) ApplyDeferredSourceCwd(ctx context.Context,
	target *archivedb.DB, batch *sourceCwdReconciliationBatch,
) (int, error) {
	if batch == nil {
		return 0, nil
	}
	batch.mu.Lock()
	defer batch.mu.Unlock()
	updated := 0
	for key, cwd := range batch.sessions {
		rowUpdated, err := target.UpdateSessionCwdByIdentity(ctx,
			key.id, key.path, key.agent, cwd,
		)
		if err != nil {
			return updated, err
		}
		if rowUpdated {
			updated++
		}
	}
	for key, cwd := range batch.paths {
		count, err := target.UpdateCwdByAgentPathCount(ctx,
			key.path, key.agent, cwd,
		)
		if err != nil {
			return updated, err
		}
		updated += count
	}
	return updated, nil
}
