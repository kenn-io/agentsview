package main

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"
	"go.kenn.io/agentsview/internal/cli"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/ctxio"
)

const remoteInputLimit = 16 << 10

func newRemoteCommand() *cobra.Command {
	cmd := cli.NewCommandDomain("remote", "Manage the saved CLI and MCP server",
		"Manage [remote] in config.toml without connecting to the server or resolving credentials.",
		cli.GroupCore, "agentsview remote configure --json\nagentsview remote show --json\nagentsview remote remove")
	configure := &cobra.Command{
		Use: "configure", Short: "Replace the saved server from JSON on stdin",
		Long: `Read one JSON object of at most 16 KiB from stdin. Supply version 1 and a URL.

  {"version":1,"url":"https://hub.example.com","token_env":"HUB_TOKEN"}

Choose at most one of token, token_file, token_env and credential_provider.
Optional settings are certificate (PEM) and allow_insecure (default false).
Omitted settings are removed. Invalid input exits with code 2.`,
		Example: "agentsview remote configure --json",
		Args:    cobra.NoArgs, RunE: runRemoteConfigure,
	}
	show := &cobra.Command{
		Use: "show", Short: "Show saved settings without environment overrides or inline tokens",
		Args: cobra.NoArgs, RunE: runRemoteShow,
	}
	remove := &cobra.Command{
		Use: "remove", Short: "Remove the saved CLI and MCP server",
		Args: cobra.NoArgs, RunE: runRemoteRemove,
	}
	cli.RegisterFormatFlags(configure.Flags())
	cli.RegisterFormatFlags(show.Flags())
	cmd.AddCommand(configure, show, remove)
	return cmd
}

// Resolve only the file location. Loading the daemon's settings can resolve
// unrelated secrets and apply environment overrides to the saved values.
func remoteSettingsFile() (*config.Config, error) {
	dir, err := config.ResolveDataDir()
	if err != nil {
		return nil, err
	}
	return &config.Config{DataDir: dir}, nil
}

func runRemoteConfigure(cmd *cobra.Command, _ []string) error {
	in := ctxio.Reader{Context: cmd.Context(), Reader: cmd.InOrStdin()}
	data, err := io.ReadAll(io.LimitReader(in, remoteInputLimit+1))
	if err != nil {
		return fmt.Errorf("reading remote configuration: %w", err)
	}
	remote, err := parseRemoteInput(data)
	if err != nil {
		return cli.WithExitCode(cli.ValidationError(err, cli.HelpHint(cmd)), 2)
	}
	cfg, err := remoteSettingsFile()
	if err != nil {
		return err
	}
	if err := cfg.ReplaceRemote(cmd.Context(), &remote); err != nil {
		return err
	}
	if cli.OutputFormat(cmd) == "json" {
		return writeRemoteJSON(cmd.OutOrStdout(), remote)
	}
	_, err = fmt.Fprintf(cmd.OutOrStdout(), "Saved remote server %s\n", remote.URL)
	return err
}

func parseRemoteInput(data []byte) (config.RemoteConfig, error) {
	if len(data) > remoteInputLimit {
		return config.RemoteConfig{}, errors.New("remote configuration exceeds 16 KiB")
	}
	// Keep absence distinct from null and avoid echoing input in decoder errors.
	var fields map[string]jsontext.Value
	if err := json.Unmarshal(data, &fields); err != nil || fields == nil {
		return config.RemoteConfig{}, errors.New("expected one JSON object with unique field names")
	}
	var version int
	var remote config.RemoteConfig
	targets := map[string]any{
		"version": &version, "url": &remote.URL, "token": &remote.Token,
		"token_file": &remote.TokenFile, "token_env": &remote.TokenEnv,
		"certificate": &remote.Certificate, "credential_provider": &remote.CredentialProvider,
		"allow_insecure": &remote.AllowInsecure,
	}
	for name, raw := range fields {
		dest, ok := targets[name]
		if !ok {
			return config.RemoteConfig{}, errors.New("unknown remote configuration field")
		}
		if raw.Kind() == 'n' || json.Unmarshal(raw, dest) != nil {
			return config.RemoteConfig{}, fmt.Errorf("invalid value for %s", name)
		}
		if s, ok := dest.(*string); ok && strings.TrimSpace(*s) == "" {
			return config.RemoteConfig{}, fmt.Errorf("%s must not be blank", name)
		}
	}
	if version != 1 || remote.URL == "" {
		return config.RemoteConfig{}, errors.New("remote configuration requires version 1 and url")
	}
	for _, arg := range remote.CredentialProvider {
		if strings.TrimSpace(arg) == "" {
			return config.RemoteConfig{}, errors.New("credential_provider entries must be nonblank strings")
		}
	}
	remote.URL = strings.TrimSpace(remote.URL)
	remote.TokenFile = strings.TrimSpace(remote.TokenFile)
	return remote, remote.Validate()
}

func runRemoteShow(cmd *cobra.Command, _ []string) error {
	cfg, err := remoteSettingsFile()
	if err != nil {
		return err
	}
	remote, err := cfg.SavedRemote(cmd.Context())
	if err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	if cli.OutputFormat(cmd) == "json" {
		return writeRemoteJSON(out, remote)
	}
	if remote.URL == "" {
		_, err := fmt.Fprintln(out, "No saved remote server")
		return err
	}
	auth := "none"
	switch {
	case remote.Token != "":
		auth = "inline token (redacted)"
	case remote.TokenFile != "":
		auth = fmt.Sprintf("token file %q", remote.TokenFile)
	case remote.TokenEnv != "":
		auth = "environment variable " + remote.TokenEnv
	case len(remote.CredentialProvider) != 0:
		auth = fmt.Sprintf("credential provider %q", remote.CredentialProvider)
	}
	_, err = fmt.Fprintf(out, "Server: %s\nAuthentication: %s\nCustom certificate: %t\nAllow insecure HTTP: %t\n",
		remote.URL, auth, remote.Certificate != "", remote.AllowInsecure || remote.AllowInsecureHTTP)
	return err
}

func writeRemoteJSON(out io.Writer, remote config.RemoteConfig) error {
	return cli.WriteJSONLine(out, struct {
		Version            int      `json:"version"`
		Configured         bool     `json:"configured"`
		URL                string   `json:"url,omitzero"`
		TokenSet           bool     `json:"token_set"`
		TokenFile          string   `json:"token_file,omitzero"`
		TokenEnv           string   `json:"token_env,omitzero"`
		CredentialProvider []string `json:"credential_provider,omitzero"`
		CertificateSet     bool     `json:"certificate_set"`
		AllowInsecure      bool     `json:"allow_insecure"`
	}{
		Version: 1, Configured: remote.URL != "", URL: remote.URL,
		TokenSet: remote.Token != "", TokenFile: remote.TokenFile, TokenEnv: remote.TokenEnv,
		CredentialProvider: remote.CredentialProvider, CertificateSet: remote.Certificate != "",
		AllowInsecure: remote.AllowInsecure || remote.AllowInsecureHTTP,
	})
}

func runRemoteRemove(cmd *cobra.Command, _ []string) error {
	cfg, err := remoteSettingsFile()
	if err != nil {
		return err
	}
	if err := cfg.ReplaceRemote(cmd.Context(), nil); err != nil {
		return err
	}
	_, err = fmt.Fprintln(cmd.OutOrStdout(), "No saved remote server")
	return err
}
