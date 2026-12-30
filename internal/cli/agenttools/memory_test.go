package agenttools

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/agenthook"
	"go.kenn.io/kit/daemon"

	"go.kenn.io/agentsview/internal/buildinfo"
	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/cli/daemonctl"
	"go.kenn.io/agentsview/internal/cli/daemontest"
	"go.kenn.io/agentsview/internal/cli/runtimestate"
	"go.kenn.io/agentsview/internal/cli/runtimetest"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/servicehttp"
	"go.kenn.io/agentsview/internal/skills"
	"go.kenn.io/agentsview/internal/storage"
)

func TestMemorySessionStartUsesPluginEnvironment(t *testing.T) {
	original := RunMemorySessionStart
	t.Cleanup(func() { RunMemorySessionStart = original })
	t.Setenv("AGENTSVIEW_MEMORY_MODE", "hosted-contributor")
	t.Setenv("AGENTSVIEW_MEMORY_TARGET", "team")

	var got MemorySessionStartRequest
	RunMemorySessionStart = func(
		_ context.Context, req MemorySessionStartRequest,
	) error {
		got = req
		return nil
	}

	_, err := clitest.ExecuteCommand(newRootCommand(), "memory", "session-start")
	require.NoError(t, err)
	assert.Equal(t, MemorySessionStartRequest{
		Mode: MemoryModeHostedContributor, Target: "team",
	}, got)
}

func TestMemoryContributorIgnoresMCPReadTargetEnvironment(t *testing.T) {
	original := RunMemorySessionStart
	t.Cleanup(func() { RunMemorySessionStart = original })
	t.Setenv("AGENTSVIEW_MEMORY_MODE", "hosted-contributor")
	t.Setenv("AGENTSVIEW_MEMORY_TARGET", "team")
	t.Setenv("AGENTSVIEW_MEMORY_PG", "true")

	var got MemorySessionStartRequest
	RunMemorySessionStart = func(
		_ context.Context, req MemorySessionStartRequest,
	) error {
		got = req
		return nil
	}

	_, err := clitest.ExecuteCommand(newRootCommand(), "memory", "session-start")
	require.NoError(t, err)
	assert.Equal(t, MemorySessionStartRequest{
		Mode: MemoryModeHostedContributor, Target: "team",
	}, got)
}

func TestMemorySessionStartExplicitFlagsOverridePluginEnvironment(t *testing.T) {
	original := RunMemorySessionStart
	t.Cleanup(func() { RunMemorySessionStart = original })
	t.Setenv("AGENTSVIEW_MEMORY_MODE", "hosted-reader")
	t.Setenv("AGENTSVIEW_MEMORY_SERVER", "https://wrong.example")

	var got MemorySessionStartRequest
	RunMemorySessionStart = func(
		_ context.Context, req MemorySessionStartRequest,
	) error {
		got = req
		return nil
	}

	_, err := clitest.ExecuteCommand(newRootCommand(), "memory", "session-start",
		"--mode", "local")
	require.NoError(t, err)
	assert.Equal(t, MemorySessionStartRequest{Mode: MemoryModeLocal}, got)
}

func TestMemorySessionStartHookReportsFailureWithoutBlocking(t *testing.T) {
	original := RunMemorySessionStart
	t.Cleanup(func() { RunMemorySessionStart = original })
	RunMemorySessionStart = func(
		context.Context, MemorySessionStartRequest,
	) error {
		return errors.New("remote unavailable")
	}
	stubLaunchProcesses(t)

	cmd := newRootCommand()
	var stderr bytes.Buffer
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"memory", "session-start", "--hook"})
	require.NoError(t, cmd.Execute())
	assert.Contains(t, stderr.String(), "remote unavailable")
}

func TestMemorySessionStartHookPointsCompactedSessionToHistory(t *testing.T) {
	original := RunMemorySessionStart
	t.Cleanup(func() { RunMemorySessionStart = original })
	RunMemorySessionStart = func(context.Context, MemorySessionStartRequest) error {
		return errors.New("refresh failed")
	}
	// Codex sends a null transcript_path when it keeps no rollout file.
	codex := `{"session_id":"` + clitest.ChildSessionID + `","hook_event_name":"SessionStart","source":"compact","cwd":"/tmp","transcript_path":null,"model":"m","permission_mode":"default"}`
	// After a manual compaction, Codex runs the hook with source "compact" only
	// when the next turn starts. A session closed before then resumes with
	// source "resume", and the rollout's last conversation record is the
	// compaction. The resume's own turn has started when the hook runs.
	codexResume := func(records ...string) string {
		path := filepath.Join(t.TempDir(), "rollout-2026-09-01T10-00-00-"+clitest.ChildSessionID+".jsonl")
		require.NoError(t, os.WriteFile(path, []byte(strings.Join(records, "\n")+"\n"), 0o600))
		return `{"session_id":"` + clitest.ChildSessionID + `","hook_event_name":"SessionStart","source":"resume","cwd":"/tmp","transcript_path":"` + filepath.ToSlash(path) + `","model":"m","permission_mode":"default"}`
	}
	userTurn := `{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}}`
	compacted := `{"type":"compacted","payload":{"message":"","replacement_history":[]}}`
	afterCompaction := []string{
		`{"type":"world_state","payload":{}}`,
		`{"type":"turn_context","payload":{}}`,
		`{"type":"event_msg","payload":{"type":"task_complete"}}`,
		`{"type":"event_msg","payload":{"type":"task_started"}}`,
		`{"type":"turn_context","payload":{}}`,
	}
	for _, tc := range []struct {
		name, payload string
		wantHint      bool
		mode, pg      string
	}{
		{name: "claude compact", payload: clitest.SessionStartPayload("compact"), wantHint: true},
		{name: "codex compact", payload: codex, wantHint: true},
		{name: "rejected memory mode", payload: clitest.SessionStartPayload("compact"), wantHint: true, mode: "hosted_reader"},
		{name: "rejected memory setting", payload: clitest.SessionStartPayload("compact"), wantHint: true, mode: "hosted-reader", pg: "yes"},
		{name: "startup", payload: clitest.SessionStartPayload("startup")},
		{name: "codex resume after manual compaction", payload: codexResume(append([]string{userTurn, compacted}, afterCompaction...)...), wantHint: true},
		{name: "codex resume after a turn since compaction", payload: codexResume(append([]string{compacted}, append(afterCompaction, userTurn)...)...)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("AGENTSVIEW_MEMORY_MODE", tc.mode)
			t.Setenv("AGENTSVIEW_MEMORY_PG", tc.pg)
			stubLaunchProcesses(t, clitest.FakeProcess{Name: "sh"})
			var stdout bytes.Buffer
			cmd := newMemorySessionStartCommand()
			cmd.SetArgs([]string{"--hook"})
			cmd.SetIn(strings.NewReader(tc.payload))
			cmd.SetOut(&stdout)
			cmd.SetErr(io.Discard)
			require.NoError(t, cmd.ExecuteContext(t.Context()))
			if !tc.wantHint {
				assert.Empty(t, stdout.String())
				return
			}
			assert.Equal(t, 1, strings.Count(stdout.String(), "\n"))
			for _, want := range []string{
				"search_content", `session_id "` + clitest.ChildSessionID + `"`,
				"include_active: true", "include_one_shot: true", "include_automated: true",
			} {
				assert.Contains(t, stdout.String(), want)
			}
			assert.NotContains(t, stdout.String(), "turns since a revert")
		})
	}
}

func TestMemorySessionStartHookRecordsLauncherWithoutServer(t *testing.T) {
	t.Setenv("AGENTSVIEW_DATA_DIR", t.TempDir())
	t.Setenv("AGENTSVIEW_NO_DAEMON", "")
	daemontest.ForbidStartBackgroundServeForTransport(t, "hook must not start a server")
	original := requestMemoryLocalRefresh
	t.Cleanup(func() { requestMemoryLocalRefresh = original })
	var gotHook bool
	requestMemoryLocalRefresh = func(_ context.Context, hook bool) error {
		gotHook = hook
		return nil
	}
	stubLaunchProcesses(t, clitest.FakeProcess{Name: "sh"},
		clitest.FakeProcess{Name: "claude", Env: []string{"CLAUDE_CODE_SESSION_ID=" + clitest.ClaudeLauncherID}},
		clitest.FakeProcess{Name: "claude"})

	cmd := newRootCommand()
	var stderr bytes.Buffer
	cmd.SetIn(strings.NewReader(clitest.SessionStartPayload("startup")))
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"memory", "session-start", "--hook"})
	require.NoError(t, cmd.Execute())
	assert.Empty(t, stderr.String())
	assert.True(t, gotHook)

	cfg, err := config.LoadMinimalFor(config.ScopeLocal)
	require.NoError(t, err)
	database, err := daemonctl.OpenReadOnlyDB(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = database.Close() })
	link, err := database.GetSessionExternalParent(t.Context(), clitest.ChildSessionID)
	require.NoError(t, err)
	assert.Equal(t, clitest.ClaudeLauncherID, link.ParentSessionID)
}

func TestMemoryHookRefreshUsesRunningServer(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("AGENTSVIEW_DATA_DIR", dir)
	daemontest.ForbidStartBackgroundServeForTransport(t, "hook must not start a server")
	var refreshed atomic.Bool
	ping := daemon.NewPingHandler(daemon.PingHandlerOptions{Service: runtimestate.DaemonService, Version: buildinfo.Version})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/memory/refresh" {
			refreshed.Store(true)
			w.WriteHeader(http.StatusAccepted)
			return
		}
		ping.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	host, port := clitest.SplitTestServerURL(t, server.URL)
	runtimetest.WriteDaemonRuntime(t, dir, host, port, buildinfo.Version, false)

	require.NoError(t, requestLocalMemoryRefresh(t.Context(), true))
	assert.True(t, refreshed.Load())
}

func TestMemoryHookRefreshSkipsServerThatIsNotAnswering(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, dir string)
	}{
		{"no runtime", func(*testing.T, string) {}},
		{"starting", func(t *testing.T, dir string) {
			t.Helper()
			runtimestate.MarkDaemonStarting(t.Context(), dir)
			t.Cleanup(func() { runtimestate.UnmarkDaemonStarting(dir) })
		}},
		{"unreachable", func(t *testing.T, dir string) {
			t.Helper()
			runtimetest.WriteUnreachableDaemonRuntime(t, dir, false)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("AGENTSVIEW_DATA_DIR", dir)
			daemontest.ForbidStartBackgroundServeForTransport(t, "hook must not start a server")
			tc.setup(t, dir)
			require.NoError(t, requestLocalMemoryRefresh(t.Context(), true))
		})
	}
}

func TestMemoryHookRefreshReportsIncompatibleServer(t *testing.T) {
	dir := runtimetest.RuntimeTestDir(t)
	t.Setenv("AGENTSVIEW_DATA_DIR", dir)
	daemontest.ForbidStartBackgroundServeForTransport(t, "hook must not replace a server")
	runtimetest.WriteLiveRuntime(t, dir, false, clitest.WithRuntimeVersion("old"), runtimetest.WithRuntimeAPIVersion(runtimestate.DaemonAPIVersion-1))
	_, want := runtimestate.FindIncompatibleWritableDaemonRuntime(t.Context(), dir)
	require.Error(t, want)
	require.EqualError(t, requestLocalMemoryRefresh(t.Context(), true), want.Error())
}

func TestMemoryPluginConflictDiagnosticPreservesStandaloneSkill(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	pkg, err := skills.RenderPackage(skills.HarnessClaude, "dev", skills.Remote{})
	require.NoError(t, err)
	path := filepath.Join(home, pkg[0].RelativePath)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(pkg[0].Content), 0o644))

	pluginRoot := t.TempDir()
	pluginSkill := filepath.Join(pluginRoot, "skills",
		"agentsview-finding-history", "SKILL.md")
	require.NoError(t, os.MkdirAll(filepath.Dir(pluginSkill), 0o755))
	require.NoError(t, os.WriteFile(pluginSkill, []byte(pkg[0].Content), 0o644))

	var diagnostics bytes.Buffer
	reportMemoryPluginConflicts(t.Context(), &diagnostics, pluginRoot)
	assert.Contains(t, diagnostics.String(), "duplicates managed standalone skill")
	body, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, pkg[0].Content, string(body))

	modified := pkg[0].Content + "\nlocal edit\n"
	require.NoError(t, os.WriteFile(path, []byte(modified), 0o644))
	diagnostics.Reset()
	reportMemoryPluginConflicts(t.Context(), &diagnostics, pluginRoot)
	assert.Contains(t, diagnostics.String(), "conflicts with user-managed skill")
	body, err = os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, modified, string(body))
}

func TestMemoryPluginWarnsAboutStandaloneHook(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, "claude"))
	pluginRoot := t.TempDir()
	pluginSkill := filepath.Join(pluginRoot, "skills", "agentsview-finding-history", "SKILL.md")
	require.NoError(t, os.MkdirAll(filepath.Dir(pluginSkill), 0o755))
	require.NoError(t, os.WriteFile(pluginSkill, []byte("skill"), 0o644))
	var diagnostics bytes.Buffer
	reportMemoryPluginConflicts(t.Context(), &diagnostics, pluginRoot)
	assert.NotContains(t, diagnostics.String(), "standalone SessionStart hook found")
	_, err := agenthook.Install(agenthook.AgentClaude, sessionStartHookOptions())
	require.NoError(t, err)
	diagnostics.Reset()
	reportMemoryPluginConflicts(t.Context(), &diagnostics, pluginRoot)
	assert.Contains(t, diagnostics.String(), "standalone SessionStart hook found")
}

func TestMemorySessionStartUsesBoundedContext(t *testing.T) {
	original := RunMemorySessionStart
	t.Cleanup(func() { RunMemorySessionStart = original })

	var called bool
	RunMemorySessionStart = func(
		ctx context.Context, req MemorySessionStartRequest,
	) error {
		called = true
		assert.Equal(t, MemoryModeLocal, req.Mode)
		deadline, ok := ctx.Deadline()
		require.True(t, ok)
		remaining := time.Until(deadline)
		assert.Positive(t, remaining)
		assert.LessOrEqual(t, remaining, memorySessionStartTimeout)
		return nil
	}

	_, err := clitest.ExecuteCommand(newRootCommand(), "memory", "session-start")
	require.NoError(t, err)
	assert.True(t, called)
}

func TestMemorySessionStartDisableSwitchSkipsRequest(t *testing.T) {
	original := RunMemorySessionStart
	t.Cleanup(func() { RunMemorySessionStart = original })
	t.Setenv("AGENTSVIEW_DISABLE_AUTO_SYNC", "1")

	RunMemorySessionStart = func(
		context.Context, MemorySessionStartRequest,
	) error {
		require.Fail(t, "disabled automatic sync must not request a refresh")
		return nil
	}

	database := stubLaunchArchive(t)
	stubLaunchProcesses(t, clitest.FakeProcess{Name: "sh"}, clitest.FakeProcess{Name: "claude", Env: []string{"CLAUDE_CODE_SESSION_ID=" + clitest.ClaudeLauncherID}}, clitest.FakeProcess{Name: "claude"})
	cmd := newRootCommand()
	cmd.SetIn(strings.NewReader(clitest.SessionStartPayload("startup")))
	cmd.SetArgs([]string{"memory", "session-start", "--hook"})
	require.NoError(t, cmd.Execute())
	link, err := database.GetSessionExternalParent(t.Context(), clitest.ChildSessionID)
	require.NoError(t, err)
	assert.Equal(t, clitest.ClaudeLauncherID, link.ParentSessionID)

	_, err = clitest.ExecuteCommand(newRootCommand(), "memory", "session-start", "--mode", "invalid")
	require.ErrorContains(t, err, "unknown --mode")
}

func TestMemorySessionStartDispatchesHostedModes(t *testing.T) {
	original := RunMemorySessionStart
	t.Cleanup(func() { RunMemorySessionStart = original })
	t.Setenv("AGENTSVIEW_SERVER_TOKEN", "reader-token")

	var got []MemorySessionStartRequest
	RunMemorySessionStart = func(
		_ context.Context, req MemorySessionStartRequest,
	) error {
		got = append(got, req)
		return nil
	}

	_, err := clitest.ExecuteCommand(newRootCommand(), "memory", "session-start",
		"--mode", "hosted-contributor", "--target", "team")
	require.NoError(t, err)
	_, err = clitest.ExecuteCommand(newRootCommand(), "memory", "session-start",
		"--mode", "hosted-reader", "--server", "https://memory.example")
	require.NoError(t, err)

	require.Len(t, got, 2)
	assert.Equal(t, MemorySessionStartRequest{
		Mode: MemoryModeHostedContributor, Target: "team",
	}, got[0])
	assert.Equal(t, MemorySessionStartRequest{
		Mode: MemoryModeHostedReader, Server: servicehttp.Server{URL: "https://memory.example", Token: "reader-token"},
	}, got[1])
}

func TestMemorySessionStartRejectsInvalidModeFlags(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want string
	}{
		{"ambiguous reader", []string{"--mode", "hosted-reader", "--server", "https://memory.example", "--pg"}, "exactly one of --server or --pg"},
		{"reader missing target", []string{"--mode", "hosted-reader"}, "exactly one of --server or --pg"},
		{"reader token without server", []string{"--mode", "hosted-reader", "--pg", "--server-token-file", "token"}, "--server-token-file requires --server"},
		{"reader named remote", []string{"--mode", "hosted-reader", "--server", "https://memory.example", "--target", "team"}, "--target requires --pg"},
		{"contributor remote", []string{"--mode", "hosted-contributor", "--server", "https://memory.example"}, "hosted-contributor mode accepts only --target"},
		{"local hosted flag", []string{"--target", "team"}, "local mode does not accept hosted target flags"},
		{"unknown mode", []string{"--mode", "other"}, "unknown --mode"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			original := RunMemorySessionStart
			t.Cleanup(func() { RunMemorySessionStart = original })
			RunMemorySessionStart = func(
				context.Context, MemorySessionStartRequest,
			) error {
				require.Fail(t, "invalid mode flags must fail before dispatch")
				return nil
			}

			args := append([]string{"memory", "session-start"}, test.args...)
			_, err := clitest.ExecuteCommand(newRootCommand(), args...)
			require.Error(t, err)
			assert.ErrorContains(t, err, test.want)
		})
	}
}

func TestRunMemorySessionStartUsesRoleOwner(t *testing.T) {
	originalLocal := requestMemoryLocalRefresh
	originalContributor := requestMemoryContributorRefresh
	originalReader := checkMemoryHostedReader
	t.Cleanup(func() {
		requestMemoryLocalRefresh = originalLocal
		requestMemoryContributorRefresh = originalContributor
		checkMemoryHostedReader = originalReader
	})

	var calls []string
	requestMemoryLocalRefresh = func(_ context.Context, hook bool) error {
		calls = append(calls, fmt.Sprintf("local:%t", hook))
		return nil
	}
	requestMemoryContributorRefresh = func(_ context.Context, target string) error {
		calls = append(calls, "contributor:"+target)
		return nil
	}
	checkMemoryHostedReader = func(
		_ context.Context, req MemorySessionStartRequest,
	) error {
		calls = append(calls, "reader:"+req.Server.URL)
		return nil
	}

	require.NoError(t, executeMemorySessionStart(t.Context(),
		MemorySessionStartRequest{Mode: MemoryModeLocal, Hook: true}))
	require.NoError(t, executeMemorySessionStart(t.Context(),
		MemorySessionStartRequest{
			Mode: MemoryModeHostedContributor, Target: "team",
		}))
	require.NoError(t, executeMemorySessionStart(t.Context(),
		MemorySessionStartRequest{
			Mode: MemoryModeHostedReader, Server: servicehttp.Server{URL: "https://memory.example"},
		}))

	assert.Equal(t, []string{
		"local:true", "contributor:team", "reader:https://memory.example",
	}, calls)
}

func TestHostedContributorNotifiesConfiguredPGOwner(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("AGENTSVIEW_DATA_DIR", dir)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte(`
[pg]
url = "postgres://db.example/archive?sslmode=require"
schema = "agentsview"
machine_name = "laptop"
`), 0o600))
	original := notifyMemoryReplicaWatch
	t.Cleanup(func() { notifyMemoryReplicaWatch = original })

	notifyMemoryReplicaWatch = func(
		_ context.Context, dataDir, backend, target string,
	) error {
		assert.Equal(t, dir, dataDir)
		assert.Equal(t, "pg", backend)
		assert.Empty(t, target)
		return nil
	}

	require.NoError(t, requestHostedContributorRefresh(t.Context(), ""))
}

func TestHostedReaderChecksConfiguredPGWithoutLocalDaemon(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("AGENTSVIEW_DATA_DIR", dir)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte(`
[pg]
url = "postgres://db.example/archive?sslmode=require"
schema = "agentsview"
machine_name = "laptop"
`), 0o600))
	original := probeMemoryHostedReaderPostgreSQL
	t.Cleanup(func() { probeMemoryHostedReaderPostgreSQL = original })

	called := false
	probeMemoryHostedReaderPostgreSQL = func(
		_ context.Context, target storage.ReplicaTarget,
	) error {
		called = true
		assert.Equal(t,
			"postgres://db.example/archive?sslmode=require",
			target.URL)
		assert.Equal(t, "agentsview", target.Schema)
		return nil
	}

	require.NoError(t, checkHostedReaderAvailability(t.Context(),
		MemorySessionStartRequest{Mode: MemoryModeHostedReader, PG: true}))
	assert.True(t, called)
}

func TestHostedReaderChecksExplicitServerWithToken(t *testing.T) {
	t.Parallel()
	hub, hits := clitest.CountingHub(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/base/api/v1/version", r.URL.Path)
		assert.Equal(t, "Bearer reader-token", r.Header.Get("Authorization"))
		clitest.WriteJSONResponse(w, `{"api_version":4}`)
	})
	require.NoError(t, checkHostedReaderAvailability(t.Context(), MemorySessionStartRequest{
		Mode: MemoryModeHostedReader, Server: servicehttp.Server{URL: hub.URL + "/base", Token: "reader-token"},
	}))
	assert.Equal(t, int64(1), hits.Load())
}

func TestMemoryRefreshSchedulerCoalescesBurst(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		queue := NewMemoryRefreshQueue()
		var runs atomic.Int32
		go RunMemoryRefreshScheduler(ctx, queue.Requests, time.Second, func() {
			runs.Add(1)
		})

		queue.Notify()
		queue.Notify()
		queue.Notify()
		time.Sleep(time.Second)
		synctest.Wait()

		assert.Equal(t, int32(1), runs.Load())
	})
}

func TestPostMemoryRefreshTargetsAuthenticatedQueueRoute(t *testing.T) {
	t.Parallel()
	var serverURL string
	server := httptest.NewServer(http.HandlerFunc(func(
		w http.ResponseWriter, r *http.Request,
	) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/memory-base/api/v1/memory/refresh", r.URL.Path)
		assert.Equal(t, serverURL, r.Header.Get("Origin"))
		assert.Equal(t, "Bearer test-token", r.Header.Get("Authorization"))
		w.WriteHeader(http.StatusAccepted)
	}))
	serverURL = server.URL
	t.Cleanup(server.Close)

	require.NoError(t, postMemoryRefresh(
		t.Context(), server.URL+"/memory-base/", "test-token",
	))
}
