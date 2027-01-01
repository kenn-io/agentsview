package service

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"slices"
	"strings"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/evener"
)

// RooCode and legacy Kilo mark context-management events as boundaries.
var compactionExcludedAgents = [...]string{string(parser.AgentRooCode), string(parser.AgentKiloLegacy)}

const (
	DefaultCompactionSessionLimit = 20
	MaxCompactionSessionLimit     = 100
)

type CompactionSummariesRequest struct {
	SessionID        string   `json:"session_id,omitempty"`
	ActiveSince      string   `json:"active_since,omitempty"`
	Cursor           string   `json:"cursor,omitempty"`
	Limit            int      `json:"limit,omitempty"`
	IncludeAutomated *bool    `json:"include_automated,omitempty"`
	IncludeOneShot   *bool    `json:"include_one_shot,omitempty"`
	IncludeChildren  *bool    `json:"include_children,omitempty"`
	ExcludeLabels    []string `json:"exclude_labels,omitempty"`
	LatestOnly       bool     `json:"latest_only,omitzero"`
	MaxBytes         int      `json:"max_bytes,omitzero"`
	// FinalByteLimit can lower MaxBytes to account for warnings raised during reads.
	FinalByteLimit func(context.Context) int `json:"-"`
}

type CompactionSummary struct {
	SessionID string `json:"session_id"`
	Ordinal   int    `json:"ordinal"`
	Timestamp string `json:"timestamp"`
	Content   string `json:"content"`
}

type CompactionSummariesResult struct {
	Summaries       []CompactionSummary   `json:"summaries"`
	Ambiguous       []CompactionAmbiguity `json:"ambiguous,omitempty"`
	NextCursor      string                `json:"next_cursor,omitempty"`
	Truncated       bool                  `json:"truncated,omitempty,omitzero"`
	OmittedSessions []string              `json:"omitted_sessions,omitempty"`
}

type CompactionAmbiguity struct {
	SessionID string `json:"session_id"`
	Ordinal   int    `json:"ordinal"`
}

// Validate checks the selection before callers resolve a session ID.
func (req CompactionSummariesRequest) Validate() error {
	if (req.SessionID == "") == (req.ActiveSince == "") {
		return errors.New("provide exactly one of session_id or active_since")
	}
	if req.SessionID != "" {
		switch {
		case req.Cursor != "":
			return errors.New("cursor requires active_since")
		case req.IncludeAutomated != nil:
			return errors.New("include_automated requires active_since")
		case req.IncludeOneShot != nil:
			return errors.New("include_one_shot requires active_since")
		case req.IncludeChildren != nil:
			return errors.New("include_children requires active_since")
		case req.ExcludeLabels != nil:
			return errors.New("exclude_labels requires active_since")
		case req.LatestOnly:
			return errors.New("latest_only requires active_since")
		case req.MaxBytes != 0:
			return errors.New("max_bytes requires active_since")
		}
	}
	if req.Limit < 0 {
		return errors.New("limit must be 0 or more")
	}
	if req.MaxBytes < 0 {
		return errors.New("max_bytes must be 0 or more")
	}
	return nil
}

func CompactionSummaries(ctx context.Context, svc SessionService, req CompactionSummariesRequest) (CompactionSummariesResult, error) {
	return compactionSummaries(ctx, svc, req, db.MaxMessageLimit)
}

func compactionSummaries(ctx context.Context, svc SessionService, req CompactionSummariesRequest, messagePageSize int) (CompactionSummariesResult, error) {
	out := CompactionSummariesResult{Summaries: []CompactionSummary{}}
	if err := req.Validate(); err != nil {
		return out, err
	}
	excluded, err := db.LabelFilterValues(req.ExcludeLabels)
	if err != nil {
		return out, err
	}
	limit := req.Limit
	if limit == 0 {
		limit = DefaultCompactionSessionLimit
	}
	limit = min(limit, MaxCompactionSessionLimit)
	if checker, ok := svc.(interface{ CheckCompactionSummaries(context.Context) error }); ok {
		if err := checker.CheckCompactionSummaries(ctx); err != nil {
			return out, err
		}
	}
	var sessions []db.Session
	if req.SessionID != "" {
		detail, err := svc.Get(ctx, req.SessionID)
		if err != nil {
			return out, err
		}
		if detail == nil {
			return out, ErrSessionNotFound
		}
		sessions = []db.Session{detail.Session}
	} else {
		page, err := svc.List(ctx, ListFilter{
			ActiveSince: req.ActiveSince, Cursor: req.Cursor, Limit: limit, Flat: true,
			OneShotFilterSet: true, AutomatedFilterSet: true,
			IncludeOneShot:   req.IncludeOneShot == nil || *req.IncludeOneShot,
			IncludeAutomated: req.IncludeAutomated == nil || *req.IncludeAutomated,
			IncludeChildren:  req.IncludeChildren == nil || *req.IncludeChildren,
			RequireLabels:    len(req.ExcludeLabels) > 0,
		})
		if err != nil {
			return out, err
		}
		out.NextCursor = page.NextCursor
		sessions = page.Sessions
	}
	budget := compactionBudget{maxBytes: req.MaxBytes}
	for _, session := range sessions {
		if slices.Contains(compactionExcludedAgents[:], session.Agent) || slices.ContainsFunc(excluded, func(label string) bool {
			return slices.Contains(session.Labels, label)
		}) {
			continue
		}
		start, labels := len(out.Summaries), len(out.Ambiguous)
		if err := readCompactionSession(ctx, svc, session, req.LatestOnly, messagePageSize, &out); err != nil {
			return out, err
		}
		if req.MaxBytes > 0 {
			budget.record(&out, start, labels)
		}
	}
	if req.FinalByteLimit != nil {
		budget.maxBytes = min(budget.maxBytes, req.FinalByteLimit(ctx))
	}
	budget.finish(&out)
	return out, nil
}

func readCompactionSession(ctx context.Context, svc SessionService, session db.Session, latestOnly bool, pageSize int, out *CompactionSummariesResult) error {
	filter := MessageFilter{From: new(0), Direction: "asc", Limit: pageSize, CompactBoundaryOnly: true}
	if latestOnly {
		filter.From, filter.Direction = nil, "desc"
	}
	start := len(out.Summaries)
	for {
		page, err := svc.Messages(ctx, session.ID, filter)
		if err != nil {
			return err
		}
		for _, m := range page.Messages {
			appendCompactionSummary(out, session, m)
			// After truncation we only need to know whether to report this ID.
			if (latestOnly || out.Truncated) && len(out.Summaries) > start {
				return nil
			}
		}
		if len(page.Messages) < filter.Limit {
			return nil
		}
		last := page.Messages[len(page.Messages)-1].Ordinal
		if latestOnly {
			if last <= 0 || (filter.From != nil && last > *filter.From) {
				return nil
			}
			filter.From = new(last - 1)
		} else {
			filter.From = new(last + 1)
		}
	}
}

// Save the end and encoded size of each complete prefix. Adding omitted IDs
// can displace a session that fit before the page was truncated.
type compactionBudget struct {
	maxBytes int
	ids      []string
	prefixes []compactionPrefix
	optional []compactionLabels
}

type compactionPrefix struct{ summaries, ambiguous, size int }

// Labels from sessions without a summary get only the remaining budget.
// Keep their position among the labels of sessions with summaries.
type compactionLabels struct {
	at   int
	rows []CompactionAmbiguity
}

// Match the MCP SDK's HTML and JavaScript escaping, which also bounds CLI JSON.
// A value that does not encode counts as too large, so it is never sent.
func compactionJSONSize(v any) int {
	data, err := json.Marshal(v, jsontext.EscapeForHTML(true), jsontext.EscapeForJS(true), jsontext.AllowInvalidUTF8(true))
	if err != nil {
		return 1 << 30
	}
	return len(data)
}

func (b *compactionBudget) record(out *CompactionSummariesResult, start, labels int) {
	if len(out.Summaries) == start {
		if len(out.Ambiguous) > labels {
			b.optional = append(b.optional, compactionLabels{labels, slices.Clone(out.Ambiguous[labels:])})
			out.Ambiguous = out.Ambiguous[:labels]
		}
		return
	}
	b.ids = append(b.ids, out.Summaries[start].SessionID)
	if !out.Truncated {
		// Count just the array contents; finish measures the empty array and envelope.
		size := compactionJSONSize(out.Summaries[start:]) - len("[]")
		if start > 0 {
			size += b.prefixes[len(b.prefixes)-1].size + 1 // separating comma
		}
		out.Truncated = size > b.maxBytes
		if !out.Truncated || start == 0 {
			b.prefixes = append(b.prefixes, compactionPrefix{len(out.Summaries), len(out.Ambiguous), size})
			return
		}
	}
	out.Summaries = slices.Delete(out.Summaries, start, len(out.Summaries))
	out.Ambiguous = out.Ambiguous[:labels]
}

func (b *compactionBudget) finish(out *CompactionSummariesResult) {
	if len(b.ids) == 0 && len(b.optional) == 0 {
		return
	}
	envelope := *out
	envelope.Summaries = []CompactionSummary{}
	for n := len(b.prefixes); n >= 0; n-- {
		var prefix compactionPrefix
		if n > 0 {
			prefix = b.prefixes[n-1]
		}
		envelope.Ambiguous = out.Ambiguous[:prefix.ambiguous]
		if n < len(b.ids) {
			envelope.OmittedSessions = b.ids[n:]
		}
		// Reserve the truncation flag until all standalone labels fit.
		envelope.Truncated = n < len(b.ids) || len(b.optional) > 0
		if prefix.size+compactionJSONSize(envelope) > b.maxBytes {
			if n > 1 {
				continue
			}
			// Only the first session with summaries can exceed the budget.
			envelope.Truncated = true
		} else if len(b.optional) > 0 {
			b.addLabels(&envelope, b.maxBytes-prefix.size)
		}
		envelope.Summaries = slices.Delete(out.Summaries, prefix.summaries, len(out.Summaries))
		*out = envelope
		return
	}
}

func (b *compactionBudget) addLabels(envelope *CompactionSummariesResult, limit int) {
	inserted := 0
	truncated := len(envelope.OmittedSessions) > 0
	for i, group := range b.optional {
		at := min(group.at+inserted, len(envelope.Ambiguous))
		envelope.Truncated = truncated || i < len(b.optional)-1
		envelope.Ambiguous = slices.Insert(envelope.Ambiguous, at, group.rows...)
		if compactionJSONSize(envelope) > limit {
			envelope.Ambiguous = slices.Delete(envelope.Ambiguous, at, at+len(group.rows))
			truncated = true
		} else {
			inserted += len(group.rows)
		}
	}
	envelope.Truncated = truncated
}

func appendCompactionSummary(out *CompactionSummariesResult, session db.Session, m db.Message) {
	if !m.IsCompactBoundary || strings.TrimSpace(m.Content) == "" {
		return
	}
	if session.Agent == string(parser.AgentEvener) {
		if m.SourceType == evener.EvenerEmptyCompactionSourceType {
			return
		}
		if (m.SourceSubtype == "SUMMARY" || m.SourceSubtype == "CHECKPOINT") && m.Content == "["+m.SourceSubtype+"]" && m.SourceType != evener.EvenerLiteralCompactionSourceType {
			out.Ambiguous = append(out.Ambiguous, CompactionAmbiguity{SessionID: session.ID, Ordinal: m.Ordinal})
			return
		}
	}
	out.Summaries = append(out.Summaries, CompactionSummary{SessionID: session.ID, Ordinal: m.Ordinal, Timestamp: m.Timestamp, Content: m.Content})
}
