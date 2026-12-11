package apiclient

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"

	"github.com/doordash-oss/oapi-codegen-dd/v3/pkg/runtime"
	"go.kenn.io/agentsview/internal/requestsign"
)

// NewHTTPClient connects the generated API to the selected daemon transport.
// Redirects are restricted to baseURL's scheme and host so credentials never
// downgrade or cross origins.
func NewHTTPClient(baseURL, token string, client *http.Client) (*Client, error) {
	if client == nil {
		client = &http.Client{}
	}
	copied := *client
	if copied.CheckRedirect == nil {
		copied.CheckRedirect = SameOriginCheckRedirect(baseURL)
	}
	client, err := requestsign.ClientFromEnvironment(baseURL, &copied)
	if err != nil {
		return nil, err
	}
	origin, err := url.Parse(baseURL)
	if err != nil {
		return nil, err
	}
	origin.Path, origin.RawPath, origin.RawQuery, origin.Fragment = "", "", "", ""
	return NewDefaultClient(strings.TrimSuffix(baseURL, "/"), runtime.WithHTTPClient(httpTransport{client}), runtime.WithRequestEditorFn(func(_ context.Context, req *http.Request) error {
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if req.Method != http.MethodGet {
			req.Header.Set("Origin", origin.String())
		}
		return nil
	}))
}

type httpTransport struct{ *http.Client }

func (c httpTransport) Do(ctx context.Context, req *http.Request) (*http.Response, error) {
	response, err := c.Client.Do(req.WithContext(ctx))
	ObserveArchiveFreshness(ctx, response)
	return response, err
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

var errRedirectRefused = errors.New("redirect to another origin refused")

// SameOriginCheckRedirect returns a CheckRedirect policy that follows at most
// ten redirects, each on base's exact scheme and host without userinfo.
func SameOriginCheckRedirect(base string) func(*http.Request, []*http.Request) error {
	origin, err := url.Parse(base)
	return func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		if err != nil || origin == nil || origin.Scheme == "" || origin.Host == "" ||
			req.URL.User != nil ||
			!strings.EqualFold(req.URL.Scheme, origin.Scheme) ||
			!strings.EqualFold(req.URL.Host, origin.Host) {
			return errRedirectRefused
		}
		return nil
	}
}
