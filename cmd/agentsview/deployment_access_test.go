package main

import (
	"bytes"
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/cli"
	"go.kenn.io/agentsview/internal/config"
)

const codexRollout = "rollout-2026-01-02T03-04-05-0198b6a2-0000-7000-8000-000000000000.jsonl"

func TestCheckDeploymentSessionAccess(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs Unix permissions and a non-root user")
	}
	const claude, readme, memory = "agents/claude", "agents/claude/README.md", "agents/claude/a/memory/MEMORY.md"
	const one, two = "agents/claude/a/one.jsonl", "agents/claude/b/two.jsonl"
	const cline = "cline/data/sessions/1700000000000_abc/1700000000000_abc"
	claudeEnv := map[string]string{"CLAUDE_PROJECTS_DIR": claude}
	for _, tc := range []struct {
		name    string
		native  bool
		env     map[string]string // values are paths below the test's home
		files   []string
		links   map[string]string
		denied  []string
		wantErr string // agent and directory that the error names
	}{
		{name: "root dir denied", env: claudeEnv, files: []string{one}, denied: []string{claude}, wantErr: "claude sessions in " + claude},
		{name: "project dirs denied", env: claudeEnv, files: []string{one, two}, denied: []string{claude + "/a", claude + "/b"}, wantErr: "claude sessions in " + claude},
		{name: "files denied", env: claudeEnv, files: []string{one, two}, denied: []string{one, two}, wantErr: "claude sessions in " + claude},
		{name: "one project readable", env: claudeEnv, files: []string{one, two}, denied: []string{claude + "/a"}},
		{name: "all readable", env: claudeEnv, files: []string{one, two}},
		{name: "native install", native: true, env: claudeEnv, files: []string{one}, denied: []string{claude}},
		{name: "only other files readable", env: claudeEnv, files: []string{one, readme, memory}, denied: []string{one}, wantErr: "claude sessions in " + claude},
		{name: "only other files denied", env: claudeEnv, files: []string{readme}, denied: []string{readme}},
		{name: "linked project readable", env: claudeEnv, files: []string{one, "elsewhere/two.jsonl"}, links: map[string]string{claude + "/b": "elsewhere"}, denied: []string{one}},
		{name: "directory missing", env: claudeEnv},
		{name: "home variable", env: map[string]string{"CODEX_HOME": "codex"}, files: []string{"codex/sessions/2026/01/02/" + codexRollout}, denied: []string{"codex/sessions/2026"}, wantErr: "codex sessions in codex/sessions"},
		{name: "default directory", files: []string{".claude/projects/a/one.jsonl"}, denied: []string{".claude/projects/a"}, wantErr: "claude sessions in .claude/projects"},
		{name: "database denied", env: map[string]string{"OPENCODE_DIR": "opencode"}, files: []string{"opencode/opencode.db"}, denied: []string{"opencode/opencode.db"}, wantErr: "opencode sessions in opencode"},
		{name: "unlistable database directory", env: map[string]string{"OPENCODE_DIR": "opencode"}, files: []string{"opencode/opencode.db"}, denied: []string{"opencode"}, wantErr: "opencode sessions in opencode"},
		{name: "agent hides locked sessions", env: map[string]string{"CLINE_DIR": "cline"}, files: []string{cline + ".json"}, denied: []string{filepath.Dir(cline)}, wantErr: "cline sessions in cline"},
		{name: "agent stops at a locked project", env: map[string]string{"CURSOR_PROJECTS_DIR": "cursor"}, files: []string{"cursor/a/agent-transcripts/1.jsonl", "cursor/b/agent-transcripts/2.jsonl"}, denied: []string{"cursor/a"}},
		// Docker sets HOME=/ for a user without a passwd entry, which makes the
		// image's parent directory for mounts, /agents, a default directory.
		{name: "another agent's default holds the mounts", env: claudeEnv, files: []string{one, two}, denied: []string{claude + "/a"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateDeploymentEnv(t)
			if !tc.native {
				t.Setenv("AGENTSVIEW_MODE", "serve")
			}
			// macOS reaches its temporary directory through a link, which the config resolves.
			home := canonicalTempDir(t)
			at := func(name string) string { return filepath.Join(home, filepath.FromSlash(name)) }
			t.Setenv("HOME", home)
			for name, dir := range tc.env {
				t.Setenv(name, at(dir))
			}
			for _, file := range tc.files {
				require.NoError(t, os.MkdirAll(filepath.Dir(at(file)), 0o700))
				require.NoError(t, os.WriteFile(at(file), []byte("{}\n"), 0o600))
			}
			for link, target := range tc.links {
				requireSymlink(t, at(target), at(link))
			}
			for _, name := range tc.denied {
				require.NoError(t, os.Chmod(at(name), 0))
				t.Cleanup(func() { assert.NoError(t, os.Chmod(at(name), 0o700)) })
			}
			cfg, err := config.LoadPFlags(parseCommand(t, []string{"serve"}).Flags())
			require.NoError(t, err)

			err = checkDeploymentSessionAccess(t.Context(), cfg)
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, fs.ErrPermission)
			agent, dir, _ := strings.Cut(tc.wantErr, " in ")
			require.ErrorContains(t, err, "cannot read any "+agent+" in "+at(dir)+":")
			assert.Contains(t, cli.DeploymentPermissionHint(err), "--user UID:GID")
		})
	}
}

func TestCheckDeploymentSessionAccessCancelled(t *testing.T) {
	isolateDeploymentEnv(t)
	t.Setenv("AGENTSVIEW_MODE", "serve")
	t.Setenv("CLAUDE_PROJECTS_DIR", t.TempDir())
	cfg, err := config.LoadPFlags(parseCommand(t, []string{"serve"}).Flags())
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	assert.Equal(t, context.Canceled, checkDeploymentSessionAccess(ctx, cfg))
}

func TestDeploymentDataDirPermissionHint(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs Unix permissions and a non-root user")
	}
	for _, tc := range []struct {
		mode string
		want string
	}{
		{"serve", "docker run --rm -v VOLUME:/data"},
		{"", "agentsview session list --help"},
	} {
		dir := isolateDeploymentEnv(t)
		t.Setenv("AGENTSVIEW_MODE", tc.mode)
		require.NoError(t, os.Chmod(dir, 0o500))
		t.Cleanup(func() { assert.NoError(t, os.Chmod(dir, 0o700)) })
		var stdout, stderr bytes.Buffer
		err := executeCLIWithLegacyFlagCompat([]string{"session", "list"}, &stdout, &stderr)
		require.ErrorIs(t, err, fs.ErrPermission)
		cli.ReportError(err, &stderr)
		assert.Contains(t, stderr.String(), tc.want)
	}
}
