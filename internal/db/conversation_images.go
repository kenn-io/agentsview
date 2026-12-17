package db

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"go.kenn.io/agentsview/internal/assets"
)

// ConversationImage describes a stored image referenced by a message.
type ConversationImage struct {
	SHA256      string `json:"sha256"`
	MediaType   string `json:"media_type,omitzero"`
	ByteSize    int64  `json:"byte_size,omitzero"`
	Unavailable bool   `json:"unavailable,omitzero"`
}

// ReadConversationImage reads and verifies a passive image from the asset store.
func ReadConversationImage(ctx context.Context, dir, sha string) ([]byte, string, error) {
	if digest, _, ok := assetImageDigest("asset://" + sha + ".png"); !ok || digest != sha {
		return nil, "", errors.New("invalid image SHA-256")
	}
	for _, ext := range []string{".png", ".jpg", ".jpeg", ".webp", ".gif"} {
		body, _, err := readImageAsset(ctx, "asset://"+sha+ext, dir, assets.MaxImageBytes, nil, nil)
		if err != nil {
			if ctx.Err() != nil {
				return nil, "", ctx.Err()
			}
			continue
		}
		media := http.DetectContentType(body)
		if _, ok := assets.ExtForMediaType(media); !ok {
			continue
		}
		return body, media, nil
	}
	return nil, "", fmt.Errorf("image %s is unavailable", sha)
}

func conversationImages(ctx context.Context, dir, content string) []ConversationImage {
	var result []ConversationImage
	for _, image := range MarkdownAssetImages(content) {
		if image.Size != nil {
			continue
		}
		entry := ConversationImage{SHA256: image.SHA256}
		body, media, err := ReadConversationImage(ctx, dir, image.SHA256)
		if err != nil {
			entry.Unavailable = true
		} else {
			entry.MediaType, entry.ByteSize = media, int64(len(body))
		}
		result = append(result, entry)
	}
	return result
}
