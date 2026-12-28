package codex

import (
	"cmp"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"

	"go.kenn.io/agentsview/internal/parser"
)

func (p *codexProvider) S3Scanner() parser.S3SessionScanner {
	if p.spec.agent != parser.AgentCodex {
		return parser.S3SessionScanner{
			Agent: p.spec.agent,
			Keep:  func(string, []string) bool { return false },
		}
	}
	return codexS3Scanner()
}

func (p *codexProvider) S3SessionID(uri string) string {
	if p.spec.agent != parser.AgentCodex {
		return ""
	}
	uuid := parser.CodexSessionUUIDFromFilename(parser.PathBase(uri))
	if uuid == "" {
		return ""
	}
	return "codex:" + uuid
}

func (p *codexProvider) S3TempRelPath(objectPath string) (string, error) {
	if p.spec.agent != parser.AgentCodex {
		return "", fmt.Errorf("unsafe s3 object name: %q", objectPath)
	}
	return parser.S3TempRelPathAfterRawAgent(objectPath, "codex", codexS3TempRelParts)
}

func (p *codexProvider) S3StatSession(uri string) (parser.S3Object, error) {
	return StatCodexS3Session(uri)
}

func (p *codexProvider) S3PostFetchHydrate(
	tempDir, tempPath, configuredRoot, objectURI string,
) error {
	return nil
}

// StatCodexS3Session returns metadata for a Codex rollout object.
func StatCodexS3Session(uri string) (parser.S3Object, error) {
	return parser.StatS3ObjectFunc(uri)
}

// codexS3Scanner lists Codex rollout-*.jsonl and rollout-*.jsonl.zst under
// an s3:// sessions root (any depth — Codex nests under 2026/MM/DD/).
// Project is derived from session content, so it is left empty here, as in
// the local path.
func codexS3Scanner() parser.S3SessionScanner {
	return parser.S3SessionScanner{
		Agent: parser.AgentCodex,
		Keep: func(_ string, segs []string) bool {
			return parser.IsCodexSessionFilename(segs[len(segs)-1])
		},
	}
}

// FindCodexS3ParentSessionObjects locates every rollout of an explicitly named
// parent thread under the same configured Codex S3 root as childURI: the
// thread's own rollout and each revert page (<thread>_<rollout>). A fork
// replays history from all of them. Each session key yields one object, the
// live copy before an archived one, with the size and fingerprint the listing
// reported. It lists metadata only; callers decide whether and where to
// materialize the objects.
func FindCodexS3ParentSessionObjects(
	configuredRoot, childURI, parentID string,
) []parser.S3Object {
	if parentID == "" || strings.TrimSpace(parentID) != parentID ||
		strings.ContainsAny(parentID, `/\\`) ||
		parser.CodexSessionUUIDFromFilename("rollout-x-"+parentID+".jsonl") != parentID {
		return nil
	}
	root, ok := codexS3RootURI(configuredRoot, childURI)
	if !ok {
		return nil
	}
	objects, err := parser.ListS3Objects(root)
	if err != nil {
		return nil
	}
	byKey := make(map[string]parser.S3Object)
	for _, obj := range objects {
		if _, withinRoot := parser.S3RelativePath(root, obj.URI); !withinRoot {
			continue
		}
		key := parser.CodexSessionUUIDFromFilename(path.Base(obj.URI))
		if parser.CodexThreadIDFromSessionKey(key) != parentID {
			continue
		}
		if current, seen := byKey[key]; !seen || codexS3URIPreferred(obj.URI, current.URI) {
			byKey[key] = obj
		}
	}
	return slices.SortedFunc(maps.Values(byKey), func(a, b parser.S3Object) int {
		return cmp.Compare(a.URI, b.URI)
	})
}

// codexS3PreferredFiles drops a compressed rollout object whose plain object
// sits beside it, so the two forms of one rollout are one source, as on
// disk. Objects of one session at different addresses, such as a live and
// an archived copy, stay separate: the sync engine chooses between those.
// The order of the kept objects is the scan's.
func codexS3PreferredFiles(files []parser.DiscoveredFile) []parser.DiscoveredFile {
	plain := make(map[string]struct{}, len(files))
	for _, file := range files {
		if parser.IsCodexSessionFilename(path.Base(file.Path)) &&
			!isCompressedCodexRolloutPath(file.Path) {
			plain[file.Path] = struct{}{}
		}
	}
	kept := make([]parser.DiscoveredFile, 0, len(files))
	for _, file := range files {
		if isCompressedCodexRolloutPath(file.Path) {
			if _, ok := plain[codexPlainRolloutPath(file.Path)]; ok {
				continue
			}
		}
		kept = append(kept, file)
	}
	return kept
}

// codexS3URIPreferred reports whether a should replace b as the copy of one
// session: live layout before archived, plain before compressed, then the
// lexically smaller URI.
func codexS3URIPreferred(a, b string) bool {
	aArchived := strings.Contains(a, "/archived_sessions/")
	bArchived := strings.Contains(b, "/archived_sessions/")
	if aArchived != bArchived {
		return !aArchived
	}
	aCompressed := isCompressedCodexRolloutPath(a)
	bCompressed := isCompressedCodexRolloutPath(b)
	if aCompressed != bCompressed {
		return !aCompressed
	}
	return a < b
}

func codexS3RootURI(configuredRoot, sessionURI string) (string, bool) {
	if !strings.HasPrefix(sessionURI, "s3://") {
		return "", false
	}
	if configuredRoot != "" {
		configuredRoot = strings.TrimSuffix(configuredRoot, "/")
		if !strings.HasPrefix(configuredRoot, "s3://") {
			return "", false
		}
		if _, ok := parser.S3RelativePath(configuredRoot, sessionURI); !ok {
			return "", false
		}
		return configuredRoot, true
	}
	parts := strings.Split(strings.TrimPrefix(sessionURI, "s3://"), "/")
	if len(parts) < 2 || !parser.IsCodexSessionFilename(parts[len(parts)-1]) {
		return "", false
	}
	for i := len(parts) - 3; i >= 1; i-- {
		if parts[i] == "raw" && parts[i+1] == "codex" {
			return "s3://" + strings.Join(parts[:i+2], "/"), true
		}
	}
	for i := len(parts) - 2; i >= 1; i-- {
		if parts[i] == "sessions" || parts[i] == "archived_sessions" {
			return "s3://" + strings.Join(parts[:i], "/"), true
		}
	}
	if len(parts) >= 5 && parser.IsDigits(parts[len(parts)-4]) &&
		parser.IsDigits(parts[len(parts)-3]) && parser.IsDigits(parts[len(parts)-2]) {
		return "s3://" + strings.Join(parts[:len(parts)-4], "/"), true
	}
	return "s3://" + strings.Join(parts[:len(parts)-1], "/"), true
}

// CodexS3SessionIndexURI returns the session_index.jsonl URI adjacent to the
// configured Codex sessions root represented by a rollout URI.
func CodexS3SessionIndexURI(sessionURI string) (string, bool) {
	if !strings.HasPrefix(sessionURI, "s3://") {
		return "", false
	}
	trimmed := strings.TrimPrefix(sessionURI, "s3://")
	parts := strings.Split(trimmed, "/")
	if len(parts) < 2 || !parser.IsCodexSessionFilename(parts[len(parts)-1]) {
		return "", false
	}

	for i := len(parts) - 3; i >= 1; i-- {
		if parts[i] == "raw" && parts[i+1] == "codex" {
			rootEnd := i + 2
			if rootEnd < len(parts)-1 &&
				(parts[rootEnd] == "sessions" ||
					parts[rootEnd] == "archived_sessions") {
				return parser.S3URIWithLast(parts[:rootEnd], parser.CodexSessionIndexFilename), true
			}
			return parser.S3URIWithLast(parts[:i+1], parser.CodexSessionIndexFilename), true
		}
	}

	for i := len(parts) - 2; i >= 1; i-- {
		if parts[i] == "sessions" || parts[i] == "archived_sessions" {
			return parser.S3URIWithLast(parts[:i], parser.CodexSessionIndexFilename), true
		}
	}

	sessionRootEnd := len(parts) - 1
	if len(parts) >= 5 &&
		parser.IsDigits(parts[len(parts)-4]) &&
		parser.IsDigits(parts[len(parts)-3]) &&
		parser.IsDigits(parts[len(parts)-2]) {
		sessionRootEnd = len(parts) - 4
	}
	if sessionRootEnd <= 0 {
		return "", false
	}
	parent := parts[:sessionRootEnd]
	if len(parent) > 1 {
		parent = parent[:len(parent)-1]
	}
	return parser.S3URIWithLast(parent, parser.CodexSessionIndexFilename), true
}

func codexS3TempRelParts(parts []string) []string {
	for i, part := range parts {
		if part == "sessions" || part == "archived_sessions" {
			return parts[i:]
		}
	}
	if len(parts) == 0 {
		return parts
	}
	return append([]string{"sessions"}, parts...)
}
