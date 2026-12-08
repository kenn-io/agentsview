package main

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"

	"github.com/spf13/cobra"

	"go.kenn.io/agentsview/internal/apiclient"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
)

func newExportStartFoldersCommand() *cobra.Command {
	var opts db.StartFolderExportOptions
	cmd := &cobra.Command{
		Use:   "start-folders",
		Short: "Export distinct local starting folders from the local archive",
		Long: "Export distinct local Claude Code and Codex starting folders with session counts " +
			"and latest activity timestamps from the local SQLite archive.",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runExportStartFolders(cmd, opts)
		},
	}

	flags := cmd.Flags()
	flags.StringVar(&opts.ActiveSince, "active-since", "",
		"Filter sessions active since RFC3339 timestamp")
	flags.BoolVar(&opts.IncludeOneShot, "include-one-shot", false,
		"Include one-shot sessions (excluded by default)")
	flags.BoolVar(&opts.IncludeAutomated, "include-automated", false,
		"Include automated sessions (excluded by default)")
	flags.BoolVar(&opts.IncludeChildren, "include-children", false,
		"Include subagent/child sessions")
	return cmd
}

func runExportStartFolders(cmd *cobra.Command, opts db.StartFolderExportOptions) error {
	ctx := cmd.Context()
	appCfg, err := config.LoadPFlagsFor(cmd.Flags(), config.ScopeLocal)
	if err != nil {
		return fmt.Errorf("loading config: %w", err)
	}
	database, err := openExportReadOnlyDB(ctx, appCfg)
	if err != nil {
		return err
	}
	defer func() { _ = database.Close() }()

	database.SetReportingMachine(appCfg.LocalSessionMachine())
	result, err := database.ExportStartFolders(ctx, opts)
	if err != nil {
		if errors.Is(err, db.ErrDatabaseIDMissing) {
			return fmt.Errorf(
				"database id missing; restart agentsview serve to initialize export metadata: %w",
				err,
			)
		}
		return err
	}

	if err := json.MarshalEncode(jsontext.NewEncoder(cmd.OutOrStdout()), result); err != nil {
		return err
	}
	if database.NeedsResync() {
		fmt.Fprintln(cmd.ErrOrStderr(), apiclient.ArchiveStaleWarning)
	}
	return nil
}
