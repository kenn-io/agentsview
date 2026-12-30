package freebuff

import (
	"database/sql"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/money"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/usagefacts"
)

const freebuffDesktopTestSchema = `
	CREATE TABLE projects (
		id TEXT PRIMARY KEY,
		root_path TEXT NOT NULL,
		default_branch TEXT NOT NULL DEFAULT 'main',
		created_at INTEGER NOT NULL
	);
	CREATE TABLE threads (
		id TEXT PRIMARY KEY,
		project_id TEXT NOT NULL,
		project_path TEXT NOT NULL,
		title TEXT NOT NULL DEFAULT 'New thread',
		status TEXT NOT NULL DEFAULT 'open',
		model TEXT,
		branch TEXT,
		last_turn_finished_at INTEGER,
		last_turn_outcome TEXT,
		created_at INTEGER NOT NULL,
		updated_at INTEGER NOT NULL,
		harness_state TEXT
	);
	CREATE TABLE messages (
		seq INTEGER PRIMARY KEY AUTOINCREMENT,
		thread_id TEXT NOT NULL,
		role TEXT NOT NULL,
		parts_json TEXT NOT NULL DEFAULT '[]',
		attachments_json TEXT NOT NULL DEFAULT '[]',
		metrics_json TEXT NOT NULL DEFAULT '{}',
		ts INTEGER NOT NULL
	);
	CREATE INDEX idx_messages_thread ON messages (thread_id, seq);
`

const freebuffDesktopTestTS = int64(1_789_093_626_487)

type freebuffDesktopTestStore struct {
	projectDir string
	dbPath     string
	db         *sql.DB
}

type freebuffDesktopTestThread struct {
	ID               string
	Title            string
	Status           string
	Model            string
	Branch           string
	Outcome          string
	HarnessState     string
	LastTurnFinished int64
	CreatedAt        int64
	UpdatedAt        int64
	RootPath         string
	Messages         []freebuffDesktopTestMessage
}

type freebuffDesktopTestMessage struct {
	Role        string
	Parts       string
	Attachments string
	Metrics     string
	TS          int64
}

func newFreebuffDesktopTestStore(t *testing.T, root, slug string) *freebuffDesktopTestStore {
	t.Helper()
	dir := root
	if slug != "" {
		dir = filepath.Join(root, slug)
	}
	require.NoError(t, os.MkdirAll(dir, 0o755))
	dbPath := filepath.Join(dir, FreebuffDesktopDBName)
	db, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	_, err = db.ExecContext(t.Context(), freebuffDesktopTestSchema)
	require.NoError(t, err)
	return &freebuffDesktopTestStore{projectDir: dir, dbPath: dbPath, db: db}
}

func (s *freebuffDesktopTestStore) write(t *testing.T, threads ...freebuffDesktopTestThread) *freebuffDesktopTestStore {
	t.Helper()
	for _, thread := range threads {
		rootPath := thread.RootPath
		if rootPath == "" {
			rootPath = "/workspace/demo"
		}
		_, err := s.db.ExecContext(t.Context(), `
			INSERT OR REPLACE INTO projects (id, root_path, created_at)
			VALUES ('project-1', ?, ?)
		`, rootPath, thread.CreatedAt)
		require.NoError(t, err)
		_, err = s.db.ExecContext(t.Context(), `
			INSERT OR REPLACE INTO threads (
				id, project_id, project_path, title, status, model, branch,
				last_turn_finished_at, last_turn_outcome, created_at,
				updated_at, harness_state
			) VALUES (?, 'project-1', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`, thread.ID, rootPath, thread.Title, thread.Status, thread.Model,
			thread.Branch, thread.LastTurnFinished, thread.Outcome,
			thread.CreatedAt, thread.UpdatedAt, thread.HarnessState)
		require.NoError(t, err)
		for _, m := range thread.Messages {
			att := m.Attachments
			if att == "" {
				att = "[]"
			}
			met := m.Metrics
			if met == "" {
				met = "{}"
			}
			_, err = s.db.ExecContext(t.Context(), `
				INSERT INTO messages (thread_id, role, parts_json, attachments_json, metrics_json, ts)
				VALUES (?, ?, ?, ?, ?, ?)
			`, thread.ID, m.Role, m.Parts, att, met, m.TS)
			require.NoError(t, err)
		}
	}
	return s
}

func (s *freebuffDesktopTestStore) parse(t *testing.T, threadID string) (*parser.ParsedSession, []parser.ParsedMessage) {
	t.Helper()
	sess, msgs, err := parseFreebuffDesktopSession(t.Context(), s.dbPath, threadID, "workstation", false)
	require.NoError(t, err)
	require.NotNil(t, sess)
	return sess, msgs
}

func freebuffDesktopTestRunState(agentType, inferenceSource, inferenceModel, templateModel string, results map[string]string) string {
	entries := make([]string, 0, len(results))
	for _, id := range slices.Sorted(maps.Keys(results)) {
		entries = append(entries, fmt.Sprintf(
			`{"role":"tool","toolName":"read_files","toolCallId":%s,"content":[{"type":"json","value":%s}]}`,
			strconv.Quote(id), results[id],
		))
	}
	inference := ""
	if inferenceSource != "" {
		inference = fmt.Sprintf(`"inference":{"source":%s,"model":%s},`,
			strconv.Quote(inferenceSource), strconv.Quote(inferenceModel))
	}
	return fmt.Sprintf(
		`{%s"sessionState":{"mainAgentState":{"agentType":%s,"messageHistory":[%s]},"fileContext":{"agentTemplates":{%s:{"model":%s}}}}}`,
		inference, strconv.Quote(agentType), strings.Join(entries, ","),
		strconv.Quote(agentType), strconv.Quote(templateModel),
	)
}

func TestFreebuffDesktopMetadataAndEndedAt(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	store := newFreebuffDesktopTestStore(t, root, "demo-proj")
	const restamped = freebuffDesktopTestTS + 30*24*60*60*1000
	store.write(t,
		freebuffDesktopTestThread{
			ID: "thread-cjk", Title: strings.Repeat("自由", 60),
			Status: "closed", Model: "z-ai/glm-5.3-flash", Branch: "feat/desktop",
			Outcome: "completed", CreatedAt: freebuffDesktopTestTS,
			UpdatedAt: restamped, LastTurnFinished: restamped - 1_000,
			RootPath: "/srv/api",
			Messages: []freebuffDesktopTestMessage{
				{
					Role:  "user",
					Parts: `[{"kind":"text","text":"Add the parser"}]`,
					Attachments: `[
						{"path":"/tmp/paste-1.png","name":"paste-1.png","kind":"image"},
						{"name":"notes.txt","kind":"file"}
					]`,
					TS: freebuffDesktopTestTS,
				},
				{Role: "assistant", Parts: `[{"kind":"text","text":"Done."}]`, TS: freebuffDesktopTestTS + 4_000},
				{Role: "tool", Parts: `[{"kind":"text","text":"internal"}]`, TS: freebuffDesktopTestTS + 5_000},
			},
		},
		freebuffDesktopTestThread{
			ID: "thread-default-title", Title: freebuffDesktopDefaultTitle,
			CreatedAt: freebuffDesktopTestTS, UpdatedAt: restamped,
			Messages: []freebuffDesktopTestMessage{
				{Role: "user", Parts: `[{"kind":"text","text":"Explain store layout"}]`, TS: freebuffDesktopTestTS + 1_000},
			},
		},
		freebuffDesktopTestThread{
			ID: "thread-empty", Title: "Draft",
			CreatedAt: freebuffDesktopTestTS + 2_000, UpdatedAt: restamped,
		},
	)

	sess, msgs := store.parse(t, "thread-cjk")
	assert.Equal(t, "freebuff-desktop:thread-cjk", sess.ID)
	assert.Equal(t, parser.AgentFreebuffDesktop, sess.Agent)
	assert.Equal(t, "Freebuff Desktop", sess.AgentLabel)
	assert.Equal(t, "/srv/api", sess.Cwd)
	assert.Equal(t, "api", sess.Project)
	assert.Equal(t, "feat/desktop", sess.GitBranch)
	assert.Equal(t, FreebuffDesktopSourceVersion, sess.SourceVersion)
	assert.Equal(t, store.dbPath+"#thread-cjk", sess.File.Path)
	assert.Equal(t, time.UnixMilli(freebuffDesktopTestTS).UTC(), sess.StartedAt)
	assert.Equal(t, time.UnixMilli(freebuffDesktopTestTS+5_000).UTC(), sess.EndedAt)
	assert.Equal(t, 3, sess.MessageCount)
	assert.Equal(t, 1, sess.UserMessageCount)
	assert.True(t, strings.HasSuffix(sess.SessionName, "..."))
	assert.Equal(t, freebuffDesktopNameMaxRunes+3, utf8.RuneCountInString(sess.SessionName))
	assert.True(t, utf8.ValidString(sess.SessionName))

	require.Len(t, msgs, 3)
	assert.Contains(t, msgs[0].Content, "[Image: paste-1.png]")
	assert.Contains(t, msgs[0].Content, "[File: notes.txt]")
	assert.NotContains(t, msgs[0].Content, "/tmp/")
	assert.Equal(t, "z-ai/glm-5.3-flash", msgs[1].Model)
	assert.Equal(t, parser.RoleSystem, msgs[2].Role)
	assert.True(t, msgs[2].IsSystem)

	untitled, _ := store.parse(t, "thread-default-title")
	assert.Equal(t, "Explain store layout", untitled.SessionName)

	empty, emptyMsgs := store.parse(t, "thread-empty")
	assert.Empty(t, emptyMsgs)
	assert.Equal(t, time.UnixMilli(freebuffDesktopTestTS+2_000).UTC(), empty.EndedAt)
	assert.Empty(t, empty.TerminationStatus)
}

func TestFreebuffDesktopPartsToolsAndTermination(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	store := newFreebuffDesktopTestStore(t, root, "demo")
	store.write(t,
		freebuffDesktopTestThread{
			ID: "thread-parts", Title: "Parts", Model: "z-ai/glm-5.3-flash",
			CreatedAt: freebuffDesktopTestTS, Outcome: "completed",
			HarnessState: freebuffDesktopTestRunState(
				"freebuff-desktop-thread-local-v3", "", "", "z-ai/glm-5.3-flash",
				map[string]string{"call-1": `["auth.go:12"]`, "call-empty": `""`},
			),
			Messages: []freebuffDesktopTestMessage{
				{
					Role: "assistant",
					Parts: `[
						{"kind":"reasoning","text":"Check auth.go."},
						{"kind":"reasoning","text":"Then middleware."},
						{"kind":"text","text":"Working on it."},
						{"kind":"tool","id":"call-1","toolName":"read_files","input":{"paths":["auth.go"]}},
						{"kind":"tool","id":"call-empty","toolName":"preview_open","input":{"url":"http://127.0.0.1"}},
						{"kind":"tool","id":"call-3","toolName":"str_replace","input":{"path":"a.go"}},
						{"kind":"tool","id":"call-4","toolName":"str_replace","input":{"path":"b.go"}},
						{"kind":"ad","ad":{"sponsor":"acme"}},
						{"kind":"changes","files":[{"path":"a.go","operation":"modified"}]},
						{"kind":"compaction","receipt":{"trigger":"auto","thresholdTokens":400000,"preTokens":180000,"postTokens":40000,"durationMs":812}}
					]`,
					TS: freebuffDesktopTestTS + 7,
				},
				{
					Role:  "assistant",
					Parts: `[{"kind":"notice","notice":"turn-resumed","text":"Continuing."}]`,
					TS:    freebuffDesktopTestTS + 8,
				},
			},
		},
		freebuffDesktopTestThread{
			ID: "thread-stopped", Title: "Stopped", CreatedAt: freebuffDesktopTestTS,
			Outcome: "stopped",
			Messages: []freebuffDesktopTestMessage{
				{Role: "user", Parts: `[{"kind":"text","text":"go"}]`, TS: freebuffDesktopTestTS},
			},
		},
	)

	sess, msgs := store.parse(t, "thread-parts")
	require.Len(t, msgs, 2)
	m := msgs[0]
	assert.True(t, m.HasThinking)
	assert.Equal(t, "Check auth.go.\n\nThen middleware.", m.ThinkingText)
	assert.Contains(t, m.Content, "Working on it.")
	assert.Contains(t, m.Content, "Changed files:\nmodified a.go")
	assert.Contains(t, m.Content, "Context compacted (trigger auto")
	assert.True(t, m.IsCompactBoundary)
	assert.NotContains(t, strings.ToLower(m.Content), "acme")

	require.Len(t, m.ToolCalls, 4)
	assert.Equal(t, "Read", m.ToolCalls[0].Category)
	assert.JSONEq(t, `{"paths":["auth.go"]}`, m.ToolCalls[0].InputJSON)
	require.Len(t, m.ToolCalls[0].ResultEvents, 1)
	assert.Contains(t, m.ToolCalls[0].ResultEvents[0].Content, "auth.go:12")
	assert.Equal(t, time.UnixMilli(freebuffDesktopTestTS+7).UTC(), m.ToolCalls[0].ResultEvents[0].Timestamp)

	assert.Equal(t, "Tool", m.ToolCalls[1].Category)
	require.Len(t, m.ToolCalls[1].ResultEvents, 1)
	assert.Equal(t, "completed", m.ToolCalls[1].ResultEvents[0].Status)

	// Tool calls with no result in harness_state stay unresolved.
	assert.Equal(t, "call-4", m.ToolCalls[3].ToolUseID)
	assert.Empty(t, m.ToolCalls[3].ResultEvents)
	assert.Equal(t, parser.TerminationToolCallPending, sess.TerminationStatus)

	assert.Equal(t, parser.RoleSystem, msgs[1].Role)
	assert.True(t, msgs[1].IsSystem)
	assert.Equal(t, "[Freebuff notice: turn-resumed] Continuing.", msgs[1].Content)

	stopped, _ := store.parse(t, "thread-stopped")
	assert.Equal(t, parser.TerminationTruncated, stopped.TerminationStatus)
}

func TestFreebuffDesktopTokenUsageAndRecordedCost(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	store := newFreebuffDesktopTestStore(t, root, "demo")
	store.write(t,
		freebuffDesktopTestThread{
			ID: "thread-usage", Title: "Usage", Model: "z-ai/glm-5.3-flash",
			CreatedAt: freebuffDesktopTestTS, Outcome: "completed",
			Messages: []freebuffDesktopTestMessage{
				{
					Role:  "assistant",
					Parts: `[{"kind":"text","text":"turn1"}]`,
					Metrics: `{"context":{"usedTokens":88824,"windowTokens":1000000},` +
						`"usage":{"inputTokens":4000,"cachedInputTokens":3000,` +
						`"cacheCreationInputTokens":500,"outputTokens":120,"reasoningOutputTokens":11},` +
						`"costUsd":0,"usageIncomplete":0}`,
					TS: freebuffDesktopTestTS + 1,
				},
				{
					Role:  "assistant",
					Parts: `[{"kind":"text","text":"turn2"}]`,
					Metrics: `{"usage":{"inputTokens":2000,"cachedInputTokens":500,"outputTokens":30},` +
						`"costUsd":0.0123,"usageIncomplete":0}`,
					TS: freebuffDesktopTestTS + 2,
				},
				{
					Role:    "assistant",
					Parts:   `[{"kind":"text","text":"no-cost"}]`,
					Metrics: `{"usage":{"inputTokens":100,"cachedInputTokens":0,"outputTokens":5}}`,
					TS:      freebuffDesktopTestTS + 3,
				},
				{
					// Incomplete turns and user rows emit no token usage.
					Role:    "assistant",
					Parts:   `[{"kind":"text","text":"incomplete"}]`,
					Metrics: `{"context":{"usedTokens":500000},"usage":{"inputTokens":900000,"cachedInputTokens":800000,"outputTokens":40},"costUsd":0,"usageIncomplete":1}`,
					TS:      freebuffDesktopTestTS + 4,
				},
				{
					Role:    "user",
					Parts:   `[{"kind":"text","text":"user"}]`,
					Metrics: `{"usage":{"inputTokens":900,"cachedInputTokens":800,"outputTokens":40}}`,
					TS:      freebuffDesktopTestTS + 5,
				},
			},
		},
		freebuffDesktopTestThread{
			ID: "thread-unattributable", Title: "Unattributable", Model: "z-ai/glm-5.3-flash",
			CreatedAt: freebuffDesktopTestTS, Outcome: "completed",
			Messages: []freebuffDesktopTestMessage{
				{
					Role:    "assistant",
					Parts:   `[{"kind":"text","text":"?"}]`,
					Metrics: `{"context":{"usedTokens":700000},"usageIncomplete":true}`,
					TS:      freebuffDesktopTestTS,
				},
			},
		},
	)

	sess, msgs := store.parse(t, "thread-usage")
	require.Len(t, msgs, 5)

	// Turn 1: cached prefix split out, occupancy ignored, costUsd=0 recorded as CostStatusRecorded.
	assert.Equal(t, 4500, msgs[0].ContextTokens)
	assert.Equal(t, 120, msgs[0].OutputTokens)
	cost0, ok0 := msgs[0].RecordedCost()
	require.True(t, ok0)
	assert.Equal(t, money.Money{Microdollars: 0}, cost0)
	fact0, eligible0 := usagefacts.FromMessage(usagefacts.MessageInput{
		Ordinal: 0, Role: string(msgs[0].Role), Model: msgs[0].Model,
		TokenUsage: string(msgs[0].TokenUsage),
	})
	require.True(t, eligible0)
	assert.Equal(t, int64(1000), fact0.InputTokens)
	assert.Equal(t, int64(3000), fact0.CacheReadTokens)
	assert.Equal(t, int64(500), fact0.CacheCreationTokens)
	assert.Equal(t, int64(120), fact0.OutputTokens)
	assert.Equal(t, int64(11), fact0.ReasoningTokens)
	assert.Equal(t, usagefacts.CostStatusRecorded, fact0.CostStatus)
	assert.False(t, usagefacts.ReportedCostIsPrice(fact0.CostStatus, *fact0.ReportedCostMicrodollars, true),
		"recorded $0 must not block catalog pricing for known models")

	// Turn 2: non-zero BYOK recorded cost stored in microdollars.
	cost1, ok1 := msgs[1].RecordedCost()
	require.True(t, ok1)
	assert.Equal(t, money.Money{Microdollars: 12_300}, cost1)
	assert.True(t, usagefacts.ReportedCostIsPrice(usagefacts.CostStatusRecorded, cost1.Microdollars, false))

	// Turn 3: absent costUsd leaves recorded cost unset.
	_, ok2 := msgs[2].RecordedCost()
	assert.False(t, ok2)

	// Incomplete assistant turn and user turn emit no token usage.
	assert.Empty(t, msgs[3].TokenUsage)
	assert.False(t, msgs[3].HasContextTokens)
	assert.Empty(t, msgs[4].TokenUsage)

	// Session rollups come strictly from attributable assistant turns.
	assert.True(t, sess.HasTotalOutputTokens)
	assert.Equal(t, 120+30+5, sess.TotalOutputTokens)
	assert.True(t, sess.HasPeakContextTokens)
	assert.Equal(t, 4500, sess.PeakContextTokens)

	unattr, _ := store.parse(t, "thread-unattributable")
	assert.False(t, unattr.HasPeakContextTokens)
	assert.False(t, unattr.HasTotalOutputTokens)
}

func TestFreebuffDesktopModelResolution(t *testing.T) {
	tests := []struct {
		name        string
		threadModel string
		harness     string
		want        string
	}{
		{
			name:        "direct thread column",
			threadModel: "z-ai/glm-5.3-flash",
			want:        "z-ai/glm-5.3-flash",
		},
		{
			name:        "byok outranks opaque column and template",
			threadModel: "m-00032eaeec",
			harness:     freebuffDesktopTestRunState("agent-a", "byok", "anthropic/claude-sonnet-4-5", "upstage/solar-pro4", nil),
			want:        "anthropic/claude-sonnet-4-5",
		},
		{
			name:        "readable template wins over opaque column and opaque byok",
			threadModel: "m-00032eaeec",
			harness:     freebuffDesktopTestRunState("agent-a", "byok", "fbm1.ciphertext", "upstage/solar-pro4", nil),
			want:        "upstage/solar-pro4",
		},
		{
			name:        "digest key reported verbatim when no readable name exists",
			threadModel: "m-22ff70c712",
			harness:     freebuffDesktopTestRunState("freebuff-desktop-thread-local-v3", "", "", "m-00032eaeec", nil),
			want:        "m-22ff70c712",
		},
		{
			name:        "encrypted fbm1 blob skipped in favor of agentType",
			threadModel: "fbm1.opaque-1",
			harness:     freebuffDesktopTestRunState("freebuff-desktop-thread-local-v3", "", "", "fbm1.opaque-2", nil),
			want:        "freebuff-desktop-thread-local-v3",
		},
		{
			name: "no model or harness stays empty",
			want: "",
		},
	}

	root := t.TempDir()
	store := newFreebuffDesktopTestStore(t, root, "demo")
	for i, tc := range tests {
		id := fmt.Sprintf("thread-%d", i)
		store.write(t, freebuffDesktopTestThread{
			ID: id, Title: tc.name, Model: tc.threadModel, HarnessState: tc.harness,
			CreatedAt: freebuffDesktopTestTS, Outcome: "completed",
			Messages: []freebuffDesktopTestMessage{{
				Role:  "assistant",
				Parts: `[{"kind":"tool","id":"t1","toolName":"run_terminal_command","input":{"command":"pwd"}}]`,
				TS:    freebuffDesktopTestTS,
			}},
		})
	}
	for i, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, msgs := store.parse(t, fmt.Sprintf("thread-%d", i))
			require.Len(t, msgs, 1)
			assert.Equal(t, tc.want, msgs[0].Model)
		})
	}
}

func TestFreebuffDesktopProviderRootsFingerprintAndRawCapture(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	storeA := newFreebuffDesktopTestStore(t, root, "proj-a")
	storeB := newFreebuffDesktopTestStore(t, root, "proj-b")
	storeA.write(t, freebuffDesktopTestThread{
		ID: "thread-a", Title: "A", CreatedAt: freebuffDesktopTestTS, UpdatedAt: freebuffDesktopTestTS + 100,
		Messages: []freebuffDesktopTestMessage{{
			Role:    "assistant",
			Parts:   `[{"kind":"text","text":"a"}]`,
			Metrics: `{"usage":{"inputTokens":10,"cachedInputTokens":5,"outputTokens":2}}`,
			TS:      freebuffDesktopTestTS,
		}},
	})
	storeB.write(t, freebuffDesktopTestThread{
		ID: "thread-b", Title: "B", CreatedAt: freebuffDesktopTestTS, UpdatedAt: freebuffDesktopTestTS,
		Messages: []freebuffDesktopTestMessage{{
			Role: "user", Parts: `[{"kind":"text","text":"b"}]`, TS: freebuffDesktopTestTS,
		}},
	})

	// Discovery skips a non-v2 store and a store the app has created but not
	// yet given its schema.
	v3Dir := filepath.Join(root, "proj-v3")
	require.NoError(t, os.MkdirAll(v3Dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(v3Dir, "desktop-v3.db"), []byte("v3"), 0o600))

	newDir := filepath.Join(root, "proj-new")
	require.NoError(t, os.MkdirAll(newDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(newDir, FreebuffDesktopDBName), nil, 0o600))

	provider := NewProviderFactory(parser.AgentDef{
		Type: parser.AgentFreebuffDesktop, IDPrefix: "freebuff-desktop:",
	}).NewProvider(parser.ProviderConfig{Roots: []string{root}})

	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 2)
	for _, src := range sources {
		assert.Equal(t, root, src.ConfiguredRoot)
	}

	// Single-transaction fingerprint: restamp changes mtime but not hash; in-place metrics edit changes hash.
	fp1, err := provider.Fingerprint(t.Context(), sources[0])
	require.NoError(t, err)
	require.NotEmpty(t, fp1.Hash)
	assert.Equal(t, (freebuffDesktopTestTS+100)*int64(time.Millisecond), fp1.MTimeNS)

	_, err = storeA.db.ExecContext(t.Context(), `UPDATE threads SET updated_at = updated_at + 5000 WHERE id = 'thread-a'`)
	require.NoError(t, err)
	fpRestamped, err := provider.Fingerprint(t.Context(), sources[0])
	require.NoError(t, err)
	assert.NotEqual(t, fp1.MTimeNS, fpRestamped.MTimeNS)
	assert.Equal(t, fp1.Hash, fpRestamped.Hash)

	_, err = storeA.db.ExecContext(t.Context(),
		`UPDATE messages SET metrics_json = '{"usage":{"inputTokens":99,"cachedInputTokens":5,"outputTokens":9}}' WHERE thread_id = 'thread-a'`)
	require.NoError(t, err)
	fpEdited, err := provider.Fingerprint(t.Context(), sources[0])
	require.NoError(t, err)
	assert.NotEqual(t, fp1.Hash, fpEdited.Hash)

	// Multi-project RawCapture produces distinct per-project keys without colliding.
	rawDiscovery, err := parser.DiscoverRawCaptureSources(t.Context(), provider)
	require.NoError(t, err)
	require.True(t, rawDiscovery.Complete)
	keys := make(map[string]parser.RawCapturePlan)
	for _, rawSrc := range rawDiscovery.Sources {
		plan, supported, err := parser.ResolveRawCapturePlan(t.Context(), provider, rawSrc)
		require.NoError(t, err)
		require.True(t, supported)
		keys[plan.SourceKey] = plan
	}
	require.Contains(t, keys, "proj-a/desktop-v2.db")
	require.Contains(t, keys, "proj-b/desktop-v2.db")
	assert.Len(t, keys["proj-a/desktop-v2.db"].Entries, 1)
	assert.Len(t, keys["proj-b/desktop-v2.db"].Entries, 1)

	// Direct file root normalization preserves the owning directory.
	expanded, _ := normalizeFreebuffDesktopRoots([]string{storeA.dbPath})
	assert.Equal(t, []string{storeA.projectDir}, expanded)
}

func writeFreebuffDesktopRawCaptureStore(t *testing.T, root, slug, threadID string) *freebuffDesktopTestStore {
	t.Helper()
	return newFreebuffDesktopTestStore(t, root, slug).write(t, freebuffDesktopTestThread{
		ID: threadID, Title: threadID, CreatedAt: freebuffDesktopTestTS, UpdatedAt: freebuffDesktopTestTS,
		Messages: []freebuffDesktopTestMessage{{
			Role: "user", Parts: `[{"kind":"text","text":"x"}]`, TS: freebuffDesktopTestTS,
		}},
	})
}

func resolveFreebuffDesktopRawPlans(t *testing.T, provider parser.Provider) map[string]parser.RawCapturePlan {
	t.Helper()
	discovery, err := parser.DiscoverRawCaptureSources(t.Context(), provider)
	require.NoError(t, err)
	plans := make(map[string]parser.RawCapturePlan)
	for _, source := range discovery.Sources {
		plan, supported, err := parser.ResolveRawCapturePlan(t.Context(), provider, source)
		require.NoError(t, err)
		require.True(t, supported)
		plans[plan.SourceKey] = plan
	}
	return plans
}

// Raw capture roots must be directories, so a desktop-v2.db root captures
// from the folder that holds it.
func TestFreebuffDesktopRawCaptureAcceptsDatabaseFileRoot(t *testing.T) {
	t.Parallel()
	store := writeFreebuffDesktopRawCaptureStore(t, t.TempDir(), "proj-a", "thread-a")
	provider := NewProviderFactory(parser.AgentDef{
		Type: parser.AgentFreebuffDesktop, IDPrefix: "freebuff-desktop:",
	}).NewProvider(parser.ProviderConfig{Roots: []string{store.dbPath}})

	plans := resolveFreebuffDesktopRawPlans(t, provider)
	require.Contains(t, plans, FreebuffDesktopDBName)
	plan := plans[FreebuffDesktopDBName]
	assert.Equal(t, store.projectDir, plan.ConfiguredRoot)
	assert.Equal(t, store.projectDir, plan.CaptureRoot)
}

// Raw sync builds its providers once and reuses them for every audit, so a
// project created after startup must be found on the next discovery.
func TestFreebuffDesktopRawCaptureFindsProjectsAddedAfterStartup(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeFreebuffDesktopRawCaptureStore(t, root, "proj-a", "thread-a")
	provider := NewProviderFactory(parser.AgentDef{
		Type: parser.AgentFreebuffDesktop, IDPrefix: "freebuff-desktop:",
	}).NewProvider(parser.ProviderConfig{Roots: []string{root}})
	require.Len(t, resolveFreebuffDesktopRawPlans(t, provider), 1)

	added := writeFreebuffDesktopRawCaptureStore(t, root, "proj-c", "thread-c")
	plans := resolveFreebuffDesktopRawPlans(t, provider)
	require.Contains(t, plans, "proj-c/desktop-v2.db")
	assert.Equal(t, root, plans["proj-c/desktop-v2.db"].ConfiguredRoot)

	changed, err := parser.RawCaptureSourcesForChangedPath(t.Context(), provider, parser.ChangedPathRequest{
		Path: added.dbPath, EventKind: "write",
	})
	require.NoError(t, err)
	require.Len(t, changed, 1)
	assert.Equal(t, "proj-c/desktop-v2.db", changed[0].Key)
}

// Each audit plans every discovered store, so planning must not list the
// projects folder. With the folder unreadable but still traversable, a plan
// that lists it cannot map the store back to its configured root.
func TestFreebuffDesktopRawCapturePlanDoesNotListProjects(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("directory read permission is POSIX-specific")
	}
	root := t.TempDir()
	writeFreebuffDesktopRawCaptureStore(t, root, "proj-a", "thread-a")
	provider := NewProviderFactory(parser.AgentDef{
		Type: parser.AgentFreebuffDesktop, IDPrefix: "freebuff-desktop:",
	}).NewProvider(parser.ProviderConfig{Roots: []string{root}})
	discovery, err := parser.DiscoverRawCaptureSources(t.Context(), provider)
	require.NoError(t, err)
	require.Len(t, discovery.Sources, 1)

	require.NoError(t, os.Chmod(root, 0o311))
	t.Cleanup(func() { _ = os.Chmod(root, 0o700) })
	plan, supported, err := parser.ResolveRawCapturePlan(t.Context(), provider, discovery.Sources[0])
	require.NoError(t, err)
	require.True(t, supported)
	assert.Equal(t, "proj-a/desktop-v2.db", plan.SourceKey)
	assert.Equal(t, root, plan.ConfiguredRoot)
}
