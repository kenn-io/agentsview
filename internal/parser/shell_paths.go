package parser

import (
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
)

var windowsSeparator = regexp.MustCompile(`\\([\pL\pN._-])`)

// ShellPaths returns possible absolute paths, treating every folder as a candidate working directory.
func ShellPaths(command, base string, join func(base, path string) string) []string {
	if runtime.GOOS == "windows" {
		command = windowsSeparator.ReplaceAllString(command, "/$1")
	}
	home, _ := os.UserHomeDir()
	command = strings.NewReplacer("\\\n", "", "${HOME}", home, "$HOME", home, "\\", "").Replace(command)
	dirs := []string{base}
	var words []string
	folder := false
	for _, word := range strings.FieldsFunc(command, func(r rune) bool {
		return strings.ContainsRune(" \t\r\n\"'`;|&()<>=", r)
	}) {
		word, _, _ = strings.Cut(word, "$")
		if strings.HasPrefix(word, "~/") {
			word = filepath.Join(home, word[2:])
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
