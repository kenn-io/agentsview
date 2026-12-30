package conversationdb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"

	"go.kenn.io/agentsview/internal/assets"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
)

// ConversationImage describes a stored image referenced by a message.
type ConversationImage struct {
	SHA256      string `json:"sha256,omitzero"`
	MediaType   string `json:"media_type,omitzero"`
	ByteSize    int64  `json:"byte_size,omitzero"`
	Unavailable bool   `json:"unavailable,omitzero"`
}

// ReadConversationImage reads and verifies a passive image from the asset store.
func ReadConversationImage(ctx context.Context, dir, sha string) ([]byte, string, error) {
	var lastErr error
	for _, ext := range []string{".png", ".jpg", ".jpeg", ".webp", ".gif"} {
		body, _, err := db.ReadImageAsset(ctx, "asset://"+sha+ext, dir, assets.MaxImageBytes, nil, nil)
		if err != nil {
			if ctx.Err() != nil {
				return nil, "", ctx.Err()
			}
			if lastErr == nil || errors.Is(lastErr, os.ErrNotExist) {
				lastErr = err
			}
			continue
		}
		media := http.DetectContentType(body)
		if _, ok := assets.ExtForMediaType(media); !ok {
			lastErr = fmt.Errorf("unsupported image type %s", media)
			continue
		}
		return body, media, nil
	}
	return nil, "", fmt.Errorf("image %s is unavailable: %w", sha, lastErr)
}

func conversationImages(ctx context.Context, dir, role, content string) []ConversationImage {
	var result []ConversationImage
	appendImages := func(markdown string) {
		for _, image := range db.MarkdownAssetImages(markdown) {
			entry := ConversationImage{SHA256: image.SHA256}
			body, media, err := ReadConversationImage(ctx, dir, image.SHA256)
			if err != nil {
				entry.Unavailable = true
			} else {
				entry.MediaType, entry.ByteSize = media, int64(len(body))
			}
			result = append(result, entry)
		}
	}
	if role != "user" {
		appendImages(content)
		return result
	}
	text, lines := parser.SplitUserImageLines(content)
	if lines != "" {
		for line := range strings.SplitSeq(lines, "\n") {
			if line == parser.ImageUnavailable {
				result = append(result, ConversationImage{Unavailable: true})
			} else {
				appendImages(line)
			}
		}
	}
	appendImages(text)
	return result
}

// ReadConversationMessageBody reads a message's text in mode and, when images
// is set, lists the images in its stored content. It reads nothing when
// neither is needed.
func (store *Conversation) ReadConversationMessageBody(ctx context.Context, tx *sql.Tx, mode, sessionID string, change *db.ConversationChange, images bool) (string, []ConversationImage, error) {
	images = images && change.Gap != "archive_content_excluded"
	if change.Digest == "" && !images {
		return "", nil, nil
	}
	var content, stored string
	columns, dest := conversationBodyColumn(mode), []any{&content}
	if images && mode == "visible" {
		columns, dest = columns+", m.content", append(dest, &stored)
	}
	if err := tx.QueryRowContext(ctx, `SELECT `+columns+` FROM conversation_messages c JOIN messages m ON m.session_id = c.session_id AND m.ordinal = c.ordinal
	 WHERE c.session_id = ? AND c.message_id = ?`, sessionID, change.MessageID).Scan(dest...); err != nil || !images {
		return content, nil, err
	}
	if mode != "visible" {
		stored = content
	}
	list := conversationImages(ctx, store.AssetsDir(), change.Role, stored)
	return content, list, ctx.Err()
}
