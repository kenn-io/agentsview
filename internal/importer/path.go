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

func ValidateImportType(kind string, replace []string) error {
	switch kind {
	case "chatgpt", "claude-ai":
	case "gemini-apps":
		if len(replace) > 0 {
			return errors.New("--replace is not supported for gemini-apps imports")
		}
	default:
		return fmt.Errorf("unknown import type: %s (use claude-ai, chatgpt, or gemini-apps)", kind)
	}
	return nil
}

func ImportPath(ctx context.Context, database *db.DB, kind, path, assetsDir, machine string, zone *time.Location, cb *ImportCallbacks, replace ...string) (ImportStats, error) {
	dir, cleanup, err := resolveImportSource(path, kind)
	if err != nil {
		return ImportStats{}, fmt.Errorf("import source: %w", err)
	}
	if cleanup != nil {
		defer cleanup()
	}
	opts := ImportOptions{Replace: replace}
	switch kind {
	case "claude-ai":
		f, err := os.Open(dir)
		if err != nil {
			return ImportStats{}, fmt.Errorf("opening %s: %w", dir, err)
		}
		defer f.Close()
		return ImportClaudeAIWithOptions(ctx, database, f, cb, opts, machine)
	case "chatgpt":
		return ImportChatGPTWithOptions(ctx, database, dir, assetsDir, cb, opts, machine)
	default:
		return importGeminiApps(ctx, database, dir, zone, cb, machine)
	}
}

func resolveImportSource(path, kind string) (string, func(), error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", nil, fmt.Errorf("cannot access %s: %w", path, err)
	}
	isZip := strings.HasSuffix(strings.ToLower(path), ".zip")
	if info.IsDir() && kind == "claude-ai" && !isZip {
		path = filepath.Join(path, "conversations.json")
		info, err = os.Stat(path)
		if err != nil {
			return "", nil, fmt.Errorf("cannot access %s: %w", path, err)
		}
	}
	if !info.Mode().IsRegular() && (kind == "claude-ai" || isZip) {
		return "", nil, fmt.Errorf("%s is not a regular file", path)
	}
	if isZip {
		dir, cleanup, err := ExtractZip(path)
		if err == nil && kind == "claude-ai" {
			dir = filepath.Join(dir, "conversations.json")
		}
		return dir, cleanup, err
	}
	return path, nil, nil
}
