package main

import (
	"context"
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

	"go.kenn.io/agentsview/internal/apiclient"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/artifact"
	"go.kenn.io/agentsview/internal/cli"
	"go.kenn.io/agentsview/internal/cli/daemonctl"
	"go.kenn.io/agentsview/internal/cli/syncutil"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/server"
	agentsync "go.kenn.io/agentsview/internal/sync"
)

var runArtifactSyncCLI = artifact.Sync

var daemonArtifactExchangeHTTPClient = newDaemonArtifactExchangeHTTPClient()

func newDaemonArtifactExchangeHTTPClient() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	dialer := &net.Dialer{}
	transport.DialContext = func(
		ctx context.Context,
		network string,
		address string,
	) (net.Conn, error) {
		return dialLoopbackDaemon(ctx, dialer, network, address)
	}
	return &http.Client{
		Transport: transport,
		CheckRedirect: func(
			*http.Request,
			[]*http.Request,
		) error {
			return http.ErrUseLastResponse
		},
	}
}

func dialLoopbackDaemon(
	ctx context.Context,
	dialer *net.Dialer,
	network string,
	address string,
) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil || !strings.EqualFold(host, "localhost") {
		return dialer.DialContext(ctx, network, address)
	}
	addresses, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, err
	}
	if len(addresses) == 0 {
		return nil, errors.New("localhost did not resolve to a loopback address")
	}
	for _, candidate := range addresses {
		if !candidate.IP.IsLoopback() {
			return nil, errors.New("localhost resolved to a non-loopback address")
		}
	}
	var dialErr error
	for _, candidate := range addresses {
		connection, candidateErr := dialer.DialContext(
			ctx,
			network,
			net.JoinHostPort(candidate.String(), port),
		)
		if candidateErr == nil {
			return connection, nil
		}
		dialErr = errors.Join(dialErr, candidateErr)
	}
	return nil, dialErr
}

func validateArtifactSyncConfig(cfg syncutil.Config) error {
	if cfg.Target != "" && cfg.Host != "" {
		return errors.New("--target cannot be combined with --host")
	}
	return nil
}

func runArtifactFolderSync(
	ctx context.Context,
	appCfg config.Config,
	database *archivedb.DB,
	cfg syncutil.Config,
) (artifact.SyncResult, error) {
	result, err := runArtifactSyncCLI(ctx, database, artifact.SyncOptions{
		DataDir:        appCfg.DataDir,
		Target:         cfg.Target,
		ForbiddenRoots: artifactSyncForbiddenRoots(appCfg),
		Full:           cfg.Full,
	})
	if err != nil {
		if targetErr, ok := errors.AsType[*artifact.TargetNotEmptyError](err); ok {
			return result, targetErr
		}
		return result, &artifactFolderSyncError{cause: err}
	}
	return result, nil
}

func newDaemonArtifactExchangeRunner(
	appCfg config.Config,
	database *archivedb.DB,
	engine *agentsync.Engine,
	emitter agentsync.Emitter,
) server.ArtifactExchangeRunner {
	return func(
		ctx context.Context,
		request server.ArtifactExchangeRequest,
	) (result artifact.SyncResult, err error) {
		work := func() error {
			result, err = runArtifactFolderSync(
				ctx,
				appCfg,
				database,
				syncutil.Config{Target: request.Target, Full: request.Full},
			)
			return err
		}
		if engine == nil {
			err = work()
		} else {
			err = engine.RunExclusiveFlushed(ctx, "artifact_folder_sync", work)
		}
		if result.ImportedSessions > 0 && emitter != nil {
			emitter.Emit("sessions")
		}
		return result, err
	}
}

func runDaemonArtifactExchange(
	ctx context.Context,
	tr daemonctl.Transport,
	authToken string,
	target string,
	full bool,
) (artifact.SyncResult, error) {
	target, err := filepath.Abs(target)
	if err != nil {
		return artifact.SyncResult{}, &daemonArtifactExchangeError{cause: err}
	}
	baseURL, err := validatedLoopbackDaemonURL(tr.URL)
	if err != nil {
		return artifact.SyncResult{}, &daemonArtifactExchangeError{cause: err}
	}
	requestBaseURL := baseURL + daemonRequestBasePath(tr.URL)
	response, err := apiclient.RawRequest(requestBaseURL, daemonArtifactExchangeHTTPClient, func(api *apiclient.Client) error {
		_, err := api.PostAPIV1ArtifactsExchangeWithResponse(ctx, &apiclient.PostAPIV1ArtifactsExchangeRequestOptions{Body: &apiclient.ArtifactExchangeRequest{Target: target, Full: new(full)}})
		return err
	}, func(_ context.Context, req *http.Request) error {
		req.Header.Set("Origin", daemonctl.DaemonOriginURL(baseURL))
		if authToken != "" {
			req.Header.Set("Authorization", "Bearer "+authToken)
		}
		return nil
	})
	if err != nil {
		return artifact.SyncResult{}, &daemonArtifactExchangeError{cause: err}
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusBadRequest && response.Header.Get("X-Agentsview-Error") == "target-not-empty" {
		body, err := io.ReadAll(io.LimitReader(response.Body, 4096))
		if err == nil {
			return artifact.SyncResult{}, errors.New(strings.TrimSpace(string(body)))
		}
	}
	if response.StatusCode != http.StatusOK {
		return artifact.SyncResult{}, &daemonArtifactExchangeError{
			cause: fmt.Errorf("daemon returned HTTP %d", response.StatusCode),
		}
	}

	var result artifact.SyncResult
	if err := json.UnmarshalRead(
		response.Body,
		&result,
		json.RejectUnknownMembers(true),
	); err != nil {
		return artifact.SyncResult{}, &daemonArtifactExchangeError{cause: err}
	}
	return result, nil
}

func validatedLoopbackDaemonURL(rawURL string) (string, error) {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return "", err
	}
	if parsed.Scheme != "http" ||
		parsed.User != nil ||
		parsed.Host == "" ||
		parsed.RawQuery != "" ||
		parsed.Fragment != "" {
		return "", errors.New("unsafe daemon endpoint")
	}
	hostname := parsed.Hostname()
	ip := net.ParseIP(hostname)
	if !strings.EqualFold(hostname, "localhost") &&
		(ip == nil || !ip.IsLoopback()) {
		return "", errors.New("daemon endpoint is not loopback")
	}
	return daemonctl.DaemonOriginURL(rawURL), nil
}

func daemonRequestBasePath(rawURL string) string {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	return strings.TrimRight(parsed.EscapedPath(), "/")
}

func runLocalAndArtifactFolderSync(
	ctx context.Context,
	appCfg config.Config,
	database *archivedb.DB,
	cfg syncutil.Config,
) (artifact.SyncResult, error) {
	_, stats, err := runLocalSyncResult(
		ctx,
		appCfg,
		database,
		cfg.Full,
	)
	if err != nil {
		return artifact.SyncResult{}, errors.Join(
			fmt.Errorf("local sync before artifact exchange: %w", errors.Join(stats.RebuildError(), err)),
			stats.S3ListingError(),
		)
	}
	result, err := runArtifactFolderSync(ctx, appCfg, database, cfg)
	if err == nil {
		printArtifactSyncSummary(os.Stdout, result)
	}
	return result, errors.Join(err, stats.RebuildError(), stats.S3ListingError())
}

func artifactSyncForbiddenRoots(appCfg config.Config) []string {
	roots := make([]string, 0, 1+len(appCfg.AgentDirs))
	seen := make(map[string]struct{}, 1+len(appCfg.AgentDirs))
	appendRoot := func(root string) {
		if strings.TrimSpace(root) == "" {
			return
		}
		if isRemoteSourceRoot(root) {
			return
		}
		root = filepath.Clean(root)
		if _, ok := seen[root]; ok {
			return
		}
		seen[root] = struct{}{}
		roots = append(roots, root)
	}
	appendRoot(appCfg.DataDir)
	for _, def := range parser.Registry {
		for _, root := range appCfg.AgentDirs[def.Type] {
			appendRoot(root)
		}
	}
	return roots
}

type artifactFolderSyncError struct {
	cause error
}

type daemonArtifactExchangeError struct {
	cause error
}

func (e *daemonArtifactExchangeError) Error() string {
	return "daemon artifact exchange failed"
}

func (e *daemonArtifactExchangeError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

func (e *artifactFolderSyncError) Error() string {
	return "artifact folder sync failed"
}

func (e *artifactFolderSyncError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

func printArtifactSyncSummary(w io.Writer, result artifact.SyncResult) {
	fmt.Fprintf(
		w,
		"Artifacts: exported %s; imported %s and %s; received %s; published %s",
		artifactSyncCount(result.ExportedSessions, "session"),
		artifactSyncCount(result.ImportedSessions, "session"),
		artifactSyncCount(result.ImportedMessages, "message"),
		artifactSyncCount(result.ReceivedArtifacts, "object"),
		artifactSyncCount(result.PublishedArtifacts, "object"),
	)
	if result.RejectedSessions > 0 {
		fmt.Fprintf(
			w,
			"; rejected %s",
			artifactSyncCount(result.RejectedSessions, "session"),
		)
	}
	if result.Quarantined > 0 {
		fmt.Fprintf(
			w,
			"; quarantined %s",
			artifactSyncCount(result.Quarantined, "object"),
		)
	}
	fmt.Fprintln(w)
	for _, omission := range result.Omitted {
		reason := omission.Reason
		if omission.SessionID != "" {
			reason = omission.SessionID + ": " + reason
		}
		fmt.Fprintf(w, "  Skipped %s\n", cli.SanitizeTerminal(reason))
	}
	if result.More {
		fmt.Fprintln(
			w,
			"Artifact work remains; run the sync command again.",
		)
	}
}

func artifactSyncCount(count int, noun string) string {
	if count == 1 {
		return fmt.Sprintf("%d %s", count, noun)
	}
	return fmt.Sprintf("%d %ss", count, noun)
}
