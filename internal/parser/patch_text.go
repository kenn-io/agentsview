package parser

import (
	"slices"
	"strings"

	"github.com/tidwall/gjson"
)

// codexApplyPatchText extracts the patch body from an apply_patch call's
// parsed arguments, falling back to the raw argument string when it is
// itself patch text.
func codexApplyPatchText(args gjson.Result, rawArgs string) string {
	patch := codexArgString(args, "patch")
	if patch == "" {
		patch = args.Get("input").Str
	}
	if patch == "" && strings.Contains(rawArgs, "*** Begin Patch") {
		patch = rawArgs
	}
	return patch
}

// ExtractPatchedFiles returns the distinct file paths named by Codex
// apply_patch headers, in patch order.
func ExtractPatchedFiles(patch string) []string {
	return extractPatchedFiles(patch)
}

func extractPatchedFiles(patch string) []string {
	if patch == "" {
		return nil
	}

	var files []string
	seen := make(map[string]struct{})
	forEachPatchHeader(strings.Split(patch, "\n"), func(_ int, _ bool, file string) bool {
		if file != "" {
			if _, ok := seen[file]; !ok {
				seen[file] = struct{}{}
				files = append(files, file)
			}
		}
		return true
	})
	return files
}

// forEachPatchHeader visits file headers and move destinations in patch order.
// section is true for a header that starts a new file section.
func forEachPatchHeader(lines []string, visit func(index int, section bool, file string) bool) {
	for i, line := range lines {
		for _, prefix := range []string{
			"*** Add File: ",
			"*** Update File: ",
			"*** Delete File: ",
			"*** Move to: ",
		} {
			if !strings.HasPrefix(line, prefix) {
				continue
			}
			file := strings.TrimSpace(strings.TrimPrefix(line, prefix))
			if !visit(i, prefix != "*** Move to: ", file) {
				return
			}
			break
		}
	}
}

// PatchSection returns the sections of a patch that name path.
func PatchSection(patch, path string) string {
	var sections []string
	var section []string
	flush := func() {
		if len(section) == 0 {
			return
		}
		text := strings.Join(section, "\n")
		if slices.Contains(extractPatchedFiles(text), path) {
			sections = append(sections, text)
		}
	}
	for line := range strings.SplitSeq(patch, "\n") {
		if strings.HasPrefix(line, "*** Add File: ") || strings.HasPrefix(line, "*** Update File: ") || strings.HasPrefix(line, "*** Delete File: ") {
			flush()
			section = nil
		}
		section = append(section, line)
	}
	flush()
	return strings.Join(sections, "\n")
}
