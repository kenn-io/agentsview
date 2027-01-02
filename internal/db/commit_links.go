package db

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/shellquote"
	"go.kenn.io/agentsview/internal/signals"
	"go.kenn.io/kit/textcut"
)

const (
	CommitLinksBackfillKey = "commit_links_backfill_v3"
	commitCommandToken     = `(?:"(?:\\[\s\S]|[^"\\])*"|'(?:[^']|'\\'')*'|[^\s;&|"']+)`
	commitGlobalOption     = `(?:-[cC]\s+` + commitCommandToken + `|--(?:git-dir|work-tree|namespace|config-env)(?:=|\s+)` + commitCommandToken + `|'--(?:git-dir|work-tree|namespace|config-env)=(?:[^']|'\\'')*'|-[pP]|--(?:no-pager|paginate|bare|no-replace-objects|literal-pathspecs|glob-pathspecs|noglob-pathspecs|icase-pathspecs|no-optional-locks|no-lazy-fetch|no-advice))`
)

var (
	commitCommandRE  = parser.CodeModeCommandRE
	commitToolCallRE = parser.CodeModeToolCallRE
	commitPollRE     = regexp.MustCompile(`\btools\.write_stdin\s*\(\s*\{[^{}]*["']?session_id["']?\s*:\s*([0-9]+)`)
	commitRunningRE  = regexp.MustCompile(`(?m)^Process running with session ID ([0-9]+)\r?$`)
	commitCellRE     = regexp.MustCompile(`(?m)^Script running with cell ID (\S+)\r?$`)
)

type CommitTurn struct {
	Heuristic bool   `json:"heuristic"`
	Ordinal   int    `json:"ordinal"`
	Text      string `json:"text"`
}

type CommitLink struct {
	SessionID      string      `json:"session_id"`
	SHA            string      `json:"sha"`
	Branch         string      `json:"branch"`
	Subject        string      `json:"subject"`
	Repository     string      `json:"repository"`
	Origin         string      `json:"origin,omitempty"`
	MessageOrdinal int         `json:"message_ordinal"`
	CallIndex      int         `json:"call_index"`
	ToolUseID      string      `json:"tool_use_id"`
	CommittedAt    string      `json:"committed_at"`
	Source         string      `json:"source"`
	Missing        bool        `json:"missing"`
	Ambiguous      bool        `json:"ambiguous"`
	Turn           *CommitTurn `json:"turn,omitempty"`
}

// commitArgv returns an argv command's shell text for a git invocation.
func commitArgv(input string) (string, bool) {
	var payload struct {
		Command []string `json:"command"`
	}
	if json.Unmarshal([]byte(input), &payload) != nil || payload.Command == nil {
		return "", false
	}
	args := payload.Command
	if len(args) == 0 {
		return "", true
	}
	program := path.Base(strings.ReplaceAll(args[0], `\`, "/"))
	if len(args) >= 3 && (program == "sh" || program == "bash" || program == "zsh") && (args[1] == "-c" || args[1] == "-lc") {
		return args[2], true
	}
	if program != "git" && !strings.EqualFold(program, "git.exe") {
		return "", true
	}
	args[0] = "git"
	for i, arg := range args {
		if strings.HasPrefix(arg, "~") {
			arg = "./" + arg
		}
		args[i] = shellquote.POSIX(arg)
	}
	return strings.Join(args, " "), true
}

func commitCommandText(input string) string {
	if command, present := commitArgv(input); present {
		return command
	}
	if jsontext.Value(input).IsValid() {
		return signals.CommandText(input)
	}
	// A batch's output and process IDs do not identify which new call owns them.
	if len(commitToolCallRE.FindAllStringIndex(input, -1)) != 1 || len(commitCommandRE.FindAllStringIndex(input, -1)) != 1 {
		return ""
	}
	commands := parser.LiteralCommands(input)
	if len(commands) != 1 {
		return ""
	}
	return commands[0]
}

type commitCall struct {
	CommitLink
	input, result, toolName string
}

// commitOutput keeps an explicitly identified result separate from other results.
type commitOutput struct {
	text, process string
}

// callOutput decodes shell results and all their running process or cell IDs.
func callOutput(result string) ([]commitOutput, []string) {
	var payload struct {
		Output      *string        `json:"output"`
		OutputDelta *string        `json:"output_delta"`
		SessionID   jsontext.Value `json:"session_id"`
	}
	if json.Unmarshal([]byte(result), &payload) == nil {
		output := payload.Output
		if output == nil {
			output = payload.OutputDelta
		}
		if output != nil {
			var running []string
			process := ""
			if err := json.Unmarshal(payload.SessionID, &process); err != nil {
				var id int64
				if json.Unmarshal(payload.SessionID, &id) == nil && id != 0 {
					process = strconv.FormatInt(id, 10)
				}
			}
			if process != "" {
				running = append(running, process)
			}
			return []commitOutput{{text: *output, process: process}}, running
		}
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal([]byte(result), &blocks) == nil && len(blocks) > 0 && blocks[0].Type == "input_text" {
		var outputs []commitOutput
		var running []string
		for _, block := range blocks {
			output, processes := callOutput(block.Text)
			outputs = append(outputs, output...)
			running = append(running, processes...)
		}
		return outputs, running
	}
	var running []string
	for _, match := range commitRunningRE.FindAllStringSubmatch(result, -1) {
		running = append(running, match[1])
	}
	for _, match := range commitCellRE.FindAllStringSubmatch(result, -1) {
		running = append(running, "cell:"+match[1])
	}
	process := ""
	if len(running) == 1 {
		process = running[0]
	}
	return []commitOutput{{text: result, process: process}}, running
}

func commitPollIDs(input, tool string) []string {
	var args struct {
		SessionID int64  `json:"session_id"`
		CellID    string `json:"cell_id"`
	}
	switch tool {
	case "write_stdin", "wait":
		if json.Unmarshal([]byte(input), &args) == nil {
			if tool == "wait" && args.CellID != "" {
				return []string{"cell:" + args.CellID}
			}
			if tool == "write_stdin" && args.SessionID != 0 {
				return []string{strconv.FormatInt(args.SessionID, 10)}
			}
		}
	case "exec":
		var ids []string
		for _, match := range commitPollRE.FindAllStringSubmatch(input, -1) {
			if !slices.Contains(ids, match[1]) {
				ids = append(ids, match[1])
			}
		}
		return ids
	}
	return nil
}

type shellOutput struct {
	call   commitCall
	chunks []string
	orders []int
}

// shellOutputs attributes process output to the command that started it.
func shellOutputs(calls []commitCall) []shellOutput {
	var owned []shellOutput
	pending := map[string]int{}
	order := 0
	for _, call := range calls {
		outputs, running := callOutput(call.result)
		command := commitCommandText(call.input)
		isCommand := pushCommandRE.MatchString(command)
		pollIDs := commitPollIDs(call.input, call.toolName)
		owner := -1
		if isCommand {
			owner = len(owned)
			owned = append(owned, shellOutput{call: call})
			for _, process := range running {
				if !slices.Contains(pollIDs, process) {
					pending[process] = owner
				}
			}
		} else if len(pollIDs) == 1 && (call.toolName != "exec" || len(commitToolCallRE.FindAllStringIndex(call.input, -1)) == 1) {
			var ok bool
			owner, ok = pending[pollIDs[0]]
			if !ok {
				continue
			}
			delete(pending, pollIDs[0])
			for _, process := range running {
				pending[process] = owner
			}
		} else if len(pollIDs) == 0 {
			continue
		}
		for _, output := range outputs {
			index := owner
			if len(pollIDs) > 0 && (isCommand || owner < 0) {
				var ok bool
				index, ok = pending[output.process]
				if !ok || !slices.Contains(pollIDs, output.process) {
					continue
				}
			}
			if index >= 0 && index < len(owned) {
				owned[index].chunks = append(owned[index].chunks, output.text)
				owned[index].orders = append(owned[index].orders, order)
				order++
			}
		}
	}
	return owned
}

func commitLinkCandidate(input, tool, category string) bool {
	return (category == "Bash" || tool == "wait") &&
		(pushCommandRE.MatchString(commitCommandText(input)) || len(commitPollIDs(input, tool)) > 0)
}

func bumpIncrementalTranscriptRevisionTx(ctx context.Context, tx transactionQueries, sessionID string, msgs []Message, update IncrementalSessionUpdate, usageOnly bool) error {
	// Replacements can remove evidence. Appends and late-hook splices only
	// affect links through commit commands and polls in the written rows,
	// including late results for existing calls.
	refresh := update.ReplaceFromOrdinal != nil && !update.lateHookSplice
	for _, msg := range msgs {
		for _, call := range msg.ToolCalls {
			refresh = refresh || commitLinkCandidate(call.InputJSON, call.ToolName, call.Category)
		}
	}
	var ids []string
	for _, link := range update.SubagentLinks {
		if link.HasResult {
			ids = append(ids, link.ToolUseID)
		}
	}
	for _, result := range update.ToolCallResultUpdates {
		if len(result.Events) > 0 {
			ids = append(ids, result.ToolUseID)
		}
	}
	for chunk := range slices.Chunk(ids, MaxSQLVars-1) {
		if refresh {
			break
		}
		placeholders, args := InPlaceholders(chunk)
		rows, err := tx.Query(`SELECT COALESCE(input_json,''), tool_name, category FROM tool_calls
 WHERE session_id=? AND tool_use_id IN `+placeholders, append([]any{sessionID}, args...)...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var input, tool, category string
			if err := rows.Scan(&input, &tool, &category); err != nil {
				return err
			}
			refresh = refresh || commitLinkCandidate(input, tool, category)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
	}
	if err := bumpTranscriptRevision(tx, sessionID, true); err != nil {
		return err
	}
	if refresh {
		if err := RefreshSessionCommitLinksTx(tx, sessionID); err != nil {
			return err
		}
	}
	if !usageOnly {
		if update.ReplaceFromOrdinal != nil && !update.lateHookSplice {
			if err := RefreshSessionPromptPRLinksTx(ctx, tx, sessionID); err != nil {
				return err
			}
		} else {
			prMsgs := msgs
			if update.lateHookSplice {
				prMsgs = update.lateHookAppended
			}
			if err := appendSessionPromptPRLinksWithPrecomputedTx(ctx, tx, sessionID, prMsgs, update.precomputedPRLinks); err != nil {
				return err
			}
		}
	}
	return refreshIncrementalImageTextOccurrencesTx(tx, sessionID, msgs, ids)
}

func RefreshSessionCommitLinksTx(tx transactionQueries, sessionID string) error {
	var calls []commitCall
	load := func(filter string, args ...any) error {
		rows, err := tx.Query(`SELECT m.ordinal, COALESCE(t.call_index,0), COALESCE(t.tool_use_id,''),
 COALESCE(m.timestamp,''), t.input_json, `+ToolCallResultContentSQL("t", "m.ordinal")+`, t.tool_name
 FROM tool_calls t JOIN messages m ON m.id=t.message_id
 WHERE t.session_id=? AND (t.category='Bash' OR t.tool_name='wait') AND t.input_json IS NOT NULL AND (`+filter+`)
 ORDER BY m.ordinal,t.call_index`, append([]any{sessionID}, args...)...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var call commitCall
			if err := rows.Scan(&call.MessageOrdinal, &call.CallIndex, &call.ToolUseID, &call.CommittedAt, &call.input, &call.result, &call.toolName); err != nil {
				return err
			}
			calls = append(calls, call)
		}
		return rows.Err()
	}
	rows, err := tx.Query(`SELECT id, input_json FROM tool_calls
 WHERE session_id=? AND (category='Bash' OR tool_name='wait')
 AND input_json LIKE '%git%' AND input_json LIKE '%push%'`, sessionID)
	if err != nil {
		return err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id, input string
		if err := rows.Scan(&id, &input); err != nil {
			return err
		}
		if pushCommandRE.MatchString(commitCommandText(input)) {
			ids = append(ids, id)
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for chunk := range slices.Chunk(ids, MaxSQLVars-1) {
		placeholders, args := InPlaceholders(chunk)
		if err := load(`t.id IN `+placeholders, args...); err != nil {
			return err
		}
	}
	if len(calls) == 0 {
		return refreshSessionBranchPushesTx(tx, sessionID, nil)
	}
	for loaded := 0; loaded < len(calls); {
		running := map[string]bool{}
		for _, call := range calls[loaded:] {
			_, processes := callOutput(call.result)
			for _, process := range processes {
				running[process] = true
			}
		}
		loaded = len(calls)
		if len(running) == 0 {
			break
		}
		// Read poll inputs first so unrelated process output is never loaded.
		rows, err := tx.Query(`SELECT id, input_json, tool_name FROM tool_calls
 WHERE session_id=? AND input_json IS NOT NULL
 AND ((category='Bash' AND (tool_name='write_stdin' OR (tool_name='exec' AND input_json LIKE '%write_stdin%')))
 OR (tool_name='wait' AND input_json LIKE '%cell_id%'))`, sessionID)
		if err != nil {
			return err
		}
		defer rows.Close()
		var pollIDs []string
		for rows.Next() {
			var id, input, tool string
			if err := rows.Scan(&id, &input, &tool); err != nil {
				return err
			}
			if slices.Contains(ids, id) {
				continue
			}
			for _, process := range commitPollIDs(input, tool) {
				if running[process] {
					pollIDs = append(pollIDs, id)
					ids = append(ids, id)
					break
				}
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		for chunk := range slices.Chunk(pollIDs, MaxSQLVars-1) {
			placeholders, args := InPlaceholders(chunk)
			if err := load(`t.id IN `+placeholders, args...); err != nil {
				return err
			}
		}
	}
	slices.SortFunc(calls, func(a, b commitCall) int {
		if order := cmp.Compare(a.MessageOrdinal, b.MessageOrdinal); order != 0 {
			return order
		}
		return cmp.Compare(a.CallIndex, b.CallIndex)
	})
	return refreshSessionBranchPushesTx(tx, sessionID, calls)
}

func (d *DB) backfillCommitLinksLocked(ctx context.Context, w *WriteHandle) error {
	tx, err := w.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var done int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM stats WHERE key=? AND value!=0`, CommitLinksBackfillKey).Scan(&done); err != nil {
		return err
	}
	if done != 0 {
		return nil
	}
	affected := make(map[string]bool)
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT session_id FROM commit_links`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return err
		}
		affected[id] = true
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	if len(affected) > 0 {
		if _, err := tx.ExecContext(ctx, `DELETE FROM commit_links`); err != nil {
			return err
		}
	}
	badTrailerOwners, err := ResolveTrailerOwners(ctx, tx, `length(sha) NOT IN (40,64) OR sha GLOB '*[^0-9a-f]*'`)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM commit_trailers WHERE length(sha) NOT IN (40,64) OR sha GLOB '*[^0-9a-f]*'`); err != nil {
		return err
	}
	if len(affected) > 0 {
		ids := make([]string, 0, len(affected))
		for id := range affected {
			ids = append(ids, id)
		}
		encoded, err := json.Marshal(ids)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET local_modified_at=strftime('%Y-%m-%dT%H:%M:%fZ','now') WHERE id IN (SELECT value FROM json_each(?))`, string(encoded)); err != nil {
			return err
		}
	}
	if badTrailerOwners != "{}" {
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET local_modified_at=strftime('%Y-%m-%dT%H:%M:%fZ','now') WHERE id IN (SELECT value FROM json_each(?))`, badTrailerOwners); err != nil {
			return err
		}
	}
	if err := markCommitLinksBackfilled(ctx, tx); err != nil {
		return err
	}
	return tx.Commit()
}

// markCommitLinksBackfilled records the backfill and protects recovered links.
// Earlier archives retain their version for the Codex identity rebuild.
func markCommitLinksBackfilled(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO stats(key,value) VALUES (?,1)`, CommitLinksBackfillKey); err != nil {
		return err
	}
	if version, _, err := ReadUserVersion(ctx, tx); err != nil || version < CodexThreadIdentityDataVersion || version >= 170 {
		return err
	}
	return AdvanceDataVersion(ctx, tx, 170)
}

// The time fallback adapts Pando's turnThatWrote; see
// docs/internal/pando-adaptation.md for attribution and changes.
const commitUserPrompt = `m.role='user' AND m.is_system=0 AND m.source_subtype<>'tool_result' AND TRIM(m.content)<>''`

var commitLinkSelect = `WITH trailer_owners AS (SELECT key AS trailer_id,value AS session_id FROM json_each(?)),
 resolved_trailers AS (
 SELECT t.*,o.session_id AS owner_id,
 ROW_NUMBER() OVER (PARTITION BY o.session_id,t.sha ORDER BY t.session_id) AS owner_rank
 FROM commit_trailers t JOIN trailer_owners o ON o.trailer_id=t.session_id)
 SELECT l.session_id,l.sha,l.branch,l.subject,l.repository,l.origin,l.message_ordinal,l.call_index,l.tool_use_id,l.committed_at,l.source,
 (s.id IS NULL OR s.deleted_at IS NOT NULL),COALESCE(s.project,l.project),
 turn.ordinal, turn.content
 FROM (
 SELECT t.owner_id AS session_id,t.sha,t.branch,t.subject,t.repository,t.origin,
 COALESCE((SELECT m.ordinal FROM messages m WHERE m.session_id=t.owner_id
 AND julianday(m.timestamp)<=julianday(t.committed_at)
 AND julianday(m.timestamp)>=julianday(t.committed_at,'-5 minutes') ORDER BY m.ordinal DESC LIMIT 1),-1) AS message_ordinal,
 -1 AS call_index,'' AS tool_use_id,t.committed_at,t.project,'trailer' AS source FROM resolved_trailers t
 WHERE t.owner_rank=1 AND length(t.sha) IN (40,64) AND t.sha NOT GLOB '*[^0-9a-f]*'
 ) l LEFT JOIN sessions s ON s.id=l.session_id
 LEFT JOIN messages turn ON turn.session_id=s.id AND turn.ordinal=(
 SELECT m.ordinal FROM messages m WHERE m.session_id=s.id AND m.ordinal<=l.message_ordinal
 AND julianday(m.timestamp)<=julianday(l.committed_at) AND ` + commitUserPrompt + `
 AND ` + SystemPrefixSQL("m.content", "m.role") + `
 ORDER BY m.ordinal DESC LIMIT 1)
 WHERE (s.id IS NOT NULL OR EXISTS(SELECT 1 FROM excluded_sessions e WHERE e.id=l.session_id))
 -- Trailers first stored after session deletion stay hidden because no project survives to scope them.
 AND (s.id IS NOT NULL OR l.project<>'') AND `

// Preserve the resolved owner's current project before its session is purged.
func retainTrailerProjectsTx(ctx context.Context, tx *sql.Tx, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	var identities []string
	for _, id := range ids {
		identities = append(identities, SessionTrailerIdentities(id)...)
	}
	owners, err := TrailerIdentityOwners(identities)
	if err != nil {
		return err
	}
	selected, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE commit_trailers SET project=(
 SELECT s.project FROM sessions s JOIN json_each(?1) o ON o.value=s.id WHERE o.key=commit_trailers.session_id)
 WHERE session_id IN (SELECT o.key FROM json_each(?1) o JOIN json_each(?2) selected ON selected.value=o.value)`, owners, string(selected))
	return err
}

// Resolve in the read snapshot so imports and restores apply without a Git scan.
func ResolveTrailerOwners(ctx context.Context, tx *sql.Tx, where string, args ...any) (string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT session_id FROM commit_trailers WHERE `+where, args...)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var identities []string
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			return "", err
		}
		identities = append(identities, value)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return "", err
	}
	return TrailerIdentityOwners(identities)
}

func TrailerIdentityOwners(identities []string) (string, error) {
	owners := make(map[string]string, len(identities))
	for _, value := range identities {
		agent, id, ok := strings.Cut(value, ":")
		def, known := parser.AgentByPrefix(strings.TrimPrefix(agent+":", "claude:"))
		if ok && known {
			owners[value] = def.IDPrefix + id
		}
	}
	encoded, err := json.Marshal(owners)
	return string(encoded), err
}

// Enumerate the trailer identities for this archive ID.
func SessionTrailerIdentities(id string) []string {
	identities := []string{"claude:" + id}
	if def, ok := parser.AgentByPrefix(id); ok && def.IDPrefix != "" {
		identities = append(identities, id)
	}
	return identities
}

// CommitLinkRow carries a prompt copied with its commit link for replica reads.
type CommitLinkRow struct {
	CommitLink
	TurnOrdinal *int
	TurnText    string
	Project     string
}

func SessionCommitLinkRows(ctx context.Context, q MessageRowsQuerier, owners, where string, args ...any) ([]CommitLinkRow, error) {
	args = append([]any{owners}, args...)
	rows, err := q.QueryContext(ctx, commitLinkSelect+where+" ORDER BY l.session_id,l.message_ordinal,julianday(l.committed_at),l.call_index,l.sha", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CommitLinkRow
	for rows.Next() {
		var r CommitLinkRow
		var ordinal sql.NullInt64
		var text sql.NullString
		if err := rows.Scan(&r.SessionID, &r.SHA, &r.Branch, &r.Subject, &r.Repository, &r.Origin, &r.MessageOrdinal, &r.CallIndex, &r.ToolUseID, &r.CommittedAt, &r.Source, &r.Missing, &r.Project, &ordinal, &text); err != nil {
			return nil, err
		}
		if ordinal.Valid {
			r.TurnOrdinal = new(int(ordinal.Int64))
			prompt, _ := parser.SplitUserImageLines(text.String)
			r.TurnText = textcut.PrefixBytes(prompt, 2000)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
