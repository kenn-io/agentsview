package db

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestStripToolResultImagesGolden covers placeholders, unsupported headers,
// mixed blocks, and summaries with anonymous sections.
func TestStripToolResultImagesGolden(t *testing.T) {
	t.Parallel()
	inputs := []string{
		// 1. Simple PNG inline.
		`[{"type":"input_image","image_url":"data:image/png;base64,AAEC"}]`,
		// 2. WebP with charset parameter — parseInlineImageHeader requires exactly
		// two semicolon-delimited parts before the comma, so this passes through.
		`[{"type":"input_image","image_url":"data:image/webp;charset=utf-8;base64,AAEC"}]`,
		// 3. Already-stripped placeholder (no-op for strip).
		`[{"type":"agentsview_image","version":1,"text":"[Image: image/png, 3 bytes]","media_type":"image/png","byte_size":3,"sha256":""}]`,
		// 4. Mixed array with non-image blocks.
		`[{"type":"text","text":"before"},{"type":"input_image","image_url":"data:image/png;base64,AAEC"},{"type":"text","text":"after"}]`,
		// 5. Labeled summary with anonymous trailing section.
		"agent-a:\n[{\"type\":\"input_image\",\"image_url\":\"data:image/png;base64,AAEC\"}]\n\n[{\"type\":\"input_image\",\"image_url\":\"data:image/png;base64,AAEC\"}]",
		// 6. Plain text with no images.
		`plain text, no images`,
	}
	want := []string{
		// 1. PNG stripped to placeholder.
		`[{"byte_size":3,"media_type":"image/png","sha256":"","text":"[Image: image/png, 3 bytes]","type":"agentsview_image","version":1}]`,
		// 2. WebP with charset passes through unchanged (3-part header rejected).
		`[{"type":"input_image","image_url":"data:image/webp;charset=utf-8;base64,AAEC"}]`,
		// 3. Already-stripped placeholder passes through unchanged.
		`[{"type":"agentsview_image","version":1,"text":"[Image: image/png, 3 bytes]","media_type":"image/png","byte_size":3,"sha256":""}]`,
		// 4. Mixed array: image stripped, text blocks pass through.
		`[{"type":"text","text":"before"},{"byte_size":3,"media_type":"image/png","sha256":"","text":"[Image: image/png, 3 bytes]","type":"agentsview_image","version":1},{"type":"text","text":"after"}]`,
		// 5. Both labeled sections stripped.
		"agent-a:\n[{\"byte_size\":3,\"media_type\":\"image/png\",\"sha256\":\"\",\"text\":\"[Image: image/png, 3 bytes]\",\"type\":\"agentsview_image\",\"version\":1}]\n\n[{\"byte_size\":3,\"media_type\":\"image/png\",\"sha256\":\"\",\"text\":\"[Image: image/png, 3 bytes]\",\"type\":\"agentsview_image\",\"version\":1}]",
		// 6. Plain text passes through unchanged.
		`plain text, no images`,
	}

	for i, input := range inputs {
		got, _ := StripToolResultImages(input)
		assert.Equal(t, want[i], got, "input %d", i+1)
	}
}
