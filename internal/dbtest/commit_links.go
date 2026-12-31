package dbtest

import (
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/annotationdb"
	gitlog "go.kenn.io/agentsview/internal/db/git"
	"go.kenn.io/agentsview/internal/parser"
)

func SeedCommitLinks(t *testing.T, d *archivedb.DB) {
	t.Helper()
	for i, id := range []string{"commit-live", "commit-trash", "commit-delete", "commit-clash"} {
		sha := "abc1234567890123456789012345678901234567"
		if i == 3 {
			sha = "abc1234ff7890123456789012345678901234567"
		}
		seedCommitTranscript(t, d, id, sha)
	}
	SeedSession(t, d, "commit-trailer", "commit-project")
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), "commit-trailer", []db.Message{{SessionID: "commit-trailer", Ordinal: 0, Role: "user", Content: "Save the editor change", Timestamp: "2026-01-01T00:00:00Z"}}))
	_, err := d.StoreTrailerCommitLinks(t.Context(), "trailer-repo", "https://github.com/example/trailer-repo.git", []gitlog.TrailerCommit{{SHA: strings.Repeat("b", 40), Sessions: []string{"claude:commit-trailer"}, Subject: "Editor change", CommittedAt: "2026-01-01T00:01:00Z"}})
	require.NoError(t, err)
	require.NoError(t, d.SoftDeleteSession(t.Context(), "commit-trash"))
	SeedSession(t, d, "commit-order", "commit-project")
	_, err = d.StoreTrailerCommitLinks(t.Context(), "order-repo", "git@github.com:example/order-repo.git", []gitlog.TrailerCommit{
		{SHA: strings.Repeat("e", 40), Sessions: []string{"claude:commit-order"}, Subject: "First", CommittedAt: "2026-01-01T00:01:00Z"},
		{SHA: strings.Repeat("d", 40), Sessions: []string{"claude:commit-order"}, Subject: "Second", CommittedAt: "2026-01-01T00:02:00Z"},
	})
	require.NoError(t, err)
}

func AssertCommitLinkParity(t *testing.T, local *archivedb.DB, store annotationdb.CommitLinkReader) {
	t.Helper()
	queries := []string{"ABC1234567890123456789012345678901234567", "abc1234", "abc123456", "deadbee", strings.Repeat("b", 40), strings.Repeat("c", 40), strings.Repeat("a", 64)}
	want, err := local.CommitSessionLinks(t.Context(), queries, "")
	require.NoError(t, err)
	got, err := store.CommitSessionLinks(t.Context(), queries, "")
	require.NoError(t, err)
	assert.Equal(t, want, got)
	require.NotEmpty(t, got.Commits[0].Links)
	assert.Equal(t, "Save the change", got.Commits[0].Links[0].Subject)
	// Verify origin-scoped lookups match across backends.
	for _, origin := range []string{"github.com/example/trailer-repo", "https://github.com/example/order-repo.git", "github.com/example/other"} {
		wantOrigin, err := local.CommitSessionLinks(t.Context(), []string{strings.Repeat("b", 40), strings.Repeat("e", 40)}, origin)
		require.NoError(t, err)
		gotOrigin, err := store.CommitSessionLinks(t.Context(), []string{strings.Repeat("b", 40), strings.Repeat("e", 40)}, origin)
		require.NoError(t, err)
		assert.Equal(t, wantOrigin, gotOrigin, "origin=%s", origin)
	}
	for _, id := range []string{"commit-live", "commit-trash", "commit-delete", "commit-trailer", "commit-order", "unknown"} {
		want, err := local.SessionCommitLinks(t.Context(), id)
		require.NoError(t, err)
		got, err := store.SessionCommitLinks(t.Context(), id)
		require.NoError(t, err)
		assert.Equal(t, want, got)
		if id == "commit-order" {
			require.Len(t, want.Commits, 2)
			require.Len(t, got.Commits, 2)
			assert.Equal(t, "First", want.Commits[0].Subject)
			assert.Equal(t, "Second", want.Commits[1].Subject)
		}
		if id == "commit-live" {
			require.Len(t, got.Commits, 1)
			require.NotNil(t, got.Commits[0].Turn)
			assert.Equal(t, "Record the parser fix", got.Commits[0].Turn.Text)
		}
	}
	// Exercise the advertised batch limit with SHA-256 queries.
	batch := make([]string, 200)
	for i := range batch {
		batch[i] = strings.Repeat("a", 64)
	}
	result, err := store.CommitSessionLinks(t.Context(), batch, "")
	require.NoError(t, err)
	require.Len(t, result.Commits, 200)
	assert.Empty(t, result.Commits[199].Links)
}

// AssertRetainedCommitLinkScope checks that an archive can reproduce filtered
// retained links even when the replica has no previous project evidence.
func AssertRetainedCommitLinkScope(t *testing.T, local *archivedb.DB, reader func() annotationdb.CommitLinkReader, push func(projects, exclude []string)) {
	t.Helper()
	require.NoError(t, local.DeleteSession(t.Context(), "commit-delete"))
	for _, step := range []struct {
		name              string
		projects, exclude []string
		want              bool
	}{
		{name: "delete before first push", projects: []string{"commit-project"}, want: true},
		{name: "narrow scope", projects: []string{"other"}},
		{name: "widen scope", projects: []string{"commit-project"}, want: true},
		{name: "exclude project", exclude: []string{"commit-project"}},
		{name: "include after exclusion", exclude: []string{"other"}, want: true},
	} {
		t.Run(step.name, func(t *testing.T) {
			push(step.projects, step.exclude)
			AssertRetainedCommitLink(t, reader(), step.want)
		})
	}
	// Move after the last publication, then delete without another live push.
	session, err := local.GetSession(t.Context(), "commit-live")
	require.NoError(t, err)
	require.NotNil(t, session)
	session.Project = "other"
	require.NoError(t, local.UpsertSession(t.Context(), *session))
	require.NoError(t, local.DeleteSession(t.Context(), "commit-live"))
	push([]string{"commit-project"}, nil)
	links, err := reader().SessionCommitLinks(t.Context(), "commit-live")
	require.NoError(t, err)
	assert.Empty(t, links.Commits, "the old project must not retain the moved session")
	push([]string{"other"}, nil)
	links, err = reader().SessionCommitLinks(t.Context(), "commit-live")
	require.NoError(t, err)
	require.Len(t, links.Commits, 1)
	assert.True(t, links.Commits[0].Missing)
	assert.Equal(t, "Save the change", links.Commits[0].Subject)
}

// AssertTrailerIncrementalPush checks changes without rewriting the transcript.
func AssertTrailerIncrementalPush(t *testing.T, local *archivedb.DB, reader func() annotationdb.CommitLinkReader, push func()) {
	t.Helper()
	_, err := local.StoreTrailerCommitLinks(t.Context(), "trailer-repo", "https://github.com/example/trailer-repo.git", []gitlog.TrailerCommit{
		{SHA: strings.Repeat("c", 40), Sessions: []string{"claude:commit-trailer"}, Subject: "Amended editor change", CommittedAt: "2026-01-01T00:01:00Z"},
	})
	require.NoError(t, err)
	push()
	links, err := reader().SessionCommitLinks(t.Context(), "commit-trailer")
	require.NoError(t, err)
	require.Len(t, links.Commits, 2)
	assert.ElementsMatch(t, []string{strings.Repeat("b", 40), strings.Repeat("c", 40)}, []string{links.Commits[0].SHA, links.Commits[1].SHA})
	AssertCommitLinkParity(t, local, reader())
}

// AssertRetainedCommitLink checks the deleted fixture's visibility and evidence.
func AssertRetainedCommitLink(t *testing.T, reader annotationdb.CommitLinkReader, want bool) {
	t.Helper()
	links, err := reader.SessionCommitLinks(t.Context(), "commit-delete")
	require.NoError(t, err)
	if !want {
		assert.Empty(t, links.Commits)
		return
	}
	require.Len(t, links.Commits, 1)
	assert.Equal(t, "abc1234567890123456789012345678901234567", links.Commits[0].SHA)
	assert.True(t, links.Commits[0].Missing)
	assert.Nil(t, links.Commits[0].Turn)
}

func seedCommitTranscript(t *testing.T, d *archivedb.DB, id, sha string) {
	t.Helper()
	SeedSession(t, d, id, "commit-project")
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), id, []db.Message{
		{SessionID: id, Ordinal: 0, Role: "user", Content: "Record the parser fix", Timestamp: "2026-01-01T00:00:00Z"},
	}))
	trailerID := "claude:" + id
	if def, ok := parser.AgentByPrefix(id); ok && def.IDPrefix != "" {
		trailerID = id
	}
	_, err := d.StoreTrailerCommitLinks(t.Context(), "/work/commit-repo", "https://github.com/example/commit-repo.git", []gitlog.TrailerCommit{{
		SHA:         sha,
		Branch:      "main",
		Subject:     "Save the change",
		CommittedAt: "2026-01-01T00:01:00Z",
		Sessions:    []string{trailerID},
	}})
	require.NoError(t, err)
}

// SeedRetainedCommitLink creates trailer evidence for a deleted session.
func SeedRetainedCommitLink(t *testing.T, d *archivedb.DB, id, sha string) {
	t.Helper()
	seedCommitTranscript(t, d, id, sha)
	require.NoError(t, d.DeleteSession(t.Context(), id))
}

func RebuildCommitArchive(t *testing.T, source *archivedb.DB, policy config.ArchiveContent) *archivedb.DB {
	t.Helper()
	rebuilt := OpenTestDB(t)
	rebuilt.SetArchiveContent(policy)
	require.NoError(t, rebuilt.CopyArchiveIdentityFrom(t.Context(), source.Path()))
	require.NoError(t, rebuilt.CopySyncStateFrom(t.Context(), source.Path()))
	require.NoError(t, rebuilt.CopyExcludedSessionsFrom(t.Context(), source.Path()))
	require.NoError(t, rebuilt.CopyCommitTrailersFrom(t.Context(), source.Path()))
	_, err := rebuilt.CopyTrashedDataFrom(t.Context(), source.Path())
	require.NoError(t, err)
	_, err = rebuilt.CopyOrphanedDataFrom(t.Context(), source.Path())
	require.NoError(t, err)
	require.NoError(t, rebuilt.CopySessionMetadataFrom(t.Context(), source.Path()))
	return rebuilt
}

func AssertSharedCommitLinks(t *testing.T, reader annotationdb.CommitLinkReader, shared int, distinct ...string) {
	t.Helper()
	links, err := reader.SessionCommitLinks(t.Context(), "shared")
	require.NoError(t, err)
	require.Len(t, links.Commits, shared)
	matches, err := reader.CommitSessionLinks(t.Context(), []string{strings.Repeat("a", 40), strings.Repeat("c", 40), strings.Repeat("d", 40)}, "")
	require.NoError(t, err)
	require.Len(t, matches.Commits[0].Links, shared)
	links, err = reader.SessionCommitLinks(t.Context(), "distinct")
	require.NoError(t, err)
	var shas []string
	for _, link := range links.Commits {
		shas = append(shas, link.SHA)
	}
	assert.ElementsMatch(t, distinct, shas)
	for _, match := range matches.Commits[1:] {
		if slices.Contains(distinct, match.SHA) {
			require.Len(t, match.Links, 1)
			assert.Equal(t, "distinct", match.Links[0].SessionID)
		} else {
			assert.Empty(t, match.Links)
		}
	}
}
