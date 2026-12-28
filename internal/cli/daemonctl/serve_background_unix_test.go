//go:build !windows

package daemonctl

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestConfigureServeBackgroundCommandUnixStartsNewSession(t *testing.T) {
	t.Parallel()
	attr := requireConfiguredServeBackgroundSysProcAttr(t)
	assert.True(t, attr.Setsid)
}
