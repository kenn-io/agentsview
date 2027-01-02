package service

import (
	"context"
	"fmt"

	"go.kenn.io/agentsview/internal/activity"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/listingdb"
	"go.kenn.io/agentsview/internal/db/usagedb"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/money"
	"golang.org/x/sync/errgroup"
)

type sessionUsageRowsProvider interface {
	GetSessionUsageRows(
		context.Context, []string,
	) (*activity.SessionUsageRows, error)
}

// SessionUsageRollup combines a root session's usage with explicit subagent
// descendants and their forks. SubagentCount counts only explicit subagents,
// including subagents without usage rows.
type SessionUsageRollup struct {
	Usage         *usagedb.SessionUsage
	Cost          money.Money
	HasCost       bool
	CostSource    export.CostSource
	SubagentCount int
}

// GetSessionUsageRollup returns the root usage and the complete priced cost of
// every reachable subagent plus forks created inside a subagent subtree.
func GetSessionUsageRollup(
	ctx context.Context, store archivedb.Store, rootID string, includeBreakdown bool,
) (*SessionUsageRollup, error) {
	root, descendants, err := rollupRootAndDescendants(ctx, store, rootID, includeBreakdown)
	if err != nil || root == nil {
		return nil, err
	}
	out := &SessionUsageRollup{
		Usage:         root,
		SubagentCount: explicitSubagentCount(descendants),
	}
	usageIDs := sessionUsageIDs(rootID, descendants)

	subagentContributing := false
	allPriced := true
	var totalCost money.Money
	var hasComputedCost, hasReportedCost bool
	if provider, ok := store.(sessionUsageRowsProvider); ok {
		read := provider.GetSessionUsageRows
		if costs, ok := store.(interface {
			GetSessionUsageCostRows(context.Context, []string) (*activity.SessionUsageRows, error)
		}); ok {
			read = costs.GetSessionUsageCostRows
		}
		rowSet, err := read(ctx, usageIDs)
		if err != nil {
			return nil, err
		}
		if rowSet != nil {
			rows := rowSet.Rows
			allocated, err := activity.AllocateUsageCostsContext(ctx, rows)
			if err != nil {
				return nil, err
			}
			for i, row := range rows {
				cost := allocated[i]
				if !cost.Contributes {
					continue
				}
				if usageRowSourceSessionID(row) != rootID {
					subagentContributing = true
				}
				if !cost.Priced {
					allPriced = false
					continue
				}
				totalCost, err = money.Add(totalCost, cost.Cost)
				if err != nil {
					return nil, fmt.Errorf("summing session usage rollup: %w", err)
				}
				recordRollupCostSource(
					cost.CostSource, &hasComputedCost, &hasReportedCost)
			}
		} else {
			subagentContributing, totalCost, allPriced,
				hasComputedCost, hasReportedCost, err = sumRollupUsageFallback(ctx, store, root, usageIDs)
			if err != nil {
				return nil, err
			}
		}
	} else {
		subagentContributing, totalCost, allPriced,
			hasComputedCost, hasReportedCost, err = sumRollupUsageFallback(ctx, store, root, usageIDs)
		if err != nil {
			return nil, err
		}
	}
	out.HasCost = subagentContributing && allPriced
	if out.HasCost {
		out.Cost = totalCost
		out.CostSource = export.CombinedCostSource(
			hasComputedCost, hasReportedCost)
	}
	return out, nil
}

// rollupRootAndDescendants reads the root's usage and its delegated
// descendants. The walk needs only rootID, so on a networked store it runs
// while the root's usage loads. A missing or failed root cancels the walk
// and wins over its result.
func rollupRootAndDescendants(
	ctx context.Context, store archivedb.Store, rootID string, includeBreakdown bool,
) (*usagedb.SessionUsage, []listingdb.UsageDescendant, error) {
	if !readsOverlap(store) {
		root, err := store.GetSessionUsage(ctx, rootID, includeBreakdown)
		if err != nil || root == nil {
			return nil, nil, err
		}
		descendants, err := delegatedUsageDescendants(ctx, store, rootID)
		if err != nil {
			return nil, nil, err
		}
		return root, descendants, nil
	}
	walkCtx, cancelWalk := context.WithCancel(ctx)
	defer cancelWalk()
	var descendants []listingdb.UsageDescendant
	var walkErr error
	walkDone := make(chan struct{})
	go func() {
		defer close(walkDone)
		descendants, walkErr = delegatedUsageDescendants(walkCtx, store, rootID)
	}()
	root, err := store.GetSessionUsage(ctx, rootID, includeBreakdown)
	if err != nil || root == nil {
		cancelWalk()
		<-walkDone
		return nil, nil, err
	}
	<-walkDone
	if walkErr != nil {
		return nil, nil, walkErr
	}
	return root, descendants, nil
}

// delegatedDescendants walks the session graph breadth-first from rootID and
// returns every reachable subagent plus forks created inside a subagent
// subtree, in discovery order. Traversal descends through every relationship
// so a subagent nested under a root-level fork or continuation is still found.
// The path state distinguishes root-level forks, which are traversed but not
// included, from forks that belong to delegated work.
func delegatedDescendants(
	ctx context.Context, store archivedb.Store, rootID string,
) ([]db.Session, error) {
	return delegatedDescendantsFrom(ctx, store, rootID, false)
}

// delegatedUsageDescendants returns the same breadth-first descendant set as
// delegatedDescendants using the lightweight usage projection. Stores that
// implement db.BatchChildUsageStore load each BFS level in a single batched
// query instead of one query per parent session.
func delegatedUsageDescendants(
	ctx context.Context, store archivedb.Store, rootID string,
) ([]listingdb.UsageDescendant, error) {
	return delegatedUsageDescendantsFrom(ctx, store, rootID, false)
}

// descendantWalkConcurrency bounds the child-session reads one level of the
// descendant walk starts at once when the store does not support batching.
const descendantWalkConcurrency = 8

func delegatedUsageDescendantsFrom(
	ctx context.Context, store archivedb.Store, rootID string, rootDelegated bool,
) ([]listingdb.UsageDescendant, error) {
	if batchStore, ok := store.(archivedb.BatchChildUsageStore); ok {
		return walkDelegatedDescendants(
			ctx, rootID, rootDelegated,
			batchStore.GetChildSessionsForUsage,
			func(child listingdb.UsageDescendant) (string, string) {
				return child.ID, child.RelationshipType
			},
		)
	}
	sessions, err := delegatedDescendantsFrom(ctx, store, rootID, rootDelegated)
	if err != nil {
		return nil, err
	}
	return usageDescendantsFromSessions(sessions), nil
}

func delegatedDescendantsFrom(
	ctx context.Context, store archivedb.Store, rootID string, rootDelegated bool,
) ([]db.Session, error) {
	return walkDelegatedDescendants(
		ctx, rootID, rootDelegated,
		func(levelCtx context.Context, parentIDs []string) (map[string][]db.Session, error) {
			return fetchChildSessionsPerParent(levelCtx, store, parentIDs)
		},
		func(child db.Session) (string, string) {
			return child.ID, child.RelationshipType
		},
	)
}

func fetchChildSessionsPerParent(
	ctx context.Context, store archivedb.Store, parentIDs []string,
) (map[string][]db.Session, error) {
	// Sessions on one level do not depend on each other, so a networked
	// store loads their children concurrently. Results are keyed by parent ID
	// and applied in level order, which keeps breadth-first discovery order.
	results := make([][]db.Session, len(parentIDs))
	group, groupCtx := errgroup.WithContext(ctx)
	if readsOverlap(store) {
		group.SetLimit(descendantWalkConcurrency)
	} else {
		group.SetLimit(1)
	}
	for i, parentID := range parentIDs {
		group.Go(func() error {
			var err error
			results[i], err = store.GetChildSessions(groupCtx, parentID)
			return err
		})
	}
	if err := group.Wait(); err != nil {
		return nil, err
	}
	byParent := make(map[string][]db.Session, len(parentIDs))
	for i, parentID := range parentIDs {
		byParent[parentID] = results[i]
	}
	return byParent, nil
}

func walkDelegatedDescendants[T any](
	ctx context.Context,
	rootID string,
	rootDelegated bool,
	fetchLevel func(ctx context.Context, parentIDs []string) (map[string][]T, error),
	identity func(T) (id, relationshipType string),
) ([]T, error) {
	type walkState struct {
		id        string
		delegated bool
	}
	visited := map[walkState]struct{}{
		{id: rootID, delegated: rootDelegated}: {},
	}
	included := make(map[string]struct{})
	level := []walkState{{id: rootID, delegated: rootDelegated}}
	var out []T
	for len(level) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		parentIDs := make([]string, 0, len(level))
		seenParent := make(map[string]struct{}, len(level))
		for _, parent := range level {
			if _, ok := seenParent[parent.id]; ok {
				continue
			}
			seenParent[parent.id] = struct{}{}
			parentIDs = append(parentIDs, parent.id)
		}
		childrenByParent, err := fetchLevel(ctx, parentIDs)
		if err != nil {
			return nil, err
		}
		var next []walkState
		for _, parent := range level {
			for _, child := range childrenByParent[parent.id] {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				childID, relType := identity(child)
				if childID == rootID {
					continue
				}
				childDelegated := parent.delegated || relType == "subagent"
				include := relType == "subagent" ||
					(parent.delegated && relType == "fork")
				if include {
					if _, ok := included[childID]; !ok {
						included[childID] = struct{}{}
						out = append(out, child)
					}
				}
				state := walkState{id: childID, delegated: childDelegated}
				if _, ok := visited[state]; ok {
					continue
				}
				visited[state] = struct{}{}
				next = append(next, state)
			}
		}
		level = next
	}
	return out, nil
}

func usageDescendantsFromSessions(sessions []db.Session) []listingdb.UsageDescendant {
	if len(sessions) == 0 {
		return nil
	}
	out := make([]listingdb.UsageDescendant, len(sessions))
	for i, s := range sessions {
		var parentID string
		if s.ParentSessionID != nil {
			parentID = *s.ParentSessionID
		}
		out[i] = listingdb.UsageDescendant{
			ID:                   s.ID,
			ParentSessionID:      parentID,
			RelationshipType:     s.RelationshipType,
			Agent:                s.Agent,
			UserMessageCount:     s.UserMessageCount,
			TotalOutputTokens:    s.TotalOutputTokens,
			PeakContextTokens:    s.PeakContextTokens,
			HasTotalOutputTokens: s.HasTotalOutputTokens,
			HasPeakContextTokens: s.HasPeakContextTokens,
			DataVersion:          s.DataVersion,
		}
	}
	return out
}

// DelegatedUsageSessions returns the canonical session set included by the
// session-usage subagent rollup. The root itself is not returned.
func DelegatedUsageSessions(
	ctx context.Context, store archivedb.Store, rootID string,
) ([]db.Session, error) {
	return delegatedDescendants(ctx, store, rootID)
}

func explicitSubagentCount(descendants []listingdb.UsageDescendant) int {
	count := 0
	for _, descendant := range descendants {
		if descendant.RelationshipType == "subagent" {
			count++
		}
	}
	return count
}

// sessionUsageIDs returns rootID followed by each descendant's id, the
// order GetSessionUsageRows uses to break ties between rows sharing a
// timestamp.
func sessionUsageIDs(rootID string, descendants []listingdb.UsageDescendant) []string {
	ids := make([]string, 0, len(descendants)+1)
	ids = append(ids, rootID)
	for _, d := range descendants {
		ids = append(ids, d.ID)
	}
	return ids
}

func sumRollupUsageFallback(
	ctx context.Context,
	store archivedb.Store,
	root *usagedb.SessionUsage,
	usageIDs []string,
) (subagentContributing bool, totalCost money.Money, allPriced,
	hasComputedCost, hasReportedCost bool, err error,
) {
	allPriced = true
	if root.BreakdownCount > 0 && !root.HasCost {
		allPriced = false
	}
	if root.HasCost {
		recordRollupCostSource(
			root.CostSource, &hasComputedCost, &hasReportedCost)
	}
	for _, id := range usageIDs[1:] {
		usage, getErr := store.GetSessionUsage(ctx, id, false)
		if getErr != nil {
			return false, money.Money{}, false, false, false, getErr
		}
		if usage == nil || usage.BreakdownCount == 0 {
			continue
		}
		subagentContributing = true
		if usage.HasCost {
			totalCost, err = money.Add(totalCost, usage.Cost)
			if err != nil {
				return false, money.Money{}, false, false, false,
					fmt.Errorf("summing subagent usage rollup: %w", err)
			}
			recordRollupCostSource(
				usage.CostSource, &hasComputedCost, &hasReportedCost)
		} else {
			allPriced = false
		}
	}
	totalCost, err = money.Add(totalCost, root.Cost)
	if err != nil {
		return false, money.Money{}, false, false, false,
			fmt.Errorf("summing root usage rollup: %w", err)
	}
	return subagentContributing, totalCost, allPriced,
		hasComputedCost, hasReportedCost, nil
}

func recordRollupCostSource(
	source export.CostSource, hasComputed, hasReported *bool,
) {
	switch source {
	case export.CostSourceComputed:
		*hasComputed = true
	case export.CostSourceReported:
		*hasReported = true
	case export.CostSourceMixed:
		*hasComputed = true
		*hasReported = true
	}
}
