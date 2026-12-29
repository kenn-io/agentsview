package query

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
	"go.kenn.io/agentsview/internal/cli"
	"go.kenn.io/agentsview/internal/cli/daemonctl"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db/listingdb"
	"go.kenn.io/agentsview/internal/servicehttp"
)

var projectsHTTPClient = &http.Client{Timeout: 30 * time.Second}

func readProjects(cmd *cobra.Command) ([]listingdb.ProjectInfo, error) {
	if err := ApplySavedRemote(cmd); err != nil {
		return nil, err
	}
	ctx := cmd.Context()
	server, err := SelectedServer(cmd)
	if err != nil {
		return nil, err
	}
	if server.URL != "" {
		return fetchHTTPProjects(ctx, server, false, false)
	}
	appCfg, err := config.LoadMinimalFor(config.ScopeLocal)
	if err != nil {
		return nil, fmt.Errorf("loading config: %w", err)
	}
	tr, err := daemonctl.EnsureTransport(ctx, &appCfg, daemonctl.IntentRead, 0)
	if err != nil {
		return nil, err
	}
	if tr.Mode != daemonctl.TransportHTTP {
		return nil, errors.New("resolving transport: expected daemon transport")
	}
	return fetchHTTPProjects(ctx, servicehttp.Server{URL: tr.URL, Token: appCfg.AuthToken}, false, false)
}

func fetchHTTPProjects(
	ctx context.Context,
	server servicehttp.Server,
	excludeOneShot bool,
	excludeAutomated bool,
) ([]listingdb.ProjectInfo, error) {
	api, err := server.APIClient(projectsHTTPClient.Timeout)
	if err != nil {
		return nil, err
	}
	response, err := api.GetAPIV1ProjectsWithResponse(ctx, &apiclient.GetAPIV1ProjectsRequestOptions{Query: &apiclient.GetAPIV1ProjectsQuery{IncludeOneShot: new(!excludeOneShot), IncludeAutomated: new(!excludeAutomated)}})
	if response == nil {
		return nil, err
	}
	if response.StatusCode != http.StatusOK {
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

func WriteProjects(projects []listingdb.ProjectInfo, jsonOutput bool) {
	if jsonOutput {
		if projects == nil {
			projects = []listingdb.ProjectInfo{}
		}
		enc := jsontext.NewEncoder(os.Stdout, jsontext.WithIndent("  "))
		if err := json.MarshalEncode(enc, projects); err != nil {
			cli.Fatal("encoding json: %v", err)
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
		fmt.Printf("%s %d\n", cli.PadCell(name, 40), p.SessionCount)
	}
}
