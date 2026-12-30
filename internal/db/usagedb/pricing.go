package usagedb

import (
	"cmp"
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"

	"go.kenn.io/agentsview/internal/db"
)

// PricingChangeSummary describes how desired pricing rows compare
// with rows already stored in a backend.
type PricingChangeSummary struct {
	Total     int
	Missing   int
	Changed   int
	Unchanged int
}

const pricingWriteBatch = 100

// FilterChangedModelPricing returns the subset of desired rows that
// would actually insert or update pricing fields. UpdatedAt-only
// differences are intentionally ignored to match the upsert WHERE
// clause used by both SQLite and PostgreSQL.
func FilterChangedModelPricing(
	existing, desired []db.ModelPricing,
) (PricingChangeSummary, []db.ModelPricing) {
	byPattern := make(map[string]db.ModelPricing, len(existing))
	for _, p := range existing {
		byPattern[p.ModelPattern] = p
	}

	summary := PricingChangeSummary{Total: len(desired)}
	changed := make([]db.ModelPricing, 0, len(desired))
	for _, p := range desired {
		current, ok := byPattern[p.ModelPattern]
		if !ok {
			summary.Missing++
			changed = append(changed, p)
			continue
		}
		if pricingFieldsEqual(current, p) {
			summary.Unchanged++
			continue
		}
		summary.Changed++
		changed = append(changed, p)
	}
	return summary, changed
}

func pricingFieldsEqual(a, b db.ModelPricing) bool {
	return a.InputPerMTok == b.InputPerMTok &&
		a.OutputPerMTok == b.OutputPerMTok &&
		a.CacheCreationPerMTok == b.CacheCreationPerMTok &&
		a.CacheCreation1hPerMTok == b.CacheCreation1hPerMTok &&
		a.CacheReadPerMTok == b.CacheReadPerMTok &&
		pricingBandsEqual(a.Bands, b.Bands)
}

func pricingBandsEqual(a, b []db.PricingBand) bool {
	if len(a) != len(b) {
		return false
	}
	a = slices.Clone(a)
	b = slices.Clone(b)
	slices.SortFunc(a, comparePricingBands)
	slices.SortFunc(b, comparePricingBands)
	for i := range a {
		if comparePricingBands(a[i], b[i]) != 0 {
			return false
		}
	}
	return true
}

func comparePricingBands(a, b db.PricingBand) int {
	for _, comparison := range []int{
		cmp.Compare(a.AboveInputTokens, b.AboveInputTokens),
		cmp.Compare(a.InputPerMTok.Microdollars, b.InputPerMTok.Microdollars),
		cmp.Compare(a.OutputPerMTok.Microdollars, b.OutputPerMTok.Microdollars),
		cmp.Compare(a.CacheCreationPerMTok.Microdollars, b.CacheCreationPerMTok.Microdollars),
		cmp.Compare(a.CacheCreation1hPerMTok.Microdollars, b.CacheCreation1hPerMTok.Microdollars),
		cmp.Compare(a.CacheReadPerMTok.Microdollars, b.CacheReadPerMTok.Microdollars),
	} {
		if comparison != 0 {
			return comparison
		}
	}
	return 0
}

func sqlitePricingValues(
	b *strings.Builder, args *[]any, prices []db.ModelPricing,
) {
	for i, p := range prices {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(
			"(?, ?, ?, ?, ?, ?, strftime('%Y-%m-%dT%H:%M:%fZ','now'))",
		)
		*args = append(*args,
			p.ModelPattern,
			p.InputPerMTok.Microdollars,
			p.OutputPerMTok.Microdollars,
			p.CacheCreationPerMTok.Microdollars,
			p.CacheCreation1hPerMTok.Microdollars,
			p.CacheReadPerMTok.Microdollars,
		)
	}
}

func sqlitePricingUpsertStatement(prices []db.ModelPricing) (string, []any) {
	var b strings.Builder
	b.WriteString(`INSERT INTO model_pricing
		(model_pattern, input_microdollars_per_mtok, output_microdollars_per_mtok,
		 cache_creation_microdollars_per_mtok, cache_creation_1h_microdollars_per_mtok,
		 cache_read_microdollars_per_mtok, updated_at)
	VALUES `)
	args := make([]any, 0, len(prices)*6)
	sqlitePricingValues(&b, &args, prices)
	b.WriteString(`
	ON CONFLICT(model_pattern) DO UPDATE SET
		input_microdollars_per_mtok          = excluded.input_microdollars_per_mtok,
		output_microdollars_per_mtok         = excluded.output_microdollars_per_mtok,
		cache_creation_microdollars_per_mtok = excluded.cache_creation_microdollars_per_mtok,
		cache_creation_1h_microdollars_per_mtok = excluded.cache_creation_1h_microdollars_per_mtok,
		cache_read_microdollars_per_mtok     = excluded.cache_read_microdollars_per_mtok,
		updated_at              = excluded.updated_at
	WHERE model_pricing.input_microdollars_per_mtok IS NOT excluded.input_microdollars_per_mtok
		OR model_pricing.output_microdollars_per_mtok IS NOT excluded.output_microdollars_per_mtok
		OR model_pricing.cache_creation_microdollars_per_mtok IS NOT
			excluded.cache_creation_microdollars_per_mtok
		OR model_pricing.cache_creation_1h_microdollars_per_mtok IS NOT
			excluded.cache_creation_1h_microdollars_per_mtok
		OR model_pricing.cache_read_microdollars_per_mtok IS NOT
			excluded.cache_read_microdollars_per_mtok`)
	return b.String(), args
}

func sqlitePricingInsertMissingStatement(
	prices []db.ModelPricing,
) (string, []any) {
	var b strings.Builder
	b.WriteString(`INSERT INTO model_pricing
		(model_pattern, input_microdollars_per_mtok, output_microdollars_per_mtok,
		 cache_creation_microdollars_per_mtok, cache_creation_1h_microdollars_per_mtok,
		 cache_read_microdollars_per_mtok, updated_at)
	VALUES `)
	args := make([]any, 0, len(prices)*6)
	sqlitePricingValues(&b, &args, prices)
	b.WriteString(`
	ON CONFLICT(model_pattern) DO NOTHING`)
	return b.String(), args
}

// UpsertModelPricing inserts or replaces pricing rows in a
// single transaction.
func (store *Usage) UpsertModelPricing(
	prices []db.ModelPricing,
) error {
	return store.UpsertModelPricingContext(context.Background(), prices)
}

// UpsertModelPricingContext is UpsertModelPricing with caller cancellation.
func (store *Usage) UpsertModelPricingContext(
	ctx context.Context, prices []db.ModelPricing,
) error {
	return store.ReconcileModelPricingContext(ctx, prices, nil, PricingMeta{})
}

// PricingMeta is a pricing_meta value (see SetPricingMeta) written in
// the same transaction as a pricing reconciliation. A zero Key writes
// nothing.
type PricingMeta struct {
	Key   string
	Value string
}

// ReconcileModelPricing deletes removePatterns, upserts prices, and
// writes meta in one transaction. A pattern that is both removed and
// desired ends up upserted, so retiring one source's row never drops a
// pattern another source still publishes.
func (store *Usage) ReconcileModelPricing(
	prices []db.ModelPricing, removePatterns []string, meta PricingMeta,
) error {
	return store.ReconcileModelPricingContext(
		context.Background(), prices, removePatterns, meta,
	)
}

// ReconcileModelPricingContext is ReconcileModelPricing with caller
// cancellation.
func (store *Usage) ReconcileModelPricingContext(
	ctx context.Context,
	prices []db.ModelPricing,
	removePatterns []string,
	meta PricingMeta,
) error {
	if err := store.RequireWritable(); err != nil {
		return err
	}
	if len(prices) == 0 && len(removePatterns) == 0 && meta.Key == "" {
		return nil
	}

	if err := store.LockWriterCtx(ctx); err != nil {
		return err
	}
	defer store.Mu.Unlock()

	existing, err := store.listModelPricing(ctx)
	if err != nil {
		return fmt.Errorf(
			"listing current pricing before upsert: %w", err,
		)
	}
	removeSet := make(map[string]struct{}, len(removePatterns))
	for _, pattern := range removePatterns {
		removeSet[pattern] = struct{}{}
	}
	kept := make([]db.ModelPricing, 0, len(existing))
	for _, price := range existing {
		if _, removing := removeSet[price.ModelPattern]; !removing {
			kept = append(kept, price)
		}
	}
	_, prices = FilterChangedModelPricing(kept, prices)
	if len(prices) == 0 && len(removePatterns) == 0 && meta.Key == "" {
		return nil
	}

	tx, err := store.Writer().BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("beginning pricing upsert: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := deleteModelPricingTx(ctx, tx, removePatterns); err != nil {
		return err
	}
	for i := 0; i < len(prices); i += pricingWriteBatch {
		end := min(i+pricingWriteBatch, len(prices))
		query, args := sqlitePricingUpsertStatement(prices[i:end])
		if _, err := tx.ExecContext(ctx, query, args...); err != nil {
			return fmt.Errorf(
				"upserting pricing batch starting at %d: %w",
				i, err,
			)
		}
	}
	for _, price := range prices {
		if _, err := tx.ExecContext(ctx, `
			UPDATE model_pricing
			SET updated_at = CASE
				WHEN updated_at >= strftime('%Y-%m-%dT%H:%M:%fZ','now')
				THEN strftime(
					'%Y-%m-%dT%H:%M:%fZ', updated_at, '+0.001 seconds')
				ELSE strftime('%Y-%m-%dT%H:%M:%fZ','now')
			END
			WHERE model_pattern = ?`, price.ModelPattern); err != nil {
			return fmt.Errorf(
				"advancing pricing timestamp for %q: %w",
				price.ModelPattern,
				err,
			)
		}
	}
	if err := replaceModelPricingBands(ctx, tx, prices); err != nil {
		return err
	}
	if meta.Key != "" {
		if _, err := tx.ExecContext(ctx,
			setPricingMetaSQL, meta.Key, meta.Value,
		); err != nil {
			return fmt.Errorf(
				"setting pricing meta %q: %w", meta.Key, err,
			)
		}
	}
	return tx.Commit()
}

func deleteModelPricingTx(
	ctx context.Context, tx *sql.Tx, patterns []string,
) error {
	for i := 0; i < len(patterns); i += pricingWriteBatch {
		end := min(i+pricingWriteBatch, len(patterns))
		placeholders := make([]string, end-i)
		args := make([]any, end-i)
		for j, pattern := range patterns[i:end] {
			placeholders[j] = "?"
			args[j] = pattern
		}
		in := strings.Join(placeholders, ", ")
		for _, table := range []string{
			"model_pricing_bands", "model_pricing",
		} {
			if _, err := tx.ExecContext(ctx,
				`DELETE FROM `+table+` WHERE model_pattern IN (`+in+`)`,
				args...,
			); err != nil {
				return fmt.Errorf(
					"deleting %s rows starting at %d: %w", table, i, err,
				)
			}
		}
	}
	return nil
}

func replaceModelPricingBands(
	ctx context.Context, tx *sql.Tx, prices []db.ModelPricing,
) error {
	for _, price := range prices {
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM model_pricing_bands WHERE model_pattern = ?`,
			price.ModelPattern,
		); err != nil {
			return fmt.Errorf(
				"deleting pricing bands for %q: %w",
				price.ModelPattern,
				err,
			)
		}
		for _, band := range price.Bands {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO model_pricing_bands
					(model_pattern, above_input_tokens,
					 input_microdollars_per_mtok, output_microdollars_per_mtok,
					 cache_creation_microdollars_per_mtok,
					 cache_creation_1h_microdollars_per_mtok,
					 cache_read_microdollars_per_mtok, updated_at)
				VALUES (?, ?, ?, ?, ?, ?, ?, strftime('%Y-%m-%dT%H:%M:%fZ','now'))`,
				price.ModelPattern,
				band.AboveInputTokens,
				band.InputPerMTok.Microdollars,
				band.OutputPerMTok.Microdollars,
				band.CacheCreationPerMTok.Microdollars,
				band.CacheCreation1hPerMTok.Microdollars,
				band.CacheReadPerMTok.Microdollars,
			); err != nil {
				return fmt.Errorf(
					"inserting pricing band %d for %q: %w",
					band.AboveInputTokens,
					price.ModelPattern,
					err,
				)
			}
		}
	}
	return nil
}

// DeleteModelPricing removes pricing rows by exact model pattern.
// Used by the version-gated fallback seed to drop stale curated alias
// rows that a previous binary seeded but the current fallback set no
// longer carries (an exact-match row would otherwise shadow the
// date-based pricing path for those names).
func (store *Usage) DeleteModelPricing(patterns []string) error {
	return store.DeleteModelPricingContext(context.Background(), patterns)
}

// DeleteModelPricingContext is DeleteModelPricing with caller cancellation.
func (store *Usage) DeleteModelPricingContext(
	ctx context.Context, patterns []string,
) error {
	if err := store.RequireWritable(); err != nil {
		return err
	}
	if len(patterns) == 0 {
		return nil
	}

	if err := store.LockWriterCtx(ctx); err != nil {
		return err
	}
	defer store.Mu.Unlock()

	placeholders := make([]string, len(patterns))
	args := make([]any, len(patterns))
	for i, p := range patterns {
		placeholders[i] = "?"
		args[i] = p
	}
	_, err := store.Writer().ExecContext(ctx,
		`DELETE FROM model_pricing
		 WHERE model_pattern IN (`+strings.Join(placeholders, ",")+`)`,
		args...,
	)
	if err != nil {
		return fmt.Errorf("deleting pricing rows: %w", err)
	}
	return nil
}

// GetPricingMeta reads a value from pricing_meta. Returns "" if not
// found.
func (store *Usage) GetPricingMeta(key string) (string, error) {
	return store.GetPricingMetaContext(context.Background(), key)
}

// GetPricingMetaContext is GetPricingMeta with caller cancellation.
func (store *Usage) GetPricingMetaContext(ctx context.Context, key string) (string, error) {
	var val string
	err := store.Reader().QueryRowContext(ctx,
		`SELECT value FROM pricing_meta WHERE key = ?`, key,
	).Scan(&val)
	if err == sql.ErrNoRows {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf(
			"reading pricing meta %q: %w", key, err,
		)
	}
	return val, nil
}

const setPricingMetaSQL = `INSERT INTO pricing_meta (key, value)
	 VALUES (?, ?)
	 ON CONFLICT(key) DO UPDATE SET value = excluded.value`

// SetPricingMeta stores a value in pricing_meta.
func (store *Usage) SetPricingMeta(key, value string) error {
	return store.SetPricingMetaContext(context.Background(), key, value)
}

// SetPricingMetaContext is SetPricingMeta with caller cancellation.
func (store *Usage) SetPricingMetaContext(ctx context.Context, key, value string) error {
	_, err := store.Writer().ExecContext(ctx,
		setPricingMetaSQL, key, value,
	)
	if err != nil {
		return fmt.Errorf(
			"setting pricing meta %q: %w", key, err,
		)
	}
	return nil
}

// CopyModelPricingFrom copies every model_pricing row, the GenAI
// pricing document, and pricing_meta values such as the fallback-version
// and refresh-attempt markers from the database file at sourcePath.
// Called during a resync so the rebuilt DB keeps pricing across the
// swap; without it every usage cost reads as zero until the next
// daemon startup re-seeds the table.
func (store *Usage) CopyModelPricingFrom(ctx context.Context, sourcePath string) error {
	store.Mu.Lock()
	defer store.Mu.Unlock()

	// Pin a single connection: ATTACH is connection-scoped and
	// database/sql's pool doesn't guarantee the same underlying
	// connection across separate Exec calls.
	conn, err := store.Writer().Conn(ctx)
	if err != nil {
		return fmt.Errorf("acquiring connection: %w", err)
	}
	defer conn.Close()

	if _, err := conn.ExecContext(
		ctx, "ATTACH DATABASE ? AS old_db", sourcePath,
	); err != nil {
		return fmt.Errorf("attaching source db: %w", err)
	}
	defer func() {
		_, _ = db.ExecWithoutCancel(ctx, conn, "DETACH DATABASE old_db")
	}()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("beginning model pricing copy: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `
		INSERT OR REPLACE INTO model_pricing
			(model_pattern, input_microdollars_per_mtok, output_microdollars_per_mtok,
			 cache_creation_microdollars_per_mtok, cache_creation_1h_microdollars_per_mtok,
			 cache_read_microdollars_per_mtok, updated_at)
		SELECT model_pattern, input_microdollars_per_mtok, output_microdollars_per_mtok,
			cache_creation_microdollars_per_mtok, cache_creation_1h_microdollars_per_mtok,
			cache_read_microdollars_per_mtok, updated_at
		FROM old_db.model_pricing`,
	); err != nil {
		return fmt.Errorf("copying model pricing: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT OR REPLACE INTO model_pricing_bands
			(model_pattern, above_input_tokens,
			 input_microdollars_per_mtok, output_microdollars_per_mtok,
			 cache_creation_microdollars_per_mtok,
			 cache_creation_1h_microdollars_per_mtok,
			 cache_read_microdollars_per_mtok, updated_at)
		SELECT model_pattern, above_input_tokens,
			input_microdollars_per_mtok, output_microdollars_per_mtok,
			cache_creation_microdollars_per_mtok,
			cache_creation_1h_microdollars_per_mtok,
			cache_read_microdollars_per_mtok, updated_at
		FROM old_db.model_pricing_bands`,
	); err != nil {
		return fmt.Errorf("copying model pricing bands: %w", err)
	}
	// The source archive was opened by this binary, which moved its
	// metadata into pricing_meta.
	if _, err := tx.ExecContext(ctx, `
		INSERT OR REPLACE INTO pricing_meta (key, value)
		SELECT key, value FROM old_db.pricing_meta`,
	); err != nil {
		return fmt.Errorf("copying pricing metadata: %w", err)
	}
	var hasGenAI bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(
		SELECT 1 FROM old_db.sqlite_master
		WHERE type = 'table' AND name = 'genai_pricing'
	)`).Scan(&hasGenAI); err != nil {
		return fmt.Errorf("checking GenAI pricing storage: %w", err)
	}
	if hasGenAI {
		if _, err := tx.ExecContext(ctx, `
			INSERT OR REPLACE INTO genai_pricing
				(singleton, version, source_ref, source, data_json, updated_at)
			SELECT singleton, version, source_ref, source, data_json, updated_at
			FROM old_db.genai_pricing`); err != nil {
			return fmt.Errorf("copying GenAI pricing document: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("committing model pricing copy: %w", err)
	}
	return nil
}

// InsertMissingModelPricing inserts pricing rows only for model
// patterns not already present, leaving existing rows untouched.
// Used by the direct CLI usage path to guarantee fallback rates
// exist without clobbering richer LiteLLM rows a running server may
// have written. Unlike UpsertModelPricing (ON CONFLICT DO UPDATE),
// this is non-destructive (ON CONFLICT DO NOTHING).
func (store *Usage) InsertMissingModelPricing(ctx context.Context,
	prices []db.ModelPricing,
) error {
	store.Mu.Lock()
	defer store.Mu.Unlock()
	existing, err := store.listModelPricing(ctx)
	if err != nil {
		return fmt.Errorf("listing current pricing before insert: %w", err)
	}
	existingPatterns := make(map[string]struct{}, len(existing))
	for _, price := range existing {
		existingPatterns[price.ModelPattern] = struct{}{}
	}
	missing := make([]db.ModelPricing, 0, len(prices))
	for _, price := range prices {
		if _, exists := existingPatterns[price.ModelPattern]; !exists {
			missing = append(missing, price)
		}
	}
	prices = missing
	if len(prices) == 0 {
		return nil
	}

	tx, err := store.Writer().Begin(ctx)
	if err != nil {
		return fmt.Errorf("beginning pricing insert: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	for i := 0; i < len(prices); i += pricingWriteBatch {
		end := min(i+pricingWriteBatch, len(prices))
		query, args := sqlitePricingInsertMissingStatement(prices[i:end])
		if _, err := tx.ExecContext(ctx, query, args...); err != nil {
			return fmt.Errorf(
				"inserting pricing batch starting at %d: %w",
				i, err,
			)
		}
	}
	if err := replaceModelPricingBands(ctx, tx, prices); err != nil {
		return err
	}
	return tx.Commit()
}

// HasModelPricingRows reports whether any pricing rows are stored.
func (store *Usage) HasModelPricingRows(ctx context.Context) (bool, error) {
	var exists bool
	err := store.Reader().QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM model_pricing)`,
	).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("checking pricing rows: %w", err)
	}
	return exists, nil
}

// GetModelPricing returns pricing for an exact model match.
// Returns nil, nil if not found.
func (store *Usage) GetModelPricing(
	model string,
) (*db.ModelPricing, error) {
	prices, err := store.listModelPricing(context.Background())
	if err != nil {
		return nil, fmt.Errorf(
			"getting pricing %q: %w", model, err,
		)
	}
	for i := range prices {
		if prices[i].ModelPattern == model {
			return &prices[i], nil
		}
	}
	return nil, nil
}
