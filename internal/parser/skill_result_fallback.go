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

// Seed stores a known concrete path -> skill name mapping in this session's
// cache (for example, when reconstructing session cache state from previously
// stored tool calls during incremental ingestion or staging finalization).
func (c *SkillResultCache) Seed(cacheKey, skillName string) {
	if c == nil {
		return
	}
	c.store(cacheKey, strings.Clone(validateSkillName(skillName)))
}

// LookupForToolCall returns a cached skill name for a SKILL.md read tool
// call whose normalized concrete path was already resolved from another
// tool result in this session.
func (c *SkillResultCache) LookupForToolCall(toolName, inputJSON string) string {
	return c.LookupForToolCallWithBase(toolName, inputJSON, "")
}

// LookupForToolCallWithBase is like LookupForToolCall using fallbackBaseDir
// when inputJSON omits a working-directory hint.
func (c *SkillResultCache) LookupForToolCallWithBase(toolName, inputJSON, fallbackBaseDir string) string {
	if c == nil || len(c.byPath) == 0 || !strings.Contains(inputJSON, "SKILL.md") {
		return ""
	}
	key := SkillReadCacheKeyWithBase(toolName, inputJSON, fallbackBaseDir)
	if key == "" {
		return ""
	}
	return c.byPath[key]
}

// ResolveToolCall infers a skill name from the paired tool result when
// toolName/inputJSON represents a single-file SKILL.md read whose skill
// name could not be determined statically (e.g. Nix writeTextDir
// /nix/store/<hash>-SKILL.md/SKILL.md or a quoted single-file shell read
// such as `cat "$p/SKILL.md"`).
func (c *SkillResultCache) ResolveToolCall(toolName, inputJSON, resultContent string) string {
	name, _ := c.ResolveToolCallWithBase(toolName, inputJSON, "", resultContent)
	return name
}

// ResolveToolCallWithKey is like ResolveToolCall and also returns the
// normalized concrete SKILL.md cache key (when non-empty).
func (c *SkillResultCache) ResolveToolCallWithKey(
	toolName, inputJSON, resultContent string,
) (name, cacheKey string) {
	return c.ResolveToolCallWithBase(toolName, inputJSON, "", resultContent)
}

// ResolveToolCallWithBase is like ResolveToolCallWithKey using fallbackBaseDir
// when inputJSON omits a working-directory hint.
func (c *SkillResultCache) ResolveToolCallWithBase(
	toolName, inputJSON, fallbackBaseDir, resultContent string,
) (name, cacheKey string) {
	return c.resolveToolCall(toolName, inputJSON, fallbackBaseDir, func() string {
		if resultContent == "" {
			return ""
		}
		return skillNameFromToolResult(resultContent)
	})
}

// ResolveToolCallFrontmatterWithBase resolves a tool call using a validated
// frontmatter name already extracted from the paired tool result. Staged
// streaming sinks use this so they can apply session cache precedence in
// finalized transcript order without retaining raw tool outputs in memory.
func (c *SkillResultCache) ResolveToolCallFrontmatterWithBase(
	toolName, inputJSON, fallbackBaseDir, frontmatterName string,
) (name, cacheKey string) {
	return c.resolveToolCall(toolName, inputJSON, fallbackBaseDir, func() string {
		return strings.Clone(validateSkillName(frontmatterName))
	})
}

func (c *SkillResultCache) resolveToolCall(
	toolName, inputJSON, fallbackBaseDir string,
	extractFrontmatter func() string,
) (name, cacheKey string) {
	if !strings.Contains(inputJSON, "SKILL.md") {
		return "", ""
	}
	cand := skillReadCandidateFromToolCall(toolName, inputJSON, fallbackBaseDir)
	if !cand.ok {
		return "", ""
	}
	if cand.cacheKey != "" && c != nil {
		if cached, ok := c.byPath[cand.cacheKey]; ok {
			return cached, cand.cacheKey
		}
	}
	if !cand.allowResultFrontmatter {
		return "", cand.cacheKey
	}
	name = extractFrontmatter()
	if name == "" {
		return "", cand.cacheKey
	}
	if cand.cacheKey != "" && c != nil {
		c.store(cand.cacheKey, name)
	}
	return name, cand.cacheKey
}

// SkillNameFromToolResult extracts and validates a YAML frontmatter skill name
// from a tool result body (unwrapping known provider envelopes).
func SkillNameFromToolResult(resultContent string) string {
	return skillNameFromToolResult(resultContent)
}

// CanFallbackSupersedeSkillName reports whether a stored skill_name on a
// SKILL.md read tool call could only have come from a provisional tool-result
// fallback (no static path-based skill name), so a later superseding error or
// non-frontmatter result event should reconsider it.
func CanFallbackSupersedeSkillName(toolName, inputJSON, fallbackBaseDir string) bool {
	if !strings.Contains(inputJSON, "SKILL.md") {
		return false
	}
	cand := skillReadCandidateFromToolCall(toolName, inputJSON, fallbackBaseDir)
	if !cand.ok || !cand.allowResultFrontmatter {
		return false
	}
	if cand.rawPath != "" && !skillPathIsBare(cand.rawPath) && !skillFolderHasShellExpansion(cand.rawPath) {
		if validateSkillName(skillNameFromParentDir(normalizeRawSkillPath(cand.rawPath))) != "" {
			return false
		}
	}
	return true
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
	return SkillReadCacheKeyWithBase(toolName, inputJSON, "")
}

// SkillReadCacheKeyWithBase is like SkillReadCacheKey using fallbackBaseDir
// when inputJSON omits a working-directory hint.
func SkillReadCacheKeyWithBase(toolName, inputJSON, fallbackBaseDir string) string {
	if !strings.Contains(inputJSON, "SKILL.md") {
		return ""
	}
	cand := skillReadCandidateFromToolCall(toolName, inputJSON, fallbackBaseDir)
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
	rawPath                string
}

func skillReadCandidateFromToolCall(toolName, inputJSON, fallbackBaseDir string) skillReadCandidate {
	if isCursorSkillReadTool(toolName) {
		return skillReadCandidateFromJSON(inputJSON, fallbackBaseDir)
	}
	if isCodexShellTool(toolName) {
		cmd := skillCommandFromInput(inputJSON)
		if !strings.Contains(cmd, "SKILL.md") {
			return skillReadCandidate{}
		}
		baseDir := skillBaseDirFromInput(inputJSON)
		if baseDir == "" {
			baseDir = fallbackBaseDir
		}
		return skillReadCandidateFromShell(cmd, baseDir)
	}
	return skillReadCandidate{}
}

func skillReadCandidateFromJSON(inputJSON, fallbackBaseDir string) skillReadCandidate {
	trimmed := strings.TrimSpace(inputJSON)
	if trimmed == "" {
		return skillReadCandidate{}
	}
	baseDir := skillBaseDirFromInput(trimmed)
	if baseDir == "" {
		baseDir = fallbackBaseDir
	}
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
		rawPath:                unique,
	}
}

// skillReadCandidateFromShell analyzes a shell command for tool-result
// frontmatter eligibility and concrete per-session cache keys.
//
// Frontmatter extraction is strictly limited to a straight-line sequence of
// silent setup statements (pure scalar assignments, cd, test/[/[[, true)
// followed by ONE sole output-producing read command (or frontmatter-preserving
// pipeline) and optional trailing silent statements, with no loops, branches,
// subshells, blocks, extra file operands, or unrelated stdout producers.
//
// Non-frontmatter single-file reads (such as grep, tail, mid-file sed, or
// reads inside multi-output scripts) still return ok=true with
// allowResultFrontmatter=false and their concrete cacheKey so they can reuse a
// name discovered elsewhere in the same session.
func skillReadCandidateFromShell(cmd, baseDir string) skillReadCandidate {
	var topStmts []*syntax.Stmt
	parseErr := false
	for stmt, err := range syntax.NewParser(syntax.Variant(syntax.LangBash)).StmtsSeq(strings.NewReader(cmd)) {
		if err != nil {
			parseErr = true
			break
		}
		topStmts = append(topStmts, stmt)
	}
	if len(topStmts) == 0 {
		return skillReadCandidate{}
	}

	// Flatten top-level straight-line statements (splitting top-level && chains).
	var flat []*syntax.Stmt
	straightLine := !parseErr
	for _, stmt := range topStmts {
		if stmt == nil {
			continue
		}
		if stmtIsLeadingAndChain(stmt) {
			flat = append(flat, flattenAndChain(stmt.Cmd.(*syntax.BinaryCmd))...)
			continue
		}
		flat = append(flat, stmt)
	}

	var (
		vars            map[string]string
		prefixActive    = true
		sawCD           bool
		outputProducers int
		foundPath       string
		foundAllowFM    bool
		foundAfterCD    bool
		ambiguous       bool
	)

	recordPath := func(path string, allowFM, afterCD bool) {
		if ambiguous {
			return
		}
		if foundPath == "" {
			foundPath = path
			foundAllowFM = allowFM
			foundAfterCD = afterCD
			return
		}
		if skillPathHasShellExpansion(foundPath) || skillPathHasShellExpansion(path) ||
			normalizeRawSkillPath(foundPath) != normalizeRawSkillPath(path) {
			ambiguous = true
			foundPath = ""
			foundAllowFM = false
			return
		}
		foundAllowFM = false
		if afterCD {
			foundAfterCD = true
		}
	}

	for _, stmt := range flat {
		if stmt == nil {
			continue
		}
		if prefixActive {
			if nextVars, consumed := consumePureAssignStmt(stmt, vars); consumed {
				vars = nextVars
				continue
			}
		}
		if stmtIsCD(stmt) {
			sawCD = true
			vars = nil
			prefixActive = false
			if len(stmt.Redirs) > 0 {
				outputProducers++
			}
			continue
		}
		if stmtProducesNoStdout(stmt) {
			vars = nil
			prefixActive = false
			continue
		}

		// This statement can produce stdout or control flow.
		outputProducers++
		var activeVars map[string]string
		if prefixActive && len(vars) > 0 && stmtIsSimpleReadOrPipe(stmt) {
			activeVars = vars
		}
		vars = nil
		prefixActive = false

		// Straight-line single read or pipeline?
		if res, handled := analyzeDirectReadOrPipeline(stmt, activeVars); handled {
			if res.ambiguous {
				ambiguous = true
				foundPath = ""
				foundAllowFM = false
				break
			}
			if res.path != "" {
				recordPath(res.path, straightLine && res.allowFrontmatter, sawCD)
			}
			continue
		}

		// Compound statement (loops, branches, blocks, subshells, OR chains):
		// never eligible for frontmatter extraction, but scan for concrete
		// non-loop SKILL.md reads for cache lookup and reject loops/ambiguity.
		straightLine = false
		if scanCompoundForCacheKey(stmt, sawCD, recordPath, &ambiguous) {
			break
		}
	}

	if ambiguous || foundPath == "" || skillPathIsGlob(foundPath) {
		return skillReadCandidate{}
	}
	// Frontmatter is only trusted when this SKILL.md read was the sole
	// output-producing statement in the entire straight-line command.
	if outputProducers != 1 || !straightLine {
		foundAllowFM = false
	}

	effectiveBase := baseDir
	if foundAfterCD {
		// A preceding cd changes the working directory, so relative paths
		// cannot be keyed against the tool call's initial workdir.
		effectiveBase = ""
	}
	cacheKey := normalizeSkillCachePath(foundPath, effectiveBase)
	if !foundAllowFM && cacheKey == "" {
		return skillReadCandidate{}
	}
	return skillReadCandidate{
		ok:                     true,
		allowResultFrontmatter: foundAllowFM,
		cacheKey:               cacheKey,
		rawPath:                foundPath,
	}
}

type directReadResult struct {
	path             string
	allowFrontmatter bool
	ambiguous        bool
}

func analyzeDirectReadOrPipeline(stmt *syntax.Stmt, vars map[string]string) (directReadResult, bool) {
	if stmt == nil || stmt.Background || stmt.Negated {
		return directReadResult{}, false
	}
	switch cmd := stmt.Cmd.(type) {
	case *syntax.CallExpr:
		if len(cmd.Args) == 0 {
			return directReadResult{}, true
		}
		return analyzeReadCall(cmd, stmt.Redirs, vars), true
	case *syntax.BinaryCmd:
		if cmd.Op != syntax.Pipe && cmd.Op != syntax.PipeAll {
			return directReadResult{}, false
		}
		if len(stmt.Redirs) > 0 {
			return directReadResult{}, false
		}
		stages := flattenPipeStages(stmt)
		if len(stages) == 0 {
			return directReadResult{}, true
		}
		preservesFM := true
		for _, stage := range stages[1:] {
			if !pipeStagePreservesFrontmatter(stage) {
				preservesFM = false
				break
			}
		}
		var out directReadResult
		for idx, stage := range stages {
			if stage == nil {
				continue
			}
			call, ok := stage.Cmd.(*syntax.CallExpr)
			if !ok {
				return directReadResult{}, false
			}
			if len(call.Args) == 0 {
				continue
			}
			var stageVars map[string]string
			if idx == 0 {
				stageVars = vars
			}
			res := analyzeReadCall(call, stage.Redirs, stageVars)
			if res.ambiguous {
				return directReadResult{ambiguous: true}, true
			}
			if res.path == "" {
				continue
			}
			if out.path != "" {
				if skillPathHasShellExpansion(out.path) || skillPathHasShellExpansion(res.path) ||
					normalizeRawSkillPath(out.path) != normalizeRawSkillPath(res.path) {
					return directReadResult{ambiguous: true}, true
				}
				out.allowFrontmatter = false
				continue
			}
			out.path = res.path
			out.allowFrontmatter = idx == 0 && preservesFM && res.allowFrontmatter
		}
		return out, true
	default:
		return directReadResult{}, false
	}
}

// scanCompoundForCacheKey walks a compound statement to detect loops or
// ambiguous SKILL.md reads and collect any single concrete cache-lookup path.
// It returns true when scanning can stop early due to ambiguity.
func scanCompoundForCacheKey(
	stmt *syntax.Stmt, sawCD bool,
	recordPath func(path string, allowFM, afterCD bool),
	ambiguous *bool,
) bool {
	if stmt == nil || *ambiguous {
		return *ambiguous
	}
	var walk func(node syntax.Node, inLoop, afterCD bool)
	walk = func(node syntax.Node, inLoop, afterCD bool) {
		if node == nil || *ambiguous {
			return
		}
		switch v := node.(type) {
		case *syntax.FuncDecl:
			return
		case *syntax.ForClause:
			for _, s := range v.Do {
				walk(s, true, true)
			}
			return
		case *syntax.WhileClause:
			for _, s := range v.Cond {
				walk(s, true, true)
			}
			for _, s := range v.Do {
				walk(s, true, true)
			}
			return
		case *syntax.Stmt:
			if stmtIsCD(v) {
				return
			}
			if call, ok := v.Cmd.(*syntax.CallExpr); ok && len(call.Args) > 0 {
				res := analyzeReadCall(call, v.Redirs, nil)
				if res.ambiguous || (inLoop && res.path != "") {
					*ambiguous = true
					return
				}
				if res.path != "" {
					recordPath(res.path, false, afterCD)
				}
				return
			}
			switch cmd := v.Cmd.(type) {
			case *syntax.FuncDecl, *syntax.ForClause, *syntax.WhileClause:
				walk(cmd, inLoop, true)
				return
			}
			syntax.Walk(v.Cmd, func(child syntax.Node) bool {
				if child == nil || *ambiguous {
					return false
				}
				if child == v.Cmd {
					return true
				}
				switch child.(type) {
				case *syntax.FuncDecl, *syntax.ForClause, *syntax.WhileClause, *syntax.Stmt:
					walk(child, inLoop, true)
					return false
				}
				return true
			})
		}
	}
	walk(stmt, false, sawCD)
	return *ambiguous
}

func stmtIsLeadingAndChain(stmt *syntax.Stmt) bool {
	if stmt == nil || stmt.Background || stmt.Negated || len(stmt.Redirs) > 0 {
		return false
	}
	bin, ok := stmt.Cmd.(*syntax.BinaryCmd)
	return ok && bin.Op == syntax.AndStmt
}

func stmtIsSimpleReadOrPipe(stmt *syntax.Stmt) bool {
	if stmt == nil || stmt.Background || stmt.Negated || redirsHaveSideEffect(stmt.Redirs) {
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
		return stmtIsSimpleReadOrPipe(cmd.X)
	default:
		return false
	}
}

func stmtIsCD(stmt *syntax.Stmt) bool {
	if stmt == nil || stmt.Background {
		return false
	}
	call, ok := stmt.Cmd.(*syntax.CallExpr)
	if !ok || len(call.Args) == 0 {
		return false
	}
	verb, ok := evalShellWord(call.Args[0], nil)
	return ok && commandVerb(verb) == "cd"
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
		case "test", "[", "export", "unset", "set", "shopt", "true", "false", ":":
			return true
		}
	}
	return false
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

func pipeStagePreservesFrontmatter(stmt *syntax.Stmt) bool {
	if stmt == nil || stmt.Background || stmt.Negated ||
		redirsRedirectStdout(stmt.Redirs) || redirsReplaceStdin(stmt.Redirs) {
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
		tokens[i-1] = evalShellOperand(call.Args[i], nil)
	}
	if verb == "sed" {
		if sedWritesInPlace(tokens) {
			return false
		}
		files, preservesLineOne := sedFileOperands(tokens)
		return preservesLineOne && len(files) == 0
	}
	files := shellReadFileOperands(verb, tokens)
	return len(files) == 0
}

func analyzeReadCall(
	cmd *syntax.CallExpr, redirs []*syntax.Redirect, vars map[string]string,
) directReadResult {
	if len(cmd.Args) == 0 {
		return directReadResult{}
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
	verbRaw, ok := evalShellWordSingleArg(cmd.Args[0], vars)
	if !ok {
		return directReadResult{}
	}
	verb := commandVerb(verbRaw)
	switch verb {
	case "cat", "head", "tail", "less", "more", "grep", "rg", "sed":
	default:
		return directReadResult{}
	}

	args := make([]string, len(cmd.Args)-1)
	unresolvedSafe := make([]bool, len(cmd.Args)-1)
	for i := 1; i < len(cmd.Args); i++ {
		if val, ok := evalShellWordSingleArg(cmd.Args[i], vars); ok {
			args[i-1] = val
		} else if wordIsSingleUnresolvedSkillMD(cmd.Args[i]) {
			args[i-1] = "$/SKILL.md"
			unresolvedSafe[i-1] = true
		} else {
			// Preserve literal option prefixes (e.g. -i"$EXT", -C"$N")
			// so option classification stays accurate without masking
			// unsafe unquoted multi-word/glob variable expansions.
			args[i-1] = evalShellOperand(cmd.Args[i], nil)
		}
	}

	var files []string
	sedPreservesLineOne := true
	if verb == "sed" {
		if sedWritesInPlace(args) {
			return directReadResult{}
		}
		files, sedPreservesLineOne = sedFileOperands(args)
	} else {
		files = shellReadFileOperands(verb, args)
	}

	// Track whether any unresolved SKILL.md operand came from an unsafe
	// multi-word expansion (e.g. unquoted $p/SKILL.md or "${arr[@]}/SKILL.md").
	unsafeUnresolvedSkill := false
	for i, arg := range args {
		if skillPathHasShellExpansion(arg) && isSkillMarkdownPath(strings.TrimSpace(arg)) && !unresolvedSafe[i] {
			unsafeUnresolvedSkill = true
		}
	}

	for _, r := range redirs {
		if r.Op == syntax.RdrIn && r.Word != nil {
			if val, ok := evalShellWordSingleArg(r.Word, vars); ok {
				files = append(files, val)
			} else if wordIsSingleUnresolvedSkillMD(r.Word) {
				files = append(files, "$/SKILL.md")
			} else {
				val := evalShellOperand(r.Word, nil)
				if skillPathHasShellExpansion(val) && isSkillMarkdownPath(strings.TrimSpace(val)) {
					unsafeUnresolvedSkill = true
				}
				files = append(files, val)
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
		return directReadResult{}
	}
	if len(skillPaths) > 1 {
		return directReadResult{ambiguous: true}
	}

	allowFrontmatter := !unsafeUnresolvedSkill &&
		sedPreservesLineOne &&
		otherFiles == 0 &&
		!redirsRedirectStdout(redirs) &&
		isFrontmatterReadVerb(verb)

	return directReadResult{
		path:             skillPaths[0],
		allowFrontmatter: allowFrontmatter,
	}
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

func redirsReplaceStdin(redirs []*syntax.Redirect) bool {
	for _, r := range redirs {
		switch r.Op {
		case syntax.RdrIn, syntax.DplIn, syntax.Hdoc, syntax.DashHdoc, syntax.WordHdoc, syntax.RdrInOut:
			if r.N == nil || r.N.Value == "0" {
				return true
			}
		case syntax.RdrOut, syntax.AppOut, syntax.RdrClob, syntax.AppClob,
			syntax.DplOut, syntax.RdrAll, syntax.AppAll, syntax.RdrAllClob, syntax.AppAllClob:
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

// sedFileOperands extracts file operands from sed arguments and reports
// whether the sed program is provably a simple line-1 prefix print/quit
// command (such as `sed -n '1,40p'`, `sed -n '1,40p;41q'`, or `sed '40q'`)
// with no external -f script, deletions, substitutions, or mid-file ranges.
func sedFileOperands(args []string) (files []string, preservesLineOne bool) {
	scriptSeen := false
	endOfFlags := false
	quiet := false
	hasExternalFile := false
	var scripts []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if !endOfFlags && arg == "--" {
			endOfFlags = true
			continue
		}
		if !endOfFlags && arg != "-" && strings.HasPrefix(arg, "-") {
			if strings.HasPrefix(arg, "--") {
				flag, val, hasValue := strings.Cut(arg, "=")
				switch flag {
				case "--quiet", "--silent":
					quiet = true
				case "--expression":
					scriptSeen = true
					if hasValue {
						scripts = append(scripts, val)
					} else if i+1 < len(args) {
						scripts = append(scripts, args[i+1])
						i++
					}
				case "--file":
					scriptSeen = true
					hasExternalFile = true
					if !hasValue {
						i++
					}
				case "--line-length":
					if !hasValue {
						i++
					}
				}
				continue
			}
			for j := 1; j < len(arg); j++ {
				ch := arg[j]
				if ch == 'n' {
					quiet = true
				}
				if ch == 'e' || ch == 'f' {
					scriptSeen = true
					if ch == 'f' {
						hasExternalFile = true
					} else {
						var expr string
						if j == len(arg)-1 && i+1 < len(args) {
							expr = args[i+1]
						} else if j < len(arg)-1 {
							expr = arg[j+1:]
						}
						scripts = append(scripts, expr)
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
			scripts = append(scripts, arg)
			continue
		}
		files = append(files, arg)
	}
	if hasExternalFile || len(scripts) != 1 {
		return files, false
	}
	return files, sedScriptPreservesLineOne(scripts[0], quiet)
}

// sedScriptPreservesLineOne allowlists only simple, side-effect-free sed
// prefix programs that output starting verbatim at line 1:
//   - with -n: "1,<N>p", "1,$p", or "1,<N>p;<M>q" (with N >= 2 and M > N or M >= 2)
//   - without -n: "<N>q" (with N >= 2)
func sedScriptPreservesLineOne(script string, quiet bool) bool {
	s := strings.TrimSpace(script)
	if s == "" {
		return false
	}
	if !quiet {
		// Without -n, only a pure "<N>q" prefix truncation preserves line 1
		// verbatim without duplicating lines or transforming text.
		nStr, ok := strings.CutSuffix(s, "q")
		if !ok {
			return false
		}
		n, err := strconv.Atoi(strings.TrimSpace(nStr))
		return err == nil && n >= 2
	}
	// With -n, allow "1,<end>p" optionally followed by ";<M>q".
	first, second, hasSemi := strings.Cut(s, ";")
	first = strings.TrimSpace(first)
	if !strings.HasPrefix(first, "1,") || !strings.HasSuffix(first, "p") {
		return false
	}
	endStr := strings.TrimSpace(first[len("1:") : len(first)-1])
	if endStr != "$" {
		endLine, err := strconv.Atoi(endStr)
		if err != nil || endLine < 2 {
			return false
		}
	}
	if !hasSemi {
		return true
	}
	second = strings.TrimSpace(second)
	if second == "" {
		return true
	}
	qStr, ok := strings.CutSuffix(second, "q")
	if !ok {
		return false
	}
	qLine, err := strconv.Atoi(strings.TrimSpace(qStr))
	return err == nil && qLine >= 2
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
					j = len(arg)
				}
			}
			continue
		}
		files = append(files, arg)
	}
	return files
}

// wordIsSingleUnresolvedSkillMD reports whether an unresolved shell word is
// guaranteed by Bash quoting semantics to expand to a single operand ending
// in "/SKILL.md" or "\SKILL.md". Unquoted expansions (which can word-split
// or glob) and array/positional expansions ("$@", "${arr[@]}") are rejected.
func wordIsSingleUnresolvedSkillMD(w *syntax.Word) bool {
	if w == nil || len(w.Parts) == 0 || wordHasGlobLiteral(w.Parts) {
		return false
	}
	if !wordPartsExpandToSingleArg(w.Parts, false) {
		return false
	}
	tail := trailingLiteralText(w.Parts)
	return strings.HasSuffix(tail, "/SKILL.md") || strings.HasSuffix(tail, `\SKILL.md`)
}

// evalShellWordSingleArg evaluates w like evalShellWord, and additionally
// requires that any unquoted parameter expansion inside w cannot undergo Bash
// word splitting, globbing, or empty-word elision.
func evalShellWordSingleArg(w *syntax.Word, vars map[string]string) (string, bool) {
	if w == nil || !wordPartsExpandToSingleArgWithVars(w.Parts, false, vars) {
		return "", false
	}
	return evalShellWord(w, vars)
}

func wordPartsExpandToSingleArgWithVars(
	parts []syntax.WordPart, inDblQuote bool, vars map[string]string,
) bool {
	for _, part := range parts {
		switch v := part.(type) {
		case *syntax.Lit, *syntax.SglQuoted:
		case *syntax.DblQuoted:
			if v.Dollar || !wordPartsExpandToSingleArgWithVars(v.Parts, true, vars) {
				return false
			}
		case *syntax.ParamExp:
			if !isSimpleParamExp(v) {
				return false
			}
			val, ok := vars[v.Param.Value]
			if !ok {
				return false
			}
			if !inDblQuote && (val == "" || strings.ContainsAny(val, " \t\n\r*?[")) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func wordPartsExpandToSingleArg(parts []syntax.WordPart, inDblQuote bool) bool {
	for _, part := range parts {
		switch v := part.(type) {
		case *syntax.Lit, *syntax.SglQuoted:
		case *syntax.DblQuoted:
			if v.Dollar || !wordPartsExpandToSingleArg(v.Parts, true) {
				return false
			}
		case *syntax.ParamExp:
			if !inDblQuote || !isSimpleParamExp(v) {
				return false
			}
		case *syntax.CmdSubst:
			if !inDblQuote {
				return false
			}
		default:
			return false
		}
	}
	return true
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
		return strings.Clone(pathpkg.Clean(slashed))
	}
	base := strings.TrimSpace(baseDir)
	if base == "" {
		return ""
	}
	baseSlashed := strings.ReplaceAll(base, "\\", "/")
	if strings.HasPrefix(baseSlashed, "/") || strings.HasPrefix(baseSlashed, "~/") || isWindowsAbsPath(base) {
		return strings.Clone(pathpkg.Clean(baseSlashed + "/" + slashed))
	}
	return ""
}

// skillNameFromToolResult unwraps common tool-result envelopes (Codex
// exec_command/shell_command headers, legacy JSON shell results, OpenCode
// <file>/<content> and "Read file ..., lines 1-N" headers, and 1-based
// line-number prefixes) and extracts a validated YAML frontmatter name
// from the start of a SKILL.md file.
func skillNameFromToolResult(resultContent string) string {
	body, ok := unwrapToolResultBody(resultContent)
	if !ok || body == "" {
		return ""
	}
	return strings.Clone(validateSkillName(parseSkillFrontmatterName(body, maxFrontmatterLines)))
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

	// OpenCode beta read header: "Read file <path>, lines 1-N"
	if unwrapped, matched, ok := unwrapReadFileLinesHeader(body); matched {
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

func unwrapReadFileLinesHeader(s string) (rest string, matched, ok bool) {
	trimmed := strings.TrimLeft(s, "\r\n")
	if !strings.HasPrefix(trimmed, "Read file ") {
		return s, false, false
	}
	firstLine, after, hasNL := strings.Cut(trimmed, "\n")
	firstLine = strings.TrimSuffix(firstLine, "\r")
	_, rangePart, hasLines := strings.Cut(firstLine, ", lines ")
	if !hasLines {
		return s, false, false
	}
	if !hasNL {
		return "", true, false
	}
	rangePart = strings.TrimSpace(rangePart)
	startStr, _, _ := strings.Cut(rangePart, "-")
	startLine, err := strconv.Atoi(strings.TrimSpace(startStr))
	if err != nil || startLine != 1 {
		return "", true, false
	}
	return after, true, true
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

// parseSkillFrontmatterName extracts the raw top-level YAML frontmatter
// "name" field from the start of a SKILL.md document, handling both plain
// text and 1-based line-numbered outputs (e.g. Claude Read "1→", OpenCode
// "00001| ", cat -n "1\t", or "1: "). When maxLines > 0, scanning stops
// after maxLines frontmatter lines; 0 scans up to maxSkillFrontmatterSize.
func parseSkillFrontmatterName(text string, maxLines int) string {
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
		if !ok {
			return ""
		}
		stripped = strings.TrimPrefix(stripped, "\ufeff")
		if strings.TrimRight(stripped, " \t") != "---" {
			return ""
		}
		sep = detectedSep
		numbered = true
	}

	var foundName string
	nameSeen := false
	closed := false
	allYAML := true

	for lineNum := 2; maxLines <= 0 || lineNum <= maxLines+1; lineNum++ {
		if rest == "" {
			break
		}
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
