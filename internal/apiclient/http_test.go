package apiclient

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestObserveArchiveFreshnessCallsEachWarningOnce(t *testing.T) {
	var warnings []string
	ctx, stale := TrackArchiveFreshness(t.Context(), func(warning string) { warnings = append(warnings, warning) })
	response := &http.Response{StatusCode: http.StatusNotFound, Header: http.Header{}}
	response.Header.Set(ArchiveStaleHeader, "true")
	response.Header.Set(NotCollectingHeader, "true")
	ObserveArchiveFreshness(ctx, response)
	assert.Equal(t, []string{ArchiveStaleWarning, NotCollectingWarning}, warnings)
	assert.True(t, stale())
	ObserveArchiveFreshness(ctx, response)
	assert.Len(t, warnings, 2)
}

func TestSameOriginHTTPClientRedirects(t *testing.T) {
	t.Setenv("AGENTSVIEW_SIGNING_URL", "")
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"api_version":1}`))
	}))
	t.Cleanup(other.Close)
	for _, tc := range []struct {
		name string
		// location builds the redirect target from the hub's own host:port.
		location func(hubHost string) string
		follow   bool
	}{
		{name: "same origin", location: func(string) string { return "/hub/api/v1/moved" }, follow: true},
		{name: "other host", location: func(string) string { return other.URL + "/api/v1/version" }},
		// Same host and port, only the scheme differs.
		{name: "other scheme", location: func(hubHost string) string { return "https://" + hubHost + "/api/v1/version" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var followed int
			hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/hub/api/v1/moved" {
					followed++
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"api_version":1}`))
					return
				}
				http.Redirect(w, r, tc.location(r.Host), http.StatusFound)
			}))
			t.Cleanup(hub.Close)
			api, err := NewSameOriginHTTPClient(hub.URL+"/hub", "secret", &http.Client{})
			require.NoError(t, err)
			_, err = api.GetAPIV1VersionWithResponse(t.Context())
			if tc.follow {
				require.NoError(t, err)
				assert.Equal(t, 1, followed)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), "redirect to another origin refused")
			assert.NotContains(t, err.Error(), "/api/v1/version")
		})
	}
}

func TestSameOriginHTTPClientRedactsTransportErrors(t *testing.T) {
	t.Setenv("AGENTSVIEW_SIGNING_URL", "")
	hub := httptest.NewServer(http.NotFoundHandler())
	hub.Close()
	api, err := NewSameOriginHTTPClient(hub.URL+"/private-path?x=1", "", &http.Client{})
	require.NoError(t, err)
	_, err = api.GetAPIV1VersionWithResponse(t.Context())
	require.Error(t, err)
	_, ok := errors.AsType[*url.Error](err)
	require.True(t, ok, "keeps the transport error identity")
	assert.True(t, strings.HasSuffix(err.Error(), "request to "+hub.URL+" failed"), err.Error())

	invalidHub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", "http://[::1%25private-location-secret/x")
		w.WriteHeader(http.StatusFound)
	}))
	t.Cleanup(invalidHub.Close)
	invalidAPI, err := NewSameOriginHTTPClient(invalidHub.URL+"/private-path", "", &http.Client{})
	require.NoError(t, err)
	_, err = invalidAPI.GetAPIV1VersionWithResponse(t.Context())
	require.Error(t, err)
	_, ok = errors.AsType[*url.Error](err)
	assert.True(t, ok)
	assert.NotContains(t, err.Error(), "private-location-secret")
	assert.NotContains(t, err.Error(), "private-path")

	plain, err := NewHTTPClient(hub.URL+"/private-path", "", &http.Client{})
	require.NoError(t, err)
	_, err = plain.GetAPIV1VersionWithResponse(t.Context())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "private-path", "explicit targets keep their diagnostics")
}
