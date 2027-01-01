package grok

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/tidwall/gjson"
	"go.kenn.io/agentsview/internal/money"
	"go.kenn.io/agentsview/internal/parser"
)

// grokUsage is the usage in one session's updates.jsonl, with what is needed to
// tell which subagents each prompt includes.
type grokUsage struct {
	events []parser.ParsedUsageEvent
	turns  map[string]grokTurnCalls // by prompt
	// promptOf maps each subagent to the prompt that started it.
	promptOf map[string]string
	// finished lists the subagents that ended while their prompt was open.
	finished []string
	// undeducted lists the prompts with a subagent whose log is missing.
	undeducted []string
}

// grokTurnCalls counts the model calls of one prompt: all of them, and those
// of its subagents.
type grokTurnCalls struct{ all, subagents int64 }

// readGrokTurnCalls reads the calls of a usage payload. Grok adds a subagent to
// modelCalls but not to numTurns:
// https://github.com/xai-org/grok-build/blob/2bdd1d6a6369de0e8c68132ea4539e9abd9e14a8/crates/codegen/xai-chat-state/src/usage.rs#L116-L140
// A payload without numTurns does not tell whether subagents are in it.
func readGrokTurnCalls(usage gjson.Result) grokTurnCalls {
	calls := grokTurnCalls{all: usage.Get("modelCalls").Int()}
	if own := usage.Get("numTurns"); own.Exists() {
		calls.subagents = max(0, calls.all-own.Int())
	}
	return calls
}

func (u *grokUsage) noteSubagent(line string) {
	if !strings.Contains(line, `"subagent_`) {
		return
	}
	update := gjson.Get(line, "params.update")
	child := update.Get("child_session_id").Str
	switch update.Get("sessionUpdate").Str {
	case "subagent_spawned":
		u.promptOf[child] = update.Get("parent_prompt_id").Str
	case "subagent_finished":
		_, closed := u.turns[u.promptOf[child]]
		if parser.IsValidSessionID(child) && !closed {
			u.finished = append(u.finished, child)
		}
	}
}

// removeSubagents takes the usage of the included subagents out of each prompt.
// Older builds may not have added them, so one is taken out only while the
// prompt has that many subagent calls left.
func (u *grokUsage) removeSubagents(ctx context.Context, sessionDir, sessionID, summaryModel string) error {
	for _, child := range u.finished {
		prompt := u.promptOf[child]
		delete(u.promptOf, child)
		turn := u.turns[prompt]
		if prompt == "" || turn.subagents == 0 {
			continue
		}
		path := grokSubagentUpdatesPath(sessionDir, child)
		if path == "" {
			u.undeducted = append(u.undeducted, grokUsageKey(sessionID, prompt, ""))
			continue
		}
		usage, err := scanGrokUsage(ctx, path, child, summaryModel, time.Time{}, time.Time{})
		if err != nil {
			return err
		}
		var calls int64
		for _, t := range usage.turns {
			calls += t.all
		}
		if calls == 0 || calls > turn.subagents {
			continue
		}
		turn.subagents -= calls
		u.turns[prompt] = turn
		for _, event := range usage.events {
			u.subtract(prompt, event)
		}
	}
	return nil
}

func (u *grokUsage) subtract(prompt string, included parser.ParsedUsageEvent) {
	for i := range u.events {
		event := &u.events[i]
		if event.DedupKey != grokUsageKey(event.SessionID, prompt, included.Model) {
			continue
		}
		event.InputTokens = max(0, event.InputTokens-included.InputTokens)
		event.OutputTokens = max(0, event.OutputTokens-included.OutputTokens)
		event.CacheReadInputTokens = max(0, event.CacheReadInputTokens-included.CacheReadInputTokens)
		event.ReasoningTokens = max(0, event.ReasoningTokens-included.ReasoningTokens)
		if event.Cost != nil && included.Cost != nil {
			event.Cost = &money.Money{Microdollars: max(0, event.Cost.Microdollars-included.Cost.Microdollars)}
		}
		// Only the subagent used this model.
		if event.InputTokens+event.OutputTokens+event.CacheReadInputTokens == 0 &&
			(event.Cost == nil || event.Cost.Microdollars == 0) {
			u.events = slices.Delete(u.events, i, i+1)
		}
		return
	}
}

func grokUsageKey(sessionID, turnKey, model string) string {
	return "session:" + sessionID + ":" + turnKey + ":" + model
}

// grokAddSubagentLogs adds the updates.jsonl of each subagent to a session's
// fingerprint, because the session's usage depends on them. Grok only appends to
// that file, so its size shows whether it changed.
func grokAddSubagentLogs(fingerprint parser.SourceFingerprint, sessionDir string) parser.SourceFingerprint {
	entries, err := os.ReadDir(filepath.Join(sessionDir, "subagents"))
	if err != nil {
		return fingerprint
	}
	var logs strings.Builder
	for _, entry := range entries {
		if !parser.IsValidSessionID(entry.Name()) {
			continue
		}
		path := grokSubagentUpdatesPath(sessionDir, entry.Name())
		if info, err := os.Stat(path); path != "" && err == nil {
			fmt.Fprintf(&logs, "subagent_updates:%s:%d\n", entry.Name(), info.Size())
		}
	}
	if logs.Len() > 0 {
		sum := sha256.Sum256([]byte(fingerprint.Hash + "\n" + logs.String()))
		fingerprint.Hash = hex.EncodeToString(sum[:])
	}
	return fingerprint
}

// grokSubagentUpdatesPath finds a subagent's updates.jsonl. Subagents are
// siblings of their parent, or under another cwd group when they ran in a
// worktree.
func grokSubagentUpdatesPath(sessionDir, child string) string {
	cwdDir := filepath.Dir(sessionDir)
	if path := filepath.Join(cwdDir, child, "updates.jsonl"); parser.IsRegularFile(path) {
		return path
	}
	groups, err := os.ReadDir(filepath.Dir(cwdDir))
	if err != nil {
		return ""
	}
	for _, group := range groups {
		path := filepath.Join(filepath.Dir(cwdDir), group.Name(), child, "updates.jsonl")
		if parser.IsRegularFile(path) {
			return path
		}
	}
	return ""
}
