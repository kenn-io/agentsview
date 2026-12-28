package cursor

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
)

func TestDiscoverCursorSessions(t *testing.T) {
	cursorTranscripts := filepath.Join(
		"proj-dir", "agent-transcripts",
	)

	tests := []struct {
		name      string
		files     map[string]string
		wantCount int
	}{
		{
			name: "TxtOnly",
			files: map[string]string{
				filepath.Join(cursorTranscripts, "aaa.txt"): "user:\nhi",
			},
			wantCount: 1,
		},
		{
			name: "JsonlOnly",
			files: map[string]string{
				filepath.Join(cursorTranscripts, "bbb.jsonl"): `{"role":"user"}`,
			},
			wantCount: 1,
		},
		{
			name: "BothExtensionsDedupToJsonl",
			files: map[string]string{
				filepath.Join(cursorTranscripts, "ccc.txt"):   "user:\nhi",
				filepath.Join(cursorTranscripts, "ccc.jsonl"): `{"role":"user"}`,
			},
			wantCount: 1,
		},
		{
			name: "IgnoresOtherExtensions",
			files: map[string]string{
				filepath.Join(cursorTranscripts, "ddd.json"): "{}",
				filepath.Join(cursorTranscripts, "eee.log"):  "log",
			},
			wantCount: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			testkit.WriteTree(t, dir, tt.files)
			set := newCursorSourceSet([]string{dir})
			paths := set.discoverTranscriptPaths(dir)
			require.Len(t, paths, tt.wantCount, "paths count")
		})
	}
}

func TestDiscoverCursorSessions_NestedLayout(t *testing.T) {
	cursorTranscripts := filepath.Join(
		"proj-dir", "agent-transcripts",
	)

	tests := []struct {
		name      string
		files     map[string]string
		wantCount int
	}{
		{
			name: "NestedJsonl",
			files: map[string]string{
				filepath.Join(cursorTranscripts, "aaa", "aaa.jsonl"): `{"role":"user"}`,
			},
			wantCount: 1,
		},
		{
			name: "NestedTxt",
			files: map[string]string{
				filepath.Join(cursorTranscripts, "bbb", "bbb.txt"): "user:\nhi",
			},
			wantCount: 1,
		},
		{
			name: "NestedWithSubagentsDiscovered",
			files: map[string]string{
				filepath.Join(cursorTranscripts, "ccc", "ccc.jsonl"):               `{"role":"user"}`,
				filepath.Join(cursorTranscripts, "ccc", "subagents", "sub1.jsonl"): `{"role":"user"}`,
				filepath.Join(cursorTranscripts, "ccc", "subagents", "sub2.jsonl"): `{"role":"user"}`,
			},
			wantCount: 3,
		},
		{
			name: "NestedDedupPrefersJsonl",
			files: map[string]string{
				filepath.Join(cursorTranscripts, "ddd", "ddd.txt"):   "user:\nhi",
				filepath.Join(cursorTranscripts, "ddd", "ddd.jsonl"): `{"role":"user"}`,
			},
			wantCount: 1,
		},
		{
			name: "NestedIgnoresAuxiliaryFiles",
			files: map[string]string{
				filepath.Join(cursorTranscripts, "eee", "eee.jsonl"):   `{"role":"user"}`,
				filepath.Join(cursorTranscripts, "eee", "other.jsonl"): `{"role":"user"}`,
				filepath.Join(cursorTranscripts, "eee", "notes.txt"):   "notes",
			},
			wantCount: 1,
		},
		{
			name: "MixedFlatAndNested",
			files: map[string]string{
				filepath.Join(cursorTranscripts, "flat.txt"):               "user:\nhi",
				filepath.Join(cursorTranscripts, "nested", "nested.jsonl"): `{"role":"user"}`,
			},
			wantCount: 2,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			testkit.WriteTree(t, dir, tt.files)
			set := newCursorSourceSet([]string{dir})
			paths := set.discoverTranscriptPaths(dir)
			require.Len(t, paths, tt.wantCount, "paths count")
		})
	}
}

func TestDiscoverCursorSessions_DedupPrefersJsonl(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	transcripts := filepath.Join(
		"proj-dir", "agent-transcripts",
	)
	testkit.WriteTree(t, dir, map[string]string{
		filepath.Join(transcripts, "sess.txt"):   "user:\nhi",
		filepath.Join(transcripts, "sess.jsonl"): `{"role":"user"}`,
	})
	set := newCursorSourceSet([]string{dir})
	paths := set.discoverTranscriptPaths(dir)
	require.Len(t, paths, 1, "paths count")
	assert.True(t, strings.HasSuffix(paths[0], ".jsonl"),
		"expected .jsonl path, got %q", paths[0])
}

func TestParseCursorTranscriptRelPath(t *testing.T) {
	// Layout coverage lives in TestParseCursorTranscriptRel; this pins the
	// exported wrapper's contract of returning only the project directory.
	tests := []struct {
		name        string
		rel         string
		wantProject string
		wantOK      bool
	}{
		{
			name:        "flat",
			rel:         filepath.Join("proj-dir", "agent-transcripts", "sess.jsonl"),
			wantProject: "proj-dir",
			wantOK:      true,
		},
		{
			name:        "subagent file",
			rel:         filepath.Join("proj-dir", "agent-transcripts", "sess", "subagents", "child.jsonl"),
			wantProject: "proj-dir",
			wantOK:      true,
		},
		{
			name:   "escapes root",
			rel:    filepath.Join("..", "agent-transcripts", "sess.jsonl"),
			wantOK: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotProject, gotOK := ParseCursorTranscriptRelPath(tt.rel)
			require.Equal(t, tt.wantOK, gotOK, "ok")
			assert.Equal(t, tt.wantProject, gotProject, "project")
		})
	}
}

func TestFindCursorSourceFile(t *testing.T) {
	cursorTranscripts := filepath.Join(
		"proj-dir", "agent-transcripts",
	)

	t.Run("FindsTxt", func(t *testing.T) {
		dir := t.TempDir()
		testkit.WriteTree(t, dir, map[string]string{
			filepath.Join(cursorTranscripts, "sess1.txt"): "data",
		})
		got := cursorFindSourceFile(dir, "sess1")
		assert.NotEmpty(t, got, "expected to find .txt file")
	})

	t.Run("FindsJsonl", func(t *testing.T) {
		dir := t.TempDir()
		testkit.WriteTree(t, dir, map[string]string{
			filepath.Join(cursorTranscripts, "sess2.jsonl"): "{}",
		})
		got := cursorFindSourceFile(dir, "sess2")
		assert.NotEmpty(t, got, "expected to find .jsonl file")
	})

	t.Run("PrefersJsonlWhenBothExist", func(t *testing.T) {
		dir := t.TempDir()
		testkit.WriteTree(t, dir, map[string]string{
			filepath.Join(cursorTranscripts, "sess3.txt"):   "old",
			filepath.Join(cursorTranscripts, "sess3.jsonl"): "new",
		})
		jsonlPath := filepath.Join(
			dir, cursorTranscripts, "sess3.jsonl",
		)
		got := cursorFindSourceFile(dir, "sess3")
		assert.Equal(t, jsonlPath, got, "(.jsonl preferred)")
	})

	t.Run("FindsNestedJsonl", func(t *testing.T) {
		dir := t.TempDir()
		testkit.WriteTree(t, dir, map[string]string{
			filepath.Join(cursorTranscripts, "sess4", "sess4.jsonl"): "{}",
		})
		got := cursorFindSourceFile(dir, "sess4")
		require.NotEmpty(t, got, "expected to find nested .jsonl file")
		assert.True(t, strings.HasSuffix(got, filepath.Join("sess4", "sess4.jsonl")),
			"unexpected path %q", got)
	})

	t.Run("PrefersJsonlOverNestedTxt", func(t *testing.T) {
		dir := t.TempDir()
		testkit.WriteTree(t, dir, map[string]string{
			filepath.Join(cursorTranscripts, "sess5", "sess5.txt"):   "old",
			filepath.Join(cursorTranscripts, "sess5", "sess5.jsonl"): "new",
		})
		got := cursorFindSourceFile(dir, "sess5")
		assert.True(t, strings.HasSuffix(got, "sess5.jsonl"),
			"expected .jsonl path, got %q", got)
	})

	t.Run("NotFound", func(t *testing.T) {
		dir := t.TempDir()
		got := cursorFindSourceFile(dir, "nonexistent")
		assert.Empty(t, got, "expected empty")
	})
}
