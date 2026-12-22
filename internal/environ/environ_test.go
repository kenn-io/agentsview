package environ_test

import (
	"os"
	"runtime"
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

func TestVariableNamesFollowThePlatform(t *testing.T) {
	t.Parallel()
	env := environ.Of(map[string]string{"AppData": "first"}).With("APPDATA", "second")
	if runtime.GOOS == "windows" {
		assert.Equal(t, []string{"APPDATA=second"}, env.Environ())
		assert.Equal(t, "second", env.Get("appdata"))
		return
	}
	assert.Equal(t, "first", env.Get("AppData"))
	assert.Equal(t, "second", env.Get("APPDATA"))
}
