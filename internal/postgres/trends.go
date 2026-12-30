package postgres

import (
	"context"
	"fmt"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/analyticsdb"
	"go.kenn.io/agentsview/internal/db/searchdb"
)

func (s *Store) GetTrendsTerms(
	ctx context.Context,
	f db.AnalyticsFilter,
	terms []analyticsdb.TrendTermInput,
	granularity string,
) (analyticsdb.TrendsTermsResponse, error) {
	variant, err := analyticsdb.TrendsKeptVariant(terms, granularity)
	if err != nil {
		return analyticsdb.TrendsTermsResponse{}, err
	}
	return keptAnalytics(ctx, s, "trends|"+variant, f, func(ctx context.Context, f db.AnalyticsFilter) (analyticsdb.TrendsTermsResponse, error) {
		return s.loadTrendsTerms(ctx, f, terms, granularity)
	})
}

func (s *Store) loadTrendsTerms(ctx context.Context, f db.AnalyticsFilter, terms []analyticsdb.TrendTermInput, granularity string) (analyticsdb.TrendsTermsResponse, error) {
	if granularity == "" {
		granularity = "week"
	}
	if result, handled, err := analyticsdb.TrendsFromParts(ctx, &s.trendsDisk, s.trendsIdentity, f, terms, granularity, s); handled {
		return result, err
	}
	acc := analyticsdb.NewTrendWorkers(ctx, f.From, f.To, granularity, terms)
	defer func() {
		if acc != nil {
			_, _ = acc.Finish()
		}
	}()
	loc := analyticsLocation(f)
	pb := &paramBuilder{}
	preds := []string{buildAnalyticsWhereWithDate(
		f.TrendsSessionFilter(), "", pb, false, "s.id", s.sessionDialect(),
	)}
	if sessionWindow := pgTrendSessionWindow(f); sessionWindow != "" {
		preds = append(preds, "s.id IN (SELECT sessions.id FROM sessions WHERE "+sessionWindow+")")
	}
	flt := f.MessageScopeFilter()
	modelFiltering := len(flt.Models) > 0
	content := "CASE WHEN m.role = 'user' THEN COALESCE(m.dialogue_text, m.content) ELSE m.content END"
	if inWindow := pgAnalyticsMessageWindowLiteral(f, "COALESCE(m.timestamp, s.started_at, s.created_at)"); inWindow != "" {
		rowWindow := inWindow
		if modelFiltering {
			content = "CASE WHEN " + inWindow + " THEN " + content + " ELSE '' END"
			rowWindow = "(" + inWindow + " OR m.role = 'assistant')"
		}
		preds = append(preds, rowWindow)
	}
	// A model filter credits a prompt to the next assistant reply, so the
	// scope reducer needs rows in order. Without one, rows count on their
	// own, and the sort spills to disk on large ranges.
	tail := ""
	if modelFiltering {
		tail = `
		ORDER BY m.session_id, m.ordinal`
	}
	columns := content + `, COALESCE(m.timestamp, s.started_at, s.created_at)`
	if modelFiltering {
		columns = `m.session_id, m.ordinal, m.role, m.is_system,
			m.model, ` + content + `,
			COALESCE(TO_CHAR(m.timestamp AT TIME ZONE 'UTC',
				'YYYY-MM-DD"T"HH24:MI:SS"Z"'), ''),
			COALESCE(TO_CHAR(s.started_at AT TIME ZONE 'UTC',
				'YYYY-MM-DD"T"HH24:MI:SS"Z"'), ''),
			COALESCE(TO_CHAR(s.created_at AT TIME ZONE 'UTC',
				'YYYY-MM-DD"T"HH24:MI:SS"Z"'), '')`
	}
	query := `SELECT ` + columns + `
		FROM sessions s
		JOIN messages m ON m.session_id = s.id
		WHERE ` + strings.Join(preds, " AND ") + `
			AND m.role IN ('user', 'assistant')
			AND m.is_system = FALSE
			AND ` + searchdb.PostgresSystemPrefixSQL("m.content", "m.role") + tail

	rows, err := s.pg.QueryContext(ctx, query, pb.args...)
	if err != nil {
		return analyticsdb.TrendsTermsResponse{}, fmt.Errorf("querying trends terms: %w", err)
	}
	defer rows.Close()

	type trendRow struct {
		sessionID string
		role      string
		isSystem  bool
		model     string
		content   string
		msgTS     string
		startedAt string
		createdAt string
	}
	emit := func(m searchdb.ScopedMessage) {
		if m.HasLocalTime {
			acc.Add(m.Content, m.LocalTime)
		}
	}
	reducer := searchdb.NewScopeReducer(flt, emit)

	for rows.Next() {
		var row trendRow
		var ordinal int
		if !modelFiltering {
			var timestamp *time.Time
			if err := rows.Scan(&row.content, &timestamp); err != nil {
				return analyticsdb.TrendsTermsResponse{}, fmt.Errorf("scanning trends term row: %w", err)
			}
			if timestamp != nil {
				local := timestamp.In(loc)
				if flt.MatchesDayHour(local, true) {
					acc.Add(row.content, local)
				}
			}
			continue
		}
		if err := rows.Scan(
			&row.sessionID, &ordinal, &row.role, &row.isSystem, &row.model,
			&row.content, &row.msgTS, &row.startedAt, &row.createdAt,
		); err != nil {
			return analyticsdb.TrendsTermsResponse{}, fmt.Errorf("scanning trends term row: %w", err)
		}

		msgTime, has := trendMessageLocalTime(row.msgTS, row.startedAt, row.createdAt, loc)
		if err := reducer.Push(searchdb.MessageInput{
			SessionID:    row.sessionID,
			Ordinal:      ordinal,
			Role:         row.role,
			Model:        row.model,
			IsSystem:     row.isSystem,
			Timestamp:    row.msgTS,
			LocalTime:    msgTime,
			HasLocalTime: has,
			Content:      row.content,
		}); err != nil {
			return analyticsdb.TrendsTermsResponse{}, err
		}
	}
	if err := rows.Err(); err != nil {
		return analyticsdb.TrendsTermsResponse{}, fmt.Errorf("iterating trends term rows: %w", err)
	}

	response, err := acc.Finish()
	acc = nil
	return response, err
}

func trendMessageLocalTime(
	messageTS string,
	startedAt string,
	createdAt string,
	loc *time.Location,
) (time.Time, bool) {
	for _, ts := range []string{messageTS, startedAt, createdAt} {
		if t, ok := db.LocalTime(ts, loc); ok {
			return t, true
		}
	}
	return time.Time{}, false
}
