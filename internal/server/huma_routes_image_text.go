package server

import (
	"context"
	"errors"
	"net/http"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/agentsview/internal/imagetext"
)

var ErrImageTextUnavailable = errors.New("Screenshot search needs a writable local archive with transcripts, on Windows, Linux, or a Mac with Apple silicon.")

type ImageTextRuntime interface {
	Status(context.Context) (imagetext.ImageTextStatus, error)
	SetPaused(bool) error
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
		if err := s.imageTextRuntime.SetPaused(in.Body.Paused); err != nil {
			if errors.Is(err, ErrImageTextUnavailable) {
				return nil, apiError(http.StatusNotImplemented, err.Error())
			}
			return nil, internalError("saving screenshot search settings", err)
		}
	}
	return s.humaImageTextStatus(ctx, nil)
}

func (s *Server) humaImageTextStatus(ctx context.Context, _ *emptyInput) (*jsonOutput[imagetext.ImageTextStatus], error) {
	if s.imageTextRuntime == nil {
		return nil, apiError(http.StatusNotImplemented, ErrImageTextUnavailable.Error())
	}
	status, err := s.imageTextRuntime.Status(ctx)
	if errors.Is(err, ErrImageTextUnavailable) {
		return nil, apiError(http.StatusNotImplemented, err.Error())
	}
	if err != nil {
		return nil, internalError("getting screenshot search status", err)
	}
	return &jsonOutput[imagetext.ImageTextStatus]{Body: status}, nil
}
