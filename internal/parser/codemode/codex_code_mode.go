// ABOUTME: Reads the tools.<name>(...) calls of a Codex code-mode exec script
// ABOUTME: from its JavaScript syntax tree, without running the script.
package codemode

import (
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/tdewolff/parse/v2"
	"github.com/tdewolff/parse/v2/js"
)

// CodeModeCall is one tools.<name>(...) call in a Codex code-mode script.
type CodeModeCall struct {
	Tool string
	// Arg is the first argument when it resolves to a string.
	Arg string
	// ArgName is the variable name of a resolved string argument.
	ArgName string
	// Fields holds the string fields of an object first argument that
	// resolve without running the script.
	Fields map[string]string
}

// Patch returns the patch an apply_patch call passes, or "" when the script
// builds it at run time.
func (c CodeModeCall) Patch() string {
	if c.Arg != "" {
		return c.Arg
	}
	return c.Fields["patch"]
}

// CodeModeCalls returns the calls a script makes to global tools, resolving
// lexically scoped const string bindings. A script that does not parse has
// none.
func CodeModeCalls(script string) []CodeModeCall {
	return walkCodeMode(script).calls
}

// CodeModeCommands returns the shell commands a script runs, in order, when
// every one of them is certain: each call is exec_command with a literal
// command or apply_patch with a literal patch, and none sits under a branch,
// loop, try, or function or follows an early exit, and tools is used only in
// direct calls. Otherwise it returns nil.
// A literal workdir follows its command on a "# workdir:" line.
func CodeModeCommands(script string) []string {
	w := walkCodeMode(script)
	if w.uncertain {
		return nil
	}
	var commands []string
	for _, call := range w.calls {
		switch {
		case call.Tool == "exec_command" && call.Fields["cmd"] != "":
			command := call.Fields["cmd"]
			if dir := call.Fields["workdir"]; dir != "" {
				command += "\n# workdir: " + dir
			}
			commands = append(commands, command)
		case call.Tool == "apply_patch" && call.Patch() != "":
		default:
			return nil
		}
	}
	return commands
}

func walkCodeMode(script string) *codeModeWalker {
	w := &codeModeWalker{}
	if !strings.Contains(script, "tools") {
		return w
	}
	ast, err := js.Parse(parse.NewInputString(script), js.Options{Inline: true})
	if err != nil {
		ast, err = js.Parse(parse.NewInputString(script), js.Options{})
		if err != nil {
			return w
		}
	}
	w.consts = collectJSConstStrings(ast)
	js.Walk(w, ast)
	return w
}

type jsConstCollector struct {
	consts map[*js.Var]string
}

func (c *jsConstCollector) Enter(n js.INode) js.IVisitor {
	decl, ok := n.(*js.VarDecl)
	if !ok || decl.TokenType != js.ConstToken || decl.InForInOf {
		return c
	}
	for i := range decl.List {
		elem := &decl.List[i]
		v, ok := elem.Binding.(*js.Var)
		if !ok || elem.Default == nil {
			continue
		}
		if str, ok := resolveJSStringExpr(elem.Default, c.consts); ok {
			c.consts[resolveJSVar(v)] = str
		}
	}
	return c
}

func (c *jsConstCollector) Exit(js.INode) {}

func collectJSConstStrings(ast *js.AST) map[*js.Var]string {
	c := &jsConstCollector{consts: map[*js.Var]string{}}
	js.Walk(c, ast)
	return c.consts
}

type codeModeWalker struct {
	consts map[*js.Var]string
	calls  []CodeModeCall
	// guards counts the enclosing nodes that may skip or repeat their
	// contents.
	guards int
	// funcs counts the enclosing functions, whose returns leave the script
	// running.
	funcs int
	// exited records a statement or call that can end the script early.
	exited bool
	// uncertain records a call that may not run exactly once.
	uncertain bool
}

func (w *codeModeWalker) Enter(n js.INode) js.IVisitor {
	if guardsCalls(n) {
		w.guards++
	}
	if isFunction(n) {
		w.funcs++
	}
	if w.walkChildren(n) {
		// Walk skips Exit for a node whose visitor is nil.
		w.Exit(n)
		return nil
	}
	return w
}

func (w *codeModeWalker) Exit(n js.INode) {
	if guardsCalls(n) {
		w.guards--
	}
	if isFunction(n) {
		w.funcs--
	}
	// Marked on exit so a call inside the statement, such as
	// `return await tools.x()`, still counts as run.
	switch n := n.(type) {
	case *js.ThrowStmt:
		w.exited = true
	case *js.ReturnStmt:
		w.exited = w.exited || w.funcs == 0
	case *js.BranchStmt:
		w.exited = w.exited || n.Type == js.BreakToken
	}
}

func isFunction(n js.INode) bool {
	switch n.(type) {
	case *js.FuncDecl, *js.MethodDecl, *js.ArrowFunc:
		return true
	}
	return false
}

// shortCircuitOps may skip their right operand.
var shortCircuitOps = []js.TokenType{
	js.AndToken, js.OrToken, js.NullishToken,
	js.AndEqToken, js.OrEqToken, js.NullishEqToken,
}

func guardsCalls(n js.INode) bool {
	switch n := n.(type) {
	case *js.IfStmt, *js.WhileStmt, *js.DoWhileStmt, *js.ForStmt, *js.ForInStmt,
		*js.ForOfStmt, *js.SwitchStmt, *js.TryStmt, *js.FuncDecl,
		*js.MethodDecl, *js.ArrowFunc, *js.ClassDecl, *js.CondExpr,
		// A destructuring default runs only when its value is missing.
		*js.BindingArray, *js.BindingObject:
		return true
	case *js.BinaryExpr:
		return slices.Contains(shortCircuitOps, n.Op)
	}
	return false
}

// walkChildren visits the children of nodes js.Walk mishandles and reports
// whether it did.
func (w *codeModeWalker) walkChildren(n js.INode) bool {
	switch n := n.(type) {
	case *js.IfStmt:
		js.Walk(w, n.Cond)
		js.Walk(w, n.Body)
		js.Walk(w, n.Else)
	case *js.WhileStmt:
		js.Walk(w, n.Cond)
		js.Walk(w, n.Body)
	case *js.ForStmt:
		js.Walk(w, n.Init)
		js.Walk(w, n.Cond)
		if n.Body != nil {
			js.Walk(w, n.Body)
		}
		js.Walk(w, n.Post)
	case *js.ForInStmt:
		js.Walk(w, n.Value)
		js.Walk(w, n.Init)
		if n.Body != nil {
			js.Walk(w, n.Body)
		}
	case *js.ForOfStmt:
		js.Walk(w, n.Value)
		js.Walk(w, n.Init)
		if n.Body != nil {
			js.Walk(w, n.Body)
		}
	case *js.SwitchStmt:
		js.Walk(w, n.Init)
		for i := range n.List {
			js.Walk(w, &n.List[i])
		}
	case *js.CaseClause:
		js.Walk(w, n.Cond)
		for i := range n.List {
			js.Walk(w, n.List[i])
		}
	case *js.WithStmt:
		js.Walk(w, n.Cond)
	case *js.TryStmt:
		if n.Body != nil {
			js.Walk(w, n.Body)
		}
		js.Walk(w, n.Binding)
		if n.Catch != nil {
			js.Walk(w, n.Catch)
		}
		if n.Finally != nil {
			js.Walk(w, n.Finally)
		}
	case *js.FuncDecl:
		js.Walk(w, &n.Params)
		js.Walk(w, &n.Body)
	case *js.MethodDecl:
		js.Walk(w, &n.Name)
		js.Walk(w, &n.Params)
		js.Walk(w, &n.Body)
	case *js.ArrowFunc:
		js.Walk(w, &n.Params)
		js.Walk(w, &n.Body)
	case *js.TemplateExpr:
		js.Walk(w, n.Tag)
		for i := range n.List {
			js.Walk(w, &n.List[i])
		}
	case *js.NewExpr:
		js.Walk(w, n.X)
		if n.Args != nil {
			js.Walk(w, n.Args)
		}
	case *js.CallExpr:
		call, direct := readCodeModeCall(n, w.consts)
		if !direct {
			js.Walk(w, n.X)
		}
		js.Walk(w, &n.Args)
		if direct {
			w.calls = append(w.calls, call)
			w.uncertain = w.uncertain || w.guards > 0 || w.exited
		}
		if isGlobal(n.X, "exit") {
			w.exited = true
		}
	case *js.BinaryExpr:
		if n.Op != js.EqToken || !isPattern(n.X) {
			return false
		}
		// Destructuring assignment defaults are conditional too.
		w.guards++
		js.Walk(w, n.X)
		w.guards--
		js.Walk(w, n.Y)
	case *js.Var:
		// Any other use of tools, such as an alias, can hide a command.
		w.uncertain = w.uncertain || isGlobal(n, "tools")
	default:
		return false
	}
	return true
}

func isPattern(expr js.IExpr) bool {
	switch expr.(type) {
	case *js.ArrayExpr, *js.ObjectExpr:
		return true
	}
	return false
}

// isGlobal reports whether expr names the undeclared global name.
func isGlobal(expr js.IExpr, name string) bool {
	v, ok := unwrapJSGroup(expr).(*js.Var)
	if !ok {
		return false
	}
	v = resolveJSVar(v)
	return v.Decl == js.NoDecl && string(v.Data) == name
}

func readCodeModeCall(call *js.CallExpr, consts map[*js.Var]string) (CodeModeCall, bool) {
	dot, ok := unwrapJSGroup(call.X).(*js.DotExpr)
	if !ok {
		return CodeModeCall{}, false
	}
	toolsVar, ok := unwrapJSGroup(dot.X).(*js.Var)
	if !ok || !isGlobal(toolsVar, "tools") {
		return CodeModeCall{}, false
	}
	prop, ok := dot.Y.(js.LiteralExpr)
	if !ok {
		return CodeModeCall{}, false
	}
	var read CodeModeCall
	read.Tool, _ = decodeJSStringLiteral(`"` + string(prop.Data) + `"`)
	if len(call.Args.List) == 0 || call.Args.List[0].Rest {
		return read, true
	}
	arg := unwrapJSGroup(call.Args.List[0].Value)
	if value, ok := resolveJSStringExpr(arg, consts); ok {
		read.Arg = value
		if variable, ok := arg.(*js.Var); ok {
			read.ArgName = string(variable.Data)
		}
	}
	if obj, ok := arg.(*js.ObjectExpr); ok {
		read.Fields = parseJSObjectExpr(obj, consts)
	}
	return read, true
}

func parseJSObjectExpr(obj *js.ObjectExpr, consts map[*js.Var]string) map[string]string {
	fields := map[string]string{}
	for i := range obj.List {
		prop := &obj.List[i]
		if prop.Spread || prop.Name == nil || prop.Name.IsComputed() {
			clear(fields)
			continue
		}
		key, ok := decodeJSPropertyKey(prop.Name)
		if !ok {
			continue
		}
		if prop.Init != nil {
			delete(fields, key)
			continue
		}
		if val, ok := resolveJSStringExpr(prop.Value, consts); ok {
			fields[key] = val
		} else {
			delete(fields, key)
		}
	}
	return fields
}

func decodeJSPropertyKey(name *js.PropertyName) (string, bool) {
	if name.Literal.TokenType == js.StringToken {
		return decodeJSStringLiteral(string(name.Literal.Data))
	}
	if len(name.Literal.Data) == 0 {
		return "", false
	}
	return string(name.Literal.Data), true
}

func resolveJSStringExpr(expr js.IExpr, consts map[*js.Var]string) (string, bool) {
	switch e := unwrapJSGroup(expr).(type) {
	case *js.LiteralExpr:
		if e.TokenType == js.StringToken {
			return decodeJSStringLiteral(string(e.Data))
		}
	case *js.TemplateExpr:
		if e.Tag == nil && len(e.List) == 0 {
			return decodeJSStringLiteral(string(e.Tail))
		}
	case *js.Var:
		if val, ok := consts[resolveJSVar(e)]; ok {
			return val, true
		}
	}
	return "", false
}

func unwrapJSGroup(expr js.IExpr) js.IExpr {
	for {
		group, ok := expr.(*js.GroupExpr)
		if !ok {
			return expr
		}
		expr = group.X
	}
}

func resolveJSVar(v *js.Var) *js.Var {
	for v != nil && v.Link != nil {
		v = v.Link
	}
	return v
}

func decodeJSStringLiteral(raw string) (string, bool) {
	if len(raw) < 2 {
		return "", false
	}
	quote := raw[0]
	if (quote != '"' && quote != '\'' && quote != '`') || raw[len(raw)-1] != quote {
		return "", false
	}
	body := raw[1 : len(raw)-1]
	var out strings.Builder
	out.Grow(len(body))
	for i := 0; i < len(body); {
		c := body[i]
		if quote == '`' && c == '\r' {
			out.WriteByte('\n')
			i++
			if i < len(body) && body[i] == '\n' {
				i++
			}
			continue
		}
		if c != '\\' {
			out.WriteByte(c)
			i++
			continue
		}
		i++
		if i >= len(body) {
			return "", false
		}
		switch body[i] {
		case 'n':
			out.WriteByte('\n')
			i++
		case 'r':
			out.WriteByte('\r')
			i++
		case 't':
			out.WriteByte('\t')
			i++
		case 'b':
			out.WriteByte('\b')
			i++
		case 'f':
			out.WriteByte('\f')
			i++
		case 'v':
			out.WriteByte('\v')
			i++
		case '0':
			out.WriteByte(0)
			i++
		case '\n':
			i++
		case '\r':
			i++
			if i < len(body) && body[i] == '\n' {
				i++
			}
		case 'x':
			if i+3 <= len(body) {
				if v, err := strconv.ParseUint(body[i+1:i+3], 16, 8); err == nil {
					out.WriteRune(rune(v))
					i += 3
					continue
				}
			}
			return "", false
		case 'u':
			if i+1 < len(body) && body[i+1] == '{' {
				if end := strings.IndexByte(body[i+2:], '}'); end > 0 {
					if v, err := strconv.ParseUint(body[i+2:i+2+end], 16, 32); err == nil && v <= utf8.MaxRune {
						out.WriteRune(rune(v))
						i += 2 + end + 1
						continue
					}
				}
			} else if i+5 <= len(body) {
				if v, err := strconv.ParseUint(body[i+1:i+5], 16, 16); err == nil {
					r := rune(v)
					i += 5
					// A character outside the BMP is written as a surrogate
					// pair of escapes.
					if utf16.IsSurrogate(r) && i+6 <= len(body) && body[i:i+2] == `\u` {
						if low, err := strconv.ParseUint(body[i+2:i+6], 16, 16); err == nil {
							if pair := utf16.DecodeRune(r, rune(low)); pair != utf8.RuneError {
								r = pair
								i += 6
							}
						}
					}
					out.WriteRune(r)
					continue
				}
			}
			return "", false
		default:
			out.WriteByte(body[i])
			i++
		}
	}
	return out.String(), true
}
