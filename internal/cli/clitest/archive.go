package clitest

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db/annotationdb"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/db/exportdb"

	"go.kenn.io/agentsview/internal/testutil"

	apiruntime "github.com/doordash-oss/oapi-codegen-dd/v3/pkg/runtime"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/pricing"
	"go.kenn.io/agentsview/internal/rawsync"
	"go.kenn.io/agentsview/internal/server"
	"go.kenn.io/agentsview/internal/service"
	"go.kenn.io/agentsview/internal/skills"
	"go.kenn.io/agentsview/internal/testjsonl"
	"go.kenn.io/kit/safefileio"
)

func ExeSuffix() string {
	if runtime.GOOS == "windows" {
		return ".exe"
	}
	return ""
}

// PutSelfOnPath makes PATH find the running binary as agentsview.
func PutSelfOnPath(t *testing.T) {
	t.Helper()
	self, err := os.Executable()
	require.NoError(t, err)
	link := filepath.Join(os.Getenv("PATH"), "agentsview"+ExeSuffix())
	if err := os.Symlink(self, link); err != nil {
		if err := os.Link(self, link); err != nil {
			t.Skipf("cannot link the test binary onto PATH: %v", err)
		}
	}
}

func DaemonEventStream(body io.Reader) *apiruntime.Stream[[]byte] {
	return apiruntime.NewEventStream[[]byte](&http.Response{Body: io.NopCloser(body)})
}

type stubRawSyncUpload struct {
	object rawsync.ObjectRef
	data   []byte
}

type stubRawSyncHub struct {
	Mu          sync.Mutex
	objects     map[string][]byte
	uploads     map[string]*stubRawSyncUpload
	Manifests   []rawsync.Manifest
	genBySource map[string]int64
	Committed   chan rawsync.Manifest
	FailUploads atomic.Bool
}

func NewStubRawSyncHub(t *testing.T, expectedDevice, expectedCred string) (*httptest.Server, *stubRawSyncHub) {
	t.Helper()
	hub := &stubRawSyncHub{
		objects:     make(map[string][]byte),
		uploads:     make(map[string]*stubRawSyncUpload),
		genBySource: make(map[string]int64),
		Committed:   make(chan rawsync.Manifest, 16),
	}
	var uploadSeq atomic.Int64
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/raw-sync/tokens":
			if r.Header.Get("X-AgentsView-Device-ID") != expectedDevice ||
				r.Header.Get("Authorization") != "Bearer "+expectedCred {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = io.WriteString(w, `{"code":"unauthorized","error":"bad credential"}`)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"token":"avdt_test","device_id":%q,"scopes":["raw_sync:upload","raw_sync:commit"],"expires_at":%q}`,
				expectedDevice, time.Now().UTC().Add(time.Hour).Format(time.RFC3339))

		case hub.FailUploads.Load():
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"code":"internal_error","error":"temporary outage"}`)

		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/raw-sync/objects/missing":
			var req struct {
				Objects []rawsync.ObjectRef `json:"objects"`
			}
			body, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(body, &req)
			hub.Mu.Lock()
			missing := make([]rawsync.ObjectRef, 0)
			for _, obj := range req.Objects {
				if _, ok := hub.objects[obj.SHA256]; !ok {
					missing = append(missing, obj)
				}
			}
			hub.Mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			testutil.RespondJSON(t, w, map[string]any{"missing": missing})

		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/raw-sync/uploads":
			var req struct {
				Object rawsync.ObjectRef `json:"object"`
			}
			body, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(body, &req)
			id := fmt.Sprintf("upl_%d", uploadSeq.Add(1))
			hub.Mu.Lock()
			hub.uploads[id] = &stubRawSyncUpload{object: req.Object}
			hub.Mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Location", "/api/v1/raw-sync/uploads/"+id)
			w.Header().Set("Upload-Offset", "0")
			_, _ = fmt.Fprintf(w, `{"upload_id":%q,"object":{"sha256":%q,"length":%d},"offset":0,"chunk_bytes":4194304,"complete":false}`,
				id, req.Object.SHA256, req.Object.Length)

		case r.Method == http.MethodPatch && len(r.URL.Path) > len("/api/v1/raw-sync/uploads/"):
			id := r.URL.Path[len("/api/v1/raw-sync/uploads/"):]
			chunk, _ := io.ReadAll(r.Body)
			hub.Mu.Lock()
			up := hub.uploads[id]
			var obj rawsync.ObjectRef
			n := 0
			if up != nil {
				obj = up.object
				up.data = append(up.data, chunk...)
				n = len(up.data)
				hub.objects[obj.SHA256] = append([]byte(nil), up.data...)
			}
			hub.Mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Upload-Offset", strconv.Itoa(n))
			w.Header().Set("Upload-Complete", "true")
			_, _ = fmt.Fprintf(w, `{"upload_id":%q,"object":{"sha256":%q,"length":%d},"offset":%d,"chunk_bytes":4194304,"complete":true}`,
				id, obj.SHA256, obj.Length, n)

		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/raw-sync/manifests":
			var manifest rawsync.Manifest
			body, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(body, &manifest)
			hub.Mu.Lock()
			// A capture sent again gets its first answer, as from a real server.
			known := slices.IndexFunc(hub.Manifests, func(m rawsync.Manifest) bool { return m.CaptureID == manifest.CaptureID })
			seq := int64(known + 1)
			if known < 0 {
				hub.Manifests = append(hub.Manifests, manifest)
				seq = int64(len(hub.Manifests))
				hub.genBySource[manifest.SourceKey]++
			}
			gen := hub.genBySource[manifest.SourceKey]
			hub.Mu.Unlock()
			manifestID := fmt.Sprintf("%064x", seq*2)
			receipt := fmt.Sprintf("%064x", seq*2+1)
			select {
			case hub.Committed <- manifest:
			default:
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"manifest_id":%q,"receipt":%q,"generation":%d,"created":%t}`, manifestID, receipt, gen, known < 0)

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(ts.Close)
	return ts, hub
}

func ClearRawSyncEnv(t *testing.T) {
	t.Helper()
	t.Setenv("AGENTSVIEW_RAW_SYNC_URL", "")
	t.Setenv("AGENTSVIEW_RAW_SYNC_DEVICE_ID", "")
	t.Setenv("AGENTSVIEW_RAW_SYNC_CREDENTIAL", "")
	t.Setenv("AGENTSVIEW_RAW_SYNC_HOSTED", "")
}

func WritePrivateRawSyncCredential(t *testing.T, dir, secret string) string {
	t.Helper()
	require.NoError(t, os.Chmod(dir, 0o700))
	credPath := filepath.Join(dir, "raw-sync.credential")
	if runtime.GOOS == "windows" {
		f, err := safefileio.CreatePrivateFile(credPath)
		require.NoError(t, err)
		_, err = f.WriteString(secret + "\n")
		require.NoError(t, err)
		require.NoError(t, f.Close())
		return credPath
	}
	require.NoError(t, os.WriteFile(credPath, []byte(secret+"\n"), 0o600))
	return credPath
}

func FakeAgent(t *testing.T, name, response string) {
	t.Helper()
	if response == "" {
		response = "Scope: User config\\nStatus: Connected\\n"
	}
	dir := os.Getenv("PATH")
	if runtime.GOOS == "windows" {
		// Write small .cmd shims instead of copying the ~200 MB test binary per
		// subtest. Each fresh .exe copy triggers disk I/O and Windows Defender
		// scanning that can exceed agentmcp's 10s probe timeout.
		if name == "codex" {
			executable, err := os.Executable()
			require.NoError(t, err)
			quoted := `"` + strings.ReplaceAll(executable, "%", "%%") + `"`
			script := "@echo off\r\nset \"AGENTSVIEW_FAKE_AGENT=codex\"\r\n" + quoted + "\r\n"
			require.NoError(t, os.WriteFile(filepath.Join(dir, name+".cmd"), []byte(script), 0o755))
			return
		}
		body := strings.ReplaceAll(response, `\n`, "\n")
		require.NoError(t, os.WriteFile(filepath.Join(dir, name+".txt"), []byte(body), 0o600))
		script := fmt.Sprintf("@type \"%%~dp0%s.txt\"\r\n@exit /b 0\r\n", name)
		require.NoError(t, os.WriteFile(filepath.Join(dir, name+".cmd"), []byte(script), 0o755))
		return
	}
	script := "#!/bin/sh\nprintf '" + response + "'\n"
	if name == "codex" {
		script = "#!/bin/sh\nwhile IFS= read -r line; do\n  case \"$line\" in\n    *'\"method\":\"initialized\"'*) continue ;;\n  esac\n  rest=${line#*\\\"id\\\":}\n  id=${rest%%,*}\n  id=${id%%\\}*}\n  case \"$line\" in\n    *'\"method\":\"thread/start\"'*) printf '{\"id\":%s,\"result\":{\"thread\":{\"id\":\"thread-1\"}}}\\n' \"$id\" ;;\n    *'\"method\":\"mcpServerStatus/list\"'*) printf '{\"id\":%s,\"result\":{\"data\":[{\"name\":\"agentsview\",\"tools\":{\"search_content\":{}}}]}}\\n' \"$id\" ;;\n    *) printf '{\"id\":%s,\"result\":{}}\\n' \"$id\" ;;\n  esac\ndone\n"
	}
	require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(script), 0o755))
}

func WriteDoctorMemoryPlugin(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	artifacts, err := skills.RenderPluginPackage("0.1.0")
	require.NoError(t, err)
	for _, artifact := range artifacts {
		path := filepath.Join(root, artifact.RelativePath)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(artifact.Content), 0o644))
	}
	write := func(relative, body string, mode os.FileMode) {
		t.Helper()
		path := filepath.Join(root, relative)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(body), mode))
	}
	write(".mcp.json", `{"mcpServers":{"agentsview":{"command":"agentsview","args":["mcp"]}}}`, 0o644)
	write(".claude-plugin/plugin.json", `{"name":"agentsview-memory","mcpServers":{"agentsview":{"command":"agentsview","args":["mcp"]}}}`, 0o644)
	write(".codex-plugin/plugin.json", `{"name":"agentsview-memory","skills":"./skills/","mcpServers":"./.mcp.json"}`, 0o644)
	write("hooks/hooks.json", `{"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"scripts/session-start.sh"}]}]}}`, 0o644)
	write("scripts/session-start.sh", "#!/bin/sh\nexec agentsview memory session-start --hook\n", 0o755)
	return root
}

func SeedExportReportingArchive(t *testing.T) {
	t.Helper()
	dataDir := DataDir(t)
	database := dbtest.OpenTestDBAt(t, filepath.Join(dataDir, "sessions.db"))
	require.NoError(t, database.Close())
}

type ExportSessionsDocument struct {
	Type          string                       `json:"type"`
	SchemaVersion int                          `json:"schema_version"`
	ArchiveID     string                       `json:"archive_id"`
	DatabaseID    string                       `json:"database_id"`
	Cursor        exportSessionsCursor         `json:"cursor"`
	Pricing       map[string]any               `json:"pricing"`
	Projects      map[string]any               `json:"projects"`
	Sessions      []exportdb.SessionSummaryRow `json:"sessions"`
	Rows          []exportdb.SessionSummaryRow `json:"rows"`
	Error         string                       `json:"error"`
	Message       string                       `json:"message"`
}

type exportSessionsCursor struct {
	Next string `json:"next"`
}

// ExactFallbackPricedModel returns an embedded fallback model pattern with
// non-wildcard name and nonzero input/output rates, so lookups resolve
// deterministically regardless of snapshot contents.
func ExactFallbackPricedModel(t *testing.T) string {
	t.Helper()
	for _, p := range pricing.FallbackPricing() {
		if strings.ContainsAny(p.ModelPattern, "*/_") {
			continue
		}
		if p.InputPerMTok.Microdollars > 0 && p.OutputPerMTok.Microdollars > 0 {
			return p.ModelPattern
		}
	}
	require.FailNow(t, "no exact fallback-priced model in embedded snapshot")
	return ""
}

func ExecuteExportSessionsCommand(
	root *cobra.Command, args ...string,
) (string, string, error) {
	stdout := new(bytes.Buffer)
	stderr := new(bytes.Buffer)
	root.SetOut(stdout)
	root.SetErr(stderr)
	root.SetArgs(args)
	_, err := root.ExecuteC()
	return stdout.String(), stderr.String(), err
}

// StartExportWait runs "export sessions --wait" below root in the background. Read
// the output only after the channel returned the result.
func StartExportWait(
	ctx context.Context, root *cobra.Command, progress io.Writer,
) (*bytes.Buffer, <-chan error) {
	out := new(bytes.Buffer)
	root.SetArgs([]string{"export", "sessions", "--limit", "500", "--wait"})
	root.SetOut(out)
	root.SetErr(progress)
	done := make(chan error, 1)
	go func() { done <- root.ExecuteContext(ctx) }()
	return out, done
}

func SeedExportSessionsArchive(t *testing.T) *archivedb.DB {
	t.Helper()
	dataDir := DataDir(t)
	return SeedExportSessionsArchiveAt(t, filepath.Join(dataDir, "sessions.db"))
}

func SeedExportSessionsArchiveAt(t *testing.T, path string) *archivedb.DB {
	t.Helper()
	database := dbtest.OpenTestDBAt(t, path)
	require.NoError(t, database.SetDatabaseIDForTest(
		t.Context(), "export-sessions-test-db"))
	InsertExportSessionsTestSession(t, database, db.Session{
		ID:               "alpha-new",
		Project:          "alpha",
		Machine:          "local",
		Agent:            "codex",
		StartedAt:        dbtest.Ptr("2026-06-01T10:00:00Z"),
		EndedAt:          dbtest.Ptr("2026-06-01T10:10:00Z"),
		MessageCount:     2,
		UserMessageCount: 2,
	})
	InsertExportSessionsTestSession(t, database, db.Session{
		ID:               "alpha-old",
		Project:          "alpha",
		Machine:          "local",
		Agent:            "codex",
		StartedAt:        dbtest.Ptr("2026-06-01T09:00:00Z"),
		EndedAt:          dbtest.Ptr("2026-06-01T09:10:00Z"),
		MessageCount:     2,
		UserMessageCount: 2,
	})
	return database
}

func InsertExportSessionsTestSession(
	t *testing.T, database *archivedb.DB, session db.Session,
) {
	t.Helper()
	require.NoError(t, database.UpsertSession(t.Context(), session),
		"upsert session %s", session.ID)
	require.NoError(t, database.UpsertProjectIdentityObservation(
		t.Context(), export.ProjectIdentityObservation{
			SessionID: session.ID, Project: session.Project,
			Machine: session.Machine, RootPath: session.Cwd,
			GitBranch: session.GitBranch, ObservedAt: time.Now().UTC(),
		}), "upsert session project identity %s", session.ID)
}

func NonEmptyLines(s string) []string {
	raw := strings.Split(s, "\n")
	lines := make([]string, 0, len(raw))
	for _, line := range raw {
		if strings.TrimSpace(line) != "" {
			lines = append(lines, line)
		}
	}
	return lines
}

func SeedHostedArchive(t *testing.T, dbPath string) {
	t.Helper()
	ctx := t.Context()
	w, err := archivedb.Wrap(db.Open(ctx, dbPath))
	require.NoError(t, err)
	now := time.Date(2026, 5, 10, 12, 0, 0, 0, time.UTC).Format(time.RFC3339)
	require.NoError(t, w.UpsertSession(ctx, db.Session{
		ID:                   "claude:hosted-seed-1",
		Agent:                "claude",
		Project:              "demo",
		FirstMessage:         new("hello hosted archive"),
		StartedAt:            new(now),
		EndedAt:              new(now),
		MessageCount:         3,
		UserMessageCount:     2,
		TotalOutputTokens:    100,
		HasTotalOutputTokens: true,
	}))
	require.NoError(t, w.InsertMessages(ctx, []db.Message{
		{
			SessionID: "claude:hosted-seed-1",
			Ordinal:   0,
			Role:      "user",
			Content:   "hello hosted archive",
			Timestamp: now,
		},
		{
			SessionID:    "claude:hosted-seed-1",
			Ordinal:      1,
			Role:         "assistant",
			Content:      "hosted archive message",
			Model:        "claude-sonnet-4-5-20250929",
			TokenUsage:   jsontext.Value(`{"input_tokens":50,"output_tokens":100}`),
			OutputTokens: 100,
			Timestamp:    now,
		},
		{
			SessionID: "claude:hosted-seed-1",
			Ordinal:   2,
			Role:      "user",
			Content:   "follow up",
			Timestamp: now,
		},
	}))
	require.NoError(t, w.Close())
}

func Insight(id int64) annotationdb.Insight {
	project := "agentsview"
	model := "test-model"
	prompt := "focus"
	return annotationdb.Insight{
		ID:        id,
		Type:      "daily_activity",
		DateFrom:  "2026-09-15",
		DateTo:    "2026-09-15",
		Project:   &project,
		Agent:     "claude",
		Model:     &model,
		Prompt:    &prompt,
		Content:   "# Saved insight\n\nActivity summary.",
		CreatedAt: "2026-09-16T12:00:00Z",
	}
}

type ScopedEmitter struct {
	Scopes chan string
}

func (e *ScopedEmitter) Emit(scope string) {
	select {
	case e.Scopes <- scope:
	default:
	}
}

func SplitTestServerURL(t *testing.T, raw string) (string, int) {
	t.Helper()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, raw, nil)
	require.NoError(t, err)
	host, portText, err := net.SplitHostPort(req.URL.Host)
	require.NoError(t, err)
	var port int
	_, err = fmt.Sscanf(portText, "%d", &port)
	require.NoError(t, err)
	return host, port
}

const (
	ClaudeLauncherID = "11111111-1111-4111-8111-111111111111"
	CodexLauncherID  = "22222222-2222-4222-8222-222222222222"
	ChildSessionID   = "33333333-3333-4333-8333-333333333333"
)

// FakeProcess is one row of a stand-in process table. The walk starts at
// this test's parent PID, which plays the hook's shell.
type FakeProcess struct {
	Name string
	// args is the command line after the program name. Unset, an agent runs
	// one-shot (-p or exec); set it to an empty slice for an interactive run.
	Args []string
	Env  []string
}

func SessionStartPayload(source string) string {
	return fmt.Sprintf(`{"session_id":%q,"hook_event_name":"SessionStart","source":%q,"cwd":"/tmp","transcript_path":"/tmp/t.jsonl","model":"m","permission_mode":"default"}`, ChildSessionID, source)
}

// ServeDrainVar shortens the wait for open requests when a real CLI child
// process stops serving, for tests that keep a request open on purpose.
const ServeDrainVar = "AGENTSVIEW_TEST_SERVE_DRAIN"

// Some helpers strip AGENTSVIEW_* from child environments.
const RuntimeRootVar = "AVTEST_RUNTIME_ROOT"

// SeedPlanUsageCLIArchive writes one plan-only codex-cloud session, one
// codex-cloud session with captured tokens and one missed turn, and one
// Claude session with tokens, all on 2026-09-10.
func SeedPlanUsageCLIArchive(t *testing.T) {
	t.Helper()
	dataDir := DataDir(t)
	t.Setenv("TZ", "UTC")
	database := dbtest.OpenTestDBAt(t, SessionsDBPath(dataDir))
	started := "2026-09-10T10:00:00Z"
	session := func(id, agent string) db.Session {
		return db.Session{
			ID: id, Project: "alpha", Machine: "local", Agent: agent,
			StartedAt: &started, EndedAt: &started, CreatedAt: started,
			MessageCount: 3, UserMessageCount: 2, DataVersion: 1,
		}
	}
	messages := func(id, model, tokenUsage string) []db.Message {
		return []db.Message{
			{SessionID: id, Ordinal: 0, Role: "user", Content: "a", Timestamp: started},
			{SessionID: id, Ordinal: 1, Role: "user", Content: "b", Timestamp: started},
			{
				SessionID: id, Ordinal: 2, Role: "assistant", Content: "c", Timestamp: started,
				Model: model, TokenUsage: []byte(tokenUsage),
			},
		}
	}
	_, err := database.WriteSessionBatch([]db.SessionBatchWrite{
		{
			Session:         session("codex-cloud:plan-a", "codex-cloud"),
			Messages:        messages("codex-cloud:plan-a", "gpt-5-codex", ""),
			PlanUsage:       &db.SessionPlanUsage{HasPlanUsage: true, WeeklyPercent: new(1.5)},
			ReplaceMessages: true, DataVersion: 1,
		},
		{
			Session:  session("codex-cloud:partly", "codex-cloud"),
			Messages: messages("codex-cloud:partly", "gpt-5-codex", ""),
			UsageEvents: []db.UsageEvent{{
				SessionID: "codex-cloud:partly", Source: "codex-cloud-request",
				Model: "gpt-5-codex", InputTokens: 100, OutputTokens: 10,
				OccurredAt: started, DedupKey: "turn-1",
			}},
			PlanUsage:       &db.SessionPlanUsage{HasCoverage: true, UncapturedTurns: 1},
			ReplaceMessages: true, DataVersion: 1,
		},
		{
			Session:         session("claude-a", "claude"),
			Messages:        messages("claude-a", "claude-sonnet-4", `{"input_tokens":40,"output_tokens":7}`),
			ReplaceMessages: true, DataVersion: 1,
		},
	})
	require.NoError(t, err)
	require.NoError(t, database.Close())
}

// StartPlanUsageTestDaemon serves database over HTTP the way a daemon does
// and returns its URL. The server only accepts requests whose Host names
// its own port, so the listener is bound before the server is built.
func StartPlanUsageTestDaemon(t *testing.T, dataDir string, database *archivedb.DB) string {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	srv := httptest.NewUnstartedServer(server.New(config.Config{
		Host: "127.0.0.1", Port: ln.Addr().(*net.TCPAddr).Port,
		DataDir: dataDir, WriteTimeout: 30 * time.Second,
	}, database, nil).Handler())
	require.NoError(t, srv.Listener.Close())
	srv.Listener = ln
	srv.Start()
	t.Cleanup(srv.Close)
	return srv.URL
}

type FailingRawSyncWriter struct{ Err error }

func (w *FailingRawSyncWriter) Write([]byte) (int, error) {
	return 0, w.Err
}

// RenderNow is the reference clock the table tests render against.
var RenderNow = time.Date(2026, 6, 19, 23, 18, 0, 0, time.UTC)

// WriteTestConfig writes body to config.toml under dataDir. Used to set up
// auth-token and intentionally-invalid configuration cases.
func WriteTestConfig(t *testing.T, dataDir, body string) {
	t.Helper()
	require.NoError(t, os.WriteFile(
		filepath.Join(dataDir, "config.toml"), []byte(body), 0o600,
	))
}

// PGReadStoreStub records how the patched openPGReadStore was exercised.
type PGReadStoreStub struct {
	Opened        bool
	OpenCount     int
	CleanupCalled bool
	PG            config.PGConfig
}

// RemoteUsageSpec configures NewRemoteUsageServer. Zero values fall back to
// the common defaults (codex agent, remote-project, 42 output tokens).
type RemoteUsageSpec struct {
	CanonicalID   string          // id whose detail and usage routes return 200
	APIVersion    int             // defaults to the current server API version
	Agent         string          // defaults to "codex"
	project       string          // defaults to "remote-project"
	OutputTokens  int             // defaults to 42
	Bearer        string          // if set, asserts Authorization: Bearer <bearer>
	ServerRunning bool            // include server_running:true in the usage body
	UsageBlock    <-chan struct{} // optional block before serving /usage
}

// remoteUsageRequests records what the fake usage server observed.
type remoteUsageRequests struct {
	UsagePath   string
	UsageQuery  string
	SyncInput   service.SyncInput
	RequestPath []string
}

// NewRemoteUsageServer stands in for a remote agentsview server answering
// the session-detail and session-usage routes that `session usage --server`
// calls. Any unregistered path 404s, which lets bare/raw session ids fall
// through to the canonical lookup the CLI retries.
func NewRemoteUsageServer(
	t *testing.T, spec RemoteUsageSpec,
) (*httptest.Server, *remoteUsageRequests) {
	t.Helper()
	handler, reqs := NewRemoteUsageHandler(t, spec)
	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)
	return ts, reqs
}

// NewRemoteUsageHandler shares the usage fixture between socket and in-memory tests.
func NewRemoteUsageHandler(t *testing.T, spec RemoteUsageSpec) (http.Handler, *remoteUsageRequests) {
	t.Helper()
	if spec.Agent == "" {
		spec.Agent = "codex"
	}
	if spec.project == "" {
		spec.project = "remote-project"
	}
	if spec.OutputTokens == 0 {
		spec.OutputTokens = 42
	}
	if spec.APIVersion == 0 {
		spec.APIVersion = server.APIVersion
	}
	reqs := &remoteUsageRequests{}
	detailPath := "/api/v1/sessions/" + spec.CanonicalID
	usagePath := detailPath + "/usage"
	detailJSON := fmt.Sprintf(`{"id":%q,"agent":%q,"project":%q}`,
		spec.CanonicalID, spec.Agent, spec.project)
	usageJSON := remoteUsageJSON(spec)
	handler := http.HandlerFunc(func(
		w http.ResponseWriter, r *http.Request,
	) {
		if spec.Bearer != "" {
			assert.Equal(t, "Bearer "+spec.Bearer,
				r.Header.Get("Authorization"))
		} else {
			assert.Empty(t, r.Header.Get("Authorization"))
		}
		reqs.RequestPath = append(reqs.RequestPath, r.URL.Path)
		switch r.URL.Path {
		case "/api/v1/sync":
			assert.Equal(t, http.MethodPost, r.Method)
			assert.Equal(t, "true", r.URL.Query().Get("startup_only"))
			WriteJSONResponse(w, `{}`)
		case "/api/v1/version":
			WriteJSONResponse(w, fmt.Sprintf(
				`{"api_version":%d}`, spec.APIVersion))
		case "/api/v1/session-ids/resolve":
			raw := r.URL.Query().Get("partial")
			assert.Equal(t, "true", r.URL.Query().Get("raw_suffix"))
			ids := []string{}
			if spec.CanonicalID == raw || strings.HasSuffix(spec.CanonicalID, ":"+raw) || strings.HasSuffix(spec.CanonicalID, "~"+raw) {
				ids = append(ids, spec.CanonicalID)
			}
			data, err := json.Marshal(map[string]any{"ids": ids, "raw_suffix": true, "trashed": false})
			if !assert.NoError(t, err) {
				return
			}
			WriteJSONResponse(w, string(data))
		case detailPath:
			WriteJSONResponse(w, detailJSON)
		case "/api/v1/sessions/sync":
			if !assert.Equal(t, http.MethodPost, r.Method) {
				return
			}
			if !assert.Equal(t, "http://"+r.Host, r.Header.Get("Origin")) {
				return
			}
			if !assert.NoError(t, json.UnmarshalRead(r.Body, &reqs.SyncInput)) {
				return
			}
			WriteJSONResponse(w, detailJSON)
		case usagePath:
			reqs.UsagePath = r.URL.Path
			reqs.UsageQuery = r.URL.RawQuery
			if spec.UsageBlock != nil {
				<-spec.UsageBlock
			}
			WriteJSONResponse(w, usageJSON)
		default:
			http.NotFound(w, r)
		}
	})
	return handler, reqs
}

// remoteUsageJSON builds the session-usage response body for a
// RemoteUsageSpec.
func remoteUsageJSON(spec RemoteUsageSpec) string {
	server := ""
	if spec.ServerRunning {
		server = `,"server_running":true`
	}
	return fmt.Sprintf(`{
		"session_id": %q,
		"agent": %q,
		"project": %q,
		"total_output_tokens": %d,
		"peak_context_tokens": 2048,
		"has_token_data": true,
		"cost": {"microdollars": 500000},
		"has_cost": true,
		"models": ["gpt-5.1"],
		"unpriced_models": []%s
	}`, spec.CanonicalID, spec.Agent, spec.project, spec.OutputTokens, server)
}

type SessionSeed struct {
	ID      string
	Project string
	Mut     func(*db.Session)
}

func SeedSessionArchiveRows(t *testing.T, dataDir string, seeds ...SessionSeed) {
	t.Helper()

	dbPath := SessionsDBPath(dataDir)
	coretest.EnsureAt(t, dbPath)
	d, err := archivedb.Wrap(db.Open(t.Context(), dbPath))
	require.NoError(t, err)
	closed := false
	t.Cleanup(func() {
		if !closed {
			_ = d.Close()
		}
	})
	for _, seed := range seeds {
		// UserMessageCount >= 2 so seeded sessions pass the default
		// ExcludeOneShot filter in `session list` (one-shot means
		// user_message_count <= 1). See internal/db/analyticsdb/analytics.go.
		s := db.Session{
			ID:               seed.ID,
			Project:          seed.Project,
			Machine:          "m",
			Agent:            "claude",
			MessageCount:     4,
			UserMessageCount: 2,
		}
		if seed.Mut != nil {
			seed.Mut(&s)
		}
		require.NoError(t, d.UpsertSession(t.Context(), s))
	}
	err = d.Close()
	closed = true
	require.NoError(t, err)
}

func RecordFixtureInstallation(t *testing.T, database *archivedb.DB) {
	t.Helper()
	cfg, err := config.LoadMinimal()
	require.NoError(t, err)
	// Named fixture machines are archive inputs; this installation owns none
	// of those rows, so preserve their labels while recording that decision.
	require.NoError(t, database.AdoptMachineIdentity(t.Context(), cfg.InstallationID, nil))
}

// Version 189 reparses Claude sessions.
const ScopedUpgradeFixtureVersion = 188

func PromoteScopedUpgrade(t *testing.T, path string) {
	t.Helper()
	raw, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	_, err = raw.ExecContext(t.Context(), fmt.Sprintf("PRAGMA user_version = %d", ScopedUpgradeFixtureVersion))
	require.NoError(t, err)
	require.NoError(t, raw.Close())
	database, err := archivedb.Wrap(db.OpenIsolated(t.Context(), path))
	require.NoError(t, err)
	pending, err := database.ScopedUpgradePending(t.Context())
	require.NoError(t, err)
	require.True(t, pending)
	require.NoError(t, database.Close())
}

// SeedSubagentOnlyUsage seeds a parent session with no usage of its own and
// one subagent transcript that holds all the token data, which is the shape
// that used to make `session usage <parent>` exit 3 with an empty report.
func SeedSubagentOnlyUsage(
	t *testing.T, d *archivedb.DB, parentID, childID string, outputTokens int,
) {
	t.Helper()
	RecordFixtureInstallation(t, d)
	require.NoError(t, d.UpsertSession(t.Context(), db.Session{
		ID:               parentID,
		Project:          "local-project",
		Machine:          "usage-host",
		Agent:            "claude",
		MessageCount:     2,
		UserMessageCount: 2,
	}))
	require.NoError(t, d.UpsertSession(t.Context(), db.Session{
		ID:                   childID,
		Project:              "local-project",
		Machine:              "usage-host",
		Agent:                "claude",
		MessageCount:         2,
		ParentSessionID:      &parentID,
		RelationshipType:     "subagent",
		TotalOutputTokens:    outputTokens,
		HasTotalOutputTokens: true,
	}))
}

// ConfigWithClaudeFixture builds a config pointing at a temp data dir and a
// Claude projects dir seeded with three parseable sessions.
func ConfigWithClaudeFixture(t *testing.T) config.Config {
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

// NewTestDB opens a fresh SQLite DB for a single test.
func NewTestDB(t *testing.T) *archivedb.DB {
	t.Helper()
	return dbtest.OpenTestDB(t)
}
