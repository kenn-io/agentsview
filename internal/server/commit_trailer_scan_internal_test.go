package server

import (
	"encoding/json/v2"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/testutil"
)

// The on-demand engine behind manual sync and resync must honor
// disable_commit_trailer_scan like the startup engine does.
func TestSyncEngineForLocalHonorsTrailerScanOptOut(t *testing.T) {
	for _, tt := range []struct {
		name  string
		opts  []syncRouteFixtureOption
		links int
	}{
		{name: "scan enabled", links: 1},
		{name: "scan disabled", opts: []syncRouteFixtureOption{withNoTrailerScan()}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			testutil.IsolateGit(t)
			repo := t.TempDir()
			for _, args := range [][]string{
				{"init", "-q", "-b", "main"},
				{
					"-c", "commit.gpgsign=false", "commit", "--allow-empty", "-qm",
					"Editor\n\nAgent-Session: claude:editor-session",
				},
			} {
				cmd := exec.CommandContext(t.Context(), "git", args...)
				cmd.Dir = repo
				cmd.Env = append(os.Environ(),
					"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
					"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com")
				out, err := cmd.CombinedOutput()
				require.NoError(t, err, "%s", out)
			}

			f := newSyncRouteFixture(t, tt.opts...)
			line, err := json.Marshal(map[string]any{
				"type": "user", "sessionId": "editor-session", "cwd": repo,
				"timestamp": "2026-10-30T10:00:00Z",
				"message":   map[string]any{"role": "user", "content": "Tidy docs"},
			})
			require.NoError(t, err)
			f.writeClaudeTranscript(t,
				filepath.Join("project-a", "editor-session.jsonl"), string(line)+"\n")

			engine := f.srv.syncEngineForLocal(t.Context(), f.db)
			engine.SyncAll(t.Context(), nil)

			list, err := f.db.SessionCommitLinks(t.Context(), "editor-session")
			require.NoError(t, err)
			assert.Len(t, list.Commits, tt.links)
		})
	}
}
