package main

import (
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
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
	for _, tc := range []struct {
		name    string
		mode    string
		modes   map[string]fs.FileMode
		wantErr bool
	}{
		{"root dir denied", "serve", map[string]fs.FileMode{"": 0}, true},
		{"project dirs denied", "serve", map[string]fs.FileMode{"a": 0, "b": 0}, true},
		{"files denied", "serve", map[string]fs.FileMode{"a/one.jsonl": 0, "b/two.jsonl": 0}, true},
		{"one project readable", "serve", map[string]fs.FileMode{"a": 0}, false},
		{"all readable", "serve", nil, false},
		{"native install", "", map[string]fs.FileMode{"": 0}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateDeploymentEnv(t)
			t.Setenv("AGENTSVIEW_MODE", tc.mode)
			// macOS reaches its temporary directory through a link, which the config resolves.
			temp, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			root := filepath.Join(temp, "claude")
			t.Setenv("CLAUDE_PROJECTS_DIR", root)
			for _, file := range []string{"a/one.jsonl", "b/two.jsonl"} {
				path := filepath.Join(root, filepath.FromSlash(file))
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
				require.NoError(t, os.WriteFile(path, []byte("{}\n"), 0o600))
			}
			for name, mode := range tc.modes {
				path := filepath.Join(root, filepath.FromSlash(name))
				require.NoError(t, os.Chmod(path, mode))
				t.Cleanup(func() { assert.NoError(t, os.Chmod(path, 0o700)) })
			}
			cfg, err := config.LoadPFlags(parseCommand(t, []string{"serve"}).Flags())
			require.NoError(t, err)

			err = checkDeploymentSessionAccess(t.Context(), cfg)
			if !tc.wantErr {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, fs.ErrPermission)
			require.ErrorContains(t, err, "cannot read any claude sessions in "+root)
			assert.Contains(t, cli.DeploymentPermissionHint(err), "--user UID:GID")
		})
	}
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
