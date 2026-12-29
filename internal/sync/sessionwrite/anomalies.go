package sessionwrite

import (
	gosync "sync"
)

// AnomalyStats aggregates parser-output anomaly signals observed during a
// single sync run. It surfaces numbers that already exist or are already
// computed but were previously discarded: per-agent parser malformed-line
// counts (parser_malformed_lines) and the per-category counts returned by
// the central validateAndSanitize pass. It is a per-run summary only; no
// new persisted columns back it.
type AnomalyStats struct {
	UnsupportedSourceLayoutsByAgent map[string]int `json:"unsupported_source_layouts_by_agent,omitempty"`
	UnsupportedSourceLayoutsTotal   int            `json:"unsupported_source_layouts_total,omitempty"`
	// MalformedLinesByAgent maps an agent type to the total number of
	// parser malformed lines reported by sessions of that agent in this
	// run. Only non-zero agents are present.
	MalformedLinesByAgent map[string]int `json:"malformed_lines_by_agent,omitempty"`
	// MalformedLinesTotal is the grand total across all agents.
	MalformedLinesTotal int `json:"malformed_lines_total,omitempty"`

	// UnknownSchemaSessionsByAgent maps an agent type to the number of
	// sessions written this run that were decoded from an unrecognized
	// (newer) Antigravity schema -- source_version carries an "agy-schema:"
	// marker, so the heuristic decode may be incomplete or wrong. Unlike the
	// malformed-line counter this counts whole SESSIONS, not lines. Only
	// non-zero agents are present.
	UnknownSchemaSessionsByAgent map[string]int `json:"unknown_schema_sessions_by_agent,omitempty"`
	// UnknownSchemaSessionsTotal is the grand total across all agents.
	UnknownSchemaSessionsTotal int `json:"unknown_schema_sessions_total,omitempty"`

	// GenMetadataWithoutUsageByAgent maps an agent type to the number of
	// Antigravity sessions written this run that carried gen_metadata rows
	// but decoded into zero usage events -- an early warning that a newer agy
	// build changed the gen_metadata wire format the token-block heuristic
	// depends on. Like the unknown-schema counter this counts whole SESSIONS.
	// Only non-zero agents are present.
	GenMetadataWithoutUsageByAgent map[string]int `json:"gen_metadata_without_usage_by_agent,omitempty"`
	// GenMetadataWithoutUsageTotal is the grand total across all agents.
	GenMetadataWithoutUsageTotal int `json:"gen_metadata_without_usage_total,omitempty"`

	// Sanitize aggregates the central validation/sanitization fix counts
	// across every session, message, and usage event written this run.
	Sanitize SanitizeStats `json:"sanitize,omitzero"`
}

// SanitizeStats mirrors the per-category fix counts produced by the central
// validateAndSanitize pass, accumulated across a full sync run. It is the
// exported, summary-facing form of the internal ValidationStats so the CLI
// summary can render it.
type SanitizeStats struct {
	ControlCharsStripped int `json:"control_chars_stripped,omitempty"`
	ModelClamped         int `json:"model_clamped,omitempty"`
	TokensClamped        int `json:"tokens_clamped,omitempty"`
	RoleCoerced          int `json:"role_coerced,omitempty"`
	TimestampsBlanked    int `json:"timestamps_blanked,omitempty"`
}

// Total returns the sum of all sanitize fix counts.
func (s SanitizeStats) Total() int {
	return s.ControlCharsStripped + s.ModelClamped + s.TokensClamped +
		s.RoleCoerced + s.TimestampsBlanked
}

// IsZero reports whether no sanitize fixes were recorded.
func (s SanitizeStats) IsZero() bool {
	return s.Total() == 0
}

// IsZero reports whether the run observed no anomalies at all, so the CLI
// summary can omit the anomaly section entirely on clean runs.
func (a *AnomalyStats) IsZero() bool {
	return a.UnsupportedSourceLayoutsTotal == 0 &&
		a.MalformedLinesTotal == 0 &&
		a.UnknownSchemaSessionsTotal == 0 &&
		a.GenMetadataWithoutUsageTotal == 0 &&
		a.Sanitize.IsZero()
}

func (a *AnomalyStats) RecordUnsupportedSourceLayouts(agent string, n int) {
	if n <= 0 {
		return
	}
	if a.UnsupportedSourceLayoutsByAgent == nil {
		a.UnsupportedSourceLayoutsByAgent = make(map[string]int)
	}
	a.UnsupportedSourceLayoutsByAgent[agent] += n
	a.UnsupportedSourceLayoutsTotal += n
}

// RecordMalformedLines attributes n parser malformed lines to the given
// agent and updates the grand total. A zero count is ignored so clean
// agents do not appear in the per-agent breakdown.
func (a *AnomalyStats) RecordMalformedLines(agent string, n int) {
	if n <= 0 {
		return
	}
	if a.MalformedLinesByAgent == nil {
		a.MalformedLinesByAgent = make(map[string]int)
	}
	a.MalformedLinesByAgent[agent] += n
	a.MalformedLinesTotal += n
}

// RecordUnknownSchemaSessions attributes n unrecognized-schema sessions to the
// given agent and updates the grand total. A non-positive count is ignored so
// clean agents do not appear in the per-agent breakdown.
func (a *AnomalyStats) RecordUnknownSchemaSessions(agent string, n int) {
	if n <= 0 {
		return
	}
	if a.UnknownSchemaSessionsByAgent == nil {
		a.UnknownSchemaSessionsByAgent = make(map[string]int)
	}
	a.UnknownSchemaSessionsByAgent[agent] += n
	a.UnknownSchemaSessionsTotal += n
}

// RecordGenMetadataWithoutUsage attributes n gen_metadata-without-usage
// sessions to the given agent and updates the grand total. A non-positive
// count is ignored so clean agents do not appear in the per-agent breakdown.
func (a *AnomalyStats) RecordGenMetadataWithoutUsage(agent string, n int) {
	if n <= 0 {
		return
	}
	if a.GenMetadataWithoutUsageByAgent == nil {
		a.GenMetadataWithoutUsageByAgent = make(map[string]int)
	}
	a.GenMetadataWithoutUsageByAgent[agent] += n
	a.GenMetadataWithoutUsageTotal += n
}

// addSanitize accumulates the per-category counts from one
// validateAndSanitize pass into the aggregate.
func (a *AnomalyStats) addSanitize(v ValidationStats) {
	a.Sanitize.ControlCharsStripped += v.ControlCharsStripped
	a.Sanitize.ModelClamped += v.ModelClamped
	a.Sanitize.TokensClamped += v.TokensClamped
	a.Sanitize.RoleCoerced += v.RoleCoerced
	a.Sanitize.TimestampsBlanked += v.TimestampsBlanked
}

// Merge folds another AnomalyStats into the receiver.
func (a *AnomalyStats) Merge(o AnomalyStats) {
	for agent, n := range o.UnsupportedSourceLayoutsByAgent {
		a.RecordUnsupportedSourceLayouts(agent, n)
	}
	for agent, n := range o.MalformedLinesByAgent {
		a.RecordMalformedLines(agent, n)
	}
	for agent, n := range o.UnknownSchemaSessionsByAgent {
		a.RecordUnknownSchemaSessions(agent, n)
	}
	for agent, n := range o.GenMetadataWithoutUsageByAgent {
		a.RecordGenMetadataWithoutUsage(agent, n)
	}
	a.Sanitize.ControlCharsStripped += o.Sanitize.ControlCharsStripped
	a.Sanitize.ModelClamped += o.Sanitize.ModelClamped
	a.Sanitize.TokensClamped += o.Sanitize.TokensClamped
	a.Sanitize.RoleCoerced += o.Sanitize.RoleCoerced
	a.Sanitize.TimestampsBlanked += o.Sanitize.TimestampsBlanked
}

// AnomalyAccumulator is the engine's per-run, concurrency-safe sink for
// anomaly signals recorded at the write seam (PrepareSessionWrite,
// WriteIncremental, and the usage-event conversion path). It mirrors the
// PhaseStats accumulator pattern: reset at the start of a sync run and
// folded into the returned SyncStats before the run completes. Although the
// write path is serialized under syncMu today, the mutex keeps recording
// safe if a future caller writes from multiple goroutines.
type AnomalyAccumulator struct {
	mu    gosync.Mutex
	stats AnomalyStats
	// malformedFiles tracks source paths whose malformed-line count has
	// already been recorded this run, so a file that forks into several
	// sessions counts its malformed lines once. Reset each run.
	malformedFiles     map[string]bool
	unsupportedSources map[string]bool
}

// Reset clears the accumulator at the start of a sync run.
func (a *AnomalyAccumulator) Reset() {
	a.mu.Lock()
	a.stats = AnomalyStats{}
	a.malformedFiles = nil
	a.unsupportedSources = nil
	a.mu.Unlock()
}

// AnomalySnapshot is a pass's accumulated anomalies, set aside while a nested
// pass runs.
type AnomalySnapshot struct {
	stats              AnomalyStats
	malformedFiles     map[string]bool
	unsupportedSources map[string]bool
}

// Swap installs next as the accumulated anomalies and returns the previous ones.
func (a *AnomalyAccumulator) Swap(next AnomalySnapshot) AnomalySnapshot {
	a.mu.Lock()
	defer a.mu.Unlock()
	prev := AnomalySnapshot{a.stats, a.malformedFiles, a.unsupportedSources}
	a.stats, a.malformedFiles, a.unsupportedSources = next.stats, next.malformedFiles, next.unsupportedSources
	return prev
}

func (a *AnomalyAccumulator) RecordUnsupportedSourceLayout(agent, source string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.unsupportedSources == nil {
		a.unsupportedSources = make(map[string]bool)
	}
	if a.unsupportedSources[source] {
		return
	}
	a.unsupportedSources[source] = true
	a.stats.RecordUnsupportedSourceLayouts(agent, 1)
}

// RecordMalformedLines accumulates an agent's parser malformed-line count for
// one source file. A single source file can fork into several sessions (e.g.
// Claude subagents) that each carry the same source-level count, so the count
// is recorded once per non-empty source path to avoid multiplying a single
// malformed line across the fork. Sessions with no source path (DB-backed
// agents) are recorded as-is.
func (a *AnomalyAccumulator) RecordMalformedLines(
	agent, sourcePath string, n int,
) {
	if n <= 0 {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if sourcePath != "" {
		if a.malformedFiles[sourcePath] {
			return
		}
		if a.malformedFiles == nil {
			a.malformedFiles = make(map[string]bool)
		}
		a.malformedFiles[sourcePath] = true
	}
	a.stats.RecordMalformedLines(agent, n)
}

// RecordUnknownSchemaSession attributes one unrecognized-schema session to the
// given agent. Unlike malformed lines this counts whole sessions, so it is not
// deduplicated per source path: a source that forks into several sessions
// records each fork.
func (a *AnomalyAccumulator) RecordUnknownSchemaSession(agent string) {
	a.mu.Lock()
	a.stats.RecordUnknownSchemaSessions(agent, 1)
	a.mu.Unlock()
}

// RecordGenMetadataWithoutUsageSession attributes one
// gen_metadata-without-usage session to the given agent. Like the
// unknown-schema counter it counts whole sessions, so a source that forks
// into several sessions records each fork.
func (a *AnomalyAccumulator) RecordGenMetadataWithoutUsageSession(agent string) {
	a.mu.Lock()
	a.stats.RecordGenMetadataWithoutUsage(agent, 1)
	a.mu.Unlock()
}

// RecordSanitize accumulates one validateAndSanitize pass's fix counts.
func (a *AnomalyAccumulator) RecordSanitize(v ValidationStats) {
	if (v == ValidationStats{}) {
		return
	}
	a.mu.Lock()
	a.stats.addSanitize(v)
	a.mu.Unlock()
}

// MergeInto folds the accumulated anomalies into the given stats.
func (a *AnomalyAccumulator) MergeInto(s *AnomalyStats) {
	a.mu.Lock()
	s.Merge(a.stats)
	a.mu.Unlock()
}
