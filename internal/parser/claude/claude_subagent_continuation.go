package claude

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
	"go.kenn.io/agentsview/internal/parser"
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

type claudeSubagentParentErr struct {
	parentDir string
	err       error
}

type claudeSubagentProjectScan struct {
	readErr    error
	parentErrs []claudeSubagentParentErr
}

// ClaudeSubagentIndex caches continuation transcript paths and directory scan
// errors grouped by project for one sync pass so freshness, cutoff,
// verified-source, and join checks resolve continuation siblings in O(1)
// instead of scanning every parent's subagents tree per file.
type ClaudeSubagentIndex struct {
	mu         sync.Mutex
	byKey      map[claudeSubagentIndexKey][]string
	scannedDir map[string]claudeSubagentProjectScan
}

// NewLazyClaudeSubagentIndex returns a pass-scoped continuation index that
// reuses project scans recorded during discovery and scans any remaining
// touched project directory at most once on demand.
func NewLazyClaudeSubagentIndex() *ClaudeSubagentIndex {
	return &ClaudeSubagentIndex{
		byKey:      make(map[claudeSubagentIndexKey][]string),
		scannedDir: make(map[string]claudeSubagentProjectScan),
	}
}

// WithClaudeSubagentIndex attaches a pass-scoped continuation index to ctx.
func WithClaudeSubagentIndex(ctx context.Context, idx *ClaudeSubagentIndex) context.Context {
	return context.WithValue(ctx, claudeSubagentIndexContextKey{}, idx)
}

func claudeSubagentIndexFrom(ctx context.Context) *ClaudeSubagentIndex {
	idx, _ := ctx.Value(claudeSubagentIndexContextKey{}).(*ClaudeSubagentIndex)
	return idx
}

// ResetClaudeSubagentIndex clears the pass index so subsequent lookups rescan.
func ResetClaudeSubagentIndex(ctx context.Context) {
	if idx := claudeSubagentIndexFrom(ctx); idx != nil {
		idx.mu.Lock()
		clear(idx.byKey)
		clear(idx.scannedDir)
		idx.mu.Unlock()
	}
}

func (idx *ClaudeSubagentIndex) recordProjectScan(
	projectDir string,
	scan claudeSubagentProjectScan,
	found []string,
) {
	projectDir = filepath.Clean(projectDir)
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if _, ok := idx.scannedDir[projectDir]; ok {
		return
	}
	if scan.readErr == nil && len(found) > 0 {
		touched := make(map[claudeSubagentIndexKey]struct{})
		for _, candidate := range found {
			clean := filepath.Clean(candidate)
			key := claudeSubagentIndexKey{
				projectDir: projectDir,
				baseName:   filepath.Base(clean),
			}
			idx.byKey[key] = append(idx.byKey[key], clean)
			touched[key] = struct{}{}
		}
		for key := range touched {
			group := idx.byKey[key]
			if len(group) > 1 {
				slices.Sort(group)
				idx.byKey[key] = slices.Compact(group)
			}
		}
	}
	idx.scannedDir[projectDir] = scan
}

func (idx *ClaudeSubagentIndex) scanProjectLocked(projectDir string) claudeSubagentProjectScan {
	if scan, ok := idx.scannedDir[projectDir]; ok {
		return scan
	}
	entries, err := os.ReadDir(projectDir)
	if err != nil {
		scan := claudeSubagentProjectScan{readErr: err}
		idx.scannedDir[projectDir] = scan
		return scan
	}
	var scan claudeSubagentProjectScan
	touched := make(map[claudeSubagentIndexKey]struct{})
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		parentDir := filepath.Join(projectDir, entry.Name())
		root := filepath.Join(parentDir, "subagents")
		walkErr := filepath.WalkDir(root, func(candidate string, entry os.DirEntry, err error) error {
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
			key := claudeSubagentIndexKey{projectDir: projectDir, baseName: name}
			idx.byKey[key] = append(idx.byKey[key], candidate)
			touched[key] = struct{}{}
			return nil
		})
		if walkErr != nil {
			scan.parentErrs = append(scan.parentErrs, claudeSubagentParentErr{
				parentDir: parentDir,
				err:       walkErr,
			})
		}
	}
	for key := range touched {
		group := idx.byKey[key]
		if len(group) > 1 {
			slices.Sort(group)
			idx.byKey[key] = slices.Compact(group)
		}
	}
	idx.scannedDir[projectDir] = scan
	return scan
}

// siblingTranscripts returns the transcripts of the same sub-agent dispatch
// under the other parent sessions of the same project. Membership is the same
// set seen from either file — same project directory, same filename anywhere
// in each parent's subagents tree — so which file the sync parses cannot
// change which entries the session ends up with.
func (idx *ClaudeSubagentIndex) siblingTranscripts(path string) ([]string, error) {
	subagentsDir, _, ok := claudeSubagentTranscriptRel(path)
	if !ok {
		return nil, nil
	}
	parentDir := filepath.Dir(subagentsDir)
	projectDir := filepath.Dir(parentDir)
	key := claudeSubagentIndexKey{
		projectDir: projectDir,
		baseName:   filepath.Base(path),
	}
	idx.mu.Lock()
	scan := idx.scanProjectLocked(projectDir)
	group := idx.byKey[key]
	idx.mu.Unlock()
	if scan.readErr != nil {
		return nil, scan.readErr
	}
	for _, pe := range scan.parentErrs {
		if pe.parentDir != parentDir {
			return nil, pe.err
		}
	}
	var siblings []string
	for _, candidate := range group {
		candSubagentsDir := claudeEnclosingSubagentsDir(candidate)
		if filepath.Dir(candSubagentsDir) == parentDir {
			continue
		}
		siblings = append(siblings, candidate)
	}
	return siblings, nil
}

func claudeSubagentSiblingTranscriptsWithIndex(idx *ClaudeSubagentIndex, path string) ([]string, error) {
	if idx == nil {
		idx = NewLazyClaudeSubagentIndex()
	}
	return idx.siblingTranscripts(path)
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

func claudeSubagentMetaPaths(idx *ClaudeSubagentIndex, path string) ([]string, error) {
	metaPath, ok := ClaudeSubagentMetaPath(path)
	if !ok {
		return nil, nil
	}
	siblings, err := claudeSubagentSiblingTranscriptsWithIndex(idx, path)
	if err != nil {
		return nil, err
	}
	out := make([]string, 1, 1+len(siblings))
	out[0] = metaPath
	for _, sibling := range siblings {
		out = append(out, strings.TrimSuffix(sibling, ".jsonl")+".meta.json")
	}
	return out, nil
}

// ClaudeSubagentMetaPaths returns path's sibling .meta.json path followed by
// the sibling .meta.json paths for any continuation transcripts of the same
// subagent in the same project, in sorted order. It reuses any pass-scoped
// ClaudeSubagentIndex attached to ctx and returns (nil, nil) when path is not
// a Claude subagent transcript.
func ClaudeSubagentMetaPaths(ctx context.Context, path string) ([]string, error) {
	return claudeSubagentMetaPaths(claudeSubagentIndexFrom(ctx), path)
}

// ClaudeSubagentMetaStatHash returns a per-file stat digest covering path's
// sibling .meta.json sidecar and any continuation siblings' sidecars
// (including deterministic non-zero digests when absent), or 0 when path is
// not a subagent transcript or reliable stat metadata is unavailable.
func ClaudeSubagentMetaStatHash(ctx context.Context, path string) uint64 {
	metaPaths, err := ClaudeSubagentMetaPaths(ctx, path)
	if err != nil || len(metaPaths) == 0 {
		return 0
	}
	for _, metaPath := range metaPaths {
		if info, err := os.Stat(metaPath); (err != nil && !errors.Is(err, os.ErrNotExist)) ||
			(err == nil && !info.Mode().IsRegular()) {
			return 0
		}
	}
	return parser.FileStatTupleDigest(0xC2, metaPaths...)
}

// ClaudeSubagentMetaDescriptions returns the normalized descriptions recorded
// in path's sibling .meta.json sidecar and any continuation siblings' sidecars.
// Returns nil when path is not a Claude subagent transcript or sibling
// discovery fails.
func ClaudeSubagentMetaDescriptions(ctx context.Context, path string) []string {
	metaPaths, err := ClaudeSubagentMetaPaths(ctx, path)
	if err != nil || len(metaPaths) == 0 {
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

// claudeSubagentChainMember is one transcript of a sub-agent session, parsed.
type claudeSubagentChainMember struct {
	path   string
	result parser.ParseResult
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
	opts ClaudeParseOptions,
	results []parser.ParseResult,
) ([]parser.ParseResult, bool, error) {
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
	var headResult parser.ParseResult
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
		siblingOpts.snapshot = parser.SourceFingerprint{}
		// Sibling lineage resolution is a project-level transcript concern; a
		// sub-agent transcript has no replayed project sibling to resolve.
		siblingOpts.siblingLineage = false
		siblingResults, _, err := ClaudeParseFile(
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
	joined.Session.LaunchedRuns = nil
	joined.Session.ClaudeRenameSeen = false
	joined.Session.ClaudeMetaTitleOnly = false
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
			joined.Session.StartCwd = member.result.Session.StartCwd
		}
		meta := member.result.Session
		joined.Session.ClaudeSubagentSources = append(joined.Session.ClaudeSubagentSources, member.path)
		joined.Session.AgentLabel = parser.FirstNonEmptyJSONLString(joined.Session.AgentLabel, meta.AgentLabel)
		joined.Session.Entrypoint = parser.FirstNonEmptyJSONLString(joined.Session.Entrypoint, meta.Entrypoint)
		joined.Session.SessionKind = parser.FirstNonEmptyJSONLString(joined.Session.SessionKind, meta.SessionKind)
		joined.Session.Cwd = parser.FirstNonEmptyJSONLString(joined.Session.Cwd, meta.Cwd)
		joined.Session.GitBranch = parser.FirstNonEmptyJSONLString(joined.Session.GitBranch, meta.GitBranch)
		joined.Session.PRLinks = parser.MergePRLinks(joined.Session.PRLinks, meta.PRLinks)
		joined.Session.LaunchedRuns = slices.Compact(slices.Sorted(slices.Values(append(joined.Session.LaunchedRuns, meta.LaunchedRuns...))))
		if meta.ClaudeRenameSeen {
			joined.Session.SessionName = meta.SessionName
			joined.Session.ClaudeRenameSeen = true
			joined.Session.ClaudeMetaTitleOnly = false
		} else if !joined.Session.ClaudeRenameSeen && meta.SessionName != "" {
			if !meta.ClaudeMetaTitleOnly {
				joined.Session.SessionName = meta.SessionName
				joined.Session.ClaudeMetaTitleOnly = false
			} else if joined.Session.SessionName == "" || joined.Session.ClaudeMetaTitleOnly {
				joined.Session.SessionName = meta.SessionName
				joined.Session.ClaudeMetaTitleOnly = true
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
