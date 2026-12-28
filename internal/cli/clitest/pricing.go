package clitest

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"go.kenn.io/agentsview/internal/pricing/catalog"
)

// PricingCatalogTransport serves fixed catalogs and records fetch attempts.
type PricingCatalogTransport struct {
	Requests chan *http.Request
	Fail     func(*http.Request) bool
	Before   func(*http.Request)
}

func (t PricingCatalogTransport) RoundTrip(
	req *http.Request,
) (*http.Response, error) {
	if t.Requests != nil {
		t.Requests <- req
	}
	if t.Before != nil {
		t.Before(req)
	}
	if err := req.Context().Err(); err != nil {
		return nil, err
	}
	if t.Fail != nil && t.Fail(req) {
		return nil, errors.New("simulated pricing catalog transport failure")
	}
	var body string
	switch req.URL.String() {
	case "https://raw.githubusercontent.com/pydantic/genai-prices/main/prices/new_data/v2/data.json":
		// GenAI Prices rejects catalogs without providers.
		body = `[{
			"id": "test-provider",
			"model_match": {"starts_with": "test-model"},
			"models": [{
				"id": "test-model",
				"match": {"equals": "test-model"},
				"prices": {"input_mtok": 1}
			}]
		}]`
	case "https://raw.githubusercontent.com/BerriAI/litellm/main/model_prices_and_context_window.json":
		body = `{
			"scheduled-model": {
				"input_cost_per_token": 0.000002,
				"litellm_provider": "test"
			}
		}`
	case "https://openrouter.ai/api/v1/models":
		body = `{"data": []}`
	default:
		return nil, fmt.Errorf("unexpected pricing URL: %s", req.URL)
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(body)),
	}, nil
}

func WithPricingCatalogTransport(t *testing.T, transport http.RoundTripper) {
	t.Helper()
	original := http.DefaultTransport
	originalCatalog := catalog.Transport
	http.DefaultTransport = transport
	catalog.Transport = transport
	t.Cleanup(func() {
		http.DefaultTransport = original
		catalog.Transport = originalCatalog
	})
}
