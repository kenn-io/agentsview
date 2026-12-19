// Package rawpath validates logical paths transported by hosted raw sync.
package rawpath

import (
	"errors"
	"fmt"
	"path"
	"strings"
	"unicode"
	"unicode/utf8"
)

const DefaultMaxBytes = 4096

var ErrInvalid = errors.New("invalid raw logical path")

// PlatformKey maps a validated logical path to its cross-platform
// filesystem-equivalence key: two paths with the same key denote the same
// location wherever a manifest may materialize. Windows (NTFS, ReFS) and
// macOS (default case-insensitive APFS volumes) compare file names
// case-insensitively using simple Unicode case mapping, so the key lowercases
// every rune. The mapping deliberately stops at case: those filesystems do
// not normalize Unicode, so NFC and NFD spellings stay distinct keys, and
// NTFS short-name aliases depend on per-volume state that cannot be
// predicted here. The result depends only on the input, never on locale,
// time, or the host running the check.
func PlatformKey(value string) string {
	return strings.ToLower(value)
}

// ClaimEntry records one file entry path and rejects the collisions that
// make a manifest unmaterializable: two entries claiming one logical
// location, exactly or under case-insensitive platform comparison, and one
// file path doubling as a parent directory of another. Detection works from
// maps of already-claimed locations keyed by PlatformKey, so the outcome
// never depends on entry order and case-only spellings share one key. The
// maps change only when the claim succeeds: every ancestor is checked before
// anything is recorded, so a caller may continue after a rejected claim. The
// returned errors carry no package prefix; callers add their own sentinel.
func ClaimEntry(entryPath string, filePaths, directoryPaths map[string]string) error {
	key := PlatformKey(entryPath)
	if other, ok := filePaths[key]; ok {
		if other == entryPath {
			return fmt.Errorf("duplicate manifest path %q", entryPath)
		}
		return fmt.Errorf("manifest path %q differs from %q only by letter case", entryPath, other)
	}
	if descendant, ok := directoryPaths[key]; ok {
		return fmt.Errorf("manifest file path %q is also a parent directory of %q", entryPath, descendant)
	}
	for ancestor := key; ; {
		slash := strings.LastIndex(ancestor, "/")
		if slash <= 0 {
			break
		}
		ancestor = ancestor[:slash]
		if file, ok := filePaths[ancestor]; ok {
			return fmt.Errorf("manifest file path %q is also a parent directory of %q", file, entryPath)
		}
	}
	filePaths[key] = entryPath
	for ancestor := key; ; {
		slash := strings.LastIndex(ancestor, "/")
		if slash <= 0 {
			return nil
		}
		ancestor = ancestor[:slash]
		if _, ok := directoryPaths[ancestor]; !ok {
			directoryPaths[ancestor] = entryPath
		}
	}
}

// Validate enforces the cross-platform relative-path contract used by capture
// plans and raw manifests.
func Validate(value string, maxBytes int) error {
	if value == "" || len(value) > maxBytes || !utf8.ValidString(value) ||
		path.IsAbs(value) || path.Clean(value) != value || value == "." ||
		value == ".." || strings.HasPrefix(value, "../") ||
		strings.ContainsRune(value, '\\') || platformUnsafe(value) {
		return fmt.Errorf("%w: path is not canonical and relative", ErrInvalid)
	}
	for _, r := range value {
		if unicode.IsControl(r) {
			return fmt.Errorf("%w: path contains a control character", ErrInvalid)
		}
	}
	return nil
}

func platformUnsafe(value string) bool {
	if strings.ContainsAny(value, `<>:"|?*`) {
		return true
	}
	for component := range strings.SplitSeq(value, "/") {
		if strings.HasSuffix(component, ".") || strings.HasSuffix(component, " ") {
			return true
		}
		base, _, _ := strings.Cut(component, ".")
		upper := strings.ToUpper(strings.TrimRight(base, " "))
		switch upper {
		case "CON", "PRN", "AUX", "NUL", "CLOCK$", "CONIN$", "CONOUT$":
			return true
		}
		if len(upper) == 4 && upper[3] >= '1' && upper[3] <= '9' &&
			(upper[:3] == "COM" || upper[:3] == "LPT") {
			return true
		}
	}
	return false
}
