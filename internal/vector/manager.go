package vector

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"go.kenn.io/kit/embedmodel"
	kitvec "go.kenn.io/kit/vector"
	"go.kenn.io/kit/vector/sqlitevec"

	"go.kenn.io/agentsview/internal/lockctx"
)

// ErrBuildRunning is returned by StartBuild when a build is already in
// flight, and by Activate/Retire when they are called while one is running.
var ErrBuildRunning = errors.New("an embeddings build is already running")

// ErrGenerationRefused indicates Activate or Retire declined to change a
// generation's state without --force (incomplete coverage, or retiring the
// active generation). Match it with errors.Is; the error's own message
// carries the specific, user-facing reason rather than a fixed string.
var ErrGenerationRefused = errors.New("generation state change refused")

// refusalError carries a specific, literal refusal message while still
// satisfying errors.Is(err, ErrGenerationRefused), so callers get an
// unprefixed message (e.g. for direct display) alongside a stable sentinel
// for status-code mapping.
type refusalError struct {
	msg string
}

func refusedf(format string, args ...any) error {
	return &refusalError{msg: fmt.Sprintf(format, args...)}
}

func (e *refusalError) Error() string { return e.msg }

func (e *refusalError) Is(target error) bool { return target == ErrGenerationRefused }

// ErrUnknownServer indicates a build request named an embeddings server that
// is not defined in the manager's encoder set — caller input, not a manager
// fault. Match it with errors.Is; the error's own message carries the
// offending name.
var ErrUnknownServer = errors.New("unknown embeddings server")

// ErrInvalidBuildRequest indicates caller-selected build modes conflict. The
// manager returns it before changing build status so asynchronous callers can
// reject the request synchronously.
var ErrInvalidBuildRequest = errors.New("invalid embeddings build request")

type unknownServerError struct {
	name string
}

func (e *unknownServerError) Error() string {
	return fmt.Sprintf("no embeddings server named %q", e.name)
}

func (e *unknownServerError) Is(target error) bool { return target == ErrUnknownServer }

func validateBuildRequest(req BuildRequest) error {
	if req.RepairInvalid && req.FullRebuild {
		return fmt.Errorf("%w: repair-invalid and full-rebuild are mutually exclusive",
			ErrInvalidBuildRequest)
	}
	if req.RepairInvalid && req.Backstop {
		return fmt.Errorf("%w: repair-invalid and backstop are mutually exclusive",
			ErrInvalidBuildRequest)
	}
	return nil
}

// Manager serializes embedding builds over one Index: only one Build call
// may run at a time, whether triggered via StartBuild (async, for the HTTP
// API) or TryBuild (sync, for a periodic scheduler). Activate and Retire
// are likewise serialized against each other and against build starts, so
// their check-then-act refusal invariants (Missing coverage, the
// active-generation check) hold under concurrent calls.
type Manager struct {
	search        SearchReport
	ix            *Index
	encoders      EncoderSet
	gen           kitvec.Generation
	resolveTarget func(context.Context) (BuildTarget, error)

	// opMu serializes lifecycle operations: build starts (begin) and the
	// whole of Activate/Retire. It is never held across a running build —
	// begin releases it once running is set — so StartBuild stays
	// non-blocking while a build is in flight.
	opMu sync.Mutex

	// detachedCtx is the lifecycle context for StartBuild's detached build
	// goroutines: it outlives the HTTP request that triggered a build but is
	// canceled by Shutdown, so a build stuck waiting out rate limits cannot
	// block daemon shutdown forever. cancelDetached cancels it.
	detachedCtx    context.Context
	cancelDetached context.CancelFunc

	// mu guards running and status; held only for short field updates so
	// Status() stays responsive during a build.
	mu        sync.Mutex
	running   bool
	paused    bool
	buildDone chan struct{}
	status    BuildStatus
	eta       buildETAEstimator

	// now stamps BuildStatus.StartedAt when a build begins; a test hook
	// defaulting to time.Now.
	now func() time.Time
}

// BuildRequest is the caller-controlled subset of BuildOptions the manager
// exposes; encode settings and Progress are the manager's own concerns.
type BuildRequest struct {
	// Store selects one embedding store at transport/command boundaries. A
	// Manager already represents one store and therefore ignores this field.
	Store       string `json:"store,omitempty"`
	FullRebuild bool   `json:"full_rebuild,omitempty"`
	Backstop    bool   `json:"backstop,omitempty"`
	// RepairInvalid scans only the selected target generation and queues
	// documents containing unusable stored vectors for regeneration.
	RepairInvalid bool `json:"repair_invalid,omitempty"`
	// IncludeAutomated is the resolved include-automated scope for this
	// build (caller-resolved from config and, for the CLI's one-off
	// --include-automated flag, its override). See BuildOptions.IncludeAutomated.
	IncludeAutomated bool `json:"include_automated,omitempty"`
	// Using names the embeddings server (an EncoderSet entry) this build
	// encodes against; empty selects the set's default. Server choice is
	// transport only — every server encodes the same model, so it never
	// affects the generation fingerprint.
	Using string `json:"using,omitempty"`
}

// SetupStatus describes the daemon's optional browser setup capability.
type SetupStatus struct {
	CanTurnOff bool   `json:"can_turn_off,omitempty"`
	Enabled    bool   `json:"enabled"`
	Provider   string `json:"provider"`
	// RecallAutoEnabled reports whether automatic Recall indexing is configured.
	RecallAutoEnabled bool `json:"recall_auto_enabled"`
	// Server is the host and port of the shared embedding server in use, if any.
	Server          string `json:"server,omitempty"`
	Action          string `json:"action"`
	MissingBytes    int64  `json:"missing_bytes"`
	Installing      bool   `json:"installing"`
	Busy            bool   `json:"busy"`
	DownloadedBytes int64  `json:"downloaded_bytes"`
	TotalBytes      int64  `json:"total_bytes"`
	Error           string `json:"error,omitempty"`
}

// BuildStatus reports the manager's current build state, for polling
// clients (CLI and HTTP API).
type BuildStatus struct {
	Setup *SetupStatus `json:"setup,omitempty"`

	Running bool `json:"running"`
	// BuildID identifies one build within this daemon process: it increments
	// each time a build starts, so a polling client can tell two builds
	// apart (e.g. to reset a progress-rate estimator across page reloads)
	// instead of treating unrelated builds as continuous. Zero until the
	// first build of the process.
	BuildID int64 `json:"build_id,omitempty"`
	// StartedAt is when the current (or, once it finished, most recent)
	// build began, RFC3339 UTC. Empty until the first build of the process.
	StartedAt string `json:"started_at,omitempty"`
	Phase     string `json:"phase,omitempty"`
	Done      int64  `json:"done"`
	Total     int64  `json:"total"`
	// EstimateReady is true once the daemon has enough positive progress
	// samples to publish a stable rate and ETA for the current build phase.
	EstimateReady   bool         `json:"estimate_ready,omitempty"`
	RatePerSecond   float64      `json:"rate_per_second,omitempty"`
	ETAMilliseconds int64        `json:"eta_milliseconds"`
	LastError       string       `json:"last_error,omitempty"`
	LastResult      *BuildResult `json:"last_result,omitempty"`
	// Model and Dimension identify the configured embedding space the
	// manager builds ([vector.embeddings] model/dimension), so status
	// consumers can display the target space even before any generation
	// exists. They describe config, not a specific build.
	Model     string `json:"model,omitempty"`
	Dimension int    `json:"dimension,omitempty"`
}

// EncodeSettings groups the encode-shape knobs of one embeddings server,
// resolved from config.
type EncodeSettings struct {
	// BatchSize is the number of inputs sent per HTTP call.
	BatchSize int
	// ModelContextTokens and MaxBatchTokens bound the worst-case total input
	// tokens sent per HTTP call. Zero leaves token-budget batching disabled.
	ModelContextTokens int
	MaxBatchTokens     int
	// Concurrency is the number of documents encoded in parallel.
	Concurrency int
}

// ManagedEncoder pairs one embeddings server's encoder with the encode
// settings tuned for that server.
type ManagedEncoder struct {
	Encode kitvec.EncodeFunc
	// Prepare, when set, checks that the encoder can run before a build
	// reads its source, so missing setup fails the build without a corpus
	// scan except for journaled deletion reconciliation.
	Prepare  func(context.Context) error
	Settings EncodeSettings
}

// EncoderSet is the named embeddings servers a Manager can build with. All
// entries encode the same model — the embedding-space identity is global
// config — so a build may use any of them interchangeably; Default names
// the entry used when a BuildRequest doesn't select one.
type EncoderSet struct {
	Default string
	ByName  map[string]ManagedEncoder
}

// BuildTarget is the source corpus and vector-generation identity for one
// build pass. Resolving it per pass lets a long-lived manager follow a source
// corpus whose own active generation can change at runtime.
type BuildTarget struct {
	SettleAfter time.Duration
	// Agents limits message scans to these agent IDs; an empty list includes all.
	Agents []string
	// Roles limits message scans to these roles; an empty list includes both.
	Roles          []string
	Source         UnitSource
	Generation     kitvec.Generation
	CorpusRevision string
	// Space recognizes existing generations of the configured embedding
	// space; see BuildOptions.Space.
	Space embedmodel.Descriptor
}

// SearchReport describes the search that Generations reports on: Endpoint
// returns its server, and RevisionFresh is the revision test search passes to
// StaleActiveWithin.
type SearchReport struct {
	Endpoint      func(context.Context) (string, error)
	RevisionFresh func(completed, want string) bool
}

// NewManager creates a Manager that builds gen's embedding space over ix,
// scanning src and encoding with one of encoders' entries per build (the
// default, or BuildRequest.Using). Each encoder is wrapped so a panic
// inside it surfaces as an encode error rather than crashing the process
// (see recoveringEncoder).
func NewManager(
	ix *Index, src UnitSource, encoders EncoderSet, gen kitvec.Generation,
) *Manager {
	return NewResolvingManager(
		ix, encoders, gen,
		func(context.Context) (BuildTarget, error) {
			return BuildTarget{Source: src, Generation: gen}, nil
		}, SearchReport{},
	)
}

// NewResolvingManager creates a manager that resolves its source and
// generation at the start of every build. displayGen supplies the stable model
// and dimension shown by Status before or between builds.
func NewResolvingManager(
	ix *Index,
	encoders EncoderSet,
	displayGen kitvec.Generation,
	resolveTarget func(context.Context) (BuildTarget, error),
	search SearchReport,
) *Manager {
	wrapped := EncoderSet{Default: encoders.Default, ByName: make(map[string]ManagedEncoder, len(encoders.ByName))}
	for name, me := range encoders.ByName {
		me.Encode = recoveringEncoder(me.Encode)
		wrapped.ByName[name] = me
	}
	detachedCtx, cancelDetached := context.WithCancel(context.Background())
	return &Manager{
		search: search, ix: ix, encoders: wrapped, gen: displayGen,
		resolveTarget: resolveTarget, now: time.Now,
		detachedCtx: detachedCtx, cancelDetached: cancelDetached,
	}
}

// resolveEncoder picks the encoder a build request encodes with: the named
// entry when Using is set, the set's default otherwise. It fails when the
// name is unknown so a mistyped --using errors before a build starts.
func (m *Manager) resolveEncoder(req BuildRequest) (ManagedEncoder, error) {
	name := req.Using
	if name == "" {
		name = m.encoders.Default
	}
	me, ok := m.encoders.ByName[name]
	if !ok {
		return ManagedEncoder{}, &unknownServerError{name: name}
	}
	return me, nil
}

// recoveringEncoder converts a panic in enc (a caller-supplied network
// client) into an ordinary encode error. This must wrap the encoder itself
// rather than rely on runBuild's recover: kit's EncodeBatched invokes
// encoders on its own worker goroutines, where a recover on the manager's
// build goroutine cannot reach.
func recoveringEncoder(enc kitvec.EncodeFunc) kitvec.EncodeFunc {
	return func(ctx context.Context, texts []string) (vectors [][]float32, err error) {
		defer func() {
			if r := recover(); r != nil {
				vectors = nil
				err = fmt.Errorf("encoder panicked: %v", r)
			}
		}()
		return enc(ctx, texts)
	}
}

// StartBuild launches a Build in a background goroutine, returning
// ErrBuildRunning if one is already in flight rather than queuing behind it.
// The goroutine runs against the manager's detached lifecycle context so it
// outlives the HTTP request that triggered it but still stops on Shutdown.
func (m *Manager) StartBuild(req BuildRequest) error {
	if err := validateBuildRequest(req); err != nil {
		return err
	}
	me, err := m.resolveEncoder(req)
	if err != nil {
		return err
	}
	if err := m.begin(); err != nil {
		return err
	}
	go func() {
		result, err := m.runBuild(m.detachedCtx, req, me)
		m.finish(result, err)
	}()
	return nil
}

// TryBuild runs one Build synchronously, for a periodic scheduler that
// should drop a scheduled run rather than queue it: it returns (false, nil)
// without starting anything if a build is already running.
func (m *Manager) TryBuild(ctx context.Context, req BuildRequest) (bool, error) {
	if err := validateBuildRequest(req); err != nil {
		return false, err
	}
	me, err := m.resolveEncoder(req)
	if err != nil {
		return false, err
	}
	if err := m.begin(); err != nil {
		if errors.Is(err, ErrBuildRunning) {
			return false, nil
		}
		return false, err
	}
	result, err := m.runBuild(ctx, req, me)
	m.finish(result, err)
	return true, err
}

// Status returns a snapshot of the manager's current build state, stamped
// with the configured embedding space's identity.
func (m *Manager) Status() BuildStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	status := m.status
	if status.LastResult != nil {
		result := *status.LastResult
		status.LastResult = &result
	}
	status.Model = m.gen.Model
	status.Dimension = m.gen.Dimensions
	return status
}

// BuildState returns the current build's completion channel and pause state.
func (m *Manager) BuildState() (done <-chan struct{}, paused bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.buildDone, m.paused
}

// Wait blocks until no embedding build is running. It covers both asynchronous
// StartBuild calls and synchronous TryBuild calls, allowing owners to keep
// indexes open through detached API work during shutdown.
func (m *Manager) Wait() {
	for {
		m.mu.Lock()
		done := m.buildDone
		m.mu.Unlock()
		if done == nil {
			return
		}
		<-done
	}
}

// Pause prevents new builds and waits for the current build to finish.
// The caller must release the returned function when the pause is no longer needed.
func (m *Manager) Pause(ctx context.Context, onWait func()) (func(), error) {
	if err := lockctx.Lock(ctx, &m.opMu); err != nil {
		return nil, err
	}
	m.mu.Lock()
	if m.paused {
		m.mu.Unlock()
		m.opMu.Unlock()
		return nil, ErrBuildRunning
	}
	m.paused = true
	done := m.buildDone
	m.mu.Unlock()
	m.opMu.Unlock()
	release := sync.OnceFunc(func() {
		m.mu.Lock()
		m.paused = false
		m.mu.Unlock()
	})
	if done != nil {
		if onWait != nil {
			onWait()
		}
		select {
		case <-done:
		case <-ctx.Done():
			release()
			return nil, ctx.Err()
		}
	}
	return release, nil
}

// Shutdown cancels any detached StartBuild in flight and blocks until no
// build is running. Owners call it instead of Wait when closing down: a
// detached build's encoder may be waiting out provider rate limits
// indefinitely (EncoderConfig.RetryRateLimits), so without cancellation
// Wait could never return. Build progress is durable, so a canceled build
// resumes incrementally on the next start.
func (m *Manager) Shutdown() {
	m.cancelDetached()
	m.Wait()
}

// Generations delegates to the underlying Index, listing every generation
// with its coverage of the current mirror. With a SearchReport endpoint, it
// stamps the active row when search would accept it.
func (m *Manager) Generations(ctx context.Context) ([]GenerationInfo, error) {
	gens, err := m.ix.Generations(ctx)
	if err != nil || m.search.Endpoint == nil {
		return gens, err
	}
	for i := range gens {
		if gens[i].State != "active" {
			continue
		}
		target, targetErr := m.resolveTarget(ctx)
		if targetErr != nil {
			break
		}
		stale, staleErr := m.ix.generationStale(ctx, gens[i].key, target.Space, target.CorpusRevision, m.search.RevisionFresh)
		if staleErr == nil && !stale {
			endpoint, endpointErr := m.search.Endpoint(ctx)
			if endpointErr == nil {
				gens[i].SearchEndpoint = endpoint
			}
		}
		break
	}
	return gens, err
}

// GenerationsWithoutEndpoint lists generations without probing the search endpoint.
func (m *Manager) GenerationsWithoutEndpoint(ctx context.Context) ([]GenerationInfo, error) {
	return m.ix.Generations(ctx)
}

// Activate transitions the generation identified by id to active, retiring
// whichever generation was previously active (in one transaction, via the
// same activateGeneration primitive Build's auto-activation uses, so two
// generations can never end up active simultaneously). Without force, it
// refuses when id's generation has documents still needing embedding
// (Missing > 0) or while a build is running. Serialized against Retire,
// other Activate calls, and build starts via opMu.
func (m *Manager) Activate(ctx context.Context, id int64, force bool) error {
	m.opMu.Lock()
	defer m.opMu.Unlock()
	if m.isRunning() {
		return ErrBuildRunning
	}

	target, err := m.ix.GenerationByID(ctx, id)
	if err != nil {
		return err
	}
	if !force && target.Missing > 0 {
		return refusedf("generation %d still has %d documents needing embedding; use --force",
			id, target.Missing)
	}
	if force || target.State == string(sqlitevec.StateRetired) {
		return m.ix.forceActivateGeneration(ctx, target.key)
	}
	activated, err := m.ix.maybeActivate(ctx, target.key, true)
	if err != nil {
		return err
	}
	if !activated {
		return refusedf("generation %d gained documents needing embedding; use --force", id)
	}
	return nil
}

// Retire transitions the generation identified by id to retired. Without
// force, it refuses when id is the active generation or while a build is
// running. Serialized against Activate, other Retire calls, and build
// starts via opMu.
func (m *Manager) Retire(ctx context.Context, id int64, force bool) error {
	m.opMu.Lock()
	defer m.opMu.Unlock()
	if m.isRunning() {
		return ErrBuildRunning
	}

	target, err := m.ix.GenerationByID(ctx, id)
	if err != nil {
		return err
	}
	if !force && target.State == string(sqlitevec.StateActive) {
		return refusedf("generation %d is active; use --force to retire it", id)
	}
	return m.ix.RetireByID(ctx, id)
}

// begin transitions the manager into the running state, resetting the
// progress fields of status for the new run. It returns ErrBuildRunning
// without changing anything if a build is already in flight. Taking opMu
// first serializes build starts behind any in-flight Activate/Retire.
func (m *Manager) begin() error {
	m.opMu.Lock()
	defer m.opMu.Unlock()
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.running || m.paused {
		return ErrBuildRunning
	}
	m.running = true
	m.buildDone = make(chan struct{})
	m.status.Running = true
	m.status.BuildID++
	m.status.StartedAt = m.now().UTC().Format(time.RFC3339)
	m.status.Phase = ""
	m.status.Done = 0
	m.status.Total = 0
	m.clearETA()
	return nil
}

// runBuild performs the actual Index.Build call, wiring the manager's
// reportProgress method in as the BuildOptions.Progress callback so Status
// reflects incremental progress while the build is in flight. It converts
// a panic (e.g. from the caller-supplied encoder, a network client) into an
// error so StartBuild's detached goroutine can never crash the process and
// TryBuild's caller sees a failure rather than a propagating panic; either
// way finish records it in LastError and clears the running state.
func (m *Manager) runBuild(
	ctx context.Context, req BuildRequest, me ManagedEncoder,
) (result BuildResult, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("build panicked: %v", r)
		}
	}()
	target, err := m.resolveTarget(ctx)
	if err != nil {
		return BuildResult{}, err
	}
	if target.Source == nil {
		return BuildResult{}, errors.New("embedding build target has no unit source")
	}
	if me.Prepare != nil {
		if err := me.Prepare(ctx); err != nil {
			if !req.RepairInvalid {
				if refreshErr := m.ix.reconcileJournaledDeletions(ctx, target.Source, true, nil); refreshErr != nil {
					return BuildResult{}, errors.Join(err, refreshErr)
				}
			}
			return BuildResult{}, err
		}
	}
	return m.ix.Build(ctx, target.Source, me.Encode, target.Generation, BuildOptions{
		FullRebuild:        req.FullRebuild,
		Backstop:           req.Backstop,
		RepairInvalid:      req.RepairInvalid,
		IncludeAutomated:   req.IncludeAutomated,
		Agents:             target.Agents,
		Roles:              target.Roles,
		SettleAfter:        target.SettleAfter,
		BatchSize:          me.Settings.BatchSize,
		ModelContextTokens: me.Settings.ModelContextTokens,
		MaxBatchTokens:     me.Settings.MaxBatchTokens,
		Concurrency:        me.Settings.Concurrency,
		CorpusRevision:     target.CorpusRevision,
		Space:              target.Space,
		Progress:           m.reportProgress,
	})
}

// reportProgress updates status's progress fields under the manager's lock;
// it is passed as BuildOptions.Progress and so runs on the build goroutine.
func (m *Manager) reportProgress(p BuildProgress) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.status.Phase = p.Phase
	m.status.Done = p.Done
	m.status.Total = p.Total
	estimate := m.eta.sample(p.Phase, p.Done, p.Total, m.now())
	m.status.EstimateReady = estimate.Ready
	m.status.RatePerSecond = estimate.RatePerSecond
	m.status.ETAMilliseconds = estimate.Remaining.Milliseconds()
}

// finish records a completed build's outcome and clears the running state.
// LastResult always describes the most recent attempt, including its partial
// progress when the attempt failed, so status consumers never pair a new
// LastError with a stale successful result.
func (m *Manager) finish(result BuildResult, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.running = false
	if m.buildDone != nil {
		close(m.buildDone)
		m.buildDone = nil
	}
	m.status.Running = false
	m.clearETA()
	r := result
	m.status.LastResult = &r
	if err != nil {
		m.status.LastError = err.Error()
		return
	}
	m.status.LastError = ""
}

// clearETA resets both the private accumulator and its public status snapshot.
// The caller must hold m.mu.
func (m *Manager) clearETA() {
	m.eta.reset()
	m.status.EstimateReady = false
	m.status.RatePerSecond = 0
	m.status.ETAMilliseconds = 0
}

func (m *Manager) isRunning() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.running
}
