package gittrailer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"go.kenn.io/agentsview/internal/shellquote"
	"go.kenn.io/kit/atomicfile"
	gitcmd "go.kenn.io/kit/git/cmd"
)

const (
	legacyPrepareScript = "#!/bin/sh\n" + `if command -v agentsview >/dev/null 2>&1; then agentsview git-trailer-prepare "$@" || :; fi` + "\n"
	legacyHookScript    = "#!/bin/sh\n" + `if command -v agentsview >/dev/null 2>&1; then agentsview git-trailer "$1" || :; fi` + "\n"
)

func hookPath(repoDir, name string) (string, error) {
	out, err := (gitcmd.Runner{}).Output(context.Background(), repoDir, "rev-parse", "--git-path", "hooks")
	if err != nil {
		return "", err
	}
	dir := strings.TrimSuffix(strings.TrimSuffix(string(out), "\n"), "\r")
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(repoDir, dir)
	}
	// Integration steps name this path, so it must not depend on the caller's directory.
	dir, err = filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, name), nil
}

// Install adds template tracking and session trailers without replacing custom hooks.
// The hooks only work as a pair, so it writes nothing when either needs manual
// integration and explains how to set up both.
func Install(repoDir, binary string) error {
	binary = shellquote.POSIX(binary)
	prepareHookLine := fmt.Sprintf(`if command -v %[1]s >/dev/null 2>&1; then %[1]s git-trailer-prepare "$@" || :; fi`, binary)
	hookLine := fmt.Sprintf(`if command -v %[1]s >/dev/null 2>&1; then %[1]s git-trailer "$1" || :; fi`, binary)
	// Restore the existing hook's status, including under set -e.
	mergedHookLine := `agentsview_status=$?; ` + hookLine + `; (exit "$agentsview_status") && :`
	type hookSpec struct {
		name, line, script, legacy, path, placement string
		// wrapper calls agentsview and a hook that isn't a shell script.
		wrapper    func(originalLine string) string
		state      hookState
		executable bool
	}
	hooks := []hookSpec{
		// The prepare step must save the template before other hooks edit it.
		{name: "prepare-commit-msg", legacy: legacyPrepareScript, line: prepareHookLine, script: "#!/bin/sh\n" + prepareHookLine + "\n", placement: "right after its first line, before any other commands", wrapper: func(originalLine string) string {
			return "#!/bin/sh\n" + prepareHookLine + "\n" + originalLine
		}},
		{name: "commit-msg", legacy: legacyHookScript, line: mergedHookLine, script: "#!/bin/sh\n" + hookLine + "\n", placement: "as its last line, before any final exit", wrapper: func(originalLine string) string {
			return "#!/bin/sh\n" + originalLine + "\n" + mergedHookLine
		}},
	}
	conflict := false
	for i := range hooks {
		path, err := hookPath(repoDir, hooks[i].name)
		if err != nil {
			return err
		}
		hooks[i].path = path
		if hooks[i].state, hooks[i].executable, err = existingHook(path, hooks[i].script, hooks[i].legacy); err != nil {
			return err
		}
		conflict = conflict || hooks[i].state == hookOther || hooks[i].state == hookNotShell
	}
	if conflict {
		var b strings.Builder
		b.WriteString("existing Git hooks need manual integration; nothing was installed")
		for _, hook := range hooks {
			switch hook.state {
			case hookOther, hookLegacy:
				b.WriteString(integrationInstructions(hook.state, hook.path, hook.placement, hook.line, hook.script))
			case hookNotShell:
				suffix, err := unusedSuffix(hook.path)
				if err != nil {
					return err
				}
				original := hook.path + suffix
				fmt.Fprintf(&b, "\nrename %s to %s, because it is not a shell script", hook.path, original)
				fmt.Fprintf(&b, "\ncreate executable %s containing:\n%s", hook.path, hook.wrapper(`"$0`+suffix+`" "$@"`))
				if !hook.executable {
					fmt.Fprintf(&b, "\nmake %s executable", original)
				}
				continue
			case hookMissing:
				fmt.Fprintf(&b, "\ncreate executable %s containing:\n%s", hook.path, strings.TrimSuffix(hook.script, "\n"))
				continue
			case hookInstalled:
			}
			if !hook.executable {
				fmt.Fprintf(&b, "\nmake %s executable", hook.path)
			}
		}
		return errors.New(b.String())
	}
	for _, hook := range hooks {
		var err error
		if hook.state == hookLegacy {
			err = upgradeHook(hook.path, hook.legacy, hook.script)
		} else {
			err = installHook(hook.path, hook.script)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// unusedSuffix finds a name for the hook next to it, so renaming it overwrites nothing.
func unusedSuffix(path string) (string, error) {
	suffix := ".original"
	for i := 2; ; i++ {
		_, err := os.Lstat(path + suffix)
		if errors.Is(err, os.ErrNotExist) {
			return suffix, nil
		}
		if err != nil {
			return "", err
		}
		suffix = fmt.Sprintf(".original%d", i)
	}
}

func integrationInstructions(state hookState, path, placement, line, script string) string {
	if state == hookLegacy {
		return fmt.Sprintf("\nreplace the contents of %s with:\n%s", path, strings.TrimSuffix(script, "\n"))
	}
	return fmt.Sprintf("\nadd this line to %s %s, replacing any existing agentsview call there:\n%s", path, placement, line)
}

func upgradeHook(path, legacy, script string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if string(data) != legacy {
		return fmt.Errorf("%s changed during installation", path)
	}
	return writeHook(path, script)
}

func writeHook(path, script string) error {
	perm, err := hookPerm(path)
	if err != nil {
		return err
	}
	return atomicfile.WriteFile(path, []byte(script), atomicfile.WithPerm(perm), atomicfile.WithFollowLink())
}

// hookPerm keeps the hook's mode bits and ensures its owner can run it.
func hookPerm(path string) (os.FileMode, error) {
	info, err := os.Stat(path)
	if err != nil {
		return 0, err
	}
	return info.Mode().Perm() | 0o100, nil
}

type hookState int

const (
	hookMissing hookState = iota
	hookInstalled
	hookLegacy
	hookOther
	hookNotShell
)

func installHook(path, script string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o755)
	if errors.Is(err, os.ErrExist) {
		state, _, err := existingHook(path, script, "")
		if err != nil {
			return err
		}
		if state != hookInstalled {
			return fmt.Errorf("%s changed during installation", path)
		}
		perm, err := hookPerm(path)
		if err != nil {
			return err
		}
		return os.Chmod(path, perm)
	}
	if err != nil {
		return err
	}
	_, writeErr := file.WriteString(script)
	return errors.Join(writeErr, file.Close())
}

// existingHook reports whether the hook matches script and whether Git can run it.
func existingHook(path, script, legacy string) (hookState, bool, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return hookMissing, false, nil
	}
	if err != nil {
		return hookMissing, false, err
	}
	state := hookOther
	if string(data) == script {
		state = hookInstalled
	} else if legacy != "" && string(data) == legacy {
		state = hookLegacy
	} else if !isShellScript(data) {
		state = hookNotShell
	}
	return state, executable(path), nil
}

// isShellScript reports whether a line of POSIX shell code can be added to the hook.
func isShellScript(data []byte) bool {
	first, _, _ := bytes.Cut(data, []byte("\n"))
	interpreter, ok := bytes.CutPrefix(first, []byte("#!"))
	if !ok {
		// Git runs a text file without an interpreter line with sh.
		return !bytes.Contains(data, []byte{0})
	}
	for i, field := range strings.Fields(string(interpreter)) {
		name := strings.TrimSuffix(field[strings.LastIndexAny(field, `/\`)+1:], ".exe")
		if i == 0 && name == "env" || i > 0 && (strings.HasPrefix(field, "-") || strings.Contains(field, "=")) {
			continue
		}
		return slices.Contains([]string{"sh", "ash", "bash", "dash", "ksh", "mksh", "zsh"}, name)
	}
	return false
}
