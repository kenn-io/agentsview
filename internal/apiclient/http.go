package apiclient

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/doordash-oss/oapi-codegen-dd/v3/pkg/runtime"
	"go.kenn.io/agentsview/internal/requestsign"
)

// NewHTTPClient connects the generated API to the selected daemon transport.
func NewHTTPClient(baseURL, token string, client *http.Client) (*Client, error) {
	return newHTTPClient(baseURL, token, client, false)
}

// NewSameOriginHTTPClient connects to a saved target. Redirects stay on
// baseURL's scheme and host, and transport errors name only that origin, so
// neither the credential nor a secret in the URL path leaves the target.
func NewSameOriginHTTPClient(baseURL, token string, client *http.Client) (*Client, error) {
	return newHTTPClient(baseURL, token, SameOriginClient(baseURL, client), true)
}

func newHTTPClient(baseURL, token string, client *http.Client, redact bool) (*Client, error) {
	client, err := requestsign.ClientFromEnvironment(baseURL, client)
	if err != nil {
		return nil, err
	}
	origin, err := url.Parse(baseURL)
	if err != nil {
		return nil, err
	}
	origin.Path, origin.RawPath, origin.RawQuery, origin.Fragment = "", "", "", ""
	return NewDefaultClient(strings.TrimSuffix(baseURL, "/"), runtime.WithHTTPClient(httpTransport{client, redact}), runtime.WithRequestEditorFn(func(_ context.Context, req *http.Request) error {
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if req.Method != http.MethodGet {
			req.Header.Set("Origin", origin.String())
		}
		return nil
	}))
}

type httpTransport struct {
	*http.Client
	redact bool
}

func (c httpTransport) Do(ctx context.Context, req *http.Request) (*http.Response, error) {
	if c.redact {
		ctx = context.WithValue(ctx, sameOriginKey{}, true)
	}
	response, err := c.Client.Do(req.WithContext(ctx))
	ObserveArchiveFreshness(ctx, response)
	if err != nil && c.redact {
		err = &originError{origin: Origin(req.URL), err: err}
	}
	return response, err
}

type sameOriginKey struct{}

// SameOriginResponse reports whether response came from a NewSameOriginHTTPClient
// request, whose errors must not show the request path or response body.
func SameOriginResponse(response *http.Response) bool {
	if response == nil || response.Request == nil {
		return false
	}
	marked, _ := response.Request.Context().Value(sameOriginKey{}).(bool)
	return marked
}

// RedactSameOriginDecode replaces the text of a saved target's undecodable
// answer, which names the response's content and the decoder's offsets, with
// the request method and status. The wrapped *runtime.ResponseDecodeError stays
// reachable for errors.Is and errors.As. Other errors, and decode errors from
// explicitly selected targets, are returned unchanged.
func RedactSameOriginDecode(response *http.Response, err error) error {
	decode, ok := errors.AsType[*runtime.ResponseDecodeError](err)
	if !ok || !SameOriginResponse(response) {
		return err
	}
	return &sameOriginDecodeError{method: response.Request.Method, status: decode.StatusCode, err: err}
}

type sameOriginDecodeError struct {
	method string
	status int
	err    error
}

func (e *sameOriginDecodeError) Error() string {
	return e.method + " request: HTTP " + strconv.Itoa(e.status) + ": response could not be decoded"
}

func (e *sameOriginDecodeError) Unwrap() error { return e.err }

// originError names only the target's origin. The wrapped error keeps its
// identity and cause for errors.Is and errors.As, but its text, which can carry
// the request path, a redirect Location or other server-supplied detail, is
// never printed.
type originError struct {
	origin string
	err    error
}

func (e *originError) Error() string {
	if errors.Is(e.err, errRedirectRefused) {
		return "request to " + e.origin + ": " + errRedirectRefused.Error()
	}
	for _, stop := range []error{context.Canceled, context.DeadlineExceeded} {
		if errors.Is(e.err, stop) {
			return "request to " + e.origin + " stopped: " + stop.Error()
		}
	}
	return "request to " + e.origin + " failed"
}

func (e *originError) Unwrap() error { return e.err }

// Origin names u by scheme and host only, for errors that must not show a
// path, query or credential.
func Origin(u *url.URL) string {
	if u == nil || u.Host == "" {
		return "<redacted endpoint>"
	}
	return (&url.URL{Scheme: u.Scheme, Host: u.Host}).String()
}

const (
	ArchiveStaleHeader   = "X-Agentsview-Archive-Stale"
	ArchiveStaleWarning  = "Archive results may be stale."
	NotCollectingHeader  = "X-Agentsview-Not-Collecting"
	NotCollectingWarning = "this AgentsView server isn't collecting new sessions; newer sessions may be missing from these results."
)

// FormatArchiveWarning prefixes a warning for display.
func FormatArchiveWarning(warning string) string {
	return "Warning: " + warning
}

type archiveFreshnessKey struct{}

type archiveFreshness struct {
	stale         atomic.Bool
	notCollecting atomic.Bool
	onWarning     func(string)
}

// TrackArchiveFreshness collects warnings and calls onWarning once per kind.
func TrackArchiveFreshness(ctx context.Context, onWarning func(string)) (context.Context, func() bool) {
	freshness := &archiveFreshness{onWarning: onWarning}
	return context.WithValue(ctx, archiveFreshnessKey{}, freshness), freshness.stale.Load
}

// ArchiveWarnings returns the warnings observed in this context.
func ArchiveWarnings(ctx context.Context) []string {
	freshness, ok := ctx.Value(archiveFreshnessKey{}).(*archiveFreshness)
	if !ok {
		return nil
	}
	var warnings []string
	if freshness.stale.Load() {
		warnings = append(warnings, ArchiveStaleWarning)
	}
	if freshness.notCollecting.Load() {
		warnings = append(warnings, NotCollectingWarning)
	}
	return warnings
}

// ObserveArchiveFreshness records freshness for results, including missing records.
func ObserveArchiveFreshness(ctx context.Context, response *http.Response) {
	if response == nil || (response.StatusCode < 200 || response.StatusCode >= 300) && response.StatusCode != http.StatusNotFound {
		return
	}
	freshness, ok := ctx.Value(archiveFreshnessKey{}).(*archiveFreshness)
	if !ok {
		return
	}
	for _, item := range []struct {
		header, warning string
		seen            *atomic.Bool
	}{
		{ArchiveStaleHeader, ArchiveStaleWarning, &freshness.stale},
		{NotCollectingHeader, NotCollectingWarning, &freshness.notCollecting},
	} {
		if response.Header.Get(item.header) == "true" && item.seen.CompareAndSwap(false, true) && freshness.onWarning != nil {
			freshness.onWarning(item.warning)
		}
	}
}

// SameOriginClient returns a copy of client that follows at most ten redirects,
// each on base's scheme and host. A scheme change counts as another origin, so
// an https target never downgrades and an http target never upgrades with the
// credential attached. Default ports are compared as written.
func SameOriginClient(base string, client *http.Client) *http.Client {
	if client == nil {
		client = &http.Client{}
	}
	copied := *client
	copied.CheckRedirect = sameOriginRedirects(base)
	return &copied
}

var errRedirectRefused = errors.New("redirect to another origin refused")

func sameOriginRedirects(base string) func(*http.Request, []*http.Request) error {
	origin, _ := url.Parse(base)
	return func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		if origin == nil || !strings.EqualFold(req.URL.Scheme, origin.Scheme) || !strings.EqualFold(req.URL.Host, origin.Host) {
			return errRedirectRefused
		}
		return nil
	}
}
