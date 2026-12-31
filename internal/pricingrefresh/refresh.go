// Package pricingrefresh manages the SQLite model-pricing catalog lifecycle.
package pricingrefresh

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/usagedb"
	"go.kenn.io/agentsview/internal/pricing"
)

const (
	fallbackVersionMetaKey = "_fallback_version"
	refreshAttemptMetaKey  = "_litellm_last_attempt"
	pricingStorageMetaKey  = "_pricing_storage_version"
	pricingStorageVersion  = "2"
)

type refreshGate struct {
	slot chan struct{}
	refs int
}

var currentRefreshGates = struct {
	sync.Mutex
	byDatabase map[*archivedb.DB]*refreshGate
}{
	byDatabase: make(map[*archivedb.DB]*refreshGate),
}

func retainRefreshGate(database *archivedb.DB) *refreshGate {
	currentRefreshGates.Lock()
	defer currentRefreshGates.Unlock()

	gate := currentRefreshGates.byDatabase[database]
	if gate == nil {
		gate = &refreshGate{slot: make(chan struct{}, 1)}
		gate.slot <- struct{}{}
		currentRefreshGates.byDatabase[database] = gate
	}
	gate.refs++
	return gate
}

func releaseRefreshGateReference(database *archivedb.DB, gate *refreshGate) {
	currentRefreshGates.Lock()
	defer currentRefreshGates.Unlock()

	gate.refs--
	if gate.refs == 0 {
		delete(currentRefreshGates.byDatabase, database)
	}
}

// Store is the pricing data used by the refresh lifecycle.
type Store interface {
	GetPricingMetaContext(context.Context, string) (string, error)
	SetPricingMetaContext(context.Context, string, string) error
	ListModelPricing(context.Context) ([]db.ModelPricing, error)
	ReconcileModelPricingContext(context.Context, []db.ModelPricing, []string, usagedb.PricingMeta) error
	UpsertGenAIPricing(context.Context, db.GenAIPricingDocument) error
	InsertMissingGenAIPricing(context.Context, db.GenAIPricingDocument) error
	InsertMissingModelPricing(context.Context, []db.ModelPricing) error
}

// RefreshStore runs the startup and scheduled refresh against a pricing store.
func RefreshStore(ctx context.Context, store Store, fetch func(context.Context) (pricing.Catalog, error)) error {
	_, err := refreshAtWithWriteLock(ctx, store, fetch, time.Now(), func(ctx context.Context) error {
		return seedHostedFallback(ctx, store)
	}, runUnlocked)
	return err
}

func seedHostedFallback(ctx context.Context, store Store) error {
	version, err := store.GetPricingMetaContext(ctx, pricingStorageMetaKey)
	if err != nil {
		return err
	}
	if version != "" && version != "1" && version != pricingStorageVersion {
		return fmt.Errorf("unsupported pricing storage version %q", version)
	}
	if err := seedEmbeddedGenAI(ctx, store); err != nil {
		return err
	}
	seed, err := store.GetPricingMetaContext(ctx, fallbackVersionMetaKey)
	if err != nil {
		return err
	}
	if seed == pricing.SeedVersion && version == pricingStorageVersion {
		return nil
	}
	if err := store.InsertMissingModelPricing(ctx, dbModelPricing(pricing.FallbackPricing())); err != nil {
		return err
	}
	if err := store.SetPricingMetaContext(ctx, fallbackVersionMetaKey, pricing.SeedVersion); err != nil {
		return err
	}
	return store.SetPricingMetaContext(ctx, pricingStorageMetaKey, pricingStorageVersion)
}

// RefreshCooldown is the minimum interval between upstream fetch attempts.
// Attempts are recorded before fetching, so failures observe the same cooldown.
const RefreshCooldown = time.Hour

// cancelRestoreTimeout bounds the detached write that restores the previous
// attempt timestamp after cancellation so shutdown or restart cannot hang
// behind a stalled sync or database writer lock.
const cancelRestoreTimeout = 5 * time.Second

// SeedFallback installs the embedded catalog (snapshot + supplemental
// aliases) when pricing.SeedVersion differs from the stored meta.
// On reseed it also deletes flat-rate rows for date-ambiguous Kimi
// aliases so they cannot shadow the date-based CanonicalModelForDate
// pricing path.
func SeedFallback(database *archivedb.DB) error {
	return SeedFallbackContext(context.Background(), database)
}

// SeedFallbackContext is SeedFallback with cancellation checks between each
// catalog operation. It is intended for bounded, short-lived workflows.
func SeedFallbackContext(ctx context.Context, database *archivedb.DB) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := seedEmbeddedGenAI(ctx, database); err != nil {
		return err
	}
	stored, err := database.GetPricingMetaContext(ctx, fallbackVersionMetaKey)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	storageVersion, err := database.GetPricingMetaContext(ctx, pricingStorageMetaKey)
	if err != nil {
		return err
	}
	if stored == pricing.SeedVersion && storageVersion == pricingStorageVersion {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := storeFallbackContext(ctx, database); err != nil {
		return err
	}
	// Only delete while reseeding (version mismatch). A later LiteLLM
	// refresh that legitimately lists one of these names is not
	// clobbered on every startup.
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := database.DeleteModelPricingContext(ctx,
		pricing.DateAliasedModels(),
	); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := database.SetPricingMetaContext(ctx,
		fallbackVersionMetaKey, pricing.SeedVersion,
	); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return database.SetPricingMetaContext(ctx, pricingStorageMetaKey, pricingStorageVersion)
}

// RefreshIfStale refreshes when the last attempt is older than cooldown.
// It can refresh and return an error at once: a fetch that degraded to a
// LiteLLM-only snapshot (see pricing.FetchCatalogContext) still stores rows and
// reports true, and the error describes the degradation.
func RefreshIfStale(
	ctx context.Context,
	database *archivedb.DB,
	fetch func(context.Context) (pricing.Catalog, error),
	cooldown time.Duration,
	now time.Time,
) (bool, error) {
	return refreshIfStale(ctx, database, fetch, cooldown, now)
}

func refreshIfStale(
	ctx context.Context,
	database *archivedb.DB,
	fetch func(context.Context) (pricing.Catalog, error),
	cooldown time.Duration,
	now time.Time,
) (bool, error) {
	stored, err := database.GetPricingMetaContext(ctx, refreshAttemptMetaKey)
	if err != nil {
		return false, fmt.Errorf("reading pricing refresh meta: %w", err)
	}
	if stored != "" {
		last, parseErr := time.Parse(time.RFC3339, stored)
		if parseErr == nil && now.Sub(last) < cooldown {
			return false, nil
		}
	}
	return refreshAt(ctx, database, fetch, now)
}

// refreshAt records the attempt time before fetching, so a failed fetch
// waits out the cooldown. A canceled refresh puts the previous time back:
// the fetch did not fail, so the next refresh should retry at once.
func refreshAt(
	ctx context.Context,
	database *archivedb.DB,
	fetch func(context.Context) (pricing.Catalog, error),
	now time.Time,
) (bool, error) {
	return refreshAtWithWriteLock(ctx, database, fetch, now, nil, runUnlocked)
}

func runUnlocked(_ context.Context, work func() error) error {
	return work()
}

func refreshAtWithWriteLock(
	ctx context.Context,
	database Store,
	fetch func(context.Context) (pricing.Catalog, error),
	now time.Time,
	seedFallback func(context.Context) error,
	withWriteLock func(context.Context, func() error) error,
) (bool, error) {
	attempt := now.UTC().Format(time.RFC3339)
	var previousAttempt string
	if err := withWriteLock(ctx, func() error {
		if seedFallback != nil {
			if err := seedFallback(ctx); err != nil {
				return err
			}
		}
		var err error
		previousAttempt, err = database.GetPricingMetaContext(ctx, refreshAttemptMetaKey)
		if err != nil {
			return fmt.Errorf("reading pricing refresh meta: %w", err)
		}
		if err := database.SetPricingMetaContext(ctx, refreshAttemptMetaKey, attempt); err != nil {
			return fmt.Errorf(
				"recording pricing refresh attempt: %w", err,
			)
		}
		return nil
	}); err != nil {
		return false, err
	}

	catalog, fetchErr := fetch(ctx)
	restoreAttempt := func(cause error) (bool, error) {
		// Bound detached cleanup so daemon shutdown or restart cannot hang
		// behind a stalled sync or database writer lock.
		restoreCtx, cancel := context.WithTimeout(
			context.WithoutCancel(ctx), cancelRestoreTimeout,
		)
		defer cancel()
		if restoreErr := withWriteLock(restoreCtx, func() error {
			return database.SetPricingMetaContext(
				restoreCtx, refreshAttemptMetaKey, previousAttempt,
			)
		}); restoreErr != nil {
			if errors.Is(restoreErr, context.DeadlineExceeded) {
				return false, cause
			}
			return false, fmt.Errorf(
				"restoring pricing refresh attempt after cancellation: %w: %w",
				restoreErr, cause,
			)
		}
		return false, cause
	}
	if fetchErr != nil && catalog.GenAI == nil && len(catalog.LiteLLM) == 0 {
		if ctx.Err() != nil {
			return restoreAttempt(fetchErr)
		}
		return false, fetchErr
	}
	if err := withWriteLock(ctx, func() error {
		if seedFallback != nil {
			if err := seedFallback(ctx); err != nil {
				return err
			}
		}
		if err := storeCatalog(ctx, database, catalog); err != nil {
			return err
		}
		// Re-record the attempt in case a resync swapped the database while
		// the network fetch ran without the write lock.
		if err := database.SetPricingMetaContext(ctx, refreshAttemptMetaKey, attempt); err != nil {
			return fmt.Errorf(
				"recording pricing refresh attempt: %w", err,
			)
		}
		return nil
	}); err != nil {
		if ctx.Err() != nil {
			return restoreAttempt(err)
		}
		return false, err
	}
	return true, fetchErr
}

// Ensure seeds fallback pricing and refreshes online catalogs when due.
func Ensure(
	ctx context.Context,
	database *archivedb.DB,
	offline bool,
	fetch func(context.Context) (pricing.Catalog, error),
	now time.Time,
) (bool, error) {
	return ensure(ctx, database, offline, fetch, now)
}

func ensure(
	ctx context.Context,
	database *archivedb.DB,
	offline bool,
	fetch func(context.Context) (pricing.Catalog, error),
	now time.Time,
) (bool, error) {
	if offline {
		if err := seedEmbeddedGenAI(ctx, database); err != nil {
			return false, err
		}
		return false, storeFallbackContext(ctx, database)
	}
	if err := SeedFallbackContext(ctx, database); err != nil {
		return false, err
	}
	return refreshIfStale(ctx, database, fetch, RefreshCooldown, now)
}

// EnsureCurrent applies the standard online pricing lifecycle.
func EnsureCurrent(ctx context.Context, database *archivedb.DB) error {
	return ensureCurrent(
		ctx, database, pricing.FetchCatalogContext, time.Now(),
	)
}

// RefreshCurrent applies the online pricing lifecycle immediately, regardless
// of the most recent refresh attempt. When withWriteLock is non-nil, it wraps
// each database read/write phase while leaving upstream network fetches
// unlocked so local syncs do not block behind slow catalog downloads.
func RefreshCurrent(
	ctx context.Context,
	database *archivedb.DB,
	withWriteLock func(context.Context, func() error) error,
) error {
	return refreshCurrent(
		ctx, database, pricing.FetchCatalogContext, time.Now(), withWriteLock,
	)
}

func refreshCurrent(
	ctx context.Context,
	database *archivedb.DB,
	fetch func(context.Context) (pricing.Catalog, error),
	now time.Time,
	withWriteLock func(context.Context, func() error) error,
) error {
	return runCurrent(ctx, database, fetch, now, true, withWriteLock)
}

func ensureCurrent(
	ctx context.Context,
	database *archivedb.DB,
	fetch func(context.Context) (pricing.Catalog, error),
	now time.Time,
) error {
	return runCurrent(ctx, database, fetch, now, false, nil)
}

func runCurrent(
	ctx context.Context,
	database *archivedb.DB,
	fetch func(context.Context) (pricing.Catalog, error),
	now time.Time,
	force bool,
	withWriteLock func(context.Context, func() error) error,
) error {
	if withWriteLock == nil {
		withWriteLock = runUnlocked
	}
	gate := retainRefreshGate(database)
	if force {
		select {
		case <-gate.slot:
		default:
			releaseRefreshGateReference(database, gate)
			return nil
		}
	} else {
		select {
		case <-gate.slot:
		case <-ctx.Done():
			releaseRefreshGateReference(database, gate)
			return ctx.Err()
		}
	}
	defer func() {
		gate.slot <- struct{}{}
		releaseRefreshGateReference(database, gate)
	}()

	if force {
		_, err := refreshAtWithWriteLock(
			ctx, database, fetch, now, func(ctx context.Context) error { return SeedFallbackContext(ctx, database) }, withWriteLock,
		)
		return err
	}
	_, err := ensure(ctx, database, false, fetch, now)
	return err
}

// storeCatalog writes a fetched catalog, using the store's transaction when available.
func storeCatalog(ctx context.Context, database Store, catalog pricing.Catalog) error {
	if err := storeCatalogGenAI(ctx, database, catalog); err != nil {
		return err
	}
	if len(catalog.LiteLLM) == 0 && len(catalog.OpenRouter) == 0 {
		return nil
	}
	if atomic, ok := database.(interface {
		ReconcilePricingCatalog(context.Context, pricing.Catalog) error
	}); ok {
		return atomic.ReconcilePricingCatalog(ctx, catalog)
	}
	// Local archive processes retain their existing snapshot-before-write behavior.
	value, err := database.GetPricingMetaContext(ctx, pricing.OpenRouterModelsMetaKey)
	if err != nil {
		return err
	}
	existing, err := database.ListModelPricing(ctx)
	if err != nil {
		return fmt.Errorf("listing stored pricing: %w", err)
	}
	prices, retired, meta, err := PlanCatalog(catalog, existing, value)
	if err != nil {
		return err
	}
	return database.ReconcileModelPricingContext(ctx, prices, retired, meta)
}

func storeCatalogGenAI(ctx context.Context, database Store, catalog pricing.Catalog) error {
	if catalog.GenAI == nil {
		return nil
	}
	return database.UpsertGenAIPricing(ctx, db.GenAIPricingDocument{
		Version: catalog.GenAI.Version, SourceRef: catalog.GenAI.SourceRef,
		Source: usagedb.GenAIPricingSourceFetched, Data: catalog.GenAI.RawJSON(),
	})
}

// PlanCatalog reconciles a fetched catalog against stored prices and ownership.
func PlanCatalog(catalog pricing.Catalog, existing []db.ModelPricing, value string) ([]db.ModelPricing, []string, usagedb.PricingMeta, error) {
	previous, err := pricing.DecodeOpenRouterModels(value)
	if err != nil {
		return nil, nil, usagedb.PricingMeta{}, err
	}
	stored := make([]string, len(existing))
	for i, row := range existing {
		stored[i] = row.ModelPattern
	}
	prices, owned, retired := catalog.Reconcile(stored, previous)
	return dbModelPricing(prices), retired, usagedb.PricingMeta{Key: pricing.OpenRouterModelsMetaKey, Value: pricing.EncodeOpenRouterModels(owned)}, nil
}

func seedEmbeddedGenAI(ctx context.Context, database Store) error {
	embedded := pricing.EmbeddedGenAIDocument()
	return database.InsertMissingGenAIPricing(ctx, db.GenAIPricingDocument{
		Version: embedded.Version, SourceRef: embedded.SourceRef,
		Source: db.GenAIPricingSourceEmbedded, Data: embedded.RawJSON(),
	})
}

// storeFallbackContext writes the embedded catalog over the stored table. Like
// any non-OpenRouter source it outranks OpenRouter, so OpenRouter-owned
// rows it covers under another spelling are retired and rows it lists
// exactly pass to its ownership, in the same transaction, so a reseed
// never leaves an OpenRouter row beside or under an embedded one while
// the ownership list still claims it. Databases that never stored the
// list keep none.
func storeFallbackContext(ctx context.Context, database *archivedb.DB) error {
	value, err := database.GetPricingMetaContext(
		ctx, pricing.OpenRouterModelsMetaKey,
	)
	if err != nil {
		return err
	}
	previous, err := pricing.DecodeOpenRouterModels(value)
	if err != nil {
		return err
	}
	fallback := pricing.FallbackPricing()
	patterns := make([]string, len(fallback))
	for i, p := range fallback {
		patterns[i] = p.ModelPattern
	}
	retired := pricing.ShadowedPatterns(patterns, previous)
	var owned []string
	for _, pattern := range previous {
		if !slices.Contains(patterns, pattern) &&
			!slices.Contains(retired, pattern) {
			owned = append(owned, pattern)
		}
	}
	var meta usagedb.PricingMeta
	if value != "" {
		meta = usagedb.PricingMeta{
			Key:   pricing.OpenRouterModelsMetaKey,
			Value: pricing.EncodeOpenRouterModels(owned),
		}
	}
	return database.ReconcileModelPricingContext(
		ctx, dbModelPricing(fallback), retired, meta,
	)
}

func dbModelPricing(prices []pricing.ModelPricing) []db.ModelPricing {
	dbPrices := make([]db.ModelPricing, len(prices))
	for i, price := range prices {
		bands := make([]db.PricingBand, len(price.Bands))
		for j, band := range price.Bands {
			bands[j] = db.PricingBand{
				AboveInputTokens:       band.AboveInputTokens,
				InputPerMTok:           band.InputPerMTok,
				OutputPerMTok:          band.OutputPerMTok,
				CacheCreationPerMTok:   band.CacheCreationPerMTok,
				CacheCreation1hPerMTok: band.CacheCreation1hPerMTok,
				CacheReadPerMTok:       band.CacheReadPerMTok,
			}
		}
		dbPrices[i] = db.ModelPricing{
			ModelPattern:           price.ModelPattern,
			InputPerMTok:           price.InputPerMTok,
			OutputPerMTok:          price.OutputPerMTok,
			CacheCreationPerMTok:   price.CacheCreationPerMTok,
			CacheCreation1hPerMTok: price.CacheCreation1hPerMTok,
			CacheReadPerMTok:       price.CacheReadPerMTok,
			Bands:                  bands,
		}
	}
	return dbPrices
}
