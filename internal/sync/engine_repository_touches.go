package sync

import (
	"context"
	"encoding/json/v2"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	gosync "sync"
	"unicode/utf8"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/ingest"
	"go.kenn.io/agentsview/internal/parser"
)

// repositoryTouchObserver resolves touched checkouts for one batch with a
// single worktree resolver and archive scope.
type repositoryTouchObserver struct {
	e       *Engine
	resolve worktreeProjectResolver
	scope   export.IdentityScope
}

func (e *Engine) repositoryTouchObserver(ctx context.Context) (repositoryTouchObserver, error) {
	scope, err := e.db.RepositoryTouchScope(ctx)
	return repositoryTouchObserver{e: e, resolve: e.loadWorktreeProjectResolverContext(ctx), scope: scope}, err
}

type batchTouchObserver struct {
	once     gosync.Once
	observer repositoryTouchObserver
	err      error
}

func (b *batchTouchObserver) get(ctx context.Context, e *Engine) (repositoryTouchObserver, error) {
	b.once.Do(func() {
		b.observer, b.err = e.repositoryTouchObserver(ctx)
	})
	return b.observer, b.err
}

// finalizeObservedRowsWithObserver resolves paths after reconciliation and before input is stripped.
func (e *Engine) finalizeObservedRowsWithObserver(ctx context.Context, candidate ingest.Candidate, options ingest.ContentOptions, observe bool, batchObserver *batchTouchObserver) (ingest.PreparedSession, error) {
	if observe {
		if err := e.observeRepositoryTouchesWithObserver(ctx, candidate.Session, candidate.Messages, batchObserver); err != nil {
			return ingest.PreparedSession{}, err
		}
	}
	return ingest.FinalizeRows(ctx, candidate, options)
}

// observeRepositoryTouches captures evidence while the local checkout exists.
func (e *Engine) observeRepositoryTouches(ctx context.Context, session db.Session, msgs []db.Message) error {
	return e.observeRepositoryTouchesWithObserver(ctx, session, msgs, nil)
}

func (e *Engine) observeRepositoryTouchesWithObserver(ctx context.Context, session db.Session, msgs []db.Message, batchObserver *batchTouchObserver) error {
	if !db.IsRepositoryTouchAgent(session.Agent) {
		return nil
	}
	var (
		observer repositoryTouchObserver
		err      error
	)
	if batchObserver != nil {
		observer, err = batchObserver.get(ctx, e)
	} else {
		observer, err = e.repositoryTouchObserver(ctx)
	}
	if err == nil {
		observer.observe(session, msgs)
	}
	return err
}

// observe records touches for supported agents; callers select those agents.
func (o repositoryTouchObserver) observe(session db.Session, msgs []db.Message) {
	if session.Machine == "" {
		session.Machine = "local"
	}
	for i := range msgs {
		for j := range msgs[i].ToolCalls {
			o.observeCall(session, &msgs[i].ToolCalls[j])
		}
	}
}

func (o repositoryTouchObserver) observeCall(session db.Session, call *db.ToolCall) {
	saved := call.RepositoryTouches
	call.RepositoryTouches = nil
	locations := repositoryTouchTargets(session.Cwd, *call)
	if len(locations) > 0 && o.e.db.ArchiveContent().UsageOnly() {
		o.prepareUsageTouch(call, session.ID)
		if !slices.ContainsFunc(locations, func(loc repositoryTouchLocation) bool { return !loc.readOnly }) {
			db.MarkUsageRepositoryTouchReadOnly(call)
		}
	}
	callReadOnly := db.IsReadOnlyRepositoryTouchCall(call.Category, call.ToolName)
	observed := make([]export.ProjectReference, 0, len(locations))
	for _, loc := range locations {
		ref, ok := o.reference(session, loc.path)
		if !ok || ref.Identity == nil {
			continue
		}
		if loc.readOnly && !callReadOnly {
			ref.ReadOnly = true
		}
		if n := len(observed); n > 0 &&
			observed[n-1].Identity != nil &&
			observed[n-1].Identity.Key == ref.Identity.Key &&
			observed[n-1].Identity.RootKey == ref.Identity.RootKey {
			if !ref.ReadOnly {
				observed[n-1].ReadOnly = false
			}
			continue
		}
		observed = append(observed, ref)
	}
	call.RepositoryTouches = observed
	if len(saved) > 0 {
		call.RepositoryTouches = db.MergeRepositoryTouchEvidence(saved, call.RepositoryTouches)
	}
}

func (o repositoryTouchObserver) prepareUsageTouch(call *db.ToolCall, sessionID string) {
	db.PrepareUsageRepositoryTouchKey(call, sessionID, o.scope.ArchiveSalt)
	if o.e.archiveRebuildIndex != nil {
		db.KeepUsageRebuildTouch(call)
	}
}

type repositoryTouchLocation struct {
	path     string
	readOnly bool
}

// repositoryTouchLocations lists a call's explicit working directory before
// its file target, resolving a relative target against that directory. Free
// text such as a shell command is never inspected.
func repositoryTouchLocations(sessionCwd string, call db.ToolCall) []string {
	targets := repositoryTouchTargets(sessionCwd, call)
	if len(targets) == 0 {
		return nil
	}
	locations := make([]string, len(targets))
	for i, loc := range targets {
		locations[i] = loc.path
	}
	return locations
}

func repositoryTouchTargets(sessionCwd string, call db.ToolCall) []repositoryTouchLocation {
	var fields map[string]any
	_ = json.Unmarshal([]byte(call.InputJSON), &fields)
	if len(fields) == 0 && call.FilePath == "" {
		if call.ToolName == "apply_patch" && call.InputJSON != "" {
			return patchedFileTouchTargets(sessionCwd, call.InputJSON)
		}
		if call.ToolName == "exec" && call.InputJSON != "" {
			return codexCodeModeTouchTargets(sessionCwd, call.InputJSON)
		}
	}
	readOnly := db.IsReadOnlyRepositoryTouchCall(call.Category, call.ToolName)
	var locations []repositoryTouchLocation
	base := sessionCwd
	for _, key := range []string{"workdir", "cwd", "Cwd"} {
		if value, ok := fields[key].(string); ok && strings.TrimSpace(value) != "" {
			base = joinTouchPath(sessionCwd, value)
			locations = append(locations, repositoryTouchLocation{path: base, readOnly: readOnly})
			break
		}
	}
	target := call.FilePath
	if target == "" {
		target = parser.ResolveFilePathFromJSON(call.InputJSON)
	}
	if target == "" {
		target = structuredTouchPath(fields)
	}
	if target != "" {
		locations = append(locations, repositoryTouchLocation{path: joinTouchPath(base, target), readOnly: readOnly})
		return locations
	}
	if call.ToolName == "apply_patch" {
		if patch, ok := fields["patch"].(string); ok && patch != "" {
			locations = append(locations, patchedFileTouchTargets(base, patch)...)
		}
	}
	return locations
}

func structuredTouchPath(fields map[string]any) string {
	for _, key := range []string{
		"notebook_path",
		"Path",
		"TargetFile",
		"AbsolutePath",
		"DirectoryPath",
		"SearchPath",
	} {
		if value, ok := fields[key].(string); ok && strings.TrimSpace(value) != "" {
			return value
		}
	}
	for _, key := range []string{
		"AbsolutePathURI",
		"DirectoryPathURI",
		"SearchPathURI",
	} {
		if value, ok := fields[key].(string); ok && strings.TrimSpace(value) != "" {
			if decoded := parser.FileURIPath(value); decoded != "" {
				return decoded
			}
		}
	}
	return ""
}

func patchedFileTouchTargets(base, patch string) []repositoryTouchLocation {
	files := parser.ExtractPatchedFiles(patch)
	if len(files) == 0 {
		return nil
	}
	locations := make([]repositoryTouchLocation, 0, len(files))
	for _, file := range files {
		locations = append(locations, repositoryTouchLocation{path: joinTouchPath(base, file)})
	}
	return locations
}

type jsTokenKind uint8

const (
	jsTokIdent jsTokenKind = iota + 1
	jsTokString
	jsTokNumber
	jsTokRegex
	jsTokPunct
)

type jsToken struct {
	kind            jsTokenKind
	text            string
	strVal          string
	valid           bool
	lineBreakBefore bool
}

// codexCodeModeTouchTargets extracts structured workdir/cwd, file-path, and
// apply_patch arguments passed to tools.<name>(...) calls in a Codex code-mode
// exec script, resolving literal const string bindings only when an identifier
// is uniquely bound once across the entire script. Shell command strings
// (cmd/command) are never inspected.
func codexCodeModeTouchTargets(sessionCwd, script string) []repositoryTouchLocation {
	tokens := tokenizeJS(script)
	if len(tokens) == 0 {
		return nil
	}
	consts := collectUniqueJSConstStrings(tokens)
	return extractCodexCodeModeTokens(sessionCwd, tokens, consts)
}

var jsMultiCharPunct = []string{
	">>>=",
	"===", "!==", "...", "<<=", ">>=", "**=", "&&=", "||=", "??=",
	"=>", "==", "!=", "<=", ">=", "+=", "-=", "*=", "/=", "%=", "&=", "|=", "^=",
	"&&", "||", "??", "++", "--", "**", "<<", ">>", "?.",
}

func tokenizeJS(s string) []jsToken {
	var tokens []jsToken
	regexAllowed := true
	prevControlKeyword := false
	prevWasDot := false
	lineBreak := false
	var parenIsCondition []bool
	var templateBraceDepth []int
	i := 0
	emitOperand := func(tok jsToken, next int) {
		tok.lineBreakBefore = lineBreak
		tokens = append(tokens, tok)
		lineBreak = false
		regexAllowed = false
		prevControlKeyword = false
		prevWasDot = false
		i = next
	}
	emitTemplateHead := func(text string, next int) {
		tokens = append(tokens,
			jsToken{kind: jsTokString, text: text, valid: false, lineBreakBefore: lineBreak},
			jsToken{kind: jsTokPunct, text: "${"},
		)
		lineBreak = false
		regexAllowed = true
		prevControlKeyword = false
		prevWasDot = false
		i = next
	}

	for i < len(s) {
		c := s[i]
		if c == ' ' || c == '\t' {
			i++
			continue
		}
		if c == '\r' || c == '\n' {
			lineBreak = true
			i++
			continue
		}
		if c == '/' {
			if next, ok := skipJSComment(s, i); ok {
				if strings.ContainsAny(s[i:next], "\r\n") {
					lineBreak = true
				}
				i = next
				continue
			}
			if regexAllowed {
				if next, ok := skipJSRegexLiteral(s, i); ok {
					emitOperand(jsToken{kind: jsTokRegex, text: s[i:next]}, next)
					continue
				}
			}
		}
		if c == '"' || c == '\'' {
			val, next, _, litOK := decodeJSStringSegment(s, i+1, c)
			emitOperand(jsToken{
				kind:   jsTokString,
				text:   s[i:next],
				strVal: val,
				valid:  litOK,
			}, next)
			continue
		}
		if c == '`' {
			val, next, hasExpr, litOK := decodeJSStringSegment(s, i+1, '`')
			if hasExpr {
				templateBraceDepth = append(templateBraceDepth, 0)
				emitTemplateHead(s[i:next], next)
				continue
			}
			emitOperand(jsToken{
				kind:   jsTokString,
				text:   s[i:next],
				strVal: val,
				valid:  litOK,
			}, next)
			continue
		}
		if c == '}' && len(templateBraceDepth) > 0 {
			top := len(templateBraceDepth) - 1
			if templateBraceDepth[top] > 0 {
				templateBraceDepth[top]--
			} else {
				tokens = append(tokens, jsToken{kind: jsTokPunct, text: "}$", lineBreakBefore: lineBreak})
				lineBreak = false
				_, next, hasExpr, _ := decodeJSStringSegment(s, i+1, '`')
				if hasExpr {
					emitTemplateHead(s[i:next], next)
					continue
				}
				templateBraceDepth = templateBraceDepth[:top]
				emitOperand(jsToken{kind: jsTokString, text: s[i:next], valid: false}, next)
				continue
			}
		}
		if isJSIdentStart(c) {
			ident, next, _ := scanJSIdent(s, i)
			tokens = append(tokens, jsToken{kind: jsTokIdent, text: ident, lineBreakBefore: lineBreak})
			lineBreak = false
			if !prevWasDot {
				regexAllowed = isJSExprPrefixKeyword(ident) || isJSRegexPrefixKeyword(ident)
				prevControlKeyword = ident == "if" || ident == "while" || ident == "for" || ident == "with" || (prevControlKeyword && ident == "await")
			} else {
				regexAllowed = false
				prevControlKeyword = false
			}
			prevWasDot = false
			i = next
			continue
		}
		if c >= '0' && c <= '9' {
			next := skipJSNumber(s, i)
			emitOperand(jsToken{kind: jsTokNumber, text: s[i:next]}, next)
			continue
		}
		punct := s[i : i+1]
		for _, op := range jsMultiCharPunct {
			if strings.HasPrefix(s[i:], op) {
				punct = op
				break
			}
		}
		if punct == "{" && len(templateBraceDepth) > 0 {
			templateBraceDepth[len(templateBraceDepth)-1]++
		}
		tokens = append(tokens, jsToken{kind: jsTokPunct, text: punct, lineBreakBefore: lineBreak})
		lineBreak = false
		switch punct {
		case "(":
			parenIsCondition = append(parenIsCondition, prevControlKeyword)
			regexAllowed = true
			prevWasDot = false
		case ")":
			isCond := false
			if n := len(parenIsCondition); n > 0 {
				isCond = parenIsCondition[n-1]
				parenIsCondition = parenIsCondition[:n-1]
			}
			regexAllowed = isCond
			prevWasDot = false
		case "]", "++", "--":
			regexAllowed = false
			prevWasDot = false
		case ".", "?.":
			regexAllowed = false
			prevWasDot = true
		default:
			regexAllowed = true
			prevWasDot = false
		}
		prevControlKeyword = false
		i += len(punct)
	}
	return tokens
}

// collectUniqueJSConstStrings returns identifiers declared with a literal
// string const exactly once across the script and never shadowed, redeclared,
// bound as a parameter/destructuring/catch/loop target, or reassigned anywhere.
func collectUniqueJSConstStrings(tokens []jsToken) map[string]string {
	literals := map[string]string{}
	poisoned := map[string]bool{}
	poison := func(name string) {
		delete(literals, name)
		poisoned[name] = true
	}
	poisonAll := func(names []string) {
		for _, name := range names {
			poison(name)
		}
	}
	recordLiteral := func(name, val string) {
		if poisoned[name] {
			return
		}
		if _, exists := literals[name]; exists {
			poison(name)
			return
		}
		literals[name] = val
	}

	var scan func(slice []jsToken)
	scan = func(slice []jsToken) {
		type declFrame struct {
			isConst bool
			depth   int
		}
		var declStack []declFrame
		var braceStack []jsBraceKind
		var classHeaderDepth []int
		parenBracketDepth := 0

		enclosingBrace := func() jsBraceKind {
			if len(braceStack) == 0 {
				return jsBraceBlock
			}
			return braceStack[len(braceStack)-1]
		}
		inClassHeader := func() bool {
			return len(classHeaderDepth) > 0 && classHeaderDepth[len(classHeaderDepth)-1] == parenBracketDepth
		}

		parseDeclarators := func(t int, isConst bool) int {
			for t < len(slice) {
				var names []string
				var simpleName string
				switch {
				case slice[t].kind == jsTokIdent:
					simpleName = slice[t].text
					names = []string{simpleName}
					t++
				case slice[t].text == "{" || slice[t].text == "[":
					names, t = collectJSBindingPatternNames(slice, t, func(start, end int) {
						if start < end {
							scan(slice[start:end])
						}
					})
				default:
					return t
				}
				if t < len(slice) && slice[t].kind == jsTokIdent && (slice[t].text == "of" || slice[t].text == "in") {
					poisonAll(names)
					return t
				}
				if t >= len(slice) || slice[t].text != "=" {
					poisonAll(names)
					if t < len(slice) && slice[t].text == "," {
						t++
						continue
					}
					return t
				}
				t++ // consume '='
				if isConst && simpleName != "" && t < len(slice) &&
					slice[t].kind == jsTokString && slice[t].valid &&
					isJSTokLiteralTerminator(slice, t+1) {
					recordLiteral(simpleName, slice[t].strVal)
					t++
					if t < len(slice) && slice[t].text == "," {
						t++
						continue
					}
					return t
				}
				poisonAll(names)
				// Leave t at the initializer start so the outer pass still observes
				// any nested declarations, arrow parameters, or assignments inside it.
				declStack = append(declStack, declFrame{isConst: isConst, depth: 0})
				return t
			}
			return t
		}

		for t := 0; t < len(slice); {
			tok := slice[t]
			if len(declStack) > 0 {
				top := &declStack[len(declStack)-1]
				if top.depth == 0 && tok.lineBreakBefore && t > 0 &&
					!isJSTokContinuesBeforeNewline(slice[t-1]) &&
					!isJSTokContinuesAfterNewline(tok) {
					declStack = declStack[:len(declStack)-1]
				}
			}
			if len(declStack) > 0 {
				top := &declStack[len(declStack)-1]
				if top.depth == 0 {
					switch tok.text {
					case ",":
						isConst := top.isConst
						declStack = declStack[:len(declStack)-1]
						t = parseDeclarators(t+1, isConst)
						continue
					case ";":
						declStack = declStack[:len(declStack)-1]
						t++
						continue
					case "}", ")", "]":
						declStack = declStack[:len(declStack)-1]
					}
				}
			}

			wasInClassHeader := inClassHeader()
			switch tok.text {
			case "(", "[":
				parenBracketDepth++
				if len(declStack) > 0 {
					declStack[len(declStack)-1].depth++
				}
			case "{":
				if wasInClassHeader {
					classHeaderDepth = classHeaderDepth[:len(classHeaderDepth)-1]
					braceStack = append(braceStack, jsBraceClass)
				} else if isJSObjectLiteralBrace(slice, t, enclosingBrace()) {
					braceStack = append(braceStack, jsBraceObject)
				} else {
					braceStack = append(braceStack, jsBraceBlock)
				}
				if len(declStack) > 0 {
					declStack[len(declStack)-1].depth++
				}
			case "${":
				if len(declStack) > 0 {
					declStack[len(declStack)-1].depth++
				}
			case ")", "]":
				if parenBracketDepth > 0 {
					parenBracketDepth--
				}
				if len(declStack) > 0 && declStack[len(declStack)-1].depth > 0 {
					declStack[len(declStack)-1].depth--
				}
			case "}":
				if len(braceStack) > 0 {
					braceStack = braceStack[:len(braceStack)-1]
				}
				if len(declStack) > 0 && declStack[len(declStack)-1].depth > 0 {
					declStack[len(declStack)-1].depth--
				}
			case "}$":
				if len(declStack) > 0 && declStack[len(declStack)-1].depth > 0 {
					declStack[len(declStack)-1].depth--
				}
			}

			if isJSKeywordToken(slice, t, "const") || isJSKeywordToken(slice, t, "let") || isJSKeywordToken(slice, t, "var") {
				t = parseDeclarators(t+1, tok.text == "const")
				continue
			}
			if isJSKeywordToken(slice, t, "function") {
				pos := t + 1
				if pos < len(slice) && slice[pos].text == "*" {
					pos++
				}
				if pos < len(slice) && slice[pos].kind == jsTokIdent {
					poison(slice[pos].text)
					pos++
				}
				if pos < len(slice) && slice[pos].text == "(" {
					poisonAll(collectJSParamNames(slice, pos))
				}
				t++
				continue
			}
			if isJSKeywordToken(slice, t, "class") {
				if t+1 < len(slice) && slice[t+1].kind == jsTokIdent {
					poison(slice[t+1].text)
				}
				classHeaderDepth = append(classHeaderDepth, parenBracketDepth)
				t++
				continue
			}
			if isJSKeywordToken(slice, t, "catch") {
				if t+1 < len(slice) && slice[t+1].text == "(" {
					poisonAll(collectJSParamNames(slice, t+1))
				}
				t++
				continue
			}
			if tok.text == "(" && !wasInClassHeader && isJSMethodParamOpen(slice, t, enclosingBrace()) {
				poisonAll(collectJSParamNames(slice, t))
				t++
				continue
			}
			if tok.kind == jsTokPunct && tok.text == "=>" && t > 0 {
				switch {
				case slice[t-1].kind == jsTokIdent && !isMemberPropertyToken(slice, t-1):
					poison(slice[t-1].text)
				case slice[t-1].text == ")":
					if open := matchJSToken(slice, t-1, -1, ")", "("); open >= 0 {
						poisonAll(collectJSParamNames(slice, open))
					}
				}
				t++
				continue
			}
			if tok.kind == jsTokIdent && !isMemberPropertyToken(slice, t) && t+1 < len(slice) &&
				(isJSAssignOp(slice[t+1].text) || slice[t+1].text == "++" || slice[t+1].text == "--") {
				poison(tok.text)
			}
			if (tok.text == "++" || tok.text == "--") && t+1 < len(slice) && slice[t+1].kind == jsTokIdent {
				poison(slice[t+1].text)
			}
			t++
		}
	}
	scan(tokens)
	return literals
}

// collectJSBindingPatternNames extracts bound identifiers from a JS binding
// pattern ({...}, [...], or identifier) while guaranteeing forward progress on
// malformed or mismatched delimiters. When onExpr is non-nil, it is called with
// the token range of each skipped computed-key or default-value expression.
func collectJSBindingPatternNames(tokens []jsToken, start int, onExpr func(start, end int)) ([]string, int) {
	if start >= len(tokens) {
		return nil, start
	}
	if tokens[start].kind == jsTokIdent {
		return []string{tokens[start].text}, start + 1
	}
	open := tokens[start].text
	if open != "{" && open != "[" {
		return nil, start
	}
	closeDelim := "}"
	if open == "[" {
		closeDelim = "]"
	}
	var names []string
	t := start + 1
	for t < len(tokens) {
		prev := t
		tok := tokens[t]
		if tok.text == closeDelim {
			return names, t + 1
		}
		if tok.text == "}" || tok.text == "]" || tok.text == ")" || tok.text == ";" {
			return names, t
		}
		if tok.text == "," {
			t++
			continue
		}
		if open == "[" {
			if tok.text == "..." {
				t++
			}
			sub, next := collectJSBindingPatternNames(tokens, t, onExpr)
			names = append(names, sub...)
			t = next
			if t < len(tokens) && tokens[t].text == "=" {
				exprStart := t + 1
				t = skipJSTokensUntilDelimiter(tokens, exprStart, true)
				if onExpr != nil {
					onExpr(exprStart, t)
				}
			}
		} else {
			if tok.text == "..." {
				sub, next := collectJSBindingPatternNames(tokens, t+1, onExpr)
				names = append(names, sub...)
				t = next
			} else {
				var key string
				hasIdentKey := false
				switch {
				case tok.text == "[":
					exprStart := t + 1
					t = skipJSTokensUntilDelimiter(tokens, exprStart, false)
					if onExpr != nil {
						onExpr(exprStart, t)
					}
					if t < len(tokens) && tokens[t].text == "]" {
						t++
					}
				case tok.kind == jsTokIdent:
					key = tok.text
					hasIdentKey = true
					t++
				case tok.kind == jsTokString || tok.kind == jsTokNumber:
					t++
				default:
					t = skipJSTokensUntilDelimiter(tokens, t, true)
				}
				if t < len(tokens) && tokens[t].text == ":" {
					sub, next := collectJSBindingPatternNames(tokens, t+1, onExpr)
					names = append(names, sub...)
					t = next
				} else if hasIdentKey {
					names = append(names, key)
				}
				if t < len(tokens) && tokens[t].text == "=" {
					exprStart := t + 1
					t = skipJSTokensUntilDelimiter(tokens, exprStart, true)
					if onExpr != nil {
						onExpr(exprStart, t)
					}
				}
			}
		}
		if t < len(tokens) && tokens[t].text == "," {
			t++
		}
		if t <= prev {
			return names, prev + 1
		}
	}
	return names, t
}

func collectJSParamNames(tokens []jsToken, openParen int) []string {
	if openParen >= len(tokens) || tokens[openParen].text != "(" {
		return nil
	}
	var names []string
	t := openParen + 1
	for t < len(tokens) {
		prev := t
		tok := tokens[t]
		if tok.text == ")" {
			return names
		}
		if tok.text == "}" || tok.text == "]" || tok.text == ";" {
			return names
		}
		if tok.text == "," {
			t++
			continue
		}
		if tok.text == "..." {
			t++
		}
		sub, next := collectJSBindingPatternNames(tokens, t, nil)
		names = append(names, sub...)
		t = next
		if t < len(tokens) && tokens[t].text == "=" {
			t = skipJSTokensUntilDelimiter(tokens, t+1, true)
		}
		if t < len(tokens) && tokens[t].text == "," {
			t++
		}
		if t <= prev {
			t = prev + 1
		}
	}
	return names
}

type jsBraceKind uint8

const (
	jsBraceBlock jsBraceKind = iota
	jsBraceObject
	jsBraceClass
)

func isJSObjectLiteralBrace(tokens []jsToken, brace int, enclosing jsBraceKind) bool {
	if brace == 0 {
		return false
	}
	prev := tokens[brace-1]
	if prev.kind == jsTokIdent {
		return isJSExprPrefixKeyword(prev.text)
	}
	if prev.kind != jsTokPunct {
		return false
	}
	switch prev.text {
	case ")", "]", "{", "}", ";", "=>", "++", "--", "}$":
		return false
	case ":":
		if enclosing == jsBraceObject {
			return true
		}
		if brace >= 2 && tokens[brace-2].text == "default" {
			return false
		}
		if brace >= 3 && tokens[brace-3].text == "case" {
			return false
		}
		if brace >= 2 && tokens[brace-2].kind == jsTokIdent &&
			(brace == 2 || tokens[brace-3].text == ";" || tokens[brace-3].text == "{" || tokens[brace-3].text == "}" || tokens[brace-2].lineBreakBefore) {
			return false
		}
		return true
	}
	return true
}

func isJSMethodParamOpen(tokens []jsToken, openParen int, enclosing jsBraceKind) bool {
	if openParen == 0 || (enclosing != jsBraceObject && enclosing != jsBraceClass) {
		return false
	}
	closeParen := matchJSToken(tokens, openParen, 1, "(", ")")
	if closeParen < 0 || closeParen+1 >= len(tokens) || tokens[closeParen+1].text != "{" {
		return false
	}
	nameIdx := openParen - 1
	var nameStart int
	switch {
	case tokens[nameIdx].kind == jsTokIdent:
		if isMemberPropertyToken(tokens, nameIdx) {
			return false
		}
		nameStart = nameIdx
	case tokens[nameIdx].kind == jsTokString || tokens[nameIdx].kind == jsTokNumber:
		nameStart = nameIdx
	case tokens[nameIdx].text == "]":
		openBracket := matchJSToken(tokens, nameIdx, -1, "]", "[")
		if openBracket <= 0 {
			return false
		}
		prev := tokens[openBracket-1]
		if prev.kind == jsTokIdent && !isJSMethodModifier(prev.text) {
			return false
		}
		if prev.kind == jsTokNumber || prev.kind == jsTokString || prev.text == ")" || prev.text == "]" {
			return false
		}
		nameStart = openBracket
	default:
		return false
	}
	if nameStart == 0 {
		return false
	}
	prev := tokens[nameStart-1]
	if prev.text == ":" || prev.text == "=" {
		return false
	}
	return true
}

func isJSMethodModifier(ident string) bool {
	switch ident {
	case "async", "static", "get", "set":
		return true
	}
	return false
}

func matchJSToken(tokens []jsToken, from, step int, openTok, closeTok string) int {
	depth := 0
	for i := from; i >= 0 && i < len(tokens); i += step {
		switch tokens[i].text {
		case openTok:
			depth++
		case closeTok:
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

func skipJSTokensUntilDelimiter(tokens []jsToken, t int, stopOnComma bool) int {
	depth := 0
	for t < len(tokens) {
		switch tokens[t].text {
		case "(", "[", "{", "${":
			depth++
		case ")", "]", "}", "}$":
			if depth == 0 {
				return t
			}
			depth--
		case ",":
			if depth == 0 && stopOnComma {
				return t
			}
		case ";":
			if depth == 0 {
				return t
			}
		}
		t++
	}
	return t
}

func extractCodexCodeModeTokens(sessionCwd string, tokens []jsToken, consts map[string]string) []repositoryTouchLocation {
	return extractCodexCodeModeRange(sessionCwd, tokens, 0, len(tokens), consts)
}

func extractCodexCodeModeRange(sessionCwd string, tokens []jsToken, start, end int, consts map[string]string) []repositoryTouchLocation {
	var locations []repositoryTouchLocation
	for t := start; t+4 < end; t++ {
		if !isJSKeywordToken(tokens, t, "tools") ||
			tokens[t+1].text != "." ||
			tokens[t+2].kind != jsTokIdent ||
			tokens[t+3].text != "(" {
			continue
		}
		toolName := tokens[t+2].text
		arg := t + 4
		closeParen := matchJSToken(tokens, t+3, 1, "(", ")")
		if closeParen < 0 || closeParen >= end {
			closeParen = end
		}
		// Evaluate nested calls inside arguments before recording the outer call,
		// matching JavaScript argument evaluation order.
		locations = append(locations, extractCodexCodeModeRange(sessionCwd, tokens, arg, closeParen, consts)...)
		locations = append(locations, extractCodexCodeModeCall(sessionCwd, toolName, tokens, arg, consts)...)
		t = closeParen
	}
	return locations
}

func extractCodexCodeModeCall(sessionCwd, toolName string, tokens []jsToken, arg int, consts map[string]string) []repositoryTouchLocation {
	if toolName == "apply_patch" {
		switch {
		case tokens[arg].kind == jsTokString && tokens[arg].valid &&
			arg+1 < len(tokens) && (tokens[arg+1].text == ")" || tokens[arg+1].text == ","):
			return patchedFileTouchTargets(sessionCwd, tokens[arg].strVal)
		case tokens[arg].kind == jsTokIdent &&
			arg+1 < len(tokens) && (tokens[arg+1].text == ")" || tokens[arg+1].text == ","):
			if patch := consts[tokens[arg].text]; patch != "" {
				return patchedFileTouchTargets(sessionCwd, patch)
			}
		case tokens[arg].text == "{":
			fields := parseJSObjectLiteralTokens(tokens, arg, consts)
			if patch := fields["patch"]; patch != "" {
				return patchedFileTouchTargets(sessionCwd, patch)
			}
		}
		return nil
	}
	if tokens[arg].text != "{" {
		return nil
	}
	fields := parseJSObjectLiteralTokens(tokens, arg, consts)
	callReadOnly := db.IsReadOnlyRepositoryTouchCall("", toolName)
	var locations []repositoryTouchLocation
	base := sessionCwd
	for _, key := range []string{"workdir", "cwd"} {
		if value := fields[key]; strings.TrimSpace(value) != "" {
			base = joinTouchPath(sessionCwd, value)
			locations = append(locations, repositoryTouchLocation{path: base, readOnly: callReadOnly})
			break
		}
	}
	for _, key := range []string{"file_path", "path", "filePath", "file"} {
		if value := fields[key]; strings.TrimSpace(value) != "" {
			locations = append(locations, repositoryTouchLocation{path: joinTouchPath(base, value), readOnly: callReadOnly})
			break
		}
	}
	return locations
}

func parseJSObjectLiteralTokens(tokens []jsToken, start int, consts map[string]string) map[string]string {
	fields := map[string]string{}
	if start >= len(tokens) || tokens[start].text != "{" {
		return fields
	}
	t := start + 1
	for t < len(tokens) {
		tok := tokens[t]
		if tok.text == "}" {
			return fields
		}
		if tok.text == "," {
			t++
			continue
		}
		if tok.text == "..." || tok.text == "[" {
			clear(fields)
			t = skipJSTokensUntilDelimiter(tokens, t+1, true)
			if t < len(tokens) && tokens[t].text == "," {
				t++
			}
			continue
		}
		var key string
		quoted := false
		switch {
		case tok.kind == jsTokString && tok.valid:
			key = tok.strVal
			quoted = true
			t++
		case tok.kind == jsTokIdent:
			key = tok.text
			t++
		default:
			t = skipJSTokensUntilDelimiter(tokens, t+1, true)
			if t < len(tokens) && tokens[t].text == "," {
				t++
			}
			continue
		}
		if t >= len(tokens) {
			return fields
		}
		if tokens[t].text != ":" {
			if !quoted && (tokens[t].text == "," || tokens[t].text == "}") {
				if val, exists := consts[key]; exists {
					fields[key] = val
				} else {
					delete(fields, key)
				}
				if tokens[t].text == "," {
					t++
				}
				continue
			}
			if !quoted && (key == "get" || key == "set") && tokens[t].text != "(" {
				switch {
				case tokens[t].text == "[":
					clear(fields)
				case tokens[t].kind == jsTokString && tokens[t].valid:
					delete(fields, tokens[t].strVal)
				case tokens[t].kind == jsTokIdent:
					delete(fields, tokens[t].text)
				}
			} else {
				delete(fields, key)
			}
			t = skipJSTokensUntilDelimiter(tokens, t, true)
			if t < len(tokens) && tokens[t].text == "," {
				t++
			}
			continue
		}
		t++ // consume ':'
		if t >= len(tokens) {
			delete(fields, key)
			return fields
		}
		if t+1 < len(tokens) && (tokens[t+1].text == "," || tokens[t+1].text == "}") {
			switch {
			case tokens[t].kind == jsTokString && tokens[t].valid:
				fields[key] = tokens[t].strVal
			case tokens[t].kind == jsTokIdent:
				if val, exists := consts[tokens[t].text]; exists {
					fields[key] = val
				} else {
					delete(fields, key)
				}
			default:
				delete(fields, key)
			}
			t++
			if t < len(tokens) && tokens[t].text == "," {
				t++
			}
			continue
		}
		delete(fields, key)
		t = skipJSTokensUntilDelimiter(tokens, t, true)
		if t < len(tokens) && tokens[t].text == "," {
			t++
		}
	}
	return fields
}

func isMemberPropertyToken(tokens []jsToken, t int) bool {
	return t > 0 && (tokens[t-1].text == "." || tokens[t-1].text == "?.")
}

func isJSKeywordToken(tokens []jsToken, t int, kw string) bool {
	return tokens[t].kind == jsTokIdent && tokens[t].text == kw && !isMemberPropertyToken(tokens, t)
}

func isJSTokLiteralTerminator(tokens []jsToken, next int) bool {
	if next >= len(tokens) {
		return true
	}
	tok := tokens[next]
	switch tok.text {
	case ";", ",", ")", "}":
		return true
	case "+", ".", "?.", "[", "(", "?", "&&", "||", "??":
		return false
	}
	return tok.lineBreakBefore
}

func isJSTokContinuesBeforeNewline(tok jsToken) bool {
	if tok.kind == jsTokIdent {
		return isJSExprPrefixKeyword(tok.text)
	}
	if tok.kind != jsTokPunct {
		return false
	}
	switch tok.text {
	case ")", "]", "}", ";", ",", "++", "--":
		return false
	}
	return true
}

func isJSTokContinuesAfterNewline(tok jsToken) bool {
	if tok.kind != jsTokPunct {
		return false
	}
	switch tok.text {
	case ",", "+", "-", "*", "/", "%", "**", ".", "?.", "[", "(", "?", ":", "&&", "||", "??", "&", "|", "^", "=", "==", "===", "!=", "!==", "<", "<=", ">", ">=", "<<", ">>":
		return true
	}
	return false
}

func isJSAssignOp(op string) bool {
	switch op {
	case "=", "+=", "-=", "*=", "/=", "%=", "**=", "&&=", "||=", "??=", "&=", "|=", "^=", "<<=", ">>=", ">>>=":
		return true
	}
	return false
}

func skipJSRegexLiteral(s string, i int) (int, bool) {
	if i+1 >= len(s) || s[i] != '/' || s[i+1] == '/' || s[i+1] == '*' {
		return i, false
	}
	j := i + 1
	inClass := false
	for j < len(s) {
		c := s[j]
		if c == '\n' || c == '\r' {
			return i, false
		}
		if c == '\\' {
			j += 2
			if j > len(s) {
				return i, false
			}
			continue
		}
		if inClass {
			if c == ']' {
				inClass = false
			}
			j++
			continue
		}
		if c == '[' {
			inClass = true
			j++
			continue
		}
		if c == '/' {
			j++
			for j < len(s) && isJSIdentChar(s[j]) {
				j++
			}
			return j, true
		}
		j++
	}
	return i, false
}

func skipJSNumber(s string, i int) int {
	for i < len(s) && (isJSIdentChar(s[i]) || s[i] == '.') {
		i++
	}
	return i
}

func isJSExprPrefixKeyword(ident string) bool {
	switch ident {
	case "await", "typeof", "void", "new", "delete", "return", "yield", "throw", "in", "instanceof", "of":
		return true
	}
	return false
}

func isJSRegexPrefixKeyword(ident string) bool {
	switch ident {
	case "case", "else", "do":
		return true
	}
	return false
}

func scanJSIdent(s string, i int) (string, int, bool) {
	if i >= len(s) || !isJSIdentStart(s[i]) {
		return "", i, false
	}
	start := i
	for i < len(s) && isJSIdentChar(s[i]) {
		i++
	}
	return s[start:i], i, true
}

func skipJSComment(s string, i int) (int, bool) {
	if i+1 >= len(s) || s[i] != '/' {
		return i, false
	}
	switch s[i+1] {
	case '/':
		if nl := strings.IndexByte(s[i+2:], '\n'); nl >= 0 {
			return i + 2 + nl + 1, true
		}
		return len(s), true
	case '*':
		if end := strings.Index(s[i+2:], "*/"); end >= 0 {
			return i + 2 + end + 2, true
		}
		return len(s), true
	default:
		return i, false
	}
}

func decodeJSStringSegment(s string, i int, quote byte) (string, int, bool, bool) {
	var out strings.Builder
	valid := true
	for i < len(s) {
		c := s[i]
		if c == quote {
			return out.String(), i + 1, false, valid
		}
		if quote == '`' && c == '$' && i+1 < len(s) && s[i+1] == '{' {
			return "", i + 2, true, false
		}
		if quote != '`' && (c == '\n' || c == '\r') {
			return "", i + 1, false, false
		}
		if c != '\\' {
			out.WriteByte(c)
			i++
			continue
		}
		i++
		if i >= len(s) {
			return "", len(s), false, false
		}
		switch s[i] {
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
			if i < len(s) && s[i] == '\n' {
				i++
			}
		case 'x':
			if i+3 <= len(s) {
				if v, err := strconv.ParseUint(s[i+1:i+3], 16, 8); err == nil {
					out.WriteRune(rune(v))
					i += 3
					continue
				}
			}
			valid = false
			i++
		case 'u':
			if i+1 < len(s) && s[i+1] == '{' {
				if end := strings.IndexByte(s[i+2:], '}'); end > 0 {
					if v, err := strconv.ParseUint(s[i+2:i+2+end], 16, 32); err == nil && v <= utf8.MaxRune {
						out.WriteRune(rune(v))
						i += 2 + end + 1
						continue
					}
				}
			} else if i+5 <= len(s) {
				if v, err := strconv.ParseUint(s[i+1:i+5], 16, 16); err == nil {
					out.WriteRune(rune(v))
					i += 5
					continue
				}
			}
			valid = false
			i++
		default:
			out.WriteByte(s[i])
			i++
		}
	}
	return "", len(s), false, false
}

func isJSIdentStart(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '_' || c == '$'
}

func isJSIdentChar(c byte) bool {
	return isJSIdentStart(c) || c >= '0' && c <= '9'
}

func joinTouchPath(base, path string) string {
	if !filepath.IsAbs(path) && (runtime.GOOS == "windows" || !isWindowsTouchPath(path)) {
		path = filepath.Join(base, path)
	}
	return filepath.Clean(path)
}

func isWindowsTouchPath(path string) bool {
	return len(path) >= 3 && path[1] == ':' && (path[2] == '\\' || path[2] == '/')
}

func (o repositoryTouchObserver) reference(session db.Session, path string) (export.ProjectReference, bool) {
	if runtime.GOOS != "windows" && isWindowsTouchPath(path) {
		return export.ProjectReference{}, false
	}
	// The nearest existing ancestor locates the checkout of a file created or
	// deleted later.
	for {
		if !o.e.mayDiscoverLocalProject(session.Machine, path) {
			return export.ProjectReference{}, false
		}
		info, err := os.Stat(path)
		if err == nil {
			if !info.IsDir() {
				path = filepath.Dir(path)
			}
			break
		}
		parent := filepath.Dir(path)
		if !errors.Is(err, os.ErrNotExist) || parent == path {
			return export.ProjectReference{}, false
		}
		path = parent
	}
	identity := o.e.cachedProjectIdentity(session.Machine, path)
	if identity.gitDir == "" {
		return export.ProjectReference{}, false
	}
	project := parser.ExtractProjectFromCwd(identity.rootPath)
	if mapped, ok := o.resolve(session.Machine, identity.rootPath, project); ok {
		project = mapped
	}
	observed := session
	observed.Project, observed.Cwd = project, path
	obs, ok := o.e.projectIdentityObservation(observed)
	if !ok {
		return export.ProjectReference{}, false
	}
	ref, ok := repositoryTouchReferenceWithRoot(obs, o.scope)
	if ok {
		for parent := filepath.Dir(identity.rootPath); parent != identity.rootPath; parent = filepath.Dir(parent) {
			ancestor := obs
			ancestor.RootPath = parent
			if resolved := export.ResolveProjectReferenceFromObservation(ancestor, o.scope); resolved.Identity != nil && resolved.Identity.RootKey != "" {
				ref.LocalAncestorRootKeys = append(ref.LocalAncestorRootKeys, resolved.Identity.RootKey)
			}
			if filepath.Dir(parent) == parent {
				break
			}
		}
	}
	return ref, ok
}

// repositoryTouchReferenceWithRoot retains an opaque checkout key locally so
// later observations can recognize the same checkout after it gains a remote.
func repositoryTouchReferenceWithRoot(obs export.ProjectIdentityObservation, scope export.IdentityScope) (export.ProjectReference, bool) {
	ref, ok := export.RepositoryTouchReference(obs, scope)
	if ok && ref.Identity != nil && ref.Identity.Kind == export.ProjectKindGitRemote {
		original := export.ResolveProjectReferenceFromObservation(obs, scope)
		if original.Identity != nil {
			ref.Identity.RootKey = original.Identity.RootKey
		}
	}
	return ref, ok
}
