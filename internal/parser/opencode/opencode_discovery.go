package opencode

import (
	"context"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/tidwall/gjson"
	"go.kenn.io/agentsview/internal/parser"
)

func discoverOpenCodeFormatSessions(
	f parser.OpenCodeFormat, root string,
) []parser.DiscoveredFile {
	src := parser.ResolveOpenCodeFormatSource(f, root)
	if src.Mode != parser.OpenCodeSourceStorage {
		return nil
	}

	var files []parser.DiscoveredFile
	entries, err := os.ReadDir(src.SessionRoot)
	if err != nil {
		return nil
	}
	for _, entry := range entries {
		if !parser.IsDirOrSymlink(entry, src.SessionRoot) {
			continue
		}
		projectDir := filepath.Join(src.SessionRoot, entry.Name())
		sessionEntries, err := os.ReadDir(projectDir)
		if err != nil {
			continue
		}
		for _, sessionEntry := range sessionEntries {
			if sessionEntry.IsDir() ||
				!strings.HasSuffix(sessionEntry.Name(), ".json") {
				continue
			}
			path := filepath.Join(projectDir, sessionEntry.Name())
			files = append(files, parser.DiscoveredFile{
				Path:    path,
				Project: openCodeSessionProject(path),
				Agent:   f.Agent,
			})
		}
	}

	sort.Slice(files, func(i, j int) bool {
		return files[i].Path < files[j].Path
	})
	return files
}

func findOpenCodeFormatSourceFile(ctx context.Context,
	f parser.OpenCodeFormat, root, sessionID string,
) string {
	if !parser.IsValidSessionID(sessionID) {
		return ""
	}

	src := parser.ResolveOpenCodeFormatSource(f, root)
	switch src.Mode {
	case parser.OpenCodeSourceStorage:
		if entries, err := os.ReadDir(src.SessionRoot); err == nil {
			for _, entry := range entries {
				if !parser.IsDirOrSymlink(entry, src.SessionRoot) {
					continue
				}
				path := filepath.Join(
					src.SessionRoot, entry.Name(),
					sessionID+".json",
				)
				if info, err := os.Stat(path); err == nil &&
					!info.IsDir() {
					return path
				}
			}
		}
		for _, dbPath := range src.DBPaths {
			if OpenCodeSQLiteSessionExists(ctx, dbPath, sessionID) {
				return OpenCodeSQLiteVirtualPath(dbPath, sessionID)
			}
		}
		return ""
	case parser.OpenCodeSourceSQLite:
		for _, dbPath := range src.DBPaths {
			if OpenCodeSQLiteSessionExists(ctx, dbPath, sessionID) {
				return OpenCodeSQLiteVirtualPath(dbPath, sessionID)
			}
		}
		return ""
	default:
		return ""
	}
}

func openCodeFormatStorageSessionIDs(
	f parser.OpenCodeFormat, root string,
) map[string]struct{} {
	ids := make(map[string]struct{})
	src := parser.ResolveOpenCodeFormatSource(f, root)
	if src.Mode != parser.OpenCodeSourceStorage {
		return ids
	}
	entries, err := os.ReadDir(src.SessionRoot)
	if err != nil {
		return ids
	}
	for _, entry := range entries {
		if !parser.IsDirOrSymlink(entry, src.SessionRoot) {
			continue
		}
		projectDir := filepath.Join(src.SessionRoot, entry.Name())
		sessionEntries, err := os.ReadDir(projectDir)
		if err != nil {
			continue
		}
		for _, sessionEntry := range sessionEntries {
			name := sessionEntry.Name()
			if sessionEntry.IsDir() ||
				!strings.HasSuffix(name, ".json") {
				continue
			}
			id := strings.TrimSuffix(name, ".json")
			if id == "" {
				continue
			}
			ids[id] = struct{}{}
		}
	}
	return ids
}

func OpenCodeSQLiteVirtualPath(
	dbPath, sessionID string,
) string {
	return dbPath + "#" + sessionID
}

func openCodeSessionProject(path string) string {
	data, err := os.ReadFile(path)
	if err == nil {
		cwd := gjson.GetBytes(data, "directory").Str
		if resolved, resolveErr := resolveOpenCodeStorageWorktree(path, cwd); resolveErr == nil {
			if project := parser.ExtractProjectFromCwd(resolved); project != "" {
				return project
			}
		}
	}

	if project := parser.NormalizeName(filepath.Base(filepath.Dir(path))); project != "" {
		return project
	}
	return "unknown"
}

func KiloSQLiteVirtualPath(dbPath, sessionID string) string {
	return OpenCodeSQLiteVirtualPath(dbPath, sessionID)
}

func IcodemateSQLiteVirtualPath(dbPath, sessionID string) string {
	return OpenCodeSQLiteVirtualPath(dbPath, sessionID)
}

func ParseIcodemateSQLiteVirtualPath(
	sourcePath string,
) (dbPath, sessionID string, ok bool) {
	return parser.ParseOpenCodeFormatVirtualPath(parser.IcodemateFmt.DBName, sourcePath)
}

func MiMoCodeSQLiteVirtualPath(dbPath, sessionID string) string {
	return OpenCodeSQLiteVirtualPath(dbPath, sessionID)
}
