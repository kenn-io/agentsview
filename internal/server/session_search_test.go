package server_test

import (
	"bytes"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/server"
	"go.kenn.io/agentsview/internal/service"
)

func TestHandleSearchSession(t *testing.T) {
	t.Parallel()

	te := setup(t)
	te.seedSession(t, "s1", "proj", 4)
	te.seedMessages(t, "s1", 4, func(i int, m *db.Message) {
		switch i {
		case 0:
			m.Content = "Hello world, this is a test"
		case 1:
			m.Content = "import os; print(os.getcwd())"
		case 2:
			m.Content = "Another message about testing"
		case 3:
			m.Content = "No special content here"
		}
		m.ContentLength = len(m.Content)
	})

	// Second session to verify isolation
	te.seedSession(t, "s2", "proj", 1)
	te.seedMessages(t, "s2", 1, func(_ int, m *db.Message) {
		m.Content = "test content in other session"
		m.ContentLength = len(m.Content)
	})

	type searchResp struct {
		Ordinals []int `json:"ordinals"`
	}

	tests := []struct {
		name         string
		sessionID    string
		query        string
		wantStatus   int
		wantOrdinals []int
	}{
		{
			name:         "matches single message",
			sessionID:    "s1",
			query:        "Hello",
			wantStatus:   200,
			wantOrdinals: []int{0},
		},
		{
			name:         "case insensitive match",
			sessionID:    "s1",
			query:        "IMPORT",
			wantStatus:   200,
			wantOrdinals: []int{1},
		},
		{
			name:         "matches multiple messages",
			sessionID:    "s1",
			query:        "test",
			wantStatus:   200,
			wantOrdinals: []int{0, 2},
		},
		{
			name:         "no match returns empty slice",
			sessionID:    "s1",
			query:        "nonexistent",
			wantStatus:   200,
			wantOrdinals: []int{},
		},
		{
			name:         "scoped to session — does not include s2 results",
			sessionID:    "s1",
			query:        "other session",
			wantStatus:   200,
			wantOrdinals: []int{},
		},
		{
			name:         "empty query returns empty slice",
			sessionID:    "s1",
			query:        "",
			wantStatus:   200,
			wantOrdinals: []int{},
		},
		{
			name:         "results in ordinal order",
			sessionID:    "s1",
			query:        "test",
			wantStatus:   200,
			wantOrdinals: []int{0, 2},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			path := "/api/v1/sessions/" + tt.sessionID + "/search"
			if tt.query != "" {
				path += "?q=" + url.QueryEscape(tt.query)
			}
			w := te.get(t, path)
			assertStatus(t, w, tt.wantStatus)

			resp := decode[searchResp](t, w)
			if resp.Ordinals == nil {
				resp.Ordinals = []int{}
			}
			require.Len(t, resp.Ordinals, len(tt.wantOrdinals), "ordinals = %v", resp.Ordinals)
			for i, ord := range resp.Ordinals {
				assert.Equal(t, tt.wantOrdinals[i], ord, "ordinal[%d]", i)
			}
		})
	}
}

// captureContentSearchLog collects the content search log lines written while
// the test runs. Tests using it stay serial because the logger is global.
func captureContentSearchLog(t *testing.T) func() []string {
	t.Helper()
	var buf bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(prev) })
	return func() []string {
		var lines []string
		for line := range strings.SplitSeq(buf.String(), "\n") {
			if strings.Contains(line, "content search:") {
				lines = append(lines, line)
			}
		}
		return lines
	}
}

type plainTestStore struct {
	db.Store
}

func TestContentSearchLogsReaderSlotWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		lines := captureContentSearchLog(t)
		te := setup(t)
		te.seedSession(t, "s1", "proj", 1)
		te.seedMessages(t, "s1", 1, func(_ int, m *db.Message) {
			m.Content = "secretneedle"
			m.ContentLength = len(m.Content)
		})
		var releases []func()
		for {
			release, ok := te.db.TryHoldContentScanSlotForTest()
			if !ok {
				break
			}
			releases = append(releases, release)
		}
		require.NotEmpty(t, releases)
		go func() {
			time.Sleep(2 * time.Second)
			for _, release := range releases {
				release()
			}
		}()

		w := te.get(t, "/api/v1/search/content?pattern=secretneedle&date=2025-01-15"+
			"&date_from=2025-01-01&date_to=2025-01-31&active_since=2025-01-02T00:00:00Z"+
			"&exclude_active_since=2025-02-01T00:00:00Z&timezone=America/New_York")

		require.Equal(t, http.StatusOK, w.Code, "body: %s", w.Body.String())
		got := lines()
		require.Len(t, got, 1)
		assert.Contains(t, got[0], `content search: mode=substring date="2025-01-15" date_from="2025-01-01" `+
			`date_to="2025-01-31" active_since="2025-01-02T00:00:00Z" exclude_active_since="2025-02-01T00:00:00Z" `+
			`timezone="America/New_York" wait=2s elapsed=2s status=ok`)
		assert.NotContains(t, got[0], "secretneedle")
	})
}

func TestContentSearchLogsOneLinePerRequest(t *testing.T) {
	te := setup(t)
	te.seedSession(t, "s1", "proj", 1)
	te.seedMessages(t, "s1", 1, func(_ int, m *db.Message) {
		m.Content = "secretneedle"
		m.ContentLength = len(m.Content)
	})
	cfg := config.Config{Host: "127.0.0.1"}
	plainHandler := wrapTestHandler(cfg, server.New(cfg, plainTestStore{Store: te.db}, nil).Handler())

	tests := []struct {
		name    string
		handler http.Handler
		query   string
		intent  bool
		want    []string
		absent  string
	}{
		{
			name:    "non-SQLite store",
			handler: plainHandler,
			query:   "pattern=secretneedle",
			want:    []string{"mode=substring", `timezone="UTC"`, "wait=n/a", "status=ok"},
		},
		{
			name:  "empty pattern",
			query: "pattern=",
			want:  []string{"mode=n/a", "status=error"},
		},
		{
			name:  "concepts without intent",
			query: "concepts=secretneedle&concepts=secretother",
			want:  []string{"mode=semantic", "status=error"},
		},
		{
			name:   "regex failure",
			query:  "pattern=secret%5Bneedle&mode=regex",
			want:   []string{"mode=regex", "status=error"},
			absent: "[needle",
		},
		{
			name:  "bad timezone",
			query: "pattern=secretneedle&timezone=America/New_Yrok",
			want:  []string{`timezone="America/New_Yrok"`, "status=error"},
		},
		{
			name:   "long bad timezone",
			query:  "pattern=secretneedle&timezone=" + strings.Repeat("Z", 100) + "%22%0Aforged=1",
			want:   []string{`timezone="` + strings.Repeat("Z", 64) + `..."`, "status=error"},
			absent: strings.Repeat("Z", 65),
		},
		{
			name:  "quoted bad timezone",
			query: "pattern=secretneedle&timezone=Bad%22%0AZone",
			want:  []string{`timezone="Bad\"\nZone"`, "status=error"},
		},
		{
			name:   "hybrid keyword fallback",
			query:  "pattern=secretneedle&mode=hybrid&allow_keyword_fallback=true",
			intent: true,
			want:   []string{"mode=hybrid_keyword", "status=ok"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.intent {
				te.requireFTS(t)
			}
			lines := captureContentSearchLog(t)
			handler := te.handler
			if tt.handler != nil {
				handler = tt.handler
			}
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/search/content?"+tt.query, nil)
			if tt.intent {
				req.Header.Set(service.SemanticSearchIntentHeader, service.SemanticSearchIntentValue)
			}
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, req)

			got := lines()
			require.Len(t, got, 1, "body: %s", w.Body.String())
			for _, want := range tt.want {
				assert.Contains(t, got[0], want)
			}
			assert.NotContains(t, got[0], "secret")
			if tt.absent != "" {
				assert.NotContains(t, got[0], tt.absent)
			}
		})
	}
}
