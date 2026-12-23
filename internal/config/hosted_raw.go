package config

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"

	"go.kenn.io/agentsview/internal/environ"
)

// RawSyncConfig selects workstation behavior while raw capture uploads sources.
type RawSyncConfig struct {
	env environ.Env // set by Config.shareEnv

	Hosted            bool   `toml:"hosted" json:"hosted"`
	Upload            bool   `toml:"upload" json:"upload,omitempty"`
	Server            string `toml:"server" json:"server,omitempty"`
	DeviceID          string `toml:"device_id" json:"device_id,omitempty"`
	CredentialFile    string `toml:"credential_file" json:"-"`
	AllowInsecureHTTP bool   `toml:"allow_insecure_http" json:"allow_insecure_http,omitempty"`
}

// ErrHostedRawMode identifies local work refused by the hosted raw setting.
var ErrHostedRawMode = errors.New("local archive writes and derivation are disabled by [raw_sync] hosted. Use source raw watch or source raw backfill to keep uploading. Disable hosted mode to resume local writes")

// ErrRawSyncHostedEnv reports an AGENTSVIEW_RAW_SYNC_HOSTED value that is not
// a boolean.
var ErrRawSyncHostedEnv = errors.New("AGENTSVIEW_RAW_SYNC_HOSTED must be a boolean")

// ErrRawSyncConfig identifies invalid settings in the recognized raw_sync section.
var ErrRawSyncConfig = errors.New("invalid raw_sync configuration")

// ErrRawSyncCredentialFile identifies failures reading [raw_sync] credential_file.
var ErrRawSyncCredentialFile = errors.New("invalid raw_sync credential_file")

type rawSyncConfigError string

func (e rawSyncConfigError) Error() string        { return string(e) }
func (e rawSyncConfigError) Is(target error) bool { return target == ErrRawSyncConfig }

// HostedRawMode disables local derivation without changing archive custody.
func (c Config) HostedRawMode() bool { return c.RawSync.Hosted }

// RawSyncUploadEnabled reports whether the daemon should run hosted raw capture
// and upload in the background.
func (c Config) RawSyncUploadEnabled() bool { return c.RawSync.Upload }

// ResolveCredential returns the raw-sync device credential from
// AGENTSVIEW_RAW_SYNC_CREDENTIAL when set, or from [raw_sync] credential_file.
// Returns "", nil when neither source is configured.
func (r RawSyncConfig) ResolveCredential() (string, error) {
	if env := r.env.Get("AGENTSVIEW_RAW_SYNC_CREDENTIAL"); env != "" {
		return env, nil
	}
	file := strings.TrimSpace(r.CredentialFile)
	if file == "" {
		return "", nil
	}
	secret, err := readSettingSecretFile(r.env, "[raw_sync] credential_file", file)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrRawSyncCredentialFile, err)
	}
	return secret, nil
}

// decodeRawSyncValue validates the decoded [raw_sync] TOML value without
// echoing rejected values in error messages.
func decodeRawSyncValue(value any) (RawSyncConfig, error) {
	if value == nil {
		return RawSyncConfig{}, nil
	}
	table, ok := value.(map[string]any)
	if !ok {
		return RawSyncConfig{}, rawSyncConfigError("raw_sync must be a table")
	}
	keys := make([]string, 0, len(table))
	for k := range table {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	var cfg RawSyncConfig
	for _, k := range keys {
		switch k {
		case "hosted":
			v, ok := table[k].(bool)
			if !ok {
				return RawSyncConfig{}, rawSyncConfigError("raw_sync.hosted must be a boolean")
			}
			cfg.Hosted = v
		case "upload":
			v, ok := table[k].(bool)
			if !ok {
				return RawSyncConfig{}, rawSyncConfigError("raw_sync.upload must be a boolean")
			}
			cfg.Upload = v
		case "allow_insecure_http":
			v, ok := table[k].(bool)
			if !ok {
				return RawSyncConfig{}, rawSyncConfigError("raw_sync.allow_insecure_http must be a boolean")
			}
			cfg.AllowInsecureHTTP = v
		case "server":
			v, ok := table[k].(string)
			if !ok {
				return RawSyncConfig{}, rawSyncConfigError("raw_sync.server must be a string")
			}
			cfg.Server = strings.TrimSpace(v)
		case "device_id":
			v, ok := table[k].(string)
			if !ok {
				return RawSyncConfig{}, rawSyncConfigError("raw_sync.device_id must be a string")
			}
			cfg.DeviceID = strings.TrimSpace(v)
		case "credential_file":
			v, ok := table[k].(string)
			if !ok {
				return RawSyncConfig{}, rawSyncConfigError("raw_sync.credential_file must be a string")
			}
			cfg.CredentialFile = strings.TrimSpace(v)
		case "credential":
			return RawSyncConfig{}, rawSyncConfigError(
				"raw_sync.credential is not supported; use raw_sync.credential_file or AGENTSVIEW_RAW_SYNC_CREDENTIAL",
			)
		default:
			return RawSyncConfig{}, rawSyncConfigError(
				"raw_sync." + k + " is an unknown config key",
			)
		}
	}
	return cfg, nil
}

// hostedRawEnv returns the AGENTSVIEW_RAW_SYNC_HOSTED override and whether it
// is set. An unparsable value returns ErrRawSyncHostedEnv.
func hostedRawEnv(env environ.Env) (hosted, set bool, err error) {
	v := env.Get("AGENTSVIEW_RAW_SYNC_HOSTED")
	if v == "" {
		return false, false, nil
	}
	hosted, err = strconv.ParseBool(v)
	if err != nil {
		return false, true, ErrRawSyncHostedEnv
	}
	return hosted, true, nil
}

// LoadHostedRawMode reads only [raw_sync] hosted and AGENTSVIEW_RAW_SYNC_HOSTED
// from the normal read-only config location. One-shot capture uses it to refuse
// local derivation before loading pricing or touching capture state.
func (l Loader) LoadHostedRawMode() (bool, error) {
	envHosted, envSet, envErr := hostedRawEnv(l.env)

	data, found, fileErr := readCaptureConfigData(l.env)
	if fileErr != nil {
		if envSet && envErr == nil && envHosted {
			return true, nil
		}
		return false, fileErr
	}

	var fileCfg RawSyncConfig
	if found {
		var file struct {
			RawSync any `toml:"raw_sync"`
		}
		if _, err := toml.Decode(string(data), &file); err != nil {
			if envSet && envErr == nil && envHosted {
				return true, nil
			}
			return false, fmt.Errorf("parsing config: %w", err)
		}
		var err error
		fileCfg, err = decodeRawSyncValue(file.RawSync)
		if err != nil {
			return false, err
		}
	}

	if envErr != nil {
		return false, envErr
	}
	if envSet {
		return envHosted, nil
	}
	return fileCfg.Hosted, nil
}
