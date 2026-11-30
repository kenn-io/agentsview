package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ccoveille/go-safecast/v2"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/money"
	"go.kenn.io/agentsview/internal/pricing"
)

type pricingLoad struct {
	done    chan struct{}
	cancel  context.CancelFunc
	waiters int
	prices  []export.EffectivePricingRow
	err     error
}

// A borrowed view loads pricing synchronously on its existing connection.
// It never waits for detached work that could need another pool slot, and
// neither the transaction nor these immutable rows escape the operation.
type pricingSnapshot struct {
	loaded bool
	rows   []export.EffectivePricingRow
	frozen bool
	custom map[string]config.CustomModelRate
}

func pricingRowsToMap(prices []db.ModelPricing) map[string]export.ModelRates {
	fallback := db.FallbackRateMap()
	out := make(map[string]export.ModelRates, len(prices))
	for _, p := range prices {
		rates := db.ModelPricingRates(p)
		rates.Source = db.ModelPricingSource(p.ModelPattern, rates, fallback)
		out[p.ModelPattern] = rates
	}
	return out
}

func clonePricingRows(
	in []export.EffectivePricingRow,
) []export.EffectivePricingRow {
	out := make([]export.EffectivePricingRow, len(in))
	for i, row := range in {
		row.Rates.Bands = append([]export.PricingBand(nil), row.Rates.Bands...)
		out[i] = row
	}
	return out
}

type pgGenAIPricingQuerier interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func queryPGGenAIPricing(ctx context.Context, q pgGenAIPricingQuerier, allowMissing bool) (*db.GenAIPricingDocument, error) {
	var document db.GenAIPricingDocument
	var updatedAt sql.NullTime
	err := q.QueryRowContext(ctx, `
		SELECT version, source_ref, source, data_json, updated_at
		FROM genai_pricing WHERE singleton = 1`).Scan(
		&document.Version, &document.SourceRef, &document.Source,
		&document.Data, &updatedAt,
	)
	if err == sql.ErrNoRows || allowMissing && isUndefinedTable(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading pg GenAI pricing document: %w", err)
	}
	document.UpdatedAt = db.FormatMirrorPricingTime(updatedAt)
	return &document, nil
}

// loadPGGenAIPricingState reads the mirror's GenAI pricing document without
// its data, which a push compares by digest instead of transferring. A
// missing table reads as a missing document, as in loadPGGenAIPricingRow.
func loadPGGenAIPricingState(
	ctx context.Context, q pgGenAIPricingQuerier,
) (*db.GenAIPricingState, error) {
	var state db.GenAIPricingState
	var digest pushDigest
	var updatedAt sql.NullTime
	err := q.QueryRowContext(ctx, `
		SELECT version, source_ref, source, sha256(data_json), updated_at
		FROM genai_pricing WHERE singleton = 1`).Scan(
		&state.Version, &state.SourceRef, &state.Source,
		&digest, &updatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) || isUndefinedTable(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading pg GenAI pricing state: %w", err)
	}
	state.DataSHA256 = string(digest)
	state.UpdatedAt = db.FormatMirrorPricingTime(updatedAt)
	return &state, nil
}

// Optional-table fallbacks must not issue a failing statement in a transaction:
// PostgreSQL keeps that transaction aborted even when its error is handled.
func pricingTablesPresent(ctx context.Context, q pgGenAIPricingQuerier, tables ...string) (bool, error) {
	pb := &paramBuilder{}
	checks := make([]string, len(tables))
	for i, table := range tables {
		checks[i] = "to_regclass(" + pb.add(table) + ") IS NOT NULL"
	}
	var present bool
	err := q.QueryRowContext(ctx, "SELECT "+strings.Join(checks, " AND "), pb.args...).Scan(&present)
	if err != nil {
		return false, fmt.Errorf("checking optional pg pricing tables: %w", err)
	}
	return present, nil
}

// loadPGGenAIPricingRow returns the GenAI pricing row. It asks the database
// for the stored document's SHA-256 first and reads the document, several
// hundred KB, only when this process has not parsed those bytes yet.
// PostgreSQL's sha256 returns raw bytes and CockroachDB's returns hex; both
// scan into a byte slice.
func loadPGGenAIPricingRow(
	ctx context.Context, q pgGenAIPricingQuerier, allowMissing bool,
) (export.EffectivePricingRow, error) {
	var digest db.GenAIPricingDigest
	var sum []byte
	var updatedAt sql.NullTime
	err := q.QueryRowContext(ctx, `
		SELECT version, source_ref, source, updated_at, sha256(data_json)
		FROM genai_pricing WHERE singleton = 1`).Scan(
		&digest.Version, &digest.SourceRef, &digest.Source,
		&updatedAt, &sum,
	)
	if errors.Is(err, sql.ErrNoRows) || allowMissing && isUndefinedTable(err) {
		return db.GenAIEffectivePricingRow(nil)
	}
	if err != nil {
		return export.EffectivePricingRow{}, fmt.Errorf(
			"reading pg GenAI pricing digest: %w", err,
		)
	}
	digest.UpdatedAt = db.FormatMirrorPricingTime(updatedAt)
	if digest.Sum, err = db.ParseGenAIPricingSum(sum); err != nil {
		return export.EffectivePricingRow{}, fmt.Errorf("postgres: %w", err)
	}
	if row, ok := db.CachedGenAIEffectivePricingRow(digest); ok {
		return row, nil
	}
	document, err := queryPGGenAIPricing(ctx, q, allowMissing)
	if err != nil {
		return export.EffectivePricingRow{}, err
	}
	row, err := db.GenAIEffectivePricingRow(document)
	if err != nil {
		return export.EffectivePricingRow{}, fmt.Errorf("postgres: %w", err)
	}
	return row, nil
}

func (s *Store) loadPricingMap(
	ctx context.Context,
) ([]export.EffectivePricingRow, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.readTx != nil {
		if !s.pricingSnapshot.loaded {
			rows, err := s.readPricingMap(ctx)
			if err != nil {
				return nil, err
			}
			s.pricingSnapshot.rows = rows
			s.pricingSnapshot.loaded = true
		}
		return clonePricingRows(s.pricingSnapshot.rows), nil
	}
	load := s.startPricingLoad()
	defer s.leavePricingLoad(load)

	select {
	case <-load.done:
		if load.err != nil {
			return nil, load.err
		}
		return clonePricingRows(load.prices), nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (s *Store) startPricingLoad() *pricingLoad {
	s.runtimeState().pricingLoadMu.Lock()
	defer s.runtimeState().pricingLoadMu.Unlock()
	if s.runtimeState().pricingLoad != nil {
		s.runtimeState().pricingLoad.waiters++
		return s.runtimeState().pricingLoad
	}

	// The shared load belongs to no single waiter, so it carries none of
	// their request values. The last waiter to leave cancels it.
	ctx, cancel := context.WithCancel(context.Background())
	load := &pricingLoad{
		done:    make(chan struct{}),
		cancel:  cancel,
		waiters: 1,
	}
	s.runtimeState().pricingLoad = load
	go s.runPricingLoad(ctx, load)
	return load
}

func (s *Store) runPricingLoad(ctx context.Context, load *pricingLoad) {
	defer load.cancel()
	prices, err := s.readPricingMap(ctx)
	s.runtimeState().pricingLoadMu.Lock()
	defer s.runtimeState().pricingLoadMu.Unlock()
	load.err = err
	load.prices = prices
	if s.runtimeState().pricingLoad == load {
		s.runtimeState().pricingLoad = nil
	}
	close(load.done)
}

func (s *Store) readPricingMap(ctx context.Context) ([]export.EffectivePricingRow, error) {
	out := map[string]export.ModelRates{}
	dbRows, err := s.mergeDBPricing(ctx, out)
	if err == nil && dbRows == 0 {
		out = db.FallbackRateMap()
	}
	var prices []export.EffectivePricingRow
	if err == nil {
		if s.pricingSnapshot != nil && s.pricingSnapshot.frozen {
			applyCustomPricing(out, s.pricingSnapshot.custom)
		} else {
			s.runtimeState().pricingMu.Lock()
			s.applyCustomPricing(out)
			s.runtimeState().pricingMu.Unlock()
		}
		prices = db.PricingMapRows(out)
		var row export.EffectivePricingRow
		if s.readTx == nil {
			row, err = loadPGGenAIPricingRow(ctx, s.pg, true)
		} else {
			var present bool
			present, err = pricingTablesPresent(ctx, s.pg, "genai_pricing")
			switch {
			case err == nil && present:
				row, err = loadPGGenAIPricingRow(ctx, s.pg, false)
			case err == nil:
				row, err = db.GenAIEffectivePricingRow(nil)
			}
		}
		if err == nil {
			prices = append(prices, row)
		}
	}

	return prices, err
}

func (s *Store) leavePricingLoad(load *pricingLoad) {
	var cancel context.CancelFunc
	s.runtimeState().pricingLoadMu.Lock()
	load.waiters--
	if load.waiters == 0 {
		if s.runtimeState().pricingLoad == load {
			s.runtimeState().pricingLoad = nil
		}
		cancel = load.cancel
	}
	s.runtimeState().pricingLoadMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (s *Store) forgetPricingLoad() {
	s.runtimeState().pricingLoadMu.Lock()
	defer s.runtimeState().pricingLoadMu.Unlock()
	s.runtimeState().pricingLoad = nil
}

// mergeDBPricing layers rows from the PG model_pricing table onto
// out. A missing table is treated as "no DB overrides" so that
// custom_model_pricing still applies on fresh PG installs where
// `agentsview pg push` has not run yet.
func (s *Store) mergeDBPricing(
	ctx context.Context, out map[string]export.ModelRates,
) (int, error) {
	if s.readTx != nil {
		present, err := pricingTablesPresent(ctx, s.pg, "model_pricing", "model_pricing_bands")
		if err != nil || !present {
			return 0, err
		}
	}
	rows, err := s.pg.QueryContext(
		ctx,
		pgModelPricingSelect,
	)
	if err != nil {
		if s.readTx == nil && isUndefinedTable(err) {
			return 0, nil
		}
		return 0, fmt.Errorf("querying pg pricing: %w", err)
	}
	defer rows.Close()

	prices, err := scanPGModelPricingRows(rows)
	if err != nil {
		return 0, err
	}
	fallback := db.FallbackRateMap()
	usableRows := 0
	for _, p := range prices {
		rates := db.ModelPricingRates(p)
		rates.Source = db.ModelPricingSource(p.ModelPattern, rates, fallback)
		out[p.ModelPattern] = rates
		usableRows++
	}
	return usableRows, nil
}

// applyCustomPricing overlays user-configured rates onto out, letting
// custom entries win over both DB and fallback pricing for the same
// model. Kept separate from loadPricingMap so unit tests can exercise
// the override step without a live PostgreSQL connection.
func (s *Store) applyCustomPricing(out map[string]export.ModelRates) {
	applyCustomPricing(out, s.runtimeState().customPricing)
}

func applyCustomPricing(out map[string]export.ModelRates, custom map[string]config.CustomModelRate) {
	for model, cp := range custom {
		if cp.PriceAs != "" {
			continue
		}
		rates := export.ModelRates{
			InputPerMTok: money.Money{
				Microdollars: cp.InputMicrodollarsPerMTok,
			},
			OutputPerMTok: money.Money{
				Microdollars: cp.OutputMicrodollarsPerMTok,
			},
			CacheWritePerMTok: money.Money{
				Microdollars: cp.CacheCreationMicrodollarsPerMTok,
			},
			CacheWrite1hPerMTok: money.Money{
				Microdollars: cp.CacheCreation1hMicrodollarsPerMTok,
			},
			CacheReadPerMTok: money.Money{
				Microdollars: cp.CacheReadMicrodollarsPerMTok,
			},
		}
		rates.Source = export.PricingRowSourceCustom
		out[model] = rates
	}
}

const pricingUpsertBatch = 100

const pgModelPricingSelect = `SELECT
	p.model_pattern,
	p.input_microdollars_per_mtok,
	p.output_microdollars_per_mtok,
	p.cache_creation_microdollars_per_mtok,
	p.cache_creation_1h_microdollars_per_mtok,
	p.cache_read_microdollars_per_mtok,
	p.updated_at,
	b.above_input_tokens,
	b.input_microdollars_per_mtok,
	b.output_microdollars_per_mtok,
	b.cache_creation_microdollars_per_mtok,
	b.cache_creation_1h_microdollars_per_mtok,
	b.cache_read_microdollars_per_mtok,
	b.updated_at
FROM model_pricing p
LEFT JOIN model_pricing_bands b ON b.model_pattern = p.model_pattern
ORDER BY p.model_pattern, b.above_input_tokens`

func pgPricingUpsertStatement(
	prices []db.ModelPricing, defaultUpdatedAt string,
) (string, []any, error) {
	var b strings.Builder
	b.WriteString(`INSERT INTO model_pricing
		(model_pattern, input_microdollars_per_mtok, output_microdollars_per_mtok,
		 cache_creation_microdollars_per_mtok, cache_creation_1h_microdollars_per_mtok,
		 cache_read_microdollars_per_mtok, updated_at)
	VALUES `)
	args := make([]any, 0, len(prices)*7)
	for i, p := range prices {
		if i > 0 {
			b.WriteString(", ")
		}
		base := i*7 + 1
		fmt.Fprintf(
			&b,
			"($%d, $%d, $%d, $%d, $%d, $%d, $%d)",
			base, base+1, base+2, base+3, base+4, base+5, base+6,
		)
		updatedAt, err := pgPricingTime(p.UpdatedAt, defaultUpdatedAt)
		if err != nil {
			return "", nil, fmt.Errorf("pricing for %q: %w", p.ModelPattern, err)
		}
		args = append(args,
			sanitizePG(p.ModelPattern),
			p.InputPerMTok,
			p.OutputPerMTok,
			p.CacheCreationPerMTok,
			p.CacheCreation1hPerMTok,
			p.CacheReadPerMTok,
			updatedAt,
		)
	}
	b.WriteString(`
	ON CONFLICT (model_pattern) DO UPDATE SET
		input_microdollars_per_mtok = EXCLUDED.input_microdollars_per_mtok,
		output_microdollars_per_mtok = EXCLUDED.output_microdollars_per_mtok,
		cache_creation_microdollars_per_mtok = EXCLUDED.cache_creation_microdollars_per_mtok,
		cache_creation_1h_microdollars_per_mtok = EXCLUDED.cache_creation_1h_microdollars_per_mtok,
		cache_read_microdollars_per_mtok = EXCLUDED.cache_read_microdollars_per_mtok,
		updated_at = CASE
			WHEN model_pricing.updated_at >= EXCLUDED.updated_at
			THEN model_pricing.updated_at + INTERVAL '1 microsecond'
			ELSE EXCLUDED.updated_at
		END
	WHERE model_pricing.input_microdollars_per_mtok IS DISTINCT FROM
			EXCLUDED.input_microdollars_per_mtok
		OR model_pricing.output_microdollars_per_mtok IS DISTINCT FROM
			EXCLUDED.output_microdollars_per_mtok
		OR model_pricing.cache_creation_microdollars_per_mtok IS DISTINCT FROM
			EXCLUDED.cache_creation_microdollars_per_mtok
		OR model_pricing.cache_creation_1h_microdollars_per_mtok IS DISTINCT FROM
			EXCLUDED.cache_creation_1h_microdollars_per_mtok
		OR model_pricing.cache_read_microdollars_per_mtok IS DISTINCT FROM
			EXCLUDED.cache_read_microdollars_per_mtok
	RETURNING model_pattern`)
	return b.String(), args, nil
}

// pgPricingTime converts a stored pricing time for a timestamptz column,
// stamping fallback when the archive has none.
func pgPricingTime(stored, fallback string) (any, error) {
	if stored == "" {
		stored = fallback
	}
	return db.MirrorPricingTime(stored)
}

func listPGModelPricing(
	ctx context.Context, pg pgSessionQueryer,
) ([]db.ModelPricing, error) {
	rows, err := pg.QueryContext(ctx,
		pgModelPricingSelect,
	)
	if err != nil {
		return nil, fmt.Errorf("listing pg pricing: %w", err)
	}
	defer rows.Close()

	return scanPGModelPricingRows(rows)
}

func scanPGModelPricingRows(rows *sql.Rows) ([]db.ModelPricing, error) {
	out := make([]db.ModelPricing, 0)
	byPattern := make(map[string]int)
	for rows.Next() {
		var p db.ModelPricing
		var threshold, input, output, cacheCreation, cacheCreation1h,
			cacheRead sql.NullInt64
		var updatedAt, bandUpdatedAt sql.NullTime
		if err := rows.Scan(
			&p.ModelPattern,
			&p.InputPerMTok,
			&p.OutputPerMTok,
			&p.CacheCreationPerMTok,
			&p.CacheCreation1hPerMTok,
			&p.CacheReadPerMTok,
			&updatedAt,
			&threshold,
			&input,
			&output,
			&cacheCreation,
			&cacheCreation1h,
			&cacheRead,
			&bandUpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("scanning pg pricing: %w", err)
		}
		p.UpdatedAt = db.FormatMirrorPricingTime(updatedAt)
		i, exists := byPattern[p.ModelPattern]
		if !exists {
			i = len(out)
			byPattern[p.ModelPattern] = i
			out = append(out, p)
		}
		if threshold.Valid {
			aboveInputTokens, err := safecast.Convert[int](threshold.Int64)
			if err != nil {
				return nil, fmt.Errorf(
					"converting pg pricing threshold for %q: %w",
					p.ModelPattern, err,
				)
			}
			out[i].Bands = append(out[i].Bands, db.PricingBand{
				AboveInputTokens: aboveInputTokens,
				InputPerMTok: money.Money{
					Microdollars: input.Int64,
				},
				OutputPerMTok: money.Money{
					Microdollars: output.Int64,
				},
				CacheCreationPerMTok: money.Money{
					Microdollars: cacheCreation.Int64,
				},
				CacheCreation1hPerMTok: money.Money{
					Microdollars: cacheCreation1h.Int64,
				},
				CacheReadPerMTok: money.Money{
					Microdollars: cacheRead.Int64,
				},
				UpdatedAt: db.FormatMirrorPricingTime(bandUpdatedAt),
			})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating pg pricing: %w", err)
	}
	return out, nil
}

func pgPricingTouchStatement(
	prices []db.ModelPricing, defaultUpdatedAt string,
) (string, []any, error) {
	var b strings.Builder
	b.WriteString(`UPDATE model_pricing AS p
		SET updated_at = CASE
			WHEN p.updated_at >= v.updated_at
			THEN p.updated_at + INTERVAL '1 microsecond'
			ELSE v.updated_at
		END
		FROM (VALUES `)
	args := make([]any, 0, len(prices)*2)
	for i, price := range prices {
		if i > 0 {
			b.WriteString(", ")
		}
		base := i*2 + 1
		fmt.Fprintf(&b, "($%d::text, $%d::timestamptz)", base, base+1)
		updatedAt, err := pgPricingTime(price.UpdatedAt, defaultUpdatedAt)
		if err != nil {
			return "", nil, fmt.Errorf("pricing for %q: %w", price.ModelPattern, err)
		}
		args = append(args, sanitizePG(price.ModelPattern), updatedAt)
	}
	b.WriteString(`) AS v(model_pattern, updated_at)
		WHERE p.model_pattern = v.model_pattern`)
	return b.String(), args, nil
}

func pgPricingBandDeleteStatement(
	prices []db.ModelPricing,
) (string, []any) {
	var b strings.Builder
	b.WriteString(`DELETE FROM model_pricing_bands WHERE model_pattern IN (`)
	args := make([]any, len(prices))
	for i, price := range prices {
		if i > 0 {
			b.WriteString(", ")
		}
		fmt.Fprintf(&b, "$%d", i+1)
		args[i] = sanitizePG(price.ModelPattern)
	}
	b.WriteByte(')')
	return b.String(), args
}

type pgModelPricingBand struct {
	model string
	band  db.PricingBand
}

func pgPricingBandInsertStatement(
	bands []pgModelPricingBand,
	defaultUpdatedAt string,
) (string, []any, error) {
	var b strings.Builder
	b.WriteString(`INSERT INTO model_pricing_bands
		(model_pattern, above_input_tokens,
		 input_microdollars_per_mtok, output_microdollars_per_mtok,
		 cache_creation_microdollars_per_mtok,
		 cache_creation_1h_microdollars_per_mtok,
		 cache_read_microdollars_per_mtok, updated_at)
	VALUES `)
	args := make([]any, 0, len(bands)*8)
	for i, item := range bands {
		if i > 0 {
			b.WriteString(", ")
		}
		base := i*8 + 1
		fmt.Fprintf(&b, "($%d, $%d, $%d, $%d, $%d, $%d, $%d, $%d)",
			base, base+1, base+2, base+3, base+4, base+5, base+6, base+7)
		updatedAt, err := pgPricingTime(item.band.UpdatedAt, defaultUpdatedAt)
		if err != nil {
			return "", nil, fmt.Errorf("pricing band for %q: %w", item.model, err)
		}
		args = append(args,
			sanitizePG(item.model),
			item.band.AboveInputTokens,
			item.band.InputPerMTok,
			item.band.OutputPerMTok,
			item.band.CacheCreationPerMTok,
			item.band.CacheCreation1hPerMTok,
			item.band.CacheReadPerMTok,
			updatedAt,
		)
	}
	return b.String(), args, nil
}

func pgPricingDeleteStatement(
	table string, patterns []string,
) (string, []any) {
	placeholders := make([]string, len(patterns))
	args := make([]any, len(patterns))
	for i, pattern := range patterns {
		placeholders[i] = fmt.Sprintf("$%d", i+1)
		args[i] = sanitizePG(pattern)
	}
	return `DELETE FROM ` + table + ` WHERE model_pattern IN (` +
		strings.Join(placeholders, ", ") + `)`, args
}

// reconcileModelPricing deletes removePatterns and upserts prices within
// tx, through the change-detecting upsert and band replacement.
func reconcileModelPricing(
	ctx context.Context, tx *sql.Tx,
	prices []db.ModelPricing, removePatterns []string,
) error {
	if err := deletePGModelPricing(ctx, tx, removePatterns); err != nil {
		return err
	}
	return upsertPGModelPricing(ctx, tx, prices)
}

// readPGPricingMeta reads a pricing_meta value. Returns "" if not found.
func readPGPricingMeta(ctx context.Context, tx pgRowQueryer, key string) (string, error) {
	var value string
	err := tx.QueryRowContext(ctx,
		`SELECT value FROM pricing_meta WHERE key = $1`, key,
	).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("reading pg pricing meta %q: %w", key, err)
	}
	return value, nil
}

type pgRowQueryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func upsertPGPricingMeta(ctx context.Context, tx *sql.Tx, key, value string) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO pricing_meta (key, value) VALUES ($1, $2)
		ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`, key, sanitizePG(value))
	return err
}

func deletePGModelPricing(
	ctx context.Context, tx *sql.Tx, patterns []string,
) error {
	for i := 0; i < len(patterns); i += pricingUpsertBatch {
		end := min(i+pricingUpsertBatch, len(patterns))
		for _, table := range []string{"model_pricing_bands", "model_pricing"} {
			query, args := pgPricingDeleteStatement(table, patterns[i:end])
			if _, err := tx.ExecContext(ctx, query, args...); err != nil {
				return fmt.Errorf(
					"deleting pg %s rows at batch %d: %w", table, i, err)
			}
		}
	}
	return nil
}

func upsertPGModelPricing(
	ctx context.Context, tx *sql.Tx, prices []db.ModelPricing,
) error {
	defaultUpdatedAt := time.Now().UTC().Format(time.RFC3339Nano)
	baseChanged := make(map[string]struct{}, len(prices))
	for i := 0; i < len(prices); i += pricingUpsertBatch {
		if err := func() error {
			end := min(i+pricingUpsertBatch, len(prices))
			query, args, err := pgPricingUpsertStatement(
				prices[i:end], defaultUpdatedAt,
			)
			if err != nil {
				return err
			}
			rows, err := tx.QueryContext(ctx, query, args...)
			if err != nil {
				return fmt.Errorf(
					"upserting pg pricing batch starting at %d: %w",
					i, err,
				)
			}
			defer rows.Close()
			for rows.Next() {
				var modelPattern string
				if err := rows.Scan(&modelPattern); err != nil {
					rows.Close()
					return fmt.Errorf(
						"scanning changed pg pricing at batch %d: %w", i, err)
				}
				baseChanged[modelPattern] = struct{}{}
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return fmt.Errorf(
					"iterating changed pg pricing at batch %d: %w", i, err)
			}
			if err := rows.Close(); err != nil {
				return fmt.Errorf(
					"closing changed pg pricing at batch %d: %w", i, err)
			}

			return nil
		}(); err != nil {
			return err
		}
	}
	bandOnlyPrices := make([]db.ModelPricing, 0, len(prices))
	for _, price := range prices {
		if _, changed := baseChanged[price.ModelPattern]; !changed {
			bandOnlyPrices = append(bandOnlyPrices, price)
		}
	}
	for i := 0; i < len(bandOnlyPrices); i += pricingUpsertBatch {
		end := min(i+pricingUpsertBatch, len(bandOnlyPrices))
		batch := bandOnlyPrices[i:end]
		query, args, err := pgPricingTouchStatement(batch, defaultUpdatedAt)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, query, args...); err != nil {
			return fmt.Errorf(
				"advancing pg pricing timestamps at batch %d: %w", i, err)
		}
	}
	for i := 0; i < len(prices); i += pricingUpsertBatch {
		end := min(i+pricingUpsertBatch, len(prices))
		batch := prices[i:end]
		query, args := pgPricingBandDeleteStatement(batch)
		if _, err := tx.ExecContext(ctx, query, args...); err != nil {
			return fmt.Errorf(
				"deleting pg pricing bands at batch %d: %w", i, err)
		}
	}
	var bands []pgModelPricingBand
	for _, price := range prices {
		for _, band := range price.Bands {
			bands = append(bands, pgModelPricingBand{
				model: price.ModelPattern,
				band:  band,
			})
		}
	}
	for i := 0; i < len(bands); i += pricingUpsertBatch {
		end := min(i+pricingUpsertBatch, len(bands))
		query, args, err := pgPricingBandInsertStatement(
			bands[i:end], defaultUpdatedAt)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, query, args...); err != nil {
			return fmt.Errorf(
				"inserting pg pricing bands at batch %d: %w", i, err)
		}
	}
	return nil
}

// pricingSyncLockKey names the sync_metadata row a pricing sync locks
// for the life of its transaction.
const pricingSyncLockKey = "model_pricing_sync_lock"

func upsertPGGenAIPricing(
	ctx context.Context, tx *sql.Tx, document db.GenAIPricingDocument,
) error {
	updatedAt, err := db.MirrorPricingTime(document.UpdatedAt)
	if err != nil {
		return fmt.Errorf("GenAI pricing document: %w", err)
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO genai_pricing
			(singleton, version, source_ref, source, data_json, updated_at)
		VALUES (1, $1, $2, $3, $4, $5)
		ON CONFLICT(singleton) DO UPDATE SET
			version = excluded.version,
			source_ref = excluded.source_ref,
			source = excluded.source,
			data_json = excluded.data_json,
			updated_at = excluded.updated_at`,
		document.Version, document.SourceRef, document.Source,
		document.Data, updatedAt,
	)
	if err != nil {
		return fmt.Errorf("upserting pg GenAI pricing document: %w", err)
	}
	return nil
}

func (s *Sync) syncModelPricing(ctx context.Context) error {
	prices, localOpenRouter, err := s.local.ListModelPricingWithOpenRouter(ctx)
	if err != nil {
		return fmt.Errorf("listing local model pricing: %w", err)
	}
	if len(prices) == 0 {
		prices = db.FallbackMirrorPricingRows("")
	}
	localGenAI, err := s.local.GetGenAIPricing(ctx)
	if err != nil {
		return fmt.Errorf("reading local GenAI pricing document: %w", err)
	}
	if localGenAI == nil {
		embedded := db.EmbeddedGenAIPricingDocument()
		localGenAI = &embedded
	}
	tx, err := s.pg.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("beginning pg pricing sync: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	// Pushes from several machines read the same OpenRouter ownership list
	// and each write a merged copy, so read, plan, and write are serialized
	// under one lock; otherwise a slower push could overwrite ownership a
	// faster one recorded and leave its rows untracked.
	if err := lockSyncMetadataRow(ctx, tx, pricingSyncLockKey); err != nil {
		return fmt.Errorf("locking pg model pricing: %w", err)
	}
	existing, err := listPGModelPricing(ctx, tx)
	if err != nil {
		return fmt.Errorf("listing pg model pricing: %w", err)
	}
	existingOpenRouter, err := readPGPricingMeta(ctx, tx, pricing.OpenRouterModelsMetaKey)
	if err != nil {
		return err
	}
	plan, err := db.PlanModelPricingSync(
		existing, existingOpenRouter, prices, localOpenRouter,
	)
	if err != nil {
		return fmt.Errorf("planning model pricing sync: %w", err)
	}
	existingGenAI, err := loadPGGenAIPricingState(ctx, tx)
	if err != nil {
		return err
	}
	genAIChanged := !existingGenAI.Matches(localGenAI)
	if len(plan.Changed) == 0 && len(plan.Remove) == 0 &&
		plan.OpenRouterModels == "" && !genAIChanged {
		return nil
	}
	if err := reconcileModelPricing(
		ctx, tx, plan.Changed, plan.Remove,
	); err != nil {
		return fmt.Errorf("syncing model pricing to pg: %w", err)
	}
	if plan.OpenRouterModels != "" {
		if err := upsertPGPricingMeta(ctx, tx, pricing.OpenRouterModelsMetaKey, plan.OpenRouterModels); err != nil {
			return fmt.Errorf("writing pg OpenRouter models: %w", err)
		}
	}
	if genAIChanged {
		if err := upsertPGGenAIPricing(ctx, tx, *localGenAI); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("committing pg pricing sync: %w", err)
	}
	return nil
}
