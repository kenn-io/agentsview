package parser

import (
	"path"
	"slices"
	"strings"

	"go.kenn.io/agentsview/internal/export"
	"mvdan.cc/sh/v3/syntax"
)

// PushTarget identifies an existing GitHub branch updated by a push.
type PushTarget struct {
	Repository, Branch string
}

// PushTargets accepts only reports that prove the destination is a branch.
func PushTargets(command, output string) []PushTarget {
	pushes, unsafe := 0, false
	var scan func(string, int)
	scan = func(text string, depth int) {
		if depth > 8 {
			return
		}
		file, err := syntax.NewParser().Parse(strings.NewReader(text), "")
		if err != nil {
			return
		}
		syntax.Walk(file, func(node syntax.Node) bool {
			if _, ok := node.(*syntax.FuncDecl); ok {
				return false
			}
			call, ok := node.(*syntax.CallExpr)
			if !ok {
				return true
			}
			if inner, ok := shellCommand(unwrapPRCommand(call.Args, nil)); ok {
				scan(inner, depth+1)
				return true
			}
			words, literal := shellWords(call.Args)
			git, dynamic := -1, false
			for i, word := range words {
				if literal[i] && path.Base(strings.ReplaceAll(word, `\`, "/")) == "git" {
					git = i
					break
				}
			}
			if git < 0 {
				unsafe = unsafe || pushScriptUnknown(unwrapPRCommand(call.Args, nil))
				return true
			}
			for i := git + 1; i < len(words); i++ {
				if !literal[i] {
					if !quotedValue(call.Args[i]) {
						dynamic = true
					}
					continue
				}
				if words[i] != "push" {
					continue
				}
				pushes, unsafe = pushes+1, unsafe || dynamic
				for j := i + 1; j < len(words); j++ {
					if !literal[j] {
						parts := call.Args[j].Parts
						if len(parts) > 0 {
							if quoted, ok := parts[0].(*syntax.DblQuoted); ok {
								parts = quoted.Parts
							}
						}
						prefix := ""
						if len(parts) > 0 {
							if lit, ok := parts[0].(*syntax.Lit); ok {
								prefix = lit.Value
							}
						}
						if !quotedValue(call.Args[j]) || prefix == "" || strings.HasPrefix(prefix, "-") {
							unsafe = true
						}
						continue
					}
					if len(words[j]) > 2 && strings.HasPrefix("--dry-run", words[j]) || strings.HasPrefix(words[j], "-") && !strings.HasPrefix(words[j], "--") && strings.Contains(words[j][1:], "n") { //nolint:gocritic // Check whether the option abbreviates --dry-run.
						unsafe = true
					}
				}
				break
			}
			return true
		})
	}
	scan(command, 0)
	if pushes == 0 || unsafe {
		return nil
	}
	var targets []PushTarget
	var repo string
	for line := range strings.SplitSeq(output, "\n") {
		line = strings.TrimRight(line, "\r ")
		if strings.HasPrefix(line, "To ") {
			repo = ""
			remote, ok := export.NormalizeGitRemote(strings.TrimPrefix(line, "To "))
			if ok {
				parts := strings.Split(remote, "/")
				if len(parts) == 3 && parts[0] == "github.com" {
					repo = strings.Join(parts[1:], "/")
				}
			}
			continue
		}
		if repo == "" {
			continue
		}
		branch := ""
		fields := strings.Split(line, "\t")
		if len(fields) >= 3 && (strings.TrimSpace(fields[0]) == "" || fields[0] == "+") {
			_, dst, ok := strings.Cut(fields[1], ":")
			if ok && strings.HasPrefix(dst, "refs/heads/") {
				branch = strings.TrimPrefix(dst, "refs/heads/")
			}
		}
		if branch != "" {
			targets = append(targets, PushTarget{repo, branch})
		}
	}
	return targets
}

// pushScriptUnknown reports a shell -c script that mentions push but whose
// text cannot be read, so its flags are unknown.
func pushScriptUnknown(args []*syntax.Word) bool {
	words, literal := shellWords(args)
	if len(words) < 3 || !literal[0] || !slices.Contains([]string{"sh", "bash", "zsh"}, path.Base(words[0])) {
		return false
	}
	for i := 1; i+1 < len(words); i++ {
		if literal[i] && strings.HasPrefix(words[i], "-") && !strings.HasPrefix(words[i], "--") && strings.Contains(words[i][1:], "c") {
			mentions := false
			syntax.Walk(args[i+1], func(node syntax.Node) bool {
				lit, ok := node.(*syntax.Lit)
				mentions = mentions || ok && strings.Contains(lit.Value, "push")
				return true
			})
			return !literal[i+1] && mentions
		}
	}
	return false
}
