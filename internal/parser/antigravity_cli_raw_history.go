package parser

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/tidwall/gjson"
)

// scopeAntigravityLastConversations keeps the workspace entries that name id.
func scopeAntigravityLastConversations(path, id string) ([]byte, error) {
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
	if len(scoped) == 0 {
		return nil, nil
	}
	return []byte("{" + strings.Join(scoped, ",") + "}"), nil
}

// antigravityCaptureScope holds what local parsing uses to tie untagged
// history rows to one conversation.
type antigravityCaptureScope struct {
	id         string
	prompt     string
	workspaces []string
}

// antigravityCaptureScopeFor reads the workspaces that last_conversations.json
// and the local parse assign to the conversation, plus its first user prompt.
func (p *antigravityCLIProvider) antigravityCaptureScopeFor(ctx context.Context, plan RawCapturePlan, id string) (antigravityCaptureScope, error) {
	scope := antigravityCaptureScope{id: id}
	last, err := os.ReadFile(filepath.Join(plan.CaptureRoot, "cache", "last_conversations.json"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return scope, err
	}
	gjson.ParseBytes(last).ForEach(func(workspace, conversation gjson.Result) bool {
		if strings.TrimSpace(conversation.String()) == id {
			scope.workspaces = append(scope.workspaces, workspace.String())
		}
		return true
	})
	// An unreadable source only means local parsing finds no workspace either.
	session, messages, _, _, parseErr := p.parseSessionWithStatus(ctx, plan.SourceKey, "", "", "")
	if err := ctx.Err(); err != nil {
		return scope, err
	}
	if parseErr != nil || session == nil {
		return scope, nil //nolint:nilerr // Capture unreadable sources without inferred history so hosted parsing can retry them.
	}
	scope.workspaces = append(scope.workspaces, session.Cwd)
	for _, msg := range messages {
		if isAntigravityUserTurn(msg) && msg.Content != "" {
			scope.prompt = normalizedAntigravityPrompt(msg.Content)
			break
		}
	}
	return scope, nil
}

func (s antigravityCaptureScope) keeps(line []byte) bool {
	cid := gjson.GetBytes(line, "conversationId").Str
	if cid != "" {
		return cid == s.id
	}
	display := normalizedAntigravityPrompt(gjson.GetBytes(line, "display").Str)
	if s.prompt != "" && strings.EqualFold(display, s.prompt) {
		return true
	}
	if gjson.GetBytes(line, "timestamp").Int() == 0 || display != antigravityCLINoToolCallNudge {
		return false
	}
	workspace := gjson.GetBytes(line, "workspace").Str
	for _, w := range s.workspaces {
		if sameAntigravityWorkspace(workspace, w) {
			return true
		}
	}
	return false
}

// scopeAntigravityHistory keeps tagged rows for the conversation, untagged rows
// that local workspace inference reads, and nudges from its own workspace.
func (p *antigravityCLIProvider) scopeAntigravityHistory(ctx context.Context, plan RawCapturePlan, id string) ([]byte, error) {
	scope, err := p.antigravityCaptureScopeFor(ctx, plan, id)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(filepath.Join(plan.CaptureRoot, "history.jsonl"))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	var b bytes.Buffer
	for scanner.Scan() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if line := scanner.Bytes(); scope.keeps(line) {
			b.Write(line)
			b.WriteByte('\n')
		}
	}
	if err := scanner.Err(); err != nil && !errors.Is(err, bufio.ErrTooLong) {
		return nil, err
	}
	return b.Bytes(), nil
}
