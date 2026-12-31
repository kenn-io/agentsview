package parser

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
)

func TestFindClaudeSourceFile(t *testing.T) {
	tests := []struct {
		name     string
		files    map[string]string
		targetID string
		wantFile string
	}{
		{
			name: "Found",
			files: map[string]string{
				filepath.Join("project-a", "session-abc.jsonl"): "{}",
			},
			targetID: "session-abc",
			wantFile: filepath.Join("project-a", "session-abc.jsonl"),
		},
		{
			name: "Subagent",
			files: map[string]string{
				filepath.Join("project-a", "parent-sess", "subagents", "agent-sub1.jsonl"): "{}",
			},
			targetID: "agent-sub1",
			wantFile: filepath.Join("project-a", "parent-sess", "subagents", "agent-sub1.jsonl"),
		},
		{
			name: "Nested workflow subagent",
			files: map[string]string{
				filepath.Join("project-a", "parent-sess", "subagents", "workflows", "wf-123", "agent-deep.jsonl"): "{}",
			},
			targetID: "agent-deep",
			wantFile: filepath.Join("project-a", "parent-sess", "subagents", "workflows", "wf-123", "agent-deep.jsonl"),
		},
		{
			name: "Nonexistent",
			files: map[string]string{
				filepath.Join("project-a", "session-abc.jsonl"): "{}",
			},
			targetID: "nonexistent",
			wantFile: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			testkit.WriteTree(t, dir, tt.files)

			got := ClaudeFindSourceFile(dir, tt.targetID)
			want := ""
			if tt.wantFile != "" {
				want = filepath.Join(dir, tt.wantFile)
			}

			assert.Equal(t, want, got)
		})
	}

	t.Run("Validation", func(t *testing.T) {
		dir := t.TempDir()
		tests := []string{"", "../etc/passwd", "a/b", "a b"}
		for _, id := range tests {
			got := ClaudeFindSourceFile(dir, id)
			assert.Emptyf(t, got, "claudeFindSourceFile(%q)", id)
		}
	})
}

func TestExtractUUIDFromRollout(t *testing.T) {
	tests := []struct {
		filename string
		want     string
	}{
		{
			"rollout-20240115-abc12345-1234-5678-9abc-def012345678.jsonl",
			"abc12345-1234-5678-9abc-def012345678",
		},
		{
			"rollout-20240115T100000-abc12345-1234-5678-9abc-def012345678.jsonl",
			"abc12345-1234-5678-9abc-def012345678",
		},
		{
			"short.jsonl",
			"",
		},
		{
			"rollout-20240115-12345678-1234-1234-1234-1234567890ab-abc12345-1234-5678-9abc-def012345678.jsonl",
			"abc12345-1234-5678-9abc-def012345678",
		},
		{
			"rollout-20240115-abc12345-1234-5678-9abc-def012345678-suffix.jsonl",
			"",
		},
		{
			// A thread/revert page keys on <thread>_<rollout>.
			"rollout-2026-09-01T11-00-00-11111111-1111-4111-8111-111111111111_22222222-2222-4222-8222-222222222222.jsonl",
			"11111111-1111-4111-8111-111111111111_22222222-2222-4222-8222-222222222222",
		},
		{
			"rollout-20240115-ABC12345-1234-5678-9ABC-DEF012345678.jsonl",
			"ABC12345-1234-5678-9ABC-DEF012345678",
		},
		{
			"rollout-20240115-abc12345-1234-5678-9abc-def012345678_notauuid.jsonl",
			"",
		},
	}

	for _, tt := range tests {
		t.Run(tt.filename, func(t *testing.T) {
			got := ExtractUUIDFromRollout(tt.filename)
			assert.Equalf(t, tt.want, got, "extractUUID(%q)", tt.filename)
		})
	}
}

func TestCodexThreadIDFromSessionKey(t *testing.T) {
	const (
		thread  = "11111111-1111-4111-8111-111111111111"
		rollout = "22222222-2222-4222-8222-222222222222"
	)
	tests := []struct {
		name string
		key  string
		want string
	}{
		{"revert page", thread + "_" + rollout, thread},
		{"plain thread", thread, thread},
		{"underscore id", "run_1", "run_1"},
		{"empty", "", ""},
		{"thread with non-uuid suffix", thread + "_x", thread + "_x"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, CodexThreadIDFromSessionKey(tt.key))
		})
	}
}

func TestIsValidSessionID(t *testing.T) {
	tests := []struct {
		id   string
		want bool
	}{
		{"abc-123", true},
		{"session_1", true},
		{"abc123", true},
		{"", false},
		{"../etc", false},
		{"a b", false},
		{"a/b", false},
	}

	for _, tt := range tests {
		t.Run(tt.id, func(t *testing.T) {
			got := IsValidSessionID(tt.id)
			assert.Equalf(t, tt.want, got, "IsValidSessionID(%q)", tt.id)
		})
	}
}

func TestIsDigits(t *testing.T) {
	tests := []struct {
		s    string
		want bool
	}{
		{"123", true},
		{"0", true},
		{"", false},
		{"12a", false},
		{"abc", false},
		{"\uff11\uff12\uff13", true}, // Fullwidth digits are supported
	}

	for _, tt := range tests {
		t.Run(tt.s, func(t *testing.T) {
			got := IsDigits(tt.s)
			assert.Equalf(t, tt.want, got, "IsDigits(%q)", tt.s)
		})
	}
}

// --- Copilot discovery tests ---

// --- Symlink tests ---

func TestIsDirOrSymlink(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	realDir := filepath.Join(dir, "real-dir")
	require.NoError(t, os.MkdirAll(realDir, 0o755), "mkdir")

	realFile := filepath.Join(dir, "file.txt")
	require.NoError(t, os.WriteFile(realFile, []byte("hi"), 0o644), "write")

	if err := os.Symlink(
		realDir, filepath.Join(dir, "link-to-dir"),
	); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}

	require.NoError(t, os.Symlink(
		realFile, filepath.Join(dir, "link-to-file"),
	), "symlink")

	require.NoError(t, os.Symlink(
		filepath.Join(dir, "gone"),
		filepath.Join(dir, "broken"),
	), "symlink")

	entries, err := os.ReadDir(dir)
	require.NoError(t, err, "readdir")

	want := map[string]bool{
		"real-dir":     true,
		"file.txt":     false,
		"link-to-dir":  true,
		"link-to-file": false,
		"broken":       false,
	}

	for _, e := range entries {
		expected, ok := want[e.Name()]
		if !ok {
			continue
		}
		got := IsDirOrSymlink(e, dir)
		assert.Equalf(t, expected, got, "isDirOrSymlink(%q)", e.Name())
	}
}

func TestFindClaudeSourceFile_Symlink(t *testing.T) {
	t.Parallel()
	externalDir := t.TempDir()
	realDir := filepath.Join(externalDir, "real-project")
	require.NoError(t, os.MkdirAll(realDir, 0o755), "mkdir")
	require.NoError(t, os.WriteFile(
		filepath.Join(realDir, "sess-abc.jsonl"),
		[]byte("{}"), 0o644,
	), "write")

	searchDir := t.TempDir()
	linkDir := filepath.Join(searchDir, "linked-project")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}

	got := ClaudeFindSourceFile(searchDir, "sess-abc")
	require.NotEmpty(t, got, "expected to find session via symlink")
	assert.Equal(t, linkDir, filepath.Dir(got),
		"expected path through symlink")
}

func TestIsContainedIn(t *testing.T) {
	tests := []struct {
		name        string
		child, root string
		want        bool
	}{
		{
			name:  "child under root",
			child: "/a/b/c",
			root:  "/a/b",
			want:  true,
		},
		{
			name:  "same path",
			child: "/a/b",
			root:  "/a/b",
			want:  false,
		},
		{
			name:  "child outside root",
			child: "/a/x",
			root:  "/a/b",
			want:  false,
		},
		{
			name:  "traversal",
			child: "/a/b/../x",
			root:  "/a/b",
			want:  false,
		},
		{
			name:  "parent of root",
			child: "/a",
			root:  "/a/b",
			want:  false,
		},
		{
			name:  "dotdot-prefixed name",
			child: "/a/b/..hidden",
			root:  "/a/b",
			want:  true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := IsContainedIn(tt.child, tt.root)
			assert.Equalf(t, tt.want, got,
				"isContainedIn(%q, %q)", tt.child, tt.root)
		})
	}
}
