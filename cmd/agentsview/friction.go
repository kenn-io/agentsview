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
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/kit/tui/termtext"
	"golang.org/x/term"

	"go.kenn.io/agentsview/internal/apiclient"
	"go.kenn.io/agentsview/internal/cli"
	"go.kenn.io/agentsview/internal/cli/daemonctl"
	"go.kenn.io/agentsview/internal/cli/query"
	"go.kenn.io/agentsview/internal/cli/syncutil"
	"go.kenn.io/agentsview/internal/cli/vectors"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db/frictiondb"
	"go.kenn.io/agentsview/internal/friction"
	"go.kenn.io/agentsview/internal/friction/review"
	"go.kenn.io/agentsview/internal/server"
	"go.kenn.io/agentsview/internal/service"
	"go.kenn.io/agentsview/internal/sync"
)

func newFrictionCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "friction",
		Short: "Build and read the Friction Log (heuristic session review)",
		Long: "Build and read the Friction Log, which spots possible recurring problems in agent sessions. " +
			"These summaries suggest patterns; open linked sessions to check what happened.",
		Example: "  agentsview friction findings --json\n" +
			"  agentsview friction patterns --json",
		GroupID:      cli.GroupData,
		SilenceUsage: true,
		Args:         cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return cmd.Help()
		},
	}
	cmd.PersistentFlags().String("server", "", "Remote daemon URL for friction API requests")
	cmd.PersistentFlags().String("server-token-file", "",
		"File containing bearer token for explicit --server requests")
	cmd.PersistentFlags().Bool("pg", false, "Read friction data from configured PostgreSQL")
	cmd.AddCommand(newFrictionRunCommand())
	cmd.AddCommand(newFrictionDigestCommand())
	cmd.AddCommand(newFrictionFindingsCommand())
	cmd.AddCommand(newFrictionGroupsCommand())
	cmd.AddCommand(newFrictionPatternsCommand())
	cmd.AddCommand(newFrictionFileCommand())
	cmd.AddCommand(newFrictionLinkCommand())
	cmd.AddCommand(newFrictionUnlinkCommand())
	return cmd
}

// resolveFrictionService returns a service that can read the Friction Log.
func resolveFrictionService(cmd *cobra.Command) (service.FrictionService, func(), error) {
	svc, cleanup, err := query.ResolveService(cmd)
	if err != nil {
		return nil, nil, err
	}
	fs, ok := svc.(service.FrictionService)
	if !ok || !service.SupportsFriction(svc) {
		cleanup()
		return nil, nil, errors.New("this backend does not serve the Friction Log")
	}
	return fs, cleanup, nil
}

func newFrictionRunCommand() *cobra.Command {
	var req review.RunRequest
	var asJSON bool
	var format string
	cmd := &cobra.Command{
		Use:   "run",
		Short: "Build missing digests, or one date with --date",
		Long: "Without flags, builds every complete local date that has no digest yet\n" +
			"(within [friction] backfill_days). --date builds one date; --rebuild\n" +
			"re-renders an existing one; --dry-run computes without writing.\n" +
			"Sessions not yet reviewed are reviewed before their day is built.\n" +
			"In a terminal, offers to turn on Friction Log when it is off, unless\n" +
			"--dry-run or JSON output is requested.",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := cli.RejectBlankFilters(cmd, "date"); err != nil {
				return err
			}
			if format != "human" && format != "json" {
				return cli.ValidationError(errors.New("--format must be human or json"), "")
			}
			if query.PgReadRequested(cmd) {
				return errors.New("friction run builds digests in the local archive or daemon; --pg is read-only")
			}
			// Reject a malformed date before asking or saving anything.
			if req.Date != "" {
				if err := review.CheckDateFormat(req.Date); err != nil {
					return cli.ValidationError(err, "")
				}
			}
			// A dry run writes nothing and JSON output is for scripts.
			ask := !req.DryRun && !asJSON && format != "json" && frictionAtTerminal(cmd)
			// A run that fails partway still saved the days it built, so
			// print those before the error.
			reports, runErr := runFrictionReview(cmd, req, ask)
			w := cmd.OutOrStdout()
			if asJSON || format == "json" {
				for _, r := range reports {
					if _, err := w.Write(r.Summary); err != nil {
						return err
					}
					if r.Pending > 0 {
						if _, err := fmt.Fprintf(cmd.ErrOrStderr(), "%s: %s\n", r.Date, frictionPendingNote(r.Pending)); err != nil {
							return err
						}
					}
				}
				return runErr
			}
			if len(reports) == 0 && runErr == nil {
				_, err := fmt.Fprintln(w, "No complete dates need a digest.")
				return err
			}
			for _, r := range reports {
				line, err := frictionRunLine(r)
				if err != nil {
					return err
				}
				if _, err := fmt.Fprintln(w, line); err != nil {
					return err
				}
			}
			return runErr
		},
	}
	cmd.Flags().StringVar(&req.Date, "date", "", "Digest date (YYYY-MM-DD)")
	cmd.Flags().BoolVar(&req.Rebuild, "rebuild", false, "Rebuild an existing digest, keeping its membership")
	cmd.Flags().BoolVar(&req.DryRun, "dry-run", false, "Compute and render without writing")
	cmd.Flags().StringVar(&format, "format", "human", "Output format: human or json")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Print the summary JSON object instead of the human summary")
	return cmd
}

// frictionRunReport is one built (or dry-run) date. Summary holds the
// summary JSON in friction.RenderSummaryJSON form.
type frictionRunReport struct {
	Date    string
	Written bool
	Summary []byte
	Pending int
}

// runFrictionReview runs on --server, else a running (or auto-started)
// daemon, else the local archive directly (AGENTSVIEW_NO_DAEMON=1). With
// ask, it first offers to turn on Friction Log where it is off.
func runFrictionReview(cmd *cobra.Command, req review.RunRequest, ask bool) ([]frictionRunReport, error) {
	if remote, _ := cmd.Flags().GetString("server"); strings.TrimSpace(remote) != "" {
		token, err := query.ExplicitServerToken(cmd)
		if err != nil {
			return nil, err
		}
		remote = strings.TrimSpace(remote)
		if ask {
			if err := offerFrictionOnDaemon(cmd, remote, token, req.Date); err != nil {
				return nil, err
			}
		}
		return runFrictionReviewHTTP(cmd.Context(), remote, token, req)
	}
	// Like other archive commands, load only local settings so an unrelated
	// section cannot block a run; [friction] is checked before running here.
	cfg, err := config.LoadPFlagsFor(cmd.Flags(), config.ScopeLocal)
	if err != nil {
		return nil, fmt.Errorf("loading config: %w", err)
	}
	tr, err := daemonctl.EnsureTransport(cmd.Context(), &cfg, daemonctl.IntentArchiveWrite, 0)
	if err != nil {
		return nil, err
	}
	if tr.Mode == daemonctl.TransportHTTP {
		if ask {
			if err := offerFrictionOnDaemon(cmd, tr.URL, cfg.AuthToken, req.Date); err != nil {
				return nil, err
			}
		}
		return runFrictionReviewHTTP(cmd.Context(), tr.URL, cfg.AuthToken, req)
	}
	if err := cfg.Friction.Validate(); err != nil {
		return nil, err
	}
	database, lock, err := daemonctl.OpenWriteDB(cmd.Context(), cfg)
	if err != nil {
		return nil, fmt.Errorf("opening database: %w", err)
	}
	defer daemonctl.CloseWriteDB(database, lock)
	supported := review.Supported(database, database.ReadOnly())
	if ask && supported && !cfg.Friction.Enabled && req.Date != "" {
		// Refuse a date that is not complete yet before changing any setting.
		loc, err := review.ResolveLocation(cfg.Friction.Timezone, database.ReadOnly())
		if err != nil {
			return nil, err
		}
		if err := review.CheckRunDate(req.Date, time.Now(), loc); err != nil {
			return nil, err
		}
	}
	if ask && supported && !cfg.Friction.Enabled && confirmFrictionEnable(cmd) {
		if err := cfg.SaveSettings(map[string]any{"friction_enabled": true}); err != nil {
			return nil, fmt.Errorf("turning on Friction Log: %w", err)
		}
		printFrictionOn(cmd)
	}
	runner, err := newFrictionRunner(cfg, database, time.Now)
	if err != nil {
		return nil, err
	}
	if runner == nil {
		if !supported {
			return nil, errors.New("Friction Log is off; this archive doesn't support it") //nolint:staticcheck // ST1005: Friction Log is the feature's name.
		}
		return nil, errors.New("Friction Log is off; set [friction] enabled = true in config.toml") //nolint:staticcheck // ST1005: Friction Log is the feature's name.
	}
	if !req.DryRun {
		engine := sync.NewEngine(cmd.Context(), database, syncutil.EngineConfig(cfg))
		defer engine.Close()
		req.ReviewSession = engine.ReviewFrictionSession
	}
	var out []frictionRunReport
	err = runner.Run(cmd.Context(), req, nil, func(r review.Report) {
		out = append(out, frictionRunReport{
			Date: r.Date, Written: r.Written, Pending: r.Pending,
			Summary: friction.RenderSummaryJSON(r.Snapshot.DigestSnapshot),
		})
	})
	return out, err
}

// frictionAtTerminal reports whether a person can answer a prompt.
var frictionAtTerminal = func(cmd *cobra.Command) bool {
	in, ok := cmd.InOrStdin().(*os.File)
	return ok && term.IsTerminal(int(in.Fd())) && cli.IsTerminalWriter(cmd.OutOrStdout())
}

func confirmFrictionEnable(cmd *cobra.Command) bool {
	return cli.Confirm(cmd.InOrStdin(), cmd.OutOrStdout(), "Turn on Friction Log?")
}

func printFrictionOn(cmd *cobra.Command) {
	fmt.Fprintln(cmd.OutOrStdout(), "Friction Log is on. Reviewing existing sessions...")
}

const frictionRestartPoll = 250 * time.Millisecond

// offerFrictionOnDaemon does what the Friction Log page's Turn on button does:
// save the setting, restart the daemon, and wait for its replacement. It does
// nothing when the daemon cannot turn Friction Log on or the answer is no.
func offerFrictionOnDaemon(cmd *cobra.Command, baseURL, token, runDate string) error {
	ctx := cmd.Context()
	api, err := apiclient.NewHTTPClient(baseURL, token, &http.Client{})
	if err != nil {
		return err
	}
	ver, err := api.GetAPIV1VersionWithResponse(ctx)
	if ver == nil {
		return fmt.Errorf("checking Friction Log: %w", err)
	}
	if ver.JSON200 == nil || ver.JSON200.FrictionCanEnable == nil || !*ver.JSON200.FrictionCanEnable {
		return nil
	}
	if ver.JSON200.APIVersion > server.APIVersion {
		return fmt.Errorf("server API version %d is newer than this client supports; upgrade the client", ver.JSON200.APIVersion)
	}
	if runDate != "" && ver.JSON200.APIVersion < server.FrictionRunDateAPIVersion {
		return cli.WithHint(errors.New("this server is too old to turn on Friction Log for a single date"), "upgrade AgentsView on the server, then try again")
	}
	if !confirmFrictionEnable(cmd) {
		return nil
	}
	before, err := api.GetAPIPingWithResponse(ctx)
	if before == nil {
		return fmt.Errorf("identifying the running server: %w", err)
	}
	if before.JSON200 == nil {
		return fmt.Errorf("identifying the running server: %s",
			vectors.DaemonErrorMessage(before.StatusCode, before.Body))
	}
	enabled := apiclient.SettingsUpdateRequestFrictionEnabled(true)
	body := &apiclient.PutAPIV1SettingsBody{FrictionEnabled: &enabled}
	if runDate != "" {
		// The server checks the date in its own time zone before saving.
		body.FrictionRunDate = &runDate
	}
	saved, err := api.PutAPIV1SettingsWithResponse(ctx, &apiclient.PutAPIV1SettingsRequestOptions{Body: body})
	if saved != nil && saved.StatusCode == http.StatusBadRequest {
		// The server refused the run date, so nothing was turned on.
		return errors.New(vectors.DaemonErrorMessage(saved.StatusCode, saved.Body))
	}
	if saved != nil && saved.StatusCode != http.StatusOK {
		return fmt.Errorf("turning on Friction Log: %s",
			vectors.DaemonErrorMessage(saved.StatusCode, saved.Body))
	}
	if err != nil {
		return fmt.Errorf("turning on Friction Log: %w; Friction Log may be on but not running yet, so run this command again to finish", err)
	}
	// A restart that drops its response may still have happened, so only an
	// error status from the server ends the command here.
	restarted, _ := api.PostAPIV1DaemonRestartWithResponse(ctx)
	if restarted != nil && restarted.StatusCode >= http.StatusBadRequest {
		return frictionNotRestarted(vectors.DaemonErrorMessage(restarted.StatusCode, restarted.Body))
	}
	printFrictionOn(cmd)
	progressTicker := time.NewTicker(5 * time.Second)
	defer progressTicker.Stop()
	return waitForFrictionRestart(ctx, api, before.JSON200.InstanceID.String(), daemonctl.BackgroundAutoStartReadyTimeout, progressTicker.C, cmd.ErrOrStderr())
}

func waitForFrictionRestart(ctx context.Context, api *apiclient.Client, beforeID string, timeout time.Duration, progressCh <-chan time.Time, out io.Writer) error {
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	ticker := time.NewTicker(frictionRestartPoll)
	defer ticker.Stop()
	for {
		select {
		case <-waitCtx.Done():
			if err := ctx.Err(); err != nil {
				return err
			}
			return frictionNotRestarted(fmt.Sprintf("no new server answered within %s", timeout))
		case <-progressCh:
			fmt.Fprintln(out, "still waiting for AgentsView to restart…")
		case <-ticker.C:
		}
		// Pings fail while the old server hands over to its replacement.
		now, err := api.GetAPIPingWithResponse(waitCtx)
		if err == nil && now.JSON200 != nil && now.JSON200.InstanceID.String() != beforeID {
			return nil
		}
	}
}

func frictionNotRestarted(reason string) error {
	return fmt.Errorf(
		"turned on Friction Log, but AgentsView didn't restart (%s); "+
			"restart AgentsView to start reviewing", reason)
}

func runFrictionReviewHTTP(
	ctx context.Context, baseURL, token string, req review.RunRequest,
) ([]frictionRunReport, error) {
	api, err := apiclient.NewHTTPClient(baseURL, token, &http.Client{})
	if err != nil {
		return nil, err
	}
	resp, err := api.PostAPIV1FrictionRunWithResponse(ctx, &apiclient.PostAPIV1FrictionRunRequestOptions{
		Body: &apiclient.PostAPIV1FrictionRunBody{Date: new(req.Date), Rebuild: new(req.Rebuild), DryRun: new(req.DryRun)},
	})
	if resp == nil {
		return nil, fmt.Errorf("friction run: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		// A failed run still lists the days it saved before failing.
		out, _ := decodeFrictionRunReports(resp.Body, false)
		return out, frictionRunError(resp.StatusCode, resp.Body)
	}
	if err != nil {
		return nil, fmt.Errorf("friction run: %w", err)
	}
	return decodeFrictionRunReports(resp.Body, req.DryRun)
}

func decodeFrictionRunReports(raw []byte, dryRun bool) ([]frictionRunReport, error) {
	var body struct {
		Reports []struct {
			Date    string         `json:"date"`
			Written bool           `json:"written"`
			Summary jsontext.Value `json:"summary"`
			Pending *int           `json:"sessions_pending"`
		} `json:"reports"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return nil, fmt.Errorf("decoding friction run: %w", err)
	}
	out := make([]frictionRunReport, 0, len(body.Reports))
	for _, r := range body.Reports {
		summary, err := friction.CanonicalSummaryJSON(r.Summary)
		if err != nil {
			return nil, err
		}
		pending := 0
		if r.Pending != nil {
			pending = *r.Pending
		} else if dryRun {
			return nil, errors.New("friction run: the server is too old to report whether a dry run is complete; update agentsview on the server, then try again")
		}
		out = append(out, frictionRunReport{Date: r.Date, Written: r.Written, Summary: summary, Pending: pending})
	}
	return out, nil
}

// frictionPendingNote is the shared wording for a dry run that left sessions out.
func frictionPendingNote(pending int) string {
	return fmt.Sprintf("incomplete preview, leaves out %d session(s) waiting for review", pending)
}

func frictionRunError(status int, body []byte) error {
	err := fmt.Errorf("friction run: HTTP %d: %s", status, frictionRunErrorText(body))
	if status >= http.StatusInternalServerError {
		return cli.WithHint(err, "check the server's log on the host serving this archive")
	}
	return err
}

func frictionRunErrorText(body []byte) string {
	var apiErr struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(body, &apiErr) == nil && apiErr.Error != "" {
		return apiErr.Error
	}
	return strings.TrimSpace(string(body))
}

// frictionRunLine summarizes one report for a terminal.
func frictionRunLine(r frictionRunReport) (string, error) {
	var s struct {
		SessionsScanned int                 `json:"sessions_scanned"`
		SessionsSkipped int                 `json:"sessions_skipped"`
		Corrections     int                 `json:"corrections"`
		Errors          int                 `json:"errors"`
		Workarounds     int                 `json:"workarounds"`
		Deferrals       int                 `json:"deferrals"`
		Patterns        int                 `json:"patterns"`
		Frustrations    int                 `json:"frustrations"`
		Interruptions   int                 `json:"interruptions"`
		Diagnostics     int                 `json:"diagnostics"`
		P0Alerts        map[string][]string `json:"p0_alerts"`
	}
	if err := json.Unmarshal(r.Summary, &s); err != nil {
		return "", fmt.Errorf("decoding friction summary for %s: %w", r.Date, err)
	}
	state := "written"
	if !r.Written {
		state = "not written"
		if r.Pending > 0 {
			state = "not written; " + frictionPendingNote(r.Pending)
		}
	}
	skipped := ""
	if s.SessionsSkipped > 0 {
		skipped = fmt.Sprintf(", %d skipped (over review budget)", s.SessionsSkipped)
	}
	diagnosticCount := ""
	if s.Diagnostics > 0 {
		diagnosticCount = fmt.Sprintf(", %d diagnostic(s)", s.Diagnostics)
	}
	return fmt.Sprintf(
		"%s: %d session(s) scanned%s;\n  %d correction(s), %d error(s), %d workaround(s), "+
			"%d deferral(s), %d pattern(s), %d frustration(s), %d interruption(s)%s; %d P0 alert(s) (%s)",
		r.Date, s.SessionsScanned, skipped, s.Corrections, s.Errors, s.Workarounds,
		s.Deferrals, s.Patterns, s.Frustrations, s.Interruptions, diagnosticCount, len(s.P0Alerts), state,
	), nil
}

func newFrictionDigestCommand() *cobra.Command {
	var date, from, to, format string
	var asJSON bool
	cmd := &cobra.Command{
		Use:          "digest",
		Short:        "Print a stored digest (Markdown or summary JSON)",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if format != "md" && format != "json" {
				return cli.ValidationError(errors.New("--format must be md or json"), "")
			}
			if date != "" && (from != "" || to != "") {
				return errors.New("--date cannot be combined with --from/--to")
			}
			fs, cleanup, err := resolveFrictionService(cmd)
			if err != nil {
				return err
			}
			defer cleanup()
			w := cmd.OutOrStdout()
			write := func(d *service.FrictionDigestView) error {
				payload := []byte(d.Markdown)
				if asJSON || format == "json" {
					payload = d.Summary
				}
				_, err := w.Write(payload)
				return err
			}
			if from != "" || to != "" {
				items, err := fs.FrictionDigests(cmd.Context(), from, to)
				if err != nil {
					return err
				}
				for _, item := range slices.Backward(items) { // oldest first
					d, err := fs.FrictionDigest(cmd.Context(), item.Date)
					if err != nil {
						return err
					}
					if err := write(d); err != nil {
						return err
					}
				}
				return nil
			}
			d, err := fs.FrictionDigest(cmd.Context(), date)
			if errors.Is(err, service.ErrFrictionDigestNotFound) {
				if date == "" {
					return errors.New("no friction digests have been built yet; run `agentsview friction run`")
				}
				return fmt.Errorf("no friction digest for %s", date)
			}
			if err != nil {
				return err
			}
			return write(d)
		},
	}
	cmd.Flags().StringVar(&date, "date", "", "Digest date (YYYY-MM-DD); default is the latest digest")
	cmd.Flags().StringVar(&from, "from", "", "First date of a range (YYYY-MM-DD)")
	cmd.Flags().StringVar(&to, "to", "", "Last date of a range (YYYY-MM-DD)")
	cmd.Flags().StringVar(&format, "format", "md", "Output format: md or json")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Print summary JSON (alias for --format json)")
	return cmd
}

func newFrictionFindingsCommand() *cobra.Command {
	var f service.FrictionFindingFilter
	var format string
	var asJSON bool
	cmd := &cobra.Command{
		Use:          "findings",
		Short:        "List stored friction findings",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if format != "table" && format != "json" {
				return cli.ValidationError(errors.New("--format must be table or json"), "")
			}
			fs, cleanup, err := resolveFrictionService(cmd)
			if err != nil {
				return err
			}
			defer cleanup()
			page, err := fs.FrictionFindings(cmd.Context(), f)
			if err != nil {
				return err
			}
			if asJSON || format == "json" {
				return json.MarshalEncode(jsontext.NewEncoder(cmd.OutOrStdout()), page)
			}
			return printFrictionFindings(cmd.OutOrStdout(), page)
		},
	}
	cmd.Flags().StringVar(&f.Date, "date", "", "Only sessions in this digest date (YYYY-MM-DD)")
	cmd.Flags().StringVar(&f.Kind, "kind", "", "correction, error, workaround, deferral, pattern, frustration or interruption")
	cmd.Flags().StringVar(&f.SessionID, "session", "", "Session ID")
	cmd.Flags().IntVar(&f.Limit, "limit", 0, "Page size (default 100, max 1000)")
	cmd.Flags().StringVar(&f.Cursor, "cursor", "", "Cursor from a previous page")
	cmd.Flags().StringVar(&format, "format", "table", "Output format: table or json")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Print JSON (alias for --format json)")
	return cmd
}

func newFrictionPatternsCommand() *cobra.Command {
	var f service.FrictionPatternFilter
	var format string
	var asJSON bool
	cmd := &cobra.Command{
		Use:          "patterns",
		Short:        "List recurring friction patterns",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if format != "table" && format != "json" {
				return cli.ValidationError(errors.New("--format must be table or json"), "")
			}
			fs, cleanup, err := resolveFrictionService(cmd)
			if err != nil {
				return err
			}
			defer cleanup()
			page, err := fs.FrictionPatterns(cmd.Context(), f)
			if err != nil {
				return err
			}
			if asJSON || format == "json" {
				return json.MarshalEncode(jsontext.NewEncoder(cmd.OutOrStdout()), page)
			}
			return printFrictionPatterns(cmd.OutOrStdout(), page)
		},
	}
	cmd.Flags().StringVar(&f.Kind, "kind", "", "correction, error, workaround, deferral, pattern, frustration or interruption")
	cmd.Flags().StringVar(&f.Since, "since", "", "Only patterns last seen on or after this date (YYYY-MM-DD)")
	cmd.Flags().IntVar(&f.Limit, "limit", 0, "Page size (default 100, max 1000)")
	cmd.Flags().StringVar(&f.Cursor, "cursor", "", "Cursor from a previous page")
	cmd.Flags().StringVar(&format, "format", "table", "Output format: table or json")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Print JSON (alias for --format json)")
	return cmd
}

func printFrictionFindings(w io.Writer, page *service.FrictionFindingPage) error {
	if len(page.Findings) == 0 {
		_, err := fmt.Fprintln(w, "(no friction findings)")
		return err
	}
	rows := [][]string{{"SESSION", "MSG", "RETRY", "KIND", "DETECTOR", "TITLE"}}
	for _, f := range page.Findings {
		msg, retry := "-", "-"
		if f.MessageOrdinal != nil {
			msg = strconv.Itoa(*f.MessageOrdinal)
		}
		if f.Retry != nil {
			retry = fmt.Sprintf("%d:%d", f.Retry.MessageOrdinal, f.Retry.CallIndex)
		}
		rows = append(rows, []string{
			cli.SanitizeTerminal(f.SessionID), msg, retry,
			cli.SanitizeTerminal(f.Kind), cli.SanitizeTerminal(f.Detector), cli.SanitizeTerminal(f.Title),
		})
	}
	if err := termtext.WriteTable(w, rows); err != nil {
		return err
	}
	if page.NextCursor != "" {
		_, err := fmt.Fprintf(w, "next page: --cursor %s\n", page.NextCursor)
		return err
	}
	return nil
}

// frictionFilingLabel says why automatic filing has not linked a pattern.
// A pause only records that a person unlinked the pattern, which matters
// only where automatic filing runs, so the table leaves it out; --json
// keeps it.
func frictionFilingLabel(state string) string {
	switch state {
	case frictiondb.FrictionFilingNeedsPerson:
		return "(file or link)"
	case frictiondb.FrictionFilingPaused:
		return "-"
	default:
		return "(" + state + ")"
	}
}

func printFrictionPatterns(w io.Writer, page *service.FrictionPatternPage) error {
	if len(page.Patterns) == 0 {
		_, err := fmt.Fprintln(w, "(no friction patterns)")
		return err
	}
	rows := [][]string{{"COUNT", "SESSIONS", "LAST SEEN", "KIND", "FINGERPRINT", "ISSUE", "TITLE"}}
	for _, p := range page.Patterns {
		issue := "-"
		switch {
		case p.Issue != nil:
			issue = p.Issue.QualifiedID
		case p.Filing != nil:
			issue = frictionFilingLabel(p.Filing.State)
		}
		rows = append(rows, []string{
			strconv.Itoa(p.OccurrenceCount), strconv.Itoa(p.SessionCount),
			p.LastSeenDate, p.Kind,
			p.Fingerprint, issue, p.Title,
		})
	}
	if err := termtext.WriteTable(w, rows); err != nil {
		return err
	}
	if page.NextCursor != "" {
		_, err := fmt.Fprintf(w, "next page: --cursor %s\n", page.NextCursor)
		return err
	}
	return nil
}
