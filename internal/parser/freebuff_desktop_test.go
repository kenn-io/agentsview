package parser

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/modelalias"
	"go.kenn.io/agentsview/internal/money"
)

// freebuffDesktopTestSchema mirrors the columns the parser reads from a real
// project store. Producer columns the parser does not read are left out on
// purpose: it must not depend on them.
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
		harness_id TEXT,
		model TEXT,
		branch TEXT,
		last_prompt_at INTEGER,
		last_turn_finished_at INTEGER,
		last_turn_outcome TEXT,
		created_at INTEGER NOT NULL,
		updated_at INTEGER NOT NULL,
		harness_state TEXT
	);
	CREATE TABLE messages (
		seq INTEGER PRIMARY KEY AUTOINCREMENT,
		thread_id TEXT NOT NULL,
		request_id TEXT,
		input_id TEXT,
		role TEXT NOT NULL,
		parts_json TEXT NOT NULL DEFAULT '[]',
		attachments_json TEXT NOT NULL DEFAULT '[]',
		metrics_json TEXT NOT NULL DEFAULT '{}',
		ts INTEGER NOT NULL
	);
	CREATE INDEX idx_messages_thread ON messages (thread_id, seq);
`

// freebuffDesktopTestTS is a 2026-era epoch-millisecond value. Reading it as
// seconds would land in the year 57000, which is how the unit is asserted.
const freebuffDesktopTestTS = int64(1_789_093_626_487)

// freebuffDesktopTestStore is one synthetic project store beneath a projects
// root. Building it from Go structs keeps every test down to its own fixtures
// plus its own assertions.
type freebuffDesktopTestStore struct {
	projectsRoot string
	projectDir   string
	dbPath       string
	db           *sql.DB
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

// newFreebuffDesktopTestRoot creates a projects root that holds no store.
func newFreebuffDesktopTestRoot(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(root, 0o755))
	return root
}

// newFreebuffDesktopTestStore creates <root>/<slug>/desktop-v2.db. An empty
// slug puts the store directly in the root, the shape a user gets by pointing
// the env var at one project directory.
func newFreebuffDesktopTestStore(
	t *testing.T, projectsRoot, slug string,
) *freebuffDesktopTestStore {
	t.Helper()
	store := &freebuffDesktopTestStore{projectsRoot: projectsRoot}
	store.projectDir = projectsRoot
	if slug != "" {
		store.projectDir = filepath.Join(projectsRoot, slug)
	}
	require.NoError(t, os.MkdirAll(store.projectDir, 0o755))
	store.dbPath = filepath.Join(store.projectDir, FreebuffDesktopDBName)
	db, err := sql.Open("sqlite3", store.dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	store.db = db
	_, err = db.ExecContext(t.Context(), freebuffDesktopTestSchema)
	require.NoError(t, err)
	return store
}

// freebuffDesktopTestOccupancy is the context-occupancy number every synthetic
// metrics block carries. It is deliberately unlike any prompt in these
// fixtures, so a test can prove occupancy never reaches a token total. It is
// untyped so it compares against an int token count rather than passing on a
// type mismatch alone.
const freebuffDesktopTestOccupancy = 64_799

// freebuffDesktopTestMetrics builds a real assistant metrics block:
// inputTokens inclusive of the cached prefix, a separate output count, and the
// context-occupancy block the store also writes.
func freebuffDesktopTestMetrics(
	input, cached, output int64, cost string, incomplete bool,
) string {
	costField := `"costUsd":0`
	if cost != "" {
		costField = `"costUsd":` + cost
	}
	incompleteField := `"usageIncomplete":0`
	if incomplete {
		incompleteField = `"usageIncomplete":1`
	}
	return fmt.Sprintf(
		`{"context":{"usedTokens":%d,"compactionThresholdTokens":400000,`+
			`"windowTokens":1000000},"compactions":[],`+
			`"usage":{"inputTokens":%d,"cachedInputTokens":%d,`+
			`"outputTokens":%d,"reasoningOutputTokens":11,`+
			`"totalTokens":%d},%s,%s}`,
		freebuffDesktopTestOccupancy, input, cached, output, input+output,
		costField, incompleteField,
	)
}

// freebuffDesktopTestRunState builds a harness_state blob whose messageHistory
// carries one tool result per supplied toolCallId.
// freebuffDesktopTestRunState wraps each result value in the one-part content
// array the app writes. Use freebuffDesktopTestRunStateContent when the test
// needs a content array with another shape.
func freebuffDesktopTestRunState(
	agentType, model string, results map[string]string,
) string {
	contents := make(map[string]string, len(results))
	for id, value := range results {
		contents[id] = fmt.Sprintf(
			`[{"type":"json","value":%s}]`, value,
		)
	}
	return freebuffDesktopTestRunStateContent(agentType, model, contents)
}

// freebuffDesktopTestRunStateContent builds the run state from complete
// content arrays, so a test can exercise an empty array or a multi-part one.
func freebuffDesktopTestRunStateContent(
	agentType, model string, contents map[string]string,
) string {
	entries := make([]string, 0, len(contents))
	for _, id := range slices.Sorted(maps.Keys(contents)) {
		entries = append(entries, fmt.Sprintf(
			`{"role":"tool","toolName":"read_files","toolCallId":%s,`+
				`"content":%s}`,
			strconv.Quote(id), contents[id],
		))
	}
	return fmt.Sprintf(
		`{"traceSessionId":"trace-1","sessionState":{"mainAgentState":`+
			`{"agentType":%s,"creditsUsed":3,"messageHistory":[%s]},`+
			`"fileContext":{"cwd":"/workspace/demo","agentTemplates":{%s:`+
			`{"model":%s}}}}}`,
		strconv.Quote(agentType), strings.Join(entries, ","),
		strconv.Quote(agentType), strconv.Quote(model),
	)
}

// freebuffDesktopTestByokRunState builds a harness_state blob whose inference
// block records a BYOK connection, the second step of model resolution. The
// messageHistory is empty: this blob is about the inference and template
// members only.
func freebuffDesktopTestByokRunState(
	agentType, inferenceModel, templateModel string,
) string {
	return fmt.Sprintf(
		`{"traceSessionId":"trace-1","inference":{"source":"byok","model":%s},`+
			`"sessionState":{"mainAgentState":{"agentType":%s,"creditsUsed":3,`+
			`"messageHistory":[]},"fileContext":{"cwd":"/workspace/demo",`+
			`"agentTemplates":{%s:{"model":%s}}}}}`,
		strconv.Quote(inferenceModel), strconv.Quote(agentType),
		strconv.Quote(agentType), strconv.Quote(templateModel),
	)
}

// write fills the store from the thread fixtures.
func (s *freebuffDesktopTestStore) write(
	t *testing.T, threads ...freebuffDesktopTestThread,
) *freebuffDesktopTestStore {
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
		for _, message := range thread.Messages {
			_, err = s.db.ExecContext(t.Context(), `
				INSERT INTO messages (
					thread_id, role, parts_json, attachments_json,
					metrics_json, ts
				) VALUES (?, ?, ?, ?, ?, ?)
			`, thread.ID, message.Role, message.Parts,
				freebuffDesktopTestOrDefault(
					message.Attachments, "[]",
				),
				freebuffDesktopTestOrDefault(message.Metrics, "{}"),
				message.TS)
			require.NoError(t, err)
		}
	}
	return s
}

func freebuffDesktopTestOrDefault(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}

// parse reads one thread out of the store.
func (s *freebuffDesktopTestStore) parse(
	t *testing.T, threadID string,
) (*ParsedSession, []ParsedMessage) {
	t.Helper()
	return s.parseCtx(t, t.Context(), threadID)
}

func (s *freebuffDesktopTestStore) parseCtx(
	t *testing.T, ctx context.Context, threadID string,
) (*ParsedSession, []ParsedMessage) {
	t.Helper()
	session, messages, err := parseFreebuffDesktopSession(
		ctx, s.dbPath, threadID, "workstation", false,
	)
	require.NoError(t, err)
	require.NotNil(t, session)
	return session, messages
}

func freebuffDesktopTestParts(parts ...string) string {
	return "[" + strings.Join(parts, ",") + "]"
}

func TestFreebuffDesktopBasicParse(t *testing.T) {
	root := newFreebuffDesktopTestRoot(t)
	store := newFreebuffDesktopTestStore(t, root, "demo-__VG_UUID_1__")
	store.write(t, freebuffDesktopTestThread{
		ID: "72a23027-f0e4-4d1e-9c1a-1b2c3d4e5f60",
		// A 120-rune CJK title proves the name cuts on rune boundaries.
		Title:            strings.Repeat("自由", 60),
		Status:           "closed",
		Model:            "z-ai/glm-5.3-flash",
		Branch:           "feat/desktop",
		Outcome:          "completed",
		CreatedAt:        freebuffDesktopTestTS,
		UpdatedAt:        freebuffDesktopTestTS + 5_000,
		LastTurnFinished: freebuffDesktopTestTS + 4_000,
		RootPath:         "/workspace/demo",
		Messages: []freebuffDesktopTestMessage{
			{
				Role:  "user",
				Parts: freebuffDesktopTestParts(`{"kind":"text","text":"Add the parser"}`),
				TS:    freebuffDesktopTestTS,
			},
			{
				Role:  "assistant",
				Parts: freebuffDesktopTestParts(`{"kind":"text","text":"Added."}`),
				TS:    freebuffDesktopTestTS + 4_000,
			},
		},
	})

	session, messages := store.parse(t, "72a23027-f0e4-4d1e-9c1a-1b2c3d4e5f60")

	assert.Equal(t, "freebuff-desktop:72a23027-f0e4-4d1e-9c1a-1b2c3d4e5f60", session.ID)
	assert.Equal(t, AgentFreebuffDesktop, session.Agent)
	assert.Equal(t, "Freebuff Desktop", session.AgentLabel)
	assert.Equal(t, "workstation", session.Machine)
	assert.Equal(t, "demo", session.Project)
	assert.Equal(t, "/workspace/demo", session.Cwd)
	assert.Equal(t, "feat/desktop", session.GitBranch)
	assert.Equal(t, FreebuffDesktopSourceVersion, session.SourceVersion)
	assert.Equal(t, "Add the parser", session.FirstMessage)
	assert.Equal(t, 2, session.MessageCount)
	assert.Equal(t, 1, session.UserMessageCount)
	// Epoch milliseconds: a seconds read would be the year 57000.
	assert.Equal(t,
		time.UnixMilli(freebuffDesktopTestTS).UTC(), session.StartedAt,
	)
	// EndedAt is the last message, not the newer row stamps: the app
	// rewrites those without a new turn.
	assert.Equal(t,
		time.UnixMilli(freebuffDesktopTestTS+4_000).UTC(), session.EndedAt,
	)
	assert.Equal(t, TerminationClean, session.TerminationStatus)

	require.Len(t, messages, 2)
	for i, message := range messages {
		assert.Equal(t, i, message.Ordinal)
	}
	assert.Equal(t, RoleUser, messages[0].Role)
	assert.False(t, messages[0].IsSystem)
	assert.Equal(t, RoleAssistant, messages[1].Role)
	assert.Equal(t, "z-ai/glm-5.3-flash", messages[1].Model)

	assert.True(t, strings.HasSuffix(session.SessionName, "..."))
	assert.Equal(t, freebuffDesktopNameMaxRunes+3,
		utf8.RuneCountInString(session.SessionName),
	)
	assert.True(t, utf8.ValidString(session.SessionName))
}

// TestFreebuffDesktopEndedAtIgnoresThreadRowStamps pins the session's activity
// time to its own conversation. The desktop app rewrites a thread row without a
// new turn, so an idle thread's row stamps can all point at one app launch days
// after its last message; ranking by them marks every idle thread as new.
func TestFreebuffDesktopEndedAtIgnoresThreadRowStamps(t *testing.T) {
	root := newFreebuffDesktopTestRoot(t)
	store := newFreebuffDesktopTestStore(t, root, "demo")
	const appLaunch = freebuffDesktopTestTS + 30*24*60*60*1000
	store.write(t,
		freebuffDesktopTestThread{
			ID: "thread-idle", Title: "Idle", CreatedAt: freebuffDesktopTestTS,
			UpdatedAt: appLaunch, LastTurnFinished: appLaunch - 1_000,
			Messages: []freebuffDesktopTestMessage{{
				Role:  "user",
				Parts: freebuffDesktopTestParts(`{"kind":"text","text":"old prompt"}`),
				TS:    freebuffDesktopTestTS + 1_000,
			}},
		},
		freebuffDesktopTestThread{
			ID: "thread-empty", Title: "Empty",
			CreatedAt: freebuffDesktopTestTS + 2_000,
			UpdatedAt: appLaunch, LastTurnFinished: appLaunch,
		},
	)

	idle, _ := store.parse(t, "thread-idle")
	assert.Equal(t,
		time.UnixMilli(freebuffDesktopTestTS+1_000).UTC(), idle.EndedAt,
		"a rewritten thread row must not move an idle thread to the top")

	empty, _ := store.parse(t, "thread-empty")
	assert.Equal(t,
		time.UnixMilli(freebuffDesktopTestTS+2_000).UTC(), empty.EndedAt,
		"a thread with no messages dates itself from its creation stamp")
}

func TestFreebuffDesktopRoleAttributionComesFromTheRoleColumn(t *testing.T) {
	root := newFreebuffDesktopTestRoot(t)
	store := newFreebuffDesktopTestStore(t, root, "demo")
	store.write(t, freebuffDesktopTestThread{
		ID: "thread-roles", Title: "Roles", CreatedAt: freebuffDesktopTestTS,
		Messages: []freebuffDesktopTestMessage{
			{
				Role:  "user",
				Parts: freebuffDesktopTestParts(`{"kind":"text","text":"hi"}`),
				TS:    freebuffDesktopTestTS,
			},
			{
				Role:  "assistant",
				Parts: freebuffDesktopTestParts(`{"kind":"text","text":"hello"}`),
				TS:    freebuffDesktopTestTS + 1,
			},
			{
				// A row the app injected must not read as human speech.
				Role:  "tool",
				Parts: freebuffDesktopTestParts(`{"kind":"text","text":"internal"}`),
				TS:    freebuffDesktopTestTS + 2,
			},
		},
	})

	session, messages := store.parse(t, "thread-roles")

	require.Len(t, messages, 3)
	assert.Equal(t, RoleUser, messages[0].Role)
	assert.False(t, messages[0].IsSystem)
	assert.Equal(t, RoleAssistant, messages[1].Role)
	assert.Equal(t, RoleSystem, messages[2].Role)
	assert.True(t, messages[2].IsSystem)
	assert.Equal(t, 1, session.UserMessageCount,
		"an injected system row is not a user turn")
}

func TestFreebuffDesktopPartMapping(t *testing.T) {
	root := newFreebuffDesktopTestRoot(t)
	store := newFreebuffDesktopTestStore(t, root, "demo")
	store.write(t, freebuffDesktopTestThread{
		ID: "thread-parts", Title: "Parts", CreatedAt: freebuffDesktopTestTS,
		Messages: []freebuffDesktopTestMessage{
			{
				Role: "assistant",
				Parts: freebuffDesktopTestParts(
					`{"kind":"text","text":"Working on it."}`,
					`{"kind":"tool","id":"call-1","toolName":"read_files","input":{"paths":["a.go"]}}`,
					`{"kind":"ad","id":"ad-1","ad":{"sponsor":"acme"}}`,
					`{"kind":"changes","id":"ch-1","files":[{"path":"a.go","operation":"modified"}]}`,
					`{"kind":"compaction","id":"cp-1","receipt":{"trigger":"auto","thresholdTokens":400000,"preTokens":180000,"postTokens":40000,"durationMs":812}}`,
					`{"kind":"notice","id":"nt-1","notice":"turn-resumed","text":"Continuing from the last saved step."}`,
				),
				TS: freebuffDesktopTestTS,
			},
			{
				// An assistant turn whose only part is sponsored placement
				// still exists and must not be dropped.
				Role: "assistant",
				Parts: freebuffDesktopTestParts(
					`{"kind":"ad","id":"ad-2","ad":{"sponsor":"other"}}`,
				),
				TS: freebuffDesktopTestTS + 1,
			},
		},
	})

	_, messages := store.parse(t, "thread-parts")

	require.Len(t, messages, 2)
	first := messages[0]
	assert.Contains(t, first.Content, "Working on it.")
	require.Len(t, first.ToolCalls, 1)
	assert.Equal(t, "call-1", first.ToolCalls[0].ToolUseID)
	assert.Equal(t, "read_files", first.ToolCalls[0].ToolName)
	assert.Equal(t, "Read", first.ToolCalls[0].Category)
	assert.JSONEq(t, `{"paths":["a.go"]}`, first.ToolCalls[0].InputJSON)
	assert.Contains(t, first.Content, "Changed files:")
	assert.Contains(t, first.Content, "modified a.go")
	assert.Contains(t, first.Content, "Context compacted (trigger auto")
	assert.Contains(t, first.Content, "180000 tokens before")
	assert.Contains(t, first.Content, "40000 after")
	assert.Contains(t, first.Content, "[Freebuff notice: turn-resumed]")
	assert.False(t, first.IsCompactBoundary,
		"a compaction receipt beside real content must not hide the turn")
	// Sponsored placement is neither conversation content nor a result.
	assert.NotContains(t, strings.ToLower(first.Content), "sponsor")
	assert.NotContains(t, strings.ToLower(first.Content), "acme")

	second := messages[1]
	assert.Equal(t, RoleAssistant, second.Role)
	assert.Empty(t, second.Content)
	assert.Empty(t, second.ToolCalls)
}

// TestFreebuffDesktopCompactionOnlyRowStaysABoundary keeps the divider shape
// for a row that carries nothing but the context-reduction receipt.
func TestFreebuffDesktopCompactionOnlyRowStaysABoundary(t *testing.T) {
	root := newFreebuffDesktopTestRoot(t)
	store := newFreebuffDesktopTestStore(t, root, "demo")
	store.write(t, freebuffDesktopTestThread{
		ID: "thread-compact", Title: "Compact", CreatedAt: freebuffDesktopTestTS,
		Messages: []freebuffDesktopTestMessage{{
			Role: "assistant",
			Parts: freebuffDesktopTestParts(
				`{"kind":"compaction","id":"cp-1","receipt":{"trigger":"auto","thresholdTokens":400000,"preTokens":180000,"postTokens":40000,"durationMs":812}}`,
			),
			TS: freebuffDesktopTestTS,
		}},
	})

	_, messages := store.parse(t, "thread-compact")

	require.Len(t, messages, 1)
	assert.True(t, messages[0].IsCompactBoundary)
	assert.Contains(t, messages[0].Content, "Context compacted")
}

// TestFreebuffDesktopMixedNoticeKeepsAttribution proves a diagnostic the app
// injects beside real content does not reclassify the turn. Treating the whole
// row as system content dropped its model and usage, and notice-only rows still
// read as app state.
func TestFreebuffDesktopMixedNoticeKeepsAttribution(t *testing.T) {
	root := newFreebuffDesktopTestRoot(t)
	store := newFreebuffDesktopTestStore(t, root, "demo")
	store.write(t, freebuffDesktopTestThread{
		ID: "thread-notice", Title: "Notice", Model: "z-ai/glm-5.3-flash",
		CreatedAt: freebuffDesktopTestTS, Outcome: "completed",
		Messages: []freebuffDesktopTestMessage{
			{
				Role: "assistant",
				Parts: freebuffDesktopTestParts(
					`{"kind":"text","text":"Continuing the build."}`,
					`{"kind":"notice","id":"nt-1","notice":"turn-resumed","text":"Resumed after a restart."}`,
				),
				Metrics: freebuffDesktopTestMetrics(10, 5, 2, "0", false),
				TS:      freebuffDesktopTestTS,
			},
			{
				Role: "assistant",
				Parts: freebuffDesktopTestParts(
					`{"kind":"notice","id":"nt-2","notice":"turn-resumed","text":"Still waiting."}`,
				),
				TS: freebuffDesktopTestTS + 1,
			},
		},
	})

	session, messages := store.parse(t, "thread-notice")

	require.Len(t, messages, 2)
	mixed := messages[0]
	assert.Equal(t, RoleAssistant, mixed.Role,
		"a notice must not reclassify a turn that carries prose")
	assert.False(t, mixed.IsSystem)
	assert.Equal(t, "z-ai/glm-5.3-flash", mixed.Model)
	assert.Contains(t, mixed.Content, "Continuing the build.")
	assert.Contains(t, mixed.Content, "[Freebuff notice: turn-resumed]")
	require.Len(t, session.UsageEvents, 1,
		"a mixed turn still reports its usage")
	assert.Equal(t, "z-ai/glm-5.3-flash", session.UsageEvents[0].Model)

	noticeOnly := messages[1]
	assert.Equal(t, RoleSystem, noticeOnly.Role)
	assert.True(t, noticeOnly.IsSystem,
		"a row that is only diagnostics stays app state")
	assert.Contains(t, noticeOnly.Content, "Still waiting.")
	assert.Empty(t, noticeOnly.Model)
}

func TestFreebuffDesktopReasoningPartsAccumulate(t *testing.T) {
	root := newFreebuffDesktopTestRoot(t)
	store := newFreebuffDesktopTestStore(t, root, "demo")
	store.write(t, freebuffDesktopTestThread{
		ID: "thread-reasoning", Title: "Reasoning",
		CreatedAt: freebuffDesktopTestTS,
		Messages: []freebuffDesktopTestMessage{{
			Role: "assistant",
			Parts: freebuffDesktopTestParts(
				`{"kind":"reasoning","id":"r-1","text":"Inspect auth.go first.","open":true}`,
				`{"kind":"reasoning","id":"r-2","text":"Then check the middleware.","open":false,"collapse":true}`,
				`{"kind":"text","text":"Both files look right."}`,
			),
			TS: freebuffDesktopTestTS,
		}},
	})

	_, messages := store.parse(t, "thread-reasoning")

	require.Len(t, messages, 1)
	assert.True(t, messages[0].HasThinking)
	assert.Contains(t, messages[0].ThinkingText, "Inspect auth.go first.")
	assert.Contains(t, messages[0].ThinkingText, "Then check the middleware.")
}

func TestFreebuffDesktopToolCallIdentityIsPerCall(t *testing.T) {
	root := newFreebuffDesktopTestRoot(t)
	store := newFreebuffDesktopTestStore(t, root, "demo")
	store.write(t, freebuffDesktopTestThread{
		ID: "thread-identity", Title: "Identity", CreatedAt: freebuffDesktopTestTS,
		Messages: []freebuffDesktopTestMessage{{
			Role: "assistant",
			Parts: freebuffDesktopTestParts(
				`{"kind":"tool","id":"rs-1","toolName":"str_replace","input":{"path":"a.go"}}`,
				`{"kind":"tool","id":"rs-2","toolName":"str_replace","input":{"path":"a.go"}}`,
				`{"kind":"tool","id":"cmd-1","toolName":"run_terminal_command","input":{"command":"go test"}}`,
			),
			TS: freebuffDesktopTestTS,
		}},
	})

	_, messages := store.parse(t, "thread-identity")

	require.Len(t, messages, 1)
	calls := messages[0].ToolCalls
	require.Len(t, calls, 3)
	assert.Equal(t, "rs-1", calls[0].ToolUseID)
	assert.Equal(t, "rs-2", calls[1].ToolUseID)
	assert.NotEqual(t, calls[0].ToolUseID, calls[1].ToolUseID,
		"two str_replace calls in one turn must not share an ID")
	// InputJSON is the part's input verbatim.
	assert.JSONEq(t, `{"path":"a.go"}`, calls[0].InputJSON)
	assert.JSONEq(t, `{"command":"go test"}`, calls[2].InputJSON)
	assert.Equal(t, "Bash", calls[2].Category)
}

func TestFreebuffDesktopToolResultMergeUsesTheRunStateWindow(t *testing.T) {
	root := newFreebuffDesktopTestRoot(t)
	store := newFreebuffDesktopTestStore(t, root, "demo")
	store.write(t, freebuffDesktopTestThread{
		ID: "thread-results", Title: "Results", CreatedAt: freebuffDesktopTestTS,
		HarnessState: freebuffDesktopTestRunStateContent(
			"freebuff-desktop-thread-local-v3", "upstage/solar-pro4",
			map[string]string{
				"call-retained": `[{"type":"json","value":["auth.go:12"]}]`,
				"call-empty":    `[]`,
			},
		),
		Messages: []freebuffDesktopTestMessage{{
			Role: "assistant",
			Parts: freebuffDesktopTestParts(
				`{"kind":"tool","id":"call-retained","toolName":"read_files","input":{"paths":["auth.go"]}}`,
				`{"kind":"tool","id":"call-empty","toolName":"read_files","input":{"paths":["empty.go"]}}`,
				`{"kind":"tool","id":"call-pruned","toolName":"read_files","input":{"paths":["old.go"]}}`,
			),
			TS: freebuffDesktopTestTS + 7,
		}},
	})

	session, messages := store.parse(t, "thread-results")

	require.Len(t, messages, 1)
	calls := messages[0].ToolCalls
	require.Len(t, calls, 3)

	require.Len(t, calls[0].ResultEvents, 1)
	retained := calls[0].ResultEvents[0]
	assert.Equal(t, "call-retained", retained.ToolUseID)
	assert.Equal(t, "completed", retained.Status)
	assert.Contains(t, retained.Content, "auth.go:12")
	assert.Equal(t, time.UnixMilli(freebuffDesktopTestTS+7).UTC(),
		retained.Timestamp,
		"the result carries its turn's time",
	)

	// A present but empty result still completes its call.
	require.Len(t, calls[1].ResultEvents, 1)
	assert.Equal(t, "completed", calls[1].ResultEvents[0].Status)
	assert.Empty(t, calls[1].ResultEvents[0].Content,
		"an empty content array is a completion, not a dropped result")

	// The window is pruned: a call with no history entry stays unresolved and
	// is never given invented output.
	assert.Empty(t, calls[2].ResultEvents)
	assert.Equal(t, TerminationToolCallPending, session.TerminationStatus,
		"an unresolved trailing call is visible, not reported clean")
}

func TestFreebuffDesktopTokenMappingSplitsTheCachedPrefix(t *testing.T) {
	root := newFreebuffDesktopTestRoot(t)
	store := newFreebuffDesktopTestStore(t, root, "demo")
	store.write(t, freebuffDesktopTestThread{
		ID: "thread-usage", Title: "Usage", Model: "z-ai/glm-5.3-flash",
		CreatedAt: freebuffDesktopTestTS,
		Messages: []freebuffDesktopTestMessage{{
			Role:    "assistant",
			Parts:   freebuffDesktopTestParts(`{"kind":"text","text":"done"}`),
			Metrics: freebuffDesktopTestMetrics(1_842_018, 1_718_912, 65_241, "0", false),
			TS:      freebuffDesktopTestTS + 1,
		}},
	})

	session, _ := store.parse(t, "thread-usage")

	require.Len(t, session.UsageEvents, 1)
	event := session.UsageEvents[0]
	assert.Equal(t, "z-ai/glm-5.3-flash", event.Model)
	require.NotNil(t, event.MessageOrdinal)
	assert.Equal(t, 0, *event.MessageOrdinal)
	// inputTokens is inclusive of the cached prefix, so the billable input is
	// the remainder and the two recompose the stored number.
	assert.Equal(t, 1_842_018-1_718_912, event.InputTokens)
	assert.Equal(t, 1_718_912, event.CacheReadInputTokens)
	assert.Equal(t, 1_842_018, event.InputTokens+event.CacheReadInputTokens)
	assert.Equal(t, 65_241, event.OutputTokens)
	assert.Equal(t, 11, event.ReasoningTokens)
	assert.Equal(t, "session", event.Source)

	// Peak context is the billed prompt this turn sent, 1,842,018 =
	// inputTokens + cacheCreationInputTokens, and not the 64,799 the same turn
	// also records as context occupancy.
	assert.True(t, session.HasPeakContextTokens)
	assert.Equal(t, 1_842_018, session.PeakContextTokens)
	assert.NotEqual(t, freebuffDesktopTestOccupancy, session.PeakContextTokens,
		"occupancy must never be reported as the peak prompt")
}

func TestFreebuffDesktopCostPresence(t *testing.T) {
	root := newFreebuffDesktopTestRoot(t)
	store := newFreebuffDesktopTestStore(t, root, "demo")
	store.write(t, freebuffDesktopTestThread{
		ID: "thread-cost", Title: "Cost", CreatedAt: freebuffDesktopTestTS,
		Messages: []freebuffDesktopTestMessage{
			{
				Role:    "assistant",
				Parts:   freebuffDesktopTestParts(`{"kind":"text","text":"zero"}`),
				Metrics: freebuffDesktopTestMetrics(100, 90, 10, "0", false),
				TS:      freebuffDesktopTestTS + 1,
			},
			{
				Role:  "assistant",
				Parts: freebuffDesktopTestParts(`{"kind":"text","text":"absent"}`),
				Metrics: `{"usage":{"inputTokens":100,"cachedInputTokens":0,` +
					`"outputTokens":5,"totalTokens":105}}`,
				TS: freebuffDesktopTestTS + 2,
			},
			{
				Role:    "assistant",
				Parts:   freebuffDesktopTestParts(`{"kind":"text","text":"paid"}`),
				Metrics: freebuffDesktopTestMetrics(200, 150, 20, "0.0123", false),
				TS:      freebuffDesktopTestTS + 3,
			},
		},
	})

	session, _ := store.parse(t, "thread-cost")

	require.Len(t, session.UsageEvents, 3)
	// A reported zero stays a reported cost, distinguishable from an absent
	// field so catalog pricing can fill a real number in later.
	require.NotNil(t, session.UsageEvents[0].Cost)
	assert.Equal(t, money.Money{Microdollars: 0}, *session.UsageEvents[0].Cost)
	assert.Equal(t, "reported", session.UsageEvents[0].CostStatus)
	assert.Equal(t, "session", session.UsageEvents[0].CostSource)
	assert.Nil(t, session.UsageEvents[1].Cost,
		"an absent costUsd leaves the cost unset for pricing")
	assert.Empty(t, session.UsageEvents[1].CostStatus)
	require.NotNil(t, session.UsageEvents[2].Cost)
	assert.Equal(t,
		money.Money{Microdollars: 12_300}, *session.UsageEvents[2].Cost,
	)
}

func TestFreebuffDesktopIncompleteUsageEmitsNothing(t *testing.T) {
	root := newFreebuffDesktopTestRoot(t)
	store := newFreebuffDesktopTestStore(t, root, "demo")
	store.write(t, freebuffDesktopTestThread{
		ID: "thread-incomplete", Title: "Incomplete",
		CreatedAt: freebuffDesktopTestTS,
		Messages: []freebuffDesktopTestMessage{
			{
				// usageIncomplete with counters present: the app could not
				// attribute the turn, so zeros would be a lie.
				Role:    "assistant",
				Parts:   freebuffDesktopTestParts(`{"kind":"text","text":"?"}`),
				Metrics: freebuffDesktopTestMetrics(500, 400, 30, "0", true),
				TS:      freebuffDesktopTestTS + 1,
			},
			{
				// usageIncomplete with no usage object at all.
				Role:    "assistant",
				Parts:   freebuffDesktopTestParts(`{"kind":"text","text":"??"}`),
				Metrics: `{"usageIncomplete":1}`,
				TS:      freebuffDesktopTestTS + 2,
			},
			{
				// A user row never emits usage.
				Role:    "user",
				Parts:   freebuffDesktopTestParts(`{"kind":"text","text":"again"}`),
				Metrics: freebuffDesktopTestMetrics(900, 800, 40, "0", false),
				TS:      freebuffDesktopTestTS + 3,
			},
		},
	})

	session, _ := store.parse(t, "thread-incomplete")

	assert.Empty(t, session.UsageEvents,
		"an unattributable turn is not a row of zeros, and a user row is not usage")
	assert.False(t, session.HasPeakContextTokens,
		"an unattributable turn contributes no prompt, so no peak is claimed")
	assert.Zero(t, session.PeakContextTokens)
	assert.False(t, session.HasTotalOutputTokens,
		"an unattributable turn contributes no output, so no total is claimed")
	assert.Zero(t, session.TotalOutputTokens)
}

// TestFreebuffDesktopPeakContextIsTheLargestBilledPrompt pins the peak to the
// request counters. The later turn here sends the larger prompt, and the
// uncached, cached, and cache-creation counters of that turn must recompose the
// stored prompt exactly, so a peak built from any subset of them, or from the
// context-occupancy block, fails.
func TestFreebuffDesktopPeakContextIsTheLargestBilledPrompt(t *testing.T) {
	root := newFreebuffDesktopTestRoot(t)
	store := newFreebuffDesktopTestStore(t, root, "demo")
	turn := func(
		text string, used, input, cached, cacheCreation, output int64,
		incomplete bool,
	) freebuffDesktopTestMessage {
		incompleteField := `"usageIncomplete":0`
		if incomplete {
			incompleteField = `"usageIncomplete":1`
		}
		return freebuffDesktopTestMessage{
			Role:  "assistant",
			Parts: freebuffDesktopTestParts(`{"kind":"text","text":"` + text + `"}`),
			Metrics: fmt.Sprintf(
				`{"context":{"usedTokens":%d,"windowTokens":1000000},`+
					`"usage":{"inputTokens":%d,"cachedInputTokens":%d,`+
					`"cacheCreationInputTokens":%d,"outputTokens":%d},`+
					`"costUsd":0,%s}`,
				used, input, cached, cacheCreation, output, incompleteField,
			),
		}
	}
	store.write(t, freebuffDesktopTestThread{
		ID: "thread-peak", Title: "Peak", Model: "z-ai/glm-5.3-flash",
		CreatedAt: freebuffDesktopTestTS, Outcome: "completed",
		Messages: []freebuffDesktopTestMessage{
			turn("first", 90_000, 1_000, 0, 0, 20, false),
			// The largest prompt: 4,000 input of which 900 is cached, plus
			// 1,000 written to cache this turn.
			turn("second", 4_500, 4_000, 900, 1_000, 30, false),
			// A far larger prompt the app could not attribute, so it must
			// not become the peak.
			turn("third", 500_000, 900_000, 800_000, 0, 40, true),
		},
	})

	session, _ := store.parse(t, "thread-peak")

	require.Len(t, session.UsageEvents, 2,
		"the unattributable turn emits nothing to roll up")
	assert.True(t, session.HasPeakContextTokens)
	assert.Equal(t, 5_000, session.PeakContextTokens,
		"the peak is the largest prompt the thread sent, 4,000 input plus "+
			"1,000 written to cache")
	assert.NotEqual(t, 90_000, session.PeakContextTokens)
	assert.NotEqual(t, 4_500, session.PeakContextTokens)
	assert.NotEqual(t, 900_000, session.PeakContextTokens,
		"a turn the app could not attribute contributes no peak")
}

// TestFreebuffDesktopNoPeakWithoutAttributableUsage covers the thread whose
// every turn lacks a usage object or is flagged incomplete: there is no billed
// prompt anywhere, so claiming a peak would report a number the store never
// gave.
func TestFreebuffDesktopNoPeakWithoutAttributableUsage(t *testing.T) {
	root := newFreebuffDesktopTestRoot(t)
	store := newFreebuffDesktopTestStore(t, root, "demo")
	store.write(t, freebuffDesktopTestThread{
		ID: "thread-no-peak", Title: "No peak", Model: "z-ai/glm-5.3-flash",
		CreatedAt: freebuffDesktopTestTS, Outcome: "completed",
		Messages: []freebuffDesktopTestMessage{
			{
				Role:    "assistant",
				Parts:   freebuffDesktopTestParts(`{"kind":"text","text":"a"}`),
				Metrics: freebuffDesktopTestMetrics(500, 400, 30, "0", true),
				TS:      freebuffDesktopTestTS,
			},
			{
				// Occupancy with no usage object at all: the largest number
				// on the row is not a prompt.
				Role:  "assistant",
				Parts: freebuffDesktopTestParts(`{"kind":"text","text":"b"}`),
				Metrics: fmt.Sprintf(
					`{"context":{"usedTokens":%d},"usageIncomplete":1}`,
					700_000,
				),
				TS: freebuffDesktopTestTS + 1,
			},
			{
				Role:  "assistant",
				Parts: freebuffDesktopTestParts(`{"kind":"text","text":"c"}`),
				Metrics: fmt.Sprintf(
					`{"context":{"usedTokens":%d}}`, 800_000,
				),
				TS: freebuffDesktopTestTS + 2,
			},
		},
	})

	session, _ := store.parse(t, "thread-no-peak")

	assert.Empty(t, session.UsageEvents)
	assert.False(t, session.HasPeakContextTokens)
	assert.Zero(t, session.PeakContextTokens,
		"occupancy alone is never a billed prompt")
	assert.False(t, session.HasTotalOutputTokens,
		"no attributable turn means no session output total is claimed")
	assert.Zero(t, session.TotalOutputTokens)
}

// TestFreebuffDesktopSessionOutputTokensAreThePerTurnSum pins the session-level
// output total to the turns the app could attribute. The store keeps counters
// per turn and no session total of its own, so the parser rolls the turn counts
// up itself. A turn the app could not attribute must not be added, and the
// peak prompt must still be the largest billed one.
func TestFreebuffDesktopSessionOutputTokensAreThePerTurnSum(t *testing.T) {
	root := newFreebuffDesktopTestRoot(t)
	store := newFreebuffDesktopTestStore(t, root, "demo")
	store.write(t, freebuffDesktopTestThread{
		ID: "thread-output-total", Title: "Output total",
		Model:     "z-ai/glm-5.3-flash",
		CreatedAt: freebuffDesktopTestTS, Outcome: "completed",
		Messages: []freebuffDesktopTestMessage{
			{
				Role:  "assistant",
				Parts: freebuffDesktopTestParts(`{"kind":"text","text":"first"}`),
				Metrics: freebuffDesktopTestMetrics(
					1_842_018, 1_718_912, 65_241, "0", false,
				),
				TS: freebuffDesktopTestTS,
			},
			{
				Role:  "assistant",
				Parts: freebuffDesktopTestParts(`{"kind":"text","text":"second"}`),
				Metrics: fmt.Sprintf(
					`{"context":{"usedTokens":%d,"windowTokens":1000000},`+
						`"usage":{"inputTokens":4000,"cachedInputTokens":900,`+
						`"cacheCreationInputTokens":1000,"outputTokens":30},`+
						`"costUsd":0,"usageIncomplete":0}`,
					freebuffDesktopTestOccupancy,
				),
				TS: freebuffDesktopTestTS + 1,
			},
			{
				// Counters the app could not attribute: they reach neither the
				// session total nor the peak.
				Role:  "assistant",
				Parts: freebuffDesktopTestParts(`{"kind":"text","text":"third"}`),
				Metrics: freebuffDesktopTestMetrics(
					900_000, 800_000, 40, "0", true,
				),
				TS: freebuffDesktopTestTS + 2,
			},
		},
	})

	session, _ := store.parse(t, "thread-output-total")

	require.Len(t, session.UsageEvents, 2)
	assert.True(t, session.HasTotalOutputTokens)
	assert.Equal(t, 65_241+30, session.TotalOutputTokens,
		"the session total is the sum of the attributable turns")
	assert.NotEqual(t, 65_241+30+40, session.TotalOutputTokens,
		"a turn the app could not attribute contributes nothing")

	// Adding the session total leaves peak context exactly as the turn
	// counters alone make it: the first turn's 1,842,018-token prompt, which
	// is larger than the second turn's 4,000 input plus 1,000 written to
	// cache, and never the occupancy or the unattributable turn's 900,000.
	assert.True(t, session.HasPeakContextTokens)
	assert.Equal(t, 1_842_018, session.PeakContextTokens)
	assert.NotEqual(t, freebuffDesktopTestOccupancy, session.PeakContextTokens)
	assert.NotEqual(t, 900_000, session.PeakContextTokens)
}

func TestFreebuffDesktopModelResolution(t *testing.T) {
	root := newFreebuffDesktopTestRoot(t)
	store := newFreebuffDesktopTestStore(t, root, "demo")
	assistant := func(text string) []freebuffDesktopTestMessage {
		return []freebuffDesktopTestMessage{{
			Role:    "assistant",
			Parts:   freebuffDesktopTestParts(`{"kind":"text","text":"` + text + `"}`),
			Metrics: freebuffDesktopTestMetrics(10, 5, 2, "0", false),
			TS:      freebuffDesktopTestTS,
		}}
	}
	store.write(t,
		freebuffDesktopTestThread{
			ID: "thread-direct", Title: "Direct", CreatedAt: freebuffDesktopTestTS,
			Model: "z-ai/glm-5.3-flash", Outcome: "completed",
			Messages: assistant("a"),
		},
		freebuffDesktopTestThread{
			ID: "thread-alias", Title: "Alias", CreatedAt: freebuffDesktopTestTS,
			// A digest alias is not a model name, so it falls through to the
			// run state's agent template.
			Model:   "m-00032eaeec",
			Outcome: "completed",
			HarnessState: freebuffDesktopTestRunState(
				"freebuff-desktop-thread-local-v3", "upstage/solar-pro4", nil,
			),
			Messages: assistant("b"),
		},
		freebuffDesktopTestThread{
			ID: "thread-digest-deadend", Title: "Digest dead end",
			CreatedAt: freebuffDesktopTestTS,
			// No step names a model, but the thread's own column
			// records a digest alias, which is the model's stable
			// identity, so that key is what the thread reports.
			Model:   "m-22ff70c712",
			Outcome: "completed",
			HarnessState: freebuffDesktopTestRunState(
				"freebuff-desktop-thread-local-v3", "m-00032eaeec", nil,
			),
			Messages: assistant("c"),
		},
		freebuffDesktopTestThread{
			ID: "thread-encrypted", Title: "Encrypted",
			CreatedAt: freebuffDesktopTestTS,
			// Both the thread column and the template hold an opaque gateway
			// pointer, so the agent template id stands in for the model.
			Model:   "fbm1.AAEAAUPlPCIL-dcRP30x0Dhx0NhwejQ8y7cmALZU6",
			Outcome: "completed",
			HarnessState: freebuffDesktopTestRunState(
				"freebuff-desktop-thread-local-v3",
				"fbm1.AAEAAUPrd0axwfHo-58Gv0MPf-q_MpzpXqudfcXtx", nil,
			),
			Messages: assistant("d"),
		},
		freebuffDesktopTestThread{
			ID: "thread-byok", Title: "BYOK",
			CreatedAt: freebuffDesktopTestTS,
			// A BYOK connection names a model directly and outranks the
			// template even though the thread column is an alias.
			Model:   "m-00032eaeec",
			Outcome: "completed",
			HarnessState: freebuffDesktopTestByokRunState(
				"freebuff-desktop-thread-local-v3", "anthropic/claude-sonnet-4-5",
				"upstage/solar-pro4",
			),
			Messages: assistant("e"),
		},
		freebuffDesktopTestThread{
			ID: "thread-byok-opaque", Title: "BYOK pointer",
			CreatedAt: freebuffDesktopTestTS,
			// An opaque BYOK model is skipped like any other pointer, so the
			// template catalog still gets its turn.
			Model:   "m-00032eaeec",
			Outcome: "completed",
			HarnessState: freebuffDesktopTestByokRunState(
				"freebuff-desktop-thread-local-v3",
				"fbm1.AAEAAUPrd0axwfHo-58Gv0MPf-q_MpzpXqudfcXtx",
				"upstage/solar-pro4",
			),
			Messages: assistant("f"),
		},
		freebuffDesktopTestThread{
			ID: "thread-null-model", Title: "No model",
			CreatedAt: freebuffDesktopTestTS, Outcome: "completed",
			Messages: assistant("g"),
		},
	)

	direct, _ := store.parse(t, "thread-direct")
	require.Len(t, direct.UsageEvents, 1)
	assert.Equal(t, "z-ai/glm-5.3-flash", direct.UsageEvents[0].Model)

	alias, aliasMessages := store.parse(t, "thread-alias")
	require.Len(t, alias.UsageEvents, 1)
	assert.Equal(t, "upstage/solar-pro4", alias.UsageEvents[0].Model)
	assert.Equal(t, "upstage/solar-pro4", aliasMessages[0].Model)

	byok, _ := store.parse(t, "thread-byok")
	require.Len(t, byok.UsageEvents, 1)
	assert.Equal(t, "anthropic/claude-sonnet-4-5", byok.UsageEvents[0].Model,
		"a BYOK inference model outranks the template catalog")

	// The guard is not confined to the thread column: a pointer found mid-chain
	// is skipped the same way and resolution continues.
	byokPointer, _ := store.parse(t, "thread-byok-opaque")
	require.Len(t, byokPointer.UsageEvents, 1)
	assert.Equal(t, "upstage/solar-pro4", byokPointer.UsageEvents[0].Model,
		"an opaque BYOK model falls through to the template catalog")

	// No step names a model. A digest alias is the model's stable
	// identity, so the thread's own key is reported and its tokens
	// stay attributed to a distinct model row.
	digest, _ := store.parse(t, "thread-digest-deadend")
	require.Len(t, digest.UsageEvents, 1)
	assert.Equal(t, "m-22ff70c712", digest.UsageEvents[0].Model,
		"a thread whose own column records a digest alias reports that key")
	assert.Equal(t, 5, digest.UsageEvents[0].InputTokens)

	// An encrypted blob is not deterministic, so it cannot identify
	// a model and the run state's agent type stands in. Its tokens
	// still land.
	encrypted, _ := store.parse(t, "thread-encrypted")
	require.Len(t, encrypted.UsageEvents, 1)
	assert.Equal(t,
		"freebuff-desktop-thread-local-v3", encrypted.UsageEvents[0].Model,
		"an encrypted blob leaves only the agent template id")
	assert.Equal(t, 5, encrypted.UsageEvents[0].InputTokens)

	// A thread with no run state at all records no agent type, so there is
	// nothing to fall back to.
	noModel, _ := store.parse(t, "thread-null-model")
	require.Len(t, noModel.UsageEvents, 1)
	assert.Empty(t, noModel.UsageEvents[0].Model)
	assert.Equal(t, 5, noModel.UsageEvents[0].InputTokens)
}

// TestFreebuffDesktopOpaqueModelKeepsTheUsageRowReportable covers the common
// store shape: most threads carry a gateway pointer rather than a model name.
// Usage reporting counts only rows that name a model, so an empty model here
// would leave those turns' tokens and cost stored and invisible.
func TestFreebuffDesktopOpaqueModelKeepsTheUsageRowReportable(t *testing.T) {
	root := newFreebuffDesktopTestRoot(t)
	store := newFreebuffDesktopTestStore(t, root, "demo")
	store.write(t, freebuffDesktopTestThread{
		ID: "thread-reportable", Title: "Reportable",
		Model:   "m-00032eaeec",
		Outcome: "completed",
		HarnessState: freebuffDesktopTestRunState(
			"freebuff-desktop-thread-local-v3", "m-22ff70c712", nil,
		),
		Messages: []freebuffDesktopTestMessage{{
			Role:    "assistant",
			Parts:   freebuffDesktopTestParts(`{"kind":"text","text":"hi"}`),
			Metrics: freebuffDesktopTestMetrics(4_000, 3_000, 120, "0.02", false),
			TS:      freebuffDesktopTestTS,
		}},
	})

	session, messages := store.parse(t, "thread-reportable")

	require.Len(t, session.UsageEvents, 1)
	event := session.UsageEvents[0]
	assert.Equal(t, "m-00032eaeec", event.Model,
		"a thread recorded only as a digest alias reports that key")
	assert.Equal(t, event.Model, messages[0].Model,
		"the turn and its usage row agree on the model")
	assert.NotEmpty(t, event.Model,
		"a usage row without a model is stored but never reported")
	assert.NotContains(t, event.Model, "fbm1.")
	assert.Equal(t, 1_000, event.InputTokens)
	assert.Equal(t, 3_000, event.CacheReadInputTokens)
	require.NotNil(t, event.Cost)
	assert.Equal(t, money.Money{Microdollars: 20_000}, *event.Cost)
}

// TestFreebuffDesktopDigestKeysKeepModelsDistinct covers the reporting
// granularity the digest fallback buys: two threads on different
// gateway models, both recorded only as catalog keys, report two
// distinct models rather than collapsing into one shared
// agent-template bucket.
func TestFreebuffDesktopDigestKeysKeepModelsDistinct(t *testing.T) {
	root := newFreebuffDesktopTestRoot(t)
	store := newFreebuffDesktopTestStore(t, root, "demo")
	assistant := func() []freebuffDesktopTestMessage {
		return []freebuffDesktopTestMessage{{
			Role:    "assistant",
			Parts:   freebuffDesktopTestParts(`{"kind":"text","text":"hi"}`),
			Metrics: freebuffDesktopTestMetrics(10, 5, 2, "0", false),
			TS:      freebuffDesktopTestTS,
		}}
	}
	store.write(t,
		freebuffDesktopTestThread{
			ID: "thread-key-a", Title: "Key A",
			CreatedAt: freebuffDesktopTestTS,
			Model:     "m-7e20df6765", Outcome: "completed",
			HarnessState: freebuffDesktopTestRunState(
				"freebuff-desktop-thread-local-v3", "m-7e20df6765", nil,
			),
			Messages: assistant(),
		},
		freebuffDesktopTestThread{
			ID: "thread-key-b", Title: "Key B",
			CreatedAt: freebuffDesktopTestTS,
			Model:     "m-9a7e098cc1", Outcome: "completed",
			HarnessState: freebuffDesktopTestRunState(
				"freebuff-desktop-thread-local-v3", "m-9a7e098cc1", nil,
			),
			Messages: assistant(),
		},
	)

	first, _ := store.parse(t, "thread-key-a")
	second, _ := store.parse(t, "thread-key-b")

	require.Len(t, first.UsageEvents, 1)
	require.Len(t, second.UsageEvents, 1)
	assert.Equal(t, "m-7e20df6765", first.UsageEvents[0].Model)
	assert.Equal(t, "m-9a7e098cc1", second.UsageEvents[0].Model)
	assert.NotEqual(t, first.UsageEvents[0].Model, second.UsageEvents[0].Model,
		"two gateway models recorded only as keys stay distinct")
}

// TestFreebuffDesktopModelAliasesNameDigestKeys covers the
// alias seam: a thread recorded only as a gateway catalog key
// reports the model an operator-maintained alias names for that
// key. A key with no alias keeps the raw key, and a readable
// model name at any step still wins over an alias, so an alias
// can only ever name an opaque pointer, never mask a name.
func TestFreebuffDesktopModelAliasesNameDigestKeys(t *testing.T) {
	root := newFreebuffDesktopTestRoot(t)
	store := newFreebuffDesktopTestStore(t, root, "demo")
	assistant := func(text string) []freebuffDesktopTestMessage {
		return []freebuffDesktopTestMessage{{
			Role:    "assistant",
			Parts:   freebuffDesktopTestParts(`{"kind":"text","text":"` + text + `"}`),
			Metrics: freebuffDesktopTestMetrics(10, 5, 2, "0", false),
			TS:      freebuffDesktopTestTS,
		}}
	}
	store.write(t,
		freebuffDesktopTestThread{
			ID: "thread-aliased", Title: "Aliased",
			CreatedAt: freebuffDesktopTestTS,
			Model:     "m-7e20df6765", Outcome: "completed",
			HarnessState: freebuffDesktopTestRunState(
				"freebuff-desktop-thread-local-v3", "m-7e20df6765", nil,
			),
			Messages: assistant("a"),
		},
		freebuffDesktopTestThread{
			ID: "thread-unaliased", Title: "Unaliased",
			CreatedAt: freebuffDesktopTestTS,
			Model:     "m-9a7e098cc1", Outcome: "completed",
			HarnessState: freebuffDesktopTestRunState(
				"freebuff-desktop-thread-local-v3", "m-9a7e098cc1", nil,
			),
			Messages: assistant("b"),
		},
		freebuffDesktopTestThread{
			ID: "thread-readable", Title: "Readable",
			CreatedAt: freebuffDesktopTestTS,
			// The template catalog names the model in plain text, and that
			// name differs from the alias written for the thread's opaque
			// column, so the test can tell which one won.
			Model: "m-7e20df6765", Outcome: "completed",
			HarnessState: freebuffDesktopTestRunState(
				"freebuff-desktop-thread-local-v3", "upstage/solar-pro4", nil,
			),
			Messages: assistant("c"),
		},
	)

	aliasDir := t.TempDir()
	seed := modelalias.Load(aliasDir)
	seed.Merge(map[string]string{
		"m-7e20df6765": "z-ai/glm-5.3-flash",
	})
	require.NoError(t, seed.Write(modelalias.AliasesPath(aliasDir)))
	table := modelalias.Load(aliasDir)
	ctx := WithModelAliases(t.Context(), table)

	aliased, aliasedMessages := store.parseCtx(t, ctx, "thread-aliased")
	require.Len(t, aliased.UsageEvents, 1)
	assert.Equal(t, "z-ai/glm-5.3-flash", aliased.UsageEvents[0].Model,
		"an alias names the thread's digest key")
	assert.Equal(t, "z-ai/glm-5.3-flash", aliasedMessages[0].Model,
		"the turn and its usage row agree on the aliased model")

	unaliased, _ := store.parseCtx(t, ctx, "thread-unaliased")
	require.Len(t, unaliased.UsageEvents, 1)
	assert.Equal(t, "m-9a7e098cc1", unaliased.UsageEvents[0].Model,
		"a key with no alias keeps the raw key")

	readable, _ := store.parseCtx(t, ctx, "thread-readable")
	require.Len(t, readable.UsageEvents, 1)
	assert.Equal(t, "upstage/solar-pro4", readable.UsageEvents[0].Model,
		"a readable template model wins over an alias for the thread's key")

	// Without the seam the thread reports its own key, exactly as
	// before the alias feature existed.
	plain, _ := store.parse(t, "thread-aliased")
	require.Len(t, plain.UsageEvents, 1)
	assert.Equal(t, "m-7e20df6765", plain.UsageEvents[0].Model)

	// Every opaque key met is recorded for the operator's file;
	// the operator's existing name is preserved on flush.
	require.NoError(t, table.Flush(aliasDir))
	raw, err := os.ReadFile(modelalias.AliasesPath(aliasDir))
	require.NoError(t, err)
	assert.Contains(t, string(raw), `"m-9a7e098cc1": ""`,
		"a newly seen key is appended blank")
	assert.Contains(t, string(raw), `"m-7e20df6765": "z-ai/glm-5.3-flash"`,
		"an in-memory name survives the flush")
}

func TestFreebuffDesktopModelIsStampedOnToolOnlyTurns(t *testing.T) {
	root := newFreebuffDesktopTestRoot(t)
	store := newFreebuffDesktopTestStore(t, root, "demo")
	store.write(t, freebuffDesktopTestThread{
		ID: "thread-toolonly", Title: "Tool only", Model: "z-ai/glm-5.3-flash",
		CreatedAt: freebuffDesktopTestTS, Outcome: "completed",
		Messages: []freebuffDesktopTestMessage{{
			Role: "assistant",
			Parts: freebuffDesktopTestParts(
				`{"kind":"tool","id":"only","toolName":"run_terminal_command","input":{"command":"go test"}}`,
			),
			Metrics: freebuffDesktopTestMetrics(20, 15, 5, "0", false),
			TS:      freebuffDesktopTestTS,
		}},
	})

	_, messages := store.parse(t, "thread-toolonly")

	require.Len(t, messages, 1)
	assert.True(t, messages[0].HasToolUse)
	assert.Equal(t, "z-ai/glm-5.3-flash", messages[0].Model,
		"a turn with no prose keeps its model attribution")
}

func TestFreebuffDesktopUsageEventDedupKeysAreStable(t *testing.T) {
	root := newFreebuffDesktopTestRoot(t)
	store := newFreebuffDesktopTestStore(t, root, "demo")
	store.write(t, freebuffDesktopTestThread{
		ID: "thread-idempotent", Title: "Idempotent",
		Model: "z-ai/glm-5.3-flash", CreatedAt: freebuffDesktopTestTS,
		Messages: []freebuffDesktopTestMessage{
			{
				Role:    "assistant",
				Parts:   freebuffDesktopTestParts(`{"kind":"text","text":"one"}`),
				Metrics: freebuffDesktopTestMetrics(10, 5, 2, "0", false),
				TS:      freebuffDesktopTestTS,
			},
			{
				Role:    "assistant",
				Parts:   freebuffDesktopTestParts(`{"kind":"text","text":"two"}`),
				Metrics: freebuffDesktopTestMetrics(20, 15, 4, "0", false),
				TS:      freebuffDesktopTestTS + 1,
			},
		},
	})

	first, _ := store.parse(t, "thread-idempotent")
	second, _ := store.parse(t, "thread-idempotent")

	require.Len(t, first.UsageEvents, 2)
	require.Len(t, second.UsageEvents, 2)
	firstKeys := []string{
		first.UsageEvents[0].DedupKey, first.UsageEvents[1].DedupKey,
	}
	assert.Equal(t, []string{
		second.UsageEvents[0].DedupKey, second.UsageEvents[1].DedupKey,
	}, firstKeys)
	assert.NotEqual(t, firstKeys[0], firstKeys[1],
		"each turn gets its own dedup key")
	assert.Contains(t, firstKeys[0], "thread-idempotent")
}

func TestFreebuffDesktopMissingRunStateStillParses(t *testing.T) {
	root := newFreebuffDesktopTestRoot(t)
	store := newFreebuffDesktopTestStore(t, root, "demo")
	store.write(t, freebuffDesktopTestThread{
		ID: "thread-no-state", Title: "No run state",
		Model: "upstage/solar-pro4", CreatedAt: freebuffDesktopTestTS,
		Outcome: "completed",
		Messages: []freebuffDesktopTestMessage{{
			Role: "assistant",
			Parts: freebuffDesktopTestParts(
				`{"kind":"text","text":"hello"}`,
				`{"kind":"tool","id":"lonely","toolName":"list_directory","input":{"path":"."}}`,
			),
			Metrics: freebuffDesktopTestMetrics(30, 20, 6, "0", false),
			TS:      freebuffDesktopTestTS,
		}},
	})

	session, messages := store.parse(t, "thread-no-state")

	require.Len(t, messages, 1)
	require.Len(t, messages[0].ToolCalls, 1)
	assert.Empty(t, messages[0].ToolCalls[0].ResultEvents)
	require.Len(t, session.UsageEvents, 1)
	assert.Equal(t, "upstage/solar-pro4", session.UsageEvents[0].Model)
	assert.Equal(t, 1, session.MessageCount)
}

func TestFreebuffDesktopEmptyThreadYieldsASession(t *testing.T) {
	root := newFreebuffDesktopTestRoot(t)
	store := newFreebuffDesktopTestStore(t, root, "demo")
	store.write(t, freebuffDesktopTestThread{
		ID: "thread-empty", Title: "Draft", CreatedAt: freebuffDesktopTestTS,
	})

	session, messages := store.parse(t, "thread-empty")

	assert.Empty(t, messages)
	assert.Equal(t, 0, session.MessageCount)
	assert.Equal(t, 0, session.UserMessageCount)
	assert.Equal(t, "Draft", session.SessionName)
	assert.Empty(t, session.TerminationStatus,
		"no transcript means nothing to classify")
}

func TestFreebuffDesktopDefaultTitleFallsBackToFirstPrompt(t *testing.T) {
	root := newFreebuffDesktopTestRoot(t)
	store := newFreebuffDesktopTestStore(t, root, "demo")
	store.write(t, freebuffDesktopTestThread{
		ID: "thread-untitled", Title: freebuffDesktopDefaultThreadTitle,
		CreatedAt: freebuffDesktopTestTS,
		Messages: []freebuffDesktopTestMessage{{
			Role:  "user",
			Parts: freebuffDesktopTestParts(`{"kind":"text","text":"Explain the store layout"}`),
			TS:    freebuffDesktopTestTS,
		}},
	})

	session, _ := store.parse(t, "thread-untitled")

	assert.Equal(t, "Explain the store layout", session.SessionName)
}

func TestFreebuffDesktopAttachmentsBecomeMarkerLines(t *testing.T) {
	root := newFreebuffDesktopTestRoot(t)
	store := newFreebuffDesktopTestStore(t, root, "demo")
	store.write(t, freebuffDesktopTestThread{
		ID: "thread-attachments", Title: "Attachments",
		CreatedAt: freebuffDesktopTestTS,
		Messages: []freebuffDesktopTestMessage{{
			Role:  "user",
			Parts: freebuffDesktopTestParts(`{"kind":"text","text":"look"}`),
			Attachments: `[
				{"path":"/tmp/paste-1.png","name":"paste-1.png","kind":"image"},
				{"path":"/tmp/other/diagram.png","name":"diagram.png","kind":"image"},
				{"name":"notes.txt","kind":"file"}
			]`,
			TS: freebuffDesktopTestTS,
		}},
	})

	_, messages := store.parse(t, "thread-attachments")

	require.Len(t, messages, 1)
	content := messages[0].Content
	assert.Contains(t, content, "[Image: paste-1.png]")
	assert.Contains(t, content, "[Image: diagram.png]")
	assert.Contains(t, content, "[File: notes.txt]")
	assert.NotContains(t, content, "/tmp/",
		"an attachment path is a local path and is never stored")
}

func TestFreebuffDesktopProjectJSONSuppliesTheWorkingDirectory(t *testing.T) {
	root := newFreebuffDesktopTestRoot(t)
	store := newFreebuffDesktopTestStore(t, root, "demo")
	require.NoError(t, os.WriteFile(
		filepath.Join(store.projectDir, FreebuffDesktopProjectFileName),
		[]byte(`{"version":1,"projectId":"p","projectPath":"/srv/api","database":`+
			`"`+FreebuffDesktopDBName+`","legacy_signature":"do-not-store"}`),
		0o600,
	))
	store.write(t, freebuffDesktopTestThread{
		ID: "thread-project", Title: "Project", CreatedAt: freebuffDesktopTestTS,
		RootPath: "/ignored/by/sidecar",
		Messages: []freebuffDesktopTestMessage{{
			Role:  "user",
			Parts: freebuffDesktopTestParts(`{"kind":"text","text":"go"}`),
			TS:    freebuffDesktopTestTS,
		}},
	})

	session, _ := store.parse(t, "thread-project")

	assert.Equal(t, "/srv/api", session.Cwd,
		"project.json outranks the projects table")
	assert.Equal(t, "api", session.Project)
}

func TestFreebuffDesktopSecretsBesideTheStoreAreNeverRead(t *testing.T) {
	root := newFreebuffDesktopTestRoot(t)
	store := newFreebuffDesktopTestStore(t, root, "demo")
	const secret = "sk-live-do-not-ingest-this-value"
	for _, name := range []string{
		"state.json",
		"state.json.device-key.json",
		"state.json.session-refunds.json",
		"state.json.orchestrator-lock.sqlite",
		FreebuffDesktopDBName + ".browser.json",
	} {
		require.NoError(t, os.WriteFile(
			filepath.Join(root, name), []byte(secret), 0o600,
		))
	}
	require.NoError(t, os.WriteFile(
		filepath.Join(store.projectDir, "state.json"),
		[]byte(secret), 0o600,
	))
	store.write(t, freebuffDesktopTestThread{
		ID: "thread-secrets", Title: "Secrets", Model: "z-ai/glm-5.3-flash",
		CreatedAt: freebuffDesktopTestTS, Outcome: "completed",
		Messages: []freebuffDesktopTestMessage{
			{
				Role:    "assistant",
				Parts:   freebuffDesktopTestParts(`{"kind":"text","text":"ok"}`),
				Metrics: freebuffDesktopTestMetrics(10, 5, 2, "0", false),
				TS:      freebuffDesktopTestTS,
			},
		},
	})

	session, messages := store.parse(t, "thread-secrets")
	rendered := fmt.Sprintf(
		"%+v %+v %v", session, messages, session.UsageEvents,
	)
	assert.NotContains(t, rendered, secret,
		"auth material beside the store must not reach the archive")
	assert.NotContains(t, rendered, "device-key")
	assert.NotContains(t, rendered, "browser.json")
	// The recorded source identity is the store plus the thread id, never a
	// sibling the parser has no business reading.
	assert.Equal(t, store.dbPath+"#thread-secrets", session.File.Path)
}

// freebuffDesktopTestObservedToolNames is every tool name the desktop app's own
// agent template declares, together with the category each must normalize to.
var freebuffDesktopTestObservedToolNames = map[string]string{
	"ask_questions":         "Tool",
	"code_search":           "Grep",
	"glob":                  "Glob",
	"list_directory":        "Read",
	"preview_click":         "Tool",
	"preview_close":         "Tool",
	"preview_evaluate":      "Tool",
	"preview_logs":          "Tool",
	"preview_navigate":      "Tool",
	"preview_open":          "Tool",
	"preview_resize":        "Tool",
	"preview_screenshot":    "Tool",
	"preview_snapshot":      "Tool",
	"preview_status":        "Tool",
	"preview_wait":          "Tool",
	"read_files":            "Read",
	"read_url":              "Tool",
	"register_preview":      "Tool",
	"run_file_change_hooks": "Tool",
	"run_terminal_command":  "Bash",
	"str_replace":           "Edit",
	"suggest_prompts":       "Tool",
	"web_search":            "Tool",
	"write_file":            "Write",
	"write_todos":           "Tool",
}

// TestFreebuffDesktopSessionTotalsAreTheEventAggregate pins the session totals
// to the rollup of the very events the parser emits. Nothing downstream can
// reconstruct them: the sync layer's event-derived reconciliation treats
// events whose Source is "session" as authoritative summaries and skips them,
// and every event this provider emits carries that Source. A refactor that
// stops deriving the totals here would therefore store zeros, which only this
// comparison can catch.
func TestFreebuffDesktopSessionTotalsAreTheEventAggregate(t *testing.T) {
	root := newFreebuffDesktopTestRoot(t)
	store := newFreebuffDesktopTestStore(t, root, "demo")
	store.write(t, freebuffDesktopTestThread{
		ID: "thread-aggregate", Title: "Aggregate",
		Model: "z-ai/glm-5.3-flash", CreatedAt: freebuffDesktopTestTS,
		Outcome: "completed",
		Messages: []freebuffDesktopTestMessage{
			{
				Role:  "assistant",
				Parts: freebuffDesktopTestParts(`{"kind":"text","text":"first"}`),
				Metrics: fmt.Sprintf(
					`{"context":{"usedTokens":%d,"windowTokens":1000000},`+
						`"usage":{"inputTokens":9000,"cachedInputTokens":7000,`+
						`"cacheCreationInputTokens":500,"outputTokens":120},`+
						`"costUsd":0,"usageIncomplete":0}`,
					freebuffDesktopTestOccupancy,
				),
				TS: freebuffDesktopTestTS,
			},
			{
				Role:  "assistant",
				Parts: freebuffDesktopTestParts(`{"kind":"text","text":"second"}`),
				Metrics: fmt.Sprintf(
					`{"context":{"usedTokens":%d,"windowTokens":1000000},`+
						`"usage":{"inputTokens":2000,"cachedInputTokens":0,`+
						`"cacheCreationInputTokens":0,"outputTokens":30},`+
						`"costUsd":0,"usageIncomplete":0}`,
					freebuffDesktopTestOccupancy,
				),
				TS: freebuffDesktopTestTS + 1,
			},
			{
				// Counters the app could not attribute: they reach neither
				// total, so the aggregate below stays the two emitted events.
				Role:  "assistant",
				Parts: freebuffDesktopTestParts(`{"kind":"text","text":"third"}`),
				Metrics: freebuffDesktopTestMetrics(
					700_000, 690_000, 999, "0", true,
				),
				TS: freebuffDesktopTestTS + 2,
			},
		},
	})

	session, _ := store.parse(t, "thread-aggregate")

	require.Len(t, session.UsageEvents, 2)
	totalOut, hasOut, peak, hasPeak := UsageEventTokenAggregate(
		session.UsageEvents,
	)
	assert.Equal(t, hasOut, session.HasTotalOutputTokens)
	assert.Equal(t, totalOut, session.TotalOutputTokens)
	assert.Equal(t, hasPeak, session.HasPeakContextTokens)
	assert.Equal(t, peak, session.PeakContextTokens)
	// The unattributable turn's counters are absent from both rollups, so the
	// comparison above cannot pass by counting the whole thread.
	assert.Equal(t, 120+30, session.TotalOutputTokens)
	// The first turn's prompt: 9,000 input of which 7,000 is cached, so the
	// billable input is 2,000, plus the 7,000 read from cache and the 500
	// written to it. The second turn's 2,000 prompt is smaller.
	assert.Equal(t, 9_000-7_000+7_000+500, session.PeakContextTokens)
}

// TestFreebuffDesktopSessionTotalsAreAbsentWithoutEmittedEvents is the other
// half of the pin: a thread with no attributable turn must claim neither total,
// so the aggregate comparison above cannot pass on a zero-and-absent pair.
func TestFreebuffDesktopSessionTotalsAreAbsentWithoutEmittedEvents(t *testing.T) {
	root := newFreebuffDesktopTestRoot(t)
	store := newFreebuffDesktopTestStore(t, root, "demo")
	store.write(t, freebuffDesktopTestThread{
		ID: "thread-no-events", Title: "No events",
		Model: "z-ai/glm-5.3-flash", CreatedAt: freebuffDesktopTestTS,
		Outcome: "completed",
		Messages: []freebuffDesktopTestMessage{{
			Role:  "assistant",
			Parts: freebuffDesktopTestParts(`{"kind":"text","text":"a"}`),
			Metrics: freebuffDesktopTestMetrics(
				900_000, 890_000, 500, "0", true,
			),
			TS: freebuffDesktopTestTS,
		}},
	})

	session, _ := store.parse(t, "thread-no-events")

	require.Empty(t, session.UsageEvents)
	totalOut, hasOut, peak, hasPeak := UsageEventTokenAggregate(
		session.UsageEvents,
	)
	assert.False(t, hasOut)
	assert.False(t, hasPeak)
	assert.Zero(t, totalOut)
	assert.Zero(t, peak)
	assert.Equal(t, hasOut, session.HasTotalOutputTokens)
	assert.Zero(t, session.TotalOutputTokens)
	assert.Equal(t, hasPeak, session.HasPeakContextTokens)
	assert.Zero(t, session.PeakContextTokens)
}

func TestFreebuffDesktopObservedToolNamesMapToCategories(t *testing.T) {
	for name, want := range freebuffDesktopTestObservedToolNames {
		assert.Equalf(t, want, NormalizeToolCategory(name), "tool %q", name)
	}
}

func TestFreebuffDesktopContextOccupancyNeverFeedsATokenTotal(t *testing.T) {
	// The occupancy this turn reports, distinct from its billed prompt so the
	// two cannot be confused.
	const occupancy = 88_824
	root := newFreebuffDesktopTestRoot(t)
	store := newFreebuffDesktopTestStore(t, root, "demo")
	store.write(t, freebuffDesktopTestThread{
		ID: "thread-occupancy", Title: "Occupancy", Model: "z-ai/glm-5.3-flash",
		CreatedAt: freebuffDesktopTestTS, Outcome: "completed",
		Messages: []freebuffDesktopTestMessage{{
			Role:  "assistant",
			Parts: freebuffDesktopTestParts(`{"kind":"text","text":"a"}`),
			// Occupancy is 88,824 while the request counters total far less;
			// only the request counters may be used.
			Metrics: fmt.Sprintf(
				`{"context":{"usedTokens":%d,`+
					`"compactionThresholdTokens":320000,"windowTokens":1000000},`+
					`"usage":{"inputTokens":1000,"cachedInputTokens":900,`+
					`"outputTokens":50,"totalTokens":1050},"costUsd":0}`,
				occupancy,
			),
			TS: freebuffDesktopTestTS,
		}},
	})

	session, _ := store.parse(t, "thread-occupancy")

	require.Len(t, session.UsageEvents, 1)
	event := session.UsageEvents[0]
	assert.Equal(t, 100, event.InputTokens)
	assert.Equal(t, 900, event.CacheReadInputTokens)
	assert.Equal(t, 50, event.OutputTokens)
	// The peak is the 1,000-token request prompt, not the 88,824-token
	// occupancy the store records beside it.
	assert.True(t, session.HasPeakContextTokens)
	assert.Equal(t, 1_000, session.PeakContextTokens)
	assert.NotEqual(t, occupancy, session.PeakContextTokens,
		"a turn that bills 1,000 tokens never had 88,824 tokens of context")
	assert.NotContains(t, fmt.Sprint(event), "88824")
}

func TestFreebuffDesktopAbortOutcomesAreNotClean(t *testing.T) {
	for outcome, want := range map[string]TerminationStatus{
		"error":     TerminationTruncated,
		"stopped":   TerminationTruncated,
		"completed": TerminationClean,
	} {
		t.Run(outcome, func(t *testing.T) {
			root := newFreebuffDesktopTestRoot(t)
			store := newFreebuffDesktopTestStore(t, root, "demo")
			store.write(t, freebuffDesktopTestThread{
				ID: "thread-outcome", Title: "Outcome", Outcome: outcome,
				CreatedAt: freebuffDesktopTestTS,
				Messages: []freebuffDesktopTestMessage{{
					Role:  "assistant",
					Parts: freebuffDesktopTestParts(`{"kind":"text","text":"done"}`),
					TS:    freebuffDesktopTestTS,
				}},
			})

			session, _ := store.parse(t, "thread-outcome")

			assert.Equal(t, want, session.TerminationStatus)
			assert.Equal(t, outcome != "completed", session.TerminationStatusFromSource,
				"a recorded outcome survives reconciliation; an inferred one may be recomputed")
		})
	}
}

func TestFreebuffDesktopHistoryContentIsRenderedVerbatim(t *testing.T) {
	assert.Equal(t, `[{"type":"json","value":7}]`,
		freebuffDesktopToolResultContent([]jsontext.Value{
			jsontext.Value(`[{"type":"json","value":7}]`),
		}),
	)
	assert.Empty(t,
		freebuffDesktopToolResultContent([]jsontext.Value{
			jsontext.Value("null"),
		}),
	)
	assert.Empty(t, freebuffDesktopToolResultContent(nil))
}
