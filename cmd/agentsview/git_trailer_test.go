package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	trailerID         = "12345678-1234-1234-1234-1234567890ab"
	trailerLine       = "Agent-Session: codex:" + trailerID
	scissors          = "------------------------ >8 ------------------------"
	legacyPrepareHook = `if command -v agentsview >/dev/null 2>&1; then agentsview git-trailer-prepare "$@" || :; fi`
	legacyCommitHook  = `if command -v agentsview >/dev/null 2>&1; then agentsview git-trailer "$1" || :; fi`
	// rewriteSignoff is a prepare-commit-msg step standing in for another hook.
	rewriteSignoff = `tmp="$1.tmp" && sed 's/^Signed-off-by: .*/Signed-off-by: Other <other@example.com>/' "$1" > "$tmp" && mv "$tmp" "$1"`
)

type gitTrailerFixture struct {
	repo, bin string
	env       []string
}

func newGitTrailerFixture(t *testing.T) *gitTrailerFixture {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("Git hook tests require Unix")
	}
	root := t.TempDir()
	f := &gitTrailerFixture{repo: filepath.Join(root, "repo"), bin: filepath.Join(root, "bin", "agentsview")}
	require.NoError(t, os.Mkdir(f.repo, 0o700))
	require.NoError(t, os.Mkdir(filepath.Dir(f.bin), 0o700))
	exe, err := os.Executable()
	require.NoError(t, err)
	require.NoError(t, os.Symlink(exe, f.bin))
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(key, "GIT_") || strings.HasPrefix(key, "AGENTSVIEW_") || slices.Contains(sessionEnvKeys, key) {
			continue
		}
		f.env = append(f.env, entry)
	}
	for key, value := range map[string]string{
		"PATH":                filepath.Dir(f.bin) + string(os.PathListSeparator) + os.Getenv("PATH"),
		"GIT_CONFIG_NOSYSTEM": "1", "GIT_CONFIG_GLOBAL": filepath.Join(root, "gitconfig"),
		"AGENTSVIEW_DATA_DIR": filepath.Join(root, "data"), "AGENTSVIEW_TEST_REAL_CLI": "1",
		"CODEX_THREAD_ID": trailerID,
	} {
		f.setenv(key, value)
	}
	f.git(t, "init", "-q", "-b", "main")
	f.git(t, "config", "user.name", "Example")
	f.git(t, "config", "user.email", "example@example.com")
	f.git(t, "config", "commit.gpgsign", "false")
	return f
}

// sessionEnvKeys keeps the developer's own agent session out of fixture commits.
var sessionEnvKeys = []string{
	"CLAUDE_CODE_SESSION_ID", "CODEX_THREAD_ID", "CODEX_SESSION_ID", "CURSOR_CONVERSATION_ID",
	"OPENCODE_SESSION_ID", "PI_SESSION_ID", "OMPCODE", "QWEN_CODE_SESSION_ID", "AGENT_SESSION_ID", "HERMES_SESSION_ID",
}

func (f *gitTrailerFixture) setenv(key, value string) {
	f.env = slices.DeleteFunc(f.env, func(s string) bool { return strings.HasPrefix(s, key+"=") })
	f.env = append(f.env, key+"="+value)
}

func (f *gitTrailerFixture) run(t *testing.T, exe string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), exe, args...)
	cmd.Dir, cmd.Env = f.repo, f.env
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func (f *gitTrailerFixture) git(t *testing.T, args ...string) string {
	t.Helper()
	out, err := f.run(t, "git", args...)
	require.NoError(t, err, "git %v: %s", args, out)
	return strings.TrimSpace(out)
}

func (f *gitTrailerFixture) hook(t *testing.T, action string) {
	t.Helper()
	out, err := f.run(t, f.bin, "git-hook", action)
	require.NoError(t, err, out)
}

func TestGitTrailerCommits(t *testing.T) {
	for _, tt := range []struct {
		name          string
		args          []string
		editor        bool
		template      bool
		templateFlag  bool
		abort         bool
		abortContains string
		staged        bool
		prepareSuffix string
		comment       [2]string
		templateText  string
		want          string
	}{
		{name: "hash-leading subject is stripped as a comment", args: []string{"-m", "#123 fix the parser"}, want: "#123 fix the parser"},
		{name: "file", args: []string{"-F", "message"}, want: "from file\n\n" + trailerLine},
		{name: "empty", args: []string{"-m", ""}, abort: true},
		{name: "empty signoff", args: []string{"-s", "-m", ""}, abort: true},
		{name: "command-line stripped comment", args: []string{"--cleanup=strip", "-m", "# wip"}, abort: true},
		{name: "comment-only message", abort: true},
		{name: "unchanged configured template", template: true, abort: true, abortContains: "you did not edit the message"},
		{name: "unchanged command-line template", template: true, templateFlag: true, abort: true, abortContains: "you did not edit the message"},
		{name: "template with comment from another hook", template: true, prepareSuffix: `printf '\n# note from another hook\n\n' >> "$1"`, abort: true, abortContains: "you did not edit the message"},
		{name: "generated signoff rewritten by another hook", args: []string{"-s"}, template: true, prepareSuffix: rewriteSignoff, abort: true, abortContains: "you did not edit the message"},
		{name: "verbose diff below scissors", args: []string{"-v"}, staged: true, abort: true},
		{name: "verbose diff below scissors with spaced comment string", args: []string{"-v"}, staged: true, comment: [2]string{"core.commentString", "// x"}, abort: true},
		{name: "verbose diff below scissors with automatic comment character", args: []string{"-v"}, staged: true, comment: [2]string{"core.commentChar", "auto"}, abort: true},
		{name: "scissors-like line with unselected automatic comment character", args: []string{"-m", "; " + scissors}, comment: [2]string{"core.commentChar", "auto"}, want: "; " + scissors},
		{name: "scissors-like lines with unselected automatic comment character", args: []string{"-m", "; " + scissors + "\n; explanation"}, comment: [2]string{"core.commentChar", "auto"}, want: "; " + scissors + "\n; explanation"},
		{name: "automatic comment character with template comment from another hook", template: true, templateText: "#1 Template subject\n", comment: [2]string{"core.commentChar", "auto"}, prepareSuffix: `printf '; note from another hook\n' >> "$1"`, abort: true, abortContains: "you did not edit the message"},
		{name: "automatic comment character with comment-only message from another hook", args: []string{"--cleanup=strip", "-m", "# subject"}, comment: [2]string{"core.commentChar", "auto"}, prepareSuffix: `printf '; comment\n' > "$1"`, abort: true},
		{name: "template signoff changed by another hook", template: true, templateText: "Template subject\n\nSigned-off-by: Template Author <author@example.com>\n", prepareSuffix: rewriteSignoff, want: "Template subject\n\nSigned-off-by: Other <other@example.com>\n" + trailerLine},
		{name: "scissors-like message line", args: []string{"-m", "foo " + scissors}, want: "foo " + scissors + "\n\n" + trailerLine},
		{name: "editor", editor: true, want: "from editor"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newGitTrailerFixture(t)
			f.hook(t, "install")
			f.setenv("GIT_EDITOR", ":")
			if tt.prepareSuffix != "" {
				prepare := filepath.Join(f.repo, ".git", "hooks", "prepare-commit-msg")
				data, err := os.ReadFile(prepare)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(prepare, append(data, tt.prepareSuffix+"\n"...), 0o755))
			}
			if tt.comment[0] != "" {
				f.git(t, "config", tt.comment[0], tt.comment[1])
			}
			if tt.staged {
				require.NoError(t, os.WriteFile(filepath.Join(f.repo, "staged.txt"), []byte("staged change\n"), 0o600))
				f.git(t, "add", "staged.txt")
			}
			if tt.name == "file" {
				f.setenv("TMPDIR", filepath.Join(f.repo, "missing-temp"))
			}
			require.NoError(t, os.WriteFile(filepath.Join(f.repo, "message"), []byte("from file\n"), 0o600))
			if tt.template {
				template := filepath.Join(f.repo, "template")
				text := tt.templateText
				if text == "" {
					text = "Template subject\n\nTemplate body\n"
				}
				require.NoError(t, os.WriteFile(template, []byte(text), 0o600))
				if tt.templateFlag {
					tt.args = append(tt.args, "-t", "template")
				} else {
					f.git(t, "config", "commit.template", template)
				}
			}
			if tt.editor {
				editor := filepath.Join(filepath.Dir(f.bin), "editor")
				require.NoError(t, os.WriteFile(editor, []byte("#!/bin/sh\nprintf 'from editor\\n' > \"$1\"\n"), 0o755))
				f.setenv("GIT_EDITOR", editor)
			}
			out, err := f.run(t, "git", append([]string{"commit", "--allow-empty"}, tt.args...)...)
			if tt.abort {
				require.Error(t, err, out)
				if tt.abortContains == "" {
					assert.Contains(t, out, "empty commit message")
				} else {
					assert.Contains(t, out, tt.abortContains)
				}
				message, readErr := os.ReadFile(filepath.Join(f.repo, ".git", "COMMIT_EDITMSG"))
				require.NoError(t, readErr)
				assert.NotContains(t, string(message), "Agent-Session:")
				return
			}
			require.NoError(t, err, out)
			assert.Equal(t, tt.want, f.git(t, "log", "-1", "--format=%B"))
			if tt.name == "file" {
				assert.NoDirExists(t, filepath.Join(filepath.Dir(f.repo), "data"))
			}
		})
	}
}

func TestGitTrailerAmend(t *testing.T) {
	t.Parallel()
	f := newGitTrailerFixture(t)
	f.hook(t, "install")
	f.git(t, "commit", "--allow-empty", "-m", "first")
	f.git(t, "commit", "--amend", "--no-edit", "--allow-empty")
	assert.Equal(t, "first\n\n"+trailerLine, f.git(t, "log", "-1", "--format=%B"))
	f.setenv("CODEX_THREAD_ID", "abcdefab-1234-1234-1234-1234567890ab")
	f.git(t, "commit", "--amend", "--no-edit", "--allow-empty")
	assert.Equal(t, "first\n\n"+trailerLine+"\nAgent-Session: codex:abcdefab-1234-1234-1234-1234567890ab", f.git(t, "log", "-1", "--format=%B"))
}

func TestGitTrailerUnavailable(t *testing.T) {
	for _, state := range []string{"missing", "failure", "no session", "ambiguous"} {
		t.Run(state, func(t *testing.T) {
			f := newGitTrailerFixture(t)
			f.hook(t, "install")
			switch state {
			case "missing":
				require.NoError(t, os.Remove(f.bin))
			case "failure":
				require.NoError(t, os.Remove(f.bin))
				require.NoError(t, os.WriteFile(f.bin, []byte("#!/bin/sh\nexit 42\n"), 0o755))
			case "no session":
				f.setenv("CODEX_THREAD_ID", "")
			case "ambiguous":
				f.setenv("CLAUDE_CODE_SESSION_ID", trailerID)
			}
			out, err := f.run(t, "git", "commit", "--allow-empty", "-m", "unchanged")
			require.NoError(t, err, out)
			if state == "ambiguous" {
				assert.Contains(t, out, "warning: ambiguous current session")
			}
			assert.Equal(t, "unchanged", f.git(t, "log", "-1", "--format=%B"))
		})
	}
}

func TestGitHookRejectsUnknownAction(t *testing.T) {
	_, err := executeCommand(newRootCommand(), "git-hook", "instal")

	require.Error(t, err)
	assert.ErrorContains(t, err, `unknown command "instal"`)
}

func TestGitHookInstallExecutableError(t *testing.T) {
	t.Parallel()
	want := errors.New("executable unavailable")
	err := installGitHooks(t.TempDir(), func() (string, error) { return "", want })
	require.ErrorIs(t, err, want)
}

func TestGitHookInstall(t *testing.T) {
	for _, tt := range []struct{ hooksDir, subdir string }{
		{".git/hooks", ""}, {"custom-hooks", ""}, {"custom-hooks ", ""}, {"custom-hooks", "nested/dir"},
	} {
		t.Run(filepath.Join(tt.subdir, tt.hooksDir), func(t *testing.T) {
			f := newGitTrailerFixture(t)
			repo := f.repo
			if tt.hooksDir != ".git/hooks" {
				f.git(t, "config", "core.hooksPath", tt.hooksDir)
			}
			f.repo = filepath.Join(f.repo, tt.subdir)
			require.NoError(t, os.MkdirAll(f.repo, 0o700))
			f.hook(t, "install")
			f.repo = repo
			f.git(t, "commit", "--allow-empty", "-m", "installed hook")
			assert.Equal(t, "installed hook\n\n"+trailerLine, f.git(t, "log", "-1", "--format=%B"))
		})
	}
}

func linkTestBinary(t *testing.T, path string) {
	t.Helper()
	exe, err := os.Executable()
	require.NoError(t, err)
	if err := os.Link(exe, path); err != nil {
		data, err := os.ReadFile(exe)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(path, data, 0o755))
	}
}

func TestGitHookChosenBinary(t *testing.T) {
	t.Parallel()
	f := newGitTrailerFixture(t)
	root := filepath.Dir(f.repo)
	chosen := filepath.Join(root, "it's here", "agentsview")
	require.NoError(t, os.Mkdir(filepath.Dir(chosen), 0o700))
	linkTestBinary(t, chosen)
	shadow := filepath.Join(root, "shadow")
	require.NoError(t, os.Mkdir(shadow, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(shadow, "agentsview"), []byte("#!/bin/sh\nexit 1\n"), 0o755))
	f.setenv("PATH", shadow+string(os.PathListSeparator)+os.Getenv("PATH"))
	out, err := f.run(t, chosen, "git-hook", "install")
	require.NoError(t, err, out)
	f.git(t, "commit", "--allow-empty", "-m", "chosen binary")
	assert.Equal(t, "chosen binary\n\n"+trailerLine, f.git(t, "log", "-1", "--format=%B"))
}

func TestGitHookUpgradeBinary(t *testing.T) {
	t.Parallel()
	f := newGitTrailerFixture(t)
	hooks := filepath.Join(f.repo, ".git", "hooks")
	for name, line := range map[string]string{
		"prepare-commit-msg": legacyPrepareHook,
		"commit-msg":         legacyCommitHook,
	} {
		require.NoError(t, os.WriteFile(filepath.Join(hooks, name), []byte("#!/bin/sh\n"+line+"\n"), 0o755))
	}
	target := filepath.Join(hooks, "commit-msg-target")
	require.NoError(t, os.Rename(filepath.Join(hooks, "commit-msg"), target))
	require.NoError(t, os.Symlink("commit-msg-target", filepath.Join(hooks, "commit-msg")))
	f.hook(t, "install")
	info, err := os.Lstat(filepath.Join(hooks, "commit-msg"))
	require.NoError(t, err)
	assert.NotZero(t, info.Mode()&os.ModeSymlink)
	for _, name := range []string{"prepare-commit-msg", "commit-msg"} {
		path := filepath.Join(hooks, name)
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Contains(t, string(data), f.bin)
	}
	f.git(t, "commit", "--allow-empty", "-m", "upgraded hook")
	assert.Equal(t, "upgraded hook\n\n"+trailerLine, f.git(t, "log", "-1", "--format=%B"))
}

func TestGitHookReinstall(t *testing.T) {
	f := newGitTrailerFixture(t)
	f.hook(t, "install")
	path := filepath.Join(f.repo, ".git", "hooks", "commit-msg")
	preparePath := filepath.Join(f.repo, ".git", "hooks", "prepare-commit-msg")
	require.NoError(t, os.Remove(preparePath))
	f.hook(t, "install")
	assert.FileExists(t, preparePath)
	original, err := os.ReadFile(path)
	require.NoError(t, err)
	before, err := os.Stat(path)
	require.NoError(t, err)
	f.hook(t, "install")
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	after, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, original, data)
	assert.Equal(t, before.ModTime(), after.ModTime())
	f.git(t, "commit", "--allow-empty", "-m", "reinstalled hook")
	assert.Equal(t, "reinstalled hook\n\n"+trailerLine, f.git(t, "log", "-1", "--format=%B"))
	require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\n# existing hook\n"), 0o755))
	out, err := f.run(t, f.bin, "git-hook", "install")
	require.Error(t, err)
	data, err = os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, "#!/bin/sh\n# existing hook\n", string(data))
	steps := hookInstructions(t, out)
	require.Len(t, steps, 1)
	// macOS temp directories sit behind a symlink, and install prints the real path.
	want, err := filepath.EvalSymlinks(path)
	require.NoError(t, err)
	got, err := filepath.EvalSymlinks(steps[0].path)
	require.NoError(t, err)
	require.Equal(t, want, got)
	require.Equal(t, "append", steps[0].action)
	require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\nprintf 'later check\\n' >&2\nfalse\n"+steps[0].text+"\n"), 0o755))
	require.NoError(t, os.Remove(f.bin))
	out, err = f.run(t, "git", "commit", "--allow-empty", "-m", "rejected by later check")
	require.Error(t, err, out)
	assert.Contains(t, out, "later check")
}

// A custom hook blocks installation of both hooks, and the printed steps must
// produce a working pair, including Git's unchanged-template rejection.
func TestGitHookInstallInstructions(t *testing.T) {
	const custom = "#!/bin/sh\n# existing hook\n"
	for _, tt := range []struct {
		name  string
		setup func(t *testing.T, f *gitTrailerFixture, hooks string)
		steps int
		// rejects means the existing hook's own check must still fail commits.
		rejects bool
		// editsTemplate means the existing prepare hook rewrites the template.
		editsTemplate bool
		// rewrites is the message an existing commit-msg hook writes.
		rewrites string
	}{
		{name: "custom prepare-commit-msg", steps: 2, setup: func(t *testing.T, _ *gitTrailerFixture, hooks string) {
			t.Helper()
			require.NoError(t, os.WriteFile(filepath.Join(hooks, "prepare-commit-msg"), []byte(custom), 0o755))
		}},
		{name: "chosen binary for manual integration", steps: 2, setup: func(t *testing.T, f *gitTrailerFixture, hooks string) {
			t.Helper()
			shadow := filepath.Join(filepath.Dir(f.repo), "shadow")
			require.NoError(t, os.Mkdir(shadow, 0o700))
			require.NoError(t, os.WriteFile(filepath.Join(shadow, "agentsview"), []byte("#!/bin/sh\nexit 1\n"), 0o755))
			f.setenv("PATH", shadow+string(os.PathListSeparator)+os.Getenv("PATH"))
			require.NoError(t, os.WriteFile(filepath.Join(hooks, "commit-msg"), []byte(custom), 0o755))
		}},
		{name: "custom commit-msg", steps: 2, setup: func(t *testing.T, _ *gitTrailerFixture, hooks string) {
			t.Helper()
			require.NoError(t, os.WriteFile(filepath.Join(hooks, "commit-msg"), []byte(custom), 0o755))
		}},
		{name: "commit-msg whose last command fails", steps: 2, rejects: true, setup: func(t *testing.T, _ *gitTrailerFixture, hooks string) {
			t.Helper()
			require.NoError(t, os.WriteFile(filepath.Join(hooks, "commit-msg"), []byte("#!/bin/sh\nprintf 'validation failed\\n' >&2\nfalse\n"), 0o755))
		}},
		{name: "commit-msg that exits with failure after success", steps: 2, rejects: true, setup: func(t *testing.T, _ *gitTrailerFixture, hooks string) {
			t.Helper()
			require.NoError(t, os.WriteFile(filepath.Join(hooks, "commit-msg"), []byte("#!/bin/sh\nprintf 'validation failed\\n' >&2\nexit 42\n"), 0o755))
		}},
		{name: "commit-msg that exits with success after failure", steps: 2, setup: func(t *testing.T, _ *gitTrailerFixture, hooks string) {
			t.Helper()
			require.NoError(t, os.WriteFile(filepath.Join(hooks, "commit-msg"), []byte("#!/bin/sh\nfalse\nexit 0\n"), 0o755))
		}},
		{name: "commit-msg with set -e and an optional check", steps: 2, setup: func(t *testing.T, _ *gitTrailerFixture, hooks string) {
			t.Helper()
			require.NoError(t, os.WriteFile(filepath.Join(hooks, "commit-msg"), []byte("#!/bin/sh\nset -e\nfalse && echo optional\nexit 0\n"), 0o755))
		}},
		{name: "commit-msg that rewrites the message", steps: 2, rewrites: "Rewritten by hook", setup: func(t *testing.T, _ *gitTrailerFixture, hooks string) {
			t.Helper()
			require.NoError(t, os.WriteFile(filepath.Join(hooks, "commit-msg"), []byte("#!/bin/sh\nprintf 'Rewritten by hook\\n' > \"$1\"\n"), 0o755))
		}},
		{name: "prepare-commit-msg that rewrites the template", steps: 2, editsTemplate: true, setup: func(t *testing.T, _ *gitTrailerFixture, hooks string) {
			t.Helper()
			require.NoError(t, os.WriteFile(filepath.Join(hooks, "prepare-commit-msg"), []byte("#!/bin/sh\nif [ \"$2\" = template ]; then printf 'Edited by hook\\n' > \"$1\"; fi\n"), 0o755))
		}},
		{name: "custom non-executable prepare-commit-msg", steps: 3, setup: func(t *testing.T, _ *gitTrailerFixture, hooks string) {
			t.Helper()
			require.NoError(t, os.WriteFile(filepath.Join(hooks, "prepare-commit-msg"), []byte(custom), 0o644))
		}},
		{name: "legacy non-executable prepare-commit-msg", steps: 3, setup: func(t *testing.T, _ *gitTrailerFixture, hooks string) {
			t.Helper()
			legacy := "#!/bin/sh\n" + legacyPrepareHook + "\n"
			require.NoError(t, os.WriteFile(filepath.Join(hooks, "prepare-commit-msg"), []byte(legacy), 0o644))
			require.NoError(t, os.WriteFile(filepath.Join(hooks, "commit-msg"), []byte(custom), 0o755))
		}},
		{name: "legacy commit-msg with custom prepare-commit-msg", steps: 2, setup: func(t *testing.T, _ *gitTrailerFixture, hooks string) {
			t.Helper()
			require.NoError(t, os.WriteFile(filepath.Join(hooks, "prepare-commit-msg"), []byte(custom), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(hooks, "commit-msg"), []byte("#!/bin/sh\n"+legacyCommitHook+"\n"), 0o755))
		}},
		// Perl comes with Git. Shell code in these hooks is a syntax error.
		{name: "Perl prepare-commit-msg that rewrites the template", steps: 3, editsTemplate: true, setup: func(t *testing.T, _ *gitTrailerFixture, hooks string) {
			t.Helper()
			require.NoError(t, os.WriteFile(filepath.Join(hooks, "prepare-commit-msg"), []byte("#!/usr/bin/env perl\nif (($ARGV[1] // '') eq 'template') { open(my $f, '>', $ARGV[0]) or die; print $f \"Edited by hook\\n\"; }\n"), 0o755))
		}},
		{name: "Perl commit-msg that rewrites the message", steps: 3, rewrites: "Rewritten by hook", setup: func(t *testing.T, _ *gitTrailerFixture, hooks string) {
			t.Helper()
			require.NoError(t, os.WriteFile(filepath.Join(hooks, "commit-msg"), []byte("#!/usr/bin/env perl\nopen(my $f, '>', $ARGV[0]) or die;\nprint $f \"Rewritten by hook\\n\";\n"), 0o755))
		}},
		{name: "Perl commit-msg that fails", steps: 3, rejects: true, setup: func(t *testing.T, _ *gitTrailerFixture, hooks string) {
			t.Helper()
			require.NoError(t, os.WriteFile(filepath.Join(hooks, "commit-msg"), []byte("#!/usr/bin/perl\nprint STDERR \"validation failed\\n\";\nexit 42;\n"), 0o755))
		}},
		// A hook manager can write its hook over the wrapper from an earlier install.
		{name: "Perl commit-msg with an earlier original", steps: 3, rewrites: "Rewritten by hook", setup: func(t *testing.T, _ *gitTrailerFixture, hooks string) {
			t.Helper()
			require.NoError(t, os.WriteFile(filepath.Join(hooks, "commit-msg.original"), []byte("#!/bin/sh\nexit 1\n"), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(hooks, "commit-msg"), []byte("#!/usr/bin/env perl\nopen(my $f, '>', $ARGV[0]) or die;\nprint $f \"Rewritten by hook\\n\";\n"), 0o755))
		}},
		{name: "non-executable Perl prepare-commit-msg", steps: 4, setup: func(t *testing.T, _ *gitTrailerFixture, hooks string) {
			t.Helper()
			require.NoError(t, os.WriteFile(filepath.Join(hooks, "prepare-commit-msg"), []byte("#!/usr/bin/env perl\nmy $unused = 1;\n"), 0o644))
		}},
		// Git checks execute access for the current user, so only the outcome is fixed.
		{name: "prepare-commit-msg executable only by others", setup: func(t *testing.T, f *gitTrailerFixture, hooks string) {
			t.Helper()
			f.hook(t, "install")
			require.NoError(t, os.Chmod(filepath.Join(hooks, "prepare-commit-msg"), 0o655))
			require.NoError(t, os.WriteFile(filepath.Join(hooks, "commit-msg"), []byte(custom), 0o755))
		}},
		{name: "non-executable prepare-commit-msg", steps: 2, setup: func(t *testing.T, f *gitTrailerFixture, hooks string) {
			t.Helper()
			f.hook(t, "install")
			require.NoError(t, os.Chmod(filepath.Join(hooks, "prepare-commit-msg"), 0o644))
			require.NoError(t, os.WriteFile(filepath.Join(hooks, "commit-msg"), []byte(custom), 0o755))
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newGitTrailerFixture(t)
			hooks := filepath.Join(f.repo, ".git", "hooks")
			tt.setup(t, f, hooks)
			before := hookFiles(t, hooks)
			out, err := f.run(t, f.bin, "git-hook", "install")
			require.Error(t, err)
			assert.Equal(t, before, hookFiles(t, hooks), "install must not write half of the pair")
			steps := hookInstructions(t, out)
			if tt.steps > 0 {
				require.Len(t, steps, tt.steps, out)
			}
			for _, step := range steps {
				switch step.action {
				case "rename":
					require.NoFileExists(t, step.text)
					require.NoError(t, os.Rename(step.path, step.text))
				case "create":
					require.NoError(t, os.WriteFile(step.path, []byte(step.text+"\n"), 0o755))
				case "replace":
					require.NoError(t, os.WriteFile(step.path, []byte(step.text+"\n"), 0o755))
				case "add":
					data, err := os.ReadFile(step.path)
					require.NoError(t, err)
					first, rest, _ := strings.Cut(string(data), "\n")
					require.NoError(t, os.WriteFile(step.path, []byte(first+"\n"+step.text+"\n"+rest), 0o755))
				case "append":
					data, err := os.ReadFile(step.path)
					require.NoError(t, err)
					// "Before any final exit" puts the line above a closing exit.
					lines := strings.SplitAfter(strings.TrimSuffix(string(data), "\n"), "\n")
					at := len(lines)
					if strings.HasPrefix(strings.TrimSpace(lines[at-1]), "exit") {
						at--
					}
					head := strings.Join(lines[:at], "")
					if !strings.HasSuffix(head, "\n") {
						head += "\n"
					}
					merged := head + step.text + "\n" + strings.Join(lines[at:], "")
					if !strings.HasSuffix(merged, "\n") {
						merged += "\n"
					}
					require.NoError(t, os.WriteFile(step.path, []byte(merged), 0o755))
				case "chmod":
					require.NoError(t, os.Chmod(step.path, 0o755))
				}
			}
			if tt.rejects {
				out, err = f.run(t, "git", "commit", "--allow-empty", "-m", "integrated hooks")
				require.Error(t, err, out)
				assert.Contains(t, out, "validation failed")
				return
			}
			f.git(t, "commit", "--allow-empty", "-m", "integrated hooks")
			if tt.rewrites != "" {
				assert.Equal(t, tt.rewrites+"\n\n"+trailerLine, f.git(t, "log", "-1", "--format=%B"))
				return
			}
			assert.Equal(t, "integrated hooks\n\n"+trailerLine, f.git(t, "log", "-1", "--format=%B"))
			template := filepath.Join(f.repo, "template")
			require.NoError(t, os.WriteFile(template, []byte("Template subject\n"), 0o600))
			f.git(t, "config", "commit.template", template)
			f.setenv("GIT_EDITOR", ":")
			out, err = f.run(t, "git", "commit", "--allow-empty")
			if tt.editsTemplate {
				require.NoError(t, err, out)
				assert.Equal(t, "Edited by hook\n\n"+trailerLine, f.git(t, "log", "-1", "--format=%B"))
				return
			}
			require.Error(t, err, out)
			assert.Contains(t, out, "you did not edit the message")
		})
	}
}

// hookFiles records each hook's content and mode, so tests can prove install wrote nothing.
func hookFiles(t *testing.T, dir string) map[string]string {
	t.Helper()
	files := map[string]string{}
	for _, name := range []string{"prepare-commit-msg", "commit-msg"} {
		info, err := os.Stat(filepath.Join(dir, name))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		require.NoError(t, err)
		data, err := os.ReadFile(filepath.Join(dir, name))
		require.NoError(t, err)
		files[name] = info.Mode().String() + "\n" + string(data)
	}
	return files
}

type hookStep struct{ action, path, text string }

// hookInstructions reads the integration steps that git-hook install prints.
func hookInstructions(t *testing.T, out string) []hookStep {
	t.Helper()
	var steps []hookStep
	lines := strings.Split(out, "\n")
	for i, line := range lines {
		if rest, ok := strings.CutPrefix(line, "replace the contents of "); ok {
			require.Greater(t, len(lines), i+2, out)
			steps = append(steps, hookStep{action: "replace", path: strings.TrimSuffix(rest, " with:"), text: lines[i+1] + "\n" + lines[i+2]})
		}
		if path, ok := strings.CutPrefix(line, "add this line to "); ok {
			require.Greater(t, len(lines), i+1, out)
			action := "add"
			if first, ok := strings.CutSuffix(path, " right after its first line, before any other commands, replacing any existing agentsview call there:"); ok {
				path = first
			} else {
				last, ok := strings.CutSuffix(path, " as its last line, before any final exit, replacing any existing agentsview call there:")
				require.True(t, ok, out)
				path, action = last, "append"
			}
			steps = append(steps, hookStep{action: action, path: path, text: lines[i+1]})
		}
		if rest, ok := strings.CutPrefix(line, "rename "); ok {
			from, to, ok := strings.Cut(strings.TrimSuffix(rest, ", because it is not a shell script"), " to ")
			require.True(t, ok, out)
			steps = append(steps, hookStep{action: "rename", path: from, text: to})
		}
		if rest, ok := strings.CutPrefix(line, "create executable "); ok {
			require.Greater(t, len(lines), i+2, out)
			text := lines[i+1] + "\n" + lines[i+2]
			if strings.Contains(out, "rename "+strings.TrimSuffix(rest, " containing:")+" to ") {
				require.Greater(t, len(lines), i+3, out)
				text += "\n" + lines[i+3]
			}
			steps = append(steps, hookStep{action: "create", path: strings.TrimSuffix(rest, " containing:"), text: text})
		}
		if rest, ok := strings.CutPrefix(line, "make "); ok {
			steps = append(steps, hookStep{action: "chmod", path: strings.TrimSuffix(rest, " executable")})
		}
	}
	return steps
}
