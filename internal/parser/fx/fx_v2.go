package fx

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/tidwall/gjson"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/stringutil"
)

type fxV2Frame struct {
	Version   int            `json:"v"`
	Timestamp int64          `json:"ts"`
	Kind      string         `json:"kind"`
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
	reader := parser.NewLineReaderContext(ctx, f, parser.MaxLineSize)
	defer parser.ReleaseLineReader(reader)
	for {
		line, ok := reader.NextBytes()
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
		if err := json.Unmarshal(line, &frame, jsontext.AllowInvalidUTF8(true)); err != nil {
			if !reader.Terminated && !jsontext.Value(line).IsValid(jsontext.AllowDuplicateNames(true), jsontext.AllowInvalidUTF8(true)) {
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
	if !parser.VibeUnifiedSHA256.MatchString(hash) {
		return nil
	}
	body, ok := fxReadRegularFile(filepath.Join(dir, "blobs"), hash, parser.MaxLineSize)
	if !ok || len(body) > parser.MaxLineSize || !jsontext.Value(body).IsValid(jsontext.AllowInvalidUTF8(true)) {
		return nil
	}
	return body
}

func fxV2MovedFiles(ctx context.Context, path string) (map[string]string, error) {
	var hash string
	err := fxV2Scan(ctx, path, func(frame *fxV2Frame) {
		if frame.Kind == "set" && frame.Key == "moved_files" {
			hash = gjson.GetBytes(frame.Value, "map").Str
		}
	})
	if err != nil {
		return nil, err
	}
	if !parser.VibeUnifiedSHA256.MatchString(hash) {
		return nil, nil
	}
	body, ok := fxReadRegularFile(filepath.Join(filepath.Dir(path), "blobs"), hash, parser.MaxPersistedToolResultSize)
	var moved map[string]string
	if ok && len(body) <= parser.MaxPersistedToolResultSize {
		if json.Unmarshal(body, &moved, jsontext.AllowInvalidUTF8(true)) != nil {
			moved = nil
		}
	}
	for handle, value := range moved {
		if !parser.VibeUnifiedSHA256.MatchString(value) {
			delete(moved, handle)
		}
	}
	return moved, nil
}

func fxV2ArtifactHash(ref string, moved map[string]string) string {
	if hash, ok := moved["tool-results/"+ref]; ok {
		return hash
	}
	if i := strings.LastIndexByte(ref, '-'); i >= 0 && len(ref)-i-1 >= 64 {
		hash := ref[i+1 : i+65]
		if parser.VibeUnifiedSHA256.MatchString(hash) {
			return hash
		}
	}
	return ""
}

// fxV2Turn replaces copied turns and joins extended turns.
type fxV2Turn struct {
	mark, certMark, prev, prevCert int
	last                           parser.ParsedMessage
	saved                          []parser.ParsedMessage
	savedCert                      fxCertifier
	extended, skipUser, stale      bool
}

func (t *fxV2Turn) start(messages []parser.ParsedMessage, cert *fxCertifier) {
	if !t.extended && !t.stale {
		t.prev, t.prevCert = t.mark, t.certMark
	}
	t.mark, t.certMark = len(messages), cert.mark()
	if t.mark > 0 {
		t.last = messages[t.mark-1]
		t.last.ToolCalls = append([]parser.ParsedToolCall(nil), t.last.ToolCalls...)
	}
	t.saved, t.savedCert, t.extended, t.skipUser, t.stale = nil, fxCertifier{}, false, false, false
}

func (t *fxV2Turn) item(frame *fxV2Frame, data jsontext.Value, messages *[]parser.ParsedMessage, cert *fxCertifier) bool {
	if t.stale {
		return true
	}
	switch frame.Type {
	case "turn_continued":
		if gjson.GetBytes(data, "extends").Bool() {
			t.extended, t.skipUser = true, true
		} else {
			t.saved = append(make([]parser.ParsedMessage, 0, t.mark-t.prev), (*messages)[t.prev:t.mark]...)
			t.savedCert = fxCertifier{fileCalls: maps.Clone(cert.fileCalls), resultsPerCall: maps.Clone(cert.resultsPerCall), log: append([]fxCertChange(nil), cert.log...)}
			*messages = (*messages)[:t.prev]
			cert.rollback(t.prevCert)
			t.mark, t.certMark = t.prev, t.prevCert
		}
		return true
	case "superseded":
		kept := (*messages)[:t.mark]
		for _, message := range (*messages)[t.mark:] {
			if message.IsCompactBoundary {
				kept = append(kept, message)
			}
		}
		*messages = kept
		if t.saved != nil {
			*messages = append(*messages, t.saved...)
			*cert = t.savedCert
		} else if t.mark > 0 {
			(*messages)[t.mark-1] = t.last
		}
		if t.saved == nil {
			cert.rollback(t.certMark)
		}
		t.stale = true
		return true
	}
	if t.skipUser && frame.Type == "user" {
		t.skipUser = false
		return true
	}
	return false
}

func parseFxV2Session(ctx context.Context, path, machine string) (*parser.ParsedSession, []parser.ParsedMessage, error) {
	moved, err := fxV2MovedFiles(ctx, path)
	if err != nil {
		return nil, nil, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, nil, err
	}
	dir := filepath.Dir(path)
	session := &parser.ParsedSession{ID: "fx:" + filepath.Base(dir), Agent: parser.AgentFx, Machine: machine, File: parser.FileInfo{Path: path, Size: info.Size(), Mtime: info.ModTime().UnixNano()}}
	var messages []parser.ParsedMessage
	var usage jsontext.Value
	cert := newFxCertifier()
	var turn fxV2Turn
	created, parseErr := false, error(nil)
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
				session.ParentSessionID, session.RelationshipType = "fx:"+frame.Parent, parser.RelSubagent
			}
		case "set":
			switch frame.Key {
			case "title":
				_ = json.Unmarshal(frame.Value, &session.SessionName, jsontext.AllowInvalidUTF8(true))
			case "workspace":
				_ = json.Unmarshal(frame.Value, &session.Cwd, jsontext.AllowInvalidUTF8(true))
			case "usage":
				usage = append(usage[:0], frame.Value...)
			}
		case "turn_started":
			turn.start(messages, cert)
		case "item", "compacted":
			kind, data := frame.Type, fxV2Data(dir, frame.Data)
			if len(data) == 0 {
				if gjson.GetBytes(frame.Data, "$blob").Exists() {
					parseErr = errors.New("missing or invalid fx message blob")
				}
				return
			}
			if frame.Kind == "item" && turn.item(frame, data, &messages, cert) {
				return
			}
			if frame.Kind == "compacted" {
				kind = "context_checkpoint"
				summary := gjson.GetBytes(data, "summary.text")
				if !summary.Exists() {
					summary = gjson.GetBytes(data, "summary")
				}
				data = jsontext.Value(stringutil.JSONObject([2]string{"summary", summary.String()}))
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
			raw, err := json.Marshal(map[string]jsontext.Value{kind: data}, jsontext.AllowInvalidUTF8(true))
			if err != nil {
				return
			}
			var event fxEvent
			if json.Unmarshal(raw, &event, jsontext.AllowInvalidUTF8(true)) != nil {
				return
			}
			fxAppendEvent(&messages, &event, timestamp, fullOutput)
			cert.observe(&event)
		}
	})
	if err = errors.Join(err, parseErr); err != nil || !created {
		return nil, nil, err
	}
	session.Project = parser.ExtractProjectFromCwdWithBranchContext(ctx, session.Cwd, "")
	if err := fxFinishSession(ctx, session, messages, cert); err != nil {
		return nil, nil, err
	}
	session.UsageEvents = fxUsageEvents(filepath.Join(filepath.Dir(filepath.Dir(dir)), filepath.Base(dir)), filepath.Base(dir), session.ID, session.EndedAt, session.StartedAt)
	if usage != nil {
		var totals fxUsageModel
		if json.Unmarshal(usage, &totals, jsontext.AllowInvalidUTF8(true)) == nil && totals != (fxUsageModel{}) {
			event := fxUsageEvent(&totals, session.ID, parser.TimeString(session.EndedAt, session.StartedAt))
			if event.Model == "" {
				event.Model = "<unknown>"
			}
			event.DedupKey += "|v2"
			session.UsageEvents = append(session.UsageEvents, event)
		}
	}
	session.TotalOutputTokens, session.HasTotalOutputTokens, _, _ = parser.UsageEventTokenAggregate(session.UsageEvents)
	return session, messages, nil
}

func fxV2SourceSize(ctx context.Context, path string, size int64) (int64, error) {
	dir := filepath.Join(filepath.Dir(path), "blobs")
	var mapHash string
	var inlineResults, blobResults, directSize int64
	err := fxV2Scan(ctx, path, func(frame *fxV2Frame) {
		if frame.Kind == "set" && frame.Key == "moved_files" {
			mapHash = gjson.GetBytes(frame.Value, "map").Str
		}
		if frame.Kind != "item" && frame.Kind != "compacted" {
			return
		}
		hash := gjson.GetBytes(frame.Data, "$blob").Str
		if hash != "" {
			size += fxV2BlobSize(dir, hash, parser.MaxLineSize)
			if frame.Kind == "item" && frame.Type == "tool_result" {
				blobResults++
			}
			return
		}
		if frame.Kind == "item" && frame.Type == "tool_result" {
			inlineResults++
			directSize += fxV2BlobSize(dir, fxV2ArtifactHash(gjson.GetBytes(frame.Data, "artifact_ref").Str, nil), parser.MaxPersistedToolResultSize)
		}
	})
	if err != nil {
		return 0, err
	}
	size += fxV2BlobSize(dir, mapHash, parser.MaxPersistedToolResultSize)
	if parser.VibeUnifiedSHA256.MatchString(mapHash) {
		blobResults += inlineResults
	} else {
		size += directSize
	}
	if blobResults > 0 {
		// An unread message blob or moved-file map can point at any artifact.
		largest, err := fxV2LargestBlob(ctx, dir)
		if err != nil {
			return 0, err
		}
		size += blobResults * largest
	}
	return size, err
}

func fxV2LargestBlob(ctx context.Context, dir string) (int64, error) {
	f, err := os.Open(dir)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	defer f.Close()
	var largest int64
	for {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		entries, err := f.ReadDir(128)
		for _, entry := range entries {
			if parser.VibeUnifiedSHA256.MatchString(entry.Name()) {
				largest = max(largest, fxV2BlobSize(dir, entry.Name(), parser.MaxPersistedToolResultSize))
			}
		}
		if errors.Is(err, io.EOF) {
			return largest, nil
		}
		if err != nil {
			return 0, err
		}
	}
}

func fxV2BlobSize(dir, hash string, limit int64) int64 {
	if parser.VibeUnifiedSHA256.MatchString(hash) {
		if info, err := os.Lstat(filepath.Join(dir, hash)); err == nil && info.Mode().IsRegular() {
			return min(info.Size(), limit)
		}
	}
	return 0
}
