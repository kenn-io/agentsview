package rawsynccmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/spf13/cobra"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/rawclient"
	"go.kenn.io/agentsview/internal/rawsync"
)

type rawSyncServerStatusConfig struct {
	Server            string
	DeviceID          string
	AllowInsecureHTTP bool
}

func newRawSyncServerStatusCommand() *cobra.Command {
	cfg := rawSyncServerStatusConfig{}
	cmd := &cobra.Command{
		Use:   "server-status",
		Short: "Show hosted raw-sync status",
		Long: "Show hosted raw-sync status. The device credential is read from " +
			"AGENTSVIEW_RAW_SYNC_CREDENTIAL or [raw_sync] credential_file; it cannot be passed as an argument. " +
			"An HTTP 404 is an error; use 'source raw status' for local state.",
		SilenceUsage: true,
		Args:         cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := runRawSyncServerStatus(
				cmd.Context(), cfg, cmd.OutOrStdout(),
			); err != nil {
				return fmt.Errorf("raw-sync server-status: %w", err)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&cfg.Server, "server", "", "Raw-sync server URL (or AGENTSVIEW_RAW_SYNC_URL)")
	cmd.Flags().StringVar(&cfg.DeviceID, "device-id", "", "Provisioned device ID (or AGENTSVIEW_RAW_SYNC_DEVICE_ID)")
	cmd.Flags().BoolVar(&cfg.AllowInsecureHTTP, "allow-insecure-http", false, "Allow HTTP only for a loopback raw-sync server")
	return cmd
}

func runRawSyncServerStatus(
	ctx context.Context,
	cfg rawSyncServerStatusConfig,
	out io.Writer,
) error {
	appCfg, err := config.LoadReadOnlyFor(config.ScopeLocal)
	if errors.Is(err, config.ErrRawSyncHostedEnv) || errors.Is(err, config.ErrRawSyncConfig) {
		return err
	}
	if err != nil {
		// server-status stays locally independent of unrelated config.toml
		// errors when flags or environment variables supply connection settings.
		appCfg = config.Config{}
	}
	conn, err := resolveRawSyncConnection(
		appCfg, cfg.Server, cfg.DeviceID, cfg.AllowInsecureHTTP,
	)
	if err != nil {
		return err
	}
	credential := conn.Credential
	client, err := rawclient.NewStatusClient(rawclient.Config{
		BaseURL: conn.Server, DeviceID: conn.DeviceID, Credential: credential,
	})
	if err != nil {
		return fmt.Errorf("creating server status client: %w", err)
	}
	status, err := client.Status(ctx)
	if err != nil {
		var apiErr rawclient.APIError
		if rawclient.AsAPIError(err, &apiErr) {
			unauthorized := apiErr.Code == rawclient.CodeUnauthorized
			// Keep server diagnostics without echoing the device credential.
			apiErr.Code = strings.ReplaceAll(apiErr.Code, credential, "[redacted]")
			apiErr.Message = strings.ReplaceAll(apiErr.Message, credential, "[redacted]")
			if apiErr.Status == http.StatusNotFound {
				return fmt.Errorf("server does not provide raw-sync status (HTTP 404); use 'source raw status' for local state: %w", &apiErr)
			}
			if apiErr.Status == http.StatusUnauthorized {
				if unauthorized {
					// The server message repeats this advice, so report it once here.
					return errors.New("server returned a raw-sync unauthorized error (HTTP 401), possibly copied by a proxy; check --device-id or AGENTSVIEW_RAW_SYNC_DEVICE_ID, AGENTSVIEW_RAW_SYNC_CREDENTIAL, and that the server receives raw sync")
				}
				return fmt.Errorf("the server was reached but returned HTTP 401 without a raw-sync error, so readiness is unverified; an older AgentsView server may have sent it, or check whether a reverse proxy returned the 401 before forwarding: %w", &apiErr)
			}
			return fmt.Errorf("server status request failed (HTTP %d): %w", apiErr.Status, &apiErr)
		}
		return fmt.Errorf("server status request failed: %w", err)
	}
	return writeRawSyncStatus(out, rawSyncServerStatus{
		Status:                  status,
		PipelineDepth:           status.ParseJobs.Ready + status.ParseJobs.Leased + status.ParseJobs.Retrying,
		LastParseLatencySeconds: rawSyncLastParseLatencySeconds(status.SourceHeads),
	})
}

type rawSyncServerStatus struct {
	rawsync.Status          `json:",inline"`
	PipelineDepth           int64    `json:"pipeline_depth"`
	LastParseLatencySeconds *float64 `json:"last_parse_latency_seconds"`
}

func rawSyncLastParseLatencySeconds(heads []rawsync.SourceHeadStatus) *float64 {
	var latest *rawsync.SourceHeadStatus
	for i := range heads {
		head := &heads[i]
		if head.LastAcceptedAt == nil || head.LastParseCompletedAt == nil {
			continue
		}
		if latest == nil || head.LastParseCompletedAt.After(*latest.LastParseCompletedAt) {
			latest = head
		}
	}
	if latest == nil {
		return nil
	}
	return new(latest.LastParseCompletedAt.Sub(*latest.LastAcceptedAt).Seconds())
}
