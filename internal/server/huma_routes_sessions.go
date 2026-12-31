package server

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/csv"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/analyticsdb"
	"go.kenn.io/agentsview/internal/db/listingdb"
	"go.kenn.io/agentsview/internal/db/usagedb"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/filewatch"
	"go.kenn.io/agentsview/internal/ingest"
	"go.kenn.io/agentsview/internal/launch"
	"go.kenn.io/agentsview/internal/money"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/antigravity"
	"go.kenn.io/agentsview/internal/parser/claude"
	"go.kenn.io/agentsview/internal/parser/providers"
	"go.kenn.io/agentsview/internal/pathutil"
	"go.kenn.io/agentsview/internal/publish"
	"go.kenn.io/agentsview/internal/secrets"
	"go.kenn.io/agentsview/internal/service"
	"go.kenn.io/agentsview/internal/sessionwatch"
	"go.kenn.io/agentsview/internal/shellquote"
	"go.kenn.io/agentsview/internal/signals"
	"go.kenn.io/agentsview/internal/stringutil"
	"go.kenn.io/kit/consolewindow"
	"go.kenn.io/kit/textcut"
)

func (s *Server) registerSessionRoutes() {
	group := huma.NewGroup(s.api, "/api/v1")
	configureRouteGroup(group, "Sessions")

	registerRoute(group, http.MethodGet, "/sessions/{id}/source-revision", "Read session source revision", s.humaSessionSourceRevision, s.humaTimeout(), func(op *huma.Operation) {
		op.Description = "Compare all four fields, including created_at, with the local session to check its revision on the replica. Divergent archive copies, including restored backups, can have matching fields and different transcripts. A missing session returns 404; an unavailable revision returns 501."
	})
	s.get(group, "/sessions", "List sessions", s.humaListSessions)
	s.get(group, "/sessions/sidebar-index", "List sidebar sessions", s.humaSidebarSessionIndex)
	s.get(group, "/session-ids/resolve", "Resolve session IDs", s.humaResolveSessionIDs)
	s.get(group, "/sessions/{id}", "Get session", s.humaGetSession)
	s.get(group, "/sessions/{id}/messages", "List session messages", s.humaGetMessages)
	s.post(group, "/sessions/{id}/messages/changes", "List changed session messages", s.humaMessageChanges)
	s.get(group, "/sessions/{id}/commits", "List session commits", s.humaSessionCommits)
	s.get(group, "/sessions/{id}/file-references", "Find session images in Docbank", s.humaFileReferences)
	s.get(group, "/sessions/{id}/tool-calls", "List session tool calls", s.humaToolCalls)
	s.get(group, "/sessions/{id}/tool-sequences", "Get session tool sequences", s.humaToolSequences)
	s.get(group, "/sessions/{id}/children", "List child sessions", s.humaGetChildSessions)
	s.get(group, "/sessions/{id}/activity", "Get session activity", s.humaGetSessionActivity)
	s.get(group, "/sessions/{id}/timing", "Get session timing", s.humaSessionTiming)
	// Huma does not infer nullability for pointers to object schemas.
	registry := s.api.OpenAPI().Components.Schemas
	timing := registry.Schema(reflect.TypeFor[db.SessionTiming](), false, "")
	timing.Properties["slowest_call"] = &huma.Schema{
		AnyOf: []*huma.Schema{registry.Schema(reflect.TypeFor[db.CallTiming](), true, ""), {Type: "null"}},
	}

	s.get(group, "/sessions/{id}/usage", "Get session usage", s.humaSessionUsage)
	s.stream(group, http.MethodGet, "/sessions/{id}/watch", "Watch session events", s.humaWatchSession)
	s.stream(group, http.MethodGet, "/events", "Watch server events", s.humaEvents)
	s.raw(group, http.MethodGet, "/sessions/{id}/export", "Export session as HTML", "text/html", s.humaExportSession)
	s.raw(group, http.MethodGet, "/sessions/{id}/md", "Export session as Markdown", "text/markdown", s.humaMarkdownSession)
	s.post(group, "/sessions/{id}/publish", "Publish session", s.humaPublishSession)
	s.post(group, "/sessions/{id}/resume", "Resume session", s.humaResumeSession)
	s.get(group, "/sessions/{id}/directory", "Get session directory", s.humaGetSessionDir)
	s.get(group, "/sessions/{id}/search", "Search within a session", s.humaSearchSession)
	s.post(group, "/sessions/{id}/open", "Open session directory", s.humaOpenSession)
	registerRoute(group, http.MethodPost, "/sessions/upload", "Upload a session export",
		s.humaUploadSession, s.humaTimeout(), removeMultipartFiles)
	s.patch(group, "/sessions/{id}/rename", "Rename session", s.humaRenameSession)
	s.post(group, "/sessions/batch-delete", "Batch delete sessions", s.humaBatchDeleteSessions)
	s.deleteRoute(group, "/sessions/{id}", "Delete session", s.humaDeleteSession)
	s.post(group, "/sessions/{id}/restore", "Restore session", s.humaRestoreSession)
	s.deleteRoute(group, "/sessions/{id}/permanent", "Permanently delete session", s.humaPermanentDeleteSession)
	s.get(group, "/trash", "List trash", s.humaListTrash)
	s.deleteRoute(group, "/trash", "Empty trash", s.humaEmptyTrash)
}

type messageDirection string

type markdownDepth string

type sessionFilterInput struct {
	Project          string            `query:"project" doc:"Filter by project"`
	ExcludeProject   string            `query:"exclude_project" doc:"Exclude a project"`
	Machine          string            `query:"machine" doc:"Exact machine ID or alias, comma-separated IDs or aliases, or a unique whole display label (case-sensitive). Blank means all machines; unknown or ambiguous values return HTTP 400."`
	GitBranch        string            `query:"git_branch" doc:"Filter by branch name; multiple names use the branch list separator, and legacy project-qualified values remain accepted"`
	Agent            string            `query:"agent" doc:"Filter by agent"`
	Date             string            `query:"date" format:"date" doc:"Filter sessions active on this YYYY-MM-DD date"`
	DateFrom         string            `query:"date_from" format:"date" doc:"Filter sessions active on or after this date"`
	DateTo           string            `query:"date_to" format:"date" doc:"Filter sessions active on or before this date"`
	Timezone         string            `query:"timezone" doc:"IANA timezone for calendar-date filters; defaults to UTC"`
	ActiveSince      string            `query:"active_since" format:"date-time" doc:"Filter sessions active since this RFC3339 timestamp"`
	MinMessages      int               `query:"min_messages" minimum:"0" doc:"Minimum total message count"`
	MaxMessages      int               `query:"max_messages" minimum:"0" doc:"Maximum total message count"`
	MinUserMessages  int               `query:"min_user_messages" minimum:"0" doc:"Minimum user message count"`
	IncludeOneShot   optionalBoolParam `query:"include_one_shot" doc:"Include one-shot sessions"`
	IncludeAutomated optionalBoolParam `query:"include_automated" doc:"Include automated sessions"`
	IncludeChildren  bool              `query:"include_children" doc:"Include child sessions"`
	IncludeSource    bool              `query:"include_source" doc:"Include available source file path, size, and archive-row update time on /sessions; accepted but ignored by /sessions/sidebar-index"`
	Outcome          string            `query:"outcome" doc:"Filter by detected outcome"`
	HealthGrade      string            `query:"health_grade" doc:"Filter by health grade"`
	Cursor           string            `query:"cursor" doc:"Opaque pagination cursor"`
	Limit            int               `query:"limit" minimum:"0" doc:"Maximum number of results"`
	Termination      string            `query:"termination" doc:"Filter by termination reason"`
	MinToolFailures  optionalIntParam  `query:"min_tool_failures" minimum:"0" doc:"Minimum tool failure count"`
	HasSecret        bool              `query:"has_secret" doc:"Filter sessions with secret findings"`
	Starred          bool              `query:"starred" doc:"Filter sessions by starred status"`
	Label            []string          `query:"label,explode" doc:"Keep sessions carrying this exact label; repeat to require several"`
	PR               string            `query:"pr" doc:"Keep sessions linked to a pull request: owner/repo, owner/repo#123, or github.com::owner/repo#123. Includes URLs in user prompts; a mention does not mean work was done on the PR"`
	OrderBy          string            `query:"order_by" default:"recent" doc:"Sort order: a comma-separated list of keys, each optionally suffixed :asc or :desc (e.g. messages:desc,started:asc). A key with no suffix uses the descending param, then its natural direction. Valid keys: recent, started, messages, user-messages, output-tokens, peak-context, failures, retries, edit-churn, compactions, context-pressure, health, secrets, id."`
	Descending       optionalBoolParam `query:"descending" doc:"Default sort direction for keys in order_by that carry no explicit :asc/:desc suffix"`
}

// SessionListFilters exposes the shared filters to Huma's embedded-field walk,
// which skips unexported anonymous fields.
type SessionListFilters = sessionFilterInput

// Batch selection belongs only to the session list, not sidebar discovery.
type listSessionsInput struct {
	Flat            bool              `query:"flat" doc:"Match child sessions individually when include_children is true"`
	ExclusionCounts optionalBoolParam `query:"exclusion_counts" doc:"Include default-exclusion counts; true also samples hidden children, false counts only one-shot and automated sessions. First page only."`
	SessionListFilters
	ProjectKey string `query:"project_key" doc:"Filter by an opaque project key from /api/v1/projects/resolve; cannot be combined with project"`
	Model      string `query:"model" doc:"Keep sessions with a message or usage event recorded under this exact model name at any time in the session; date filters select sessions by activity, not by when the model was used; applies to /api/v1/sessions, not /api/v1/sessions/sidebar-index"`
	IDs        string `query:"ids" doc:"Comma-separated list of 1 to 100 session IDs. Quote IDs containing commas or line breaks with RFC 4180 CSV quoting; IDs containing CRLF are rejected. Raw IDs include host copies; tilde-qualified IDs match exactly. Explicit filters intersect the selection; discovery exclusions do not apply."`
	IDsSet     bool
}

func (in *listSessionsInput) Resolve(ctx huma.Context) []error {
	// Huma treats an empty query value as omitted. Presence must be checked
	// separately so ?ids= fails closed instead of listing the archive.
	requestURL := ctx.URL()
	in.IDsSet = requestURL.Query().Has("ids")
	return nil
}

func parseSessionIDs(raw string) ([]string, error) {
	if strings.Contains(raw, "\r\n") {
		return nil, apiError(http.StatusBadRequest, "ids cannot contain CRLF")
	}
	members := strings.Split(raw, ",")
	reader := csv.NewReader(strings.NewReader(raw))
	reader.FieldsPerRecord = -1
	reader.TrimLeadingSpace = true
	if records, err := reader.ReadAll(); err == nil && len(records) == 1 &&
		service.SessionIDsRequireCSVEncoding(records[0]) {
		members = records[0]
	}
	if len(members) > service.MaxListSessionIDs {
		return nil, apiError(http.StatusBadRequest, "ids must contain 1 to 100 non-empty session IDs")
	}
	ids := make([]string, 0, len(members))
	seen := make(map[string]bool, len(members))
	for _, member := range members {
		id := strings.TrimSpace(member)
		if id == "" {
			return nil, apiError(http.StatusBadRequest, "ids must contain 1 to 100 non-empty session IDs")
		}
		if !seen[id] {
			ids = append(ids, id)
			seen[id] = true
		}
	}
	return ids, nil
}

type messageChangesInput struct {
	MessageListParams
	Body struct {
		Known []string `json:"known"`
	}
}

type MessageListInput struct {
	IncludeDigests bool `query:"include_digests" doc:"Include a digest for each message"`
	MessageListParams
}

type MessageListParams struct {
	IncludeDialogue  bool             `query:"include_dialogue" doc:"Include classified dialogue text keyed by message ordinal"`
	CompactBoundary  bool             `query:"compact_boundary" doc:"Only compact boundary messages"`
	ID               string           `path:"id" required:"true" doc:"Session ID"`
	Limit            int              `query:"limit" minimum:"0" doc:"Maximum number of messages"`
	Direction        messageDirection `query:"direction" enum:"asc,desc" doc:"Message ordering direction"`
	From             optionalIntParam `query:"from" minimum:"0" doc:"Starting message ordinal"`
	Around           optionalIntParam `query:"around" minimum:"0" doc:"Center a symmetric window on this ordinal (mutually exclusive with from/direction)"`
	Before           optionalIntParam `query:"before" minimum:"0" doc:"Messages before the around anchor (default 5)"`
	After            optionalIntParam `query:"after" minimum:"0" doc:"Messages after the around anchor (default 5)"`
	Roles            string           `query:"roles" doc:"Comma-separated roles to include, e.g. user,assistant"`
	ExpectedRevision string           `query:"expected_revision" doc:"Reject the read when the transcript revision no longer matches"`
	EvidenceSource   string           `query:"evidence_source" doc:"Opaque archive binding returned by an earlier evidence read"`
}

type searchSessionInput struct {
	ID    string `path:"id" required:"true" doc:"Session ID"`
	Query string `query:"q" doc:"Search query"`
}

type resolveSessionIDsInput struct {
	Partial   string `query:"partial" required:"true" doc:"Session ID substring or raw suffix"`
	Limit     int    `query:"limit" minimum:"0" maximum:"1000" doc:"Maximum number of matching IDs"`
	RawSuffix bool   `query:"raw_suffix" doc:"Use literal exact, colon-suffix, or host-tilde-suffix matching"`
}

type resolveSessionIDsResponse struct {
	IDs []string `json:"ids"`
	// RawSuffix acknowledges a completed suffix lookup.
	RawSuffix bool `json:"raw_suffix,omitempty"`
	// Trashed distinguishes an exact trashed ID from an ordinary miss.
	Trashed *bool `json:"trashed,omitempty"`
}

func (in *sessionFilterInput) listFilter() (service.ListFilter, error) {
	if err := validateDateFilterValues(in.Date, in.DateFrom, in.DateTo, in.ActiveSince); err != nil {
		return service.ListFilter{}, err
	}
	timezone, err := db.NormalizeSessionTimezone(in.Timezone)
	if err != nil {
		return service.ListFilter{}, apiError(http.StatusBadRequest, err.Error())
	}
	if _, err := listingdb.ParseSortSpec(in.OrderBy); err != nil {
		return service.ListFilter{}, apiError(http.StatusBadRequest, "invalid order_by: "+err.Error())
	}
	limit := clampLimit(in.Limit, db.DefaultSessionLimit, db.MaxSessionLimit)
	filter := service.ListFilter{
		Project:            in.Project,
		ExcludeProject:     in.ExcludeProject,
		Machine:            in.Machine,
		GitBranch:          in.GitBranch,
		Agent:              in.Agent,
		Date:               in.Date,
		DateFrom:           in.DateFrom,
		DateTo:             in.DateTo,
		Timezone:           timezone,
		ActiveSince:        in.ActiveSince,
		MinMessages:        in.MinMessages,
		MaxMessages:        in.MaxMessages,
		MinUserMessages:    in.MinUserMessages,
		IncludeOneShot:     in.IncludeOneShot.Value,
		OneShotFilterSet:   in.IncludeOneShot.IsSet,
		IncludeAutomated:   in.IncludeAutomated.Value,
		AutomatedFilterSet: in.IncludeAutomated.IsSet,
		IncludeChildren:    in.IncludeChildren,
		IncludeSource:      in.IncludeSource,
		Outcome:            in.Outcome,
		HealthGrade:        in.HealthGrade,
		Cursor:             in.Cursor,
		Limit:              limit,
		Termination:        in.Termination,
		HasSecret:          in.HasSecret,
		Starred:            in.Starred,
		Labels:             in.Label,
		PR:                 in.PR,
		OrderBy:            in.OrderBy,
		Descending:         optionalBoolValue(in.Descending),
	}
	if in.MinToolFailures.IsSet {
		filter.MinToolFailures = &in.MinToolFailures.Value
	}
	return filter, nil
}

func (in *sessionFilterInput) dbFilter(includeChildren bool) (db.SessionFilter, error) {
	if err := validateDateFilterValues(in.Date, in.DateFrom, in.DateTo, in.ActiveSince); err != nil {
		return db.SessionFilter{}, err
	}
	timezone, err := db.NormalizeSessionTimezone(in.Timezone)
	if err != nil {
		return db.SessionFilter{}, apiError(http.StatusBadRequest, err.Error())
	}
	// The order_by param is shared with the list route via this struct; reject
	// malformed specs here too (the dropped enum used to guard every route),
	// even though the sidebar index applies its own ordering and ignores it.
	if _, err := listingdb.ParseSortSpec(in.OrderBy); err != nil {
		return db.SessionFilter{}, apiError(http.StatusBadRequest, "invalid order_by: "+err.Error())
	}
	limit := 0
	if in.Limit > 0 {
		limit = clampLimit(in.Limit, db.DefaultSessionLimit, db.MaxSessionLimit)
	}
	pr, err := db.ParsePRFilter(in.PR)
	if err != nil {
		return db.SessionFilter{}, apiError(http.StatusBadRequest, err.Error())
	}
	labels, err := db.LabelFilterValues(in.Label)
	if err != nil {
		return db.SessionFilter{}, apiError(http.StatusBadRequest, err.Error())
	}
	filter := db.SessionFilter{
		Project:            in.Project,
		ExcludeProject:     in.ExcludeProject,
		Machine:            in.Machine,
		GitBranch:          in.GitBranch,
		Agent:              in.Agent,
		Date:               in.Date,
		DateFrom:           in.DateFrom,
		DateTo:             in.DateTo,
		Timezone:           timezone,
		ActiveSince:        in.ActiveSince,
		MinMessages:        in.MinMessages,
		MaxMessages:        in.MaxMessages,
		MinUserMessages:    in.MinUserMessages,
		ExcludeOneShot:     !in.IncludeOneShot.Value,
		OneShotFilterSet:   in.IncludeOneShot.IsSet,
		ExcludeAutomated:   !in.IncludeAutomated.Value,
		AutomatedFilterSet: in.IncludeAutomated.IsSet,
		IncludeChildren:    includeChildren,
		Cursor:             in.Cursor,
		Limit:              limit,
		Termination:        in.Termination,
		Starred:            in.Starred,
		Labels:             labels,
		PR:                 pr,
	}
	if in.Outcome != "" {
		filter.Outcome = strings.Split(in.Outcome, ",")
	}
	if in.HealthGrade != "" {
		filter.HealthGrade = strings.Split(in.HealthGrade, ",")
	}
	if in.MinToolFailures.IsSet {
		filter.MinToolFailures = &in.MinToolFailures.Value
	}
	if in.HasSecret {
		filter.HasSecret = true
		filter.SecretsRulesVersions = secrets.ActiveRulesVersions()
	}
	return filter, nil
}

func (s *Server) humaListSessions(
	ctx context.Context,
	in *listSessionsInput,
) (*jsonOutput[*service.SessionList], error) {
	filter, err := in.listFilter()
	if err != nil {
		return nil, err
	}
	filter.Flat = in.Flat
	filter.Model = in.Model
	filter.ProjectKey = in.ProjectKey
	filter.ExclusionCounts = optionalBoolValue(in.ExclusionCounts)
	if in.IDsSet {
		filter.IDs, err = parseSessionIDs(in.IDs)
		if err != nil {
			return nil, err
		}
	}
	page, err := s.sessions.List(ctx, filter)
	if err != nil {
		if errors.Is(err, listingdb.ErrInvalidCursor) {
			return nil, apiError(http.StatusBadRequest, "invalid cursor")
		}
		if errors.Is(err, db.ErrInvalidPRFilter) || errors.Is(err, db.ErrSessionLabelsInvalid) {
			return nil, apiError(http.StatusBadRequest, err.Error())
		}
		if _, ok := errors.AsType[*service.ProjectFilterError](err); ok {
			return nil, apiError(http.StatusBadRequest, err.Error())
		}
		return nil, serverError(err)
	}
	return &jsonOutput[*service.SessionList]{Body: page}, nil
}

type sidebarSessionIndexInput struct {
	SessionListFilters
	MaxDescendants int    `query:"max_descendants" minimum:"0" doc:"Keep this many newest descendants per root, plus their ancestors, the newest subagent, and shared branches. Zero keeps all descendants."`
	SessionID      string `query:"session_id" doc:"Return one root's tree under the current filters. Ignores limit and cannot be combined with cursor."`
}

func (s *Server) humaSidebarSessionIndex(
	ctx context.Context,
	in *sidebarSessionIndexInput,
) (*jsonOutput[listingdb.SidebarSessionIndex], error) {
	filter, err := in.dbFilter(true)
	if err != nil {
		return nil, err
	}
	filter.Machine, err = db.ResolveMachineFilter(ctx, s.db, filter.Machine)
	if err != nil {
		return nil, serverError(err)
	}
	if in.SessionID != "" {
		if filter.Cursor != "" {
			return nil, apiError(http.StatusBadRequest, "session_id cannot be combined with cursor")
		}
		filter.SessionID = in.SessionID
		filter.Limit = 0
	}
	index, err := s.db.GetSidebarSessionIndex(ctx, filter)
	if err != nil {
		if errors.Is(err, listingdb.ErrInvalidCursor) {
			return nil, apiError(http.StatusBadRequest, "invalid cursor")
		}
		return nil, serverError(err)
	}
	listingdb.TrimDescendants(&index, in.MaxDescendants)
	return &jsonOutput[listingdb.SidebarSessionIndex]{Body: index}, nil
}

func (s *Server) humaResolveSessionIDs(
	ctx context.Context,
	in *resolveSessionIDsInput,
) (*jsonOutput[resolveSessionIDsResponse], error) {
	var ids []string
	var err error
	if in.RawSuffix {
		ids, err = s.sessions.FindSessionIDsByRawSuffix(ctx, in.Partial, in.Limit)
	} else {
		ids, err = s.sessions.FindSessionIDsByPartial(ctx, in.Partial, in.Limit)
	}
	trashed := in.RawSuffix && errors.Is(err, db.ErrSessionTrashed)
	if err != nil && !trashed {
		if handled := handleHumaContextError(err); handled != nil {
			return nil, handled
		}
		if handled := handleHumaReadOnly(err); handled != nil {
			return nil, handled
		}
		return nil, serverError(err)
	}
	response := resolveSessionIDsResponse{IDs: ids, RawSuffix: in.RawSuffix}
	if in.RawSuffix {
		response.Trashed = new(trashed)
	}
	return &jsonOutput[resolveSessionIDsResponse]{Body: response}, nil
}

func (s *Server) humaGetSession(
	ctx context.Context,
	in *idPathInput,
) (*jsonOutput[*service.SessionDetail], error) {
	detail, err := s.sessions.Get(ctx, in.ID)
	if err != nil {
		return nil, serverError(err)
	}
	if detail == nil {
		return nil, apiError(http.StatusNotFound, "session not found")
	}
	return &jsonOutput[*service.SessionDetail]{Body: detail}, nil
}

func (s *Server) humaGetChildSessions(
	ctx context.Context,
	in *idPathInput,
) (*jsonOutput[[]db.Session], error) {
	children, err := s.db.GetChildSessions(ctx, in.ID)
	if err != nil {
		return nil, serverError(err)
	}
	if children == nil {
		children = []db.Session{}
	}
	return &jsonOutput[[]db.Session]{Body: children}, nil
}

func (s *Server) humaMessageChanges(ctx context.Context, in *messageChangesInput) (*jsonOutput[*service.MessageList], error) {
	out, err := s.humaGetMessages(ctx, &MessageListInput{MessageListParams: in.MessageListParams, IncludeDigests: true})
	if err != nil {
		return nil, err
	}
	known := make(map[string]bool, len(in.Body.Known))
	for _, digest := range in.Body.Known {
		known[digest] = true
	}
	list := out.Body
	messages, digests := list.Messages[:0], list.Digests[:0]
	for i, m := range list.Messages {
		digest := list.Digests[i]
		if known[digest] {
			list.Unchanged = append(list.Unchanged, m.Ordinal)
			continue
		}
		messages = append(messages, m)
		digests = append(digests, digest)
	}
	list.Messages, list.Digests = messages, digests
	return out, nil
}

func (s *Server) humaGetMessages(
	ctx context.Context,
	in *MessageListInput,
) (*jsonOutput[*service.MessageList], error) {
	if s.ingestionFreshness != nil {
		s.ingestionFreshness.RefreshSessionDuringStartupCatchup(ctx, in.ID)
	}
	limit := clampLimit(in.Limit, db.DefaultMessageLimit, db.MaxMessageLimit)
	filter := service.MessageFilter{
		Limit:            limit,
		Direction:        string(in.Direction),
		ExpectedRevision: in.ExpectedRevision,
		EvidenceSource:   in.EvidenceSource,
	}
	filter.CompactBoundaryOnly = in.CompactBoundary
	if in.From.IsSet {
		filter.From = &in.From.Value
	}
	if in.Around.IsSet {
		filter.Around = &in.Around.Value
	}
	if in.Before.IsSet {
		filter.Before = &in.Before.Value
	}
	if in.After.IsSet {
		filter.After = &in.After.Value
	}
	if in.Roles != "" {
		filter.Roles = splitTrimmedNonEmpty(in.Roles)
	}
	list, err := s.sessions.Messages(ctx, in.ID, filter)
	if err != nil {
		if errors.Is(err, service.ErrSourceChanged) {
			return nil, apiErrorWithCode(http.StatusConflict, "source_changed", err.Error())
		}
		if errors.Is(err, service.ErrRevisionBoundReadUnavailable) {
			return nil, apiError(http.StatusNotImplemented, err.Error())
		}
		if errors.Is(err, service.ErrAroundMutuallyExclusive) ||
			errors.Is(err, service.ErrBeforeAfterRequireAround) {
			return nil, apiError(http.StatusBadRequest, err.Error())
		}
		return nil, serverError(err)
	}
	if in.IncludeDigests {
		list.Digests = make([]string, 0, len(list.Messages))
		for i := range list.Messages {
			data, err := json.Marshal(&list.Messages[i], json.Deterministic(true))
			if err != nil {
				return nil, serverError(err)
			}
			sum := sha256.Sum256(data)
			list.Digests = append(list.Digests, base64.RawStdEncoding.EncodeToString(sum[:8]))
		}
	}
	if in.IncludeDialogue {
		list.DialogueText = make(map[int]string)
		for _, m := range list.Messages {
			if m.DialogueText != nil {
				list.DialogueText[m.Ordinal] = *m.DialogueText
			}
		}
	}
	return &jsonOutput[*service.MessageList]{Body: list}, nil
}

// splitTrimmedNonEmpty splits s on commas, trims surrounding whitespace from
// each part, and drops empty parts. This matches the CLI's `session search
// --in` convention (internal/cli/query/session_search.go) so a trailing or
// doubled comma (e.g. "user,") narrows the filter by one intended value
// instead of silently adding a spurious "" element that matches nothing.
func splitTrimmedNonEmpty(s string) []string {
	var out []string
	for part := range strings.SplitSeq(s, ",") {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}

func (s *Server) humaToolCalls(
	ctx context.Context,
	in *idPathInput,
) (*jsonOutput[*service.ToolCallList], error) {
	list, err := s.sessions.ToolCalls(ctx, in.ID)
	if err != nil {
		return nil, serverError(err)
	}
	return &jsonOutput[*service.ToolCallList]{Body: list}, nil
}

const (
	maxSessionToolSequences      = 20
	maxSessionToolSequenceCalls  = 10
	maxToolSequenceInputPreview  = 512
	maxToolSequenceResultPreview = 1024
)

type sessionToolSequencesResponse struct {
	SessionID          string                `json:"session_id"`
	TranscriptRevision string                `json:"transcript_revision"`
	TotalToolCalls     int                   `json:"total_tool_calls"`
	TotalSequences     int                   `json:"total_sequences"`
	OmittedSequences   int                   `json:"omitted_sequences"`
	TotalSequenceCalls int                   `json:"total_sequence_calls"`
	OmittedCalls       int                   `json:"omitted_calls"`
	Sequences          []sessionToolSequence `json:"sequences"`
}

type sessionToolSequence struct {
	Ending        string                    `json:"ending" enum:"recovered,abandoned,open,unknown"`
	Identical     bool                      `json:"identical"`
	NearIdentical bool                      `json:"near_identical"`
	ToolChanged   bool                      `json:"tool_changed"`
	TotalCalls    int                       `json:"total_calls"`
	OmittedCalls  int                       `json:"omitted_calls"`
	Calls         []sessionToolSequenceCall `json:"calls"`
}

type sessionToolSequenceCall struct {
	Ordinal              int    `json:"ordinal"`
	CallIndex            int    `json:"call_index"`
	ToolUseID            string `json:"tool_use_id"`
	CallFingerprint      string `json:"call_fingerprint" doc:"Tool name and input fingerprint a jump checks, since some agents derive tool IDs from position"`
	ToolName             string `json:"tool_name"`
	Outcome              string `json:"outcome" enum:"errored,empty,content,unknown"`
	Repeat               string `json:"repeat" enum:"none,identical,near_identical"`
	ToolChanged          bool   `json:"tool_changed"`
	InputPreview         string `json:"input_preview"`
	InputBytes           int    `json:"input_bytes"`
	InputOmittedBytes    int    `json:"input_omitted_bytes"`
	ResultPreview        string `json:"result_preview"`
	ResultBytes          *int   `json:"result_bytes"`
	ResultOmittedBytes   *int   `json:"result_omitted_bytes"`
	ResultContentUnknown bool   `json:"result_content_unknown"`
}

func (s *Server) humaToolSequences(
	ctx context.Context,
	in *idPathInput,
) (*jsonOutput[sessionToolSequencesResponse], error) {
	response, err := collectSessionToolSequences(ctx, s.db, in.ID)
	if err != nil {
		if errors.Is(err, db.ErrSessionChanged) {
			return nil, apiErrorWithCode(http.StatusConflict, "source_changed", err.Error())
		}
		if errors.Is(err, db.ErrSessionRevisionUnavailable) {
			return nil, apiErrorWithCode(http.StatusNotImplemented, "revision_unavailable", err.Error())
		}
		return nil, serverError(err)
	}
	if response == nil {
		return nil, apiError(http.StatusNotFound, "session not found")
	}
	return &jsonOutput[sessionToolSequencesResponse]{Body: *response}, nil
}

func collectSessionToolSequences(ctx context.Context, store archivedb.Store, id string) (*sessionToolSequencesResponse, error) {
	var messages []db.Message
	session, err := db.ReadSessionChecked(ctx, store, id, func(*db.Session) error {
		var err error
		messages, err = store.GetAllMessages(ctx, id)
		return err
	})
	if err != nil || session == nil {
		return nil, err
	}
	response := buildSessionToolSequences(session, signals.ProviderCalls(ingest.ExtractToolCallRows(messages)))
	// The checked read guarantees a revision; returning it lets the client tell these sequences from the transcript it shows.
	response.TranscriptRevision = *session.TranscriptRevision
	return &response, nil
}

func buildSessionToolSequences(
	session *db.Session,
	rows []signals.ToolCallRow,
) sessionToolSequencesResponse {
	extracted := signals.ExtractToolSequences(rows, parser.TerminationComplete(session.TerminationStatus))
	response := sessionToolSequencesResponse{
		SessionID:      session.ID,
		TotalToolCalls: len(extracted.Calls),
		TotalSequences: len(extracted.Sequences),
		Sequences:      make([]sessionToolSequence, 0, min(len(extracted.Sequences), maxSessionToolSequences)),
	}
	response.OmittedSequences = response.TotalSequences - min(response.TotalSequences, maxSessionToolSequences)
	for _, sequence := range extracted.Sequences {
		response.TotalSequenceCalls += sequence.End - sequence.Start
	}
	for _, sequence := range extracted.Sequences[:min(len(extracted.Sequences), maxSessionToolSequences)] {
		count := sequence.End - sequence.Start
		// A long sequence keeps its first calls and its last, so the panel still shows how it ended.
		indexes := make([]int, 0, min(count, maxSessionToolSequenceCalls))
		for i := sequence.Start; i < sequence.End && len(indexes) < maxSessionToolSequenceCalls-1; i++ {
			indexes = append(indexes, i)
		}
		if count > len(indexes) {
			indexes = append(indexes, sequence.End-1)
		}
		projected := sessionToolSequence{
			Ending:        string(sequence.Ending),
			Identical:     sequence.Identical,
			NearIdentical: sequence.NearIdentical,
			ToolChanged:   sequence.ToolChanged,
			TotalCalls:    count,
			OmittedCalls:  count - len(indexes),
			Calls:         make([]sessionToolSequenceCall, 0, len(indexes)),
		}
		for _, index := range indexes {
			projected.Calls = append(projected.Calls, projectSessionToolSequenceCall(rows[index], extracted.Calls[index]))
		}
		response.Sequences = append(response.Sequences, projected)
	}
	response.OmittedCalls = response.TotalSequenceCalls
	for _, sequence := range response.Sequences {
		response.OmittedCalls -= len(sequence.Calls)
	}
	return response
}

func projectSessionToolSequenceCall(
	row signals.ToolCallRow,
	outcome signals.ToolCallOutcome,
) sessionToolSequenceCall {
	inputPreview := strings.Clone(textcut.PrefixBytes(row.InputJSON, maxToolSequenceInputPreview))
	resultPreview := strings.Clone(textcut.PrefixBytes(row.ResultContent, maxToolSequenceResultPreview))
	call := sessionToolSequenceCall{
		Ordinal:              outcome.MessageOrdinal,
		CallIndex:            outcome.CallIndex,
		ToolUseID:            outcome.ToolUseID,
		CallFingerprint:      row.Fingerprint(),
		ToolName:             outcome.ToolName,
		Outcome:              string(outcome.Outcome),
		Repeat:               string(outcome.Repeat),
		ToolChanged:          outcome.ToolChanged,
		InputPreview:         inputPreview,
		InputBytes:           len(row.InputJSON),
		InputOmittedBytes:    len(row.InputJSON) - len(inputPreview),
		ResultPreview:        resultPreview,
		ResultContentUnknown: row.ResultContentUnknown,
	}
	resultLength := db.ResolveResultContentLength(row.ResultContent, row.ResultContentLength)
	knownEmpty := !row.ResultContentUnknown &&
		(signals.IsCompletedToolStatus(row.EventStatus) ||
			(row.EventStatus != "" && signals.IsFailure(row)))
	if resultLength > 0 || knownEmpty {
		call.ResultBytes = &resultLength
		omitted := resultLength - len(resultPreview)
		call.ResultOmittedBytes = &omitted
	}
	return call
}

func (s *Server) humaGetSessionActivity(
	ctx context.Context,
	in *idPathInput,
) (*jsonOutput[*analyticsdb.SessionActivityResponse], error) {
	resp, err := s.db.GetSessionActivity(ctx, in.ID)
	if err != nil {
		return nil, serverError(err)
	}
	return &jsonOutput[*analyticsdb.SessionActivityResponse]{Body: resp}, nil
}

func (s *Server) humaSessionTiming(
	ctx context.Context,
	in *idPathInput,
) (*jsonOutput[*db.SessionTiming], error) {
	timing, err := s.db.GetSessionTiming(ctx, in.ID)
	if err != nil {
		return nil, serverError(err)
	}
	if timing == nil {
		return nil, apiError(http.StatusNotFound, "session not found")
	}
	return &jsonOutput[*db.SessionTiming]{Body: timing}, nil
}

type sessionUsageResponse struct {
	SessionID         string      `json:"session_id"`
	Agent             string      `json:"agent"`
	Project           string      `json:"project"`
	TotalOutputTokens int         `json:"total_output_tokens"`
	PeakContextTokens int         `json:"peak_context_tokens"`
	HasTokenData      bool        `json:"has_token_data"`
	Cost              money.Money `json:"cost"`
	HasCost           bool        `json:"has_cost"`
	// CostUSD is a deprecated compatibility alias for
	// Cost.Microdollars/1e6; see usagedb.SessionUsage.CostUSD.
	CostUSD        *float64                        `json:"cost_usd,omitempty"`
	CostSource     export.CostSource               `json:"cost_source,omitempty"`
	AICredits      float64                         `json:"ai_credits,omitzero"`
	Models         []string                        `json:"models"`
	UnpricedModels []string                        `json:"unpriced_models"`
	BreakdownCount int                             `json:"breakdown_count"`
	SubagentCount  int                             `json:"subagent_count,omitzero"`
	Breakdown      []sessionUsageBreakdownResponse `json:"breakdown"`
	// ModelAliases maps a reported model to the group [model_aliases] names
	// for it. Models and breakdown rows keep the reported names, so callers
	// such as the CLI and MCP see what the source recorded; the web UI
	// applies this map to the names it displays.
	ModelAliases map[string]string `json:"model_aliases,omitempty"`
	// RecordedCost compares cost with the cost the agent recorded; present
	// only with breakdown=true and when a row carries a recorded cost.
	RecordedCost *usagedb.SessionRecordedCost `json:"recorded_cost,omitempty"`
	// SessionTotal is the usage total the agent recorded for the session
	// as a whole; see usagedb.SessionUsage.SessionTotal.
	SessionTotal        *db.SessionUsageTotal `json:"session_total,omitempty"`
	ServerRunning       bool                  `json:"server_running"`
	RollupCost          *money.Money          `json:"rollup_cost,omitempty"`
	RollupCostSource    export.CostSource     `json:"rollup_cost_source,omitempty"`
	HasRollupCost       *bool                 `json:"has_rollup_cost,omitempty"`
	RollupSubagentCount *int                  `json:"rollup_subagent_count,omitempty"`
	// PlanUsage carries codex-cloud plan figures. A session with only plan
	// usage keeps has_token_data and has_cost false.
	PlanUsage       *db.PlanUsageView       `json:"plan_usage,omitempty"`
	CaptureCoverage *db.CaptureCoverageView `json:"capture_coverage,omitempty"`
}

type sessionUsageInput struct {
	ID        string `path:"id" required:"true" doc:"Session ID"`
	Breakdown bool   `query:"breakdown" doc:"Include per-step breakdown rows"`
	Rollup    bool   `query:"rollup" doc:"Include explicit subagent descendant costs"`
	Subagents bool   `query:"subagents" doc:"Fold subagent descendant usage into the totals, models, and breakdown"`
}

type sessionUsageBreakdownResponse struct {
	Ordinal                  int         `json:"ordinal"`
	MessageOrdinal           *int        `json:"message_ordinal,omitempty"`
	Source                   string      `json:"source"`
	Label                    string      `json:"label"`
	Timestamp                string      `json:"timestamp"`
	Model                    string      `json:"model"`
	SubagentSessionID        string      `json:"subagent_session_id,omitempty"`
	InputTokens              int         `json:"input_tokens"`
	OutputTokens             int         `json:"output_tokens"`
	CacheCreationInputTokens int         `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int         `json:"cache_read_input_tokens"`
	WebSearchRequests        int         `json:"web_search_requests,omitzero"`
	Cost                     money.Money `json:"cost"`
	HasCost                  bool        `json:"has_cost"`
	// RecordedCost is the cost the agent recorded for this row, when it
	// recorded one; RecordedCostPriced reports that it priced the row
	// because the catalog has no rate for the model.
	RecordedCost       *money.Money `json:"recorded_cost,omitempty"`
	RecordedCostPriced bool         `json:"recorded_cost_priced,omitzero"`
}

type sessionUsageErrorBody struct {
	Code       string   `json:"code"`
	Message    string   `json:"message"`
	Candidates []string `json:"candidates,omitempty"`
}

type sessionUsageError struct {
	Status int                   `json:"-"`
	Body   sessionUsageErrorBody `json:"error"`
}

func (e *sessionUsageError) Error() string {
	return e.Body.Message
}

func (e *sessionUsageError) GetStatus() int {
	return e.Status
}

func newSessionUsageHumaResponse(usage *usagedb.SessionUsage) sessionUsageResponse {
	unpricedModels := usage.UnpricedModels
	if unpricedModels == nil {
		unpricedModels = []string{}
	}
	breakdown := make([]sessionUsageBreakdownResponse, 0, len(usage.Breakdown))
	for _, entry := range usage.Breakdown {
		breakdown = append(breakdown, sessionUsageBreakdownResponse{
			Ordinal:                  entry.Ordinal,
			MessageOrdinal:           entry.MessageOrdinal,
			Source:                   entry.Source,
			Label:                    entry.Label,
			Timestamp:                entry.Timestamp,
			Model:                    entry.Model,
			SubagentSessionID:        entry.SubagentSessionID,
			InputTokens:              entry.InputTokens,
			OutputTokens:             entry.OutputTokens,
			CacheCreationInputTokens: entry.CacheCreationInputTokens,
			CacheReadInputTokens:     entry.CacheReadInputTokens,
			WebSearchRequests:        entry.WebSearchRequests,
			Cost:                     entry.Cost,
			HasCost:                  entry.HasCost,
			RecordedCost:             entry.RecordedCost,
			RecordedCostPriced:       entry.RecordedCostPriced,
		})
	}
	return sessionUsageResponse{
		SessionID:         usage.SessionID,
		Agent:             usage.Agent,
		Project:           usage.Project,
		TotalOutputTokens: usage.TotalOutputTokens,
		PeakContextTokens: usage.PeakContextTokens,
		HasTokenData:      usage.HasTokenData,
		Cost:              usage.Cost,
		HasCost:           usage.HasCost,
		CostUSD:           usage.CostUSD,
		CostSource:        usage.CostSource,
		AICredits:         usage.AICredits,
		Models:            usage.Models,
		UnpricedModels:    unpricedModels,
		BreakdownCount:    usage.BreakdownCount,
		SubagentCount:     usage.SubagentCount,
		Breakdown:         breakdown,
		RecordedCost:      usage.RecordedCost,
		SessionTotal:      usage.SessionTotal,
		ServerRunning:     true,
		PlanUsage:         usage.PlanUsage.PlanUsageView(),
		CaptureCoverage:   usage.PlanUsage.CaptureCoverageView(),
	}
}

func (s *Server) humaSessionUsage(
	ctx context.Context,
	in *sessionUsageInput,
) (*jsonOutput[sessionUsageResponse], error) {
	response, err := s.exactSessionUsage(ctx, in)
	usageErr, ok := errors.AsType[*sessionUsageError](err)
	if !ok || (usageErr.Body.Code != "session_not_found" && usageErr.Body.Code != "ambiguous_session_id") {
		return response, err
	}
	if strings.Contains(in.ID, "~") {
		return nil, err
	}
	if agent, ok := parser.AgentByPrefix(in.ID); ok && agent.IDPrefix != "" {
		return nil, err
	}
	candidates, resolveErr := s.sessions.FindSessionIDsByRawSuffix(ctx, in.ID, 5)
	if resolveErr != nil && !errors.Is(resolveErr, db.ErrSessionTrashed) {
		return nil, sessionUsageQueryError(resolveErr)
	}
	switch len(candidates) {
	case 0:
		return nil, &sessionUsageError{Status: http.StatusNotFound, Body: sessionUsageErrorBody{
			Code: "session_not_found", Message: "session not found",
		}}
	case 1:
		resolved := *in
		resolved.ID = candidates[0]
		return s.exactSessionUsage(ctx, &resolved)
	default:
		return nil, &sessionUsageError{Status: http.StatusConflict, Body: sessionUsageErrorBody{
			Code: "ambiguous_session_id", Message: "multiple sessions match; retry with a canonical candidate ID", Candidates: candidates,
		}}
	}
}

func sessionUsageQueryError(err error) error {
	if handled := handleHumaContextError(err); handled != nil {
		return handled
	}
	if errors.Is(err, db.ErrDataPreparing) {
		headers := http.Header{}
		headers.Add("Retry-After", writerClosedRetryAfterSeconds)
		return huma.ErrorWithHeaders(&sessionUsageError{
			Status: http.StatusServiceUnavailable,
			Body: sessionUsageErrorBody{
				Code:    "data_preparing",
				Message: "Usage data is still being prepared. Retry shortly.",
			},
		}, headers)
	}
	if identity, ok := errors.AsType[*db.SessionIdentityError](err); ok && identity.State == "ambiguous" {
		return &sessionUsageError{Status: http.StatusConflict, Body: sessionUsageErrorBody{
			Code: "ambiguous_session_id", Message: "multiple sessions match; retry with a canonical candidate ID",
			Candidates: identity.Variants[:min(len(identity.Variants), 5)],
		}}
	}
	return &sessionUsageError{Status: http.StatusInternalServerError, Body: sessionUsageErrorBody{
		Code: "usage_query_failed", Message: "failed to query session usage",
	}}
}

func (s *Server) exactSessionUsage(
	ctx context.Context,
	in *sessionUsageInput,
) (*jsonOutput[sessionUsageResponse], error) {
	if in.Rollup {
		rollup, err := service.GetSessionUsageRollup(ctx, s.db, in.ID, in.Breakdown)
		if err != nil {
			return nil, sessionUsageQueryError(err)
		}
		if rollup == nil {
			return nil, &sessionUsageError{Status: http.StatusNotFound, Body: sessionUsageErrorBody{Code: "session_not_found", Message: "session not found"}}
		}
		// The comparison covers the rows of this response's breakdown, which
		// is the session's own usage; rollup_* fields carry the subagents.
		if rollup.Usage.RecordedCost, err = usagedb.SummarizeRecordedCost(rollup.Usage.Breakdown); err != nil {
			return nil, sessionUsageQueryError(err)
		}
		body := newSessionUsageHumaResponse(rollup.Usage)
		if rollup.HasCost {
			body.RollupCost = &rollup.Cost
			body.RollupCostSource = rollup.CostSource
		}
		body.HasRollupCost = &rollup.HasCost
		body.RollupSubagentCount = &rollup.SubagentCount
		body.ModelAliases = s.modelGroups.Aliases()
		return &jsonOutput[sessionUsageResponse]{Body: body}, nil
	}
	// `subagents` is additive: it changes the totals, models and breakdown
	// in place rather than adding parallel rollup_* fields, so a caller
	// (the CLI) gets one combined document. `rollup` above keeps its own
	// shape because the SPA reads those fields.
	var usage *usagedb.SessionUsage
	var err error
	if in.Subagents {
		usage, err = service.SessionUsageWithSubagents(
			ctx, s.db, in.ID, in.Breakdown)
	} else {
		usage, err = s.db.GetSessionUsage(ctx, in.ID, in.Breakdown)
	}
	if err != nil {
		return nil, sessionUsageQueryError(err)
	}
	if usage != nil {
		if usage.RecordedCost, err = usagedb.SummarizeRecordedCost(usage.Breakdown); err != nil {
			return nil, sessionUsageQueryError(err)
		}
	}
	if usage == nil {
		return nil, &sessionUsageError{
			Status: http.StatusNotFound,
			Body: sessionUsageErrorBody{
				Code:    "session_not_found",
				Message: "session not found",
			},
		}
	}
	body := newSessionUsageHumaResponse(usage)
	body.ModelAliases = s.modelGroups.Aliases()
	return &jsonOutput[sessionUsageResponse]{Body: body}, nil
}

func (s *Server) humaSearchSession(
	ctx context.Context,
	in *searchSessionInput,
) (*jsonOutput[ordinalsResponse], error) {
	if in.Query == "" {
		return &jsonOutput[ordinalsResponse]{Body: ordinalsResponse{Ordinals: []int{}}}, nil
	}
	ordinals, err := s.db.SearchSession(ctx, in.ID, in.Query)
	if err != nil {
		return nil, serverError(err)
	}
	if ordinals == nil {
		ordinals = []int{}
	}
	return &jsonOutput[ordinalsResponse]{Body: ordinalsResponse{Ordinals: ordinals}}, nil
}

type ordinalsResponse struct {
	Ordinals []int `json:"ordinals"`
}

type sessionDirectoryResponse struct {
	Path string `json:"path"`
}

type openRequest struct {
	OpenerID string `json:"opener_id"`
}

// resumeRequest is the JSON body for POST /api/v1/sessions/{id}/resume.
type resumeRequest struct {
	SkipPermissions bool   `json:"skip_permissions,omitempty"`
	ForkSession     bool   `json:"fork_session,omitempty"`
	FromOrdinal     *int   `json:"from_ordinal,omitempty"`
	CommandOnly     bool   `json:"command_only,omitempty"`
	OpenerID        string `json:"opener_id,omitempty"`
}

// resumeResponse is the JSON response for a resume request.
type resumeResponse struct {
	Launched bool   `json:"launched"`
	Terminal string `json:"terminal,omitempty"`
	Command  string `json:"command"`
	Cwd      string `json:"cwd,omitempty"`
	Error    string `json:"error,omitempty"`
}

type openSessionInput struct {
	ID   string `path:"id" required:"true" doc:"Session ID"`
	Body openRequest
}

type openSessionResponse struct {
	Launched bool   `json:"launched"`
	Opener   string `json:"opener"`
	Path     string `json:"path"`
}

type publishSessionInput struct {
	ID     string `path:"id" required:"true" doc:"Session ID"`
	Secret bool   `query:"secret" doc:"Create a secret gist instead of a public one"`
	Reveal bool   `query:"reveal" doc:"Publish unredacted secret values; localhost callers only"`
}

type renameSessionInput struct {
	ID   string `path:"id" required:"true" doc:"Session ID"`
	Body renameRequest
}

type renameRequest struct {
	DisplayName *string `json:"display_name"`
}

type trashResponse struct {
	Sessions []db.Session `json:"sessions"`
}

type emptyTrashResponse struct {
	Deleted int `json:"deleted"`
}

func (s *Server) humaGetSessionDir(
	ctx context.Context,
	in *idPathInput,
) (*jsonOutput[sessionDirectoryResponse], error) {
	if s.db.ReadOnly() {
		return nil, apiError(http.StatusNotImplemented, "not available in remote mode")
	}
	session, err := s.db.GetSessionFull(ctx, in.ID)
	if err != nil {
		return nil, internalError("get session directory", err)
	}
	if session == nil || session.DeletedAt != nil {
		return nil, apiError(http.StatusNotFound, "session not found")
	}
	return s.sessionDirectoryOutput(ctx, session)
}

// sessionDirectoryOutput hides reassigned paths in copied archives.
func (s *Server) sessionDirectoryOutput(
	ctx context.Context, session *db.Session,
) (*jsonOutput[sessionDirectoryResponse], error) {
	detached, err := s.hostPathsDetached(ctx)
	if err != nil || detached {
		return &jsonOutput[sessionDirectoryResponse]{}, err
	}
	return &jsonOutput[sessionDirectoryResponse]{
		Body: sessionDirectoryResponse{Path: launch.ResolveSessionPath(session, filepath.IsAbs)},
	}, nil
}

// requireLocalHostActions rejects host actions in remote and copied archives.
func (s *Server) requireLocalHostActions(ctx context.Context) error {
	if s.db.ReadOnly() {
		return apiError(http.StatusNotImplemented, "not available in remote mode")
	}
	return s.requireAttachedHostPaths(ctx)
}

// requireAttachedHostPaths rejects host actions in copied archives.
func (s *Server) requireAttachedHostPaths(ctx context.Context) error {
	detached, err := s.hostPathsDetached(ctx)
	if err != nil {
		return err
	}
	if detached {
		return apiError(http.StatusConflict, "session actions are unavailable in a copied archive")
	}
	return nil
}

func (s *Server) hostPathsDetached(ctx context.Context) (bool, error) {
	database, ok := s.db.(*archivedb.DB)
	if !ok {
		return false, nil
	}
	detached, err := database.HostPathsDetached(ctx)
	if err != nil {
		return false, serverError(err)
	}
	return detached, nil
}

// resumeSession returns the live session after rejecting copied archives.
func (s *Server) resumeSession(ctx context.Context, id string) (*db.Session, error) {
	session, err := s.db.GetSessionFull(ctx, id)
	if err != nil {
		return nil, internalError("resume: session lookup failed", err)
	}
	if session == nil || session.DeletedAt != nil {
		return nil, apiError(http.StatusNotFound, "session not found")
	}
	return session, s.requireAttachedHostPaths(ctx)
}

func (s *Server) humaOpenSession(
	ctx context.Context,
	in *openSessionInput,
) (*jsonOutput[openSessionResponse], error) {
	if err := s.requireLocalHostActions(ctx); err != nil {
		return nil, err
	}
	session, err := s.db.GetSessionFull(ctx, in.ID)
	if err != nil {
		return nil, internalError("open session lookup", err)
	}
	if session == nil || session.DeletedAt != nil {
		return nil, apiError(http.StatusNotFound, "session not found")
	}
	projectDir := launch.ResolveSessionDir(session)
	if projectDir == "" {
		return nil, apiError(http.StatusBadRequest, "session has no project directory")
	}
	openers := s.detectOpeners()
	var opener *launch.Opener
	for i := range openers {
		if openers[i].ID == in.Body.OpenerID {
			opener = &openers[i]
			break
		}
	}
	if opener == nil {
		return nil, apiError(http.StatusBadRequest,
			fmt.Sprintf("opener %q not found", in.Body.OpenerID))
	}
	if err := launch.Open(ctx, *opener, projectDir); err != nil {
		return nil, apiError(http.StatusInternalServerError, "failed to launch")
	}
	return &jsonOutput[openSessionResponse]{
		Body: openSessionResponse{
			Launched: true,
			Opener:   opener.Name,
			Path:     projectDir,
		},
	}, nil
}

// gistDescription names a published session by its project and the start of
// its first prompt. Unless reveal is set, the prompt is masked. The stored
// first prompt is a preview cut to 300 characters, so a long private key block
// can lose its END line, and the detector needs that line to match the block.
// The description therefore ends before any private key header that masking
// left in place.
func gistDescription(project string, firstMessage *string, reveal bool) string {
	first := ""
	if firstMessage != nil {
		first = *firstMessage
		if !reveal {
			first = cutAtPrivateKeyHeader(secrets.Redact(first))
		}
		first = stringutil.TruncateRunes(first, 100, "...")
	}
	return fmt.Sprintf("Agent session: %s - %s", project, first)
}

// cutAtPrivateKeyHeader returns text up to its first "-----BEGIN ... PRIVATE
// KEY-----" header, with trailing whitespace removed.
func cutAtPrivateKeyHeader(text string) string {
	const begin = "-----BEGIN "
	for i := 0; ; {
		j := strings.Index(text[i:], begin)
		if j < 0 {
			return text
		}
		start := i + j
		i = start + len(begin)
		name, _, closed := strings.Cut(text[i:], "-----")
		if closed && strings.HasSuffix(name, "PRIVATE KEY") && !strings.Contains(name, "\n") {
			return strings.TrimRight(text[:start], " \t\r\n")
		}
	}
}

func (s *Server) humaPublishSession(
	ctx context.Context,
	in *publishSessionInput,
) (*jsonOutput[publish.PublishResponse], error) {
	if err := requireLocalReveal(ctx, in.Reveal); err != nil {
		return nil, err
	}
	token := s.githubToken(ctx, "github.com")
	if token == "" {
		return nil, apiError(http.StatusUnauthorized, "GitHub token not configured")
	}
	session, msgs, err := s.sessionWithMessages(ctx, in.ID, in.Reveal)
	if err != nil {
		return nil, err
	}
	htmlContent := publish.SessionHTML(session, msgs)
	filename := session.Project + "-" + publish.FormatDateShort(session.StartedAt) + ".html"
	description := gistDescription(session.Project, session.FirstMessage, in.Reveal)
	resp, err := publish.HTMLGist(ctx, token, filename, description, htmlContent, !in.Secret)
	if err != nil {
		return nil, apiError(http.StatusBadGateway, err.Error())
	}
	return &jsonOutput[publish.PublishResponse]{Body: *resp}, nil
}

func (s *Server) humaRenameSession(
	ctx context.Context,
	in *renameSessionInput,
) (*jsonOutput[*db.Session], error) {
	session, err := s.db.GetSession(ctx, in.ID)
	if err != nil {
		return nil, internalError("rename session lookup", err)
	}
	if session == nil {
		return nil, apiError(http.StatusNotFound, "session not found")
	}
	displayName := in.Body.DisplayName
	if displayName != nil && *displayName == "" {
		displayName = nil
	}
	if err := s.db.RenameSession(ctx, in.ID, displayName); err != nil {
		if handled := handleHumaReadOnly(err); handled != nil {
			return nil, handled
		}
		return nil, internalError("rename session", err)
	}

	updated, err := s.db.GetSession(ctx, in.ID)
	if err != nil {
		return nil, internalError("rename session readback", err)
	}
	if updated == nil {
		return nil, apiError(http.StatusNotFound, "session not found")
	}
	return &jsonOutput[*db.Session]{Body: updated}, nil
}

func (s *Server) humaDeleteSession(
	ctx context.Context,
	in *idPathInput,
) (*noContentOutput, error) {
	session, err := s.db.GetSessionFull(ctx, in.ID)
	if err != nil {
		return nil, internalError("delete session lookup", err)
	}
	if session == nil {
		return nil, apiError(http.StatusNotFound, "session not found")
	}
	if err := s.db.SoftDeleteSession(ctx, in.ID); err != nil {
		if handled := handleHumaReadOnly(err); handled != nil {
			return nil, handled
		}
		return nil, internalError("soft delete session", err)
	}
	s.notifySessionMutation()
	return &noContentOutput{Status: http.StatusNoContent}, nil
}

type batchDeleteInput struct {
	Body struct {
		SessionIDs []string `json:"session_ids" required:"true" doc:"Session IDs to soft-delete"`
	}
}

// notifySessionMutation reports a completed session-lifecycle change to the
// registered notifier, if any.
func (s *Server) notifySessionMutation() {
	if s.sessionMutationNotify != nil {
		s.sessionMutationNotify()
	}
}

func (s *Server) humaBatchDeleteSessions(ctx context.Context,
	in *batchDeleteInput,
) (*noContentOutput, error) {
	if len(in.Body.SessionIDs) == 0 {
		return &noContentOutput{Status: http.StatusNoContent}, nil
	}
	if _, err := s.db.SoftDeleteSessions(ctx, in.Body.SessionIDs); err != nil {
		if handled := handleHumaReadOnly(err); handled != nil {
			return nil, handled
		}
		return nil, internalError("batch delete sessions", err)
	}
	s.notifySessionMutation()
	return &noContentOutput{Status: http.StatusNoContent}, nil
}

func (s *Server) humaRestoreSession(ctx context.Context,
	in *idPathInput,
) (*noContentOutput, error) {
	var n int64
	var err error
	ids := []string{in.ID}
	if local, ok := s.db.(*archivedb.DB); ok {
		ids, err = local.RestoreSessionIDs(ctx, in.ID)
		n = int64(len(ids))
	} else {
		n, err = s.db.RestoreSession(ctx, in.ID)
	}
	if err != nil {
		if handled := handleHumaReadOnly(err); handled != nil {
			return nil, handled
		}
		return nil, internalError("restore session", err)
	}
	if n == 0 {
		return nil, apiError(http.StatusNotFound, "session not found or not in trash")
	}
	if s.engine != nil {
		// Restoring changes no source file, so fallback polling must reconcile
		// to read a transcript that changed while the session was in the trash.
		s.engine.ForgetPollScans()
	}
	if s.ingestionFreshness != nil {
		for _, id := range ids {
			s.ingestionFreshness.QueueRestoredSession(ctx, id)
		}
	}
	if s.broadcaster != nil {
		s.broadcaster.Emit("sessions")
	}
	s.notifySessionMutation()
	return &noContentOutput{Status: http.StatusNoContent}, nil
}

func (s *Server) humaPermanentDeleteSession(ctx context.Context,
	in *idPathInput,
) (*noContentOutput, error) {
	n, err := s.db.DeleteSessionIfTrashed(ctx, in.ID)
	if err != nil {
		if handled := handleHumaReadOnly(err); handled != nil {
			return nil, handled
		}
		return nil, internalError("permanent delete session", err)
	}
	if n == 0 {
		return nil, apiError(http.StatusConflict, "session not found or not in trash")
	}
	s.notifySessionMutation()
	return &noContentOutput{Status: http.StatusNoContent}, nil
}

func (s *Server) humaListTrash(
	ctx context.Context,
	_ *emptyInput,
) (*jsonOutput[trashResponse], error) {
	sessions, err := s.db.ListTrashedSessions(ctx)
	if err != nil {
		return nil, internalError("list trashed sessions", err)
	}
	return &jsonOutput[trashResponse]{Body: trashResponse{Sessions: sessions}}, nil
}

func (s *Server) humaEmptyTrash(ctx context.Context,
	_ *emptyInput,
) (*jsonOutput[emptyTrashResponse], error) {
	count, err := s.db.EmptyTrash(ctx)
	if err != nil {
		if handled := handleHumaReadOnly(err); handled != nil {
			return nil, handled
		}
		return nil, internalError("empty trash", err)
	}
	s.notifySessionMutation()
	return &jsonOutput[emptyTrashResponse]{Body: emptyTrashResponse{Deleted: count}}, nil
}

type uploadSessionInput struct {
	Project      string `query:"project" required:"true" doc:"Project for imported session"`
	Machine      string `query:"machine" default:"remote" doc:"Machine name for imported session"`
	AllowShorter bool   `query:"allow_shorter" doc:"Permit replacing an existing session with fewer messages"`
	RawBody      huma.MultipartFormFiles[uploadSessionForm]
}

type uploadSessionForm struct {
	File huma.FormFile `form:"file" contentType:"application/octet-stream" required:"true"`
}

type uploadSessionResponse struct {
	SessionID string `json:"session_id"`
	Project   string `json:"project"`
	Machine   string `json:"machine"`
	Messages  int    `json:"messages"`
	Sessions  int    `json:"sessions"`
}

type markdownBlock string

type markdownInput struct {
	Visible bool            `query:"visible" doc:"Apply transcript row visibility even when no block types are hidden"`
	Hide    []markdownBlock `query:"hide,explode" enum:"user,assistant,thinking,tool,code,system,hook" doc:"Block types to leave out, matching the transcript View menu"`
	ID      string          `path:"id" required:"true" doc:"Session ID"`
	Depth   markdownDepth   `query:"depth" enum:"1,all" doc:"Child session depth"`
	Reveal  bool            `query:"reveal" doc:"Export unredacted secret values; localhost callers only"`
}

type exportSessionInput struct {
	ID     string `path:"id" required:"true" doc:"Session ID"`
	Reveal bool   `query:"reveal" doc:"Export unredacted secret values; localhost callers only"`
}

// sessionWithMessages loads a session for HTML export or publishing. Unless
// reveal is set, it masks detected secrets in the messages. Callers check
// requireLocalReveal first.
func (s *Server) sessionWithMessages(
	ctx context.Context,
	id string,
	reveal bool,
) (*db.Session, []db.Message, error) {
	session, err := s.db.GetSession(ctx, id)
	if err != nil {
		return nil, nil, apiError(http.StatusInternalServerError, err.Error())
	}
	if session == nil {
		return nil, nil, apiError(http.StatusNotFound, "session not found")
	}
	msgs, err := s.db.GetAllMessages(ctx, id)
	if err != nil {
		return nil, nil, apiError(http.StatusInternalServerError, err.Error())
	}
	return session, publish.Messages(msgs, reveal), nil
}

// requireLocalReveal rejects a request to reveal secrets from a caller that
// is not on localhost, as secret listing and search do.
func requireLocalReveal(ctx context.Context, reveal bool) error {
	if reveal && !isLocalhostContext(ctx) {
		return apiError(http.StatusForbidden, "reveal is only permitted from localhost")
	}
	return nil
}

func (s *Server) humaExportSession(
	ctx context.Context,
	in *exportSessionInput,
) (*bytesOutput, error) {
	if err := requireLocalReveal(ctx, in.Reveal); err != nil {
		return nil, err
	}
	session, msgs, err := s.sessionWithMessages(ctx, in.ID, in.Reveal)
	if err != nil {
		return nil, err
	}
	htmlContent := publish.SessionHTML(session, msgs)
	filename := pathutil.SanitizeFilename(session.Project + "-" + publish.FormatDateShort(session.StartedAt) + ".html")
	return &bytesOutput{
		ContentType:        "text/html; charset=utf-8",
		ContentDisposition: fmt.Sprintf(`attachment; filename="%s"`, filename),
		Body:               []byte(htmlContent),
	}, nil
}

func (s *Server) humaMarkdownSession(
	ctx context.Context,
	in *markdownInput,
) (*bytesOutput, error) {
	if err := requireLocalReveal(ctx, in.Reveal); err != nil {
		return nil, err
	}
	depth := string(in.Depth)
	tree, err := publish.LoadSessionTree(ctx, s.db, in.ID, depth, in.Reveal, map[string]bool{}, 0)
	if err != nil {
		return nil, serverError(err)
	}
	if tree == nil || tree.Session == nil {
		return nil, apiError(http.StatusNotFound, "session not found")
	}
	hide := map[string]bool{}
	for _, block := range in.Hide {
		hide[string(block)] = true
	}
	md := publish.SessionMarkdown(tree, publish.MarkdownOptions{Depth: depth, Hide: hide, Visible: in.Visible})
	filename := pathutil.SanitizeFilename(tree.Session.Project + "-" + publish.FormatDateShort(tree.Session.StartedAt) + ".md")
	return &bytesOutput{
		ContentType:        "text/markdown; charset=utf-8",
		ContentDisposition: fmt.Sprintf(`inline; filename="%s"`, filename),
		Body:               []byte(md),
	}, nil
}

func (s *Server) humaWatchSession(
	ctx context.Context,
	in *idPathInput,
) (*huma.StreamResponse, error) {
	sess, err := s.sessions.Get(ctx, in.ID)
	if err != nil {
		return nil, serverError(err)
	}
	if sess == nil {
		return nil, apiError(http.StatusNotFound, "session not found: "+in.ID)
	}
	return &huma.StreamResponse{Body: func(hctx huma.Context) {
		stream, ok := newHumaSSEStream(hctx)
		if !ok {
			writeHumaJSON(hctx, http.StatusInternalServerError,
				apiResponseError{Message: "streaming not supported"})
			return
		}
		streamCtx := hctx.Context()
		updates := s.sessionMonitor(streamCtx, in.ID)
		if !stream.Send("session_ready", in.ID) {
			return
		}
		heartbeat := time.NewTicker(
			sessionwatch.PollInterval * sessionwatch.HeartbeatTicks,
		)
		defer heartbeat.Stop()
		s.sendSessionFrame(streamCtx, stream, in.ID, false, false)
		for {
			select {
			case <-streamCtx.Done():
				return
			case _, ok := <-updates:
				if !ok {
					return
				}
				if !s.sendSessionFrame(streamCtx, stream, in.ID, true, false) {
					return
				}
			case <-heartbeat.C:
				stream.Send("heartbeat", time.Now().UTC().Format(time.RFC3339))
			}
		}
	}}, nil
}

func (s *Server) sendSessionFrame(ctx context.Context, stream *SSEStream, id string, update, versioned bool) bool {
	if update {
		identityFailed := false
		if identity, ok := s.db.(db.SessionWatchStateStore); ok {
			state, err := identity.GetSessionWatchState(id)
			if err != nil {
				if !versioned {
					return false
				}
				identityFailed = true
			} else if !stream.SendJSON("session.identity", state) {
				return false
			} else if state.State != db.SessionWatchResolved {
				return true
			}
		}
		marker := ""
		if versioned && !identityFailed {
			marker = s.sessionMarker(ctx, id)
		}
		if versioned && !stream.SendWithID(marker, "session_updated", id) {
			return false
		}
		if !versioned && !stream.Send("session_updated", id) {
			return false
		}
	}
	if t, err := s.db.GetSessionTiming(ctx, id); err != nil {
		log.Printf("session timing: %v", err)
	} else if t != nil {
		stream.SendJSON("session.timing", t)
	}
	return true
}

func (s *Server) sessionMarker(ctx context.Context, id string) string {
	marker, err := s.db.GetSessionTreeMarker(ctx, id)
	if err != nil {
		return ""
	}
	return marker.Marker
}

type eventsInput struct {
	Sessions []string `query:"session,explode" doc:"Session IDs to watch; repeat for each session"`
}

func (s *Server) humaEvents(ctx context.Context, in *eventsInput) (*huma.StreamResponse, error) {
	if s.broadcaster == nil && len(in.Sessions) == 0 {
		return nil, huma.ErrorWithHeaders(
			apiError(http.StatusServiceUnavailable, "events not available in this mode"),
			http.Header{"Retry-After": []string{"300"}},
		)
	}
	var found, missing []string
	for _, id := range in.Sessions {
		if identity, ok := s.db.(db.SessionWatchStateStore); ok {
			state, err := identity.GetSessionWatchState(id)
			if err != nil {
				if ctx.Err() != nil {
					return nil, serverError(err)
				}
				log.Printf("session watch state %q: %v", id, err)
			}
			if err == nil && state.State != db.SessionWatchResolved {
				missing = append(missing, id)
				continue
			}
		}
		sess, err := s.sessions.Get(ctx, id)
		if err != nil {
			if ctx.Err() != nil {
				return nil, serverError(err)
			}
			log.Printf("session watch %q: %v", id, err)
			found = append(found, id)
			continue
		}
		if sess == nil {
			missing = append(missing, id)
			continue
		}
		found = append(found, id)
	}
	return &huma.StreamResponse{Body: func(hctx huma.Context) {
		stream, ok := newHumaSSEStream(hctx)
		if !ok {
			writeHumaJSON(hctx, http.StatusInternalServerError,
				apiResponseError{Message: "streaming not supported"})
			return
		}
		ctx, cancel := context.WithCancel(hctx.Context())
		defer cancel()
		var sub <-chan Event
		if s.broadcaster != nil {
			var unsub func()
			sub, unsub = s.broadcaster.Subscribe()
			defer unsub()
			defer s.holdSyncInterval(filewatch.LiveInterval)()
		}
		type tick struct {
			id     string
			closed bool
		}
		ticks := make(chan tick)
		for _, id := range missing {
			if !stream.Send("session_missing", id) {
				return
			}
		}
		for _, id := range found {
			updates := s.sessionTreeMonitor(ctx, id)
			go func() {
				for {
					select {
					case <-ctx.Done():
						return
					case _, ok := <-updates:
						select {
						case ticks <- tick{id, !ok}:
						case <-ctx.Done():
							return
						}
						if !ok {
							return
						}
					}
				}
			}()
			if !stream.SendWithID(s.sessionMarker(ctx, id), "session_ready", id) {
				return
			}
			s.sendSessionFrame(ctx, stream, id, false, true)
		}
		if !stream.SendJSON("events_ready", struct{}{}) {
			return
		}
		heartbeat := time.NewTicker(
			sessionwatch.PollInterval * sessionwatch.HeartbeatTicks,
		)
		defer heartbeat.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case ev, ok := <-sub:
				if !ok {
					return
				}
				stream.SendJSON("data_changed", map[string]string{"scope": ev.Scope})
			case t := <-ticks:
				if t.closed {
					if !stream.Send("session_missing", t.id) {
						return
					}
					continue
				}
				if !s.sendSessionFrame(ctx, stream, t.id, true, true) {
					return
				}
			case <-heartbeat.C:
				stream.Send("heartbeat", time.Now().Format(time.RFC3339))
			}
		}
	}}, nil
}

func (s *Server) humaUploadSession(
	ctx context.Context,
	in *uploadSessionInput,
) (*jsonOutput[uploadSessionResponse], error) {
	if s.db.ReadOnly() {
		return nil, apiError(http.StatusNotImplemented,
			"uploads are not available in read-only mode")
	}
	if err := s.requireSourceSync(ctx); err != nil {
		return nil, err
	}
	project := strings.TrimSpace(in.Project)
	if project == "" {
		return nil, apiError(http.StatusBadRequest, "project required")
	}
	if !isSafeName(project) {
		return nil, apiError(http.StatusBadRequest, "invalid project name")
	}
	machine := in.Machine
	if machine == "" {
		machine = "remote"
	}
	file := in.RawBody.Data().File
	if !file.IsSet {
		return nil, apiError(http.StatusBadRequest, "file field required")
	}
	defer file.Close()
	if !strings.HasSuffix(file.Filename, ".jsonl") {
		return nil, apiError(http.StatusBadRequest, "file must be .jsonl")
	}
	safeName := filepath.Base(file.Filename)
	if safeName != file.Filename ||
		!isSafeName(strings.TrimSuffix(safeName, ".jsonl")) {
		return nil, apiError(http.StatusBadRequest, "invalid filename")
	}
	upload, err := s.stageUpload(project, safeName, file)
	if err != nil {
		log.Printf("Error saving upload: %v", err)
		return nil, apiError(http.StatusInternalServerError, "failed to save upload")
	}
	defer func() { _ = os.RemoveAll(upload.tempDir) }()
	provider, ok := providers.New(
		parser.AgentClaude, parser.ProviderConfig{Machine: machine},
	)
	if !ok {
		return nil, apiError(http.StatusInternalServerError,
			"claude provider unavailable")
	}
	uploader, ok := provider.(claude.ClaudeUploadParser)
	if !ok {
		return nil, apiError(http.StatusInternalServerError,
			"claude provider does not support uploads")
	}
	results, err := uploader.ParseUploadedTranscript(
		ctx, upload.tempPath, project, machine,
	)
	if err != nil {
		return nil, apiError(http.StatusBadRequest,
			fmt.Sprintf("parsing session: %v", err))
	}
	if !slices.ContainsFunc(results, func(result parser.ParseResult) bool {
		return len(result.Messages) > 0
	}) {
		return nil, apiError(http.StatusBadRequest, "no Claude Code messages found in upload")
	}
	stem := strings.TrimSuffix(safeName, ".jsonl")
	if results[0].Session.ID != stem && parser.IsValidSessionID(results[0].Session.ID) {
		upload.finalPath = filepath.Join(filepath.Dir(upload.finalPath), results[0].Session.ID+".jsonl")
	}
	for i := range results {
		results[i].Session.File.Path = upload.finalPath
	}
	writes := make([]db.SessionBatchWrite, len(results))
	for i, pr := range results {
		writes[i], err = sessionBatchWriteFromParsed(ctx, pr.Session, pr.Messages)
		if err != nil {
			return nil, err
		}
		writes[i].RejectMessageCountDecrease = !in.AllowShorter
		writes[i].KeepTrashedCopyOnlyOnPinLoss = true
		writes[i].ReplaceOnlyUnder = filepath.Join(s.cfg.DataDir, "uploads")
	}
	var commitErr error
	var uploadCommit committedUpload
	_, err = s.db.WriteSessionBatchAtomic(ctx, writes, func() error {
		uploadCommit, commitErr = commitUpload(upload)
		return commitErr
	})
	if err != nil {
		if commitErr != nil {
			log.Printf("Error committing upload: %v", commitErr)
			return nil, apiError(http.StatusInternalServerError, "failed to save upload")
		}
		if uploadCommit.movedFinal {
			if rbErr := rollbackCommittedUpload(uploadCommit); rbErr != nil {
				log.Printf("Error rolling back upload after DB failure: %v", rbErr)
				return nil, apiError(http.StatusInternalServerError, "failed to save upload")
			}
			cleanupCommittedUpload(uploadCommit)
		}
		if handled := handleHumaReadOnly(err); handled != nil {
			return nil, handled
		}
		if other, ok := errors.AsType[*db.SessionFromOtherSourceError](err); ok {
			return nil, apiError(http.StatusConflict, fmt.Sprintf(
				"session upload rejected: session %s is in the archive already and did not come from an upload",
				other.SessionID,
			))
		}
		if shorter, ok := errors.AsType[*db.SessionWouldShortenError](err); ok {
			return nil, apiError(http.StatusConflict, fmt.Sprintf(
				"session upload rejected: session %s has %d messages, upload has %d; retry with allow_shorter=true",
				shorter.SessionID, shorter.ExistingMessages,
				shorter.IncomingMessages,
			))
		}
		if errors.Is(err, db.ErrSessionExcluded) ||
			errors.Is(err, db.ErrSessionTrashed) {
			return nil, apiError(http.StatusConflict,
				"session upload rejected: session is excluded or trashed")
		}
		log.Printf("Error saving session to DB: %v", err)
		return nil, apiError(http.StatusInternalServerError,
			"failed to save session to database")
	}
	cleanupCommittedUpload(uploadCommit)
	if s.broadcaster != nil {
		s.broadcaster.Emit("sessions")
	}
	main := writes[0]
	return &jsonOutput[uploadSessionResponse]{
		Body: uploadSessionResponse{
			SessionID: main.Session.ID,
			Project:   project,
			Machine:   machine,
			Messages:  len(main.Messages),
			Sessions:  len(results),
		},
	}, nil
}

type resumeSessionInput struct {
	ID   string `path:"id" required:"true" doc:"Session ID"`
	Body resumeRequest
}

var claudeSubagentID = regexp.MustCompile(`(^|~)(claude:)?agent-[^~]*(~[0-9a-f]{64})?$`)

// isClaudeSubagent reports whether id, the one the provider knows the session
// by, names a subagent transcript. A listed ID can't say: a hosted listing
// renames sessions.
func isClaudeSubagent(session *db.Session, id string) bool {
	return session.Agent == "claude" &&
		(session.RelationshipType == "subagent" || session.RelationshipType == "fork") &&
		claudeSubagentID.MatchString(id)
}

func (s *Server) humaResumeSession(
	ctx context.Context,
	in *resumeSessionInput,
) (*jsonOutput[resumeResponse], error) {
	session, err := s.resumeSession(ctx, in.ID)
	if err != nil {
		return nil, err
	}
	req := in.Body
	host, rawID := parser.StripHostPrefix(in.ID)
	if host != "" && (!req.CommandOnly || req.FromOrdinal != nil) {
		return nil, apiError(http.StatusBadRequest, "cannot resume remote session")
	}
	if session.Agent == "gemini" && session.RelationshipType == "subagent" {
		return nil, apiError(http.StatusBadRequest, "Gemini subagents cannot be resumed")
	}
	tmpl, ok := launch.ResumeAgents[session.Agent]
	if !ok {
		return nil, apiError(http.StatusBadRequest,
			fmt.Sprintf("agent %q does not support resume", session.Agent))
	}
	if req.FromOrdinal != nil {
		if session.Agent != "claude" {
			return nil, apiError(http.StatusBadRequest,
				"message-point fork is only available for Claude sessions")
		}
		if !req.ForkSession {
			return nil, apiError(http.StatusBadRequest,
				"message-point fork requires fork_session")
		}
		if req.OpenerID != "" {
			return nil, apiError(http.StatusBadRequest,
				"message-point fork does not support opener_id")
		}
		if *req.FromOrdinal < 0 {
			return nil, apiError(http.StatusBadRequest,
				"from_ordinal must be non-negative")
		}
		msgs, err := s.db.GetAllMessages(ctx, session.ID)
		if err != nil {
			return nil, internalError("resume: message lookup failed", err)
		}
		messageIdx := -1
		for i := range msgs {
			if msgs[i].Ordinal == *req.FromOrdinal {
				messageIdx = i
				break
			}
		}
		if messageIdx < 0 {
			return nil, apiError(http.StatusNotFound, "message not found")
		}
		if !req.CommandOnly && s.db.ReadOnly() {
			return nil, apiError(http.StatusNotImplemented,
				"session launch not available in remote mode")
		}
		before, complete, err := launch.MessagesBeforeFork(ctx, s.db, session, msgs)
		if err != nil {
			return nil, internalError("resume: parent message lookup failed", err)
		}
		promptPath, err := launch.WriteClaudeMessagePointPrompt(
			session, before, msgs[:messageIdx+1], complete, *req.FromOrdinal,
		)
		if err != nil {
			return nil, internalError("resume: prompt render failed", err)
		}
		launchDir, _ := launch.ResolveResumePaths(session)
		launchCmd := launch.ClaudeMessagePointLaunchCommand(
			promptPath, req.SkipPermissions,
		)
		responseCmd := launch.ClaudeMessagePointResponseCommand(
			promptPath, req.SkipPermissions, launchDir, runtime.GOOS,
		)
		if req.CommandOnly {
			return &jsonOutput[resumeResponse]{
				Body: resumeResponse{
					Launched: false,
					Command:  responseCmd,
					Cwd:      launchDir,
				},
			}, nil
		}
		s.mu.RLock()
		termCfg := s.cfg.Terminal
		s.mu.RUnlock()
		if termCfg.Mode == string(terminalModeClipboard) {
			return &jsonOutput[resumeResponse]{
				Body: resumeResponse{
					Launched: false,
					Command:  responseCmd,
					Cwd:      launchDir,
				},
			}, nil
		}
		detectCwd := launchDir
		if termCfg.Mode == string(terminalModeAuto) {
			detectCwd = launch.ResumeLaunchCwd(
				session.Agent, "auto", runtime.GOOS, launchDir,
			)
		}
		termCmd := launchCmd
		if launch.WindowsDefaultTerminal(runtime.GOOS, termCfg) {
			termCmd = launch.ClaudeMessagePointWindowsScript(
				promptPath, req.SkipPermissions, launchDir,
			)
		}
		termBin, termArgs, termName, termErr := launch.DetectTerminal(
			termCmd, detectCwd, termCfg,
		)
		if termErr != nil {
			log.Printf("resume: terminal detection failed: %v", termErr)
			return &jsonOutput[resumeResponse]{
				Body: resumeResponse{
					Launched: false,
					Command:  responseCmd,
					Cwd:      launchDir,
					Error:    "no_terminal_found",
				},
			}, nil
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		// A resumed terminal belongs to the user and outlives this request.
		proc := consolewindow.CommandContext(context.WithoutCancel(ctx), termBin, termArgs...)
		proc.Stdout = nil
		proc.Stderr = nil
		proc.Stdin = nil
		if detectCwd != "" {
			proc.Dir = detectCwd
		}
		if err := proc.Start(); err != nil {
			log.Printf("resume: launch failed via %s: %v", termName, err)
			return &jsonOutput[resumeResponse]{
				Body: resumeResponse{
					Launched: false,
					Command:  responseCmd,
					Cwd:      launchDir,
					Error:    "launch_failed",
				},
			}, nil
		}
		go func() { _ = proc.Wait() }()
		return &jsonOutput[resumeResponse]{
			Body: resumeResponse{
				Launched: true,
				Terminal: termName,
				Command:  responseCmd,
				Cwd:      launchDir,
			},
		}, nil
	}
	prefix := session.Agent + ":"
	rawID = strings.TrimPrefix(rawID, prefix)
	if provider, ok := s.db.(db.ProviderResumeIdentityStore); ok {
		rawID, err = provider.GetProviderResumeID(ctx, in.ID)
		if err != nil {
			return nil, internalError("resume identity", err)
		}
	}
	if isClaudeSubagent(session, rawID) {
		return nil, apiError(http.StatusBadRequest,
			"Claude Code cannot resume a subagent; resume the session that started it")
	}
	if err := antigravityResumeError(session, host, rawID, req.CommandOnly && s.db.ReadOnly()); err != nil {
		return nil, err
	}
	if s.db.ReadOnly() && !req.CommandOnly {
		return nil, apiError(http.StatusNotImplemented,
			"session launch not available in remote mode")
	}
	if s.transcriptGone(ctx, session, host) {
		return nil, apiErrorWithCode(http.StatusConflict,
			"transcript_missing", "original transcript is gone")
	}
	model := ""
	if launch.ResumeAgentNeedsModel(session.Agent) {
		counts, err := s.db.GetResumeModelCounts(ctx, session.ID)
		if err != nil {
			return nil, internalError("resume: model lookup failed", err)
		}
		model = launch.PrimaryResumeModel(counts)
	}
	resumeTarget := rawID
	if session.Agent == string(parser.AgentPi) && session.FilePath != nil &&
		*session.FilePath != "" {
		resumeTarget = *session.FilePath
		if host != "" {
			resumeTarget = strings.TrimPrefix(resumeTarget, host+":")
		}
	}
	var launchDir, workspaceDir string
	if host != "" || (session.Agent == "gemini" && s.db.ReadOnly()) {
		launchDir = session.Cwd
	} else {
		launchDir, workspaceDir = launch.ResolveResumePaths(session)
	}
	buildCmd := func(quote func(string) string) string {
		cmd := launch.ResumeCommandQuoted(session.Agent, tmpl, resumeTarget, model, quote)
		if session.Agent == "claude" {
			if req.SkipPermissions {
				cmd += " --dangerously-skip-permissions"
			}
			if req.ForkSession {
				cmd += " --fork-session"
			}
		}
		if session.Agent == "cursor" && workspaceDir != "" {
			cmd += " --workspace " + quote(workspaceDir)
		}
		return cmd
	}
	cmd := buildCmd(launch.ShellQuote)
	// Users paste the copied command on the recording machine, so it uses that machine's shell.
	responseCmd := cmd
	sourcePath := ""
	if session.FilePath != nil {
		sourcePath = strings.TrimPrefix(*session.FilePath, host+":")
	}
	if launch.WindowsPath(launchDir) || launch.WindowsPath(sourcePath) {
		responseCmd = buildCmd(launch.PowerShellArg)
	}
	switch session.Agent {
	case "antigravity-cli", "gemini":
		responseCmd = launch.CommandWithDir(responseCmd, launchDir)
	case "claude", "kiro", "pi":
		if host != "" {
			responseCmd = launch.CommandWithDir(responseCmd, launchDir)
		} else {
			responseCmd = launch.CommandWithCwd(responseCmd, launchDir)
		}
	}
	if req.CommandOnly {
		return &jsonOutput[resumeResponse]{
			Body: resumeResponse{
				Launched: false,
				Command:  responseCmd,
				Cwd:      launchDir,
			},
		}, nil
	}
	if req.OpenerID != "" {
		return s.humaResumeWithOpener(ctx, session, rawID, cmd, responseCmd, launchDir, req)
	}
	s.mu.RLock()
	termCfg := s.cfg.Terminal
	s.mu.RUnlock()
	if termCfg.Mode == string(terminalModeClipboard) {
		return &jsonOutput[resumeResponse]{
			Body: resumeResponse{
				Launched: false,
				Command:  responseCmd,
				Cwd:      launchDir,
			},
		}, nil
	}
	detectCwd := launchDir
	if termCfg.Mode == string(terminalModeAuto) {
		detectCwd = launch.ResumeLaunchCwd(
			session.Agent, "auto", runtime.GOOS, launchDir,
		)
	}
	termCmd := cmd
	if launch.WindowsDefaultTerminal(runtime.GOOS, termCfg) {
		termCmd = buildCmd(shellquote.PowerShell)
	}
	termBin, termArgs, termName, termErr := launch.DetectTerminal(termCmd, detectCwd, termCfg)
	if termErr != nil {
		log.Printf("resume: terminal detection failed: %v", termErr)
		return &jsonOutput[resumeResponse]{
			Body: resumeResponse{
				Launched: false,
				Command:  responseCmd,
				Cwd:      launchDir,
				Error:    "no_terminal_found",
			},
		}, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// A resumed terminal belongs to the user and outlives this request.
	proc := consolewindow.CommandContext(context.WithoutCancel(ctx), termBin, termArgs...)
	proc.Stdout = nil
	proc.Stderr = nil
	proc.Stdin = nil
	if detectCwd != "" {
		proc.Dir = detectCwd
	}
	if err := proc.Start(); err != nil {
		log.Printf("resume: terminal start failed: %v", err)
		return &jsonOutput[resumeResponse]{
			Body: resumeResponse{
				Launched: false,
				Command:  responseCmd,
				Cwd:      launchDir,
				Error:    "terminal_launch_failed",
			},
		}, nil
	}
	go func() { _ = proc.Wait() }()
	return &jsonOutput[resumeResponse]{
		Body: resumeResponse{
			Launched: true,
			Terminal: termName,
			Command:  responseCmd,
			Cwd:      launchDir,
		},
	}, nil
}

// transcriptGone reports whether Claude Code's transcript for a local session
// has been deleted. A transcript that can't be read doesn't count, and neither
// does a source that lives elsewhere: remote sessions and mirrored or hosted
// archives.
func (s *Server) transcriptGone(
	ctx context.Context, session *db.Session, host string,
) bool {
	local, ok := s.db.(*archivedb.DB)
	if !ok || local.ReadOnly() || s.cfg.HostedRawMode() || host != "" ||
		session.Agent != "claude" ||
		session.FilePath == nil || *session.FilePath == "" {
		return false
	}
	if s.syncEngineForLocal(ctx, local).FindSourceFile(ctx, session.ID) != "" {
		return false
	}
	_, err := os.Stat(*session.FilePath)
	return errors.Is(err, fs.ErrNotExist)
}

func antigravityResumeError(session *db.Session, host, rawID string, mirrorCopy bool) error {
	if session.Agent != "antigravity-cli" {
		return nil
	}
	if antigravity.IsAntigravityCLIImplicitID(rawID) {
		return apiError(http.StatusBadRequest, "implicit Antigravity CLI sessions do not support resume")
	}
	if session.Cwd == "" || (host == "" && !mirrorCopy && !launch.IsDir(session.Cwd)) {
		return apiError(http.StatusConflict, "session workspace is unavailable")
	}
	if session.FilePath != nil && *session.FilePath != "" {
		path := filepath.FromSlash(strings.ReplaceAll(*session.FilePath, `\`, "/"))
		root, ok := antigravity.AntigravityCLISessionRoot(path)
		if !ok || !strings.HasSuffix(filepath.ToSlash(root), "/.gemini/antigravity-cli") {
			return apiError(http.StatusConflict, "resuming Antigravity CLI sessions from isolated profiles is unsupported")
		}
	}
	return nil
}

func (s *Server) humaResumeWithOpener(ctx context.Context,
	session *db.Session,
	rawID string,
	cmd string,
	responseCmd string,
	launchDir string,
	req resumeRequest,
) (*jsonOutput[resumeResponse], error) {
	openerID := req.OpenerID
	openers := s.detectOpeners()
	var opener *launch.Opener
	for i := range openers {
		if openers[i].ID == openerID {
			opener = &openers[i]
			break
		}
	}
	if opener == nil {
		return nil, apiError(http.StatusBadRequest,
			fmt.Sprintf("opener %q not found", openerID))
	}
	if opener.ID == "claude-desktop" {
		if session.Agent != "claude" {
			return nil, apiError(http.StatusBadRequest,
				"Claude Desktop resume only supports Claude sessions")
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		proc := launch.ClaudeDesktop(context.WithoutCancel(ctx), launch.ResumeCLISessionID(session.Agent, rawID), launchDir)
		if err := proc.Start(); err != nil {
			log.Printf("resume: Claude Desktop launch failed: %v", err)
			return &jsonOutput[resumeResponse]{
				Body: resumeResponse{
					Launched: false,
					Command:  responseCmd,
					Cwd:      launchDir,
					Error:    "desktop_launch_failed",
				},
			}, nil
		}
		go func() { _ = proc.Wait() }()
		return &jsonOutput[resumeResponse]{
			Body: resumeResponse{
				Launched: true,
				Terminal: opener.Name,
				Command:  responseCmd,
				Cwd:      launchDir,
			},
		}, nil
	}
	openerCwd := launch.ResumeLaunchCwd(
		session.Agent, opener.ID, runtime.GOOS, launchDir,
	)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if opener.ID == launch.RexOpenerID {
		// The Rex server owns the window, so no process outlives this request.
		err := launch.ResumeInRex(ctx, launch.RunCommand, opener.Bin,
			launch.ResumeCLISessionID(session.Agent, rawID), cmd, openerCwd, req.ForkSession)
		if err != nil {
			log.Printf("resume: Rex launch failed: %v", err)
			return &jsonOutput[resumeResponse]{
				Body: resumeResponse{
					Launched: false,
					Command:  responseCmd,
					Cwd:      launchDir,
					Error:    "terminal_launch_failed",
				},
			}, nil
		}
		return &jsonOutput[resumeResponse]{
			Body: resumeResponse{
				Launched: true,
				Terminal: opener.Name,
				Command:  responseCmd,
				Cwd:      launchDir,
			},
		}, nil
	}
	proc := launch.ResumeInOpener(context.WithoutCancel(ctx), *opener, session.Agent, cmd, openerCwd)
	if proc == nil {
		return &jsonOutput[resumeResponse]{
			Body: resumeResponse{
				Launched: false,
				Command:  responseCmd,
				Cwd:      launchDir,
				Error:    "unsupported_opener",
			},
		}, nil
	}
	if err := proc.Start(); err != nil {
		log.Printf("resume: opener start failed: %v", err)
		return &jsonOutput[resumeResponse]{
			Body: resumeResponse{
				Launched: false,
				Command:  responseCmd,
				Cwd:      launchDir,
				Error:    "terminal_launch_failed",
			},
		}, nil
	}
	go func() { _ = proc.Wait() }()
	return &jsonOutput[resumeResponse]{
		Body: resumeResponse{
			Launched: true,
			Terminal: opener.Name,
			Command:  responseCmd,
			Cwd:      launchDir,
		},
	}, nil
}

func (s *Server) humaFileReferences(ctx context.Context, in *idPathInput) (*jsonOutput[service.FileReferencesResult], error) {
	result, err := service.FileReferences(ctx, s.sessions, in.ID)
	if err != nil {
		return nil, fileReferencesError(err)
	}
	return &jsonOutput[service.FileReferencesResult]{Body: result}, nil
}

func fileReferencesError(err error) error {
	switch {
	case errors.Is(err, service.ErrSessionNotFound):
		return apiError(http.StatusNotFound, "session not found")
	case errors.Is(err, service.ErrRevisionBoundReadUnavailable):
		return apiError(http.StatusNotImplemented, err.Error())
	case errors.Is(err, service.ErrSourceChanged):
		return apiErrorWithCode(http.StatusConflict, "source_changed", err.Error())
	default:
		return serverError(err)
	}
}

type sessionSourceInput struct {
	ID string `path:"id"`
}

func (s *Server) humaSessionSourceRevision(ctx context.Context, in *sessionSourceInput) (*jsonOutput[db.SessionSourceRevision], error) {
	store, ok := s.db.(db.SessionSourceStore)
	if !ok {
		return nil, apiErrorWithCode(http.StatusNotImplemented, "revision_unavailable", "this backend does not support session source revisions")
	}
	revision, found, err := store.SessionSourceRevision(ctx, in.ID)
	if errors.Is(err, db.ErrSessionRevisionUnavailable) {
		return nil, apiErrorWithCode(http.StatusNotImplemented, "revision_unavailable", "session source revision is unavailable")
	}
	if err != nil {
		return nil, serverError(err)
	}
	if !found {
		return nil, huma.Error404NotFound("Session not found")
	}
	return &jsonOutput[db.SessionSourceRevision]{Body: revision}, nil
}
