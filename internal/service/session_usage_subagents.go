// ABOUTME: presentation-time combination of a session's own usage with
// ABOUTME: the usage of every subagent transcript spawned beneath it.
package service

import (
	"context"
	"fmt"
	"time"

	"go.kenn.io/agentsview/internal/activity"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/listingdb"
	"go.kenn.io/agentsview/internal/db/usagedb"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/money"
	"go.kenn.io/agentsview/internal/parser"
)

// SessionUsageWithSubagents returns rootID's usage with every reachable
// subagent and the forks inside those subagent subtrees folded in.
//
// Claude Code writes each Task-tool subagent to its own transcript under
// <session>/subagents/, which agentsview ingests as a separate session. A
// parent's own rows therefore omit whatever its subagents spent, which
// understates the cost of the work the caller asked for. This combines the
// two at read time only: nothing is persisted, no child row is duplicated
// under the parent, and day aggregates (which already count subagent
// sessions as first-class spend) are untouched.
//
// Traversal matches GetSessionUsageRollup: breadth-first through all children,
// including subagents plus forks created inside a subagent subtree, cycle-safe.
// Root-level forks are traversed but not included. When the root has no
// delegated descendants the store's own-session result is returned unchanged.
//
// Rows come from GetSessionUsageRows, which dedups across the whole id set,
// so a message recorded in both the parent and a child transcript is
// counted once. Breakdown entries stay in that call's global order
// (timestamp, then root-before-descendants, then message ordinal) and are
// renumbered from 1; entries from a child carry its id in
// SubagentSessionID while keeping their real Source.
func SessionUsageWithSubagents(
	ctx context.Context, store archivedb.Store, rootID string, includeBreakdown bool,
) (*usagedb.SessionUsage, error) {
	descendants, err := delegatedUsageDescendants(ctx, store, rootID)
	if err != nil {
		return nil, err
	}
	return sessionUsageWithDescendants(
		ctx, store, rootID, descendants, includeBreakdown, false,
	)
}

// SessionUsageWithRequiredSubagents applies the canonical delegated-usage
// rollup while requiring each supplied provider source to contribute. The
// caller must prove those IDs from provider-owned evidence, such as Claude's
// subagent directory. This keeps incomplete producer link metadata from
// dropping billed child usage without weakening ordinary archive traversal.
func SessionUsageWithRequiredSubagents(
	ctx context.Context,
	store archivedb.Store,
	rootID string,
	requiredIDs []string,
	includeBreakdown bool,
) (*usagedb.SessionUsage, []db.Session, error) {
	descendants, err := delegatedDescendants(ctx, store, rootID)
	if err != nil {
		return nil, nil, err
	}
	included := make(map[string]struct{}, len(descendants)+len(requiredIDs))
	for _, descendant := range descendants {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		included[descendant.ID] = struct{}{}
	}
	for _, id := range requiredIDs {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		if id == "" || id == rootID {
			return nil, nil, fmt.Errorf("invalid required subagent session %q", id)
		}
		if _, ok := included[id]; !ok {
			session, err := store.GetSession(ctx, id)
			if err != nil {
				return nil, nil, err
			}
			if session == nil {
				return nil, nil, fmt.Errorf(
					"required subagent session %q was not ingested", id)
			}
			session.RelationshipType = "subagent"
			descendants = append(descendants, *session)
			included[id] = struct{}{}
		}
		nested, err := delegatedDescendantsFrom(ctx, store, id, true)
		if err != nil {
			return nil, nil, err
		}
		for _, descendant := range nested {
			if err := ctx.Err(); err != nil {
				return nil, nil, err
			}
			if _, ok := included[descendant.ID]; ok {
				continue
			}
			descendants = append(descendants, descendant)
			included[descendant.ID] = struct{}{}
		}
	}
	usage, err := sessionUsageWithDescendants(
		ctx, store, rootID, usageDescendantsFromSessions(descendants), includeBreakdown, true,
	)
	return usage, descendants, err
}

func sessionUsageWithDescendants(
	ctx context.Context,
	store archivedb.Store,
	rootID string,
	descendants []listingdb.UsageDescendant,
	includeBreakdown bool,
	requireComplete bool,
) (*usagedb.SessionUsage, error) {
	root, err := store.GetSessionUsage(ctx, rootID, includeBreakdown)
	if err != nil || root == nil {
		return nil, err
	}
	if len(descendants) == 0 && !requireComplete {
		root.TokenBreakdownComplete = !sessionHasPositiveTokens(root.TotalOutputTokens, root.PeakContextTokens) ||
			root.BreakdownCount > 0
		return root, nil
	}

	var rowSet *activity.SessionUsageRows
	if provider, ok := store.(sessionUsageRowsProvider); ok {
		ids, idsErr := sessionUsageIDsContext(ctx, rootID, descendants)
		if idsErr != nil {
			return nil, idsErr
		}
		rowSet, err = provider.GetSessionUsageRows(
			ctx, ids)
		if err != nil {
			return nil, err
		}
	}
	if rowSet == nil {
		combined, err := combineSubagentUsageFromSessions(
			ctx, store, root, descendants, includeBreakdown, requireComplete)
		if err != nil {
			return nil, err
		}
		return withDescendantCoverage(ctx, store, combined, descendants)
	}
	rootStoredOutputTokens := root.TotalOutputTokens
	rootDataVersion := 0
	storedRoot, err := store.GetSession(ctx, rootID)
	if err != nil {
		return nil, err
	}
	if storedRoot != nil {
		rootStoredOutputTokens = storedRoot.TotalOutputTokens
		rootDataVersion = storedRoot.DataVersion
	}
	tokenExpectations := make(map[string]sessionTokenExpectation, len(descendants)+1)
	tokenExpectations[rootID] = sessionTokenExpectationFromUsage(root)
	for _, descendant := range descendants {
		tokenExpectations[descendant.ID] = sessionTokenExpectationFromDescendant(descendant)
		if !requireComplete {
			continue
		}
		ownUsage, usageErr := store.GetSessionUsage(ctx, descendant.ID, false)
		if usageErr != nil {
			return nil, usageErr
		}
		if ownUsage != nil {
			tokenExpectations[descendant.ID] = sessionTokenExpectationFromUsage(ownUsage)
		}
	}
	combined, err := combineSubagentUsageFromRows(
		ctx, rootID, root, rootStoredOutputTokens, rootDataVersion, descendants, rowSet.Rows,
		rowSet.CountedOutputTokensBySession, rowSet.RawOutputTokensBySession,
		rowSet.DiscardedContributingSessions,
		rowSet.CanonicalTokenCoverageBySession, tokenExpectations,
		includeBreakdown, requireComplete)
	if err != nil {
		return nil, err
	}
	return withDescendantCoverage(ctx, store, combined, descendants)
}

// withDescendantCoverage adds each descendant's live capture coverage to
// the combined result. The plan figures stay the root's, since OpenAI
// already counts a chat's sub-agents in its root's report. Coverage is per
// session, so the combined token totals miss every descendant's
// uncaptured turns too: the result counts them all and keeps the newest
// capture time. Live capture never joins a sub-agent chat, which then has
// no token records and no coverage row; once the result has coverage, each
// such chat counts its user messages as uncaptured turns, one per turn.
func withDescendantCoverage(
	ctx context.Context, store archivedb.Store, out *usagedb.SessionUsage, descendants []listingdb.UsageDescendant,
) (*usagedb.SessionUsage, error) {
	var merged db.SessionPlanUsage
	if out.PlanUsage != nil {
		merged = *out.PlanUsage
	}
	changed := false
	uncounted := 0
	for _, descendant := range descendants {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if descendant.Agent != string(parser.AgentCodexCloud) {
			// Only codex-cloud chats have coverage rows; a remote store
			// would pay a round trip for each other descendant.
			continue
		}
		p, err := store.GetSessionPlanUsage(ctx, descendant.ID)
		if err != nil {
			return nil, err
		}
		if p == nil || !p.HasCoverage {
			uncounted += descendant.UserMessageCount
			continue
		}
		newer, err := laterCaptureTime(merged.LastCaptureAt, p.LastCaptureAt)
		if err != nil {
			return nil, fmt.Errorf("session %s: %w", descendant.ID, err)
		}
		merged.HasCoverage = true
		merged.UncapturedTurns += p.UncapturedTurns
		merged.LastCaptureAt = newer
		changed = true
	}
	if merged.HasCoverage && uncounted > 0 {
		merged.UncapturedTurns += uncounted
		changed = true
	}
	if changed {
		out.PlanUsage = &merged
	}
	return out, nil
}

// laterCaptureTime returns the later of two RFC 3339 capture times; an
// empty time is earlier than any other.
func laterCaptureTime(a, b string) (string, error) {
	if a == "" || b == "" {
		return max(a, b), nil
	}
	at, err := time.Parse(time.RFC3339Nano, a)
	if err != nil {
		return "", fmt.Errorf("last capture time %q: %w", a, err)
	}
	bt, err := time.Parse(time.RFC3339Nano, b)
	if err != nil {
		return "", fmt.Errorf("last capture time %q: %w", b, err)
	}
	if bt.After(at) {
		return b, nil
	}
	return a, nil
}

func sessionUsageIDsContext(
	ctx context.Context, rootID string, descendants []listingdb.UsageDescendant,
) ([]string, error) {
	ids := make([]string, 0, len(descendants)+1)
	ids = append(ids, rootID)
	for _, descendant := range descendants {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		ids = append(ids, descendant.ID)
	}
	return ids, nil
}

// SessionUsageTokenTotals projects a canonical session-usage result onto the
// repository's aggregate UsageTotals token fields. complete is false when the
// canonical breakdown rows do not cover all stored output or peak-context
// tokens, because the input and cache categories then describe a narrower set.
func SessionUsageTokenTotals(
	ctx context.Context, usage *usagedb.SessionUsage,
) (totals usagedb.UsageTotals, complete bool, err error) {
	if err := ctx.Err(); err != nil {
		return usagedb.UsageTotals{}, false, err
	}
	if usage == nil || !usage.HasTokenData {
		return usagedb.UsageTotals{}, false, nil
	}
	totals.OutputTokens = usage.TotalOutputTokens
	if usage.BreakdownCount == 0 {
		return totals, false, nil
	}
	materializedBreakdownComplete := len(usage.Breakdown) == usage.BreakdownCount
	breakdownOutputTokens := 0
	breakdownPeakContextTokens := 0
	for _, row := range usage.Breakdown {
		if err := ctx.Err(); err != nil {
			return usagedb.UsageTotals{}, false, err
		}
		totals.InputTokens += row.InputTokens
		breakdownOutputTokens += row.OutputTokens
		totals.CacheCreationTokens += row.CacheCreationInputTokens
		totals.CacheReadTokens += row.CacheReadInputTokens
		rowContextTokens := row.InputTokens + row.CacheCreationInputTokens +
			row.CacheReadInputTokens
		if rowContextTokens > breakdownPeakContextTokens {
			breakdownPeakContextTokens = rowContextTokens
		}
	}
	complete = usage.TokenBreakdownComplete && materializedBreakdownComplete &&
		breakdownOutputTokens == usage.TotalOutputTokens &&
		breakdownPeakContextTokens >= usage.PeakContextTokens
	return totals, complete, nil
}

// combineSubagentUsageFromRows builds the combined result from one deduped,
// globally ordered usage-row set. rootID is the id the rows were queried
// under, which is what decides whether a row belongs to the parent.
func combineSubagentUsageFromRows(
	ctx context.Context,
	rootID string,
	root *usagedb.SessionUsage,
	rootStoredOutputTokens int,
	rootDataVersion int,
	descendants []listingdb.UsageDescendant,
	rows []activity.UsageRow,
	countedOutputTokensBySession map[string]int,
	rawOutputTokensBySession map[string]int,
	discardedContributingSessions map[string]struct{},
	canonicalTokenCoverageBySession map[string]activity.SessionTokenCoverage,
	tokenExpectations map[string]sessionTokenExpectation,
	includeBreakdown bool,
	requireComplete bool,
) (*usagedb.SessionUsage, error) {
	out, err := newCombinedSessionUsage(ctx, root, descendants)
	if err != nil {
		return nil, err
	}
	combined, err := accumulateCombinedUsageRows(
		ctx, out, rootID, rows, includeBreakdown,
	)
	if err != nil {
		return nil, err
	}
	out.Breakdown = combined.breakdown
	out.Models, err = sortedKeys(ctx, combined.models)
	if err != nil {
		return nil, err
	}
	var outputCostCovered bool
	out.TotalOutputTokens, outputCostCovered, err = combinedOutputTokens(
		ctx, rootID, rootStoredOutputTokens, rootDataVersion, descendants,
		combined.outputBySession, countedOutputTokensBySession,
		rawOutputTokensBySession)
	if err != nil {
		return nil, err
	}
	if out.TotalOutputTokens > 0 {
		out.HasTokenData = true
	}
	var sessionCostCovered bool
	out.HasTokenData, sessionCostCovered, out.TokenBreakdownComplete, err = combinedSessionCoverage(
		ctx, rootID, out.HasTokenData, root.HasTokenData, root.HasCost,
		rootStoredOutputTokens > 0 || root.PeakContextTokens > 0,
		descendants, combined.usageRowsBySession,
		discardedContributingSessions, canonicalTokenCoverageBySession,
		tokenExpectations, requireComplete)
	if err != nil {
		return nil, err
	}
	out.HasCost = combined.hasCostSettlement && combined.allPriced && outputCostCovered &&
		sessionCostCovered && (!combined.hasComputedCost || out.TokenBreakdownComplete)
	if out.HasCost {
		out.Cost = combined.cost
		out.CostSource = export.CombinedCostSource(
			combined.hasComputedCost, combined.hasReportedCost)
		out.AICredits = usagedb.AICreditsFromCost(out.Agent, out.Cost)
	}
	out.CostUSD = usagedb.CostUSDFromCost(out.HasCost, out.Cost)
	if len(combined.unpriced) > 0 {
		out.UnpricedModels, err = sortedKeys(ctx, combined.unpriced)
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

func combinedSessionCoverage(
	ctx context.Context,
	rootID string,
	baselineTokenData bool,
	rootHasTokenData bool,
	rootHasCost bool,
	rootHasPositiveTokens bool,
	descendants []listingdb.UsageDescendant,
	usageRowsBySession map[string]struct{},
	discardedSessions map[string]struct{},
	canonicalTokenCoverageBySession map[string]activity.SessionTokenCoverage,
	tokenExpectations map[string]sessionTokenExpectation,
	requireComplete bool,
) (tokenCovered bool, costCovered bool, breakdownCovered bool, err error) {
	hasRows := func(id string) bool {
		if _, ok := usageRowsBySession[id]; ok {
			return true
		}
		_, ok := discardedSessions[id]
		return ok
	}
	hasCategoryCoverage := func(id string) bool {
		expected := tokenExpectations[id]
		if !expected.hasPositiveTokens() {
			return true
		}
		coverage, ok := canonicalTokenCoverageBySession[id]
		return ok && coverage.OutputTokens >= expected.outputTokens &&
			coverage.PeakContextTokens >= expected.peakContextTokens
	}
	rootHasRows := hasRows(rootID)
	tokenCovered = baselineTokenData
	costCovered = !rootHasPositiveTokens || rootHasRows
	breakdownCovered = hasCategoryCoverage(rootID)
	if requireComplete {
		tokenCovered = rootHasTokenData || rootHasRows
		costCovered = rootHasCost || rootHasRows ||
			(rootHasTokenData && !rootHasPositiveTokens)
	}
	for _, descendant := range descendants {
		if err := ctx.Err(); err != nil {
			return false, false, false, err
		}
		sessionHasRows := hasRows(descendant.ID)
		hasTokenData := descendant.HasTotalOutputTokens ||
			descendant.HasPeakContextTokens
		hasPositiveTokens := descendant.TotalOutputTokens > 0 ||
			descendant.PeakContextTokens > 0
		if hasPositiveTokens && !sessionHasRows {
			costCovered = false
		}
		breakdownCovered = breakdownCovered && hasCategoryCoverage(descendant.ID)
		if requireComplete {
			tokenCovered = tokenCovered && (hasTokenData || sessionHasRows)
			costCovered = costCovered &&
				(sessionHasRows || (hasTokenData && !hasPositiveTokens))
		}
	}
	return tokenCovered, costCovered, breakdownCovered, nil
}

type sessionTokenExpectation struct {
	outputTokens      int
	peakContextTokens int
}

func (e sessionTokenExpectation) hasPositiveTokens() bool {
	return e.outputTokens > 0 || e.peakContextTokens > 0
}

func sessionTokenExpectationFromUsage(
	usage *usagedb.SessionUsage,
) sessionTokenExpectation {
	if usage == nil {
		return sessionTokenExpectation{}
	}
	return sessionTokenExpectation{
		outputTokens:      usage.TotalOutputTokens,
		peakContextTokens: usage.PeakContextTokens,
	}
}

func sessionTokenExpectationFromDescendant(
	session listingdb.UsageDescendant,
) sessionTokenExpectation {
	return sessionTokenExpectation{
		outputTokens:      session.TotalOutputTokens,
		peakContextTokens: session.PeakContextTokens,
	}
}

type combinedUsageRows struct {
	cost               money.Money
	hasComputedCost    bool
	hasReportedCost    bool
	hasCostSettlement  bool
	allPriced          bool
	models             map[string]struct{}
	unpriced           map[string]struct{}
	breakdown          []usagedb.SessionUsageBreakdownEntry
	outputBySession    map[string]int
	usageRowsBySession map[string]struct{}
}

func accumulateCombinedUsageRows(
	ctx context.Context,
	out *usagedb.SessionUsage,
	rootID string,
	rows []activity.UsageRow,
	includeBreakdown bool,
) (combinedUsageRows, error) {
	combined := combinedUsageRows{
		allPriced: true,
		models:    make(map[string]struct{}), unpriced: make(map[string]struct{}),
		breakdown:          make([]usagedb.SessionUsageBreakdownEntry, 0, len(rows)),
		outputBySession:    make(map[string]int),
		usageRowsBySession: make(map[string]struct{}),
	}
	allocated, err := activity.AllocateUsageCostsContext(ctx, rows)
	if err != nil {
		return combinedUsageRows{}, err
	}
	for i, row := range rows {
		if err := ctx.Err(); err != nil {
			return combinedUsageRows{}, err
		}
		allocation := allocated[i]
		if !allocation.Contributes {
			continue
		}
		combined.hasCostSettlement = true
		recordRollupCostSource(allocation.CostSource,
			&combined.hasComputedCost, &combined.hasReportedCost)
		if allocation.Priced {
			combined.cost, err = money.Add(combined.cost, allocation.Cost)
			if err != nil {
				return combinedUsageRows{}, fmt.Errorf(
					"summing session usage with subagents: %w", err)
			}
		} else {
			combined.allPriced = false
			if row.Contributes {
				combined.unpriced[row.Model] = struct{}{}
			}
		}
		if !row.Contributes {
			continue
		}
		combined.usageRowsBySession[usageRowSourceSessionID(row)] = struct{}{}
		combined.outputBySession[row.SessionID] += row.OutputTokens
		combined.models[row.Model] = struct{}{}
		out.BreakdownCount++
		if includeBreakdown {
			combined.breakdown = append(combined.breakdown, usageRowBreakdownEntry(
				row, rootID, out.BreakdownCount, allocation.Cost, allocation.Priced))
		}
	}
	return combined, nil
}

// combinedOutputTokens totals output tokens over the included sessions
// without double-counting a message that appears in more than one
// transcript.
//
// A session's stored total_output_tokens includes output-bearing messages
// even when they lack the raw usage payload required for cost rows. Preserve
// that rowless residual as what the stored total holds beyond the output the
// session's own usage rows already account for, counting usage-row output
// only from the globally deduplicated survivors. Survivors remain a fallback
// for legacy sessions whose stored total is incomplete.
func combinedOutputTokens(
	ctx context.Context,
	rootID string,
	rootStoredOutputTokens int,
	rootDataVersion int,
	descendants []listingdb.UsageDescendant,
	outputBySession map[string]int,
	countedOutputTokensBySession map[string]int,
	rawOutputTokensBySession map[string]int,
) (total int, costCovered bool, err error) {
	costCovered = true
	for _, output := range outputBySession {
		if err := ctx.Err(); err != nil {
			return 0, false, err
		}
		total += output
	}
	addSession := func(id string, stored, dataVersion int) {
		accounted := countedOutputTokensBySession[id]
		if dataVersion < db.ClaudeSplitResponseDataVersion {
			accounted = rawOutputTokensBySession[id]
		}
		residual := stored - accounted
		if residual > 0 {
			total += residual
			costCovered = false
		}
	}
	addSession(rootID, rootStoredOutputTokens, rootDataVersion)
	for _, descendant := range descendants {
		if err := ctx.Err(); err != nil {
			return 0, false, err
		}
		addSession(descendant.ID, descendant.TotalOutputTokens, descendant.DataVersion)
	}
	return total, costCovered, nil
}

func usageRowSourceSessionID(row activity.UsageRow) string {
	if row.SourceSessionID != "" {
		return row.SourceSessionID
	}
	return row.SessionID
}

// combineSubagentUsageFromSessions is the fallback for stores that expose no
// usage-row provider. It merges per-session results instead, which cannot
// dedup rows shared between a parent and a child transcript; every store in
// this repo implements GetSessionUsageRows, so the primary path is what
// production takes.
func combineSubagentUsageFromSessions(
	ctx context.Context,
	store archivedb.Store,
	root *usagedb.SessionUsage,
	descendants []listingdb.UsageDescendant,
	includeBreakdown bool,
	requireComplete bool,
) (*usagedb.SessionUsage, error) {
	out, err := newCombinedSessionUsage(ctx, root, descendants)
	if err != nil {
		return nil, err
	}
	combined := newSessionUsageAccumulator(out, len(root.Breakdown))
	if err := combined.add(ctx, root, ""); err != nil {
		return nil, err
	}
	allSessionsHaveTokens := root.HasTokenData
	allSessionsHaveCost := root.HasCost
	breakdownComplete := !sessionHasPositiveTokens(
		root.TotalOutputTokens, root.PeakContextTokens) || root.BreakdownCount > 0
	for _, descendant := range descendants {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		usage, err := store.GetSessionUsage(
			ctx, descendant.ID, includeBreakdown)
		if err != nil {
			return nil, err
		}
		if usage == nil || !usage.HasTokenData {
			allSessionsHaveTokens = false
		}
		if usage == nil || !usage.HasCost {
			allSessionsHaveCost = false
		}
		if sessionHasPositiveTokens(
			descendant.TotalOutputTokens, descendant.PeakContextTokens,
		) && (usage == nil || usage.BreakdownCount == 0) {
			breakdownComplete = false
		}
		if err := combined.add(ctx, usage, descendant.ID); err != nil {
			return nil, err
		}
	}
	out.Breakdown = combined.breakdown
	out.TokenBreakdownComplete = breakdownComplete
	if requireComplete {
		out.HasTokenData = allSessionsHaveTokens
	}
	out.Models, err = sortedKeys(ctx, combined.models)
	if err != nil {
		return nil, err
	}
	out.HasCost = combined.contributing && combined.allPriced &&
		len(combined.unpriced) == 0 &&
		(!requireComplete || allSessionsHaveCost)
	if out.HasCost {
		out.Cost = combined.cost
		out.CostSource = export.CombinedCostSource(
			combined.hasComputedCost, combined.hasReportedCost)
		out.AICredits = usagedb.AICreditsFromCost(out.Agent, out.Cost)
	}
	out.CostUSD = usagedb.CostUSDFromCost(out.HasCost, out.Cost)
	if len(combined.unpriced) > 0 {
		out.UnpricedModels, err = sortedKeys(ctx, combined.unpriced)
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

func sessionHasPositiveTokens(outputTokens, peakContextTokens int) bool {
	return outputTokens > 0 || peakContextTokens > 0
}

type sessionUsageAccumulator struct {
	out             *usagedb.SessionUsage
	models          map[string]struct{}
	unpriced        map[string]struct{}
	breakdown       []usagedb.SessionUsageBreakdownEntry
	cost            money.Money
	hasComputedCost bool
	hasReportedCost bool
	contributing    bool
	allPriced       bool
}

func newSessionUsageAccumulator(
	out *usagedb.SessionUsage, breakdownSize int,
) *sessionUsageAccumulator {
	return &sessionUsageAccumulator{
		out: out, models: make(map[string]struct{}),
		unpriced: make(map[string]struct{}), allPriced: true,
		breakdown: make([]usagedb.SessionUsageBreakdownEntry, 0, breakdownSize),
	}
}

func (combined *sessionUsageAccumulator) add(
	ctx context.Context, usage *usagedb.SessionUsage, subagentID string,
) error {
	if err := ctx.Err(); err != nil || usage == nil {
		return err
	}
	if usage.HasTokenData && !usage.HasCost {
		combined.allPriced = false
	}
	for _, model := range usage.Models {
		if err := ctx.Err(); err != nil {
			return err
		}
		combined.models[model] = struct{}{}
	}
	for _, model := range usage.UnpricedModels {
		if err := ctx.Err(); err != nil {
			return err
		}
		combined.unpriced[model] = struct{}{}
	}
	if usage.BreakdownCount > 0 {
		combined.contributing = true
		if usage.HasCost {
			cost, err := money.Add(combined.cost, usage.Cost)
			if err != nil {
				return fmt.Errorf("summing subagent session usage: %w", err)
			}
			combined.cost = cost
			recordRollupCostSource(usage.CostSource,
				&combined.hasComputedCost, &combined.hasReportedCost)
		} else {
			combined.allPriced = false
		}
	}
	combined.out.BreakdownCount += usage.BreakdownCount
	for _, entry := range usage.Breakdown {
		if err := ctx.Err(); err != nil {
			return err
		}
		entry.Ordinal = len(combined.breakdown) + 1
		entry.SubagentSessionID = subagentID
		combined.breakdown = append(combined.breakdown, entry)
	}
	return nil
}

// newCombinedSessionUsage seeds the combined result with the root's identity
// and the session-level token aggregates of everything included. Peak context
// is the maximum rather than a sum, because each session's peak is an
// independent high-water mark.
//
// The output-token total here sums stored per-session aggregates, which
// double-counts a message echoed across transcripts. That is the best the
// row-less fallback path can do; combineSubagentUsageFromRows overwrites it
// with a deduplicated total from the rows themselves.
func newCombinedSessionUsage(
	ctx context.Context, root *usagedb.SessionUsage, descendants []listingdb.UsageDescendant,
) (*usagedb.SessionUsage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	out := &usagedb.SessionUsage{
		SessionID:         root.SessionID,
		Agent:             root.Agent,
		Project:           root.Project,
		TotalOutputTokens: root.TotalOutputTokens,
		PeakContextTokens: root.PeakContextTokens,
		HasTokenData:      root.HasTokenData,
		// OpenAI already counts a chat's sub-agents in the root's plan
		// usage, so the root's figures describe the combined result.
		// withDescendantCoverage adds the descendants' capture coverage.
		PlanUsage: root.PlanUsage,
		// The agent's own session total keeps its subagent scope, so it
		// stays the root's figure in the combined result.
		SessionTotal: root.SessionTotal,
	}
	for _, descendant := range descendants {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if descendant.RelationshipType == "subagent" {
			out.SubagentCount++
		}
		out.TotalOutputTokens += descendant.TotalOutputTokens
		if descendant.PeakContextTokens > out.PeakContextTokens {
			out.PeakContextTokens = descendant.PeakContextTokens
		}
		if descendant.HasTotalOutputTokens || descendant.HasPeakContextTokens {
			out.HasTokenData = true
		}
	}
	return out, nil
}

// usageRowBreakdownEntry renders one deduped usage row as a breakdown entry,
// tagging it with its session id when it did not come from the root.
func usageRowBreakdownEntry(
	row activity.UsageRow,
	rootID string,
	ordinal int,
	cost money.Money,
	priced bool,
) usagedb.SessionUsageBreakdownEntry {
	// UsageRow carries the ordinal in its COALESCE(message_ordinal, -1)
	// convention; the breakdown entry uses a pointer with nil for "not
	// tied to a message".
	var messageOrdinal *int
	if row.MessageOrdinal >= 0 {
		v := int(row.MessageOrdinal)
		messageOrdinal = &v
	}
	label := usagedb.SessionUsageBreakdownLabel(messageOrdinal, row.UsageSource)
	entry := usagedb.SessionUsageBreakdownEntry{
		Ordinal:                  ordinal,
		MessageOrdinal:           messageOrdinal,
		Source:                   row.UsageSource,
		Label:                    label,
		Timestamp:                row.Timestamp,
		Model:                    row.Model,
		InputTokens:              row.InputTokens,
		OutputTokens:             row.OutputTokens,
		CacheCreationInputTokens: row.CacheCreationTokens,
		CacheReadInputTokens:     row.CacheReadTokens,
		WebSearchRequests:        row.WebSearchRequests,
		Cost:                     cost,
		HasCost:                  priced,
		RecordedCost:             row.RecordedCost,
		// A recorded cost prices a row only as its reported cost.
		RecordedCostPriced: row.RecordedCost != nil &&
			row.CostSource == export.CostSourceReported,
	}
	sourceSessionID := usageRowSourceSessionID(row)
	if sourceSessionID != rootID {
		entry.SubagentSessionID = sourceSessionID
	}
	return entry
}

// sortedKeys returns the set's keys sorted; never nil, so JSON renders "[]"
// rather than "null" (matching the per-backend session usage paths).
func sortedKeys(
	ctx context.Context, set map[string]struct{},
) ([]string, error) {
	out := make([]string, 0, len(set))
	for key := range set {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		out = append(out, key)
	}
	if err := sortStringsContext(ctx, out); err != nil {
		return nil, err
	}
	return out, nil
}

func sortStringsContext(ctx context.Context, values []string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(values) < 2 {
		return nil
	}
	scratch := make([]string, len(values))
	source, target := values, scratch
	passes := 0
	for width := 1; width < len(values); width *= 2 {
		for left := 0; left < len(values); left += 2 * width {
			if err := ctx.Err(); err != nil {
				return err
			}
			middle := min(left+width, len(values))
			right := min(left+2*width, len(values))
			i, j := left, middle
			for k := left; k < right; k++ {
				if k&255 == 0 {
					if err := ctx.Err(); err != nil {
						return err
					}
				}
				if j >= right || i < middle && source[i] <= source[j] {
					target[k] = source[i]
					i++
				} else {
					target[k] = source[j]
					j++
				}
			}
		}
		source, target = target, source
		passes++
		if width > len(values)/2 {
			break
		}
	}
	if passes%2 != 0 {
		for i := range values {
			if i&255 == 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			values[i] = source[i]
		}
	}
	return ctx.Err()
}
