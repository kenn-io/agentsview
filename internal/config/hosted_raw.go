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

// rawSyncFileConfig makes type errors attributable to the hosted field.
type rawSyncFileConfig struct {
	Hosted hostedBool `toml:"hosted"`
}

type hostedBool bool

func (h *hostedBool) UnmarshalTOML(value any) error {
	v, ok := value.(bool)
	if !ok {
		return errors.New("expected boolean")
	}
	*h = hostedBool(v)
	return nil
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

// classifyRawSyncDecodeError does not expose the TOML decoder's input or values.
func classifyRawSyncDecodeError(data string, err error) error {
	if parseErr, ok := errors.AsType[toml.ParseError](err); ok && parseErr.LastKey == "raw_sync.hosted" {
		return rawSyncConfigError("raw_sync.hosted must be a boolean")
	}
	if rawSyncSectionNotTable(data) {
		return rawSyncConfigError("raw_sync must be a table")
	}
	return fmt.Errorf("parsing config: %w", err)
}

// rawSyncSectionNotTable reports a raw_sync key that is any value but a table.
func rawSyncSectionNotTable(data string) bool {
	var probe struct {
		RawSync any `toml:"raw_sync"`
	}
	if _, err := toml.Decode(data, &probe); err != nil || probe.RawSync == nil {
		return false
	}
	_, isTable := probe.RawSync.(map[string]any)
	return !isTable
}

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
			return rawSyncConfigError(
				key.String() + " is an unknown config key. Use raw_sync.hosted")
		}
	}
	return nil
}
