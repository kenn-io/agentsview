// ABOUTME: `pg vectors` command group — list and drop PostgreSQL semantic
// ABOUTME: search vector generations for maintenance and cleanup.
package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/kit/tui/termtext"

	"go.kenn.io/agentsview/internal/cli"
	"go.kenn.io/agentsview/internal/cli/vectors"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/postgres"
	"go.kenn.io/agentsview/internal/storage"
)

func newPGVectorsCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "vectors",
		Short: "Inspect and drop PostgreSQL vector generations",
		Long: "Inspect PostgreSQL embedding generations and explicitly remove a generation's stored vectors. " +
			"This operates on the configured PostgreSQL mirror; it is separate from building the local embedding index.",
		Example:      "  agentsview replica pg vectors list",
		SilenceUsage: true,
		Args:         cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return cmd.Help()
		},
	}
	cmd.AddCommand(newPGVectorsListCommand())
	cmd.AddCommand(newPGVectorsDropCommand())
	return cmd
}

func newPGVectorsListCommand() *cobra.Command {
	var targetName string
	cmd := &cobra.Command{
		Use:          "list",
		Short:        "List PostgreSQL vector generations",
		SilenceUsage: true,
		Args:         cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := runPGVectorsList(cmd.Context(), cmd.OutOrStdout(), targetName); err != nil {
				return fmt.Errorf("pg vectors list: %w", err)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&targetName, "target", "",
		"PG target name (default: the default configured target)")
	return cmd
}

func newPGVectorsDropCommand() *cobra.Command {
	var targetName string
	var yes bool
	cmd := &cobra.Command{
		Use:          "drop <id>",
		Short:        "Drop a PostgreSQL vector generation and its embeddings",
		SilenceUsage: true,
		Args:         cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := vectors.ParseGenerationID(args[0])
			if err != nil {
				return err
			}
			if err := runPGVectorsDrop(
				cmd.Context(), cmd.InOrStdin(), cmd.OutOrStdout(), targetName, id, yes,
			); err != nil {
				return fmt.Errorf("pg vectors drop: %w", err)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&targetName, "target", "",
		"PG target name (default: the default configured target)")
	cmd.Flags().BoolVar(&yes, "yes", false, "Skip confirmation prompt")
	return cmd
}

// openPGVectorTarget resolves a single PG target the same way `pg status` does
// (storage.SelectTargets + postgres.Open, no --all), opening a connection
// to it. The returned cleanup closes the pool.
func openPGVectorTarget(ctx context.Context, targetName string) (*sql.DB, func(), error) {
	appCfg, err := config.LoadMinimalFor(config.ScopePG)
	if err != nil {
		return nil, nil, fmt.Errorf("loading config: %w", err)
	}
	if err := os.MkdirAll(appCfg.DataDir, 0o755); err != nil {
		return nil, nil, fmt.Errorf("creating data dir: %w", err)
	}
	setupLogFile(appCfg.DataDir)

	backend := pgReplica{}
	refs, err := storage.SelectTargets(backend, appCfg, targetName, false)
	if err != nil {
		return nil, nil, err
	}
	target, err := backend.ResolveTarget(appCfg, refs[0])
	if err != nil {
		return nil, nil, err
	}
	if target.Target.URL == "" {
		return nil, nil, errors.New("url not configured")
	}
	cli.ApplyClassifierConfig(appCfg)
	pg, err := postgres.Open(
		ctx, target.Target.URL, target.Target.Schema, target.Target.AllowInsecure,
	)
	if err != nil {
		return nil, nil, err
	}
	return pg, func() { _ = pg.Close() }, nil
}

func runPGVectorsList(ctx context.Context, out io.Writer, targetName string) error {
	pg, cleanup, err := openPGVectorTarget(ctx, targetName)
	if err != nil {
		return err
	}
	defer cleanup()

	gens, err := postgres.ListVectorGenerations(ctx, pg)
	if err != nil {
		return err
	}
	printPGVectorGenerations(out, gens)
	return nil
}

// printPGVectorGenerations renders generations as a table, matching
// the column layout of the other CLI list commands. An empty set prints just
// the header row.
func printPGVectorGenerations(out io.Writer, gens []postgres.VectorGenerationRow) {
	rows := [][]string{{"ID", "MODEL", "DIM", "DOCS", "CHUNKS", "MACHINES", "CREATED"}}
	for _, g := range gens {
		machines := strings.Join(g.Machines, ",")
		if machines == "" {
			machines = "-"
		}
		rows = append(rows, []string{
			strconv.FormatInt(g.ID, 10), g.Model, strconv.Itoa(g.Dimension),
			strconv.FormatInt(g.Docs, 10), strconv.FormatInt(g.Chunks, 10),
			machines, g.CreatedAt.UTC().Format(time.RFC3339),
		})
	}
	_ = termtext.WriteTable(out, rows)
}

func runPGVectorsDrop(
	ctx context.Context, in io.Reader, out io.Writer, targetName string, id int64, yes bool,
) error {
	pg, cleanup, err := openPGVectorTarget(ctx, targetName)
	if err != nil {
		return err
	}
	defer cleanup()

	if !yes {
		msg := fmt.Sprintf(
			"Drop vector generation %d and all of its embeddings?", id)
		if !cli.Confirm(in, out, msg) {
			fmt.Fprintln(out, "Aborted.")
			return nil
		}
	}
	if err := postgres.DropVectorGeneration(ctx, pg, id); err != nil {
		return err
	}
	fmt.Fprintf(out, "Dropped vector generation %d.\n", id)
	return nil
}
