package parser

import (
	"path/filepath"
	"slices"
	"strings"
)

func SplitCleanPath(path string) []string {
	clean := filepath.Clean(path)
	var parts []string
	for {
		dir, file := filepath.Split(clean)
		if file != "" {
			parts = append(parts, file)
		}
		next := filepath.Clean(strings.TrimSuffix(dir, string(filepath.Separator)))
		if next == clean || next == "." || next == string(filepath.Separator) || next == "" {
			break
		}
		clean = next
	}
	slices.Reverse(parts)
	return parts
}

func PathWithinDir(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	if err != nil {
		return false
	}
	return rel != "." &&
		rel != "" &&
		!strings.HasPrefix(rel, ".."+string(filepath.Separator)) &&
		rel != ".."
}

// IsSafeSinglePathComponent reports whether s is a single
// filesystem-safe directory or file name: non-empty, not "." or "..",
// and contains no path separators.
func IsSafeSinglePathComponent(s string) bool {
	if s == "" || s == "." || s == ".." {
		return false
	}
	return !strings.ContainsAny(s, string(filepath.Separator)+string('/'))
}

// IsWithinRoot reports whether the path is beneath root after
// resolving any symlinks in the common prefix. Unlike a raw
// strings.HasPrefix check, this catches .. segments that
// filepath.Join collapses.
func IsWithinRoot(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && !strings.HasPrefix(rel, "..")
}

func FirstPath(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

// RelUnder returns the path of child relative to dir when child is
// strictly contained within dir, mirroring the engine's isUnder helper so
// the parser can classify paths without importing sync internals.
func RelUnder(dir, child string) (string, bool) {
	if dir == "" {
		return "", false
	}
	rel, err := filepath.Rel(dir, child)
	if err != nil {
		return "", false
	}
	if rel == "." || rel == ".." ||
		strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	return rel, true
}

func ProviderSourcePath(source SourceRef) string {
	for _, path := range []string{
		source.DisplayPath, source.FingerprintKey, source.Key,
	} {
		if path != "" {
			return path
		}
	}
	return ""
}

func AbsoluteHermesPath(path string) string {
	cleaned := filepath.Clean(path)
	abs, err := filepath.Abs(cleaned)
	if err != nil {
		return cleaned
	}
	return abs
}
