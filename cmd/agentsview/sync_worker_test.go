package main

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/testjsonl"
)

// testConfigWithClaudeFixture builds a config pointing at a temp data dir and a
// Claude projects dir seeded with three parseable sessions.
func testConfigWithClaudeFixture(t *testing.T) config.Config {
	t.Helper()
	dataDir := t.TempDir()
	claudeDir := t.TempDir()
	for i := range 3 {
		projDir := filepath.Join(claudeDir, fmt.Sprintf("-home-proj%d", i))
		require.NoError(t, os.MkdirAll(projDir, 0o755))
		content := testjsonl.NewSessionBuilder().
			AddClaudeUser("2026-01-01T00:00:00Z", "hello").
			AddClaudeAssistant("2026-01-01T00:00:01Z", "hi").
			String()
		require.NoError(t, os.WriteFile(
			filepath.Join(projDir, fmt.Sprintf("session%d.jsonl", i)),
			[]byte(content), 0o644,
		))
	}
	return config.Config{
		DataDir:        dataDir,
		DBPath:         filepath.Join(dataDir, "sessions.db"),
		InstallationID: "0123456789abcdef0123456789abcdef",
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {claudeDir},
		},
	}
}

// decodeSingleResult scans NDJSON worker output and returns the sole terminal
// result, failing the test if the count is not exactly one.
func decodeSingleResult(t *testing.T, out *bytes.Buffer) workerResult {
	t.Helper()

	var results []workerResult
	sc := bufio.NewScanner(out)
	for sc.Scan() {
		var line workerLine
		require.NoError(t, json.Unmarshal(sc.Bytes(), &line),
			"every stdout line must be a workerLine JSON object")
		if line.Result != nil {
			results = append(results, *line.Result)
		}
	}
	require.NoError(t, sc.Err())
	require.Len(t, results, 1, "exactly one terminal result")
	return results[0]
}

type vanishOnSyncProgress struct {
	bytes.Buffer
	path    string
	removed bool
}

func (w *vanishOnSyncProgress) Write(p []byte) (int, error) {
	var line workerLine
	if !w.removed && json.Unmarshal(bytes.TrimSpace(p), &line) == nil && line.Progress != nil && line.Progress.Phase == sync.PhaseSyncing && line.Progress.SessionsTotal > 0 {
		if err := os.Remove(w.path); err != nil {
			return 0, err
		}
		w.removed = true
	}
	return w.Buffer.Write(p)
}

func TestSyncWorkerStartupModeSyncsAndEmitsTerminalResult(t *testing.T) {
	t.Parallel()
	cfg := testConfigWithClaudeFixture(t)
	var out bytes.Buffer
	require.NoError(t, runSyncWorkerContext(t.Context(), cfg, syncWorkerRequest{Mode: "startup"}, &out))

	var results []workerResult
	sawProgress := false
	sc := bufio.NewScanner(&out)
	for sc.Scan() {
		var line workerLine
		require.NoError(t, json.Unmarshal(sc.Bytes(), &line),
			"every stdout line must be a workerLine JSON object")
		if line.Progress != nil {
			sawProgress = true
		}
		if line.Result != nil {
			results = append(results, *line.Result)
		}
	}
	require.NoError(t, sc.Err())
	assert.True(t, sawProgress)
	require.Len(t, results, 1, "exactly one terminal result")
	assert.Equal(t, "ok", results[0].Status)
	assert.True(t, results[0].DiscoveryComplete)
	assert.Equal(t, 3, results[0].Synced)
	require.NotNil(t, results[0].Stats,
		"the terminal result must carry the full SyncStats payload")
	assert.Equal(t, 3, results[0].Stats.TotalSessions,
		"public SyncStats fields must survive the NDJSON protocol")
}

func TestSyncWorkerStartupRecovery(t *testing.T) {
	for _, request := range []syncWorkerRequest{{Mode: "startup"}, {Mode: "sync", Startup: true}, {Mode: "resync-build", Startup: true}} {
		t.Run(request.Mode, func(t *testing.T) {
			cfg := testConfigWithClaudeFixture(t)
			if request.Mode == "resync-build" {
				database, err := archivedb.Wrap(db.Open(t.Context(), cfg.DBPath))
				require.NoError(t, err)
				require.NoError(t, database.Close())
			}
			out := &vanishOnSyncProgress{path: filepath.Join(cfg.AgentDirs[parser.AgentClaude][0], "-home-proj0", "session0.jsonl")}
			require.NoError(t, runSyncWorkerContext(t.Context(), cfg, request, out))
			require.True(t, out.removed)
			result := decodeSingleResult(t, &out.Buffer)
			assert.Zero(t, result.Failed)
		})
	}
}

func TestSyncWorkerLeavesMessageFTSRepairToDaemon(t *testing.T) {
	for _, mode := range []string{"startup", "sync", "audit"} {
		t.Run(mode, func(t *testing.T) {
			cfg := testConfigWithClaudeFixture(t)
			database, err := archivedb.Wrap(db.Open(t.Context(), cfg.DBPath))
			require.NoError(t, err)
			require.NoError(t, database.DropFTS(t.Context()))
			require.NoError(t, database.Close())
			var out bytes.Buffer
			require.NoError(t, runSyncWorkerContext(t.Context(), cfg, syncWorkerRequest{Mode: mode}, &out))
			database, err = archivedb.Wrap(db.OpenDaemonWithProgress(t.Context(), cfg.DBPath, cfg.ArchiveContent, nil))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, database.Close()) })
			require.False(t, database.HasFTS(t.Context()))
			require.NoError(t, database.RepairMessageFTS(t.Context()))
			assert.True(t, database.HasFTS(t.Context()))
		})
	}
}

func TestSyncWorkerAuditModeForwardsReconciliationProgress(t *testing.T) {
	t.Parallel()
	cfg := testConfigWithClaudeFixture(t)
	var out bytes.Buffer
	require.NoError(t, runSyncWorkerContext(t.Context(), cfg, syncWorkerRequest{Mode: "audit"}, &out))

	sawActiveProgress := false
	sc := bufio.NewScanner(&out)
	for sc.Scan() {
		var line workerLine
		require.NoError(t, json.Unmarshal(sc.Bytes(), &line),
			"every stdout line must be a workerLine JSON object")
		if line.Progress != nil &&
			line.Progress.Phase == sync.PhaseSyncing &&
			line.Progress.SessionsDone > 0 {
			sawActiveProgress = true
		}
	}
	require.NoError(t, sc.Err())
	assert.True(t, sawActiveProgress,
		"audit worker must forward active reconciliation progress")
}

func TestSyncWorkerStartupUsesConfiguredSourceMachine(t *testing.T) {
	cfg := testConfigWithClaudeFixture(t)
	claudeRoot := cfg.AgentDirs[parser.AgentClaude][0]
	cfg.SourceMachines = map[parser.AgentType]map[string]string{
		parser.AgentClaude: {claudeRoot: "archivebox"},
	}

	var out bytes.Buffer
	require.NoError(t, runSyncWorkerContext(t.Context(), cfg, syncWorkerRequest{Mode: "startup"}, &out))
	assert.Equal(t, "ok", decodeSingleResult(t, &out).Status)

	database, err := archivedb.Wrap(db.OpenReadOnly(t.Context(), cfg.DBPath))
	require.NoError(t, err)
	defer database.Close()
	page, err := database.ListSessions(t.Context(), db.SessionFilter{})
	require.NoError(t, err)
	require.Len(t, page.Sessions, 3)
	for _, sess := range page.Sessions {
		assert.Equal(t, "archivebox", sess.Machine)
	}
}

func TestSyncWorkerReportsAbortAsFailure(t *testing.T) {
	for _, mode := range []string{"startup", "resync-build"} {
		t.Run(mode, func(t *testing.T) {
			cfg := testConfigWithClaudeFixture(t)
			database, err := openDB(t.Context(), cfg)
			require.NoError(t, err)
			require.NoError(t, database.Close())
			ctx, cancel := context.WithCancel(t.Context())
			cancel() // aborted before work starts
			var out bytes.Buffer
			err = runSyncWorkerContext(ctx, cfg, syncWorkerRequest{Mode: mode}, &out)
			require.Error(t, err, "aborted work must not exit zero")
			result := decodeSingleResult(t, &out)
			assert.Equal(t, "aborted", result.Status)
			assert.False(t, result.DiscoveryComplete)
		})
	}
}

func TestSyncWorkerResyncBuildReportsMissingArchive(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Config{
		DataDir: dir, DBPath: filepath.Join(dir, "missing.db"),
		InstallationID: "0123456789abcdef0123456789abcdef",
	}
	var out bytes.Buffer
	require.Error(t, runSyncWorkerContext(t.Context(), cfg, syncWorkerRequest{Mode: "resync-build"}, &out))
	result := decodeSingleResult(t, &out)
	assert.Equal(t, "failed", result.Status)
	assert.False(t, result.DiscoveryComplete)
}

func TestWorkerResultPreservesFileFailureAcrossProtocol(t *testing.T) {
	t.Parallel()
	const failure = "session.jsonl: permission denied"
	result := workerResultFromStats(t.Context(), sync.SyncStats{
		Failed:      1,
		FileFailure: failure,
	})
	var wire bytes.Buffer
	require.NoError(t, json.MarshalWrite(&wire, workerLine{Result: &result}))

	decoded, err := readWorkerResult(&wire, nil)
	require.NoError(t, err)
	assert.Equal(t, failure, statsFromWorkerResult(decoded).FileFailure)
}

func TestWorkerResultPreservesTombstonesAcrossProtocol(t *testing.T) {
	t.Parallel()
	result := workerResultFromStats(t.Context(), sync.SyncStats{
		Tombstoned: 2,
		Aborted:    true,
	})
	var wire bytes.Buffer
	require.NoError(t, json.MarshalWrite(&wire, workerLine{Result: &result}))

	decoded, err := readWorkerResult(&wire, nil)
	require.NoError(t, err)
	assert.Equal(t, 2, decoded.Tombstoned,
		"the terminal summary must carry committed tombstones")
	assert.Equal(t, 2, statsFromWorkerResult(decoded).Tombstoned,
		"the daemon-side stats must retain tombstones after JSON decoding")
}

func TestWorkerResultPreservesPlaceholdersDeletedAcrossProtocol(t *testing.T) {
	t.Parallel()
	stats := sync.SyncStats{Aborted: true}
	stats.SetPlaceholdersDeleted(3)
	result := workerResultFromStats(t.Context(), stats)
	var wire bytes.Buffer
	require.NoError(t, json.MarshalWrite(&wire, workerLine{Result: &result}))

	decoded, err := readWorkerResult(&wire, nil)
	require.NoError(t, err)
	assert.Equal(t, 3, decoded.PlaceholdersDeleted)
	assert.True(t, workerResultHasSessionChanges(decoded))
	restored := statsFromWorkerResult(decoded)
	assert.Equal(t, 3, restored.PlaceholdersDeleted())
	assert.True(t, restored.ChangedArchive())
}

func TestSyncWorkerFailsWhenWriteLockHeld(t *testing.T) {
	cfg := testConfigWithClaudeFixture(t)
	holdWriteOwnerLockForTest(t, cfg.DataDir) // hold db.write.lock like a daemon
	var out bytes.Buffer
	err := runSyncWorkerContext(t.Context(), cfg, syncWorkerRequest{Mode: "startup"}, &out)
	require.Error(t, err)
	assert.ErrorContains(t, err, "write lock")
}

func TestSyncWorkerRejectsUnknownMode(t *testing.T) {
	cfg := testConfigWithClaudeFixture(t)
	var out bytes.Buffer
	err := runSyncWorkerContext(t.Context(), cfg, syncWorkerRequest{Mode: "bogus"}, &out)
	require.Error(t, err)
	assert.ErrorContains(t, err, "unknown sync-worker mode")
}

func TestSyncWorkerResyncBuildModeBuildsReplacement(t *testing.T) {
	cfg := testConfigWithClaudeFixture(t)
	// Seed the archive the worker rebuilds from, then close it so the worker
	// opens it read-only exactly as it does under the daemon's write barrier.
	database, err := archivedb.Wrap(db.Open(t.Context(), cfg.DBPath))
	require.NoError(t, err)
	engine := sync.NewEngine(t.Context(), database, workerEngineConfig(cfg))
	require.Equal(t, 3, engine.SyncAll(t.Context(), nil).Synced)
	engine.Close()
	require.NoError(t, database.Close())

	var out bytes.Buffer
	require.NoError(t, runSyncWorkerContext(t.Context(), cfg, syncWorkerRequest{Mode: "resync-build"}, &out))
	result := decodeSingleResult(t, &out)
	assert.Equal(t, "ok", result.Status)
	assert.True(t, result.DiscoveryComplete)
	assert.Equal(t, 3, result.Synced)
	assert.FileExists(t, cfg.DBPath+"-resync",
		"worker must leave the built replacement for the daemon to swap")
}

func TestSyncWorkerRejectsUnknownPrivacyPolicy(t *testing.T) {
	t.Setenv("AGENTSVIEW_DATA_DIR", t.TempDir())
	t.Setenv(syncWorkerPrivacyEnvVar, `{"ArchiveContent":"full","FutureRestriction":true}`)
	cmd := newSyncWorkerCommand()
	cmd.SetArgs([]string{"--mode", "invalid"})
	err := cmd.ExecuteContext(t.Context())
	require.ErrorContains(t, err, "sync-worker: loading running privacy policy")
	assert.ErrorContains(t, err, "FutureRestriction")
}

func TestSyncWorkerResyncUsesRunningPrivacyPolicy(t *testing.T) {
	cfg := testConfigWithClaudeFixture(t)
	database, err := archivedb.Wrap(db.Open(t.Context(), cfg.DBPath))
	require.NoError(t, err)
	engine := sync.NewEngine(t.Context(), database, workerEngineConfig(cfg))
	require.Equal(t, 3, engine.SyncAll(t.Context(), nil).Synced)
	engine.Close()
	require.NoError(t, database.Close())
	for i := range 2 {
		path := filepath.Join(cfg.AgentDirs[parser.AgentClaude][0], fmt.Sprintf("-home-proj%d", i), fmt.Sprintf("session%d.jsonl", i))
		content := fmt.Sprintf(`{"type":"user","uuid":"u1","cwd":"/work/proj%d","timestamp":"2026-01-01T00:00:00Z","message":{"role":"user","content":"changed"}}
{"type":"assistant","uuid":"a1","parentUuid":"u1","timestamp":"2026-01-01T00:00:01Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"call-bash","name":"Bash","input":{"command":"echo example"}}]}}
{"type":"user","uuid":"r1","parentUuid":"a1","timestamp":"2026-01-01T00:00:02Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"call-bash","content":"example output"}]}}
`, i)
		require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	}
	// The worker receives the running policy even after different settings are saved.
	require.NoError(t, cfg.SaveSettings(map[string]any{"archive_content": config.ArchiveContentUsage, "sync_include_cwd_prefixes": []string{"/no-match"}, "result_content_blocked_categories": []string{}}))
	cfg.ArchiveContent = config.ArchiveContentFull
	cfg.SyncIncludeCwdPrefixes = []string{"/work/proj0"}
	cfg.ResultContentBlockedCategories = []string{"Bash"}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("AGENTSVIEW_TEST_REAL_CLI", "1")
	t.Setenv("CLAUDE_PROJECTS_DIR", cfg.AgentDirs[parser.AgentClaude][0])
	result, err := launchSyncWorkerProcess(t.Context(), cfg, syncWorkerRequest{Mode: "resync-build"}, nil)
	require.NoError(t, err)
	require.Equal(t, "ok", result.Status)
	rebuilt, err := archivedb.Wrap(db.OpenReadOnly(t.Context(), cfg.DBPath+"-resync"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rebuilt.Close()) })
	page, err := rebuilt.ListSessions(t.Context(), db.SessionFilter{Limit: 10})
	require.NoError(t, err)
	require.Len(t, page.Sessions, 3)
	var foundBash bool
	for _, session := range page.Sessions {
		messages, err := rebuilt.GetAllMessages(t.Context(), session.ID)
		require.NoError(t, err)
		require.NotEmpty(t, messages)
		if session.ID == "session0" {
			assert.Equal(t, "changed", messages[0].Content)
		} else {
			assert.Equal(t, "hello", messages[0].Content)
		}
		for _, message := range messages {
			for _, call := range message.ToolCalls {
				if call.ToolUseID == "call-bash" {
					foundBash = true
					assert.Empty(t, call.ResultContent)
					assert.Positive(t, call.ResultContentLength)
				}
			}
		}
	}
	assert.True(t, foundBash)
}

func TestSyncWorkerResyncBuildReadsPreparedOldArchive(t *testing.T) {
	cfg := testConfigWithClaudeFixture(t)
	database, err := archivedb.Wrap(db.Open(t.Context(), cfg.DBPath))
	require.NoError(t, err)
	engine := sync.NewEngine(t.Context(), database, workerEngineConfig(cfg))
	require.Equal(t, 3, engine.SyncAll(t.Context(), nil).Synced)
	engine.Close()
	require.NoError(t, database.Close())
	conn, err := sql.Open("sqlite3", cfg.DBPath)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), `DELETE FROM session_pr_links; DELETE FROM stats WHERE key = 'session_pr_links_index_ready'; PRAGMA user_version = 129`)
	require.NoError(t, err)
	require.NoError(t, conn.Close())
	// The daemon prepares the old archive before the rebuild worker reads it.
	database, err = archivedb.Wrap(db.Open(t.Context(), cfg.DBPath))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	var out bytes.Buffer
	require.NoError(t, runSyncWorkerContext(t.Context(), cfg, syncWorkerRequest{Mode: "resync-build"}, &out))
	result := decodeSingleResult(t, &out)
	assert.Equal(t, "ok", result.Status)
	assert.True(t, result.DiscoveryComplete)
	assert.FileExists(t, cfg.DBPath+"-resync")
}

func TestSyncWorkerResyncBuildUsesConfiguredImagePolicy(t *testing.T) {
	cfg := testConfigWithClaudeFixture(t)
	claudeRoot := cfg.AgentDirs[parser.AgentClaude][0]
	imageSession := filepath.Join(claudeRoot, "-home-proj0", "session0.jsonl")
	imageContent := `[ {"type":"text","text":"before"},{"type":"input_image","image_url":"data:image/png;base64,AAEC"},{"type":"text","text":"after"} ]`
	require.NoError(t, os.WriteFile(imageSession, []byte(
		testjsonl.NewSessionBuilder().
			AddClaudeUser("2026-01-01T00:00:00Z", "hello").
			AddRaw(`{"type":"assistant","timestamp":"2026-01-01T00:00:01Z","message":{"content":[{"type":"tool_use","id":"call-image","name":"Read","input":{}}]}}`).
			AddRaw(fmt.Sprintf(`{"type":"user","timestamp":"2026-01-01T00:00:02Z","message":{"content":[{"type":"tool_result","tool_use_id":"call-image","content":%s}]}}`, imageContent)).
			String(),
	), 0o644))

	seedCfg := cfg
	seedCfg.ToolResultImages = config.ToolResultImagesKeep
	database, err := archivedb.Wrap(db.Open(t.Context(), cfg.DBPath))
	require.NoError(t, err)
	engine := sync.NewEngine(t.Context(), database, workerEngineConfig(seedCfg))
	require.Equal(t, 3, engine.SyncAll(t.Context(), nil).Synced)
	engine.Close()
	require.NoError(t, database.Close())

	cfg.ToolResultImages = config.ToolResultImagesDrop
	var out bytes.Buffer
	require.NoError(t, runSyncWorkerContext(t.Context(), cfg, syncWorkerRequest{Mode: "resync-build"}, &out))
	require.Equal(t, "ok", decodeSingleResult(t, &out).Status)

	replacement, err := archivedb.Wrap(db.Open(t.Context(), cfg.DBPath+"-resync"))
	require.NoError(t, err)
	defer func() { require.NoError(t, replacement.Close()) }()
	page, err := replacement.ListSessions(t.Context(), db.SessionFilter{})
	require.NoError(t, err)
	var foundImageCall bool
	for _, session := range page.Sessions {
		messages, err := replacement.GetAllMessages(t.Context(), session.ID)
		require.NoError(t, err)
		for _, message := range messages {
			for _, call := range message.ToolCalls {
				if call.ToolUseID != "call-image" {
					continue
				}
				foundImageCall = true
				assert.NotContains(t, call.ResultContent, "input_image")
				assert.NotContains(t, call.ResultContent, "data:image")
				for _, event := range call.ResultEvents {
					assert.NotContains(t, event.Content, "input_image")
				}
			}
		}
	}
	assert.True(t, foundImageCall, "fixture must reach the normalized tool-result tables")
}

// TestSyncWorkerResyncBuildAppliesClassifierConfig pins the classifier wiring
// for the resync-build worker: it runs in a fresh process, so unless it
// installs the configured automation patterns before building, the rebuilt
// archive's forced is_automated backfill classifies every session with only
// the built-in patterns.
func TestSyncWorkerResyncBuildAppliesClassifierConfig(t *testing.T) {
	cfg := testConfigWithClaudeFixture(t)
	cfg.Automated.Prefixes = []string{"hello"}
	t.Cleanup(func() {
		db.SetUserAutomationPrefixes(nil)
		db.SetUserAutomationSubstrings(nil)
		db.SetUserAutomationExactMatches(nil)
	})

	// Seed the archive with default patterns, so no session is automated.
	database, err := archivedb.Wrap(db.Open(t.Context(), cfg.DBPath))
	require.NoError(t, err)
	engine := sync.NewEngine(t.Context(), database, workerEngineConfig(cfg))
	require.Equal(t, 3, engine.SyncAll(t.Context(), nil).Synced)
	engine.Close()
	require.NoError(t, database.Close())

	var out bytes.Buffer
	require.NoError(t, runSyncWorkerContext(t.Context(), cfg, syncWorkerRequest{Mode: "resync-build"}, &out))
	require.Equal(t, "ok", decodeSingleResult(t, &out).Status)

	conn, err := sql.Open("sqlite3", cfg.DBPath+"-resync")
	require.NoError(t, err)
	defer conn.Close()
	var automated int
	require.NoError(t, conn.QueryRowContext(t.Context(),
		"SELECT COUNT(*) FROM sessions WHERE is_automated = 1",
	).Scan(&automated))
	assert.Equal(t, 3, automated,
		"the rebuilt archive must classify sessions with the configured user prefixes")
}

// markArchiveStale drops the archive's user_version so the next open reports
// NeedsResync, mimicking a parser data-version bump under a running daemon.
func markArchiveStale(t *testing.T, dbPath string) {
	t.Helper()

	conn, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), "PRAGMA user_version = 0")
	require.NoError(t, err)
	require.NoError(t, conn.Close())
}

// TestSyncWorkerRefusesResyncForLiveArchiveModes locks in the split-brain guard:
// the live-archive worker passes (sync/audit) run inside the daemon's writer
// handoff, so they must refuse a stale-version archive instead of swapping the
// file out from under the daemon's still-open reader pool.
func TestSyncWorkerRefusesResyncForLiveArchiveModes(t *testing.T) {
	for _, mode := range []string{"sync", "audit"} {
		t.Run(mode, func(t *testing.T) {
			cfg := testConfigWithClaudeFixture(t)
			database, err := archivedb.Wrap(db.Open(t.Context(), cfg.DBPath))
			require.NoError(t, err)
			engine := sync.NewEngine(t.Context(), database, workerEngineConfig(cfg))
			require.Equal(t, 3, engine.SyncAll(t.Context(), nil).Synced)
			engine.Close()
			require.NoError(t, database.Close())
			markArchiveStale(t, cfg.DBPath)

			before, err := os.Stat(cfg.DBPath)
			require.NoError(t, err)

			var out bytes.Buffer
			err = runSyncWorkerContext(t.Context(), cfg, syncWorkerRequest{Mode: mode}, &out)
			require.Error(t, err, "a live-archive worker must refuse a stale archive")
			require.ErrorContains(t, err, "resync")

			result := decodeSingleResult(t, &out)
			assert.Equal(t, "failed", result.Status)
			assert.False(t, result.DiscoveryComplete)
			assert.Contains(t, result.Error, "resync")

			after, err := os.Stat(cfg.DBPath)
			require.NoError(t, err)
			assert.True(t, os.SameFile(before, after),
				"the archive file must not be swapped out from under the daemon")
			assert.NoFileExists(t, cfg.DBPath+"-resync",
				"a refused pass must not stage a replacement archive")
		})
	}
}

// failOnResultWriter fails the Write that carries the terminal result line so a
// test can exercise a dropped terminal-result emit on an otherwise-ok pass.
type failOnResultWriter struct{ attempted bool }

func (w *failOnResultWriter) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte(`"result"`)) {
		w.attempted = true
		return 0, errors.New("terminal write failed")
	}
	return len(p), nil
}

// TestSyncWorkerNonZeroWhenTerminalResultWriteFails pins the exit contract: a
// pass that succeeds but whose terminal result cannot be written must still
// return a non-nil error so the child exits non-zero.
func TestSyncWorkerNonZeroWhenTerminalResultWriteFails(t *testing.T) {
	cfg := testConfigWithClaudeFixture(t)
	w := &failOnResultWriter{}
	err := runSyncWorkerContext(t.Context(), cfg, syncWorkerRequest{Mode: "startup"}, w)
	require.Error(t, err, "a dropped terminal result must fail the worker")
	assert.True(t, w.attempted, "the terminal result write was attempted")
	assert.ErrorContains(t, err, "terminal result")
}

// TestSyncWorkerStartupAbortedResyncFallsBackIncremental mirrors the
// in-process startup path: when the required resync safety-aborts (here: all
// sources vanished while the old archive has data), the worker must follow up
// with an incremental sync instead of reporting a bare abort, and the original
// archive must be preserved.
func TestSyncWorkerStartupAbortedResyncFallsBackIncremental(t *testing.T) {
	cfg := testConfigWithClaudeFixture(t)
	database, err := archivedb.Wrap(db.Open(t.Context(), cfg.DBPath))
	require.NoError(t, err)
	engine := sync.NewEngine(t.Context(), database, workerEngineConfig(cfg))
	require.Equal(t, 3, engine.SyncAll(t.Context(), nil).Synced)
	engine.Close()
	require.NoError(t, database.Close())
	markArchiveStale(t, cfg.DBPath)

	// Empty discovery against an archive with data safety-aborts the resync.
	claudeDir := cfg.AgentDirs[parser.AgentClaude][0]
	entries, err := os.ReadDir(claudeDir)
	require.NoError(t, err)
	for _, entry := range entries {
		require.NoError(t, os.RemoveAll(filepath.Join(claudeDir, entry.Name())))
	}

	var out bytes.Buffer
	require.NoError(t, runSyncWorkerContext(t.Context(), cfg, syncWorkerRequest{Mode: "startup"}, &out),
		"the incremental fallback must complete the pass")
	result := decodeSingleResult(t, &out)
	assert.Equal(t, "ok", result.Status,
		"a safety-aborted resync must fall back to the incremental sync")
	assert.True(t, result.DiscoveryComplete)

	database, err = archivedb.Wrap(db.Open(t.Context(), cfg.DBPath))
	require.NoError(t, err)
	defer database.Close()
	var total int
	require.NoError(t, database.Reader().QueryRow(t.Context(),
		"SELECT COUNT(*) FROM sessions",
	).Scan(&total))
	assert.Equal(t, 3, total, "the aborted resync must leave the archive intact")
}

// TestResyncBuildResultFromStatsToleratesMinorityParseFailures pins the
// resync-build completion semantics: resyncSwapAbortReason already folds the
// failure-majority judgment into stats.Aborted, so a completed build with a
// minority of permanent parse failures is a valid replacement the daemon must
// not discard.
func TestResyncBuildResultFromStatsToleratesMinorityParseFailures(t *testing.T) {
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	tests := []struct {
		name       string
		ctx        context.Context
		stats      sync.SyncStats
		buildErr   error
		wantStatus string
	}{
		{
			name:       "minority parse failures still ok",
			ctx:        t.Context(),
			stats:      sync.SyncStats{Synced: 10, Failed: 2},
			wantStatus: "ok",
		},
		{
			name:       "safety abort",
			ctx:        t.Context(),
			stats:      sync.SyncStats{Aborted: true},
			wantStatus: "aborted",
		},
		{
			name:       "deferred processing",
			ctx:        t.Context(),
			stats:      sync.SyncStats{Deferred: 1},
			wantStatus: "ok",
		},
		{
			name:       "build error",
			ctx:        t.Context(),
			stats:      sync.SyncStats{Synced: 10},
			buildErr:   errors.New("build boom"),
			wantStatus: "failed",
		},
		{
			name:       "operational failure that also set aborted",
			ctx:        t.Context(),
			stats:      sync.SyncStats{Aborted: true},
			buildErr:   errors.New("create resync temp db: boom"),
			wantStatus: "failed",
		},
		{
			name:       "cancelled context",
			ctx:        cancelled,
			stats:      sync.SyncStats{Synced: 10},
			wantStatus: "aborted",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := resyncBuildResultFromStats(tt.ctx, tt.stats, tt.buildErr)
			assert.Equal(t, tt.wantStatus, result.Status)
			if tt.wantStatus == "ok" {
				assert.True(t, result.DiscoveryComplete)
				require.NotNil(t, result.Stats)
				assert.Equal(t, tt.stats.Synced, result.Stats.Synced)
			} else {
				assert.NotEqual(t, "ok", result.Status)
			}
		})
	}
}

func TestWorkerRebuildHandsDeferredForkToWatcher(t *testing.T) {
	const parent = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	const child = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	const timestamp = "2026-09-01T10:00:00Z"
	cfg := testConfigWithClaudeFixture(t)
	root := t.TempDir()
	cfg.AgentDirs[parser.AgentCodex] = []string{root}
	childPath := filepath.Join(root, "rollout-2026-09-01T11-00-00-"+child+".jsonl")
	require.NoError(t, os.WriteFile(childPath, []byte(testjsonl.JoinJSONL(
		testjsonl.CodexForkedSessionMetaJSON(child, parent, "/work/project", "user", timestamp),
		testjsonl.CodexTurnContextWithIDJSON("gpt-5", "parent-turn", timestamp),
		testjsonl.CodexMsgJSON("assistant", "replayed answer", timestamp),
		testjsonl.CodexTurnContextWithIDJSON("gpt-5", "child-turn", timestamp),
		testjsonl.CodexMsgJSON("assistant", "child answer", timestamp),
	)), 0o600))
	database, _ := openTestWriteDB(t, cfg)
	var retry sync.WatchBatch
	engineCfg := workerEngineConfig(cfg)
	engineCfg.OnRebuildDeferred = func(batch sync.WatchBatch) bool { retry = batch; return true }
	engine := sync.NewEngine(t.Context(), database, engineCfg)
	t.Cleanup(engine.Close)
	restore := stubLaunchSyncWorker(t, func(ctx context.Context, cfg config.Config, request syncWorkerRequest, _ func(workerLine)) (workerResult, error) {
		var wire bytes.Buffer
		err := runSyncWorkerContext(ctx, cfg, request, &wire)
		return decodeSingleResult(t, &wire), err
	})
	t.Cleanup(restore)
	result, err, spawnFailed := runWorkerResyncBuild(t.Context(), t.Context(), cfg, engine, database, nil, true, nil)
	require.NoError(t, err)
	require.False(t, spawnFailed)
	assert.Equal(t, "ok", result.Status)
	assert.Equal(t, 1, result.Deferred)
	assert.True(t, statsFromWorkerResult(result).ArchiveRebuilt, "the returned stats must report the installed archive")
	assert.Equal(t, []string{childPath}, retry.Paths)
	assert.True(t, engine.StartupReconciled())
	assert.Less(t, database.GetSessionDataVersion(t.Context(), "codex:"+child), db.CurrentDataVersion())
	parentPath := filepath.Join(root, "rollout-2026-09-01T10-00-00-"+parent+".jsonl")
	require.NoError(t, os.WriteFile(parentPath, []byte(testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(parent, "/work/project", "user", timestamp),
		testjsonl.CodexTurnContextWithIDJSON("gpt-5", "parent-turn", timestamp),
	)), 0o600))
	require.NoError(t, engine.SyncPathsContext(t.Context(), retry.Paths))
	messages, err := database.GetAllMessages(t.Context(), "codex:"+child)
	require.NoError(t, err)
	require.Len(t, messages, 1)
	assert.Equal(t, "child answer", messages[0].Content)
	assert.Equal(t, db.CurrentDataVersion(), database.GetSessionDataVersion(t.Context(), "codex:"+child))
}

func TestStartupWorkerQueuesMissingParentAfterRestart(t *testing.T) {
	for _, mode := range []string{"startup", "sync"} {
		t.Run(mode, func(t *testing.T) {
			const parent = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
			const child = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
			const timestamp = "2026-09-01T10:00:00Z"
			cfg := testConfigWithClaudeFixture(t)
			root := t.TempDir()
			cfg.AgentDirs[parser.AgentCodex] = []string{root}
			childPath := filepath.Join(root, "rollout-2026-09-01T11-00-00-"+child+".jsonl")
			require.NoError(t, os.WriteFile(childPath, []byte(testjsonl.JoinJSONL(
				testjsonl.CodexForkedSessionMetaJSON(child, parent, "/work/project", "user", timestamp),
				testjsonl.CodexTurnContextWithIDJSON("gpt-5", "child-turn", timestamp),
				testjsonl.CodexMsgJSON("assistant", "child answer", timestamp),
			)), 0o600))
			var wire bytes.Buffer
			require.NoError(t, runSyncWorkerContext(t.Context(), cfg, syncWorkerRequest{Mode: mode, Startup: mode == "sync"}, &wire))
			result := decodeSingleResult(t, &wire)
			require.Equal(t, "ok", result.Status)
			require.Equal(t, 1, result.Deferred)
			assert.Empty(t, result.Error, "a startup whose only open work is queued retries has no error")
			database, _ := openTestWriteDB(t, cfg)
			var retries []sync.WatchBatch
			engineCfg := workerEngineConfig(cfg)
			engineCfg.OnRebuildDeferred = func(batch sync.WatchBatch) bool { retries = append(retries, batch); return true }
			engine := sync.NewEngine(t.Context(), database, engineCfg)
			t.Cleanup(engine.Close)
			completeWorkerStartupReconciliation(t.Context(), reconcileRootPaths(cfg), statsFromWorkerResult(result),
				engine.RetainSubagentLinkRetry, engine,
				func(batch sync.WatchBatch) bool { retries = append(retries, batch); return true }, engine.RecordStartupReconciled)
			assert.True(t, engine.StartupReconciled())
			require.NotEmpty(t, retries)
			assert.Contains(t, retries[0].Paths, childPath)
		})
	}
}

func TestSyncWorkerSyncModeSyncsLikeStartup(t *testing.T) {
	t.Parallel()
	cfg := testConfigWithClaudeFixture(t)
	var out bytes.Buffer
	require.NoError(t, runSyncWorkerContext(t.Context(), cfg, syncWorkerRequest{Mode: "sync"}, &out))
	result := decodeSingleResult(t, &out)
	assert.Equal(t, "ok", result.Status)
	assert.True(t, result.DiscoveryComplete)
	assert.Equal(t, 3, result.Synced)
}

func TestSyncWorkerKeepsExistingIndexes(t *testing.T) {
	t.Parallel()
	cfg := testConfigWithClaudeFixture(t)
	seed := dbtest.OpenTestDBAt(t, cfg.DBPath)
	require.NoError(t, writeOneSession(t.Context(), seed))
	require.NoError(t, seed.Close())

	var out bytes.Buffer
	require.NoError(t, runSyncWorkerContext(t.Context(), cfg, syncWorkerRequest{Mode: "sync"}, &out))
	assertSyncIndexes(t, cfg.DBPath, 4, true, true)
}

func syncTestHasFTS5(t *testing.T, archive *archivedb.DB) bool {
	t.Helper()
	var available bool
	require.NoError(t, archive.Reader().QueryRow(t.Context(), "SELECT EXISTS(SELECT 1 FROM pragma_module_list WHERE name='fts5')").Scan(&available))
	return available
}

// A writable open would repair missing indexes before we could inspect them.
func assertSyncIndexes(t *testing.T, path string, sessions int, messageReady, checkTools bool) {
	t.Helper()
	ctx := t.Context()
	archive, err := archivedb.Wrap(db.OpenReadOnly(ctx, path))
	require.NoError(t, err)
	defer archive.Close()
	var count int
	require.NoError(t, archive.Reader().QueryRow(ctx, "SELECT count(*) FROM sessions").Scan(&count))
	assert.Equal(t, sessions, count)
	if !syncTestHasFTS5(t, archive) {
		return
	}
	assert.True(t, archive.HasFTS(ctx), "word search must stay readable")
	var exists bool
	require.NoError(t, archive.Reader().QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE name='message_trigram_fts')").Scan(&exists))
	assert.Equal(t, messageReady, exists)
	if checkTools {
		assert.True(t, archive.ToolIndexReady(ctx))
	}
}

// A live sync that holds a fork for retry fails, and the result the daemon
// logs names the fork and its missing parent.
func TestSyncWorkerFailureNamesDeferredFork(t *testing.T) {
	t.Parallel()
	const parent = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	const child = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	const timestamp = "2026-09-01T10:00:00Z"
	cfg := testConfigWithClaudeFixture(t)
	root := t.TempDir()
	cfg.AgentDirs[parser.AgentCodex] = []string{root}
	childPath := filepath.Join(root, "rollout-2026-09-01T11-00-00-"+child+".jsonl")
	require.NoError(t, os.WriteFile(childPath, []byte(testjsonl.JoinJSONL(
		testjsonl.CodexForkedSessionMetaJSON(child, parent, "/work/project", "user", timestamp),
		testjsonl.CodexTurnContextWithIDJSON("gpt-5", "child-turn", timestamp),
		testjsonl.CodexMsgJSON("assistant", "child answer", timestamp),
	)), 0o600))
	var wire bytes.Buffer

	err := runSyncWorkerContext(t.Context(), cfg, syncWorkerRequest{Mode: "sync"}, &wire)

	want := "1 session waits for a retry; why: codex:" + child + " (" + childPath +
		"): could not read the Codex session it was forked from (" + parent + ")"
	require.EqualError(t, err, "sync worker sync: failed ("+want+")")
	result := decodeSingleResult(t, &wire)
	assert.Equal(t, "failed", result.Status)
	assert.Equal(t, want, result.Error)
}

// Run the real worker body and protocol through the daemon's writer handoff.
// Only process creation is replaced, keeping both sides on temporary archives.
func TestWorkerParentLinkHandoff(t *testing.T) {
	for _, tc := range []struct {
		name             string
		mode             string
		failLink         bool
		loseResult       bool
		retryWithWorker  bool
		failSource       bool
		wantIdlePasses   int
		discardBuild     bool
		cancelAfterBuild bool
	}{
		{name: "sync repair", mode: "sync"},
		{name: "sync retry", mode: "sync", failLink: true},
		{name: "audit retry", mode: "audit", failLink: true},
		{name: "lost sync result", mode: "sync", failLink: true, loseResult: true},
		{name: "sync completes pending links", mode: "sync", failLink: true, retryWithWorker: true},
		{name: "unchanged audit completes pending links", mode: "audit", failLink: true, retryWithWorker: true},
		{name: "failed sync completes pending links", mode: "sync", failLink: true, retryWithWorker: true, failSource: true},
		{name: "failed audit completes pending links", mode: "audit", failLink: true, retryWithWorker: true, failSource: true},
		{name: "installed rebuild completes pending links", mode: "resync-build", failLink: true, retryWithWorker: true},
		{name: "installed rebuild with canceled cache reload", mode: "resync-build", failLink: true, retryWithWorker: true, cancelAfterBuild: true},
		{name: "discarded rebuild retains pending links", mode: "resync-build", failLink: true, retryWithWorker: true, discardBuild: true, wantIdlePasses: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testConfigWithClaudeFixture(t)
			var initial bytes.Buffer
			require.NoError(t, runSyncWorkerContext(t.Context(), cfg, syncWorkerRequest{Mode: "startup"}, &initial))
			database, lock := openTestWriteDB(t, cfg)
			for _, id := range []string{"worker-parent", "worker-child"} {
				require.NoError(t, database.UpsertSession(t.Context(), db.Session{
					ID: id, Agent: "zencoder", Project: "project", Machine: "local",
					RelationshipType: "continuation",
				}))
			}
			require.NoError(t, database.InsertMessages(t.Context(), []db.Message{{
				SessionID: "worker-parent", Ordinal: 0, Role: "assistant",
				Content: "spawn child", HasToolUse: true,
				ToolCalls: []db.ToolCall{{
					ToolUseID: "spawn", ToolName: "Task", SubagentSessionID: "worker-child",
				}},
			}}))
			if tc.mode == "audit" {
				// An audit links after a source change; unlike full sync it skips
				// global linking when every source is unchanged.
				path := filepath.Join(cfg.AgentDirs[parser.AgentClaude][0], "-home-proj0", "new-session.jsonl")
				content := testjsonl.NewSessionBuilder().
					AddClaudeUser("2026-01-01T00:00:00Z", "changed transcript").
					AddClaudeAssistant("2026-01-01T00:00:01Z", "new reply").String()
				require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
			}
			raw, err := sql.Open("sqlite3", cfg.DBPath)
			require.NoError(t, err)
			defer raw.Close()
			if tc.failLink {
				_, err = raw.ExecContext(t.Context(), `CREATE TRIGGER fail_worker_link
					BEFORE UPDATE OF parent_session_id ON sessions WHEN NEW.id = 'worker-child'
					BEGIN SELECT RAISE(FAIL, 'injected worker link failure'); END`)
				require.NoError(t, err)
			}
			em := &scopedEmitter{scopes: make(chan string, 8)}
			engineConfig := workerEngineConfig(cfg)
			engineConfig.Emitter = em
			engine := sync.NewEngine(t.Context(), database, engineConfig)
			defer engine.Close()
			engine.RecordStartupReconciled(sync.SyncStats{}, nil)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var terminal workerResult
			restore := stubLaunchSyncWorker(t, func(
				ctx context.Context, cfg config.Config, request syncWorkerRequest, _ func(workerLine),
			) (workerResult, error) {
				mode := request.Mode
				var wire bytes.Buffer
				workerErr := runSyncWorkerContext(ctx, cfg, request, &wire)
				terminal = decodeSingleResult(t, &wire)
				if mode == "resync-build" {
					if tc.discardBuild {
						require.NoError(t, os.Remove(engine.ResyncTempPath()))
					}
					if tc.cancelAfterBuild {
						cancel()
					}
				}
				if tc.loseResult {
					// The worker has finished its writes, but the daemon receives
					// no terminal line, as when cancellation kills a started worker.
					return readWorkerResult(&bytes.Buffer{}, nil)
				}
				return terminal, workerErr
			})
			defer restore()
			if tc.mode != "audit" {
				_, _, err = runWorkerSyncPass(t.Context(), t.Context(), cfg, engine, database, lock, false, nil)
				require.Zero(t, terminal.Synced)
			} else {
				err = runArchiveAudit(t.Context(), cfg, engine, database, lock, em, nil)
				require.Equal(t, 1, terminal.Synced)
			}
			require.Zero(t, terminal.Tombstoned)
			require.NotNil(t, terminal.Stats)
			require.Zero(t, terminal.Stats.CwdUpdated)
			if tc.failLink {
				require.Error(t, err)
				if tc.loseResult {
					require.ErrorContains(t, err, "0 terminal results")
				}
				_, err = raw.ExecContext(t.Context(), `DROP TRIGGER fail_worker_link`)
				require.NoError(t, err)
				require.NoError(t, raw.Close())
				if tc.retryWithWorker {
					if tc.failSource {
						root := t.TempDir()
						cfg.AgentDirs[parser.AgentGemini] = []string{root}
						path := filepath.Join(root, "tmp", "project", "chats", "session-broken.json")
						require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
						require.NoError(t, os.WriteFile(path, []byte(`{"messages": invalid}`), 0o600))
					}
					switch tc.mode {
					case "sync":
						_, _, err = runWorkerSyncPass(ctx, t.Context(), cfg, engine, database, lock, false, nil)
					case "audit":
						err = runArchiveAudit(ctx, cfg, engine, database, lock, em, nil)
					case "resync-build":
						_, err, _ = runWorkerResyncBuild(ctx, t.Context(), cfg, engine, database, nil, true, nil)
					}
					switch {
					case tc.failSource:
						require.Error(t, err)
						require.Positive(t, terminal.Failed)
						require.Equal(t, 1, terminal.Stats.LinksUpdated,
							"source failure must not hide the completed repair")
					case tc.discardBuild:
						require.ErrorContains(t, err, "swap resync database")
					case tc.cancelAfterBuild:
						require.ErrorIs(t, err, context.Canceled)
						require.ErrorContains(t, err, "reloading skip cache after swap")
					default:
						require.NoError(t, err)
					}
					if tc.mode != "resync-build" {
						require.Zero(t, terminal.Synced)
					}
					require.False(t, terminal.Stats.LinksPending)
					child, err := database.GetSession(t.Context(), "worker-child")
					require.NoError(t, err)
					require.NotNil(t, child)
					if tc.discardBuild {
						require.Nil(t, child.ParentSessionID,
							"the worker has not completed linking in the live archive")
					} else {
						require.Equal(t, new("worker-parent"), child.ParentSessionID)
					}
					require.NoError(t, engine.ReconcileProviderRoots(t.Context(),
						parser.AgentClaude, cfg.AgentDirs[parser.AgentClaude]))
					assert.Equal(t, tc.wantIdlePasses, engine.LastReconciliationResult().Metrics.GlobalLinkPasses,
						"only unfinished linking should require an idle global pass")
				} else {
					require.NoError(t, engine.ReconcileProviderRootsGrouped(t.Context(), []sync.ProviderRootsGroup{
						{Agent: parser.AgentClaude, Roots: cfg.AgentDirs[parser.AgentClaude]},
					}))
				}
			} else {
				require.NoError(t, err)
				assert.Equal(t, 1, statsFromWorkerResult(terminal).LinksUpdated)
				require.Len(t, em.scopes, 2, "a link-only worker repair must refresh clients")
				assert.Equal(t, "sessions", <-em.scopes)
				assert.Equal(t, "sync", <-em.scopes)
			}
			child, err := database.GetSession(t.Context(), "worker-child")
			require.NoError(t, err)
			require.NotNil(t, child)
			assert.Equal(t, new("worker-parent"), child.ParentSessionID,
				"the unchanged poll must finish links left by a failed worker")
			assert.False(t, engine.PendingSubagentLinks(), "a successful retry must clear pending work")
		})
	}
}

func TestCollectorOnlyUpgradeResyncClearsNeedsResyncAndPreservesRemoteSessions(t *testing.T) {
	dataDir := t.TempDir()
	cfg := config.Config{
		DataDir:        dataDir,
		DBPath:         filepath.Join(dataDir, "sessions.db"),
		InstallationID: "0123456789abcdef0123456789abcdef",
		RemoteHosts: []config.RemoteHost{
			{
				Host:      "remote-box",
				Transport: config.RemoteTransportHTTP,
				URL:       "https://remote-box.example.test",
				Token:     "remote-token",
			},
		},
	}
	database, err := archivedb.Wrap(db.Open(t.Context(), cfg.DBPath))
	require.NoError(t, err)
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID:           "remote-box~session-1",
		Project:      "proj",
		Machine:      "remote-box",
		Agent:        "claude",
		FilePath:     new("remote-box:/home/user/.claude/projects/p/s.jsonl"),
		MessageCount: 1,
	}))
	require.NoError(t, database.InsertMessages(t.Context(), []db.Message{{
		SessionID:     "remote-box~session-1",
		Ordinal:       0,
		Role:          "user",
		Content:       "remote collector session",
		ContentLength: 24,
	}}))
	require.NoError(t, database.Close())
	markArchiveStale(t, cfg.DBPath)

	var out bytes.Buffer
	require.NoError(t, runSyncWorkerContext(
		t.Context(), cfg, syncWorkerRequest{Mode: "startup"}, &out,
	))
	result := decodeSingleResult(t, &out)
	assert.Equal(t, "ok", result.Status)
	assert.True(t, result.DiscoveryComplete)
	require.NotNil(t, result.Stats)
	assert.False(t, result.Stats.Aborted)
	assert.Equal(t, 1, result.Stats.OrphanedCopied)

	reopened, err := archivedb.Wrap(db.OpenReadOnly(t.Context(), cfg.DBPath))
	require.NoError(t, err)
	defer func() { require.NoError(t, reopened.Close()) }()
	assert.False(t, reopened.NeedsResync(),
		"collector-only upgrade resync must clear NeedsResync()")

	preserved, err := reopened.GetSession(t.Context(), "remote-box~session-1")
	require.NoError(t, err)
	require.NotNil(t, preserved, "remote session must survive collector resync")
	msgs, err := reopened.GetAllMessages(t.Context(), "remote-box~session-1")
	require.NoError(t, err)
	require.Len(t, msgs, 1)
	assert.Equal(t, "remote collector session", msgs[0].Content)
}

func TestSyncWorkerStreamsSessionRefresh(t *testing.T) {
	t.Parallel()
	cfg := testConfigWithClaudeFixture(t)
	var out bytes.Buffer
	require.NoError(t, runSyncWorkerContext(t.Context(), cfg, syncWorkerRequest{Mode: "sync"}, &out))
	var refresh, result bool
	scanner := bufio.NewScanner(&out)
	for scanner.Scan() {
		var line workerLine
		require.NoError(t, json.Unmarshal(scanner.Bytes(), &line))
		if line.SessionsChanged {
			refresh = true
		}
		if line.Result != nil {
			assert.True(t, refresh, "refresh must precede the result")
			result = true
		}
	}
	require.NoError(t, scanner.Err())
	assert.True(t, refresh)
	assert.True(t, result)
}

func TestWorkerOpenDefersIncompleteToolIndex(t *testing.T) {
	ctx := t.Context()
	cfg := testConfigWithClaudeFixture(t)
	database := dbtest.OpenTestDBAt(t, cfg.DBPath)
	require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "DELETE FROM stats WHERE key='tool_substring_index_ready'")
		return err
	}))
	require.NoError(t, database.Close())
	database, lock, err := openWorkerWriteDB(ctx, cfg, nil)
	require.NoError(t, err)
	defer closeWriteDB(database, lock)
	require.True(t, database.SearchRepairPending())
	var state string
	require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, "SELECT value FROM stats WHERE key='tool_substring_index_ready'").Scan(&state)
	}))
	assert.NotEqual(t, "1:ready", state)
}

// A restored archive keeps the installation ID of the computer it came from.
// Sessions this host syncs from a root with no configured machine must be
// stored under reporting_machine_id, or per-machine reports credit this host's
// work to the computer the archive came from.
func TestLocalSyncStoresSessionsUnderReportingMachine(t *testing.T) {
	t.Parallel()
	const host = "00112233445566778899aabbccddeeff"
	cfg := testConfigWithClaudeFixture(t)
	cfg.ReportingMachineID = host
	database := dbtest.OpenTestDBAt(t, cfg.DBPath)
	engine := sync.NewEngine(t.Context(), database, localSyncEngineConfig(cfg))
	t.Cleanup(engine.Close)

	engine.SyncAll(t.Context(), nil)

	for i := range 3 {
		session, err := database.GetSession(t.Context(), fmt.Sprintf("session%d", i))
		require.NoError(t, err)
		require.NotNil(t, session)
		assert.Equal(t, host, session.Machine)
	}
}

func writeStartupTestSession(t *testing.T, path string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(testjsonl.NewSessionBuilder().
		AddClaudeUser("2026-01-01T00:00:00Z", "hello").
		AddClaudeAssistant("2026-01-01T00:00:01Z", "hi").String()), 0o644))
}

// The daemon retains the unreadable file for retry before clearing startup.
func TestStartupWorkerQueuesUnreadableFile(t *testing.T) {
	t.Setenv("T3CODE_HOME", t.TempDir())
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("requires filesystem read permissions")
	}
	cfg := testConfigWithClaudeFixture(t)
	root := cfg.AgentDirs[parser.AgentClaude][0]
	for _, i := range []int{1, 2} {
		require.NoError(t, os.Remove(filepath.Join(root, fmt.Sprintf("-home-proj%d", i), fmt.Sprintf("session%d.jsonl", i))))
	}
	bad := filepath.Join(root, "-home-proj0", "a0000.jsonl")
	writeStartupTestSession(t, bad)
	require.NoError(t, os.Chmod(bad, 0))
	defer func() { _ = os.Chmod(bad, 0o600) }()
	database, lock := openTestWriteDB(t, cfg)
	require.NoError(t, database.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), "INSERT OR REPLACE INTO stats(key, value) VALUES ('scoped_upgrade_pending', 1)")
		return err
	}))
	var batches []sync.WatchBatch
	ecfg := workerEngineConfig(cfg)
	ecfg.OnRebuildDeferred = func(b sync.WatchBatch) bool { batches = append(batches, b); return true }
	engine := sync.NewEngine(t.Context(), database, ecfg)
	defer engine.Close()
	restore := stubLaunchSyncWorker(t, func(ctx context.Context, cfg config.Config, req syncWorkerRequest, _ func(workerLine)) (workerResult, error) {
		var result workerResult
		err := runSyncWorkerStartup(ctx, cfg, req, func(l workerLine) {
			if l.Result != nil {
				result = *l.Result
			}
		}, func(sync.Progress) {})
		if result.Status != "ok" {
			return result, &workerReportedError{detail: result.Error}
		}
		return result, err
	})
	defer restore()

	// Same sequence as runServe's completeWorkerStartup.
	result, err := runWorkerWritePass(t.Context(), t.Context(), cfg, engine, database, lock, "startup", nil)
	t.Logf("worker: status=%s failed=%d onlyFile=%v err=%v", result.Status, result.Failed, result.OnlyFileFailures, err)
	pending, pendingErr := database.ScopedUpgradePending(t.Context())
	require.NoError(t, pendingErr)
	assert.True(t, pending, "the worker must leave the marker set until its failed file is queued")
	wr, _ := startupWorkerOutcome(result, err)
	stats := statsFromWorkerResult(wr)
	if !queueWorkerRetries(t.Context(), engine, database, wr, &stats, err, true) {
		stats.Aborted = true
	}
	pending, pendingErr = database.ScopedUpgradePending(t.Context())
	require.NoError(t, pendingErr)
	assert.False(t, pending, "the daemon may clear the marker after retaining the retry")
	completeWorkerStartupReconciliation(t.Context(), reconcileRootPaths(cfg), stats,
		engine.RetainSubagentLinkRetry, engine,
		func(b sync.WatchBatch) bool { batches = append(batches, b); return true },
		func(s sync.SyncStats, e error) { t.Logf("recorded gapErr=%v", e); engine.RecordStartupReconciled(s, e) })
	assert.True(t, engine.StartupReconciled(), "startup_pending must clear when only a separately retried file failed")

	require.NotEmpty(t, batches)
	assert.Equal(t, []string{bad}, batches[0].Paths)
	assert.False(t, batches[0].FullSync)
	require.Len(t, batches, 2)
	assert.Equal(t, []string{bad}, batches[1].Paths)
}
