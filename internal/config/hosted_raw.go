package config

import (
	"errors"
	"fmt"
	"os"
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

// HostedRawMode disables local derivation without changing archive custody.
func (c Config) HostedRawMode() bool { return c.RawSync.Hosted }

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

// rejectUnknownRawSyncKeys errors on any key under [raw_sync] that no field
// decodes. A misspelled hosted key would otherwise leave local derivation on
// while the file looks as if it had been turned off.
func rejectUnknownRawSyncKeys(meta toml.MetaData) error {
	for _, key := range meta.Undecoded() {
		if key[0] == "raw_sync" {
			return fmt.Errorf(
				"%s is an unknown config key. Use raw_sync.hosted",
				key.String())
		}
	}
	return nil
}
