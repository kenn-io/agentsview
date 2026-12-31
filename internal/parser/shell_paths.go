package parser

import (
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
)

var (
	windowsSeparator = regexp.MustCompile(`\\([\pL\pN._-])`)
	shellHome        = regexp.MustCompile(`\$(HOME\b|\{HOME\})`)
)

// ShellPaths returns possible absolute paths, treating every folder as a candidate working directory.
func ShellPaths(command, base string, join func(base, path string) string) []string {
	if runtime.GOOS == "windows" {
		command = windowsSeparator.ReplaceAllString(command, "/$1")
	}
	home, _ := os.UserHomeDir()
	command = strings.NewReplacer("\\\n", "", "\\", "").Replace(command)
	command = shellHome.ReplaceAllStringFunc(command, func(string) string { return home })
	dirs := []string{base}
	var words []string
	folder := false
	for _, word := range strings.FieldsFunc(command, func(r rune) bool {
		return strings.ContainsRune(" \t\r\n\"'`;|&()<>=", r)
	}) {
		word, _, _ = strings.Cut(word, "$")
		if strings.HasPrefix(word, "~/") {
			word = home + word[1:]
		}
		if strings.HasPrefix(word, "//") {
			folder = false
			continue
		}
		switch word {
		case "cd", "pushd", "-C":
			folder = true
			continue
		}
		if word == "" || strings.HasPrefix(word, "-") {
			continue
		}
		if folder || word == ".." || strings.Contains(word, "/") {
			words = append(words, word)
		}
		if folder {
			for _, dir := range dirs {
				if len(dirs) == 8 {
					break
				}
				if path := join(dir, word); !slices.Contains(dirs, path) {
					dirs = append(dirs, path)
				}
			}
			folder = false
		}
	}
	var paths []string
	seen := make(map[string]bool)
	for _, word := range words {
		for _, dir := range dirs {
			if path := join(dir, word); filepath.IsAbs(path) && !seen[path] {
				seen[path] = true
				paths = append(paths, path)
			}
		}
	}
	return paths
}
