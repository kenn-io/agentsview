package parser

import (
	"strings"

	"go.kenn.io/agentsview/internal/export"
	"mvdan.cc/sh/v3/syntax"
)

// PushTarget identifies an existing GitHub branch updated by a push.
type PushTarget struct {
	Host, Repository, Branch string
}

// PushTargets accepts only reports that prove the destination is a branch.
func PushTargets(command, output string) []PushTarget {
	pushes := 0
	unsafe := false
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
			if inner, ok := shellCommand(call.Args); ok {
				scan(inner, depth+1)
				return true
			}
			words, literal := shellWords(call.Args)
			if len(words) < 2 || !literal[0] || words[0] != "git" {
				return true
			}
			for i := 1; i < len(words); i++ {
				if !literal[i] {
					if !quotedValue(call.Args[i]) {
						unsafe = true
					}
					continue
				}
				if words[i] != "push" {
					continue
				}
				pushes++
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
					if len(words[j]) > 2 && strings.HasPrefix("--dry-run", words[j]) || strings.HasPrefix(words[j], "-") && !strings.HasPrefix(words[j], "--") && strings.Contains(words[j][1:], "n") {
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
	var host, repo string
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimRight(line, "\r ")
		if strings.HasPrefix(line, "To ") {
			host, repo = "", ""
			remote, ok := export.NormalizeGitRemote(strings.TrimPrefix(line, "To "))
			if ok {
				parts := strings.Split(remote, "/")
				if len(parts) == 3 && parts[0] == "github.com" {
					host, repo = parts[0], strings.Join(parts[1:], "/")
				}
			}
			continue
		}
		if host == "" {
			continue
		}
		branch := ""
		fields := strings.Split(line, "\t")
		if len(fields) >= 3 && (strings.TrimSpace(fields[0]) == "" || fields[0] == "+") {
			_, dst, ok := strings.Cut(fields[1], ":")
			if ok && strings.HasPrefix(dst, "refs/heads/") && strings.Contains(fields[2], "..") {
				branch = strings.TrimPrefix(dst, "refs/heads/")
			}
		}
		if branch != "" {
			targets = append(targets, PushTarget{host, repo, branch})
		}
	}
	return targets
}
