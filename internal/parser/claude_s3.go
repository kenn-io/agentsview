package parser

import (
	"slices"
	"sort"
	"strings"
)

func (p *claudeProvider) S3Scanner() S3SessionScanner {
	return claudeS3Scanner()
}

func (p *claudeProvider) S3SessionID(uri string) string {
	name := pathBase(uri)
	id, ok := strings.CutSuffix(name, ".jsonl")
	if !ok {
		return ""
	}
	return id
}

func (p *claudeProvider) S3TempRelPath(objectPath string) (string, error) {
	return s3TempRelPathAfterRawAgent(objectPath, string(AgentClaude), nil)
}

func (p *claudeProvider) S3StatSession(uri string) (S3Object, error) {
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
	if !ok || !strings.HasPrefix(pathBase(sessionPath), "agent-") {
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
func StatClaudeS3Session(uri string) (S3Object, error) {
	obj, err := statS3Object(uri)
	if err != nil {
		return S3Object{}, err
	}
	obj = foldClaudeS3SidecarMetadata(obj, func(root string) []S3Object {
		objects, err := listS3Objects(root)
		if err != nil {
			return nil
		}
		return objects
	})
	if metaURI, ok := ClaudeS3SubagentMetaURI(obj.URI); ok {
		if metaObj, metaErr := statS3Object(metaURI); metaErr == nil {
			obj = foldS3ObjectMetadata(obj, metaObj)
		}
	}
	return obj, nil
}

func foldClaudeS3SidecarMetadata(
	obj S3Object, list func(root string) []S3Object,
) S3Object {
	for _, root := range claudeS3SidecarRoots(obj.URI) {
		for _, sidecar := range list(root) {
			obj = foldS3ObjectMetadata(obj, sidecar)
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
	if strings.HasPrefix(pathBase(sessionPath), "agent-") {
		if idx := strings.LastIndex(sessionPath, "/subagents/"); idx > 0 {
			roots = append(roots, sessionPath[:idx]+"/tool-results")
		}
	}
	return roots
}

// claudeS3Scanner lists Claude session JSONL under an s3:// projects root,
// mirroring DiscoverClaudeProjects' selection rules:
//   - top-level <project>/<uuid>.jsonl   (skip names starting "agent-")
//   - subagents .../subagents/.../agent-*.jsonl
//
// Project is the first path segment under the root (e.g. "-home-user-proj").
func claudeS3Scanner() S3SessionScanner {
	return S3SessionScanner{
		Agent:    AgentClaude,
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
	prefix := strings.TrimSuffix(sessionPath, ".jsonl") + "/subagents"
	if strings.HasPrefix(stem, "agent-") {
		const marker = "/subagents/"
		before, _, ok := strings.CutLast(sessionPath, marker)
		if !ok {
			return nil
		}
		prefix = before + "/subagents"
	}
	objects, err := listS3Objects(prefix)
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

// keepClaudeS3Session selects Claude transcript objects: a top-level
// <project>/<uuid>.jsonl (excluding agent-* names and any subagents path), or a
// subagent under .../subagents/.../agent-*.jsonl.
func keepClaudeS3Session(rel string, segs []string) bool {
	if !strings.HasSuffix(rel, ".jsonl") || len(segs) < 2 {
		return false
	}
	base := segs[len(segs)-1]
	if len(segs) >= 4 && segs[2] == "subagents" {
		return strings.HasPrefix(base, "agent-")
	}
	return len(segs) == 2 && !strings.HasPrefix(base, "agent-") &&
		!slices.Contains(segs, "subagents")
}

// claudeS3SidecarMatcher indexes the listing once for all transcripts.
func claudeS3SidecarMatcher(all []S3Object) func(string) []S3Object {
	objects := slices.Clone(all)
	slices.SortStableFunc(objects, func(a, b S3Object) int { return strings.Compare(a.URI, b.URI) })
	find := func(uri string) int {
		i, _ := slices.BinarySearchFunc(objects, uri, func(obj S3Object, target string) int {
			return strings.Compare(obj.URI, target)
		})
		return i
	}
	return func(uri string) []S3Object {
		var matched []S3Object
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
