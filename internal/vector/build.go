package vector

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"go.kenn.io/kit/embedclient"
	"go.kenn.io/kit/embedmodel"
	kitvec "go.kenn.io/kit/vector"
	"go.kenn.io/kit/vector/sqlitevec"
)

// progressInterval bounds how often BuildOptions.Progress is invoked during
// an embedding pass. A final call always fires once Fill returns,
// regardless of this interval, so callers see a Done total that matches
// the completed (or aborted) run. Tests lower it to 0 for determinism.
var progressInterval = 2 * time.Second

const repairStatusCountTimeout = 2 * time.Second

// CorpusFingerprintParam names the generation parameter whose value identifies
// the source corpus, independently of the embedding model. A change forces a
// full mirror reconciliation before the new vector generation is filled.
const CorpusFingerprintParam = "corpus_fingerprint"

const corpusFingerprintMetaKey = "corpus_fingerprint"

// The old key covered runs that included standalone tool output. Rescan those mirrors once.
const runMaxRunesMetaKey = "run_max_runes_v2"

const completedCorpusRevisionMetaKey = "completed_corpus_revision:"

// BuildOptions configures one Build pass.
type BuildOptions struct {
	// SettleAfter leaves recently edited message documents pending.
	SettleAfter time.Duration
	// FullRebuild forces every document to be re-embedded under the target
	// generation's fingerprint, even if it is already the active one.
	FullRebuild bool
	// Backstop forces a full mirror reconciliation scan (ignoring the
	// refresh watermark) without forcing a re-embed.
	Backstop bool
	// RepairInvalid scans the configured existing generation for malformed,
	// structurally incomplete, wrong-dimension, non-finite, or zero-norm
	// vectors and runs a fill restricted to only the affected documents.
	RepairInvalid bool
	// IncludeAutomated controls whether automated sessions' units are
	// scanned into the mirror at all (see UnitSource.ScanEmbeddableUnits).
	// It is part of the mirror's identity: Build compares it against the
	// scope the mirror was last refreshed under (the metadata table) and
	// forces a full reconciliation scan on any change, so now-out-of-scope
	// rows (and their vectors) are removed and newly-in-scope sessions older
	// than the refresh watermark are picked up. It does not force a re-embed
	// of documents that stay in scope.
	IncludeAutomated bool
	// Agents limits message scans to these agent IDs; an empty list includes all.
	Agents []string
	// Roles limits message scans to these roles; an empty list includes both.
	Roles []string
	// BatchSize is the encode batch size (config batch_size).
	BatchSize int
	// ModelContextTokens is the maximum tokens accepted for one input.
	// MaxBatchTokens is the provider's total input-token cap per request.
	// When both are positive, batching charges every input the full model
	// context so provider-side truncation cannot push a request over its cap.
	ModelContextTokens int
	MaxBatchTokens     int
	// Concurrency is the number of documents encoded in parallel (config
	// concurrency). Values <= 0 encode sequentially.
	Concurrency int
	// CorpusRevision identifies the source state captured when this build
	// target was resolved. A successful ordinary build persists it only after
	// refresh and fill complete, allowing searches to reject newer source data.
	CorpusRevision string
	// Progress, if non-nil, is called at most ~every 2s with incremental
	// embedding progress, plus once more after the run completes.
	Progress func(BuildProgress)
	// Space, when set, recognizes existing generations of the configured
	// embedding space (see embedmodel.Descriptor.Matches), so an active
	// generation it matches is topped up instead of rebuilt. A zero Space
	// matches only the generation's own fingerprint.
	Space embedmodel.Descriptor
}

// BuildProgress reports incremental embedding progress during Build. Done
// and Total are both counted in chunks (not documents): kit's Fill hands the
// wrapped encoder each document's chunks, sometimes split across several
// sub-batches when BatchSize is smaller than a document's chunk count, so
// there is no seam to count completed documents from the encoder wrapper
// alone. Counting chunks on both sides keeps the percentage bounded at 100%
// regardless of how many chunks a message splits into.
type BuildProgress struct {
	Phase string // "scanning" | "embedding"
	Done  int64  // chunks encoded so far
	Total int64  // pending chunks at start (approximate denominator)
}

// BuildResult summarizes one Build call.
type BuildResult struct {
	Fingerprint string
	Activated   bool // building generation auto-activated on completion
	Refresh     RefreshStats
	Repair      RepairStats
	Fill        kitvec.FillStats
}

// Build runs one embedding pass against gen (the desired vector space, from
// config: Model, Dimensions, and the fingerprinted Params — max_input_chars,
// doc_unit_scheme, and chunk_overlap_chars; see vectorGeneration in
// internal/cli/vectors/embeddings.go). It
// Ordinary builds refresh the mirror, resolve which generation to fill
// (top-up the active one, start a new building generation, or reset and
// refill the active one for FullRebuild), fill pending documents, and
// auto-activate a building generation once it fully covers the mirror.
// RepairInvalid instead operates only on an existing generation and never
// refreshes the mirror or changes generation state.
func (ix *Index) Build(
	ctx context.Context, src UnitSource, enc kitvec.EncodeFunc,
	gen kitvec.Generation, o BuildOptions,
) (BuildResult, error) {
	if err := ix.requireWritable(); err != nil {
		return BuildResult{}, err
	}
	if o.RepairInvalid && o.FullRebuild {
		return BuildResult{}, errors.New("repair-invalid and full-rebuild are mutually exclusive")
	}
	if o.RepairInvalid && o.Backstop {
		return BuildResult{}, errors.New("repair-invalid and backstop are mutually exclusive")
	}
	if o.RepairInvalid {
		return ix.repairWithScope(ctx, enc, gen, o)
	}

	firstEver, err := ix.noWatermarkYet(ctx)
	if err != nil {
		return BuildResult{}, err
	}
	storedScope, hasScope, err := ix.storedIncludeAutomatedScope(ctx)
	if err != nil {
		return BuildResult{}, err
	}
	// A mirror refreshed before the scope key existed (a refresh watermark
	// is stamped, but scope_include_automated is not) predates this scope
	// feature entirely. Treat that the same as a genuine scope change: force
	// one full reconciliation now so any automated rows that were never
	// meant to be in scope (or, if the config default is true, newly
	// in-scope automated sessions older than the watermark) get resolved,
	// then setIncludeAutomatedScope below stamps the key so every later
	// build compares against a real stored scope again.
	storedAgents, _, err := ix.metaGet(ctx, scopeAgentsKey)
	if err != nil {
		return BuildResult{}, err
	}
	agents := normalizedAgents(o.Agents)
	roles := normalizedRoles(o.Roles)
	scopeAgents := scopeValue(agents, roles)
	scopeChanged := !hasScope || storedScope != o.IncludeAutomated || storedAgents != scopeAgents
	corpusFingerprint := gen.Params[CorpusFingerprintParam]
	storedCorpusFingerprint, hasCorpusFingerprint, err := ix.metaGet(
		ctx, corpusFingerprintMetaKey,
	)
	if err != nil {
		return BuildResult{}, fmt.Errorf("reading corpus fingerprint: %w", err)
	}
	corpusChanged := corpusFingerprint != "" &&
		(!hasCorpusFingerprint || storedCorpusFingerprint != corpusFingerprint)
	var runCap string
	var capChanged bool
	if ix.spec.Name == "messages" {
		runCap = strconv.Itoa(RunMaxRunes(ix.split.MaxRunes))
		storedCap, hasCap, err := ix.metaGet(ctx, runMaxRunesMetaKey)
		if err != nil {
			return BuildResult{}, fmt.Errorf("reading run cap: %w", err)
		}
		capChanged = !hasCap || storedCap != runCap
	}
	full := o.FullRebuild || o.Backstop || firstEver || scopeChanged || corpusChanged || capChanged
	if scopeChanged {
		// A failed reconciliation must be retried even if the old scope returns.
		if err := ix.metaDelete(ctx, scopeIncludeAutomatedKey); err != nil {
			return BuildResult{}, fmt.Errorf("clearing scope: %w", err)
		}
	}
	if capChanged {
		// A partial reshape must still reconcile fully if the old cap is restored.
		if err := ix.metaDelete(ctx, runMaxRunesMetaKey); err != nil {
			return BuildResult{}, fmt.Errorf("clearing run cap: %w", err)
		}
	}
	fp := gen.Fingerprint()
	selected, activeMatches, err := ix.selectBuildTarget(ctx, fp, o.Space)
	if err != nil {
		return BuildResult{}, err
	}
	if full {
		if err := ix.clearCompletedCorpusRevision(ctx, fp); err != nil {
			return BuildResult{}, err
		}
	}
	var seed *reuseGeneration
	if ix.spec.Name == "messages" && !o.FullRebuild {
		var g reuseGeneration
		g.ordinal, g.dimension, err = ix.generationOrdinalDimension(ctx, selected)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return BuildResult{}, err
		}
		if err == nil {
			seed = &g
		}
	}
	// Report the scanning phase before the mirror refresh: on a large archive
	// the refresh (and the pending count below) can run for a while with no
	// chunk totals yet, and without a phase report a progress consumer can
	// only render a misleading "0/0 chunks".
	if o.Progress != nil {
		o.Progress(BuildProgress{Phase: "scanning"})
	}
	refreshStats, err := ix.refresh(ctx, src, full, o.IncludeAutomated, agents, roles, seed)
	if err != nil {
		return BuildResult{}, err
	}
	if ix.spec.Name == "messages" {
		if err := ix.metaSet(ctx, runMaxRunesMetaKey, runCap); err != nil {
			return BuildResult{}, fmt.Errorf("storing run cap: %w", err)
		}
	}
	if err := ix.metaSet(ctx, scopeAgentsKey, scopeAgents); err != nil {
		return BuildResult{}, err
	}
	if err := ix.setIncludeAutomatedScope(ctx, o.IncludeAutomated); err != nil {
		return BuildResult{}, err
	}
	if corpusFingerprint != "" {
		if err := ix.metaSet(ctx, corpusFingerprintMetaKey, corpusFingerprint); err != nil {
			return BuildResult{}, fmt.Errorf("storing corpus fingerprint: %w", err)
		}
	}

	target, wasBuilding, err := ix.resolveBuildTarget(ctx, gen, selected, activeMatches, o.FullRebuild)
	if err != nil {
		return BuildResult{}, err
	}
	result := BuildResult{Fingerprint: target, Refresh: refreshStats}

	var ordinal int64
	if ix.spec.Name == "messages" {
		var dimension int
		ordinal, dimension, err = ix.generationOrdinalDimension(ctx, target)
		if err != nil {
			return result, err
		}
		if !o.FullRebuild {
			seed = &reuseGeneration{ordinal: ordinal, dimension: dimension}
			if err := ix.backfillChunkText(ctx, ordinal); err != nil {
				return result, err
			}
		}
	}

	// Keep explicit full rebuilds and retries of interrupted in-place
	// rebuilds complete, even when the last refresh saw an edit.
	var cutoff time.Time
	if ix.spec.Name == "messages" && o.SettleAfter > 0 && !o.FullRebuild {
		rebuilding, err := ix.ActiveFullRebuildPending(ctx, target)
		if err != nil {
			return result, err
		}
		if !rebuilding {
			cutoff = time.Now().Add(-o.SettleAfter)
		}
	}
	total, deferred, err := ix.scanPending(ctx, target, cutoff)
	if err != nil {
		return result, err
	}

	if seed != nil {
		enc = ix.reuseEncoder(enc, *seed)
	}
	wrapped, finish := ix.wrapProgress(enc, total, o.Progress)
	fillStore := &repairQueueCompletingStore{
		Store: ix.store,
		db:    ix.db,
		spec:  ix.spec,
	}
	reuseStore := &reuseCompletingStore{
		repairQueueCompletingStore: fillStore, ix: ix, ordinal: ordinal, deferred: deferred,
	}
	fillStats, fillErr := kitvec.Fill[string, string](ctx, reuseStore, target, wrapped,
		kitvec.WithFillSplit[string](ix.split),
		kitvec.WithFillBatch[string](o.EncodeBatchOptions()...),
		kitvec.WithFillConcurrency[string](o.Concurrency),
		// A positive BatchSize packs chunks from several documents into one
		// encode call, so a permanent rejection arrives without knowing which
		// document caused it. Permitting isolation lets kit re-encode each
		// document's slice alone and attribute the failure; without it the
		// whole fill aborts and one poison document wedges every later build,
		// which is what OnEncodeError exists to prevent. Transient failures
		// still abort untouched: they are not worth N extra probe calls.
		kitvec.WithFillBatchErrorIsolation[string](isPermanentEncodeError),
		kitvec.WithFillEncodeError[string](skipPermanentEncodeError),
	)
	finish()
	result.Fill = fillStats
	if fillErr != nil {
		return result, fillErr
	}

	if ix.spec.Name == "messages" {
		tx, err := ix.db.BeginTx(ctx, nil)
		if err != nil {
			return result, err
		}
		defer func() { _ = tx.Rollback() }()
		if _, err := tx.ExecContext(ctx, `DELETE FROM `+ix.spec.reuseTable()+` WHERE ordinal = ? AND NOT EXISTS (SELECT 1 FROM `+ix.spec.DocsTable+` d WHERE d.doc_key = `+ix.spec.reuseTable()+`.doc_key)`, ordinal); err != nil {
			return result, err
		}
		// A previous fill can save documents before a later document fails. On
		// retry those completed documents are no longer passed to SaveVectors.
		rows, err := tx.QueryContext(ctx, `SELECT DISTINCT d.doc_key, d.content, EXISTS (SELECT 1 FROM `+ix.spec.chunksTable()+` c WHERE c.ordinal = ? AND c.doc_key = d.doc_key) FROM `+ix.spec.reuseTable()+` r JOIN `+ix.spec.DocsTable+` d ON d.doc_key = r.doc_key JOIN `+ix.spec.stampsTable()+` s ON s.ordinal = r.ordinal AND s.doc_key = r.doc_key AND s.revision = d.content_hash WHERE r.ordinal = ?`, ordinal, ordinal)
		if err != nil {
			return result, err
		}
		defer rows.Close()
		var completed []string
		for rows.Next() {
			var key, content string
			var hasChunks bool
			if err := rows.Scan(&key, &content, &hasChunks); err != nil {
				return result, err
			}
			if hasChunks || len(kitvec.Split(content, ix.split)) == 0 {
				completed = append(completed, key)
			}
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return result, err
		}
		for _, key := range completed {
			if _, err := tx.ExecContext(ctx, `DELETE FROM `+ix.spec.reuseTable()+` WHERE ordinal = ? AND doc_key = ?`, ordinal, key); err != nil {
				return result, err
			}
		}
		if err := tx.Commit(); err != nil {
			return result, err
		}
	}

	activated, err := ix.maybeActivate(ctx, target, wasBuilding)
	if err != nil {
		return result, err
	}
	if err := ix.clearActiveFullRebuildPending(ctx, target); err != nil {
		return result, err
	}
	result.Activated = activated
	if o.CorpusRevision != "" {
		if err := ix.metaSet(
			ctx, completedCorpusRevisionMetaKey+target, o.CorpusRevision,
		); err != nil {
			return result, fmt.Errorf("storing completed corpus revision: %w", err)
		}
	}
	return result, nil
}

func (ix *Index) repairWithScope(
	ctx context.Context, enc kitvec.EncodeFunc, gen kitvec.Generation, o BuildOptions,
) (BuildResult, error) {
	if ix.spec.Name == "messages" {
		storedAgents, hasAgents, err := ix.metaGet(ctx, scopeAgentsKey)
		if err != nil {
			return BuildResult{Fingerprint: gen.Fingerprint()}, err
		}
		_, hasScope, err := ix.metaGet(ctx, scopeIncludeAutomatedKey)
		if err != nil {
			return BuildResult{Fingerprint: gen.Fingerprint()}, err
		}
		scope := scopeValue(normalizedAgents(o.Agents), normalizedRoles(o.Roles))
		if storedAgents != scope || (hasAgents && !hasScope) {
			return BuildResult{Fingerprint: gen.Fingerprint()}, errors.New("scope changed; run an embeddings build before repairing invalid vectors")
		}
	}
	return ix.buildInvalidRepair(ctx, enc, gen, o)
}

// buildInvalidRepair is separate from the ordinary build path so repair cannot
// accidentally refresh or expand the mirror, change its stored scope, create a
// generation, or alter generation state. repairInvalidVectors verifies that
// the configured fingerprint already exists before invalidating anything.
func (ix *Index) buildInvalidRepair(
	ctx context.Context, enc kitvec.EncodeFunc, gen kitvec.Generation, o BuildOptions,
) (BuildResult, error) {
	target := gen.Fingerprint()
	result := BuildResult{Fingerprint: target}
	if o.Progress != nil {
		o.Progress(BuildProgress{Phase: "scanning"})
	}
	repair, err := ix.repairInvalidVectors(ctx, target)
	result.Repair = repair.Stats
	if err != nil {
		if repair.Stats.Scanned {
			store := &repairStore{
				base: ix.store, db: ix.db, spec: ix.spec, fingerprint: target,
				ordinal: repair.Ordinal, queueTable: ix.spec.repairQueueTable(), split: ix.split,
			}
			remaining, remainingKnown, countErr := repairRemaining(
				ctx, store, result.Repair.Documents,
			)
			result.Repair.Remaining = remaining
			result.Repair.RemainingKnown = remainingKnown
			return result, errors.Join(err, countErr)
		}
		return result, err
	}
	store := &repairStore{
		base: ix.store, db: ix.db, spec: ix.spec, fingerprint: target,
		ordinal: repair.Ordinal, queueTable: ix.spec.repairQueueTable(), split: ix.split,
	}
	total, err := store.countPendingChunks(ctx, ix.split)
	if err != nil {
		remaining, remainingKnown, countErr := repairRemaining(
			ctx, store, result.Repair.Documents,
		)
		result.Repair.Remaining = remaining
		result.Repair.RemainingKnown = remainingKnown
		return result, errors.Join(err, countErr)
	}

	wrapped, finish := ix.wrapProgress(enc, total, o.Progress)
	fill, fillErr := fillRepairQueue(ctx, store, target, wrapped, repairFillOptions{
		Split:       ix.split,
		Batch:       o.EncodeBatchOptions(),
		Concurrency: o.Concurrency,
	})
	finish()
	result.Fill = fill.Stats
	result.Repair.Failed = fill.Failed
	fallback := max(result.Repair.Documents-result.Fill.Documents, 0)
	remaining, remainingKnown, countErr := repairRemaining(ctx, store, fallback)
	result.Repair.Remaining = remaining
	result.Repair.RemainingKnown = remainingKnown
	if countErr != nil {
		return result, errors.Join(fillErr, countErr)
	}
	if fillErr != nil {
		return result, fillErr
	}
	if fill.Failed > 0 {
		return result, fmt.Errorf(
			"invalid vector repair incomplete: %d permanently rejected targets remain queued; first failure: %w",
			fill.Failed, fill.FirstFailure)
	}
	if remaining > 0 {
		return result, fmt.Errorf(
			"invalid vector repair incomplete: %d targets remain queued", remaining)
	}
	return result, nil
}

// EncodeBatchOptions configures kit to treat the model context window as the
// conservative upper bound for every input. Providers may truncate oversized
// inputs to that length, so the bound keeps the request within their aggregate
// token cap without depending on provider tokenization.
//
// Without a configured budget, batch_size alone bounds a request: each input
// is charged one token against a budget of batch_size, which leaves the batch
// size as the only limit and keeps kit's default token estimate out of it.
func (o BuildOptions) EncodeBatchOptions() []kitvec.BatchOption {
	options := []kitvec.BatchOption{
		kitvec.WithBatchSize(o.BatchSize),
		kitvec.WithBatchConcurrency(1),
	}
	switch {
	case o.ModelContextTokens > 0 && o.MaxBatchTokens > 0:
		options = append(options, kitvec.WithBatchTokenBudget(
			o.MaxBatchTokens, o.ModelContextTokens,
		))
	case o.BatchSize > 0:
		options = append(options, kitvec.WithBatchTokenBudget(o.BatchSize, 1))
	}
	return options
}

// repairRemaining preserves the accumulated committed target count as a
// fallback, then attempts a bounded recount independent of a canceled build
// context. Cancellation during any post-scan phase must not hide queue work
// that the scan already committed.
func repairRemaining(
	ctx context.Context, store *repairStore, fallback int,
) (remaining int, known bool, err error) {
	countCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), repairStatusCountTimeout)
	defer cancel()
	remaining, err = store.countTargets(countCtx)
	if err != nil {
		return fallback, false, err
	}
	return remaining, true, nil
}

// skipPermanentEncodeError handles WithFillEncodeError: a
// document the embeddings endpoint permanently rejects for input-specific
// reasons (e.g. a token-window overflow or a content-policy rejection) is
// skipped — kit stamps it for the generation with no vectors so it stops being
// pending — instead of aborting the whole fill. Without this, one poison
// document would wedge every future build at the same doc_key-ordered scan
// position: later documents would never embed, a first build would never reach
// Missing==0, and auto-activation would never fire.
//
// Every other failure (5xx, network, timeout, 429 rate-limiting, auth, route,
// model, media-type, or other config/API failures) still aborts the fill, since
// the next scheduled build should retry the document rather than silently
// giving up on it.
func skipPermanentEncodeError(doc string, err error) bool {
	if !isPermanentEncodeError(err) {
		return false
	}
	log.Printf("vector build: skipping document %s: permanently rejected by embeddings endpoint: %v",
		doc, err)
	return true
}

// isPermanentEncodeError reports whether err rejects one specific input in a
// way retrying can never fix: kit's pre-flight refusal of blank chunk text, or
// an endpoint response kit classifies as too long or refused by policy. A 400
// kit cannot attribute to the input, such as a wrong model or an unsupported
// field, is not an input rejection, so it aborts the fill. Credential,
// route, rate-limit, and server failures are not input-specific and abort the
// fill so a later build retries the document.
func isPermanentEncodeError(err error) bool {
	if errors.Is(err, kitvec.ErrEmptyEmbeddingInput) {
		return true
	}
	apiErr, ok := errors.AsType[*embedclient.APIError](err)
	return ok && apiErr.InputRejected()
}

// noWatermarkYet reports whether Refresh has never advanced the stored
// refresh watermark, i.e. this would be the mirror's first scan.
func (ix *Index) noWatermarkYet(ctx context.Context) (bool, error) {
	watermark, err := ix.refreshWatermark(ctx)
	if err != nil {
		return false, err
	}
	return watermark == "", nil
}

// selectBuildTarget picks the active matching generation or the new fingerprint.
func (ix *Index) selectBuildTarget(ctx context.Context, fp string, space embedmodel.Descriptor) (string, bool, error) {
	active, hasActive, err := ix.ActiveFingerprint(ctx)
	if err != nil {
		return "", false, err
	}
	activeMatches := hasActive && active == fp
	if hasActive && !activeMatches && len(space.Legacy) > 0 {
		if activeMatches, err = space.Matches(active); err != nil {
			return "", false, fmt.Errorf("matching active generation: %w", err)
		}
	}
	if activeMatches {
		return active, true, nil
	}
	return fp, false, nil
}

// resolveBuildTarget prepares the selected generation and resets it for a full
// rebuild, including when the generation was previously retired.
func (ix *Index) resolveBuildTarget(
	ctx context.Context, gen kitvec.Generation, fp string,
	activeMatches, fullRebuild bool,
) (target string, wasBuilding bool, err error) {
	if activeMatches {
		if fullRebuild {
			if err := ix.markActiveFullRebuildPending(ctx, fp); err != nil {
				return "", false, err
			}
			if err := ix.resetGenerationForFullRebuild(ctx, fp); err != nil {
				_ = ix.clearActiveFullRebuildPending(ctx, fp)
				return "", false, err
			}
		}
		// fp is already the active generation, so anything else still in
		// state building was abandoned by an earlier failed first build
		// (the config since reverted back to this active fingerprint) and
		// would otherwise stay building forever: this is the only path
		// through resolveBuildTarget that reaches an active fp without
		// going through EnsureGeneration, which is where the abandoned-gen
		// retirement normally happens.
		if err := ix.retireAbandonedBuildingGenerations(ctx, fp); err != nil {
			return "", false, err
		}
		return fp, false, nil
	}

	existed, err := ix.generationExists(ctx, fp)
	if err != nil {
		return "", false, err
	}

	target, err = ix.EnsureGeneration(ctx, gen, sqlitevec.StateBuilding)
	if err != nil {
		return "", false, err
	}
	if err := ix.retireAbandonedBuildingGenerations(ctx, target); err != nil {
		return "", false, err
	}
	if fullRebuild && existed {
		if err := ix.resetGenerationForFullRebuild(ctx, target); err != nil {
			return "", false, err
		}
	}
	return target, true, nil
}

// resetGenerationForFullRebuild invalidates the generation's completed corpus
// revision before removing its vectors and stamps. Clearing first keeps
// StaleActive fail-closed if either the reset or the subsequent fill fails.
// Build writes the completed revision again only after fill and activation
// succeed.
func (ix *Index) resetGenerationForFullRebuild(ctx context.Context, fp string) error {
	if err := ix.clearCompletedCorpusRevision(ctx, fp); err != nil {
		return err
	}
	return ix.resetGeneration(ctx, fp)
}

func (ix *Index) clearCompletedCorpusRevision(ctx context.Context, fp string) error {
	if _, err := ix.db.ExecContext(ctx,
		`DELETE FROM `+ix.spec.MetaTable+` WHERE key = ?`,
		completedCorpusRevisionMetaKey+fp,
	); err != nil {
		return fmt.Errorf("clearing completed corpus revision: %w", err)
	}
	return nil
}

// retireAbandonedBuildingGenerations transitions every generation still in
// state building other than keep to retired. A generation is abandoned
// when the embedding config (model, dimensions, or params) changes mid
// first-build: resolveBuildTarget starts a fresh building generation under
// the new fingerprint, but the old one never got the chance to activate or
// retire itself and would otherwise stay in state building forever —
// fingerprintByState's ORDER BY ordinal LIMIT 1 could then report the
// abandoned generation's stale coverage as BuildingError's percent instead
// of the generation actually being built.
//
// This only changes state. Retired generations keep their storage so a later
// build can revive them (see reviveRetiredGeneration).
func (ix *Index) retireAbandonedBuildingGenerations(ctx context.Context, keep string) error {
	generations, err := ix.store.Generations(ctx)
	if err != nil {
		return fmt.Errorf("retire abandoned building generations: %w", err)
	}
	for _, generation := range generations {
		if generation.State != sqlitevec.StateBuilding || generation.Key == keep {
			continue
		}
		if err := ix.store.SetGenerationState(
			ctx, generation.Key, sqlitevec.StateRetired,
		); err != nil {
			return fmt.Errorf("retire abandoned building generation: %w", err)
		}
	}
	return nil
}

// generationExists reports whether a generation with fingerprint fp has
// already been registered, in any state.
func (ix *Index) generationExists(ctx context.Context, fp string) (bool, error) {
	generations, err := ix.store.Generations(ctx)
	if err != nil {
		return false, fmt.Errorf("check generation exists for fingerprint %s: %w", fp, err)
	}
	return slices.ContainsFunc(generations, func(g sqlitevec.GenerationInfo[string]) bool {
		return g.Key == fp
	}), nil
}

// scanPending counts chunks for progress and fixes the set of deferred
// keys for the entire fill, even if a document settles midway through it.
func (ix *Index) scanPending(ctx context.Context, fp string, cutoff time.Time) (int64, map[string]bool, error) {
	ordinal, err := ix.ordinalForFingerprint(ctx, fp)
	if err != nil {
		return 0, nil, err
	}
	settling := !cutoff.IsZero()
	rows, err := ix.db.QueryContext(ctx, ix.pendingContentQuery(settling), ordinal)
	if err != nil {
		return 0, nil, fmt.Errorf("count pending documents: %w", err)
	}
	defer rows.Close()

	var total int64
	deferred := make(map[string]bool)
	var content, key string
	var edited sql.NullInt64
	dest := []any{&content}
	if settling {
		dest = append(dest, &key, &edited)
	}
	for rows.Next() {
		if err := rows.Scan(dest...); err != nil {
			return 0, nil, fmt.Errorf("scanning pending document content: %w", err)
		}
		if edited.Valid && edited.Int64 > cutoff.UnixNano() {
			deferred[key] = true
			continue
		}
		total += int64(len(kitvec.Split(content, ix.split)))
	}
	if err := rows.Err(); err != nil {
		return 0, nil, fmt.Errorf("iterating pending documents: %w", err)
	}
	return total, deferred, nil
}

// pendingContentQuery returns the content of every document not stamped at
// its current revision for the bound generation ordinal.
//
// The pending CTE is materialized on purpose: it resolves doc_keys through
// the mirror's (doc_key, content_hash) covering index alone, and the outer
// join then reads content only for the documents that survive. Flattened
// into one statement, SQLite reads every mirror row's content just to
// discard the already-stamped ones, so an after-sync refresh with nothing
// pending still paid for the whole corpus.
func (ix *Index) pendingContentQuery(settling bool) string {
	columns := "d.content"
	if settling {
		columns += ", d.doc_key, d.edited_at_ns"
	}
	return `
WITH pending AS MATERIALIZED (
    SELECT d.doc_key FROM ` + ix.spec.DocsTable + ` d WHERE NOT EXISTS (
        SELECT 1 FROM ` + ix.spec.stampsTable() + ` s
         WHERE s.ordinal = ? AND s.doc_key = d.doc_key
           AND s.revision = d.content_hash)
)
SELECT ` + columns + ` FROM pending p
  JOIN ` + ix.spec.DocsTable + ` d ON d.doc_key = p.doc_key`
}

// ordinalForFingerprint looks up a generation's generations-table ordinal
// from its fingerprint (kit's store uses the fingerprint as gen_key).
func (ix *Index) ordinalForFingerprint(ctx context.Context, fp string) (int64, error) {
	var ordinal int64
	if err := ix.db.QueryRowContext(ctx,
		`SELECT ordinal FROM `+ix.spec.generationsTable()+` WHERE gen_key = ?`, fp,
	).Scan(&ordinal); err != nil {
		return 0, fmt.Errorf("lookup generation ordinal for fingerprint %s: %w", fp, err)
	}
	return ordinal, nil
}

// resetGeneration clears fp's generation of all embedded state (its vec0
// vectors, chunk map, and stamps) in a single transaction, so a subsequent
// Fill call re-embeds every document from scratch. It leaves the generation
// row itself (and its state) untouched, along with durable repair targets:
// an ordinary build may complete them only with a non-empty validated save;
// repair may also complete a revision-current, verified zero-chunk document.
func (ix *Index) resetGeneration(ctx context.Context, fp string) error {
	tx, err := ix.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin reset generation: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var ordinal int64
	if err := tx.QueryRowContext(ctx,
		`SELECT ordinal FROM `+ix.spec.generationsTable()+` WHERE gen_key = ?`, fp,
	).Scan(&ordinal); err != nil {
		return fmt.Errorf("lookup generation ordinal for fingerprint %s: %w", fp, err)
	}

	if ix.spec.Name == "messages" {
		for _, table := range []string{ix.spec.chunkTextTable(), ix.spec.reuseTable()} {
			if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE ordinal = ?`, ordinal); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM `+ix.spec.MetaTable+` WHERE key = ?`, chunkTextMarker+strconv.FormatInt(ordinal, 10)); err != nil {
			return err
		}
	}

	vecTable := fmt.Sprintf("%s_v%d", ix.spec.VectorsPrefix, ordinal)
	if _, err := tx.ExecContext(ctx, `DELETE FROM `+vecTable); err != nil {
		return fmt.Errorf("clearing vec0 table: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM `+ix.spec.chunksTable()+` WHERE ordinal = ?`, ordinal); err != nil {
		return fmt.Errorf("clearing chunk map: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM `+ix.spec.stampsTable()+` WHERE ordinal = ?`, ordinal); err != nil {
		return fmt.Errorf("clearing stamps: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit reset generation: %w", err)
	}
	return nil
}

// maybeActivate activates target through kit's checked publication when it
// was a building generation whose fill just covered every mirror document.
// kit retires the previous active generation in the same transaction and
// refuses while any document is still pending, which leaves target building.
// It is a no-op, returning false, for the active-generation top-up and
// full-rebuild-in-place cases, which never pass wasBuilding=true.
func (ix *Index) maybeActivate(ctx context.Context, target string, wasBuilding bool) (bool, error) {
	if !wasBuilding {
		return false, nil
	}
	if err := ix.store.Activate(ctx, target); err != nil {
		if errors.Is(err, sqlitevec.ErrUncovered) {
			return false, nil
		}
		return false, err
	}
	if err := ix.metaDeleteUnless(ctx, activeFullRebuildKey, target); err != nil {
		return false, err
	}
	return true, nil
}

// metaDeleteUnless deletes key unless it currently holds value.
func (ix *Index) metaDeleteUnless(ctx context.Context, key, value string) error {
	if _, err := ix.db.ExecContext(ctx,
		`DELETE FROM `+ix.spec.MetaTable+` WHERE key = ? AND value != ?`, key, value,
	); err != nil {
		return fmt.Errorf("clear stale %s: %w", key, err)
	}
	return nil
}

// forceActivateGeneration retires whichever generation is currently active
// (other than target) and activates target in one transaction, without kit's
// coverage check. Operators use it through `embeddings activate --force` and
// to reactivate a retired generation, which kit's Activate refuses.
func (ix *Index) forceActivateGeneration(ctx context.Context, target string) error {
	tx, err := ix.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin activate generation: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx,
		`UPDATE `+ix.spec.generationsTable()+` SET state = ? WHERE state = ? AND gen_key != ?`,
		string(sqlitevec.StateRetired), string(sqlitevec.StateActive), target,
	); err != nil {
		return fmt.Errorf("retire old active generation: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE `+ix.spec.generationsTable()+` SET state = ? WHERE gen_key = ?`,
		string(sqlitevec.StateActive), target,
	); err != nil {
		return fmt.Errorf("activate generation: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM `+ix.spec.MetaTable+` WHERE key = ? AND value != ?`,
		activeFullRebuildKey, target,
	); err != nil {
		return fmt.Errorf("clear stale active full rebuild marker: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit activate generation: %w", err)
	}
	return nil
}

// ActiveFullRebuildPending reports whether fingerprint is the active
// generation of a same-fingerprint full rebuild that cleared stamps in place
// and has not completed yet.
func (ix *Index) ActiveFullRebuildPending(
	ctx context.Context, fingerprint string,
) (bool, error) {
	value, ok, err := ix.metaGet(ctx, activeFullRebuildKey)
	if err != nil {
		return false, err
	}
	return ok && value == fingerprint, nil
}

func (ix *Index) markActiveFullRebuildPending(
	ctx context.Context, fingerprint string,
) error {
	if err := ix.requireWritable(); err != nil {
		return err
	}
	if err := ix.metaSet(ctx, activeFullRebuildKey, fingerprint); err != nil {
		return fmt.Errorf("record active full rebuild: %w", err)
	}
	return nil
}

func (ix *Index) clearActiveFullRebuildPending(
	ctx context.Context, fingerprint string,
) error {
	if err := ix.requireWritable(); err != nil {
		return err
	}
	value, ok, err := ix.metaGet(ctx, activeFullRebuildKey)
	if err != nil {
		return fmt.Errorf("read active full rebuild marker: %w", err)
	}
	if !ok || value != fingerprint {
		return nil
	}
	if err := ix.metaDelete(ctx, activeFullRebuildKey); err != nil {
		return fmt.Errorf("clear active full rebuild marker: %w", err)
	}
	return nil
}

// wrapProgress wraps enc so every successful encode call atomically adds
// its chunk count to a running total and, when onProgress is non-nil,
// reports it at most once per progressInterval. The returned finish func
// always reports the final count once, regardless of the interval, so the
// caller sees a Done total matching the completed (or aborted) run.
func (ix *Index) wrapProgress(
	enc kitvec.EncodeFunc, total int64, onProgress func(BuildProgress),
) (kitvec.EncodeFunc, func()) {
	if onProgress == nil {
		return enc, func() {}
	}

	var (
		done atomic.Int64
		mu   sync.Mutex
		last time.Time
	)
	report := func(force bool) {
		mu.Lock()
		if !force && time.Since(last) < progressInterval {
			mu.Unlock()
			return
		}
		last = time.Now()
		mu.Unlock()
		onProgress(BuildProgress{
			Phase: "embedding",
			Done:  done.Load(),
			Total: total,
		})
	}

	wrapped := func(ctx context.Context, texts []string) ([][]float32, error) {
		vectors, err := enc(ctx, texts)
		if err != nil {
			return nil, err
		}
		done.Add(int64(len(texts)))
		report(false)
		return vectors, nil
	}
	return wrapped, func() { report(true) }
}
