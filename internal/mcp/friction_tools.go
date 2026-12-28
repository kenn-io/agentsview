package mcp

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"go.kenn.io/agentsview/internal/db/frictiondb"
	"go.kenn.io/agentsview/internal/service"
)

const (
	defaultFrictionPatternLimit = 20
	maxFrictionPatternLimit     = 100
)

// --- get_friction_digest ---

type frictionDigestIn struct {
	Date   string `json:"date,omitempty" jsonschema:"Digest date (YYYY-MM-DD). Defaults to the latest digest."`
	Format string `json:"format,omitempty" jsonschema:"markdown (default) or summary (the counts-only JSON object)."`
}

type frictionDigestOut struct {
	Date     string         `json:"date"`
	Timezone string         `json:"timezone"`
	Revision int            `json:"revision"`
	Format   string         `json:"format"`
	Markdown string         `json:"markdown,omitempty"`
	Summary  map[string]any `json:"summary,omitempty"`
	WebURL   string         `json:"web_url,omitempty" jsonschema:"Friction Log page for this digest; use this URL when linking to it."`
}

func (t *toolset) frictionDigest(
	ctx context.Context, _ *mcp.CallToolRequest, in frictionDigestIn,
) (*mcp.CallToolResult, frictionDigestOut, error) {
	fs, ok := t.svc.(service.FrictionService)
	if !ok {
		return nil, frictionDigestOut{}, errors.New("friction digests are not available from this backend")
	}
	format := cmp.Or(in.Format, "markdown")
	if format != "markdown" && format != "summary" {
		return nil, frictionDigestOut{}, errors.New("format must be markdown or summary")
	}
	view, err := fs.FrictionDigest(ctx, in.Date)
	if errors.Is(err, service.ErrFrictionDigestNotFound) {
		if in.Date == "" {
			return nil, frictionDigestOut{}, errors.New("no friction digests have been built yet")
		}
		return nil, frictionDigestOut{}, fmt.Errorf("no friction digest for %s", in.Date)
	}
	if err != nil {
		return nil, frictionDigestOut{}, err
	}
	out := frictionDigestOut{
		Date: view.Date, Timezone: view.Timezone, Revision: view.Revision,
		Format: format, WebURL: view.WebURL,
	}
	if format == "markdown" {
		out.Markdown = view.Markdown
		return nil, out, nil
	}
	if err := json.Unmarshal(view.Summary, &out.Summary); err != nil {
		return nil, frictionDigestOut{}, fmt.Errorf("decoding friction summary: %w", err)
	}
	return nil, out, nil
}

// --- list_friction_patterns ---

type listFrictionPatternsIn struct {
	Cursor string `json:"cursor,omitempty" jsonschema:"From next_cursor."`
	Kind   string `json:"kind,omitempty" jsonschema:"correction, error, workaround, deferral, pattern, frustration or interruption."`
	Since  string `json:"since,omitempty" jsonschema:"Only patterns last seen on or after this date (YYYY-MM-DD)."`
	Limit  int    `json:"limit,omitempty" jsonschema:"Maximum patterns (default 20, max 100)."`
}

type frictionPatternOut struct {
	Fingerprint     string                      `json:"fingerprint"`
	Kind            string                      `json:"kind"`
	Title           string                      `json:"title"`
	FirstSeenDate   string                      `json:"first_seen_date"`
	LastSeenDate    string                      `json:"last_seen_date"`
	OccurrenceCount int                         `json:"occurrence_count"`
	SessionCount    int                         `json:"session_count"`
	LastSessionID   string                      `json:"last_session_id"`
	LastOrdinal     *int                        `json:"last_ordinal,omitempty"`
	WebURL          string                      `json:"web_url,omitempty" jsonschema:"Browser URL for the most recent occurrence; use this URL when linking to it."`
	Issue           *service.FrictionIssueView  `json:"issue,omitempty" jsonschema:"Kata issue filed or linked for this pattern; Kata owns its status."`
	Filing          *service.FrictionFilingView `json:"filing,omitempty" jsonschema:"Why automatic filing has not linked this pattern: state retry, needs_person or paused."`
}

type listFrictionPatternsOut struct {
	NextCursor string               `json:"next_cursor,omitempty"`
	Patterns   []frictionPatternOut `json:"patterns"`
}

func (t *toolset) listFrictionPatterns(
	ctx context.Context, _ *mcp.CallToolRequest, in listFrictionPatternsIn,
) (*mcp.CallToolResult, listFrictionPatternsOut, error) {
	fs, ok := t.svc.(service.FrictionService)
	if !ok {
		return nil, listFrictionPatternsOut{}, errors.New("friction patterns are not available from this backend")
	}
	page, err := fs.FrictionPatterns(ctx, service.FrictionPatternFilter{
		Kind: in.Kind, Since: in.Since, Cursor: in.Cursor,
		Limit: clampLimit(in.Limit, defaultFrictionPatternLimit, maxFrictionPatternLimit),
	})
	if err != nil {
		return nil, listFrictionPatternsOut{}, err
	}
	out := listFrictionPatternsOut{NextCursor: page.NextCursor, Patterns: make([]frictionPatternOut, 0, len(page.Patterns))}
	for _, v := range page.Patterns {
		out.Patterns = append(out.Patterns, frictionPatternOut{
			Fingerprint: v.Fingerprint, Kind: v.Kind, Title: v.Title,
			FirstSeenDate: v.FirstSeenDate, LastSeenDate: v.LastSeenDate,
			OccurrenceCount: v.OccurrenceCount, SessionCount: v.SessionCount,
			LastSessionID: v.LastSubjectID, LastOrdinal: v.LastOrdinal,
			WebURL: v.LastSessionURL, Issue: v.Issue, Filing: v.Filing,
		})
	}
	return nil, out, nil
}

// --- list_friction_error_groups ---

type listFrictionErrorGroupsIn struct {
	SessionID string `json:"session_id,omitempty" jsonschema:"Only count calls in this session."`
	Limit     int    `json:"limit,omitempty" jsonschema:"Maximum groups (default 20, max 100)."`
}

type listFrictionErrorGroupsOut struct {
	Groups []frictiondb.FrictionErrorGroup `json:"groups"`
}

func (t *toolset) listFrictionErrorGroups(
	ctx context.Context, _ *mcp.CallToolRequest, in listFrictionErrorGroupsIn,
) (*mcp.CallToolResult, listFrictionErrorGroupsOut, error) {
	fs, ok := t.svc.(service.FrictionService)
	if !ok {
		return nil, listFrictionErrorGroupsOut{}, errors.New("friction error groups are not available from this backend")
	}
	sessionID, err := t.resolveOptionalSessionID(ctx, in.SessionID)
	if err != nil {
		return nil, listFrictionErrorGroupsOut{}, err
	}
	groups, err := fs.FrictionErrorGroups(ctx, sessionID,
		clampLimit(in.Limit, defaultFrictionPatternLimit, maxFrictionPatternLimit))
	if err != nil {
		return nil, listFrictionErrorGroupsOut{}, err
	}
	if groups == nil {
		groups = []frictiondb.FrictionErrorGroup{}
	}
	return nil, listFrictionErrorGroupsOut{Groups: groups}, nil
}
