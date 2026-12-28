package amp

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
)

func assertSourceRefs(t *testing.T, got []parser.SourceRef, wantFilenames []string, wantAgent parser.AgentType) {
	t.Helper()

	want := make(map[string]bool)
	for _, f := range wantFilenames {
		want[f] = true
	}

	gotMap := make(map[string]bool)
	for _, f := range got {
		base := filepath.Base(f.DisplayPath)
		gotMap[base] = true
		assert.Equalf(t, wantAgent, f.Provider, "file %q: provider", base)
	}

	assert.Len(t, got, len(want), "files total")

	for file := range want {
		assert.Truef(t, gotMap[file], "missing expected file: %q", file)
	}
	for file := range gotMap {
		assert.Truef(t, want[file], "got unexpected file: %q", file)
	}
}

func TestAmpProviderDiscoversSessions(t *testing.T) {
	tests := []struct {
		name      string
		files     map[string]string
		wantFiles []string
	}{
		{
			name: "Basic",
			files: map[string]string{
				"T-019ca26f-aaaa-bbbb-cccc-dddddddddddd.json": "{}",
				"T-019ca26f-ffff-eeee-dddd-cccccccccccc.json": "{}",
				"T-.json":         "{}",
				"T--invalid.json": "{}",
				"README.md":       "{}",
				"T-not-json.txt":  "{}",
			},
			wantFiles: []string{
				"T-019ca26f-aaaa-bbbb-cccc-dddddddddddd.json",
				"T-019ca26f-ffff-eeee-dddd-cccccccccccc.json",
			},
		},
		{
			name:      "Empty",
			files:     map[string]string{},
			wantFiles: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			testkit.WriteTree(t, dir, tt.files)
			provider, ok := newTestProvider(parser.AgentAmp, parser.ProviderConfig{
				Roots:   []string{dir},
				Machine: "local",
			})
			require.True(t, ok)
			files, err := provider.Discover(t.Context())
			require.NoError(t, err)
			assertSourceRefs(t, files, tt.wantFiles, parser.AgentAmp)
		})
	}

	t.Run("Nonexistent", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "does-not-exist")
		provider, ok := newTestProvider(parser.AgentAmp, parser.ProviderConfig{
			Roots:   []string{dir},
			Machine: "local",
		})
		require.True(t, ok)
		files, err := provider.Discover(t.Context())
		require.NoError(t, err)
		assert.Empty(t, files, "expected empty")
	})
}

func TestAmpProviderFindsSourceFile(t *testing.T) {
	t.Run("Found", func(t *testing.T) {
		dir := t.TempDir()
		rel := "T-019ca26f-aaaa-bbbb-cccc-dddddddddddd.json"
		testkit.WriteTree(t, dir, map[string]string{
			rel: "{}",
		})
		provider, ok := newTestProvider(parser.AgentAmp, parser.ProviderConfig{
			Roots:   []string{dir},
			Machine: "local",
		})
		require.True(t, ok)
		got, ok, err := provider.FindSource(
			t.Context(),
			parser.FindSourceRequest{
				RawSessionID: "T-019ca26f-aaaa-bbbb-cccc-dddddddddddd",
			},
		)
		require.NoError(t, err)
		require.True(t, ok)
		want := filepath.Join(dir, rel)
		assert.Equal(t, want, got.DisplayPath)
	})

	t.Run("Nonexistent", func(t *testing.T) {
		dir := t.TempDir()
		provider, ok := newTestProvider(parser.AgentAmp, parser.ProviderConfig{
			Roots:   []string{dir},
			Machine: "local",
		})
		require.True(t, ok)
		_, ok, err := provider.FindSource(
			t.Context(),
			parser.FindSourceRequest{
				RawSessionID: "T-019ca26f-aaaa-bbbb-cccc-dddddddddddd",
			},
		)
		require.NoError(t, err)
		assert.False(t, ok, "expected empty")
	})

	t.Run("Validation", func(t *testing.T) {
		dir := t.TempDir()
		provider, ok := newTestProvider(parser.AgentAmp, parser.ProviderConfig{
			Roots:   []string{dir},
			Machine: "local",
		})
		require.True(t, ok)
		tests := []string{
			"",
			"../bad",
			"T bad",
			"bad",
			"T-",
		}
		for _, id := range tests {
			_, ok, err := provider.FindSource(
				t.Context(),
				parser.FindSourceRequest{RawSessionID: id},
			)
			require.NoError(t, err)
			assert.Falsef(t, ok, "Amp provider FindSource(%q)", id)
		}
	})
}
