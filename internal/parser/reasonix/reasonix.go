package reasonix

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/ctxio"
	"go.kenn.io/agentsview/internal/parser"
)

// reasonixMessage represents a single line in a Reasonix JSONL
// transcript.
type reasonixMessage struct {
	CreatedAt        int64              `json:"createdAt"`
	Role             string             `json:"role"`
	Content          string             `json:"content"`
	ReasoningContent string             `json:"reasoning_content"`
	ToolCalls        []reasonixToolCall `json:"tool_calls"`
	ToolCallID       string             `json:"tool_call_id"`
}

// reasonixToolCall represents a tool call in a Reasonix message.
type reasonixToolCall struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// reasonixMetadata represents the .jsonl.meta sidecar file format.
type reasonixMetadata struct {
	ID            string `json:"id"`
	CreatedAt     string `json:"created_at"`
	UpdatedAt     string `json:"updated_at"`
	Scope         string `json:"scope"`
	WorkspaceRoot string `json:"workspace_root"`
	TopicTitle    string `json:"topic_title"`
	Model         string `json:"model"`
}

// reasonixSubagentMetadata represents the <ref>.meta.json sidecar file that
// Reasonix writes next to persisted sub-agent transcripts in sessions/subagents/.
type reasonixSubagentMetadata struct {
	Ref              string `json:"ref"`
	CreatedAt        string `json:"createdAt"`
	UpdatedAt        string `json:"updatedAt"`
	Kind             string `json:"kind"`
	Name             string `json:"name"`
	WorkspaceRoot    string `json:"workspaceRoot"`
	ParentSession    string `json:"parentSession"`
	ParentToolCallID string `json:"parentToolCallId"`
	Model            string `json:"model"`
}

// reasonixSessionBuilder accumulates state while scanning a
// Reasonix JSONL session file line by line.
type reasonixSessionBuilder struct {
	messages     []parser.ParsedMessage
	firstMessage string
	startedAt    time.Time
	endedAt      time.Time
	sessionID    string
	ordinal      int
	model        string
}

func newReasonixSessionBuilder() *reasonixSessionBuilder {
	return &reasonixSessionBuilder{}
}

// processLine handles a single non-empty, valid JSON line.
func (b *reasonixSessionBuilder) processLine(line string) error {
	var msg reasonixMessage
	if err := json.Unmarshal([]byte(line), &msg); err != nil {
		return nil //nolint:nilerr // Malformed provider records are skipped without discarding the transcript.
	}

	return b.processMessage(msg, time.Time{})
}

func (b *reasonixSessionBuilder) processMessage(msg reasonixMessage, timestamp time.Time) error {
	if msg.Role == "" {
		return nil
	}

	if msg.CreatedAt != 0 {
		timestamp = parser.CursorIDETime(msg.CreatedAt)
	}
	roleName := strings.ToLower(msg.Role)
	if roleName == "tool" {
		return b.processToolResult(msg, timestamp)
	}

	// Extract and normalize role
	var role parser.RoleType
	switch roleName {
	case "user":
		role = parser.RoleUser
	case "assistant":
		role = parser.RoleAssistant
	default:
		// Skip unsupported roles (system, tool, etc.)
		return nil
	}

	// Normalize content
	content := strings.TrimSpace(msg.Content)

	// For assistant messages, prepend reasoning content if present
	if role == parser.RoleAssistant && msg.ReasoningContent != "" {
		thinkBlock := "[Thinking]\n" + strings.TrimSpace(msg.ReasoningContent) + "\n[/Thinking]"
		if content != "" {
			content = thinkBlock + "\n\n" + content
		} else {
			content = thinkBlock
		}
	}

	// Extract tool calls
	hasToolUse := len(msg.ToolCalls) > 0
	var toolCalls []parser.ParsedToolCall
	for _, tc := range msg.ToolCalls {
		toolCalls = append(toolCalls, parser.ParsedToolCall{
			ToolUseID: tc.ID,
			ToolName:  tc.Name,
			Category:  parser.NormalizeToolCategory(tc.Name),
			InputJSON: tc.Arguments,
		})
	}

	// Skip messages with no content and no tool calls
	if content == "" && !hasToolUse {
		return nil
	}

	// Update first message for user messages
	if role == parser.RoleUser && b.firstMessage == "" && content != "" {
		b.firstMessage = parser.Truncate(
			strings.ReplaceAll(content, "\n", " "), 300,
		)
	}

	b.messages = append(b.messages, parser.ParsedMessage{
		Ordinal:       b.ordinal,
		Timestamp:     timestamp,
		Role:          role,
		Content:       content,
		ContentLength: len(content),
		HasThinking:   msg.ReasoningContent != "",
		HasToolUse:    hasToolUse,
		ToolCalls:     toolCalls,
		Model:         b.model,
	})
	b.ordinal++

	return nil
}

func (b *reasonixSessionBuilder) processToolResult(
	msg reasonixMessage, timestamp time.Time,
) error {
	if msg.ToolCallID == "" {
		return nil
	}

	content := msg.Content
	quoted, err := json.Marshal(content)
	if err != nil {
		return nil //nolint:nilerr // Malformed provider records are skipped without discarding the transcript.
	}

	b.messages = append(b.messages, parser.ParsedMessage{
		Ordinal:       b.ordinal,
		Timestamp:     timestamp,
		Role:          parser.RoleUser,
		Content:       "",
		ContentLength: len(content),
		ToolResults: []parser.ParsedToolResult{{
			ToolUseID:     msg.ToolCallID,
			ContentRaw:    string(quoted),
			ContentLength: len(content),
		}},
	})
	b.ordinal++

	return nil
}

func reasonixEventPath(path string) string {
	return strings.TrimSuffix(path, ".jsonl") + ".events.jsonl"
}

// Replay from an empty transcript. Indexes count raw messages, including
// roles that AgentsView doesn't display. Any applied record skips the checkpoint.
func (b *reasonixSessionBuilder) replayEvents(ctx context.Context, path string) (bool, error) {
	f, err := os.Open(path)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer f.Close()
	dec := jsontext.NewDecoder(ctxio.Reader{Context: ctx, Reader: f})
	count := 0
	replayed := false
	for {
		var event struct {
			CreatedAt time.Time         `json:"created_at"`
			Schema    int               `json:"schema_version"`
			Type      string            `json:"type"`
			Index     int               `json:"message_index"`
			Messages  []reasonixMessage `json:"messages"`
		}
		err := json.UnmarshalDecode(dec, &event)
		if event.Schema > 5 {
			return false, fmt.Errorf("%s: unsupported Reasonix event schema %d", path, event.Schema)
		}
		if err != nil {
			if _, ok := errors.AsType[*os.PathError](err); ok {
				return false, err
			}
			return replayed, ctx.Err()
		}
		switch {
		case event.Schema >= 1 && event.Type == "replace":
			// A replacement snapshots earlier turns, not their creation times.
			event.CreatedAt = time.Time{}
			b.messages = nil
			b.ordinal = 0
			b.firstMessage = ""
			count = 0
		case event.Schema >= 1 && event.Type == "append":
			if event.Index != count {
				return replayed, nil
			}
		default:
			if !replayed {
				return false, nil
			}
			return false, fmt.Errorf("%s: unsupported Reasonix event type %q (schema %d)", path, event.Type, event.Schema)
		}
		for _, msg := range event.Messages {
			if err := b.processMessage(msg, event.CreatedAt); err != nil {
				return false, err
			}
		}
		count += len(event.Messages)
		replayed = true
	}
}

// parseReasonixSession parses a Reasonix JSONL session file.
// Returns (nil, nil, nil, nil) if the file doesn't exist or
// contains no user/assistant messages.
func parseReasonixSession(
	ctx context.Context, path, machine string,
) (*parser.ParsedSession, []parser.ParsedMessage, []parser.ParsedUsageEvent, error) {
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil, nil, nil
		}
		return nil, nil, nil, fmt.Errorf("stat %s: %w", path, err)
	}

	b := newReasonixSessionBuilder()

	// Extract session ID from path
	b.sessionID = sessionIDFromReasonixPath(path)

	// Load metadata from .jsonl.meta sidecar if present.
	meta, err := loadReasonixMetadata(path)
	if err != nil {
		return nil, nil, nil, err
	}
	subMeta, err := loadReasonixSubagentMetadata(path)
	if err != nil {
		return nil, nil, nil, err
	}
	sessionName := ""
	cwd := ""
	project := ""
	parentSessionID := ""
	var relationshipType parser.RelationshipType
	if meta != nil {
		if meta.Model != "" {
			b.model = meta.Model
		}
		sessionName = strings.TrimSpace(meta.TopicTitle)
		cwd = strings.TrimSpace(meta.WorkspaceRoot)
		if cwd != "" {
			project = parser.ExtractProjectFromCwdWithBranchContext(ctx, cwd, "")
		}
		var gotStart, gotEnd bool
		var metaStart, metaEnd time.Time
		if meta.CreatedAt != "" {
			if t, err := time.Parse(time.RFC3339Nano, meta.CreatedAt); err == nil {
				metaStart = t
				gotStart = true
			}
		}
		if meta.UpdatedAt != "" {
			if t, err := time.Parse(time.RFC3339Nano, meta.UpdatedAt); err == nil {
				metaEnd = t
				gotEnd = true
			}
		}
		if gotStart && gotEnd {
			b.startedAt = metaStart
			b.endedAt = metaEnd
		}
	}
	if subMeta != nil {
		if b.model == "" && subMeta.Model != "" {
			b.model = subMeta.Model
		}
		if sessionName == "" {
			sessionName = strings.TrimSpace(subMeta.Name)
		}
		if cwd == "" {
			cwd = strings.TrimSpace(subMeta.WorkspaceRoot)
			if cwd != "" {
				project = parser.ExtractProjectFromCwdWithBranchContext(ctx, cwd, "")
			}
		}
		if parent := strings.TrimSpace(subMeta.ParentSession); parent != "" && parent != b.sessionID {
			parentSessionID = "reasonix:" + parent
			relationshipType = parser.RelSubagent
		}
		if b.startedAt.IsZero() && b.endedAt.IsZero() {
			var gotStart, gotEnd bool
			var metaStart, metaEnd time.Time
			if subMeta.CreatedAt != "" {
				if t, err := time.Parse(time.RFC3339Nano, subMeta.CreatedAt); err == nil {
					metaStart = t
					gotStart = true
				}
			}
			if subMeta.UpdatedAt != "" {
				if t, err := time.Parse(time.RFC3339Nano, subMeta.UpdatedAt); err == nil {
					metaEnd = t
					gotEnd = true
				}
			}
			if gotStart && gotEnd {
				b.startedAt = metaStart
				b.endedAt = metaEnd
			}
		}
	}

	replayed, err := b.replayEvents(ctx, reasonixEventPath(path))
	if err != nil {
		return nil, nil, nil, err
	}
	var malformedLines int
	if !replayed {
		f, err := os.Open(path)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("open %s: %w", path, err)
		}
		defer f.Close()

		lr := parser.NewLineReaderContext(ctx, f, parser.MaxLineSize)
		defer parser.ReleaseLineReader(lr)
		for line, ok := lr.Next(); ok; line, ok = lr.Next() {
			if line != "" {
				_ = b.processLine(line)
			}
		}
		if err := lr.Err(); err != nil {
			return nil, nil, nil,
				fmt.Errorf("reading reasonix %s: %w", path, err)
		}
		malformedLines = lr.SkippedLines()
	}

	// Filter: require at least one message with content.
	hasContent := false
	for _, m := range b.messages {
		if m.Content != "" {
			hasContent = true
			break
		}
	}
	if !hasContent {
		return nil, nil, nil, nil
	}

	if b.startedAt.IsZero() && b.endedAt.IsZero() {
		b.startedAt, b.endedAt = parser.CursorSessionBounds(b.messages, info.ModTime())
	}

	sessionID := "reasonix:" + b.sessionID

	userCount := 0
	for _, m := range b.messages {
		if m.Role == parser.RoleUser && m.Content != "" {
			userCount++
		}
	}

	sess := &parser.ParsedSession{
		MalformedLines:   malformedLines,
		ID:               sessionID,
		Project:          project,
		Machine:          machine,
		Agent:            parser.AgentReasonix,
		ParentSessionID:  parentSessionID,
		RelationshipType: relationshipType,
		Cwd:              cwd,
		FirstMessage:     b.firstMessage,
		SessionName:      sessionName,
		StartedAt:        b.startedAt,
		EndedAt:          b.endedAt,
		MessageCount:     len(b.messages),
		UserMessageCount: userCount,
		File: parser.FileInfo{
			Path:  path,
			Size:  info.Size(),
			Mtime: info.ModTime().UnixNano(),
		},
	}

	parser.AccumulateMessageTokenUsage(sess, b.messages)

	return sess, b.messages, nil, nil
}

// sessionIDFromReasonixPath extracts a session ID from a Reasonix
// file path. Handles project sessions, global sessions, subagents, and archive.
func sessionIDFromReasonixPath(path string) string {
	base := filepath.Base(path)

	// Strip .jsonl extension and .meta suffix if present
	if cut, ok := strings.CutSuffix(base, ".jsonl"); ok {
		base = cut
		if cut2, ok2 := strings.CutSuffix(base, ".meta"); ok2 {
			base = cut2
		}
	}

	// For project/global sessions, base is already the session ID
	// For subagents, base is like sa_20260612_105316_000000000_<hash>
	return base
}

// loadReasonixMetadata reads the .jsonl.meta sidecar file if it exists. A
// missing sidecar is valid, but an unreadable or malformed sidecar is returned
// as an error so sync does not overwrite previously parsed metadata with empty
// fields during partial writes.
func loadReasonixMetadata(transcriptPath string) (*reasonixMetadata, error) {
	metaPath := transcriptPath + ".meta"
	data, err := os.ReadFile(metaPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read reasonix metadata %s: %w", metaPath, err)
	}

	var meta reasonixMetadata
	if err := json.Unmarshal(data, &meta); err != nil {
		return nil, fmt.Errorf("parse reasonix metadata %s: %w", metaPath, err)
	}

	return &meta, nil
}

func reasonixSubagentMetaPath(transcriptPath string) string {
	return strings.TrimSuffix(transcriptPath, ".jsonl") + ".meta.json"
}

func loadReasonixSubagentMetadata(transcriptPath string) (*reasonixSubagentMetadata, error) {
	metaPath := reasonixSubagentMetaPath(transcriptPath)
	data, err := os.ReadFile(metaPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read reasonix subagent metadata %s: %w", metaPath, err)
	}
	var meta reasonixSubagentMetadata
	if err := json.Unmarshal(data, &meta, jsontext.AllowInvalidUTF8(true)); err != nil {
		return nil, fmt.Errorf("parse reasonix subagent metadata %s: %w", metaPath, err)
	}
	return &meta, nil
}

// discoverReasonixSessions discovers Reasonix sessions across
// four layouts: project sessions, global sessions, global subagents,
// and archive sessions.
func discoverReasonixSessions(reasonixDir string) []parser.DiscoveredFile {
	if reasonixDir == "" {
		return nil
	}

	var files []parser.DiscoveredFile

	// 1. Project sessions: {reasonixDir}/projects/{project}/sessions/*.jsonl
	projectsDir := filepath.Join(reasonixDir, "projects")
	if entries, err := os.ReadDir(projectsDir); err == nil {
		for _, projectEntry := range entries {
			if !projectEntry.IsDir() {
				continue
			}
			projectName := projectEntry.Name()
			sessionsDir := filepath.Join(
				projectsDir, projectName, "sessions",
			)
			if sessEntries, err := os.ReadDir(sessionsDir); err == nil {
				for _, sessEntry := range sessEntries {
					if sessEntry.IsDir() {
						if sessEntry.Name() == "subagents" {
							projSubDir := filepath.Join(sessionsDir, "subagents")
							if subEntries, err := os.ReadDir(projSubDir); err == nil {
								for _, sub := range subEntries {
									if !sub.IsDir() &&
										strings.HasSuffix(sub.Name(), ".jsonl") &&
										!strings.HasSuffix(sub.Name(), ".events.jsonl") &&
										!strings.HasSuffix(sub.Name(), ".meta") {
										files = append(files, parser.DiscoveredFile{
											Path:    filepath.Join(projSubDir, sub.Name()),
											Project: projectName,
											Agent:   parser.AgentReasonix,
										})
									}
								}
							}
							continue
						}
						// Check for {id}/{id}.jsonl inside
						sessionID := sessEntry.Name()
						candidate := filepath.Join(
							sessionsDir, sessionID,
							sessionID+".jsonl",
						)
						if _, err := os.Stat(candidate); err == nil {
							files = append(files, parser.DiscoveredFile{
								Path:    candidate,
								Project: projectName,
								Agent:   parser.AgentReasonix,
							})
						}
						continue
					}
					if strings.HasSuffix(sessEntry.Name(), ".jsonl") &&
						!strings.HasSuffix(sessEntry.Name(), ".meta") {
						files = append(files, parser.DiscoveredFile{
							Path:    filepath.Join(sessionsDir, sessEntry.Name()),
							Project: projectName,
							Agent:   parser.AgentReasonix,
						})
					}
				}
			}
		}
	}

	// 2. Global sessions: {reasonixDir}/sessions/*.jsonl
	globalSessDir := filepath.Join(reasonixDir, "sessions")
	if entries, err := os.ReadDir(globalSessDir); err == nil {
		for _, entry := range entries {
			if entry.IsDir() {
				// Skip subagents directory here (handled separately)
				if entry.Name() == "subagents" {
					continue
				}
				// If it's a directory, it should contain {id}.jsonl
				sessionID := entry.Name()
				candidate := filepath.Join(
					globalSessDir, sessionID, sessionID+".jsonl",
				)
				if _, err := os.Stat(candidate); err == nil {
					files = append(files, parser.DiscoveredFile{
						Path:  candidate,
						Agent: parser.AgentReasonix,
					})
				}
			} else if strings.HasSuffix(entry.Name(), ".jsonl") &&
				!strings.HasSuffix(entry.Name(), ".meta") {
				// Bare {id}.jsonl files
				path := filepath.Join(globalSessDir, entry.Name())
				files = append(files, parser.DiscoveredFile{
					Path:  path,
					Agent: parser.AgentReasonix,
				})
			}
		}
	}

	// 3. Global subagents: {reasonixDir}/sessions/subagents/*.jsonl
	subagentsDir := filepath.Join(globalSessDir, "subagents")
	if entries, err := os.ReadDir(subagentsDir); err == nil {
		for _, entry := range entries {
			if !entry.IsDir() &&
				strings.HasSuffix(entry.Name(), ".jsonl") &&
				!strings.HasSuffix(entry.Name(), ".meta") {
				path := filepath.Join(subagentsDir, entry.Name())
				files = append(files, parser.DiscoveredFile{
					Path:  path,
					Agent: parser.AgentReasonix,
				})
			}
		}
	}

	// 4. Archive sessions: {reasonixDir}/archive/*.jsonl
	archiveDir := filepath.Join(reasonixDir, "archive")
	if entries, err := os.ReadDir(archiveDir); err == nil {
		for _, entry := range entries {
			if !entry.IsDir() &&
				strings.HasSuffix(entry.Name(), ".jsonl") &&
				!strings.HasSuffix(entry.Name(), ".meta") {
				path := filepath.Join(archiveDir, entry.Name())
				files = append(files, parser.DiscoveredFile{
					Path:  path,
					Agent: parser.AgentReasonix,
				})
			}
		}
	}

	sort.Slice(files, func(i, j int) bool {
		return files[i].Path < files[j].Path
	})
	return files
}

// findReasonixSourceFile locates a Reasonix session file by
// session ID. Searches project, global, subagent, and archive layouts.
func findReasonixSourceFile(reasonixDir, rawID string) string {
	if reasonixDir == "" || rawID == "" {
		return ""
	}

	// Try project sessions: {reasonixDir}/projects/{project}/sessions/{id}/{id}.jsonl
	projectsDir := filepath.Join(reasonixDir, "projects")
	if entries, err := os.ReadDir(projectsDir); err == nil {
		for _, projectEntry := range entries {
			if !projectEntry.IsDir() {
				continue
			}
			candidate := filepath.Join(
				projectsDir, projectEntry.Name(), "sessions",
				rawID, rawID+".jsonl",
			)
			if _, err := os.Stat(candidate); err == nil {
				return candidate
			}
			candidate = filepath.Join(
				projectsDir, projectEntry.Name(), "sessions",
				rawID+".jsonl",
			)
			if _, err := os.Stat(candidate); err == nil {
				return candidate
			}
			candidate = filepath.Join(
				projectsDir, projectEntry.Name(), "sessions",
				"subagents", rawID+".jsonl",
			)
			if _, err := os.Stat(candidate); err == nil {
				return candidate
			}
		}
	}

	// Try global sessions: {reasonixDir}/sessions/{id}/{id}.jsonl
	candidate := filepath.Join(
		reasonixDir, "sessions", rawID, rawID+".jsonl",
	)
	if _, err := os.Stat(candidate); err == nil {
		return candidate
	}

	// Try bare global: {reasonixDir}/sessions/{id}.jsonl
	candidate = filepath.Join(reasonixDir, "sessions", rawID+".jsonl")
	if _, err := os.Stat(candidate); err == nil {
		return candidate
	}

	// Try subagents: {reasonixDir}/sessions/subagents/{id}.jsonl
	candidate = filepath.Join(
		reasonixDir, "sessions", "subagents", rawID+".jsonl",
	)
	if _, err := os.Stat(candidate); err == nil {
		return candidate
	}

	// Try archive: {reasonixDir}/archive/{id}.jsonl
	candidate = filepath.Join(reasonixDir, "archive", rawID+".jsonl")
	if _, err := os.Stat(candidate); err == nil {
		return candidate
	}

	return ""
}
