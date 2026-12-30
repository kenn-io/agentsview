package main

import (
	"bytes"
	"context"
	"io"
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

func TestCheckDeploymentSessionAccess(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs Unix permissions and a non-root user")
	}
	// Docker sets HOME=/ for a user without a passwd entry, which makes /agents,
	// the parent of the image's mounts, one agent's default directory. Mounting
	// Claude below agents covers that.
	const claude, readme = "agents/claude", "agents/claude/README.md"
	const one, two = "agents/claude/a/one.jsonl", "agents/claude/b/two.jsonl"
	claudeEnv := map[string]string{"CLAUDE_PROJECTS_DIR": claude}
	opencodeEnv := map[string]string{"OPENCODE_DIR": "opencode"}
	for _, tc := range []struct {
		name     string
		native   bool
		env      map[string]string // values are paths below the test's home
		files    []string
		links    map[string]string
		denied   []string
		wantErr  string // agent whose directory stops the start
		wantWarn string // agent and directory that the warning names
	}{
		{name: "directory denied", env: claudeEnv, files: []string{one}, denied: []string{claude}, wantErr: "claude"},
		{name: "database directory denied", env: opencodeEnv, files: []string{"opencode/opencode.db"}, denied: []string{"opencode"}, wantErr: "opencode"},
		{name: "home variable directory denied", env: map[string]string{"CODEX_HOME": "codex"}, files: []string{"codex/sessions/x"}, denied: []string{"codex/sessions"}, wantErr: "codex"},
		{name: "default directory denied", files: []string{".claude/projects/a/one.jsonl"}, denied: []string{".claude/projects"}, wantErr: "claude"},
		{name: "native install", native: true, env: claudeEnv, files: []string{one}, denied: []string{claude}},
		{name: "directory missing", env: claudeEnv},
		{name: "all readable", env: claudeEnv, files: []string{one, two}},
		{name: "one project readable", env: claudeEnv, files: []string{one, two}, denied: []string{claude + "/a"}},
		{name: "linked project readable", env: claudeEnv, files: []string{one, "elsewhere/two.jsonl"}, links: map[string]string{claude + "/b": "elsewhere"}, denied: []string{one}},
		{name: "only other files denied", env: claudeEnv, files: []string{readme}, denied: []string{readme}},
		{name: "projects denied", env: claudeEnv, files: []string{one, two}, denied: []string{claude + "/a", claude + "/b"}, wantWarn: "claude sessions in " + claude},
		{name: "files denied", env: claudeEnv, files: []string{one, two, readme}, denied: []string{one, two}, wantWarn: "claude sessions in " + claude},
		{name: "database denied", env: opencodeEnv, files: []string{"opencode/opencode.db"}, denied: []string{"opencode/opencode.db"}, wantWarn: "opencode sessions in opencode"},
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

			var warnings bytes.Buffer
			err = checkDeploymentSessionAccess(t.Context(), cfg, &warnings)
			if tc.wantErr != "" {
				require.ErrorIs(t, err, fs.ErrPermission)
				require.ErrorContains(t, err, "cannot open the "+tc.wantErr+" session directory: open "+at(tc.denied[0])+":")
				assert.Contains(t, cli.DeploymentPermissionHint(err), "--user UID:GID")
				return
			}
			require.NoError(t, err)
			if tc.wantWarn == "" {
				assert.Empty(t, warnings.String())
				return
			}
			lines := strings.Split(strings.TrimSpace(warnings.String()), "\n")
			require.Len(t, lines, 2)
			agent, dir, _ := strings.Cut(tc.wantWarn, " in ")
			assert.Contains(t, lines[0], "warning: cannot read some "+agent+" in "+at(dir)+": ")
			assert.Contains(t, lines[0], "permission denied")
			assert.Contains(t, lines[1], "--user UID:GID")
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
	assert.Equal(t, context.Canceled, checkDeploymentSessionAccess(ctx, cfg, io.Discard))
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
