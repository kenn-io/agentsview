package parser

import (
	"path/filepath"
	"strings"

	"go.kenn.io/agentsview/internal/pathutil"
	"mvdan.cc/sh/v3/syntax"
)

// ShellPaths returns absolute paths named by literal shell words, without executing expansions.
func ShellPaths(command, base string, join func(base, path string) string) []string {
	return shellPaths(command, base, join, 0)
}

func shellPaths(command, base string, join func(string, string) string, depth int) []string {
	file, err := syntax.NewParser().Parse(strings.NewReader(command), "")
	if err != nil {
		return nil
	}
	var paths []string
	var walk func(syntax.Node, string)
	walk = func(root syntax.Node, base string) {
		add := func(word string, force bool) string {
			if strings.HasPrefix(word, "--") {
				_, word, _ = strings.Cut(word, "=")
			}
			if word == "" || word == "-" || !force && word != ".." && !strings.ContainsAny(word, `/\`) && !strings.HasPrefix(word, "~") {
				return ""
			}
			path, err := pathutil.ExpandHome(word)
			if err == nil {
				if path = join(base, path); filepath.IsAbs(path) {
					paths = append(paths, path)
					return path
				}
			}
			return ""
		}
		syntax.Walk(root, func(node syntax.Node) bool {
			switch n := node.(type) {
			case *syntax.Subshell, *syntax.CmdSubst, *syntax.FuncDecl, *syntax.ProcSubst:
				if node != root {
					walk(node, base)
					return false
				}
			case *syntax.WordIter:
				words, _ := shellWords(n.Items)
				for _, word := range words {
					add(word, false)
				}
			case *syntax.Redirect:
				if n.Hdoc != nil {
					return false
				}
				word, _ := shellLiteral(n.Word.Parts)
				add(word, false)
			case *syntax.Assign:
				if n.Value != nil {
					word, _ := shellLiteral(n.Value.Parts)
					add(word, false)
				}
			case *syntax.CallExpr:
				if inner, ok := shellCommand(n.Args); ok {
					if depth < 8 {
						paths = append(paths, shellPaths(inner, base, join, depth+1)...)
					}
					break
				}
				words, _ := shellWords(n.Args)
				if len(words) > 0 && words[0] == "cd" {
					dir := ""
					if len(words) > 1 {
						dir = words[1]
						if dir == "--" && len(words) > 2 {
							dir = words[2]
						}
					}
					for _, assign := range n.Assigns {
						walk(assign, base)
					}
					// Substitutions run before cd changes the working directory.
					for _, arg := range n.Args[1:] {
						walk(arg, base)
					}
					base = add(dir, true)
					return false
				}
				for i, word := range words {
					add(word, i > 0 && words[i-1] == "-C")
				}
			}
			return true
		})
	}
	walk(file, base)
	return paths
}
