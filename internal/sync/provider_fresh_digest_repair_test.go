package sync

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
)

func TestCodebuffFreshDigestRepairState(t *testing.T) {
	for _, tc := range []struct {
		name       string
		labels     []string
		stale      string
		trashed    string
		noMetadata bool
		want       bool
	}{
		{name: "missing"},
		{name: "freebuff only", labels: []string{"freebuff"}, want: true},
		{name: "both labels", labels: []string{"codebuff", "freebuff"}, want: true},
		{name: "stale freebuff", labels: []string{"codebuff", "freebuff"}, stale: "freebuff"},
		{name: "stale without file metadata", labels: []string{"freebuff"}, stale: "freebuff", noMetadata: true},
		{name: "trashed stale freebuff", labels: []string{"codebuff", "freebuff"}, stale: "freebuff", trashed: "freebuff", want: true},
		{name: "trashed only", labels: []string{"freebuff"}, stale: "freebuff", trashed: "freebuff", want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			archive := openTestDB(t)
			engine := &Engine{db: archive}
			path := "/sessions/chat-messages.json"
			for _, label := range tc.labels {
				id := label + ":session"
				session := db.Session{ID: id, Agent: label, Project: "project", Machine: "local", FilePath: &path}
				if !tc.noMetadata {
					session.FileSize = new(int64(10))
					session.FileMtime = new(int64(10))
				}
				require.NoError(t, archive.UpsertSession(t.Context(), session))
				version := db.CurrentDataVersion()
				if label == tc.stale {
					version--
				}
				require.NoError(t, archive.SetSessionDataVersion(t.Context(), id, version))
				if label == tc.trashed {
					require.NoError(t, archive.SoftDeleteSession(t.Context(), id))
				}
			}
			require.Equal(t, tc.want, engine.providerFreshDigestSourceCurrentInDB(t.Context(), parser.AgentCodebuff, path))
		})
	}
}
