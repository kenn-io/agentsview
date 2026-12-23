// ABOUTME: Builds and serves the agentsview MCP server (stdio or
// ABOUTME: StreamableHTTP) over the supported history tools.
package mcp

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/apiclient"
	"go.kenn.io/agentsview/internal/mcpdiscovery"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"go.kenn.io/agentsview/internal/service"
)

// Tool names. The same constant is used to register a tool and to refer
// to it in tests.
const (
	ToolSearchSessions       = "search_sessions"
	ToolQueryRecall          = "query_recall"
	ToolListRecall           = "list_recall"
	ToolListSessions         = "list_sessions"
	ToolGetSessionOverview   = "get_session_overview"
	ToolGetMessages          = "get_messages"
	ToolSearchContent        = "search_content"
	ToolGetMemoryStatus      = "get_memory_status"
	ToolGetUsageSummary      = "get_usage_summary"
	ToolGetSessionUsage      = "get_session_usage"
	ToolGetToolCalls         = "get_tool_calls"
	ToolGetRecentEdits       = "get_recent_edits"
	ToolGetRecentReads       = "get_recent_reads"
	ToolGetSessionCommits    = "get_session_commits"
	ToolGetCommitSessions    = "get_commit_sessions"
	ToolGetChildSessions     = "get_child_sessions"
	ToolCompareUsage         = "compare_usage"
	ToolGetActivityReport    = "get_activity_report"
	ToolGetToolUsage         = "get_tool_usage"
	ToolGetSkillUsage        = "get_skill_usage"
	ToolGetQualitySignals    = "get_quality_signals"
	ToolGetTermTrends        = "get_term_trends"
	ToolSearchDocs           = "search_docs"
	ToolResolveProject       = "resolve_project"
	ToolGetFrictionDigest    = "get_friction_digest"
	ToolListFrictionPatterns = "list_friction_patterns"

	ToolListFrictionErrorGroups = "list_friction_error_groups"
)

const ToolGetSessionFileReferences = "get_session_file_references"

const ToolGetCompactionSummaries = "get_compaction_summaries"

var routeInstructions = "\nFind sessions by topic: use " + ToolSearchContent + " with mode hybrid, or " + ToolSearchSessions + " for keywords.\n" +
	"Find a named session: use " + ToolSearchSessions + " with its name as query.\n" +
	"Find who owns a PR or task:\n" +
	"Use " + ToolListSessions + " with pr=owner/repo#N, include_one_shot and include_automated true; page with next_cursor as cursor.\n" +
	"For every PR, including a URL, use " + ToolSearchContent + " with mode regex and each pattern: PR N\\b, pr N\\b, #N\\b, and /pull/N\\b; for a task ID, use mode substring. Set include_active, include_one_shot, and include_automated true, and current_session_id if known; page with next_cursor as cursor.\n" +
	"Discard the lookup session, identifying it by this question or search calls if its ID is unknown. Confirm repository and work evidence; use " + ToolGetSessionOverview + " to compare activity, follow children to their parent, and choose the newest valid top-level session.\n" +
	"See what a session did: use " + ToolGetSessionOverview + ", then " + ToolGetToolCalls + ", " + ToolGetMessages + ", or " + ToolGetChildSessions + ".\n" +
	"Find recently active sessions: use " + ToolListSessions + " with active_since as an RFC3339 timestamp.\n" +
	"Session tools accept a stored ID such as codex:<uuid>. A plain UUID works locally or against a --server with API version " + strconv.Itoa(service.RawSessionLookupAPIVersion) + " or later; for an older --server, use the full stored ID from search or list results.\n" +
	"Results can hide sessions unless a flag is set: include_active in " + ToolSearchSessions + " and " + ToolSearchContent + "; include_one_shot and include_automated in " + ToolListSessions + " and " + ToolSearchContent + "."

// Profile selects the tools advertised by an MCP server while keeping their
// implementations and schemas shared.
type Profile string

const (
	// ProfileFull preserves the complete AgentsView MCP surface.
	ProfileFull Profile = "full"
	// ProfileMemory limits discovery to the evidence search/read pair used by
	// conversation-memory clients.
	ProfileMemory Profile = "memory"
)

// ParseProfile validates a user-facing profile name. An empty name selects the
// backward-compatible full profile.
func ParseProfile(name string) (Profile, error) {
	switch profile := Profile(strings.TrimSpace(name)); profile {
	case "", ProfileFull:
		return ProfileFull, nil
	case ProfileMemory:
		return ProfileMemory, nil
	default:
		return "", fmt.Errorf(
			"unknown MCP profile %q (want full or memory)", name)
	}
}

// ServeOptions configures the MCP server. Service is required; Version is
// reported in the server's implementation info; Now is injectable so
// tests can control the self-reference exclusion window (defaults to
// time.Now).
type ServeOptions struct {
	CallLogDir         string
	DiscoveryDirectory string
	BackendURL         string
	Service            service.SessionService
	Version            string
	Now                func() time.Time
	// Profile controls which shared tools the server advertises. The zero
	// value preserves the full profile.
	Profile Profile
	// Token, when non-empty, requires every StreamableHTTP request to
	// carry "Authorization: Bearer <Token>". It has no effect on stdio.
	// The command layer sets it for non-loopback HTTP binds so the
	// network-reachable surface is never unauthenticated.
	Token string
}

// newServer builds an MCP server with the tools supported by its backing
// service. Shared by the stdio and StreamableHTTP transports.
func newServer(opts ServeOptions) *mcp.Server {
	version := opts.Version
	if version == "" {
		version = "dev"
	}
	catalog := fullSkills
	if opts.Profile == ProfileMemory {
		catalog = memorySkills
	}
	instructions := "Use returned web_url values when linking to recorded sessions.\n" + catalog.Instructions()
	if opts.Profile != ProfileMemory {
		instructions += routeInstructions
	}
	s := mcp.NewServer(&mcp.Implementation{
		Name:       "agentsview",
		Title:      "agentsview session history",
		Version:    version,
		WebsiteURL: "https://agentsview.io",
		Icons: []mcp.Icon{{
			Source:   serverIconSource,
			MIMEType: "image/png",
			Sizes:    []string{"256x256"},
		}},
	}, &mcp.ServerOptions{Instructions: instructions})

	s.AddReceivingMiddleware(argumentHints)

	s.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, request mcp.Request) (mcp.Result, error) {
			if method != "tools/call" {
				return next(ctx, method, request)
			}
			ctx, _ = apiclient.TrackArchiveFreshness(ctx, nil)
			start := time.Now()
			result, err := next(ctx, method, request)
			elapsed := time.Since(start)
			if call, ok := result.(*mcp.CallToolResult); ok && call != nil {
				for _, warning := range apiclient.ArchiveWarnings(ctx) {
					call.Content = append(call.Content, &mcp.TextContent{Text: apiclient.FormatArchiveWarning(warning)})
				}
			}
			if req, ok := request.(*mcp.CallToolRequest); ok {
				var tool *mcp.Tool
				if call, ok := result.(*mcp.CallToolResult); opts.CallLogDir != "" && req.Params != nil && ok && call != nil && call.IsError {
					listed, listErr := next(ctx, "tools/list", &mcp.ListToolsRequest{Session: req.Session})
					if list, ok := listed.(*mcp.ListToolsResult); listErr == nil && ok {
						for _, item := range list.Tools {
							if item.Name == req.Params.Name {
								tool = item
								break
							}
						}
					}
				}
				warnCallLogFailure(recordToolCall(opts.CallLogDir, req, result, err, elapsed, tool))
			}
			return result, err
		}
	})

	t := &toolset{svc: opts.Service, now: opts.Now, version: version}
	closedWorld, nonDestructive, openWorld := false, false, true
	readOnly := &mcp.ToolAnnotations{
		ReadOnlyHint: true, DestructiveHint: &nonDestructive,
		IdempotentHint: true, OpenWorldHint: &closedWorld,
	}
	// Semantic content and Recall search can contact an embedding provider; file
	// references query an independently configured Docbank service.
	externalRead := &mcp.ToolAnnotations{
		ReadOnlyHint: true, DestructiveHint: &nonDestructive,
		IdempotentHint: true, OpenWorldHint: &openWorld,
	}
	skillsTool := catalog.Tool()
	skillsTool.Annotations = readOnly
	s.AddTool(skillsTool, catalog.Handler)

	memoryOnly := opts.Profile == ProfileMemory

	mcp.AddTool(s, &mcp.Tool{
		Name: ToolGetCompactionSummaries,
		Description: "Read one session_id, or use active_since to filter and cap compaction summaries. " +
			"next_cursor skips the whole page; read omitted_sessions by ID.",
		Annotations: readOnly,
	}, t.compactionSummaries)

	if !memoryOnly {
		addFileReferencesTool(s, t, externalRead)
		mcp.AddTool(s, &mcp.Tool{
			Name: ToolSearchSessions,
			Description: "Full-text search across all recorded AI agent sessions (Claude Code, Codex, Gemini, " +
				"Antigravity, and others) from every project and machine. Returns ranked snippets with a " +
				"match_ordinal usable with get_messages to read the surrounding conversation. For prior-work " +
				"questions, prefer search_content with mode hybrid or semantic when a vector search index " +
				"is configured. Use this tool for keyword search, with optional date_from/date_to bounds. " +
				"Every term must appear (AND); wrap the query in double quotes for an exact phrase. " +
				"Sessions active in the last 10 minutes (including the current conversation) are excluded " +
				"unless include_active is set. Empty pages with excluded active sessions return a hints entry " +
				"with code: excluded_active, the count, and retry_with. " +
				"Set session_id to look up one raw UUID or full stored ID. " +
				"That lookup returns one metadata row, includes active sessions, ignores other search " +
				"arguments, and reports missing or ambiguous raw IDs as errors. Its snippet is empty and " +
				"match_ordinal is 0; call get_messages with that anchor for the first message. " +
				"Use get_session_overview when you need a message preview.",
			Annotations: readOnly,
		}, t.searchSessions)

		if service.SupportsRecallQueries(opts.Service) {
			mcp.AddTool(s, &mcp.Tool{Name: ToolListRecall, Description: "List distilled recall entries without a query. Lists bounded by updated_since or created_since return the oldest change first and include every status.", Annotations: readOnly}, t.listRecall)
			mcp.AddTool(s, &mcp.Tool{
				Name: ToolQueryRecall,
				Description: "Search distilled knowledge extracted from prior sessions. " +
					"Use lexical mode for exact terms, vector mode for semantic similarity, " +
					"or hybrid mode to fuse both rankings. Returns recall entries with their " +
					"source-session evidence and retrieval scores.",
				Annotations: externalRead,
			}, t.queryRecall)
		}

		mcp.AddTool(s, &mcp.Tool{
			Name: ToolListSessions,
			Description: "List recorded agent sessions with filters (project, agent, machine, date range, labels, pull request). " +
				"Returns compact metadata rows, newest first. For prior-work questions, prefer search_content " +
				"with mode hybrid or semantic when a vector search index is configured; use search_sessions " +
				"for keyword search. One-shot and automated sessions are excluded by default; " +
				"set include_one_shot or include_automated to include them.",
			Annotations: readOnly,
		}, t.listSessions)

		// A listener that requires a token may serve callers on other
		// machines, and resolution reads this machine's filesystem.
		if opts.Token == "" {
			addResolveProjectTool(s, t, readOnly)
		}

		mcp.AddTool(s, &mcp.Tool{
			Name: ToolGetSessionOverview,
			Description: "Cheap summary of one session: metadata, the opening user message, and the last few " +
				"conversation messages. Call this before get_messages to decide whether a session is relevant. " +
				"Its status says if the session may still be working; answer from it, not from processes or files. " +
				"If unknown, say you can't tell.",
			Annotations: readOnly,
		}, t.sessionOverview)
	}

	mcp.AddTool(s, &mcp.Tool{
		Name: ToolGetMessages,
		Description: "Read one session's transcript by page or around an ordinal. " +
			"Use visible text mode to omit inline thinking and tool renderings where available. " +
			"Follow body_cursor before advancing with next_from.",
		Annotations: readOnly,
	}, t.getMessages)

	mcp.AddTool(s, &mcp.Tool{
		Name: ToolGetMemoryStatus,
		Description: "Report whether conversation memory is ready. Includes archive backend, lexical " +
			"and semantic search capability, vector generation coverage, and source telemetry availability.",
		Annotations: readOnly,
	}, t.getMemoryStatus)

	mcp.AddTool(s, &mcp.Tool{
		Name: ToolSearchContent,
		Description: "Search raw session text, including thinking, tool inputs, and results. " +
			"Prefer mode hybrid (semantic similarity plus keywords) for finding " +
			"prior work and answering contextual questions, especially when the exact wording is unknown. " +
			"Hybrid returns keyword matches with effective_mode hybrid_keyword and a note when search by meaning is unavailable. " +
			"Use terms when every literal term must occur within one " +
			"user/assistant exchange, or fully quoted substring text or regex for exact error messages, identifiers, and code fragments. " +
			"Use concepts with two to five semantic ideas to keep only sessions with evidence for every idea; concepts always use semantic mode. " +
			"Use session_id without pattern or concepts to list messages. " +
			"The default mode remains substring. On SQLite, PostgreSQL, and ClickHouse, a multi-word substring search lists exact text first, " +
			"then messages holding every word, then more of the words, and reports matched_words; Chinese, Japanese, or Korean (CJK) needs every word on SQLite, exact text elsewhere. Scope defaults to all, including child sessions and sidechain messages; " +
			"top excludes them and subordinate returns only them. Child sessions bypass the one-shot exclusion. " +
			"The response reports effective_scope and exclusions.children. Set context to include N messages of " +
			"surrounding conversation with each match. Matches from the last 10 minutes (including the " +
			"current conversation) are excluded unless include_active is set; current_session_id replaces " +
			"that heuristic with one exact exclusion. One-shot and automated " +
			"sessions are excluded by default; set include_one_shot or include_automated to include them. " +
			"System messages such as hook output are excluded unless exclude_system is false. " +
			"Empty first pages return measured hints with code, message, and retry_with arguments; preserve other arguments when retrying.",
		Annotations: externalRead,
	}, t.searchContent)

	if !memoryOnly {
		mcp.AddTool(s, &mcp.Tool{
			Name: ToolGetUsageSummary,
			Description: "Aggregate token usage and cost across all agents: totals plus per-day breakdown, " +
				"filterable by project, agent, machine, and date range. Use get_session_usage for one " +
				"session's breakdown.",
			Annotations: readOnly,
		}, t.usageSummary)

		mcp.AddTool(s, &mcp.Tool{
			Name: ToolGetSessionUsage,
			Description: "Explain one session's token usage and cost, the same report as `agentsview session " +
				"usage`. Call it after get_activity_report with sessions_sort cost finds an expensive " +
				"session. Returns total output and peak context tokens, cost and its " +
				"source, models with no known price, input, output, and cache read and write tokens and " +
				"cost per model, and a page of per-request rows (breakdown_sort cost puts the most " +
				"expensive requests first). Totals include subagent sessions unless own_only is set. " +
				"A session not yet indexed is indexed first; an indexed one is read as stored.",
			Annotations: readOnly,
		}, t.sessionUsage)

		mcp.AddTool(s, &mcp.Tool{
			Name:        ToolGetToolCalls,
			Description: "List tool calls with masked inputs. Set include_results for saved results and events.",
			Annotations: readOnly,
		}, t.toolCalls)

		mcp.AddTool(s, &mcp.Tool{
			Name: ToolGetRecentEdits,
			Description: "Find which sessions edited a file. Returns files whose path contains path, newest " +
				"edit first, each with its recent Edit and Write calls and the session that made each one.",
			Annotations: readOnly,
		}, t.recentEdits)

		mcp.AddTool(s, &mcp.Tool{
			Name: ToolGetRecentReads,
			Description: "Find which sessions read a path, newest read first. Supply path to narrow the search: " +
				"Read calls are common and include directory listings such as list_directory.",
			Annotations: readOnly,
		}, t.recentReads)

		mcp.AddTool(s, &mcp.Tool{
			Name:        ToolGetSessionCommits,
			Description: "List Git commits linked to one session in the archive.",
			Annotations: readOnly,
		}, t.sessionCommits)

		mcp.AddTool(s, &mcp.Tool{
			Name:        ToolGetCommitSessions,
			Description: "Find sessions linked to each Git commit SHA, optionally filtered by repository origin.",
			Annotations: readOnly,
		}, t.commitSessions)

		mcp.AddTool(s, &mcp.Tool{
			Name:        ToolGetChildSessions,
			Description: "List the sub-agent and fork sessions started from one session.",
			Annotations: readOnly,
		}, t.childSessions)

		mcp.AddTool(s, &mcp.Tool{
			Name: ToolCompareUsage,
			Description: "Compare token usage and cost between two models or two projects over one date " +
				"range. Returns each side's totals and the differences between them.",
			Annotations: readOnly,
		}, t.compareUsage)

		mcp.AddTool(s, &mcp.Tool{
			Name: ToolGetActivityReport,
			Description: "Report agent time, sessions, and cost for a day, week, month, or custom range. Returns " +
				"totals, the busiest moment, breakdowns by project, model, and agent, and a page of the " +
				"sessions in the range. Page through the sessions with sessions_cursor. Call " +
				"get_session_usage on a session to see where its cost came from.",
			Annotations: readOnly,
		}, t.activityReport)

		mcp.AddTool(s, &mcp.Tool{
			Name: ToolGetToolUsage,
			Description: "Show which tools agents call and how often, by category, agent, and tool name, " +
				"with a weekly trend. Use get_quality_signals for tool failures and retries.",
			Annotations: readOnly,
		}, t.toolUsage)

		mcp.AddTool(s, &mcp.Tool{
			Name:        ToolGetSkillUsage,
			Description: "Count skill calls and sessions by skill, with agent and project breakdowns and usage over time.",
			Annotations: readOnly,
		}, t.skillUsage)

		mcp.AddTool(s, &mcp.Tool{
			Name: ToolGetQualitySignals,
			Description: "Show where agents struggled: health grades, outcomes, tool failures and retries, " +
				"edit churn, context pressure, and prompt quality, by agent and project. Set signal to " +
				"also get example sessions for one signal.",
			Annotations: readOnly,
		}, t.qualitySignals)

		mcp.AddTool(s, &mcp.Tool{
			Name: ToolGetTermTrends,
			Description: "Legacy term-frequency counts over time, kept for agent harnesses that used the " +
				"removed Trends page. Counts case-insensitive matches of each term in user and assistant " +
				"messages, by day, week (default), or month, with each bucket's message count for computing " +
				"rates. Up to 12 terms; join variants with | to count them as one series, e.g. " +
				"\"load bearing | load-bearing\". Use the search tools to find prior work.",
			Annotations: readOnly,
		}, t.termTrends)

		mcp.AddTool(s, &mcp.Tool{
			Name: ToolSearchDocs,
			Description: "Search the AgentsView guides for setup, configuration, MCP, sync, search, and " +
				"usage reporting. Returns matching sections with links to the published pages.",
			Annotations: readOnly,
		}, searchDocs)
	}

	if !memoryOnly && service.SupportsFriction(opts.Service) {
		mcp.AddTool(s, &mcp.Tool{
			Name: ToolGetFrictionDigest,
			Description: "Read one dated Friction Log digest. Includes heuristic findings (user corrections, " +
				"tool errors, workarounds, deferrals, health patterns, frustration, interruptions) and P0 " +
				"alerts for one local day. " +
				"format markdown returns the rendered digest; summary returns the counts-only object. " +
				"Findings are deterministic heuristics, not ground truth.",
			Annotations: readOnly,
		}, t.frictionDigest)
		mcp.AddTool(s, &mcp.Tool{
			Name: ToolListFrictionPatterns,
			Description: "List recurring friction patterns ranked by occurrences across digests. Includes " +
				"first/last seen dates, distinct session counts, and a web_url for the latest occurrence. " +
				"Filter by kind or since (YYYY-MM-DD).",
			Annotations: readOnly,
		}, t.listFrictionPatterns)
		mcp.AddTool(s, &mcp.Tool{
			Name: ToolListFrictionErrorGroups,
			Description: "Rank current stored tool failures grouped by normalized error text. Includes call and session counts " +
				"and the latest failed call's location. Optionally restrict the counts to one session.",
			Annotations: readOnly,
		}, t.listFrictionErrorGroups)
	}

	return s
}

// addFileReferencesTool advertises the Docbank lookup only when the backend has Docbank configured.
func addFileReferencesTool(s *mcp.Server, t *toolset, readOnly *mcp.ToolAnnotations) {
	if service.SupportsFileReferences(t.svc) {
		mcp.AddTool(s, &mcp.Tool{Name: ToolGetSessionFileReferences, Description: "Find exact bytes of session files and images in Docbank by SHA-256. Returns current, prior, and trashed versions, or explicit unavailable evidence.", Annotations: readOnly}, t.fileReferences)
	}
}

func addResolveProjectTool(s *mcp.Server, t *toolset, readOnly *mcp.ToolAnnotations) {
	mcp.AddTool(s, &mcp.Tool{
		Name: ToolResolveProject,
		Description: "Resolve an absolute working directory to the project AgentsView records for sessions " +
			"started there, following linked Git worktrees and this machine's project mapping rules. Pass the " +
			"returned project_key to list_sessions, search_sessions, or search_content. has_sessions is false " +
			"when none are recorded yet.",
		Annotations: readOnly,
	}, t.resolveProject)
}

// newHTTPHandler builds the StreamableHTTP handler with its protections.
// Passing nil options keeps the SDK's default DNS-rebinding protection
// (DisableLocalhostProtection stays false): a request arriving on a
// loopback address with a non-loopback Host header is rejected 403,
// which blocks a malicious web page from reaching a loopback MCP server
// via DNS rebinding. withBearerAuth then adds token auth for non-loopback
// binds (see the command layer).
func newHTTPHandler(opts ServeOptions) http.Handler {
	srv := newServer(opts)
	var handler http.Handler = mcp.NewStreamableHTTPHandler(
		func(*http.Request) *mcp.Server { return srv }, nil)
	return withBearerAuth(handler, opts.Token)
}

// withBearerAuth wraps next so every request must present
// "Authorization: Bearer <token>". When token is empty the handler is
// returned unwrapped (loopback binds run without listener auth). The
// comparison is constant-time to avoid leaking the token via timing.
func withBearerAuth(next http.Handler, token string) http.Handler {
	if token == "" {
		return next
	}
	want := []byte("Bearer " + token)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got := []byte(r.Header.Get("Authorization"))
		if subtle.ConstantTimeCompare(got, want) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// ServeStdio runs the MCP server over stdio. It blocks until stdin is
// closed (the client disconnected) or ctx is cancelled, both of which are
// the normal end of life for a stdio server and return nil. Only an
// unexpected transport failure is surfaced as an error.
func ServeStdio(ctx context.Context, opts ServeOptions) error {
	err := newServer(opts).Run(ctx, &mcp.StdioTransport{})
	if isCleanStdioShutdown(err) {
		return nil
	}
	return fmt.Errorf("serve MCP over stdio: %w", err)
}

// isCleanStdioShutdown reports whether a Run error represents the normal
// end of a stdio session (client disconnect or signal) rather than a
// failure. A stdio MCP server that loses its client has simply finished
// its job. When stdin closes while requests are in flight, the SDK
// surfaces the internal jsonrpc2 "server is closing" wire error: it is
// not the exported mcp.ErrConnectionClosed and does not wrap io.EOF in an
// errors.Is-traversable way, so that specific case is matched on its
// stable message as a last resort.
func isCleanStdioShutdown(err error) bool {
	if err == nil {
		return true
	}
	if errors.Is(err, context.Canceled) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, mcp.ErrConnectionClosed) {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "server is closing") ||
		strings.Contains(msg, "connection closed")
}

// ServeHTTP runs the MCP server over StreamableHTTP on addr. When ctx is
// cancelled the HTTP server is shut down gracefully so in-flight tool
// calls can finish. addr must already be validated as a safe bind
// address (see the cmd layer's loopback guard).
func ServeHTTP(ctx context.Context, opts ServeOptions, addr string) (result error) {
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", addr)
	if err != nil {
		return err
	}
	defer func() { _ = listener.Close() }()
	if opts.DiscoveryDirectory != "" {
		cleanup, err := mcpdiscovery.Publish(opts.DiscoveryDirectory, listener.Addr().String(), opts.Token, opts.BackendURL)
		if err != nil {
			return err
		}
		defer func() { result = errors.Join(result, cleanup()) }()
	}
	httpServer := &http.Server{Addr: addr, Handler: newHTTPHandler(opts)}
	fmt.Fprintf(os.Stderr, "agentsview mcp: serving on %s\n", addr)

	errCh := make(chan error, 1)
	go func() {
		err := httpServer.Serve(listener)
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
			return
		}
		errCh <- nil
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		// Graceful shutdown with a short bound; in-flight tool calls
		// usually finish in milliseconds, so 10s is plenty.
		shutdownCtx, cancel := context.WithTimeout(
			context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		_ = httpServer.Shutdown(shutdownCtx)
		return ctx.Err()
	}
}
