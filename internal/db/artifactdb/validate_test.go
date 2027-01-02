package artifactdb

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

// TestSelfParentNeverPersists pins the contract at every session write
// boundary: a parser or imported artifact that names the session as its own
// parent stores a NULL parent, so the row stays a hierarchy root instead of
// disappearing under itself.
func TestSelfParentNeverPersists(t *testing.T) {
	const origin = "peer-a1b2c3"
	selfParented := func(id string) db.Session {
		return db.Session{
			ID: id, Project: "p", Machine: origin, Agent: "claude",
			ParentSessionID: coretest.Ptr(id), RelationshipType: "subagent",
		}
	}
	for _, tc := range []struct {
		name  string
		write func(t *testing.T, d *Artifact) string
	}{
		{
			name: "UpsertSession",
			write: func(t *testing.T, d *Artifact) string {
				t.Helper()

				require.NoError(t, d.UpsertSession(t.Context(), selfParented("upsert-self")))
				return "upsert-self"
			},
		},
		{
			name: "WriteSessionBatch",
			write: func(t *testing.T, d *Artifact) string {
				t.Helper()

				_, err := d.WriteSessionBatch([]db.SessionBatchWrite{{
					Session:  selfParented("batch-self"),
					Messages: []db.Message{coretest.SpawnEdgeTo("batch-self", "batch-self", "self")},
				}})
				require.NoError(t, err)
				return "batch-self"
			},
		},
		{
			name: "ApplyArtifactImportedSession",
			write: func(t *testing.T, d *Artifact) string {
				t.Helper()

				gid := origin + "~import-self"
				result, err := d.ApplyArtifactImportedSession(
					t.Context(),
					ArtifactImportedSession{
						Origin: origin, GID: gid,
						ManifestHash:      strings.Repeat("b", 64),
						ImportedSessionID: gid,
					},
					db.SessionBatchWrite{
						Session:         selfParented(gid),
						Messages:        []db.Message{coretest.SpawnEdgeTo(gid, gid, "self")},
						ReplaceMessages: true,
					},
				)
				require.NoError(t, err)
				require.True(t, result.Written)
				return gid
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := testDB(t)
			id := tc.write(t, d)
			s, err := d.GetSession(t.Context(), id)
			require.NoError(t, err)
			require.NotNil(t, s)
			assert.Nil(t, s.ParentSessionID)
			assert.Equal(t, "subagent", s.RelationshipType)
		})
	}
}
