package parser

import (
	"path/filepath"
	"strings"

	"go.kenn.io/agentsview/internal/pathutil"
	"mvdan.cc/sh/v3/syntax"
)

// ShellPaths returns absolute paths named by literal shell words, without executing expansions.
func ShellPaths(command, base string, join func(base, path string) string) []string {
	var paths []string
	var walk func(syntax.Node, string, int)
	walk = func(root syntax.Node, base string, depth int) {
		add := func(word string, force bool) string {
			if strings.HasPrefix(word, "--") {
				_, word, _ = strings.Cut(word, "=")
			}
			if word == "" || word == "-" || !force && word != ".." && !strings.ContainsAny(word, `/\`) && !strings.HasPrefix(word, "~") {
				return ""
			}
			path, err := pathutil.ExpandHome(strings.ReplaceAll(word, `\ `, " "))
			if path = join(base, path); err == nil && filepath.IsAbs(path) {
				paths = append(paths, path)
				return path
			}
			return ""
		}
		syntax.Walk(root, func(node syntax.Node) bool {
			local := false
			switch n := node.(type) {
			case *syntax.Stmt:
				for _, redirect := range n.Redirs {
					if redirect.Hdoc == nil {
						walk(redirect, base, depth)
					}
				}
				n.Redirs = nil
				local = n.Background
			case *syntax.Subshell, *syntax.CmdSubst, *syntax.FuncDecl, *syntax.ProcSubst:
				local = true
			case *syntax.BinaryCmd:
				if n.Op == syntax.Pipe || n.Op == syntax.PipeAll {
					walk(n.X, base, depth)
					walk(n.Y, base, depth)
					return false
				}
			case *syntax.Word:
				word, _ := shellLiteral(n.Parts)
				add(word, false)
			case *syntax.CallExpr:
				words, literal := shellWords(n.Args)
				for _, assign := range n.Assigns {
					walk(assign, base, depth)
				}
				for _, arg := range n.Args {
					for _, part := range arg.Parts {
						walk(part, base, depth)
					}
				}
				if inner, ok := takeShellCommand(words, literal); ok && depth < 8 {
					if script, err := syntax.NewParser().Parse(strings.NewReader(inner), ""); err == nil {
						walk(script, base, depth+1)
					}
				}
				if len(words) > 0 && words[0] == "cd" {
					for _, arg := range words[1:] {
						if arg == "-" || !strings.HasPrefix(arg, "-") {
							base = add(arg, true)
							return false
						}
					}
					base = ""
					return false
				}
				saved := base
				if len(words) > 0 && words[0] == "git" {
					for len(words) >= 3 && words[1] == "-C" {
						base = add(words[2], true)
						words = words[2:]
					}
					words = words[1:]
				}
				for i, word := range words {
					add(word, i > 0 && words[i-1] == "-C")
				}
				base = saved
				return false
			}
			if local && node != root {
				walk(node, base, depth)
				return false
			}
			return true
		})
	}
	if file, err := syntax.NewParser().Parse(strings.NewReader(command), ""); err == nil {
		walk(file, base, 0)
	}
	return paths
}
