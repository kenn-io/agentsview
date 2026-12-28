package db

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"go.kenn.io/agentsview/internal/activity"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/money"
	"go.kenn.io/agentsview/internal/usagefacts"
)

type SessionExportQuerier interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

type SessionModelUsage struct {
	Models                   []string                              `json:"models"`
	InputTokens              int                                   `json:"input_tokens"`
	OutputTokens             int                                   `json:"output_tokens"`
	CacheCreationInputTokens int                                   `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int                                   `json:"cache_read_input_tokens"`
	ReasoningTokens          int                                   `json:"reasoning_tokens"`
	Cost                     money.Money                           `json:"cost"`
	HasCost                  bool                                  `json:"has_cost"`
	ByModel                  map[string]SessionModelUsageBreakdown `json:"by_model"`
}

type SessionModelUsageBreakdown struct {
	Model                    string            `json:"model"`
	InputTokens              int               `json:"input_tokens"`
	OutputTokens             int               `json:"output_tokens"`
	CacheCreationInputTokens int               `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int               `json:"cache_read_input_tokens"`
	ReasoningTokens          int               `json:"reasoning_tokens"`
	Cost                     money.Money       `json:"cost"`
	HasCost                  bool              `json:"has_cost"`
	CostSource               export.CostSource `json:"cost_source"`
}

type SessionExportUsageAccum struct {
	models                   map[string]struct{}
	byModel                  map[string]*SessionExportModelUsageAccum
	inputTokens              int
	outputTokens             int
	cacheCreationInputTokens int
	cacheReadInputTokens     int
	reasoningTokens          int
	cost                     money.Money
	authoritativeCost        *money.Money
	contributing             bool
	allPriced                bool
}

type SessionExportModelUsageAccum struct {
	InputTokens              int
	OutputTokens             int
	CacheCreationInputTokens int
	CacheReadInputTokens     int
	ReasoningTokens          int
	Cost                     money.Money
	Contributing             bool
	AllPriced                bool
	Computed                 bool
	Reported                 bool
}

func SessionExportMetadataValue(
	ctx context.Context,
	q SessionExportQuerier,
	key string,
	missing error,
	label string,
) (string, error) {
	var value string
	err := q.QueryRowContext(ctx,
		`SELECT value FROM archive_metadata WHERE key = ?`, key,
	).Scan(&value)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", missing
		}
		return "", fmt.Errorf("reading %s: %w", label, err)
	}
	value = strings.TrimSpace(value)
	if value == "" {
		return "", missing
	}
	return value, nil
}

// SessionUsageCredit is one deduplicated, priced usage row and the session
// whose totals it counts toward. Claude snapshot peers can credit a row to a
// session other than the one that stored it.
type SessionUsageCredit struct {
	Owner                      string
	cacheCreation1hInputTokens int
	requestScoped              bool
	row                        usageScanRow
	inputTokens                int
	outputTokens               int
	cacheCreationInputTokens   int
	cacheReadInputTokens       int
	reasoningTokens            int
	cost                       money.Money
	priced                     bool
	contributes                bool
	// reported is set when the row's own cost was used.
	reported bool
	// authoritative is a reported session total that replaces every
	// computed row cost of the owner.
	authoritative *money.Money
}

type SessionExportUsageSessionMeta struct {
	Agent     string
	StartedAt string
}

// forEachSessionUsageCredit applies session export's usage deduplication and
// pricing to the given sessions and passes each surviving row to fn.
func forEachSessionUsageCredit(
	ctx context.Context, q SessionExportQuerier, sessionIDs []string,
	resolver *export.PricingResolver, fn func(SessionUsageCredit) error,
) error {
	return ForEachSessionUsageCreditWithMemo(
		ctx, q, sessionIDs, nil, resolver, NewUsageRateMemo(resolver), fn,
	)
}

func ForEachSessionUsageCreditWithMemo(
	ctx context.Context, q SessionExportQuerier, sessionIDs []string,
	knownMeta map[string]SessionExportUsageSessionMeta,
	resolver *export.PricingResolver, rateMemo *UsageRateMemo,
	fn func(SessionUsageCredit) error,
) error {
	usageRows, err := querySessionExportUsageForSessions(ctx, q, sessionIDs, knownMeta)
	if err != nil {
		return err
	}
	if hasClaudeSnapshot(usageRows) {
		peers, err := sessionExportClaudeSnapshotPeers(ctx, q, usageRows, sessionIDs)
		if err != nil {
			return err
		}
		usageRows = append(usageRows, peers...)
	}
	return forEachUsageCreditInRows(usageRows, sessionIDs, resolver, rateMemo, fn)
}

func hasClaudeSnapshot(rows []usageScanRow) bool {
	for i := range rows {
		if rows[i].claudeMessageID != "" {
			return true
		}
	}
	return false
}

// forEachUsageCreditInRows resolves snapshots among the supplied rows only.
func forEachUsageCreditInRows(usageRows []usageScanRow, sessionIDs []string, resolver *export.PricingResolver, rateMemo *UsageRateMemo, fn func(SessionUsageCredit) error) error {
	var snapshotMask []bool
	var snapshotAttribution []string
	var snapshotWebSearchRequests []int
	if hasClaudeSnapshot(usageRows) {
		snapshotRows := make([]activity.UsageRow, len(usageRows))
		for i := range usageRows {
			r := &usageRows[i]
			tokens := extractUsageRowTokens(
				r.usageSource, r.tokenUsage(),
				r.inputTokens, r.outputTokens,
				r.cacheCreationInputTokens, r.cacheReadInputTokens, r.reasoningTokens,
			)
			ordinal := int64(-1)
			if r.messageOrdinal.Valid {
				ordinal = r.messageOrdinal.Int64
			}
			snapshotRows[i] = activity.UsageRow{
				SessionID:         r.sessionID,
				Timestamp:         r.ts,
				MessageOrdinal:    ordinal,
				OutputTokens:      tokens.output,
				WebSearchRequests: scanRowWebSearchRequests(*r),
				ClaudeMessageID:   r.claudeMessageID,
				ClaudeRequestID:   r.claudeRequestID,
			}
		}
		snapshotMask, snapshotAttribution, snapshotWebSearchRequests = activity.ClaudeSnapshotSurvivorSelection(snapshotRows)
	}
	seen := make(map[string]map[activity.UsageDedupToken]struct{}, len(sessionIDs))
	for _, id := range sessionIDs {
		seen[id] = make(map[activity.UsageDedupToken]struct{})
	}
	if rateMemo == nil {
		rateMemo = NewUsageRateMemo(resolver)
	}
	for i := range usageRows {
		var owner string
		var webSearches int
		if snapshotMask != nil && snapshotAttribution != nil && snapshotWebSearchRequests != nil {
			if !snapshotMask[i] {
				continue
			}
			owner = snapshotAttribution[i]
			webSearches = snapshotWebSearchRequests[i]
		} else {
			owner = usageRows[i].sessionID
			webSearches = scanRowWebSearchRequests(usageRows[i])
		}
		ownerSeen, ok := seen[owner]
		if !ok {
			continue
		}
		r := usageRows[i]
		if !activity.KeepSessionUsageRow(ownerSeen, r.UsageIdentity()) {
			continue
		}
		tokens := extractUsageRowTokens(
			r.usageSource, r.tokenUsage(),
			r.inputTokens, r.outputTokens,
			r.cacheCreationInputTokens, r.cacheReadInputTokens, r.reasoningTokens,
		)
		credit := SessionUsageCredit{
			Owner:                    owner,
			row:                      r,
			inputTokens:              tokens.input,
			outputTokens:             tokens.output,
			cacheCreationInputTokens: tokens.cacheCreation,
			cacheReadInputTokens:     tokens.cacheRead,
			reasoningTokens:          tokens.reasoning,
		}
		var cost sql.NullInt64
		credit.authoritative, cost = extractAuthoritativeSessionCost(r.costSource, r.cost, resolver)
		credit.requestScoped = UsageRowIsRequestScoped(r.usageSource, r.messageOrdinal)
		credit.cacheCreation1hInputTokens = tokens.cacheCreation1h
		var err error
		credit.cost, credit.priced, credit.contributes, credit.reported, err = priceUsageRowTokens(
			r.providerID, r.model, r.pricingTS,
			tokens, webSearches, credit.requestScoped,
			cost, r.costStatus, resolver, rateMemo,
		)
		if err != nil {
			return err
		}
		if err := fn(credit); err != nil {
			return err
		}
	}
	return nil
}

func (a *SessionExportUsageAccum) Add(credit SessionUsageCredit) error {
	if credit.authoritative != nil {
		a.authoritativeCost = credit.authoritative
	}
	if !credit.contributes {
		return nil
	}
	model := credit.row.model
	a.contributing = true
	a.models[model] = struct{}{}
	a.inputTokens += credit.inputTokens
	a.outputTokens += credit.outputTokens
	a.cacheCreationInputTokens += credit.cacheCreationInputTokens
	a.cacheReadInputTokens += credit.cacheReadInputTokens
	a.reasoningTokens += credit.reasoningTokens
	var err error
	if credit.priced {
		a.cost, err = money.Add(a.cost, credit.cost)
		if err != nil {
			return fmt.Errorf("summing session export cost: %w", err)
		}
	} else {
		a.allPriced = false
	}
	ma := a.byModel[model]
	if ma == nil {
		ma = &SessionExportModelUsageAccum{AllPriced: true}
		a.byModel[model] = ma
	}
	ma.Contributing = true
	ma.InputTokens += credit.inputTokens
	ma.OutputTokens += credit.outputTokens
	ma.CacheCreationInputTokens += credit.cacheCreationInputTokens
	ma.CacheReadInputTokens += credit.cacheReadInputTokens
	ma.ReasoningTokens += credit.reasoningTokens
	if credit.reported {
		ma.Reported = true
	} else {
		ma.Computed = true
	}
	if credit.priced {
		ma.Cost, err = money.Add(ma.Cost, credit.cost)
		if err != nil {
			return fmt.Errorf("summing session export model cost: %w", err)
		}
	} else {
		ma.AllPriced = false
	}
	return nil
}

// ModelUsage settles a reported session total across models and returns the
// session's usage summary.
func (a *SessionExportUsageAccum) ModelUsage() *SessionModelUsage {
	if a.authoritativeCost != nil {
		type modelAllocation struct {
			model string
			usage *SessionExportModelUsageAccum
		}
		models := make([]modelAllocation, 0, len(a.byModel))
		for model, usage := range a.byModel {
			if usage != nil {
				models = append(models, modelAllocation{model: model, usage: usage})
			}
		}
		sort.Slice(models, func(i, j int) bool {
			return models[i].model < models[j].model
		})
		weights := make([]money.Money, len(models))
		for i, model := range models {
			weights[i] = model.usage.Cost
		}
		costs := export.AllocateCostByWeight(*a.authoritativeCost, weights)
		for i, model := range models {
			model.usage.Cost = costs[i]
			model.usage.AllPriced = true
		}
		a.cost = *a.authoritativeCost
		a.allPriced = true
	}
	return &SessionModelUsage{
		Models:                   SortedKeys(a.models),
		InputTokens:              a.inputTokens,
		OutputTokens:             a.outputTokens,
		CacheCreationInputTokens: a.cacheCreationInputTokens,
		CacheReadInputTokens:     a.cacheReadInputTokens,
		ReasoningTokens:          a.reasoningTokens,
		Cost:                     a.cost,
		HasCost:                  a.authoritativeCost != nil || (a.contributing && a.allPriced),
		ByModel:                  SessionExportModelUsageBreakdowns(a.byModel),
	}
}

func loadSessionExportUsageSessionMeta(
	ctx context.Context, q SessionExportQuerier, sessionIDs []string,
) (map[string]SessionExportUsageSessionMeta, error) {
	meta := make(map[string]SessionExportUsageSessionMeta, len(sessionIDs))
	if len(sessionIDs) == 0 {
		return meta, nil
	}
	err := QueryChunked(sessionIDs, func(chunk []string) error {
		placeholders, args := InPlaceholders(chunk)
		rows, err := q.QueryContext(ctx,
			`SELECT id, agent, COALESCE(started_at, '')
			 FROM sessions
			 WHERE id IN `+placeholders+`
			   AND deleted_at IS NULL`, args...)
		if err != nil {
			return fmt.Errorf("querying session export usage metadata: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var id, agent, startedAt string
			if err := rows.Scan(&id, &agent, &startedAt); err != nil {
				return fmt.Errorf("scanning session export usage metadata: %w", err)
			}
			meta[id] = SessionExportUsageSessionMeta{Agent: agent, StartedAt: startedAt}
		}
		return rows.Err()
	})
	return meta, err
}

func sortSessionExportUsageRows(rows []usageScanRow) {
	slices.SortStableFunc(rows, func(a, b usageScanRow) int {
		if d := cmp.Compare(a.sessionID, b.sessionID); d != 0 {
			return d
		}
		if d := cmp.Compare(a.ts, b.ts); d != 0 {
			return d
		}
		ao, bo := int64(-1), int64(-1)
		if a.messageOrdinal.Valid {
			ao = a.messageOrdinal.Int64
		}
		if b.messageOrdinal.Valid {
			bo = b.messageOrdinal.Int64
		}
		return cmp.Compare(ao, bo)
	})
}

const sessionExportMessageUsageSelectSQL = `
	SELECT
		m.session_id,
		m.ordinal,
		COALESCE(m.timestamp, ''),
		m.model,
		m.provider_id,
		m.token_usage,
		m.claude_message_id,
		m.claude_request_id,
		m.source_uuid
	FROM messages m`

func scanSessionExportMessageUsage(
	sqlRows *sql.Rows,
	meta map[string]SessionExportUsageSessionMeta,
) (usageScanRow, bool, error) {
	var r usageScanRow
	var ordinal int64
	if err := sqlRows.Scan(
		&r.sessionID,
		&ordinal,
		&r.pricingTS,
		&r.model,
		&r.providerID,
		&r.tokenJSON,
		&r.claudeMessageID,
		&r.claudeRequestID,
		&r.sourceUUID,
	); err != nil {
		return usageScanRow{}, false, err
	}
	m, ok := meta[r.sessionID]
	if !ok {
		return usageScanRow{}, false, nil
	}
	r.messageOrdinal = sql.NullInt64{Int64: ordinal, Valid: true}
	r.usageSource = "message"
	r.agent = m.Agent
	r.ts = r.pricingTS
	if r.ts == "" {
		r.ts = m.StartedAt
	}
	if r.tokenJSON != "" {
		r.tokens = usagefacts.ParseTokenUsage(r.tokenJSON)
		r.tokensParsed = true
		r.cost, r.costStatus = recordedCost(r.tokens)
		r.tokenJSON = ""
	}
	return r, true, nil
}

func querySessionExportUsageForSessions(
	ctx context.Context,
	q SessionExportQuerier,
	sessionIDs []string,
	knownMeta map[string]SessionExportUsageSessionMeta,
) ([]usageScanRow, error) {
	if len(sessionIDs) == 0 {
		return nil, nil
	}
	meta := knownMeta
	if meta == nil {
		var err error
		meta, err = loadSessionExportUsageSessionMeta(ctx, q, sessionIDs)
		if err != nil {
			return nil, err
		}
	}
	if len(meta) == 0 {
		return nil, nil
	}
	liveIDs := make([]string, 0, len(sessionIDs))
	for _, id := range sessionIDs {
		if _, ok := meta[id]; ok {
			liveIDs = append(liveIDs, id)
		}
	}
	if len(liveIDs) == 0 {
		return nil, nil
	}

	usageRows := []usageScanRow{}

	// Messages branch: hits covering index idx_messages_usage_session_covering
	// without touching message bodies or sessions.first_message.
	if err := QueryChunked(liveIDs, func(chunk []string) error {
		placeholders, args := InPlaceholders(chunk)
		sqlRows, err := q.QueryContext(ctx, sessionExportMessageUsageSelectSQL+`
			WHERE m.session_id IN `+placeholders+`
			  AND `+usageMessageSourceEligibility, args...)
		if err != nil {
			return fmt.Errorf("querying session export message usage: %w", err)
		}
		defer sqlRows.Close()
		for sqlRows.Next() {
			r, ok, err := scanSessionExportMessageUsage(sqlRows, meta)
			if err != nil {
				return fmt.Errorf("scanning session export message usage: %w", err)
			}
			if ok {
				usageRows = append(usageRows, r)
			}
		}
		return sqlRows.Err()
	}); err != nil {
		return nil, err
	}

	// Usage events branch: hits idx_usage_events_session.
	if err := QueryChunked(liveIDs, func(chunk []string) error {
		placeholders, args := InPlaceholders(chunk)
		sqlRows, err := q.QueryContext(ctx, `
			SELECT
				ue.session_id,
				ue.message_ordinal,
				ue.source,
				ue.occurred_at,
				ue.model,
				ue.provider_id,
				ue.input_tokens,
				ue.output_tokens,
				ue.cache_creation_input_tokens,
				ue.cache_read_input_tokens,
				ue.reasoning_tokens,
				ue.cost_microdollars,
				ue.cost_status,
				ue.cost_source,
				CASE
					WHEN ue.dedup_key != '' THEN ue.session_id || ':' || ue.source || ':' || ue.dedup_key
					ELSE ue.session_id || ':' || ue.source || ':id:' || ue.id
				END
			FROM usage_events ue
			WHERE ue.session_id IN `+placeholders+`
			  AND `+usageEventSourceEligibility, args...)
		if err != nil {
			return fmt.Errorf("querying session export usage events: %w", err)
		}
		defer sqlRows.Close()
		for sqlRows.Next() {
			var r usageScanRow
			var occurredAt sql.NullString
			if err := sqlRows.Scan(
				&r.sessionID,
				&r.messageOrdinal,
				&r.usageSource,
				&occurredAt,
				&r.model,
				&r.providerID,
				&r.inputTokens,
				&r.outputTokens,
				&r.cacheCreationInputTokens,
				&r.cacheReadInputTokens,
				&r.reasoningTokens,
				&r.cost,
				&r.costStatus,
				&r.costSource,
				&r.usageDedupKey,
			); err != nil {
				return fmt.Errorf("scanning session export usage event: %w", err)
			}
			m, ok := meta[r.sessionID]
			if !ok {
				continue
			}
			r.agent = m.Agent
			if occurredAt.Valid {
				r.pricingTS = occurredAt.String
				r.ts = occurredAt.String
			} else {
				r.ts = m.StartedAt
			}
			usageRows = append(usageRows, r)
		}
		return sqlRows.Err()
	}); err != nil {
		return nil, err
	}

	sortSessionExportUsageRows(usageRows)
	return usageRows, nil
}

func sessionExportClaudeSnapshotPeers(
	ctx context.Context,
	q SessionExportQuerier,
	pageRows []usageScanRow,
	pageSessionIDs []string,
) ([]usageScanRow, error) {
	type snapshotKey struct {
		messageID string
		requestID string
	}
	keySet := make(map[snapshotKey]struct{})
	for i := range pageRows {
		if pageRows[i].claudeMessageID == "" {
			continue
		}
		keySet[snapshotKey{
			messageID: pageRows[i].claudeMessageID,
			requestID: pageRows[i].claudeRequestID,
		}] = struct{}{}
	}
	if len(keySet) == 0 {
		return nil, nil
	}
	keys := make([]snapshotKey, 0, len(keySet))
	for key := range keySet {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].messageID != keys[j].messageID {
			return keys[i].messageID < keys[j].messageID
		}
		return keys[i].requestID < keys[j].requestID
	})
	pageIDs := make(map[string]struct{}, len(pageSessionIDs))
	for _, id := range pageSessionIDs {
		pageIDs[id] = struct{}{}
	}

	// Step 1: Probe idx_messages_claude_snapshot as a covering index to find
	// only non-page (session_id, ordinal) peers without reading message rows.
	type peerKey struct {
		sessionID string
		ordinal   int64
	}
	peerKeySet := make(map[peerKey]struct{})
	peerSessionSet := make(map[string]struct{})
	const snapshotKeyChunk = MaxSQLVars / 2
	for i := 0; i < len(keys); i += snapshotKeyChunk {
		end := min(i+snapshotKeyChunk, len(keys))
		if err := func() error {
			tuples := make([]string, 0, end-i)
			args := make([]any, 0, (end-i)*2)
			for _, key := range keys[i:end] {
				tuples = append(tuples, "(?, ?)")
				args = append(args, key.messageID, key.requestID)
			}
			query := `
				SELECT m.session_id, m.ordinal
				FROM messages m
				WHERE ` + usageMessageSourceEligibility + `
				  AND m.claude_message_id != ''
				  AND (m.claude_message_id, m.claude_request_id) IN (VALUES ` +
				strings.Join(tuples, ", ") + `)`
			rows, err := q.QueryContext(ctx, query, args...)
			if err != nil {
				return fmt.Errorf("probing Claude snapshot peers: %w", err)
			}
			defer rows.Close()
			for rows.Next() {
				var sid string
				var ordinal int64
				if err := rows.Scan(&sid, &ordinal); err != nil {
					return fmt.Errorf("scanning Claude snapshot peer key: %w", err)
				}
				if _, pageOwned := pageIDs[sid]; pageOwned {
					continue
				}
				peerKeySet[peerKey{sessionID: sid, ordinal: ordinal}] = struct{}{}
				peerSessionSet[sid] = struct{}{}
			}
			if err := rows.Err(); err != nil {
				return fmt.Errorf("iterating Claude snapshot peer keys: %w", err)
			}
			return nil
		}(); err != nil {
			return nil, err
		}
	}
	if len(peerKeySet) == 0 {
		return nil, nil
	}

	// Step 2: Hydrate only live non-page peers using covering usage index.
	peerMeta, err := loadSessionExportUsageSessionMeta(ctx, q, SortedKeys(peerSessionSet))
	if err != nil {
		return nil, err
	}
	if len(peerMeta) == 0 {
		return nil, nil
	}
	livePeerKeys := make([]peerKey, 0, len(peerKeySet))
	for pk := range peerKeySet {
		if _, live := peerMeta[pk.sessionID]; live {
			livePeerKeys = append(livePeerKeys, pk)
		}
	}
	if len(livePeerKeys) == 0 {
		return nil, nil
	}
	sort.Slice(livePeerKeys, func(i, j int) bool {
		if livePeerKeys[i].sessionID != livePeerKeys[j].sessionID {
			return livePeerKeys[i].sessionID < livePeerKeys[j].sessionID
		}
		return livePeerKeys[i].ordinal < livePeerKeys[j].ordinal
	})

	peers := make([]usageScanRow, 0, len(livePeerKeys))
	for i := 0; i < len(livePeerKeys); i += snapshotKeyChunk {
		end := min(i+snapshotKeyChunk, len(livePeerKeys))
		if err := func() error {
			tuples := make([]string, 0, end-i)
			args := make([]any, 0, (end-i)*2)
			for _, pk := range livePeerKeys[i:end] {
				tuples = append(tuples, "(?, ?)")
				args = append(args, pk.sessionID, pk.ordinal)
			}
			rows, err := q.QueryContext(ctx, sessionExportMessageUsageSelectSQL+`
				WHERE `+usageMessageSourceEligibility+`
				  AND (m.session_id, m.ordinal) IN (VALUES `+strings.Join(tuples, ", ")+`)`,
				args...)
			if err != nil {
				return fmt.Errorf("loading Claude snapshot peers: %w", err)
			}
			defer rows.Close()
			for rows.Next() {
				r, ok, err := scanSessionExportMessageUsage(rows, peerMeta)
				if err != nil {
					return fmt.Errorf("scanning Claude snapshot peer: %w", err)
				}
				if ok {
					peers = append(peers, r)
				}
			}
			if err := rows.Err(); err != nil {
				return fmt.Errorf("iterating Claude snapshot peers: %w", err)
			}
			return nil
		}(); err != nil {
			return nil, err
		}
	}
	sortSessionExportUsageRows(peers)
	return peers, nil
}

func SessionExportLastActivityExprFor(sessionAlias string) string {
	messageActivity := "(SELECT NULLIF(m.timestamp, '') " +
		"FROM messages m WHERE m.session_id = " + sessionAlias + ".id " +
		"AND m.timestamp != '' " +
		"ORDER BY julianday(m.timestamp) DESC, m.timestamp DESC LIMIT 1)"
	return "COALESCE(NULLIF(" + sessionAlias + ".ended_at, ''), " +
		messageActivity + ", NULLIF(" + sessionAlias + ".started_at, ''), " +
		sessionAlias + ".created_at)"
}

func NewSessionExportUsageAccum() *SessionExportUsageAccum {
	return &SessionExportUsageAccum{
		models:    make(map[string]struct{}),
		byModel:   make(map[string]*SessionExportModelUsageAccum),
		allPriced: true,
	}
}

func NullStringPtr(v sql.NullString) *string {
	if !v.Valid {
		return nil
	}
	return &v.String
}

func OptionalStringPtr(v string) *string {
	if v == "" {
		return nil
	}
	return &v
}

func SessionExportModelUsageBreakdowns(
	byModel map[string]*SessionExportModelUsageAccum,
) map[string]SessionModelUsageBreakdown {
	out := make(map[string]SessionModelUsageBreakdown, len(byModel))
	for model, a := range byModel {
		if a == nil {
			continue
		}
		out[model] = SessionModelUsageBreakdown{
			Model:                    model,
			InputTokens:              a.InputTokens,
			OutputTokens:             a.OutputTokens,
			CacheCreationInputTokens: a.CacheCreationInputTokens,
			CacheReadInputTokens:     a.CacheReadInputTokens,
			ReasoningTokens:          a.ReasoningTokens,
			Cost:                     a.Cost,
			HasCost:                  a.Contributing && a.AllPriced,
			CostSource:               SessionExportCostSource(a.Computed, a.Reported),
		}
	}
	return out
}

func SessionExportCostSource(computed, reported bool) export.CostSource {
	switch {
	case computed && reported:
		return export.CostSourceMixed
	case reported:
		return export.CostSourceReported
	default:
		return export.CostSourceComputed
	}
}
