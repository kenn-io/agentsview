package main

import (
	"bytes"
	"encoding/json/v2"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/cli"
	"go.kenn.io/agentsview/internal/cli/clitest"
)

func runRemoteCommand(t *testing.T, input string, args ...string) (string, string, int) {
	t.Helper()
	root := newRootCommand()
	root.SetIn(strings.NewReader(input))
	var stdout, stderr bytes.Buffer
	code := 0
	if err := cli.Execute(root, append([]string{"remote"}, args...), &stdout, &stderr); err != nil {
		code = cli.ReportError(err, &stderr)
	}
	return stdout.String(), stderr.String(), code
}

func TestRemoteManageSavedSettings(t *testing.T) {
	dir := clitest.NewAgentDataDir(t)
	path := filepath.Join(dir, "config.toml")
	t.Setenv("AGENTSVIEW_REMOTE_URL", "https://override.example.com")
	t.Setenv("AGENTSVIEW_REMOTE_TOKEN_FILE", "override-file")
	t.Setenv("AGENTSVIEW_SERVER_TOKEN", "override-secret")
	const before = "# Server settings\nmachine_name = 'sample'\nauth_token = 'server-secret'\n"
	const after = "[[remote_hosts]]\nhost = 'peer' # keep this comment\n"
	clitest.WriteTestConfig(t, dir, before+"[remote]\nurl = 'https://old.example.com'\ntoken_env = 'OLD_TOKEN'\n"+after)
	read := func() string {
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Contains(t, string(data), before)
		assert.Contains(t, string(data), after)
		return string(data)
	}
	run := func(input string, args ...string) string {
		t.Helper()
		out, diag, code := runRemoteCommand(t, input, args...)
		require.Zero(t, code, diag)
		require.Empty(t, diag)
		assert.NotContains(t, out, "secret")
		return out
	}

	const first = `{"version":1,"url":"http://hub.example.com","allow_insecure":true,"token":"inline-secret"}`
	status := run(first, "configure", "--json")
	assert.JSONEq(t, `{"version":1,"configured":true,"url":"http://hub.example.com","allow_insecure":true,"token_set":true,"certificate_set":false}`, status)
	assert.JSONEq(t, status, run("", "show", "--json"))
	assert.Contains(t, run("", "show"), "redacted")
	assert.Contains(t, read(), "inline-secret")
	assert.NotContains(t, read(), "OLD_TOKEN")

	// The new server must not inherit credentials or plaintext permission.
	const second = `{"version":1,"url":"https://new.example.com","token_file":"missing-token"}`
	assert.Contains(t, run(second, "configure"), "https://new.example.com")
	assert.JSONEq(t, `{"version":1,"configured":true,"url":"https://new.example.com","token_file":"missing-token","token_set":false,"certificate_set":false,"allow_insecure":false}`, run("", "show", "--json"))
	assert.NotContains(t, read(), "inline-secret")

	const third = `{"version":1,"url":"https://new.example.com","credential_provider":["missing-helper","--profile","reader"]}`
	run(third, "configure")
	assert.Contains(t, run("", "show"), "missing-helper")
	assert.JSONEq(t, `{"version":1,"configured":true,"url":"https://new.example.com","credential_provider":["missing-helper","--profile","reader"],"token_set":false,"certificate_set":false,"allow_insecure":false}`, run("", "show", "--json"))
	assert.NotContains(t, read(), "missing-token")

	run("", "remove")
	assert.NotContains(t, read(), "missing-helper")
	assert.JSONEq(t, `{"version":1,"configured":false,"token_set":false,"certificate_set":false,"allow_insecure":false}`, run("", "show", "--json"))
	info, err := os.Stat(path)
	require.NoError(t, err)
	run("", "remove")
	got, err := os.Stat(path)
	require.NoError(t, err)
	assert.True(t, os.SameFile(info, got), "removing an absent target rewrote config.toml")
	clitest.AssertNoLocalSessionsDB(t, dir)
}

func TestRemoteConfigureTLS(t *testing.T) {
	dir := clitest.NewAgentDataDir(t)
	clitest.ClearSavedRemoteEnv(t)
	for _, cmd := range []string{"show", "remove"} {
		_, diag, code := runRemoteCommand(t, "", cmd)
		require.Zero(t, code, diag)
		assert.NoFileExists(t, filepath.Join(dir, "config.toml"))
	}
	hub := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/insights", r.URL.Path)
		assert.Equal(t, "Bearer example-secret", r.Header.Get("Authorization"))
		clitest.WriteJSONResponse(w, `{"insights":[]}`)
	}))
	t.Cleanup(hub.Close)
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: hub.Certificate().Raw})
	input, err := json.Marshal(map[string]any{
		"version": 1, "url": hub.URL, "token_env": "HUB_TOKEN", "certificate": string(cert),
	})
	require.NoError(t, err)
	t.Setenv("HUB_TOKEN", "")
	status, diag, code := runRemoteCommand(t, string(input), "configure", "--json")
	require.Zero(t, code, diag)
	t.Setenv("HUB_TOKEN", "example-secret")
	out, diag, code := runRemoteCommand(t, "", "show", "--json")
	require.Zero(t, code, diag)
	assert.JSONEq(t, status, out)
	assert.Contains(t, out, `"certificate_set":true`)
	assert.Contains(t, out, "HUB_TOKEN")
	assert.NotContains(t, out+diag, "example-secret")
	_, err = clitest.ExecuteCommand(newRootCommand(), "insight", "list", "--json")
	require.NoError(t, err)
}

func TestRemoteConfigureRejectsInvalidInput(t *testing.T) {
	dir := clitest.NewAgentDataDir(t)
	path := filepath.Join(dir, "config.toml")
	const existing = "[remote]\nurl = 'https://old.example.com'\ntoken = 'old-secret'\n"
	clitest.WriteTestConfig(t, dir, existing)
	info, err := os.Stat(path)
	require.NoError(t, err)
	const base = `{"version":1,"url":"https://hub.example.com"`
	limit := base + "}" + strings.Repeat(" ", (16<<10)-len(base)-1)
	for name, input := range map[string]string{
		"empty":               "",
		"null":                "null",
		"malformed":           base + `,"token":"secret"`,
		"extra document":      base + "} {}",
		"version":             `{"version":2,"url":"https://hub.example.com"}`,
		"missing version":     `{"url":"https://hub.example.com"}`,
		"missing url":         `{"version":1}`,
		"userinfo":            `{"version":1,"url":"https://user:secret@hub.example.com"}`,
		"plaintext":           `{"version":1,"url":"http://hub.example.com","token":"secret"}`,
		"unknown field":       base + `,"secret":true}`,
		"duplicate field":     base + `,"token":"secret","token":"other"}`,
		"null boolean":        base + `,"allow_insecure":null}`,
		"wrong type":          base + `,"token_file":7}`,
		"null token":          base + `,"token":null}`,
		"blank token":         base + `,"token":" "}`,
		"blank path":          base + `,"token_file":""}`,
		"invalid variable":    base + `,"token_env":"bad-name"}`,
		"conflicting sources": base + `,"token":"secret","credential_provider":["helper"]}`,
		"empty provider":      base + `,"credential_provider":[]}`,
		"null argument":       base + `,"credential_provider":["helper",null]}`,
		"blank argument":      base + `,"credential_provider":["helper"," "]}`,
		"blank certificate":   base + `,"certificate":""}`,
		"invalid certificate": base + `,"certificate":"-----BEGIN CERTIFICATE-----\nYWJj\n-----END CERTIFICATE-----"}`,
		"private key":         base + `,"certificate":"-----BEGIN PRIVATE KEY-----\nYWJj\n-----END PRIVATE KEY-----"}`,
		"oversized":           limit + " ",
	} {
		t.Run(name, func(t *testing.T) {
			out, diag, code := runRemoteCommand(t, input, "configure", "--json")
			assert.Equal(t, 2, code, diag)
			assert.Empty(t, out)
			assert.Contains(t, diag, `"validation"`)
			assert.NotContains(t, diag, "secret")
			got, err := os.Stat(path)
			require.NoError(t, err)
			assert.True(t, os.SameFile(info, got))
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, existing, string(data))
		})
	}
	_, diag, code := runRemoteCommand(t, limit, "configure")
	require.Zero(t, code, diag)
}
