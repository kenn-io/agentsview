package query

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"
	"go.kenn.io/agentsview/internal/apiclient"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/artifact"
	"go.kenn.io/agentsview/internal/cli"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/ctxio"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/remotesync"
)

func NewPushSessionCommand() *cobra.Command {
	var target, agent, tokenEnv, tokenFile string
	cmd := &cobra.Command{
		Use: "push <session-id>", Short: "Push exactly one archived session to an opted-in remote instance", GroupID: cli.GroupData,
		Long: "Push one exact canonical archive ID, without syncing sources or following parent/child references.\n" +
			"Codex IDs start with codex:, Pi IDs with pi:, and Claude IDs are unprefixed.\n" +
			"The first accepted transcript is immutable: matching retries succeed, changed transcripts conflict.\n" +
			"The receiver needs writable SQLite, require_auth=true and accept_session_push=true.\n" +
			"Literal token arguments are not accepted.\n" +
			"Use AGENTSVIEW_DATA_DIR to select the local archive.",
		Args: cobra.ExactArgs(1), SilenceUsage: true, SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := cli.RejectBlankFilters(cmd, "agent"); err != nil {
				return err
			}
			if cmd.Flags().Changed("token-file") && strings.TrimSpace(tokenFile) == "" {
				return errors.New("push: selected token file must name a file")
			}
			destination, err := sessionPushURL(target)
			if err != nil {
				return err
			}
			envName := tokenEnv
			if tokenFile != "" {
				envName = ""
			}
			token, err := sessionPushToken(cmd.Context(), envName, tokenFile)
			if err != nil {
				return err
			}
			cfg, err := config.LoadReadOnlyFor(config.ScopeLocal)
			if err != nil {
				return errors.New("push: cannot read local archive configuration")
			}
			cli.ApplyClassifierConfig(cfg)
			database, err := archivedb.Wrap(db.OpenReadOnly(cmd.Context(), cfg.DBPath))
			if err != nil {
				return errors.New("push: cannot open local archive; upgrade and sync it before pushing")
			}
			defer database.Close()
			database.SetArchiveContent(cfg.ArchiveContent)
			database.SetAssetsDir(filepath.Join(cfg.DataDir, "assets"))
			payload, storedAgent, err := artifact.EncodeSessionPush(cmd.Context(), database, args[0], agent)
			if err != nil {
				return fmt.Errorf("push: %w", err)
			}
			result, err := sendSessionPush(cmd.Context(), destination, token, payload, args[0], storedAgent)
			if err != nil {
				return err
			}
			if cli.OutputFormat(cmd) == "json" {
				return json.MarshalWrite(cmd.OutOrStdout(), result)
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "Session %s: %s\n", result.SessionID, result.Status)
			return err
		},
	}
	cmd.Flags().StringVar(&target, "to", "", "Receiver base URL (HTTPS except loopback)")
	cmd.Flags().StringVar(&agent, "agent", "", "Require this exact stored agent; does not resolve IDs")
	cmd.Flags().StringVar(&tokenEnv, "token-env", "AGENTSVIEW_PUSH_TOKEN", "Environment variable containing the receiver bearer token")
	cmd.Flags().StringVar(&tokenFile, "token-file", "", "File containing the receiver bearer token")
	cli.RegisterFormatFlags(cmd.Flags())
	cmd.MarkFlagsMutuallyExclusive("token-env", "token-file")
	return cmd
}

func sessionPushToken(ctx context.Context, envName, path string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	var token string
	if path != "" {
		f, err := os.Open(path)
		if err != nil {
			return "", errors.New("push: cannot read selected token file")
		}
		defer f.Close()
		data, err := io.ReadAll(io.LimitReader(ctxio.Reader{Context: ctx, Reader: f}, 4097))
		if err != nil || len(data) > 4096 {
			return "", errors.New("push: cannot read selected token file")
		}
		token = string(data)
	} else {
		token = os.Getenv(envName)
	}
	token = strings.TrimSpace(token)
	if token == "" || len(token) > 4096 {
		return "", errors.New("push: selected token source is empty or invalid")
	}
	for _, r := range token {
		if r <= 32 || r >= 127 {
			return "", errors.New("push: selected token source is invalid")
		}
	}
	return token, nil
}

func sessionPushURL(base string) (*url.URL, error) {
	u, err := url.Parse(base)
	if err != nil || u.Host == "" || u.Opaque != "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.Contains(base, "#") {
		return nil, errors.New("push: --to must be an absolute HTTP(S) base URL without credentials, query or fragment")
	}
	if u.Scheme == "http" {
		host := u.Hostname()
		ip := net.ParseIP(host)
		if !strings.EqualFold(host, "localhost") && (ip == nil || !ip.IsLoopback()) {
			return nil, errors.New("push: HTTPS is required except for loopback receivers")
		}
	}
	// Append before unescaping so encoded separators retain their mount boundary.
	u.RawPath = strings.TrimRight(u.EscapedPath(), "/") + "/api/v1/sessions/ingest"
	u.Path, err = url.PathUnescape(u.RawPath)
	if err != nil {
		return nil, errors.New("push: invalid receiver base path")
	}
	return u, nil
}

func sendSessionPush(ctx context.Context, u *url.URL, token string, payload []byte, id, agent string) (apiclient.SessionPushResponse, error) {
	var result apiclient.SessionPushResponse
	client := &http.Client{Timeout: artifact.SessionPushTimeout(int64(len(payload))), CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	requestBase := strings.TrimSuffix(u.String(), "/api/v1/sessions/ingest")
	resp, err := apiclient.RawRequest(requestBase, client, func(api *apiclient.Client) error {
		_, err := api.PostAPIV1SessionsIngestWithResponse(ctx, &apiclient.PostAPIV1SessionsIngestRequestOptions{})
		return err
	}, func(_ context.Context, req *http.Request) error {
		// Keep the validated closure's exact bytes, including numeric precision.
		// The generated operation owns the route and method; RawRequest keeps
		// response handling bounded and applies the existing signing transport.
		req.Body = io.NopCloser(bytes.NewReader(payload))
		req.ContentLength = int64(len(payload))
		req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(payload)), nil }
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		return nil
	})
	if err != nil {
		return result, sessionPushTransportError(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		reason := "receiver rejected the session"
		switch resp.StatusCode {
		case http.StatusBadRequest:
			if resp.Header.Get("X-AgentsView-Push-Error") == "future-data-version" {
				reason = "receiver needs an upgrade to accept this session"
			}
		case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
			reason = "receiver redirect refused"
		case http.StatusUnauthorized:
			reason = "receiver rejected the bearer token"
		case http.StatusForbidden, http.StatusNotFound:
			reason = "receiver is unavailable or does not accept session pushes"
		case http.StatusConflict:
			reason = "session may be in Trash or conflict with an accepted snapshot or existing session; receiver cannot replace it"
		case http.StatusRequestEntityTooLarge:
			reason = "session exceeds receiver size limit"
		case http.StatusUnsupportedMediaType:
			reason = "receiver rejected the transfer encoding"
		case http.StatusNotImplemented:
			reason = "receiver does not support session pushes"
		case http.StatusServiceUnavailable:
			reason = "receiver is temporarily unavailable; try again later"
			if resp.Header.Get("X-AgentsView-Push-Error") == "archive-rebuild-required" {
				reason = "receiver must finish its archive rebuild"
			}
		}
		return result, fmt.Errorf("push: %s (HTTP %d)", reason, resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4097))
	if err != nil || len(data) > 4096 {
		return result, errors.New("push: invalid receiver confirmation")
	}
	if err := json.Unmarshal(data, &result); err != nil || result.SessionID != id || result.Agent != agent || (result.Status != "created" && result.Status != "unchanged") {
		return apiclient.SessionPushResponse{}, errors.New("push: invalid receiver confirmation")
	}
	return result, nil
}

// sessionPushTransportError names the failure class without echoing the
// request URL, which the wrapped error text includes.
func sessionPushTransportError(err error) error {
	reason := "cannot contact receiver"
	_, certificate := errors.AsType[*tls.CertificateVerificationError](err)
	_, authority := errors.AsType[x509.UnknownAuthorityError](err)
	_, hostname := errors.AsType[x509.HostnameError](err)
	_, dns := errors.AsType[*net.DNSError](err)
	switch {
	case errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded):
		reason = "receiver did not respond in time"
	case certificate || authority || hostname:
		reason = "receiver TLS certificate is not trusted"
	case dns:
		reason = "cannot resolve receiver host"
	case remotesync.IsConnectionRefused(err):
		reason = "receiver refused the connection"
	}
	return errors.New("push: " + reason)
}
