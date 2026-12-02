package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/spf13/cobra"

	"go.kenn.io/agentsview/internal/apiclient"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/sync"
)

const maxReportingDigestDays = 31

type exportReportingDeps struct {
	now          func() time.Time
	openDatabase func(*cobra.Command) (*db.DB, func(), error)
}

func defaultExportReportingDeps() exportReportingDeps {
	return exportReportingDeps{
		now:          time.Now,
		openDatabase: openReportingExportDB,
	}
}

func newExportHourCommand(deps exportReportingDeps) *cobra.Command {
	var profile *SyncConfig
	var schemaVersion *int
	var projectKeys *[]string
	var bucket *string
	var byMachine *bool
	command := &cobra.Command{
		Use:          "hour YYYY-MM-DD-HH",
		Short:        "Export one closed UTC reporting hour",
		Args:         cobra.ExactArgs(1),
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			defer startSyncProfile(*profile)()
			if err := validateReportingSchemaVersion(*schemaVersion); err != nil {
				return err
			}
			if err := export.ValidateReportingProjectScope(*schemaVersion, *projectKeys); err != nil {
				return err
			}
			if _, err := export.ParseReportingBucket(*schemaVersion, *bucket); err != nil {
				return err
			}
			now := deps.now()
			hourStart, err := export.ParseReportingHourKey(args[0], now)
			if err != nil {
				return err
			}
			database, cleanup, err := deps.openDatabase(cmd)
			if err != nil {
				return err
			}
			defer cleanup()
			day, err := database.ExportReportingDay(
				cmd.Context(),
				db.ReportingExportOptions{
					Date:          hourStart.Truncate(24 * time.Hour),
					Now:           now,
					SchemaVersion: *schemaVersion,
					ProjectKeys:   *projectKeys,
					Bucket:        *bucket,
					ByMachine:     *byMachine,
				},
			)
			if err != nil {
				return err
			}
			index := hourStart.Hour()
			if index >= len(day.Hours) ||
				day.Hours[index].Period != args[0] {
				return fmt.Errorf("reporting hour %q is unavailable", args[0])
			}
			return writeCanonicalReportingDocument(
				cmd, day.Hours[index], database,
			)
		},
	}
	profile = bindExportProfile(command)
	schemaVersion = bindReportingSchemaVersion(command)
	projectKeys = bindReportingProjectKeys(command)
	bucket = bindReportingBucket(command)
	byMachine = command.Flags().Bool("by-machine", false, "Include snapshots by originating machine (schemas 5 through 8)")
	return command
}

func newExportDayCommand(deps exportReportingDeps) *cobra.Command {
	var profile *SyncConfig
	var schemaVersion *int
	var projectKeys *[]string
	var bucket *string
	var byMachine *bool
	command := &cobra.Command{
		Use:          "day YYYY-MM-DD",
		Short:        "Export all closed UTC reporting hours for a date",
		Args:         cobra.ExactArgs(1),
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			defer startSyncProfile(*profile)()
			if err := validateReportingSchemaVersion(*schemaVersion); err != nil {
				return err
			}
			if err := export.ValidateReportingProjectScope(*schemaVersion, *projectKeys); err != nil {
				return err
			}
			if _, err := export.ParseReportingBucket(*schemaVersion, *bucket); err != nil {
				return err
			}
			date, err := export.ParseReportingDate(args[0])
			if err != nil {
				return err
			}
			database, cleanup, err := deps.openDatabase(cmd)
			if err != nil {
				return err
			}
			defer cleanup()
			day, err := database.ExportReportingDay(
				cmd.Context(),
				db.ReportingExportOptions{
					Date: date, Now: deps.now(), SchemaVersion: *schemaVersion,
					ProjectKeys: *projectKeys, Bucket: *bucket, ByMachine: *byMachine,
				},
			)
			if err != nil {
				return err
			}
			return writeCanonicalReportingDocument(cmd, day, database)
		},
	}
	profile = bindExportProfile(command)
	schemaVersion = bindReportingSchemaVersion(command)
	projectKeys = bindReportingProjectKeys(command)
	bucket = bindReportingBucket(command)
	byMachine = command.Flags().Bool("by-machine", false, "Include snapshots by originating machine (schemas 5 through 8)")
	return command
}

func newExportDigestCommand(deps exportReportingDeps) *cobra.Command {
	var profile *SyncConfig
	var fromValue string
	var toValue string
	var schemaVersion *int
	var projectKeys *[]string
	var bucket *string
	var byMachine *bool
	command := &cobra.Command{
		Use:          "digest --from YYYY-MM-DD --to YYYY-MM-DD",
		Short:        "Export reporting digests for a UTC date range",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			defer startSyncProfile(*profile)()
			if err := validateReportingSchemaVersion(*schemaVersion); err != nil {
				return err
			}
			if err := export.ValidateReportingProjectScope(*schemaVersion, *projectKeys); err != nil {
				return err
			}
			duration, err := export.ParseReportingBucket(*schemaVersion, *bucket)
			if err != nil {
				return err
			}
			if fromValue == "" || toValue == "" {
				return errors.New("--from and --to are required")
			}
			from, err := export.ParseReportingDate(fromValue)
			if err != nil {
				return fmt.Errorf("invalid --from: %w", err)
			}
			to, err := export.ParseReportingDate(toValue)
			if err != nil {
				return fmt.Errorf("invalid --to: %w", err)
			}
			if from.After(to) {
				return errors.New("--from must not be after --to")
			}
			dayCount := int(to.Sub(from)/(24*time.Hour)) + 1
			if dayCount > maxReportingDigestDays {
				return fmt.Errorf(
					"digest range contains %d dates; maximum is %d",
					dayCount,
					maxReportingDigestDays,
				)
			}

			database, cleanup, err := deps.openDatabase(cmd)
			if err != nil {
				return err
			}
			defer cleanup()
			now := deps.now()
			days, err := database.ExportReportingDigest(
				cmd.Context(),
				db.ReportingDigestExportOptions{
					From: from, To: to, Now: now, SchemaVersion: *schemaVersion,
					ProjectKeys: *projectKeys, Bucket: *bucket, ByMachine: *byMachine,
				},
			)
			if err != nil {
				return err
			}
			digest := export.ReportingDigest{
				SchemaVersion: *schemaVersion,
				From:          fromValue,
				To:            toValue,
				Days:          days,
			}
			if export.IsJointReportingSchema(*schemaVersion) {
				digest.BucketSeconds = int(duration / time.Second)
			}
			return writeCanonicalReportingDocument(cmd, digest, database)
		},
	}
	profile = bindExportProfile(command)
	schemaVersion = bindReportingSchemaVersion(command)
	projectKeys = bindReportingProjectKeys(command)
	bucket = bindReportingBucket(command)
	byMachine = command.Flags().Bool("by-machine", false, "Include snapshots by originating machine (schemas 5 through 8)")
	command.Flags().StringVar(
		&fromValue, "from", "", "First UTC date (YYYY-MM-DD)",
	)
	command.Flags().StringVar(
		&toValue, "to", "", "Last UTC date (YYYY-MM-DD)",
	)
	return command
}

func bindReportingSchemaVersion(command *cobra.Command) *int {
	version := new(int)
	command.Flags().IntVar(
		version,
		"schema-version",
		export.ReportingSchemaVersion,
		fmt.Sprintf("Reporting export schema version (%d, %d, %d, %d, or %d)", export.ReportingSchemaVersion, export.ReportingJointSchemaVersion, export.ReportingAccountSchemaVersion, export.ReportingCursorSchemaVersion, export.ReportingTouchSchemaVersion),
	)
	return version
}

func bindReportingProjectKeys(command *cobra.Command) *[]string {
	keys := new([]string)
	command.Flags().StringArrayVar(keys, "project-key", nil,
		"Limit the complete export to an archive project key (repeatable; schemas 5 through 8)")
	return keys
}

func bindReportingBucket(command *cobra.Command) *string {
	bucket := new(string)
	command.Flags().StringVar(bucket, "bucket", "",
		"Bucket duration: whole-minute divisor of one hour (schemas 5 and 6; default 5m)")
	return bucket
}

func validateReportingSchemaVersion(version int) error {
	if !export.IsSupportedReportingSchemaVersion(version) {
		return fmt.Errorf("unsupported reporting schema version %d", version)
	}
	return nil
}

func openReportingExportDB(
	cmd *cobra.Command,
) (*db.DB, func(), error) {
	appConfig, err := config.LoadPFlagsFor(cmd.Flags(), config.ScopeLocal)
	if err != nil {
		return nil, func() {}, fmt.Errorf("loading config: %w", err)
	}
	if err := syncReportingArchive(cmd.Context(), appConfig); err != nil {
		return nil, func() {}, err
	}
	database, err := openExportReadOnlyDB(cmd.Context(), appConfig)
	if err != nil {
		return nil, func() {}, err
	}
	applyEmptyCatalogPricing(database, appConfig.CustomModelPricing)
	database.SetReportingMachine(appConfig.ReportingMachineID)
	return database, func() {
		_ = database.Close()
	}, nil
}

// syncReportingArchive asks a running daemon for one complete pass over the
// local session sources and attached archives before an export reads the archive.
// Waiting for a starting daemon and the pass share one budget.
func syncReportingArchive(ctx context.Context, cfg config.Config) error {
	ctx, cancel := context.WithTimeout(ctx, ingestionWaitBudget)
	defer cancel()
	if !IsLocalDaemonActive(ctx, cfg.DataDir, cfg.AuthToken) {
		return nil
	}
	rt := FindWritableDaemonRuntime(ctx, cfg.DataDir, cfg.AuthToken)
	if rt == nil && WaitForDaemonStartupContext(ctx, cfg.DataDir, ingestionWaitBudget, cfg.AuthToken) {
		rt = FindWritableDaemonRuntime(ctx, cfg.DataDir, cfg.AuthToken)
	}
	if rt == nil {
		incompatible, err := findIncompatibleWritableDaemonRuntime(ctx, cfg.DataDir, cfg.AuthToken)
		if err != nil {
			if daemonRuntimeAhead(incompatible) {
				return errors.New(staleClientUpgradeHint())
			}
			if incompatible != nil && incompatible.API == daemonAPIVersion {
				err = fmt.Errorf("%w; restart the daemon after upgrading AgentsView", err)
			}
			return cliUnavailableError(fmt.Errorf("local archive %s is not current: %w", cfg.DBPath, err), "restart the daemon")
		}
		return cliUnavailableError(fmt.Errorf("local archive %s is not current: the daemon is unavailable", cfg.DBPath), "retry the export shortly")
	}
	if rt.NoSync {
		return nil
	}
	stats, err := runDaemonSync(ctx, transportFromRuntime(rt), cfg.AuthToken, false, false, nil)
	if err == nil {
		err = reportingSyncComplete(ctx, cfg, stats)
	}
	if err != nil {
		return cliUnavailableError(fmt.Errorf("local archive %s is not current: %w", cfg.DBPath, err), "retry the export shortly")
	}
	return nil
}

// reportingSyncComplete rejects a pass that failed or that skipped a source whose
// failed parse is cached, since the archive lacks that source's sessions.
func reportingSyncComplete(ctx context.Context, cfg config.Config, stats sync.SyncStats) error {
	if !stats.ProcessingComplete() {
		return errors.New("daemon source sync did not finish successfully")
	}
	database, err := openExportReadOnlyDB(ctx, cfg)
	if err != nil {
		return err
	}
	defer database.Close()
	failures, err := database.LoadSourceFailures(ctx)
	if err == nil && len(failures) > 0 {
		err = fmt.Errorf("%d source files failed to parse and were skipped", len(failures))
	}
	return err
}

func writeCanonicalReportingDocument(
	cmd *cobra.Command, document any, database *db.DB,
) error {
	canonical, err := export.MarshalCanonical(document)
	if err != nil {
		return fmt.Errorf("marshal reporting export: %w", err)
	}
	canonical = append(canonical, '\n')
	if _, err := cmd.OutOrStdout().Write(canonical); err != nil {
		return fmt.Errorf("write reporting export: %w", err)
	}
	if database.NeedsResync() {
		fmt.Fprintln(cmd.ErrOrStderr(), apiclient.ArchiveStaleWarning)
	}
	return nil
}
