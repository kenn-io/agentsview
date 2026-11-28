package config

import "errors"

// RawSyncConfig selects workstation behavior while raw capture uploads sources.
type RawSyncConfig struct {
	Hosted bool `toml:"hosted" json:"hosted"`
}

// ErrHostedRawMode identifies local work refused by the hosted raw setting.
var ErrHostedRawMode = errors.New("local archive writes and derivation are disabled by [raw_sync] hosted; use source raw watch or source raw backfill; disable hosted mode to resume local writes")

// HostedRawMode disables local derivation without changing archive custody.
func (c Config) HostedRawMode() bool { return c.RawSync.Hosted }
