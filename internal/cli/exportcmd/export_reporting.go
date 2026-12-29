package exportcmd

import (
	"errors"
	"fmt"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/agentsview/internal/apiclient"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/cli"
	"go.kenn.io/agentsview/internal/cli/daemonctl"
	"go.kenn.io/agentsview/internal/cli/syncutil"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db/exportdb"
	"go.kenn.io/agentsview/internal/export"
)

const maxReportingDigestDays = 31

type exportReportingDeps struct {
	now          func() time.Time
	openDatabase func(*cobra.Command) (*archivedb.DB, func(), error)
}

func defaultExportReportingDeps() exportReportingDeps {
	return exportReportingDeps{
		now:          time.Now,
		openDatabase: openReportingExportDB,
	}
}

type reportingExportFlags struct {
	profile       *syncutil.Config
	schemaVersion int
	projectKeys   []string
	bucket        string
	byMachine     bool
	startFolders  []string
}

func bindReportingExportFlags(command *cobra.Command) *reportingExportFlags {
	flags := &reportingExportFlags{
		profile: bindExportProfile(command),
	}
	command.Flags().StringArrayVar(&flags.startFolders, "mark-start-folder", nil, "mark projects whose work all started in this folder (repeatable)")
	command.Flags().IntVar(
		&flags.schemaVersion,
		"schema-version",
		export.ReportingSchemaVersion,
		fmt.Sprintf("Reporting export schema version (%d, %d, %d, %d, %d, %d, or %d)", export.ReportingSchemaVersion, export.ReportingJointSchemaVersion, export.ReportingAccountSchemaVersion, export.ReportingCursorSchemaVersion, export.ReportingTouchSchemaVersion, export.ReportingStartFolderSchemaVersion, export.ReportingSessionSchemaVersion),
	)
	command.Flags().StringArrayVar(&flags.projectKeys, "project-key", nil,
		"Limit the complete export to an archive project key (repeatable; schemas 5 through 10)")
	command.Flags().StringVar(&flags.bucket, "bucket", "",
		"Bucket duration: whole-minute divisor of one hour (schemas 5 and 6; default 5m)")
	command.Flags().BoolVar(&flags.byMachine, "by-machine", false,
		"Include snapshots by originating machine (schemas 5 through 10)")
	return flags
}

func (f *reportingExportFlags) validate() (time.Duration, error) {
	if !export.IsSupportedReportingSchemaVersion(f.schemaVersion) {
		return 0, fmt.Errorf("unsupported reporting schema version %d", f.schemaVersion)
	}
	if err := export.ValidateReportingProjectScope(f.schemaVersion, f.projectKeys); err != nil {
		return 0, err
	}
	if err := export.ValidateReportingStartFolders(f.schemaVersion, f.byMachine, f.startFolders); err != nil {
		return 0, err
	}
	return export.ParseReportingBucket(f.schemaVersion, f.bucket)
}

func newExportHourCommand(deps exportReportingDeps) *cobra.Command {
	var flags *reportingExportFlags
	command := &cobra.Command{
		Use:          "hour YYYY-MM-DD-HH",
		Short:        "Export one closed UTC reporting hour",
		Args:         cobra.ExactArgs(1),
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			defer syncutil.StartProfile(*flags.profile)()
			if _, err := flags.validate(); err != nil {
				return err
			}
			now := deps.now()
			hourStart, err := export.ParseReportingHourKey(args[0], now)
			if err != nil {
				return cli.ValidationError(err, "use a closed UTC hour as YYYY-MM-DD-HH")
			}
			database, cleanup, err := deps.openDatabase(cmd)
			if err != nil {
				return err
			}
			defer cleanup()
			day, err := database.ExportReportingDay(
				cmd.Context(),
				exportdb.ReportingExportOptions{
					Date:          hourStart.Truncate(24 * time.Hour),
					Now:           now,
					SchemaVersion: flags.schemaVersion,
					ProjectKeys:   flags.projectKeys,
					Bucket:        flags.bucket,
					ByMachine:     flags.byMachine,
					StartFolders:  flags.startFolders,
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
	flags = bindReportingExportFlags(command)
	return command
}

func newExportDayCommand(deps exportReportingDeps) *cobra.Command {
	var flags *reportingExportFlags
	command := &cobra.Command{
		Use:          "day YYYY-MM-DD",
		Short:        "Export all closed UTC reporting hours for a date",
		Args:         cobra.ExactArgs(1),
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			defer syncutil.StartProfile(*flags.profile)()
			if _, err := flags.validate(); err != nil {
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
				exportdb.ReportingExportOptions{
					Date: date, Now: deps.now(), SchemaVersion: flags.schemaVersion,
					ProjectKeys: flags.projectKeys, Bucket: flags.bucket, ByMachine: flags.byMachine,
					StartFolders: flags.startFolders,
				},
			)
			if err != nil {
				return err
			}
			return writeCanonicalReportingDocument(cmd, day, database)
		},
	}
	flags = bindReportingExportFlags(command)
	return command
}

func newExportDigestCommand(deps exportReportingDeps) *cobra.Command {
	var flags *reportingExportFlags
	var fromValue string
	var toValue string
	command := &cobra.Command{
		Use:          "digest --from YYYY-MM-DD --to YYYY-MM-DD",
		Short:        "Export reporting digests for a UTC date range",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			defer syncutil.StartProfile(*flags.profile)()
			duration, err := flags.validate()
			if err != nil {
				return err
			}
			if fromValue == "" || toValue == "" {
				return errors.New("--from and --to are required")
			}
			from, err := export.ParseReportingDate(fromValue)
			if err != nil {
				return cli.ValidationError(fmt.Errorf("invalid --from: %w", err), "use a valid UTC date as YYYY-MM-DD")
			}
			to, err := export.ParseReportingDate(toValue)
			if err != nil {
				return cli.ValidationError(fmt.Errorf("invalid --to: %w", err), "use a valid UTC date as YYYY-MM-DD")
			}
			if from.After(to) {
				return cli.ValidationError(errors.New("--from must not be after --to"), "")
			}
			dayCount := int(to.Sub(from)/(24*time.Hour)) + 1
			if dayCount > maxReportingDigestDays {
				return cli.ValidationError(fmt.Errorf(
					"digest range contains %d dates; maximum is %d",
					dayCount,
					maxReportingDigestDays,
				), "")
			}

			database, cleanup, err := deps.openDatabase(cmd)
			if err != nil {
				return err
			}
			defer cleanup()
			now := deps.now()
			days, err := database.ExportReportingDigest(
				cmd.Context(),
				exportdb.ReportingDigestExportOptions{
					From: from, To: to, Now: now, SchemaVersion: flags.schemaVersion,
					ProjectKeys: flags.projectKeys, Bucket: flags.bucket, ByMachine: flags.byMachine, StartFolders: flags.startFolders,
				},
			)
			if err != nil {
				return err
			}
			digest := export.ReportingDigest{
				SchemaVersion: flags.schemaVersion,
				From:          fromValue,
				To:            toValue,
				Days:          days,
			}
			if export.IsJointReportingSchema(flags.schemaVersion) {
				digest.BucketSeconds = int(duration / time.Second)
			}
			return writeCanonicalReportingDocument(cmd, digest, database)
		},
	}
	flags = bindReportingExportFlags(command)
	command.Flags().StringVar(
		&fromValue, "from", "", "First UTC date (YYYY-MM-DD)",
	)
	command.Flags().StringVar(
		&toValue, "to", "", "Last UTC date (YYYY-MM-DD)",
	)
	return command
}

func openReportingExportDB(
	cmd *cobra.Command,
) (*archivedb.DB, func(), error) {
	appConfig, err := config.LoadPFlagsFor(cmd.Flags(), config.ScopeLocal)
	if err != nil {
		return nil, func() {}, fmt.Errorf("loading config: %w", err)
	}
	database, err := OpenExportReadOnlyDB(cmd.Context(), appConfig)
	if err != nil {
		return nil, func() {}, err
	}
	daemonctl.ApplyEmptyCatalogPricing(database, appConfig.CustomModelPricing)
	database.SetReportingMachine(appConfig.ReportingMachineID)
	return database, func() {
		_ = database.Close()
	}, nil
}

func writeCanonicalReportingDocument(
	cmd *cobra.Command, document any, database *archivedb.DB,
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
