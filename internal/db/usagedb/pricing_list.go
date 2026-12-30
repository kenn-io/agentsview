package usagedb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/pricing"
)

// ListModelPricing returns every pricing row with its bands.
func (store *Usage) ListModelPricing(
	ctx context.Context,
) ([]db.ModelPricing, error) {
	return store.listModelPricing(ctx)
}

// ListModelPricingWithOpenRouter returns every pricing row and the
// OpenRouter ownership list from one read transaction. A refresh writes
// both together, so separate reads could pair the old rows with the new
// list, and a push would then drop ownership of a row it still sends.
func (store *Usage) ListModelPricingWithOpenRouter(
	ctx context.Context,
) ([]db.ModelPricing, string, error) {
	tx, err := store.Reader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, "", fmt.Errorf("starting pricing read: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	prices, err := db.ListModelPricingFrom(ctx, tx)
	if err != nil {
		return nil, "", err
	}
	var owned string
	err = tx.QueryRowContext(ctx,
		`SELECT value FROM pricing_meta WHERE key = ?`,
		pricing.OpenRouterModelsMetaKey,
	).Scan(&owned)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, "", fmt.Errorf("reading OpenRouter models: %w", err)
	}
	return prices, owned, nil
}

func (store *Usage) listModelPricing(
	ctx context.Context,
) ([]db.ModelPricing, error) {
	return db.ListModelPricingFrom(ctx, store.Reader())
}
