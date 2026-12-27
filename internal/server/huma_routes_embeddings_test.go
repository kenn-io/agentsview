package server

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/service"
	"go.kenn.io/agentsview/internal/vector"
)

// activateCall records one Activate or Retire invocation on
// fakeEmbeddingsManager, for assertions on what the route handlers passed
// through.
type activateCall struct {
	id    int64
	force bool
}

// fakeEmbeddingsManager is a test double for EmbeddingsManager: each method's
// return value is scripted via the corresponding field, and calls are
// recorded for assertions. Safe for concurrent use since huma may invoke
// handlers from more than one goroutine.
type fakeEmbeddingsManager struct {
	mu sync.Mutex

	startBuildErr   error
	startBuildCalls []vector.BuildRequest

	status vector.BuildStatus

	generations    []vector.GenerationInfo
	generationsErr error

	activateErr   error
	activateCalls []activateCall

	retireErr   error
	retireCalls []activateCall

	waitForBuild <-chan struct{}
}

func (f *fakeEmbeddingsManager) StartBuild(req vector.BuildRequest) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.startBuildCalls = append(f.startBuildCalls, req)
	return f.startBuildErr
}

func (f *fakeEmbeddingsManager) Status() vector.BuildStatus {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.status
}

func (f *fakeEmbeddingsManager) Generations(_ context.Context) ([]vector.GenerationInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.generations, f.generationsErr
}

func (f *fakeEmbeddingsManager) GenerationsWithoutEndpoint(ctx context.Context) ([]vector.GenerationInfo, error) {
	return f.Generations(ctx)
}

func (f *fakeEmbeddingsManager) Activate(_ context.Context, id int64, force bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.activateCalls = append(f.activateCalls, activateCall{id: id, force: force})
	return f.activateErr
}

func (f *fakeEmbeddingsManager) Retire(_ context.Context, id int64, force bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.retireCalls = append(f.retireCalls, activateCall{id: id, force: force})
	return f.retireErr
}

func (f *fakeEmbeddingsManager) Wait() {
	if f.waitForBuild != nil {
		<-f.waitForBuild
	}
}

// newEmbeddingsTestServer builds a full Server (via testServer, so the SPA
// fallback and route registration match production) with m wired in as the
// embeddings manager. A nil m leaves the routes registered but unavailable.
func newEmbeddingsTestServer(t *testing.T, m EmbeddingsManager) *Server {
	t.Helper()
	var opts []Option
	if m != nil {
		opts = append(opts, WithEmbeddingsRuntime(fakeEmbeddingsRuntime{messages: m}))
	}
	return testServer(t, 0, opts...)
}

// TestEmbeddingsUnavailableReasonReplacesGeneric501 pins that a recorded
// unavailability reason (e.g. vector serving disabled at startup because
// vectors.write.lock was held) reaches the 501 body, so CLI users see why
// the daemon cannot build and how to recover instead of the generic message.
func TestEmbeddingsUnavailableReasonReplacesGeneric501(t *testing.T) {
	t.Parallel()
	reason := "vector serving is disabled for this daemon run: restart the daemon"
	srv := testServer(t, 0, WithEmbeddingsUnavailableReason(reason))

	w := serveGet(t, srv, "/api/v1/embeddings/status")
	assertRecorderStatus(t, w, http.StatusNotImplemented)
	assert.Contains(t, w.Body.String(), reason)

	generic := serveGet(t, newEmbeddingsTestServer(t, nil), "/api/v1/embeddings/status")
	assertRecorderStatus(t, generic, http.StatusNotImplemented)
	assert.Contains(t, generic.Body.String(), "embeddings manager not available")
}

func TestOpenAPIDocumentsEmbeddingsRoutesWithoutManager(t *testing.T) {
	t.Parallel()
	spec := readOpenAPISpec(t, testServer(t, 0).Handler())

	for _, tt := range []struct {
		method string
		path   string
	}{
		{method: "post", path: "/api/v1/embeddings/build"},
		{method: "post", path: "/api/v1/embeddings/switch-drain"},
		{method: "get", path: "/api/v1/embeddings/status"},
		{method: "get", path: "/api/v1/embeddings/generations"},
		{method: "post", path: "/api/v1/embeddings/generations/{id}/activate"},
		{method: "post", path: "/api/v1/embeddings/generations/{id}/retire"},
	} {
		requireOpenAPIOperation(t, spec, tt.method, tt.path)
	}
}

func TestEmbeddingsBuildReturnsAcceptedAndStartsBuild(t *testing.T) {
	t.Parallel()
	fake := &fakeEmbeddingsManager{}
	s := newEmbeddingsTestServer(t, fake)

	w := serveJSON(t, s.mux, http.MethodPost, "/api/v1/embeddings/build",
		vector.BuildRequest{FullRebuild: true})
	assertRecorderStatus(t, w, http.StatusAccepted)

	var body struct {
		Started bool `json:"started"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	assert.True(t, body.Started)

	require.Len(t, fake.startBuildCalls, 1)
	assert.True(t, fake.startBuildCalls[0].FullRebuild)
	assert.False(t, fake.startBuildCalls[0].RepairInvalid)
}

func TestEmbeddingsBuildHoldsIdleLeaseUntilManagerCompletes(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		buildDone := make(chan struct{})
		var completeOnce sync.Once
		complete := func() { completeOnce.Do(func() { close(buildDone) }) }
		defer complete()
		fake := &fakeEmbeddingsManager{waitForBuild: buildDone}
		idled := make(chan struct{}, 1)
		tracker := NewIdleTracker(20*time.Millisecond, func() { idled <- struct{}{} })
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		s := testServer(t, 0, WithEmbeddingsRuntime(fakeEmbeddingsRuntime{messages: fake}), WithIdleTracker(tracker))
		tracker.Touch()
		go tracker.Run(ctx)

		w := serveJSON(t, s.mux, http.MethodPost, "/api/v1/embeddings/build",
			vector.BuildRequest{})
		assertRecorderStatus(t, w, http.StatusAccepted)

		select {
		case <-idled:
			require.Fail(t, "daemon idled while an API-started embedding build was active")
		case <-time.After(100 * time.Millisecond):
		}
		complete()
		select {
		case <-idled:
		case <-time.After(time.Second):
			require.Fail(t, "daemon did not idle after the API-started build completed")
		}
	})
}

func TestEmbeddingsRoutesSelectRecallStoreManager(t *testing.T) {
	t.Parallel()
	messages := &fakeEmbeddingsManager{status: vector.BuildStatus{Done: 1}}
	recall := &fakeEmbeddingsManager{status: vector.BuildStatus{Done: 2}}
	s := testServer(t, 0,
		WithEmbeddingsRuntime(fakeEmbeddingsRuntime{messages: messages, recall: recall}),
	)

	w := serveJSON(t, s.mux, http.MethodPost, "/api/v1/embeddings/build",
		map[string]any{
			"store": "recall", "full_rebuild": true,
			"include_automated": true,
		})
	assertRecorderStatus(t, w, http.StatusAccepted)
	assert.Empty(t, messages.startBuildCalls)
	require.Len(t, recall.startBuildCalls, 1)
	assert.True(t, recall.startBuildCalls[0].FullRebuild)
	assert.False(t, recall.startBuildCalls[0].IncludeAutomated,
		"Recall has no automated-session scope and must normalize it")

	statusResponse := serveGet(t, s, "/api/v1/embeddings/status?store=recall")
	assertRecorderStatus(t, statusResponse, http.StatusOK)
	var status vector.BuildStatus
	require.NoError(t, json.Unmarshal(statusResponse.Body.Bytes(), &status))
	assert.Equal(t, int64(2), status.Done)
}

// TestEmbeddingsBuildIncludeAutomatedDefaulting pins the tri-state contract:
// a request omitting include_automated builds with the daemon's configured
// [vector].include_automated scope (matching scheduler and CLI builds), and
// an explicit value overrides that scope in either direction.
func TestEmbeddingsBuildIncludeAutomatedDefaulting(t *testing.T) {
	tests := []struct {
		name             string
		configured       bool
		body             string
		wantIncludeAutom bool
	}{
		{"omitted uses configured true", true, `{}`, true},
		{"omitted uses configured false", false, `{}`, false},
		{
			"explicit false overrides configured true", true,
			`{"include_automated":false}`, false,
		},
		{
			"explicit true overrides configured false", false,
			`{"include_automated":true}`, true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := &fakeEmbeddingsManager{}
			s := testServer(t, 0,
				WithEmbeddingsRuntime(fakeEmbeddingsRuntime{messages: fake, includeAutomated: tt.configured}),
			)

			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/embeddings/build",
				strings.NewReader(tt.body))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			s.mux.ServeHTTP(w, req)
			assertRecorderStatus(t, w, http.StatusAccepted)

			require.Len(t, fake.startBuildCalls, 1)
			assert.Equal(t, tt.wantIncludeAutom, fake.startBuildCalls[0].IncludeAutomated)
		})
	}
}

func TestEmbeddingsBuildInvalidRequestReturnsBadRequest(t *testing.T) {
	tests := []struct {
		name string
		req  vector.BuildRequest
	}{
		{
			name: "full rebuild with repair",
			req:  vector.BuildRequest{FullRebuild: true, RepairInvalid: true},
		},
		{
			name: "backstop with repair",
			req:  vector.BuildRequest{Backstop: true, RepairInvalid: true},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := &fakeEmbeddingsManager{startBuildErr: fmt.Errorf(
				"%w: mutually exclusive build modes", vector.ErrInvalidBuildRequest)}
			s := newEmbeddingsTestServer(t, fake)

			w := serveJSON(t, s.mux, http.MethodPost, "/api/v1/embeddings/build", tt.req)
			assertRecorderStatus(t, w, http.StatusBadRequest)
			assert.Contains(t, w.Body.String(), "mutually exclusive")
			require.Len(t, fake.startBuildCalls, 1)
			assert.Equal(t, tt.req, fake.startBuildCalls[0])
		})
	}
}

func TestEmbeddingsBuildReturnsConflictWhenAlreadyRunning(t *testing.T) {
	t.Parallel()
	fake := &fakeEmbeddingsManager{startBuildErr: vector.ErrBuildRunning}
	s := newEmbeddingsTestServer(t, fake)

	w := serveJSON(t, s.mux, http.MethodPost, "/api/v1/embeddings/build", vector.BuildRequest{})
	assertRecorderStatus(t, w, http.StatusConflict)
	assert.Contains(t, w.Body.String(), "already running")
}

func TestEmbeddingsBuildUnknownServerReturnsBadRequest(t *testing.T) {
	t.Parallel()
	fake := &fakeEmbeddingsManager{startBuildErr: fmt.Errorf(
		"resolve encoder: %w", vector.ErrUnknownServer)}
	s := newEmbeddingsTestServer(t, fake)

	w := serveJSON(t, s.mux, http.MethodPost, "/api/v1/embeddings/build",
		vector.BuildRequest{Using: "nope"})
	assertRecorderStatus(t, w, http.StatusBadRequest)
	assert.Contains(t, w.Body.String(), "unknown embeddings server",
		"the response must carry the manager's actionable message, not a generic 500")
}

func TestEmbeddingsStatusReturnsCurrentStatus(t *testing.T) {
	t.Parallel()
	fake := &fakeEmbeddingsManager{status: vector.BuildStatus{
		Running: true, Phase: "embedding", Done: 10, Total: 10,
		EstimateReady: true, RatePerSecond: 50, ETAMilliseconds: 0,
	}}
	s := newEmbeddingsTestServer(t, fake)

	w := serveGet(t, s, "/api/v1/embeddings/status")
	assertRecorderStatus(t, w, http.StatusOK)

	var status vector.BuildStatus
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &status))
	want := fake.status
	want.Setup = &EmbeddingsSetupStatus{Enabled: true}
	assert.Equal(t, want, status)
	assert.Contains(t, w.Body.String(), `"eta_milliseconds":0`,
		"a ready zero-second ETA must remain distinguishable from a missing estimate")
}

func TestEmbeddingsGenerationsReturnsWrappedList(t *testing.T) {
	t.Parallel()
	fake := &fakeEmbeddingsManager{generations: []vector.GenerationInfo{
		{ID: 1, State: "active", Model: "m", Dimension: 3, Fingerprint: "fp1", Embedded: 5},
	}}
	s := newEmbeddingsTestServer(t, fake)

	w := serveGet(t, s, "/api/v1/embeddings/generations")
	assertRecorderStatus(t, w, http.StatusOK)

	var body struct {
		Generations []vector.GenerationInfo `json:"generations"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	require.Len(t, body.Generations, 1)
	assert.Equal(t, fake.generations[0], body.Generations[0])
}

func TestEmbeddingsGenerationsPropagatesError(t *testing.T) {
	t.Parallel()
	fake := &fakeEmbeddingsManager{generationsErr: errors.New("boom")}
	s := newEmbeddingsTestServer(t, fake)

	w := serveGet(t, s, "/api/v1/embeddings/generations")
	assertRecorderStatus(t, w, http.StatusInternalServerError)
}

func TestEmbeddingsActivateReturnsNoContentAndPassesForce(t *testing.T) {
	t.Parallel()
	fake := &fakeEmbeddingsManager{}
	s := newEmbeddingsTestServer(t, fake)

	w := serveJSON(t, s.mux, http.MethodPost, "/api/v1/embeddings/generations/5/activate",
		map[string]bool{"force": true})
	assertRecorderStatus(t, w, http.StatusNoContent)

	require.Len(t, fake.activateCalls, 1)
	assert.Equal(t, activateCall{id: 5, force: true}, fake.activateCalls[0])
}

func TestEmbeddingsActivateRefusalReturnsConflict(t *testing.T) {
	t.Parallel()
	fake := &fakeEmbeddingsManager{
		activateErr: fmt.Errorf("%w: generation 5 still has 2 messages needing embedding; use --force",
			vector.ErrGenerationRefused),
	}
	s := newEmbeddingsTestServer(t, fake)

	w := serveJSON(t, s.mux, http.MethodPost, "/api/v1/embeddings/generations/5/activate",
		map[string]bool{"force": false})
	assertRecorderStatus(t, w, http.StatusConflict)
	assert.Contains(t, w.Body.String(), "still has 2 messages needing embedding")
}

func TestEmbeddingsActivateBuildRunningReturnsConflict(t *testing.T) {
	t.Parallel()
	fake := &fakeEmbeddingsManager{activateErr: vector.ErrBuildRunning}
	s := newEmbeddingsTestServer(t, fake)

	w := serveJSON(t, s.mux, http.MethodPost, "/api/v1/embeddings/generations/5/activate",
		map[string]bool{"force": false})
	assertRecorderStatus(t, w, http.StatusConflict)
}

func TestEmbeddingsActivateUnknownGenerationReturnsNotFound(t *testing.T) {
	t.Parallel()
	fake := &fakeEmbeddingsManager{
		activateErr: fmt.Errorf("generation %d: %w", 999, vector.ErrGenerationNotFound),
	}
	s := newEmbeddingsTestServer(t, fake)

	w := serveJSON(t, s.mux, http.MethodPost, "/api/v1/embeddings/generations/999/activate",
		map[string]bool{"force": false})
	assertRecorderStatus(t, w, http.StatusNotFound)
	assert.Contains(t, w.Body.String(), "999")
}

func TestEmbeddingsActivateOtherErrorReturnsInternalError(t *testing.T) {
	t.Parallel()
	fake := &fakeEmbeddingsManager{activateErr: errors.New("boom")}
	s := newEmbeddingsTestServer(t, fake)

	w := serveJSON(t, s.mux, http.MethodPost, "/api/v1/embeddings/generations/5/activate",
		map[string]bool{"force": false})
	assertRecorderStatus(t, w, http.StatusInternalServerError)
}

func TestEmbeddingsRetireReturnsNoContentAndPassesForce(t *testing.T) {
	t.Parallel()
	fake := &fakeEmbeddingsManager{}
	s := newEmbeddingsTestServer(t, fake)

	w := serveJSON(t, s.mux, http.MethodPost, "/api/v1/embeddings/generations/7/retire",
		map[string]bool{"force": true})
	assertRecorderStatus(t, w, http.StatusNoContent)

	require.Len(t, fake.retireCalls, 1)
	assert.Equal(t, activateCall{id: 7, force: true}, fake.retireCalls[0])
}

func TestEmbeddingsRetireRefusalReturnsConflict(t *testing.T) {
	t.Parallel()
	fake := &fakeEmbeddingsManager{
		retireErr: fmt.Errorf("%w: generation 7 is active; use --force to retire it",
			vector.ErrGenerationRefused),
	}
	s := newEmbeddingsTestServer(t, fake)

	w := serveJSON(t, s.mux, http.MethodPost, "/api/v1/embeddings/generations/7/retire",
		map[string]bool{"force": false})
	assertRecorderStatus(t, w, http.StatusConflict)
	assert.Contains(t, w.Body.String(), "is active")
}

func TestEmbeddingsRetireUnknownGenerationReturnsNotFound(t *testing.T) {
	t.Parallel()
	fake := &fakeEmbeddingsManager{
		retireErr: fmt.Errorf("generation %d: %w", 999, vector.ErrGenerationNotFound),
	}
	s := newEmbeddingsTestServer(t, fake)

	w := serveJSON(t, s.mux, http.MethodPost, "/api/v1/embeddings/generations/999/retire",
		map[string]bool{"force": false})
	assertRecorderStatus(t, w, http.StatusNotFound)
	assert.Contains(t, w.Body.String(), "999")
}

type fakeEmbeddingsRuntime struct {
	messages, recall  EmbeddingsManager
	includeAutomated  bool
	busy              bool
	recallAutoEnabled bool
}

func (r fakeEmbeddingsRuntime) Manager(store string) EmbeddingsManager {
	switch store {
	case "", vector.MessageIndexSpec().Name:
		return r.messages
	case vector.RecallIndexSpec().Name:
		return r.recall
	default:
		return nil
	}
}
func (r fakeEmbeddingsRuntime) IncludeAutomated() bool { return r.includeAutomated }
func (r fakeEmbeddingsRuntime) SetupStatus(context.Context) (EmbeddingsSetupStatus, error) {
	return EmbeddingsSetupStatus{Enabled: true, Busy: r.busy, RecallAutoEnabled: r.recallAutoEnabled}, nil
}
func (fakeEmbeddingsRuntime) RepairError() string { return "" }
func (fakeEmbeddingsRuntime) Setup(int64) error   { return nil }

func TestEmbeddingsStatusReportsRecallAutoSetting(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		s := testServer(t, 0, WithEmbeddingsRuntime(fakeEmbeddingsRuntime{
			messages: &fakeEmbeddingsManager{}, recall: &fakeEmbeddingsManager{}, recallAutoEnabled: enabled,
		}))
		for _, store := range []string{"messages", "recall"} {
			w := serveGet(t, s, "/api/v1/embeddings/status?store="+store)
			assertRecorderStatus(t, w, http.StatusOK)
			var body struct {
				Setup struct {
					RecallAutoEnabled *bool `json:"recall_auto_enabled"`
				} `json:"setup"`
			}
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
			require.NotNil(t, body.Setup.RecallAutoEnabled)
			assert.Equal(t, enabled, *body.Setup.RecallAutoEnabled)
		}
	}
}

func TestEmbeddingsStatusPreservesBuildDuringSetup(t *testing.T) {
	t.Parallel()
	manager := &fakeEmbeddingsManager{status: vector.BuildStatus{
		Running:    true,
		LastResult: &vector.BuildResult{Activated: true},
	}}
	s := testServer(t, 0, WithEmbeddingsRuntime(fakeEmbeddingsRuntime{messages: manager, busy: true}))
	w := serveJSON(t, s.mux, http.MethodGet, "/api/v1/embeddings/status", nil)
	assertRecorderStatus(t, w, http.StatusOK)
	var status vector.BuildStatus
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &status))
	assert.True(t, status.Running, "CLI polling must keep following the build during installation")
	require.NotNil(t, status.LastResult)
	assert.True(t, status.LastResult.Activated)
	require.NotNil(t, status.Setup)
	assert.True(t, status.Setup.Busy)
}

type failedDownloadRuntime struct {
	fakeEmbeddingsRuntime
	t *testing.T
}

func (r failedDownloadRuntime) SetupStatus(context.Context) (EmbeddingsSetupStatus, error) {
	assert.Fail(r.t, "hybrid fallback should not probe the installer again")
	return EmbeddingsSetupStatus{}, nil
}

func (failedDownloadRuntime) RepairError() string { return "disk full\ninstaller output" }

func TestHybridSearchDownloadFailureNote(t *testing.T) {
	t.Parallel()
	s := testServer(t, 0, WithEmbeddingsRuntime(failedDownloadRuntime{t: t}))
	out, err := s.humaSearchContent(t.Context(), &contentSearchInput{Pattern: "connections", Mode: "hybrid", KeywordFallback: true, SearchIntent: service.SemanticSearchIntentValue})
	require.NoError(t, err)
	require.Equal(t, "hybrid_keyword", out.Body.EffectiveMode)
	assert.Contains(t, out.Body.Note, "disk full")
	assert.NotContains(t, out.Body.Note, "installer output")
}
