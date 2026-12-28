package cursor

import (
	"context"
	"path"
	"slices"
	"strings"

	"go.kenn.io/agentsview/internal/parser"
)

func (p *cursorProvider) S3Scanner() parser.S3SessionScanner {
	return cursorS3Scanner()
}

func cursorS3Scanner() parser.S3SessionScanner {
	return parser.S3SessionScanner{
		Agent:   parser.AgentCursor,
		Keep:    keepCursorS3Session,
		Project: cursorS3Project,
	}
}

func cursorS3Project(_ string, segs []string) string {
	if len(segs) == 0 {
		return ""
	}
	if len(segs) >= 3 && segs[1] == "agent-transcripts" {
		project := DecodeCursorProjectDir(segs[0])
		if project == "" {
			return "unknown"
		}
		return project
	}
	return segs[0]
}

type cursorS3Transcript struct {
	root string
	file parser.DiscoveredFile
}

func discoverCursorS3ByRoot(
	ctx context.Context, roots []string,
) (map[string][]parser.DiscoveredFile, error) {
	var candidates []cursorS3Transcript
	for _, root := range roots {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !parser.IsS3URI(root) {
			continue
		}
		files, err := parser.S3PrefixScan(root, cursorS3Scanner())
		if err != nil {
			parser.RecordS3ListingErrors(ctx, err.Error())
			continue
		}
		for _, file := range files {
			candidates = append(candidates, cursorS3Transcript{
				root: root,
				file: file,
			})
		}
	}

	byRoot := make(map[string][]parser.DiscoveredFile)
	for _, transcript := range preferCursorS3Transcripts(roots, candidates) {
		byRoot[transcript.root] = append(
			byRoot[transcript.root], transcript.file,
		)
	}
	return byRoot, nil
}

// keepCursorS3Session accepts the documented harvest layout
// <project>/<id>.{jsonl,txt} and the local Cursor layouts under
// <project>/agent-transcripts/, including a parent session's subagents
// directory. Other .jsonl/.txt objects are ignored.
func keepCursorS3Session(_ string, segs []string) bool {
	_, ok := cursorS3TranscriptLocation(segs)
	return ok
}

func cursorS3TranscriptLocation(segs []string) (cursorTranscriptLocation, bool) {
	if len(segs) == 2 {
		loc := cursorTranscriptLocation{ProjectDir: segs[0], RawID: strings.TrimSuffix(segs[1], path.Ext(segs[1]))}
		return loc, cursorS3TranscriptName(segs[1])
	}
	loc, ok := parseCursorTranscriptRelParts(segs)
	return loc, ok && parser.IsValidSessionID(loc.RawID)
}

func cursorS3TranscriptName(name string) bool {
	if !IsCursorTranscriptExt(name) {
		return false
	}
	stem := strings.TrimSuffix(name, path.Ext(name))
	return parser.IsValidSessionID(stem)
}

// CursorS3SourceRoots orders S3 roots from broadest to narrowest for source lookup.
func CursorS3SourceRoots(roots []string) []string {
	roots = slices.DeleteFunc(slices.Clone(roots), func(root string) bool { return !parser.IsS3URI(root) })
	slices.SortFunc(roots, func(a, b string) int { return len(a) - len(b) })
	return roots
}

// CursorS3SourceKey identifies alternatives using roots ordered by CursorS3SourceRoots.
func CursorS3SourceKey(roots []string, uri string) string {
	for _, root := range roots {
		rel, ok := parser.S3RelativePath(root, uri)
		if !ok {
			continue
		}
		if loc, ok := cursorS3TranscriptLocation(strings.Split(rel, "/")); ok {
			return parser.S3MachineForProvider(root, "cursor") + "/" + loc.ProjectDir + "/" + loc.RawID
		}
	}
	return ""
}

// preferCursorS3Transcripts keeps one object per machine, project and session stem
// across all configured S3 roots. Precedence matches local Cursor discovery: a
// session's own nested <id>/<id>.ext or flat <id>.ext over a copy in another
// session's subagents/<id>.ext, then .jsonl over .txt, then nested over flat,
// then lexical path.
func preferCursorS3Transcripts(
	roots []string,
	transcripts []cursorS3Transcript,
) []cursorS3Transcript {
	roots = CursorS3SourceRoots(roots)
	best := make(map[string]cursorS3Transcript, len(transcripts))
	order := make([]string, 0, len(transcripts))
	for _, transcript := range transcripts {
		file := transcript.file
		k := CursorS3SourceKey(roots, file.Path)
		prev, ok := best[k]
		if !ok {
			best[k] = transcript
			order = append(order, k)
			continue
		}
		if cursorS3Prefers(file, prev.file) {
			best[k] = transcript
		}
	}
	out := make([]cursorS3Transcript, 0, len(order))
	for _, k := range order {
		out = append(out, best[k])
	}
	return out
}

func cursorS3Prefers(candidate, current parser.DiscoveredFile) bool {
	candRank := cursorS3LayoutRank(candidate.Path)
	currRank := cursorS3LayoutRank(current.Path)
	if (candRank > cursorS3LayoutSubagent) != (currRank > cursorS3LayoutSubagent) {
		return candRank > cursorS3LayoutSubagent
	}
	candJSONL := strings.HasSuffix(candidate.Path, ".jsonl")
	currJSONL := strings.HasSuffix(current.Path, ".jsonl")
	if candJSONL != currJSONL {
		return candJSONL
	}
	if candRank != currRank {
		return candRank > currRank
	}
	return candidate.Path < current.Path
}

const (
	cursorS3LayoutSubagent = iota
	cursorS3LayoutFlat
	cursorS3LayoutNested
)

// cursorS3LayoutRank classifies an object by the local layout it mirrors. A
// harvest project that happens to be named subagents is still flat: the
// subagent rank needs the agent-transcripts marker two levels up.
func cursorS3LayoutRank(uri string) int {
	stem := strings.TrimSuffix(path.Base(uri), path.Ext(uri))
	dir := path.Dir(uri)
	switch {
	case path.Base(dir) == stem:
		return cursorS3LayoutNested
	case path.Base(dir) == cursorSubagentsDirName &&
		path.Base(path.Dir(path.Dir(dir))) == "agent-transcripts":
		return cursorS3LayoutSubagent
	default:
		return cursorS3LayoutFlat
	}
}
