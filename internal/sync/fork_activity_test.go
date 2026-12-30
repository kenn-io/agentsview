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
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/usagedb"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
)

func forkActivity(t *testing.T, database *archivedb.DB, day string, turns, output int) {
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
		assert.InDelta(t, float64(2*turns-1), r.Totals.AgentMinutes, 1e-9)
	}
}

func TestCommandCodeForkActivity(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dir := filepath.Join(root, "review")
	require.NoError(t, os.Mkdir(dir, 0o700))
	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentCommandCode: {root}}, Machine: "local"})
	t.Cleanup(engine.Close)
	turn := func(day int) string {
		var body strings.Builder
		for i, role := range []string{"user", "assistant"} {
			fmt.Fprintf(&body, `{"type":"message","timestamp":"2026-10-%02dT10:%02d:00Z","message":{"role":"%s","content":[{"type":"text","text":"review"}]},"model":"custom","usage":{"inputTokens":1,"outputTokens":100}}`+"\n", day, i, role)
		}
		return body.String()
	}
	copied := turn(14)
	for _, i := range []int{2, 1} {
		id := fmt.Sprintf("00000000-0000-0000-0000-%012d", i)
		path := filepath.Join(dir, id+".jsonl")
		header := fmt.Sprintf(`{"type":"session","version":3,"sessionId":%q,"timestamp":"2026-10-14T09:00:00Z"}`, id)
		body := copied
		if i == 2 {
			header = `{"type":"session","version":3,"parentSession":"00000000-0000-0000-0000-000000000001.jsonl","timestamp":"2026-10-15T09:00:00Z"}`
			body += turn(15)
		}
		require.NoError(t, os.WriteFile(path, []byte(header+"\n"+body), 0o600))
		engine.SyncPaths([]string{path})
		if i != 1 {
			rows, err := database.GetMessages(t.Context(), "commandcode:"+id, 0, 100, true)
			require.NoError(t, err)
			require.Len(t, rows, 4)
			assert.Equal(t, "review", rows[0].Content)
		}
	}
	forkActivity(t, database, "2026-10-14", 1, 100)
	forkActivity(t, database, "2026-10-15", 1, 100)
}

func TestPiForkActivity(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentPi: {root}}, Machine: "local"})
	t.Cleanup(engine.Close)
	var body strings.Builder
	var previousPath string
	for i, project := range []string{"reader", "writer"} {
		dir := filepath.Join(root, "--code-"+project+"--")
		require.NoError(t, os.Mkdir(dir, 0o700))
		id := []string{"original", "001-review"}[i]
		path := filepath.Join(dir, id+".jsonl")
		header := fmt.Sprintf(`{"type":"session","version":3,"id":%q,"timestamp":"2026-10-%dT09:00:00Z","cwd":"/code/%s","parentSession":%q}`, id, 14+i, project, previousPath)
		for j, role := range []string{"user", "assistant"} {
			fmt.Fprintf(&body, `{"type":"message","id":"%d-%d","timestamp":"2026-10-%dT10:%02d:00Z","message":{"role":"%s","content":"review","model":"custom","usage":{"input":1,"output":1000,"cost":{"total":0.035}}}}`+"\n", i, j, 14+i, j, role)
		}
		require.NoError(t, os.WriteFile(path, []byte(header+"\n"+body.String()), 0o600))
		previousPath = path
		engine.SyncPaths([]string{path})
	}
	forkActivity(t, database, "2026-10-14", 1, 1000)
	daily, err := database.GetDailyUsage(t.Context(), usagedb.UsageFilter{From: "2026-10-14", To: "2026-10-14", Project: "writer"})
	require.NoError(t, err)
	assert.Zero(t, daily.Totals.TotalCost.Microdollars)
	daily, err = database.GetDailyUsage(t.Context(), usagedb.UsageFilter{From: "2026-10-15", To: "2026-10-15", Project: "writer"})
	require.NoError(t, err)
	assert.EqualValues(t, 35000, daily.Totals.TotalCost.Microdollars)
	assert.Equal(t, 1000, daily.Totals.OutputTokens)
}

func TestPiForkUsagePositions(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentPi: {root}}, Machine: "local"})
	t.Cleanup(engine.Close)
	dir := filepath.Join(root, "--code-reader--")
	require.NoError(t, os.Mkdir(dir, 0o700))
	parent := filepath.Join(dir, "parent.jsonl")
	path := filepath.Join(dir, "fork.jsonl")
	body := fmt.Sprintf(`{"type":"session","version":3,"id":"fork","timestamp":"2026-10-15T09:00:00Z","parentSession":%q}
{"type":"usage","id":"warm","timestamp":"2026-10-14T09:00:00Z","model":"custom","usage":{"input":2,"output":1}}
`, parent)
	var want []string
	for i, turn := range []string{"first", "second", "third"} {
		switch i {
		case 1:
			require.NoError(t, os.WriteFile(parent, []byte(`{"type":"session","version":3,"id":"parent","timestamp":"2026-10-14T08:00:00Z"}`+"\n"), 0o600))
		case 2:
			require.NoError(t, os.Remove(parent))
		}
		body += fmt.Sprintf(`{"type":"message","id":%q,"timestamp":"2026-10-15T10:0%d:00Z","message":{"role":"user","content":%q}}`+"\n", turn, i, turn)
		require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
		engine.SyncPaths([]string{path})
		rows, err := database.GetMessages(t.Context(), "pi:fork", 0, 10, true)
		require.NoError(t, err)
		var got []string
		for _, row := range rows {
			if row.Role == "user" {
				got = append(got, row.Content)
			}
		}
		want = append(want, turn)
		assert.Equal(t, want, got)
	}
}
