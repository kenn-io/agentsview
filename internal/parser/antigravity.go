package parser

import (
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	_ "github.com/mattn/go-sqlite3"
)

// Antigravity IDE sessions live under ~/.gemini/antigravity/:
//
//   conversations/<uuid>.db        SQLite, one per session
//   annotations/<uuid>.pbtxt       last_user_view_time + flags
//   brain/<uuid>/*.md(+.json)      plaintext task/plan artifacts
//   implicit/<uuid>.pb             encrypted (handled like CLI)
//
// We treat the .db as the canonical session file (like Gemini's
// per-session JSON). Each row of `steps` becomes one ParsedMessage.

const antigravityIDPrefix = "antigravity:"

// AntigravityFileInfo returns the effective file info for an IDE
// session .db, combining the main file with its -wal sidecar,
// the annotations/<id>.pbtxt sidecar, and the brain/<id> artifacts
// the parse renders as messages. WAL-only commits and annotation or
// brain updates do not touch the main file, so skip checks and
// persisted file metadata must use this composite or live sessions
// never reparse. The -shm index is left out; see
// sqliteDBJournalSuffixes.
func AntigravityFileInfo(path string) (os.FileInfo, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	return antigravityCLICombinedFileInfo(
		info,
		antigravityIDECompanionPaths(path)...,
	), nil
}

func antigravityIDECompanionPaths(path string) []string {
	if _, _, ok := antigravityBrainTranscriptConversation(path); ok {
		// A brain transcript standing as its own session has no companions:
		// it is the whole of what that session is parsed from.
		return nil
	}
	id := strings.TrimSuffix(filepath.Base(path), ".db")
	root := filepath.Dir(filepath.Dir(path))
	companions := []string{
		// No "-shm": the parse's own read-only open rewrites that index,
		// so including it made every parse schedule the next one.
		// Committed writes land in the main file or the -wal.
		path + "-wal",
		filepath.Join(root, "annotations", id+".pbtxt"),
		// The agy-reader trajectory sidecar is a transcript source for
		// IDE sessions too (see parseSession), so a sidecar write must
		// change the fingerprint even when the database files themselves
		// are untouched.
		strings.TrimSuffix(path, ".db") + ".trajectory.json",
		// The brain transcript is folded into this session's messages (see
		// parseSession), so a transcript write must reparse the session even
		// when the database files are untouched.
		antigravityBrainTranscriptPath(root, id),
	}
	return append(companions, antigravityBrainCompanions(
		filepath.Join(root, "brain", id),
	)...)
}

// parseSession parses one IDE session DB. It is owned by the
// antigravityProvider; the package-level ParseAntigravitySession
// entrypoint was folded onto the provider.
func (p *antigravityProvider) parseSession(ctx context.Context,
	path, project, machine string,
) (*ParsedSession, []ParsedMessage, []ParsedUsageEvent, error) {
	if _, id, ok := antigravityBrainTranscriptConversation(path); ok {
		// A conversation with no database of its own: the brain's
		// plaintext transcript is the session. It carries no token usage.
		sess, msgs, err := parseAntigravityBrainTranscriptSession(
			path, id, project, machine,
		)
		return sess, msgs, nil, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("stat %s: %w", path, err)
	}
	id := strings.TrimSuffix(filepath.Base(path), ".db")
	if !IsValidSessionID(id) {
		return nil, nil, nil, fmt.Errorf(
			"invalid Antigravity IDE session filename: %s", path,
		)
	}
	root := filepath.Dir(filepath.Dir(path))

	// Open read-only (falling back to immutable=1 when a checkpointed WAL DB
	// lives on a read-only mount without a .db-shm file).
	dbResult, err := loadAntigravityCLIDBSteps(ctx, path)
	sourceVersion := dbResult.sourceVersion
	if err != nil {
		// Fail closed on an unreadable steps table, deliberately: a
		// covering sidecar cannot rescue an unreadable DB because
		// coverage is unprovable without the DB's raw step count (a
		// displayable sidecar may lag a live session), and this
		// provider force-replaces on success (the engine's
		// shouldReplaceFullParseMessages plus the unconditional
		// ForceReplace outcome), so any rescue would risk overwriting a
		// previously complete stored transcript with a stale sidecar
		// (roborev jobs 1982 and 2112, both high). Safe rescue needs
		// engine-level no-clobber support, tracked separately. The
		// parse error preserves stored data and the engine retries
		// failed files.
		return nil, nil, nil, err
	}
	// The brain transcript fills steps the database left empty. A read error
	// matters only when the transcript must stand in for the database, so it
	// is held until then.
	brainPath := antigravityBrainTranscriptPath(root, id)
	brainEntries, brainErr := readAntigravityBrainTranscript(brainPath)
	if os.IsNotExist(brainErr) {
		brainErr = nil
	}
	// Fills patch gaps in a database that decodes; a database that yields
	// nothing of its own is replaced by a copy below instead.
	dbOK := hasDisplayableAntigravityCLITrajectoryMessage(dbResult.messages)
	if dbOK && brainErr == nil {
		dbResult = fillAntigravityDBStepsFromBrain(dbResult, brainEntries)
	}
	messages := dbResult.messages
	// gen_metadata token usage describes the session's actual
	// consumption no matter which transcript source wins below. The
	// trajectory sidecar also extracts generatorMetadata usage, but the
	// .db gen_metadata events win and sidecar events only fill the gap
	// (missing gen_metadata table) so the same generation is never
	// counted twice -- mirroring the CLI path's merge behavior.
	usageEvents := dbResult.usageEvents
	hasGenMetadata := dbResult.hasGenMetadata
	// TranscriptFidelity is left empty (treated as full) for the database
	// decode, matching prior IDE behavior; a covering sidecar sets it to
	// TranscriptFidelityFull explicitly below.
	transcriptFidelity := ""

	// The database decodes by its schema and wins whenever it yields a
	// transcript, with steps it left empty already filled from the brain
	// transcript. The agy-reader trajectory sidecar wins instead when it
	// covers every database step and the database yields nothing or holds
	// steps that neither could read, so a sidecar lagging behind a live
	// session is never stored.
	sidecarPath := strings.TrimSuffix(path, ".db") + ".trajectory.json"
	tRes, tErr := parseAntigravityCLITrajectory(
		sidecarPath, dbResult.executors,
	)
	sidecarOK := tErr == nil &&
		hasDisplayableAntigravityCLITrajectoryMessage(tRes.messages)
	sidecarCovers := dbResult.rawStepCount == 0 ||
		tRes.rawSteps >= dbResult.rawStepCount
	sidecarWins := sidecarOK && sidecarCovers &&
		(!dbOK || dbResult.unreadSteps() > 0)
	if sidecarWins {
		messages = tRes.messages
		transcriptFidelity = TranscriptFidelityFull
	} else if dbResult.lostSteps() > 0 && (dbOK || !antigravityBrainTranscriptCoversDB(
		renderAntigravityBrainTranscriptSteps(brainEntries), dbResult.steps,
	)) {
		// Content Antigravity cleared is missing and nothing supplied it,
		// for example because the brain transcript is unreadable or, for a
		// database that yields nothing of its own, absent or incomplete. This
		// provider force-replaces stored messages and has no retry status,
		// so fail the parse, as for an unreadable database: stored history
		// keeps the content and the engine retries until a copy supplies it.
		// Steps no reader knows are not waited for; they stay out.
		return nil, nil, nil, fmt.Errorf(
			"antigravity session %s: %d cleared steps have no source for their content",
			id, dbResult.lostSteps(),
		)
	}
	// Coverage gates usage just like the transcript: a lagging sidecar
	// carries only the generations it has seen, so persisting those would
	// underreport totals on a row that looks current. sidecarCovers stays
	// true when the DB offers no coverage signal (zero rows), so gap-fill
	// still applies there.
	if len(usageEvents) == 0 && tErr == nil && sidecarCovers {
		usageEvents = tRes.usageEvents
	}

	messages = append(messages,
		collectAntigravityBrainMessages(
			filepath.Join(root, "brain", id),
		)...,
	)
	// The brain's own transcript of this conversation is a lossy copy of the
	// database. It is read only when neither the database nor the sidecar
	// yielded a transcript, and is folded in here rather than stored as a
	// second session so one conversation stays one session.
	if !dbOK && !sidecarWins {
		if brainErr != nil {
			return nil, nil, nil, brainErr
		}
		for _, step := range renderAntigravityBrainTranscriptSteps(brainEntries) {
			messages = append(messages, step.msg)
		}
	}

	sort.SliceStable(messages, func(i, j int) bool {
		return messages[i].Timestamp.Before(messages[j].Timestamp)
	})
	for i := range messages {
		messages[i].Ordinal = i
	}

	var firstMessage string
	var userCount int
	var startedAt, endedAt time.Time
	for _, m := range messages {
		if isAntigravityUserTurn(m) {
			userCount++
			if firstMessage == "" && m.Content != "" {
				firstMessage = truncate(
					strings.ReplaceAll(m.Content, "\n", " "),
					300,
				)
			}
		}
		if !m.Timestamp.IsZero() {
			if startedAt.IsZero() || m.Timestamp.Before(startedAt) {
				startedAt = m.Timestamp
			}
			if m.Timestamp.After(endedAt) {
				endedAt = m.Timestamp
			}
		}
	}
	if ann := readAntigravityAnnotation(
		filepath.Join(root, "annotations", id+".pbtxt"),
	); !ann.IsZero() && ann.After(endedAt) {
		endedAt = ann
	}
	if startedAt.IsZero() {
		startedAt = info.ModTime()
	}
	if endedAt.IsZero() {
		endedAt = info.ModTime()
	}

	var size int64
	var mtime int64
	if effInfo, statErr := AntigravityFileInfo(path); statErr == nil {
		size = effInfo.Size()
		mtime = effInfo.ModTime().UnixNano()
	} else {
		size = info.Size()
		mtime = info.ModTime().UnixNano()
	}

	sess := &ParsedSession{
		ID:                 antigravityIDPrefix + id,
		Project:            project,
		Machine:            machine,
		Agent:              AgentAntigravity,
		FirstMessage:       firstMessage,
		StartedAt:          startedAt,
		EndedAt:            endedAt,
		MessageCount:       len(messages),
		UserMessageCount:   userCount,
		SourceVersion:      sourceVersion,
		TranscriptFidelity: transcriptFidelity,
		File: FileInfo{
			Path:  path,
			Size:  size,
			Mtime: mtime,
		},
	}
	accumulateMessageTokenUsage(sess, messages)
	applyUsageEventTokenTotals(sess, usageEvents)
	// gen_metadata rows with zero decoded usage events flag a possible
	// token-block wire-format change. Derived from the final usageEvents.
	sess.GenMetadataWithoutUsage = hasGenMetadata && len(usageEvents) == 0
	for i := range usageEvents {
		usageEvents[i].SessionID = sess.ID
	}
	if len(messages) == 0 {
		// Usage events still flow for message-less parses (e.g. an
		// undecodable DB with gen_metadata) so daily usage analytics
		// match the event-derived session totals stamped above.
		return sess, nil, usageEvents, nil
	}
	return sess, messages, usageEvents, nil
}

type antigravityStepLoadResult struct {
	messages []ParsedMessage
	steps    []antigravityLoadedStep
	// metadataSteps carry gen_metadata usage for output steps the steps
	// table has not written yet, so a brain transcript entry at that index
	// can still claim the generation's model and tokens.
	metadataSteps         []antigravityLoadedStep
	usageEvents           []ParsedUsageEvent
	usageEventStepIndices []int
	// executors is retained for preferred trajectory sidecars so their
	// generatorMetadata uses the same range-qualified model attribution as
	// SQLite gen_metadata.
	executors    []antigravityExecutorMetadata
	rawStepCount int
	// hasGenMetadata reports whether the steps DB carried a non-empty
	// gen_metadata table. Paired with an empty usageEvents slice it flags a
	// session whose gen_metadata rows failed to decode into usage -- an early
	// warning that a newer agy build changed the token-block wire format.
	hasGenMetadata bool
	// sourceVersion is the schema-fingerprint label of the .db, set by the
	// CLI loader while the DB is open. The IDE path computes it directly
	// from its own handle via antigravitySourceVersion, so both classify
	// identically.
	sourceVersion string
}

type antigravityStepKind int

const (
	antigravityStepKindUserInput       antigravityStepKind = 14
	antigravityStepKindPlannerResponse antigravityStepKind = 15
)

// These field numbers come from the FileDescriptorProto records embedded in
// the official Antigravity CLI 1.1.16 Go binary. Keep the identifiers aligned
// with the producer's protobuf names so the parser does not turn schema paths
// back into anonymous numeric guesses.
const (
	agCortexStepGeneratorMetadataChatModelField   = 1
	agCortexStepGeneratorMetadataStepIndicesField = 2

	agChatModelMetadataUsageField            = 4
	agChatModelMetadataResponseModelField    = 19
	agChatModelMetadataModelDisplayNameField = 21

	agModelUsageStatsModelField            = 1
	agModelUsageStatsInputTokensField      = 2
	agModelUsageStatsOutputTokensField     = 3
	agModelUsageStatsCacheWriteTokensField = 4
	agModelUsageStatsCacheReadTokensField  = 5

	agExecutorMetadataLastStepIndexField = 3
	agExecutorMetadataCascadeConfigField = 10
	agCascadeConfigPlannerConfigField    = 1
	agCascadePlannerConfigModelNameField = 28
)

type antigravityStep struct {
	idx       int
	kind      antigravityStepKind
	fields    []agProtoField
	timestamp time.Time
}

func newAntigravityStep(
	idx, stepType int, payload []byte,
) (antigravityStep, bool) {
	if len(payload) == 0 {
		return antigravityStep{}, false
	}
	fields, err := agProtoParse(payload)
	if err != nil || len(fields) == 0 {
		return antigravityStep{}, false
	}

	kind := antigravityStepKindFromProto(fields, stepType)

	return antigravityStep{
		idx:       idx,
		kind:      kind,
		fields:    fields,
		timestamp: antigravityStepCreatedAt(fields),
	}, true
}

func antigravityStepKindFromProto(
	fields []agProtoField, fallbackStepType int,
) antigravityStepKind {
	if f, ok := agProtoFind(fields, agStepTypeField); ok && f.Wire == pbWireVarint {
		return antigravityStepKind(f.Varint)
	}
	return antigravityStepKind(fallbackStepType)
}

func loadAntigravityStepsWithRawCount(ctx context.Context,
	db *sql.DB,
) (antigravityStepLoadResult, error) {
	generations := loadAntigravityGenerationMetadata(ctx, db)
	executors := loadAntigravityExecutorMetadata(ctx, db)
	result := antigravityStepLoadResult{
		executors:      executors,
		hasGenMetadata: len(generations) > 0,
	}
	rows, err := db.QueryContext(ctx,
		`SELECT idx, step_type, step_payload FROM steps `+
			`ORDER BY idx`,
	)
	if err != nil {
		return result, fmt.Errorf("query steps: %w", err)
	}
	defer rows.Close()
	steps := make([]antigravityLoadedStep, 0)
	stepPositions := make(map[int]int)
	for rows.Next() {
		var (
			idx      int
			stepType int
			payload  []byte
		)
		if err := rows.Scan(&idx, &stepType, &payload); err != nil {
			return result, fmt.Errorf("scan step: %w", err)
		}
		parsedStep, parsed := newAntigravityStep(idx, stepType, payload)
		var msg ParsedMessage
		var decoded bool
		var ranCall ParsedToolCall
		var createdAt time.Time
		kind := antigravityStepKind(stepType)
		// unread marks a step whose content the decoder could not read: a
		// payload that does not parse, or a body this decoder does not know.
		unread := len(payload) > 0 && !parsed
		var lost bool
		if parsed {
			kind = parsedStep.kind
			createdAt = parsedStep.timestamp
			msg, decoded = decodeAntigravityParsedStep(parsedStep)
			ranCall = antigravityStepRanCall(parsedStep.fields)
			unknown := antigravityStepHasUnknownBody(parsedStep.fields)
			// Cleared content is worth waiting for when this decoder can
			// place it: a body it reads, or a tool step whose call it knows.
			// A body no reader knows, with nothing to show, is not.
			lost = (!unknown || decoded) &&
				antigravityStepLostContent(parsedStep.fields, msg, decoded)
			unread = unknown || lost
		}
		stepPositions[idx] = len(steps)
		steps = append(steps, antigravityLoadedStep{
			idx: idx, kind: kind, msg: msg, decoded: decoded,
			ranCall: ranCall, createdAt: createdAt, unread: unread, lost: lost,
		})
		result.rawStepCount++
	}
	if err := rows.Err(); err != nil {
		return result, fmt.Errorf("iterate steps: %w", err)
	}
	restoreAntigravityClearedToolCalls(steps)

	for _, generation := range generations {
		position, found := generationPlannerStep(
			generation, steps, stepPositions,
		)
		executorModel := ""
		maxStepIdx, known := generation.maxStepIndex()
		if known {
			executorModel = executorModelForStep(executors, maxStepIdx)
		}
		if !found {
			// The usage is recorded as an event only. When the
			// generation's last step has no row yet, it is most likely the
			// missing output, so a carrier at that index keeps the model
			// and tokens for the brain transcript. A last step that exists
			// but is not the planner gets nothing.
			stepIdx := -1
			if _, exists := stepPositions[maxStepIdx]; known && !exists {
				stepIdx = maxStepIdx
			}
			genMsg := result.appendGenMetadataUsage(
				stepIdx, generation.data, ParsedMessage{}, false, executorModel,
			)
			if stepIdx >= 0 {
				result.metadataSteps = append(result.metadataSteps,
					antigravityLoadedStep{idx: stepIdx, msg: genMsg})
			}
			continue
		}
		step := &steps[position]
		step.msg = result.appendGenMetadataUsage(
			step.idx, generation.data, step.msg, step.decoded, executorModel,
		)
	}
	result.steps = steps
	result.messages = decodedAntigravityMessages(steps)
	return result, nil
}

// decodedAntigravityMessages lists the decoded steps' messages in step order.
func decodedAntigravityMessages(steps []antigravityLoadedStep) []ParsedMessage {
	messages := make([]ParsedMessage, 0, len(steps))
	for _, step := range steps {
		if step.decoded {
			messages = append(messages, step.msg)
		}
	}
	return messages
}

// unreadSteps counts steps whose content neither the decoder nor a brain
// transcript fill could supply.
func (r *antigravityStepLoadResult) unreadSteps() int {
	n := 0
	for _, step := range r.steps {
		if step.unread {
			n++
		}
	}
	return n
}

// lostSteps counts unread steps whose content Antigravity cleared from the
// database. Unlike a body no reader knows, that content exists and a brain
// transcript normally supplies it, so it is worth waiting for.
func (r *antigravityStepLoadResult) lostSteps() int {
	n := 0
	for _, step := range r.steps {
		if step.unread && step.lost {
			n++
		}
	}
	return n
}

type antigravityLoadedStep struct {
	idx     int
	kind    antigravityStepKind
	msg     ParsedMessage
	decoded bool
	// ranCall is the call a tool step ran, from its metadata.tool_call.
	ranCall   ParsedToolCall
	createdAt time.Time
	unread    bool
	// lost marks a cleared step whose content the database no longer holds.
	lost bool
}

// restoreAntigravityClearedToolCalls puts back calls that a cleared planner
// step lost. When Antigravity clears steps it drops each planner step's
// tool_calls, while the steps that ran those calls keep a full copy of the
// call in metadata.tool_call. Each such call returns to the latest planner
// step of the same turn, so its output still has a call to pair with. With no
// planner in the turn, the tool step shows the call beside its output.
func restoreAntigravityClearedToolCalls(steps []antigravityLoadedStep) {
	known := make(map[string]bool)
	for _, step := range steps {
		for _, call := range step.msg.ToolCalls {
			known[call.ToolUseID] = true
		}
	}
	planner := -1
	for i := range steps {
		switch steps[i].kind {
		case antigravityStepKindPlannerResponse:
			planner = i
			continue
		case antigravityStepKindUserInput:
			planner = -1
			continue
		}
		call := steps[i].ranCall
		if call.ToolUseID == "" || call.ToolName == "" || known[call.ToolUseID] {
			continue
		}
		known[call.ToolUseID] = true
		if planner < 0 {
			// No planner in this turn, as for a background task that ends
			// after the next prompt: the step shows its own call and output.
			call.Rendering = formatToolHeader(
				call.Category, agyToolDetail(call.ToolName, call.InputJSON),
			)
			t := &steps[i]
			t.msg.Role = RoleAssistant
			t.msg.Content = call.Rendering
			t.msg.ContentLength = len(call.Rendering)
			t.msg.ToolCalls = []ParsedToolCall{call}
			t.msg.HasToolUse = true
			t.decoded = true
			continue
		}
		p := &steps[planner]
		if !p.decoded {
			// A cleared planner whose body is gone shows its calls again.
			// Whether it lost anything else is for a copy to confirm.
			p.msg = ParsedMessage{Role: RoleAssistant, Timestamp: p.createdAt}
			p.decoded = true
		}
		// A turn without prose shows its call headers as its text, and only
		// then does a call carry the header it contributes.
		headersOnly := p.msg.Content == antigravityToolHeaders(p.msg.ToolCalls)
		if headersOnly {
			call.Rendering = formatToolHeader(
				call.Category, agyToolDetail(call.ToolName, call.InputJSON),
			)
		}
		p.msg.ToolCalls = append(p.msg.ToolCalls, call)
		p.msg.HasToolUse = true
		if headersOnly {
			p.msg.Content = antigravityToolHeaders(p.msg.ToolCalls)
			p.msg.ContentLength = len(p.msg.Content)
		}
	}
}

// antigravityToolHeaders joins the call headers a turn without prose shows.
func antigravityToolHeaders(calls []ParsedToolCall) string {
	headers := make([]string, len(calls))
	for i := range calls {
		headers[i] = calls[i].Rendering
	}
	return strings.Join(headers, "\n")
}

// antigravityStepRanCall returns the call a tool step ran, from its
// metadata.tool_call. The ID is set even when the call has no name.
func antigravityStepRanCall(fields []agProtoField) ParsedToolCall {
	metadata, ok := agProtoFind(fields, agStepMetadataField)
	if !ok {
		return ParsedToolCall{}
	}
	call, ok := agProtoFind(metadata.Nested, agStepMetadataToolCallField)
	if !ok {
		return ParsedToolCall{}
	}
	name := agProtoNestedString(call, agChatToolCallNameField)
	return ParsedToolCall{
		ToolUseID: agProtoNestedString(call, agChatToolCallIDField),
		ToolName:  name,
		Category:  NormalizeToolCategory(name),
		InputJSON: agProtoNestedString(call, agChatToolCallArgumentsField),
	}
}

type antigravityGenerationMetadata struct {
	idx              int
	data             []byte
	stepIndices      []int
	hasStepIndices   bool
	stepIndicesValid bool
}

func (g antigravityGenerationMetadata) maxStepIndex() (int, bool) {
	if !g.hasStepIndices {
		return g.idx, true
	}
	if !g.stepIndicesValid {
		return 0, false
	}
	return maxAntigravityStepIndex(g.stepIndices)
}

func maxAntigravityStepIndex(indices []int) (int, bool) {
	maxIdx := -1
	for _, idx := range indices {
		if idx > maxIdx {
			maxIdx = idx
		}
	}
	return maxIdx, maxIdx >= 0
}

type antigravityExecutorMetadata struct {
	lastStepIndex int
	modelName     string
}

func loadAntigravityGenerationMetadata(ctx context.Context,
	db *sql.DB,
) []antigravityGenerationMetadata {
	rows, err := db.QueryContext(ctx, "SELECT idx, data FROM gen_metadata ORDER BY idx")
	if err != nil {
		return nil
	}
	defer rows.Close()

	var generations []antigravityGenerationMetadata
	for rows.Next() {
		var generation antigravityGenerationMetadata
		if err := rows.Scan(&generation.idx, &generation.data); err != nil {
			continue
		}
		generation.stepIndices,
			generation.hasStepIndices,
			generation.stepIndicesValid = extractAntigravityStepIndices(generation.data)
		generations = append(generations, generation)
	}
	if rows.Err() != nil {
		return nil
	}
	return generations
}

func loadAntigravityExecutorMetadata(ctx context.Context,
	db *sql.DB,
) []antigravityExecutorMetadata {
	rows, err := db.QueryContext(ctx, "SELECT data FROM executor_metadata ORDER BY idx")
	if err != nil {
		return nil
	}
	defer rows.Close()

	var executors []antigravityExecutorMetadata
	for rows.Next() {
		var data []byte
		if err := rows.Scan(&data); err != nil {
			continue
		}
		executor, ok := extractAntigravityExecutorMetadata(data)
		if ok {
			executors = append(executors, executor)
		}
	}
	if rows.Err() != nil {
		return nil
	}
	sort.SliceStable(executors, func(i, j int) bool {
		return executors[i].lastStepIndex < executors[j].lastStepIndex
	})
	return executors
}

func extractAntigravityStepIndices(
	data []byte,
) (indices []int, present bool, valid bool) {
	fields, err := agProtoParse(data)
	if err != nil {
		return nil, false, false
	}
	maxInt := uint64(^uint(0) >> 1)
	for _, field := range fields {
		if field.Number != agCortexStepGeneratorMetadataStepIndicesField {
			continue
		}
		present = true
		if field.Wire == pbWireVarint {
			if field.Varint > maxInt {
				return nil, true, false
			}
			indices = append(indices, int(field.Varint))
			continue
		}
		if field.Wire != pbWireBytes {
			return nil, true, false
		}
		for packed := field.Bytes; len(packed) > 0; {
			value, size := binary.Uvarint(packed)
			if size <= 0 || value > maxInt {
				return nil, true, false
			}
			indices = append(indices, int(value))
			packed = packed[size:]
		}
	}
	return indices, present, true
}

func extractAntigravityExecutorMetadata(
	data []byte,
) (antigravityExecutorMetadata, bool) {
	fields, err := agProtoParse(data)
	if err != nil {
		return antigravityExecutorMetadata{}, false
	}
	lastStep, ok := agProtoFind(
		fields, agExecutorMetadataLastStepIndexField,
	)
	if !ok || lastStep.Wire != pbWireVarint {
		return antigravityExecutorMetadata{}, false
	}
	cascadeConfig, ok := agProtoFind(
		fields, agExecutorMetadataCascadeConfigField,
	)
	if !ok || cascadeConfig.Nested == nil {
		return antigravityExecutorMetadata{}, false
	}
	plannerConfig, ok := agProtoFind(
		cascadeConfig.Nested, agCascadeConfigPlannerConfigField,
	)
	if !ok || plannerConfig.Nested == nil {
		return antigravityExecutorMetadata{}, false
	}
	modelNameField, ok := agProtoFind(
		plannerConfig.Nested, agCascadePlannerConfigModelNameField,
	)
	if !ok {
		return antigravityExecutorMetadata{}, false
	}
	modelName, ok := agProtoString(modelNameField)
	if !ok || !isPlausibleModelName(modelName) {
		return antigravityExecutorMetadata{}, false
	}
	return antigravityExecutorMetadata{
		lastStepIndex: int(lastStep.Varint),
		modelName:     modelName,
	}, true
}

func generationPlannerStep(
	generation antigravityGenerationMetadata,
	steps []antigravityLoadedStep,
	positions map[int]int,
) (int, bool) {
	// An undecoded planner row still carries the usage so a brain
	// transcript can claim it by step index. An undecoded row of any other
	// kind is not chosen: its step_type column cannot show it is the output.
	plannerPos := -1
	for _, idx := range generation.stepIndices {
		position, ok := positions[idx]
		if !ok {
			continue
		}
		step := steps[position]
		if step.kind == antigravityStepKindPlannerResponse {
			if step.decoded {
				return position, true
			}
			if plannerPos < 0 {
				plannerPos = position
			}
		}
	}
	if generation.hasStepIndices {
		if plannerPos >= 0 {
			return plannerPos, true
		}
		return 0, false
	}
	position, ok := positions[generation.idx]
	return position, ok
}

func executorModelForStep(
	executors []antigravityExecutorMetadata, stepIndex int,
) string {
	for _, executor := range executors {
		if executor.lastStepIndex >= stepIndex {
			return executor.modelName
		}
	}
	return ""
}

// appendGenMetadataUsage records a usage event from one gen_metadata
// payload and attaches token counts and the model name to the returned
// message copy. Usage extraction is deliberately independent of message
// decoding: a step the decoder cannot render can still be rescued by
// the CLI trajectory sidecar or brain transcript, and its usage must not
// be dropped.
func (r *antigravityStepLoadResult) appendGenMetadataUsage(
	stepIdx int,
	data []byte,
	msg ParsedMessage,
	decoded bool,
	executorModel string,
) ParsedMessage {
	genModel, genEffort := resolveAntigravityGenerationModel(data, executorModel)
	block, okUsage := extractTokenUsage(data)
	if okUsage {
		// ModelUsageStats.input_tokens is uncached input,
		// output_tokens includes thinking in the observed SQLite blocks,
		// and cache_read_tokens is absent when there are no cache hits.
		// Those blocks do not provide a separate persisted reasoning count.
		context := block.UncachedInput + block.CacheRead
		eventModel := genModel
		var occurredAt string
		if decoded {
			if eventModel == "" {
				eventModel = msg.Model
			}
			if !msg.Timestamp.IsZero() {
				occurredAt = msg.Timestamp.Format(time.RFC3339Nano)
			}
		}
		msg.ContextTokens = context
		msg.OutputTokens = block.TotalOutput
		msg.HasContextTokens = context > 0
		msg.HasOutputTokens = block.TotalOutput > 0
		r.usageEvents = append(r.usageEvents, ParsedUsageEvent{
			Source:               "generation",
			Model:                eventModel,
			InputTokens:          block.UncachedInput,
			OutputTokens:         block.TotalOutput,
			CacheReadInputTokens: block.CacheRead,
			ReasoningTokens:      0, // not available in gen_metadata
			OccurredAt:           occurredAt,
		})
		r.usageEventStepIndices = append(r.usageEventStepIndices, stepIdx)
	}
	if genModel != "" {
		msg.Model = genModel
	}
	if genEffort != "" {
		msg.ReasoningEffort = genEffort
	}
	return msg
}

// agTokenBlock carries the decoded token usage extracted from one
// gen_metadata blob. Field semantics are cross-validated against sidecar
// ground truth (generatorMetadata[].chatModel.usage matches in 550/550
// blocks):
//
//	UncachedInput = ModelUsageStats.input_tokens
//	TotalOutput   = ModelUsageStats.output_tokens, including thinking in
//	                observed SQLite blocks
//	CacheRead     = ModelUsageStats.cache_read_tokens
//
// No per-field reasoning breakdown is available in gen_metadata;
// TotalOutput already includes thinking tokens.
type agTokenBlock struct {
	UncachedInput int // ModelUsageStats.input_tokens
	TotalOutput   int // ModelUsageStats.output_tokens
	CacheRead     int // ModelUsageStats.cache_read_tokens
}

// maxPlausibleTokens caps the token values accepted by the heuristic.
// Other nested messages can coincidentally satisfy field1 ∈ [1000, 5000)
// while carrying large integers (e.g. a nanosecond latency).
// No real LLM generation involves more than a few million tokens,
// so blocks with values above this threshold are treated as false
// positives and skipped.
const maxPlausibleTokens = 2_000_000

func extractTokenUsage(data []byte) (agTokenBlock, bool) {
	fields, err := agProtoParse(data)
	if err != nil {
		return agTokenBlock{}, false
	}
	if chatModel, ok := extractAntigravityChatModel(fields); ok {
		usage, ok := agProtoFind(
			chatModel, agChatModelMetadataUsageField,
		)
		if !ok || usage.Nested == nil {
			return agTokenBlock{}, false
		}
		return tokenBlockFrom(usage.Nested)
	}
	return extractLegacyAntigravityTokenUsage(fields)
}

// extractLegacyAntigravityTokenUsage preserves support for older persisted
// records that predate CortexStepGeneratorMetadata.chat_model. Their enclosing
// message is not represented by the current embedded descriptors, so finding
// ModelUsageStats still requires the established bounded recursive walk.
func extractLegacyAntigravityTokenUsage(
	fields []agProtoField,
) (agTokenBlock, bool) {
	var found bool
	var block agTokenBlock
	var walk func([]agProtoField)
	walk = func(fs []agProtoField) {
		if found {
			return
		}
		if b, ok := tokenBlockFrom(fs); ok {
			block = b
			found = true
			return
		}
		for _, f := range fs {
			if f.Nested != nil {
				walk(f.Nested)
			}
		}
	}
	walk(fields)
	return block, found
}

// tokenBlockFrom reports whether fs is a plausible token usage block.
//
// The embedded ModelUsageStats descriptor names the fields below. Their usage
// semantics are cross-validated against sidecar ground truth
// (generatorMetadata[].chatModel.usage matches in 550/550 blocks):
//
//	model             = enum varint in [1000, 5000)
//	input_tokens      = uncached input
//	output_tokens     = total output including thinking
//	cache_write_tokens = deprecated and ignored
//	cache_read_tokens = cache-read input, absent when there are no cache hits
//
// No per-field reasoning breakdown is available in gen_metadata;
// the reasoning return value is always 0.
//
// input_tokens and output_tokens are required. cache_read_tokens is optional:
// proto3 omits zero-valued fields, and a fresh session with no cache hits omits
// it entirely. Requiring cache_read_tokens (the previous heuristic) caused the
// parser to miss token blocks in such sessions.
func tokenBlockFrom(fs []agProtoField) (agTokenBlock, bool) {
	model, hasModel := agProtoFind(fs, agModelUsageStatsModelField)
	inputTokens, hasInput := agProtoFind(
		fs, agModelUsageStatsInputTokensField,
	)
	outputTokens, hasOutput := agProtoFind(
		fs, agModelUsageStatsOutputTokensField,
	)
	// cache_read_tokens is optional: proto3 omits zero-valued fields.
	cacheReadTokens, hasCacheRead := agProtoFind(
		fs, agModelUsageStatsCacheReadTokensField,
	)

	if !hasModel || !hasInput || !hasOutput ||
		model.Wire != pbWireVarint || inputTokens.Wire != pbWireVarint ||
		outputTokens.Wire != pbWireVarint {
		return agTokenBlock{}, false
	}
	if model.Varint < 1000 || model.Varint >= 5000 {
		return agTokenBlock{}, false
	}
	if inputTokens.Varint > maxPlausibleTokens ||
		outputTokens.Varint > maxPlausibleTokens {
		return agTokenBlock{}, false
	}
	// Input and output are independent quantities, but an implausibly large
	// combined footprint signals a decoy block where both values individually
	// pass the per-field cap.
	if inputTokens.Varint+outputTokens.Varint > maxPlausibleTokens {
		return agTokenBlock{}, false
	}
	// cache_write_tokens is deprecated. Observed gen_metadata blocks leave it
	// absent or zero; validate it when present but do not report another class.
	if cacheWriteTokens, hasCacheWrite := agProtoFind(
		fs, agModelUsageStatsCacheWriteTokensField,
	); hasCacheWrite {
		if cacheWriteTokens.Wire != pbWireVarint ||
			cacheWriteTokens.Varint > maxPlausibleTokens {
			return agTokenBlock{}, false
		}
	}
	if hasCacheRead {
		if cacheReadTokens.Wire != pbWireVarint ||
			cacheReadTokens.Varint > maxPlausibleTokens {
			return agTokenBlock{}, false
		}
	}

	block := agTokenBlock{
		UncachedInput: int(inputTokens.Varint),
		TotalOutput:   int(outputTokens.Varint),
	}
	if hasCacheRead {
		block.CacheRead = int(cacheReadTokens.Varint)
	}
	return block, true
}

// extractModelName returns the raw model label from gen_metadata, preferring
// ChatModelMetadata.model_display_name and falling back to response_model.
func extractModelName(data []byte) string {
	displayName, responseModel := extractAntigravityGenerationModels(data)
	if displayName != "" {
		return displayName
	}
	return responseModel
}

func extractAntigravityGenerationModels(data []byte) (displayName, responseModel string) {
	fields, err := agProtoParse(data)
	if err != nil {
		return "", ""
	}
	if chatModel, ok := extractAntigravityChatModel(fields); ok {
		return extractAntigravityChatModelNames(chatModel)
	}
	return extractLegacyAntigravityGenerationModels(fields)
}

func extractAntigravityChatModel(
	fields []agProtoField,
) ([]agProtoField, bool) {
	chatModel, ok := agProtoFind(
		fields, agCortexStepGeneratorMetadataChatModelField,
	)
	if !ok || chatModel.Nested == nil {
		return nil, false
	}
	if usage, ok := agProtoFind(
		chatModel.Nested, agChatModelMetadataUsageField,
	); ok && usage.Nested != nil {
		return chatModel.Nested, true
	}
	if extractModelNameField(
		chatModel.Nested, agChatModelMetadataModelDisplayNameField,
	) != "" {
		return chatModel.Nested, true
	}
	if extractModelNameField(
		chatModel.Nested, agChatModelMetadataResponseModelField,
	) != "" {
		return chatModel.Nested, true
	}
	return nil, false
}

func extractAntigravityChatModelNames(
	fields []agProtoField,
) (displayName, responseModel string) {
	return extractModelNameField(
			fields, agChatModelMetadataModelDisplayNameField,
		),
		extractModelNameField(
			fields, agChatModelMetadataResponseModelField,
		)
}

func extractModelNameField(fields []agProtoField, fieldNumber int) string {
	field, ok := agProtoFind(fields, fieldNumber)
	if !ok {
		return ""
	}
	model, ok := agProtoString(field)
	if !ok || !isPlausibleModelName(model) {
		return ""
	}
	return model
}

// extractLegacyAntigravityGenerationModels preserves the recursive decoder for
// older persisted records that do not contain
// CortexStepGeneratorMetadata.chat_model.
func extractLegacyAntigravityGenerationModels(
	fields []agProtoField,
) (displayName, responseModel string) {
	return extractModelNameFromFields(
			fields, agChatModelMetadataModelDisplayNameField,
		),
		extractModelNameFromFields(
			fields, agChatModelMetadataResponseModelField,
		)
}

func extractModelNameFromFields(
	fields []agProtoField, fieldNumber int,
) string {
	for _, field := range fields {
		if field.Number == fieldNumber {
			if model, ok := agProtoString(field); ok &&
				isPlausibleModelName(model) {
				return model
			}
		}
	}
	for _, field := range fields {
		if field.Nested != nil {
			if model := extractModelNameFromFields(
				field.Nested, fieldNumber,
			); model != "" {
				return model
			}
		}
	}
	return ""
}

// antigravityEffortLevels maps recognized Antigravity reasoning-effort labels
// (from parenthesized display names like "(High)" or hyphenated slugs like
// "-high") to their normalized lowercase reasoning_effort values.
var antigravityEffortLevels = map[string]string{
	"minimal":  "minimal",
	"low":      "low",
	"medium":   "medium",
	"high":     "high",
	"xhigh":    "xhigh",
	"max":      "max",
	"thinking": "thinking",
}

func resolveAntigravityGenerationModel(
	data []byte, executorModel string,
) (model, effort string) {
	displayName, responseModel := extractAntigravityGenerationModels(data)
	return resolveAntigravityModel(displayName, responseModel, executorModel)
}

// resolveAntigravityModel normalizes Antigravity generation metadata into a
// canonical base model slug and a separate reasoning effort value.
//
// Antigravity stores human display labels with parenthesized reasoning levels
// in ChatModelMetadata.model_display_name (field 21, e.g.
// "Gemini 4 Neon (High)", "Gemini 4 Neon (Low)", "Gemini 3.5 Flash (High)"),
// wire or serving identifiers in ChatModelMetadata.response_model (field 19,
// e.g. "gemini-4-neon", "gemini-3-flash-a", "gemini-3.7-flash-exp-b"), and
// effort-qualified slugs in ExecutorMetadata (field 28, e.g.
// "gemini-4-neon-high", "gemini-3.7-flash-high").
//
// Storing the base model slug in model and the reasoning level in
// reasoning_effort keeps all effort levels of one model grouped together in
// usage reports while preserving the recorded effort alongside the model badge.
func resolveAntigravityModel(
	displayName, responseModel, executorModel string,
) (string, string) {
	if displayName != "" {
		return resolveAntigravityDisplayModel(displayName, responseModel, executorModel)
	}
	if responseModel == "" {
		return "", ""
	}
	if base, effort, ok := splitAntigravityDisplayEffort(responseModel); ok {
		return slugifyAntigravityDisplayModel(base, true), effort
	}
	if strings.ContainsAny(responseModel, " \t") {
		model := slugifyAntigravityDisplayModel(responseModel, false)
		return model, executorEffortForModel(model, executorModel)
	}
	respBase, respEffort := splitAntigravitySlugEffort(responseModel)
	if respEffort != "" {
		return respBase, respEffort
	}
	if executorModel == "" {
		return responseModel, ""
	}
	execBase, execEffort := splitAntigravitySlugEffort(executorModel)
	normalizedResp := stripAntigravityExperimentalVariant(responseModel)
	if execBase != "" && execBase == normalizedResp {
		return execBase, execEffort
	}
	return responseModel, ""
}

func resolveAntigravityDisplayModel(
	displayName, responseModel, executorModel string,
) (string, string) {
	base, effort, stripped := splitAntigravityDisplayEffort(displayName)
	model := slugifyAntigravityDisplayModel(base, stripped)
	if effort == "" {
		model, effort = splitAntigravitySlugEffort(model)
	}
	if responseModel != "" {
		respBase, respEffort := splitAntigravitySlugEffort(responseModel)
		if antigravitySameModelKey(model, respBase) {
			model = respBase
			if effort == "" {
				effort = respEffort
			}
		} else if !stripped && antigravitySameModelKey(displayName, respBase) {
			model = respBase
			if effort == "" {
				effort = respEffort
			}
		}
	}
	if effort == "" {
		effort = executorEffortForModel(model, executorModel)
	}
	return model, effort
}

func splitAntigravityDisplayEffort(s string) (base, effort string, ok bool) {
	trimmed := strings.TrimSpace(s)
	if !strings.HasSuffix(trimmed, ")") {
		return s, "", false
	}
	open := strings.LastIndex(trimmed, "(")
	if open <= 0 {
		return s, "", false
	}
	inside := strings.ToLower(strings.TrimSpace(trimmed[open+1 : len(trimmed)-1]))
	effort, known := antigravityEffortLevels[inside]
	if !known {
		return s, "", false
	}
	base = strings.TrimSpace(trimmed[:open])
	if !isPlausibleModelName(base) {
		return s, "", false
	}
	return base, effort, true
}

func splitAntigravitySlugEffort(model string) (base, effort string) {
	if strings.ContainsAny(model, " \t") {
		return model, ""
	}
	idx := strings.LastIndex(model, "-")
	if idx <= 0 {
		return model, ""
	}
	effort, ok := antigravityEffortLevels[strings.ToLower(model[idx+1:])]
	if !ok {
		return model, ""
	}
	base = model[:idx]
	if !isPlausibleModelName(base) {
		return model, ""
	}
	return base, effort
}

func slugifyAntigravityDisplayModel(base string, hadEffort bool) string {
	fields := strings.Fields(base)
	if len(fields) == 0 {
		return base
	}
	if len(fields) == 1 && !hadEffort {
		return base
	}
	for _, field := range fields {
		for _, r := range field {
			if !isAntigravitySlugRune(r) {
				return base
			}
		}
	}
	return strings.ToLower(strings.Join(fields, "-"))
}

func isAntigravitySlugRune(r rune) bool {
	return (r >= 'a' && r <= 'z') ||
		(r >= 'A' && r <= 'Z') ||
		(r >= '0' && r <= '9') ||
		r == '.' || r == '-' || r == '_' || r == '/'
}

func antigravitySameModelKey(a, b string) bool {
	ka := antigravityCanonicalModelKey(a)
	return ka != "" && ka == antigravityCanonicalModelKey(b)
}

func antigravityCanonicalModelKey(s string) string {
	var sb strings.Builder
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			sb.WriteRune(r)
		}
	}
	return sb.String()
}

func executorEffortForModel(model, executorModel string) string {
	if model == "" || executorModel == "" {
		return ""
	}
	execBase, execEffort := splitAntigravitySlugEffort(executorModel)
	if execEffort == "" {
		return ""
	}
	if antigravitySameModelKey(model, execBase) {
		return execEffort
	}
	return ""
}

// stripAntigravityExperimentalVariant strips internal backend serving
// experiment / canary suffixes (such as "-exp-b") observed in Antigravity CLI
// RPC responses so the model can be matched against covering executor ranges.
//
// Guidance for adding future suffixes:
//   - Only add exact, observed serving canary suffixes here (e.g. "-exp-a",
//     "-exp-c") once verified against upstream captures.
//   - DO NOT strip generic "-exp": standalone models exist whose canonical
//     name ends in "-exp" (e.g. "gemini-2.0-flash-exp"). Stripping generic
//     "-exp" causes false-positive matches against -high/-medium/-low executors
//     and incorrectly overrides the user's chosen model.
//   - Adding or modifying suffixes alters historical session parsing: always
//     bump dataVersion in internal/db/db.go, update the provenance notes in
//     docs/internal/session-format-sources.md, and add regression tests in
//     internal/parser/antigravity_test.go.
func stripAntigravityExperimentalVariant(model string) string {
	if base, ok := strings.CutSuffix(model, "-exp-b"); ok {
		return base
	}
	return model
}

// isPlausibleModelName reports whether s looks like a human-readable
// model identifier. The model_display_name and response_model fields can carry
// a nested protobuf message in older records whose low bytes are valid UTF-8.
// agProtoString cannot tell those apart from text, and the raw bytes
// previously leaked into messages.model (and broke `pg push`, which
// rejects NUL bytes). Require every rune to be printable, at least
// one letter to be present, and a reasonable length (<= 64 chars).
func isPlausibleModelName(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	hasLetter := false
	for _, r := range s {
		if !unicode.IsPrint(r) {
			return false
		}
		if unicode.IsLetter(r) {
			hasLetter = true
		}
	}
	return hasLetter
}

// A step payload is a gemini_coder.Step. Its type and status sit beside a
// oneof that holds the body for that step type. The field numbers below come
// from the descriptors embedded in the Antigravity CLI 1.5.15 binary; the
// names are the producer's own. Steps whose body this decoder does not read
// produce no message, rather than text guessed from the payload.
const (
	agStepTypeField            = 1
	agStepMetadataField        = 5
	agStepUserInputField       = 19
	agStepPlannerResponseField = 20
	agStepErrorMessageField    = 24
	agStepCheckpointField      = 30
	agStepErrorField           = 31
	agStepSystemMessageField   = 114
	agStepGenericField         = 140

	agStepMetadataCreatedAtField = 1
	agStepMetadataToolCallField  = 4

	agUserInputResponseField   = 2
	agUserInputItemsField      = 3
	agTextOrScopeItemTextField = 1
	agTextOrScopeItemItemField = 2

	// ContextScopeItem.slash_command -> SlashCommandScopeItem.info ->
	// SlashCommandInfo.name.
	agContextScopeItemSlashCommandField = 27
	agSlashCommandScopeItemInfoField    = 1
	agSlashCommandInfoNameField         = 1

	agCheckpointSessionSummaryField       = 5
	agCheckpointUserRequestsField         = 19 // deprecated; older builds
	agCheckpointCapturedUserRequestsField = 30
	agCapturedUserRequestTextField        = 1

	agPlannerResponseTextField         = 1
	agPlannerResponseThinkingField     = 3
	agPlannerResponseToolCallsField    = 7
	agPlannerResponseModifiedTextField = 8

	agChatToolCallIDField        = 1
	agChatToolCallNameField      = 2
	agChatToolCallArgumentsField = 3

	agErrorMessageErrorField = 3

	agErrorDetailsUserMessageField  = 1
	agErrorDetailsShortErrorField   = 2
	agErrorDetailsModelMessageField = 9

	agSystemMessageTextField = 1

	agGenericResultField     = 2
	agGenericResultTextField = 1
)

// agStepSharedFields are the gemini_coder.Step fields beside the step oneof:
// type, status, metadata, subtrajectory, error, requested_interaction,
// user_annotations, permissions, completed_interactions, task_details,
// attachments, custom_extensions, and generic_step. Any other field is the
// step's body.
var agStepSharedFields = map[int]bool{
	1: true, 4: true, agStepMetadataField: true, 6: true,
	agStepErrorField: true, 56: true, 69: true, 133: true,
	147: true, 148: true, 155: true, 158: true, 159: true,
}

// agStepReadBodies are the step bodies this decoder reads.
var agStepReadBodies = map[int]bool{
	agStepUserInputField: true, agStepPlannerResponseField: true,
	agStepErrorMessageField: true, agStepCheckpointField: true,
	agStepSystemMessageField: true, agStepGenericField: true,
}

// agStepStatusCleared is CORTEX_STEP_STATUS_CLEARED, the status of a step
// whose content Antigravity removed from the database.
const agStepStatusCleared = 5

// antigravityStepLostContent reports whether a cleared step may have lost
// content the database no longer holds: a tool output, a planner's thinking or
// calls, or a body with nothing to show. Until a copy accounts for it, the
// step counts as unread.
func antigravityStepLostContent(
	fields []agProtoField, msg ParsedMessage, decoded bool,
) bool {
	status, ok := agProtoFind(fields, 4)
	if !ok || status.Wire != pbWireVarint || status.Varint != agStepStatusCleared {
		return false
	}
	if !decoded || msg.Role == RoleAssistant {
		// A cleared planner may have lost its thinking and its calls; the
		// database cannot tell lost thinking from none.
		return true
	}
	return len(msg.ToolResults) == 1 && msg.ToolResults[0].ContentLength == 0
}

// antigravityStepHasUnknownBody reports whether a step carries a body this
// decoder does not read, such as the typed tool bodies of older builds.
func antigravityStepHasUnknownBody(fields []agProtoField) bool {
	for _, f := range fields {
		if !agStepSharedFields[f.Number] && !agStepReadBodies[f.Number] {
			return true
		}
	}
	return false
}

// decodeAntigravityStep decodes one step's payload into a message.
func decodeAntigravityStep(
	idx, stepType int, payload []byte,
) (ParsedMessage, bool) {
	step, ok := newAntigravityStep(idx, stepType, payload)
	if !ok {
		return ParsedMessage{}, false
	}
	return decodeAntigravityParsedStep(step)
}

// decodeAntigravityParsedStep renders a step by its body:
//   - user_input: a user message with the typed prompt.
//   - planner_response: an assistant message with the reply, thinking, and
//     tool calls.
//   - a step that ran a tool call (metadata.tool_call): a result-only user
//     message the sync engine pairs with that call, as for the trajectory
//     sidecar.
//   - error_message, system_message, and checkpoint (a compaction summary):
//     a system row.
//
// It reports false for a step with nothing to show.
func decodeAntigravityParsedStep(
	step antigravityStep,
) (ParsedMessage, bool) {
	fields := step.fields
	if input, ok := agProtoFind(fields, agStepUserInputField); ok {
		text := antigravityUserInputText(fields)
		typed := text != ""
		if !typed {
			text = strings.TrimSpace(agProtoNestedString(input, agUserInputResponseField))
		}
		if text == "" {
			return ParsedMessage{}, false
		}
		msg := ParsedMessage{
			Role:          RoleUser,
			Content:       text,
			ContentLength: len(text),
			Timestamp:     step.timestamp,
		}
		msg.antigravityTypedPrompt = typed
		return msg, true
	}
	if planner, ok := agProtoFind(fields, agStepPlannerResponseField); ok {
		return decodeAntigravityPlannerResponse(step, planner)
	}
	if callID := antigravityStepRanCall(fields).ToolUseID; callID != "" {
		output := antigravityStepToolOutput(fields)
		raw, err := json.Marshal(output)
		if err != nil {
			return ParsedMessage{}, false
		}
		return ParsedMessage{
			Role:      RoleUser,
			Timestamp: step.timestamp,
			ToolResults: []ParsedToolResult{{
				ToolUseID:     callID,
				ContentRaw:    string(raw),
				ContentLength: len(output),
			}},
		}, true
	}
	var text string
	if errMsg, ok := agProtoFind(fields, agStepErrorMessageField); ok {
		text = antigravityErrorMessageText(errMsg)
	} else if system, ok := agProtoFind(fields, agStepSystemMessageField); ok {
		text = agProtoNestedString(system, agSystemMessageTextField)
	} else if checkpoint, ok := agProtoFind(fields, agStepCheckpointField); ok {
		text = antigravityCheckpointText(checkpoint)
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return ParsedMessage{}, false
	}
	return ParsedMessage{
		Role:          RoleUser,
		IsSystem:      true,
		Content:       text,
		ContentLength: len(text),
		Timestamp:     step.timestamp,
	}, true
}

// decodeAntigravityPlannerResponse renders a model turn. A turn that only
// calls tools shows the call headers as its text, as the trajectory reader
// does.
func decodeAntigravityPlannerResponse(
	step antigravityStep, planner agProtoField,
) (ParsedMessage, bool) {
	response := agProtoNestedString(planner, agPlannerResponseTextField)
	if response == "" {
		response = agProtoNestedString(planner, agPlannerResponseModifiedTextField)
	}
	thinking := agProtoNestedString(planner, agPlannerResponseThinkingField)
	var calls []ParsedToolCall
	for _, call := range planner.Nested {
		if call.Number != agPlannerResponseToolCallsField {
			continue
		}
		name := agProtoNestedString(call, agChatToolCallNameField)
		if name == "" {
			continue
		}
		id := agProtoNestedString(call, agChatToolCallIDField)
		if id == "" {
			id = fmt.Sprintf("ag-step-%d-%d", step.idx, len(calls))
		}
		calls = append(calls, ParsedToolCall{
			ToolUseID: id,
			ToolName:  name,
			Category:  NormalizeToolCategory(name),
			InputJSON: agProtoNestedString(call, agChatToolCallArgumentsField),
		})
	}
	content := response
	if content == "" && len(calls) > 0 {
		for i := range calls {
			calls[i].Rendering = formatToolHeader(
				calls[i].Category,
				agyToolDetail(calls[i].ToolName, calls[i].InputJSON),
			)
		}
		content = antigravityToolHeaders(calls)
	}
	if content == "" && thinking == "" {
		return ParsedMessage{}, false
	}
	return ParsedMessage{
		Role:          RoleAssistant,
		Content:       content,
		ContentLength: len(content),
		ThinkingText:  thinking,
		HasThinking:   thinking != "",
		ToolCalls:     calls,
		HasToolUse:    len(calls) > 0,
		Timestamp:     step.timestamp,
	}, true
}

// antigravityStepToolOutput returns what a tool returned: the generic step's
// result text, or the step's error when it has no result.
func antigravityStepToolOutput(fields []agProtoField) string {
	if generic, ok := agProtoFind(fields, agStepGenericField); ok {
		if result, ok := agProtoFind(generic.Nested, agGenericResultField); ok {
			if text := antigravityToolOutputText(
				agProtoNestedString(result, agGenericResultTextField),
			); text != "" {
				return text
			}
		}
	}
	if errMsg, ok := agProtoFind(fields, agStepErrorMessageField); ok {
		if text := antigravityErrorMessageText(errMsg); text != "" {
			return text
		}
	}
	if details, ok := agProtoFind(fields, agStepErrorField); ok {
		return antigravityErrorText(details)
	}
	return ""
}

// antigravityErrorMessageText returns an error_message body's text.
func antigravityErrorMessageText(errMsg agProtoField) string {
	details, ok := agProtoFind(errMsg.Nested, agErrorMessageErrorField)
	if !ok {
		return ""
	}
	return antigravityErrorText(details)
}

// antigravityCheckpointText renders a compaction checkpoint the way the
// trajectory sidecar reader does: the user requests it captured, then the
// summary that replaces the compacted steps. Current builds write the
// requests to captured_user_requests; older ones to user_requests.
func antigravityCheckpointText(checkpoint agProtoField) string {
	var requests []string
	for _, f := range checkpoint.Nested {
		var text string
		switch f.Number {
		case agCheckpointCapturedUserRequestsField:
			text = agProtoNestedString(f, agCapturedUserRequestTextField)
		case agCheckpointUserRequestsField:
			if s, ok := agProtoString(f); ok {
				text = strings.ReplaceAll(s, "\x00", "\uFFFD")
			}
		}
		if text != "" {
			requests = append(requests, text)
		}
	}
	var parts []string
	if len(requests) > 0 {
		parts = append(parts, "User Requests: "+strings.Join(requests, ", "))
	}
	if summary := agProtoNestedString(checkpoint, agCheckpointSessionSummaryField); summary != "" {
		parts = append(parts, summary)
	}
	if len(parts) == 0 {
		return ""
	}
	return "[Checkpoint]\n" + strings.Join(parts, "\n")
}

// antigravityErrorText returns a CortexErrorDetails message's text, preferring
// the message written for the user.
func antigravityErrorText(details agProtoField) string {
	for _, field := range []int{
		agErrorDetailsUserMessageField,
		agErrorDetailsModelMessageField,
		agErrorDetailsShortErrorField,
	} {
		if text := agProtoNestedString(details, field); text != "" {
			return text
		}
	}
	return ""
}

// agProtoNestedString returns the UTF-8 string at field number of a nested
// message, or "" when it is absent. NUL runes are replaced, as in
// agProtoCollectStrings, so stored text stays valid for PostgreSQL.
func agProtoNestedString(msg agProtoField, number int) string {
	field, ok := agProtoFind(msg.Nested, number)
	if !ok {
		return ""
	}
	s, ok := agProtoString(field)
	if !ok {
		return ""
	}
	return strings.ReplaceAll(s, "\x00", "\uFFFD")
}

// antigravityUserInputText returns the typed text of a user-input step: the
// first text item of user_input.items, with any slash commands before it
// written as /name, trimmed; a bare slash command alone; or "" when there is
// neither. Later items are
// left out: in observed prompts they are harness wrappers such as T3 Code's
// runtime_info.
func antigravityUserInputText(fields []agProtoField) string {
	input, ok := agProtoFind(fields, agStepUserInputField)
	if !ok {
		return ""
	}
	var prefix strings.Builder
	for _, item := range input.Nested {
		if item.Number != agUserInputItemsField {
			continue
		}
		if name := antigravitySlashCommandName(item); name != "" {
			if prefix.Len() > 0 {
				prefix.WriteByte(' ')
			}
			prefix.WriteString("/" + name)
			continue
		}
		if text := agProtoNestedString(item, agTextOrScopeItemTextField); strings.TrimSpace(text) != "" {
			if first, _ := utf8.DecodeRuneInString(text); prefix.Len() > 0 && !unicode.IsSpace(first) {
				prefix.WriteByte(' ')
			}
			return strings.TrimSpace(prefix.String() + text)
		}
	}
	// A bare slash command, such as /compact, is the whole prompt.
	return prefix.String()
}

// antigravitySlashCommandName returns the slash command a TextOrScopeItem
// names, or "".
func antigravitySlashCommandName(item agProtoField) string {
	scope, ok := agProtoFind(item.Nested, agTextOrScopeItemItemField)
	if !ok {
		return ""
	}
	slash, ok := agProtoFind(scope.Nested, agContextScopeItemSlashCommandField)
	if !ok {
		return ""
	}
	info, ok := agProtoFind(slash.Nested, agSlashCommandScopeItemInfoField)
	if !ok {
		return ""
	}
	return agProtoNestedString(info, agSlashCommandInfoNameField)
}

// antigravityStepCreatedAt returns metadata.created_at, or the zero time when
// it is missing or outside the years 2000 to 2100, which a malformed payload
// can produce.
func antigravityStepCreatedAt(fields []agProtoField) time.Time {
	metadata, ok := agProtoFind(fields, agStepMetadataField)
	if !ok {
		return time.Time{}
	}
	created, ok := agProtoFind(metadata.Nested, agStepMetadataCreatedAtField)
	if !ok {
		return time.Time{}
	}
	sec, nanos, ok := agProtoTimestamp(created.Nested)
	if !ok || sec <= 946_684_800 || sec >= 4_102_444_800 {
		return time.Time{}
	}
	return time.Unix(sec, int64(nanos))
}

// readAntigravityAnnotation parses last_user_view_time from a
// pbtxt annotation file. Returns zero time on any failure.
func readAntigravityAnnotation(path string) time.Time {
	data, err := os.ReadFile(path)
	if err != nil {
		return time.Time{}
	}
	// last_user_view_time:{seconds:1779326586 nanos:959000000}
	i := strings.Index(string(data), "last_user_view_time")
	if i < 0 {
		return time.Time{}
	}
	rest := string(data[i:])
	j := strings.Index(rest, "seconds:")
	if j < 0 {
		return time.Time{}
	}
	rest = rest[j+len("seconds:"):]
	end := strings.IndexAny(rest, " \n\t}")
	if end < 0 {
		return time.Time{}
	}
	var sec int64
	if _, err := fmt.Sscanf(rest[:end], "%d", &sec); err != nil {
		return time.Time{}
	}
	return time.Unix(sec, 0)
}
