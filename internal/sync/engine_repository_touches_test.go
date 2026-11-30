package sync

import (
	"database/sql"
	"encoding/json/jsontext"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	gosync "sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func BenchmarkRepositoryTouchBackfill(b *testing.B) {
	root := b.TempDir()
	repo := filepath.Join(root, "app")
	require.NoError(b, os.MkdirAll(filepath.Join(repo, ".git"), 0o755))
	require.NoError(b, os.WriteFile(filepath.Join(repo, ".git", "config"), []byte("[remote \"origin\"]\nurl = https://example.com/app.git\n"), 0o644))
	database, err := db.Open(b.Context(), filepath.Join(root, "archive.db"))
	require.NoError(b, err)
	b.Cleanup(func() { _ = database.Close() })
	for i := 0; i < 100; i++ {
		id := fmt.Sprintf("session-%03d", i)
		require.NoError(b, database.UpsertSession(b.Context(), db.Session{ID: id, Agent: "codex", Machine: "local", Cwd: root}))
		msg := db.Message{SessionID: id, Ordinal: 0, Role: "assistant"}
		for j := 0; j < 100; j++ {
			msg.ToolCalls = append(msg.ToolCalls, db.ToolCall{ToolName: "Read", InputJSON: `{"path":"app/file"}`})
		}
		require.NoError(b, database.InsertMessages(b.Context(), []db.Message{msg}))
	}
	raw, err := sql.Open("sqlite3", database.Path())
	require.NoError(b, err)
	b.Cleanup(func() { _ = raw.Close() })
	engine := NewEngine(b.Context(), database, EngineConfig{Machine: "local"})
	b.Cleanup(engine.Close)
	for b.Loop() {
		b.StopTimer()
		_, err := raw.ExecContext(b.Context(), `UPDATE tool_calls SET repository_touches=NULL; DELETE FROM stats WHERE key='repository_touches_backfill_v1'`)
		require.NoError(b, err)
		b.StartTimer()
		require.NoError(b, engine.backfillRepositoryTouches(b.Context(), nil))
	}
}

func TestNativeParserRepositoryTouchExport(t *testing.T) {
	for _, agent := range []parser.AgentType{parser.AgentClaude, parser.AgentCodex} {
		t.Run(string(agent), func(t *testing.T) {
			root := t.TempDir()
			for _, name := range []string{"app", "lib"} {
				require.NoError(t, os.MkdirAll(filepath.Join(root, name, ".git"), 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(root, name, ".git", "config"), []byte("[remote \"origin\"]\nurl = https://example.com/"+name+".git\n"), 0o644))
			}
			const uuid = "019eb791-cf7d-75c1-8439-9ed74c1229e1"
			const start = "2026-07-28T12:00:00Z"
			const end = "2026-07-28T12:01:00Z"
			sourceRoot := filepath.Join(root, "sources")
			var path, content string
			if agent == parser.AgentClaude {
				path = filepath.Join(sourceRoot, "project", uuid+".jsonl")
				content = testjsonl.JoinJSONL(testjsonl.ClaudeUserJSON("work", start, root), testjsonl.ClaudeAssistantJSON([]map[string]any{
					{"type": "tool_use", "id": "a", "name": "Read", "input": map[string]any{"file_path": filepath.Join(root, "app", "file")}},
					{"type": "tool_use", "id": "b", "name": "Read", "input": map[string]any{"file_path": filepath.Join(root, "lib", "file")}},
				}, end))
			} else {
				path = filepath.Join(sourceRoot, "2026", "07", "28", "rollout-2026-07-28T12-00-00-"+uuid+".jsonl")
				patch := "*** Begin Patch\n*** Update File: app/file\n@@\n-old\n+new\n*** Update File: lib/file\n@@\n-old\n+new\n*** End Patch"
				content = testjsonl.JoinJSONL(testjsonl.CodexSessionMetaJSON(uuid, root, "codex_cli_rs", start), testjsonl.CodexMsgJSON("user", "work", start), testjsonl.CodexFunctionCallArgsJSON("apply_patch", map[string]any{"patch": patch}, end))
			}
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
			require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
			provider, ok := parser.NewProvider(agent, parser.ProviderConfig{Roots: []string{sourceRoot}, Machine: "local"})
			require.True(t, ok)
			sources, err := provider.Discover(t.Context())
			require.NoError(t, err)
			require.Len(t, sources, 1)
			parsed, err := provider.Parse(t.Context(), parser.ParseRequest{Source: sources[0]})
			require.NoError(t, err)
			require.Len(t, parsed.Results, 1)
			database := openTestDB(t)
			require.NoError(t, database.ConfigureArtifactLocalMachine(t.Context(), "0123456789abcdef0123456789abcdef"))
			engine := NewEngine(t.Context(), database, EngineConfig{Machine: "local"})
			t.Cleanup(engine.Close)
			result := parsed.Results[0].Result
			outcome := engine.writeBatchWithOutcome([]pendingWrite{{sess: result.Session, msgs: result.Messages}}, syncWriteDefault, true)
			require.Equal(t, 1, outcome.writtenSessions)
			require.Zero(t, outcome.failedSessions)
			date := time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC)
			day, err := database.ExportReportingDay(t.Context(), db.ReportingExportOptions{Date: date, Now: date.Add(24 * time.Hour), SchemaVersion: export.ReportingTouchSchemaVersion, ByMachine: true})
			require.NoError(t, err)
			var app, lib bool
			for _, entry := range day.Hours[12].Joint.Projects {
				if entry.DisplayLabel == "app" {
					app = true
				}
				if entry.DisplayLabel == "lib" {
					lib = true
				}
			}
			assert.True(t, app)
			assert.True(t, lib)
		})
	}
}

func TestStartupRepositoryBackfillYieldsToLiveSync(t *testing.T) {
	database := openTestDB(t)
	ctx := t.Context()
	require.NoError(t, database.UpsertSession(ctx, db.Session{ID: "historical", Agent: "codex", Machine: "local"}))
	msg := db.Message{SessionID: "historical", Ordinal: 0, Role: "assistant"}
	for range 101 {
		msg.ToolCalls = append(msg.ToolCalls, db.ToolCall{ToolName: "Bash"})
	}
	require.NoError(t, database.InsertMessages(ctx, []db.Message{msg}))
	raw, err := sql.Open("sqlite3", database.Path())
	require.NoError(t, err)
	t.Cleanup(func() { _ = raw.Close() })
	_, err = raw.ExecContext(ctx, `DELETE FROM stats WHERE key='repository_touches_backfill_v1'`)
	require.NoError(t, err)
	root := filepath.Join(t.TempDir(), "claude")
	writeGroupedClaudeFixture(t, root, "live-session")
	engine := NewEngine(ctx, database, EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}})
	t.Cleanup(engine.Close)
	firstBatch := make(chan struct{})
	releaseFirst := make(chan struct{})
	release := gosync.OnceFunc(func() { close(releaseFirst) })
	t.Cleanup(release)
	liveBeforeSecond := make(chan bool, 1)
	batch := 0
	engine.repositoryBackfillBatchHook = func() {
		batch++
		if batch == 1 {
			close(firstBatch)
			<-releaseFirst
		}
		if batch == 2 {
			session, err := database.GetSession(ctx, "live-session")
			liveBeforeSecond <- err == nil && session != nil
		}
	}
	backfill := make(chan error, 1)
	go func() { backfill <- engine.RunStartupProjectIdentityBackfill(ctx) }()
	requireReceiveWithin(t, firstBatch, 10*time.Second)
	live := make(chan error, 1)
	go func() {
		live <- engine.SyncPathsContext(ctx, []string{filepath.Join(root, "project", "live-session.jsonl")})
	}()
	require.Eventually(t, func() bool { return engine.syncMu.waiting() > 0 }, 10*time.Second, time.Millisecond)
	release()
	assert.True(t, requireReceiveWithin(t, liveBeforeSecond, 10*time.Second))
	require.NoError(t, requireReceiveWithin(t, live, 10*time.Second))
	require.NoError(t, requireReceiveWithin(t, backfill, 10*time.Second))
}

func TestReviewExportBeforeRepositoryBackfill(t *testing.T) {
	database := openTestDB(t)
	ctx := t.Context()
	require.NoError(t, database.ConfigureArtifactLocalMachine(ctx, "0123456789abcdef0123456789abcdef"))
	root := t.TempDir()
	for _, name := range []string{"app", "lib"} {
		require.NoError(t, os.MkdirAll(filepath.Join(root, name, ".git"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(root, name, ".git", "config"), []byte("[remote \"origin\"]\nurl = https://example.com/"+name+".git\n"), 0o644))
	}
	require.NoError(t, database.UpsertSession(ctx, db.Session{ID: "s", Agent: "codex", Machine: "local", Project: "notes", Cwd: root, StartedAt: new("2026-07-28T12:00:00Z"), EndedAt: new("2026-07-28T12:01:00Z")}))
	assistant := db.Message{SessionID: "s", Ordinal: 1, Role: "assistant", Timestamp: "2026-07-28T12:01:00Z", Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":10}`)}
	assistant.ToolCalls = append(assistant.ToolCalls, db.ToolCall{ToolUseID: "a", ToolName: "Read", InputJSON: `{"path":"app/file"}`}, db.ToolCall{ToolUseID: "b", ToolName: "Read", InputJSON: `{"path":"lib/file"}`})
	require.NoError(t, database.InsertMessages(ctx, []db.Message{{SessionID: "s", Ordinal: 0, Role: "user", Timestamp: "2026-07-28T12:00:00Z"}, assistant}))
	raw, err := sql.Open("sqlite3", database.Path())
	require.NoError(t, err)
	t.Cleanup(func() { _ = raw.Close() })
	_, err = raw.ExecContext(ctx, `DELETE FROM stats WHERE key='repository_touches_backfill_v1'`)
	require.NoError(t, err)
	date := time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC)
	opts := db.ReportingExportOptions{Date: date, Now: date.Add(24 * time.Hour), SchemaVersion: 8, ByMachine: true}
	_, err = database.ExportReportingDay(ctx, opts)
	require.ErrorIs(t, err, db.ErrRepositoryTouchesPending)
	engine := NewEngine(ctx, database, EngineConfig{Machine: "local"})
	t.Cleanup(engine.Close)
	require.NoError(t, engine.BackfillProjectIdentitySnapshots(ctx))
	day, err := database.ExportReportingDay(ctx, opts)
	require.NoError(t, err)
	found := map[string]bool{}
	for _, entry := range day.Hours[12].Joint.Projects {
		found[entry.DisplayLabel] = true
	}
	assert.True(t, found["app"])
	assert.True(t, found["lib"])
}

func TestObserveRepositoryTouches(t *testing.T) {
	database := openTestDB(t)
	root := t.TempDir()
	for _, name := range []string{"app", "lib"} {
		repo := filepath.Join(root, name)
		require.NoError(t, os.MkdirAll(filepath.Join(repo, ".git"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(repo, ".git", "config"), []byte("[remote \"origin\"]\nurl = https://example.com/"+name+".git\n"), 0o644))
	}
	e := NewEngine(t.Context(), database, EngineConfig{Machine: "local"})
	defer e.Close()
	for _, agent := range []string{"claude", "codex"} {
		msgs := []db.Message{{ToolCalls: []db.ToolCall{{ToolName: "read", InputJSON: `{"path":"app/missing/file"}`}, {ToolName: "run", InputJSON: `{"workdir":"lib"}`}, {ToolName: "run", InputJSON: `{"command":"cd app"}`}, {ToolName: "read", InputJSON: `{"cwd":"lib","path":"../app/file"}`}}}}
		require.NoError(t, e.observeRepositoryTouches(t.Context(), db.Session{ID: "s", Agent: agent, Machine: "local", Cwd: root}, msgs))
		assert.Equal(t, []string{"app"}, touchLabels(msgs[0].ToolCalls[0]))
		assert.Equal(t, []string{"lib"}, touchLabels(msgs[0].ToolCalls[1]))
		assert.Empty(t, msgs[0].ToolCalls[2].RepositoryTouches)
		assert.Equal(t, []string{"lib", "app"}, touchLabels(msgs[0].ToolCalls[3]))
	}
	foreign := []db.Message{{ToolCalls: []db.ToolCall{{InputJSON: `{"path":"app"}`}}}}
	require.NoError(t, e.observeRepositoryTouches(t.Context(), db.Session{Agent: "codex", Machine: "foreign", Cwd: root}, foreign))
	assert.Empty(t, foreign[0].ToolCalls[0].RepositoryTouches)
	if runtime.GOOS != "windows" {
		for _, path := range []string{`C:\workspace\file`, "C:/workspace/file"} {
			msgs := []db.Message{{ToolCalls: []db.ToolCall{{FilePath: path}}}}
			require.NoError(t, e.observeRepositoryTouches(t.Context(), db.Session{Agent: "codex", Machine: "local", Cwd: filepath.Join(root, "app")}, msgs))
			assert.Empty(t, msgs[0].ToolCalls[0].RepositoryTouches)
		}
	}
}

func TestRepositoryTouchScopeFailureRetriesSessionWrite(t *testing.T) {
	for _, bulk := range []bool{false, true} {
		t.Run(fmt.Sprint("bulk=", bulk), func(t *testing.T) {
			ctx := t.Context()
			database := openTestDB(t)
			raw, err := sql.Open("sqlite3", database.Path())
			require.NoError(t, err)
			t.Cleanup(func() { _ = raw.Close() })
			var salt string
			require.NoError(t, raw.QueryRowContext(ctx, `SELECT value FROM archive_metadata WHERE key='archive_salt'`).Scan(&salt))
			_, err = raw.ExecContext(ctx, `DELETE FROM archive_metadata WHERE key='archive_salt'`)
			require.NoError(t, err)
			engine := NewEngine(ctx, database, EngineConfig{Machine: "local"})
			t.Cleanup(engine.Close)
			write := pendingWrite{sess: parser.ParsedSession{ID: "s", Agent: parser.AgentCodex, Machine: "local", Project: "app"}, msgs: []parser.ParsedMessage{{Ordinal: 0, Role: parser.RoleUser, Content: "work"}}}
			run := func() writeBatchOutcome {
				if bulk {
					return engine.writeBatchBulkWithOutcomeContext(ctx, []pendingWrite{write}, false)
				}
				return engine.writeBatchWithOutcomeContext(ctx, []pendingWrite{write}, syncWriteDefault, true)
			}
			result := run()
			require.ErrorIs(t, result.err, db.ErrArchiveSaltMissing)
			require.Equal(t, 1, result.failedSessions)
			_, err = raw.ExecContext(ctx, `INSERT INTO archive_metadata(key,value) VALUES('archive_salt',?)`, salt)
			require.NoError(t, err)
			result = run()
			require.NoError(t, result.err)
			assert.Equal(t, 1, result.writtenSessions)
		})
	}
}

func touchLabels(call db.ToolCall) []string {
	var labels []string
	for _, ref := range call.RepositoryTouches {
		labels = append(labels, ref.DisplayLabel)
	}
	return labels
}

func TestSyncRepositoryTouchSurvivesDeletedCheckout(t *testing.T) {
	for _, agent := range []parser.AgentType{parser.AgentClaude, parser.AgentCodex} {
		t.Run(string(agent), func(t *testing.T) {
			database := openTestDB(t)
			require.NoError(t, database.ConfigureArtifactLocalMachine(t.Context(), "0123456789abcdef0123456789abcdef"))
			root := t.TempDir()
			require.NoError(t, os.Mkdir(filepath.Join(root, ".git"), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(root, ".git", "config"), []byte("[remote \"origin\"]\nurl = https://example.com/parent.git\n"), 0o644))
			require.NoError(t, os.MkdirAll(filepath.Join(root, "app", ".git"), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(root, "app", ".git", "config"), []byte("[remote \"origin\"]\nurl = https://example.com/app.git\n"), 0o644))
			gitDir := filepath.Join(root, "lib", ".git")
			linkedGitDir := filepath.Join(gitDir, "worktrees", "lib")
			require.NoError(t, os.MkdirAll(linkedGitDir, 0o755))
			require.NoError(t, os.Mkdir(filepath.Join(root, "lib-worktree"), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(gitDir, "config"), []byte("[remote \"origin\"]\nurl = https://example.com/lib.git\n"), 0o644))
			require.NoError(t, os.WriteFile(filepath.Join(root, "lib-worktree", ".git"), []byte("gitdir: "+linkedGitDir+"\n"), 0o644))
			require.NoError(t, os.WriteFile(filepath.Join(linkedGitDir, "commondir"), []byte("../..\n"), 0o644))
			require.NoError(t, os.WriteFile(filepath.Join(linkedGitDir, "HEAD"), []byte("ref: refs/heads/feature\n"), 0o644))
			engine := NewEngine(t.Context(), database, EngineConfig{Machine: "local"})
			t.Cleanup(engine.Close)
			start := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)
			write := pendingWrite{sess: parser.ParsedSession{ID: "s", Agent: agent, Machine: "local", Project: "notes", Cwd: root, StartedAt: start, EndedAt: start.Add(time.Minute), MessageCount: 2, UserMessageCount: 1}, msgs: []parser.ParsedMessage{
				{Ordinal: 0, Role: parser.RoleUser, Content: "start", Timestamp: start},
				{Ordinal: 1, Role: parser.RoleAssistant, Content: "done", HasToolUse: true, Timestamp: start.Add(time.Minute), Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":10}`), ToolCalls: []parser.ParsedToolCall{
					{ToolUseID: "a", ToolName: "read", InputJSON: fmt.Sprintf(`{"workdir":%q,"file_path":%q}`, filepath.Join(root, "app"), filepath.Join(root, "lib-worktree", "file"))},
				}},
			}}
			outcome := engine.writeBatchWithOutcome([]pendingWrite{write}, syncWriteDefault, true)
			require.Equal(t, 1, outcome.writtenSessions)
			require.Zero(t, outcome.failedSessions)
			require.NoError(t, os.Remove(filepath.Join(root, "app", ".git", "config")))
			require.NoError(t, os.Remove(filepath.Join(root, "app", ".git")))
			require.NoError(t, os.Remove(filepath.Join(root, "app")))
			require.NoError(t, os.Remove(filepath.Join(root, "lib-worktree", ".git")))
			require.NoError(t, os.Remove(filepath.Join(root, "lib-worktree")))
			engine.projectIdentityCache = nil
			outcome = engine.writeBatchWithOutcome([]pendingWrite{write}, syncWriteDefault, true)
			require.Equal(t, 1, outcome.writtenSessions)
			require.Zero(t, outcome.failedSessions)
			day, err := database.ExportReportingDay(t.Context(), db.ReportingExportOptions{Date: start.Truncate(24 * time.Hour), Now: start.Add(24 * time.Hour), SchemaVersion: export.ReportingTouchSchemaVersion, ByMachine: true})
			require.NoError(t, err)
			var app, lib bool
			for _, entry := range day.Hours[12].Joint.Projects {
				if entry.DisplayLabel == "app" {
					app = true
				}
				if entry.DisplayLabel == "lib" {
					lib = true
				}
			}
			assert.True(t, app)
			assert.True(t, lib)
		})
	}
}

// reportingBackfillFixture holds one undiscovered checkout and one saved touch.
func reportingBackfillFixture(t *testing.T) (*db.DB, db.ReportingExportOptions) {
	t.Helper()
	ctx := t.Context()
	database := openTestDB(t)
	require.NoError(t, database.ConfigureArtifactLocalMachine(ctx, "0123456789abcdef0123456789abcdef"))
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "app", ".git"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "app", ".git", "config"), []byte("[remote \"origin\"]\nurl = https://example.com/app.git\n"), 0o644))
	require.NoError(t, database.UpsertSession(ctx, db.Session{ID: "s", Agent: "codex", Machine: "local", Project: "notes", Cwd: root, StartedAt: new("2026-07-28T12:00:00Z"), EndedAt: new("2026-07-28T12:01:00Z")}))
	scope, err := database.RepositoryTouchScope(ctx)
	require.NoError(t, err)
	ref, ok := export.RepositoryTouchReference(export.ProjectIdentityObservation{Project: "lib", Machine: "local", RootPath: filepath.Join(root, "lib"), GitRemote: "https://example.com/lib.git"}, scope)
	require.True(t, ok)
	require.NoError(t, database.ReplaceSessionMessages(ctx, "s", []db.Message{
		{SessionID: "s", Ordinal: 0, Role: "user", Timestamp: "2026-07-28T12:00:00Z"},
		{SessionID: "s", Ordinal: 1, Role: "assistant", Timestamp: "2026-07-28T12:01:00Z", ToolCalls: []db.ToolCall{
			{ToolUseID: "a", ToolName: "Read", InputJSON: `{"path":"app/file"}`},
			{ToolUseID: "b", ToolName: "Read", InputJSON: `{"path":"lib/file"}`, RepositoryTouches: []export.ProjectReference{ref}},
		}},
	}))
	date := time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC)
	return database, db.ReportingExportOptions{Date: date, Now: date.Add(24 * time.Hour), SchemaVersion: export.ReportingTouchSchemaVersion, ByMachine: true}
}

func TestArchiveOnlyStartupCompletesReportingPreparation(t *testing.T) {
	ctx := t.Context()
	database, opts := reportingBackfillFixture(t)
	require.NoError(t, database.EnableArchiveOnly(ctx))
	require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM stats WHERE key='repository_touches_backfill_v1'`)
		return err
	}))
	engine := NewEngine(ctx, database, EngineConfig{Machine: "local"})
	t.Cleanup(engine.Close)
	require.NoError(t, engine.RunStartupProjectIdentityBackfill(ctx))
	_, err := database.ExportReportingDay(ctx, opts)
	require.NoError(t, err)
	rows, err := database.Reader().Query(ctx, `SELECT repository_touches FROM tool_calls WHERE session_id='s' ORDER BY call_index`)
	require.NoError(t, err)
	defer rows.Close()
	require.True(t, rows.Next())
	var missing sql.NullString
	require.NoError(t, rows.Scan(&missing))
	assert.False(t, missing.Valid, "archive-only preparation must not probe the receiving host")
	require.True(t, rows.Next())
	var saved sql.NullString
	require.NoError(t, rows.Scan(&saved))
	assert.True(t, saved.Valid, "previously saved evidence must survive")
	assert.Contains(t, saved.String, "example.com/lib")
	require.NoError(t, rows.Err())
}

func TestReportingPreparationAfterRebuild(t *testing.T) {
	for _, archiveOnly := range []bool{false, true} {
		t.Run(fmt.Sprint("archive-only=", archiveOnly), func(t *testing.T) {
			ctx := t.Context()
			database, opts := reportingBackfillFixture(t)
			if archiveOnly {
				require.NoError(t, database.EnableArchiveOnly(ctx))
			}
			engine := NewEngine(ctx, database, EngineConfig{Machine: "local"})
			t.Cleanup(engine.Close)
			_, err := database.ExportReportingDay(ctx, opts)
			require.NoError(t, err)
			stats, err := engine.ResyncAllWithOptions(ctx, nil, RebuildOptions{})
			require.NoError(t, err)
			require.True(t, stats.ArchiveRebuilt)
			_, err = database.ExportReportingDay(ctx, opts)
			require.NoError(t, err)
			var app, lib sql.NullString
			require.NoError(t, database.Reader().QueryRow(ctx, `SELECT repository_touches FROM tool_calls WHERE session_id='s' AND tool_use_id='a'`).Scan(&app))
			require.NoError(t, database.Reader().QueryRow(ctx, `SELECT repository_touches FROM tool_calls WHERE session_id='s' AND tool_use_id='b'`).Scan(&lib))
			assert.True(t, lib.Valid, "saved evidence must survive rebuilding")
			assert.Contains(t, lib.String, "example.com/lib")
			assert.Equal(t, !archiveOnly, app.Valid, "only a local archive may discover this checkout")
		})
	}
}
