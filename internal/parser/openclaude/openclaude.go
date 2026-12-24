package openclaude

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/tidwall/gjson"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/claude"
	"go.kenn.io/agentsview/internal/parser/sourceset"
)

var _ sourceset.SourceSet = (*openClaudeSourceSet)(nil)

type openClaudeSource struct {
	Root string
	Path string
}

type openClaudeSourceSet struct {
	roots []string
}

func NewProviderFactory(def parser.AgentDef) parser.ProviderFactory {
	return sourceset.NewSourceSetFactory(
		def,
		openClaudeProviderCapabilities(),
		func(cfg parser.ProviderConfig) sourceset.SourceSet {
			return newOpenClaudeSourceSet(cfg.Roots)
		},
	)
}

func openClaudeProviderCapabilities() parser.Capabilities {
	return parser.Capabilities{
		Source: parser.SourceCapabilities{
			DiscoverSources:      parser.CapabilitySupported,
			StreamingDiscovery:   parser.CapabilitySupported,
			WatchSources:         parser.CapabilitySupported,
			ClassifyChangedPath:  parser.CapabilitySupported,
			FindSource:           parser.CapabilitySupported,
			CompositeFingerprint: parser.CapabilitySupported,
			IncrementalAppend:    parser.CapabilityNotApplicable,
			MultiSessionSource:   parser.CapabilityNotApplicable,
			PerSessionErrors:     parser.CapabilityNotApplicable,
			ExcludedSessions:     parser.CapabilityNotApplicable,
			ForceReplaceOnParse:  parser.CapabilitySupported,
		},
		Content: parser.ContentCapabilities{
			FirstMessage:         parser.CapabilitySupported,
			SessionName:          parser.CapabilitySupported,
			Cwd:                  parser.CapabilitySupported,
			GitBranch:            parser.CapabilitySupported,
			Relationships:        parser.CapabilitySupported,
			Thinking:             parser.CapabilitySupported,
			ToolCalls:            parser.CapabilitySupported,
			ToolResults:          parser.CapabilitySupported,
			PerMessageTokenUsage: parser.CapabilitySupported,
			TerminationStatus:    parser.CapabilitySupported,
			MalformedLineCount:   parser.CapabilitySupported,
			Model:                parser.CapabilitySupported,
			StopReason:           parser.CapabilitySupported,
		},
	}
}

func newOpenClaudeSourceSet(roots []string) openClaudeSourceSet {
	return openClaudeSourceSet{roots: sourceset.CleanJSONLRoots(roots)}
}

func (s openClaudeSourceSet) Discover(ctx context.Context) ([]parser.SourceRef, error) {
	var sources []parser.SourceRef
	seen := make(map[string]struct{})
	for _, root := range s.roots {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		for _, file := range claude.ClaudeProjectSessionFiles(root) {
			source, ok := s.discoveredSourceRef(root, file)
			if !ok {
				continue
			}
			parser.AddJSONLSource(source, &sources, seen)
		}
	}
	parser.SortJSONLSources(sources)
	return sources, nil
}

func (s openClaudeSourceSet) DiscoverEach(
	ctx context.Context, yield func(parser.SourceRef) error,
) error {
	for _, root := range s.roots {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := s.streamLocalRoot(ctx, root, yield); err != nil {
			return err
		}
	}
	return nil
}

// streamLocalRoot enumerates one local projects root. Project directories
// resolve through StreamingDirCandidateOrIncomplete so followed symlinked
// projects are descended exactly as Discover's IsDirOrSymlink walk does, and
// a symlink whose target cannot be resolved surfaces DiscoveryIncompleteError
// instead of reading as absent: reconciliation treats a clean DiscoverEach as
// authoritative and would tombstone every session beneath the symlink.
func (s openClaudeSourceSet) streamLocalRoot(
	ctx context.Context, root string, yield func(parser.SourceRef) error,
) error {
	var incomplete error
	err := parser.StreamDirectoryEntries(ctx, root, func(project os.DirEntry) error {
		isProjectDir, dirErr := parser.StreamingDirCandidateOrIncomplete(
			parser.AgentOpenClaude, "OpenClaude project directory", project, root,
		)
		if dirErr != nil {
			incomplete = errors.Join(incomplete, dirErr)
			return nil
		}
		if !isProjectDir {
			return nil
		}
		projectRoot := filepath.Join(root, project.Name())
		err := parser.StreamDirectoryTreeRecursive(ctx, projectRoot, func(
			path string, entry os.DirEntry,
		) error {
			if !strings.HasSuffix(entry.Name(), ".jsonl") {
				return nil
			}
			source, ok := s.sourceRef(root, path)
			if !ok {
				return nil
			}
			return yield(source)
		})
		if err == nil {
			return nil
		}
		if _, ok := parser.DiscoveryYieldCause(err); ok {
			return err
		}
		if ctx.Err() != nil {
			return err
		}
		incomplete = errors.Join(incomplete, err)
		return nil
	})
	if cause, ok := parser.DiscoveryYieldCause(err); ok {
		return cause
	}
	return errors.Join(incomplete, err)
}

func (s openClaudeSourceSet) discoveredSourceRef(
	root string, file parser.DiscoveredFile,
) (parser.SourceRef, bool) {
	return s.sourceRef(root, file.Path)
}

func (s openClaudeSourceSet) WatchPlan(context.Context) (parser.WatchPlan, error) {
	roots := make([]parser.WatchRoot, 0, len(s.roots))
	for _, root := range s.roots {
		roots = append(roots, parser.WatchRoot{
			Path:         root,
			Recursive:    true,
			IncludeGlobs: []string{"*.jsonl"},
			DebounceKey:  string(parser.AgentOpenClaude) + ":projects:" + root,
		})
	}
	return parser.WatchPlan{Roots: roots}, nil
}

func (s openClaudeSourceSet) SourcesForChangedPath(
	ctx context.Context,
	req parser.ChangedPathRequest,
) ([]parser.SourceRef, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	allowMissing := sourceset.JSONLMissingPathFallbackAllowed(req) ||
		claude.ClaudeChangedPathPresentButUnstatable(req.Path)
	if req.WatchRoot != "" {
		root := filepath.Clean(req.WatchRoot)
		if !s.hasRoot(root) {
			return nil, nil
		}
		source, ok := s.sourceForChangedPath(root, req.Path, allowMissing)
		if !ok {
			return nil, nil
		}
		return []parser.SourceRef{source}, nil
	}
	for _, root := range s.roots {
		source, ok := s.sourceForChangedPath(root, req.Path, allowMissing)
		if ok {
			return []parser.SourceRef{source}, nil
		}
	}
	return nil, nil
}

func (s openClaudeSourceSet) FindSource(
	ctx context.Context,
	req parser.FindSourceRequest,
) (parser.SourceRef, bool, error) {
	if err := ctx.Err(); err != nil {
		return parser.SourceRef{}, false, err
	}
	for _, path := range []string{req.StoredFilePath, req.FingerprintKey} {
		if path == "" {
			continue
		}
		for _, root := range s.roots {
			if source, ok := s.sourceForPath(root, path); ok {
				return source, true, nil
			}
		}
	}
	if req.RawSessionID == "" {
		return parser.SourceRef{}, false, nil
	}
	for _, root := range s.roots {
		path := parser.ClaudeFindSourceFile(root, req.RawSessionID)
		if path == "" {
			continue
		}
		if source, ok := s.sourceRef(root, path); ok {
			return source, true, nil
		}
	}
	return parser.SourceRef{}, false, nil
}

func (s openClaudeSourceSet) Fingerprint(
	ctx context.Context,
	source parser.SourceRef,
) (parser.SourceFingerprint, error) {
	if err := ctx.Err(); err != nil {
		return parser.SourceFingerprint{}, err
	}
	path, ok := s.pathFromSource(source)
	if !ok {
		return parser.SourceFingerprint{}, errors.New("openclaude source path unavailable")
	}
	info, err := os.Stat(path)
	if err != nil {
		return parser.SourceFingerprint{}, fmt.Errorf("stat %s: %w", path, err)
	}
	if info.IsDir() {
		return parser.SourceFingerprint{}, fmt.Errorf("stat %s: source is a directory", path)
	}
	hash, err := sourceset.HashJSONLSourceFileContext(ctx, path)
	if err != nil {
		return parser.SourceFingerprint{}, err
	}
	inode, device := parser.SourceFileIdentity(info)
	return parser.SourceFingerprint{
		Key:     parser.FirstNonEmptyJSONLString(source.FingerprintKey, source.Key, path),
		Size:    info.Size(),
		MTimeNS: info.ModTime().UnixNano(),
		Inode:   inode,
		Device:  device,
		Hash:    hash,
	}, nil
}

func (s openClaudeSourceSet) Parse(
	ctx context.Context,
	req parser.ParseRequest,
) (parser.ParseOutcome, error) {
	if err := ctx.Err(); err != nil {
		return parser.ParseOutcome{}, err
	}
	path, ok := s.pathFromSource(req.Source)
	if !ok {
		return parser.ParseOutcome{}, errors.New("openclaude source path unavailable")
	}
	machine := parser.FirstNonEmptyJSONLString(req.Machine)
	project := parser.GetProjectName(parser.FirstNonEmptyJSONLString(
		req.Source.ProjectHint,
		filepath.Base(filepath.Dir(path)),
	))
	sess, msgs, err := parseOpenClaudeSession(ctx, path, project, machine)
	if err != nil {
		return parser.ParseOutcome{}, err
	}
	if sess == nil {
		return parser.ParseOutcome{
			ResultSetComplete: true,
			SkipReason:        parser.SkipNoSession,
		}, nil
	}
	if req.Fingerprint.Hash != "" {
		sess.File.Hash = req.Fingerprint.Hash
	}
	return parser.ParseOutcome{
		Results: []parser.ParseResultOutcome{{
			Result: parser.ParseResult{
				Session:  *sess,
				Messages: msgs,
			},
			DataVersion: parser.DataVersionCurrent,
		}},
		ResultSetComplete: true,
		ForceReplace:      true,
	}, nil
}

func (s openClaudeSourceSet) pathFromSource(source parser.SourceRef) (string, bool) {
	switch src := source.Opaque.(type) {
	case openClaudeSource:
		return src.Path, src.Path != ""
	case *openClaudeSource:
		if src != nil && src.Path != "" {
			return src.Path, true
		}
	case sourceset.MaterializedFileSource:
		return src.Path, src.Path != ""
	}
	for _, candidate := range []string{
		source.DisplayPath,
		source.FingerprintKey,
		source.Key,
	} {
		for _, root := range s.roots {
			if ref, ok := s.sourceForPath(root, candidate); ok {
				src := ref.Opaque.(openClaudeSource)
				return src.Path, true
			}
		}
	}
	return "", false
}

func (s openClaudeSourceSet) sourceForPath(root, path string) (parser.SourceRef, bool) {
	return s.sourceForChangedPath(root, path, false)
}

func (s openClaudeSourceSet) sourceForChangedPath(
	root, path string, allowMissing bool,
) (parser.SourceRef, bool) {
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	if allowMissing {
		return s.sourceRefFromPath(root, path)
	}
	return s.sourceRef(root, path)
}

func (s openClaudeSourceSet) sourceRef(root, path string) (parser.SourceRef, bool) {
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	if !parser.IsRegularFile(path) {
		return parser.SourceRef{}, false
	}
	return s.sourceRefFromPath(root, path)
}

func (s openClaudeSourceSet) sourceRefFromPath(
	root, path string,
) (parser.SourceRef, bool) {
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	project, ok := claude.ClaudeProjectHintFromPath(root, path)
	if !ok {
		return parser.SourceRef{}, false
	}
	return parser.SourceRef{
		Provider:       parser.AgentOpenClaude,
		Key:            path,
		DisplayPath:    path,
		FingerprintKey: path,
		ProjectHint:    project,
		Opaque: openClaudeSource{
			Root: root,
			Path: path,
		},
	}, true
}

func (s openClaudeSourceSet) hasRoot(root string) bool {
	for _, configured := range s.roots {
		if parser.SamePath(root, configured) {
			return true
		}
	}
	return false
}

func parseOpenClaudeSession(
	ctx context.Context, path, project, machine string,
) (*parser.ParsedSession, []parser.ParsedMessage, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, nil, fmt.Errorf("stat %s: %w", path, err)
	}

	f, err := os.Open(path)
	if err != nil {
		return nil, nil, fmt.Errorf("open %s: %w", path, err)
	}
	defer f.Close()

	lr := parser.NewLineReaderContext(ctx, f, parser.MaxLineSize)
	defer parser.ReleaseLineReader(lr)
	lastLine := ""
	malformedLines := 0
	ordinal := 0
	var (
		messages       []parser.ParsedMessage
		queuedCommands []claude.ClaudeAttachment
		startedAt      time.Time
		endedAt        time.Time
		firstUser      string
		userCount      int
		sessionID      = strings.TrimSuffix(filepath.Base(path), ".jsonl")
		sessionName    string
		customTitle    string
		aiTitle        string
		cwd            string
		gitBranch      string
	)

	for {
		line, ok := lr.Next()
		if !ok {
			break
		}
		lastLine = line
		if !gjson.Valid(line) {
			malformedLines++
			continue
		}

		switch strings.TrimSpace(gjson.Get(line, "type").Str) {
		case "attachment":
			if qc, ok := extractOpenClaudeQueuedCommand(ctx, line); ok {
				queuedCommands = append(queuedCommands, qc)
			}
			continue
		case "custom-title":
			if v := strings.TrimSpace(gjson.Get(line, "customTitle").Str); v != "" {
				customTitle = v
			}
			continue
		case "ai-title":
			if v := strings.TrimSpace(gjson.Get(line, "aiTitle").Str); v != "" {
				aiTitle = v
			}
			continue
		}

		if ts := claude.ExtractTimestamp(line); !ts.IsZero() {
			if startedAt.IsZero() || ts.Before(startedAt) {
				startedAt = ts
			}
			if ts.After(endedAt) {
				endedAt = ts
			}
		}

		if sessionName == "" {
			if v := strings.TrimSpace(gjson.Get(line, "sessionName").Str); v != "" {
				sessionName = v
			}
		}
		if cwd == "" {
			if v := strings.TrimSpace(gjson.Get(line, "cwd").Str); v != "" {
				cwd = v
			}
		}
		if gitBranch == "" {
			if v := strings.TrimSpace(gjson.Get(line, "gitBranch").Str); v != "" {
				gitBranch = v
			}
		}

		if isOpenClaudeCompactBoundary(line) {
			content, _, _, _, _, _, _ := parser.ExtractTextContent(ctx,
				gjson.Get(line, "message.content"),
			)
			messages = append(messages, parser.ParsedMessage{
				Ordinal:           ordinal,
				Role:              parser.RoleAssistant,
				Content:           content,
				Timestamp:         claude.ExtractTimestamp(line),
				IsSystem:          true,
				ContentLength:     len(content),
				SourceType:        "system",
				SourceSubtype:     "compact_boundary",
				SourceUUID:        gjson.Get(line, "uuid").Str,
				SourceParentUUID:  gjson.Get(line, "parentUuid").Str,
				IsCompactBoundary: true,
				IsSidechain:       gjson.Get(line, "isSidechain").Bool(),
			})
			ordinal++
			continue
		}

		role := strings.TrimSpace(gjson.Get(line, "message.role").Str)
		if role == "" {
			role = strings.TrimSpace(gjson.Get(line, "type").Str)
		}
		switch role {
		case "user", "assistant", "system":
		default:
			continue
		}
		if role == "user" && gjson.Get(line, "isMeta").Bool() {
			continue
		}

		content := gjson.Get(line, "message.content")
		text, thinkingText, dialogueText, hasThinking, hasToolUse, toolCalls, toolResults := parser.ExtractTextContent(ctx, content)
		if strings.TrimSpace(text) == "" && len(toolResults) == 0 &&
			len(toolCalls) == 0 && role != "system" {
			continue
		}

		if role == "system" {
			messages = append(messages, parser.ParsedMessage{
				Ordinal:          ordinal,
				Role:             parser.RoleSystem,
				Content:          text,
				DialogueText:     new(dialogueText),
				ThinkingText:     thinkingText,
				Timestamp:        claude.ExtractTimestamp(line),
				HasThinking:      hasThinking,
				HasToolUse:       hasToolUse,
				IsSystem:         true,
				ContentLength:    len(text),
				ToolCalls:        toolCalls,
				ToolResults:      toolResults,
				SourceType:       "system",
				SourceSubtype:    strings.TrimSpace(gjson.Get(line, "subtype").Str),
				SourceUUID:       gjson.Get(line, "uuid").Str,
				SourceParentUUID: gjson.Get(line, "parentUuid").Str,
				IsSidechain:      gjson.Get(line, "isSidechain").Bool(),
			})
			ordinal++
			continue
		}

		if role == "user" && strings.TrimSpace(text) == "" &&
			len(toolResults) == 0 {
			continue
		}

		msg := parser.ParsedMessage{
			Ordinal:            ordinal,
			Role:               parser.RoleType(role),
			Content:            text,
			DialogueText:       new(dialogueText),
			ThinkingText:       thinkingText,
			Timestamp:          claude.ExtractTimestamp(line),
			HasThinking:        hasThinking,
			HasToolUse:         hasToolUse,
			ContentLength:      len(text),
			ToolCalls:          toolCalls,
			ToolResults:        toolResults,
			SourceType:         role,
			SourceUUID:         gjson.Get(line, "uuid").Str,
			SourceParentUUID:   gjson.Get(line, "parentUuid").Str,
			IsSidechain:        gjson.Get(line, "isSidechain").Bool(),
			TokenPresenceKnown: role == "assistant",
		}
		if role == "assistant" {
			extractOpenClaudeTokenFields(&msg, line)
			msg.StopReason = gjson.Get(line, "message.stop_reason").Str
		}
		messages = append(messages, msg)
		ordinal++
		if role == "user" && strings.TrimSpace(text) != "" {
			userCount++
			if firstUser == "" {
				firstUser = parser.Truncate(strings.ReplaceAll(text, "\n", " "), 300)
			}
		}
	}

	if err := lr.Err(); err != nil {
		return nil, nil, fmt.Errorf("reading %s: %w", path, err)
	}

	isTruncated := lastLine != "" &&
		strings.TrimSpace(lastLine) != "" &&
		!gjson.Valid(lastLine) &&
		!parser.FileEndsWithNewline(f, info.Size())

	if len(messages) == 0 && len(queuedCommands) == 0 {
		return nil, nil, nil
	}

	if len(queuedCommands) > 0 {
		messages, err = claude.MergeQueuedCommandsContext(
			ctx, messages, queuedCommands, 0, openClaudeQueuedCommandMessage,
		)
		if err != nil {
			return nil, nil, err
		}
		firstUser, userCount, err = parser.FirstMessageAndUserCountContext(ctx, messages)
		if err != nil {
			return nil, nil, err
		}
		for _, qc := range queuedCommands {
			if qc.Timestamp.After(endedAt) {
				endedAt = qc.Timestamp
			}
			if !qc.Timestamp.IsZero() &&
				(startedAt.IsZero() || qc.Timestamp.Before(startedAt)) {
				startedAt = qc.Timestamp
			}
		}
	}

	if customTitle != "" {
		sessionName = customTitle
	} else if aiTitle != "" {
		sessionName = aiTitle
	}

	project = parser.FirstNonEmptyJSONLString(project, parser.GetProjectName(filepath.Base(filepath.Dir(path))))
	if project == "" {
		project = "unknown"
	}

	parentSessionID, relationshipType := openClaudeRelationship(path, sessionID)
	sess := &parser.ParsedSession{
		ID:               openClaudeSessionID(sessionID),
		Project:          project,
		Machine:          machine,
		Agent:            parser.AgentOpenClaude,
		ParentSessionID:  parentSessionID,
		RelationshipType: relationshipType,
		Cwd:              cwd,
		GitBranch:        gitBranch,
		FirstMessage:     firstUser,
		SessionName:      sessionName,
		StartedAt:        startedAt,
		EndedAt:          endedAt,
		MessageCount:     len(messages),
		UserMessageCount: userCount,
		MalformedLines:   malformedLines + lr.SkippedLines(),
		IsTruncated:      isTruncated,
		File: parser.FileInfo{
			Path:  path,
			Size:  info.Size(),
			Mtime: info.ModTime().UnixNano(),
		},
	}
	parser.AccumulateMessageTokenUsage(sess, messages)
	sess.TerminationStatus = parser.Classify(
		messages,
		claude.LastAssistantStopReason(openClaudeSemanticMessages(messages)),
		isTruncated,
	)
	return sess, messages, nil
}

func openClaudeRelationship(
	path, sessionID string,
) (string, parser.RelationshipType) {
	parent := claude.ClaudeCompanionParentSessionID(path, sessionID)
	if parent == "" {
		return "", parser.RelNone
	}
	return openClaudeSessionID(parent), parser.RelSubagent
}

func openClaudeSemanticMessages(messages []parser.ParsedMessage) []parser.ParsedMessage {
	filtered := make([]parser.ParsedMessage, 0, len(messages))
	for _, msg := range messages {
		if msg.IsSystem {
			continue
		}
		filtered = append(filtered, msg)
	}
	return filtered
}

func extractOpenClaudeQueuedCommand(ctx context.Context, line string) (claude.ClaudeAttachment, bool) {
	attachment := gjson.Get(line, "attachment")
	if attachment.Get("type").Str != "queued_command" {
		return claude.ClaudeAttachment{}, false
	}
	if attachment.Get("commandMode").Str != "prompt" {
		return claude.ClaudeAttachment{}, false
	}
	if attachment.Get("isMeta").Bool() || attachment.Get("origin").Exists() {
		return claude.ClaudeAttachment{}, false
	}

	prompt, _, _, _, _, _, _ := parser.ExtractTextContent(ctx, attachment.Get("prompt"))
	if strings.TrimSpace(prompt) == "" {
		return claude.ClaudeAttachment{}, false
	}

	return claude.ClaudeAttachment{
		Prompt:    prompt,
		Timestamp: claude.ExtractTimestamp(line),
	}, true
}

func openClaudeQueuedCommandMessage(q claude.ClaudeAttachment) parser.ParsedMessage {
	return parser.ParsedMessage{
		Role:          parser.RoleUser,
		Content:       q.Prompt,
		Timestamp:     q.Timestamp,
		ContentLength: len(q.Prompt),
		SourceType:    "user",
		SourceSubtype: "queued_command",
	}
}

func openClaudeSessionID(id string) string {
	id = strings.TrimSpace(id)
	if id == "" || strings.HasPrefix(id, "openclaude:") {
		return id
	}
	return "openclaude:" + id
}

func isOpenClaudeCompactBoundary(line string) bool {
	if gjson.Get(line, "isCompactSummary").Bool() {
		return true
	}
	if gjson.Get(line, "compact_boundary").Bool() {
		return true
	}
	switch strings.TrimSpace(gjson.Get(line, "subtype").Str) {
	case "compact_boundary", "compact-summary", "compact_summary":
		return true
	}
	return strings.TrimSpace(gjson.Get(line, "type").Str) == "compact_boundary"
}

func extractOpenClaudeTokenFields(msg *parser.ParsedMessage, line string) {
	msg.Model = gjson.Get(line, "message.model").String()

	usageResult := gjson.Get(line, "message.usage")
	if usageResult.Exists() {
		msg.TokenUsage = jsontext.Value(usageResult.Raw)
		msg.HasOutputTokens = usageResult.Get("output_tokens").Exists()
		msg.HasContextTokens = usageResult.Get("input_tokens").Exists() ||
			usageResult.Get("cache_creation_input_tokens").Exists() ||
			usageResult.Get("cache_read_input_tokens").Exists()

		input := int(usageResult.Get("input_tokens").Int())
		cacheCreation := int(usageResult.Get("cache_creation_input_tokens").Int())
		cacheRead := int(usageResult.Get("cache_read_input_tokens").Int())
		msg.OutputTokens = int(usageResult.Get("output_tokens").Int())
		msg.ContextTokens = input + cacheCreation + cacheRead
	}
}
