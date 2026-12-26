package server

import (
	"cmp"
	"context"
	"errors"
	"log"
	"net/http"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/service"

	"github.com/danielgtaylor/huma/v2"
)

func (s *Server) registerSearchRoutes() {
	group := huma.NewGroup(s.api, "/api/v1/search")
	configureRouteGroup(group, "Search")

	s.getLong(group, "", "Search sessions", s.humaSearch)
	s.getLong(group, "/content", "Search session content", s.humaSearchContent)
}

type searchSort string

type contentSearchMode string

type contentSearchScope string

type contentSearchOutput struct {
	Deadline string `header:"X-AgentsView-Content-Scan-Deadline"`
	Body     *service.ContentSearchResult
}

type searchInput struct {
	DateFrom   string     `query:"date_from" format:"date" doc:"Filter sessions active on or after this date"`
	DateTo     string     `query:"date_to" format:"date" doc:"Filter sessions active on or before this date"`
	Timezone   string     `query:"timezone" doc:"IANA timezone for calendar-date filters; defaults to UTC"`
	Query      string     `query:"q" required:"true" doc:"Search query"`
	Project    string     `query:"project" doc:"Filter by project"`
	ProjectKey string     `query:"project_key" doc:"Filter by an opaque project key from /api/v1/projects/resolve; cannot be combined with project"`
	Sort       searchSort `query:"sort" enum:"relevance,recency" default:"relevance" doc:"Sort order"`
	Limit      int        `query:"limit" minimum:"0" doc:"Maximum number of results"`
	Cursor     int        `query:"cursor" minimum:"0" doc:"Pagination cursor"`
}

type contentSearchInput struct {
	Operation          string             `query:"operation" enum:"read,write" doc:"Search recorded file operations in tool input"`
	Pattern            string             `query:"pattern" doc:"Pattern to search for; mutually exclusive with concepts"`
	Concepts           []string           `query:"concepts,explode" doc:"Two to five semantic concepts that must all have evidence in one session; repeatable and mutually exclusive with pattern"`
	Mode               contentSearchMode  `query:"mode" enum:"substring,regex,literal,fts,terms,semantic,hybrid" doc:"Search mode"`
	KeywordFallback    bool               `query:"allow_keyword_fallback" doc:"Return hybrid keyword matches when semantic search is unavailable"`
	Scope              contentSearchScope `query:"scope" enum:"top,all,subordinate" doc:"Result scope: top, all, or subordinate (blank lexical scope keeps sidebar child filtering)"`
	SearchIntent       string             `header:"X-AgentsView-Search-Intent" doc:"Required for semantic/hybrid GET searches"`
	In                 string             `query:"in" doc:"Comma-separated content sources"`
	ExcludeSystem      bool               `query:"exclude_system" doc:"Exclude system messages"`
	FailedOnly         bool               `query:"failed_only" doc:"Search only tool results recorded as failed"`
	Tool               string             `query:"tool" doc:"Search only tool inputs and results of calls with this exact tool name"`
	Reveal             bool               `query:"reveal" doc:"Return unredacted secret matches for localhost callers"`
	Project            string             `query:"project" doc:"Filter by project"`
	ProjectKey         string             `query:"project_key" doc:"Filter by an opaque project key from /api/v1/projects/resolve; cannot be combined with project"`
	ExcludeProject     string             `query:"exclude_project" doc:"Exclude a project"`
	Machine            string             `query:"machine" doc:"Exact machine ID or alias, comma-separated IDs or aliases, or a unique whole display label (case-sensitive). Blank means all machines; unknown or ambiguous values return HTTP 400."`
	GitBranch          string             `query:"git_branch" doc:"Filter by branch name; multiple names use the branch list separator, and legacy project-qualified values remain accepted"`
	SessionID          string             `query:"session_id" doc:"Filter by exact full stored session ID"`
	GitBranchExact     string             `query:"git_branch_exact" doc:"Filter by exact raw git branch"`
	Agent              string             `query:"agent" doc:"Filter by agent"`
	Date               string             `query:"date" format:"date" doc:"Filter sessions active on this YYYY-MM-DD date"`
	DateFrom           string             `query:"date_from" format:"date" doc:"Filter sessions active on or after this date"`
	DateTo             string             `query:"date_to" format:"date" doc:"Filter sessions active on or before this date"`
	Timezone           string             `query:"timezone" doc:"IANA timezone for calendar-date filters; defaults to UTC"`
	ActiveSince        string             `query:"active_since" format:"date-time" doc:"Filter sessions active since this RFC3339 timestamp"`
	ExcludeActiveSince string             `query:"exclude_active_since" format:"date-time" doc:"Keep sessions whose ended_at, started_at, or created_at activity is at or before this RFC3339 timestamp"`
	IncludeChildren    bool               `query:"include_children" doc:"Include child sessions"`
	IncludeAutomated   bool               `query:"include_automated" doc:"Include automated sessions"`
	IncludeOneShot     bool               `query:"include_one_shot" doc:"Include one-shot sessions"`
	ExcludeSession     []string           `query:"exclude_session,explode" doc:"Session IDs to exclude; repeatable"`
	Limit              int                `query:"limit" minimum:"0" doc:"Maximum number of results"`
	Cursor             int                `query:"cursor" minimum:"0" doc:"Pagination cursor"`
	Context            int                `query:"context" doc:"Include N messages of context before and after each match (max 10)"`
}

func (s *Server) humaSearch(
	ctx context.Context,
	in *searchInput,
) (*jsonOutput[searchResponse], error) {
	query := strings.TrimSpace(in.Query)
	if query == "" {
		return nil, apiError(http.StatusBadRequest, "query required")
	}
	res, err := s.sessions.Search(ctx, service.SearchRequest{
		DateFrom:   in.DateFrom,
		DateTo:     in.DateTo,
		Timezone:   in.Timezone,
		Query:      query,
		Project:    in.Project,
		ProjectKey: in.ProjectKey,
		Sort:       string(in.Sort),
		Cursor:     in.Cursor,
		Limit:      in.Limit,
	})
	if err != nil {
		if errors.Is(err, db.ErrSearchRebuilding) {
			return nil, apiError(http.StatusServiceUnavailable, err.Error())
		}
		if errors.Is(err, service.ErrSearchUnavailable) {
			return nil, apiError(http.StatusNotImplemented, "search not available")
		}
		if _, ok := errors.AsType[*db.SearchInputError](err); ok {
			return nil, apiError(http.StatusBadRequest, err.Error())
		}
		if _, ok := errors.AsType[*service.ProjectFilterError](err); ok {
			return nil, apiError(http.StatusBadRequest, err.Error())
		}
		return nil, serverError(err)
	}
	return &jsonOutput[searchResponse]{
		Body: searchResponse{
			Query:   query,
			Results: res.Results,
			Count:   len(res.Results),
			Next:    res.NextCursor,
		},
	}, nil
}

func (s *Server) humaSearchContent(
	ctx context.Context,
	in *contentSearchInput,
) (_ *contentSearchOutput, err error) {
	started := time.Now()
	ctx = db.WithContentScanBudget(ctx)
	timezone, tzErr := db.NormalizeSessionTimezone(in.Timezone)
	logTimezone := timezone
	if tzErr != nil {
		logTimezone = in.Timezone
	}
	logMode := string(in.Mode)
	defer func() {
		wait := "n/a"
		if _, ok := s.db.(*db.DB); ok {
			wait = db.ContentScanWait(ctx).String()
		}
		status := "ok"
		if err != nil {
			status = "error"
		}
		log.Printf("content search: mode=%s date=%q date_from=%q date_to=%q active_since=%q exclude_active_since=%q timezone=%q wait=%s elapsed=%s status=%s",
			cmp.Or(logMode, "n/a"), in.Date, in.DateFrom, in.DateTo, in.ActiveSince, in.ExcludeActiveSince,
			logTimezone, wait, time.Since(started), status)
	}()
	if strings.TrimSpace(in.Pattern) == "" && len(in.Concepts) == 0 {
		return nil, apiError(http.StatusBadRequest, "pattern or concepts required")
	}
	normalized, err := service.NormalizeContentSearchRequest(service.ContentSearchRequest{
		Pattern: in.Pattern, Concepts: in.Concepts, Mode: string(in.Mode),
		Limit: in.Limit, Cursor: in.Cursor,
	})
	if err != nil {
		return nil, apiError(http.StatusBadRequest, err.Error())
	}
	logMode = cmp.Or(normalized.Mode, "substring")
	mode := contentSearchMode(normalized.Mode)
	if in.Reveal && !isLocalhostContext(ctx) {
		return nil, apiError(http.StatusForbidden, "reveal is only permitted from localhost")
	}
	if requiresSemanticSearchIntent(mode) &&
		in.SearchIntent != service.SemanticSearchIntentValue {
		return nil, apiError(http.StatusForbidden,
			"semantic and hybrid search require "+service.SemanticSearchIntentHeader)
	}
	if in.Scope != "" && !db.ContentSearchModeSupportsScope(string(mode)) {
		return nil, apiError(http.StatusBadRequest,
			db.ContentSearchScopeUnsupportedMsg)
	}
	var sources []string
	if in.In != "" {
		sources = strings.Split(in.In, ",")
	}
	if err := validateDateFilterValues(in.Date, in.DateFrom, in.DateTo, in.ActiveSince); err != nil {
		return nil, err
	}
	if tzErr != nil {
		return nil, apiError(http.StatusBadRequest, tzErr.Error())
	}
	res, err := s.sessions.SearchContent(ctx, service.ContentSearchRequest{
		Pattern:            in.Pattern,
		Concepts:           in.Concepts,
		Mode:               string(in.Mode),
		KeywordFallback:    in.KeywordFallback,
		Sources:            sources,
		ExcludeSystem:      in.ExcludeSystem,
		FailedOnly:         in.FailedOnly,
		Tool:               in.Tool,
		Operation:          in.Operation,
		Reveal:             in.Reveal,
		Project:            in.Project,
		ProjectKey:         in.ProjectKey,
		ExcludeProject:     in.ExcludeProject,
		Machine:            in.Machine,
		GitBranch:          in.GitBranch,
		SessionID:          in.SessionID,
		GitBranchExact:     in.GitBranchExact,
		Agent:              in.Agent,
		Date:               in.Date,
		DateFrom:           in.DateFrom,
		DateTo:             in.DateTo,
		Timezone:           timezone,
		ActiveSince:        in.ActiveSince,
		ExcludeActiveSince: in.ExcludeActiveSince,
		IncludeChildren:    in.IncludeChildren,
		IncludeAutomated:   in.IncludeAutomated,
		IncludeOneShot:     in.IncludeOneShot,
		ExcludeSessionIDs:  in.ExcludeSession,
		Scope:              string(in.Scope),
		Limit:              in.Limit,
		Cursor:             in.Cursor,
		Context:            in.Context,
	})
	if err != nil {
		if handled := handleHumaContextError(err); handled != nil {
			return nil, handled
		}
		if handled := handleHumaReadOnly(err); handled != nil {
			return nil, handled
		}
		if errors.Is(err, db.ErrSearchRebuilding) || errors.Is(err, db.ErrSemanticTransient) {
			// The search index is still rebuilding, or the embeddings
			// endpoint is unreachable at query time. Either can clear
			// on its own, so this must read as "temporarily unavailable, retry" (503)
			// rather than 501's "not implemented / disabled".
			return nil, apiError(http.StatusServiceUnavailable, err.Error())
		}
		if errors.Is(err, db.ErrSemanticUnavailable) {
			return nil, apiError(http.StatusNotImplemented, err.Error())
		}
		if handled := machineFilterHTTPError(err); handled != nil {
			return nil, handled
		}
		if _, ok := errors.AsType[*db.SearchInputError](err); ok {
			return nil, apiError(http.StatusBadRequest, err.Error())
		}
		if _, ok := errors.AsType[*service.ProjectFilterError](err); ok {
			return nil, apiError(http.StatusBadRequest, err.Error())
		}
		return nil, apiError(http.StatusInternalServerError, err.Error())
	}
	return s.contentSearchOutput(ctx, res), nil
}

func (s *Server) contentSearchOutput(ctx context.Context, res *service.ContentSearchResult) *contentSearchOutput {
	if res.EffectiveMode == "hybrid_keyword" && s.embeddingsRuntime != nil {
		status, _ := s.embeddingsRuntime.SetupStatus(ctx)
		// Keep multiline installer output out of search results.
		reason, _, _ := strings.Cut(status.Error, "\n")
		if reason = strings.TrimSpace(reason); reason != "" {
			res.Note += " " + reason
		}
	}
	if res.Matches == nil {
		res.Matches = []db.ContentMatch{}
	}
	out := &contentSearchOutput{Body: res}
	if deadline := db.ContentScanDeadline(ctx); !deadline.IsZero() {
		out.Deadline = deadline.UTC().Format(time.RFC3339Nano)
	}
	return out
}

func requiresSemanticSearchIntent(mode contentSearchMode) bool {
	return mode == "semantic" || mode == "hybrid"
}
