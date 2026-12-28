package server

import (
	"context"
	"net/http"

	"github.com/danielgtaylor/huma/v2"

	"go.kenn.io/agentsview/internal/archivedb"
)

func (s *Server) registerConversationExportRoutes() {
	group := huma.NewGroup(s.api, "/api/v1")
	configureRouteGroup(group, "Export")

	s.postLong(group, "/export/conversations/initialize",
		"Initialize conversation export", s.humaInitializeConversationExport)
}

type conversationExportInitializeResponse struct {
	DatabaseID  string `json:"database_id" doc:"Archive generation that now serves conversation exports"`
	Initialized bool   `json:"initialized" doc:"Whether this request built the projection"`
}

func (s *Server) conversationBuildContext() context.Context {
	if s.baseCtx != nil {
		return s.baseCtx
	}
	return context.Background()
}

// The export CLI reads the archive read-only, so a cold archive asks the
// daemon that owns the writer to build the projection before its first walk.
func (s *Server) humaInitializeConversationExport(
	ctx context.Context, _ *emptyInput,
) (*jsonOutput[conversationExportInitializeResponse], error) {
	local, ok := s.db.(*archivedb.DB)
	if !ok {
		return nil, apiError(http.StatusNotImplemented, "not available in remote mode")
	}
	// The build serves later exports, so a caller leaving must not cancel it.
	buildCtx := s.conversationBuildContext()
	initialized, err := local.EnsureConversationExportInitialized(buildCtx)
	if err != nil {
		if handled := handleHumaReadOnly(err); handled != nil {
			return nil, handled
		}
		return nil, internalError("initialize conversation export", err)
	}
	databaseID, err := local.GetOrCreateDatabaseID(ctx)
	if err != nil {
		return nil, internalError("initialize conversation export", err)
	}
	return &jsonOutput[conversationExportInitializeResponse]{
		Body: conversationExportInitializeResponse{DatabaseID: databaseID, Initialized: initialized},
	}, nil
}
