package copilot

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
)

func TestDiscoverCopilotSessions(t *testing.T) {
	tests := []struct {
		name      string
		files     map[string]string
		wantFiles []string
	}{
		{
			name: "BareFormat",
			files: map[string]string{
				filepath.Join(copilotStateDir, "abc-123.jsonl"): "{}",
				filepath.Join(copilotStateDir, "def-456.jsonl"): "{}",
			},
			wantFiles: []string{
				filepath.Join(copilotStateDir, "abc-123.jsonl"),
				filepath.Join(copilotStateDir, "def-456.jsonl"),
			},
		},
		{
			name: "DirFormat",
			files: map[string]string{
				filepath.Join(copilotStateDir, "sess-1", "events.jsonl"): "{}",
				filepath.Join(copilotStateDir, "sess-2", "events.jsonl"): "{}",
			},
			wantFiles: []string{
				filepath.Join(copilotStateDir, "sess-1", "events.jsonl"),
				filepath.Join(copilotStateDir, "sess-2", "events.jsonl"),
			},
		},
		{
			name: "Mixed",
			files: map[string]string{
				filepath.Join(copilotStateDir, "bare-1.jsonl"):          "{}",
				filepath.Join(copilotStateDir, "dir-1", "events.jsonl"): "{}",
			},
			wantFiles: []string{
				filepath.Join(copilotStateDir, "bare-1.jsonl"),
				filepath.Join(copilotStateDir, "dir-1", "events.jsonl"),
			},
		},
		{
			name: "BareWithInvalidDir",
			files: map[string]string{
				filepath.Join(copilotStateDir, "invalid-dir-uuid.jsonl"):        "{}",
				filepath.Join(copilotStateDir, "invalid-dir-uuid", "other.txt"): "{}",
			},
			wantFiles: []string{
				filepath.Join(copilotStateDir, "invalid-dir-uuid.jsonl"),
			},
		},
		{
			name: "DedupBareAndDir",
			files: map[string]string{
				filepath.Join(copilotStateDir, "dup-uuid-1234.jsonl"):           "{}",
				filepath.Join(copilotStateDir, "dup-uuid-1234", "events.jsonl"): "{}",
			},
			wantFiles: []string{
				filepath.Join(copilotStateDir, "dup-uuid-1234", "events.jsonl"),
			},
		},
		{
			name: "DirWithoutEvents",
			files: map[string]string{
				filepath.Join(copilotStateDir, "no-events", "other.txt"): "{}",
			},
			wantFiles: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			testkit.WriteTree(t, dir, tt.files)

			files := discoverCopilotTestSessions(t, dir)

			require.Len(t, files, len(tt.wantFiles), "files count")

			wantMap := make(map[string]bool)
			for _, p := range tt.wantFiles {
				wantMap[filepath.Join(dir, p)] = true
			}

			for _, f := range files {
				assert.Equal(t, parser.AgentCopilot, f.Agent, "agent")
				assert.Truef(t, wantMap[f.Path],
					"unexpected file discovered: %q", f.Path)
			}
		})
	}

	t.Run("EmptyDir", func(t *testing.T) {
		files := discoverCopilotTestSessions(t, "")
		assert.Nil(t, files, "expected nil")
	})

	t.Run("Nonexistent", func(t *testing.T) {
		files := discoverCopilotTestSessions(t, filepath.Join(t.TempDir(), "does-not-exist"))
		assert.Nil(t, files, "expected nil")
	})
}

func TestFindCopilotSourceFile(t *testing.T) {
	tests := []struct {
		name     string
		files    map[string]string
		targetID string
		wantFile string
	}{
		{
			name:     "Bare",
			files:    map[string]string{filepath.Join(copilotStateDir, "abc-123.jsonl"): "{}"},
			targetID: "abc-123",
			wantFile: filepath.Join(copilotStateDir, "abc-123.jsonl"),
		},
		{
			name:     "DirFormat",
			files:    map[string]string{filepath.Join(copilotStateDir, "sess-42", "events.jsonl"): "{}"},
			targetID: "sess-42",
			wantFile: filepath.Join(copilotStateDir, "sess-42", "events.jsonl"),
		},
		{
			name:     "Nonexistent",
			files:    map[string]string{filepath.Join(copilotStateDir, "abc-123.jsonl"): "{}"},
			targetID: "nonexistent",
			wantFile: "",
		},
		{
			name: "DirPreferred",
			files: map[string]string{
				filepath.Join(copilotStateDir, "dual-1.jsonl"):           "{}",
				filepath.Join(copilotStateDir, "dual-1", "events.jsonl"): "{}",
			},
			targetID: "dual-1",
			wantFile: filepath.Join(copilotStateDir, "dual-1", "events.jsonl"),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			testkit.WriteTree(t, dir, tt.files)

			got := findCopilotTestSourceFile(t, dir, tt.targetID)
			want := ""
			if tt.wantFile != "" {
				want = filepath.Join(dir, tt.wantFile)
			}

			assert.Equal(t, want, got)
		})
	}

	t.Run("InvalidID", func(t *testing.T) {
		dir := t.TempDir()
		for _, id := range []string{"", "../etc/passwd", "a/b", "a b"} {
			got := findCopilotTestSourceFile(t, dir, id)
			assert.Emptyf(t, got, "FindCopilotSourceFile(%q)", id)
		}
	})

	t.Run("EmptyDir", func(t *testing.T) {
		got := findCopilotTestSourceFile(t, "", "abc-123")
		assert.Empty(t, got, "expected empty")
	})
}
