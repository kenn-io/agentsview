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
	cert := newFxRollbackCertifier()
	mark, certMark := 0, 0
	var last, previousLast ParsedMessage
	previousMark, previousCertMark := 0, 0
	// A continued turn may span several turn_started frames; its replay starts
	// at the first one, while mark still tracks the current frame for rollback.
	chainMark, chainCertMark := 0, 0
	var chainLast ParsedMessage
	var stopped []ParsedMessage
	var stoppedCert *fxCertifier
	var stoppedLast ParsedMessage
	stale, created := false, false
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
			previousMark, previousCertMark, previousLast = chainMark, chainCertMark, chainLast
			mark, certMark, stale, stopped = len(messages), cert.mark(), false, nil
			stoppedCert = nil
			// Tool calls can attach to an assistant from the previous turn. Save its
			// slices as well as its fields so appends cannot overwrite the snapshot.
			if mark > 0 {
				last = messages[mark-1]
				last.ToolCalls = append([]ParsedToolCall(nil), last.ToolCalls...)
			}
			chainMark, chainCertMark, chainLast = mark, certMark, last
		case "item", "compacted":
			if frame.Kind == "item" && frame.Type == "turn_continued" {
				chainMark, chainCertMark, chainLast = previousMark, previousCertMark, previousLast
				if gjson.GetBytes(fxV2Data(dir, frame.Data), "extends").Bool() {
					return
				}
				// Copy-format continuations replay the previous turn in full.
				stopped, stoppedCert = append([]ParsedMessage(nil), messages[previousMark:]...), cert.clone()
				if previousMark > 0 {
					stoppedLast = messages[previousMark-1]
					stoppedLast.ToolCalls = append([]ParsedToolCall(nil), stoppedLast.ToolCalls...)
				}
				mark, certMark, last = previousMark, previousCertMark, previousLast
				messages = fxV2Rewind(messages, mark, last)
				cert.rollback(certMark)
				return
			}
			if frame.Kind == "item" && frame.Type == "superseded" {
				messages = fxV2Rewind(messages, mark, last)
				cert.rollback(certMark)
				if stoppedCert != nil {
					if mark > 0 {
						messages[mark-1] = stoppedLast
					}
					messages, cert = append(messages, stopped...), stoppedCert
				}
				stale = true
				return
			}
			if stale && frame.Kind == "item" {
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
			if len(data) == 0 {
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
			fxAppendEvent(&messages, &event, timestamp, fullOutput)
			cert.observe(&event)
		}
	})
	if err != nil {
		return nil, nil, err
	}
	if !created {
		return nil, nil, nil
	}
	session.Project = ExtractProjectFromCwdWithBranchContext(ctx, session.Cwd, "")
	if err := fxFinishSession(ctx, session, messages, cert); err != nil {
		return nil, nil, err
	}
	rawID := filepath.Base(dir)
	_, legacyErr := os.Stat(filepath.Join(filepath.Dir(filepath.Dir(dir)), rawID, "usage-v2.json"))
	session.FxMissingLegacyUsage = os.IsNotExist(legacyErr)
	session.UsageEvents = fxUsageEvents(filepath.Join(filepath.Dir(filepath.Dir(dir)), rawID), rawID, session.ID, session.EndedAt, session.StartedAt)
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
	add := func(hash string) {
		if !vibeUnifiedSHA256.MatchString(hash) {
			return
		}
		if info, err := os.Lstat(filepath.Join(dir, hash)); err == nil && info.Mode().IsRegular() {
			size += min(info.Size(), int64(maxPersistedToolResultSize))
		}
	}
	add(mapHash)
	err = fxV2Scan(ctx, path, func(frame *fxV2Frame) {
		if frame.Kind != "item" && frame.Kind != "compacted" {
			return
		}
		add(gjson.GetBytes(frame.Data, "$blob").Str)
		data := fxV2Data(filepath.Dir(path), frame.Data)
		add(fxV2ArtifactHash(gjson.GetBytes(data, "artifact_ref").Str, moved))
	})
	return size, err
}
