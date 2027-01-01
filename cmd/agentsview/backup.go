package main

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/kit/backup"

	"go.kenn.io/agentsview/internal/apiclient"
	"go.kenn.io/agentsview/internal/archivebackup"
	"go.kenn.io/agentsview/internal/cli"
	"go.kenn.io/agentsview/internal/cli/daemonctl"
	"go.kenn.io/agentsview/internal/cli/runtimestate"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/rebuilddb"
)

func newBackupCommand() *cobra.Command {
	command := &cobra.Command{
		Use:   "backup",
		Short: "Back up the archive while AgentsView runs, and restore it",
		Long: "Back up the session archive to a repository directory, and restore it.\n\n" +
			"Each backup after the first stores only the parts of the database that changed.\n" +
			"The repository is not encrypted, and it holds your full transcripts.",
		Example: "  agentsview backup create /media/backup/agentsview\n" +
			"  agentsview backup restore /media/backup/agentsview ~/agentsview-restored",
		GroupID: cli.GroupData,
		Args:    cobra.NoArgs,
	}
	command.AddCommand(newBackupCreateCommand(), newBackupListCommand(), newBackupVerifyCommand(),
		newBackupRestoreCommand(), newBackupForgetCommand())
	return command
}

type backupSnapshot struct {
	ID              string              `json:"id"`
	CreatedAt       string              `json:"created_at"`
	Stats           archivebackup.Stats `json:"stats"`
	DatabaseBytes   int64               `json:"database_bytes"`
	BytesAdded      int64               `json:"bytes_added"`
	DurationSeconds float64             `json:"duration_seconds"`
	// EarlierNeeded counts the snapshots just before this one that it builds on.
	EarlierNeeded int `json:"earlier_snapshots_needed"`
}

func describeSnapshot(m *backup.Manifest) (backupSnapshot, error) {
	stats, err := archivebackup.ParseStats(m)
	if err != nil {
		return backupSnapshot{}, fmt.Errorf("reading snapshot %s: %w", m.SnapshotID, err)
	}
	return backupSnapshot{
		ID: m.SnapshotID, CreatedAt: m.CreatedAt, Stats: stats,
		DatabaseBytes: int64(m.DB.PageCount) * int64(m.DB.PageSize),
		BytesAdded:    m.BytesAdded, DurationSeconds: m.DurationSeconds,
		EarlierNeeded: m.DB.MapChainDepth,
	}, nil
}

func newBackupCreateCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "create REPOSITORY",
		Short: "Add a snapshot of the archive to a repository",
		Long: "Add a snapshot of the archive to a repository, and create the repository on first use.\n\n" +
			"AgentsView can keep running. Saving and reading pause for a moment when the backup starts.\n" +
			"The snapshot leaves out config.toml, which holds credentials, and the search indexes, which AgentsView rebuilds.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			cfg, err := config.LoadReadOnlyFor(config.ScopeLocal)
			if err != nil {
				return fmt.Errorf("loading config: %w", err)
			}
			manifest, err := archivebackup.Create(ctx, args[0], archivebackup.CreateOptions{
				DataDir: cfg.DataDir, DBPath: cfg.DBPath, Progress: backupProgress(cmd.ErrOrStderr(), time.Now),
				Freeze: func(ctx context.Context) (func(), error) { return freezeArchive(ctx, cfg) },
			})
			if err != nil {
				return err
			}
			snapshot, err := describeSnapshot(manifest)
			if err != nil {
				return err
			}
			if cli.OutputFormat(cmd) == "json" {
				return cli.WriteJSONLine(cmd.OutOrStdout(), snapshot)
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "Created snapshot %s: %d sessions, %s added.\n",
				snapshot.ID, snapshot.Stats.Sessions, cli.FormatBytes(snapshot.BytesAdded))
			return err
		},
	}
	cli.RegisterFormatFlags(cmd.Flags())
	return cmd
}

func newBackupListCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use: "list REPOSITORY", Short: "List the snapshots in a repository", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			manifests, err := archivebackup.List(args[0])
			if err != nil {
				return err
			}
			snapshots := make([]backupSnapshot, len(manifests))
			for i, m := range manifests {
				if snapshots[i], err = describeSnapshot(m); err != nil {
					return err
				}
			}
			if cli.OutputFormat(cmd) == "json" {
				return cli.WriteJSONLine(cmd.OutOrStdout(), snapshots)
			}
			w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
			fmt.Fprintln(w, "SNAPSHOT\tCREATED\tSESSIONS\tDATABASE\tADDED")
			for _, s := range snapshots {
				fmt.Fprintf(w, "%s\t%s\t%d\t%s\t%s\n", s.ID, s.CreatedAt, s.Stats.Sessions,
					cli.FormatBytes(s.DatabaseBytes), cli.FormatBytes(s.BytesAdded))
			}
			return w.Flush()
		},
	}
	cli.RegisterFormatFlags(cmd.Flags())
	return cmd
}

func newBackupVerifyCommand() *cobra.Command {
	var snapshot string
	cmd := &cobra.Command{
		Use: "verify REPOSITORY", Short: "Read back and check every stored block of a snapshot", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			result, err := archivebackup.Verify(cmd.Context(), args[0], snapshot, backupProgress(cmd.ErrOrStderr(), time.Now))
			if err != nil {
				return err
			}
			for _, problem := range result.Problems {
				fmt.Fprintf(cmd.ErrOrStderr(), "%s: %s\n", problem.SnapshotID, problem.Detail)
			}
			if n := len(result.Problems); n > 0 {
				return fmt.Errorf("the backup is damaged: found %d problem(s)", n)
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "Snapshot %s is intact: read %s.\n",
				result.Snapshots[0], cli.FormatBytes(result.BytesRead))
			return err
		},
	}
	cmd.Flags().StringVar(&snapshot, "snapshot", "", "Snapshot ID (default: the latest)")
	return cmd
}

func newBackupRestoreCommand() *cobra.Command {
	var snapshot string
	var integrityCheck bool
	cmd := &cobra.Command{
		Use: "restore REPOSITORY DESTINATION", Short: "Restore a snapshot into a new data directory", Args: cobra.ExactArgs(2),
		Long: "Restore a snapshot into a new directory, and check it against the snapshot.\n\n" +
			"The result is a working data directory with the identity of the original. Stop the original\n" +
			"for good before you start AgentsView on the restored copy. Search is incomplete until\n" +
			"AgentsView has rebuilt its search indexes, which starts on its own.",
		RunE: func(cmd *cobra.Command, args []string) error {
			result, err := archivebackup.Restore(cmd.Context(), args[0], snapshot, args[1], integrityCheck, backupProgress(cmd.ErrOrStderr(), time.Now))
			if err != nil {
				return err
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "Restored snapshot %s to %s.\n", result.SnapshotID, args[1])
			return err
		},
	}
	cmd.Flags().StringVar(&snapshot, "snapshot", "", "Snapshot ID (default: the latest)")
	cmd.Flags().BoolVar(&integrityCheck, "integrity-check", false,
		"Also run SQLite's full integrity check (can take an hour or more on a large archive)")
	return cmd
}

func newBackupForgetCommand() *cobra.Command {
	return &cobra.Command{
		Use: "forget REPOSITORY [SNAPSHOT...]", Short: "Delete snapshots and free the storage only they used", Args: cobra.MinimumNArgs(1),
		Long: "Delete snapshots and free the storage only they used.\n\n" +
			"Without a snapshot, only free storage. Use that to finish an interrupted run.",
		RunE: func(cmd *cobra.Command, args []string) error {
			forgotten, result, err := archivebackup.Forget(cmd.Context(), args[0], args[1:], backupProgress(cmd.ErrOrStderr(), time.Now))
			if err != nil {
				return err
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "Deleted %d snapshot(s) and freed %s.\n",
				forgotten, cli.FormatBytes(max(0, result.BytesRemoved-result.BytesWritten)))
			return err
		},
	}
}

// backupProgress prints a line when a stage ends, and every 15 seconds in between.
func backupProgress(out io.Writer, now func() time.Time) func(backup.ProgressEvent) {
	started := now()
	last := started
	return func(event backup.ProgressEvent) {
		at := now()
		if event.Stage == backup.ProgressStageFreeze && !event.Final {
			fmt.Fprintln(out, "Waiting for AgentsView to pause saving")
			return
		}
		if !event.Final && at.Sub(last) < 15*time.Second {
			return
		}
		last = at
		line := fmt.Sprintf("[%s] %s", at.Sub(started).Round(time.Second), backupStageLabel(event.Stage))
		if event.BytesTotal > 0 {
			line += fmt.Sprintf(": %s of %s", cli.FormatBytes(event.BytesDone), cli.FormatBytes(event.BytesTotal))
		}
		fmt.Fprintln(out, line)
	}
}

func backupStageLabel(stage backup.ProgressStage) string {
	switch stage {
	case backup.ProgressStageFreeze:
		return "Fixed a consistent view of the archive"
	case backup.ProgressStageScan:
		return "Looking for changes"
	case backup.ProgressStagePack:
		return "Storing changes"
	case backup.ProgressStageAttachments, backup.ProgressStageExtras:
		return "Copying saved images"
	case backup.ProgressStageSeal:
		return "Finishing the snapshot"
	case backup.ProgressStageVerify:
		return "Checking stored blocks"
	case backup.ProgressStageRestoreDB:
		return "Writing the database"
	case backup.ProgressStageIntegrityCheck:
		return "Running SQLite's integrity check"
	case archivebackup.StageCompact:
		return "Removing the space of the search indexes"
	case backup.ProgressStageRestoreStats:
		return "Comparing session counts"
	default:
		return string(stage)
	}
}

// freezeArchive asks the running daemon to hold back writes. Without a daemon,
// it holds the write lock itself. The hold lasts until release runs.
func freezeArchive(ctx context.Context, cfg config.Config) (func(), error) {
	archiveOnly, err := db.ArchiveOnlyAt(ctx, cfg.DBPath)
	if err != nil {
		return nil, err
	}
	if archiveOnly {
		return nil, errors.New("this archive also holds original session files; use agentsview archive backup")
	}
	// Do not start a daemon only for a backup; it would also sync and stay.
	tr, err := daemonctl.DetectClientTransport(ctx, &cfg, daemonctl.BackgroundAutoStartReadyTimeout)
	if err != nil {
		return nil, fmt.Errorf("resolving archive transport: %w", err)
	}
	if tr.Mode == daemonctl.TransportHTTP && !tr.ReadOnly {
		return freezeDaemonArchive(ctx, tr, cfg.AuthToken)
	}
	if tr.Mode == daemonctl.TransportDirect && (tr.DirectReadOnly || tr.DirectIncompatible) {
		return nil, fmt.Errorf("cannot back up the archive: %s", tr.DirectReason)
	}
	lock, err := runtimestate.AcquireWriteOwnerLock(ctx, runtimestate.WriteLockDataDir(cfg))
	if err != nil {
		return nil, err
	}
	release := func() { _ = lock.Close() }
	pending, err := rebuilddb.CompactRecoveryPending(cfg.DBPath)
	if err == nil && pending {
		err = db.ErrCompactionUnfinished
	}
	if err != nil {
		release()
		return nil, err
	}
	return release, nil
}

func freezeDaemonArchive(ctx context.Context, tr daemonctl.Transport, authToken string) (func(), error) {
	api, err := apiclient.NewHTTPClient(tr.URL, authToken, &http.Client{Timeout: 0})
	if err != nil {
		return nil, err
	}
	// The daemon holds the freeze for as long as this request stays open.
	ctx, cancel := context.WithCancel(ctx)
	response, err := api.PostAPIV1DataBackupFreezeStreamWithResponse(ctx)
	if err != nil {
		cancel()
		var refusal apiclient.APIErrorResponse
		if response != nil && json.Unmarshal(response.Body, &refusal) == nil && refusal.ErrorData != "" {
			err = errors.New(refusal.ErrorData)
		}
		return nil, fmt.Errorf("pausing the running AgentsView: %w", err)
	}
	stream := response.Stream200
	release := func() {
		cancel()
		_ = stream.Close()
	}
	for stream.Next() {
		event := stream.Event()
		switch event.Type {
		case "frozen":
			return release, nil
		case "error":
			release()
			var failure apiclient.APIErrorResponse
			if err := json.Unmarshal(event.Data, &failure); err != nil || failure.ErrorData == "" {
				return nil, fmt.Errorf("pausing the running AgentsView: %s", event.Data)
			}
			return nil, fmt.Errorf("pausing the running AgentsView: %s", failure.ErrorData)
		}
	}
	err = stream.Err()
	release()
	return nil, fmt.Errorf("the running AgentsView closed the connection before the backup started: %w", errors.Join(io.ErrUnexpectedEOF, err))
}
