package server

import (
	"context"

	"github.com/danielgtaylor/huma/v2"

	"go.kenn.io/agentsview/internal/db/analyticsdb"
)

type recentFileActivityInput struct {
	Limit    int    `query:"limit" minimum:"1" maximum:"200" default:"50" doc:"Max files per page"`
	Offset   int    `query:"offset" minimum:"0" default:"0" doc:"Files to skip"`
	Project  string `query:"project" doc:"Filter by project"`
	Search   string `query:"search" doc:"Case-insensitive file path substring; a local archive also ignores accents"`
	Category string `query:"category" doc:"Exact tool call category (e.g. Read); omit to include Edit and Write"`
}

func (s *Server) registerRecentFileActivityRoutes() {
	group := huma.NewGroup(s.api, "/api/v1")
	configureRouteGroup(group, "RecentFileActivity")
	s.get(group, "/recent-edits", "List recent file activity", s.humaRecentFileActivity)
}

func (s *Server) humaRecentFileActivity(
	ctx context.Context, in *recentFileActivityInput,
) (*jsonOutput[analyticsdb.RecentFileActivityResult], error) {
	res, err := s.db.RecentFileActivity(ctx, analyticsdb.RecentFileActivityParams{
		Project:         in.Project,
		Search:          in.Search,
		Category:        in.Category,
		Limit:           in.Limit,
		Offset:          in.Offset,
		MaxCallsPerFile: 20,
	})
	if err != nil {
		return nil, serverError(err)
	}
	return &jsonOutput[analyticsdb.RecentFileActivityResult]{Body: res}, nil
}
