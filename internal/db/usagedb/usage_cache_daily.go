package usagedb

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/kept"
	"go.kenn.io/agentsview/internal/money"
)

type usageDailyFactsBucket struct {
	input, output, cacheWrite, cacheRead int
	cost                                 money.Money
}

type usageDailyFactsSessionCost struct {
	estimated     map[UsageCostAllocationKey]money.Money
	authoritative *money.Money
}

// GetDailyUsage serves exact daily usage from timezone rollups. Archive state
// is captured first, missing facts and rollups are built without holding that
// snapshot, and one cache read transaction verifies the installed rows.
func (store *Usage) GetDailyUsage(
	ctx context.Context, filter UsageFilter,
) (DailyUsageResult, error) {
	return store.keptDailyUsage(ctx, filter)
}

func (store *Usage) GetDailyUsageUncached(
	ctx context.Context, filter UsageFilter,
) (DailyUsageResult, error) {
	defer store.HoldUsageRollup()()
	kind := UsageQueryKindToken
	if filter.ActiveSince == "" && filter.Termination == "" {
		kind = usageQueryKindDayTotals
	}
	snapshot, facts, resolver, err := store.queryUsageRollups(
		ctx, filter, kind, true, 0)
	if err != nil {
		return DailyUsageResult{}, err
	}
	// Day totals omit reasoning tokens. They only affect unpriced-model
	// evidence when no other tokens or billed price establish the answer.
	for _, group := range facts.Groups {
		if group.SessionID != usageDayTotalsSessionID || group.hasTokens() || !group.needsComputedPricing() {
			continue
		}
		lookup, err := group.billedPricing(resolver, usagePricingTimestamp(group.PricingTimestamp))
		if err != nil {
			return DailyUsageResult{}, err
		}
		if lookup.OK {
			continue
		}
		snapshot, facts, resolver, err = store.queryUsageRollups(ctx, filter, UsageQueryKindToken, true, 0)
		if err != nil {
			return DailyUsageResult{}, err
		}
		break
	}
	result, err := store.AssembleDailyUsageFacts(ctx, filter, facts, resolver)
	result.CatchingUp = snapshot.catchingUp
	return result, err
}

func (snapshot *usageQuerySnapshot) DropDeleted(
	results map[string]usageFillResult,
) {
	if len(results) == 0 {
		return
	}
	sessions := snapshot.Sessions[:0]
	for _, session := range snapshot.Sessions {
		if !results[session.ID].Deleted {
			sessions = append(sessions, session)
		}
	}
	versions := snapshot.Versions[:0]
	for _, version := range snapshot.Versions {
		if len(versions) < len(sessions) && sessions[len(versions)].ID == version.SessionID {
			versions = append(versions, version)
		} else if results[version.SessionID].Deleted {
			delete(results, version.SessionID)
		}
	}
	snapshot.Sessions = sessions
	snapshot.Versions = versions
}

func (store *Usage) AssembleDailyUsageFacts(
	ctx context.Context, filter UsageFilter, facts usageFactsResult,
	resolver *export.PricingResolver,
) (DailyUsageResult, error) {
	accum := make(map[UsageCostAllocationKey]*usageDailyFactsBucket)
	unpriced := UnpricedUsage{}
	sessionCosts := make(map[string]usageDailyFactsSessionCost)
	projectLabels := make(map[string]struct{})
	useAuthoritative := !filter.HasModelFilter()
	var totalSavings money.Money

	for _, group := range facts.Groups {
		key := UsageCostAllocationKey{
			Date: group.Date, Project: group.Project, Agent: group.Agent,
			Machine: group.Machine, Model: group.Model,
			ProviderID: group.ProviderID,
		}
		// Cursor groups carry no session, so they have no branch to attribute.
		if filter.BranchBreakdowns && group.SessionID != "" {
			key.gitBranch = group.GitBranch
			key.branchAttributed = true
		}
		bucket := accum[key]
		if bucket == nil {
			bucket = &usageDailyFactsBucket{}
			accum[key] = bucket
		}
		bucket.input += int(group.InputTokens)
		bucket.output += int(group.OutputTokens)
		bucket.cacheWrite += int(group.CacheCreationTokens)
		bucket.cacheRead += int(group.CacheReadTokens)

		groupCost := money.Money{Microdollars: group.CostMicrodollars}
		session := sessionCosts[group.SessionID]
		if session.estimated == nil {
			session.estimated = make(map[UsageCostAllocationKey]money.Money)
		}
		var addErr error
		session.estimated[key], addErr = money.Add(session.estimated[key], groupCost)
		if addErr != nil {
			return DailyUsageResult{}, fmt.Errorf(
				"summing daily usage session cost: %w", addErr)
		}
		if useAuthoritative && group.AuthoritativeCostMicrodollars != nil {
			value := money.Money{Microdollars: *group.AuthoritativeCostMicrodollars}
			session.authoritative = &value
		}
		sessionCosts[group.SessionID] = session

		totalSavings, addErr = money.Add(totalSavings,
			money.Money{Microdollars: group.SavingsMicrodollars})
		if addErr != nil {
			return DailyUsageResult{}, fmt.Errorf(
				"summing daily usage cache savings: %w", addErr)
		}
		if group.Project != "" {
			projectLabels[group.Project] = struct{}{}
		}
		missing, err := recordUsageFactsPricing(resolver, group)
		if err != nil {
			return DailyUsageResult{}, fmt.Errorf("recording daily usage pricing: %w", err)
		}
		if missing && group.hasTokens() {
			facts.PairwiseEvidence.AddUnpriced(unpriced, group.SessionID, key.Date, key.Model, key.Project, key.Agent, key.gitBranch, key.branchAttributed)
		}
	}

	sessionIDs := make([]string, 0, len(sessionCosts))
	for sessionID := range sessionCosts {
		sessionIDs = append(sessionIDs, sessionID)
	}
	sort.Strings(sessionIDs)
	for _, sessionID := range sessionIDs {
		session := sessionCosts[sessionID]
		costs := session.estimated
		if session.authoritative != nil {
			delete(unpriced, sessionID)
			costs = AllocateUsageCostByKey(*session.authoritative, session.estimated)
			resolver.RecordUnattributedReported()
		}
		for key, cost := range costs {
			bucket := accum[key]
			if bucket == nil {
				return DailyUsageResult{}, errors.New("daily usage cost has no token bucket")
			}
			var addErr error
			bucket.cost, addErr = money.Add(bucket.cost, cost)
			if addErr != nil {
				return DailyUsageResult{}, fmt.Errorf(
					"summing daily usage cost: %w", addErr)
			}
		}
	}

	daily, totals, err := buildDailyUsageFactsEntries(
		accum, filter.Breakdowns, filter.BranchBreakdowns)
	if err != nil {
		return DailyUsageResult{}, err
	}
	totals.CopilotUnpricedModels = unpriced.CreditModels()
	totals.CacheSavings = totalSavings
	for key, bucket := range accum {
		totals.CopilotAICredits += AICreditsFromCost(key.Agent, bucket.cost)
	}

	var sessionCounts UsageSessionCounts
	if !filter.SkipSessionCounts {
		sessionCounts = usageSessionCounts(facts)
	}
	projects, err := store.usageProjectIdentityMap(ctx, db.SortedKeys(projectLabels))
	if err != nil {
		return DailyUsageResult{}, err
	}
	projectRows := DailyUsageResult{Daily: daily, SessionCounts: sessionCounts}
	namesWithoutPrices := unpriced.Mark(daily)
	SanitizeDailyUsageProjectLabelsWithCatalog(&projectRows, projects)
	pricingBlock, err := resolver.BuildBlock()
	if err != nil {
		return DailyUsageResult{}, fmt.Errorf("building pricing block: %w", err)
	}
	result := DailyUsageResult{
		SchemaVersion:  export.UsageDailySchemaVersion,
		Pricing:        &pricingBlock,
		Projects:       export.ProjectMapForWire(projects),
		Daily:          projectRows.Daily,
		UnpricedModels: namesWithoutPrices,
		Totals:         totals,
		SessionCounts:  projectRows.SessionCounts,
	}
	if filter.PairwiseSides {
		sides := facts.PairwiseEvidence
		if sides == nil {
			sides = NewUsagePairwiseSides()
		}
		for key, bucket := range accum {
			t := UsageTotals{InputTokens: bucket.input, OutputTokens: bucket.output, CacheCreationTokens: bucket.cacheWrite, CacheReadTokens: bucket.cacheRead}
			t.TotalCost = bucket.cost
			sides.AddBucket(key.Model, key.Project, t)
		}
		for _, id := range sessionIDs {
			for key, cost := range sessionCosts[id].estimated {
				sides.AddEstimate(key.Model, cost)
				if id != usageDayTotalsSessionID && id != usageRollupCursorSessionID {
					facts.SideMemberships = append(facts.SideMemberships, usageSideMembership{id, key.Model, key.Project})
				}
			}
		}
		slices.SortFunc(facts.SideMemberships, func(a, b usageSideMembership) int { return strings.Compare(a.SessionID, b.SessionID) })
		for _, member := range facts.SideMemberships {
			sides.AddMembership(member.Model, member.Project, member.SessionID)
		}
		result.Pairwise = sides
		if result.Bytes() > kept.DefaultMaxBytes {
			result.Pairwise = nil
		}
	}
	return result, nil
}

func (group usageFactsGroup) computedRequests() int {
	if group.BandThreshold == nil {
		return group.BaseRequestCount
	}
	return group.ComputedRequestCount
}

func (group usageFactsGroup) needsComputedPricing() bool {
	return group.ComputedAggregateCount != 0 || group.computedRequests() != 0
}

func (group usageFactsGroup) billedPricing(resolver *export.PricingResolver, timestamp time.Time) (export.PricingLookup, error) {
	_, lookup, err := resolver.ResolveBilledAt(group.ProviderID, group.Model, group.PricedModel, timestamp)
	if err != nil {
		return lookup, fmt.Errorf("resolving billed pricing for model %q: %w", group.Model, err)
	}
	return lookup, nil
}

func recordUsageFactsPricing(
	resolver *export.PricingResolver, group usageFactsGroup,
) (bool, error) {
	timestamp := usagePricingTimestamp(group.PricingTimestamp)
	_, baseLookup := resolver.ResolveAt(
		group.Model, group.PricedModel,
		timestamp,
	)
	resolver.RecordResolvedCounts(group.Model, group.PricedModel, baseLookup, group.ReportedCount, 0, 0, nil)
	if !group.needsComputedPricing() {
		return false, nil
	}
	computedLookup, err := group.billedPricing(resolver, timestamp)
	if err != nil {
		return false, err
	}
	resolver.RecordResolvedCounts(group.Model, group.PricedModel, computedLookup, 0, group.computedRequests(), group.ComputedAggregateCount, group.BandThreshold)
	return !computedLookup.OK, nil
}

func buildDailyUsageFactsEntries(
	accum map[UsageCostAllocationKey]*usageDailyFactsBucket,
	breakdowns, branchBreakdowns bool,
) ([]DailyUsageEntry, UsageTotals, error) {
	type dayFacts struct {
		models, projects, agents, machines map[string]usageDailyFactsBucket
		branches                           map[usageDailyBranchKey]usageDailyFactsBucket
	}
	anyBreakdowns := breakdowns || branchBreakdowns
	days := make(map[string]*dayFacts)
	for key, bucket := range accum {
		day := days[key.Date]
		if day == nil {
			day = &dayFacts{models: make(map[string]usageDailyFactsBucket)}
			if anyBreakdowns {
				day.projects = make(map[string]usageDailyFactsBucket)
				day.agents = make(map[string]usageDailyFactsBucket)
				day.machines = make(map[string]usageDailyFactsBucket)
				day.branches = make(map[usageDailyBranchKey]usageDailyFactsBucket)
			}
			days[key.Date] = day
		}
		var err error
		day.models[key.Model], err = addUsageDailyFactsBucket(day.models[key.Model], *bucket)
		if err != nil {
			return nil, UsageTotals{}, err
		}
		if breakdowns {
			day.projects[key.Project], err = addUsageDailyFactsBucket(
				day.projects[key.Project], *bucket)
			if err == nil {
				day.agents[key.Agent], err = addUsageDailyFactsBucket(
					day.agents[key.Agent], *bucket)
			}
			if err == nil {
				day.machines[key.Machine], err = addUsageDailyFactsBucket(
					day.machines[key.Machine], *bucket)
			}
			if err != nil {
				return nil, UsageTotals{}, err
			}
		}
		if branchBreakdowns && key.branchAttributed {
			branch := usageDailyBranchKey{project: key.Project, branch: key.gitBranch}
			day.branches[branch], err = addUsageDailyFactsBucket(
				day.branches[branch], *bucket)
			if err != nil {
				return nil, UsageTotals{}, err
			}
		}
	}

	dates := make([]string, 0, len(days))
	for date := range days {
		dates = append(dates, date)
	}
	sort.Strings(dates)
	daily := make([]DailyUsageEntry, 0, len(dates))
	var totals UsageTotals
	for _, date := range dates {
		day := days[date]
		if day == nil {
			return nil, UsageTotals{}, fmt.Errorf(
				"daily usage date %q has no aggregate", date)
		}
		entry := DailyUsageEntry{Date: date}
		models := sortedUsageDailyBucketNames(day.models)
		entry.ModelsUsed = append([]string(nil), models...)
		for _, model := range models {
			bucket := day.models[model]
			if err := addUsageDailyFactsEntryTotals(&entry, bucket); err != nil {
				return nil, UsageTotals{}, err
			}
			entry.ModelBreakdowns = append(entry.ModelBreakdowns, ModelBreakdown{
				ModelName: model, InputTokens: bucket.input,
				OutputTokens: bucket.output, CacheCreationTokens: bucket.cacheWrite,
				CacheReadTokens: bucket.cacheRead, Cost: bucket.cost,
			})
		}
		if anyBreakdowns {
			entry.ProjectBreakdowns = usageDailyProjectBreakdowns(day.projects)
			entry.AgentBreakdowns = usageDailyAgentBreakdowns(day.agents)
			entry.MachineBreakdowns = usageDailyMachineBreakdowns(day.machines)
			entry.BranchBreakdowns = usageDailyBranchBreakdowns(day.branches)
		}
		var err error
		totals.TotalCost, err = money.Add(totals.TotalCost, entry.TotalCost)
		if err != nil {
			return nil, UsageTotals{}, fmt.Errorf("summing daily usage total: %w", err)
		}
		totals.InputTokens += entry.InputTokens
		totals.OutputTokens += entry.OutputTokens
		totals.CacheCreationTokens += entry.CacheCreationTokens
		totals.CacheReadTokens += entry.CacheReadTokens
		daily = append(daily, entry)
	}
	return daily, totals, nil
}

func addUsageDailyFactsBucket(
	left, right usageDailyFactsBucket,
) (usageDailyFactsBucket, error) {
	left.input += right.input
	left.output += right.output
	left.cacheWrite += right.cacheWrite
	left.cacheRead += right.cacheRead
	var err error
	left.cost, err = money.Add(left.cost, right.cost)
	if err != nil {
		return usageDailyFactsBucket{}, fmt.Errorf("summing daily breakdown cost: %w", err)
	}
	return left, nil
}

func addUsageDailyFactsEntryTotals(
	entry *DailyUsageEntry, bucket usageDailyFactsBucket,
) error {
	entry.InputTokens += bucket.input
	entry.OutputTokens += bucket.output
	entry.CacheCreationTokens += bucket.cacheWrite
	entry.CacheReadTokens += bucket.cacheRead
	var err error
	entry.TotalCost, err = money.Add(entry.TotalCost, bucket.cost)
	if err != nil {
		return fmt.Errorf("summing daily entry cost: %w", err)
	}
	return nil
}

func sortedUsageDailyBucketNames(
	buckets map[string]usageDailyFactsBucket,
) []string {
	names := make([]string, 0, len(buckets))
	for name := range buckets {
		names = append(names, name)
	}
	sort.Slice(names, func(i, j int) bool {
		left, right := buckets[names[i]], buckets[names[j]]
		if left.cost.Microdollars != right.cost.Microdollars {
			return left.cost.Microdollars > right.cost.Microdollars
		}
		return names[i] < names[j]
	})
	return names
}

func usageDailyProjectBreakdowns(
	buckets map[string]usageDailyFactsBucket,
) []ProjectBreakdown {
	result := make([]ProjectBreakdown, 0, len(buckets))
	for name, bucket := range buckets {
		result = append(result, ProjectBreakdown{
			Project: name, InputTokens: bucket.input, OutputTokens: bucket.output,
			CacheCreationTokens: bucket.cacheWrite,
			CacheReadTokens:     bucket.cacheRead, Cost: bucket.cost,
		})
	}
	sort.Slice(result, func(i, j int) bool {
		if result[i].Cost.Microdollars != result[j].Cost.Microdollars {
			return result[i].Cost.Microdollars > result[j].Cost.Microdollars
		}
		return result[i].Project < result[j].Project
	})
	return result
}

func usageDailyAgentBreakdowns(
	buckets map[string]usageDailyFactsBucket,
) []AgentBreakdown {
	result := make([]AgentBreakdown, 0, len(buckets))
	for name, bucket := range buckets {
		result = append(result, AgentBreakdown{
			Agent: name, InputTokens: bucket.input, OutputTokens: bucket.output,
			CacheCreationTokens: bucket.cacheWrite,
			CacheReadTokens:     bucket.cacheRead, Cost: bucket.cost,
		})
	}
	sort.Slice(result, func(i, j int) bool {
		if result[i].Cost.Microdollars != result[j].Cost.Microdollars {
			return result[i].Cost.Microdollars > result[j].Cost.Microdollars
		}
		return result[i].Agent < result[j].Agent
	})
	return result
}

func usageDailyMachineBreakdowns(
	buckets map[string]usageDailyFactsBucket,
) []MachineBreakdown {
	result := make([]MachineBreakdown, 0, len(buckets))
	for name, bucket := range buckets {
		result = append(result, MachineBreakdown{
			MachineName: name, InputTokens: bucket.input,
			OutputTokens: bucket.output, CacheCreationTokens: bucket.cacheWrite,
			CacheReadTokens: bucket.cacheRead, Cost: bucket.cost,
		})
	}
	sort.Slice(result, func(i, j int) bool {
		if result[i].Cost.Microdollars != result[j].Cost.Microdollars {
			return result[i].Cost.Microdollars > result[j].Cost.Microdollars
		}
		return result[i].MachineName < result[j].MachineName
	})
	return result
}

type usageDailyBranchKey struct{ project, branch string }

func usageDailyBranchBreakdowns(
	buckets map[usageDailyBranchKey]usageDailyFactsBucket,
) []BranchBreakdown {
	result := make([]BranchBreakdown, 0, len(buckets))
	for key, bucket := range buckets {
		result = append(result, BranchBreakdown{
			Project: key.project, Branch: key.branch,
			InputTokens: bucket.input, OutputTokens: bucket.output,
			CacheCreationTokens: bucket.cacheWrite,
			CacheReadTokens:     bucket.cacheRead, Cost: bucket.cost,
		})
	}
	SortBranchBreakdowns(result)
	return result
}

func (g usageFactsGroup) hasTokens() bool {
	return HasUsageTokens(g.InputTokens, g.OutputTokens, g.ReasoningTokens, g.CacheCreationTokens, g.CacheReadTokens)
}
