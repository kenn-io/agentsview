package archivedb_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/analyticsdb"
	"go.kenn.io/agentsview/internal/db/annotationdb"
	"go.kenn.io/agentsview/internal/db/listingdb"
	"go.kenn.io/agentsview/internal/db/projectdb"
	"go.kenn.io/agentsview/internal/db/recalldb"
	"go.kenn.io/agentsview/internal/db/searchdb"
	"go.kenn.io/agentsview/internal/db/usagedb"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/money"
)

type storeContractBackend struct {
	name                string
	open                func(t *testing.T) archivedb.Store
	seed                func(t *testing.T, store archivedb.Store) storeContractFixture
	supportsLocalWrites bool
}

type storeContractFixture struct {
	alphaID     string
	betaID      string
	gammaID     string
	oldID       string
	automatedID string
	childID     string
	deletedID   string
}

func storeContractBackends() []storeContractBackend {
	// Read-only backends run equivalent store-contract suites in their own
	// packages.
	return []storeContractBackend{
		{
			name: "sqlite",
			open: func(t *testing.T) archivedb.Store {
				t.Helper()
				return dbtest.OpenTestDB(t)
			},
			seed:                seedStoreContractSQLite,
			supportsLocalWrites: true,
		},
	}
}

func TestStoreContract(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T, store archivedb.Store, fixture storeContractFixture, backend storeContractBackend)
	}{
		{"sessions_cursor_filters_and_dates", contractSessionsCursorFiltersAndDates},
		{"messages_ordering_and_tool_results", contractMessagesOrderingAndToolResults},
		{"search_modes_and_secret_findings", contractSearchModesAndSecretFindings},
		{"stars_and_pins", contractStarsAndPins},
		{"analytics_trends_and_usage", contractAnalyticsTrendsAndUsage},
		{"local_only_methods", contractLocalOnlyMethods},
		{"data_inventory_rules_candidates", contractDataInventoryRulesCandidates},
	}

	for _, backend := range storeContractBackends() {
		t.Run(backend.name, func(t *testing.T) {
			for _, tt := range tests {
				t.Run(tt.name, func(t *testing.T) {
					store := backend.open(t)
					fixture := backend.seed(t, store)
					tt.run(t, store, fixture, backend)
				})
			}
		})
	}
}

func contractSessionsCursorFiltersAndDates(
	t *testing.T,
	store archivedb.Store,
	fixture storeContractFixture,
	_ storeContractBackend,
) {
	t.Helper()

	ctx := t.Context()

	selected, err := store.ListSessions(ctx, db.SessionFilter{
		IDs:             []string{fixture.alphaID, fixture.childID, fixture.automatedID, "missing"},
		IncludeChildren: true, ExcludeAutomated: true, ExcludeOneShot: true,
	})
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{fixture.alphaID, fixture.childID, fixture.automatedID}, sessionIDs(selected.Sessions))
	empty, err := store.ListSessions(ctx, db.SessionFilter{IDs: []string{}})
	require.NoError(t, err)
	assert.Empty(t, empty.Sessions)

	page, err := store.ListSessions(ctx, db.SessionFilter{Limit: 2})
	require.NoError(t, err)
	require.Equal(t, 5, page.Total)
	require.Len(t, page.Sessions, 2)
	require.Equal(t, []string{fixture.gammaID, fixture.automatedID}, sessionIDs(page.Sessions))
	require.NotEmpty(t, page.NextCursor)

	cur, err := store.DecodeCursor(page.NextCursor)
	require.NoError(t, err)
	require.Equal(t, fixture.automatedID, cur.ID)
	require.Equal(t, 5, cur.Total)

	next, err := store.ListSessions(ctx, db.SessionFilter{
		Limit:  2,
		Cursor: page.NextCursor,
	})
	require.NoError(t, err)
	require.Equal(t, 5, next.Total)
	require.Equal(t, []string{fixture.betaID, fixture.alphaID}, sessionIDs(next.Sessions))

	alphaOnly, err := store.ListSessions(ctx, db.SessionFilter{
		Project:     "alpha",
		DateFrom:    "2026-01-10",
		DateTo:      "2026-01-12",
		MinMessages: 3,
	})
	require.NoError(t, err)
	require.Equal(t, []string{fixture.gammaID, fixture.alphaID}, sessionIDs(alphaOnly.Sessions))

	noAutomation, err := store.ListSessions(ctx, db.SessionFilter{
		ExcludeAutomated: true,
		Limit:            10,
	})
	require.NoError(t, err)
	require.NotContains(t, sessionIDs(noAutomation.Sessions), fixture.automatedID)

	withChildren, err := store.ListSessions(ctx, db.SessionFilter{
		Project:         "alpha",
		IncludeChildren: true,
		Limit:           10,
	})
	require.NoError(t, err)
	require.Contains(t, sessionIDs(withChildren.Sessions), fixture.childID)

	children, err := store.GetChildSessions(ctx, fixture.alphaID)
	require.NoError(t, err)
	require.Equal(t, []string{fixture.childID}, sessionIDs(children))

	trashed, err := store.GetSession(ctx, fixture.deletedID)
	require.NoError(t, err)
	require.Nil(t, trashed)

	full, err := store.GetSessionFull(ctx, fixture.deletedID)
	require.NoError(t, err)
	require.NotNil(t, full)
	require.NotNil(t, full.DeletedAt)

	// GetSessionFull returns the visible name on every backend:
	// the user rename when set, else the agent-provided session name.
	named, err := store.GetSessionFull(ctx, fixture.oldID)
	require.NoError(t, err)
	require.NotNil(t, named)
	require.NotNil(t, named.DisplayName)
	require.Equal(t, "Old Contract Name", *named.DisplayName)

	index, err := store.GetSidebarSessionIndex(ctx, db.SessionFilter{
		Project: "alpha",
	})
	require.NoError(t, err)
	require.Contains(t, sidebarSessionIDs(index.Sessions), fixture.childID)

	stats, err := store.GetStats(ctx, false, false)
	require.NoError(t, err)
	require.Equal(t, 5, stats.SessionCount)
	require.Equal(t, 13, stats.MessageCount)
	require.Equal(t, 3, stats.ProjectCount)

	projects, err := store.GetProjects(ctx, false, false)
	require.NoError(t, err)
	require.Equal(t, []string{"alpha", "beta", "review"}, projectNames(projects))

	agents, err := store.GetAgents(ctx, false, false)
	require.NoError(t, err)
	require.Equal(t, []string{"claude", "codex", "roborev"}, agentNames(agents))

	machines, err := store.GetMachines(ctx, false, false)
	require.NoError(t, err)
	require.Equal(t, []string{"linux", "mac"}, machines)
}

func contractMessagesOrderingAndToolResults(
	t *testing.T,
	store archivedb.Store,
	fixture storeContractFixture,
	_ storeContractBackend,
) {
	t.Helper()

	ctx := t.Context()

	asc, err := store.GetMessages(ctx, fixture.alphaID, 1, 3, true)
	require.NoError(t, err)
	require.Equal(t, []int{1, 2, 3}, messageOrdinals(asc))
	require.Len(t, asc[0].ToolCalls, 1)
	require.Equal(t, "search", asc[0].ToolCalls[0].ToolName)
	require.Len(t, asc[0].ToolCalls[0].ResultEvents, 1)
	require.Equal(t, "tool stream found contract parity event", asc[0].ToolCalls[0].ResultEvents[0].Content)

	desc, err := store.GetMessages(ctx, fixture.alphaID, 3, 2, false)
	require.NoError(t, err)
	require.Equal(t, []int{3, 2}, messageOrdinals(desc))

	all, err := store.GetAllMessages(ctx, fixture.alphaID)
	require.NoError(t, err)
	require.Equal(t, []int{0, 1, 2, 3, 4}, messageOrdinals(all))

	modelCounts, err := store.GetResumeModelCounts(ctx, fixture.alphaID)
	require.NoError(t, err)
	require.Equal(t, []db.ModelCount{{
		Model: "claude-sonnet-contract",
		Count: 2,
	}}, modelCounts)

	activity, err := store.GetSessionActivity(ctx, fixture.alphaID)
	require.NoError(t, err)
	require.NotNil(t, activity)
	require.Equal(t, 5, activity.TotalMessages)
	require.NotEmpty(t, activity.Buckets)

	timing, err := store.GetSessionTiming(ctx, fixture.alphaID)
	require.NoError(t, err)
	require.NotNil(t, timing)
}

func contractSearchModesAndSecretFindings(
	t *testing.T,
	store archivedb.Store,
	fixture storeContractFixture,
	_ storeContractBackend,
) {
	t.Helper()

	ctx := t.Context()

	if store.HasFTS(ctx) {
		search, err := store.Search(ctx, db.SearchFilter{
			Query: "lattice",
			Limit: 5,
		})
		require.NoError(t, err)
		require.NotEmpty(t, search.Results)
		require.Equal(t, fixture.alphaID, search.Results[0].SessionID)
		assert.Equal(t, "mac", search.Results[0].Machine)

		nameSearch, err := store.Search(ctx, db.SearchFilter{
			Query: "Old Contract Name",
			Limit: 5,
		})
		require.NoError(t, err)
		require.Equal(t, []string{fixture.oldID}, searchResultIDs(nameSearch.Results))
		assert.Equal(t, "linux", nameSearch.Results[0].Machine)
	}

	substring, err := store.SearchContent(ctx, db.ContentSearchFilter{
		Pattern:        "contract-input",
		Mode:           "substring",
		Sources:        []string{"tool_input"},
		IncludeOneShot: true,
		Limit:          5,
	})
	require.NoError(t, err)
	require.Equal(t, []string{"tool_input"}, contentLocations(substring.Matches))
	assert.Equal(t, "mac", substring.Matches[0].Machine)
	require.NotNil(t, substring.Matches[0].DisplayName)
	assert.Equal(t, "Alpha Lattice parity", *substring.Matches[0].DisplayName)

	regex, err := store.SearchContent(ctx, db.ContentSearchFilter{
		Pattern:        `trend\s+trend`,
		Mode:           "regex",
		Sources:        []string{"messages"},
		IncludeOneShot: true,
		Limit:          5,
	})
	require.NoError(t, err)
	require.Equal(t, []string{fixture.gammaID}, contentSessionIDs(regex.Matches))
	assert.Equal(t, "mac", regex.Matches[0].Machine)
	assert.Nil(t, regex.Matches[0].DisplayName)

	if store.HasFTS(ctx) {
		fts, err := store.SearchContent(ctx, db.ContentSearchFilter{
			Pattern:        "analytics",
			Mode:           "fts",
			Sources:        []string{"messages"},
			IncludeOneShot: true,
			Limit:          5,
		})
		require.NoError(t, err)
		require.Contains(t, contentSessionIDs(fts.Matches), fixture.alphaID)
		for _, match := range fts.Matches {
			if match.SessionID == fixture.alphaID {
				assert.Equal(t, "mac", match.Machine)
				require.NotNil(t, match.DisplayName)
				assert.Equal(t, "Alpha Lattice parity", *match.DisplayName)
			}
		}
	}

	findings, err := store.ListSecretFindings(ctx, annotationdb.SecretFindingFilter{
		Project:       "alpha",
		RulesVersions: []string{"contract-rules-v1"},
		Limit:         10,
	})
	require.NoError(t, err)
	require.Len(t, findings.Findings, 2)
	require.Equal(t, fixture.alphaID, findings.Findings[0].SessionID)

	var messageSecretSource string
	for _, finding := range findings.Findings {
		source, ok, err := store.SecretFindingSource(ctx, finding.SecretFinding)
		require.NoError(t, err)
		require.True(t, ok)
		if finding.LocationKind == "message" {
			messageSecretSource = source
		}
	}
	require.Contains(t, messageSecretSource, "contract secret")

	secretSessions, err := store.ListSessions(ctx, db.SessionFilter{
		HasSecret:            true,
		SecretsRulesVersions: []string{"contract-rules-v1"},
		Limit:                10,
	})
	require.NoError(t, err)
	require.Equal(t, []string{fixture.alphaID}, sessionIDs(secretSessions.Sessions))
}

func contractStarsAndPins(
	t *testing.T,
	store archivedb.Store,
	fixture storeContractFixture,
	backend storeContractBackend,
) {
	t.Helper()

	if !backend.supportsLocalWrites {
		_, err := store.StarSession(t.Context(), fixture.alphaID)
		require.ErrorIs(t, err, db.ErrReadOnly)
		_, err = store.PinMessage(t.Context(), fixture.alphaID, 1, nil)
		require.ErrorIs(t, err, db.ErrReadOnly)
		return
	}

	ctx := t.Context()
	ok, err := store.StarSession(ctx, fixture.alphaID)
	require.NoError(t, err)
	require.True(t, ok)
	require.NoError(t, store.BulkStarSessions(ctx, []string{fixture.gammaID, "missing-session"}))

	stars, err := store.ListStarredSessionIDs(ctx)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{fixture.alphaID, fixture.gammaID}, stars)

	require.NoError(t, store.UnstarSession(ctx, fixture.gammaID))
	stars, err = store.ListStarredSessionIDs(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{fixture.alphaID}, stars)

	msgs, err := store.GetAllMessages(ctx, fixture.alphaID)
	require.NoError(t, err)
	require.Greater(t, len(msgs), 1)
	note := "contract pin"
	pinID, err := store.PinMessage(ctx, fixture.alphaID, msgs[1].ID, &note)
	require.NoError(t, err)
	require.Positive(t, pinID)

	sessionPins, err := store.ListPinnedMessages(ctx, fixture.alphaID, "")
	require.NoError(t, err)
	require.Len(t, sessionPins, 1)
	require.Equal(t, 1, sessionPins[0].Ordinal)
	require.Equal(t, note, *sessionPins[0].Note)

	allPins, err := store.ListPinnedMessages(ctx, "", "alpha")
	require.NoError(t, err)
	require.Len(t, allPins, 1)
	require.Equal(t, fixture.alphaID, allPins[0].SessionID)
	require.NotNil(t, allPins[0].Content)

	require.NoError(t, store.UnpinMessage(ctx, fixture.alphaID, msgs[1].ID))
	sessionPins, err = store.ListPinnedMessages(ctx, fixture.alphaID, "")
	require.NoError(t, err)
	require.Empty(t, sessionPins)
}

func contractAnalyticsTrendsAndUsage(
	t *testing.T,
	store archivedb.Store,
	fixture storeContractFixture,
	_ storeContractBackend,
) {
	t.Helper()

	ctx := t.Context()

	summary, err := store.GetAnalyticsSummary(ctx, db.AnalyticsFilter{
		From:     "2026-01-09",
		To:       "2026-01-12",
		Timezone: "UTC",
	})
	require.NoError(t, err)
	// The subagent child (contract-alpha-child) is now counted in the
	// summary aggregate: +1 claude session, +1 message, +70 output
	// tokens. The fork/automated/deleted rows stay excluded as before.
	require.Equal(t, 6, summary.TotalSessions)
	require.Equal(t, 14, summary.TotalMessages)
	require.Equal(t, 510, summary.TotalOutputTokens)
	require.Equal(t, 5, summary.TokenReportingSessions)
	require.Equal(t, 3, summary.ActiveProjects)
	require.Equal(t, 4, summary.ActiveDays)
	require.Equal(t, 3, summary.Agents["claude"].Sessions)

	noAutomation, err := store.GetAnalyticsSummary(ctx, db.AnalyticsFilter{
		From:             "2026-01-09",
		To:               "2026-01-12",
		ExcludeAutomated: true,
	})
	require.NoError(t, err)
	require.Equal(t, 5, noAutomation.TotalSessions)

	// With one-shot exclusion on (the summary endpoint default), the
	// one-shot subagent child must still be counted (workflow subagents
	// are inherently one-shot) while one-shot root sessions drop. This
	// exercises oneShotExclusionSQL on every backend, including PG.
	//
	// Kept rows: alpha (3 user msgs, 320 tok), gamma (2 user, 60 tok),
	// automated (roborev, kept via is_automated, 0 tok), and the subagent
	// child (1 user, 70 tok, kept via the subagent exemption). Dropped:
	// beta and old (one-shot roots). Exact totals are asserted so a
	// regression that re-excludes the subagent — which would give 3
	// sessions / 380 tokens — fails loudly rather than passing a looser
	// bound that the surviving root sessions already satisfy.
	oneShotExcluded, err := store.GetAnalyticsSummary(ctx, db.AnalyticsFilter{
		From:           "2026-01-09",
		To:             "2026-01-12",
		Timezone:       "UTC",
		ExcludeOneShot: true,
	})
	require.NoError(t, err)
	require.Equal(t, 4, oneShotExcluded.TotalSessions,
		"one-shot roots drop; subagent child stays")
	require.Equal(t, 450, oneShotExcluded.TotalOutputTokens,
		"includes the subagent child's 70 tokens (380 would mean dropped)")
	require.Equal(t, 3, oneShotExcluded.TokenReportingSessions)

	// Distribution surfaces stay root-only: the subagent child must NOT
	// be counted in session-shape, so its short duration cannot skew the
	// distributions. It is one fewer session than the summary aggregate.
	shape, err := store.GetAnalyticsSessionShape(ctx, db.AnalyticsFilter{
		From:     "2026-01-09",
		To:       "2026-01-12",
		Timezone: "UTC",
	})
	require.NoError(t, err)
	require.Equal(t, 5, shape.Count)

	activity, err := store.GetAnalyticsActivity(ctx, db.AnalyticsFilter{
		From:     "2026-01-09",
		To:       "2026-01-12",
		Timezone: "UTC",
	}, "day")
	require.NoError(t, err)
	require.Len(t, activity.Series, 4)

	tools, err := store.GetAnalyticsTools(ctx, db.AnalyticsFilter{
		From: "2026-01-10",
		To:   "2026-01-10",
	})
	require.NoError(t, err)
	require.Equal(t, 1, tools.TotalCalls)
	require.NotEmpty(t, tools.ByCategory)
	require.Equal(t, "search", tools.ByCategory[0].Category)

	skills, err := store.GetAnalyticsSkills(ctx, db.AnalyticsFilter{
		From: "2026-01-10",
		To:   "2026-01-10",
	}, "week")
	require.NoError(t, err)
	require.Equal(t, 1, skills.TotalSkillCalls)
	require.Equal(t, 1, skills.DistinctSkills)
	require.NotEmpty(t, skills.BySkill)
	require.Equal(t, "contract-search", skills.BySkill[0].SkillName)

	trends, err := store.GetTrendsTerms(ctx, db.AnalyticsFilter{
		From:     "2026-01-09",
		To:       "2026-01-12",
		Timezone: "UTC",
	}, []analyticsdb.TrendTermInput{
		{Term: "trend", Variants: []string{"trend"}, Matchers: []string{"trend"}},
	}, "day")
	require.NoError(t, err)
	require.Equal(t, "day", trends.Granularity)
	require.Equal(t, 2, trends.Series[0].Total)
	// Trends is a distribution surface (root-only), so the subagent
	// child's message is not counted here.
	require.Equal(t, 13, trends.MessageCount)

	daily, err := store.GetDailyUsage(ctx, usagedb.UsageFilter{
		From:       "2026-01-10",
		To:         "2026-01-12",
		Timezone:   "UTC",
		Breakdowns: true,
	})
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(daily.Daily), 2)
	require.Equal(t, 315, daily.Totals.InputTokens)
	require.Equal(t, 130, daily.Totals.OutputTokens)
	require.Equal(t, money.MustParseDollars("0.002435"), daily.Totals.TotalCost)

	top, err := store.GetTopSessionsByCost(ctx, usagedb.UsageFilter{
		From: "2026-01-10",
		To:   "2026-01-12",
	}, 3)
	require.NoError(t, err)
	require.NotEmpty(t, top)
	require.Equal(t, fixture.alphaID, top[0].SessionID)

	counts, err := store.GetUsageSessionCounts(ctx, usagedb.UsageFilter{
		From: "2026-01-10",
		To:   "2026-01-12",
	})
	require.NoError(t, err)
	require.Equal(t, 3, counts.Total)
	require.Equal(t, 2, counts.ByProject["alpha"])

	usage, err := store.GetSessionUsage(ctx, fixture.alphaID, true)
	require.NoError(t, err)
	require.NotNil(t, usage)
	require.True(t, usage.HasTokenData)
	require.True(t, usage.HasCost)
	require.Equal(t, []string{"claude-sonnet-contract"}, usage.Models)
	require.Equal(t, money.MustParseDollars("0.002355"), usage.Cost)
	// cost_usd is a deprecated compatibility alias for
	// cost.microdollars/1e6; every backend must report the same value
	// for the same cost (see db.CostUSDFromCost).
	require.NotNil(t, usage.CostUSD)
	assert.InDelta(t,
		float64(usage.Cost.Microdollars)/1e6, *usage.CostUSD, 1e-9)
}

func contractLocalOnlyMethods(
	t *testing.T,
	store archivedb.Store,
	fixture storeContractFixture,
	backend storeContractBackend,
) {
	t.Helper()

	ctx := t.Context()

	if !backend.supportsLocalWrites {
		require.True(t, store.ReadOnly())
		ignoredName := "ignored"
		requireReadOnly(t, store.RenameSession(ctx, fixture.alphaID, &ignoredName))
		requireReadOnly(t, store.SoftDeleteSession(ctx, fixture.alphaID))
		_, err := store.RestoreSession(ctx, fixture.deletedID)
		requireReadOnly(t, err)
		_, err = store.DeleteSessionIfTrashed(ctx, fixture.deletedID)
		requireReadOnly(t, err)
		_, err = store.EmptyTrash(ctx)
		requireReadOnly(t, err)
		_, err = store.InsertInsight(ctx, annotationdb.Insight{})
		requireReadOnly(t, err)
		requireReadOnly(t, store.DeleteInsight(ctx, 1))
		_, err = store.RecordRecallQueryEvent(ctx, recalldb.RecallQueryEvent{
			Surface: recalldb.RecallQuerySurfaceQuery,
		})
		requireReadOnly(t, err)
		return
	}

	require.False(t, store.ReadOnly())
	renamed := "Renamed contract session"
	require.NoError(t, store.RenameSession(ctx, fixture.betaID, &renamed))
	beta, err := store.GetSession(ctx, fixture.betaID)
	require.NoError(t, err)
	require.NotNil(t, beta)
	require.Equal(t, renamed, *beta.DisplayName)

	require.NoError(t, store.SoftDeleteSession(ctx, fixture.betaID))
	beta, err = store.GetSession(ctx, fixture.betaID)
	require.NoError(t, err)
	require.Nil(t, beta)

	trashed, err := store.ListTrashedSessions(ctx)
	require.NoError(t, err)
	require.Contains(t, sessionIDs(trashed), fixture.betaID)

	restored, err := store.RestoreSession(ctx, fixture.betaID)
	require.NoError(t, err)
	require.EqualValues(t, 1, restored)

	deleted, err := store.DeleteSessionIfTrashed(ctx, fixture.deletedID)
	require.NoError(t, err)
	require.EqualValues(t, 1, deleted)

	emptyCount, err := store.EmptyTrash(ctx)
	require.NoError(t, err)
	require.Zero(t, emptyCount)

	insightID, err := store.InsertInsight(ctx, annotationdb.Insight{
		Type:     "contract",
		DateFrom: "2026-01-12",
		DateTo:   "2026-01-12",
		Agent:    "claude",
		Content:  "Backend contract test insight",
	})
	require.NoError(t, err)
	require.Positive(t, insightID)
	insight, err := store.GetInsight(ctx, insightID)
	require.NoError(t, err)
	require.NotNil(t, insight)
	require.Equal(t, "Backend contract test insight", insight.Content)
	list, err := store.ListInsights(ctx, annotationdb.InsightFilter{})
	require.NoError(t, err)
	require.Len(t, list, 1)
	require.NoError(t, store.DeleteInsight(ctx, insightID))
	queryID, err := store.RecordRecallQueryEvent(ctx, recalldb.RecallQueryEvent{
		Query:   "store contract recall query",
		Surface: recalldb.RecallQuerySurfaceQuery,
	})
	require.NoError(t, err)
	require.NotEmpty(t, queryID)
}

// contractDataInventoryRulesCandidates exercises the three Data reads
// (GetProjectInventory, ListProjectRules, ListArchiveWorktreeCandidates)
// through the archivedb.Store interface against the shared contract fixture, which has
// no worktree mapping rules and no session cwds. That keeps rules and
// candidates at their baseline: zero rules, and archive-wide candidates that
// fall back to "unavailable" evidence, grouped only by machine.
func contractDataInventoryRulesCandidates(
	t *testing.T,
	store archivedb.Store,
	_ storeContractFixture,
	_ storeContractBackend,
) {
	t.Helper()

	ctx := t.Context()

	inventory, err := store.GetProjectInventory(ctx, projectdb.ProjectDateFilter{})
	require.NoError(t, err)
	assert.Equal(t, 3, inventory.TotalProjects)
	assert.Equal(t, 6, inventory.TotalSessions,
		"visible sessions include the alpha subagent child, excluding the trashed one")
	assert.Equal(t, 0, inventory.GovernedSessions, "no worktree mapping rules seeded")

	var alphaRow *projectdb.ProjectInventoryRow
	for i := range inventory.Projects {
		if inventory.Projects[i].Label == "alpha" {
			alphaRow = &inventory.Projects[i]
		}
	}
	require.NotNil(t, alphaRow, "alpha project row present")
	assert.Equal(t, 4, alphaRow.Sessions,
		"alpha, gamma, old, and the alpha subagent child")
	assert.Equal(t, 0, alphaRow.EnabledRulesTargeting)

	rules, err := store.ListProjectRules(ctx, "mac")
	require.NoError(t, err)
	assert.Equal(t, "mac", rules.Machine)
	assert.Empty(t, rules.Rules, "no worktree mapping rules seeded")
	assert.Contains(t, rules.Machines, "mac")
	assert.Contains(t, rules.Machines, "linux")

	projects, err := store.BuildProjectIdentityMap(ctx, []string{"alpha"})
	require.NoError(t, err)
	candidates, err := store.ListArchiveWorktreeCandidates(ctx, projectdb.ArchiveWorktreeCandidateRequest{
		ProjectLabel: export.SafeProjectDisplayLabel("alpha"),
		ProjectKey:   projects["alpha"].ProjectKey,
	})
	require.NoError(t, err)
	require.NotEmpty(t, candidates, "cwd-less alpha sessions still form fallback groups")
	totalContributing := 0
	for _, c := range candidates {
		assert.Equal(t, "unavailable", c.EvidenceKind, "no cwd or identity evidence seeded")
		assert.False(t, c.Available)
		totalContributing += c.ContributingSessions
	}
	assert.Equal(t, alphaRow.Sessions, totalContributing,
		"every alpha session lands in exactly one archive-wide candidate group")
}

func TestStoreContractGetUsageMatchingSessionCountCountsCopilotSessionsWithoutUsageRows(
	t *testing.T,
) {
	store := dbtest.OpenTestDB(t)
	seedStoreContractSQLite(t, store)
	ctx := t.Context()

	dbtest.SeedSession(t, store, "contract-copilot-empty", "alpha", func(s *db.Session) {
		ts := "2026-01-12T16:00:00Z"
		s.Agent = "copilot"
		s.StartedAt = &ts
		s.EndedAt = &ts
	})
	dbtest.SeedMessages(t, store, db.Message{
		SessionID:  "contract-copilot-empty",
		Ordinal:    0,
		Role:       "assistant",
		Timestamp:  "2026-01-12T16:00:00Z",
		Model:      "gpt-5.3-codex",
		TokenUsage: nil,
	})

	count, err := store.GetUsageMatchingSessionCount(ctx, usagedb.UsageFilter{
		From:     "2026-01-12",
		To:       "2026-01-12",
		Timezone: "UTC",
		Agent:    "copilot",
	})
	require.NoError(t, err)
	require.Equal(t, 1, count)
}

func TestStoreContractGetUsageMatchingSessionCountCountsCopilotSessionByMessageTimestampOutsideSessionWindow(
	t *testing.T,
) {
	store := dbtest.OpenTestDB(t)
	seedStoreContractSQLite(t, store)
	ctx := t.Context()

	dbtest.SeedSession(t, store, "contract-copilot-late-message", "alpha", func(s *db.Session) {
		ts := "2026-02-08T10:00:00Z"
		s.Agent = "copilot"
		s.StartedAt = &ts
		s.EndedAt = &ts
	})
	dbtest.SeedMessages(t, store, db.Message{
		SessionID:  "contract-copilot-late-message",
		Ordinal:    0,
		Role:       "assistant",
		Timestamp:  "2026-02-10T12:00:00Z",
		Model:      "gpt-5.3-codex",
		TokenUsage: nil,
	})

	dbtest.SeedSession(t, store, "contract-copilot-out-of-range", "alpha", func(s *db.Session) {
		ts := "2026-02-08T10:00:00Z"
		s.Agent = "copilot"
		s.StartedAt = &ts
		s.EndedAt = &ts
	})
	dbtest.SeedMessages(t, store, db.Message{
		SessionID:  "contract-copilot-out-of-range",
		Ordinal:    0,
		Role:       "assistant",
		Timestamp:  "2026-02-08T10:00:00Z",
		Model:      "gpt-5.3-codex",
		TokenUsage: nil,
	})

	count, err := store.GetUsageMatchingSessionCount(ctx, usagedb.UsageFilter{
		From:     "2026-02-10",
		To:       "2026-02-10",
		Timezone: "UTC",
		Agent:    "copilot",
	})
	require.NoError(t, err)
	require.Equal(t, 1, count)
}

func seedStoreContractSQLite(
	t *testing.T,
	store archivedb.Store,
) storeContractFixture {
	t.Helper()

	pricingStore, ok := store.(interface {
		UpsertModelPricing([]db.ModelPricing) error
	})
	require.True(t, ok, "sqlite contract seed requires pricing writer")
	require.NoError(t, pricingStore.UpsertModelPricing([]db.ModelPricing{
		{
			ModelPattern:         "claude-sonnet-contract",
			InputPerMTok:         money.MustParseDollars("3"),
			OutputPerMTok:        money.MustParseDollars("15"),
			CacheCreationPerMTok: money.MustParseDollars("3.75"),
			CacheReadPerMTok:     money.MustParseDollars("0.3"),
		},
		{
			ModelPattern:         "codex-mini-contract",
			InputPerMTok:         money.MustParseDollars("1"),
			OutputPerMTok:        money.MustParseDollars("5"),
			CacheCreationPerMTok: money.MustParseDollars("1"),
			CacheReadPerMTok:     money.MustParseDollars("0.1"),
		},
	}))

	fixture := storeContractFixture{
		alphaID:     "contract-alpha",
		betaID:      "contract-beta",
		gammaID:     "contract-gamma",
		oldID:       "contract-old",
		automatedID: "contract-automated",
		childID:     "contract-alpha-child",
		deletedID:   "contract-deleted",
	}

	alphaSecret := "The contract secret is sk-contract-alpha-123."
	alphaSecretStart := len("The contract secret is ")
	toolInput := `{"query":"contract-input lattice parity secret"}`
	toolSecretStart := len(`{"query":"`)
	callIndex := 0
	alphaHealthScore := 88
	alphaHealthGrade := "A"
	gammaHealthScore := 55
	gammaHealthGrade := "C"

	writes := []db.SessionBatchWrite{
		contractSessionWrite(contractSessionSeed{
			id:           fixture.alphaID,
			project:      "alpha",
			machine:      "mac",
			agent:        "claude",
			firstMessage: "Alpha parity investigation starts with lattice parity keyword.",
			sessionName:  "Alpha Lattice parity",
			startedAt:    "2026-01-10T12:00:00Z",
			endedAt:      "2026-01-10T12:06:00Z",
			userMessages: 3,
			outputTokens: 320,
			peakTokens:   900,
			messages: []db.Message{
				contractMessage(fixture.alphaID, 0, "user", "Alpha parity investigation starts with lattice parity keyword.", "2026-01-10T12:00:00Z"),
				contractMessage(fixture.alphaID, 1, "assistant", "Running contract search for backend parity.", "2026-01-10T12:01:00Z",
					withModel("claude-sonnet-contract"),
					withTokenUsage(`{"input_tokens":200,"output_tokens":60,"cache_creation_input_tokens":0,"cache_read_input_tokens":0}`),
					withToolCall(db.ToolCall{
						ToolName:      "search",
						Category:      "search",
						SkillName:     "contract-search",
						ToolUseID:     "tool-alpha-1",
						InputJSON:     toolInput,
						ResultContent: "legacy result mentions parity",
						ResultEvents: []db.ToolResultEvent{
							{
								Source:    "tool",
								Status:    "complete",
								Content:   "tool stream found contract parity event",
								Timestamp: "2026-01-10T12:01:30Z",
							},
						},
					})),
				contractMessage(fixture.alphaID, 2, "user", "Please add backend contract tests for cursor pagination and stars.", "2026-01-10T12:02:00Z"),
				contractMessage(fixture.alphaID, 3, "assistant", "Implemented analytics summary with usage rollup.", "2026-01-10T12:04:00Z",
					withModel("claude-sonnet-contract"),
					withTokenUsage(`{"input_tokens":100,"output_tokens":30,"cache_creation_input_tokens":0,"cache_read_input_tokens":0}`)),
				contractMessage(fixture.alphaID, 4, "user", alphaSecret, "2026-01-10T12:05:00Z"),
			},
			usageEvents: []db.UsageEvent{
				{
					Source:       "hermes",
					Model:        "claude-sonnet-contract",
					InputTokens:  10,
					OutputTokens: 5,
					OccurredAt:   "2026-01-10T12:05:30Z",
					DedupKey:     "alpha-hermes",
				},
			},
			signals: db.SessionSignalUpdate{
				ToolFailureSignalCount: 1,
				ToolRetryCount:         1,
				Outcome:                "success",
				OutcomeConfidence:      "high",
				EndedWithRole:          "user",
				HealthScore:            &alphaHealthScore,
				HealthGrade:            &alphaHealthGrade,
				HasToolCalls:           true,
				HasContextData:         true,
				SecretLeakCount:        2,
				SecretsRulesVersion:    "contract-rules-v1",
			},
			findings: []db.SecretFinding{
				{
					SessionID:      fixture.alphaID,
					RuleName:       "contract_secret",
					Confidence:     "definite",
					LocationKind:   "message",
					MessageOrdinal: 4,
					MatchStart:     alphaSecretStart,
					MatchEnd:       alphaSecretStart + len("sk-contract-alpha-123"),
					MatchIndex:     0,
					RedactedMatch:  "sk-contract-alpha-...",
					RulesVersion:   "contract-rules-v1",
				},
				{
					SessionID:      fixture.alphaID,
					RuleName:       "contract_secret",
					Confidence:     "candidate",
					LocationKind:   "tool_input",
					MessageOrdinal: 1,
					CallIndex:      &callIndex,
					MatchStart:     toolSecretStart,
					MatchEnd:       toolSecretStart + len("contract-input"),
					MatchIndex:     1,
					RedactedMatch:  "contract-input...",
					RulesVersion:   "contract-rules-v1",
				},
			},
		}),
		contractSessionWrite(contractSessionSeed{
			id:           fixture.betaID,
			project:      "beta",
			machine:      "linux",
			agent:        "codex",
			firstMessage: "Beta recency search target.",
			startedAt:    "2026-01-11T09:00:00Z",
			endedAt:      "2026-01-11T09:05:00Z",
			userMessages: 1,
			outputTokens: 40,
			peakTokens:   120,
			messages: []db.Message{
				contractMessage(fixture.betaID, 0, "user", "Beta recency search target.", "2026-01-11T09:00:00Z"),
				contractMessage(fixture.betaID, 1, "assistant", "One-shot beta answer.", "2026-01-11T09:01:00Z",
					withModel("codex-mini-contract"),
					withTokenUsage(`{"input_tokens":5,"output_tokens":5}`)),
			},
		}),
		contractSessionWrite(contractSessionSeed{
			id:           fixture.gammaID,
			project:      "alpha",
			machine:      "mac",
			agent:        "codex",
			firstMessage: "Gamma trend request.",
			startedAt:    "2026-01-12T10:00:00Z",
			endedAt:      "2026-01-12T10:10:00Z",
			userMessages: 2,
			outputTokens: 60,
			peakTokens:   300,
			messages: []db.Message{
				contractMessage(fixture.gammaID, 0, "user", "Gamma regex target mentions trend trend.", "2026-01-12T10:00:00Z"),
				contractMessage(fixture.gammaID, 1, "assistant", "Gamma answer uses codex usage.", "2026-01-12T10:02:00Z",
					withModel("codex-mini-contract"),
					withTokenUsage(`{"input_tokens":0,"output_tokens":0}`)),
				contractMessage(fixture.gammaID, 2, "user", "Another gamma request.", "2026-01-12T10:03:00Z"),
			},
			usageEvents: []db.UsageEvent{
				{
					Source:       "hermes",
					Model:        "codex-mini-contract",
					InputTokens:  0,
					OutputTokens: 30,
					Cost:         dbtest.Ptr(money.MustParseDollars("0.00005")),
					CostStatus:   "reported",
					CostSource:   "fixture",
					OccurredAt:   "2026-01-12T10:04:00Z",
					DedupKey:     "gamma-hermes",
				},
			},
			signals: db.SessionSignalUpdate{
				Outcome:           "failed",
				OutcomeConfidence: "medium",
				EndedWithRole:     "user",
				HealthScore:       &gammaHealthScore,
				HealthGrade:       &gammaHealthGrade,
			},
		}),
		contractSessionWrite(contractSessionSeed{
			id:           fixture.automatedID,
			project:      "review",
			machine:      "mac",
			agent:        "roborev",
			firstMessage: "You are a code reviewer. Review the code changes introduced by commit abc123.",
			startedAt:    "2026-01-11T13:00:00Z",
			endedAt:      "2026-01-11T13:01:00Z",
			userMessages: 1,
			messages: []db.Message{
				contractMessage(fixture.automatedID, 0, "user", "You are a code reviewer. Review the code changes introduced by commit abc123.", "2026-01-11T13:00:00Z"),
			},
		}),
		contractSessionWrite(contractSessionSeed{
			id:           fixture.oldID,
			project:      "alpha",
			machine:      "linux",
			agent:        "claude",
			firstMessage: "Old contract first message.",
			sessionName:  "Old Contract Name",
			startedAt:    "2026-01-09T08:00:00Z",
			endedAt:      "2026-01-09T08:03:00Z",
			userMessages: 1,
			outputTokens: 20,
			peakTokens:   100,
			messages: []db.Message{
				contractMessage(fixture.oldID, 0, "user", "Old contract first message.", "2026-01-09T08:00:00Z"),
				contractMessage(fixture.oldID, 1, "assistant", "Old contract answer.", "2026-01-09T08:01:00Z",
					withModel("claude-sonnet-contract"),
					withTokenUsage(`{"input_tokens":0,"output_tokens":0}`)),
			},
		}),
		contractSessionWrite(contractSessionSeed{
			id:           fixture.childID,
			project:      "alpha",
			machine:      "mac",
			agent:        "claude",
			firstMessage: "Child session spawned from alpha.",
			startedAt:    "2026-01-10T12:02:30Z",
			endedAt:      "2026-01-10T12:03:00Z",
			userMessages: 1,
			outputTokens: 70,
			parentID:     fixture.alphaID,
			relationship: "subagent",
			messages: []db.Message{
				contractMessage(fixture.childID, 0, "assistant", "Child subagent result.", "2026-01-10T12:02:30Z"),
			},
		}),
		contractSessionWrite(contractSessionSeed{
			id:           fixture.deletedID,
			project:      "alpha",
			machine:      "mac",
			agent:        "claude",
			firstMessage: "Deleted session should stay hidden.",
			startedAt:    "2026-01-12T15:00:00Z",
			endedAt:      "2026-01-12T15:01:00Z",
			userMessages: 1,
			messages: []db.Message{
				contractMessage(fixture.deletedID, 0, "user", "Deleted session should stay hidden.", "2026-01-12T15:00:00Z"),
			},
		}),
	}

	result, err := store.WriteSessionBatchAtomic(t.Context(), writes)
	require.NoError(t, err)
	require.Equal(t, len(writes), result.WrittenSessions)
	require.NoError(t, store.SoftDeleteSession(t.Context(), fixture.deletedID))
	return fixture
}

type contractSessionSeed struct {
	id           string
	project      string
	machine      string
	agent        string
	firstMessage string
	sessionName  string
	startedAt    string
	endedAt      string
	userMessages int
	outputTokens int
	peakTokens   int
	parentID     string
	relationship string
	messages     []db.Message
	usageEvents  []db.UsageEvent
	signals      db.SessionSignalUpdate
	findings     []db.SecretFinding
}

func contractSessionWrite(seed contractSessionSeed) db.SessionBatchWrite {
	relationship := seed.relationship
	if relationship == "" {
		relationship = "root"
	}
	session := db.Session{
		ID:                   seed.id,
		Project:              seed.project,
		Machine:              seed.machine,
		Agent:                seed.agent,
		FirstMessage:         &seed.firstMessage,
		StartedAt:            &seed.startedAt,
		EndedAt:              &seed.endedAt,
		MessageCount:         len(seed.messages),
		UserMessageCount:     seed.userMessages,
		RelationshipType:     relationship,
		TotalOutputTokens:    seed.outputTokens,
		PeakContextTokens:    seed.peakTokens,
		HasTotalOutputTokens: seed.outputTokens > 0,
		HasPeakContextTokens: seed.peakTokens > 0,
	}
	if seed.sessionName != "" {
		session.SessionName = &seed.sessionName
	}
	if seed.parentID != "" {
		session.ParentSessionID = &seed.parentID
	}
	return db.SessionBatchWrite{
		Session:         session,
		Messages:        seed.messages,
		UsageEvents:     seed.usageEvents,
		Signals:         seed.signals,
		Findings:        seed.findings,
		DataVersion:     1,
		ReplaceMessages: true,
	}
}

type messageOption func(*db.Message)

func contractMessage(
	sessionID string,
	ordinal int,
	role string,
	content string,
	timestamp string,
	opts ...messageOption,
) db.Message {
	msg := db.Message{
		SessionID:     sessionID,
		Ordinal:       ordinal,
		Role:          role,
		Content:       content,
		Timestamp:     timestamp,
		ContentLength: len(content),
	}
	for _, opt := range opts {
		opt(&msg)
	}
	return msg
}

func withModel(model string) messageOption {
	return func(msg *db.Message) {
		msg.Model = model
	}
}

func withTokenUsage(raw string) messageOption {
	return func(msg *db.Message) {
		msg.TokenUsage = []byte(raw)
	}
}

func withToolCall(call db.ToolCall) messageOption {
	return func(msg *db.Message) {
		msg.HasToolUse = true
		msg.ToolCalls = append(msg.ToolCalls, call)
	}
}

func sessionIDs(sessions []db.Session) []string {
	ids := make([]string, len(sessions))
	for i, session := range sessions {
		ids[i] = session.ID
	}
	return ids
}

func sidebarSessionIDs(sessions []listingdb.SidebarSessionIndexRow) []string {
	ids := make([]string, len(sessions))
	for i, session := range sessions {
		ids[i] = session.ID
	}
	return ids
}

func messageOrdinals(messages []db.Message) []int {
	ordinals := make([]int, len(messages))
	for i, msg := range messages {
		ordinals[i] = msg.Ordinal
	}
	return ordinals
}

func searchResultIDs(results []searchdb.SearchResult) []string {
	ids := make([]string, len(results))
	for i, result := range results {
		ids[i] = result.SessionID
	}
	return ids
}

func contentSessionIDs(matches []db.ContentMatch) []string {
	ids := make([]string, len(matches))
	for i, match := range matches {
		ids[i] = match.SessionID
	}
	return ids
}

func contentLocations(matches []db.ContentMatch) []string {
	locations := make([]string, len(matches))
	for i, match := range matches {
		locations[i] = match.Location
	}
	return locations
}

func projectNames(projects []listingdb.ProjectInfo) []string {
	names := make([]string, len(projects))
	for i, project := range projects {
		names[i] = project.Name
	}
	return names
}

func agentNames(agents []listingdb.AgentInfo) []string {
	names := make([]string, len(agents))
	for i, agent := range agents {
		names[i] = agent.Name
	}
	return names
}

func requireReadOnly(t *testing.T, err error) {
	t.Helper()
	require.Error(t, err)
	require.ErrorIs(t, err, db.ErrReadOnly, "expected db.ErrReadOnly, got %v", err)
}
