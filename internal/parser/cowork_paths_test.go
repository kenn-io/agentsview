package parser

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestCoworkDefaultDirsFor(t *testing.T) {
	tests := []struct {
		goos string
		want []string
	}{
		{"darwin", []string{"Library/Application Support/Claude/local-agent-mode-sessions"}},
		{"linux", []string{".config/Claude/local-agent-mode-sessions"}},
		{"freebsd", []string{".config/Claude/local-agent-mode-sessions"}},
		{"windows", []string{
			"AppData/Local/Packages/Claude_pzs8sxrjxfjjc/LocalCache/Roaming/Claude/local-agent-mode-sessions",
			"AppData/Roaming/Claude/local-agent-mode-sessions",
		}},
	}
	for _, tt := range tests {
		t.Run(tt.goos, func(t *testing.T) {
			assert.Equal(t, tt.want, coworkDefaultDirsFor(tt.goos))
		})
	}
}
