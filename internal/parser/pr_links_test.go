package parser

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestNewPRLink(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		url        string
		repository string
		number     int
		want       PRLink
		wantOK     bool
	}{
		{
			name:       "github fields supplied",
			url:        "https://GitHub.com/owner/repo/pull/123/?tab=files#diff",
			repository: "owner/repo",
			number:     123,
			want: PRLink{
				URL: "https://github.com/owner/repo/pull/123", Host: "github.com",
				Repository: "owner/repo", Number: 123,
			},
			wantOK: true,
		},
		{
			name:       "explicit fields win over an unrecognized path",
			url:        "https://forge.example.com/r/9",
			repository: "team/repo",
			number:     9,
			want: PRLink{
				URL: "https://forge.example.com/r/9", Host: "forge.example.com",
				Repository: "team/repo", Number: 9,
			},
			wantOK: true,
		},
		{
			name: "pull repository segment", url: "https://gitlab.com/group/pull/repo/-/merge_requests/7",
			repository: "group/pull/repo", number: 7, wantOK: true,
			want: PRLink{URL: "https://gitlab.com/group/pull/repo/-/merge_requests/7", Host: "gitlab.com", Repository: "group/pull/repo", Number: 7},
		},
		{
			name: "pulls repository segment", url: "https://gitlab.com/group/pulls/repo/-/merge_requests/7",
			repository: "group/pulls/repo", number: 7, wantOK: true,
			want: PRLink{URL: "https://gitlab.com/group/pulls/repo/-/merge_requests/7", Host: "gitlab.com", Repository: "group/pulls/repo", Number: 7},
		},
		{name: "missing repository", url: "https://github.com/owner/repo/pull/1", number: 1},
		{name: "conflicting repository", url: "https://github.com/owner/repo/pull/1", repository: "other/repo", number: 1},
		{name: "conflicting number", url: "https://github.com/owner/repo/pull/1", repository: "owner/repo", number: 2},
		{name: "conflicting merge request", url: "https://gitlab.com/group/team/repo/-/merge_requests/1", repository: "group/team/repo", number: 2},
		{name: "missing number", url: "https://github.com/owner/repo/pull/1", repository: "owner/repo"},
		{name: "missing url", repository: "owner/repo", number: 1},
		{name: "non-web scheme", url: "file:///owner/repo/pull/1", repository: "owner/repo", number: 1},
		{name: "credentials in url", url: "https://user:secret@example.org/owner/repo/pull/1", repository: "owner/repo", number: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, ok := NewPRLink(
				tt.url, tt.repository, tt.number,
			)
			require.Equal(t, tt.wantOK, ok)
			if !tt.wantOK {
				return
			}
			assert.Equal(t, tt.want, got)
		})
	}
}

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
	many.WriteString(claudeProviderFixture("Open pull requests"))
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
			results, _, err := claudeParseWithExclusions(t.Context(), path, "project", "local")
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

func TestClaudeIncrementalEscalatesOnlyForPRLinkChanges(t *testing.T) {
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
		name       string
		stored     map[string]struct{}
		appended   string
		wantStatus IncrementalStatus
	}{
		{
			name: "repeated link stays incremental", stored: stored,
			appended: record(123, "2026-10-05T03:40:00Z"), wantStatus: IncrementalApplied,
		},
		{
			name: "new link needs full parse", stored: stored,
			appended: record(124, "2026-10-05T03:41:00Z"), wantStatus: IncrementalNeedsFullParse,
		},
		{
			name: "untimed repeat stays incremental", stored: stored,
			appended: record(123, ""), wantStatus: IncrementalApplied,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, "project", "incremental.jsonl")
			testkit.WriteSourceFile(t, path, claudeProviderFixture("First question"))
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

			provider, ok := newTestProvider(AgentClaude, ProviderConfig{Roots: []string{root}})
			require.True(t, ok)
			source, ok, err := provider.FindSource(t.Context(), FindSourceRequest{RawSessionID: "incremental"})
			require.NoError(t, err)
			require.True(t, ok)
			outcome, status, err := provider.ParseIncremental(t.Context(), IncrementalRequest{
				Source: source, Fingerprint: SourceFingerprint{Key: path, Size: current.Size()},
				SessionID: "incremental", Offset: info.Size(), StartOrdinal: 2,
				StoredPRLinks: tt.stored,
			})
			require.NoError(t, err)
			assert.Equal(t, tt.wantStatus, status)
			if tt.wantStatus == IncrementalNeedsFullParse {
				assert.True(t, outcome.ForceReplace)
				assert.Equal(t, "new PR link", outcome.FullParseReason)
			}
		})
	}
}

func TestPromptPRLinks(t *testing.T) {
	for _, tt := range []struct {
		text string
		want []string
	}{
		{"HTTPS://GITHUB.com/o/r/pull/1", []string{"https://github.com/o/r/pull/1"}},
		{"https://GITHUB.com/o/r/%70ull/1?x=1 https://github.com/o/r/pull/1", []string{"https://github.com/o/r/pull/1"}},
		{"https://github.com/owner/repo/pull/123\u00a0review", []string{"https://github.com/owner/repo/pull/123"}},
		{"https://github.com/owner/repo/pull/123/files", []string{"https://github.com/owner/repo/pull/123"}},
		{"https://github.com/o/r/pull/42.diff", []string{"https://github.com/o/r/pull/42"}},
		{"https://GITHUB.com/o/r/pull/42.patch?x=1,https://github.com/o/r/pull/43", []string{"https://github.com/o/r/pull/42", "https://github.com/o/r/pull/43"}},
		{"https://github.com/o/r/pull/42.patch https://github.com/o/r/pull/42.diff https://github.com/o/r/pull/42", []string{"https://github.com/o/r/pull/42"}},
		{"https://github.com/o/r/pull/42.diff.patch", nil},
		{"https://github.com/o/r/pull/42.patch/files", nil},
		{"https://github.com/o/r/pull/42.patchx", nil},
		{"https://github.com/o/r/pulls/42.diff", nil},
		{"https://forge.example/o/r/pull/42.patch", nil},
		{"[https://github.com/owner/repo/pull/123]", []string{"https://github.com/owner/repo/pull/123"}},
		{"`https://github.com/owner/repo/pull/123`", []string{"https://github.com/owner/repo/pull/123"}},
		{"**https://github.com/owner/repo/pull/123**", []string{"https://github.com/owner/repo/pull/123"}},
		{"https://github.com/owner/repo/pull/1。", []string{"https://github.com/owner/repo/pull/1"}},
		{"https://gitlab.com/group/team/pull/1/repo/-/merge_requests/9/files", []string{"https://gitlab.com/group/team/pull/1/repo/-/merge_requests/9"}},
		{"https://github.com/group/team/pulls/1/repo/pull/9/files", []string{"https://github.com/group/team/pulls/1"}},
		{"https://github.com/o/r/blob/main/docs/pull/123", nil},
		{"https://github.com/o/r/tree/feature/pull/5", nil},
		{"https://github.com/o/pull/5", nil},
		{"https://gitlab.com/g/r/-/blob/main/-/merge_requests/5", nil},
		{"https://gitlab.com/g/-/merge_requests/5", nil},
		{"https://GITHUB.com/owner/repo/pull/123#issuecomment", []string{"https://github.com/owner/repo/pull/123"}},
		{"(https://github.example.com/owner/repo/pulls/12).", []string{"https://github.example.com/owner/repo/pulls/12"}},
		{"https://gitlab.com/group/subgroup/repo/-/merge_requests/9?x=y", []string{"https://gitlab.com/group/subgroup/repo/-/merge_requests/9"}},
		{"https://github.com/owner/repo/pull/12-", nil},
		{"https://github.com/owner/repo/pull/12a", nil},
		{"https://github.com/owner/repo/issues/12", nil},
		{"https://github.com/o/r/pull/1?tab=files,https://github.com/o/r/pull/2", []string{"https://github.com/o/r/pull/1", "https://github.com/o/r/pull/2"}},
		{"https://example.org/?url=https://github.com/o/r/pull/2 https://example.org/?url=foo,https://github.com/o/r/pull/2", nil},
		{"https://github.com/o/r/pull/1,https://github.com/o/r/pull/2", []string{"https://github.com/o/r/pull/1", "https://github.com/o/r/pull/2"}},
		{"https://github.com/o/r/pull/1|https://github.com/o/r/pull/2", []string{"https://github.com/o/r/pull/1", "https://github.com/o/r/pull/2"}},
		{"https://github.com/o/r/pull/1https://github.com/o/r/pull/2", []string{"https://github.com/o/r/pull/1", "https://github.com/o/r/pull/2"}},
		{"https://github.com/o/r/pull/1\u2003https://github.com/o/r/pull/2", []string{"https://github.com/o/r/pull/1", "https://github.com/o/r/pull/2"}},
		{"https://r.example/?u=https://evil.example/a/b/pull/1", nil},
		{"https://r.example/#https://evil.example/a/b/pull/1", nil},
		{"https://r.example/go/https://evil.example/a/b/pull/1", nil},
		{"https://r.example/?u=https://evil.example/a/b/pull/1 https://github.com/o/r/pull/2", []string{"https://github.com/o/r/pull/2"}},
		{"https://github.com/o/r/pull/1?u=https://evil.example/a/b/pull/2", []string{"https://github.com/o/r/pull/1"}},
		{"plain text with no scheme at all", nil},
		{"ftp://example.com/owner/repo/pull/1 and custom://host/o/r/pull/2", nil},
		{"HTTPS://github.com/owner/repo/pull/42", []string{"https://github.com/owner/repo/pull/42"}},
	} {
		t.Run(tt.text, func(t *testing.T) {
			links, err := PromptPRLinksContext(t.Context(), tt.text)
			require.NoError(t, err)
			var urls []string
			for _, link := range links {
				urls = append(urls, link.URL)
			}
			assert.Equal(t, tt.want, urls)
		})
	}
}

func TestCombinePRLinksDeduplicatesIdentity(t *testing.T) {
	t.Parallel()
	first, ok := NewPRLink("https://github.com/Owner/Repo/pull/007", "Owner/Repo", 7)
	require.True(t, ok)
	duplicate, ok := NewPRLink("http://GITHUB.COM/owner/repo/pull/7", "owner/repo", 7)
	require.True(t, ok)
	otherHost := PRLink{URL: "https://forge.example/owner/repo/pull/7", Host: "forge.example", Repository: "owner/repo", Number: 7}
	otherRepo := PRLink{URL: "https://github.com/owner/other/pull/7", Host: "github.com", Repository: "owner/other", Number: 7}
	otherNumber := PRLink{URL: "https://github.com/owner/repo/pull/8", Host: "github.com", Repository: "owner/repo", Number: 8}
	assert.Equal(t, []PRLink{first, otherHost, otherRepo, otherNumber}, CombinePRLinks([]PRLink{first}, []PRLink{duplicate, otherHost, otherRepo, otherNumber}))
}

func TestPromptPRLinksLongTokenAndCancellation(t *testing.T) {
	t.Parallel()
	padded := strings.Repeat("word ", 5000) + "https://github.com/owner/repo/pull/99" + strings.Repeat(" tail", 5000)
	paddedLinks, err := PromptPRLinksContext(t.Context(), padded)
	require.NoError(t, err)
	require.Len(t, paddedLinks, 1)
	assert.Equal(t, "https://github.com/owner/repo/pull/99", paddedLinks[0].URL)

	text := strings.Repeat("https://", 100000) + " https://github.com/o/r/pull/1"
	links, err := PromptPRLinksContext(t.Context(), text)
	require.NoError(t, err)
	require.Len(t, links, 1)
	assert.Equal(t, "https://github.com/o/r/pull/1", links[0].URL)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = PromptPRLinksContext(ctx, text)
	require.ErrorIs(t, err, context.Canceled)
}
