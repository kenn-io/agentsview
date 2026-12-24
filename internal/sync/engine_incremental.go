package sync

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
)

// incrementalUpdate holds the delta produced by an
// incremental JSONL parse, used to partially update the
// session row without overwriting unrelated columns.
type incrementalUpdate struct {
	agent               parser.AgentType
	sessionID           string
	project             string
	sourceProject       string
	machine             string
	cwd                 string
	recordedGitRemote   string // appended lines never carry the source's URL
	msgs                []parser.ParsedMessage
	links               []parser.ClaudeSubagentLink
	toolCallUpdates     []parser.ParsedToolCallUpdate
	messageUsageUpdates []parser.ParsedMessageTokenUsageUpdate
	// checkpoint is the machine-local parser checkpoint to persist in the
	// same transaction as this incremental delta. nil keeps the existing
	// checkpoint (or leaves none).
	checkpoint           *db.ParserCheckpoint
	checkpointBlobs      *db.ParserCheckpointBlobs
	endedAt              time.Time
	terminationStatus    *string
	msgCount             int // total (old + new)
	userMsgCount         int // total (old + new)
	fileSize             int64
	fileMtime            int64
	fileHash             string
	nextOrdinal          int
	lastEntryUUID        string
	totalOutputTokens    int // absolute (old + new)
	peakContextTokens    int // absolute max(old, new)
	hasTotalOutputTokens bool
	hasPeakContextTokens bool
	providerStatHash     *pendingProviderStatHash
	// suffixReplace marks a delta that re-parses the open same-message.id
	// assistant run from its first record. msgs replaces every stored row
	// from replaceFromOrdinal onward; rows below it are left untouched and
	// the write adjusts the session aggregates from the replaced range, so
	// the count and token fields above are unused on this path.
	suffixReplace bool
	// replaceFromOrdinal is the ordinal of the run's merged message: the
	// first stored ordinal the re-parsed suffix replaces.
	replaceFromOrdinal int
}

// hasSubstantiveUserMessage reports whether the delta contains a user
// message with non-whitespace content. Such deltas can change prompt-derived
// heuristics, which the incremental signal maintainer does not fold; they
// fall back to the debounced full recompute.
func (inc *incrementalUpdate) hasSubstantiveUserMessage() bool {
	for _, m := range inc.msgs {
		if m.Role == parser.RoleUser &&
			strings.TrimSpace(m.Content) != "" {
			return true
		}
	}
	return false
}

// hasCompactBoundary reports whether the delta contains a compact-boundary
// message. Boundaries change the compaction detectors, which the incremental
// signal maintainer does not fold; they fall back to a full recompute.
func (inc *incrementalUpdate) hasCompactBoundary() bool {
	for _, m := range inc.msgs {
		if m.IsCompactBoundary {
			return true
		}
	}
	return false
}

// hasResultSubagentLink reports whether the delta carries a subagent link
// with result content. Linked results update tool_calls.result_content
// outside ToolCallResultUpdates, so the incremental secret scan never sees
// them; maintenance must decline and let the debounced full recompute
// rescan the affected call instead of stamping it current.
func (inc *incrementalUpdate) hasResultSubagentLink() bool {
	for _, link := range inc.links {
		if link.HasResult && (link.ResultContentText != "" ||
			strings.TrimSpace(link.ResultContentRaw) != "") {
			return true
		}
	}
	return false
}

// tryProviderIncrementalAppend reproduces the legacy incremental-append
// sync path for a provider-authoritative agent that supports append-only
// incremental parsing (Claude or Codex). The provider owns the byte-offset parse
// via ParseIncremental, but the engine still owns the DB-aware
// bookkeeping (session lookup, data-version and identity guards, ordinal
// resume, cross-sync split detection, and cumulative counters), so this
// drives the shared tryIncrementalJSONL with an adapter that calls the
// provider. Returns (result, true) when the incremental path produced a
// terminal result, or (result, false) to fall through to the full
// provider parse (carrying any forceReplace signal).
func (e *Engine) tryProviderIncrementalAppend(
	ctx context.Context,
	provider parser.Provider,
	source parser.SourceRef,
	file parser.DiscoveredFile,
	fingerprint parser.SourceFingerprint,
	seed []byte,
	fullHash string,
	hashState []byte,
	checkpoint *db.ParserCheckpoint,
) (processResult, bool) {
	// Match the shared tryIncrementalJSONL gate: parse-diff and an explicit
	// full import both require a complete replacement rather than an append.
	// A per-file ForceParse keeps Claude on its incremental path; Codex is the
	// explicit exception below because a single-session refresh must rebuild
	// head-derived metadata.
	if e.forceParse || e.forceFullParse || file.ForceFullParse {
		return processResult{}, false
	}
	if provider.Capabilities().Source.IncrementalAppend !=
		parser.CapabilitySupported {
		return processResult{}, false
	}
	// Incremental appends can write before the full-parse rank gate.
	if lowerRanked, err := e.providerSourceLowerRanked(
		ctx, provider, file.Agent, source,
	); err != nil {
		return processResult{
			err: fmt.Errorf("rank %s source %s: %w", file.Agent, providerDiscoveredPath(source), err),
		}, true
	} else if lowerRanked {
		return processResult{
			skip: true, suppressPresenceSweep: true,
		}, true
	}
	path := providerDiscoveredPath(source)
	if isCodexFormatAgent(file.Agent) {
		fork, err := e.db.HasCodexForkSource(ctx, string(file.Agent), e.effectiveSourcePath(path))
		if err != nil {
			return processResult{err: err}, true
		}
		if fork {
			// A full fork write updates provenance with content. This declines
			// cursor resumption without defeating later unchanged-source gates.
			return processResult{fullParseReason: "Codex fork source"}, false
		}
	}
	if path == "" {
		return processResult{}, false
	}
	// Codex-format incremental parsing intentionally preserves head-derived
	// metadata. A manual refresh, title change, or stale project needs the
	// authoritative full parse, and forceReplace prevents the later DB skip
	// gates from swallowing that refresh. Only Codex itself has a
	// session_index.jsonl title, so that check stays keyed to it: a fork would
	// pay a DB lookup that can never report a change.
	providerAgent := provider.Definition().Type
	if isCodexFormatAgent(providerAgent) {
		switch {
		case file.ForceParse:
			return processResult{forceReplace: true, fullParseReason: "refresh requested"}, false
		case e.pathNeedsProjectReparse(ctx, providerAgent, path):
			return processResult{forceReplace: true, fullParseReason: "project needs reparse"}, false
		case providerAgent == parser.AgentCodex && e.codexIndexSessionNameChanged(ctx, path):
			return processResult{forceReplace: true, fullParseReason: "session index title changed"}, false
		}
	}

	metaTitleChanged := providerAgent == parser.AgentClaude && e.claudeSubagentMetaTitleChanged(ctx, path)
	info, err := os.Stat(path)
	if err != nil {
		reason := ""
		if _, stored := e.db.GetCwdByAgentPath(ctx, e.effectiveSourcePath(path), string(file.Agent)); stored {
			reason = "source stat failed"
		}
		return processResult{forceReplace: metaTitleChanged, fullParseReason: reason}, false
	}

	if isCodexFormatAgent(providerAgent) && info.Size() < fingerprint.Size {
		// Saved progress may trail the rows already stored, so the captured
		// range cannot be trusted as an append.
		return processResult{forceReplace: true, fullParseReason: "source shrank after fingerprint"}, false
	}
	var prefixReserved, prefixNeeded bool
	var sidecarSizes map[string]int64
	parseFn := func(
		_ string, inc *db.IncrementalInfo,
	) ([]parser.ParsedMessage, []parser.ClaudeSubagentLink, []parser.ParsedToolCallUpdate, []parser.ParsedMessageTokenUsageUpdate, time.Time, int64, *string, []byte, error) {
		// Claude needs the tail message ID for split detection. Usage archives
		// also need the session end time, since they drop trailing hook rows.
		var stored claudeAppendState
		if provider.Definition().Type == parser.AgentClaude {
			var serr error
			if stored, serr = e.claudeStoredAppendState(ctx, inc); serr != nil {
				return nil, nil, nil, nil, time.Time{}, 0, nil, nil, serr
			}
		}
		outcome, status, perr := provider.ParseIncremental(
			ctx,
			parser.IncrementalRequest{
				Source:                    source,
				Fingerprint:               fingerprint,
				SessionID:                 inc.ID,
				Offset:                    inc.FileSize,
				StartOrdinal:              inc.NextOrdinal,
				Machine:                   inc.Machine,
				Seed:                      seed,
				ForbidPrefixRescan:        !prefixReserved,
				LastEntryUUID:             inc.LastEntryUUID,
				StoredAgentLabel:          inc.AgentLabel,
				StoredEntrypoint:          inc.Entrypoint,
				StoredSessionKind:         inc.SessionKind,
				StoredUserMessageCount:    inc.UserMsgCount,
				StoredClaudeLinearParse:   inc.ClaudeLinearParse,
				StoredLastClaudeMessageID: stored.lastMessageID,
				StoredTailTimestamp:       stored.tailTimestamp,
				StoredSessionName:         stored.sessionName,
				StoredPRLinks:             stored.prLinks,
				StoredPendingUsageOrdinal: inc.PendingUsageOrdinal,
				StoredReasoningOrdinal:    inc.NewestReasoningUsageOrdinal,
				StoredUsageTargetsExact:   inc.UsageTargetsExact,

				PersistedToolResultSizes: sidecarSizes,
			},
		)
		if perr != nil {
			prefixNeeded = errors.Is(perr, parser.ErrIncrementalPrefixNotReserved)
			return nil, nil, nil, nil, time.Time{}, 0, nil, nil, perr
		}
		switch status {
		case parser.IncrementalNeedsFullParse:
			if outcome.ForceReplace {
				// Signal the shared helper to fall back to a
				// full parse that replaces stored messages.
				return nil, nil, nil, nil, time.Time{}, 0, nil, nil,
					parser.IncrementalFullParse(cmp.Or(outcome.FullParseReason, "provider declined"))
			}
			// A plain full-parse fallback without a replace request.
			// The Claude provider always sets ForceReplace on its
			// fallbacks (a DAG fork can drop or re-branch stored
			// rows), so this branch serves providers that only need
			// an append-preserving full parse.
			return nil, nil, nil, nil, time.Time{}, 0, nil, nil, parser.ErrDAGDetected
		case parser.IncrementalNoNewData:
			return nil, nil, nil, nil, time.Time{}, 0, nil, nil, nil
		default:
			var terminationStatus *string
			if outcome.TerminationStatus != nil {
				status := string(*outcome.TerminationStatus)
				terminationStatus = &status
			}
			return outcome.Messages, outcome.SubagentLinks,
				outcome.ToolCallUpdates,
				outcome.MessageTokenUsageUpdates,
				outcome.EndedAt, outcome.ConsumedBytes, terminationStatus,
				outcome.NextCursor, nil
		}
	}

	// The fingerprint's hash describes the bytes at info only when both saw
	// the same size and modified time.
	var currentHash string
	if fingerprint.Size == info.Size() &&
		fingerprint.MTimeNS == info.ModTime().UnixNano() {
		currentHash = fingerprint.Hash
	}
	run := func() (processResult, bool) {
		return e.tryIncrementalJSONL(
			ctx, file, info, fingerprint.Size, file.Agent, parseFn,
			checkpoint, fullHash, hashState, currentHash, metaTitleChanged, prefixReserved, &sidecarSizes,
		)
	}
	// A cursor-cache miss is reported before any prefix read, so the small
	// tail lease is released and the retry reserves for the rescan.
	if result, ok := run(); ok || !prefixNeeded {
		return result, ok
	}
	prefixReserved = true
	return run()
}

// sourceOnlyTouched reports whether a same-size source still holds the bytes
// last parsed, and records its new modified time when it does. An agent can
// refresh a running session's modified time without writing to it; parsing
// the whole transcript again for that would cost its full size each time.
// currentHash is the provider fingerprint's hash of the bytes at info, so a
// provider that folds companion files into its fingerprint still re-parses
// when one of those changes.
func (e *Engine) sourceOnlyTouched(
	ctx context.Context, path string, info os.FileInfo,
	sessionID, currentHash string,
) bool {
	if currentHash == "" {
		return false
	}
	storedHash, ok := e.db.GetSessionFileHash(ctx, sessionID)
	if !ok || storedHash != currentHash {
		return false
	}
	changeTime, _ := fileChangeTime(path, info)
	if err := e.db.RecordSourceTouch(
		ctx, sessionID, info.ModTime().UnixNano(), changeTime,
	); err != nil {
		log.Printf("recording unchanged source %s: %v", sessionID, err)
		return false
	}
	return true
}

// claudeAppendState is the stored Claude session state an append parse needs.
type claudeAppendState struct {
	lastMessageID *string
	tailTimestamp time.Time
	sessionName   *string
	prLinks       map[string]struct{}
}

// claudeStoredAppendState reads the stored tail message ID for split
// detection, plus the tail time, PR links, and session name. Usage archives
// need the session end time, since they drop trailing hook rows.
func (e *Engine) claudeStoredAppendState(
	ctx context.Context, inc *db.IncrementalInfo,
) (claudeAppendState, error) {
	id := e.db.LastClaudeMessageID(ctx, inc.ID)
	state := claudeAppendState{lastMessageID: &id}
	var tailTimestamp string
	terr := e.db.Reader().QueryRow(ctx, `
		SELECT COALESCE((SELECT NULLIF(ended_at, '') FROM sessions WHERE id = ? AND ?),
		 (SELECT timestamp FROM messages WHERE session_id = ? AND ordinal < ? ORDER BY ordinal DESC LIMIT 1), '')`,
		inc.ID, e.db.ArchiveContent().UsageOnly(), inc.ID, inc.NextOrdinal).Scan(&tailTimestamp)
	if terr != nil && !errors.Is(terr, sql.ErrNoRows) {
		return state, parser.IncrementalFullParse("cannot read stored tail timestamp")
	}
	state.tailTimestamp, _ = db.ParseStoredTimestamp(tailTimestamp)
	links, lerr := e.db.GetSessionPRLinkURLs(ctx, inc.ID)
	if lerr != nil {
		return state, fmt.Errorf("read stored Claude pr links: %w", lerr)
	}
	state.prLinks = links
	if !e.db.ArchiveContent().UsageOnly() {
		name, found, nerr := e.db.GetSessionName(ctx, inc.ID)
		if nerr != nil {
			return state, fmt.Errorf("read stored Claude session name: %w", nerr)
		}
		if found {
			state.sessionName = &name
		}
	}
	return state, nil
}

// reserveClaudeSidecars replaces lease with one that also covers the saved
// tool outputs the captured range references, and records each output's
// captured size so the parse cannot read past what was reserved. It returns
// the new reservation size, and releases lease on error.
func (e *Engine) reserveClaudeSidecars(
	ctx context.Context, lease *parseRetentionLease,
	path string, start, end, retentionBytes int64, sizes *map[string]int64,
) (*parseRetentionLease, int64, error) {
	total, captured, err := parser.ClaudePersistedToolResultSizes(ctx, path, start, end)
	if err != nil {
		lease.Release()
		return nil, retentionBytes, err
	}
	if sizes != nil {
		*sizes = captured
	}
	if total == 0 {
		return lease, retentionBytes, nil
	}
	lease.Release()
	retentionBytes += total
	lease, err = e.retentionBudget().acquire(ctx, retentionBytes)
	return lease, retentionBytes, err
}

// errSplitScanNoCapacity reports that the retention budget could not extend a
// lease without waiting.
var errSplitScanNoCapacity = errors.New("no retention capacity for split scan")

// reserveClaudeSplitScan extends lease to also cover the bounded backward scan
// and suffix reparse of a split reply. It never waits while holding lease:
// several split reads waiting on each other's leases would deadlock. When the
// budget cannot extend now it releases lease and returns
// errSplitScanNoCapacity, so the caller falls back to a whole-transcript
// parse, which waits for its own reservation holding nothing.
func (e *Engine) reserveClaudeSplitScan(
	lease *parseRetentionLease, offset int64,
) (*parseRetentionLease, error) {
	extra := e.retentionBudget().tryAcquire(
		min(parser.ClaudeSplitScanWindow, offset),
	)
	if extra == nil {
		lease.Release()
		return nil, errSplitScanNoCapacity
	}
	lease.absorb(extra)
	return lease, nil
}

// incrementalParseFunc reads new JSONL lines from a file
// starting at the given byte offset with the given starting
// ordinal and persisted session ID. Returns parsed messages, the latest
// timestamp (endedAt), bytes consumed (relative to offset), an optional
// authoritative termination status, and any error. The consumed count covers
// only complete, valid JSON lines so it can be used as a safe resume offset.
type incrementalParseFunc func(
	path string, inc *db.IncrementalInfo,
) ([]parser.ParsedMessage, []parser.ClaudeSubagentLink, []parser.ParsedToolCallUpdate, []parser.ParsedMessageTokenUsageUpdate, time.Time, int64, *string, []byte, error)

// tryIncrementalJSONL attempts an incremental parse of an
// append-only JSONL file by reading only bytes appended since
// the last sync. Returns (result, true) on success, or
// (zero, false) to fall through to a full parse. Falls back
// to full parse when the file maps to multiple DB sessions
// (e.g. Claude DAG forks).
func (e *Engine) tryIncrementalJSONL(
	ctx context.Context,
	file parser.DiscoveredFile,
	info os.FileInfo,
	readEnd int64,
	agent parser.AgentType,
	parseFn incrementalParseFunc,
	checkpoint *db.ParserCheckpoint,
	fullHash string,
	hashState []byte,
	currentHash string,
	metaTitleChanged bool,
	rebuildsPrefix bool,
	sidecarSizes *map[string]int64,
) (processResult, bool) {
	if e.forceParse || e.forceFullParse || file.ForceFullParse {
		// Parse-diff and explicit full imports never produce append deltas.
		return processResult{}, false
	}
	lookupPath := file.Path
	if e.pathRewriter != nil {
		lookupPath = e.pathRewriter(file.Path)
	}
	inc, ok := e.db.GetSessionForIncremental(ctx, lookupPath, string(agent))
	if !ok {
		reason := ""
		if _, found := e.db.GetCwdByAgentPath(ctx, lookupPath, string(agent)); found {
			reason = "no single stored session for source"
			if _, _, active := e.db.GetFileInfoByAgentPath(ctx, lookupPath, string(agent)); !active {
				reason = "source restored"
			}
		} else if e.archiveRebuildIndex != nil {
			reason = "archive rebuild"
		} else if isCodexFormatAgent(agent) {
			sibling, label := "", ""
			switch {
			case strings.HasSuffix(file.Path, ".jsonl.zst"):
				sibling, label = strings.TrimSuffix(file.Path, ".zst"), "compressed transcript"
			case strings.HasSuffix(file.Path, ".jsonl"):
				sibling, label = file.Path+".zst", "restored plain transcript"
			}
			if sibling != "" {
				if _, found := e.db.GetCwdByAgentPath(ctx, e.effectiveSourcePath(sibling), string(agent)); found {
					reason = label
				}
			}
		}
		return processResult{forceReplace: metaTitleChanged, fullParseReason: reason}, false
	}
	if inc.FileSize <= 0 {
		return processResult{forceReplace: metaTitleChanged, fullParseReason: "no stored offset"}, false
	}

	if agent == parser.AgentClaude {
		maxOrdinal := e.db.MaxOrdinal(ctx, inc.ID)
		if maxOrdinal >= inc.NextOrdinal {
			return processResult{forceReplace: true, ordinalDrift: true, fullParseReason: "stored ordinals drifted"}, false
		}
	}
	if metaTitleChanged {
		return processResult{forceReplace: true, fullParseReason: "subagent title changed"}, false
	}

	// A session archived before the cwd allow-list was configured
	// must not keep growing through the append path, which bypasses
	// the prepareSessionWrite veto. Fall back to the full parse path
	// so the same veto applies; it also re-derives the cwd from the
	// whole file, which covers a stored cwd that predates cwd capture.
	if !e.cwdFilter.allows(inc.Cwd) {
		return processResult{fullParseReason: "cwd filter"}, false
	}

	// Existing rows from an older parser (or preserved after a truncated
	// rewrite) cannot safely append from the stored offset. Force a full
	// replacing parse so the rewrite replaces stale rows rather than appending
	// on top of them.
	if e.db.GetSessionDataVersion(ctx, inc.ID) <
		db.CurrentDataVersion() {
		return processResult{forceReplace: true, fullParseReason: "parser upgrade"}, false
	}

	// A stored truncated full parse recorded the raw file size including its
	// unfinished final line. Appending from that offset would start mid-line
	// and skip the completed record, so force a full replacing parse.
	if inc.IsTruncated {
		return processResult{forceReplace: true, fullParseReason: "stored session truncated"}, false
	}

	currentSize := info.Size()

	// A prior sync that stored no message rows has no safe append
	// boundary. Rewritten files can grow in place and keep the same
	// identity, which makes a full-file replacement look like an
	// append from the old file_size offset.
	if inc.MsgCount == 0 {
		return processResult{fullParseReason: "no stored messages"}, false
	}

	// If the file was replaced (different inode/device), fall
	// back to a full parse so we don't append on top of stale
	// state. Only check when both sides have a known identity
	// (non-zero); zeros mean the data is missing or the
	// filesystem does not expose a stable identity.
	if e.pathRewriter == nil && inc.FileInode != 0 && inc.FileDevice != 0 {
		curInode, curDevice := getFileIdentity(file.Path, info)
		if curInode != 0 && curDevice != 0 &&
			(curInode != inc.FileInode ||
				curDevice != inc.FileDevice) {
			return processResult{forceReplace: true, fullParseReason: "file replaced"}, false
		}
	}
	if currentSize < inc.FileSize {
		return processResult{forceReplace: true, fullParseReason: "file truncated"}, false
	}
	if currentSize == inc.FileSize {
		if isCodexFormatAgent(agent) {
			// A Codex-format rollout with no new transcript bytes can still
			// reach the fingerprint path. Codex's composite mtime may also
			// change when session_index.jsonl does. Let the later database
			// freshness checks decide whether to skip or full-parse.
			return processResult{fullParseReason: "mtime changed, size unchanged"}, false
		}
		// Equal times mean an earlier gate declined this row on purpose: an
		// explicit refresh, or stored metadata that needs repair.
		if !file.ForceParse && inc.FileMtime != info.ModTime().UnixNano() &&
			inc.Project != "" && !parser.NeedsProjectReparse(inc.Project) &&
			e.sourceOnlyTouched(ctx, file.Path, info, inc.ID, currentHash) {
			return processResult{skip: true, contentVerified: true}, true
		}
		return processResult{forceReplace: true, fullParseReason: "rewritten in place"}, false
	}

	// An accepted Claude checkpoint already verified the tail at the stored
	// offset. Without one (including the first growth after a full parse),
	// split the usual bootstrap hash at that offset. A longer rewrite can
	// leave just a newline there, which the append parser would skip.
	if agent == parser.AgentClaude && checkpoint == nil {
		storedHash, ok := e.db.GetSessionFileHash(ctx, inc.ID)
		if !ok || storedHash == "" {
			return processResult{forceReplace: true, fullParseReason: "missing source hash"}, false
		}
		state, prefixHash, err := codexResumeHashFn(file.Path, 0, inc.FileSize, nil)
		if err != nil {
			return processResult{forceReplace: true, fullParseReason: "cannot verify stored prefix"}, false
		}
		if prefixHash != storedHash {
			return processResult{forceReplace: true, fullParseReason: "rewritten in place"}, false
		}
		hashState = state
	}

	// Persist the same effective file_mtime a full parse would store. Codex
	// folds in session_index.jsonl (parser.CodexEffectiveMtime),
	// exactly as ParseCodexSession sets File.Mtime; a full sync of the same
	// file stores that effective value. Keeping the incremental write on the
	// same basis means parse-diff's raced guard -- which reads the freshly
	// parsed effective File.Mtime -- compares against a matching stored
	// file_mtime no matter whether the last write was incremental or full,
	// and shouldSkipCodex's storedMtime==effectiveMtime fast path stays
	// accurate. Other JSONL agents, including TraeX, keep the raw stat.
	incMtime := info.ModTime().UnixNano()
	if agent == parser.AgentCodex {
		incMtime = e.codexMetadata().EffectiveMtime(file.Path, incMtime)
	}

	// Incremental parse seam: every gate above returns a lease-free decline.
	// From here parseFn reads and parses the appended bytes, so acquire a
	// retention lease estimated from the stat snapshot. It is attached to the
	// incremental results below and released on every decline (fall-through to
	// a full parse re-acquires at the provider parse seam) or skip return.
	sourceBytes := readEnd - inc.FileSize
	retentionBytes := sourceBytes
	if rebuildsPrefix {
		retentionBytes = readEnd
	}
	lease, leaseErr := e.retentionBudget().acquire(
		ctx, retentionBytes,
	)
	if leaseErr != nil {
		return processResult{err: leaseErr}, true
	}
	if agent == parser.AgentClaude {
		lease, _, leaseErr = e.reserveClaudeSidecars(
			ctx, lease, file.Path, inc.FileSize, readEnd, retentionBytes, sidecarSizes,
		)
		if leaseErr != nil {
			return processResult{err: leaseErr}, true
		}
	}

	newMsgs, links, toolCallUpdates, messageUsageUpdates, endedAt, consumed, terminationStatus, cursor, err := parseFn(
		file.Path, inc,
	)
	if err != nil {
		lease.Release()
		if parser.IsIncrementalFullParseFallback(err) {
			// The fallback fires when appended lines update
			// already-stored rows (toolUseResult.agentId
			// linkage, same-message.id chunk merging). The
			// full parse must replace existing messages —
			// otherwise the append-only write path skips
			// rows whose ordinal ≤ maxOrd and the updates
			// are silently dropped.
			return processResult{forceReplace: true, fullParseReason: parser.FullParseReason(err)}, false
		}
		if errors.Is(err, parser.ErrIncrementalPrefixNotReserved) {
			return processResult{}, false
		}
		log.Printf("incremental %s %s: %v (full parse)", agent, file.Path, err)
		return processResult{fullParseReason: "incremental read error"}, false
	}

	if isCodexFormatAgent(agent) {
		prepareCodexResultIdentities(newMsgs, toolCallUpdates)
	}
	if len(toolCallUpdates) > 0 {
		positions := make([]db.ToolCallPosition, len(toolCallUpdates))
		for i, update := range toolCallUpdates {
			positions[i] = db.ToolCallPosition{MessageOrdinal: update.MessageOrdinal, CallIndex: update.CallIndex}
		}
		missing, err := e.db.HasMissingToolResultMetadata(ctx, inc.ID, positions)
		if err != nil {
			lease.Release()
			return processResult{err: err}, true
		}
		if missing {
			lease.Release()
			return processResult{forceReplace: true, fullParseReason: "missing tool result metadata"}, false
		}
	}

	// Use the offset through the last valid JSON line, not
	// info.Size(), so partial lines at EOF are retried on
	// the next sync.
	newOffset := inc.FileSize + consumed
	// A read that reached bytes the pre-parse stat did not see makes that
	// stat's mtime describe the earlier, shorter file. A writer that appends
	// between the stat and the read therefore leaves file_size describing
	// the later state and file_mtime the earlier one; on the next sync the
	// size matches and the mtime doesn't, which lands in the size-unchanged
	// branch above and forces a full re-parse. Re-stat once the read has
	// finished and adopt it when the file still ends at newOffset, so the
	// stored pair describes one moment. Only a read past the stat is
	// refreshed, which leaves a same-size in-place rewrite's mtime change
	// visible to the next sync.
	if newOffset > info.Size() {
		if after, statErr := os.Stat(file.Path); statErr == nil &&
			after.Size() == newOffset {
			info = after
			incMtime = after.ModTime().UnixNano()
			if agent == parser.AgentCodex {
				incMtime = e.codexMetadata().EffectiveMtime(
					file.Path, incMtime,
				)
			}
		}
	}
	var incHash string
	resumeOK := false
	// Refresh the stored content fingerprint on the incremental path. Codex
	// needs it for parse-diff's raced-skew detection; Claude needs it so
	// providerSingleSessionFresh can compare the stored hash against the
	// on-disk bytes and catch a same-size, same-mtime, same-inode in-place
	// rewrite that the size/mtime/identity skip signals cannot see.
	if hashState != nil {
		// The stored fingerprint must cover only the committed safe prefix,
		// not an unfinished partial tail at EOF. Resume the hash state
		// through newOffset (the last complete record) rather than trusting
		// the full-file hash computed by the checkpoint gate.
		// A restricted archive's state stops at a block boundary before the
		// committed offset; the gate verified the offset it records.
		stateOffset, _ := db.SHA256StateOffset(hashState)
		if state, hash, hashErr := codexResumeHashFn(
			file.Path, stateOffset, newOffset, hashState,
		); hashErr == nil {
			incHash = hash
			hashState = state
			resumeOK = true
		} else {
			log.Printf(
				"resuming %s hash for %s at %d: %v",
				agent, file.Path, newOffset, hashErr,
			)
			incHash = fullHash
		}
	} else if isCodexFormatAgent(agent) {
		if hash, err := ComputeFileHashPrefix(file.Path, newOffset); err == nil {
			incHash = hash
		}
	}

	// Persist the advanced parser checkpoint in the same transaction as the
	// delta, including Claude's first append that bootstraps the hash state.
	var nextCheckpoint *db.ParserCheckpoint
	var nextCheckpointBlobs *db.ParserCheckpointBlobs
	// Only persist the advanced checkpoint when the resumable hash state was
	// proven to cover the new offset. On reconstruction failure the write
	// keeps the previous checkpoint: its offset now disagrees with the
	// committed file size, so the next gate rejects the stale state instead
	// of resuming at a newer offset and omitting bytes.
	if resumeOK && e.pathRewriter == nil &&
		(agent == parser.AgentClaude || checkpoint != nil && len(cursor) > 0) {
		if agent == parser.AgentClaude {
			cursor = []byte{}
		}
		cpNextOrdinal := inc.NextOrdinal
		if len(newMsgs) > 0 {
			cpNextOrdinal = nextParsedOrdinal(inc.NextOrdinal, newMsgs)
		}
		anchorDigest, anchorErr := codexCheckpointAnchorDigest(
			file.Path, newOffset,
		)
		if anchorErr != nil {
			log.Printf(
				"building codex checkpoint %s: %v", file.Path, anchorErr,
			)
		} else {
			inode, device := getFileIdentity(file.Path, info)
			changeTime, _ := fileChangeTime(file.Path, info)
			built, blobs := buildCodexCheckpoint(
				inc.ID,
				string(agent),
				e.effectiveSourcePath(file.Path),
				uint64(inode),
				uint64(device),
				incMtime,
				changeTime,
				newOffset,
				cursor,
				hashState,
				incHash,
				cpNextOrdinal,
				anchorDigest,
			)
			nextCheckpoint = built
			nextCheckpointBlobs = &blobs
		}
	}

	totalOut := inc.TotalOutputTokens
	peakCtx := inc.PeakContextTokens
	hasTotalOut := inc.HasTotalOutputTokens
	hasPeakCtx := inc.HasPeakContextTokens
	// A Claude response that a tool result splits stays on the output
	// tokens of every assistant record it produced, so the aggregate
	// counts each response once, keeping its largest record like the
	// usage queries and the full parse do.
	var claudeOut map[db.ClaudeResponseUsageKey]int
	for _, m := range newMsgs {
		msgHasCtx, msgHasOut := m.TokenPresence()
		// Accumulate from per-message values already bounded to the
		// per-message clamp the central pass applies to the stored rows, so
		// a corrupt new message cannot inflate the session aggregates past
		// what the persisted rows justify (parity with the full path, which
		// re-derives message-derived totals from the clamped rows).
		if msgHasOut {
			hasTotalOut = true
			if agent == parser.AgentClaude && m.ClaudeMessageID != "" {
				key := db.ClaudeResponseUsageKey{
					MessageID: m.ClaudeMessageID,
					RequestID: m.ClaudeRequestID,
				}
				if claudeOut == nil {
					claudeOut = make(map[db.ClaudeResponseUsageKey]int)
				}
				if out := clampedTokens(m.OutputTokens); out > claudeOut[key] {
					claudeOut[key] = out
				}
			} else {
				totalOut += clampedTokens(m.OutputTokens)
			}
		}
		if ctx := clampedTokens(m.ContextTokens); msgHasCtx &&
			(!hasPeakCtx || ctx > peakCtx) {
			peakCtx = ctx
			hasPeakCtx = true
		}
	}
	if len(claudeOut) > 0 {
		appended := make([]db.ClaudeResponseUsageKey, 0, len(claudeOut))
		for key := range claudeOut {
			appended = append(appended, key)
		}
		stored, err := e.db.ClaudeResponseOutputMaxima(ctx, inc.ID, appended)
		if err != nil {
			lease.Release()
			return processResult{err: err}, true
		}
		for key, out := range claudeOut {
			if prev := stored[key]; out > prev {
				totalOut += out - prev
			}
		}
	}
	for _, usageUpdate := range messageUsageUpdates {
		if usageUpdate.HasOutputTokens {
			totalOut += clampedTokens(usageUpdate.OutputTokens)
			hasTotalOut = true
		}
		if ctx := clampedTokens(usageUpdate.ContextTokens); usageUpdate.HasContextTokens && (!hasPeakCtx || ctx > peakCtx) {
			peakCtx = ctx
			hasPeakCtx = true
		}
	}

	if len(newMsgs) == 0 {
		// No new messages, but advance the offset past
		// non-message lines (progress events, metadata)
		// so they aren't re-read on every sync. Carry
		// endedAt forward so session bounds stay current
		// with non-message timestamps (e.g. progress).
		if consumed > 0 {
			return processResult{
				sourceBytes: sourceBytes,
				incremental: &incrementalUpdate{
					agent:                agent,
					sessionID:            inc.ID,
					project:              inc.Project,
					sourceProject:        inc.SourceProject,
					machine:              inc.Machine,
					cwd:                  inc.Cwd,
					recordedGitRemote:    inc.RecordedGitRemote,
					links:                links,
					toolCallUpdates:      toolCallUpdates,
					messageUsageUpdates:  messageUsageUpdates,
					checkpoint:           nextCheckpoint,
					checkpointBlobs:      nextCheckpointBlobs,
					endedAt:              endedAt,
					terminationStatus:    terminationStatus,
					msgCount:             inc.MsgCount,
					userMsgCount:         inc.UserMsgCount,
					fileSize:             newOffset,
					fileMtime:            incMtime,
					fileHash:             incHash,
					nextOrdinal:          inc.NextOrdinal,
					lastEntryUUID:        inc.LastEntryUUID,
					totalOutputTokens:    totalOut,
					peakContextTokens:    peakCtx,
					hasTotalOutputTokens: hasTotalOut,
					hasPeakContextTokens: hasPeakCtx,
				},
				retentionLease: lease,
			}, true
		}
		// A larger source with no complete record consumed is an unfinished
		// append, not evidence that this fingerprint is fully processed. Keep
		// the persisted cursor unchanged and suppress the mtime skip entry so a
		// completed record is retried even when the writer restores the same
		// filesystem timestamp.
		lease.Release()
		return processResult{skip: true, noCacheSkip: true}, true
	}

	// Claude cross-sync split detection: when the first appended
	// assistant message shares its provider message id with the
	// last already-stored assistant message for this session, the
	// previous sync may have stopped mid-stream. The backward scan
	// settles it. When a user record sits between the stored record
	// and the appended one (parallel tool calls), the full parser does
	// not merge them either, so the window is a plain append. When the
	// run straddles the offset, re-parse from its first record and
	// replace only the rows from the run's ordinal onward. Anything the
	// scan cannot classify falls back to a whole-transcript parse.
	if agent == parser.AgentClaude {
		first := newMsgs[0]
		if first.Role == parser.RoleAssistant &&
			first.ClaudeMessageID != "" &&
			e.db.LastClaudeMessageID(ctx, inc.ID) ==
				first.ClaudeMessageID {
			// Only this work scans backward and reparses the run, so a plain
			// append never reserves the window.
			lease, leaseErr = e.reserveClaudeSplitScan(lease, inc.FileSize)
			if leaseErr != nil {
				return processResult{forceReplace: true, fullParseReason: "split reply"}, false
			}
			runStart, verdict := parser.ClaudeSplitRunStart(
				file.Path, inc.FileSize, first.ClaudeMessageID,
			)
			var update *incrementalUpdate
			if verdict == parser.ClaudeSplitFound {
				var err error
				update, err = e.tryClaudeSplitSuffixUpdate(
					ctx, file, inc, first.ClaudeMessageID, runStart,
					newOffset, incMtime, incHash, parseFn,
				)
				if err != nil {
					lease.Release()
					return processResult{err: err}, true
				}
				sourceBytes = newOffset - runStart
			}
			switch {
			case update != nil:
				if nextCheckpoint != nil {
					nextCheckpoint.NextOrdinal = update.nextOrdinal
				}
				update.checkpoint = nextCheckpoint
				update.checkpointBlobs = nextCheckpointBlobs
				log.Printf(
					"incremental %s %s: appended chunk shares"+
						" message.id with stored tail, "+
						"re-parsed the open run only",
					agent, file.Path,
				)
				return processResult{
					sourceBytes:    sourceBytes,
					incremental:    update,
					retentionLease: lease,
				}, true
			case verdict != parser.ClaudeSplitNone:
				lease.Release()
				return processResult{forceReplace: true, fullParseReason: "split reply"}, false
			}
		}
	}

	// Reparse when the first title arrives; usage-only archives discard previews.
	if !e.db.ArchiveContent().UsageOnly() &&
		(agent == parser.AgentClaude || isCodexFormatAgent(agent)) && inc.FirstMessage == "" &&
		chunkHasRealUserPrompt(agent, newMsgs) {
		lease.Release()
		return processResult{fullParseReason: "first real prompt after empty preview"}, false
	}

	newUserCount := countUserMsgs(newMsgs)
	nextOrdinal := nextParsedOrdinal(inc.NextOrdinal, newMsgs)
	lastEntryUUID := lastParsedSourceUUID(inc.LastEntryUUID, newMsgs)

	log.Printf(
		"incremental %s %s: %d new message(s) "+
			"from offset %d",
		agent, inc.ID, len(newMsgs), inc.FileSize,
	)

	return processResult{
		sourceBytes: sourceBytes,
		incremental: &incrementalUpdate{
			agent:                agent,
			sessionID:            inc.ID,
			project:              inc.Project,
			sourceProject:        inc.SourceProject,
			machine:              inc.Machine,
			cwd:                  inc.Cwd,
			recordedGitRemote:    inc.RecordedGitRemote,
			msgs:                 newMsgs,
			links:                links,
			toolCallUpdates:      toolCallUpdates,
			messageUsageUpdates:  messageUsageUpdates,
			checkpoint:           nextCheckpoint,
			checkpointBlobs:      nextCheckpointBlobs,
			endedAt:              endedAt,
			terminationStatus:    terminationStatus,
			msgCount:             inc.MsgCount + len(newMsgs),
			userMsgCount:         inc.UserMsgCount + newUserCount,
			fileSize:             newOffset,
			fileMtime:            incMtime,
			fileHash:             incHash,
			nextOrdinal:          nextOrdinal,
			lastEntryUUID:        lastEntryUUID,
			totalOutputTokens:    totalOut,
			peakContextTokens:    peakCtx,
			hasTotalOutputTokens: hasTotalOut,
			hasPeakContextTokens: hasPeakCtx,
		},
		retentionLease: lease,
	}, true
}

// tryClaudeSplitSuffixUpdate re-parses the same-message.id assistant run
// that starts at runStart and straddles inc.FileSize, at the ordinal the
// stored partial run already occupies, and returns a delta that replaces
// the stored rows from that ordinal onward. A nil update means the
// re-parse cannot be trusted to match a full parse, leaving the caller
// its whole-transcript fallback.
func (e *Engine) tryClaudeSplitSuffixUpdate(
	ctx context.Context,
	file parser.DiscoveredFile,
	inc *db.IncrementalInfo,
	messageID string,
	runStart int64,
	newOffset int64,
	incMtime int64,
	incHash string,
	parseFn incrementalParseFunc,
) (*incrementalUpdate, error) {
	// The ranged write recounts the session from stored rows. Usage-only
	// storage drops most user rows while message counts still follow the
	// source transcript, so those archives keep the full parse.
	if e.db.ArchiveContent().UsageOnly() {
		return nil, nil
	}
	runOrdinal, ok := e.db.LastClaudeAssistantOrdinal(ctx, inc.ID)
	if !ok {
		return nil, nil
	}
	// Timestamp ordering can place a hook after this assistant even
	// when its source bytes precede the run. Replacing the stored suffix
	// would then delete a row the re-parse cannot reread. Only trailing
	// hooks require a full parse; ordinary rows keep the bounded path.
	if inc.NextOrdinal > runOrdinal+1 {
		var hasHook bool
		err := e.db.Reader().QueryRow(ctx, `
			SELECT EXISTS(SELECT 1 FROM messages
			WHERE session_id = ? AND ordinal >= ? AND ordinal < ?
			  AND is_system = 1 AND source_type IN ('attachment', 'system')
			  AND NOT (`+db.ExcludeClaudeHooksSQL("source_subtype")+`))`,
			inc.ID, runOrdinal+1, inc.NextOrdinal,
		).Scan(&hasHook)
		if err != nil {
			return nil, fmt.Errorf("read trailing Claude hook rows: %w", err)
		}
		if hasHook {
			return nil, nil
		}
	}
	scanInc := *inc
	scanInc.FileSize = runStart
	scanInc.NextOrdinal = runOrdinal
	suffix, links, toolCallUpdates, messageUsageUpdates, endedAt, consumed,
		terminationStatus, _, err := parseFn(file.Path, &scanInc)
	if err != nil {
		// Re-parsing from the run's start can be declined by the same
		// fallbacks the window parse has: a queued command sorting ahead
		// of the run head, a rename or ai-title append, or a fork verdict
		// the run boundary makes unresolvable. Those mean "use the
		// whole-transcript path". Anything else is a real read or
		// database failure and propagates.
		if parser.IsIncrementalFullParseFallback(err) ||
			errors.Is(err, parser.ErrDAGDetected) {
			return nil, nil
		}
		return nil, err
	}
	// The re-parse must reproduce the stored commit boundary exactly and
	// place the merged run on its existing ordinal. Anything else means
	// the scan picked a boundary the parser disagrees with. Updates to
	// rows below the run would change aggregates the ranged write does
	// not recount, and a first real prompt must re-derive first_message
	// through the full path, as the append path requires.
	if runStart+consumed != newOffset || len(suffix) == 0 ||
		suffix[0].Ordinal != runOrdinal ||
		suffix[0].ClaudeMessageID != messageID ||
		len(toolCallUpdates) > 0 || len(messageUsageUpdates) > 0 {
		return nil, nil
	}
	if inc.FirstMessage == "" && chunkHasRealUserPrompt(file.Agent, suffix) {
		return nil, nil
	}
	return &incrementalUpdate{
		agent:              file.Agent,
		sessionID:          inc.ID,
		project:            inc.Project,
		sourceProject:      inc.SourceProject,
		machine:            inc.Machine,
		cwd:                inc.Cwd,
		recordedGitRemote:  inc.RecordedGitRemote,
		msgs:               suffix,
		links:              links,
		endedAt:            endedAt,
		terminationStatus:  terminationStatus,
		fileSize:           newOffset,
		fileMtime:          incMtime,
		fileHash:           incHash,
		nextOrdinal:        nextParsedOrdinal(runOrdinal, suffix),
		lastEntryUUID:      lastParsedSourceUUID(inc.LastEntryUUID, suffix),
		suffixReplace:      true,
		replaceFromOrdinal: runOrdinal,
	}, nil
}
