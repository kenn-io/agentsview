package db

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"go.kenn.io/agentsview/internal/export"
	pricingpkg "go.kenn.io/agentsview/internal/pricing"
)

const GenAIPricingSourceEmbedded = "embedded"

// GenAIPricingDocument is the intact upstream GenAI Prices v2 JSON plus the
// provenance needed to identify embedded and refreshed copies.
type GenAIPricingDocument struct {
	Version   string
	SourceRef string
	Source    string
	Data      []byte
	UpdatedAt string
}

// GenAIEffectivePricingRow returns the pricing row of a stored GenAI Prices
// document, or of the embedded document when document is nil. A document
// this process parsed before, with the same bytes, is not parsed again.
func GenAIEffectivePricingRow(
	document *GenAIPricingDocument,
) (export.EffectivePricingRow, error) {
	if document == nil {
		embedded := pricingpkg.EmbeddedGenAIDocument()
		return export.EffectivePricingRow{
			GenAI: embedded.Prices, GenAIVersion: embedded.Version,
			GenAISource: export.PricingRowSourceEmbedded,
		}, nil
	}
	parsed, err := pricingpkg.ParseStoredGenAIDocument(
		document.Data, document.Version, document.SourceRef,
	)
	if err != nil {
		return export.EffectivePricingRow{}, fmt.Errorf(
			"parsing stored GenAI pricing document: %w", err,
		)
	}
	return GenAIPricingRow(parsed, document.Source, document.UpdatedAt), nil
}

func GenAIPricingRow(
	parsed pricingpkg.GenAIDocument, source, updatedAt string,
) export.EffectivePricingRow {
	var updated *time.Time
	if t, err := time.Parse(time.RFC3339Nano, updatedAt); err == nil {
		utc := t.UTC()
		updated = &utc
	}
	rowSource := export.PricingRowSourceFetched
	if source == GenAIPricingSourceEmbedded {
		rowSource = export.PricingRowSourceEmbedded
	}
	return export.EffectivePricingRow{
		GenAI: parsed.Prices, GenAIVersion: parsed.Version,
		GenAISource: rowSource, GenAIUpdatedAt: updated,
	}
}

func GetGenAIPricingFrom(
	ctx context.Context, q RecallQueryRower,
) (*GenAIPricingDocument, error) {
	var document GenAIPricingDocument
	err := q.QueryRowContext(ctx, `
		SELECT version, source_ref, source, data_json, updated_at
		FROM genai_pricing WHERE singleton = 1`).Scan(
		&document.Version,
		&document.SourceRef,
		&document.Source,
		&document.Data,
		&document.UpdatedAt,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading GenAI pricing document: %w", err)
	}
	return &document, nil
}
