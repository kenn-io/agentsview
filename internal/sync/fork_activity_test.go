package sync_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/activity"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
)

func forkActivity(t *testing.T, database *db.DB, day string, turns, output int) {
	t.Helper()
	q, err := activity.ResolveQuery(activity.QueryInput{Preset: "day", Date: day, Timezone: "UTC"}, time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC))
	require.NoError(t, err)
	r, err := database.GetActivityReport(t.Context(), db.AnalyticsFilter{Timezone: "UTC"}, q)
	require.NoError(t, err)
	var users, replies int
	for _, b := range r.Buckets {
		users += b.UserMessages
		replies += b.AssistantMessages
	}
	assert.Equal(t, turns, users)
	assert.Equal(t, turns, replies)
	assert.Equal(t, 1, r.Peak.Agents)
	assert.Equal(t, output, r.Totals.OutputTokens)
	if day == "2026-10-14" {
		assert.Equal(t, 1, r.Totals.Sessions)
		assert.Equal(t, float64(2*turns-1), r.Totals.AgentMinutes)
	}
}

func TestCommandCodeForkActivity(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dir := filepath.Join(root, "review")
	require.NoError(t, os.Mkdir(dir, 0700))
	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentCommandCode: {root}}, Machine: "local"})
	t.Cleanup(engine.Close)
	turns := func(day, start, n int) string {
		var body string
		for i := start; i < start+2*n; i++ {
			body += fmt.Sprintf(`{"type":"message","timestamp":"2026-10-%02dT10:%02d:00Z","message":{"role":"%s","content":[{"type":"text","text":"review"}]},"model":"custom","usage":{"inputTokens":1,"outputTokens":100}}`+"\n", day, i, []string{"user", "assistant"}[i%2])
		}
		return body
	}
	copied := turns(14, 0, 6)
	for _, i := range []int{2, 3, 1} {
		id := fmt.Sprintf("00000000-0000-0000-0000-%012d", i)
		path := filepath.Join(dir, id+".jsonl")
		header := fmt.Sprintf(`{"type":"session","version":3,"sessionId":%q,"timestamp":"2026-10-14T09:00:00Z"}`, id)
		body := copied
		if i == 2 {
			header = `{"type":"session","version":3,"parentSession":"00000000-0000-0000-0000-000000000001.jsonl","timestamp":"2026-10-15T09:00:00Z"}`
		}
		if i == 3 {
			require.NoError(t, os.WriteFile(filepath.Join(dir, id+".meta.json"), []byte(`{"parentSessionId":"00000000-0000-0000-0000-000000000001","forkedAt":"2026-10-15T09:00:00Z"}`), 0600))
		}
		if i != 1 {
			body += turns(15, (i-2)*20, 2)
		}
		require.NoError(t, os.WriteFile(path, []byte(header+"\n"+body), 0600))
		engine.SyncPaths([]string{path})
		if i != 1 {
			rows, err := database.GetMessages(t.Context(), "commandcode:"+id, 0, 100, true)
			require.NoError(t, err)
			require.Len(t, rows, 16)
			assert.Equal(t, "review", rows[0].Content)
		}
	}
	forkActivity(t, database, "2026-10-14", 6, 600)
	forkActivity(t, database, "2026-10-15", 4, 400)
}

func TestPiForkActivity(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentPi: {root}}, Machine: "local"})
	t.Cleanup(engine.Close)
	var body, previousPath string
	for i, project := range []string{"reader", "writer"} {
		dir := filepath.Join(root, "--code-"+project+"--")
		require.NoError(t, os.Mkdir(dir, 0700))
		id := []string{"original", "001-review"}[i]
		path := filepath.Join(dir, id+".jsonl")
		header := fmt.Sprintf(`{"type":"session","version":3,"id":%q,"timestamp":"2026-10-%dT09:00:00Z","cwd":"/code/%s","parentSession":%q}`, id, 14+i, project, previousPath)
		for j := 0; j < []int{8, 2}[i]; j++ {
			body += fmt.Sprintf(`{"type":"message","id":"%d-%d","timestamp":"2026-10-%dT10:%02d:00Z","message":{"role":"%s","content":"review","model":"custom","usage":{"input":1,"output":1000,"cost":{"total":0.035}}}}`+"\n", i, j, 14+i, j, []string{"user", "assistant"}[j%2])
		}
		require.NoError(t, os.WriteFile(path, []byte(header+"\n"+body), 0600))
		previousPath = path
		engine.SyncPaths([]string{path})
	}
	forkActivity(t, database, "2026-10-14", 4, 4000)
	for _, f := range []db.UsageFilter{{ExcludeProject: "reader"}, {Project: "writer"}} {
		f.From = "2026-10-14"
		f.To = f.From
		daily, err := database.GetDailyUsage(t.Context(), f)
		require.NoError(t, err)
		assert.Zero(t, daily.Totals.TotalCost.Microdollars)
		top, err := database.GetTopSessionsByCost(t.Context(), f, 10)
		require.NoError(t, err)
		assert.Empty(t, top)
	}
	daily, err := database.GetDailyUsage(t.Context(), db.UsageFilter{From: "2026-10-15", To: "2026-10-15", Project: "writer"})
	require.NoError(t, err)
	assert.EqualValues(t, 35000, daily.Totals.TotalCost.Microdollars)
	assert.Equal(t, 1000, daily.Totals.OutputTokens)

	forkPath := previousPath
	data, err := os.ReadFile(forkPath)
	require.NoError(t, err)
	lines := strings.SplitAfterN(string(data), "\n", 4)
	require.NoError(t, os.WriteFile(forkPath, []byte(strings.Join(lines[:3], "")), 0600))
	engine.SyncPaths([]string{forkPath})
	messages, err := database.GetMessages(t.Context(), "pi:001-review", 0, 20, true)
	require.NoError(t, err)
	assert.Len(t, messages, 10)
}
