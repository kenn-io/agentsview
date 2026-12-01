package main

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/agentsview/internal/apiclient"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
)

func newDBCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "db",
		Short: "Maintain the local archive",
		Long: "Maintain the persistent local SQLite archive. " +
			"Keep the original archive when preparing a new image.",
		Example: "  agentsview db compact --help\n" +
			"  agentsview db migrate --help",
		GroupID: groupData,
		Args:    cobra.NoArgs,
	}
	cmd.AddCommand(newDBCompactCommand())
	cmd.AddCommand(newDBStripCommand())
	cmd.AddCommand(newDBMigrateCommand())
	cmd.AddCommand(newDBAdoptMachineCommand())
	cmd.AddCommand(newDBRepairProjectsCommand())
	return cmd
}

func newDBCompactCommand() *cobra.Command {
	var options db.CompactOptions
	var dryRun, yes bool
	cmd := &cobra.Command{
		Use:          "compact",
		Short:        "Reclaim free SQLite pages and truncate the WAL",
		SilenceUsage: true,
		Args:         cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			jsonOutput := outputFormat(cmd) == "json"
			if jsonOutput && !yes && !dryRun {
				return errors.New("--format json requires --yes for db compact")
			}
			cfg, err := config.LoadMinimalFor(config.ScopeLocal)
			if err != nil {
				return fmt.Errorf("loading config: %w", err)
			}
			if dryRun {
				return runDBCompactDryRun(ctx, cfg, cmd.OutOrStdout(), jsonOutput)
			}
			if !yes {
				estimate, err := estimateDBCompact(ctx, cfg)
				if err != nil {
					return err
				}
				fmt.Fprintf(cmd.ErrOrStderr(),
					"Estimated reclaimable space: %s (database pages %s, WAL %s).\n",
					formatBytes(estimate.EstimatedReclaimBytes),
					formatBytes(estimate.FreeListBytes),
					formatBytes(estimate.WALBytes),
				)
				if !confirm(cmd.InOrStdin(), cmd.ErrOrStderr(), "Continue with staged archive compaction?") {
					fmt.Fprintln(cmd.ErrOrStderr(), "Aborted.")
					return nil
				}
			}
			fmt.Fprintln(cmd.ErrOrStderr(), "Measuring and removing deleted-message records...")
			printer := newCompactProgressPrinter(cmd.ErrOrStderr(), isTerminalWriter(cmd.ErrOrStderr()), time.Now)
			options.Progress = printer.Print
			result, err := runDBCompact(ctx, cfg, options)
			printer.Finish(err)
			if err != nil {
				return err
			}
			return writeDBCompactResult(cmd.OutOrStdout(), result, jsonOutput)
		},
	}
	cmd.Flags().StringVar(&options.StagingDir, "staging-dir", "",
		"Directory for the staged compact database and backup")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false,
		"Only report the estimate; do not modify the archive")
	cmd.Flags().BoolVar(&options.KeepBackup, "keep-backup", false,
		"Keep the original database backup after installation")
	cmd.Flags().BoolVar(&yes, "yes", false,
		"Skip the confirmation prompt")
	registerFormatFlags(cmd.Flags())
	return cmd
}

func estimateDBCompact(ctx context.Context, cfg config.Config) (db.CompactEstimate, error) {
	database, err := openReadOnlyDB(ctx, cfg)
	if err != nil {
		return db.CompactEstimate{}, fmt.Errorf("opening archive for compaction estimate: %w", err)
	}
	defer database.Close()
	estimate, err := database.EstimateCompact(ctx)
	if err != nil {
		return db.CompactEstimate{}, fmt.Errorf("estimating archive compaction: %w", err)
	}
	return estimate, nil
}

func runDBCompactDryRun(
	ctx context.Context, cfg config.Config, out io.Writer, jsonOutput bool,
) error {
	estimate, err := estimateDBCompact(ctx, cfg)
	if err != nil {
		return err
	}
	if jsonOutput {
		return json.MarshalEncode(jsontext.NewEncoder(out), estimate)
	}
	fmt.Fprintln(out, "Archive compaction estimate.")
	fmt.Fprintf(out, "  Database: %s\n", formatBytes(estimate.DatabaseBytes))
	fmt.Fprintf(out, "  WAL:      %s\n", formatBytes(estimate.WALBytes))
	fmt.Fprintf(out, "  SHM:      %s\n", formatBytes(estimate.SHMBytes))
	fmt.Fprintf(out, "  Free pages: %s\n", formatBytes(estimate.FreeListBytes))
	fmt.Fprintf(out, "  Estimated compacted DB: %s\n", formatBytes(estimate.EstimatedDatabaseBytes))
	fmt.Fprintf(out, "  Estimated reclaim: %s\n", formatBytes(estimate.EstimatedReclaimBytes))
	fmt.Fprintf(out, "  Peak extra space on one filesystem: %s\n", formatBytes(estimate.StagingRequiredBytes))
	if estimate.EstimatedReclaimBytes == 0 {
		fmt.Fprintln(out, "  Live tool-result content remains stored; compaction will not compress it.")
	}
	return nil
}

func runDBCompact(
	ctx context.Context, cfg config.Config, options db.CompactOptions,
) (db.CompactResult, error) {
	// Probe for an existing daemon without auto-starting one: a daemon booted
	// only for maintenance would still run its deferred startup sync at
	// archive scale and then stay resident. With no daemon, the command owns
	// the archive directly through the write lock.
	tr, err := detectClientTransportContext(
		ctx, &cfg, backgroundAutoStartReadyTimeout,
	)
	if err != nil {
		return db.CompactResult{}, fmt.Errorf("resolving archive transport: %w", err)
	}
	delegate, err := decideCompactRoute(tr, options.StagingDir)
	if err != nil {
		return db.CompactResult{}, err
	}
	if delegate {
		return requestDBCompact(ctx, tr, cfg.AuthToken, options)
	}
	return runDBCompactDirect(ctx, cfg, options)
}

// decideCompactRoute picks between delegating to a writable SQLite daemon and
// compacting the archive directly. A read-only `pg serve` or `clickhouse serve`
// runtime does not own the local SQLite archive, so it is treated like no
// daemon; the direct path's write-owner lock still refuses if a writable
// daemon actually holds the archive.
func decideCompactRoute(tr transport, stagingDir string) (delegate bool, err error) {
	if tr.Mode == transportHTTP && !tr.ReadOnly {
		if stagingDir != "" {
			return false, errors.New("--staging-dir requires direct archive access; stop the daemon before using it")
		}
		return true, nil
	}
	if tr.Mode == transportDirect && (tr.DirectReadOnly || tr.DirectIncompatible) {
		reason := tr.DirectReason
		if reason == "" {
			reason = "a local daemon owns the archive"
		}
		if stagingDir != "" {
			return false, fmt.Errorf(
				"--staging-dir requires direct archive access: %s; stop the daemon before using it",
				reason,
			)
		}
		return false, fmt.Errorf(
			"cannot compact directly: %s; use the daemon or stop it first", reason,
		)
	}
	return false, nil
}

func runDBCompactDirect(
	ctx context.Context, cfg config.Config, options db.CompactOptions,
) (db.CompactResult, error) {
	database, lock, err := openWriteDB(ctx, cfg)
	if err != nil {
		return db.CompactResult{}, fmt.Errorf("opening archive for compaction: %w", err)
	}
	defer closeWriteDB(database, lock)
	return database.Compact(ctx, options)
}

func requestDBCompact(
	ctx context.Context, tr transport, authToken string, options db.CompactOptions,
) (db.CompactResult, error) {
	api, err := apiclient.NewHTTPClient(tr.URL, authToken, &http.Client{Timeout: 0})
	if err != nil {
		return db.CompactResult{}, err
	}
	response, err := api.PostAPIV1DataCompactStreamWithResponse(ctx, &apiclient.PostAPIV1DataCompactRequestOptions{Body: &apiclient.DataCompactRequest{KeepBackup: new(options.KeepBackup)}})
	if response == nil {
		return db.CompactResult{}, err
	}
	resp := response.HTTPResponse
	defer resp.Body.Close()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		var api struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(response.Body, &api)
		if api.Error == "" {
			api.Error = resp.Status
		}
		return db.CompactResult{}, fmt.Errorf("archive compaction: %s", api.Error)
	}
	if strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		if err != nil {
			return db.CompactResult{}, err
		}
		result, err := consumeDaemonPushEvents[db.CompactResult](response.Stream200, options.Progress)
		if err != nil && (response.Stream200.Err() != nil || errors.Is(err, errDaemonPushMissingDone)) {
			err = fmt.Errorf("%w: %w", errCompactStreamLost, err)
		}
		return result, err
	}
	if len(response.Body) == 0 {
		return db.CompactResult{}, fmt.Errorf("decode archive compaction result: %w", io.ErrUnexpectedEOF)
	}
	var result db.CompactResult
	if err := json.Unmarshal(response.Body, &result); err != nil {
		return db.CompactResult{}, fmt.Errorf("decode archive compaction result: %w", err)
	}
	return result, nil
}

func writeDBCompactResult(out io.Writer, result db.CompactResult, jsonOutput bool) error {
	if jsonOutput {
		return json.MarshalEncode(jsontext.NewEncoder(out), result)
	}
	fmt.Fprintln(out, "Archive compaction completed.")
	fmt.Fprintln(out, "Before:")
	fmt.Fprintf(out, "  Database: %s\n", formatBytes(result.Before.DatabaseBytes))
	fmt.Fprintf(out, "  WAL:      %s\n", formatBytes(result.Before.WALBytes))
	fmt.Fprintf(out, "  SHM:      %s\n", formatBytes(result.Before.SHMBytes))
	fmt.Fprintf(out, "  Free pages: %s\n", formatBytes(result.Before.FreeListBytes))
	fmt.Fprintln(out, "After:")
	fmt.Fprintf(out, "  Database: %s\n", formatBytes(result.After.DatabaseBytes))
	fmt.Fprintf(out, "  WAL:      %s\n", formatBytes(result.After.WALBytes))
	fmt.Fprintf(out, "  SHM:      %s\n", formatBytes(result.After.SHMBytes))
	fmt.Fprintf(out, "Reclaimed: %s\n", formatBytes(result.ReclaimedBytes))
	fmt.Fprintf(out, "Elapsed:   %dms\n", result.DurationMillis)
	if result.ReclaimedBytes <= 0 {
		fmt.Fprintln(out, "Live tool-result content remains stored; compaction does not compress or deduplicate it.")
	}
	if result.BackupPath != "" {
		fmt.Fprintf(out, "Backup:    %s\n", result.BackupPath)
	}
	return nil
}

// errCompactStreamLost marks a daemon compaction whose event stream broke or
// ended before it reported an outcome, so the CLI cannot tell whether saving
// resumed.
var errCompactStreamLost = errors.New("lost the daemon's compaction stream")

// compactPipeInterval bounds byte updates written to a pipe or log.
const compactPipeInterval = 15 * time.Second

// compactProgressPrinter renders the shared direct and daemon progress events.
type compactProgressPrinter struct {
	out               io.Writer
	now               func() time.Time
	terminal          bool
	started, lastLine time.Time
	phase             string
	paused, inPlace   bool
}

func newCompactProgressPrinter(out io.Writer, terminal bool, now func() time.Time) *compactProgressPrinter {
	return &compactProgressPrinter{out: out, now: now, terminal: terminal, started: now()}
}

func (p *compactProgressPrinter) Print(progress db.CompactProgress) {
	changed := p.phase != progress.Phase
	p.phase = progress.Phase
	switch progress.Phase {
	case "pausing":
		p.endLine()
		p.paused = true
		fmt.Fprintf(p.out, "Saving paused at %s\n", p.elapsed())
		return
	case "aborted":
		p.resumed()
		return
	}
	line := compactPhaseLabel(progress.Phase) + ": " + p.elapsed().String()
	if progress.TotalBytes > 0 {
		of := "of"
		if progress.Phase == "building" {
			of = "of about"
		}
		line += fmt.Sprintf(", %s %s %s", formatBytes(progress.Bytes), of, formatBytes(progress.TotalBytes))
	}
	switch {
	case p.terminal && progress.TotalBytes > 0:
		if changed {
			p.endLine()
		}
		fmt.Fprintf(p.out, "\r%s\x1b[K", line)
		p.inPlace = true
	case changed || (!p.terminal && p.now().Sub(p.lastLine) >= compactPipeInterval):
		p.endLine()
		fmt.Fprintln(p.out, line)
		p.lastLine = p.now()
	}
}

// Finish closes any in-place line and, when saving was paused, says whether
// it resumed. A failure that did not report "aborted" kept the write barrier
// up for startup recovery.
func (p *compactProgressPrinter) Finish(err error) {
	if err == nil {
		p.resumed()
		return
	}
	p.endLine()
	if !p.paused {
		return
	}
	if errors.Is(err, errCompactStreamLost) {
		fmt.Fprintln(p.out, "Saving may still be paused; restarting agentsview resumes it")
	} else {
		fmt.Fprintln(p.out, "Saving remains paused until agentsview restarts")
	}
	p.paused = false
}

func (p *compactProgressPrinter) resumed() {
	p.endLine()
	if p.paused {
		fmt.Fprintf(p.out, "Saving resumed at %s\n", p.elapsed())
		p.paused = false
	}
}

func (p *compactProgressPrinter) endLine() {
	if p.inPlace {
		fmt.Fprintln(p.out)
		p.inPlace = false
	}
}

func (p *compactProgressPrinter) elapsed() time.Duration {
	return p.now().Sub(p.started).Round(time.Second)
}

func compactPhaseLabel(phase string) string {
	switch phase {
	case "building":
		return "Writing compacted copy"
	case "verifying":
		return "Checking compacted copy"
	case "hashing":
		return "Computing checksum"
	case "backing-up":
		return "Backing up original"
	case "installing":
		return "Replacing archive"
	default:
		return phase
	}
}
