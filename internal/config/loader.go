package config

import (
	"flag"

	"github.com/spf13/pflag"

	"go.kenn.io/agentsview/internal/environ"
)

// Loader loads configuration from one environment.
type Loader struct {
	env environ.Env
}

// From returns a Loader that reads env. The package-level functions below load
// from the process environment.
func From(env environ.Env) Loader { return Loader{env: env} }

// Env returns the environment the config was loaded from.
func (c *Config) Env() environ.Env { return c.env }

// Default is Loader.Default for the process environment.
func Default() (Config, error) {
	return Loader{}.Default()
}

// Load is Loader.Load for the process environment.
func Load(fs *flag.FlagSet) (Config, error) {
	return Loader{}.Load(fs)
}

// LoadPFlags is Loader.LoadPFlags for the process environment.
func LoadPFlags(fs *pflag.FlagSet) (Config, error) {
	return Loader{}.LoadPFlags(fs)
}

// LoadSettingsRestartConfig is Loader.LoadSettingsRestartConfig for the process environment.
func LoadSettingsRestartConfig(current Config, fs *pflag.FlagSet) (Config, error) {
	return Loader{}.LoadSettingsRestartConfig(current, fs)
}

// LoadPFlagsFor is Loader.LoadPFlagsFor for the process environment.
func LoadPFlagsFor(fs *pflag.FlagSet, scope ValidationScope) (Config, error) {
	return Loader{}.LoadPFlagsFor(fs, scope)
}

// LoadRemoteServePFlags is Loader.LoadRemoteServePFlags for the process environment.
func LoadRemoteServePFlags(fs *pflag.FlagSet) (Config, error) {
	return Loader{}.LoadRemoteServePFlags(fs)
}

// LoadMinimal is Loader.LoadMinimal for the process environment.
func LoadMinimal() (Config, error) {
	return Loader{}.LoadMinimal()
}

// LoadMinimalFor is Loader.LoadMinimalFor for the process environment.
func LoadMinimalFor(scope ValidationScope) (Config, error) {
	return Loader{}.LoadMinimalFor(scope)
}

// LoadReadOnly is Loader.LoadReadOnly for the process environment.
func LoadReadOnly() (Config, error) {
	return Loader{}.LoadReadOnly()
}

// LoadReadOnlyFor is Loader.LoadReadOnlyFor for the process environment.
func LoadReadOnlyFor(scope ValidationScope) (Config, error) {
	return Loader{}.LoadReadOnlyFor(scope)
}

// LoadReadOnlyAt is Loader.LoadReadOnlyAt for the process environment.
func LoadReadOnlyAt(dataDir string) (Config, error) {
	return Loader{}.LoadReadOnlyAt(dataDir)
}

// HasDataDirOverride reports whether the process environment sets the data directory.
func HasDataDirOverride() bool {
	return dataDirFromEnv(environ.Env{}) != ""
}

// ResolveDataDir is Loader.ResolveDataDir for the process environment.
func ResolveDataDir() (string, error) {
	return Loader{}.ResolveDataDir()
}

// LoadCapture is Loader.LoadCapture for the process environment.
func LoadCapture() (CaptureConfig, error) {
	return Loader{}.LoadCapture()
}

// LoadHostedRawMode is Loader.LoadHostedRawMode for the process environment.
func LoadHostedRawMode() (bool, error) {
	return Loader{}.LoadHostedRawMode()
}

// LoadRemote is Loader.LoadRemote for the process environment.
func LoadRemote() (RemoteConfig, error) {
	return Loader{}.LoadRemote()
}

// DeploymentMode is Loader.DeploymentMode for the process environment.
func DeploymentMode() (mode string, set bool, err error) {
	return Loader{}.DeploymentMode()
}

// T3StateDBPath is Loader.T3StateDBPath for the process environment.
func T3StateDBPath() string {
	return Loader{}.T3StateDBPath()
}
