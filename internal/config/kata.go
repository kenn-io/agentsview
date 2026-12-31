package config

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"go.kenn.io/agentsview/internal/environ"
)

const (
	DefaultKataProject = "agentsview"
	DefaultKataActor   = "agentsview"
	DefaultKataTimeout = 10 * time.Second
)

// KataConfig configures the optional Kata spoke connection. TokenEnv names
// the environment variable holding the bearer token, or TokenFile names a
// private file holding it; the token is not stored in config.toml.
type KataConfig struct {
	env environ.Env // set by Config.shareEnv

	Enabled       bool          `json:"-" toml:"enabled"`
	Endpoint      string        `json:"-" toml:"endpoint"`
	TokenEnv      string        `json:"-" toml:"token_env"`
	TokenFile     string        `json:"-" toml:"token_file"`
	Project       string        `json:"-" toml:"project"`
	Actor         string        `json:"-" toml:"actor"`
	AllowInsecure bool          `json:"-" toml:"allow_insecure"`
	Timeout       time.Duration `json:"-" toml:"timeout"`

	// token holds the bearer token read from TokenFile.
	token string
}

// FileToken returns the bearer token read from TokenFile when the section
// loaded, or "" when TokenFile is unset.
func (c KataConfig) FileToken() string { return c.token }

// Env returns the environment that holds the variable TokenEnv names.
func (c KataConfig) Env() environ.Env { return c.env }

// resolveKataSecrets validates the section and, when it is enabled, reads
// token_file.
func resolveKataSecrets(c *KataConfig) error {
	if err := c.Validate(); err != nil {
		return err
	}
	if !c.Enabled || strings.TrimSpace(c.TokenFile) == "" {
		return nil
	}
	token, err := readSettingSecretFile(c.env, "[kata] token_file", c.TokenFile)
	if err != nil {
		return err
	}
	c.token = token
	return nil
}

func defaultKataConfig() KataConfig {
	return KataConfig{Project: DefaultKataProject, Actor: DefaultKataActor, Timeout: DefaultKataTimeout}
}

// Validate checks the enabled connection's transport settings.
func (c KataConfig) Validate() error {
	if !c.Enabled {
		return nil
	}
	if strings.TrimSpace(c.Project) == "" {
		return errors.New("[kata] project must be non-empty")
	}
	if c.Timeout <= 0 {
		return errors.New("[kata] timeout must be positive")
	}
	if err := oneSecretSource("[kata]", "token_env", c.TokenEnv,
		"token_file", c.TokenFile); err != nil {
		return err
	}
	endpoint := strings.TrimSpace(c.Endpoint)
	if endpoint == "" {
		return nil
	}
	u, err := validateEndpoint("[kata] endpoint", "allow_insecure", endpoint, c.AllowInsecure, true)
	if err != nil {
		return err
	}
	if u.Scheme == "https" && strings.TrimSpace(c.TokenEnv) == "" && strings.TrimSpace(c.TokenFile) == "" {
		return errors.New("[kata] token_env or token_file is required for https endpoints")
	}
	return nil
}

// validateEndpoint applies the endpoint rules Kata and [remote] share: no URL
// credentials, query or fragment; an http(s) host, with plaintext http only to
// loopback unless insecureKey is set; and unix:///absolute/path when allowUnix.
// Errors name the endpoint only through RedactedEndpoint.
func validateEndpoint(label, insecureKey, endpoint string, allowInsecure, allowUnix bool) (*url.URL, error) {
	schemes := "https:// or http://"
	if allowUnix {
		schemes = "unix://, " + schemes
	}
	u, err := url.Parse(endpoint)
	if err != nil {
		return nil, fmt.Errorf("%s %q must be %s", label, RedactedEndpoint(endpoint), schemes)
	}
	if u.User != nil {
		return nil, fmt.Errorf("%s must not contain URL credentials", label)
	}
	if u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.Contains(endpoint, "#") {
		return nil, fmt.Errorf("%s must not contain a query or fragment", label)
	}
	switch {
	case u.Scheme == "unix" && allowUnix:
		if u.Host != "" || !strings.HasPrefix(u.Path, "/") {
			return nil, fmt.Errorf("%s must be unix:///absolute/path", label)
		}
	case u.Scheme != "https" && u.Scheme != "http":
		return nil, fmt.Errorf("%s %q must be %s", label, RedactedEndpoint(endpoint), schemes)
	case u.Hostname() == "":
		return nil, fmt.Errorf("%s %q has no host", label, RedactedEndpoint(endpoint))
	case u.Scheme == "http" && !allowInsecure && !isLoopbackHost(u.Hostname()):
		return nil, fmt.Errorf("%s %q uses plaintext http to a non-loopback host; use https or set %s = true", label, RedactedEndpoint(endpoint), insecureKey)
	}
	return u, nil
}

func isLoopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// HasPGPushTarget reports whether any resolved PostgreSQL target has a URL.
// Failed target resolution counts as a target so hub eligibility fails closed.
func (c *Config) HasPGPushTarget() bool {
	targets, err := c.ResolvePGTargets()
	if err != nil {
		return true
	}
	for _, target := range targets {
		if strings.TrimSpace(target.Config.URL) != "" {
			return true
		}
	}
	return false
}

// mergeKataTOML keeps defaults for keys omitted from the file.
func mergeKataTOML(dst *KataConfig, src KataConfig, meta toml.MetaData) {
	if meta.IsDefined("kata", "enabled") {
		dst.Enabled = src.Enabled
	}
	if meta.IsDefined("kata", "endpoint") {
		dst.Endpoint = strings.TrimSpace(src.Endpoint)
	}
	if meta.IsDefined("kata", "token_env") {
		dst.TokenEnv = strings.TrimSpace(src.TokenEnv)
	}
	if meta.IsDefined("kata", "token_file") {
		dst.TokenFile = strings.TrimSpace(src.TokenFile)
	}
	if meta.IsDefined("kata", "project") {
		dst.Project = strings.TrimSpace(src.Project)
	}
	if meta.IsDefined("kata", "actor") {
		dst.Actor = strings.TrimSpace(src.Actor)
	}
	if meta.IsDefined("kata", "allow_insecure") {
		dst.AllowInsecure = src.AllowInsecure
	}
	if meta.IsDefined("kata", "timeout") {
		dst.Timeout = src.Timeout
	}
}
