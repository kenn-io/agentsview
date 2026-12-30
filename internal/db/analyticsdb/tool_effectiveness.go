package analyticsdb

import (
	"fmt"
	"sort"
	"strings"

	"go.kenn.io/agentsview/internal/db"
)

// ToolEffectivenessCounts retains integer counts so aggregation precedes division.
type ToolEffectivenessCounts struct {
	AnalyzedCalls      int `json:"analyzed_calls"`
	KnownOutcomeCalls  int `json:"known_outcome_calls"`
	EmptyCalls         int `json:"empty_calls"`
	RepeatedCalls      int `json:"repeated_calls"`
	RecoveredSequences int `json:"recovered_sequences"`
	AbandonedSequences int `json:"abandoned_sequences"`
	OpenSequences      int `json:"open_sequences"`
	UnknownSequences   int `json:"unknown_sequences"`
}

func (c *ToolEffectivenessCounts) Add(other ToolEffectivenessCounts) {
	c.AnalyzedCalls += other.AnalyzedCalls
	c.KnownOutcomeCalls += other.KnownOutcomeCalls
	c.EmptyCalls += other.EmptyCalls
	c.RepeatedCalls += other.RepeatedCalls
	c.RecoveredSequences += other.RecoveredSequences
	c.AbandonedSequences += other.AbandonedSequences
	c.OpenSequences += other.OpenSequences
	c.UnknownSequences += other.UnknownSequences
}

func (c *ToolEffectivenessCounts) ScanTargets() []any {
	return []any{&c.AnalyzedCalls, &c.KnownOutcomeCalls, &c.EmptyCalls, &c.RepeatedCalls, &c.RecoveredSequences, &c.AbandonedSequences, &c.OpenSequences, &c.UnknownSequences}
}

func toolRate(numerator, denominator int) *float64 {
	if denominator == 0 {
		return nil
	}
	rate := float64(numerator) / float64(denominator)
	return &rate
}

// ToolCallCountSQL groups patch paths within a message. Supply the table
// alias, message key, patch ID without a numeric path suffix, and row key.
const ToolCallCountSQL = `COUNT(DISTINCT concat(%[2]s, ':', CASE
	WHEN %[1]s.tool_name = 'apply_patch' AND %[1]s.tool_use_id <> '' THEN concat('p', %[3]s)
	WHEN %[1]s.tool_name = 'patch' AND %[1]s.tool_use_id <> '' THEN concat('p', %[1]s.tool_use_id)
	ELSE concat('r', %[4]s) END))`

// SQLite lacks regexp_replace. Strip trailing digits only after a hash.
const sqlitePatchID = `CASE WHEN tc.tool_use_id GLOB '*[0-9]' AND substr(rtrim(tc.tool_use_id, '0123456789'), -1) = '#'
	THEN substr(tc.tool_use_id, 1, length(rtrim(tc.tool_use_id, '0123456789')) - 1)
	ELSE tc.tool_use_id END`

var sqliteToolCallCount = fmt.Sprintf(ToolCallCountSQL, "tc", "tc.message_id", sqlitePatchID, "tc.id")

// ToolEffectivenessSQL extends a store's existing grouped call query.
func ToolEffectivenessSQL(alias, versionColumn string) string {
	fresh := toolObservationFreshSQL(versionColumn)
	predicates := []string{
		alias + ".observed_outcome IS NOT NULL",
		alias + ".observed_outcome IN ('empty','content','errored')",
		ToolMetricPredicate(alias, "tool_empty_rate"),
		ToolMetricPredicate(alias, "tool_repeat_rate"),
		ToolMetricPredicate(alias, "tool_recovery_rate"),
		alias + ".sequence_ending = 'abandoned'",
		alias + ".sequence_ending = 'open'",
		alias + ".sequence_ending = 'unknown'",
	}
	var sql strings.Builder
	for _, predicate := range predicates {
		fmt.Fprintf(&sql, ", SUM(CASE WHEN %s AND %s THEN 1 ELSE 0 END)", fresh, predicate)
	}
	return sql.String()
}

func IsToolMetric(signal string) bool {
	return signal == "tool_empty_rate" || signal == "tool_repeat_rate" || signal == "tool_recovery_rate"
}

// ToolMetricPredicate selects the calls behind a rate's numerator.
func ToolMetricPredicate(alias, signal string) string {
	switch signal {
	case "tool_empty_rate":
		return alias + ".observed_outcome = 'empty'"
	case "tool_repeat_rate":
		return alias + ".observed_repeat IN ('identical','near_identical')"
	case "tool_recovery_rate":
		return alias + ".sequence_ending = 'recovered'"
	default:
		return ""
	}
}

// ToolSelectionPredicates shares row identity and freshness while each store binds values.
func ToolSelectionPredicates(alias, versionColumn string, f db.AnalyticsFilter, bind func(string) string) []string {
	predicates := []string{}
	if f.ToolCategory != "" {
		predicates = append(predicates, alias+".category = "+bind(f.ToolCategory))
	}
	if predicate := ToolMetricPredicate(alias, f.ToolMetric); predicate != "" {
		predicates = append(predicates, predicate, toolObservationFreshSQL(versionColumn))
	}
	return predicates
}

func toolObservationFreshSQL(versionColumn string) string {
	return fmt.Sprintf("%s = %d", versionColumn, db.CurrentQualitySignalVersion)
}

// BuildToolMetricEvidence returns distinct contributing sessions in stable order.
func BuildToolMetricEvidence(rows []ToolAnalyticsRow, signal, toolName string, offset, limit int) SignalSessionsResponse {
	if limit <= 0 || limit > 20 {
		limit = 10
	}
	examples := make(map[string]SignalSessionExample)
	for _, row := range rows {
		if toolName != "" && normalizeToolName(row.ToolName) != normalizeToolName(toolName) {
			continue
		}
		count := row.RepeatedCalls
		if signal == "tool_empty_rate" {
			count = row.EmptyCalls
		}
		if signal == "tool_recovery_rate" {
			count = row.RecoveredSequences
		}
		if count == 0 {
			continue
		}
		example, ok := examples[row.SessionID]
		if !ok {
			example = SignalSessionExample{SessionID: row.SessionID, Project: row.Project, Agent: row.Agent, Date: row.Date, ReasonCode: signal}
		}
		example.SignalTotal += count
		if row.Ordinal != nil && (example.MessageOrdinal == nil || *row.Ordinal < *example.MessageOrdinal) {
			example.MessageOrdinal = new(*row.Ordinal)
		}
		if row.Date > example.Date {
			example.Date = row.Date
		}
		examples[row.SessionID] = example
	}
	all := make([]SignalSessionExample, 0, len(examples))
	for _, example := range examples {
		all = append(all, example)
	}
	sort.Slice(all, func(i, j int) bool {
		if all[i].Date != all[j].Date {
			return all[i].Date > all[j].Date
		}
		return all[i].SessionID < all[j].SessionID
	})
	offset = min(max(offset, 0), len(all))
	end := min(offset+limit, len(all))
	result := SignalSessionsResponse{Signal: signal, Sessions: all[offset:end], Total: new(len(all))}
	if end < len(all) {
		result.NextOffset = &end
	}
	return result
}

func normalizeToolName(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return "Unknown"
	}
	return name
}
