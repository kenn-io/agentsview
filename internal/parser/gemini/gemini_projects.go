package gemini

import (
	"context"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"go.kenn.io/agentsview/internal/parser"
)

const (
	geminiChatsDir = "chats"
)

func isGeminiSessionFilename(name string) bool {
	return strings.HasPrefix(name, "session-") &&
		(strings.HasSuffix(name, ".json") ||
			strings.HasSuffix(name, ".jsonl"))
}

// geminiProjectsFile holds the structure of
// ~/.gemini/projects.json.
type geminiProjectsFile struct {
	Projects map[string]string `json:"projects"`
}

// geminiTrustedFoldersFile holds the structure of
// ~/.gemini/trustedFolders.json.
type geminiTrustedFoldersFile struct {
	TrustedFolders []string `json:"trustedFolders"`
}

type GeminiProject struct {
	Project string
	Cwd     string
}

func mappedGeminiProject(ctx context.Context, cwd string) GeminiProject {
	project := parser.ExtractProjectFromCwdWithBranchContext(ctx, cwd, "")
	if project == "" {
		project = "unknown"
	}
	return GeminiProject{Project: project, Cwd: cwd}
}

// BuildGeminiProjectMap maps Gemini directory names and hashes to their original folders and project names.
func BuildGeminiProjectMap(
	geminiDir string,
) map[string]GeminiProject {
	result := make(map[string]GeminiProject)
	// Deleted project paths that share an existing ancestor resolve through
	// the same sibling scan, so one memo keeps a long, stale project list
	// from rescanning that ancestor for every path.
	ctx := parser.WithProjectRootMemo(context.Background())

	data, err := os.ReadFile(
		filepath.Join(geminiDir, "projects.json"),
	)
	if err == nil {
		var pf geminiProjectsFile
		if err := json.Unmarshal(data, &pf, jsontext.AllowInvalidUTF8(true)); err == nil {
			addProjectPaths(ctx, result, pf.Projects)
		}
	}

	tfData, err := os.ReadFile(
		filepath.Join(geminiDir, "trustedFolders.json"),
	)
	if err == nil {
		var tf geminiTrustedFoldersFile
		if err := json.Unmarshal(tfData, &tf, jsontext.AllowInvalidUTF8(true)); err == nil {
			paths := make(
				map[string]string, len(tf.TrustedFolders),
			)
			for _, p := range tf.TrustedFolders {
				paths[p] = ""
			}
			addProjectPaths(ctx, result, paths)
		}
	}

	return result
}

// addProjectPaths adds hash and name entries for the given
// absolute paths.
func addProjectPaths(
	ctx context.Context,
	result map[string]GeminiProject,
	paths map[string]string,
) {
	sorted := make([]string, 0, len(paths))
	for absPath := range paths {
		sorted = append(sorted, absPath)
	}
	sort.Strings(sorted)

	for _, absPath := range sorted {
		name := paths[absPath]
		project := mappedGeminiProject(ctx, absPath)
		hash := parser.GeminiPathHash(absPath)
		if _, exists := result[hash]; !exists {
			result[hash] = project
		}
		if name != "" {
			if _, exists := result[name]; !exists {
				result[name] = project
			}
		}
	}
}

// isHexHash reports whether s is a 64-character lowercase hex
// string (i.e. a SHA-256 hash).
func isHexHash(s string) bool {
	if len(s) != 64 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

// ResolveGeminiProject looks up a Gemini tmp directory, falling back to its name.
func ResolveGeminiProject(dirName string, projectMap map[string]GeminiProject) GeminiProject {
	if p, ok := projectMap[dirName]; ok {
		return p
	}
	if isHexHash(dirName) {
		return GeminiProject{Project: "unknown"}
	}
	return GeminiProject{Project: parser.NormalizeName(dirName)}
}
