package rawcapture

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
)

type derivedTestProvider struct {
	*captureTestProvider
	directories []string
	fail        bool
}

func (p *derivedTestProvider) DeriveRawCaptureEntries(ctx context.Context, plan parser.RawCapturePlan, dir string) ([]parser.RawCaptureEntry, error) {
	p.directories = append(p.directories, dir)
	if p.fail {
		return nil, parser.ErrRawCaptureSourceChanged
	}
	info, err := os.Stat(plan.Entries[0].LocalPath)
	if err != nil {
		return nil, err
	}
	path := filepath.Join(dir, "preview.json")
	if err := os.WriteFile(path, []byte(`{"strings":["synthetic preview"]}`), 0o600); err != nil {
		return nil, err
	}
	if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
		return nil, err
	}
	return []parser.RawCaptureEntry{{Path: "preview.json", LocalPath: path}}, nil
}

func TestCapturerDerivedEntries(t *testing.T) {
	base, source, _ := sqliteArchiveFixture(t)
	provider := &derivedTestProvider{captureTestProvider: base}
	store, _ := openCapturerTestStore(t, 1<<20)
	capturer := New(store)
	first, err := capturer.Capture(t.Context(), provider, source)
	require.NoError(t, err)
	require.Equal(t, StatusCaptured, first.Status)
	captured, ok, err := store.CaptureBase(t.Context(), first.Source)
	require.NoError(t, err)
	require.True(t, ok)
	require.Len(t, captured.Entries, 3)
	assert.Equal(t, "derived:preview.json", captured.Entries[0].FileIdentity)
	second, err := capturer.Capture(t.Context(), provider, source)
	require.NoError(t, err)
	assert.Equal(t, StatusUnchanged, second.Status)
	provider.fail = true
	_, err = capturer.Capture(t.Context(), provider, source)
	require.ErrorIs(t, err, ErrSourceChanged)
	for _, dir := range provider.directories {
		_, err := os.Stat(dir)
		assert.ErrorIs(t, err, os.ErrNotExist)
	}
}

func TestCaptureScopeDerivedRootsPreserveProviderRoots(t *testing.T) {
	provider, _, _ := sqliteArchiveFixture(t)
	sidecar := filepath.Join(t.TempDir(), "sidecar")
	require.NoError(t, os.Mkdir(sidecar, 0o700))
	provider.plan.SidecarRoots = []string{sidecar}
	augmented := provider.plan
	augmented.SidecarRoots = append(append([]string(nil), augmented.SidecarRoots...), t.TempDir())
	scope, err := openCapturePlanScope(augmented)
	require.NoError(t, err)
	defer scope.Close()
	assert.True(t, scope.MatchesRoots(provider.plan, 1))
	assert.False(t, scope.MatchesRoots(provider.plan, 0))
	err = os.Rename(sidecar, sidecar+"-old")
	if runtime.GOOS == "windows" {
		require.Error(t, err)
		assert.True(t, scope.MatchesRoots(provider.plan, 1))
		return
	}
	require.NoError(t, err)
	require.NoError(t, os.Mkdir(sidecar, 0o700))
	assert.False(t, scope.MatchesRoots(provider.plan, 1))
}

func TestCapturerAntigravityCLIKeyedPreview(t *testing.T) {
	root := t.TempDir()
	if runtime.GOOS != "windows" {
		link := filepath.Join(t.TempDir(), "linked-root")
		require.NoError(t, os.Symlink(root, link))
		root = link
	}
	primary := filepath.Join(root, "implicit", "11111111-2222-3333-4444-555555555551.pb")
	require.NoError(t, os.MkdirAll(filepath.Dir(primary), 0o700))
	key := bytes.Repeat([]byte{0x42}, 32)
	block, err := aes.NewCipher(key)
	require.NoError(t, err)
	gcm, err := cipher.NewGCM(block)
	require.NoError(t, err)
	text := "Synthetic assistant response long enough to appear in the transcript preview."
	plain := append([]byte{10, byte(len(text))}, []byte(text)...)
	nonce := bytes.Repeat([]byte{1}, gcm.NonceSize())
	require.NoError(t, os.WriteFile(primary, append(nonce, gcm.Seal(nil, nonce, plain, nil)...), 0o600))
	t.Setenv("ANTIGRAVITY_KEY", base64.StdEncoding.EncodeToString(key))
	provider, ok := parser.NewProvider(parser.AgentAntigravityCLI, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	sources, err := parser.DiscoverRawCaptureSources(t.Context(), provider)
	require.NoError(t, err)
	require.Len(t, sources.Sources, 1)
	store, _ := openCapturerTestStore(t, 1<<20)
	capturer := New(store)
	first, err := capturer.Capture(t.Context(), provider, sources.Sources[0])
	require.NoError(t, err)
	require.Equal(t, StatusCaptured, first.Status)
	base, ok, err := store.CaptureBase(t.Context(), first.Source)
	require.NoError(t, err)
	require.True(t, ok)
	require.Len(t, base.Entries, 2)
	contents, err := os.ReadFile(store.ObjectPath(base.Entries[1].Objects[0]))
	require.NoError(t, err)
	assert.Contains(t, string(contents), text)
	assert.NotContains(t, string(contents), os.Getenv("ANTIGRAVITY_KEY"))
	second, err := capturer.Capture(t.Context(), provider, sources.Sources[0])
	require.NoError(t, err)
	assert.Equal(t, StatusUnchanged, second.Status)
	t.Setenv("ANTIGRAVITY_KEY", "")
	third, err := capturer.Capture(t.Context(), provider, sources.Sources[0])
	require.NoError(t, err)
	assert.Equal(t, StatusCaptured, third.Status)
	dirs, err := os.ReadDir(store.CaptureTempDir())
	require.NoError(t, err)
	assert.Empty(t, dirs)
}
