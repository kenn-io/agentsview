package extract

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/httputil"
)

// ErrModelServerRefusedKey marks a model list the server refused for a
// missing or wrong API key.
var ErrModelServerRefusedKey = errors.New("model server refused the API key")

// ErrModelServerUnreachable marks a model list request that never got an
// answer.
var ErrModelServerUnreachable = errors.New("model server unreachable")

// CallFailure is why a call to a model server failed, in terms a person can
// act on.
type CallFailure int

const (
	// CallRejected means the server answered, but the model can't do the job.
	CallRejected CallFailure = iota
	CallUnreachable
	CallRefusedKey
	CallBusy
)

// ClassifyCallFailure sorts a ListModels or DistillWithRecovery error.
func ClassifyCallFailure(err error) CallFailure {
	switch {
	case errors.Is(err, ErrModelServerRefusedKey):
		return CallRefusedKey
	case errors.Is(err, ErrModelServerUnreachable):
		return CallUnreachable
	}
	if rejection, ok := errors.AsType[*requestStatusError](err); ok &&
		(rejection.status == http.StatusUnauthorized || rejection.status == http.StatusForbidden) {
		return CallRefusedKey
	}
	if transient, ok := errors.AsType[*transientError](err); ok {
		switch {
		case transient.unreachable:
			return CallUnreachable
		case transient.status != 0:
			return CallBusy
		}
	}
	return CallRejected
}

// ListModels returns the sorted model IDs the server offers at GET /models.
// It reuses the extraction client's redirect refusal and keeps credentials
// out of errors.
func (c *Client) ListModels(ctx context.Context) ([]string, error) {
	endpoint, err := c.routeURL("/models")
	if err != nil {
		return nil, err
	}
	redacted := config.RedactedEndpoint(endpoint.String())
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("invalid endpoint %s", redacted)
	}
	if c.APIKey != "" {
		request.Header.Set("Authorization", "Bearer "+c.APIKey)
	}
	response, err := c.httpClient().Do(request)
	if err != nil {
		// url.Error echoes the request URL, which can carry credentials.
		if urlErr, ok := errors.AsType[*url.Error](err); ok {
			err = urlErr.Err
		}
		if errors.Is(err, errRedirectRefused) {
			if c.credentialedEndpoint() {
				err = errRedirectRefused
			}
			return nil, fmt.Errorf("could not reach %s: %w", redacted, err)
		}
		return nil, fmt.Errorf("%w: could not reach %s: %w", ErrModelServerUnreachable, redacted, err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden {
		return nil, fmt.Errorf("%w (%s returned HTTP %d)", ErrModelServerRefusedKey, redacted, response.StatusCode)
	}
	if response.StatusCode != http.StatusOK {
		statusErr := fmt.Errorf("%s returned HTTP %d", redacted, response.StatusCode)
		if httputil.IsTransientStatus(response.StatusCode) {
			return nil, &transientError{err: statusErr, status: response.StatusCode}
		}
		return nil, statusErr
	}
	var body struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.UnmarshalRead(io.LimitReader(response.Body, maxResponseBodyBytes), &body); err != nil {
		return nil, fmt.Errorf("%s did not return a model list", redacted)
	}
	models := make([]string, 0, len(body.Data))
	for _, model := range body.Data {
		models = append(models, model.ID)
	}
	slices.Sort(models)
	return models, nil
}
