package db

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/assets"
)

// fakePut returns a deterministic asset:// reference without writing any file.
func fakePut(mediaType string, _ []byte) (string, bool, error) {
	ext, ok := assets.ExtForMediaType(mediaType)
	if !ok {
		return "", false, fmt.Errorf("unsupported: %s", mediaType)
	}
	return "asset://fake" + ext, true, nil
}

// errorPut always returns an error.
func errorPut(_ string, _ []byte) (string, bool, error) {
	return "", false, errors.New("forced put failure")
}

// hexSHA256 computes the lowercase hex SHA-256 of b.
func hexSHA256(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// TestToolImageMigrationContract verifies the core migration contract:
//   - A migratable block gains image_ref and a markdown text.
//   - A neighboring input_audio block stays byte-identical.
//   - A version:7 placeholder stays byte-identical.
//   - A failing put returns the original input plus the error.
//
// Boundary: 2 blocks preserved byte-identical.
func TestToolImageMigrationContract(t *testing.T) {
	t.Parallel()
	audioBlock := `{"type":"input_audio","data":"dGVzdA==","format":"wav"}`
	placeholderV7 := `{"type":"agentsview_image","version":7,"text":"[Image]","media_type":"image/png","byte_size":3}`
	inlineBlock := `{"type":"input_image","image_url":"data:image/png;base64,AAEC"}`

	content := "[" + audioBlock + "," + inlineBlock + "," + placeholderV7 + "]"

	projected, err := MigrateToolResultImages(content, fakePut)
	require.NoError(t, err)

	var blocks []json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(projected), &blocks))
	require.Len(t, blocks, 3)

	// migrateToolResultImageArray re-emits skipped blocks through a bytes.Buffer
	// unchanged, so exact byte identity (not just JSON equality) is required.
	assert.Equal(t, audioBlock, string(blocks[0]))
	assert.Equal(t, placeholderV7, string(blocks[2]))
	t.Logf("2 blocks preserved byte-identical: preserved=2, migrated=1")

	// Migrated block has image_ref and markdown text.
	var migrated map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(blocks[1], &migrated))
	assert.Contains(t, string(migrated["image_ref"]), "asset://")
	assert.Contains(t, string(migrated["text"]), "![Image:")
	assert.Contains(t, string(migrated["text"]), "asset://")
	assert.Equal(t, `"agentsview_image"`, string(migrated["type"]))
	assert.Equal(t, `1`, string(migrated["version"]))

	// A failing put returns original content and the error.
	result, err2 := MigrateToolResultImages(content, errorPut)
	require.Error(t, err2)
	assert.Equal(t, content, result)
}

// TestMigrateSummaryPutFailurePreservesContent verifies that a failure in a
// later summary section returns the original content.
func TestMigrateSummaryPutFailurePreservesContent(t *testing.T) {
	t.Parallel()
	content := "agent-a:\n" + testInlineImageContent() +
		"\n\nagent-b:\n" + testInlineImageContent()

	calls := 0
	put := func(mediaType string, body []byte) (string, bool, error) {
		calls++
		if calls == 1 {
			return fakePut(mediaType, body)
		}
		return "", false, errors.New("forced put failure in the second section")
	}

	got, err := MigrateToolResultImages(content, put)
	require.Error(t, err)
	assert.Equal(t, content, got)
	assert.Equal(t, 2, calls, "the first section must migrate before the failure")
}
