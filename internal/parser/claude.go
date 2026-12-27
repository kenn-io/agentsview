// ABOUTME: Parses Claude Code JSONL session files into structured session data.
// ABOUTME: Detects DAG forks in uuid/parentUuid trees and splits large-gap forks into separate sessions.
package parser

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"encoding/xml"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/tidwall/gjson"
	"go.kenn.io/agentsview/internal/pricing"
	"go.kenn.io/agentsview/internal/stringutil"
)

// xmlCmdArgsRe and the args branch of xmlCmdStripRe accept any text,
// including "<" and newlines: Claude Code writes command arguments
// unescaped (`/explain host.<zone>`). The match runs to the first
// closing tag.
var (
	xmlTaskIDRe               = regexp.MustCompile(`<task-id>([^<]+)</task-id>`)
	xmlToolUseRe              = regexp.MustCompile(`<tool-use-id>([^<]+)</tool-use-id>`)
	xmlCmdNameRe              = regexp.MustCompile(`<command-name>([^<]+)</command-name>`)
	xmlCmdMsgRe               = regexp.MustCompile(`<command-message>([^<]+)</command-message>`)
	xmlCmdArgsRe              = regexp.MustCompile(`(?s)<command-args>(.*?)</command-args>`)
	xmlCmdStripRe             = regexp.MustCompile(`<command-(?:name|message)>[^<]*</command-(?:name|message)>|(?s:<command-args>.*?</command-args>)`)
	persistedToolResultPathRe = regexp.MustCompile(`(?m)Full output saved to:\s*(.+)$`)
)

// persistedOutputUnresolvedKey marks a tool_result block, within the line
// resolveClaudePersistedToolResultsContext rewrites, whose persistedOutputPath
// side file genuinely failed to resolve. parseToolResult reads it to set
// ParsedToolResult.PersistedOutputUnresolved and it never reaches ContentRaw,
// since it sits beside "content" on the block, not inside it.
const persistedOutputUnresolvedKey = "_persistedOutputUnresolved"

// persistedOutputIndexKeyPrefix starts the key that marks a tool_result block,
// within the line resolveClaudePersistedToolResultsContext rewrites, whose
// saved output was read. claudeSavedOutputs completes the key.
const persistedOutputIndexKeyPrefix = "_persistedOutputIndex_"

const (
	initialScanBufSize         = 64 * 1024        // 64KB
	maxLineSize                = 64 * 1024 * 1024 // 64MB
	maxPersistedToolResultSize = 16 * 1024 * 1024 // 16MB
	forkThreshold              = 3
)

// dagEntry holds metadata for a single JSONL entry participating
// in the uuid/parentUuid DAG.
type dagEntry struct {
	uuid       string
	parentUuid string
	entryType  string // "user" or "assistant"
	cwd        string
	lineIndex  int
	line       string
	timestamp  time.Time
	// outputs holds the saved tool outputs that blocks of line name by index.
	outputs *claudeSavedOutputs
	// hidden marks copied ancestry a marked fork keeps only as branch
	// history, whatever the row's own type or origin.
	hidden  bool
	rewound bool
}

// firstOwnCwd returns the working directory of the first row that is not
// hidden ancestry.
func firstOwnCwd(entries []dagEntry) string {
	for _, e := range entries {
		if !e.hidden {
			return e.cwd
		}
	}
	return ""
}

// claudeAttachment carries one Claude Code attachment that the parser
// splices into the message stream by timestamp. Two payloads share the
// carrier: a queued_command prompt, which the user typed while a tool
// call was still running, and a hook_success payload, which a hook
// wrote after it ran. Claude Code also uses the queued_command shape
// for task notifications and for messages another session sent, which
// queuedCommandMessage classifies as system rows.
//
// These records have no uuid/parentUuid in the common case, so we
// collect them out of band and splice them into the message stream by
// timestamp after DAG processing completes.
type claudeAttachment struct {
	rewound      bool
	images       promptImages
	prompt       string
	promptSource string
	timestamp    time.Time
	// hook holds the decoded hook_success payload. It is nil for every
	// other attachment kind.
	hook *claudeHookSuccess
	// sourceUUID, sourceParentUUID and isSidechain carry the record's
	// own top-level identity when the transcript provides one. They are
	// never synthesized.
	sourceUUID       string
	sourceParentUUID string
	isSidechain      bool
}

// claudeParseWithExclusions parses a Claude Code JSONL session file
// and also returns session IDs intentionally excluded from the
// archive, such as content-free /usage probes. Sync uses those IDs
// during full resync so orphan preservation does not restore rows the
// current parser deliberately dropped. This is the zero-option parse body
// used by Claude discovered-session parsing and the Cowork/Qoder parsers;
// upload parsing calls claudeParseFile with its upload option.
func claudeParseWithExclusions(
	ctx context.Context, path, project, machine string,
) ([]ParseResult, []string, error) {
	return claudeParseFile(ctx, path, project, machine, claudeParseOptions{})
}

func claudeParseFile(
	ctx context.Context, path, project, machine string, opts claudeParseOptions,
) ([]ParseResult, []string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, nil, err
	}

	sessionID := strings.TrimSuffix(filepath.Base(path), ".jsonl")

	// Background-fork lineage: when the transcript marks its copied
	// prefix (forkedFrom), records the session it forked from, or is a
	// bg-marked fork that replays a sibling, drop the replayed prefix
	// and link the fork to its parent.
	// Whether the fork is still an exact copy of the parent is decided
	// after parsing: uuid-less fork-own records (a prompt queued at
	// handoff) can carry the fork's only message.
	var lineage *claudeLineagePlan
	recordedLineage := opts.siblingLineage || opts.recordedLineage
	if recordedLineage {
		lineage, err = claudeResolveMarkedForkLineage(ctx, path)
		if lineage == nil && err == nil && opts.siblingLineage {
			lineage, err = claudeResolveSiblingLineage(ctx, path)
		}
		if err != nil {
			return nil, nil, err
		}
	}

	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()

	// First pass: collect all valid lines with metadata.
	var rewinds claudeRewinds
	attachmentParents := make(map[string]string)
	var launcherSessionID string
	var lineageRecords [][]byte
	var (
		entries          = make([]dagEntry, 0)
		savedOutputs     = newClaudeSavedOutputs()
		attachments      []claudeAttachment
		hasAnyUUID       bool
		allHaveUUID      bool
		parentSessionID  string
		sourceSessionID  string
		sourceVersion    string
		cwd              string
		gitBranch        string
		displayName      string
		renameSeen       bool
		costState        *ParsedSessionTotal
		compatibleName   string
		compatibleAI     string
		compatibleCustom string
		agentLabel       string
		entrypoint       string
		sessionKind      string
		prLinks          prLinkCollector
		foundParentSID   bool
		uploadSessionID  string
		uploadRoot       bool
		uploadSidechain  bool
		uploadEvidence   = true
		lineIndex        int
		uuidLineOrdinal  int
		malformedLines   int
		lastLineHasData  bool
		lastLineValid    bool
		subagentMap      = map[string]string{}
		globalStart      time.Time
		globalEnd        time.Time
	)
	allHaveUUID = true
	if !opts.uploadIdentity {
		parentSessionID = claudeCompanionParentSessionID(path, sessionID)
	}
	if lineage != nil {
		parentSessionID = lineage.parentSessionID
	}

	// noteUploadEvidence records the identity an uploaded transcript's
	// message rows state. Rows a lineage plan drops still count: a pure copy
	// has no other row to name its session.
	noteUploadEvidence := func(lineBytes []byte) {
		sid := gjson.GetBytes(lineBytes, "sessionId").Str
		if sid == "" || !isValidClaudeUploadIdentity(sid) ||
			(uploadSessionID != "" && uploadSessionID != sid) {
			uploadEvidence = false
		} else if uploadSessionID == "" {
			uploadSessionID = strings.Clone(sid)
		}
		marker := gjson.GetBytes(lineBytes, "isSidechain")
		if marker.Type != gjson.True && marker.Type != gjson.False {
			uploadEvidence = false
		} else if marker.Bool() {
			uploadSidechain = true
		} else {
			uploadRoot = true
		}
	}

	lr := newLineReaderContext(ctx, f, maxLineSize)
	defer releaseLineReader(lr)
	lastLineFailed := false
	for {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		lineBytes, ok := lr.nextBytes()
		if !ok {
			break
		}
		lastLineHasData = len(bytes.TrimSpace(lineBytes)) > 0
		lastLineValid = gjson.ValidBytes(lineBytes)
		if !lastLineValid {
			malformedLines++
			lastLineFailed = true
			continue
		}
		lastLineFailed = false

		entryType := gjson.GetBytes(lineBytes, "type").Str
		// kept marks copied ancestry retained as hidden structure only: it
		// supplies no session metadata or bounds.
		kept := false

		// Drop the contiguous leading replay region of a background
		// fork before any metadata, timestamp, or attachment
		// collection: replayed records belong to the parent session.
		if lineage != nil {
			if uuid := gjson.GetBytes(lineBytes, "uuid").Str; uuid != "" {
				ordinal := uuidLineOrdinal
				uuidLineOrdinal++
				if ordinal < lineage.dropCount {
					if _, kept = lineage.keep[uuid]; !kept {
						if opts.uploadIdentity && (entryType == "user" || entryType == "assistant") {
							noteUploadEvidence(lineBytes)
						}
						continue
					}
				}
			}
		}

		rewinds.observe(lineBytes, entryType)
		if recordedLineage && entryType == "derived-from" {
			lineageRecords = append(lineageRecords, bytes.Clone(lineBytes))
		}
		if opts.compatibleTitleEvents || opts.aiTitleFallback {
			if opts.compatibleTitleEvents && compatibleName == "" {
				compatibleName = strings.Clone(strings.TrimSpace(
					gjson.GetBytes(lineBytes, "sessionName").Str,
				))
			}
			if entryType == "ai-title" {
				if value := strings.TrimSpace(
					gjson.GetBytes(lineBytes, "aiTitle").Str,
				); value != "" {
					compatibleAI = strings.Clone(value)
				}
			}
		}
		if agentLabel == "" {
			if value := gjson.GetBytes(lineBytes, "agentSetting").Str; strings.TrimSpace(value) != "" {
				agentLabel = strings.Clone(value)
			}
		}
		if entrypoint == "" {
			if value := gjson.GetBytes(lineBytes, "entrypoint").Str; strings.TrimSpace(value) != "" {
				entrypoint = strings.Clone(value)
			}
		}
		if sessionKind == "" {
			if value := gjson.GetBytes(lineBytes, "sessionKind").Str; strings.TrimSpace(value) != "" {
				sessionKind = strings.Clone(value)
			}
		}

		// Extract source version from first line that has it.
		if sourceVersion == "" {
			if v := gjson.GetBytes(lineBytes, "version").Str; v != "" {
				sourceVersion = strings.Clone(v)
			}
		}

		// Track global timestamps from all lines for session
		// bounds, including non-message events.
		if ts := extractTimestampBytes(lineBytes); !ts.IsZero() && !kept {
			if globalStart.IsZero() || ts.Before(globalStart) {
				globalStart = ts
			}
			if ts.After(globalEnd) {
				globalEnd = ts
			}
		}

		// Collect queue-operation enqueue entries for subagent mapping.
		if entryType == "queue-operation" {
			if gjson.GetBytes(lineBytes, "operation").Str == "enqueue" {
				contentStr := gjson.GetBytes(lineBytes, "content").Str
				if contentStr != "" {
					tuid := gjson.Get(contentStr, "tool_use_id").Str
					taskID := gjson.Get(contentStr, "task_id").Str
					if tuid == "" || taskID == "" {
						// Fallback: extract from XML <task-id> and <tool-use-id> tags.
						if m := xmlTaskIDRe.FindStringSubmatch(contentStr); m != nil {
							taskID = m[1]
						}
						if m := xmlToolUseRe.FindStringSubmatch(contentStr); m != nil {
							tuid = m[1]
						}
					}
					if tuid != "" && taskID != "" {
						subagentMap[strings.Clone(tuid)] = "agent-" + strings.Clone(taskID)
					}
				}
			}
			continue
		}

		// Collect agent_progress events for subagent mapping.
		// Claude Code v2.1+ emits these instead of queue-operation for Agent tool calls.
		if entryType == "progress" {
			if gjson.GetBytes(lineBytes, "data.type").Str == "agent_progress" {
				tuid := gjson.GetBytes(lineBytes, "parentToolUseID").Str
				agentID := gjson.GetBytes(lineBytes, "data.agentId").Str
				if tuid != "" && agentID != "" {
					subagentMap[strings.Clone(tuid)] = "agent-" + strings.Clone(agentID)
				}
			}
			continue
		}

		// Collect deferred attachments — a queued_command prompt the
		// user typed mid-tool-call, and a hook_success payload a hook
		// wrote. Other attachment types (e.g. task_reminder) are
		// intentionally dropped.
		if entryType == "attachment" {
			if uuid := gjson.GetBytes(lineBytes, "uuid").Str; uuid != "" {
				attachmentParents[strings.Clone(uuid)] = strings.Clone(gjson.GetBytes(lineBytes, "parentUuid").Str)
			}
			if qc, ok := extractQueuedCommand(ctx, string(lineBytes)); ok {
				qc.prompt = strings.Clone(qc.prompt)
				attachments = append(attachments, qc)
			} else if hook, ok := extractClaudeHookAttachment(
				string(lineBytes), false,
			); ok {
				attachments = append(attachments, hook)
			}
			continue
		}

		if entryType == "pr-link" {
			if link, ok := claudePRLink(lineBytes); ok {
				prLinks.add(link)
			}
			continue
		}

		// Current Claude Code records /rename as a custom-title
		// record and repeats it after later turns. It rejects empty
		// names, so an empty value is not a clear.
		if entryType == "custom-title" {
			if value := strings.TrimSpace(
				gjson.GetBytes(lineBytes, "customTitle").Str,
			); value != "" {
				displayName = strings.Clone(value)
				compatibleCustom = displayName
				renameSeen = true
			}
			continue
		}

		// Handle system records. /rename local commands update the
		// display name; last rename wins (empty arg clears it).
		if entryType == "system" {
			if gjson.GetBytes(lineBytes, "subtype").Str == "stop_hook_summary" {
				if uuid := gjson.GetBytes(lineBytes, "uuid").Str; uuid != "" {
					attachmentParents[strings.Clone(uuid)] = strings.Clone(gjson.GetBytes(lineBytes, "parentUuid").Str)
				}
				if hook, ok := extractClaudeHookAttachment(string(lineBytes), true); ok {
					attachments = append(attachments, hook)
				}
			}
			if name, ok := extractRenameName(
				gjson.GetBytes(lineBytes, "content").Str,
			); ok {
				displayName = strings.Clone(name)
				renameSeen = true
			}
			continue
		}

		if entryType == "cost-state" {
			// Keep the last snapshot with usage: Claude Code can follow a
			// total with an empty snapshot, which the incremental parser
			// ignores too.
			if total, ok := parseClaudeCostState(lineBytes); ok &&
				claudeCostStateHasUsage(total) {
				costState = total
			}
			continue
		}
		if entryType != "user" && entryType != "assistant" {
			continue
		}
		if opts.uploadIdentity {
			noteUploadEvidence(lineBytes)
		}
		line, err := resolveClaudePersistedToolResultsContext(
			ctx, path, compactClaudeEntry(lineBytes),
			opts.persistedOutputPathResolver, savedOutputs,
		)
		if err != nil {
			return nil, nil, err
		}

		// Collect subagent links and cwd/gitBranch from user entries.
		if entryType == "user" {
			collectToolResultAgentID(line, savedOutputs, subagentMap)
			if cwd == "" && !kept {
				cwd = strings.Clone(gjson.GetBytes(lineBytes, "cwd").Str)
			}
			if gitBranch == "" && !kept {
				gitBranch = strings.Clone(gjson.GetBytes(lineBytes, "gitBranch").Str)
			}
		}

		// Capture sourceSessionID from first sessionId seen,
		// then check whether it differs from the file-derived
		// ID to detect parent sessions.
		if !foundParentSID {
			if sid := gjson.GetBytes(lineBytes, "sessionId").Str; sid != "" {
				foundParentSID = true
				sourceSessionID = strings.Clone(sid)
				// A lineage plan names the parent; the fork's own rows then
				// carry its ID, which is no parent.
				if sid != sessionID && (lineage == nil || parentSessionID == "") {
					parentSessionID = strings.Clone(sid)
				}
			}
		}

		uuid := strings.Clone(gjson.Get(line, "uuid").Str)
		parentUuid := strings.Clone(gjson.Get(line, "parentUuid").Str)
		if lineage != nil && parentUuid != "" {
			if _, dropped := lineage.dropUUIDs[parentUuid]; dropped {
				// The replay boundary entry references a dropped
				// record; re-root it so DAG processing still sees a
				// single-root chain.
				parentUuid = ""
			}
		}

		if uuid != "" {
			hasAnyUUID = true
		} else {
			allHaveUUID = false
		}

		ts := extractTimestamp(line)

		entries = append(entries, dagEntry{
			uuid:       uuid,
			parentUuid: parentUuid,
			entryType:  strings.Clone(entryType),
			cwd:        strings.Clone(gjson.GetBytes(lineBytes, "cwd").Str),
			lineIndex:  lineIndex,
			line:       line,
			timestamp:  ts,
			outputs:    savedOutputs,
			hidden:     kept,
		})
		lineIndex++
	}

	if err := lr.Err(); err != nil {
		return nil, nil, fmt.Errorf("reading %s: %w", path, err)
	}
	if opts.uploadIdentity && uploadEvidence && uploadRoot &&
		!uploadSidechain && uploadSessionID != "" {
		sessionID = uploadSessionID
		if parentSessionID == sessionID {
			parentSessionID = ""
		}
	}

	var recordedForkParent string
	for _, record := range lineageRecords {
		if id := claudeDerivedFromLauncher(record, sessionID); id != "" {
			launcherSessionID = id
		}
		if id := claudeDerivedFromForkParent(record); id != "" && id != sessionID {
			recordedForkParent = id
		}
	}
	if launcherSessionID != "" {
		parentSessionID = launcherSessionID
	}

	// Detect truncation: last line is non-empty, invalid JSON,
	// AND the file did not end with a newline. A newline-
	// terminated invalid line is just a complete malformed
	// record, not a truncated write.
	isTruncated := lastLineHasData &&
		!lastLineValid &&
		!fileEndsWithNewline(f, info.Size())

	// Merge consecutive assistant entries that share the same
	// message.id. Claude Code writes both cumulative streaming
	// snapshots and additive chunks for one response under the same
	// provider message id. Keep final metadata/token usage while
	// preserving distinct content blocks from the whole run.
	entries, err = mergeClaudeAssistantMessageChunksContext(ctx, entries)
	if err != nil {
		return nil, nil, err
	}

	fileInfo := FileInfo{
		Path:  path,
		Size:  info.Size(),
		Mtime: info.ModTime().UnixNano(),
	}
	if opts.compatibleTitleEvents {
		displayName = firstNonEmptyJSONLString(
			compatibleCustom, compatibleAI, compatibleName, displayName,
		)
	} else if opts.aiTitleFallback && !renameSeen {
		displayName = compatibleAI
	}
	metaTitleOnly := false
	if displayName == "" && !renameSeen && opts.subagentMetaTitle {
		displayName = ReadClaudeSubagentMetaDescription(path)
		metaTitleOnly = displayName != ""
	}

	meta := claudeSessionMeta{
		sourceSessionID: sourceSessionID,
		sourceVersion:   sourceVersion,
		cwd:             cwd,
		gitBranch:       gitBranch,
		displayName:     displayName,
		agentLabel:      agentLabel,
		entrypoint:      entrypoint,
		sessionKind:     sessionKind,
		prLinks:         prLinks.result(),
		malformedLines:  malformedLines + lr.SkippedLines(),
		isTruncated:     isTruncated,
	}

	var (
		results  []ParseResult
		owners   map[string]int
		parseErr error
	)
	var children map[string][]int
	var root int
	if hasAnyUUID && allHaveUUID {
		children, root, parseErr = buildClaudeDAG(ctx, entries)
		if parseErr != nil {
			return nil, nil, parseErr
		}
	}
	if children != nil {
		results, owners, parseErr = parseDAG(
			ctx, entries, children, root, sessionID, project, machine,
			parentSessionID, fileInfo, subagentMap,
			globalStart, globalEnd, meta,
			slices.ContainsFunc(attachments, func(a claudeAttachment) bool { return a.hook != nil }),
		)
	} else {
		if err := rewinds.apply(ctx, entries, attachments); err != nil {
			return nil, nil, err
		}
		results, parseErr = parseLinear(
			ctx, entries, sessionID, project, machine,
			parentSessionID, fileInfo, subagentMap,
			globalStart, globalEnd, meta,
		)
		if lineage != nil && !hasAnyUUID {
			// A trim that left no uuid rows says nothing about linearity:
			// later own branches may hang off a copied ancestor, so keep
			// fork detection on for appends.
			for i := range results {
				results[i].Session.ClaudeLinearParse = new(false)
			}
		}
	}
	if parseErr != nil {
		return nil, nil, parseErr
	}

	// Hooks follow their native parent into a branch. Queued commands keep
	// their original timeline routing, as do unresolved hook parents.
	if len(attachments) > 0 && len(results) > 0 {
		byResult := make([][]claudeAttachment, len(results))
		for _, a := range attachments {
			owner := 0
			if a.hook != nil && owners != nil {
				parent := a.sourceParentUUID
				for range len(attachmentParents) + 1 {
					if i, ok := owners[parent]; ok {
						owner = i
						break
					}
					var ok bool
					parent, ok = attachmentParents[parent]
					if !ok {
						break
					}
				}
			}
			if owner < 0 {
				continue
			}
			byResult[owner] = append(byResult[owner], a)
		}
		for i, pending := range byResult {
			if len(pending) == 0 {
				continue
			}
			var err error
			results[i], err = applyQueuedCommandsContext(ctx, results[i], pending)
			if err != nil {
				return nil, nil, err
			}
		}
	}

	// An established background-fork lineage is a continuation of the
	// parent transcript. In-file DAG forks (results[1:]) keep their
	// fork relationship to the main branch.
	if lineage != nil && len(results) > 0 {
		results[0].Session.RelationshipType = RelContinuation
	}
	// A launcher takes the parent link, so keep the fork source apart.
	if launcherSessionID != "" && len(results) > 0 {
		switch {
		case recordedForkParent != "":
			results[0].Session.ForkedFromSessionID = recordedForkParent
		case lineage != nil:
			results[0].Session.ForkedFromSessionID = lineage.parentSessionID
		}
	}

	// Classify termination status for each result. All forks
	// from a single file share lastLineFailed because a
	// truncated tail affects every branch. The stop_reason is
	// pulled from the last assistant message in each branch so
	// "awaiting_user" can be distinguished from a generic clean
	// termination.
	for i := range results {
		// Every session cut from a subprocess transcript, in-file forks
		// included, is delegated work.
		if launcherSessionID != "" {
			results[i].Session.RelationshipType = RelSubagent
		}
		results[i].Session.RelationshipType = PromoteParentlessWorker(
			results[i].Session.ParentSessionID, results[i].Session.RelationshipType,
			claudeWorkerMessages(results[i].Session.Entrypoint, results[i].Session.SessionKind, results[i].Messages),
		)
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		results[i].Session.TerminationStatus = Classify(
			results[i].Messages,
			opts.stopReason(results[i].Messages),
			lastLineFailed,
		)
		results[i].Session.claudeRenameSeen = renameSeen
		results[i].Session.claudeMetaTitleOnly = metaTitleOnly
		// The last cost-state record totals the process that wrote this
		// file, so it belongs to the file's own session, not its forks.
		if results[i].Session.ID == sessionID && costState != nil {
			results[i].Session.SessionTotal = costState
		}
	}

	// Drop content-free /usage probe sessions (e.g. CodexBar's
	// ClaudeProbe) after the queued-command splice so both inline
	// and queued /usage prompts are visible to the check. They never
	// enter the archive. A background fork whose trimmed result holds
	// no messages of its own is still an exact copy of its parent and
	// is excluded the same way, retiring any previously stored
	// untrimmed row. Defer exclusion while IsTruncated is set so a
	// partial rewrite stopped inside the next prompt reaches archive
	// preservation instead of deleting the stored session.
	kept := results[:0]
	var excluded []string
	for _, r := range results {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		if !r.Session.IsTruncated && (isUsageProbeSession(r.Messages) ||
			(lineage != nil && !lineage.marked &&
				r.Session.ID == sessionID && len(r.Messages) == 0)) {
			excluded = append(excluded, r.Session.ID)
			continue
		}
		kept = append(kept, r)
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	return kept, excluded, nil
}

func isValidClaudeUploadIdentity(id string) bool {
	// Reserve the .jsonl suffix within common 255-byte component limits.
	if len(id) > 249 || !IsValidSessionID(id) {
		return false
	}
	upper := strings.ToUpper(id)
	switch upper {
	case "CON", "PRN", "AUX", "NUL":
		return false
	}
	if len(upper) == 4 && (strings.HasPrefix(upper, "COM") || strings.HasPrefix(upper, "LPT")) {
		return upper[3] < '1' || upper[3] > '9'
	}
	return true
}

// claudeCompactField is one field compactClaudeEntry keeps. raw is the
// field's JSON text, borrowed from the line, and nil when the line lacks it.
type claudeCompactField struct {
	name string
	raw  []byte
}

// claudeCompactEntry holds the fields compactClaudeEntry keeps from one line:
// some top-level fields, and some fields of four nested objects.
type claudeCompactEntry struct {
	top           [12]claudeCompactField
	snapshot      [1]claudeCompactField
	message       [5]claudeCompactField
	toolUseResult [3]claudeCompactField
	origin        [1]claudeCompactField

	// Only the first occurrence of a nested object is read.
	seenSnapshot, seenMessage, seenToolUseResult, seenOrigin bool
}

func newClaudeCompactEntry() claudeCompactEntry {
	return claudeCompactEntry{
		top: [...]claudeCompactField{
			{name: "uuid"},
			{name: "parentUuid"},
			{name: "timestamp"},
			{name: "isCompactSummary"},
			{name: "isSidechain"},
			{name: "isMeta"},
			{name: "sourceToolUseID"},
			{name: "requestId"},
			{name: "promptSource"},
			{name: "turnOrigin"},
			{name: "effort"},
			{name: "planContent"},
		},
		snapshot: [...]claudeCompactField{{name: "timestamp"}},
		message: [...]claudeCompactField{
			{name: "content"},
			{name: "id"},
			{name: "stop_reason"},
			{name: "model"},
			{name: "usage"},
		},
		// searchCount is how many billed server-side web searches a
		// WebSearch tool result performed; it is the only surviving record
		// of them in a Claude Code transcript.
		toolUseResult: [...]claudeCompactField{
			{name: "agentId"},
			{name: "persistedOutputPath"},
			{name: "searchCount"},
		},
		origin: [...]claudeCompactField{{name: "kind"}},
	}
}

func compactClaudeEntry(line []byte) string {
	// Fill all field groups in a single pass over the entry. This runs
	// for every retained message during a full parse, and one gjson
	// scan per field made it the dominant per-line parse cost. Only the
	// first occurrence of a key is kept, matching gjson.Get's
	// duplicate-key behavior.
	//
	// The fields borrow their text from line, so a multi-megabyte entry is
	// copied once, into the compact string. gjson.ParseBytes would copy the
	// whole line first.
	entry := newClaudeCompactEntry()
	if !entry.scan(line) {
		// The line is not in the strict form the scanner reads, so let
		// gjson, which tolerates more, pick the fields.
		entry = newClaudeCompactEntry()
		entry.scanLenient(line)
	}
	return entry.String()
}

// nested returns the fields kept from the nested object called name, and
// whether an object of that name was already read. fields is nil when name is
// not one of the nested objects.
func (e *claudeCompactEntry) nested(name []byte) (fields []claudeCompactField, seen *bool) {
	switch string(name) {
	case "message":
		return e.message[:], &e.seenMessage
	case "snapshot":
		return e.snapshot[:], &e.seenSnapshot
	case "toolUseResult":
		return e.toolUseResult[:], &e.seenToolUseResult
	case "origin":
		return e.origin[:], &e.seenOrigin
	}
	return nil, nil
}

// scan fills the entry from line. It returns false, with the entry partly
// filled, when forEachObjectMember cannot read the line or a nested object.
func (e *claudeCompactEntry) scan(line []byte) bool {
	nestedOK := true
	ok := forEachObjectMember(line, func(name, value []byte) bool {
		fields, seen := e.nested(name)
		if fields == nil {
			setClaudeCompactField(e.top[:], name, value)
			return true
		}
		if !*seen {
			*seen = true
			// gjson treats a nested value that is not an object as empty.
			if len(value) > 0 && value[0] == '{' {
				nestedOK = forEachObjectMember(value, func(name, value []byte) bool {
					setClaudeCompactField(fields, name, value)
					return true
				})
			}
		}
		return nestedOK
	})
	return ok && nestedOK
}

// scanLenient is scan done with gjson.
func (e *claudeCompactEntry) scanLenient(line []byte) {
	gjson.ParseBytes(line).ForEach(func(key, value gjson.Result) bool {
		fields, seen := e.nested([]byte(key.Str))
		if fields == nil {
			setClaudeCompactField(e.top[:], []byte(key.Str), []byte(value.Raw))
			return true
		}
		if !*seen {
			*seen = true
			if value.IsObject() {
				value.ForEach(func(key, value gjson.Result) bool {
					setClaudeCompactField(fields, []byte(key.Str), []byte(value.Raw))
					return true
				})
			}
		}
		return true
	})
}

func (e *claudeCompactEntry) String() string {
	nested := [...]struct {
		name   string
		fields []claudeCompactField
	}{
		{"snapshot", e.snapshot[:]},
		{"message", e.message[:]},
		{"toolUseResult", e.toolUseResult[:]},
		{"origin", e.origin[:]},
	}
	// Size the builder for the whole entry, so a multi-megabyte line is
	// not copied again when the builder grows. Each field adds quotes, a
	// colon, and a comma; each nested object adds those and its braces.
	size := 2 + claudeCompactFieldsSize(e.top[:])
	for _, object := range nested {
		size += len(object.name) + 6 + claudeCompactFieldsSize(object.fields)
	}
	var b strings.Builder
	b.Grow(size)
	b.WriteByte('{')
	first := true
	writeClaudeCompactFields(&b, &first, e.top[:])
	for _, object := range nested {
		writeClaudeCompactObject(&b, &first, object.name, object.fields)
	}
	b.WriteByte('}')
	return b.String()
}

func claudeCompactFieldsSize(fields []claudeCompactField) int {
	size := 0
	for _, field := range fields {
		if field.raw != nil {
			size += len(field.name) + len(field.raw) + 4
		}
	}
	return size
}

// setClaudeCompactField records value as the field called name, unless that
// field is already set or is not one of fields.
func setClaudeCompactField(fields []claudeCompactField, name, value []byte) {
	if len(value) == 0 {
		// gjson reports a member with no value text as absent.
		return
	}
	for i := range fields {
		if fields[i].name == string(name) && fields[i].raw == nil {
			fields[i].raw = value
			return
		}
	}
}

func writeClaudeCompactObject(
	b *strings.Builder, first *bool, name string, fields []claudeCompactField,
) {
	hasFields := false
	for _, field := range fields {
		if field.raw != nil {
			hasFields = true
			break
		}
	}
	if !hasFields {
		return
	}
	writeClaudeCompactSeparator(b, first)
	b.WriteByte('"')
	b.WriteString(name)
	b.WriteString("\":{")
	nestedFirst := true
	writeClaudeCompactFields(b, &nestedFirst, fields)
	b.WriteByte('}')
}

func writeClaudeCompactFields(
	b *strings.Builder, first *bool, fields []claudeCompactField,
) {
	for _, field := range fields {
		if field.raw == nil {
			continue
		}
		writeClaudeCompactSeparator(b, first)
		b.WriteByte('"')
		b.WriteString(field.name)
		b.WriteString("\":")
		b.Write(field.raw)
	}
}

func writeClaudeCompactSeparator(b *strings.Builder, first *bool) {
	if *first {
		*first = false
		return
	}
	b.WriteByte(',')
}

// lastAssistantMessage returns the most recent non-system assistant message.
func lastAssistantMessage(messages []ParsedMessage) ParsedMessage {
	for _, m := range slices.Backward(messages) {
		if !m.IsSystem && m.Role == RoleAssistant {
			return m
		}
	}
	return ParsedMessage{}
}

// lastAssistantStopReason returns the StopReason of the most
// recent assistant message in the slice, or "" when there is
// none. Used by Classify to decide between awaiting_user and
// clean for sessions that ended without an orphan tool_use.
func lastAssistantStopReason(messages []ParsedMessage) string {
	m := lastAssistantMessage(messages)
	return m.StopReason
}

// stopReason reads how the last turn stopped. Other agents share this
// transcript format, so Claude Code's own notices count only for it.
func (o claudeParseOptions) stopReason(messages []ParsedMessage) string {
	if o.claudeCode {
		return claudeStopReason(messages)
	}
	return lastAssistantStopReason(messages)
}

// claudeStopReason is lastAssistantStopReason for Claude Code transcripts.
// Claude Code ends a run it can't continue, such as one that isn't logged in,
// with a message it writes itself: model "<synthetic>", stop_reason
// "stop_sequence". That counts as a finished turn. A real model's
// stop_sequence doesn't.
func claudeStopReason(messages []ParsedMessage) string {
	m := lastAssistantMessage(messages)
	if m.Model == "<synthetic>" && m.StopReason == "stop_sequence" {
		return "end_turn"
	}
	return m.StopReason
}

// claudeParseSessionFrom parses only new lines from a Claude JSONL
// file starting at the given byte offset. Returns only the newly
// parsed messages (with ordinals starting at startOrdinal), the latest
// timestamp, and the last session total the new lines record, nil when they
// record none. Fork detection is skipped — new entries are
// processed linearly. Used by the Claude provider for incremental
// re-parsing of append-only session files. ErrDAGDetected is returned
// when appended lines contain uuid fields that require DAG-aware fork
// detection, which incremental parsing cannot handle. This is the
// provider-owned incremental body; it carries no legacy entrypoint
// naming so the provider can call it without shimming a Parse* free
// function.
var ErrDAGDetected = errors.New("incremental parse: DAG uuid detected")

// ErrClaudeIncrementalNeedsFullParse signals that appended Claude
// lines contain content the incremental path cannot stitch into
// already-stored rows (renames and late identity fields).
var ErrClaudeIncrementalNeedsFullParse = errors.New("incremental parse: appended Claude lines require full parse")

type ClaudeSubagentLink struct {
	ToolUseID         string
	SubagentSessionID string
	ResultContentRaw  string
	// ResultContentText takes the place of ResultContentRaw when the parser
	// read the result as text; see ParsedToolResult.ContentText.
	ResultContentText string
	ResultContentLen  int
	ResultStatus      string
	ResultTimestamp   time.Time
	HasResult         bool
}

// claudeStoredIdentity carries the session identity values already
// persisted for the session being incrementally parsed. Identity is
// first-non-empty-wins across the file, so an appended identity field can
// only change the stored session when the corresponding stored value is
// still empty.
type claudeStoredIdentity struct {
	agentLabel  string
	entrypoint  string
	sessionKind string
}

// claudeIncrementalScan carries the per-session stored state an
// incremental parse needs beyond the file path and byte offset.
type claudeIncrementalScan struct {
	limit         int64
	startOrdinal  int
	lastEntryUUID string
	stored        claudeStoredIdentity
	// storedLinearParse mirrors the session's persisted
	// claude_linear_parse flag: whether the last full parse fell back
	// to linear processing (multi-root or unresolvable-parent DAG).
	// Linearity is monotonic — appends can only add roots or
	// unresolvable references, never repair them — so true lets the
	// incremental path skip fork detection: the full parser processes
	// such files in line order regardless of parent uuids. nil
	// (unknown, legacy rows) or false keeps strict fork detection.
	storedLinearParse *bool
	// storedTailClaudeMessageID is the provider message id of the last
	// stored assistant message for this session (empty when none), or
	// nil when the call site cannot supply it. The queued-command
	// masking fallback only matters when the appended assistant head
	// continues exactly this message id; a fresh id cannot be a hidden
	// continuation, so such appends stay incremental. nil keeps the
	// conservative fallback.
	storedTailClaudeMessageID *string
	// storedTailTimestamp bounds appends that can keep stored ordinals.
	storedTailTimestamp time.Time
	// storedSessionName is the session_name already persisted for this
	// session ("" when the row carries none), or nil when the call site
	// cannot supply it. An appended ai-title can only change the stored
	// session while that name is still empty, and an appended custom-title
	// only when it differs from that name, so repeated title records stay on
	// the incremental path. nil keeps the append incremental.
	storedSessionName *string
	// storedPRLinks contains the normalized pull request URLs already persisted.
	storedPRLinks map[string]struct{}
	// persistedSizes bounds each saved tool output to the size captured for
	// it before the parse; nil leaves reads at the 16 MiB cap.
	persistedSizes map[string]int64
}

func claudeParseSessionFrom(
	ctx context.Context,
	path string,
	offset int64,
	scan claudeIncrementalScan,
) ([]ParsedMessage, []ClaudeSubagentLink, time.Time, int64, *ParsedSessionTotal, error) {
	startOrdinal := scan.startOrdinal
	stored := scan.stored
	var (
		entries      []dagEntry
		savedOutputs = newBoundedClaudeSavedOutputs(scan.persistedSizes)
		attachments  []claudeAttachment
		subagentMap  = make(map[string]string)
		lineIndex    = startOrdinal
		// Track latest timestamp from all lines, including
		// non-message events (progress, queue-operation) so
		// callers can update ended_at even when no new
		// messages are found.
		latestTS               time.Time
		sawRewind              bool
		sawRename              bool
		appendedAITitle        string
		sawSessionIdentityEdit bool
		appendedCustomTitle    string
		sawNewPRLink           bool
		sessionTotal           *ParsedSessionTotal
	)

	consumed, _, err := readJSONLFromCounting(
		ctx, path, offset, scan.limit, func(line string) {
			// Its only error is cancellation, which the later
			// context-aware passes report.
			if resolved, err := resolveClaudePersistedToolResultsContext(
				ctx, path, line, nil, savedOutputs,
			); err == nil {
				line = resolved
			}
			if ts := extractTimestamp(line); !ts.IsZero() {
				if ts.After(latestTS) {
					latestTS = ts
				}
			}
			entryType := gjson.Get(line, "type").Str
			if entryType == "last-prompt" && isClaudeRewind([]byte(line)) {
				sawRewind = true
			}
			if claudeSessionIdentityUpdate(line, stored) {
				sawSessionIdentityEdit = true
			}
			if entryType == "cost-state" {
				if total, ok := parseClaudeCostState([]byte(line)); ok &&
					claudeCostStateHasUsage(total) {
					sessionTotal = total
				}
			}
			if entryType == "ai-title" {
				if value := strings.TrimSpace(
					gjson.Get(line, "aiTitle").Str,
				); value != "" {
					appendedAITitle = strings.Clone(value)
				}
			}
			if entryType == "custom-title" {
				if value := strings.TrimSpace(
					gjson.Get(line, "customTitle").Str,
				); value != "" {
					appendedCustomTitle = strings.Clone(value)
				}
				return
			}
			if entryType == "system" {
				if gjson.Get(line, "subtype").Str == "stop_hook_summary" {
					if hook, ok := extractClaudeHookAttachment(line, true); ok {
						attachments = append(attachments, hook)
					}
				}
				if _, ok := extractRenameName(
					gjson.Get(line, "content").Str,
				); ok {
					sawRename = true
				}
				return
			}
			if entryType == "agent-setting" {
				return
			}
			if entryType == "pr-link" {
				if link, ok := claudePRLink([]byte(line)); ok {
					if _, stored := scan.storedPRLinks[link.URL]; !stored {
						sawNewPRLink = true
					}
				}
				return
			}
			if entryType == "attachment" {
				if qc, ok := extractQueuedCommand(ctx, line); ok {
					attachments = append(attachments, qc)
				} else if hook, ok := extractClaudeHookAttachment(line, false); ok {
					attachments = append(attachments, hook)
				}
				return
			}
			if entryType == "queue-operation" {
				if gjson.Get(line, "operation").Str == "enqueue" {
					contentStr := gjson.Get(line, "content").Str
					if contentStr != "" {
						tuid := gjson.Get(contentStr, "tool_use_id").Str
						taskID := gjson.Get(contentStr, "task_id").Str
						if tuid == "" || taskID == "" {
							if m := xmlTaskIDRe.FindStringSubmatch(contentStr); m != nil {
								taskID = m[1]
							}
							if m := xmlToolUseRe.FindStringSubmatch(contentStr); m != nil {
								tuid = m[1]
							}
						}
						if tuid != "" && taskID != "" {
							subagentMap[strings.Clone(tuid)] = "agent-" + strings.Clone(taskID)
						}
					}
				}
				return
			}
			if entryType == "progress" {
				if gjson.Get(line, "data.type").Str == "agent_progress" {
					tuid := gjson.Get(line, "parentToolUseID").Str
					agentID := gjson.Get(line, "data.agentId").Str
					if tuid != "" && agentID != "" {
						subagentMap[strings.Clone(tuid)] = "agent-" + strings.Clone(agentID)
					}
				}
				return
			}
			if entryType != "user" &&
				entryType != "assistant" {
				return
			}
			ts := extractTimestamp(line)
			entries = append(entries, dagEntry{
				uuid:       strings.Clone(gjson.Get(line, "uuid").Str),
				parentUuid: strings.Clone(gjson.Get(line, "parentUuid").Str),
				entryType:  strings.Clone(entryType),
				lineIndex:  lineIndex,
				line:       line,
				timestamp:  ts,
				outputs:    savedOutputs,
			})
			lineIndex++
		},
	)
	if err != nil {
		return nil, nil, time.Time{}, 0, nil, fmt.Errorf(
			"reading claude %s from offset %d: %w",
			path, offset, err,
		)
	}

	// Merge same-message.id streaming runs exactly as the full parser
	// does before any DAG work. Merging swallows chunk uuids, which
	// makes the merged entry's parent unresolvable — the same thing
	// happens in the full parser's post-merge uuid set, driving such
	// files to linear parsing. Runs that straddle a sync boundary are
	// detected by the engine's LastClaudeMessageID check on the first
	// appended assistant message; when a queued command would sort
	// ahead of that head and mask the check, the parser itself falls
	// back to a full parse (claudeQueuedCommandMasksSplitDetection).
	if len(entries) > 1 {
		entries, err = mergeClaudeAssistantMessageChunksContext(ctx, entries)
		if err != nil {
			return nil, nil, time.Time{}, 0, nil, err
		}
	}

	if sawRewind {
		return nil, nil, time.Time{}, 0, nil, needsFullParse(ErrClaudeIncrementalNeedsFullParse, "rewind")
	}
	// A rename-only append produces no entries and no queued commands, so
	// the empty-entries early return below would silently succeed. Check
	// first and force a full parse so the display name is persisted.
	if sawRename {
		return nil, nil, time.Time{}, 0, nil, needsFullParse(ErrClaudeIncrementalNeedsFullParse, "renamed")
	}
	// An appended ai-title is not an entry either, so the same
	// empty-entries early return would consume it and silently drop the
	// generated title. Escalate only while the title could still fill an
	// empty stored session_name: the producer repeats the record (mean
	// 15.96 per transcript, maximum 454 for one distinct value), so a
	// session that already carries its title must not force a replacing
	// full parse on every later window.
	if appendedAITitle != "" && scan.storedSessionName != nil {
		if *scan.storedSessionName == "" {
			return nil, nil, time.Time{}, 0, nil, needsFullParse(ErrClaudeIncrementalNeedsFullParse, "new title")
		}
		if *scan.storedSessionName != appendedAITitle &&
			*scan.storedSessionName == ReadClaudeSubagentMetaDescription(path) {
			return nil, nil, time.Time{}, 0, nil, needsFullParse(ErrClaudeIncrementalNeedsFullParse, "new title")
		}
	}
	// Claude Code repeats the custom-title record after later turns, so
	// escalate only when the appended name differs from the stored one.
	if appendedCustomTitle != "" && scan.storedSessionName != nil &&
		*scan.storedSessionName != appendedCustomTitle {
		return nil, nil, time.Time{}, 0, nil, needsFullParse(ErrClaudeIncrementalNeedsFullParse, "new title")
	}
	if sawSessionIdentityEdit {
		return nil, nil, time.Time{}, 0, nil, needsFullParse(ErrClaudeIncrementalNeedsFullParse, "session identity changed")
	}
	if sawNewPRLink {
		return nil, nil, time.Time{}, 0, nil, needsFullParse(ErrClaudeIncrementalNeedsFullParse, "new PR link")
	}
	// Queue/progress events can repair subagent linkage on an already-stored
	// tool call. Carry those mappings through the existing atomic incremental
	// link writer instead of re-parsing the whole transcript. Map-derived
	// links come first so the database's first-non-empty-wins rule preserves
	// the same precedence as the full parser.
	links := claudeSubagentMapLinks(subagentMap)
	needsWebSearchFullParse, err := needsClaudeFullParseForWebSearchCounts(ctx, entries)
	if err != nil {
		return nil, nil, time.Time{}, 0, nil, err
	}
	if needsWebSearchFullParse {
		return nil, nil, time.Time{}, 0, nil, needsFullParse(ErrClaudeIncrementalNeedsFullParse, "web search count")
	}

	if len(entries) == 0 && len(attachments) == 0 {
		return nil, links, latestTS, consumed, sessionTotal, nil
	}

	// Fork detection only matters when the full parser would actually
	// walk the DAG. parseLinear-bound files — multi-root or with
	// unresolvable parents, which is every real CLI transcript whose
	// chain routes through attachment/system lines — are processed in
	// line order by the full parser too, so a linear append is exactly
	// equivalent and chain breaks are irrelevant there. For
	// DAG-resolvable or unknown (legacy) sessions, any break falls
	// back to the full parser, which re-decides and persists the flag.
	//
	// Linearity is monotonic under the transcript's causal write
	// order: a line's parentUuid always references an already-written
	// line, and appended lines carry fresh uuids, so an append can
	// never supply a previously-unresolved parent. The one
	// append-visible way a file can move toward resolvability is a
	// parentless entry adding a DAG root; guard that explicitly and
	// let the full parser re-derive the verdict. The reverse drift —
	// a DAG verdict flipping to linear — happens when an appended
	// entry lacks a uuid, since the full parser only walks the DAG
	// when every entry carries one; guard that in the DAG branch.
	linearBound := scan.storedLinearParse != nil && *scan.storedLinearParse
	dagBound := scan.storedLinearParse != nil && !*scan.storedLinearParse
	if linearBound {
		if appendAddsDAGRoot(entries) {
			return nil, nil, time.Time{}, 0, nil, needsFullParse(ErrDAGDetected, "conversation fork")
		}
	} else if (dagBound || scan.lastEntryUUID != "") &&
		appendMissingEntryUUID(entries) {
		return nil, nil, time.Time{}, 0, nil, needsFullParse(ErrDAGDetected, "conversation fork")
	} else if hasDAGFork(entries, scan.lastEntryUUID) {
		return nil, nil, time.Time{}, 0, nil, needsFullParse(ErrDAGDetected, "conversation fork")
	}

	links = append(links, collectClaudeSubagentLinks(entries)...)
	links = append(
		links, collectClaudeUnmatchedToolResults(entries, links)...,
	)

	msgs, _, endedAt, err := extractMessagesFrom(
		ctx, entries, startOrdinal,
	)
	if err != nil {
		return nil, nil, time.Time{}, 0, nil, err
	}
	if err := annotateSubagentSessionsContext(
		ctx, msgs, subagentMap,
	); err != nil {
		return nil, nil, time.Time{}, 0, nil, err
	}
	// Only a full parse records launched runs on the session.
	if claudeAppendShowsLaunch(msgs) {
		return nil, nil, time.Time{}, 0, nil, needsFullParse(ErrClaudeIncrementalNeedsFullParse, "launched run")
	}
	if len(attachments) > 0 {
		for _, a := range attachments {
			if !a.timestamp.IsZero() && a.timestamp.Before(scan.storedTailTimestamp) {
				return nil, nil, time.Time{}, 0, nil, needsFullParse(ErrClaudeIncrementalNeedsFullParse, "late hook record")
			}
		}
		// The engine's cross-sync split detection compares only the
		// FIRST returned message's ClaudeMessageID against the stored
		// tail. A deferred attachment — a queued command or a hook
		// payload — sorting ahead of an assistant head would mask a
		// same-message.id continuation and let the stored partial
		// response be appended a second time instead of replaced — fall
		// back to a full parse instead.
		if claudeQueuedCommandMasksSplitDetection(
			msgs, attachments, scan.storedTailClaudeMessageID,
		) {
			return nil, nil, time.Time{}, 0, nil,
				needsFullParse(ErrClaudeIncrementalNeedsFullParse, "queued command masks split reply")
		}
		msgs, err = mergeQueuedCommandsContext(
			ctx, msgs, attachments, startOrdinal, claudeAttachmentMessage,
		)
		if err != nil {
			return nil, nil, time.Time{}, 0, nil, err
		}
		for _, a := range attachments {
			if a.timestamp.After(endedAt) {
				endedAt = a.timestamp
			}
		}
	}
	// Use the latest timestamp from all lines (including
	// non-message events) if it's later than what
	// extractMessagesFrom found.
	if latestTS.After(endedAt) {
		endedAt = latestTS
	}
	return msgs, links, endedAt, consumed, sessionTotal, nil
}

// claudeSessionIdentityUpdate reports whether an appended line carries an
// identity value that could change the stored session. Identity is
// first-non-empty-wins, so a field whose stored value is already set can
// never be changed by an append; gating on the stored values keeps routine
// appends incremental even though real CLI transcripts carry a top-level
// entrypoint on most message lines. A derived-from record names the
// session's launcher, so it always counts.
func claudeSessionIdentityUpdate(line string, stored claudeStoredIdentity) bool {
	// A fork's copied lead-in can still be arriving when an earlier sync
	// stored the file; only the full parser trims copied rows.
	if gjson.Get(line, "type").Str == "derived-from" ||
		gjson.Get(line, "forkedFrom.sessionId").Str != "" {
		return true
	}
	if stored.agentLabel == "" &&
		strings.TrimSpace(gjson.Get(line, "agentSetting").Str) != "" {
		return true
	}
	if stored.entrypoint == "" &&
		strings.TrimSpace(gjson.Get(line, "entrypoint").Str) != "" {
		return true
	}
	return stored.sessionKind == "" &&
		strings.TrimSpace(gjson.Get(line, "sessionKind").Str) != ""
}

// claudeAcceptedPlanSubtype tags the prompt Claude Code writes when a person
// accepts a plan with the context cleared, which it marks with planContent.
func claudeAcceptedPlanSubtype(e dagEntry) string {
	if e.entryType != "user" {
		return ""
	}
	plan := gjson.Get(e.line, "planContent")
	if plan.Type != gjson.String || plan.Str == "" {
		return ""
	}
	return SourceSubtypeAcceptedPlan
}

func isHiddenClaudeMeta(line string) bool {
	origin := gjson.Get(line, "origin.kind").Str
	return gjson.Get(line, "isMeta").Bool() &&
		origin != "channel" && origin != "peer"
}

// recordClaudeSkill reports whether a typed skill expansion needs a parent
// outside the messages parsed so far. A Skill tool call carries its own ID.
func recordClaudeSkill(e dagEntry, messages []ParsedMessage) bool {
	if e.parentUuid == "" || gjson.Get(e.line, "sourceToolUseID").Exists() {
		return false
	}
	if !strings.HasPrefix(gjson.Get(e.line, "message.content.0.text").Str, "Base directory for this skill:") {
		return false
	}
	if messages == nil {
		return true
	}
	i := len(messages) - 1
	for i >= 0 && messages[i].SourceUUID != e.parentUuid {
		i--
	}
	if i < 0 {
		return true
	}
	parent := &messages[i]
	text, _ := SplitUserImageLines(parent.Content)
	if parent.Role == RoleUser && strings.HasPrefix(text, "/") {
		parent.DirectSkills = []SkillInvocation{{SkillName: strings.TrimPrefix(strings.Fields(text)[0], "/")}}
	}
	return false
}

func claudeSDKPrompt(line string) bool {
	return gjson.Get(line, "turnOrigin").Str == "sdk" &&
		gjson.Get(line, "origin.kind").Str != "human"
}

func claudeWorkerMessages(entrypoint, kind string, messages []ParsedMessage) bool {
	if entrypoint != "sdk-cli" || kind != "" {
		return false
	}
	for _, message := range messages {
		if isRealClaudeUserMessage(message) {
			return message.claudeSDKOrigin
		}
	}
	return false
}

// collectClaudeUnmatchedToolResults returns result links for appended
// tool_result blocks whose tool_use lives outside the appended window.
// In-append results pair at write time and agentId-linked results are
// already carried by collectClaudeSubagentLinks. Only result-bearing
// links suppress a late result: a queue/progress mapping for the same
// tool_use carries no content, so its result still has to be copied
// here. isMeta carriers remain excluded from tool-result linkage, even when
// their channel text is visible in the transcript. Results whose tool_use id
// is unknown to the store no-op at apply time,
// matching the full parser's unpaired-result behavior.
func collectClaudeUnmatchedToolResults(
	entries []dagEntry, agentLinks []ClaudeSubagentLink,
) []ClaudeSubagentLink {
	linked := make(map[string]struct{}, len(agentLinks))
	for _, l := range agentLinks {
		if l.HasResult {
			linked[l.ToolUseID] = struct{}{}
		}
	}
	appendedToolUse := make(map[string]struct{})
	var out []ClaudeSubagentLink
	for _, e := range entries {
		if e.entryType == "assistant" {
			content := gjson.Get(e.line, "message.content")
			if !content.IsArray() {
				continue
			}
			content.ForEach(func(_, part gjson.Result) bool {
				if part.Get("type").Str != "tool_use" {
					return true
				}
				if id := part.Get("id").Str; id != "" {
					appendedToolUse[id] = struct{}{}
				}
				return true
			})
			continue
		}
		if e.entryType != "user" || gjson.Get(e.line, "isMeta").Bool() {
			continue
		}
		content := gjson.Get(e.line, "message.content")
		if !content.IsArray() {
			continue
		}
		content.ForEach(func(_, part gjson.Result) bool {
			if part.Get("type").Str != "tool_result" {
				return true
			}
			result, ok := e.outputs.toolResult(part)
			if !ok {
				return true
			}
			if _, matched := appendedToolUse[result.ToolUseID]; matched {
				return true
			}
			if _, hasAgentLink := linked[result.ToolUseID]; hasAgentLink {
				return true
			}
			out = append(out, ClaudeSubagentLink{
				ToolUseID:         result.ToolUseID,
				ResultContentRaw:  result.ContentRaw,
				ResultContentText: result.ContentText,
				ResultContentLen:  result.ContentLength,
				ResultStatus:      result.Status,
				ResultTimestamp:   parseTimestamp(gjson.Get(e.line, "timestamp").Str),
				HasResult:         true,
			})
			return true
		})
	}
	return out
}

func collectClaudeSubagentLinks(entries []dagEntry) []ClaudeSubagentLink {
	links := make([]ClaudeSubagentLink, 0, len(entries))
	for _, entry := range entries {
		if entry.entryType != "user" {
			continue
		}
		link, ok := extractToolResultAgentIDLink(entry.line, entry.outputs)
		if !ok {
			continue
		}
		if gjson.Get(entry.line, "isMeta").Bool() {
			link.ResultContentRaw = ""
			link.ResultContentText = ""
			link.ResultContentLen = 0
			link.ResultStatus = ""
			link.ResultTimestamp = time.Time{}
			link.HasResult = false
		}
		links = append(links, link)
	}
	return links
}

func claudeSubagentMapLinks(
	subagentMap map[string]string,
) []ClaudeSubagentLink {
	toolUseIDs := make([]string, 0, len(subagentMap))
	for toolUseID := range subagentMap {
		toolUseIDs = append(toolUseIDs, toolUseID)
	}
	slices.Sort(toolUseIDs)

	links := make([]ClaudeSubagentLink, 0, len(toolUseIDs))
	for _, toolUseID := range toolUseIDs {
		links = append(links, ClaudeSubagentLink{
			ToolUseID:         toolUseID,
			SubagentSessionID: subagentMap[toolUseID],
		})
	}
	return links
}

// appendAddsDAGRoot reports whether an appended message entry has a
// uuid but no parentUuid, i.e. it would add a root to the session's
// DAG. Root count is the only property of the stored linearity verdict
// an append can move toward resolvability, so linear-bound sessions
// fall back to a full parse (which re-derives the verdict) when one
// appears.
func appendAddsDAGRoot(entries []dagEntry) bool {
	for _, e := range entries {
		if e.uuid != "" && e.parentUuid == "" {
			return true
		}
	}
	return false
}

// appendMissingEntryUUID reports whether an appended message entry
// lacks a uuid. The full parser only walks the DAG when every entry
// carries a uuid (hasAnyUUID && allHaveUUID), so a uuid-less append
// flips a DAG-resolvable transcript to linear processing — restoring
// branches DAG processing had omitted. Sessions with a DAG verdict or
// a uuid-carrying stored tip force a full parse so the stored
// messages and the verdict are re-derived together. Linear-bound
// sessions and unknown sessions with a uuid-less stored tip skip
// this check: the former are already processed in line order, and
// the latter already fail allHaveUUID, so a uuid-less append cannot
// change the full parser's mode.
func appendMissingEntryUUID(entries []dagEntry) bool {
	for _, e := range entries {
		if e.uuid == "" {
			return true
		}
	}
	return false
}

// hasDAGFork returns true if the entries contain a fork —
// i.e. any entry whose parentUuid doesn't point to the
// immediately preceding entry's uuid. Linear UUID chains
// (each entry parenting the next) are safe for incremental
// parsing; forks require full DAG processing. Callers skip this
// check entirely for parseLinear-bound sessions (see
// claudeIncrementalScan.storedLinearParse).
func hasDAGFork(entries []dagEntry, lastEntryUUID string) bool {
	lastUUID := lastEntryUUID
	for _, e := range entries {
		if e.uuid == "" {
			continue // non-UUID entries are always linear
		}
		if lastUUID != "" &&
			e.parentUuid != lastUUID {
			return true
		}
		lastUUID = e.uuid
	}
	return false
}

// extractMessagesFrom is like extractMessages but uses a
// custom starting ordinal for incremental parsing.
func extractMessagesFrom(
	ctx context.Context, entries []dagEntry, startOrdinal int,
) ([]ParsedMessage, time.Time, time.Time, error) {
	var (
		messages  []ParsedMessage
		startedAt time.Time
		endedAt   time.Time
		ordinal   = startOrdinal
	)

	for i, e := range entries {
		if err := contextErrEvery(ctx, i); err != nil {
			return nil, time.Time{}, time.Time{}, err
		}
		if !e.timestamp.IsZero() {
			if startedAt.IsZero() {
				startedAt = e.timestamp
			}
			endedAt = e.timestamp
		}

		// Detect compact summaries before the user/assistant
		// gates: Claude can emit isCompactSummary=true with
		// either top-level type, and the record must always
		// be persisted as a system boundary regardless.
		if gjson.Get(e.line, "isCompactSummary").Bool() {
			summary := extractCompactSummary(e.line)
			messages = append(messages, ParsedMessage{
				Ordinal:           ordinal,
				Role:              RoleAssistant,
				Content:           summary,
				Timestamp:         e.timestamp,
				IsSystem:          true,
				ContentLength:     len(summary),
				SourceType:        "system",
				SourceSubtype:     "compact_boundary",
				SourceUUID:        e.uuid,
				SourceParentUUID:  e.parentUuid,
				IsSidechain:       gjson.Get(e.line, "isSidechain").Bool(),
				PromptSource:      strings.Clone(gjson.Get(e.line, "promptSource").Str),
				IsCompactBoundary: true,
			})
			ordinal++
			continue
		}

		if e.entryType == "user" {
			if isHiddenClaudeMeta(e.line) {
				if recordClaudeSkill(e, messages) && !slices.ContainsFunc(entries[:i], func(parent dagEntry) bool { return parent.uuid == e.parentUuid }) {
					return nil, time.Time{}, time.Time{}, needsFullParse(ErrClaudeIncrementalNeedsFullParse, "skill command before append")
				}
				continue
			}
		}

		content := gjson.Get(e.line, "message.content")
		text, thinkingText, dialogueText, hasThinking, hasToolUse, tcs, trs := extractTextContent(ctx, content, e.outputs.toolResult)
		originalContent := text
		var images promptImages
		if e.entryType == "user" {
			images = claudePromptImages(content)
		}

		// Convert command/skill invocation XML into readable
		// text (e.g. "/roborev-fix 450"). If the content
		// looks like a command envelope but can't be
		// normalized, skip it to avoid raw XML in transcripts.
		if e.entryType == "user" {
			var skip bool
			text, skip = preprocessClaudeUserText(text)
			if skip {
				continue
			}
		}

		if strings.TrimSpace(text) == "" && len(trs) == 0 && images.empty() {
			if msg, ok := claudeBlankUsageMessage(e, ordinal); ok {
				messages = append(messages, msg)
				ordinal++
			}
			continue
		}

		if e.entryType == "user" {
			if subtype := classifyClaudeUserMessage(e.line, text); subtype != "" {
				// Preserve Role=user so analytics that compute
				// turn-cycle/throughput on role alone (see
				// internal/db/analytics.go) don't count these as
				// assistant replies. is_system + source_subtype
				// let the UI and filters route them correctly.
				messages = append(messages, ParsedMessage{
					Ordinal:          ordinal,
					Role:             RoleUser,
					Content:          text,
					Timestamp:        e.timestamp,
					IsSystem:         true,
					ContentLength:    len(text),
					SourceType:       "system",
					SourceSubtype:    subtype,
					ToolResults:      trs,
					SourceUUID:       e.uuid,
					SourceParentUUID: e.parentUuid,
					IsSidechain:      gjson.Get(e.line, "isSidechain").Bool(),
					PromptSource:     strings.Clone(gjson.Get(e.line, "promptSource").Str),
				})
				ordinal++
				continue
			}
			// The VS Code extension sometimes prepends an IDE-context
			// wrapper directly onto a real prompt in the same entry.
			// Split it into a hidden system-metadata message plus the
			// real prompt, so first_message and the visible transcript
			// show only the prompt.
			if subtype, envelope, remainder, ok := splitClaudeIDEEnvelopePrompt(text); ok {
				hidden := claudeIDEEnvelopeMessage(e, ordinal, subtype, envelope)
				if remainder == "" || isClaudeSystemMessage(remainder) {
					// The remainder is discarded, so no visible
					// message remains to carry the entry's tool
					// results; keep them on the hidden envelope row
					// like the standalone classify branch does.
					hidden.ToolResults = trs
				}
				messages = append(messages, hidden)
				ordinal++
				if remainder == "" && images.empty() {
					continue
				}
				text = remainder
			}
			// Skip unclassified noise (e.g. non-caveat
			// <local-command-*> envelopes).
			if isClaudeSystemMessage(text) {
				continue
			}
		}

		if e.entryType == "user" && text != originalContent {
			dialogueText = text
		}
		msg := ParsedMessage{
			Ordinal:            ordinal,
			Role:               RoleType(e.entryType),
			Content:            text,
			DialogueText:       new(dialogueText),
			ThinkingText:       thinkingText,
			Timestamp:          e.timestamp,
			HasThinking:        hasThinking,
			HasToolUse:         hasToolUse,
			ContentLength:      len(text),
			ToolCalls:          tcs,
			ToolResults:        trs,
			SourceType:         e.entryType,
			SourceSubtype:      claudeAcceptedPlanSubtype(e),
			SourceUUID:         e.uuid,
			SourceParentUUID:   e.parentUuid,
			IsSidechain:        gjson.Get(e.line, "isSidechain").Bool(),
			PromptSource:       strings.Clone(gjson.Get(e.line, "promptSource").Str),
			tokenPresenceKnown: e.entryType == "assistant",

			claudeChannelOrigin: gjson.Get(e.line, "origin.kind").Str == "channel",
		}

		images.appendTo(&msg)
		if e.entryType == "user" && len(trs) == 0 {
			classifyClaudeUserText(&msg, originalContent)
		}

		if e.entryType == "assistant" {
			extractClaudeTokenFields(&msg, e.line)
			msg.StopReason = strings.Clone(gjson.Get(e.line, "message.stop_reason").Str)
		}

		messages = append(messages, msg)
		ordinal++
	}

	webSearchCounts, err := collectClaudeWebSearchCountsContext(ctx, entries)
	if err != nil {
		return nil, time.Time{}, time.Time{}, err
	}
	if err := annotateClaudeWebSearchRequestsContext(
		ctx, messages, webSearchCounts,
	); err != nil {
		return nil, time.Time{}, time.Time{}, err
	}
	return messages, startedAt, endedAt, nil
}

// claudeSessionMeta holds source metadata extracted during the
// main parse loop and applied to all resulting ParsedSessions.
type claudeSessionMeta struct {
	sourceSessionID string
	sourceVersion   string
	cwd             string
	gitBranch       string
	displayName     string
	agentLabel      string
	entrypoint      string
	sessionKind     string
	prLinks         []PRLink
	malformedLines  int
	isTruncated     bool
}

// applyTo sets source metadata fields on a ParsedSession.
func (m claudeSessionMeta) applyTo(sess *ParsedSession) {
	sess.SourceSessionID = m.sourceSessionID
	sess.SourceVersion = m.sourceVersion
	sess.Cwd = m.cwd
	sess.GitBranch = m.gitBranch
	sess.SessionName = m.displayName
	sess.AgentLabel = m.agentLabel
	sess.Entrypoint = m.entrypoint
	sess.SessionKind = m.sessionKind
	sess.PRLinks = slices.Clone(m.prLinks)
	sess.MalformedLines = m.malformedLines
	sess.IsTruncated = m.isTruncated
}

// parseLinear processes entries sequentially without DAG awareness.
func parseLinear(
	ctx context.Context, entries []dagEntry,
	sessionID, project, machine, parentSessionID string,
	fileInfo FileInfo,
	subagentMap map[string]string,
	globalStart, globalEnd time.Time,
	meta claudeSessionMeta,
) ([]ParseResult, error) {
	messages, startedAt, endedAt, err := extractMessagesContext(ctx, entries)
	if err != nil {
		return nil, err
	}
	startedAt = earlierTime(globalStart, startedAt)
	endedAt = laterTime(globalEnd, endedAt)
	if err := annotateSubagentSessionsContext(ctx, messages, subagentMap); err != nil {
		return nil, err
	}

	// Promoted system messages carry Role=user so role-keyed analytics
	// ignore them, but they are not real user turns;
	// firstMessageAndUserCountContext skips them when computing
	// user_message_count / first_message. It also skips leading
	// /clear and /effort command envelopes so the sidebar shows
	// the next real message instead of the command.
	firstMsg, userCount, err := firstMessageAndUserCountContext(ctx, messages)
	if err != nil {
		return nil, err
	}

	linear := true
	sess := ParsedSession{
		ID:                sessionID,
		Project:           project,
		Machine:           machine,
		Agent:             AgentClaude,
		ParentSessionID:   parentSessionID,
		FirstMessage:      firstMsg,
		StartedAt:         startedAt,
		EndedAt:           endedAt,
		MessageCount:      len(messages),
		UserMessageCount:  userCount,
		File:              fileInfo,
		ClaudeLinearParse: &linear,
	}
	meta.applyTo(&sess)
	sess.StartCwd = firstOwnCwd(entries)
	sess.LaunchedRuns = launchedRuns(messages)
	if err := accumulateMessageTokenUsageContext(ctx, &sess, messages); err != nil {
		return nil, err
	}

	return []ParseResult{{Session: sess, Messages: messages}}, nil
}

// buildClaudeDAG returns nil children when cycles, multiple roots, or missing
// parents require reading the transcript in file order.
func buildClaudeDAG(ctx context.Context, entries []dagEntry) (map[string][]int, int, error) {
	// Build parent -> children ordered by line position and
	// collect the set of all uuids for connectivity checks.
	children := make(map[string][]int, len(entries))
	parents := make(map[string]int, len(entries))
	var roots []int
	for i, e := range entries {
		if err := contextErrEvery(ctx, i); err != nil {
			return nil, 0, err
		}
		kids := children[e.parentUuid]
		if e.parentUuid == "" {
			roots = append(roots, i)
		} else if last := len(kids) - 1; last >= 0 && entries[kids[last]].line == e.line {
			kids[last] = i
			continue
		} else {
			children[e.parentUuid] = append(kids, i)
		}
		if e.uuid != "" {
			parents[e.uuid] += min(len(e.parentUuid), 1)
		}
	}
	for i, e := range entries {
		if err := contextErrEvery(ctx, i); err != nil {
			return nil, 0, err
		}
		if _, ok := parents[e.parentUuid]; e.parentUuid != "" && !ok {
			return nil, 0, nil
		}
	}
	if len(roots) != 1 || claudeEntriesLoop(entries, children, parents) {
		return nil, 0, nil
	}
	return children, roots[0], nil
}

// parseDAG splits large forks into sessions and follows the latest retry.
func parseDAG(
	ctx context.Context, entries []dagEntry, children map[string][]int, root int,
	sessionID, project, machine, parentSessionID string,
	fileInfo FileInfo,
	subagentMap map[string]string,
	globalStart, globalEnd time.Time,
	meta claudeSessionMeta,
	collectHookOwners bool,
) ([]ParseResult, map[string]int, error) {
	// Walk from the root, collecting branches.
	// branches[0] is the main branch; subsequent entries are forks.
	type branch struct {
		indices  []int
		parentID string // immediate parent session ID
	}

	var branches []branch

	// walkBranch follows the DAG from a starting index, collecting
	// all entries on the chosen path. At fork points, it either
	// follows the latest child (small gap) or splits (large gap).
	// ownerID is the session ID of the branch that owns this walk.
	var walkBranch func(startIdx int, ownerID string) ([]int, error)
	var forkBranches []branch
	var subtreeTurns, subtreeChannel []int
	// Repeated lines lead to the same fork more than once. The last way to it
	// names its parent.
	walkedForks := make(map[int]int) // entry index -> index in forkBranches

	walkBranch = func(startIdx int, ownerID string) ([]int, error) {
		var path []int
		current := startIdx

		for current >= 0 {
			if err := contextErrEvery(ctx, len(path)); err != nil {
				return nil, err
			}
			path = append(path, current)
			uuid := entries[current].uuid
			kids := children[uuid]
			if len(kids) == 0 {
				break
			}
			if len(kids) == 1 {
				current = kids[0]
				continue
			}

			// Build counts once, only if this transcript has a fork.
			if subtreeTurns == nil {
				var err error
				subtreeTurns, subtreeChannel, err = subtreeBranchWeightsContext(ctx, entries, children, root)
				if err != nil {
					return nil, err
				}
			}
			firstChildTurns, channelTurns := subtreeTurns[kids[0]], subtreeChannel[kids[0]]
			if firstChildTurns <= forkThreshold {
				// Small-gap retry: follow the last child.
				current = kids[len(kids)-1]
			} else {
				mainKid, forkKids := kids[0], kids[1:]
				if firstChildTurns-channelTurns <= forkThreshold {
					// Newly visible channel turns retain the discarded branch
					// as a fork; the stored retry keeps its existing identity.
					mainKid, forkKids = kids[len(kids)-1], kids[:len(kids)-1]
				}
				for _, kid := range forkKids {
					if at, walked := walkedForks[kid]; walked {
						forkBranches[at].parentID = ownerID
						continue
					}
					forkSID := sessionID + "-" +
						entries[kid].uuid
					forkPath, err := walkBranch(kid, forkSID)
					if err != nil {
						return nil, err
					}
					forkBranches = append(
						forkBranches,
						branch{
							indices:  forkPath,
							parentID: ownerID,
						},
					)
					walkedForks[kid] = len(forkBranches) - 1
				}
				current = mainKid
			}
		}

		return path, ctx.Err()
	}

	mainPath, err := walkBranch(root, sessionID)
	if err != nil {
		return nil, nil, err
	}
	branches = append(
		branches,
		branch{indices: mainPath, parentID: parentSessionID},
	)
	branches = append(branches, forkBranches...)
	var owners map[string]int
	if collectHookOwners {
		owners = make(map[string]int, len(entries))
		for _, entry := range entries {
			owners[entry.uuid] = -1 // Known entries on discarded retry branches have no owner.
		}
		for i, b := range branches {
			for _, idx := range b.indices {
				owners[entries[idx].uuid] = i
			}
		}
	}

	// Build results for each branch.
	var results []ParseResult

	for i, b := range branches {
		if err := contextErrEvery(ctx, i); err != nil {
			return nil, nil, err
		}
		branchEntries := make([]dagEntry, len(b.indices))
		for j, idx := range b.indices {
			if err := contextErrEvery(ctx, j); err != nil {
				return nil, nil, err
			}
			branchEntries[j] = entries[idx]
		}

		messages, startedAt, endedAt, err := extractMessagesContext(
			ctx, branchEntries,
		)
		if err != nil {
			return nil, nil, err
		}
		// Main session uses global bounds to capture timestamps
		// from non-message events (e.g. queue-operation).
		if i == 0 {
			startedAt = earlierTime(globalStart, startedAt)
			endedAt = laterTime(globalEnd, endedAt)
		}
		if err := annotateSubagentSessionsContext(
			ctx, messages, subagentMap,
		); err != nil {
			return nil, nil, err
		}

		firstMsg, userCount, err := firstMessageAndUserCountContext(ctx, messages)
		if err != nil {
			return nil, nil, err
		}

		sid := sessionID
		pSID := b.parentID
		relType := RelationshipType("")

		if i > 0 {
			// Fork session: ID derived from first entry's uuid,
			// parent is the branch that forked.
			firstEntry := entries[b.indices[0]]
			sid = sessionID + "-" + firstEntry.uuid
			relType = RelFork
		}

		linear := false
		sess := ParsedSession{
			ID:                sid,
			Project:           project,
			Machine:           machine,
			Agent:             AgentClaude,
			ParentSessionID:   pSID,
			RelationshipType:  relType,
			FirstMessage:      firstMsg,
			StartedAt:         startedAt,
			EndedAt:           endedAt,
			MessageCount:      len(messages),
			UserMessageCount:  userCount,
			File:              fileInfo,
			ClaudeLinearParse: &linear,
		}
		meta.applyTo(&sess)
		sess.LaunchedRuns = launchedRuns(messages)
		sess.StartCwd = firstOwnCwd(branchEntries)
		if err := accumulateMessageTokenUsageContext(
			ctx, &sess, messages,
		); err != nil {
			return nil, nil, err
		}

		results = append(results, ParseResult{
			Session:  sess,
			Messages: messages,
		})
	}

	return results, owners, nil
}

func collectToolResultAgentID(
	line string, outputs *claudeSavedOutputs, subagentMap map[string]string,
) {
	link, ok := extractToolResultAgentIDLink(line, outputs)
	if !ok {
		return
	}
	if _, exists := subagentMap[link.ToolUseID]; !exists {
		subagentMap[link.ToolUseID] = link.SubagentSessionID
	}
}

func extractToolResultAgentIDLink(
	line string, outputs *claudeSavedOutputs,
) (ClaudeSubagentLink, bool) {
	agentID := gjson.Get(line, "toolUseResult.agentId").Str
	if agentID == "" {
		return ClaudeSubagentLink{}, false
	}
	sessionID := agentID
	if !strings.HasPrefix(sessionID, "agent-") {
		sessionID = "agent-" + sessionID
	} else {
		sessionID = strings.Clone(sessionID)
	}

	content := gjson.Get(line, "message.content")
	if !content.IsArray() {
		return ClaudeSubagentLink{}, false
	}
	var toolResult ParsedToolResult
	content.ForEach(func(_, block gjson.Result) bool {
		if block.Get("type").Str != "tool_result" {
			return true
		}
		result, ok := outputs.toolResult(block)
		if !ok {
			return true
		}
		if toolResult.ToolUseID != "" {
			toolResult = ParsedToolResult{}
			return false
		}
		toolResult = result
		return true
	})
	if toolResult.ToolUseID == "" {
		return ClaudeSubagentLink{}, false
	}
	return ClaudeSubagentLink{
		ToolUseID:         toolResult.ToolUseID,
		SubagentSessionID: sessionID,
		ResultContentRaw:  toolResult.ContentRaw,
		ResultContentText: toolResult.ContentText,
		ResultContentLen:  toolResult.ContentLength,
		ResultStatus:      toolResult.Status,
		ResultTimestamp:   parseTimestamp(gjson.Get(line, "timestamp").Str),
		HasResult:         true,
	}, true
}

// extractQueuedCommand parses a Claude Code attachment entry and
// returns the queued_command prompt if present. Other attachment
// types (e.g. task_reminder) return ok=false. Whitespace-only or
// empty prompts also return false to match the parser's general
// "skip empty user content" behavior.
func extractQueuedCommand(ctx context.Context, line string) (claudeAttachment, bool) {
	if gjson.Get(line, "attachment.type").Str != "queued_command" {
		return claudeAttachment{}, false
	}
	content := gjson.Get(line, "attachment.prompt")
	prompt, _, _, _, _, _, _ := ExtractTextContent(ctx, content)
	images := claudePromptImages(content)
	var skip bool
	prompt, skip = preprocessClaudeUserText(prompt)
	if skip || (strings.TrimSpace(prompt) == "" && images.empty()) {
		return claudeAttachment{}, false
	}
	return claudeAttachment{
		sourceUUID:   strings.Clone(gjson.Get(line, "uuid").Str),
		prompt:       strings.Clone(prompt),
		images:       images,
		promptSource: strings.Clone(gjson.Get(line, "promptSource").Str),
		timestamp:    extractTimestamp(line),
	}, true
}

// applyQueuedCommands splices deferred attachments into a ParseResult
// by timestamp, renumbers ordinals, and refreshes derived session
// counts. Token aggregates are unchanged because attachments carry no
// usage data. Callers must ensure the attachment list is non-empty.
func applyQueuedCommandsContext(
	ctx context.Context, r ParseResult, attachments []claudeAttachment,
) (ParseResult, error) {
	merged, err := mergeQueuedCommandsContext(
		ctx, r.Messages, attachments, 0, claudeAttachmentMessage,
	)
	if err != nil {
		return ParseResult{}, err
	}
	firstMsg, userCount, err := firstMessageAndUserCountContext(ctx, merged)
	if err != nil {
		return ParseResult{}, err
	}
	r.Session.FirstMessage = firstMsg
	r.Session.UserMessageCount = userCount
	r.Session.MessageCount = len(merged)
	for i, a := range attachments {
		if err := contextErrEvery(ctx, i); err != nil {
			return ParseResult{}, err
		}
		if a.timestamp.After(r.Session.EndedAt) {
			r.Session.EndedAt = a.timestamp
		}
		if !a.timestamp.IsZero() &&
			(r.Session.StartedAt.IsZero() ||
				a.timestamp.Before(r.Session.StartedAt)) {
			r.Session.StartedAt = a.timestamp
		}
	}
	r.Messages = merged
	return r, ctx.Err()
}

// mergeQueuedCommandsContext merges deferred attachments into messages in
// timestamp order and renumbers ordinals starting at the given
// offset. Messages must already be in chronological order.
// Equal timestamps preserve the original message before the
// attachment (attachments always follow the entry that produced them).
func mergeQueuedCommandsContext(
	ctx context.Context,
	messages []ParsedMessage,
	attachments []claudeAttachment,
	startOrdinal int,
	buildMessage func(claudeAttachment) ParsedMessage,
) ([]ParsedMessage, error) {
	sortClaudeAttachments(attachments)
	out := make([]ParsedMessage, 0, len(messages)+len(attachments))
	i, j, steps := 0, 0, 0
	for i < len(messages) && j < len(attachments) {
		if err := contextErrEvery(ctx, steps); err != nil {
			return nil, err
		}
		steps++
		if queuedBefore(attachments[j], messages[i]) {
			out = append(out, buildMessage(attachments[j]))
			j++
		} else {
			out = append(out, messages[i])
			i++
		}
	}
	for ; i < len(messages); i++ {
		if err := contextErrEvery(ctx, steps); err != nil {
			return nil, err
		}
		steps++
		out = append(out, messages[i])
	}
	for ; j < len(attachments); j++ {
		if err := contextErrEvery(ctx, steps); err != nil {
			return nil, err
		}
		steps++
		out = append(out, buildMessage(attachments[j]))
	}
	for k := range out {
		if err := contextErrEvery(ctx, k); err != nil {
			return nil, err
		}
		out[k].Ordinal = startOrdinal + k
	}
	return out, ctx.Err()
}

// sortClaudeAttachments orders each owner's attachments before merging.
// Equal timestamps keep source order; undated rows go last.
func sortClaudeAttachments(attachments []claudeAttachment) {
	slices.SortStableFunc(attachments, func(a, b claudeAttachment) int {
		if a.timestamp.IsZero() {
			if b.timestamp.IsZero() {
				return 0
			}
			return 1
		}
		if b.timestamp.IsZero() {
			return -1
		}
		return a.timestamp.Compare(b.timestamp)
	})
}

// claudeQueuedCommandMasksSplitDetection reports whether merging
// deferred attachments would sort one ahead of a leading assistant
// message that carries a provider message id. The engine's cross-sync
// split detection (LastClaudeMessageID) inspects only the first
// appended message, so a displaced assistant head would hide a
// same-message.id continuation of the stored tail and duplicate the
// partial response. Real CLI transcripts write queued_command
// attachments mid-stream, between chunks of one response, and a hook
// payload can land in the same window, so this masking is reachable
// whenever the sync boundary falls inside such a run.
//
// Masking only matters when the head actually continues the stored
// tail's message id: a fresh id is a new response, appending is correct
// regardless of the attachment's sort position, and forcing a full
// parse would make every routine attachment turn scale with
// transcript size. When the stored tail id is unavailable (nil) the
// check stays conservative and treats any displaced head as masked.
func claudeQueuedCommandMasksSplitDetection(
	msgs []ParsedMessage,
	attachments []claudeAttachment,
	storedTailID *string,
) bool {
	if len(msgs) == 0 {
		return false
	}
	head := msgs[0]
	if head.Role != RoleAssistant || head.ClaudeMessageID == "" {
		return false
	}
	if storedTailID != nil && head.ClaudeMessageID != *storedTailID {
		return false
	}
	for _, a := range attachments {
		if queuedBefore(a, head) {
			return true
		}
	}
	return false
}

// queuedBefore reports whether a deferred attachment should sort
// before a regular message. Zero timestamps on either side are treated
// conservatively: a zero-timestamp message keeps its original
// position relative to attachments, and an attachment without a
// timestamp sorts after the messages it cannot be placed against.
func queuedBefore(
	q claudeAttachment, m ParsedMessage,
) bool {
	if q.timestamp.IsZero() {
		return false
	}
	if m.Timestamp.IsZero() {
		return false
	}
	return q.timestamp.Before(m.Timestamp)
}

// claudeAttachmentMessage builds a ParsedMessage from a collected
// deferred attachment. A queued_command attachment keeps its existing
// user-prompt row; a hook_success attachment becomes a system row
// that shows what the hook reported.
func claudeAttachmentMessage(
	a claudeAttachment,
) ParsedMessage {
	var msg ParsedMessage
	if a.hook != nil {
		msg = claudeHookSuccessMessage(a)
	} else {
		msg = queuedCommandMessage(a)
	}
	if a.rewound {
		msg.withdraw()
	}
	return msg
}

// queuedCommandMessage builds a ParsedMessage from a collected
// queued_command attachment.
func queuedCommandMessage(
	q claudeAttachment,
) ParsedMessage {
	q.prompt = stripLeadingClaudeSystemReminderContent(q.prompt)
	if subtype := classifyClaudeSystemMessage(q.prompt); subtype != "" {
		return ParsedMessage{
			Role:          RoleUser,
			Content:       q.prompt,
			Timestamp:     q.timestamp,
			IsSystem:      true,
			ContentLength: len(q.prompt),
			SourceType:    "system",
			SourceSubtype: subtype,
			PromptSource:  q.promptSource,
		}
	}
	subtype := "queued_command"
	if isHarnessMessage(q.prompt) {
		subtype = SourceSubtypeHarnessMessage
	}
	msg := ParsedMessage{
		Role:          RoleUser,
		Content:       q.prompt,
		Timestamp:     q.timestamp,
		ContentLength: len(q.prompt),
		SourceType:    "user",
		SourceSubtype: subtype,
		PromptSource:  q.promptSource,
	}
	if !q.images.empty() {
		msg.DialogueText = new(q.prompt)
	}
	q.images.appendTo(&msg)
	return msg
}

// mergeClaudeAssistantMessageChunksContext merges consecutive assistant
// entries that share the same message.id. Claude Code uses this shape
// both for cumulative streaming snapshots and for additive chunks of a
// single response. The last entry owns metadata and token usage; the
// merged message content keeps each distinct block in first-seen order.
func mergeClaudeAssistantMessageChunksContext(
	ctx context.Context, entries []dagEntry,
) ([]dagEntry, error) {
	if len(entries) <= 1 {
		return entries, ctx.Err()
	}

	result := make([]dagEntry, 0, len(entries))
	for i := 0; i < len(entries); i++ {
		if err := contextErrEvery(ctx, i); err != nil {
			return nil, err
		}
		mid := ""
		if entries[i].entryType == "assistant" {
			mid = gjson.Get(entries[i].line, "message.id").Str
		}
		if mid == "" {
			result = append(result, entries[i])
			continue
		}

		j := i + 1
		for j < len(entries) &&
			entries[j].entryType == "assistant" &&
			gjson.Get(entries[j].line, "message.id").Str == mid {
			if err := contextErrEvery(ctx, j-i); err != nil {
				return nil, err
			}
			j++
		}
		if j == i+1 {
			result = append(result, entries[i])
		} else {
			merged, err := mergeClaudeAssistantRunContext(ctx, entries[i:j])
			if err != nil {
				return nil, err
			}
			result = append(result, merged)
		}
		i = j - 1
	}
	return result, ctx.Err()
}

// mergeClaudeAssistantRun collapses one same-message.id assistant
// run into a single dagEntry. For each snapshot in the run we decide
// whether it is a cumulative continuation of the merged-so-far (its
// leading blocks align by type, tool_use id, and text equal-or-prefix)
// or an additive chunk (distinct new content). Cumulative snapshots
// update overlapping positions in place and append any trailing blocks;
// additive snapshots append blocks not already present.
//
// Once any entry in the run has stop_reason="end_turn", the message
// has terminated; subsequent same-message.id entries are treated as
// additive distinct chunks rather than streaming snapshots, even if
// their text would otherwise prefix-match.
func mergeClaudeAssistantRunContext(
	ctx context.Context, run []dagEntry,
) (dagEntry, error) {
	base := run[len(run)-1]
	base.cwd = run[0].cwd
	var merged []gjson.Result
	// Once a snapshot in the run has stop_reason="end_turn" the
	// message has terminated. Any further same-message.id entries
	// are additive distinct chunks rather than streaming snapshots,
	// so cumulative prefix-matching must be skipped.
	runEnded := false

	for i, e := range run {
		if err := contextErrEvery(ctx, i); err != nil {
			return dagEntry{}, err
		}
		content := gjson.Get(e.line, "message.content")
		if !content.IsArray() {
			continue
		}
		var err error
		merged, err = mergeClaudeSnapshotContext(
			ctx, merged, claudeContentBlocks(content), runEnded,
		)
		if err != nil {
			return dagEntry{}, err
		}
		if gjson.Get(e.line, "message.stop_reason").Str == "end_turn" {
			runEnded = true
		}
	}
	if len(merged) == 0 {
		return base, ctx.Err()
	}
	base.line = replaceClaudeMessageContent(base.line, merged)
	return base, ctx.Err()
}

func claudeContentBlocks(content gjson.Result) []gjson.Result {
	var blocks []gjson.Result
	content.ForEach(func(_, b gjson.Result) bool {
		if b.Raw != "" {
			blocks = append(blocks, b)
		}
		return true
	})
	return blocks
}

func mergeClaudeSnapshotContext(
	ctx context.Context,
	merged, snapshot []gjson.Result,
	runEnded bool,
) ([]gjson.Result, error) {
	cumulative, err := claudeSnapshotIsCumulativeContext(ctx, merged, snapshot)
	if err != nil {
		return nil, err
	}
	if !runEnded && cumulative {
		for i, block := range snapshot {
			if err := contextErrEvery(ctx, i); err != nil {
				return nil, err
			}
			if i < len(merged) {
				merged[i] = pickClaudeLatestBlock(merged[i], block)
				continue
			}
			merged = append(merged, block)
		}
		return merged, ctx.Err()
	}
	for i, block := range snapshot {
		if err := contextErrEvery(ctx, i); err != nil {
			return nil, err
		}
		exists, err := claudeBlockExistsInContext(ctx, block, merged)
		if err != nil {
			return nil, err
		}
		if !exists {
			merged = append(merged, block)
		}
	}
	return merged, ctx.Err()
}

func claudeSnapshotIsCumulativeContext(
	ctx context.Context, merged, snapshot []gjson.Result,
) (bool, error) {
	if len(merged) == 0 || len(snapshot) == 0 {
		return true, ctx.Err()
	}
	n := min(len(snapshot), len(merged))
	for i := range n {
		if err := contextErrEvery(ctx, i); err != nil {
			return false, err
		}
		if !claudeBlocksAlign(merged[i], snapshot[i]) {
			return false, nil
		}
	}
	return true, ctx.Err()
}

func claudeBlocksAlign(a, b gjson.Result) bool {
	if a.Get("type").Str != b.Get("type").Str {
		return false
	}
	switch a.Get("type").Str {
	case "text":
		ta := a.Get("text").Str
		tb := b.Get("text").Str
		return ta == tb ||
			strings.HasPrefix(tb, ta) ||
			strings.HasPrefix(ta, tb)
	case "tool_use":
		ida := a.Get("id").Str
		idb := b.Get("id").Str
		if ida != "" && idb != "" {
			return ida == idb
		}
		return a.Raw == b.Raw
	default:
		return a.Raw == b.Raw
	}
}

func pickClaudeLatestBlock(existing, candidate gjson.Result) gjson.Result {
	if existing.Get("type").Str != candidate.Get("type").Str {
		return candidate
	}
	switch existing.Get("type").Str {
	case "text":
		if len(candidate.Get("text").Str) >=
			len(existing.Get("text").Str) {
			return candidate
		}
		return existing
	case "tool_use":
		return candidate
	default:
		return existing
	}
}

func claudeBlockExistsInContext(
	ctx context.Context, target gjson.Result, blocks []gjson.Result,
) (bool, error) {
	targetType := target.Get("type").Str
	targetID := target.Get("id").Str
	for i, b := range blocks {
		if err := contextErrEvery(ctx, i); err != nil {
			return false, err
		}
		if b.Get("type").Str != targetType {
			continue
		}
		if targetType == "tool_use" && targetID != "" {
			if b.Get("id").Str == targetID {
				return true, nil
			}
			continue
		}
		if b.Raw == target.Raw {
			return true, nil
		}
	}
	return false, ctx.Err()
}

func replaceClaudeMessageContent(line string, blocks []gjson.Result) string {
	var top map[string]jsontext.Value
	if err := json.Unmarshal([]byte(line), &top); err != nil || top == nil {
		return line
	}
	messageData, ok := top["message"]
	if !ok {
		return line
	}
	var msg map[string]jsontext.Value
	if err := json.Unmarshal(messageData, &msg); err != nil || msg == nil {
		return line
	}
	content := make([]jsontext.Value, 0, len(blocks))
	for _, block := range blocks {
		if block.Raw == "" {
			continue
		}
		content = append(content, jsontext.Value(block.Raw))
	}
	contentData, err := json.Marshal(content)
	if err != nil {
		return line
	}
	msg["content"] = contentData
	messageData, err = json.Marshal(msg, json.Deterministic(true))
	if err != nil {
		return line
	}
	top["message"] = messageData
	encoded, err := json.Marshal(top, json.Deterministic(true))
	if err != nil {
		return line
	}
	return string(encoded)
}

func claudeCompanionParentSessionID(path, sessionID string) string {
	if !strings.HasPrefix(sessionID, "agent-") {
		return ""
	}
	parts := splitCleanPath(path)
	for i, part := range parts {
		if part != "subagents" || i == 0 {
			continue
		}
		parent := parts[i-1]
		if parent != "" {
			return parent
		}
	}
	return ""
}

func splitCleanPath(path string) []string {
	clean := filepath.Clean(path)
	var parts []string
	for {
		dir, file := filepath.Split(clean)
		if file != "" {
			parts = append(parts, file)
		}
		next := filepath.Clean(strings.TrimSuffix(dir, string(filepath.Separator)))
		if next == clean || next == "." || next == string(filepath.Separator) || next == "" {
			break
		}
		clean = next
	}
	slices.Reverse(parts)
	return parts
}

func resolveClaudePersistedToolResultsContext(
	ctx context.Context, sessionPath, line string,
	pathResolver func(string) (string, bool), outputs *claudeSavedOutputs,
) (string, error) {
	return resolveClaudePersistedToolResultsWithReader(ctx, sessionPath, line, pathResolver, outputs, outputs.reader())
}

func resolveClaudePersistedToolResultsWithReader(
	ctx context.Context, sessionPath, line string, pathResolver func(string) (string, bool),
	outputs *claudeSavedOutputs, read func(context.Context, string, string) (string, bool, error),
) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if !strings.Contains(line, "persisted-output") &&
		!strings.Contains(line, "persistedOutputPath") {
		return line, nil
	}

	var top map[string]jsontext.Value
	if err := json.Unmarshal([]byte(line), &top); err != nil || top == nil {
		return line, nil //nolint:nilerr // Optional persisted-output enrichment preserves the original transcript on failure.
	}

	var msg map[string]jsontext.Value
	if err := json.Unmarshal(top["message"], &msg); err != nil || msg == nil {
		return line, nil //nolint:nilerr // Optional persisted-output enrichment preserves the original transcript on failure.
	}
	var blocks []jsontext.Value
	if err := json.Unmarshal(msg["content"], &blocks); err != nil {
		return line, nil //nolint:nilerr // Optional persisted-output enrichment preserves the original transcript on failure.
	}

	persistedPath := ""
	var toolUseResult map[string]jsontext.Value
	if err := json.Unmarshal(top["toolUseResult"], &toolUseResult); err == nil {
		_ = json.Unmarshal(toolUseResult["persistedOutputPath"], &persistedPath)
	}
	toolResultCount := countClaudeToolResultBlocks(blocks)

	// A line that cannot be rewritten stays as it was, without the outputs
	// read for it.
	kept := len(outputs.texts)
	unchanged := func() (string, error) {
		outputs.truncate(kept)
		return line, nil
	}
	changed := false
	for i, rawBlock := range blocks {
		var block map[string]jsontext.Value
		if err := json.Unmarshal(rawBlock, &block); err != nil || block == nil {
			continue
		}
		var blockType string
		if err := json.Unmarshal(block["type"], &blockType); err != nil ||
			blockType != "tool_result" {
			continue
		}
		var content string
		if err := json.Unmarshal(block["content"], &content); err != nil {
			continue
		}
		path := persistedOutputPathFromContent(content)
		if path == "" && (toolResultCount == 1 ||
			containsPersistedOutputTag(content)) {
			path = persistedPath
		}
		if path == "" {
			continue
		}
		if pathResolver != nil {
			if resolved, ok := pathResolver(path); ok {
				path = resolved
			}
		}
		output, ok, err := read(ctx, sessionPath, path)
		if err != nil {
			outputs.truncate(kept)
			return "", err
		}
		switch {
		case !ok:
			block[persistedOutputUnresolvedKey] = jsontext.Value("true")
		case !utf8.ValidString(output):
			// The output used to be written into the line as a JSON string,
			// which fails for text that is not UTF-8.
			return unchanged()
		default:
			block[outputs.key] = jsontext.Value(strconv.Itoa(outputs.add(output)))
		}
		rewritten, err := json.Marshal(block, json.Deterministic(true))
		if err != nil {
			return unchanged()
		}
		blocks[i] = rewritten
		changed = true
	}
	if !changed {
		return line, nil
	}

	contentData, err := json.Marshal(blocks)
	if err != nil {
		return unchanged()
	}
	msg["content"] = contentData
	messageData, err := json.Marshal(msg, json.Deterministic(true))
	if err != nil {
		return unchanged()
	}
	top["message"] = messageData
	encoded, err := json.Marshal(top, json.Deterministic(true))
	if err != nil {
		return unchanged()
	}
	return string(encoded), nil
}

// claudeSavedOutputs holds the tool outputs one parse read from side files.
// A resolved tool_result block names its output by index under key, and the
// output reaches the parsed result as the string it was read into. Writing a
// multi-megabyte output into its line as a JSON string, and decoding it back
// out for storage, allocated it twice more.
type claudeSavedOutputs struct {
	// key ends in a random token drawn for this parse, so no block in the
	// transcript can carry it and claim an output.
	key   string
	texts []string
	// index finds an output's place in texts without comparing it with every
	// earlier output.
	index map[string]int
	// sizes holds the size captured for each side file before the parse.
	sizes map[string]int64
}

func newClaudeSavedOutputs() *claudeSavedOutputs {
	return &claudeSavedOutputs{key: persistedOutputIndexKeyPrefix + rand.Text()}
}

// newBoundedClaudeSavedOutputs returns outputs that read each side file no
// further than the size captured for it before the parse. A nil sizes leaves
// reads at the 16 MiB cap.
func newBoundedClaudeSavedOutputs(sizes map[string]int64) *claudeSavedOutputs {
	outputs := newClaudeSavedOutputs()
	outputs.sizes = sizes
	return outputs
}

// reader returns the function that reads a side file for this parse.
func (o *claudeSavedOutputs) reader() func(context.Context, string, string) (string, bool, error) {
	if o == nil || o.sizes == nil {
		return readClaudePersistedToolResultContext
	}
	return func(ctx context.Context, sessionPath, path string) (string, bool, error) {
		return readClaudePersistedToolResultLimit(ctx, sessionPath, path, o.sizes[path])
	}
}

// add returns the index of text. Equal outputs share one index, so two blocks
// that differ only in which file held the same output stay byte-identical, as
// they were when the output was written into the block.
func (o *claudeSavedOutputs) add(text string) int {
	if i, ok := o.index[text]; ok {
		return i
	}
	if o.index == nil {
		o.index = make(map[string]int)
	}
	o.index[text] = len(o.texts)
	o.texts = append(o.texts, text)
	return len(o.texts) - 1
}

func (o *claudeSavedOutputs) truncate(n int) {
	for _, text := range o.texts[n:] {
		delete(o.index, text)
	}
	clear(o.texts[n:])
	o.texts = o.texts[:n]
}

// toolResult is parseToolResult for a block of a line that
// resolveClaudePersistedToolResultsContext may have rewritten.
func (o *claudeSavedOutputs) toolResult(block gjson.Result) (ParsedToolResult, bool) {
	result, ok := parseToolResult(block)
	if !ok || o == nil {
		return result, ok
	}
	index := block.Get(o.key)
	if !index.Exists() {
		return result, true
	}
	text := o.texts[index.Int()]
	if text == "" {
		result.ContentRaw = `""`
	} else {
		result.ContentRaw, result.ContentText = "", text
	}
	result.ContentLength = len(text)
	return result, true
}

func countClaudeToolResultBlocks(blocks []jsontext.Value) int {
	count := 0
	for _, rawBlock := range blocks {
		var block struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(rawBlock, &block) == nil && block.Type == "tool_result" {
			count++
		}
	}
	return count
}

func containsPersistedOutputTag(content string) bool {
	return strings.Contains(content, "<persisted-output>")
}

func persistedOutputPathFromContent(content string) string {
	match := persistedToolResultPathRe.FindStringSubmatch(content)
	if len(match) != 2 {
		return ""
	}
	return strings.TrimSpace(match[1])
}

// ClaudePersistedToolResultSizes estimates sidecar bytes referenced by a
// captured transcript range and returns the size captured for each sidecar
// path, which a later parse of the range must not read past.
func ClaudePersistedToolResultSizes(ctx context.Context, sessionPath string, start, end int64) (int64, map[string]int64, error) {
	var total int64
	sizes := make(map[string]int64)
	outputs := newClaudeSavedOutputs()
	_, _, err := readJSONLFromCounting(ctx, sessionPath, start, end, func(line string) {
		_, _ = resolveClaudePersistedToolResultsWithReader(ctx, sessionPath, line, nil, outputs,
			func(ctx context.Context, sessionPath, path string) (string, bool, error) {
				if !claudeToolResultAllowed(sessionPath, path) {
					return "", false, nil
				}
				total += captureClaudeSidecarSize(sizes, path)
				return "", false, ctx.Err()
			})
	})
	return total, sizes, err
}

// captureClaudeSidecarSize records the capped size of the sidecar at path the
// first time it is seen and returns it, or 0 when it cannot be stat'd.
func captureClaudeSidecarSize(sizes map[string]int64, path string) int64 {
	info, err := os.Stat(path)
	if err != nil {
		return 0
	}
	size := min(max(info.Size(), 0), maxPersistedToolResultSize)
	if _, seen := sizes[path]; !seen {
		sizes[path] = size
	}
	return size
}

func claudeToolResultAllowed(sessionPath, resultPath string) bool {
	if !filepath.IsAbs(resultPath) {
		return false
	}
	for _, dir := range claudeToolResultDirs(sessionPath) {
		if pathWithinDir(filepath.Clean(resultPath), dir) {
			return true
		}
	}
	return false
}

func readClaudePersistedToolResultContext(
	ctx context.Context, sessionPath, resultPath string,
) (string, bool, error) {
	return readClaudePersistedToolResultLimit(ctx, sessionPath, resultPath, maxPersistedToolResultSize)
}

// readClaudePersistedToolResultLimit reads a saved tool output without going
// past limit bytes. An output that outgrew a limit below the 16 MiB cap stays
// unresolved rather than reaching storage truncated.
func readClaudePersistedToolResultLimit(
	ctx context.Context, sessionPath, resultPath string, limit int64,
) (string, bool, error) {
	if err := ctx.Err(); err != nil {
		return "", false, err
	}
	if !claudeToolResultAllowed(sessionPath, resultPath) {
		return "", false, nil
	}
	f, err := os.Open(filepath.Clean(resultPath))
	if err != nil {
		return "", false, nil //nolint:nilerr // Optional persisted-output enrichment preserves the original transcript on failure.
	}
	text, fits, readErr := readPersistedToolResultText(ctx, f, limit, maxPersistedToolResultSize)
	closeErr := f.Close()
	if errors.Is(readErr, context.Canceled) || errors.Is(readErr, context.DeadlineExceeded) {
		return "", false, readErr
	}
	if readErr != nil || closeErr != nil {
		return "", false, nil //nolint:nilerr // Optional persisted-output enrichment preserves the original transcript on failure.
	}
	return text, fits, nil
}

func claudeToolResultDirs(sessionPath string) []string {
	var dirs []string
	sessionDir := filepath.Join(
		filepath.Dir(sessionPath),
		strings.TrimSuffix(filepath.Base(sessionPath), ".jsonl"),
		"tool-results",
	)
	dirs = append(dirs, filepath.Clean(sessionDir))

	clean := filepath.Clean(sessionPath)
	needle := string(filepath.Separator) + "subagents" + string(filepath.Separator)
	if idx := strings.Index(clean, needle); idx > 0 {
		dirs = append(dirs, filepath.Join(clean[:idx], "tool-results"))
	}
	return dirs
}

func pathWithinDir(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	if err != nil {
		return false
	}
	return rel != "." &&
		rel != "" &&
		!strings.HasPrefix(rel, ".."+string(filepath.Separator)) &&
		rel != ".."
}

// claudeEntriesLoop reports whether an entry is its own ancestor. That takes a
// uuid that a later line repeats, or lines that name each other as parent.
func claudeEntriesLoop(entries []dagEntry, children map[string][]int, parents map[string]int) bool {
	var ready []string
	for uuid, n := range parents {
		if n == 0 {
			ready = append(ready, uuid)
		}
	}
	reached := 0
	for ; len(ready) > 0; reached++ {
		uuid := ready[len(ready)-1]
		ready = ready[:len(ready)-1]
		for _, kid := range children[uuid] {
			kidUUID := entries[kid].uuid
			if kidUUID == "" {
				continue
			}
			if parents[kidUUID]--; parents[kidUUID] == 0 {
				ready = append(ready, kidUUID)
			}
		}
	}
	return reached < len(parents)
}

// subtreeBranchWeightsContext preserves historical branch selection weights.
// Non-meta peer records can contribute weight without counting as human turns.
// Meta channel records are counted separately to preserve stored retry ownership.
func subtreeBranchWeightsContext(
	ctx context.Context,
	entries []dagEntry,
	children map[string][]int,
	root int,
) ([]int, []int, error) {
	turns := make([]int, len(entries))
	channel := make([]int, len(entries))
	next := make([]int, len(entries))
	stack := []int{root}
	for visited := 0; len(stack) > 0; visited++ {
		if err := contextErrEvery(ctx, visited); err != nil {
			return nil, nil, err
		}
		current := stack[len(stack)-1]
		kids := children[entries[current].uuid]
		if next[current] < len(kids) {
			kid := kids[next[current]]
			if next[kid] <= len(children[entries[kid].uuid]) {
				stack = append(stack, kid)
				continue
			}
			turns[current] += turns[kid]
			channel[current] += channel[kid]
			next[current]++
			continue
		}
		if contributesClaudeBranchWeight(ctx, entries[current]) {
			turns[current]++
			if gjson.Get(entries[current].line, "isMeta").Bool() {
				channel[current]++
			}
		}
		next[current]++
		stack = stack[:len(stack)-1]
	}
	return turns, channel, ctx.Err()
}

func contributesClaudeBranchWeight(ctx context.Context, entry dagEntry) bool {
	if entry.entryType != "user" ||
		(gjson.Get(entry.line, "isMeta").Bool() &&
			gjson.Get(entry.line, "origin.kind").Str != "channel") ||
		gjson.Get(entry.line, "isCompactSummary").Bool() {
		return false
	}
	content := gjson.Get(entry.line, "message.content")
	text, _, _, _, _, _, _ := ExtractTextContent(ctx, content)
	text, skip := preprocessClaudeUserText(text)
	if skip || strings.TrimSpace(text) == "" {
		return false
	}
	if _, _, remainder, ok := splitClaudeIDEEnvelopePrompt(text); ok {
		if remainder == "" {
			return false
		}
		text = remainder
	}
	return !isClaudeSystemMessage(text)
}

// extractMessages converts dagEntries into ParsedMessages, applying
// the same filtering and content extraction as the original linear
// parser.
func extractMessagesContext(
	ctx context.Context, entries []dagEntry,
) ([]ParsedMessage, time.Time, time.Time, error) {
	var (
		messages  []ParsedMessage
		startedAt time.Time
		endedAt   time.Time
		ordinal   int
	)

	for i, e := range entries {
		if err := contextErrEvery(ctx, i); err != nil {
			return nil, time.Time{}, time.Time{}, err
		}
		if e.hidden {
			continue
		}
		emit := func(msg ParsedMessage) {
			if e.rewound {
				msg.withdraw()
			}
			messages = append(messages, msg)
			ordinal++
		}
		if !e.timestamp.IsZero() {
			if startedAt.IsZero() {
				startedAt = e.timestamp
			}
			endedAt = e.timestamp
		}

		// Detect compact summaries before the user/assistant
		// gates: Claude can emit isCompactSummary=true with
		// either top-level type, and the record must always
		// be persisted as a system boundary regardless.
		if gjson.Get(e.line, "isCompactSummary").Bool() {
			summary := extractCompactSummary(e.line)
			emit(ParsedMessage{
				Ordinal:           ordinal,
				Role:              RoleAssistant,
				Content:           summary,
				Timestamp:         e.timestamp,
				IsSystem:          true,
				ContentLength:     len(summary),
				SourceType:        "system",
				SourceSubtype:     "compact_boundary",
				SourceUUID:        e.uuid,
				SourceParentUUID:  e.parentUuid,
				IsSidechain:       gjson.Get(e.line, "isSidechain").Bool(),
				PromptSource:      strings.Clone(gjson.Get(e.line, "promptSource").Str),
				IsCompactBoundary: true,
			})
			continue
		}

		// Tier 1: skip system-injected user entries.
		if e.entryType == "user" {
			if isHiddenClaudeMeta(e.line) {
				recordClaudeSkill(e, messages)
				continue
			}
		}

		content := gjson.Get(e.line, "message.content")
		text, thinkingText, dialogueText, hasThinking, hasToolUse, tcs, trs := extractTextContent(ctx, content, e.outputs.toolResult)
		originalContent := text
		var images promptImages
		if e.entryType == "user" {
			images = claudePromptImages(content)
		}

		// Convert command/skill invocation XML into readable
		// text (e.g. "/roborev-fix 450"). If the content
		// looks like a command envelope but can't be
		// normalized, skip it to avoid raw XML in transcripts.
		if e.entryType == "user" {
			var skip bool
			text, skip = preprocessClaudeUserText(text)
			if skip {
				continue
			}
		}

		if strings.TrimSpace(text) == "" && len(trs) == 0 && images.empty() {
			if msg, ok := claudeBlankUsageMessage(e, ordinal); ok {
				emit(msg)
			}
			continue
		}

		// Tier 2: promote classifiable system-injected patterns
		// to source_subtype messages; skip unclassified noise
		// (e.g. non-caveat <local-command-*> envelopes). Role
		// stays "user" so role-keyed analytics continue to treat
		// these as inputs, not assistant replies.
		if e.entryType == "user" {
			if subtype := classifyClaudeUserMessage(e.line, text); subtype != "" {
				emit(ParsedMessage{
					Ordinal:          ordinal,
					Role:             RoleUser,
					Content:          text,
					Timestamp:        e.timestamp,
					IsSystem:         true,
					ContentLength:    len(text),
					SourceType:       "system",
					SourceSubtype:    subtype,
					ToolResults:      trs,
					SourceUUID:       e.uuid,
					SourceParentUUID: e.parentUuid,
					IsSidechain:      gjson.Get(e.line, "isSidechain").Bool(),
					PromptSource:     strings.Clone(gjson.Get(e.line, "promptSource").Str),
				})
				continue
			}
			// The VS Code extension sometimes prepends an IDE-context
			// wrapper directly onto a real prompt in the same entry.
			// Split it into a hidden system-metadata message plus the
			// real prompt, so first_message and the visible transcript
			// show only the prompt.
			if subtype, envelope, remainder, ok := splitClaudeIDEEnvelopePrompt(text); ok {
				hidden := claudeIDEEnvelopeMessage(e, ordinal, subtype, envelope)
				if remainder == "" || isClaudeSystemMessage(remainder) {
					// The remainder is discarded, so no visible
					// message remains to carry the entry's tool
					// results; keep them on the hidden envelope row
					// like the standalone classify branch does.
					hidden.ToolResults = trs
				}
				emit(hidden)
				if remainder == "" && images.empty() {
					continue
				}
				text = remainder
			}
			if isClaudeSystemMessage(text) {
				continue
			}
		}

		if e.entryType == "user" && text != originalContent {
			dialogueText = text
		}
		msg := ParsedMessage{
			Ordinal:            ordinal,
			Role:               RoleType(e.entryType),
			Content:            text,
			DialogueText:       new(dialogueText),
			ThinkingText:       thinkingText,
			Timestamp:          e.timestamp,
			HasThinking:        hasThinking,
			HasToolUse:         hasToolUse,
			ContentLength:      len(text),
			ToolCalls:          tcs,
			ToolResults:        trs,
			SourceType:         e.entryType,
			SourceSubtype:      claudeAcceptedPlanSubtype(e),
			SourceUUID:         e.uuid,
			SourceParentUUID:   e.parentUuid,
			IsSidechain:        gjson.Get(e.line, "isSidechain").Bool(),
			PromptSource:       strings.Clone(gjson.Get(e.line, "promptSource").Str),
			claudeSDKOrigin:    claudeSDKPrompt(e.line),
			tokenPresenceKnown: e.entryType == "assistant",

			claudeChannelOrigin: gjson.Get(e.line, "origin.kind").Str == "channel",
		}

		images.appendTo(&msg)
		if e.entryType == "user" && len(trs) == 0 {
			classifyClaudeUserText(&msg, originalContent)
		}

		if e.entryType == "assistant" {
			extractClaudeTokenFields(&msg, e.line)
			msg.StopReason = strings.Clone(gjson.Get(e.line, "message.stop_reason").Str)
		}

		emit(msg)
	}

	webSearchCounts, err := collectClaudeWebSearchCountsContext(ctx, entries)
	if err != nil {
		return nil, time.Time{}, time.Time{}, err
	}
	if err := annotateClaudeWebSearchRequestsContext(
		ctx, messages, webSearchCounts,
	); err != nil {
		return nil, time.Time{}, time.Time{}, err
	}
	return messages, startedAt, endedAt, nil
}

// claudeBlankUsageMessage keeps the token usage of an assistant record
// that renders no transcript text, such as a response whose only block
// is an empty thinking block with an opaque signature. Chunks of one
// response are merged by message.id before extraction, so a record that
// is still blank here is its own response and its usage would otherwise
// be lost. The row is flagged as system so the transcript hides it.
func claudeBlankUsageMessage(e dagEntry, ordinal int) (ParsedMessage, bool) {
	if e.entryType != "assistant" {
		return ParsedMessage{}, false
	}
	msg := ParsedMessage{
		Ordinal:            ordinal,
		Role:               RoleAssistant,
		Timestamp:          e.timestamp,
		IsSystem:           true,
		SourceType:         e.entryType,
		SourceUUID:         e.uuid,
		SourceParentUUID:   e.parentUuid,
		IsSidechain:        gjson.Get(e.line, "isSidechain").Bool(),
		tokenPresenceKnown: true,
	}
	extractClaudeTokenFields(&msg, e.line)
	if msg.ContextTokens == 0 && msg.OutputTokens == 0 {
		return ParsedMessage{}, false
	}
	msg.StopReason = strings.Clone(gjson.Get(e.line, "message.stop_reason").Str)
	return msg, true
}

// extractClaudeTokenFields populates Model, TokenUsage,
// ContextTokens, OutputTokens, ClaudeMessageID, and
// ClaudeRequestID on a ParsedMessage from a Claude JSONL line.
// Used by both full and incremental parsing paths.
func extractClaudeTokenFields(msg *ParsedMessage, line string) {
	msg.Model = strings.Clone(gjson.Get(line, "message.model").String())
	msg.ReasoningEffort = strings.Clone(gjson.Get(line, "effort").Str)
	msg.ClaudeMessageID = strings.Clone(gjson.Get(line, "message.id").String())
	msg.ClaudeRequestID = strings.Clone(gjson.Get(line, "requestId").String())

	extractClaudeUsage(msg, gjson.Get(line, "message.usage"))
}

func extractClaudeUsage(msg *ParsedMessage, usageResult gjson.Result) {
	if usageResult.Exists() {
		if usageResult.Get("speed").String() == "fast" {
			msg.ProviderID = pricing.AnthropicFastProviderID
		}
		msg.TokenUsage = jsontext.Value(usageResult.Raw)
		msg.HasOutputTokens = usageResult.Get("output_tokens").Exists()
		msg.HasContextTokens = usageResult.Get("input_tokens").Exists() ||
			usageResult.Get("cache_creation_input_tokens").Exists() ||
			usageResult.Get("cache_read_input_tokens").Exists()

		input := int(usageResult.Get("input_tokens").Int())
		cacheCreation := int(usageResult.Get(
			"cache_creation_input_tokens",
		).Int())
		cacheRead := int(usageResult.Get(
			"cache_read_input_tokens",
		).Int())
		msg.OutputTokens = int(usageResult.Get(
			"output_tokens",
		).Int())
		msg.ContextTokens = input + cacheCreation + cacheRead
	}
}

// annotateSubagentSessionsContext sets SubagentSessionID on tool calls
// whose ToolUseID appears in the subagentMap. Only tool calls that
// represent subagent invocations (category "Task" or name containing
// "subagent") are annotated.
func annotateSubagentSessionsContext(
	ctx context.Context,
	messages []ParsedMessage,
	subagentMap map[string]string,
) error {
	if len(subagentMap) == 0 {
		return ctx.Err()
	}
	for i := range messages {
		if err := contextErrEvery(ctx, i); err != nil {
			return err
		}
		for j := range messages[i].ToolCalls {
			tc := &messages[i].ToolCalls[j]
			if tc.ToolUseID == "" {
				continue
			}
			if sid, ok := subagentMap[tc.ToolUseID]; ok {
				if tc.Category == "Task" ||
					strings.Contains(tc.ToolName, "subagent") {
					tc.SubagentSessionID = sid
				}
			}
		}
	}
	return ctx.Err()
}

// extractTimestamp parses the timestamp from a JSONL line,
// checking both top-level and snapshot timestamps.
func extractTimestamp(line string) time.Time {
	tsStr := gjson.Get(line, "timestamp").Str
	ts := parseTimestamp(tsStr)
	if ts.IsZero() {
		snapTsStr := gjson.Get(line, "snapshot.timestamp").Str
		ts = parseTimestamp(snapTsStr)
		if ts.IsZero() {
			if tsStr != "" {
				logParseError(tsStr)
			} else if snapTsStr != "" {
				logParseError(snapTsStr)
			}
		}
	}
	return ts
}

func extractTimestampBytes(line []byte) time.Time {
	tsStr := gjson.GetBytes(line, "timestamp").Str
	ts := parseTimestamp(tsStr)
	if ts.IsZero() {
		snapTsStr := gjson.GetBytes(line, "snapshot.timestamp").Str
		ts = parseTimestamp(snapTsStr)
		if ts.IsZero() {
			if tsStr != "" {
				logParseError(tsStr)
			} else if snapTsStr != "" {
				logParseError(snapTsStr)
			}
		}
	}
	return ts
}

// earlierTime returns the earlier of two times, ignoring zero values.
func earlierTime(a, b time.Time) time.Time {
	if a.IsZero() {
		return b
	}
	if b.IsZero() {
		return a
	}
	if a.Before(b) {
		return a
	}
	return b
}

// laterTime returns the later of two times, ignoring zero values.
func laterTime(a, b time.Time) time.Time {
	if a.IsZero() {
		return b
	}
	if b.IsZero() {
		return a
	}
	if a.After(b) {
		return a
	}
	return b
}

// ExtractClaudeProjectHints reads project-identifying metadata
// from a Claude Code JSONL session file.
func ExtractClaudeProjectHints(
	path string,
) (cwd, gitBranch string) {
	f, err := os.Open(path)
	if err != nil {
		return "", ""
	}
	defer f.Close()

	lr := newLineReader(f, maxLineSize)
	defer releaseLineReader(lr)

	// A session with no git branch is read to the end, so borrow each line
	// from the reader. gjson's byte lookups copy only the value they return.
	for {
		line, ok := lr.nextBytes()
		if !ok {
			break
		}
		if !gjson.ValidBytes(line) {
			continue
		}
		if gjson.GetBytes(line, "type").Str == "user" {
			if cwd == "" {
				cwd = gjson.GetBytes(line, "cwd").Str
			}
			if gitBranch == "" {
				gitBranch = gjson.GetBytes(line, "gitBranch").Str
			}
			if cwd != "" && gitBranch != "" {
				return cwd, gitBranch
			}
		}
	}
	if err := lr.Err(); err != nil {
		log.Printf("reading hints from %s: %v", path, err)
	}
	return cwd, gitBranch
}

// ExtractCwdFromSession reads the first cwd field from a Claude
// Code JSONL session file.
func ExtractCwdFromSession(path string) string {
	cwd, _ := ExtractClaudeProjectHints(path)
	return cwd
}

func truncate(s string, maxLen int) string {
	return stringutil.TruncateRunes(strings.TrimSpace(s), maxLen, "...")
}

// claudePRLink decodes a Claude Code pr-link record:
//
//	{"type":"pr-link","prNumber":123,
//	 "prUrl":"https://github.com/owner/repo/pull/123",
//	 "prRepository":"owner/repo","timestamp":"..."}
func claudePRLink(line []byte) (PRLink, bool) {
	return NewPRLink(
		gjson.GetBytes(line, "prUrl").Str,
		gjson.GetBytes(line, "prRepository").Str,
		int(gjson.GetBytes(line, "prNumber").Int()),
	)
}

// extractRenameName returns the argument of a Claude Code /rename
// command envelope. The bool is true when content is a /rename
// invocation (including an empty argument, which clears the name) and
// false for any other command or non-command content.
func extractRenameName(content string) (string, bool) {
	m := xmlCmdNameRe.FindStringSubmatch(content)
	if m == nil {
		return "", false
	}
	name := strings.TrimPrefix(strings.TrimSpace(m[1]), "/")
	if name != "rename" {
		return "", false
	}
	args := ""
	if am := xmlCmdArgsRe.FindStringSubmatch(content); am != nil {
		args = strings.TrimSpace(am[1])
	}
	return args, true
}

// extractCommandText detects Claude Code command/skill invocation
// messages and returns a human-readable representation like
// "/skill-name args". Only matches messages whose trimmed content
// starts with <command-message> or <command-name> (the standard
// envelope format), so user messages that merely mention these
// tags in prose are not affected.
// Returns ("", false) if the content is not a command message.
func extractCommandText(content string) (string, bool) {
	trimmed := strings.TrimLeftFunc(content, func(r rune) bool {
		return r == '\uFEFF' || unicode.IsSpace(r)
	})
	if !strings.HasPrefix(trimmed, "<command-message>") &&
		!strings.HasPrefix(trimmed, "<command-name>") {
		return "", false
	}
	// Verify the content is purely command XML tags with no
	// trailing prose — strip all known tags and check the
	// remainder is whitespace-only.
	stripped := xmlCmdStripRe.ReplaceAllString(trimmed, "")
	if strings.TrimSpace(stripped) != "" {
		return "", false
	}
	m := xmlCmdNameRe.FindStringSubmatch(content)
	if m == nil {
		// Bare <command-message> without <command-name>: extract
		// the command-message value as a fallback.
		if cm := xmlCmdMsgRe.FindStringSubmatch(content); cm != nil {
			return "/" + cm[1], true
		}
		return "", false
	}
	name := m[1]
	// Ensure the name starts with "/" for display.
	if !strings.HasPrefix(name, "/") {
		name = "/" + name
	}
	args := ""
	if am := xmlCmdArgsRe.FindStringSubmatch(content); am != nil {
		args = strings.TrimSpace(am[1])
	}
	if args != "" {
		return name + " " + args, true
	}
	return name, true
}

// PromptText returns the text a user typed in a stored message. Some sources,
// such as sessions imported into Codex, keep Claude Code command envelopes in
// the transcript. A command envelope becomes "/name args", leading system
// reminders are dropped, and a message that is only another control wrapper,
// such as command output, becomes empty.
func PromptText(content string) string {
	text, _ := SplitUserImageLines(content)
	text, skip := preprocessClaudeUserText(text)
	if skip {
		return ""
	}
	trimmed := strings.TrimSpace(text)
	if end, ok := codexControlWrapperEnd(trimmed); ok && end == len(trimmed) {
		return ""
	}
	return text
}

func preprocessClaudeUserText(content string) (string, bool) {
	trimmed := trimClaudeSystemMessagePrefix(content)
	remainder, stripped := stripLeadingClaudeSystemReminderBlocks(trimmed)
	if stripped && remainder != "" {
		trimmed = remainder
	}
	if cmdText, ok := extractCommandText(trimmed); ok {
		return cmdText, false
	}
	if isCommandEnvelope(trimmed) {
		return "", true
	}
	if stripped && remainder == "" {
		return content, false
	}
	if !stripped {
		return content, false
	}
	return trimmed, false
}

// isCommandEnvelope returns true if the content is a pure
// command XML envelope (starts with a command tag and contains
// nothing but command tags and whitespace). Used as a fallback
// to skip messages that look like command envelopes but couldn't
// be normalized by extractCommandText.
func isCommandEnvelope(content string) bool {
	trimmed := strings.TrimLeftFunc(content, func(r rune) bool {
		return r == '\uFEFF' || unicode.IsSpace(r)
	})
	if !strings.HasPrefix(trimmed, "<command-message>") &&
		!strings.HasPrefix(trimmed, "<command-name>") {
		return false
	}
	stripped := xmlCmdStripRe.ReplaceAllString(trimmed, "")
	return strings.TrimSpace(stripped) == ""
}

// IsSkippablePreviewCommand returns true when content is a Claude
// Code slash command (e.g. /login, /plan, /roborev-fix). Detection
// is generic: the trimmed content must start with "/" followed by one
// or more letters, digits, hyphens, or underscores, then either end
// or be followed by whitespace. Hyphens and underscores are included
// because command envelopes normalise to names like /skill-name.
// File-path references like "/usr/local/bin gives an error" are not
// skipped because the embedded "/" terminates the match.
func IsSkippablePreviewCommand(content string) bool {
	trimmed := strings.TrimSpace(content)
	if !strings.HasPrefix(trimmed, "/") {
		return false
	}
	rest := trimmed[1:]
	i := 0
	for i < len(rest) {
		r, size := utf8.DecodeRuneInString(rest[i:])
		if unicode.IsSpace(r) {
			return i > 0
		}
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '-' && r != '_' {
			// Any other character (e.g. another "/") means this is not
			// a plain slash command.
			return false
		}
		i += size
	}
	return i > 0
}

// firstMessageAndUserCountContext returns the preview string and the
// total number of real (non-system) user turns. The preview skips
// Claude Code slash commands (e.g. /login, /plan, /clear) so
// sessions that begin with a command still show a meaningful
// preview; the user count always reflects every non-system user
// turn, including skipped commands.
func firstMessageAndUserCountContext(
	ctx context.Context, messages []ParsedMessage,
) (string, int, error) {
	firstMsg := ""
	userCount := 0
	for i, m := range messages {
		if err := contextErrEvery(ctx, i); err != nil {
			return "", 0, err
		}
		if !isRealClaudeUserMessage(m) {
			continue
		}
		userCount++
		preview, _ := SplitUserImageLines(m.Content)
		if firstMsg == "" && !IsSkippablePreviewCommand(preview) {
			if m.claudeChannelOrigin {
				preview = claudeChannelPreview(preview)
			}
			firstMsg = truncate(
				strings.ReplaceAll(preview, "\n", " "), 300,
			)
		}
	}
	return firstMsg, userCount, ctx.Err()
}

// claudeChannelPreview parses opening tags only: channel bodies are user text,
// so XML characters in a question must remain literal.
func claudeChannelPreview(text string) string {
	remaining := strings.TrimSpace(text)
	var bodies []string
	for remaining != "" {
		decoder := xml.NewDecoder(strings.NewReader(remaining))
		token, err := decoder.Token()
		opening, ok := token.(xml.StartElement)
		if err != nil || !ok || opening.Name.Local != "channel" || opening.Name.Space != "" {
			return text
		}
		body, tail, ok := strings.Cut(remaining[decoder.InputOffset():], "</channel>")
		if !ok {
			return text
		}
		bodies = append(bodies, strings.TrimSpace(body))
		remaining = strings.TrimSpace(tail)
	}
	return strings.Join(bodies, " ")
}

func wrappedText(text, tag string) (string, bool) {
	body, ok := strings.CutPrefix(strings.TrimSpace(text), "<"+tag+">")
	if !ok {
		return "", false
	}
	body, ok = strings.CutSuffix(body, "</"+tag+">")
	return strings.TrimSpace(body), ok
}

func isClaudeLocalCommand(content string) bool {
	text, _ := stripLeadingClaudeSystemReminderBlocks(content)
	if _, _, remainder, ok := splitLeadingClaudeIDEEnvelope(text); ok {
		text = remainder
	}
	text = strings.TrimSpace(text)
	// Skill prompts put command-message first and expect a reply.
	if strings.HasPrefix(text, "<command-name>") {
		return isCommandEnvelope(text)
	}
	body, ok := wrappedText(text, "bash-input")
	return ok && !strings.Contains(body, "</bash-input>")
}

func classifyClaudeUserText(msg *ParsedMessage, originalContent string) {
	text := strings.TrimSpace(msg.Content)
	_, stdout := wrappedText(text, "bash-stdout")
	_, stderr := wrappedText(text, "bash-stderr")
	before, after, combined := strings.Cut(text, "</bash-stdout><bash-stderr>")
	if stdout || stderr || (combined && strings.HasPrefix(before, "<bash-stdout>") && strings.HasSuffix(after, "</bash-stderr>")) {
		msg.Role, msg.IsSystem = RoleTool, false
		msg.SourceSubtype = SourceSubtypeToolResult
	} else if isClaudeLocalCommand(originalContent) {
		msg.SourceSubtype = SourceSubtypeLocalCommand
	} else if isHarnessMessage(msg.Content) {
		msg.SourceSubtype = SourceSubtypeHarnessMessage
	}
}

func isRealClaudeUserMessage(m ParsedMessage) bool {
	return !m.IsSystem && m.Role == RoleUser && m.Content != ""
}

// isUsageProbeSession reports whether a parsed session's only real
// user turn(s) are the /usage command — a content-free usage probe
// (for example CodexBar's ClaudeProbe, which runs `claude /usage` to
// read usage stats) with no actual prompt. Such sessions carry no
// conversational content and are skipped during parsing. The notion
// of a real user turn mirrors firstMessageAndUserCountContext: non-system,
// role=user, non-empty content. Peer messages and withdrawn turns prevent exclusion without
// counting as real user turns.
func isUsageProbeSession(messages []ParsedMessage) bool {
	sawUsage := false
	for _, m := range messages {
		if m.SourceSubtype == "peer_message" || m.SourceSubtype == SourceSubtypeWithdrawn {
			return false
		}
		if !isRealClaudeUserMessage(m) {
			continue
		}
		if strings.TrimSpace(m.Content) != "/usage" {
			return false
		}
		sawUsage = true
	}
	return sawUsage
}

// fileEndsWithNewline returns true when the byte at size-1
// is '\n'. Used to distinguish a fully-flushed final line
// from a truncated write. Empty files return true (no
// dangling content).
func fileEndsWithNewline(f *os.File, size int64) bool {
	if size <= 0 {
		return true
	}
	var b [1]byte
	if _, err := f.ReadAt(b[:], size-1); err != nil {
		return false
	}
	return b[0] == '\n'
}

// extractCompactSummary extracts text from a Claude compact
// summary JSONL entry. Content is usually an array of content
// blocks in message.content, but Claude also emits compact
// summaries with content as a plain string — handle both.
func extractCompactSummary(line string) string {
	content := gjson.Get(line, "message.content")
	if content.IsArray() {
		var parts []string
		content.ForEach(func(_, v gjson.Result) bool {
			if v.Get("type").Str == "text" {
				parts = append(parts, v.Get("text").Str)
			}
			return true
		})
		return strings.Join(parts, "\n")
	}
	return content.Str
}

func classifyClaudeUserMessage(line, content string) string {
	if gjson.Get(line, "origin.kind").Str == "peer" {
		return "peer_message"
	}
	return classifyClaudeSystemMessage(content)
}

// classifyClaudeSystemMessage inspects a user-entry content string and
// returns the matched system subtype (e.g. "continuation", "resume"),
// or "" if the content is an ordinary user message.
//
// Non-caveat <local-command-*> envelopes (stdout/stderr surrounds for
// local command output) are treated as regular noise and return "";
// only the caveat variant is a semantic "resume" marker.
func classifyClaudeSystemMessage(content string) string {
	trimmed := trimClaudeSystemMessagePrefix(content)
	switch {
	case strings.HasPrefix(trimmed, "This session is being continued"):
		return "continuation"
	case strings.HasPrefix(trimmed, "<local-command-caveat>"):
		return "resume"
	case strings.HasPrefix(trimmed, "[Request interrupted"):
		return "interrupted"
	case strings.HasPrefix(trimmed, "<task-notification>"):
		return "task_notification"
	case strings.HasPrefix(trimmed, "<cross-session-message"):
		// Another Claude Code session sent this message. Claude Code
		// persists it as a queued_command whose prompt keeps the
		// sender attributes in this wrapper.
		return "peer_message"
	case strings.HasPrefix(trimmed, "Stop hook feedback:"):
		return "stop_hook"
	case strings.HasPrefix(trimmed, "<system-reminder>"):
		remainder, stripped := stripLeadingClaudeSystemReminderBlocks(trimmed)
		if !stripped {
			return ""
		}
		if remainder != "" {
			return ""
		}
		return "system_reminder"
	case isStandaloneClaudeTaggedMessage(trimmed, "ide_opened_file"):
		return "ide_opened_file"
	case isStandaloneClaudeTaggedMessage(trimmed, "ide_selection"):
		return "ide_selection"
	}
	return ""
}

func isStandaloneClaudeTaggedMessage(content, tag string) bool {
	trimmed := strings.TrimSpace(content)
	openTag := "<" + tag + ">"
	closeTag := "</" + tag + ">"
	if !strings.HasPrefix(trimmed, openTag) ||
		!strings.HasSuffix(trimmed, closeTag) {
		return false
	}

	afterOpen := trimmed[len(openTag):]
	return strings.Index(afterOpen, closeTag) ==
		len(afterOpen)-len(closeTag)
}

// claudeIDEEnvelopeTags are the VS Code extension's IDE-context
// wrapper tags: standalone messages using these are already
// promoted to hidden system metadata by classifyClaudeSystemMessage.
// splitLeadingClaudeIDEEnvelope handles the remaining case where the
// extension prepends one of these wrappers directly onto a real
// prompt in the same user entry.
var claudeIDEEnvelopeTags = [...]string{"ide_opened_file", "ide_selection"}

// claudeIDEEnvelopeSourceUUID derives a distinct source UUID for the
// synthetic hidden message a split envelope becomes. The real prompt
// keeps the entry's own uuid: pins and Recall evidence resolve source
// UUIDs and require them to be unique per session, so the two rows
// produced from one entry must not share an identity. An empty entry
// uuid stays empty rather than becoming a shared non-empty value.
func claudeIDEEnvelopeSourceUUID(entryUUID string) string {
	if entryUUID == "" {
		return ""
	}
	return entryUUID + ":ide-context"
}

// splitLeadingClaudeIDEEnvelope detects a well-formed IDE-context
// envelope at the very start of content that is followed by
// additional real prompt text, and separates the two. The standalone
// case (envelope with nothing else) is left alone here; that is
// handled by classifyClaudeSystemMessage so the whole message
// promotes to system metadata.
//
// Splitting keeps the envelope recorded as hidden system metadata
// (same subtype as the standalone case) while letting first_message
// and the visible transcript show only the real prompt that follows,
// instead of raw IDE-context markup.
// splitClaudeIDEEnvelopePrompt splits a leading IDE-context envelope
// off a user entry's text and re-runs the revealed remainder through
// the same command/system-reminder preprocessing a bare prompt gets,
// so command XML normalizes (e.g. "/clear") instead of surfacing raw
// markup in first_message. A remainder that preprocessing skips or
// empties comes back as "": the entry carries no visible prompt.
func splitClaudeIDEEnvelopePrompt(
	text string,
) (subtype, envelope, remainder string, ok bool) {
	subtype, envelope, remainder, ok = splitLeadingClaudeIDEEnvelope(text)
	if !ok {
		return "", "", "", false
	}
	remainder, skip := preprocessClaudeUserText(remainder)
	if skip || strings.TrimSpace(remainder) == "" {
		return subtype, envelope, "", true
	}
	return subtype, envelope, remainder, true
}

// claudeIDEEnvelopeMessage builds the hidden system-metadata message a
// split envelope becomes. Role stays "user" so role-keyed analytics
// treat it as input, matching the standalone classify branch.
func claudeIDEEnvelopeMessage(
	e dagEntry, ordinal int, subtype, envelope string,
) ParsedMessage {
	return ParsedMessage{
		Ordinal:          ordinal,
		Role:             RoleUser,
		Content:          envelope,
		Timestamp:        e.timestamp,
		IsSystem:         true,
		ContentLength:    len(envelope),
		SourceType:       "system",
		SourceSubtype:    subtype,
		SourceUUID:       claudeIDEEnvelopeSourceUUID(e.uuid),
		SourceParentUUID: e.parentUuid,
		IsSidechain:      gjson.Get(e.line, "isSidechain").Bool(),
	}
}

func splitLeadingClaudeIDEEnvelope(
	content string,
) (subtype, envelope, remainder string, ok bool) {
	trimmed := trimClaudeSystemMessagePrefix(content)
	for _, tag := range claudeIDEEnvelopeTags {
		openTag := "<" + tag + ">"
		closeTag := "</" + tag + ">"
		if !strings.HasPrefix(trimmed, openTag) {
			continue
		}
		closeIdx := strings.Index(trimmed, closeTag)
		if closeIdx < 0 {
			continue
		}
		envelopeEnd := closeIdx + len(closeTag)
		rest := strings.TrimSpace(trimmed[envelopeEnd:])
		if rest == "" {
			// Standalone: classifyClaudeSystemMessage handles this.
			continue
		}
		return tag, trimmed[:envelopeEnd], rest, true
	}
	return "", "", "", false
}

func stripLeadingClaudeSystemReminderContent(content string) string {
	trimmed := trimClaudeSystemMessagePrefix(content)
	remainder, stripped := stripLeadingClaudeSystemReminderBlocks(trimmed)
	if stripped && remainder != "" {
		return remainder
	}
	return content
}

func stripLeadingClaudeSystemReminderBlocks(content string) (string, bool) {
	rest := trimClaudeSystemMessagePrefix(content)
	stripped := false
	for strings.HasPrefix(rest, "<system-reminder>") {
		closeIdx := strings.Index(rest, "</system-reminder>")
		if closeIdx < 0 {
			return "", false
		}
		rest = trimClaudeSystemMessagePrefix(
			rest[closeIdx+len("</system-reminder>"):],
		)
		stripped = true
	}
	return rest, stripped
}

func trimClaudeSystemMessagePrefix(content string) string {
	return strings.TrimLeftFunc(content, func(r rune) bool {
		return r == '\uFEFF' || unicode.IsSpace(r)
	})
}

// isClaudeSystemMessage returns true if the content matches
// a known system-injected user message pattern.
func isClaudeSystemMessage(content string) bool {
	trimmed := trimClaudeSystemMessagePrefix(content)
	if classifyClaudeSystemMessage(trimmed) != "" {
		return true
	}
	return strings.HasPrefix(trimmed, "<local-command-")
}
