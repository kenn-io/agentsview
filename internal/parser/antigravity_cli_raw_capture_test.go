package parser

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAntigravityCLIRawCapturePlanAndRouting(t *testing.T) {
	root := t.TempDir()
	const id = "11111111-2222-3333-4444-555555555551"
	writeAntigravityCLIProviderFixture(t, root, id)
	writeAntigravitySummaryRow(t, root, id, "/work/demo")
	primary := filepath.Join(root, "conversations", id+".db")
	for _, relative := range []string{"annotations/" + id + ".pbtxt", "brain/" + id + "/notes.md", "brain/" + id + "/notes.md.metadata.json", "cache/last_conversations.json"} {
		path := filepath.Join(root, relative)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
		require.NoError(t, os.WriteFile(path, []byte("{}"), 0o600))
	}
	provider, ok := NewProvider(AgentAntigravityCLI, ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	var sources []SourceRef
	complete, err := provider.(StreamingRawCaptureSourceProvider).DiscoverRawCaptureSourcesEach(t.Context(), func(source SourceRef) error { sources = append(sources, source); return nil })
	require.NoError(t, err)
	require.True(t, complete)
	require.Len(t, sources, 2) // Prefer the migrated conversation and retain the implicit source.
	for _, source := range sources {
		plan, supported, err := ResolveRawCapturePlan(t.Context(), provider, source)
		require.NoError(t, err)
		require.True(t, supported)
		assert.Contains(t, plan.Entries, RawCaptureEntry{Path: AntigravitySummariesDBName, LocalPath: filepath.Join(root, AntigravitySummariesDBName)})
		if source.Key == primary {
			assert.Equal(t, "conversations/"+id+".db", plan.SnapshotPath)
		}
	}
	for _, event := range []string{primary, primary + "-wal", filepath.Join(root, "annotations", id+".pbtxt"), filepath.Join(root, "brain", id, "notes.md")} {
		routed, err := provider.(RawCaptureSourceProvider).RawCaptureSourcesForChangedPath(t.Context(), ChangedPathRequest{Path: event})
		require.NoError(t, err)
		require.NotEmpty(t, routed, event)
		assert.Equal(t, primary, routed[0].Key)
	}
	for _, event := range []string{filepath.Join(root, "history.jsonl"), filepath.Join(root, "cache", "last_conversations.json"), filepath.Join(root, AntigravitySummariesDBName) + "-wal"} {
		routed, err := provider.(RawCaptureSourceProvider).RawCaptureSourcesForChangedPath(t.Context(), ChangedPathRequest{Path: event})
		require.ErrorIs(t, err, ErrRawCaptureDeferred)
		assert.Empty(t, routed)
	}
}

func TestAntigravityCLIRawCaptureReportsDisappearingDirectory(t *testing.T) {
	root := t.TempDir()
	writeAntigravityCLIProviderFixture(t, root, "11111111-2222-3333-4444-555555555551")
	provider, ok := NewProvider(AgentAntigravityCLI, ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	ctx := withStreamingDirectoryReader(t.Context(), func(ctx context.Context, dir string, yield func(os.DirEntry) error) error {
		if filepath.Base(dir) == "implicit" {
			return errors.Join(errStreamingDirectoryChanged, os.ErrNotExist)
		}
		return streamDirectoryEntriesDirect(ctx, dir, yield)
	})
	complete, err := provider.(StreamingRawCaptureSourceProvider).DiscoverRawCaptureSourcesEach(ctx, func(SourceRef) error { return nil })
	assert.False(t, complete)
	assert.ErrorIs(t, err, errStreamingDirectoryChanged)
}

func TestAntigravityCLIRawCaptureInstanceKeys(t *testing.T) {
	root := filepath.Join(t.TempDir(), "providers", "antigravity")
	const id = "11111111-2222-3333-4444-555555555551"
	for _, instance := range []string{"aaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbb"} {
		writeAntigravityCLIProviderFixture(t, filepath.Join(root, instance, "antigravity-acp"), id)
	}
	provider, ok := NewProvider(AgentAntigravityCLI, ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	keys := map[string]bool{}
	complete, err := provider.(StreamingRawCaptureSourceProvider).DiscoverRawCaptureSourcesEach(t.Context(), func(source SourceRef) error { require.False(t, keys[source.Key]); keys[source.Key] = true; return nil })
	require.NoError(t, err)
	assert.True(t, complete)
	assert.Len(t, keys, 4)
}

func TestAntigravityCLIRawCaptureEntryLimitAndProgress(t *testing.T) {
	for _, mode := range []string{"entry limit", "escaping source"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			const id = "11111111-2222-3333-4444-555555555551"
			writeAntigravityCLIProviderFixture(t, root, id)
			maxEntries := RawCaptureMaxEntries
			if mode == "entry limit" {
				maxEntries = 4
				for i := range maxEntries {
					require.NoError(t, os.WriteFile(filepath.Join(root, "brain", id, fmt.Sprintf("note-%d.md", i)), []byte("note"), 0o600))
				}
			} else {
				outside := filepath.Join(t.TempDir(), "external.db")
				require.NoError(t, os.WriteFile(outside, []byte("synthetic"), 0o600))
				require.NoError(t, os.Symlink(outside, filepath.Join(root, "conversations", "11111111-2222-3333-4444-555555555552.db")))
			}
			provider, ok := NewProvider(AgentAntigravityCLI, ProviderConfig{Roots: []string{root}})
			require.True(t, ok)
			progress := 0
			ctx := WithRawCaptureDiscoveryProgress(t.Context(), func() error { progress++; return nil })
			var sources []SourceRef
			complete, err := provider.(*antigravityCLIProvider).discoverRawCaptureSourcesEach(ctx, func(source SourceRef) error { sources = append(sources, source); return nil }, maxEntries)
			assert.False(t, complete)
			require.Error(t, err)
			assert.True(t, OnlyRawCaptureOmissions(err))
			if mode == "entry limit" {
				assert.Empty(t, sources)
				assert.Positive(t, progress)
			} else {
				require.Len(t, sources, 2)
				for _, source := range sources {
					assert.NotEqual(t, "11111111-2222-3333-4444-555555555552.db", filepath.Base(source.Key))
				}
			}
		})
	}
}

func TestAntigravityCLIRawCaptureIncludesLegacy(t *testing.T) {
	root := t.TempDir()
	const id = "11111111-2222-3333-4444-555555555551"
	legacy := filepath.Join(root, "conversations", id+".pb")
	implicit := filepath.Join(root, "implicit", id+".pb")
	for _, path := range []string{legacy, implicit} {
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
		require.NoError(t, os.WriteFile(path, []byte("synthetic"), 0o600))
	}
	provider, ok := NewProvider(AgentAntigravityCLI, ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	raw, err := DiscoverRawCaptureSources(t.Context(), provider)
	require.NoError(t, err)
	require.Len(t, raw.Sources, 2)
	assert.ElementsMatch(t, []string{legacy, implicit}, []string{raw.Sources[0].DisplayPath, raw.Sources[1].DisplayPath})
	for _, path := range []string{legacy, strings.TrimSuffix(legacy, ".pb") + ".trajectory.json"} {
		routed, err := provider.(RawCaptureSourceProvider).RawCaptureSourcesForChangedPath(t.Context(), ChangedPathRequest{Path: path})
		require.NoError(t, err)
		require.Len(t, routed, 1)
		assert.Equal(t, legacy, routed[0].DisplayPath)
	}
}

func TestAntigravityCLIRawCaptureScopesSharedFiles(t *testing.T) {
	root := t.TempDir()
	const id = "11111111-2222-3333-4444-555555555551"
	selected := `{"conversationId":"` + id + `","display":"Selected prompt","timestamp":1}` + "\n"
	nudge := fmt.Sprintf("{\"display\":%q,\"timestamp\":2,\"workspace\":\"/work/demo\"}\n", antigravityCLINoToolCallNudge)
	history := selected + nudge + "{\"conversationId\":\"other\",\"display\":\"Other prompt\",\"timestamp\":3}\n{\"display\":\"Untagged prompt\",\"timestamp\":4}\n"
	history += fmt.Sprintf("{\"display\":%q,\"timestamp\":2,\"workspace\":\"/work/other\"}\n", antigravityCLINoToolCallNudge)
	history += "{\"display\":\"Unrelated workspace prompt\",\"timestamp\":5,\"workspace\":\"/work/other\"}\n"
	history += "{\"display\":\"Unrelated prompt in the same workspace\",\"timestamp\":6,\"workspace\":\"/work/demo\"}\n"
	require.NoError(t, os.WriteFile(filepath.Join(root, "history.jsonl"), []byte(history), 0o600))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "cache"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(root, "cache", "last_conversations.json"), []byte(`{"/work/demo":"`+id+`","/work/other":"other"}`), 0o600))
	provider, ok := NewProvider(AgentAntigravityCLI, ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	entries, err := provider.(*antigravityCLIProvider).DeriveRawCaptureEntries(t.Context(), RawCapturePlan{CaptureRoot: root, SourceKey: filepath.Join(root, "conversations", id+".db")}, t.TempDir())
	require.NoError(t, err)
	require.Len(t, entries, 2)
	for _, entry := range entries {
		content, err := os.ReadFile(entry.LocalPath)
		require.NoError(t, err)
		assert.False(t, entry.Appendable)
		switch entry.Path {
		case "history.jsonl":
			assert.Equal(t, selected+nudge, string(content))
		case "cache/last_conversations.json":
			assert.JSONEq(t, `{"/work/demo":"`+id+`"}`, string(content))
		default:
			require.Fail(t, "unexpected entry", entry.Path)
		}
	}
}

func TestAntigravityCLIRawCapturePreservesUntaggedWorkspaceInference(t *testing.T) {
	root := t.TempDir()
	const id = "11111111-2222-3333-4444-555555555551"
	primary := filepath.Join(root, "conversations", id+".db")
	require.NoError(t, os.MkdirAll(filepath.Dir(primary), 0o700))
	createAntigravityTestDB(t, primary)
	history := `{"display":"user prompt text goes here","timestamp":1779000010000,"workspace":"/work/demo"}` + "\n"
	history += `{"display":"unrelated prompt","timestamp":1779000010000,"workspace":"/work/other"}` + "\n"
	require.NoError(t, os.WriteFile(filepath.Join(root, "history.jsonl"), []byte(history), 0o600))
	parse := func(root string) string {
		provider := newAntigravityCLITestProvider(t, root)
		sources, err := provider.Discover(t.Context())
		require.NoError(t, err)
		require.Len(t, sources, 1)
		outcome, err := provider.Parse(t.Context(), ParseRequest{Source: sources[0], Machine: "m"})
		require.NoError(t, err)
		require.Len(t, outcome.Results, 1)
		return outcome.Results[0].Result.Session.Cwd
	}
	require.Equal(t, "/work/demo", parse(root))
	captured := t.TempDir()
	provider := &antigravityCLIProvider{}
	entries, err := provider.DeriveRawCaptureEntries(t.Context(), RawCapturePlan{CaptureRoot: root, SourceKey: primary}, captured)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Join(captured, "conversations"), 0o700))
	createAntigravityTestDB(t, filepath.Join(captured, "conversations", id+".db"))
	for _, entry := range entries {
		content, err := os.ReadFile(entry.LocalPath)
		require.NoError(t, err)
		assert.NotContains(t, string(content), "unrelated prompt")
	}
	assert.Equal(t, "/work/demo", parse(captured))
}

func TestAntigravityCLIRawCapturePrefersMigratedConversation(t *testing.T) {
	root := t.TempDir()
	const id = "11111111-2222-3333-4444-555555555551"
	writeAntigravityCLIProviderFixture(t, root, id)
	provider, ok := NewProvider(AgentAntigravityCLI, ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	raw, err := DiscoverRawCaptureSources(t.Context(), provider)
	require.NoError(t, err)
	var paths []string
	for _, source := range raw.Sources {
		paths = append(paths, source.DisplayPath)
	}
	assert.ElementsMatch(t, []string{filepath.Join(root, "conversations", id+".db"), filepath.Join(root, "implicit", id+".pb")}, paths)
}

func TestAntigravityCLIRawCaptureOversizedHistory(t *testing.T) {
	root := t.TempDir()
	const id = "11111111-2222-3333-4444-555555555551"
	selected := `{"conversationId":"` + id + `","display":"Selected prompt","timestamp":1}` + "\n"
	history := selected + `{"conversationId":"other","display":"` + strings.Repeat("x", 5*1024*1024) + `","timestamp":2}` + "\n" + selected
	require.NoError(t, os.WriteFile(filepath.Join(root, "history.jsonl"), []byte(history), 0o600))
	provider := &antigravityCLIProvider{}
	entries, err := provider.DeriveRawCaptureEntries(t.Context(), RawCapturePlan{CaptureRoot: root, SourceKey: filepath.Join(root, "conversations", id+".db")}, t.TempDir())
	require.NoError(t, err)
	require.Len(t, entries, 1)
	content, err := os.ReadFile(entries[0].LocalPath)
	require.NoError(t, err)
	assert.Equal(t, selected, string(content))
}

func TestAntigravityCLIRawDiscoveryNeedsNoTemporaryDirectory(t *testing.T) {
	root := t.TempDir()
	writeAntigravityCLIProviderFixture(t, root, "11111111-2222-3333-4444-555555555551")
	provider, ok := NewProvider(AgentAntigravityCLI, ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	t.Setenv("TMPDIR", filepath.Join(root, "missing"))
	sources, err := DiscoverRawCaptureSources(t.Context(), provider)
	require.NoError(t, err)
	require.Len(t, sources.Sources, 2)
}

func TestAntigravityCLIRawCapturePreservesWorkspaceOrder(t *testing.T) {
	root := t.TempDir()
	const id = "11111111-2222-3333-4444-555555555551"
	require.NoError(t, os.MkdirAll(filepath.Join(root, "cache"), 0o700))
	path := filepath.Join(root, "cache", "last_conversations.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"/work/zebra":"`+id+`","/work/other":"other","/work/alpha":"`+id+`"}`), 0o600))
	provider := &antigravityCLIProvider{}
	entries, err := provider.DeriveRawCaptureEntries(t.Context(), RawCapturePlan{CaptureRoot: root, SourceKey: filepath.Join(root, "conversations", id+".db")}, t.TempDir())
	require.NoError(t, err)
	require.Len(t, entries, 1)
	assert.Equal(t, antigravityProjectMapFromLastConversations(path)[id], antigravityProjectMapFromLastConversations(entries[0].LocalPath)[id])
}

func TestAntigravityCLIRawCaptureScopesSymlinkedMetadata(t *testing.T) {
	for _, relative := range []string{"history.jsonl", "cache/last_conversations.json"} {
		t.Run(relative, func(t *testing.T) {
			root := t.TempDir()
			const id = "11111111-2222-3333-4444-555555555551"
			content := `{"conversationId":"` + id + `","display":"Selected prompt","timestamp":1}` + "\n"
			if relative != "history.jsonl" {
				content = `{"/work/demo":"` + id + `"}`
			}
			target := filepath.Join(root, "metadata")
			require.NoError(t, os.WriteFile(target, []byte(content), 0o600))
			path := filepath.Join(root, filepath.FromSlash(relative))
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
			require.NoError(t, os.Symlink(target, path))
			provider := &antigravityCLIProvider{}
			entries, err := provider.DeriveRawCaptureEntries(t.Context(), RawCapturePlan{CaptureRoot: root, SourceKey: filepath.Join(root, "conversations", id+".db")}, t.TempDir())
			require.NoError(t, err)
			require.Len(t, entries, 1)
			got, err := os.ReadFile(entries[0].LocalPath)
			require.NoError(t, err)
			assert.Equal(t, content, string(got))
		})
	}
}
