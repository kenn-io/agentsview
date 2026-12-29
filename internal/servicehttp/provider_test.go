package servicehttp

import (
	"context"
	"encoding/json/v2"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/environ"
)

// Run this test in a child so the actual stdin, stdout, stderr and exit code
// are part of the contract. The helper records only its incoming request.
func TestProviderProcess(t *testing.T) {
	t.Parallel()
	i := slices.Index(os.Args, "--")
	if i < 0 || len(os.Args) != i+4 || os.Args[i+3] != "$HOME literal argument" {
		return
	}
	mode, log := os.Args[i+1], os.Args[i+2]
	data, err := io.ReadAll(os.Stdin)
	require.NoError(t, err)
	var req map[string]any
	require.NoError(t, json.Unmarshal(data, &req))
	file, err := os.OpenFile(log, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	require.NoError(t, err)
	_, err = fmt.Fprintln(file, string(data))
	require.NoError(t, err)
	require.NoError(t, file.Close())
	fmt.Fprint(os.Stderr, "secret-diagnostic")
	switch mode {
	case "deny":
		fmt.Printf(`{"version":1,"operation":%q,"request_id":%q,"status":"sign_in_required","reason":"no_current_sign_in"}`, req["operation"], req["request_id"])
		os.Exit(0)
	case "invalid":
		fmt.Print("secret-stdout")
		os.Exit(2)
	case "malformed":
		fmt.Print("secret-stdout")
		os.Exit(0)
	}
	id, gen, token := "11111111-1111-4111-8111-111111111111", 1, "first-token"
	if req["operation"] == "renew" {
		id, gen, token = "22222222-2222-4222-8222-222222222222", 2, "next-token"
	}
	response := fmt.Sprintf(`{"version":1,"operation":%q,"request_id":%q,"endpoint":%q,"status":"ready","credential_id":%q,"credential_generation":%d,"issued_at":"2025-01-01T00:00:00Z","expires_at":"2025-01-01T00:05:00Z","credential":{"type":"bearer","token":%q}}`, req["operation"], req["request_id"], req["endpoint"], id, gen, token)
	switch mode {
	case "oversize":
		response += strings.Repeat(" ", 16385-len(response))
	case "limit":
		response += strings.Repeat(" ", 16384-len(response))
	}
	fmt.Print(response)
	if mode == "fail" {
		os.Exit(1)
	}
	os.Exit(0)
}

func providerCommand(mode, log string) []string {
	return []string{os.Args[0], "-test.run=^TestProviderProcess$", "--", mode, log, "$HOME literal argument"}
}

func TestProviderExchangeAndRenewal(t *testing.T) {
	t.Parallel()
	log := filepath.Join(t.TempDir(), "requests")
	p := &credentialProvider{busy: make(chan struct{}, 1), endpoint: "https://hub.example/view", argv: providerCommand("limit", log)}
	ctx := t.Context()
	var wg sync.WaitGroup
	var results [6]struct {
		lease *providerLease
		err   error
	}
	for i := range results {
		wg.Go(func() {
			results[i].lease, results[i].err = p.credential(ctx)
		})
	}
	wg.Wait()
	for _, result := range results {
		require.NoError(t, result.err)
		require.NotNil(t, result.lease)
		assert.Equal(t, "first-token", result.lease.Credential.Token)
	}
	started := p.held.started
	assert.True(t, p.held.usable(started.Add(269*time.Second)))
	assert.False(t, p.held.usable(started.Add(270*time.Second)))
	p.held.started = started.Add(-5 * time.Minute)
	token, err := p.credential(ctx)
	require.NoError(t, err)
	assert.Equal(t, "next-token", token.Credential.Token)
	data, err := os.ReadFile(log)
	require.NoError(t, err)
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	require.Len(t, lines, 2)
	var first, second map[string]any
	require.NoError(t, json.Unmarshal([]byte(lines[0]), &first))
	require.NoError(t, json.Unmarshal([]byte(lines[1]), &second))
	assert.Equal(t, map[string]any{
		"version": float64(1), "request_id": first["request_id"],
		"operation": "authorize", "endpoint": "https://hub.example/view",
	}, first)
	assert.Equal(t, map[string]any{
		"version": float64(1), "request_id": second["request_id"],
		"operation": "renew", "endpoint": "https://hub.example/view",
		"previous_request_id": first["request_id"],
		"credential_id":       "11111111-1111-4111-8111-111111111111", "expected_generation": float64(1),
	}, second)
	assert.NotEqual(t, first["request_id"], second["request_id"])
	for _, req := range []map[string]any{first, second} {
		_, err := uuid.Parse(req["request_id"].(string))
		require.NoError(t, err)
	}
	p.held.ExpiresAt = p.held.IssuedAt.Add(20 * time.Second)
	assert.True(t, p.held.usable(p.held.started.Add(9*time.Second)))
	assert.False(t, p.held.usable(p.held.started.Add(10*time.Second)))
}

func TestProviderFailures(t *testing.T) {
	t.Parallel()
	for mode, want := range map[string]string{"fail": "provider failed", "invalid": "rejected its input", "deny": "sign_in_required", "oversize": "provider failed", "malformed": "invalid response"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			p := &credentialProvider{busy: make(chan struct{}, 1), endpoint: "https://hub.example", argv: providerCommand(mode, filepath.Join(t.TempDir(), "requests"))}
			token, err := p.credential(t.Context())
			require.ErrorContains(t, err, want)
			assert.Empty(t, token)
			assert.NotContains(t, err.Error(), "secret-")
			assert.NotContains(t, err.Error(), "first-token")
		})
	}
}

func TestProviderRejectsInvalidDecisions(t *testing.T) {
	t.Parallel()
	const ready = `{"version":1,"operation":"renew","request_id":"33333333-3333-4333-8333-333333333333","endpoint":"https://hub.example","status":"ready","credential_id":"22222222-2222-4222-8222-222222222222","credential_generation":2,"issued_at":"2025-01-01T00:00:00Z","expires_at":"2025-01-01T00:05:00Z","credential":{"type":"bearer","token":"secret-token"}}`
	req := providerRequest{
		Version: 1, Operation: "renew",
		RequestID:          uuid.MustParse("33333333-3333-4333-8333-333333333333"),
		Endpoint:           "https://hub.example",
		CredentialID:       uuid.MustParse("11111111-1111-4111-8111-111111111111"),
		ExpectedGeneration: 1,
	}
	for from, to := range map[string]string{
		"33333333": "33333334", "22222222-2222-4222-8222-222222222222": "11111111-1111-4111-8111-111111111111",
		"renew": "authorize", "hub.example": "other.example", "00:05:00": "00:00:00", "bearer": "basic", "secret-token": "bad token", `"credential_generation":2`: `"credential_generation":1`,
		`"version":1`: `"version":1,"version":1`, `"status"`: `"extra":null,"status"`, `"secret-token"`: "null", "}}": "}} {}",
	} {
		resp, err := decodeProviderResponse([]byte(strings.Replace(ready, from, to, 1)), req)
		require.ErrorIs(t, err, errProviderResponse, from)
		assert.Empty(t, resp.Credential.Token)
	}
}

func TestRemoteProviderLimitsAndCancellation(t *testing.T) {
	t.Parallel()
	log := filepath.Join(t.TempDir(), "requests")
	p := &credentialProvider{busy: make(chan struct{}, 1), endpoint: "https://hub.example/" + strings.Repeat("a", 16384), argv: providerCommand("limit", log)}
	_, err := p.credential(t.Context())
	require.ErrorContains(t, err, "oversized")
	p.busy <- struct{}{}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = p.credential(ctx)
	require.ErrorIs(t, err, context.Canceled)
	assert.NoFileExists(t, log)
}

func TestRemoteProviderRedirectAndOrigin(t *testing.T) {
	t.Parallel()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		assert.Equal(t, "Bearer first-token", r.Header.Get("Authorization"))
		assert.Equal(t, "/view/api/v1/version", r.URL.Path)
		http.Redirect(w, r, "/view/redirected", http.StatusFound)
	}))
	t.Cleanup(srv.Close)
	server, log := testProviderServer(t, srv.URL)
	for _, target := range []string{srv.URL + "/other", srv.URL + "/view/../outside", "https://other.example/view/api/v1/version"} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, target, nil)
		require.NoError(t, err)
		resp, err := server.Client(0).Do(req)
		if resp != nil {
			resp.Body.Close()
		}
		require.ErrorContains(t, err, "outside configured remote")
	}
	assert.NoFileExists(t, log)
	_, err := server.Probe(t.Context())
	require.Error(t, err)
	assert.Equal(t, int32(1), hits.Load())
}

func testProviderServer(t *testing.T, endpoint string) (Server, string) {
	t.Helper()
	dir := t.TempDir()
	log := filepath.Join(dir, "requests")
	argv, err := json.Marshal(providerCommand("ready", log))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), fmt.Appendf(nil, "[remote]\nurl='%s/view'\ncredential_provider=%s\n", endpoint, argv), 0o600))
	cfg, err := config.From(environ.Of(map[string]string{"HOME": dir, "USERPROFILE": dir, "AGENTSVIEW_DATA_DIR": dir})).LoadRemote()
	require.NoError(t, err)
	server, err := NewRemoteServer(cfg, "")
	require.NoError(t, err)
	return server, log
}

func TestProviderPreservesRequestAuthorization(t *testing.T) {
	t.Parallel()
	mux := http.NewServeMux()
	mux.HandleFunc("/view/explicit", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, []string{"Bearer caller-token"}, r.Header.Values("Authorization"))
		w.WriteHeader(http.StatusUnauthorized)
	})
	mux.HandleFunc("/view/api/v1/version", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer first-token", r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"api_version":77}`)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	server, log := testProviderServer(t, srv.URL)
	// A 401 for the caller's token must neither start the helper nor
	// invalidate a credential already cached by a previous probe.
	for i := range 2 {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/explicit", nil)
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer caller-token")
		resp, err := server.Client(0).Do(req)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		require.Equal(t, http.StatusUnauthorized, resp.StatusCode)
		if i == 0 {
			assert.NoFileExists(t, log)
		}
		_, err = server.Probe(t.Context())
		require.NoError(t, err)
	}
	data, err := os.ReadFile(log)
	require.NoError(t, err)
	assert.Equal(t, 1, strings.Count(string(data), "\n"))
}

func TestProviderSuppliesAuthorizationBeforeSigning(t *testing.T) {
	t.Setenv("AGENTSVIEW_SERVER_TOKEN", "")
	srv := signedReaderServer(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer first-token", r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"api_version":77}`)
	})
	server, err := NewRemoteServer(config.RemoteConfig{
		URL:                srv.URL,
		Certificate:        string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})),
		CredentialProvider: providerCommand("ready", filepath.Join(t.TempDir(), "requests")),
	}, "")
	require.NoError(t, err)
	caps, err := server.Probe(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 77, caps.APIVersion)
}

func TestProviderRenewsAfterUnauthorized(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch calls.Add(1) {
		case 1:
			assert.Equal(t, "Bearer first-token", r.Header.Get("Authorization"))
			w.WriteHeader(http.StatusUnauthorized)
		default:
			assert.Equal(t, "Bearer next-token", r.Header.Get("Authorization"))
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"api_version":77}`)
		}
	}))
	t.Cleanup(srv.Close)
	server, _ := testProviderServer(t, srv.URL)
	_, err := server.Probe(t.Context())
	require.Error(t, err)
	assert.Equal(t, int32(1), calls.Load())
	caps, err := server.Probe(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 77, caps.APIVersion)
	assert.Equal(t, int32(2), calls.Load())
}
