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
		paths = append(paths, path)
		return path
	}
	var walk func(syntax.Node, string, int)
	walk = func(root syntax.Node, base string, depth int) {
		syntax.Walk(root, func(node syntax.Node) bool {
			local := false
			switch n := node.(type) {
			case *syntax.Stmt:
				for _, redirect := range slices.DeleteFunc(n.Redirs, func(r *syntax.Redirect) bool { return r.Hdoc != nil }) {
					walk(redirect, base, depth)
				}
				n.Redirs = nil
				local = n.Background
			case *syntax.BinaryCmd:
				if n.Op == syntax.Pipe || n.Op == syntax.PipeAll {
					n.X.Background, n.Y.Background = true, true
				}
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
					walk(&syntax.DblQuoted{Parts: arg.Parts}, base, depth)
					words[i], _ = expand.Literal(cfg, arg)
					arg.Parts = []syntax.WordPart{&syntax.SglQuoted{Value: words[i]}}
				}
				args := unwrapPRCommand(n.Args, nil)
				dir, start := base, len(n.Args)-len(args)
				if len(args) == 0 {
					start = 0
				} else if words[start] == "cd" {
					base = add(dir, strings.Join(words[max(start+1, len(words)-1):], ""))
					return false
				} else if filepath.Base(words[start]) == "git" {
					walk(n.Args[start], base, depth)
					for start++; start+1 < len(words) && strings.HasPrefix(words[start], "-"); start++ {
						switch words[start] {
						case "-C":
							dir = add(dir, words[start+1])
							start++
						case "-c":
							start++
						}
					}
				} else if script, ok := shellCommand(args); ok && depth < 8 {
					walk(n.Args[start], base, depth)
					if file, err := syntax.NewParser().Parse(strings.NewReader(script), ""); err == nil {
						walk(file, base, depth+1)
					}
					start += slices.Index(words[start+2:], script) + 3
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
