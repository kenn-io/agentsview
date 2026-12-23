package importer

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"go.kenn.io/agentsview/internal/db"
)

func ImportPath(ctx context.Context, database *db.DB, kind, path, assetsDir, machine string, cb *ImportCallbacks, replace ...string) (ImportStats, error) {
	dir, cleanup, err := resolveImportSource(path)
	if err != nil {
		return ImportStats{}, fmt.Errorf("import source: %w", err)
	}
	if cleanup != nil {
		defer cleanup()
	}
	opts := ImportOptions{Replace: replace}
	switch kind {
	case "claude-ai":
		info, err := os.Stat(dir)
		if err != nil {
			return ImportStats{}, err
		}
		if info.IsDir() {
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
		return ImportGeminiApps(ctx, database, dir, cb, machine)
	default:
		return ImportStats{}, fmt.Errorf("unknown import type: %s (use claude-ai, chatgpt, or gemini-apps)", kind)
	}
}

func resolveImportSource(
	path string,
) (string, func(), error) {
	if strings.HasSuffix(strings.ToLower(path), ".zip") {
		return ExtractZip(path)
	}
	if _, err := os.Stat(path); err != nil {
		return "", nil,
			fmt.Errorf("cannot access %s: %w", path, err)
	}
	return path, nil, nil
}
