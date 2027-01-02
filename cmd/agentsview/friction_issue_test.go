package main

import (
	"encoding/json/v2"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/db/frictiondb"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/friction"
	"go.kenn.io/agentsview/internal/friction/review"
	"go.kenn.io/agentsview/internal/kata"
	"go.kenn.io/agentsview/internal/kata/katatest"
	"go.kenn.io/agentsview/internal/server"
)

var fileableCorrection = friction.Signal{
	Kind: friction.KindCorrection, SubjectID: "claude:s1", SubjectKind: friction.SubjectSession,
	Detector: "correction.coding", Text: "no, use the other flag", Ordinal: new(4),
}

// seedFileableDigest stores a digest holding one correction and its pattern.
func seedFileableDigest(t *testing.T, d *archivedb.DB) string {
	t.Helper()
	const date = "2026-09-14"
	dbtest.SeedSession(t, d, fileableCorrection.SubjectID, "proj")
	snap := review.Snapshot{
		Date: date, Signals: []friction.Signal{fileableCorrection}, SessionsScanned: 1,
		Timezone: "UTC", RulesVersion: friction.RulesVersion,
	}
	snapJSON, err := review.EncodeSnapshot(snap)
	require.NoError(t, err)
	sig := fileableCorrection
	_, err = d.Writer().Exec(t.Context(), `
		INSERT INTO friction_findings (session_id, kind, detector, message_ordinal, tool_name, label, text, evidence, title, fingerprint, seq, rules_version)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, ?)`,
		sig.SubjectID, string(sig.Kind), sig.Detector, sig.Ordinal, sig.ToolName, sig.Label, sig.Text, sig.Evidence, sig.Title(), sig.Fingerprint(), friction.RulesVersion)
	require.NoError(t, err)
	_, err = d.Writer().Exec(t.Context(),
		`UPDATE sessions SET friction_count = 1, friction_rules_version = ? WHERE id = ?`,
		friction.RulesVersion, sig.SubjectID)
	require.NoError(t, err)
	require.NoError(t, d.SaveFrictionDigest(t.Context(), frictiondb.FrictionDigest{
		Date: date, Timezone: "UTC", RulesVersion: friction.RulesVersion,
		BuiltAt: time.Date(2026, 9, 15, 1, 0, 0, 0, time.UTC), Revision: 1, SessionsScanned: 1,
		SnapshotJSON: snapJSON, SummaryJSON: friction.RenderSummaryJSON(snap.DigestSnapshot),
		Markdown: friction.RenderMarkdown(snap.DigestSnapshot), MarkdownSHA256: "s", RunID: "r",
	}, nil, []frictiondb.FrictionPatternUpdate{{
		Fingerprint: sig.Fingerprint(), Kind: string(sig.Kind), Title: sig.Title(),
		Date: date, SubjectID: sig.SubjectID, Ordinal: sig.Ordinal, Occurrences: 1,
	}}))
	return sig.Fingerprint()
}

func TestFrictionFileLinkUnlinkThroughDaemon(t *testing.T) {
	dataDir := clitest.DataDir(t)
	t.Setenv("AGENTSVIEW_NO_DAEMON", "1")
	d := dbtest.OpenTestDBAt(t, filepath.Join(dataDir, "sessions.db"))
	fp := seedFileableDigest(t, d)
	s := katatest.New(t)
	ts := localServerProxy(t, d, dataDir, server.WithKataConn(kata.NewConn(kata.Config{
		Enabled: true, Hub: true, Endpoint: s.Endpoint(), Project: katatest.DefaultProjectName,
	})))
	run := func(args ...string) (string, error) {
		stdout, _, err := runInsightCommand(t, append(args, "--server", ts.URL)...)
		return stdout, err
	}

	out, err := run("friction", "file", fp, "--dry-run")
	require.NoError(t, err)
	assert.Contains(t, out, "Labels:   friction, friction:correction")
	assert.Empty(t, s.RequestsMatching(http.MethodPost, "/issues"))

	out, err = run("friction", "file", fp)
	require.NoError(t, err)
	assert.Regexp(t, `^Filed agentsview#\w+`, out)

	out, err = run("friction", "patterns")
	require.NoError(t, err)
	assert.Contains(t, out, "ISSUE")
	assert.Regexp(t, `agentsview#\w+`, out)

	out, err = run("friction", "file", fp)
	require.NoError(t, err)
	assert.Contains(t, out, "Linked the existing Kata issue")
	assert.Len(t, s.RequestsMatching(http.MethodPost, "/issues"), 1)

	other := s.AddIssue(katatest.Issue{Title: "tracked by hand", Status: "open"})
	out, err = run("friction", "link", fp, katatest.DefaultProjectName+"#"+other.ShortID)
	require.NoError(t, err)
	assert.Equal(t, "Linked "+fp+" to "+katatest.DefaultProjectName+"#"+other.ShortID+"\n", out)

	out, err = run("friction", "unlink", fp)
	require.NoError(t, err)
	assert.Contains(t, out, "Removed the Kata link")
	out, err = run("friction", "patterns")
	require.NoError(t, err)
	assert.NotContains(t, out, "paused", "the table leaves out a pause, which only records the unlink")
	out, err = run("friction", "patterns", "--json")
	require.NoError(t, err)
	assert.Contains(t, out, `"state":"paused"`, "JSON keeps it for scripts")
	_, err = run("friction", "unlink", fp)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "HTTP 404")
}

func TestFrictionFileLocalWithoutDaemon(t *testing.T) {
	tests := []struct {
		name    string
		config  string
		wantErr string
	}{
		{name: "hub_files"},
		{
			name: "pusher_never_files", config: "[pg]\nurl = \"postgres://pg.example.test/agentsview\"\n",
			wantErr: "only the AgentsView hub files to Kata",
		},
		{
			// Local commands only warn about public_url; filing would copy
			// the credential into the issue.
			name: "credentials_in_public_url", config: "public_url = \"https://user:s3cret@av.example.test\"\n",
			wantErr: "invalid public url",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dataDir := clitest.DataDir(t)
			t.Setenv("AGENTSVIEW_NO_DAEMON", "1")
			d := dbtest.OpenTestDBAt(t, filepath.Join(dataDir, "sessions.db"))
			fp := seedFileableDigest(t, d)
			require.NoError(t, d.Close())
			s := katatest.New(t)
			require.NoError(t, os.WriteFile(filepath.Join(dataDir, "config.toml"), []byte(
				tt.config+"[kata]\nenabled = true\nendpoint = \""+s.Endpoint()+"\"\n"), 0o600))

			stdout, _, err := runInsightCommand(t, "friction", "file", fp, "--json")
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				assert.Empty(t, s.Requests(), "a refused filing never contacts Kata")
				return
			}
			require.NoError(t, err)
			var out struct {
				Created bool `json:"created"`
				Issue   struct {
					QualifiedID string `json:"qualified_id"`
				} `json:"issue"`
			}
			require.NoError(t, json.Unmarshal([]byte(stdout), &out))
			assert.True(t, out.Created)

			d = dbtest.OpenTestDBAt(t, filepath.Join(dataDir, "sessions.db"))
			rows, _, err := d.ListFrictionPatterns(t.Context(), frictiondb.FrictionPatternFilter{Fingerprints: []string{fp}})
			require.NoError(t, err)
			require.Len(t, rows, 1)
			require.NotNil(t, rows[0].Issue)
			assert.Equal(t, out.Issue.QualifiedID, rows[0].Issue.QualifiedID, "the local run stored the link it reported")
		})
	}
}
