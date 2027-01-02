package aider

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
)

func TestAiderStreamingDiscoveryReportsTraversalLimits(t *testing.T) {
	writeHistory := func(t *testing.T, root, project string) {
		t.Helper()
		dir := filepath.Join(root, project)
		require.NoError(t, os.MkdirAll(dir, 0o755))
		require.NoError(t, os.WriteFile(
			filepath.Join(dir, parser.AiderHistoryFile),
			[]byte("# aider chat started at 2026-07-14 12:00:00\n#### hello  \nworld\n"),
			0o600,
		))
	}

	for _, tc := range []struct {
		name   string
		limits parser.DiscoveryTraversalLimits
		files  int
		want   string
	}{
		{name: "time", limits: parser.DiscoveryTraversalLimits{Expired: func() bool { return true }}, files: 1, want: "time budget"},
		{name: "directories", limits: parser.DiscoveryTraversalLimits{MaxDirs: 1}, files: 2, want: "directory limit"},
		{name: "files", limits: parser.DiscoveryTraversalLimits{MaxFiles: 1}, files: 2, want: "file limit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			for i := range tc.files {
				writeHistory(t, root, fmt.Sprintf("project-%d", i))
			}
			provider, ok := newTestProvider(parser.AgentAider, parser.ProviderConfig{Roots: []string{root}})
			require.True(t, ok)
			ctx := parser.WithDiscoveryTraversalLimits(t.Context(), tc.limits)

			err := provider.(parser.StreamingDiscoverer).DiscoverEach(ctx, func(parser.SourceRef) error { return nil })

			var incomplete parser.DiscoveryIncompleteError
			require.ErrorAs(t, err, &incomplete)
			assert.Contains(t, err.Error(), tc.want)
			assert.NotErrorIs(t, err, context.Canceled)
		})
	}
}

func TestAiderProviderFindSourceUsesCanonicalIdentity(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	require.NoError(t, os.MkdirAll(repo, 0o755))
	historyPath := filepath.Join(repo, AiderHistoryFileName())
	require.NoError(t, os.WriteFile(historyPath, []byte(strings.Join([]string{
		"# aider chat started at 2026-06-09 14:01:00",
		"#### canonical prompt  ",
		"canonical answer",
	}, "\n")+"\n"), 0o644))

	remoteHistoryPath := "/remote/repo/" + AiderHistoryFileName()
	rewriter := func(path string) string {
		if history, idx, ok := parser.ParseAiderVirtualPath(path); ok && history == historyPath {
			return AiderVirtualPath(remoteHistoryPath, idx)
		}
		if path == historyPath {
			return remoteHistoryPath
		}
		return path
	}
	provider, ok := newTestProvider(parser.AgentAider, parser.ProviderConfig{
		Roots:        []string{root},
		Machine:      "remote-host",
		PathRewriter: rewriter,
	})
	require.True(t, ok)

	discovered, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, discovered, 1)
	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{
		Source: discovered[0],
	})
	require.NoError(t, err)
	require.Len(t, outcome.Results, 1)
	result := outcome.Results[0].Result
	rawID := strings.TrimPrefix(result.Session.ID, "aider:")
	localVirtualPath := result.Session.File.Path
	remoteVirtualPath := rewriter(localVirtualPath)

	foundByRawID, ok, err := provider.FindSource(
		t.Context(),
		parser.FindSourceRequest{RawSessionID: rawID},
	)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, localVirtualPath, foundByRawID.DisplayPath)

	foundByStoredPath, ok, err := provider.FindSource(
		t.Context(),
		parser.FindSourceRequest{StoredFilePath: remoteVirtualPath},
	)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, localVirtualPath, foundByStoredPath.DisplayPath)

	foundByFingerprintKey, ok, err := provider.FindSource(
		t.Context(),
		parser.FindSourceRequest{FingerprintKey: remoteVirtualPath},
	)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, localVirtualPath, foundByFingerprintKey.DisplayPath)
}

func TestAiderReconciliationCachePreservesRawHeaderBytes(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	require.NoError(t, os.MkdirAll(repo, 0o755))
	historyPath := filepath.Join(repo, AiderHistoryFileName())

	// Two runs whose headers differ only by literal U+FFFD vs raw invalid
	// UTF-8 byte 0xff must keep distinct session IDs and transcripts through
	// reconciliation caching.
	content := "# aider chat started at 2026-06-09 14:01:00 \ufffd\n" +
		"#### prompt A  \nanswer A\n" +
		"# aider chat started at 2026-06-09 14:01:00 \xff\n" +
		"#### prompt B  \nanswer B\n"
	require.NoError(t, os.WriteFile(historyPath, []byte(content), 0o644))

	provider, ok := newTestProvider(parser.AgentAider, parser.ProviderConfig{
		Roots:   []string{root},
		Machine: "local",
	})
	require.True(t, ok)

	ctx, closeCache, err := parser.WithReconciliationCache(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { _ = closeCache() })

	var refs []parser.SourceRef
	require.NoError(t, provider.(parser.StreamingDiscoverer).DiscoverEach(ctx, func(ref parser.SourceRef) error {
		refs = append(refs, ref)
		return nil
	}))
	require.Len(t, refs, 2)

	var results []parser.ParseResult
	for _, ref := range refs {
		outcome, err := provider.Parse(ctx, parser.ParseRequest{Source: ref, Machine: "local"})
		require.NoError(t, err)
		require.Len(t, outcome.Results, 1)
		results = append(results, outcome.Results[0].Result)
	}
	assert.NotEqual(t, results[0].Session.ID, results[1].Session.ID)
	assert.Equal(t, "prompt A", results[0].Session.FirstMessage)
	assert.Equal(t, "prompt B", results[1].Session.FirstMessage)

	// Replaying the cached scan must yield the exact same distinct IDs.
	var replayed []parser.SourceRef
	require.NoError(t, provider.(parser.StreamingDiscoverer).DiscoverEach(ctx, func(ref parser.SourceRef) error {
		replayed = append(replayed, ref)
		return nil
	}))
	require.Len(t, replayed, 2)
	assert.Equal(t, refs[0].ReconciliationIdentity, replayed[0].ReconciliationIdentity)
	assert.Equal(t, refs[1].ReconciliationIdentity, replayed[1].ReconciliationIdentity)
	assert.NotEqual(t, replayed[0].ReconciliationIdentity, replayed[1].ReconciliationIdentity)
	assert.Equal(t, "aider:"+replayed[0].ReconciliationIdentity, results[0].Session.ID)
	assert.Equal(t, "aider:"+replayed[1].ReconciliationIdentity, results[1].Session.ID)
}
