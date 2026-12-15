package servicehttp

import (
	"context"
	"errors"
	"fmt"

	"go.kenn.io/agentsview/internal/apiclient"
	"go.kenn.io/agentsview/internal/service"
)

// ResolveProject asks the server to resolve cwd. The server reads the path on
// its own machine and refuses callers that are not on that machine.
func (b *httpBackend) ResolveProject(ctx context.Context, cwd string) (service.ProjectResolution, error) {
	if err := b.requireAPIVersion(ctx, service.ProjectKeyAPIVersion, "project resolution"); err != nil {
		return service.ProjectResolution{}, err
	}
	api, err := b.apiClient(b.client)
	if err != nil {
		return service.ProjectResolution{}, err
	}
	response, err := api.GetAPIV1ProjectsResolveWithResponse(ctx, &apiclient.GetAPIV1ProjectsResolveRequestOptions{
		Query: &apiclient.GetAPIV1ProjectsResolveQuery{Cwd: cwd},
	})
	if response == nil {
		return service.ProjectResolution{}, err
	}
	err = serviceResponseError(response.HTTPResponse, response.Body, err)
	if _, ok := errors.AsType[*notImplementedBodyError](err); ok {
		return service.ProjectResolution{}, fmt.Errorf("%w: %w", service.ErrProjectResolveUnsupported, err)
	}
	if err != nil {
		return service.ProjectResolution{}, err
	}
	if response.JSON200 == nil {
		return service.ProjectResolution{}, errors.New("project resolution: empty response")
	}
	return *response.JSON200, nil
}

// requireProjectKey rejects project_key on a server that would ignore it and
// return every project's sessions.
func (b *httpBackend) requireProjectKey(ctx context.Context, key string) error {
	if key == "" {
		return nil
	}
	return b.requireAPIVersion(ctx, service.ProjectKeyAPIVersion, "project_key filters")
}
