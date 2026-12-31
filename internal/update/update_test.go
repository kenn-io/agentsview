package update

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/selfupdate"
)

func TestIsDevBuildVersion(t *testing.T) {
	tests := []struct {
		version string
		want    bool
	}{
		{"dev", true},
		{"unknown", true},
		{"", true},
		{"0.1.0", false},
		{"v0.1.0", false},
		{"0.1.0-2-gabcdef", true},
		{"v0.1.0-2-gabcdef-dirty", true},
		{"0.1.0-rc1", false},
	}
	for _, tt := range tests {
		t.Run(tt.version, func(t *testing.T) {
			assert.Equal(t, tt.want, IsDevBuildVersion(tt.version))
		})
	}
}

func TestIsNewer(t *testing.T) {
	tests := []struct {
		v1, v2 string
		want   bool
	}{
		{"0.2.0", "0.1.0", true},
		{"0.1.0", "0.2.0", false},
		{"0.1.0", "0.1.0", false},
		{"1.0.0", "0.9.9", true},
		{"1.0.0-beta10", "1.0.0-beta9", true},
		{"0.1.0-rc2", "0.1.0-rc1", true},
		{"0.1.0", "0.1.0-rc1", true},
	}
	for _, tt := range tests {
		name := tt.v1 + "_vs_" + tt.v2
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tt.want, IsNewer(tt.v1, tt.v2))
		})
	}
}

func TestFormatSize(t *testing.T) {
	tests := []struct {
		bytes int64
		want  string
	}{
		{0, "0 B"},
		{500, "500 B"},
		{1024, "1.0 KB"},
		{1536, "1.5 KB"},
		{1048576, "1.0 MB"},
		{10485760, "10.0 MB"},
	}
	for _, tt := range tests {
		t.Run(fmt.Sprintf("%d_bytes", tt.bytes), func(t *testing.T) {
			assert.Equal(t, tt.want, FormatSize(tt.bytes))
		})
	}
}

func createTestTarGz(
	t *testing.T,
	archivePath, fileName, content string,
) {
	t.Helper()

	f, err := os.Create(archivePath)
	require.NoError(t, err)
	defer f.Close()

	gw := gzip.NewWriter(f)
	defer gw.Close()

	tw := tar.NewWriter(gw)
	defer tw.Close()

	data := []byte(content)
	header := &tar.Header{
		Name: fileName,
		Mode: 0o755,
		Size: int64(len(data)),
	}
	require.NoError(t, tw.WriteHeader(header))
	_, err = tw.Write(data)
	require.NoError(t, err)
}

func TestCheckForUpdateCachedDevBuild(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cache := fmt.Sprintf(`{"checked_at":%q,"version":"v1.2.3"}`, time.Now().UTC().Format(time.RFC3339))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "update_check.json"), []byte(cache), 0o600))

	const version = "v1.2.3-2-gabcdef"
	info, err := CheckForUpdate(t.Context(), version, false, dir)
	require.NoError(t, err)
	require.NotNil(t, info)
	assert.True(t, info.IsDevBuild)
	assert.True(t, info.NeedsRefetch())
	assert.Equal(t, version, info.CurrentVersion)
	assert.Equal(t, "v1.2.3", info.LatestVersion)
}

func TestInstallChecksStartupBeforeReplacement(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("uses executable shell scripts")
	}
	for _, tt := range []struct {
		name, program string
		wantFailure   bool
	}{
		{"cannot start", "invalid program", true},
		{"starts", "#!/bin/sh\n[ \"$1\" = --help ]\n", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			dst := filepath.Join(dir, "agentsview")
			const original = "#!/bin/sh\nexit 0\n"
			require.NoError(t, os.WriteFile(dst, []byte(original), 0o755))
			asset := fmt.Sprintf("agentsview_1.2.3_%s_%s.tar.gz", runtime.GOOS, runtime.GOARCH)
			path := filepath.Join(dir, asset)
			createTestTarGz(t, path, "agentsview", tt.program)
			archive, err := os.ReadFile(path)
			require.NoError(t, err)

			const base = "/kenn-io/agentsview/releases/"
			const download = base + "download/v1.2.3/"
			mux := http.NewServeMux()
			mux.Handle(base+"latest", http.RedirectHandler(base+"tag/v1.2.3", http.StatusFound))
			mux.HandleFunc(base+"tag/v1.2.3", func(http.ResponseWriter, *http.Request) {})
			mux.HandleFunc(download+"SHA256SUMS", func(w http.ResponseWriter, _ *http.Request) {
				fmt.Fprintf(w, "%x  %s\n", sha256.Sum256(archive), asset)
			})
			mux.HandleFunc(download+asset, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Length", strconv.Itoa(len(archive)))
				w.Write(archive)
			})
			server := httptest.NewTLSServer(mux)
			t.Cleanup(server.Close)
			client := releaseClient()
			client.HTTPClient = server.Client()
			client.GitHubWebBaseURL = server.URL
			client.GitHubAPIBaseURL = server.URL
			client.CurrentVersion = "v1.0.0"
			info, err := client.Check(t.Context(), selfupdate.CheckOptions{})
			require.NoError(t, err)
			require.NotNil(t, info)
			err = install(t.Context(), client, info, selfupdate.InstallOptions{DestinationPath: dst})
			want := tt.program
			if tt.wantFailure {
				require.ErrorContains(t, err, "new binary failed to run")
				want = original
			} else {
				require.NoError(t, err)
			}
			got, err := os.ReadFile(dst)
			require.NoError(t, err)
			assert.Equal(t, want, string(got))
		})
	}
}
