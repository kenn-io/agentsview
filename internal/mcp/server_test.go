package mcp

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/mcptoolschema"

	"go.kenn.io/agentsview/internal/apiclient"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/integrations/docbank"
	"go.kenn.io/agentsview/internal/service"
	"go.kenn.io/agentsview/internal/servicehttp"
)

// newInMemoryPair connects a real MCP client to srv over an in-memory
// transport, returning both sessions. The caller closes the client and
// waits on the server session.
func newInMemoryPair(
	t *testing.T, srv *mcp.Server,
) (*mcp.ServerSession, *mcp.ClientSession) {
	t.Helper()
	ctx := t.Context()
	st, ct := mcp.NewInMemoryTransports()
	ss, err := srv.Connect(ctx, st, nil)
	require.NoError(t, err)
	client := mcp.NewClient(
		&mcp.Implementation{Name: "test-client", Version: "v0"}, nil)
	cs, err := client.Connect(ctx, ct, nil)
	require.NoError(t, err)
	return ss, cs
}

// withTestDocbank configures Docbank at an address nothing listens on, enough to advertise the lookup tool.
func withTestDocbank() service.DirectBackendOption {
	return service.WithDocbank(docbank.New(config.DocbankIntegration{URL: "http://127.0.0.1:1", APIKeyEnv: "DOCBANK_TEST_KEY"}))
}

func callParams(name string, args map[string]any) *mcp.CallToolParams {
	return &mcp.CallToolParams{Name: name, Arguments: args}
}

func TestNewServer_RegistersReadOnlyTools(t *testing.T) {
	d := dbtest.OpenTestDB(t)
	srv := newServer(ServeOptions{
		Service: service.NewDirectBackend(d, nil, withTestDocbank()),
		Now:     func() time.Time { return fixedNow },
	})
	require.NotNil(t, srv)

	tools := listCatalog(t, srv)
	require.Len(t, tools.Tools, 30)
	for _, tl := range tools.Tools {
		require.NotNil(t, tl.Annotations, "tool %s missing annotations", tl.Name)
		require.True(t, tl.Annotations.ReadOnlyHint,
			"tool %s should be annotated read-only", tl.Name)
	}
}

func TestNewServer_ToolSchemas(t *testing.T) {
	for _, profile := range []Profile{ProfileFull, ProfileMemory} {
		t.Run(string(profile), func(t *testing.T) {
			d := dbtest.OpenTestDB(t)
			svc := service.NewDirectBackend(d, nil, withTestDocbank())
			if profile == ProfileFull {
				require.True(t, service.SupportsRecallQueries(svc))
				require.True(t, service.SupportsFileReferences(svc))
				require.True(t, service.SupportsFriction(svc))
			}
			srv := newServer(ServeOptions{
				Service: svc,
				Profile: profile,
				Now:     func() time.Time { return fixedNow },
			})
			require.NoError(t, mcptoolschema.Check(t.Context(), srv))
		})
	}
}

func TestNewServer_MemoryProfileRegistersOnlyEvidenceTools(t *testing.T) {
	d := dbtest.OpenTestDB(t)
	srv := newServer(ServeOptions{
		Service: service.NewDirectBackend(d, nil),
		Profile: ProfileMemory,
		Now:     func() time.Time { return fixedNow },
	})

	tools := listCatalog(t, srv)
	require.Len(t, tools.Tools, 5)
	names := make([]string, 0, len(tools.Tools))
	for _, tool := range tools.Tools {
		names = append(names, tool.Name)
		require.NotNil(t, tool.Annotations, "tool %s missing annotations", tool.Name)
		assert.True(t, tool.Annotations.ReadOnlyHint,
			"tool %s should be annotated read-only", tool.Name)
		if tool.Name == ToolSearchContent {
			assert.NotContains(t, tool.Description, ToolSearchSessions,
				"memory-profile tools must not refer to unavailable tools")
		}
	}
	assert.ElementsMatch(t, []string{ToolSkills, ToolSearchContent, ToolGetMessages, ToolGetMemoryStatus, ToolGetCompactionSummaries}, names)
}

func TestNewServer_Instructions(t *testing.T) {
	for _, tc := range []struct {
		name    string
		profile Profile
	}{{"default", ""}, {"memory", ProfileMemory}} {
		t.Run(tc.name, func(t *testing.T) {
			d := dbtest.OpenTestDB(t)
			st, ct := newInMemoryPair(t, newServer(ServeOptions{Service: service.NewDirectBackend(d, nil), Profile: tc.profile}))
			defer func() {
				require.NoError(t, ct.Close())
				require.NoError(t, st.Wait())
			}()
			instructions := ct.InitializeResult().Instructions
			assert.Contains(t, instructions, "Use returned web_url values when linking to recorded sessions.")
			assert.Contains(t, instructions, ToolSkills)
			if tc.profile == ProfileMemory {
				return
			}
			catalog, err := ct.ListTools(t.Context(), nil)
			require.NoError(t, err)
			for _, route := range []struct {
				text string
				tool string
				args []string
			}{
				{"search_content with mode hybrid", ToolSearchContent, nil},
				{"search_sessions for keywords", ToolSearchSessions, nil},
				{"search_sessions with its name as query", ToolSearchSessions, []string{"query"}},
				{"list_sessions with pr=owner/repo#N, include_one_shot and include_automated true", ToolListSessions, []string{"pr", "include_one_shot", "include_automated"}},
				{"search_content with mode regex and each pattern", ToolSearchContent, []string{"mode", "pattern", "include_active", "include_one_shot", "include_automated", "current_session_id", "cursor"}},
				{"get_session_overview, then", ToolGetSessionOverview, nil},
				{"get_tool_calls", ToolGetToolCalls, nil},
				{"get_messages", ToolGetMessages, nil},
				{"get_child_sessions", ToolGetChildSessions, nil},
				{"list_sessions with active_since", ToolListSessions, []string{"active_since"}},
			} {
				assert.Contains(t, instructions, route.text)
				if len(route.args) == 0 {
					continue
				}
				var line string
				for candidate := range strings.SplitSeq(instructions, "\n") {
					if strings.Contains(candidate, route.text) {
						line = candidate
						break
					}
				}
				for _, arg := range route.args {
					assert.Regexp(t, `\b`+arg+`\b`, line, "%s instruction", route.tool)
				}
				var found bool
				for _, tool := range catalog.Tools {
					if tool.Name != route.tool {
						continue
					}
					found = true
					raw, err := json.Marshal(tool.InputSchema)
					require.NoError(t, err)
					var schema struct {
						Properties map[string]any `json:"properties"`
					}
					require.NoError(t, json.Unmarshal(raw, &schema))
					for _, arg := range route.args {
						assert.Contains(t, schema.Properties, arg, "%s argument", route.tool)
					}
				}
				assert.True(t, found, "missing tool %s", route.tool)
			}
			assert.Contains(t, instructions, "For every PR, including a URL")
			assert.Contains(t, instructions, `PR N\b, pr N\b, #N\b, and /pull/N\b`)
			assert.Contains(t, instructions, "identifying it by this question or search calls if its ID is unknown")
			assert.Contains(t, instructions, "include_active in search_sessions and search_content")
			assert.Contains(t, instructions, "include_one_shot and include_automated in list_sessions and search_content")
			assert.Contains(t, instructions, "stored ID such as codex:<uuid>")
			assert.Contains(t, instructions, "plain UUID works locally")
			assert.Contains(t, instructions, "--server with API version "+strconv.Itoa(service.RawSessionLookupAPIVersion)+" or later")
		})
	}
}

func TestServer_GetMemoryStatus(t *testing.T) {
	d := dbtest.OpenTestDB(t)
	srv := newServer(ServeOptions{
		Service: service.NewDirectBackend(d, nil),
		Version: "v-test",
		Now:     func() time.Time { return fixedNow },
	})

	st, ct := newInMemoryPair(t, srv)
	defer func() {
		require.NoError(t, ct.Close())
		require.NoError(t, st.Wait())
	}()
	res, err := ct.CallTool(t.Context(), callParams(ToolGetMemoryStatus, nil))
	require.NoError(t, err)
	require.False(t, res.IsError)
	var status service.MemoryStatus
	raw, err := json.Marshal(res.StructuredContent)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &status))
	assert.Equal(t, "v-test", status.ServerVersion)
	assert.Equal(t, "sqlite", status.Archive.Backend)
	assert.Equal(t, service.MemoryReady, status.Lexical.Status)
	assert.Equal(t, service.MemoryUnavailable, status.Semantic.Status)
	assert.Equal(t, service.MemoryPartial, status.Status)
}

// Measured catalogs: full 111,829 bytes, memory 26,091 bytes.
// Increases need review and matching docs/mcp.md updates.
const (
	fullCatalogBudget   = 113_000
	memoryCatalogBudget = 26_200
)

func listCatalog(t *testing.T, srv *mcp.Server) *mcp.ListToolsResult {
	t.Helper()
	st, ct := newInMemoryPair(t, srv)
	defer func() {
		require.NoError(t, ct.Close())
		require.NoError(t, st.Wait())
	}()
	tools, err := ct.ListTools(t.Context(), nil)
	require.NoError(t, err)
	return tools
}

func checkCatalogBudget(tools *mcp.ListToolsResult, budget int) error {
	raw, err := json.Marshal(tools)
	if err != nil {
		return err
	}
	if len(raw) <= budget {
		return nil
	}
	var detail strings.Builder
	fmt.Fprintf(&detail, "tool catalog: %d bytes exceeds %d-byte budget", len(raw), budget)
	for _, tool := range tools.Tools {
		raw, err := json.Marshal(tool)
		if err != nil {
			return err
		}
		fmt.Fprintf(&detail, "\n%s: %d bytes", tool.Name, len(raw))
	}
	return errors.New(detail.String())
}

func TestNewServer_CatalogFitsBudget(t *testing.T) {
	for _, tc := range []struct {
		profile Profile
		budget  int
	}{{ProfileFull, fullCatalogBudget}, {ProfileMemory, memoryCatalogBudget}} {
		t.Run(string(tc.profile), func(t *testing.T) {
			d := dbtest.OpenTestDB(t)
			tools := listCatalog(t, newServer(ServeOptions{
				Service: service.NewDirectBackend(d, nil, withTestDocbank()),
				Profile: tc.profile,
			}))
			require.NoError(t, checkCatalogBudget(tools, tc.budget))
		})
	}
}

func TestCheckCatalogBudget_FailsOneByteOver(t *testing.T) {
	const budget = 1_000
	tools := &mcp.ListToolsResult{Tools: []*mcp.Tool{{Name: "catalog_fixture", Description: "x"}}}
	raw, err := json.Marshal(tools)
	require.NoError(t, err)
	tools.Tools[0].Description += strings.Repeat("x", budget-len(raw))
	require.NoError(t, checkCatalogBudget(tools, budget))
	tools.Tools[0].Description += "x"
	err = checkCatalogBudget(tools, budget)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "catalog_fixture:")
}

func TestParseProfile(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"", string(ProfileFull), string(ProfileMemory)} {
		profile, err := ParseProfile(name)
		require.NoError(t, err)
		if name == "" {
			assert.Equal(t, ProfileFull, profile)
		} else {
			assert.Equal(t, Profile(name), profile)
		}
	}

	_, err := ParseProfile("analytics")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unknown MCP profile")
}

func TestNewServer_OmitsRecallToolForUnsupportedBackend(t *testing.T) {
	d := dbtest.OpenTestDB(t)
	srv := newServer(ServeOptions{
		Service: service.NewReadOnlyBackend(d),
		Now:     func() time.Time { return fixedNow },
	})

	st, ct := newInMemoryPair(t, srv)
	tools, err := ct.ListTools(t.Context(), nil)
	require.NoError(t, err)
	require.NotEmpty(t, tools.Tools)
	for _, tool := range tools.Tools {
		assert.NotEqual(t, ToolQueryRecall, tool.Name)
		assert.NotEqual(t, ToolListRecall, tool.Name)
	}
	require.NoError(t, ct.Close())
	require.NoError(t, st.Wait())
}

func TestServer_SearchSessionsBySessionID(t *testing.T) {
	d := dbtest.OpenTestDB(t)
	rootID := "remote~U"
	dbtest.SeedSession(t, d, rootID, "root-project", func(s *db.Session) {
		s.SessionName = new("Root session")
		s.EndedAt = new("2024-01-01T00:00:00Z")
	})
	// Newer decoys sharing the ID's prefix outnumber both the raw-suffix
	// lookup limit (5) and the largest search page (30), so a lookup that
	// fell back to listing or prefix matching would miss the root.
	const decoys = 40
	for i := range decoys {
		dbtest.SeedSession(t, d, fmt.Sprintf("remote~U-E%04d", i), "fork-project", func(s *db.Session) {
			s.EndedAt = new("2025-01-01T00:00:00Z")
		})
	}

	srv := newServer(ServeOptions{
		Service: service.NewDirectBackend(d, nil),
		Now:     func() time.Time { return fixedNow },
	})
	st, ct := newInMemoryPair(t, srv)
	defer func() {
		require.NoError(t, ct.Close())
		require.NoError(t, st.Wait())
	}()

	res, err := ct.CallTool(t.Context(), callParams(ToolSearchSessions, map[string]any{
		"session_id": "U",
		"query":      "does-not-exist",
		"project":    "does-not-exist",
		"date_from":  "not-a-date",
		"cursor":     99,
		"limit":      1,
	}))
	require.NoError(t, err)
	require.False(t, res.IsError, "%+v", res.Content)

	var out searchSessionsOut
	raw, err := json.Marshal(res.StructuredContent)
	require.NoError(t, err)
	t.Logf("head: fixture_sessions=%d response=%s", decoys+1, raw)
	require.NoError(t, json.Unmarshal(raw, &out))
	require.Len(t, out.Results, 1)
	assert.Equal(t, rootID, out.Results[0].SessionID)
	assert.Equal(t, "root-project", out.Results[0].Project)
	assert.Equal(t, "Root session", out.Results[0].Name)
	assert.Empty(t, out.Results[0].Snippet)
	assert.Zero(t, out.Results[0].MatchOrdinal)
	assert.Nil(t, out.NextCursor)
}

func TestIsCleanStdioShutdown(t *testing.T) {
	t.Parallel()
	assert.True(t, isCleanStdioShutdown(nil))
	assert.True(t, isCleanStdioShutdown(context.Canceled))
	assert.True(t, isCleanStdioShutdown(io.EOF))
	assert.True(t, isCleanStdioShutdown(fmt.Errorf("wrap: %w", io.EOF)))
	assert.True(t, isCleanStdioShutdown(errors.New("server is closing: EOF")))
	assert.True(t, isCleanStdioShutdown(errors.New("connection closed")))
	assert.False(t, isCleanStdioShutdown(errors.New("boom")))
	assert.False(t, isCleanStdioShutdown(errors.New("open db: permission denied")))
}

type nopWriteCloser struct{ io.Writer }

func (nopWriteCloser) Close() error { return nil }

// TestServeStdio_ClientDisconnectIsClean drives a full session over an
// IOTransport and then closes the input pipe (an abrupt stdin EOF, as
// when a client process exits). Whatever Run returns - nil or the SDK's
// "server is closing" error, which races on timing - must be classified
// as a clean shutdown. This guards against an SDK message change silently
// turning client disconnects into fatal exits.
func TestServeStdio_ClientDisconnectIsClean(t *testing.T) {
	d := dbtest.OpenTestDB(t)
	msgs := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"x","version":"0"}}}
{"jsonrpc":"2.0","method":"notifications/initialized"}
{"jsonrpc":"2.0","id":2,"method":"tools/list"}
`
	// Retry to exercise both the nil and the "server is closing" race
	// outcomes; both must be recognized as clean.
	for range 30 {
		srv := newServer(ServeOptions{
			Service: service.NewDirectBackend(d, nil),
			Now:     func() time.Time { return fixedNow },
		})
		pr, pw := io.Pipe()
		tr := &mcp.IOTransport{Reader: pr, Writer: nopWriteCloser{io.Discard}}
		done := make(chan error, 1)
		go func() { done <- srv.Run(t.Context(), tr) }()
		_, _ = io.WriteString(pw, msgs)
		require.NoError(t, pw.Close())
		select {
		case err := <-done:
			assert.True(t, isCleanStdioShutdown(err),
				"client disconnect must be clean, got %v", err)
		case <-time.After(5 * time.Second):
			require.Fail(t, "server did not return after client disconnect")
		}
	}
}

func TestWithBearerAuth(t *testing.T) {
	t.Parallel()
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	req := func(auth string) *http.Request {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", nil)
		if auth != "" {
			r.Header.Set("Authorization", auth)
		}
		return r
	}
	serve := func(h http.Handler, auth string) int {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req(auth))
		return rec.Code
	}

	// Empty token -> no auth wrapper, request passes through.
	assert.Equal(t, http.StatusOK, serve(withBearerAuth(ok, ""), ""))

	h := withBearerAuth(ok, "s3cret")
	assert.Equal(t, http.StatusUnauthorized, serve(h, ""), "missing header")
	assert.Equal(t, http.StatusUnauthorized, serve(h, "Bearer wrong"), "wrong token")
	assert.Equal(t, http.StatusUnauthorized, serve(h, "s3cret"), "missing Bearer prefix")
	assert.Equal(t, http.StatusOK, serve(h, "Bearer s3cret"), "correct token")
}

// TestHTTPHandler_DNSRebindingProtection guards the SDK's built-in
// localhost protection: a request reaching a loopback listener with a
// non-loopback Host header (the DNS-rebinding signature) must be
// rejected. This is regression coverage in case an SDK upgrade flips the
// default or DisableLocalhostProtection is ever set.
func TestHTTPHandler_DNSRebindingProtection(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)
	ts := httptest.NewServer(newHTTPHandler(ServeOptions{
		Service: service.NewDirectBackend(d, nil),
	}))
	t.Cleanup(ts.Close)

	body := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"x","version":"0"}}}`
	do := func(host string) int {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, ts.URL, strings.NewReader(body))
		require.NoError(t, err)
		if host != "" {
			req.Host = host
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		_ = resp.Body.Close()
		return resp.StatusCode
	}

	assert.Equal(t, http.StatusForbidden, do("evil.example:1234"),
		"spoofed non-loopback Host must be rejected (DNS rebinding)")
	assert.NotEqual(t, http.StatusForbidden, do(""),
		"legit loopback Host must pass the rebinding check")
}

// TestServeHTTP_ShutsDownOnContextCancel verifies the StreamableHTTP
// serve path tears down gracefully when its context is cancelled,
// returning context.Canceled (which the command treats as a clean exit).
func TestServeHTTP_ShutsDownOnContextCancel(t *testing.T) {
	d := dbtest.OpenTestDB(t)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- ServeHTTP(ctx, ServeOptions{
			Service: service.NewDirectBackend(d, nil),
		}, "127.0.0.1:0")
	}()
	cancel()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(10 * time.Second):
		require.Fail(t, "ServeHTTP did not return after context cancel")
	}
}

func TestServer_ArchiveFreshnessWarning(t *testing.T) {
	for _, tc := range []struct{ name, header, warning string }{
		{"collecting", "", ""},
		{"stale", apiclient.ArchiveStaleHeader, apiclient.ArchiveStaleWarning},
		{"collection off", apiclient.NotCollectingHeader, apiclient.NotCollectingWarning},
	} {
		for _, missing := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/missing=%t", tc.name, missing), func(t *testing.T) {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if tc.header != "" {
						w.Header().Set(tc.header, "true")
					}
					if missing {
						http.NotFound(w, r)
						return
					}
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"matches":[]}`))
				}))
				defer server.Close()
				st, ct := newInMemoryPair(t, newServer(ServeOptions{Service: servicehttp.NewHTTPBackend(server.URL, "", false, "")}))
				defer func() { require.NoError(t, ct.Close()); require.NoError(t, st.Wait()) }()
				params := callParams(ToolSearchContent, map[string]any{"pattern": "example", "mode": "substring", "include_active": true})
				if missing {
					params = callParams(ToolGetSessionOverview, map[string]any{"session_id": "codex:missing"})
				}
				result, err := ct.CallTool(t.Context(), params)
				require.NoError(t, err)
				assert.Equal(t, missing, result.IsError)
				require.NotEmpty(t, result.Content)
				if tc.warning != "" {
					assert.Contains(t, result.Content[len(result.Content)-1].(*mcp.TextContent).Text, tc.warning)
				} else {
					for _, content := range result.Content {
						text := content.(*mcp.TextContent).Text
						assert.NotContains(t, text, apiclient.ArchiveStaleWarning)
						assert.NotContains(t, text, apiclient.NotCollectingWarning)
					}
				}
			})
		}
	}
}

func TestCompactionSummaryTool(t *testing.T) {
	d := dbtest.OpenTestDB(t)
	dbtest.SeedSession(t, d, "codex:session", "project")
	require.NoError(t, d.InsertMessages(t.Context(), []db.Message{{SessionID: "codex:session", Role: "assistant", Content: "summary", IsSystem: true, IsCompactBoundary: true}}))
	srv := newServer(ServeOptions{Service: service.NewDirectBackend(d, nil), Profile: ProfileMemory})
	st, ct := newInMemoryPair(t, srv)
	defer func() { require.NoError(t, ct.Close()); require.NoError(t, st.Wait()) }()
	catalog, err := ct.ListTools(t.Context(), nil)
	require.NoError(t, err)
	var minimum *float64
	for _, tool := range catalog.Tools {
		if tool.Name == ToolGetCompactionSummaries {
			raw, err := json.Marshal(tool.InputSchema)
			require.NoError(t, err)
			var schema struct {
				Properties map[string]struct {
					Minimum *float64 `json:"minimum"`
				} `json:"properties"`
			}
			require.NoError(t, json.Unmarshal(raw, &schema))
			minimum = schema.Properties["limit"].Minimum
		}
	}
	require.NotNil(t, minimum)
	assert.InDelta(t, 0, *minimum, 0)
	result, err := ct.CallTool(t.Context(), callParams(ToolGetCompactionSummaries, map[string]any{"session_id": "session"}))
	require.NoError(t, err)
	require.False(t, result.IsError)
	raw, err := json.Marshal(result.StructuredContent)
	require.NoError(t, err)
	var out service.CompactionSummariesResult
	require.NoError(t, json.Unmarshal(raw, &out))
	require.Len(t, out.Summaries, 1)
	assert.Equal(t, "summary", out.Summaries[0].Content)
	assert.Equal(t, "codex:session", out.Summaries[0].SessionID)
	assert.NotContains(t, string(raw), "truncated")
	assert.NotContains(t, string(raw), "omitted_sessions")

	for name, value := range map[string]any{
		"include_automated": true, "include_one_shot": false, "include_children": true,
		"exclude_labels": []string{}, "latest_only": false, "max_bytes": 0,
	} {
		t.Run(name, func(t *testing.T) {
			for _, id := range []string{"codex:session", "missing"} {
				for _, arg := range []any{value, nil} {
					result, err := ct.CallTool(t.Context(), callParams(ToolGetCompactionSummaries, map[string]any{"session_id": id, name: arg}))
					require.NoError(t, err)
					assert.True(t, result.IsError, "session_id=%s %s=%v", id, name, arg)
					assert.Contains(t, result.Content[0].(*mcp.TextContent).Text, name+" requires active_since")
				}
			}
		})
	}
}

func TestCompactionSummaryToolActiveSince(t *testing.T) {
	d := dbtest.OpenTestDB(t)
	latest := strings.Repeat("latest <&>", 180)
	for i, id := range []string{"bot", "single", "child", "labelled", "first", "second", "third", "fourth"} {
		dbtest.SeedSessionWithMessages(t, d, id, "project", []db.Message{
			{SessionID: id, Role: "assistant", IsCompactBoundary: true, Content: "old"},
			{SessionID: id, Ordinal: 1, Role: "assistant", IsCompactBoundary: true, Content: latest},
		}, dbtest.WithMessageCounts(4, 2), func(s *db.Session) {
			s.EndedAt = new(fmt.Sprintf("2024-06-%02dT00:00:00Z", 20-i))
			switch id {
			case "bot":
				s.IsAutomated, s.SessionKind = true, "roborev"
			case "single":
				s.UserMessageCount = 1
			case "child":
				s.RelationshipType, s.ParentSessionID = "subagent", new("first")
			}
		})
	}
	_, err := d.SetSessionLabels(t.Context(), "labelled", []string{"skip"})
	require.NoError(t, err)
	st, ct := newInMemoryPair(t, newServer(ServeOptions{Service: service.NewDirectBackend(d, nil)}))
	defer func() { require.NoError(t, ct.Close()); require.NoError(t, st.Wait()) }()
	args := map[string]any{
		"active_since": "2024-06-01T00:00:00Z", "include_automated": false, "include_one_shot": false,
		"include_children": false, "exclude_labels": []string{"skip"}, "latest_only": true,
	}
	result, err := ct.CallTool(t.Context(), callParams(ToolGetCompactionSummaries, args))
	require.NoError(t, err)
	require.False(t, result.IsError)
	page := decodeStructured[service.CompactionSummariesResult](t, result)
	require.LessOrEqual(t, len(result.Content[0].(*mcp.TextContent).Text), responseBudgetBytes)
	require.NotEmpty(t, page.Summaries)
	require.NotEmpty(t, page.OmittedSessions)

	args["max_bytes"] = 0
	result, err = ct.CallTool(t.Context(), callParams(ToolGetCompactionSummaries, args))
	require.NoError(t, err)
	require.False(t, result.IsError)
	full := decodeStructured[service.CompactionSummariesResult](t, result)
	require.Len(t, full.Summaries, 4)
	assert.Equal(t, "first", full.Summaries[0].SessionID)
	assert.Equal(t, latest, full.Summaries[0].Content)
	assert.Equal(t, full.Summaries[:len(page.Summaries)], page.Summaries)
	assert.Equal(t, []string{"first", "second", "third", "fourth"}[len(page.Summaries):], page.OmittedSessions)
	// The SDK escapes HTML in text content. One byte less must drop the last session.
	budget := len(result.Content[0].(*mcp.TextContent).Text) - 1
	args["max_bytes"] = budget
	result, err = ct.CallTool(t.Context(), callParams(ToolGetCompactionSummaries, args))
	require.NoError(t, err)
	require.False(t, result.IsError)
	out := decodeStructured[service.CompactionSummariesResult](t, result)
	assert.True(t, out.Truncated)
	assert.Equal(t, full.Summaries[:3], out.Summaries)
	assert.Equal(t, []string{"fourth"}, out.OmittedSessions)
	assert.LessOrEqual(t, len(result.Content[0].(*mcp.TextContent).Text), budget)
}

func TestCompactionSummaryToolAmbiguousBudget(t *testing.T) {
	for _, order := range []string{"AB", "C", "AC", "CA", "ABC", "CAB"} {
		t.Run(order, func(t *testing.T) {
			d := dbtest.OpenTestDB(t)
			want := []service.CompactionSummary{}
			for i, key := range order {
				id, agent := string(key), "claude"
				msgs := []db.Message{{SessionID: id, Role: "assistant", IsCompactBoundary: true, Content: strings.ToLower(id)}}
				if key == 'C' {
					id, agent = "evener:c", "evener"
					msgs = make([]db.Message, 100)
					for j := range msgs {
						msgs[j] = db.Message{SessionID: id, Ordinal: j, Role: "system", IsSystem: true, IsCompactBoundary: true, SourceType: "entry", SourceSubtype: "SUMMARY", Content: "[SUMMARY]"}
					}
				} else {
					want = append(want, service.CompactionSummary{SessionID: id, Content: msgs[0].Content})
				}
				dbtest.SeedSessionWithMessages(t, d, id, "project", msgs, func(s *db.Session) {
					s.Agent, s.EndedAt = agent, new(fmt.Sprintf("2024-06-%02dT00:00:00Z", 20-i))
				})
			}
			st, ct := newInMemoryPair(t, newServer(ServeOptions{Service: service.NewDirectBackend(d, nil)}))
			defer func() { require.NoError(t, ct.Close()); require.NoError(t, st.Wait()) }()
			for _, latest := range []bool{false, true} {
				args := map[string]any{"active_since": "2024-06-01T00:00:00Z", "latest_only": latest}
				call := func() (service.CompactionSummariesResult, string) {
					t.Helper()
					res, err := ct.CallTool(t.Context(), callParams(ToolGetCompactionSummaries, args))
					require.NoError(t, err)
					return decodeStructured[service.CompactionSummariesResult](t, res), res.Content[0].(*mcp.TextContent).Text
				}
				full, text := call()
				hasLabels := strings.Contains(order, "C")
				if hasLabels {
					assert.Len(t, full.Ambiguous, 100)
				}
				for _, limit := range []int{0, len(text)} {
					args["max_bytes"] = limit
					_, got := call()
					assert.Equal(t, text, got)
				}
				args["max_bytes"] = 200
				out, capped := call()
				t.Logf("latest_only=%t bytes=%d→%d summaries=%d ambiguous=%d truncated=%t omitted=%v", latest, len(text), len(capped), len(out.Summaries), len(out.Ambiguous), out.Truncated, out.OmittedSessions)
				assert.LessOrEqual(t, len(capped), 200)
				assert.Equal(t, want, out.Summaries)
				assert.Empty(t, out.Ambiguous)
				assert.Equal(t, hasLabels, out.Truncated)
				assert.Empty(t, out.OmittedSessions)

				// Only the first session with summaries can exceed the budget.
				args["max_bytes"] = 1
				tiny, _ := call()
				assert.True(t, tiny.Truncated)
				assert.Equal(t, want[:min(1, len(want))], tiny.Summaries)
				assert.Empty(t, tiny.Ambiguous)
				if len(want) > 1 {
					assert.Equal(t, []string{"B"}, tiny.OmittedSessions)
				} else {
					assert.Empty(t, tiny.OmittedSessions)
				}
			}
		})
	}
}

func TestServer_BudgetTextResults(t *testing.T) {
	d := dbtest.OpenTestDB(t)
	messages := make([]db.Message, 50)
	for i := range messages {
		messages[i] = dbtest.AsstMsg("budget", i, "needle "+strings.Repeat("<&", 950))
	}
	dbtest.SeedSessionWithMessages(t, d, "budget", "project", messages, dbtest.WithMessageCounts(50, 50))
	st, ct := newInMemoryPair(t, newServer(ServeOptions{Service: service.NewDirectBackend(d, nil)}))
	defer func() { require.NoError(t, ct.Close()); require.NoError(t, st.Wait()) }()
	result, err := ct.CallTool(t.Context(), callParams(ToolGetMessages, map[string]any{"session_id": "budget", "limit": 50}))
	require.NoError(t, err)
	require.False(t, result.IsError)
	require.Len(t, result.Content, 1)
	content, ok := result.Content[0].(*mcp.TextContent)
	require.True(t, ok)
	assert.LessOrEqual(t, len(content.Text), responseBudgetBytes)
	assert.Contains(t, content.Text, `\u003c`)
	assert.Contains(t, content.Text, `\u0026`)
}

type warningBackend struct{ service.SessionService }

func observeTestWarnings(ctx context.Context) {
	header := make(http.Header)
	header.Set(apiclient.ArchiveStaleHeader, "true")
	header.Set(apiclient.NotCollectingHeader, "true")
	apiclient.ObserveArchiveFreshness(ctx, &http.Response{StatusCode: http.StatusOK, Header: header})
}

func (b warningBackend) Get(ctx context.Context, id string) (*service.SessionDetail, error) {
	observeTestWarnings(ctx)
	return b.SessionService.Get(ctx, id)
}

func (b warningBackend) Messages(ctx context.Context, id string, filter service.MessageFilter) (*service.MessageList, error) {
	observeTestWarnings(ctx)
	return b.SessionService.Messages(ctx, id, filter)
}

func TestCompactionSummaryToolWarningBudget(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)
	for _, id := range []string{"first", "second"} {
		dbtest.SeedSessionWithMessages(t, d, id, "project", []db.Message{
			{SessionID: id, Role: "assistant", IsCompactBoundary: true, Content: strings.Repeat("x", 5890)},
		}, func(s *db.Session) { s.EndedAt = new("2024-06-20T00:00:00Z") })
	}
	st, ct := newInMemoryPair(t, newServer(ServeOptions{Service: warningBackend{service.NewDirectBackend(d, nil)}}))
	defer func() { require.NoError(t, ct.Close()); require.NoError(t, st.Wait()) }()
	args := map[string]any{"active_since": "2024-06-01T00:00:00Z"}
	result, err := ct.CallTool(t.Context(), callParams(ToolGetCompactionSummaries, args))
	require.NoError(t, err)
	require.Len(t, result.Content, 3)
	total := 0
	for _, content := range result.Content {
		total += len(content.(*mcp.TextContent).Text)
	}
	assert.LessOrEqual(t, total, responseBudgetBytes)
	page := decodeStructured[service.CompactionSummariesResult](t, result)
	assert.Len(t, page.Summaries, 1)
	assert.Len(t, page.OmittedSessions, 1)
}

func TestServerCollectionOffBudget(t *testing.T) {
	t.Run("with warnings", func(t *testing.T) {
		d := dbtest.OpenTestDB(t)
		dbtest.SeedSessionWithMessages(t, d, "codex:budget", "project", []db.Message{dbtest.UserMsg("codex:budget", 0, strings.Repeat("x", 20000))}, dbtest.WithMessageCounts(1, 1))
		dbtest.SeedMessages(t, d, toolCallMsg("codex:budget", 1, db.ToolCall{ToolUseID: "call", ToolName: "Bash", ResultContent: strings.Repeat("界", 15000)}))
		st, ct := newInMemoryPair(t, newServer(ServeOptions{Service: warningBackend{service.NewDirectBackend(d, nil)}}))
		defer func() { require.NoError(t, ct.Close()); require.NoError(t, st.Wait()) }()
		result, err := ct.CallTool(t.Context(), callParams(ToolGetMessages, map[string]any{"session_id": "codex:budget", "max_chars_per_message": 20000}))
		require.NoError(t, err)
		require.False(t, result.IsError)
		total := 0
		for _, content := range result.Content {
			if item, ok := content.(*mcp.TextContent); ok {
				total += len(item.Text)
			}
		}
		assert.LessOrEqual(t, total, 12_000)
		require.Len(t, result.Content, 3)
		assert.Contains(t, result.Content[0].(*mcp.TextContent).Text, "body_cursor")
		assert.Contains(t, result.Content[1].(*mcp.TextContent).Text, apiclient.ArchiveStaleWarning)
		assert.Contains(t, result.Content[2].(*mcp.TextContent).Text, apiclient.NotCollectingWarning)
		args := map[string]any{"session_id": "codex:budget", "include_results": true, "max_result_chars": 10000}
		for page := 0; ; page++ {
			require.Less(t, page, 20)
			result, err := ct.CallTool(t.Context(), callParams(ToolGetToolCalls, args))
			require.NoError(t, err)
			require.False(t, result.IsError)
			require.Len(t, result.Content, 3)
			total := 0
			for _, content := range result.Content {
				total += len(content.(*mcp.TextContent).Text)
			}
			assert.LessOrEqual(t, total, 12_000)
			assert.Contains(t, result.Content[1].(*mcp.TextContent).Text, apiclient.ArchiveStaleWarning)
			assert.Contains(t, result.Content[2].(*mcp.TextContent).Text, apiclient.NotCollectingWarning)
			calls := decodeStructured[toolCallsOut](t, result)
			require.Len(t, calls.ToolCalls, 1)
			assert.NotEmpty(t, calls.ToolCalls[0].Result)
			cursor := calls.ToolCalls[0].ResultCursor
			if cursor == "" {
				require.Positive(t, page)
				break
			}
			args["result_cursor"] = cursor
		}
	})
	t.Run("without warnings", func(t *testing.T) {
		d := dbtest.OpenTestDB(t)
		dbtest.SeedSessionWithMessages(t, d, "codex:budget", "project", []db.Message{dbtest.UserMsg("codex:budget", 0, "x")}, dbtest.WithMessageCounts(1, 1))
		st, ct := newInMemoryPair(t, newServer(ServeOptions{Service: service.NewDirectBackend(d, nil)}))
		defer func() { require.NoError(t, ct.Close()); require.NoError(t, st.Wait()) }()
		result, err := ct.CallTool(t.Context(), callParams(ToolGetMessages, map[string]any{"session_id": "codex:budget", "max_chars_per_message": 20000}))
		require.NoError(t, err)
		require.False(t, result.IsError)
		baseline := decodeStructured[getMessagesOut](t, result)
		require.Len(t, baseline.Messages, 1)
		baseline.Messages[0].Content = ""
		body := strings.Repeat("x", responseBudgetBytes-responseSize(baseline)-1)
		require.NoError(t, d.ReplaceSessionMessages(t.Context(), "codex:budget", []db.Message{dbtest.UserMsg("codex:budget", 0, body)}))
		result, err = ct.CallTool(t.Context(), callParams(ToolGetMessages, map[string]any{"session_id": "codex:budget", "max_chars_per_message": 20000}))
		require.NoError(t, err)
		require.False(t, result.IsError)
		require.Len(t, result.Content, 1)
		content := result.Content[0].(*mcp.TextContent).Text
		assert.Contains(t, content, body)
		assert.NotContains(t, content, "body_cursor")
	})
}
