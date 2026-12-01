package main

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/spf13/cobra"
	"go.kenn.io/agentsview/internal/apiclient"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/service"
	"go.kenn.io/agentsview/internal/servicehttp"
)

type savedRemoteKey struct{}

// applySavedRemote fills the existing server flag without marking it changed.
func applySavedRemote(cmd *cobra.Command) error {
	if savedRemoteSelected(cmd) {
		return nil
	}
	flags := cmd.Flags()
	local, _ := flags.GetBool("local")
	server, _ := flags.GetString("server")
	if local {
		if strings.TrimSpace(server) != "" || (flags.Lookup("server") != nil && flags.Changed("server")) || (flags.Lookup("pg") != nil && flags.Changed("pg")) {
			return cliUsageError(errors.New("--local cannot be combined with --server or --pg"), "choose one read target")
		}
		return nil
	}
	for _, name := range []string{"server", "server-token-file", "pg", "target"} {
		if flag := flags.Lookup(name); flag != nil && flag.Changed {
			return nil
		}
	}
	if strings.TrimSpace(server) != "" || pgReadRequested(cmd) {
		return nil
	}
	remote, err := config.LoadRemote()
	if err != nil {
		return withCLIHint(fmt.Errorf("loading saved remote: %w", err), "fix [remote] in config.toml, or pass --local")
	}
	if err := remote.Validate(); err != nil {
		return withCLIHint(err, "fix [remote] in config.toml, or pass --local")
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

func savedRemote(cmd *cobra.Command) (config.RemoteConfig, bool) {
	if cmd == nil || cmd.Context() == nil {
		return config.RemoteConfig{}, false
	}
	remote, ok := cmd.Context().Value(savedRemoteKey{}).(config.RemoteConfig)
	return remote, ok
}
func savedRemoteSelected(cmd *cobra.Command) bool { _, ok := savedRemote(cmd); return ok }
func savedRemoteOptions(cmd *cobra.Command) []servicehttp.Option {
	if remote, ok := savedRemote(cmd); ok {
		return []servicehttp.Option{servicehttp.WithRedirectPolicy(apiclient.SameOriginRedirects(remote.URL))}
	}
	return nil
}

func savedRemoteOptionsContext(ctx context.Context) []servicehttp.Option {
	if remote, ok := ctx.Value(savedRemoteKey{}).(config.RemoteConfig); ok {
		return []servicehttp.Option{servicehttp.WithRedirectPolicy(apiclient.SameOriginRedirects(remote.URL))}
	}
	return nil
}
func resolveSavedReadService(cmd *cobra.Command) (service.SessionService, func(), error) {
	if err := applySavedRemote(cmd); err != nil {
		return nil, nil, err
	}
	return resolveService(cmd)
}

// savedRemoteRequestError hides URL paths while retaining the underlying cause.
type savedRemoteRequestError struct{ err error }

func (e *savedRemoteRequestError) Error() string {
	return "remote request failed; check [remote] url and token_file and the hub status"
}
func (e *savedRemoteRequestError) Unwrap() error { return e.err }
