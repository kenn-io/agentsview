package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
	"go.kenn.io/agentsview/internal/apiclient"
	"go.kenn.io/agentsview/internal/cli"
	"go.kenn.io/agentsview/internal/cli/daemonctl"
	"go.kenn.io/agentsview/internal/cli/query"
	"go.kenn.io/agentsview/internal/cli/vectors"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db/annotationdb"
	"go.kenn.io/agentsview/internal/requestsign"
	"go.kenn.io/kit/tui/termtext"
)

type insightListResponse struct {
	Insights []annotationdb.Insight `json:"insights"`
}

// insightHTTPError keeps the status available to commands while preserving
// the server's normal daemon error text.
type insightHTTPError struct {
	status int
	err    error
}

func (e *insightHTTPError) Error() string { return e.err.Error() }

func (e *insightHTTPError) Unwrap() error { return e.err }

func newInsightCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "insight",
		Short: "Generate and inspect stored Activity Insights",
		Long: "Read stored Activity Insights or ask a configured analysis agent to generate a new one through the daemon. " +
			"Generation can invoke an external agent and needs the corresponding setup.",
		Example: "  agentsview insight list --json\n" +
			"  agentsview insight get <id> --json",
		GroupID:      cli.GroupData,
		SilenceUsage: true,
		Args:         cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return cmd.Help()
		},
	}
	cli.RegisterFormatFlags(cmd.PersistentFlags())
	cmd.PersistentFlags().String(
		"server", "", "Remote daemon URL for insight API requests",
	)
	cmd.PersistentFlags().String(
		"server-token-file", "",
		"File containing bearer token for explicit --server requests",
	)
	query.AddLocalReadFlag(cmd, cmd.PersistentFlags())

	cmd.AddCommand(newInsightListCommand())
	cmd.AddCommand(newInsightGetCommand())
	cmd.AddCommand(newInsightGenerateCommand())
	return cmd
}

func newInsightListCommand() *cobra.Command {
	var insightType string
	var project string
	var dateFrom string
	var dateTo string
	cmd := &cobra.Command{
		Use:          "list",
		Short:        "List stored insights",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := query.ApplySavedRemote(cmd); err != nil {
				return err
			}
			tr, token, err := resolveInsightTransport(cmd)
			if err != nil {
				return err
			}
			query := url.Values{}
			if insightType != "" {
				query.Set("type", insightType)
			}
			if project != "" {
				query.Set("project", project)
			}
			if dateFrom != "" {
				query.Set("date_from", dateFrom)
			}
			if dateTo != "" {
				query.Set("date_to", dateTo)
			}
			resp, err := doInsightRequest(
				cmd.Context(), tr, token, http.MethodGet,
				"/api/v1/insights", query, nil,
			)
			if err != nil {
				return err
			}
			defer resp.Body.Close()

			var result insightListResponse
			if err := json.UnmarshalRead(resp.Body, &result); err != nil {
				return fmt.Errorf("decoding insight list: %w", err)
			}
			if result.Insights == nil {
				result.Insights = []annotationdb.Insight{}
			}
			if cli.OutputFormat(cmd) == "json" {
				return json.MarshalEncode(
					jsontext.NewEncoder(cmd.OutOrStdout()), result,
				)
			}
			return printInsightList(cmd.OutOrStdout(), result.Insights)
		},
	}
	cmd.Flags().StringVar(&insightType, "type", "", "Filter by insight type")
	cmd.Flags().StringVar(&project, "project", "", "Filter by project")
	cmd.Flags().StringVar(&dateFrom, "date-from", "", "Filter from date (YYYY-MM-DD)")
	cmd.Flags().StringVar(&dateTo, "date-to", "", "Filter through date (YYYY-MM-DD)")
	return cmd
}

func newInsightGetCommand() *cobra.Command {
	return &cobra.Command{
		Use:          "get <id>",
		Short:        "Get one stored insight",
		Args:         cobra.ExactArgs(1),
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := strconv.ParseInt(args[0], 10, 64)
			if err != nil {
				return fmt.Errorf("invalid insight ID %q: %w", args[0], err)
			}
			if err := query.ApplySavedRemote(cmd); err != nil {
				return err
			}
			tr, token, err := resolveInsightTransport(cmd)
			if err != nil {
				return err
			}
			resp, err := doInsightRequest(
				cmd.Context(), tr, token, http.MethodGet,
				"/api/v1/insights/"+strconv.FormatInt(id, 10), nil, nil,
			)
			if err != nil {
				httpErr, hasHttpErr := errors.AsType[*insightHTTPError](err)
				if hasHttpErr &&
					httpErr.status == http.StatusNotFound {
					return fmt.Errorf("insight %d not found", id)
				}
				return err
			}
			defer resp.Body.Close()

			var result annotationdb.Insight
			if err := json.UnmarshalRead(resp.Body, &result); err != nil {
				return fmt.Errorf("decoding insight: %w", err)
			}
			return printInsight(cmd, &result)
		},
	}
}

type insightGenerateRequest struct {
	Type           string `json:"type"`
	DateFrom       string `json:"date_from"`
	DateTo         string `json:"date_to"`
	Project        string `json:"project,omitempty"`
	Prompt         string `json:"prompt,omitempty"`
	SessionID      string `json:"session_id,omitempty"`
	Agent          string `json:"agent,omitempty"`
	AutomatedScope string `json:"automated_scope,omitempty"`
	Timezone       string `json:"timezone,omitempty"`
}

func newInsightGenerateCommand() *cobra.Command {
	var req insightGenerateRequest
	cmd := &cobra.Command{
		Use:          "generate",
		Short:        "Generate and store a new insight via the daemon",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := cli.RejectBlankFilters(cmd, "project", "session-id"); err != nil {
				return err
			}
			tr, token, err := resolveInsightTransport(cmd)
			if err != nil {
				return err
			}
			if req.SessionID != "" && strings.TrimSpace(req.Timezone) == "" {
				req.Timezone = cli.LocalTimezone()
			}
			result, err := postInsightGenerate(
				cmd.Context(), tr, token, req, cmd.ErrOrStderr(),
			)
			if err != nil {
				return err
			}
			return printInsight(cmd, result)
		},
	}
	flags := cmd.Flags()
	flags.StringVar(
		&req.Type, "type", "daily_activity",
		"Insight type: daily_activity, agent_analysis, or tool_effectiveness (requires --session-id)",
	)
	flags.StringVar(&req.DateFrom, "date-from", "", "Start date (YYYY-MM-DD)")
	flags.StringVar(&req.DateTo, "date-to", "", "End date (YYYY-MM-DD)")
	flags.StringVar(&req.Project, "project", "", "Project to include")
	flags.StringVar(&req.Prompt, "prompt", "", "Optional focus prompt")
	flags.StringVar(&req.SessionID, "session-id", "", "Session ID for agent_analysis or tool_effectiveness")
	flags.StringVar(&req.Agent, "agent", "", "Agent used by the server")
	flags.StringVar(
		&req.AutomatedScope, "automated-scope", "",
		"Session scope: human, all, or automated",
	)
	flags.StringVar(
		&req.Timezone, "timezone", "",
		"IANA timezone for the date range (empty means local with --session-id, else UTC)",
	)
	return cmd
}

func resolveInsightTransport(
	cmd *cobra.Command,
) (daemonctl.Transport, string, error) {
	remote, _ := cmd.Flags().GetString("server")
	remote = strings.TrimSpace(remote)
	if remote != "" {
		token, err := query.ExplicitServerToken(cmd)
		if err != nil {
			return daemonctl.Transport{}, "", err
		}
		return daemonctl.Transport{
			Mode: daemonctl.TransportHTTP,
			URL:  remote,
		}, token, nil
	}

	cfg, err := config.LoadPFlagsFor(cmd.Flags(), config.ScopeLocal)
	if err != nil {
		return daemonctl.Transport{}, "", fmt.Errorf("loading config: %w", err)
	}
	tr, err := daemonctl.EnsureTransport(
		cmd.Context(), &cfg, daemonctl.IntentRead, 0,
	)
	if err != nil {
		return daemonctl.Transport{}, "", err
	}
	if tr.Mode != daemonctl.TransportHTTP || strings.TrimSpace(tr.URL) == "" {
		return daemonctl.Transport{}, "", errors.New(
			"insight commands require a running daemon; start one or pass --server",
		)
	}
	return tr, cfg.AuthToken, nil
}

func doInsightRequest(
	ctx context.Context,
	tr daemonctl.Transport,
	token, method, path string,
	query url.Values,
	body io.Reader,
) (*http.Response, error) {
	baseURL := strings.TrimSuffix(tr.URL, "/")
	if baseURL == "" {
		return nil, errors.New("insight server URL is empty")
	}
	baseURL = insightRequestBaseURL(baseURL)
	endpoint := baseURL + path
	if len(query) > 0 {
		endpoint += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "text/event-stream")
		if origin := daemonctl.DaemonOriginURL(tr.URL); origin != "" {
			req.Header.Set("Origin", origin)
		}
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	httpClient := &http.Client{
		Timeout:       0,
		CheckRedirect: apiclient.SameOriginCheckRedirect(baseURL),
	}
	client, err := requestsign.ClientFromEnvironment(baseURL, httpClient)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	apiclient.ObserveArchiveFreshness(ctx, resp)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		responseBody, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		err := errors.New(vectors.DaemonErrorMessage(resp.StatusCode, responseBody))
		if resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusUnprocessableEntity {
			err = cli.ValidationError(err, "")
		}
		return nil, &insightHTTPError{status: resp.StatusCode, err: err}
	}
	return resp, nil
}

func insightRequestBaseURL(raw string) string {
	raw = strings.TrimSpace(raw)
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return strings.TrimSuffix(raw, "/")
	}
	parsed.Path = strings.TrimRight(parsed.Path, "/")
	parsed.RawPath = ""
	parsed.RawQuery = ""
	parsed.ForceQuery = false
	parsed.Fragment = ""
	return strings.TrimSuffix(parsed.String(), "/")
}

func postInsightGenerate(
	ctx context.Context,
	tr daemonctl.Transport,
	token string,
	req insightGenerateRequest,
	progress io.Writer,
) (*annotationdb.Insight, error) {
	data, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("encoding insight request: %w", err)
	}
	resp, err := doInsightRequest(
		ctx, tr, token, http.MethodPost,
		"/api/v1/insights/generate", nil, bytes.NewReader(data),
	)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	return consumeInsightGenerateSSE(resp.Body, progress)
}

func consumeInsightGenerateSSE(
	r io.Reader, progress io.Writer,
) (*annotationdb.Insight, error) {
	reader := bufio.NewReaderSize(r, 64*1024)
	var event string
	var data strings.Builder
	var result *annotationdb.Insight

	dispatch := func() error {
		if data.Len() == 0 {
			switch event {
			case "status", "log", "error", "done":
				return fmt.Errorf("insight %s event has no data", event)
			}
			return nil
		}
		raw := []byte(data.String())
		switch event {
		case "status":
			var status struct {
				Phase string `json:"phase"`
			}
			if err := json.Unmarshal(raw, &status); err != nil {
				return fmt.Errorf("decoding insight status event: %w", err)
			}
			if strings.TrimSpace(status.Phase) == "" {
				return errors.New("insight status event missing phase")
			}
			if progress != nil {
				_, _ = fmt.Fprintln(progress, cli.SanitizeTerminal(status.Phase))
			}
		case "log":
			var logEvent struct {
				Stream string `json:"stream"`
				Line   string `json:"line"`
			}
			if err := json.Unmarshal(raw, &logEvent); err != nil {
				return fmt.Errorf("decoding insight log event: %w", err)
			}
			if progress != nil && logEvent.Line != "" {
				_, _ = fmt.Fprintln(progress, cli.SanitizeTerminal(logEvent.Line))
			}
		case "error":
			var errorEvent struct {
				Message string `json:"message"`
				Error   string `json:"error"`
			}
			if err := json.Unmarshal(raw, &errorEvent); err != nil {
				return fmt.Errorf("decoding insight error event: %w", err)
			}
			message := strings.TrimSpace(errorEvent.Message)
			if message == "" {
				message = strings.TrimSpace(errorEvent.Error)
			}
			if message == "" {
				message = strings.TrimSpace(data.String())
			}
			if message == "" {
				message = "insight generation failed"
			}
			return errors.New(message)
		case "done":
			var saved annotationdb.Insight
			if err := json.Unmarshal(raw, &saved); err != nil {
				return fmt.Errorf("decoding insight done event: %w", err)
			}
			if saved.ID <= 0 {
				return errors.New("insight done event missing saved insight")
			}
			result = &saved
		}
		return nil
	}

	resetFrame := func() {
		event = ""
		data.Reset()
	}
	for {
		line, readErr := reader.ReadString('\n')
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return nil, fmt.Errorf(
				"reading insight generation stream: %w", readErr,
			)
		}
		line = strings.TrimSuffix(line, "\n")
		line = strings.TrimSuffix(line, "\r")
		switch {
		case line == "":
			if err := dispatch(); err != nil {
				return nil, err
			}
			resetFrame()
		case strings.HasPrefix(line, ":"):
			// SSE comments carry no event data.
		case strings.HasPrefix(line, "event:"):
			event = strings.TrimPrefix(line, "event:")
			event = strings.TrimPrefix(event, " ")
		case strings.HasPrefix(line, "data:"):
			value := strings.TrimPrefix(line, "data:")
			value = strings.TrimPrefix(value, " ")
			if data.Len() > 0 {
				data.WriteByte('\n')
			}
			data.WriteString(value)
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
	}
	if err := dispatch(); err != nil {
		return nil, err
	}
	if result == nil {
		return nil, errors.New("insight generation stream missing done event")
	}
	return result, nil
}

func printInsightList(w io.Writer, insights []annotationdb.Insight) error {
	if len(insights) == 0 {
		_, err := fmt.Fprintln(w, "(no insights)")
		return err
	}
	rows := [][]string{{"ID", "TYPE", "RANGE", "PROJECT", "AGENT", "CREATED"}}
	for _, insight := range insights {
		project := "-"
		if insight.Project != nil && *insight.Project != "" {
			project = *insight.Project
		}
		rangeText := insight.DateFrom + ".." + insight.DateTo
		rows = append(rows, []string{
			strconv.FormatInt(insight.ID, 10),
			insight.Type,
			rangeText,
			project,
			insight.Agent,
			insight.CreatedAt,
		})
	}
	return termtext.WriteTable(w, rows)
}

func printInsight(cmd *cobra.Command, insight *annotationdb.Insight) error {
	if cli.OutputFormat(cmd) == "json" {
		return json.MarshalEncode(
			jsontext.NewEncoder(cmd.OutOrStdout()), insight,
		)
	}
	return printInsightHuman(cmd.OutOrStdout(), insight)
}

func printInsightHuman(w io.Writer, insight *annotationdb.Insight) error {
	project := "-"
	if insight.Project != nil && *insight.Project != "" {
		project = *insight.Project
	}
	fmt.Fprintf(w, "ID:       %d\n", insight.ID)
	fmt.Fprintf(w, "Type:     %s\n", cli.SanitizeTerminal(insight.Type))
	fmt.Fprintf(w, "Range:    %s..%s\n",
		cli.SanitizeTerminal(insight.DateFrom), cli.SanitizeTerminal(insight.DateTo))
	fmt.Fprintf(w, "Project:  %s\n", cli.SanitizeTerminal(project))
	fmt.Fprintf(w, "Agent:    %s\n", cli.SanitizeTerminal(insight.Agent))
	if insight.Model != nil && *insight.Model != "" {
		fmt.Fprintf(w, "Model:    %s\n", cli.SanitizeTerminal(*insight.Model))
	}
	if insight.Prompt != nil && *insight.Prompt != "" {
		fmt.Fprintf(w, "Prompt:   %s\n", cli.SanitizeTerminal(*insight.Prompt))
	}
	fmt.Fprintf(w, "Created:  %s\n", cli.SanitizeTerminal(insight.CreatedAt))
	fmt.Fprintln(w)
	_, err := io.WriteString(w, cli.SanitizeTerminal(insight.Content))
	if err != nil {
		return err
	}
	_, err = io.WriteString(w, "\n")
	return err
}
