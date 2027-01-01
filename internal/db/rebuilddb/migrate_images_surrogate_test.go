package rebuilddb

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
)

func TestImageMigrationAndAssetWalkHandleAdjacentLoneSurrogate(t *testing.T) {
	t.Parallel()
	// 1x1 PNG data URI alongside a text block containing a lone UTF-16 surrogate.
	const tinyPNG = "data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg=="
	content := `[{"type":"text","text":"bad \ud83d text"},{"type":"input_image","image_url":"` + tinyPNG + `"}]`

	stats := countMigratable(content)
	assert.Equal(t, int64(1), stats.Payloads)
	assert.Positive(t, stats.DecodedBytes)

	migrated, err := db.MigrateToolResultImages(content, func(mediaType string, data []byte) (string, bool, error) {
		return "asset://img-1.png", true, nil
	})
	require.NoError(t, err)
	assert.Contains(t, migrated, "asset://img-1.png")

	var refs []string
	err = db.WalkAssetReferences(nil, migrated, true, func(ref string) error {
		refs = append(refs, ref)
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"asset://img-1.png"}, refs)
}
