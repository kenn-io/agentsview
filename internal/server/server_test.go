package server_test

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"image/color"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	stdlibsync "sync"
	"testing"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/stacktest"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/clickhouse"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/analyticsdb"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/db/listingdb"
	"go.kenn.io/agentsview/internal/db/searchdb"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/filewatch"
	"go.kenn.io/agentsview/internal/friction/review"
	"go.kenn.io/agentsview/internal/ingest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/postgres"
	"go.kenn.io/agentsview/internal/secrets"
	"go.kenn.io/agentsview/internal/server"
	"go.kenn.io/agentsview/internal/service"
	"go.kenn.io/agentsview/internal/sessionwatch"
	"go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/testjsonl"
)

// Timestamp constants for test data.
const (
	tsZero    = "2024-01-01T00:00:00Z"
	tsZeroS5  = "2024-01-01T00:00:05Z"
	tsEarly   = "2024-01-01T10:00:00Z"
	tsEarlyS5 = "2024-01-01T10:00:05Z"
	tsSeed    = "2025-01-15T10:00:00Z"
	tsSeedEnd = "2025-01-15T11:00:00Z"
)

// --- Test helpers ---

// testEnv sets up a server with a temporary database.
type testEnv struct {
	srv         *server.Server
	handler     http.Handler
	db          *archivedb.DB
	engine      *sync.Engine
	broadcaster *server.Broadcaster
	claudeDir   string
	dataDir     string
}

// setupOption customizes the config used by setup.
type setupOption func(*config.Config)

func withWriteTimeout(d time.Duration) setupOption {
	return func(c *config.Config) { c.WriteTimeout = d }
}

func withT3StateDB(path string) setupOption {
	return func(c *config.Config) { c.T3StateDB = path }
}

type readOnlyTestStore struct {
	archivedb.Store
}

func (readOnlyTestStore) ReadOnly() bool { return true }

func withPublicOrigins(origins ...string) setupOption {
	return func(c *config.Config) {
		c.PublicOrigins = append([]string(nil), origins...)
	}
}

func withPublicURL(url string) setupOption {
	return func(c *config.Config) { c.PublicURL = url }
}

func setup(
	t *testing.T,
	opts ...setupOption,
) *testEnv {
	t.Helper()

	return setupWithServerOpts(t, nil, opts...)
}

func setupWithServerOpts(
	t *testing.T,
	srvOpts []server.Option,
	opts ...setupOption,
) *testEnv {
	t.Helper()

	return setupWithServerOptsAndDBTemplate(t, srvOpts, nil, opts...)
}

func setupWithDBTemplate(
	t *testing.T,
	dbFiles map[string][]byte,
	opts ...setupOption,
) *testEnv {
	t.Helper()

	return setupWithServerOptsAndDBTemplate(t, nil, dbFiles, opts...)
}

func setupWithServerOptsAndDBTemplate(
	t *testing.T,
	srvOpts []server.Option,
	dbFiles map[string][]byte,
	opts ...setupOption,
) *testEnv {
	t.Helper()
	dir := tempDirWithRetryCleanup(t)
	cfg := config.Config{
		Host:         "127.0.0.1",
		Port:         0,
		DataDir:      dir,
		DBPath:       filepath.Join(dir, "test.db"),
		WriteTimeout: 30 * time.Second,
	}
	for _, opt := range opts {
		opt(&cfg)
	}
	if dbFiles != nil {
		writeDBTemplateFiles(t, cfg.DBPath, dbFiles)
	}

	database := dbtest.OpenTestDBAt(t, cfg.DBPath)

	claudeDir := filepath.Join(cfg.DataDir, "claude")
	codexDir := filepath.Join(cfg.DataDir, "codex")
	if err := os.MkdirAll(claudeDir, 0o755); err != nil {
		require.FailNowf(t, "test failed", "creating claude dir: %v", err)
	}
	if err := os.MkdirAll(codexDir, 0o755); err != nil {
		require.FailNowf(t, "test failed", "creating codex dir: %v", err)
	}
	// Disable coalescing in tests so emits fan out deterministically.
	broadcaster := server.NewBroadcaster(0)
	engineCfg := sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {claudeDir},
			parser.AgentCodex:  {codexDir},
		},
		Machine: "test",
		Emitter: broadcaster,
	}
	engine := sync.NewEngine(t.Context(), database, engineCfg)

	// Prepend so caller-provided srvOpts can still override.
	srvOpts = append([]server.Option{server.WithBroadcaster(broadcaster)}, srvOpts...)
	srvOpts = append(srvOpts, server.WithReplicas(postgres.Backend{}, clickhouse.Backend{}))
	srv := server.New(cfg, database, engine, srvOpts...)

	return &testEnv{
		srv:         srv,
		handler:     wrapTestHandler(cfg, srv.Handler()),
		db:          database,
		engine:      engine,
		broadcaster: broadcaster,
		claudeDir:   claudeDir,
		dataDir:     dir,
	}
}

func writeDBTemplateFiles(
	t *testing.T,
	dbPath string,
	files map[string][]byte,
) {
	t.Helper()

	require.Contains(t, files, "", "db template is missing main file")
	require.NoError(t, os.MkdirAll(filepath.Dir(dbPath), 0o755))
	for _, suffix := range []string{"", "-wal", "-shm"} {
		data, ok := files[suffix]
		if !ok {
			continue
		}
		require.NoError(t, os.WriteFile(dbPath+suffix, data, 0o600))
	}
}

// wrapTestHandler wraps the server handler so test requests default
// to the configured Host and a loopback RemoteAddr, matching the test
// config (e.g. 127.0.0.1:0), and so mutating requests get an Origin
// matching that config. Individual tests can override by setting these
// on the request before calling te.srv.Handler() directly.
func wrapTestHandler(cfg config.Config, base http.Handler) http.Handler {
	defaultHost := net.JoinHostPort(
		cfg.Host, strconv.Itoa(cfg.Port),
	)
	defaultOrigin := "http://" + defaultHost
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host == "example.com" || r.Host == "" {
			r.Host = defaultHost
		}
		// httptest.NewRequest sets RemoteAddr to 192.0.2.1:1234
		// (a non-routable test IP). Override to loopback so that
		// auth middleware treats test requests as local.
		if r.RemoteAddr == "192.0.2.1:1234" {
			r.RemoteAddr = "127.0.0.1:1234"
		}
		// Auto-set Origin for mutating requests so tests
		// don't need to set it manually on every inline
		// httptest.NewRequest.
		if r.Header.Get("Origin") == "" {
			switch r.Method {
			case http.MethodPost, http.MethodPut,
				http.MethodPatch, http.MethodDelete:
				r.Header.Set("Origin", defaultOrigin)
			}
		}
		base.ServeHTTP(w, r)
	})
}

// setupPGMode builds a testEnv with engine == nil and no
// broadcaster, mirroring the "pg serve" runtime mode where the
// server reads from PostgreSQL and does not run a local sync
// engine or live-refresh broadcaster.
func setupPGMode(t *testing.T) *testEnv {
	t.Helper()
	dir := tempDirWithRetryCleanup(t)
	dbPath := filepath.Join(dir, "test.db")

	database := dbtest.OpenTestDBAt(t, dbPath)

	cfg := config.Config{
		Host:         "127.0.0.1",
		Port:         0,
		DataDir:      dir,
		DBPath:       dbPath,
		WriteTimeout: 30 * time.Second,
	}
	srv := server.New(cfg, readOnlyTestStore{Store: database}, nil)

	return &testEnv{
		srv:         srv,
		handler:     wrapTestHandler(cfg, srv.Handler()),
		db:          database,
		engine:      nil,
		broadcaster: nil,
		dataDir:     dir,
	}
}

func setupNoSyncMode(t *testing.T) *testEnv {
	t.Helper()
	dir := tempDirWithRetryCleanup(t)
	dbPath := filepath.Join(dir, "test.db")

	database := dbtest.OpenTestDBAt(t, dbPath)

	cfg := config.Config{
		Host:         "127.0.0.1",
		Port:         0,
		DataDir:      dir,
		DBPath:       dbPath,
		WriteTimeout: 30 * time.Second,
	}
	broadcaster := server.NewBroadcaster(0)
	srv := server.New(
		cfg, database, nil,
		server.WithBroadcaster(broadcaster),
		server.WithReplicas(postgres.Backend{}, clickhouse.Backend{}),
	)

	return &testEnv{
		srv:         srv,
		handler:     wrapTestHandler(cfg, srv.Handler()),
		db:          database,
		engine:      nil,
		broadcaster: broadcaster,
		dataDir:     dir,
	}
}

const hostMiddlewareProbePath = "/api/openapi"

func setupHostOnly(t *testing.T, opts ...setupOption) *testEnv {
	t.Helper()
	cfg := config.Config{
		Host:         "127.0.0.1",
		Port:         0,
		WriteTimeout: 30 * time.Second,
	}
	for _, opt := range opts {
		opt(&cfg)
	}
	srv := server.New(cfg, readOnlyTestStore{}, nil)

	return &testEnv{
		srv:     srv,
		handler: wrapTestHandler(cfg, srv.Handler()),
	}
}

func tempDirWithRetryCleanup(t *testing.T) string {
	t.Helper()
	return coretest.MkdirTempWithCleanup(t)
}

func (te *testEnv) writeProjectFile(
	t *testing.T, project, filename, content string,
) string {
	t.Helper()
	path := filepath.Join(te.claudeDir, project, filename)
	dbtest.WriteTestFile(t, path, []byte(content))
	return path
}

// writeSessionFile builds JSONL from a SessionBuilder and writes it
// as a project file, returning the file path.
func (te *testEnv) writeSessionFile(
	t *testing.T,
	project, filename string,
	b *testjsonl.SessionBuilder,
) string {
	t.Helper()
	return te.writeProjectFile(t, project, filename, b.String())
}

func waitForPort(port int, timeout time.Duration) error {
	return waitForAddress(net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), timeout)
}

func waitForAddress(addr string, timeout time.Duration) error {
	dialer := &net.Dialer{Timeout: time.Second}
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	var lastDialErr error
	for {
		select {
		case <-ticker.C:
			conn, err := dialer.DialContext(context.Background(), "tcp", addr)
			if err == nil {
				_ = conn.Close()
				return nil
			}
			lastDialErr = err
		case <-timer.C:
			return fmt.Errorf("server not ready: last dial error: %w", lastDialErr)
		}
	}
}

// firstNonLoopbackIP returns a host IP assigned to a non-loopback
// interface. The test is skipped when none is available.
func firstNonLoopbackIP(t *testing.T) string {
	t.Helper()
	ifaces, err := net.Interfaces()
	if err != nil {
		t.Skipf("listing interfaces: %v", err)
	}
	var firstV6 string
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 ||
			iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			var ip net.IP
			switch v := addr.(type) {
			case *net.IPNet:
				ip = v.IP
			case *net.IPAddr:
				ip = v.IP
			default:
				continue
			}
			if ip == nil || ip.IsLoopback() {
				continue
			}
			if ip4 := ip.To4(); ip4 != nil {
				return ip4.String()
			}
			if firstV6 == "" {
				firstV6 = ip.String()
			}
		}
	}
	if firstV6 != "" {
		return firstV6
	}
	t.Skip("no non-loopback interface IP available")
	return ""
}

func hostLiteral(host string) string {
	if strings.Contains(host, ":") {
		return "[" + host + "]"
	}
	return host
}

// listenAndServe starts the server on a real port and returns the
// base URL. The server is shut down when the test finishes.
func (te *testEnv) listenAndServe(t *testing.T) string {
	t.Helper()

	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := ln.Addr().(*net.TCPAddr).Port
	te.srv.SetPort(port)

	var serveErr error
	done := make(chan struct{})
	go func() {
		serveErr = te.srv.Serve(ln)
		close(done)
	}()

	// Wait for the port to accept connections.
	if err := waitForPort(port, 2*time.Second); err != nil {
		select {
		case <-done:
			require.FailNowf(t, "test failed", "server failed to start: %v", serveErr)
		default:
		}
		stacktest.Dump(t)
		require.FailNowf(t, "test failed", "server not ready after 2s: %v", err)
	}

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(
			context.WithoutCancel(t.Context()), 5*time.Second,
		)
		defer cancel()
		if err := te.srv.Shutdown(ctx); err != nil &&
			!errors.Is(err, http.ErrServerClosed) {
			if errors.Is(err, context.DeadlineExceeded) {
				stacktest.Dump(t)
			}
			assert.Failf(t, "test failed", "server shutdown error: %v", err)
		}
		select {
		case <-done:
			if serveErr != nil &&
				!errors.Is(serveErr, http.ErrServerClosed) {
				assert.Failf(t, "test failed",
					"server exited with error: %v",
					serveErr,
				)
			}
		case <-time.After(5 * time.Second):
			stacktest.Dump(t)
			assert.Fail(t, "timed out waiting for server goroutine")
		}
	})

	return fmt.Sprintf("http://127.0.0.1:%d", port)
}

func TestListenAndServeUsesAvailablePortOutsideFixedRange(t *testing.T) {
	t.Parallel()
	listeners := make([]net.Listener, 0, 100)
	for port := 40000; port < 40100; port++ {
		addr := fmt.Sprintf("127.0.0.1:%d", port)
		ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", addr)
		if err == nil {
			listeners = append(listeners, ln)
			continue
		}

		conn, dialErr := (&net.Dialer{Timeout: time.Second}).DialContext(
			t.Context(), "tcp", addr,
		)
		if dialErr != nil {
			for _, ln := range listeners {
				require.NoError(t, ln.Close())
			}
			t.Skipf("port %d is neither bindable nor reachable: %v", port, err)
		}
		require.NoError(t, conn.Close())
	}
	t.Cleanup(func() {
		for _, ln := range listeners {
			require.NoError(t, ln.Close())
		}
	})

	te := setup(t)
	baseURL := te.listenAndServe(t)
	parsedBaseURL, err := url.Parse(baseURL)
	require.NoError(t, err)
	_, portText, err := net.SplitHostPort(parsedBaseURL.Host)
	require.NoError(t, err)
	port, err := strconv.Atoi(portText)
	require.NoError(t, err)
	require.False(t, port >= 40000 && port < 40100)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, baseURL+"/api/v1/version", nil)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
}

func TestListenAndServeAcceptsIPv6Loopback(t *testing.T) {
	t.Parallel()
	probe, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp6", "[::1]:0")
	if err != nil {
		t.Skipf("IPv6 loopback is unavailable: %v", err)
	}
	port := probe.Addr().(*net.TCPAddr).Port
	require.NoError(t, probe.Close())

	te := setup(t, func(cfg *config.Config) {
		cfg.Host = "::1"
		cfg.Port = port
	})
	serveErrCh := make(chan error, 1)
	go func() {
		serveErrCh <- te.srv.ListenAndServe()
	}()

	addr := net.JoinHostPort("::1", strconv.Itoa(port))
	if err := waitForAddress(addr, 2*time.Second); err != nil {
		select {
		case serveErr := <-serveErrCh:
			require.NoError(t, serveErr)
		default:
		}
		require.NoError(t, err)
	}

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(
			context.WithoutCancel(t.Context()), 5*time.Second,
		)
		defer cancel()
		require.NoError(t, te.srv.Shutdown(ctx))
		select {
		case serveErr := <-serveErrCh:
			require.ErrorIs(t, serveErr, http.ErrServerClosed)
		case <-time.After(5 * time.Second):
			require.Fail(t, "timed out waiting for IPv6 server shutdown")
		}
	})

	baseURL := "http://[::1]:" + strconv.Itoa(port)
	req, err := http.NewRequestWithContext(
		t.Context(), http.MethodGet, baseURL+"/api/v1/version", nil,
	)
	require.NoError(t, err)
	transport := &http.Transport{Proxy: nil}
	t.Cleanup(transport.CloseIdleConnections)
	resp, err := (&http.Client{Transport: transport}).Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
}

func (te *testEnv) seedSession(
	t *testing.T, id, project string, msgCount int,
	opts ...func(*db.Session),
) {
	t.Helper()
	dbtest.SeedSession(t, te.db, id, project, func(s *db.Session) {
		s.Machine = "test"
		s.MessageCount = msgCount
		s.UserMessageCount = max(msgCount, 2)
		s.StartedAt = new(tsSeed)
		s.EndedAt = new(tsSeedEnd)
		s.FirstMessage = new("Hello world")
		for _, opt := range opts {
			opt(s)
		}
	})
}

func (te *testEnv) seedMessages(
	t *testing.T, sessionID string, count int, mods ...func(i int, m *db.Message),
) {
	t.Helper()
	msgs := buildTestMessages(sessionID, count, mods...)
	if err := te.db.ReplaceSessionMessages(t.Context(),
		sessionID, msgs,
	); err != nil {
		require.FailNowf(t, "test failed", "seeding messages: %v", err)
	}
}

func buildTestMessages(
	sessionID string, count int, mods ...func(i int, m *db.Message),
) []db.Message {
	msgs := make([]db.Message, count)
	for i := range count {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		msgs[i] = db.Message{
			SessionID:     sessionID,
			Ordinal:       i,
			Role:          role,
			Content:       "Message " + string(rune('A'+i%26)),
			Timestamp:     tsSeed,
			ContentLength: 10,
		}
		for _, mod := range mods {
			mod(i, &msgs[i])
		}
	}
	return msgs
}

// requireFTS skips the test when the database lacks FTS5 support.
func (te *testEnv) requireFTS(t *testing.T) {
	t.Helper()
	if !te.db.HasFTS(t.Context()) {
		t.Skip("skipping search test: no FTS support")
	}
}

func (te *testEnv) getWithContext(
	t *testing.T, ctx context.Context, path string,
) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil).WithContext(ctx)
	w := httptest.NewRecorder()
	te.handler.ServeHTTP(w, req)
	return w
}

func (te *testEnv) get(
	t *testing.T, path string,
) *httptest.ResponseRecorder {
	t.Helper()
	return te.getWithContext(t, t.Context(), path)
}

func TestOpenAPIEndpointDocumentsExistingAPIRoutes(t *testing.T) {
	t.Parallel()
	te := setup(t)

	w := te.get(t, "/api/openapi.json")

	require.Equal(t, http.StatusOK, w.Code, "body: %s", w.Body.String())
	contentType := w.Header().Get("Content-Type")
	assert.True(t, strings.Contains(contentType, "application/json") ||
		strings.Contains(contentType, "application/openapi+json"),
		"Content-Type = %q", contentType)

	var spec struct {
		OpenAPI string `json:"openapi"`
		Info    struct {
			Title   string `json:"title"`
			Version string `json:"version"`
		} `json:"info"`
		Paths map[string]map[string]any `json:"paths"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &spec))
	require.Equal(t, "3.1.0", spec.OpenAPI)
	assert.Equal(t, "AgentsView API", spec.Info.Title)
	assert.NotEmpty(t, spec.Info.Version)

	require.Contains(t, spec.Paths, "/api/v1/sessions")
	assert.Contains(t, spec.Paths["/api/v1/sessions"], "get")
	require.Contains(t, spec.Paths, "/api/v1/sessions/{id}")
	assert.Contains(t, spec.Paths["/api/v1/sessions/{id}"], "get")
	assert.Contains(t, spec.Paths["/api/v1/sessions/{id}"], "delete")
	require.Contains(t, spec.Paths, "/api/v1/sessions/{id}/messages")
	assert.Contains(t, spec.Paths["/api/v1/sessions/{id}/messages"], "get")
	require.Contains(t, spec.Paths, "/api/v1/settings")
	assert.Contains(t, spec.Paths["/api/v1/settings"], "put")
	require.Contains(t, spec.Paths, "/api/v1/session-stats")
	assert.Contains(t, spec.Paths["/api/v1/session-stats"], "get")
}

func TestTypedRoutesRejectDuplicateJSONMembers(t *testing.T) {
	t.Parallel()
	te := setup(t)

	w := te.post(t, "/api/v1/config/terminal", `{"mode":"auto","mode":"clipboard"}`)

	assertStatus(t, w, http.StatusBadRequest)
}

func TestOpenAPIEndpointDocumentsTokenUsageAsArbitraryJSON(t *testing.T) {
	t.Parallel()
	te := setup(t)

	w := te.get(t, "/api/openapi.json")
	require.Equal(t, http.StatusOK, w.Code, "body: %s", w.Body.String())

	var spec struct {
		Components struct {
			Schemas map[string]struct {
				Properties map[string]jsontext.Value `json:"properties"`
			} `json:"schemas"`
		} `json:"components"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &spec))

	messageSchema, ok := spec.Components.Schemas["DbMessage"]
	require.True(t, ok, "spec missing DbMessage schema")
	tokenUsage, ok := messageSchema.Properties["token_usage"]
	require.True(t, ok, "DbMessage schema missing token_usage")
	assert.JSONEq(t, `{}`, string(tokenUsage))
}

func TestOpenAPIEndpointKeepsUsageSummaryContract(t *testing.T) {
	t.Parallel()
	te := setup(t)

	w := te.get(t, "/api/openapi.json")

	require.Equal(t, http.StatusOK, w.Code, "body: %s", w.Body.String())
	type openAPISchema struct {
		Ref        string                   `json:"$ref"`
		Items      *openAPISchema           `json:"items"`
		Properties map[string]openAPISchema `json:"properties"`
	}
	type openAPIResponse struct {
		Content map[string]struct {
			Schema openAPISchema `json:"schema"`
		} `json:"content"`
	}
	type openAPIOperation struct {
		Responses map[string]openAPIResponse `json:"responses"`
	}
	var spec struct {
		Paths      map[string]map[string]openAPIOperation `json:"paths"`
		Components struct {
			Schemas map[string]openAPISchema `json:"schemas"`
		} `json:"components"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &spec))

	op := spec.Paths["/api/v1/usage/summary"]["get"]
	response := op.Responses["200"]
	jsonContent, ok := response.Content["application/json"]
	require.True(t, ok, "usage summary 200 response missing application/json")
	assert.Equal(t, "#/components/schemas/UsageSummaryResponse",
		jsonContent.Schema.Ref)

	schema, ok := spec.Components.Schemas["UsageSummaryResponse"]
	require.True(t, ok, "UsageSummaryResponse schema missing")
	assert.Contains(t, schema.Properties, "comparison")
	require.Contains(t, schema.Properties, "projectTotals")
	require.NotNil(t, schema.Properties["projectTotals"].Items)
	assert.Equal(t, "#/components/schemas/ProjectTotal",
		schema.Properties["projectTotals"].Items.Ref)
	require.Contains(t, schema.Properties, "modelTotals")
	require.NotNil(t, schema.Properties["modelTotals"].Items)
	assert.Equal(t, "#/components/schemas/ModelTotal",
		schema.Properties["modelTotals"].Items.Ref)
	require.Contains(t, schema.Properties, "agentTotals")
	require.NotNil(t, schema.Properties["agentTotals"].Items)
	assert.Equal(t, "#/components/schemas/AgentTotal",
		schema.Properties["agentTotals"].Items.Ref)
	require.Contains(t, schema.Properties, "cacheStats")
	assert.Equal(t, "#/components/schemas/CacheStats",
		schema.Properties["cacheStats"].Ref)
}

func TestOpenAPIEndpointDocumentsEnumsAndRequestBodies(t *testing.T) {
	t.Parallel()
	te := setup(t)

	w := te.get(t, "/api/openapi.json")

	require.Equal(t, http.StatusOK, w.Code, "body: %s", w.Body.String())
	type openAPISchema struct {
		Ref        string                   `json:"$ref"`
		Enum       []any                    `json:"enum"`
		Properties map[string]openAPISchema `json:"properties"`
	}
	type openAPIParameter struct {
		Name   string        `json:"name"`
		In     string        `json:"in"`
		Schema openAPISchema `json:"schema"`
	}
	type openAPIRequestBody struct {
		Content map[string]struct {
			Schema openAPISchema `json:"schema"`
		} `json:"content"`
	}
	type openAPIOperation struct {
		Parameters  []openAPIParameter  `json:"parameters"`
		RequestBody *openAPIRequestBody `json:"requestBody"`
	}
	var spec struct {
		Paths      map[string]map[string]openAPIOperation `json:"paths"`
		Components struct {
			Schemas map[string]openAPISchema `json:"schemas"`
		} `json:"components"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &spec))
	resolveSchema := func(schema openAPISchema) openAPISchema {
		if schema.Ref == "" {
			return schema
		}
		const prefix = "#/components/schemas/"
		require.True(t, strings.HasPrefix(schema.Ref, prefix),
			"unsupported schema ref %q", schema.Ref)
		name := strings.TrimPrefix(schema.Ref, prefix)
		resolved, ok := spec.Components.Schemas[name]
		require.True(t, ok, "schema ref %q missing target", schema.Ref)
		return resolved
	}

	for _, tt := range []struct {
		path   string
		method string
		name   string
		want   []any
	}{
		{
			path:   "/api/v1/sessions/{id}/messages",
			method: "get",
			name:   "direction",
			want:   []any{"asc", "desc"},
		},
		{
			path:   "/api/v1/search",
			method: "get",
			name:   "sort",
			want:   []any{"relevance", "recency"},
		},
		{
			path:   "/api/v1/search/content",
			method: "get",
			name:   "mode",
			want:   []any{"substring", "regex", "literal", "fts", "terms", "semantic", "hybrid"},
		},
		{
			path:   "/api/v1/search/content",
			method: "get",
			name:   "scope",
			want:   []any{"top", "all", "subordinate"},
		},
		{
			path:   "/api/v1/sessions/{id}/md",
			method: "get",
			name:   "depth",
			want:   []any{"1", "all"},
		},
		{
			path:   "/api/v1/analytics/activity",
			method: "get",
			name:   "granularity",
			want:   []any{"day", "week", "month"},
		},
		{
			path:   "/api/v1/analytics/heatmap",
			method: "get",
			name:   "metric",
			want:   []any{"messages", "sessions", "output_tokens"},
		},
	} {
		pathItem, ok := spec.Paths[tt.path]
		require.True(t, ok, "spec missing path %s", tt.path)
		op, ok := pathItem[tt.method]
		require.True(t, ok, "spec missing operation %s %s", tt.method, tt.path)

		var got []any
		for _, param := range op.Parameters {
			if param.Name == tt.name && param.In == "query" {
				got = param.Schema.Enum
				break
			}
		}
		require.NotNil(t, got,
			"%s %s missing query parameter %q", tt.method, tt.path, tt.name)
		assert.Equal(t, tt.want, got)
	}

	for _, tt := range []struct {
		path     string
		method   string
		property string
	}{
		{
			path:     "/api/v1/sessions/{id}/rename",
			method:   "patch",
			property: "display_name",
		},
		{
			path:     "/api/v1/settings/worktree-mappings",
			method:   "post",
			property: "path_prefix",
		},
		{
			path:     "/api/v1/config/github",
			method:   "post",
			property: "token",
		},
	} {
		pathItem, ok := spec.Paths[tt.path]
		require.True(t, ok, "spec missing path %s", tt.path)
		op, ok := pathItem[tt.method]
		require.True(t, ok, "spec missing operation %s %s", tt.method, tt.path)
		require.NotNil(t, op.RequestBody,
			"%s %s missing requestBody", tt.method, tt.path)
		jsonContent, ok := op.RequestBody.Content["application/json"]
		require.True(t, ok,
			"%s %s missing application/json body", tt.method, tt.path)
		schema := resolveSchema(jsonContent.Schema)
		require.Contains(t, schema.Properties, tt.property)
	}

	pathItem, ok := spec.Paths["/api/v1/config/terminal"]
	require.True(t, ok, "spec missing path /api/v1/config/terminal")
	op, ok := pathItem["post"]
	require.True(t, ok, "spec missing operation post /api/v1/config/terminal")
	require.NotNil(t, op.RequestBody,
		"post /api/v1/config/terminal missing requestBody")
	jsonContent, ok := op.RequestBody.Content["application/json"]
	require.True(t, ok,
		"post /api/v1/config/terminal missing application/json body")
	schema := resolveSchema(jsonContent.Schema)
	mode, ok := schema.Properties["mode"]
	require.True(t, ok, "post /api/v1/config/terminal missing mode property")
	mode = resolveSchema(mode)
	assert.Equal(t, []any{"auto", "custom", "clipboard"}, mode.Enum)
}

func TestSearchContentSemanticGETRequiresIntentHeader(t *testing.T) {
	t.Parallel()
	te := setup(t)
	te.db.SetVectorSearcher(fakeTransientVectorSearcher{})

	w := te.wrappedRequest(http.MethodGet, "/api/v1/search/content?pattern=fox&mode=semantic",
		withOrigin("http://evil-site.com"))
	assertStatus(t, w, http.StatusForbidden)
	assert.Contains(t, w.Body.String(), "X-AgentsView-Search-Intent")
}

func TestSearchContentSemanticGETWithIntentHeaderReachesSearcher(t *testing.T) {
	t.Parallel()
	te := setup(t)
	te.db.SetVectorSearcher(fakeTransientVectorSearcher{})

	w := te.get(t, "/api/v1/search/content?pattern=fox&mode=semantic")
	assertStatus(t, w, http.StatusForbidden)

	w = te.wrappedRequest(http.MethodGet, "/api/v1/search/content?pattern=fox&mode=semantic",
		withHeader("X-AgentsView-Search-Intent", "semantic"))
	assertStatus(t, w, http.StatusServiceUnavailable)
}

// TestSearchContentSemanticModeUnavailable pins the end-to-end capability
// gate: a test server has no VectorSearcher wired in (db.HasSemantic is
// false), so a semantic or hybrid content search must respond 501 rather
// than 500 or a silently-empty page.
func TestSearchContentSemanticModeUnavailable(t *testing.T) {
	t.Parallel()
	te := setup(t)

	for _, mode := range []string{"semantic", "hybrid"} {
		w := te.wrappedRequest(http.MethodGet, "/api/v1/search/content?pattern=fox&mode="+mode,
			withHeader("X-AgentsView-Search-Intent", "semantic"))
		assertStatus(t, w, http.StatusNotImplemented)
	}
}

// fakeTransientVectorSearcher implements db.VectorSearcher, always failing
// with an error wrapping db.ErrSemanticTransient — standing in for what
// cmd/agentsview's searcherAdapter returns when the embeddings endpoint
// itself is unreachable at query time (translateSearchError wraps a
// vector.QueryEncodeError this way).
type fakeTransientVectorSearcher struct{ cause error }

func (f fakeTransientVectorSearcher) PrepareSemanticSearch(
	context.Context, string,
) (db.VectorSearchPage, int, error) {
	if f.cause == nil {
		f.cause = errors.New("dial tcp: connection refused")
	}
	return nil, 0, fmt.Errorf("%w: %w", db.ErrSemanticTransient, f.cause)
}

func (fakeTransientVectorSearcher) ResolveMessageUnits(
	_ context.Context, refs []db.MessageRef,
) ([]db.UnitRef, error) {
	return make([]db.UnitRef, len(refs)), nil
}

// TestSearchContentSemanticQueryEncodeFailureReturns503 covers the
// query-time embeddings-endpoint-down case: it must map to 503 (the
// feature is configured and the request can be retried), not 501 (which
// would read as "semantic search is disabled") or a bare 500.
func TestSearchContentSemanticQueryEncodeFailureReturns503(t *testing.T) {
	t.Parallel()
	te := setup(t)
	te.db.SetVectorSearcher(fakeTransientVectorSearcher{})

	w := te.wrappedRequest(http.MethodGet, "/api/v1/search/content?pattern=fox&mode=semantic",
		withHeader("X-AgentsView-Search-Intent", "semantic"))
	assertStatus(t, w, http.StatusServiceUnavailable)
}

func TestSearchContentStrictHybridEmbeddingTimeoutReturns503(t *testing.T) {
	t.Parallel()
	te := setup(t)
	te.db.SetVectorSearcher(fakeTransientVectorSearcher{cause: context.DeadlineExceeded})

	w := te.wrappedRequest(http.MethodGet, "/api/v1/search/content?pattern=fox&mode=hybrid",
		withHeader("X-AgentsView-Search-Intent", "semantic"))
	assertStatus(t, w, http.StatusServiceUnavailable)
	assert.Contains(t, w.Body.String(), db.SemanticTransientReason)
}

// TestOpenAPIEndpointDocumentsBatchDeleteSessionIDsAsNonNullableArray guards
// the schema huma emits for the batch-delete request body: session_ids must
// serialize as a plain, non-nullable string array (schema type "array"), not
// the OpenAPI 3.1 nullable union ["array", "null"] huma's DefaultArrayNullable
// otherwise applies to every slice field. Losing that keeps the generated
// TypeScript client's session_ids typed as Array<string> rather than
// loosening to any[] | null.
func TestOpenAPIEndpointDocumentsBatchDeleteSessionIDsAsNonNullableArray(t *testing.T) {
	t.Parallel()
	te := setup(t)

	w := te.get(t, "/api/openapi.json")
	require.Equal(t, http.StatusOK, w.Code, "body: %s", w.Body.String())

	var spec struct {
		Components struct {
			Schemas map[string]struct {
				Required   []string `json:"required"`
				Properties map[string]struct {
					Type jsontext.Value `json:"type"`
				} `json:"properties"`
			} `json:"schemas"`
		} `json:"components"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &spec))

	schema, ok := spec.Components.Schemas["BatchDeleteInputBody"]
	require.True(t, ok, "spec missing BatchDeleteInputBody schema")
	assert.Contains(t, schema.Required, "session_ids")

	prop, ok := schema.Properties["session_ids"]
	require.True(t, ok, "session_ids property missing from BatchDeleteInputBody schema")
	assert.JSONEq(t, `"array"`, string(prop.Type),
		`session_ids must be a non-nullable array, not the nullable ["array","null"] union`)
}

func TestOpenAPIEndpointDocumentsOptionalProjectIdentity(t *testing.T) {
	t.Parallel()
	te := setup(t)

	w := te.get(t, "/api/openapi.json")
	require.Equal(t, http.StatusOK, w.Code, "body: %s", w.Body.String())

	var spec struct {
		Components struct {
			Schemas map[string]struct {
				Required   []string `json:"required"`
				Properties map[string]struct {
					Ref string `json:"$ref"`
				} `json:"properties"`
			} `json:"schemas"`
		} `json:"components"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &spec))

	schema, ok := spec.Components.Schemas["ExportProjectMapEntry"]
	require.True(t, ok, "spec missing ExportProjectMapEntry schema")
	assert.NotContains(t, schema.Required, "identity")
	identity, ok := schema.Properties["identity"]
	require.True(t, ok, "identity property missing from ExportProjectMapEntry")
	assert.Equal(t, "#/components/schemas/ExportProjectIdentity", identity.Ref)
}

func TestOpenAPIEndpointDocumentsQualitySignalResponses(t *testing.T) {
	t.Parallel()
	te := setup(t)

	w := te.get(t, "/api/openapi.json")

	require.Equal(t, http.StatusOK, w.Code, "body: %s", w.Body.String())
	type openAPISchema struct {
		Ref        string                   `json:"$ref"`
		Type       any                      `json:"type"`
		Items      *openAPISchema           `json:"items"`
		Properties map[string]openAPISchema `json:"properties"`
	}
	var spec struct {
		Components struct {
			Schemas map[string]openAPISchema `json:"schemas"`
		} `json:"components"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &spec))

	for _, schemaName := range []string{"DbSession", "ServiceSessionDetail"} {
		schema, ok := spec.Components.Schemas[schemaName]
		require.True(t, ok, "schema %s missing", schemaName)
		require.Contains(t, schema.Properties, "quality_signals",
			"schema %s should expose runtime quality_signals", schemaName)
		assert.Equal(t, "#/components/schemas/DbQualitySignals",
			schema.Properties["quality_signals"].Ref,
			"schema %s quality_signals ref", schemaName)
	}

	response, ok := spec.Components.Schemas["DbSignalSessionsResponse"]
	require.True(t, ok, "schema DbSignalSessionsResponse missing")
	sessions, ok := response.Properties["sessions"]
	require.True(t, ok, "DbSignalSessionsResponse.sessions missing")
	assert.Equal(t, "array", sessions.Type,
		"sessions should be a non-null array so the generated client keeps item type")
	require.NotNil(t, sessions.Items, "sessions.items missing")
	assert.Equal(t, "#/components/schemas/DbSignalSessionExample",
		sessions.Items.Ref,
		"sessions item schema")
}

// TestOpenAPIEndpointDocumentsDecodeConfidence guards that the derived
// decode_confidence marker is a reflected field on the session-detail response
// schema, so Huma/OpenAPI and the generated TypeScript client document and type
// it. It is a detail-only derive-on-read field with no persisted column, so it
// must appear on ServiceSessionDetail but not on the plain DbSession schema.
func TestOpenAPIEndpointDocumentsDecodeConfidence(t *testing.T) {
	t.Parallel()
	te := setup(t)

	w := te.get(t, "/api/openapi.json")

	require.Equal(t, http.StatusOK, w.Code, "body: %s", w.Body.String())
	type openAPISchema struct {
		Type       any                      `json:"type"`
		Properties map[string]openAPISchema `json:"properties"`
	}
	var spec struct {
		Components struct {
			Schemas map[string]openAPISchema `json:"schemas"`
		} `json:"components"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &spec))

	detail, ok := spec.Components.Schemas["ServiceSessionDetail"]
	require.True(t, ok, "schema ServiceSessionDetail missing")
	prop, ok := detail.Properties["decode_confidence"]
	require.True(t, ok,
		"ServiceSessionDetail should document the derived decode_confidence field")
	assert.Equal(t, "string", prop.Type,
		"decode_confidence should be typed as a string")

	dbSession, ok := spec.Components.Schemas["DbSession"]
	require.True(t, ok, "schema DbSession missing")
	_, present := dbSession.Properties["decode_confidence"]
	assert.False(t, present,
		"decode_confidence is detail-only and must not leak into DbSession")
}

func TestOpenAPIEndpointDocumentsImportResponseContentTypes(t *testing.T) {
	t.Parallel()
	te := setup(t)

	w := te.get(t, "/api/openapi.json")

	require.Equal(t, http.StatusOK, w.Code, "body: %s", w.Body.String())
	type openAPIResponse struct {
		Content map[string]struct{} `json:"content"`
	}
	type openAPIOperation struct {
		Responses map[string]openAPIResponse `json:"responses"`
	}
	var spec struct {
		Paths map[string]map[string]openAPIOperation `json:"paths"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &spec))

	for _, path := range []string{
		"/api/v1/import/claude-ai",
		"/api/v1/import/chatgpt",
	} {
		pathItem, ok := spec.Paths[path]
		require.True(t, ok, "spec missing path %s", path)
		op, ok := pathItem["post"]
		require.True(t, ok, "spec missing operation post %s", path)
		response, ok := op.Responses["200"]
		require.True(t, ok, "post %s missing 200 response", path)
		require.Contains(t, response.Content, "text/event-stream")
		require.Contains(t, response.Content, "application/json")
	}
}

func (te *testEnv) post(
	t *testing.T, path string, body string,
) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, path,
		strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "http://127.0.0.1:0")
	w := httptest.NewRecorder()
	te.handler.ServeHTTP(w, req)
	return w
}

func (te *testEnv) del(
	t *testing.T, path string,
) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodDelete, path, nil)
	req.Header.Set("Origin", "http://127.0.0.1:0")
	w := httptest.NewRecorder()
	te.handler.ServeHTTP(w, req)
	return w
}

// requestOpt customizes a request built by rawRequest/wrappedRequest.
type requestOpt func(*http.Request)

func withOrigin(origin string) requestOpt {
	return func(r *http.Request) { r.Header.Set("Origin", origin) }
}

func withHost(host string) requestOpt {
	return func(r *http.Request) { r.Host = host }
}

func withRemoteAddr(addr string) requestOpt {
	return func(r *http.Request) { r.RemoteAddr = addr }
}

func withHeader(name, value string) requestOpt {
	return func(r *http.Request) { r.Header.Set(name, value) }
}

func withBearer(token string) requestOpt {
	return func(r *http.Request) {
		r.Header.Set("Authorization", "Bearer "+token)
	}
}

// rawRequest serves a request through srv.Handler() directly, bypassing
// the test wrapper that defaults Host/Origin/RemoteAddr. Use it for
// host-check, CORS, and auth tests that must control those values.
func (te *testEnv) rawRequest(
	method, path string, opts ...requestOpt,
) *httptest.ResponseRecorder {
	req := httptest.NewRequestWithContext(context.Background(), method, path, nil)
	for _, opt := range opts {
		opt(req)
	}
	w := httptest.NewRecorder()
	te.srv.Handler().ServeHTTP(w, req)
	return w
}

// wrappedRequest serves a request through the wrapped test handler,
// which defaults Host/Origin/RemoteAddr to the test config.
func (te *testEnv) wrappedRequest(
	method, path string, opts ...requestOpt,
) *httptest.ResponseRecorder {
	req := httptest.NewRequestWithContext(context.Background(), method, path, nil)
	for _, opt := range opts {
		opt(req)
	}
	w := httptest.NewRecorder()
	te.handler.ServeHTTP(w, req)
	return w
}

// uploadFile creates a multipart upload request.
func (te *testEnv) upload(
	t *testing.T, filename, content, query string,
) *httptest.ResponseRecorder {
	t.Helper()

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, err := mw.CreateFormFile("file", filename)
	if err != nil {
		require.FailNowf(t, "test failed", "creating form file: %v", err)
	}
	if _, err := fw.Write([]byte(content)); err != nil {
		require.FailNowf(t, "test failed", "writing form file: %v", err)
	}
	if err := mw.Close(); err != nil {
		require.FailNowf(t, "test failed", "closing multipart writer: %v", err)
	}

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost,
		"/api/v1/sessions/upload?"+query, &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Origin", "http://127.0.0.1:0")
	w := httptest.NewRecorder()
	te.handler.ServeHTTP(w, req)
	return w
}

func claudeTranscriptWithMessageCount(count int) string {
	b := testjsonl.NewSessionBuilder()
	base := time.Date(2024, 1, 1, 10, 0, 0, 0, time.UTC)
	for i := range count {
		timestamp := base.Add(time.Duration(i) * time.Second).Format(time.RFC3339)
		if i%2 == 0 {
			b.AddClaudeUser(timestamp, fmt.Sprintf("question %d", i/2))
		} else {
			b.AddClaudeAssistant(timestamp, fmt.Sprintf("answer %d", i/2))
		}
	}
	return b.String()
}

// decode unmarshals the response body into a typed struct.
func decode[T any](
	t *testing.T, w *httptest.ResponseRecorder,
) T {
	t.Helper()
	var result T
	if err := json.Unmarshal(
		w.Body.Bytes(), &result,
	); err != nil {
		require.FailNowf(t, "test failed", "decoding JSON: %v\nbody: %s",
			err, w.Body.String())
	}
	return result
}

func sidebarIndexRowsByID(
	sessions []listingdb.SidebarSessionIndexRow,
) map[string]listingdb.SidebarSessionIndexRow {
	rows := make(map[string]listingdb.SidebarSessionIndexRow, len(sessions))
	for _, s := range sessions {
		rows[s.ID] = s
	}
	return rows
}

func sidebarIndexRowIDs(
	sessions []listingdb.SidebarSessionIndexRow,
) []string {
	ids := make([]string, 0, len(sessions))
	for _, s := range sessions {
		ids = append(ids, s.ID)
	}
	return ids
}

func assertStatus(
	t *testing.T, w *httptest.ResponseRecorder, code int,
) {
	t.Helper()
	if w.Code != code {
		require.FailNowf(t, "test failed", "expected status %d, got %d: %s",
			code, w.Code, w.Body.String())
	}
}

func assertBodyContains(
	t *testing.T, w *httptest.ResponseRecorder, substr string,
) {
	t.Helper()
	if !strings.Contains(w.Body.String(), substr) {
		assert.Failf(t, "test failed", "body %q does not contain %q",
			w.Body.String(), substr)
	}
}

// assertErrorResponse checks that the response body is a JSON
// object with an "error" field matching wantMsg.
func assertErrorResponse(
	t *testing.T, w *httptest.ResponseRecorder,
	wantMsg string,
) {
	t.Helper()
	resp := decode[map[string]string](t, w)
	if got := resp["error"]; got != wantMsg {
		assert.Failf(t, "test failed", "error = %q, want %q", got, wantMsg)
	}
}

// assertTimeoutRace validates a timeout response where either
// the middleware (503 "request timed out") or the handler
// (504 "gateway timeout") may win the race. Checks status,
// Content-Type, and error body.
func assertTimeoutRace(
	t *testing.T, w *httptest.ResponseRecorder,
) {
	t.Helper()
	code := w.Code
	ct := w.Header().Get("Content-Type")
	if ct != "application/json" {
		assert.Failf(t, "test failed",
			"Content-Type = %q, want application/json", ct,
		)
	}
	switch code {
	case http.StatusServiceUnavailable:
		assertBodyContains(t, w, "request timed out")
	case http.StatusGatewayTimeout:
		assertBodyContains(t, w, "gateway timeout")
	default:
		require.FailNowf(t, "test failed",
			"expected 503 or 504, got %d: %s",
			code, w.Body.String(),
		)
	}
}

// expiredContext returns a context with a deadline in the past.
func expiredContext(
	t *testing.T,
) (context.Context, context.CancelFunc) {
	t.Helper()
	return context.WithDeadline(
		t.Context(), time.Now().Add(-1*time.Hour),
	)
}

type SSEEvent struct {
	Event string
	Data  string
}

func parseSSE(body string) []SSEEvent {
	var events []SSEEvent
	scanner := bufio.NewScanner(strings.NewReader(body))
	// Change stream pages exceed the default 64 KiB line limit.
	scanner.Buffer(nil, 16<<20)
	var currentEvent SSEEvent
	hasData := false
	for scanner.Scan() {
		line := scanner.Text()
		if ev, ok := strings.CutPrefix(line, "event: "); ok {
			currentEvent.Event = ev
		} else if data, ok := strings.CutPrefix(line, "data: "); ok {
			if hasData {
				currentEvent.Data += "\n" + data
			} else {
				currentEvent.Data = data
				hasData = true
			}
		} else if line == "" {
			if currentEvent.Event != "" || hasData {
				events = append(events, currentEvent)
				currentEvent = SSEEvent{}
				hasData = false
			}
		} else if hasData {
			currentEvent.Data += "\n" + line
		}
	}
	if currentEvent.Event != "" || hasData {
		events = append(events, currentEvent)
	}
	return events
}

func TestHumaScanSecretsEmitsSummaryEvent(t *testing.T) {
	t.Parallel()
	te := setup(t)

	w := te.post(t, "/api/v1/secrets/scan", "")

	assert.Equal(t, http.StatusOK, w.Code, "body: %s", w.Body.String())
	events := parseSSE(w.Body.String())
	assert.NotEmpty(t, events)
	assert.Equal(t, "summary", events[len(events)-1].Event)
}

func (te *testEnv) waitForSSEEvent(t *testing.T, w *flushRecorder, expectedEvent string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()

	for {
		if hasSSEEvent(w, expectedEvent) {
			return
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			break
		}
		select {
		case <-ticker.C:
		case <-time.After(remaining):
		}
	}
	stacktest.Dump(t)
	require.FailNowf(t, "test failed", "timed out waiting for event: %s, got: %s", expectedEvent, w.BodyString())
}

func hasSSEEvent(w *flushRecorder, expectedEvent string) bool {
	events := parseSSE(w.BodyString())
	for _, e := range events {
		if e.Event == expectedEvent {
			return true
		}
	}
	return false
}

func (te *testEnv) emitUntilSSEEvent(
	t *testing.T,
	w *flushRecorder,
	scope string,
	expectedEvent string,
	timeout time.Duration,
) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		te.broadcaster.Emit(scope)
		if hasSSEEvent(w, expectedEvent) {
			return
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			break
		}
		select {
		case <-ticker.C:
		case <-time.After(remaining):
		}
	}
	stacktest.Dump(t)
	require.FailNowf(t, "test failed", "timed out waiting for event: %s, got: %s", expectedEvent, w.BodyString())
}

// --- Typed response structs for JSON decoding ---

type sessionListResponse struct {
	Sessions []db.Session `json:"sessions"`
	Total    int          `json:"total"`
}

type messageListResponse struct {
	Messages []db.Message `json:"messages"`
	Count    int          `json:"count"`
}

type searchResponse struct {
	Query   string                  `json:"query"`
	Results []searchdb.SearchResult `json:"results"`
	Count   int                     `json:"count"`
}

type projectListResponse struct {
	Projects []listingdb.ProjectInfo `json:"projects"`
}

type branchPickerItem struct {
	Branch  string  `json:"branch"`
	Project *string `json:"project"`
	Token   *string `json:"token"`
}

type branchPickerResponse struct {
	Branches []branchPickerItem `json:"branches"`
	HasMore  bool               `json:"has_more"`
}

type branchListResponse struct {
	Branches []db.BranchInfo `json:"branches"`
}

type syncStatusResponse struct {
	StartupPending bool           `json:"startup_pending"`
	LastSync       string         `json:"last_sync"`
	Progress       *sync.Progress `json:"progress"`
}

type githubConfigResponse struct {
	Configured bool `json:"configured"`
}

type settingsConfigResponse struct {
	GithubConfigured bool `json:"github_configured"`
}

type uploadResponse struct {
	SessionID string `json:"session_id"`
	Project   string `json:"project"`
	Machine   string `json:"machine"`
	Messages  int    `json:"messages"`
}

type machineListResponse struct {
	Machines []string `json:"machines"`
}

type syncResultResponse struct {
	RebuildRefused string   `json:"rebuild_refused,omitempty"`
	TotalSessions  int      `json:"total_sessions"`
	Synced         int      `json:"synced"`
	Skipped        int      `json:"skipped"`
	Failed         int      `json:"failed"`
	Aborted        bool     `json:"aborted,omitempty"`
	Warnings       []string `json:"warnings,omitempty"`
}

// --- Tests ---

func TestListSessions_Empty(t *testing.T) {
	t.Parallel()
	te := setup(t)
	w := te.get(t, "/api/v1/sessions")
	assertStatus(t, w, http.StatusOK)

	// Verify raw JSON has "sessions":[] not "sessions":null.
	var raw struct {
		Sessions jsontext.Value `json:"sessions"`
	}
	if err := json.Unmarshal(
		w.Body.Bytes(), &raw,
	); err != nil {
		require.FailNowf(t, "test failed", "unmarshaling raw response: %v", err)
	}
	if got := strings.TrimSpace(string(raw.Sessions)); got != "[]" {
		require.FailNowf(t, "test failed",
			"expected sessions to be [], got: %s", got,
		)
	}

	resp := decode[sessionListResponse](t, w)
	if len(resp.Sessions) != 0 {
		require.FailNowf(t, "test failed", "expected 0 sessions, got %d",
			len(resp.Sessions))
	}
}

func TestListSessions_WithData(t *testing.T) {
	t.Parallel()
	te := setup(t)
	te.seedSession(t, "s1", "my-app", 5)
	te.seedSession(t, "s2", "my-app", 3)
	te.seedSession(t, "s3", "other-app", 1)

	w := te.get(t, "/api/v1/sessions")
	assertStatus(t, w, http.StatusOK)

	resp := decode[sessionListResponse](t, w)
	if len(resp.Sessions) != 3 {
		require.FailNowf(t, "test failed", "expected 3 sessions, got %d",
			len(resp.Sessions))
	}
}

func TestListSessions_IncludesSourcePathOnlyWhenRequested(t *testing.T) {
	t.Parallel()
	te := setup(t)
	sourcePath := filepath.Join(t.TempDir(), "session.jsonl")
	te.seedSession(t, "s1", "my-app", 5, func(s *db.Session) {
		s.FilePath = &sourcePath
	})

	decodeSession := func(t *testing.T, path string) map[string]jsontext.Value {
		t.Helper()
		w := te.get(t, path)
		assertStatus(t, w, http.StatusOK)
		var raw struct {
			Sessions []map[string]jsontext.Value `json:"sessions"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &raw))
		require.Len(t, raw.Sessions, 1)
		return raw.Sessions[0]
	}

	withoutSource := decodeSession(t, "/api/v1/sessions")
	assert.NotContains(t, withoutSource, "file_path")

	withSource := decodeSession(t, "/api/v1/sessions?include_source=true")
	require.Contains(t, withSource, "file_path")
	var gotPath string
	require.NoError(t, json.Unmarshal(withSource["file_path"], &gotPath))
	assert.Equal(t, sourcePath, gotPath)
}

func TestListSessions_ProjectFilter(t *testing.T) {
	t.Parallel()
	te := setup(t)
	te.seedSession(t, "s1", "my-app", 5)
	te.seedSession(t, "s2", "other-app", 3)

	w := te.get(t, "/api/v1/sessions?project=my-app")
	assertStatus(t, w, http.StatusOK)

	resp := decode[sessionListResponse](t, w)
	if len(resp.Sessions) != 1 {
		require.FailNowf(t, "test failed", "expected 1 session, got %d",
			len(resp.Sessions))
	}
}

func TestListSessions_ExcludeProjectFilter(t *testing.T) {
	t.Parallel()
	te := setup(t)
	te.seedSession(t, "s1", "my-app", 5)
	te.seedSession(t, "s2", "unknown", 3)
	te.seedSession(t, "s3", "unknown", 7)

	w := te.get(t,
		"/api/v1/sessions?exclude_project=unknown",
	)
	assertStatus(t, w, http.StatusOK)

	resp := decode[sessionListResponse](t, w)
	if len(resp.Sessions) != 1 {
		require.FailNowf(t, "test failed", "expected 1 session, got %d",
			len(resp.Sessions))
	}
	if resp.Sessions[0].ID != "s1" {
		assert.Failf(t, "test failed", "expected session s1, got %s",
			resp.Sessions[0].ID)
	}
}

func TestListSessions_ExcludeOneShotDefault(t *testing.T) {
	t.Parallel()
	te := setup(t)
	te.seedSession(t, "s1", "my-app", 5, func(s *db.Session) {
		s.UserMessageCount = 1
	})
	te.seedSession(t, "s2", "my-app", 10, func(s *db.Session) {
		s.UserMessageCount = 5
	})
	te.seedSession(t, "s3", "my-app", 3, func(s *db.Session) {
		s.UserMessageCount = 0
	})

	// Default: exclude one-shot sessions.
	w := te.get(t, "/api/v1/sessions")
	assertStatus(t, w, http.StatusOK)
	resp := decode[sessionListResponse](t, w)
	if len(resp.Sessions) != 1 {
		require.FailNowf(t, "test failed", "default: expected 1 session, got %d",
			len(resp.Sessions))
	}
	if resp.Sessions[0].ID != "s2" {
		assert.Failf(t, "test failed", "default: expected s2, got %s",
			resp.Sessions[0].ID)
	}

	// Explicit include_one_shot=true: include all.
	w = te.get(t,
		"/api/v1/sessions?include_one_shot=true",
	)
	assertStatus(t, w, http.StatusOK)
	resp = decode[sessionListResponse](t, w)
	if len(resp.Sessions) != 3 {
		require.FailNowf(t, "test failed", "include: expected 3 sessions, got %d",
			len(resp.Sessions))
	}
}

func TestSidebarIndexReturnsSkinnyRows(t *testing.T) {
	t.Parallel()
	te := setup(t)

	sessionName := "Important investigation"
	te.seedSession(t, "named", "my-app", 5, func(s *db.Session) {
		s.SessionName = &sessionName
		s.UserMessageCount = 2
	})
	teammateFirstMessage := "<teammate-message from=\"codex\">review"
	te.seedSession(t, "teammate", "my-app", 5, func(s *db.Session) {
		s.FirstMessage = &teammateFirstMessage
		s.UserMessageCount = 2
	})
	te.seedSession(t, "review", "my-app", 3, func(s *db.Session) {
		fm := "You are a code reviewer. Review the code."
		s.FirstMessage = &fm
		s.UserMessageCount = 1
	})

	w := te.get(t, "/api/v1/sessions/sidebar-index")
	assertStatus(t, w, http.StatusOK)
	resp := decode[listingdb.SidebarSessionIndex](t, w)
	rows := sidebarIndexRowsByID(resp.Sessions)

	if got := rows["named"].DisplayName; got == nil || *got != sessionName {
		require.FailNowf(t, "test failed", "display_name = %v, want %q", got, sessionName)
	}
	if !rows["teammate"].IsTeammate {
		require.FailNow(t, "teammate is_teammate = false, want true")
	}
	if _, ok := rows["review"]; ok {
		require.FailNow(t, "automated review row returned without include_automated=true")
	}

	w = te.get(t, "/api/v1/sessions/sidebar-index?include_automated=true")
	assertStatus(t, w, http.StatusOK)
	resp = decode[listingdb.SidebarSessionIndex](t, w)
	rows = sidebarIndexRowsByID(resp.Sessions)
	if _, ok := rows["review"]; !ok {
		require.FailNow(t, "automated review row missing with include_automated=true")
	}
}

func TestSidebarIndexAppliesSignalFilters(t *testing.T) {
	te := setup(t)
	rulesVersion := secrets.ActiveRulesVersions()[0]
	for _, seed := range []struct {
		id, outcome, grade string
		failures, leaks    int
	}{
		{id: "clean", outcome: "completed", grade: "A"},
		{id: "retry", outcome: "errored", grade: "D", failures: 3, leaks: 1},
	} {
		te.seedSession(t, seed.id, "my-app", 8)
		require.NoError(t, te.db.UpdateSessionSignals(t.Context(), seed.id, db.SessionSignalUpdate{
			ToolFailureSignalCount: seed.failures,
			Outcome:                seed.outcome,
			HealthGrade:            new(seed.grade),
		}))
		require.NoError(t, te.db.ReplaceSessionSecretFindings(
			t.Context(), seed.id, nil, seed.leaks, rulesVersion))
	}
	te.seedSession(t, "retry-child", "my-app", 3, func(s *db.Session) {
		s.ParentSessionID = new("retry")
		s.RelationshipType = "subagent"
	})

	for _, tc := range []struct {
		query     string
		wantTotal int
		want      []string
	}{
		{"min_tool_failures=0", 2, []string{"clean", "retry", "retry-child"}},
		{"min_tool_failures=3", 1, []string{"retry", "retry-child"}},
		{"outcome=errored", 1, []string{"retry", "retry-child"}},
		{"outcome=completed,errored", 2, []string{"clean", "retry", "retry-child"}},
		{"health_grade=D", 1, []string{"retry", "retry-child"}},
		{"has_secret=true", 1, []string{"retry", "retry-child"}},
	} {
		t.Run(tc.query, func(t *testing.T) {
			w := te.get(t, "/api/v1/sessions/sidebar-index?limit=20&"+tc.query)
			assertStatus(t, w, http.StatusOK)
			index := decode[listingdb.SidebarSessionIndex](t, w)
			assert.Equal(t, tc.wantTotal, index.Total)
			assert.ElementsMatch(t, tc.want, sidebarIndexRowIDs(index.Sessions))
		})
	}
}

func TestSidebarIndexPaginatesRootCompleteTrees(t *testing.T) {
	t.Parallel()
	te := setup(t)

	rootNewEnd := "2024-01-04T00:00:00Z"
	childNewEnd := "2024-01-08T00:00:00Z"
	rootOldEnd := "2024-01-01T00:00:00Z"
	childOldEnd := "2024-01-07T00:00:00Z"
	te.seedSession(t, "root-new", "my-app", 5, func(s *db.Session) {
		s.EndedAt = &rootNewEnd
	})
	te.seedSession(t, "child-new", "my-app", 3, func(s *db.Session) {
		s.ParentSessionID = new("root-new")
		s.RelationshipType = "subagent"
		s.EndedAt = &childNewEnd
	})
	te.seedSession(t, "root-old", "my-app", 5, func(s *db.Session) {
		s.EndedAt = &rootOldEnd
	})
	te.seedSession(t, "child-old", "my-app", 3, func(s *db.Session) {
		s.ParentSessionID = new("root-old")
		s.RelationshipType = "subagent"
		s.EndedAt = &childOldEnd
	})

	type sidebarPage struct {
		Sessions   []listingdb.SidebarSessionIndexRow `json:"sessions"`
		NextCursor string                             `json:"next_cursor,omitempty"`
		Total      int                                `json:"total"`
	}

	w := te.get(t, "/api/v1/sessions/sidebar-index?limit=1")
	assertStatus(t, w, http.StatusOK)
	first := decode[sidebarPage](t, w)
	firstIDs := sidebarIndexRowIDs(first.Sessions)
	assert.Equal(t, 2, first.Total)
	assert.NotEmpty(t, first.NextCursor)
	assert.ElementsMatch(t, []string{"root-new", "child-new"}, firstIDs)
	assert.NotContains(t, firstIDs, "root-old")
	assert.NotContains(t, firstIDs, "child-old")

	w = te.get(t,
		"/api/v1/sessions/sidebar-index?limit=1&cursor="+
			url.QueryEscape(first.NextCursor),
	)
	assertStatus(t, w, http.StatusOK)
	second := decode[sidebarPage](t, w)
	secondIDs := sidebarIndexRowIDs(second.Sessions)
	assert.Equal(t, 2, second.Total)
	assert.Empty(t, second.NextCursor)
	assert.ElementsMatch(t, []string{"root-old", "child-old"}, secondIDs)
}

func TestSidebarIndexPaginationTreatsContinuationsAsDescendants(t *testing.T) {
	t.Parallel()
	te := setup(t)

	rootEnd := "2024-01-01T00:00:00Z"
	continuationEnd := "2024-01-10T00:00:00Z"
	otherEnd := "2024-01-05T00:00:00Z"
	te.seedSession(t, "root", "my-app", 5, func(s *db.Session) {
		s.EndedAt = &rootEnd
	})
	te.seedSession(t, "continuation", "my-app", 3, func(s *db.Session) {
		s.ParentSessionID = new("root")
		s.RelationshipType = "continuation"
		s.EndedAt = &continuationEnd
	})
	te.seedSession(t, "other", "my-app", 5, func(s *db.Session) {
		s.EndedAt = &otherEnd
	})

	w := te.get(t, "/api/v1/sessions/sidebar-index?limit=1")
	assertStatus(t, w, http.StatusOK)
	first := decode[listingdb.SidebarSessionIndex](t, w)
	firstIDs := sidebarIndexRowIDs(first.Sessions)
	assert.Equal(t, 2, first.Total)
	assert.NotEmpty(t, first.NextCursor)
	assert.ElementsMatch(t, []string{"root", "continuation"}, firstIDs)

	w = te.get(t,
		"/api/v1/sessions/sidebar-index?limit=1&cursor="+
			url.QueryEscape(first.NextCursor),
	)
	assertStatus(t, w, http.StatusOK)
	second := decode[listingdb.SidebarSessionIndex](t, w)
	secondIDs := sidebarIndexRowIDs(second.Sessions)
	assert.Equal(t, 2, second.Total)
	assert.Empty(t, second.NextCursor)
	assert.Equal(t, []string{"other"}, secondIDs)
	assert.NotContains(t, secondIDs, "continuation")
}

func TestSidebarIndexPaginatesByDescendantFreshness(t *testing.T) {
	t.Parallel()
	te := setup(t)

	rootEnd := "2024-01-01T00:00:00Z"
	childEnd := "2024-01-10T00:00:00Z"
	otherEnd := "2024-01-05T00:00:00Z"
	te.seedSession(t, "root", "my-app", 5, func(s *db.Session) {
		s.EndedAt = &rootEnd
	})
	te.seedSession(t, "child", "my-app", 3, func(s *db.Session) {
		s.ParentSessionID = new("root")
		s.RelationshipType = "subagent"
		s.EndedAt = &childEnd
	})
	te.seedSession(t, "other", "my-app", 5, func(s *db.Session) {
		s.EndedAt = &otherEnd
	})

	w := te.get(t, "/api/v1/sessions/sidebar-index?limit=1")
	assertStatus(t, w, http.StatusOK)
	first := decode[listingdb.SidebarSessionIndex](t, w)
	firstIDs := sidebarIndexRowIDs(first.Sessions)
	assert.Equal(t, 2, first.Total)
	assert.NotEmpty(t, first.NextCursor)
	assert.ElementsMatch(t, []string{"root", "child"}, firstIDs)

	w = te.get(t,
		"/api/v1/sessions/sidebar-index?limit=1&cursor="+
			url.QueryEscape(first.NextCursor),
	)
	assertStatus(t, w, http.StatusOK)
	second := decode[listingdb.SidebarSessionIndex](t, w)
	secondIDs := sidebarIndexRowIDs(second.Sessions)
	assert.Equal(t, 2, second.Total)
	assert.Empty(t, second.NextCursor)
	assert.Equal(t, []string{"other"}, secondIDs)
}

func TestSidebarIndexValidatesParams(t *testing.T) {
	te := setup(t)

	tests := []string{
		"/api/v1/sessions/sidebar-index?min_messages=bad",
		"/api/v1/sessions/sidebar-index?max_messages=bad",
		"/api/v1/sessions/sidebar-index?min_user_messages=bad",
		"/api/v1/sessions/sidebar-index?date=2024-99-99",
		"/api/v1/sessions/sidebar-index?date_from=2024-06-02&date_to=2024-06-01",
		"/api/v1/sessions/sidebar-index?timezone=Fake%2FZone",
		"/api/v1/sessions/sidebar-index?active_since=not-a-timestamp",
	}

	for _, path := range tests {
		t.Run(path, func(t *testing.T) {
			w := te.get(t, path)
			assertStatus(t, w, http.StatusBadRequest)
		})
	}
}

func TestSessionDateFilterUsesRequestedTimezoneAndDefaultsToUTC(t *testing.T) {
	t.Parallel()
	te := setup(t)
	te.seedSession(t, "utc-only", "my-app", 2, func(s *db.Session) {
		s.UserMessageCount = 2
		s.StartedAt = new("2024-06-16T01:00:00Z")
		s.EndedAt = new("2024-06-16T02:00:00Z")
	})
	te.seedSession(t, "new-york-day", "my-app", 2, func(s *db.Session) {
		s.UserMessageCount = 2
		s.StartedAt = new("2024-06-16T05:00:00Z")
		s.EndedAt = new("2024-06-16T06:00:00Z")
	})

	w := te.get(t, "/api/v1/sessions?date=2024-06-16")
	assertStatus(t, w, http.StatusOK)
	list := decode[sessionListResponse](t, w)
	listIDs := make([]string, len(list.Sessions))
	for i, session := range list.Sessions {
		listIDs[i] = session.ID
	}
	assert.ElementsMatch(t, []string{"utc-only", "new-york-day"},
		listIDs)

	w = te.get(t,
		"/api/v1/sessions?date=2024-06-16&timezone=America%2FNew_York")
	assertStatus(t, w, http.StatusOK)
	list = decode[sessionListResponse](t, w)
	require.Len(t, list.Sessions, 1)
	assert.Equal(t, "new-york-day", list.Sessions[0].ID)

	w = te.get(t,
		"/api/v1/sessions/sidebar-index?date=2024-06-16&timezone=America%2FNew_York")
	assertStatus(t, w, http.StatusOK)
	index := decode[listingdb.SidebarSessionIndex](t, w)
	assert.Equal(t, []string{"new-york-day"},
		sidebarIndexRowIDs(index.Sessions))

	w = te.get(t, "/api/v1/sessions?timezone=Fake%2FZone")
	assertStatus(t, w, http.StatusBadRequest)
	assertBodyContains(t, w, "invalid timezone: Fake/Zone")
}

func TestSearchDateRangeUsesRequestedTimezone(t *testing.T) {
	te := setup(t)
	te.requireFTS(t)
	for _, slot := range []struct{ id, minute string }{
		{"634", "2026-12-02T01:01"},
		{"633", "2026-12-02T09:01"},
		{"632", "2026-12-03T01:01"},
	} {
		te.seedSession(t, slot.id, "project", 4, func(s *db.Session) {
			s.StartedAt = new(slot.minute + ":00Z")
			s.EndedAt = new(slot.minute + ":03Z")
			s.SessionName = new("maplefield " + slot.id)
			s.UserMessageCount = 2
		})
		te.seedMessages(t, slot.id, 4, func(i int, m *db.Message) {
			m.Timestamp = fmt.Sprintf("%s:%02dZ", slot.minute, i)
			if m.Role == "user" {
				m.Content = "alderfield " + slot.id
				m.ContentLength = len(m.Content)
			}
		})
	}

	for _, tc := range []struct {
		name, params string
		want         []string
	}{
		{"UTC default", "", []string{"634", "633"}},
		{"Los Angeles", "&timezone=America%2FLos_Angeles", []string{"633", "632"}},
		{"Los Angeles recency", "&timezone=America%2FLos_Angeles&sort=recency", []string{"633", "632"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, query := range []string{"alderfield", "maplefield"} {
				w := te.get(t, "/api/v1/search?q="+query+"&date_from=2026-12-02&date_to=2026-12-02"+tc.params)
				assertStatus(t, w, http.StatusOK)
				var ids []string
				for _, hit := range decode[searchResponse](t, w).Results {
					ids = append(ids, hit.SessionID)
				}
				assert.ElementsMatch(t, tc.want, ids, "query %s", query)
			}
		})
	}
}

func TestContentSearchDateFilterUsesRequestedTimezone(t *testing.T) {
	t.Parallel()
	te := setup(t)
	te.seedSession(t, "search-new-york-previous-day", "my-app", 2, func(s *db.Session) {
		s.StartedAt = new("2024-06-16T01:00:00Z")
		s.EndedAt = new("2024-06-16T02:00:00Z")
	})
	te.seedMessages(t, "search-new-york-previous-day", 1, func(_ int, m *db.Message) {
		m.Content = "TIMEZONE_NEEDLE"
	})
	te.seedSession(t, "search-new-york-requested-day", "my-app", 2, func(s *db.Session) {
		s.StartedAt = new("2024-06-16T05:00:00Z")
		s.EndedAt = new("2024-06-16T06:00:00Z")
	})
	te.seedMessages(t, "search-new-york-requested-day", 1, func(_ int, m *db.Message) {
		m.Content = "TIMEZONE_NEEDLE"
	})

	w := te.get(t, "/api/v1/search/content?pattern=TIMEZONE_NEEDLE"+
		"&date=2024-06-16&timezone=America%2FNew_York")
	assertStatus(t, w, http.StatusOK)
	result := decode[service.ContentSearchResult](t, w)
	require.Len(t, result.Matches, 1)
	assert.Equal(t, "search-new-york-requested-day", result.Matches[0].SessionID)
}

func TestGetSession_Found(t *testing.T) {
	t.Parallel()
	te := setup(t)
	te.seedSession(t, "s1", "my-app", 5)

	w := te.get(t, "/api/v1/sessions/s1")
	assertStatus(t, w, http.StatusOK)

	resp := decode[db.Session](t, w)
	if resp.ID != "s1" {
		require.FailNowf(t, "test failed", "expected id=s1, got %v", resp.ID)
	}
}

func TestGetSession_RoundTripsReservedIDCharacters(t *testing.T) {
	t.Parallel()
	te := setup(t)
	const sessionID = "deepseek-harness:child%7E/%25?#"
	te.seedSession(t, sessionID, "my-app", 2)

	w := te.get(t, "/api/v1/sessions/"+
		"deepseek-harness%3Achild%257E%2F%2525%3F%23")
	assertStatus(t, w, http.StatusOK)

	resp := decode[db.Session](t, w)
	assert.Equal(t, sessionID, resp.ID)
}

func TestGetSession_NotFound(t *testing.T) {
	t.Parallel()
	te := setup(t)

	w := te.get(t, "/api/v1/sessions/nonexistent")
	assertStatus(t, w, http.StatusNotFound)
}

// TestGetSession_HealthBreakdownIncludesMidTaskCompactions
// guards against a regression where the recomputed
// health_penalties / health_score_basis on the session detail
// response omitted MidTaskCompactionCount, so a session
// penalized for mid-task compactions would show a breakdown
// inconsistent with its persisted health_score.
func TestGetSession_HealthBreakdownIncludesMidTaskCompactions(
	t *testing.T,
) {
	te := setup(t)
	te.seedSession(t, "mt-1", "demo", 12)
	score := 82
	grade := "B"
	if err := te.db.UpdateSessionSignals(t.Context(), "mt-1", db.SessionSignalUpdate{
		Outcome:                "completed",
		OutcomeConfidence:      "medium",
		EndedWithRole:          "assistant",
		HasToolCalls:           true,
		HasContextData:         true,
		CompactionCount:        2,
		MidTaskCompactionCount: 2,
		HealthScore:            &score,
		HealthGrade:            &grade,
	}); err != nil {
		require.FailNowf(t, "test failed", "UpdateSessionSignals: %v", err)
	}

	w := te.get(t, "/api/v1/sessions/mt-1")
	assertStatus(t, w, http.StatusOK)

	var resp struct {
		HealthScoreBasis []string       `json:"health_score_basis"`
		HealthPenalties  map[string]int `json:"health_penalties"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		require.FailNowf(t, "test failed", "decoding response: %v", err)
	}

	got, ok := resp.HealthPenalties["mid_task_compactions"]
	if !ok {
		require.FailNowf(t, "test failed", "mid_task_compactions missing from penalties: %+v",
			resp.HealthPenalties)
	}
	// 2 mid-task compactions * 8 = 16 (cap is 18).
	if got != 16 {
		assert.Failf(t, "test failed", "mid_task_compactions penalty = %d, want 16", got)
	}

	if !slices.Contains(resp.HealthScoreBasis, "context_pressure") {
		assert.Failf(t, "test failed", "basis missing context_pressure: %v",
			resp.HealthScoreBasis)
	}
}

func TestGetChildSessions_Found(t *testing.T) {
	t.Parallel()
	te := setup(t)
	te.seedSession(t, "parent-1", "my-app", 10)
	te.seedSession(t, "child-a", "my-app", 3, func(s *db.Session) {
		s.ParentSessionID = new("parent-1")
		s.RelationshipType = "subagent"
		s.StartedAt = new("2025-01-15T10:05:00Z")
		s.EndedAt = new("2025-01-15T10:10:00Z")
	})
	te.seedSession(t, "child-b", "my-app", 2, func(s *db.Session) {
		s.ParentSessionID = new("parent-1")
		s.RelationshipType = "fork"
		s.StartedAt = new("2025-01-15T10:15:00Z")
		s.EndedAt = new("2025-01-15T10:20:00Z")
	})

	w := te.get(t, "/api/v1/sessions/parent-1/children")
	assertStatus(t, w, http.StatusOK)

	var children []db.Session
	if err := json.Unmarshal(w.Body.Bytes(), &children); err != nil {
		require.FailNowf(t, "test failed", "decoding JSON: %v", err)
	}
	if len(children) != 2 {
		require.FailNowf(t, "test failed", "expected 2 children, got %d", len(children))
	}
	if children[0].ID != "child-a" {
		assert.Failf(t, "test failed", "children[0].ID = %q, want %q",
			children[0].ID, "child-a")
	}
	if children[1].ID != "child-b" {
		assert.Failf(t, "test failed", "children[1].ID = %q, want %q",
			children[1].ID, "child-b")
	}
}

func TestGetChildSessions_Empty(t *testing.T) {
	t.Parallel()
	te := setup(t)
	te.seedSession(t, "no-kids", "my-app", 5)

	w := te.get(t, "/api/v1/sessions/no-kids/children")
	assertStatus(t, w, http.StatusOK)

	var children []db.Session
	if err := json.Unmarshal(w.Body.Bytes(), &children); err != nil {
		require.FailNowf(t, "test failed", "decoding JSON: %v", err)
	}
	if len(children) != 0 {
		require.FailNowf(t, "test failed", "expected 0 children, got %d", len(children))
	}
}

func TestGetMessages_AscDefault(t *testing.T) {
	t.Parallel()
	te := setup(t)
	te.seedSession(t, "s1", "my-app", 10)
	te.seedMessages(t, "s1", 10)

	w := te.get(t, "/api/v1/sessions/s1/messages")
	assertStatus(t, w, http.StatusOK)

	resp := decode[messageListResponse](t, w)
	if len(resp.Messages) != 10 {
		require.FailNowf(t, "test failed", "expected 10 messages, got %d",
			len(resp.Messages))
	}
	first := resp.Messages[0]
	last := resp.Messages[9]
	if first.Ordinal > last.Ordinal {
		require.FailNow(t, "expected ascending ordinal order")
	}
}

func TestMessageChanges(t *testing.T) {
	te := setup(t)
	te.seedSession(t, "live", "project", 3)
	dbtest.SeedMessages(t, te.db, dbtest.UserMsg("live", 0, "question"),
		db.Message{SessionID: "live", Ordinal: 1, Role: "assistant", HasToolUse: true, ToolCalls: []db.ToolCall{{ToolName: "Read", Category: "Read", ToolUseID: "read"}}},
		dbtest.UserMsg("live", 2, "follow-up"))
	const path = "/api/v1/sessions/live/messages"
	assert.NotContains(t, te.get(t, path).Body.String(), `"digests"`)
	initial := te.get(t, path+"?include_digests=true")
	assertStatus(t, initial, http.StatusOK)
	page := decode[service.MessageList](t, initial)
	require.Len(t, page.Digests, 3)
	body, err := json.Marshal(map[string][]string{"known": page.Digests})
	require.NoError(t, err)

	require.NoError(t, te.db.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE tool_calls SET result_content='done', result_content_length=4 WHERE session_id='live'`)
		return err
	}))
	dbtest.SeedMessages(t, te.db, dbtest.UserMsg("live", 3, "new"))
	changed := te.post(t, path+"/changes?direction=asc", string(body))
	assertStatus(t, changed, http.StatusOK)
	got := decode[service.MessageList](t, changed)
	assert.Equal(t, []int{0, 2}, got.Unchanged)
	require.Len(t, got.Messages, 2)
	assert.Equal(t, 1, got.Messages[0].Ordinal)
	require.Len(t, got.Messages[0].ToolCalls, 1)
	assert.Equal(t, "done", got.Messages[0].ToolCalls[0].ResultContent)
	assert.Equal(t, 3, got.Messages[1].Ordinal)
	require.Len(t, got.Digests, 2)
	assert.NotEqual(t, page.Digests[1], got.Digests[0])
	stale := te.post(t, path+"/changes?expected_revision=stale", string(body))
	assertStatus(t, stale, http.StatusConflict)
}

func TestGetMessages_OptInDialogue(t *testing.T) {
	t.Parallel()
	te := setup(t)
	te.seedSession(t, "dialogue", "my-app", 3)
	dbtest.SeedMessages(t, te.db,
		db.Message{SessionID: "dialogue", Ordinal: 0, Role: "user", Content: "question", DialogueText: new("question")},
		db.Message{SessionID: "dialogue", Ordinal: 1, Role: "assistant", Content: "[Bash] tool", DialogueText: new("")},
		db.Message{SessionID: "dialogue", Ordinal: 2, Role: "assistant", Content: "unknown"},
	)
	const path = "/api/v1/sessions/dialogue/messages"
	stored := te.get(t, path)
	assertStatus(t, stored, http.StatusOK)
	assert.NotContains(t, stored.Body.String(), `"dialogue_text"`)
	withDialogue := te.get(t, path+"?include_dialogue=true")
	assertStatus(t, withDialogue, http.StatusOK)
	got := decode[service.MessageList](t, withDialogue)
	assert.Equal(t, map[int]string{0: "question", 1: ""}, got.DialogueText)
	assert.Equal(t, decode[service.MessageList](t, stored).Messages, got.Messages)
}

func TestGetMessages_DescDefault(t *testing.T) {
	t.Parallel()
	te := setup(t)
	te.seedSession(t, "s1", "my-app", 10)
	te.seedMessages(t, "s1", 10)

	w := te.get(t,
		"/api/v1/sessions/s1/messages?direction=desc",
	)
	assertStatus(t, w, http.StatusOK)

	resp := decode[messageListResponse](t, w)
	if len(resp.Messages) != 10 {
		require.FailNowf(t, "test failed", "expected 10 messages, got %d",
			len(resp.Messages))
	}
	first := resp.Messages[0]
	last := resp.Messages[len(resp.Messages)-1]
	if first.Ordinal < last.Ordinal {
		require.FailNow(t, "expected descending ordinal order")
	}
}

func TestGetMessages_DescWithFrom(t *testing.T) {
	t.Parallel()
	te := setup(t)
	te.seedSession(t, "s1", "my-app", 20)
	te.seedMessages(t, "s1", 20)

	w := te.get(t,
		"/api/v1/sessions/s1/messages?direction=desc&from=10&limit=5",
	)
	assertStatus(t, w, http.StatusOK)

	resp := decode[messageListResponse](t, w)
	if len(resp.Messages) != 5 {
		require.FailNowf(t, "test failed", "expected 5 messages, got %d",
			len(resp.Messages))
	}
	if resp.Messages[0].Ordinal != 10 {
		require.FailNowf(t, "test failed", "expected first ordinal=10, got %d",
			resp.Messages[0].Ordinal)
	}
}

// TestGetMessages_RolesTrimsSpacesAndDropsTrailingEmpty covers a regression
// where "roles=user, assistant," (a space after the comma, plus a trailing
// comma) silently narrowed the filter: an untrimmed " assistant" role never
// matches any stored row's plain "assistant" value, so assistant messages
// were dropped even though the caller asked for both roles.
func TestGetMessages_RolesTrimsSpacesAndDropsTrailingEmpty(t *testing.T) {
	t.Parallel()
	te := setup(t)
	te.seedSession(t, "s1", "my-app", 4)
	te.seedMessages(t, "s1", 4)

	w := te.get(t, "/api/v1/sessions/s1/messages?roles=user,%20assistant,")
	assertStatus(t, w, http.StatusOK)

	resp := decode[messageListResponse](t, w)
	require.Len(t, resp.Messages, 4,
		"a space after the comma or a trailing empty element must not narrow the role filter")
}

func TestGetMessages_Pagination(t *testing.T) {
	t.Parallel()
	te := setup(t)
	te.seedSession(t, "s1", "my-app", 20)
	te.seedMessages(t, "s1", 20)

	// First page
	w := te.get(t,
		"/api/v1/sessions/s1/messages?from=0&limit=5",
	)
	assertStatus(t, w, http.StatusOK)
	resp := decode[messageListResponse](t, w)
	if len(resp.Messages) != 5 {
		require.FailNowf(t, "test failed", "expected 5 messages, got %d",
			len(resp.Messages))
	}
	if resp.Messages[4].Ordinal != 4 {
		require.FailNowf(t, "test failed", "expected last ordinal=4, got %d",
			resp.Messages[4].Ordinal)
	}

	// Second page
	w = te.get(t,
		"/api/v1/sessions/s1/messages?from=5&limit=5",
	)
	assertStatus(t, w, http.StatusOK)
	resp = decode[messageListResponse](t, w)
	if len(resp.Messages) != 5 {
		require.FailNowf(t, "test failed", "expected 5 messages, got %d",
			len(resp.Messages))
	}
	if resp.Messages[0].Ordinal != 5 {
		require.FailNowf(t, "test failed", "expected first ordinal=5, got %d",
			resp.Messages[0].Ordinal)
	}
}

func TestGetMessages_InvalidParams(t *testing.T) {
	te := setup(t)

	tests := []struct {
		name string
		path string
	}{
		{"InvalidLimit", "/api/v1/sessions/s1/messages?limit=abc"},
		{"InvalidFrom", "/api/v1/sessions/s1/messages?from=xyz"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := te.get(t, tt.path)
			assertStatus(t, w, http.StatusBadRequest)
		})
	}
}

func TestListSessions_InvalidLimit(t *testing.T) {
	t.Parallel()
	te := setup(t)

	w := te.get(t, "/api/v1/sessions?limit=bad")
	assertStatus(t, w, http.StatusBadRequest)
}

func TestListSessions_InvalidCursor(t *testing.T) {
	t.Parallel()
	te := setup(t)

	w := te.get(t, "/api/v1/sessions?cursor=invalid-cursor")
	assertStatus(t, w, http.StatusBadRequest)
}

func TestSearch_InvalidParams(t *testing.T) {
	te := setup(t)

	tests := []struct {
		name string
		path string
	}{
		{"InvalidLimit", "/api/v1/search?q=test&limit=nope"},
		{"InvalidCursor", "/api/v1/search?q=test&cursor=bad"},
		{"EmptyQuery", "/api/v1/search"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := te.get(t, tt.path)
			assertStatus(t, w, http.StatusBadRequest)
		})
	}
}

func TestSearch_LeadingQuotedPhrase(t *testing.T) {
	te := setup(t)
	te.requireFTS(t)
	te.seedSession(t, "s1", "my-app", 1)
	te.seedMessages(t, "s1", 1, func(_ int, m *db.Message) {
		m.Role = "user"
		m.Content = "fix the invoice rounding on localhost:5432; connection refused on port 5432 in main.main() at attempt 5 resolving hostnames; edit content of src/main.go"
		m.ContentLength = len(m.Content)
	})

	for _, query := range []string{
		"q=" + url.QueryEscape(`"connection refused" (port 5432)`),
		"q=" + url.QueryEscape(`"connection refused" main.main()`),
		"q=" + url.QueryEscape(`"connection refused" host*`),
		"q=" + url.QueryEscape(`"connection refused" (`),
		"q=" + url.QueryEscape(`"connection refused" "`),
		"q=" + url.QueryEscape(`"connection refused" 5"`),
		"q=%22invoice%20rounding%22%20localhost:5432",
		"q=%22invoice%20rounding%22%20(localhost)",
		"q=%22invoice",
		"q=%22invoice&sort=recency",
		"q=%22invoice%22%20OR%20(",
		"q=" + url.QueryEscape(`"connection refused" AND CONTENT:hostnames`),
		"q=" + url.QueryEscape(`"connection refused" AND CONTENT : hostnames`),
		"q=" + url.QueryEscape(`"connection refused" content:`),
		"q=" + url.QueryEscape(`"connection refused" content :`),
		"q=" + url.QueryEscape(`"connection refused" content:(`),
	} {
		t.Run(query, func(t *testing.T) {
			w := te.get(t, "/api/v1/search?"+query)
			assertStatus(t, w, http.StatusOK)
			assert.Contains(t, w.Body.String(), `"session_id":"s1"`)
		})
	}

	// A half-typed second phrase must not change which session names match.
	te.seedSession(t, "s2", "my-app", 1, func(s *db.Session) {
		s.FirstMessage = new("debug connection refused")
	})
	te.seedMessages(t, "s2", 1, func(_ int, m *db.Message) {
		m.Content = "unrelated"
		m.ContentLength = len(m.Content)
	})
	for _, query := range []string{`"connection refused"`, `"connection refused" "`} {
		t.Run("name only "+query, func(t *testing.T) {
			w := te.get(t, "/api/v1/search?q="+url.QueryEscape(query))
			assertStatus(t, w, http.StatusOK)
			assert.Contains(t, w.Body.String(), `"session_id":"s2"`)
		})
	}

	tests := []struct {
		name  string
		query string
	}{
		{"DanglingAnd", "q=%22invoice%22%20AND"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := te.get(t, "/api/v1/search?"+tt.query)
			assertStatus(t, w, http.StatusBadRequest)
			assert.Contains(t, w.Body.String(), "invalid FTS query")
		})
	}
}

func TestSearch_WithResults(t *testing.T) {
	t.Parallel()
	te := setup(t)
	te.requireFTS(t)
	te.seedSession(t, "s1", "my-app", 3)
	te.seedMessages(t, "s1", 3, func(i int, m *db.Message) {
		switch i {
		case 0:
			m.Role = "user"
			m.Content = "fix the login bug"
			m.ContentLength = 17
		case 1:
			m.Role = "assistant"
			m.Content = "looking at auth module"
			m.ContentLength = 22
		case 2:
			m.Role = "user"
			m.Content = "ship it"
			m.ContentLength = 7
		}
	})

	w := te.get(t, "/api/v1/search?q=login")
	assertStatus(t, w, http.StatusOK)

	resp := decode[searchResponse](t, w)
	if resp.Query != "login" {
		require.FailNowf(t, "test failed", "expected query=login, got %v", resp.Query)
	}
	if resp.Count < 1 {
		require.FailNow(t, "expected at least 1 search result")
	}
}

func TestSearch_Limits(t *testing.T) {
	t.Parallel()
	te := setup(t)
	te.requireFTS(t)
	// Session-grouped search returns one result per session.
	for i := range 3 {
		id := fmt.Sprintf("limit-test-%d", i)
		te.seedSession(t, id, "my-app", 1)
		te.seedMessages(t, id, 1, func(_ int, m *db.Message) { m.Content = "common search term" })
	}
	w := te.get(t, "/api/v1/search?q=common&limit=2")
	assertStatus(t, w, http.StatusOK)
	assert.Equal(t, 2, decode[searchResponse](t, w).Count)
}

func TestSearch_CanceledContext(t *testing.T) {
	t.Parallel()
	te := setup(t)
	te.requireFTS(t)
	te.seedSession(t, "s1", "my-app", 1)
	te.seedMessages(t, "s1", 1, func(i int, m *db.Message) {
		m.Content = "searchable content"
		m.ContentLength = 18
	})

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	w := te.getWithContext(t, ctx, "/api/v1/search?q=searchable")

	// A canceled request should just return without writing a response
	// (implicit 200 with empty body in httptest, but importantly NO content).
	if w.Body.Len() > 0 {
		assert.Failf(t, "test failed", "expected empty body for canceled context, got: %s",
			w.Body.String())
	}
}

func TestSearch_ZeroResults(t *testing.T) {
	t.Parallel()
	te := setup(t)
	te.requireFTS(t)
	te.seedSession(t, "s1", "my-app", 1)
	te.seedMessages(t, "s1", 1)

	w := te.get(t, "/api/v1/search?q=spamalot")
	assertStatus(t, w, http.StatusOK)

	resp := decode[searchResponse](t, w)
	if resp.Results == nil {
		require.FailNow(t, "results must be [] not null")
	}
	if resp.Count != 0 {
		require.FailNowf(t, "test failed", "expected count=0, got %d", resp.Count)
	}
}

// TestSearch_Deduplication verifies that a session with many matching messages
// produces exactly one search result. This guards against FTS5 segment
// duplication bugs where multiple index segments could yield multiple rows
// for the same session_id.
func TestSearch_Deduplication(t *testing.T) {
	t.Parallel()
	te := setup(t)
	te.requireFTS(t)

	// Session s1: many messages all containing the search term.
	te.seedSession(t, "s1", "proj-a", 1)
	const n = 80
	te.seedMessages(t, "s1", n, func(_ int, m *db.Message) {
		m.Content = "needle in every message"
		m.ContentLength = 23
	})

	// Session s2: one message containing the search term (control).
	te.seedSession(t, "s2", "proj-b", 1)
	te.seedMessages(t, "s2", 1, func(_ int, m *db.Message) {
		m.Content = "needle single message"
		m.ContentLength = 21
	})

	w := te.get(t, "/api/v1/search?q=needle&limit=100")
	assertStatus(t, w, http.StatusOK)

	resp := decode[searchResponse](t, w)
	if resp.Count != 2 {
		assert.Failf(t, "test failed", "got count=%d, want 2 (one result per session)", resp.Count)
	}
	// Verify no duplicate session_ids in the response.
	seen := make(map[string]int)
	for _, r := range resp.Results {
		seen[r.SessionID]++
	}
	for sid, count := range seen {
		if count > 1 {
			assert.Failf(t, "test failed", "session_id %q appears %d times in results, want 1", sid, count)
		}
	}
}

func TestSearch_Rebuilding(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "test.db")
	d := dbtest.OpenTestDBAt(t, path)
	dbtest.SeedSession(t, d, "s1", "project")
	require.NoError(t, d.InsertMessages(t.Context(), []db.Message{dbtest.UserMsg("s1", 0, "deploy window")}))
	require.NoError(t, d.DropFTS(t.Context()))
	require.NoError(t, d.Close())
	d, err := archivedb.Wrap(db.OpenDaemonWithProgress(t.Context(), path, config.ArchiveContentFull, nil))
	require.NoError(t, err)
	t.Cleanup(func() { d.Close() })
	require.True(t, d.BlockingSearchRepairPending())
	d.SetVectorSearcher(fakeHitsVectorSearcher{})
	cfg := config.Config{Host: "127.0.0.1", DataDir: dir, DBPath: path}
	srv := server.New(cfg, d, nil, server.WithReplicas(postgres.Backend{}, clickhouse.Backend{}))
	handler := wrapTestHandler(cfg, srv.Handler())
	for _, route := range []string{
		"/api/v1/search?q=deploy",
		"/api/v1/search/content?pattern=deploy&mode=fts",
		"/api/v1/search/content?pattern=deploy&mode=hybrid",
		"/api/v1/search/content?pattern=deploy+window",
	} {
		t.Run(route, func(t *testing.T) {
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, route, nil)
			req.Header.Set(service.SemanticSearchIntentHeader, service.SemanticSearchIntentValue)
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, req)
			assertStatus(t, w, http.StatusServiceUnavailable)
			if req.URL.Path == "/api/v1/search" {
				resp := decode[map[string]string](t, w)
				assert.Equal(t, "search_rebuilding", resp["code"])
				assert.Equal(t, "AgentsView is rebuilding its search index, which can take several minutes. Search will work again when it finishes", resp["error"])
				return
			}
			assertErrorResponse(t, w, "AgentsView is rebuilding its search index, which can take several minutes. Try again when it finishes")
		})
	}
}

func TestSearch_NotAvailable(t *testing.T) {
	t.Parallel()
	te := setup(t)
	// Simulate missing FTS by dropping the virtual table.
	// HasFTS() will return false because the query against messages_fts will fail.
	err := te.db.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), "DROP TABLE IF EXISTS messages_fts")
		return err
	})
	if err != nil {
		require.FailNowf(t, "test failed", "dropping messages_fts: %v", err)
	}

	w := te.get(t, "/api/v1/search?q=foo")
	assertStatus(t, w, http.StatusNotImplemented)
	assertErrorResponse(t, w, "search not available")
}

func TestGetStats(t *testing.T) {
	t.Parallel()
	te := setup(t)
	te.seedSession(t, "s1", "my-app", 5)
	te.seedMessages(t, "s1", 5)

	w := te.get(t, "/api/v1/stats")
	assertStatus(t, w, http.StatusOK)

	resp := decode[analyticsdb.Stats](t, w)
	if resp.SessionCount != 1 {
		require.FailNowf(t, "test failed", "expected 1 session, got %d",
			resp.SessionCount)
	}
	if resp.MessageCount != 5 {
		require.FailNowf(t, "test failed", "expected 5 messages, got %d",
			resp.MessageCount)
	}
}

func TestGetStats_ExcludeOneShotDefault(t *testing.T) {
	t.Parallel()
	te := setup(t)
	te.seedSession(t, "s1", "my-app", 5, func(s *db.Session) {
		s.UserMessageCount = 1
	})
	te.seedSession(t, "s2", "my-app", 10, func(s *db.Session) {
		s.UserMessageCount = 5
	})
	te.seedMessages(t, "s1", 5)
	te.seedMessages(t, "s2", 10)

	// Default: exclude one-shot sessions.
	w := te.get(t, "/api/v1/stats")
	assertStatus(t, w, http.StatusOK)
	resp := decode[analyticsdb.Stats](t, w)
	if resp.SessionCount != 1 {
		assert.Failf(t, "test failed", "default: session_count = %d, want 1",
			resp.SessionCount)
	}
	if resp.MessageCount != 10 {
		assert.Failf(t, "test failed", "default: message_count = %d, want 10",
			resp.MessageCount)
	}

	// Explicit include: all sessions.
	w = te.get(t, "/api/v1/stats?include_one_shot=true")
	assertStatus(t, w, http.StatusOK)
	resp = decode[analyticsdb.Stats](t, w)
	if resp.SessionCount != 2 {
		assert.Failf(t, "test failed", "include: session_count = %d, want 2",
			resp.SessionCount)
	}
	if resp.MessageCount != 15 {
		assert.Failf(t, "test failed", "include: message_count = %d, want 15",
			resp.MessageCount)
	}
}

func TestSessionStats_DefaultVisibilityMatchesListDefaults(t *testing.T) {
	t.Parallel()
	te := setup(t)
	startedAt := time.Now().UTC().Add(-2 * time.Hour).Format(time.RFC3339)
	endedAt := time.Now().UTC().Add(-90 * time.Minute).Format(time.RFC3339)
	te.seedSession(t, "deep", "my-app", 10, func(s *db.Session) {
		s.UserMessageCount = 5
		s.StartedAt = &startedAt
		s.EndedAt = &endedAt
	})
	te.seedSession(t, "one-shot", "my-app", 5, func(s *db.Session) {
		s.UserMessageCount = 1
		s.StartedAt = &startedAt
		s.EndedAt = &endedAt
	})
	te.seedSession(t, "automated", "my-app", 6, func(s *db.Session) {
		fm := "You are a code reviewer. Review the code."
		s.FirstMessage = &fm
		s.UserMessageCount = 1
		s.StartedAt = &startedAt
		s.EndedAt = &endedAt
	})
	te.seedMessages(t, "deep", 10)
	te.seedMessages(t, "one-shot", 5)
	te.seedMessages(t, "automated", 6)

	w := te.get(t, "/api/v1/session-stats")
	assertStatus(t, w, http.StatusOK)
	resp := decode[analyticsdb.SessionStats](t, w)
	assert.Equal(t, 1, resp.Totals.SessionsAll, "default sessions_all")
	assert.Equal(t, 10, resp.Totals.MessagesTotal, "default messages_total")

	w = te.get(t, "/api/v1/session-stats?include_one_shot=true")
	assertStatus(t, w, http.StatusOK)
	resp = decode[analyticsdb.SessionStats](t, w)
	assert.Equal(t, 2, resp.Totals.SessionsAll, "include_one_shot sessions_all")
	assert.Equal(t, 15, resp.Totals.MessagesTotal, "include_one_shot messages_total")

	w = te.get(t, "/api/v1/session-stats?include_automated=true")
	assertStatus(t, w, http.StatusOK)
	resp = decode[analyticsdb.SessionStats](t, w)
	assert.Equal(t, 2, resp.Totals.SessionsAll, "include_automated sessions_all")
	assert.Equal(t, 16, resp.Totals.MessagesTotal, "include_automated messages_total")

	w = te.get(t, "/api/v1/session-stats?include_one_shot=true&include_automated=true")
	assertStatus(t, w, http.StatusOK)
	resp = decode[analyticsdb.SessionStats](t, w)
	assert.Equal(t, 3, resp.Totals.SessionsAll, "include_all sessions_all")
	assert.Equal(t, 21, resp.Totals.MessagesTotal, "include_all messages_total")
}

func TestListBranchesPreservesQualifiedTokenContract(t *testing.T) {
	t.Parallel()
	te := setup(t)
	seed := func(id, project, branch string) {
		te.seedSession(t, id, project, 5, func(s *db.Session) {
			s.GitBranch = branch
			s.UserMessageCount = 5
		})
	}

	seed("alpha-main", "alpha", "main")
	seed("beta-main", "beta", "main")
	seed("alpha-empty", "alpha", "")

	w := te.get(t, "/api/v1/branches")
	assertStatus(t, w, http.StatusOK)
	resp := decode[branchListResponse](t, w)
	assert.Equal(t, []db.BranchInfo{
		{Project: "alpha", Branch: "", Token: "alpha\x1f"},
		{Project: "alpha", Branch: "main", Token: "alpha\x1fmain"},
		{Project: "beta", Branch: "main", Token: "beta\x1fmain"},
	}, resp.Branches)
}

func TestSearchBranchNamesFiltersDeduplicatesAndPaginates(t *testing.T) {
	t.Parallel()
	te := setup(t)
	seed := func(id, project, branch, endedAt string) {
		te.seedSession(t, id, project, 5, func(s *db.Session) {
			s.GitBranch = branch
			s.UserMessageCount = 5
			s.EndedAt = new(endedAt)
		})
	}

	seed("selected-old", "alpha", "feature-old", "2026-06-13T10:00:00Z")
	seed("selected-last", "beta", "feature-last", "2026-06-11T10:00:00Z")
	seed("selected-shared-a", "alpha", "feature-shared", "2026-06-10T10:00:00Z")
	seed("selected-shared-b", "beta", "feature-shared", "2026-06-09T10:00:00Z")
	seed("unselected-shared", "gamma", "feature-shared", "2026-06-20T10:00:00Z")
	seed("search-miss", "beta", "bugfix", "2026-06-30T10:00:00Z")

	w := te.get(t, "/api/v1/branch-names?projects=alpha&projects=beta&search=FEATURE&limit=2")
	assertStatus(t, w, http.StatusOK)
	resp := decode[branchPickerResponse](t, w)
	require.Len(t, resp.Branches, 2)
	assert.Equal(t, []string{"feature-old", "feature-last"}, []string{
		resp.Branches[0].Branch,
		resp.Branches[1].Branch,
	})
	assert.True(t, resp.HasMore)
	for _, branch := range resp.Branches {
		assert.Nil(t, branch.Project, "picker results are not project-qualified")
		assert.Nil(t, branch.Token, "picker results do not expose filter tokens")
	}
}

// The usage page scopes projects by opaque key and by exclusion. The search
// must apply that scope before it deduplicates names.
func TestSearchBranchNamesAppliesProjectKeyScope(t *testing.T) {
	t.Parallel()
	te := setup(t)
	seed := func(id, project, branch, endedAt string) {
		te.seedSession(t, id, project, 5, func(s *db.Session) {
			s.GitBranch = branch
			s.UserMessageCount = 5
			s.EndedAt = new(endedAt)
		})
	}
	seed("alpha-own", "alpha", "only-alpha", "2026-06-10T10:00:00Z")
	seed("alpha-shared", "alpha", "shared", "2026-06-09T10:00:00Z")
	seed("beta-own", "beta", "only-beta", "2026-06-12T10:00:00Z")
	seed("beta-shared", "beta", "shared", "2026-06-11T10:00:00Z")
	seed("gamma-own", "gamma", "only-gamma", "2026-06-13T10:00:00Z")

	catalog, err := te.db.BuildProjectIdentityMap(t.Context(), []string{"beta"})
	require.NoError(t, err)
	betaKey := catalog["beta"].ProjectKey
	require.NotEmpty(t, betaKey)

	names := func(query string) []string {
		t.Helper()
		w := te.get(t, "/api/v1/branch-names?"+query)
		assertStatus(t, w, http.StatusOK)
		out := []string{}
		for _, branch := range decode[branchPickerResponse](t, w).Branches {
			out = append(out, branch.Branch)
		}
		return out
	}
	key := url.QueryEscape(betaKey)
	assert.Equal(t, []string{"only-alpha", "shared"},
		names("exclude_project_key="+key+"&exclude_projects=gamma"),
		"shared stays through alpha; names used only in excluded projects go")
	assert.Equal(t, []string{"only-beta", "shared"}, names("project_key="+key))
	assert.Empty(t, names("project_key="+key+"&projects=alpha"),
		"a key naming none of the listed projects matches nothing")

	w := te.get(t, "/api/v1/branch-names?exclude_project_key=pl1:sha256:missing")
	assertStatus(t, w, http.StatusBadRequest)
}

func TestListMachines_ExcludeOneShotDefault(t *testing.T) {
	t.Parallel()
	te := setup(t)
	te.seedSession(t, "s1", "my-app", 5, func(s *db.Session) {
		s.Machine = "laptop"
		s.UserMessageCount = 1
	})
	te.seedSession(t, "s2", "my-app", 10, func(s *db.Session) {
		s.Machine = "desktop"
		s.UserMessageCount = 5
	})
	te.seedSession(t, "s3", "other-app", 3, func(s *db.Session) {
		s.Machine = "desktop"
		s.UserMessageCount = 5
	})

	// Default: exclude one-shot sessions.
	w := te.get(t, "/api/v1/machines")
	assertStatus(t, w, http.StatusOK)
	resp := decode[machineListResponse](t, w)
	if len(resp.Machines) != 1 {
		require.FailNowf(t, "test failed", "default: expected 1 machine, got %d",
			len(resp.Machines))
	}
	if resp.Machines[0] != "desktop" {
		assert.Failf(t, "test failed", "default: expected desktop, got %s",
			resp.Machines[0])
	}

	// Explicit include: all machines.
	w = te.get(t, "/api/v1/machines?include_one_shot=true")
	assertStatus(t, w, http.StatusOK)
	resp = decode[machineListResponse](t, w)
	if len(resp.Machines) != 2 {
		require.FailNowf(t, "test failed", "include: expected 2 machines, got %d",
			len(resp.Machines))
	}

	w = te.get(t, "/api/v1/projects")
	assertStatus(t, w, http.StatusOK)

	projects := decode[projectListResponse](t, w)
	if len(projects.Projects) != 2 {
		require.FailNowf(t, "test failed", "expected 2 projects, got %d",
			len(projects.Projects))
	}
}

func TestSyncStatus(t *testing.T) {
	t.Parallel()
	te := setup(t)
	w := te.get(t, "/api/v1/sync/status")
	assertStatus(t, w, http.StatusOK)
	resp := decode[syncStatusResponse](t, w)
	assert.True(t, resp.StartupPending)

	// Trigger a sync so LastSync is set
	w = te.post(t, "/api/v1/sync?wait=true", "{}")
	assertStatus(t, w, http.StatusOK)

	w = te.get(t, "/api/v1/sync/status")
	assertStatus(t, w, http.StatusOK)

	resp = decode[syncStatusResponse](t, w)
	assert.False(t, resp.StartupPending)
	if resp.LastSync == "" {
		require.FailNow(t, "expected last_sync field")
	}
}

func TestSyncStatusIncludesCurrentProgress(t *testing.T) {
	t.Parallel()
	te := setup(t)

	te.writeSessionFile(t, "status-proj", "status.jsonl",
		testjsonl.NewSessionBuilder().
			AddClaudeUser(tsZero, "status progress"),
	)

	progressSeen := make(chan struct{})
	release := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		te.engine.SyncAll(t.Context(), func(p sync.Progress) {
			if p.SessionsTotal == 0 {
				return
			}
			select {
			case <-progressSeen:
			default:
				close(progressSeen)
				<-release
			}
		})
	}()

	select {
	case <-progressSeen:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "timed out waiting for sync progress")
	}

	w := te.get(t, "/api/v1/sync/status")
	assertStatus(t, w, http.StatusOK)

	close(release)
	<-done

	resp := decode[syncStatusResponse](t, w)
	require.NotNil(t, resp.Progress, "expected current progress")
	assert.Equal(t, sync.PhaseSyncing, resp.Progress.Phase)
	assert.Equal(t, 1, resp.Progress.SessionsTotal)
}

func TestCORSHeaders(t *testing.T) {
	t.Parallel()
	te := setup(t)

	// Request with matching origin should get CORS header.
	w := te.wrappedRequest(http.MethodGet, "/api/v1/stats",
		withOrigin("http://127.0.0.1:0"))
	assertStatus(t, w, http.StatusOK)

	assert.Contains(t, w.Header().Get("Access-Control-Expose-Headers"), "X-Agentsview-Not-Collecting")
	cors := w.Header().Get("Access-Control-Allow-Origin")
	if cors != "http://127.0.0.1:0" {
		require.FailNowf(t, "test failed", "expected CORS origin http://127.0.0.1:0, got %q", cors)
	}
}

func TestCORSRejectsUnknownOrigin(t *testing.T) {
	t.Parallel()
	te := setup(t)

	// GET from a foreign origin: allowed (read-only) but no CORS header.
	w := te.wrappedRequest(http.MethodGet, "/api/v1/stats",
		withOrigin("http://evil-site.com"))
	assertStatus(t, w, http.StatusOK)

	cors := w.Header().Get("Access-Control-Allow-Origin")
	if cors != "" {
		require.FailNowf(t, "test failed", "expected no CORS header for foreign origin, got %q", cors)
	}
}

func TestCORSBlocksMutatingFromUnknownOrigin(t *testing.T) {
	t.Parallel()
	te := setup(t)

	// POST from a foreign origin should be blocked (CSRF protection).
	w := te.wrappedRequest(http.MethodPost, "/api/v1/sync",
		withOrigin("http://evil-site.com"))
	assertStatus(t, w, http.StatusForbidden)
}

func TestCORSAllowsMutatingFromKnownOrigin(t *testing.T) {
	t.Parallel()
	te := setup(t)

	// POST from the legitimate origin should succeed.
	w := te.wrappedRequest(http.MethodPost, "/api/v1/sync",
		withOrigin("http://127.0.0.1:0"))
	// Sync returns 200 or 202, not 403.
	if w.Code == http.StatusForbidden {
		require.FailNow(t, "legitimate origin should not be blocked")
	}
}

func TestSyncEndpointLocalNoSyncDaemonUsesOnDemandEngine(t *testing.T) {
	t.Parallel()
	te := setupNoSyncMode(t)

	w := te.post(t, "/api/v1/sync", "{}")

	assert.NotEqual(t, http.StatusNotImplemented, w.Code)
	assertStatus(t, w, http.StatusOK)
}

func TestPGPushLocalNoSyncDaemonReachesConfigValidation(t *testing.T) {
	t.Parallel()
	te := setupNoSyncMode(t)

	w := te.post(t, "/api/v1/push/pg", `{"full":false}`)

	assertStatus(t, w, http.StatusBadRequest)
	assert.Contains(t, w.Body.String(), "pg push: url not configured")
}

func TestCORSPreflightRejectsBadOrigin(t *testing.T) {
	t.Parallel()
	te := setupHostOnly(t)

	// OPTIONS preflight from foreign origin should return 403.
	w := te.wrappedRequest(http.MethodOptions, "/api/v1/sessions",
		withOrigin("http://evil-site.com"))
	assertStatus(t, w, http.StatusForbidden)
}

func TestCORSBlocksMutatingWithNoOrigin(t *testing.T) {
	t.Parallel()
	te := setupHostOnly(t)

	// POST with no Origin header should be blocked (prevents
	// CSRF where browser omits Origin). Use rawRequest to
	// bypass the test wrapper that auto-sets Origin.
	w := te.rawRequest(http.MethodPost, "/api/v1/sync",
		withHost("127.0.0.1:0"))
	assertStatus(t, w, http.StatusForbidden)
}

func TestHostHeaderRejectsDNSRebinding(t *testing.T) {
	t.Parallel()
	te := setupHostOnly(t)

	// A DNS rebinding attack uses a custom domain that resolves
	// to 127.0.0.1. The Host header carries the attacker's domain.
	w := te.wrappedRequest(http.MethodGet, hostMiddlewareProbePath,
		withHost("evil.attacker.com:8080"))
	assertStatus(t, w, http.StatusForbidden)
}

func TestHostHeaderRejectionBodyIsDescriptive(t *testing.T) {
	t.Parallel()
	te := setupHostOnly(t)

	// A forwarded port produces a Host the server does not trust.
	w := te.wrappedRequest(http.MethodGet, hostMiddlewareProbePath,
		withHost("127.0.0.1:18080"))

	assertStatus(t, w, http.StatusForbidden)
	body := w.Body.String()
	// The body must name the rejected Host and point at the fix so a
	// user can self-diagnose without devtools.
	assert.Contains(t, body, "127.0.0.1:18080")
	assert.Contains(t, body, "--public-url")
}

func TestHostHeaderAllowsLegitimate(t *testing.T) {
	t.Parallel()
	te := setupHostOnly(t)

	// Requests with legitimate Host should pass.
	for _, host := range []string{
		"127.0.0.1:0",
		"localhost:0",
	} {
		w := te.wrappedRequest(http.MethodGet, hostMiddlewareProbePath,
			withHost(host), withRemoteAddr("127.0.0.1:1234"))
		if w.Code == http.StatusForbidden {
			assert.Failf(t, "test failed", "host %s should be allowed, got 403", host)
		}
	}
}

func TestHostHeaderAllowsConfiguredPublicOriginHost(t *testing.T) {
	t.Parallel()
	te := setupHostOnly(t, withPublicURL("http://viewer.example.test:8004"))

	// In the managed Caddy flow, the backend only accepts loopback
	// connections. Set RemoteAddr to loopback so authMiddleware
	// passes the request through to the host-check layer.
	w := te.wrappedRequest(http.MethodGet, hostMiddlewareProbePath,
		withHost("viewer.example.test:8004"),
		withRemoteAddr("127.0.0.1:1234"))
	assertStatus(t, w, http.StatusOK)
}

func TestHostHeaderPublicOriginsExpandTrustedHosts(t *testing.T) {
	t.Parallel()
	te := setupHostOnly(t, withPublicOrigins("http://viewer.example.test:8004"))

	w := te.wrappedRequest(http.MethodGet, hostMiddlewareProbePath,
		withHost("viewer.example.test:8004"),
		withRemoteAddr("127.0.0.1:1234"))
	// public_origins should expand the host allowlist so
	// reverse proxies forwarding the origin's Host are allowed.
	assertStatus(t, w, http.StatusOK)
}

func TestHostHeaderHTTPSPublicOriginExpandsTrustedHosts(
	t *testing.T,
) {
	te := setupHostOnly(t, withPublicOrigins(
		"https://viewer.example.test",
	))

	// Browsers omit :443 for HTTPS, so test the bare hostname
	// that a reverse proxy would forward.
	for _, host := range []string{
		"viewer.example.test",
		"viewer.example.test:443",
	} {
		t.Run(host, func(t *testing.T) {
			w := te.wrappedRequest(http.MethodGet, hostMiddlewareProbePath,
				withHost(host), withRemoteAddr("127.0.0.1:1234"))
			assertStatus(t, w, http.StatusOK)
		})
	}
}

func TestCORSAllowsConfiguredHTTPSPublicOrigin(t *testing.T) {
	t.Parallel()
	te := setupHostOnly(t, withPublicOrigins("https://viewer.example.test"))

	w := te.wrappedRequest(http.MethodOptions, "/api/v1/sync",
		withOrigin("https://viewer.example.test"))
	assertStatus(t, w, http.StatusNoContent)
}

func TestCORSAllowsLocalhost(t *testing.T) {
	t.Parallel()
	te := setupHostOnly(t)

	// localhost variant should also be allowed when bound to 127.0.0.1.
	w := te.wrappedRequest(http.MethodGet, hostMiddlewareProbePath,
		withOrigin("http://localhost:0"))
	assertStatus(t, w, http.StatusOK)

	cors := w.Header().Get("Access-Control-Allow-Origin")
	if cors != "http://localhost:0" {
		require.FailNowf(t, "test failed", "expected CORS origin http://localhost:0, got %q", cors)
	}
}

func TestHostHeaderBindAllPort80AllowsPortlessLoopback(t *testing.T) {
	for _, bindHost := range []string{"0.0.0.0", "::"} {
		t.Run(bindHost, func(t *testing.T) {
			te := setupHostOnly(t, func(c *config.Config) {
				c.Host = bindHost
				c.Port = 80
			})

			for _, host := range []string{
				"127.0.0.1:80",
				"127.0.0.1",
				"localhost:80",
				"localhost",
				"[::1]:80",
				"[::1]",
			} {
				w := te.wrappedRequest(http.MethodGet, hostMiddlewareProbePath,
					withHost(host), withRemoteAddr("127.0.0.1:1234"))
				assertStatus(t, w, http.StatusOK)
			}
		})
	}
}

func TestCORSBindAllPort80AllowsPortlessLoopbackOrigins(t *testing.T) {
	for _, bindHost := range []string{"0.0.0.0", "::"} {
		t.Run(bindHost, func(t *testing.T) {
			te := setupHostOnly(t, func(c *config.Config) {
				c.Host = bindHost
				c.Port = 80
			})

			for _, origin := range []string{
				"http://127.0.0.1:80",
				"http://127.0.0.1",
				"http://localhost:80",
				"http://localhost",
				"http://[::1]:80",
				"http://[::1]",
			} {
				w := te.wrappedRequest(http.MethodGet, hostMiddlewareProbePath,
					withOrigin(origin))
				assertStatus(t, w, http.StatusOK)

				cors := w.Header().Get("Access-Control-Allow-Origin")
				if cors != origin {
					require.FailNowf(t, "test failed",
						"origin %s: expected CORS %s, got %q",
						origin, origin, cors,
					)
				}
			}
		})
	}
}

func TestCORSBindAllPort80AllowsPortlessLANOrigin(t *testing.T) {
	lanIP := firstNonLoopbackIP(t)
	origin := "http://" + hostLiteral(lanIP)

	for _, bindHost := range []string{"0.0.0.0", "::"} {
		t.Run(bindHost, func(t *testing.T) {
			te := setupHostOnly(t, func(c *config.Config) {
				c.Host = bindHost
				c.Port = 80
			})

			w := te.wrappedRequest(http.MethodGet, hostMiddlewareProbePath,
				withOrigin(origin))
			assertStatus(t, w, http.StatusOK)

			cors := w.Header().Get("Access-Control-Allow-Origin")
			if cors != origin {
				require.FailNowf(t, "test failed", "expected CORS origin %s, got %q", origin, cors)
			}
		})
	}
}

func TestHostHeaderBindAllPort80AllowsPortlessLANIP(t *testing.T) {
	lanIP := firstNonLoopbackIP(t)
	host := hostLiteral(lanIP)

	for _, bindHost := range []string{"0.0.0.0", "::"} {
		t.Run(bindHost, func(t *testing.T) {
			te := setupHostOnly(t, func(c *config.Config) {
				c.Host = bindHost
				c.Port = 80
			})

			w := te.wrappedRequest(http.MethodGet, hostMiddlewareProbePath,
				withHost(host), withRemoteAddr(lanIP+":1234"))
			assertStatus(t, w, http.StatusOK)
		})
	}
}

func TestCORSBindAllPort80RejectsNonLocalIPOrigin(t *testing.T) {
	const origin = "http://198.51.100.10"

	for _, bindHost := range []string{"0.0.0.0", "::"} {
		t.Run(bindHost, func(t *testing.T) {
			te := setupHostOnly(t, func(c *config.Config) {
				c.Host = bindHost
				c.Port = 80
			})

			w := te.wrappedRequest(http.MethodPost, "/api/v1/sync",
				withOrigin(origin))
			assertStatus(t, w, http.StatusForbidden)
		})
	}
}

func TestHostHeaderBindAllPort80RejectsNonLocalIP(t *testing.T) {
	const host = "198.51.100.10"

	for _, bindHost := range []string{"0.0.0.0", "::"} {
		t.Run(bindHost, func(t *testing.T) {
			te := setupHostOnly(t, func(c *config.Config) {
				c.Host = bindHost
				c.Port = 80
			})

			w := te.wrappedRequest(http.MethodGet, hostMiddlewareProbePath,
				withHost(host))
			assertStatus(t, w, http.StatusForbidden)
		})
	}
}

func TestCORSBindAllInterfaces(t *testing.T) {
	for _, bindHost := range []string{"0.0.0.0", "::"} {
		t.Run(bindHost, func(t *testing.T) {
			te := setupHostOnly(t, func(c *config.Config) {
				c.Host = bindHost
			})

			// In bind-all mode, all loopback origins must be allowed
			// (including IPv6 [::1]).
			for _, origin := range []string{
				"http://127.0.0.1:0",
				"http://localhost:0",
				"http://[::1]:0",
			} {
				w := te.wrappedRequest(http.MethodGet, hostMiddlewareProbePath,
					withOrigin(origin))
				assertStatus(t, w, http.StatusOK)

				cors := w.Header().Get("Access-Control-Allow-Origin")
				if cors != origin {
					assert.Failf(t, "test failed", "origin %s: expected CORS %s, got %q", origin, origin, cors)
				}
			}
		})
	}
}

func TestCORSBindAllAllowsLANIPOrigin(t *testing.T) {
	lanIP := firstNonLoopbackIP(t)
	origin := "http://" + net.JoinHostPort(lanIP, "0")

	for _, bindHost := range []string{"0.0.0.0", "::"} {
		t.Run(bindHost, func(t *testing.T) {
			te := setupHostOnly(t, func(c *config.Config) {
				c.Host = bindHost
			})

			w := te.wrappedRequest(http.MethodGet, hostMiddlewareProbePath,
				withOrigin(origin))
			assertStatus(t, w, http.StatusOK)

			cors := w.Header().Get("Access-Control-Allow-Origin")
			if cors != origin {
				require.FailNowf(t, "test failed", "expected CORS origin %s, got %q", origin, cors)
			}
		})
	}
}

func TestHostHeaderBindAllAllowsLANIP(t *testing.T) {
	lanIP := firstNonLoopbackIP(t)
	host := net.JoinHostPort(lanIP, "0")

	for _, bindHost := range []string{"0.0.0.0", "::"} {
		t.Run(bindHost, func(t *testing.T) {
			te := setupHostOnly(t, func(c *config.Config) {
				c.Host = bindHost
			})

			w := te.wrappedRequest(http.MethodGet, hostMiddlewareProbePath,
				withHost(host), withRemoteAddr(lanIP+":1234"))
			assertStatus(t, w, http.StatusOK)
		})
	}
}

func TestCORSBindAllRejectsNonLocalIPOrigin(t *testing.T) {
	const origin = "http://198.51.100.10:0"

	for _, bindHost := range []string{"0.0.0.0", "::"} {
		t.Run(bindHost, func(t *testing.T) {
			te := setupHostOnly(t, func(c *config.Config) {
				c.Host = bindHost
			})

			w := te.wrappedRequest(http.MethodPost, "/api/v1/sync",
				withOrigin(origin))
			assertStatus(t, w, http.StatusForbidden)
		})
	}
}

func TestHostHeaderBindAllRejectsNonLocalIP(t *testing.T) {
	const host = "198.51.100.10:0"

	for _, bindHost := range []string{"0.0.0.0", "::"} {
		t.Run(bindHost, func(t *testing.T) {
			te := setupHostOnly(t, func(c *config.Config) {
				c.Host = bindHost
			})

			w := te.wrappedRequest(http.MethodGet, hostMiddlewareProbePath,
				withHost(host))
			assertStatus(t, w, http.StatusForbidden)
		})
	}
}

func TestCORSBindAllRejectsForeignOrigin(t *testing.T) {
	for _, bindHost := range []string{"0.0.0.0", "::"} {
		t.Run(bindHost, func(t *testing.T) {
			te := setupHostOnly(t, func(c *config.Config) {
				c.Host = bindHost
			})

			w := te.wrappedRequest(http.MethodPost, "/api/v1/sync",
				withOrigin("http://evil-site.com"))
			assertStatus(t, w, http.StatusForbidden)
		})
	}
}

func TestHostHeaderBindAllRejectsDNSRebinding(t *testing.T) {
	for _, bindHost := range []string{"0.0.0.0", "::"} {
		t.Run(bindHost, func(t *testing.T) {
			te := setupHostOnly(t, func(c *config.Config) {
				c.Host = bindHost
			})

			w := te.wrappedRequest(http.MethodGet, hostMiddlewareProbePath,
				withHost("evil.attacker.com:8080"))
			assertStatus(t, w, http.StatusForbidden)
		})
	}
}

func TestCORSVaryAlwaysSet(t *testing.T) {
	t.Parallel()
	te := setupHostOnly(t)

	// Vary: Origin should be set even for disallowed origins.
	w := te.wrappedRequest(http.MethodGet, hostMiddlewareProbePath,
		withOrigin("http://evil-site.com"))
	assertStatus(t, w, http.StatusOK)

	vary := w.Header().Get("Vary")
	if vary != "Origin" {
		require.FailNowf(t, "test failed", "expected Vary: Origin, got %q", vary)
	}
}

func TestCORSPreflight(t *testing.T) {
	t.Parallel()
	te := setupHostOnly(t)

	w := te.wrappedRequest(http.MethodOptions, "/api/v1/sessions",
		withOrigin("http://127.0.0.1:0"))
	assertStatus(t, w, http.StatusNoContent)
}

func TestCORSAllowMethods(t *testing.T) {
	t.Parallel()
	te := setupHostOnly(t)

	w := te.wrappedRequest(http.MethodGet, hostMiddlewareProbePath,
		withOrigin("http://127.0.0.1:0"))
	assertStatus(t, w, http.StatusOK)

	methods := w.Header().Get(
		"Access-Control-Allow-Methods",
	)
	for _, want := range []string{
		http.MethodGet, http.MethodPost, http.MethodPut,
		http.MethodPatch, http.MethodDelete, http.MethodOptions,
	} {
		if !strings.Contains(methods, want) {
			assert.Failf(t, "test failed",
				"Allow-Methods %q missing %s",
				methods, want,
			)
		}
	}
}

func TestAuthErrorIncludesCORSHeaders(t *testing.T) {
	t.Parallel()
	te := setup(t, func(c *config.Config) {
		c.Host = "0.0.0.0"
		c.RequireAuth = true
		c.AuthToken = "secret-token"
	})

	// Request with wrong token from a cross-origin remote client.
	w := te.rawRequest(http.MethodGet, "/api/v1/stats",
		withOrigin("http://192.168.1.50:8080"),
		withBearer("wrong-token"),
		withRemoteAddr("192.168.1.50:9999"))
	assertStatus(t, w, http.StatusUnauthorized)

	cors := w.Header().Get("Access-Control-Allow-Origin")
	if cors != "http://192.168.1.50:8080" {
		require.FailNowf(t, "test failed",
			"expected CORS Allow-Origin on auth error, got %q",
			cors,
		)
	}
}

func TestAuthErrorNoCORSWithoutOrigin(t *testing.T) {
	t.Parallel()
	te := setup(t, func(c *config.Config) {
		c.Host = "0.0.0.0"
		c.RequireAuth = true
		c.AuthToken = "secret-token"
	})

	// Request without Origin header should not get CORS headers.
	w := te.rawRequest(http.MethodGet, "/api/v1/stats",
		withBearer("wrong-token"),
		withRemoteAddr("192.168.1.50:9999"))
	assertStatus(t, w, http.StatusUnauthorized)

	cors := w.Header().Get("Access-Control-Allow-Origin")
	if cors != "" {
		require.FailNowf(t, "test failed",
			"expected no CORS header without Origin, got %q",
			cors,
		)
	}
}

func TestNoAuthWhenRemoteDisabled(t *testing.T) {
	t.Parallel()
	te := setup(t, func(c *config.Config) {
		c.Host = "0.0.0.0"
		// require_auth is false — auth is not enforced, so
		// non-loopback requests pass through without a token.
	})

	// Use localhost Host header to pass host-check; the point
	// of this test is that auth middleware doesn't block when
	// require_auth is off.
	w := te.rawRequest(http.MethodGet, "/api/v1/stats",
		withHost("127.0.0.1:0"),
		withRemoteAddr("192.168.1.50:9999"))

	if w.Code == http.StatusForbidden ||
		w.Code == http.StatusUnauthorized {
		require.FailNowf(t, "test failed",
			"expected no auth gate when remote disabled, got %d",
			w.Code,
		)
	}
}

func TestAuthRequiredButNoToken(t *testing.T) {
	t.Parallel()
	te := setup(t, func(c *config.Config) {
		c.Host = "0.0.0.0"
		c.RequireAuth = true
		// AuthToken intentionally left empty.
	})

	w := te.rawRequest(http.MethodGet, "/api/v1/stats",
		withHost("127.0.0.1:0"))

	if w.Code != http.StatusInternalServerError {
		require.FailNowf(t, "test failed",
			"expected 500 when auth required but no token, got %d",
			w.Code,
		)
	}
}

func TestAuthRequiredProtectsPing(t *testing.T) {
	t.Parallel()
	te := setup(t, func(c *config.Config) {
		c.RequireAuth = true
		c.AuthToken = "secret-token"
	})

	w := te.rawRequest(http.MethodGet, "/api/ping")
	assertStatus(t, w, http.StatusUnauthorized)

	w = te.rawRequest(http.MethodGet, "/api/ping",
		withBearer("secret-token"))
	assertStatus(t, w, http.StatusOK)
}

func TestAuthRequiredMatchesWholeToken(t *testing.T) {
	te := setup(t, withAuth("secret-token"))

	tests := []struct {
		name string
		path string
		opts []requestOpt
		want int
	}{
		{"exact bearer", "/api/ping", []requestOpt{withBearer("secret-token")}, http.StatusOK},
		{"wrong bearer", "/api/ping", []requestOpt{withBearer("wrong-token!")}, http.StatusUnauthorized},
		{"bearer prefix", "/api/ping", []requestOpt{withBearer("secret")}, http.StatusUnauthorized},
		{"bearer with suffix", "/api/ping", []requestOpt{withBearer("secret-token-extra")}, http.StatusUnauthorized},
		{"empty bearer", "/api/ping", []requestOpt{withHeader("Authorization", "Bearer ")}, http.StatusUnauthorized},
		{"query token off stream paths", "/api/ping?token=secret-token", nil, http.StatusUnauthorized},
		{"query token prefix on stream path", "/api/v1/events?token=secret", nil, http.StatusUnauthorized},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := te.rawRequest(http.MethodGet, tt.path, tt.opts...)
			assertStatus(t, w, tt.want)
		})
	}
}

// Serial: waits only one second for real synchronization.
func TestPingReportsStalledSyncWithoutLosingDaemonIdentity(t *testing.T) {
	t.Parallel()
	dir := tempDirWithRetryCleanup(t)
	cfg := config.Config{
		Host: "127.0.0.1", Port: 0, DataDir: dir,
		DBPath: filepath.Join(dir, "test.db"), WriteTimeout: 30 * time.Second,
	}
	database := dbtest.OpenTestDBAt(t, cfg.DBPath)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		Machine: "test", ProgressStallAfter: time.Nanosecond,
	})
	t.Cleanup(engine.Close)
	te := &testEnv{
		srv: server.New(cfg, database, engine, server.WithReplicas(postgres.Backend{}, clickhouse.Backend{})), db: database, engine: engine,
		dataDir: dir,
	}
	te.handler = wrapTestHandler(cfg, te.srv.Handler())
	type pingResponse struct {
		OK      bool `json:"ok"`
		Healthy bool `json:"healthy"`
		Sync    *struct {
			Phase     sync.Phase `json:"phase"`
			Stalled   bool       `json:"stalled"`
			StartedAt string     `json:"started_at"`
			UpdatedAt string     `json:"updated_at"`
		} `json:"sync,omitempty"`
	}

	healthy := decode[pingResponse](t, te.get(t, "/api/ping"))
	assert.True(t, healthy.OK)
	assert.True(t, healthy.Healthy)
	assert.Nil(t, healthy.Sync)

	progressSeen := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce stdlibsync.Once
	defer releaseOnce.Do(func() { close(release) })
	done := make(chan struct{})
	var once stdlibsync.Once
	go func() {
		engine.SyncAll(t.Context(), func(sync.Progress) {
			once.Do(func() { close(progressSeen) })
			<-release
		})
		close(done)
	}()
	select {
	case <-progressSeen:
	case <-time.After(time.Second):
		require.FailNow(t, "sync did not publish progress")
	}
	require.Eventually(t, func() bool {
		progress, active := engine.CurrentProgress()
		return active && progress.Stalled
	}, time.Second, time.Millisecond,
		"sync progress did not age into the stalled state")

	stalled := decode[pingResponse](t, te.get(t, "/api/ping"))
	assert.True(t, stalled.OK,
		"ping must keep proving the running daemon's identity")
	assert.False(t, stalled.Healthy)
	require.NotNil(t, stalled.Sync)
	assert.Equal(t, sync.PhaseDiscovering, stalled.Sync.Phase)
	assert.True(t, stalled.Sync.Stalled)
	assert.NotEmpty(t, stalled.Sync.StartedAt)
	assert.NotEmpty(t, stalled.Sync.UpdatedAt)

	releaseOnce.Do(func() { close(release) })
	select {
	case <-done:
	case <-time.After(time.Second):
		require.FailNow(t, "sync did not finish after progress callback returned")
	}
	finished := decode[pingResponse](t, te.get(t, "/api/ping"))
	assert.True(t, finished.Healthy)
	assert.Nil(t, finished.Sync)
}

func TestGetGithubConfig(t *testing.T) {
	t.Setenv("AGENTSVIEW_GITHUB_TOKEN", "")
	t.Setenv("PATH", t.TempDir())
	te := setup(t)

	w := te.get(t, "/api/v1/config/github")
	assertStatus(t, w, http.StatusOK)

	resp := decode[githubConfigResponse](t, w)
	if resp.Configured {
		require.FailNow(t, "expected configured=false")
	}
}

func TestExportSession(t *testing.T) {
	t.Parallel()
	te := setup(t)
	te.seedSession(t, "s1", "my-app", 3)
	te.seedMessages(t, "s1", 3)

	w := te.get(t, "/api/v1/sessions/s1/export")
	assertStatus(t, w, http.StatusOK)

	ct := w.Header().Get("Content-Type")
	if !strings.Contains(ct, "text/html") {
		require.FailNowf(t, "test failed", "expected text/html content type, got %q", ct)
	}
	cd := w.Header().Get("Content-Disposition")
	if !strings.Contains(cd, "attachment") {
		require.FailNowf(t, "test failed", "expected attachment disposition, got %q", cd)
	}
	assertBodyContains(t, w, "my-app")
}

func TestExportSession_NotFound(t *testing.T) {
	t.Parallel()
	te := setup(t)

	w := te.get(t, "/api/v1/sessions/nonexistent/export")
	assertStatus(t, w, http.StatusNotFound)
}

func TestMarkdownSessionExport(t *testing.T) {
	t.Parallel()
	te := setup(t)
	te.seedSession(t, "s1", "my-app", 3)
	te.seedMessages(t, "s1", 3)

	w := te.get(t, "/api/v1/sessions/s1/md")
	assertStatus(t, w, http.StatusOK)

	ct := w.Header().Get("Content-Type")
	if !strings.Contains(ct, "text/markdown") {
		require.FailNowf(t, "test failed", "expected text/markdown content type, got %q", ct)
	}
	cd := w.Header().Get("Content-Disposition")
	if !strings.Contains(cd, "inline") {
		require.FailNowf(t, "test failed", "expected inline disposition, got %q", cd)
	}
	assertBodyContains(t, w, "# Session: my-app")
}

func TestExportToolHeadersInHeredoc(t *testing.T) {
	t.Parallel()
	te := setup(t)
	te.seedSession(t, "s1", "my-app", 1)
	const command = "cat > config.ini <<'EOF'\n[List]\n[Find]\n[Web]\n[Web: https://example.org]\n[Undo]\nEOF"
	input, err := json.Marshal(map[string]string{"command": command})
	require.NoError(t, err)
	require.NoError(t, te.db.InsertMessages(t.Context(), []db.Message{{
		SessionID: "s1", Role: "assistant", HasToolUse: true, Content: "[Bash]\n$ " + command + "\n[Bash]\n$ npm test",
		ToolCalls: []db.ToolCall{
			{ToolUseID: "write", ToolName: "Bash", Category: "Bash", InputJSON: string(input)},
			{ToolUseID: "test", ToolName: "Bash", Category: "Bash", InputJSON: `{"command":"npm test"}`, ResultContent: "12 passed"},
		},
	}}))
	w := te.get(t, "/api/v1/sessions/s1/md")
	assertStatus(t, w, http.StatusOK)
	out := w.Body.String()
	calls := strings.Split(out, "<tool_call ")
	require.Len(t, calls, 3)
	assert.Contains(t, calls[1], "$ "+command)
	assert.Contains(t, calls[2], "$ npm test")
	assert.Contains(t, calls[2], "12 passed")
}

func TestMarkdownSessionExport_NotFound(t *testing.T) {
	t.Parallel()
	te := setup(t)

	w := te.get(t, "/api/v1/sessions/nonexistent/md")
	assertStatus(t, w, http.StatusNotFound)
}

func TestMarkdownSessionExport_InvalidDepth(t *testing.T) {
	t.Parallel()
	te := setup(t)
	te.seedSession(t, "s1", "my-app", 1)

	w := te.get(t, "/api/v1/sessions/s1/md?depth=2")
	assertStatus(t, w, http.StatusBadRequest)
}

func TestMarkdownSessionExport_DepthOneIncludesChildSessions(t *testing.T) {
	t.Parallel()
	te := setup(t)
	te.seedSession(t, "parent", "my-app", 1)
	te.seedMessages(t, "parent", 1, func(i int, m *db.Message) {
		m.Role = "assistant"
		m.Content = "[Task]\nchild work"
		m.HasToolUse = true
		m.ToolCalls = []db.ToolCall{{
			ToolName:          "Task",
			Category:          "Task",
			ToolUseID:         "toolu_child",
			InputJSON:         `{"prompt":"inspect child"}`,
			SubagentSessionID: "child-a",
		}}
	})
	te.seedSession(t, "child-a", "my-app", 1, func(s *db.Session) {
		s.ParentSessionID = new("parent")
		s.RelationshipType = "subagent"
	})
	te.seedMessages(t, "child-a", 1)

	w := te.get(t, "/api/v1/sessions/parent/md?depth=1")
	assertStatus(t, w, http.StatusOK)
	assertBodyContains(t, w, `<subagent_anchor session_id="child-a" tool_call_id="toolu_child" depth="1">`)
	assertBodyContains(t, w, `<subagent_session id="child-a" parent_session_id="parent" relationship="subagent"`)
}

func TestMarkdownSessionExport_DefaultOmitsChildSessions(t *testing.T) {
	t.Parallel()
	te := setup(t)
	te.seedSession(t, "parent", "my-app", 1)
	te.seedMessages(t, "parent", 1, func(i int, m *db.Message) {
		m.Role = "assistant"
		m.Content = "[Task]\nchild work"
		m.HasToolUse = true
		m.ToolCalls = []db.ToolCall{{
			ToolName:          "Task",
			Category:          "Task",
			ToolUseID:         "toolu_child",
			InputJSON:         `{"prompt":"inspect child"}`,
			SubagentSessionID: "child-a",
		}}
	})
	te.seedSession(t, "child-a", "my-app", 1, func(s *db.Session) {
		s.ParentSessionID = new("parent")
		s.RelationshipType = "subagent"
	})
	te.seedMessages(t, "child-a", 1)

	w := te.get(t, "/api/v1/sessions/parent/md")
	assertStatus(t, w, http.StatusOK)
	if strings.Contains(w.Body.String(), `<subagent_session id="child-a"`) {
		require.FailNowf(t, "test failed", "expected default markdown export to omit child session, got:\n%s", w.Body.String())
	}
}

func TestMarkdownSessionExport_DepthAllRecurses(t *testing.T) {
	t.Parallel()
	te := setup(t)
	te.seedSession(t, "root", "my-app", 1)
	te.seedMessages(t, "root", 1, func(i int, m *db.Message) {
		m.Role = "assistant"
		m.Content = "[Task]\nchild work"
		m.HasToolUse = true
		m.ToolCalls = []db.ToolCall{{
			ToolName:          "Task",
			Category:          "Task",
			ToolUseID:         "toolu_child",
			InputJSON:         `{"prompt":"inspect child"}`,
			SubagentSessionID: "child-a",
		}}
	})
	te.seedSession(t, "child-a", "my-app", 1, func(s *db.Session) {
		s.ParentSessionID = new("root")
		s.RelationshipType = "subagent"
	})
	te.seedMessages(t, "child-a", 1, func(i int, m *db.Message) {
		m.Role = "assistant"
		m.Content = "[Task]\ngrandchild work"
		m.HasToolUse = true
		m.ToolCalls = []db.ToolCall{{
			ToolName:          "Task",
			Category:          "Task",
			ToolUseID:         "toolu_grandchild",
			InputJSON:         `{"prompt":"inspect grandchild"}`,
			SubagentSessionID: "child-b",
		}}
	})
	te.seedSession(t, "child-b", "my-app", 1, func(s *db.Session) {
		s.ParentSessionID = new("child-a")
		s.RelationshipType = "subagent"
	})
	te.seedMessages(t, "child-b", 1)

	w := te.get(t, "/api/v1/sessions/root/md?depth=all")
	assertStatus(t, w, http.StatusOK)
	assertBodyContains(t, w, `<subagent_session id="child-a" parent_session_id="root" relationship="subagent"`)
	assertBodyContains(t, w, `<subagent_session id="child-b" parent_session_id="child-a" relationship="subagent"`)
}

func TestPublishSession_NoToken(t *testing.T) {
	t.Setenv("AGENTSVIEW_GITHUB_TOKEN", "")
	t.Setenv("PATH", t.TempDir())
	te := setup(t)
	te.seedSession(t, "s1", "my-app", 3)

	w := te.post(t, "/api/v1/sessions/s1/publish", "{}")
	assertStatus(t, w, http.StatusUnauthorized)
}

func TestGetGithubConfig_UsesGitHubCLIAuthTokenFallback(t *testing.T) {
	useGitHubCLIAuthTokenStub(t)
	te := setup(t)

	w := te.get(t, "/api/v1/config/github")

	assertStatus(t, w, http.StatusOK)
	assert.JSONEq(t, `{"configured":true}`, w.Body.String())
}

func TestGetGithubConfig_DoesNotUseGitHubCLIAuthTokenFallbackForForwardedRequest(t *testing.T) {
	useGitHubCLIAuthTokenStub(t)
	te := setup(t)

	w := te.wrappedRequest(http.MethodGet, "/api/v1/config/github",
		withHeader("X-Forwarded-For", "203.0.113.10"))

	assertStatus(t, w, http.StatusOK)
	assert.JSONEq(t, `{"configured":false}`, w.Body.String())
}

func TestGetGithubConfig_UsesSavedGitHubTokenForForwardedRequest(t *testing.T) {
	useGitHubCLIAuthTokenStub(t)
	te := setup(t)
	te.srv.SetGithubToken("saved-token")

	w := te.wrappedRequest(http.MethodGet, "/api/v1/config/github",
		withHeader("X-Forwarded-For", "203.0.113.10"))

	assertStatus(t, w, http.StatusOK)
	assert.JSONEq(t, `{"configured":true}`, w.Body.String())
}

func TestGetSettings_UsesGitHubCLIAuthTokenFallback(t *testing.T) {
	useGitHubCLIAuthTokenStub(t)
	te := setup(t)

	w := te.get(t, "/api/v1/settings")

	assertStatus(t, w, http.StatusOK)
	resp := decode[settingsConfigResponse](t, w)
	assert.True(t, resp.GithubConfigured)
}

func TestGetSettings_KeepsGitHubCLIAnswerBetweenRequests(t *testing.T) {
	useGitHubCLIAuthTokenStub(t)
	te := setup(t)
	configured := func() bool {
		w := te.get(t, "/api/v1/settings")
		assertStatus(t, w, http.StatusOK)
		return decode[settingsConfigResponse](t, w).GithubConfigured
	}
	require.True(t, configured())

	// Without gh on the PATH, only a kept answer can still be true.
	t.Setenv("PATH", t.TempDir())
	assert.True(t, configured())

	// The publish dialog asks this route, which must see the change at once.
	w := te.get(t, "/api/v1/config/github")
	assertStatus(t, w, http.StatusOK)
	assert.JSONEq(t, `{"configured":false}`, w.Body.String())
}

var proxyHeaders = []struct{ name, value string }{
	{"Via", "1.1 proxy.example"},
	{"X-Forwarded-Host", "agents.example.com"},
	{"X-Forwarded-Proto", "https"},
	{"X-Forwarded-Port", "443"},
	{"X-Forwarded-For", "192.0.2.10"},
	{"X-Forwarded-Prefix", ""},
	{"Forwarded", "for=192.0.2.10"},
	{"X-Real-IP", "192.0.2.10"},
	{"CF-Connecting-IP", "192.0.2.10"},
	{"CF-Connecting-IPv6", "2001:db8::1"},
	{"True-Client-IP", "192.0.2.10"},
	{"Tailscale-User-Login", "user-a"},
	{"Tailscale-User-Name", "User A"},
}

func TestAuthSettingsRequireDirectLoopback(t *testing.T) {
	t.Parallel()
	const token = "fixture-token"
	te := setup(t, func(c *config.Config) {
		c.RequireAuth = true
		c.AuthToken = token
		c.GithubToken = "saved-token"
	})
	const path = "/api/v1/settings"
	for _, header := range proxyHeaders {
		proxy := withHeader(header.name, header.value)
		w := te.wrappedRequest(http.MethodGet, path, withBearer(token), proxy)
		require.Equal(t, http.StatusOK, w.Code, "%s: %s", header.name, w.Body)
		assert.NotContains(t, decode[map[string]any](t, w), "auth_token", header.name)

		for _, body := range []string{`{"auth_token":"replacement"}`, `{"require_auth":false}`} {
			w := te.requestJSON(t, http.MethodPut, path, body, withBearer(token), proxy)
			require.Equal(t, http.StatusForbidden, w.Code, "%s %s: %s", header.name, body, w.Body)
			assert.NotContains(t, w.Body.String(), token, header.name)
		}
	}

	w := te.wrappedRequest(http.MethodGet, path, withBearer(token))
	assertStatus(t, w, http.StatusOK)
	settings := decode[map[string]any](t, w)
	assert.Equal(t, token, settings["auth_token"])
	assert.Equal(t, true, settings["require_auth"])

	w = te.requestJSON(t, http.MethodPut, path, `{"auth_token":"replacement","require_auth":false}`, withBearer(token))
	assertStatus(t, w, http.StatusOK)
	settings = decode[map[string]any](t, w)
	assert.Equal(t, "replacement", settings["auth_token"])
	assert.Equal(t, false, settings["require_auth"])
}

func TestSettingsChartPaletteRoundTrip(t *testing.T) {
	t.Parallel()
	te := setup(t)
	putSettings := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPut, "/api/v1/settings",
			strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", "http://127.0.0.1:0")
		w := httptest.NewRecorder()
		te.handler.ServeHTTP(w, req)
		return w
	}

	w := te.get(t, "/api/v1/settings")
	assertStatus(t, w, http.StatusOK)
	var initial struct {
		ChartPalette config.ChartPalette `json:"chart_palette"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &initial))
	assert.Equal(t, config.ChartPaletteAgentsview, initial.ChartPalette)

	w = putSettings(`{"chart_palette":"matplotlib"}`)
	assertStatus(t, w, http.StatusOK)
	var updated struct {
		ChartPalette config.ChartPalette `json:"chart_palette"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &updated))
	assert.Equal(t, config.ChartPaletteMatplotlib, updated.ChartPalette)

	var persisted struct {
		ChartPalette config.ChartPalette `toml:"chart_palette"`
	}
	_, err := toml.DecodeFile(filepath.Join(te.dataDir, "config.toml"), &persisted)
	require.NoError(t, err)
	assert.Equal(t, config.ChartPaletteMatplotlib, persisted.ChartPalette)

	w = putSettings(`{"chart_palette":"colorblind"}`)
	assertStatus(t, w, http.StatusOK)
	_, err = toml.DecodeFile(filepath.Join(te.dataDir, "config.toml"), &persisted)
	require.NoError(t, err)
	assert.Equal(t, config.ChartPaletteColorblind, persisted.ChartPalette)
}

func TestReadOnlySettingsAcceptDisplayPreferences(t *testing.T) {
	t.Parallel()
	putSettings := func(te *testEnv, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPut, "/api/v1/settings",
			strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", "http://127.0.0.1:0")
		w := httptest.NewRecorder()
		te.handler.ServeHTTP(w, req)
		return w
	}

	tests := []struct {
		name string
		body string
		want int
	}{
		{"chart palette", `{"chart_palette":"matplotlib"}`, http.StatusOK},
		{"zoom level", `{"zoom_level":125}`, http.StatusOK},
		{"disabled agents", `{"disabled_agents":["codex"]}`, http.StatusNotImplemented},
		{"tool result images", `{"tool_result_images":"drop"}`, http.StatusNotImplemented},
		{"archive content", `{"archive_content":"usage"}`, http.StatusNotImplemented},
		{"update checks", `{"disable_update_check":true}`, http.StatusNotImplemented},
		{"project folders", `{"sync_include_cwd_prefixes":[]}`, http.StatusNotImplemented},
		{"blocked categories", `{"result_content_blocked_categories":[]}`, http.StatusNotImplemented},
		{"require auth", `{"require_auth":true}`, http.StatusNotImplemented},
		{"display mixed with ingestion", `{"chart_palette":"matplotlib","disabled_agents":["codex"]}`, http.StatusNotImplemented},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			te := setupPGMode(t)
			w := putSettings(te, tt.body)
			assertStatus(t, w, tt.want)
		})
	}

	te := setupPGMode(t)
	assertStatus(t, putSettings(te, `{"chart_palette":"matplotlib"}`), http.StatusOK)
	w := te.get(t, "/api/v1/settings")
	assertStatus(t, w, http.StatusOK)
	var resp struct {
		ChartPalette config.ChartPalette `json:"chart_palette"`
		ReadOnly     bool                `json:"read_only"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.True(t, resp.ReadOnly)
	assert.Equal(t, config.ChartPaletteMatplotlib, resp.ChartPalette)

	var persisted struct {
		ChartPalette config.ChartPalette `toml:"chart_palette"`
	}
	_, err := toml.DecodeFile(filepath.Join(te.dataDir, "config.toml"), &persisted)
	require.NoError(t, err)
	assert.Equal(t, config.ChartPaletteMatplotlib, persisted.ChartPalette)
}

func TestOpenAPISettingsZoomLevels(t *testing.T) {
	t.Parallel()
	te := setup(t)
	w := te.get(t, "/api/openapi.json")
	require.Equal(t, http.StatusOK, w.Code)

	var spec struct {
		Components struct {
			Schemas map[string]struct {
				Properties map[string]jsontext.Value `json:"properties"`
			} `json:"schemas"`
		} `json:"components"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &spec))
	for _, name := range []string{"SettingsResponse", "SettingsUpdateRequest"} {
		var zoom struct {
			Type string `json:"type"`
			Enum []int  `json:"enum"`
		}
		require.NoError(t, json.Unmarshal(spec.Components.Schemas[name].Properties["zoom_level"], &zoom), name)
		assert.Equal(t, "integer", zoom.Type, name)
		assert.Equal(t, []int{67, 75, 80, 90, 100, 110, 120, 125, 130, 150, 175, 200}, zoom.Enum, name)
	}
}

func TestSettingsZoomLevelRoundTrip(t *testing.T) {
	t.Parallel()
	configured := config.ZoomLevel120
	te := setup(t, func(cfg *config.Config) { cfg.ZoomLevel = &configured })
	require.NoError(t, os.WriteFile(filepath.Join(te.dataDir, "config.toml"), []byte(
		"github_token = \"keep\"\n[proxy]\nmode = \"caddy\"\n"), 0o600))
	putSettings := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPut, "/api/v1/settings", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", "http://127.0.0.1:0")
		w := httptest.NewRecorder()
		te.handler.ServeHTTP(w, req)
		return w
	}

	w := te.get(t, "/api/v1/settings")
	assertStatus(t, w, http.StatusOK)
	assert.Contains(t, w.Body.String(), `"zoom_level":120`)

	w = putSettings(`{"zoom_level":120}`)
	assertStatus(t, w, http.StatusOK)
	var updated struct {
		ZoomLevel *config.ZoomLevel `json:"zoom_level"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &updated))
	require.NotNil(t, updated.ZoomLevel)
	assert.Equal(t, config.ZoomLevel120, *updated.ZoomLevel)

	var persisted struct {
		ZoomLevel   *config.ZoomLevel  `toml:"zoom_level"`
		GithubToken string             `toml:"github_token"`
		Proxy       config.ProxyConfig `toml:"proxy"`
	}
	_, err := toml.DecodeFile(filepath.Join(te.dataDir, "config.toml"), &persisted)
	require.NoError(t, err)
	require.NotNil(t, persisted.ZoomLevel)
	assert.Equal(t, config.ZoomLevel120, *persisted.ZoomLevel)
	assert.Equal(t, "keep", persisted.GithubToken)
	assert.Equal(t, "caddy", persisted.Proxy.Mode)

	before, err := os.ReadFile(filepath.Join(te.dataDir, "config.toml"))
	require.NoError(t, err)
	w = putSettings(`{"zoom_level":101}`)
	assertStatus(t, w, http.StatusBadRequest)
	assertBodyContains(t, w, "zoom_level")
	after, err := os.ReadFile(filepath.Join(te.dataDir, "config.toml"))
	require.NoError(t, err)
	assert.Equal(t, before, after)
}

func TestSettingsRejectInvalidChartPaletteWithoutChangingSelection(t *testing.T) {
	t.Parallel()
	te := setup(t)
	putSettings := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPut, "/api/v1/settings",
			strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", "http://127.0.0.1:0")
		w := httptest.NewRecorder()
		te.handler.ServeHTTP(w, req)
		return w
	}

	w := putSettings(`{"chart_palette":"matplotlib"}`)
	assertStatus(t, w, http.StatusOK)

	w = putSettings(`{"chart_palette":"neon"}`)
	assertStatus(t, w, http.StatusBadRequest)
	assertBodyContains(t, w, `chart_palette must be`)
	w = putSettings(`{"chart_palette":""}`)
	assertStatus(t, w, http.StatusBadRequest)
	assertBodyContains(t, w, `chart_palette must be`)

	w = te.get(t, "/api/v1/settings")
	assertStatus(t, w, http.StatusOK)
	var got struct {
		ChartPalette config.ChartPalette `json:"chart_palette"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
	assert.Equal(t, config.ChartPaletteMatplotlib, got.ChartPalette)
}

func TestSettingsToolResultImagesRoundTrip(t *testing.T) {
	te := setup(t)
	// Point the loader at the same data dir the handler writes, so the
	// assertions below exercise config.LoadMinimal rather than re-parsing the
	// stored string themselves.
	t.Setenv("AGENTSVIEW_DATA_DIR", te.dataDir)
	loadedPolicy := func(t *testing.T) config.ToolResultImages {
		t.Helper()
		cfg, err := config.LoadMinimal()
		require.NoError(t, err)
		return cfg.ToolResultImages
	}
	putSettings := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPut, "/api/v1/settings",
			strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", "http://127.0.0.1:0")
		w := httptest.NewRecorder()
		te.handler.ServeHTTP(w, req)
		return w
	}

	w := te.get(t, "/api/v1/settings")
	assertStatus(t, w, http.StatusOK)
	var initial struct {
		ToolResultImages string `json:"tool_result_images"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &initial))
	assert.Equal(t, "keep", initial.ToolResultImages)

	w = putSettings(`{"tool_result_images":"drop"}`)
	assertStatus(t, w, http.StatusOK)
	assert.Equal(t, config.ToolResultImagesDrop, loadedPolicy(t))
	w = putSettings(`{"tool_result_images":"offload"}`)
	assertStatus(t, w, http.StatusOK)
	var updated struct {
		ToolResultImages string `json:"tool_result_images"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &updated))
	assert.Equal(t, "offload", updated.ToolResultImages)

	var persisted struct {
		ToolResultImages string `toml:"tool_result_images"`
	}
	_, err := toml.DecodeFile(filepath.Join(te.dataDir, "config.toml"), &persisted)
	require.NoError(t, err)
	assert.Equal(t, "offload", persisted.ToolResultImages)
	assert.Equal(t, config.ToolResultImagesOffload, loadedPolicy(t))

	w = putSettings(`{"tool_result_images":"keep"}`)
	assertStatus(t, w, http.StatusOK)
	var restored struct {
		ToolResultImages string `json:"tool_result_images"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &restored))
	assert.Equal(t, "keep", restored.ToolResultImages)

	_, err = toml.DecodeFile(filepath.Join(te.dataDir, "config.toml"), &persisted)
	require.NoError(t, err)
	assert.Equal(t, "keep", persisted.ToolResultImages)
	assert.Equal(t, config.ToolResultImagesKeep, loadedPolicy(t))
}

func TestSettingsRestartRequired(t *testing.T) {
	te := setup(t)
	check := func(want bool) {
		t.Helper()
		w := te.get(t, "/api/v1/settings")
		assertStatus(t, w, http.StatusOK)
		var body struct {
			RestartRequired bool `json:"restart_required"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
		assert.Equal(t, want, body.RestartRequired)
	}
	put := func(policy string) {
		t.Helper()
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPut, "/api/v1/settings", strings.NewReader(`{"tool_result_images":"`+policy+`"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", "http://127.0.0.1:0")
		w := httptest.NewRecorder()
		te.handler.ServeHTTP(w, req)
		assertStatus(t, w, http.StatusOK)
	}
	check(false)
	put("drop")
	check(true)
	te.db.SetToolResultImages(config.ToolResultImagesDrop)
	check(false)
	put("keep")
	check(true)
	te.db.SetToolResultImages(config.ToolResultImagesKeep)
	check(false)
	initial := decode[map[string]any](t, te.get(t, "/api/v1/settings"))
	restoreBody, err := json.Marshal(map[string]any{"archive_content": initial["archive_content"], "sync_include_cwd_prefixes": initial["sync_include_cwd_prefixes"], "result_content_blocked_categories": initial["result_content_blocked_categories"]})
	require.NoError(t, err)
	folder := filepath.Join(t.TempDir(), "project")
	folderBody, err := json.Marshal(map[string]any{"sync_include_cwd_prefixes": []string{folder}})
	require.NoError(t, err)
	for _, body := range []string{`{"archive_content":"usage"}`, string(folderBody), `{"result_content_blocked_categories":["Bash"]}`} {
		assertStatus(t, te.put(t, "/api/v1/settings", body), http.StatusOK)
		check(true)
		// Each case starts from the running defaults.
		assertStatus(t, te.put(t, "/api/v1/settings", string(restoreBody)), http.StatusOK)
		check(false)
	}
	type privacySettings struct {
		ArchiveContent                 string   `json:"archive_content"`
		SyncIncludeCwdPrefixes         []string `json:"sync_include_cwd_prefixes"`
		ResultContentBlockedCategories []string `json:"result_content_blocked_categories"`
	}
	initialPrivacy := decode[privacySettings](t, te.get(t, "/api/v1/settings"))
	assert.Equal(t, "full", initialPrivacy.ArchiveContent)
	privacyFolder := filepath.Join(t.TempDir(), "project")
	body, err := json.Marshal(map[string]any{"archive_content": "transcripts", "sync_include_cwd_prefixes": []string{privacyFolder}, "result_content_blocked_categories": []string{}})
	require.NoError(t, err)
	w := te.put(t, "/api/v1/settings", string(body))
	assertStatus(t, w, http.StatusOK)
	updated := decode[privacySettings](t, w)
	assert.Equal(t, "transcripts", updated.ArchiveContent)
	assert.Equal(t, []string{privacyFolder}, updated.SyncIncludeCwdPrefixes)
	assert.Equal(t, []string{}, updated.ResultContentBlockedCategories)
	assertStatus(t, te.put(t, "/api/v1/settings", `{"sync_include_cwd_prefixes":["relative"]}`), http.StatusBadRequest)
	assertStatus(t, te.put(t, "/api/v1/settings", `{"sync_include_cwd_prefixes":[""]}`), http.StatusBadRequest)
	t.Run("reordered project folders", func(t *testing.T) {
		root := t.TempDir()
		first, second := filepath.Join(root, "first"), filepath.Join(root, "second")
		te := setup(t, func(cfg *config.Config) {
			cfg.SyncIncludeCwdPrefixes = []string{first, second, first}
		})
		body, err := json.Marshal(map[string]any{"sync_include_cwd_prefixes": []string{second, first}})
		require.NoError(t, err)
		w := te.put(t, "/api/v1/settings", string(body))
		assertStatus(t, w, http.StatusOK)
		assert.Equal(t, false, decode[map[string]any](t, w)["restart_required"])
	})
}

func TestSettingsInsightDefaultAgent(t *testing.T) {
	t.Parallel()
	readDefaultAgent := func(t *testing.T, te *testEnv) string {
		t.Helper()
		w := te.get(t, "/api/v1/settings")
		assertStatus(t, w, http.StatusOK)
		var body struct {
			InsightDefaultAgent string `json:"insight_default_agent"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
		return body.InsightDefaultAgent
	}

	assert.Equal(t, "claude", readDefaultAgent(t, setup(t)))

	configured := setup(t, func(c *config.Config) {
		c.Insights.DefaultAgent = "codex"
	})
	assert.Equal(t, "codex", readDefaultAgent(t, configured))
}

func TestSettingsRejectsOutOfEnumToolResultImages(t *testing.T) {
	t.Parallel()
	te := setup(t)
	putSettings := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPut, "/api/v1/settings",
			strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", "http://127.0.0.1:0")
		w := httptest.NewRecorder()
		te.handler.ServeHTTP(w, req)
		return w
	}

	// Establish a known prior state.
	w := putSettings(`{"tool_result_images":"drop"}`)
	assertStatus(t, w, http.StatusOK)

	w = putSettings(`{"tool_result_images":"strip"}`)
	assertStatus(t, w, http.StatusBadRequest)

	w = putSettings(`{"tool_result_images":""}`)
	assertStatus(t, w, http.StatusBadRequest)

	// Stored selection must be unchanged.
	var persisted struct {
		ToolResultImages string `toml:"tool_result_images"`
	}
	_, err := toml.DecodeFile(filepath.Join(te.dataDir, "config.toml"), &persisted)
	require.NoError(t, err)
	assert.Equal(t, "drop", persisted.ToolResultImages)
}

func TestSettingsToolResultImagesRejectionPreservesSiblingKeys(t *testing.T) {
	t.Parallel()
	te := setup(t)
	putSettings := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPut, "/api/v1/settings",
			strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", "http://127.0.0.1:0")
		w := httptest.NewRecorder()
		te.handler.ServeHTTP(w, req)
		return w
	}

	// Establish initial state.
	w := putSettings(`{"chart_palette":"matplotlib"}`)
	assertStatus(t, w, http.StatusOK)

	// A body with a valid palette change and an invalid policy:
	// Huma rejects the whole request before the handler runs.
	w = putSettings(`{"chart_palette":"agentsview","tool_result_images":"strip"}`)
	assertStatus(t, w, http.StatusBadRequest)

	// Neither key must have changed.
	w = te.get(t, "/api/v1/settings")
	assertStatus(t, w, http.StatusOK)
	var got struct {
		ChartPalette     string `json:"chart_palette"`
		ToolResultImages string `json:"tool_result_images"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
	assert.Equal(t, "matplotlib", got.ChartPalette)
	assert.Equal(t, "keep", got.ToolResultImages)
}

func TestSettingsToolResultImagesReadOnlyBackend(t *testing.T) {
	t.Parallel()
	te := setupPGMode(t)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPut, "/api/v1/settings",
		strings.NewReader(`{"tool_result_images":"drop"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "http://127.0.0.1:0")
	w := httptest.NewRecorder()
	te.handler.ServeHTTP(w, req)
	assertStatus(t, w, http.StatusNotImplemented)

	_, err := os.Stat(filepath.Join(te.dataDir, "config.toml"))
	assert.True(t, os.IsNotExist(err), "config.toml must not be written by a read-only backend")
}

func TestSettingsDisabledProvidersRoundTrip(t *testing.T) {
	t.Parallel()
	geminiDir := filepath.Join(t.TempDir(), "gemini")
	te := setup(t, func(cfg *config.Config) {
		cfg.AgentDirs = map[parser.AgentType][]string{
			parser.AgentClaude: {"/sessions/claude"},
			parser.AgentGemini: {geminiDir},
		}
	})
	put := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPut, "/api/v1/settings",
			strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		te.handler.ServeHTTP(w, req)
		return w
	}

	w := put(`{"disabled_agents":["gemini","claude","gemini"]}`)
	assertStatus(t, w, http.StatusOK)
	type sessionProvider struct {
		ID                 parser.AgentType `json:"id"`
		DisplayName        string           `json:"display_name"`
		Dirs               []string         `json:"dirs"`
		PostAnswerToolWork bool             `json:"post_answer_tool_work"`
	}
	var got struct {
		SessionProviders []sessionProvider  `json:"session_providers"`
		DisabledAgents   []parser.AgentType `json:"disabled_agents"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
	assert.Equal(t, []parser.AgentType{parser.AgentClaude, parser.AgentGemini},
		got.DisabledAgents,
	)
	require.NotEmpty(t, got.SessionProviders)
	assert.Equal(t, parser.AgentClaude, got.SessionProviders[0].ID)
	assert.Equal(t, "Claude Code", got.SessionProviders[0].DisplayName)
	assert.Equal(t, []string{"/sessions/claude"}, got.SessionProviders[0].Dirs)
	assert.False(t, got.SessionProviders[0].PostAnswerToolWork)
	codexIndex := slices.IndexFunc(got.SessionProviders,
		func(provider sessionProvider) bool {
			return provider.ID == parser.AgentCodex
		})
	require.NotEqual(t, -1, codexIndex)
	assert.True(t, got.SessionProviders[codexIndex].PostAnswerToolWork)
	geminiIndex := slices.IndexFunc(got.SessionProviders,
		func(provider sessionProvider) bool {
			return provider.ID == parser.AgentGemini
		})
	require.NotEqual(t, -1, geminiIndex)
	gemini := got.SessionProviders[geminiIndex]
	assert.Equal(t, "Gemini", gemini.DisplayName)
	assert.Equal(t, []string{geminiDir}, gemini.Dirs)

	var persisted struct {
		DisabledAgents []parser.AgentType `toml:"disabled_agents"`
	}
	_, err := toml.DecodeFile(filepath.Join(te.dataDir, "config.toml"), &persisted)
	require.NoError(t, err)
	assert.Equal(t, got.DisabledAgents, persisted.DisabledAgents)
}

func TestSettingsDisabledProvidersDefaultToEmptyArray(t *testing.T) {
	t.Parallel()
	te := setup(t)

	w := te.get(t, "/api/v1/settings")
	assertStatus(t, w, http.StatusOK)
	var got struct {
		DisabledAgents jsontext.Value `json:"disabled_agents"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
	assert.JSONEq(t, `[]`, string(got.DisabledAgents))
}

func TestSettingsReportsFoundProviderDirs(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	claudeDir := filepath.Join(root, "claude")
	require.NoError(t, os.Mkdir(claudeDir, 0o755))
	missing := filepath.Join(root, "missing")
	// A plain file is not a Claude root, while Hermes accepts its database
	// file as a root.
	notes := filepath.Join(root, "notes.txt")
	require.NoError(t, os.WriteFile(notes, []byte("x"), 0o600))
	hermesDB := filepath.Join(root, "state.db")
	require.NoError(t, os.WriteFile(hermesDB, []byte("x"), 0o600))
	unreadable := filepath.Join(root, "codex")
	require.NoError(t, os.Mkdir(unreadable, 0o755))
	codexWant := []string{unreadable}
	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		require.NoError(t, os.Chmod(unreadable, 0))
		t.Cleanup(func() { _ = os.Chmod(unreadable, 0o755) })
		codexWant = []string{}
	}
	te := setup(t, func(cfg *config.Config) {
		cfg.AgentDirs = map[parser.AgentType][]string{
			parser.AgentClaude: {missing, notes, claudeDir},
			parser.AgentCodex:  {unreadable},
			parser.AgentGemini: {"s3://bucket/gemini"},
			parser.AgentHermes: {hermesDB},
		}
	})

	w := te.get(t, "/api/v1/settings")
	assertStatus(t, w, http.StatusOK)
	var got struct {
		SessionProviders []struct {
			ID        parser.AgentType `json:"id"`
			FoundDirs []string         `json:"found_dirs"`
		} `json:"session_providers"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
	found := map[parser.AgentType][]string{}
	for _, provider := range got.SessionProviders {
		found[provider.ID] = provider.FoundDirs
	}
	assert.Equal(t, []string{claudeDir}, found[parser.AgentClaude])
	assert.Equal(t, codexWant, found[parser.AgentCodex])
	assert.Equal(t, []string{}, found[parser.AgentGemini])
	assert.Equal(t, []string{hermesDB}, found[parser.AgentHermes])
}

func TestSettingsRejectInvalidDisabledProviderWithoutMutation(t *testing.T) {
	t.Parallel()
	te := setup(t)
	put := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPut, "/api/v1/settings",
			strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		te.handler.ServeHTTP(w, req)
		return w
	}

	assertStatus(t, put(`{"disabled_agents":["gemini"]}`), http.StatusOK)
	w := put(`{"disabled_agents":["nope"]}`)
	assertStatus(t, w, http.StatusBadRequest)
	assertBodyContains(t, w, "unknown session provider")

	w = te.get(t, "/api/v1/settings")
	assertStatus(t, w, http.StatusOK)
	var got struct {
		DisabledAgents []parser.AgentType `json:"disabled_agents"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
	assert.Equal(t, []parser.AgentType{parser.AgentGemini}, got.DisabledAgents)
}

func TestSettingsDisabledProvidersRemainLockedInPGMode(t *testing.T) {
	t.Parallel()
	te := setupPGMode(t)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPut, "/api/v1/settings",
		strings.NewReader(`{"disabled_agents":["gemini"]}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	te.handler.ServeHTTP(w, req)

	assertStatus(t, w, http.StatusNotImplemented)
	assertBodyContains(t, w, "settings cannot be modified")
}

func TestSettingsRemainLockedInPGMode(t *testing.T) {
	t.Parallel()
	te := setupPGMode(t)
	te.srv.SetGithubToken("settings-test-token")

	w := te.get(t, "/api/v1/settings")
	assertStatus(t, w, http.StatusOK)
	type readOnlySettingsResponse struct {
		ReadOnly bool `json:"read_only"`
	}
	resp := decode[readOnlySettingsResponse](t, w)
	assert.True(t, resp.ReadOnly)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPut, "/api/v1/settings",
		strings.NewReader(`{"disabled_agents":["codex"]}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "http://127.0.0.1:0")
	w = httptest.NewRecorder()
	te.handler.ServeHTTP(w, req)
	assertStatus(t, w, http.StatusNotImplemented)
	assertBodyContains(t, w, "settings cannot be modified")
}

func TestSettingsRemainWritableInLocalNoSyncMode(t *testing.T) {
	t.Parallel()
	te := setupNoSyncMode(t)
	te.srv.SetGithubToken("settings-test-token")

	w := te.get(t, "/api/v1/settings")
	assertStatus(t, w, http.StatusOK)
	type readOnlySettingsResponse struct {
		ReadOnly bool `json:"read_only"`
	}
	resp := decode[readOnlySettingsResponse](t, w)
	assert.False(t, resp.ReadOnly)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPut, "/api/v1/settings",
		strings.NewReader(`{"require_auth":true}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "http://127.0.0.1:0")
	w = httptest.NewRecorder()
	te.handler.ServeHTTP(w, req)
	assertStatus(t, w, http.StatusOK)

	resp = decode[readOnlySettingsResponse](t, w)
	assert.False(t, resp.ReadOnly)
}

func TestSettingsRejectDisablingAuthForSessionPushReceiver(t *testing.T) {
	te := setup(t, func(c *config.Config) {
		c.AcceptSessionPush = true
		c.RequireAuth = true
		c.AuthToken = "fixture-token"
	})
	t.Setenv("AGENTSVIEW_DATA_DIR", te.dataDir)
	path := filepath.Join(te.dataDir, "config.toml")
	require.NoError(t, os.WriteFile(path, []byte("accept_session_push = true\nrequire_auth = true\nauth_token = \"fixture-token\"\n"), 0o600))
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPut, "/api/v1/settings", strings.NewReader(`{"require_auth":false}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "http://127.0.0.1:0")
	req.Header.Set("Authorization", "Bearer fixture-token")
	w := httptest.NewRecorder()
	te.handler.ServeHTTP(w, req)
	assertStatus(t, w, http.StatusBadRequest)
	assertBodyContains(t, w, "accept_session_push")
	assertBodyContains(t, w, "restart the daemon")
	reloaded, err := config.Load(nil)
	require.NoError(t, err)
	assert.True(t, reloaded.RequireAuth)
	assert.True(t, reloaded.AcceptSessionPush)
}

func TestPublishSession_DoesNotUseGitHubCLIAuthTokenFallbackForForwardedRequest(t *testing.T) {
	useGitHubCLIAuthTokenStub(t)
	te := setup(t)
	te.seedSession(t, "s1", "my-app", 3)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/sessions/s1/publish",
		strings.NewReader("{}"))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "http://127.0.0.1:0")
	req.Header.Set("X-Forwarded-For", "203.0.113.10")
	w := httptest.NewRecorder()
	te.handler.ServeHTTP(w, req)

	assertStatus(t, w, http.StatusUnauthorized)
}

func useGitHubCLIAuthTokenStub(t *testing.T) {
	t.Helper()
	t.Setenv("AGENTSVIEW_GITHUB_TOKEN", "")
	binDir := t.TempDir()
	if runtime.GOOS == "windows" {
		ghPath := filepath.Join(binDir, "gh.cmd")
		require.NoError(t, os.WriteFile(ghPath, []byte(`@echo off
if "%1"=="auth" if "%2"=="token" if "%4"=="github.com" (
  echo gh-token-from-cli
  exit /b 0
)
exit /b 1
`), 0o644))
		t.Setenv("PATH", binDir)
		return
	}
	ghPath := filepath.Join(binDir, "gh")
	require.NoError(t, os.WriteFile(ghPath, []byte(`#!/bin/sh
if [ "$*" = "auth token --hostname github.com" ]; then
  printf 'gh-token-from-cli\n'
  exit 0
fi
exit 1
`), 0o755))
	t.Setenv("PATH", binDir)
}

func TestSetGithubConfig_InvalidInput(t *testing.T) {
	te := setup(t)

	tests := []struct {
		name string
		body string
	}{
		{"EmptyToken", `{"token": ""}`},
		{"InvalidJSON", `{bad json`},
		{"WhitespaceToken", `{"token": "   "}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := te.post(t, "/api/v1/config/github", tt.body)
			assertStatus(t, w, http.StatusBadRequest)
		})
	}
}

func TestPublishSession_NotFound(t *testing.T) {
	t.Parallel()
	te := setup(t)
	te.srv.SetGithubToken("fake-token")

	w := te.post(t,
		"/api/v1/sessions/nonexistent/publish", "{}")
	assertStatus(t, w, http.StatusNotFound)
}

func TestExportSession_HTMLContent(t *testing.T) {
	t.Parallel()
	te := setup(t)
	te.seedSession(t, "s1", "my-app", 3)
	te.seedMessages(t, "s1", 3)

	w := te.get(t, "/api/v1/sessions/s1/export")
	assertStatus(t, w, http.StatusOK)

	body := w.Body.String()
	for _, want := range []string{
		"<!DOCTYPE html>",
		"<header>",
		"<main>",
		"message-content",
		"message-role",
		"Agent Session",
	} {
		if !strings.Contains(body, want) {
			assert.Failf(t, "test failed",
				"expected to contain %q, got:\n%s",
				want, body,
			)
		}
	}
}

func TestUploadSessionVariants(t *testing.T) {
	te := setup(t)

	t.Run("stores token metadata", func(t *testing.T) {
		assistantWithUsage, err := json.Marshal(map[string]any{
			"type":      "assistant",
			"timestamp": tsEarlyS5,
			"message": map[string]any{
				"model": "claude-sonnet-4-20250514",
				"usage": map[string]any{
					"input_tokens":                100,
					"cache_creation_input_tokens": 200,
					"cache_read_input_tokens":     200,
					"output_tokens":               200,
				},
				"content": []map[string]any{
					{"type": "text", "text": "Hi!"},
				},
			},
		})
		if err != nil {
			require.FailNowf(t, "test failed", "marshal assistant fixture: %v", err)
		}

		content := testjsonl.NewSessionBuilder().
			AddClaudeUser(tsEarly, "Hello upload").
			AddRaw(string(assistantWithUsage)).
			String()

		w := te.upload(t, "upload-test.jsonl", content,
			"project=myproj&machine=remote")
		assertStatus(t, w, http.StatusOK)

		resp := decode[uploadResponse](t, w)
		if resp.SessionID != "upload-test" {
			assert.Failf(t, "test failed", "session_id = %v", resp.SessionID)
		}
		if resp.Project != "myproj" {
			assert.Failf(t, "test failed", "project = %v", resp.Project)
		}
		if resp.Machine != "remote" {
			assert.Failf(t, "test failed", "machine = %v", resp.Machine)
		}
		if resp.Messages != 2 {
			assert.Failf(t, "test failed", "messages = %v", resp.Messages)
		}

		sess, err := te.db.GetSession(t.Context(), "upload-test")
		if err != nil {
			require.FailNowf(t, "test failed", "GetSession: %v", err)
		}
		if sess == nil {
			require.FailNow(t, "session not found in DB")
			return
		}
		if sess.Project != "myproj" {
			assert.Failf(t, "test failed", "stored project = %q", sess.Project)
		}
		if !sess.HasTotalOutputTokens {
			assert.Fail(t, "stored HasTotalOutputTokens = false, want true")
		}
		if !sess.HasPeakContextTokens {
			assert.Fail(t, "stored HasPeakContextTokens = false, want true")
		}
		if sess.TotalOutputTokens != 200 {
			assert.Failf(t, "test failed", "stored TotalOutputTokens = %d, want 200",
				sess.TotalOutputTokens)
		}
		if sess.PeakContextTokens != 500 {
			assert.Failf(t, "test failed", "stored PeakContextTokens = %d, want 500",
				sess.PeakContextTokens)
		}

		msgs, err := te.db.GetMessages(t.Context(), "upload-test", 0, 10, true)
		if err != nil {
			require.FailNowf(t, "test failed", "GetMessages: %v", err)
		}
		if len(msgs) != 2 {
			require.FailNowf(t, "test failed", "message count = %d, want 2", len(msgs))
		}
		if !msgs[1].HasContextTokens {
			assert.Fail(t, "assistant HasContextTokens = false, want true")
		}
		if !msgs[1].HasOutputTokens {
			assert.Fail(t, "assistant HasOutputTokens = false, want true")
		}
		if msgs[1].OutputTokens != 200 {
			assert.Failf(t, "test failed", "assistant OutputTokens = %d, want 200", msgs[1].OutputTokens)
		}
		if msgs[1].ContextTokens != 500 {
			assert.Failf(t, "test failed", "assistant ContextTokens = %d, want 500", msgs[1].ContextTokens)
		}
	})

	t.Run("sanitizes parsed rows", func(t *testing.T) {
		rawInput := db.MaxPlausibleTokens + 200
		rawOutput := db.MaxPlausibleTokens + 100
		longModel := strings.Repeat("m", 160)
		assistantWithBadUsage, err := json.Marshal(map[string]any{
			"type":      "assistant",
			"timestamp": tsEarlyS5,
			"message": map[string]any{
				"model": longModel,
				"usage": map[string]any{
					"input_tokens":  rawInput,
					"output_tokens": rawOutput,
				},
				"content": []map[string]any{
					{"type": "text", "text": "Hi!"},
				},
			},
		})
		require.NoError(t, err)

		content := testjsonl.NewSessionBuilder().
			AddClaudeUser(tsEarly, "Hello \x1b[31mupload\x07").
			AddRaw(string(assistantWithBadUsage)).
			String()

		w := te.upload(t, "upload-sanitize.jsonl", content,
			"project=myproj&machine=remote")
		assertStatus(t, w, http.StatusOK)

		msgs, err := te.db.GetMessages(
			t.Context(), "upload-sanitize", 0, 10, true,
		)
		require.NoError(t, err)
		require.Len(t, msgs, 2)
		assert.Equal(t, "Hello [31mupload", msgs[0].Content)
		assert.Equal(t, len("Hello [31mupload"), msgs[0].ContentLength)
		assert.Len(t, msgs[1].Model, 128)
		assert.Equal(t, db.MaxPlausibleTokens, msgs[1].ContextTokens)
		assert.Equal(t, db.MaxPlausibleTokens, msgs[1].OutputTokens)

		sess, err := te.db.GetSession(t.Context(), "upload-sanitize")
		require.NoError(t, err)
		require.NotNil(t, sess)
		assert.Equal(t, db.MaxPlausibleTokens, sess.TotalOutputTokens)
		assert.Equal(t, db.MaxPlausibleTokens, sess.PeakContextTokens)
	})

	t.Run("infers relationship type", func(t *testing.T) {
		// Build a session whose first entry has a different sessionId,
		// making it a child session. The filename starts with "agent-"
		// so it should be inferred as a subagent.
		content := testjsonl.NewSessionBuilder().
			AddClaudeUserWithSessionID(
				tsEarly, "Run task", "parent-session",
			).
			AddClaudeAssistant(tsEarlyS5, "Done.").
			String()

		w := te.upload(t, "agent-task42.jsonl", content,
			"project=myproj&machine=remote")
		assertStatus(t, w, http.StatusOK)

		sess, err := te.db.GetSession(
			t.Context(), "agent-task42",
		)
		if err != nil {
			require.FailNowf(t, "test failed", "GetSession: %v", err)
		}
		if sess == nil {
			require.FailNow(t, "session not found in DB")
			return
		}
		if sess.RelationshipType != "subagent" {
			assert.Failf(t, "test failed",
				"RelationshipType = %q, want %q",
				sess.RelationshipType, "subagent",
			)
		}
	})
}

func TestUploadSession_Errors(t *testing.T) {
	te := setup(t)

	content := claudeTranscriptWithMessageCount(1)
	tests := []struct {
		name     string
		filename string
		query    string
	}{
		{
			"InvalidExtension",
			"bad.txt", "project=myproj",
		},
		{
			"MissingProject",
			"test.jsonl", "",
		},
		{
			"TraversalProject",
			"test.jsonl", "project=../../../etc",
		},
		{
			"TraversalFilename",
			"..secret.jsonl", "project=safe",
		},
		{
			"DotPrefixProject",
			"test.jsonl", "project=.hidden",
		},
		{
			"DotPrefixFilename",
			".hidden.jsonl", "project=safe",
		},
		{
			"SlashInProject",
			"test.jsonl", "project=foo/bar",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := te.upload(t,
				tt.filename, content, tt.query)
			assertStatus(t, w, http.StatusBadRequest)
		})
	}
}

func TestUploadSession_ExcludedOrTrashedConflict(t *testing.T) {
	tests := []struct {
		name  string
		setup func(t *testing.T, te *testEnv, id string)
	}{
		{
			name: "excluded",
			setup: func(t *testing.T, te *testEnv, id string) {
				t.Helper()
				require.NoError(t, te.db.UpsertSession(t.Context(), db.Session{
					ID: id, Project: "myproj", Machine: "remote", Agent: "claude",
				}), "seed session")
				require.NoError(t, te.db.DeleteSession(t.Context(), id), "DeleteSession")
			},
		},
		{
			name: "trashed",
			setup: func(t *testing.T, te *testEnv, id string) {
				t.Helper()
				require.NoError(t, te.db.UpsertSession(t.Context(), db.Session{
					ID: id, Project: "myproj", Machine: "remote", Agent: "claude",
				}), "seed session")
				require.NoError(t, te.db.SoftDeleteSession(t.Context(), id), "SoftDeleteSession")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			te := setup(t)
			const id = "upload-conflict"
			tt.setup(t, te, id)

			content := testjsonl.NewSessionBuilder().
				AddClaudeUser(tsEarly, "Hello upload").
				AddClaudeAssistant(tsEarlyS5, "Done.").
				String()
			w := te.upload(t, id+".jsonl", content, "project=myproj&machine=remote")
			assertStatus(t, w, http.StatusConflict)
			assertErrorResponse(t, w, "session upload rejected: session is excluded or trashed")
			destPath := filepath.Join(
				te.dataDir, "uploads", "myproj", id+".jsonl",
			)
			if _, err := os.Stat(destPath); !errors.Is(err, os.ErrNotExist) {
				require.FailNowf(t, "test failed", "rejected upload file exists at %s: %v", destPath, err)
			}
		})
	}
}

func TestUploadSession_KeepsSessionFromAnotherSource(t *testing.T) {
	t.Parallel()
	te := setup(t)
	assetsDir := filepath.Join(te.dataDir, "assets")
	te.db.SetAssetsDir(assetsDir)
	local := filepath.Join(te.dataDir, "agent", "local-session.jsonl")
	image := testjsonl.SolidPNGBase64(2, 2, color.RGBA{G: 150, A: 255})
	transcript := `{"type":"user","uuid":"u1","timestamp":"2026-01-02T03:04:05Z","message":{"role":"user","content":[{"type":"text","text":"look"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + image + `"}}]}}` + "\n"
	for id, path := range map[string]*string{"local-session": &local, "imported-session": nil} {
		te.seedSession(t, id, "local-project", 1, func(s *db.Session) { s.Agent, s.FilePath = "claude", path })
		te.seedMessages(t, id, 1)

		w := te.upload(t, id+".jsonl", transcript, "project=myproj&machine=remote")

		assertStatus(t, w, http.StatusConflict)
		saved, _ := os.ReadDir(assetsDir)
		assert.Empty(t, saved)
		assertBodyContains(t, w, id+" is in the archive already")
		session, err := te.db.GetSession(t.Context(), id)
		require.NoError(t, err)
		assert.Equal(t, "local-project", session.Project)
		messages, err := te.db.GetAllMessages(t.Context(), id)
		require.NoError(t, err)
		assert.Len(t, messages, 1)
		assert.NoFileExists(t, filepath.Join(te.dataDir, "uploads", "myproj", id+".jsonl"))
	}

	assertStatus(t, te.upload(t, "new-session.jsonl", transcript, "project=myproj&machine=remote"), http.StatusOK)
	saved, err := os.ReadDir(assetsDir)
	require.NoError(t, err)
	assert.NotEmpty(t, saved, "an accepted upload saves the image")
}

func TestUploadSession_RejectsShorterReplacementWithoutConsent(t *testing.T) {
	t.Parallel()
	te := setup(t)
	const sessionID = "upload-shorter"
	query := "project=myproj&machine=remote"
	longTranscript := claudeTranscriptWithMessageCount(96)
	shortTranscript := claudeTranscriptWithMessageCount(24)

	w := te.upload(t, sessionID+".jsonl", longTranscript, query)
	assertStatus(t, w, http.StatusOK)
	destPath := filepath.Join(
		te.dataDir, "uploads", "myproj", sessionID+".jsonl",
	)
	requireSessionMessages := func(want int) {
		t.Helper()
		messages, err := te.db.GetAllMessages(t.Context(), sessionID)
		require.NoError(t, err)
		require.Len(t, messages, want)
	}
	requireArchive := func(want string) {
		t.Helper()
		content, err := os.ReadFile(destPath)
		require.NoError(t, err)
		require.Equal(t, want, string(content))
	}
	requireSessionMessages(96)
	requireArchive(longTranscript)

	w = te.upload(t, sessionID+".jsonl", shortTranscript, query)
	assertStatus(t, w, http.StatusConflict)
	assertErrorResponse(t, w,
		"session upload rejected: session upload-shorter has 96 messages, upload has 24; retry with allow_shorter=true")
	requireSessionMessages(96)
	requireArchive(longTranscript)

	events, unsubscribe := te.broadcaster.Subscribe()
	defer unsubscribe()
	w = te.upload(t, sessionID+".jsonl", shortTranscript,
		query+"&allow_shorter=true")
	assertStatus(t, w, http.StatusOK)
	select {
	case event := <-events:
		assert.Equal(t, "sessions", event.Scope)
	default:
		require.FailNow(t, "shorter replacement did not broadcast sessions")
	}
	requireSessionMessages(24)
	requireArchive(shortTranscript)
}

func TestUploadSession_MultiSessionConflictDoesNotPartiallyWrite(t *testing.T) {
	t.Parallel()
	te := setup(t)

	const filename = "upload-multi-conflict.jsonl"
	const mainID = "upload-multi-conflict"
	const forkID = "upload-multi-conflict-i"

	require.NoError(t, te.db.UpsertSession(t.Context(), db.Session{
		ID: forkID, Project: "myproj", Machine: "remote", Agent: "claude",
	}), "seed fork session")
	require.NoError(t, te.db.DeleteSession(t.Context(), forkID), "DeleteSession")

	content := testjsonl.NewSessionBuilder().
		AddClaudeUserWithUUID(tsEarly, "q1", "a", "").
		AddClaudeAssistantWithUUID("2024-01-01T10:00:01Z", "a1", "b", "a").
		AddClaudeUserWithUUID(tsEarlyS5, "q2", "c", "b").
		AddClaudeAssistantWithUUID("2024-01-01T10:00:06Z", "a2", "d", "c").
		AddClaudeUserWithUUID("2024-01-01T10:00:07Z", "q3", "e", "d").
		AddClaudeAssistantWithUUID("2024-01-01T10:00:08Z", "a3", "f", "e").
		AddClaudeUserWithUUID("2024-01-01T10:00:09Z", "q4", "g", "f").
		AddClaudeAssistantWithUUID("2024-01-01T10:00:10Z", "a4", "h", "g").
		AddClaudeUserWithUUID("2024-01-01T10:00:11Z", "q5", "k", "h").
		AddClaudeAssistantWithUUID("2024-01-01T10:00:12Z", "a5", "l", "k").
		AddClaudeUserWithUUID("2024-01-01T10:00:13Z", "fork q", "i", "b").
		AddClaudeAssistantWithUUID("2024-01-01T10:00:14Z", "fork a", "j", "i").
		String()

	w := te.upload(t, filename, content, "project=myproj&machine=remote")
	assertStatus(t, w, http.StatusConflict)
	assertErrorResponse(t, w, "session upload rejected: session is excluded or trashed")

	main, err := te.db.GetSessionFull(t.Context(), mainID)
	require.NoError(t, err, "GetSessionFull main")
	if main != nil {
		require.FailNowf(t, "test failed", "main session was partially written: %+v", main)
	}
	destPath := filepath.Join(te.dataDir, "uploads", "myproj", filename)
	if _, err := os.Stat(destPath); !errors.Is(err, os.ErrNotExist) {
		require.FailNowf(t, "test failed", "rejected upload file exists at %s: %v", destPath, err)
	}
}

func TestUploadSession_ReuploadPreservesPins(t *testing.T) {
	t.Parallel()
	te := setup(t)

	initial := testjsonl.NewSessionBuilder().
		AddClaudeUser(tsEarly, "original upload").
		AddClaudeAssistant(tsEarlyS5, "original reply").
		String()
	w := te.upload(t, "upload-pinned.jsonl", initial,
		"project=myproj&machine=remote")
	assertStatus(t, w, http.StatusOK)

	msgs, err := te.db.GetAllMessages(t.Context(), "upload-pinned")
	require.NoError(t, err, "GetAllMessages")
	require.Len(t, msgs, 2, "initial messages")
	note := "keep this"
	_, err = te.db.PinMessage(t.Context(), "upload-pinned", msgs[0].ID, &note)
	require.NoError(t, err, "PinMessage")

	// The pinned message is unchanged; only the reply was edited, so
	// the pin re-attaches to its message through the identity rules.
	updated := testjsonl.NewSessionBuilder().
		AddClaudeUser(tsEarly, "original upload").
		AddClaudeAssistant(tsEarlyS5, "updated reply").
		String()
	w = te.upload(t, "upload-pinned.jsonl", updated,
		"project=myproj&machine=remote")
	assertStatus(t, w, http.StatusOK)

	pins, err := te.db.ListPinnedMessages(
		t.Context(), "upload-pinned", "",
	)
	require.NoError(t, err, "ListPinnedMessages")
	require.Len(t, pins, 1, "pins after re-upload")
	if pins[0].Ordinal != 0 {
		require.FailNowf(t, "test failed", "pin ordinal = %d, want 0", pins[0].Ordinal)
	}
	if pins[0].Note == nil || *pins[0].Note != note {
		require.FailNowf(t, "test failed", "pin note = %v, want %q", pins[0].Note, note)
	}
}

// Editing a message without a UUID moves its pin to Trash with the old copy.
func TestUploadSession_ReuploadTrashesPinOnEditedMessage(t *testing.T) {
	t.Parallel()
	te := setup(t)

	initial := testjsonl.NewSessionBuilder().
		AddClaudeUser(tsEarly, "original upload").
		AddClaudeAssistant(tsEarlyS5, "original reply").
		String()
	w := te.upload(t, "upload-pin-edited.jsonl", initial,
		"project=myproj&machine=remote")
	assertStatus(t, w, http.StatusOK)

	msgs, err := te.db.GetAllMessages(
		t.Context(), "upload-pin-edited",
	)
	require.NoError(t, err, "GetAllMessages")
	require.Len(t, msgs, 2, "initial messages")
	_, err = te.db.PinMessage(t.Context(), "upload-pin-edited", msgs[0].ID, nil)
	require.NoError(t, err, "PinMessage")

	updated := testjsonl.NewSessionBuilder().
		AddClaudeUser(tsEarly, "edited upload").
		AddClaudeAssistant(tsEarlyS5, "original reply").
		String()
	w = te.upload(t, "upload-pin-edited.jsonl", updated,
		"project=myproj&machine=remote")
	assertStatus(t, w, http.StatusOK)

	pins, err := te.db.ListPinnedMessages(
		t.Context(), "upload-pin-edited", "",
	)
	require.NoError(t, err, "ListPinnedMessages")
	assert.Empty(t, pins,
		"the edited message must not inherit the pin")
	trash, err := te.db.ListTrashedSessions(t.Context())
	require.NoError(t, err)
	require.Len(t, trash, 1)
}

func TestUploadSession_ReuploadDoesNotMoveLegacyPinToIDEEnvelope(t *testing.T) {
	t.Parallel()
	te := setup(t)
	const sessionID = "upload-pinned-envelope"
	const mixedPrompt = "<ide_opened_file>The user opened /workspace/app/README.md.</ide_opened_file> Explain this file."

	require.NoError(t, te.db.UpsertSession(t.Context(), db.Session{
		ID: sessionID, Project: "myproj", Machine: "remote", Agent: "claude",
		FilePath: new(filepath.Join(te.dataDir, "uploads", "myproj", sessionID+".jsonl")),
	}), "seed legacy uploaded session")
	require.NoError(t, te.db.ReplaceSessionMessages(t.Context(), sessionID, []db.Message{{
		SessionID: sessionID, Ordinal: 0, Role: "user",
		Content: mixedPrompt, ContentLength: len(mixedPrompt),
	}}), "seed legacy mixed prompt")
	msgs, err := te.db.GetAllMessages(t.Context(), sessionID)
	require.NoError(t, err, "GetAllMessages before re-upload")
	require.Len(t, msgs, 1, "legacy messages")
	_, err = te.db.PinMessage(t.Context(), sessionID, msgs[0].ID, nil)
	require.NoError(t, err, "PinMessage")

	updated := testjsonl.NewSessionBuilder().
		AddClaudeUser(tsEarly, mixedPrompt).
		String()
	w := te.upload(t, sessionID+".jsonl", updated,
		"project=myproj&machine=remote")
	assertStatus(t, w, http.StatusOK)

	pins, err := te.db.ListPinnedMessages(t.Context(), sessionID, "")
	require.NoError(t, err, "ListPinnedMessages")
	assert.Empty(t, pins,
		"legacy pin must not move from the prompt to hidden IDE metadata")

	msgs, err = te.db.GetAllMessages(t.Context(), sessionID)
	require.NoError(t, err, "GetAllMessages after re-upload")
	require.Len(t, msgs, 2, "split messages")
	assert.True(t, msgs[0].IsSystem, "IDE envelope must remain hidden")
	assert.Equal(t, "Explain this file.", msgs[1].Content)
}

func TestUploadSession_ReuploadFollowsLegacyPinAcrossIDEEnvelopeSplit(t *testing.T) {
	t.Parallel()
	te := setup(t)
	const sessionID = "upload-pinned-after-envelope"
	const mixedPrompt = "<ide_opened_file>The user opened /workspace/app/README.md.</ide_opened_file> Explain this file."

	require.NoError(t, te.db.UpsertSession(t.Context(), db.Session{
		ID: sessionID, Project: "myproj", Machine: "remote", Agent: "claude",
		FilePath: new(filepath.Join(te.dataDir, "uploads", "myproj", sessionID+".jsonl")),
	}), "seed legacy uploaded session")
	require.NoError(t, te.db.ReplaceSessionMessages(t.Context(), sessionID, []db.Message{
		{
			SessionID: sessionID, Ordinal: 0, Role: "user",
			Content: mixedPrompt, ContentLength: len(mixedPrompt),
		},
		{
			SessionID: sessionID, Ordinal: 1, Role: "assistant",
			Content: "Legacy reply", ContentLength: len("Legacy reply"),
		},
	}), "seed legacy messages")
	msgs, err := te.db.GetAllMessages(t.Context(), sessionID)
	require.NoError(t, err, "GetAllMessages before re-upload")
	require.Len(t, msgs, 2, "legacy messages")
	_, err = te.db.PinMessage(t.Context(), sessionID, msgs[1].ID, nil)
	require.NoError(t, err, "PinMessage")

	updated := testjsonl.NewSessionBuilder().
		AddClaudeUser(tsEarly, mixedPrompt).
		AddClaudeAssistant(tsEarlyS5, "Legacy reply").
		String()
	w := te.upload(t, sessionID+".jsonl", updated,
		"project=myproj&machine=remote")
	assertStatus(t, w, http.StatusOK)

	// The envelope split shifts the whole visible tail. The pin's
	// role, content, and occurrence rank identify its message, so the
	// pin follows "Legacy reply" to its shifted ordinal instead of
	// re-attaching to the visible prompt at the saved ordinal.
	pins, err := te.db.ListPinnedMessages(t.Context(), sessionID, "")
	require.NoError(t, err, "ListPinnedMessages")
	require.Len(t, pins, 1, "legacy pin must survive the envelope split")
	assert.Equal(t, 2, pins[0].Ordinal,
		"pin follows its message, not the saved ordinal")

	msgs, err = te.db.GetAllMessages(t.Context(), sessionID)
	require.NoError(t, err, "GetAllMessages after re-upload")
	require.Len(t, msgs, 3, "split messages")
	assert.True(t, msgs[0].IsSystem, "IDE envelope must remain hidden")
	assert.Equal(t, "Explain this file.", msgs[1].Content)
	assert.Equal(t, "Legacy reply", msgs[2].Content)
}

func TestUploadSession_CodexRollout(t *testing.T) {
	t.Parallel()
	te := setup(t)
	content := testjsonl.NewSessionBuilder().
		AddCodexMeta(tsEarly, "rollout", "/work/myproj", "codex_cli_rs").
		AddCodexMessage(tsEarlyS5, "user", "Hello").
		String()

	w := te.upload(t, "rollout.jsonl", content, "project=myproj")
	assertStatus(t, w, http.StatusBadRequest)
	assertErrorResponse(t, w, "no Claude Code messages found in upload")

	session, err := te.db.GetSessionFull(t.Context(), "rollout")
	require.NoError(t, err)
	assert.Nil(t, session)
	assert.NoFileExists(t, filepath.Join(te.dataDir, "uploads", "myproj", "rollout.jsonl"))
}

// noFlushWriter wraps an http.ResponseWriter without Flusher.
type noFlushWriter struct {
	http.ResponseWriter
}

func TestTriggerSync_NonStreaming(t *testing.T) {
	t.Parallel()
	te := setup(t)

	// Seed a session file so we expect at least one session in the sync result.
	te.writeSessionFile(t, "test-proj", "sync-test.jsonl",
		testjsonl.NewSessionBuilder().
			AddClaudeUser(tsZero, "msg"),
	)

	rec := httptest.NewRecorder()
	nf := &noFlushWriter{rec}

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/sync", nil)
	req.Header.Set("Content-Type", "application/json")
	te.handler.ServeHTTP(nf, req)
	assertStatus(t, rec, http.StatusOK)

	resp := decode[syncResultResponse](t, rec)
	if resp.TotalSessions != 1 {
		require.FailNowf(t, "test failed", "expected 1 total_session, got %d", resp.TotalSessions)
	}
}

// flushRecorder wraps httptest.ResponseRecorder to implement
// http.Flusher, enabling SSE streaming tests.
type flushRecorder struct {
	*httptest.ResponseRecorder
	mu     stdlibsync.Mutex
	writes chan struct{}
}

func (f *flushRecorder) Write(b []byte) (int, error) {
	f.mu.Lock()
	n, err := f.ResponseRecorder.Write(b)
	f.mu.Unlock()
	select {
	case f.writes <- struct{}{}:
	default:
	}
	return n, err
}

func (f *flushRecorder) WaitForWrite(t *testing.T) {
	t.Helper()
	select {
	case <-f.writes:
	case <-time.After(5 * time.Second):
		stacktest.Dump(t)
		require.FailNow(t, "timed out waiting for response write")
	}
}

func (f *flushRecorder) Flush() {
	f.ResponseRecorder.Flush()
}

func (f *flushRecorder) BodyString() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.Body.String()
}

func newFlushRecorder() *flushRecorder {
	return &flushRecorder{
		ResponseRecorder: httptest.NewRecorder(),
		writes:           make(chan struct{}, 32),
	}
}

// postSSE issues a POST to path through the wrapped handler and returns
// the flushRecorder after the handler finishes writing the SSE stream.
func (te *testEnv) postSSE(path string) *flushRecorder {
	req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, path, nil)
	w := newFlushRecorder()
	te.handler.ServeHTTP(w, req)
	return w
}

// syncSSE triggers /api/v1/sync and returns the parsed "done" stats.
func (te *testEnv) syncSSE(t *testing.T) syncResultResponse {
	t.Helper()
	return parseSSEDoneStats(t, te.postSSE("/api/v1/sync").BodyString())
}

// resyncSSE triggers /api/v1/resync and returns the parsed "done" stats.
func (te *testEnv) resyncSSE(t *testing.T) syncResultResponse {
	t.Helper()
	return parseSSEDoneStats(t, te.postSSE("/api/v1/resync").BodyString())
}

func TestTriggerSync_SSE(t *testing.T) {
	t.Parallel()
	te := setup(t)

	te.writeSessionFile(t, "test-proj", "sse-test.jsonl",
		testjsonl.NewSessionBuilder().
			AddClaudeUser(tsZero, "msg"),
	)

	w := te.postSSE("/api/v1/sync")

	te.waitForSSEEvent(t, w, "done", 5*time.Second)
	te.waitForSSEEvent(t, w, "progress", 5*time.Second)
}

func TestWatchSession_Events(t *testing.T) {
	const watchPoll = 25 * time.Millisecond
	t.Cleanup(sessionwatch.SetTimingsForTest(
		watchPoll, 50*time.Millisecond,
	))

	te := setup(t)

	b := testjsonl.NewSessionBuilder().
		AddClaudeUser(tsZero, "initial")
	content := b.String()
	sessionPath := te.writeSessionFile(t, "watch-proj", "watch-sess.jsonl", b)

	engine := sync.NewEngine(t.Context(), te.db, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {te.claudeDir},
			parser.AgentCodex:  {filepath.Join(te.dataDir, "codex")},
		},
		Machine: "test",
	})
	engine.SyncAll(t.Context(), nil)

	ctx, cancel := context.WithTimeout(
		t.Context(), 5*time.Second,
	)
	defer cancel()

	req := httptest.NewRequestWithContext(ctx,
		http.MethodGet, "/api/v1/sessions/watch-sess/watch", nil,
	).WithContext(ctx)
	w := newFlushRecorder()

	done := make(chan struct{})
	go func() {
		te.handler.ServeHTTP(w, req)
		close(done)
	}()

	te.waitForSSEEvent(t, w, "session_ready", 5*time.Second)

	updated := content + testjsonl.NewSessionBuilder().
		AddClaudeAssistant(tsZeroS5, "response").
		String()
	if err := os.WriteFile(
		sessionPath, []byte(updated), 0o644,
	); err != nil {
		require.FailNowf(t, "test failed", "writing updated session file: %v", err)
	}

	// Sync the file to update the DB — in production the
	// file watcher does this via SyncPaths.
	engine.SyncPaths([]string{sessionPath})

	te.waitForSSEEvent(t, w, "session_updated", 5*time.Second)
	cancel()
	<-done
}

func TestWatchSession_FileDisappearAndResolve(t *testing.T) {
	const watchPoll = 25 * time.Millisecond
	t.Cleanup(sessionwatch.SetTimingsForTest(
		watchPoll, 50*time.Millisecond,
	))

	te := setup(t)
	missing := make(chan struct{}, 1)

	b := testjsonl.NewSessionBuilder().
		AddClaudeUser(tsZero, "initial")
	content := b.String()
	sessionPath := te.writeSessionFile(t, "vanish-proj", "vanish-sess.jsonl", b)
	t.Cleanup(sessionwatch.SetSourceMissingObserverForTest(func(sessionID string) {
		if sessionID == "vanish-sess" {
			if _, err := os.Stat(sessionPath); !errors.Is(err, os.ErrNotExist) {
				return
			}
			missing <- struct{}{}
		}
	}))

	engine := sync.NewEngine(t.Context(), te.db, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {te.claudeDir},
			parser.AgentCodex:  {filepath.Join(te.dataDir, "codex")},
		},
		Machine: "test",
	})
	engine.SyncAll(t.Context(), nil)

	ctx, cancel := context.WithTimeout(
		t.Context(), 15*time.Second,
	)
	defer cancel()

	req := httptest.NewRequestWithContext(ctx,
		http.MethodGet, "/api/v1/sessions/vanish-sess/watch", nil,
	).WithContext(ctx)
	w := newFlushRecorder()

	done := make(chan struct{})
	go func() {
		te.handler.ServeHTTP(w, req)
		close(done)
	}()

	// Wait until the monitor has opened the SSE stream before removing the file.
	w.WaitForWrite(t)

	// Delete the source file to simulate disappearance.
	if err := os.Remove(sessionPath); err != nil {
		require.FailNowf(t, "test failed", "removing session file: %v", err)
	}

	// Wait until the watcher records the missing source before recreating it.
	select {
	case <-missing:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "timed out waiting for source disappearance")
	}

	// Recreate the file with updated content at a NEW location
	// so we verify that FindSourceFile re-scans and the
	// fallback sync picks up the change.
	updated := content + testjsonl.NewSessionBuilder().
		AddClaudeAssistant(tsZeroS5, "recovered").
		String()
	te.writeProjectFile(t, "moved-proj", "vanish-sess.jsonl", updated)

	te.waitForSSEEvent(t, w, "session_updated", 12*time.Second)
	cancel()
	<-done
}

func TestTriggerSync_SSEEvents(t *testing.T) {
	t.Parallel()
	te := setup(t)

	for _, name := range []string{"a", "b"} {
		te.writeSessionFile(t, "sse-proj", name+".jsonl",
			testjsonl.NewSessionBuilder().
				AddClaudeUser(tsZero, "msg "+name),
		)
	}

	w := te.postSSE("/api/v1/sync")

	events := parseSSE(w.BodyString())
	hasDone := false
	hasProgress := false
	for _, e := range events {
		if e.Event == "done" {
			hasDone = true
		}
		if e.Event == "progress" {
			hasProgress = true
		}
	}
	if !hasDone {
		assert.Fail(t, "expected done event")
	}
	if !hasProgress {
		assert.Fail(t, "expected progress event")
	}
}

func TestResyncEndpoint(t *testing.T) {
	t.Parallel()
	te := setup(t)

	te.writeSessionFile(t, "resync-proj", "resync.jsonl",
		testjsonl.NewSessionBuilder().
			AddClaudeUser(tsZero, "msg resync"),
	)

	// Initial sync — session gets processed normally.
	syncStats := te.syncSSE(t)
	if syncStats.Synced != 1 {
		require.FailNowf(t, "test failed", "initial sync: synced = %d, want 1",
			syncStats.Synced)
	}

	// Second normal sync — file is unchanged so it's skipped.
	sync2Stats := te.syncSSE(t)
	if sync2Stats.Synced != 0 {
		require.FailNowf(t, "test failed", "second sync: synced = %d, want 0 (skipped)",
			sync2Stats.Synced)
	}

	// Resync — should re-process the same unchanged file.
	resyncStats := te.resyncSSE(t)
	if resyncStats.Synced != 1 {
		require.FailNowf(t, "test failed", "resync: synced = %d, want 1 (reprocessed)",
			resyncStats.Synced)
	}
}

func TestResyncEndpointFallsBackToIncrementalWhenResyncAborts(t *testing.T) {
	t.Parallel()
	te := setup(t)

	sessionPath := te.writeSessionFile(t, "resync-proj", "resync.jsonl",
		testjsonl.NewSessionBuilder().
			AddClaudeUser(tsZero, "msg resync"),
	)

	syncStats := te.syncSSE(t)
	require.Equal(t, 1, syncStats.Synced, "initial sync")

	require.NoError(t, os.Remove(sessionPath), "remove session file")
	resyncStats := te.resyncSSE(t)
	assert.Contains(t, resyncStats.RebuildRefused, "kept the existing archive")
	assert.False(t, resyncStats.Aborted,
		"route should return the incremental fallback result")
	assert.Empty(t, resyncStats.Warnings,
		"aborted resync warnings should not be the final response")
	assert.Equal(t, 0, resyncStats.Synced)
	assert.Equal(t, 0, resyncStats.Failed)
}

// TestResyncPreservesDataThroughSwap verifies the full resync
// flow end-to-end: initial sync, resync (which rebuilds the DB
// from scratch and swaps files), then verifies sessions and
// messages are accessible via the API. This exercises the
// close-rename-reopen sequence that is critical on Windows.
func TestResyncPreservesDataThroughSwap(t *testing.T) {
	t.Parallel()
	te := setup(t)

	// Write two session files in different projects.
	te.writeSessionFile(t, "proj-a", "a.jsonl",
		testjsonl.NewSessionBuilder().
			AddClaudeUser(tsZero, "hello from proj-a").
			AddClaudeAssistant(tsZeroS5, "response a"),
	)
	te.writeSessionFile(t, "proj-b", "b.jsonl",
		testjsonl.NewSessionBuilder().
			AddClaudeUser(tsEarly, "hello from proj-b").
			AddClaudeAssistant(tsEarlyS5, "response b"),
	)

	// Initial sync.
	syncStats := te.syncSSE(t)
	if syncStats.Synced != 2 {
		require.FailNowf(t, "test failed",
			"initial sync: synced = %d, want 2",
			syncStats.Synced,
		)
	}

	// Verify sessions are accessible before resync.
	w := te.get(t,
		"/api/v1/sessions?include_one_shot=true",
	)
	assertStatus(t, w, http.StatusOK)
	before := decode[sessionListResponse](t, w)
	if before.Total != 2 {
		require.FailNowf(t, "test failed",
			"before resync: total = %d, want 2",
			before.Total,
		)
	}

	// Resync — rebuilds the database from scratch and swaps.
	resyncStats := te.resyncSSE(t)
	if resyncStats.Synced != 2 {
		require.FailNowf(t, "test failed",
			"resync: synced = %d, want 2",
			resyncStats.Synced,
		)
	}

	// Verify sessions survived the DB swap.
	w = te.get(t,
		"/api/v1/sessions?include_one_shot=true",
	)
	assertStatus(t, w, http.StatusOK)
	after := decode[sessionListResponse](t, w)
	if after.Total != 2 {
		require.FailNowf(t, "test failed",
			"after resync: total = %d, want 2",
			after.Total,
		)
	}

	// Verify messages are accessible for each session.
	for _, s := range after.Sessions {
		msgW := te.get(t, fmt.Sprintf(
			"/api/v1/sessions/%s/messages", s.ID,
		))
		assertStatus(t, msgW, http.StatusOK)
		msgs := decode[messageListResponse](t, msgW)
		if msgs.Count < 2 {
			assert.Failf(t, "test failed",
				"session %s: messages = %d, want >= 2",
				s.ID, msgs.Count,
			)
		}
	}

	// Verify projects endpoint works (exercises reader pool).
	projW := te.get(t,
		"/api/v1/projects?include_one_shot=true",
	)
	assertStatus(t, projW, http.StatusOK)
	projects := decode[projectListResponse](t, projW)
	if len(projects.Projects) != 2 {
		assert.Failf(t, "test failed",
			"projects = %d, want 2",
			len(projects.Projects),
		)
	}
}

// TestResyncConcurrentReads verifies that concurrent API reads
// don't panic or deadlock during resync, and that reads succeed
// after resync completes. During the close->rename->reopen
// window, SQLite may return various transient errors (database
// is closed, no such file, no such table). These are expected
// since resync is a rare manual operation.
func TestResyncConcurrentReads(t *testing.T) {
	t.Parallel()
	te := setup(t)

	te.writeSessionFile(t, "conc-proj", "c.jsonl",
		testjsonl.NewSessionBuilder().
			AddClaudeUser(tsZero, "concurrent test"),
	)

	// Initial sync.
	te.postSSE("/api/v1/sync")

	// Spin up concurrent readers with a barrier to ensure
	// they are actively querying before resync starts.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var wg stdlibsync.WaitGroup
	var readersReady stdlibsync.WaitGroup
	readersReady.Add(4)

	for range 4 {
		wg.Go(func() {
			readySignaled := false
			for {
				select {
				case <-ctx.Done():
					return
				default:
				}
				req := httptest.NewRequestWithContext(ctx,
					http.MethodGet, "/api/v1/sessions",
					nil,
				)
				w := httptest.NewRecorder()
				te.handler.ServeHTTP(w, req)

				if !readySignaled && w.Code == http.StatusOK {
					readersReady.Done()
					readySignaled = true
				}
				// Transient 500s are expected during the
				// close->reopen window. We only care that
				// no panics/deadlocks occur and reads
				// succeed after resync (verified below).
			}
		})
	}

	// Wait for all readers to complete at least one
	// successful request before triggering resync.
	readersReady.Wait()

	// Trigger resync while readers are active.
	resyncStats := te.resyncSSE(t)
	if resyncStats.Synced != 1 {
		assert.Failf(t, "test failed",
			"resync: synced = %d, want 1",
			resyncStats.Synced,
		)
	}

	cancel()
	wg.Wait()

	// The real assertion: reads must succeed after resync
	// completes. If the close->reopen cycle left the DB
	// in a bad state, this will fail.
	w := te.get(t,
		"/api/v1/sessions?include_one_shot=true",
	)
	assertStatus(t, w, http.StatusOK)
	resp := decode[sessionListResponse](t, w)
	if resp.Total != 1 {
		assert.Failf(t, "test failed", "post-resync sessions = %d, want 1", resp.Total)
	}
}

// parseSSEDoneStats extracts the SyncStats from the "done" SSE
// event in a response body. Fails the test if no done event.
func parseSSEDoneStats(
	t *testing.T, body string,
) syncResultResponse {
	t.Helper()
	events := parseSSE(body)
	for _, e := range events {
		if e.Event == "done" {
			var stats syncResultResponse
			if err := json.Unmarshal([]byte(e.Data), &stats); err != nil {
				require.FailNowf(t, "test failed", "parsing done data: %v", err)
			}
			return stats
		}
	}
	require.FailNow(t, "no done event in SSE stream")
	return syncResultResponse{}
}

func TestListSessions_Limits(t *testing.T) {
	t.Parallel()
	te := setup(t)
	totalSessions := db.MaxSessionLimit + 5
	writes := make([]db.SessionBatchWrite, 0, totalSessions)
	for i := range totalSessions {
		writes = append(writes, db.SessionBatchWrite{
			Session: db.Session{
				ID:               fmt.Sprintf("s%d", i),
				Project:          "my-app",
				Machine:          "test",
				Agent:            "claude",
				MessageCount:     1,
				UserMessageCount: 2,
				StartedAt:        new(tsSeed),
				EndedAt:          new(tsSeedEnd),
				FirstMessage:     new("Hello world"),
			},
		})
	}
	result, err := te.db.WriteSessionBatchAtomic(t.Context(), writes)
	require.NoError(t, err)
	require.Equal(t, totalSessions, result.WrittenSessions)

	tests := []struct {
		name      string
		limitVal  string
		wantCount int
	}{
		{"DefaultLimit", "", db.DefaultSessionLimit},
		{"ExplicitLimit", "limit=10", 10},
		{"LargeLimit", "limit=1000", db.MaxSessionLimit},
		{"ExactMax", fmt.Sprintf("limit=%d", db.MaxSessionLimit), db.MaxSessionLimit},
		{"JustOver", fmt.Sprintf("limit=%d", db.MaxSessionLimit+1), db.MaxSessionLimit},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			path := "/api/v1/sessions"
			if tt.limitVal != "" {
				path += "?" + tt.limitVal
			}
			w := te.get(t, path)
			assertStatus(t, w, http.StatusOK)

			resp := decode[sessionListResponse](t, w)
			if len(resp.Sessions) != tt.wantCount {
				assert.Failf(t, "test failed", "limit=%q: got %d sessions, want %d",
					tt.limitVal, len(resp.Sessions), tt.wantCount)
			}
		})
	}
}

func TestGetMessages_Limits(t *testing.T) {
	te := setup(t)
	te.seedSession(t, "s1", "my-app", db.MaxMessageLimit+5)
	te.seedMessages(t, "s1", db.MaxMessageLimit+5)

	tests := []struct {
		name      string
		limitVal  string
		wantCount int
	}{
		{"DefaultLimit", "", db.DefaultMessageLimit},
		{"ExplicitLimit", "limit=10", 10},
		{"LargeLimit", "limit=2000", db.MaxMessageLimit},
		{"ExactMax", fmt.Sprintf("limit=%d", db.MaxMessageLimit), db.MaxMessageLimit},
		{"JustOver", fmt.Sprintf("limit=%d", db.MaxMessageLimit+1), db.MaxMessageLimit},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := "/api/v1/sessions/s1/messages"
			if tt.limitVal != "" {
				path += "?" + tt.limitVal
			}
			w := te.get(t, path)
			assertStatus(t, w, http.StatusOK)

			resp := decode[messageListResponse](t, w)
			if len(resp.Messages) != tt.wantCount {
				assert.Failf(t, "test failed", "limit=%q: got %d messages, want %d",
					tt.limitVal, len(resp.Messages), tt.wantCount)
			}
		})
	}
}

// TestGetMessages_InvalidDirection verifies that the HTTP
// endpoint rejects direction values outside {asc, desc} with
// 400 instead of silently coercing to asc. The CLI enforces the
// same contract; both must agree.
func TestGetMessages_InvalidDirection(t *testing.T) {
	t.Parallel()
	te := setup(t)
	te.seedSession(t, "s1", "my-app", 1)

	w := te.get(t, "/api/v1/sessions/s1/messages?direction=backwards")
	assertStatus(t, w, http.StatusBadRequest)
	assert.Contains(t, w.Body.String(), "direction",
		"error body should mention 'direction'")
}

// TestHandleWatchSession_UnknownID_Returns404 verifies that the
// SSE watch endpoint fails fast on an unknown session id so a
// typo doesn't leave a heartbeat stream open indefinitely.
func TestHandleWatchSession_UnknownID_Returns404(t *testing.T) {
	t.Parallel()
	te := setup(t)

	w := te.get(t, "/api/v1/sessions/no-such-id/watch")
	assertStatus(t, w, http.StatusNotFound)
	assert.Contains(t, w.Body.String(), "no-such-id")
}

func TestGetVersion(t *testing.T) {
	t.Parallel()
	v := server.VersionInfo{
		Version:                    "v1.2.3",
		Commit:                     "abc1234",
		BuildDate:                  "2025-01-15T00:00:00Z",
		InsightGenerationAvailable: true,
	}
	te := setupWithServerOpts(t, []server.Option{
		server.WithVersion(v),
	})

	w := te.get(t, "/api/v1/version")
	assertStatus(t, w, http.StatusOK)

	resp := decode[server.VersionInfo](t, w)
	if resp.Version != "v1.2.3" {
		assert.Failf(t, "test failed", "version = %q, want v1.2.3", resp.Version)
	}
	if resp.Commit != "abc1234" {
		assert.Failf(t, "test failed", "commit = %q, want abc1234", resp.Commit)
	}
	if resp.BuildDate != "2025-01-15T00:00:00Z" {
		assert.Failf(t, "test failed",
			"build_date = %q, want 2025-01-15T00:00:00Z",
			resp.BuildDate,
		)
	}
	assert.True(t, resp.InsightGenerationAvailable)
	assert.Equal(t, server.APIVersion, resp.APIVersion)
	assert.Equal(t, db.CurrentDataVersion(), resp.DataVersion)
}

func TestGetVersionSessionStatsAvailability(t *testing.T) {
	database := dbtest.OpenTestDB(t)
	reader, err := archivedb.Wrap(db.OpenReadOnly(t.Context(), database.Path()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = reader.Close() })
	for _, tc := range []struct {
		name      string
		store     archivedb.Store
		available bool
		status    int
	}{
		{"sqlite", database, true, http.StatusOK},
		{"read-only sqlite", reader, true, http.StatusOK},
		{"mirror", readOnlyTestStore{database}, false, http.StatusNotImplemented},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.Config{Host: "127.0.0.1", Port: 0}
			handler := wrapTestHandler(cfg, server.New(cfg, tc.store, nil).Handler())
			version := httptest.NewRecorder()
			handler.ServeHTTP(version, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/version", nil))
			assertStatus(t, version, http.StatusOK)
			assert.Equal(t, tc.available, decode[map[string]any](t, version)["session_stats_available"])

			stats := httptest.NewRecorder()
			handler.ServeHTTP(stats, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/session-stats?include_git_outcomes=true", nil))
			assertStatus(t, stats, tc.status)
		})
	}
}

func TestGetMemoryStatus(t *testing.T) {
	t.Parallel()
	te := setupWithServerOpts(t, []server.Option{
		server.WithVersion(server.VersionInfo{Version: "v-memory"}),
	}, func(c *config.Config) {
		c.InstallationID = "archive-test"
	})

	w := te.get(t, "/api/v1/memory/status")
	assertStatus(t, w, http.StatusOK)
	status := decode[service.MemoryStatus](t, w)
	assert.Equal(t, "v-memory", status.ServerVersion)
	assert.Equal(t, "archive-test", status.Archive.Identity)
	assert.Equal(t, "sqlite", status.Archive.Backend)
	assert.False(t, status.Archive.ReadOnly)
	assert.Equal(t, service.MemoryReady, status.Lexical.Status)
	assert.Equal(t, service.MemoryUnavailable, status.Semantic.Status)
	assert.Equal(t, service.MemoryPartial, status.Status)
	assert.Equal(t, service.MemoryUnknown, status.Sources.Status)
}

func TestFindAvailablePortZeroReturnsAssignedPort(t *testing.T) {
	t.Parallel()
	got, err := server.FindAvailablePort(t.Context(), "127.0.0.1", 0)
	require.NoError(t, err)
	if got == 0 {
		require.FailNow(t, "FindAvailablePort returned literal port 0")
	}
}

func TestFindAvailablePortDoesNotReturnExhaustedCandidate(t *testing.T) {
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp4", "127.0.0.1:65535")
	if err != nil {
		t.Skipf("reserve final TCP port: %v", err)
	}
	defer ln.Close()

	_, err = server.FindAvailablePort(t.Context(), "127.0.0.1", 65535)
	require.Error(t, err,
		"an exhausted search must report that no candidate is available")
}

func TestEvents_StreamsDataChangedAfterSync(t *testing.T) {
	t.Parallel()
	te := setup(t)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/v1/events", nil).WithContext(ctx)
	w := newFlushRecorder()

	done := make(chan struct{})
	go func() {
		te.handler.ServeHTTP(w, req)
		close(done)
	}()

	te.waitForSSEEvent(t, w, "events_ready", 5*time.Second)
	te.broadcaster.Emit("messages")
	te.waitForSSEEvent(t, w, "data_changed", 5*time.Second)
	cancel()
	<-done
}

func TestEvents_StreamsSessionsAndArchive(t *testing.T) {
	t.Cleanup(sessionwatch.SetTimingsForTest(time.Hour, time.Hour))
	te := setup(t)
	builder := testjsonl.NewSessionBuilder().AddClaudeUser(tsZero, "initial")
	path := te.writeSessionFile(t, "watch-proj", "watch-a.jsonl", builder)
	te.writeSessionFile(t, "watch-proj", "watch-b.jsonl", builder)
	te.engine.SyncAll(t.Context(), nil)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/v1/events?session=watch-a&session=watch-b&session=missing", nil)
	w := newFlushRecorder()
	done := make(chan struct{})
	go func() { te.handler.ServeHTTP(w, req); close(done) }()
	te.waitForSSEEvent(t, w, "events_ready", 5*time.Second)
	te.waitForSSEEvent(t, w, "session.timing", 5*time.Second)
	assert.Contains(t, w.BodyString(), `"session_id":"watch-a"`)
	assert.Contains(t, w.BodyString(), "event: session_ready\ndata: watch-a\n")
	assert.Contains(t, w.BodyString(), "event: session_ready\ndata: watch-b\n")
	assert.Contains(t, w.BodyString(), "event: session_missing\ndata: missing\n")
	updated := builder.String() + testjsonl.NewSessionBuilder().AddClaudeAssistant(tsZeroS5, "response").String()
	require.NoError(t, os.WriteFile(path, []byte(updated), 0o644))
	te.waitForSSEEvent(t, w, "session_updated", 5*time.Second)
	assert.Contains(t, w.BodyString(), "event: session_updated\ndata: watch-a\n")
	te.broadcaster.Emit("messages")
	te.waitForSSEEvent(t, w, "data_changed", 5*time.Second)
	cancel()
	<-done
}

func TestEvents_HoldsLiveSyncIntervalWhileConnected(t *testing.T) {
	t.Parallel()
	override := &filewatch.IntervalOverride{}
	te := setupWithServerOpts(t,
		[]server.Option{server.WithSyncIntervalOverride(override)},
		func(c *config.Config) { c.SyncInterval = 5 * time.Second },
	)
	require.Zero(t, override.Value(), "nobody is watching yet")

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/v1/events", nil)
	w := newFlushRecorder()
	done := make(chan struct{})
	go func() {
		te.handler.ServeHTTP(w, req)
		close(done)
	}()
	te.waitForSSEEvent(t, w, "events_ready", 5*time.Second)
	assert.Equal(t, filewatch.LiveInterval, override.Value(),
		"an open web UI keeps syncs at each watcher's live interval")

	cancel()
	<-done
	assert.Zero(t, override.Value(), "the background interval returns when the UI closes")
}

func TestEvents_StreamsInLocalNoSyncMode(t *testing.T) {
	t.Parallel()
	te := setupNoSyncMode(t)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/v1/events", nil).WithContext(ctx)
	w := newFlushRecorder()

	done := make(chan struct{})
	go func() {
		te.handler.ServeHTTP(w, req)
		close(done)
	}()

	te.emitUntilSSEEvent(t, w, "sessions", "data_changed", 3*time.Second)
	cancel()
	<-done
}

func TestEvents_WatchesSessionWithoutBroadcaster(t *testing.T) {
	t.Parallel()
	te := setupPGMode(t)
	require.NoError(t, te.db.UpsertSession(t.Context(), db.Session{
		ID: "watch-a", Project: "watch-proj", Machine: "test", Agent: "claude",
	}))
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/v1/events?session=watch-a", nil)
	w := newFlushRecorder()
	done := make(chan struct{})
	go func() { te.handler.ServeHTTP(w, req); close(done) }()
	te.waitForSSEEvent(t, w, "events_ready", 5*time.Second)
	assert.Contains(t, w.BodyString(), "event: session_ready\ndata: watch-a\n")
	cancel()
	<-done
}

func TestEvents_ReturnsServiceUnavailableInPGMode(t *testing.T) {
	t.Parallel()
	// A server with engine == nil (PG serve mode) must not stream.
	te := setupPGMode(t)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/events", nil)
	w := httptest.NewRecorder()
	te.handler.ServeHTTP(w, req)

	if w.Code != http.StatusServiceUnavailable {
		require.FailNowf(t, "test failed", "got status %d, want 503", w.Code)
	}
	if got := w.Header().Get("Retry-After"); got != "300" {
		assert.Failf(t, "test failed", "got Retry-After %q, want 300", got)
	}
}

func withAuth(token string) setupOption {
	return func(c *config.Config) {
		c.RequireAuth = true
		c.AuthToken = token
	}
}

func TestEvents_AuthViaQueryTokenSucceeds(t *testing.T) {
	t.Parallel()
	te := setup(t, withAuth("secret"))

	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	req := httptest.NewRequestWithContext(ctx, http.MethodGet,
		"/api/v1/events?token=secret", nil).WithContext(ctx)
	w := newFlushRecorder()

	done := make(chan struct{})
	go func() {
		te.handler.ServeHTTP(w, req)
		close(done)
	}()

	te.emitUntilSSEEvent(t, w, "messages", "data_changed", 2*time.Second)

	cancel()
	<-done
}

func TestEvents_AuthViaBearerHeaderSucceeds(t *testing.T) {
	t.Parallel()
	te := setup(t, withAuth("secret"))

	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	req := httptest.NewRequestWithContext(ctx, http.MethodGet,
		"/api/v1/events", nil).WithContext(ctx)
	req.Header.Set("Authorization", "Bearer secret")
	w := newFlushRecorder()

	done := make(chan struct{})
	go func() {
		te.handler.ServeHTTP(w, req)
		close(done)
	}()

	te.emitUntilSSEEvent(t, w, "messages", "data_changed", 2*time.Second)

	cancel()
	<-done
}

func TestEvents_AuthMissingTokenReturns401(t *testing.T) {
	t.Parallel()
	te := setup(t, withAuth("secret"))

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/events", nil)
	w := httptest.NewRecorder()
	te.handler.ServeHTTP(w, req)

	if w.Code != http.StatusUnauthorized {
		require.FailNowf(t, "test failed", "got status %d, want 401", w.Code)
	}
}

func TestEvents_AuthInvalidTokenReturns401(t *testing.T) {
	t.Parallel()
	te := setup(t, withAuth("secret"))

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet,
		"/api/v1/events?token=wrong", nil)
	w := httptest.NewRecorder()
	te.handler.ServeHTTP(w, req)

	if w.Code != http.StatusUnauthorized {
		require.FailNowf(t, "test failed", "got status %d, want 401", w.Code)
	}
}

// TestSessionWatch_AuthViaQueryTokenSucceeds guards the existing
// /api/v1/sessions/{id}/watch query-token flow against future
// isSSEPath changes. The auth path now routes both /watch and
// /api/v1/events through the same helper; this test ensures the
// session-watch branch keeps working.
func TestSessionWatch_AuthViaQueryTokenSucceeds(t *testing.T) {
	t.Parallel()
	te := setup(t, withAuth("secret"))

	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	req := httptest.NewRequestWithContext(ctx, http.MethodGet,
		"/api/v1/sessions/missing/watch?token=secret", nil).WithContext(ctx)
	w := newFlushRecorder()

	done := make(chan struct{})
	go func() {
		te.handler.ServeHTTP(w, req)
		close(done)
	}()

	// The first response write proves the authenticated SSE handler started.
	w.WaitForWrite(t)
	cancel()
	<-done

	if w.Code == http.StatusUnauthorized {
		require.FailNowf(t, "test failed", "query-token auth failed on /watch: status %d", w.Code)
	}
}

func TestHandleToolCalls_Basic(t *testing.T) {
	t.Parallel()
	te := setup(t)
	te.seedSession(t, "tc-1", "my-app", 2)
	te.seedMessages(t, "tc-1", 2, func(i int, m *db.Message) {
		if i == 1 {
			m.Role = "assistant"
			m.HasToolUse = true
			m.ToolCalls = []db.ToolCall{
				{
					ToolName:  "Read",
					Category:  "Read",
					ToolUseID: "toolu_1",
					InputJSON: `{"file_path":"/tmp/x"}`,
				},
				{
					ToolName:  "Bash",
					Category:  "Bash",
					ToolUseID: "toolu_2",
					InputJSON: `{"command":"ls"}`,
				},
			}
		}
	})

	w := te.get(t, "/api/v1/sessions/tc-1/tool-calls")
	assertStatus(t, w, http.StatusOK)

	var body struct {
		ToolCalls []service.ToolCall `json:"tool_calls"`
		Count     int                `json:"count"`
	}
	require.NoError(t, json.UnmarshalRead(w.Body, &body))
	require.Equal(t, 2, body.Count)
	require.Len(t, body.ToolCalls, 2)
	assert.Equal(t, "Read", body.ToolCalls[0].ToolName)
	assert.Equal(t, "toolu_1", body.ToolCalls[0].ToolUseID)
	assert.Equal(t, `{"file_path":"/tmp/x"}`, body.ToolCalls[0].InputJSON)
	assert.Equal(t, "Bash", body.ToolCalls[1].ToolName)
	assert.NotEmpty(t, body.ToolCalls[0].Timestamp)
	assert.Equal(t, 1, body.ToolCalls[0].Ordinal)
}

func TestHandleSyncSession_MissingFields(t *testing.T) {
	t.Parallel()
	te := setup(t)
	body := strings.NewReader(`{}`)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost,
		"/api/v1/sessions/sync", body)
	w := httptest.NewRecorder()
	te.handler.ServeHTTP(w, req)
	assertStatus(t, w, http.StatusBadRequest)
}

func TestHandleSyncSession_BothFields(t *testing.T) {
	t.Parallel()
	te := setup(t)
	body := strings.NewReader(
		`{"path":"/tmp/a","id":"s-1"}`)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost,
		"/api/v1/sessions/sync", body)
	w := httptest.NewRecorder()
	te.handler.ServeHTTP(w, req)
	assertStatus(t, w, http.StatusBadRequest)
}

func TestHandleSyncSession_InvalidJSON(t *testing.T) {
	t.Parallel()
	te := setup(t)
	body := strings.NewReader(`not json`)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost,
		"/api/v1/sessions/sync", body)
	w := httptest.NewRecorder()
	te.handler.ServeHTTP(w, req)
	assertStatus(t, w, http.StatusBadRequest)
}

func TestSettingsAgentHomesPersistAndRoundTrip(t *testing.T) {
	t.Parallel()
	te := setup(t)
	require.NoError(t, os.WriteFile(filepath.Join(te.dataDir, "config.toml"),
		[]byte("[agents.pi]\ndirs = [\"/sessions/pi\"]\n"), 0o600))
	put := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPut, "/api/v1/settings",
			strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		te.handler.ServeHTTP(w, req)
		return w
	}
	type sessionProvider struct {
		ID             parser.AgentType `json:"id"`
		HomesSupported bool             `json:"homes_supported"`
		Homes          []string         `json:"homes"`
	}
	decode := func(w *httptest.ResponseRecorder) map[parser.AgentType]sessionProvider {
		var got struct {
			SessionProviders []sessionProvider `json:"session_providers"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
		byID := make(map[parser.AgentType]sessionProvider, len(got.SessionProviders))
		for _, provider := range got.SessionProviders {
			byID[provider.ID] = provider
		}
		return byID
	}

	w := put(`{"agent_homes":{"codex":["~/.codex-work","/srv/codex"],"pi":["~/.pi-work/agent","~/.pi-personal/agent"]}}`)
	assertStatus(t, w, http.StatusOK)
	providers := decode(w)
	assert.True(t, providers[parser.AgentCodex].HomesSupported)
	assert.Equal(t, []string{"~/.codex-work", "/srv/codex"},
		providers[parser.AgentCodex].Homes)
	assert.True(t, providers[parser.AgentPi].HomesSupported)
	assert.Equal(t, []string{"~/.pi-work/agent", "~/.pi-personal/agent"}, providers[parser.AgentPi].Homes)
	assert.True(t, providers[parser.AgentClaude].HomesSupported)
	assert.Equal(t, []string{}, providers[parser.AgentClaude].Homes)
	assert.False(t, providers[parser.AgentGemini].HomesSupported)

	var persisted struct {
		Agents map[string]config.AgentDirectoryConfig `toml:"agents"`
	}
	_, err := toml.DecodeFile(filepath.Join(te.dataDir, "config.toml"), &persisted)
	require.NoError(t, err)
	assert.Equal(t, []string{"~/.codex-work", "/srv/codex"}, persisted.Agents["codex"].Homes)
	assert.Equal(t, []string{"~/.pi-work/agent", "~/.pi-personal/agent"}, persisted.Agents["pi"].Homes)
	assert.Equal(t, []string{"/sessions/pi"}, persisted.Agents["pi"].Dirs)

	w = put(`{"agent_homes":{"gemini":["/x"]}}`)
	assertStatus(t, w, http.StatusBadRequest)
	assertBodyContains(t, w, "does not support alternate homes")

	w = put(`{"agent_homes":{"codex":[],"pi":[]}}`)
	assertStatus(t, w, http.StatusOK)
	assert.Equal(t, []string{}, decode(w)[parser.AgentCodex].Homes)
	raw, err := os.ReadFile(filepath.Join(te.dataDir, "config.toml"))
	require.NoError(t, err)
	persisted.Agents = nil
	_, err = toml.Decode(string(raw), &persisted)
	require.NoError(t, err)
	assert.Empty(t, persisted.Agents["codex"].Homes)
	assert.Empty(t, persisted.Agents["pi"].Homes)
	assert.Equal(t, []string{"/sessions/pi"}, persisted.Agents["pi"].Dirs)
}

func TestMarkdownSessionExportPreservesOffloadedImages(t *testing.T) {
	t.Parallel()
	te := setup(t)
	te.db.SetToolResultImages(config.ToolResultImagesOffload)
	te.db.SetAssetsDir(t.TempDir())
	te.seedSession(t, "image-export", "project", 1)
	require.NoError(t, te.db.InsertMessages(t.Context(), []db.Message{{SessionID: "image-export", Role: "assistant", Content: "image result", ToolCalls: []db.ToolCall{{ToolUseID: "call", ToolName: "Read", Category: "Read", ResultContent: `[{"type":"input_image","image_url":"data:image/png;base64,AAEC"}]`}}}}))
	w := te.get(t, "/api/v1/sessions/image-export/md")
	require.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), "image_ref")
	assert.Contains(t, w.Body.String(), "asset://")
	assert.Contains(t, w.Body.String(), "agentsview_image")
	assert.NotContains(t, w.Body.String(), "base64,AAEC")
}

func TestSettingsProviderChangesApplyThroughIngestionReloader(t *testing.T) {
	t.Parallel()
	reloadedDir := filepath.Join(t.TempDir(), "claude-work", "projects")
	reloads := 0
	reloadErr := error(nil)
	reloader := func(_ context.Context) (config.Config, error) {
		reloads++
		return config.Config{
			AgentDirs: map[parser.AgentType][]string{
				parser.AgentClaude: {"/sessions/claude", reloadedDir},
			},
			DisabledAgents: []parser.AgentType{parser.AgentGemini},
		}, reloadErr
	}
	te := setupWithServerOpts(t,
		[]server.Option{server.WithIngestionReloader(reloader), server.WithDaemonRestart(func(context.Context, config.Config) error { return nil })},
		func(cfg *config.Config) {
			cfg.AgentDirs = map[parser.AgentType][]string{
				parser.AgentClaude: {"/sessions/claude"},
			}
		})
	put := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPut,
			"/api/v1/settings", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		te.handler.ServeHTTP(w, req)
		return w
	}
	claudeDirs := func(w *httptest.ResponseRecorder) []string {
		var got struct {
			SessionProviders []struct {
				ID   parser.AgentType `json:"id"`
				Dirs []string         `json:"dirs"`
			} `json:"session_providers"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
		for _, provider := range got.SessionProviders {
			if provider.ID == parser.AgentClaude {
				return provider.Dirs
			}
		}
		return nil
	}

	w := put(`{"zoom_level":110}`)
	assertStatus(t, w, http.StatusOK)
	assert.Zero(t, reloads, "unrelated settings must not reload ingestion")

	w = put(`{"agent_homes":{"claude":["~/.claude-work"]}}`)
	assertStatus(t, w, http.StatusOK)
	assert.Equal(t, 1, reloads)
	assert.Equal(t, []string{"/sessions/claude", reloadedDir}, claudeDirs(w),
		"the response reports the accepted roots")

	w = put(`{"disabled_agents":["gemini"]}`)
	assertStatus(t, w, http.StatusOK)
	assert.Equal(t, 2, reloads)

	for _, body := range []string{`{"sync_interval":"30s"}`, `{"background_sync_interval":"1m"}`} {
		w = put(body)
		assertStatus(t, w, http.StatusOK)
	}
	reloadErr = errors.New("config file is invalid")
	w = put(`{"disabled_agents":[],"friction_enabled":true}`)
	assertStatus(t, w, http.StatusInternalServerError)
	assert.Equal(t, 5, reloads)

	// A failed reload restores the previous selection everywhere.
	w = te.get(t, "/api/v1/settings")
	assertStatus(t, w, http.StatusOK)
	var got struct {
		DisabledAgents []parser.AgentType `json:"disabled_agents"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
	assert.Equal(t, []parser.AgentType{parser.AgentGemini}, got.DisabledAgents)
	var persisted struct {
		DisabledAgents []parser.AgentType `toml:"disabled_agents"`
		Friction       struct {
			Enabled bool `toml:"enabled"`
		} `toml:"friction"`
	}
	_, err := toml.DecodeFile(filepath.Join(te.dataDir, "config.toml"), &persisted)
	require.NoError(t, err)
	assert.Equal(t, []parser.AgentType{parser.AgentGemini}, persisted.DisabledAgents)
	assert.False(t, persisted.Friction.Enabled)
}

func TestSettingsScanDirsAndIntervals(t *testing.T) {
	t.Parallel()
	te := setup(t)
	folder := t.TempDir()
	folderJSON, err := json.Marshal(folder)
	require.NoError(t, err)
	put := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPut, "/api/v1/settings", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		te.handler.ServeHTTP(w, req)
		return w
	}
	w := put(fmt.Sprintf(`{"scan_dirs":{"gemini":[%s]},"sync_interval":"30s","background_sync_interval":"1m"}`, folderJSON))
	assertStatus(t, w, http.StatusOK)
	var got struct {
		SyncInterval           string `json:"sync_interval"`
		BackgroundSyncInterval string `json:"background_sync_interval"`
		SessionProviders       []struct {
			ID       parser.AgentType `json:"id"`
			ScanDirs []string         `json:"scan_dirs"`
			State    string           `json:"scan_dirs_state"`
		} `json:"session_providers"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
	require.Equal(t, "30s", got.SyncInterval)
	require.Equal(t, "1m0s", got.BackgroundSyncInterval)
	foundGemini := false
	for _, provider := range got.SessionProviders {
		if provider.ID == parser.AgentGemini {
			foundGemini = true
			require.Equal(t, []string{folder}, provider.ScanDirs)
			require.Equal(t, "saved", provider.State)
		}
	}
	require.True(t, foundGemini, "Gemini provider missing from settings")
	w = put(`{"scan_dirs":{"gemini":[" "]}}`)
	assertStatus(t, w, http.StatusBadRequest)
	assertBodyContains(t, w, "scan folder is blank")
	assertStatus(t, put(fmt.Sprintf(`{"scan_dirs":{"gemini":[" ",%s]}}`, folderJSON)), http.StatusOK)
	assertStatus(t, put(`{"sync_interval":"-1s"}`), http.StatusBadRequest)
	w = put(`{"scan_dirs":{"gemini":["s3://bucket/sessions"]}}`)
	assertStatus(t, w, http.StatusBadRequest)
	assertBodyContains(t, w, "does not support S3 discovery")
	assertStatus(t, put(`{"scan_dirs":{"claude":["s3://bucket/sessions"]}}`), http.StatusOK)
	w = put(`{"reset_scan_dirs":["gemini"]}`)
	assertStatus(t, w, http.StatusOK)
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
	for _, provider := range got.SessionProviders {
		if provider.ID == parser.AgentGemini {
			require.Equal(t, "default", provider.State)
		}
	}
}

func TestSettingsScanDirsAndIntervalsRollback(t *testing.T) {
	t.Parallel()
	t.Run("privacy settings", func(t *testing.T) {
		previousFolder, nextFolder := t.TempDir(), t.TempDir()
		te := setupWithServerOpts(t, []server.Option{server.WithIngestionReloader(func(context.Context) (config.Config, error) {
			return config.Config{}, errors.New("reload failed")
		})}, func(cfg *config.Config) {
			require.NoError(t, cfg.SaveSettings(map[string]any{
				"archive_content":                   config.ArchiveContentFull,
				"sync_include_cwd_prefixes":         []string{previousFolder},
				"result_content_blocked_categories": []string{"Read"},
				"tool_result_images":                config.ToolResultImagesDrop,
			}))
		})
		body, err := json.Marshal(map[string]any{
			"disabled_agents":                   []string{"gemini"},
			"archive_content":                   "usage",
			"sync_include_cwd_prefixes":         []string{nextFolder},
			"result_content_blocked_categories": []string{"Bash"},
			"tool_result_images":                "offload",
		})
		require.NoError(t, err)
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPut, "/api/v1/settings", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		te.handler.ServeHTTP(w, req)
		assertStatus(t, w, http.StatusInternalServerError)
		saved, err := config.LoadReadOnlyAt(te.dataDir)
		require.NoError(t, err)
		assert.Equal(t, config.ArchiveContentFull, saved.ArchiveContent)
		assert.Equal(t, []string{previousFolder}, saved.SyncIncludeCwdPrefixes)
		assert.Equal(t, []string{"Read"}, saved.ResultContentBlockedCategories)
		assert.Equal(t, config.ToolResultImagesDrop, saved.ToolResultImages)
		w = httptest.NewRecorder()
		te.handler.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/settings", nil))
		assertStatus(t, w, http.StatusOK)
		var response struct {
			ArchiveContent                 string   `json:"archive_content"`
			SyncIncludeCwdPrefixes         []string `json:"sync_include_cwd_prefixes"`
			ResultContentBlockedCategories []string `json:"result_content_blocked_categories"`
			ToolResultImages               string   `json:"tool_result_images"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
		assert.Equal(t, "full", response.ArchiveContent)
		assert.Equal(t, []string{previousFolder}, response.SyncIncludeCwdPrefixes)
		assert.Equal(t, []string{"Read"}, response.ResultContentBlockedCategories)
		assert.Equal(t, "drop", response.ToolResultImages)
	})
	for _, tc := range []struct {
		name                             string
		initial                          string
		want                             map[string]any
		syncInterval, backgroundInterval time.Duration
	}{
		{"present", "sync_interval = \"5s\"\nbackground_sync_interval = \"10m\"\n", map[string]any{"sync_interval": "5s", "background_sync_interval": "10m0s"}, 5 * time.Second, 10 * time.Minute},
		{"absent", "", map[string]any{}, 5 * time.Second, 10 * time.Minute},
		{"negative", "sync_interval = \"-1s\"\n", map[string]any{"sync_interval": "-1s"}, -time.Second, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			te := setupWithServerOpts(t, []server.Option{server.WithIngestionReloader(func(context.Context) (config.Config, error) {
				return config.Config{}, errors.New("reload failed")
			})}, func(cfg *config.Config) {
				cfg.SyncInterval = tc.syncInterval
				cfg.BackgroundSyncInterval = tc.backgroundInterval
				require.NoError(t, os.WriteFile(filepath.Join(cfg.DataDir, "config.toml"), []byte(tc.initial), 0o600))
			})
			folderJSON, err := json.Marshal(t.TempDir())
			require.NoError(t, err)
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPut, "/api/v1/settings", strings.NewReader(fmt.Sprintf(`{"scan_dirs":{"gemini":[%s]},"sync_interval":"30s","background_sync_interval":"1m"}`, folderJSON)))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			te.handler.ServeHTTP(w, req)
			assertStatus(t, w, http.StatusInternalServerError)
			var saved map[string]any
			_, err = toml.DecodeFile(filepath.Join(te.dataDir, "config.toml"), &saved)
			require.NoError(t, err)
			assert.NotContains(t, saved, "agents")
			for _, key := range []string{"sync_interval", "background_sync_interval"} {
				if want, ok := tc.want[key]; ok {
					assert.Equal(t, want, saved[key], key)
				} else {
					assert.NotContains(t, saved, key)
				}
			}
		})
	}
	t.Run("restores saved scan folder", func(t *testing.T) {
		t.Parallel()
		previous := filepath.Join(t.TempDir(), "previous")
		te := setupWithServerOpts(t, []server.Option{server.WithIngestionReloader(func(context.Context) (config.Config, error) {
			return config.Config{}, errors.New("reload failed")
		})}, func(cfg *config.Config) {
			require.NoError(t, cfg.SaveSettings(map[string]any{"agent_dirs": map[parser.AgentType][]string{parser.AgentGemini: {previous}}}))
		})
		folderJSON, err := json.Marshal(t.TempDir())
		require.NoError(t, err)
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPut, "/api/v1/settings", strings.NewReader(fmt.Sprintf(`{"scan_dirs":{"gemini":[%s]}}`, folderJSON)))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		te.handler.ServeHTTP(w, req)
		assertStatus(t, w, http.StatusInternalServerError)
		var saved struct {
			Agents map[string]config.AgentDirectoryConfig `toml:"agents"`
		}
		_, err = toml.DecodeFile(filepath.Join(te.dataDir, "config.toml"), &saved)
		require.NoError(t, err)
		assert.Equal(t, []string{previous}, saved.Agents["gemini"].Dirs)
	})
}

func TestSettingsRejectsUnavailableNewScanFolder(t *testing.T) {
	t.Run("regular file is not a Gemini scan folder", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "sessions.json")
		require.NoError(t, os.WriteFile(path, []byte("fixture"), 0o600))
		te := setup(t)
		body, err := json.Marshal(map[string]any{"scan_dirs": map[string][]string{"gemini": {path}}})
		require.NoError(t, err)
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPut, "/api/v1/settings", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		te.handler.ServeHTTP(w, req)
		assertStatus(t, w, http.StatusBadRequest)
	})
	t.Run("provider database root", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), parser.GooseDBName)
		require.NoError(t, os.WriteFile(path, []byte("fixture"), 0o600))
		te := setup(t)
		body, err := json.Marshal(map[string]any{"scan_dirs": map[string][]string{"goose": {path}}})
		require.NoError(t, err)
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPut, "/api/v1/settings", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		te.handler.ServeHTTP(w, req)
		assertStatus(t, w, http.StatusOK)
	})
	t.Parallel()
	existing := filepath.Join(t.TempDir(), "old-missing")
	te := setupWithServerOpts(t, nil, func(cfg *config.Config) {
		require.NoError(t, cfg.SaveSettings(map[string]any{"agent_dirs": map[parser.AgentType][]string{parser.AgentGemini: {existing}}}))
	})
	put := func(dirs []string) *httptest.ResponseRecorder {
		body, err := json.Marshal(map[string]any{"scan_dirs": map[string][]string{"gemini": dirs}})
		require.NoError(t, err)
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPut, "/api/v1/settings", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		te.handler.ServeHTTP(w, req)
		return w
	}
	missing := filepath.Join(t.TempDir(), "missing")
	w := put([]string{existing, missing})
	assertStatus(t, w, http.StatusBadRequest)
	assertBodyContains(t, w, "scan folder")
	var response struct {
		Error string `json:"error"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
	assert.Contains(t, response.Error, missing)
	t.Run("unreadable", func(t *testing.T) {
		t.Parallel()
		unreadable := t.TempDir()
		require.NoError(t, os.Chmod(unreadable, 0))
		t.Cleanup(func() { _ = os.Chmod(unreadable, 0o700) })
		if file, err := os.Open(unreadable); err == nil {
			_ = file.Close()
			t.Skip("filesystem permits reading despite permissions")
		}
		te := setup(t)
		body, err := json.Marshal(map[string]any{"scan_dirs": map[string][]string{"gemini": {unreadable}}})
		require.NoError(t, err)
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPut, "/api/v1/settings", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		te.handler.ServeHTTP(w, req)
		assertStatus(t, w, http.StatusBadRequest)
		assertBodyContains(t, w, unreadable)
	})
	good := t.TempDir()
	assertStatus(t, put([]string{existing, good}), http.StatusOK)
	assertStatus(t, put([]string{good}), http.StatusOK)
}

func TestFrictionEnableCapability(t *testing.T) {
	restart := server.WithDaemonRestart(func(context.Context, config.Config) error { return nil })
	for _, tc := range []struct {
		name      string
		content   config.ArchiveContent
		restart   bool
		runner    bool
		enabled   bool
		remote    bool
		want      bool
		putStatus int
	}{
		{"full", config.ArchiveContentFull, true, false, false, false, true, http.StatusOK},
		{"transcripts", config.ArchiveContentTranscripts, true, false, false, false, true, http.StatusOK},
		{"usage", config.ArchiveContentUsage, true, false, false, false, false, http.StatusNotImplemented},
		{"no restart", config.ArchiveContentFull, false, false, false, false, false, http.StatusNotImplemented},
		{"runner active", config.ArchiveContentFull, true, true, true, false, false, http.StatusOK},
		{"enabled, no runner", config.ArchiveContentFull, true, false, true, false, true, http.StatusOK},
		{"remote caller without auth", config.ArchiveContentFull, true, false, false, true, false, http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var opts []server.Option
			restartedWithFriction := false
			if tc.restart {
				opts = append(opts, server.WithDaemonRestart(func(_ context.Context, cfg config.Config) error {
					restartedWithFriction = cfg.Friction.Enabled
					return nil
				}))
			}
			runner := &review.Runner{Loc: time.UTC, Now: time.Now, BackfillDays: 7}
			if tc.runner {
				opts = append(opts, server.WithFriction(runner, nil))
			}
			te := setupWithServerOpts(t, opts, func(cfg *config.Config) {
				cfg.ArchiveContent = tc.content
				cfg.Friction.Enabled = tc.enabled
			})
			runner.Store = te.db
			versionReq := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/version", nil)
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPut, "/api/v1/settings", strings.NewReader(`{"friction_enabled":true}`))
			req.Header.Set("Content-Type", "application/json")
			if tc.remote {
				versionReq.RemoteAddr = "203.0.113.9:4000"
				req.RemoteAddr = "203.0.113.9:4000"
			}
			versionResponse := httptest.NewRecorder()
			te.handler.ServeHTTP(versionResponse, versionReq)
			assertStatus(t, versionResponse, http.StatusOK)
			version := decode[server.VersionInfo](t, versionResponse)
			assert.Equal(t, tc.want, version.FrictionCanEnable)
			w := httptest.NewRecorder()
			te.handler.ServeHTTP(w, req)
			assertStatus(t, w, tc.putStatus)
			if tc.putStatus == http.StatusOK {
				w = te.post(t, "/api/v1/daemon/restart", "")
				assertStatus(t, w, http.StatusOK)
				if tc.want {
					assert.True(t, restartedWithFriction)
				}
			} else {
				_, err := os.Stat(filepath.Join(te.dataDir, "config.toml"))
				assert.True(t, os.IsNotExist(err))
			}
		})
	}
	t.Run("run date is checked before saving", func(t *testing.T) {
		past := time.Now().UTC().AddDate(0, 0, -3).Format(time.DateOnly)
		for _, tc := range []struct {
			name, body string
			status     int
		}{
			{"after tomorrow", `{"friction_enabled":true,"friction_run_date":"` + time.Now().UTC().AddDate(0, 0, 3).Format(time.DateOnly) + `"}`, http.StatusBadRequest},
			{"complete day", `{"friction_enabled":true,"friction_run_date":"` + past + `"}`, http.StatusOK},
		} {
			t.Run(tc.name, func(t *testing.T) {
				te := setupWithServerOpts(t, []server.Option{restart})
				req := httptest.NewRequestWithContext(t.Context(), http.MethodPut, "/api/v1/settings", strings.NewReader(tc.body))
				req.Header.Set("Content-Type", "application/json")
				w := httptest.NewRecorder()
				te.handler.ServeHTTP(w, req)
				assertStatus(t, w, tc.status)
				_, err := os.Stat(filepath.Join(te.dataDir, "config.toml"))
				assert.Equal(t, tc.status == http.StatusOK, err == nil)
			})
		}
	})
	t.Run("false is rejected", func(t *testing.T) {
		te := setupWithServerOpts(t, []server.Option{restart})
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPut, "/api/v1/settings", strings.NewReader(`{"friction_enabled":false}`))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		te.handler.ServeHTTP(w, req)
		assertStatus(t, w, http.StatusBadRequest)
		_, err := os.Stat(filepath.Join(te.dataDir, "config.toml"))
		assert.True(t, os.IsNotExist(err))
	})
}

func TestSearchLongTokenSnippet(t *testing.T) {
	te := setup(t)
	te.requireFTS(t)
	te.seedSession(t, "long-snippet", "project", 2)
	te.seedMessages(t, "long-snippet", 2, func(i int, m *db.Message) {
		if i == 1 {
			m.Content = "quartzmark " + strings.Repeat("x", 100000) + " tailmarker"
			m.ContentLength = len(m.Content)
		}
	})
	for _, query := range []string{"quartzmark", "tailmarker"} {
		t.Run(query, func(t *testing.T) {
			w := te.get(t, "/api/v1/search?q="+query+"&limit=1")
			assertStatus(t, w, http.StatusOK)
			resp := decode[searchResponse](t, w)
			require.Len(t, resp.Results, 1)
			hit := resp.Results[0]
			assert.LessOrEqual(t, len(hit.Snippet), 512)
			assert.Contains(t, hit.Snippet, "<mark>"+query+"</mark>")
			assert.Equal(t, 1, hit.Ordinal)
		})
	}
}

func TestMarkdownSessionExport_BlockVisibility(t *testing.T) {
	te := setup(t)
	te.seedSession(t, "visible-demo", "demo", 3)
	require.NoError(t, te.db.InsertMessages(t.Context(), []db.Message{
		{SessionID: "visible-demo", Ordinal: 0, Role: "user", Content: "visible prompt"},
		{SessionID: "visible-demo", Ordinal: 1, Role: "user", IsSystem: true, Content: "internal reminder"},
		{SessionID: "visible-demo", Ordinal: 2, Role: "assistant", Content: "visible reply"},
	}))
	visible := te.get(t, "/api/v1/sessions/visible-demo/md?visible=true")
	assertStatus(t, visible, http.StatusOK)
	assert.Contains(t, visible.Body.String(), "visible prompt")
	assert.NotContains(t, visible.Body.String(), "internal reminder")
	full := te.get(t, "/api/v1/sessions/visible-demo/md")
	assertStatus(t, full, http.StatusOK)
	assert.Contains(t, full.Body.String(), "visible prompt")
	assert.Contains(t, full.Body.String(), "internal reminder")
	hidden := te.get(t, "/api/v1/sessions/visible-demo/md?hide=user&hide=assistant")
	assertStatus(t, hidden, http.StatusOK)
	assert.NotContains(t, hidden.Body.String(), "<message")
	invalid := te.get(t, "/api/v1/sessions/visible-demo/md?hide=bogus")
	assertStatus(t, invalid, http.StatusBadRequest)
}

func TestUploadSession_PreservesToolCallsAndThinking(t *testing.T) {
	te := setup(t)
	const transcript = `{"type":"user","timestamp":"2026-01-01T00:00:00Z","message":{"role":"user","content":"List files"}}
{"type":"assistant","timestamp":"2026-01-01T00:00:01Z","message":{"role":"assistant","content":[{"type":"thinking","thinking":"Check the directory"},{"type":"tool_use","id":"call1","name":"Bash","input":{"command":"ls"}}]}}
{"type":"user","timestamp":"2026-01-01T00:00:02Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"call1","content":"example.txt"}]}}
{"type":"assistant","timestamp":"2026-01-01T00:00:03Z","message":{"role":"assistant","content":"One file."}}
`
	for _, output := range []string{"example.txt", "updated.txt"} {
		body := strings.Replace(transcript, "example.txt", output, 1)
		w := te.upload(t, "upload-tools.jsonl", body, "project=myproj&machine=remote")
		assertStatus(t, w, http.StatusOK)
		var response struct {
			Messages int `json:"messages"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
		assert.Equal(t, 3, response.Messages)
		msgs, err := te.db.GetAllMessages(t.Context(), "upload-tools")
		require.NoError(t, err)
		require.Len(t, msgs, 3)
		assert.Equal(t, "Check the directory", msgs[1].ThinkingText)
		require.Len(t, msgs[1].ToolCalls, 1)
		call := msgs[1].ToolCalls[0]
		assert.Equal(t, "Bash", call.ToolName)
		assert.Equal(t, output, call.ResultContent)
		assert.Equal(t, "One file.", msgs[2].Content)
	}
}

const toolResultTranscript = `{"type":"assistant","timestamp":"2026-01-01T00:00:01Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"call1","name":"Bash","input":{"command":"ls"}}]}}
{"type":"user","timestamp":"2026-01-01T00:00:02Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"call1","content":"example.txt"}]}}
`

func TestPermanentDeleteRemovesUnreferencedImages(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		route  string
		status int
	}{
		{"/api/v1/sessions/image/permanent", http.StatusNoContent},
		{"/api/v1/trash", http.StatusOK},
	} {
		t.Run(tc.route, func(t *testing.T) {
			t.Parallel()
			te := setup(t)
			te.db.SetAssetsDir(filepath.Join(te.dataDir, "assets"))
			te.db.SetToolResultImages(config.ToolResultImagesOffload)
			body := strings.Replace(toolResultTranscript, `"example.txt"`,
				`[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAEC"}}]`, 1)
			for _, id := range []string{"image", "shared"} {
				assertStatus(t, te.upload(t, id+".jsonl", body, "project=myproj"), http.StatusOK)
			}
			files, err := os.ReadDir(te.db.AssetsDir())
			require.NoError(t, err)
			require.Len(t, files, 1)
			path := filepath.Join(te.db.AssetsDir(), files[0].Name())
			url := "/api/v1/assets/" + files[0].Name()
			assertStatus(t, te.del(t, "/api/v1/sessions/shared"), http.StatusNoContent)
			assertStatus(t, te.del(t, "/api/v1/sessions/shared/permanent"), http.StatusNoContent)
			assertStatus(t, te.del(t, "/api/v1/sessions/image"), http.StatusNoContent)
			assertStatus(t, te.get(t, url), http.StatusOK)

			// An import can publish an image before writing its first reference.
			incoming := filepath.Join(te.db.AssetsDir(), strings.Repeat("b", 64)+".png")
			require.NoError(t, te.srv.SerializeArchiveWrite(t.Context(), func() error {
				require.NoError(t, os.WriteFile(incoming, []byte("incoming"), 0o600))
				assertStatus(t, te.del(t, tc.route), http.StatusConflict)
				require.FileExists(t, incoming)
				return nil
			}))
			assertStatus(t, te.del(t, tc.route), tc.status)
			assert.NoFileExists(t, path)
			assertStatus(t, te.get(t, url), http.StatusNotFound)
		})
	}
}

func TestUploadSession_ReuploadExpiresToolImage(t *testing.T) {
	t.Parallel()
	for _, shared := range []bool{false, true} {
		t.Run(fmt.Sprintf("sharedWithTrash=%t", shared), func(t *testing.T) {
			t.Parallel()
			te := setup(t)
			te.db.SetAssetsDir(t.TempDir())
			te.db.SetToolResultImages(config.ToolResultImagesOffload)
			body := strings.Replace(toolResultTranscript, `"example.txt"`,
				`[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAEC"}}]`, 1)
			upload := func(name string) {
				t.Helper()
				assertStatus(t, te.upload(t, name+".jsonl", body, "project=myproj"), http.StatusOK)
			}
			upload("image")
			files, err := os.ReadDir(te.db.AssetsDir())
			require.NoError(t, err)
			require.Len(t, files, 1)
			path := filepath.Join(te.db.AssetsDir(), files[0].Name())
			if shared {
				upload("other")
				require.NoError(t, te.db.SoftDeleteSession(t.Context(), "other"))
			}
			te.db.ToolPayloadRetentionDays = 30
			upload("image")
			msgs, err := te.db.GetAllMessages(t.Context(), "image")
			require.NoError(t, err)
			require.Len(t, msgs, 1)
			require.Len(t, msgs[0].ToolCalls, 1)
			require.Empty(t, msgs[0].ToolCalls[0].ResultContent)
			if shared {
				require.FileExists(t, path)
			} else {
				require.NoFileExists(t, path)
			}
		})
	}
}

func TestUploadSession_BlockedToolResult(t *testing.T) {
	te := setup(t)
	te.db.SetBlockedResultFilter(ingest.BlockedResultFilter([]string{"Bash"}), ingest.ComputeSignalsAndSecrets)
	w := te.upload(t, "blocked.jsonl", toolResultTranscript, "project=myproj&machine=remote")
	assertStatus(t, w, http.StatusOK)
	msgs, err := te.db.GetAllMessages(t.Context(), "blocked")
	require.NoError(t, err)
	require.Len(t, msgs, 1)
	require.Len(t, msgs[0].ToolCalls, 1)
	call := msgs[0].ToolCalls[0]
	assert.Empty(t, call.ResultContent)
	assert.Equal(t, len("example.txt"), call.ResultContentLength)
}

// Windows "Copy as path" surrounds a folder with quotes. Other hosts allow
// quotes in file names, so there the quoted text is not the folder.
func TestSettingsAcceptPathsCopiedFromWindows(t *testing.T) {
	t.Parallel()
	folder := t.TempDir()
	windows := runtime.GOOS == "windows"
	quoted, err := json.Marshal(` "` + folder + `" `)
	require.NoError(t, err)
	want := folder
	if !windows {
		want = `"` + folder + `"`
	}

	for name, body := range map[string]string{
		"project folder":    `{"sync_include_cwd_prefixes":[%s]}`,
		"agent scan folder": `{"scan_dirs":{"gemini":[%s]}}`,
		"agent home":        `{"agent_homes":{"codex":[%s]}}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			te := setup(t)
			w := te.put(t, "/api/v1/settings", fmt.Sprintf(body, quoted))
			// An agent home need not be absolute, so it is saved as typed.
			if !windows && name != "agent home" {
				assertStatus(t, w, http.StatusBadRequest)
				return
			}
			assertStatus(t, w, http.StatusOK)
			got := decode[struct {
				Folders   []string `json:"sync_include_cwd_prefixes"`
				Providers []struct {
					ID       string   `json:"id"`
					ScanDirs []string `json:"scan_dirs"`
					Homes    []string `json:"homes"`
				} `json:"session_providers"`
			}](t, w)
			saved := got.Folders
			for _, p := range got.Providers {
				if name == "agent scan folder" && p.ID == "gemini" {
					saved = p.ScanDirs
				}
				if name == "agent home" && p.ID == "codex" {
					saved = p.Homes
				}
			}
			assert.Equal(t, []string{want}, saved)
		})
	}

	// The settings screen removes a folder by its text, so a second copy
	// of a listed folder must not get its own row.
	t.Run("project folder listed twice", func(t *testing.T) {
		t.Parallel()
		te := setup(t)
		second := folder + " "
		if windows {
			second = `"` + folder + `"`
		}
		body, err := json.Marshal(map[string][]string{
			"sync_include_cwd_prefixes": {folder, second},
		})
		require.NoError(t, err)
		w := te.put(t, "/api/v1/settings", string(body))
		assertStatus(t, w, http.StatusOK)
		got := decode[struct {
			Folders []string `json:"sync_include_cwd_prefixes"`
		}](t, w)
		assert.Equal(t, []string{folder}, got.Folders)
	})

	t.Run("worktree folder", func(t *testing.T) {
		t.Parallel()
		te := setup(t)
		w := te.post(t, "/api/v1/settings/worktree-mappings",
			fmt.Sprintf(`{"path_prefix":%s,"project":"app"}`, quoted))
		assertStatus(t, w, http.StatusCreated)
		assert.Equal(t, filepath.ToSlash(want), decode[db.WorktreeProjectMapping](t, w).PathPrefix)
	})
}
