package importer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/db"
)

// ErrGeminiAppsReplace rejects replace IDs, which Gemini Apps imports ignore.
var ErrGeminiAppsReplace = errors.New("--replace is not supported for gemini-apps imports")

// ImportPath imports the export at path, reading Gemini Apps zone
// abbreviations against zone.
func ImportPath(ctx context.Context, database *db.DB, kind, path, assetsDir, machine string, zone *time.Location, cb *ImportCallbacks, replace ...string) (ImportStats, error) {
	dir, isDir, cleanup, err := resolveImportSource(path)
	if err != nil {
		return ImportStats{}, fmt.Errorf("import source: %w", err)
	}
	if cleanup != nil {
		defer cleanup()
	}
	opts := ImportOptions{Replace: replace}
	switch kind {
	case "claude-ai":
		if isDir {
			dir = filepath.Join(dir, "conversations.json")
		}
		f, err := os.Open(dir)
		if err != nil {
			return ImportStats{}, fmt.Errorf("opening %s: %w", dir, err)
		}
		defer f.Close()
		return ImportClaudeAIWithOptions(ctx, database, f, cb, opts, machine)
	case "chatgpt":
		return ImportChatGPTWithOptions(ctx, database, dir, assetsDir, cb, opts, machine)
	case "gemini-apps":
		if len(replace) > 0 {
			return ImportStats{}, ErrGeminiAppsReplace
		}
		return importGeminiApps(ctx, database, dir, zone, cb, machine)
	default:
		return ImportStats{}, fmt.Errorf("unknown import type: %s (use claude-ai, chatgpt, or gemini-apps)", kind)
	}
}

func resolveImportSource(path string) (string, bool, func(), error) {
	if strings.HasSuffix(strings.ToLower(path), ".zip") {
		dir, cleanup, err := ExtractZip(path)
		return dir, true, cleanup, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", false, nil, fmt.Errorf("cannot access %s: %w", path, err)
	}
	return path, info.IsDir(), nil, nil
}
