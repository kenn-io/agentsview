package parser

import (
	"context"
	"encoding/json/v2"
	"io"
	"maps"
	"os"
	pathpkg "path"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"unicode"

	"github.com/tidwall/gjson"
)

// maxSkillFrontmatterSize bounds how much of a SKILL.md file is
// read when extracting the frontmatter name. Frontmatter sits at
// the top of the file and is tiny; the cap protects against a
// transcript pointing at a device or very large file.
const maxSkillFrontmatterSize = 64 << 10

var (
	skillNameByPath sync.Map
	skillPathRE     = regexp.MustCompile(`(?:"([^"]*[/\\]SKILL\.md)"|'([^']*[/\\]SKILL\.md)'|(\S*[/\\]SKILL\.md)|(?:^|[\s"'])(SKILL\.md))`)
)

// searchValueFlags lists grep/rg flags (short and long) that consume
// the following token as their value, so it is neither the search
// pattern nor a file operand.
var searchValueFlags = map[string]bool{
	"-A": true, "-B": true, "-C": true, "-m": true, "-d": true,
	"-e": true, "-f": true, "-g": true, "-t": true, "-T": true,
	"--after-context": true, "--before-context": true, "--context": true,
	"--max-count": true, "--max-depth": true, "--regexp": true,
	"--file": true, "--glob": true, "--type": true, "--type-not": true,
}

// inferToolSkillName infers a skill name for an assistant tool
// call by trying the read-file heuristic first, then the shell
// read-command heuristic. Used by both the Cursor JSONL and
// plain-text transcript paths so they stay in sync.
func inferToolSkillName(ctx context.Context, toolName, inputJSON string) string {
	if name := inferCursorSkillName(ctx, toolName, inputJSON); name != "" {
		return name
	}
	return inferCodexSkillName(ctx, toolName, inputJSON)
}

func inferCursorSkillName(ctx context.Context, toolName, inputJSON string) string {
	if !isCursorSkillReadTool(toolName) {
		return ""
	}
	return inferSkillNameFromJSONPaths(ctx, inputJSON)
}

func inferCodexSkillName(ctx context.Context, toolName, inputJSON string) string {
	return inferCodexSkillNameWithBase(ctx, toolName, inputJSON, "")
}

// inferCodexSkillNameWithBase infers a Codex skill name, resolving
// relative SKILL.md paths against the tool call's own workdir/cwd
// hint when present, otherwise against fallbackBaseDir (typically
// the session working directory from session_meta).
func inferCodexSkillNameWithBase(ctx context.Context, toolName, inputJSON, fallbackBaseDir string) string {
	if !isCodexShellTool(toolName) {
		return ""
	}
	cmd := skillCommandFromInput(inputJSON)
	if !strings.Contains(cmd, "SKILL.md") {
		return ""
	}
	baseDir := skillBaseDirFromInput(inputJSON)
	if baseDir == "" {
		baseDir = fallbackBaseDir
	}
	for _, path := range skillPathsFromCommand(cmd) {
		if name := skillNameFromPath(ctx, path, baseDir); name != "" {
			return name
		}
	}
	return ""
}

// skillPathsFromCommand extracts candidate SKILL.md paths from a shell
// command. Each control-operator-delimited segment is handled by its
// own leading verb: only read commands (cat/sed/... and grep/rg) yield
// paths, so SKILL.md in an unrelated segment (e.g. `echo SKILL.md`) is
// ignored, and a grep/rg search pattern is not mistaken for a file.
// Simple NAME=value assignments known to execute in the current shell
// are substituted lexically into subsequent segments; loop variables,
// conditional/subshell assignments, and unresolved expansions are never
// guessed.
func skillPathsFromCommand(cmd string) []string {
	var paths []string
	var vars map[string]string
	var condVars map[string]string
	lastWasUncondAssign := false
	compoundDepth := 0

	for _, seg := range splitShellSegments(cmd) {
		if seg.prevOp != "&&" {
			condVars = nil
			lastWasUncondAssign = false
		}

		rawWords := splitRawShellWords(seg.text)
		if len(rawWords) == 0 {
			lastWasUncondAssign = false
			continue
		}

		leadWord := expandRawShellWord(rawWords[0], nil)
		switch leadWord {
		case "if", "for", "while", "until", "case":
			compoundDepth++
		case "fi", "done", "esac":
			if compoundDepth > 0 {
				compoundDepth--
			}
		}

		inSubshell := seg.prevOp == "|" || seg.nextOp == "|" || seg.nextOp == "&"
		isUnconditional := compoundDepth == 0 && !inSubshell &&
			(seg.prevOp == "" || seg.prevOp == ";" || seg.prevOp == "\n" || seg.prevOp == "&" ||
				(seg.prevOp == "&&" && lastWasUncondAssign))
		inCondAnd := compoundDepth == 0 && !inSubshell && seg.prevOp == "&&" && !lastWasUncondAssign

		if handled, persisted := applyShellVarStatement(&vars, &condVars, rawWords, isUnconditional, inCondAnd); handled {
			lastWasUncondAssign = persisted
			continue
		}

		invalidateMutatedShellVars(&vars, &condVars, rawWords)
		activeVars := mergeShellVars(vars, condVars)
		tokens := tokenizeCommandWithVars(seg.text, activeVars)
		paths = append(paths, skillPathsFromTokens(tokens)...)
		lastWasUncondAssign = false
	}
	return paths
}

type shellSegment struct {
	text   string
	prevOp string
	nextOp string
}

type shellHeredoc struct {
	delim     string
	stripTabs bool
}

func isDoubleQuotedShellEscape(c byte) bool {
	switch c {
	case '"', '\\', '$', '`':
		return true
	default:
		return false
	}
}

func isUnquotedShellEscape(c byte) bool {
	switch c {
	case '\'', '"', '`', '$', '\\', ';', '|', '&', '>', '<', '(', ')', '#', ' ', '\t':
		return true
	default:
		return false
	}
}

func skipLineContinuation(s string, i int) (int, bool) {
	if s[i] != '\\' || i+1 >= len(s) {
		return 0, false
	}
	if s[i+1] == '\n' {
		return 2, true
	}
	if s[i+1] == '\r' && i+2 < len(s) && s[i+2] == '\n' {
		return 3, true
	}
	return 0, false
}

// splitShellSegments splits a shell command on unquoted control operators
// (&&, ||, ;, &, |, and newline) outside single quotes, double quotes,
// backticks, and $(...) command substitutions, honoring escapes, comments,
// line continuations, and heredoc bodies.
func splitShellSegments(cmd string) []shellSegment {
	var segments []shellSegment
	var stack []byte
	var segBuf strings.Builder
	var pendingHeredocs []shellHeredoc
	prevOp := ""
	atWordStart := true

	emit := func(nextOp string) {
		if text := strings.TrimSpace(segBuf.String()); text != "" {
			segments = append(segments, shellSegment{
				text:   text,
				prevOp: prevOp,
				nextOp: nextOp,
			})
		}
		segBuf.Reset()
		prevOp = nextOp
		atWordStart = true
	}

	for i := 0; i < len(cmd); i++ {
		c := cmd[i]
		if len(stack) == 0 {
			if n, ok := skipLineContinuation(cmd, i); ok {
				i += n - 1
				continue
			}
			if c == '\\' && i+1 < len(cmd) && isUnquotedShellEscape(cmd[i+1]) {
				segBuf.WriteByte(c)
				segBuf.WriteByte(cmd[i+1])
				i++
				atWordStart = false
				continue
			}
			if c == '#' && atWordStart {
				for i+1 < len(cmd) && cmd[i+1] != '\n' {
					i++
				}
				continue
			}
			switch c {
			case ' ', '\t', '\r':
				segBuf.WriteByte(c)
				atWordStart = true
			case '\'', '"', '`':
				stack = append(stack, c)
				segBuf.WriteByte(c)
				atWordStart = false
			case '$':
				if i+1 < len(cmd) && cmd[i+1] == '(' {
					stack = append(stack, '(')
					segBuf.WriteString("$(")
					i++
				} else {
					segBuf.WriteByte(c)
				}
				atWordStart = false
			case '<':
				if i+1 < len(cmd) && cmd[i+1] == '<' {
					if i+2 < len(cmd) && cmd[i+2] == '<' {
						segBuf.WriteString("<<<")
						i += 2
						atWordStart = false
						continue
					}
					hd, nextIdx := parseHeredocHeader(cmd, i, &segBuf)
					if hd.delim != "" {
						pendingHeredocs = append(pendingHeredocs, hd)
					}
					i = nextIdx - 1
					atWordStart = false
					continue
				}
				segBuf.WriteByte(c)
				atWordStart = false
			case ';':
				emit(";")
			case '\n':
				emit("\n")
				if len(pendingHeredocs) > 0 {
					nextPos := consumeHeredocBodies(cmd, i+1, pendingHeredocs)
					pendingHeredocs = nil
					if nextPos > len(cmd) {
						return segments
					}
					i = nextPos - 1
				}
			case '|':
				if i+1 < len(cmd) && cmd[i+1] == '|' {
					emit("||")
					i++
				} else {
					emit("|")
				}
			case '&':
				if i > 0 && cmd[i-1] == '>' {
					segBuf.WriteByte(c)
					atWordStart = false
					continue
				}
				if i+1 < len(cmd) && cmd[i+1] == '&' {
					emit("&&")
					i++
				} else {
					emit("&")
				}
			default:
				segBuf.WriteByte(c)
				atWordStart = false
			}
			continue
		}

		switch stack[len(stack)-1] {
		case '\'':
			segBuf.WriteByte(c)
			if c == '\'' {
				stack = stack[:len(stack)-1]
			}
		case '"':
			if n, ok := skipLineContinuation(cmd, i); ok {
				i += n - 1
				continue
			}
			if c == '\\' && i+1 < len(cmd) && isDoubleQuotedShellEscape(cmd[i+1]) {
				segBuf.WriteByte(c)
				segBuf.WriteByte(cmd[i+1])
				i++
				continue
			}
			segBuf.WriteByte(c)
			switch c {
			case '"':
				stack = stack[:len(stack)-1]
			case '`':
				stack = append(stack, '`')
			case '$':
				if i+1 < len(cmd) && cmd[i+1] == '(' {
					stack = append(stack, '(')
					segBuf.WriteByte('(')
					i++
				}
			}
		case '`':
			if c == '\\' && i+1 < len(cmd) && (cmd[i+1] == '`' || cmd[i+1] == '\\' || cmd[i+1] == '$') {
				segBuf.WriteByte(c)
				segBuf.WriteByte(cmd[i+1])
				i++
				continue
			}
			segBuf.WriteByte(c)
			switch c {
			case '`':
				stack = stack[:len(stack)-1]
			case '\'', '"':
				stack = append(stack, c)
			case '$':
				if i+1 < len(cmd) && cmd[i+1] == '(' {
					stack = append(stack, '(')
					segBuf.WriteByte('(')
					i++
				}
			}
		case '(':
			if c == '\\' && i+1 < len(cmd) && isUnquotedShellEscape(cmd[i+1]) {
				segBuf.WriteByte(c)
				segBuf.WriteByte(cmd[i+1])
				i++
				continue
			}
			segBuf.WriteByte(c)
			switch c {
			case ')':
				stack = stack[:len(stack)-1]
			case '(':
				stack = append(stack, '(')
			case '\'', '"', '`':
				stack = append(stack, c)
			}
		}
	}
	emit("")
	return segments
}

func parseHeredocHeader(cmd string, i int, segBuf *strings.Builder) (shellHeredoc, int) {
	segBuf.WriteString("<<")
	j := i + 2
	stripTabs := false
	if j < len(cmd) && cmd[j] == '-' {
		stripTabs = true
		segBuf.WriteByte('-')
		j++
	}
	for j < len(cmd) && (cmd[j] == ' ' || cmd[j] == '\t') {
		segBuf.WriteByte(cmd[j])
		j++
	}
	var delim strings.Builder
	for j < len(cmd) {
		ch := cmd[j]
		if ch == ' ' || ch == '\t' || ch == '\r' || ch == '\n' ||
			ch == ';' || ch == '|' || ch == '&' || ch == '<' || ch == '>' || ch == '#' {
			break
		}
		switch ch {
		case '\'', '"':
			q := ch
			segBuf.WriteByte(q)
			j++
			for j < len(cmd) {
				segBuf.WriteByte(cmd[j])
				if cmd[j] == q {
					j++
					break
				}
				delim.WriteByte(cmd[j])
				j++
			}
		case '\\':
			if j+1 < len(cmd) && cmd[j+1] != '\n' {
				segBuf.WriteByte(ch)
				segBuf.WriteByte(cmd[j+1])
				delim.WriteByte(cmd[j+1])
				j += 2
				continue
			}
			segBuf.WriteByte(ch)
			delim.WriteByte(ch)
			j++
		default:
			segBuf.WriteByte(ch)
			delim.WriteByte(ch)
			j++
		}
	}
	return shellHeredoc{delim: delim.String(), stripTabs: stripTabs}, j
}

func consumeHeredocBodies(cmd string, pos int, heredocs []shellHeredoc) int {
	for _, hd := range heredocs {
		for pos <= len(cmd) {
			if pos >= len(cmd) {
				return len(cmd) + 1
			}
			nl := strings.IndexByte(cmd[pos:], '\n')
			var lineEnd int
			var nextPos int
			if nl < 0 {
				lineEnd = len(cmd)
				nextPos = len(cmd) + 1
			} else {
				lineEnd = pos + nl
				nextPos = lineEnd + 1
			}
			line := strings.TrimSuffix(cmd[pos:lineEnd], "\r")
			if hd.stripTabs {
				line = strings.TrimLeft(line, "\t")
			}
			pos = nextPos
			if line == hd.delim {
				break
			}
		}
	}
	return pos
}

// splitRawShellWords splits a command segment into raw (unexpanded,
// still-quoted) shell words, dropping output redirection targets.
func splitRawShellWords(seg string) []string {
	var words []string
	var cur strings.Builder
	var stack []byte
	inWord := false
	skipNext := false
	flush := func() {
		if !inWord {
			return
		}
		if skipNext {
			skipNext = false
		} else {
			words = append(words, cur.String())
		}
		cur.Reset()
		inWord = false
	}
	for i := 0; i < len(seg); i++ {
		c := seg[i]
		if len(stack) == 0 {
			if n, ok := skipLineContinuation(seg, i); ok {
				i += n - 1
				continue
			}
			if c == '\\' && i+1 < len(seg) && isUnquotedShellEscape(seg[i+1]) {
				cur.WriteByte(c)
				cur.WriteByte(seg[i+1])
				inWord = true
				i++
				continue
			}
			switch c {
			case '\'', '"', '`':
				stack = append(stack, c)
				cur.WriteByte(c)
				inWord = true
			case ' ', '\t', '\n', '\r':
				flush()
			case '>':
				flush()
				skipNext = true
			case '$':
				if i+1 < len(seg) && seg[i+1] == '(' {
					stack = append(stack, '(')
					cur.WriteString("$(")
					inWord = true
					i++
					continue
				}
				cur.WriteByte(c)
				inWord = true
			default:
				cur.WriteByte(c)
				inWord = true
			}
			continue
		}
		switch stack[len(stack)-1] {
		case '\'':
			cur.WriteByte(c)
			if c == '\'' {
				stack = stack[:len(stack)-1]
			}
		case '"':
			if n, ok := skipLineContinuation(seg, i); ok {
				i += n - 1
				continue
			}
			if c == '\\' && i+1 < len(seg) && isDoubleQuotedShellEscape(seg[i+1]) {
				cur.WriteByte(c)
				cur.WriteByte(seg[i+1])
				i++
				continue
			}
			cur.WriteByte(c)
			switch c {
			case '"':
				stack = stack[:len(stack)-1]
			case '`':
				stack = append(stack, '`')
			case '$':
				if i+1 < len(seg) && seg[i+1] == '(' {
					stack = append(stack, '(')
					cur.WriteByte('(')
					i++
				}
			}
		case '`':
			if c == '\\' && i+1 < len(seg) && (seg[i+1] == '`' || seg[i+1] == '\\' || seg[i+1] == '$') {
				cur.WriteByte(c)
				cur.WriteByte(seg[i+1])
				i++
				continue
			}
			cur.WriteByte(c)
			switch c {
			case '`':
				stack = stack[:len(stack)-1]
			case '\'', '"':
				stack = append(stack, c)
			case '$':
				if i+1 < len(seg) && seg[i+1] == '(' {
					stack = append(stack, '(')
					cur.WriteByte('(')
					i++
				}
			}
		case '(':
			if c == '\\' && i+1 < len(seg) && isUnquotedShellEscape(seg[i+1]) {
				cur.WriteByte(c)
				cur.WriteByte(seg[i+1])
				i++
				continue
			}
			cur.WriteByte(c)
			switch c {
			case ')':
				stack = stack[:len(stack)-1]
			case '(':
				stack = append(stack, '(')
			case '\'', '"', '`':
				stack = append(stack, c)
			}
		}
	}
	flush()
	return words
}

func splitRawAssignment(word string) (name, rawRHS string, isAppend, ok bool) {
	lhs, rhs, hasEq := strings.Cut(word, "=")
	if !hasEq {
		return "", "", false, false
	}
	if strings.HasSuffix(lhs, "+") {
		isAppend = true
		lhs = strings.TrimSuffix(lhs, "+")
	}
	if !isShellVarName(lhs) {
		return "", "", false, false
	}
	return lhs, rhs, isAppend, true
}

func mergeShellVars(base, overlay map[string]string) map[string]string {
	if len(overlay) == 0 {
		return base
	}
	if len(base) == 0 {
		return overlay
	}
	merged := make(map[string]string, len(base)+len(overlay))
	maps.Copy(merged, base)
	maps.Copy(merged, overlay)
	return merged
}

func expandRawShellWord(raw string, vars map[string]string) string {
	tokens := tokenizeCommandWithVars(raw, vars)
	if len(tokens) == 0 {
		return ""
	}
	return strings.Join(tokens, " ")
}

// applyShellVarStatement handles variable-only statements (assignments,
// export/local/readonly assignments, for headers, and unset). Assignments
// are evaluated left-to-right against the evolving variable map. Conditional
// or subshell assignments invalidate the parent binding instead of persisting
// uncertain values.
func applyShellVarStatement(
	vars, condVars *map[string]string,
	rawWords []string,
	isUnconditional, inCondAnd bool,
) (handled, persistedUncond bool) {
	if len(rawWords) == 0 {
		return false, false
	}
	first := expandRawShellWord(rawWords[0], nil)
	switch first {
	case "for":
		if len(rawWords) >= 2 {
			name := expandRawShellWord(rawWords[1], nil)
			if isShellVarName(name) {
				delete(*vars, name)
				delete(*condVars, name)
			}
		}
		return true, false
	case "unset":
		for _, w := range rawWords[1:] {
			name := expandRawShellWord(w, nil)
			if isShellVarName(name) {
				delete(*vars, name)
				delete(*condVars, name)
			}
		}
		return true, false
	}

	assignWords := rawWords
	if len(assignWords) >= 2 {
		switch first {
		case "export", "local", "readonly":
			assignWords = assignWords[1:]
		}
	}
	for _, w := range assignWords {
		if _, _, _, ok := splitRawAssignment(w); !ok {
			return false, false
		}
	}

	for _, w := range assignWords {
		name, rawRHS, isAppend, _ := splitRawAssignment(w)
		isArray := strings.HasPrefix(rawRHS, "(")
		active := mergeShellVars(*vars, *condVars)
		val := expandRawShellWord(rawRHS, active)

		canEvaluate := !isArray && !skillPathHasShellExpansion(val)
		if isAppend {
			prev, hasPrev := active[name]
			if !hasPrev {
				canEvaluate = false
			} else {
				val = prev + val
			}
		}

		if isUnconditional && canEvaluate {
			if *vars == nil {
				*vars = make(map[string]string)
			}
			(*vars)[name] = val
			delete(*condVars, name)
			continue
		}

		// Conditional, subshell, or unresolvable write: invalidate the
		// parent binding so later commands never see a stale value.
		delete(*vars, name)
		if inCondAnd && canEvaluate {
			if *condVars == nil {
				*condVars = make(map[string]string)
			}
			(*condVars)[name] = val
		} else {
			delete(*condVars, name)
		}
	}
	return true, isUnconditional
}

// invalidateMutatedShellVars clears tracked bindings that a non-assignment
// statement may mutate (such as assignments after do/then/else, declare,
// typeset, read, or printf -v).
func invalidateMutatedShellVars(vars, condVars *map[string]string, rawWords []string) {
	if len(*vars) == 0 && len(*condVars) == 0 {
		return
	}
	words := rawWords
	for len(words) > 0 {
		w := expandRawShellWord(words[0], nil)
		switch w {
		case "do", "then", "else", "elif", "{", "(":
			words = words[1:]
			continue
		}
		break
	}
	if len(words) == 0 {
		return
	}
	lead := expandRawShellWord(words[0], nil)
	switch lead {
	case "export", "local", "readonly", "declare", "typeset":
		for _, w := range words[1:] {
			if name, _, _, ok := splitRawAssignment(w); ok {
				delete(*vars, name)
				delete(*condVars, name)
			} else if name := expandRawShellWord(w, nil); isShellVarName(name) {
				delete(*vars, name)
				delete(*condVars, name)
			}
		}
		return
	case "read":
		for _, w := range words[1:] {
			if strings.HasPrefix(w, "-") {
				continue
			}
			if name := expandRawShellWord(w, nil); isShellVarName(name) {
				delete(*vars, name)
				delete(*condVars, name)
			}
		}
		return
	case "printf":
		for i := 1; i+1 < len(words); i++ {
			if expandRawShellWord(words[i], nil) == "-v" {
				if name := expandRawShellWord(words[i+1], nil); isShellVarName(name) {
					delete(*vars, name)
					delete(*condVars, name)
				}
			}
		}
		return
	}

	// If control keywords were stripped (e.g. `do d=/skills/new`), any
	// leading assignments belong to that compound body and may mutate the
	// shell variable.
	if len(words) < len(rawWords) {
		for _, w := range words {
			name, _, _, ok := splitRawAssignment(w)
			if !ok {
				break
			}
			delete(*vars, name)
			delete(*condVars, name)
		}
	}
}

func isShellVarName(s string) bool {
	if s == "" || !isShellVarStart(s[0]) {
		return false
	}
	for i := 1; i < len(s); i++ {
		if !isShellVarPart(s[i]) {
			return false
		}
	}
	return true
}

func isShellVarStart(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
}

func isShellVarPart(c byte) bool {
	return isShellVarStart(c) || (c >= '0' && c <= '9')
}

// matchShellVarRef matches a simple $NAME or ${NAME} reference at the
// start of s (where s[0] == '$') and returns the variable name and
// bytes consumed. Complex expansions such as $(...) or ${NAME:-x}
// return ("", 0) so they remain unresolved.
func matchShellVarRef(s string) (string, int) {
	if len(s) < 2 || s[0] != '$' {
		return "", 0
	}
	if s[1] == '{' {
		end := strings.IndexByte(s[2:], '}')
		if end <= 0 {
			return "", 0
		}
		name := s[2 : 2+end]
		if !isShellVarName(name) {
			return "", 0
		}
		return name, 2 + end + 1
	}
	if !isShellVarStart(s[1]) {
		return "", 0
	}
	end := 2
	for end < len(s) && isShellVarPart(s[end]) {
		end++
	}
	return s[1:end], end
}

func skillPathsFromTokens(tokens []string) []string {
	if len(tokens) == 0 {
		return nil
	}
	args := tokens[1:]
	switch commandVerb(tokens[0]) {
	case "grep", "rg":
		return skillPathsFromSearchArgs(args)
	case "sed":
		// sed is a read verb, but -i / --in-place edits its operands in
		// place, so a SKILL.md argument is written, not read.
		if sedWritesInPlace(args) {
			return nil
		}
		return skillFilePaths(args)
	case "cat", "head", "tail", "less", "more":
		return skillFilePaths(args)
	default:
		return nil
	}
}

// sedWritesInPlace reports whether a sed invocation edits its file
// operands in place, which makes a SKILL.md operand a write target. It
// matches --in-place[=suffix] and any single-dash short-flag cluster
// containing -i, whether alone (-i, -i.bak) or combined with other
// flags (-ni, -Ei); i is the only sed short option named i, so its
// presence in a short cluster always means in-place editing.
func sedWritesInPlace(args []string) bool {
	for _, arg := range args {
		switch {
		case strings.HasPrefix(arg, "--in-place"):
			return true
		case strings.HasPrefix(arg, "--"):
			// Some other long option (e.g. --posix); not in-place even
			// though its name may contain the letter i.
		case strings.HasPrefix(arg, "-") && strings.ContainsRune(arg, 'i'):
			return true
		}
	}
	return false
}

// tokenizeCommand splits a command segment into tokens on unquoted
// whitespace, honoring single and double quotes so a quoted argument
// stays one token (e.g. the multi-word pattern in `grep "a b" f`).
// Unlike a full shell lexer it treats backslash literally, preserving
// Windows paths such as C:\skills\foo\SKILL.md.
//
// An unquoted output redirection (>, >>, 2>, ...) is dropped together
// with its target token, because that target is written, not read.
// Doing this during tokenization, rather than over the token slice
// afterward, is what keeps a quoted ">" (a literal search pattern) from
// being mistaken for a redirect operator once the quotes are stripped.
func tokenizeCommand(seg string) []string {
	return tokenizeCommandWithVars(seg, nil)
}

func tokenizeCommandWithVars(seg string, vars map[string]string) []string {
	var tokens []string
	var cur strings.Builder
	var stack []byte
	inToken := false
	skipNext := false
	substDepth := 0
	flush := func() {
		if !inToken {
			return
		}
		if skipNext {
			skipNext = false
		} else {
			tokens = append(tokens, cur.String())
		}
		cur.Reset()
		inToken = false
	}
	for i := 0; i < len(seg); i++ {
		c := seg[i]
		if len(stack) == 0 {
			if n, ok := skipLineContinuation(seg, i); ok {
				i += n - 1
				continue
			}
			if c == '\\' && i+1 < len(seg) && isUnquotedShellEscape(seg[i+1]) {
				cur.WriteByte(seg[i+1])
				inToken = true
				i++
				continue
			}
			switch c {
			case '\'', '"':
				stack = append(stack, c)
				inToken = true
			case ' ', '\t', '\n', '\r':
				flush()
			case '>':
				// Unquoted '>' starts an output redirect: emit any preceding
				// source token, then drop the redirect target that follows.
				flush()
				skipNext = true
			case '`':
				stack = append(stack, '`')
				substDepth++
				cur.WriteByte(c)
				inToken = true
			case '$':
				if i+1 < len(seg) && seg[i+1] == '(' {
					stack = append(stack, '(')
					substDepth++
					cur.WriteString("$(")
					inToken = true
					i++
					continue
				}
				if len(vars) > 0 {
					if name, consumed := matchShellVarRef(seg[i:]); consumed > 0 {
						if val, ok := vars[name]; ok {
							cur.WriteString(val)
							inToken = true
							i += consumed - 1
							continue
						}
					}
				}
				cur.WriteByte(c)
				inToken = true
			default:
				cur.WriteByte(c)
				inToken = true
			}
			continue
		}
		switch stack[len(stack)-1] {
		case '\'':
			if c == '\'' {
				stack = stack[:len(stack)-1]
				if substDepth > 0 {
					cur.WriteByte(c)
				}
			} else {
				cur.WriteByte(c)
			}
		case '"':
			if n, ok := skipLineContinuation(seg, i); ok {
				i += n - 1
				continue
			}
			if c == '\\' && i+1 < len(seg) && isDoubleQuotedShellEscape(seg[i+1]) {
				if substDepth > 0 {
					cur.WriteByte(c)
				}
				cur.WriteByte(seg[i+1])
				i++
				continue
			}
			switch c {
			case '"':
				stack = stack[:len(stack)-1]
				if substDepth > 0 {
					cur.WriteByte(c)
				}
			case '`':
				stack = append(stack, '`')
				substDepth++
				cur.WriteByte(c)
			case '$':
				if i+1 < len(seg) && seg[i+1] == '(' {
					stack = append(stack, '(')
					substDepth++
					cur.WriteString("$(")
					i++
					continue
				}
				if substDepth == 0 && len(vars) > 0 {
					if name, consumed := matchShellVarRef(seg[i:]); consumed > 0 {
						if val, ok := vars[name]; ok {
							cur.WriteString(val)
							i += consumed - 1
							continue
						}
					}
				}
				cur.WriteByte(c)
			default:
				cur.WriteByte(c)
			}
		case '`':
			if c == '\\' && i+1 < len(seg) && (seg[i+1] == '`' || seg[i+1] == '\\' || seg[i+1] == '$') {
				cur.WriteByte(c)
				cur.WriteByte(seg[i+1])
				i++
				continue
			}
			switch c {
			case '`':
				stack = stack[:len(stack)-1]
				substDepth--
				cur.WriteByte(c)
			case '\'', '"':
				stack = append(stack, c)
				cur.WriteByte(c)
			case '$':
				if i+1 < len(seg) && seg[i+1] == '(' {
					stack = append(stack, '(')
					substDepth++
					cur.WriteString("$(")
					i++
					continue
				}
				cur.WriteByte(c)
			default:
				cur.WriteByte(c)
			}
		case '(':
			if c == '\\' && i+1 < len(seg) && isUnquotedShellEscape(seg[i+1]) {
				cur.WriteByte(c)
				cur.WriteByte(seg[i+1])
				i++
				continue
			}
			switch c {
			case ')':
				stack = stack[:len(stack)-1]
				substDepth--
				cur.WriteByte(c)
			case '(':
				stack = append(stack, '(')
				substDepth++
				cur.WriteByte(c)
			case '\'', '"':
				stack = append(stack, c)
				cur.WriteByte(c)
			case '`':
				stack = append(stack, '`')
				substDepth++
				cur.WriteByte(c)
			default:
				cur.WriteByte(c)
			}
		}
	}
	flush()
	return tokens
}

// commandVerb returns the lowercased base name of a command token,
// dropping any leading path (e.g. "/usr/bin/grep" -> "grep").
func commandVerb(token string) string {
	token = strings.ToLower(token)
	if i := strings.LastIndexAny(token, `/\`); i >= 0 {
		token = token[i+1:]
	}
	return token
}

// skillFilePaths returns the operand tokens that name a SKILL.md file.
// Each token is a whole shell operand, so a path is taken verbatim
// rather than re-scanned, preserving spaces inside quoted paths.
func skillFilePaths(args []string) []string {
	var paths []string
	for _, arg := range args {
		if isSkillMarkdownPath(strings.TrimSpace(arg)) {
			paths = append(paths, arg)
		}
	}
	return paths
}

// skillPathsFromSearchArgs extracts SKILL.md file operands from grep/rg
// arguments. The search pattern (the value of -e/-f, or otherwise the
// first non-flag operand) is skipped so it is not read as a file;
// operands after it are files.
func skillPathsFromSearchArgs(args []string) []string {
	var files []string
	patternSeen := false
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg != "-" && strings.HasPrefix(arg, "-") {
			flag, _, hasValue := strings.Cut(arg, "=")
			if flag == "-e" || flag == "-f" ||
				flag == "--regexp" || flag == "--file" {
				patternSeen = true
			}
			if !hasValue && searchValueFlags[flag] {
				i++
			}
			continue
		}
		if !patternSeen {
			patternSeen = true
			continue
		}
		files = append(files, arg)
	}
	return skillFilePaths(files)
}

func inferSkillNameFromJSONPaths(ctx context.Context, inputJSON string) string {
	trimmed := strings.TrimSpace(inputJSON)
	if trimmed == "" {
		return ""
	}
	baseDir := skillBaseDirFromInput(trimmed)
	if !gjson.Valid(trimmed) {
		for _, path := range skillPathsFromText(trimmed) {
			if name := skillNameFromPath(ctx, path, baseDir); name != "" {
				return name
			}
		}
		return ""
	}

	var v any
	if err := json.Unmarshal([]byte(trimmed), &v); err != nil {
		return ""
	}
	var found string
	var walk func(any)
	walk = func(x any) {
		if found != "" {
			return
		}
		switch t := x.(type) {
		case string:
			// A JSON string that is already a complete SKILL.md path is
			// validated once; if rejected, do not rescan suffixes with the
			// free-text regex (which would turn "/skills/has space/SKILL.md"
			// into "space" or "$ROOT/has space/foo/SKILL.md" into "foo").
			if isSkillMarkdownPath(strings.TrimSpace(t)) {
				if name := skillNameFromPath(ctx, t, baseDir); name != "" {
					found = name
				}
				return
			}
			for _, path := range skillPathsFromText(t) {
				if name := skillNameFromPath(ctx, path, baseDir); name != "" {
					found = name
					return
				}
			}
		case []any:
			for _, item := range t {
				walk(item)
				if found != "" {
					return
				}
			}
		case map[string]any:
			for _, item := range t {
				walk(item)
				if found != "" {
					return
				}
			}
		}
	}
	walk(v)
	return found
}

func isCursorSkillReadTool(toolName string) bool {
	switch strings.ToLower(strings.TrimSpace(toolName)) {
	case "read", "readfile", "read_file":
		return true
	default:
		return false
	}
}

func isCodexShellTool(toolName string) bool {
	switch strings.ToLower(strings.TrimSpace(toolName)) {
	case "exec_command", "shell_command", "shell", "bash":
		return true
	default:
		return false
	}
}

func skillCommandFromInput(inputJSON string) string {
	trimmed := strings.TrimSpace(inputJSON)
	if trimmed == "" {
		return ""
	}
	if gjson.Valid(trimmed) {
		g := gjson.Parse(trimmed)
		for _, key := range []string{"cmd", "command", "script"} {
			if s := strings.TrimSpace(g.Get(key).Str); s != "" {
				return s
			}
		}
	}
	return trimmed
}

func skillPathsFromText(text string) []string {
	matches := skillPathRE.FindAllStringSubmatchIndex(text, -1)
	if len(matches) == 0 {
		return nil
	}
	paths := make([]string, 0, len(matches))
	for _, m := range matches {
		if !skillPathMatchHasBoundary(text, m[1]) {
			continue
		}
		for i := 2; i < len(m); i += 2 {
			if m[i] >= 0 && m[i+1] >= 0 {
				paths = append(paths, text[m[i]:m[i+1]])
				break
			}
		}
	}
	return paths
}

func skillPathMatchHasBoundary(text string, end int) bool {
	if end >= len(text) {
		return true
	}
	switch text[end] {
	case ' ', '\t', '\n', '\r', '"', '\'', ';', '&', '|', ')', '}', ']':
		return true
	default:
		return false
	}
}

// skillNameFromPath derives a skill name from a captured
// SKILL.md path. baseDir is the tool/session working directory
// (when known) used to resolve relative paths before reading
// frontmatter. A leading "~" is expanded to the user home dir.
// When the path stays relative because no base directory is
// available, the frontmatter read is skipped so an unrelated
// SKILL.md under the agentsview process cwd cannot be read by
// accident; the parent-directory name is used as a fallback.
// Paths carrying shell glob metacharacters are rejected: they come
// from discovery commands (e.g. "**/SKILL.md") rather than a
// concrete file, and would otherwise yield a bogus name like "**".
func skillNameFromPath(ctx context.Context, path, baseDir string) string {
	path = strings.TrimSpace(path)
	if path == "" || skillPathIsGlob(path) || skillPathHasShellExpansion(path) || !isSkillMarkdownPath(path) {
		return ""
	}
	if filesystemProjectDiscoveryDisabled(ctx) {
		// Captured paths name another host. Do not expand the worker's home,
		// read frontmatter, or reuse a cached local frontmatter name.
		if skillPathIsBare(path) {
			return ""
		}
		return validateSkillName(skillNameFromParentDir(strings.ReplaceAll(path, "\\", "/")))
	}
	resolved, readable := resolveSkillPath(path, baseDir)
	clean := filepath.Clean(resolved)
	// A cached frontmatter name must not outlive permission to probe the path.
	if readable && !defaultProbeMetadataPath(clean) {
		if skillPathIsBare(path) {
			return ""
		}
		return validateSkillName(skillNameFromParentDir(clean))
	}
	if cached, ok := skillNameByPath.Load(clean); ok {
		return cached.(string)
	}

	var name string
	if readable {
		name = skillNameFromFrontmatter(clean)
	}
	if name == "" && !skillPathIsBare(path) {
		// A path with a directory component names the skill via its
		// folder even when the file is unreadable (e.g.
		// "skills/foo/SKILL.md" -> "foo"). A bare "SKILL.md" carries
		// no such signal, so it is only inferred from frontmatter of
		// a resolvable file; this keeps a read command that merely
		// references SKILL.md (e.g. `grep SKILL.md notes.txt`) from
		// being miscounted as the working directory's name.
		name = skillNameFromParentDir(clean)
	}
	name = validateSkillName(name)
	// Do not cache rejected/empty names so a later valid frontmatter read
	// at the same path is not hidden.
	if name != "" {
		skillNameByPath.Store(clean, name)
	}
	return name
}

// resolveSkillPath expands a leading "~" and joins relative
// paths against baseDir. It returns the path to use and whether
// that path is absolute (and therefore safe to read frontmatter
// from). A relative path with no usable base is returned as-is
// with readable=false.
func resolveSkillPath(path, baseDir string) (string, bool) {
	path = expandSkillHome(path)
	if filepath.IsAbs(path) {
		return path, true
	}
	if baseDir = expandSkillHome(strings.TrimSpace(baseDir)); filepath.IsAbs(baseDir) {
		return filepath.Join(baseDir, path), true
	}
	return path, false
}

// expandSkillHome replaces a leading "~" or "~/" with the
// current user's home directory. Other inputs are returned
// unchanged.
func expandSkillHome(path string) string {
	if path != "~" && !strings.HasPrefix(path, "~/") {
		return path
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return path
	}
	if path == "~" {
		return home
	}
	return filepath.Join(home, path[len("~/"):])
}

// skillBaseDirFromInput extracts a working-directory hint from a
// tool call's input JSON (e.g. Codex exec_command "workdir").
func skillBaseDirFromInput(inputJSON string) string {
	trimmed := strings.TrimSpace(inputJSON)
	if trimmed == "" || !gjson.Valid(trimmed) {
		return ""
	}
	g := gjson.Parse(trimmed)
	for _, key := range []string{"workdir", "cwd", "working_directory"} {
		if s := strings.TrimSpace(g.Get(key).Str); s != "" {
			return s
		}
	}
	return ""
}

func isSkillMarkdownPath(path string) bool {
	normalized := strings.ReplaceAll(path, "\\", "/")
	return strings.HasSuffix(normalized, "/SKILL.md") ||
		normalized == "SKILL.md"
}

// skillPathIsGlob reports whether a captured path holds shell glob
// metacharacters, marking it as a discovery pattern rather than a
// concrete file to read.
func skillPathIsGlob(path string) bool {
	return strings.ContainsAny(path, "*?[")
}

// skillPathHasShellExpansion reports whether a captured path contains
// unresolved shell expansion syntax ($, backtick, $(, ${).
func skillPathHasShellExpansion(path string) bool {
	return strings.ContainsAny(path, "$`")
}

// skillPathIsBare reports whether a captured path is just "SKILL.md"
// with no directory component, so the surrounding folder name is not
// available as a skill-name fallback.
func skillPathIsBare(path string) bool {
	return !strings.ContainsAny(path, `/\`)
}

func skillNameFromFrontmatter(path string) string {
	// Lstat first so a symlink, FIFO, device, or directory captured
	// from a transcript is rejected before open — opening a FIFO
	// read-only would otherwise block waiting for a writer.
	if li, err := os.Lstat(path); err != nil || !li.Mode().IsRegular() {
		return ""
	}

	// Open with O_NOFOLLOW and re-check via Fstat to close the
	// window between Lstat and open, then read only a bounded
	// prefix so a crafted path cannot exhaust memory during sync.
	f, err := openNoFollow(path)
	if err != nil {
		return ""
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return ""
	}

	b, err := io.ReadAll(io.LimitReader(f, maxSkillFrontmatterSize))
	if err != nil {
		return ""
	}
	text := strings.TrimPrefix(string(b), "\ufeff")
	if !strings.HasPrefix(text, "---") {
		return ""
	}
	lines := strings.Split(text, "\n")
	for i := 1; i < len(lines); i++ {
		line := strings.TrimSpace(lines[i])
		if line == "---" || line == "..." {
			return ""
		}
		key, value, ok := strings.Cut(line, ":")
		if !ok || strings.TrimSpace(key) != "name" {
			continue
		}
		value = strings.TrimSpace(value)
		value = strings.Trim(value, `"'`)
		return value
	}
	return ""
}

func skillNameFromParentDir(rawPath string) string {
	cleaned := pathpkg.Clean(strings.ReplaceAll(rawPath, "\\", "/"))
	dir := pathpkg.Dir(cleaned)
	base := pathpkg.Base(dir)
	if base == "." || base == "/" || base == ".." || (dir == base && isWindowsDriveRoot(dir)) {
		return ""
	}
	parent := pathpkg.Dir(dir)
	if parent == "/nix/store" || parent == "nix/store" || strings.HasSuffix(parent, "/nix/store") {
		hash, rest, ok := strings.Cut(base, "-")
		if !ok || hash == "" || rest == "" || rest == "SKILL.md" {
			return ""
		}
		return rest
	}
	return base
}

func isWindowsDriveRoot(s string) bool {
	if len(s) != 2 || s[1] != ':' {
		return false
	}
	return (s[0] >= 'a' && s[0] <= 'z') || (s[0] >= 'A' && s[0] <= 'Z')
}

// validateSkillName accepts non-empty names starting with a letter or
// digit and containing only letters, digits, '-', '_', '.', and ':'.
// Bare dotted version strings such as "0.3" or "1.2.3" are rejected.
func validateSkillName(name string) string {
	if name == "" || isBareVersionString(name) {
		return ""
	}
	for i, r := range name {
		isAlphaNum := unicode.IsLetter(r) || unicode.IsDigit(r)
		if i == 0 {
			if !isAlphaNum {
				return ""
			}
			continue
		}
		if !isAlphaNum && r != '-' && r != '_' && r != '.' && r != ':' {
			return ""
		}
	}
	return name
}

// isBareVersionString reports whether s is a dotted numeric version
// such as "0.3" or "1.2.3".
func isBareVersionString(s string) bool {
	hasDot := false
	prevDot := false
	for i := range len(s) {
		c := s[i]
		if c == '.' {
			if i == 0 || i == len(s)-1 || prevDot {
				return false
			}
			hasDot = true
			prevDot = true
			continue
		}
		if c < '0' || c > '9' {
			return false
		}
		prevDot = false
	}
	return hasDot
}
