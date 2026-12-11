//go:build !windows

package scripts

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"
)

type compositeAction struct {
	Runs struct {
		Steps []struct {
			Name string            `yaml:"name"`
			Run  string            `yaml:"run"`
			Uses string            `yaml:"uses"`
			With map[string]string `yaml:"with"`
		} `yaml:"steps"`
	} `yaml:"runs"`
}

func loadGoCacheRestoreAction(t *testing.T) (string, map[string]string) {
	t.Helper()

	raw, err := os.ReadFile(filepath.Join(
		"..", ".github", "actions", "go-cache-restore", "action.yml",
	))
	require.NoError(t, err)

	var action compositeAction
	require.NoError(t, yaml.Unmarshal(raw, &action))

	var selectScript string
	var restoreWith map[string]string
	for _, step := range action.Runs.Steps {
		switch step.Name {
		case "Select cache key and paths":
			selectScript = step.Run
		case "Restore caches":
			restoreWith = step.With
		}
	}
	require.NotEmpty(t, selectScript, "missing Select cache key and paths step")
	require.NotEmpty(t, restoreWith, "missing Restore caches step")
	return selectScript, restoreWith
}

func runSelectCacheKeyScript(
	t *testing.T,
	script string,
	goStub string,
	utcDate string,
	group string,
	goSum string,
	includeGoCache string,
	extraPath string,
) (map[string]string, string, error) {
	t.Helper()

	root := t.TempDir()
	binDir := filepath.Join(root, "bin")
	require.NoError(t, os.MkdirAll(binDir, 0o755))

	writeExecutable(t, filepath.Join(binDir, "go"), goStub)
	writeExecutable(t, filepath.Join(binDir, "date"), "#!/bin/sh\n"+
		"if [ \"$1\" = \"-u\" ] && [ \"$2\" = \"+%Y-%m-%d\" ]; then\n"+
		"  printf '%s\\n' '"+utcDate+"'\n"+
		"  exit 0\n"+
		"fi\n"+
		"echo \"unexpected date args: $*\" >&2\n"+
		"exit 1\n")

	githubEnv := filepath.Join(root, "github_env")
	require.NoError(t, os.WriteFile(githubEnv, nil, 0o600))

	cmd := exec.CommandContext(t.Context(), "bash", "-eo", "pipefail", "-c", script)
	cmd.Dir = root
	cmd.Env = []string{
		"PATH=" + binDir + string(os.PathListSeparator) + os.Getenv("PATH"),
		"GITHUB_ENV=" + githubEnv,
		"GROUP=" + group,
		"GO_SUM=" + goSum,
		"INCLUDE_GO_CACHE=" + includeGoCache,
		"EXTRA_PATH=" + extraPath,
	}
	output, err := cmd.CombinedOutput()
	if err != nil {
		return nil, string(output), err
	}

	envBytes, readErr := os.ReadFile(githubEnv)
	require.NoError(t, readErr)
	return parseGitHubEnv(t, string(envBytes)), string(output), nil
}

func parseGitHubEnv(t *testing.T, content string) map[string]string {
	t.Helper()

	values := make(map[string]string)
	lines := strings.Split(strings.TrimSuffix(content, "\n"), "\n")
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		if line == "" {
			continue
		}
		if name, delim, ok := strings.Cut(line, "<<"); ok {
			var body []string
			for i++; i < len(lines) && lines[i] != delim; i++ {
				body = append(body, lines[i])
			}
			require.Less(t, i, len(lines), "unterminated heredoc for %s", name)
			values[name] = strings.Join(body, "\n")
			continue
		}
		name, val, ok := strings.Cut(line, "=")
		require.True(t, ok, "malformed GITHUB_ENV line: %q", line)
		values[name] = val
	}
	return values
}

func stubGoEnv(goversion, gocache, gomodcache string) string {
	return "#!/bin/sh\n" +
		"if [ \"$1\" != \"env\" ]; then echo \"unexpected go args: $*\" >&2; exit 1; fi\n" +
		"case \"$2\" in\n" +
		"  GOVERSION) printf '" + goversion + "\\n' ;;\n" +
		"  GOCACHE) printf '%s\\n' '" + gocache + "' ;;\n" +
		"  GOMODCACHE) printf '%s\\n' '" + gomodcache + "' ;;\n" +
		"  *) echo \"unexpected go env var: $2\" >&2; exit 1 ;;\n" +
		"esac\n"
}

func TestGoCacheRestoreKeysIncludeGoToolchainVersion(t *testing.T) {
	script, restoreWith := loadGoCacheRestoreAction(t)

	assert.Equal(t, "${{ env.GO_CACHE_KEY }}", restoreWith["key"])
	assert.Equal(t,
		"${{ env.GO_CACHE_PREFIX }}\n${{ env.GO_CACHE_GROUP_PREFIX }}",
		strings.TrimSpace(restoreWith["restore-keys"]),
	)

	env1274, out, err := runSelectCacheKeyScript(
		t, script,
		stubGoEnv("go1.27.4", "/cache/go-build", "/cache/go-mod"),
		"2026-12-11", "test-Linux-X64", "abc123", "true", "",
	)
	require.NoError(t, err, out)
	assert.Equal(t,
		"go-test-Linux-X64-go1.27.4-abc123-2026-12-11",
		env1274["GO_CACHE_KEY"],
	)
	assert.Equal(t,
		"go-test-Linux-X64-go1.27.4-abc123-",
		env1274["GO_CACHE_PREFIX"],
	)
	assert.Equal(t,
		"go-test-Linux-X64-go1.27.4-",
		env1274["GO_CACHE_GROUP_PREFIX"],
	)
	assert.Equal(t,
		"/cache/go-build\n/cache/go-mod",
		env1274["GO_CACHE_PATHS"],
	)

	// Bumping Go on the same UTC day with an unchanged go.sum must miss both
	// the exact key and every restore-key prefix from the previous toolchain.
	env1275, out, err := runSelectCacheKeyScript(
		t, script,
		stubGoEnv("go1.27.5", "/cache/go-build", "/cache/go-mod"),
		"2026-12-11", "test-Linux-X64", "abc123", "true", "",
	)
	require.NoError(t, err, out)
	assert.Equal(t,
		"go-test-Linux-X64-go1.27.5-abc123-2026-12-11",
		env1275["GO_CACHE_KEY"],
	)
	assert.Equal(t,
		"go-test-Linux-X64-go1.27.5-abc123-",
		env1275["GO_CACHE_PREFIX"],
	)
	assert.Equal(t,
		"go-test-Linux-X64-go1.27.5-",
		env1275["GO_CACHE_GROUP_PREFIX"],
	)
	assert.NotEqual(t, env1274["GO_CACHE_KEY"], env1275["GO_CACHE_KEY"])
	assert.False(t,
		strings.HasPrefix(env1274["GO_CACHE_KEY"], env1275["GO_CACHE_PREFIX"]),
		"new toolchain GO_CACHE_PREFIX must not match previous toolchain key",
	)
	assert.False(t,
		strings.HasPrefix(env1274["GO_CACHE_KEY"], env1275["GO_CACHE_GROUP_PREFIX"]),
		"new toolchain GO_CACHE_GROUP_PREFIX must not match previous toolchain key",
	)

	// Same toolchain across a day boundary or go.sum update still restores
	// via the prefix fallback chain.
	envNextDay, out, err := runSelectCacheKeyScript(
		t, script,
		stubGoEnv("go1.27.5", "/cache/go-build", "/cache/go-mod"),
		"2026-12-12", "test-Linux-X64", "abc123", "true", "",
	)
	require.NoError(t, err, out)
	assert.True(t,
		strings.HasPrefix(env1275["GO_CACHE_KEY"], envNextDay["GO_CACHE_PREFIX"]),
	)

	envNewSum, out, err := runSelectCacheKeyScript(
		t, script,
		stubGoEnv("go1.27.5", "/cache/go-build", "/cache/go-mod"),
		"2026-12-12", "test-Linux-X64", "def456", "true", "",
	)
	require.NoError(t, err, out)
	assert.False(t,
		strings.HasPrefix(env1275["GO_CACHE_KEY"], envNewSum["GO_CACHE_PREFIX"]),
	)
	assert.True(t,
		strings.HasPrefix(env1275["GO_CACHE_KEY"], envNewSum["GO_CACHE_GROUP_PREFIX"]),
	)
}

func TestGoCacheRestoreHandlesCRLFAndExtraPathOnly(t *testing.T) {
	script, _ := loadGoCacheRestoreAction(t)

	// Native Windows go.exe output may end with CRLF when read in Git Bash.
	envCRLF, out, err := runSelectCacheKeyScript(
		t, script,
		stubGoEnv(`go1.27.5\r`, "/cache/go-build", "/cache/go-mod"),
		"2026-12-11", "lint-Windows-X64-v2.14.0-gclhash", "abc123", "false", "/tmp/golangci-lint",
	)
	require.NoError(t, err, out)
	assert.Equal(t,
		"go-lint-Windows-X64-v2.14.0-gclhash-go1.27.5-abc123-2026-12-11",
		envCRLF["GO_CACHE_KEY"],
	)
	assert.Equal(t,
		"go-lint-Windows-X64-v2.14.0-gclhash-go1.27.5-abc123-",
		envCRLF["GO_CACHE_PREFIX"],
	)
	assert.Equal(t,
		"go-lint-Windows-X64-v2.14.0-gclhash-go1.27.5-",
		envCRLF["GO_CACHE_GROUP_PREFIX"],
	)
	assert.Equal(t, "/tmp/golangci-lint", envCRLF["GO_CACHE_PATHS"])
}

func TestGoCacheRestoreFailsOnEmptyOrBrokenGoVersion(t *testing.T) {
	script, _ := loadGoCacheRestoreAction(t)

	cases := []struct {
		name   string
		goStub string
	}{
		{
			name:   "empty GOVERSION",
			goStub: stubGoEnv("", "/cache/go-build", "/cache/go-mod"),
		},
		{
			name:   "CRLF-only GOVERSION",
			goStub: stubGoEnv(`\r`, "/cache/go-build", "/cache/go-mod"),
		},
		{
			name:   "go env exits nonzero",
			goStub: "#!/bin/sh\nexit 2\n",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, out, err := runSelectCacheKeyScript(
				t, script, tc.goStub,
				"2026-12-11", "test-Linux-X64", "abc123", "true", "",
			)
			require.Error(t, err, out)
		})
	}
}
