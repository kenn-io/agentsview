package query

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/apiclient"
	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/cli/daemonctl"
	"go.kenn.io/agentsview/internal/cli/runtimestate"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/server"
	"go.kenn.io/agentsview/internal/storage"
)

func TestParseDaemonPushSSE(t *testing.T) {
	stream := func(events ...string) string {
		return strings.Join(events, "")
	}
	progressEvent := `event: progress` + "\n" +
		`data: {"SessionsDone":3,"SessionsTotal":10}` + "\n\n"
	doneEvent := `event: done` + "\n" +
		`data: {"SessionsPushed":10,"MessagesPushed":42}` + "\n\n"

	t.Run("progress then done", func(t *testing.T) {
		var progress []storage.PushProgress
		result, err := ConsumeDaemonPushEvents[storage.PushResult](clitest.DaemonEventStream(strings.NewReader(stream(progressEvent, doneEvent))),
			func(p storage.PushProgress) { progress = append(progress, p) },
		)
		require.NoError(t, err)
		assert.Equal(t, 10, result.SessionsPushed)
		assert.Equal(t, 42, result.MessagesPushed)
		require.Len(t, progress, 1)
		assert.Equal(t, 3, progress[0].SessionsDone)
		assert.Equal(t, 10, progress[0].SessionsTotal)
	})

	t.Run("nil onProgress is safe", func(t *testing.T) {
		result, err := ConsumeDaemonPushEvents[storage.PushResult, storage.PushProgress](clitest.DaemonEventStream(strings.NewReader(stream(progressEvent, doneEvent))), nil)
		require.NoError(t, err)
		assert.Equal(t, 10, result.SessionsPushed)
	})

	t.Run("error event fails the push", func(t *testing.T) {
		errEvent := "event: error\n" + `data: {"error":"schema: boom"}` + "\n\n"
		_, err := ConsumeDaemonPushEvents[storage.PushResult, storage.PushProgress](clitest.DaemonEventStream(strings.NewReader(stream(progressEvent, errEvent))), nil)
		require.Error(t, err)
		assert.Equal(t, "schema: boom", err.Error())
	})

	t.Run("stream without done event fails", func(t *testing.T) {
		_, err := ConsumeDaemonPushEvents[storage.PushResult, storage.PushProgress](clitest.DaemonEventStream(strings.NewReader(stream(progressEvent))), nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "missing done event")
	})

	// A dropped stream keeps a --full request unless the daemon rebuilt the
	// archive, after which every mirror pushes in full.
	t.Run("stream that ends tells whether the archive was rebuilt", func(t *testing.T) {
		waitingEvent := "event: progress\n" + `data: {"Phase":"waiting"}` + "\n\n"
		rebuiltEvent := "event: progress\n" + `data: {"Phase":"rebuilt"}` + "\n\n"
		for _, tt := range []struct {
			name    string
			events  []string
			started bool
		}{
			{"while waiting", []string{waitingEvent}, false},
			{"during a copy", []string{waitingEvent, progressEvent}, false},
			{"after a rebuild", []string{waitingEvent, rebuiltEvent, progressEvent}, true},
		} {
			t.Run(tt.name, func(t *testing.T) {
				_, err := ConsumeDaemonPushEvents[storage.PushResult, storage.PushProgress](
					clitest.DaemonEventStream(strings.NewReader(stream(tt.events...))), nil,
				)
				require.ErrorContains(t, err, "missing done event")
				_, notStarted := errors.AsType[storage.PushNotStartedError](err)
				assert.Equal(t, tt.started, !notStarted)
			})
		}
	})

	t.Run("terminal report can exceed ten mebibytes", func(t *testing.T) {
		type largeReport struct {
			ProjectMetadata string `json:"project_metadata"`
		}
		metadata := strings.Repeat("x", 10*1024*1024+1)
		reportEvent := "event: report\ndata: {\"project_metadata\":\"" +
			metadata + "\"}\n\n"

		result, err := ConsumeDaemonPushEvents[largeReport, struct{}](clitest.DaemonEventStream(strings.NewReader(reportEvent)), nil)
		require.NoError(t, err)
		assert.Equal(t, metadata, result.ProjectMetadata)
	})
}

// TestPostDaemonPushConsumesSSE pins the daemon-delegated push end to end
// against a stub daemon that streams SSE: progress events reach the callback
// and the done event becomes the returned result.
func TestPostDaemonPushConsumesSSE(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "/api/v1/push/pg", r.URL.Path)
			assert.Contains(t, r.Header.Get("Accept"), "text/event-stream")
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(
				"event: progress\ndata: {\"SessionsDone\":1,\"SessionsTotal\":2}\n\n" +
					"event: done\ndata: {\"SessionsPushed\":2}\n\n"))
		}))
	t.Cleanup(ts.Close)

	var progress []storage.PushProgress
	result, err := PostDaemonPush[storage.PushResult](
		t.Context(), daemonctl.Transport{URL: ts.URL}, "", replicaPushOperations["pg"],
		apiclient.DaemonPushRequest{},
		func(p storage.PushProgress) { progress = append(progress, p) },
	)
	require.NoError(t, err)
	assert.Equal(t, 2, result.SessionsPushed)
	require.Len(t, progress, 1)
	assert.Equal(t, 1, progress[0].SessionsDone)
}

// TestPostDaemonPushJSONFallback pins compatibility with a daemon that
// answers with a plain JSON body instead of an event stream.
func TestPostDaemonPushJSONFallback(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"SessionsPushed":7}`))
		}))
	t.Cleanup(ts.Close)

	result, err := PostDaemonPush[storage.PushResult, storage.PushProgress](
		t.Context(), daemonctl.Transport{URL: ts.URL}, "", replicaPushOperations["pg"],
		apiclient.DaemonPushRequest{}, nil,
	)
	require.NoError(t, err)
	assert.Equal(t, 7, result.SessionsPushed)
}

func TestDaemonPushWatchTransportRetriesWithoutScopeForOlderSchema(t *testing.T) {
	attempts := 0
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		var body map[string]jsontext.Value
		if !assert.NoError(t, json.UnmarshalRead(r.Body, &body)) {
			return
		}
		if attempts == 1 {
			assert.Contains(t, body, "watch_batch")
			assert.Contains(t, body, "watch_recovery")
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = w.Write([]byte(
				`{"errors":[{"location":"body.watch_batch","message":"unexpected property"}]}`,
			))
			return
		}
		assert.NotContains(t, body, "watch_batch")
		assert.NotContains(t, body, "watch_recovery")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"SessionsPushed":1}`))
	}))
	t.Cleanup(ts.Close)

	batch := apiclient.SyncWatchBatch{Paths: []string{"/sessions/changed.jsonl"}}
	recovery := apiclient.SyncWatchRecoveryScope{
		AvailableRoots: []string{"/sessions"},
		DeferredRoots:  []string{"/offline"},
	}
	result, err := PostDaemonPush[storage.PushResult, storage.PushProgress](
		t.Context(), daemonctl.Transport{URL: ts.URL}, "", replicaPushOperations["pg"],
		apiclient.DaemonPushRequest{WatchBatch: &batch, WatchRecovery: &recovery}, nil,
	)
	require.NoError(t, err)
	assert.Equal(t, 1, result.SessionsPushed)
	assert.Equal(t, 2, attempts)
}

func TestDaemonPushWatchTransportOmitsScopeForKnownOlderDaemon(t *testing.T) {
	attempts := 0
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		var body map[string]jsontext.Value
		if !assert.NoError(t, json.UnmarshalRead(r.Body, &body)) {
			return
		}
		assert.NotContains(t, body, "watch_batch")
		assert.NotContains(t, body, "watch_recovery")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"SessionsPushed":1}`))
	}))
	t.Cleanup(ts.Close)

	batch := apiclient.SyncWatchBatch{Paths: []string{"/sessions/changed.jsonl"}}
	result, err := PostDaemonPush[storage.PushResult, storage.PushProgress](
		t.Context(), daemonctl.Transport{
			URL: ts.URL,
			Runtime: &runtimestate.DaemonRuntime{
				API: server.ScopedWatchPushAPIVersion - 1,
			},
		}, "", replicaPushOperations["pg"],
		apiclient.DaemonPushRequest{WatchBatch: &batch}, nil,
	)
	require.NoError(t, err)
	assert.Equal(t, 1, result.SessionsPushed)
	assert.Equal(t, 1, attempts)
}

func TestDaemonArchivePushCompatibility(t *testing.T) {
	for _, tt := range []struct {
		name          string
		api           int
		rejectUnknown bool
		want          []apiclient.DaemonPushRequest
	}{
		{name: "current daemon", api: server.ArchiveWatchPushAPIVersion, want: []apiclient.DaemonPushRequest{{NoSourceSync: new(true)}}},
		{name: "known older daemon", api: server.ArchiveWatchPushAPIVersion - 1, want: []apiclient.DaemonPushRequest{{}}},
		{name: "unknown older daemon", rejectUnknown: true, want: []apiclient.DaemonPushRequest{{NoSourceSync: new(true)}, {}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var requests []apiclient.DaemonPushRequest
			daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request apiclient.DaemonPushRequest
				if !assert.NoError(t, json.UnmarshalRead(r.Body, &request)) {
					return
				}
				requests = append(requests, request)
				if tt.rejectUnknown && request.NoSourceSync != nil {
					w.WriteHeader(http.StatusUnprocessableEntity)
					_, _ = io.WriteString(w, `{"errors":[{"location":"body.no_source_sync","message":"unexpected property"}]}`)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"SessionsPushed":1}`)
			}))
			t.Cleanup(daemon.Close)

			result, err := PostDaemonPush[storage.PushResult, storage.PushProgress](
				t.Context(), daemonctl.Transport{URL: daemon.URL, Runtime: &runtimestate.DaemonRuntime{API: tt.api}},
				"", replicaPushOperations["pg"], apiclient.DaemonPushRequest{NoSourceSync: new(true)}, nil,
			)
			require.NoError(t, err)
			assert.Equal(t, storage.PushResult{SessionsPushed: 1}, result)
			assert.Equal(t, tt.want, requests)
		})
	}
}

// A push the daemon refused, never received, or reports as not started
// leaves nothing to resume, so a push watch keeps its --full request for the
// retry. An error from an older daemon that accepted the push may come from a
// push that already started.
func TestPostDaemonPushReportsWhetherThePushStarted(t *testing.T) {
	serve := func(handler http.HandlerFunc) string {
		ts := httptest.NewServer(handler)
		t.Cleanup(ts.Close)
		return ts.URL
	}
	streamError := func(data string) string {
		return serve(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("event: error\ndata: " + data + "\n\n"))
		})
	}
	disconnected := serve(func(http.ResponseWriter, *http.Request) {
		// Close the connection without a response while keeping the listener
		// bound, so another test server cannot take this server's port.
		panic(http.ErrAbortHandler)
	})

	for _, tt := range []struct {
		name    string
		url     string
		started bool
	}{
		{"daemon refused", serve(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
		}), false},
		{"daemon disconnected before responding", disconnected, false},
		{"older daemon streamed an error", streamError(`{"error":"push: conn reset"}`), true},
		{"pre-push resync failed", streamError(
			`{"error":"resync failed","push_started":false}`), false},
		{"copy failed without a stream", serve(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":"push: conn reset","push_started":true}`))
		}), true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := PostDaemonPush[storage.PushResult, storage.PushProgress](
				t.Context(), daemonctl.Transport{URL: tt.url}, "", replicaPushOperations["pg"],
				apiclient.DaemonPushRequest{}, nil,
			)
			require.Error(t, err)
			_, notStarted := errors.AsType[storage.PushNotStartedError](err)
			assert.Equal(t, !tt.started, notStarted)
		})
	}
}

func TestPostDaemonPushPreservesDataVersionTooNewError(t *testing.T) {
	t.Parallel()
	const msg = "database data version 240 is newer than this agentsview binary's data version 228"
	const payload = `{"error":"` + msg + `","push_started":false,"data_version_too_new":{"database_version":240,"binary_version":228}}`

	for _, tt := range []struct {
		name    string
		handler http.HandlerFunc
	}{
		{
			name: "SSE error event",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte("event: error\ndata: " + payload + "\n\n"))
			},
		},
		{
			name: "HTTP JSON error response",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(payload))
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ts := httptest.NewServer(tt.handler)
			t.Cleanup(ts.Close)

			_, err := PostDaemonPush[storage.PushResult, storage.PushProgress](
				t.Context(), daemonctl.Transport{URL: ts.URL}, "", replicaPushOperations["pg"],
				apiclient.DaemonPushRequest{}, nil,
			)
			require.Error(t, err)
			assert.True(t, db.IsDataVersionTooNew(err), "expected DataVersionTooNewError, got %T: %v", err, err)
			tooNew, ok := errors.AsType[*db.DataVersionTooNewError](err)
			require.True(t, ok)
			assert.Equal(t, 240, tooNew.DatabaseVersion)
			assert.Equal(t, 228, tooNew.BinaryVersion)
			assert.Equal(t, msg, err.Error())
		})
	}
}
