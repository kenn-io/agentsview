package parser

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/mattn/go-sqlite3"
	"github.com/tidwall/gjson"
)

func (p *antigravityCLIProvider) antigravityRawSource(source SourceRef) SourceRef {
	source.Key = source.DisplayPath
	source.FingerprintKey = source.DisplayPath
	for _, root := range p.sources.roots {
		if rawCapturePathWithin(root, source.DisplayPath) {
			source.ConfiguredRoot = root
			break
		}
	}
	return source
}

func (p *antigravityCLIProvider) DiscoverRawCaptureSourcesEach(ctx context.Context, yield func(SourceRef) error) (bool, error) {
	return p.discoverRawCaptureSourcesEach(ctx, yield, RawCaptureMaxEntries)
}

func (p *antigravityCLIProvider) discoverRawCaptureSourcesEach(ctx context.Context, yield func(SourceRef) error, maxEntries int) (bool, error) {
	var omissions error
	err := p.sources.DiscoverEach(withRawCaptureStreamingTraversal(ctx), func(source SourceRef) error {
		src, ok := source.Opaque.(antigravityCLISource)
		if !ok {
			return invalidRawCapturePlan("Antigravity source unavailable")
		}
		if !antigravityCLIRawCapturePath(src.Path) || filepath.Base(filepath.Dir(src.Path)) == "conversations" && strings.HasSuffix(src.Path, ".pb") && antigravityCLIConversationSource(src.Root, src.ID) != src.Path {
			return nil
		}
		source = p.antigravityRawSource(source)
		if _, err := p.planRawCapture(ctx, source, maxEntries); err != nil {
			if _, ok := errors.AsType[rawCaptureOmittedSourceError](err); !ok {
				return err
			}
			log.Printf("antigravity-cli: raw capture skipped %s: %s", src.Path, err)
			omissions = errors.Join(omissions, err)
			return nil
		}
		return yield(source)
	})
	if omissions != nil {
		err = errors.Join(err, incompleteDiscoveryError(AgentAntigravityCLI, "plan conversations", omissions))
	}
	return err == nil, err
}

func (p *antigravityCLIProvider) PlanRawCapture(ctx context.Context, source SourceRef) (RawCapturePlan, error) {
	return p.planRawCapture(ctx, source, RawCaptureMaxEntries)
}

func (p *antigravityCLIProvider) planRawCapture(ctx context.Context, source SourceRef, maxEntries int) (RawCapturePlan, error) {
	if err := ctx.Err(); err != nil {
		return RawCapturePlan{}, err
	}
	src, ok := source.Opaque.(antigravityCLISource)
	if !ok || !antigravityCLIRawCapturePath(src.Path) || source.Provider != AgentAntigravityCLI || source.Key != src.Path {
		return RawCapturePlan{}, invalidRawCapturePlan("Antigravity source unavailable")
	}
	info, err := os.Stat(src.Path)
	if err != nil {
		return RawCapturePlan{}, err
	}
	if !info.Mode().IsRegular() {
		return RawCapturePlan{}, invalidRawCapturePlan("conversation is not a regular file")
	}
	root, err := filepath.EvalSymlinks(src.Root)
	if err != nil {
		return RawCapturePlan{}, err
	}
	plan := RawCapturePlan{ConfiguredRoot: source.ConfiguredRoot, CaptureRoot: root, SourceKey: source.Key}
	id := strings.TrimSuffix(strings.TrimSuffix(filepath.Base(src.Path), ".db"), ".pb")
	paths := append([]string{src.Path}, antigravityCLICompanionPaths(src.Path)...)
	paths = append(paths, filepath.Join(src.Root, "annotations", id+".pbtxt"), filepath.Join(src.Root, "cache", "last_conversations.json"), filepath.Join(src.Root, AntigravitySummariesDBName))
	seen := map[string]bool{}
	for _, local := range paths {
		if err := ctx.Err(); err != nil {
			return RawCapturePlan{}, err
		}
		if strings.HasSuffix(local, "-wal") || strings.HasSuffix(local, "-shm") || seen[local] {
			continue
		}
		seen[local] = true
		info, err := os.Stat(local)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return RawCapturePlan{}, err
		}
		resolved, err := filepath.EvalSymlinks(local)
		if err != nil {
			return RawCapturePlan{}, err
		}
		if !rawCapturePathWithin(root, resolved) {
			return RawCapturePlan{}, rawCaptureOmittedSourceError{local + " leaves the instance root"}
		}
		if !info.Mode().IsRegular() {
			continue
		}
		if len(plan.Entries) == maxEntries {
			return RawCapturePlan{}, rawCaptureOmittedSourceError{fmt.Sprintf("conversation exceeds %d manifest entries", maxEntries)}
		}
		relative, err := filepath.Rel(src.Root, local)
		if err != nil {
			return RawCapturePlan{}, err
		}
		relative = filepath.ToSlash(relative)
		plan.Entries = append(plan.Entries, RawCaptureEntry{Path: relative, LocalPath: local})
		if local == src.Path && strings.HasSuffix(local, ".db") {
			plan.SnapshotPath = relative
		}
	}
	return plan, nil
}

func (p *antigravityCLIProvider) RawCaptureSourcesForChangedPath(ctx context.Context, req ChangedPathRequest) ([]SourceRef, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Shared file changes are left to the bounded audit to avoid recapturing
	// every conversation on each prompt. Stale copies converge over successive
	// audit passes.
	if filepath.Base(req.Path) == "history.jsonl" || filepath.Base(req.Path) == "last_conversations.json" || strings.HasPrefix(filepath.Base(req.Path), AntigravitySummariesDBName) {
		return nil, ErrRawCaptureDeferred
	}
	sources, err := p.sources.SourcesForChangedPath(ctx, req)
	if err != nil {
		return nil, err
	}
	if len(sources) == 0 && filepath.Base(filepath.Dir(req.Path)) == "annotations" {
		id := strings.TrimSuffix(filepath.Base(req.Path), ".pbtxt")
		if IsValidSessionID(id) {
			req.Path = filepath.Join(filepath.Dir(filepath.Dir(req.Path)), "brain", id, "task.md")
			sources, err = p.sources.SourcesForChangedPath(ctx, req)
		}
	}
	var captured []SourceRef
	for _, source := range sources {
		if antigravityCLIRawCapturePath(source.DisplayPath) {
			captured = append(captured, p.antigravityRawSource(source))
		}
	}
	return captured, err
}

func (p *antigravityCLIProvider) RawSnapshotSessions(ctx context.Context, source SourceRef) ([]SourceRef, error) {
	src, ok := source.Opaque.(antigravityCLISource)
	if !ok {
		return nil, invalidRawCapturePlan("Antigravity source unavailable")
	}
	sources, err := p.sources.Discover(ctx)
	if err != nil {
		return nil, err
	}
	for _, candidate := range sources {
		if samePath(candidate.DisplayPath, src.Path) {
			return []SourceRef{candidate}, nil
		}
	}
	return nil, nil
}

var (
	_ StreamingRawCaptureSourceProvider = (*antigravityCLIProvider)(nil)
	_ RawCaptureProvider                = (*antigravityCLIProvider)(nil)
	_ RawCaptureSourceProvider          = (*antigravityCLIProvider)(nil)
	_ RawSnapshotSessionProvider        = (*antigravityCLIProvider)(nil)
)

// antigravityCLIRawCapturePath selects the formats supported by hosted capture.
func antigravityCLIRawCapturePath(path string) bool {
	return filepath.Base(filepath.Dir(path)) == "conversations" && (strings.HasSuffix(path, ".db") || strings.HasSuffix(path, ".pb")) ||
		filepath.Base(filepath.Dir(path)) == "implicit" && strings.HasSuffix(path, ".pb")
}

// DeriveRawCaptureEntries scopes shared inputs to one conversation.
func (p *antigravityCLIProvider) DeriveRawCaptureEntries(ctx context.Context, plan RawCapturePlan, dir string) ([]RawCaptureEntry, error) {
	entries, err := p.deriveAntigravitySummaries(ctx, plan, dir)
	if err != nil {
		return nil, err
	}
	id := strings.TrimSuffix(strings.TrimSuffix(filepath.Base(plan.SourceKey), ".db"), ".pb")
	for _, relative := range []string{"history.jsonl", "cache/last_conversations.json"} {
		path := filepath.Join(plan.CaptureRoot, filepath.FromSlash(relative))
		info, err := os.Stat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() {
			continue
		}
		var content []byte
		if relative == "history.jsonl" {
			f, err := os.Open(path)
			if err != nil {
				return nil, err
			}
			scanner := bufio.NewScanner(f)
			scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
			var b bytes.Buffer
			for scanner.Scan() {
				if err := ctx.Err(); err != nil {
					f.Close()
					return nil, err
				}
				line := scanner.Bytes()
				cid := gjson.GetBytes(line, "conversationId").Str
				if cid == id || cid == "" && gjson.GetBytes(line, "timestamp").Int() != 0 && normalizedAntigravityPrompt(gjson.GetBytes(line, "display").Str) == antigravityCLINoToolCallNudge {
					b.Write(line)
					b.WriteByte('\n')
				}
			}
			err = scanner.Err()
			f.Close()
			if err != nil && !errors.Is(err, bufio.ErrTooLong) {
				return nil, err
			}
			content = b.Bytes()
		} else {
			raw, err := os.ReadFile(path)
			if err != nil {
				return nil, err
			}
			var scoped []string
			gjson.ParseBytes(raw).ForEach(func(workspace, conversation gjson.Result) bool {
				if strings.TrimSpace(conversation.String()) == id {
					key, _ := json.Marshal(workspace.String())
					value, _ := json.Marshal(conversation.String())
					scoped = append(scoped, string(key)+":"+string(value))
				}
				return true
			})
			if len(scoped) > 0 {
				content = []byte("{" + strings.Join(scoped, ",") + "}")
			}
		}
		if len(content) == 0 {
			continue
		}
		target := filepath.Join(dir, filepath.FromSlash(relative))
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			return nil, err
		}
		if err := os.WriteFile(target, content, 0o600); err != nil {
			return nil, err
		}
		stamp := time.Unix(0, 0)
		if err := os.Chtimes(target, stamp, stamp); err != nil {
			return nil, err
		}
		entries = append(entries, RawCaptureEntry{Path: relative, LocalPath: target})
	}
	for _, entry := range plan.Entries {
		if entry.Path != "history.jsonl" && entry.Path != "cache/last_conversations.json" && entry.Path != AntigravitySummariesDBName {
			entries = append(entries, entry)
		}
	}
	return entries, nil
}

// Corrupt optional metadata must not block conversation uploads.
func antigravitySummaryReadError(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if sqliteErr, ok := errors.AsType[sqlite3.Error](err); ok && (sqliteErr.Code == sqlite3.ErrCorrupt || sqliteErr.Code == sqlite3.ErrNotADB) {
		return nil
	}
	return err
}

func (p *antigravityCLIProvider) deriveAntigravitySummaries(ctx context.Context, plan RawCapturePlan, dir string) ([]RawCaptureEntry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	path := filepath.Join(plan.CaptureRoot, AntigravitySummariesDBName)
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() == 0 {
		return nil, nil
	}
	source, err := openSQLiteReadOnly(path, sqliteReadOptions{busyTimeoutMS: 3000})
	if err != nil {
		return nil, antigravitySummaryReadError(err)
	}
	defer source.Close()
	var hasID, hasWorkspaces, hasParent, hasTitle bool
	err = source.QueryRowContext(ctx, `SELECT
 EXISTS(SELECT 1 FROM pragma_table_info('conversation_summaries') WHERE name = 'conversation_id'),
 EXISTS(SELECT 1 FROM pragma_table_info('conversation_summaries') WHERE name = 'workspace_uris'),
 EXISTS(SELECT 1 FROM pragma_table_info('conversation_summaries') WHERE name = 'parent_conversation_id'),
 EXISTS(SELECT 1 FROM pragma_table_info('conversation_summaries') WHERE name = 'title')`).Scan(&hasID, &hasWorkspaces, &hasParent, &hasTitle)
	if err != nil {
		return nil, antigravitySummaryReadError(err)
	}
	if !hasID || !hasWorkspaces && !hasParent && !hasTitle {
		return nil, nil
	}
	workspaceColumn, parentColumn, titleColumn := "''", "''", "''"
	if hasWorkspaces {
		workspaceColumn = "workspace_uris"
	}
	if hasParent {
		parentColumn = "parent_conversation_id"
	}
	if hasTitle {
		titleColumn = "title"
	}
	id := strings.TrimSuffix(strings.TrimSuffix(filepath.Base(plan.SourceKey), ".db"), ".pb")
	var workspace, parent, title string
	err = source.QueryRowContext(ctx, "SELECT COALESCE("+workspaceColumn+", ''), COALESCE("+parentColumn+", ''), COALESCE("+titleColumn+", '') FROM conversation_summaries WHERE conversation_id = ?", id).Scan(&workspace, &parent, &title)
	if err != nil {
		return nil, antigravitySummaryReadError(err)
	}
	target := filepath.Join(dir, AntigravitySummariesDBName)
	dest, err := sql.Open("sqlite3", target)
	if err != nil {
		return nil, err
	}
	defer dest.Close()
	// Omit absent columns so older stores keep their parser semantics.
	schema, columns := "conversation_id TEXT", "conversation_id"
	args, placeholders := []any{id}, "?"
	if hasWorkspaces {
		schema += ", workspace_uris TEXT"
		columns += ", workspace_uris"
		args = append(args, workspace)
		placeholders += ", ?"
	}
	if hasParent {
		schema += ", parent_conversation_id TEXT"
		columns += ", parent_conversation_id"
		args = append(args, parent)
		placeholders += ", ?"
	}
	if hasTitle {
		schema += ", title TEXT"
		columns += ", title"
		args = append(args, title)
		placeholders += ", ?"
	}
	if _, err = dest.ExecContext(ctx, "CREATE TABLE conversation_summaries ("+schema+")"); err != nil {
		return nil, err
	}
	if _, err = dest.ExecContext(ctx, "INSERT INTO conversation_summaries ("+columns+") VALUES ("+placeholders+")", args...); err != nil {
		return nil, err
	}
	if err = dest.Close(); err != nil {
		return nil, err
	}
	if err = os.Chmod(target, 0o600); err != nil {
		return nil, err
	}
	stamp := time.Unix(0, 0)
	if err = os.Chtimes(target, stamp, stamp); err != nil {
		return nil, err
	}
	return []RawCaptureEntry{{Path: AntigravitySummariesDBName, LocalPath: target}}, nil
}
