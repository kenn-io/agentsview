package sessionwrite

import (
	"context"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"go.kenn.io/agentsview/internal/assets"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/t3code"
	"go.kenn.io/agentsview/internal/timeutil"
)

var t3ImageLine = regexp.MustCompile(`^\[Attached image "[^\r\n]*" is saved at: (.+)\]$`)

func (w *Writer) CaptureT3Images(ctx context.Context, session parser.ParsedSession, messages []parser.ParsedMessage) {
	if w.IDPrefix != "" || w.PathRewriter != nil || !w.isLocalMachineAttribution(session.Machine) {
		return
	}
	switch session.Agent {
	case parser.AgentClaude, parser.AgentCodex, parser.AgentAntigravityCLI:
	default:
		return
	}
	dir := filepath.Join(filepath.Dir(w.T3StatePath), "attachments")
	var ids map[string]bool
	var saved []db.Message
	savedLoaded := false
	looked := false
	for i := range messages {
		msg := &messages[i]
		if msg.Role != parser.RoleUser || msg.IsSystem {
			continue
		}
		lines := strings.Split(msg.Content, "\n")
		paths := make(map[int]string)
		candidates := make(map[int]string)
		for n, line := range lines {
			match := t3ImageLine.FindStringSubmatch(line)
			if match == nil {
				continue
			}
			candidates[n] = match[1]
			if match[1] != filepath.Join(dir, filepath.Base(match[1])) {
				continue
			}
			if !looked {
				looked = true
				var err error
				ids, err = t3code.SessionAttachmentIDs(ctx, w.T3StatePath, session.ID, session.Agent)
				if err != nil {
					log.Printf("T3 attachment lookup: %v", err)
				}
			}
			name := filepath.Base(match[1])
			if ids[strings.TrimSuffix(name, filepath.Ext(name))] {
				paths[n] = name
			}
		}
		if len(msg.Images) > 0 && len(msg.Images) < len(paths) {
			continue
		}
		var images []parser.MessageImage
		var root *os.Root
		if len(msg.Images) == 0 && len(paths) > 0 {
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
		// Remove only captured lines, preserving the remaining text.
		out := make([]string, 0, len(lines))
		for n, line := range lines {
			if _, candidate := paths[n]; candidate && line == "" {
				continue
			}
			out = append(out, line)
		}
		msg.Content = strings.Join(out, "\n")
		removed := make(map[string]bool)
		for n := range paths {
			if lines[n] == "" {
				removed[candidates[n]] = true
			}
		}
		if len(removed) > 0 {
			msg.Content = strings.TrimRight(msg.Content, "\n")
		}
		if len(removed) < len(candidates) {
			if !savedLoaded {
				savedLoaded = true
				saved, _ = w.historyStore().GetAllMessages(ctx, session.ID)
			}
			if prior, text := matchingT3Message(saved, *msg); prior != nil {
				msg.Content = prior.Content
				images = nil
				for _, path := range candidates {
					removed[path] = true
				}
				for line := range strings.SplitSeq(text, "\n") {
					if match := t3ImageLine.FindStringSubmatch(line); match != nil {
						delete(removed, match[1])
					}
				}
			}
		}
		if msg.DialogueText != nil && len(removed) > 0 {
			var dialogue []string
			for line := range strings.SplitSeq(*msg.DialogueText, "\n") {
				match := t3ImageLine.FindStringSubmatch(line)
				if match == nil || !removed[match[1]] {
					dialogue = append(dialogue, line)
				}
			}
			*msg.DialogueText = strings.TrimRight(strings.Join(dialogue, "\n"), "\n")
		}
		msg.ContentLength = len(msg.Content)
		parser.AddUserImages(msg, images)
	}
}

func matchingT3Message(saved []db.Message, msg parser.ParsedMessage) (*db.Message, string) {
	withoutPaths := func(content string) string {
		text, _ := parser.SplitUserImageLines(content)
		var lines []string
		for line := range strings.SplitSeq(text, "\n") {
			if !t3ImageLine.MatchString(line) {
				lines = append(lines, line)
			}
		}
		return strings.TrimRight(strings.Join(lines, "\n"), "\n")
	}
	var match *db.Message
	for i := range saved {
		prior := &saved[i]
		if prior.Role != string(msg.Role) || prior.IsSystem || prior.SourceUUID != msg.SourceUUID || prior.Timestamp != timeutil.Format(msg.Timestamp) || withoutPaths(prior.Content) != withoutPaths(db.SanitizeUTF8(msg.Content)) {
			continue
		}
		if match != nil {
			return nil, ""
		}
		match = prior
	}
	if match != nil {
		text, imageLines := parser.SplitUserImageLines(match.Content)
		if strings.Contains(imageLines, "![image](") {
			return match, text
		}
	}
	return nil, ""
}

func readT3Image(root *os.Root, name string) (parser.MessageImage, bool) {
	info, err := root.Lstat(name)
	if err != nil || !info.Mode().IsRegular() || info.Size() > assets.MaxImageBytes {
		return parser.MessageImage{}, false
	}
	body, err := root.ReadFile(name)
	if err != nil {
		return parser.MessageImage{}, false
	}
	media := http.DetectContentType(body)
	ref, err := assets.Reference(media, body)
	if err != nil {
		return parser.MessageImage{}, false
	}
	return parser.MessageImage{Reference: ref, MediaType: media, Body: body}, true
}
