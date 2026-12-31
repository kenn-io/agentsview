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
	"go.kenn.io/agentsview/internal/cli"
	"go.kenn.io/agentsview/internal/cli/daemonctl"
	"go.kenn.io/agentsview/internal/cli/query"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db/rebuilddb"
	"go.kenn.io/agentsview/internal/storage"
)

func newDBCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "db",
		Short: "Maintain the local archive",
		Long: "Maintain the persistent local SQLite archive. " +
			"Keep the original archive when preparing a new image.",
		Example: "  agentsview db compact --help\n" +
			"  agentsview db migrate --help",
		GroupID: cli.GroupData,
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
	var options rebuilddb.CompactOptions
	var dryRun, yes bool
	cmd := &cobra.Command{
		Use:          "compact",
		Short:        "Reclaim free SQLite pages and truncate the WAL",
		SilenceUsage: true,
		Args:         cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			jsonOutput := cli.OutputFormat(cmd) == "json"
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
			if cfg.HostedRawMode() {
				return config.ErrHostedRawMode
			}
			if !yes {
				estimate, err := estimateDBCompact(ctx, cfg)
				if err != nil {
					return err
				}
				fmt.Fprintf(cmd.ErrOrStderr(),
					"Estimated reclaimable space: %s (database pages %s, WAL %s).\n",
					cli.FormatBytes(estimate.EstimatedReclaimBytes),
					cli.FormatBytes(estimate.FreeListBytes),
					cli.FormatBytes(estimate.WALBytes),
				)
				if !cli.Confirm(cmd.InOrStdin(), cmd.ErrOrStderr(), "Continue with staged archive compaction?") {
					fmt.Fprintln(cmd.ErrOrStderr(), "Aborted.")
					return nil
				}
			}
			printer := newCompactProgressPrinter(cmd.ErrOrStderr(), time.Now)
			options.Progress = printer.Print
			result, err := runDBCompact(ctx, cfg, options)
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
	cli.RegisterFormatFlags(cmd.Flags())
	return cmd
}

func estimateDBCompact(ctx context.Context, cfg config.Config) (rebuilddb.CompactEstimate, error) {
	database, err := daemonctl.OpenReadOnlyDB(ctx, cfg)
	if err != nil {
		return rebuilddb.CompactEstimate{}, fmt.Errorf("opening archive for compaction estimate: %w", err)
	}
	defer database.Close()
	estimate, err := database.EstimateCompact(ctx)
	if err != nil {
		return rebuilddb.CompactEstimate{}, fmt.Errorf("estimating archive compaction: %w", err)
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
	fmt.Fprintf(out, "  Database: %s\n", cli.FormatBytes(estimate.DatabaseBytes))
	fmt.Fprintf(out, "  WAL:      %s\n", cli.FormatBytes(estimate.WALBytes))
	fmt.Fprintf(out, "  SHM:      %s\n", cli.FormatBytes(estimate.SHMBytes))
	fmt.Fprintf(out, "  Free pages: %s\n", cli.FormatBytes(estimate.FreeListBytes))
	fmt.Fprintf(out, "  Estimated compacted DB: %s\n", cli.FormatBytes(estimate.EstimatedDatabaseBytes))
	fmt.Fprintf(out, "  Estimated reclaim: %s\n", cli.FormatBytes(estimate.EstimatedReclaimBytes))
	fmt.Fprintf(out, "  Peak extra space on one filesystem: %s\n", cli.FormatBytes(estimate.StagingRequiredBytes))
	if estimate.EstimatedReclaimBytes == 0 {
		fmt.Fprintln(out, "  Live tool-result content remains stored; compaction will not compress it.")
	}
	return nil
}

func runDBCompact(
	ctx context.Context, cfg config.Config, options rebuilddb.CompactOptions,
) (rebuilddb.CompactResult, error) {
	// Probe for an existing daemon without auto-starting one: a daemon booted
	// only for maintenance would still run its deferred startup sync at
	// archive scale and then stay resident. With no daemon, the command owns
	// the archive directly through the write lock.
	tr, err := daemonctl.DetectClientTransport(
		ctx, &cfg, daemonctl.BackgroundAutoStartReadyTimeout,
	)
	if err != nil {
		return rebuilddb.CompactResult{}, fmt.Errorf("resolving archive transport: %w", err)
	}
	delegate, err := decideCompactRoute(tr, options.StagingDir)
	if err != nil {
		return rebuilddb.CompactResult{}, err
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
func decideCompactRoute(tr daemonctl.Transport, stagingDir string) (delegate bool, err error) {
	if tr.Mode == daemonctl.TransportHTTP && !tr.ReadOnly {
		if stagingDir != "" {
			return false, errors.New("--staging-dir requires direct archive access; stop the daemon before using it")
		}
		return true, nil
	}
	if tr.Mode == daemonctl.TransportDirect && (tr.DirectReadOnly || tr.DirectIncompatible) {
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
	ctx context.Context, cfg config.Config, options rebuilddb.CompactOptions,
) (rebuilddb.CompactResult, error) {
	database, lock, err := daemonctl.OpenWriteDB(ctx, cfg)
	if err != nil {
		return rebuilddb.CompactResult{}, fmt.Errorf("opening archive for compaction: %w", err)
	}
	defer daemonctl.CloseWriteDB(database, lock)
	return database.Compact(ctx, options)
}

func requestDBCompact(
	ctx context.Context, tr daemonctl.Transport, authToken string, options rebuilddb.CompactOptions,
) (rebuilddb.CompactResult, error) {
	api, err := apiclient.NewHTTPClient(tr.URL, authToken, &http.Client{Timeout: 0})
	if err != nil {
		return rebuilddb.CompactResult{}, err
	}
	response, err := api.PostAPIV1DataCompactStreamWithResponse(ctx, &apiclient.PostAPIV1DataCompactRequestOptions{Body: &apiclient.DataCompactRequest{KeepBackup: new(options.KeepBackup)}})
	if response == nil {
		return rebuilddb.CompactResult{}, err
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
		return rebuilddb.CompactResult{}, fmt.Errorf("archive compaction: %s", api.Error)
	}
	if strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		if err != nil {
			return rebuilddb.CompactResult{}, err
		}
		result, err := query.ConsumeDaemonPushEvents[rebuilddb.CompactResult](response.Stream200, options.Progress)
		if incomplete, ok := errors.AsType[storage.PushNotStartedError](err); ok {
			return result, fmt.Errorf("lost the daemon's compaction stream, so the compaction outcome is unknown, including whether saving resumed; restart the daemon to finish or roll back an interrupted compaction: %w", incomplete.Err)
		}
		return result, err
	}
	if len(response.Body) == 0 {
		return rebuilddb.CompactResult{}, fmt.Errorf("decode archive compaction result: %w", io.ErrUnexpectedEOF)
	}
	var result rebuilddb.CompactResult
	if err := json.Unmarshal(response.Body, &result); err != nil {
		return rebuilddb.CompactResult{}, fmt.Errorf("decode archive compaction result: %w", err)
	}
	return result, nil
}

func writeDBCompactResult(out io.Writer, result rebuilddb.CompactResult, jsonOutput bool) error {
	if jsonOutput {
		return json.MarshalEncode(jsontext.NewEncoder(out), result)
	}
	fmt.Fprintln(out, "Archive compaction completed.")
	fmt.Fprintln(out, "Before:")
	fmt.Fprintf(out, "  Database: %s\n", cli.FormatBytes(result.Before.DatabaseBytes))
	fmt.Fprintf(out, "  WAL:      %s\n", cli.FormatBytes(result.Before.WALBytes))
	fmt.Fprintf(out, "  SHM:      %s\n", cli.FormatBytes(result.Before.SHMBytes))
	fmt.Fprintf(out, "  Free pages: %s\n", cli.FormatBytes(result.Before.FreeListBytes))
	fmt.Fprintln(out, "After:")
	fmt.Fprintf(out, "  Database: %s\n", cli.FormatBytes(result.After.DatabaseBytes))
	fmt.Fprintf(out, "  WAL:      %s\n", cli.FormatBytes(result.After.WALBytes))
	fmt.Fprintf(out, "  SHM:      %s\n", cli.FormatBytes(result.After.SHMBytes))
	fmt.Fprintf(out, "Reclaimed: %s\n", cli.FormatBytes(result.ReclaimedBytes))
	fmt.Fprintf(out, "Elapsed:   %dms\n", result.DurationMillis)
	if result.ReclaimedBytes <= 0 {
		fmt.Fprintln(out, "Live tool-result content remains stored; compaction does not compress or deduplicate it.")
	}
	if result.BackupPath != "" {
		fmt.Fprintf(out, "Backup:    %s\n", result.BackupPath)
	}
	return nil
}

// compactProgressPrinter renders direct and daemon progress events.
type compactProgressPrinter struct {
	out     io.Writer
	now     func() time.Time
	started time.Time
}

func newCompactProgressPrinter(out io.Writer, now func() time.Time) *compactProgressPrinter {
	return &compactProgressPrinter{out: out, now: now, started: now()}
}

func (p *compactProgressPrinter) Print(progress rebuilddb.CompactProgress) {
	line := fmt.Sprintf("[%s] %s", p.now().Sub(p.started).Round(time.Second), compactPhaseLabel(progress.Phase))
	if progress.TotalBytes > 0 {
		line += fmt.Sprintf(": %s of about %s", cli.FormatBytes(progress.Bytes), cli.FormatBytes(progress.TotalBytes))
	}
	fmt.Fprintln(p.out, line)
}

func compactPhaseLabel(phase string) string {
	switch phase {
	case "pruning":
		return "Removing deleted-message records"
	case "paused":
		return "Saving paused"
	case "building":
		return "Writing compacted copy"
	case "verifying":
		return "Hashing compacted copy"
	case "checking":
		return "Checking compacted copy integrity"
	case "staging":
		return "Preparing the replacement"
	case "resumed":
		return "Saving resumed"
	default:
		return phase
	}
}
