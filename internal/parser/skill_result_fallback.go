package parser

import (
	"encoding/json/v2"
	pathpkg "path"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/tidwall/gjson"
	"mvdan.cc/sh/v3/syntax"
)

const (
	maxFrontmatterLines         = 128
	maxSessionSkillCacheEntries = 512
)

// boundedSkillCache is a concurrency-safe bounded string cache used for
// process-wide local filesystem frontmatter lookups so long-running
// daemons cannot grow memory without bound.
type boundedSkillCache struct {
	mu         sync.RWMutex
	entries    map[string]string
	maxEntries int
}

func (c *boundedSkillCache) load(key string) (string, bool) {
	c.mu.RLock()
	val, ok := c.entries[key]
	c.mu.RUnlock()
	return val, ok
}

func (c *boundedSkillCache) store(key, val string) {
	if key == "" || val == "" {
		return
	}
	c.mu.Lock()
	if c.entries == nil {
		c.entries = make(map[string]string)
	}
	if _, exists := c.entries[key]; !exists && c.maxEntries > 0 && len(c.entries) >= c.maxEntries {
		clear(c.entries)
	}
	c.entries[key] = val
	c.mu.Unlock()
}

// SkillResultCache caches skill names inferred from paired tool-result
// frontmatter within a single session, keyed by normalized concrete
// SKILL.md path. Scoping the cache to one session keeps parsing
// deterministic and prevents cross-host or cross-tenant leakage while
// avoiding repeated frontmatter parsing and recovering names for
// follow-up reads of the same path (such as grep, tail, or offset reads)
// whose outputs omit frontmatter.
type SkillResultCache struct {
	byPath map[string]string
}

// Len reports how many concrete SKILL.md paths are cached for this session.
func (c *SkillResultCache) Len() int {
	if c == nil {
		return 0
	}
	return len(c.byPath)
}

// LookupForToolCall returns a cached skill name for a SKILL.md read tool
// call whose normalized concrete path was already resolved from another
// tool result in this session.
func (c *SkillResultCache) LookupForToolCall(toolName, inputJSON string) string {
	if c == nil || len(c.byPath) == 0 || !strings.Contains(inputJSON, "SKILL.md") {
		return ""
	}
	key := SkillReadCacheKey(toolName, inputJSON)
	if key == "" {
		return ""
	}
	return c.byPath[key]
}

// ResolveToolCall infers a skill name from the paired tool result when
// toolName/inputJSON represents a single-file SKILL.md read whose skill
// name could not be determined statically (e.g. Nix writeTextDir
// /nix/store/<hash>-SKILL.md/SKILL.md or an unresolved shell variable
// read such as `cat "$p/SKILL.md"`).
func (c *SkillResultCache) ResolveToolCall(toolName, inputJSON, resultContent string) string {
	name, _ := c.ResolveToolCallWithKey(toolName, inputJSON, resultContent)
	return name
}

// ResolveToolCallWithKey is like ResolveToolCall and also returns the
// normalized concrete SKILL.md cache key (when non-empty) so streaming
// sinks can backfill earlier reads of the same path in the session.
func (c *SkillResultCache) ResolveToolCallWithKey(
	toolName, inputJSON, resultContent string,
) (name, cacheKey string) {
	if !strings.Contains(inputJSON, "SKILL.md") {
		return "", ""
	}
	cand := skillReadCandidateFromToolCall(toolName, inputJSON)
	if !cand.ok {
		return "", ""
	}
	if cand.cacheKey != "" && c != nil {
		if cached, ok := c.byPath[cand.cacheKey]; ok {
			return cached, cand.cacheKey
		}
	}
	if !cand.allowResultFrontmatter || resultContent == "" {
		return "", cand.cacheKey
	}
	name = skillNameFromToolResult(resultContent)
	if name == "" {
		return "", cand.cacheKey
	}
	if cand.cacheKey != "" && c != nil {
		c.store(cand.cacheKey, name)
	}
	return name, cand.cacheKey
}

func (c *SkillResultCache) store(key, name string) {
	if key == "" || name == "" {
		return
	}
	if c.byPath == nil {
		c.byPath = make(map[string]string)
	}
	if _, exists := c.byPath[key]; exists || len(c.byPath) < maxSessionSkillCacheEntries {
		c.byPath[key] = name
	}
}

// SkillReadCacheKey returns the normalized concrete SKILL.md path for a
// single-file SKILL.md read tool call, or "" when the call is not a
// concrete single-file SKILL.md read.
func SkillReadCacheKey(toolName, inputJSON string) string {
	if !strings.Contains(inputJSON, "SKILL.md") {
		return ""
	}
	cand := skillReadCandidateFromToolCall(toolName, inputJSON)
	if !cand.ok {
		return ""
	}
	return cand.cacheKey
}

// IsSkillToolResultErrorStatus reports whether a tool result status marks
// a failed invocation whose output should not be parsed as SKILL.md
// frontmatter.
func IsSkillToolResultErrorStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "error", "errored", "failed", "aborted", "cancelled", "canceled":
		return true
	default:
		return false
	}
}

type skillReadCandidate struct {
	ok                     bool
	allowResultFrontmatter bool
	cacheKey               string
}

func skillReadCandidateFromToolCall(toolName, inputJSON string) skillReadCandidate {
	if isCursorSkillReadTool(toolName) {
		return skillReadCandidateFromJSON(inputJSON)
	}
	if isCodexShellTool(toolName) {
		cmd := skillCommandFromInput(inputJSON)
		if !strings.Contains(cmd, "SKILL.md") {
			return skillReadCandidate{}
		}
		return skillReadCandidateFromShell(cmd, skillBaseDirFromInput(inputJSON))
	}
	return skillReadCandidate{}
}

func skillReadCandidateFromJSON(inputJSON string) skillReadCandidate {
	trimmed := strings.TrimSpace(inputJSON)
	if trimmed == "" {
		return skillReadCandidate{}
	}
	baseDir := skillBaseDirFromInput(trimmed)
	var paths []string
	var sawPiURI bool
	allowFrontmatter := true

	if !gjson.Valid(trimmed) {
		paths = skillPathsFromText(trimmed)
	} else {
		g := gjson.Parse(trimmed)
		for _, key := range []string{"offset", "start_line", "startLine"} {
			if field := g.Get(key); field.Exists() && field.Int() > 1 {
				allowFrontmatter = false
				break
			}
		}
		var v any
		if err := json.Unmarshal([]byte(trimmed), &v); err != nil {
			return skillReadCandidate{}
		}
		var walk func(any)
		walk = func(x any) {
			switch t := x.(type) {
			case string:
				s := strings.TrimSpace(t)
				if isPiSkillURI(s) {
					sawPiURI = true
					return
				}
				if isSkillMarkdownPath(s) {
					paths = append(paths, s)
				}
			case []any:
				for _, item := range t {
					walk(item)
				}
			case map[string]any:
				for _, item := range t {
					walk(item)
				}
			}
		}
		walk(v)
	}

	if sawPiURI || len(paths) == 0 {
		return skillReadCandidate{}
	}
	var unique string
	for _, p := range paths {
		if skillPathIsGlob(p) {
			return skillReadCandidate{}
		}
		norm := strings.ReplaceAll(strings.TrimSpace(p), "\\", "/")
		if unique == "" {
			unique = norm
		} else if unique != norm {
			return skillReadCandidate{}
		}
	}
	return skillReadCandidate{
		ok:                     true,
		allowResultFrontmatter: allowFrontmatter,
		cacheKey:               normalizeSkillCachePath(unique, baseDir),
	}
}

type shellSkillRead struct {
	path             string
	allowFrontmatter bool
}

type shellSkillCollector struct {
	found     *shellSkillRead
	ambiguous bool
}

func (c *shellSkillCollector) record(r shellSkillRead) {
	if c.ambiguous {
		return
	}
	if c.found == nil {
		copyRead := r
		c.found = &copyRead
		return
	}
	// Multiple SKILL.md reads in one command are ambiguous unless they
	// refer to the exact same concrete path (never unresolved "$/SKILL.md").
	if skillPathHasShellExpansion(c.found.path) || skillPathHasShellExpansion(r.path) ||
		normalizeRawSkillPath(c.found.path) != normalizeRawSkillPath(r.path) {
		c.ambiguous = true
		c.found = nil
		return
	}
	// If the same path is read twice, keep frontmatter eligibility only if
	// the first read was already eligible.
	if !c.found.allowFrontmatter {
		c.found.allowFrontmatter = false
	}
}

func skillReadCandidateFromShell(cmd, baseDir string) skillReadCandidate {
	var col shellSkillCollector
	var vars map[string]string
	prefixActive := true
	priorOutput := false

	for stmt, err := range syntax.NewParser(syntax.Variant(syntax.LangBash)).StmtsSeq(strings.NewReader(cmd)) {
		if err != nil {
			break
		}
		if prefixActive {
			if nextVars, consumed := consumePureAssignStmt(stmt, vars); consumed {
				vars = nextVars
				continue
			}
			if stmtIsLeadingAndChain(stmt) {
				bin := stmt.Cmd.(*syntax.BinaryCmd)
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
					continue
				}
				if stmtProducesNoStdout(chain[i]) {
					vars = nil
					prefixActive = false
					i++
				} else if len(vars) > 0 && stmtIsSimpleReadOrPipe(chain[i]) {
					col.collectStmt(chain[i], vars, priorOutput, false)
					vars = nil
					prefixActive = false
					priorOutput = true
					i++
				} else {
					vars = nil
					prefixActive = false
				}
				for ; i < len(chain); i++ {
					if stmtProducesNoStdout(chain[i]) {
						continue
					}
					col.collectStmt(chain[i], nil, priorOutput, false)
					priorOutput = true
				}
				continue
			}
			if stmtProducesNoStdout(stmt) {
				vars = nil
				prefixActive = false
				continue
			}
			if len(vars) > 0 && stmtIsSimpleReadOrPipe(stmt) {
				col.collectStmt(stmt, vars, priorOutput, false)
				vars = nil
				prefixActive = false
				priorOutput = true
				continue
			}
			vars = nil
			prefixActive = false
		}
		if stmtProducesNoStdout(stmt) {
			continue
		}
		col.collectStmt(stmt, nil, priorOutput, false)
		priorOutput = true
	}

	if col.ambiguous || col.found == nil || skillPathIsGlob(col.found.path) {
		return skillReadCandidate{}
	}
	return skillReadCandidate{
		ok:                     true,
		allowResultFrontmatter: col.found.allowFrontmatter,
		cacheKey:               normalizeSkillCachePath(col.found.path, baseDir),
	}
}

func stmtIsLeadingAndChain(stmt *syntax.Stmt) bool {
	if stmt == nil || stmt.Background || stmt.Negated || len(stmt.Redirs) > 0 {
		return false
	}
	bin, ok := stmt.Cmd.(*syntax.BinaryCmd)
	return ok && bin.Op == syntax.AndStmt
}

func stmtIsSimpleReadOrPipe(stmt *syntax.Stmt) bool {
	if stmt == nil || redirsHaveSideEffect(stmt.Redirs) {
		return false
	}
	switch cmd := stmt.Cmd.(type) {
	case *syntax.CallExpr:
		if len(cmd.Args) == 0 || len(cmd.Assigns) > 0 {
			return false
		}
		for _, arg := range cmd.Args {
			if !wordIsPure(arg) {
				return false
			}
		}
		return true
	case *syntax.BinaryCmd:
		if cmd.Op != syntax.Pipe && cmd.Op != syntax.PipeAll {
			return false
		}
		return stmtIsSimpleReadOrPipe(cmd.X) || stmtIsSimpleReadOrPipe(cmd.Y)
	default:
		return false
	}
}

func stmtProducesNoStdout(stmt *syntax.Stmt) bool {
	if stmt == nil || stmt.Background || len(stmt.Redirs) > 0 {
		return false
	}
	switch cmd := stmt.Cmd.(type) {
	case *syntax.TestClause:
		return true
	case *syntax.CallExpr:
		if len(cmd.Args) == 0 {
			return true
		}
		verb, ok := evalShellWord(cmd.Args[0], nil)
		if !ok {
			return false
		}
		switch commandVerb(verb) {
		case "cd", "test", "[", "export", "unset", "set", "shopt", "true", "false", ":":
			return true
		}
	}
	return false
}

func (c *shellSkillCollector) collectStmt(
	stmt *syntax.Stmt, vars map[string]string, priorOutput, inLoop bool,
) {
	if stmt == nil || c.ambiguous {
		return
	}
	switch cmd := stmt.Cmd.(type) {
	case *syntax.FuncDecl:
		return
	case *syntax.ForClause:
		for _, s := range cmd.Do {
			c.collectStmt(s, nil, true, true)
		}
	case *syntax.WhileClause:
		for _, s := range cmd.Cond {
			c.collectStmt(s, nil, true, true)
		}
		for _, s := range cmd.Do {
			c.collectStmt(s, nil, true, true)
		}
	case *syntax.CallExpr:
		if len(cmd.Args) == 0 {
			return
		}
		c.collectCall(cmd, stmt.Redirs, vars, priorOutput, inLoop)
	case *syntax.BinaryCmd:
		if cmd.Op == syntax.Pipe || cmd.Op == syntax.PipeAll {
			stages := flattenPipeStages(stmt)
			c.collectPipeline(stages, vars, priorOutput, inLoop)
			return
		}
		if cmd.Op == syntax.AndStmt {
			chain := flattenAndChain(cmd)
			po := priorOutput
			for _, seg := range chain {
				if stmtProducesNoStdout(seg) {
					continue
				}
				c.collectStmt(seg, nil, po, inLoop)
				po = true
			}
			return
		}
		c.collectStmt(cmd.X, nil, true, inLoop)
		c.collectStmt(cmd.Y, nil, true, inLoop)
	case *syntax.IfClause:
		c.collectIfClause(cmd, priorOutput, inLoop)
	case *syntax.Subshell:
		c.collectStmts(cmd.Stmts, priorOutput, inLoop)
	case *syntax.Block:
		c.collectStmts(cmd.Stmts, priorOutput, inLoop)
	case *syntax.CaseClause:
		for _, item := range cmd.Items {
			c.collectStmts(item.Stmts, true, inLoop)
		}
	}
}

func (c *shellSkillCollector) collectIfClause(ifClause *syntax.IfClause, priorOutput, inLoop bool) {
	if ifClause == nil {
		return
	}
	po := priorOutput
	for _, s := range ifClause.Cond {
		if !stmtProducesNoStdout(s) {
			c.collectStmt(s, nil, po, inLoop)
			po = true
		}
	}
	c.collectStmts(ifClause.Then, po, inLoop)
	if ifClause.Else != nil {
		c.collectIfClause(ifClause.Else, po, inLoop)
	}
}

func (c *shellSkillCollector) collectStmts(stmts []*syntax.Stmt, priorOutput, inLoop bool) {
	po := priorOutput
	for _, s := range stmts {
		if stmtProducesNoStdout(s) {
			continue
		}
		c.collectStmt(s, nil, po, inLoop)
		po = true
	}
}

func flattenPipeStages(stmt *syntax.Stmt) []*syntax.Stmt {
	stages := make([]*syntax.Stmt, 0, 2)
	var walk func(*syntax.Stmt)
	walk = func(s *syntax.Stmt) {
		if s != nil {
			if b, ok := s.Cmd.(*syntax.BinaryCmd); ok && (b.Op == syntax.Pipe || b.Op == syntax.PipeAll) {
				walk(b.X)
				walk(b.Y)
				return
			}
		}
		stages = append(stages, s)
	}
	walk(stmt)
	return stages
}

func (c *shellSkillCollector) collectPipeline(
	stages []*syntax.Stmt, vars map[string]string, priorOutput, inLoop bool,
) {
	if len(stages) == 0 {
		return
	}
	// Downstream stages keep frontmatter intact only when every stage after
	// stage 0 is a frontmatter-preserving filter (head, cat, less, more, nl,
	// or non-in-place sed) with no extra file operands or stdout redirects.
	preservesFrontmatter := true
	for _, stage := range stages[1:] {
		if !pipeStagePreservesFrontmatter(stage) {
			preservesFrontmatter = false
			break
		}
	}
	for idx, stage := range stages {
		stageVars := vars
		if idx > 0 && !stmtIsSimpleReadOrPipe(stage) {
			stageVars = nil
		}
		stagePriorOutput := priorOutput || idx > 0 || !preservesFrontmatter
		c.collectStmt(stage, stageVars, stagePriorOutput, inLoop)
	}
}

func pipeStagePreservesFrontmatter(stmt *syntax.Stmt) bool {
	if stmt == nil || redirsRedirectStdout(stmt.Redirs) {
		return false
	}
	call, ok := stmt.Cmd.(*syntax.CallExpr)
	if !ok || len(call.Args) == 0 {
		return false
	}
	verbRaw, ok := evalShellWord(call.Args[0], nil)
	if !ok {
		return false
	}
	verb := commandVerb(verbRaw)
	switch verb {
	case "cat", "head", "less", "more", "nl", "sed":
	default:
		return false
	}
	tokens := make([]string, len(call.Args)-1)
	for i := 1; i < len(call.Args); i++ {
		if val, ok := evalShellWord(call.Args[i], nil); ok {
			tokens[i-1] = val
		} else {
			tokens[i-1] = "$"
		}
	}
	if verb == "sed" {
		if sedWritesInPlace(tokens) {
			return false
		}
		files, skipsLineOne := sedFileOperands(tokens)
		return !skipsLineOne && len(files) == 0
	}
	files := shellReadFileOperands(verb, tokens)
	return len(files) == 0
}

func (c *shellSkillCollector) collectCall(
	cmd *syntax.CallExpr, redirs []*syntax.Redirect,
	vars map[string]string, priorOutput, inLoop bool,
) {
	if len(cmd.Args) == 0 {
		return
	}
	if vars != nil && (len(cmd.Assigns) > 0 || redirsHaveSideEffect(redirs)) {
		vars = nil
	} else if vars != nil {
		for _, arg := range cmd.Args {
			if !wordIsPure(arg) {
				vars = nil
				break
			}
		}
	}
	verbRaw, ok := evalShellWord(cmd.Args[0], vars)
	if !ok {
		return
	}
	verb := commandVerb(verbRaw)
	switch verb {
	case "cat", "head", "tail", "less", "more", "grep", "rg", "sed":
	default:
		return
	}

	args := make([]string, len(cmd.Args)-1)
	for i := 1; i < len(cmd.Args); i++ {
		if val, ok := evalShellWord(cmd.Args[i], vars); ok {
			args[i-1] = val
		} else if wordEndsWithSkillMD(cmd.Args[i]) {
			args[i-1] = "$/SKILL.md"
		} else {
			args[i-1] = "$"
		}
	}
	var files []string
	skipsLineOne := false
	if verb == "sed" {
		if sedWritesInPlace(args) {
			return
		}
		files, skipsLineOne = sedFileOperands(args)
	} else {
		files = shellReadFileOperands(verb, args)
	}
	for _, r := range redirs {
		if r.Op == syntax.RdrIn && r.Word != nil {
			if val, ok := evalShellWord(r.Word, vars); ok {
				files = append(files, val)
			} else if wordEndsWithSkillMD(r.Word) {
				files = append(files, "$/SKILL.md")
			} else {
				files = append(files, "$")
			}
		}
	}

	var skillPaths []string
	otherFiles := 0
	for _, f := range files {
		if isSkillMarkdownPath(strings.TrimSpace(f)) {
			skillPaths = append(skillPaths, f)
		} else {
			otherFiles++
		}
	}
	if len(skillPaths) == 0 {
		return
	}
	if inLoop || len(skillPaths) > 1 {
		c.ambiguous = true
		c.found = nil
		return
	}

	allowFrontmatter := !priorOutput &&
		!skipsLineOne &&
		otherFiles == 0 &&
		!redirsRedirectStdout(redirs) &&
		isFrontmatterReadVerb(verb)

	c.record(shellSkillRead{
		path:             skillPaths[0],
		allowFrontmatter: allowFrontmatter,
	})
}

func isFrontmatterReadVerb(verb string) bool {
	switch verb {
	case "cat", "head", "less", "more", "sed":
		return true
	default:
		return false
	}
}

func redirsRedirectStdout(redirs []*syntax.Redirect) bool {
	for _, r := range redirs {
		switch r.Op {
		case syntax.RdrAll, syntax.AppAll, syntax.RdrAllClob, syntax.AppAllClob:
			return true
		case syntax.RdrOut, syntax.AppOut, syntax.RdrClob, syntax.AppClob, syntax.RdrInOut, syntax.DplOut:
			if r.N == nil || r.N.Value == "1" {
				return true
			}
		case syntax.RdrIn, syntax.DplIn, syntax.Hdoc, syntax.DashHdoc, syntax.WordHdoc:
		}
	}
	return false
}

// shellReadFileOperands returns all file operands (excluding options, option
// values, and search/sed scripts) for a read command.
func shellReadFileOperands(verb string, args []string) []string {
	switch verb {
	case "grep", "rg":
		return searchFileOperands(verb, args)
	case "sed":
		files, _ := sedFileOperands(args)
		return files
	case "head", "tail":
		return headTailFileOperands(args)
	case "nl":
		return nlFileOperands(args)
	default: // cat, less, more
		var files []string
		endOfFlags := false
		for _, arg := range args {
			if !endOfFlags && arg == "--" {
				endOfFlags = true
				continue
			}
			if !endOfFlags && arg != "-" && strings.HasPrefix(arg, "-") {
				continue
			}
			files = append(files, arg)
		}
		return files
	}
}

func searchFileOperands(verb string, args []string) []string {
	var files []string
	patternSeen := false
	endOfFlags := false
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if !endOfFlags && arg == "--" {
			endOfFlags = true
			continue
		}
		if !endOfFlags && arg != "-" && strings.HasPrefix(arg, "-") {
			if strings.HasPrefix(arg, "--") {
				flag, _, hasValue := strings.Cut(arg, "=")
				if flag == "--regexp" || flag == "--file" {
					patternSeen = true
				}
				if !hasValue && searchLongValueFlags[flag] {
					i++
				}
				continue
			}
			for j := 1; j < len(arg); j++ {
				ch := arg[j]
				if ch == 'e' || ch == 'f' {
					patternSeen = true
				}
				if isSearchShortValueFlag(verb, ch) {
					if j == len(arg)-1 {
						i++
					}
					break
				}
			}
			continue
		}
		if !patternSeen {
			patternSeen = true
			continue
		}
		files = append(files, arg)
	}
	return files
}

func sedFileOperands(args []string) (files []string, skipsLineOne bool) {
	scriptSeen := false
	endOfFlags := false
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if !endOfFlags && arg == "--" {
			endOfFlags = true
			continue
		}
		if !endOfFlags && arg != "-" && strings.HasPrefix(arg, "-") {
			if strings.HasPrefix(arg, "--") {
				flag, val, hasValue := strings.Cut(arg, "=")
				if flag == "--expression" || flag == "--file" {
					scriptSeen = true
					if flag == "--expression" {
						if hasValue && sedScriptSkipsLineOne(val) {
							skipsLineOne = true
						} else if !hasValue && i+1 < len(args) && sedScriptSkipsLineOne(args[i+1]) {
							skipsLineOne = true
						}
					}
					if !hasValue {
						i++
					}
				} else if !hasValue && flag == "--line-length" {
					i++
				}
				continue
			}
			for j := 1; j < len(arg); j++ {
				ch := arg[j]
				if ch == 'e' || ch == 'f' {
					scriptSeen = true
					if ch == 'e' {
						var expr string
						if j == len(arg)-1 && i+1 < len(args) {
							expr = args[i+1]
						} else if j < len(arg)-1 {
							expr = arg[j+1:]
						}
						if sedScriptSkipsLineOne(expr) {
							skipsLineOne = true
						}
					}
					if j == len(arg)-1 {
						i++
					}
					break
				}
				if ch == 'l' {
					if j == len(arg)-1 {
						i++
					}
					break
				}
			}
			continue
		}
		if !scriptSeen {
			scriptSeen = true
			if sedScriptSkipsLineOne(arg) {
				skipsLineOne = true
			}
			continue
		}
		files = append(files, arg)
	}
	return files, skipsLineOne
}

// sedScriptSkipsLineOne reports whether a simple sed address script skips
// line 1 (such as "50,80p", "100,$p", "50p", or "1,10d"), so mid-file
// excerpts are not misread as YAML frontmatter.
func sedScriptSkipsLineOne(script string) bool {
	s := strings.TrimSpace(script)
	if s == "" {
		return false
	}
	i := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	if i == 0 || i > 9 {
		return false
	}
	startLine, err := strconv.Atoi(s[:i])
	if err != nil {
		return false
	}
	rest := s[i:]
	if startLine > 1 && (strings.HasPrefix(rest, ",") || strings.HasPrefix(rest, "p")) {
		return true
	}
	if startLine == 1 && strings.HasPrefix(rest, ",") {
		j := 1
		for j < len(rest) && rest[j] >= '0' && rest[j] <= '9' {
			j++
		}
		if j < len(rest) && rest[j] == 'd' {
			return true
		}
	}
	return false
}

func headTailFileOperands(args []string) []string {
	var files []string
	endOfFlags := false
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if !endOfFlags && arg == "--" {
			endOfFlags = true
			continue
		}
		if !endOfFlags && arg != "-" && strings.HasPrefix(arg, "-") {
			if strings.HasPrefix(arg, "--") {
				flag, _, hasValue := strings.Cut(arg, "=")
				if !hasValue && (flag == "--lines" || flag == "--bytes" || flag == "--sleep-interval" || flag == "--pid") {
					i++
				}
				continue
			}
			for j := 1; j < len(arg); j++ {
				ch := arg[j]
				if ch == 'n' || ch == 'c' || ch == 's' {
					if j == len(arg)-1 {
						i++
					}
					break
				}
			}
			continue
		}
		files = append(files, arg)
	}
	return files
}

func nlFileOperands(args []string) []string {
	var files []string
	endOfFlags := false
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if !endOfFlags && arg == "--" {
			endOfFlags = true
			continue
		}
		if !endOfFlags && arg != "-" && strings.HasPrefix(arg, "-") {
			if strings.HasPrefix(arg, "--") {
				flag, _, hasValue := strings.Cut(arg, "=")
				switch flag {
				case "--body-numbering", "--section-delimiter", "--footer-numbering",
					"--header-numbering", "--line-increment", "--join-blank-lines",
					"--number-format", "--number-separator", "--starting-line-number",
					"--number-width":
					if !hasValue {
						i++
					}
				}
				continue
			}
			for j := 1; j < len(arg); j++ {
				switch arg[j] {
				case 'b', 'd', 'f', 'h', 'i', 'l', 'n', 's', 'v', 'w':
					if j == len(arg)-1 {
						i++
					}
					j = len(arg) // break outer short-option scan
				}
			}
			continue
		}
		files = append(files, arg)
	}
	return files
}

// wordEndsWithSkillMD reports whether an unresolved shell word ends with a
// literal "/SKILL.md" or "\SKILL.md" suffix and contains no unquoted glob
// metacharacters, so commands like `cat "$p/SKILL.md"` are recognized as
// single-file SKILL.md reads while `cat "$DIR/*/SKILL.md"` is rejected.
func wordEndsWithSkillMD(w *syntax.Word) bool {
	if w == nil || len(w.Parts) == 0 || wordHasGlobLiteral(w.Parts) {
		return false
	}
	tail := trailingLiteralText(w.Parts)
	return strings.HasSuffix(tail, "/SKILL.md") || strings.HasSuffix(tail, `\SKILL.md`)
}

func wordHasGlobLiteral(parts []syntax.WordPart) bool {
	for _, part := range parts {
		switch v := part.(type) {
		case *syntax.Lit:
			if skillPathIsGlob(v.Value) {
				return true
			}
		case *syntax.SglQuoted:
			if skillPathIsGlob(v.Value) {
				return true
			}
		case *syntax.DblQuoted:
			if wordHasGlobLiteral(v.Parts) {
				return true
			}
		}
	}
	return false
}

func trailingLiteralText(parts []syntax.WordPart) string {
	var b strings.Builder
	for _, part := range slices.Backward(parts) {
		switch v := part.(type) {
		case *syntax.Lit:
			s := unescapeShellLit(v.Value, false)
			b.WriteString(reverseString(s))
		case *syntax.SglQuoted:
			if v.Dollar {
				return reverseString(b.String())
			}
			b.WriteString(reverseString(v.Value))
		case *syntax.DblQuoted:
			sub := trailingDblQuotedLiteral(v.Parts)
			b.WriteString(reverseString(sub))
			if len(sub) == 0 || !allPartsLiteral(v.Parts) {
				return reverseString(b.String())
			}
		default:
			return reverseString(b.String())
		}
	}
	return reverseString(b.String())
}

func trailingDblQuotedLiteral(parts []syntax.WordPart) string {
	var b strings.Builder
	for _, part := range slices.Backward(parts) {
		lit, ok := part.(*syntax.Lit)
		if !ok {
			break
		}
		b.WriteString(reverseString(unescapeShellLit(lit.Value, true)))
	}
	return reverseString(b.String())
}

func allPartsLiteral(parts []syntax.WordPart) bool {
	for _, part := range parts {
		if _, ok := part.(*syntax.Lit); !ok {
			return false
		}
	}
	return true
}

func reverseString(s string) string {
	if len(s) <= 1 {
		return s
	}
	b := []byte(s)
	for i, j := 0, len(b)-1; i < j; i, j = i+1, j-1 {
		b[i], b[j] = b[j], b[i]
	}
	return string(b)
}

func normalizeRawSkillPath(p string) string {
	return pathpkg.Clean(strings.ReplaceAll(strings.TrimSpace(p), "\\", "/"))
}

// normalizeSkillCachePath returns a canonical absolute cache key for a
// concrete SKILL.md path, or "" when the path is unresolved, a glob, a
// skill:// URI, or an unanchored relative path.
func normalizeSkillCachePath(rawPath, baseDir string) string {
	p := strings.TrimSpace(rawPath)
	if p == "" || skillPathIsGlob(p) || skillPathHasShellExpansion(p) || isPiSkillURI(p) || !isSkillMarkdownPath(p) {
		return ""
	}
	slashed := strings.ReplaceAll(p, "\\", "/")
	if strings.HasPrefix(slashed, "/") || strings.HasPrefix(slashed, "~/") || isWindowsAbsPath(p) {
		return pathpkg.Clean(slashed)
	}
	base := strings.TrimSpace(baseDir)
	if base == "" {
		return ""
	}
	baseSlashed := strings.ReplaceAll(base, "\\", "/")
	if strings.HasPrefix(baseSlashed, "/") || strings.HasPrefix(baseSlashed, "~/") || isWindowsAbsPath(base) {
		return pathpkg.Clean(baseSlashed + "/" + slashed)
	}
	return ""
}

// skillNameFromToolResult unwraps common tool-result envelopes (Codex
// exec_command/shell_command headers, legacy JSON shell results, OpenCode
// <file>/<content> wrappers, and 1-based line-number prefixes) and extracts
// a validated YAML frontmatter name from the start of a SKILL.md file.
func skillNameFromToolResult(resultContent string) string {
	body, ok := unwrapToolResultBody(resultContent)
	if !ok || body == "" {
		return ""
	}
	return strings.Clone(validateSkillName(parseSkillFrontmatterName(body)))
}

func unwrapToolResultBody(raw string) (string, bool) {
	body := strings.TrimPrefix(raw, "\ufeff")
	trimmed := strings.TrimSpace(body)
	if trimmed == "" {
		return "", false
	}

	// Legacy Codex shell output JSON wrapper: {"output":"...","metadata":{"exit_code":0}}
	if strings.HasPrefix(trimmed, "{") && gjson.Valid(trimmed) {
		if ec := gjson.Get(trimmed, "metadata.exit_code"); ec.Exists() && ec.Int() != 0 {
			return "", false
		}
		if ec := gjson.Get(trimmed, "exit_code"); ec.Exists() && ec.Int() != 0 {
			return "", false
		}
		if out := gjson.Get(trimmed, "output"); out.Exists() && out.Type == gjson.String {
			body = strings.TrimPrefix(out.Str, "\ufeff")
		}
	}

	// Codex exec_command / shell_command / custom_tool_call_output text envelope.
	if hasCodexOutputHeader(body) {
		unwrapped, ok := unwrapCodexTextOutput(body)
		if !ok {
			return "", false
		}
		body = unwrapped
	}

	// Strip leading XML tags emitted by OpenCode / read-file wrappers
	// (<file>, <path>...</path>, <type>...</type>, <content>).
	body = unwrapXMLFileEnvelope(body)
	body = strings.TrimLeft(body, "\r\n")
	if len(body) > maxSkillFrontmatterSize {
		body = body[:maxSkillFrontmatterSize]
	}
	return body, body != ""
}

func hasCodexOutputHeader(s string) bool {
	s = strings.TrimLeft(s, "\r\n")
	return strings.HasPrefix(s, "Chunk ID:") ||
		strings.HasPrefix(s, "Exit code:") ||
		strings.HasPrefix(s, "Wall time:") ||
		strings.HasPrefix(s, "Process exited with code ") ||
		strings.HasPrefix(s, "Process running with session ID ") ||
		strings.HasPrefix(s, "Script completed")
}

func unwrapCodexTextOutput(s string) (string, bool) {
	rest := strings.TrimLeft(s, "\r\n")
	for range 12 {
		line, after, hasNL := strings.Cut(rest, "\n")
		line = strings.TrimSuffix(line, "\r")
		trimmed := strings.TrimSpace(line)
		if code, ok := strings.CutPrefix(trimmed, "Process exited with code "); ok {
			if strings.TrimSpace(code) != "0" {
				return "", false
			}
		} else if code, ok := strings.CutPrefix(trimmed, "Exit code:"); ok {
			if strings.TrimSpace(code) != "0" {
				return "", false
			}
		} else if trimmed == "Output:" || trimmed == "Final output:" {
			if !hasNL {
				return "", false
			}
			return after, true
		}
		if !hasNL {
			return "", false
		}
		rest = after
	}
	return "", false
}

func unwrapXMLFileEnvelope(s string) string {
	rest := strings.TrimLeft(s, "\r\n")
	for range 8 {
		trimmed := strings.TrimLeft(rest, " \t\r\n")
		switch {
		case strings.HasPrefix(trimmed, "<file>"):
			rest = trimmed[len("<file>"):]
		case strings.HasPrefix(trimmed, "<content>"):
			rest = trimmed[len("<content>"):]
		case strings.HasPrefix(trimmed, "<path>"):
			if _, after, ok := strings.Cut(trimmed, "</path>"); ok {
				rest = after
			} else {
				return rest
			}
		case strings.HasPrefix(trimmed, "<type>"):
			if _, after, ok := strings.Cut(trimmed, "</type>"); ok {
				rest = after
			} else {
				return rest
			}
		default:
			return rest
		}
	}
	return rest
}

// parseSkillFrontmatterName extracts and validates the top-level YAML
// frontmatter "name" field from the start of a SKILL.md document, handling
// both plain text and 1-based line-numbered outputs (e.g. Claude Read "1→",
// OpenCode "00001| ", cat -n "1\t", or "1: ").
func parseSkillFrontmatterName(text string) string {
	text = strings.TrimPrefix(text, "\ufeff")
	if len(text) > maxSkillFrontmatterSize {
		text = text[:maxSkillFrontmatterSize]
	}
	firstLine, rest, hasNL := strings.Cut(text, "\n")
	if !hasNL {
		return ""
	}
	firstLine = strings.TrimSuffix(firstLine, "\r")

	sep := ""
	numbered := false
	if firstLine != "---" && strings.TrimRight(firstLine, " \t") != "---" {
		stripped, detectedSep, ok := stripLineNumberPrefix(firstLine, 1, "")
		if !ok || strings.TrimRight(stripped, " \t") != "---" {
			return ""
		}
		sep = detectedSep
		numbered = true
	}

	var foundName string
	nameSeen := false
	closed := false
	allYAML := true

	for lineNum := 2; lineNum <= maxFrontmatterLines+1; lineNum++ {
		line, after, more := strings.Cut(rest, "\n")
		line = strings.TrimSuffix(line, "\r")
		if numbered {
			stripped, _, ok := stripLineNumberPrefix(line, lineNum, sep)
			if !ok {
				allYAML = false
				break
			}
			line = stripped
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "---" || trimmed == "..." {
			closed = true
			break
		}
		if !lineLooksLikeYAMLFrontmatter(line) {
			allYAML = false
			break
		}
		if !nameSeen && !strings.HasPrefix(line, " ") && !strings.HasPrefix(line, "\t") {
			if key, value, ok := strings.Cut(line, ":"); ok && strings.TrimSpace(key) == "name" {
				nameSeen = true
				value = strings.TrimSpace(value)
				value = strings.Trim(value, `"'`)
				foundName = value
			}
		}
		if !more {
			break
		}
		rest = after
	}

	if !closed && !allYAML {
		return ""
	}
	return foundName
}

func lineLooksLikeYAMLFrontmatter(line string) bool {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" || strings.HasPrefix(trimmed, "#") {
		return true
	}
	if strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t") || strings.HasPrefix(trimmed, "-") {
		return true
	}
	key, _, ok := strings.Cut(line, ":")
	if !ok {
		return false
	}
	key = strings.TrimSpace(key)
	return key != "" && !strings.ContainsAny(key, " \t")
}

// stripLineNumberPrefix strips a leading line-number prefix matching
// expectedLine (such as "     1→", "     1\t", "00001| ", or "1: ").
func stripLineNumberPrefix(line string, expectedLine int, wantSep string) (rest, sep string, ok bool) {
	i := 0
	for i < len(line) && line[i] == ' ' {
		i++
	}
	numStart := i
	for i < len(line) && line[i] >= '0' && line[i] <= '9' {
		i++
	}
	if i == numStart || i-numStart > 9 {
		return "", "", false
	}
	n, err := strconv.Atoi(line[numStart:i])
	if err != nil || n != expectedLine {
		return "", "", false
	}
	rem := line[i:]
	switch {
	case strings.HasPrefix(rem, "→"):
		sep, rest = "→", rem[len("→"):]
	case strings.HasPrefix(rem, "\t"):
		sep, rest = "\t", rem[1:]
	case strings.HasPrefix(rem, "| "):
		sep, rest = "| ", rem[2:]
	case strings.HasPrefix(rem, "|"):
		sep, rest = "|", rem[1:]
	case strings.HasPrefix(rem, ": "):
		sep, rest = ": ", rem[2:]
	case strings.HasPrefix(rem, ":"):
		sep, rest = ":", rem[1:]
	default:
		return "", "", false
	}
	if wantSep != "" && sep != wantSep {
		// Allow trailing space omission on empty numbered lines (e.g. "00002|").
		emptyTrimmed := rest == "" && ((wantSep == "| " && sep == "|") || (wantSep == ": " && sep == ":"))
		if !emptyTrimmed {
			return "", "", false
		}
		sep = wantSep
	}
	return rest, sep, true
}
