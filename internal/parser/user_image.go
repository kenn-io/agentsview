package parser

import (
	"bytes"
	"encoding/base64"
	"regexp"
	"strings"

	"github.com/tidwall/gjson"
	"go.kenn.io/agentsview/internal/assets"
)

// MessageImage holds a prompt image until the archive publishes its asset.
type MessageImage struct {
	Reference string
	MediaType string
	Body      []byte
}

type PromptImages struct {
	Lines  []string
	Images []MessageImage
}

func (p *PromptImages) Add(payload string) {
	// Bound the decoded size before allocating. The strict decoder validates
	// padding and the final base64 quantum.
	if payload != "" && base64.RawStdEncoding.DecodedLen(len(strings.TrimRight(payload, "="))) <= assets.MaxImageBytes {
		var body bytes.Buffer
		if mediaType, ok := decodePassiveImage(payload, &body); ok {
			ref, err := assets.Reference(mediaType, body.Bytes())
			if err == nil {
				p.Lines = append(p.Lines, "![image]("+ref+")")
				p.Images = append(p.Images, MessageImage{Reference: ref, MediaType: mediaType, Body: body.Bytes()})
				return
			}
		}
	}
	p.Lines = append(p.Lines, ImageUnavailable)
}

func (p *PromptImages) Empty() bool { return len(p.Lines) == 0 }

func (p *PromptImages) AppendTo(msg *ParsedMessage) {
	if p.Empty() {
		return
	}
	prefix := strings.Join(p.Lines, "\n")
	msg.Content = PrependUserImageLines(msg.Content, prefix)
	msg.ContentLength = len(msg.Content)
	msg.Images = p.Images
}

// AddUserImages adds captured images to the leading prompt image paragraph.
func AddUserImages(msg *ParsedMessage, images []MessageImage) {
	if len(images) == 0 {
		return
	}
	lines := make([]string, 0, len(images))
	for _, image := range images {
		lines = append(lines, "![image]("+image.Reference+")")
	}
	p := PromptImages{Lines: lines, Images: images}
	p.AppendTo(msg)
}

// PrependUserImageLines keeps attachment lines in their own Markdown paragraph.
func PrependUserImageLines(text, lines string) string {
	if lines == "" || text == "" {
		return lines + text
	}
	return lines + "\n\n" + text
}

// Keep this line format in sync with splitUserImageLines in the frontend.
var userImageLine = regexp.MustCompile(`^!\[image\]\((asset://[a-f0-9]{64}\.(?:png|jpg|jpeg|webp|gif)|data:image/(?:png|jpeg|webp|gif);base64,[A-Za-z0-9+/=]+)\)$`)

// SplitUserImageLines separates the leading attachment paragraph from the
// prompt text. Image examples later in the text are ordinary Markdown.
func SplitUserImageLines(content string) (text, lines string) {
	rest := content
	end := 0
	for rest != "" {
		line, next, _ := strings.Cut(rest, "\n")
		if line != ImageUnavailable && !userImageLine.MatchString(line) {
			break
		}
		end = len(content) - len(rest) + len(line)
		rest = next
	}
	if end == 0 {
		return content, ""
	}
	return strings.TrimPrefix(rest, "\n"), content[:end]
}

// UserImageAssetReference returns the URI from a prompt image line if local.
func UserImageAssetReference(line string) string {
	if ref, ok := strings.CutPrefix(line, "![image](asset://"); ok {
		return "asset://" + strings.TrimSuffix(ref, ")")
	}
	return ""
}

// rewriteUserImageLines replaces selected complete image lines without changing spacing.
func rewriteUserImageLines(content string, replace func(string) bool) (string, int) {
	parts := strings.Split(content, "\n")
	count := 0
	for i, line := range parts {
		if userImageLine.MatchString(line) && replace(line) {
			parts[i] = ImageUnavailable
			count++
		}
	}
	if count == 0 {
		return content, 0
	}
	return strings.Join(parts, "\n"), count
}

// DowngradeUserImageAssets replaces unavailable assets in the leading image lines.
func DowngradeUserImageAssets(content string, unavailable func(ref string) bool) string {
	text, lines := SplitUserImageLines(content)
	if lines == "" {
		return content
	}
	rewritten, count := rewriteUserImageLines(lines, func(line string) bool {
		ref := UserImageAssetReference(line)
		return ref != "" && unavailable(ref)
	})
	if count == 0 {
		return content
	}
	return PrependUserImageLines(text, rewritten)
}

// StripUserImageLines replaces image lines at the start of a prompt.
func StripUserImageLines(content string) (string, int) {
	_, lines := SplitUserImageLines(content)
	rewritten, count := rewriteUserImageLines(lines, func(string) bool { return true })
	return rewritten + content[len(lines):], count
}

// ImageUnavailable stands in for an image the import could not store.
const ImageUnavailable = "[image unavailable]"

// Gemini CLI and Qwen Code use the same image part format.
func GeminiImagePart(part gjson.Result) bool {
	return strings.HasPrefix(part.Get("inlineData.mimeType").Str, "image/") || strings.HasPrefix(part.Get("fileData.mimeType").Str, "image/")
}
