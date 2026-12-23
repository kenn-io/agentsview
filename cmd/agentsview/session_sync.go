// ABOUTME: `session sync` subcommand — triggers a one-off sync for
// ABOUTME: a single session, either by path or by id. Refuses
// ABOUTME: against read-only daemons (pg serve).
package main

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/spf13/cobra"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/service"
	"go.kenn.io/agentsview/internal/servicehttp"
	"go.kenn.io/agentsview/internal/sync"
)

func newSessionSyncCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "sync <path-or-id>",
		Short: "Parse and insert a single session into the database",
		Long: "Refresh one session by source path or ID and return its metadata. " +
			"This is a write operation and requires a writable backend. " +
			"An explicit remote --server interprets source paths on that server's host; --pg and read-only daemons cannot perform the refresh.",
		Example: "  agentsview session sync <id> --json\n" +
			"  agentsview session sync ./session.jsonl --json",
		Args:         cobra.ExactArgs(1),
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			svc, cleanup, err := resolveFreshWritableService(cmd)
			if err != nil {
				return err
			}
			defer cleanup()

			detail, err := svc.Sync(
				cmd.Context(), classifySyncArgForCommand(cmd, args[0]),
			)
			if err != nil {
				return err
			}
			if outputFormat(cmd) == "json" {
				return json.MarshalEncode(jsontext.NewEncoder(cmd.OutOrStdout()), detail)
			}
			fmt.Fprintf(cmd.OutOrStdout(), "synced: %s\n",
				sanitizeTerminal(detail.ID))
			return nil
		},
	}
}

func classifySyncArgForCommand(
	cmd *cobra.Command, arg string,
) service.SyncInput {
	remote, _ := cmd.Flags().GetString("server")
	if remote != "" && looksLikePath(arg) {
		return service.SyncInput{Path: arg}
	}
	return classifySyncArg(arg)
}

// syncService resembles newService but constructs a real
// *sync.Engine for the direct-mode case so `session sync` can
// actually write. The default newService path passes a nil engine
// (reads don't need it), which would make Sync return
// db.ErrReadOnly.
func syncService(ctx context.Context,
	cfg config.Config, tr transport,
) (service.SessionService, func(), error) {
	if tr.Mode == transportHTTP {
		return servicehttp.NewHTTPBackend(tr.URL, cfg.AuthToken, tr.ReadOnly, tr.BrowserURL),
			func() {}, nil
	}
	d, lock, err := openWriteDB(ctx, cfg)
	if err != nil {
		return nil, nil, fmt.Errorf("opening db: %w", err)
	}
	engine := sync.NewEngine(ctx, d, sync.EngineConfig{
		AgentDirs:          cfg.AgentDirs,
		SourceMachines:     cfg.SourceMachines,
		SourceIdentities:   cfg.SourceIdentities,
		ProviderMetadata:   cfg.ProviderMetadata,
		DisabledAgents:     cfg.DisabledAgents,
		IncludeCwdPrefixes: cfg.SyncIncludeCwdPrefixes,
		ScanProtectedPaths: cfg.ScanProtectedPaths,
		Machine:            cfg.LocalSessionMachine(),
		ArchiveContent:     cfg.ArchiveContent,
		NoTrailerScan:      cfg.NoTrailerScan,
	})
	// Close the engine before the DB so pending debounced signal
	// recomputes flush while the DB is still open.
	cleanup := func() {
		engine.Close()
		closeWriteDB(d, lock)
	}
	return service.NewDirectBackend(d, engine), cleanup, nil
}

// classifySyncArg returns {Path: arg} when arg is clearly a path:
// absolute, rooted in "." / "..", or containing a path separator,
// AND points at an existing regular file. Otherwise it's treated
// as a session id. This avoids CWD-dependent ambiguity where a
// session id that happens to match a file in the current directory
// would silently become a path.
func classifySyncArg(arg string) service.SyncInput {
	if !looksLikePath(arg) {
		return service.SyncInput{ID: arg}
	}
	fi, err := os.Stat(arg)
	if err != nil || !fi.Mode().IsRegular() {
		return service.SyncInput{ID: arg}
	}
	if abs, err := absoluteSourcePath(arg); err == nil {
		arg = abs
	}
	return service.SyncInput{Path: arg}
}

// looksLikePath returns true when arg has explicit path shape:
// absolute path, ./ or ../ prefix, or contains a separator. Bare
// names without any separator are treated as session IDs. Both '/'
// and '\\' count as separators so Windows users writing forward-slash
// relative paths (e.g. "./session.jsonl") are still recognized.
func looksLikePath(arg string) bool {
	if filepath.IsAbs(arg) {
		return true
	}
	if arg == "." || arg == ".." ||
		strings.HasPrefix(arg, "./") ||
		strings.HasPrefix(arg, "../") ||
		strings.HasPrefix(arg, `.\`) ||
		strings.HasPrefix(arg, `..\`) {
		return true
	}
	return strings.ContainsAny(arg, `/\`)
}

// Preserve .. after symlinks so the daemon opens the same file as the CLI.
func absoluteSourcePath(path string) (string, error) {
	if runtime.GOOS == "windows" {
		return filepath.Abs(path)
	}
	if filepath.IsAbs(path) {
		return path, nil
	}
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	return strings.TrimSuffix(dir, "/") + "/" + strings.TrimPrefix(path, "./"), nil
}
