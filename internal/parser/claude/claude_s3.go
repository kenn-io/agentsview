package claude

import (
	"slices"
	"sort"
	"strings"

	"go.kenn.io/agentsview/internal/parser"
)

func (p *claudeProvider) S3Scanner() parser.S3SessionScanner {
	return ClaudeS3Scanner()
}

func (p *claudeProvider) S3SessionID(uri string) string {
	name := parser.PathBase(uri)
	id, ok := strings.CutSuffix(name, ".jsonl")
	if !ok {
		return ""
	}
	return id
}

func (p *claudeProvider) S3TempRelPath(objectPath string) (string, error) {
	return parser.S3TempRelPathAfterRawAgent(objectPath, string(parser.AgentClaude), nil)
}

func (p *claudeProvider) S3StatSession(uri string) (parser.S3Object, error) {
	return StatClaudeS3Session(uri)
}

func (p *claudeProvider) S3PostFetchHydrate(
	tempDir, tempPath, configuredRoot, objectURI string,
) error {
	return nil
}

// ClaudeS3SubagentMetaURI returns the sibling .meta.json object URI for a
// Claude subagent transcript under .../subagents/.../agent-*.jsonl.
func ClaudeS3SubagentMetaURI(uri string) (string, bool) {
	sessionPath, ok := strings.CutSuffix(uri, ".jsonl")
	if !ok || !strings.HasPrefix(parser.PathBase(sessionPath), "agent-") {
		return "", false
	}
	if !strings.Contains(sessionPath, "/subagents/") {
		return "", false
	}
	return sessionPath + ".meta.json", true
}

// StatClaudeS3Session returns metadata for a Claude transcript plus matching
// tool-result and subagent .meta.json sidecars that can change parsed content
// without changing JSONL.
func StatClaudeS3Session(uri string) (parser.S3Object, error) {
	obj, err := parser.StatS3ObjectFunc(uri)
	if err != nil {
		return parser.S3Object{}, err
	}
	obj = foldClaudeS3SidecarMetadata(obj, func(root string) []parser.S3Object {
		objects, err := parser.ListS3Objects(root)
		if err != nil {
			return nil
		}
		return objects
	})
	if metaURI, ok := ClaudeS3SubagentMetaURI(obj.URI); ok {
		if metaObj, metaErr := parser.StatS3ObjectFunc(metaURI); metaErr == nil {
			obj = parser.FoldS3ObjectMetadata(obj, metaObj)
		}
	}
	return obj, nil
}

func foldClaudeS3SidecarMetadata(
	obj parser.S3Object, list func(root string) []parser.S3Object,
) parser.S3Object {
	for _, root := range claudeS3SidecarRoots(obj.URI) {
		for _, sidecar := range list(root) {
			obj = parser.FoldS3ObjectMetadata(obj, sidecar)
		}
	}
	return obj
}

func claudeS3SidecarRoots(uri string) []string {
	sessionPath := strings.TrimSuffix(uri, ".jsonl")
	if sessionPath == "" || sessionPath == uri {
		return nil
	}
	roots := []string{sessionPath + "/tool-results"}
	if strings.HasPrefix(parser.PathBase(sessionPath), "agent-") {
		if idx := strings.LastIndex(sessionPath, "/subagents/"); idx > 0 {
			roots = append(roots, sessionPath[:idx]+"/tool-results")
		}
	}
	return roots
}

// ClaudeS3Scanner lists Claude session JSONL under an s3:// projects root,
// mirroring DiscoverClaudeProjects' selection rules:
//   - top-level <project>/<uuid>.jsonl   (skip names starting "agent-")
//   - subagents .../subagents/.../agent-*.jsonl
//
// Project is the first path segment under the root (e.g. "-home-user-proj").
func ClaudeS3Scanner() parser.S3SessionScanner {
	return parser.S3SessionScanner{
		Agent:    parser.AgentClaude,
		Keep:     keepClaudeS3Session,
		Project:  func(_ string, segs []string) string { return segs[0] },
		Sidecars: claudeS3SidecarMatcher,
	}
}

// claudeS3SubagentTranscriptPaths lists candidate subagent transcript objects,
// mirroring the local walk in ClaudeSubagentTranscriptPaths. A root session
// lists its own subagents prefix; a subagent lists the enclosing root's prefix
// so nested descendants can be linked before relationship traversal scopes the
// result. A listing error reads as no subagents, matching the local walk
// swallowing filesystem errors: the caller's usage query degrades to stale
// delegated totals instead of failing.
func claudeS3SubagentTranscriptPaths(sessionPath string) []string {
	base := sessionPath[strings.LastIndex(sessionPath, "/")+1:]
	stem := strings.TrimSuffix(base, ".jsonl")
	if stem == "" {
		return nil
	}
	if strings.HasPrefix(stem, "agent-") {
		const marker = "/subagents/"
		before, _, ok := strings.CutLast(sessionPath, marker)
		if !ok {
			return nil
		}
		prefix := before + "/subagents"
		objects, err := parser.ListS3Objects(prefix)
		if err != nil {
			return nil
		}
		var paths []string
		for _, obj := range objects {
			if obj.URI == sessionPath {
				continue
			}
			name := obj.URI[strings.LastIndex(obj.URI, "/")+1:]
			if strings.HasPrefix(name, "agent-") &&
				strings.HasSuffix(name, ".jsonl") {
				paths = append(paths, obj.URI)
			}
		}
		sort.Strings(paths)
		return paths
	}
	// List the project prefix once so both <session>/subagents/**/agent-*.jsonl
	// and Claude Code 2.0's flat <project>/agent-*.jsonl siblings are found
	// without passing a non-directory prefix to ListS3Objects (which appends '/').
	projPrefix := sessionPath[:strings.LastIndex(sessionPath, "/")+1]
	projDir := strings.TrimSuffix(projPrefix, "/")
	subagentsPrefix := strings.TrimSuffix(sessionPath, ".jsonl") + "/subagents/"
	objects, err := parser.ListS3Objects(projDir)
	if err != nil {
		return nil
	}
	var paths []string
	seen := make(map[string]struct{})
	addPath := func(uri string) {
		if uri == sessionPath {
			return
		}
		if _, dup := seen[uri]; dup {
			return
		}
		seen[uri] = struct{}{}
		paths = append(paths, uri)
	}
	for _, obj := range objects {
		if strings.HasPrefix(obj.URI, subagentsPrefix) {
			name := obj.URI[strings.LastIndex(obj.URI, "/")+1:]
			if strings.HasPrefix(name, "agent-") &&
				strings.HasSuffix(name, ".jsonl") {
				addPath(obj.URI)
			}
			continue
		}
		rel, ok := strings.CutPrefix(obj.URI, projPrefix)
		if !ok || strings.Contains(rel, "/") {
			continue
		}
		if strings.HasPrefix(rel, "agent-") && strings.HasSuffix(rel, ".jsonl") {
			addPath(obj.URI)
		}
	}
	sort.Strings(paths)
	return paths
}

// keepClaudeS3Session selects Claude transcript objects: a top-level
// <project>/<session>.jsonl (including Claude Code 2.0's <project>/agent-*.jsonl
// sidechain subagents, excluding any subagents path), or a subagent under
// .../subagents/.../agent-*.jsonl.
func keepClaudeS3Session(rel string, segs []string) bool {
	if !strings.HasSuffix(rel, ".jsonl") || len(segs) < 2 {
		return false
	}
	base := segs[len(segs)-1]
	if len(segs) >= 4 && segs[2] == "subagents" {
		return strings.HasPrefix(base, "agent-")
	}
	return len(segs) == 2 && !slices.Contains(segs, "subagents")
}

// claudeS3SidecarMatcher indexes the listing once for all transcripts.
func claudeS3SidecarMatcher(all []parser.S3Object) func(string) []parser.S3Object {
	objects := slices.Clone(all)
	slices.SortStableFunc(objects, func(a, b parser.S3Object) int { return strings.Compare(a.URI, b.URI) })
	find := func(uri string) int {
		i, _ := slices.BinarySearchFunc(objects, uri, func(obj parser.S3Object, target string) int {
			return strings.Compare(obj.URI, target)
		})
		return i
	}
	return func(uri string) []parser.S3Object {
		var matched []parser.S3Object
		for _, root := range claudeS3SidecarRoots(uri) {
			prefix := strings.TrimSuffix(root, "/") + "/"
			for i := find(prefix); i < len(objects) && strings.HasPrefix(objects[i].URI, prefix); i++ {
				matched = append(matched, objects[i])
			}
		}
		if metaURI, ok := ClaudeS3SubagentMetaURI(uri); ok {
			if i := find(metaURI); i < len(objects) && objects[i].URI == metaURI {
				matched = append(matched, objects[i])
			}
		}
		return matched
	}
}
