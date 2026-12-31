package clickhouse

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db/usagedb"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/money"
	pricingpkg "go.kenn.io/agentsview/internal/pricing"
)

// chUsagePriceFormatVersion is part of the pricing digest. Bump it whenever
// chUsagePriceKeySQL, chPriceUsageInput, the context shape, or model
// canonicalization change. Records of the old format stay in place for
// binaries that still read them; the next push prices the mirror under the
// new digest. Provider billing policies carry their own version in the
// digest and need no bump here.
// Version 3 reprices the mirror after codex-auto-review joined the fixed pricing aliases.
// Version 4 reprices the mirror after Gemini 4 fixed aliases and display-name slug matching joined pricing resolution.
// Version 5 reprices the mirror after gemini-3.1-pro joined the fixed pricing aliases.
// Version 6 reprices the mirror after versionless Gemini element aliases and gemini-helium joined the fixed pricing aliases.
const chUsagePriceFormatVersion = 6

// Persist error identity with its diagnostic text. The format version in the
// digest keeps readers from decoding records written in the old string format.
type chUsagePriceError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e chUsagePriceError) Error() string { return e.Message }

func (e chUsagePriceError) Unwrap() error {
	switch e.Code {
	case "overflow":
		return money.ErrOverflow
	case "negative":
		return money.ErrNegative
	case "invalid_decimal":
		return money.ErrInvalidDecimal
	default:
		return nil
	}
}

func encodeUsagePriceError(err error) (string, error) {
	record := chUsagePriceError{Message: err.Error()}
	switch {
	case errors.Is(err, money.ErrOverflow):
		record.Code = "overflow"
	case errors.Is(err, money.ErrNegative):
		record.Code = "negative"
	case errors.Is(err, money.ErrInvalidDecimal):
		record.Code = "invalid_decimal"
	}
	data, encodeErr := json.Marshal(record)
	return string(data), encodeErr
}

func decodeUsagePriceError(data string) error {
	var record chUsagePriceError
	if err := json.Unmarshal([]byte(data), &record); err != nil {
		return fmt.Errorf("decoding clickhouse usage price error: %w", err)
	}
	return record
}

// chUsagePriceKeySQL identifies one distinct set of pricing inputs over the
// usage_normalized columns. It covers every value chPriceUsageInput reads
// and nothing that varies with filters, windows, or deduplication: web
// search requests and reported costs are summed by the reader instead. Both
// push and the reader evaluate this one expression in ClickHouse, so a key
// is never computed in Go.
const chUsagePriceKeySQL = `hex(sipHash128(
				model, price_model, provider_id,
				ifNull(toUnixTimestamp64Micro(pricing_ts), 0),
				pricing_ts IS NULL,
				source, message_ordinal IS NOT NULL,
				input_tokens_norm, output_tokens_norm, reasoning_tokens_norm,
				cache_create_norm, cache_create_1h_norm, cache_read_norm,
				cost_microdollars IS NOT NULL AND cost_source != 'copilot-reported'
			))`

// chUsageStoredPriceColumns maps each price record column to the name the
// per-request join exposes it under and the name prepared_usage stores it
// under. zero is the value a row without a record carries, matching a LEFT
// JOIN without join_use_nulls.
var chUsageStoredPriceColumns = []struct{ source, joined, stored, zero string }{
	{"priced", "p_priced", "stored_priced", "0"},
	{"token_cost_microdollars", "p_token_cost", "stored_token_cost", "0"},
	{"cache_savings_microdollars", "p_savings", "stored_savings", "0"},
	{"billed_context_id", "p_billed_context_id", "stored_billed_context_id", "''"},
	{"unbilled_context_id", "p_unbilled_context_id", "stored_unbilled_context_id", "''"},
	{"request_scoped", "p_request_scoped", "stored_request_scoped", "false"},
	{"band_above_input_tokens", "p_band", "stored_band", "0"},
	{"price_error", "p_price_error", "stored_price_error", "''"},
}

// chUsagePriceRowsSQL selects the price records under their joined names.
func chUsagePriceRowsSQL() string {
	columns := make([]string, 0, len(chUsageStoredPriceColumns)+1)
	columns = append(columns, "price_key AS p_price_key")
	for _, column := range chUsageStoredPriceColumns {
		columns = append(columns, column.source+" AS "+column.joined)
	}
	return "SELECT " + strings.Join(columns, ", ") + " FROM usage_event_prices"
}

const (
	chUsagePriceKindReported  = "reported"
	chUsagePriceKindZero      = "zero"
	chUsagePriceKindRequest   = "request"
	chUsagePriceKindAggregate = "aggregate"
)

// chPricingCatalog is the mirrored catalog a request or push prices with.
// digest names the price records valid under the catalog. It covers only
// how the registered models resolve, without reader custom rates, so every
// reader and exporter of one mirror agrees on it, and a catalog change to a
// model no usage row names leaves it, and the records, as they are.
type chPricingCatalog struct {
	rows   []export.EffectivePricingRow
	digest string
	models []chUsagePriceModel
}

// chUsagePriceModel is one model identity price records were computed
// for: the inputs the resolver takes, as chPriceUsageInput passes them.
type chUsagePriceModel struct {
	providerID string
	model      string
	priceModel string
}

// chLoadPricingCatalog loads the mirror's catalog, GenAI document included.
func chLoadPricingCatalog(
	ctx context.Context, conn *sql.DB,
	customPricing map[string]config.CustomModelRate,
) (chPricingCatalog, error) {
	pricing, err := chLoadPricing(ctx, conn, nil)
	if err != nil {
		return chPricingCatalog{}, err
	}
	genAI, err := loadGenAIPricingRow(ctx, conn)
	if err != nil {
		return chPricingCatalog{}, err
	}
	return chBuildPricingCatalog(ctx, conn, customPricing, pricing, genAI)
}

// chLoadPricingCatalogWithGenAI loads the mirror's catalog, without reader
// custom rates, with genAI, the parsed row of the GenAI document the mirror
// holds.
func chLoadPricingCatalogWithGenAI(
	ctx context.Context, conn *sql.DB, genAI export.EffectivePricingRow,
) (chPricingCatalog, error) {
	pricing, err := chLoadPricing(ctx, conn, nil)
	if err != nil {
		return chPricingCatalog{}, err
	}
	return chBuildPricingCatalog(ctx, conn, nil, pricing, genAI)
}

func chBuildPricingCatalog(
	ctx context.Context, conn *sql.DB,
	customPricing map[string]config.CustomModelRate,
	pricing map[string]export.ModelRates, genAI export.EffectivePricingRow,
) (chPricingCatalog, error) {
	models, err := loadUsagePriceModels(ctx, conn, false)
	if err != nil {
		return chPricingCatalog{}, err
	}
	shared := append(usagedb.MirrorPricingRows(pricing), genAI)
	digest, err := chUsagePricingDigest(export.NewPricingResolver(shared), models)
	if err != nil {
		return chPricingCatalog{}, err
	}
	if len(customPricing) == 0 {
		return chPricingCatalog{rows: shared, digest: digest, models: models}, nil
	}
	chApplyCustomPricing(pricing, customPricing)
	return chPricingCatalog{
		rows:   append(usagedb.MirrorPricingRows(pricing), genAI),
		digest: digest,
		models: models,
	}, nil
}

// loadUsagePriceModels reads the model identities the pricing digest
// covers, or, when pending is set, the ones pushes found but have not
// priced under a digest that covers them yet.
func loadUsagePriceModels(
	ctx context.Context, conn *sql.DB, pending bool,
) ([]chUsagePriceModel, error) {
	rows, err := conn.QueryContext(ctx,
		`SELECT provider_id, model, price_model FROM usage_price_models WHERE pending = ?`, pending)
	if err != nil {
		return nil, fmt.Errorf("listing clickhouse usage price models: %w", err)
	}
	defer rows.Close()
	var out []chUsagePriceModel
	for rows.Next() {
		var m chUsagePriceModel
		if err := rows.Scan(&m.providerID, &m.model, &m.priceModel); err != nil {
			return nil, fmt.Errorf("scanning clickhouse usage price model: %w", err)
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating clickhouse usage price models: %w", err)
	}
	return out, nil
}

// chUsagePricingDigest changes when the record format, a provider billing
// policy, the set of registered models, or anything one of those models can
// resolve to at any time changes. Catalog rows no registered model resolves
// to, and row timestamps, are excluded: the mirror's catalog merges every
// exporter's fetches, so unrelated rows change on most pushes, and records
// priced under them would be identical.
func chUsagePricingDigest(
	resolver *export.PricingResolver, models []chUsagePriceModel,
) (string, error) {
	sorted := slices.Clone(models)
	slices.SortFunc(sorted, func(a, b chUsagePriceModel) int {
		return cmp.Or(
			cmp.Compare(a.providerID, b.providerID),
			cmp.Compare(a.model, b.model),
			cmp.Compare(a.priceModel, b.priceModel))
	})
	sorted = slices.Compact(sorted)
	h := sha256.New()
	writeField := func(value string) {
		_, _ = fmt.Fprintf(h, "%d:%s", len(value), value)
	}
	writeField("agentsview-clickhouse-usage-prices")
	writeField(strconv.Itoa(chUsagePriceFormatVersion))
	writeField(pricingpkg.BillingPolicyVersion())
	for _, m := range sorted {
		writeField(m.providerID)
		writeField(m.model)
		writeField(m.priceModel)
		fingerprint, err := resolver.DependencyFingerprint(m.providerID, m.model, m.priceModel)
		if err == nil {
			writeField(fingerprint)
			continue
		}
		// A provider adjustment that overflows is that model's price error,
		// which its records carry. Its unadjusted resolution, which the
		// error and the records' contexts follow, stands in for the
		// fingerprint, so the model cannot block every push and read.
		unadjusted, unadjustedErr := resolver.DependencyFingerprint("", m.model, m.priceModel)
		if unadjustedErr != nil {
			return "", fmt.Errorf("digesting clickhouse usage pricing for model %q: %w", m.model, unadjustedErr)
		}
		writeField("billing error: " + err.Error())
		writeField(unadjusted)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

type chUsagePriceContextBand struct {
	AboveInputTokens int   `json:"above_input_tokens"`
	Input            int64 `json:"input"`
	Output           int64 `json:"output"`
	CacheWrite       int64 `json:"cache_write"`
	CacheWrite1h     int64 `json:"cache_write_1h"`
	CacheRead        int64 `json:"cache_read"`
}

// chUsagePriceContext is one pricing resolution: which reported model
// resolved to which priced model and rates. The reader replays it into the
// pricing block instead of resolving every event again.
type chUsagePriceContext struct {
	ReportedModel  string                    `json:"reported_model"`
	CanonicalModel string                    `json:"canonical_model"`
	PricedModel    string                    `json:"priced_model"`
	Pattern        string                    `json:"pattern"`
	OK             bool                      `json:"ok"`
	Adjustment     string                    `json:"adjustment"`
	Source         string                    `json:"source"`
	Input          int64                     `json:"input"`
	Output         int64                     `json:"output"`
	CacheWrite     int64                     `json:"cache_write"`
	CacheWrite1h   int64                     `json:"cache_write_1h"`
	CacheRead      int64                     `json:"cache_read"`
	Bands          []chUsagePriceContextBand `json:"bands"`
}

func newChUsagePriceContext(
	reportedModel, canonicalModel, pricedModel string,
	lookup export.PricingLookup,
) chUsagePriceContext {
	c := chUsagePriceContext{
		ReportedModel:  reportedModel,
		CanonicalModel: canonicalModel,
		PricedModel:    pricedModel,
		Pattern:        lookup.Pattern,
		OK:             lookup.OK,
		Adjustment:     lookup.Adjustment,
		Source:         string(lookup.Rates.Source),
		Input:          lookup.Rates.InputPerMTok.Microdollars,
		Output:         lookup.Rates.OutputPerMTok.Microdollars,
		CacheWrite:     lookup.Rates.CacheWritePerMTok.Microdollars,
		CacheWrite1h:   lookup.Rates.CacheWrite1hPerMTok.Microdollars,
		CacheRead:      lookup.Rates.CacheReadPerMTok.Microdollars,
		Bands:          make([]chUsagePriceContextBand, 0, len(lookup.Rates.Bands)),
	}
	for _, band := range lookup.Rates.Bands {
		c.Bands = append(c.Bands, chUsagePriceContextBand{
			AboveInputTokens: band.AboveInputTokens,
			Input:            band.InputPerMTok.Microdollars,
			Output:           band.OutputPerMTok.Microdollars,
			CacheWrite:       band.CacheWritePerMTok.Microdollars,
			CacheWrite1h:     band.CacheWrite1hPerMTok.Microdollars,
			CacheRead:        band.CacheReadPerMTok.Microdollars,
		})
	}
	return c
}

// encode returns the context's content-derived ID and its stored JSON.
func (c chUsagePriceContext) encode() (string, string, error) {
	data, err := json.Marshal(c)
	if err != nil {
		return "", "", fmt.Errorf("encoding clickhouse usage price context: %w", err)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:16]), string(data), nil
}

func (c chUsagePriceContext) lookup() export.PricingLookup {
	bands := make([]export.PricingBand, 0, len(c.Bands))
	for _, band := range c.Bands {
		bands = append(bands, export.PricingBand{
			AboveInputTokens:    band.AboveInputTokens,
			InputPerMTok:        money.Money{Microdollars: band.Input},
			OutputPerMTok:       money.Money{Microdollars: band.Output},
			CacheWritePerMTok:   money.Money{Microdollars: band.CacheWrite},
			CacheWrite1hPerMTok: money.Money{Microdollars: band.CacheWrite1h},
			CacheReadPerMTok:    money.Money{Microdollars: band.CacheRead},
		})
	}
	return export.PricingLookup{
		Rates: export.ModelRates{
			InputPerMTok:        money.Money{Microdollars: c.Input},
			OutputPerMTok:       money.Money{Microdollars: c.Output},
			CacheWritePerMTok:   money.Money{Microdollars: c.CacheWrite},
			CacheWrite1hPerMTok: money.Money{Microdollars: c.CacheWrite1h},
			CacheReadPerMTok:    money.Money{Microdollars: c.CacheRead},
			Source:              export.PricingRowSource(c.Source),
			Bands:               bands,
		},
		Pattern:    c.Pattern,
		OK:         c.OK,
		Adjustment: c.Adjustment,
	}
}

// record replays events priced under this context into the pricing block.
// The application counts match pricing every event on its own; a group's
// events are recorded in one call because a one-year read replays hundreds
// of thousands of them.
func (c chUsagePriceContext) record(
	pricing *export.PricingResolver, kind string, bandAbove int64, events int,
) error {
	lookup := c.lookup()
	switch kind {
	case chUsagePriceKindReported:
		pricing.RecordResolvedReported(c.ReportedModel, c.PricedModel, lookup)
	case chUsagePriceKindZero:
		pricing.RecordResolvedComputed(c.ReportedModel, c.PricedModel, lookup)
	case chUsagePriceKindAggregate:
		pricing.RecordResolvedCounts(
			c.ReportedModel, c.PricedModel, lookup, 0, 0, events, nil)
	case chUsagePriceKindRequest:
		// One token above the threshold selects exactly that band; zero
		// tokens select the base rates.
		bandTokens := 0
		if bandAbove >= 0 {
			bandTokens = int(bandAbove) + 1
		}
		var band *int
		if threshold, ok := lookup.Rates.RequestBand(bandTokens, 0, 0); ok {
			band = &threshold
		}
		pricing.RecordResolvedCounts(
			c.ReportedModel, c.PricedModel, lookup, 0, events, 0, band)
	default:
		return fmt.Errorf("unknown clickhouse usage price kind %q", kind)
	}
	return nil
}

// customPriced reports whether the reader's own custom rates can apply to
// this context's model. It is deliberately broader than the resolver's
// ladder: a false positive only sends events through request-time pricing,
// while a false negative would serve a shared price the reader overrode.
func (c chUsagePriceContext) customPriced(pricing *export.PricingResolver) bool {
	if pricingpkg.ConfiguredAliasTarget(c.ReportedModel) != "" {
		for _, at := range []time.Time{{}, pricingpkg.KimiModelEraCutoff.Add(-time.Nanosecond)} {
			_, lookup := pricing.ResolveAt(c.ReportedModel, c.CanonicalModel, at)
			if lookup.Rates.Source == export.PricingRowSourceCustom {
				return true
			}
		}
	}
	priced := c.CanonicalModel
	if priced == "" {
		priced = c.ReportedModel
	}
	for _, model := range []string{
		c.ReportedModel, priced,
		pricingpkg.OllamaCloudBaseModel(c.ReportedModel),
		pricingpkg.OllamaCloudBaseModel(priced),
	} {
		if pricing.Lookup(model).Rates.Source == export.PricingRowSourceCustom {
			return true
		}
		slug := pricingpkg.DisplayNameModelID(model)
		if slug != model && pricing.Lookup(slug).Rates.Source == export.PricingRowSourceCustom {
			return true
		}
		if target := pricingpkg.FixedCanonicalModel(slug); target != "" &&
			pricing.Lookup(target).Rates.Source == export.PricingRowSourceCustom {
			return true
		}
	}
	return false
}

// chUsagePriceInput is one distinct set of normalized pricing inputs, as
// selected from usage_normalized.
type chUsagePriceInput struct {
	priceKey     string
	model        string
	priceModel   string
	providerID   string
	pricingTS    string
	source       string
	hasOrdinal   bool
	inputTok     int
	outputTok    int
	reasoningTok int
	cacheCr      int
	cacheCr1h    int
	cacheRd      int
	reported     bool
}

type chUsagePriceRecord struct {
	tokenCost         money.Money
	savings           money.Money
	billedContextID   string
	unbilledContextID string
	requestScoped     bool
	bandAbove         int64
	priceError        string
}

// chPriceUsageInput prices one input exactly as request-time pricing would,
// minus the web search fee and reported cost the reader adds. contexts
// collects the JSON of every context the record refers to, by ID.
func chPriceUsageInput(
	in chUsagePriceInput, pricing *export.PricingResolver,
	contexts map[string]string,
) (chUsagePriceRecord, error) {
	ts := chUsagePricingTimestamp(in.pricingTS)
	rec := chUsagePriceRecord{
		requestScoped: usagedb.UsageSourceIsRequestScoped(in.source) || in.hasOrdinal,
		bandAbove:     -1,
	}
	addContext := func(pricedModel string, lookup export.PricingLookup) (string, error) {
		id, data, err := newChUsagePriceContext(
			in.model, in.priceModel, pricedModel, lookup).encode()
		if err != nil {
			return "", err
		}
		contexts[id] = data
		return id, nil
	}
	pricedModel, unbilled := pricing.ResolveAt(in.model, in.priceModel, ts)
	var err error
	if rec.unbilledContextID, err = addContext(pricedModel, unbilled); err != nil {
		return rec, err
	}
	billedModel, billed, billedErr := pricing.ResolveBilledAt(
		in.providerID, in.model, in.priceModel, ts)
	if billedErr == nil {
		if rec.billedContextID, err = addContext(billedModel, billed); err != nil {
			return rec, err
		}
	}

	// Mirrors chUsageBillableSelect.
	var billableInput, billableOutput, billableCacheCr, billableCacheCr1h, billableCacheRd int
	if !in.reported {
		billableInput = in.inputTok
		billableOutput = in.outputTok
		if billableOutput == 0 {
			billableOutput = in.reasoningTok
		}
		billableCacheCr = in.cacheCr
		billableCacheCr1h = in.cacheCr1h
		billableCacheRd = in.cacheRd
	}
	cost, savings, _, _, priceErr := chUsageAggregateResolvedCost(
		in.model, in.priceModel, in.providerID, ts,
		in.inputTok, in.outputTok, in.cacheCr, in.cacheCr1h, in.cacheRd,
		billableInput, billableOutput, 0,
		billableCacheCr, billableCacheCr1h, billableCacheRd,
		0, 0, in.reported, rec.requestScoped, pricing,
	)
	switch {
	case priceErr != nil:
		// Reads selecting this event report the failure. Unrelated sessions
		// can still be exported.
		rec.priceError, err = encodeUsagePriceError(priceErr)
	case billedErr != nil && !in.reported:
		// This pass omits web searches, which the reader adds. Preserve the
		// billing failure even when no token was billed here.
		rec.priceError, err = encodeUsagePriceError(billedErr)
	default:
		rec.tokenCost, rec.savings = cost, savings
		if rec.requestScoped && !in.reported && billedErr == nil && billed.OK {
			total := int64(billableInput) + int64(billableCacheCr) + int64(billableCacheRd)
			for _, band := range billed.Rates.Bands {
				if total > int64(band.AboveInputTokens) &&
					int64(band.AboveInputTokens) > rec.bandAbove {
					rec.bandAbove = int64(band.AboveInputTokens)
				}
			}
		}
	}
	return rec, err
}

func decodeUsagePriceContext(data string) (chUsagePriceContext, error) {
	var c chUsagePriceContext
	err := json.Unmarshal([]byte(data), &c)
	return c, err
}

// usagePriceContextCache keeps the decoded price contexts of one pricing
// digest. A context ID is a hash of the context's JSON, so a decoded context
// stays valid for as long as its ID exists.
type usagePriceContextCache struct {
	mu       sync.Mutex
	digest   string
	contexts map[string]chUsagePriceContext
}

// usagePriceContexts returns every context persisted under digest. Each call
// reads the digest's full context ID list in one query, so a context a push
// adds mid-read shows up on the next call, but the query returns JSON only
// for IDs not decoded yet. After the first read that is rare: contexts change
// only when pricing or the registered models change.
func (s *Store) usagePriceContexts(
	ctx context.Context, digest string,
) (map[string]chUsagePriceContext, error) {
	cache := &s.priceContexts
	cache.mu.Lock()
	known := cache.contexts
	if cache.digest != digest {
		known = nil
	}
	cache.mu.Unlock()
	out, err := queryUsagePriceContexts(ctx, s.conn, digest, known)
	if err != nil {
		return nil, err
	}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	// Callers only read the map, so the cache and every caller share it.
	cache.digest, cache.contexts = digest, out
	return out, nil
}

// maxKnownPriceContextIDs caps how many decoded context IDs a read names in
// its query. clickhouse-go inlines bound arguments into the statement, and
// the server rejects a statement over max_query_size (256 KiB by default).
// 2,048 IDs of 32 hex digits take about 74 KB. An ID past the cap only
// returns its JSON again; the read still reuses its decoded context.
const maxKnownPriceContextIDs = 2048

// queryUsagePriceContexts reads digest's contexts. It reuses each context
// already in known and decodes the JSON of the rest.
func queryUsagePriceContexts(
	ctx context.Context, conn *sql.DB, digest string,
	known map[string]chUsagePriceContext,
) (map[string]chUsagePriceContext, error) {
	knownIDs := make([]string, 0, min(len(known), maxKnownPriceContextIDs))
	for id := range known {
		if len(knownIDs) == maxKnownPriceContextIDs {
			break
		}
		knownIDs = append(knownIDs, id)
	}
	rows, err := conn.QueryContext(ctx, `
		SELECT context_id, if(has(?, context_id), '', context_json)
		FROM usage_price_contexts
		WHERE pricing_digest = ?`, knownIDs, digest)
	if isMissingTableError(err) {
		// The reader may hold SELECT-only credentials, so only push upgrades
		// the schema.
		return nil, fmt.Errorf(
			"clickhouse mirror predates schema version %d; run "+
				"`agentsview replica clickhouse push` to upgrade it: %w", SchemaVersion, err)
	}
	if err != nil {
		return nil, fmt.Errorf("querying clickhouse usage price contexts: %w", err)
	}
	defer rows.Close()
	out := map[string]chUsagePriceContext{}
	for rows.Next() {
		var id, data string
		if err := rows.Scan(&id, &data); err != nil {
			return nil, fmt.Errorf("scanning clickhouse usage price context: %w", err)
		}
		if c, ok := known[id]; ok {
			out[id] = c
			continue
		}
		c, err := decodeUsagePriceContext(data)
		if err != nil {
			return nil, fmt.Errorf("decoding clickhouse usage price context %s: %w", id, err)
		}
		out[id] = c
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating clickhouse usage price contexts: %w", err)
	}
	return out, nil
}

// pricingSnapshot is the mirror's pricing catalog as read under one set of
// active pricing parts. Every report and usage read needs the same rows,
// the same digest, and the same parsed GenAI document; reading and
// canonicalizing them per request cost more than the usage rows themselves.
type pricingSnapshot struct {
	rows    []export.EffectivePricingRow
	digest  string
	catalog chPricingCatalog
	// catalogDigest is EffectivePricingDigest(catalog.rows).
	catalogDigest string
}

type pricingCache struct {
	mu          sync.Mutex
	fingerprint string
	snapshot    *pricingSnapshot
}

// pricingSnapshot returns the catalog for the current pricing parts. Any
// insert or merge on a pricing table changes the fingerprint, so a stale
// snapshot is never served; a merge only costs one reload.
func (s *Store) pricingSnapshot(ctx context.Context) (*pricingSnapshot, error) {
	fingerprint, err := s.tablePartsFingerprint(ctx, []string{"model_pricing", "model_pricing_bands", "genai_pricing", "usage_price_models"})
	if err != nil {
		return nil, err
	}
	s.pricing.mu.Lock()
	defer s.pricing.mu.Unlock()
	if s.pricing.snapshot != nil && s.pricing.fingerprint == fingerprint {
		return s.pricing.snapshot, nil
	}
	catalog, err := chLoadPricingCatalog(ctx, s.conn, s.customPricing)
	if err != nil {
		return nil, err
	}
	// The catalog's rows with custom rates applied are the effective rows,
	// so one load serves both.
	digest, err := export.EffectivePricingDigest(catalog.rows)
	if err != nil {
		return nil, err
	}
	snapshot := &pricingSnapshot{
		rows: catalog.rows, digest: digest, catalog: catalog, catalogDigest: digest,
	}
	s.pricing.fingerprint, s.pricing.snapshot = fingerprint, snapshot
	return snapshot, nil
}
