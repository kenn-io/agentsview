package db

import (
	"database/sql"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	gitlog "go.kenn.io/agentsview/internal/db/git"
)

const (
	testFullSHA1 = "abc1234567890123456789012345678901234567890123456789012345678901"
	testFullSHA2 = "def5678901234567890123456789012345678901234567890123456789012345"
	testFullSHA3 = "123abcd567890123456789012345678901234567890123456789012345678901"
	testFullSHA4 = "abc1234ff7890123456789012345678901234567890123456789012345678901"
)

func commitMessages(id, input, result string) []Message {
	var events []ToolResultEvent
	if result != "" {
		events = []ToolResultEvent{{Source: "tool_result", Content: result}}
	}
	return []Message{
		userMsg(id, 0, "Record the parser fix"),
		{SessionID: id, Ordinal: 1, Role: "user", IsSystem: true, Content: "system context"},
		{SessionID: id, Ordinal: 2, Role: "assistant", Timestamp: tsZero, HasToolUse: true, ToolCalls: []ToolCall{{SessionID: id, ToolName: "Bash", Category: "Bash", ToolUseID: "commit-call", InputJSON: input, ResultContent: result, ResultEvents: events}}},
	}
}

func TestCommitLinksTranscriptStdoutIgnored(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	insertSession(t, d, "s1", "project-a", func(s *Session) { s.Cwd = "/work/repo" })
	sha1Full := strings.Repeat("a", 40)
	insertMessages(t, d, commitMessages(
		"s1",
		`{"command":"git commit -m short && git commit -m full40 && git commit -m full64"}`,
		"[main abc1234] Short\n[main "+sha1Full+"] Full40\n[main "+testFullSHA1+"] Full64",
	)...)

	got, err := d.SessionCommitLinks(t.Context(), "s1")
	require.NoError(t, err)
	assert.Empty(t, got.Commits, "git commit stdout must not create commit links")
	var rowCount int
	require.NoError(t, d.getReader().QueryRowContext(t.Context(), `SELECT count(*) FROM commit_links`).Scan(&rowCount))
	assert.Zero(t, rowCount)
}

func TestCommitLinksAmbiguityAndValidation(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	insertSession(t, d, "s1", "project-a")
	insertSession(t, d, "s2", "project-a")

	// Non-full SHAs must be ignored by StoreTrailerCommitLinks.
	storedShort, err := d.StoreTrailerCommitLinks(t.Context(), "/work/repo", "", []gitlog.TrailerCommit{{
		SHA: "abc1234", Branch: "main", Subject: "Short", CommittedAt: tsZero, Sessions: []string{"claude:s1"},
	}})
	require.NoError(t, err)
	assert.Zero(t, storedShort)

	shaA := "abc1234000000000000000000000000000000000"
	shaB := "abc1234111111111111111111111111111111111"
	_, err = d.StoreTrailerCommitLinks(t.Context(), "/work/repo", "https://github.com/org/repo.git", []gitlog.TrailerCommit{
		{SHA: shaA, Branch: "main", Subject: "First", CommittedAt: tsZero, Sessions: []string{"claude:s1", "claude:s2"}},
	})
	require.NoError(t, err)

	for _, invalid := range [][]string{{}, {"short"}, {"ggggggg"}, make([]string, MaxCommitSHAs+1)} {
		for i := range invalid {
			if invalid[i] == "" {
				invalid[i] = "abc1234"
			}
		}
		_, err := d.CommitSessionLinks(t.Context(), invalid, "")
		require.ErrorIs(t, err, ErrInvalidCommitSHA)
	}

	// Same full SHA across two sessions stays unambiguous.
	shared, err := d.CommitSessionLinks(t.Context(), []string{"ABC1234", "deadbee"}, "")
	require.NoError(t, err)
	require.Len(t, shared.Commits, 2)
	require.Len(t, shared.Commits[0].Links, 2)
	assert.False(t, shared.Commits[0].Links[0].Ambiguous)
	assert.False(t, shared.Commits[0].Links[1].Ambiguous)
	assert.Empty(t, shared.Commits[1].Links)

	// Two distinct full SHAs sharing a prefix mark the prefix query ambiguous,
	// while an exact full-SHA query stays unambiguous.
	_, err = d.StoreTrailerCommitLinks(t.Context(), "/work/repo", "https://github.com/org/repo.git", []gitlog.TrailerCommit{
		{SHA: shaB, Branch: "main", Subject: "Second", CommittedAt: tsZero, Sessions: []string{"claude:s2"}},
	})
	require.NoError(t, err)

	clash, err := d.CommitSessionLinks(t.Context(), []string{"abc1234"}, "")
	require.NoError(t, err)
	require.Len(t, clash.Commits[0].Links, 3)
	for _, link := range clash.Commits[0].Links {
		assert.True(t, link.Ambiguous)
	}

	exact, err := d.CommitSessionLinks(t.Context(), []string{shaA}, "")
	require.NoError(t, err)
	require.Len(t, exact.Commits[0].Links, 2)
	for _, link := range exact.Commits[0].Links {
		assert.Equal(t, shaA, link.SHA)
		assert.False(t, link.Ambiguous)
	}
}

func TestCommitLinksLookupAndLifecycle(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	for _, id := range []string{"s1", "s2"} {
		insertSession(t, d, id, "project-a")
		insertMessages(t, d, Message{SessionID: id, Ordinal: 0, Role: "user", Content: "Fix the parser", Timestamp: "2026-01-01T00:00:00Z"})
	}
	_, err := d.StoreTrailerCommitLinks(t.Context(), "/work/repo", "https://github.com/org/repo.git", []gitlog.TrailerCommit{
		{SHA: testFullSHA1, Branch: "main", Subject: "Fix parser", CommittedAt: "2026-01-01T00:01:00Z", Sessions: []string{"claude:s1", "claude:s2"}},
	})
	require.NoError(t, err)

	// Soft-deleting marks Missing and omits Turn; restoring brings Turn back.
	require.NoError(t, d.SoftDeleteSession(t.Context(), "s1"))
	trashed, err := d.SessionCommitLinks(t.Context(), "s1")
	require.NoError(t, err)
	require.Len(t, trashed.Commits, 1)
	assert.True(t, trashed.Commits[0].Missing)
	assert.Nil(t, trashed.Commits[0].Turn)

	_, err = d.RestoreSession(t.Context(), "s1")
	require.NoError(t, err)
	restored, err := d.SessionCommitLinks(t.Context(), "s1")
	require.NoError(t, err)
	require.Len(t, restored.Commits, 1)
	assert.False(t, restored.Commits[0].Missing)
	require.NotNil(t, restored.Commits[0].Turn)
	assert.Equal(t, "Fix the parser", restored.Commits[0].Turn.Text)

	// Permanently deleting retains the trailer link with Missing=true and nil Turn.
	require.NoError(t, d.DeleteSession(t.Context(), "s1"))
	deleted, err := d.CommitSessionLinks(t.Context(), []string{testFullSHA1[:12]}, "")
	require.NoError(t, err)
	require.Len(t, deleted.Commits[0].Links, 2)
	assert.Equal(t, "s1", deleted.Commits[0].Links[0].SessionID)
	assert.True(t, deleted.Commits[0].Links[0].Missing)
	assert.Nil(t, deleted.Commits[0].Links[0].Turn)
	assert.Equal(t, "s2", deleted.Commits[0].Links[1].SessionID)
	assert.False(t, deleted.Commits[0].Links[1].Missing)
	assert.NotNil(t, deleted.Commits[0].Links[1].Turn)

	// Rewriting messages preserves independent trailer evidence.
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), "s2", []Message{userMsg("s2", 0, "Rewritten prompt")}))
	rewritten, err := d.SessionCommitLinks(t.Context(), "s2")
	require.NoError(t, err)
	require.Len(t, rewritten.Commits, 1)
	assert.Equal(t, testFullSHA1, rewritten.Commits[0].SHA)
}

func TestCommitLinksBackfill(t *testing.T) {
	t.Parallel()
	t.Run("reopen clears legacy commit_links and invalid trailers", func(t *testing.T) {
		archive := filepath.Join(t.TempDir(), "archive.db")
		d, err := Open(t.Context(), archive)
		require.NoError(t, err)
		insertSession(t, d, "legacy", "project-a")
		insertSession(t, d, "valid", "project-a")
		_, err = d.StoreTrailerCommitLinks(t.Context(), "/work/repo", "https://github.com/org/repo.git", []gitlog.TrailerCommit{
			{SHA: testFullSHA1, Branch: "main", Subject: "Valid trailer", CommittedAt: tsZero, Sessions: []string{"claude:valid"}},
		})
		require.NoError(t, err)
		_, err = d.getWriter().ExecContext(t.Context(), `
			INSERT INTO commit_links(session_id,sha,branch,subject,repository,message_ordinal,call_index,tool_use_id,committed_at,project)
			VALUES('legacy','abc1234','main','Legacy short','/work',2,0,'c1',?,'project-a');
			INSERT INTO commit_trailers(session_id,sha,branch,subject,repository,origin,committed_at,project)
			VALUES('claude:legacy','abc1234','main','Bad trailer','/work','',?,'project-a');
			UPDATE sessions SET local_modified_at=?;
			DELETE FROM stats WHERE key=?;
			PRAGMA user_version=169`, tsZero, tsZero, tsZero, commitLinksBackfillKey)
		require.NoError(t, err)
		require.NoError(t, d.Close())

		reopened, err := Open(t.Context(), archive)
		require.NoError(t, err)
		t.Cleanup(func() { _ = reopened.Close() })

		var legacyCount, badTrailerCount int
		require.NoError(t, reopened.getReader().QueryRowContext(t.Context(), `SELECT count(*) FROM commit_links`).Scan(&legacyCount))
		require.NoError(t, reopened.getReader().QueryRowContext(t.Context(), `SELECT count(*) FROM commit_trailers WHERE length(sha) NOT IN (40,64)`).Scan(&badTrailerCount))
		assert.Zero(t, legacyCount)
		assert.Zero(t, badTrailerCount)

		var legacyMod, validMod string
		require.NoError(t, reopened.getReader().QueryRowContext(t.Context(), `SELECT local_modified_at FROM sessions WHERE id='legacy'`).Scan(&legacyMod))
		require.NoError(t, reopened.getReader().QueryRowContext(t.Context(), `SELECT local_modified_at FROM sessions WHERE id='valid'`).Scan(&validMod))
		assert.NotEqual(t, tsZero, legacyMod, "cleared legacy rows must advance local_modified_at")
		assert.Equal(t, tsZero, validMod, "unchanged sessions must keep local_modified_at")

		validLinks, err := reopened.SessionCommitLinks(t.Context(), "valid")
		require.NoError(t, err)
		require.Len(t, validLinks.Commits, 1)
		assert.Equal(t, testFullSHA1, validLinks.Commits[0].SHA)

		var version int
		require.NoError(t, reopened.getReader().QueryRowContext(t.Context(), `PRAGMA user_version`).Scan(&version))
		assert.GreaterOrEqual(t, version&0xfffff, 170)
	})

	t.Run("preserves archive-only schema version below codex rebuild", func(t *testing.T) {
		archive := filepath.Join(t.TempDir(), "archive-only.db")
		d, err := Open(t.Context(), archive)
		require.NoError(t, err)
		oldVersion := codexThreadIdentityDataVersion - 1
		_, err = d.getWriter().ExecContext(t.Context(), `DELETE FROM stats WHERE key=?; PRAGMA user_version=`+strconv.Itoa((1<<20)+oldVersion), commitLinksBackfillKey)
		require.NoError(t, err)
		require.NoError(t, d.Close())

		reopened, err := Open(t.Context(), archive)
		require.NoError(t, err)
		t.Cleanup(func() { _ = reopened.Close() })
		var packed int
		require.NoError(t, reopened.getReader().QueryRowContext(t.Context(), `PRAGMA user_version`).Scan(&packed))
		assert.Equal(t, oldVersion, packed&0xfffff)
		assert.Equal(t, 1, packed>>20)
	})
}

func TestCommitLinksResyncAndPolicy(t *testing.T) {
	t.Parallel()
	source := testDB(t)
	insertSession(t, source, "s1", "project-a")
	_, err := source.StoreTrailerCommitLinks(t.Context(), "/work/repo", "https://github.com/org/repo.git", []gitlog.TrailerCommit{
		{SHA: testFullSHA1, Branch: "main", Subject: "Valid", CommittedAt: tsZero, Sessions: []string{"claude:s1"}},
	})
	require.NoError(t, err)
	// Seed a legacy short trailer directly to verify CopyCommitTrailersFrom filters it.
	_, err = source.getWriter().ExecContext(t.Context(), `INSERT INTO commit_trailers(session_id,sha,branch,subject,repository,origin,committed_at,project) VALUES('claude:s1','abc1234','main','Short','/work/repo','',?,'project-a')`, tsZero)
	require.NoError(t, err)

	rebuilt := testDB(t)
	insertSession(t, rebuilt, "s1", "project-a")
	require.NoError(t, rebuilt.CopyCommitTrailersFrom(t.Context(), source.Path()))
	var storedSHAs []string
	rows, err := rebuilt.getReader().QueryContext(t.Context(), `SELECT sha FROM commit_trailers ORDER BY sha`)
	require.NoError(t, err)
	defer rows.Close()
	for rows.Next() {
		var sha string
		require.NoError(t, rows.Scan(&sha))
		storedSHAs = append(storedSHAs, sha)
	}
	require.NoError(t, rows.Err())
	assert.Equal(t, []string{testFullSHA1}, storedSHAs)
	got, err := rebuilt.SessionCommitLinks(t.Context(), "s1")
	require.NoError(t, err)
	require.Len(t, got.Commits, 1)
	assert.Equal(t, testFullSHA1, got.Commits[0].SHA)
	assert.Equal(t, "github.com/org/repo", got.Commits[0].Origin)

	// Usage-only archives do not store commit trailers.
	usageOnly := testDB(t)
	usageOnly.SetArchiveContent(config.ArchiveContentUsage)
	insertSession(t, usageOnly, "s1", "project-a")
	n, err := usageOnly.StoreTrailerCommitLinks(t.Context(), "/work/repo", "https://github.com/org/repo.git", []gitlog.TrailerCommit{
		{SHA: testFullSHA1, Branch: "main", Subject: "Skipped", CommittedAt: tsZero, Sessions: []string{"claude:s1"}},
	})
	require.NoError(t, err)
	assert.Zero(t, n)
}

func TestCommitLinkMirrorRows(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	insertSession(t, d, "s1", "project-a")
	insertMessages(t, d, Message{SessionID: "s1", Ordinal: 0, Role: "user", Content: "![image](data:image/png;base64,AAEC)\n\nRecord the parser fix", Timestamp: "2026-01-01T00:00:00Z"})
	_, err := d.StoreTrailerCommitLinks(t.Context(), "/work/repo", "https://github.com/org/repo.git", []gitlog.TrailerCommit{
		{SHA: testFullSHA1, Branch: "main", Subject: "Fix parser", CommittedAt: "2026-01-01T00:01:00Z", Sessions: []string{"claude:s1"}},
	})
	require.NoError(t, err)
	require.NoError(t, d.SoftDeleteSession(t.Context(), "s1"))
	rows, err := d.SessionCommitLinkRows(t.Context(), "s1")
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.NotNil(t, rows[0].TurnOrdinal)
	assert.Equal(t, 0, *rows[0].TurnOrdinal)
	assert.Equal(t, "Record the parser fix", rows[0].TurnText)
	assert.Equal(t, "project-a", rows[0].Project)
	assert.Equal(t, "github.com/org/repo", rows[0].Origin)
	retained, err := d.RetainedCommitLinkRows(t.Context())
	require.NoError(t, err)
	assert.Empty(t, retained)
	snapshot, err := d.LoadSessionMirrorSnapshot(t.Context(), "s1")
	require.NoError(t, err)
	assert.Equal(t, rows, snapshot.CommitLinks)

	require.NoError(t, d.DeleteSession(t.Context(), "s1"))
	retained, err = d.RetainedCommitLinkRows(t.Context())
	require.NoError(t, err)
	require.Len(t, retained, 1)
	assert.Equal(t, testFullSHA1, retained[0].SHA)
	assert.Equal(t, "github.com/org/repo", retained[0].Origin)
	assert.Nil(t, retained[0].TurnOrdinal)
	assert.Empty(t, retained[0].TurnText)

	old := testDB(t)
	insertSession(t, old, "s1", "project-a")
	_, err = old.StoreTrailerCommitLinks(t.Context(), "/work/repo", "https://github.com/org/repo.git", []gitlog.TrailerCommit{
		{SHA: testFullSHA1, Branch: "main", Subject: "Fix parser", CommittedAt: "2026-01-01T00:01:00Z", Sessions: []string{"claude:s1"}},
	})
	require.NoError(t, err)
	session, err := old.GetSession(t.Context(), "s1")
	require.NoError(t, err)
	session.Project = "project-b"
	require.NoError(t, old.UpsertSession(t.Context(), *session))
	require.NoError(t, old.DeleteSession(t.Context(), "s1"))

	fresh := testDB(t)
	require.NoError(t, fresh.CopyExcludedSessionsFrom(t.Context(), old.Path()))
	require.NoError(t, fresh.CopyCommitTrailersFrom(t.Context(), old.Path()))
	retained, err = fresh.RetainedCommitLinkRows(t.Context())
	require.NoError(t, err)
	require.Len(t, retained, 1)
	assert.Equal(t, "project-b", retained[0].Project)
	assert.Equal(t, testFullSHA1, retained[0].SHA)
	assert.Equal(t, "github.com/org/repo", retained[0].Origin)
}

func TestTrailerCommitTurnRecency(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, authorTime, activityTime string
		wantOrdinal                    int
		wantTurn                       *CommitTurn
	}{
		{"agent commit", "2026-01-02T10:04:30Z", "2026-01-02T12:00:00Z", 1, &CommitTurn{Heuristic: true, Ordinal: 0, Text: "Fix the parser"}},
		{"five minutes", "2026-01-02T12:05:00Z", "2026-01-02T12:00:00Z", 3, &CommitTurn{Heuristic: true, Ordinal: 2, Text: "Push and open a pull request"}},
		{"five minutes rounded up", "2026-01-02T12:06:00Z", "2026-01-02T12:01:00Z", 3, &CommitTurn{Heuristic: true, Ordinal: 2, Text: "Push and open a pull request"}},
		{"over five minutes", "2026-01-02T12:05:01Z", "2026-01-02T12:00:00Z", -1, nil},
		{"before session", "2026-01-02T09:59:59Z", "2026-01-02T12:00:00Z", -1, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d := testDB(t)
			insertSession(t, d, "editor", "project-a")
			insertMessages(t, d,
				Message{SessionID: "editor", Ordinal: 0, Role: "user", Content: "Fix the parser", Timestamp: "2026-01-02T10:00:00Z"},
				Message{SessionID: "editor", Ordinal: 1, Role: "assistant", Content: "Fixed the parser", Timestamp: "2026-01-02T10:04:00Z"},
				Message{SessionID: "editor", Ordinal: 2, Role: "user", Content: "Push and open a pull request", Timestamp: "2026-01-02T11:59:00Z"},
				Message{SessionID: "editor", Ordinal: 3, Role: "assistant", Content: "Opened the pull request", Timestamp: tt.activityTime},
			)
			sha := strings.Repeat("a", 40)
			_, err := d.StoreTrailerCommitLinks(t.Context(), "repo", "", []gitlog.TrailerCommit{{SHA: sha, Sessions: []string{"claude:editor"}, CommittedAt: tt.authorTime}})
			require.NoError(t, err)
			session, err := d.SessionCommitLinks(t.Context(), "editor")
			require.NoError(t, err)
			require.Len(t, session.Commits, 1)
			commits, err := d.CommitSessionLinks(t.Context(), []string{sha}, "")
			require.NoError(t, err)
			require.Len(t, commits.Commits, 1)
			require.Len(t, commits.Commits[0].Links, 1)
			for _, link := range []CommitLink{session.Commits[0], commits.Commits[0].Links[0]} {
				assert.Equal(t, "trailer", link.Source)
				assert.Equal(t, tt.wantOrdinal, link.MessageOrdinal)
				assert.Equal(t, tt.wantTurn, link.Turn)
			}
		})
	}
}

func TestTrailerCommitUpsert(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name                       string
		branches, repositories     []string
		origins                    []string
		wantBranch, wantRepository string
		wantOrigin                 string
		unchangedAfter             int
	}{
		{name: "first branch", branches: []string{"", "feature", "main", ""}, repositories: []string{"repo", "repo", "repo", "repo"}, origins: []string{"", "", "", ""}, wantBranch: "feature", wantRepository: "repo", unchangedAfter: 2},
		{name: "first repository", branches: []string{"", "", "", ""}, repositories: []string{"/clone-a", "/clone-b", "/clone-a", "/clone-b"}, origins: []string{"", "", "", ""}, wantRepository: "/clone-a", unchangedAfter: 1},
		{name: "first origin", branches: []string{"main", "main", "main"}, repositories: []string{"repo", "repo", "repo"}, origins: []string{"", "https://github.com/org/first.git", "https://github.com/org/second.git"}, wantBranch: "main", wantRepository: "repo", wantOrigin: "github.com/org/first", unchangedAfter: 2},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d := testDB(t)
			insertSession(t, d, "editor", "project-a")
			c := gitlog.TrailerCommit{SHA: strings.Repeat("a", 40), Sessions: []string{"claude:editor"}, CommittedAt: tsZero}
			for i, repo := range tt.repositories {
				_, err := d.getWriter().ExecContext(t.Context(), `UPDATE sessions SET local_modified_at=? WHERE id='editor'`, tsZero)
				require.NoError(t, err)
				c.Branch = tt.branches[i]
				stored, err := d.StoreTrailerCommitLinks(t.Context(), repo, tt.origins[i], []gitlog.TrailerCommit{c})
				require.NoError(t, err)
				if i >= tt.unchangedAfter {
					assert.Zero(t, stored)
					links, err := d.SessionCommitLinks(t.Context(), "editor")
					require.NoError(t, err)
					require.Len(t, links.Commits, 1)
					assert.Equal(t, tt.wantBranch, links.Commits[0].Branch)
					assert.Equal(t, tt.wantRepository, links.Commits[0].Repository)
					assert.Equal(t, tt.wantOrigin, links.Commits[0].Origin)
					var modified string
					require.NoError(t, d.getReader().QueryRowContext(t.Context(), `SELECT local_modified_at FROM sessions WHERE id='editor'`).Scan(&modified))
					assert.Equal(t, tsZero, modified)
				} else {
					assert.Equal(t, 1, stored)
				}
			}
			stored, err := d.StoreTrailerCommitLinks(t.Context(), tt.wantRepository, tt.wantOrigin, nil)
			require.NoError(t, err)
			assert.Zero(t, stored)
			links, err := d.SessionCommitLinks(t.Context(), "editor")
			require.NoError(t, err)
			require.Len(t, links.Commits, 1)
			assert.Equal(t, c.SHA, links.Commits[0].SHA)
			assert.Equal(t, tt.wantBranch, links.Commits[0].Branch)
			assert.Equal(t, tt.wantRepository, links.Commits[0].Repository)
			assert.Equal(t, tt.wantOrigin, links.Commits[0].Origin)
		})
	}
}

func TestTrailerCommitProjectSurvivesPurge(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name       string
		storeAfter bool
	}{
		{name: "stored before purge"},
		{name: "stored after purge", storeAfter: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			const id = "editor"
			d := testDB(t)
			insertSession(t, d, id, "project-a")
			if tt.storeAfter {
				require.NoError(t, d.DeleteSession(t.Context(), id))
			} else {
				insertMessages(t, d, userMsg(id, 0, "Save the edit"))
			}
			_, err := d.StoreTrailerCommitLinks(t.Context(), "repo", "", []gitlog.TrailerCommit{{SHA: strings.Repeat("a", 40), Sessions: []string{"claude:editor"}, CommittedAt: tsZero}})
			require.NoError(t, err)
			if tt.storeAfter {
				links, err := d.SessionCommitLinks(t.Context(), id)
				require.NoError(t, err)
				assert.Empty(t, links.Commits)
				matches, err := d.CommitSessionLinks(t.Context(), []string{strings.Repeat("a", 40)}, "")
				require.NoError(t, err)
				require.Len(t, matches.Commits, 1)
				assert.Empty(t, matches.Commits[0].Links)
				rows, err := d.RetainedCommitLinkRows(t.Context())
				require.NoError(t, err)
				assert.Empty(t, rows, "a trailer without project evidence cannot be scoped for publication")
				return
			}
			rows, err := d.SessionCommitLinkRows(t.Context(), id)
			require.NoError(t, err)
			require.Len(t, rows, 1)
			snapshot, err := d.LoadSessionMirrorSnapshot(t.Context(), id)
			require.NoError(t, err)
			assert.Equal(t, rows, snapshot.CommitLinks)
			session, err := d.GetSession(t.Context(), id)
			require.NoError(t, err)
			session.Project = "project-b"
			require.NoError(t, d.UpsertSession(t.Context(), *session))
			require.NoError(t, d.DeleteSession(t.Context(), id))
			for _, archive := range []*DB{d, testDB(t)} {
				if archive != d {
					require.NoError(t, archive.CopyExcludedSessionsFrom(t.Context(), d.Path()))
					require.NoError(t, archive.CopyCommitTrailersFrom(t.Context(), d.Path()))
				}
				rows, err := archive.RetainedCommitLinkRows(t.Context())
				require.NoError(t, err)
				require.Len(t, rows, 1)
				assert.Equal(t, "project-b", rows[0].Project)
				assert.Equal(t, "trailer", rows[0].Source)
				assert.True(t, rows[0].Missing)
				assert.Nil(t, rows[0].TurnOrdinal)
				assert.Empty(t, rows[0].TurnText)
			}
		})
	}
}

func TestCommitLinksOriginNormalizationAndFiltering(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		raw     string
		want    string
		wantErr bool
	}{
		{raw: "", want: ""},
		{raw: "   ", want: ""},
		{raw: "https://github.com/Example/Repo.git", want: "github.com/Example/Repo"},
		{raw: "git@github.com:Example/Repo.git", want: "github.com/Example/Repo"},
		{raw: "ssh://git@github.com:22/Example/Repo", want: "github.com/Example/Repo"},
		{raw: "https://user:token@github.com/Example/Repo.git", want: "github.com/Example/Repo"},
		{raw: "github.com/Example/Repo", want: "github.com/Example/Repo"},
		{raw: "localhost/team/app", want: "localhost/team/app"},
		{raw: "https://git.example.com:8443/team/app.git", want: "git.example.com:8443/team/app"},
		{raw: "git.example.com:8443/team/app", want: "git.example.com:8443/team/app"},
		{raw: "ssh://git@git.example.com:8443/team/app.git", want: "git.example.com:8443/team/app"},
		{raw: "http://git.example.com:443/team/app.git", want: "git.example.com:443/team/app"},
		{raw: "git.example.com:443/team/app", want: "git.example.com:443/team/app"},
		{raw: "ssh://git@gitbox/team/app.git", want: "gitbox/team/app"},
		{raw: "gitbox/team/app", want: "gitbox/team/app"},
		{raw: "gitbox:8443/team/app", want: "gitbox:8443/team/app"},
		{raw: "https://[2001:db8::1]/team/app.git", want: "[2001:db8::1]/team/app"},
		{raw: "[2001:db8::1]/team/app", want: "[2001:db8::1]/team/app"},
		{raw: "https://[2001:db8::1]:8443/team/app.git", want: "[2001:db8::1]:8443/team/app"},
		{raw: "[2001:db8::1]:8443/team/app", want: "[2001:db8::1]:8443/team/app"},
		{raw: "https://github.com/team/app%23topic.git", want: "github.com/team/app#topic"},
		{raw: "github.com/team/app#topic", want: "github.com/team/app#topic"},
		{raw: "https://github.com/team/app%3Fv%3D1.git", want: "github.com/team/app?v=1"},
		{raw: "github.com/team/app?v=1", want: "github.com/team/app?v=1"},
		{raw: "https://github.com/team/my%20repo.git", want: "github.com/team/my repo"},
		{raw: "github.com/team/my repo", want: "github.com/team/my repo"},
		{raw: "https://github.com/org/@scope/pkg.git", want: "github.com/org/@scope/pkg"},
		{raw: "github.com/org/@scope/pkg", want: "github.com/org/@scope/pkg"},
		{raw: "https://github.com/team/repo.git.git", want: "github.com/team/repo.git"},
		{raw: "git@github.com:team/repo.git.git", want: "github.com/team/repo.git"},
		{raw: "github.com/team/repo.git", want: "github.com/team/repo.git"},
		{raw: "https://bücher.example/team/app.git", want: "bücher.example/team/app"},
		{raw: "bücher.example/team/app", want: "bücher.example/team/app"},
		{raw: "https://git.परीक्षा/team/app.git", want: "git.परीक्षा/team/app"},
		{raw: "git.परीक्षा/team/app", want: "git.परीक्षा/team/app"},
		{raw: "https://MÜNCHEN.example/team/app.git", want: "münchen.example/team/app"},
		{raw: "https://git_server/team/app.git", want: "git_server/team/app"},
		{raw: "/tmp/local-repo", wantErr: true},
		{raw: "./relative/path", wantErr: true},
		{raw: "../relative/path", wantErr: true},
		{raw: "~/repo", wantErr: true},
		{raw: "gitbox/../secret", wantErr: true},
		{raw: "git.example.com:8443/../secret", wantErr: true},
		{raw: "git.example.com:8443/", wantErr: true},
		{raw: `C:\work\repo`, wantErr: true},
		{raw: "C:/work/repo", wantErr: true},
		{raw: "file:///tmp/local-repo", wantErr: true},
		{raw: "not-a-remote", wantErr: true},
		{raw: "[2001:db8::1]", wantErr: true},
		{raw: "[bad]/team/app", wantErr: true},
	} {
		t.Run(tc.raw, func(t *testing.T) {
			got, err := NormalizeCommitOrigin(tc.raw)
			if tc.wantErr {
				require.ErrorIs(t, err, ErrInvalidCommitOrigin)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
			again, err := NormalizeCommitOrigin(got)
			require.NoError(t, err)
			assert.Equal(t, got, again, "NormalizeCommitOrigin must be idempotent")
		})
	}

	d := testDB(t)
	for _, item := range []struct{ id, project, repo, rawOrigin string }{
		{"repo-a", "project-a", "/work/a", "https://github.com/org/repo-a.git"},
		{"repo-b", "project-b", "/work/b", "https://git.example.com:8443/org/repo-b.git"},
		{"repo-single", "project-d", "/work/single", "ssh://git@gitbox/team/app.git"},
		{"repo-ipv6", "project-e", "/work/ipv6", "https://[2001:db8::1]/team/app.git"},
		{"repo-encoded", "project-f", "/work/encoded", "https://github.com/team/app%23topic.git"},
		{"repo-dotgit", "project-h", "/work/dotgit", "https://github.com/team/repo.git.git"},
		{"repo-idn", "project-j", "/work/idn", "https://git.परीक्षा/team/app.git"},
		{"no-origin", "project-c", "/work/none", ""},
	} {
		insertSession(t, d, item.id, item.project)
		origin := ""
		if item.rawOrigin != "" {
			var err error
			origin, err = NormalizeCommitOrigin(item.rawOrigin)
			require.NoError(t, err)
		}
		_, err := d.StoreTrailerCommitLinks(t.Context(), item.repo, origin, []gitlog.TrailerCommit{{
			SHA: testFullSHA1, Branch: "main", Subject: "Fix parser", CommittedAt: tsZero, Sessions: []string{"claude:" + item.id},
		}})
		require.NoError(t, err)
	}

	all, err := d.CommitSessionLinks(t.Context(), []string{testFullSHA1}, "")
	require.NoError(t, err)
	require.Len(t, all.Commits[0].Links, 8)

	for _, tc := range []struct {
		wantID     string
		wantOrigin string
		queries    []string
	}{
		{"repo-a", "github.com/org/repo-a", []string{"git@github.com:org/repo-a.git", "github.com/org/repo-a"}},
		{"repo-b", "git.example.com:8443/org/repo-b", []string{"https://git.example.com:8443/org/repo-b.git", "git.example.com:8443/org/repo-b"}},
		{"repo-single", "gitbox/team/app", []string{"ssh://git@gitbox/team/app.git", "gitbox/team/app"}},
		{"repo-ipv6", "[2001:db8::1]/team/app", []string{"https://[2001:db8::1]/team/app.git", "[2001:db8::1]/team/app"}},
		{"repo-encoded", "github.com/team/app#topic", []string{"https://github.com/team/app%23topic.git", "github.com/team/app#topic"}},
		{"repo-dotgit", "github.com/team/repo.git", []string{"https://github.com/team/repo.git.git", "git@github.com:team/repo.git.git", "github.com/team/repo.git"}},
		{"repo-idn", "git.परीक्षा/team/app", []string{"https://git.परीक्षा/team/app.git", "git.परीक्षा/team/app"}},
	} {
		for _, q := range tc.queries {
			got, err := d.CommitSessionLinks(t.Context(), []string{testFullSHA1}, q)
			require.NoError(t, err)
			require.Len(t, got.Commits[0].Links, 1, "origin query %q", q)
			assert.Equal(t, tc.wantID, got.Commits[0].Links[0].SessionID)
			assert.Equal(t, tc.wantOrigin, got.Commits[0].Links[0].Origin)
		}
	}

	_, err = d.CommitSessionLinks(t.Context(), []string{testFullSHA1}, "/local/only")
	require.ErrorIs(t, err, ErrInvalidCommitOrigin)
}

func TestCopyCommitTrailersFromUpgradedColumnOrder(t *testing.T) {
	t.Parallel()
	// Simulate an archive upgraded from main via ALTER TABLE ADD COLUMN origin,
	// where origin is appended after project rather than before committed_at.
	srcPath := filepath.Join(t.TempDir(), "upgraded.db")
	srcConn, err := sql.Open("sqlite3", srcPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = srcConn.Close() })
	_, err = srcConn.ExecContext(t.Context(), `CREATE TABLE commit_trailers (
		session_id TEXT NOT NULL,
		sha TEXT NOT NULL,
		branch TEXT NOT NULL DEFAULT '',
		subject TEXT NOT NULL DEFAULT '',
		repository TEXT NOT NULL DEFAULT '',
		committed_at TEXT NOT NULL DEFAULT '',
		project TEXT NOT NULL DEFAULT '',
		origin TEXT NOT NULL DEFAULT '',
		PRIMARY KEY (session_id, sha)
	)`)
	require.NoError(t, err)
	_, err = srcConn.ExecContext(t.Context(), `INSERT INTO commit_trailers (session_id,sha,branch,subject,repository,committed_at,project,origin) VALUES (?,?,?,?,?,?,?,?)`,
		"claude:editor", testFullSHA1, "main", "Editor fix", "/work/repo", tsZero, "project-a", "github.com/org/repo")
	require.NoError(t, err)
	require.NoError(t, srcConn.Close())

	dst := testDB(t)
	insertSession(t, dst, "editor", "project-a")
	require.NoError(t, dst.CopyCommitTrailersFrom(t.Context(), srcPath))

	got, err := dst.CommitSessionLinks(t.Context(), []string{testFullSHA1}, "github.com/org/repo")
	require.NoError(t, err)
	require.Len(t, got.Commits[0].Links, 1)
	link := got.Commits[0].Links[0]
	assert.Equal(t, "github.com/org/repo", link.Origin)
	assert.Equal(t, tsZero, link.CommittedAt)
}
