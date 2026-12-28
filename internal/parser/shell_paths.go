package parser

import (
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"

	"mvdan.cc/sh/v3/expand"
	"mvdan.cc/sh/v3/syntax"
)

var windowsSeparator = regexp.MustCompile(`\\([\pL\pN._-])`)

// ShellPaths returns absolute paths named by literal shell words, without executing expansions.
func ShellPaths(command, base string, join func(base, path string) string) []string {
	if runtime.GOOS == "windows" {
		command = windowsSeparator.ReplaceAllString(command, "/$1")
	}
	home, _ := os.UserHomeDir()
	cfg := &expand.Config{NoUnset: true, Env: expand.ListEnviron("HOME=" + home)}
	var paths []string
	add := func(base, word string) string {
		path := join(base, word)
		if word == "" || word == "-" || !filepath.IsAbs(path) {
			return ""
		}
		if !slices.Contains(paths, path) {
			paths = append(paths, path)
		}
		return path
	}
	var walk func(syntax.Node, string, int)
	walk = func(root syntax.Node, base string, depth int) {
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
			case *syntax.Word:
				if word, err := expand.Literal(cfg, n); err == nil && !strings.HasPrefix(word, "--") && (word == ".." || strings.Contains(word, "/")) {
					add(base, word)
				}
				return node != root
			case *syntax.CallExpr:
				for _, assign := range n.Assigns {
					walk(assign, base, depth)
				}
				words := make([]string, len(n.Args))
				for i, arg := range n.Args {
					for _, part := range arg.Parts {
						walk(part, base, depth)
					}
					words[i], _ = expand.Literal(cfg, arg)
					arg.Parts = []syntax.WordPart{&syntax.SglQuoted{Value: words[i]}}
				}
				dir, start := base, 0
				switch {
				case len(words) > 0 && words[0] == "cd":
					base = ""
					if len(words) > 1 {
						base = add(dir, words[len(words)-1])
					}
					return false
				case len(words) > 0 && words[0] == "git":
					for start = 1; start+1 < len(words) && words[start] == "-C"; start += 2 {
						dir = add(dir, words[start+1])
					}
				default:
					if script, ok := shellCommand(n.Args); ok && depth < 8 {
						if file, err := syntax.NewParser().Parse(strings.NewReader(script), ""); err == nil {
							walk(file, base, depth+1)
						}
						start = slices.Index(words[2:], script) + 3
					}
				}
				for _, arg := range n.Args[start:] {
					walk(arg, dir, depth)
				}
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
