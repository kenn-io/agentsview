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

type jsConstBinding struct {
	value string
	valid bool
}

type jsConstScopes []map[string]jsConstBinding

func (s *jsConstScopes) push() {
	*s = append(*s, nil)
}

func (s *jsConstScopes) pop() {
	if len(*s) > 1 {
		*s = (*s)[:len(*s)-1]
	}
}

func (s *jsConstScopes) set(name, value string, valid bool) {
	top := len(*s) - 1
	if (*s)[top] == nil {
		(*s)[top] = map[string]jsConstBinding{}
	}
	(*s)[top][name] = jsConstBinding{value: value, valid: valid}
}

func (s *jsConstScopes) lookup(name string) (string, bool) {
	for _, scope := range slices.Backward(*s) {
		if binding, ok := scope[name]; ok {
			return binding.value, binding.valid
		}
	}
	return "", false
}

type jsCodeModeScanner struct {
	script              string
	sessionCwd          string
	scopes              jsConstScopes
	pendingScopeShadows []string
	locations           []repositoryTouchLocation
}

// codexCodeModeTouchTargets extracts structured workdir/cwd, file-path, and
// apply_patch arguments passed to tools.<name>(...) calls in a Codex code-mode
// exec script, including block-scoped literal const string bindings referenced
// by those calls. Shell command strings (cmd/command) are never inspected.
func codexCodeModeTouchTargets(sessionCwd, script string) []repositoryTouchLocation {
	sc := jsCodeModeScanner{
		script:     script,
		sessionCwd: sessionCwd,
		scopes:     jsConstScopes{nil},
	}
	sc.scan(0, false)
	return sc.locations
}

// scan advances through script collecting tool targets and block-scoped
// bindings. When stopAtExprEnd is true, it stops at the end of a declaration
// initializer or destructuring default (comma, semicolon, unmatched closing
// delimiter, or statement-ending newline at depth 0).
func (sc *jsCodeModeScanner) scan(i int, stopAtExprEnd bool) int {
	s := sc.script
	depth := 0
	lastContinues := false
	regexAllowed := true
	checkLineBreak := func(pos int) (int, bool) {
		if !stopAtExprEnd || depth != 0 || lastContinues {
			return pos, false
		}
		next := skipJSWhitespaceAndComments(s, pos)
		if !isJSLineContinuation(s, next) {
			return next, true
		}
		return next, false
	}
	for i < len(s) {
		c := s[i]
		if c == ' ' || c == '\t' {
			i++
			continue
		}
		if c == '\r' || c == '\n' {
			if next, done := checkLineBreak(i); done {
				return next
			} else if next != i {
				i = next
				continue
			}
			i++
			continue
		}
		switch c {
		case '"', '\'', '`':
			i = skipJSString(s, i)
			lastContinues = false
			regexAllowed = false
			continue
		case '/':
			if next, ok := skipJSComment(s, i); ok {
				if strings.ContainsAny(s[i:next], "\r\n") {
					if after, done := checkLineBreak(next); done {
						return after
					} else if after != next {
						i = after
						continue
					}
				}
				i = next
				continue
			}
			if regexAllowed {
				if next, ok := skipJSRegexLiteral(s, i); ok {
					i = next
					lastContinues = false
					regexAllowed = false
					continue
				}
			}
			i++
			lastContinues = true
			regexAllowed = true
			continue
		case '{':
			sc.scopes.push()
			if len(sc.pendingScopeShadows) > 0 {
				for _, name := range sc.pendingScopeShadows {
					sc.scopes.set(name, "", false)
				}
				sc.pendingScopeShadows = nil
			}
			depth++
			i++
			lastContinues = false
			regexAllowed = true
			continue
		case '}':
			if stopAtExprEnd && depth == 0 {
				return i
			}
			sc.scopes.pop()
			if depth > 0 {
				depth--
			}
			i++
			lastContinues = false
			regexAllowed = true
			continue
		case '(', '[':
			depth++
			i++
			lastContinues = false
			regexAllowed = true
			continue
		case ')', ']':
			if stopAtExprEnd && depth == 0 {
				return i
			}
			if depth > 0 {
				depth--
			}
			i++
			lastContinues = false
			regexAllowed = false
			continue
		case ',', ';':
			if stopAtExprEnd && depth == 0 {
				return i
			}
			if c == ';' {
				sc.pendingScopeShadows = nil
			}
			i++
			lastContinues = false
			regexAllowed = true
			continue
		}
		if matchesJSKeyword(s, i, "const") {
			i = sc.scanVarDeclaration(i+len("const"), true)
			lastContinues = false
			regexAllowed = true
			continue
		}
		if matchesJSKeyword(s, i, "let") {
			i = sc.scanVarDeclaration(i+len("let"), false)
			lastContinues = false
			regexAllowed = true
			continue
		}
		if matchesJSKeyword(s, i, "var") {
			i = sc.scanVarDeclaration(i+len("var"), false)
			lastContinues = false
			regexAllowed = true
			continue
		}
		if matchesJSKeyword(s, i, "tools") {
			if next, unclosedParen, ok := sc.scanToolsCall(i); ok {
				if unclosedParen {
					depth++
					regexAllowed = true
				} else {
					regexAllowed = false
				}
				i = next
				lastContinues = false
				continue
			}
		}
		if isJSIdentStart(c) {
			ident, next, _ := scanJSIdent(s, i)
			lastContinues = isJSExprPrefixKeyword(ident)
			regexAllowed = lastContinues || isJSRegexPrefixKeyword(ident)
			i = next
			continue
		}
		if c >= '0' && c <= '9' {
			i = skipJSNumber(s, i)
			lastContinues = false
			regexAllowed = false
			continue
		}
		lastContinues = isJSBinaryOperatorChar(c)
		regexAllowed = isJSRegexPrefixPunct(c)
		i++
	}
	return i
}

func (sc *jsCodeModeScanner) scanToolsCall(i int) (int, bool, bool) {
	s := sc.script
	pos := skipJSWhitespaceAndComments(s, i+len("tools"))
	if pos >= len(s) || s[pos] != '.' {
		return i, false, false
	}
	pos = skipJSWhitespaceAndComments(s, pos+1)
	toolName, pos, ok := scanJSIdent(s, pos)
	if !ok {
		return i, false, false
	}
	pos = skipJSWhitespaceAndComments(s, pos)
	if pos >= len(s) || s[pos] != '(' {
		return i, false, false
	}
	argStart := skipJSWhitespaceAndComments(s, pos+1)
	if argStart >= len(s) {
		return argStart, true, true
	}
	finishCall := func(next int) (int, bool, bool) {
		after := skipJSWhitespaceAndComments(s, next)
		if after < len(s) && s[after] == ')' {
			return after + 1, false, true
		}
		return next, true, true
	}
	if toolName == "apply_patch" {
		switch {
		case s[argStart] == '"' || s[argStart] == '\'' || s[argStart] == '`':
			patch, next, litOK := decodeJSStringLiteral(s, argStart)
			if litOK {
				after := skipJSWhitespaceAndComments(s, next)
				if after < len(s) && (s[after] == ')' || s[after] == ',') {
					sc.locations = append(sc.locations, patchedFileTouchTargets(sc.sessionCwd, patch)...)
				}
			}
			return finishCall(next)
		case s[argStart] == '{':
			fields, next := parseJSObjectStringFields(s, argStart, &sc.scopes)
			if patch := fields["patch"]; patch != "" {
				sc.locations = append(sc.locations, patchedFileTouchTargets(sc.sessionCwd, patch)...)
			}
			return finishCall(next)
		case isJSIdentStart(s[argStart]):
			ident, next, _ := scanJSIdent(s, argStart)
			after := skipJSWhitespaceAndComments(s, next)
			if after < len(s) && (s[after] == ')' || s[after] == ',') {
				if patch, exists := sc.scopes.lookup(ident); exists && patch != "" {
					sc.locations = append(sc.locations, patchedFileTouchTargets(sc.sessionCwd, patch)...)
				}
			}
			return finishCall(next)
		}
	}
	if s[argStart] != '{' {
		return argStart, true, true
	}
	fields, next := parseJSObjectStringFields(s, argStart, &sc.scopes)
	callReadOnly := db.IsReadOnlyRepositoryTouchCall("", toolName)
	base := sc.sessionCwd
	for _, key := range []string{"workdir", "cwd"} {
		if value := fields[key]; strings.TrimSpace(value) != "" {
			base = joinTouchPath(sc.sessionCwd, value)
			sc.locations = append(sc.locations, repositoryTouchLocation{path: base, readOnly: callReadOnly})
			break
		}
	}
	for _, key := range []string{"file_path", "path", "filePath", "file"} {
		if value := fields[key]; strings.TrimSpace(value) != "" {
			sc.locations = append(sc.locations, repositoryTouchLocation{path: joinTouchPath(base, value), readOnly: callReadOnly})
			break
		}
	}
	return finishCall(next)
}

func (sc *jsCodeModeScanner) scanVarDeclaration(i int, trackLiterals bool) int {
	s := sc.script
	for i < len(s) {
		i = skipJSWhitespaceAndComments(s, i)
		if i >= len(s) {
			return i
		}
		var names []string
		var simpleName string
		switch {
		case isJSIdentStart(s[i]):
			simpleName, i, _ = scanJSIdent(s, i)
			names = []string{simpleName}
		case s[i] == '{' || s[i] == '[':
			names, i = sc.scanBindingPattern(i)
		default:
			return i
		}
		i = skipJSWhitespaceAndComments(s, i)
		if i < len(s) && (matchesJSKeyword(s, i, "of") || matchesJSKeyword(s, i, "in")) {
			sc.pendingScopeShadows = append(sc.pendingScopeShadows, names...)
			return i
		}
		if i >= len(s) || s[i] != '=' {
			for _, name := range names {
				sc.scopes.set(name, "", false)
			}
			if i < len(s) && s[i] == ',' {
				i++
				continue
			}
			if i < len(s) && s[i] == ';' {
				i++
			}
			return i
		}
		i = skipJSWhitespaceAndComments(s, i+1)
		if i >= len(s) {
			for _, name := range names {
				sc.scopes.set(name, "", false)
			}
			return i
		}
		boundLiteral := false
		if trackLiterals && simpleName != "" && (s[i] == '"' || s[i] == '\'' || s[i] == '`') {
			val, next, litOK := decodeJSStringLiteral(s, i)
			after := skipJSWhitespaceAndComments(s, next)
			if litOK && isJSLiteralTerminator(s, next, after) {
				sc.scopes.set(simpleName, val, true)
				i = after
				boundLiteral = true
			}
		}
		if !boundLiteral {
			for _, name := range names {
				sc.scopes.set(name, "", false)
			}
			i = sc.scan(i, true)
		}
		if i < len(s) && s[i] == ',' {
			i++
			continue
		}
		if i < len(s) && s[i] == ';' {
			i++
		}
		return i
	}
	return i
}

// scanBindingPattern collects bound variable names from an identifier, object,
// or array destructuring pattern while scanning default expressions and
// computed property keys for tool calls.
func (sc *jsCodeModeScanner) scanBindingPattern(i int) ([]string, int) {
	s := sc.script
	i = skipJSWhitespaceAndComments(s, i)
	if i >= len(s) {
		return nil, i
	}
	switch s[i] {
	case '[':
		i++
		var names []string
		for i < len(s) {
			i = skipJSWhitespaceAndComments(s, i)
			if i >= len(s) {
				return names, i
			}
			if s[i] == ']' {
				return names, i + 1
			}
			if s[i] == ',' {
				i++
				continue
			}
			if strings.HasPrefix(s[i:], "...") {
				i += 3
			}
			sub, next := sc.scanBindingPattern(i)
			names = append(names, sub...)
			if next == i {
				i = sc.scan(i, true)
			} else {
				i = skipJSWhitespaceAndComments(s, next)
				if i < len(s) && s[i] == '=' {
					i = sc.scan(i+1, true)
				}
			}
			i = skipJSWhitespaceAndComments(s, i)
			if i < len(s) && s[i] == ',' {
				i++
			}
		}
		return names, i
	case '{':
		i++
		var names []string
		for i < len(s) {
			i = skipJSWhitespaceAndComments(s, i)
			if i >= len(s) {
				return names, i
			}
			if s[i] == '}' {
				return names, i + 1
			}
			if s[i] == ',' {
				i++
				continue
			}
			if strings.HasPrefix(s[i:], "...") {
				sub, next := sc.scanBindingPattern(i + 3)
				names = append(names, sub...)
				i = next
				i = skipJSWhitespaceAndComments(s, i)
				if i < len(s) && s[i] == ',' {
					i++
				}
				continue
			}
			var key string
			hasIdentKey := false
			switch {
			case s[i] == '[':
				i = sc.scan(i+1, true)
				if i < len(s) && s[i] == ']' {
					i++
				}
			case s[i] == '"' || s[i] == '\'':
				i = skipJSString(s, i)
			case isJSIdentStart(s[i]):
				key, i, _ = scanJSIdent(s, i)
				hasIdentKey = true
			case s[i] >= '0' && s[i] <= '9':
				i = skipJSNumber(s, i)
			default:
				i = sc.scan(i, true)
				if i < len(s) && s[i] == ',' {
					i++
				}
				continue
			}
			i = skipJSWhitespaceAndComments(s, i)
			if i < len(s) && s[i] == ':' {
				sub, next := sc.scanBindingPattern(i + 1)
				names = append(names, sub...)
				i = skipJSWhitespaceAndComments(s, next)
			} else if hasIdentKey {
				names = append(names, key)
			}
			if i < len(s) && s[i] == '=' {
				i = sc.scan(i+1, true)
			}
			i = skipJSWhitespaceAndComments(s, i)
			if i < len(s) && s[i] == ',' {
				i++
			}
		}
		return names, i
	default:
		if isJSIdentStart(s[i]) {
			name, next, _ := scanJSIdent(s, i)
			return []string{name}, next
		}
		return nil, i
	}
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

func isJSRegexPrefixPunct(c byte) bool {
	switch c {
	case '(', '[', '{', '}', ',', ';', ':', '?', '=', '+', '-', '*', '%', '&', '|', '^', '!', '~', '<', '>':
		return true
	}
	return false
}

func isJSLineContinuation(s string, i int) bool {
	if i >= len(s) {
		return false
	}
	switch s[i] {
	case '+', '-', '*', '/', '%', '.', '[', '(', '?', ':', '&', '|', '=', '<', '>', '!':
		return true
	}
	return false
}

func isJSBinaryOperatorChar(c byte) bool {
	switch c {
	case '+', '-', '*', '%', '=', '?', ':', '&', '|', '<', '>', '!', '~', '^', '.':
		return true
	}
	return false
}

func matchesJSKeyword(s string, i int, keyword string) bool {
	if !strings.HasPrefix(s[i:], keyword) {
		return false
	}
	if i > 0 && (isJSIdentChar(s[i-1]) || s[i-1] == '.') {
		return false
	}
	end := i + len(keyword)
	return end >= len(s) || !isJSIdentChar(s[end])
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

func isJSLiteralTerminator(s string, next, after int) bool {
	if after >= len(s) {
		return true
	}
	switch s[after] {
	case ';', ',', ')', '}':
		return true
	case '+', '.', '[', '(', '?', '&', '|':
		return false
	}
	return strings.ContainsAny(s[next:after], "\r\n")
}

func parseJSObjectStringFields(s string, i int, scopes *jsConstScopes) (map[string]string, int) {
	fields := map[string]string{}
	if i >= len(s) || s[i] != '{' {
		return fields, i
	}
	i++
	for i < len(s) {
		i = skipJSWhitespaceAndComments(s, i)
		if i >= len(s) {
			return fields, i
		}
		if s[i] == '}' {
			return fields, i + 1
		}
		if strings.HasPrefix(s[i:], "...") {
			clear(fields)
			i = skipJSObjectMember(s, i+3, true)
			continue
		}
		if s[i] == '[' {
			clear(fields)
			i = skipJSObjectMember(s, i, true)
			continue
		}
		var key string
		var quoted, ok bool
		switch {
		case s[i] == '"' || s[i] == '\'':
			key, i, ok = decodeJSStringLiteral(s, i)
			quoted = true
		case isJSIdentStart(s[i]):
			key, i, ok = scanJSIdent(s, i)
		default:
			i = skipJSObjectMember(s, i, true)
			continue
		}
		if !ok {
			i = skipJSObjectMember(s, i, true)
			continue
		}
		i = skipJSWhitespaceAndComments(s, i)
		if i >= len(s) {
			return fields, i
		}
		if s[i] != ':' {
			if !quoted && (s[i] == ',' || s[i] == '}') {
				if val, exists := scopes.lookup(key); exists {
					fields[key] = val
				} else {
					delete(fields, key)
				}
				if s[i] == ',' {
					i++
				}
				continue
			}
			if !quoted && (key == "get" || key == "set") && s[i] != '(' {
				switch {
				case s[i] == '[':
					clear(fields)
				case s[i] == '"' || s[i] == '\'':
					if prop, next, propOK := decodeJSStringLiteral(s, i); propOK {
						delete(fields, prop)
						i = next
					}
				case isJSIdentStart(s[i]):
					prop, next, _ := scanJSIdent(s, i)
					delete(fields, prop)
					i = next
				}
			} else {
				delete(fields, key)
			}
			i = skipJSObjectMember(s, i, true)
			continue
		}
		i = skipJSWhitespaceAndComments(s, i+1)
		if i >= len(s) {
			delete(fields, key)
			return fields, i
		}
		if s[i] == '"' || s[i] == '\'' || s[i] == '`' {
			val, next, litOK := decodeJSStringLiteral(s, i)
			after := skipJSWhitespaceAndComments(s, next)
			if litOK && after < len(s) && (s[after] == ',' || s[after] == '}') {
				fields[key] = val
				i = after
				if s[i] == ',' {
					i++
				}
				continue
			}
			delete(fields, key)
			i = skipJSObjectMember(s, next, false)
			continue
		}
		if isJSIdentStart(s[i]) {
			ident, next, _ := scanJSIdent(s, i)
			after := skipJSWhitespaceAndComments(s, next)
			if after < len(s) && (s[after] == ',' || s[after] == '}') {
				if val, exists := scopes.lookup(ident); exists {
					fields[key] = val
				} else {
					delete(fields, key)
				}
				i = after
				if s[i] == ',' {
					i++
				}
				continue
			}
			delete(fields, key)
			i = skipJSObjectMember(s, next, isJSExprPrefixKeyword(ident) || isJSRegexPrefixKeyword(ident))
			continue
		}
		delete(fields, key)
		i = skipJSObjectMember(s, i, true)
	}
	return fields, i
}

func skipJSObjectMember(s string, i int, regexAllowed bool) int {
	depth := 0
	for i < len(s) {
		c := s[i]
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' {
			i++
			continue
		}
		switch c {
		case '"', '\'', '`':
			i = skipJSString(s, i)
			regexAllowed = false
		case '/':
			if next, ok := skipJSComment(s, i); ok {
				i = next
			} else if regexAllowed {
				if next, ok := skipJSRegexLiteral(s, i); ok {
					i = next
					regexAllowed = false
				} else {
					i++
					regexAllowed = true
				}
			} else {
				i++
				regexAllowed = true
			}
		case '{', '[', '(':
			depth++
			i++
			regexAllowed = true
		case '}':
			if depth == 0 {
				return i
			}
			depth--
			i++
			regexAllowed = true
		case ']', ')':
			if depth > 0 {
				depth--
			}
			i++
			regexAllowed = false
		case ',':
			if depth == 0 {
				return i + 1
			}
			i++
			regexAllowed = true
		default:
			if isJSIdentStart(c) {
				ident, next, _ := scanJSIdent(s, i)
				regexAllowed = isJSExprPrefixKeyword(ident) || isJSRegexPrefixKeyword(ident)
				i = next
			} else if c >= '0' && c <= '9' {
				i = skipJSNumber(s, i)
				regexAllowed = false
			} else {
				regexAllowed = isJSRegexPrefixPunct(c)
				i++
			}
		}
	}
	return i
}

func skipJSWhitespaceAndComments(s string, i int) int {
	for i < len(s) {
		switch s[i] {
		case ' ', '\t', '\r', '\n':
			i++
		case '/':
			next, ok := skipJSComment(s, i)
			if !ok {
				return i
			}
			i = next
		default:
			return i
		}
	}
	return i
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

func skipJSString(s string, i int) int {
	quote := s[i]
	i++
	for i < len(s) {
		c := s[i]
		if c == '\\' {
			i += 2
			continue
		}
		if c == quote {
			return i + 1
		}
		if quote != '`' && (c == '\n' || c == '\r') {
			return i + 1
		}
		i++
	}
	return len(s)
}

func decodeJSStringLiteral(s string, i int) (string, int, bool) {
	if i >= len(s) {
		return "", i, false
	}
	quote := s[i]
	if quote != '"' && quote != '\'' && quote != '`' {
		return "", i, false
	}
	var out strings.Builder
	i++
	valid := true
	for i < len(s) {
		c := s[i]
		if c == quote {
			return out.String(), i + 1, valid
		}
		if quote == '`' && c == '$' && i+1 < len(s) && s[i+1] == '{' {
			valid = false
		}
		if quote != '`' && (c == '\n' || c == '\r') {
			return "", i + 1, false
		}
		if c != '\\' {
			out.WriteByte(c)
			i++
			continue
		}
		i++
		if i >= len(s) {
			return "", len(s), false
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
	return "", len(s), false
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
