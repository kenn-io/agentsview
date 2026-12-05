package config

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"

	"github.com/BurntSushi/toml"
)

// RawSyncConfig selects workstation behavior while raw capture uploads sources.
type RawSyncConfig struct {
	Hosted bool `toml:"hosted" json:"hosted"`
}

// ErrHostedRawMode identifies local work refused by the hosted raw setting.
var ErrHostedRawMode = errors.New("local archive writes and derivation are disabled by [raw_sync] hosted. Use source raw watch or source raw backfill to keep uploading. Disable hosted mode to resume local writes")

// ErrRawSyncHostedEnv reports an AGENTSVIEW_RAW_SYNC_HOSTED value that is not
// a boolean.
var ErrRawSyncHostedEnv = errors.New("AGENTSVIEW_RAW_SYNC_HOSTED must be a boolean")

// ErrRawSyncConfig identifies invalid settings in the recognized raw_sync section.
var ErrRawSyncConfig = errors.New("invalid raw_sync configuration")

type rawSyncConfigError string

func (e rawSyncConfigError) Error() string        { return string(e) }
func (e rawSyncConfigError) Is(target error) bool { return target == ErrRawSyncConfig }

// HostedRawMode disables local derivation without changing archive custody.
func (c Config) HostedRawMode() bool { return c.RawSync.Hosted }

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
		if k != "hosted" {
			return RawSyncConfig{}, rawSyncConfigError(
				"raw_sync." + k + " is an unknown config key. Use raw_sync.hosted",
			)
		}
		hosted, ok := table[k].(bool)
		if !ok {
			return RawSyncConfig{}, rawSyncConfigError("raw_sync.hosted must be a boolean")
		}
		cfg.Hosted = hosted
	}
	return cfg, nil
}

// hostedRawEnv returns the AGENTSVIEW_RAW_SYNC_HOSTED override and whether it
// is set. An unparsable value returns ErrRawSyncHostedEnv.
func hostedRawEnv() (hosted, set bool, err error) {
	v := os.Getenv("AGENTSVIEW_RAW_SYNC_HOSTED")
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
func LoadHostedRawMode() (bool, error) {
	envHosted, envSet, envErr := hostedRawEnv()

	data, found, fileErr := readCaptureConfigData()
	if fileErr != nil {
		if envSet && envErr == nil && envHosted {
			return true, nil
		}
		if envErr != nil {
			return false, envErr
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
			if envErr != nil {
				return false, envErr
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
