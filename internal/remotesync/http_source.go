package remotesync

import (
	"compress/gzip"
	"context"
	"crypto/tls"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"strings"
	"sync"
	"time"

	"go.kenn.io/agentsview/internal/apiclient"
	"go.kenn.io/agentsview/internal/parser"
)

// HTTPSource fetches remote sync data from a remote agentsview daemon.
type HTTPSource struct {
	URL    string
	Token  string
	Client *http.Client
}

type invalidTargetsError struct{ err error }

func (e *invalidTargetsError) Error() string { return fmt.Sprintf("decode remote targets: %v", e.err) }
func (e *invalidTargetsError) Unwrap() error { return e.err }
func (e *invalidTargetsError) FailureSummary() string {
	return "remote sync failed: invalid targets response from the remote daemon"
}

// httpConnectTimeout bounds connecting to a remote daemon, matching the SSH
// transport's ConnectTimeout. An offline host often drops packets rather
// than refusing, so without it every sync would wait the default 30 seconds.
const httpConnectTimeout = 10 * time.Second

// httpIdleTimeout frees the local sync lock after a few minutes of silence,
// allowing time for a remote to build its manifest or stage its snapshot.
const httpIdleTimeout = 3 * time.Minute

// defaultHTTPClient has no overall timeout: archive responses can stream for
// hours. Only silence is bounded, and ctx governs their lifetime.
var defaultHTTPClient = newHTTPClient(httpIdleTimeout)

func newHTTPClient(idle time.Duration) *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	dialer := &net.Dialer{
		Timeout:   httpConnectTimeout,
		KeepAlive: 30 * time.Second,
	}
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := dialer.DialContext(ctx, network, address)
		if err != nil {
			return nil, err
		}
		return &idleConn{Conn: conn, idle: idle}, nil
	}
	return &http.Client{Transport: idleTransport{transport}}
}

type idleTransport struct {
	transport *http.Transport
}

func (t idleTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	transport := t.transport
	if req.URL.Scheme == "https" {
		// HTTP/2 multiplexes requests, so give each HTTPS request its own
		// transport and connection before applying a connection deadline.
		transport = t.transport.Clone()
		transport.DisableKeepAlives = true
	}
	var conn *idleConn
	// A pooled connection may already have a pending read. Give each request
	// a fresh wait once, without letting its upload extend that wait.
	trace := &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) {
		c := info.Conn
		for {
			tlsConn, ok := c.(*tls.Conn)
			if !ok {
				break
			}
			c = tlsConn.NetConn()
		}
		conn = c.(*idleConn)
		conn.setActive(true)
	}}
	resp, err := transport.RoundTrip(req.Clone(httptrace.WithClientTrace(req.Context(), trace)))
	// net/http can replace a read timeout with a write error or flatten it
	// while parsing headers.
	if err != nil && conn != nil && req.Context().Err() == nil {
		conn.mu.Lock()
		if conn.readErr != nil {
			err = conn.readErr
		}
		conn.mu.Unlock()
	}
	if err == nil && req.URL.Scheme == "https" {
		conn.setActive(false)
		resp.Body = &idleBody{ReadCloser: resp.Body, conn: conn} //nolint:nilaway // A successful transport returns a response.
	}
	return resp, err
}

type idleConn struct {
	net.Conn
	idle    time.Duration
	mu      sync.Mutex
	paused  bool
	readErr error
}

func (c *idleConn) Read(p []byte) (int, error) {
	c.mu.Lock()
	if !c.paused {
		_ = c.SetReadDeadline(time.Now().Add(c.idle))
	}
	c.mu.Unlock()
	n, err := c.Conn.Read(p)
	if netErr, ok := errors.AsType[net.Error](err); ok && netErr.Timeout() {
		c.mu.Lock()
		c.readErr = err
		c.mu.Unlock()
	}
	return n, err
}

func (c *idleConn) setActive(active bool) {
	c.mu.Lock() //nolint:nilaway // Successful HTTP transport requests invoke GotConn before setActive.
	defer c.mu.Unlock()
	c.paused = !active
	deadline := time.Time{}
	if active {
		deadline = time.Now().Add(c.idle)
	}
	_ = c.SetReadDeadline(deadline)
}

type idleBody struct {
	io.ReadCloser
	conn *idleConn
}

func (b *idleBody) Read(p []byte) (int, error) {
	b.conn.setActive(true)
	defer b.conn.setActive(false)
	return b.ReadCloser.Read(p)
}

func (s HTTPSource) client() *http.Client {
	if s.Client != nil {
		return s.Client
	}
	return defaultHTTPClient
}

// Archive requests an archive and returns its body once the daemon accepts.
func (s HTTPSource) Archive(ctx context.Context, request ArchiveRequest) (*ArchiveStream, error) {
	resp, err := s.requestArchive(ctx, request)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		defer resp.Body.Close()
		return nil, httpStatusError(resp)
	}
	if err := ValidateProtocolHeader(resp.Header); err != nil {
		_ = resp.Body.Close()
		return nil, err
	}
	// The daemon negotiates zstd or gzip from Accept-Encoding. Extraction
	// rejects any other value, so it is passed through unchanged.
	return &ArchiveStream{
		Body:     resp.Body,
		Encoding: ArchiveEncoding(resp.Header.Get("Content-Encoding")),
		Size:     positiveContentLength(resp.ContentLength),
	}, nil
}

func positiveContentLength(n int64) int64 {
	if n > 0 {
		return n
	}
	return 0
}

func (s HTTPSource) Manifest(
	ctx context.Context, targets TargetSet, visit func(ManifestEntry) error,
) (bool, error) {
	body := generatedTargets(targets)
	resp, err := apiclient.RawRequest(s.URL, s.client(), func(api *apiclient.Client) error {
		_, err := api.PostAPIV1RemoteSyncManifestWithResponse(ctx, &apiclient.PostAPIV1RemoteSyncManifestRequestOptions{Body: &body})
		return err
	}, s.transferHeaders)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotImplemented {
		if err := ValidateProtocolHeader(resp.Header); err != nil {
			return false, err
		}
		return false, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return false, httpStatusError(resp)
	}
	if err := ValidateProtocolHeader(resp.Header); err != nil {
		return false, err
	}
	bodyReader := &httpBodyReader{r: resp.Body}
	reader := io.Reader(bodyReader)
	if resp.Header.Get("Content-Encoding") == "gzip" {
		gz, err := gzip.NewReader(bodyReader)
		if err != nil {
			if bodyReader.err != nil {
				err = bodyReader.err
			}
			return false, fmt.Errorf("decode manifest gzip: %w", err)
		}
		defer gz.Close()
		reader = gz
	}
	// A visit failure is the collector's own and keeps its error.
	var visitErr error
	err = DecodeManifest(reader, func(entry ManifestEntry) error {
		visitErr = visit(entry)
		return visitErr
	})
	if visitErr != nil {
		return false, visitErr
	}
	if err != nil {
		if bodyReader.err != nil {
			err = bodyReader.err
		}
		return false, fmt.Errorf("decode remote manifest: %w", err)
	}
	return true, nil
}

func (s HTTPSource) Targets(
	ctx context.Context,
) (TargetSet, error) {
	resp, err := apiclient.RawRequest(s.URL, s.client(), func(api *apiclient.Client) error {
		_, err := api.GetAPIV1RemoteSyncTargetsWithResponse(ctx, &apiclient.GetAPIV1RemoteSyncTargetsRequestOptions{})
		return err
	}, s.transferHeaders)
	if err != nil {
		return TargetSet{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return TargetSet{}, httpStatusError(resp)
	}
	if err := ValidateProtocolHeader(resp.Header); err != nil {
		return TargetSet{}, err
	}
	var targets TargetSet
	bodyReader := &httpBodyReader{r: resp.Body}
	if err := json.UnmarshalRead(bodyReader, &targets); err != nil {
		if bodyReader.err != nil {
			return TargetSet{}, fmt.Errorf("decode remote targets: %w", bodyReader.err)
		}
		return TargetSet{}, &invalidTargetsError{err: err}
	}
	return targets, nil
}

// OriginMetadata implements OriginMetadataSource over HTTP.
func (s HTTPSource) OriginMetadata(
	ctx context.Context, request OriginMetadataRequest,
) (OriginMetadataResponse, error) {
	body := apiclient.RemotesyncOriginMetadataRequest{}
	if id := strings.TrimSpace(request.DatabaseID); id != "" {
		body.DatabaseID = &id
	}
	if request.AfterRevision > 0 {
		rev := request.AfterRevision
		body.AfterRevision = &rev
	}
	resp, err := apiclient.RawRequest(s.URL, s.client(), func(api *apiclient.Client) error {
		_, err := api.PostAPIV1RemoteSyncOriginMetadataWithResponse(
			ctx, &apiclient.PostAPIV1RemoteSyncOriginMetadataRequestOptions{Body: &body},
		)
		return err
	}, s.transferHeaders)
	if err != nil {
		return OriginMetadataResponse{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound ||
		resp.StatusCode == http.StatusMethodNotAllowed ||
		resp.StatusCode == http.StatusNotImplemented {
		return OriginMetadataResponse{}, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return OriginMetadataResponse{}, httpStatusError(resp)
	}
	if err := ValidateProtocolHeader(resp.Header); err != nil {
		return OriginMetadataResponse{}, err
	}
	bodyReader := &httpBodyReader{r: resp.Body}
	reader := io.Reader(bodyReader)
	if resp.Header.Get("Content-Encoding") == "gzip" {
		gz, err := gzip.NewReader(bodyReader)
		if err != nil {
			if bodyReader.err != nil {
				err = bodyReader.err
			}
			return OriginMetadataResponse{}, fmt.Errorf("decode origin metadata gzip: %w", err)
		}
		defer gz.Close()
		reader = gz
	}
	var metadata OriginMetadataResponse
	if err := json.UnmarshalRead(reader, &metadata); err != nil {
		if bodyReader.err != nil {
			err = bodyReader.err
		}
		return OriginMetadataResponse{}, fmt.Errorf("decode remote origin metadata: %w", err)
	}
	return metadata, nil
}

func (s HTTPSource) transferHeaders(_ context.Context, req *http.Request) error {
	if s.Token != "" {
		req.Header.Set("Authorization", "Bearer "+s.Token)
	}
	SetProtocolHeader(req.Header)
	if req.Method == http.MethodPost {
		req.Header.Set("Accept-Encoding", "zstd, gzip")
	}
	return nil
}

func generatedProviderPaths(paths map[parser.AgentType][]string) map[string][]string {
	result := make(map[string][]string, len(paths))
	for provider, paths := range paths {
		result[string(provider)] = paths
	}
	return result
}

func generatedTargets(targets TargetSet) apiclient.RemotesyncTargetSet {
	return apiclient.RemotesyncTargetSet{
		Dirs: generatedProviderPaths(targets.Dirs), Files: generatedProviderPaths(targets.Files),
		ProviderExtraFiles: generatedProviderPaths(targets.ProviderExtraFiles), ExtraFiles: targets.ExtraFiles,
		CodexIndexFiles: targets.CodexIndexFiles, CodexHomeRoots: generatedCodexTargets(targets.CodexHomeRoots), ForbiddenRoots: targets.ForbiddenRoots,
	}
}

func generatedCodexTargets(homes map[string]CodexHomeRoots) map[string]apiclient.RemotesyncCodexHomeRoots {
	result := make(map[string]apiclient.RemotesyncCodexHomeRoots, len(homes))
	for home, roots := range homes {
		var converted apiclient.RemotesyncCodexHomeRoots
		if roots.Sessions != "" {
			converted.Sessions = new(roots.Sessions)
		}
		if roots.ArchivedSessions != "" {
			converted.ArchivedSessions = new(roots.ArchivedSessions)
		}
		result[home] = converted
	}
	return result
}

func generatedArchiveRequest(request ArchiveRequest) apiclient.RemotesyncArchiveRequest {
	targets := generatedTargets(request.TargetSet)
	body := apiclient.RemotesyncArchiveRequest{
		Dirs: targets.Dirs, Files: targets.Files, ProviderExtraFiles: targets.ProviderExtraFiles,
		ExtraFiles: targets.ExtraFiles, CodexIndexFiles: targets.CodexIndexFiles, CodexHomeRoots: targets.CodexHomeRoots, ForbiddenRoots: targets.ForbiddenRoots,
	}
	if request.DeltaFiles != nil {
		body.DeltaFiles = new(request.DeltaFiles)
	}
	for _, base := range request.DeltaAppends {
		body.DeltaAppends = append(body.DeltaAppends, apiclient.RemotesyncDeltaAppend{
			Path: base.Path, Offset: base.Offset, TailSha256: base.TailSHA256,
		})
	}
	return body
}

func (s HTTPSource) requestArchive(
	ctx context.Context, request ArchiveRequest,
) (*http.Response, error) {
	body := generatedArchiveRequest(request)
	return apiclient.RawRequest(s.URL, s.client(), func(api *apiclient.Client) error {
		_, err := api.PostAPIV1RemoteSyncArchiveWithResponse(ctx, &apiclient.PostAPIV1RemoteSyncArchiveRequestOptions{Body: &body})
		return err
	}, s.transferHeaders)
}

// StatusError reports a non-2xx response from a remote daemon's
// remote-sync endpoints. Detail carries the (untrusted) response
// body for local logs; user-facing summaries should rely on Code.
type StatusError struct {
	Code   int
	Status string
	Detail string
}

func (e *StatusError) Error() string {
	msg := e.Detail
	if msg == "" {
		msg = e.Status
	}
	return fmt.Sprintf("remote sync %s: %s", e.Status, msg)
}

func httpStatusError(resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return &StatusError{
		Code:   resp.StatusCode,
		Status: resp.Status,
		Detail: strings.TrimSpace(string(body)),
	}
}
