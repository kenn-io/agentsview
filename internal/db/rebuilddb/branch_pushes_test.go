package rebuilddb

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	gitlog "go.kenn.io/agentsview/internal/db/git"
)

func TestBranchPushRebuildKeepsOnlyMatchingEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, repo, branch, timestamp string
		wantLink                      bool
	}{
		{"same evidence", "example/project", "feature", coretest.TsZero, true},
		{"changed repository", "example/other", "feature", coretest.TsZero, false},
		{"changed branch", "example/project", "other", coretest.TsZero, false},
		{"changed call time", "example/project", "feature", coretest.TsHour1, false},
		{"no push report", "", "", coretest.TsZero, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := testDB(t)
			coretest.InsertSession(t, source.DB, "push-session", "project-a")
			coretest.InsertMessages(t, source.DB, coretest.CommitMessages("push-session", `{"command":"git push --porcelain"}`, "To https://github.com/example/project.git\n \tHEAD:refs/heads/feature\tabc1234..def5678")...)
			require.NoError(t, source.ResolveBranchPushes(t.Context(), func(context.Context, string, string, []time.Time) ([]gitlog.HeadBranchPR, error) {
				return []gitlog.HeadBranchPR{{URL: "https://github.com/example/project/pull/42", Repository: "example/project", Number: 42, CreatedAt: "2023-01-01T00:00:00Z"}}, nil
			}))
			oldLinks, err := source.SessionBranchPushPRLinks(t.Context(), "push-session")
			require.NoError(t, err)
			require.Len(t, oldLinks, 1)

			rebuilt := testDB(t)
			coretest.InsertSession(t, rebuilt.DB, "push-session", "project-a")
			output := ""
			if tc.repo != "" {
				output = fmt.Sprintf("To https://github.com/%s.git\n \tHEAD:refs/heads/%s\tabc1234..def5678", tc.repo, tc.branch)
			}
			messages := coretest.CommitMessages("push-session", `{"command":"git push --porcelain"}`, output)
			messages[2].Timestamp = tc.timestamp
			coretest.InsertMessages(t, rebuilt.DB, messages...)
			require.NoError(t, rebuilt.CopySessionMetadataFrom(t.Context(), source.Path()))
			links, err := rebuilt.SessionBranchPushPRLinks(t.Context(), "push-session")
			require.NoError(t, err)
			if tc.wantLink {
				assert.Equal(t, oldLinks, links)
			} else {
				assert.Empty(t, links)
			}
			var encoded string
			require.NoError(t, rebuilt.Reader().QueryRowContext(t.Context(), `SELECT pr_links FROM sessions WHERE id='push-session'`).Scan(&encoded))
			assert.Equal(t, links, db.DecodePRLinks(encoded))
		})
	}

	t.Run("failed attempt", func(t *testing.T) {
		source := testDB(t)
		rebuilt := testDB(t)
		for _, d := range []*Rebuild{source, rebuilt} {
			coretest.InsertSession(t, d.DB, "push-session", "project-a")
			coretest.InsertMessages(t, d.DB, coretest.CommitMessages("push-session", `{"command":"git push --porcelain"}`, "To https://github.com/example/project.git\n \tHEAD:refs/heads/feature\tabc1234..def5678")...)
		}
		failure := errors.New("refused")
		err := source.ResolveBranchPushes(t.Context(), func(context.Context, string, string, []time.Time) ([]gitlog.HeadBranchPR, error) { return nil, failure })
		require.ErrorIs(t, err, failure)
		var attempted, copied string
		require.NoError(t, source.Reader().QueryRowContext(t.Context(), `SELECT attempted_at FROM branch_pushes`).Scan(&attempted))
		require.NotEmpty(t, attempted)
		require.NoError(t, rebuilt.CopySessionMetadataFrom(t.Context(), source.Path()))
		require.NoError(t, rebuilt.Reader().QueryRowContext(t.Context(), `SELECT attempted_at FROM branch_pushes`).Scan(&copied))
		assert.Equal(t, attempted, copied)
	})
}

func TestBranchPushRebuildKeepsMappedCodexEvidence(t *testing.T) {
	t.Parallel()
	const oldID = "codex:33333333-3333-4333-8333-333333333333"
	const newID = "codex:11111111-1111-4111-8111-111111111111_22222222-2222-4222-8222-222222222222"
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	output := "To https://github.com/example/project.git\n \tHEAD:refs/heads/feature\tabc1234..def5678"
	source := testDB(t)
	coretest.InsertSession(t, source.DB, oldID, "project-a", func(s *db.Session) { s.Agent, s.FilePath = "codex", &path })
	coretest.InsertMessages(t, source.DB, coretest.CommitMessages(oldID, `{"command":"git push --porcelain"}`, output)...)
	require.NoError(t, source.ResolveBranchPushes(t.Context(), func(context.Context, string, string, []time.Time) ([]gitlog.HeadBranchPR, error) {
		return []gitlog.HeadBranchPR{{URL: "https://github.com/example/project/pull/42", Repository: "example/project", Number: 42, CreatedAt: "2023-01-01T00:00:00Z"}}, nil
	}))
	_, err := source.Writer().ExecContext(t.Context(), `INSERT INTO starred_sessions(session_id) VALUES(?)`, oldID)
	require.NoError(t, err)
	_, err = source.Writer().ExecContext(t.Context(), `DROP INDEX idx_tool_calls_skill; ALTER TABLE tool_calls DROP COLUMN skill_name`)
	require.NoError(t, err)
	needsRepair, err := db.NeedsSchemaRepair(t.Context(), source.RawReader())
	require.NoError(t, err)
	require.True(t, needsRepair)
	require.NoError(t, db.RepairLegacySchemaBeforeInit(t.Context(), source.Writer(), nil))

	rebuilt := testDB(t)
	coretest.InsertSession(t, rebuilt.DB, newID, "project-a", func(s *db.Session) { s.Agent, s.FilePath = "codex", &path })
	coretest.InsertMessages(t, rebuilt.DB, coretest.CommitMessages(newID, `{"command":"git push --porcelain"}`, output)...)
	require.NoError(t, rebuilt.CopySessionMetadataFrom(t.Context(), source.Path()))
	var stars int
	require.NoError(t, rebuilt.Reader().QueryRowContext(t.Context(), `SELECT count(*) FROM starred_sessions WHERE session_id=?`, newID).Scan(&stars))
	require.Equal(t, 1, stars, "the existing metadata mapping should recognize the session")
	links, err := rebuilt.SessionBranchPushPRLinks(t.Context(), newID)
	require.NoError(t, err)
	require.Len(t, links, 1)
	assert.Equal(t, 42, links[0].Number)
}

func TestBranchPushOrphanPreservesResolvedLinks(t *testing.T) {
	t.Parallel()
	source := testDB(t)
	coretest.InsertSession(t, source.DB, "orphan", "project-a")
	coretest.InsertMessages(t, source.DB, coretest.CommitMessages("orphan", `{"command":"git push --porcelain"}`, "To https://github.com/example/project.git\n \tHEAD:refs/heads/feature\tabc1234..def5678")...)
	require.NoError(t, source.ResolveBranchPushes(t.Context(), func(context.Context, string, string, []time.Time) ([]gitlog.HeadBranchPR, error) {
		return []gitlog.HeadBranchPR{{URL: "https://github.com/example/project/pull/42", Repository: "example/project", Number: 42, CreatedAt: "2023-01-01T00:00:00Z"}}, nil
	}))
	destination := testDB(t)
	_, err := destination.CopyOrphanedDataFrom(t.Context(), source.Path())
	require.NoError(t, err)
	links, err := destination.SessionBranchPushPRLinks(t.Context(), "orphan")
	require.NoError(t, err)
	require.Len(t, links, 1)
	assert.Equal(t, 42, links[0].Number)
}

func TestBranchPushCopyFromArchiveWithoutEvidence(t *testing.T) {
	for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentTranscripts, config.ArchiveContentUsage} {
		for _, trash := range []bool{false, true} {
			for _, reset := range []string{`DROP TABLE branch_pushes`, `DELETE FROM branch_pushes`} {
				t.Run(fmt.Sprintf("%s/trash=%t/%s", policy, trash, reset), func(t *testing.T) {
					source := testDB(t)
					coretest.InsertSession(t, source.DB, "orphan", "project-a")
					coretest.InsertMessages(t, source.DB, coretest.CommitMessages("orphan", `{"command":"git push --porcelain"}`, "To https://github.com/example/project.git\n \tHEAD:refs/heads/feature\tabc1234..def5678")...)
					if trash {
						require.NoError(t, source.SoftDeleteSession(t.Context(), "orphan"))
					}
					_, err := source.Writer().ExecContext(t.Context(), reset)
					require.NoError(t, err)
					destination := testDB(t)
					destination.SetArchiveContent(policy)
					if trash {
						_, err = destination.CopyTrashedDataFrom(t.Context(), source.Path())
					} else {
						_, err = destination.CopyOrphanedDataFrom(t.Context(), source.Path())
					}
					require.NoError(t, err)
					var count int
					require.NoError(t, destination.Reader().QueryRowContext(t.Context(), `SELECT count(*) FROM branch_pushes WHERE session_id='orphan'`).Scan(&count))
					if policy == config.ArchiveContentFull {
						assert.Equal(t, 1, count)
					} else {
						assert.Zero(t, count)
					}
				})
			}
		}
	}
}
