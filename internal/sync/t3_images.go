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
	"go.kenn.io/agentsview/internal/timeutil"
)

var t3ImageLine = regexp.MustCompile(`^\[Attached image "[^\r\n]*" is saved at: (.+)\]$`)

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
		if msg.Role != parser.RoleUser || msg.IsSystem {
			continue
		}
		lines := strings.Split(msg.Content, "\n")
		paths := make(map[int]string)
		candidates := make(map[int]string)
		for n, line := range lines {
			match := t3ImageLine.FindStringSubmatch(line)
			if match == nil || match[1] != filepath.Join(dir, filepath.Base(match[1])) {
				continue
			}
			candidates[n] = match[1]
			if !looked {
				looked = true
				var err error
				ids, err = t3code.SessionAttachmentIDs(ctx, e.t3StatePath, session.ID, session.Agent)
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
		if len(removed) < len(candidates) && len(candidates) > 0 && (e.archiveStore != nil || e.db != nil) {
			prior, err := e.historyStore().GetMessages(ctx, session.ID, msg.Ordinal, 1, true)
			if err == nil && len(prior) == 1 && prior[0].Ordinal == msg.Ordinal && prior[0].Role == string(msg.Role) && !prior[0].IsSystem && prior[0].SourceUUID == msg.SourceUUID && prior[0].Timestamp == timeutil.Format(msg.Timestamp) {
				text, imageLines := parser.SplitUserImageLines(prior[0].Content)
				candidatePaths := make(map[string]bool, len(candidates))
				for _, path := range candidates {
					candidatePaths[path] = true
				}
				withoutPaths := func(content string) string {
					var out []string
					for _, line := range strings.Split(content, "\n") {
						if !t3ImageLine.MatchString(line) {
							out = append(out, line)
						}
					}
					return strings.TrimRight(strings.Join(out, "\n"), "\n")
				}
				count := strings.Count(imageLines, "asset://")
				if count > 0 && count >= len(images) && withoutPaths(msg.Content) == withoutPaths(text) {
					msg.Content = prior[0].Content
					images = nil
					for path := range candidatePaths {
						removed[path] = true
					}
					for _, line := range strings.Split(text, "\n") {
						if match := t3ImageLine.FindStringSubmatch(line); match != nil {
							delete(removed, match[1])
						}
					}
				}
			}
		}
		if msg.DialogueText != nil && len(removed) > 0 {
			var dialogue []string
			for _, line := range strings.Split(*msg.DialogueText, "\n") {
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
	if err != nil || !opened.Mode().IsRegular() {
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
