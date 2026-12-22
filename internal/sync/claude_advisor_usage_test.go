package sync_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/money"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
)

func TestClaudeAdvisorUsage(t *testing.T) {
	t.Parallel()
	fixture, err := os.ReadFile("../parser/testdata/data-version-corpus/claude/project/advisor.jsonl")
	require.NoError(t, err)
	const iteration = `{"type":"advisor_message","model":"claude-opus-4-6","input_tokens":500000,"output_tokens":40000}`
	const result = `{"type":"advisor_tool_result","tool_use_id":"srv_review","content":{"type":"advisor_result","text":"Check boundary conditions"}}`
	// Use a date after the historical long-context pricing window.
	base := strings.ReplaceAll(string(fixture), "2026-01-10", "2026-12-10")
	_, reply, _ := strings.Cut(base, "\n")
	split := base + `{"type":"user","uuid":"middle","parentUuid":"reply","timestamp":"2026-12-10T11:00:02Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"other","content":"ok"}]}}` + "\n" + strings.NewReplacer(
		`"uuid":"reply","parentUuid":"prompt"`, `"uuid":"final","parentUuid":"middle"`,
		`11:00:01Z`, `11:00:03Z`,
		`{"type":"server_tool_use","id":"srv_review","name":"advisor","input":{}},`+result, `{"type":"text","text":"Done"}`,
	).Replace(reply)
	for _, tc := range []struct {
		name, body    string
		consultations int
	}{
		{"single", base, 1}, {"split", split, 1}, {"two", strings.Replace(base, iteration, iteration+","+iteration, 1), 2},
		{"duplicate sessions", base, 1}, {"missing request ID", base, 1}, {"append", strings.Replace(base, ","+result, "", 1), 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			root := t.TempDir()
			path := filepath.Join(root, "project", "advisor.jsonl")
			dbtest.WriteTestFile(t, path, []byte(tc.body))
			database := dbtest.OpenTestDB(t)
			require.NoError(t, database.UpsertModelPricingContext(ctx, []db.ModelPricing{
				{ModelPattern: "claude-sonnet-4-6", InputPerMTok: money.MustParseDollars("3"), OutputPerMTok: money.MustParseDollars("15")},
				{ModelPattern: "claude-opus-4-6", InputPerMTok: money.MustParseDollars("5"), OutputPerMTok: money.MustParseDollars("25")},
			}))
			cfg := sync.EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}, DisableFilesystemProjectDiscovery: true}
			engine := sync.NewEngine(ctx, database, cfg)
			t.Cleanup(engine.Close)
			require.Zero(t, engine.SyncAll(ctx, nil).Failed)
			if tc.name == "duplicate sessions" || tc.name == "missing request ID" {
				copyBody := base
				if tc.name == "missing request ID" {
					copyBody = strings.Replace(base, `"requestId":"req_review",`, "", 1)
				}
				dbtest.WriteTestFile(t, filepath.Join(root, "project", "copy.jsonl"), []byte(strings.ReplaceAll(copyBody, `"sessionId":"advisor"`, `"sessionId":"copy"`)))
				require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
			}
			if tc.name == "append" {
				body := tc.body + `{"type":"assistant","uuid":"later","parentUuid":"reply","timestamp":"2026-12-10T11:00:02Z","message":{"id":"next","role":"assistant","content":[` + result + `]}}` + "\n"
				dbtest.WriteTestFile(t, path, []byte(body))
				require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
			}
			usage, err := database.GetSessionUsage(ctx, "advisor", true)
			require.NoError(t, err)
			require.NotNil(t, usage)
			assert.ElementsMatch(t, []string{"claude-sonnet-4-6", "claude-opus-4-6"}, usage.Models)
			assert.Equal(t, 1000, usage.PeakContextTokens)
			assert.Equal(t, 200+40000*tc.consultations, usage.TotalOutputTokens)
			require.NotNil(t, usage.CostUSD)
			assert.InDelta(t, 0.006+3.5*float64(tc.consultations), *usage.CostUSD, 0.000001)
			sess, err := database.GetSession(ctx, "advisor")
			require.NoError(t, err)
			require.NotNil(t, sess)
			assert.Zero(t, sess.CompactionCount)
			stored, err := database.GetAllMessages(ctx, "advisor")
			require.NoError(t, err)
			require.GreaterOrEqual(t, len(stored), 3)
			require.Len(t, stored[1].ToolCalls, 1)
			assert.Equal(t, "Check boundary conditions", stored[1].ToolCalls[0].ResultContent)
			if tc.name == "append" {
				fresh := dbtest.OpenTestDB(t)
				importer := sync.NewEngine(ctx, fresh, cfg)
				t.Cleanup(importer.Close)
				require.Equal(t, 1, importer.SyncAll(ctx, nil).Synced)
				want, err := fresh.GetAllMessages(ctx, "advisor")
				require.NoError(t, err)
				require.Len(t, stored, len(want))
				for i, m := range want {
					assert.Equal(t, m.ToolCalls, stored[i].ToolCalls)
					assert.Equal(t, m.TokenUsage, stored[i].TokenUsage)
				}
			}
			counts, err := database.GetResumeModelCounts(ctx, "advisor")
			require.NoError(t, err)
			require.Len(t, counts, 1)
			assert.Equal(t, "claude-sonnet-4-6", counts[0].Model)
			hits, err := database.SearchContent(ctx, db.ContentSearchFilter{IncludeOneShot: true, Tool: "advisor", Pattern: "boundary conditions", Mode: "substring", Sources: []string{"tool_result"}, Limit: 10})
			require.NoError(t, err)
			require.NotEmpty(t, hits.Matches)
			assert.Equal(t, "tool_result", hits.Matches[0].Location)
			daily, err := database.GetDailyUsage(ctx, db.UsageFilter{From: "2026-12-10", To: "2026-12-10", Timezone: "UTC"})
			require.NoError(t, err)
			executorInput := 1000
			if tc.name == "missing request ID" {
				// Executor usage groups by both message and request ID.
				executorInput *= 2
			}
			assert.Equal(t, executorInput+500000*tc.consultations, daily.Totals.InputTokens)
		})
	}
}

func TestClaudeAdvisorResumeUsageOnly(t *testing.T) {
	t.Parallel()
	local := dbtest.OpenTestDB(t)
	id := dbtest.SeedAdvisorUsage(t, local)
	counts, err := local.GetResumeModelCounts(t.Context(), id)
	require.NoError(t, err)
	assert.Equal(t, []db.ModelCount{{Model: "sonnet", Count: 1}}, counts)
}
