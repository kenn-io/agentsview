package agenttools

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/buildinfo"
	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/skills"
)

// skillHeaderFormat mirrors the private header format in internal/skills so
// tests here can synthesize stale/modified fixtures without reaching into
// unexported package internals.
const skillHeaderFormat = "# generated-by: agentsview %s hash:%s — do not edit; " +
	"re-run `agentsview skills install`"

// sha256Hex returns the hex sha256 digest of body, matching internal/skills'
// own bodyHash so synthesized headers classify the way production ones do.
func sha256Hex(body string) string {
	sum := sha256.Sum256([]byte(body))
	return hex.EncodeToString(sum[:])
}

// claudeSkillPath returns the SKILL.md path the CLI installs for the Claude
// harness under home.
func claudeSkillPath(home string) string {
	return filepath.Join(skills.TargetDir(skills.HarnessClaude, home), skillFileName)
}

func claudeSearchAgentPath(home string) string {
	return filepath.Join(home, ".claude", "agents", "agentsview-search-conversations.md")
}

func claudeLicensePath(home string) string {
	return filepath.Join(skills.TargetDir(skills.HarnessClaude, home), "LICENSE")
}

func agentsLicensePath(home string) string {
	return filepath.Join(skills.TargetDir(skills.HarnessAgents, home), "LICENSE")
}

// agentsSkillPath returns the SKILL.md path the CLI installs for the Agents
// harness under home.
func agentsSkillPath(home string) string {
	return filepath.Join(skills.TargetDir(skills.HarnessAgents, home), skillFileName)
}

func freshClaudeSkill(t *testing.T) skills.Rendered {
	t.Helper()
	rendered, err := skills.Render(skills.HarnessClaude, buildinfo.Version, skills.Remote{})
	require.NoError(t, err)
	return rendered
}

// writeSkillFile writes content at path, creating parent directories.
func writeSkillFile(t *testing.T, path, content string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
}

// staleClaudeContent returns a well-formed generated-by file whose recorded
// hash matches an older body, so Classify reports StateStale.
func staleClaudeContent() string {
	oldBody := "---\nname: agentsview-finding-history\n---\n" +
		"an earlier revision of the skill body, no longer current\n"
	header := fmt.Sprintf(skillHeaderFormat, "0.0.1", sha256Hex(oldBody))
	return "---\n" + header + "\n" + strings.TrimPrefix(oldBody, "---\n")
}

// modifiedClaudeContent returns a fresh render whose body was hand-edited
// after the header hash was recorded, so Classify reports StateModified.
func modifiedClaudeContent(t *testing.T) string {
	t.Helper()
	return freshClaudeSkill(t).Content + "\nan uninvited local edit\n"
}

const foreignClaudeContent = "# Just a hand-written file\n\nNo generated-by header here.\n"

func TestSkillsInstall_StatesAndForce(t *testing.T) {
	const refusalMsg = "was modified (or not generated); use --force to overwrite"

	tests := []struct {
		name           string
		seed           func(t *testing.T, path string) // nil means the file is missing
		wantMsgNoForce string
		wantMsgForced  string // message once --force overrides a refusal; "" when force changes nothing
	}{
		{
			name:           "missing",
			seed:           nil,
			wantMsgNoForce: "installed",
		},
		{
			name: "current",
			seed: func(t *testing.T, path string) {
				t.Helper()
				writeSkillFile(t, path, freshClaudeSkill(t).Content)
			},
			wantMsgNoForce: "up to date",
		},
		{
			name: "stale",
			seed: func(t *testing.T, path string) {
				t.Helper()
				writeSkillFile(t, path, staleClaudeContent())
			},
			wantMsgNoForce: "updated",
		},
		{
			name: "modified",
			seed: func(t *testing.T, path string) {
				t.Helper()
				writeSkillFile(t, path, modifiedClaudeContent(t))
			},
			wantMsgNoForce: refusalMsg,
			wantMsgForced:  "updated",
		},
		{
			name: "foreign",
			seed: func(t *testing.T, path string) {
				t.Helper()
				writeSkillFile(t, path, foreignClaudeContent)
			},
			wantMsgNoForce: refusalMsg,
			wantMsgForced:  "updated",
		},
	}

	for _, tt := range tests {
		for _, force := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/force=%v", tt.name, force), func(t *testing.T) {
				home := t.TempDir()
				clitest.SetTestHome(t, home)
				path := claudeSkillPath(home)

				var seedContent string
				if tt.seed != nil {
					tt.seed(t, path)
					seedContent = readFileString(t, path)
				}

				args := []string{"skills", "install", "--harness", "claude"}
				if force {
					args = append(args, "--force")
				}
				out, err := clitest.ExecuteCommand(newRootCommand(), args...)

				assert.Contains(t, out, path)

				refused := tt.wantMsgForced != "" && !force
				if refused {
					assert.Contains(t, out, tt.wantMsgNoForce)
					require.Error(t, err, "expected a refusal error")
					assert.Equal(t, seedContent, readFileString(t, path),
						"refused install must not touch the file")
					return
				}

				wantMsg := tt.wantMsgNoForce
				if force && tt.wantMsgForced != "" {
					wantMsg = tt.wantMsgForced
				}
				assert.Contains(t, out, wantMsg)

				require.NoError(t, err, "output: %s", out)
				assert.Equal(t, freshClaudeSkill(t).Content, readFileString(t, path))
			})
		}
	}
}

// readFileString reads path, failing the test on error.
func readFileString(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	require.NoError(t, err, "read %s", path)
	return string(b)
}

func TestSkillsInstall_DefaultHarnessesInstallBoth(t *testing.T) {
	home := t.TempDir()
	clitest.SetTestHome(t, home)

	out, err := clitest.ExecuteCommand(newRootCommand(), "skills", "install")
	require.NoError(t, err, "output: %s", out)

	assert.Contains(t, out, claudeSkillPath(home))
	assert.Contains(t, out, agentsSkillPath(home))
	assert.FileExists(t, claudeSkillPath(home))
	assert.FileExists(t, agentsSkillPath(home))
	assert.FileExists(t, claudeLicensePath(home))
	assert.FileExists(t, agentsLicensePath(home))
}

func TestSkillsInstall_ClaudeInstallsRecallPackage(t *testing.T) {
	home := t.TempDir()
	clitest.SetTestHome(t, home)

	out, err := clitest.ExecuteCommand(newRootCommand(),
		"skills", "install", "--harness", "claude")
	require.NoError(t, err, "output: %s", out)
	assert.FileExists(t, claudeSkillPath(home))
	assert.FileExists(t, claudeLicensePath(home))
	assert.FileExists(t, claudeSearchAgentPath(home))
	assert.Contains(t, out, claudeLicensePath(home))
	assert.Contains(t, out, claudeSearchAgentPath(home))
	assert.Contains(t, readFileString(t, claudeLicensePath(home)),
		"Copyright (c) 2025 Jesse Vincent")
	assert.NotContains(t, readFileString(t, claudeSkillPath(home)),
		"Copyright (c) 2025 Jesse Vincent")
	assert.NotContains(t, readFileString(t, claudeSearchAgentPath(home)),
		"Copyright (c) 2025 Jesse Vincent")
}

func TestSkillsInstall_RefusedAgentStillInstallsSkill(t *testing.T) {
	home := t.TempDir()
	clitest.SetTestHome(t, home)
	writeSkillFile(t, claudeSearchAgentPath(home), "human-owned agent\n")

	out, err := clitest.ExecuteCommand(newRootCommand(),
		"skills", "install", "--harness", "claude")
	require.Error(t, err)
	assert.FileExists(t, claudeSkillPath(home))
	assert.Equal(t, "human-owned agent\n",
		readFileString(t, claudeSearchAgentPath(home)))
	assert.Contains(t, out, "was modified (or not generated)")
}

func TestSkillsInstall_ReinstallKeepsRemoteAcrossPackage(t *testing.T) {
	home := t.TempDir()
	clitest.SetTestHome(t, home)
	_, err := clitest.ExecuteCommand(newRootCommand(), "skills", "install",
		"--harness", "claude", "--server", "https://example.invalid")
	require.NoError(t, err)

	_, err = clitest.ExecuteCommand(newRootCommand(),
		"skills", "install", "--harness", "claude")
	require.NoError(t, err)
	assert.Contains(t, readFileString(t, claudeSkillPath(home)),
		"--server https://example.invalid")
	assert.NotContains(t, readFileString(t, claudeSearchAgentPath(home)),
		"https://example.invalid")
}

func TestSkillsInstall_UnknownHarnessErrors(t *testing.T) {
	home := t.TempDir()
	clitest.SetTestHome(t, home)

	_, err := clitest.ExecuteCommand(newRootCommand(), "skills", "install", "--harness", "bogus")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unknown --harness")
}

func TestSkillsInstall_RefusalStillInstallsOtherTargets(t *testing.T) {
	home := t.TempDir()
	clitest.SetTestHome(t, home)
	writeSkillFile(t, claudeSkillPath(home), foreignClaudeContent)

	out, err := clitest.ExecuteCommand(newRootCommand(), "skills", "install")
	require.Error(t, err, "one refused target must still fail the command")

	assert.Contains(t, out, "was modified (or not generated); use --force to overwrite")
	assert.Contains(t, out, "installed "+agentsSkillPath(home))
	assert.FileExists(t, agentsSkillPath(home))
	assert.Equal(t, foreignClaudeContent, readFileString(t, claudeSkillPath(home)),
		"the refused claude target must be untouched")
}

func TestSkillsInstall_FilePermissions(t *testing.T) {
	home := t.TempDir()
	clitest.SetTestHome(t, home)

	_, err := clitest.ExecuteCommand(newRootCommand(), "skills", "install", "--harness", "claude")
	require.NoError(t, err)

	info, err := os.Stat(claudeSkillPath(home))
	require.NoError(t, err)
	// The process umask may strip group/other bits from the 0644 requested by
	// os.WriteFile, so only assert the file is a regular, non-executable file
	// readable/writable by its owner rather than the exact resulting mode.
	assert.True(t, info.Mode().IsRegular())
	assert.Zero(t, info.Mode().Perm()&0o111, "installed skill file must not be executable")
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm()&0o600,
		"owner must be able to read and write the installed skill file")
}

func TestSkillsList_ReportsEachState(t *testing.T) {
	tests := []struct {
		name string
		seed func(t *testing.T, path string)
		want string
	}{
		{name: "missing", seed: nil, want: "missing"},
		{
			name: "current",
			seed: func(t *testing.T, path string) {
				t.Helper()
				writeSkillFile(t, path, freshClaudeSkill(t).Content)
			},
			want: "current",
		},
		{
			name: "stale",
			seed: func(t *testing.T, path string) {
				t.Helper()
				writeSkillFile(t, path, staleClaudeContent())
			},
			want: "stale",
		},
		{
			name: "modified",
			seed: func(t *testing.T, path string) {
				t.Helper()
				writeSkillFile(t, path, modifiedClaudeContent(t))
			},
			want: "modified",
		},
		{
			name: "foreign",
			seed: func(t *testing.T, path string) {
				t.Helper()
				writeSkillFile(t, path, foreignClaudeContent)
			},
			want: "foreign",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			home := t.TempDir()
			clitest.SetTestHome(t, home)
			path := claudeSkillPath(home)
			if tt.seed != nil {
				tt.seed(t, path)
			}

			out, err := clitest.ExecuteCommand(newRootCommand(), "skills", "list", "--format", "json")
			require.NoError(t, err, "output: %s", out)

			var rows []skillListRow
			require.NoError(t, json.Unmarshal([]byte(out), &rows), "output: %s", out)

			var claudeRow *skillListRow
			for i := range rows {
				if rows[i].Harness == string(skills.HarnessClaude) && rows[i].Artifact == "skill" {
					claudeRow = &rows[i]
				}
			}
			require.NotNil(t, claudeRow, "no claude row in %+v", rows)
			assert.Equal(t, tt.want, claudeRow.State)
			assert.Equal(t, "user", claudeRow.Level)
			assert.Equal(t, path, claudeRow.Path)
		})
	}
}

func TestSkillsList_HumanTableHasHeaderAndColumns(t *testing.T) {
	home := t.TempDir()
	clitest.SetTestHome(t, home)

	out, err := clitest.ExecuteCommand(newRootCommand(), "skills", "list")
	require.NoError(t, err, "output: %s", out)

	assert.Contains(t, out, "HARNESS")
	assert.Contains(t, out, "ARTIFACT")
	assert.Contains(t, out, "LEVEL")
	assert.Contains(t, out, "STATE")
	assert.Contains(t, out, "PATH")
	assert.Contains(t, out, "claude")
	assert.Contains(t, out, "agents")
	assert.Contains(t, out, "license")
	assert.Contains(t, out, "missing")
	assert.Contains(t, out, claudeSkillPath(home))
	assert.Contains(t, out, claudeLicensePath(home))
	assert.Contains(t, out, claudeSearchAgentPath(home))
}

func TestSkillsList_ReportsPackageArtifacts(t *testing.T) {
	home := t.TempDir()
	clitest.SetTestHome(t, home)

	_, err := clitest.ExecuteCommand(newRootCommand(),
		"skills", "install", "--harness", "claude")
	require.NoError(t, err)
	writeSkillFile(t, claudeSearchAgentPath(home),
		readFileString(t, claudeSearchAgentPath(home))+"\nlocal edit\n")

	out, err := clitest.ExecuteCommand(newRootCommand(), "skills", "list", "--format", "json")
	require.NoError(t, err, "output: %s", out)

	var rows []skillListRow
	require.NoError(t, json.Unmarshal([]byte(out), &rows), "output: %s", out)
	states := make(map[string]string)
	paths := make(map[string]string)
	for _, row := range rows {
		if row.Harness == string(skills.HarnessClaude) {
			states[row.Artifact] = row.State
			paths[row.Artifact] = row.Path
		}
	}
	assert.Equal(t, map[string]string{
		"skill":        "current",
		"license":      "current",
		"search-agent": "modified",
	}, states)
	assert.Equal(t, claudeSkillPath(home), paths["skill"])
	assert.Equal(t, claudeLicensePath(home), paths["license"])
	assert.Equal(t, claudeSearchAgentPath(home), paths["search-agent"])
}

// initTestGitRepo runs `git init` in a fresh temp directory. No commit is
// required: gitrepo.Root only needs a `.git` directory to resolve a root.
func initTestGitRepo(t *testing.T) string {
	t.Helper()
	repo := t.TempDir()
	cmd := exec.CommandContext(t.Context(), "git", "init", "-q", "-b", "main")
	cmd.Dir = repo
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git init: %s", out)
	resolved, err := filepath.EvalSymlinks(repo)
	require.NoError(t, err)
	return resolved
}

func TestSkillsInstall_ProjectFlagUsesGitRoot(t *testing.T) {
	home := t.TempDir()
	clitest.SetTestHome(t, home)

	repo := initTestGitRepo(t)
	nested := filepath.Join(repo, "a", "b")
	require.NoError(t, os.MkdirAll(nested, 0o755))
	t.Chdir(nested)

	out, err := clitest.ExecuteCommand(newRootCommand(), "skills", "install", "--harness", "claude", "--project")
	require.NoError(t, err, "output: %s", out)

	wantPath := claudeSkillPath(repo)
	assert.Contains(t, out, wantPath)
	assert.FileExists(t, wantPath)
	// Must not have installed under the user home directory instead.
	assert.NoFileExists(t, claudeSkillPath(home))
}

func TestSkillsList_ProjectFlagReportsProjectLevel(t *testing.T) {
	home := t.TempDir()
	clitest.SetTestHome(t, home)

	repo := initTestGitRepo(t)
	t.Chdir(repo)

	out, err := clitest.ExecuteCommand(newRootCommand(), "skills", "list", "--project", "--format", "json")
	require.NoError(t, err, "output: %s", out)

	var rows []skillListRow
	require.NoError(t, json.Unmarshal([]byte(out), &rows), "output: %s", out)
	require.NotEmpty(t, rows)
	for _, r := range rows {
		assert.Equal(t, "project", r.Level)
		assert.True(t, strings.HasPrefix(r.Path, repo), "path %q must be under repo root %q", r.Path, repo)
	}
}

func TestSkillsInstall_BakesServerFlags(t *testing.T) {
	home := t.TempDir()
	clitest.SetTestHome(t, home)

	out, err := clitest.ExecuteCommand(newRootCommand(),
		"skills", "install", "--harness", "claude",
		"--server", "https://example.invalid",
		"--server-token-file", "token")
	require.NoError(t, err, "output: %s", out)

	body := readFileString(t, claudeSkillPath(home))
	assert.Contains(t, body, "--server https://example.invalid")
	assert.Contains(t, body, "--server-token-file token")
	assert.Equal(t, skills.Remote{
		Server: "https://example.invalid", TokenFile: "token",
	}, skills.ParseRemote(body))

	listOut, err := clitest.ExecuteCommand(newRootCommand(),
		"skills", "list", "--format", "json")
	require.NoError(t, err, "output: %s", listOut)
	assert.Contains(t, listOut, "\"state\":\"current\"")
}

func TestSkillsInstall_ReinstallWithoutFlagsKeepsBakedServer(t *testing.T) {
	home := t.TempDir()
	clitest.SetTestHome(t, home)

	_, err := clitest.ExecuteCommand(newRootCommand(),
		"skills", "install", "--harness", "claude",
		"--server", "https://example.invalid")
	require.NoError(t, err)

	out, err := clitest.ExecuteCommand(newRootCommand(),
		"skills", "install", "--harness", "claude")
	require.NoError(t, err, "output: %s", out)
	assert.Contains(t, out, "up to date")
	assert.Contains(t, readFileString(t, claudeSkillPath(home)),
		"--server https://example.invalid")
}

func TestSkillsInstall_TokenFileRequiresServer(t *testing.T) {
	home := t.TempDir()
	clitest.SetTestHome(t, home)

	_, err := clitest.ExecuteCommand(newRootCommand(),
		"skills", "install", "--harness", "claude",
		"--server-token-file", "token")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "requires --server")
}

func TestSkillsInstall_EnvBakesServer(t *testing.T) {
	home := t.TempDir()
	clitest.SetTestHome(t, home)
	t.Setenv("AGENTSVIEW_SKILLS_SERVER", "https://example.invalid")

	_, err := clitest.ExecuteCommand(newRootCommand(),
		"skills", "install", "--harness", "claude")
	require.NoError(t, err)
	assert.Contains(t, readFileString(t, claudeSkillPath(home)),
		"--server https://example.invalid")
}

// TestSkillsInstall_ExplicitEmptyServerUnbakes pins the only escape hatch
// back to a local-SQLite skill: an explicitly passed empty --server clears a
// previously baked remote instead of falling through to the file or the
// environment.
func TestSkillsInstall_ExplicitEmptyServerUnbakes(t *testing.T) {
	home := t.TempDir()
	clitest.SetTestHome(t, home)
	t.Setenv("AGENTSVIEW_SKILLS_SERVER", "https://env.invalid")

	_, err := clitest.ExecuteCommand(newRootCommand(),
		"skills", "install", "--harness", "claude",
		"--server", "https://example.invalid")
	require.NoError(t, err)

	out, err := clitest.ExecuteCommand(newRootCommand(),
		"skills", "install", "--harness", "claude", "--server", "")
	require.NoError(t, err, "output: %s", out)

	body := readFileString(t, claudeSkillPath(home))
	assert.NotContains(t, body, "--server https://example.invalid")
	assert.NotContains(t, body, "--server https://env.invalid")
	assert.True(t, skills.ParseRemote(body).Empty())
}

// TestSkillsList_EnvDoesNotOverrideBakedRemote pins that an exported
// AGENTSVIEW_SKILLS_SERVER cannot make an already-installed file look stale.
// The baked remote is recorded intent; the environment is ambient.
func TestSkillsList_EnvDoesNotOverrideBakedRemote(t *testing.T) {
	home := t.TempDir()
	clitest.SetTestHome(t, home)

	_, err := clitest.ExecuteCommand(newRootCommand(),
		"skills", "install", "--harness", "claude")
	require.NoError(t, err)

	t.Setenv("AGENTSVIEW_SKILLS_SERVER", "https://env.invalid")
	out, err := clitest.ExecuteCommand(newRootCommand(),
		"skills", "list", "--format", "json")
	require.NoError(t, err, "output: %s", out)

	var rows []skillListRow
	require.NoError(t, json.Unmarshal([]byte(out), &rows), "output: %s", out)
	require.NotEmpty(t, rows)
	for _, r := range rows {
		if r.Harness == string(skills.HarnessClaude) {
			assert.Equal(t, "current", r.State,
				"an ambient env var must not mark an installed skill stale")
		}
	}

	assert.NotContains(t, readFileString(t, claudeSkillPath(home)),
		"--server https://env.invalid")
}

// TestSkillsInstall_QuotesServerValuesWithSpaces pins that a token path with
// a space stays a single shell word in the generated examples, which agents
// are told to run verbatim.
func TestSkillsInstall_QuotesServerValuesWithSpaces(t *testing.T) {
	home := t.TempDir()
	clitest.SetTestHome(t, home)

	_, err := clitest.ExecuteCommand(newRootCommand(),
		"skills", "install", "--harness", "claude",
		"--server", "https://example.invalid",
		"--server-token-file", "/tmp/My Tokens/tok")
	require.NoError(t, err)

	body := readFileString(t, claudeSkillPath(home))
	assert.Contains(t, body, `--server-token-file '/tmp/My Tokens/tok'`)
	assert.Equal(t, "/tmp/My Tokens/tok", skills.ParseRemote(body).TokenFile,
		"quoting must not leak into the recorded remote")
}

func TestSkillsInstall_ProjectFlagOutsideRepoFallsBackToCWD(t *testing.T) {
	home := t.TempDir()
	clitest.SetTestHome(t, home)

	outsideRepo := t.TempDir()
	resolvedOutside, err := filepath.EvalSymlinks(outsideRepo)
	require.NoError(t, err)
	t.Chdir(resolvedOutside)

	out, err := clitest.ExecuteCommand(newRootCommand(), "skills", "install", "--harness", "claude", "--project")
	require.NoError(t, err, "output: %s", out)

	wantPath := claudeSkillPath(resolvedOutside)
	assert.Contains(t, out, wantPath)
	assert.FileExists(t, wantPath)
}

func TestSkillsInstall_SemanticSearchHint(t *testing.T) {
	const hint = "run 'agentsview index embeddings build' or turn it on in Settings → Embeddings → Turn on"
	tests := []struct {
		name       string
		config     string
		args       []string
		wantHint   bool
		seedRemote bool
		refused    bool
	}{
		{name: "off", wantHint: true},
		{name: "refused", refused: true},
		{name: "on", config: "[vector]\nenabled = true\n[vector.embeddings]\nmodel = 'nomic-embed-text'\ndimension = 768\n"},
		{name: "invalid", config: "[vector\n"},
		{name: "usage only", config: "archive_content = 'usage'\n"},
		{name: "remote", args: []string{"--server", "https://example.com"}},
		{name: "installed remote", seedRemote: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			home, data := t.TempDir(), t.TempDir()
			clitest.SetTestHome(t, home)
			t.Setenv("AGENTSVIEW_DATA_DIR", data)
			t.Setenv("AGENTSVIEW_SKILLS_SERVER", "")
			t.Setenv("AGENTSVIEW_SKILLS_SERVER_TOKEN_FILE", "")
			if tt.config != "" {
				require.NoError(t, os.WriteFile(filepath.Join(data, "config.toml"), []byte(tt.config), 0o600))
			}
			if tt.refused {
				writeSkillFile(t, claudeSkillPath(home), foreignClaudeContent)
			}
			if tt.seedRemote {
				out, err := clitest.ExecuteCommand(newRootCommand(), "skills", "install", "--harness", "claude", "--server", "https://example.com")
				require.NoError(t, err, "output: %s", out)
			}
			args := append([]string{"skills", "install", "--harness", "claude"}, tt.args...)
			out, err := clitest.ExecuteCommand(newRootCommand(), args...)
			if tt.refused {
				require.Error(t, err)
			} else {
				require.NoError(t, err, "output: %s", out)
			}
			if tt.wantHint {
				assert.Equal(t, 1, strings.Count(out, hint))
				assert.NoFileExists(t, filepath.Join(data, "config.toml"))
			} else {
				assert.NotContains(t, out, hint)
			}
			assert.NoFileExists(t, filepath.Join(data, "sessions.db"))
		})
	}
}
