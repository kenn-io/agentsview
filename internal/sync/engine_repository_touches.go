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
	"time"
	"unicode/utf8"

	"github.com/tdewolff/parse/v2"
	"github.com/tdewolff/parse/v2/js"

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
		live := touchObservedLive(msgs[i].Timestamp, time.Now())
		for j := range msgs[i].ToolCalls {
			o.observeCall(session, &msgs[i].ToolCalls[j], live)
		}
	}
}

// liveTouchWindow bounds how long after a call a checkout read from disk still
// counts as the one the call ran in.
const liveTouchWindow = 5 * time.Minute

// touchObservedLive reports whether a call stamped timestamp is observed close
// enough to it for the checkout on disk to be the one the call ran in. An
// import or reparse of old calls only discovers today's checkout.
func touchObservedLive(timestamp string, now time.Time) bool {
	at, err := time.Parse(time.RFC3339Nano, timestamp)
	if err != nil {
		return false
	}
	age := now.Sub(at)
	return age >= -time.Minute && age <= liveTouchWindow
}

func (o repositoryTouchObserver) observeCall(session db.Session, call *db.ToolCall, live bool) {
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
		ref.ObservedLive = live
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

// codexCodeModeTouchTargets parses a Codex code-mode exec JavaScript script
// into an AST and extracts structured workdir/cwd, file-path, and apply_patch
// arguments passed to global tools.<name>(...) calls, resolving lexically
// scoped const string bindings. Shell command strings (cmd/command) are never
// inspected.
func codexCodeModeTouchTargets(sessionCwd, script string) []repositoryTouchLocation {
	if !strings.Contains(script, "tools") {
		return nil
	}
	ast, err := js.Parse(parse.NewInputString(script), js.Options{Inline: true})
	if err != nil {
		ast, err = js.Parse(parse.NewInputString(script), js.Options{})
		if err != nil {
			return nil
		}
	}
	consts := collectJSConstStrings(ast)
	w := &codexCodeModeWalker{
		sessionCwd: sessionCwd,
		consts:     consts,
	}
	js.Walk(w, ast)
	return w.locations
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

type codexCodeModeWalker struct {
	sessionCwd string
	consts     map[*js.Var]string
	locations  []repositoryTouchLocation
}

func (w *codexCodeModeWalker) Enter(n js.INode) js.IVisitor {
	switch n := n.(type) {
	case *js.IfStmt:
		js.Walk(w, n.Cond)
		js.Walk(w, n.Body)
		js.Walk(w, n.Else)
		return nil
	case *js.WhileStmt:
		js.Walk(w, n.Cond)
		js.Walk(w, n.Body)
		return nil
	case *js.ForStmt:
		js.Walk(w, n.Init)
		js.Walk(w, n.Cond)
		if n.Body != nil {
			js.Walk(w, n.Body)
		}
		js.Walk(w, n.Post)
		return nil
	case *js.ForInStmt:
		js.Walk(w, n.Value)
		js.Walk(w, n.Init)
		if n.Body != nil {
			js.Walk(w, n.Body)
		}
		return nil
	case *js.ForOfStmt:
		js.Walk(w, n.Value)
		js.Walk(w, n.Init)
		if n.Body != nil {
			js.Walk(w, n.Body)
		}
		return nil
	case *js.SwitchStmt:
		js.Walk(w, n.Init)
		for i := range n.List {
			js.Walk(w, &n.List[i])
		}
		return nil
	case *js.CaseClause:
		js.Walk(w, n.Cond)
		for i := range n.List {
			js.Walk(w, n.List[i])
		}
		return nil
	case *js.WithStmt:
		js.Walk(w, n.Cond)
		return nil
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
		return nil
	case *js.FuncDecl:
		js.Walk(w, &n.Params)
		js.Walk(w, &n.Body)
		return nil
	case *js.MethodDecl:
		js.Walk(w, &n.Name)
		js.Walk(w, &n.Params)
		js.Walk(w, &n.Body)
		return nil
	case *js.ArrowFunc:
		js.Walk(w, &n.Params)
		js.Walk(w, &n.Body)
		return nil
	case *js.TemplateExpr:
		js.Walk(w, n.Tag)
		for i := range n.List {
			js.Walk(w, &n.List[i])
		}
		return nil
	case *js.NewExpr:
		js.Walk(w, n.X)
		if n.Args != nil {
			js.Walk(w, n.Args)
		}
		return nil
	case *js.CallExpr:
		js.Walk(w, n.X)
		js.Walk(w, &n.Args)
		w.locations = append(w.locations, extractCodexCodeModeCall(w.sessionCwd, n, w.consts)...)
		return nil
	}
	return w
}

func (w *codexCodeModeWalker) Exit(js.INode) {}

func extractCodexCodeModeCall(sessionCwd string, call *js.CallExpr, consts map[*js.Var]string) []repositoryTouchLocation {
	if len(call.Args.List) == 0 || call.Args.List[0].Rest {
		return nil
	}
	dot, ok := unwrapJSGroup(call.X).(*js.DotExpr)
	if !ok {
		return nil
	}
	toolsVar, ok := unwrapJSGroup(dot.X).(*js.Var)
	if !ok {
		return nil
	}
	toolsVar = resolveJSVar(toolsVar)
	if toolsVar.Decl != js.NoDecl || string(toolsVar.Data) != "tools" {
		return nil
	}
	prop, ok := dot.Y.(js.LiteralExpr)
	if !ok {
		return nil
	}
	toolName := string(prop.Data)
	arg := unwrapJSGroup(call.Args.List[0].Value)
	if toolName == "apply_patch" {
		if patch, ok := resolveJSStringExpr(arg, consts); ok && patch != "" {
			return patchedFileTouchTargets(sessionCwd, patch)
		}
		if obj, ok := arg.(*js.ObjectExpr); ok {
			fields := parseJSObjectExpr(obj, consts)
			if patch := fields["patch"]; patch != "" {
				return patchedFileTouchTargets(sessionCwd, patch)
			}
		}
		return nil
	}
	obj, ok := arg.(*js.ObjectExpr)
	if !ok {
		return nil
	}
	fields := parseJSObjectExpr(obj, consts)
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
					out.WriteRune(rune(v))
					i += 5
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
