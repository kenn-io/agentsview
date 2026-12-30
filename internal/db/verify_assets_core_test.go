package db

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProjectMarkdownAssetImagesDeleted(t *testing.T) {
	t.Parallel()
	content := "before ![caption](asset://image.png) after"
	got, err := projectMarkdownAssetImages(content, func(string) (string, error) { return "", nil })
	require.NoError(t, err)
	assert.Equal(t, "before [image unavailable] after", got)
}
