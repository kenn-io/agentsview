package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The digest vectors below are anchored in two independent places:
// the prefixes match opaque keys already asserted in the committed
// Freebuff Desktop parser tests, and the full hex was cross-checked
// against a separate Python implementation of the app's construction.
func TestDigestMatchesKnownKeys(t *testing.T) {
	tests := []struct {
		modelID string
		digest  string
		key     string
	}{
		{"z-ai/glm-5.3-flash", "197cbcdc4b67262b", "m-7e20df6765"},
		{"upstage/solar-pro4", "d0c9e1b3ffecc344", "m-9a7e098cc1"},
	}
	for _, tt := range tests {
		t.Run(tt.modelID, func(t *testing.T) {
			assert.Equal(t, tt.digest, freebuffLegacyModelDigest(tt.modelID))
			assert.Equal(t, tt.key, opaqueKeyFor(tt.modelID),
				"the derived key must equal the key threads record")
		})
	}
}

func TestFetchCatalogSendsBearerToken(t *testing.T) {
	var gotAuth string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		assert.Equal(t, catalogPath, r.URL.Path)
		_, _ = fmt.Fprint(w, `{"protocol":1,"version":7,"rows":[]}`)
	}))
	t.Cleanup(server.Close)

	doc, err := fetchCatalog(t.Context(), server.Client(), server.URL, "test-token-abc")

	require.NoError(t, err)
	assert.Equal(t, "Bearer test-token-abc", gotAuth)
	assert.Empty(t, doc.Rows)
}

func TestFetchCatalogFailures(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
	}{
		{"http error", http.StatusUnauthorized, `{"error":"denied"}`},
		{"server error", http.StatusInternalServerError, `boom`},
		{"bad json", http.StatusOK, `{not json`},
		{"wrong protocol", http.StatusOK, `{"protocol":2,"rows":[]}`},
		{"missing rows", http.StatusOK, `{"protocol":1}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tt.status)
				_, _ = fmt.Fprint(w, tt.body)
			}))
			t.Cleanup(server.Close)

			_, err := fetchCatalog(t.Context(), server.Client(), server.URL, "test-token-abc")

			require.Error(t, err)
		})
	}
}

func TestReadAuthToken(t *testing.T) {
	const appRoot = "https://catalog.example"
	writeState := func(t *testing.T, body string) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), "state.json")
		require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
		return path
	}

	t.Run("token returned", func(t *testing.T) {
		path := writeState(t, `{"authSessions":{"https://catalog.example":{"token":"test-token-abc","user":{"id":"u1"}}}}`)

		token, err := readAuthToken(path, appRoot)

		require.NoError(t, err)
		assert.Equal(t, "test-token-abc", token)
	})

	t.Run("failures", func(t *testing.T) {
		tests := []struct {
			name string
			path string
		}{
			{"missing file", filepath.Join(t.TempDir(), "absent", "state.json")},
			{"malformed", writeState(t, `{not json`)},
			{"no entry", writeState(t, `{"authSessions":{}}`)},
			{"blank token", writeState(t, `{"authSessions":{"https://catalog.example":{"token":"  "}}}`)},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				_, err := readAuthToken(tt.path, appRoot)

				require.Error(t, err)
				assert.Contains(t, err.Error(), "Freebuff login")
			})
		}
	})
}

// TestResolveDesktopStatePathProvesSessionRootIsNotALoginRoot pins the
// split the review found: FREEBUFF_DESKTOP_DIR points at session
// stores, never at the app's state.json. Only the app's own state-file
// override may move the login, and the default is the fixed desktop
// config root.
func TestResolveDesktopStatePathProvesSessionRootIsNotALoginRoot(t *testing.T) {
	t.Setenv("FREEBUFF_DESKTOP_DIR", filepath.Join(t.TempDir(), "projects", "demo-a"))
	t.Setenv("FREEBUFF_DESKTOP_STATE_PATH", "")

	home, err := os.UserHomeDir()
	require.NoError(t, err)
	path, err := resolveDesktopStatePath()
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(home, ".config", "freebuff-desktop", "state.json"), path,
		"a session-root override must not redirect the login lookup")

	explicit := filepath.Join(t.TempDir(), "custom-state.json")
	t.Setenv("FREEBUFF_DESKTOP_STATE_PATH", explicit)
	path, err = resolveDesktopStatePath()
	require.NoError(t, err)
	assert.Equal(t, explicit, path)
}

func TestHarvestLegacyIDs(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "settings.json"), []byte(
		`{"freebuffModel":"z-ai/glm-5.3-flash","freebuffModelKey":"m-7e20df6765","nested":{"ids":["upstage/solar-pro4",12,true,null]}}`,
	), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(root, "notes.txt"), []byte("z-ai/glm-5.3-flash"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(root, "broken.json"), []byte("{oops"), 0o600))

	ids, err := harvestLegacyIDs(root)

	require.NoError(t, err)
	assert.Equal(t, map[string]bool{
		"z-ai/glm-5.3-flash": true,
		"upstage/solar-pro4": true,
	}, ids, "readable model ids are harvested; keys, prose, and non-JSON are ignored")
}

func TestHarvestSkipsOversizedFiles(t *testing.T) {
	root := t.TempDir()
	big := filepath.Join(root, "history.json")
	// The array is complete and holds the id twice, so only the size
	// guard can keep this file from contributing. Whitespace padding
	// keeps every byte valid JSON, so removing the guard now fails.
	payload := `["z-ai/glm-5.3-flash","z-ai/glm-5.3-flash"]`
	padding := strings.Repeat(" ", maxHarvestFileBytes+1-len(payload))
	require.NoError(t, os.WriteFile(big, []byte(payload+padding), 0o600))

	ids, err := harvestLegacyIDs(root)

	require.NoError(t, err)
	assert.Empty(t, ids, "an oversized file is skipped before decoding")
}

func TestHarvestMissingRootYieldsEmptySet(t *testing.T) {
	ids, err := harvestLegacyIDs(filepath.Join(t.TempDir(), "absent"))

	require.NoError(t, err)
	assert.Empty(t, ids)
}

func TestMatchModelsUsesHarvestedSpelling(t *testing.T) {
	id := "z-ai/glm-5.3-flash"
	doc := catalogDoc{Protocol: 1, Rows: []catalogRow{
		{Key: "m-7e20df6765", LegacyDigests: []string{freebuffLegacyModelDigest(id)}},
		{Key: "m-0000000000", LegacyDigests: []string{"ffffffffffffffff"}},
	}}

	matched := matchModels(doc, map[string]bool{id: true, "unmatched/model": true})

	assert.Equal(t, map[string]string{"m-7e20df6765": id}, matched,
		"the value is the harvested CLI spelling, and unmatched ids yield nothing")
}

func TestMatchModelsFallsBackToDerivedKey(t *testing.T) {
	id := "upstage/solar-pro4"
	doc := catalogDoc{Protocol: 1, Rows: []catalogRow{
		{Key: "not-a-key", LegacyDigests: []string{freebuffLegacyModelDigest(id)}},
	}}

	matched := matchModels(doc, map[string]bool{id: true})

	assert.Equal(t, map[string]string{opaqueKeyFor(id): id}, matched)
}

func TestMergeModels(t *testing.T) {
	current := map[string]string{
		"m-curated": "operator-name",
		"m-blank":   "",
		"m-stale":   "old-name",
	}
	fetched := map[string]string{
		"m-curated": "fetched-name",
		"m-blank":   "z-ai/glm-5.3-flash",
		"m-new":     "upstage/solar-pro4",
	}

	merged, added, kept := mergeModels(current, fetched)

	assert.Equal(t, map[string]string{
		"m-curated": "operator-name",
		"m-blank":   "z-ai/glm-5.3-flash",
		"m-stale":   "old-name",
		"m-new":     "upstage/solar-pro4",
	}, merged)
	assert.Equal(t, 2, added, "one filled blank plus one new key")
	assert.Equal(t, 2, kept, "the two already-named keys are untouched")
}

func TestRunEndToEnd(t *testing.T) {
	const token = "test-token-abc"
	id := "z-ai/glm-5.3-flash"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = fmt.Fprintf(w,
			`{"protocol":1,"rows":[{"key":"m-7e20df6765","legacyDigests":["%s"]}]}`,
			freebuffLegacyModelDigest(id))
	}))
	t.Cleanup(server.Close)

	dataDir := t.TempDir()
	require.NoError(t, os.WriteFile(
		filepath.Join(dataDir, "model-aliases.json"),
		[]byte(`{"version":1,"models":{"m-7e20df6765":"","m-curated":"operator-name","m-unknown":""}}`),
		0o600,
	))
	configRoot := t.TempDir()
	require.NoError(t, os.WriteFile(
		filepath.Join(configRoot, "settings.json"),
		[]byte(`{"freebuffModel":"`+id+`"}`),
		0o600,
	))
	desktopRoot := t.TempDir()
	require.NoError(t, os.WriteFile(
		filepath.Join(desktopRoot, "state.json"),
		[]byte(`{"authSessions":{"`+server.URL+`":{"token":"`+token+`"}}}`),
		0o600,
	))
	t.Setenv("FREEBUFF_DESKTOP_STATE_PATH", filepath.Join(desktopRoot, "state.json"))

	summary, err := run(t.Context(), dataDir, configRoot, server.Client(), server.URL)

	require.NoError(t, err)
	assert.Contains(t, summary, "model aliases: 1 named, 1 kept, 1 still blank")
	assert.Contains(t, summary,
		"AGENTSVIEW_DATA_DIR=<data-dir> agentsview source sync --full",
		"with --data-dir the follow-up command must select the same archive")
	data, err := os.ReadFile(filepath.Join(dataDir, "model-aliases.json"))
	require.NoError(t, err)
	assert.Contains(t, string(data), `"m-7e20df6765": "z-ai/glm-5.3-flash"`)
	assert.Contains(t, string(data), `"m-curated": "operator-name"`)
	assert.Contains(t, string(data), `"m-unknown": ""`)
	assert.NotContains(t, string(data), token)
	for _, secret := range []string{token, dataDir, configRoot} {
		assert.NotContains(t, summary, secret,
			"the summary carries counts only")
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(filepath.Join(dataDir, "model-aliases.json"))
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	}
}

func TestRunFailuresLeaveFileUntouched(t *testing.T) {
	const token = "test-token-abc"
	seed := `{"version":1,"models":{"m-7e20df6765":""}}`
	setup := func(t *testing.T) (dataDir, configRoot, desktopRoot string) {
		t.Helper()
		dataDir = t.TempDir()
		require.NoError(t, os.WriteFile(
			filepath.Join(dataDir, "model-aliases.json"), []byte(seed), 0o600))
		configRoot = t.TempDir()
		require.NoError(t, os.WriteFile(
			filepath.Join(configRoot, "settings.json"),
			[]byte(`{"freebuffModel":"z-ai/glm-5.3-flash"}`), 0o600))
		desktopRoot = t.TempDir()
		return dataDir, configRoot, desktopRoot
	}
	writeToken := func(t *testing.T, desktopRoot, appRoot string) {
		t.Helper()
		require.NoError(t, os.WriteFile(
			filepath.Join(desktopRoot, "state.json"),
			[]byte(`{"authSessions":{"`+appRoot+`":{"token":"`+token+`"}}}`), 0o600))
	}

	t.Run("no token", func(t *testing.T) {
		dataDir, configRoot, desktopRoot := setup(t)
		t.Setenv("FREEBUFF_DESKTOP_STATE_PATH", filepath.Join(desktopRoot, "state.json"))

		_, err := run(t.Context(), dataDir, configRoot, nil, "https://catalog.example")

		require.Error(t, err)
		assertUntouched(t, dataDir, seed)
	})

	t.Run("catalog down", func(t *testing.T) {
		dataDir, configRoot, desktopRoot := setup(t)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		}))
		t.Cleanup(server.Close)
		writeToken(t, desktopRoot, server.URL)
		t.Setenv("FREEBUFF_DESKTOP_STATE_PATH", filepath.Join(desktopRoot, "state.json"))

		_, err := run(t.Context(), dataDir, configRoot, server.Client(), server.URL)

		require.Error(t, err)
		assertUntouched(t, dataDir, seed)
	})

	t.Run("catalog bad json", func(t *testing.T) {
		dataDir, configRoot, desktopRoot := setup(t)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = fmt.Fprint(w, `{not json`)
		}))
		t.Cleanup(server.Close)
		writeToken(t, desktopRoot, server.URL)
		t.Setenv("FREEBUFF_DESKTOP_STATE_PATH", filepath.Join(desktopRoot, "state.json"))

		_, err := run(t.Context(), dataDir, configRoot, server.Client(), server.URL)

		require.Error(t, err)
		assertUntouched(t, dataDir, seed)
	})
}

func assertUntouched(t *testing.T, dataDir, seed string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dataDir, "model-aliases.json"))
	require.NoError(t, err)
	assert.Equal(t, seed, string(data),
		"a failed run must not rewrite the operator's file")
	assertNoAliasFile := func(dir string) {
		entries, err := os.ReadDir(dir)
		require.NoError(t, err)
		for _, e := range entries {
			assert.NotContains(t, e.Name(), "tmp",
				"no staging file is left behind")
		}
	}
	assertNoAliasFile(dataDir)
}

func TestResolveRoots(t *testing.T) {
	t.Setenv("AGENTSVIEW_DATA_DIR", "")
	home, err := os.UserHomeDir()
	require.NoError(t, err)

	dir, err := resolveDataDir("")
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(home, ".agentsview"), dir)

	dir, err = resolveDataDir("/tmp/custom")
	require.NoError(t, err)
	assert.Equal(t, "/tmp/custom", dir)

	t.Setenv("AGENTSVIEW_DATA_DIR", "/tmp/from-env")
	dir, err = resolveDataDir("")
	require.NoError(t, err)
	assert.Equal(t, "/tmp/from-env", dir)

	// The CLI provider discovers sessions under ~/.config/manicode,
	// so that is the default harvest root, not a Freebuff-only guess.
	t.Setenv("FREEBUFF_CONFIG_DIR", "")
	root, _, err := resolveConfigRoot("")
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(home, ".config", "manicode"), root)

	custom := t.TempDir()
	t.Setenv("FREEBUFF_CONFIG_DIR", custom)
	root, _, err = resolveConfigRoot("")
	require.NoError(t, err)
	assert.Equal(t, custom, root)

	flagRoot := t.TempDir()
	root, _, err = resolveConfigRoot(flagRoot)
	require.NoError(t, err)
	assert.Equal(t, flagRoot, root,
		"--config-root wins over FREEBUFF_CONFIG_DIR")

	// A missing explicit override must fail rather than harvest
	// nothing, and the error names the setting, never the path.
	_, err = requireConfigRoot(filepath.Join(t.TempDir(), "absent"), "FREEBUFF_CONFIG_DIR")
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "absent",
		"the error names the override, never the resolved path")
}

func TestErrorsOmitLocalPaths(t *testing.T) {
	dataDir := t.TempDir()
	configRoot := t.TempDir()
	statePath := filepath.Join(t.TempDir(), "absent", "state.json")
	t.Setenv("FREEBUFF_DESKTOP_STATE_PATH", statePath)

	_, err := run(t.Context(), dataDir, configRoot, nil, "https://catalog.example")

	require.Error(t, err)
	for _, secret := range []string{dataDir, configRoot, statePath, filepath.Dir(statePath)} {
		assert.NotContains(t, err.Error(), secret,
			"a login error names the default location, never the configured one")
	}
	assert.NotContains(t, err.Error(), "test-token",
		"no credential can reach the output")
}
