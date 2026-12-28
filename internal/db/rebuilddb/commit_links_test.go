package rebuilddb

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	"go.kenn.io/agentsview/internal/db/annotationdb"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	gitlog "go.kenn.io/agentsview/internal/db/git"
)

func TestCommitLinksResyncAndPolicy(t *testing.T) {
	t.Parallel()
	source := testDB(t)
	coretest.InsertSession(t, source.DB, "s1", "project-a")
	_, err := annotationdb.New(source.DB).StoreTrailerCommitLinks(t.Context(), "/work/repo", "https://github.com/org/repo.git", []gitlog.TrailerCommit{
		{SHA: coretest.TestFullSHA1, Branch: "main", Subject: "Valid", CommittedAt: coretest.TsZero, Sessions: []string{"claude:s1"}},
	})
	require.NoError(t, err)
	// Seed a legacy short trailer directly to verify CopyCommitTrailersFrom filters it.
	_, err = source.Writer().ExecContext(t.Context(), `INSERT INTO commit_trailers(session_id,sha,branch,subject,repository,origin,committed_at,project) VALUES('claude:s1','abc1234','main','Short','/work/repo','',?,'project-a')`, coretest.TsZero)
	require.NoError(t, err)

	rebuilt := testDB(t)
	coretest.InsertSession(t, rebuilt.DB, "s1", "project-a")
	require.NoError(t, rebuilt.CopyCommitTrailersFrom(t.Context(), source.Path()))
	var storedSHAs []string
	rows, err := rebuilt.Reader().QueryContext(t.Context(), `SELECT sha FROM commit_trailers ORDER BY sha`)
	require.NoError(t, err)
	defer rows.Close()
	for rows.Next() {
		var sha string
		require.NoError(t, rows.Scan(&sha))
		storedSHAs = append(storedSHAs, sha)
	}
	require.NoError(t, rows.Err())
	assert.Equal(t, []string{coretest.TestFullSHA1}, storedSHAs)
	got, err := annotationdb.New(rebuilt.DB).SessionCommitLinks(t.Context(), "s1")
	require.NoError(t, err)
	require.Len(t, got.Commits, 1)
	assert.Equal(t, coretest.TestFullSHA1, got.Commits[0].SHA)
	assert.Equal(t, "github.com/org/repo", got.Commits[0].Origin)

	// Usage-only archives do not store commit trailers.
	usageOnly := testDB(t)
	usageOnly.SetArchiveContent(config.ArchiveContentUsage)
	coretest.InsertSession(t, usageOnly.DB, "s1", "project-a")
	n, err := annotationdb.New(usageOnly.DB).StoreTrailerCommitLinks(t.Context(), "/work/repo", "https://github.com/org/repo.git", []gitlog.TrailerCommit{
		{SHA: coretest.TestFullSHA1, Branch: "main", Subject: "Skipped", CommittedAt: coretest.TsZero, Sessions: []string{"claude:s1"}},
	})
	require.NoError(t, err)
	assert.Zero(t, n)
}

func TestCommitLinkMirrorRows(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "s1", "project-a")
	coretest.InsertMessages(t, d.DB, db.Message{SessionID: "s1", Ordinal: 0, Role: "user", Content: "![image](data:image/png;base64,AAEC)\n\nRecord the parser fix", Timestamp: "2026-01-01T00:00:00Z"})
	_, err := annotationdb.New(d.DB).StoreTrailerCommitLinks(t.Context(), "/work/repo", "https://github.com/org/repo.git", []gitlog.TrailerCommit{
		{SHA: coretest.TestFullSHA1, Branch: "main", Subject: "Fix parser", CommittedAt: "2026-01-01T00:01:00Z", Sessions: []string{"claude:s1"}},
	})
	require.NoError(t, err)
	require.NoError(t, d.SoftDeleteSession(t.Context(), "s1"))
	rows, err := annotationdb.New(d.DB).SessionCommitLinkRows(t.Context(), "s1")
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.NotNil(t, rows[0].TurnOrdinal)
	assert.Equal(t, 0, *rows[0].TurnOrdinal)
	assert.Equal(t, "Record the parser fix", rows[0].TurnText)
	assert.Equal(t, "project-a", rows[0].Project)
	assert.Equal(t, "github.com/org/repo", rows[0].Origin)
	retained, err := annotationdb.New(d.DB).RetainedCommitLinkRows(t.Context())
	require.NoError(t, err)
	assert.Empty(t, retained)
	snapshot, err := d.LoadSessionMirrorSnapshot(t.Context(), "s1")
	require.NoError(t, err)
	assert.Equal(t, rows, snapshot.CommitLinks)

	require.NoError(t, d.DeleteSession(t.Context(), "s1"))
	retained, err = annotationdb.New(d.DB).RetainedCommitLinkRows(t.Context())
	require.NoError(t, err)
	require.Len(t, retained, 1)
	assert.Equal(t, coretest.TestFullSHA1, retained[0].SHA)
	assert.Equal(t, "github.com/org/repo", retained[0].Origin)
	assert.Nil(t, retained[0].TurnOrdinal)
	assert.Empty(t, retained[0].TurnText)

	old := testDB(t)
	coretest.InsertSession(t, old.DB, "s1", "project-a")
	_, err = annotationdb.New(old.DB).StoreTrailerCommitLinks(t.Context(), "/work/repo", "https://github.com/org/repo.git", []gitlog.TrailerCommit{
		{SHA: coretest.TestFullSHA1, Branch: "main", Subject: "Fix parser", CommittedAt: "2026-01-01T00:01:00Z", Sessions: []string{"claude:s1"}},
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
	retained, err = annotationdb.New(fresh.DB).RetainedCommitLinkRows(t.Context())
	require.NoError(t, err)
	require.Len(t, retained, 1)
	assert.Equal(t, "project-b", retained[0].Project)
	assert.Equal(t, coretest.TestFullSHA1, retained[0].SHA)
	assert.Equal(t, "github.com/org/repo", retained[0].Origin)
}

func TestTrailerCommitProjectSurvivesPurge(t *testing.T) {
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
			coretest.InsertSession(t, d.DB, id, "project-a")
			if tt.storeAfter {
				require.NoError(t, d.DeleteSession(t.Context(), id))
			} else {
				coretest.InsertMessages(t, d.DB, coretest.UserMsg(id, 0, "Save the edit"))
			}
			_, err := annotationdb.New(d.DB).StoreTrailerCommitLinks(t.Context(), "repo", "", []gitlog.TrailerCommit{{SHA: strings.Repeat("a", 40), Sessions: []string{"claude:editor"}, CommittedAt: coretest.TsZero}})
			require.NoError(t, err)
			if tt.storeAfter {
				links, err := annotationdb.New(d.DB).SessionCommitLinks(t.Context(), id)
				require.NoError(t, err)
				assert.Empty(t, links.Commits)
				matches, err := annotationdb.New(d.DB).CommitSessionLinks(t.Context(), []string{strings.Repeat("a", 40)}, "")
				require.NoError(t, err)
				require.Len(t, matches.Commits, 1)
				assert.Empty(t, matches.Commits[0].Links)
				rows, err := annotationdb.New(d.DB).RetainedCommitLinkRows(t.Context())
				require.NoError(t, err)
				assert.Empty(t, rows, "a trailer without project evidence cannot be scoped for publication")
				return
			}
			rows, err := annotationdb.New(d.DB).SessionCommitLinkRows(t.Context(), id)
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
			for _, archive := range []*Rebuild{d, testDB(t)} {
				if archive != d {
					require.NoError(t, archive.CopyExcludedSessionsFrom(t.Context(), d.Path()))
					require.NoError(t, archive.CopyCommitTrailersFrom(t.Context(), d.Path()))
				}
				rows, err := annotationdb.New(archive.DB).RetainedCommitLinkRows(t.Context())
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
		"claude:editor", coretest.TestFullSHA1, "main", "Editor fix", "/work/repo", coretest.TsZero, "project-a", "github.com/org/repo")
	require.NoError(t, err)
	require.NoError(t, srcConn.Close())

	dst := testDB(t)
	coretest.InsertSession(t, dst.DB, "editor", "project-a")
	require.NoError(t, dst.CopyCommitTrailersFrom(t.Context(), srcPath))

	got, err := annotationdb.New(dst.DB).CommitSessionLinks(t.Context(), []string{coretest.TestFullSHA1}, "github.com/org/repo")
	require.NoError(t, err)
	require.Len(t, got.Commits[0].Links, 1)
	link := got.Commits[0].Links[0]
	assert.Equal(t, "github.com/org/repo", link.Origin)
	assert.Equal(t, coretest.TsZero, link.CommittedAt)
}
