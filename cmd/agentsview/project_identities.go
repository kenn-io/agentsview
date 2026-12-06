package main

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/spf13/cobra"
	"go.kenn.io/kit/atomicfile"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/remotesync"
)

func newProjectIdentitiesCommand() *cobra.Command {
	var out string
	cmd := &cobra.Command{
		Use:   "identities --out FILE",
		Short: "Export this machine's session repository identities",
		Long: "Write the repository identity this archive resolved for each of its own\n" +
			"sessions. Copy the file with this machine's session files and name it in\n" +
			"the receiving instance's session_sources identities setting, so copied\n" +
			"sessions keep their repositories. Reads the archive without changing it.",
		Example:      "agentsview project identities --out ~/session-export/identities.json",
		SilenceUsage: true,
		Args:         cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := config.LoadReadOnlyFor(config.ScopeLocal)
			if err != nil {
				return err
			}
			return exportProjectIdentities(cmd, cfg, out)
		},
	}
	cmd.Flags().StringVar(&out, "out", "", "File to write; replaced atomically")
	_ = cmd.MarkFlagRequired("out")
	return cmd
}

func exportProjectIdentities(cmd *cobra.Command, cfg config.Config, out string) error {
	snap, err := remotesync.ServeOriginMetadata(
		cmd.Context(), cfg, nil, remotesync.OriginMetadataRequest{},
	)
	if err != nil {
		return fmt.Errorf("reading project identities: %w", err)
	}
	if !snap.Available {
		return errors.New("this archive has no project identities to export")
	}
	file := db.ProjectIdentityFile{
		Version:    db.ProjectIdentityFileVersion,
		DatabaseID: snap.DatabaseID,
		Revision:   snap.Revision,
		Sessions:   snap.Sessions,
	}
	if file.Sessions == nil {
		file.Sessions = []db.RemoteOriginSessionIdentity{}
	}
	if err := writeProjectIdentityFile(out, file); err != nil {
		return err
	}
	_, err = fmt.Fprintf(cmd.OutOrStdout(), "Wrote %d session identities to %s\n", len(file.Sessions), out)
	return err
}

// writeProjectIdentityFile publishes file at path by rename, so a reader
// never sees a partial export.
func writeProjectIdentityFile(path string, file db.ProjectIdentityFile) error {
	data, err := json.Marshal(file)
	if err != nil {
		return fmt.Errorf("encoding identities file: %w", err)
	}
	if err := atomicfile.WriteFile(path, data, atomicfile.WithPrivate()); err != nil {
		return fmt.Errorf("writing identities file: %w", err)
	}
	return nil
}
