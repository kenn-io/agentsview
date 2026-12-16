package parser

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/tidwall/gjson"
)

type fxV2Frame struct {
	Version   int            `json:"v"`
	Seq       int64          `json:"seq"`
	Timestamp int64          `json:"ts"`
	Kind      string         `json:"kind"`
	ID        string         `json:"id"`
	Workspace string         `json:"workspace"`
	Role      string         `json:"role"`
	Parent    string         `json:"parent"`
	Type      string         `json:"type"`
	Key       string         `json:"key"`
	Data      jsontext.Value `json:"data"`
	Value     jsontext.Value `json:"value"`
}

// fxV2Scan rejects damaged records and tolerates a torn final write.
func fxV2Scan(ctx context.Context, path string, visit func(*fxV2Frame)) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	reader := newLineReaderContext(ctx, f, maxLineSize)
	defer releaseLineReader(reader)
	for {
		line, ok := reader.nextBytes()
		if reader.SkippedLines() > 0 {
			return errors.New("oversized fx log.jsonl frame")
		}
		if !ok {
			break
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		var frame fxV2Frame
		if err := json.Unmarshal(line, &frame); err != nil {
			if !reader.terminated && !jsontext.Value(line).IsValid(jsontext.AllowDuplicateNames(true), jsontext.AllowInvalidUTF8(true)) {
				break
			}
			return fmt.Errorf("invalid fx log.jsonl frame: %w", err)
		}
		if frame.Version < 1 || frame.Version > 2 {
			return fmt.Errorf("unsupported fx log.jsonl version: %d", frame.Version)
		}
		visit(&frame)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return reader.Err()
}

func fxV2Data(dir string, data jsontext.Value) jsontext.Value {
	hash := gjson.GetBytes(data, "$blob").Str
	if hash == "" {
		return data
	}
	if !vibeUnifiedSHA256.MatchString(hash) {
		return nil
	}
	body, ok := fxReadRegularFile(filepath.Join(dir, "blobs"), hash)
	if !ok || len(body) > maxPersistedToolResultSize || !jsontext.Value(body).IsValid() {
		return nil
	}
	return body
}

func fxV2MovedFiles(ctx context.Context, path string) (map[string]string, string, error) {
	var hash string
	err := fxV2Scan(ctx, path, func(frame *fxV2Frame) {
		if frame.Kind == "set" && frame.Key == "moved_files" {
			hash = gjson.GetBytes(frame.Value, "map").Str
		}
	})
	if err != nil {
		return nil, "", err
	}
	if !vibeUnifiedSHA256.MatchString(hash) {
		return nil, "", nil
	}
	body, ok := fxReadRegularFile(filepath.Join(filepath.Dir(path), "blobs"), hash)
	var moved map[string]string
	if ok && len(body) <= maxPersistedToolResultSize {
		if json.Unmarshal(body, &moved) != nil {
			moved = nil
		}
	}
	for handle, value := range moved {
		if !vibeUnifiedSHA256.MatchString(value) {
			delete(moved, handle)
		}
	}
	return moved, hash, nil
}

func fxV2ArtifactHash(ref string, moved map[string]string) string {
	if hash, ok := moved["tool-results/"+ref]; ok {
		return hash
	}
	if i := strings.LastIndexByte(ref, '-'); i >= 0 && len(ref)-i-1 >= 64 {
		hash := ref[i+1 : i+65]
		if vibeUnifiedSHA256.MatchString(hash) {
			return hash
		}
	}
	return ""
}

// fxV2Rewind cuts messages back to mark and restores the assistant message
// before it, which later turns can attach tool calls to.
func fxV2Rewind(messages []ParsedMessage, mark int, last ParsedMessage) []ParsedMessage {
	messages = messages[:mark]
	if mark > 0 {
		messages[mark-1] = last
	}
	return messages
}

// fxV2Turn tracks the start of a continued turn and the state it replaces.
type fxV2Turn struct {
	mark, certMark                 int
	last                           ParsedMessage
	chainMark, chainCertMark       int
	chainLast                      ParsedMessage
	previousMark, previousCertMark int
	previousLast                   ParsedMessage
	prompt                         string
	previousPrompt                 string
	continued, extends, stale      bool
	stopped                        []ParsedMessage
	stoppedLast                    ParsedMessage
	stoppedCert                    *fxCertifier
}

func fxV2Last(messages []ParsedMessage) ParsedMessage {
	if len(messages) == 0 {
		return ParsedMessage{}
	}
	last := messages[len(messages)-1]
	last.ToolCalls = append([]ParsedToolCall(nil), last.ToolCalls...)
	return last
}

func (t *fxV2Turn) start(messages []ParsedMessage, cert *fxCertifier) {
	if !t.stale {
		t.previousMark, t.previousCertMark, t.previousLast, t.previousPrompt = t.chainMark, t.chainCertMark, t.chainLast, t.prompt
	}
	t.mark, t.certMark, t.last = len(messages), cert.mark(), fxV2Last(messages)
	t.chainMark, t.chainCertMark, t.chainLast = t.mark, t.certMark, t.last
	t.prompt, t.continued, t.stale, t.stoppedCert = "", false, false, nil
}

func (t *fxV2Turn) item(frame *fxV2Frame, dir string, messages *[]ParsedMessage, cert **fxCertifier) bool {
	if t.stale {
		return true
	}
	switch frame.Type {
	case "turn_continued":
		t.continued = true
		t.extends = gjson.GetBytes(fxV2Data(dir, frame.Data), "extends").Bool()
		return true
	case "superseded":
		*messages = fxV2Rewind(*messages, t.mark, t.last)
		(*cert).rollback(t.certMark)
		if t.stoppedCert != nil {
			if t.mark > 0 {
				(*messages)[t.mark-1] = t.stoppedLast
			}
			*messages, *cert = append(*messages, t.stopped...), t.stoppedCert
		}
		t.stale = true
		return true
	case "user":
		text := gjson.GetBytes(fxV2Data(dir, frame.Data), "text").String()
		if t.continued && text == t.previousPrompt {
			t.continued = false
			t.chainMark, t.chainCertMark, t.chainLast, t.prompt = t.previousMark, t.previousCertMark, t.previousLast, t.previousPrompt
			if t.extends {
				return true
			}
			t.stopped = append([]ParsedMessage(nil), (*messages)[t.previousMark:]...)
			if t.previousMark > 0 {
				t.stoppedLast = (*messages)[t.previousMark-1]
				t.stoppedLast.ToolCalls = append([]ParsedToolCall(nil), t.stoppedLast.ToolCalls...)
			}
			t.stoppedCert = (*cert).clone()
			t.mark, t.certMark, t.last = t.previousMark, t.previousCertMark, t.previousLast
			*messages = fxV2Rewind(*messages, t.mark, t.last)
			(*cert).rollback(t.certMark)
		} else if t.prompt == "" {
			t.prompt = text
		}
	}
	return t.stale
}

func (t *fxV2Turn) finish(ctx context.Context, session *ParsedSession, messages *[]ParsedMessage, cert **fxCertifier) error {
	if t.stoppedCert != nil {
		old := append([]ParsedMessage(nil), t.stopped...)
		current := (*messages)[t.mark:]
		incomplete := len(current) < len(old)
		if t.mark > 0 && len((*messages)[t.mark-1].ToolCalls) < len(t.stoppedLast.ToolCalls) {
			incomplete = true
		}
		for i := 0; i < min(len(current), len(old)); i++ {
			if len(current[i].ToolCalls) < len(old[i].ToolCalls) || len(current[i].ToolResults) < len(old[i].ToolResults) {
				incomplete = true
			}
		}
		if incomplete {
			*messages = fxV2Rewind(*messages, t.mark, t.stoppedLast)
			*messages, *cert = append(*messages, old...), t.stoppedCert
		}
	}
	return fxV2FinishMessages(ctx, session, messages, *cert)
}

const fxMissingBlob = "fx_missing_blob"

func fxV2FinishMessages(ctx context.Context, session *ParsedSession, messages *[]ParsedMessage, cert *fxCertifier) error {
	kept := (*messages)[:0]
	for _, message := range *messages {
		if message.SourceSubtype == fxMissingBlob {
			message.Ordinal = len(kept)
			session.FxMissingMessages = append(session.FxMissingMessages, message)
			if len(message.ToolCalls) > 0 {
				kept = append(kept, ParsedMessage{Role: RoleAssistant, Timestamp: message.Timestamp, HasToolUse: true, ToolCalls: message.ToolCalls})
			}
		} else {
			kept = append(kept, message)
		}
	}
	*messages = kept
	session.FxNameFromFirst = session.SessionName == ""
	return fxFinishSession(ctx, session, kept, cert)
}

func fxV2MissingData(messages *[]ParsedMessage, frame *fxV2Frame, data jsontext.Value, timestamp time.Time) bool {
	if len(data) != 0 {
		return false
	}
	hash := gjson.GetBytes(frame.Data, "$blob").Str
	if vibeUnifiedSHA256.MatchString(hash) && (frame.Type == "user" || frame.Type == "assistant") {
		*messages = append(*messages, ParsedMessage{Role: RoleType(frame.Type), Timestamp: timestamp, SourceUUID: fmt.Sprintf("fxblob:%d:%s", frame.Seq, hash), SourceSubtype: fxMissingBlob})
	}
	return true
}

func fxV2AppendEvent(messages *[]ParsedMessage, event *fxEvent, frame *fxV2Frame, timestamp time.Time, fullOutput func(*fxToolResult, int) (string, bool), cert *fxCertifier) {
	before := len(*messages)
	fxAppendEvent(messages, event, timestamp, fullOutput)
	if len(*messages) > before {
		if hash := gjson.GetBytes(frame.Data, "$blob").Str; vibeUnifiedSHA256.MatchString(hash) {
			(*messages)[len(*messages)-1].SourceUUID = fmt.Sprintf("fxblob:%d:%s", frame.Seq, hash)
		}
	}
	cert.observe(event)
}

func parseFxV2Session(ctx context.Context, path, machine string) (*ParsedSession, []ParsedMessage, error) {
	moved, _, err := fxV2MovedFiles(ctx, path)
	if err != nil {
		return nil, nil, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, nil, err
	}
	dir := filepath.Dir(path)
	session := &ParsedSession{ID: "fx:" + filepath.Base(dir), Agent: AgentFx, Machine: machine, File: FileInfo{Path: path, Size: info.Size(), Mtime: info.ModTime().UnixNano()}}
	var messages []ParsedMessage
	var usage jsontext.Value
	cert := newFxCertifier()
	var turn fxV2Turn
	created := false
	fullOutput := func(result *fxToolResult, previewLen int) (string, bool) {
		hash := fxV2ArtifactHash(result.ArtifactRef, moved)
		if hash == "" {
			return "", false
		}
		return fxFullToolOutput(filepath.Join(dir, "blobs"), hash, result.StoredBytes, previewLen)
	}
	err = fxV2Scan(ctx, path, func(frame *fxV2Frame) {
		timestamp := time.UnixMilli(frame.Timestamp).UTC()
		if session.StartedAt.IsZero() {
			session.StartedAt = timestamp
		}
		if timestamp.After(session.EndedAt) {
			session.EndedAt = timestamp
		}
		switch frame.Kind {
		case "session_created":
			created = true
			session.Cwd = frame.Workspace
			if frame.Role == "child" && fxSessionIDValid(frame.Parent) {
				session.ParentSessionID, session.RelationshipType = "fx:"+frame.Parent, RelSubagent
			}
		case "set":
			switch frame.Key {
			case "title":
				_ = json.Unmarshal(frame.Value, &session.SessionName)
			case "workspace":
				_ = json.Unmarshal(frame.Value, &session.Cwd)
			case "usage":
				usage = append(usage[:0], frame.Value...)
			}
		case "turn_started":
			turn.start(messages, cert)
		case "item", "compacted":
			if frame.Kind == "item" && turn.item(frame, dir, &messages, &cert) {
				return
			}
			kind, data := frame.Type, fxV2Data(dir, frame.Data)
			if frame.Kind == "compacted" {
				kind = "context_checkpoint"
				summary := gjson.GetBytes(data, "summary.text")
				if !summary.Exists() {
					summary = gjson.GetBytes(data, "summary")
				}
				data, _ = json.Marshal(map[string]string{"summary": summary.String()})
			}
			switch kind {
			case "turn_end":
				kind = "turn_completed"
			case "interruption":
				kind = "interrupted"
			case "user", "steering", "assistant", "tool_call", "tool_result", "context_checkpoint":
			default:
				return
			}
			if fxV2MissingData(&messages, frame, data, timestamp) {
				return
			}
			raw, err := json.Marshal(map[string]jsontext.Value{kind: data})
			if err != nil {
				return
			}
			var event fxEvent
			if json.Unmarshal(raw, &event) != nil {
				return
			}
			fxV2AppendEvent(&messages, &event, frame, timestamp, fullOutput, cert)
		}
	})
	if err != nil {
		return nil, nil, err
	}
	if !created {
		return nil, nil, nil
	}
	session.Project = ExtractProjectFromCwdWithBranchContext(ctx, session.Cwd, "")
	if err := turn.finish(ctx, session, &messages, &cert); err != nil {
		return nil, nil, err
	}
	session.FxMissingLegacyUsage, session.UsageEvents = true, fxUsageEvents(filepath.Join(filepath.Dir(filepath.Dir(dir)), filepath.Base(dir)), filepath.Base(dir), session.ID, session.EndedAt, session.StartedAt)
	if usage != nil {
		var totals fxUsageModel
		if json.Unmarshal(usage, &totals) == nil && totals != (fxUsageModel{}) {
			event := fxUsageEvent(&totals, session.ID, timeString(session.EndedAt, session.StartedAt))
			event.DedupKey += "|v2"
			session.UsageEvents = append(session.UsageEvents, event)
		}
	}
	session.TotalOutputTokens, session.HasTotalOutputTokens, _, _ = UsageEventTokenAggregate(session.UsageEvents)
	return session, messages, nil
}

func fxV2SourceSize(ctx context.Context, path string, size int64) (int64, error) {
	moved, mapHash, err := fxV2MovedFiles(ctx, path)
	if err != nil {
		return 0, err
	}
	dir := filepath.Join(filepath.Dir(path), "blobs")
	size += fxV2BlobSize(dir, mapHash)
	err = fxV2Scan(ctx, path, func(frame *fxV2Frame) {
		if frame.Kind != "item" && frame.Kind != "compacted" {
			return
		}
		size += fxV2BlobSize(dir, gjson.GetBytes(frame.Data, "$blob").Str)
		data := fxV2Data(filepath.Dir(path), frame.Data)
		size += fxV2BlobSize(dir, fxV2ArtifactHash(gjson.GetBytes(data, "artifact_ref").Str, moved))
	})
	return size, err
}

func fxV2BlobSize(dir, hash string) int64 {
	if vibeUnifiedSHA256.MatchString(hash) {
		if info, err := os.Lstat(filepath.Join(dir, hash)); err == nil && info.Mode().IsRegular() {
			return min(info.Size(), int64(maxPersistedToolResultSize))
		}
	}
	return 0
}
