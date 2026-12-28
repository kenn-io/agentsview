package exportcmd

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"runtime"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/cli"
	"go.kenn.io/agentsview/internal/cli/daemonctl"
	"go.kenn.io/agentsview/internal/cli/query"
	"go.kenn.io/agentsview/internal/cli/runtimestate"
	"go.kenn.io/agentsview/internal/cli/syncutil"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/exportdb"
	"go.kenn.io/agentsview/internal/db/listingdb"
	"go.kenn.io/agentsview/internal/db/projectdb"
	"go.kenn.io/agentsview/internal/db/rebuilddb"
	"go.kenn.io/agentsview/internal/export"
)

type exportSessionsFormat string

func (f *exportSessionsFormat) String() string { return string(*f) }

func (f *exportSessionsFormat) Set(v string) error {
	switch v {
	case "json", "ndjson":
		*f = exportSessionsFormat(v)
		return nil
	default:
		return errors.New("must be json or ndjson")
	}
}

func (*exportSessionsFormat) Type() string { return "json|ndjson" }

type ExportSessionsConfig struct {
	StartFolderFilter  []string
	Project            string
	ExcludeProject     string
	Machine            string
	GitBranch          string
	Agent              string
	Date               string
	DateFrom           string
	DateTo             string
	ActiveSince        string
	MinMessages        int
	MaxMessages        int
	MinUserMessages    int
	IncludeOneShot     bool
	IncludeAutomated   bool
	IncludeChildren    bool
	Outcome            string
	HealthGrade        string
	MinToolFailures    int
	HasSecret          bool
	Cursor             string
	SchemaVersion      int
	Limit              int
	Format             exportSessionsFormat
	JSON               bool
	All                bool
	StartFolders       bool
	Locality           bool
	Fields             string
	fieldList          []string
	Wait               bool
	MinToolFailuresSet bool
}

type exportSessionsOutput struct {
	SchemaVersion int                               `json:"schema_version"`
	ArchiveID     string                            `json:"archive_id"`
	DatabaseID    string                            `json:"database_id"`
	Cursor        exportSessionsOutputCursor        `json:"cursor"`
	Pricing       any                               `json:"pricing"`
	Projects      map[string]export.ProjectMapEntry `json:"projects"`
	Sessions      []exportdb.SessionSummaryRow      `json:"sessions"`
}

type exportSessionsMetaOutput struct {
	Type          string                            `json:"type"`
	SchemaVersion int                               `json:"schema_version"`
	ArchiveID     string                            `json:"archive_id"`
	DatabaseID    string                            `json:"database_id"`
	Cursor        exportSessionsOutputCursor        `json:"cursor"`
	Pricing       any                               `json:"pricing"`
	Projects      map[string]export.ProjectMapEntry `json:"projects"`
}

type exportSessionsOutputCursor struct {
	Next string `json:"next"`
}

type exportSessionsCursorResetError struct {
	Error      string `json:"error"`
	Message    string `json:"message"`
	DatabaseID string `json:"database_id"`
}

func NewExportCommand() *cobra.Command {
	return newExportCommandWithDeps(defaultExportReportingDeps())
}

func newExportCommandWithDeps(deps exportReportingDeps) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "export",
		Short: "Export local archive data",
		Long: "Export normalized reports from the local archive, distinct from session export's provider-specific source content. " +
			"Hourly exports use closed UTC hours. " +
			"Handle export reset and message revision errors before resuming.",
		Example: "  agentsview export sessions --help\n" +
			"  agentsview export conversations --help",
		GroupID:      cli.GroupData,
		SilenceUsage: true,
		Args:         cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return cmd.Help()
		},
	}
	cmd.PersistentPreRun = func(cmd *cobra.Command, _ []string) {
		if cmd.Name() != "export" {
			query.NoticeLocalArchive(cmd)
		}
	}
	cmd.AddCommand(newExportSessionsCommand())
	cmd.AddCommand(newExportConversationsCommand())
	cmd.AddCommand(newExportStatusCommand())
	cmd.AddCommand(newExportHourCommand(deps))
	cmd.AddCommand(newExportDayCommand(deps))
	cmd.AddCommand(newExportDigestCommand(deps))
	cmd.AddCommand(newExportRangeCommand(deps))
	return cmd
}

func newExportStatusCommand() *cobra.Command {
	return &cobra.Command{
		Use:          "status",
		Short:        "Show export project details progress",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			appCfg, err := config.LoadPFlagsFor(cmd.Flags(), config.ScopeLocal)
			if err != nil {
				return fmt.Errorf("loading config: %w", err)
			}
			database, err := OpenExportReadOnlyDB(cmd.Context(), appCfg)
			if err != nil {
				return err
			}
			status, err := database.ProjectIdentityBackfillStatus(cmd.Context())
			_ = database.Close()
			if err != nil {
				return err
			}
			status = exportStatusWithLiveFailure(cmd.Context(), &appCfg, status)
			if _, err = fmt.Fprintf(cmd.OutOrStdout(), "project identity evidence: %s\n", exportStatusText(status)); err != nil {
				return err
			}
			if status.State == "failed" {
				if status.LastError != "" {
					if _, err = fmt.Fprintf(cmd.OutOrStdout(), "last error: %s\n", status.LastError); err != nil {
						return err
					}
				}
				_, err = fmt.Fprintln(cmd.OutOrStdout(), "run `agentsview daemon restart`")
			}
			return err
		},
	}
}

func OpenExportReadOnlyDB(ctx context.Context, appCfg config.Config) (*archivedb.DB, error) {
	database, err := daemonctl.OpenReadOnlyDBAllowScoped(ctx, appCfg)
	if err == nil {
		return database, nil
	}
	if appCfg.HostedRawMode() || !db.IsSchemaUpgradeRequired(err) {
		return nil, fmt.Errorf("open local archive: %w", err)
	}
	if upgradeErr := upgradeExportSchemaOwned(ctx, appCfg, err); upgradeErr != nil {
		return nil, fmt.Errorf(
			"upgrade local archive schema for export: %w\n\n%w", upgradeErr, err)
	}
	database, err = daemonctl.OpenReadOnlyDBAllowScoped(ctx, appCfg)
	if err != nil {
		return nil, fmt.Errorf("reopen upgraded local archive: %w", err)
	}
	return database, nil
}

func upgradeExportSchemaOwned(ctx context.Context, cfg config.Config, cause error) (retErr error) {
	if err := daemonctl.RejectLiveWritableDaemonBeforeDirectWrite(ctx, cfg); err != nil {
		return err
	}
	lock, err := runtimestate.AcquireWriteOwnerLock(ctx, runtimestate.WriteLockDataDir(cfg))
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, lock.Close()) }()
	if err := rebuilddb.RecoverCompactManifest(cfg.DBPath); err != nil {
		return fmt.Errorf("recovering interrupted archive compaction: %w", err)
	}
	return db.UpgradeExportSchemaInPlace(ctx, cfg.DBPath, cause)
}

func newExportSessionsCommand() *cobra.Command {
	var profile *syncutil.Config
	cfg := ExportSessionsConfig{
		Limit:  db.MaxSessionLimit,
		Format: exportSessionsFormat("json"),
	}
	cmd := &cobra.Command{
		Use:          "sessions",
		Short:        "Export session summaries from the local archive",
		Long:         "Export session summaries from the local archive. If the reporting identity changes, discard the cursor and restart from the beginning to refresh locality.",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			defer syncutil.StartProfile(*profile)()
			cfg.MinToolFailuresSet = cmd.Flags().Changed("min-tool-failures")
			if cfg.JSON {
				if cmd.Flags().Changed("format") && cfg.Format != "json" {
					return fmt.Errorf("--json cannot be combined with --format %s", cfg.Format)
				}
				cfg.Format = exportSessionsFormat("json")
			}
			if err := runExportSessions(cmd, cfg); err != nil {
				return err
			}
			// Warn after success so stdout stays one document and a failure's
			// diagnostic stays the only stderr output.
			for _, opt := range []struct{ flag, field string }{
				{"start-folders", "start_folder"}, {"include-locality", "locality"},
			} {
				if cmd.Flags().Changed(opt.flag) {
					if _, err := fmt.Fprintf(cmd.ErrOrStderr(),
						"warning: '--%s' is deprecated; add %s to --fields instead\n", opt.flag, opt.field,
					); err != nil {
						return err
					}
				}
			}
			return nil
		},
	}
	profile = bindExportProfile(cmd)

	flags := cmd.Flags()
	flags.StringVar(&cfg.Project, "project", "",
		"Filter by project name")
	flags.StringArrayVar(&cfg.StartFolderFilter, "start-folder", nil,
		"Filter local root sessions by exact starting folder (repeatable); --include-children also includes their children")
	flags.StringVar(&cfg.ExcludeProject, "exclude-project", "",
		"Exclude sessions from the given project")
	flags.StringVar(&cfg.Machine, "machine", "",
		query.MachineFilterHelp)
	flags.StringVar(&cfg.GitBranch, "git-branch", "",
		"Filter by project/branch token")
	flags.StringVar(&cfg.Agent, "agent", "",
		"Filter by agent (claude, codex, cursor, ...)")
	flags.StringVar(&cfg.Date, "date", "",
		"Filter sessions active on YYYY-MM-DD")
	flags.StringVar(&cfg.DateFrom, "date-from", "",
		"Filter sessions active on or after YYYY-MM-DD")
	flags.StringVar(&cfg.DateTo, "date-to", "",
		"Filter sessions active on or before YYYY-MM-DD")
	flags.StringVar(&cfg.ActiveSince, "active-since", "",
		"Filter sessions active since RFC3339 timestamp")
	flags.IntVar(&cfg.MinMessages, "min-messages", 0,
		"Minimum total message count")
	flags.IntVar(&cfg.MaxMessages, "max-messages", 0,
		"Maximum total message count")
	flags.IntVar(&cfg.MinUserMessages, "min-user-messages", 0,
		"Minimum user message count")
	flags.BoolVar(&cfg.IncludeOneShot, "include-one-shot", false,
		"Include one-shot sessions (excluded by default)")
	flags.BoolVar(&cfg.IncludeAutomated, "include-automated", false,
		"Include automated sessions (excluded by default)")
	flags.BoolVar(&cfg.IncludeChildren, "include-children", false,
		"Include subagent/child sessions")
	flags.StringVar(&cfg.Outcome, "outcome", "",
		query.OutcomeFilterHelp)
	flags.StringVar(&cfg.HealthGrade, "health-grade", "",
		"Filter by health grade (comma-separated: A,B,C,D,F)")
	flags.IntVar(&cfg.MinToolFailures, "min-tool-failures", 0,
		"Minimum tool-failure signal count (0 is a valid filter)")
	flags.BoolVar(&cfg.HasSecret, "has-secret", false,
		"Only sessions with detected secret leaks")
	flags.IntVar(&cfg.SchemaVersion, "schema-version", export.SessionSummarySchemaVersion, "Session export schema version")
	flags.StringVar(&cfg.Cursor, "cursor", "",
		"Pagination cursor from a previous response")
	flags.IntVar(&cfg.Limit, "limit", db.MaxSessionLimit,
		fmt.Sprintf(
			"Maximum sessions to return (default %d, max %d)",
			db.MaxSessionLimit, db.MaxSessionLimit,
		))
	flags.Var(&cfg.Format, "format", "Output format: json or ndjson")
	flags.BoolVar(&cfg.JSON, "json", false,
		"Emit JSON output (alias for --format json)")
	flags.BoolVar(&cfg.Wait, "wait", false, "Wait for project identification")
	flags.BoolVar(&cfg.StartFolders, "start-folders", false,
		"Deprecated: add start_folder to --fields. Include local Claude Code and Codex starting folders")
	flags.BoolVar(&cfg.Locality, "include-locality", false,
		"Deprecated: add locality to --fields. Include each session's locality")
	flags.StringVar(&cfg.Fields, "fields", "",
		"Comma-separated session fields to write, such as id,start_folder,last_activity_at (default excludes start_folder, project_root, locality)")
	flags.BoolVar(&cfg.All, "all", false,
		"Export every page as one output stream")
	return cmd
}

func exportDaemonCompatibilityError(ctx context.Context, cfg *config.Config, cause error) error {
	rt, _ := runtimestate.FindIncompatibleWritableDaemonRuntime(ctx, cfg.DataDir, cfg.AuthToken)
	if rt == nil || daemonctl.DaemonRuntimeAhead(rt) {
		return errors.New(daemonctl.StaleClientUpgradeHint())
	}
	return fmt.Errorf("%w; run `agentsview daemon restart`, then check `agentsview export status` and rerun `agentsview export sessions --wait`", cause)
}

func StartExportDaemon(ctx context.Context, cfg *config.Config) (*runtimestate.DaemonRuntime, error) {
	tr, err := daemonctl.EnsureTransport(ctx, cfg, daemonctl.IntentLongLived, daemonctl.StartupWaitTimeout)
	if err != nil {
		if incompatible, ok := errors.AsType[*daemonctl.LongLivedCompatibilityError](err); ok {
			return nil, exportDaemonCompatibilityError(ctx, cfg, incompatible.Cause)
		}
		return nil, err
	}
	if tr.Mode == daemonctl.TransportHTTP && !tr.ReadOnly {
		return tr.Runtime, nil
	}
	if tr.ReadOnly && !daemonctl.DaemonAutostartDisabled() && !cfg.NoDaemonAutostart && !cfg.RequireDaemon {
		if err := daemonctl.GuardDaemonAutoStartConfig(*cfg); err != nil {
			return nil, err
		}
		return daemonctl.StartBackgroundServeForTransport(ctx, cfg, daemonctl.StartupWaitTimeout, false)
	}
	return nil, errors.New("start a writable daemon with `agentsview daemon start`, then retry")
}

func runExportSessions(cmd *cobra.Command, cfg ExportSessionsConfig) error {
	if err := query.ValidateSessionFilters(cfg.Date, cfg.DateFrom, cfg.DateTo, cfg.ActiveSince, cfg.Outcome, cfg.HealthGrade); err != nil {
		return err
	}
	if slices.Contains(cfg.StartFolderFilter, "") {
		return errors.New("--start-folder cannot be empty")
	}
	if cmd.Flags().Changed("fields") {
		for _, opt := range []struct{ flag, field string }{
			{"start-folders", "start_folder"}, {"include-locality", "locality"},
		} {
			if cmd.Flags().Changed(opt.flag) {
				return fmt.Errorf("--fields cannot be combined with --%s; list %s in --fields instead", opt.flag, opt.field)
			}
		}
		var err error
		if cfg.fieldList, err = exportdb.ParseSessionExportFields(cfg.Fields); err != nil {
			return err
		}
	}
	if cfg.All && cfg.SchemaVersion == export.SessionSummaryIDOrderSchemaVersion {
		return errors.New("--all cannot be combined with --schema-version 8")
	}
	if cfg.Cursor != "" {
		if err := validateExportSessionsCursorFlags(cmd.Flags()); err != nil {
			return err
		}
	}
	if cfg.Limit <= 0 || cfg.Limit > db.MaxSessionLimit {
		return cli.ValidationError(fmt.Errorf("--limit must be between 1 and %d", db.MaxSessionLimit), "")
	}

	appCfg, err := config.LoadPFlagsFor(cmd.Flags(), config.ScopeLocal)
	if err != nil {
		return fmt.Errorf("loading config: %w", err)
	}
	database, err := OpenExportReadOnlyDB(cmd.Context(), appCfg)
	if err != nil {
		return err
	}
	defer func() { _ = database.Close() }()

	ctx := cmd.Context()
	// Both project fields use the stored project identity evidence.
	needsProjects := cfg.fieldList == nil || slices.Contains(cfg.fieldList, "project") || slices.Contains(cfg.fieldList, "project_root")
	backfill := projectdb.BackgroundMigrationStatus{State: "not_needed"}
	if needsProjects {
		if backfill, err = database.ProjectIdentityBackfillStatus(ctx); err != nil {
			return fmt.Errorf("checking project identity evidence: %w", err)
		}
	}
	if backfill.State != "not_needed" && backfill.State != "completed" {
		archiveOnly, err := database.IsArchiveOnly(ctx)
		if err != nil {
			return fmt.Errorf("checking archive mode: %w", err)
		}
		if archiveOnly {
			return errors.New("projects cannot be identified in an archive-only database; run `agentsview export sessions --wait` on the writable source, then restore an updated archive")
		}
		if !cfg.Wait {
			return exportPendingError(ctx, database, &appCfg, backfill)
		}
		if backfill = exportStatusWithLiveFailure(ctx, &appCfg, backfill); backfill.State == "failed" {
			return exportBackfillFailure(backfill)
		}
		if err := database.Close(); err != nil {
			return err
		}
		progress := cmd.ErrOrStderr()
		if cfg.Cursor != "" {
			// A cursor reset must be the only object on stderr.
			progress = io.Discard
			ctx = context.WithValue(ctx, runtimestate.DaemonProgressContextKey{}, progress)
		}
		if err := waitForExportBackfill(ctx, progress, &appCfg); err != nil {
			return err
		}
		reopened, err := OpenExportReadOnlyDB(ctx, appCfg)
		if err != nil {
			return err
		}
		database = reopened
	}
	database.SetReportingMachine(appCfg.LocalSessionMachine())
	daemonctl.ApplyEmptyCatalogPricing(database, appCfg.CustomModelPricing)
	databaseID, err := database.GetDatabaseID(ctx)
	if err != nil {
		if errors.Is(err, db.ErrDatabaseIDMissing) {
			return fmt.Errorf(
				"database id missing; restart agentsview serve to initialize export metadata: %w",
				err,
			)
		}
		return err
	}
	pages, err := CollectExportSessionPages(ctx, database, cfg)
	if err != nil {
		if isExportSessionsCursorReset(err) {
			return writeExportSessionsCursorReset(cmd, databaseID)
		}
		return err
	}

	bw := bufio.NewWriterSize(cmd.OutOrStdout(), 256*1024)
	enc := jsontext.NewEncoder(bw)
	if cfg.fieldList != nil {
		if err := writeExportSessionsFields(bw, enc, pages, cfg); err != nil {
			return err
		}
		return bw.Flush()
	}
	if cfg.Format == "ndjson" {
		if err := json.MarshalEncode(enc, buildExportSessionsMeta(pages)); err != nil {
			return err
		}
		if err := writeExportSessionNDJSONPages(bw, enc, pages, encodeExportSessionRow); err != nil {
			return err
		}
		return bw.Flush()
	}
	output := buildExportSessionsOutput(pages)
	if err := json.MarshalEncode(enc, output); err != nil {
		return err
	}
	return bw.Flush()
}

const exportNDJSONBatchRows = 256

// writeExportSessionNDJSONPages encodes session rows directly from pages using
// a bounded parallel batch pipeline and buffer pool so large --all NDJSON
// exports stay parallel without copying rows or holding the full output in RAM.
func writeExportSessionNDJSONPages(
	bw *bufio.Writer, enc *jsontext.Encoder, pages []exportdb.SessionExportResult,
	encodeRow exportSessionRowEncoder,
) error {
	return writeExportSessionNDJSONPagesWith(
		bw, enc, pages, 1000, min(runtime.GOMAXPROCS(0), 8), exportNDJSONBatchRows, encodeRow,
	)
}

type exportSessionRowEncoder func(*jsontext.Encoder, *exportdb.SessionSummaryRow) error

func encodeExportSessionRow(enc *jsontext.Encoder, row *exportdb.SessionSummaryRow) error {
	return json.MarshalEncode(enc, row)
}

// writeExportSessionsFields writes only the requested row fields. The pricing
// and projects metadata describe model_usage and project, so they appear only
// when those fields are requested.
func writeExportSessionsFields(
	bw *bufio.Writer, enc *jsontext.Encoder, pages []exportdb.SessionExportResult, cfg ExportSessionsConfig,
) error {
	meta, err := json.Marshal(buildExportSessionsMeta(pages))
	if err != nil {
		return err
	}
	keepMeta := func(name string) bool {
		switch name {
		case "pricing":
			return slices.Contains(cfg.fieldList, "model_usage")
		case "projects":
			return slices.Contains(cfg.fieldList, "project")
		case "type":
			return cfg.Format == "ndjson"
		}
		return true
	}
	encodeRow := func(enc *jsontext.Encoder, row *exportdb.SessionSummaryRow) error {
		return exportdb.EncodeSessionSummaryFields(enc, row, cfg.fieldList)
	}
	if cfg.Format == "ndjson" {
		if err := writeJSONObjectMembers(enc, meta, keepMeta); err != nil {
			return err
		}
		return writeExportSessionNDJSONPages(bw, enc, pages, encodeRow)
	}
	if err := enc.WriteToken(jsontext.BeginObject); err != nil {
		return err
	}
	if err := copyJSONObjectMembers(enc, meta, keepMeta); err != nil {
		return err
	}
	if err := enc.WriteToken(jsontext.String("sessions")); err != nil {
		return err
	}
	if err := enc.WriteToken(jsontext.BeginArray); err != nil {
		return err
	}
	for i := range pages {
		for j := range pages[i].Rows {
			if err := encodeRow(enc, &pages[i].Rows[j]); err != nil {
				return err
			}
		}
	}
	if err := enc.WriteToken(jsontext.EndArray); err != nil {
		return err
	}
	return enc.WriteToken(jsontext.EndObject)
}

// writeJSONObjectMembers writes object as a JSON object holding only the
// members keep accepts.
func writeJSONObjectMembers(enc *jsontext.Encoder, object []byte, keep func(string) bool) error {
	if err := enc.WriteToken(jsontext.BeginObject); err != nil {
		return err
	}
	if err := copyJSONObjectMembers(enc, object, keep); err != nil {
		return err
	}
	return enc.WriteToken(jsontext.EndObject)
}

// copyJSONObjectMembers copies the members of object that keep accepts into
// the object enc is writing.
func copyJSONObjectMembers(enc *jsontext.Encoder, object []byte, keep func(string) bool) error {
	dec := jsontext.NewDecoder(bytes.NewReader(object))
	if _, err := dec.ReadToken(); err != nil {
		return err
	}
	for dec.PeekKind() != '}' {
		token, err := dec.ReadToken()
		if err != nil {
			return err
		}
		// The token is only valid until the next read.
		name := token.String()
		if !keep(name) {
			if err := dec.SkipValue(); err != nil {
				return err
			}
			continue
		}
		value, err := dec.ReadValue()
		if err != nil {
			return err
		}
		if err := enc.WriteToken(jsontext.String(name)); err != nil {
			return err
		}
		if err := enc.WriteValue(value); err != nil {
			return err
		}
	}
	return nil
}

func writeExportSessionNDJSONPagesWith(
	bw *bufio.Writer,
	enc *jsontext.Encoder,
	pages []exportdb.SessionExportResult,
	parallelThreshold, workers, batchRows int,
	encodeRow exportSessionRowEncoder,
) error {
	totalRows := 0
	for i := range pages {
		totalRows += len(pages[i].Rows)
	}
	if totalRows < parallelThreshold || workers <= 1 {
		for i := range pages {
			for j := range pages[i].Rows {
				if err := encodeRow(enc, &pages[i].Rows[j]); err != nil {
					return err
				}
			}
		}
		return nil
	}

	type encodedBatch struct {
		buf *bytes.Buffer
		err error
	}
	type batchJob struct {
		rows []exportdb.SessionSummaryRow
		done chan encodedBatch
	}

	bufPool := sync.Pool{
		New: func() any {
			b := new(bytes.Buffer)
			b.Grow(batchRows * 1400)
			return b
		},
	}

	inFlight := workers * 2
	jobs := make(chan batchJob, inFlight)
	ordered := make(chan chan encodedBatch, inFlight)

	var workerWG sync.WaitGroup
	for range workers {
		workerWG.Go(func() {
			for job := range jobs {
				buf := bufPool.Get().(*bytes.Buffer)
				buf.Reset()
				batchEnc := jsontext.NewEncoder(buf)
				var encodeErr error
				for j := range job.rows {
					if err := encodeRow(batchEnc, &job.rows[j]); err != nil {
						encodeErr = err
						break
					}
				}
				job.done <- encodedBatch{buf: buf, err: encodeErr}
			}
		})
	}

	stop := make(chan struct{})
	go func() {
		defer close(ordered)
		defer close(jobs)
		for i := range pages {
			rows := pages[i].Rows
			for start := 0; start < len(rows); start += batchRows {
				select {
				case <-stop:
					return
				default:
				}
				end := min(start+batchRows, len(rows))
				done := make(chan encodedBatch, 1)
				ordered <- done
				jobs <- batchJob{rows: rows[start:end], done: done}
			}
		}
	}()

	var writeErr error
	for done := range ordered {
		res := <-done
		if writeErr == nil {
			if res.err != nil {
				writeErr = res.err
				close(stop)
			} else if _, err := bw.Write(res.buf.Bytes()); err != nil {
				writeErr = err
				close(stop)
			}
		}
		bufPool.Put(res.buf)
	}
	workerWG.Wait()
	return writeErr
}

func unknownExportBackfillState(state string) error {
	return fmt.Errorf("unknown project identification status %q; run `agentsview export status`", state)
}

func exportBackfillFailure(status projectdb.BackgroundMigrationStatus) error {
	reason := ""
	if status.LastError != "" {
		reason = ": " + status.LastError
	}
	return fmt.Errorf("project identification failed%s; run `agentsview daemon restart`, then check `agentsview export status`", reason)
}

func exportStatusWithLiveFailure(ctx context.Context, cfg *config.Config, status projectdb.BackgroundMigrationStatus) projectdb.BackgroundMigrationStatus {
	if status.State != "completed" && status.State != "not_needed" && cfg.ApplyDeploymentAuth() == nil {
		if rt := runtimestate.FindWritableDaemonRuntime(ctx, cfg.DataDir, cfg.AuthToken); rt != nil {
			status = exportStatusWithDaemon(status, rt)
		}
	}
	return status
}

// A failure recorded before the live daemon started is pending: that daemon retries it, and a retry that fails again is recorded later.
func exportStatusWithDaemon(status projectdb.BackgroundMigrationStatus, rt *runtimestate.DaemonRuntime) projectdb.BackgroundMigrationStatus {
	if rt.BackfillError != "" && (status.State == "pending" || status.State == "running" || status.State == "failed") {
		status.State, status.LastError = "failed", rt.BackfillError
	} else if status.State == "failed" && rt.BackfillError == "" && status.UpdatedAt != nil {
		if at, err := time.Parse(time.RFC3339Nano, *status.UpdatedAt); err == nil && rt.Record.StartedAt.After(at) {
			status.State, status.LastError = "pending", ""
		}
	}
	return status
}

func exportPendingError(ctx context.Context, database *archivedb.DB, cfg *config.Config, status projectdb.BackgroundMigrationStatus) error {
	if err := database.Close(); err != nil {
		return err
	}
	status = exportStatusWithLiveFailure(ctx, cfg, status)
	if status.State == "failed" {
		return exportBackfillFailure(status)
	}
	return fmt.Errorf("project identification is %s; run `agentsview export sessions --wait` or check `agentsview export status`", exportStatusText(status))
}

func exportStatusText(status projectdb.BackgroundMigrationStatus) string {
	if status.State == "pending" && status.TotalItems == 0 {
		return status.State
	}
	return fmt.Sprintf("%s (%d/%d)", status.State, status.CompletedItems, status.TotalItems)
}

// A failure the stopped daemon never retried keeps its recorded error.
func exportDaemonUnavailable(status projectdb.BackgroundMigrationStatus) error {
	if status.State == "failed" {
		return exportBackfillFailure(status)
	}
	return fmt.Errorf("project identification is %s, but the writable daemon is unavailable; run `agentsview daemon restart`, then check `agentsview export status`", exportStatusText(status))
}

// Allow transient runtime discovery or ping failures before reporting daemon loss.
const exportDaemonUnavailableGrace = 5 * time.Second

func waitForExportBackfill(ctx context.Context, progress io.Writer, cfg *config.Config) error {
	if _, err := StartExportDaemon(ctx, cfg); err != nil {
		return err
	}
	unavailableSince := time.Time{}
	for {
		database, err := OpenExportReadOnlyDB(ctx, *cfg)
		if err != nil {
			return err
		}
		status, err := database.ProjectIdentityBackfillProgress(ctx)
		_ = database.Close()
		if err != nil {
			return fmt.Errorf("checking project identity evidence: %w", err)
		}
		switch status.State {
		case "completed", "not_needed":
			return nil
		case "pending", "running", "failed":
		default:
			return unknownExportBackfillState(status.State)
		}
		rt := runtimestate.FindWritableDaemonRuntime(ctx, cfg.DataDir, cfg.AuthToken)
		if rt == nil {
			if unavailableSince.IsZero() {
				unavailableSince = time.Now()
			} else if time.Since(unavailableSince) >= exportDaemonUnavailableGrace {
				return exportDaemonUnavailable(status)
			}
		} else {
			unavailableSince = time.Time{}
			status = exportStatusWithDaemon(status, rt)
			if status.State == "failed" {
				return exportBackfillFailure(status)
			}
		}
		if _, err := fmt.Fprintf(progress, "Identifying projects: %s\n", exportStatusText(status)); err != nil {
			return err
		}
		timer := time.NewTimer(time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func validateExportSessionsCursorFlags(flags *pflag.FlagSet) error {
	for _, name := range []string{
		"project",
		"start-folder",
		"exclude-project",
		"machine",
		"git-branch",
		"agent",
		"date",
		"date-from",
		"date-to",
		"active-since",
		"min-messages",
		"max-messages",
		"min-user-messages",
		"include-one-shot",
		"include-automated",
		"include-children",
		"outcome",
		"health-grade",
		"min-tool-failures",
		"has-secret",
		"all",
		"schema-version",
	} {
		if flags.Changed(name) {
			return fmt.Errorf(
				"--cursor cannot be combined with --%s", name)
		}
	}
	return nil
}

func CollectExportSessionPages(
	ctx context.Context, database *archivedb.DB, cfg ExportSessionsConfig,
) ([]exportdb.SessionExportResult, error) {
	opts := exportdb.SessionExportOptions{
		SchemaVersion:   cfg.SchemaVersion,
		Filter:          exportSessionsFilter(cfg),
		StartFolders:    cfg.StartFolders,
		Locality:        cfg.Locality,
		Fields:          cfg.fieldList,
		Cursor:          cfg.Cursor,
		UseCursorFilter: cfg.Cursor != "",
		Limit:           cfg.Limit,
		Format:          string(cfg.Format),
	}
	if cfg.Cursor == "" {
		var err error
		opts.Filter.Machine, err = db.ResolveMachineFilter(ctx, database, opts.Filter.Machine)
		if err != nil {
			return nil, err
		}
	}
	if cfg.All {
		return database.ExportAllSessionSummaries(ctx, opts)
	}
	result, err := database.ExportSessionSummaries(ctx, opts)
	if err != nil {
		return nil, err
	}
	pages := []exportdb.SessionExportResult{result}
	return pages, nil
}

func exportSessionsFilter(cfg ExportSessionsConfig) db.SessionFilter {
	filter := db.SessionFilter{
		StartFolders:     cfg.StartFolderFilter,
		Project:          cfg.Project,
		ExcludeProject:   cfg.ExcludeProject,
		Machine:          cfg.Machine,
		GitBranch:        cfg.GitBranch,
		Agent:            cfg.Agent,
		Date:             cfg.Date,
		DateFrom:         cfg.DateFrom,
		DateTo:           cfg.DateTo,
		ActiveSince:      cfg.ActiveSince,
		MinMessages:      cfg.MinMessages,
		MaxMessages:      cfg.MaxMessages,
		MinUserMessages:  cfg.MinUserMessages,
		ExcludeOneShot:   !cfg.IncludeOneShot,
		ExcludeAutomated: !cfg.IncludeAutomated,
		IncludeChildren:  cfg.IncludeChildren,
		Outcome:          db.CSVFilterValues(cfg.Outcome),
		HealthGrade:      db.CSVFilterValues(cfg.HealthGrade),
		HasSecret:        cfg.HasSecret,
	}
	if cfg.MinToolFailuresSet {
		filter.MinToolFailures = &cfg.MinToolFailures
	}
	return filter
}

func buildExportSessionsMeta(
	pages []exportdb.SessionExportResult,
) exportSessionsMetaOutput {
	if len(pages) == 1 {
		page := pages[0]
		schemaVersion := export.SessionSummarySchemaVersion
		if page.SchemaVersion != 0 {
			schemaVersion = page.SchemaVersion
		}
		var pricing any = map[string]any{}
		if page.Pricing != nil {
			pricing = page.Pricing
		}
		projects := page.Projects
		if projects == nil {
			projects = map[string]export.ProjectMapEntry{}
		}
		return exportSessionsMetaOutput{
			Type:          "meta",
			SchemaVersion: schemaVersion,
			ArchiveID:     page.ArchiveID,
			DatabaseID:    page.DatabaseID,
			Cursor:        exportSessionsOutputCursor{Next: page.NextCursor},
			Pricing:       pricing,
			Projects:      projects,
		}
	}
	var pricing *export.PricingBlock
	meta := exportSessionsMetaOutput{
		Type:          "meta",
		SchemaVersion: export.SessionSummarySchemaVersion,
		Cursor:        exportSessionsOutputCursor{},
		Pricing:       map[string]any{},
		Projects:      map[string]export.ProjectMapEntry{},
	}
	for _, page := range pages {
		meta.ArchiveID = page.ArchiveID
		meta.DatabaseID = page.DatabaseID
		if meta.SchemaVersion == export.SessionSummarySchemaVersion &&
			page.SchemaVersion != 0 {
			meta.SchemaVersion = page.SchemaVersion
		}
		meta.Cursor.Next = page.NextCursor
		if page.Pricing != nil {
			pricing = mergeExportSessionsPricingInPlace(pricing, page.Pricing)
		}
		if page.Projects != nil {
			for key, next := range page.Projects {
				if existing, ok := meta.Projects[key]; ok {
					meta.Projects[key] = exportdb.MergeSessionProjectCatalogEntry(
						existing, next,
					)
					continue
				}
				meta.Projects[key] = next
			}
		}
	}
	if pricing != nil {
		meta.Pricing = pricing
	}
	return meta
}

func buildExportSessionsOutput(
	pages []exportdb.SessionExportResult,
) exportSessionsOutput {
	meta := buildExportSessionsMeta(pages)
	var sessions []exportdb.SessionSummaryRow
	if len(pages) == 1 {
		sessions = pages[0].Rows
		if sessions == nil {
			sessions = []exportdb.SessionSummaryRow{}
		}
	} else {
		totalRows := 0
		for i := range pages {
			totalRows += len(pages[i].Rows)
		}
		sessions = make([]exportdb.SessionSummaryRow, 0, totalRows)
		for i := range pages {
			sessions = append(sessions, pages[i].Rows...)
		}
	}
	return exportSessionsOutput{
		SchemaVersion: meta.SchemaVersion,
		ArchiveID:     meta.ArchiveID,
		DatabaseID:    meta.DatabaseID,
		Cursor:        meta.Cursor,
		Pricing:       meta.Pricing,
		Projects:      meta.Projects,
		Sessions:      sessions,
	}
}

// mergeExportSessionsPricingInPlace merges next into dst without deep-cloning
// dst on every page, avoiding quadratic work across multi-page --all exports.
func mergeExportSessionsPricingInPlace(
	dst, next *export.PricingBlock,
) *export.PricingBlock {
	if next == nil {
		return dst
	}
	if dst == nil {
		return cloneExportSessionsPricing(next)
	}
	baseSource := exportSessionsPricingMergeCostSource(dst)
	if dst.Models == nil {
		dst.Models = map[string]export.ModelPricingProvenance{}
	}
	for model, provenance := range next.Models {
		if existing, ok := dst.Models[model]; ok {
			provenance = mergeExportSessionsModelProvenanceInPlace(
				existing, provenance)
		} else {
			provenance = cloneExportSessionsModelProvenance(provenance)
		}
		dst.Models[model] = provenance
	}
	dst.Fallback.Models = mergeExportSessionsStringSets(
		dst.Fallback.Models, next.Fallback.Models)
	dst.Fallback.Used = len(dst.Fallback.Models) > 0
	dst.CostSource = mergeExportSessionsMergedCostSource(
		baseSource,
		exportSessionsPricingMergeCostSource(next))
	return dst
}

func exportSessionsPricingMergeCostSource(
	block *export.PricingBlock,
) export.CostSource {
	if block == nil ||
		(len(block.Models) == 0 && block.CostSource == export.CostSourceComputed) {
		return ""
	}
	return block.CostSource
}

func mergeExportSessionsMergedCostSource(
	a, b export.CostSource,
) export.CostSource {
	source := mergeExportSessionsCostSource(a, b)
	if source == "" {
		return export.CostSourceComputed
	}
	return source
}

func cloneExportSessionsPricing(
	block *export.PricingBlock,
) *export.PricingBlock {
	if block == nil {
		return nil
	}
	clone := *block
	clone.Fallback.Models = append([]string{}, block.Fallback.Models...)
	clone.Fallback.Used = len(clone.Fallback.Models) > 0
	clone.Models = make(map[string]export.ModelPricingProvenance,
		len(block.Models))
	for model, provenance := range block.Models {
		clone.Models[model] = cloneExportSessionsModelProvenance(provenance)
	}
	return &clone
}

func cloneExportSessionsModelProvenance(
	provenance export.ModelPricingProvenance,
) export.ModelPricingProvenance {
	clone := provenance
	clone.Resolutions = make([]export.EffectiveModelRate,
		len(provenance.Resolutions))
	for i, rate := range provenance.Resolutions {
		clone.Resolutions[i] = cloneExportSessionsModelRate(rate)
	}
	return clone
}

func cloneExportSessionsModelRate(
	rate export.EffectiveModelRate,
) export.EffectiveModelRate {
	if rate.MatchedPattern != nil {
		pattern := *rate.MatchedPattern
		rate.MatchedPattern = &pattern
	}
	rate.Bands = append([]export.PricingBand(nil), rate.Bands...)
	rate.Application.Bands = append(
		[]export.AppliedPricingBand(nil),
		rate.Application.Bands...,
	)
	return rate
}

type exportSessionsModelResolutionKey struct {
	pricedModel          string
	matchedPattern       string
	hasMatchedPattern    bool
	standardRateEstimate bool
}

func mergeExportSessionsModelProvenanceInPlace(
	merged, next export.ModelPricingProvenance,
) export.ModelPricingProvenance {
	merged.CostSource = mergeExportSessionsCostSource(
		merged.CostSource, next.CostSource)
	positions := make(map[exportSessionsModelResolutionKey]int,
		len(merged.Resolutions))
	for i, rate := range merged.Resolutions {
		positions[exportSessionsModelRateKey(rate)] = i
	}
	added := false
	for _, rate := range next.Resolutions {
		key := exportSessionsModelRateKey(rate)
		if i, ok := positions[key]; ok {
			merged.Resolutions[i] = mergeExportSessionsModelRateInPlace(
				merged.Resolutions[i], rate)
			continue
		}
		positions[key] = len(merged.Resolutions)
		merged.Resolutions = append(merged.Resolutions,
			cloneExportSessionsModelRate(rate))
		added = true
	}
	if added {
		sort.Slice(merged.Resolutions, func(i, j int) bool {
			left := exportSessionsModelRateKey(merged.Resolutions[i])
			right := exportSessionsModelRateKey(merged.Resolutions[j])
			if left.pricedModel != right.pricedModel {
				return left.pricedModel < right.pricedModel
			}
			if left.hasMatchedPattern != right.hasMatchedPattern {
				return !left.hasMatchedPattern
			}
			if left.matchedPattern != right.matchedPattern {
				return left.matchedPattern < right.matchedPattern
			}
			return !left.standardRateEstimate && right.standardRateEstimate
		})
	}
	return merged
}

func mergeExportSessionsModelRateInPlace(
	merged, next export.EffectiveModelRate,
) export.EffectiveModelRate {
	if merged.MatchedPattern == nil && next.MatchedPattern != nil {
		pattern := *next.MatchedPattern
		merged.MatchedPattern = &pattern
	}
	if len(merged.Bands) == 0 && len(next.Bands) > 0 {
		merged.Bands = append([]export.PricingBand(nil), next.Bands...)
	}
	merged.Application = mergeExportSessionsPricingApplication(
		merged.Application,
		next.Application,
	)
	merged.CostSource = mergeExportSessionsCostSource(
		merged.CostSource, next.CostSource)
	return merged
}

func exportSessionsModelRateKey(
	rate export.EffectiveModelRate,
) exportSessionsModelResolutionKey {
	key := exportSessionsModelResolutionKey{
		pricedModel:          rate.PricedModel,
		standardRateEstimate: rate.StandardRateEstimate,
	}
	if rate.MatchedPattern != nil {
		key.matchedPattern = *rate.MatchedPattern
		key.hasMatchedPattern = true
	}
	return key
}

func mergeExportSessionsPricingApplication(
	base, next export.PricingApplication,
) export.PricingApplication {
	merged := export.PricingApplication{
		BaseRequestCount:  base.BaseRequestCount + next.BaseRequestCount,
		AggregateRowCount: base.AggregateRowCount + next.AggregateRowCount,
	}
	counts := make(map[int]int, len(base.Bands)+len(next.Bands))
	for _, band := range base.Bands {
		counts[band.AboveInputTokens] += band.RequestCount
	}
	for _, band := range next.Bands {
		counts[band.AboveInputTokens] += band.RequestCount
	}
	thresholds := make([]int, 0, len(counts))
	for threshold := range counts {
		thresholds = append(thresholds, threshold)
	}
	sort.Ints(thresholds)
	for _, threshold := range thresholds {
		merged.Bands = append(merged.Bands, export.AppliedPricingBand{
			AboveInputTokens: threshold,
			RequestCount:     counts[threshold],
		})
	}
	return merged
}

func mergeExportSessionsCostSource(
	a, b export.CostSource,
) export.CostSource {
	switch {
	case a == "":
		return b
	case b == "":
		return a
	case a == b:
		return a
	default:
		return export.CostSourceMixed
	}
}

func mergeExportSessionsStringSets(a, b []string) []string {
	set := make(map[string]struct{}, len(a)+len(b))
	for _, value := range a {
		if value != "" {
			set[value] = struct{}{}
		}
	}
	for _, value := range b {
		if value != "" {
			set[value] = struct{}{}
		}
	}
	if len(set) == 0 {
		return []string{}
	}
	return slices.Sorted(maps.Keys(set))
}

func isExportSessionsCursorReset(err error) bool {
	return errors.Is(err, exportdb.ErrSessionExportCursorReset) ||
		errors.Is(err, listingdb.ErrInvalidCursor)
}

func writeExportSessionsCursorReset(
	cmd *cobra.Command, databaseID string,
) error {
	payload := exportSessionsCursorResetError{
		Error:      "cursor_reset",
		Message:    "session export cursor is no longer valid; restart the export",
		DatabaseID: databaseID,
	}
	if err := json.MarshalEncode(jsontext.NewEncoder(cmd.ErrOrStderr()), payload); err != nil {
		return err
	}
	return cli.WithSilentExitCode(
		errors.New("session export cursor reset required"),
		cli.SessionExportCursorResetExitCode,
	)
}
