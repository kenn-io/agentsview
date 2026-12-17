package sync

import (
	"context"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"go.kenn.io/agentsview/internal/assets"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/t3code"
)

var t3ImageLine = regexp.MustCompile(`^\[Attached image "[^"\r\n]*" is saved at: (.+)\]$`)

func (e *Engine) captureT3Images(ctx context.Context, session parser.ParsedSession, messages []parser.ParsedMessage) {
	if e.t3StatePath == "" || e.idPrefix != "" || e.pathRewriter != nil || !e.isLocalMachineAttribution(session.Machine) {
		return
	}
	switch session.Agent {
	case parser.AgentClaude, parser.AgentCodex, parser.AgentAntigravityCLI:
	default:
		return
	}
	dir := filepath.Join(filepath.Dir(e.t3StatePath), "attachments")
	var ids map[string]bool
	looked := false
	for i := range messages {
		msg := &messages[i]
		if msg.Role != parser.RoleUser {
			continue
		}
		lines := strings.Split(msg.Content, "\n")
		paths := make(map[int]string)
		for n, line := range lines {
			match := t3ImageLine.FindStringSubmatch(line)
			if match == nil || filepath.Dir(match[1]) != dir || filepath.Clean(match[1]) != match[1] {
				continue
			}
			if !looked {
				looked = true
				var err error
				ids, err = t3code.SessionAttachmentIDs(ctx, e.t3StatePath, session.ID, session.Agent)
				if err != nil {
					log.Printf("T3 attachment lookup: %v", err)
					return
				}
			}
			name := filepath.Base(match[1])
			if ids[strings.TrimSuffix(name, filepath.Ext(name))] {
				paths[n] = name
			}
		}
		if len(paths) == 0 || (len(msg.Images) > 0 && len(msg.Images) < len(paths)) {
			continue
		}
		var images []parser.MessageImage
		var root *os.Root
		if len(msg.Images) == 0 {
			root, _ = os.OpenRoot(dir)
		}
		for n := range lines {
			name, exists := paths[n]
			if !exists {
				continue
			}
			if len(msg.Images) > 0 {
				lines[n] = ""
				continue
			}
			if root == nil {
				continue
			}
			image, ok := readT3Image(root, name)
			if ok {
				images = append(images, image)
				lines[n] = ""
			}
		}
		if root != nil {
			root.Close()
		}
		// Remove only the captured lines, preserving all other text and line breaks.
		out := make([]string, 0, len(lines))
		for n, line := range lines {
			if _, candidate := paths[n]; candidate && line == "" {
				continue
			}
			out = append(out, line)
		}
		msg.Content = strings.Join(out, "\n")
		msg.ContentLength = len(msg.Content)
		parser.AddUserImages(msg, images)
	}
}

func readT3Image(root *os.Root, name string) (parser.MessageImage, bool) {
	info, err := root.Lstat(name)
	if err != nil || !info.Mode().IsRegular() || info.Size() > parser.MaxPromptImageBytes {
		return parser.MessageImage{}, false
	}
	f, err := root.Open(name)
	if err != nil {
		return parser.MessageImage{}, false
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
		return parser.MessageImage{}, false
	}
	body, err := io.ReadAll(io.LimitReader(f, parser.MaxPromptImageBytes+1))
	if err != nil || len(body) > parser.MaxPromptImageBytes {
		return parser.MessageImage{}, false
	}
	media := http.DetectContentType(body)
	ref, err := assets.Reference(media, body)
	if err != nil {
		return parser.MessageImage{}, false
	}
	return parser.MessageImage{Reference: ref, MediaType: media, Body: body}, true
}
