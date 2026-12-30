package publish

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"html"
	"html/template"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/yuin/goldmark/v2/ast"
	goldparser "github.com/yuin/goldmark/v2/parser"
	goldtext "github.com/yuin/goldmark/v2/text"
	"github.com/yuin/goldmark/v2/util"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/pathutil"
	"go.kenn.io/agentsview/internal/service"
	"go.kenn.io/agentsview/internal/stringutil"
	"go.kenn.io/kit/consolewindow"
)

// gistResponse represents the relevant fields from GitHub's
// Create Gist API response.
type gistResponse struct {
	ID      string `json:"id"`
	HTMLURL string `json:"html_url"`
	Owner   struct {
		Login string `json:"login"`
	} `json:"owner"`
}

var ghAuthTokenOutput = func(ctx context.Context, host string) ([]byte, error) {
	args := []string{"auth", "token"}
	if host != "" {
		args = append(args, "--hostname", host)
	}
	cmd := consolewindow.CommandContext(ctx, "gh", args...)
	cmd.Stderr = io.Discard
	return cmd.Output()
}

func githubHTTPClient(timeout time.Duration) *http.Client {
	transport := http.DefaultTransport
	if base, ok := http.DefaultTransport.(*http.Transport); ok {
		transport = base.Clone()
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: transport,
	}
}

func createGist(
	ctx context.Context,
	token, filename, description, content string,
	public bool,
) (*gistResponse, error) {
	return createGistWithURL(
		ctx,
		"https://api.github.com/gists",
		token, filename, description, content, public,
	)
}

func createGistWithURL(
	ctx context.Context,
	apiURL, token, filename, description, content string,
	public bool,
) (*gistResponse, error) {
	payload, err := json.Marshal(map[string]any{
		"description": description,
		"public":      public,
		"files": map[string]any{
			filename: map[string]string{"content": content},
		},
	})
	if err != nil {
		return nil, fmt.Errorf("marshaling gist payload: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		apiURL,
		strings.NewReader(string(payload)))
	if err != nil {
		return nil, fmt.Errorf("creating gist request: %w", err)
	}
	req.Header.Set("Authorization", "token "+token)
	req.Header.Set("Accept", "application/vnd.github.v3+json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "agentsview")

	client := githubHTTPClient(30 * time.Second)
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("github request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		body, err := io.ReadAll(io.LimitReader(resp.Body, 512))
		if err != nil {
			return nil, fmt.Errorf("github API error: %d: reading body: %w", resp.StatusCode, err)
		}
		return nil, fmt.Errorf("github API error: %d: %s",
			resp.StatusCode, string(body))
	}

	var result gistResponse
	if err := json.UnmarshalRead(resp.Body, &result); err != nil {
		return nil, fmt.Errorf("parsing github response: %w", err)
	}
	return &result, nil
}

// ResolveGitHubToken returns the saved token, or one from the environment or the
// GitHub CLI, which only a local caller may use. Name the host for a token that
// goes to its API. Without a host, the CLI picks one, which can be a GitHub
// Enterprise server.
func ResolveGitHubToken(ctx context.Context, configured, host string, local bool) string {
	if token := strings.TrimSpace(configured); token != "" {
		return token
	}
	if !local {
		return ""
	}
	if token := strings.TrimSpace(os.Getenv("AGENTSVIEW_GITHUB_TOKEN")); token != "" {
		return token
	}

	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := ghAuthTokenOutput(cctx, host)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func ValidateGitHubToken(ctx context.Context, token string) (string, error) {
	return validateGithubTokenWithURL(
		ctx, "https://api.github.com/user", token,
	)
}

func validateGithubTokenWithURL(
	ctx context.Context,
	apiURL, token string,
) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
	if err != nil {
		return "", fmt.Errorf("creating validation request: %w", err)
	}
	req.Header.Set("Authorization", "token "+token)
	req.Header.Set("Accept", "application/vnd.github.v3+json")
	req.Header.Set("User-Agent", "agentsview")

	client := githubHTTPClient(10 * time.Second)
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("validating token: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized {
		return "", errors.New("invalid GitHub token")
	}
	if resp.StatusCode >= 400 {
		return "", fmt.Errorf("GitHub API error: %d", resp.StatusCode)
	}

	var user struct {
		Login string `json:"login"`
	}
	if err := json.UnmarshalRead(resp.Body, &user); err != nil {
		return "", fmt.Errorf("parsing user response: %w", err)
	}
	return user.Login, nil
}

type exportData struct {
	Project      string
	Agent        string
	MessageCount int
	StartedAt    string
	Messages     []exportMessage
}

type exportMessage struct {
	Ordinal       int
	RoleClass     string
	ExtraClass    string
	Role          string
	Timestamp     string
	ContentHTML   template.HTML
	FocusedHidden bool
}

type insightExportData struct {
	Title       string
	Type        string
	Project     string
	DateRange   string
	Agent       string
	Model       string
	CreatedAt   string
	ContentHTML template.HTML
}

var exportTmpl = template.Must(
	template.New("export").Parse(exportTemplateStr))

var insightExportTmpl = template.Must(
	template.New("insight-export").Parse(insightExportTemplateStr))

const exportTemplateStr = `<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="UTF-8">
<meta name="viewport" content="width=device-width, initial-scale=1.0">
<title>{{.Project}} - Agent Session</title>
<style>
:root {
  --bg-primary: #f7f7fa;
  --bg-surface: #ffffff;
  --bg-inset: #edeef3;
  --border-default: #dfe1e8;
  --border-muted: #e8eaf0;
  --text-primary: #1a1d26;
  --text-secondary: #5a6070;
  --text-muted: #8b92a0;
  --accent-blue: #2563eb;
  --accent-rose: #e11d48;
  --accent-purple: #7c3aed;
  --accent-amber: #d97706;
  --accent-green: #059669;
  --accent-coral: #f34e3f;
  --accent-black: #2d2d2d;
  --accent-teal: #0d9488;
  --accent-red: #dc2626;
  --accent-indigo: #6366f1;
  --accent-lime: #65a30d;
  --user-bg: #eef2ff;
  --assistant-bg: #faf9ff;
  --thinking-bg: #f5f3ff;
  --tool-bg: #fffbf0;
  --code-bg: #1e1e2e;
  --code-text: #cdd6f4;
  --radius-sm: 4px;
  --radius-md: 6px;
  --font-sans: -apple-system, BlinkMacSystemFont, "Segoe UI",
    "Noto Sans", Helvetica, Arial, sans-serif;
  --font-mono: "JetBrains Mono", "SF Mono", "Fira Code",
    "Fira Mono", Menlo, Consolas, monospace;
  color-scheme: light;
}
:root.dark {
  --bg-primary: #0c0c10;
  --bg-surface: #15151b;
  --bg-inset: #101015;
  --border-default: #2a2a35;
  --border-muted: #222230;
  --text-primary: #e2e4e9;
  --text-secondary: #9ca3af;
  --text-muted: #6b7280;
  --accent-blue: #60a5fa;
  --accent-rose: #fb7185;
  --accent-purple: #a78bfa;
  --accent-amber: #fbbf24;
  --accent-green: #34d399;
  --accent-coral: #f34e3f;
  --accent-black: #b0b0b0;
  --accent-teal: #2dd4bf;
  --accent-red: #f87171;
  --accent-indigo: #818cf8;
  --accent-lime: #a3e635;
  --user-bg: #111827;
  --assistant-bg: #141220;
  --thinking-bg: #1a1530;
  --tool-bg: #1a1508;
  --code-bg: #0d0d14;
  --code-text: #cdd6f4;
  color-scheme: dark;
}
* { box-sizing: border-box; margin: 0; padding: 0; }
body {
  font-family: var(--font-sans);
  font-size: 14px;
  background: var(--bg-primary);
  color: var(--text-primary);
  line-height: 1.5;
  -webkit-font-smoothing: antialiased;
  -moz-osx-font-smoothing: grayscale;
}
header {
  background: var(--bg-surface);
  border-bottom: 1px solid var(--border-default);
  padding: 12px 24px;
  position: sticky; top: 0; z-index: 100;
}
.header-content {
  max-width: 900px; margin: 0 auto;
  display: flex; align-items: center;
  justify-content: space-between; gap: 12px;
}
h1 { font-size: 14px; font-weight: 600; }
.session-meta {
  font-size: 11px; color: var(--text-muted);
  display: flex; gap: 12px;
}
.controls { display: flex; gap: 8px; }
main { max-width: 900px; margin: 0 auto; padding: 16px; }
.messages {
  display: flex; flex-direction: column; gap: 8px;
}
.message {
  border-left: 4px solid;
  padding: 14px 20px;
  border-radius: 0 var(--radius-md) var(--radius-md) 0;
}
.message.user {
  background: var(--user-bg);
  border-left-color: var(--accent-blue);
}
.message.assistant {
  background: var(--assistant-bg);
  border-left-color: var(--accent-purple);
}
.message-header {
  display: flex; align-items: center; gap: 8px;
  margin-bottom: 10px;
}
.message-role {
  font-size: 13px; font-weight: 600;
  letter-spacing: 0.01em;
}
.message.user .message-role { color: var(--accent-blue); }
.message.assistant .message-role {
  color: var(--accent-purple);
}
.message-time {
  font-size: 12px; color: var(--text-muted);
}
.message-content {
  font-size: 14px; line-height: 1.7;
  color: var(--text-primary);
  white-space: pre-wrap; word-break: break-word;
}
.message-content pre {
  background: var(--code-bg);
  color: var(--code-text);
  border-radius: var(--radius-md);
  padding: 12px 16px; overflow-x: auto;
  margin: 0.5em 0;
}
.message-content code {
  font-family: var(--font-mono); font-size: 0.85em;
  background: var(--bg-inset);
  border: 1px solid var(--border-muted);
  border-radius: 4px; padding: 0.15em 0.4em;
}
.message-content pre code {
  background: none; border: none;
  padding: 0; font-size: 13px; color: inherit;
}
.thinking-block {
  border-left: 2px solid var(--accent-purple);
  background: var(--thinking-bg);
  border-radius: 0 var(--radius-sm) var(--radius-sm) 0;
  padding: 8px 14px 12px; margin: 4px 0;
  font-style: italic; color: var(--text-secondary);
  font-size: 13px; line-height: 1.65; display: none;
}
.thinking-label {
  font-size: 12px; font-weight: 600;
  color: var(--accent-purple);
  letter-spacing: 0.01em;
  margin-bottom: 4px; font-style: normal;
}
.message.thinking-only { display: none; }
#thinking-toggle:checked ~ main .thinking-block {
  display: block;
}
#thinking-toggle:checked ~ main .message.thinking-only {
  display: block;
}
#transcript-focused:checked ~ main .message.focused-hidden,
#transcript-focused:checked ~ main .tool-call {
  display: none;
}
.tool-block {
  border-left: 2px solid var(--accent-amber);
  background: var(--tool-bg);
  border-radius: 0 var(--radius-sm) var(--radius-sm) 0;
  padding: 6px 10px; margin: 4px 0;
  font-family: var(--font-mono);
  font-size: 12px; color: var(--text-secondary);
}
.tool-call summary { cursor: pointer; }
.tool-call[open] > summary .tool-preview { display: none; }
.message-content .tool-call pre { max-height: 400px; overflow: auto; white-space: pre-wrap; }
.tool-section { margin-top: 16px; font-weight: 600; }
#sort-toggle:checked ~ main .messages {
  flex-direction: column-reverse;
}
.toggle-input {
  position: absolute; opacity: 0; pointer-events: none;
}
.toggle-label {
  display: inline-flex; align-items: center; gap: 4px;
  padding: 4px 10px;
  background: var(--bg-inset);
  border: 1px solid var(--border-default);
  border-radius: var(--radius-sm);
  color: var(--text-primary);
  cursor: pointer; font-size: 11px;
}
#transcript-normal:checked ~ header label[for="transcript-normal"],
#transcript-focused:checked ~ header label[for="transcript-focused"],
#thinking-toggle:checked ~ header label[for="thinking-toggle"],
#sort-toggle:checked ~ header label[for="sort-toggle"] {
  background: var(--accent-blue); color: #fff;
  border-color: var(--accent-blue);
}
.theme-btn {
  padding: 4px 10px;
  background: var(--bg-inset);
  border: 1px solid var(--border-default);
  border-radius: var(--radius-sm);
  color: var(--text-primary);
  cursor: pointer; font-size: 11px;
  font-family: var(--font-sans);
}
.theme-btn:hover { background: var(--border-default); }
footer {
  max-width: 900px; margin: 40px auto; padding: 16px 24px;
  border-top: 1px solid var(--border-default);
  font-size: 11px; color: var(--text-muted);
  text-align: center;
}
footer a {
  color: var(--accent-blue); text-decoration: none;
}
footer a:hover { text-decoration: underline; }
</style>
</head>
<body>
<input type="radio" id="transcript-normal" name="transcript-mode" class="toggle-input" checked>
<input type="radio" id="transcript-focused" name="transcript-mode" class="toggle-input">
<input type="checkbox" id="thinking-toggle" class="toggle-input">
<input type="checkbox" id="sort-toggle" class="toggle-input">
<header>
<div class="header-content">
<div>
  <h1>{{.Project}}</h1>
  <div class="session-meta">
    <span>{{.Agent}}</span>
    <span>{{.MessageCount}} messages</span>
    <span>{{.StartedAt}}</span>
  </div>
</div>
<div class="controls">
  <label for="transcript-normal" class="toggle-label">Normal</label>
  <label for="transcript-focused" class="toggle-label">Focused</label>
  <label for="thinking-toggle" class="toggle-label">Thinking</label>
  <label for="sort-toggle" class="toggle-label">Newest first</label>
  <button class="theme-btn" onclick="document.documentElement.classList.toggle('dark');this.textContent=document.documentElement.classList.contains('dark')?'Light':'Dark'">Dark</button>
</div>
</div>
</header>
<main><div class="messages">
{{- range .Messages}}
<div class="message {{.RoleClass}}{{.ExtraClass}}{{if .FocusedHidden}} focused-hidden{{end}}" data-ordinal="{{.Ordinal}}"><div class="message-header"><span class="message-role">{{.Role}}</span><span class="message-time">{{.Timestamp}}</span></div><div class="message-content">{{.ContentHTML}}</div></div>
{{- end}}
</div></main>
<footer>Exported from <a href="https://github.com/kenn-io/agentsview">agentsview</a></footer>
</body></html>`

const insightExportTemplateStr = `<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="UTF-8">
<meta name="viewport" content="width=device-width, initial-scale=1.0">
<title>{{.Title}}</title>
<style>
:root {
  --bg-primary: #f7f7fa;
  --bg-surface: #ffffff;
  --bg-inset: #edeef3;
  --border-default: #dfe1e8;
  --border-muted: #e8eaf0;
  --text-primary: #1a1d26;
  --text-secondary: #5a6070;
  --text-muted: #8b92a0;
  --accent-blue: #2563eb;
  --accent-purple: #7c3aed;
  --accent-amber: #d97706;
  --radius-sm: 4px;
  --radius-md: 6px;
  --font-sans: -apple-system, BlinkMacSystemFont, "Segoe UI",
    "Noto Sans", Helvetica, Arial, sans-serif;
  --font-mono: "JetBrains Mono", "SF Mono", "Fira Code",
    "Fira Mono", Menlo, Consolas, monospace;
  color-scheme: light;
}
* { box-sizing: border-box; margin: 0; padding: 0; }
body {
  font-family: var(--font-sans);
  font-size: 14px;
  background: var(--bg-primary);
  color: var(--text-primary);
  line-height: 1.6;
  -webkit-font-smoothing: antialiased;
  -moz-osx-font-smoothing: grayscale;
}
main {
  max-width: 860px;
  margin: 0 auto;
  padding: 32px 20px 48px;
}
header {
  background: var(--bg-surface);
  border: 1px solid var(--border-default);
  border-radius: var(--radius-md);
  padding: 20px 24px;
  margin-bottom: 20px;
}
h1 {
  font-size: 24px;
  font-weight: 700;
  margin-bottom: 10px;
}
.meta {
  display: flex;
  flex-wrap: wrap;
  gap: 8px;
  font-size: 12px;
  color: var(--text-secondary);
}
.chip {
  padding: 3px 8px;
  border-radius: 999px;
  background: var(--bg-inset);
}
.content {
  background: var(--bg-surface);
  border: 1px solid var(--border-default);
  border-radius: var(--radius-md);
  padding: 24px;
  white-space: pre-wrap;
  word-break: break-word;
}
.content h1,
.content h2,
.content h3,
.content h4,
.content p,
.content ul,
.content ol,
.content blockquote,
.content pre {
  margin-bottom: 12px;
}
.content code {
  font-family: var(--font-mono);
  font-size: 0.9em;
  background: var(--bg-inset);
  border: 1px solid var(--border-muted);
  border-radius: var(--radius-sm);
  padding: 0.15em 0.4em;
}
.content pre {
  background: #1e1e2e;
  color: #cdd6f4;
  border-radius: var(--radius-md);
  padding: 12px 16px;
  overflow-x: auto;
}
.content pre code {
  background: none;
  border: none;
  color: inherit;
  padding: 0;
}
.thinking-block {
  border-left: 2px solid var(--accent-purple);
  background: #f5f3ff;
  border-radius: 0 var(--radius-sm) var(--radius-sm) 0;
  padding: 8px 14px 12px;
  margin: 8px 0;
  font-style: italic;
  color: var(--text-secondary);
}
.thinking-label {
  font-size: 12px;
  font-weight: 600;
  color: var(--accent-purple);
  margin-bottom: 4px;
  font-style: normal;
}
.tool-block {
  border-left: 2px solid var(--accent-amber);
  background: #fffbf0;
  border-radius: 0 var(--radius-sm) var(--radius-sm) 0;
  padding: 6px 10px;
  margin: 8px 0;
  font-family: var(--font-mono);
  font-size: 12px;
  color: var(--text-secondary);
}
footer {
  max-width: 860px;
  margin: 0 auto 32px;
  padding: 0 20px;
  font-size: 11px;
  color: var(--text-muted);
}
footer a {
  color: var(--accent-blue);
  text-decoration: none;
}
</style>
</head>
<body>
<main>
  <header>
    <h1>{{.Title}}</h1>
    <div class="meta">
      <span class="chip">{{.Type}}</span>
      <span class="chip">{{.Project}}</span>
      <span class="chip">{{.DateRange}}</span>
      <span class="chip">{{.Agent}}</span>
      {{if .Model}}<span class="chip">{{.Model}}</span>{{end}}
      {{if .CreatedAt}}<span class="chip">{{.CreatedAt}}</span>{{end}}
    </div>
  </header>
  <article class="content">{{.ContentHTML}}</article>
</main>
<footer>Exported from <a href="https://github.com/kenn-io/agentsview">agentsview</a></footer>
</body>
</html>`

func SessionHTML(
	session *db.Session, msgs []db.Message,
) string {
	msgs = filterExportHTMLMessages(msgs)

	startedAt := ""
	if session.StartedAt != nil {
		startedAt = formatTimestamp(*session.StartedAt)
	}

	data := exportData{
		Project:      session.Project,
		Agent:        agentDisplayName(session.Agent),
		MessageCount: len(msgs),
		StartedAt:    startedAt,
		Messages:     make([]exportMessage, len(msgs)),
	}

	focusedVisible := focusedExportOrdinals(msgs, session.Agent)
	for i, m := range msgs {
		roleClass := "unknown"
		if m.Role == "user" || m.Role == "assistant" {
			roleClass = m.Role
		}
		extraClass := ""
		label := exportHookLabel(m)
		if label == "" && hasParserMarkers(m) && len(m.ToolCalls) == 0 &&
			isThinkingOnly(m.Content) {
			extraClass = " thinking-only"
		}
		role := m.Role
		if m.Role == "tool" {
			roleClass, role = "tool", "Tool output"
		}
		var contentHTML string
		content := exportMessageContent(m)
		if label != "" {
			role = label
			contentHTML = html.EscapeString(content)
		} else {
			content = hideExportToolLabels(content, session.Agent, m.ToolCalls)
			contentHTML = formatExportText(content, hasParserMarkers(m)) +
				formatToolCallsForExport(m.ToolCalls)
		}

		data.Messages[i] = exportMessage{
			Ordinal:       m.Ordinal,
			RoleClass:     roleClass,
			ExtraClass:    extraClass,
			Role:          role,
			Timestamp:     formatTimestamp(m.Timestamp),
			ContentHTML:   template.HTML(contentHTML),
			FocusedHidden: !focusedVisible[m.Ordinal],
		}
	}

	var b strings.Builder
	if err := exportTmpl.Execute(&b, data); err != nil {
		return fmt.Sprintf("template error: %s", err)
	}
	return b.String()
}

// hasParserMarkers reports whether msg can hold the markers that parsers write
// into replies. Some agents store tool output as an assistant message.
func hasParserMarkers(msg db.Message) bool {
	return msg.Role == "assistant" && msg.SourceSubtype != parser.SourceSubtypeToolResult
}

func exportMessageContent(msg db.Message) string {
	if msg.Role == "user" {
		text, lines := parser.SplitUserImageLines(msg.Content)
		if lines != "" {
			placeholders := strings.Repeat(parser.ImageUnavailable+"\n", strings.Count(lines, "\n")) + parser.ImageUnavailable
			return parser.PrependUserImageLines(text, placeholders)
		}
	}
	return msg.Content
}

func exportHookLabel(msg db.Message) string {
	if !msg.IsSystem {
		return ""
	}
	if msg.SourceType == "system" && msg.SourceSubtype == "stop_hook_summary" {
		return "Stop hook summary"
	}
	if msg.SourceType == "attachment" {
		switch msg.SourceSubtype {
		case "hook_success", "hook_additional_context":
			return "Hook output"
		case "hook_cancelled":
			return "Hook cancelled"
		}
	}
	return ""
}

func filterExportHTMLMessages(msgs []db.Message) []db.Message {
	filtered := make([]db.Message, 0, len(msgs))
	for _, m := range msgs {
		if m.SourceSubtype == parser.SourceSubtypeWithdrawn || db.IsGoalContextPrefixed(m.Content, m.Role) {
			continue
		}
		filtered = append(filtered, m)
	}
	return filtered
}

func InsightHTML(insight *db.Insight) string {
	data := insightExportData{
		Title:       insightExportTitle(insight),
		Type:        insightTypeLabel(insight.Type),
		Project:     insightProjectLabel(insight.Project),
		DateRange:   insightDateRangeLabel(insight.DateFrom, insight.DateTo),
		Agent:       agentDisplayName(insight.Agent),
		Model:       strings.TrimSpace(derefString(insight.Model)),
		CreatedAt:   formatTimestamp(insight.CreatedAt),
		ContentHTML: template.HTML(formatContentForExport(insight.Content)),
	}

	var b strings.Builder
	if err := insightExportTmpl.Execute(&b, data); err != nil {
		return fmt.Sprintf("template error: %s", err)
	}
	return b.String()
}

func agentDisplayName(agent string) string {
	if def, ok := parser.AgentByType(parser.AgentType(agent)); ok {
		return def.DisplayName
	}
	return agent
}

var (
	inlineCodeRe     = regexp.MustCompile("(?s)`([^`\\x00]+)`")
	thinkingMarkedRe = regexp.MustCompile(
		`(?s)\[Thinking\]\n?(.*?)\n?\[/Thinking\]`)
	thinkingLegacyRe = regexp.MustCompile(
		`(?s)(?m:^)\[Thinking\]\n?(.*?)(?:\n\[|\n\n|$)`)
	// A thinking block takes the line break after it, so a label can also
	// follow its closing tag.
	toolBlockRe = regexp.MustCompile(
		`(?s)((?m:^)|</div>)\[(` + exportToolNames +
			`)([^\]]*)\](.*?)(?:\n\[|\n\n|$)`)
)

const thinkingHTML = `<div class="thinking-block">` +
	`<div class="thinking-label">Thinking</div>$1</div>`

type exportFence struct {
	goldparser.BlockParser
	blocks []exportBlock
}

type exportBlock struct {
	start, end int
	node       *ast.CodeBlock
}

func (p *exportFence) Open(parent ast.Node, reader goldtext.Reader, ctx goldparser.Context) (ast.Node, goldparser.State) {
	_, segment := reader.PeekLine()
	start := segment.Start - segment.Padding + ctx.BlockOffset()
	node, state := p.BlockParser.Open(parent, reader, ctx)
	if node != nil {
		p.blocks = append(p.blocks, exportBlock{start, segment.Stop, node.(*ast.CodeBlock)})
	}
	return node, state
}

func (p *exportFence) Continue(node ast.Node, reader goldtext.Reader, ctx goldparser.Context) goldparser.State {
	line, segment := reader.PeekLine()
	state := p.BlockParser.Continue(node, reader, ctx)
	end := segment.Stop
	if len(line) > 0 && line[len(line)-1] == '\n' {
		end--
	}
	if len(line) > 1 && line[len(line)-2] == '\r' && line[len(line)-1] == '\n' {
		end--
	}
	p.blocks[len(p.blocks)-1].end = end
	return state
}

func exportFences(source []byte) []exportBlock {
	fence := &exportFence{BlockParser: goldparser.NewFencedCodeBlockParser()}
	md := goldparser.New(goldparser.WithDefaultParsers(false), goldparser.WithBlockParsers(
		util.Prioritized(goldparser.NewSetextHeadingParser(), 100),
		util.Prioritized(goldparser.NewThematicBreakParser(), 200),
		util.Prioritized(goldparser.NewListParser(), 300),
		util.Prioritized(goldparser.NewListItemParser(), 400),
		util.Prioritized(goldparser.NewCodeBlockParser(), 500),
		util.Prioritized(goldparser.NewATXHeadingParser(), 600),
		util.Prioritized[goldparser.BlockParser](fence, 700),
		util.Prioritized(goldparser.NewBlockquoteParser(), 800),
		util.Prioritized(goldparser.NewParagraphParser(), 1000),
	))
	md.Parse(source)
	return fence.blocks
}

func exportCodeBlocks(input string) (string, []string) {
	input = strings.ReplaceAll(input, "\x00", "")
	source := []byte(input)
	var text strings.Builder
	var blocks []string
	last := 0
	for _, block := range exportFences(source) {
		text.WriteString(input[last:block.start])
		fmt.Fprintf(&text, "\x00%d\x00", len(blocks))
		blocks = append(blocks, "<pre><code>"+html.EscapeString(string(block.node.Value.Bytes(source)))+"</code></pre>")
		last = block.end
	}
	text.WriteString(input[last:])
	return text.String(), blocks
}

func formatContentForExport(text string) string {
	return formatExportText(text, true)
}

// formatExportText turns parser markers into blocks only when parsed is set.
// In a user prompt or tool output the same characters are ordinary text.
func formatExportText(text string, parsed bool) string {
	text, blocks := exportCodeBlocks(text)
	s := html.EscapeString(text)
	s = inlineCodeRe.ReplaceAllString(s, "<code>$1</code>")
	if parsed {
		s = thinkingMarkedRe.ReplaceAllString(s, thinkingHTML)
		s = thinkingLegacyRe.ReplaceAllString(s, thinkingHTML)
		s = toolBlockRe.ReplaceAllString(s, `$1<div class="tool-block">[$2$3]$4</div>`)
	}
	for i, block := range blocks {
		s = strings.ReplaceAll(s, fmt.Sprintf("\x00%d\x00", i), block)
	}
	return s
}

// hideExportToolLabels drops the label a parser inlined for each call, so the
// call's block is its only title. It deletes only whole lines that a renderer
// produces from the call's own stored input, outside code fences and thinking;
// any other text stays where it is.
func hideExportToolLabels(content, agent string, calls []db.ToolCall) string {
	content = strings.ReplaceAll(content, "\x00", "")
	for _, label := range exportToolLabels(content, agent, calls) {
		start := lastExportLabel(content, label)
		if start < 0 {
			continue
		}
		before, after := content[:start], content[start+len(label):]
		if rest, ok := strings.CutPrefix(after, "\n"); ok {
			after = rest
		} else {
			before = strings.TrimSuffix(before, "\n")
		}
		content = before + after
	}
	return content
}

func exportToolLabels(content, agent string, calls []db.ToolCall) []string {
	var labels []string
	for _, tc := range calls {
		if tc.InputJSON == "" {
			continue
		}
		label := ""
		for _, pair := range parser.ToolUseRenderingCandidates(
			parser.AgentType(agent), tc.Category, tc.ToolName, tc.InputJSON,
		) {
			full := strings.TrimRight(pair.Full, "\n")
			if len(full) > len(label) && lastExportLabel(content, full) >= 0 {
				label = full
			}
		}
		if label != "" {
			labels = append(labels, label)
		}
	}
	// A short label must not take the first line of a longer one.
	slices.SortStableFunc(labels, func(a, b string) int {
		return cmp.Compare(len(b), len(a))
	})
	return labels
}

func exportLabelExclusions(content string) [][2]int {
	var excluded [][2]int
	for _, block := range exportFences([]byte(content)) {
		excluded = append(excluded, [2]int{block.start, block.end})
	}
	for _, m := range thinkingMarkedRe.FindAllStringIndex(content, -1) {
		excluded = append(excluded, [2]int{m[0], m[1]})
	}
	return excluded
}

// lastExportLabel returns where label last stands on its own lines, or -1.
func lastExportLabel(content, label string) int {
	return lastExportLines(content, label, exportLabelExclusions(content))
}

func lastExportLines(content, label string, excluded [][2]int) int {
	if !strings.Contains(content, label) {
		return -1
	}
	for end := len(content); ; {
		start := strings.LastIndex(content[:end], label)
		if start < 0 {
			return -1
		}
		after := content[start+len(label):]
		if (start == 0 || content[start-1] == '\n') &&
			(after == "" || after[0] == '\n') &&
			// A command line below means this is only a longer label's header.
			!strings.HasPrefix(after, "\n$ ") &&
			!insideCodeBlockSpan(start, excluded) {
			return start
		}
		end = start + len(label) - 1
	}
}

type exportToolBlock struct {
	call db.ToolCall
	view string
	used []string
}

// A move is indexed under both paths. Show its patch section once, using
// the row that carries the result.
func formatToolCallsForExport(calls []db.ToolCall) string {
	type editKey struct{ id, diff string }
	edits := make(map[editKey]int)
	blocks := make([]exportToolBlock, 0, len(calls))
	for _, tc := range calls {
		hasOutput := tc.ResultContent != "" || hasEventContent(tc)
		if tc.InputJSON == "" && !hasOutput {
			continue
		}
		view, used := exportToolView(tc)
		if tc.Category == "Edit" && tc.ToolUseID != "" && view != "" {
			key := editKey{tc.ToolUseID, view}
			if i, ok := edits[key]; ok {
				if hasOutput {
					blocks[i] = exportToolBlock{tc, view, used}
				}
				continue
			}
			edits[key] = len(blocks)
		}
		blocks = append(blocks, exportToolBlock{tc, view, used})
	}
	var b strings.Builder
	for _, item := range blocks {
		writeExportToolCall(&b, item.call, item.view, item.used)
	}
	return b.String()
}

func hasEventContent(tc db.ToolCall) bool {
	return slices.ContainsFunc(tc.ResultEvents, func(ev db.ToolResultEvent) bool {
		return ev.Content != ""
	})
}

func writeExportToolCall(b *strings.Builder, tc db.ToolCall, view string, used []string) {
	var params map[string]jsontext.Value
	_ = json.Unmarshal([]byte(tc.InputJSON), &params)
	var fields map[string]any
	_ = json.Unmarshal([]byte(tc.InputJSON), &fields)

	// The summary names the call's file, else the first line of its input.
	name := tc.ToolName
	if desc := stringValue(fields["description"]); desc != "" &&
		(tc.Category == "Bash" || normalizeMarkdownToolName(name) == "Bash") {
		name += ": " + desc
		used = append(used, "description")
	}
	pathKey, path := firstField(fields, "file_path", "path")
	detail := path
	if detail == "" {
		detail, _, _ = strings.Cut(cmp.Or(view,
			markdownToolBody(markdownSegment{ToolCall: &tc}), tc.InputJSON), "\n")
	}
	short := stringutil.TruncateRunes(detail, 100, "…")
	if path != "" && short == path {
		used = append(used, pathKey)
	}
	// The title previews the input so closed blocks differ. A preview the body
	// repeats is hidden while the block is open.
	title := html.EscapeString("[" + name + "]")
	repeated := tc.InputJSON != "" &&
		(view == "" || path == "" || (view == path && short != path))
	switch preview := strings.TrimRightFunc(short, unicode.IsSpace); {
	case preview == "":
	case repeated:
		title += `<span class="tool-preview"> ` + html.EscapeString(preview) + `</span>`
	default:
		title += " " + html.EscapeString(preview)
	}
	var body strings.Builder

	// Each input shows once: its readable view, then only the fields that
	// neither the view nor the summary shows. Without a view, all of it.
	switch view {
	case "":
		writeExportToolText(&body, indentExportJSON(tc.InputJSON))
	default:
		if view != path || short != path {
			writeExportToolText(&body, view)
		}
		for _, key := range used {
			delete(params, key)
		}
		kind, _ := fields["kind"].(map[string]any)
		if move, present := kind["move_path"]; tc.ToolName == "apply_patch" && len(params) == 1 &&
			len(kind) == 2 && kind["type"] == "update" && present && move == nil {
			delete(params, "kind")
		}
		if len(params) > 0 {
			rest, err := json.Marshal(params, json.Deterministic(true))
			if err == nil {
				body.WriteString(`<div class="tool-section">Arguments</div>`)
				writeExportToolText(&body, indentExportJSON(string(rest)))
			}
		}
	}

	if tc.ResultContent != "" && !hasEventContent(tc) {
		body.WriteString(`<div class="tool-section">Output</div>`)
		writeExportToolText(&body, exportToolOutput(tc.ToolName, tc.ResultContent))
	}
	for _, ev := range tc.ResultEvents {
		// Empty timing marks only carry timestamps.
		if ev.Content == "" && ev.Status != "errored" {
			continue
		}
		heading := strings.TrimSpace("Output " + ev.Status)
		if ev.AgentID != "" {
			heading += " " + ev.AgentID
		}
		fmt.Fprintf(&body, `<div class="tool-section">%s</div>`, html.EscapeString(heading))
		writeExportToolText(&body, exportToolOutput(tc.ToolName, ev.Content))
	}
	// Nothing to open, such as a read whose file text is not stored.
	if body.Len() == 0 {
		fmt.Fprintf(b, `<div class="tool-block tool-call">%s</div>`, title)
		return
	}
	fmt.Fprintf(b, `<details class="tool-block tool-call"><summary>%s</summary>%s</details>`,
		title, body.String())
}

// exportToolView returns a call's input as a diff, prompt, path, or command,
// and the input fields that text shows. It returns "" for other tools.
func exportToolView(tc db.ToolCall) (string, []string) {
	// A patch over several files is stored as one call per file, so FilePath
	// picks this call's section.
	if diff, used := editDiff(
		tc.Category, tc.InputJSON, tc.FilePath, nil, math.MaxInt,
	); diff != "" {
		return diff, used
	}
	if prompt := markdownToolPrompt(&tc); prompt != "" {
		return prompt, []string{"prompt"}
	}
	var params map[string]any
	if json.Unmarshal([]byte(tc.InputJSON), &params) != nil {
		return "", nil
	}
	name := normalizeMarkdownToolName(tc.ToolName)
	if tc.Category == "Bash" && name != "Read" {
		name = "Bash"
	}
	return readOrBashInput(name, params)
}

func indentExportJSON(text string) string {
	value := jsontext.Value(text).Clone()
	if value.Indent() != nil {
		return text
	}
	return string(value)
}

func exportToolOutput(name, content string) string {
	if name != "exec" && name != "wait" {
		return content
	}
	var blocks []struct {
		Type string  `json:"type"`
		Text *string `json:"text"`
	}
	if json.Unmarshal([]byte(content), &blocks) != nil || len(blocks) == 0 {
		return content
	}
	lines := make([]string, len(blocks))
	for i, block := range blocks {
		if block.Text == nil || (block.Type != "input_text" && block.Type != "text") {
			return content
		}
		lines[i] = *block.Text
	}
	return strings.Join(lines, "\n")
}

func writeExportToolText(b *strings.Builder, text string) {
	if text != "" {
		fmt.Fprintf(b, "<pre><code>%s</code></pre>", escapeXMLText(text))
	}
}

func isThinkingOnly(content string) bool {
	if content == "" {
		return false
	}
	without := thinkingMarkedRe.ReplaceAllString(content, "")
	without = thinkingLegacyRe.ReplaceAllString(without, "")
	return strings.TrimSpace(without) == ""
}

func focusedExportOrdinals(
	msgs []db.Message, agent string,
) map[int]bool {
	keepAnswerBeforeTrailingTools := parser.AgentHasPostAnswerToolWork(
		parser.AgentType(agent),
	)
	visible := make(map[int]bool, len(msgs))
	pendingOrdinal := 0
	hasPendingAssistant := false
	toolAfterPendingAssistant := false

	flushPending := func() {
		if hasPendingAssistant && !toolAfterPendingAssistant {
			visible[pendingOrdinal] = true
		}
		hasPendingAssistant = false
		toolAfterPendingAssistant = false
	}

	for _, m := range msgs {
		if m.IsCompactBoundary {
			flushPending()
			visible[m.Ordinal] = true
			continue
		}

		if m.IsSystem || m.Role == "tool" ||
			db.IsGoalContextPrefixed(m.Content, m.Role) ||
			(hasParserMarkers(m) && isThinkingOnly(m.Content)) {
			continue
		}

		if isExportToolOnly(m, agent) {
			if hasPendingAssistant && !keepAnswerBeforeTrailingTools {
				toolAfterPendingAssistant = true
			}
			continue
		}

		if m.Role == "user" {
			flushPending()
			visible[m.Ordinal] = true
			continue
		}

		// Match the app's focused transcript mode: consecutive
		// assistant-like messages collapse to the last visible answer.
		pendingOrdinal = m.Ordinal
		hasPendingAssistant = true
		toolAfterPendingAssistant = false
	}

	flushPending()
	return visible
}

func isExportToolOnly(m db.Message, agent string) bool {
	if m.Role != "assistant" || !m.HasToolUse {
		return false
	}
	for _, segment := range parseMarkdownSegments(m, agent, false) {
		switch segment.Type {
		case markdownSegmentThinking, markdownSegmentTool:
			continue
		case markdownSegmentText:
			if strings.TrimSpace(segment.Content) == "" {
				continue
			}
			return false
		default:
			return false
		}
	}
	return true
}

// parseTimestamp tries RFC3339Nano then RFC3339.
func parseTimestamp(ts string) (time.Time, bool) {
	t, err := time.Parse(time.RFC3339Nano, ts)
	if err != nil {
		t, err = time.Parse(time.RFC3339, ts)
	}
	return t, err == nil
}

func formatTimestamp(ts string) string {
	if ts == "" {
		return ""
	}
	t, ok := parseTimestamp(ts)
	if !ok {
		return ts
	}
	return t.Format("2006-01-02 15:04:05 -07:00")
}

func FormatDateShort(ts *string) string {
	if ts == nil || *ts == "" {
		return "unknown"
	}
	t, ok := parseTimestamp(*ts)
	if !ok {
		return "unknown"
	}
	return t.Format("20060102")
}

func insightExportStem(insight *db.Insight) string {
	dateRange := strings.ReplaceAll(insight.DateFrom, "-", "")
	if insight.DateTo != "" && insight.DateTo != insight.DateFrom {
		dateRange += "-" + strings.ReplaceAll(insight.DateTo, "-", "")
	}
	return pathutil.SanitizeFilename(fmt.Sprintf(
		"insight-%s-%s-%s",
		insight.Type,
		insightProjectLabel(insight.Project),
		dateRange,
	))
}

func InsightHTMLFilename(insight *db.Insight) string {
	return insightExportStem(insight) + ".html"
}

func InsightMarkdownFilename(insight *db.Insight) string {
	return insightExportStem(insight) + ".md"
}

func insightExportTitle(insight *db.Insight) string {
	return insightTypeLabel(insight.Type) + " Insight"
}

func InsightDescription(insight *db.Insight) string {
	return fmt.Sprintf(
		"Insight: %s - %s - %s",
		insightTypeLabel(insight.Type),
		insightProjectLabel(insight.Project),
		insightDateRangeLabel(insight.DateFrom, insight.DateTo),
	)
}

func insightTypeLabel(insightType string) string {
	switch insightType {
	case "daily_activity":
		return "Daily Activity"
	case "agent_analysis":
		return "Agent Analysis"
	case "tool_effectiveness":
		return "Tool Effectiveness"
	default:
		return strings.ReplaceAll(insightType, "_", " ")
	}
}

func insightProjectLabel(project *string) string {
	value := strings.TrimSpace(derefString(project))
	if value == "" {
		return "global"
	}
	return value
}

func insightDateRangeLabel(dateFrom, dateTo string) string {
	if dateTo == "" || dateTo == dateFrom {
		return dateFrom
	}
	return dateFrom + " to " + dateTo
}

func HTMLGist(
	ctx context.Context,
	token, filename, description, htmlContent string,
	public bool,
) (*PublishResponse, error) {
	gist, err := createGist(ctx, token, filename, description, htmlContent, public)
	if err != nil {
		return nil, err
	}
	if gist.ID == "" || gist.HTMLURL == "" {
		return nil, errors.New("GitHub API returned incomplete gist data")
	}
	encoded := url.PathEscape(filename)
	rawURL := fmt.Sprintf(
		"https://gist.githubusercontent.com/%s/%s/raw/%s",
		gist.Owner.Login, gist.ID, encoded,
	)
	return &PublishResponse{
		GistID:  gist.ID,
		GistURL: gist.HTMLURL,
		ViewURL: "https://htmlpreview.github.io/?" + rawURL,
		RawURL:  rawURL,
	}, nil
}

func derefString(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

type PublishResponse struct {
	GistID  string `json:"gist_id"`
	GistURL string `json:"gist_url"`
	ViewURL string `json:"view_url"`
	RawURL  string `json:"raw_url"`
}

// Messages masks detected secrets in messages that leave the archive
// through a session export, unless the caller asked to reveal them. It also
// drops a result summary that repeats its sole result event.
func Messages(msgs []db.Message, reveal bool) []db.Message {
	// The caller owns msgs; compare before secrets are masked.
	for i := range msgs {
		for j := range msgs[i].ToolCalls {
			tc := &msgs[i].ToolCalls[j]
			tc.ResultContent = db.DedupToolCallResultSummary(tc.ResultContent, tc.ResultEvents)
		}
	}
	if reveal {
		return msgs
	}
	masked := make([]db.Message, len(msgs))
	for i, m := range msgs {
		masked[i] = service.RedactMessageSecrets(m)
	}
	return masked
}
