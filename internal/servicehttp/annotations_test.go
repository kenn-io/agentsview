package servicehttp

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/service"
)

func TestLauncherParentRefusesOlderServer(t *testing.T) {
	requests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		assert.Equal(t, "/api/v1/version", r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"api_version":43}`))
	}))
	t.Cleanup(srv.Close)
	backend := NewHTTPBackend(srv.URL, "", false, "").(*httpBackend)
	ctx := service.WithLauncherStart(t.Context(), time.Now())
	_, err := backend.SetSessionParent(ctx, "worker", "manager")
	require.ErrorContains(t, err, "server API version 43")
	assert.Equal(t, 1, requests)
}

func TestSessionAnnotationWritesMapRemoteReadOnly(t *testing.T) {
	for _, tt := range []struct {
		method, path string
		call         func(*httpBackend) error
	}{
		{http.MethodPatch, "/api/v1/sessions/worker/labels", func(b *httpBackend) error {
			_, err := b.UpdateSessionLabels(t.Context(), "worker", []string{"nightly"}, nil, false)
			return err
		}},
		{http.MethodPut, "/api/v1/sessions/worker/parent", func(b *httpBackend) error {
			_, err := b.SetSessionParent(t.Context(), "worker", "manager")
			return err
		}},
	} {
		t.Run(tt.method+" "+tt.path, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, tt.method, r.Method)
				assert.Equal(t, tt.path, r.URL.Path)
				w.WriteHeader(http.StatusNotImplemented)
			}))
			t.Cleanup(srv.Close)
			backend := NewHTTPBackend(srv.URL, "", false, "").(*httpBackend)
			backend.apiVersion = service.SessionAnnotationsAPIVersion
			err := tt.call(backend)
			require.ErrorIs(t, err, db.ErrReadOnly)
			assert.ErrorContains(t, err, "stop the read-only serve process and use the local DB, or start a local daemon")
		})
	}
}

func TestAnnotationListPreservesExplicitExclusions(t *testing.T) {
	for _, filter := range []service.ListFilter{
		{Labels: []string{"nightly"}, OneShotFilterSet: true, AutomatedFilterSet: true},
		{PR: "owner/repo#7", OneShotFilterSet: true, AutomatedFilterSet: true},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "false", r.URL.Query().Get("include_one_shot"))
			assert.Equal(t, "false", r.URL.Query().Get("include_automated"))
			assert.Equal(t, filter.Labels, r.URL.Query()["label"])
			assert.Equal(t, filter.PR, r.URL.Query().Get("pr"))
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"sessions":[],"total":0}`))
		}))
		t.Cleanup(srv.Close)
		backend := NewHTTPBackendForServer(srv.URL, "", HTTPServerCapabilities{APIVersion: service.SessionAnnotationsAPIVersion})
		_, err := backend.List(t.Context(), filter)
		require.NoError(t, err)
	}
}

func TestSessionAnnotationsRefuseOlderServer(t *testing.T) {
	for _, versionSource := range []string{"probed", "known"} {
		for _, tt := range []struct {
			name string
			call func(*httpBackend) error
		}{
			{"label filter", func(b *httpBackend) error {
				_, err := b.List(t.Context(), service.ListFilter{Labels: []string{"ticket=A"}})
				return err
			}},
			{"pr filter", func(b *httpBackend) error {
				_, err := b.List(t.Context(), service.ListFilter{PR: "owner/repo"})
				return err
			}},
			{"set parent", func(b *httpBackend) error {
				_, err := b.SetSessionParent(t.Context(), "worker", "manager")
				return err
			}},
			{"update labels", func(b *httpBackend) error {
				_, err := b.UpdateSessionLabels(t.Context(), "worker", []string{"nightly"}, nil, false)
				return err
			}},
			{"plain list", func(b *httpBackend) error {
				_, err := b.List(t.Context(), service.ListFilter{Project: "p"})
				return err
			}},
		} {
			t.Run(versionSource+"/"+tt.name, func(t *testing.T) {
				paths := []string{}
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					paths = append(paths, r.URL.Path)
					assert.Equal(t, http.MethodGet, r.Method)
					w.Header().Set("Content-Type", "application/json")
					if r.URL.Path == "/api/v1/version" {
						_, _ = w.Write([]byte(`{"api_version":10}`))
						return
					}
					_, _ = w.Write([]byte(`{"sessions":[],"total":0}`))
				}))
				t.Cleanup(srv.Close)
				backend := NewHTTPBackend(srv.URL, "", false, "").(*httpBackend)
				if versionSource == "known" {
					backend = NewHTTPBackendForServer(srv.URL, "", HTTPServerCapabilities{APIVersion: 10}).(*httpBackend)
				}
				err := tt.call(backend)
				if tt.name == "plain list" {
					require.NoError(t, err)
					assert.Equal(t, []string{"/api/v1/sessions"}, paths)
					return
				}
				require.ErrorContains(t, err, "restart or upgrade the server")
				if versionSource == "probed" {
					assert.Equal(t, []string{"/api/v1/version"}, paths)
				} else {
					assert.Empty(t, paths)
				}
			})
		}
	}
}

func TestListModelFilterRefusesOlderServer(t *testing.T) {
	paths := []string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/version" {
			_, _ = w.Write([]byte(`{"api_version":57}`))
			return
		}
		_, _ = w.Write([]byte(`{"sessions":[],"total":0}`))
	}))
	t.Cleanup(srv.Close)
	backend := NewHTTPBackend(srv.URL, "", false, "").(*httpBackend)

	_, err := backend.List(t.Context(), service.ListFilter{Model: "gpt-6.1-sol"})
	require.ErrorContains(t, err, "server API version 57")
	assert.Equal(t, []string{"/api/v1/version"}, paths)

	paths = nil
	_, err = backend.List(t.Context(), service.ListFilter{Project: "p"})
	require.NoError(t, err)
	assert.Equal(t, []string{"/api/v1/sessions"}, paths)
}

func TestListModelAndLabelFilterProbesVersionOnce(t *testing.T) {
	paths := []string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/version" {
			_, _ = w.Write([]byte(`{"api_version":57}`))
			return
		}
		_, _ = w.Write([]byte(`{"sessions":[],"total":0}`))
	}))
	t.Cleanup(srv.Close)
	backend := NewHTTPBackend(srv.URL, "", false, "").(*httpBackend)

	_, err := backend.List(t.Context(), service.ListFilter{Model: "gpt-6.1-sol", Labels: []string{"nightly"}})
	require.ErrorContains(t, err, "server API version 57")
	assert.Equal(t, []string{"/api/v1/version"}, paths)
}

func TestUnfilteredListReportsModelAvailability(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		available  bool
	}{
		{"API 57", `{"sessions":[{"id":"s1"}],"total":1}`, false},
		{"current", `{"sessions":[{"id":"s1"}],"total":1,"models_available":true}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var paths []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				paths = append(paths, r.URL.Path)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.body))
			}))
			t.Cleanup(srv.Close)
			backend := NewHTTPBackend(srv.URL, "", false, "")
			list, err := backend.List(t.Context(), service.ListFilter{})
			require.NoError(t, err)
			assert.Equal(t, tc.available, list.ModelsAvailable)
			assert.Equal(t, []string{"/api/v1/sessions"}, paths)
		})
	}
}
