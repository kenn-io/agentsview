package db

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"path"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/google/shlex"
	"go.kenn.io/agentsview/internal/config"
	gitlog "go.kenn.io/agentsview/internal/db/git"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/shellquote"
	"go.kenn.io/agentsview/internal/signals"
	"go.kenn.io/agentsview/internal/stringutil"
)

const (
	MaxCommitSHAs                    = 200
	commitLinksBackfillKey           = "commit_links_backfill_v3"
	commitLinksFullSHAResolvePending = "commit_links_full_sha_resolve_pending"
	commitCommandToken               = `(?:"(?:\\[\s\S]|[^"\\])*"|'(?:[^']|'\\'')*'|[^\s;&|"']+)`
	commitGlobalOption               = `(?:-[cC]\s+` + commitCommandToken + `|--(?:git-dir|work-tree|namespace|config-env)(?:=|\s+)` + commitCommandToken + `|'--(?:git-dir|work-tree|namespace|config-env)=(?:[^']|'\\'')*'|-[pP]|--(?:no-pager|paginate|bare|no-replace-objects|literal-pathspecs|glob-pathspecs|noglob-pathspecs|icase-pathspecs|no-optional-locks|no-lazy-fetch|no-advice))`
)

var (
	ErrInvalidCommitSHA       = errors.New("commit SHA must contain 7 to 64 hexadecimal characters")
	ErrInvalidCommitOrigin    = errors.New("commit origin must be a valid Git remote URL or host/path")
	ErrCommitLinksUnavailable = errors.New("commit links are unavailable from this backend")
	commitSHARE               = regexp.MustCompile(`^[0-9a-f]{7,64}$`)
	commitSummaryRE           = regexp.MustCompile(`(?m)^\[(detached HEAD|[^\s\[\]~^:?*\\]+) (?:\(root-commit\) )?([0-9a-f]{7,64})\] ([^\r\n]*)\r?$`)
	commitInvocationRE        = regexp.MustCompile(`(?:^|[\s;&|(/]|\\[nrt]|(?:(?:cmd|command)["']?\s*:|(?:^|[\s/])(?:ba|da|z|k)?sh\s+(?:-\w+\s+)*-\w*c\s|\()\s*["'\x60])git\s+(?:` + commitGlobalOption + `\s+)*commit(?:$|[\s;&|)'"\x60\\])`)
	commitWindowsDriveRE      = regexp.MustCompile(`^[A-Za-z]:`)
	commitWorkdirRE           = regexp.MustCompile(`["']?(?:workdir|cwd)["']?\s*:\s*("(?:\\.|[^"\\])*"|'[^']*')`)
	commitCommandRE           = regexp.MustCompile(`["']?(?:cmd|command)["']?\s*:\s*("(?:\\.|[^"\\])*"|'(?:\\.|[^'\\])*'|\x60(?:\\.|[^\x60\\])*\x60)`)
	commitToolCallRE          = regexp.MustCompile(`\btools\.\w+\s*\(`)
	commitCDRE                = regexp.MustCompile(`(?:^|[;&|\n])\s*cd\s+("[^"]*"|'[^']*'|[^\s;&|]+)`)
	commitGlobalOptionRE      = regexp.MustCompile(commitGlobalOption)
	commitPollRE              = regexp.MustCompile(`\btools\.write_stdin\s*\(\s*\{[^{}]*["']?session_id["']?\s*:\s*([0-9]+)`)
	commitRunningRE           = regexp.MustCompile(`(?m)^Process running with session ID ([0-9]+)\r?$`)
	commitCellRE              = regexp.MustCompile(`(?m)^Script running with cell ID (\S+)\r?$`)
)

// CommitLinkReader is the optional archive capability used by HTTP and CLI reads.
type CommitLinkReader interface {
	SessionCommitLinks(context.Context, string) (*SessionCommitList, error)
	CommitSessionLinks(context.Context, []string, string) (*CommitSessionList, error)
}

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

// CommitLinkCandidate describes a transcript commit call whose full SHA or
// repository origin still needs local Git resolution.
type CommitLinkCandidate struct {
	SessionID      string
	Machine        string
	SHA            string
	Branch         string
	Subject        string
	Repository     string
	MessageOrdinal int
	CallIndex      int
	ToolUseID      string
	CommittedAt    string
}

type SessionCommitList struct {
	Commits []CommitLink `json:"commits"`
}
type CommitSessionMatch struct {
	SHA   string       `json:"sha"`
	Links []CommitLink `json:"links"`
}
type CommitSessionList struct {
	Commits []CommitSessionMatch `json:"commits"`
}

// commitRepository records the directory of the first git commit invocation.
func commitRepository(input, cwd string) string {
	resolve := func(base, dir string) string {
		if strings.HasPrefix(dir, "'") {
			if words, err := shlex.Split(dir); err == nil && len(words) == 1 {
				dir = words[0]
			}
		} else if len(dir) >= 2 && strings.HasPrefix(dir, `"`) && strings.HasSuffix(dir, `"`) {
			dir = dir[1 : len(dir)-1]
		}
		if path.IsAbs(dir) || strings.HasPrefix(dir, "~") || commitWindowsDriveRE.MatchString(dir) || strings.HasPrefix(dir, `\\`) {
			return dir
		}
		if path.IsAbs(base) && !strings.HasPrefix(base, "//") || !strings.ContainsAny(base+dir, `\`) && !commitWindowsDriveRE.MatchString(base) {
			return path.Join(base, dir)
		}
		// filepath follows the host OS; transcript paths can come from any OS.
		backslashes := strings.ContainsAny(base+dir, `\`)
		base = strings.ReplaceAll(base, `\`, "/")
		dir = strings.ReplaceAll(dir, `\`, "/")
		volume := ""
		if commitWindowsDriveRE.MatchString(base) {
			volume, base = base[:2], base[2:]
		} else if strings.HasPrefix(base, "//") {
			parts := strings.SplitN(base[2:], "/", 3)
			if len(parts) >= 2 {
				volume, base = "//"+parts[0]+"/"+parts[1], "/"
				if len(parts) == 3 {
					base += parts[2]
				}
			}
		}
		if path.IsAbs(dir) {
			base = ""
		}
		joined := volume + path.Join(base, dir)
		if backslashes {
			joined = strings.ReplaceAll(joined, "/", `\`)
		}
		return joined
	}
	var fields struct {
		Workdir string `json:"workdir"`
		Cwd     string `json:"cwd"`
	}
	_ = json.Unmarshal([]byte(input), &fields)
	dir := fields.Workdir
	if dir == "" {
		dir = fields.Cwd
	}
	if dir == "" && !jsontext.Value(input).IsValid() && len(commitToolCallRE.FindAllStringIndex(input, -1)) == 1 && commitCommandText(input) != "" {
		if match := commitWorkdirRE.FindStringSubmatch(commitCommandRE.ReplaceAllString(input, "")); match != nil {
			dir = match[1]
			if strings.HasPrefix(dir, "\"") {
				_ = json.Unmarshal([]byte(match[1]), &dir)
			}
		}
	}
	if dir != "" {
		cwd = resolve(cwd, dir)
	}
	shellWord := func(word string) string {
		if strings.HasPrefix(word, `"`) {
			return strings.ReplaceAll(word, `\"`, `"`)
		}
		return word
	}
	command := commitCommandText(input)
	if invocation := commitInvocationRE.FindStringIndex(command); invocation != nil {
		if matches := commitCDRE.FindAllStringSubmatch(command[:invocation[0]], -1); len(matches) > 0 {
			cwd = resolve(cwd, matches[len(matches)-1][1])
		}
	}
	for _, option := range commitGlobalOptionRE.FindAllString(commitInvocationRE.FindString(command), -1) {
		if strings.HasPrefix(option, "-C") {
			cwd = resolve(cwd, shellWord(strings.TrimSpace(option[2:])))
		}
	}
	return cwd
}

// commitArgv returns an argv command's shell text. A git argv that does not
// start with a commit invocation returns none, since later matches are argument text.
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
	// Argv words are never tilde-expanded, so a leading tilde names a relative path.
	for i, arg := range args {
		if strings.HasPrefix(arg, "~") {
			arg = "./" + arg
		}
		args[i] = shellquote.POSIX(arg)
	}
	command := strings.Join(args, " ")
	if match := commitInvocationRE.FindStringIndex(command); match != nil && match[0] != 0 {
		return "", true
	}
	return command, true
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
	commands := literalCommands(input)
	if len(commands) != 1 {
		return ""
	}
	return commands[0]
}

func literalCommands(input string) []string {
	var commands []string
	for _, match := range commitCommandRE.FindAllStringSubmatchIndex(input, -1) {
		after := strings.TrimLeft(input[match[1]:], " \t\r\n")
		literal := input[match[2]:match[3]]
		if len(after) == 0 || (after[0] != ',' && after[0] != '}') || strings.Contains(literal, "${") {
			continue
		}
		var decoded strings.Builder
		valid := true
		for rest := literal[1 : len(literal)-1]; rest != ""; {
			r, _, tail, err := strconv.UnquoteChar(rest, literal[0])
			if err != nil {
				valid = false
				break
			}
			decoded.WriteRune(r)
			rest = tail
		}
		if valid {
			commands = append(commands, decoded.String())
		}
	}
	return commands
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

// invokesGitCommit reports whether command runs git commit rather than quoting it as text.
func invokesGitCommit(command string) bool {
	return commitInvocationRE.MatchString(command)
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
		isCommand := invokesGitCommit(command) || pushCommandRE.MatchString(command)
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

func commitLinks(calls []commitCall, cwd string) []CommitLink {
	var links []CommitLink
	seen := map[string]bool{}
	type commitChunk struct {
		call  commitCall
		text  string
		order int
	}
	var chunks []commitChunk
	for _, output := range shellOutputs(calls) {
		if invokesGitCommit(commitCommandText(output.call.input)) {
			for i, chunk := range output.chunks {
				chunks = append(chunks, commitChunk{output.call, chunk, output.orders[i]})
			}
		}
	}
	slices.SortStableFunc(chunks, func(a, b commitChunk) int { return cmp.Compare(a.order, b.order) })
	for _, chunk := range chunks {
		for _, match := range commitSummaryRE.FindAllStringSubmatch(chunk.text, -1) {
			if seen[match[2]] {
				continue
			}
			seen[match[2]] = true
			link := chunk.call.CommitLink
			link.SHA, link.Branch, link.Subject = match[2], match[1], match[3]
			link.Repository = commitRepository(chunk.call.input, cwd)
			links = append(links, link)
		}
	}
	return links
}

func commitLinkCandidate(input, tool, category string) bool {
	return (category == "Bash" || tool == "wait") &&
		(invokesGitCommit(commitCommandText(input)) || pushCommandRE.MatchString(commitCommandText(input)) || len(commitPollIDs(input, tool)) > 0)
}

func bumpIncrementalTranscriptRevisionTx(ctx context.Context, tx transactionQueries, sessionID string, msgs []Message, update IncrementalSessionUpdate, usageOnly bool) error {
	// Replacements can remove evidence. Appends only affect links through
	// commit commands and polls, including late results for existing calls.
	refresh := update.ReplaceFromOrdinal != nil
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
	for chunk := range slices.Chunk(ids, maxSQLVars-1) {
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
		if err := refreshSessionCommitLinksTx(tx, sessionID); err != nil {
			return err
		}
	}
	if !usageOnly {
		if update.ReplaceFromOrdinal != nil {
			if err := refreshSessionPromptPRLinksTx(ctx, tx, sessionID); err != nil {
				return err
			}
		} else if err := appendSessionPromptPRLinksTx(ctx, tx, sessionID, msgs); err != nil {
			return err
		}
	}
	return refreshIncrementalImageTextOccurrencesTx(tx, sessionID, msgs, ids)
}

// IsFullCommitSHA reports whether sha is a full lowercase hexadecimal
// Git commit object ID (40 chars for SHA-1 or 64 chars for SHA-256).
func IsFullCommitSHA(sha string) bool {
	if len(sha) != 40 && len(sha) != 64 {
		return false
	}
	for i := range len(sha) {
		c := sha[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// NormalizeCommitOrigin validates and normalizes a repository origin filter or
// stored remote URL into the canonical host/path identity used across archives.
// An empty string returns "", nil.
func NormalizeCommitOrigin(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}
	if normalized, ok := export.NormalizeGitRemote(raw); ok {
		return normalized, nil
	}
	// Accept an already-normalized host/path identity such as
	// "github.com/owner/repo" without requiring a URL scheme.
	if !strings.Contains(raw, "://") && !strings.Contains(raw, ":") &&
		!strings.HasPrefix(raw, "/") && !strings.HasPrefix(raw, `\`) {
		host, repoPath, ok := strings.Cut(raw, "/")
		if ok && repoPath != "" && (strings.Contains(host, ".") || strings.EqualFold(host, "localhost")) {
			if normalized, ok := export.NormalizeGitRemote("https://" + raw); ok {
				return normalized, nil
			}
		}
	}
	return "", ErrInvalidCommitOrigin
}

type existingCommitLink struct {
	sha            string
	subject        string
	repository     string
	origin         string
	messageOrdinal int
	callIndex      int
	toolUseID      string
}

type sessionTrailerRow struct {
	sha     string
	subject string
	origin  string
}

func loadSessionCommitCallsTx(tx transactionQueries, sessionID string) (calls []commitCall, cwd, machine string, err error) {
	load := func(filter string, args ...any) error {
		rows, err := tx.Query(`SELECT m.ordinal, COALESCE(t.call_index,0), COALESCE(t.tool_use_id,''),
 COALESCE(m.timestamp,''), t.input_json, `+ToolCallResultContentSQL("t", "m.ordinal")+`, s.cwd, s.machine, t.tool_name
 FROM tool_calls t JOIN messages m ON m.id=t.message_id JOIN sessions s ON s.id=t.session_id
 WHERE t.session_id=? AND (t.category='Bash' OR t.tool_name='wait') AND t.input_json IS NOT NULL AND (`+filter+`)
 ORDER BY m.ordinal,t.call_index`, append([]any{sessionID}, args...)...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var call commitCall
			if err := rows.Scan(&call.MessageOrdinal, &call.CallIndex, &call.ToolUseID, &call.CommittedAt, &call.input, &call.result, &cwd, &machine, &call.toolName); err != nil {
				return err
			}
			calls = append(calls, call)
		}
		return rows.Err()
	}
	rows, err := tx.Query(`SELECT id, input_json FROM tool_calls
 WHERE session_id=? AND (category='Bash' OR tool_name='wait')
 AND input_json LIKE '%git%' AND (input_json LIKE '%push%' OR input_json LIKE '%commit%')`, sessionID)
	if err != nil {
		return nil, "", "", err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id, input string
		if err := rows.Scan(&id, &input); err != nil {
			return nil, "", "", err
		}
		if invokesGitCommit(commitCommandText(input)) || pushCommandRE.MatchString(commitCommandText(input)) {
			ids = append(ids, id)
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, "", "", err
	}
	for chunk := range slices.Chunk(ids, maxSQLVars-1) {
		placeholders, args := InPlaceholders(chunk)
		if err := load(`t.id IN `+placeholders, args...); err != nil {
			return nil, "", "", err
		}
	}
	if len(calls) == 0 {
		return nil, "", "", nil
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
			return nil, "", "", err
		}
		defer rows.Close()
		var pollIDs []string
		for rows.Next() {
			var id, input, tool string
			if err := rows.Scan(&id, &input, &tool); err != nil {
				return nil, "", "", err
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
			return nil, "", "", err
		}
		for chunk := range slices.Chunk(pollIDs, maxSQLVars-1) {
			placeholders, args := InPlaceholders(chunk)
			if err := load(`t.id IN `+placeholders, args...); err != nil {
				return nil, "", "", err
			}
		}
	}
	slices.SortFunc(calls, func(a, b commitCall) int {
		if order := cmp.Compare(a.MessageOrdinal, b.MessageOrdinal); order != 0 {
			return order
		}
		return cmp.Compare(a.CallIndex, b.CallIndex)
	})
	return calls, cwd, machine, nil
}

func loadExistingFullCommitLinksTx(tx transactionQueries, sessionID string) ([]existingCommitLink, error) {
	rows, err := tx.Query(`SELECT sha, subject, repository, origin, message_ordinal, call_index, tool_use_id
 FROM commit_links WHERE session_id=? AND length(sha) IN (40,64)`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []existingCommitLink
	for rows.Next() {
		var e existingCommitLink
		if err := rows.Scan(&e.sha, &e.subject, &e.repository, &e.origin, &e.messageOrdinal, &e.callIndex, &e.toolUseID); err != nil {
			return nil, err
		}
		if IsFullCommitSHA(e.sha) {
			out = append(out, e)
		}
	}
	return out, rows.Err()
}

func loadSessionTrailersTx(tx transactionQueries, sessionID string) ([]sessionTrailerRow, error) {
	identities, err := json.Marshal(sessionTrailerIdentities(sessionID))
	if err != nil {
		return nil, err
	}
	rows, err := tx.Query(`SELECT sha, subject, origin FROM commit_trailers
 WHERE session_id IN (SELECT value FROM json_each(?)) AND length(sha) IN (40,64)`, string(identities))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []sessionTrailerRow
	for rows.Next() {
		var r sessionTrailerRow
		if err := rows.Scan(&r.sha, &r.subject, &r.origin); err != nil {
			return nil, err
		}
		if IsFullCommitSHA(r.sha) {
			out = append(out, r)
		}
	}
	return out, rows.Err()
}

func matchExistingFullCommit(l CommitLink, existing []existingCommitLink) (existingCommitLink, bool) {
	for _, e := range existing {
		if strings.HasPrefix(e.sha, l.SHA) &&
			e.messageOrdinal == l.MessageOrdinal &&
			e.callIndex == l.CallIndex &&
			e.toolUseID == l.ToolUseID &&
			gitlog.CommitSubjectMatches(e.subject, l.Subject) {
			return e, true
		}
	}
	// If ordinals shifted on reparse, reuse an unambiguous prefix+subject match.
	var matched existingCommitLink
	count := 0
	for _, e := range existing {
		if strings.HasPrefix(e.sha, l.SHA) && gitlog.CommitSubjectMatches(e.subject, l.Subject) {
			if count == 0 || e.sha != matched.sha {
				matched = e
				count++
			}
		}
	}
	return matched, count == 1
}

func matchTrailerFullCommit(l CommitLink, trailers []sessionTrailerRow) (sessionTrailerRow, bool) {
	bySHA := make(map[string]sessionTrailerRow)
	for _, t := range trailers {
		if !strings.HasPrefix(t.sha, l.SHA) {
			continue
		}
		if t.subject != "" && l.Subject != "" && !gitlog.CommitSubjectMatches(t.subject, l.Subject) {
			continue
		}
		prev, exists := bySHA[t.sha]
		if !exists || (prev.origin == "" && t.origin != "") {
			bySHA[t.sha] = t
		}
	}
	if len(bySHA) != 1 {
		return sessionTrailerRow{}, false
	}
	for _, t := range bySHA {
		return t, true
	}
	return sessionTrailerRow{}, false
}

func resolveExtractedCommitLinks(extracted []CommitLink, existing []existingCommitLink, trailers []sessionTrailerRow) []CommitLink {
	if len(extracted) == 0 {
		return nil
	}
	resolved := make([]CommitLink, 0, len(extracted))
	seen := make(map[string]bool, len(extracted))
	for _, l := range extracted {
		l.SHA = strings.ToLower(l.SHA)
		if IsFullCommitSHA(l.SHA) {
			for _, e := range existing {
				if e.sha == l.SHA && e.origin != "" {
					l.Origin = e.origin
					break
				}
			}
			if l.Origin == "" {
				for _, t := range trailers {
					if t.sha == l.SHA && t.origin != "" {
						l.Origin = t.origin
						break
					}
				}
			}
		} else if e, ok := matchExistingFullCommit(l, existing); ok {
			l.SHA = e.sha
			l.Origin = e.origin
			if l.Origin == "" {
				for _, t := range trailers {
					if t.sha == l.SHA && t.origin != "" {
						l.Origin = t.origin
						break
					}
				}
			}
		} else if t, ok := matchTrailerFullCommit(l, trailers); ok {
			l.SHA = t.sha
			l.Origin = t.origin
		}
		if !IsFullCommitSHA(l.SHA) || seen[l.SHA] {
			continue
		}
		seen[l.SHA] = true
		resolved = append(resolved, l)
	}
	return resolved
}

func refreshSessionCommitLinksTx(tx transactionQueries, sessionID string) error {
	calls, cwd, _, err := loadSessionCommitCallsTx(tx, sessionID)
	if err != nil {
		return err
	}
	if len(calls) == 0 {
		if err := refreshSessionBranchPushesTx(tx, sessionID, nil); err != nil {
			return err
		}
		var stored bool
		if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM commit_links WHERE session_id=?)`, sessionID).Scan(&stored); err != nil {
			return err
		}
		if !stored {
			return nil
		}
	}
	if err := refreshSessionBranchPushesTx(tx, sessionID, calls); err != nil {
		return err
	}
	extracted := commitLinks(calls, cwd)
	var existing []existingCommitLink
	var trailers []sessionTrailerRow
	if len(extracted) > 0 {
		existing, err = loadExistingFullCommitLinksTx(tx, sessionID)
		if err != nil {
			return err
		}
		trailers, err = loadSessionTrailersTx(tx, sessionID)
		if err != nil {
			return err
		}
	}
	resolved := resolveExtractedCommitLinks(extracted, existing, trailers)
	if _, err := tx.Exec(`DELETE FROM commit_links WHERE session_id=?`, sessionID); err != nil {
		return err
	}
	for _, l := range resolved {
		if _, err := tx.Exec(`INSERT OR IGNORE INTO commit_links (session_id,sha,branch,subject,repository,origin,message_ordinal,call_index,tool_use_id,committed_at,project) SELECT ?,?,?,?,?,?,?,?,?,?,project FROM sessions WHERE id=?`, sessionID, l.SHA, l.Branch, l.Subject, l.Repository, l.Origin, l.MessageOrdinal, l.CallIndex, l.ToolUseID, l.CommittedAt, sessionID); err != nil {
			return err
		}
	}
	return nil
}

// TranscriptCommitLinkCandidates returns transcript commit calls that either
// still need short-prefix resolution to a full commit ID or lack a repository
// origin. A nil sessionIDs scans every session with commit tool calls.
func (d *DB) TranscriptCommitLinkCandidates(ctx context.Context, sessionIDs []string) ([]CommitLinkCandidate, error) {
	if d.ArchiveContent() != config.ArchiveContentFull {
		return nil, nil
	}
	tx, err := d.getReader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	q := contextTransaction{ctx: ctx, tx: tx}

	var candidateIDs []string
	if sessionIDs == nil {
		rows, err := tx.QueryContext(ctx, `SELECT DISTINCT t.session_id FROM tool_calls t JOIN sessions s ON s.id=t.session_id WHERE t.category='Bash' AND t.input_json LIKE '%commit%'`)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return nil, err
			}
			candidateIDs = append(candidateIDs, id)
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		rows.Close()
	} else {
		seen := make(map[string]struct{}, len(sessionIDs))
		for chunk := range slices.Chunk(sessionIDs, maxSQLVars) {
			placeholders, args := InPlaceholders(chunk)
			if err := func() error {
				rows, err := tx.QueryContext(ctx, `SELECT DISTINCT t.session_id FROM tool_calls t JOIN sessions s ON s.id=t.session_id WHERE t.session_id IN `+placeholders+` AND t.category='Bash' AND t.input_json LIKE '%commit%'`, args...)
				if err != nil {
					return err
				}
				defer rows.Close()
				for rows.Next() {
					var id string
					if err := rows.Scan(&id); err != nil {
						return err
					}
					if _, ok := seen[id]; !ok {
						seen[id] = struct{}{}
						candidateIDs = append(candidateIDs, id)
					}
				}
				return rows.Err()
			}(); err != nil {
				return nil, err
			}
		}
	}

	var out []CommitLinkCandidate
	for _, id := range candidateIDs {
		calls, cwd, machine, err := loadSessionCommitCallsTx(q, id)
		if err != nil {
			return nil, err
		}
		extracted := commitLinks(calls, cwd)
		if len(extracted) == 0 {
			continue
		}
		existing, err := loadExistingFullCommitLinksTx(q, id)
		if err != nil {
			return nil, err
		}
		for _, l := range extracted {
			l.SHA = strings.ToLower(l.SHA)
			if IsFullCommitSHA(l.SHA) {
				if l.Repository == "" {
					continue
				}
				hasOrigin := false
				for _, e := range existing {
					if e.sha == l.SHA && e.origin != "" {
						hasOrigin = true
						break
					}
				}
				if hasOrigin {
					continue
				}
				out = append(out, CommitLinkCandidate{
					SessionID:      id,
					Machine:        machine,
					SHA:            l.SHA,
					Branch:         l.Branch,
					Subject:        l.Subject,
					Repository:     l.Repository,
					MessageOrdinal: l.MessageOrdinal,
					CallIndex:      l.CallIndex,
					ToolUseID:      l.ToolUseID,
					CommittedAt:    l.CommittedAt,
				})
				continue
			}
			if e, ok := matchExistingFullCommit(l, existing); ok {
				if e.origin != "" || l.Repository == "" {
					continue
				}
				out = append(out, CommitLinkCandidate{
					SessionID:      id,
					Machine:        machine,
					SHA:            e.sha,
					Branch:         l.Branch,
					Subject:        l.Subject,
					Repository:     l.Repository,
					MessageOrdinal: l.MessageOrdinal,
					CallIndex:      l.CallIndex,
					ToolUseID:      l.ToolUseID,
					CommittedAt:    l.CommittedAt,
				})
				continue
			}
			out = append(out, CommitLinkCandidate{
				SessionID:      id,
				Machine:        machine,
				SHA:            l.SHA,
				Branch:         l.Branch,
				Subject:        l.Subject,
				Repository:     l.Repository,
				MessageOrdinal: l.MessageOrdinal,
				CallIndex:      l.CallIndex,
				ToolUseID:      l.ToolUseID,
				CommittedAt:    l.CommittedAt,
			})
		}
	}
	return out, tx.Commit()
}

// StoreResolvedCommitLinks inserts or updates transcript commit links that have
// been resolved to full 40- or 64-character commit IDs. Non-full SHAs are ignored.
func (d *DB) StoreResolvedCommitLinks(ctx context.Context, links []CommitLink) (int, error) {
	if d.ArchiveContent() != config.ArchiveContentFull || len(links) == 0 {
		return 0, nil
	}
	var stored int
	err := d.Update(ctx, func(tx *sql.Tx) error {
		changedSessions := make(map[string]struct{})
		for _, l := range links {
			sha := strings.ToLower(strings.TrimSpace(l.SHA))
			if !IsFullCommitSHA(sha) || l.SessionID == "" {
				continue
			}
			origin := ""
			if norm, err := NormalizeCommitOrigin(l.Origin); err == nil {
				origin = norm
			}
			result, err := tx.ExecContext(ctx, `INSERT INTO commit_links
 (session_id,sha,branch,subject,repository,origin,message_ordinal,call_index,tool_use_id,committed_at,project)
 SELECT ?,?,?,?,?,?,?,?,?,?,project FROM sessions WHERE id=?
 ON CONFLICT(session_id,sha) DO UPDATE SET
  origin=COALESCE(NULLIF(commit_links.origin,''),excluded.origin),
  branch=COALESCE(NULLIF(commit_links.branch,''),excluded.branch),
  repository=COALESCE(NULLIF(commit_links.repository,''),excluded.repository)
 WHERE (commit_links.origin='' AND excluded.origin<>'')
  OR (commit_links.branch='' AND excluded.branch<>'')
  OR (commit_links.repository='' AND excluded.repository<>'')`,
				l.SessionID, sha, l.Branch, l.Subject, l.Repository, origin,
				l.MessageOrdinal, l.CallIndex, l.ToolUseID, l.CommittedAt, l.SessionID,
			)
			if err != nil {
				return err
			}
			n, err := result.RowsAffected()
			if err != nil {
				return err
			}
			if n > 0 {
				stored += int(n)
				changedSessions[l.SessionID] = struct{}{}
			}
		}
		if len(changedSessions) == 0 {
			return nil
		}
		ids := make([]string, 0, len(changedSessions))
		for id := range changedSessions {
			ids = append(ids, id)
		}
		encoded, err := json.Marshal(ids)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE sessions SET local_modified_at=strftime('%Y-%m-%dT%H:%M:%fZ','now') WHERE id IN (SELECT value FROM json_each(?))`, string(encoded))
		return err
	})
	if err != nil {
		return 0, err
	}
	return stored, nil
}

// CommitLinksFullSHAResolvePending reports whether a one-time full-SHA
// transcript resolution backfill is waiting for sync to run against local repos.
func (d *DB) CommitLinksFullSHAResolvePending(ctx context.Context) (bool, error) {
	var pending int
	err := d.getReader().QueryRowContext(ctx, `SELECT count(*) FROM stats WHERE key=? AND value!=0`, commitLinksFullSHAResolvePending).Scan(&pending)
	if err != nil {
		return false, err
	}
	return pending != 0, nil
}

// ClearCommitLinksFullSHAResolvePending clears the pending full-SHA transcript
// resolution backfill marker.
func (d *DB) ClearCommitLinksFullSHAResolvePending(ctx context.Context) error {
	return d.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM stats WHERE key=?`, commitLinksFullSHAResolvePending)
		return err
	})
}

// restoreResolvedCommitLinksTx preserves full-SHA transcript commit links from
// old_db across full archive rebuilds when the reparsed transcript still holds
// the matching commit call (so resolved links survive checkout removal).
func restoreResolvedCommitLinksTx(ctx context.Context, tx *sql.Tx, fullContent bool) error {
	if !fullContent || !oldDBHasTable(ctx, tx, "commit_links") {
		return nil
	}
	originExpr := "''"
	if oldDBHasColumn(ctx, tx, "commit_links", "origin") {
		originExpr = "o.origin"
	}
	rows, err := tx.QueryContext(ctx, `SELECT COALESCE(mapped.target_id,o.session_id) AS target_id,
 o.sha,o.subject,o.repository,`+originExpr+`,o.message_ordinal,o.call_index,o.tool_use_id
 FROM old_db.commit_links o
 LEFT JOIN _codex_page_metadata mapped ON mapped.source_id=o.session_id
  AND NOT EXISTS (SELECT 1 FROM main.sessions WHERE id=o.session_id)
 WHERE length(o.sha) IN (40,64)
  AND EXISTS (SELECT 1 FROM main.sessions s WHERE s.id=COALESCE(mapped.target_id,o.session_id))
  AND NOT EXISTS (SELECT 1 FROM main.commit_links c WHERE c.session_id=COALESCE(mapped.target_id,o.session_id) AND c.sha=o.sha)`)
	if err != nil {
		return fmt.Errorf("reading old resolved commit links: %w", err)
	}
	defer rows.Close()
	bySession := make(map[string][]existingCommitLink)
	for rows.Next() {
		var targetID string
		var e existingCommitLink
		if err := rows.Scan(&targetID, &e.sha, &e.subject, &e.repository, &e.origin, &e.messageOrdinal, &e.callIndex, &e.toolUseID); err != nil {
			return err
		}
		if IsFullCommitSHA(e.sha) {
			bySession[targetID] = append(bySession[targetID], e)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if len(bySession) == 0 {
		return nil
	}
	q := contextTransaction{ctx: ctx, tx: tx}
	for sessionID, oldLinks := range bySession {
		calls, cwd, _, err := loadSessionCommitCallsTx(q, sessionID)
		if err != nil {
			return err
		}
		extracted := commitLinks(calls, cwd)
		if len(extracted) == 0 {
			continue
		}
		existing, err := loadExistingFullCommitLinksTx(q, sessionID)
		if err != nil {
			return err
		}
		trailers, err := loadSessionTrailersTx(q, sessionID)
		if err != nil {
			return err
		}
		existing = append(existing, oldLinks...)
		resolved := resolveExtractedCommitLinks(extracted, existing, trailers)
		for _, l := range resolved {
			if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO main.commit_links
 (session_id,sha,branch,subject,repository,origin,message_ordinal,call_index,tool_use_id,committed_at,project)
 SELECT ?,?,?,?,?,?,?,?,?,?,project FROM main.sessions WHERE id=?`,
				sessionID, l.SHA, l.Branch, l.Subject, l.Repository, l.Origin,
				l.MessageOrdinal, l.CallIndex, l.ToolUseID, l.CommittedAt, sessionID,
			); err != nil {
				return fmt.Errorf("restoring resolved commit link: %w", err)
			}
		}
	}
	return nil
}

func (d *DB) backfillCommitLinksLocked(ctx context.Context, w *writerHandle) error {
	tx, err := w.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var done int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM stats WHERE key=? AND value!=0`, commitLinksBackfillKey).Scan(&done); err != nil {
		return err
	}
	if done != 0 {
		return nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT session_id FROM tool_calls WHERE category='Bash' AND input_json LIKE '%commit%'`)
	if err != nil {
		return err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return err
		}
		ids = append(ids, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	hadShortSHA := make(map[string]bool)
	shortBefore, err := tx.QueryContext(ctx, `SELECT DISTINCT session_id FROM commit_links WHERE length(sha) NOT IN (40,64) OR sha GLOB '*[^0-9a-f]*'`)
	if err != nil {
		return err
	}
	defer shortBefore.Close()
	for shortBefore.Next() {
		var id string
		if err := shortBefore.Scan(&id); err != nil {
			return err
		}
		hadShortSHA[id] = true
	}
	if err := shortBefore.Err(); err != nil {
		return err
	}
	shortBefore.Close()
	for _, id := range ids {
		before, err := sessionCommitLinkRows(ctx, tx, "{}", "l.session_id=?", id)
		if err != nil {
			return err
		}
		if err := refreshSessionCommitLinksTx(tx, id); err != nil {
			return fmt.Errorf("backfilling commit links: %w", err)
		}
		after, err := sessionCommitLinkRows(ctx, tx, "{}", "l.session_id=?", id)
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(before, after) || hadShortSHA[id] {
			if _, err := tx.ExecContext(ctx, `UPDATE sessions SET local_modified_at=strftime('%Y-%m-%dT%H:%M:%fZ','now') WHERE id=?`, id); err != nil {
				return err
			}
		}
	}
	// Remove any remaining short-prefix rows (e.g. from deleted sessions or
	// earlier archives) that could not be resolved to a full commit ID.
	shortRows, err := tx.QueryContext(ctx, `SELECT DISTINCT session_id FROM commit_links WHERE length(sha) NOT IN (40,64) OR sha GLOB '*[^0-9a-f]*'`)
	if err != nil {
		return err
	}
	defer shortRows.Close()
	var shortSessions []string
	for shortRows.Next() {
		var id string
		if err := shortRows.Scan(&id); err != nil {
			return err
		}
		shortSessions = append(shortSessions, id)
	}
	if err := shortRows.Err(); err != nil {
		return err
	}
	shortRows.Close()
	if len(shortSessions) > 0 {
		if _, err := tx.ExecContext(ctx, `DELETE FROM commit_links WHERE length(sha) NOT IN (40,64) OR sha GLOB '*[^0-9a-f]*'`); err != nil {
			return err
		}
		encoded, err := json.Marshal(shortSessions)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET local_modified_at=strftime('%Y-%m-%dT%H:%M:%fZ','now') WHERE id IN (SELECT value FROM json_each(?))`, string(encoded)); err != nil {
			return err
		}
	}
	if len(ids) > 0 {
		if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO stats(key,value) VALUES (?,1)`, commitLinksFullSHAResolvePending); err != nil {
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
	if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO stats(key,value) VALUES (?,1)`, commitLinksBackfillKey); err != nil {
		return err
	}
	if version, _, err := readUserVersion(ctx, tx); err != nil || version < codexThreadIdentityDataVersion || version >= 170 {
		return err
	}
	return advanceDataVersion(ctx, tx, 170)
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
 SELECT c.session_id,c.sha,c.branch,c.subject,c.repository,
 COALESCE(NULLIF(c.origin,''),(SELECT MAX(t.origin) FROM resolved_trailers t WHERE t.owner_id=c.session_id AND t.sha=c.sha),'') AS origin,
 c.message_ordinal,c.call_index,c.tool_use_id,c.committed_at,c.project,'transcript' AS source
 FROM commit_links c WHERE length(c.sha) IN (40,64)
 UNION ALL
 SELECT t.owner_id,t.sha,t.branch,t.subject,t.repository,t.origin,
 COALESCE((SELECT m.ordinal FROM messages m WHERE m.session_id=t.owner_id
 AND julianday(m.timestamp)<=julianday(t.committed_at)
 AND julianday(m.timestamp)>=julianday(t.committed_at,'-5 minutes') ORDER BY m.ordinal DESC LIMIT 1),-1),
 -1,'',t.committed_at,t.project,'trailer' FROM resolved_trailers t
 WHERE t.owner_rank=1 AND length(t.sha) IN (40,64) AND NOT EXISTS(SELECT 1 FROM commit_links c WHERE c.session_id=t.owner_id AND c.sha=t.sha)
 ) l LEFT JOIN sessions s ON s.id=l.session_id
 LEFT JOIN messages turn ON turn.session_id=s.id AND turn.ordinal=(
 SELECT m.ordinal FROM messages m WHERE m.session_id=s.id AND m.ordinal<=l.message_ordinal
 AND (l.source='transcript' OR julianday(m.timestamp)<=julianday(l.committed_at)) AND ` + commitUserPrompt + `
 AND ` + SystemPrefixSQL("m.content", "m.role") + `
 ORDER BY m.ordinal DESC LIMIT 1)
 WHERE (s.id IS NOT NULL OR EXISTS(SELECT 1 FROM excluded_sessions e WHERE e.id=l.session_id))
 -- Trailers first stored after session deletion stay hidden because no project survives to scope them.
 AND (s.id IS NOT NULL OR l.source<>'trailer' OR l.project<>'') AND `

// StoreTrailerCommitLinks adds or updates one repository's trailer evidence.
// Existing evidence is retained; an empty result leaves it unchanged.
// The stored session_id is the trailer's agent:ID, independent of archive owners.
// It returns the number of inserted or changed trailer rows.
func (d *DB) StoreTrailerCommitLinks(ctx context.Context, repo, origin string, commits []gitlog.TrailerCommit) (int, error) {
	normOrigin := ""
	if normalized, err := NormalizeCommitOrigin(origin); err == nil {
		normOrigin = normalized
	}
	var stored int
	err := d.Update(ctx, func(tx *sql.Tx) error {
		changed := map[string]bool{}
		if d.ArchiveContent().UsageOnly() {
			commits = nil
		}
		for _, c := range commits {
			sha := strings.ToLower(strings.TrimSpace(c.SHA))
			if !IsFullCommitSHA(sha) {
				continue
			}
			for _, value := range c.Sessions {
				agent, _, ok := strings.Cut(value, ":")
				_, known := parser.AgentByPrefix(strings.TrimPrefix(agent+":", "claude:"))
				if !ok || !known {
					continue
				}
				result, err := tx.ExecContext(ctx, `INSERT INTO commit_trailers(session_id,sha,branch,subject,repository,origin,committed_at) VALUES(?,?,?,?,?,?,?)
 ON CONFLICT(session_id,sha) DO UPDATE SET branch=COALESCE(NULLIF(commit_trailers.branch,''),excluded.branch),subject=excluded.subject,repository=COALESCE(NULLIF(commit_trailers.repository,''),excluded.repository),origin=COALESCE(NULLIF(commit_trailers.origin,''),excluded.origin),committed_at=excluded.committed_at
 WHERE (commit_trailers.branch='' AND excluded.branch<>'') OR commit_trailers.subject<>excluded.subject OR (commit_trailers.repository='' AND excluded.repository<>'') OR (commit_trailers.origin='' AND excluded.origin<>'') OR commit_trailers.committed_at<>excluded.committed_at`, value, sha, c.Branch, c.Subject, repo, normOrigin, c.CommittedAt)
				if err != nil {
					return err
				}
				n, err := result.RowsAffected()
				if err != nil {
					return err
				}
				if n > 0 {
					stored += int(n)
					changed[value] = true
				}
			}
		}
		if len(changed) == 0 {
			return nil
		}
		identities := make([]string, 0, len(changed))
		for id := range changed {
			identities = append(identities, id)
		}
		owners, err := trailerIdentityOwners(identities)
		if err != nil {
			return err
		}
		// Promote any transcript commit calls for the affected sessions that
		// match the new full-SHA trailer rows, and backfill missing origins.
		if d.ArchiveContent() == config.ArchiveContentFull {
			ownerRows, err := tx.QueryContext(ctx, `SELECT DISTINCT s.id FROM sessions s
 WHERE s.id IN (SELECT value FROM json_each(?))
 AND EXISTS (SELECT 1 FROM tool_calls t WHERE t.session_id=s.id AND t.category='Bash' AND t.input_json LIKE '%commit%')`, owners)
			if err != nil {
				return err
			}
			defer ownerRows.Close()
			var ownerIDs []string
			for ownerRows.Next() {
				var id string
				if err := ownerRows.Scan(&id); err != nil {
					return err
				}
				ownerIDs = append(ownerIDs, id)
			}
			if err := ownerRows.Err(); err != nil {
				return err
			}
			ownerRows.Close()
			q := contextTransaction{ctx: ctx, tx: tx}
			for _, id := range ownerIDs {
				if err := refreshSessionCommitLinksTx(q, id); err != nil {
					return err
				}
			}
		}
		// Trailer changes can arrive without a transcript write. Advance the same
		// session cursor that makes transcript changes eligible for mirror pushes.
		_, err = tx.ExecContext(ctx, `UPDATE sessions SET local_modified_at=strftime('%Y-%m-%dT%H:%M:%fZ','now') WHERE id IN (SELECT value FROM json_each(?))`, owners)
		return err
	})
	if err != nil {
		return 0, err
	}
	return stored, nil
}

type TrailerRepository struct{ Machine, Cwd string }

// Preserve the resolved owner's current project before its session is purged.
func retainTrailerProjectsTx(ctx context.Context, tx *sql.Tx, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	var identities []string
	for _, id := range ids {
		identities = append(identities, sessionTrailerIdentities(id)...)
	}
	owners, err := trailerIdentityOwners(identities)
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

func (d *DB) TrailerRepositories(ctx context.Context) ([]TrailerRepository, error) {
	rows, err := d.getReader().QueryContext(ctx, `SELECT DISTINCT machine,cwd FROM sessions WHERE cwd<>''`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var repos []TrailerRepository
	for rows.Next() {
		var r TrailerRepository
		if err := rows.Scan(&r.Machine, &r.Cwd); err != nil {
			return nil, err
		}
		repos = append(repos, r)
	}
	return repos, rows.Err()
}

func readCommitLinks(ctx context.Context, tx *sql.Tx, owners, where string, args ...any) ([]CommitLink, error) {
	rows, err := sessionCommitLinkRows(ctx, tx, owners, where, args...)
	if err != nil {
		return nil, err
	}
	links := make([]CommitLink, 0, len(rows))
	for _, r := range rows {
		l := r.CommitLink
		if !l.Missing && r.TurnOrdinal != nil {
			l.Turn = &CommitTurn{Heuristic: l.Source == "trailer", Ordinal: *r.TurnOrdinal, Text: r.TurnText}
		}
		links = append(links, l)
	}
	return links, nil
}

// Resolve in the read snapshot so imports and restores apply without a Git scan.
func resolveTrailerOwners(ctx context.Context, tx *sql.Tx, where string, args ...any) (string, error) {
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
	return trailerIdentityOwners(identities)
}

func trailerIdentityOwners(identities []string) (string, error) {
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
func sessionTrailerIdentities(id string) []string {
	identities := []string{"claude:" + id}
	if def, ok := parser.AgentByPrefix(id); ok && def.IDPrefix != "" {
		identities = append(identities, id)
	}
	return identities
}

func (d *DB) SessionCommitLinks(ctx context.Context, id string) (*SessionCommitList, error) {
	tx, err := d.getReader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	identities, err := json.Marshal(sessionTrailerIdentities(id))
	if err != nil {
		return nil, err
	}
	owners, err := resolveTrailerOwners(ctx, tx, `session_id IN (SELECT value FROM json_each(?))`, string(identities))
	if err != nil {
		return nil, err
	}
	links, err := readCommitLinks(ctx, tx, owners, "l.session_id=?", id)
	if err != nil {
		return nil, err
	}
	return &SessionCommitList{Commits: links}, tx.Commit()
}

func (d *DB) CommitSessionLinks(ctx context.Context, shas []string, origin string) (*CommitSessionList, error) {
	queries, err := NormalizeCommitSHAs(shas)
	if err != nil {
		return nil, err
	}
	normOrigin, err := NormalizeCommitOrigin(origin)
	if err != nil {
		return nil, err
	}
	tx, err := d.getReader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	out := &CommitSessionList{Commits: make([]CommitSessionMatch, 0, len(shas))}
	for _, q := range queries {
		var shaFilter string
		var args []any
		if IsFullCommitSHA(q) {
			shaFilter = `sha=?`
			args = []any{q}
		} else {
			shaFilter = `(sha>=? AND sha<? AND length(sha) IN (40,64))`
			args = []any{q, q + "g"}
		}
		owners, err := resolveTrailerOwners(ctx, tx, shaFilter, args...)
		if err != nil {
			return nil, err
		}
		where := strings.ReplaceAll(shaFilter, "sha", "l.sha")
		queryArgs := append([]any(nil), args...)
		if normOrigin != "" {
			where += ` AND l.origin=?`
			queryArgs = append(queryArgs, normOrigin)
		}
		links, err := readCommitLinks(ctx, tx, owners, where, queryArgs...)
		if err != nil {
			return nil, err
		}
		MarkCommitAmbiguity(links)
		out.Commits = append(out.Commits, CommitSessionMatch{SHA: q, Links: links})
	}
	return out, tx.Commit()
}

// NormalizeCommitSHAs validates and lowercases lookup queries.
func NormalizeCommitSHAs(shas []string) ([]string, error) {
	if len(shas) > MaxCommitSHAs {
		return nil, fmt.Errorf("provide at most %d commit SHAs: %w", MaxCommitSHAs, ErrInvalidCommitSHA)
	}
	queries := make([]string, len(shas))
	for i, sha := range shas {
		queries[i] = strings.ToLower(sha)
		if !commitSHARE.MatchString(queries[i]) {
			return nil, ErrInvalidCommitSHA
		}
	}
	return queries, nil
}

// MarkCommitAmbiguity marks matches that cannot describe a single commit.
func MarkCommitAmbiguity(links []CommitLink) {
	if len(links) <= 1 {
		return
	}
	first := links[0].SHA
	ambiguous := false
	for _, link := range links[1:] {
		if link.SHA != first {
			ambiguous = true
			break
		}
	}
	for i := range links {
		links[i].Ambiguous = ambiguous
	}
}

// CommitLinkRow carries a prompt copied with its commit link for replica reads.
type CommitLinkRow struct {
	CommitLink
	TurnOrdinal *int
	TurnText    string
	Project     string
}

func (d *DB) SessionCommitLinkRows(ctx context.Context, id string) ([]CommitLinkRow, error) {
	rows, err := d.SessionCommitLinkRowsBySession(ctx, []string{id})
	return rows[id], err
}

// SessionCommitLinkRowsBySession reads mirror links in one archive snapshot.
func (d *DB) SessionCommitLinkRowsBySession(ctx context.Context, ids []string) (map[string][]CommitLinkRow, error) {
	tx, err := d.getReader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	var identities []string
	for _, id := range ids {
		identities = append(identities, sessionTrailerIdentities(id)...)
	}
	encoded, err := json.Marshal(identities)
	if err != nil {
		return nil, err
	}
	owners, err := resolveTrailerOwners(ctx, tx, `session_id IN (SELECT value FROM json_each(?))`, string(encoded))
	if err != nil {
		return nil, err
	}
	selected, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	rows, err := sessionCommitLinkRows(ctx, tx, owners, `l.session_id IN (SELECT value FROM json_each(?))`, string(selected))
	if err != nil {
		return nil, err
	}
	out := make(map[string][]CommitLinkRow)
	for _, row := range rows {
		out[row.SessionID] = append(out[row.SessionID], row)
	}
	return out, tx.Commit()
}

// RetainedCommitLinkRows returns links whose sessions were permanently deleted.
func (d *DB) RetainedCommitLinkRows(ctx context.Context) ([]CommitLinkRow, error) {
	tx, err := d.getReader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	owners, err := resolveTrailerOwners(ctx, tx, "1=1")
	if err != nil {
		return nil, err
	}
	rows, err := sessionCommitLinkRows(ctx, tx, owners, "s.id IS NULL")
	if err != nil {
		return nil, err
	}
	return rows, tx.Commit()
}

func sessionCommitLinkRows(ctx context.Context, q messageRowsQuerier, owners, where string, args ...any) ([]CommitLinkRow, error) {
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
			r.TurnText = stringutil.SafeTruncate(text.String, 2000)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
