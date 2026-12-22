// Package environ passes environment variables to code as a value, so a test
// can supply its own instead of changing the process environment, which every
// test in the process shares.
package environ

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

// Env is a source of environment variables. The zero value reads the process
// environment.
type Env struct {
	fixed *map[string]string
}

// Of returns an environment that holds exactly vars.
func Of(vars map[string]string) Env {
	fixed := make(map[string]string, len(vars))
	for name, value := range vars {
		fixed[key(name)] = value
	}
	return Env{fixed: &fixed}
}

// With returns a copy of e in which name is set to value.
func (e Env) With(name, value string) Env {
	vars := map[string]string{}
	for _, entry := range e.Environ() {
		if entryName, entryValue, ok := cut(entry); ok {
			vars[key(entryName)] = entryValue
		}
	}
	vars[key(name)] = value
	return Env{fixed: &vars}
}

// Lookup returns the variable's value and whether it is set.
func (e Env) Lookup(name string) (string, bool) {
	if e.fixed == nil {
		return os.LookupEnv(name)
	}
	value, ok := (*e.fixed)[key(name)]
	return value, ok
}

// Get returns the variable's value, or "" when it is not set.
func (e Env) Get(name string) string {
	value, _ := e.Lookup(name)
	return value
}

// Environ returns the variables as "name=value" entries, for a child process.
func (e Env) Environ() []string {
	if e.fixed == nil {
		return os.Environ()
	}
	entries := make([]string, 0, len(*e.fixed))
	for _, name := range slices.Sorted(maps.Keys(*e.fixed)) {
		entries = append(entries, name+"="+(*e.fixed)[name])
	}
	return entries
}

// HomeDir returns the user's home directory, as os.UserHomeDir does.
func (e Env) HomeDir() (string, error) {
	if e.fixed == nil {
		return os.UserHomeDir()
	}
	name := "HOME"
	if runtime.GOOS == "windows" {
		name = "USERPROFILE"
	}
	if home := e.Get(name); home != "" {
		return home, nil
	}
	return "", errors.New(name + " is not defined")
}

// ConfigDir returns the user's configuration directory, as os.UserConfigDir
// does.
func (e Env) ConfigDir() (string, error) {
	if e.fixed == nil {
		return os.UserConfigDir()
	}
	switch runtime.GOOS {
	case "windows":
		if dir := e.Get("AppData"); dir != "" {
			return dir, nil
		}
		return "", errors.New("%AppData% is not defined")
	case "darwin":
		home, err := e.HomeDir()
		if err != nil {
			return "", err
		}
		return filepath.Join(home, "Library", "Application Support"), nil
	default:
		if dir := e.Get("XDG_CONFIG_HOME"); dir != "" {
			if !filepath.IsAbs(dir) {
				return "", errors.New("path in $XDG_CONFIG_HOME is relative")
			}
			return dir, nil
		}
		home, err := e.HomeDir()
		if err != nil {
			return "", err
		}
		return filepath.Join(home, ".config"), nil
	}
}

// key returns the form of a variable name that identifies it. Windows ignores
// case in variable names.
func key(name string) string {
	if runtime.GOOS == "windows" {
		return strings.ToUpper(name)
	}
	return name
}

func cut(entry string) (name, value string, ok bool) {
	// Windows keeps per-drive directories in entries such as "=C:=C:\dir".
	for i := 1; i < len(entry); i++ {
		if entry[i] == '=' {
			return entry[:i], entry[i+1:], true
		}
	}
	return "", "", false
}

type contextKey struct{}

// NewContext returns a context that carries e.
func NewContext(ctx context.Context, e Env) context.Context {
	return context.WithValue(ctx, contextKey{}, e)
}

// FromContext returns the environment ctx carries, or the process environment.
func FromContext(ctx context.Context) Env {
	e, _ := ctx.Value(contextKey{}).(Env)
	return e
}
