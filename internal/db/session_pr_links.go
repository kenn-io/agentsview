package db

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"sync"

	"go.kenn.io/agentsview/internal/parser"
)

// PRLink is a pull or merge request named in a structured record or retained
// user prompt.
type PRLink = parser.PRLink

const sessionPRLinksDataVersion = 211

// Full rebuilds retain the source version, so read-only workers use this
// transactional marker to distinguish a backfilled index from an empty one.
const sessionPRLinksReadyKey = "session_pr_links_index_ready"

// Install these after column migrations, since old archives may lack pr_links.
const SessionPRLinksTriggersSQL = `
CREATE TRIGGER IF NOT EXISTS session_pr_links_insert AFTER INSERT ON sessions BEGIN
    INSERT INTO session_pr_links(session_id, host, repository, number)
    SELECT NEW.id, lower(json_extract(value, '$.host')), lower(json_extract(value, '$.repository')), json_extract(value, '$.number')
    FROM json_each(CASE WHEN json_valid(NEW.pr_links) THEN CASE WHEN json_type(NEW.pr_links) = 'array' THEN NEW.pr_links ELSE '[]' END ELSE '[]' END)
    WHERE type = 'object';
END;
CREATE TRIGGER IF NOT EXISTS session_pr_links_update AFTER UPDATE OF pr_links ON sessions
WHEN OLD.pr_links IS NOT NEW.pr_links BEGIN
    DELETE FROM session_pr_links WHERE session_id = OLD.id;
    INSERT INTO session_pr_links(session_id, host, repository, number)
    SELECT NEW.id, lower(json_extract(value, '$.host')), lower(json_extract(value, '$.repository')), json_extract(value, '$.number')
    FROM json_each(CASE WHEN json_valid(NEW.pr_links) THEN CASE WHEN json_type(NEW.pr_links) = 'array' THEN NEW.pr_links ELSE '[]' END ELSE '[]' END)
    WHERE type = 'object';
END;
CREATE TRIGGER IF NOT EXISTS session_pr_links_delete AFTER DELETE ON sessions BEGIN
    DELETE FROM session_pr_links WHERE session_id = OLD.id;
END;
`

func sessionPRLinksIndexReady(ctx context.Context, conn interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
},
) (bool, error) {
	var ready bool
	err := conn.QueryRowContext(ctx, `SELECT
		EXISTS(SELECT 1 FROM stats WHERE key = ? AND value = 1)
		AND (SELECT count(*) FROM sqlite_master WHERE type = 'trigger'
			AND name IN ('session_pr_links_insert', 'session_pr_links_update', 'session_pr_links_delete')) = 3`, sessionPRLinksReadyKey).Scan(&ready)
	return ready, err
}

func InstallSessionPRLinksTriggersTx(ctx context.Context, tx *sql.Tx) error {
	ready, err := sessionPRLinksIndexReady(ctx, tx)
	if err != nil {
		return fmt.Errorf("checking session PR link index: %w", err)
	}
	if !ready {
		if _, err := tx.ExecContext(ctx, `DELETE FROM stats WHERE key = ?`, sessionPRLinksReadyKey); err != nil {
			return fmt.Errorf("invalidating session PR link index: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx, SessionPRLinksTriggersSQL); err != nil {
		return fmt.Errorf("installing session PR link triggers: %w", err)
	}
	return nil
}

func backfillSessionPRLinksTx(ctx context.Context, tx *sql.Tx) error {
	ready, err := sessionPRLinksIndexReady(ctx, tx)
	if err != nil {
		return fmt.Errorf("checking session PR link index: %w", err)
	}
	if ready {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM session_pr_links;
		INSERT INTO session_pr_links(session_id, host, repository, number)
		SELECT sessions.id, lower(json_extract(link.value, '$.host')), lower(json_extract(link.value, '$.repository')), json_extract(link.value, '$.number')
		FROM sessions, json_each(CASE WHEN json_valid(sessions.pr_links) THEN CASE WHEN json_type(sessions.pr_links) = 'array' THEN sessions.pr_links ELSE '[]' END ELSE '[]' END) link
		WHERE link.type = 'object'`); err != nil {
		return fmt.Errorf("backfilling session PR links: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO stats(key, value) VALUES (?, 1)`, sessionPRLinksReadyKey); err != nil {
		return fmt.Errorf("marking session PR links ready: %w", err)
	}
	return nil
}

// EncodePRLinks returns the stored text form of links: a JSON array, or
// the empty string when there are none.
func EncodePRLinks(links []PRLink) string {
	if len(links) == 0 {
		return ""
	}
	b, err := json.Marshal(links)
	if err != nil {
		return ""
	}
	return string(b)
}

var malformedPRLinksWarning sync.Once

// DecodePRLinks parses the stored text form. Empty or malformed text
// decodes to nil so one damaged row cannot break a session listing.
func DecodePRLinks(text string) []PRLink {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}
	var links []PRLink
	if err := json.Unmarshal([]byte(text), &links); err != nil {
		malformedPRLinksWarning.Do(func() { log.Print("invalid stored PR-link JSON; links omitted") })
		return nil
	}
	if len(links) == 0 {
		return nil
	}
	return links
}

// prLinksColumn scans the stored pr_links text into a slice.
type prLinksColumn struct{ dst *[]PRLink }

func (c prLinksColumn) Scan(src any) error {
	switch v := src.(type) {
	case nil:
		*c.dst = nil
	case string:
		*c.dst = DecodePRLinks(v)
	case []byte:
		*c.dst = DecodePRLinks(string(v))
	default:
		return fmt.Errorf("scanning pr_links: unsupported type %T", src)
	}
	return nil
}

// PRFilter selects sessions by repository or pull request number, optionally narrowed to one host.
type PRFilter struct {
	Host       string
	Repository string
	Number     int
}

// IsZero reports whether the filter selects nothing.
func (f PRFilter) IsZero() bool { return f.Repository == "" && f.Number <= 0 }

// ErrInvalidPRFilter identifies a pull request filter ParsePRFilter rejects.
var ErrInvalidPRFilter = errors.New("invalid pr filter")

// ParsePRFilter accepts #123, owner/repo[#123], or host::owner/repo[#123].
func ParsePRFilter(value string) (PRFilter, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return PRFilter{}, nil
	}
	repo, num, hasNum := strings.Cut(value, "#")
	repo = strings.Trim(strings.TrimSpace(repo), "/")
	host, path, qualified := strings.Cut(repo, "::")
	if qualified {
		repo = strings.Trim(path, "/")
		if host == "" || strings.ContainsAny(host, "/ \t\r\n") {
			return PRFilter{}, fmt.Errorf("%w %q: invalid host", ErrInvalidPRFilter, value)
		}
	}
	if (repo != "" || !hasNum || qualified) && (!strings.Contains(repo, "/") || strings.Contains(repo, "://")) {
		return PRFilter{}, fmt.Errorf(
			"%w %q: want #123, owner/repo, owner/repo#123, or host::owner/repo#123", ErrInvalidPRFilter, value,
		)
	}
	f := PRFilter{Repository: strings.ToLower(repo)}
	if qualified {
		f.Host = strings.ToLower(host)
	}
	if hasNum {
		n, err := strconv.Atoi(strings.TrimSpace(num))
		if err != nil || n <= 0 {
			return PRFilter{}, fmt.Errorf(
				"%w %q: invalid pull request number", ErrInvalidPRFilter, value,
			)
		}
		f.Number = n
	}
	return f, nil
}

// labelsColumn scans a JSON array of labels into a slice.
type labelsColumn struct{ dst *[]string }

// LabelsScanner scans a JSON array of labels into dst. An empty array scans
// to nil, the value an unlabeled session carries on every backend.
func LabelsScanner(dst *[]string) sql.Scanner { return labelsColumn{dst} }

// LabelsArg returns labels as a non-nil slice for mirrors whose labels
// column is a non-null array, so an unlabeled session writes an empty array
// and fingerprints the same as one whose labels were all removed.
func LabelsArg(labels []string) []string {
	if labels == nil {
		return []string{}
	}
	return labels
}

func (c labelsColumn) Scan(src any) error {
	var text string
	switch v := src.(type) {
	case nil:
		*c.dst = nil
		return nil
	case string:
		text = v
	case []byte:
		text = string(v)
	default:
		return fmt.Errorf("scanning labels: unsupported type %T", src)
	}
	var labels []string
	if err := json.Unmarshal([]byte(text), &labels); err != nil {
		return fmt.Errorf("scanning labels: %w", err)
	}
	if len(labels) == 0 {
		labels = nil
	}
	*c.dst = labels
	return nil
}

// GetSessionPRLinkURLs returns the structured pull request URLs for a session.
// A missing session yields an empty map.
func (db *DB) GetSessionPRLinkURLs(
	ctx context.Context, sessionID string,
) (map[string]struct{}, error) {
	var text string
	err := db.Reader().QueryRowContext(ctx,
		"SELECT structured_pr_links FROM sessions WHERE id = ?", sessionID,
	).Scan(&text)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("reading pr links for %s: %w", sessionID, err)
	}
	seen := make(map[string]struct{})
	for _, link := range DecodePRLinks(text) {
		seen[link.URL] = struct{}{}
	}
	return seen, nil
}

// PromptPRLinks finds links in retained user dialogue.
func PromptPRLinks(messages []Message) []PRLink {
	links, _ := PromptPRLinksContext(context.Background(), messages)
	return links
}

// PromptPRLinksContext allows hosted projection to stop when its deadline expires.
func PromptPRLinksContext(ctx context.Context, messages []Message) ([]PRLink, error) {
	var lists [][]PRLink
	for _, msg := range messages {
		if msg.Role != "user" || msg.IsSystem || msg.IsCompactBoundary || msg.SourceSubtype == parser.SourceSubtypeToolResult || IsSystemPrefixed(msg.Content, msg.Role) {
			continue
		}
		content := msg.Content
		if msg.DialogueText != nil {
			content = *msg.DialogueText
		}
		trimmed := strings.TrimSpace(content)
		if strings.HasPrefix(trimmed, "<bash-stdout>") || strings.HasPrefix(trimmed, "<bash-stderr>") {
			continue
		}
		content = withoutSystemReminders(content)
		links, err := parser.PromptPRLinksContext(ctx, content)
		if err != nil {
			return nil, err
		}
		lists = append(lists, links)
	}
	return parser.CombinePRLinks(lists...), nil
}

func withoutSystemReminders(text string) string {
	const open = "<system-reminder"
	var result strings.Builder
	for {
		start := strings.Index(text, open)
		if start < 0 {
			break
		}
		endName := start + len(open)
		if endName == len(text) || !strings.ContainsRune("> \t\r\n", rune(text[endName])) {
			result.WriteString(text[:endName])
			text = text[endName:]
			continue
		}
		tagEnd := strings.IndexByte(text[endName:], '>')
		if tagEnd < 0 {
			break
		}
		body := endName + tagEnd + 1
		end := strings.Index(text[body:], SystemReminderCloseTag)
		if end < 0 {
			break
		}
		result.WriteString(text[:start])
		result.WriteByte(' ')
		text = text[body+end+len(SystemReminderCloseTag):]
	}
	result.WriteString(text)
	return result.String()
}

// Structured links lead the combined list, even when the same pull request
// appeared in a prompt first. Keep those sources distinct for later edits.
func appendStructuredPRLinksTx(tx transactionQueries, id string, links []PRLink) error {
	var stored, structured string
	if err := tx.QueryRow("SELECT pr_links, structured_pr_links FROM sessions WHERE id=?", id).Scan(&stored, &structured); err != nil {
		return err
	}
	merged := parser.MergePRLinks(DecodePRLinks(structured), links)
	all := parser.CombinePRLinks(merged, DecodePRLinks(stored))
	_, err := tx.Exec(`UPDATE sessions SET structured_pr_links=?, pr_links=?,
		local_modified_at=strftime('%Y-%m-%dT%H:%M:%fZ','now') WHERE id=?`,
		EncodePRLinks(merged), EncodePRLinks(all), id)
	return err
}

func writeSessionPromptPRLinksTx(tx transactionQueries, id, stored string, links []PRLink) error {
	encoded := EncodePRLinks(links)
	if encoded == stored {
		return nil
	}
	_, err := tx.Exec(`UPDATE sessions SET pr_links=?, local_modified_at=strftime('%Y-%m-%dT%H:%M:%fZ','now') WHERE id=?`, encoded, id)
	return err
}

const promptPRLinkCandidateSQL = `role='user' AND (COALESCE(` + sqliteDialogueExprBare + `, content) LIKE '%http://%' OR COALESCE(` + sqliteDialogueExprBare + `, content) LIKE '%https://%')`

type readerQueries struct {
	ctx context.Context
	r   interface {
		QueryContext(context.Context, string, ...any) (*sql.Rows, error)
		QueryRowContext(context.Context, string, ...any) *sql.Row
	}
}

func (q readerQueries) Exec(string, ...any) (sql.Result, error) {
	return nil, errors.New("read-only query adapter does not support Exec")
}

func (q readerQueries) Query(query string, args ...any) (*sql.Rows, error) {
	return q.r.QueryContext(q.ctx, query, args...)
}

func (q readerQueries) QueryRow(query string, args ...any) *sql.Row {
	return q.r.QueryRowContext(q.ctx, query, args...)
}

var errStalePrecomputedPRLinks = errors.New("stale precomputed PR links")

type precomputedIncrementalPRLinks struct {
	baseStored      string
	baseStructured  string
	expectedStored  string
	noop            bool
	simpleAppend    bool
	retryOnStale    bool
	addedDerived    []PRLink
	existingPrompts []PRLink
	existingTools   []PRLink
	existingPushes  []PRLink
	addedPrompts    []PRLink
	addedTools      []PRLink
}

func allPRLinkURLsPresent(stored, candidate []PRLink) bool {
	if len(candidate) == 0 {
		return true
	}
	seen := make(map[string]struct{}, len(stored))
	for _, link := range stored {
		seen[link.URL] = struct{}{}
	}
	for _, link := range candidate {
		if _, ok := seen[link.URL]; !ok {
			return false
		}
	}
	return true
}

// precomputeIncrementalPRLinks extracts derived PR links from storage-projected
// incremental messages and, when the session already holds derived links, reads
// the existing prompt/tool/push groups on the read pool before acquiring db.Mu
// so the write lock never scans the full session.
func (db *DB) precomputeIncrementalPRLinks(
	ctx context.Context,
	id string,
	messages []Message,
	addedStructured []PRLink,
	retryOnStale bool,
) (*precomputedIncrementalPRLinks, error) {
	if len(messages) == 0 || db.UsageOnlyStorage() {
		return nil, nil
	}
	prompts, err := PromptPRLinksContext(ctx, messages)
	if err != nil {
		return nil, err
	}
	tools, err := ToolCallPRLinks(ctx, messages)
	if err != nil {
		return nil, err
	}
	derived := parser.CombinePRLinks(prompts, tools)
	if len(derived) == 0 {
		return nil, nil
	}
	var stored, structured string
	err = db.Reader().QueryRowContext(ctx,
		`SELECT pr_links, structured_pr_links FROM sessions WHERE id=?`, id,
	).Scan(&stored, &structured)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	mergedStructured := DecodePRLinks(structured)
	expectedStored := stored
	if len(addedStructured) > 0 {
		mergedStructured = parser.MergePRLinks(mergedStructured, addedStructured)
		expectedStored = EncodePRLinks(parser.CombinePRLinks(mergedStructured, DecodePRLinks(stored)))
	}
	// Structured links always outrank prompt, tool, and push links, so any
	// derived links already present in structured cannot add or reorder pr_links.
	if allPRLinkURLsPresent(mergedStructured, derived) {
		return &precomputedIncrementalPRLinks{
			baseStored:     stored,
			baseStructured: structured,
			expectedStored: expectedStored,
			noop:           true,
			retryOnStale:   retryOnStale,
		}, nil
	}
	if stored == structured {
		// No prior derived links exist; append in O(1) inside the transaction
		// if stored is unchanged, or retry outside db.Mu if another writer added
		// derived links concurrently.
		return &precomputedIncrementalPRLinks{
			baseStored:     stored,
			baseStructured: structured,
			expectedStored: expectedStored,
			simpleAppend:   true,
			addedDerived:   derived,
			retryOnStale:   retryOnStale,
		}, nil
	}
	rq := readerQueries{ctx: ctx, r: db.Reader()}
	existingPrompts, existingTools, existingPushes, err := readSessionDerivedPRLinksTx(ctx, rq, id)
	if err != nil {
		return nil, err
	}
	combined := parser.CombinePRLinks(
		mergedStructured,
		existingPrompts,
		prompts,
		existingTools,
		tools,
		existingPushes,
	)
	if EncodePRLinks(combined) == expectedStored {
		return &precomputedIncrementalPRLinks{
			baseStored:     stored,
			baseStructured: structured,
			expectedStored: expectedStored,
			noop:           true,
			retryOnStale:   retryOnStale,
		}, nil
	}
	return &precomputedIncrementalPRLinks{
		baseStored:      stored,
		baseStructured:  structured,
		expectedStored:  expectedStored,
		existingPrompts: existingPrompts,
		existingTools:   existingTools,
		existingPushes:  existingPushes,
		addedPrompts:    prompts,
		addedTools:      tools,
		retryOnStale:    retryOnStale,
	}, nil
}

func readSessionDerivedPRLinksTx(ctx context.Context, tx transactionQueries, id string) (prompts, tools, pushes []PRLink, err error) {
	rows, err := tx.Query(`SELECT `+selectMessageCols+` FROM messages WHERE session_id=? AND `+promptPRLinkCandidateSQL+` ORDER BY ordinal`, id)
	if err != nil {
		return nil, nil, nil, err
	}
	defer rows.Close()
	messages, err := ScanMessages(rows)
	if closeErr := rows.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return nil, nil, nil, err
	}
	tools, err = storedToolCallPRLinksTx(ctx, tx, id)
	if err != nil {
		return nil, nil, nil, err
	}
	pushes, err = branchPushPRLinksTx(tx, id)
	if err != nil {
		return nil, nil, nil, err
	}
	return PromptPRLinks(messages), tools, pushes, nil
}

func RefreshSessionPromptPRLinksTx(ctx context.Context, tx transactionQueries, id string) error {
	var stored, structured string
	if err := tx.QueryRow(`SELECT pr_links, structured_pr_links FROM sessions WHERE id=?`, id).Scan(&stored, &structured); err != nil {
		return err
	}
	prompts, tools, pushes, err := readSessionDerivedPRLinksTx(ctx, tx, id)
	if err != nil {
		return err
	}
	links := parser.CombinePRLinks(DecodePRLinks(structured), prompts, tools, pushes)
	return writeSessionPromptPRLinksTx(tx, id, stored, links)
}

func refreshSessionPromptPRLinksFromMessagesTx(ctx context.Context, tx transactionQueries, id string, messages []Message) error {
	var stored, structured string
	if err := tx.QueryRow(`SELECT pr_links, structured_pr_links FROM sessions WHERE id=?`, id).Scan(&stored, &structured); err != nil {
		return err
	}
	prompts, err := PromptPRLinksContext(ctx, messages)
	if err != nil {
		return err
	}
	tools, err := ToolCallPRLinks(ctx, messages)
	if err != nil {
		return err
	}
	pushes, err := branchPushPRLinksTx(tx, id)
	if err != nil {
		return err
	}
	links := parser.CombinePRLinks(DecodePRLinks(structured), prompts, tools, pushes)
	return writeSessionPromptPRLinksTx(tx, id, stored, links)
}

func appendSessionStructuredPRLinksTx(tx transactionQueries, id string, added []PRLink, usageOnly bool) error {
	if len(added) == 0 {
		return nil
	}
	var stored, structured string
	if err := tx.QueryRow(`SELECT pr_links, structured_pr_links FROM sessions WHERE id=?`, id).Scan(&stored, &structured); err != nil {
		return err
	}
	mergedStructured := parser.MergePRLinks(DecodePRLinks(structured), added)
	encodedStructured := EncodePRLinks(mergedStructured)
	var encodedPR string
	if usageOnly {
		encodedPR = encodedStructured
	} else {
		// Structured links always precede prompt/tool/branch links in full parses.
		// Combining mergedStructured before the existing pr_links preserves that
		// exact order without scanning every message in the session.
		encodedPR = EncodePRLinks(parser.CombinePRLinks(mergedStructured, DecodePRLinks(stored)))
	}
	if encodedStructured == structured && encodedPR == stored {
		return nil
	}
	_, err := tx.Exec(`UPDATE sessions SET structured_pr_links=?, pr_links=?, local_modified_at=strftime('%Y-%m-%dT%H:%M:%fZ','now') WHERE id=?`, encodedStructured, encodedPR, id)
	return err
}

func appendSessionPromptPRLinksTx(ctx context.Context, tx transactionQueries, id string, messages []Message) error {
	return appendSessionPromptPRLinksWithPrecomputedTx(ctx, tx, id, messages, nil)
}

func appendSessionPromptPRLinksWithPrecomputedTx(
	ctx context.Context,
	tx transactionQueries,
	id string,
	messages []Message,
	pre *precomputedIncrementalPRLinks,
) error {
	if len(messages) == 0 {
		return nil
	}
	if pre != nil {
		var stored, structured string
		if err := tx.QueryRow(`SELECT pr_links, structured_pr_links FROM sessions WHERE id=?`, id).Scan(&stored, &structured); err != nil {
			return err
		}
		if stored == pre.expectedStored {
			if pre.noop {
				return nil
			}
			if pre.simpleAppend {
				return writeSessionPromptPRLinksTx(tx, id, stored, parser.CombinePRLinks(DecodePRLinks(stored), pre.addedDerived))
			}
			links := parser.CombinePRLinks(
				DecodePRLinks(structured),
				pre.existingPrompts,
				pre.addedPrompts,
				pre.existingTools,
				pre.addedTools,
				pre.existingPushes,
			)
			return writeSessionPromptPRLinksTx(tx, id, stored, links)
		}
		if pre.retryOnStale {
			return errStalePrecomputedPRLinks
		}
	}
	prompts, err := PromptPRLinksContext(ctx, messages)
	if err != nil {
		return err
	}
	tools, err := ToolCallPRLinks(ctx, messages)
	if err != nil {
		return err
	}
	derived := parser.CombinePRLinks(prompts, tools)
	if len(derived) == 0 {
		return nil
	}
	var stored, structured string
	if err := tx.QueryRow(`SELECT pr_links, structured_pr_links FROM sessions WHERE id=?`, id).Scan(&stored, &structured); err != nil {
		return err
	}
	if allPRLinkURLsPresent(DecodePRLinks(structured), derived) {
		return nil
	}
	// Full parses order PR links by source group: structured, prompts, tools,
	// then branch pushes. When an append adds prompt or tool links and the
	// session already holds derived links, refresh so group order matches.
	if stored != structured {
		return RefreshSessionPromptPRLinksTx(ctx, tx, id)
	}
	return writeSessionPromptPRLinksTx(tx, id, stored, parser.CombinePRLinks(DecodePRLinks(stored), derived))
}

// GetSessionStructuredPRLinks returns parser-recorded links without prompt links.
func (db *DB) GetSessionStructuredPRLinks(ctx context.Context, id string) ([]PRLink, error) {
	var encoded string
	if err := db.Reader().QueryRowContext(ctx, `SELECT structured_pr_links FROM sessions WHERE id=?`, id).Scan(&encoded); err != nil {
		return nil, err
	}
	return DecodePRLinks(encoded), nil
}

// PromptPRLinksDataVersion is the first data version whose pr_links include
// links found in retained prompts.
const PromptPRLinksDataVersion = 184

const (
	PRLinksBackfillStateKey   = "pr_links_backfill_state"
	prLinksBackfillVersion    = "1"
	PRLinksBackfillScopeAll   = "all"
	PRLinksBackfillScopeTools = "tools"

	// This versions derived links independently of provider parser output.
	// Increment it to queue a refresh from retained prompts and tool calls.
	PRLinksDerivationVersionKey = "pr_links_derivation_version"
	prLinksDerivationVersion    = 2
)

// prLinksBackfillBatchSize bounds the sessions one backfill transaction
// rewrites. It is a variable so tests can cross a batch with a few sessions.
var prLinksBackfillBatchSize = 256

func FormatPRLinksBackfillState(scope, cursor string) string {
	return prLinksBackfillVersion + ":" + scope + ":" + cursor
}

func parsePRLinksBackfillState(raw string) (scope, cursor string, known bool) {
	version, rest, ok := strings.Cut(raw, ":")
	if !ok || version != prLinksBackfillVersion {
		return "", "", false
	}
	scope, cursor, ok = strings.Cut(rest, ":")
	if !ok || (scope != PRLinksBackfillScopeAll && scope != PRLinksBackfillScopeTools) {
		return "", "", false
	}
	return scope, cursor, true
}

const (
	prLinksPushBackfillCursorKey = "pr_links_push_backfill_cursor"
)

// upgradePRLinksTx updates PR-link and push-link metadata synchronously before
// user_version advances. Non-daemon opens and direct upgrade tests use this
// entry point.
func (db *DB) upgradePRLinksTx(ctx context.Context, tx *sql.Tx) error {
	return db.upgradePRLinksOptionsTx(ctx, tx, false)
}

// upgradePRLinksOptionsTx prepares PR-link and push-link backfills before
// user_version advances. When deferBackfill is true (daemon startup), all
// archive-scale work is queued in stats so open stays O(1); when false, push
// links are backfilled inline in tx while prompt/tool PR links are queued for
// preparePRLinksBackfill to drain before Open returns.
func (db *DB) upgradePRLinksOptionsTx(ctx context.Context, tx *sql.Tx, deferBackfill bool) error {
	version, _, err := ReadUserVersion(ctx, tx)
	if err != nil {
		return err
	}
	if !db.UsageOnlyStorage() {
		if err := queueRetainedPRLinkBackfillTx(ctx, tx); err != nil {
			return err
		}
	}
	needPushLinks := version < 195 && !db.ArchiveContent().OmitsToolContent()
	needToolPRLinks := version < toolPRLinksDataVersion
	if !needPushLinks && !needToolPRLinks {
		return nil
	}
	var hasSessions bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sessions)`).Scan(&hasSessions); err != nil {
		return fmt.Errorf("checking sessions for PR link backfill: %w", err)
	}
	if !hasSessions {
		return nil
	}
	if needPushLinks {
		if deferBackfill {
			if _, err := tx.ExecContext(ctx,
				`INSERT OR IGNORE INTO stats(key, value) VALUES (?, '')`,
				prLinksPushBackfillCursorKey,
			); err != nil {
				return fmt.Errorf("queueing push link backfill: %w", err)
			}
		} else {
			ids, err := pushLinkBackfillSessionIDsTx(ctx, tx)
			if err != nil {
				return err
			}
			for _, id := range ids {
				if err := RefreshSessionCommitLinksTx(ContextTransaction{Ctx: ctx, Tx: tx}, id); err != nil {
					return fmt.Errorf("backfilling push links: %w", err)
				}
			}
		}
	}
	if !needToolPRLinks {
		return nil
	}
	// Copy legacy structured PR links atomically before user_version advances
	// so no post-upgrade writer can store derived links that a deferred copy
	// would mistakenly promote into structured_pr_links.
	if version < PromptPRLinksDataVersion {
		if _, err := tx.ExecContext(ctx,
			`UPDATE sessions
			 SET structured_pr_links = pr_links
			 WHERE structured_pr_links IS NOT pr_links`,
		); err != nil {
			return fmt.Errorf("copying structured PR links: %w", err)
		}
	}
	if db.UsageOnlyStorage() {
		return nil
	}
	if version < PromptPRLinksDataVersion {
		_, err = tx.ExecContext(ctx,
			`INSERT INTO stats(key, value) VALUES (?, ?)
			 ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
			PRLinksBackfillStateKey, FormatPRLinksBackfillState(PRLinksBackfillScopeAll, ""),
		)
	} else {
		_, err = tx.ExecContext(ctx,
			`INSERT OR IGNORE INTO stats(key, value) VALUES (?, ?)`,
			PRLinksBackfillStateKey, FormatPRLinksBackfillState(PRLinksBackfillScopeTools, ""),
		)
	}
	if err != nil {
		return fmt.Errorf("queueing PR link backfill: %w", err)
	}
	return nil
}

// Queue the new derivation and record its version in the same transaction.
// Restart the old cursor, whose earlier batches used the old derivation, but
// leave the new cursor alone on subsequent opens.
func queueRetainedPRLinkBackfillTx(ctx context.Context, tx *sql.Tx) error {
	result, err := tx.ExecContext(ctx,
		`INSERT INTO stats(key, value) VALUES (?, ?)
		 ON CONFLICT(key) DO UPDATE SET value = excluded.value
		 WHERE stats.value < excluded.value`,
		PRLinksDerivationVersionKey, prLinksDerivationVersion,
	)
	if err != nil {
		return fmt.Errorf("recording PR link derivation version: %w", err)
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("checking PR link derivation version: %w", err)
	}
	if changed == 0 {
		return nil
	}
	_, err = tx.ExecContext(ctx,
		`INSERT INTO stats(key, value)
		 SELECT ?, ? WHERE EXISTS(SELECT 1 FROM sessions)
		 ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
		PRLinksBackfillStateKey, FormatPRLinksBackfillState(PRLinksBackfillScopeAll, ""),
	)
	if err != nil {
		return fmt.Errorf("queueing retained PR link backfill: %w", err)
	}
	return nil
}

func pushLinkBackfillSessionIDsTx(ctx context.Context, tx *sql.Tx) ([]string, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT DISTINCT t.session_id
		 FROM tool_calls t
		 JOIN sessions s ON s.id = t.session_id
		 WHERE t.category = 'Bash'
		   AND t.input_json LIKE '%git%'
		   AND t.input_json LIKE '%push%'`,
	)
	if err != nil {
		return nil, fmt.Errorf("finding push link backfill sessions: %w", err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scanning push link backfill session: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading push link backfill sessions: %w", err)
	}
	return ids, nil
}

// preparePRLinksBackfill checks whether a PR-link or push-link backfill is
// pending and either defers it for the daemon or finishes it synchronously
// before Open returns.
func (db *DB) preparePRLinksBackfill(ctx context.Context, progress OpenProgressFunc, deferBackfill bool) error {
	pending := false
	var raw string
	err := db.Reader().QueryRowContext(ctx,
		`SELECT CAST(value AS TEXT) FROM stats WHERE key = ?`,
		PRLinksBackfillStateKey,
	).Scan(&raw)
	switch {
	case err == nil:
		if _, _, known := parsePRLinksBackfillState(raw); !known {
			return errors.New("unknown PR link backfill state")
		}
		pending = true
	case !errors.Is(err, sql.ErrNoRows):
		return fmt.Errorf("reading PR link backfill state: %w", err)
	}
	if !pending {
		var pushPending bool
		if err := db.Reader().QueryRowContext(ctx,
			`SELECT EXISTS(SELECT 1 FROM stats WHERE key = ?)`,
			prLinksPushBackfillCursorKey,
		).Scan(&pushPending); err != nil {
			return fmt.Errorf("checking pending push link backfill: %w", err)
		}
		pending = pushPending
	}
	if !pending {
		return nil
	}
	db.PRLinksBackfillPending.Store(true)
	if deferBackfill {
		return nil
	}
	progress.report("Backfilling pull request links")
	return db.BackfillPRLinks(ctx)
}

// BackfillPRLinks derives prompt, tool-call, and push pull request links for
// sessions queued by an archive upgrade, one batch per writer hold, advancing
// durable cursors in stats so restarts resume where they left off.
func (db *DB) BackfillPRLinks(ctx context.Context) error {
	for db.PRLinksBackfillPending.Load() {
		if _, err := db.backfillPRLinksBatch(ctx); err != nil {
			return err
		}
	}
	return nil
}

func (db *DB) backfillPRLinksBatch(ctx context.Context) (bool, error) {
	done, err := RetryAcrossHandoff(ctx, db, func() (bool, error) {
		if err := db.LockWriterCtx(ctx); err != nil {
			return false, err
		}
		defer db.Mu.Unlock()
		if db.WriterClosed() {
			return false, ErrWriterClosed
		}
		tx, err := db.Writer().BeginTx(ctx, nil)
		if err != nil {
			return false, err
		}
		defer func() { _ = tx.Rollback() }()

		// Step 1: derive prompt and tool-call PR links.
		if !db.UsageOnlyStorage() {
			// Lock before reading the cursor, as BuildToolSubstringBatch does.
			if _, err := tx.ExecContext(ctx, `UPDATE stats SET value = value WHERE key = ?`, PRLinksBackfillStateKey); err != nil {
				return false, err
			}
			var raw string
			err = tx.QueryRowContext(ctx,
				`SELECT CAST(value AS TEXT) FROM stats WHERE key = ?`,
				PRLinksBackfillStateKey,
			).Scan(&raw)
			if err == nil {
				scope, cursor, known := parsePRLinksBackfillState(raw)
				if !known {
					return false, errors.New("unknown PR link backfill state")
				}
				candidate := "EXISTS(SELECT 1 FROM tool_calls t WHERE t.session_id=sessions.id AND t.category IN ('Bash','Task') AND t.input_json IS NOT NULL)"
				if scope == PRLinksBackfillScopeAll {
					candidate += " OR EXISTS(SELECT 1 FROM messages WHERE messages.session_id=sessions.id AND " + promptPRLinkCandidateSQL + ")"
				}
				ids, err := SessionIDsTx(ctx, tx, "id > ? AND ("+candidate+") ORDER BY id LIMIT ?", cursor, prLinksBackfillBatchSize)
				if err != nil {
					return false, err
				}
				for _, id := range ids {
					if err := RefreshSessionPromptPRLinksTx(ctx, ContextTransaction{Ctx: ctx, Tx: tx}, id); err != nil {
						return false, fmt.Errorf("backfilling PR links: %w", err)
					}
				}
				if len(ids) < prLinksBackfillBatchSize {
					if _, err := tx.ExecContext(ctx, `DELETE FROM stats WHERE key = ?`, PRLinksBackfillStateKey); err != nil {
						return false, fmt.Errorf("clearing PR link backfill state: %w", err)
					}
					var pushPending bool
					if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM stats WHERE key = ?)`, prLinksPushBackfillCursorKey).Scan(&pushPending); err != nil {
						return false, fmt.Errorf("checking pending push link backfill: %w", err)
					}
					return !pushPending, tx.Commit()
				}
				next := FormatPRLinksBackfillState(scope, ids[len(ids)-1])
				if _, err := tx.ExecContext(ctx, `UPDATE stats SET value = ? WHERE key = ?`, next, PRLinksBackfillStateKey); err != nil {
					return false, fmt.Errorf("advancing PR link backfill cursor: %w", err)
				}
				return false, tx.Commit()
			} else if !errors.Is(err, sql.ErrNoRows) {
				return false, fmt.Errorf("reading PR link backfill state: %w", err)
			}
		}

		// Step 3: backfill git push commit/branch links from Bash tool calls in batches.
		var pushCursor string
		err = tx.QueryRowContext(ctx,
			`SELECT CAST(value AS TEXT) FROM stats WHERE key = ?`,
			prLinksPushBackfillCursorKey,
		).Scan(&pushCursor)
		if errors.Is(err, sql.ErrNoRows) {
			return true, tx.Commit()
		}
		if err != nil {
			return false, fmt.Errorf("reading push link backfill cursor: %w", err)
		}
		if db.ArchiveContent().OmitsToolContent() {
			if _, err := tx.ExecContext(ctx, `DELETE FROM stats WHERE key = ?`, prLinksPushBackfillCursorKey); err != nil {
				return false, fmt.Errorf("clearing push link backfill state: %w", err)
			}
			return true, tx.Commit()
		}
		ids, err := SessionIDsTx(ctx, tx,
			`id > ? AND EXISTS(SELECT 1 FROM tool_calls t WHERE t.session_id = sessions.id AND t.category = 'Bash' AND t.input_json LIKE '%git%' AND t.input_json LIKE '%push%') ORDER BY id LIMIT ?`,
			pushCursor, prLinksBackfillBatchSize,
		)
		if err != nil {
			return false, fmt.Errorf("finding push link backfill sessions: %w", err)
		}
		for _, id := range ids {
			if err := RefreshSessionCommitLinksTx(ContextTransaction{Ctx: ctx, Tx: tx}, id); err != nil {
				return false, fmt.Errorf("backfilling push links: %w", err)
			}
		}
		if len(ids) < prLinksBackfillBatchSize {
			if _, err := tx.ExecContext(ctx, `DELETE FROM stats WHERE key = ?`, prLinksPushBackfillCursorKey); err != nil {
				return false, fmt.Errorf("clearing push link backfill state: %w", err)
			}
			return true, tx.Commit()
		}
		if _, err := tx.ExecContext(ctx, `UPDATE stats SET value = ? WHERE key = ?`, ids[len(ids)-1], prLinksPushBackfillCursorKey); err != nil {
			return false, fmt.Errorf("advancing push link backfill cursor: %w", err)
		}
		return false, tx.Commit()
	})
	if done && err == nil {
		db.PRLinksBackfillPending.Store(false)
	}
	return done, err
}

const maxPRCommandInputBytes = 256 * 1024

func callPRLinks(ctx context.Context, category, input string) ([]PRLink, error) {
	if category == "Task" {
		if !strings.Contains(input, "://") &&
			!strings.Contains(input, `\/`) &&
			!strings.Contains(input, `\u`) {
			return nil, ctx.Err()
		}
		return taskPRLinks(ctx, input)
	}
	if category != "Bash" || len(input) > maxPRCommandInputBytes {
		return nil, ctx.Err()
	}
	if !strings.Contains(input, `\u`) &&
		(!strings.Contains(input, `\`) || (!commitToolCallRE.MatchString(input) &&
			!strings.Contains(input, `\\\n`) && !strings.Contains(input, `\\\r\n`))) &&
		!parser.MayContainPRCommand(input) {
		return nil, ctx.Err()
	}
	commands, ok := parser.ShellInputCommands(input)
	if !ok {
		return nil, ctx.Err()
	}
	var lists [][]PRLink
	for _, command := range commands {
		links, err := parser.AnalyzePRCommand(ctx, command)
		if err != nil {
			return nil, err
		}
		lists = append(lists, links)
	}
	return parser.CombinePRLinks(lists...), nil
}

// taskPRLinks finds links in the prompt fields of a delegated task, including
// each agent a spawn names, and ignores its descriptions.
func taskPRLinks(ctx context.Context, input string) ([]PRLink, error) {
	var payload struct {
		Prompt  string         `json:"prompt"`
		Task    string         `json:"task"`
		Message string         `json:"message"`
		Content jsontext.Value `json:"content"`
		Agents  []struct {
			Prompt string `json:"prompt"`
		} `json:"agents"`
	}
	if json.Unmarshal([]byte(input), &payload) != nil {
		return nil, ctx.Err()
	}
	var content string
	_ = json.Unmarshal(payload.Content, &content)
	text := []string{payload.Prompt, payload.Message, payload.Task, content}
	for _, agent := range payload.Agents {
		text = append(text, agent.Prompt)
	}
	return parser.PromptPRLinksContext(ctx, strings.Join(text, "\n"))
}

// ToolCallPRLinks derives links from each independent tool call.
func ToolCallPRLinks(ctx context.Context, messages []Message) ([]PRLink, error) {
	var lists [][]PRLink
	for _, message := range messages {
		for _, call := range message.ToolCalls {
			links, err := callPRLinks(ctx, call.Category, call.InputJSON)
			if err != nil {
				return nil, err
			}
			lists = append(lists, links)
		}
	}
	return parser.CombinePRLinks(lists...), nil
}

func storedToolCallsTx(tx transactionQueries, id string) ([]ToolCall, error) {
	rows, err := tx.Query(`SELECT t.category, t.tool_name, COALESCE(t.input_json,'') FROM tool_calls t JOIN messages m ON m.id=t.message_id WHERE t.session_id=? AND t.category IN ('Bash','Task') AND t.input_json IS NOT NULL ORDER BY m.ordinal, t.id`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var calls []ToolCall
	for rows.Next() {
		var call ToolCall
		if err := rows.Scan(&call.Category, &call.ToolName, &call.InputJSON); err != nil {
			return nil, err
		}
		calls = append(calls, call)
	}
	return calls, rows.Err()
}

func storedToolCallPRLinksTx(ctx context.Context, tx transactionQueries, id string) ([]PRLink, error) {
	calls, err := storedToolCallsTx(tx, id)
	if err != nil {
		return nil, err
	}
	return ToolCallPRLinks(ctx, []Message{{ToolCalls: calls}})
}

const toolPRLinksDataVersion = 190
