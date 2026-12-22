package environ_test

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/environ"
)

func TestZeroValueReadsTheProcess(t *testing.T) {
	t.Setenv("AGENTSVIEW_ENVIRON_PROBE", "process")
	var env environ.Env
	assert.Equal(t, "process", env.Get("AGENTSVIEW_ENVIRON_PROBE"))
	assert.Equal(t, os.Environ(), env.Environ())
	assert.Equal(t, env, environ.FromContext(t.Context()))
	assert.Equal(t, "changed", env.With("AGENTSVIEW_ENVIRON_PROBE", "changed").Get("AGENTSVIEW_ENVIRON_PROBE"))
	assert.Equal(t, "process", os.Getenv("AGENTSVIEW_ENVIRON_PROBE"))
}

func TestFixedEnvironmentHidesTheProcess(t *testing.T) {
	t.Setenv("AGENTSVIEW_ENVIRON_PROBE", "process")
	home := t.TempDir()
	env := environ.Of(map[string]string{"HOME": home, "USERPROFILE": home, "EMPTY": ""})
	_, set := env.Lookup("AGENTSVIEW_ENVIRON_PROBE")
	assert.False(t, set)
	_, set = env.Lookup("EMPTY")
	assert.True(t, set)
	assert.Equal(t, []string{"EMPTY=", "HOME=" + home, "USERPROFILE=" + home}, env.Environ())
	got, err := env.HomeDir()
	require.NoError(t, err)
	assert.Equal(t, home, got)
	_, err = environ.Of(nil).HomeDir()
	require.Error(t, err)
	assert.Equal(t, env, environ.FromContext(environ.NewContext(t.Context(), env)))
}
