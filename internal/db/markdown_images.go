package db

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"path/filepath"
	"sort"
	"strings"

	"github.com/yuin/goldmark/v2/ast"
	"github.com/yuin/goldmark/v2/parser"
	"go.kenn.io/agentsview/internal/assets"
	sessionparser "go.kenn.io/agentsview/internal/parser"
)

func WalkMarkdownImages(markdown parser.Parser, content string, visit func(string) error) error {
	return ast.Walk(parseAssetMarkdown(markdown, content), func(node ast.Node, entering bool) (ast.WalkStatus, error) {
		if image, ok := node.(*ast.Image); ok && entering {
			return ast.WalkContinue, visit(image.Destination.Value([]byte(content)))
		}
		return ast.WalkContinue, nil
	})
}

// parseAssetMarkdown skips parsing content with no retained image. A nil
// parser is built only when the content needs one.
func parseAssetMarkdown(markdown parser.Parser, content string) ast.Node {
	if !strings.Contains(content, "asset://") && !strings.Contains(content, "data:image/") {
		return ast.NewDocument()
	}
	if markdown == nil {
		markdown = parser.New()
	}
	return markdown.Parse([]byte(content))
}

func AssetImageDigest(ref string) (string, string, bool) {
	if !strings.HasPrefix(ref, "asset://") {
		return "", "", false
	}
	name := strings.TrimPrefix(ref, "asset://")
	if !assets.ImageName(name) {
		return "", "", false
	}
	ext := filepath.Ext(name)
	return strings.TrimSuffix(name, ext), ext, true
}

// MarkdownAssetImages excludes links and code examples by walking image nodes.
func MarkdownAssetImages(content string) []RetainedImage {
	var images []RetainedImage
	_ = WalkMarkdownImages(nil, content, func(ref string) error {
		if image, ok := retainedMarkdownImage(ref, len(images)); ok {
			images = append(images, image)
		}
		return nil
	})
	return images
}

func retainedMarkdownImage(ref string, index int) (RetainedImage, bool) {
	if digest, ext, ok := AssetImageDigest(ref); ok {
		mediaType, _ := assets.MediaTypeForExt(ext)
		return RetainedImage{Index: index, MediaType: mediaType, SHA256: digest}, true
	}
	raw, err := json.Marshal(ref)
	if err != nil {
		return RetainedImage{}, false
	}
	hash := sha256.New()
	mediaType, size, _, ok := streamInlineData(raw, hash, true)
	return RetainedImage{Index: index, MediaType: mediaType, Size: new(size), SHA256: hex.EncodeToString(hash.Sum(nil))}, ok
}

type imageEdit struct {
	start, end int
	text       string
}

// newImageEdit replaces a parsed image destination. An empty value means the
// image was deleted: the whole image is replaced when its syntax can be bounded
// by text search, and only the link is emptied otherwise.
func newImageEdit(content string, start, stop int, value string) imageEdit {
	open := strings.LastIndex(content[:start], "![")
	if value == "" && open >= 0 && strings.Index(content[open:start], "](") == start-open-2 &&
		strings.HasPrefix(content[stop:], ")") {
		return imageEdit{open, stop + 1, sessionparser.ImageUnavailable}
	}
	return imageEdit{start, stop, value}
}

// projectMarkdownAssetImages replaces only parsed image destinations.
func projectMarkdownAssetImages(content string, resolve func(string) (string, error)) (string, error) {
	var edits []imageEdit
	seen := map[int]bool{}
	err := ast.Walk(parseAssetMarkdown(nil, content), func(node ast.Node, entering bool) (ast.WalkStatus, error) {
		image, ok := node.(*ast.Image)
		if !ok || !entering {
			return ast.WalkContinue, nil
		}
		ref := image.Destination.Value([]byte(content))
		if !strings.HasPrefix(ref, "asset://") {
			return ast.WalkContinue, nil
		}
		if image.Destination.IsOwned() {
			return ast.WalkStop, errors.New("image destination has no source span")
		}
		pos := image.Destination.Index()
		if seen[pos.Start] {
			return ast.WalkContinue, nil
		}
		value, err := resolve(ref)
		if err != nil {
			return ast.WalkStop, err
		}
		seen[pos.Start] = true
		edits = append(edits, newImageEdit(content, pos.Start, pos.Stop, value))
		return ast.WalkContinue, nil
	})
	if err != nil {
		return "", err
	}
	sort.Slice(edits, func(i, j int) bool { return edits[i].start > edits[j].start })
	for _, e := range edits {
		content = content[:e.start] + e.text + content[e.end:]
	}
	return content, nil
}
