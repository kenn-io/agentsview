package sync

import (
	"context"
	"encoding/json/v2"
	"errors"
	"os"
	"path/filepath"
	"runtime"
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

// codexCodeModeTouchTargets extracts structured workdir/cwd, file-path, and
// apply_patch arguments passed to tools.<name>(...) calls in a Codex code-mode
// exec script, including literal const string bindings referenced by those
// calls. Shell command strings (cmd/command) are never inspected.
func codexCodeModeTouchTargets(sessionCwd, script string) []repositoryTouchLocation {
	var locations []repositoryTouchLocation
	consts := map[string]string{}
	for i := 0; i < len(script); {
		switch script[i] {
		case '"', '\'', '`':
			i = skipJSString(script, i)
			continue
		case '/':
			if next, ok := skipJSComment(script, i); ok {
				i = next
				continue
			}
			i++
			continue
		}
		if matchesJSKeyword(script, i, "const") {
			i = parseJSConstStringBindings(script, i+len("const"), consts)
			continue
		}
		if !matchesJSKeyword(script, i, "tools") {
			i++
			continue
		}
		pos := skipJSWhitespaceAndComments(script, i+len("tools"))
		if pos >= len(script) || script[pos] != '.' {
			i += len("tools")
			continue
		}
		pos = skipJSWhitespaceAndComments(script, pos+1)
		toolName, pos, ok := scanJSIdent(script, pos)
		if !ok {
			i = pos
			continue
		}
		pos = skipJSWhitespaceAndComments(script, pos)
		if pos >= len(script) || script[pos] != '(' {
			i = pos
			continue
		}
		argStart := skipJSWhitespaceAndComments(script, pos+1)
		if argStart >= len(script) {
			break
		}
		if toolName == "apply_patch" {
			switch {
			case script[argStart] == '"' || script[argStart] == '\'' || script[argStart] == '`':
				patch, next, litOK := decodeJSStringLiteral(script, argStart)
				if litOK {
					after := skipJSWhitespaceAndComments(script, next)
					if after < len(script) && (script[after] == ')' || script[after] == ',') {
						locations = append(locations, patchedFileTouchTargets(sessionCwd, patch)...)
					}
				}
				i = next
				continue
			case script[argStart] == '{':
				fields, next := parseJSObjectStringFields(script, argStart, consts)
				if patch := fields["patch"]; patch != "" {
					locations = append(locations, patchedFileTouchTargets(sessionCwd, patch)...)
				}
				i = next
				continue
			case isJSIdentStart(script[argStart]):
				ident, next, _ := scanJSIdent(script, argStart)
				after := skipJSWhitespaceAndComments(script, next)
				if after < len(script) && (script[after] == ')' || script[after] == ',') {
					if patch := consts[ident]; patch != "" {
						locations = append(locations, patchedFileTouchTargets(sessionCwd, patch)...)
					}
				}
				i = next
				continue
			}
		}
		if script[argStart] != '{' {
			i = argStart
			continue
		}
		fields, next := parseJSObjectStringFields(script, argStart, consts)
		callReadOnly := db.IsReadOnlyRepositoryTouchCall("", toolName)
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
		i = next
	}
	return locations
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

func parseJSConstStringBindings(s string, i int, consts map[string]string) int {
	i = skipJSWhitespaceAndComments(s, i)
	name, pos, ok := scanJSIdent(s, i)
	if !ok {
		return i
	}
	pos = skipJSWhitespaceAndComments(s, pos)
	if pos >= len(s) || s[pos] != '=' {
		return pos
	}
	pos = skipJSWhitespaceAndComments(s, pos+1)
	if pos >= len(s) {
		delete(consts, name)
		return pos
	}
	if s[pos] == '"' || s[pos] == '\'' || s[pos] == '`' {
		val, next, litOK := decodeJSStringLiteral(s, pos)
		after := skipJSWhitespaceAndComments(s, next)
		if litOK && isJSLiteralTerminator(s, next, after) {
			consts[name] = val
		} else {
			delete(consts, name)
		}
		return next
	}
	delete(consts, name)
	return pos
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

func parseJSObjectStringFields(s string, i int, consts map[string]string) (map[string]string, int) {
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
		var key string
		var quoted, ok bool
		switch {
		case s[i] == '"' || s[i] == '\'':
			key, i, ok = decodeJSStringLiteral(s, i)
			quoted = true
		case isJSIdentStart(s[i]):
			key, i, ok = scanJSIdent(s, i)
		default:
			i = skipJSObjectMember(s, i)
			continue
		}
		if !ok {
			i = skipJSObjectMember(s, i)
			continue
		}
		i = skipJSWhitespaceAndComments(s, i)
		if i >= len(s) {
			return fields, i
		}
		if s[i] != ':' {
			if !quoted && (s[i] == ',' || s[i] == '}') {
				if val, exists := consts[key]; exists {
					if _, seen := fields[key]; !seen {
						fields[key] = val
					}
				}
				if s[i] == ',' {
					i++
				}
				continue
			}
			i = skipJSObjectMember(s, i)
			continue
		}
		i = skipJSWhitespaceAndComments(s, i+1)
		if i >= len(s) {
			return fields, i
		}
		if s[i] == '"' || s[i] == '\'' || s[i] == '`' {
			val, next, litOK := decodeJSStringLiteral(s, i)
			after := skipJSWhitespaceAndComments(s, next)
			if litOK && after < len(s) && (s[after] == ',' || s[after] == '}') {
				if _, seen := fields[key]; !seen {
					fields[key] = val
				}
				i = after
				if s[i] == ',' {
					i++
				}
				continue
			}
			i = skipJSObjectMember(s, next)
			continue
		}
		if isJSIdentStart(s[i]) {
			ident, next, _ := scanJSIdent(s, i)
			after := skipJSWhitespaceAndComments(s, next)
			if after < len(s) && (s[after] == ',' || s[after] == '}') {
				if val, exists := consts[ident]; exists {
					if _, seen := fields[key]; !seen {
						fields[key] = val
					}
				}
				i = after
				if s[i] == ',' {
					i++
				}
				continue
			}
			i = skipJSObjectMember(s, next)
			continue
		}
		i = skipJSObjectMember(s, i)
	}
	return fields, i
}

func skipJSObjectMember(s string, i int) int {
	depth := 0
	for i < len(s) {
		switch s[i] {
		case '"', '\'', '`':
			i = skipJSString(s, i)
		case '/':
			if next, ok := skipJSComment(s, i); ok {
				i = next
			} else {
				i++
			}
		case '{', '[', '(':
			depth++
			i++
		case '}':
			if depth == 0 {
				return i
			}
			depth--
			i++
		case ']', ')':
			if depth > 0 {
				depth--
			}
			i++
		case ',':
			if depth == 0 {
				return i + 1
			}
			i++
		default:
			i++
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
