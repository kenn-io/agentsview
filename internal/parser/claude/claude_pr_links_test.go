package claude

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestClaudePRLinksDeduplicateWithoutCappingDistinctLinks(t *testing.T) {
	t.Parallel()
	duplicates := strings.Join([]string{
		`{"type":"user","sessionId":"pr-links","uuid":"u1","timestamp":"2026-10-05T03:00:00Z","message":{"content":"open a PR"}}`,
		`{"type":"assistant","uuid":"a1","parentUuid":"u1","timestamp":"2026-10-05T03:01:00Z","message":{"content":[{"type":"text","text":"done"}]}}`,
		`{"type":"pr-link","prNumber":123,"prUrl":"https://github.com/owner/repo/pull/123","prRepository":"owner/repo","sessionId":"pr-links","timestamp":"2026-10-05T03:21:20.583Z"}`,
		`{"type":"pr-link","prNumber":9,"prUrl":"https://github.com/owner/other/pull/9","prRepository":"owner/other","sessionId":"pr-links","timestamp":"2026-10-05T03:30:00Z"}`,
		`{"type":"pr-link","prNumber":123,"prUrl":"https://github.com/owner/repo/pull/123","prRepository":"owner/repo","sessionId":"pr-links","timestamp":"2026-10-05T03:40:00Z"}`,
		`{"type":"pr-link","prUrl":"not a url","sessionId":"pr-links"}`,
	}, "\n") + "\n"
	var many strings.Builder
	many.WriteString(testkit.ClaudeTranscript("Open pull requests"))
	for i := 1; i <= 101; i++ {
		fmt.Fprintf(&many, "\n{\"type\":\"pr-link\",\"prUrl\":\"https://github.com/owner/repo/pull/%d\",\"prRepository\":\"owner/repo\",\"prNumber\":%d}", i, i)
	}
	for _, tt := range []struct {
		name, content, firstURL, lastURL, lastRepository string
		count, firstNumber                               int
	}{
		{"duplicates", duplicates, "https://github.com/owner/repo/pull/123", "https://github.com/owner/other/pull/9", "owner/other", 2, 123},
		{"more than 100 distinct links", many.String(), "https://github.com/owner/repo/pull/1", "https://github.com/owner/repo/pull/101", "owner/repo", 101, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "pr-links.jsonl")
			require.NoError(t, os.WriteFile(path, []byte(tt.content), 0o600))
			results, _, err := ClaudeParseWithExclusions(t.Context(), path, "project", "local")
			require.NoError(t, err)
			require.Len(t, results, 1)
			links := results[0].Session.PRLinks
			require.Len(t, links, tt.count)
			assert.Equal(t, tt.firstURL, links[0].URL)
			assert.Equal(t, "owner/repo", links[0].Repository)
			assert.Equal(t, tt.firstNumber, links[0].Number)
			assert.Equal(t, tt.lastURL, links[tt.count-1].URL)
			assert.Equal(t, tt.lastRepository, links[tt.count-1].Repository)
			assert.Len(t, results[0].Messages, 2)
		})
	}
}

func TestClaudeIncrementalCollectsNewPRLinksWithoutFullParse(t *testing.T) {
	stored := map[string]struct{}{
		"https://github.com/owner/repo/pull/123": {},
	}
	record := func(n int, ts string) string {
		line := fmt.Sprintf(`{"type":"pr-link","prNumber":%d,"prUrl":"https://github.com/owner/repo/pull/%d","prRepository":"owner/repo"`, n, n)
		if ts != "" {
			line += `,"timestamp":"` + ts + `"`
		}
		return line + "}"
	}
	tests := []struct {
		name      string
		stored    map[string]struct{}
		appended  string
		wantLinks []string
	}{
		{
			name: "repeated link stays incremental with no new links", stored: stored,
			appended: record(123, "2026-10-05T03:40:00Z"),
		},
		{
			name: "new link stays incremental and returns the link", stored: stored,
			appended:  record(124, "2026-10-05T03:41:00Z"),
			wantLinks: []string{"https://github.com/owner/repo/pull/124"},
		},
		{
			name: "untimed repeat stays incremental with no new links", stored: stored,
			appended: record(123, ""),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, "project", "incremental.jsonl")
			testkit.WriteSourceFile(t, path, testkit.ClaudeTranscript("First question"))
			info, err := os.Stat(path)
			require.NoError(t, err)
			f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
			require.NoError(t, err)
			_, err = f.WriteString(tt.appended + "\n" +
				testjsonl.ClaudeUserJSON("Appended question", testkit.TimeEarlyS5) + "\n")
			require.NoError(t, err)
			require.NoError(t, f.Close())
			current, err := os.Stat(path)
			require.NoError(t, err)

			provider, ok := newTestProvider(parser.AgentClaude, parser.ProviderConfig{Roots: []string{root}})
			require.True(t, ok)
			source, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{RawSessionID: "incremental"})
			require.NoError(t, err)
			require.True(t, ok)
			outcome, status, err := provider.ParseIncremental(t.Context(), parser.IncrementalRequest{
				Source: source, Fingerprint: parser.SourceFingerprint{Key: path, Size: current.Size()},
				SessionID: "incremental", Offset: info.Size(), StartOrdinal: 2,
				StoredPRLinks: tt.stored,
			})
			require.NoError(t, err)
			assert.Equal(t, parser.IncrementalApplied, status)
			assert.False(t, outcome.ForceReplace)
			var gotURLs []string
			for _, l := range outcome.PRLinks {
				gotURLs = append(gotURLs, l.URL)
			}
			assert.Equal(t, tt.wantLinks, gotURLs)
		})
	}
}
