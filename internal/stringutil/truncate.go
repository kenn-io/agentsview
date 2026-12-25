// Package stringutil provides shared string operations.
package stringutil

import "go.kenn.io/kit/textcut"

// TruncateRunes keeps the whole characters of s that fit in maxRunes Unicode
// code points, adding suffix only when text is removed. The nonnegative limit
// excludes the suffix.
func TruncateRunes(s string, maxRunes int, suffix string) string {
	if prefix := textcut.PrefixRunes(s, maxRunes); len(prefix) < len(s) {
		return prefix + suffix
	}
	return s
}
