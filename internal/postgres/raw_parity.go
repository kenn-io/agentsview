package postgres

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"time"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/usagedb"
	"go.kenn.io/agentsview/internal/money"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/providers"
)

const rawParityMaxDiscrepancies = 100

// RawParityOptions configures a read-only parity check between legacy pushed
// sessions and hosted raw-derived sessions.
type RawParityOptions struct {
	ProcessingVersion string
	Machine           string
	Device            string
	Provider          string
}

// RawParityScope records the filter applied to a parity report.
type RawParityScope struct {
	Machine  string `json:"machine,omitempty"`
	Device   string `json:"device,omitempty"`
	Provider string `json:"provider,omitempty"`
}

// RawParityCounts summarizes session-level parity outcomes.
type RawParityCounts struct {
	Equal       int `json:"equal"`
	Differs     int `json:"differs"`
	LegacyOnly  int `json:"legacy_only"`
	HostedOnly  int `json:"hosted_only"`
	Ambiguous   int `json:"ambiguous"`
	Unmatchable int `json:"unmatchable"`
}

// RawParityReadiness counts current accepted source heads per device and
// provider at the requested processing version.
type RawParityReadiness struct {
	Device      string `json:"device"`
	Provider    string `json:"provider"`
	Projected   int    `json:"projected"`
	Pending     int    `json:"pending"`
	Failed      int    `json:"failed"`
	Unsupported int    `json:"unsupported"`
}

// RawParityLegacyRef identifies one legacy session without exposing paths or
// transcript text.
type RawParityLegacyRef struct {
	ID      string `json:"id"`
	Machine string `json:"machine"`
}

// RawParityDiscrepancy reports one non-equal parity outcome using only safe
// session identifiers, classification, and differing schema field paths.
type RawParityDiscrepancy struct {
	Class        string               `json:"class"`
	RawIDs       []string             `json:"raw_ids,omitempty"`
	Legacy       []RawParityLegacyRef `json:"legacy,omitempty"`
	Differing    []string             `json:"differing,omitempty"`
	Notes        []string             `json:"notes,omitempty"`
	PrefixFolded bool                 `json:"prefix_folded,omitzero"`
}

// RawParityReport is the complete read-only cutover parity result.
type RawParityReport struct {
	Scope                RawParityScope         `json:"scope"`
	Pass                 bool                   `json:"pass"`
	Unstable             bool                   `json:"unstable,omitzero"`
	Counts               RawParityCounts        `json:"counts"`
	Notes                map[string]int         `json:"notes,omitempty"`
	Readiness            []RawParityReadiness   `json:"readiness"`
	Discrepancies        []RawParityDiscrepancy `json:"discrepancies"`
	OmittedDiscrepancies int                    `json:"omitted_discrepancies,omitzero"`
}

// Passes reports whether the report satisfies the cutover parity gate:
// hosted state remained stable, at least one current head is projected with
// zero pending/failed/unsupported heads, at least one session pair matched
// equally, and zero sessions differed, were one-sided, or remained unresolved.
func (r RawParityReport) Passes() bool {
	if r.Unstable {
		return false
	}
	projected := 0
	for _, s := range r.Readiness {
		projected += s.Projected
		if s.Pending+s.Failed+s.Unsupported != 0 {
			return false
		}
	}
	if projected == 0 || r.Counts.Equal == 0 {
		return false
	}
	return r.Counts.Differs == 0 &&
		r.Counts.LegacyOnly == 0 &&
		r.Counts.HostedOnly == 0 &&
		r.Counts.Ambiguous == 0 &&
		r.Counts.Unmatchable == 0
}

type rawCorpusRevision struct {
	corpus, identity, selection int64
}

func resolveRawParityProviderAgents(provider string) ([]string, error) {
	if provider == "" {
		return nil, nil
	}
	found := false
	for _, factory := range providers.Factories() {
		if string(factory.Definition().Type) == provider {
			found = true
			break
		}
	}
	if !found {
		return nil, fmt.Errorf("unknown raw parity provider %q", provider)
	}
	stored := parser.ProviderStoredAgents(parser.AgentType(provider))
	out := make([]string, 0, len(stored))
	for _, a := range stored {
		out = append(out, string(a))
	}
	return out, nil
}

// CompareRawParity compares persisted legacy sessions in legacyDB against
// hosted raw-derived sessions in hostedDB. When legacyDB == hostedDB (an
// adopted schema), both sides read from one shared REPEATABLE READ READ ONLY
// transaction. When they are separate connections, each target uses its own
// REPEATABLE READ READ ONLY transaction and hosted raw_corpus_state is checked
// before and after to detect concurrent hosted writes.
func CompareRawParity(
	ctx context.Context, legacyDB, hostedDB *sql.DB, opts RawParityOptions,
) (RawParityReport, error) {
	if legacyDB == nil || hostedDB == nil {
		return RawParityReport{}, errors.New("raw parity requires both legacy and hosted databases")
	}
	if err := validateRawIngestProcessingVersion(opts.ProcessingVersion); err != nil {
		return RawParityReport{}, err
	}
	providerAgents, err := resolveRawParityProviderAgents(opts.Provider)
	if err != nil {
		return RawParityReport{}, err
	}

	txOpts := &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}
	hostedTx, err := hostedDB.BeginTx(ctx, txOpts)
	if err != nil {
		return RawParityReport{}, fmt.Errorf("starting hosted parity transaction: %w", err)
	}
	defer func() { _ = hostedTx.Rollback() }()

	sameDB := legacyDB == hostedDB
	legacyTx := hostedTx
	if !sameDB {
		legacyTx, err = legacyDB.BeginTx(ctx, txOpts)
		if err != nil {
			return RawParityReport{}, fmt.Errorf("starting legacy parity transaction: %w", err)
		}
		defer func() { _ = legacyTx.Rollback() }()
	}

	// Pin both MVCC snapshots back-to-back before doing heavier scans.
	corpusBefore, err := loadRawParityCorpusState(ctx, hostedTx)
	if err != nil {
		return RawParityReport{}, fmt.Errorf("reading hosted corpus state: %w", err)
	}
	if !sameDB {
		var legacyPin int
		if err := legacyTx.QueryRowContext(ctx, `SELECT 1`).Scan(&legacyPin); err != nil {
			return RawParityReport{}, fmt.Errorf("pinning legacy parity snapshot: %w", err)
		}
	}

	readiness, err := loadRawParityReadiness(ctx, hostedTx, opts)
	if err != nil {
		return RawParityReport{}, fmt.Errorf("reading hosted readiness: %w", err)
	}

	// Load full identity sets before scope filtering so cross-scope parent or
	// subagent targets resolve accurately instead of creating false diffs.
	allLegacy, err := loadLegacyParityCandidates(ctx, legacyTx, "", nil)
	if err != nil {
		return RawParityReport{}, fmt.Errorf("loading legacy parity candidates: %w", err)
	}
	allHosted, err := loadHostedParityCandidates(ctx, hostedTx, "", nil)
	if err != nil {
		return RawParityReport{}, fmt.Errorf("loading hosted parity candidates: %w", err)
	}

	legacyExcluded, err := loadLegacyExcludedIDs(ctx, legacyTx)
	if err != nil {
		return RawParityReport{}, fmt.Errorf("loading legacy exclusions: %w", err)
	}
	hostedExcluded, err := loadHostedExcludedMembers(ctx, hostedTx)
	if err != nil {
		return RawParityReport{}, fmt.Errorf("loading hosted exclusions: %w", err)
	}

	scopedMachineDevice := opts.Machine != "" && opts.Device != ""

	// Build full-corpus unique identity map for relationship target translation.
	rawToLegacy := make(map[string]string)
	for _, m := range matchRawParityCandidates(allLegacy, allHosted, scopedMachineDevice) {
		if m.Class == "equal" {
			rawToLegacy[m.Raw[0].ID] = m.Legacy[0].ID
		}
	}

	var legacyCandidates, hostedCandidates []rawParityCandidate
	if opts.Machine == "" && opts.Device == "" && len(providerAgents) == 0 {
		legacyCandidates = allLegacy
		hostedCandidates = allHosted
	} else {
		legacyCandidates = filterLegacyParityCandidates(allLegacy, opts.Machine, providerAgents)
		hostedCandidates, err = loadHostedParityCandidates(ctx, hostedTx, opts.Device, providerAgents)
		if err != nil {
			return RawParityReport{}, fmt.Errorf("loading scoped hosted parity candidates: %w", err)
		}
	}

	matches := matchRawParityCandidates(legacyCandidates, hostedCandidates, scopedMachineDevice)
	// Also include any scoped unique matches (e.g. Piebald/Hermes when scoped to one machine+device).
	for _, m := range matches {
		if m.Class == "equal" {
			if _, exists := rawToLegacy[m.Raw[0].ID]; !exists {
				rawToLegacy[m.Raw[0].ID] = m.Legacy[0].ID
			}
		}
	}

	report := RawParityReport{
		Scope: RawParityScope{
			Machine:  opts.Machine,
			Device:   opts.Device,
			Provider: opts.Provider,
		},
		Readiness:     readiness,
		Discrepancies: []RawParityDiscrepancy{},
	}
	noteCounts := make(map[string]int)

	var allDiscrepancies []RawParityDiscrepancy
	for _, m := range matches {
		if err := ctx.Err(); err != nil {
			return RawParityReport{}, err
		}
		class := m.Class
		var diff rawParityDiff
		if class == "equal" {
			legacySnap, err := loadRawParitySnapshot(ctx, legacyTx, m.Legacy[0].ID)
			if err != nil {
				return RawParityReport{}, fmt.Errorf("loading legacy snapshot %s: %w", m.Legacy[0].ID, err)
			}
			hostedSnap, err := loadRawParitySnapshot(ctx, hostedTx, m.Raw[0].ID)
			if err != nil {
				return RawParityReport{}, fmt.Errorf("loading hosted snapshot %s: %w", m.Raw[0].ID, err)
			}
			hostedSnap.RawLinks, err = loadRawParityLinks(ctx, hostedTx, m.Raw[0].ID)
			if err != nil {
				return RawParityReport{}, fmt.Errorf("loading hosted links %s: %w", m.Raw[0].ID, err)
			}
			diff, err = compareRawParitySnapshots(legacySnap, hostedSnap, rawToLegacy, scopedMachineDevice)
			if err != nil {
				return RawParityReport{}, fmt.Errorf("comparing parity pair %s: %w", m.Legacy[0].ID, err)
			}
			lookupOK, err := verifyHostedPublicIDLookup(ctx, hostedTx, m.Raw[0].PublicID, m.Raw[0].ID)
			if err != nil {
				return RawParityReport{}, fmt.Errorf("verifying hosted public ID %s: %w", m.Raw[0].PublicID, err)
			}
			if !lookupOK {
				diff.Differing = append(diff.Differing, "public_id.lookup")
				slices.Sort(diff.Differing)
				diff.Differing = slices.Compact(diff.Differing)
			}
			for _, note := range diff.Notes {
				noteCounts[note]++
			}
			if len(diff.Differing) > 0 {
				class = "differs"
			}
		}

		switch class {
		case "equal":
			report.Counts.Equal++
		case "differs":
			report.Counts.Differs++
		case "legacy_only":
			report.Counts.LegacyOnly++
		case "hosted_only":
			report.Counts.HostedOnly++
		case "ambiguous":
			report.Counts.Ambiguous++
		case "unmatchable":
			report.Counts.Unmatchable++
		}

		if class != "equal" {
			d := RawParityDiscrepancy{
				Class:     class,
				Differing: diff.Differing,
				Notes:     diff.Notes,
			}
			for _, c := range m.Raw {
				d.RawIDs = append(d.RawIDs, c.PublicID)
				if c.PrefixFolded {
					d.PrefixFolded = true
				}
				if class == "hosted_only" && anyMemberExcluded(c.MemberIDs, legacyExcluded) {
					d.Notes = appendUniqueString(d.Notes, "excluded_on_legacy")
					noteCounts["excluded_on_legacy"]++
				}
			}
			slices.Sort(d.RawIDs)
			for _, c := range m.Legacy {
				d.Legacy = append(d.Legacy, RawParityLegacyRef{ID: c.PublicID, Machine: c.Machine})
				if class == "legacy_only" && hostedExcluded[c.ID] {
					d.Notes = appendUniqueString(d.Notes, "excluded_on_hosted")
					noteCounts["excluded_on_hosted"]++
				}
			}
			slices.SortFunc(d.Legacy, func(a, b RawParityLegacyRef) int {
				return cmp.Or(cmp.Compare(a.ID, b.ID), cmp.Compare(a.Machine, b.Machine))
			})
			slices.Sort(d.Notes)
			allDiscrepancies = append(allDiscrepancies, d)
		}
	}

	if err := hostedTx.Commit(); err != nil {
		return RawParityReport{}, fmt.Errorf("closing hosted parity transaction: %w", err)
	}
	if !sameDB {
		if err := legacyTx.Commit(); err != nil {
			return RawParityReport{}, fmt.Errorf("closing legacy parity transaction: %w", err)
		}
		corpusAfter, err := loadRawParityCorpusState(ctx, hostedDB)
		if err != nil {
			return RawParityReport{}, fmt.Errorf("rechecking hosted corpus state: %w", err)
		}
		if corpusAfter != corpusBefore {
			report.Unstable = true
		}
	}

	if len(noteCounts) > 0 {
		report.Notes = noteCounts
	}
	slices.SortFunc(allDiscrepancies, compareRawParityDiscrepancy)
	if len(allDiscrepancies) > rawParityMaxDiscrepancies {
		report.OmittedDiscrepancies = len(allDiscrepancies) - rawParityMaxDiscrepancies
		report.Discrepancies = allDiscrepancies[:rawParityMaxDiscrepancies]
	} else {
		report.Discrepancies = allDiscrepancies
	}
	report.Pass = report.Passes()
	return report, nil
}

func appendUniqueString(slice []string, val string) []string {
	if slices.Contains(slice, val) {
		return slice
	}
	return append(slice, val)
}

func anyMemberExcluded(members []string, excluded map[string]bool) bool {
	for _, id := range members {
		if excluded[id] {
			return true
		}
	}
	return false
}

func filterLegacyParityCandidates(
	all []rawParityCandidate, machine string, providerAgents []string,
) []rawParityCandidate {
	out := make([]rawParityCandidate, 0, len(all))
	for _, c := range all {
		if machine != "" && c.Machine != machine {
			continue
		}
		if len(providerAgents) > 0 && !slices.Contains(providerAgents, c.Agent) {
			continue
		}
		out = append(out, c)
	}
	return out
}

func compareRawParityDiscrepancy(a, b RawParityDiscrepancy) int {
	firstLegacy := func(refs []RawParityLegacyRef) string {
		if len(refs) == 0 {
			return ""
		}
		return refs[0].ID
	}
	firstRaw := func(ids []string) string {
		if len(ids) == 0 {
			return ""
		}
		return ids[0]
	}
	return cmp.Or(
		cmp.Compare(a.Class, b.Class),
		cmp.Compare(firstLegacy(a.Legacy), firstLegacy(b.Legacy)),
		cmp.Compare(firstRaw(a.RawIDs), firstRaw(b.RawIDs)),
	)
}

func loadRawParityCorpusState(ctx context.Context, q hostedQuerier) (rawCorpusRevision, error) {
	var rev rawCorpusRevision
	err := q.QueryRowContext(ctx,
		`SELECT corpus_revision, identity_revision, selection_revision FROM raw_corpus_state WHERE singleton = 1`,
	).Scan(&rev.corpus, &rev.identity, &rev.selection)
	if errors.Is(err, sql.ErrNoRows) {
		return rawCorpusRevision{}, nil
	}
	return rev, err
}

func loadLegacyExcludedIDs(ctx context.Context, tx *sql.Tx) (map[string]bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id FROM excluded_sessions`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]bool)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}

func loadHostedExcludedMembers(ctx context.Context, tx *sql.Tx) (map[string]bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT b.member_id
		FROM raw_session_branches b
		WHERE b.active AND COALESCE(`+rawBranchExclusionSQL("b", "")+`, false)`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]bool)
	for rows.Next() {
		var memberID string
		if err := rows.Scan(&memberID); err != nil {
			return nil, err
		}
		out[memberID] = true
	}
	return out, rows.Err()
}

func loadRawParityReadiness(
	ctx context.Context, tx *sql.Tx, opts RawParityOptions,
) ([]RawParityReadiness, error) {
	var supported []string
	for _, factory := range providers.Factories() {
		if factory.Capabilities().RawCapture.Support == parser.CapabilitySupported {
			supported = append(supported, string(factory.Definition().Type))
		}
	}
	rows, err := tx.QueryContext(ctx, `WITH heads AS (
		SELECT h.device_id, h.provider,
			CASE
				WHEN NOT (h.provider = ANY($4::text[])) THEN 'unsupported'
				WHEN j.state = 'complete' AND p.membership_complete AND p.successful_manifest_id = h.manifest_id THEN 'projected'
				WHEN j.state = 'failed' THEN 'failed'
				ELSE 'pending'
			END AS state
		FROM raw_source_heads h
		LEFT JOIN raw_source_projections p
			ON p.tenant_id = h.tenant_id
			AND p.device_id = h.device_id
			AND p.provider = h.provider
			AND p.configured_root_id = h.configured_root_id
			AND p.source_key_sha256 = h.source_key_sha256
			AND p.selected_manifest_id = h.manifest_id
			AND p.processing_version = $3
		LEFT JOIN raw_ingest_jobs j
			ON j.tenant_id = p.tenant_id
			AND j.id = p.selected_job_id
			AND j.manifest_id = h.manifest_id
			AND j.processing_version = $3
			AND j.stage = 'parse'
			AND j.projection_generation = p.projection_generation
			AND j.projection_selected
		WHERE h.generation > 0
			AND h.manifest_id IS NOT NULL
			AND ($1 = '' OR h.device_id = $1)
			AND ($2 = '' OR h.provider = $2)
	)
	SELECT device_id, provider,
		count(*) FILTER (WHERE state = 'projected'),
		count(*) FILTER (WHERE state = 'pending'),
		count(*) FILTER (WHERE state = 'failed'),
		count(*) FILTER (WHERE state = 'unsupported')
	FROM heads
	GROUP BY device_id, provider
	ORDER BY device_id, provider`, opts.Device, opts.Provider, opts.ProcessingVersion, supported)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []RawParityReadiness{}
	for rows.Next() {
		var r RawParityReadiness
		if err := rows.Scan(&r.Device, &r.Provider, &r.Projected, &r.Pending, &r.Failed, &r.Unsupported); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func loadLegacyParityCandidates(
	ctx context.Context, tx *sql.Tx, machine string, providerAgents []string,
) ([]rawParityCandidate, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id, agent, machine, data_version
		FROM sessions
		WHERE provenance_kind = 'legacy'
			AND ($1 = '' OR machine = $1)
			AND (COALESCE(cardinality($2::text[]), 0) = 0 OR agent = ANY($2::text[]))
		ORDER BY id`, machine, providerAgents)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []rawParityCandidate
	for rows.Next() {
		var c rawParityCandidate
		if err := rows.Scan(&c.ID, &c.Agent, &c.Machine, &c.DataVersion); err != nil {
			return nil, err
		}
		c.PublicID = c.ID
		out = append(out, c)
	}
	return out, rows.Err()
}

func loadHostedParityCandidates(
	ctx context.Context, tx *sql.Tx, device string, providerAgents []string,
) ([]rawParityCandidate, error) {
	// Derive public_id using the same cohort, adopted-legacy, and multi-group
	// alias disambiguation rules as HostedStore (hosted_session_ids.go) so any
	// reported raw_ids entry resolves unambiguously in the application.
	rows, err := tx.QueryContext(ctx, `WITH all_active AS (
		SELECT b.session_id, b.group_id, b.branch_id, b.member_id,
			b.session_id <> b.captured_session_id AS prefix_folded,
			p.device_id
		FROM raw_session_branches b
		JOIN raw_source_projections p ON p.source_id = b.source_id
		WHERE b.active
			AND NOT COALESCE(`+rawBranchExclusionSQL("b", "")+`, false)
	), cohorts AS (
		SELECT s.raw_group_id AS group_id, count(*) AS n
		FROM sessions s
		WHERE s.raw_group_id <> ''
		GROUP BY s.raw_group_id
	), representatives AS (
		SELECT session_id, min(branch_id) AS branch
		FROM all_active
		GROUP BY session_id
	), scoped AS (
		SELECT * FROM all_active
		WHERE $1 = '' OR device_id = $1
	)
	SELECT s.id, s.agent, s.raw_group_id, s.data_version,
		CASE
			WHEN c.n > 1
				OR EXISTS(SELECT 1 FROM sessions l WHERE l.id = g.base_alias AND l.provenance_kind = 'legacy')
				OR (SELECT count(DISTINCT a.group_id) FROM raw_session_public_aliases a JOIN sessions s2 ON s2.raw_group_id = a.group_id WHERE a.alias_id = g.base_alias) > 1
			THEN g.base_alias || '~' || r.branch
			ELSE g.base_alias
		END AS public_id,
		bool_or(ab.prefix_folded),
		array_to_json(array_agg(DISTINCT ab.member_id ORDER BY ab.member_id))::text,
		array_to_json(array_agg(DISTINCT ab.device_id ORDER BY ab.device_id))::text
	FROM sessions s
	JOIN raw_session_groups g ON g.group_id = s.raw_group_id
	JOIN cohorts c ON c.group_id = s.raw_group_id
	JOIN representatives r ON r.session_id = s.id
	JOIN scoped ab ON ab.session_id = s.id
	WHERE s.provenance_kind = 'raw'
		AND (COALESCE(cardinality($2::text[]), 0) = 0 OR s.agent = ANY($2::text[]))
	GROUP BY s.id, s.agent, s.raw_group_id, s.data_version, g.base_alias, c.n, r.branch
	ORDER BY s.id`, device, providerAgents)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []rawParityCandidate
	for rows.Next() {
		var c rawParityCandidate
		var membersJSON, devicesJSON string
		if err := rows.Scan(
			&c.ID, &c.Agent, &c.Group, &c.DataVersion, &c.PublicID,
			&c.PrefixFolded, &membersJSON, &devicesJSON,
		); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(membersJSON), &c.MemberIDs); err != nil {
			return nil, fmt.Errorf("decoding hosted parity member IDs: %w", err)
		}
		if err := json.Unmarshal([]byte(devicesJSON), &c.Devices); err != nil {
			return nil, fmt.Errorf("decoding hosted parity devices: %w", err)
		}
		c.SourceLocal = rawSessionIdentityIsSourceLocal(c.Agent)
		out = append(out, c)
	}
	return out, rows.Err()
}

// verifyHostedPublicIDLookup confirms that the public ID derived for a hosted
// candidate resolves uniquely back to its expected physical session inside the
// same REPEATABLE READ snapshot using HostedStore's lookup rules.
func verifyHostedPublicIDLookup(
	ctx context.Context, tx *sql.Tx, publicID, expectedSessionID string,
) (bool, error) {
	if publicID == "" {
		return false, nil
	}
	resolved, err := resolveRawIdentity(ctx, tx, publicID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	if resolved.State != RawIdentityUnique || resolved.SessionID != expectedSessionID {
		return false, nil
	}
	// Mirror HostedStore.resolve: if a retained legacy row in the same schema
	// also answers to this public ID (either literally or via hosted_legacy_alias),
	// HostedStore.GetSession returns an ambiguity error.
	var legacyCollision string
	err = tx.QueryRowContext(
		ctx,
		`SELECT id FROM sessions WHERE provenance_kind = 'legacy' AND (id = $1 OR `+hostedLegacyAliasSQL+` = $1) LIMIT 1`,
		publicID,
	).Scan(&legacyCollision)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	if legacyCollision != "" {
		return false, nil
	}
	return true, nil
}

// loadRawParitySnapshot loads every persisted content table for one physical
// session ID inside the caller's REPEATABLE READ READ ONLY transaction.
func loadRawParitySnapshot(ctx context.Context, tx *sql.Tx, id string) (rawParitySnapshot, error) {
	snap := rawParitySnapshot{
		MessageCounters: make(map[int]rawParityMessageCounters),
	}

	// 1. Session row: reuse pgSessionCols plus friction summary columns.
	var frictionCount int
	var frictionRulesVersion, frictionHash string
	sess, rawPRLinks, err := scanPGSessionWithExtras(
		tx.QueryRowContext(ctx,
			`SELECT `+pgSessionCols+`, friction_count, friction_rules_version, friction_hash FROM sessions WHERE id = $1`, id,
		),
		true,
		&frictionCount, &frictionRulesVersion, &frictionHash,
	)
	if err != nil {
		return snap, err
	}
	sess.FrictionCount = frictionCount
	sess.FrictionRulesVersion = frictionRulesVersion
	sess.FrictionHash = frictionHash
	snap.Session = sess
	snap.RawPRLinks = rawPRLinks

	// 2. Messages: compare persisted counters and raw token_usage, not derived dialogue.
	if err := queryParityRows(ctx, tx,
		`SELECT `+pgMessageBaseCols+`, usage_output_tokens, usage_web_search_requests FROM messages WHERE session_id = $1 ORDER BY ordinal`,
		id,
		func(rows *sql.Rows) error {
			var m db.Message
			var ts *time.Time
			var usage string
			var counters rawParityMessageCounters
			if err := rows.Scan(
				&m.SessionID, &m.Ordinal, &m.Role, &m.Content, &m.ThinkingText, &ts,
				&m.HasThinking, &m.HasToolUse, &m.ContentLength, &m.IsSystem, &m.Model,
				&m.ReasoningEffort, &usage, &m.ContextTokens, &m.OutputTokens, &m.ProviderID,
				&m.HasContextTokens, &m.HasOutputTokens, &m.ClaudeMessageID, &m.ClaudeRequestID,
				&m.SourceType, &m.SourceSubtype, &m.PromptSource, &m.DirectSkills, &m.SourceUUID,
				&m.SourceParentUUID, &m.IsSidechain, &m.IsCompactBoundary,
				&counters.UsageOutputTokens, &counters.UsageWebSearchRequests,
			); err != nil {
				return err
			}
			if ts != nil {
				m.Timestamp = FormatISO8601(*ts)
			}
			if usage != "" {
				m.TokenUsage = jsontext.Value(usage)
			}
			snap.Messages = append(snap.Messages, m)
			snap.MessageCounters[m.Ordinal] = counters
			return nil
		},
	); err != nil {
		return snap, fmt.Errorf("loading messages: %w", err)
	}

	// 3. Tool calls and tool result events (collect orphans as discrepancies rather than aborting).
	if err := loadRawParityTools(ctx, tx, id, &snap); err != nil {
		return snap, err
	}

	// 4. Usage events.
	if err := queryParityRows(ctx, tx,
		`SELECT message_ordinal, source, model, provider_id,
			input_tokens, output_tokens, cache_creation_input_tokens,
			cache_read_input_tokens, reasoning_tokens,
			cost_microdollars, cost_status, cost_source, occurred_at, dedup_key
		FROM usage_events WHERE session_id = $1 ORDER BY id`,
		id,
		func(rows *sql.Rows) error {
			var e db.UsageEvent
			var cost *int64
			var ts *time.Time
			if err := rows.Scan(
				&e.MessageOrdinal, &e.Source, &e.Model, &e.ProviderID,
				&e.InputTokens, &e.OutputTokens, &e.CacheCreationInputTokens,
				&e.CacheReadInputTokens, &e.ReasoningTokens,
				&cost, &e.CostStatus, &e.CostSource, &ts, &e.DedupKey,
			); err != nil {
				return err
			}
			if cost != nil {
				e.Cost = &money.Money{Microdollars: *cost}
			}
			if ts != nil {
				e.OccurredAt = FormatISO8601(*ts)
			}
			snap.UsageEvents = append(snap.UsageEvents, e)
			return nil
		},
	); err != nil {
		return snap, fmt.Errorf("loading usage_events: %w", err)
	}

	// 5. Plan usage.
	if err := queryParityRows(ctx, tx,
		`SELECT `+planUsageColumns+` FROM session_plan_usage WHERE session_id = $1`,
		id,
		func(rows *sql.Rows) error {
			p, err := db.ScanSessionPlanUsage(rows.Scan)
			if err != nil {
				return err
			}
			snap.PlanUsage = p
			return nil
		},
	); err != nil {
		return snap, fmt.Errorf("loading session_plan_usage: %w", err)
	}

	// 6. Session usage totals.
	if err := queryParityRows(ctx, tx,
		`SELECT `+sessionUsageTotalColumns+` FROM session_usage_totals WHERE session_id = $1`,
		id,
		func(rows *sql.Rows) error {
			t, err := usagedb.ScanSessionUsageTotal(rows.Scan)
			if err != nil {
				return err
			}
			snap.SessionTotal = t
			return nil
		},
	); err != nil {
		return snap, fmt.Errorf("loading session_usage_totals: %w", err)
	}

	// 7. Secret findings (including rules_version, which list queries filter on).
	if err := queryParityRows(ctx, tx,
		`SELECT rule_name, confidence, location_kind, message_ordinal,
			call_index, event_index, match_start, match_end, match_index,
			redacted_match, rules_version
		FROM secret_findings WHERE session_id = $1 ORDER BY id`,
		id,
		func(rows *sql.Rows) error {
			var f db.SecretFinding
			if err := rows.Scan(
				&f.RuleName, &f.Confidence, &f.LocationKind, &f.MessageOrdinal,
				&f.CallIndex, &f.EventIndex, &f.MatchStart, &f.MatchEnd,
				&f.MatchIndex, &f.RedactedMatch, &f.RulesVersion,
			); err != nil {
				return err
			}
			snap.Secrets = append(snap.Secrets, f)
			return nil
		},
	); err != nil {
		return snap, fmt.Errorf("loading secret_findings: %w", err)
	}

	// 8. Friction findings (including title, fingerprint, and rules_version).
	if err := queryParityRows(ctx, tx,
		`SELECT kind, detector, message_ordinal, call_index, tool_name,
			label, text, evidence, title, fingerprint, occurred_at, seq, rules_version
		FROM friction_findings WHERE session_id = $1 ORDER BY seq, id`,
		id,
		func(rows *sql.Rows) error {
			var f db.FrictionFinding
			if err := rows.Scan(
				&f.Kind, &f.Detector, &f.MessageOrdinal, &f.CallIndex, &f.ToolName,
				&f.Label, &f.Text, &f.Evidence, &f.Title, &f.Fingerprint,
				&f.OccurredAt, &f.Seq, &f.RulesVersion,
			); err != nil {
				return err
			}
			if f.OccurredAt != nil {
				f.OccurredAt = new(f.OccurredAt.UTC())
			}
			snap.Friction = append(snap.Friction, f)
			return nil
		},
	); err != nil {
		return snap, fmt.Errorf("loading friction_findings: %w", err)
	}

	return snap, nil
}

func loadRawParityTools(ctx context.Context, tx *sql.Tx, id string, snap *rawParitySnapshot) error {
	messages := snap.Messages
	byOrdinal := make(map[int]int, len(messages))
	for i, m := range messages {
		byOrdinal[m.Ordinal] = i
	}
	// COALESCE maps nullable PG columns to Go's zero-value representation on db.ToolCall,
	// matching the store's attachToolCalls scanner.
	if err := queryParityRows(ctx, tx,
		`SELECT message_ordinal, call_index, tool_name, category,
			COALESCE(tool_use_id, ''), COALESCE(input_json, ''), COALESCE(skill_name, ''),
			COALESCE(file_path, ''), COALESCE(result_content_length, 0),
			COALESCE(result_content, ''), COALESCE(subagent_session_id, ''),
			observed_outcome, observed_repeat, sequence_ending
		FROM tool_calls WHERE session_id = $1 ORDER BY message_ordinal, call_index`,
		id,
		func(rows *sql.Rows) error {
			var ordinal int
			var c db.ToolCall
			if err := rows.Scan(
				&ordinal, &c.CallIndex, &c.ToolName, &c.Category,
				&c.ToolUseID, &c.InputJSON, &c.SkillName,
				&c.FilePath, &c.ResultContentLength,
				&c.ResultContent, &c.SubagentSessionID,
				&c.ObservedOutcome, &c.ObservedRepeat, &c.SequenceEnding,
			); err != nil {
				return err
			}
			i, ok := byOrdinal[ordinal]
			if !ok {
				snap.OrphanToolCalls++
				return nil
			}
			messages[i].ToolCalls = append(messages[i].ToolCalls, c)
			return nil
		},
	); err != nil {
		return fmt.Errorf("loading tool_calls: %w", err)
	}

	byCall := make(map[[2]int]*db.ToolCall)
	for mi := range messages {
		for ci := range messages[mi].ToolCalls {
			byCall[[2]int{messages[mi].Ordinal, messages[mi].ToolCalls[ci].CallIndex}] = &messages[mi].ToolCalls[ci]
		}
	}
	if err := queryParityRows(ctx, tx,
		`SELECT tool_call_message_ordinal, call_index, event_index,
			COALESCE(tool_use_id, ''), COALESCE(agent_id, ''), COALESCE(subagent_session_id, ''),
			source, status, content, content_length, timestamp
		FROM tool_result_events WHERE session_id = $1
		ORDER BY tool_call_message_ordinal, call_index, event_index`,
		id,
		func(rows *sql.Rows) error {
			var ordinal, callIdx int
			var e db.ToolResultEvent
			var ts *time.Time
			if err := rows.Scan(
				&ordinal, &callIdx, &e.EventIndex,
				&e.ToolUseID, &e.AgentID, &e.SubagentSessionID,
				&e.Source, &e.Status, &e.Content, &e.ContentLength, &ts,
			); err != nil {
				return err
			}
			c := byCall[[2]int{ordinal, callIdx}]
			if c == nil {
				snap.OrphanToolResults++
				return nil
			}
			if ts != nil {
				e.Timestamp = FormatISO8601(*ts)
			}
			c.ResultEvents = append(c.ResultEvents, e)
			return nil
		},
	); err != nil {
		return fmt.Errorf("loading tool_result_events: %w", err)
	}
	// Push and raw projection elide tool_calls.result_content when it equals its single event.
	db.RestoreMessageResultContent(messages)
	return nil
}

// loadRawParityLinks resolves each active branch's source-owned links using
// the same exact-source authority and capture-scope cohort rules as
// hostedLinkFromSQL, while keeping trashed targets as physical evidence.
// Missing is true only when no active branch resolves a target at that
// coordinate (matching HostedStore's inner-join semantics across multi-device dedup).
func loadRawParityLinks(ctx context.Context, tx *sql.Tx, id string) ([]rawParityLink, error) {
	rows, err := tx.QueryContext(ctx, `SELECT e.kind, e.ordinal, e.call_index, e.event_index, e.target_alias,
		array_to_json(COALESCE(
			array_agg(DISTINCT target.session_id ORDER BY target.session_id)
				FILTER (WHERE target.session_id IS NOT NULL),
			'{}'::text[]
		))::text,
		count(target.session_id) = 0
	FROM raw_session_links e
	JOIN raw_session_branches owner ON owner.branch_id = e.branch_id AND owner.active
	JOIN raw_source_projections owner_source ON owner_source.source_id = owner.source_id
	JOIN raw_manifests owner_manifest ON owner_manifest.manifest_id = owner.manifest_id
	JOIN LATERAL (
		SELECT EXISTS (
			SELECT 1 FROM raw_session_public_aliases a
			JOIN raw_session_branches b ON b.group_id = a.group_id AND b.source_id = owner.source_id
				AND (a.anchor_branch = '' OR a.anchor_branch = b.branch_id)
			WHERE a.alias_id = e.target_alias
		) AS exact
	) authority ON true
	LEFT JOIN LATERAL (
		SELECT candidates.session_id, count(*) OVER () AS cohort_count FROM (
			SELECT DISTINCT b.session_id
			FROM raw_session_public_aliases a
			JOIN raw_session_branches b ON b.group_id = a.group_id AND b.active
				AND (a.anchor_branch = '' OR a.anchor_branch = b.branch_id)
			JOIN raw_source_projections target_source ON target_source.source_id = b.source_id
			JOIN raw_manifests target_manifest ON target_manifest.manifest_id = b.manifest_id
			JOIN sessions materialized ON materialized.id = b.session_id
			WHERE a.alias_id = e.target_alias
				AND (b.source_id = owner.source_id OR (NOT authority.exact
					AND `+rawLinkProviderScopeSQL+`
					AND target_source.tenant_id = owner_source.tenant_id
					AND target_source.device_id = owner_source.device_id
					AND target_source.provider = owner_source.provider
					AND target_source.configured_root_id = owner_source.configured_root_id))
				AND NOT COALESCE(`+rawBranchExclusionSQL("b", "")+`, false)
		) candidates
	) target ON authority.exact OR target.cohort_count = 1
	WHERE owner.session_id = $1
		AND e.kind IN ('parent', 'call', 'event', 'usage_root', 'forked_from')
		AND NOT COALESCE(`+rawBranchExclusionSQL("owner", "")+`, false)
	GROUP BY e.kind, e.ordinal, e.call_index, e.event_index, e.target_alias
	ORDER BY e.kind, e.ordinal, e.call_index, e.event_index, e.target_alias`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var links []rawParityLink
	for rows.Next() {
		var link rawParityLink
		var targetsJSON string
		if err := rows.Scan(
			&link.Kind, &link.Ordinal, &link.CallIndex, &link.EventIndex, &link.TargetAlias,
			&targetsJSON, &link.Missing,
		); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(targetsJSON), &link.Targets); err != nil {
			return nil, fmt.Errorf("decoding raw parity link targets: %w", err)
		}
		links = append(links, link)
	}
	return links, rows.Err()
}

func queryParityRows(
	ctx context.Context, tx *sql.Tx, query, id string, scan func(*sql.Rows) error,
) error {
	rows, err := tx.QueryContext(ctx, query, id)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := scan(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}
