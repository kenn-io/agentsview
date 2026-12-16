package parser

import (
	"context"
	"fmt"
	"path"
	"regexp"
	"strconv"
	"strings"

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

// gh flags differ by subcommand, including short flags that take a value in
// one command and are boolean in another. Unknown flags are ambiguous.
func prCommandFlag(command, flag string) (takesValue, ok bool) {
	flags := map[string][2]string{
		"view":          {"-q --jq --json -t --template", "-c --comments -w --web"},
		"checkout":      {"-b --branch --worktree", "--detach -f --force --recurse-submodules"},
		"edit":          {"--add-assignee --add-label --add-project --add-reviewer --attach -B --base -b --body -F --body-file -m --milestone --remove-assignee --remove-label --remove-project --remove-reviewer -t --title", "--remove-milestone"},
		"diff":          {"--color -e --exclude", "--allow-escape-sequences --name-only --patch -w --web"},
		"checks":        {"-i --interval -q --jq --json -t --template", "--fail-fast --required --watch -w --web"},
		"comment":       {"--attach -b --body -F --body-file", "--create-if-none --delete-last --edit-last -e --editor -w --web --yes"},
		"review":        {"-b --body -F --body-file", "-a --approve -c --comment -r --request-changes"},
		"ready":         {"", "--undo"},
		"merge":         {"-A --author-email -b --body -F --body-file --match-head-commit -t --subject", "--admin --auto -d --delete-branch --disable-auto -m --merge -r --rebase -s --squash"},
		"close":         {"-c --comment", "-d --delete-branch"},
		"reopen":        {"-c --comment", ""},
		"update-branch": {"", "--rebase"},
		"lock":          {"-r --reason", ""},
		"unlock":        {"", ""},
		"revert":        {"-b --body -F --body-file -t --title", "-d --draft"},
	}
	for kind, list := range flags[command] {
		for name := range strings.FieldsSeq(list) {
			if flag == name {
				return kind == 0, true
			}
		}
	}
	return false, false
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

func shellCommand(args []*syntax.Word) (string, bool) {
	words, literal := shellWords(args)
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
				return words[i+1], true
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
		args = ghPRArgs(args)
		if args == nil {
			continue
		}
		words, literal := shellWords(args)
		if len(words) < 4 || !literal[0] || !literal[1] || !literal[2] || words[0] != "gh" || words[1] != "pr" {
			continue
		}
		if words[2] == "co" {
			words[2] = "checkout"
		}
		switch words[2] {
		case "view", "checkout", "edit", "diff", "checks", "comment", "review", "ready", "merge", "close", "reopen", "update-branch", "lock", "unlock", "revert":
		default:
			continue
		}
		selector, repo := "", ""
		specified, invalid, afterDoubleDash := false, false, false
		for i := 3; i < len(words); i++ {
			if !literal[i] {
				// An attached, quoted value cannot add shell arguments.
				if !afterDoubleDash && len(args[i].Parts) > 1 && quotedValue(args[i]) {
					if prefix, ok := args[i].Parts[0].(*syntax.Lit); ok && attachedValueFlag(words[2], prefix.Value) {
						continue
					}
				}
				invalid = true
				continue
			}
			word := words[i]
			if afterDoubleDash {
				if selector == "" {
					selector = word
				}
				continue
			}
			switch {
			case word == "--":
				afterDoubleDash = true
			case word == "-R" || word == "--repo":
				specified = true
				if i+1 >= len(words) || !literal[i+1] {
					invalid = true
					continue
				}
				i++
				repo = words[i]
			case strings.HasPrefix(word, "--repo="):
				specified = true
				repo = strings.TrimPrefix(word, "--repo=")
			case strings.HasPrefix(word, "--"):
				flag, val, attached := strings.Cut(word, "=")
				takesValue, ok := prCommandFlag(words[2], flag)
				if !ok && selector != "" {
					// An unknown option may consume a later repository flag.
					if hasTrailingRepoOrDynamic(words[i+1:], literal[i+1:]) {
						invalid = true
					}
					i = len(words)
				} else if !ok {
					invalid = true
				} else if !takesValue {
					if attached {
						if _, err := strconv.ParseBool(val); err != nil {
							invalid = true
						}
					}
				} else if !attached {
					if i+1 >= len(words) || (!literal[i+1] && !quotedValue(args[i+1])) {
						invalid = true
					} else {
						i++
					}
				}
			case strings.HasPrefix(word, "-") && len(word) > 1:
				for k := 1; k < len(word); k++ {
					short := "-" + word[k:k+1]
					rest := word[k+1:]
					if short == "-R" {
						specified = true
						if rest != "" {
							repo = strings.TrimPrefix(rest, "=")
						} else if i+1 >= len(words) || !literal[i+1] {
							invalid = true
						} else {
							i++
							repo = words[i]
						}
						break
					}
					takesValue, ok := prCommandFlag(words[2], short)
					if !ok {
						if selector != "" {
							if strings.ContainsRune(rest, 'R') || hasTrailingRepoOrDynamic(words[i+1:], literal[i+1:]) {
								invalid = true
							}
							i = len(words)
						} else {
							invalid = true
						}
						break
					}
					if takesValue {
						if rest == "" {
							if i+1 >= len(words) || (!literal[i+1] && !quotedValue(args[i+1])) {
								invalid = true
							} else {
								i++
							}
						}
						break
					}
					if val, ok := strings.CutPrefix(rest, "="); ok {
						if _, err := strconv.ParseBool(val); err != nil {
							invalid = true
						}
						break
					}
				}
			case selector == "":
				selector = word
			}
		}
		if invalid {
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
		if !specified {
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

// attachedValueFlag reports whether prefix guarantees a known value-taking flag
// already has an attached value in the same shell word (such as "--flag=",
// "-f=", "-af=", or "-fx" before a quoted expansion). A bare "-f" or "-af"
// followed by "$VAR" is rejected because an empty expansion leaves the flag
// without an attached value and causes pflag to consume the next argument.
func attachedValueFlag(command, prefix string) bool {
	if strings.HasPrefix(prefix, "--") {
		flag, _, attached := strings.Cut(prefix, "=")
		takesValue, known := prCommandFlag(command, flag)
		return attached && known && takesValue
	}
	if !strings.HasPrefix(prefix, "-") || len(prefix) < 2 {
		return false
	}
	for k := 1; k < len(prefix); k++ {
		takesValue, known := prCommandFlag(command, "-"+prefix[k:k+1])
		if !known {
			return false
		}
		if takesValue {
			return k+1 < len(prefix)
		}
		if k+1 < len(prefix) && prefix[k+1] == '=' {
			return false
		}
	}
	return false
}

// hasTrailingRepoOrDynamic reports whether any remaining word is non-literal
// or could supply a repository flag.
func hasTrailingRepoOrDynamic(words []string, literal []bool) bool {
	for j, word := range words {
		if !literal[j] || word == "--repo" || strings.HasPrefix(word, "--repo=") ||
			(strings.HasPrefix(word, "-") && !strings.HasPrefix(word, "--") && strings.ContainsRune(word[1:], 'R')) {
			return true
		}
	}
	return false
}

// splitPRRepository separates an explicit host from a -R repository and
// reports whether both parts are well formed.
func splitPRRepository(repo string) (host, name string, valid bool) {
	if strings.Count(repo, "/") == 2 {
		host, repo, _ = strings.Cut(repo, "/")
	}
	return host, repo, (host == "" || prHostRE.MatchString(host)) && repoPathRE.MatchString(repo)
}
