package sessionwrite

import (
	"os"
	pathpkg "path"
	"path/filepath"
	"strings"

	"go.kenn.io/agentsview/internal/parser"
)

func CanonicalReconciliationSourceIdentity(value string) string {
	if _, err := os.Lstat(value); err == nil || !os.IsNotExist(err) {
		if looksLikeReconciliationPath(value) {
			return CanonicalReconciliationPath(value)
		}
		return value
	}
	container, member, virtual := parser.ParseVirtualSourcePath(value)
	if virtual {
		return CanonicalReconciliationPath(container) + "#" + member
	}
	if looksLikeReconciliationPath(value) {
		return CanonicalReconciliationPath(value)
	}
	return value
}

func looksLikeReconciliationPath(value string) bool {
	return filepath.IsAbs(value) || strings.ContainsAny(value, `/\`) || IsWindowsPath(value)
}

func IsWindowsPath(value string) bool {
	return len(value) >= 3 && ((value[0] >= 'A' && value[0] <= 'Z') ||
		(value[0] >= 'a' && value[0] <= 'z')) && value[1] == ':' &&
		(value[2] == '\\' || value[2] == '/') || strings.HasPrefix(value, `\\`)
}

func CanonicalReconciliationPath(value string) string {
	if IsWindowsPath(value) {
		return strings.ToLower(pathpkg.Clean(strings.ReplaceAll(value, `\`, "/")))
	}
	return filepath.Clean(value)
}

func SameReconciliationSourcePath(left, right string) bool {
	return CanonicalReconciliationSourceIdentity(left) ==
		CanonicalReconciliationSourceIdentity(right)
}

// EffectiveSourcePath returns the path under which a source is stored.
func (w *Writer) EffectiveSourcePath(path string) string {
	if w.PathRewriter != nil {
		return w.PathRewriter(path)
	}
	return path
}

func IsS3SourcePath(path string) bool {
	return strings.HasPrefix(path, "s3://")
}
