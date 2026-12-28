package conversationdb

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/assets"
)

func TestReadConversationImageRejectsInvalidAssets(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := t.TempDir()
	jpeg := []byte("\xff\xd8\xff\xe0image")
	sum := sha256.Sum256(jpeg)
	hash := hex.EncodeToString(sum[:])
	require.NoError(t, os.WriteFile(filepath.Join(dir, hash+".jpg"), jpeg, 0o600))
	body, media, err := ReadConversationImage(ctx, dir, hash)
	require.NoError(t, err)
	assert.Equal(t, jpeg, body)
	assert.Equal(t, "image/jpeg", media)
	for _, invalid := range []string{"../escape", strings.Repeat("A", 64)} {
		_, _, err := ReadConversationImage(ctx, dir, invalid)
		require.ErrorContains(t, err, "invalid image reference")
	}
	_, _, err = ReadConversationImage(ctx, dir, strings.Repeat("0", 64))
	require.ErrorIs(t, err, os.ErrNotExist)
	svg := []byte("<svg xmlns=\"http://www.w3.org/2000/svg\"></svg>")
	svgSum := sha256.Sum256(svg)
	svgHash := hex.EncodeToString(svgSum[:])
	require.NoError(t, os.WriteFile(filepath.Join(dir, svgHash+".png"), svg, 0o600))
	_, _, err = ReadConversationImage(ctx, dir, svgHash)
	require.ErrorContains(t, err, "unsupported image type")
	oversized := strings.Repeat("d", 64)
	f, err := os.Create(filepath.Join(dir, oversized+".png"))
	require.NoError(t, err)
	require.NoError(t, f.Truncate(assets.MaxImageBytes+1)) //nolint:kennlint // benchtest: sparse file above the size limit
	require.NoError(t, f.Close())
	_, _, err = ReadConversationImage(ctx, dir, oversized)
	require.ErrorContains(t, err, "image asset exceeds")
	assert.NotErrorIs(t, err, os.ErrNotExist)
}
