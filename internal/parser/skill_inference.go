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
	"mvdan.cc/sh/v3/syntax"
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
// command using the Bash parser from mvdan.cc/sh/v3/syntax. Only read
// commands (cat/head/tail/less/more, grep/rg, and non-in-place sed)
// yield file paths, so SKILL.md in heredoc bodies, comments, write
// redirects, or unrelated commands (e.g. `echo SKILL.md`) is ignored.
// Simple NAME=value assignments known to execute in the current shell
// are substituted lexically into subsequent commands; loop variables,
// subshells, conditional mutations, and unresolved expansions are never
// guessed.
func skillPathsFromCommand(cmd string) []string {
	file, err := syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(cmd), "")
	if err != nil {
		return nil
	}
	var eval skillShellEval
	vars := make(map[string]string)
	eval.evalStmts(file.Stmts, vars)
	return eval.paths
}

type skillShellEval struct {
	paths []string
}

func (e *skillShellEval) evalStmts(stmts []*syntax.Stmt, vars map[string]string) bool {
	guaranteedOK := true
	for _, stmt := range stmts {
		if !e.evalStmt(stmt, vars) {
			guaranteedOK = false
		}
	}
	return guaranteedOK
}

func cloneShellVars(vars map[string]string) map[string]string {
	out := make(map[string]string, len(vars))
	maps.Copy(out, vars)
	return out
}

func (e *skillShellEval) evalStmt(stmt *syntax.Stmt, vars map[string]string) bool {
	if stmt == nil {
		return true
	}
	if stmt.Background {
		// Background lists run in a subshell; never mutate parent vars.
		subVars := cloneShellVars(vars)
		e.evalStmtCmd(stmt, subVars)
		return false
	}
	ok := e.evalStmtCmd(stmt, vars)
	for _, r := range stmt.Redirs {
		if r.N != nil && isShellVarName(r.N.Value) {
			delete(vars, r.N.Value)
			ok = false
		}
		if r.Word != nil {
			invalidateWordSideEffects(r.Word, vars)
		}
	}
	if stmt.Negated {
		return false
	}
	return ok
}

func (e *skillShellEval) evalStmtCmd(stmt *syntax.Stmt, vars map[string]string) bool {
	if stmt.Cmd == nil {
		return len(stmt.Redirs) == 0
	}
	switch cmd := stmt.Cmd.(type) {
	case *syntax.CallExpr:
		return e.evalCallExpr(cmd, stmt.Redirs, vars)
	case *syntax.DeclClause:
		return e.evalDeclClause(cmd, stmt.Redirs, vars)
	case *syntax.BinaryCmd:
		return e.evalBinaryCmd(cmd, vars)
	case *syntax.Subshell:
		subVars := cloneShellVars(vars)
		e.evalStmts(cmd.Stmts, subVars)
		return false
	case *syntax.Block:
		return e.evalStmts(cmd.Stmts, vars) && len(stmt.Redirs) == 0
	case *syntax.IfClause:
		return e.evalIfClause(cmd, vars, false)
	case *syntax.ForClause:
		if loop, ok := cmd.Loop.(*syntax.WordIter); ok && loop.Name != nil {
			delete(vars, loop.Name.Value)
		}
		invalidateNodeTargets(cmd, vars)
		bodyVars := cloneShellVars(vars)
		e.evalStmts(cmd.Do, bodyVars)
		return false
	case *syntax.WhileClause:
		invalidateNodeTargets(cmd, vars)
		bodyVars := cloneShellVars(vars)
		e.evalStmts(cmd.Cond, bodyVars)
		e.evalStmts(cmd.Do, bodyVars)
		return false
	case *syntax.CaseClause:
		for _, item := range cmd.Items {
			branchVars := cloneShellVars(vars)
			e.evalStmts(item.Stmts, branchVars)
			invalidateStmtsTargets(item.Stmts, vars)
		}
		return false
	case *syntax.ArithmCmd:
		invalidateNodeTargets(cmd, vars)
		return false
	case *syntax.TimeClause:
		if cmd.Stmt != nil {
			e.evalStmt(cmd.Stmt, vars)
		}
		return false
	case *syntax.CoprocClause:
		if cmd.Stmt != nil {
			subVars := cloneShellVars(vars)
			e.evalStmt(cmd.Stmt, subVars)
		}
		return false
	case *syntax.FuncDecl:
		// Function definitions do not execute their bodies.
		return false
	default:
		invalidateNodeTargets(cmd, vars)
		return false
	}
}

func (e *skillShellEval) evalIfClause(cmd *syntax.IfClause, vars map[string]string, conditional bool) bool {
	if len(cmd.Cond) > 0 {
		if conditional {
			condVars := cloneShellVars(vars)
			e.evalStmts(cmd.Cond, condVars)
			invalidateStmtsTargets(cmd.Cond, vars)
		} else {
			e.evalStmts(cmd.Cond, vars)
		}
	}
	thenVars := cloneShellVars(vars)
	e.evalStmts(cmd.Then, thenVars)
	invalidateStmtsTargets(cmd.Then, vars)
	if cmd.Else != nil {
		elseVars := cloneShellVars(vars)
		e.evalIfClause(cmd.Else, elseVars, true)
		invalidateNodeTargets(cmd.Else, vars)
	}
	return false
}

func (e *skillShellEval) evalBinaryCmd(cmd *syntax.BinaryCmd, vars map[string]string) bool {
	switch cmd.Op {
	case syntax.AndStmt:
		chain := flattenAndChain(cmd)
		var chainVars map[string]string
		for _, s := range chain {
			if chainVars == nil {
				if e.evalStmt(s, vars) {
					continue
				}
				chainVars = cloneShellVars(vars)
				continue
			}
			e.evalStmt(s, chainVars)
			invalidateNodeTargets(s, vars)
		}
		return chainVars == nil
	case syntax.OrStmt:
		e.evalStmt(cmd.X, vars)
		branchVars := cloneShellVars(vars)
		e.evalStmt(cmd.Y, branchVars)
		invalidateNodeTargets(cmd.Y, vars)
		return false
	case syntax.Pipe, syntax.PipeAll:
		xVars := cloneShellVars(vars)
		e.evalStmt(cmd.X, xVars)
		yVars := cloneShellVars(vars)
		e.evalStmt(cmd.Y, yVars)
		// Invalidate targets from the final pipeline stage in case lastpipe is active.
		invalidateNodeTargets(cmd.Y, vars)
		return false
	default:
		return false
	}
}

func flattenAndChain(cmd *syntax.BinaryCmd) []*syntax.Stmt {
	var stmts []*syntax.Stmt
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

func (e *skillShellEval) evalCallExpr(cmd *syntax.CallExpr, redirs []*syntax.Redirect, vars map[string]string) bool {
	// Standalone assignments (no command verb): evaluated left-to-right.
	if len(cmd.Args) == 0 {
		allPure := len(redirs) == 0
		for _, assign := range cmd.Assigns {
			if !applyScalarAssign(assign, vars, vars) {
				allPure = false
			}
		}
		return allPure
	}

	// Prefix env assignments on a command call do not persist in the parent
	// shell, though any embedded parameter/arithmetic side effects do.
	for _, assign := range cmd.Assigns {
		invalidateAssignSideEffects(assign, vars)
	}

	verbRaw, verbOK := evalShellWord(cmd.Args[0], vars)
	for _, arg := range cmd.Args {
		invalidateWordSideEffects(arg, vars)
	}
	if !verbOK {
		clear(vars)
		return false
	}

	verb := commandVerb(verbRaw)
	switch verb {
	case "unset":
		applyUnsetBuiltin(cmd.Args[1:], vars)
		return false
	case "read":
		applyReadBuiltin(cmd.Args[1:], vars)
		return false
	case "printf":
		applyPrintfBuiltin(cmd.Args[1:], vars)
		return false
	case "eval", ".", "source":
		clear(vars)
		return false
	case "cat", "head", "tail", "less", "more", "grep", "rg", "sed":
		tokens := make([]string, len(cmd.Args))
		tokens[0] = verbRaw
		for i := 1; i < len(cmd.Args); i++ {
			if val, ok := evalShellWord(cmd.Args[i], vars); ok {
				tokens[i] = val
			} else {
				// Preserve operand position while ensuring this slot is
				// never accepted as a skill file path.
				tokens[i] = "$"
			}
		}
		e.paths = append(e.paths, skillPathsFromTokens(tokens)...)
		if verb != "sed" || !sedWritesInPlace(tokens[1:]) {
			for _, r := range redirs {
				if r.Op == syntax.RdrIn && r.Word != nil {
					if val, ok := evalShellWord(r.Word, vars); ok && isSkillMarkdownPath(strings.TrimSpace(val)) {
						e.paths = append(e.paths, val)
					}
				}
			}
		}
		return false
	default:
		return false
	}
}

func (e *skillShellEval) evalDeclClause(cmd *syntax.DeclClause, redirs []*syntax.Redirect, vars map[string]string) bool {
	variant := ""
	if cmd.Variant != nil {
		variant = cmd.Variant.Value
	}
	// Declaration builtins expand all arguments against the bindings visible
	// at command entry before applying assignments.
	entryVars := cloneShellVars(vars)
	hasTransformFlag := false
	allPure := len(redirs) == 0 && (variant == "export" || variant == "readonly")

	for _, assign := range cmd.Args {
		invalidateAssignSideEffects(assign, vars)
		if assign.Naked && assign.Name == nil {
			if assign.Value != nil {
				if w, ok := evalShellWord(assign.Value, entryVars); ok && strings.HasPrefix(w, "-") {
					if declFlagTransformsValue(variant, w) {
						hasTransformFlag = true
					}
					continue
				}
			}
			// Dynamic argument (e.g. `export "$x"`) may target any variable.
			clear(vars)
			return false
		}
	}

	for _, assign := range cmd.Args {
		if assign.Name == nil {
			continue
		}
		name := assign.Name.Value
		if assign.Naked {
			// `export d` and `readonly d` only mark attributes and preserve d's value.
			if (variant == "export" || variant == "readonly") && !hasTransformFlag {
				continue
			}
			delete(vars, name)
			allPure = false
			continue
		}
		if hasTransformFlag || (variant != "export" && variant != "readonly" && variant != "local") {
			delete(vars, name)
			allPure = false
			continue
		}
		if !applyScalarAssign(assign, entryVars, vars) {
			allPure = false
		}
	}
	return allPure && !hasTransformFlag
}

func declFlagTransformsValue(variant, flag string) bool {
	if flag == "--" || flag == "-" || strings.HasPrefix(flag, "--") {
		return false
	}
	if variant == "export" || variant == "readonly" {
		return strings.ContainsAny(flag[1:], "f")
	}
	return strings.ContainsAny(flag[1:], "aAilunfg")
}

// applyScalarAssign evaluates assign against readVars and writes or
// invalidates its target in writeVars. It returns true only when the
// assignment is a pure scalar write guaranteed to exit 0.
func applyScalarAssign(assign *syntax.Assign, readVars, writeVars map[string]string) bool {
	if assign.Name == nil {
		return false
	}
	name := assign.Name.Value
	if assign.Index != nil || assign.Array != nil || assign.Naked {
		invalidateAssignSideEffects(assign, writeVars)
		delete(writeVars, name)
		return false
	}
	if assign.Value == nil {
		if !assign.Append {
			writeVars[name] = ""
		}
		return true
	}
	hasSideEffect := wordHasSideEffect(assign.Value)
	val, ok := evalShellWord(assign.Value, readVars)
	if hasSideEffect {
		invalidateWordSideEffects(assign.Value, writeVars)
	}
	if !ok || skillPathHasShellExpansion(val) {
		delete(writeVars, name)
		return false
	}
	if assign.Append {
		prev, hasPrev := readVars[name]
		if !hasPrev {
			delete(writeVars, name)
			return !hasSideEffect
		}
		val = prev + val
	}
	writeVars[name] = val
	return !hasSideEffect
}

func applyUnsetBuiltin(args []*syntax.Word, vars map[string]string) {
	parsingFlags := true
	for _, arg := range args {
		val, ok := evalShellWord(arg, vars)
		if !ok {
			clear(vars)
			return
		}
		if parsingFlags && strings.HasPrefix(val, "-") {
			if val == "--" {
				parsingFlags = false
			}
			continue
		}
		parsingFlags = false
		if idx := strings.IndexByte(val, '['); idx > 0 {
			val = val[:idx]
		}
		if isShellVarName(val) {
			delete(vars, val)
		}
	}
}

func applyReadBuiltin(args []*syntax.Word, vars map[string]string) {
	parsingFlags := true
	for i := 0; i < len(args); i++ {
		val, ok := evalShellWord(args[i], vars)
		if !ok {
			clear(vars)
			return
		}
		if parsingFlags && strings.HasPrefix(val, "-") && val != "-" {
			if val == "--" {
				parsingFlags = false
				continue
			}
			if val == "-a" && i+1 < len(args) {
				i++
				if arrName, arrOK := evalShellWord(args[i], vars); arrOK && isShellVarName(arrName) {
					delete(vars, arrName)
				} else {
					clear(vars)
					return
				}
				continue
			}
			if readFlagTakesValue(val) {
				i++
			}
			continue
		}
		parsingFlags = false
		if isShellVarName(val) {
			delete(vars, val)
		}
	}
}

func readFlagTakesValue(flag string) bool {
	switch flag {
	case "-d", "-i", "-n", "-N", "-p", "-t", "-u":
		return true
	default:
		return false
	}
}

func applyPrintfBuiltin(args []*syntax.Word, vars map[string]string) {
	for i := 0; i+1 < len(args); i++ {
		val, ok := evalShellWord(args[i], vars)
		if !ok {
			continue
		}
		if val == "--" {
			return
		}
		if val == "-v" {
			target, targetOK := evalShellWord(args[i+1], vars)
			if !targetOK {
				clear(vars)
				return
			}
			if idx := strings.IndexByte(target, '['); idx > 0 {
				target = target[:idx]
			}
			if isShellVarName(target) {
				delete(vars, target)
			}
			return
		}
	}
}

func invalidateStmtsTargets(stmts []*syntax.Stmt, vars map[string]string) {
	for _, stmt := range stmts {
		invalidateNodeTargets(stmt, vars)
	}
}

// invalidateNodeTargets deletes from vars any variable that node could
// assign, unset, or mutate if executed in the current shell.
func invalidateNodeTargets(node syntax.Node, vars map[string]string) {
	if node == nil || len(vars) == 0 {
		return
	}
	syntax.Walk(node, func(n syntax.Node) bool {
		if n == nil || len(vars) == 0 {
			return false
		}
		switch v := n.(type) {
		case *syntax.Subshell, *syntax.FuncDecl, *syntax.CoprocClause:
			return false
		case *syntax.Stmt:
			if v.Background {
				return false
			}
		case *syntax.BinaryCmd:
			if v.Op == syntax.Pipe || v.Op == syntax.PipeAll {
				invalidateNodeTargets(v.Y, vars)
				return false
			}
		case *syntax.CallExpr:
			if len(v.Args) == 0 {
				for _, assign := range v.Assigns {
					if assign.Name != nil {
						delete(vars, assign.Name.Value)
					}
					invalidateAssignSideEffects(assign, vars)
				}
				return false
			}
			for _, assign := range v.Assigns {
				invalidateAssignSideEffects(assign, vars)
			}
			verbRaw, verbOK := evalShellWord(v.Args[0], vars)
			if !verbOK {
				clear(vars)
				return false
			}
			switch commandVerb(verbRaw) {
			case "unset":
				applyUnsetBuiltin(v.Args[1:], vars)
			case "read":
				applyReadBuiltin(v.Args[1:], vars)
			case "printf":
				applyPrintfBuiltin(v.Args[1:], vars)
			case "eval", ".", "source":
				clear(vars)
				return false
			}
		case *syntax.DeclClause:
			variant := ""
			if v.Variant != nil {
				variant = v.Variant.Value
			}
			for _, assign := range v.Args {
				if assign.Naked && assign.Name == nil {
					if assign.Value != nil {
						if w, ok := evalShellWord(assign.Value, vars); ok && strings.HasPrefix(w, "-") {
							continue
						}
					}
					clear(vars)
					return false
				}
				if assign.Name != nil {
					if assign.Naked && (variant == "export" || variant == "readonly") {
						continue
					}
					delete(vars, assign.Name.Value)
				}
			}
		case *syntax.WordIter:
			if v.Name != nil {
				delete(vars, v.Name.Value)
			}
		case *syntax.Redirect:
			if v.N != nil && isShellVarName(v.N.Value) {
				delete(vars, v.N.Value)
			}
		case *syntax.ParamExp:
			if v.Param != nil && v.Exp != nil &&
				(v.Exp.Op == syntax.AssignUnset || v.Exp.Op == syntax.AssignUnsetOrNull) {
				delete(vars, v.Param.Value)
			}
		case *syntax.BinaryArithm:
			if isArithmAssignOp(v.Op) {
				invalidateArithmTarget(v.X, vars)
			}
		case *syntax.UnaryArithm:
			if v.Op == syntax.Inc || v.Op == syntax.Dec {
				invalidateArithmTarget(v.X, vars)
			}
		}
		return true
	})
}

func invalidateAssignSideEffects(assign *syntax.Assign, vars map[string]string) {
	if assign == nil || len(vars) == 0 {
		return
	}
	if assign.Index != nil {
		invalidateNodeTargets(assign.Index, vars)
	}
	if assign.Value != nil {
		invalidateWordSideEffects(assign.Value, vars)
	}
	if assign.Array != nil {
		invalidateNodeTargets(assign.Array, vars)
	}
}

func invalidateWordSideEffects(w *syntax.Word, vars map[string]string) {
	if w == nil || len(vars) == 0 {
		return
	}
	syntax.Walk(w, func(n syntax.Node) bool {
		if n == nil || len(vars) == 0 {
			return false
		}
		switch v := n.(type) {
		case *syntax.CmdSubst, *syntax.ProcSubst:
			return false
		case *syntax.ParamExp:
			if v.Param != nil && v.Exp != nil &&
				(v.Exp.Op == syntax.AssignUnset || v.Exp.Op == syntax.AssignUnsetOrNull) {
				delete(vars, v.Param.Value)
			}
		case *syntax.BinaryArithm:
			if isArithmAssignOp(v.Op) {
				invalidateArithmTarget(v.X, vars)
			}
		case *syntax.UnaryArithm:
			if v.Op == syntax.Inc || v.Op == syntax.Dec {
				invalidateArithmTarget(v.X, vars)
			}
		}
		return true
	})
}

func invalidateArithmTarget(expr syntax.ArithmExpr, vars map[string]string) {
	w, ok := expr.(*syntax.Word)
	if !ok || len(w.Parts) != 1 {
		return
	}
	if lit, ok := w.Parts[0].(*syntax.Lit); ok && isShellVarName(lit.Value) {
		delete(vars, lit.Value)
	}
}

func isArithmAssignOp(op syntax.BinAritOperator) bool {
	switch op {
	case syntax.Assgn, syntax.AddAssgn, syntax.SubAssgn, syntax.MulAssgn,
		syntax.QuoAssgn, syntax.RemAssgn, syntax.AndAssgn, syntax.OrAssgn,
		syntax.XorAssgn, syntax.ShlAssgn, syntax.ShrAssgn,
		syntax.AndBoolAssgn, syntax.OrBoolAssgn, syntax.XorBoolAssgn, syntax.PowAssgn:
		return true
	default:
		return false
	}
}

func wordHasSideEffect(w *syntax.Word) bool {
	has := false
	syntax.Walk(w, func(n syntax.Node) bool {
		if has || n == nil {
			return false
		}
		switch v := n.(type) {
		case *syntax.CmdSubst, *syntax.ProcSubst, *syntax.ArithmExp:
			has = true
			return false
		case *syntax.ParamExp:
			if v.Exp != nil {
				has = true
				return false
			}
		}
		return true
	})
	return has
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
				return "", false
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
	var tokens []string
	var cur strings.Builder
	inToken := false
	skipNext := false
	var quote rune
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
	for _, r := range seg {
		switch {
		case quote != 0:
			if r == quote {
				quote = 0
			} else {
				cur.WriteRune(r)
			}
		case r == '\'' || r == '"':
			quote = r
			inToken = true
		case r == ' ' || r == '\t' || r == '\n' || r == '\r':
			flush()
		case r == '>':
			// Unquoted '>' starts an output redirect: emit any preceding
			// source token, then drop the redirect target that follows.
			flush()
			skipNext = true
		default:
			cur.WriteRune(r)
			inToken = true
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
	var walk func(string, any)
	walk = func(key string, x any) {
		if found != "" {
			return
		}
		switch t := x.(type) {
		case string:
			// An authoritative path value (path-like key or path-shaped string)
			// is validated once; if rejected, do not rescan suffixes with the
			// free-text regex (which would turn "/skills/has space/SKILL.md"
			// into "space" or "$ROOT/has space/foo/SKILL.md" into "foo").
			// Surrounding prose (e.g. "Read $ROOT notes, then /skills/foo/SKILL.md")
			// still falls through to free-text extraction.
			if isAuthoritativeSkillPath(key, t) {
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
				walk(key, item)
				if found != "" {
					return
				}
			}
		case map[string]any:
			for k, item := range t {
				walk(k, item)
				if found != "" {
					return
				}
			}
		}
	}
	walk("", v)
	return found
}

func isAuthoritativeSkillPath(key, raw string) bool {
	trimmed := strings.TrimSpace(raw)
	if !isSkillMarkdownPath(trimmed) {
		return false
	}
	switch strings.ToLower(key) {
	case "path", "file_path", "filepath", "file", "filename", "target_file", "target_path":
		return true
	}
	if !strings.ContainsAny(trimmed, " \t\n\r") {
		return true
	}
	first := trimmed
	if idx := strings.IndexAny(trimmed, " \t\n\r"); idx >= 0 {
		first = trimmed[:idx]
	}
	return strings.ContainsAny(first, `/\`) || isWindowsDriveRoot(first)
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
