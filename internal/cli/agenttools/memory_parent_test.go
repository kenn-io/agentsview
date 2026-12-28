package agenttools

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/cli/daemonctl"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/service"
	"go.kenn.io/agentsview/internal/servicehttp"
	"go.kenn.io/kit/agenthook"
)

func stubLaunchProcesses(t *testing.T, chain ...clitest.FakeProcess) {
	t.Helper()
	original := lookupLaunchProcess
	t.Cleanup(func() { lookupLaunchProcess = original })
	start := int32(os.Getppid())
	lookupLaunchProcess = func(_ context.Context, pid int32) (launchProcess, error) {
		i := int(pid - start)
		if pid < start || i >= len(chain) {
			return launchProcess{}, fmt.Errorf("no process %d", pid)
		}
		p := chain[i]
		next := pid + 1
		if i == len(chain)-1 {
			next = 1
		}
		return launchProcess{Name: p.Name, PPID: next, Cmdline: func(context.Context) ([]string, error) {
			if p.Args != nil {
				return append([]string{p.Name}, p.Args...), nil
			}
			switch processAgent(p.Name) {
			case "claude":
				return []string{p.Name, "-p"}, nil
			case "codex":
				return []string{p.Name, "exec"}, nil
			}
			return []string{p.Name}, nil
		}, Environ: func(context.Context) ([]string, error) {
			if p.Env == nil {
				return nil, errors.New("environment unavailable")
			}
			return p.Env, nil
		}}, nil
	}
}

func stubLaunchArchive(t *testing.T) *archivedb.DB {
	t.Helper()
	database := dbtest.OpenTestDB(t)
	original := resolveLaunchAnnotator
	t.Cleanup(func() {
		resolveLaunchAnnotator = original
	})
	resolveLaunchAnnotator = func(context.Context, *cobra.Command) (service.SessionAnnotator, func(), error) {
		return service.NewDirectBackend(database, nil).(service.SessionAnnotator), func() {}, nil
	}
	return database
}

// captureLaunchParent runs the hook's launcher steps alone.
func captureLaunchParent(ctx context.Context, cmd *cobra.Command, started time.Time) error {
	parent, err := findLaunchParent(ctx)
	if err != nil || parent.parentID == "" {
		return err
	}
	in, err := readSessionStartInput(ctx, cmd.InOrStdin(), agenthook.Agent(parent.childAgent))
	if err != nil {
		return err
	}
	return parent.record(ctx, cmd, in, started)
}

func runLaunchHook(t *testing.T, payload string) (string, error) {
	t.Helper()
	cmd := &cobra.Command{}
	var stderr bytes.Buffer
	cmd.SetIn(strings.NewReader(payload))
	cmd.SetErr(&stderr)
	return stderr.String(), captureLaunchParent(t.Context(), cmd, time.Now())
}

func TestCaptureLaunchParentLinksEachProviderPair(t *testing.T) {
	chain := func(child, launcher string, env, args []string) []clitest.FakeProcess {
		return []clitest.FakeProcess{{Name: "sh"}, {Name: child, Env: env, Args: args}, {Name: "bash"}, {Name: launcher}}
	}
	for _, tc := range []struct {
		name, wantChild, wantParent string
		chain                       []clitest.FakeProcess
	}{
		{"detached claude", clitest.ChildSessionID, clitest.ClaudeLauncherID, []clitest.FakeProcess{{Name: "sh"}, {Name: "claude", Env: []string{"CLAUDE_CODE_SESSION_ID=" + clitest.ClaudeLauncherID}}}},
		{"detached codex", clitest.ChildSessionID, "codex:" + clitest.CodexLauncherID, []clitest.FakeProcess{{Name: "sh"}, {Name: "claude", Env: []string{"CODEX_THREAD_ID=" + clitest.CodexLauncherID}}}},
		{"claude from claude", clitest.ChildSessionID, clitest.ClaudeLauncherID, chain("claude.exe", "claude", []string{"CLAUDE_CODE_SESSION_ID=" + clitest.ClaudeLauncherID}, nil)},
		{"claude from codex", clitest.ChildSessionID, "codex:" + clitest.CodexLauncherID, chain("claude", "codex", []string{"CODEX_THREAD_ID=" + clitest.CodexLauncherID}, nil)},
		{"codex from claude", "codex:" + clitest.ChildSessionID, clitest.ClaudeLauncherID, chain("codex", "claude.exe", []string{"CLAUDE_CODE_SESSION_ID=" + clitest.ClaudeLauncherID}, nil)},
		{"codex from codex", "codex:" + clitest.ChildSessionID, "codex:" + clitest.CodexLauncherID, chain("codex.exe", "codex", []string{"CODEX_SESSION_ID=" + clitest.CodexLauncherID}, nil)},
		{"closest codex", clitest.ChildSessionID, "codex:" + clitest.CodexLauncherID, []clitest.FakeProcess{
			{Name: "sh"},
			{Name: "claude", Env: []string{"CLAUDE_CODE_SESSION_ID=" + clitest.ClaudeLauncherID, "CODEX_THREAD_ID=" + clitest.CodexLauncherID}},
			{Name: "bash"},
			{Name: "codex"},
			{Name: "bash"},
			{Name: "claude"},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			database := stubLaunchArchive(t)
			stubLaunchProcesses(t, tc.chain...)
			stderr, err := runLaunchHook(t, clitest.SessionStartPayload("startup"))
			require.NoError(t, err, stderr)

			// The link is stored before either transcript syncs.
			link, err := database.GetSessionExternalParent(t.Context(), tc.wantChild)
			require.NoError(t, err)
			assert.Equal(t, tc.wantParent, link.ParentSessionID)
		})
	}
}

func TestCaptureLaunchParentRecordsNothing(t *testing.T) {
	for _, tc := range []struct {
		name      string
		payload   string
		chain     []clitest.FakeProcess
		wantErr   bool
		wantChild string
	}{
		{"no launcher", clitest.SessionStartPayload("startup"), []clitest.FakeProcess{
			{Name: "sh"}, {Name: "claude", Env: []string{}}, {Name: "bash"},
		}, false, clitest.ChildSessionID},
		{"detached mixed ancestry", clitest.SessionStartPayload("startup"), []clitest.FakeProcess{
			{Name: "sh"}, {Name: "claude", Env: []string{"CLAUDE_CODE_SESSION_ID=" + clitest.ClaudeLauncherID, "CODEX_THREAD_ID=" + clitest.CodexLauncherID}},
		}, false, clitest.ChildSessionID},
		{"no agent ancestor", clitest.SessionStartPayload("startup"), []clitest.FakeProcess{{Name: "sh"}, {Name: "bash"}}, false, clitest.ChildSessionID},
		{"missing launcher variable", clitest.SessionStartPayload("startup"), []clitest.FakeProcess{
			{Name: "sh"}, {Name: "claude", Env: []string{"PATH=/bin"}}, {Name: "codex"},
		}, false, clitest.ChildSessionID},
		{"invalid launcher ID", clitest.SessionStartPayload("startup"), []clitest.FakeProcess{
			{Name: "sh"}, {Name: "claude", Env: []string{"CODEX_THREAD_ID=not-a-uuid"}}, {Name: "codex"},
		}, true, clitest.ChildSessionID},
		{"same agent without readable environment", clitest.SessionStartPayload("startup"), []clitest.FakeProcess{
			{Name: "sh"}, {Name: "claude"}, {Name: "claude"},
		}, false, clitest.ChildSessionID},
		{"interactive claude with stale ID", clitest.SessionStartPayload("startup"), []clitest.FakeProcess{{Name: "sh"}, {Name: "claude", Args: []string{}, Env: []string{"CODEX_THREAD_ID=" + clitest.CodexLauncherID}}, {Name: "bash"}, {Name: "terminal"}}, false, clitest.ChildSessionID},
		{"interactive codex with stale ID", clitest.SessionStartPayload("startup"), []clitest.FakeProcess{{Name: "sh"}, {Name: "codex", Args: []string{}, Env: []string{"CLAUDE_CODE_SESSION_ID=" + clitest.ClaudeLauncherID}}, {Name: "bash"}, {Name: "terminal"}}, false, "codex:" + clitest.ChildSessionID},
		{"resume event", clitest.SessionStartPayload("resume"), []clitest.FakeProcess{{Name: "sh"}, {Name: "claude", Env: []string{"CODEX_THREAD_ID=" + clitest.CodexLauncherID}}, {Name: "codex"}}, false, clitest.ChildSessionID},
		{"clear event", clitest.SessionStartPayload("clear"), []clitest.FakeProcess{{Name: "sh"}, {Name: "claude", Env: []string{"CODEX_THREAD_ID=" + clitest.CodexLauncherID}}, {Name: "codex"}}, false, clitest.ChildSessionID},
		{"compact event", clitest.SessionStartPayload("compact"), []clitest.FakeProcess{{Name: "sh"}, {Name: "claude", Env: []string{"CODEX_THREAD_ID=" + clitest.CodexLauncherID}}, {Name: "codex"}}, false, clitest.ChildSessionID},
		{"unreadable process", clitest.SessionStartPayload("startup"), nil, true, clitest.ChildSessionID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			database := stubLaunchArchive(t)

			stubLaunchProcesses(t, tc.chain...)
			_, err := runLaunchHook(t, tc.payload)
			if tc.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			_, err = database.GetSessionExternalParent(t.Context(), tc.wantChild)
			require.ErrorIs(t, err, sql.ErrNoRows)
		})
	}
}

func TestCaptureLaunchParentWithoutCodexHome(t *testing.T) {
	homeEnv := "HOME"
	if runtime.GOOS == "windows" {
		homeEnv = "USERPROFILE"
	}
	t.Setenv(homeEnv, "")
	for _, tc := range []struct {
		name, launcher, sessionEnv, wantParent string
	}{
		{"codex", "codex", "CODEX_THREAD_ID=" + clitest.CodexLauncherID, "codex:" + clitest.CodexLauncherID},
		{"claude", "claude", "CLAUDE_CODE_SESSION_ID=" + clitest.ClaudeLauncherID, clitest.ClaudeLauncherID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			database := stubLaunchArchive(t)
			stubLaunchProcesses(t, clitest.FakeProcess{Name: "sh"},
				clitest.FakeProcess{Name: "claude", Env: []string{tc.sessionEnv}},
				clitest.FakeProcess{Name: tc.launcher, Env: []string{"CODEX_HOME=~"}})
			_, err := runLaunchHook(t, clitest.SessionStartPayload("startup"))
			require.NoError(t, err)
			link, err := database.GetSessionExternalParent(t.Context(), clitest.ChildSessionID)
			require.NoError(t, err)
			assert.Equal(t, tc.wantParent, link.ParentSessionID)
		})
	}
}

func TestOneShotRunArguments(t *testing.T) {
	t.Parallel()
	p := launchProcess{Cmdline: func(context.Context) ([]string, error) { return []string{"codex", "-m", "model", "exec"}, nil }}
	assert.True(t, oneShotRun(t.Context(), p, "codex"))
}

func TestLookupGopsutilProcessReadsAncestryAndEnvironment(t *testing.T) {
	t.Parallel()
	self, err := lookupGopsutilProcess(t.Context(), int32(os.Getpid()))
	require.NoError(t, err)
	assert.Equal(t, int32(os.Getppid()), self.PPID)
	assert.NotEmpty(t, self.Name)
	args, err := self.Cmdline(t.Context())
	require.NoError(t, err)
	assert.NotEmpty(t, args)
	env, err := self.Environ(t.Context())
	require.NoError(t, err)
	assert.NotEmpty(t, env)
}

// flakyAnnotator fails its first `failures` writes, then records the link.
type flakyAnnotator struct {
	service.SessionAnnotator
	failures, calls int
	err             error
	child, parent   string
	starts          []time.Time
}

func (a *flakyAnnotator) SetSessionParent(ctx context.Context, id, parentID string) (*db.SessionExternalParent, error) {
	started, _ := service.LauncherStart(ctx)
	a.starts = append(a.starts, started)
	a.calls++
	if a.calls <= a.failures {
		return nil, a.err
	}
	a.child, a.parent = id, parentID
	return &db.SessionExternalParent{SessionID: id, ParentSessionID: parentID}, nil
}

func stubFlakyLaunchArchive(t *testing.T, annotator service.SessionAnnotator) {
	t.Helper()
	original := resolveLaunchAnnotator
	t.Cleanup(func() { resolveLaunchAnnotator = original })
	resolveLaunchAnnotator = func(context.Context, *cobra.Command) (service.SessionAnnotator, func(), error) {
		return annotator, func() {}, nil
	}
}

func TestCaptureLaunchParentWriteRetryPolicy(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(server.Close)
	backend := servicehttp.NewHTTPBackendForServer(server.URL, "", servicehttp.HTTPServerCapabilities{APIVersion: service.LauncherStartAPIVersion}).(service.SessionAnnotator)
	_, unauthorized := backend.SetSessionParent(t.Context(), "child", "parent")
	status, _, ok := servicehttp.HTTPErrorDetails(unauthorized)
	require.True(t, ok)
	require.Equal(t, http.StatusUnauthorized, status)
	for _, tc := range []struct {
		name      string
		err       error
		failures  int
		wantCalls int
		queued    bool
	}{
		{"recovers", errors.New("database is locked"), 2, 3, false},
		{"unavailable writer", errors.New("connection refused"), 1 << 30, 0, true},
		{"daemon rejection", service.ErrSourceChanged, 1 << 30, 0, true},
		{"unauthorized daemon", unauthorized, 1 << 30, 0, true},
		{"rejected link", fmt.Errorf("%w: cycle", db.ErrSessionExternalParentInvalid), 1 << 30, 1, false},
		{"read-only backend", db.ErrReadOnly, 1 << 30, 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dataDir := t.TempDir()
			t.Setenv("AGENTSVIEW_DATA_DIR", dataDir)
			synctest.Test(t, func(t *testing.T) {
				annotator := &flakyAnnotator{failures: tc.failures, err: tc.err}
				stubFlakyLaunchArchive(t, annotator)
				stubLaunchProcesses(t,
					clitest.FakeProcess{Name: "sh"},
					clitest.FakeProcess{Name: "claude", Env: []string{"CODEX_THREAD_ID=" + clitest.CodexLauncherID}},
					clitest.FakeProcess{Name: "codex"},
				)
				ctx, cancel := context.WithTimeout(t.Context(), memorySessionStartTimeout)
				defer cancel()
				cmd := &cobra.Command{}
				cmd.SetIn(strings.NewReader(clitest.SessionStartPayload("startup")))
				started := time.Now()
				err := captureLaunchParent(ctx, cmd, started)
				switch {
				case tc.wantCalls == 3:
					require.NoError(t, err)
					assert.Equal(t, clitest.ChildSessionID, annotator.child)
					assert.Equal(t, "codex:"+clitest.CodexLauncherID, annotator.parent)
					for _, got := range annotator.starts {
						assert.Equal(t, started, got)
					}
				case tc.queued:
					require.NoError(t, err)
				default:
					require.ErrorIs(t, err, tc.err)
				}
				if tc.wantCalls == 0 {
					assert.Greater(t, annotator.calls, 1)
				} else {
					assert.Equal(t, tc.wantCalls, annotator.calls)
				}
				data, err := os.ReadFile(service.PendingLauncherPath(dataDir, clitest.ChildSessionID))
				if !tc.queued {
					assert.ErrorIs(t, err, os.ErrNotExist)
					return
				}
				require.NoError(t, err)
				var pending daemonctl.PendingLaunch
				require.NoError(t, json.Unmarshal(data, &pending))
				assert.Equal(t, clitest.ChildSessionID, pending.SessionID)
				assert.Equal(t, "codex:"+clitest.CodexLauncherID, pending.ParentSessionID)
				assert.True(t, pending.StartedAt.Equal(started))
			})
		})
	}
}

func TestMemorySessionStartCaptureHasOwnDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		original := RunMemorySessionStart
		t.Cleanup(func() { RunMemorySessionStart = original })
		database := stubLaunchArchive(t)
		RunMemorySessionStart = func(ctx context.Context, _ MemorySessionStartRequest) error {
			_, err := database.GetSessionExternalParent(ctx, clitest.ChildSessionID)
			require.ErrorIs(t, err, sql.ErrNoRows)
			<-ctx.Done()
			return ctx.Err()
		}
		stubLaunchProcesses(t, clitest.FakeProcess{Name: "sh"},
			clitest.FakeProcess{Name: "claude", Env: []string{"CLAUDE_CODE_SESSION_ID=" + clitest.ClaudeLauncherID}},
			clitest.FakeProcess{Name: "claude"})
		// Each process lookup takes a while, and the input lands just
		// before the deadline, which starts after the refresh: the lookup
		// has to be done by then.
		lookup := lookupLaunchProcess
		lookupLaunchProcess = func(ctx context.Context, pid int32) (launchProcess, error) {
			time.Sleep(200 * time.Millisecond)
			return lookup(ctx, pid)
		}
		input, harness := io.Pipe()
		defer input.Close()
		go func() {
			time.Sleep(memorySessionStartTimeout + memoryHookInputTimeout - 100*time.Millisecond)
			_, _ = io.WriteString(harness, clitest.SessionStartPayload("startup"))
			_ = harness.Close()
		}()
		cmd := newRootCommand()
		cmd.SetIn(input)
		cmd.SetErr(&bytes.Buffer{})
		cmd.SetArgs([]string{"memory", "session-start", "--hook"})
		require.NoError(t, cmd.Execute())
		link, err := database.GetSessionExternalParent(t.Context(), clitest.ChildSessionID)
		require.NoError(t, err)
		assert.Equal(t, clitest.ClaudeLauncherID, link.ParentSessionID)
	})
}

func TestMemorySessionStartKeepsEditDuringRefresh(t *testing.T) {
	t.Setenv("AGENTSVIEW_DISABLE_AUTO_SYNC", "0")
	synctest.Test(t, func(t *testing.T) {
		original := RunMemorySessionStart
		t.Cleanup(func() { RunMemorySessionStart = original })
		database := stubLaunchArchive(t)
		backend := service.NewDirectBackend(database, nil).(service.SessionAnnotator)
		RunMemorySessionStart = func(ctx context.Context, _ MemorySessionStartRequest) error {
			time.Sleep(time.Millisecond)
			_, err := backend.SetSessionParent(ctx, clitest.ChildSessionID, "claude:chosen")
			require.NoError(t, err)
			time.Sleep(time.Millisecond)
			return nil
		}
		stubLaunchProcesses(t, clitest.FakeProcess{Name: "sh"},
			clitest.FakeProcess{Name: "claude", Env: []string{"CODEX_THREAD_ID=" + clitest.CodexLauncherID}},
			clitest.FakeProcess{Name: "codex"})
		cmd := newRootCommand()
		cmd.SetIn(strings.NewReader(clitest.SessionStartPayload("startup")))
		cmd.SetErr(&bytes.Buffer{})
		cmd.SetArgs([]string{"memory", "session-start", "--hook"})
		require.NoError(t, cmd.Execute())
		link, err := database.GetSessionExternalParent(t.Context(), clitest.ChildSessionID)
		require.NoError(t, err)
		assert.Equal(t, "claude:chosen", link.ParentSessionID)
	})
}

func TestMemorySessionStartInvalidModeDoesNotCapture(t *testing.T) {
	database := stubLaunchArchive(t)
	stubLaunchProcesses(t, clitest.FakeProcess{Name: "sh"},
		clitest.FakeProcess{Name: "claude", Env: []string{"CLAUDE_CODE_SESSION_ID=" + clitest.ClaudeLauncherID}},
		clitest.FakeProcess{Name: "claude"})
	cmd := newRootCommand()
	cmd.SetIn(strings.NewReader(clitest.SessionStartPayload("startup")))
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{"memory", "session-start", "--hook", "--mode", "invalid"})
	require.NoError(t, cmd.Execute())
	_, err := database.GetSessionExternalParent(t.Context(), clitest.ChildSessionID)
	require.ErrorIs(t, err, sql.ErrNoRows)
}
