package config

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"go.kenn.io/kit/secretref"

	"go.kenn.io/agentsview/internal/environ"
)

// readSettingSecretFile reads the secret a *_file setting names. The file must
// pass secretref's ownership and permission checks; trailing CR/LF is dropped.
// Errors name the setting, the path and the reason, never the contents.
func readSettingSecretFile(env environ.Env, setting, path string) (string, error) {
	file := strings.TrimSpace(path)
	// secretref expands ~/ to the process's home directory. Keep the rest of
	// the path as written, because cleaning ".." can change what a symlink
	// resolves to.
	if rest, ok := strings.CutPrefix(file, "~/"); ok && env != (environ.Env{}) {
		home, err := env.HomeDir()
		if err != nil {
			return "", fmt.Errorf("%s: determining home directory: %w", setting, err)
		}
		file = home + string(filepath.Separator) + rest
	}
	secret, err := secretref.Ref{File: file}.Resolve()
	if err != nil {
		if sourceErr, ok := errors.AsType[*secretref.SourceError](err); ok {
			return "", fmt.Errorf("%s: cannot use secret file %s: %s",
				setting, strings.TrimSpace(path), sourceErr.Reason)
		}
		return "", fmt.Errorf("%s: %w", setting, err)
	}
	return secret.Value, nil
}

// oneSecretSource rejects a secret configured through both keyA and keyB
// instead of picking one silently. Any nonempty value counts as set, matching
// how resolvers choose a source. section prefixes the error; top-level keys
// pass "".
func oneSecretSource(section, keyA, valueA, keyB, valueB string) error {
	if valueA != "" && valueB != "" {
		return errors.New(strings.TrimSpace(
			fmt.Sprintf("%s set only one of %s and %s", section, keyA, keyB)))
	}
	return nil
}
