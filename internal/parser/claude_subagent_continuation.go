package parser

import (
	"context"
	"errors"
	"hash/fnv"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"unicode"

	"github.com/tidwall/gjson"
	"go.kenn.io/agentsview/internal/stringutil"
)

const (
	claudeSubagentMetaMaxBytes      = 64 << 10
	claudeSubagentMetaMaxTitleRunes = 200
)

type claudeSubagentIndexKey struct {
	projectDir string
	baseName   string
}

type claudeSubagentIndexContextKey struct{}

// ClaudeSubagentIndex caches continuation transcript paths grouped by
// (projectDir, baseName) for one sync pass so freshness, cutoff, and
// verified-source checks resolve continuation siblings in O(1) instead of
// scanning every parent's subagents tree per file.
type ClaudeSubagentIndex struct {
	mu         sync.Mutex
	complete   bool
	byKey      map[claudeSubagentIndexKey][]string
	scannedDir map[string]struct{}
}

// NewClaudeSubagentIndexFromPaths builds an immutable continuation index from
// a complete set of discovered Claude transcript paths with no extra
// filesystem reads.
func NewClaudeSubagentIndexFromPaths(paths []string) *ClaudeSubagentIndex {
	byKey := make(map[claudeSubagentIndexKey][]string)
	for _, raw := range paths {
		subagentsDir, _, ok := claudeSubagentTranscriptRel(raw)
		if !ok {
			continue
		}
		clean := filepath.Clean(raw)
		projectDir := filepath.Clean(filepath.Dir(filepath.Dir(subagentsDir)))
		key := claudeSubagentIndexKey{
			projectDir: projectDir,
			baseName:   filepath.Base(clean),
		}
		byKey[key] = append(byKey[key], clean)
	}
	for key, group := range byKey {
		if len(group) > 1 {
			slices.Sort(group)
			byKey[key] = slices.Compact(group)
		}
	}
	return &ClaudeSubagentIndex{
		complete: true,
		byKey:    byKey,
	}
}

// NewLazyClaudeSubagentIndex returns a pass-scoped continuation index that
// scans each touched project directory at most once on demand.
func NewLazyClaudeSubagentIndex() *ClaudeSubagentIndex {
	return &ClaudeSubagentIndex{
		byKey:      make(map[claudeSubagentIndexKey][]string),
		scannedDir: make(map[string]struct{}),
	}
}

// WithClaudeSubagentIndex attaches a pass-scoped continuation index to ctx.
func WithClaudeSubagentIndex(ctx context.Context, idx *ClaudeSubagentIndex) context.Context {
	if idx == nil {
		return ctx
	}
	return context.WithValue(ctx, claudeSubagentIndexContextKey{}, idx)
}

func claudeSubagentIndexFrom(ctx context.Context) *ClaudeSubagentIndex {
	if ctx == nil {
		return nil
	}
	idx, _ := ctx.Value(claudeSubagentIndexContextKey{}).(*ClaudeSubagentIndex)
	return idx
}

func (idx *ClaudeSubagentIndex) scanProjectLocked(projectDir string) error {
	if _, ok := idx.scannedDir[projectDir]; ok {
		return nil
	}
	entries, err := os.ReadDir(projectDir)
	if err != nil {
		return err
	}
	touched := make(map[claudeSubagentIndexKey]struct{})
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		root := filepath.Join(projectDir, entry.Name(), "subagents")
		err := filepath.WalkDir(root, func(candidate string, entry os.DirEntry, err error) error {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			if err != nil {
				return err
			}
			if !entry.Type().IsRegular() {
				return nil
			}
			name := entry.Name()
			if !strings.HasPrefix(name, "agent-") || !strings.HasSuffix(name, ".jsonl") {
				return nil
			}
			clean := filepath.Clean(candidate)
			key := claudeSubagentIndexKey{projectDir: projectDir, baseName: name}
			idx.byKey[key] = append(idx.byKey[key], clean)
			touched[key] = struct{}{}
			return nil
		})
		if err != nil {
			return err
		}
	}
	for key := range touched {
		group := idx.byKey[key]
		if len(group) > 1 {
			slices.Sort(group)
			idx.byKey[key] = slices.Compact(group)
		}
	}
	idx.scannedDir[projectDir] = struct{}{}
	return nil
}

func (idx *ClaudeSubagentIndex) siblingTranscripts(path string) ([]string, error) {
	subagentsDir, _, ok := claudeSubagentTranscriptRel(path)
	if !ok {
		return nil, nil
	}
	parentDir := filepath.Clean(filepath.Dir(subagentsDir))
	projectDir := filepath.Clean(filepath.Dir(parentDir))
	key := claudeSubagentIndexKey{
		projectDir: projectDir,
		baseName:   filepath.Base(path),
	}
	var group []string
	if idx.complete {
		group = idx.byKey[key]
	} else {
		idx.mu.Lock()
		err := idx.scanProjectLocked(projectDir)
		if err == nil {
			group = idx.byKey[key]
		}
		idx.mu.Unlock()
		if err != nil {
			return nil, err
		}
	}
	if len(group) <= 1 {
		return nil, nil
	}
	var siblings []string
	for _, candidate := range group {
		candSubagentsDir := claudeEnclosingSubagentsDir(candidate)
		if filepath.Clean(filepath.Dir(candSubagentsDir)) == parentDir {
			continue
		}
		siblings = append(siblings, candidate)
	}
	return siblings, nil
}

func claudeSubagentSiblingTranscriptsWithIndex(idx *ClaudeSubagentIndex, path string) ([]string, error) {
	if idx != nil {
		return idx.siblingTranscripts(path)
	}
	return claudeSubagentSiblingTranscripts(path)
}

func claudeSubagentSiblingTranscriptsContext(ctx context.Context, path string) ([]string, error) {
	return claudeSubagentSiblingTranscriptsWithIndex(claudeSubagentIndexFrom(ctx), path)
}

// ClaudeSubagentMetaPath returns the sibling .meta.json path for a Claude
// subagent transcript (<project>/<parent>/subagents/.../agent-*.jsonl).
func ClaudeSubagentMetaPath(path string) (string, bool) {
	if _, _, ok := claudeSubagentTranscriptRel(path); !ok {
		return "", false
	}
	return strings.TrimSuffix(path, ".jsonl") + ".meta.json", true
}

func claudeSubagentMetaPaths(idx *ClaudeSubagentIndex, path string) []string {
	metaPath, ok := ClaudeSubagentMetaPath(path)
	if !ok {
		return nil
	}
	siblings, _ := claudeSubagentSiblingTranscriptsWithIndex(idx, path)
	out := make([]string, 1, 1+len(siblings))
	out[0] = metaPath
	for _, sibling := range siblings {
		out = append(out, strings.TrimSuffix(sibling, ".jsonl")+".meta.json")
	}
	return out
}

// ClaudeSubagentMetaPaths returns path's sibling .meta.json path followed by
// the sibling .meta.json paths for any continuation transcripts of the same
// subagent in the same project, in sorted order. It reuses any pass-scoped
// ClaudeSubagentIndex attached to ctx and returns nil when path is not a
// Claude subagent transcript.
func ClaudeSubagentMetaPaths(ctx context.Context, path string) []string {
	return claudeSubagentMetaPaths(claudeSubagentIndexFrom(ctx), path)
}

// ClaudeSubagentMetaStatHash returns a per-file stat digest covering path's
// sibling .meta.json sidecar and any continuation siblings' sidecars
// (including deterministic non-zero digests when absent), or 0 when path is
// not a subagent transcript or reliable stat metadata is unavailable.
func ClaudeSubagentMetaStatHash(ctx context.Context, path string) uint64 {
	metaPaths := ClaudeSubagentMetaPaths(ctx, path)
	if len(metaPaths) == 0 {
		return 0
	}
	for _, metaPath := range metaPaths {
		if info, err := os.Stat(metaPath); (err != nil && !errors.Is(err, os.ErrNotExist)) ||
			(err == nil && !info.Mode().IsRegular()) {
			return 0
		}
	}
	return fileStatTupleDigest(0xC2, metaPaths...)
}

// ClaudeSubagentMetaDescriptions returns the normalized descriptions recorded
// in path's sibling .meta.json sidecar and any continuation siblings' sidecars.
// Returns nil when path is not a Claude subagent transcript.
func ClaudeSubagentMetaDescriptions(ctx context.Context, path string) []string {
	metaPaths := ClaudeSubagentMetaPaths(ctx, path)
	if len(metaPaths) == 0 {
		return nil
	}
	descs := make([]string, len(metaPaths))
	for i, metaPath := range metaPaths {
		descs[i] = readClaudeSubagentMetaDescriptionFile(metaPath)
	}
	return descs
}

// ClaudeSubagentMetaContentHash hashes the normalized descriptions of path's
// sibling .meta.json sidecar and any continuation siblings' sidecars. Because
// it reads content instead of local filesystem stats, whole-archive remote
// imports detect companion arrivals, edits, and deletions without re-parsing
// when temporary download stats change. Returns 0 when path is not a Claude
// subagent transcript.
func ClaudeSubagentMetaContentHash(ctx context.Context, path string) uint64 {
	descs := ClaudeSubagentMetaDescriptions(ctx, path)
	if len(descs) == 0 {
		return 0
	}
	h := fnv.New64a()
	_, _ = h.Write([]byte{0xC3})
	for _, desc := range descs {
		_, _ = h.Write([]byte(desc))
		_, _ = h.Write([]byte{0})
	}
	sum := h.Sum64()
	if sum == 0 {
		return 1
	}
	return sum
}

func normalizeClaudeSubagentMetaDescription(raw string) string {
	fields := strings.FieldsFunc(raw, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r)
	})
	if len(fields) == 0 {
		return ""
	}
	return stringutil.TruncateRunes(strings.Join(fields, " "), claudeSubagentMetaMaxTitleRunes, "...")
}

func readClaudeSubagentMetaDescriptionFile(metaPath string) string {
	f, err := os.Open(metaPath)
	if err != nil {
		return ""
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > claudeSubagentMetaMaxBytes {
		return ""
	}
	data, err := io.ReadAll(io.LimitReader(f, claudeSubagentMetaMaxBytes+1))
	if err != nil || len(data) > claudeSubagentMetaMaxBytes {
		return ""
	}
	res := gjson.GetBytes(data, "description")
	if res.Type != gjson.String {
		return ""
	}
	return normalizeClaudeSubagentMetaDescription(res.Str)
}

// ReadClaudeSubagentMetaDescription returns the normalized description recorded
// in a Claude subagent transcript's sibling .meta.json sidecar, or "" when
// the sidecar is absent, unreadable, oversized, or has no string description.
func ReadClaudeSubagentMetaDescription(path string) string {
	metaPath, ok := ClaudeSubagentMetaPath(path)
	if !ok {
		return ""
	}
	return readClaudeSubagentMetaDescriptionFile(metaPath)
}

// A Claude sub-agent transcript lives under a parent session's subagents tree:
// <project>/<parent-session>/subagents/<agent-id>.jsonl, or deeper for tools
// that group dispatches under a workflow directory. The same named sub-agent can
// run again under a second parent session — a resumed session dispatching the
// same agent — and its transcript is then a second file with the same name under
// that second parent.
//
// Both files are one sub-agent session: the id names the agent, and the second
// run continues where the first stopped. The later transcript is therefore a
// companion of the session's own transcript, and its entries are appended to the
// one session. Spelling the sub-agent id per parent instead would rename every
// stored sub-agent session id — the id is written both in the sub-agent's own
// transcript and in each parent's link to it — to recover one file.
//
// The join is guarded: a companion is only joined when it starts after the run it
// continues has ended, and only when both parent sessions sit in the same project
// directory. A companion that fails either test is not joined, not recorded as
// skipped and not deleted: it stays visible as a file the archive does not
// explain, which is the honest state for two runs that cannot be shown to be one.

// claudeSubagentTranscriptRel reports the sub-agent transcript's path relative to
// its enclosing subagents directory, together with that directory. ok is false
// for any path that is not a sub-agent transcript, so project-level transcripts
// and tool-result companions are untouched.
func claudeSubagentTranscriptRel(
	path string,
) (subagentsDir, rel string, ok bool) {
	base := filepath.Base(path)
	if !strings.HasPrefix(base, "agent-") ||
		!strings.HasSuffix(base, ".jsonl") {
		return "", "", false
	}
	subagentsDir = claudeEnclosingSubagentsDir(path)
	if subagentsDir == "" {
		return "", "", false
	}
	rel, err := filepath.Rel(subagentsDir, path)
	if err != nil || rel == "" || rel == "." {
		return "", "", false
	}
	return subagentsDir, rel, true
}

// claudeSubagentSiblingTranscripts returns the transcripts of the same sub-agent
// dispatch under the other parent sessions of the same project. Membership is
// the same set seen from either file — same project directory, same filename
// anywhere in each parent's subagents tree — so which file the sync parses cannot
// change which entries the session ends up with.
func claudeSubagentSiblingTranscripts(path string) ([]string, error) {
	subagentsDir, _, ok := claudeSubagentTranscriptRel(path)
	if !ok {
		return nil, nil
	}
	parentDir := filepath.Dir(subagentsDir)
	projectDir := filepath.Dir(parentDir)
	entries, err := os.ReadDir(projectDir)
	if err != nil {
		return nil, err
	}
	parentName := filepath.Base(parentDir)
	var siblings []string
	for _, entry := range entries {
		if !entry.IsDir() || entry.Name() == parentName {
			continue
		}
		root := filepath.Join(projectDir, entry.Name(), "subagents")
		err := filepath.WalkDir(root, func(candidate string, entry os.DirEntry, err error) error {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			if err != nil {
				return err
			}
			if entry.Name() == filepath.Base(path) && entry.Type().IsRegular() {
				siblings = append(siblings, candidate)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	slices.Sort(siblings)
	return siblings, nil
}

// claudeSubagentChainMember is one transcript of a sub-agent session, parsed.
type claudeSubagentChainMember struct {
	path   string
	result ParseResult
}

// joinClaudeSubagentContinuations appends the entries of a sub-agent's other
// transcripts to the session parsed from this one. The result is the same whole
// session whichever of the transcripts the sync parsed: members are ordered by
// their own first entry, so the appended ordinals — and with them the session's
// resume state — stay in the order the sub-agent actually ran.
//
// The parsed transcript stays the session's stored file: the sync engine keys
// freshness on a session's stored file path, so a parse that claimed a different
// file would re-parse on every pass.
func (p *claudeProvider) joinClaudeSubagentContinuations(
	ctx context.Context,
	path, project, machine string,
	opts claudeParseOptions,
	results []ParseResult,
) ([]ParseResult, bool, error) {
	if _, _, ok := claudeSubagentTranscriptRel(path); !ok {
		return results, false, nil
	}
	siblings, err := claudeSubagentSiblingTranscriptsContext(ctx, path)
	if err != nil {
		return nil, false, err
	}
	if len(siblings) == 0 {
		return results, false, nil
	}
	// headResult is captured inside the search loop rather than re-indexed as
	// results[head] afterwards: the loop bound is what proves the index is in
	// range, so reading the element here keeps that proof local.
	head := -1
	var headResult ParseResult
	for i := range results {
		if results[i].Session.File.Path == path &&
			strings.HasPrefix(results[i].Session.ID, "agent-") {
			head = i
			headResult = results[i]
			break
		}
	}
	if head < 0 {
		return results, false, nil
	}

	members := []claudeSubagentChainMember{{path: path, result: headResult}}
	out := slices.Clone(results)
	seen := make(map[string]bool, len(results))
	for _, result := range results {
		seen[result.Session.ID] = true
	}
	for _, sibling := range siblings {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		siblingOpts := opts
		// Sibling lineage resolution is a project-level transcript concern; a
		// sub-agent transcript has no replayed project sibling to resolve.
		siblingOpts.siblingLineage = false
		siblingResults, _, err := claudeParseFile(
			ctx, sibling, project, machine, siblingOpts,
		)
		if err != nil {
			return nil, false, err
		}
		for _, siblingResult := range siblingResults {
			if siblingResult.Session.ID != headResult.Session.ID {
				// A companion's DAG forks remain separate sessions. Discovery
				// selects one file for this agent, so retain them here too.
				if !seen[siblingResult.Session.ID] {
					out = append(out, siblingResult)
					seen[siblingResult.Session.ID] = true
				}
				continue
			}
			members = append(members, claudeSubagentChainMember{
				path: sibling, result: siblingResult,
			})
		}
	}
	if len(members) == 1 {
		return out, false, nil
	}

	slices.SortStableFunc(members, func(a, b claudeSubagentChainMember) int {
		if !a.result.Session.StartedAt.Equal(b.result.Session.StartedAt) {
			if a.result.Session.StartedAt.Before(b.result.Session.StartedAt) {
				return -1
			}
			return 1
		}
		return strings.Compare(a.path, b.path)
	})

	joined := headResult
	joined.Messages = nil
	joined.Session.ClaudeSubagentSources = nil
	joined.Session.MessageCount = 0
	joined.Session.UserMessageCount = 0
	joined.Session.MalformedLines = 0
	joined.Session.TotalOutputTokens = 0
	joined.Session.PeakContextTokens = 0
	joined.Session.HasTotalOutputTokens = false
	joined.Session.HasPeakContextTokens = false
	joined.Session.AgentLabel = ""
	joined.Session.Entrypoint = ""
	joined.Session.SessionKind = ""
	joined.Session.Cwd = ""
	joined.Session.GitBranch = ""
	joined.Session.SessionName = ""
	joined.Session.PRLinks = nil
	joined.Session.claudeRenameSeen = false
	joined.Session.claudeMetaTitleOnly = false
	// A continued session's stored transcript ends in a companion, so no
	// resume point inside the parsed file describes the end of its messages.
	joined.Checkpoint = nil
	joined.CheckpointHashState = nil
	joined.CheckpointAnchorDigest = ""

	accepted := 0
	for _, member := range members {
		if accepted > 0 &&
			!member.result.Session.StartedAt.After(joined.Session.EndedAt) {
			// The guard: a run that had already started when the previous run
			// was still going is not the same dispatch continuing. Leave it out
			// and leave its file unexplained.
			if member.path == path {
				// The transcript being parsed must always be stored, so a
				// refusal that would drop it refuses the whole join instead.
				return out, false, nil
			}
			continue
		}
		if accepted == 0 {
			joined.Session.StartedAt = member.result.Session.StartedAt
			joined.Session.FirstMessage = member.result.Session.FirstMessage
		}
		meta := member.result.Session
		joined.Session.ClaudeSubagentSources = append(joined.Session.ClaudeSubagentSources, member.path)
		joined.Session.AgentLabel = firstNonEmptyJSONLString(joined.Session.AgentLabel, meta.AgentLabel)
		joined.Session.Entrypoint = firstNonEmptyJSONLString(joined.Session.Entrypoint, meta.Entrypoint)
		joined.Session.SessionKind = firstNonEmptyJSONLString(joined.Session.SessionKind, meta.SessionKind)
		joined.Session.Cwd = firstNonEmptyJSONLString(joined.Session.Cwd, meta.Cwd)
		joined.Session.GitBranch = firstNonEmptyJSONLString(joined.Session.GitBranch, meta.GitBranch)
		joined.Session.PRLinks = mergePRLinks(joined.Session.PRLinks, meta.PRLinks)
		if meta.claudeRenameSeen {
			joined.Session.SessionName = meta.SessionName
			joined.Session.claudeRenameSeen = true
			joined.Session.claudeMetaTitleOnly = false
		} else if !joined.Session.claudeRenameSeen && meta.SessionName != "" {
			if !meta.claudeMetaTitleOnly {
				joined.Session.SessionName = meta.SessionName
				joined.Session.claudeMetaTitleOnly = false
			} else if joined.Session.SessionName == "" || joined.Session.claudeMetaTitleOnly {
				joined.Session.SessionName = meta.SessionName
				joined.Session.claudeMetaTitleOnly = true
			}
		}
		base := 0
		if len(joined.Messages) > 0 {
			base = joined.Messages[len(joined.Messages)-1].Ordinal + 1
		}
		messages := slices.Clone(member.result.Messages)
		for i := range messages {
			messages[i].Ordinal += base
		}
		joined.Messages = append(joined.Messages, messages...)
		joined.UsageEvents = append(
			joined.UsageEvents, member.result.UsageEvents...,
		)
		joined.Session.EndedAt = member.result.Session.EndedAt
		joined.Session.MessageCount += member.result.Session.MessageCount
		joined.Session.UserMessageCount += member.result.Session.UserMessageCount
		joined.Session.MalformedLines += member.result.Session.MalformedLines
		joined.Session.TotalOutputTokens += member.result.Session.TotalOutputTokens
		if member.result.Session.PeakContextTokens >
			joined.Session.PeakContextTokens {
			joined.Session.PeakContextTokens = member.result.Session.PeakContextTokens
		}
		joined.Session.HasTotalOutputTokens = joined.Session.HasTotalOutputTokens ||
			member.result.Session.HasTotalOutputTokens
		joined.Session.HasPeakContextTokens = joined.Session.HasPeakContextTokens ||
			member.result.Session.HasPeakContextTokens
		joined.Session.IsTruncated = member.result.Session.IsTruncated
		if member.result.Session.TerminationStatus != "" {
			joined.Session.TerminationStatus = member.result.Session.TerminationStatus
		}
		accepted++
	}
	if accepted < 2 {
		return out, false, nil
	}
	out[head] = joined
	return out, true, nil
}
