package clitest

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json/jsontext"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/money"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/pricing"
)

// FallbackPricedModel returns a model pattern from the offline fallback table
// that carries a non-zero output rate, so seeding it prices output tokens.
func FallbackPricedModel(t *testing.T) string {
	t.Helper()
	for _, p := range pricing.FallbackPricing() {
		if p.OutputPerMTok.Microdollars > 0 {
			return p.ModelPattern
		}
	}
	require.FailNow(t, "no fallback model with a non-zero output rate")
	return ""
}

func IsolateParseDiffEnv(t *testing.T) {
	t.Helper()
	DataDir(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, def := range parser.Registry {
		if def.EnvVar != "" {
			t.Setenv(def.EnvVar,
				filepath.Join(home, "agent-dirs", string(def.Type)))
		}
	}
}

// SetupGoldenStatsDataDir creates a temp data dir, points
// AGENTSVIEW_DATA_DIR at it, pins TZ to UTC for deterministic time
// formatting, seeds the golden fixture DB, and returns the data dir.
// Shared by the stats, usage, and activity command tests that exercise
// the offline/read-only archive query path.
func SetupGoldenStatsDataDir(t *testing.T) string {
	t.Helper()
	dataDir := NewAgentDataDir(t)
	t.Setenv("AGENTSVIEW_CURSOR_ATTRIBUTION_DB",
		filepath.Join(dataDir, "missing-cursor-attribution.db"))
	// TZ is normally pinned by --timezone=UTC, but the environment can
	// still leak into date parsing on some platforms; pin it too.
	t.Setenv("TZ", "UTC")
	CopyGoldenFixtureDB(t, SessionsDBPath(dataDir))
	return dataDir
}

// WriteCustomModelPricingConfig writes a config.toml under dataDir that sets
// custom per-million-token pricing well above the built-in defaults, so tests
// can assert that custom pricing is applied.
func WriteCustomModelPricingConfig(t *testing.T, dataDir string) {
	t.Helper()
	require.NoError(t, os.WriteFile(
		filepath.Join(dataDir, "config.toml"),
		[]byte(`
[custom_model_pricing."claude-sonnet-4-20250514"]
input_microdollars_per_mtok = 300000000
output_microdollars_per_mtok = 1500000000
cache_creation_microdollars_per_mtok = 375000000
cache_read_microdollars_per_mtok = 30000000

[custom_model_pricing."claude-opus-4-20250514"]
input_microdollars_per_mtok = 1500000000
output_microdollars_per_mtok = 7500000000
cache_creation_microdollars_per_mtok = 1875000000
cache_read_microdollars_per_mtok = 150000000
`),
		0o600,
	))
}

// UpdateGolden toggles regeneration of stats_golden.json.
// Pass `go test ./internal/cli/query -run TestStatsGolden -update`
// after intentionally changing the fixture or the stats pipeline.
var UpdateGolden = flag.Bool(
	"update", false,
	"rewrite golden files under testdata/ instead of comparing",
)

var (
	goldenFixtureTemplateOnce  sync.Once
	goldenFixtureTemplateFiles map[string][]byte
	errGoldenFixtureTemplate   error
)

func CopyGoldenFixtureDB(t *testing.T, dbPath string) {
	t.Helper()

	goldenFixtureTemplateOnce.Do(func() {
		goldenFixtureTemplateFiles, errGoldenFixtureTemplate = buildGoldenFixtureTemplateFiles(t)
	})
	require.NoError(t, errGoldenFixtureTemplate, "build golden fixture template")
	require.NoError(t, os.MkdirAll(filepath.Dir(dbPath), 0o755),
		"create golden fixture dir")
	for _, suffix := range []string{"", "-wal", "-shm"} {
		data, ok := goldenFixtureTemplateFiles[suffix]
		if !ok {
			continue
		}
		require.NoError(t, os.WriteFile(dbPath+suffix, data, 0o600),
			"copy golden fixture db%s", suffix)
	}
}

func buildGoldenFixtureTemplateFiles(t *testing.T) (map[string][]byte, error) {
	t.Helper()
	dir := t.TempDir()

	dbPath := filepath.Join(dir, "sessions.db")
	d, err := archivedb.Wrap(db.Open(t.Context(), dbPath))
	if err != nil {
		return nil, fmt.Errorf("open golden fixture template db: %w", err)
	}
	closed := false
	defer func() {
		if !closed {
			_ = d.Close()
		}
	}()

	seedGoldenFixtureDB(t, d)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	if err := d.CheckpointWALTruncate(ctx); err != nil {
		return nil, fmt.Errorf("checkpoint golden fixture template: %w", err)
	}
	if err := d.Close(); err != nil {
		return nil, fmt.Errorf("close golden fixture template: %w", err)
	}
	closed = true

	files := make(map[string][]byte, 3)
	for _, suffix := range []string{"", "-wal", "-shm"} {
		data, err := os.ReadFile(dbPath + suffix)
		if err != nil {
			if suffix != "" && errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, fmt.Errorf(
				"read golden fixture template %s: %w",
				dbPath+suffix, err,
			)
		}
		files[suffix] = data
	}
	return files, nil
}

// seedGoldenFixtureDB seeds a deterministic session set into a fresh
// SQLite database at dbPath. The fixture exercises the full v1 schema:
//
//   - Three agents (claude, codex, cursor) so agent_portfolio has variety.
//   - User-message counts spanning every archetype bucket so archetypes,
//     distributions.user_messages, and primary/primary_human all resolve.
//   - Two assistant models (sonnet, opus) so model_mix has >1 row.
//   - A handful of peak_context_tokens values so peak_context has a
//     non-zero mean and a non-zero null_count.
//   - Tool calls across three categories plus the three adoption
//     tool_names (ExitPlanMode, Task, Skill) so tool_mix and adoption
//     are both populated.
//   - A couple of sessions with outcome + health_grade set so
//     outcomes.success / failure / grade_distribution are non-trivial.
//
// No cwd is set on any session so outcome_stats stays nil (git
// integration is out of scope for this test). No GH_TOKEN env is
// propagated, so PRsOpened/PRsMerged stay nil regardless.
func seedGoldenFixtureDB(t *testing.T, d *archivedb.DB) {
	t.Helper()
	require.NoError(t, d.UpsertModelPricing([]db.ModelPricing{
		{
			ModelPattern:         "claude-sonnet-4-20250514",
			InputPerMTok:         money.MustParseDollars("3.0"),
			OutputPerMTok:        money.MustParseDollars("15.0"),
			CacheCreationPerMTok: money.MustParseDollars("3.75"),
			CacheReadPerMTok:     money.MustParseDollars("0.30"),
		},
		{
			ModelPattern:         "claude-opus-4-20250514",
			InputPerMTok:         money.MustParseDollars("15.0"),
			OutputPerMTok:        money.MustParseDollars("75.0"),
			CacheCreationPerMTok: money.MustParseDollars("18.75"),
			CacheReadPerMTok:     money.MustParseDollars("1.50"),
		},
	}), "seed pricing")

	for _, spec := range goldenFixtureSessions {
		seedGoldenSession(t, d, spec)
	}
}

// goldenSessionSpec fully describes a fixture session. The slice
// goldenFixtureSessions is the single source of truth for the golden
// file; edit carefully, then regenerate with -update.
type goldenSessionSpec struct {
	id           string
	project      string
	agent        string
	model        string // empty -> no assistant model/token_usage seeded
	startedAt    string // RFC3339 UTC
	durationMin  int    // minutes; adds to startedAt to compute ended_at
	userMsgs     int    // user-message rows seeded under this session
	peakContext  int    // peak_context_tokens (0 -> not set)
	outcome      string // sessions.outcome column
	healthGrade  string // sessions.health_grade column
	toolCategory string // tool_calls.category (empty -> no tool calls)
	toolName     string // tool_calls.tool_name (empty -> "Read")
	toolCount    int    // number of tool_calls rows to insert
	skillName    string // populated for Skill tool_calls
	retryCount   int    // sessions.tool_retry_count
	editChurn    int    // sessions.edit_churn_count
	compactions  int    // sessions.compaction_count
}

// goldenFixtureSessions is deliberately small (11 rows) to keep the
// golden JSON under ~5 KB while still covering every section. Session
// IDs are deterministic and grouped by agent for readability.
var goldenFixtureSessions = []goldenSessionSpec{
	{
		id: "c-auto-01", project: "proj-alpha", agent: "claude",
		model:     "claude-sonnet-4-20250514",
		startedAt: "2026-04-05T10:00:00Z", durationMin: 5,
		userMsgs: 1, outcome: "completed", healthGrade: "A",
	},
	{
		id: "c-auto-02", project: "proj-alpha", agent: "claude",
		model:     "claude-sonnet-4-20250514",
		startedAt: "2026-04-05T11:00:00Z", durationMin: 4,
		userMsgs: 1, outcome: "completed", healthGrade: "A",
	},
	{
		id: "c-quick-01", project: "proj-alpha", agent: "claude",
		model:     "claude-sonnet-4-20250514",
		startedAt: "2026-04-06T10:00:00Z", durationMin: 15,
		userMsgs: 3, peakContext: 20000,
		outcome: "completed", healthGrade: "A",
		toolCategory: "file", toolName: "Read", toolCount: 4,
	},
	{
		id: "c-quick-02", project: "proj-beta", agent: "claude",
		model:     "claude-opus-4-20250514",
		startedAt: "2026-04-07T10:00:00Z", durationMin: 20,
		userMsgs: 3, outcome: "completed", healthGrade: "B",
		toolCategory: "shell", toolName: "Bash", toolCount: 3,
	},
	{
		id: "c-std-01", project: "proj-beta", agent: "claude",
		model:     "claude-sonnet-4-20250514",
		startedAt: "2026-04-08T10:00:00Z", durationMin: 45,
		userMsgs: 10, peakContext: 55000,
		outcome: "completed", healthGrade: "B",
		toolCategory: "file", toolName: "Edit", toolCount: 6,
		retryCount: 1, editChurn: 2,
	},
	{
		id: "c-deep-01", project: "proj-beta", agent: "claude",
		model:     "claude-opus-4-20250514",
		startedAt: "2026-04-09T10:00:00Z", durationMin: 120,
		userMsgs: 30, peakContext: 95000,
		outcome: "completed", healthGrade: "A",
		toolCategory: "search", toolName: "Grep", toolCount: 8,
		retryCount: 2, compactions: 1,
	},
	{
		id: "c-deep-02", project: "proj-gamma", agent: "claude",
		model:     "claude-opus-4-20250514",
		startedAt: "2026-04-10T10:00:00Z", durationMin: 150,
		userMsgs: 25, peakContext: 75000,
		outcome: "errored", healthGrade: "C",
		toolCategory: "other", toolName: "ExitPlanMode", toolCount: 1,
	},
	{
		id: "c-marathon-01", project: "proj-gamma", agent: "claude",
		model:     "claude-sonnet-4-20250514",
		startedAt: "2026-04-11T10:00:00Z", durationMin: 240,
		userMsgs: 80, peakContext: 130000,
		outcome: "completed", healthGrade: "A",
		toolCategory: "other", toolName: "Task", toolCount: 2,
		retryCount: 3, compactions: 2, editChurn: 5,
	},
	{
		id: "cx-std-01", project: "proj-alpha", agent: "codex",
		startedAt: "2026-04-08T14:00:00Z", durationMin: 30,
		userMsgs: 10,
	},
	{
		id: "cu-quick-01", project: "proj-beta", agent: "cursor",
		startedAt: "2026-04-09T14:00:00Z", durationMin: 10,
		userMsgs: 3,
	},
	{
		id: "c-skill-01", project: "proj-alpha", agent: "claude",
		model:     "claude-sonnet-4-20250514",
		startedAt: "2026-04-12T10:00:00Z", durationMin: 25,
		userMsgs: 8, outcome: "completed", healthGrade: "B",
		toolCategory: "other", toolName: "Skill", toolCount: 2,
		skillName: "summarize",
	},
}

// goldenOutputTokens returns the assistant output_tokens for the i-th
// (zero-based) user/assistant turn in a fixture session. seedGoldenSession
// and buildGoldenMessages both call this so the precomputed session total
// and the per-message token_usage never drift apart.
func goldenOutputTokens(i int) int {
	return 200 + 30*i
}

// seedGoldenSession persists one goldenSessionSpec: the session row,
// N user messages + N assistant messages at 1-minute spacing, optional
// token_usage on assistant messages, and optional tool_calls rows.
// All timestamps are derived from spec.startedAt so the fixture is
// trivially regenerable.
func seedGoldenSession(
	t *testing.T, d *archivedb.DB, spec goldenSessionSpec,
) {
	t.Helper()

	startedAt := spec.startedAt
	endedAt := addMinutes(startedAt, spec.durationMin)
	// Pre-compute total_output_tokens by summing the per-assistant
	// output_tokens the message builder will stamp. Kept in sync with
	// buildGoldenMessages via goldenOutputTokens so agent_portfolio.by_tokens
	// has meaningful non-zero values.
	totalOutput := 0
	if spec.model != "" {
		for i := range spec.userMsgs {
			totalOutput += goldenOutputTokens(i)
		}
	}
	session := db.Session{
		ID:               spec.id,
		Project:          spec.project,
		Machine:          "golden-host",
		Agent:            spec.agent,
		StartedAt:        &startedAt,
		EndedAt:          &endedAt,
		UserMessageCount: spec.userMsgs,
		// UserMsgs x 2 gives one assistant per user; ensures
		// message_count > 0 even for 1-user "automation" rows.
		MessageCount:         spec.userMsgs * 2,
		PeakContextTokens:    spec.peakContext,
		HasPeakContextTokens: spec.peakContext > 0,
		TotalOutputTokens:    totalOutput,
		HasTotalOutputTokens: totalOutput > 0,
	}
	require.NoError(t, d.UpsertSession(t.Context(), session), "upsert %s", spec.id)

	if spec.outcome != "" || spec.healthGrade != "" ||
		spec.retryCount > 0 || spec.editChurn > 0 ||
		spec.compactions > 0 {
		var grade *string
		if spec.healthGrade != "" {
			g := spec.healthGrade
			grade = &g
		}
		require.NoError(t, d.UpdateSessionSignals(t.Context(), spec.id, db.SessionSignalUpdate{
			Outcome:         spec.outcome,
			HealthGrade:     grade,
			ToolRetryCount:  spec.retryCount,
			EditChurnCount:  spec.editChurn,
			CompactionCount: spec.compactions,
		}), "update signals %s", spec.id)
	}

	msgs := buildGoldenMessages(spec)
	if len(msgs) > 0 {
		require.NoError(t, d.InsertMessages(t.Context(), msgs),
			"insert messages %s", spec.id)
	}
}

// buildGoldenMessages returns interleaved user/assistant messages.
// Assistant messages carry model + token_usage when spec.model is
// non-empty so cache_economics + model_mix pick them up. When the
// spec requests tool calls, they attach to the first N assistant
// messages (round-robin when toolCount exceeds userMsgs) so every
// tool_call resolves to a real message_id via InsertMessages.
func buildGoldenMessages(spec goldenSessionSpec) []db.Message {
	out := make([]db.Message, 0, spec.userMsgs*2)
	toolsBuilt := 0
	toolName := spec.toolName
	if toolName == "" && spec.toolCount > 0 {
		toolName = "Read"
	}
	for i := range spec.userMsgs {
		ts := addMinutes(spec.startedAt, i)
		out = append(out, db.Message{
			SessionID:     spec.id,
			Ordinal:       i * 2,
			Role:          "user",
			Content:       "u",
			ContentLength: 1,
			Timestamp:     ts,
		})
		// Offset the assistant reply by a fixed 10 seconds so
		// velocity.first_response_seconds and turn_cycle_seconds
		// have non-zero distributions in the golden output.
		asst := db.Message{
			SessionID:     spec.id,
			Ordinal:       i*2 + 1,
			Role:          "assistant",
			Content:       "a",
			ContentLength: 1,
			Timestamp:     addSeconds(ts, 10),
		}
		if spec.model != "" {
			asst.Model = spec.model
			// Stable, small token counts so cache_economics numbers
			// are deterministic. Vary per-message by ordinal so
			// different sessions accumulate differently.
			input := 400 + 50*i
			output := goldenOutputTokens(i)
			cacheCr := 100 + 20*i
			cacheRd := 600 + 100*i
			asst.TokenUsage = fmt.Appendf(nil,
				`{"input_tokens":%d,"output_tokens":%d,`+
					`"cache_creation_input_tokens":%d,`+
					`"cache_read_input_tokens":%d}`,
				input, output, cacheCr, cacheRd,
			)
			asst.OutputTokens = output
			asst.HasOutputTokens = true
		}
		out = append(out, asst)
	}
	// Distribute tool_calls round-robin across the assistant
	// messages just appended so each call has a valid host, even
	// when toolCount > userMsgs.
	for toolsBuilt < spec.toolCount {
		asstIdx := 1 + 2*(toolsBuilt%spec.userMsgs) // ordinal of nth asst
		for j := range out {
			if out[j].Ordinal != asstIdx {
				continue
			}
			out[j].HasToolUse = true
			out[j].ToolCalls = append(out[j].ToolCalls, db.ToolCall{
				ToolName:  toolName,
				Category:  spec.toolCategory,
				SkillName: spec.skillName,
				ToolUseID: fmt.Sprintf("%s-tc-%d",
					spec.id, toolsBuilt),
			})
			break
		}
		toolsBuilt++
	}
	return out
}

// addMinutes parses an RFC3339 timestamp and returns it + n minutes,
// formatted back to RFC3339 UTC. All fixture timestamps are UTC with
// a "Z" suffix, so time.Parse is exact round-trip.
func addMinutes(ts string, n int) string {
	return addDuration(ts, time.Duration(n)*time.Minute)
}

// addSeconds is the second-granularity sibling of addMinutes, used by
// the message builder to offset assistant replies from their user
// prompts so velocity percentiles exercise non-zero values.
func addSeconds(ts string, n int) string {
	return addDuration(ts, time.Duration(n)*time.Second)
}

func addDuration(ts string, d time.Duration) string {
	parsed, err := time.Parse(time.RFC3339, ts)
	if err != nil {
		// Only called with literals we control, so this is a
		// programmer error; surface it in the test diff instead of
		// a hidden panic.
		return "INVALID:" + ts
	}
	return parsed.Add(d).UTC().Format(time.RFC3339)
}

func WriteUsageStreamResponse(t *testing.T, w http.ResponseWriter, r *http.Request, body string) {
	t.Helper()
	assert.Equal(t, "/api/v1/usage/summary/stream", r.URL.Path)
	w.Header().Set("Content-Type", "text/event-stream")
	fmt.Fprint(w, "event: done\ndata: ", strings.ReplaceAll(body, "\n", ""), "\n\n")
}

var GoldenFixtureNow = time.Date(2026, 7, 3, 12, 0, 0, 0, time.UTC)

const (
	goldenDatabaseID       = "00000000-0000-4000-8000-000000000001"
	goldenArchiveID        = "00000000-0000-4000-8000-000000000002"
	goldenArchiveSalt      = "000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f"
	goldenPricingUpdatedAt = "2026-07-03T12:00:00Z"
	GoldenComputedModel    = "fixture-model-computed"
	GoldenReportedModel    = "fixture-model-reported"
)

var GoldenCursorSecret = []byte("agentsview-export-golden-secret-v1")

func SetupExportGoldenDataDir(t *testing.T) string {
	t.Helper()
	dataDir := DataDir(t)
	t.Setenv("TZ", "UTC")
	t.Setenv("AGENTSVIEW_CURSOR_ATTRIBUTION_DB",
		filepath.Join(dataDir, "missing-cursor-attribution.db"))
	writeGoldenCursorSecretConfig(t, dataDir)

	dbPath := SessionsDBPath(dataDir)
	database := dbtest.OpenTestDBAt(t, dbPath)
	seedExportGoldenArchive(t, database)
	require.NoError(t, database.Close(), "close golden database")
	setGoldenExportTimestamps(t, dbPath)
	return dataDir
}

func writeGoldenCursorSecretConfig(t *testing.T, dataDir string) {
	t.Helper()
	encoded := base64.StdEncoding.EncodeToString(GoldenCursorSecret)
	require.NoError(t, os.WriteFile(
		filepath.Join(dataDir, "config.toml"),
		[]byte("cursor_secret = \""+encoded+"\"\n"),
		0o600,
	), "write golden config")
}

func seedExportGoldenArchive(t *testing.T, database *archivedb.DB) {
	t.Helper()

	ctx := t.Context()
	database.SetCursorSecret(GoldenCursorSecret)
	require.NoError(t, database.SetDatabaseIDForTest(ctx, goldenDatabaseID))
	require.NoError(t, database.SetArchiveIdentityForTest(
		ctx, goldenArchiveID, goldenArchiveSalt,
	))
	require.NoError(t, database.SetSyncState(ctx,
		db.MachineLabelKeyPrefix+"golden-host", "Golden Host",
	))
	require.NoError(t, database.UpsertModelPricing([]db.ModelPricing{
		{
			ModelPattern:         GoldenComputedModel,
			InputPerMTok:         money.MustParseDollars("2"),
			OutputPerMTok:        money.MustParseDollars("8"),
			CacheCreationPerMTok: money.MustParseDollars("3"),
			CacheReadPerMTok:     money.MustParseDollars("0.5"),
		},
		{
			ModelPattern:         GoldenReportedModel,
			InputPerMTok:         money.MustParseDollars("1"),
			OutputPerMTok:        money.MustParseDollars("4"),
			CacheCreationPerMTok: money.MustParseDollars("2"),
			CacheReadPerMTok:     money.MustParseDollars("0.25"),
		},
	}), "seed golden pricing")
	SeedGoldenExportSession(t, database, GoldenExportSessionSpec{
		ID: "path-current", Project: "path-project", Agent: "grok",
		StartedAt: "2026-07-03T11:00:00Z",
		EndedAt:   "2026-07-03T11:10:00Z",
		Model:     GoldenReportedModel,
		CostUSD:   dbtest.Ptr(money.MustParseDollars("0.0125")),
		cwd:       "/fixtures/path-project/pkg",
	})
	SeedGoldenExportSession(t, database, GoldenExportSessionSpec{
		ID: "remote-current", Project: "remote-project", Agent: "codex",
		StartedAt: "2026-07-03T10:00:00Z",
		EndedAt:   "2026-07-03T10:30:00Z",
		Model:     GoldenComputedModel,
		tokenJSON: jsontext.Value(`{"input_tokens":1200,"output_tokens":240,` +
			`"cache_creation_input_tokens":80,"cache_read_input_tokens":400}`),
		outputTokens: 240,
		cwd:          "/fixtures/remote-project/worktrees/feature/app",
		gitBranch:    "feature/golden",
	})
	SeedGoldenExportSession(t, database, GoldenExportSessionSpec{
		ID: "remote-yesterday", Project: "remote-project", Agent: "codex",
		StartedAt:    "2026-07-02T09:00:00Z",
		EndedAt:      "2026-07-02T09:20:00Z",
		Model:        GoldenComputedModel,
		tokenJSON:    jsontext.Value(`{"input_tokens":800,"output_tokens":160}`),
		outputTokens: 160,
		cwd:          "/fixtures/remote-project/worktrees/feature/cli",
		gitBranch:    "feature/golden",
	})
	SeedGoldenExportSession(t, database, GoldenExportSessionSpec{
		ID: "unknown-older", Project: "unknown-project", Agent: "cursor",
		StartedAt: "2026-07-01T08:00:00Z",
		EndedAt:   "2026-07-01T08:05:00Z",
		Model:     GoldenReportedModel,
		CostUSD:   dbtest.Ptr(money.MustParseDollars("0.0042")),
	})
	seedGoldenProjectIdentities(t, database)
}

func seedGoldenProjectIdentities(t *testing.T, database *archivedb.DB) {
	t.Helper()

	ctx := t.Context()
	for _, session := range []struct{ id, cwd string }{
		{"remote-current", "/fixtures/remote-project/worktrees/feature/app"},
		{"remote-yesterday", "/fixtures/remote-project/worktrees/feature/cli"},
	} {
		require.NoError(t, database.UpsertProjectIdentityObservation(ctx,
			export.ProjectIdentityObservation{
				SessionID:            session.id,
				Project:              "remote-project",
				Machine:              "golden-host",
				RootPath:             session.cwd,
				GitRemote:            "https://github.com/acme/remote-project.git",
				SourceRecorded:       true,
				WorktreeRelationship: export.WorktreeUnknown,
				CheckoutState:        export.CheckoutBranch,
				GitBranch:            "feature/golden",
				PathExact:            true,
				ObservedAt:           GoldenFixtureNow,
			}), "seed remote project identity")
	}
	require.NoError(t, database.UpsertProjectIdentityObservation(ctx,
		export.ProjectIdentityObservation{
			SessionID:            "path-current",
			Project:              "path-project",
			Machine:              "golden-host",
			RootPath:             "/fixtures/path-project",
			RepositoryPath:       "/fixtures/path-project",
			WorktreeRelationship: export.WorktreeUnknown,
			CheckoutState:        export.CheckoutUnknown,
			PathExact:            true,
			ObservedAt:           GoldenFixtureNow,
		}), "seed path project identity")
	require.NoError(t, database.UpsertProjectIdentityObservation(ctx,
		export.ProjectIdentityObservation{
			SessionID:  "unknown-older",
			Project:    "unknown-project",
			Machine:    "golden-host",
			ObservedAt: GoldenFixtureNow,
		}), "seed unknown project identity")
}

type GoldenExportSessionSpec struct {
	ID           string
	Project      string
	Agent        string
	StartedAt    string
	EndedAt      string
	Model        string
	tokenJSON    jsontext.Value
	outputTokens int
	CostUSD      *money.Money
	cwd          string
	gitBranch    string
}

func SeedGoldenExportSession(
	t *testing.T, database *archivedb.DB, spec GoldenExportSessionSpec,
) {
	t.Helper()

	session := db.Session{
		ID:               spec.ID,
		Project:          spec.Project,
		Machine:          "golden-host",
		Agent:            spec.Agent,
		StartedAt:        &spec.StartedAt,
		EndedAt:          &spec.EndedAt,
		CreatedAt:        spec.StartedAt,
		MessageCount:     4,
		UserMessageCount: 2,
		RelationshipType: "root",
		DataVersion:      db.CurrentDataVersion(),
		Cwd:              spec.cwd,
		GitBranch:        spec.gitBranch,
	}
	if spec.outputTokens > 0 {
		session.TotalOutputTokens = spec.outputTokens
		session.HasTotalOutputTokens = true
	}
	require.NoError(t, database.UpsertSession(t.Context(), session),
		"upsert golden session %s", spec.ID)

	msgs := []db.Message{
		{
			SessionID: spec.ID, Ordinal: 0, Role: "user",
			Content: "golden request", ContentLength: len("golden request"),
			Timestamp: spec.StartedAt,
		},
		{
			SessionID: spec.ID, Ordinal: 1, Role: "assistant",
			Content: "golden response", ContentLength: len("golden response"),
			Timestamp: addSeconds(spec.StartedAt, 30), Model: spec.Model,
		},
		{
			SessionID: spec.ID, Ordinal: 2, Role: "user",
			Content: "follow up", ContentLength: len("follow up"),
			Timestamp: addMinutes(spec.StartedAt, 2),
		},
		{
			SessionID: spec.ID, Ordinal: 3, Role: "assistant",
			Content: "done", ContentLength: len("done"),
			Timestamp: addMinutes(spec.StartedAt, 3), Model: spec.Model,
		},
	}
	if len(spec.tokenJSON) > 0 {
		msgs[1].TokenUsage = spec.tokenJSON
		msgs[1].OutputTokens = spec.outputTokens
		msgs[1].HasOutputTokens = true
	}
	require.NoError(t, database.InsertMessages(t.Context(), msgs),
		"insert golden messages %s", spec.ID)

	if spec.CostUSD != nil {
		ordinal := 1
		require.NoError(t, database.ReplaceSessionUsageEvents(t.Context(),
			spec.ID, []db.UsageEvent{{
				SessionID:      spec.ID,
				MessageOrdinal: &ordinal,
				Source:         "provider",
				Model:          spec.Model,
				InputTokens:    300,
				OutputTokens:   60,
				Cost:           spec.CostUSD,
				OccurredAt:     addMinutes(spec.StartedAt, 1),
				DedupKey:       spec.ID + ":provider-usage",
			}},
		), "seed golden usage event %s", spec.ID)
	}
}

func setGoldenExportTimestamps(t *testing.T, dbPath string) {
	t.Helper()
	conn, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err, "open golden db for pricing timestamp")
	defer func() {
		require.NoError(t, conn.Close(), "close pricing timestamp db")
	}()
	_, err = conn.ExecContext(t.Context(), `
		UPDATE model_pricing SET updated_at = ?;
		UPDATE genai_pricing SET updated_at = ?;
		UPDATE sessions SET local_modified_at = ?`,
		goldenPricingUpdatedAt, goldenPricingUpdatedAt, "2026-07-03T12:00:00.123Z")
	require.NoError(t, err, "set deterministic export timestamps")
}

func SeedUsageDailyExportMetadataFixture(
	t *testing.T, database *archivedb.DB, fallbackModel string,
) {
	t.Helper()

	started := "2026-06-01T10:00:00Z"
	ended := "2026-06-01T10:05:00Z"
	for _, id := range []string{"reported-cost", "fallback-cost"} {
		require.NoError(t, database.UpsertSession(t.Context(), db.Session{
			ID: "usage-meta-" + id, Project: "shared-project",
			Machine: "test", Agent: "codex", StartedAt: &started,
			EndedAt: &ended, CreatedAt: started, MessageCount: 2,
			UserMessageCount: 1, RelationshipType: "root", DataVersion: 1,
		}))
	}
	require.NoError(t, database.InsertMessages(t.Context(), []db.Message{
		{
			SessionID: "usage-meta-reported-cost", Ordinal: 0,
			Role: "assistant", Timestamp: started, Model: "gpt-5.1",
		},
		{
			SessionID: "usage-meta-fallback-cost", Ordinal: 0,
			Role: "assistant", Timestamp: started, Model: fallbackModel,
			TokenUsage: jsontext.Value(`{"input_tokens":200,"output_tokens":100}`),
		},
	}))
	cost := money.MustParseDollars("0.25")
	ordinal := 1
	require.NoError(t, database.ReplaceSessionUsageEvents(t.Context(),
		"usage-meta-reported-cost", []db.UsageEvent{{
			SessionID: "usage-meta-reported-cost", MessageOrdinal: &ordinal,
			Source: "session", Model: "gpt-5.1", InputTokens: 100,
			OutputTokens: 50, Cost: &cost,
			OccurredAt: "2026-06-01T10:01:00Z",
			DedupKey:   "usage-meta-reported-cost:event",
		}},
	))
}

// SampleDailyUsageJSON is a full usage summary body with a single day and
// non-zero totals, shared by the HTTP and daemon usage tests.
const SampleDailyUsageJSON = `{
	"unpricedModels": ["gpt-5.1"],
	"schema_version": 6,
	"from": "2026-06-01",
	"to": "2026-06-02",
	"pricing": {
		"source": "embedded",
		"table_version": "test",
		"latest_row_updated_at": null,
		"custom_override_count": 0,
		"effective_row_count": 1,
		"digest": "test-digest",
		"cost_source": "reported",
		"fallback": {"used": false, "models": []},
		"models": {
			"gpt-5.1": {
				"cost_source": "reported",
				"resolutions": [{
					"priced_model": "gpt-5.1",
					"matched_pattern": "gpt-5.1",
					"input_cost_per_mtok": {"microdollars": 1000000},
					"output_cost_per_mtok": {"microdollars": 2000000},
					"cache_write_cost_per_mtok": {"microdollars": 3000000},
					"cache_read_cost_per_mtok": {"microdollars": 4000000},
					"cost_source": "reported"
				}]
			}
		}
	},
	"projects": {
		"pl1:fixture": {
			"display_label": "proj",
			"resolution": "unknown"
		}
	},
	"totals": {
		"inputTokens": 10,
		"outputTokens": 20,
		"totalCost": {"microdollars": 420000}
	},
	"daily": [{
		"date": "2026-06-01",
		"inputTokens": 10,
		"outputTokens": 20,
		"totalCost": {"microdollars": 420000},
		"modelsUsed": ["gpt-5.1"]
	}],
	"sessionCounts": {
		"total": 1,
		"byProject": {"proj": 1},
		"byAgent": {"codex": 1}
	}
}`

// NewAgentDataDir creates a temp data dir and points AGENTSVIEW_DATA_DIR at it.
func NewAgentDataDir(t *testing.T) string {
	t.Helper()
	dir := DataDir(t)
	return dir
}

// SessionsDBPath returns the canonical sessions.db path under dataDir.
func SessionsDBPath(dataDir string) string {
	return filepath.Join(dataDir, "sessions.db")
}

// AssertNoLocalSessionsDB fails if a local sessions.db was created, which would
// mean a remote/daemon path unexpectedly opened a local database.
func AssertNoLocalSessionsDB(t *testing.T, dataDir string) {
	t.Helper()
	assert.NoFileExists(t, SessionsDBPath(dataDir))
}

// WriteJSONResponse writes body as a JSON HTTP response.
func WriteJSONResponse(w http.ResponseWriter, body string) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(body))
}
