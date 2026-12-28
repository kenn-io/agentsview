package server

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db/usagedb"
	"go.kenn.io/agentsview/internal/service"
)

type delayedUsageStore struct {
	archivedb.Store
	delay time.Duration
}

func (s delayedUsageStore) GetDailyUsage(ctx context.Context, f usagedb.UsageFilter) (usagedb.DailyUsageResult, error) {
	select {
	case <-ctx.Done():
		return usagedb.DailyUsageResult{}, ctx.Err()
	case <-time.After(s.delay):
		return s.Store.GetDailyUsage(ctx, f)
	}
}

func (s delayedUsageStore) GetTopSessionsByCost(ctx context.Context, f usagedb.UsageFilter, limit int) ([]usagedb.TopSessionEntry, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(s.delay):
		return s.Store.GetTopSessionsByCost(ctx, f, limit)
	}
}

func TestUsageSummaryWaitsForPreparationBeyondWriteTimeout(t *testing.T) {
	for _, path := range []string{
		"/summary", "/summary/stream", "/top-sessions",
		"/comparison", "/pairwise-comparison",
	} {
		t.Run(path, func(t *testing.T) {
			s := testServer(t, 10*time.Millisecond) //nolint:kennlint // deadlinetest: absence check; usage preparation must outlive the write deadline without a timeout response
			s.db = delayedUsageStore{Store: s.db, delay: 50 * time.Millisecond}
			s.sessions = service.NewReadOnlyBackend(s.db)
			ts := httptest.NewServer(s.Handler())
			t.Cleanup(ts.Close)
			params := oneDayUsageRange + "&current_microdollars=0&left_dimension=model&left_value=model-a&right_dimension=model&right_value=model-b"
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+"/api/v1/usage"+path+"?"+params, nil)
			require.NoError(t, err)
			req.Host = "127.0.0.1:0"
			resp, err := ts.Client().Do(req)
			require.NoError(t, err)
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
			if path == "/summary" || path == "/summary/stream" {
				assert.Contains(t, string(body), `"daily":[]`)
			}
			if path == "/summary/stream" {
				assert.Equal(t, "text/event-stream", resp.Header.Get("Content-Type"))
				assert.Contains(t, string(body), "event: progress\n")
				assert.Contains(t, string(body), "event: done\n")
				assert.Contains(t, string(body), "Reading archived sessions for this report")
			}
		})
	}
}

func TestUsageSummaryStreamReportsBeforeQueryFinishesAndCancels(t *testing.T) {
	t.Parallel()
	s := testServer(t, time.Second)
	entered := make(chan struct{})
	canceled := make(chan struct{})
	s.db = &waitingUsageStore{
		Store: s.db, entered: entered, canceled: canceled,
	}
	s.sessions = service.NewReadOnlyBackend(s.db)
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		ts.URL+"/api/v1/usage/summary/stream?"+oneDayUsageRange, nil)
	require.NoError(t, err)
	req.Host = "127.0.0.1:0"
	resp, err := ts.Client().Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	data := make([]byte, len("event: progress\n"))
	_, err = io.ReadFull(resp.Body, data)
	require.NoError(t, err)
	assert.Equal(t, "event: progress\n", string(data), "progress must arrive while the query is blocked")
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "usage query did not start")
	}
	cancel()
	select {
	case <-canceled:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "disconnect did not cancel the usage query")
	}
}

type waitingUsageStore struct {
	archivedb.Store
	entered, canceled chan struct{}
}

func (s *waitingUsageStore) GetDailyUsage(ctx context.Context, _ usagedb.UsageFilter) (usagedb.DailyUsageResult, error) {
	close(s.entered)
	<-ctx.Done()
	close(s.canceled)
	return usagedb.DailyUsageResult{}, ctx.Err()
}
