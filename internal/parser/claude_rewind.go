package parser

import (
	"context"
	"strings"

	"github.com/tidwall/gjson"
)

func isClaudeRewind(line []byte) bool {
	return gjson.GetBytes(line, "explicit").Type == gjson.True &&
		gjson.GetBytes(line, "leafUuid").Str == "00000000-0000-0000-0000-000000000000"
}

type claudeRecord struct {
	id, parent      string
	prompt, command bool
}

type claudeRewinds struct {
	records []claudeRecord
	markers []int
}

// Keep links through attachments, timing records, and compaction boundaries
// that aren't present in the message DAG.
func (r *claudeRewinds) observe(line []byte, kind string) {
	if kind == "last-prompt" && isClaudeRewind(line) {
		r.markers = append(r.markers, len(r.records))
		return
	}
	id := gjson.GetBytes(line, "uuid").Str
	if id == "" {
		return
	}
	parent := gjson.GetBytes(line, "parentUuid").Str
	if parent == "" {
		parent = gjson.GetBytes(line, "logicalParentUuid").Str
	}
	row := claudeRecord{id: id, parent: parent}
	if kind == "user" {
		row.prompt, row.command = claudeRewindUser(line)
	}
	r.records = append(r.records, row)
}

func claudeRewindUser(line []byte) (prompt, command bool) {
	content := gjson.GetBytes(line, "message.content")
	if content.Type == gjson.String {
		_, command = extractCommandText(content.Str)
		command = command || strings.HasPrefix(trimClaudeSystemMessagePrefix(content.Str), "<local-command-")
	}
	return !gjson.GetBytes(line, "isMeta").Bool() &&
		!gjson.GetBytes(line, "isCompactSummary").Bool() && !gjson.GetBytes(line, "isSidechain").Bool() &&
		!content.Get(`#(type=="tool_result")`).Exists(), command
}

// The marker can land between a slash command and the replacement prompt.
// Both orderings fork at the first command record, including its caveat.
func (r *claudeRewinds) replacement(marker int) int {
	i := marker - 1
	for i >= 0 && !r.records[i].prompt {
		i--
	}
	for i > 0 && r.records[i-1].command && r.records[i-1].id == r.records[i].parent {
		i--
	}
	return i
}

func (r *claudeRewinds) apply(ctx context.Context, entries []dagEntry, attachments []claudeAttachment) (bool, error) {
	if len(r.markers) == 0 {
		return false, nil
	}
	withdrawn, linear := make(map[string]bool), false
	queued := queuedPromptIDs(attachments)
	for _, marker := range r.markers {
		replacement := r.replacement(marker)
		if replacement < 0 {
			continue
		}
		parent := r.records[replacement].parent
		// Label each descendant by the first child under the fork point.
		// Missing links leave the branch unknown, so keep those rows.
		branch := make(map[string]string)
		resumed := make(map[string]bool)
		for i, row := range r.records {
			if err := contextErrEvery(ctx, i); err != nil {
				return false, err
			}
			child := branch[row.parent]
			if row.parent == parent {
				child = row.id
			}
			if child == "" {
				continue
			}
			branch[row.id] = child
			if i >= marker && (row.prompt || queued[row.id]) {
				resumed[child] = true
			}
		}
		for _, row := range r.records[:replacement] {
			if child := branch[row.id]; child != "" {
				linear = true
				if !resumed[child] {
					withdrawn[row.id] = true
				}
			}
		}
	}
	for i, e := range entries {
		entries[i].rewound = withdrawn[e.uuid]
	}
	for i, a := range attachments {
		attachments[i].rewound = withdrawn[a.sourceUUID]
	}
	return linear, nil
}

func queuedPromptIDs(attachments []claudeAttachment) map[string]bool {
	queued := make(map[string]bool)
	for _, a := range attachments {
		if a.sourceUUID != "" && a.hook == nil && !queuedCommandMessage(a).IsSystem {
			queued[a.sourceUUID] = true
		}
	}
	return queued
}
