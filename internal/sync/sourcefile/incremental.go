package sourcefile

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/filestat"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/claude"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
)

// A fetched replacement may grow while keeping the old tail intact.
// Only the no-checkpoint path below compares the whole stored prefix.
func (fp *Processor) canTryIncremental(file parser.DiscoveredFile, checkpoint *db.ParserCheckpoint) bool {
	if fp.Writer.ForceParse || fp.ForceFullParse {
		return false
	}
	if !file.ForceFullParse {
		return true
	}
	return file.VerifyAppend && checkpoint == nil && strings.HasSuffix(file.Path, ".jsonl") &&
		(file.Agent == parser.AgentClaude || sessionwrite.IsCodexFormatAgent(file.Agent))
}

// TryProviderIncrementalAppend reproduces the legacy incremental-append
// sync path for a provider-authoritative agent that supports append-only
// incremental parsing (Claude or Codex). The provider owns the byte-offset parse
// via ParseIncremental, but the engine still owns the DB-aware
// bookkeeping (session lookup, data-version and identity guards, ordinal
// resume, cross-sync split detection, and cumulative counters), so this
// drives the shared tryIncrementalJSONL with an adapter that calls the
// provider. Returns (result, true) when the incremental path produced a
// terminal result, or (result, false) to fall through to the full
// provider parse (carrying any ForceReplace signal).
func (fp *Processor) TryProviderIncrementalAppend(
	ctx context.Context,
	provider parser.Provider,
	source parser.SourceRef,
	file parser.DiscoveredFile,
	fingerprint parser.SourceFingerprint,
	seed []byte,
	fullHash string,
	hashState []byte,
	checkpoint *db.ParserCheckpoint,
) (Result, bool) {
	// Match the shared tryIncrementalJSONL gate: parse-diff and an explicit
	// full import both require a complete replacement rather than an append.
	// A per-file ForceParse keeps Claude on its incremental path; Codex is the
	// explicit exception below because a single-session refresh must rebuild
	// head-derived metadata.
	if !fp.canTryIncremental(file, checkpoint) {
		return Result{}, false
	}
	if provider.Capabilities().Source.IncrementalAppend !=
		parser.CapabilitySupported {
		return Result{}, false
	}
	// Incremental appends can write before the full-parse rank gate.
	if lowerRanked, err := fp.providerSourceLowerRanked(
		ctx, provider, file.Agent, source,
	); err != nil {
		return Result{
			Err: fmt.Errorf("rank %s source %s: %w", file.Agent, ProviderDiscoveredPath(source), err),
		}, true
	} else if lowerRanked {
		return Result{
			Skip: true, SuppressPresenceSweep: true,
		}, true
	}
	path := ProviderDiscoveredPath(source)
	if sessionwrite.IsCodexFormatAgent(file.Agent) {
		fork, err := fp.Writer.DB.HasCodexForkSource(ctx, string(file.Agent), fp.Writer.EffectiveSourcePath(path))
		if err != nil {
			return Result{Err: err}, true
		}
		if fork {
			// A full fork write updates provenance with content. This declines
			// cursor resumption without defeating later unchanged-source gates.
			return Result{FullParseReason: "Codex fork source"}, false
		}
	}
	if path == "" || file.VerifyAppend && path != file.Path {
		return Result{}, false
	}
	// Codex-format incremental parsing intentionally preserves head-derived
	// metadata. A manual refresh, title change, or stale project needs the
	// authoritative full parse, and ForceReplace prevents the later DB skip
	// gates from swallowing that refresh. Only Codex itself has a
	// session_index.jsonl title, so that check stays keyed to it: a fork would
	// pay a DB lookup that can never report a change.
	providerAgent := provider.Definition().Type
	if sessionwrite.IsCodexFormatAgent(providerAgent) {
		switch {
		case file.ForceParse:
			return Result{ForceReplace: true, FullParseReason: "refresh requested"}, false
		case fp.pathNeedsProjectReparse(ctx, providerAgent, path):
			return Result{ForceReplace: true, FullParseReason: "project needs reparse"}, false
		case providerAgent == parser.AgentCodex && fp.codexIndexSessionNameChanged(ctx, path):
			return Result{ForceReplace: true, FullParseReason: "session index title changed"}, false
		}
	}

	metaTitleChanged := providerAgent == parser.AgentClaude && fp.claudeSubagentMetaTitleChanged(ctx, path)
	info, err := os.Stat(path)
	if err != nil {
		reason := ""
		if _, stored := fp.Writer.DB.GetCwdByAgentPath(ctx, fp.Writer.EffectiveSourcePath(path), string(file.Agent)); stored {
			reason = "source stat failed"
		}
		return Result{ForceReplace: metaTitleChanged, FullParseReason: reason}, false
	}

	if sessionwrite.IsCodexFormatAgent(providerAgent) && info.Size() < fingerprint.Size {
		// Saved progress may trail the rows already stored, so the captured
		// range cannot be trusted as an append.
		return Result{ForceReplace: true, FullParseReason: "source shrank after fingerprint"}, false
	}
	var prefixReserved, prefixNeeded bool
	var prLinks []parser.PRLink
	var sidecarSizes map[string]int64
	parseFn := func(
		_ string, inc *db.IncrementalInfo,
	) (incrementalParseResult, error) {
		// Claude needs the tail message ID for split detection. Usage archives
		// also need the session end time, since they drop trailing hook rows.
		var stored claudeAppendState
		if provider.Definition().Type == parser.AgentClaude {
			var serr error
			if stored, serr = fp.claudeStoredAppendState(ctx, inc); serr != nil {
				return incrementalParseResult{}, serr
			}
		}
		req := parser.IncrementalRequest{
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
		}
		if sessionwrite.IsCodexFormatAgent(providerAgent) {
			if !fp.Writer.DB.ArchiveContent().OmitsToolContent() {
				req.StoredCommand = func(id string) (*parser.ParsedToolCallPosition, bool, error) {
					return fp.Writer.DB.StoredCommandExit(ctx, inc.ID, id)
				}
			}
			if inc.UsageTargetsExact {
				req.EarlierUsageTarget = func(before int) (*int, error) {
					return fp.Writer.DB.EarlierPendingUsageOrdinal(ctx, inc.ID, before)
				}
			}
		}
		outcome, status, perr := provider.ParseIncremental(ctx, req)
		if perr != nil {
			prefixNeeded = errors.Is(perr, parser.ErrIncrementalPrefixNotReserved)
			return incrementalParseResult{}, perr
		}
		storedEndedAt := stored.endedAt
		if !storedEndedAt.IsZero() && !outcome.EndedAt.IsZero() && !outcome.EndedAt.After(storedEndedAt) {
			outcome.EndedAt = time.Time{}
		}
		switch status {
		case parser.IncrementalNeedsFullParse:
			if outcome.ForceReplace {
				// Signal the shared helper to fall back to a
				// full parse that replaces stored messages.
				return incrementalParseResult{},
					parser.IncrementalFullParse(cmp.Or(outcome.FullParseReason, "provider declined"))
			}
			// A plain full-parse fallback without a replace request.
			// The Claude provider always sets ForceReplace on its
			// fallbacks (a DAG fork can drop or re-branch stored
			// rows), so this branch serves providers that only need
			// an append-preserving full parse.
			return incrementalParseResult{}, claude.ErrDAGDetected
		case parser.IncrementalNoNewData:
			return incrementalParseResult{}, nil
		default:
			if providerAgent == parser.AgentClaude {
				prLinks = outcome.PRLinks
				// Progress records can already have advanced the session end
				// beyond both the last message and this entire append.
				outcome.EndedAt = parser.LaterTime(outcome.EndedAt, stored.endedAt)
			}
			var terminationStatus *string
			if outcome.TerminationStatus != nil {
				status := string(*outcome.TerminationStatus)
				terminationStatus = &status
			}
			return incrementalParseResult{
				msgs:                outcome.Messages,
				lateHookMsgs:        outcome.LateHookMessages,
				prLinks:             outcome.PRLinks,
				webSearchCounts:     outcome.WebSearchCounts,
				links:               outcome.SubagentLinks,
				toolCallUpdates:     outcome.ToolCallUpdates,
				messageUsageUpdates: outcome.MessageTokenUsageUpdates,
				endedAt:             outcome.EndedAt,
				storedTailTimestamp: stored.tailTimestamp,
				consumed:            outcome.ConsumedBytes,
				sessionTotal:        outcome.SessionTotal,
				terminationStatus:   terminationStatus,
				cursor:              outcome.NextCursor,
			}, nil
		}
	}

	// The fingerprint's hash describes the bytes at info only when both saw
	// the same size and modified time.
	var currentHash string
	if fingerprint.Size == info.Size() &&
		fingerprint.MTimeNS == info.ModTime().UnixNano() {
		currentHash = fingerprint.Hash
	}
	run := func() (Result, bool) {
		result, ok := fp.tryIncrementalJSONL(
			ctx, file, info, fingerprint.Size, file.Agent, parseFn,
			checkpoint, fullHash, hashState, currentHash, metaTitleChanged, prefixReserved, &sidecarSizes,
		)
		if ok && result.Incremental != nil {
			result.Incremental.PRLinks = prLinks
		}
		return result, ok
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
func (fp *Processor) sourceOnlyTouched(
	ctx context.Context, path string, info os.FileInfo,
	sessionID, currentHash string,
) bool {
	if currentHash == "" {
		return false
	}
	storedHash, ok := fp.Writer.DB.GetSessionFileHash(ctx, sessionID)
	if !ok || storedHash != currentHash {
		return false
	}
	changeTime, _ := filestat.ChangeTime(path, info)
	if err := fp.Writer.DB.RecordSourceTouch(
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
	endedAt       time.Time
	sessionName   *string
	prLinks       map[string]struct{}
}

// claudeStoredAppendState reads the stored tail message ID for split
// detection, plus the tail time, session ended_at, PR links, and session name.
// Usage archives need the session end time, since they drop trailing hook rows.
func (fp *Processor) claudeStoredAppendState(
	ctx context.Context, path string, inc *db.IncrementalInfo,
) (claudeAppendState, error) {
	// The sole active session can be a surviving in-file fork. It
	// cannot consume the main session's updates, even if delegation
	// gives both sessions the same relationship type.
	if inc.ID != sessionwrite.ApplyIDPrefixToID(fp.Writer.IDPrefix, ClaudeSessionIDFromPath(path)) {
		return claudeAppendState{}, parser.IncrementalFullParse("Claude fork source")
	}
	id := fp.Writer.DB.LastClaudeMessageID(ctx, inc.ID)
	state := claudeAppendState{lastMessageID: &id}
	var tailTimestamp, sessionEndedAt string
	terr := fp.Writer.DB.Reader().QueryRow(ctx, `
		SELECT COALESCE((SELECT NULLIF(ended_at, '') FROM sessions WHERE id = ? AND ?),
		 (SELECT timestamp FROM messages WHERE session_id = ? AND ordinal < ? ORDER BY ordinal DESC LIMIT 1), ''),
		 COALESCE((SELECT ended_at FROM sessions WHERE id = ?), '')`,
		inc.ID, fp.Writer.DB.ArchiveContent().UsageOnly(), inc.ID, inc.NextOrdinal, inc.ID).Scan(&tailTimestamp, &sessionEndedAt)
	if terr != nil && !errors.Is(terr, sql.ErrNoRows) {
		return state, parser.IncrementalFullParse("cannot read stored tail timestamp")
	}
	state.tailTimestamp, _ = db.ParseStoredTimestamp(tailTimestamp)
	state.endedAt, _ = db.ParseStoredTimestamp(sessionEndedAt)
	// Omitted trailing tool_result rows advance sessions.ended_at without
	// leaving a row in messages, so tailTimestamp must be at least endedAt.
	if state.endedAt.After(state.tailTimestamp) {
		state.tailTimestamp = state.endedAt
	}
	links, lerr := fp.Writer.DB.GetSessionPRLinkURLs(ctx, inc.ID)
	if lerr != nil {
		return state, fmt.Errorf("read stored Claude pr links: %w", lerr)
	}
	state.prLinks = links
	if !fp.Writer.DB.ArchiveContent().UsageOnly() {
		name, found, nerr := fp.Writer.DB.GetSessionName(ctx, inc.ID)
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
func (fp *Processor) reserveClaudeSidecars(
	ctx context.Context, lease *sessionwrite.ParseRetentionLease,
	path string, start, end, retentionBytes int64, sizes *map[string]int64,
) (*sessionwrite.ParseRetentionLease, int64, error) {
	total, captured, err := claude.ClaudePersistedToolResultSizes(ctx, path, start, end)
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
	lease, err = fp.Writer.RetentionBudget().Acquire(ctx, retentionBytes)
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
func (fp *Processor) reserveClaudeSplitScan(
	lease *sessionwrite.ParseRetentionLease, offset int64,
) (*sessionwrite.ParseRetentionLease, error) {
	extra := fp.Writer.RetentionBudget().TryAcquire(
		min(claude.ClaudeSplitScanWindow, offset),
	)
	if extra == nil {
		lease.Release()
		return nil, errSplitScanNoCapacity
	}
	lease.Absorb(extra)
	return lease, nil
}

// maxLateHookSpliceRows caps how many stored tail messages an incremental
// Claude late-hook splice will shift in place before falling back to a full
// parse. Real late hook records land within a few rows of the tail.
const maxLateHookSpliceRows = 256

type incrementalParseResult struct {
	msgs                []parser.ParsedMessage
	lateHookMsgs        []parser.ParsedMessage
	prLinks             []parser.PRLink
	webSearchCounts     map[string]int
	links               []parser.ClaudeSubagentLink
	toolCallUpdates     []parser.ParsedToolCallUpdate
	messageUsageUpdates []parser.ParsedMessageTokenUsageUpdate
	endedAt             time.Time
	storedTailTimestamp time.Time
	consumed            int64
	sessionTotal        *parser.ParsedSessionTotal
	terminationStatus   *string
	cursor              []byte
}

// incrementalParseFunc reads new JSONL lines from a file
// starting at the given byte offset with the given starting
// ordinal and persisted session ID. The consumed count covers
// only complete, valid JSON lines so it can be used as a safe resume offset.
type incrementalParseFunc func(
	path string, inc *db.IncrementalInfo,
) (incrementalParseResult, error)

// tryIncrementalJSONL attempts an incremental parse of an
// append-only JSONL file by reading only bytes appended since
// the last sync. Returns (result, true) on success, or
// (zero, false) to fall through to a full parse. Falls back
// to full parse when the file maps to multiple DB sessions
// (e.g. Claude DAG forks).
func (fp *Processor) tryIncrementalJSONL(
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
) (Result, bool) {
	if !fp.canTryIncremental(file, checkpoint) {
		// Parse-diff and explicit full imports never produce append deltas.
		return Result{}, false
	}
	lookupPath := file.Path
	if fp.Writer.PathRewriter != nil {
		lookupPath = fp.Writer.PathRewriter(file.Path)
	}
	inc, ok := fp.Writer.DB.GetSessionForIncremental(ctx, lookupPath, string(agent))
	if !ok {
		reason := ""
		if _, found := fp.Writer.DB.GetCwdByAgentPath(ctx, lookupPath, string(agent)); found {
			reason = "no single stored session for source"
			if _, _, active := fp.Writer.DB.GetFileInfoByAgentPath(ctx, lookupPath, string(agent)); !active {
				reason = "source restored"
			}
		} else if fp.Writer.ArchiveRebuildIndex != nil {
			reason = "archive rebuild"
		} else if sessionwrite.IsCodexFormatAgent(agent) {
			sibling, label := "", ""
			switch {
			case strings.HasSuffix(file.Path, ".jsonl.zst"):
				sibling, label = strings.TrimSuffix(file.Path, ".zst"), "compressed transcript"
			case strings.HasSuffix(file.Path, ".jsonl"):
				sibling, label = file.Path+".zst", "restored plain transcript"
			}
			if sibling != "" {
				if _, found := fp.Writer.DB.GetCwdByAgentPath(ctx, fp.Writer.EffectiveSourcePath(sibling), string(agent)); found {
					reason = label
				}
			}
		}
		return Result{ForceReplace: metaTitleChanged, FullParseReason: reason}, false
	}
	if inc.FileSize <= 0 {
		return Result{ForceReplace: metaTitleChanged, FullParseReason: "no stored offset"}, false
	}

	if agent == parser.AgentClaude {
		maxOrdinal := fp.Writer.DB.MaxOrdinal(ctx, inc.ID)
		if maxOrdinal >= inc.NextOrdinal {
			return Result{ForceReplace: true, OrdinalDrift: true, FullParseReason: "stored ordinals drifted"}, false
		}
	}
	if metaTitleChanged {
		return Result{ForceReplace: true, FullParseReason: "subagent title changed"}, false
	}

	// A session archived before the cwd allow-list was configured
	// must not keep growing through the append path, which bypasses
	// the PrepareSessionWrite veto. Fall back to the full parse path
	// so the same veto applies; it also re-derives the cwd from the
	// whole file, which covers a stored cwd that predates cwd capture.
	if !fp.Writer.CwdFilter.Allows(inc.Cwd) {
		return Result{FullParseReason: "cwd filter"}, false
	}

	// Existing rows from an older parser (or preserved after a truncated
	// rewrite) cannot safely append from the stored offset. Force a full
	// replacing parse so the rewrite replaces stale rows rather than appending
	// on top of them.
	if fp.Writer.DB.GetSessionDataVersion(ctx, inc.ID) <
		db.CurrentDataVersion() {
		return Result{ForceReplace: true, FullParseReason: "parser upgrade"}, false
	}

	// A stored truncated full parse recorded the raw file size including its
	// unfinished final line. Appending from that offset would start mid-line
	// and skip the completed record, so force a full replacing parse.
	if inc.IsTruncated {
		return Result{ForceReplace: true, FullParseReason: "stored session truncated"}, false
	}

	currentSize := info.Size()

	// A prior sync that stored no message rows has no safe append
	// boundary. Rewritten files can grow in place and keep the same
	// identity, which makes a full-file replacement look like an
	// append from the old file_size offset.
	if inc.MsgCount == 0 {
		return Result{FullParseReason: "no stored messages"}, false
	}

	// If the file was replaced (different inode/device), fall
	// back to a full parse so we don't append on top of stale
	// state. Only check when both sides have a known identity
	// (non-zero); zeros mean the data is missing or the
	// filesystem does not expose a stable identity.
	if fp.Writer.PathRewriter == nil && inc.FileInode != 0 && inc.FileDevice != 0 {
		curInode, curDevice := filestat.Identity(file.Path, info)
		if curInode != 0 && curDevice != 0 &&
			(curInode != inc.FileInode ||
				curDevice != inc.FileDevice) {
			return Result{ForceReplace: true, FullParseReason: "file replaced"}, false
		}
	}
	if currentSize < inc.FileSize {
		return Result{ForceReplace: true, FullParseReason: "file truncated"}, false
	}
	if currentSize == inc.FileSize {
		if sessionwrite.IsCodexFormatAgent(agent) {
			// A Codex-format rollout with no new transcript bytes can still
			// reach the fingerprint path. Codex's composite mtime may also
			// change when session_index.jsonl does. Let the later database
			// freshness checks decide whether to skip or full-parse.
			return Result{FullParseReason: "mtime changed, size unchanged"}, false
		}
		// Equal times mean an earlier gate declined this row on purpose: an
		// explicit refresh, or stored metadata that needs repair.
		if !file.ForceParse && !file.ForceFullParse && inc.FileMtime != info.ModTime().UnixNano() &&
			inc.Project != "" && !parser.NeedsProjectReparse(inc.Project) &&
			fp.sourceOnlyTouched(ctx, file.Path, info, inc.ID, currentHash) {
			return Result{Skip: true, contentVerified: true}, true
		}
		return Result{ForceReplace: true, FullParseReason: "rewritten in place"}, false
	}

	// An accepted checkpoint already verified the tail at the stored
	// offset. Without one (including the first growth after a full parse),
	// split the usual bootstrap hash at that offset. A longer rewrite can
	// leave just a newline there, which the append parser would skip.
	if (agent == parser.AgentClaude || sessionwrite.IsCodexFormatAgent(agent)) && checkpoint == nil {
		storedHash, ok := fp.Writer.DB.GetSessionFileHash(ctx, inc.ID)
		if !ok || storedHash == "" {
			return Result{ForceReplace: true, FullParseReason: "missing source hash"}, false
		}
		state, prefixHash, err := CodexResumeHashFn(file.Path, 0, inc.FileSize, nil)
		if err != nil {
			return Result{ForceReplace: true, FullParseReason: "cannot verify stored prefix"}, false
		}
		if prefixHash != storedHash {
			return Result{ForceReplace: true, FullParseReason: "rewritten in place"}, false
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
		incMtime = fp.Writer.CodexMetadata().EffectiveMtime(file.Path, incMtime)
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
	lease, leaseErr := fp.Writer.RetentionBudget().Acquire(
		ctx, retentionBytes,
	)
	if leaseErr != nil {
		return Result{Err: leaseErr}, true
	}
	if agent == parser.AgentClaude {
		lease, _, leaseErr = fp.reserveClaudeSidecars(
			ctx, lease, file.Path, inc.FileSize, readEnd, retentionBytes, sidecarSizes,
		)
		if leaseErr != nil {
			return Result{Err: leaseErr}, true
		}
	}

	parsed, err := parseFn(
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
			return Result{ForceReplace: true, FullParseReason: parser.FullParseReason(err)}, false
		}
		if errors.Is(err, parser.ErrIncrementalPrefixNotReserved) {
			return Result{}, false
		}
		log.Printf("incremental %s %s: %v (full parse)", agent, file.Path, err)
		return Result{FullParseReason: "incremental read error"}, false
	}
	newMsgs := parsed.msgs
	lateHookMsgs := parsed.lateHookMsgs
	prLinks := parsed.prLinks
	webSearchCounts := parsed.webSearchCounts
	links := parsed.links
	toolCallUpdates := parsed.toolCallUpdates
	messageUsageUpdates := parsed.messageUsageUpdates
	endedAt := parsed.endedAt
	consumed := parsed.consumed
	sessionTotal := parsed.sessionTotal
	terminationStatus := parsed.terminationStatus
	cursor := parsed.cursor

	if agent == parser.AgentClaude && (len(webSearchCounts) > 0 || hasUnbilledClaudeResponseIDs(newMsgs)) {
		wsUpdates, wsOK, wsErr := fp.resolveClaudeWebSearchUpdates(ctx, inc.ID, newMsgs, webSearchCounts)
		if wsErr != nil {
			lease.Release()
			return Result{Err: wsErr}, true
		}
		if !wsOK {
			lease.Release()
			return Result{ForceReplace: true, FullParseReason: "web search count"}, false
		}
		messageUsageUpdates = append(messageUsageUpdates, wsUpdates...)
	}

	// Only fall back for an out-of-order ordinary message when SQLite actually
	// holds a stored attachment (hook or queued command) timestamped after it;
	// ordinary messages without a later attachment keep file/DAG order without
	// reordering.
	if agent == parser.AgentClaude && !parsed.storedTailTimestamp.IsZero() && len(newMsgs) > 0 {
		var minOrdTS time.Time
		for _, m := range newMsgs {
			if parser.IsClaudeHookSubtype(m.SourceSubtype) || m.Timestamp.IsZero() {
				continue
			}
			if minOrdTS.IsZero() || m.Timestamp.Before(minOrdTS) {
				minOrdTS = m.Timestamp
			}
		}
		if !minOrdTS.IsZero() && minOrdTS.Before(parsed.storedTailTimestamp) {
			hasLaterAttachment, aerr := fp.Writer.DB.HasStoredClaudeAttachmentAfter(ctx, inc.ID, minOrdTS)
			if aerr != nil {
				lease.Release()
				return Result{Err: aerr}, true
			}
			if hasLaterAttachment {
				lease.Release()
				return Result{ForceReplace: true, FullParseReason: "out-of-order message"}, false
			}
		}
	}

	// In DAG-parsed Claude sessions, hook attachments follow their parentUuid
	// into branches and are dropped if parented to a discarded retry. Verify
	// that every hook carrying a parentUuid attaches to an active message in
	// this batch or in SQLite; otherwise fall back to a full parse.
	if agent == parser.AgentClaude && (inc.ClaudeLinearParse == nil || !*inc.ClaudeLinearParse) {
		activeNewUUIDs := make(map[string]struct{}, len(newMsgs))
		for _, m := range newMsgs {
			if m.SourceUUID != "" && !parser.IsClaudeHookSubtype(m.SourceSubtype) {
				activeNewUUIDs[m.SourceUUID] = struct{}{}
			}
		}
		verifyHookParents := func(msgs []parser.ParsedMessage) (bool, error) {
			for _, m := range msgs {
				if !parser.IsClaudeHookSubtype(m.SourceSubtype) || m.SourceParentUUID == "" {
					continue
				}
				if _, ok := activeNewUUIDs[m.SourceParentUUID]; ok {
					continue
				}
				active, err := fp.Writer.DB.HasActiveSourceUUID(ctx, inc.ID, m.SourceParentUUID)
				if err != nil {
					return false, err
				}
				if !active {
					return false, nil
				}
			}
			return true, nil
		}
		okLate, err := verifyHookParents(lateHookMsgs)
		if err != nil {
			lease.Release()
			return Result{Err: err}, true
		}
		okTail, err := verifyHookParents(newMsgs)
		if err != nil {
			lease.Release()
			return Result{Err: err}, true
		}
		if !okLate || !okTail {
			lease.Release()
			return Result{ForceReplace: true, FullParseReason: "late hook record"}, false
		}
	}

	var lateHookSpliceFrom *int
	if agent == parser.AgentClaude && len(lateHookMsgs) > 0 {
		hookTimes := make([]time.Time, len(lateHookMsgs))
		for i, h := range lateHookMsgs {
			hookTimes[i] = h.Timestamp
		}
		plan, spliceOK, spliceErr := fp.Writer.DB.PlanClaudeLateHookSplice(
			ctx, inc.ID, inc.NextOrdinal, hookTimes, maxLateHookSpliceRows,
		)
		if spliceErr != nil {
			lease.Release()
			return Result{Err: spliceErr}, true
		}
		if !spliceOK {
			lease.Release()
			return Result{ForceReplace: true, FullParseReason: "late hook record"}, false
		}
		if plan.SpliceFrom < inc.NextOrdinal {
			for _, u := range messageUsageUpdates {
				if u.Ordinal >= plan.SpliceFrom {
					lease.Release()
					return Result{ForceReplace: true, FullParseReason: "late hook record"}, false
				}
			}
			for i := range lateHookMsgs {
				lateHookMsgs[i].Ordinal = plan.HookOrdinals[i]
			}
			spliceOrd := plan.SpliceFrom
			lateHookSpliceFrom = &spliceOrd
		} else {
			// No stored row actually sorts after the hooks; treat as a plain append.
			combined := make([]parser.ParsedMessage, 0, len(lateHookMsgs)+len(newMsgs))
			combined = append(combined, lateHookMsgs...)
			combined = append(combined, newMsgs...)
			for k := range combined {
				combined[k].Ordinal = inc.NextOrdinal + k
			}
			newMsgs = combined
			lateHookMsgs = nil
		}
	}

	if sessionwrite.IsCodexFormatAgent(agent) {
		sessionwrite.PrepareCodexResultIdentities(newMsgs, toolCallUpdates)
	}
	if len(toolCallUpdates) > 0 {
		positions := make([]db.ToolCallPosition, len(toolCallUpdates))
		for i, update := range toolCallUpdates {
			positions[i] = db.ToolCallPosition{MessageOrdinal: update.MessageOrdinal, CallIndex: update.CallIndex}
		}
		missing, err := fp.Writer.DB.HasMissingToolResultMetadata(ctx, inc.ID, positions)
		if err != nil {
			lease.Release()
			return Result{Err: err}, true
		}
		if missing {
			lease.Release()
			return Result{ForceReplace: true, FullParseReason: "missing tool result metadata"}, false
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
				incMtime = fp.Writer.CodexMetadata().EffectiveMtime(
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
		if state, hash, hashErr := CodexResumeHashFn(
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
	} else if sessionwrite.IsCodexFormatAgent(agent) {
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
	if resumeOK && fp.Writer.PathRewriter == nil &&
		(agent == parser.AgentClaude || checkpoint != nil && len(cursor) > 0) {
		if agent == parser.AgentClaude {
			cursor = []byte{}
		}
		cpNextOrdinal := inc.NextOrdinal
		if len(lateHookMsgs) > 0 {
			cpNextOrdinal = sessionwrite.NextParsedOrdinal(inc.NextOrdinal+len(lateHookMsgs), newMsgs)
		} else if len(newMsgs) > 0 {
			cpNextOrdinal = sessionwrite.NextParsedOrdinal(inc.NextOrdinal, newMsgs)
		}
		anchorDigest, anchorErr := CodexCheckpointAnchorDigest(
			file.Path, newOffset,
		)
		if anchorErr != nil {
			log.Printf(
				"building codex checkpoint %s: %v", file.Path, anchorErr,
			)
		} else {
			inode, device := filestat.Identity(file.Path, info)
			changeTime, _ := filestat.ChangeTime(file.Path, info)
			built, blobs := BuildCodexCheckpoint(
				inc.ID,
				string(agent),
				fp.Writer.EffectiveSourcePath(file.Path),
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
	for _, m := range newMsgs {
		msgHasCtx, msgHasOut := m.TokenPresence()
		// Accumulate from per-message values already bounded to the
		// per-message clamp the central pass applies to the stored rows, so
		// a corrupt new message cannot inflate the session aggregates past
		// what the persisted rows justify (parity with the full path, which
		// re-derives message-derived totals from the clamped rows).
		if msgHasOut {
			totalOut += sessionwrite.ClampedTokens(m.OutputTokens)
			hasTotalOut = true
		}
		if ctx := sessionwrite.ClampedTokens(m.ContextTokens); msgHasCtx &&
			(!hasPeakCtx || ctx > peakCtx) {
			peakCtx = ctx
			hasPeakCtx = true
		}
	}
	for _, usageUpdate := range messageUsageUpdates {
		if usageUpdate.ReplaceExistingUsage {
			continue
		}
		if usageUpdate.HasOutputTokens {
			totalOut += sessionwrite.ClampedTokens(usageUpdate.OutputTokens)
			hasTotalOut = true
		}
		if ctx := sessionwrite.ClampedTokens(usageUpdate.ContextTokens); usageUpdate.HasContextTokens && (!hasPeakCtx || ctx > peakCtx) {
			peakCtx = ctx
			hasPeakCtx = true
		}
	}

	if len(newMsgs) == 0 && len(lateHookMsgs) == 0 {
		// No new messages, but advance the offset past
		// non-message lines (progress events, metadata)
		// so they aren't re-read on every sync. Carry
		// endedAt forward so session bounds stay current
		// with non-message timestamps (e.g. progress).
		if consumed > 0 {
			return Result{
				SourceBytes: sourceBytes,
				Incremental: &sessionwrite.IncrementalUpdate{
					Agent:                agent,
					SessionID:            inc.ID,
					Project:              inc.Project,
					SourceProject:        inc.SourceProject,
					Machine:              inc.Machine,
					Cwd:                  inc.Cwd,
					RecordedGitRemote:    inc.RecordedGitRemote,
					PRLinks:              prLinks,
					Links:                links,
					ToolCallUpdates:      toolCallUpdates,
					MessageUsageUpdates:  messageUsageUpdates,
					SessionTotal:         sessionTotal,
					Checkpoint:           nextCheckpoint,
					CheckpointBlobs:      nextCheckpointBlobs,
					EndedAt:              endedAt,
					TerminationStatus:    terminationStatus,
					MsgCount:             inc.MsgCount,
					UserMsgCount:         inc.UserMsgCount,
					FileSize:             newOffset,
					FileMtime:            incMtime,
					FileHash:             incHash,
					NextOrdinal:          inc.NextOrdinal,
					LastEntryUUID:        inc.LastEntryUUID,
					TotalOutputTokens:    totalOut,
					PeakContextTokens:    peakCtx,
					HasTotalOutputTokens: hasTotalOut,
					HasPeakContextTokens: hasPeakCtx,
				},
				RetentionLease: lease,
			}, true
		}
		// A larger source with no complete record consumed is an unfinished
		// append, not evidence that this fingerprint is fully processed. Keep
		// the persisted cursor unchanged and suppress the mtime skip entry so a
		// completed record is retried even when the writer restores the same
		// filesystem timestamp.
		lease.Release()
		return Result{Skip: true, NoCacheSkip: true}, true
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
	if agent == parser.AgentClaude && len(newMsgs) > 0 {
		first := newMsgs[0]
		if first.Role == parser.RoleAssistant &&
			first.ClaudeMessageID != "" &&
			fp.Writer.DB.LastClaudeMessageID(ctx, inc.ID) ==
				first.ClaudeMessageID {
			if len(lateHookMsgs) > 0 {
				lease.Release()
				return Result{ForceReplace: true, FullParseReason: "split reply"}, false
			}
			// Only this work scans backward and reparses the run, so a plain
			// append never reserves the window.
			lease, leaseErr = fp.reserveClaudeSplitScan(lease, inc.FileSize)
			if leaseErr != nil {
				return Result{ForceReplace: true, FullParseReason: "split reply"}, false
			}
			runStart, verdict := claude.ClaudeSplitRunStart(
				file.Path, inc.FileSize, first.ClaudeMessageID,
			)
			var update *sessionwrite.IncrementalUpdate
			if verdict == claude.ClaudeSplitFound {
				var err error
				update, err = fp.tryClaudeSplitSuffixUpdate(
					ctx, file, inc, first.ClaudeMessageID, runStart,
					newOffset, incMtime, incHash, parseFn,
				)
				if err != nil {
					lease.Release()
					return Result{Err: err}, true
				}
				sourceBytes = newOffset - runStart
			}
			switch {
			case update != nil:
				if nextCheckpoint != nil {
					nextCheckpoint.NextOrdinal = update.NextOrdinal
				}
				update.Checkpoint = nextCheckpoint
				update.CheckpointBlobs = nextCheckpointBlobs
				log.Printf(
					"incremental %s %s: appended chunk shares"+
						" message.id with stored tail, "+
						"re-parsed the open run only",
					agent, file.Path,
				)
				return Result{
					SourceBytes:    sourceBytes,
					Incremental:    update,
					RetentionLease: lease,
				}, true
			case verdict != claude.ClaudeSplitNone:
				lease.Release()
				return Result{ForceReplace: true, FullParseReason: "split reply"}, false
			}
		}
	}

	// Reparse when the first title arrives; usage-only archives discard previews.
	if !fp.Writer.DB.ArchiveContent().UsageOnly() &&
		(agent == parser.AgentClaude || sessionwrite.IsCodexFormatAgent(agent)) && inc.FirstMessage == "" &&
		sessionwrite.ChunkHasRealUserPrompt(agent, newMsgs) {
		lease.Release()
		return Result{FullParseReason: "first real prompt after empty preview"}, false
	}

	newUserCount := sessionwrite.CountUserMsgs(newMsgs)
	nextOrdinal := sessionwrite.NextParsedOrdinal(inc.NextOrdinal, newMsgs)
	if len(lateHookMsgs) > 0 {
		nextOrdinal = sessionwrite.NextParsedOrdinal(inc.NextOrdinal+len(lateHookMsgs), newMsgs)
	}
	lastEntryUUID := sessionwrite.LastParsedSourceUUID(inc.LastEntryUUID, newMsgs)

	log.Printf(
		"incremental %s %s: %d new message(s) "+
			"from offset %d",
		agent, inc.ID, len(newMsgs)+len(lateHookMsgs), inc.FileSize,
	)

	return Result{
		SourceBytes: sourceBytes,
		Incremental: &sessionwrite.IncrementalUpdate{
			Agent:                agent,
			SessionID:            inc.ID,
			Project:              inc.Project,
			SourceProject:        inc.SourceProject,
			Machine:              inc.Machine,
			Cwd:                  inc.Cwd,
			RecordedGitRemote:    inc.RecordedGitRemote,
			Msgs:                 newMsgs,
			LateHookMsgs:         lateHookMsgs,
			LateHookSpliceFrom:   lateHookSpliceFrom,
			PRLinks:              prLinks,
			Links:                links,
			ToolCallUpdates:      toolCallUpdates,
			MessageUsageUpdates:  messageUsageUpdates,
			SessionTotal:         sessionTotal,
			Checkpoint:           nextCheckpoint,
			CheckpointBlobs:      nextCheckpointBlobs,
			EndedAt:              endedAt,
			TerminationStatus:    terminationStatus,
			MsgCount:             inc.MsgCount + len(newMsgs) + len(lateHookMsgs),
			UserMsgCount:         inc.UserMsgCount + newUserCount,
			FileSize:             newOffset,
			FileMtime:            incMtime,
			FileHash:             incHash,
			NextOrdinal:          nextOrdinal,
			LastEntryUUID:        lastEntryUUID,
			TotalOutputTokens:    totalOut,
			PeakContextTokens:    peakCtx,
			HasTotalOutputTokens: hasTotalOut,
			HasPeakContextTokens: hasPeakCtx,
		},
		RetentionLease: lease,
	}, true
}

// hasUnbilledClaudeResponseIDs reports whether newMsgs includes any assistant
// row carrying a claude_message_id whose token usage does not yet have a
// nonzero web_search_requests count. Such a row could continue an earlier
// stored response that already billed WebSearch calls.
func hasUnbilledClaudeResponseIDs(newMsgs []parser.ParsedMessage) bool {
	for i := range newMsgs {
		if newMsgs[i].ClaudeMessageID != "" &&
			len(newMsgs[i].TokenUsage) > 0 &&
			claude.UsageWebSearchRequests(string(newMsgs[i].TokenUsage)) == 0 {
			return true
		}
	}
	return false
}

// resolveClaudeWebSearchUpdates applies billed WebSearch searchCount values
// from an incremental append to the affected Claude response rows without a
// full parse whenever every WebSearch tool call in each affected response is
// present in webSearchCounts and no stored row in that response already carries
// a nonzero web_search_requests counter. It returns ok=false to fall back to a
// full parse when an affected response spans earlier searches or lacks stored
// tool-call metadata (such as usage-only archives).
func (fp *Processor) resolveClaudeWebSearchUpdates(
	ctx context.Context,
	sessionID string,
	newMsgs []parser.ParsedMessage,
	webSearchCounts map[string]int,
) ([]parser.ParsedMessageTokenUsageUpdate, bool, error) {
	type responseTarget struct {
		claudeMessageID string
		storedOrdinal   int // >= 0 only when claudeMessageID == "" and target is stored
		newMsgIdx       int // >= 0 only when claudeMessageID == "" and target is in newMsgs
	}
	newCallTarget := make(map[string]responseTarget)
	for i := range newMsgs {
		for _, tc := range newMsgs[i].ToolCalls {
			if tc.ToolName != "WebSearch" || tc.ToolUseID == "" {
				continue
			}
			if newMsgs[i].ClaudeMessageID != "" {
				newCallTarget[tc.ToolUseID] = responseTarget{
					claudeMessageID: newMsgs[i].ClaudeMessageID,
					storedOrdinal:   -1,
					newMsgIdx:       -1,
				}
			} else {
				newCallTarget[tc.ToolUseID] = responseTarget{
					storedOrdinal: -1,
					newMsgIdx:     i,
				}
			}
		}
	}

	targets := make(map[responseTarget]struct{})
	hintOrdinalByMsgID := make(map[string]int)
	usageOnly := fp.Writer.DB.ArchiveContent().UsageOnly()
	for toolUseID := range webSearchCounts {
		if t, ok := newCallTarget[toolUseID]; ok {
			targets[t] = struct{}{}
			continue
		}
		if usageOnly {
			return nil, false, nil
		}
		toolName, _, ord, msgID, found, err := fp.Writer.DB.LookupClaudeToolCallByUseID(ctx, sessionID, toolUseID)
		if err != nil {
			return nil, false, err
		}
		if !found {
			return nil, false, nil
		}
		if toolName != "WebSearch" {
			continue
		}
		if msgID != "" {
			targets[responseTarget{claudeMessageID: msgID, storedOrdinal: -1, newMsgIdx: -1}] = struct{}{}
			if _, exists := hintOrdinalByMsgID[msgID]; !exists {
				hintOrdinalByMsgID[msgID] = ord
			}
		} else {
			targets[responseTarget{storedOrdinal: ord, newMsgIdx: -1}] = struct{}{}
		}
	}

	for i := range newMsgs {
		if newMsgs[i].ClaudeMessageID == "" || len(newMsgs[i].TokenUsage) == 0 {
			continue
		}
		if claude.UsageWebSearchRequests(string(newMsgs[i].TokenUsage)) > 0 {
			continue
		}
		t := responseTarget{
			claudeMessageID: newMsgs[i].ClaudeMessageID,
			storedOrdinal:   -1,
			newMsgIdx:       -1,
		}
		if _, already := targets[t]; already {
			continue
		}
		stored, err := fp.Writer.DB.LookupClaudeResponseWebSearchState(ctx, sessionID, t.claudeMessageID, -1)
		if err != nil {
			return nil, false, err
		}
		if usageOnly && len(stored.Messages) > 0 {
			return nil, false, nil
		}
		if len(stored.WebSearchIDs) > 0 {
			return nil, false, nil
		}
		for _, row := range stored.Messages {
			if claude.UsageWebSearchRequests(row.TokenUsage) > 0 {
				return nil, false, nil
			}
		}
	}

	var updates []parser.ParsedMessageTokenUsageUpdate
	for target := range targets {
		var stored db.ClaudeWebSearchResponseState
		if target.claudeMessageID != "" || target.storedOrdinal >= 0 {
			lookupOrd := target.storedOrdinal
			if target.claudeMessageID != "" {
				if hint, ok := hintOrdinalByMsgID[target.claudeMessageID]; ok {
					lookupOrd = hint
				}
			}
			var err error
			stored, err = fp.Writer.DB.LookupClaudeResponseWebSearchState(
				ctx, sessionID, target.claudeMessageID, lookupOrd,
			)
			if err != nil {
				return nil, false, err
			}
			if usageOnly && len(stored.Messages) > 0 {
				return nil, false, nil
			}
		}
		for _, row := range stored.Messages {
			if claude.UsageWebSearchRequests(row.TokenUsage) > 0 {
				return nil, false, nil
			}
		}
		seenIDs := make(map[string]struct{})
		total := 0
		for _, id := range stored.WebSearchIDs {
			c, ok := webSearchCounts[id]
			if !ok {
				// Another WebSearch call in this same response already exists in
				// SQLite and is not in this append; fall back to full parse so
				// the response total sums all searches across both syncs.
				return nil, false, nil
			}
			if _, dup := seenIDs[id]; !dup {
				seenIDs[id] = struct{}{}
				total += c
			}
		}
		for i := range newMsgs {
			match := false
			if target.claudeMessageID != "" {
				match = newMsgs[i].ClaudeMessageID == target.claudeMessageID
			} else if target.newMsgIdx == i {
				match = true
			}
			if !match {
				continue
			}
			for _, tc := range newMsgs[i].ToolCalls {
				if tc.ToolName != "WebSearch" || tc.ToolUseID == "" {
					continue
				}
				if _, dup := seenIDs[tc.ToolUseID]; !dup {
					seenIDs[tc.ToolUseID] = struct{}{}
					total += webSearchCounts[tc.ToolUseID]
				}
			}
		}
		if total <= 0 {
			continue
		}
		for i := range newMsgs {
			match := false
			if target.claudeMessageID != "" {
				match = newMsgs[i].ClaudeMessageID == target.claudeMessageID
			} else if target.newMsgIdx == i {
				match = true
			}
			if !match || len(newMsgs[i].TokenUsage) == 0 {
				continue
			}
			if claude.UsageWebSearchRequests(string(newMsgs[i].TokenUsage)) > 0 {
				continue
			}
			if updated, ok := claude.SetUsageWebSearchRequests(string(newMsgs[i].TokenUsage), total); ok {
				newMsgs[i].TokenUsage = jsontext.Value(updated)
			}
		}
		for _, row := range stored.Messages {
			if row.TokenUsage == "" {
				continue
			}
			updated, ok := claude.SetUsageWebSearchRequests(row.TokenUsage, total)
			if !ok {
				continue
			}
			updates = append(updates, parser.ParsedMessageTokenUsageUpdate{
				Ordinal:              row.Ordinal,
				TokenUsage:           jsontext.Value(updated),
				ReplaceExistingUsage: true,
			})
		}
	}
	return updates, true, nil
}

// tryClaudeSplitSuffixUpdate re-parses the same-message.id assistant run
// that starts at runStart and straddles inc.FileSize, at the ordinal the
// stored partial run already occupies, and returns a delta that replaces
// the stored rows from that ordinal onward. A nil update means the
// re-parse cannot be trusted to match a full parse, leaving the caller
// its whole-transcript fallback.
func (fp *Processor) tryClaudeSplitSuffixUpdate(
	ctx context.Context,
	file parser.DiscoveredFile,
	inc *db.IncrementalInfo,
	messageID string,
	runStart int64,
	newOffset int64,
	incMtime int64,
	incHash string,
	parseFn incrementalParseFunc,
) (*sessionwrite.IncrementalUpdate, error) {
	// The ranged write recounts the session from stored rows. Usage-only
	// storage drops most user rows while message counts still follow the
	// source transcript, so those archives keep the full parse.
	if fp.Writer.DB.ArchiveContent().UsageOnly() {
		return nil, nil
	}
	runOrdinal, ok := fp.Writer.DB.LastClaudeAssistantOrdinal(ctx, inc.ID)
	if !ok {
		return nil, nil
	}
	// Timestamp ordering can place a hook after this assistant even
	// when its source bytes precede the run. Replacing the stored suffix
	// would then delete a row the re-parse cannot reread. Only trailing
	// hooks require a full parse; ordinary rows keep the bounded path.
	if inc.NextOrdinal > runOrdinal+1 {
		var hasHook bool
		err := fp.Writer.DB.Reader().QueryRow(ctx, `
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
	parsed, err := parseFn(file.Path, &scanInc)
	if err != nil {
		// Re-parsing from the run's start can be declined by the same
		// fallbacks the window parse has: a queued command sorting ahead
		// of the run head, a rename or ai-title append, or a fork verdict
		// the run boundary makes unresolvable. Those mean "use the
		// whole-transcript path". Anything else is a real read or
		// database failure and propagates.
		if parser.IsIncrementalFullParseFallback(err) ||
			errors.Is(err, claude.ErrDAGDetected) {
			return nil, nil
		}
		return nil, err
	}
	suffix := parsed.msgs
	// The re-parse must reproduce the stored commit boundary exactly and
	// place the merged run on its existing ordinal. Anything else means
	// the scan picked a boundary the parser disagrees with. Updates to
	// rows below the run would change aggregates the ranged write does
	// not recount, and a first real prompt must re-derive first_message
	// through the full path, as the append path requires.
	if runStart+parsed.consumed != newOffset || len(suffix) == 0 ||
		suffix[0].Ordinal != runOrdinal ||
		suffix[0].ClaudeMessageID != messageID ||
		len(parsed.toolCallUpdates) > 0 || len(parsed.messageUsageUpdates) > 0 ||
		len(parsed.lateHookMsgs) > 0 || len(parsed.webSearchCounts) > 0 {
		return nil, nil
	}
	if inc.FirstMessage == "" && sessionwrite.ChunkHasRealUserPrompt(file.Agent, suffix) {
		return nil, nil
	}
	return &sessionwrite.IncrementalUpdate{
		Agent:              file.Agent,
		SessionID:          inc.ID,
		Project:            inc.Project,
		SourceProject:      inc.SourceProject,
		Machine:            inc.Machine,
		Cwd:                inc.Cwd,
		RecordedGitRemote:  inc.RecordedGitRemote,
		Msgs:               suffix,
		PRLinks:            parsed.prLinks,
		Links:              parsed.links,
		SessionTotal:       parsed.sessionTotal,
		EndedAt:            parsed.endedAt,
		TerminationStatus:  parsed.terminationStatus,
		FileSize:           newOffset,
		FileMtime:          incMtime,
		FileHash:           incHash,
		NextOrdinal:        sessionwrite.NextParsedOrdinal(runOrdinal, suffix),
		LastEntryUUID:      sessionwrite.LastParsedSourceUUID(inc.LastEntryUUID, suffix),
		SuffixReplace:      true,
		ReplaceFromOrdinal: runOrdinal,
	}, nil
}
