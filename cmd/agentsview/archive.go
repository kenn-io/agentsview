package main

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"
	"go.kenn.io/agentsview/internal/buildinfo"
	"go.kenn.io/agentsview/internal/cli"
	"go.kenn.io/agentsview/internal/cli/runtimestate"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/rawarchive"
)

func newArchiveCommand() *cobra.Command {
	command := &cobra.Command{Use: "archive", Short: "Retain original session files, reparse them, and move a complete archive", GroupID: cli.GroupData}
	command.Long = "Retain and verify original provider sources so they can be reparsed or moved with their archive identities."
	command.Example = "  agentsview archive sources\n" +
		"  agentsview archive verify --help"
	copyCmd := &cobra.Command{Use: "copy DESTINATION", Short: "Copy a stopped archive into a new directory", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		cfg, err := config.LoadReadOnlyFor(config.ScopeLocal)
		if err != nil {
			return err
		}
		if err := rejectLiveWritableDaemonBeforeDirectWrite(cmd.Context(), cfg); err != nil {
			return err
		}
		lock, err := runtimestate.AcquireWriteOwnerLock(cmd.Context(), runtimestate.WriteLockDataDir(cfg))
		if err != nil {
			return err
		}
		defer lock.Close()
		if cfg.HostedRawMode() {
			if err := requireNoPendingCompaction(cfg.DBPath); err != nil {
				return err
			}
		} else if err := db.RecoverCompactManifest(cfg.DBPath); err != nil {
			return err
		}
		err = rawarchive.Copy(cmd.Context(), rawarchive.CopyOptions{
			DataDir: cfg.DataDir, Destination: args[0], CustomModelPricing: cfg.CustomModelPricing,
			Settings: rawarchive.RecoverySettings{ArchiveContent: cfg.ArchiveContent, ToolResultImages: cfg.ToolResultImages, LocalMachineName: cfg.LocalMachineName, ResultContentBlockedCategories: &cfg.ResultContentBlockedCategories},
		})
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(cmd.OutOrStdout(), args[0])
		return err
	}}
	copyCmd.Long = `Create a throwaway preview copy of a stopped archive.

The copy stays archive-only, with sync and publication permanently disabled, and omits the raw archive vault and external bindings. To keep raw sources, use archive backup.`
	var captureRoots []string
	var identityFrom string
	var writersStopped bool
	captureCmd := &cobra.Command{Use: "capture DESTINATION", Short: "Copy source files and consistent databases into a new portable capture", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		cfg, err := config.LoadReadOnlyFor(config.ScopeLocal)
		if err != nil {
			return err
		}
		var roots []rawarchive.RootSpec
		for _, value := range captureRoots {
			provider, path, ok := strings.Cut(value, "=")
			if !ok || path == "" {
				return errors.New("--root requires PROVIDER=PATH")
			}
			roots = append(roots, rawarchive.RootSpec{Provider: provider, Path: path})
		}
		report, err := rawarchive.Capture(cmd.Context(), rawarchive.CaptureOptions{
			Destination: args[0], DataDir: cfg.DataDir, Roots: roots, IdentityFrom: identityFrom,
			WritersStopped: writersStopped, ReaderBuild: buildinfo.Version, Progress: archiveProgress(cmd),
			Settings: rawarchive.RecoverySettings{ArchiveContent: cfg.ArchiveContent, ToolResultImages: cfg.ToolResultImages, LocalMachineName: cfg.LocalMachineName, ResultContentBlockedCategories: &cfg.ResultContentBlockedCategories},
		})
		if err != nil {
			return err
		}
		return writeArchiveJSON(cmd.OutOrStdout(), report)
	}}
	captureCmd.Flags().StringArrayVar(&captureRoots, "root", nil, "Source root: claude=PATH, codex=PATH or files=PATH (repeatable, required)")
	captureCmd.Flags().StringVar(&identityFrom, "identity-from", "", "Previous capture.json whose generated identities should be reused")
	captureCmd.Flags().BoolVar(&writersStopped, "writers-stopped", false, "Record that the operator stopped source writers before capture")
	var specPath string
	var seed bool
	importCmd := &cobra.Command{Use: "import", Short: "Import a generated capture.json with its recorded device and root identities", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		if specPath == "" {
			return errors.New("--spec is required")
		}
		if seed {
			return seedArchiveImport(cmd, specPath)
		}
		spec, err := rawarchive.LoadImportSpec(cmd.Context(), specPath)
		if err != nil {
			return err
		}
		return withRawArchive(cmd, func(a *rawarchive.Archive) error {
			report, err := a.Import(cmd.Context(), spec)
			if printErr := writeArchiveJSON(cmd.OutOrStdout(), report); printErr != nil {
				return errors.Join(err, printErr)
			}
			if err == nil && len(report.Gaps) > 0 {
				return errors.New("capture retained with provider coverage gaps; see report")
			}
			return err
		})
	}}
	importCmd.Flags().StringVar(&specPath, "spec", "", "Path to the generated capture.json (required)")
	importCmd.Flags().BoolVar(&seed, "seed", false, "Preserve the captured database and identity in a new data directory")
	var all bool
	var ids []string
	var budget int64
	reparseCmd := &cobra.Command{Use: "reparse", Short: "Reparse selected accepted sources and publish the complete batch atomically", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		cfg, err := config.LoadReadOnlyFor(config.ScopeLocal)
		if err != nil {
			return err
		}
		return withRawArchive(cmd, func(a *rawarchive.Archive) error {
			report, err := a.Reparse(cmd.Context(), rawarchive.ReparseOptions{
				All: all, ManifestIDs: ids, ScratchBytes: budget,
				BlockedResultCategories: cfg.ResultContentBlockedCategories,
			})
			return errors.Join(err, writeArchiveJSON(cmd.OutOrStdout(), report))
		})
	}}
	reparseCmd.Flags().BoolVar(&all, "all", false, "Reparse all current accepted sources explicitly")
	reparseCmd.Flags().StringSliceVar(&ids, "manifest", nil, "Accepted manifest IDs to reparse")
	reparseCmd.Flags().Int64Var(&budget, "scratch-bytes", 16<<30, "Maximum materialized bytes per source; SQLite batch copy needs additional disk space")
	verifyCmd := &cobra.Command{Use: "verify", Short: "Read and verify every retained object and accepted manifest", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		return withRawArchive(cmd, func(a *rawarchive.Archive) error {
			report, err := a.Verify(cmd.Context())
			return errors.Join(err, writeArchiveJSON(cmd.OutOrStdout(), report))
		})
	}}
	sourcesCmd := &cobra.Command{Use: "sources", Short: "List accepted generations and parse status", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		cfg, err := config.LoadReadOnlyFor(config.ScopeLocal)
		if err != nil {
			return err
		}
		// Source acceptance does not depend on the normalized parser version.
		var database *db.DB
		if cfg.HostedRawMode() {
			database, err = openReadOnlyDB(cmd.Context(), cfg)
		} else {
			cli.ApplyClassifierConfig(cfg)
			database, err = db.OpenReadOnly(cmd.Context(), cfg.DBPath)
		}
		if err != nil {
			return err
		}
		defer database.Close()
		after := ""
		for {
			page, err := database.ListRawArchiveSources(cmd.Context(), after, 128)
			if err != nil {
				return err
			}
			for _, source := range page {
				if err := writeArchiveJSON(cmd.OutOrStdout(), source); err != nil {
					return err
				}
				after = source.ManifestID
			}
			if len(page) < 128 {
				return nil
			}
		}
	}}
	backupCmd := &cobra.Command{Use: "backup REPOSITORY", Short: "Back up the stopped archive to a Docbank repository", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		cfg, err := config.LoadReadOnlyFor(config.ScopeLocal)
		if err != nil {
			return err
		}
		return withRawArchive(cmd, func(a *rawarchive.Archive) error {
			report, err := a.Backup(cmd.Context(), args[0], rawarchive.RecoverySettings{
				ArchiveContent: cfg.ArchiveContent, ToolResultImages: cfg.ToolResultImages, LocalMachineName: cfg.LocalMachineName,
				ResultContentBlockedCategories: &cfg.ResultContentBlockedCategories,
			}, buildinfo.Version)
			return errors.Join(err, writeArchiveJSON(cmd.OutOrStdout(), report))
		})
	}}
	var restoreSnapshot string
	restoreCmd := &cobra.Command{Use: "restore REPOSITORY DESTINATION", Short: "Restore a selected snapshot into a new directory", Args: cobra.ExactArgs(2), RunE: func(cmd *cobra.Command, args []string) error {
		report, err := rawarchive.Restore(cmd.Context(), args[0], restoreSnapshot, args[1], archiveProgress(cmd))
		return errors.Join(err, writeArchiveJSON(cmd.OutOrStdout(), report))
	}}
	restoreCmd.Flags().StringVar(&restoreSnapshot, "snapshot", "", "Snapshot ID from the backup report (required)")
	var verifyRepository, verifySnapshot string
	verifyCmd.Flags().StringVar(&verifyRepository, "repository", "", "Verify a backup repository instead of the local archive")
	verifyCmd.Flags().StringVar(&verifySnapshot, "snapshot", "", "Snapshot ID to verify in the backup repository (required with --repository)")
	verifyLocal := verifyCmd.RunE
	verifyCmd.RunE = func(cmd *cobra.Command, args []string) error {
		if verifyRepository == "" {
			if verifySnapshot != "" {
				return errors.New("--snapshot requires --repository")
			}
			return verifyLocal(cmd, args)
		}
		report, err := rawarchive.VerifyRecovery(cmd.Context(), verifyRepository, verifySnapshot)
		problems := make([]archiveBackupVerifyProblem, len(report.Problems))
		for i, problem := range report.Problems {
			problems[i] = archiveBackupVerifyProblem(problem)
		}
		return errors.Join(err, writeArchiveJSON(cmd.OutOrStdout(), archiveBackupVerifyReport{
			Snapshots: report.Snapshots, BlobsChecked: report.BlobsChecked, BytesRead: report.BytesRead, Problems: problems,
		}))
	}
	var extractCapture string
	extractCmd := &cobra.Command{Use: "extract DESTINATION", Short: "Recover retained native files", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		return withRawArchive(cmd, func(a *rawarchive.Archive) error {
			report, err := a.Extract(cmd.Context(), args[0], extractCapture)
			return errors.Join(err, writeArchiveJSON(cmd.OutOrStdout(), report))
		})
	}}
	extractCmd.Flags().StringVar(&extractCapture, "capture", "", "Capture ID to recover as a portable capture directory")
	command.AddCommand(copyCmd, captureCmd, importCmd, reparseCmd, verifyCmd, sourcesCmd, backupCmd, restoreCmd, extractCmd)
	return command
}

type archiveBackupVerifyProblem struct {
	SnapshotID string `json:"snapshot_id"`
	Detail     string `json:"detail"`
}

type archiveBackupVerifyReport struct {
	Snapshots    []string                     `json:"snapshots"`
	BlobsChecked int64                        `json:"blobs_checked"`
	BytesRead    int64                        `json:"bytes_read"`
	Problems     []archiveBackupVerifyProblem `json:"problems"`
}

func archiveProgress(cmd *cobra.Command) func(string) {
	return func(message string) { fmt.Fprintln(cmd.ErrOrStderr(), message) }
}

func writeArchiveJSON(w io.Writer, value any) error {
	if err := json.MarshalWrite(w, value); err != nil {
		return err
	}
	_, err := fmt.Fprintln(w)
	return err
}

func withRawArchive(cmd *cobra.Command, run func(*rawarchive.Archive) error) (retErr error) {
	cfg, err := config.LoadReadOnlyFor(config.ScopeLocal)
	if err != nil {
		return err
	}
	archiveOnly, err := archiveModeAfterRecovery(cmd.Context(), cfg)
	if err != nil {
		return err
	}
	if !archiveOnly {
		return rawarchive.ErrArchiveOnlyRequired
	}
	database, lock, err := openWriteDBWith(cmd.Context(), cfg, func(ctx context.Context, cfg config.Config) (*db.DB, error) {
		archiveOnly, err := db.ArchiveOnlyAt(ctx, cfg.DBPath)
		if err != nil {
			return nil, err
		}
		if !archiveOnly {
			return nil, rawarchive.ErrArchiveOnlyRequired
		}
		return openDB(ctx, cfg)
	})
	if err != nil {
		return err
	}
	defer closeWriteDB(database, lock)
	archive, err := rawarchive.Open(cmd.Context(), database, cfg.DataDir, archiveProgress(cmd))
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, archive.Close()) }()
	return run(archive)
}

// seedArchiveImport publishes a new archive at the configured data directory,
// which hosted raw mode forbids, so it refuses before staging anything.
func seedArchiveImport(cmd *cobra.Command, specPath string) error {
	cfg, err := config.LoadReadOnlyFor(config.ScopeLocal)
	if err != nil {
		return err
	}
	if cfg.HostedRawMode() {
		return config.ErrHostedRawMode
	}
	report, err := rawarchive.Seed(cmd.Context(), specPath, cfg.DataDir, archiveProgress(cmd))
	return errors.Join(err, writeArchiveJSON(cmd.OutOrStdout(), report))
}

func archiveModeAfterRecovery(ctx context.Context, cfg config.Config) (bool, error) {
	if cfg.HostedRawMode() {
		if err := requireNoPendingCompaction(cfg.DBPath); err != nil {
			return false, err
		}
		return db.ArchiveOnlyAt(ctx, cfg.DBPath)
	}
	pending, err := db.CompactRecoveryPending(cfg.DBPath)
	if err != nil {
		return false, err
	}
	if pending {
		lock, err := runtimestate.AcquireWriteOwnerLock(ctx, runtimestate.WriteLockDataDir(cfg))
		if err != nil {
			return false, err
		}
		defer lock.Close()
		if err := db.RecoverCompactManifest(cfg.DBPath); err != nil {
			return false, err
		}
		return db.ArchiveOnlyAt(ctx, cfg.DBPath)
	}
	return db.ArchiveOnlyAt(ctx, cfg.DBPath)
}
