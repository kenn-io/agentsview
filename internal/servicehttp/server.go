package servicehttp

import (
	"crypto/tls"
	"errors"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/apiclient"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/requestsign"
)

// Server keeps the target and its credentials together across probes,
// streaming requests and calls made after the CLI command starts serving MCP.
type Server struct {
	URL       string
	Token     string
	transport *remoteTransport
}

// NewRemoteServer uses only the saved target's trust roots and credentials.
func NewRemoteServer(remote config.RemoteConfig, tokenFile string) (Server, error) {
	base, roots, err := remote.Endpoint()
	if err != nil || base == nil {
		return Server{}, err
	}
	tr := &remoteTransport{base: base, next: http.DefaultTransport}
	if roots != nil {
		standard, ok := http.DefaultTransport.(*http.Transport)
		if !ok {
			return Server{}, errors.New("cannot apply [remote] certificate to a custom HTTP transport")
		}
		transport := standard.Clone()
		transport.TLSClientConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
		tr.next = transport
	}
	token, err := remote.ReadServerToken(tokenFile)
	if err != nil {
		return Server{}, err
	}
	if token == "" && len(remote.CredentialProvider) != 0 {
		tr.provider = &credentialProvider{
			argv: remote.CredentialProvider, endpoint: remote.URL, busy: make(chan struct{}, 1),
		}
	}
	return Server{URL: remote.URL, Token: token, transport: tr}, nil
}

func (s Server) Client(timeout time.Duration) *http.Client {
	client := &http.Client{Timeout: timeout}
	if s.transport != nil {
		client.Transport = s.transport
		client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	}
	return client
}

func (s Server) APIClient(timeout time.Duration) (*apiclient.Client, error) {
	return apiclient.NewHTTPClient(s.URL, s.Token, s.Client(timeout))
}

type remoteTransport struct {
	base     *url.URL
	next     http.RoundTripper
	provider *credentialProvider
}

// WithRequestSigner leaves the shared transport unchanged. Only this client
// signs the request after RoundTrip has chosen its bearer token.
func (tr *remoteTransport) WithRequestSigner(signer *requestsign.Signer) (http.RoundTripper, error) {
	next, err := signer.Transport(tr.next)
	if err != nil {
		return nil, err
	}
	signed := *tr
	signed.next = next
	return &signed, nil
}

func (tr *remoteTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	lease, err := tr.authorize(req)
	if err != nil {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, err
	}
	if lease != nil {
		req = req.Clone(req.Context())
		req.Header.Set("Authorization", "Bearer "+lease.Credential.Token)
	}
	resp, err := tr.next.RoundTrip(req)
	// Do not replay the request. A late 401 only invalidates the credential
	// that this call used, even if another call has already renewed it.
	if lease != nil && resp != nil && resp.StatusCode == http.StatusUnauthorized {
		lease.rejected.Store(true)
	}
	return resp, err
}

func (tr *remoteTransport) authorize(req *http.Request) (*providerLease, error) {
	if req.URL.Scheme != tr.base.Scheme || req.URL.Host != tr.base.Host || req.URL.User != nil ||
		req.Host != "" && req.Host != tr.base.Host ||
		!strings.HasPrefix(path.Clean(req.URL.Path), strings.TrimRight(tr.base.Path, "/")+"/") {
		return nil, errors.New("request outside configured remote")
	}
	if tr.provider == nil || req.Header.Get("Authorization") != "" {
		return nil, nil
	}
	return tr.provider.credential(req.Context())
}
