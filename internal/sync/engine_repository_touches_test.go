package sync

import (
	"database/sql"
	"encoding/json"
	"encoding/json/jsontext"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
	"go.kenn.io/agentsview/internal/sync/syncfixture"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestRepositoryTouchesSyncAndExport(t *testing.T) {
	for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
		for _, rebuild := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/rebuild=%t", policy, rebuild), func(t *testing.T) {
				root := t.TempDir()
				app, docs := filepath.Join(root, "app"), filepath.Join(root, "docs")
				lib := filepath.Join(app, "lib")
				for _, name := range []string{app, docs} {
					require.NoError(t, os.MkdirAll(filepath.Join(name, ".git"), 0o755))
					require.NoError(t, os.WriteFile(filepath.Join(name, ".git", "config"), []byte(fmt.Sprintf("[remote \"origin\"]\nurl = https://example.com/%s.git\n", filepath.Base(name))), 0o644))
				}
				require.NoError(t, os.Mkdir(lib, 0o755))
				sources := filepath.Join(root, "sources", "project")
				require.NoError(t, os.MkdirAll(sources, 0o755))
				source := filepath.Join(sources, "session.jsonl")
				builder := testjsonl.NewSessionBuilder()
				builder.AddRaw(testjsonl.ClaudeUserJSON("first", "2026-07-28T12:00:00Z", app))
				builder.AddRaw(testjsonl.ClaudeAssistantJSON([]map[string]any{
					{"type": "tool_use", "id": "app", "name": "Read", "input": map[string]any{"file_path": filepath.Join(app, "file")}},
					{"type": "tool_use", "id": "lib", "name": "Edit", "input": map[string]any{"workdir": app, "file_path": filepath.Join(lib, "file")}},
				}, "2026-07-28T12:01:00Z"))
				builder.AddClaudeAssistantUsage("2026-07-28T12:01:01Z", "first answer", testjsonl.ClaudeAssistantUsage{MessageID: "m1", RequestID: "r1", Model: "model-a", OutputTokens: 5})
				builder.AddRaw(testjsonl.ClaudeUserJSON("second", "2026-07-28T13:02:00Z", app))
				builder.AddRaw(testjsonl.ClaudeAssistantJSON([]map[string]any{{"type": "tool_use", "id": "docs", "name": "Edit", "input": map[string]any{"file_path": filepath.Join(docs, "file")}}}, "2026-07-28T13:03:00Z"))
				builder.AddClaudeAssistantUsage("2026-07-28T13:03:01Z", "second answer", testjsonl.ClaudeAssistantUsage{MessageID: "m2", RequestID: "r2", Model: "model-a", OutputTokens: 7})
				builder.AddRaw(testjsonl.ClaudeUserJSON("third", "2026-07-28T14:04:00Z", app))
				builder.AddClaudeAssistantUsage("2026-07-28T14:05:00Z", "third answer", testjsonl.ClaudeAssistantUsage{MessageID: "m3", RequestID: "r3", Model: "model-a", OutputTokens: 3})
				builder.AddRaw(testjsonl.ClaudeUserJSON("fourth", "2026-07-28T15:04:00Z", app))
				builder.AddRaw(testjsonl.ClaudeAssistantJSON([]map[string]any{{"type": "tool_use", "id": "docs_read", "name": "Read", "input": map[string]any{"file_path": filepath.Join(docs, "file")}}}, "2026-07-28T15:04:30Z"))
				builder.AddClaudeAssistantUsage("2026-07-28T15:05:00Z", "fourth answer", testjsonl.ClaudeAssistantUsage{MessageID: "m4", RequestID: "r4", Model: "model-a", OutputTokens: 11})
				body := builder.String()
				require.NoError(t, os.WriteFile(source, []byte(body), 0o644))
				database := openTestDB(t)
				require.NoError(t, database.ConfigureArtifactLocalMachine(t.Context(), "0123456789abcdef0123456789abcdef"))
				engine := NewEngine(t.Context(), database, EngineConfig{Machine: "local", ArchiveContent: policy, AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {filepath.Join(root, "sources")}}})
				t.Cleanup(engine.Close)
				require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
				var checkpoint string
				if policy == config.ArchiveContentFull && !rebuild {
					page, err := database.ExportConversationChanges(t.Context(), db.ConversationExportOptions{ToolSummaries: true, Repositories: true})
					require.NoError(t, err)
					require.NotEmpty(t, page.Checkpoint)
					checkpoint = page.Checkpoint
				}
				require.NoError(t, os.Mkdir(filepath.Join(lib, ".git"), 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(lib, ".git", "config"), []byte("[remote \"origin\"]\nurl = https://example.com/lib.git\n"), 0o644))
				require.NoError(t, os.Remove(filepath.Join(docs, ".git", "config")))
				require.NoError(t, os.Remove(filepath.Join(docs, ".git")))
				require.NoError(t, os.Remove(docs))
				if rebuild {
					stats := engine.ResyncAll(t.Context(), nil)
					require.True(t, stats.ArchiveRebuilt)
				} else {
					engine.writer.ProjectIdentityCache = nil
					require.NoError(t, engine.ReparsePathsContext(t.Context(), []string{source}))
				}
				if checkpoint != "" {
					page, err := database.ExportConversationChanges(t.Context(), db.ConversationExportOptions{ToolSummaries: true, Repositories: true, Checkpoint: checkpoint})
					require.NoError(t, err)
					require.Len(t, page.Changes, 1)
					assert.Equal(t, "tool_summary", page.Changes[0].Type)
					labels := []string{}
					for _, ref := range page.Changes[0].Repositories {
						labels = append(labels, ref.DisplayLabel)
					}
					assert.Equal(t, []string{"app", "lib", "docs"}, labels)
				}
				var touches string
				require.NoError(t, database.Reader().QueryRowContext(t.Context(), `SELECT repository_touches FROM tool_calls WHERE session_id='session' AND call_index=1`).Scan(&touches))
				assert.Contains(t, touches, "example.com/app")
				assert.Contains(t, touches, "example.com/lib")
				date := time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC)
				day, err := database.ExportReportingDay(t.Context(), db.ReportingExportOptions{Date: date, Now: date.Add(24 * time.Hour), SchemaVersion: export.ReportingTouchSchemaVersion, ByMachine: true})
				require.NoError(t, err)
				for hour, want := range map[int]map[string]int64{12: {"lib": 5}, 13: {"docs": 7}, 14: {"app": 3}, 15: {"app": 11}} {
					usage := map[string]int64{}
					for _, row := range day.Hours[hour].Usage.ByProject {
						usage[row.Project] += row.OutputTokens
					}
					assert.Equal(t, want, usage)
				}
				catalog := map[string]bool{}
				for _, entry := range day.Hours[12].Joint.Projects {
					catalog[entry.DisplayLabel] = true
				}
				assert.True(t, catalog["app"])
				assert.True(t, catalog["lib"])
				encoded, err := json.Marshal(day)
				require.NoError(t, err)
				assert.NotContains(t, string(encoded), "local_ancestor_root_keys")
			})
		}
	}
}

func TestObserveRepositoryTouchesAntigravityCLI(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"app", "lib", "docs"} {
		repo := filepath.Join(root, name)
		require.NoError(t, os.MkdirAll(filepath.Join(repo, ".git"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(repo, ".git", "config"), []byte("[remote \"origin\"]\nurl = https://example.com/"+name+".git\n"), 0o644))
	}
	resolvedSession := func(t *testing.T, database *db.DB, id string) {
		t.Helper()
		require.NoError(t, database.UpsertProjectIdentityObservation(t.Context(), export.ProjectIdentityObservation{
			SessionID: id, Project: "app", Machine: "local", RootPath: filepath.Join(root, "app"),
			GitRemote: "https://example.com/app.git", ObservedAt: time.Now(),
		}))
	}

	t.Run("structured path extraction", func(t *testing.T) {
		database := openTestDB(t)
		e := NewEngine(t.Context(), database, EngineConfig{Machine: "local"})
		t.Cleanup(e.Close)
		msgs := []db.Message{{ToolCalls: []db.ToolCall{
			{ToolName: "read_file", Category: "Read", InputJSON: fmt.Sprintf(`{"Path":%q}`, filepath.Join(root, "docs", "README.md"))},
			{ToolName: "edit_file", Category: "Edit", InputJSON: fmt.Sprintf(`{"Path":%q,"Target":"a","Replacement":"b"}`, filepath.Join(root, "lib", "main.go"))},
			{ToolName: "write_file", Category: "Write", InputJSON: fmt.Sprintf(`{"Path":%q,"Content":"ok"}`, filepath.Join(root, "app", "new.go"))},
			{ToolName: "view_file", Category: "Read", InputJSON: fmt.Sprintf(`{"AbsolutePath":%q}`, filepath.Join(root, "docs", "spec.md"))},
			{ToolName: "view_file", Category: "Read", InputJSON: fmt.Sprintf(`{"AbsolutePathURI":%q}`, (&url.URL{Scheme: "file", Path: "/" + strings.TrimPrefix(filepath.ToSlash(filepath.Join(root, "lib", "doc.md")), "/")}).String())},
			{ToolName: "write_to_file", Category: "Write", InputJSON: fmt.Sprintf(`{"TargetFile":%q}`, filepath.Join(root, "lib", "created.go"))},
			{ToolName: "list_dir", Category: "Other", InputJSON: fmt.Sprintf(`{"DirectoryPath":%q}`, filepath.Join(root, "docs"))},
			{ToolName: "grep_search", Category: "Grep", InputJSON: fmt.Sprintf(`{"SearchPath":%q,"Query":"foo"}`, filepath.Join(root, "docs"))},
			{ToolName: "run_command", Category: "Bash", InputJSON: `{"CommandLine":"cd lib && ls"}`},
			{ToolName: "run_command", Category: "Bash", InputJSON: fmt.Sprintf(`{"CommandLine":"go test ./...","Cwd":%q}`, filepath.Join(root, "lib"))},
		}}}
		require.NoError(t, e.writer.ObserveRepositoryTouches(t.Context(), db.Session{ID: "ag", Agent: string(parser.AgentAntigravityCLI), Machine: "local", Cwd: filepath.Join(root, "app")}, msgs))
		assert.Equal(t, []string{"docs"}, syncfixture.TouchLabels(msgs[0].ToolCalls[0]))
		assert.Equal(t, []string{"lib"}, syncfixture.TouchLabels(msgs[0].ToolCalls[1]))
		assert.Equal(t, []string{"app"}, syncfixture.TouchLabels(msgs[0].ToolCalls[2]))
		assert.Equal(t, []string{"docs"}, syncfixture.TouchLabels(msgs[0].ToolCalls[3]))
		assert.Equal(t, []string{"lib"}, syncfixture.TouchLabels(msgs[0].ToolCalls[4]))
		assert.Equal(t, []string{"lib"}, syncfixture.TouchLabels(msgs[0].ToolCalls[5]))
		assert.Equal(t, []string{"docs"}, syncfixture.TouchLabels(msgs[0].ToolCalls[6]))
		assert.Equal(t, []string{"docs"}, syncfixture.TouchLabels(msgs[0].ToolCalls[7]))
		assert.Empty(t, msgs[0].ToolCalls[8].RepositoryTouches, "free-form CommandLine text must not be scraped")
		assert.Equal(t, []string{"lib"}, syncfixture.TouchLabels(msgs[0].ToolCalls[9]))
	})

	for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
		t.Run("reporting/"+string(policy), func(t *testing.T) {
			database := openTestDB(t)
			database.SetArchiveContent(policy)
			require.NoError(t, database.ConfigureArtifactLocalMachine(t.Context(), "0123456789abcdef0123456789abcdef"))
			engine := NewEngine(t.Context(), database, EngineConfig{Machine: "local", ArchiveContent: policy})
			t.Cleanup(engine.Close)
			start := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)
			appDir := filepath.Join(root, "app")
			ord1, ord3 := 1, 3
			write := sessionwrite.PendingWrite{
				Sess: parser.ParsedSession{
					ID: "antigravity-cli:s1", Agent: parser.AgentAntigravityCLI, Machine: "local",
					Project: "app", Cwd: appDir, StartCwd: appDir, StartedAt: start, EndedAt: start.Add(3 * time.Minute),
					MessageCount: 4, UserMessageCount: 2,
				},
				Msgs: []parser.ParsedMessage{
					// Reply 1: read_file in docs does not steal a reply from resolved app.
					{Ordinal: 0, Role: parser.RoleUser, Content: "check docs", Timestamp: start},
					{Ordinal: 1, Role: parser.RoleAssistant, Content: "checked", HasToolUse: true, Timestamp: start.Add(time.Minute), Model: "model-a", ToolCalls: []parser.ParsedToolCall{
						{ToolUseID: "ag1", ToolName: "read_file", Category: "Read", InputJSON: fmt.Sprintf(`{"Path":%q}`, filepath.Join(root, "docs", "README.md"))},
					}},
					// Reply 2: edit_file in lib followed by read_file in docs attributes to lib.
					{Ordinal: 2, Role: parser.RoleUser, Content: "edit lib", Timestamp: start.Add(2 * time.Minute)},
					{Ordinal: 3, Role: parser.RoleAssistant, Content: "edited", HasToolUse: true, Timestamp: start.Add(3 * time.Minute), Model: "model-a", ToolCalls: []parser.ParsedToolCall{
						{ToolUseID: "ag2", ToolName: "edit_file", Category: "Edit", InputJSON: fmt.Sprintf(`{"Path":%q,"Target":"a","Replacement":"b"}`, filepath.Join(root, "lib", "main.go"))},
						{ToolUseID: "ag3", ToolName: "read_file", Category: "Read", InputJSON: fmt.Sprintf(`{"Path":%q}`, filepath.Join(root, "docs", "README.md"))},
					}},
				},
				// Native Antigravity CLI emits usage_events (leaving msg.TokenUsage empty).
				UsageEvents: []parser.ParsedUsageEvent{
					{SessionID: "antigravity-cli:s1", MessageOrdinal: &ord1, Source: "generation", Model: "model-a", OutputTokens: 10, OccurredAt: start.Add(time.Minute).Format(time.RFC3339Nano)},
					{SessionID: "antigravity-cli:s1", MessageOrdinal: &ord3, Source: "generation", Model: "model-a", OutputTokens: 20, OccurredAt: start.Add(3 * time.Minute).Format(time.RFC3339Nano)},
				},
			}
			outcome := engine.writer.WriteBatchWithOutcome([]sessionwrite.PendingWrite{write}, sessionwrite.ModeDefault, true)
			require.Zero(t, outcome.FailedSessions)
			require.Equal(t, 1, outcome.WrittenSessions)
			resolvedSession(t, database, write.Sess.ID)

			day, err := database.ExportReportingDay(t.Context(), db.ReportingExportOptions{
				Date: start.Truncate(24 * time.Hour), Now: start.Add(24 * time.Hour),
				SchemaVersion: export.ReportingTouchSchemaVersion, ByMachine: true,
			})
			require.NoError(t, err)
			got := map[string]int64{}
			for _, row := range day.Hours[12].Usage.ByProject {
				got[row.Project] += row.OutputTokens
			}
			assert.Equal(t, map[string]int64{"app": 10, "lib": 20}, got)
		})
	}

	t.Run("native parsed usage events", func(t *testing.T) {
		database := openTestDB(t)
		require.NoError(t, database.ConfigureArtifactLocalMachine(t.Context(), "0123456789abcdef0123456789abcdef"))
		agyDir := filepath.Join(t.TempDir(), "antigravity-cli")
		convID := "11111111-2222-3333-4444-555555555555"
		require.NoError(t, os.MkdirAll(filepath.Join(agyDir, "conversations"), 0o755))
		require.NoError(t, os.MkdirAll(filepath.Join(agyDir, "cache"), 0o755))
		appDir := filepath.Join(root, "app")
		cacheJSON, err := json.Marshal(map[string]string{appDir: convID})
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(agyDir, "cache", "last_conversations.json"), cacheJSON, 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(agyDir, "conversations", convID+".pb"), []byte("encrypted"), 0o644))

		readArgs, err := json.Marshal(map[string]string{"Path": filepath.Join(root, "docs", "README.md")})
		require.NoError(t, err)
		editArgs, err := json.Marshal(map[string]string{"Path": filepath.Join(root, "lib", "main.go"), "Target": "a", "Replacement": "b"})
		require.NoError(t, err)
		trajectory := fmt.Sprintf(`{
			"trajectoryId": "traj-1",
			"cascadeId": %q,
			"steps": [
				{"type":"CORTEX_STEP_TYPE_USER_INPUT","status":"STATUS_COMPLETED","metadata":{"createdAt":"2026-07-28T12:00:00Z"},"userInput":{"userResponse":"check docs"}},
				{"type":"CORTEX_STEP_TYPE_PLANNER_RESPONSE","status":"STATUS_COMPLETED","metadata":{"createdAt":"2026-07-28T12:01:00Z"},"plannerResponse":{"response":"checked","toolCalls":[{"id":"ag1","name":"read_file","argumentsJson":%q}]}},
				{"type":"CORTEX_STEP_TYPE_USER_INPUT","status":"STATUS_COMPLETED","metadata":{"createdAt":"2026-07-28T12:02:00Z"},"userInput":{"userResponse":"edit lib"}},
				{"type":"CORTEX_STEP_TYPE_PLANNER_RESPONSE","status":"STATUS_COMPLETED","metadata":{"createdAt":"2026-07-28T12:03:00Z"},"plannerResponse":{"response":"edited","toolCalls":[{"id":"ag2","name":"edit_file","argumentsJson":%q},{"id":"ag3","name":"read_file","argumentsJson":%q}]}}
			],
			"generatorMetadata": [
				{"stepIndices":[1],"chatModel":{"model":"model-a","chatStartMetadata":{"createdAt":"2026-07-28T12:01:00Z"},"usage":{"inputTokens":"100","outputTokens":"10"}}},
				{"stepIndices":[3],"chatModel":{"model":"model-a","chatStartMetadata":{"createdAt":"2026-07-28T12:03:00Z"},"usage":{"inputTokens":"200","outputTokens":"20"}}}
			]
		}`, convID, string(readArgs), string(editArgs), string(readArgs))
		require.NoError(t, os.WriteFile(filepath.Join(agyDir, "conversations", convID+".trajectory.json"), []byte(trajectory), 0o644))

		engine := NewEngine(t.Context(), database, EngineConfig{
			Machine:   "local",
			AgentDirs: map[parser.AgentType][]string{parser.AgentAntigravityCLI: {agyDir}},
		})
		t.Cleanup(engine.Close)
		engine.SyncAll(t.Context(), nil)
		resolvedSession(t, database, "antigravity-cli:"+convID)

		start := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)
		day, err := database.ExportReportingDay(t.Context(), db.ReportingExportOptions{
			Date: start.Truncate(24 * time.Hour), Now: start.Add(24 * time.Hour),
			SchemaVersion: export.ReportingTouchSchemaVersion, ByMachine: true,
		})
		require.NoError(t, err)
		got := map[string]int64{}
		for _, row := range day.Hours[12].Usage.ByProject {
			got[row.Project] += row.OutputTokens
		}
		assert.Equal(t, map[string]int64{"app": 10, "lib": 20}, got)
	})
}

func TestUsageOnlyFullRebuildRestoresReadOnlyAfterCheckoutDeleted(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	appDir, docsDir := filepath.Join(root, "app"), filepath.Join(root, "docs")
	for _, dir := range []string{appDir, docsDir} {
		require.NoError(t, os.MkdirAll(filepath.Join(dir, ".git"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, ".git", "config"), []byte(fmt.Sprintf("[remote \"origin\"]\nurl = https://example.com/%s.git\n", filepath.Base(dir))), 0o644))
	}
	sources := filepath.Join(root, "sources", "project")
	require.NoError(t, os.MkdirAll(sources, 0o755))
	source := filepath.Join(sources, "session.jsonl")
	builder := testjsonl.NewSessionBuilder()
	builder.AddRaw(testjsonl.ClaudeUserJSON("read docs", "2026-07-28T12:00:00Z", appDir))
	builder.AddRaw(testjsonl.ClaudeAssistantJSON([]map[string]any{
		{"type": "tool_use", "id": "docs_read", "name": "Read", "input": map[string]any{"file_path": filepath.Join(docsDir, "guide.md")}},
	}, "2026-07-28T12:01:00Z"))
	builder.AddClaudeAssistantUsage("2026-07-28T12:01:01Z", "answer", testjsonl.ClaudeAssistantUsage{MessageID: "m1", RequestID: "r1", Model: "model-a", OutputTokens: 19})
	require.NoError(t, os.WriteFile(source, []byte(builder.String()), 0o644))

	database := openTestDB(t)
	require.NoError(t, database.ConfigureArtifactLocalMachine(t.Context(), "0123456789abcdef0123456789abcdef"))
	engine := NewEngine(t.Context(), database, EngineConfig{
		Machine:        "local",
		ArchiveContent: config.ArchiveContentUsage,
		AgentDirs:      map[parser.AgentType][]string{parser.AgentClaude: {filepath.Join(root, "sources")}},
	})
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

	// Simulate a pre-v213 usage-only row stored without read_only.
	require.NoError(t, database.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE tool_calls SET repository_touches = REPLACE(repository_touches, ',"read_only":true', '') WHERE session_id='session'`)
		return err
	}))
	before := syncfixture.StoredRepositoryTouches(t, database, "session")
	require.Contains(t, before[1], "example.com/docs")
	require.NotContains(t, before[1], `"read_only":true`)

	// Delete the touched checkout before running a full archive rebuild.
	require.NoError(t, os.RemoveAll(docsDir))
	stats := engine.ResyncAll(t.Context(), nil)
	require.True(t, stats.ArchiveRebuilt)

	after := syncfixture.StoredRepositoryTouches(t, database, "session")
	assert.Contains(t, after[1], "example.com/docs")
	assert.Contains(t, after[1], `"read_only":true`)

	var leftoverCategories int
	require.NoError(t, database.Reader().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM tool_calls WHERE category <> ''`).Scan(&leftoverCategories))
	assert.Zero(t, leftoverCategories, "transient rebuild category sentinel must be cleared")

	date := time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC)
	day, err := database.ExportReportingDay(t.Context(), db.ReportingExportOptions{
		Date: date, Now: date.Add(24 * time.Hour),
		SchemaVersion: export.ReportingTouchSchemaVersion, ByMachine: true,
	})
	require.NoError(t, err)
	got := map[string]int64{}
	for _, row := range day.Hours[12].Usage.ByProject {
		got[row.Project] += row.OutputTokens
	}
	assert.Equal(t, map[string]int64{"app": 19}, got)
}

func TestRenamedRepositoryRemoteKeepsStoredTouchUnknown(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	database := openTestDB(t)
	require.NoError(t, database.ConfigureArtifactLocalMachine(ctx, "0123456789abcdef0123456789abcdef"))

	repo := filepath.Join(t.TempDir(), "repo")
	require.NoError(t, os.MkdirAll(filepath.Join(repo, ".git"), 0o755))
	configPath := filepath.Join(repo, ".git", "config")
	require.NoError(t, os.WriteFile(configPath, []byte("[remote \"origin\"]\nurl = https://example.com/org/old-name.git\n"), 0o644))
	file := filepath.Join(repo, "main.go")
	require.NoError(t, os.WriteFile(file, []byte("package main\n"), 0o644))

	engine := NewEngine(ctx, database, EngineConfig{Machine: "local"})
	t.Cleanup(engine.Close)

	start := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)
	write := sessionwrite.PendingWrite{
		Sess: parser.ParsedSession{
			ID: "rename-sess", Agent: parser.AgentClaude, Machine: "local",
			Project: "repo", Cwd: repo, StartCwd: repo, StartedAt: start, EndedAt: start.Add(3 * time.Minute),
		},
		Msgs: []parser.ParsedMessage{
			{Ordinal: 0, Role: parser.RoleUser, Content: "first", Timestamp: start},
			{
				Ordinal: 1, Role: parser.RoleAssistant, Content: "read", Timestamp: start.Add(time.Minute),
				Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":10}`),
				ToolCalls: []parser.ParsedToolCall{{ToolUseID: "c1", ToolName: "Read", FilePath: file}},
			},
			{Ordinal: 2, Role: parser.RoleUser, Content: "second", Timestamp: start.Add(2 * time.Minute)},
			{Ordinal: 3, Role: parser.RoleAssistant, Content: "summary", Timestamp: start.Add(3 * time.Minute), Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":20}`)},
		},
	}

	require.Zero(t, engine.writer.WriteBatchWithOutcome([]sessionwrite.PendingWrite{write}, sessionwrite.ModeDefault, true).FailedSessions)
	require.NoError(t, os.WriteFile(configPath, []byte("[remote \"origin\"]\nurl = https://example.com/org/new-name.git\n"), 0o644))
	engine.clearResyncDiscoveryCaches()
	require.Zero(t, engine.writer.WriteBatchWithOutcome([]sessionwrite.PendingWrite{write}, sessionwrite.ModeDefault, true).FailedSessions)

	// The live checkout's new remote updates the session. The file the
	// session read keeps that remote as unknown, since the transcript never
	// recorded it.
	snaps, err := database.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"rename-sess"})
	require.NoError(t, err)
	assert.Equal(t, "example.com/org/new-name", snaps["rename-sess"].NormalizedRemote)
	touches := syncfixture.StoredRepositoryTouches(t, database, "rename-sess")
	require.Len(t, touches, 1)
	assert.Contains(t, touches[1], "example.com/org/new-name")
	assert.NotContains(t, touches[1], "example.com/org/old-name")
	assert.Contains(t, touches[1], `"resolution":"unknown"`)

	date := time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC)
	day, err := database.ExportReportingDay(ctx, db.ReportingExportOptions{
		Date: date, Now: date.Add(24 * time.Hour),
		SchemaVersion: export.ReportingTouchSchemaVersion, ByMachine: true,
	})
	require.NoError(t, err)
	hour := day.Hours[12]
	require.Len(t, hour.Usage.ByProject, 1)
	assert.Equal(t, int64(30), hour.Usage.ByProject[0].OutputTokens)
	assert.Equal(t, "example.com/org/new-name", hour.Joint.Projects[hour.Usage.ByProject[0].ProjectKey].Identity.NormalizedRemote)
}
