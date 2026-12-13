package requestsign

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/testutil"
)

func TestPrivateKeyPolicyRotationAndRevocation(t *testing.T) {
	dir := testutil.PrivateTempDir(t)
	file := filepath.Join(dir, "secret")
	key := signingKey(t)
	testutil.WritePrivateFile(t, file, base64.StdEncoding.EncodeToString(key.Secret))
	policyPath := filepath.Join(dir, "policy.json")
	policy := Policy{ExternalURL: "https://example.com/native", ReplayDB: filepath.Join(dir, "replay.db"), Keys: []PolicyKey{{ID: key.ID, File: file, Grant: "reader"}}}
	write := func() {
		data, err := json.Marshal(policy)
		require.NoError(t, err)
		testutil.WritePrivateFile(t, policyPath, string(data))
	}
	write()
	_, keys, err := ReadPolicy(policyPath)
	require.NoError(t, err)
	assert.Equal(t, key.Secret, keys[key.ID].Secret)
	replacement := signingKey(t)
	testutil.WritePrivateFile(t, file, base64.StdEncoding.EncodeToString(replacement.Secret))
	_, keys, err = ReadPolicy(policyPath)
	require.NoError(t, err)
	assert.Equal(t, replacement.Secret, keys[key.ID].Secret)
	if runtime.GOOS != "windows" {
		require.NoError(t, os.Chmod(file, 0o644))
		_, _, err = ReadPolicy(policyPath)
		require.Error(t, err)
		require.NoError(t, os.Chmod(file, 0o600))
	}
	policy.Keys[0].Grant = "admin"
	write()
	_, _, err = ReadPolicy(policyPath)
	require.Error(t, err)
	policy.Keys = nil
	write()
	_, _, err = ReadPolicy(policyPath)
	require.Error(t, err)
}

func TestReadPolicyRejectsDuplicateJSONMembers(t *testing.T) {
	dir := testutil.PrivateTempDir(t)
	secretFile := filepath.Join(dir, "secret")
	key := signingKey(t)
	testutil.WritePrivateFile(t, secretFile, base64.StdEncoding.EncodeToString(key.Secret))
	policy := Policy{
		ExternalURL: "https://example.com/native",
		ReplayDB:    filepath.Join(dir, "replay.db"),
		Keys:        []PolicyKey{{ID: key.ID, File: secretFile, Grant: "reader"}},
	}
	data, err := json.Marshal(policy)
	require.NoError(t, err)
	data = bytes.Replace(data,
		[]byte(`"external_url":"https://example.com/native"`),
		[]byte(`"external_url":"https://attacker.example","external_url":"https://example.com/native"`),
		1,
	)
	policyPath := filepath.Join(dir, "policy.json")
	testutil.WritePrivateFile(t, policyPath, string(data))
	_, _, err = ReadPolicy(policyPath)
	require.Error(t, err)
}

func TestConfiguredSignerRejectsLocalHTTPSDowngrade(t *testing.T) {
	file := filepath.Join(testutil.PrivateTempDir(t), "key")
	require.NoError(t, GenerateSecretFile(file))
	t.Setenv("AGENTSVIEW_SIGNING_URL", "https://127.0.0.1:8443/native")
	t.Setenv("AGENTSVIEW_SIGNING_KEY_ID", "reader")
	t.Setenv("AGENTSVIEW_SIGNING_KEY_FILE", file)
	_, err := ClientFromEnvironment("http://127.0.0.1:8443/native", nil)
	require.Error(t, err)
}

func TestGenerateSecretFileRefusesExistingKey(t *testing.T) {
	file := filepath.Join(testutil.PrivateTempDir(t), "key")
	require.NoError(t, GenerateSecretFile(file))
	before, err := os.ReadFile(file)
	require.NoError(t, err)
	err = GenerateSecretFile(file)
	require.ErrorContains(t, err, "already exists")
	assert.NotContains(t, err.Error(), file)
	after, err := os.ReadFile(file)
	require.NoError(t, err)
	assert.Equal(t, before, after)
}

func TestReadSecretRejectsOversizedKey(t *testing.T) {
	file := filepath.Join(testutil.PrivateTempDir(t), "key")
	testutil.WritePrivateFile(t, file, base64.StdEncoding.EncodeToString(make([]byte, 3075)))
	_, err := ReadSecret(file)
	require.ErrorContains(t, err, "at most 4096")
}

func TestReadSecretRequiresOwnerOnlyMode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows files have no Unix mode bits")
	}
	home := testutil.PrivateTempDir(t)
	t.Setenv("HOME", home)
	file := filepath.Join(home, "key")
	require.NoError(t, GenerateSecretFile(file))
	_, err := ReadSecret("~/key")
	require.NoError(t, err)
	for _, mode := range []os.FileMode{0o640, 0o604, 0o610} {
		require.NoError(t, os.Chmod(file, mode))
		_, err = ReadSecret("~/key")
		require.ErrorContains(t, err, "no access to group or others", "mode %o", mode)
		assert.NotContains(t, err.Error(), home)
	}
}
