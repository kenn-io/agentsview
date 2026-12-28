package parser

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/spf13/pflag"
	"mvdan.cc/sh/v3/syntax"
)

var (
	repoPathRE = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
	prHostRE   = regexp.MustCompile(`^[A-Za-z0-9.-]+(?::[0-9]+)?$`)
)

func shellLiteral(parts []syntax.WordPart) (string, bool) {
	var b strings.Builder
	for _, part := range parts {
		switch v := part.(type) {
		case *syntax.Lit:
			b.WriteString(v.Value)
		case *syntax.SglQuoted:
			if v.Dollar {
				return "", false
			}
			b.WriteString(v.Value)
		case *syntax.DblQuoted:
			if v.Dollar {
				return "", false
			}
			value, ok := shellLiteral(v.Parts)
			if !ok {
				return "", false
			}
			b.WriteString(value)
		default:
			return "", false
		}
	}
	return b.String(), true
}

func shellWords(args []*syntax.Word) ([]string, []bool) {
	words := make([]string, len(args))
	literal := make([]bool, len(args))
	for i, word := range args {
		words[i], literal[i] = shellLiteral(word.Parts)
	}
	return words, literal
}

// quotedValue stays one argument when it contains a simple shell variable.
func quotedValue(word *syntax.Word) bool {
	for _, part := range word.Parts {
		switch p := part.(type) {
		case *syntax.Lit:
			if strings.ContainsAny(p.Value, "*?[~") {
				return false
			}
		case *syntax.SglQuoted:
		case *syntax.DblQuoted:
			if p.Dollar {
				return false
			}
			for _, inner := range p.Parts {
				switch v := inner.(type) {
				case *syntax.Lit:
				case *syntax.ParamExp:
					if v.Param == nil || v.Param.Value == "@" || v.Param.Value == "*" || v.Index != nil || v.Exp != nil || v.Repl != nil || v.Slice != nil || v.NestedParam != nil {
						return false
					}
				default:
					return false
				}
			}
		default:
			return false
		}
	}
	return true
}

// Mirror flag names, shorthands and argument counts from GitHub CLI. Only
// the repository and selector matter here, so other values stay opaque.
// See the NewCmd* constructors registered by
// https://github.com/cli/cli/blob/v2.106.0/pkg/cmd/pr/pr.go
// and the shared flags in pkg/cmdutil/{repo_override,json_flags}.go.
func prCommandFlags(command string, repo *string) *pflag.FlagSet {
	fs := pflag.NewFlagSet(command, pflag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVarP(repo, "repo", "R", "", "")
	switch command {
	case "view", "checks":
		fs.String("json", "", "")
		fs.StringP("jq", "q", "", "")
		fs.StringP("template", "t", "", "")
		fs.BoolP("web", "w", false, "")
		if command == "view" {
			fs.BoolP("comments", "c", false, "")
		} else {
			fs.StringP("interval", "i", "", "")
			fs.Bool("fail-fast", false, "")
			fs.Bool("required", false, "")
			fs.Bool("watch", false, "")
		}
	case "checkout", "co":
		fs.StringP("branch", "b", "", "")
		fs.String("worktree", "", "")
		fs.Bool("detach", false, "")
		fs.BoolP("force", "f", false, "")
		fs.Bool("recurse-submodules", false, "")
	case "edit":
		fs.StringP("base", "B", "", "")
		fs.StringP("milestone", "m", "", "")
		fs.Bool("remove-milestone", false, "")
		for _, field := range []string{"assignee", "label", "project", "reviewer"} {
			fs.String("add-"+field, "", "")
			fs.String("remove-"+field, "", "")
		}
	case "diff":
		fs.String("color", "", "")
		fs.StringP("exclude", "e", "", "")
		fs.Bool("allow-escape-sequences", false, "")
		fs.Bool("name-only", false, "")
		fs.Bool("patch", false, "")
		fs.BoolP("web", "w", false, "")
	case "comment":
		fs.Bool("create-if-none", false, "")
		fs.Bool("delete-last", false, "")
		fs.Bool("edit-last", false, "")
		fs.BoolP("editor", "e", false, "")
		fs.BoolP("web", "w", false, "")
		fs.Bool("yes", false, "")
	case "review":
		fs.BoolP("approve", "a", false, "")
		fs.BoolP("comment", "c", false, "")
		fs.BoolP("request-changes", "r", false, "")
	case "ready":
		fs.Bool("undo", false, "")
	case "merge":
		fs.StringP("author-email", "A", "", "")
		fs.String("match-head-commit", "", "")
		fs.StringP("subject", "t", "", "")
		fs.Bool("admin", false, "")
		fs.Bool("auto", false, "")
		fs.BoolP("delete-branch", "d", false, "")
		fs.Bool("disable-auto", false, "")
		fs.BoolP("merge", "m", false, "")
		fs.BoolP("rebase", "r", false, "")
		fs.BoolP("squash", "s", false, "")
	case "close", "reopen":
		fs.StringP("comment", "c", "", "")
		if command == "close" {
			fs.BoolP("delete-branch", "d", false, "")
		}
	case "update-branch":
		fs.Bool("rebase", false, "")
	case "lock": // pkg/cmd/issue/lock/lock.go
		fs.StringP("reason", "r", "", "")
	case "unlock":
	case "revert":
		fs.BoolP("draft", "d", false, "")
	default:
		return nil
	}
	switch command {
	case "edit", "comment", "review", "merge", "revert":
		fs.StringP("body", "b", "", "")
		fs.StringP("body-file", "F", "", "")
	}
	if command == "edit" || command == "comment" {
		fs.String("attach", "", "") // internal/attachments/flags.go
	}
	if command == "edit" || command == "revert" {
		fs.StringP("title", "t", "", "")
	}
	return fs
}

// unwrapPRCommand removes execution wrappers whose arguments have fixed roles.
func unwrapPRCommand(args []*syntax.Word, canceled func() bool) []*syntax.Word {
	words, literal := shellWords(args)
	for at := 0; at < len(args) && (canceled == nil || !canceled()); {
		if !literal[at] {
			return nil
		}
		switch words[at] {
		case "command", "env":
			at += wrappedCommandStart(words[at:], literal[at:])
		case "timeout":
			i := at + 1
			for i < len(words) && literal[i] && strings.HasPrefix(words[i], "-") {
				flag := words[i]
				i++
				switch flag {
				case "--":
					goto duration
				case "-k", "--kill-after", "-s", "--signal":
					i++
				case "--foreground", "--preserve-status", "-v", "--verbose":
				default:
					if !strings.HasPrefix(flag, "--kill-after=") && !strings.HasPrefix(flag, "--signal=") {
						return nil
					}
				}
			}
		duration:
			if i >= len(words) || !literal[i] || words[i] == "" {
				return nil
			}
			at = i + 1
		default:
			return args[at:]
		}
	}
	return nil
}

func wrappedCommandStart(words []string, literal []bool) int {
	i := 1
	for i < len(words) && literal[i] && (words[0] == "command" && words[i] == "-p" || words[0] == "env" && strings.Contains(words[i], "=")) {
		i++
	}
	if i < len(words) && literal[i] && words[i] == "--" {
		i++
	}
	return i
}

// ghPRArgs moves inherited repository flags after the PR action.
func ghPRArgs(args []*syntax.Word) []*syntax.Word {
	words, literal := shellWords(args)
	if len(words) == 0 || !literal[0] || words[0] != "gh" {
		return nil
	}
	i := 1
	for i < len(words) && literal[i] && strings.HasPrefix(words[i], "-") {
		switch {
		case words[i] == "-R" || words[i] == "--repo":
			i += 2
		case strings.HasPrefix(words[i], "-R") && len(words[i]) > 2, strings.HasPrefix(words[i], "--repo="):
			i++
		default:
			return nil
		}
	}
	if i+1 >= len(args) || !literal[i] || !literal[i+1] || words[i] != "pr" {
		return nil
	}
	result := append([]*syntax.Word{args[0], args[i], args[i+1]}, args[1:i]...)
	return append(result, args[i+2:]...)
}

// ShellScript returns the literal script passed to a single shell invocation.
func ShellScript(command string) (string, bool) {
	file, err := syntax.NewParser().Parse(strings.NewReader(command), "")
	if err != nil || len(file.Stmts) != 1 {
		return "", false
	}
	call, ok := file.Stmts[0].Cmd.(*syntax.CallExpr)
	if !ok {
		return "", false
	}
	return shellCommand(call.Args)
}

func shellCommand(args []*syntax.Word) (string, bool) {
	return takeShellCommand(shellWords(args))
}

// takeShellCommand removes the script from the words left to scan as paths.
func takeShellCommand(words []string, literal []bool) (string, bool) {
	if len(words) < 3 || !literal[0] {
		return "", false
	}
	switch path.Base(words[0]) {
	case "sh", "bash", "zsh":
	default:
		return "", false
	}
	for i := 1; i < len(words); i++ {
		if !literal[i] || !strings.HasPrefix(words[i], "-") || strings.HasPrefix(words[i], "--") {
			return "", false
		}
		if strings.Contains(words[i][1:], "n") {
			return "", false
		}
		if strings.Contains(words[i][1:], "c") {
			if i+1 < len(words) && literal[i+1] {
				script := words[i+1]
				words[i+1] = ""
				return script, true
			}
			return "", false
		}
	}
	return "", false
}

// MayContainPRCommand reports whether text could possibly hold a literal
// `gh` + `pr` shell invocation under shellLiteral's quoting rules. Callers may
// use it as a fast reject before JSON or shell parsing; false guarantees
// AnalyzePRCommand returns no links.
func MayContainPRCommand(text string) bool {
	return containsQuotedPair(text, 'g', 'h') && containsQuotedPair(text, 'p', 'r')
}

// containsQuotedPair reports whether a appears before b with only shell
// quoting or line-continuation characters between them.
func containsQuotedPair(s string, a, b byte) bool {
	for i := 0; i < len(s); {
		idx := strings.IndexByte(s[i:], a)
		if idx < 0 {
			return false
		}
		j := i + idx + 1
		for j < len(s) {
			switch s[j] {
			case '\'', '"', '\\', '\r', '\n':
				j++
			default:
				goto check
			}
		}
	check:
		if j < len(s) && s[j] == b {
			return true
		}
		i = i + idx + 1
	}
	return false
}

// AnalyzePRCommand finds PR links in a single shell invocation.
func AnalyzePRCommand(ctx context.Context, command string) ([]PRLink, error) {
	return analyzePRCommand(ctx, command, strings.Contains(command, "GH_HOST"), 0)
}

func analyzePRCommand(ctx context.Context, command string, hostUnknown bool, depth int) ([]PRLink, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	file, err := syntax.NewParser().Parse(strings.NewReader(command), "")
	if err != nil {
		return nil, ctx.Err()
	}
	var calls []*syntax.CallExpr
	syntax.Walk(file, func(node syntax.Node) bool {
		if _, ok := node.(*syntax.FuncDecl); ok {
			return false
		}
		if call, ok := node.(*syntax.CallExpr); ok {
			calls = append(calls, call)
		}
		return true
	})
	var links [][]PRLink
	for _, call := range calls {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		args := unwrapPRCommand(call.Args, func() bool { return ctx.Err() != nil })
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if inner, ok := shellCommand(args); ok && depth < 8 {
			found, err := analyzePRCommand(ctx, inner, hostUnknown || strings.Contains(inner, "GH_HOST"), depth+1)
			if err != nil {
				return nil, err
			}
			links = append(links, found)
			continue
		}
		selector, repo := prCommandTarget(ghPRArgs(args))
		if selector == "" {
			continue
		}
		if strings.HasPrefix(selector, "https://") || strings.HasPrefix(selector, "http://") {
			found, err := PromptPRLinksContext(ctx, selector)
			if err != nil {
				return nil, err
			}
			links = append(links, found)
			continue
		}
		number, err := strconv.Atoi(strings.TrimPrefix(selector, "#"))
		if err != nil || number <= 0 {
			continue
		}
		if repo == "" {
			continue
		}
		explicitHost, repo, valid := splitPRRepository(repo)
		if !valid {
			continue
		}
		selectedHost := explicitHost
		if selectedHost == "" && !hostUnknown {
			selectedHost = "github.com"
		}
		if selectedHost == "" {
			continue
		}
		if link, ok := NewPRLink(fmt.Sprintf("https://%s/%s/pull/%d", selectedHost, repo, number), repo, number); ok {
			links = append(links, []PRLink{link})
		}
	}
	return CombinePRLinks(links...), nil
}

// Parse literal runs together. At a shell expansion, pflag tells us whether
// the preceding flag requires a value. Only a single quoted argument is safe.
func prCommandTarget(args []*syntax.Word) (selector, repo string) {
	if len(args) < 4 {
		return "", ""
	}
	command, _ := shellLiteral(args[2].Parts)
	fs := prCommandFlags(command, &repo)
	if fs == nil {
		return "", ""
	}
	args = args[3:]
	words, literal := shellWords(args)
	start := 0
	for i := 0; i <= len(words); i++ {
		if i < len(words) && literal[i] {
			continue
		}
		err := fs.Parse(words[start:i])
		if selector == "" {
			selector = fs.Arg(0)
		}
		if i == len(words) {
			if err == nil || selector != "" && safeUnknownFlag(fs, err, words[start:i]) {
				return selector, repo
			}
			return "", ""
		}
		if fs.ArgsLenAtDash() >= 0 || !quotedValue(args[i]) {
			return "", ""
		}
		if err != nil {
			missing, ok := errors.AsType[*pflag.ValueRequiredError](err)
			if !ok || missing.GetFlag().Name == "repo" {
				return "", ""
			}
		} else if !attachedValueFlag(fs, args[i]) {
			return "", ""
		}
		start = i + 1
	}
	return "", ""
}

// Parse the literal prefix alone. If the expansion is empty, -ab"$BODY"
// could consume the next word, while -ab="$BODY" still has a value.
func attachedValueFlag(fs *pflag.FlagSet, word *syntax.Word) bool {
	prefix, ok := word.Parts[0].(*syntax.Lit)
	if !ok {
		return false
	}
	attached := false
	err := fs.ParseAll([]string{prefix.Value}, func(flag *pflag.Flag, _ string) error {
		attached = flag.NoOptDefVal == "" && flag.Name != "repo"
		return nil
	})
	return err == nil && attached
}

// A future flag after the selector is safe only if pflag got past every
// possible repository override. Reparse through the last candidate without
// setting flags again. A missing value at that cut is expected for -R repo.
func safeUnknownFlag(fs *pflag.FlagSet, err error, words []string) bool {
	if _, unknown := errors.AsType[*pflag.NotExistError](err); !unknown {
		return false
	}
	for i, word := range slices.Backward(words) {
		if word == "--repo" || strings.HasPrefix(word, "--repo=") ||
			(strings.HasPrefix(word, "-") && !strings.HasPrefix(word, "--") && strings.ContainsRune(word, 'R')) {
			err := fs.ParseAll(words[:i+1], func(*pflag.Flag, string) error { return nil })
			_, missing := errors.AsType[*pflag.ValueRequiredError](err)
			return err == nil || missing
		}
	}
	return true
}

// splitPRRepository separates an explicit host from a -R repository and
// reports whether both parts are well formed.
func splitPRRepository(repo string) (host, name string, valid bool) {
	if strings.Count(repo, "/") == 2 {
		host, repo, _ = strings.Cut(repo, "/")
	}
	return host, repo, (host == "" || prHostRE.MatchString(host)) && repoPathRE.MatchString(repo)
}
