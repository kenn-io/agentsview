package gittrailer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"go.kenn.io/agentsview/internal/shellquote"
	"go.kenn.io/kit/atomicfile"
	gitcmd "go.kenn.io/kit/git/cmd"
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
		name, line, script, oldScript, path string
		// placement says where line goes in an existing hook.
		placement  string
		state      hookState
		executable bool
	}
	hooks := []hookSpec{
		// The prepare step must save the template before other hooks edit it.
		{name: "prepare-commit-msg", line: prepareHookLine, script: "#!/bin/sh\n" + prepareHookLine + "\n", oldScript: `#!/bin/sh` + "\n" + `if command -v agentsview >/dev/null 2>&1; then agentsview git-trailer-prepare "$@" || :; fi` + "\n", placement: "right after its first line, before any other commands"},
		{name: "commit-msg", line: mergedHookLine, script: "#!/bin/sh\n" + hookLine + "\n", oldScript: `#!/bin/sh` + "\n" + `if command -v agentsview >/dev/null 2>&1; then agentsview git-trailer "$1" || :; fi` + "\n", placement: "as its last line, before any final exit"},
	}
	conflict := false
	for i := range hooks {
		path, err := hookPath(repoDir, hooks[i].name)
		if err != nil {
			return err
		}
		hooks[i].path = path
		if hooks[i].state, hooks[i].executable, err = existingHook(path, hooks[i].script, hooks[i].oldScript); err != nil {
			return err
		}
		conflict = conflict || hooks[i].state == hookOther
	}
	if conflict {
		var b strings.Builder
		b.WriteString("existing Git hooks need manual integration; nothing was installed. If a hook already calls agentsview, replace that call instead of adding another.")
		for _, hook := range hooks {
			switch hook.state {
			case hookOther:
				fmt.Fprintf(&b, "\nadd this line to %s %s, replacing any existing agentsview call there:\n%s", hook.path, hook.placement, hook.line)
			case hookMissing:
				fmt.Fprintf(&b, "\ncreate executable %s containing:\n%s", hook.path, strings.TrimSuffix(hook.script, "\n"))
				continue
			case hookLegacy:
				fmt.Fprintf(&b, "\nreplace the contents of %s with:\n%s", hook.path, strings.TrimSuffix(hook.script, "\n"))
			case hookInstalled:
			}
			if !hook.executable {
				fmt.Fprintf(&b, "\nmake %s executable", hook.path)
			}
		}
		return errors.New(b.String())
	}
	for _, hook := range hooks {
		if hook.state == hookLegacy {
			if err := upgradeHook(hook.path, hook.script, hook.oldScript); err != nil {
				return err
			}
			continue
		}
		if err := installHook(hook.path, hook.script, hook.oldScript); err != nil {
			return err
		}
	}
	return nil
}

func upgradeHook(path, script, oldScript string) error {
	file, err := os.CreateTemp(filepath.Dir(path), ".agentsview-hook-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, writeErr := file.WriteString(script)
	if writeErr == nil {
		writeErr = file.Chmod(0o755)
	}
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return err
	}
	state, _, err := existingHook(path, script, oldScript)
	if err != nil {
		return err
	}
	if state != hookLegacy {
		return fmt.Errorf("%s changed during installation", path)
	}
	return atomicfile.Replace(file.Name(), path)
}

type hookState int

const (
	hookMissing hookState = iota
	hookInstalled
	hookLegacy
	hookOther
)

func installHook(path, script, oldScript string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o755)
	if errors.Is(err, os.ErrExist) {
		state, _, err := existingHook(path, script, oldScript)
		if err != nil {
			return err
		}
		if state != hookInstalled {
			return fmt.Errorf("%s changed during installation", path)
		}
		return os.Chmod(path, 0o755)
	}
	if err != nil {
		return err
	}
	_, writeErr := file.WriteString(script)
	return errors.Join(writeErr, file.Close())
}

// existingHook recognizes only complete scripts generated by this installer.
func existingHook(path, script, oldScript string) (hookState, bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return hookMissing, false, nil
	}
	if err != nil {
		return hookMissing, false, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return hookOther, executable(path), nil
	}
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
	} else if string(data) == oldScript {
		state = hookLegacy
	}
	return state, executable(path), nil
}
