package server

import (
	"context"
	"errors"
	"net/http"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/rawwatch"
	"go.kenn.io/kit/atomicfile"
)

// WithRawCaptureStatus serves the daemon's hosted raw-capture status snapshot.
func WithRawCaptureStatus(board *rawwatch.StatusBoard) Option {
	return func(s *Server) {
		s.rawCaptureStatus = board
	}
}

func (s *Server) registerDaemonRoutes() {
	group := huma.NewGroup(s.api, "/api/v1/daemon")
	configureRouteGroup(group, "Daemon")
	s.post(group, "/persist", "Keep the daemon running until stopped", s.humaPersistDaemon)
	s.post(group, "/restart", "Restart the daemon with saved settings", s.humaRestartDaemon)
	registerRoute(group,
		http.MethodGet, "/raw-sync", "Read daemon raw-sync upload status",
		s.humaDaemonRawSyncStatus, s.humaTimeout(),
	)
}

func (s *Server) restartSupported() bool {
	return s.restartDaemon != nil
}

// ConfigSnapshot returns the server's current settings, including saves
// made through the API since it started. A restart rebuilds its replacement
// from this once the server has stopped, so no completed save is lost.
func (s *Server) ConfigSnapshot() config.Config {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cfg
}

func (s *Server) humaRestartDaemon(ctx context.Context, _ *emptyInput) (*jsonOutput[map[string]bool], error) {
	if !s.restartSupported() {
		return nil, apiError(http.StatusNotImplemented, "Restart AgentsView the way you started it, then reload this page.")
	}
	s.mu.RLock()
	current := s.cfg
	s.mu.RUnlock()
	if err := s.restartDaemon(ctx, current); err != nil {
		return nil, apiError(http.StatusInternalServerError, err.Error())
	}
	return &jsonOutput[map[string]bool]{Body: map[string]bool{"restarting": true}}, nil
}

func (s *Server) humaPersistDaemon(_ context.Context, _ *emptyInput) (*jsonOutput[map[string]bool], error) {
	if s.persistDaemon == nil {
		return nil, apiError(http.StatusNotImplemented, "daemon lifetime is unavailable on this server")
	}
	err := s.persistDaemon()
	if err == nil || errors.Is(err, atomicfile.ErrPublished) {
		s.idle.DisableShutdown()
	}
	if err != nil {
		return nil, apiError(http.StatusInternalServerError, err.Error())
	}
	return &jsonOutput[map[string]bool]{Body: map[string]bool{"persistent": true}}, nil
}

func (s *Server) humaDaemonRawSyncStatus(
	_ context.Context, _ *struct{},
) (*jsonOutput[rawwatch.UploadStatus], error) {
	if s.rawCaptureStatus == nil {
		return &jsonOutput[rawwatch.UploadStatus]{
			Body: rawwatch.UploadStatus{
				Enabled: false,
				State:   rawwatch.StateDisabled,
			},
		}, nil
	}
	return &jsonOutput[rawwatch.UploadStatus]{Body: s.rawCaptureStatus.Snapshot()}, nil
}
