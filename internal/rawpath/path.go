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

// maxSourceKeyBytes is the fixed wire limit for source keys and root aliases.
// It is independent of the configurable relative entry path limit.
const maxSourceKeyBytes = 4096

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

// ValidateSourceKey enforces the source key contract shared by manifests and
// their root aliases: non-empty, at most 4096 bytes, valid UTF-8, and free of
// control characters. Source keys are client-side spellings, so unlike
// Validate they may be absolute or use any separator. The returned errors carry
// no package prefix; callers add their own sentinel.
func ValidateSourceKey(value string) error {
	if value == "" || len(value) > maxSourceKeyBytes || !utf8.ValidString(value) {
		return errors.New("source key is missing, oversized, or invalid UTF-8")
	}
	for _, r := range value {
		if unicode.IsControl(r) {
			return errors.New("source key contains a control character")
		}
	}
	return nil
}

// ValidateRootAlias checks one client-side root alias in isolation: a valid
// source key that is absolute and free of "." and ".." elements, with either
// separator and an optional drive letter. Collection rules such as duplicates,
// ordering, and the alias count limit belong to the caller. The returned
// errors carry no package prefix; callers add their own sentinel.
func ValidateRootAlias(alias string) error {
	if err := ValidateSourceKey(alias); err != nil {
		return errors.New("invalid manifest root alias")
	}
	normalized := strings.ReplaceAll(alias, `\`, "/")
	absolute := strings.HasPrefix(normalized, "/") ||
		len(normalized) >= 3 && ((normalized[0] >= 'A' && normalized[0] <= 'Z') ||
			(normalized[0] >= 'a' && normalized[0] <= 'z')) && normalized[1] == ':' && normalized[2] == '/'
	if !absolute {
		return errors.New("manifest root alias must be absolute")
	}
	for part := range strings.SplitSeq(normalized, "/") {
		if part == "." || part == ".." {
			return errors.New("manifest root alias is not normalized")
		}
	}
	return nil
}

func platformUnsafe(value string) bool {
	if strings.ContainsRune(value, ':') {
		return true
	}
	for component := range strings.SplitSeq(value, "/") {
		if strings.HasSuffix(component, ".") || strings.HasSuffix(component, " ") {
			return true
		}
		base, _, _ := strings.Cut(component, ".")
		upper := strings.ToUpper(base)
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
