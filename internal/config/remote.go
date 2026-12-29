package config

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/BurntSushi/toml"
	"go.kenn.io/agentsview/internal/environ"
	"go.kenn.io/agentsview/internal/pathutil"
)

// RemoteConfig selects a default server for supported reads.
type RemoteConfig struct {
	env environ.Env

	URL                string   `toml:"url"`
	Token              string   `toml:"token,omitempty" json:"-"`
	TokenFile          string   `toml:"token_file,omitempty"`
	TokenEnv           string   `toml:"token_env,omitempty"`
	CredentialProvider []string `toml:"credential_provider,omitempty"`
	Certificate        string   `toml:"certificate,omitempty"`
	AllowInsecure      bool     `toml:"allow_insecure,omitempty"`
	AllowInsecureHTTP  bool     `toml:"allow_insecure_http,omitempty"`
	URLOrigin          string   `toml:"-"`
	TokenOrigin        string   `toml:"-"`
}

func decodeSavedRemote(data []byte, readErr error) (RemoteConfig, error) {
	if os.IsNotExist(readErr) {
		return RemoteConfig{}, nil
	}
	if readErr != nil {
		return RemoteConfig{}, fmt.Errorf("loading remote config: %w", readErr)
	}
	var file struct {
		Remote RemoteConfig `toml:"remote"`
	}
	meta, err := toml.Decode(string(data), &file)
	if err != nil {
		return RemoteConfig{}, fmt.Errorf("loading remote config: %w", err)
	}
	// A misspelled key such as token_fil would otherwise send requests
	// without the intended credential.
	for _, key := range meta.Undecoded() {
		if strings.EqualFold(key[0], "remote") {
			return RemoteConfig{}, fmt.Errorf("%s: unknown config key; a value written here has no effect", key.String())
		}
	}
	file.Remote.URL = strings.TrimSpace(file.Remote.URL)
	file.Remote.TokenFile = strings.TrimSpace(file.Remote.TokenFile)
	return file.Remote, nil
}

// SavedRemote returns the settings as saved, before environment overrides
// and path expansion. It never opens a token file or runs a helper.
func (c *Config) SavedRemote(ctx context.Context) (RemoteConfig, error) {
	if err := ctx.Err(); err != nil {
		return RemoteConfig{}, err
	}
	remote, err := decodeSavedRemote(readSharedFile(c.configPath()))
	if err != nil {
		return RemoteConfig{}, err
	}
	return remote, remote.Validate()
}

// ReplaceRemote writes a validated client target, or removes it for nil.
// Replacing the whole table prevents a new server inheriting old credentials.
func (c *Config) ReplaceRemote(ctx context.Context, remote *RemoteConfig) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if remote != nil {
		if err := c.migrateJSONToTOML(); err != nil {
			return err
		}
	}
	private := remote != nil && remote.Token != ""
	return c.withConfigLock(func() error {
		return c.editConfigFile(private, func(doc map[string]any) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			if remote != nil {
				setConfigKey(doc, "remote", *remote)
			} else {
				maps.DeleteFunc(doc, func(key string, _ any) bool { return strings.EqualFold(key, "remote") })
			}
			return nil
		})
	})
}

// LoadRemote reads only remote settings and does not open the credential file.
func (l Loader) LoadRemote() (RemoteConfig, error) {
	override, set := l.env.Lookup("AGENTSVIEW_REMOTE_URL")
	if set && override == "" {
		return RemoteConfig{}, nil
	}
	dataDir, err := l.ResolveDataDir()
	if err != nil {
		return RemoteConfig{}, err
	}
	cfg := Config{env: l.env, DataDir: dataDir}
	remote, err := decodeSavedRemote(readSharedFile(cfg.configPath()))
	if err != nil {
		return RemoteConfig{}, err
	}
	remote.env = l.env
	if remote.URL != "" {
		remote.URLOrigin = "[remote]"
	}
	if remote.TokenFile != "" {
		remote.TokenOrigin = "[remote] token_file"
	}
	base := filepath.Dir(cfg.configPath())
	// A whitespace-only override is unset, so the saved [remote] value stays
	// selected rather than an empty URL silently selecting the local archive.
	if value := strings.TrimSpace(override); value != "" {
		remote.URL = value
		remote.URLOrigin = "AGENTSVIEW_REMOTE_URL"
	}
	if value := strings.TrimSpace(l.env.Get("AGENTSVIEW_REMOTE_TOKEN_FILE")); value != "" {
		// Check the saved sources before replacing them with the environment file.
		if err := remote.validateSources(); err != nil {
			return RemoteConfig{}, err
		}
		remote.Token, remote.TokenEnv, remote.CredentialProvider = "", "", nil
		remote.TokenFile = value
		remote.TokenOrigin = "AGENTSVIEW_REMOTE_TOKEN_FILE"
		base, err = os.Getwd()
		if err != nil {
			return RemoteConfig{}, err
		}
	}
	if remote.TokenFile != "" {
		remote.TokenFile, err = pathutil.ExpandHomeIn(l.env, remote.TokenFile)
		if err != nil {
			return RemoteConfig{}, errors.New("expanding remote token file")
		}
		if !filepath.IsAbs(remote.TokenFile) {
			remote.TokenFile = filepath.Join(base, remote.TokenFile)
		}
	}
	return remote, nil
}

var remoteEnvName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func (c RemoteConfig) validateSources() error {
	sources := 0
	for _, set := range []bool{c.Token != "", strings.TrimSpace(c.TokenFile) != "", c.TokenEnv != "", c.CredentialProvider != nil} {
		if set {
			sources++
		}
	}
	if sources > 1 {
		return errors.New("[remote] set only one of token, token_file, token_env and credential_provider")
	}
	if c.Token != "" && strings.TrimSpace(c.Token) == "" {
		return errors.New("[remote] token must not be blank")
	}
	if c.TokenEnv != "" && !remoteEnvName.MatchString(c.TokenEnv) {
		return errors.New("[remote] token_env must be an environment variable name")
	}
	if c.CredentialProvider != nil {
		if len(c.CredentialProvider) == 0 || strings.TrimSpace(c.CredentialProvider[0]) == "" {
			return errors.New("[remote] credential_provider requires an executable")
		}
		for _, arg := range c.CredentialProvider {
			if strings.ContainsRune(arg, 0) {
				return errors.New("[remote] credential_provider contains a NUL byte")
			}
		}
	}
	return nil
}

// Validate checks a client target without opening files or running a helper.
func (c RemoteConfig) Validate() error {
	_, _, err := c.Endpoint()
	return err
}

// Endpoint validates the saved target and returns its URL and optional trust roots.
func (c RemoteConfig) Endpoint() (*url.URL, *x509.CertPool, error) {
	if err := c.validateSources(); err != nil {
		return nil, nil, err
	}
	if c.URL == "" {
		if c.Token != "" || c.TokenEnv != "" || c.TokenFile != "" || c.CredentialProvider != nil || c.Certificate != "" {
			return nil, nil, errors.New("[remote] authentication or certificate requires url")
		}
		return nil, nil, nil
	}
	u, err := validateEndpoint("[remote] url", "allow_insecure", c.URL, c.AllowInsecure || c.AllowInsecureHTTP, false)
	if err != nil {
		return nil, nil, err
	}
	if c.Certificate != "" && u.Scheme != "https" {
		return nil, nil, errors.New("[remote] certificate requires an HTTPS URL")
	}
	roots, err := c.certificatePool()
	return u, roots, err
}

// certificatePool builds a private trust store for this server. pem.Decode
// skips malformed input before a valid block, so check each boundary too.
func (c RemoteConfig) certificatePool() (*x509.CertPool, error) {
	if c.Certificate == "" {
		return nil, nil
	}
	pool := x509.NewCertPool()
	data := bytes.TrimSpace([]byte(c.Certificate))
	for {
		block, rest := pem.Decode(data)
		if block == nil || block.Type != "CERTIFICATE" || len(block.Headers) != 0 ||
			!bytes.HasPrefix(data, []byte("-----BEGIN CERTIFICATE-----")) ||
			bytes.Count(data[:len(data)-len(rest)], []byte("-----BEGIN ")) != 1 {
			return nil, errors.New("[remote] certificate must contain only PEM certificates")
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, errors.New("[remote] invalid certificate")
		}
		pool.AddCert(cert)
		data = bytes.TrimSpace(rest)
		if len(data) == 0 {
			return pool, nil
		}
	}
}

// ReadServerToken resolves static credentials only. A nonempty override takes
// precedence over every configured source, including a helper.
func (c RemoteConfig) ReadServerToken(tokenFile string) (string, error) {
	if strings.TrimSpace(tokenFile) != "" {
		return readSettingSecretFile(c.env, "--server-token-file", tokenFile)
	}
	if token := strings.TrimSpace(c.env.Get("AGENTSVIEW_SERVER_TOKEN")); token != "" {
		return token, nil
	}
	switch {
	case c.TokenFile != "":
		return readSettingSecretFile(c.env, c.TokenOrigin, c.TokenFile)
	case c.TokenEnv != "":
		token := strings.TrimSpace(c.env.Get(c.TokenEnv))
		if token == "" {
			return "", errors.New("[remote] token_env refers to an unset or empty variable")
		}
		return token, nil
	default:
		return strings.TrimSpace(c.Token), nil
	}
}
