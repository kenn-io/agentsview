package clickhouse

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/storage"
)

func TestReplicaTargetMapsPushVectors(t *testing.T) {
	assert.True(t, ReplicaTarget(config.ClickHouseConfig{URL: "clickhouse://h/db"}).PushVectors,
		"push_vectors defaults to enabled")
	off := false
	assert.False(t, ReplicaTarget(config.ClickHouseConfig{URL: "clickhouse://h/db", PushVectors: &off}).PushVectors)
	on := true
	assert.True(t, ReplicaTarget(config.ClickHouseConfig{URL: "clickhouse://h/db", PushVectors: &on}).PushVectors)
}

func TestReplicaTargetCarriesPushBatchSize(t *testing.T) {
	assert.Zero(t, ReplicaTarget(config.ClickHouseConfig{URL: "clickhouse://h/db"}).PushBatchSize,
		"an unset push_batch_size leaves the push default in place")
	size := 250
	assert.Equal(t, 250,
		ReplicaTarget(config.ClickHouseConfig{URL: "clickhouse://h/db", PushBatchSize: &size}).PushBatchSize)
}

func TestNewPusherRejectsNegativePushBatchSize(t *testing.T) {
	_, err := Backend{}.NewPusher(t.Context(), storage.ReplicaTarget{
		URL:           "clickhouse://localhost:9000/agentsview",
		MachineName:   "m",
		PushBatchSize: -1,
	}, nil, storage.PusherOptions{})
	require.EqualError(t, err, "clickhouse push_batch_size must be at least 1, got -1")
}

func TestNewChecksConnectivityAndToleratesMissingDatabase(t *testing.T) {
	local := dbtest.OpenTestDB(t)

	for _, tc := range []struct {
		name string
		url  string
	}{
		{name: "unreachable native", url: "clickhouse://127.0.0.1:1/agentsview"},
		{name: "unreachable http", url: "http://127.0.0.1:1/agentsview"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := New(t.Context(), Target{URL: tc.url}, local, "test", storage.PusherOptions{})
			if s != nil {
				t.Cleanup(func() { _ = s.Close() })
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), "connecting to clickhouse")
		})
	}

	t.Run("missing mirror database succeeds without holding a connection", func(t *testing.T) {
		var requests int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests++
			w.Header().Set("X-ClickHouse-Exception-Code", "81")
			w.WriteHeader(http.StatusNotFound)
			_, _ = fmt.Fprint(w, "Code: 81. DB::Exception: Database agentsview_missing does not exist. (UNKNOWN_DATABASE)")
		}))
		t.Cleanup(srv.Close)

		s, err := New(
			t.Context(), Target{URL: srv.URL + "/agentsview_missing"},
			local, "test", storage.PusherOptions{},
		)
		require.NoError(t, err)
		t.Cleanup(func() { _ = s.Close() })
		assert.Positive(t, requests, "New must probe the ClickHouse server")
		assert.Nil(t, s.conn, "a missing database leaves connection creation to EnsureSchema")
	})

	t.Run("authentication error fails immediately", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-ClickHouse-Exception-Code", "516")
			w.WriteHeader(http.StatusForbidden)
			_, _ = fmt.Fprint(w, "Code: 516. DB::Exception: Authentication failed. (AUTHENTICATION_FAILED)")
		}))
		t.Cleanup(srv.Close)

		s, err := New(
			t.Context(), Target{URL: srv.URL + "/agentsview"},
			local, "test", storage.PusherOptions{},
		)
		if s != nil {
			t.Cleanup(func() { _ = s.Close() })
		}
		require.Error(t, err)
		assert.Contains(t, err.Error(), "connecting to clickhouse")
	})
}

func TestResolveTargetDropsBlankProjectFilters(t *testing.T) {
	t.Parallel()
	cfg := config.Config{
		ClickHouse: config.ClickHouseConfig{
			URL:             "clickhouse://localhost:9000/agentsview",
			Projects:        []string{"", "   "},
			ExcludeProjects: []string{" ", "private"},
		},
	}
	resolved, err := Backend{}.ResolveTarget(cfg, storage.ReplicaTargetRef{IsDefault: true})
	require.NoError(t, err)
	assert.Empty(t, resolved.Projects)
	assert.Equal(t, []string{"private"}, resolved.ExcludeProjects)
	require.NoError(t, storage.ValidateProjectFilters(resolved.Projects, resolved.ExcludeProjects))
}
