package server

import (
	"encoding/json/v2"
	"net/http"

	"github.com/danielgtaylor/huma/v2"

	"go.kenn.io/agentsview/internal/promo"
)

// registerDesktopBetaNoticeRoute lets the web UI claim the one-time Kenn
// desktop notice. The route is hidden because only the bundled UI uses it.
func (s *Server) registerDesktopBetaNoticeRoute() {
	s.handleHTTP(&huma.Operation{
		Method:  http.MethodPost,
		Path:    "/api/v1/desktop-beta-notice/claim",
		Summary: "Claim the one-time Kenn desktop notice",
		Hidden:  true,
	}, func(w http.ResponseWriter, _ *http.Request) {
		s.mu.RLock()
		disabled, dataDir := s.cfg.DisablePromo, s.cfg.DataDir
		s.mu.RUnlock()
		if disabled || s.db.ReadOnly() || !promo.Claim(dataDir) {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.MarshalWrite(w, map[string]string{"text": promo.Text, "url": promo.URL})
	})
}
