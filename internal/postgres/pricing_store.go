package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"time"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/pricing"
	"go.kenn.io/agentsview/internal/pricingrefresh"
)

// PricingStore keeps a hosted tenant's pricing tables current without a local
// archive. Writes take the lock used by pricing sync, so a refresh and a push
// never interleave.
type PricingStore struct {
	pg *sql.DB
}

// NewPricingStore returns a PricingStore over a tenant-scoped connection.
func NewPricingStore(pg *sql.DB) *PricingStore {
	return &PricingStore{pg: pg}
}

func (s *PricingStore) GetPricingMetaContext(ctx context.Context, key string) (string, error) {
	return readPGPricingMeta(ctx, s.pg, key)
}

func (s *PricingStore) SetPricingMetaContext(ctx context.Context, key, value string) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		return upsertPGPricingMeta(ctx, tx, key, value)
	})
}

func (s *PricingStore) ListModelPricing(ctx context.Context) ([]db.ModelPricing, error) {
	return listPGModelPricing(ctx, s.pg)
}

// InsertMissingModelPricing fills gaps without changing saved prices.
func (s *PricingStore) InsertMissingModelPricing(ctx context.Context, prices []db.ModelPricing) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		existing, err := listPGModelPricing(ctx, tx)
		if err != nil {
			return err
		}
		patterns := make([]string, len(existing))
		for i, row := range existing {
			patterns[i] = row.ModelPattern
		}
		candidates := make([]string, len(prices))
		for i, row := range prices {
			candidates[i] = row.ModelPattern
		}
		covered := pricing.CoveredPatterns(patterns, candidates)
		aliases := pricing.DateAliasedModels()
		missing := make([]db.ModelPricing, 0, len(prices))
		for _, row := range prices {
			if !slices.Contains(covered, row.ModelPattern) && !slices.Contains(aliases, row.ModelPattern) {
				missing = append(missing, row)
			}
		}
		return reconcileModelPricing(ctx, tx, missing, nil)
	})
}

// ReconcilePricingCatalog plans and writes against one locked pricing snapshot.
func (s *PricingStore) ReconcilePricingCatalog(ctx context.Context, catalog pricing.Catalog) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		value, err := readPGPricingMeta(ctx, tx, pricing.OpenRouterModelsMetaKey)
		if err != nil {
			return err
		}
		existing, err := listPGModelPricing(ctx, tx)
		if err != nil {
			return err
		}
		prices, retired, meta, err := pricingrefresh.PlanCatalog(catalog, existing, value)
		if err != nil {
			return err
		}
		if err := reconcileModelPricing(ctx, tx, prices, retired); err != nil {
			return err
		}
		return upsertPGPricingMeta(ctx, tx, meta.Key, meta.Value)
	})
}

// ReconcileModelPricingContext writes rows, removals, and metadata in one transaction.
func (s *PricingStore) ReconcileModelPricingContext(
	ctx context.Context, prices []db.ModelPricing,
	removePatterns []string, meta db.PricingMeta,
) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		if err := reconcileModelPricing(ctx, tx, prices, removePatterns); err != nil {
			return fmt.Errorf("reconciling pg model pricing: %w", err)
		}
		if meta.Key == "" {
			return nil
		}
		return upsertPGPricingMeta(ctx, tx, meta.Key, meta.Value)
	})
}

// InsertMissingGenAIPricing writes the embedded GenAI document when none is
// stored, or replaces an older embedded one, never a fetched one.
func (s *PricingStore) InsertMissingGenAIPricing(
	ctx context.Context, document db.GenAIPricingDocument,
) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		existing, err := loadPGGenAIPricingState(ctx, tx)
		if err != nil {
			return err
		}
		if existing != nil && (existing.Source != db.GenAIPricingSourceEmbedded ||
			document.Source != db.GenAIPricingSourceEmbedded ||
			existing.Matches(&document)) {
			return nil
		}
		return upsertGenAIPricingNow(ctx, tx, document)
	})
}

// UpsertGenAIPricing replaces the GenAI document when its content changed,
// stamping it with the time of the change as the local archive does.
func (s *PricingStore) UpsertGenAIPricing(
	ctx context.Context, document db.GenAIPricingDocument,
) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		existing, err := loadPGGenAIPricingState(ctx, tx)
		if err != nil {
			return err
		}
		if existing.Matches(&document) {
			return nil
		}
		return upsertGenAIPricingNow(ctx, tx, document)
	})
}

func upsertGenAIPricingNow(ctx context.Context, tx *sql.Tx, document db.GenAIPricingDocument) error {
	if document.UpdatedAt == "" {
		document.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	}
	return upsertPGGenAIPricing(ctx, tx, document)
}

func (s *PricingStore) write(ctx context.Context, work func(*sql.Tx) error) error {
	tx, err := s.pg.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("beginning pg pricing write: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := lockSyncMetadataRow(ctx, tx, pricingSyncLockKey); err != nil {
		return fmt.Errorf("locking pg model pricing: %w", err)
	}
	if err := work(tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("committing pg pricing write: %w", err)
	}
	return nil
}
