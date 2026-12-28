package readbase

import (
	"context"
	"fmt"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/analyticsdb"
	"go.kenn.io/agentsview/internal/db/usagedb"
)

// MaxSQLVars bounds mirror ID batches below driver parameter limits.
const MaxSQLVars = 900

func analyticsLocalTime(ts string, loc *time.Location) (time.Time, bool) {
	t, ok := ParseAnalyticsTime(ts)
	if !ok {
		return time.Time{}, false
	}
	return t.In(loc), true
}

func AnalyticsWindowBounds(f db.AnalyticsFilter) (string, string) {
	from, to := PaddedDateBounds(f.From, f.To)
	if f.To != "" {
		if t, err := time.Parse(time.RFC3339, to); err == nil {
			to = t.Add(time.Second).Format(time.RFC3339)
		}
	}
	return from, to
}

// PaddedDateBounds expands inclusive UTC dates for timezone filtering.
func PaddedDateBounds(from, to string) (string, string) {
	if from != "" {
		from = usagedb.PaddedUTCBound(from+"T00:00:00Z", -14)
	}
	if to != "" {
		to = usagedb.PaddedUTCBound(to+"T23:59:59Z", 14)
	}
	return from, to
}

func (s *Analytics) models(ctx context.Context, ids []string) ([]string, error) {
	if len(ids) == 0 {
		return []string{}, nil
	}
	models := map[string]bool{}
	err := s.backend.VisitSessionIDSets(ctx, ids, func(ctx context.Context, idSet string, args []any) error {
		rows, err := s.backend.QueryContext(ctx, analyticsModelsSQL(idSet), args...)
		if err != nil {
			return fmt.Errorf("querying %s analytics models: %w", s.name, err)
		}
		defer rows.Close()
		for rows.Next() {
			var model string
			if err := rows.Scan(&model); err != nil {
				return fmt.Errorf("scanning %s analytics model: %w", s.name, err)
			}
			models[model] = true
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return db.SortedKeys(models), nil
}

func (s *Analytics) filteredModels(ctx context.Context, ids []string, f db.AnalyticsFilter) ([]string, error) {
	if len(ids) == 0 {
		return []string{}, nil
	}
	unique := analyticsdb.UniqueAnalyticsIDs(ids)
	filter := f.MessageScopeFilter()
	loc := analyticsLocation(f.Timezone)
	models := map[string]bool{}
	emit := func(model, timestamp string) {
		if len(filter.Models) > 0 {
			if _, ok := filter.Models[model]; !ok {
				return
			}
		}
		if analyticsMessageTimeMatches(timestamp, filter, loc) {
			models[model] = true
		}
	}
	err := s.backend.VisitSessionIDSets(ctx, unique, func(ctx context.Context, idSet string, args []any) error {
		rows, err := s.backend.QueryContext(ctx, analyticsModelTimesSQL(idSet), args...)
		if err != nil {
			return fmt.Errorf("querying %s filtered analytics models: %w", s.name, err)
		}
		defer rows.Close()
		return scanAnalyticsModelTimes(rows, s.name, s.backend.FormatTime, emit)
	})
	if err != nil {
		return nil, err
	}
	return db.SortedKeys(models), nil
}

func (s *Analytics) filteredToolCounts(ctx context.Context, ids []string, f db.AnalyticsFilter) (map[string]int, error) {
	counts := make(map[string]int, len(ids))
	if len(ids) == 0 {
		return counts, nil
	}
	filter := f.MessageScopeFilter()
	loc := analyticsLocation(f.Timezone)
	emit := func(id, model, timestamp string, count int) {
		if _, ok := filter.Models[model]; !ok {
			return
		}
		if analyticsMessageTimeMatches(timestamp, filter, loc) {
			counts[id] += count
		}
	}
	err := s.backend.VisitSessionIDSets(ctx, ids, func(ctx context.Context, idSet string, args []any) error {
		query, args := s.backend.ToolCountsSQL(idSet, args)
		rows, err := s.backend.QueryContext(ctx, query, args...)
		if err != nil {
			return fmt.Errorf("querying %s filtered analytics tool calls: %w", s.name, err)
		}
		defer rows.Close()
		return scanAnalyticsToolCounts(rows, s.name, s.backend.FormatTime, emit)
	})
	if err != nil {
		return nil, err
	}
	return counts, nil
}

func analyticsMessageTimeMatches(timestamp string, filter db.ScopeFilter, loc *time.Location) bool {
	if filter.DayOfWeek == nil && filter.Hour == nil {
		return true
	}
	t, ok := ParseAnalyticsTime(timestamp)
	return filter.MatchesDayHour(t.In(loc), ok)
}

func (s *Analytics) signalMessages(ctx context.Context, rows []analyticsdb.SignalRow, f db.AnalyticsFilter) (map[string][]analyticsdb.SignalMessage, error) {
	out := make(map[string][]analyticsdb.SignalMessage, len(rows))
	if len(rows) == 0 {
		return out, nil
	}
	ids := make([]string, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, row.ID)
	}
	if strings.TrimSpace(f.Model) != "" {
		scope, err := s.ResolveMessageScope(ctx, ids, f, true)
		if err != nil {
			return nil, err
		}
		for id, scopedRows := range scope {
			for _, row := range scopedRows {
				out[id] = append(out[id], analyticsdb.SignalMessage{
					SessionID:     row.SessionID,
					Ordinal:       row.Ordinal,
					Role:          row.Role,
					SourceSubtype: row.SourceSubtype,
					Content:       row.Content,
					Timestamp:     row.Timestamp,
					IsSystem:      row.IsSystem,
					HasToolUse:    row.HasToolUse,
				})
			}
		}
		return out, nil
	}
	err := s.visitSignalMessages(ctx, ids, func(row analyticsdb.SignalMessage) {
		out[row.SessionID] = append(out[row.SessionID], row)
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Analytics) visitSignalMessages(ctx context.Context, ids []string, emit func(analyticsdb.SignalMessage)) error {
	query, args := analyticsSignalMessagesSQL(ids)
	rows, err := s.backend.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("querying %s signal messages: %w", s.name, err)
	}
	defer rows.Close()
	return scanAnalyticsSignalMessages(rows, s.name, s.backend.FormatTime, emit)
}
