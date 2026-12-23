package importer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"go.kenn.io/agentsview/internal/db"
)

var ErrUnknownImportType = errors.New("unknown import type")

func ValidateImportType(kind string, replace []string) error {
	switch kind {
	case "chatgpt", "claude-ai":
	case "gemini-apps":
		if len(replace) > 0 {
			return errors.New("--replace is not supported for gemini-apps imports")
		}
	default:
		return fmt.Errorf("%w: %s (use claude-ai, chatgpt, or gemini-apps)", ErrUnknownImportType, kind)
	}
	return nil
}

func ImportPath(ctx context.Context, database *db.DB, kind, path, assetsDir, machine string, cb *ImportCallbacks, replace ...string) (ImportStats, error) {
	if err := ValidateImportType(kind, replace); err != nil {
		return ImportStats{}, err
	}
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
		return ImportGeminiApps(ctx, database, dir, cb, machine)
	}
}

func resolveImportSource(path, kind string) (string, func(), error) {
	if strings.HasSuffix(strings.ToLower(path), ".zip") {
		dir, cleanup, err := ExtractZip(path)
		if err == nil && kind == "claude-ai" {
			dir = filepath.Join(dir, "conversations.json")
		}
		return dir, cleanup, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", nil, fmt.Errorf("cannot access %s: %w", path, err)
	}
	if info.IsDir() && kind == "claude-ai" {
		path = filepath.Join(path, "conversations.json")
	}
	return path, nil, nil
}
