package servicehttp

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/doordash-oss/oapi-codegen-dd/v3/pkg/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/service"
)

func TestSameOriginStatusErrorKeepsIdentity(t *testing.T) {
	t.Setenv("AGENTSVIEW_SIGNING_URL", "")
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"error":"private-response"}`))
	}))
	t.Cleanup(hub.Close)
	svc := NewHTTPBackend(hub.URL+"/private-path", "", false, "", WithSameOrigin())
	_, err := svc.List(t.Context(), service.ListFilter{Limit: 1})
	require.Error(t, err)
	assert.Equal(t, "GET request: HTTP 409", err.Error())
	status, message, ok := HTTPErrorDetails(err)
	require.True(t, ok)
	assert.Equal(t, http.StatusConflict, status)
	assert.Equal(t, "private-response", message)
	assert.True(t, IsRequestRejected(err))
	explicit := NewHTTPBackend(hub.URL+"/private-path", "", false, "")
	_, err = explicit.List(t.Context(), service.ListFilter{Limit: 1})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "private-response")
	assert.Contains(t, err.Error(), "private-path")
}

// TestSameOriginCompactionProbeKeepsCredentialOnOrigin redirects the
// capability probe that guards compaction reads to another port on the same
// host. A saved target must not send its credential there.
func TestSameOriginCompactionProbeKeepsCredentialOnOrigin(t *testing.T) {
	t.Setenv("AGENTSVIEW_SIGNING_URL", "")
	var leaked atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			leaked.Add(1)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"api_version":20}`))
	}))
	t.Cleanup(other.Close)
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+r.URL.Path, http.StatusFound)
	}))
	t.Cleanup(hub.Close)
	for _, tc := range []struct {
		name  string
		saved bool
	}{{"saved", true}, {"explicit", false}} {
		t.Run(tc.name, func(t *testing.T) {
			leaked.Store(0)
			var options []Option
			if tc.saved {
				options = append(options, WithSameOrigin())
			}
			backend := NewHTTPBackend(hub.URL, "synthetic-secret", false, "", options...).(*httpBackend)
			err := backend.CheckCompactionSummaries(t.Context())
			if tc.saved {
				require.ErrorContains(t, err, "redirect to another origin refused")
				assert.Zero(t, leaked.Load())
				return
			}
			require.NoError(t, err, "explicit targets keep following redirects")
		})
	}
}

// TestSameOriginProbeRejectsNewerAPIVersion checks that a saved target refuses
// a server newer than this client before trusting a probed capability, while
// an explicit target keeps its existing behavior.
func TestSameOriginProbeRejectsNewerAPIVersion(t *testing.T) {
	t.Setenv("AGENTSVIEW_SIGNING_URL", "")
	var queries atomic.Int32
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/version" {
			fmt.Fprintf(w, `{"api_version":%d}`, service.APIVersion+1)
			return
		}
		queries.Add(1)
		_, _ = w.Write([]byte(`{"query_id":"q","entries":[],"trusted_only":true}`))
	}))
	t.Cleanup(hub.Close)
	req := service.RecallQuery{Query: "needle", SkipRecording: true}

	saved := NewHTTPBackend(hub.URL, "", false, "", WithSameOrigin())
	_, err := saved.QueryRecallEntries(t.Context(), req)
	require.ErrorContains(t, err, fmt.Sprintf("server API version %d is newer than this client supports", service.APIVersion+1))
	assert.Zero(t, queries.Load())
	_, err = ProbeHTTPServerCapabilities(t.Context(), hub.URL, "", WithSameOrigin())
	var newer *newerAPIVersionError
	require.ErrorAs(t, err, &newer)

	capabilities, err := ProbeHTTPServerCapabilities(t.Context(), hub.URL, "")
	require.NoError(t, err)
	assert.Equal(t, service.APIVersion+1, capabilities.APIVersion)
	_, err = NewHTTPBackend(hub.URL, "", false, "").QueryRecallEntries(t.Context(), req)
	require.NoError(t, err)
	assert.EqualValues(t, 1, queries.Load())
}

// TestSameOriginConvertedErrorsHideBodyAndPath covers errors the backend
// rebuilds from 501 and 503 answers: their classification survives, but a
// saved target's response text and URL path do not.
func TestSameOriginConvertedErrorsHideBodyAndPath(t *testing.T) {
	t.Setenv("AGENTSVIEW_SIGNING_URL", "")
	for _, tc := range []struct {
		name   string
		status int
		body   string
		call   func(service.SessionService) error
		is     error
	}{
		{
			name: "content search 501", status: http.StatusNotImplemented, body: `{"error":"semantic search not available: private-response"}`, is: db.ErrSemanticUnavailable,
			call: func(svc service.SessionService) error {
				_, err := svc.SearchContent(t.Context(), service.ContentSearchRequest{Pattern: "needle", Mode: "semantic"})
				return err
			},
		},
		{
			name: "recall vector 501", status: http.StatusNotImplemented, body: `{"error":"private-response"}`, is: db.ErrSemanticUnavailable,
			call: func(svc service.SessionService) error {
				_, err := svc.QueryRecallEntries(t.Context(), service.RecallQuery{Query: "needle", Mode: db.RecallQueryModeVector})
				return err
			},
		},
		{
			name: "recall vector 503", status: http.StatusServiceUnavailable, body: `{"error":"private-response"}`, is: db.ErrSemanticTransient,
			call: func(svc service.SessionService) error {
				_, err := svc.QueryRecallEntries(t.Context(), service.RecallQuery{Query: "needle", Mode: db.RecallQueryModeVector})
				return err
			},
		},
		{
			name: "recall list read-only", status: http.StatusNotImplemented, body: `{"error":"private-response"}`, is: db.ErrReadOnly,
			call: func(svc service.SessionService) error {
				_, err := svc.ListRecallEntries(t.Context(), service.RecallFilter{Limit: 1})
				return err
			},
		},
		{
			name: "recall get read-only", status: http.StatusNotImplemented, body: `{"error":"private-response"}`, is: db.ErrReadOnly,
			call: func(svc service.SessionService) error {
				_, err := svc.GetRecallEntry(t.Context(), "entry")
				return err
			},
		},
		{
			name: "recall query read-only", status: http.StatusNotImplemented, body: `{"error":"not available in remote mode"}`, is: db.ErrReadOnly,
			call: func(svc service.SessionService) error {
				_, err := svc.QueryRecallEntries(t.Context(), service.RecallQuery{Query: "needle"})
				return err
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			t.Cleanup(hub.Close)
			base := hub.URL + "/private-path-secret"

			err := tc.call(NewHTTPBackend(base, "", false, "", WithSameOrigin()))
			require.ErrorIs(t, err, tc.is)
			if !errors.Is(tc.is, db.ErrReadOnly) {
				assert.NotContains(t, err.Error(), "private-response")
			}
			assert.NotContains(t, err.Error(), "private-path-secret")

			if tc.name == "recall list read-only" {
				err = tc.call(NewHTTPBackend(base, "", false, ""))
				require.ErrorIs(t, err, db.ErrReadOnly)
				assert.Contains(t, err.Error(), "private-path-secret", "explicit targets keep naming their endpoint")
			}
		})
	}
}

// TestSameOriginMalformedOKResponseHidesResponseText sends a 200 answer the
// generated client cannot decode through the real List call. A saved target's
// error names neither the response text nor the URL path, and keeps the typed
// decode error and its cause for errors.As. An explicit target keeps the
// decoder's full text.
func TestSameOriginMalformedOKResponseHidesResponseText(t *testing.T) {
	t.Setenv("AGENTSVIEW_SIGNING_URL", "")
	for _, tc := range []struct {
		name string
		body string
	}{
		{name: "not json", body: `private-response`},
		{name: "wrong type", body: `{"sessions":"private-response"}`},
		{name: "unknown value", body: `{"sessions":[{"id":"a","message_count":"private-response"}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.body))
			}))
			t.Cleanup(hub.Close)
			base := hub.URL + "/private-path-secret"

			_, err := NewHTTPBackend(base, "", false, "", WithSameOrigin()).List(t.Context(), service.ListFilter{Limit: 1})
			require.Error(t, err)
			assert.Equal(t, "GET request: HTTP 200: response could not be decoded", err.Error())
			decode, ok := errors.AsType[*runtime.ResponseDecodeError](err)
			require.True(t, ok, "typed decode error survives wrapping")
			assert.Equal(t, http.StatusOK, decode.StatusCode)
			assert.Equal(t, tc.body, string(decode.Body))
			require.Error(t, decode.Err)
			require.ErrorIs(t, err, decode.Err)

			_, err = NewHTTPBackend(base, "", false, "").List(t.Context(), service.ListFilter{Limit: 1})
			decode, ok = errors.AsType[*runtime.ResponseDecodeError](err)
			require.True(t, ok)
			assert.Equal(t, decode.Error(), err.Error(), "explicit targets keep the decoder's text")
		})
	}
}

// TestSameOriginRecallModeMismatchHidesReturnedMode answers a recall query with
// a mode other than the one requested. Both targets refuse the answer; a saved
// target's error does not repeat the server-supplied mode, while an explicit
// target names it.
func TestSameOriginRecallModeMismatchHidesReturnedMode(t *testing.T) {
	t.Setenv("AGENTSVIEW_SIGNING_URL", "")
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"mode":"private-response","recall_entries":[]}`))
	}))
	t.Cleanup(hub.Close)
	query := service.RecallQuery{Query: "needle", Mode: db.RecallQueryModeLexical}

	_, err := NewHTTPBackend(hub.URL, "", false, "", WithSameOrigin()).QueryRecallEntries(t.Context(), query)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "daemon returned a different mode")
	assert.NotContains(t, err.Error(), "private-response")

	_, err = NewHTTPBackend(hub.URL, "", false, "").QueryRecallEntries(t.Context(), query)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "private-response", "explicit targets name the returned mode")
}

// TestSameOriginFrictionDigestHidesListedDate reads the latest friction digest
// from a server whose list names a private date and whose Markdown never
// matches its hash. A saved target's error does not repeat the date; an
// explicit target names it.
func TestSameOriginFrictionDigestHidesListedDate(t *testing.T) {
	t.Setenv("AGENTSVIEW_SIGNING_URL", "")
	const date = "2026-09-14-private"
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/friction/digests":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"digests":[{"date":"` + date + `"}]}`))
		case "/api/v1/friction/digests/" + date:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"date":"` + date + `","timezone":"UTC","built_at":"2026-09-15T01:00:00Z","revision":1,"markdown_sha256":"mismatch","summary":{}}`))
		case "/api/v1/friction/digests/" + date + "/md":
			w.Header().Set("Content-Type", "text/markdown")
			_, _ = w.Write([]byte("# Friction Log\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(hub.Close)

	saved := NewHTTPBackend(hub.URL, "", false, "", WithSameOrigin()).(service.FrictionService)
	_, err := saved.FrictionDigest(t.Context(), "")
	require.Error(t, err)
	assert.Equal(t, "friction digest changed while it was read; try again", err.Error())

	explicit := NewHTTPBackend(hub.URL, "", false, "").(service.FrictionService)
	_, err = explicit.FrictionDigest(t.Context(), "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), date, "explicit targets name the digest date")
}

// TestSameOriginSessionUsageErrorsHideBodyAndPath drives SessionUsage through
// each of its error returns against a saved target whose URL path and answers
// carry synthetic secrets. No returned text names either; an explicit target
// keeps naming its endpoint and response.
func TestSameOriginSessionUsageErrorsHideBodyAndPath(t *testing.T) {
	const pathSecret, bodySecret = "private-path-secret", "private-response"
	answer := func(status int, contentType, body string) *httptest.Server {
		hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", contentType)
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
		}))
		t.Cleanup(hub.Close)
		return hub
	}
	for _, tc := range []struct {
		name string
		// base returns the target URL; it may set up the environment.
		base func(t *testing.T) string
		want string
		// explicitLeaks marks cases whose explicit-target text names the
		// path or response, proving the saved-target assertions can fail.
		explicitLeaks bool
	}{
		{
			name: "client creation",
			base: func(t *testing.T) string {
				t.Helper()
				hub := answer(http.StatusOK, "application/json", `{}`)
				t.Setenv("AGENTSVIEW_SIGNING_URL", hub.URL+"/"+pathSecret)
				return hub.URL + "/" + pathSecret
			},
			want: "set AGENTSVIEW_SIGNING_URL, AGENTSVIEW_SIGNING_KEY_ID and AGENTSVIEW_SIGNING_KEY_FILE together",
		},
		{
			name: "transport error",
			base: func(t *testing.T) string {
				t.Helper()
				hub := answer(http.StatusOK, "application/json", `{}`)
				hub.Close()
				return hub.URL + "/" + pathSecret
			},
			want: "request to http://127.0.0.1:", explicitLeaks: true,
		},
		{
			name: "non-2xx body",
			base: func(*testing.T) string {
				return answer(http.StatusInternalServerError, "application/json", `{"error":"`+bodySecret+`"}`).URL + "/" + pathSecret
			},
			want: "GET request: HTTP 500", explicitLeaks: true,
		},
		{
			name: "not implemented body",
			base: func(*testing.T) string {
				return answer(http.StatusNotImplemented, "application/json", `{"error":"`+bodySecret+`"}`).URL + "/" + pathSecret
			},
			want: "http: not implemented",
		},
		{
			// The generated client always allocates JSON200 for a 200, so an
			// empty answer surfaces as an unexpected EOF.
			name: "empty JSON200",
			base: func(*testing.T) string {
				return answer(http.StatusOK, "application/json", "").URL + "/" + pathSecret
			},
			want: "unexpected EOF",
		},
		{
			name: "undecodable JSON200",
			base: func(*testing.T) string {
				return answer(http.StatusOK, "application/json", `{"session_id":["`+bodySecret+`"]}`).URL + "/" + pathSecret
			},
			want: "GET request: HTTP 200: response could not be decoded",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("AGENTSVIEW_SIGNING_URL", "")
			base := tc.base(t)
			req := service.SessionUsageRequest{ID: "synthetic-session"}

			_, err := NewHTTPBackend(base, "", false, "", WithSameOrigin()).SessionUsage(t.Context(), req)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
			assert.NotContains(t, err.Error(), pathSecret)
			assert.NotContains(t, err.Error(), bodySecret)

			if tc.explicitLeaks {
				_, err = NewHTTPBackend(base, "", false, "").SessionUsage(t.Context(), req)
				require.Error(t, err)
				assert.Regexp(t, pathSecret+"|"+bodySecret, err.Error(), "explicit targets keep naming their endpoint or response")
			}
		})
	}
}
