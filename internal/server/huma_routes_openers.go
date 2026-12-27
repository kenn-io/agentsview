package server

import (
	"context"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/agentsview/internal/launch"
)

func (s *Server) registerOpenersRoutes() {
	group := huma.NewGroup(s.api, "/api/v1/openers")
	configureRouteGroup(group, "Openers")

	s.get(group, "", "List openers", s.humaListOpeners)
}

type openersResponse struct {
	Openers []launch.Opener `json:"openers"`
}

func (s *Server) humaListOpeners(
	_ context.Context,
	_ *emptyInput,
) (*jsonOutput[openersResponse], error) {
	openers := s.detectOpeners()
	if openers == nil {
		openers = []launch.Opener{}
	}
	return &jsonOutput[openersResponse]{Body: openersResponse{Openers: openers}}, nil
}
