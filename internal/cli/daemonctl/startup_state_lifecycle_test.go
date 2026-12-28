package daemonctl

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"go.kenn.io/agentsview/internal/cli/runtimestate"
)

func TestServeStartingStatusLines(t *testing.T) {
	base := time.Date(2026, 7, 2, 22, 0, 0, 0, time.UTC)
	now := base.Add(72 * time.Second)
	logPath := filepath.Join("data", "serve.log")

	tests := []struct {
		name string
		st   *runtimestate.StartupState
		want []string
	}{
		{
			name: "nil state",
			st:   nil,
			want: nil,
		},
		{
			name: "full state",
			st: &runtimestate.StartupState{
				PID:       48151,
				Version:   "v1.2.3-test",
				StartedAt: base,
				Phase:     "full resync",
				Detail:    "claude: 12/38 sessions (32%)",
				LogPath:   logPath,
			},
			want: []string{
				"  pid:     48151",
				"  version: v1.2.3-test",
				"  elapsed: 1m12s",
				"  phase:   full resync: claude: 12/38 sessions (32%)",
				"  log:     " + logPath,
			},
		},
		{
			name: "no detail no log",
			st: &runtimestate.StartupState{
				PID:       7,
				StartedAt: base,
				Phase:     "opening database",
			},
			want: []string{
				"  pid:     7",
				"  elapsed: 1m12s",
				"  phase:   opening database",
			},
		},
		{
			name: "zero fields render nothing",
			st:   &runtimestate.StartupState{},
			want: nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, serveStartingStatusLines(tt.st, now))
		})
	}
}
