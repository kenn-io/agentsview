package parser

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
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
	require.Len(t, sources, 2) // Conversation DB wins over PB; implicit PB is separate.
	for _, source := range sources {
		assert.Equal(t, source.DisplayPath, source.Key)
		plan, supported, err := ResolveRawCapturePlan(t.Context(), provider, source)
		require.NoError(t, err)
		require.True(t, supported)
		assert.Contains(t, plan.SnapshotPaths, AntigravitySummariesDBName)
		if source.Key == primary {
			assert.Contains(t, plan.SnapshotPaths, "conversations/"+id+".db")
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

func TestAntigravityCLIRawCaptureKeepsPBWhenDBIsDirectory(t *testing.T) {
	root := t.TempDir()
	const id = "11111111-2222-3333-4444-555555555551"
	conversations := filepath.Join(root, "conversations")
	require.NoError(t, os.MkdirAll(filepath.Join(conversations, id+".db"), 0o700))
	pb := filepath.Join(conversations, id+".pb")
	require.NoError(t, os.WriteFile(pb, []byte("synthetic"), 0o600))
	provider, ok := NewProvider(AgentAntigravityCLI, ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	var paths []string
	complete, err := provider.(StreamingRawCaptureSourceProvider).DiscoverRawCaptureSourcesEach(t.Context(), func(source SourceRef) error {
		paths = append(paths, source.DisplayPath)
		return nil
	})
	require.NoError(t, err)
	assert.True(t, complete)
	assert.Contains(t, paths, pb)
}

func TestAntigravityCLIRawCaptureOmitsEscapingSource(t *testing.T) {
	root := t.TempDir()
	const id = "11111111-2222-3333-4444-555555555551"
	writeAntigravityCLIProviderFixture(t, root, id)
	outside := filepath.Join(t.TempDir(), "external.pb")
	require.NoError(t, os.WriteFile(outside, []byte("synthetic"), 0o600))
	require.NoError(t, os.Symlink(outside, filepath.Join(root, "conversations", "11111111-2222-3333-4444-555555555552.pb")))
	provider, ok := NewProvider(AgentAntigravityCLI, ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	var sources []SourceRef
	complete, err := provider.(StreamingRawCaptureSourceProvider).DiscoverRawCaptureSourcesEach(t.Context(), func(source SourceRef) error { sources = append(sources, source); return nil })
	assert.False(t, complete)
	require.Error(t, err)
	assert.True(t, OnlyRawCaptureOmissions(err))
	assert.Len(t, sources, 2)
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
	root := t.TempDir()
	const id = "11111111-2222-3333-4444-555555555551"
	writeAntigravityCLIProviderFixture(t, root, id)
	const maxEntries = 4
	for i := range maxEntries {
		require.NoError(t, os.WriteFile(filepath.Join(root, "brain", id, fmt.Sprintf("note-%d.md", i)), []byte("note"), 0o600))
	}
	provider, ok := NewProvider(AgentAntigravityCLI, ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	progress := 0
	ctx := WithRawCaptureDiscoveryProgress(t.Context(), func() error { progress++; return nil })
	complete, err := provider.(*antigravityCLIProvider).discoverRawCaptureSourcesEach(ctx, func(SourceRef) error { require.FailNow(t, "oversized conversation yielded"); return nil }, maxEntries)
	assert.False(t, complete)
	require.Error(t, err)
	assert.True(t, OnlyRawCaptureOmissions(err))
	assert.Positive(t, progress)
}

func TestAntigravityCLIRawCapturePreviewParity(t *testing.T) {
	for _, history := range []bool{false, true} {
		t.Run(strconv.FormatBool(history), func(t *testing.T) {
			root := t.TempDir()
			const id = "11111111-2222-3333-4444-555555555551"
			path := filepath.Join(root, "implicit", id+".pb")
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
			text := "Synthetic assistant response long enough to appear in the transcript preview."
			plain := append([]byte{0x0a, byte(len(text))}, []byte(text)...)
			key := bytes.Repeat([]byte{0x42}, 32)
			block, err := aes.NewCipher(key)
			require.NoError(t, err)
			gcm, err := cipher.NewGCM(block)
			require.NoError(t, err)
			nonce := bytes.Repeat([]byte{1}, gcm.NonceSize())
			require.NoError(t, os.WriteFile(path, append(nonce, gcm.Seal(nil, nonce, plain, nil)...), 0o600))
			if history {
				require.NoError(t, os.WriteFile(filepath.Join(root, "history.jsonl"), []byte(`{"display":"synthetic prompt","timestamp":1779000000000,"conversationId":"`+id+`"}`+"\n"), 0o600))
			}
			t.Setenv("ANTIGRAVITY_KEY", base64.StdEncoding.EncodeToString(key))
			provider, ok := NewProvider(AgentAntigravityCLI, ProviderConfig{Roots: []string{root}})
			require.True(t, ok)
			sources, err := DiscoverRawCaptureSources(t.Context(), provider)
			require.NoError(t, err)
			require.Len(t, sources.Sources, 1)
			source := sources.Sources[0]
			local, err := provider.Parse(t.Context(), ParseRequest{Source: source})
			require.NoError(t, err)
			require.Len(t, local.Results, 1)
			plan, _, err := ResolveRawCapturePlan(t.Context(), provider, source)
			require.NoError(t, err)
			dir := t.TempDir()
			augmented, entries, err := ResolveDerivedRawCaptureEntries(t.Context(), provider, source, plan, dir)
			require.NoError(t, err)
			require.Len(t, entries, 1)
			assert.Len(t, augmented.SidecarRoots, 1)
			info, err := os.Stat(entries[0].LocalPath)
			require.NoError(t, err)
			primary, err := os.Stat(path)
			require.NoError(t, err)
			assert.Equal(t, primary.ModTime(), info.ModTime())
			data, err := os.ReadFile(entries[0].LocalPath)
			require.NoError(t, err)
			assert.NotContains(t, string(data), os.Getenv("ANTIGRAVITY_KEY"))
			t.Setenv("ANTIGRAVITY_KEY", base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x43}, 32)))
			wrong, err := provider.(RawCaptureDeriver).DeriveRawCaptureEntries(t.Context(), plan, t.TempDir())
			require.NoError(t, err)
			assert.Empty(t, wrong)
			t.Setenv("ANTIGRAVITY_KEY", "")
			empty, err := provider.(RawCaptureDeriver).DeriveRawCaptureEntries(t.Context(), plan, t.TempDir())
			require.NoError(t, err)
			assert.Empty(t, empty)
			previewPath := strings.TrimSuffix(path, ".pb") + ".preview.json"
			require.NoError(t, os.WriteFile(previewPath, data, 0o600))
			t.Setenv("ANTIGRAVITY_KEY", base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x43}, 32)))
			hosted, err := provider.Parse(t.Context(), ParseRequest{Source: source})
			require.NoError(t, err)
			require.Len(t, hosted.Results, 1)
			assert.Equal(t, local.Results[0].Result.Messages, hosted.Results[0].Result.Messages)
			t.Setenv("ANTIGRAVITY_KEY", "")
			hosted, err = provider.Parse(t.Context(), ParseRequest{Source: source})
			require.NoError(t, err)
			require.Len(t, hosted.Results, 1)
			assert.Equal(t, local.Results[0].Result.Messages, hosted.Results[0].Result.Messages)
			require.NoError(t, os.Remove(previewPath))
			if !history {
				missing, err := provider.Parse(t.Context(), ParseRequest{Source: source})
				require.NoError(t, err)
				assert.Empty(t, missing.Results)
			}
		})
	}
}

func TestAntigravityCLIRawCapturePreviewSymlinkRoot(t *testing.T) {
	root := t.TempDir()
	link := filepath.Join(t.TempDir(), "linked")
	require.NoError(t, os.Symlink(root, link))
	path := filepath.Join(link, "conversation.pb")
	key := bytes.Repeat([]byte{0x42}, 32)
	block, err := aes.NewCipher(key)
	require.NoError(t, err)
	gcm, err := cipher.NewGCM(block)
	require.NoError(t, err)
	nonce := bytes.Repeat([]byte{1}, gcm.NonceSize())
	content := "Synthetic assistant response long enough to appear in the transcript preview."
	plain := append([]byte{0x0a, byte(len(content))}, []byte(content)...)
	require.NoError(t, os.WriteFile(path, append(nonce, gcm.Seal(nil, nonce, plain, nil)...), 0o600))
	t.Setenv("ANTIGRAVITY_KEY", base64.StdEncoding.EncodeToString(key))
	plan := RawCapturePlan{CaptureRoot: root, SourceKey: path, Entries: []RawCaptureEntry{{Path: "conversation.pb", LocalPath: path}}}
	entries, err := (&antigravityCLIProvider{}).DeriveRawCaptureEntries(t.Context(), plan, t.TempDir())
	require.NoError(t, err)
	require.Len(t, entries, 1)
	assert.Equal(t, "conversation.preview.json", entries[0].Path)
}

func TestAntigravityCLIRawCaptureRejectsUnsupportedPreviewVersion(t *testing.T) {
	text := "Synthetic assistant response long enough to appear in the transcript preview."
	for version, wantResults := range map[int]int{1: 1, 2: 0} {
		t.Run(strconv.Itoa(version), func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, "implicit", "11111111-2222-3333-4444-555555555551.pb")
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
			require.NoError(t, os.WriteFile(path, []byte("not decryptable"), 0o600))
			preview := fmt.Sprintf(`{"version":%d,"strings":[%q]}`, version, text)
			require.NoError(t, os.WriteFile(strings.TrimSuffix(path, ".pb")+".preview.json", []byte(preview), 0o600))
			t.Setenv("ANTIGRAVITY_KEY", "")
			provider, ok := NewProvider(AgentAntigravityCLI, ProviderConfig{Roots: []string{root}})
			require.True(t, ok)
			sources, err := DiscoverRawCaptureSources(t.Context(), provider)
			require.NoError(t, err)
			require.Len(t, sources.Sources, 1)
			parsed, err := provider.Parse(t.Context(), ParseRequest{Source: sources.Sources[0]})
			require.NoError(t, err)
			assert.Len(t, parsed.Results, wantResults)
		})
	}
}
