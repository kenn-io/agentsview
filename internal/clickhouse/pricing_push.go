package clickhouse

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/ccoveille/go-safecast/v2"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/money"
	pricingpkg "go.kenn.io/agentsview/internal/pricing"
	"go.kenn.io/agentsview/internal/storage"
)

const pricingUpsertBatch = 100

func (s *Sync) syncModelPricing(ctx context.Context) error {
	prices, localOpenRouter, err := s.local.ListModelPricingWithOpenRouter(ctx)
	if err != nil {
		return err
	}
	if len(prices) == 0 {
		prices = db.FallbackMirrorPricingRows(time.Now().UTC().Format(time.RFC3339Nano))
	}
	if len(prices) == 0 {
		return s.syncGenAIPricing(ctx)
	}

	existing, err := readModelPricing(ctx, s.conn)
	if err != nil {
		return err
	}
	existingOpenRouter, err := readPricingMeta(ctx, s.conn, pricingpkg.OpenRouterModelsMetaKey)
	if err != nil {
		return err
	}
	plan, err := db.PlanModelPricingSync(existing, existingOpenRouter, prices, localOpenRouter)
	if err != nil {
		return fmt.Errorf("planning clickhouse pricing sync: %w", err)
	}
	// ClickHouse has no transaction around the price and ownership
	// writes, and a later plan treats a mirror row the list does not own
	// as another machine's price. A push that saved a new OpenRouter price
	// but stopped before recording its ownership would leave that price
	// withheld from every later push. So new ownership is recorded before
	// the price writes, and ownership this push retires only after them.
	recorded := existingOpenRouter
	if plan.OpenRouterModels != "" {
		grown, err := addedOpenRouterModels(existingOpenRouter, plan.OpenRouterModels)
		if err != nil {
			return err
		}
		if err := s.writeOpenRouterModels(ctx, recorded, grown); err != nil {
			return err
		}
		recorded = grown
	}
	if err := s.removeModelPricing(ctx, plan.Remove); err != nil {
		return err
	}
	if err := s.replaceModelPricing(ctx, plan.Changed); err != nil {
		return err
	}
	if plan.OpenRouterModels != "" {
		if err := s.writeOpenRouterModels(ctx, recorded, plan.OpenRouterModels); err != nil {
			return err
		}
	}
	return s.syncGenAIPricing(ctx)
}

// addedOpenRouterModels returns the mirror's ownership list with the
// patterns of the planned list added and none removed.
func addedOpenRouterModels(existing, planned string) (string, error) {
	owned, err := pricingpkg.DecodeOpenRouterModels(existing)
	if err != nil {
		return "", fmt.Errorf("mirror OpenRouter models: %w", err)
	}
	added, err := pricingpkg.DecodeOpenRouterModels(planned)
	if err != nil {
		return "", fmt.Errorf("planned OpenRouter models: %w", err)
	}
	owned = append(owned, added...)
	slices.Sort(owned)
	return pricingpkg.EncodeOpenRouterModels(slices.Compact(owned)), nil
}

// writeOpenRouterModels stores the ownership list when it differs from
// the one the mirror holds.
func (s *Sync) writeOpenRouterModels(ctx context.Context, recorded, models string) error {
	if models == recorded {
		return nil
	}
	return insertRows(ctx, s.conn, "pricing_meta", [][]any{{
		pricingpkg.OpenRouterModelsMetaKey, models, newPushVersion(),
	}})
}

// readPricingMeta reads a pricing_meta value from the mirror. Returns ""
// if not found.
func readPricingMeta(ctx context.Context, conn *sql.DB, key string) (string, error) {
	var value string
	if err := conn.QueryRowContext(ctx,
		`SELECT argMax(value, push_version) FROM pricing_meta WHERE key = ?`, key,
	).Scan(&value); err != nil {
		return "", fmt.Errorf("reading clickhouse pricing meta %q: %w", key, err)
	}
	return value, nil
}

func (s *Sync) removeModelPricing(ctx context.Context, patterns []string) error {
	if len(patterns) == 0 {
		return nil
	}
	for _, table := range []string{"model_pricing_bands", "model_pricing"} {
		if err := deleteByPatterns(ctx, s.conn, table, patterns, nil); err != nil {
			return err
		}
	}
	return nil
}

func (s *Sync) replaceModelPricing(ctx context.Context, prices []db.ModelPricing) error {
	if len(prices) == 0 {
		return nil
	}
	version := newPushVersion()
	priceRows := make([][]any, 0, len(prices))
	bandRows := make([][]any, 0)
	patterns := make([]string, 0, len(prices))
	for _, p := range prices {
		patterns = append(patterns, p.ModelPattern)
		priceTime, err := db.MirrorPricingTime(p.UpdatedAt)
		if err != nil {
			return fmt.Errorf("pricing for %q: %w", p.ModelPattern, err)
		}
		priceRows = append(priceRows, []any{
			p.ModelPattern,
			p.InputPerMTok.Microdollars,
			p.OutputPerMTok.Microdollars,
			p.CacheCreationPerMTok.Microdollars,
			p.CacheCreation1hPerMTok.Microdollars,
			p.CacheReadPerMTok.Microdollars,
			priceTime,
			version,
		})
		for _, band := range p.Bands {
			updatedAt := priceTime
			if band.UpdatedAt != "" {
				if updatedAt, err = db.MirrorPricingTime(band.UpdatedAt); err != nil {
					return fmt.Errorf("pricing band for %q: %w", p.ModelPattern, err)
				}
			}
			bandRows = append(bandRows, []any{
				p.ModelPattern,
				int64(band.AboveInputTokens),
				band.InputPerMTok.Microdollars,
				band.OutputPerMTok.Microdollars,
				band.CacheCreationPerMTok.Microdollars,
				band.CacheCreation1hPerMTok.Microdollars,
				band.CacheReadPerMTok.Microdollars,
				updatedAt,
				version,
			})
		}
	}
	if err := insertRows(ctx, s.conn, "model_pricing", priceRows); err != nil {
		return err
	}
	if err := insertRows(ctx, s.conn, "model_pricing_bands", bandRows); err != nil {
		return err
	}
	if err := deleteByPatterns(ctx, s.conn, "model_pricing", patterns, &version); err != nil {
		return err
	}
	return deleteByPatterns(ctx, s.conn, "model_pricing_bands", patterns, &version)
}

func deleteByPatterns(
	ctx context.Context, conn *sql.DB, table string, patterns []string, version *uint64,
) error {
	for start := 0; start < len(patterns); start += pricingUpsertBatch {
		end := min(start+pricingUpsertBatch, len(patterns))
		batch := patterns[start:end]
		placeholders, args := inArgs(batch)
		query := "DELETE FROM " + table + " WHERE model_pattern IN (" + placeholders + ")"
		if version != nil {
			query += " AND push_version < ?"
			args = append(args, *version)
		}
		if _, err := conn.ExecContext(ctx, query, args...); err != nil {
			return fmt.Errorf("deleting clickhouse %s rows starting at %d: %w", table, start, err)
		}
	}
	return nil
}

type genAIPricingQuerier interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

type genAIPricingRow interface {
	Scan(...any) error
}

func loadGenAIPricing(
	ctx context.Context, q genAIPricingQuerier,
) (*db.GenAIPricingDocument, error) {
	return scanGenAIPricing(q.QueryRowContext(ctx, `
		SELECT version, source_ref, source, data_json, updated_at
		FROM genai_pricing WHERE singleton = 1`))
}

func scanGenAIPricing(row genAIPricingRow) (*db.GenAIPricingDocument, error) {
	var document db.GenAIPricingDocument
	var data string
	var updatedAt sql.NullTime
	err := row.Scan(
		&document.Version, &document.SourceRef, &document.Source,
		&data, &updatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading clickhouse GenAI pricing document: %w", err)
	}
	document.Data = []byte(data)
	document.UpdatedAt = db.FormatMirrorPricingTime(updatedAt)
	return &document, nil
}

// loadGenAIPricingRow returns the pricing row of the mirror's GenAI Prices
// document. It reads the document's provenance and the server's SHA-256 of
// its JSON first, and reads the JSON, several hundred KB, only when this
// process has not parsed a document with those bytes yet.
func loadGenAIPricingRow(
	ctx context.Context, q genAIPricingQuerier,
) (export.EffectivePricingRow, error) {
	var digest db.GenAIPricingDigest
	var sum string
	var updatedAt sql.NullTime
	err := q.QueryRowContext(ctx, `
		SELECT version, source_ref, source, updated_at, hex(SHA256(data_json))
		FROM genai_pricing WHERE singleton = 1`).Scan(
		&digest.Version, &digest.SourceRef, &digest.Source, &updatedAt, &sum,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return db.GenAIEffectivePricingRow(nil)
	}
	if err != nil {
		return export.EffectivePricingRow{}, fmt.Errorf(
			"reading clickhouse GenAI pricing digest: %w", err)
	}
	digest.UpdatedAt = db.FormatMirrorPricingTime(updatedAt)
	if digest.Sum, err = db.ParseGenAIPricingSum([]byte(sum)); err != nil {
		return export.EffectivePricingRow{}, err
	}
	if row, ok := db.CachedGenAIEffectivePricingRow(digest); ok {
		return row, nil
	}
	document, err := loadGenAIPricing(ctx, q)
	if err != nil {
		return export.EffectivePricingRow{}, err
	}
	row, err := db.GenAIEffectivePricingRow(document)
	if err != nil {
		return export.EffectivePricingRow{}, fmt.Errorf("clickhouse: %w", err)
	}
	return row, nil
}

// genAIUpdatedAt parses a stored document's updated_at, which is empty for
// a document that was never fetched.
func genAIUpdatedAt(updatedAt string) *time.Time {
	parsed, err := time.Parse(time.RFC3339Nano, updatedAt)
	if err != nil {
		return nil
	}
	utc := parsed.UTC()
	return &utc
}

// loadGenAIPricingState reads the mirror's GenAI pricing document without
// its data, which a push compares by digest instead of transferring.
func loadGenAIPricingState(
	ctx context.Context, q genAIPricingQuerier,
) (*db.GenAIPricingState, error) {
	var state db.GenAIPricingState
	// SHA256 returns the raw 32-byte digest; encoding it here sends half the
	// bytes a hex string would.
	var digest string
	var updatedAt sql.NullTime
	err := q.QueryRowContext(ctx, `
		SELECT version, source_ref, source, SHA256(data_json), updated_at
		FROM genai_pricing WHERE singleton = 1`).Scan(
		&state.Version, &state.SourceRef, &state.Source,
		&digest, &updatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading clickhouse GenAI pricing state: %w", err)
	}
	state.DataSHA256 = hex.EncodeToString([]byte(digest))
	state.UpdatedAt = db.FormatMirrorPricingTime(updatedAt)
	return &state, nil
}

// genAIPricingKey identifies a GenAI pricing document's content and
// provenance: what its parsed pricing row depends on, apart from the
// observation time.
type genAIPricingKey struct {
	version, sourceRef, source, dataSHA256 string
}

// genAIPricingCache is the parsed pricing row of the GenAI document the
// mirror held when this Sync last checked it.
type genAIPricingCache struct {
	key genAIPricingKey
	row export.EffectivePricingRow
}

// syncGenAIPricing makes the mirror hold the archive's GenAI pricing
// document and records its parsed row for the push's pricer. The pricer
// must resolve exactly as a reader of the mirror would, because the pricing
// digest keys the stored price records, so the row is parsed from the
// document the mirror now holds, with the mirror's observation time.
func (s *Sync) syncGenAIPricing(ctx context.Context) error {
	document, err := s.local.GetGenAIPricing(ctx)
	if err != nil {
		return fmt.Errorf("reading local GenAI pricing document: %w", err)
	}
	if document == nil {
		embedded := db.EmbeddedGenAIPricingDocument()
		document = &embedded
	}
	existing, err := loadGenAIPricingState(ctx, s.conn)
	if err != nil {
		return err
	}
	if existing == nil || !existing.Matches(document) {
		if err := s.writeGenAIPricing(ctx, document); err != nil {
			return err
		}
		// Another host whose clock runs ahead may have written a different
		// document with a higher push_version, which the mirror keeps over
		// this write. Check what it kept before pricing with it.
		existing, err = loadGenAIPricingState(ctx, s.conn)
		if err != nil {
			return err
		}
		if existing == nil || !existing.Matches(document) {
			retained, err := loadGenAIPricing(ctx, s.conn)
			if err != nil {
				return err
			}
			if retained == nil {
				return errors.New(
					"clickhouse genai_pricing has no document after writing one",
				)
			}
			return s.cacheGenAIPricing(retained)
		}
	}
	stored := *document
	stored.UpdatedAt = existing.UpdatedAt
	return s.cacheGenAIPricing(&stored)
}

func (s *Sync) writeGenAIPricing(
	ctx context.Context, document *db.GenAIPricingDocument,
) error {
	updatedAt, err := db.MirrorPricingTime(document.UpdatedAt)
	if err != nil {
		return fmt.Errorf("GenAI pricing document: %w", err)
	}
	version := newPushVersion()
	row := [][]any{{
		int64(1),
		document.Version,
		document.SourceRef,
		document.Source,
		string(document.Data),
		updatedAt,
		version,
	}}
	if err := insertRows(ctx, s.conn, "genai_pricing", row); err != nil {
		return err
	}
	if _, err := s.conn.ExecContext(ctx,
		"DELETE FROM genai_pricing WHERE singleton = 1 AND push_version < ?",
		version,
	); err != nil {
		return fmt.Errorf("deleting older clickhouse genai_pricing rows: %w", err)
	}
	return nil
}

// cacheGenAIPricing records the parsed row of the document the mirror
// holds, parsing it only when its content or provenance changed since this
// Sync last parsed one.
func (s *Sync) cacheGenAIPricing(document *db.GenAIPricingDocument) error {
	key := genAIPricingKey{
		version: document.Version, sourceRef: document.SourceRef,
		source: document.Source, dataSHA256: db.GenAIPricingDataSHA256(document.Data),
	}
	if s.genAI != nil && s.genAI.key == key {
		s.genAI.row.GenAIUpdatedAt = genAIUpdatedAt(document.UpdatedAt)
		return nil
	}
	row, err := db.GenAIEffectivePricingRow(document)
	if err != nil {
		return fmt.Errorf("clickhouse: %w", err)
	}
	s.genAI = &genAIPricingCache{key: key, row: row}
	return nil
}

func readModelPricing(ctx context.Context, conn *sql.DB) ([]db.ModelPricing, error) {
	rows, err := conn.QueryContext(ctx, `
		SELECT model_pattern, input_microdollars_per_mtok,
			output_microdollars_per_mtok, cache_creation_microdollars_per_mtok,
			cache_creation_1h_microdollars_per_mtok,
			cache_read_microdollars_per_mtok, updated_at
		FROM model_pricing
		ORDER BY model_pattern`)
	if err != nil {
		return nil, fmt.Errorf("listing clickhouse pricing: %w", err)
	}
	defer rows.Close()

	out := make([]db.ModelPricing, 0)
	byPattern := make(map[string]int)
	for rows.Next() {
		var p db.ModelPricing
		var updatedAt sql.NullTime
		if err := rows.Scan(
			&p.ModelPattern,
			&p.InputPerMTok,
			&p.OutputPerMTok,
			&p.CacheCreationPerMTok,
			&p.CacheCreation1hPerMTok,
			&p.CacheReadPerMTok,
			&updatedAt,
		); err != nil {
			return nil, fmt.Errorf("scanning clickhouse pricing: %w", err)
		}
		p.UpdatedAt = db.FormatMirrorPricingTime(updatedAt)
		byPattern[p.ModelPattern] = len(out)
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating clickhouse pricing: %w", err)
	}

	bandRows, err := conn.QueryContext(ctx, `
		SELECT model_pattern, above_input_tokens, input_microdollars_per_mtok,
			output_microdollars_per_mtok, cache_creation_microdollars_per_mtok,
			cache_creation_1h_microdollars_per_mtok,
			cache_read_microdollars_per_mtok, updated_at
		FROM model_pricing_bands
		ORDER BY model_pattern, above_input_tokens`)
	if err != nil {
		return nil, fmt.Errorf("listing clickhouse pricing bands: %w", err)
	}
	defer bandRows.Close()
	for bandRows.Next() {
		var pattern string
		var updatedAt sql.NullTime
		var threshold int64
		var input, output, cacheCreation, cacheCreation1h, cacheRead money.Money
		if err := bandRows.Scan(
			&pattern, &threshold, &input, &output,
			&cacheCreation, &cacheCreation1h, &cacheRead, &updatedAt,
		); err != nil {
			return nil, fmt.Errorf("scanning clickhouse pricing band: %w", err)
		}
		i, ok := byPattern[pattern]
		if !ok {
			continue
		}
		aboveInputTokens, err := safecast.Convert[int](threshold)
		if err != nil {
			return nil, fmt.Errorf(
				"converting clickhouse pricing threshold for %q: %w",
				pattern, err,
			)
		}
		out[i].Bands = append(out[i].Bands, db.PricingBand{
			AboveInputTokens:       aboveInputTokens,
			InputPerMTok:           input,
			OutputPerMTok:          output,
			CacheCreationPerMTok:   cacheCreation,
			CacheCreation1hPerMTok: cacheCreation1h,
			CacheReadPerMTok:       cacheRead,
			UpdatedAt:              db.FormatMirrorPricingTime(updatedAt),
		})
	}
	if err := bandRows.Err(); err != nil {
		return nil, fmt.Errorf("iterating clickhouse pricing bands: %w", err)
	}
	return out, nil
}

// pendingCursorUsageEvents loads the local Cursor usage rows after the
// mirror's stored high-water id and returns that id as a number.
func (s *Sync) pendingCursorUsageEvents(
	ctx context.Context, stored, databaseID string,
) ([]db.CursorUsageEvent, int64, error) {
	sinceID, err := storage.ParseUsagePosition(stored, databaseID)
	if err != nil {
		return nil, 0, fmt.Errorf("parsing cursor usage high-water id %q: %w", stored, err)
	}
	events, err := s.local.GetCursorUsageEvents(ctx, sinceID)
	if err != nil {
		return nil, 0, fmt.Errorf("loading local cursor usage events: %w", err)
	}
	return events, sinceID, nil
}

// syncCursorUsageEvents appends the account usage rows the mirror has
// not consumed yet, tracked by a high-water id in mirror sync_metadata.
// Project-filtered pushes skip these rows: they are global and unattributed.
func (s *Sync) syncCursorUsageEvents(ctx context.Context, databaseID string) error {
	if err := s.syncCursorUsageTable(ctx, databaseID, false); err != nil {
		return err
	}
	return s.syncCursorUsageTable(ctx, databaseID, true)
}

func (s *Sync) syncCursorUsageTable(ctx context.Context, databaseID string, conversations bool) error {
	if s.isFiltered() {
		return nil
	}

	key := s.archiveKey(cursorUsageMaxIDKeyBase)
	if conversations {
		key = s.archiveKey(cursorConversationMaxIDKeyBase)
	}
	stored, err := readMetadata(ctx, s.conn, key)
	if err != nil {
		return err
	}
	events, sinceID, err := s.pendingCursorUsageEvents(ctx, stored[key], databaseID)
	if err != nil {
		return err
	}
	if len(events) == 0 {
		return nil
	}

	version := newPushVersion()
	rows := make([][]any, 0, len(events))
	maxID := sinceID
	for _, ev := range events {
		maxID = max(maxID, ev.ID)
		if conversations {
			if ev.ConversationID == "" {
				continue
			}
			ev.DedupKey = db.CursorUsageMirrorKey(ev)
		} else if ev.DedupKey != db.CursorUsageFingerprint(ev.DedupKey) {
			continue
		}
		occurredAt, ok := parseTimestamp(ev.OccurredAt)
		if !ok {
			return fmt.Errorf("parsing cursor usage occurred_at %q", ev.OccurredAt)
		}
		ts := occurredAt
		agent := ev.Agent
		if agent == "" {
			agent = "cursor"
		}
		row := []any{
			ev.ID,
			db.SanitizeUTF8(agent),
			&ts,
			db.SanitizeUTF8(ev.Model),
			db.SanitizeUTF8(ev.Kind),
			int64(ev.InputTokens),
			int64(ev.OutputTokens),
			int64(ev.CacheWriteTokens),
			int64(ev.CacheReadTokens),
			ev.Charged.Microdollars,
			ev.CursorTokenFee.Microdollars,
			db.SanitizeUTF8(ev.UserID),
			db.SanitizeUTF8(ev.UserEmail),
			ev.IsHeadless,
			db.SanitizeUTF8(ev.DedupKey),
		}
		if conversations {
			row = append(row, db.SanitizeUTF8(db.CursorUsageFingerprint(ev.DedupKey)))
		}
		row = append(row, version)
		rows = append(rows, row)
	}
	table := "cursor_usage_events"
	if conversations {
		table = "cursor_usage_conversations"
	}
	if len(rows) > 0 {
		if err := insertRows(ctx, s.conn, table, rows); err != nil {
			return err
		}
	}
	if s.hooks != nil && s.hooks.beforeCursorUsagePosition != nil {
		if err := s.hooks.beforeCursorUsagePosition(); err != nil {
			return err
		}
	}
	return writeMetadata(ctx, s.conn, map[string]string{
		key: strconv.FormatInt(maxID, 10) + ":" + databaseID,
	})
}
