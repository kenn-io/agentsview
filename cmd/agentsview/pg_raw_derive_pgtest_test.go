//go:build pgtest

package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/postgres"
	"go.kenn.io/agentsview/internal/rawderive"
	"go.kenn.io/agentsview/internal/rawsync"
)

func TestHostedProvisionVectorGenerationFollowsArchiveContent(t *testing.T) {
	cfg, admin := hostedRuntimeConfig(t)
	_, err := admin.ExecContext(t.Context(), `CREATE EXTENSION IF NOT EXISTS vector SCHEMA public`)
	require.NoError(t, err)
	t.Setenv("AGENTSVIEW_DATA_DIR", cfg.DataDir)
	t.Setenv("AGENTSVIEW_PG_URL", "")
	t.Setenv("AGENTSVIEW_PG_SCHEMA", "")
	configText := fmt.Sprintf("archive_content = \"usage\"\n[pg.owner]\nurl = %q\nschema = %q\nraw_tenant = %q\n[vector]\nenabled = true\n", os.Getenv("TEST_PG_URL"), cfg.PG.Schema, cfg.PG.RawTenant)
	require.NoError(t, os.WriteFile(filepath.Join(cfg.DataDir, "config.toml"), []byte(configText), 0600))
	output, err := executeCommand(newPGHostedProvisionCommand(), "owner")
	require.NoError(t, err, output)
	var count int
	require.NoError(t, admin.QueryRowContext(t.Context(), `SELECT count(*) FROM vector_generations`).Scan(&count))
	assert.Zero(t, count)
	configText = fmt.Sprintf("archive_content = \"full\"\n[pg.owner]\nurl = %q\nschema = %q\nraw_tenant = %q\n[vector]\nenabled = true\n", os.Getenv("TEST_PG_URL"), cfg.PG.Schema, cfg.PG.RawTenant)
	require.NoError(t, os.WriteFile(filepath.Join(cfg.DataDir, "config.toml"), []byte(configText), 0600))
	output, err = executeCommand(newPGHostedProvisionCommand(), "owner")
	require.NoError(t, err, output)
	require.NoError(t, admin.QueryRowContext(t.Context(), `SELECT count(*) FROM vector_generations`).Scan(&count))
	assert.Equal(t, 1, count)
}

func hostedRuntimeConfig(t *testing.T) (config.Config, *sql.DB) {
	t.Helper()
	dsn := os.Getenv("TEST_PG_URL")
	if dsn == "" {
		t.Skip("TEST_PG_URL not configured")
	}
	nonce := make([]byte, 16)
	_, err := rand.Read(nonce)
	require.NoError(t, err)
	suffix := hex.EncodeToString(nonce)
	schema := "runtime_test_" + suffix
	role := schema + "_role"
	admin, err := postgres.Open(t.Context(), dsn, schema, false)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := admin.ExecContext(context.WithoutCancel(t.Context()), `DROP SCHEMA "`+schema+`" CASCADE;DROP ROLE "`+role+`"`)
		assert.NoError(t, err)
		assert.NoError(t, admin.Close())
	})
	require.NoError(t, postgres.EnsureHostedTenant(t.Context(), admin, schema, "tenant-runtime"))
	password := make([]byte, 32)
	_, err = rand.Read(password)
	require.NoError(t, err)
	_, err = admin.ExecContext(t.Context(), `CREATE ROLE "`+role+`" LOGIN NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE NOINHERIT PASSWORD '`+hex.EncodeToString(password)+`';GRANT USAGE ON SCHEMA "`+schema+`" TO "`+role+`";GRANT SELECT,INSERT,UPDATE,DELETE ON ALL TABLES IN SCHEMA "`+schema+`" TO "`+role+`";GRANT USAGE ON ALL SEQUENCES IN SCHEMA "`+schema+`" TO "`+role+`"`)
	require.NoError(t, err)
	u, err := url.Parse(dsn)
	require.NoError(t, err)
	u.User = url.UserPassword(role, hex.EncodeToString(password))
	cfg := config.Config{DataDir: t.TempDir(), Host: "127.0.0.1", Port: 0, RequireAuth: true, AuthToken: "synthetic-test-token", CursorSecret: "c3ludGhldGljLWN1cnNvci1zZWNyZXQ=", NoBrowser: true, PG: config.PGConfig{URL: u.String(), Schema: schema, RawTenant: "tenant-runtime"}}
	return cfg, admin
}

func TestHostedRuntimePreparationOffRetainsPublicReads(t *testing.T) {
	cfg, _ := hostedRuntimeConfig(t)
	// An occupied custody path makes any eager repository open fail decisively.
	require.NoError(t, os.WriteFile(filepath.Join(cfg.DataDir, pgRawSyncDataDirectory), []byte("occupied"), 0600))
	startup, err := prepareReplicaServeImpl(t.Context(), pgReplica{}, cfg, "", nil, false)
	require.NoError(t, err)
	require.NotNil(t, startup.startWorker)
	startup.cleanup()
	startup.cleanup()
	store, closeStore, err := openPGReadStore(t.Context(), cfg, cfg.PG)
	require.NoError(t, err)
	defer closeStore()
	_, ok := store.(*postgres.HostedStore)
	require.True(t, ok)
	cfg.PG.RawTenant = ""
	_, err = prepareReplicaServeImpl(t.Context(), pgReplica{}, cfg, "", nil, false)
	require.ErrorContains(t, err, "raw_tenant")
}

func TestHostedPricingWorkerReadinessAndShutdown(t *testing.T) {
	entered := make(chan struct{})
	canceled := make(chan struct{})
	release := make(chan struct{})
	var enteredOnce, canceledOnce, releaseOnce sync.Once
	withPricingCatalogTransport(t, pricingCatalogTransport{before: func(req *http.Request) {
		enteredOnce.Do(func() { close(entered) })
		<-req.Context().Done()
		canceledOnce.Do(func() { close(canceled) })
		<-release
	}})
	cfg, _ := hostedRuntimeConfig(t)
	startup, err := prepareReplicaServeImpl(t.Context(), pgReplica{}, cfg, "", nil, false)
	require.NoError(t, err)
	t.Cleanup(func() {
		releaseOnce.Do(func() { close(release) })
		startup.cleanup()
	})
	select {
	case <-entered:
		t.Fatal("pricing fetch started before readiness")
	default:
	}

	startup.startWorker()
	select {
	case <-entered:
	case <-time.After(30 * time.Second):
		t.Fatal("pricing fetch did not start")
	}
	request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/ping", nil)
	request.Header.Set("Authorization", "Bearer "+cfg.AuthToken)
	response := httptest.NewRecorder()
	startup.srv.Handler().ServeHTTP(response, request)
	require.Equal(t, http.StatusOK, response.Code)

	stopped := make(chan struct{})
	go func() {
		startup.cleanup()
		close(stopped)
	}()
	select {
	case <-canceled:
	case <-time.After(30 * time.Second):
		t.Fatal("shutdown did not cancel the pricing fetch")
	}
	select {
	case <-stopped:
		t.Fatal("shutdown returned before the pricing fetch finished")
	case <-time.After(time.Second): //nolint:kennlint // deadlinetest: the transport holds the canceled fetch until release
	}
	releaseOnce.Do(func() { close(release) })
	select {
	case <-stopped:
	case <-time.After(30 * time.Second):
		t.Fatal("shutdown did not join the pricing worker")
	}
}

func TestHostedRuntimeHealthRequiresStatusToken(t *testing.T) {
	cfg, admin := hostedRuntimeConfig(t)
	authStore, err := postgres.NewTenantRawDeviceAuthStore(admin, cfg.PG.RawTenant)
	require.NoError(t, err)
	auth, err := rawsync.NewDeviceAuthService(authStore, time.Minute)
	require.NoError(t, err)
	device, err := auth.EnrollDevice(t.Context(), cfg.PG.RawTenant, "synthetic device")
	require.NoError(t, err)
	statusToken, err := auth.IssueToken(t.Context(), device.Identity.DeviceID, device.Credential, rawsync.ScopeStatus)
	require.NoError(t, err)
	uploadToken, err := auth.IssueToken(t.Context(), device.Identity.DeviceID, device.Credential, rawsync.ScopeUpload)
	require.NoError(t, err)
	startup, err := prepareReplicaServeImpl(t.Context(), pgReplica{}, cfg, "", nil, false)
	require.NoError(t, err)
	t.Cleanup(startup.cleanup)

	for _, tc := range []struct {
		name, token, query string
		wantStatus         int
	}{
		{"status", statusToken.Token, "max_attempts=5&stale_after_seconds=3600", http.StatusOK},
		{"upload", uploadToken.Token, "max_attempts=5&stale_after_seconds=3600", http.StatusUnauthorized},
		{"viewer", cfg.AuthToken, "max_attempts=5&stale_after_seconds=3600", http.StatusUnauthorized},
		{"anonymous", "", "max_attempts=5&stale_after_seconds=3600", http.StatusUnauthorized},
		{"overflow attempts", statusToken.Token, "max_attempts=4294967297&stale_after_seconds=3600", http.StatusBadRequest},
		{"zero attempts", statusToken.Token, "max_attempts=0&stale_after_seconds=3600", http.StatusBadRequest},
		{"negative window", statusToken.Token, "max_attempts=5&stale_after_seconds=-1", http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := httptest.NewRequestWithContext(t.Context(), http.MethodGet,
				"http://127.0.0.1/api/v1/raw-sync/health?"+tc.query, nil)
			if tc.token != "" {
				request.Header.Set("Authorization", "Bearer "+tc.token)
			}
			response := httptest.NewRecorder()
			startup.srv.Handler().ServeHTTP(response, request)
			require.Equal(t, tc.wantStatus, response.Code, response.Body.String())
			if tc.wantStatus == http.StatusOK {
				var report rawsync.JobHealthReport
				require.NoError(t, json.Unmarshal(response.Body.Bytes(), &report))
				assert.EqualValues(t, 5, report.MaxAttempts)
				assert.EqualValues(t, 3600, report.StaleAfterSeconds)
			}
		})
	}
}

func TestHostedRuntimePreparationSandboxAndIdle(t *testing.T) {
	withPricingCatalogTransport(t, pricingCatalogTransport{})
	cfg, _ := hostedRuntimeConfig(t)
	cfg.PG.RawDerivation = true
	p, err := rawderive.NewSubprocessParser(5 * time.Second)
	require.NoError(t, err)
	supported := p.Preflight(t.Context()) == nil
	if !supported && os.Getenv("RAW_SANDBOX_REQUIRED") == "1" {
		t.Fatal("mandatory sandbox unavailable")
	}
	require.NoError(t, os.WriteFile(filepath.Join(cfg.DataDir, pgRawSyncDataDirectory), []byte("occupied"), 0600))
	startup, err := prepareReplicaServeImpl(t.Context(), pgReplica{}, cfg, "", nil, false)
	if !supported {
		require.ErrorIs(t, err, rawderive.ErrSandboxUnavailable)
		return
	}
	require.NoError(t, err)
	defer startup.cleanup()
	require.NotNil(t, startup.startWorker)
	startup.startWorker()
	// This cancellation joins the real empty queue/maintenance pass. Occupied
	// custody proves startup and empty work have no repository dependency.
	startup.cleanup()
}

// This gate executes the actual hosted startup worker and parser child. It is
// mandatory on the Linux isolation runner; the local restricted host skips it.
func TestHostedRuntimeDerivesAcceptedSource(t *testing.T) {
	p, err := rawderive.NewSubprocessParser(5 * time.Second)
	require.NoError(t, err)
	if err = p.Preflight(t.Context()); err != nil {
		if os.Getenv("RAW_SANDBOX_REQUIRED") == "1" {
			t.Fatal(err)
		}
		t.Skip("kernel isolation unavailable")
	}
	cfg, _ := hostedRuntimeConfig(t)
	cfg.PG.RawDerivation = true
	cfg.PG.RawPollSeconds = 1
	startup, err := prepareReplicaServeImpl(t.Context(), pgReplica{}, cfg, "", nil, false)
	require.NoError(t, err)
	defer startup.cleanup()
	database, err := postgres.OpenHosted(t.Context(), cfg.PG.URL, cfg.PG.Schema, cfg.PG.RawTenant, false)
	require.NoError(t, err)
	defer database.Close()
	authStore, err := postgres.NewTenantRawDeviceAuthStore(database, cfg.PG.RawTenant)
	require.NoError(t, err)
	auth, err := rawsync.NewDeviceAuthService(authStore, time.Minute)
	require.NoError(t, err)
	enrolled, err := auth.EnrollDevice(t.Context(), cfg.PG.RawTenant, "synthetic device")
	require.NoError(t, err)
	request := func(method, path, token, kind string, body []byte) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(t.Context(), method, "http://127.0.0.1"+path, bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", kind)
		req.Header.Set("X-AgentsView-Device-ID", enrolled.Identity.DeviceID)
		req.Header.Set("Upload-Offset", "0")
		rec := httptest.NewRecorder()
		startup.srv.Handler().ServeHTTP(rec, req)
		return rec
	}
	tokenResponse := request("POST", "/api/v1/raw-sync/tokens", enrolled.Credential, "application/json", []byte(`{"scopes":["upload","commit"]}`))
	require.Equal(t, 200, tokenResponse.Code)
	var token struct{ Token string }
	require.NoError(t, json.Unmarshal(tokenResponse.Body.Bytes(), &token))
	body := hostedRuntimeClaudeFixture()
	digest := sha256.Sum256(body)
	ref := rawsync.ObjectRef{SHA256: hex.EncodeToString(digest[:]), Length: int64(len(body))}
	encoded, err := json.Marshal(map[string]any{"provider": "claude", "object": ref})
	require.NoError(t, err)
	uploadResponse := request("POST", "/api/v1/raw-sync/uploads", token.Token, "application/json", encoded)
	require.Contains(t, []int{200, 201}, uploadResponse.Code)
	var upload struct {
		UploadID string `json:"upload_id"`
	}
	require.NoError(t, json.Unmarshal(uploadResponse.Body.Bytes(), &upload))
	require.NotEmpty(t, upload.UploadID)
	appended := request("PATCH", "/api/v1/raw-sync/uploads/"+upload.UploadID, token.Token, "application/octet-stream", body)
	require.Equal(t, 200, appended.Code)
	manifest := rawsync.Manifest{SchemaVersion: rawsync.ManifestSchemaVersion, Provider: parser.AgentClaude, ConfiguredRootID: "root", SourceKey: "/canonical/project/runtime-session.jsonl", CaptureID: "runtime-capture", CapturedAt: time.Now().UTC(), Kind: rawsync.ManifestSnapshot, Entries: []rawsync.Entry{{Path: "project/runtime-session.jsonl", Type: "file", Length: ref.Length, Objects: []rawsync.ObjectRef{ref}}}}
	encoded, err = json.Marshal(manifest)
	require.NoError(t, err)
	accepted := request("POST", "/api/v1/raw-sync/manifests", token.Token, "application/json", encoded)
	require.Equal(t, 200, accepted.Code, accepted.Body.String())
	var attempts, generation int
	require.NoError(t, database.QueryRowContext(t.Context(), `SELECT attempt_count,projection_generation FROM raw_ingest_jobs`).Scan(&attempts, &generation))
	assert.Zero(t, attempts)
	assert.Equal(t, 1, generation)
	var processingVersion string
	require.NoError(t, database.QueryRowContext(t.Context(), `SELECT processing_version FROM raw_ingest_jobs`).Scan(&processingVersion))
	assert.Equal(t, rawProcessingVersion(), processingVersion)
	ctx, cancel := context.WithCancel(startup.ctx)
	startup.ctx = ctx
	defer cancel()
	finished := make(chan error, 1)
	go func() { finished <- runPreparedReplicaServe("pg", startup) }()
	defer func() {
		cancel()
		select {
		case err := <-finished:
			require.NoError(t, err)
		case <-time.After(10 * time.Second):
			t.Error("hosted runtime did not join")
		}
	}()
	require.Eventually(t, func() bool {
		var state string
		err := database.QueryRowContext(t.Context(), `SELECT state FROM raw_ingest_jobs`).Scan(&state)
		return err == nil && state == "complete"
	}, 20*time.Second, 50*time.Millisecond)
	store, err := postgres.NewHostedStore(t.Context(), cfg.PG.URL, cfg.PG.Schema, cfg.PG.RawTenant, false)
	require.NoError(t, err)
	defer store.Close()
	messages, err := store.GetMessages(t.Context(), "runtime-session", 0, 10, true)
	require.NoError(t, err)
	require.Len(t, messages, 2)
	assert.Equal(t, "hello runtime", messages[0].Content)
	assert.Equal(t, "hello viewer", messages[1].Content)
}

func TestHostedRuntimeRejectsMissingPublicationPrivilegesBeforeReadiness(t *testing.T) {
	cfg, admin := hostedRuntimeConfig(t)
	endpoint, err := url.Parse(cfg.PG.URL)
	require.NoError(t, err)
	role := endpoint.User.Username()
	control, err := prepareReplicaServeImpl(t.Context(), pgReplica{}, cfg, "", nil, false)
	require.NoError(t, err)
	control.cleanup()
	cfg.PG.RawDerivation = true
	for _, tc := range []struct{ object, privilege, kind string }{
		{"session_sources", "DELETE", "TABLE"}, {"raw_session_links", "DELETE", "TABLE"}, {"tool_result_events", "INSERT", "TABLE"}, {"usage_events", "INSERT", "TABLE"}, {"secret_findings", "INSERT", "TABLE"}, {"starred_sessions", "INSERT", "TABLE"}, {"pinned_messages", "UPDATE", "TABLE"},
		{"tool_calls_id_seq", "USAGE", "SEQUENCE"}, {"tool_result_events_id_seq", "USAGE", "SEQUENCE"}, {"usage_events_id_seq", "USAGE", "SEQUENCE"}, {"pinned_messages_id_seq", "USAGE", "SEQUENCE"},
	} {
		t.Run(tc.object+"_"+tc.privilege, func(t *testing.T) {
			_, err := admin.ExecContext(t.Context(), `REVOKE `+tc.privilege+` ON `+tc.kind+` "`+tc.object+`" FROM "`+role+`"`)
			require.NoError(t, err)
			defer func() {
				_, err := admin.ExecContext(t.Context(), `GRANT `+tc.privilege+` ON `+tc.kind+` "`+tc.object+`" TO "`+role+`"`)
				require.NoError(t, err)
			}()
			startup, err := prepareReplicaServeImpl(t.Context(), pgReplica{}, cfg, "", nil, false)
			if err == nil {
				startup.cleanup()
			}
			require.ErrorContains(t, err, "privileges")
			require.Nil(t, startup.startWorker)
			var attempts int
			require.NoError(t, admin.QueryRowContext(t.Context(), `SELECT COALESCE(sum(attempt_count),0) FROM raw_ingest_jobs`).Scan(&attempts))
			assert.Zero(t, attempts)
		})
	}
}
