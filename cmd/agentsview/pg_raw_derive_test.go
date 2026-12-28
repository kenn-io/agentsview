package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gofrs/flock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/buildinfo"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/ingest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/providers"
	"go.kenn.io/agentsview/internal/pricing/catalog"
	"go.kenn.io/agentsview/internal/rawderive"
	"go.kenn.io/agentsview/internal/server"
)

func TestPGRawReparseRequiresNonemptyRunID(t *testing.T) {
	for _, args := range [][]string{{"--run-id", ""}, {"--run-id", " "}, {"--repair=false"}} {
		t.Run(fmt.Sprint(args), func(t *testing.T) {
			cmd := newPGRawReparseCommand()
			cmd.SetOut(io.Discard)
			cmd.SetErr(io.Discard)
			cmd.SetArgs(args)
			require.EqualError(t, cmd.ExecuteContext(t.Context()), "raw-reparse requires --run-id")
		})
	}
}

func TestPGRawRuntimeChild(t *testing.T) {
	t.Parallel()
	if os.Getenv("RAW_RUNTIME_CHILD") != "1" {
		return
	}
	<-t.Context().Done()
}

func TestPGRawRuntimeReadinessCancellationJoinsChild(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	entered := make(chan *exec.Cmd, 1)
	joined := make(chan struct{})
	r := newPGRawRuntime(t.Context(), time.Hour, func(ctx context.Context) {
		calls.Add(1)
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestPGRawRuntimeChild$")
		cmd.Env = []string{"RAW_RUNTIME_CHILD=1"}
		if err := cmd.Start(); err != nil {
			entered <- nil
			return
		}
		entered <- cmd
		_ = cmd.Wait()
		close(joined)
	})
	assert.Zero(t, calls.Load(), "preparation must not start claims")
	r.Start()
	r.Start()
	var child *exec.Cmd
	select {
	case child = <-entered:
	case <-time.After(3 * time.Second):
		require.FailNow(t, "worker did not start")
	}
	require.NotNil(t, child)
	r.Stop()
	select {
	case <-joined:
	default:
		require.FailNow(t, "Stop returned before child Wait")
	}
	require.NotNil(t, child.ProcessState)
	r.Start()
	r.Stop()
	assert.EqualValues(t, 1, calls.Load())
}

func TestPGRawRuntimeClosedBeforeReadinessNeverStarts(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	r := newPGRawRuntime(t.Context(), time.Second, func(context.Context) { calls.Add(1) })
	r.Stop()
	r.Start()
	r.Stop()
	assert.Zero(t, calls.Load())
}

func TestMain(m *testing.M) {
	if handled, code := rawderive.RunParserChild(os.Args[1:]); handled {
		os.Exit(code)
	}
	// Match the default daemon fixtures; replacement tests set their own versions.
	buildinfo.Version = "test"
	if os.Getenv("AGENTSVIEW_TEST_REAL_CLI") == "1" {
		startBackgroundServeForTransport = ensureBackgroundServe
		disableExternalNetworkForRealCLITest()
		if os.Getenv("AGENTSVIEW_TEST_FIXED_PRICING") == "1" {
			// Restart fixtures exercise real syncs, which share a lock with
			// pricing refresh. Serve fixed catalogs so a slow external fetch
			// cannot hold that lock past the fixture's HTTP deadline.
			catalog.Transport = pricingCatalogTransport{}
		}
		// Tests wait for these children, so poll quickly for startup.
		atomic.StoreInt64(&startProbeTickNanos, int64(20*time.Millisecond))
		for name, target := range map[string]*time.Duration{
			testStartupSyncGraceVar: &deferredStartupSyncGracePeriod,
			testServeDrainVar:       &serveDrainTimeout,
		} {
			if value := os.Getenv(name); value != "" {
				var err error
				if *target, err = time.ParseDuration(value); err != nil {
					panic(err)
				}
			}
		}
		main()
		return
	}
	// Serve fixed pricing catalogs for in-process tests so push and usage
	// paths never stall on external HTTPS fetches.
	catalog.Transport = pricingCatalogTransport{}
	os.Exit(runWithTestRuntimeRoot(m))
}

func TestShellNoDaemonDoesNotLeakIntoTests(t *testing.T) {
	home := t.TempDir()
	tests := []string{
		"TestDoSyncSkipsRedundantDaemonInitialSync",
	}
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^("+strings.Join(tests, "|")+")$", "-test.timeout=2m", "-test.v")
	isolateCLISources(t, home)
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(key, "AGENTSVIEW_") || key == testRuntimeRootVar {
			continue
		}
		cmd.Env = append(cmd.Env, entry)
	}
	cmd.Env = append(cmd.Env, "AGENTSVIEW_NO_DAEMON=1", "HOME="+home, "USERPROFILE="+home, "APPDATA="+filepath.Join(home, "appdata"), "LOCALAPPDATA="+filepath.Join(home, "localappdata"), "XDG_CONFIG_HOME="+filepath.Join(home, "config"), "XDG_DATA_HOME="+filepath.Join(home, "data"), "XDG_CACHE_HOME="+filepath.Join(home, "cache"))
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
	for _, name := range tests {
		assert.Contains(t, string(out), "\n--- PASS: "+name+" (", "%s", out)
	}
}

func disableExternalNetworkForRealCLITest() {
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return
	}
	transport := base.Clone()
	transport.Proxy = nil
	dial := transport.DialContext
	if dial == nil {
		dial = (&net.Dialer{}).DialContext
	}
	transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, _, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, fmt.Errorf("external network disabled in test: %w", err)
		}
		if !isLoopbackTestHost(host) {
			return nil, fmt.Errorf("external network disabled in test: %s", host)
		}
		return dial(ctx, network, addr)
	}
	http.DefaultTransport = transport
}

func isLoopbackTestHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.IsLoopback()
}

// testRuntimeRootEnv returns the runtime root variables for a helper child
// whose environment a test builds by hand.
func testRuntimeRootEnv() []string {
	return []string{
		testRuntimeRootVar + "=" + os.Getenv(testRuntimeRootVar),
		"XDG_RUNTIME_DIR=" + os.Getenv("XDG_RUNTIME_DIR"),
	}
}

// testStartupSyncGraceVar shortens the startup sync grace period in real CLI
// child processes, for tests that wait for a deferred sync to run.
const testStartupSyncGraceVar = "AGENTSVIEW_TEST_STARTUP_SYNC_GRACE"

// testServeDrainVar shortens the wait for open requests when a real CLI child
// process stops serving, for tests that keep a request open on purpose.
const testServeDrainVar = "AGENTSVIEW_TEST_SERVE_DRAIN"

// Some helpers strip AGENTSVIEW_* from child environments.
const testRuntimeRootVar = "AVTEST_RUNTIME_ROOT"

// runWithTestRuntimeRoot points XDG_RUNTIME_DIR at one short private directory
// shared with helper child processes, which inherit the environment. Serve
// tests with long t.TempDir data dirs put the Chrome host socket there, and
// removing it at exit cleans up after children that tests kill. It also clears
// the shell's daemon setting; individual tests may set their own.
func runWithTestRuntimeRoot(m *testing.M) int {
	if os.Getenv(testRuntimeRootVar) != "" {
		return m.Run()
	}
	if err := os.Unsetenv("AGENTSVIEW_NO_DAEMON"); err != nil {
		panic(err)
	}
	root, err := os.MkdirTemp("", "av")
	if err != nil {
		panic(err)
	}
	defer func() {
		if err := os.RemoveAll(root); err != nil {
			panic(err)
		}
	}()
	for key, value := range map[string]string{testRuntimeRootVar: root, "XDG_RUNTIME_DIR": root} {
		if err := os.Setenv(key, value); err != nil {
			panic(err)
		}
	}
	return m.Run()
}

func TestPGRawRuntimeReadinessFailureCleansBeforeReturn(t *testing.T) {
	for _, watch := range []bool{false, true} {
		t.Run(fmt.Sprintf("watch=%t", watch), func(t *testing.T) {
			var cleaned, started atomic.Bool
			dir := t.TempDir()
			cfg := config.Config{DataDir: dir, DBPath: filepath.Join(dir, "sessions.db"), Host: "invalid host", Port: 12345, NoBrowser: true, PG: config.PGConfig{URL: "postgres://user@127.0.0.1:1/archive", AllowInsecure: true}}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			startup := replicaServeStartup{cfg: cfg, ctx: ctx, srv: server.New(cfg, nil, nil), rtOpts: serveRuntimeOptions{Mode: "pg-serve", RequestedPort: cfg.Port}, cleanup: func() { cleaned.Store(true) }}
			if watch {
				require.NoError(t, attachReplicaServeWatch(&startup, cancel, pgReplica{}, nil, &ReplicaPushConfig{}))
			}
			startup.startWorker = func() { started.Store(true) }
			require.Error(t, runPreparedReplicaServe("pg", startup))
			assert.True(t, cleaned.Load())
			assert.False(t, started.Load())
			if watch {
				for _, name := range []string{"db.write.lock", "pg-watch.lock"} {
					lock := flock.New(filepath.Join(cfg.DataDir, name))
					locked, err := lock.TryLock()
					require.NoError(t, err)
					require.True(t, locked)
					require.NoError(t, lock.Unlock())
				}
			}
		})
	}
}

func TestHostedProjectionConfiguredContentPolicies(t *testing.T) {
	parsed := parser.ParseResult{Session: parser.ParsedSession{ID: "policy-session", Agent: parser.AgentClaude}, Messages: []parser.ParsedMessage{
		{Ordinal: 0, Role: parser.RoleAssistant, Content: "checking", ToolCalls: []parser.ParsedToolCall{{ToolUseID: "read", ToolName: "Read", Category: "Read", InputJSON: `{"path":"file"}`}, {ToolUseID: "bash", ToolName: "Bash", Category: "Bash", InputJSON: `{"command":"true"}`}, {ToolUseID: "mcp", ToolName: "mcp__example__lookup", Category: "MCP"}}},
		{Ordinal: 1, Role: parser.RoleUser, ToolResults: []parser.ParsedToolResult{{ToolUseID: "read", ContentRaw: `"private result"`, ContentLength: 14}, {ToolUseID: "bash", ContentRaw: `[{"type":"text","text":"before"},{"type":"input_image","image_url":"data:image/png;base64,AAEC"}]`}, {ToolUseID: "mcp", ContentRaw: `"mcp result"`}}},
	}}
	imageContent, err := json.Marshal(`[{"type":"text","text":"before"},{"type":"input_image","image_url":"data:image/png;base64,AAEC"}]`)
	require.NoError(t, err)
	parsed.Messages[1].ToolResults[1].ContentRaw = string(imageContent)
	for _, mode := range []string{"full", "blocked", "mcp-lower", "mcp-upper", "images", "transcripts"} {
		t.Run(mode, func(t *testing.T) {
			app := config.Config{}
			switch mode {
			case "blocked":
				app.ResultContentBlockedCategories = []string{" rEaD ", " "}
			case "mcp-lower":
				app.ResultContentBlockedCategories = []string{" mcp "}
			case "mcp-upper":
				app.ResultContentBlockedCategories = []string{"MCP"}
			case "images":
				app.ToolResultImages = config.ToolResultImagesDrop
			case "transcripts":
				app.ArchiveContent = config.ArchiveContentTranscripts
			}
			options := hostedRawProjectionOptions(app, "tenant", rawderive.RetryPolicy{}).Content
			candidate, err := ingest.PrepareCandidate(t.Context(), parsed, options)
			require.NoError(t, err)
			prepared, err := ingest.Finalize(t.Context(), candidate, options)
			require.NoError(t, err)
			require.Len(t, prepared.Messages, 1)
			require.Len(t, prepared.Messages[0].ToolCalls, 3)
			read, bash := prepared.Messages[0].ToolCalls[0], prepared.Messages[0].ToolCalls[1]
			mcp := prepared.Messages[0].ToolCalls[2]
			if mode == "mcp-lower" || mode == "mcp-upper" || mode == "transcripts" {
				assert.Empty(t, mcp.ResultContent)
			} else {
				assert.Equal(t, "mcp result", mcp.ResultContent)
			}
			if mode == "blocked" || mode == "transcripts" {
				assert.Empty(t, read.ResultContent)
			} else {
				assert.Equal(t, "private result", read.ResultContent)
			}
			if mode == "images" || mode == "transcripts" {
				assert.NotContains(t, bash.ResultContent, "base64,AAEC")
			} else {
				assert.Contains(t, bash.ResultContent, "base64,AAEC")
			}
			if mode == "transcripts" {
				assert.Empty(t, bash.InputJSON)
			} else {
				assert.Equal(t, `{"command":"true"}`, bash.InputJSON)
			}
		})
	}
}

func TestHostedRawDerivationRejectsImageOffloadBeforeOpeningDatabase(t *testing.T) {
	t.Parallel()
	_, err := prepareHostedPGServe(
		t.Context(),
		config.Config{RequireAuth: true, ToolResultImages: config.ToolResultImagesOffload},
		config.PGConfig{RawTenant: "tenant", Schema: "hosted", RawDerivation: true, URL: "://invalid"},
		"", false,
	)
	require.ErrorContains(t, err, "tool_result_images = offload is not supported for hosted raw derivation")
}

func hostedRuntimeClaudeFixture() []byte {
	return []byte(`{"type":"user","timestamp":"2026-08-13T12:00:00Z","uuid":"u1","sessionId":"runtime-session","message":{"content":"hello runtime"},"cwd":"/work/project"}` + "\n" + `{"type":"assistant","timestamp":"2026-08-13T12:00:01Z","uuid":"a1","parentUuid":"u1","sessionId":"runtime-session","message":{"content":"hello viewer"}}` + "\n")
}

func TestHostedRuntimeClaudeFixtureHasTwoPreparedMessages(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := filepath.Join(root, "project", "runtime-session.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, hostedRuntimeClaudeFixture(), 0o400))
	factory, ok := providers.FactoryByType(parser.AgentClaude)
	require.True(t, ok)
	provider := factory.NewProvider(parser.ProviderConfig{Roots: []string{root}, Machine: "hosted"})
	outcome, err := provider.Parse(parser.WithoutFilesystemProjectDiscovery(t.Context()), parser.ParseRequest{Source: parser.SourceRef{Provider: parser.AgentClaude, DisplayPath: path, Key: path, ProjectHint: "project"}})
	require.NoError(t, err)
	require.Len(t, outcome.Results, 1)
	candidate, err := ingest.PrepareCandidate(t.Context(), outcome.Results[0].Result, ingest.ContentOptions{})
	require.NoError(t, err)
	prepared, err := ingest.Finalize(t.Context(), candidate, ingest.ContentOptions{})
	require.NoError(t, err)
	require.Len(t, prepared.Messages, 2)
	assert.Equal(t, "runtime-session", prepared.Session.ID)
	assert.Equal(t, "user", prepared.Messages[0].Role)
	assert.Equal(t, "hello runtime", prepared.Messages[0].Content)
	assert.Equal(t, "assistant", prepared.Messages[1].Role)
	assert.Equal(t, "hello viewer", prepared.Messages[1].Content)
}
