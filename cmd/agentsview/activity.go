package main

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/doordash-oss/oapi-codegen-dd/v3/pkg/runtime"
	"github.com/spf13/cobra"
	"go.kenn.io/agentsview/internal/activity"
	"go.kenn.io/agentsview/internal/apiclient"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/servicehttp"
)

// ActivityReportConfig holds the flags for `agentsview activity report`.
type ActivityReportConfig struct {
	cmd                 *cobra.Command
	Preset              string
	Date                string
	From                string
	To                  string
	Timezone            string
	Bucket              string
	Project             string
	Agent               string
	Machine             string
	JSON                bool
	NoSync              bool
	Offline             bool
	ProgressWriter      io.Writer
	OutputWriter        io.Writer
	ErrorWriter         io.Writer
	SessionsLimit       int
	SessionsReportID    string
	SessionsCursor      string
	SessionsSort        string
	SessionsDirection   string
	SessionsBucketStart string
	SessionsBucketEnd   string
}

var activityReportNow = time.Now

// runActivityReport syncs, resolves the range, runs the report, and prints it.
func runActivityReport(ctx context.Context, cfg ActivityReportConfig) error {
	if cfg.ProgressWriter == nil {
		cfg.ProgressWriter = cfg.ErrorWriter
		if cfg.ProgressWriter == nil {
			cfg.ProgressWriter = os.Stderr
		}
	}
	if _, err := activitySessionPageOptions(cfg, nil); err != nil {
		return cliValidationError(err,
			"Set --sessions-bucket-start and --sessions-bucket-end together; check --sessions-limit, --sessions-sort, and --sessions-direction with `agentsview activity report --help`.")
	}
	if cfg.SessionsCursor == "" && cfg.SessionsReportID == "" {
		if _, _, err := resolveCLIActivitySelection(cfg); err != nil {
			return cliValidationError(err,
				"Use --date YYYY-MM-DD, or --preset custom with --from/--to RFC3339; use an IANA --timezone and --bucket 5m, 15m, 1h, 1d, or 1w. Run `agentsview activity report --help` for details.")
		}
	}
	if cfg.SessionsReportID != "" && pgReadRequested(cfg.cmd) {
		return cliValidationError(
			errors.New("--sessions-report-id cannot be used with --pg"),
			"direct PostgreSQL reads resume a page from --sessions-cursor alone; omit --sessions-report-id")
	}
	backend, cleanup, err := resolveArchiveQueryBackend(ctx, archiveQueryPolicy{
		Command:              cfg.cmd,
		Offline:              cfg.Offline,
		NoSync:               cfg.NoSync,
		ReadOnlyDaemon:       archiveQueryUseReadOnlyDaemon,
		DirectReadOnlyAction: "query activity directly",
	})
	if err != nil {
		return err
	}
	r, err := backend.ActivityReport(ctx, cfg)
	closeArchiveQueryBackend(cleanup)
	if err != nil {
		return err
	}

	output := cfg.OutputWriter
	if output == nil {
		output = os.Stdout
	}
	return writeActivityReport(output, r, cfg.JSON)
}

func writeActivityReport(w io.Writer, r activity.Report, jsonOutput bool) error {
	if jsonOutput {
		enc := jsontext.NewEncoder(w, jsontext.WithIndent("  "))
		return json.MarshalEncode(enc, r)
	}

	var report strings.Builder
	printActivityReportTo(&report, r)
	_, err := io.WriteString(w, report.String())
	return err
}

func fetchHTTPActivityReport(
	ctx context.Context, tr transport, authToken string, cfg ActivityReportConfig,
) (activity.Report, error) {
	if cfg.SessionsReportID != "" {
		return fetchHTTPActivitySessionPage(
			ctx, tr, authToken, cfg, activity.Report{},
		)
	}
	q := &apiclient.GetAPIV1ActivityReportQuery{}
	if cfg.Preset != "" {
		q.Preset = new(apiclient.GetAPIV1ActivityReportQueryPreset(cfg.Preset))
	}
	if cfg.Bucket != "" {
		q.Bucket = new(apiclient.GetAPIV1ActivityReportQueryBucket(cfg.Bucket))
	}
	if cfg.From != "" {
		q.From = new(cfg.From)
	}
	if cfg.To != "" {
		q.To = new(cfg.To)
	}
	if cfg.Timezone != "" {
		q.Timezone = new(cfg.Timezone)
	}
	if cfg.Project != "" {
		q.Project = new(cfg.Project)
	}
	if cfg.Agent != "" {
		q.Agent = new(cfg.Agent)
	}
	if cfg.Machine != "" {
		q.Machine = new(cfg.Machine)
	}
	if cfg.Date != "" {
		date, err := time.Parse(time.DateOnly, cfg.Date)
		if err != nil {
			return activity.Report{}, err
		}
		q.Date = &runtime.Date{Time: date}
	}
	api, err := transportAPIClient(ctx, tr, authToken, &http.Client{Timeout: 0})
	if err != nil {
		return activity.Report{}, err
	}
	response, err := api.GetAPIV1ActivityReportStreamWithResponse(ctx, &apiclient.GetAPIV1ActivityReportRequestOptions{Query: q})
	if response == nil {
		return activity.Report{}, err
	}
	resp := response.HTTPResponse
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		if apiclient.SameOriginResponse(resp) {
			return activity.Report{}, servicehttp.ResponseError(resp, response.Body, err)
		}
		body := response.Body
		return activity.Report{}, fmt.Errorf(
			"activity report: HTTP %d: %s",
			resp.StatusCode, strings.TrimSpace(string(body)),
		)
	}
	var r activity.Report
	if strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream") {
		var onProgress func(activity.Progress)
		if cfg.ProgressWriter != nil {
			onProgress = newActivityProgressPrinter(cfg.ProgressWriter)
			if _, saved := savedRemoteFromContext(ctx); saved {
				onProgress = savedActivityProgress(onProgress)
			}
		}
		r, err = consumeDaemonPushEvents[activity.Report, activity.Progress](response.Stream200, onProgress)
		if err != nil {
			return activity.Report{}, savedReportError(ctx, err, savedReportStreamFailed)
		}
	} else if err := json.Unmarshal(response.Body, &r); err != nil {
		return activity.Report{}, savedReportError(ctx, err, savedReportUnreadable)
	}
	if err := rejectNewerSavedReport(ctx, r.SchemaVersion, export.ActivityReportSchemaVersion); err != nil {
		return activity.Report{}, err
	}
	if r.Projects == nil {
		r.Projects = map[string]export.ProjectMapEntry{}
	}
	if activitySessionPageCustomized(cfg) {
		r, err = fetchHTTPActivitySessionPage(ctx, tr, authToken, cfg, r)
		if err != nil {
			return activity.Report{}, err
		}
	}
	return r, nil
}

func activitySessionPageCustomized(cfg ActivityReportConfig) bool {
	return cfg.SessionsReportID != "" || cfg.SessionsCursor != "" ||
		cfg.SessionsBucketStart != "" || cfg.SessionsBucketEnd != "" ||
		cfg.SessionsLimit > 0 && cfg.SessionsLimit != activity.DefaultSessionPageLimit ||
		cfg.SessionsSort != "" && cfg.SessionsSort != string(activity.SessionSortAgentMinutes) ||
		cfg.SessionsDirection != "" && cfg.SessionsDirection != "desc"
}

func fetchHTTPActivitySessionPage(
	ctx context.Context,
	tr transport,
	authToken string,
	cfg ActivityReportConfig,
	report activity.Report,
) (activity.Report, error) {
	reportID := report.ReportID
	if cfg.SessionsReportID != "" {
		reportID = cfg.SessionsReportID
	}
	if reportID == "" {
		return activity.Report{}, errors.New("daemon does not support Activity session paging")
	}
	options, err := activitySessionPageOptions(cfg, nil)
	if err != nil {
		return activity.Report{}, err
	}
	query := &apiclient.GetAPIV1ActivityReportReportIDSessionsQuery{Limit: new(int64(options.Limit))}
	if cfg.SessionsCursor != "" {
		query.Cursor = new(cfg.SessionsCursor)
	}
	if cfg.SessionsCursor == "" || cfg.SessionsSort != "" {
		query.Sort = new(apiclient.GetAPIV1ActivityReportReportIDSessionsQuerySort(options.Sort))
	}
	if cfg.SessionsCursor == "" || cfg.SessionsDirection != "" {
		query.Direction = new(apiclient.GetAPIV1ActivityReportReportIDSessionsQueryDirection(options.Direction))
	}
	if options.BucketRange != nil {
		query.BucketStart = new(int64(options.BucketRange.Start))
		query.BucketEnd = new(int64(options.BucketRange.End))
	}
	if cfg.SessionsReportID != "" {
		query.IncludeReport = new(true)
	}
	api, err := transportAPIClient(ctx, tr, authToken, &http.Client{Timeout: 0})
	if err != nil {
		return activity.Report{}, err
	}
	result, err := api.GetAPIV1ActivityReportReportIDSessionsWithResponse(ctx, &apiclient.GetAPIV1ActivityReportReportIDSessionsRequestOptions{
		PathParams: &apiclient.GetAPIV1ActivityReportReportIDSessionsPath{ReportID: url.PathEscape(reportID)}, Query: query,
	})
	if result == nil {
		return activity.Report{}, err
	}
	response := result.HTTPResponse
	if response.StatusCode != http.StatusOK {
		if apiclient.SameOriginResponse(response) {
			return activity.Report{}, servicehttp.ResponseError(response, result.Body, err)
		}
		body := result.Body
		return activity.Report{}, fmt.Errorf(
			"activity sessions: HTTP %d: %s",
			response.StatusCode, strings.TrimSpace(string(body)),
		)
	}
	if err != nil {
		return activity.Report{}, savedReportError(ctx, err, savedReportUnreadable)
	}
	if len(result.Body) == 0 {
		return activity.Report{}, io.ErrUnexpectedEOF
	}
	page := result.JSON200
	if page.Report != nil {
		if err := rejectNewerSavedReport(ctx, page.Report.SchemaVersion, export.ActivityReportSchemaVersion); err != nil {
			return activity.Report{}, err
		}
		return *page.Report, nil
	}
	if cfg.SessionsReportID != "" {
		return activity.Report{}, errors.New("daemon did not return the requested Activity report generation")
	}
	report.BySession = page.Sessions
	report.SessionsNextCursor = ""
	if page.NextCursor != nil {
		report.SessionsNextCursor = *page.NextCursor
	}
	report.SessionsTotal = int(page.Total)
	return report, nil
}

func newActivityProgressPrinter(writer io.Writer) func(activity.Progress) {
	var lastPhase activity.ProgressPhase
	var lastRows int64
	return func(progress activity.Progress) {
		if progress.Phase == lastPhase && progress.RowsProcessed-lastRows < 10_000 {
			return
		}
		lastPhase, lastRows = progress.Phase, progress.RowsProcessed
		switch progress.Phase {
		case activity.ProgressScanningActivity:
			fmt.Fprintf(writer, "activity: scanning rows (%d processed)\n", progress.RowsProcessed)
		case activity.ProgressFinalizing, activity.ProgressDone:
			fmt.Fprintf(writer, "activity: %s (%d sessions)\n",
				strings.ReplaceAll(string(progress.Phase), "_", " "),
				progress.SessionsProcessed)
		default:
			fmt.Fprintf(writer, "activity: %s\n",
				strings.ReplaceAll(string(progress.Phase), "_", " "))
		}
	}
}

// savedActivityProgress prints a saved hub's progress with this client's phase
// labels. A phase the client does not know is the hub's own text, so it prints
// as a local label.
func savedActivityProgress(show func(activity.Progress)) func(activity.Progress) {
	return func(progress activity.Progress) {
		switch progress.Phase {
		case activity.ProgressLoadingSessions, activity.ProgressLoadingUsage,
			activity.ProgressScanningActivity, activity.ProgressFinalizing, activity.ProgressDone:
		default:
			progress.Phase = "working"
		}
		show(progress)
	}
}

type cliActivitySessionCursor struct {
	Version     int                     `json:"v"`
	Schema      int                     `json:"schema"`
	Digest      string                  `json:"digest"`
	Offset      int                     `json:"offset"`
	Sort        activity.SessionSort    `json:"sort"`
	Direction   string                  `json:"direction"`
	BucketRange *activity.BucketRange   `json:"bucket_range,omitempty"`
	Query       cliActivityCursorQuery  `json:"query"`
	Filter      cliActivityCursorFilter `json:"filter"`
}

type cliActivityCursorQuery struct {
	Timezone      string              `json:"timezone"`
	RangeStart    time.Time           `json:"range_start"`
	RangeEnd      time.Time           `json:"range_end"`
	EffectiveEnd  time.Time           `json:"effective_end"`
	Partial       bool                `json:"partial"`
	Bucket        activity.BucketSpec `json:"bucket"`
	GapCapSeconds float64             `json:"gap_cap_seconds"`
}

type cliActivityCursorFilter struct {
	Timezone         string `json:"timezone"`
	Project          string `json:"project,omitempty"`
	Agent            string `json:"agent,omitempty"`
	Machine          string `json:"machine,omitempty"`
	ExcludeOneShot   bool   `json:"exclude_one_shot"`
	ExcludeAutomated bool   `json:"exclude_automated"`
}

func activitySessionPageOptions(
	cfg ActivityReportConfig,
	cursor *cliActivitySessionCursor,
) (activity.SessionPageOptions, error) {
	options := activity.SessionPageOptions{
		Limit: cfg.SessionsLimit, Sort: activity.SessionSort(cfg.SessionsSort),
		Direction: cfg.SessionsDirection,
	}
	if (cfg.SessionsBucketStart == "") != (cfg.SessionsBucketEnd == "") {
		return activity.SessionPageOptions{}, errors.New("sessions bucket range requires both start and end")
	}
	if cfg.SessionsBucketStart != "" {
		start, startErr := strconv.Atoi(cfg.SessionsBucketStart)
		end, endErr := strconv.Atoi(cfg.SessionsBucketEnd)
		if startErr != nil || endErr != nil || start < 0 || end <= start {
			return activity.SessionPageOptions{}, fmt.Errorf(
				"invalid sessions bucket range %q..%q",
				cfg.SessionsBucketStart, cfg.SessionsBucketEnd,
			)
		}
		options.BucketRange = &activity.BucketRange{Start: start, End: end}
	}
	var continuation *activity.SessionPageOptions
	if cursor != nil {
		continuation = &activity.SessionPageOptions{
			Sort: cursor.Sort, Direction: cursor.Direction,
			BucketRange: cursor.BucketRange,
		}
	}
	resolved, err := activity.ResolveSessionPageOptions(
		options, continuation, activity.SessionPageOptionPresence{
			Sort: cfg.SessionsSort != "", Direction: cfg.SessionsDirection != "",
			BucketRange: cfg.SessionsBucketStart != "",
		},
	)
	if err != nil && cursor != nil {
		return activity.SessionPageOptions{}, errors.New("invalid sessions cursor")
	}
	return resolved, err
}

// resolveActivityReportPriced seeds fallback pricing so fresh-DB token usage is
// costed, then resolves the report. runActivityReport and the pricing test
// share this seam so the test exercises the same seeding the command performs.
func resolveActivityReportPriced(
	ctx context.Context, cfg ActivityReportConfig, database *db.DB,
	customPricing map[string]config.CustomModelRate,
) (activity.Report, error) {
	ensureUsagePricing(ctx, database, cfg.Offline, customPricing)
	return resolveActivityReport(ctx, cfg, database)
}

// resolveActivityReport defaults the timezone and date, resolves the range
// query, and runs the report against the database. It is the testable seam:
// all validation (timezone, bounds, bucket allow-list, range limits) happens
// inside activity.ResolveQuery before any database query.
type activityCLIStore interface {
	db.Store
	db.ActivityReportArtifactStore
	db.ActivityReportTokenStore
}

func resolveActivityReport(
	ctx context.Context, cfg ActivityReportConfig, database activityCLIStore,
) (activity.Report, error) {
	var q activity.Query
	var f db.AnalyticsFilter
	var cursor *cliActivitySessionCursor
	if cfg.SessionsCursor != "" {
		decoded, decodeErr := decodeCLIActivitySessionCursor(database, cfg.SessionsCursor)
		if decodeErr != nil {
			return activity.Report{}, decodeErr
		}
		cursor = &decoded
	}
	options, err := activitySessionPageOptions(cfg, cursor)
	if err != nil {
		return activity.Report{}, err
	}
	if cursor != nil {
		q, f, err = cursor.selection()
		if err != nil {
			return activity.Report{}, errors.New("invalid sessions cursor")
		}
		options.Offset = cursor.Offset
	} else {
		q, f, err = resolveCLIActivitySelection(cfg)
		if err != nil {
			return activity.Report{}, err
		}
		f.Machine, err = db.ResolveMachineFilter(ctx, database, f.Machine)
		if err != nil {
			return activity.Report{}, err
		}
	}

	var onProgress activity.ProgressFunc
	if cfg.ProgressWriter != nil {
		onProgress = newActivityProgressPrinter(cfg.ProgressWriter)
	}
	artifacts, err := database.BuildActivityReportArtifacts(
		ctx, f, q, onProgress,
	)
	if err != nil {
		return activity.Report{}, err
	}
	if options.BucketRange != nil &&
		options.BucketRange.End > artifacts.Report.BucketCount {
		if cursor != nil {
			return activity.Report{}, errors.New("invalid sessions cursor")
		}
		return activity.Report{}, errors.New("invalid activity report bucket")
	}
	digest, err := activity.ArtifactDigest(artifacts)
	if err != nil {
		return activity.Report{}, err
	}
	if cursor != nil && cursor.Digest != digest {
		return activity.Report{}, errors.New("invalid sessions cursor")
	}
	page, err := activity.PageSessions(artifacts.Sessions, artifacts.Membership, options)
	if err != nil {
		return activity.Report{}, err
	}
	report := artifacts.Report
	report.BySession = page.Sessions
	report.SessionsNextCursor = ""
	report.SessionsTotal = page.Total
	if page.HasNext {
		payload, marshalErr := json.Marshal(newCLIActivitySessionCursor(
			digest, page.Next, options, q, f,
		))
		if marshalErr != nil {
			return activity.Report{}, marshalErr
		}
		report.SessionsNextCursor, err = database.EncodeActivityReportToken(payload)
		if err != nil {
			return activity.Report{}, err
		}
	}
	return report, nil
}

func resolveCLIActivitySelection(
	cfg ActivityReportConfig,
) (activity.Query, db.AnalyticsFilter, error) {
	tz := cfg.Timezone
	if tz == "" {
		tz = localTimezone()
	}

	date := cfg.Date
	if cfg.Preset != "custom" && cfg.From == "" && date == "" {
		date = todayIn(tz)
	}

	input := activity.QueryInput{
		Preset:         cfg.Preset,
		Date:           date,
		From:           cfg.From,
		To:             cfg.To,
		Timezone:       tz,
		BucketOverride: cfg.Bucket,
	}
	q, err := activity.ResolveQuery(input, activityReportNow())
	if err != nil {
		return activity.Query{}, db.AnalyticsFilter{}, err
	}

	f := db.AnalyticsFilter{
		Timezone:         tz,
		Project:          cfg.Project,
		Agent:            cfg.Agent,
		Machine:          cfg.Machine,
		ExcludeOneShot:   false,
		ExcludeAutomated: false,
	}
	return q, f, nil
}

func decodeCLIActivitySessionCursor(
	database db.ActivityReportTokenStore,
	token string,
) (cliActivitySessionCursor, error) {
	payload, err := database.DecodeActivityReportToken(token)
	if err != nil {
		return cliActivitySessionCursor{}, fmt.Errorf("invalid sessions cursor: %w", err)
	}
	var cursor cliActivitySessionCursor
	if err := json.Unmarshal(payload, &cursor); err != nil ||
		cursor.Version != 3 || cursor.Schema != export.ActivityReportSchemaVersion ||
		cursor.Offset < 0 || cursor.Digest == "" {
		return cliActivitySessionCursor{}, errors.New("invalid sessions cursor")
	}
	return cursor, nil
}

func (cursor cliActivitySessionCursor) selection() (
	activity.Query, db.AnalyticsFilter, error,
) {
	loc, err := time.LoadLocation(cursor.Query.Timezone)
	if err != nil || cursor.Query.Timezone != cursor.Filter.Timezone {
		return activity.Query{}, db.AnalyticsFilter{}, errors.New("invalid timezone")
	}
	q := activity.Query{
		Timezone: cursor.Query.Timezone, Loc: loc,
		RangeStart: cursor.Query.RangeStart, RangeEnd: cursor.Query.RangeEnd,
		EffectiveEnd: cursor.Query.EffectiveEnd, Partial: cursor.Query.Partial,
		Bucket: cursor.Query.Bucket, GapCapSeconds: cursor.Query.GapCapSeconds,
	}
	if err := activity.ValidateResolvedQuery(q); err != nil {
		return activity.Query{}, db.AnalyticsFilter{}, err
	}
	f := db.AnalyticsFilter{
		Timezone: cursor.Filter.Timezone, Project: cursor.Filter.Project,
		Agent: cursor.Filter.Agent, Machine: cursor.Filter.Machine,
		ExcludeOneShot:   cursor.Filter.ExcludeOneShot,
		ExcludeAutomated: cursor.Filter.ExcludeAutomated,
	}
	return q, f, nil
}

func newCLIActivitySessionCursor(
	digest string,
	offset int,
	options activity.SessionPageOptions,
	q activity.Query,
	f db.AnalyticsFilter,
) cliActivitySessionCursor {
	return cliActivitySessionCursor{
		Version: 3, Schema: export.ActivityReportSchemaVersion,
		Digest: digest, Offset: offset, Sort: options.Sort,
		Direction: options.Direction, BucketRange: options.BucketRange,
		Query: cliActivityCursorQuery{
			Timezone: q.Timezone, RangeStart: q.RangeStart, RangeEnd: q.RangeEnd,
			EffectiveEnd: q.EffectiveEnd, Partial: q.Partial,
			Bucket: q.Bucket, GapCapSeconds: q.GapCapSeconds,
		},
		Filter: cliActivityCursorFilter{
			Timezone: f.Timezone, Project: f.Project, Agent: f.Agent,
			Machine: f.Machine, ExcludeOneShot: f.ExcludeOneShot,
			ExcludeAutomated: f.ExcludeAutomated,
		},
	}
}

// todayIn returns today's date as YYYY-MM-DD in the given IANA timezone,
// falling back to the local zone when tz is unknown.
func todayIn(tz string) string {
	loc, err := time.LoadLocation(tz)
	if err != nil {
		loc = time.Local //nolint:forbidigo // Format the CLI report date in the local zone when no valid zone is supplied.
	}
	return activityReportNow().In(loc).Format("2006-01-02")
}

// printActivityReport renders the human-readable report: a header, totals,
// peak concurrency, top breakdowns, and top sessions. It deliberately omits
// the dense per-bucket timeline, which only the --json output exposes.
func printActivityReport(r activity.Report) {
	printActivityReportTo(os.Stdout, r)
}

func printActivityReportTo(w io.Writer, r activity.Report) {
	loc, err := time.LoadLocation(r.Timezone)
	if err != nil {
		loc = time.UTC
	}
	fmt.Fprintf(w,
		"Activity %s to %s (%s, %s buckets)\n",
		fmtRangeBound(r.RangeStart, loc), fmtRangeBound(r.RangeEnd, loc),
		r.Timezone, r.BucketUnit,
	)
	if r.Partial {
		fmt.Fprintf(w, "Partial range, data as of %s\n", fmtInstant(r.AsOf, loc))
	}
	fmt.Fprintln(w)

	printActivityTotals(w, r.Totals)
	fmt.Fprintln(w)
	printActivityPeak(w, r.Peak, loc)
	fmt.Fprintln(w)
	printKeyMinutes(w, "By project", r.ByProject)
	printKeyMinutes(w, "By model", r.ByModel)
	printKeyMinutes(w, "By agent", r.ByAgent)
	printActivitySessions(w, r.BySession)
}

// printActivityTotals prints the totals block via a tabwriter.
func printActivityTotals(writer io.Writer, t activity.Totals) {
	w := tabwriter.NewWriter(writer, 0, 4, 2, ' ', 0)
	fmt.Fprintf(w, "Active minutes\t%.1f\n", t.ActiveMinutes)
	fmt.Fprintf(w, "Idle minutes\t%.1f\n", t.IdleMinutes)
	fmt.Fprintf(w, "Agent minutes\t%.1f\n", t.AgentMinutes)
	fmt.Fprintf(w, "Sessions\t%d (%d untimed)\n", t.Sessions, t.UntimedSessions)
	fmt.Fprintf(w, "Distinct projects\t%d\n", t.DistinctProjects)
	fmt.Fprintf(w, "Distinct models\t%d\n", t.DistinctModels)
	fmt.Fprintf(w, "Output tokens\t%d\n", t.OutputTokens)
	fmt.Fprintf(w, "Cost\t%s\n", fmtCost(t.Cost))
	w.Flush()
}

// printActivityPeak prints peak concurrency and when it occurred, in loc.
func printActivityPeak(w io.Writer, p activity.Peak, loc *time.Location) {
	fmt.Fprintf(w, "Peak concurrency: %d agents at %s\n",
		p.Agents, fmtInstant(p.At, loc))
}

// printKeyMinutes prints the top 5 rows of a key/agent-minutes breakdown.
func printKeyMinutes(writer io.Writer, label string, rows []activity.KeyMinutes) {
	fmt.Fprintf(writer, "%s (top 5):\n", label)
	if len(rows) == 0 {
		fmt.Fprintln(writer, "  (none)")
		fmt.Fprintln(writer)
		return
	}
	w := tabwriter.NewWriter(writer, 0, 4, 2, ' ', 0)
	for _, row := range topKeyMinutes(rows, 5) {
		fmt.Fprintf(w, "  %s\t%.1f min\n",
			sanitizeTerminal(row.Key), row.AgentMinutes)
	}
	w.Flush()
	fmt.Fprintln(writer)
}

// printActivitySessions prints the top 5 sessions by appearance order.
func printActivitySessions(writer io.Writer, rows []activity.SessionRow) {
	fmt.Fprintln(writer, "Top sessions (top 5):")
	if len(rows) == 0 {
		fmt.Fprintln(writer, "  (none)")
		return
	}
	w := tabwriter.NewWriter(writer, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "  TITLE\tPROJECT\tAGENT\tMINUTES\tCOST")
	limit := min(len(rows), 5)
	for _, s := range rows[:limit] {
		fmt.Fprintf(w, "  %s\t%s\t%s\t%s\t%s\n",
			sanitizeTerminal(s.Title), sanitizeTerminal(s.Project),
			sanitizeTerminal(s.Agent),
			fmtMinutes(s.AgentMinutes), fmtCost(s.Cost),
		)
	}
	w.Flush()
}

// topKeyMinutes returns the first n rows of rows (already sorted by the query).
func topKeyMinutes(rows []activity.KeyMinutes, n int) []activity.KeyMinutes {
	return rows[:min(len(rows), n)]
}

// fmtRangeBound renders an RFC3339 range bound in loc, dropping the time
// component when the local wall time is exactly midnight.
func fmtRangeBound(ts string, loc *time.Location) string {
	t, err := time.Parse(time.RFC3339, ts)
	if err != nil {
		return ts
	}
	t = t.In(loc)
	if t.Hour() == 0 && t.Minute() == 0 && t.Second() == 0 {
		return t.Format("2006-01-02")
	}
	return t.Format("2006-01-02 15:04")
}

// fmtMinutes renders an agent-minutes value, printing a dash for untimed
// sessions whose pointer is nil.
func fmtMinutes(m *float64) string {
	if m == nil {
		return "—"
	}
	return fmt.Sprintf("%.1f", *m)
}

// fmtInstant renders a nullable RFC3339 instant in loc as "YYYY-MM-DD HH:MM",
// printing a dash when nil.
func fmtInstant(ts *string, loc *time.Location) string {
	if ts == nil {
		return "—"
	}
	if t, err := time.Parse(time.RFC3339, *ts); err == nil {
		return t.In(loc).Format("2006-01-02 15:04")
	}
	return *ts
}
