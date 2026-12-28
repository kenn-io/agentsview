package codex

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
)

func TestDiscoverCodexSessions(t *testing.T) {
	file1 := "rollout-123-abc-def-ghi-jkl-mno.jsonl"
	file2 := "rollout-456-abc-def-ghi-jkl-mno.jsonl"
	flat := "rollout-2026-05-04T02-10-04-019df19b-ad1a-7f82-bfc3-38701744cc66.jsonl"

	tests := []struct {
		name      string
		files     map[string]string
		wantFiles []string
	}{
		{
			name: "Basic",
			files: map[string]string{
				filepath.Join("2024", "01", "15", file1): "{}",
				filepath.Join("2024", "02", "01", file2): "{}",
			},
			wantFiles: []string{file1, file2},
		},
		{
			name: "FlatArchivedDir",
			files: map[string]string{
				flat: "{}",
			},
			wantFiles: []string{flat},
		},
		{
			name: "SkipsNonDigit",
			files: map[string]string{
				filepath.Join("notes", "01", "01", "x.jsonl"): "{}",
			},
			wantFiles: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			testkit.WriteTree(t, dir, tt.files)
			files := discoverCodexTestSessions(t, dir)
			parsertest.AssertDiscoveredFiles(t, files, tt.wantFiles, parser.AgentCodex)
		})
	}
}

func TestFindCodexSourceFile(t *testing.T) {
	uuid := "abc12345-1234-5678-9abc-def012345678"
	filename := "rollout-20240115-" + uuid + ".jsonl"
	relPath := filepath.Join("2024", "01", "15", filename)
	flatName := "rollout-2026-05-04T02-10-04-" + uuid + ".jsonl"

	tests := []struct {
		name     string
		files    map[string]string
		targetID string
		wantFile string
	}{
		{
			name:     "FoundDated",
			files:    map[string]string{relPath: "{}"},
			targetID: uuid,
			wantFile: relPath,
		},
		{
			name:     "FoundFlatArchived",
			files:    map[string]string{flatName: "{}"},
			targetID: uuid,
			wantFile: flatName,
		},
		{
			name: "PrefersDatedOverFlat",
			files: map[string]string{
				relPath:  "{}",
				flatName: "{}",
			},
			targetID: uuid,
			wantFile: relPath,
		},
		{
			name:     "Nonexistent",
			files:    map[string]string{relPath: "{}"},
			targetID: "nonexistent-uuid",
			wantFile: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			testkit.WriteTree(t, dir, tt.files)

			got := findCodexTestSourceFile(t, dir, tt.targetID)
			want := ""
			if tt.wantFile != "" {
				want = filepath.Join(dir, tt.wantFile)
			}

			assert.Equal(t, want, got)
		})
	}
}
