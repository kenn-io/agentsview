package parser

import (
	"bytes"
	"encoding/base64"
	"regexp"
	"strings"

	"github.com/tidwall/gjson"
	"go.kenn.io/agentsview/internal/assets"
)

const maxPromptImageBytes = 20 << 20

// MessageImage holds a prompt image until the archive publishes its asset.
type MessageImage struct {
	Reference string
	MediaType string
	Body      []byte
}

type promptImages struct {
	images      []MessageImage
	unavailable int
}

func (p *promptImages) add(payload string) {
	// Check the length before allocating decoded bytes. The strict decoder
	// still validates padding and the final base64 quantum.
	if payload != "" && base64.RawStdEncoding.DecodedLen(len(strings.TrimRight(payload, "="))) <= maxPromptImageBytes &&
		len(payload) <= base64.StdEncoding.EncodedLen(maxPromptImageBytes) {
		var body bytes.Buffer
		if mediaType, ok := decodePassiveImage(payload, &body); ok {
			ref, err := assets.Reference(mediaType, body.Bytes())
			if err == nil {
				p.images = append(p.images, MessageImage{Reference: ref, MediaType: mediaType, Body: body.Bytes()})
				return
			}
		}
	}
	p.unavailable++
}

func (p promptImages) empty() bool { return len(p.images) == 0 && p.unavailable == 0 }

func (p promptImages) appendTo(msg *ParsedMessage) {
	if p.empty() {
		return
	}
	lines := make([]string, 0, p.unavailable+len(p.images))
	for range p.unavailable {
		lines = append(lines, ImageUnavailable)
	}
	for _, img := range p.images {
		lines = append(lines, "![image]("+img.Reference+")")
	}
	suffix := strings.Join(lines, "\n")
	msg.userImageSuffix = suffix
	if msg.Content != "" {
		msg.userImageSuffix = "\n\n" + suffix
	}
	msg.Content += msg.userImageSuffix
	msg.ContentLength = len(msg.Content)
	if msg.DialogueText != nil {
		msg.DialogueText = new(appendUserImageLines(*msg.DialogueText, suffix))
	}
	msg.Images = p.images
}

func appendUserImageLines(text, suffix string) string {
	if suffix == "" || text == "" {
		return text + suffix
	}
	return text + "\n\n" + suffix
}

func claudePromptImages(content gjson.Result) promptImages {
	var images promptImages
	if content.IsArray() {
		content.ForEach(func(_, block gjson.Result) bool {
			if block.Get("type").Str == "image" {
				var payload string
				if block.Get("source.type").Str == "base64" {
					payload = block.Get("source.data").Str
				}
				images.add(payload)
			}
			return true
		})
	}
	return images
}

func codexPromptImages(payload gjson.Result) promptImages {
	var images promptImages
	payload.Get("content").ForEach(func(_, block gjson.Result) bool {
		if block.Get("type").Str == "input_image" {
			data, isData := strings.CutPrefix(block.Get("image_url").Str, "data:")
			_, encoded, isBase64 := strings.Cut(data, ";base64,")
			if !isData || !isBase64 {
				encoded = ""
			}
			images.add(encoded)
		}
		return true
	})
	return images
}

// Keep this line format in sync with MessageContent.svelte.
var userImageLine = regexp.MustCompile(`^!\[image\]\((asset://[a-f0-9]{64}\.(?:png|jpg|jpeg|webp|gif)|data:image/(?:png|jpeg|webp|gif);base64,[A-Za-z0-9+/=]+)\)$`)

func splitUserImageSuffix(content string) (text, suffix string) {
	end := len(content)
	for end > 0 {
		start := strings.LastIndexByte(content[:end], '\n') + 1
		line := content[start:end]
		if line != ImageUnavailable && !userImageLine.MatchString(line) {
			break
		}
		end = max(0, start-1)
	}
	if end == len(content) {
		return content, ""
	}
	return strings.TrimSuffix(content[:end], "\n"), strings.TrimPrefix(content[end:], "\n")
}

// DowngradeUserImageAssets replaces unavailable assets in the trailing image
// lines, leaving earlier markdown and inline data images intact.
func DowngradeUserImageAssets(content string, unavailable func(ref string) bool) string {
	text, suffix := splitUserImageSuffix(content)
	if suffix == "" {
		return content
	}
	var missing, retained []string
	changed := false
	for line := range strings.SplitSeq(suffix, "\n") {
		if line == ImageUnavailable {
			missing = append(missing, line)
			continue
		}
		ref := strings.TrimSuffix(strings.TrimPrefix(line, "![image]("), ")")
		if strings.HasPrefix(ref, "asset://") && unavailable(ref) {
			missing = append(missing, ImageUnavailable)
			changed = true
		} else {
			retained = append(retained, line)
		}
	}
	if !changed {
		return content
	}
	return appendUserImageLines(text, strings.Join(append(missing, retained...), "\n"))
}
