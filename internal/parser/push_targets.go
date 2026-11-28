package parser

import (
	"regexp"
	"strings"

	"go.kenn.io/agentsview/internal/export"
	"mvdan.cc/sh/v3/syntax"
)

// PushTarget identifies an existing GitHub branch updated by a push.
type PushTarget struct {
	Host, Repository, Branch string
}

var pushUpdateRE = regexp.MustCompile(`^\s*\+?\s*[0-9a-fA-F]+\.\.{1,2}[0-9a-fA-F]+\s+(\S+)\s+->\s+(\S+)(?:\s+\(forced update\))?\s*$`)

// PushTargets accepts only reports that prove the destination is a branch.
func PushTargets(command, output string) []PushTarget {
	destinations := map[string]string{}
	pushes := 0
	dry := false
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
					return true
				}
				if words[i] != "push" {
					continue
				}
				pushes++
				for j := i + 1; j < len(words); j++ {
					if !literal[j] {
						continue
					}
					if words[j] == "--dry-run" || strings.HasPrefix(words[j], "-") && !strings.HasPrefix(words[j], "--") && strings.Contains(words[j][1:], "n") {
						dry = true
					}
					src, dst, ok := strings.Cut(strings.TrimPrefix(words[j], "+"), ":")
					if ok && src != "" && strings.HasPrefix(dst, "refs/heads/") {
						destinations[src] = dst
					}
				}
				break
			}
			return true
		})
	}
	scan(command, 0)
	if pushes != 1 || dry {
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
		} else if match := pushUpdateRE.FindStringSubmatch(line); match != nil {
			dst := match[2]
			if strings.HasPrefix(dst, "refs/heads/") {
				branch = strings.TrimPrefix(dst, "refs/heads/")
			} else if !strings.HasPrefix(dst, "refs/") {
				if ref, ok := destinations[match[1]]; ok && strings.TrimPrefix(ref, "refs/heads/") == dst {
					branch = dst
				}
			}
		}
		if branch != "" {
			targets = append(targets, PushTarget{host, repo, branch})
		}
	}
	return targets
}
