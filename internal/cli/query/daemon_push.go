package query

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"

	"github.com/doordash-oss/oapi-codegen-dd/v3/pkg/runtime"
	"go.kenn.io/agentsview/internal/apiclient"
	"go.kenn.io/agentsview/internal/cli/daemonctl"
	"go.kenn.io/agentsview/internal/cli/vectors"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/server"
	"go.kenn.io/agentsview/internal/storage"
)

// daemonPushOperation invokes one generated streaming daemon operation and
// returns its raw response parts so PostDaemonPush can decode them
// uniformly. Every daemon push route has one; the generated client has no
// path parameter for the backend name, so each registered replica maps its
// Name() to its generated operation in replicaPushOperations.
type daemonPushOperation func(
	ctx context.Context, api *apiclient.Client, body *apiclient.DaemonPushRequest,
) (*http.Response, []byte, *runtime.Stream[[]byte], error)

// replicaPushOperations maps a replica's Name() to its generated daemon push
// operation. Adding a replica means regenerating the API client and adding
// its entry here.
var replicaPushOperations = map[string]daemonPushOperation{
	"pg": func(
		ctx context.Context, api *apiclient.Client, body *apiclient.DaemonPushRequest,
	) (*http.Response, []byte, *runtime.Stream[[]byte], error) {
		response, err := api.PostAPIV1PushPgStreamWithResponse(
			ctx, &apiclient.PostAPIV1PushPgRequestOptions{Body: body},
		)
		if response == nil {
			return nil, nil, nil, err
		}
		return response.HTTPResponse, response.Body, response.Stream200, nil
	},
	"clickhouse": func(
		ctx context.Context, api *apiclient.Client, body *apiclient.DaemonPushRequest,
	) (*http.Response, []byte, *runtime.Stream[[]byte], error) {
		response, err := api.PostAPIV1PushClickhouseStreamWithResponse(
			ctx, &apiclient.PostAPIV1PushClickhouseRequestOptions{Body: body},
		)
		if response == nil {
			return nil, nil, nil, err
		}
		return response.HTTPResponse, response.Body, response.Stream200, nil
	},
}

func ReplicaPushOperation(name string) (daemonPushOperation, error) {
	operation, ok := replicaPushOperations[name]
	if !ok {
		return nil, fmt.Errorf(
			"replica backend %q has no daemon push operation; "+
				"regenerate the API client and register it in replicaPushOperations",
			name,
		)
	}
	return operation, nil
}

func startupSyncOperation(
	ctx context.Context, api *apiclient.Client, _ *apiclient.DaemonPushRequest,
) (*http.Response, []byte, *runtime.Stream[[]byte], error) {
	response, err := api.PostAPIV1SyncStreamWithResponse(
		ctx, &apiclient.PostAPIV1SyncRequestOptions{
			Query: &apiclient.PostAPIV1SyncQuery{Wait: new(true), StartupOnly: new(true)},
		},
	)
	if response == nil {
		return nil, nil, nil, err
	}
	return response.HTTPResponse, response.Body, response.Stream200, nil
}

// PostDaemonPush delegates a push to the local daemon. It negotiates an SSE
// response so the daemon can stream per-phase progress while the push runs;
// each progress event is decoded as P and handed to onProgress (which may be
// nil). A plain JSON response — the daemon streams only when it can flush —
// is decoded directly as the result T.
func PostDaemonPush[T, P any](
	ctx context.Context,
	tr daemonctl.Transport,
	authToken string,
	operation daemonPushOperation,
	body apiclient.DaemonPushRequest,
	onProgress func(P),
) (T, error) {
	var zero T
	body = daemonPushRequestForCapabilities(tr, body)
	for {
		api, err := apiclient.NewHTTPClient(tr.URL, authToken, &http.Client{Timeout: 0})
		if err != nil {
			return zero, err
		}
		resp, payload, stream, err := operation(ctx, api, &body)
		if resp == nil {
			return zero, storage.PushNotStartedError{Err: err}
		}
		if resp.StatusCode != http.StatusOK {
			msg := payload
			_ = resp.Body.Close()
			if body.WatchBatch != nil &&
				daemonRejectsPushFields(resp.StatusCode, msg, "watch_batch", "watch_recovery") {
				body.WatchBatch = nil
				body.WatchRecovery = nil
				continue
			}
			if body.NoSourceSync != nil && daemonRejectsPushFields(resp.StatusCode, msg, "no_source_sync") {
				body.NoSourceSync = nil
				continue
			}
			return zero, daemonPushError(
				errors.New(vectors.DaemonErrorMessage(resp.StatusCode, msg)), msg, false,
			)
		}
		defer resp.Body.Close()
		if strings.HasPrefix(
			resp.Header.Get("Content-Type"), "text/event-stream",
		) {
			return ConsumeDaemonPushEvents[T](stream, onProgress)
		}
		var out T
		if err := json.Unmarshal(payload, &out); err != nil {
			return zero, err
		}
		return out, nil
	}
}

func daemonPushRequestForCapabilities(
	tr daemonctl.Transport, body apiclient.DaemonPushRequest,
) apiclient.DaemonPushRequest {
	if body.WatchBatch != nil && tr.Runtime != nil && tr.Runtime.API > 0 &&
		tr.Runtime.API < server.ScopedWatchPushAPIVersion {
		body.WatchBatch = nil
		body.WatchRecovery = nil
	}
	if tr.Runtime != nil && tr.Runtime.API > 0 && tr.Runtime.API < server.ArchiveWatchPushAPIVersion {
		body.NoSourceSync = nil
	}
	return body
}

func daemonRejectsPushFields(status int, body []byte, fields ...string) bool {
	if status != http.StatusBadRequest && status != http.StatusUnprocessableEntity {
		return false
	}
	message := strings.ToLower(string(body))
	unknown := strings.Contains(message, "unexpected") ||
		strings.Contains(message, "unknown") ||
		strings.Contains(message, "additional") ||
		strings.Contains(message, "not allowed")
	if !unknown {
		return false
	}
	for _, field := range fields {
		if strings.Contains(message, field) {
			return true
		}
	}
	return false
}

// ConsumeDaemonPushEvents applies daemon progress and terminal events decoded
// by the generated client's stream. A stream that ends without a done or
// error event counts as a push that never started, so a watch keeps its
// --full request, unless the daemon reported that its sync rebuilt the
// archive: every replica pushes in full after that.
func ConsumeDaemonPushEvents[T, P any](stream *runtime.Stream[[]byte], onProgress func(P)) (T, error) {
	var result, zero T
	var done, rebuilt bool
	var pushErr error
	defer stream.Close()
	for stream.Next() {
		frame := stream.Event()
		if len(frame.Data) == 0 {
			continue
		}
		switch frame.Type {
		case "done", "report":
			if err := json.Unmarshal(frame.Data, &result); err != nil {
				return zero, fmt.Errorf("decoding daemon push result: %w", err)
			}
			done = true
		case "indexing":
			ReportImportIndexing()
		case "progress":
			var phase struct{ Phase string }
			if json.Unmarshal(frame.Data, &phase) == nil &&
				phase.Phase == storage.PushPhaseRebuilt {
				rebuilt = true
			}
			if onProgress != nil {
				var progress P
				if err := json.Unmarshal(frame.Data, &progress); err != nil {
					return zero, fmt.Errorf("decoding daemon push progress: %w", err)
				}
				onProgress(progress)
			}
		default:
			var apiErr apiclient.APIErrorResponse
			if err := json.Unmarshal(frame.Data, &apiErr); err == nil && apiErr.ErrorData != "" {
				pushErr = daemonPushError(errors.New(apiErr.ErrorData), frame.Data, true)
			} else {
				pushErr = fmt.Errorf("daemon push error: %s", frame.Data)
			}
		}
	}
	if err := stream.Err(); err != nil {
		return zero, startedIf(rebuilt, err)
	}
	if pushErr != nil {
		return zero, pushErr
	}
	if !done {
		return zero, startedIf(rebuilt, errors.New("daemon push response missing done event"))
	}
	return result, nil
}

// daemonDataVersionTooNewError preserves the daemon's formatted error text
// while letting callers recognize *db.DataVersionTooNewError via errors.As /
// db.IsDataVersionTooNew across the HTTP/SSE transport boundary.
type daemonDataVersionTooNewError struct {
	message string
	cause   *db.DataVersionTooNewError
}

func (e *daemonDataVersionTooNewError) Error() string { return e.message }
func (e *daemonDataVersionTooNewError) Unwrap() error { return e.cause }

// daemonPushError marks err as a push that never started when the daemon's
// error body sets push_started to false. Older daemons omit the field; then
// startedByDefault decides. A rejected request never started a push, and an
// error streamed after the daemon accepted the push may come from one that
// did. It also restores *db.DataVersionTooNewError when the daemon sends
// machine-readable version-mismatch metadata.
func daemonPushError(err error, body []byte, startedByDefault bool) error {
	var status struct {
		PushStarted       *bool `json:"push_started"`
		DataVersionTooNew *struct {
			DatabaseVersion int `json:"database_version"`
			BinaryVersion   int `json:"binary_version"`
		} `json:"data_version_too_new"`
	}
	started := startedByDefault
	if json.Unmarshal(body, &status) == nil {
		if status.PushStarted != nil {
			started = *status.PushStarted
		}
		if status.DataVersionTooNew != nil && status.DataVersionTooNew.DatabaseVersion > 0 {
			err = &daemonDataVersionTooNewError{
				message: err.Error(),
				cause: &db.DataVersionTooNewError{
					DatabaseVersion: status.DataVersionTooNew.DatabaseVersion,
					BinaryVersion:   status.DataVersionTooNew.BinaryVersion,
				},
			}
		}
	}
	return startedIf(started, err)
}

// startedIf marks err as a push that never started unless started is set.
func startedIf(started bool, err error) error {
	if started {
		return err
	}
	return storage.PushNotStartedError{Err: err}
}

func ReportImportIndexing() { fmt.Fprint(os.Stderr, "\rRebuilding search index...   ") }
