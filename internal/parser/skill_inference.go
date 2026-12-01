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
	"slices"
	"strings"
	"unicode"

	"github.com/tidwall/gjson"
	"mvdan.cc/sh/v3/expand"
	"mvdan.cc/sh/v3/syntax"
)

// maxSkillFrontmatterSize bounds how much of a SKILL.md file is
// read when extracting the frontmatter name. Frontmatter sits at
// the top of the file and is tiny; the cap protects against a
// transcript pointing at a device or very large file.
const maxSkillFrontmatterSize = 64 << 10

var (
	skillNameByPath = boundedSkillCache{maxEntries: 4096}
	skillPathRE     = regexp.MustCompile(`(?:"([^"]*[/\\]SKILL\.md)"|'([^']*[/\\]SKILL\.md)'|(\S*[/\\]SKILL\.md)|(?:^|[\s"'])(SKILL\.md))`)
)

// searchLongValueFlags lists grep/rg long flags that consume the
// following token as their value when not written with "=", so it is
// neither the search pattern nor a file operand.
var searchLongValueFlags = map[string]bool{
	"--after-context": true, "--before-context": true, "--context": true,
	"--devices": true, "--directories": true, "--encoding": true,
	"--file": true, "--glob": true, "--max-columns": true,
	"--max-count": true, "--max-depth": true, "--regexp": true,
	"--replace": true, "--threads": true, "--type": true, "--type-not": true,
}

// skillMDInferenceProviders lists every registered provider whose parser
// performs SKILL.md path/shell skill-name inference and paired tool-result
// frontmatter fallback. Keeping this list as the single source of truth keeps
// ingest fallback gating and dataVersionScopes in lockstep.
var skillMDInferenceProviders = []AgentType{
	AgentClaude, AgentCowork, AgentQoder, AgentIcodemate,
	AgentCodex, AgentTraeX, AgentAugureCode, AgentInterpreter,
	AgentOpenCode, AgentKilo, AgentMiMoCode,
	AgentPi, AgentOMP, AgentOMO, AgentStepCode, AgentDirectAPI, AgentPrimeAgent,
	AgentKimi, AgentKimiWork,
	AgentAmp, AgentCline, AgentCrush, AgentCursor, AgentDevin,
	AgentFactory, AgentGoose, AgentGrok, AgentIflow, AgentKiloLegacy,
	AgentOpenClaude, AgentOpenClaw, AgentOpenHands, AgentPoolside,
	AgentQClaw, AgentRooCode, AgentZCode,
}

// SkillMDInferenceProviders returns a copy of the registered providers that
// participate in SKILL.md skill-name inference and paired tool-result fallback.
func SkillMDInferenceProviders() []AgentType {
	return slices.Clone(skillMDInferenceProviders)
}

// SupportsSkillMDInference reports whether agent participates in SKILL.md
// skill-name inference and paired tool-result fallback.
func SupportsSkillMDInference(agent AgentType) bool {
	return slices.Contains(skillMDInferenceProviders, agent)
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
// command using the Bash parser from mvdan.cc/sh/v3/syntax. Only read
// commands (cat/head/tail/less/more, grep/rg, and non-in-place sed)
// yield file paths, so SKILL.md in heredoc bodies, comments, write
// redirects, or unrelated commands (e.g. `echo SKILL.md`) is ignored.
//
// Variable substitution is intentionally restricted to a leading
// straight-line prefix of simple scalar NAME=value assignments (separated
// by `;`, newline, or `&&`) immediately preceding a read command (or
// pipeline). Once any non-assignment command, declaration builtin,
// compound construct, redirection, or side effect appears, tracked
// bindings are cleared and subsequent commands contribute only literal,
// variable-free SKILL.md paths.
func skillPathsFromCommand(cmd string) []string {
	var paths []string
	var vars map[string]string
	prefixActive := true

	for stmt, err := range syntax.NewParser(syntax.Variant(syntax.LangBash)).StmtsSeq(strings.NewReader(cmd)) {
		if err != nil {
			break
		}
		if prefixActive {
			if nextVars, consumed := consumePureAssignStmt(stmt, vars); consumed {
				vars = nextVars
				continue
			}
			if chainPaths, nextVars, stillPrefix, handled := extractLeadingAndChain(stmt, vars); handled {
				paths = append(paths, chainPaths...)
				vars = nextVars
				prefixActive = stillPrefix
				continue
			}
			if len(vars) > 0 {
				if stmtPaths, ok := extractSimpleReadStmt(stmt, vars); ok {
					paths = append(paths, stmtPaths...)
					vars = nil
					prefixActive = false
					continue
				}
			}
			vars = nil
			prefixActive = false
		}
		paths = append(paths, extractLiteralReadPaths(stmt)...)
	}
	return paths
}

func cloneShellVars(vars map[string]string) map[string]string {
	out := make(map[string]string, len(vars))
	maps.Copy(out, vars)
	return out
}

// consumePureAssignStmt evaluates a standalone assignment-only statement
// (no verb, no redirections, no background/negation, no +=, no arrays,
// and no expansion side effects) left-to-right against vars.
func consumePureAssignStmt(stmt *syntax.Stmt, vars map[string]string) (map[string]string, bool) {
	if stmt == nil || stmt.Background || stmt.Negated || len(stmt.Redirs) > 0 {
		return nil, false
	}
	call, ok := stmt.Cmd.(*syntax.CallExpr)
	if !ok || len(call.Args) > 0 || len(call.Assigns) == 0 {
		return nil, false
	}
	next := cloneShellVars(vars)
	for _, assign := range call.Assigns {
		if assign.Name == nil || assign.Append || assign.Naked || assign.Index != nil || assign.Array != nil || isBashReadonlyVar(assign.Name.Value) {
			return nil, false
		}
		if assign.Value == nil {
			next[assign.Name.Value] = ""
			continue
		}
		if !wordIsPure(assign.Value) {
			return nil, false
		}
		val, resolved := evalShellWord(assign.Value, next)
		if !resolved || skillPathHasShellExpansion(val) {
			// A pure scalar assignment whose value cannot be resolved
			// (e.g. x=$HOME) still exits 0 and only leaves its own target
			// unknown without discarding unrelated bindings.
			delete(next, assign.Name.Value)
			continue
		}
		next[assign.Name.Value] = val
	}
	return next, true
}

func isBashReadonlyVar(name string) bool {
	switch name {
	case "BASHOPTS", "BASH_VERSINFO", "EUID", "PPID", "SHELLOPTS", "UID":
		return true
	default:
		return false
	}
}

// extractLeadingAndChain handles a top-level `&&` chain while the pure
// assignment prefix is active. Pure assignment chains keep the prefix
// active for subsequent statements; chains that transition into a simple
// read command (or pipeline) resolve that first read with the accumulated
// bindings and collect literal reads from any remaining segments.
func extractLeadingAndChain(stmt *syntax.Stmt, vars map[string]string) (out []string, nextVars map[string]string, stillPrefix, handled bool) {
	if stmt == nil || stmt.Background || stmt.Negated || len(stmt.Redirs) > 0 {
		return nil, nil, false, false
	}
	bin, ok := stmt.Cmd.(*syntax.BinaryCmd)
	if !ok || bin.Op != syntax.AndStmt {
		return nil, nil, false, false
	}
	chain := flattenAndChain(bin)
	i := 0
	for i < len(chain) {
		updated, consumed := consumePureAssignStmt(chain[i], vars)
		if !consumed {
			break
		}
		vars = updated
		i++
	}
	if i == len(chain) {
		return nil, vars, true, true
	}
	if i == 0 && len(vars) == 0 {
		return nil, nil, false, false
	}
	if len(vars) > 0 {
		if p, ok := extractSimpleReadStmt(chain[i], vars); ok {
			out = append(out, p...)
			i++
		}
	}
	for ; i < len(chain); i++ {
		out = append(out, extractLiteralReadPaths(chain[i])...)
	}
	return out, nil, false, true
}

func flattenAndChain(cmd *syntax.BinaryCmd) []*syntax.Stmt {
	stmts := make([]*syntax.Stmt, 0, 2)
	var walk func(*syntax.Stmt)
	walk = func(s *syntax.Stmt) {
		if s != nil && !s.Background && !s.Negated && len(s.Redirs) == 0 {
			if b, ok := s.Cmd.(*syntax.BinaryCmd); ok && b.Op == syntax.AndStmt {
				walk(b.X)
				walk(b.Y)
				return
			}
		}
		stmts = append(stmts, s)
	}
	walk(cmd.X)
	walk(cmd.Y)
	return stmts
}

// extractSimpleReadStmt substitutes vars into a single read command (or
// pipeline of simple commands) immediately following a pure assignment
// prefix, provided no argument or redirection carries side effects.
func extractSimpleReadStmt(stmt *syntax.Stmt, vars map[string]string) ([]string, bool) {
	if stmt == nil || redirsHaveSideEffect(stmt.Redirs) {
		return nil, false
	}
	switch cmd := stmt.Cmd.(type) {
	case *syntax.CallExpr:
		if len(cmd.Args) == 0 || len(cmd.Assigns) > 0 {
			return nil, false
		}
		for _, arg := range cmd.Args {
			if !wordIsPure(arg) {
				return nil, false
			}
		}
		return extractCallReadPaths(cmd, stmt.Redirs, vars), true
	case *syntax.BinaryCmd:
		if cmd.Op != syntax.Pipe && cmd.Op != syntax.PipeAll {
			return nil, false
		}
		left, okL := extractSimpleReadStmt(cmd.X, vars)
		if !okL {
			left = extractLiteralReadPaths(cmd.X)
		}
		right, okR := extractSimpleReadStmt(cmd.Y, vars)
		if !okR {
			right = extractLiteralReadPaths(cmd.Y)
		}
		return append(left, right...), true
	default:
		return nil, false
	}
}

func redirsHaveSideEffect(redirs []*syntax.Redirect) bool {
	for _, r := range redirs {
		if r.N != nil && isShellVarName(r.N.Value) {
			return true
		}
		if r.Word != nil && !wordIsPure(r.Word) {
			return true
		}
	}
	return false
}

// extractLiteralReadPaths walks a parsed shell subtree (excluding function
// definitions) and extracts variable-free SKILL.md paths from read commands.
func extractLiteralReadPaths(node syntax.Node) []string {
	var paths []string
	syntax.Walk(node, func(n syntax.Node) bool {
		if n == nil {
			return false
		}
		switch v := n.(type) {
		case *syntax.FuncDecl:
			return false
		case *syntax.Stmt:
			if call, ok := v.Cmd.(*syntax.CallExpr); ok && len(call.Args) > 0 {
				paths = append(paths, extractCallReadPaths(call, v.Redirs, nil)...)
			}
		}
		return true
	})
	return paths
}

func extractCallReadPaths(cmd *syntax.CallExpr, redirs []*syntax.Redirect, vars map[string]string) []string {
	verbRaw, ok := evalShellWord(cmd.Args[0], vars)
	if !ok {
		return nil
	}
	verb := commandVerb(verbRaw)
	switch verb {
	case "cat", "head", "tail", "less", "more", "grep", "rg", "sed":
	default:
		return nil
	}

	tokens := make([]string, len(cmd.Args))
	tokens[0] = verbRaw
	for i := 1; i < len(cmd.Args); i++ {
		tokens[i] = evalShellOperand(cmd.Args[i], vars)
	}
	out := skillPathsFromTokens(tokens)
	if verb != "sed" || !sedWritesInPlace(tokens[1:]) {
		for _, r := range redirs {
			if r.Op == syntax.RdrIn && r.Word != nil {
				if val := evalShellOperand(r.Word, vars); isSkillMarkdownPath(strings.TrimSpace(val)) {
					out = append(out, val)
				}
			}
		}
	}
	return out
}

// evalShellOperand evaluates w like evalShellWord, except that each
// unresolvable part is replaced in place with "$" instead of discarding
// the whole word. Literal option prefixes (such as -i"$EXT", --in-place="$EXT",
// -C"$N", or -e"$PAT") and trailing literal skill folders (such as
// "$HOME/.claude/skills/foo/SKILL.md" -> "$/.claude/skills/foo/SKILL.md")
// are both preserved, while the "$" keeps skillNameFromPath from reading
// the file on disk.
func evalShellOperand(w *syntax.Word, vars map[string]string) string {
	var b strings.Builder
	evalShellOperandParts(&b, w.Parts, vars, false)
	return b.String()
}

func evalShellOperandParts(b *strings.Builder, parts []syntax.WordPart, vars map[string]string, inDblQuote bool) {
	for _, part := range parts {
		if dq, ok := part.(*syntax.DblQuoted); ok && !dq.Dollar {
			evalShellOperandParts(b, dq.Parts, vars, true)
			continue
		}
		s, ok := evalShellWordParts([]syntax.WordPart{part}, vars, inDblQuote)
		if !ok {
			b.WriteString("$")
			continue
		}
		b.WriteString(s)
	}
}

// wordIsPure reports whether w consists solely of literals, ordinary
// single/double quotes, and simple $NAME/${NAME} parameter expansions,
// with no command/process/arithmetic substitutions, slices, indices,
// indirect expansions, or assignment operators.
func wordIsPure(w *syntax.Word) bool {
	if w == nil {
		return true
	}
	return wordPartsArePure(w.Parts)
}

func wordPartsArePure(parts []syntax.WordPart) bool {
	for _, part := range parts {
		switch v := part.(type) {
		case *syntax.Lit, *syntax.SglQuoted:
			// Ordinary literals and single-quoted strings (including ANSI-C
			// $'...') cannot mutate shell variables or fail.
		case *syntax.DblQuoted:
			if v.Dollar || !wordPartsArePure(v.Parts) {
				return false
			}
		case *syntax.ParamExp:
			if !isSimpleParamExp(v) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func evalShellWord(w *syntax.Word, vars map[string]string) (string, bool) {
	if w == nil {
		return "", true
	}
	return evalShellWordParts(w.Parts, vars, false)
}

func evalShellWordParts(parts []syntax.WordPart, vars map[string]string, inDblQuote bool) (string, bool) {
	var b strings.Builder
	for _, part := range parts {
		switch v := part.(type) {
		case *syntax.Lit:
			b.WriteString(unescapeShellLit(v.Value, inDblQuote))
		case *syntax.SglQuoted:
			if v.Dollar {
				s, err := expand.Literal(nil, &syntax.Word{Parts: []syntax.WordPart{v}})
				if err != nil {
					return "", false
				}
				b.WriteString(s)
				continue
			}
			b.WriteString(v.Value)
		case *syntax.DblQuoted:
			if v.Dollar {
				return "", false
			}
			s, ok := evalShellWordParts(v.Parts, vars, true)
			if !ok {
				return "", false
			}
			b.WriteString(s)
		case *syntax.ParamExp:
			if !isSimpleParamExp(v) {
				return "", false
			}
			val, found := vars[v.Param.Value]
			if !found {
				return "", false
			}
			b.WriteString(val)
		default:
			return "", false
		}
	}
	return b.String(), true
}

func isSimpleParamExp(p *syntax.ParamExp) bool {
	return p.Param != nil &&
		isShellVarName(p.Param.Value) &&
		!p.Excl && !p.Length && !p.Width && !p.IsSet &&
		p.Index == nil && p.Slice == nil && p.Repl == nil &&
		p.Exp == nil && p.Names == 0 && p.NestedParam == nil &&
		len(p.Modifiers) == 0
}

func unescapeShellLit(s string, inDblQuote bool) string {
	if !strings.ContainsRune(s, '\\') {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			next := s[i+1]
			if next == '\n' {
				i++
				continue
			}
			if next == '\r' && i+2 < len(s) && s[i+2] == '\n' {
				i += 2
				continue
			}
			if inDblQuote {
				if isDoubleQuotedShellEscape(next) {
					b.WriteByte(next)
					i++
					continue
				}
			} else if isUnquotedShellEscape(next) {
				b.WriteByte(next)
				i++
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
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

func skillPathsFromTokens(tokens []string) []string {
	if len(tokens) == 0 {
		return nil
	}
	args := tokens[1:]
	verb := commandVerb(tokens[0])
	switch verb {
	case "grep", "rg":
		return skillPathsFromSearchArgs(verb, args)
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
func skillPathsFromSearchArgs(verb string, args []string) []string {
	return skillFilePaths(searchFileOperands(verb, args))
}

func isSearchShortValueFlag(verb string, c byte) bool {
	switch verb {
	case "rg":
		switch c {
		case 'A', 'B', 'C', 'E', 'M', 'd', 'e', 'f', 'g', 'j', 'm', 'r', 't', 'T':
			return true
		}
	default: // grep
		switch c {
		case 'A', 'B', 'C', 'D', 'd', 'e', 'f', 'm':
			return true
		}
	}
	return false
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
			// Each JSON string in a file-read tool's input is a single
			// unescaped value. Validate it whole as a path and never
			// rescan rejected strings for whitespace-delimited suffixes
			// (which would turn "/skills/has space/SKILL.md" into "space"
			// or "$ROOT/has space/foo/SKILL.md" into "foo").
			if name := skillNameFromPath(ctx, t, baseDir); name != "" {
				found = name
				return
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
	if path == "" || skillPathIsGlob(path) || !isSkillMarkdownPath(path) {
		return ""
	}
	if skillPathHasShellExpansion(path) {
		// An expansion before the skill folder, as in
		// "$HOME/.claude/skills/foo/SKILL.md", leaves the folder name
		// intact. The file cannot be located, so name the skill from the
		// folder without reading frontmatter or caching.
		if skillFolderHasShellExpansion(path) {
			return ""
		}
		return validateSkillName(skillNameFromParentDir(path))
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
	if cached, ok := skillNameByPath.load(clean); ok {
		return cached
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
		skillNameByPath.store(clean, name)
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
	if isWindowsAbsPath(path) {
		// Do not join a Windows drive or UNC path onto a Unix baseDir.
		return path, false
	}
	if baseDir = expandSkillHome(strings.TrimSpace(baseDir)); filepath.IsAbs(baseDir) {
		return filepath.Join(baseDir, path), true
	}
	return path, false
}

func isWindowsAbsPath(p string) bool {
	if len(p) >= 3 && isWindowsDriveRoot(p[:2]) && (p[2] == '/' || p[2] == '\\') {
		return true
	}
	return strings.HasPrefix(p, `\\`)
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

// skillFolderHasShellExpansion reports whether an expansion can reach the
// folder that names the skill. Command substitutions and backticks may
// contain slashes, so any of them makes the folder boundary unreliable.
// "${a/b/c}/SKILL.md" leaves "c}" as the folder, which the brace rejects.
func skillFolderHasShellExpansion(path string) bool {
	if strings.Contains(path, "$(") || strings.ContainsRune(path, '`') {
		return true
	}
	slashed := strings.ReplaceAll(path, "\\", "/")
	if idx := strings.IndexAny(slashed, "$`"); idx >= 0 && slices.Contains(strings.Split(slashed[idx:], "/"), "..") {
		return true
	}
	dir := pathpkg.Dir(pathpkg.Clean(slashed))
	return strings.ContainsAny(pathpkg.Base(dir), "${}")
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
	return parseSkillFrontmatterName(string(b), 0)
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
