// ABOUTME: The MCP tools, implemented as thin adapters
// ABOUTME: over service.SessionService (the same seam the CLI and HTTP
// ABOUTME: handlers use).
package mcp

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/recalldb"
	"go.kenn.io/agentsview/internal/db/searchdb"
	"go.kenn.io/agentsview/internal/db/usagedb"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/money"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/secrets"
	"go.kenn.io/agentsview/internal/service"
	"go.kenn.io/agentsview/internal/servicehttp"
	"go.kenn.io/agentsview/internal/timeutil"
)

// toolset holds the dependencies shared by every tool handler. now is
// injectable so tests can control the self-reference exclusion window.
type toolset struct {
	svc     service.SessionService
	now     func() time.Time
	version string
}

func (t *toolset) clock() time.Time {
	if t.now != nil {
		return t.now()
	}
	return time.Now()
}

func toolTimezone(name string) (string, error) {
	if strings.TrimSpace(name) == "" {
		return timeutil.LocalTimezoneOrUTC(), nil
	}
	return db.NormalizeSessionTimezone(name)
}

// The service otherwise defaults the end date to today in UTC.
func (t *toolset) reportEnd(to, zone string) string {
	if to != "" {
		return to
	}
	return t.clock().In(db.LoadLocationOr(zone, time.UTC)).Format(time.DateOnly)
}

func strval(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// sessionActivity returns a session's most-recent activity timestamp,
// mirroring the DB's canonical activity expression: prefer ended_at, then
// started_at (each only when non-empty), then created_at. created_at is
// always set, so a freshly created/synced session with no parsed start/end
// is still treated as active rather than slipping past the self-reference
// guard.
func sessionActivity(s db.Session) string {
	if ts := strval(s.EndedAt); ts != "" {
		return ts
	}
	if ts := strval(s.StartedAt); ts != "" {
		return ts
	}
	return s.CreatedAt
}

func mcpBranchToken(project, branch string) (string, error) {
	tok, err := db.BranchFilterToken(project, branch)
	if errors.Is(err, db.ErrBranchWithoutProject) {
		return "", errors.New("git_branch requires project")
	}
	return tok, err
}

// isSystemMessage reports whether a message is system content that
// get_messages and the overview tail must never surface: the persisted
// is_system flag, or a legacy system prefix on a user message (the prefix
// rule catches older sessions parsed before is_system was backfilled).
func isSystemMessage(m db.Message) bool {
	return m.IsSystem || db.IsSystemPrefixed(m.Content, m.Role)
}

// lookupActivity returns a session's activity timestamp (ended_at, then
// started_at, then created_at) via the service, cached per call so each
// session is fetched at most once. ok is false when the lookup fails, so
// callers can pick their own fallback.
func (t *toolset) lookupActivity(
	ctx context.Context, id string, cache map[string]string,
) (string, bool) {
	if a, ok := cache[id]; ok {
		return a, true
	}
	if d, err := t.svc.Get(ctx, id); err == nil && d != nil {
		a := sessionActivity(d.Session)
		cache[id] = a
		return a, true
	}
	return "", false
}

// lookupSyncID sends a local Codex ID's raw UUID, since the server indexes an
// explicit sync of a full Codex ID even when it doesn't collect, while a raw
// UUID respects that setting.
func lookupSyncID(id string) string {
	host, _ := parser.StripHostPrefix(id)
	if def, ok := parser.AgentByPrefix(id); host == "" && ok && def.Type == parser.AgentCodex {
		return strings.TrimPrefix(id, def.IDPrefix)
	}
	return id
}

// resolveSession looks up a session by its full stored ID or by a raw
// UUID that matches exactly one stored ID. Missing and ambiguous IDs are
// errors.
func (t *toolset) resolveSession(
	ctx context.Context, id string,
) (*service.SessionDetail, error) {
	detail, err := t.svc.Get(ctx, id)
	if err != nil || detail != nil {
		return detail, err
	}
	ids, err := t.svc.FindSessionIDsByRawSuffix(ctx, id, 5)
	if errors.Is(err, db.ErrSessionTrashed) || errors.Is(err, service.ErrRawLookupAmbiguousEmpty) {
		return nil, fmt.Errorf("%w: %s", service.ErrSessionNotFound, id)
	}
	if err != nil {
		return nil, err
	}
	if len(ids) > 1 {
		return nil, fmt.Errorf(
			"ambiguous session UUID %q: up to five matches %q; use a full stored session ID", id, ids,
		)
	}
	if len(ids) == 1 {
		detail, err = t.svc.Get(ctx, ids[0])
		if err != nil {
			return nil, err
		}
	}
	if detail == nil {
		// The archive may not have indexed a session started minutes ago;
		// index it from its transcript if the server can read one.
		syncID := lookupSyncID(id)
		detail, err = t.svc.Sync(ctx, service.SyncInput{ID: syncID})
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		if detail != nil && syncID != id && detail.ID != id {
			detail = nil
		}
		if errors.Is(err, service.ErrSessionNotFound) || errors.Is(err, db.ErrReadOnly) {
			// The reason adds nothing to a plain miss.
			err = nil
		}
		if err != nil || detail == nil {
			return nil, errors.Join(fmt.Errorf("%w: %s", service.ErrSessionNotFound, id), err)
		}
	}
	return detail, nil
}

func (t *toolset) resolveOptionalSessionID(ctx context.Context, id string) (string, error) {
	if id == "" {
		return id, nil
	}
	detail, err := t.resolveSession(ctx, id)
	if errors.Is(err, service.ErrSessionNotFound) || errors.Is(err, service.ErrRawLookupUnsupported) {
		return id, nil
	}
	if err != nil {
		return "", err
	}
	return detail.ID, nil
}

// --- search_sessions ---

type searchSessionsIn struct {
	Timezone      string `json:"timezone,omitempty" jsonschema:"IANA time zone for dates, e.g. America/New_York. Default: the MCP server's local zone."`
	DateFrom      string `json:"date_from,omitempty" jsonschema:"Only sessions on or after this date (YYYY-MM-DD)."`
	DateTo        string `json:"date_to,omitempty" jsonschema:"Only sessions on or before this date (YYYY-MM-DD)."`
	Query         string `json:"query,omitempty" jsonschema:"Search terms; required unless session_id is set. Every term must appear (AND); quote the whole query for an exact phrase. Punctuation is handled safely."`
	SessionID     string `json:"session_id,omitempty" jsonschema:"Look up one session by its raw UUID, full stored session ID, or a T3 Code thread link or thread ID from this machine. Returns one metadata row, includes active sessions, and takes precedence over the other search arguments. Missing IDs and ambiguous raw UUIDs return errors."`
	Project       string `json:"project,omitempty" jsonschema:"Restrict to one project (repo/directory name)."`
	ProjectKey    string `json:"project_key,omitempty" jsonschema:"Key from resolve_project; replaces project."`
	Sort          string `json:"sort,omitempty" jsonschema:"relevance (default) or recency."`
	Limit         int    `json:"limit,omitempty" jsonschema:"Max results, default 10, max 30."`
	Cursor        int    `json:"cursor,omitempty" jsonschema:"Pagination cursor from a previous next_cursor."`
	IncludeActive bool   `json:"include_active,omitempty" jsonschema:"Include sessions active in the last 10 minutes, including this conversation. Default false."`
}

type sessionHit struct {
	WebURL       string `json:"web_url,omitempty" jsonschema:"Browser URL for this session; use this URL when linking to it."`
	SessionID    string `json:"session_id"`
	Project      string `json:"project,omitempty"`
	Agent        string `json:"agent"`
	Name         string `json:"name"`
	EndedAt      string `json:"ended_at"`
	Snippet      string `json:"snippet"`
	MatchOrdinal int    `json:"match_ordinal"`
}

type searchSessionsOut struct {
	Timezone       string                      `json:"timezone,omitempty"`
	Results        []sessionHit                `json:"results"`
	NextCursor     *int                        `json:"next_cursor,omitempty"`
	ExcludedActive int                         `json:"excluded_active,omitempty"`
	Hints          []service.ContentSearchHint `json:"hints,omitempty"`
}

func (t *toolset) searchSessions(
	ctx context.Context, _ *mcp.CallToolRequest, in searchSessionsIn,
) (*mcp.CallToolResult, searchSessionsOut, error) {
	if in.SessionID != "" {
		detail, err := t.resolveSession(ctx, in.SessionID)
		if err != nil {
			return nil, searchSessionsOut{}, err
		}
		row := toSessionRow(detail.Session)
		ended := row.EndedAt
		if ended == "" {
			ended = row.StartedAt
		}
		return nil, searchSessionsOut{Results: []sessionHit{{
			SessionID: row.SessionID,
			WebURL:    row.WebURL,
			Project:   row.Project,
			Agent:     row.Agent,
			Name:      row.Name,
			EndedAt:   ended,
		}}}, nil
	}
	zone, err := toolTimezone(in.Timezone)
	if err != nil {
		return nil, searchSessionsOut{}, err
	}
	res, err := t.svc.Search(ctx, service.SearchRequest{
		Timezone:   zone,
		DateFrom:   in.DateFrom,
		DateTo:     in.DateTo,
		Query:      in.Query,
		Project:    in.Project,
		ProjectKey: in.ProjectKey,
		Sort:       in.Sort,
		Cursor:     in.Cursor,
		Limit:      clampLimit(in.Limit, defaultSearchLimit, maxSearchLimit),
	})
	if err != nil {
		return nil, searchSessionsOut{}, err
	}
	now := t.clock()
	activity := make(map[string]string)
	out := searchSessionsOut{Timezone: zone, Results: make([]sessionHit, 0, len(res.Results))}
	var positions []int
	for i, r := range res.Results {
		if !in.IncludeActive {
			act := r.SessionEndedAt
			if act == "" {
				// Search results COALESCE only ended_at/started_at; a current,
				// timestampless session has an empty SessionEndedAt, so fall
				// back to created_at via a lookup like search_content does.
				if a, ok := t.lookupActivity(ctx, r.SessionID, activity); ok {
					act = a
				}
			}
			if isActiveSince(act, now) {
				out.ExcludedActive++
				continue
			}
		}
		name, _ := truncate(r.Name, nameMaxChars)
		positions = append(positions, i+1)
		out.Results = append(out.Results, sessionHit{
			SessionID:    r.SessionID,
			WebURL:       r.WebURL,
			Project:      r.Project,
			Agent:        r.Agent,
			Name:         name,
			EndedAt:      r.SessionEndedAt,
			Snippet:      r.Snippet,
			MatchOrdinal: r.Ordinal,
		})
	}
	if res.NextCursor > 0 && len(res.Results) > 0 {
		nc := res.NextCursor
		out.NextCursor = &nc
	}
	if !fitsResponse(ctx, out) {
		hits := out.Results
		n := fitPrefix(len(hits), func(n int) bool {
			if n == 0 {
				return true
			}
			consumed := positions[n-1]
			out.Results = hits[:n]
			out.NextCursor = new(max(in.Cursor, 0) + consumed)
			out.ExcludedActive = consumed - n
			return fitsResponse(ctx, out)
		})
		if n == 0 {
			return nil, searchSessionsOut{}, errRowTooLarge
		}
	}
	if len(out.Results) == 0 && out.ExcludedActive > 0 {
		message := fmt.Sprintf("Sessions active in the last %g minutes hidden from this page: %d. "+
			"Retry this request with include_active: true to see them; they may include your current conversation.",
			activeExclusionWindow.Minutes(), out.ExcludedActive)
		if out.NextCursor != nil {
			message += " To see later matches without including active sessions, pass next_cursor as cursor."
		}
		out.Hints = []service.ContentSearchHint{{
			Code:      "excluded_active",
			Message:   message,
			RetryWith: map[string]any{"include_active": true},
		}}
	}
	return nil, out, nil
}

// --- query_recall ---

type queryRecallIn struct {
	Query           string `json:"query" jsonschema:"Natural-language query over distilled recall entries."`
	Mode            string `json:"mode,omitempty" jsonschema:"Retrieval mode: lexical (default), vector, or hybrid."`
	Project         string `json:"project,omitempty" jsonschema:"Filter by project name."`
	CWD             string `json:"cwd,omitempty" jsonschema:"Filter by working directory."`
	GitBranch       string `json:"git_branch,omitempty" jsonschema:"Filter by git branch."`
	Agent           string `json:"agent,omitempty" jsonschema:"Filter by agent."`
	Type            string `json:"type,omitempty" jsonschema:"Filter by recall entry type."`
	Scope           string `json:"scope,omitempty" jsonschema:"Filter by recall scope."`
	ExtractorMethod string `json:"extractor_method,omitempty" jsonschema:"Filter by extractor method."`
	TrustedOnly     bool   `json:"trusted_only,omitempty" jsonschema:"Return only human-reviewed, transferable entries with verified provenance."`
	Limit           int    `json:"limit,omitempty" jsonschema:"Max results, default 10, max 30."`
}

type queryRecallOut struct {
	Mode        string                  `json:"mode"`
	QueryID     string                  `json:"query_id,omitempty"`
	Entries     []recalldb.RecallResult `json:"entries"`
	TrustedOnly bool                    `json:"trusted_only"`
}

func (t *toolset) queryRecall(
	ctx context.Context, _ *mcp.CallToolRequest, in queryRecallIn,
) (*mcp.CallToolResult, queryRecallOut, error) {
	result, err := t.svc.QueryRecallEntries(ctx, service.RecallQuery{
		Query: in.Query, Mode: in.Mode,
		Project: in.Project, CWD: in.CWD, GitBranch: in.GitBranch,
		Agent: in.Agent, Type: in.Type, Scope: in.Scope,
		ExtractorMethod: in.ExtractorMethod, TrustedOnly: in.TrustedOnly,
		Limit:         clampLimit(in.Limit, defaultSearchLimit, maxSearchLimit),
		SkipRecording: true,
	})
	if err != nil {
		return nil, queryRecallOut{}, err
	}
	return nil, queryRecallOut{
		Mode: result.Mode, QueryID: result.QueryID,
		Entries: result.RecallEntries, TrustedOnly: result.TrustedOnly,
	}, nil
}

type listRecallIn struct {
	UpdatedSince    string `json:"updated_since,omitempty" jsonschema:"Include entries updated at or after this RFC3339 timestamp."`
	CreatedSince    string `json:"created_since,omitempty" jsonschema:"Include entries created at or after this RFC3339 timestamp."`
	Project         string `json:"project,omitempty"`
	CWD             string `json:"cwd,omitempty"`
	GitBranch       string `json:"git_branch,omitempty"`
	Agent           string `json:"agent,omitempty"`
	Type            string `json:"type,omitempty"`
	Scope           string `json:"scope,omitempty"`
	Status          string `json:"status,omitempty"`
	ExtractorMethod string `json:"extractor_method,omitempty"`
	SourceSessionID string `json:"source_session_id,omitempty" jsonschema:"Filter by full session ID or unique raw UUID. An unindexed ID is indexed from its transcript if one exists, else used as given, as is a trashed ID."`
	SourceRunID     string `json:"source_run_id,omitempty"`
	TrustedOnly     bool   `json:"trusted_only,omitempty"`
	Cursor          string `json:"cursor,omitempty" jsonschema:"Cursor from a previous next_cursor."`
	Limit           int    `json:"limit,omitempty" jsonschema:"Max results, default 20, max 100."`
}

type listRecallOut struct {
	Entries     []recalldb.RecallEntry `json:"entries"`
	TrustedOnly bool                   `json:"trusted_only"`
	NextCursor  string                 `json:"next_cursor,omitempty"`
}

func (t *toolset) listRecall(ctx context.Context, _ *mcp.CallToolRequest, in listRecallIn) (*mcp.CallToolResult, listRecallOut, error) {
	id, err := t.resolveOptionalSessionID(ctx, in.SourceSessionID)
	if err != nil {
		return nil, listRecallOut{}, err
	}
	result, err := t.svc.ListRecallEntries(ctx, service.RecallFilter{
		UpdatedSince: in.UpdatedSince, CreatedSince: in.CreatedSince, Project: in.Project,
		CWD: in.CWD, GitBranch: in.GitBranch, Agent: in.Agent, Type: in.Type,
		Scope: in.Scope, Status: in.Status, ExtractorMethod: in.ExtractorMethod,
		SourceSessionID: id, SourceRunID: in.SourceRunID, TrustedOnly: in.TrustedOnly, Cursor: in.Cursor,
		Limit: clampLimit(in.Limit, defaultListLimit, maxListLimit),
	})
	if err != nil {
		return nil, listRecallOut{}, err
	}
	entries := make([]recalldb.RecallEntry, 0, len(result.RecallEntries))
	for _, entry := range result.RecallEntries {
		entries = append(entries, entry.RecallEntry)
	}
	return nil, listRecallOut{Entries: entries, TrustedOnly: result.TrustedOnly, NextCursor: result.NextCursor}, nil
}

// --- list_sessions ---

type listSessionsIn struct {
	Timezone         string   `json:"timezone,omitempty" jsonschema:"IANA time zone for dates, e.g. America/New_York. Default: the MCP server's local zone."`
	Project          string   `json:"project,omitempty" jsonschema:"Filter by project name."`
	ProjectKey       string   `json:"project_key,omitempty" jsonschema:"Key from resolve_project; replaces project."`
	Agent            string   `json:"agent,omitempty" jsonschema:"Filter by agent (e.g. claude, codex, gemini, antigravity)."`
	Machine          string   `json:"machine,omitempty" jsonschema:"Exact ID or alias, comma-separated IDs or aliases, or one unique whole display name. IDs and aliases take precedence; unknown or ambiguous selectors return an error."`
	GitBranch        string   `json:"git_branch,omitempty" jsonschema:"Filter by git branch name. Requires project or project_key; the branch is scoped to that project."`
	DateFrom         string   `json:"date_from,omitempty" jsonschema:"Only sessions on or after this date (YYYY-MM-DD)."`
	DateTo           string   `json:"date_to,omitempty" jsonschema:"Only sessions on or before this date (YYYY-MM-DD)."`
	ActiveSince      string   `json:"active_since,omitempty" jsonschema:"Only sessions active since this RFC3339 timestamp."`
	IncludeOneShot   *bool    `json:"include_one_shot,omitempty" jsonschema:"Include one-shot sessions (a single user message). Default false."`
	IncludeAutomated *bool    `json:"include_automated,omitempty" jsonschema:"Include automated runs identified by roborev tags or matching prompt patterns. Default false."`
	IncludeChildren  *bool    `json:"include_children,omitempty" jsonschema:"Include child sessions."`
	Labels           []string `json:"labels,omitempty" jsonschema:"Only sessions carrying every one of these exact labels, such as ticket=example."`
	Model            string   `json:"model,omitempty" jsonschema:"Exact model name, e.g. gpt-6.1-sol. Matches any time in the session; date filters select by session activity."`
	PR               string   `json:"pr,omitempty" jsonschema:"Only sessions linked to a pull request: owner/repo, owner/repo#123, or github.com::owner/repo#123. Includes URLs in user prompts; a mention does not mean work was done on the PR."`
	Limit            int      `json:"limit,omitempty" jsonschema:"Max results, default 20, max 100."`
	Cursor           string   `json:"cursor,omitempty" jsonschema:"Pagination cursor from a previous next_cursor."`
}

type sessionRow struct {
	WebURL           string      `json:"web_url,omitempty" jsonschema:"Browser URL for this session; use this URL when linking to it."`
	SessionID        string      `json:"session_id"`
	Project          string      `json:"project,omitempty"`
	Machine          string      `json:"machine,omitempty"`
	Agent            string      `json:"agent"`
	Name             string      `json:"name"`
	StartedAt        string      `json:"started_at"`
	EndedAt          string      `json:"ended_at"`
	MessageCount     int         `json:"message_count" jsonschema:"Total stored messages across all roles, including system messages. get_messages always drops system messages, so no roles filter makes its returned count match this; reconcile instead via message_count = returned + filtered summed over a full get_messages pagination sweep."`
	UserMessageCount int         `json:"user_message_count" jsonschema:"Stored user-role messages, excluding those flagged as system-injected."`
	OutputTokens     int64       `json:"output_tokens,omitempty"`
	Outcome          string      `json:"outcome,omitempty"`
	HealthGrade      string      `json:"health_grade,omitempty"`
	GitBranch        string      `json:"git_branch,omitempty"`
	ParentSessionID  string      `json:"parent_session_id,omitempty"`
	ForkedFromID     string      `json:"forked_from_session_id,omitempty" jsonschema:"Session this one forked from. Search it for history before the fork."`
	Labels           []string    `json:"labels,omitempty"`
	Models           []string    `json:"models,omitempty"`
	PullRequestCount int         `json:"pull_request_count"`
	PullRequests     []db.PRLink `json:"pull_requests,omitempty" jsonschema:"PR or MR links. Lists show three; page get_session_overview for all."`
}

type listSessionsOut struct {
	Timezone   string       `json:"timezone"`
	Sessions   []sessionRow `json:"sessions"`
	Total      int          `json:"total"`
	NextCursor string       `json:"next_cursor,omitempty"`
	// ModelsAvailable is false when the server is too old to report models.
	ModelsAvailable bool `json:"models_available"`
}

func (t *toolset) listSessions(
	ctx context.Context, _ *mcp.CallToolRequest, in listSessionsIn,
) (*mcp.CallToolResult, listSessionsOut, error) {
	zone, err := toolTimezone(in.Timezone)
	if err != nil {
		return nil, listSessionsOut{}, err
	}
	// A project_key already selects one project, so the plain branch name
	// narrows it to that branch.
	gitBranch := in.GitBranch
	// The service trims the key, so a blank key selects no project.
	if in.Project != "" || strings.TrimSpace(in.ProjectKey) == "" {
		gitBranch, err = mcpBranchToken(in.Project, in.GitBranch)
	}
	if err != nil {
		return nil, listSessionsOut{}, err
	}
	filter := service.ListFilter{
		Project:            in.Project,
		ProjectKey:         in.ProjectKey,
		Agent:              in.Agent,
		Machine:            in.Machine,
		GitBranch:          gitBranch,
		Timezone:           zone,
		DateFrom:           in.DateFrom,
		DateTo:             in.DateTo,
		ActiveSince:        in.ActiveSince,
		IncludeOneShot:     in.IncludeOneShot != nil && *in.IncludeOneShot,
		OneShotFilterSet:   in.IncludeOneShot != nil,
		IncludeAutomated:   in.IncludeAutomated != nil && *in.IncludeAutomated,
		AutomatedFilterSet: in.IncludeAutomated != nil,
		IncludeChildren:    in.IncludeChildren != nil && *in.IncludeChildren,
		Labels:             in.Labels,
		Model:              in.Model,
		PR:                 in.PR,
		Cursor:             in.Cursor,
		Limit:              clampLimit(in.Limit, defaultListLimit, maxListLimit),
	}
	for {
		res, err := t.svc.List(ctx, filter)
		if err != nil {
			return nil, listSessionsOut{}, err
		}
		out := listSessionsOut{
			Timezone:        zone,
			Sessions:        make([]sessionRow, 0, len(res.Sessions)),
			Total:           res.Total,
			NextCursor:      res.NextCursor,
			ModelsAvailable: res.ModelsAvailable,
		}
		for _, s := range res.Sessions {
			out.Sessions = append(out.Sessions, toSessionRow(s))
		}
		if fitsResponse(ctx, out) {
			return nil, out, nil
		}
		// Only the store can issue a continuation for the shorter page.
		rows := out.Sessions
		filter.Limit = fitPrefix(len(rows)-1, func(n int) bool {
			out.Sessions = rows[:n]
			return fitsResponse(ctx, out)
		})
		if filter.Limit == 0 {
			return nil, listSessionsOut{}, errRowTooLarge
		}
	}
}

func toSessionRow(s db.Session) sessionRow {
	name := strval(s.DisplayName)
	if name == "" {
		name = strval(s.FirstMessage)
	}
	name, _ = truncate(secrets.Redact(name), nameMaxChars)
	return sessionRow{
		SessionID:        s.ID,
		WebURL:           s.WebURL,
		Project:          s.Project,
		Machine:          s.Machine,
		Agent:            s.Agent,
		Name:             name,
		StartedAt:        strval(s.StartedAt),
		EndedAt:          strval(s.EndedAt),
		MessageCount:     s.MessageCount,
		UserMessageCount: s.UserMessageCount,
		OutputTokens:     int64(s.TotalOutputTokens),
		Outcome:          s.Outcome,
		HealthGrade:      strval(s.HealthGrade),
		GitBranch:        s.GitBranch,
		ParentSessionID:  strval(s.ParentSessionID),
		ForkedFromID:     s.ForkedFromSessionID,
		Labels:           s.Labels,
		Models:           s.Models,
		PullRequestCount: len(s.PRLinks),
		PullRequests:     s.PRLinks[:min(3, len(s.PRLinks))],
	}
}

// --- get_session_overview ---

type sessionOverviewIn struct {
	PullRequestsCursor int    `json:"pull_requests_cursor,omitempty" jsonschema:"Resume from pull_requests_next_cursor."`
	SessionID          string `json:"session_id" jsonschema:"Full session ID or unique raw UUID."`
}

type overviewMessage struct {
	Ordinal   int    `json:"ordinal"`
	Role      string `json:"role"`
	Content   string `json:"content"`
	Truncated bool   `json:"truncated,omitempty"`
}

type sessionOverviewOut struct {
	PullRequestsNextCursor *int              `json:"pull_requests_next_cursor,omitempty"`
	FirstMessageTruncated  bool              `json:"first_message_truncated,omitempty"`
	Session                sessionRow        `json:"session"`
	CWD                    string            `json:"cwd,omitempty"`
	IsAutomated            bool              `json:"is_automated"`
	FirstMessage           string            `json:"first_message"`
	LastMessages           []overviewMessage `json:"last_messages"`
	LastMessageAt          string            `json:"last_message_at,omitempty"`
	Status                 string            `json:"status" jsonschema:"possibly_working, waiting_on_user, ended, or unknown (can't tell)."`
	StatusGuess            string            `json:"status_guess,omitempty" jsonschema:"Why status is a guess."`
}

func (t *toolset) sessionOverview(
	ctx context.Context, _ *mcp.CallToolRequest, in sessionOverviewIn,
) (*mcp.CallToolResult, sessionOverviewOut, error) {
	detail, err := t.resolveSession(ctx, in.SessionID)
	if err != nil {
		return nil, sessionOverviewOut{}, err
	}
	out := sessionOverviewOut{
		Session:     toSessionRow(detail.Session),
		CWD:         detail.Cwd,
		IsAutomated: detail.IsAutomated,
	}
	out.FirstMessage, out.FirstMessageTruncated = truncate(strval(detail.FirstMessage), overviewMaxChars)
	// Tail of the conversation: how did it end? desc returns
	// newest-first; collect the newest few then restore chronological
	// order for display.
	filter := service.MessageFilter{Direction: "desc", Limit: overviewTailFetch}
	for {
		msgs, err := t.svc.Messages(ctx, detail.ID, filter)
		if err != nil {
			return nil, sessionOverviewOut{}, err
		}
		if filter.From == nil && len(msgs.Messages) > 0 {
			out.LastMessageAt = msgs.Messages[0].Timestamp
		}
		for _, m := range msgs.Messages {
			if isSystemMessage(m) || !roleAllowed(m.Role, nil) {
				continue
			}
			content, cut := truncate(m.Content, overviewMaxChars)
			out.LastMessages = append(out.LastMessages, overviewMessage{
				Ordinal: m.Ordinal, Role: m.Role, Content: content, Truncated: cut,
			})
			if len(out.LastMessages) == overviewLastMessages {
				break
			}
		}
		if len(out.LastMessages) == overviewLastMessages || len(msgs.Messages) < filter.Limit {
			break
		}
		last := msgs.Messages[len(msgs.Messages)-1].Ordinal
		if last == 0 {
			break
		}
		next := last - 1
		filter.From = &next
	}
	for i, j := 0, len(out.LastMessages)-1; i < j; i, j = i+1, j-1 {
		out.LastMessages[i], out.LastMessages[j] = out.LastMessages[j], out.LastMessages[i]
	}
	exited := false
	if n := len(out.LastMessages); n > 0 {
		last := out.LastMessages[n-1]
		exited = detail.Agent == string(parser.AgentClaude) &&
			last.Role == "user" && strings.TrimSpace(last.Content) == "/exit"
	}
	out.Status, out.StatusGuess = sessionStatus(
		strval(detail.TerminationStatus),
		sessionActivity(detail.Session),
		exited, replyState(detail.Session), t.clock(),
	)
	if in.PullRequestsCursor < 0 {
		return nil, sessionOverviewOut{}, errors.New("pull_requests_cursor must not be negative")
	}
	links := detail.PRLinks[min(in.PullRequestsCursor, len(detail.PRLinks)):]
	// Even a heavily escaped preview must leave a way to read every link.
	fitLinks := func(n int) bool {
		n = max(n, min(1, len(links)))
		out.Session.PullRequests = links[:n]
		out.PullRequestsNextCursor = nil
		if n < len(links) {
			out.PullRequestsNextCursor = new(in.PullRequestsCursor + n)
		}
		return fitsResponse(ctx, out)
	}
	fitPrefix(len(links), fitLinks)
	if !fitsResponse(ctx, out) {
		shorten := func(text *string, truncated *bool) {
			preview := fitText(*text, 1500, func(s string) any { return s })
			if len(preview) < len(*text) {
				*text, *truncated = preview, true
			}
		}
		shorten(&out.FirstMessage, &out.FirstMessageTruncated)
		for i := range out.LastMessages {
			msg := &out.LastMessages[i]
			shorten(&msg.Content, &msg.Truncated)
		}
		fitPrefix(len(links), fitLinks)
	}
	return nil, out, nil
}

// Whether anyone can answer a session whose turn finished.
const (
	userCanReply = iota
	nobodyCanReply
	replyUnclear
)

// replyState reports whether a session has a user to answer it. Claude's
// parser distinguishes sdk-cli workers from relayed human prompts, so a
// subagent can be trusted even without a parent. An automation pattern
// alone can also match a human prompt.
func replyState(s db.Session) int {
	switch {
	case s.RelationshipType == string(parser.RelSubagent),
		s.SpawnLinked(),
		db.IsAutomatedSessionMetadata(s.SessionKind, s.Entrypoint),
		s.SessionKind == parser.SessionKindNonInteractive:
		return nobodyCanReply
	case s.Entrypoint == "sdk-cli" && s.IsAutomated:
		return replyUnclear
	}
	return userCanReply
}

// sessionStatus judges whether a session may still be working from how
// its last turn stopped and how recent its last recorded activity is.
// No transcript records a process exit, so most answers are guesses.
func sessionStatus(
	termination, lastActivity string, exited bool, reply int, now time.Time,
) (status, guess string) {
	switch {
	case exited:
		return "ended", ""
	case termination == string(parser.TerminationAwaitingUser) && reply == nobodyCanReply:
		return "ended", "the run finished its turn with nobody to reply; background work may still be running"
	case termination == string(parser.TerminationAwaitingUser) && reply == replyUnclear:
		return "unknown", "the turn finished; it may be a finished automated run or a person waiting to reply"
	case termination == string(parser.TerminationAwaitingUser):
		return "waiting_on_user", "the turn finished; background work may still be running, or the run may be over"
	}
	recent := isActiveSince(lastActivity, now)
	switch {
	case recent && termination == string(parser.TerminationToolCallPending):
		return "possibly_working", "a tool call or turn is unfinished; it may be running or waiting for approval"
	case recent:
		return "possibly_working", "based only on how recent the last recorded activity is"
	}
	return "unknown", "it may be running, waiting for approval, or stopped"
}

// --- get_messages ---

type getMessagesIn struct {
	SessionID string `json:"session_id" jsonschema:"Full session ID or unique raw UUID."`
	From      *int   `json:"from,omitempty" jsonschema:"Ordinal to start from (e.g. match_ordinal from search_sessions). Ordinal 0 is a valid anchor (the first message). Mutually exclusive with around."`
	Direction string `json:"direction,omitempty" jsonschema:"asc (default, oldest first) or desc (newest first). Mutually exclusive with around."`
	Limit     int    `json:"limit,omitempty" jsonschema:"Max messages scanned, default 20, max 100. Filtering or the byte budget can return fewer. Around uses before/after instead."`
	// Around switches to a symmetric window centered on an ordinal instead
	// of linear pagination; it is mutually exclusive with From/Direction.
	Around             *int     `json:"around,omitempty" jsonschema:"Center a symmetric window on this ordinal (e.g. match_ordinal from search_content or search_sessions), instead of linear pagination. Mutually exclusive with from and direction."`
	Before             *int     `json:"before,omitempty" jsonschema:"Messages of context before the around anchor, default 5. Requires around; replaces limit on that path."`
	After              *int     `json:"after,omitempty" jsonschema:"Messages of context after the around anchor, default 5. Requires around; replaces limit on that path."`
	Roles              []string `json:"roles,omitempty" jsonschema:"Roles to include, e.g. tool. Default: user and assistant only. System messages are always excluded."`
	TextMode           string   `json:"text_mode,omitempty" jsonschema:"stored (default) returns archived text. visible omits thinking and tool renderings when classified, otherwise returns stored text with gap visible_text_unavailable."`
	MaxCharsPerMessage int      `json:"max_chars_per_message,omitempty" jsonschema:"Truncate each message to this many characters, default 2000, max 20000."`
	ExpectedRevision   string   `json:"expected_revision,omitempty" jsonschema:"Revision from search, file references, or an earlier read. Search and file references require the full session ID. Returns source_changed on mismatch."`
	BodyCursor         string   `json:"body_cursor,omitempty" jsonschema:"Opaque continuation for the remainder of one oversized message. Use before advancing next_from."`
}

type messageOut struct {
	Ordinal    int    `json:"ordinal"`
	Role       string `json:"role"`
	Content    string `json:"content"`
	Timestamp  string `json:"timestamp,omitempty"`
	Model      string `json:"model,omitempty"`
	HasToolUse bool   `json:"has_tool_use,omitempty"`
	Gap        string `json:"gap,omitempty" jsonschema:"visible_text_unavailable when visible mode falls back to stored text."`
	FullLength int    `json:"full_length,omitempty"`
	Truncated  bool   `json:"truncated,omitempty"`
	BodyCursor string `json:"body_cursor,omitempty"`
	bodyHash   string
}

type getMessagesOut struct {
	Messages     []messageOut `json:"messages"`
	Omitted      int          `json:"omitted,omitempty"`
	MessageCount int          `json:"message_count,omitempty" jsonschema:"Session message count when cut."`
	Filtered     int          `json:"filtered,omitempty" jsonschema:"Scanned messages excluded by role/system filters or because visible text is empty. Across linear pages, filtered plus returned messages equals message_count."`
	// NextFrom is set off the last scanned ordinal (not the last visible
	// one), so paging stays reliable even though filtering can make a page
	// return fewer than the limit.
	NextFrom           *int   `json:"next_from,omitempty" jsonschema:"Next page's from anchor. Page until absent; filtering or the byte budget can make pages short."`
	TranscriptRevision string `json:"transcript_revision"`
}

type messageBodyCursor struct {
	Version        int      `json:"v"`
	EvidenceSource string   `json:"s"`
	SessionID      string   `json:"i"`
	Revision       string   `json:"r"`
	Ordinal        int      `json:"o"`
	Offset         int      `json:"p"`
	NextFrom       *int     `json:"n,omitempty"`
	Roles          []string `json:"l,omitempty"`
	TextMode       string   `json:"m,omitempty"` // Absent in stored-mode and legacy v2 cursors.
	BodyHash       string   `json:"h,omitempty"` // Binds the cited text; legacy cursors without it bind the revision.
}

func messageBodyHash(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:12])
}

func encodeMessageBodyCursor(cursor messageBodyCursor) (string, error) {
	raw, err := json.Marshal(cursor)
	if err != nil {
		return "", fmt.Errorf("encode body_cursor: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

func decodeMessageBodyCursor(raw string) (messageBodyCursor, error) {
	payload, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return messageBodyCursor{}, errors.New("invalid body_cursor")
	}
	var cursor messageBodyCursor
	if err := json.Unmarshal(payload, &cursor); err != nil || cursor.Version != 2 ||
		cursor.EvidenceSource == "" || cursor.SessionID == "" || cursor.Revision == "" ||
		cursor.Ordinal < 0 || cursor.Offset <= 0 || !validMessageTextMode(cursor.TextMode) {
		return messageBodyCursor{}, errors.New("invalid body_cursor")
	}
	return cursor, nil
}

func bindMessageRevision(sessionID, revision string) string {
	if revision == "" {
		return ""
	}
	return "mcp1:" + base64.RawURLEncoding.EncodeToString([]byte(sessionID)) + ":" + revision
}

func unbindMessageRevision(sessionID, revision string) (string, error) {
	if !strings.HasPrefix(revision, "mcp1:") {
		return revision, nil
	}
	id, value, ok := strings.Cut(strings.TrimPrefix(revision, "mcp1:"), ":")
	if !ok || id != base64.RawURLEncoding.EncodeToString([]byte(sessionID)) {
		return "", fmt.Errorf("%w: revision belongs to another session", service.ErrSourceChanged)
	}
	return value, nil
}

func validMessageTextMode(mode string) bool {
	return mode == "" || mode == "stored" || mode == "visible"
}

// messageText applies the same filters and chooses the same body for an
// initial page, its byte-budget accounting, and a body continuation.
func messageText(m db.Message, roles []string, mode string) (text, gap string, ok bool) {
	if isSystemMessage(m) || !roleAllowed(m.Role, roles) {
		return "", "", false
	}
	if mode != "visible" {
		return m.Content, "", true
	}
	if m.DialogueText == nil {
		return m.Content, "visible_text_unavailable", true
	}
	return *m.DialogueText, "", *m.DialogueText != ""
}

func filterAndMapMessage(m db.Message, roles []string, mode string, maxChars int) (messageOut, bool) {
	text, gap, ok := messageText(m, roles, mode)
	if !ok {
		return messageOut{}, false
	}
	content, cut := truncatePage(text, maxChars)
	mo := messageOut{
		Ordinal:    m.Ordinal,
		Role:       m.Role,
		Content:    content,
		Timestamp:  m.Timestamp,
		Model:      m.Model,
		HasToolUse: m.HasToolUse,
		Gap:        gap,
		Truncated:  cut,
	}
	mo.bodyHash = messageBodyHash(text)
	if cut {
		mo.FullLength = utf8.RuneCountInString(text)
	}
	return mo, true
}

func (t *toolset) resolveMessageRead(ctx context.Context, in *getMessagesIn) error {
	var detail *service.SessionDetail
	var err error
	if in.ExpectedRevision != "" && !strings.HasPrefix(in.ExpectedRevision, "mcp1:") {
		detail, err = t.svc.Get(ctx, in.SessionID)
		if err == nil && (detail == nil || detail.ID != in.SessionID) {
			err = service.ErrSessionNotFound
		}
	} else {
		detail, err = t.resolveSession(ctx, in.SessionID)
	}
	if errors.Is(err, service.ErrSessionNotFound) && in.ExpectedRevision != "" {
		return fmt.Errorf("%w: cited session no longer exists", service.ErrSourceChanged)
	}
	if err != nil {
		return err
	}
	in.SessionID = detail.ID //nolint:nilaway // Both lookup paths return an error when detail is nil.
	in.ExpectedRevision, err = unbindMessageRevision(in.SessionID, in.ExpectedRevision)
	return err
}

func (t *toolset) getMessages(
	ctx context.Context, _ *mcp.CallToolRequest, in getMessagesIn,
) (*mcp.CallToolResult, getMessagesOut, error) {
	if !validMessageTextMode(in.TextMode) {
		return nil, getMessagesOut{}, errors.New("text_mode must be stored or visible")
	}
	if in.TextMode == "stored" {
		in.TextMode = "" // Keep stored cursor encoding unchanged.
	}
	if in.BodyCursor != "" {
		return t.getMessageBodyContinuation(ctx, in)
	}
	if err := t.resolveMessageRead(ctx, &in); err != nil {
		return nil, getMessagesOut{}, err
	}
	if in.Around != nil {
		return t.getMessagesAround(ctx, in)
	}
	// From is a *int so an explicit ordinal 0 (a valid match_ordinal)
	// anchors at the first message rather than being mistaken for
	// "omitted". A nil From lets the service default: desc to
	// newest-first, asc to oldest-first. Before/After are forwarded
	// unused so the service can reject them with "before/after require
	// around" when set without Around.
	limit := clampLimit(in.Limit, defaultMessageLimit, maxMessageLimit)
	res, err := t.svc.Messages(ctx, in.SessionID, service.MessageFilter{
		IncludeDialogue:  in.TextMode == "visible",
		From:             in.From,
		Direction:        in.Direction,
		Limit:            limit,
		Before:           in.Before,
		After:            in.After,
		ExpectedRevision: in.ExpectedRevision,
	})
	if err != nil {
		return nil, getMessagesOut{}, err
	}
	maxChars := clampLimit(
		in.MaxCharsPerMessage, defaultMaxCharsPerMessage, maxMaxCharsPerMessage)
	out := getMessagesOut{
		Messages:           make([]messageOut, 0, len(res.Messages)),
		TranscriptRevision: res.TranscriptRevision,
	}
	for _, m := range res.Messages {
		mo, ok := filterAndMapMessage(m, in.Roles, in.TextMode, maxChars)
		if !ok {
			out.Filtered++
			continue
		}
		out.Messages = append(out.Messages, mo)
	}
	// A full raw page means more rows may remain. Anchor next_from just past
	// the last scanned ordinal in the scan direction (asc moves up, desc
	// moves down) so the caller can continue; the From anchor is inclusive,
	// so +/-1 avoids re-returning the boundary message.
	if limit > 0 && len(res.Messages) == limit {
		last := res.Messages[len(res.Messages)-1].Ordinal
		next := last + 1
		if in.Direction == "desc" {
			next = last - 1
		}
		if next >= 0 {
			out.NextFrom = &next
		}
	}
	if err := t.fitMessagePage(ctx, &out, res.Messages, res.EvidenceSource, in); err != nil {
		return nil, getMessagesOut{}, err
	}
	return nil, out, nil
}

// getMessagesAround handles the symmetric-window retrieval path (Around
// set). Unlike the linear path, an empty Roles must be translated to the
// MCP default (user, assistant) before it reaches the service: an empty
// service.MessageFilter.Roles means "all roles" there, not "the MCP
// default", and would leak tool/system-role dumps into the window. From and
// Direction are forwarded unused so the service can reject them as mutually
// exclusive with Around. The service's around window always includes the
// anchor row regardless of role, so it is subject to the same
// filterAndMapMessage post-filter as every other message; a suppressed
// anchor is counted in Filtered like any other dropped message. next_from
// is anchored on the last returned ordinal in stored mode. In visible mode
// it skips past all scanned rows, including trailing empty projections.
func (t *toolset) getMessagesAround(
	ctx context.Context, in getMessagesIn,
) (*mcp.CallToolResult, getMessagesOut, error) {
	roles := in.Roles
	if len(roles) == 0 {
		roles = []string{"user", "assistant"}
	}
	res, err := t.svc.Messages(ctx, in.SessionID, service.MessageFilter{
		IncludeDialogue:  in.TextMode == "visible",
		From:             in.From,
		Direction:        in.Direction,
		Around:           in.Around,
		Before:           in.Before,
		After:            in.After,
		Roles:            roles,
		ExpectedRevision: in.ExpectedRevision,
	})
	if err != nil {
		return nil, getMessagesOut{}, err
	}
	maxChars := clampLimit(
		in.MaxCharsPerMessage, defaultMaxCharsPerMessage, maxMaxCharsPerMessage)
	out := getMessagesOut{
		Messages:           make([]messageOut, 0, len(res.Messages)),
		TranscriptRevision: res.TranscriptRevision,
	}
	for _, m := range res.Messages {
		mo, ok := filterAndMapMessage(m, roles, in.TextMode, maxChars)
		if !ok {
			out.Filtered++
			continue
		}
		out.Messages = append(out.Messages, mo)
	}
	if in.TextMode == "visible" && len(res.Messages) > 0 {
		next := res.Messages[len(res.Messages)-1].Ordinal + 1
		out.NextFrom = &next
	} else if len(out.Messages) > 0 {
		next := out.Messages[len(out.Messages)-1].Ordinal + 1
		out.NextFrom = &next
	}
	if err := t.fitMessagePage(ctx, &out, res.Messages, res.EvidenceSource, in); err != nil {
		return nil, getMessagesOut{}, err
	}
	return nil, out, nil
}

// fitMessagePage preserves the scan position when the budget cuts a page.
func (t *toolset) fitMessagePage(ctx context.Context, out *getMessagesOut, scanned []db.Message, source string, in getMessagesIn) error {
	revision := out.TranscriptRevision
	out.TranscriptRevision = bindMessageRevision(in.SessionID, revision)
	items, baseNext, filtered := out.Messages, out.NextFrom, out.Filtered
	if err := attachBodyCursors(out, source, revision, in); err != nil {
		return err
	}
	if fitsResponse(ctx, out) {
		return nil
	}
	detail, err := t.svc.Get(ctx, in.SessionID)
	if err != nil {
		return err
	}
	if detail == nil {
		return fmt.Errorf("session not found: %s", in.SessionID)
	}
	out.MessageCount = detail.MessageCount
	cut := func(k int) {
		out.Messages, out.Omitted = items[:k], len(items)-k
		out.NextFrom, out.Filtered = baseNext, filtered
		if k > 0 && k < len(items) {
			last := items[k-1].Ordinal
			next := last + 1
			if in.Direction == "desc" {
				next = last - 1
			}
			out.NextFrom, out.Filtered = &next, 0
			for _, m := range scanned {
				if m.Ordinal == last {
					break
				}
				if _, _, ok := messageText(m, in.Roles, in.TextMode); !ok {
					out.Filtered++
				}
			}
		}
	}
	n := fitPrefix(len(items), func(k int) bool {
		cut(k)
		// The same cursors encoded above, so an error cannot be new here.
		return attachBodyCursors(out, source, revision, in) == nil && fitsResponse(ctx, out)
	})
	// Stored mode keeps its anchor-first fallback. Visible mode consumes an
	// ordered scan prefix so following next_from never rereads the anchor.
	if in.TextMode != "visible" {
		if i := anchorBeyond(items, in.Around, n); i >= 0 {
			first := items[0].Ordinal
			out.Omitted, out.Filtered = len(items)-1, 0
			return fitSingle(ctx, out, items[i:i+1], &first, source, revision, in)
		}
	}
	if n == 0 {
		if len(items) == 0 {
			return errors.New("message metadata exceeds response budget")
		}
		cut(1)
		return fitSingle(ctx, out, items[:1], out.NextFrom, source, revision, in)
	}
	return nil
}

// anchorBeyond returns the index of the around anchor when the cut page left
// it out, or -1.
func anchorBeyond(items []messageOut, around *int, n int) int {
	if around != nil {
		for i := max(n, 1); i < len(items); i++ {
			if items[i].Ordinal == *around {
				return i
			}
		}
	}
	return -1
}

// fitSingle returns msgs[0] alone, truncating its body if needed, and
// continues from next.
func fitSingle(ctx context.Context, out *getMessagesOut, msgs []messageOut, next *int, source, revision string, in getMessagesIn) error {
	out.Messages, out.NextFrom = msgs, next
	if err := attachBodyCursors(out, source, revision, in); err != nil {
		return err
	}
	if fitsResponse(ctx, out) {
		return nil
	}
	roles := in.Roles
	if len(roles) > 0 {
		roles = []string{msgs[0].Role}
	}
	out.Messages, out.NextFrom = msgs[:0], next
	progress, err := fitOneMessage(ctx, out, &msgs[0], messageBodyCursor{
		EvidenceSource: source, SessionID: in.SessionID, Revision: revision,
		Ordinal: msgs[0].Ordinal, NextFrom: next, Roles: roles, TextMode: in.TextMode, BodyHash: msgs[0].bodyHash,
	})
	if err != nil {
		return err
	}
	out.Messages = msgs
	if err := attachBodyCursors(out, source, revision, in); err != nil {
		return err
	}
	if !progress || !fitsResponse(ctx, out) {
		return errors.New("message metadata exceeds response budget")
	}
	return nil
}

func fitOneMessage(ctx context.Context, out *getMessagesOut, item *messageOut, cursor messageBodyCursor) (bool, error) {
	hadContent := item.Content != ""
	item.Truncated = true
	if item.FullLength == 0 {
		item.FullLength = utf8.RuneCountInString(item.Content)
	}
	start := cursor.Offset
	cursor.Offset = item.FullLength
	var err error
	if item.BodyCursor, err = encodeMessageBodyCursor(cursor); err != nil {
		return false, err
	}
	item.Content = fitText(item.Content, responseBudget(ctx)-responseSize(out), func(text string) any { m := *item; m.Content = text; return m })
	cursor.Offset = start + utf8.RuneCountInString(item.Content)
	if item.BodyCursor, err = encodeMessageBodyCursor(cursor); err != nil {
		return false, err
	}
	if cursor.EvidenceSource == "" || cursor.Revision == "" {
		item.BodyCursor = ""
	}
	return !hadContent || item.Content != "", nil
}

func attachBodyCursors(
	out *getMessagesOut, evidenceSource, revision string, in getMessagesIn,
) error {
	nextFrom := out.NextFrom
	hasBodyCursor := false
	for i := range out.Messages {
		if !out.Messages[i].Truncated {
			continue
		}
		// A cursor is only usable when both revision-bound read bindings
		// are present: decodeMessageBodyCursor rejects cursors without a
		// transcript revision or evidence source, so emitting one would
		// advertise a continuation that can never run (for example against
		// a backend that does not expose the bindings). Leave pagination
		// in place instead.
		if evidenceSource == "" || revision == "" {
			continue
		}
		hasBodyCursor = true
		cursorRoles := in.Roles
		if len(in.Roles) > 0 {
			cursorRoles = []string{out.Messages[i].Role}
		}
		cursor, err := encodeMessageBodyCursor(messageBodyCursor{
			Version: 2, EvidenceSource: evidenceSource, SessionID: in.SessionID,
			Revision: revision, Ordinal: out.Messages[i].Ordinal,
			Offset: utf8.RuneCountInString(out.Messages[i].Content), NextFrom: nextFrom,
			Roles: cursorRoles, TextMode: in.TextMode, BodyHash: out.Messages[i].bodyHash,
		})
		if err != nil {
			return err
		}
		out.Messages[i].BodyCursor = cursor
	}
	if hasBodyCursor {
		out.NextFrom = nil
	}
	return nil
}

func (t *toolset) getMessageBodyContinuation(
	ctx context.Context, in getMessagesIn,
) (*mcp.CallToolResult, getMessagesOut, error) {
	if in.From != nil || in.Around != nil || in.Direction != "" ||
		in.Before != nil || in.After != nil || len(in.Roles) > 0 {
		return nil, getMessagesOut{}, errors.New("body_cursor is mutually exclusive with message navigation and roles")
	}
	cursor, err := decodeMessageBodyCursor(in.BodyCursor)
	if err != nil {
		return nil, getMessagesOut{}, err
	}
	if cursor.SessionID != in.SessionID && !strings.HasSuffix(cursor.SessionID, ":"+in.SessionID) && !strings.HasSuffix(cursor.SessionID, "~"+in.SessionID) ||
		(in.ExpectedRevision != "" && in.ExpectedRevision != cursor.Revision && in.ExpectedRevision != bindMessageRevision(cursor.SessionID, cursor.Revision)) {
		return nil, getMessagesOut{}, fmt.Errorf("%w: body cursor does not match request", service.ErrSourceChanged)
	}
	in.SessionID = cursor.SessionID
	zero := 0
	// A cursor that carries the cited text's hash checks that text below, so
	// messages appended to a running session leave it valid. A legacy cursor
	// without the hash, or a request that names expected_revision, still
	// requires the transcript revision the cursor was issued at.
	expected := cursor.Revision
	if cursor.BodyHash != "" && in.ExpectedRevision == "" {
		expected = ""
	}
	res, err := t.svc.Messages(ctx, in.SessionID, service.MessageFilter{
		IncludeDialogue: cursor.TextMode == "visible",
		Around:          &cursor.Ordinal, Before: &zero, After: &zero,
		ExpectedRevision: expected, EvidenceSource: cursor.EvidenceSource,
	})
	if err != nil {
		return nil, getMessagesOut{}, err
	}
	if len(res.Messages) != 1 || res.Messages[0].Ordinal != cursor.Ordinal {
		return nil, getMessagesOut{}, fmt.Errorf("%w: cited message no longer exists", service.ErrSourceChanged)
	}
	message := res.Messages[0]
	maxChars := clampLimit(in.MaxCharsPerMessage, defaultMaxCharsPerMessage, maxMaxCharsPerMessage)
	// The issuing roles and text mode keep the cursor's offset in the
	// same projection as the initial read, even if the request omits them.
	text, gap, ok := messageText(message, cursor.Roles, cursor.TextMode)
	if !ok {
		return nil, getMessagesOut{}, fmt.Errorf("%w: cited message is not available", service.ErrSourceChanged)
	}
	hash := messageBodyHash(text)
	if cursor.BodyHash != "" && cursor.BodyHash != hash {
		return nil, getMessagesOut{}, fmt.Errorf("%w: cited body changed", service.ErrSourceChanged)
	}
	cursor.BodyHash = hash
	// The next cursor matches the revision this response reports.
	cursor.Revision = cmp.Or(res.TranscriptRevision, cursor.Revision)
	runes := []rune(text)
	if cursor.Offset >= len(runes) {
		return nil, getMessagesOut{}, errors.New("invalid body_cursor offset")
	}
	end := cursor.Offset + utf8.RuneCountInString(wholePrefix(string(runes[cursor.Offset:]), maxChars))
	mo := messageOut{
		Ordinal: message.Ordinal, Role: message.Role, Content: string(runes[cursor.Offset:end]),
		Timestamp: message.Timestamp, Model: message.Model, HasToolUse: message.HasToolUse,
		Gap: gap, FullLength: len(runes), Truncated: end < len(runes),
	}
	out := getMessagesOut{Messages: []messageOut{mo}, TranscriptRevision: bindMessageRevision(in.SessionID, res.TranscriptRevision)}
	if end < len(runes) {
		cursor.Offset = end
		if out.Messages[0].BodyCursor, err = encodeMessageBodyCursor(cursor); err != nil {
			return nil, getMessagesOut{}, err
		}
	} else {
		out.NextFrom = cursor.NextFrom
	}
	if !fitsResponse(ctx, out) {
		out.NextFrom = nil
		cursor.Offset = end - utf8.RuneCountInString(mo.Content)
		item := out.Messages[0]
		out.Messages = []messageOut{}
		progress, err := fitOneMessage(ctx, &out, &item, cursor)
		if err != nil {
			return nil, getMessagesOut{}, err
		}
		out.Messages = []messageOut{item}
		if !progress || !fitsResponse(ctx, out) {
			return nil, getMessagesOut{}, errors.New("message metadata exceeds response budget")
		}
	}
	return nil, out, nil
}

// --- search_content ---

type searchContentIn struct {
	Timezone         string   `json:"timezone,omitempty" jsonschema:"IANA time zone for dates, e.g. America/New_York. Default: the MCP server's local zone."`
	Operation        string   `json:"operation,omitempty" jsonschema:"Only calls that read or wrote files: read or write. Searches tool input; not with failed."`
	Pattern          *string  `json:"pattern,omitempty" jsonschema:"Search text. Required without query, concepts, or session_id. Quote substring text for an exact match."`
	Query            *string  `json:"query,omitempty" jsonschema:"Same as pattern."`
	Concepts         []string `json:"concepts,omitempty" jsonschema:"Two to five concepts with evidence in one session, possibly across messages. Always semantic and unpaged; excludes pattern and query."`
	Mode             string   `json:"mode,omitempty" jsonschema:"substring (default), regex, literal, terms, semantic, or hybrid (best for contextual questions). Without a ready index, hybrid returns keyword matches with a note and semantic fails."`
	Sources          []string `json:"sources,omitempty" jsonschema:"Search sources: messages, thinking, tool_input, or tool_result; requires a pattern or concepts."`
	Scope            string   `json:"scope,omitempty" jsonschema:"Result scope: top, all (default), or subordinate."`
	Project          string   `json:"project,omitempty" jsonschema:"Restrict to one project."`
	ProjectKey       string   `json:"project_key,omitempty" jsonschema:"Key from resolve_project; replaces project."`
	Agent            string   `json:"agent,omitempty" jsonschema:"Restrict to one agent."`
	SessionID        string   `json:"session_id,omitempty" jsonschema:"Full stored session ID or raw UUID of one session. Without pattern, query, or concepts, lists its messages, ignoring mode and include flags."`
	GitBranch        string   `json:"git_branch,omitempty" jsonschema:"Restrict to one exact git branch."`
	Failed           bool     `json:"failed,omitempty" jsonschema:"Only failed tool results."`
	Tool             string   `json:"tool,omitempty" jsonschema:"Only calls to this exact tool."`
	CurrentSessionID string   `json:"current_session_id,omitempty" jsonschema:"Exclude this full session ID or unique raw UUID instead of recent activity. An unindexed ID is indexed from its transcript when possible, else excluded as given."`
	DateFrom         string   `json:"date_from,omitempty" jsonschema:"Only sessions on or after this date (YYYY-MM-DD)."`
	DateTo           string   `json:"date_to,omitempty" jsonschema:"Only sessions on or before this date (YYYY-MM-DD)."`
	Limit            int      `json:"limit,omitempty" jsonschema:"Max matches, default 10, max 50."`
	Cursor           int      `json:"cursor,omitempty" jsonschema:"Pagination cursor from a previous next_cursor; also pass activity_cutoff when the recent-activity heuristic applies."`
	ActivityCutoff   string   `json:"activity_cutoff,omitempty" jsonschema:"RFC3339 cutoff returned by the previous page. Required with a positive cursor when the recent-activity heuristic applies."`
	IncludeActive    bool     `json:"include_active,omitempty" jsonschema:"Include sessions active in the last 10 minutes. Default false, excluding the current conversation."`
	IncludeOneShot   bool     `json:"include_one_shot,omitempty" jsonschema:"Include one-shot sessions. Default false."`
	IncludeAutomated bool     `json:"include_automated,omitempty" jsonschema:"Include automated sessions. Default false."`
	ExcludeSystem    *bool    `json:"exclude_system,omitempty" jsonschema:"Drop system messages such as hook output. Default true."`
	Context          int      `json:"context,omitempty" jsonschema:"Messages of context before/after each match (max 10)."`
}

// contextMessage is a truncated view of a service-level db.Message, used
// for search_content's inline context_before/context_after.
type contextMessage struct {
	Truncated bool   `json:"truncated,omitzero"`
	Ordinal   int    `json:"ordinal"`
	Role      string `json:"role"`
	Content   string `json:"content"`
	IsSystem  bool   `json:"is_system,omitzero"`
}

// toContextMessages converts a match's context window. With excludeSystem it
// also drops system messages itself, because a --server daemon older than
// API version 39 returns them unfiltered.
func toContextMessages(msgs []db.Message, excludeSystem bool) []contextMessage {
	out := make([]contextMessage, 0, len(msgs))
	for _, m := range msgs {
		if excludeSystem && (m.IsSystem || db.IsSystemPrefixed(m.Content, m.Role)) {
			continue
		}
		content, truncated := truncate(m.Content, contextMessageMaxChars)
		out = append(out, contextMessage{
			Ordinal: m.Ordinal, Role: m.Role, Content: content, IsSystem: m.IsSystem, Truncated: truncated,
		})
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

type contentMatch struct {
	ToolName        string   `json:"tool_name,omitempty" jsonschema:"Matched call's tool."`
	FilePath        string   `json:"file_path,omitempty" jsonschema:"File the matched call read or wrote."`
	Outcome         string   `json:"outcome,omitempty" jsonschema:"Matched call's outcome, when known."`
	WebURL          string   `json:"web_url,omitempty" jsonschema:"Browser URL for this session; use this URL when linking to it."`
	SessionID       string   `json:"session_id"`
	Project         string   `json:"project,omitempty"`
	Agent           string   `json:"agent"`
	Location        string   `json:"location" jsonschema:"Where the match occurred: one of message, thinking, tool_input, or tool_result."`
	Role            string   `json:"role,omitempty"`
	Ordinal         int      `json:"ordinal"`
	Timestamp       string   `json:"timestamp"`
	Snippet         string   `json:"snippet"`
	MatchedWords    int      `json:"matched_words" jsonschema:"Query words matched in ranked word search, else zero. Unquoted stop words count only in default SQLite CJK searches."`
	Score           *float64 `json:"score,omitempty" jsonschema:"Relevance score for semantic/hybrid modes; omitted for substring/regex/fts."`
	OrdinalRange    [2]int   `json:"ordinal_range" jsonschema:"[start, end] ordinals of the match's conversation unit; both equal ordinal for single-message units."`
	Subordinate     bool     `json:"subordinate,omitzero" jsonschema:"True for a match in a sidechain run or subagent/fork session."`
	Relationship    string   `json:"relationship,omitempty" jsonschema:"The matched session's relationship to its parent, such as subagent or fork."`
	ParentSessionID string   `json:"parent_session_id,omitempty" jsonschema:"Parent session ID, when there is one."`
	Sidechain       bool     `json:"is_sidechain,omitzero" jsonschema:"True when the matched message itself is flagged as a sidechain message."`
	IsSystem        bool     `json:"is_system,omitzero" jsonschema:"True for a system message such as hook output."`
	// ContextBefore/ContextAfter are populated when Context > 0: the N
	// messages immediately before/after this match, content truncated to
	// 500 characters.
	ContextBefore      []contextMessage     `json:"context_before,omitempty"`
	ContextAfter       []contextMessage     `json:"context_after,omitempty"`
	TranscriptRevision string               `json:"transcript_revision,omitempty" jsonschema:"Transcript revision observed with this evidence; pass it as expected_revision to get_messages."`
	ConceptEvidence    []db.ConceptEvidence `json:"concept_evidence,omitempty" jsonschema:"With concepts: each concept's strongest match in this session, in request order. score is then the mean of these scores."`
}

type searchContentOut struct {
	Timezone       string                      `json:"timezone"`
	Note           string                      `json:"note,omitempty"`
	Hints          []service.ContentSearchHint `json:"hints,omitempty"`
	Matches        []contentMatch              `json:"matches"`
	Omitted        int                         `json:"omitted,omitempty"`
	Total          int                         `json:"total,omitzero"`
	TotalCapped    bool                        `json:"total_capped,omitempty" jsonschema:"True when total is a lower bound."`
	NextCursor     *int                        `json:"next_cursor,omitempty"`
	ActivityCutoff string                      `json:"activity_cutoff,omitempty" jsonschema:"Effective RFC3339 activity cutoff; pass it unchanged with next_cursor as cursor to continue."`
	ExcludedActive int                         `json:"excluded_active,omitempty"`
	// EffectiveMode and EffectiveScope report the defaults the search
	// resolved, which the caller cannot see in its own request.
	EffectiveMode      string                  `json:"effective_mode"`
	EffectiveScope     string                  `json:"effective_scope,omitempty"`
	Exclusions         searchContentExclusions `json:"exclusions"`
	RevisionBound      bool                    `json:"revision_bound" jsonschema:"True when every returned match was captured with a transcript revision and can be opened with a revision-bound get_messages call."`
	Coverage           service.MemoryCoverage  `json:"coverage" jsonschema:"Current lexical and semantic memory coverage from the same readiness provider as get_memory_status."`
	CandidateTruncated bool                    `json:"candidate_truncated,omitempty" jsonschema:"With concepts: true when a concept's candidate window filled or more sessions matched than limit, so some sessions may be missing."`
}

type memoryStatusIn struct{}

func (t *toolset) getMemoryStatus(
	ctx context.Context, _ *mcp.CallToolRequest, _ memoryStatusIn,
) (*mcp.CallToolResult, service.MemoryStatus, error) {
	status, err := service.GetMemoryStatus(ctx, t.svc)
	if err != nil {
		return nil, service.MemoryStatus{}, err
	}
	if status.ServerVersion == "" {
		status.ServerVersion = t.version
	}
	return nil, status, nil
}

// searchContentExclusions reports which default exclusions applied, so an
// empty result can be told apart from one the defaults hid.
type searchContentExclusions struct {
	CurrentSessionID string `json:"current_session_id,omitempty"`
	RecentActive     bool   `json:"recent_active"`
	OneShot          bool   `json:"one_shot"`
	Automated        bool   `json:"automated"`
	Children         bool   `json:"children"`
	System           bool   `json:"system"`
}

func validateSearchDates(from, to string) error {
	for _, date := range []string{from, to} {
		if date == "" {
			continue
		}
		if parsed, err := time.Parse(time.DateOnly, date); err != nil || parsed.Format(time.DateOnly) != date {
			return errors.New("invalid date format: use YYYY-MM-DD")
		}
	}
	if from != "" && to != "" && from > to {
		return errors.New("date_from must not be after date_to")
	}
	return nil
}

func (t *toolset) countContentMatches(ctx context.Context, req service.ContentSearchRequest, legacy bool, keep func(db.ContentMatch) bool) (int, bool, error) {
	req.Context = 0
	cursor, total, scanned := 0, 0, 0
	for {
		req.Limit = contentTotalCap - scanned
		req.Cursor = cursor
		res, err := t.svc.SearchContent(ctx, req)
		if err != nil {
			return 0, false, contentSearchError(err)
		}
		for _, m := range res.Matches {
			if !legacy || keep(m) {
				total++
			}
		}
		scanned += len(res.Matches)
		more := res.NextCursor > 0 && len(res.Matches) > 0
		if !more || scanned >= contentTotalCap {
			return min(total, contentTotalCap), more || total > contentTotalCap, nil
		}
		cursor = res.NextCursor
	}
}

// searchPattern returns the text to search for, sent as pattern or query.
func searchPattern(in searchContentIn) (string, error) {
	if in.Pattern != nil && in.Query != nil && *in.Pattern != *in.Query {
		return "", fmt.Errorf("pattern %q and query %q differ: pass only one", *in.Pattern, *in.Query)
	}
	pattern := *cmp.Or(in.Pattern, in.Query, new(""))
	if len(in.Concepts) > 0 && strings.TrimSpace(pattern) != "" {
		return "", errors.New("query/pattern and concepts are mutually exclusive")
	}
	return pattern, nil
}

func (t *toolset) searchContent(
	ctx context.Context, _ *mcp.CallToolRequest, in searchContentIn,
) (*mcp.CallToolResult, searchContentOut, error) {
	zone, err := toolTimezone(in.Timezone)
	if err != nil {
		return nil, searchContentOut{}, err
	}
	if in.Cursor < 0 {
		return nil, searchContentOut{}, errors.New("cursor must not be negative")
	}
	pattern, err := searchPattern(in)
	if err != nil {
		return nil, searchContentOut{}, err
	}
	listing := strings.TrimSpace(pattern) == "" && len(in.Concepts) == 0 && in.SessionID != ""
	if listing {
		if len(in.Sources) > 0 {
			return nil, searchContentOut{}, errors.New("sources requires a pattern or concepts")
		}
		pattern, in.Mode = "^", "regex"
		in.IncludeActive, in.IncludeOneShot, in.IncludeAutomated = true, true, true
	} else if strings.TrimSpace(pattern) == "" && len(in.Concepts) == 0 {
		return nil, searchContentOut{}, errors.New("pattern or concepts required")
	}
	in.SessionID, err = t.resolveOptionalSessionID(ctx, in.SessionID)
	if err != nil {
		return nil, searchContentOut{}, err
	}
	limit := clampLimit(in.Limit, defaultSearchLimit, maxContentSearchLimit)
	excludeSystem := in.ExcludeSystem == nil || *in.ExcludeSystem
	normalized, err := service.NormalizeContentSearchRequest(service.ContentSearchRequest{
		Pattern: pattern, Concepts: in.Concepts, Mode: in.Mode,
		Limit: limit, Cursor: in.Cursor,
	})
	if err != nil {
		return nil, searchContentOut{}, err
	}
	mode := normalized.Mode
	scope := in.Scope
	if scope == "" && db.ContentSearchModeSupportsScope(mode) {
		scope = "all"
	}
	if in.Scope != "" && !db.ContentSearchModeSupportsScope(mode) {
		return nil, searchContentOut{}, errors.New(searchdb.ContentSearchScopeUnsupportedMsg)
	}
	if err := validateSearchDates(in.DateFrom, in.DateTo); err != nil {
		return nil, searchContentOut{}, err
	}
	var cutoffTime time.Time
	if in.ActivityCutoff != "" {
		cutoffTime, err = time.Parse(time.RFC3339, in.ActivityCutoff)
		if err != nil {
			return nil, searchContentOut{}, errors.New("invalid activity_cutoff: use RFC3339")
		}
	}
	currentSession, err := t.resolveOptionalSessionID(ctx, strings.TrimSpace(in.CurrentSessionID))
	if err != nil {
		return nil, searchContentOut{}, err
	}
	excludeSessions := db.NormalizeExcludeSessionIDs([]string{currentSession})
	cutoff := ""
	if currentSession == "" && !in.IncludeActive {
		cutoff = in.ActivityCutoff
		if cutoff == "" {
			if in.Cursor > 0 {
				return nil, searchContentOut{}, errors.New("activity_cutoff is required with a positive cursor: restart search_content without a cursor, then pass both next_cursor as cursor and activity_cutoff")
			}
			cutoffTime = t.clock().Add(-activeExclusionWindow)
			cutoff = cutoffTime.UTC().Format(time.RFC3339Nano)
		} else if cutoffTime.After(t.clock().Add(-activeExclusionWindow)) {
			return nil, searchContentOut{}, errors.New("activity_cutoff must not be later than the recent-activity boundary: restart search_content without a cursor or activity_cutoff")
		}
	}
	req := service.ContentSearchRequest{
		Pattern:            pattern,
		Concepts:           in.Concepts,
		Mode:               mode,
		Sources:            in.Sources,
		KeywordFallback:    mode == "hybrid",
		Scope:              scope,
		Project:            in.Project,
		ProjectKey:         in.ProjectKey,
		Agent:              in.Agent,
		SessionID:          in.SessionID,
		GitBranchExact:     in.GitBranch,
		FailedOnly:         in.Failed,
		Tool:               in.Tool,
		Operation:          in.Operation,
		Timezone:           zone,
		DateFrom:           in.DateFrom,
		DateTo:             in.DateTo,
		Limit:              limit,
		Cursor:             in.Cursor,
		Context:            in.Context,
		IncludeOneShot:     in.IncludeOneShot,
		IncludeAutomated:   in.IncludeAutomated,
		ExcludeSystem:      excludeSystem,
		ExcludeSessionIDs:  excludeSessions,
		ExcludeActiveSince: cutoff,
	}
	// A listing reads messages, unless failed or tool asks for tool rows,
	// which the tool filters pick as sources themselves.
	listMessages := listing && !in.Failed && in.Tool == "" && in.Operation == ""
	if listMessages {
		req.Sources = []string{"messages"}
	}
	ctx, cancel := service.ContentSearchContext(ctx, t.svc, req)
	defer cancel()
	res, err := t.svc.SearchContent(ctx, req)
	if err != nil {
		return nil, searchContentOut{}, contentSearchError(err)
	}
	ctx, cancelFollowups := service.ContentSearchFollowupContext(ctx, t.svc, req)
	defer cancelFollowups()
	if listMessages {
		if err := t.expandListingMessages(ctx, res); err != nil {
			return nil, searchContentOut{}, err
		}
	}
	legacy := cutoff != "" && !res.ActiveFilterApplied
	out := searchContentOut{
		Timezone:       zone,
		Matches:        make([]contentMatch, 0, len(res.Matches)),
		ActivityCutoff: cutoff,
		EffectiveMode:  cmp.Or(res.EffectiveMode, mode, "substring"),
		Note:           res.Note,
		Exclusions: searchContentExclusions{
			CurrentSessionID: currentSession,
			RecentActive:     currentSession == "" && !in.IncludeActive,
			OneShot:          !in.IncludeOneShot, Automated: !in.IncludeAutomated,
			Children: scope == "top" || mode == "fts" && in.SessionID == "",
			System:   excludeSystem,
		},
		RevisionBound:      res.RevisionBound,
		Coverage:           service.NormalizeMemoryCoverage(res.Coverage),
		CandidateTruncated: res.CandidateTruncated,
	}
	if db.ContentSearchModeSupportsScope(mode) {
		out.EffectiveScope = scope
	}
	activity := make(map[string]string)
	var keepMatch func(db.ContentMatch) bool
	if cutoff != "" {
		keepMatch = func(m db.ContentMatch) bool {
			ts, ok := t.lookupActivity(ctx, m.SessionID, activity)
			if !ok {
				ts = m.Timestamp
			}
			return !isActiveSince(ts, cutoffTime.Add(activeExclusionWindow))
		}
	}
	rawIndexes := make([]int, 0, len(res.Matches))
	for i, m := range res.Matches {
		if legacy && !keepMatch(m) {
			out.ExcludedActive++
			continue
		}
		rawIndexes = append(rawIndexes, i)
		out.Matches = append(out.Matches, contentMatch{
			WebURL: m.WebURL, SessionID: m.SessionID, Project: m.Project, Agent: m.Agent,
			Location: m.Location, Role: m.Role, Ordinal: m.Ordinal,
			ToolName: m.ToolName, FilePath: m.FilePath, Outcome: m.Outcome,
			Timestamp: m.Timestamp, Snippet: m.Snippet, Score: m.Score,
			MatchedWords: m.MatchedWords,
			OrdinalRange: m.OrdinalRange, Subordinate: m.Subordinate,
			Relationship: m.Relationship, ParentSessionID: m.ParentSessionID,
			Sidechain:          m.Sidechain,
			IsSystem:           m.System,
			ContextBefore:      toContextMessages(m.ContextBefore, excludeSystem),
			ContextAfter:       toContextMessages(m.ContextAfter, excludeSystem),
			TranscriptRevision: m.TranscriptRevision,
			ConceptEvidence:    m.ConceptEvidence,
		})
	}
	if res.NextCursor > 0 && len(res.Matches) > 0 {
		nc := res.NextCursor
		out.NextCursor = &nc
	}
	out.Hints = service.SearchContentHints(ctx, t.svc, req, res, false, keepMatch)
	// Hints come only with an empty page.
	if len(in.Concepts) == 0 && !fitsResponse(ctx, out) {
		items := out.Matches
		ranked := mode == "semantic" || mode == "hybrid"
		if ranked {
			out.NextCursor, out.Note = nil, strings.TrimSpace(out.Note+" Reduce limit to fit ranked results in one response.")
		} else if len(items) > 0 {
			out.Total, out.TotalCapped, err = t.countContentMatches(ctx, req, legacy, keepMatch)
			if err != nil && !isContentSearchTimeout(err) {
				return nil, searchContentOut{}, err
			}
		}
		n := fitPrefix(len(items), func(k int) bool {
			out.Matches, out.Omitted = items[:k], len(items)-k
			if !ranked && k > 0 {
				next := in.Cursor + rawIndexes[k-1] + 1
				out.NextCursor = &next
			}
			return fitsResponse(ctx, out)
		})
		if n == 0 {
			return nil, searchContentOut{}, errors.New("search metadata exceeds response budget")
		}
	}
	return nil, out, nil
}

func (t *toolset) expandListingMessages(ctx context.Context, res *service.ContentSearchResult) error {
	for i := range res.Matches {
		match := &res.Matches[i]
		messages, err := t.svc.Messages(ctx, match.SessionID, service.MessageFilter{
			From: &match.Ordinal, Limit: 1, ExpectedRevision: match.TranscriptRevision,
		})
		if err != nil {
			return contentSearchError(err)
		}
		if len(messages.Messages) != 1 || messages.Messages[0].Ordinal != match.Ordinal {
			return service.ErrSourceChanged
		}
		body := cmp.Or(messages.Messages[0].Content, messages.Messages[0].ThinkingText)
		match.Snippet = (db.ContentSearchFilter{}).BuildSnippet(body, 0, 0)
		_, end := db.SnippetBounds(body, 0, 0, db.ContentSnippetRadius)
		if end < len(body) {
			match.Snippet += "..."
		}
	}
	return nil
}

func contentSearchError(err error) error {
	if isContentSearchTimeout(err) {
		return fmt.Errorf("search timed out; retry with date_from, project, or session_id: %w", err)
	}
	return err
}

func isContentSearchTimeout(err error) bool {
	status, _, ok := servicehttp.HTTPErrorDetails(err)
	return errors.Is(err, context.DeadlineExceeded) || (ok && status == http.StatusGatewayTimeout)
}

// --- get_usage_summary ---

type usageSummaryIn struct {
	Cursor    int    `json:"cursor,omitempty" jsonschema:"Resume from next_cursor."`
	Model     string `json:"model,omitempty" jsonschema:"Filter by model."`
	Timezone  string `json:"timezone,omitempty" jsonschema:"IANA time zone for dates, e.g. America/New_York. Default: the MCP server's local zone."`
	From      string `json:"from,omitempty" jsonschema:"Range start date (YYYY-MM-DD)."`
	To        string `json:"to,omitempty" jsonschema:"Range end date (YYYY-MM-DD)."`
	Project   string `json:"project,omitempty" jsonschema:"Filter by project."`
	Agent     string `json:"agent,omitempty" jsonschema:"Filter by agent."`
	Machine   string `json:"machine,omitempty" jsonschema:"Exact ID or alias, comma-separated IDs or aliases, or one unique whole display name. IDs and aliases take precedence; unknown or ambiguous selectors return an error."`
	GitBranch string `json:"git_branch,omitempty" jsonschema:"Filter by git branch name. Requires project; the branch is scoped to that project."`
	ByBranch  bool   `json:"by_branch,omitempty" jsonschema:"Add cost per (project, branch) in branchTotals."`
}

type usageDay struct {
	Date                string      `json:"date"`
	InputTokens         int         `json:"inputTokens"`
	OutputTokens        int         `json:"outputTokens"`
	CacheCreationTokens int         `json:"cacheCreationTokens"`
	CacheReadTokens     int         `json:"cacheReadTokens"`
	TotalCost           money.Money `json:"totalCost"`
	Unpriced            bool        `json:"unpriced,omitempty"`
}

type usageSummaryOut struct {
	Timezone                    string                     `json:"timezone"`
	NextCursor                  *int                       `json:"next_cursor,omitempty"`
	Daily                       []usageDay                 `json:"daily"`
	MachineTotals               []usagedb.MachineBreakdown `json:"machineTotals"`
	*service.UsageSummaryResult `json:",inline"`
}

func (t *toolset) usageSummary(
	ctx context.Context, _ *mcp.CallToolRequest, in usageSummaryIn,
) (*mcp.CallToolResult, *usageSummaryOut, error) {
	// The usage filter accepts a comma-separated project list, but a branch
	// token binds to exactly one project; encoding a CSV project into the
	// token would AND contradictory predicates and silently return zeros.
	if in.GitBranch != "" && strings.Contains(in.Project, ",") {
		return nil, nil, errors.New(
			"git_branch requires a single project, not a comma-separated list")
	}
	gitBranch, err := mcpBranchToken(in.Project, in.GitBranch)
	if err != nil {
		return nil, nil, err
	}
	zone, err := toolTimezone(in.Timezone)
	if err != nil {
		return nil, nil, err
	}
	res, err := t.svc.UsageSummary(ctx, service.UsageRequest{
		Model: in.Model,
		From:  in.From,
		To:    t.reportEnd(in.To, zone), Timezone: zone,
		Project:   in.Project,
		Agent:     in.Agent,
		Machine:   in.Machine,
		GitBranch: gitBranch,
		// Unset keeps the per-branch lists empty, which is the service default.
		BranchBreakdowns: new(in.ByBranch),
		// The usage summary surface counts one-shot sessions by default
		// (matching the REST endpoint), since cost analysis wants every
		// session, not just multi-turn ones.
		IncludeOneShot: true,
	})
	if err != nil {
		return nil, nil, err
	}
	page := *res
	page.Projects = map[string]export.ProjectMapEntry{}
	if res.Pricing != nil {
		pricing := *res.Pricing
		pricing.Models = map[string]export.ModelPricingProvenance{}
		page.Pricing = &pricing
	}
	out := &usageSummaryOut{Timezone: zone, UsageSummaryResult: &page}
	days := make([]usageDay, len(res.Daily))
	machines := []usagedb.MachineBreakdown{}
	indices := make(map[string]int)
	for i, d := range res.Daily {
		days[i] = usageDay{d.Date, d.InputTokens, d.OutputTokens, d.CacheCreationTokens, d.CacheReadTokens, d.TotalCost, slices.ContainsFunc(d.ModelBreakdowns, func(m usagedb.ModelBreakdown) bool { return m.Unpriced })}
		for _, m := range d.MachineBreakdowns {
			j, ok := indices[m.MachineName]
			if !ok {
				indices[m.MachineName] = len(machines)
				machines = append(machines, m)
				continue
			}
			sum := &machines[j]
			sum.InputTokens += m.InputTokens
			sum.OutputTokens += m.OutputTokens
			sum.CacheCreationTokens += m.CacheCreationTokens
			sum.CacheReadTokens += m.CacheReadTokens
			sum.Cost, err = money.Add(sum.Cost, m.Cost)
			if err != nil {
				return nil, nil, err
			}
		}
	}
	total := len(res.ModelTotals) + len(res.AgentTotals) + len(res.ProjectTotals) + len(res.BranchTotals) + len(machines) +
		len(res.UnpricedModels) + len(res.Totals.CopilotUnpricedModels) + len(days)
	err = fitPage(ctx, in.Cursor, total, &out.NextCursor, func(w rowWindow) any {
		out.ModelTotals = takeRows(&w, res.ModelTotals)
		out.AgentTotals = takeRows(&w, res.AgentTotals)
		out.ProjectTotals = takeRows(&w, res.ProjectTotals)
		out.SessionCounts.ByProject = make(map[string]int, len(out.ProjectTotals))
		for _, p := range out.ProjectTotals {
			if n, ok := res.SessionCounts.ByProject[p.ProjectKey]; ok {
				out.SessionCounts.ByProject[p.ProjectKey] = n
			}
		}
		out.BranchTotals = takeRows(&w, res.BranchTotals)
		out.MachineTotals = takeRows(&w, machines)
		out.UnpricedModels = takeRows(&w, res.UnpricedModels)
		out.Totals.CopilotUnpricedModels = takeRows(&w, res.Totals.CopilotUnpricedModels)
		out.Daily = takeRows(&w, days)
		return out
	})
	return nil, out, err
}

type fileReferencesIn struct {
	SessionID string `json:"session_id" jsonschema:"Full session ID or unique raw UUID."`
}

func (t *toolset) fileReferences(ctx context.Context, _ *mcp.CallToolRequest, in fileReferencesIn) (*mcp.CallToolResult, service.FileReferencesResult, error) {
	detail, err := t.resolveSession(ctx, in.SessionID)
	if err != nil {
		return nil, service.FileReferencesResult{}, err
	}
	result, err := service.FileReferences(ctx, t.svc, detail.ID)
	return nil, result, err
}

type resolveProjectIn struct {
	Cwd string `json:"cwd" jsonschema:"Absolute directory path."`
}

// resolveProjectOut keeps what an agent needs to scope its searches; the HTTP
// API and CLI also report the cwd and the project's durable identity.
type resolveProjectOut struct {
	Project     string `json:"project"`
	ProjectKey  string `json:"project_key"`
	Source      string `json:"source"`
	HasSessions bool   `json:"has_sessions"`
}

func (t *toolset) resolveProject(ctx context.Context, _ *mcp.CallToolRequest, in resolveProjectIn) (*mcp.CallToolResult, resolveProjectOut, error) {
	result, err := service.ResolveProject(ctx, t.svc, in.Cwd)
	if err != nil {
		return nil, resolveProjectOut{}, err
	}
	return nil, resolveProjectOut{
		Project: result.Project, ProjectKey: result.ProjectKey,
		Source: result.Source, HasSessions: result.HasSessions,
	}, nil
}

type compactionSummariesIn struct {
	SessionID        string   `json:"session_id,omitempty" jsonschema:"Full session ID or unique raw UUID."`
	ActiveSince      string   `json:"active_since,omitempty" jsonschema:"RFC3339 timestamp."`
	Cursor           string   `json:"cursor,omitempty" jsonschema:"Session cursor; resume with the same active_since."`
	Limit            uint     `json:"limit,omitempty" jsonschema:"Sessions per page; 0 uses the default 20, max 100."`
	IncludeAutomated *bool    `json:"include_automated,omitempty" jsonschema:"Include automated runs (default true)."`
	IncludeOneShot   *bool    `json:"include_one_shot,omitempty" jsonschema:"Include single-prompt sessions (default true)."`
	IncludeChildren  *bool    `json:"include_children,omitempty" jsonschema:"Include child sessions (default true)."`
	ExcludeLabels    []string `json:"exclude_labels,omitempty" jsonschema:"Skip sessions with any of these exact labels."`
	LatestOnly       *bool    `json:"latest_only,omitempty" jsonschema:"Return just the newest valid summary per session."`
	MaxBytes         *int     `json:"max_bytes,omitempty" jsonschema:"JSON byte budget (default 12000, 0: unlimited). Always returns the first session with summaries."`
}

func (t *toolset) compactionSummaries(ctx context.Context, call *mcp.CallToolRequest, in compactionSummariesIn) (*mcp.CallToolResult, service.CompactionSummariesResult, error) {
	req := service.CompactionSummariesRequest{
		SessionID: in.SessionID, ActiveSince: in.ActiveSince, Cursor: in.Cursor,
		Limit:            int(min(in.Limit, service.MaxCompactionSessionLimit)),
		IncludeAutomated: in.IncludeAutomated, IncludeOneShot: in.IncludeOneShot,
		IncludeChildren: in.IncludeChildren, ExcludeLabels: in.ExcludeLabels,
	}
	if in.LatestOnly != nil {
		req.LatestOnly = *in.LatestOnly
	}
	if in.MaxBytes != nil {
		req.MaxBytes = *in.MaxBytes
	} else if in.ActiveSince != "" {
		req.MaxBytes = responseBudget(ctx)
	}
	if err := req.Validate(); err != nil {
		return nil, service.CompactionSummariesResult{}, err
	}
	// The typed input loses the distinction between null and an absent key.
	args, err := toolArguments(call)
	if err != nil {
		return nil, service.CompactionSummariesResult{}, err
	}
	if _, ok := args["session_id"]; ok {
		for _, name := range []string{"include_automated", "include_one_shot", "include_children", "exclude_labels", "latest_only", "max_bytes"} {
			if _, present := args[name]; present {
				return nil, service.CompactionSummariesResult{}, fmt.Errorf("%s requires active_since", name)
			}
		}
	}
	if in.SessionID != "" {
		detail, err := t.resolveSession(ctx, in.SessionID)
		if err != nil {
			return nil, service.CompactionSummariesResult{}, err
		}
		req.SessionID = detail.ID
	}
	out, err := service.CompactionSummaries(ctx, t.svc, req)
	return nil, out, err
}
