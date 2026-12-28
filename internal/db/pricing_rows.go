package db

import (
	"context"
	"fmt"

	"go.kenn.io/agentsview/internal/money"
)

// ModelPricing holds per-model token pricing (per million tokens).
// CacheCreation1hPerMTok is the 1-hour-TTL cache-write rate; zero means
// none is published and 1h writes bill at CacheCreationPerMTok.
type ModelPricing struct {
	ModelPattern           string        `json:"model_pattern"`
	InputPerMTok           money.Money   `json:"input_per_mtok"`
	OutputPerMTok          money.Money   `json:"output_per_mtok"`
	CacheCreationPerMTok   money.Money   `json:"cache_creation_per_mtok"`
	CacheCreation1hPerMTok money.Money   `json:"cache_creation_1h_per_mtok"`
	CacheReadPerMTok       money.Money   `json:"cache_read_per_mtok"`
	UpdatedAt              string        `json:"updated_at"`
	Bands                  []PricingBand `json:"bands"`
}

type PricingBand struct {
	AboveInputTokens       int         `json:"above_input_tokens"`
	InputPerMTok           money.Money `json:"input_per_mtok"`
	OutputPerMTok          money.Money `json:"output_per_mtok"`
	CacheCreationPerMTok   money.Money `json:"cache_creation_per_mtok"`
	CacheCreation1hPerMTok money.Money `json:"cache_creation_1h_per_mtok"`
	CacheReadPerMTok       money.Money `json:"cache_read_per_mtok"`
	UpdatedAt              string      `json:"updated_at"`
}

// pricingMetaDataVersion is the first data version that keeps pricing
// metadata in pricing_meta. Older binaries read and write it as
// model_pricing rows.
const pricingMetaDataVersion = 181

// movePricingMetaLocked moves pricing metadata out of model_pricing.
// Archives before data version 181 stored each value as a model_pricing
// row whose pattern starts with "_" and whose updated_at held the value:
// a version string, an RFC 3339 time, or a JSON list of OpenRouter
// patterns. Queries over updated_at had to skip those rows, and one
// that did not reported the JSON list as the newest pricing time.
// The move runs in one transaction, so a crash leaves either layout.
func movePricingMetaLocked(ctx context.Context, w *WriteHandle) error {
	tx, err := w.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("starting pricing_meta migration: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	// A key already in pricing_meta was written later, so it wins.
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO pricing_meta (key, value)
		SELECT model_pattern, updated_at FROM model_pricing
		WHERE model_pattern LIKE '\_%' ESCAPE '\'
		ON CONFLICT(key) DO NOTHING`); err != nil {
		return fmt.Errorf("copying pricing metadata to pricing_meta: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM model_pricing
		WHERE model_pattern LIKE '\_%' ESCAPE '\'`); err != nil {
		return fmt.Errorf("deleting pricing metadata from model_pricing: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("committing pricing_meta migration: %w", err)
	}
	return nil
}
