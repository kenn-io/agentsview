package db

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestMachineLocality(t *testing.T) {
	const host = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const other = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	ids := MachineIdentities{Local: host, Aliases: map[string]string{"remote": other, "adopted": host}}
	for _, tc := range []struct{ machine, host, want string }{
		{"local", host, "local"},
		{host, host, "local"},
		{"adopted", host, "local"},
		{strings.ToUpper(host), host, "local"},
		{strings.ToUpper(other), host, "unknown"},
		{"remote", host, "foreign"},
		{"local", "", "unknown"},
		{"old-host", host, "unknown"},
	} {
		t.Run(tc.machine+"/"+tc.want, func(t *testing.T) { assert.Equal(t, tc.want, ids.Locality("claude", tc.machine, "archive", tc.host)) })
	}
	assert.Equal(t, "unknown", (MachineIdentities{}).Locality("claude", "local", "archive", host))
	for _, agent := range []string{"codex-cloud", "claude-ai"} {
		assert.Equal(t, "unknown", ids.Locality(agent, "local", "archive", host), agent)
	}
}
