// ABOUTME: Resolves Claude background-fork lineage against sibling transcripts.
// ABOUTME: Plans the replayed-prefix trim for background-forked session files (#1370).
// ABOUTME: A recorded derived-from fork link names the parent directly (#3440).
package claude

import (
	"context"
	"crypto/sha256"
	"io"
	"maps"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/tidwall/gjson"
	"go.kenn.io/agentsview/internal/parser"
)

// Claude Code's background handoff (left-arrow picker, Ctrl+B,
// /background) spawns `claude --resume <transcript> --fork-session` with
// CLAUDE_CODE_SESSION_KIND=bg. The forked process re-persists the entire
// prior message chain into a new transcript in the same project
// directory: replayed entries keep their original uuid, timestamp,
// message id, and usage, while sessionId is rewritten and
// sessionKind:"bg" is stamped on every chain entry. The original
// interactive transcript carries no sessionKind and no pointer to the
// fork, so lineage can only be established from content overlap.
//
// Direction is anchored on the asymmetric bg stamp: only a transcript
// whose root chain entry is bg-marked is ever considered a fork. The
// stamp is process-derived — the writer re-stamps sessionKind from the
// current process on every persisted line, so a non-bg fork of a bg
// transcript carries no marker and never trims. Both non-bg and bg
// siblings qualify as ancestors, so chained backgrounding trims each
// link against its nearest ancestor, but a bg candidate that strictly
// contains the fork never wins: it is the fork's descendant or an
// extension, and trimming against it could erase the ancestor. Equal
// uuid content (a fork that is a pure copy of a bg sibling) elects
// direction deterministically by stem. Anything else ambiguous
// (unmarked manual --fork-session copies, missing or divergent
// siblings, several branches at the replay boundary) fails open: no
// trim and no relationship is emitted, leaving the status-quo
// duplicate rather than risking a wrongly-oriented trim. A bg sibling
// holding any uuid outside the fork's replayed leading run, such as
// another fork that adds its own turns, can't be shown to be an
// ancestor: it elects by stem like an equal twin, so the larger stem
// trims against the smaller and the shared opening is stored once.
//
// Newer Claude Code versions record the link themselves: a
// derived-from record ahead of the replayed chain names the original
// session with via:"fork". That record replaces the sibling election:
// the named session is the parent, and the trim runs against that one
// transcript, which can sit in another project directory when the fork
// runs from a different working directory. A fork whose own entries carry
// forkedFrom markers needs no comparison: the leading marked run, up to
// the first unmarked entry, is a copy, and the trim drops it from
// that transcript alone.

const (
	// claudeLineageSniffMaxLines bounds how many leading lines are
	// scanned for a transcript's first chain entry. Real transcripts
	// carry at most a few non-chain records (summaries, ai-title,
	// mode, queue-operations) before the first uuid-bearing entry.
	claudeLineageSniffMaxLines = 256
	// claudeSniffCacheMaxEntries bounds the shared sniff memo. The
	// cache is rebuilt lazily after a reset, so overflow only costs
	// re-reads of transcript heads.
	claudeSniffCacheMaxEntries = 8192
	// claudeSniffDigestBytes bounds the transcript prefix hashed to
	// verify every metadata-matching sniff-cache entry. Size, mtime and
	// ctime can all match after a rapid same-length rewrite,
	// so those hits require an unchanged leading digest too.
	// Heads whose parse runs past the bound are not memoized.
	claudeSniffDigestBytes = 64 << 10
)

// claudeHeadSniff summarizes the first uuid-bearing chain entry of a
// transcript head.
type claudeHeadSniff struct {
	rootUUID string
	rootIsBG bool
	ok       bool
	// forkParentID is the session a derived-from record ahead of the
	// first chain entry names with via:"fork", independent of ok.
	forkParentID string
}

type claudeSniffCacheEntry struct {
	size    int64
	mtimeNS int64
	headSHA [sha256.Size]byte
	sniff   claudeHeadSniff
}

// The sniff memo is package-level because providers are re-instantiated
// for every classification and parse pass; per-instance state would
// never get cache hits.
var (
	claudeSniffMu    sync.Mutex
	claudeSniffCache = map[string]claudeSniffCacheEntry{}
)

// ClaudeParseOptions gates opt-in parse behaviors for providers that reuse the
// Claude transcript pipeline.
type ClaudeParseOptions struct {
	snapshot                    parser.SourceFingerprint
	PersistedOutputPathResolver func(string) (string, bool)
	// siblingLineage enables background-fork lineage resolution
	// against sibling transcripts in the same directory.
	siblingLineage bool
	// recordedLineage enables the lineage a transcript records itself, the
	// marked-fork trim and the launcher link, for sources with no sibling files.
	recordedLineage bool
	// uploadIdentity enables adoption of explicit rooted transcript IDs.
	uploadIdentity bool
	// CompatibleTitleEvents enables the sessionName and ai-title fields
	// written by compatible transcript producers and ranks custom-title
	// ahead of them.
	CompatibleTitleEvents bool
	// aiTitleFallback enables native Claude ai-title metadata. A user rename
	// (/rename command or custom-title) keeps priority; sessionName remains a
	// compatible-only field.
	aiTitleFallback bool
	// subagentMetaTitle falls back to the description in a Claude subagent's
	// sibling agent-<id>.meta.json sidecar when the transcript carries no
	// title of its own.
	subagentMetaTitle bool
	// claudeCode marks a transcript Claude Code wrote.
	claudeCode bool
}

// claudeLineagePlan describes an established fork lineage: the leading
// dropCount uuid-bearing lines of the fork transcript are a copy of
// earlier history and are dropped from the parse.
type claudeLineagePlan struct {
	parentSessionID string
	dropCount       int
	// dropUUIDs holds the dropped uuids so retained entries whose
	// parentUuid points into the dropped region can be re-rooted.
	dropUUIDs map[string]struct{}
	// keep holds the copied rows a branched marked fork retains: every
	// ancestor of a branch point, so the DAG keeps one root and each branch
	// stays attached where it was. Their content is hidden so a copied
	// prompt is not counted again.
	keep map[string]struct{}
	// marked is true when the copied prefix is identified by forkedFrom
	// markers, so it is dropped even at a branched boundary and the fork
	// stays listed with its parent before it writes anything of its own.
	marked bool
}

func claudeSniffHead(
	ctx context.Context, path string,
) (claudeHeadSniff, error) {
	if err := ctx.Err(); err != nil {
		return claudeHeadSniff{}, err
	}
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return claudeHeadSniff{}, nil //nolint:nilerr // Unavailable optional lineage metadata yields no lineage hint.
	}
	claudeSniffMu.Lock()
	e, cached := claudeSniffCache[path]
	claudeSniffMu.Unlock()
	if cached && e.size == info.Size() && e.mtimeNS == info.ModTime().UnixNano() {
		// Matching metadata does not prove matching content: a
		// same-length rewrite can restore mtime while ctime also stays
		// unchanged. Verify the bounded leading-byte digest on every
		// metadata hit before reusing a root UUID or background stamp.
		headSHA, ok := claudeHeadDigest(path)
		if ok && headSHA == e.headSHA {
			return e.sniff, nil
		}
	}

	sniff, headSHA, verified, err := claudeSniffHeadUncached(ctx, path)
	if err != nil {
		return claudeHeadSniff{}, err
	}
	if err := ctx.Err(); err != nil {
		return claudeHeadSniff{}, err
	}
	if verified {
		claudeSniffMu.Lock()
		if len(claudeSniffCache) >= claudeSniffCacheMaxEntries {
			claudeSniffCache = map[string]claudeSniffCacheEntry{}
		}
		claudeSniffCache[path] = claudeSniffCacheEntry{
			size:    info.Size(),
			mtimeNS: info.ModTime().UnixNano(),
			headSHA: headSHA,
			sniff:   sniff,
		}
		claudeSniffMu.Unlock()
	}
	return sniff, nil
}

// claudeHeadDigest hashes the leading claudeSniffDigestBytes of
// path. ok is false when the file cannot be opened or read.
func claudeHeadDigest(path string) ([sha256.Size]byte, bool) {
	f, err := os.Open(path)
	if err != nil {
		return [sha256.Size]byte{}, false
	}
	defer f.Close()
	headSHA, _, ok := claudeHashLeading(f, claudeSniffDigestBytes)
	return headSHA, ok
}

// claudeHashLeading hashes the leading limit bytes of f without
// moving the file offset, returning the digest and the number of
// bytes hashed. ok is false when the read fails, including for
// files that do not support positioned reads.
func claudeHashLeading(
	f *os.File, limit int64,
) ([sha256.Size]byte, int64, bool) {
	h := sha256.New()
	n, err := io.Copy(h, io.NewSectionReader(f, 0, limit))
	if err != nil {
		return [sha256.Size]byte{}, 0, false
	}
	var headSHA [sha256.Size]byte
	copy(headSHA[:], h.Sum(nil))
	return headSHA, n, true
}

func claudeSniffHeadUncached(
	ctx context.Context, path string,
) (claudeHeadSniff, [sha256.Size]byte, bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return claudeHeadSniff{}, [sha256.Size]byte{}, false, nil
	}
	defer f.Close()
	// Digest the head before parsing it, from the same open file, so
	// the stored digest cannot describe content newer than the
	// parsed lines. A rewrite racing between the digest read and the
	// parse can still pair a digest with lines it did not cover; the
	// settled file then hashes differently and the next lookup
	// misses, so the mismatch cannot be served as a hit. The parse is
	// memoized only when it consumed bytes inside the digested
	// prefix: beyond it, a rewrite could hide from the digest.
	headSHA, hashed, digestOK := claudeHashLeading(f, claudeSniffDigestBytes)
	lr := parser.NewLineReaderContext(ctx, f, parser.MaxLineSize)
	defer parser.ReleaseLineReader(lr)
	sniff, consumed, err := claudeSniffHeadLines(ctx, lr)
	verified := digestOK && consumed <= hashed
	return sniff, headSHA, verified, err
}

func claudeSniffHeadLines(
	ctx context.Context, lr *parser.LineReader,
) (claudeHeadSniff, int64, error) {
	var forkParentID string
	for range claudeLineageSniffMaxLines {
		if err := ctx.Err(); err != nil {
			return claudeHeadSniff{}, lr.BytesRead, err
		}
		lineBytes, ok := lr.NextBytes()
		if !ok {
			if lr.Err() != nil {
				if err := ctx.Err(); err != nil {
					return claudeHeadSniff{}, lr.BytesRead, err
				}
			}
			return claudeHeadSniff{forkParentID: forkParentID}, lr.BytesRead, nil
		}
		var lineBatch [][]byte
		if gjson.ValidBytes(lineBytes) {
			lineBatch = [][]byte{lineBytes}
		} else {
			lineBatch = parser.RecoverTrailingJSONObjectsBytes(lineBytes)
		}
		for _, rec := range lineBatch {
			uuid := gjson.GetBytes(rec, "uuid").Str
			if uuid == "" {
				if gjson.GetBytes(rec, "type").Str == "derived-from" {
					if id := claudeDerivedFromForkParent(rec); id != "" {
						forkParentID = id
					}
				}
				continue
			}
			// The first chain entry of a well-formed transcript (or of a
			// replayed copy, which starts at the conversation root) has no
			// parentUuid. Any other head shape is unexpected: fail open.
			if gjson.GetBytes(rec, "parentUuid").Str != "" {
				return claudeHeadSniff{forkParentID: forkParentID}, lr.BytesRead, nil
			}
			return claudeHeadSniff{
				rootUUID:     uuid,
				rootIsBG:     gjson.GetBytes(rec, "sessionKind").Str == "bg",
				ok:           true,
				forkParentID: forkParentID,
			}, lr.BytesRead, nil
		}
	}
	if err := ctx.Err(); err != nil {
		return claudeHeadSniff{}, lr.BytesRead, err
	}
	return claudeHeadSniff{forkParentID: forkParentID}, lr.BytesRead, nil
}

// claudeDerivedFromForkParent returns the session a version 1
// derived-from record names as forked from. The record lists inherited
// links before its own, so the last via:"fork" entry is the nearest
// ancestor, unless a later via:"clear" entry started unrelated work.
// Other via values (compact, resume, subprocess) are not transitions
// between conversations.
func claudeDerivedFromForkParent(line []byte) string {
	if gjson.GetBytes(line, "v").Raw != "1" {
		return ""
	}
	var parent string
	gjson.GetBytes(line, "sessions").ForEach(func(_, s gjson.Result) bool {
		switch s.Get("via").Str {
		case "fork":
			parent = s.Get("id").Str
		case "clear":
			parent = ""
		}
		return true
	})
	return parent
}

// claudeRecordedForkParent returns the fork parent the head of path
// records, or "" when it records none.
func claudeRecordedForkParent(path string, self claudeHeadSniff) string {
	if self.forkParentID == strings.TrimSuffix(filepath.Base(path), ".jsonl") {
		return ""
	}
	return self.forkParentID
}

// claudeFindForkParentTranscript returns the top-level transcript of
// session parentID in any project directory under the root that holds
// the fork at path. It returns "" when none exists.
func claudeFindForkParentTranscript(path, parentID string) string {
	return parser.ClaudeFindSourceFile(filepath.Dir(filepath.Dir(path)), parentID)
}

// claudeForkLine is one uuid-bearing line of a fork transcript.
type claudeForkLine struct {
	uuid       string
	parentUUID string
	// chainEntry marks user/assistant records — the ones the parser
	// collects into DAG entries and whose parent links matter for
	// boundary re-rooting.
	chainEntry bool
}

// claudeScanUUIDs streams every uuid-bearing line of a transcript in
// order. Errors and malformed lines are skipped; lineage resolution
// fails open on incomplete data.
func claudeScanUUIDs(
	ctx context.Context, path string, visit func(line claudeForkLine),
) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, nil
	}
	defer f.Close()
	lr := parser.NewLineReaderContext(ctx, f, parser.MaxLineSize)
	defer parser.ReleaseLineReader(lr)
	for {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		lineBytes, ok := lr.NextBytes()
		if !ok {
			break
		}
		var lineBatch [][]byte
		if gjson.ValidBytes(lineBytes) {
			lineBatch = [][]byte{lineBytes}
		} else {
			lineBatch = parser.RecoverTrailingJSONObjectsBytes(lineBytes)
		}
		for _, rec := range lineBatch {
			uuid := gjson.GetBytes(rec, "uuid").Str
			if uuid == "" {
				continue
			}
			entryType := gjson.GetBytes(rec, "type").Str
			visit(claudeForkLine{
				uuid:       uuid,
				parentUUID: gjson.GetBytes(rec, "parentUuid").Str,
				chainEntry: entryType == "user" || entryType == "assistant",
			})
		}
	}
	return lr.Err() == nil, nil
}

// claudeLineageCaptureSiblings returns the sibling transcripts the lineage
// parser must be able to read for path: when path is a top-level project
// transcript whose head is a bg-marked fork, every sibling .jsonl in the same
// project directory whose first chain entry replays the fork's root uuid.
// Only bg-marked forks ever trim or link, so interactive originals, subagent
// transcripts, and unrelated conversations contribute no entries. The set is
// exactly the candidate filter claudeResolveSiblingLineage applies, so a
// capture generation carries every input the parser needs at replay time.
func claudeLineageCaptureSiblings(ctx context.Context, path string) ([]string, error) {
	self, err := claudeSniffHead(ctx, path)
	if err != nil {
		return nil, err
	}
	if parentID := claudeRecordedForkParent(path, self); parentID != "" {
		if parentPath := claudeFindForkParentTranscript(path, parentID); parentPath != "" {
			return []string{parentPath}, nil
		}
		return nil, nil
	}
	if !self.ok || !self.rootIsBG {
		return nil, nil
	}
	dir := filepath.Dir(path)
	dirEntries, err := os.ReadDir(dir)
	if err != nil {
		return nil, parser.InvalidRawCapturePlan(
			"read Claude lineage siblings: %s", parser.RawCaptureFilesystemError(err),
		)
	}
	base := filepath.Base(path)
	var siblings []string
	for _, entry := range dirEntries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		name := entry.Name()
		if entry.IsDir() || name == base ||
			!strings.HasSuffix(name, ".jsonl") ||
			strings.HasPrefix(name, "agent-") {
			continue
		}
		siblingPath := filepath.Join(dir, name)
		sniff, err := claudeSniffHead(ctx, siblingPath)
		if err != nil {
			return nil, err
		}
		// A sibling that records its fork parent was written by a newer
		// Claude Code than this unrecorded fork, so it is a descendant,
		// never an ancestor.
		if sniff.ok && sniff.rootUUID == self.rootUUID && sniff.forkParentID == "" {
			siblings = append(siblings, siblingPath)
		}
	}
	return siblings, nil
}

// claudeResolveSiblingLineage establishes the background-fork lineage
// for path, or returns nil when no lineage can be positively oriented.
// Sibling discovery is head-sniff only (memoized per size and mtime,
// with a bounded leading digest verifying every metadata hit).
// Qualifying candidates' full uuid sets are read once per full parse of a
// bg-marked fork.
func claudeResolveSiblingLineage(
	ctx context.Context, path string,
) (*claudeLineagePlan, error) {
	self, err := claudeSniffHead(ctx, path)
	if err != nil {
		return nil, err
	}
	if parentID := claudeRecordedForkParent(path, self); parentID != "" {
		return claudeResolveRecordedForkLineage(ctx, path, parentID)
	}
	if !self.ok || !self.rootIsBG {
		return nil, nil
	}
	dir := filepath.Dir(path)
	dirEntries, err := os.ReadDir(dir)
	if err != nil {
		return nil, nil //nolint:nilerr // Unavailable optional lineage metadata yields no lineage hint.
	}
	base := filepath.Base(path)
	type candidate struct {
		path string
		stem string
		bg   bool
	}
	var candidates []candidate
	for _, de := range dirEntries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		name := de.Name()
		if de.IsDir() || name == base ||
			!strings.HasSuffix(name, ".jsonl") ||
			strings.HasPrefix(name, "agent-") {
			continue
		}
		sibling, err := claudeSniffHead(ctx, filepath.Join(dir, name))
		if err != nil {
			return nil, err
		}
		if !sibling.ok || sibling.rootUUID != self.rootUUID ||
			sibling.forkParentID != "" {
			continue
		}
		candidates = append(candidates, candidate{
			path: filepath.Join(dir, name),
			stem: strings.TrimSuffix(name, ".jsonl"),
			bg:   sibling.rootIsBG,
		})
	}
	if len(candidates) == 0 {
		return nil, nil
	}
	// Non-bg candidates first so an interactive original wins a run
	// tie against an unrelated bg fork of the same original.
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].bg != candidates[j].bg {
			return !candidates[i].bg
		}
		return candidates[i].stem < candidates[j].stem
	})

	var forkSeq []claudeForkLine
	complete, err := claudeScanUUIDs(ctx, path, func(line claudeForkLine) {
		forkSeq = append(forkSeq, line)
	})
	if err != nil {
		return nil, err
	}
	if !complete || len(forkSeq) == 0 {
		return nil, nil
	}

	// Pick the candidate whose uuid set covers the longest contiguous
	// leading run of the fork: with chained ancestors sharing one
	// root, the nearest ancestor is the one the fork replayed. A bg
	// candidate that fully covers the fork is its descendant or twin,
	// where content gives no direction. A strict superset never wins. A
	// bg candidate holding a uuid the fork's leading run lacks is a
	// divergent sibling or an ancestor that outlived the fork point;
	// content gives no direction there either. Such candidates and
	// equal-set twins elect direction deterministically by stem: the
	// larger stem trims against the smaller, never the reverse, so
	// the smaller twin keeps the content and no cycle can form.
	forkStem := strings.TrimSuffix(base, ".jsonl")
	// distinct[n] counts the distinct uuids in the fork's first n rows.
	distinct := make([]int, len(forkSeq)+1)
	seen := make(map[string]struct{}, len(forkSeq))
	for i, line := range forkSeq {
		seen[line.uuid] = struct{}{}
		distinct[i+1] = len(seen)
	}
	bestRun := 0
	bestStem := ""
	var bestSet map[string]struct{}
	var bestTied, bestBG, covered bool
	for _, c := range candidates {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		set := make(map[string]struct{})
		complete, err := claudeScanUUIDs(ctx, c.path, func(line claudeForkLine) {
			set[line.uuid] = struct{}{}
		})
		if err != nil {
			return nil, err
		}
		if !complete {
			continue
		}
		run := 0
		for _, line := range forkSeq {
			if _, ok := set[line.uuid]; !ok {
				break
			}
			run++
		}
		covered = covered || c.bg && run == len(forkSeq) && len(set) > distinct[run]
		if c.bg && (len(set) > distinct[run] && (run == len(forkSeq) || forkStem < c.stem) ||
			run == len(forkSeq) && forkStem < c.stem) {
			continue
		}
		if run > bestRun {
			bestRun = run
			bestStem = c.stem
			bestSet = set
			bestTied = false
			bestBG = c.bg
		} else if run > 0 && run == bestRun && c.bg == bestBG && !maps.Equal(set, bestSet) {
			bestTied = true
		}
	}
	// Differing sets sharing a maximum may be independent forks; identical
	// sets keep the smallest stem. A covered fork takes no divergent bg parent.
	if bestRun == 0 || bestTied || covered && bestBG && len(bestSet) > distinct[bestRun] {
		return nil, nil
	}
	dropUUIDs, ok := claudeReplayTrim(forkSeq, bestRun)
	if !ok {
		return nil, nil
	}
	return &claudeLineagePlan{
		parentSessionID: bestStem,
		dropCount:       bestRun,
		dropUUIDs:       dropUUIDs,
	}, nil
}

// claudeResolveRecordedForkLineage links path to the parent its
// derived-from record names, and trims the leading entries whose uuids
// that parent's transcript also holds. The link stands even when the
// parent transcript is absent or the trim fails open: the record, not
// content overlap, establishes it.
func claudeResolveRecordedForkLineage(
	ctx context.Context, path, parentID string,
) (*claudeLineagePlan, error) {
	plan := &claudeLineagePlan{parentSessionID: parentID}
	parentPath := claudeFindForkParentTranscript(path, parentID)
	if parentPath == "" {
		return plan, nil
	}
	parentUUIDs := make(map[string]struct{})
	complete, err := claudeScanUUIDs(ctx, parentPath, func(line claudeForkLine) {
		parentUUIDs[line.uuid] = struct{}{}
	})
	if err != nil {
		return nil, err
	}
	if !complete {
		return plan, nil
	}
	run := 0
	forkSeq := make([]claudeForkLine, 0)
	complete, err = claudeScanUUIDs(ctx, path, func(line claudeForkLine) {
		if _, ok := parentUUIDs[line.uuid]; ok && run == len(forkSeq) {
			run++
		}
		forkSeq = append(forkSeq, line)
	})
	if err != nil {
		return nil, err
	}
	if !complete || run == 0 {
		return plan, nil
	}
	if dropUUIDs, ok := claudeReplayTrim(forkSeq, run); ok {
		plan.dropCount = run
		plan.dropUUIDs = dropUUIDs
	}
	return plan, nil
}

// claudeDerivedFromLauncher returns the launcher recorded for this session.
func claudeDerivedFromLauncher(line []byte, sessionID string) string {
	if gjson.GetBytes(line, "v").Raw != "1" {
		return ""
	}
	var parent string
	gjson.GetBytes(line, "sessions").ForEach(func(_, s gjson.Result) bool {
		if s.Get("via").Str == "subprocess" && s.Get("started").Str == sessionID && s.Get("id").Str != sessionID {
			parent = strings.Clone(s.Get("id").Str)
		}
		return true
	})
	return parent
}

// claudeResolveMarkedForkLineage plans the trim of a fork whose copied
// entries carry forkedFrom markers, or returns nil when the head shows none.
// The copied run is the leading uuid-bearing lines up to the first unmarked
// one, so it needs no parent transcript; the last marker names the parent. A
// branched boundary keeps the ancestors of each branch point as hidden rows.
func claudeResolveMarkedForkLineage(
	ctx context.Context, path string,
) (*claudeLineagePlan, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil
	}
	defer f.Close()
	lr := parser.NewLineReaderContext(ctx, f, parser.MaxLineSize)
	defer parser.ReleaseLineReader(lr)
	var parent, parentRowID string
	var uuidLines, markedThrough int
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		line, ok := lr.NextBytes()
		if !ok {
			break
		}
		var lineBatch [][]byte
		if gjson.ValidBytes(line) {
			lineBatch = [][]byte{line}
		} else {
			lineBatch = parser.RecoverTrailingJSONObjectsBytes(line)
		}
		done := false
		for _, rec := range lineBatch {
			if gjson.GetBytes(rec, "uuid").Str == "" {
				continue
			}
			uuidLines++
			marker := gjson.GetBytes(rec, "forkedFrom.sessionId").Str
			if marker == "" {
				done = true
				break
			}
			markedThrough, parent = uuidLines, strings.Clone(marker)
			parentRowID = gjson.GetBytes(rec, "sessionId").Str
		}
		if done {
			break
		}
	}
	// A marker naming the transcript's own session marks no copy. The
	// session is the one its rows state; the file name stands in only for
	// rows that state none, since an upload can carry any name.
	if parentRowID == "" {
		parentRowID = strings.TrimSuffix(filepath.Base(path), ".jsonl")
	}
	if markedThrough == 0 || parent == parentRowID {
		return nil, nil
	}
	plan := &claudeLineagePlan{parentSessionID: parent, marked: true}
	var forkSeq []claudeForkLine
	complete, err := claudeScanUUIDs(ctx, path, func(line claudeForkLine) {
		forkSeq = append(forkSeq, line)
	})
	if err != nil {
		return nil, err
	}
	if !complete || len(forkSeq) < markedThrough {
		return plan, nil
	}
	// The markers identify the copies, so they are dropped even at a
	// branched boundary. There every ancestor of a branch point stays as
	// hidden ancestry, so the DAG keeps one root and each branch stays
	// attached where it was.
	var ok bool
	plan.dropCount = markedThrough
	plan.dropUUIDs, ok = claudeReplayTrim(forkSeq, markedThrough)
	if !ok {
		plan.keep = claudeBranchAncestry(forkSeq, markedThrough)
		for uuid := range plan.keep {
			delete(plan.dropUUIDs, uuid)
		}
	}
	return plan, nil
}

// claudeBranchAncestry returns the copied chain rows among the first run
// lines of forkSeq that are an ancestor of, or are, a row a retained chain
// entry hangs off.
func claudeBranchAncestry(forkSeq []claudeForkLine, run int) map[string]struct{} {
	copied := make(map[string]claudeForkLine, run)
	for _, line := range forkSeq[:run] {
		copied[line.uuid] = line
	}
	keep := make(map[string]struct{})
	seen := make(map[string]struct{})
	for _, line := range forkSeq[run:] {
		if !line.chainEntry {
			continue
		}
		for uuid := line.parentUUID; ; {
			row, ok := copied[uuid]
			if !ok {
				break
			}
			if _, dup := seen[uuid]; dup {
				break
			}
			seen[uuid] = struct{}{}
			if row.chainEntry {
				keep[uuid] = struct{}{}
			}
			uuid = row.parentUUID
		}
	}
	return keep
}

// claudeReplayTrim returns the uuids of the leading run lines of
// forkSeq, the replayed prefix. ok is false when more than one
// retained chain entry hangs off the dropped region: the replay
// boundary then carries retry or fork branches, and re-rooting them
// all would collapse the DAG into a linear merge, so the trim fails
// open and the intact DAG keeps its branch semantics.
func claudeReplayTrim(
	forkSeq []claudeForkLine, run int,
) (map[string]struct{}, bool) {
	dropUUIDs := make(map[string]struct{}, run)
	for _, line := range forkSeq[:run] {
		dropUUIDs[line.uuid] = struct{}{}
	}
	danglingChildren := 0
	for _, line := range forkSeq[run:] {
		if !line.chainEntry {
			continue
		}
		if _, dropped := dropUUIDs[line.parentUUID]; dropped {
			danglingChildren++
		}
	}
	return dropUUIDs, danglingChildren <= 1
}
