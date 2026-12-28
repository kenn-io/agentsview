package query

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"go.kenn.io/agentsview/internal/cli"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/service"
)

type savedRemoteKey struct{}

// AddLocalReadFlag registers --local on flags, which must belong to cmd, and
// asks cobra to refuse it with --server or --pg before RunE runs.
func AddLocalReadFlag(cmd *cobra.Command, flags *pflag.FlagSet) {
	flags.Bool("local", false, "Read the local archive")
	for _, name := range []string{"server", "pg"} {
		if flags.Lookup(name) != nil {
			cmd.MarkFlagsMutuallyExclusive("local", name)
		}
	}
}

// ApplySavedRemote fills the existing server flag without marking it changed,
// so "server set but not changed" means the saved target was selected. Explicit
// --server, --pg, --target and memory environment targets keep priority, and
// --local opens nothing.
func ApplySavedRemote(cmd *cobra.Command) error {
	if SavedRemoteSelected(cmd) {
		return nil
	}
	flags := cmd.Flags()
	if local, _ := flags.GetBool("local"); local {
		return nil
	}
	for _, name := range []string{"server", "pg", "target"} {
		if flag := flags.Lookup(name); flag != nil && flag.Changed {
			return nil
		}
	}
	server, _ := flags.GetString("server")
	if strings.TrimSpace(server) != "" || PgReadRequested(cmd) {
		return nil
	}
	remote, err := config.LoadRemote()
	if err != nil {
		return cli.WithHint(fmt.Errorf("loading saved remote: %w", err), savedRemoteConfigHint(cmd))
	}
	if tokenFile, _ := flags.GetString("server-token-file"); strings.TrimSpace(tokenFile) != "" {
		if remote.URL == "" {
			return nil
		}
		return cli.UsageError(errors.New("--server-token-file requires --server"),
			savedRemoteTokenFileHint(cmd))
	}
	if err := remote.Validate(); err != nil {
		return cli.WithHint(err, savedRemoteConfigHint(cmd))
	}
	if remote.URL == "" {
		return nil
	}
	if err := flags.Lookup("server").Value.Set(remote.URL); err != nil {
		return err
	}
	cmd.SetContext(context.WithValue(cmd.Context(), savedRemoteKey{}, remote))
	return nil
}

func savedRemoteConfigHint(cmd *cobra.Command) string {
	if cmd.Flags().Lookup("local") != nil {
		return "fix [remote] in config.toml, or pass --local"
	}
	return "fix [remote] in config.toml, or pass --server URL"
}

func savedRemoteTokenFileHint(cmd *cobra.Command) string {
	if cmd.Flags().Lookup("local") != nil {
		return "pass --server URL with it, omit it to read the saved [remote] target, or pass --local"
	}
	return "pass --server URL with it, or omit it to read the saved [remote] target"
}

func savedRemote(cmd *cobra.Command) (config.RemoteConfig, bool) {
	if cmd == nil || cmd.Context() == nil {
		return config.RemoteConfig{}, false
	}
	remote, ok := cmd.Context().Value(savedRemoteKey{}).(config.RemoteConfig)
	return remote, ok
}

func SavedRemoteSelected(cmd *cobra.Command) bool { _, ok := savedRemote(cmd); return ok }

func resolveSavedReadService(cmd *cobra.Command) (service.SessionService, func(), error) {
	if err := ApplySavedRemote(cmd); err != nil {
		return nil, nil, err
	}
	return ResolveService(cmd)
}
