package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/service"
	"go.kenn.io/agentsview/internal/servicehttp"
)

type savedRemoteKey struct{}

const (
	savedRemoteHint           = "check [remote] url and token_file in config.toml and the hub status, or pass --local"
	localSelectorConflictText = "--local cannot be combined with --server or --pg"
)

// addLocalReadFlag registers --local on flags, which must belong to cmd, and
// asks cobra to refuse it with --server or --pg. Cobra validates flag groups
// for every command that has these flags, after parsing and before RunE, so a
// write or a child with its own hooks cannot skip the check, and the refusal
// reads neither configuration nor credentials.
func addLocalReadFlag(cmd *cobra.Command, flags *pflag.FlagSet) {
	flags.Bool("local", false, "Read the local archive")
	for _, name := range []string{"server", "pg"} {
		if flags.Lookup(name) != nil {
			cmd.MarkFlagsMutuallyExclusive("local", name)
		}
	}
}

// localSelectorConflict reports the flag-group refusal addLocalReadFlag sets up.
func localSelectorConflict(cmd *cobra.Command) bool {
	if cmd == nil || cmd.Flags().Lookup("local") == nil || !cmd.Flags().Changed("local") {
		return false
	}
	return cmd.Flags().Changed("server") || cmd.Flags().Changed("pg")
}

// applySavedRemote fills the existing server flag without marking it changed,
// so "server set but not changed" means the saved target was selected. Explicit
// --server, --pg, --target and memory environment targets keep priority, and
// --local opens nothing.
func applySavedRemote(cmd *cobra.Command) error {
	if savedRemoteSelected(cmd) {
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
	if strings.TrimSpace(server) != "" || pgReadRequested(cmd) {
		return nil
	}
	remote, err := config.LoadRemote()
	if err != nil {
		return withCLIHint(fmt.Errorf("loading saved remote: %w", err), "fix [remote] in config.toml, or pass --local")
	}
	if tokenFile, _ := flags.GetString("server-token-file"); strings.TrimSpace(tokenFile) != "" {
		if remote.URL == "" {
			return nil
		}
		// A credential without its server must not read the local archive in
		// place of the saved target, or quietly send that file to the hub.
		return cliUsageError(errors.New("--server-token-file requires --server"),
			"pass --server URL with it, omit it to read the saved [remote] target, or pass --local")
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

func savedRemoteFromContext(ctx context.Context) (config.RemoteConfig, bool) {
	if ctx == nil {
		return config.RemoteConfig{}, false
	}
	remote, ok := ctx.Value(savedRemoteKey{}).(config.RemoteConfig)
	return remote, ok
}

func savedRemote(cmd *cobra.Command) (config.RemoteConfig, bool) {
	if cmd == nil {
		return config.RemoteConfig{}, false
	}
	return savedRemoteFromContext(cmd.Context())
}

func savedRemoteSelected(cmd *cobra.Command) bool { _, ok := savedRemote(cmd); return ok }

// savedRemoteOptions keeps a saved target's requests, redirects and transport
// errors on its origin. Explicit targets get no options and keep their
// behavior.
func savedRemoteOptions(ctx context.Context) []servicehttp.Option {
	if _, ok := savedRemoteFromContext(ctx); ok {
		return []servicehttp.Option{servicehttp.WithSameOrigin()}
	}
	return nil
}

func resolveSavedReadService(cmd *cobra.Command) (service.SessionService, func(), error) {
	if err := applySavedRemote(cmd); err != nil {
		return nil, nil, err
	}
	return resolveService(cmd)
}

// applySavedRemoteRecovery classifies a saved target's HTTP failures for the
// CLI without showing a response body, request path or the saved URL. Local
// validation errors never reach it; of the server's validation text, only
// exact known messages are kept.
func applySavedRemoteRecovery(cmd *cobra.Command, err error, d *cliDiagnosticError) bool {
	status, message, ok := savedRemoteHTTPStatus(err)
	if !ok {
		if _, isURLError := errors.AsType[*url.Error](err); isURLError {
			d.kind, d.code, d.display, d.hint = "unavailable", cliUnavailableExitCode, "cannot reach server", savedRemoteHint
			return true
		}
		return false
	}
	switch status {
	case http.StatusUnauthorized:
		d.kind, d.display, d.hint = "authentication", "server rejected authentication", savedRemoteHint
	case http.StatusForbidden:
		d.kind, d.display, d.hint = "authentication", "server rejected authentication", savedRemoteHint
		if message != "" {
			d.kind, d.display, d.hint = "forbidden", "server refused the request", commandHelpHint(cmd)
		}
	case http.StatusBadRequest, http.StatusUnprocessableEntity:
		d.kind, d.code, d.display, d.hint = "validation", cliValidationExitCode, "server rejected the request", commandHelpHint(cmd)
		if safe := savedRemoteValidationMessage(message); safe != "" {
			d.display = safe
		}
	case http.StatusConflict:
		d.kind, d.display, d.hint = "conflict", "server reported a conflict", "inspect the hub logs; "+commandHelpHint(cmd)
	default:
		d.display = fmt.Sprintf("server error (HTTP %d)", status)
		d.hint = "retry the command and inspect the hub logs; " + commandHelpHint(cmd)
	}
	return true
}

func savedRemoteHTTPStatus(err error) (int, string, bool) {
	if status, message, ok := servicehttp.HTTPErrorDetails(err); ok {
		return status, message, true
	}
	if insightErr, ok := errors.AsType[*insightHTTPError](err); ok {
		return insightErr.status, insightErr.apiMessage, true
	}
	return 0, "", false
}

// savedRemoteKnownValidation lists the exact validation messages an AgentsView
// server sends for saved-target reads that name the rejected input. Any other
// server text, however short, may echo a secret path segment, a token or
// session content, so it is reduced to its status.
var savedRemoteKnownValidation = map[string]bool{
	"invalid recall cursor": true,
}

func savedRemoteValidationMessage(message string) string {
	if savedRemoteKnownValidation[message] {
		return message
	}
	return ""
}

// presentCLIError is the message the diagnostic writer prints for err. Report
// rows that carry per-item failures use it so they match command output.
func presentCLIError(cmd *cobra.Command, err error) string {
	if d, ok := errors.AsType[*cliDiagnosticError](contextualizeCLIError(cmd, err, false)); ok && d.display != "" {
		return d.display
	}
	return err.Error()
}
