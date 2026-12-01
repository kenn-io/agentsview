package main

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/agentsview/internal/apiclient"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/servicehttp"
)

var projectsHTTPClient = &http.Client{Timeout: 30 * time.Second}

func readProjects(cmd *cobra.Command) ([]db.ProjectInfo, error) {
	if err := applySavedRemote(cmd); err != nil {
		return nil, err
	}
	ctx := cmd.Context()
	server, _ := cmd.Flags().GetString("server")
	if server != "" && pgReadRequested(cmd) {
		return nil, errServerWithPG()
	}
	if server != "" {
		token, err := explicitServerToken(cmd)
		if err != nil {
			return nil, err
		}
		return fetchHTTPProjects(ctx, transport{URL: server}, token, false, false)
	}
	if pgReadRequested(cmd) {
		store, cleanup, err := openReportPGStore(cmd)
		if err != nil {
			return nil, err
		}
		defer cleanup()
		return store.GetProjects(ctx, false, false)
	}
	appCfg, err := config.LoadMinimalFor(config.ScopeLocal)
	if err != nil {
		return nil, fmt.Errorf("loading config: %w", err)
	}
	tr, err := ensureTransportContext(ctx, &appCfg, transportIntentRead, 0)
	if err != nil {
		return nil, err
	}
	if tr.Mode != transportHTTP {
		return nil, errors.New("resolving transport: expected daemon transport")
	}
	return fetchHTTPProjects(ctx, tr, appCfg.AuthToken, false, false)
}

func fetchHTTPProjects(
	ctx context.Context,
	tr transport,
	authToken string,
	excludeOneShot bool,
	excludeAutomated bool,
) ([]db.ProjectInfo, error) {
	api, err := transportAPIClient(ctx, tr, authToken, projectsHTTPClient)
	if err != nil {
		return nil, err
	}
	response, err := api.GetAPIV1ProjectsWithResponse(ctx, &apiclient.GetAPIV1ProjectsRequestOptions{Query: &apiclient.GetAPIV1ProjectsQuery{IncludeOneShot: new(!excludeOneShot), IncludeAutomated: new(!excludeAutomated)}})
	if response == nil {
		return nil, err
	}
	if response.StatusCode != http.StatusOK {
		if apiclient.SameOriginResponse(response.HTTPResponse) {
			return nil, servicehttp.ResponseError(response.HTTPResponse, response.Body, err)
		}
		return nil, fmt.Errorf("projects: HTTP %d: %s", response.StatusCode, strings.TrimSpace(string(response.Body)))
	}
	if err != nil {
		return nil, err
	}
	if len(response.Body) == 0 {
		return nil, io.ErrUnexpectedEOF
	}
	return response.JSON200.Projects, nil
}

func writeProjects(projects []db.ProjectInfo, jsonOutput bool) {
	if jsonOutput {
		if projects == nil {
			projects = []db.ProjectInfo{}
		}
		enc := jsontext.NewEncoder(os.Stdout, jsontext.WithIndent("  "))
		if err := json.MarshalEncode(enc, projects); err != nil {
			fatal("encoding json: %v", err)
		}
		return
	}

	if len(projects) == 0 {
		fmt.Println("No projects found.")
		return
	}

	fmt.Printf("%-40s %s\n", "PROJECT", "SESSIONS")
	for _, p := range projects {
		name := p.Name
		if name == "" {
			name = "(none)"
		}
		fmt.Printf("%-40s %d\n", name, p.SessionCount)
	}
}
