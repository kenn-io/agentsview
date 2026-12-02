package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humago"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
)

func TestImageMaintenancePartialErrors(t *testing.T) {
	for _, tc := range []struct {
		name    string
		err     error
		status  int
		retry   string
		message string
		stale   bool
		changed int
	}{
		{"failure", errors.New("disk full"), http.StatusInternalServerError, "", "operation failed after changing 3 image payloads; retry to finish", false, 2},
		{"deadline", context.DeadlineExceeded, http.StatusGatewayTimeout, "", "operation failed after changing 3 image payloads; retry to finish", false, 1},
		{"writer closed", db.ErrWriterClosed, http.StatusServiceUnavailable, "5", "archive is read-only for a maintenance pass; retry after it finishes", false, 1},
		{"writer closed during rebuild", db.ErrWriterClosed, http.StatusServiceUnavailable, "5", "archive is read-only while it rebuilds", true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			configureHuma()
			mux := http.NewServeMux()
			api := humago.New(mux, huma.DefaultConfig("test", "1"))
			var s *Server
			if tc.stale {
				s = newSyncRouteFixture(t, withStaleDB()).srv
			} else {
				s = newSyncRouteFixture(t).srv
			}
			huma.Register(api, huma.Operation{Method: http.MethodPost, Path: "/cleanup"}, func(ctx context.Context, _ *struct{}) (*jsonOutput[db.StripImagesReport], error) {
				return s.applyImageMaintenance(ctx, "cleanup", func() (db.StripImagesReport, error) {
					return db.StripImagesReport{Changed: tc.changed, Payloads: 3}, fmt.Errorf("later session: %w", tc.err)
				})
			})
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/cleanup", nil))
			assert.Equal(t, tc.status, w.Code)
			assert.Equal(t, tc.retry, w.Header().Get("Retry-After"))
			var body struct {
				Message         string `json:"error"`
				ChangedPayloads *int64 `json:"changed_payloads"`
			}
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
			require.NotNil(t, body.ChangedPayloads)
			assert.Equal(t, int64(3), *body.ChangedPayloads)
			assert.Equal(t, tc.message, body.Message)
		})
	}
}
