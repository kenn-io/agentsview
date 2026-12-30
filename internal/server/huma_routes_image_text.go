package server

import (
	"context"
	"net/http"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/agentsview/internal/imagetext"
)

type ImageTextRuntime interface {
	Status(context.Context) (imagetext.ImageTextStatus, error)
	SetPaused(context.Context, bool) error
}

func WithImageTextRuntime(runtime ImageTextRuntime) Option {
	return func(s *Server) { s.imageTextRuntime = runtime }
}

type imageTextInput struct {
	Body struct {
		Paused bool `json:"paused"`
	}
}

func (s *Server) registerImageTextRoutes() {
	group := huma.NewGroup(s.api, "/api/v1/image-text")
	configureRouteGroup(group, "Image text")
	s.get(group, "", "Get screenshot search status", s.humaImageTextStatus)
	s.put(group, "", "Turn on, pause, or resume screenshot search", s.humaSetImageText)
}

func (s *Server) humaSetImageText(ctx context.Context, in *imageTextInput) (*jsonOutput[imagetext.ImageTextStatus], error) {
	if s.imageTextRuntime != nil {
		if err := s.imageTextRuntime.SetPaused(ctx, in.Body.Paused); err != nil {
			return nil, apiError(http.StatusInternalServerError, err.Error())
		}
	}
	return s.humaImageTextStatus(ctx, nil)
}

func (s *Server) humaImageTextStatus(ctx context.Context, _ *emptyInput) (*jsonOutput[imagetext.ImageTextStatus], error) {
	if s.imageTextRuntime == nil {
		return nil, apiError(http.StatusNotImplemented, "Screenshot search needs a writable local archive with transcripts.")
	}
	status, err := s.imageTextRuntime.Status(ctx)
	if err != nil {
		return nil, apiError(http.StatusInternalServerError, err.Error())
	}
	return &jsonOutput[imagetext.ImageTextStatus]{Body: status}, nil
}
