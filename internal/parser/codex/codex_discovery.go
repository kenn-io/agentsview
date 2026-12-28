package codex

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/tidwall/gjson"
	"go.kenn.io/agentsview/internal/parser"
)

// CodexSourceLabelForRoots uses the outermost matching root for the label.
func CodexSourceLabelForRoots(roots []string, path string) string {
	_, label := CodexSourceLabelRoot(roots, path)
	return label
}

// CodexSourceLabelRoot returns the outermost matching root and its label.
func CodexSourceLabelRoot(roots []string, path string) (string, string) {
	var selected, label string
	for _, root := range roots {
		candidate := parser.CodexSourceLabel(root, path)
		if candidate == "" {
			continue
		}
		rel, err := filepath.Rel(root, selected)
		if selected == "" || (err == nil && filepath.IsLocal(rel)) {
			selected = root
			label = candidate
		}
	}
	return selected, label
}

// CodexLabeledIndexSessions returns the sessions directory for a marked run's index.
func CodexLabeledIndexSessions(root, indexPath string) string {
	if filepath.Base(indexPath) != parser.CodexSessionIndexFilename {
		return ""
	}
	_, sessions := parser.CodexLabeledHome(root, filepath.Dir(indexPath))
	return sessions
}

// walkCodexDayDirs traverses a Codex sessions directory with
// year/month/day structure, calling fn for each valid day directory.
// fn returns false to stop traversal.
func walkCodexDayDirs(
	root string, fn func(dayPath string) bool,
) {
	years, err := os.ReadDir(root)
	if err != nil {
		return
	}
	for _, year := range years {
		if !year.IsDir() || !parser.IsDigits(year.Name()) {
			continue
		}
		yearPath := filepath.Join(root, year.Name())
		months, err := os.ReadDir(yearPath)
		if err != nil {
			continue
		}
		for _, month := range months {
			if !month.IsDir() || !parser.IsDigits(month.Name()) {
				continue
			}
			monthPath := filepath.Join(yearPath, month.Name())
			days, err := os.ReadDir(monthPath)
			if err != nil {
				continue
			}
			for _, day := range days {
				if !day.IsDir() || !parser.IsDigits(day.Name()) {
					continue
				}
				if !fn(filepath.Join(monthPath, day.Name())) {
					return
				}
			}
		}
	}
}

func codexPromptImages(payload gjson.Result) parser.PromptImages {
	var images parser.PromptImages
	payload.Get("content").ForEach(func(_, block gjson.Result) bool {
		if block.Get("type").Str == "input_image" {
			data, isData := strings.CutPrefix(block.Get("image_url").Str, "data:")
			_, encoded, isBase64 := strings.Cut(data, ";base64,")
			if !isData || !isBase64 {
				encoded = ""
			}
			images.Add(encoded)
		}
		return true
	})
	return images
}
