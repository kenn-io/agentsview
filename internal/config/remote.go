package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/BurntSushi/toml"
	"go.kenn.io/agentsview/internal/pathutil"
)

// RemoteConfig selects a default server for supported reads.
type RemoteConfig struct {
	URL               string `toml:"url"`
	TokenFile         string `toml:"token_file"`
	AllowInsecureHTTP bool   `toml:"allow_insecure_http"`
	URLOrigin         string `toml:"-"`
	TokenOrigin       string `toml:"-"`
}

// LoadRemote reads only remote settings and does not open the credential file.
func LoadRemote() (RemoteConfig, error) {
	dataDir, err := ResolveDataDir()
	if err != nil {
		return RemoteConfig{}, err
	}
	cfg := Config{DataDir: dataDir}
	var file struct {
		Remote RemoteConfig `toml:"remote"`
	}
	data, err := os.ReadFile(cfg.configPath())
	if err != nil && !os.IsNotExist(err) {
		return RemoteConfig{}, fmt.Errorf("loading remote config: %w", err)
	}
	if err == nil {
		meta, err := toml.Decode(string(data), &file)
		if err != nil {
			return RemoteConfig{}, fmt.Errorf("loading remote config: %w", err)
		}
		// A misspelled key such as token_fil would otherwise send requests
		// without the intended credential.
		for _, key := range meta.Undecoded() {
			if key[0] == "remote" {
				return RemoteConfig{}, fmt.Errorf("%s: unknown config key; a value written here has no effect", key.String())
			}
		}
	}
	remote := file.Remote
	if remote.URL != "" {
		remote.URLOrigin = "[remote]"
	}
	if remote.TokenFile != "" {
		remote.TokenOrigin = "[remote] token_file"
	}
	base := filepath.Dir(cfg.configPath())
	// A whitespace-only override is unset, so the saved [remote] value stays
	// selected rather than an empty URL silently selecting the local archive.
	if value := strings.TrimSpace(os.Getenv("AGENTSVIEW_REMOTE_URL")); value != "" {
		remote.URL = value
		remote.URLOrigin = "AGENTSVIEW_REMOTE_URL"
	}
	if value := strings.TrimSpace(os.Getenv("AGENTSVIEW_REMOTE_TOKEN_FILE")); value != "" {
		remote.TokenFile = value
		remote.TokenOrigin = "AGENTSVIEW_REMOTE_TOKEN_FILE"
		base, err = os.Getwd()
		if err != nil {
			return RemoteConfig{}, err
		}
	}
	if remote.TokenFile != "" {
		remote.TokenFile, err = pathutil.ExpandHome(remote.TokenFile)
		if err != nil {
			return RemoteConfig{}, errors.New("expanding remote token file")
		}
		if !filepath.IsAbs(remote.TokenFile) {
			remote.TokenFile = filepath.Join(base, remote.TokenFile)
		}
	}
	remote.URL = strings.TrimSpace(remote.URL)
	return remote, nil
}

// Validate checks the selected remote's URL without opening credentials.
func (c RemoteConfig) Validate() error {
	if c.URL == "" {
		if strings.TrimSpace(c.TokenFile) != "" {
			return errors.New("[remote] token_file requires url")
		}
		return nil
	}
	u, err := url.Parse(c.URL)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return errors.New("[remote] url must be an http or https URL with a host")
	}
	if u.User != nil {
		return errors.New("[remote] url must not contain credentials")
	}
	if u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return errors.New("[remote] url must not contain query or fragment")
	}
	if u.Scheme == "http" && !c.AllowInsecureHTTP && !isLoopbackHost(u.Hostname()) {
		return errors.New("[remote] url requires https or allow_insecure_http = true")
	}
	return nil
}

// ReadToken applies the common secret-file safety policy to this target.
func (c RemoteConfig) ReadToken() (string, error) {
	if c.TokenFile == "" {
		return strings.TrimSpace(os.Getenv("AGENTSVIEW_SERVER_TOKEN")), nil
	}
	token, err := readSettingSecretFile(c.TokenOrigin, c.TokenFile)
	if err != nil {
		return "", fmt.Errorf("%s: cannot use secret file; check ownership and permissions", c.TokenOrigin)
	}
	return token, nil
}
