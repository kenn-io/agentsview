package claude

import (
	"context"
	"strings"

	"github.com/tidwall/gjson"
	"go.kenn.io/agentsview/internal/parser"
)

func isClaudeRewind(line []byte) bool {
	return gjson.GetBytes(line, "explicit").Type == gjson.True &&
		gjson.GetBytes(line, "leafUuid").Str == "00000000-0000-0000-0000-000000000000"
}

type claudeRecord struct {
	id, parent      string
	prompt, command bool
	metadata        bool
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
	row := claudeRecord{id: id, parent: claudeRewindParent(line, id)}
	row.metadata = kind == "system" || kind == "attachment" && gjson.GetBytes(line, "attachment.type").Str != "queued_command"
	if kind == "user" {
		row.prompt, row.command = claudeRewindUser(line)
	}
	r.records = append(r.records, row)
}

func claudeRewindParent(line []byte, id string) string {
	parent := gjson.GetBytes(line, "parentUuid")
	if parent.Str != "" {
		return parent.Str
	}
	if logical := gjson.GetBytes(line, "logicalParentUuid"); logical.Exists() {
		return logical.Str
	}
	if !parent.Exists() {
		return id // Unlinked records don't share the explicit null root.
	}
	return ""
}

func claudeRewindUser(line []byte) (prompt, command bool) {
	content := gjson.GetBytes(line, "message.content")
	if content.Type == gjson.String {
		_, command = parser.ExtractCommandText(content.Str)
		command = command || strings.HasPrefix(parser.TrimClaudeSystemMessagePrefix(content.Str), "<local-command-") || strings.HasPrefix(parser.TrimClaudeSystemMessagePrefix(content.Str), "<bash-")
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

// Resume can insert metadata between the fork and the replacement.
// Keep those ancestors visible while following both branches through them.
func (r *claudeRewinds) fork(replacement int) (string, map[string]bool) {
	parent := r.records[replacement].parent
	kept := make(map[string]bool)
	for i := replacement - 1; i >= 0; i-- {
		row := r.records[i]
		if row.id != parent {
			continue
		}
		if !row.metadata || row.id == row.parent {
			break
		}
		kept[row.id] = true
		parent = row.parent
	}
	return parent, kept
}

func (r *claudeRewinds) apply(ctx context.Context, entries []dagEntry, attachments []ClaudeAttachment) error {
	if len(r.markers) == 0 {
		return nil
	}
	withdrawn, err := r.withdrawn(ctx)
	if err != nil {
		return err
	}
	for i, e := range entries {
		entries[i].rewound = withdrawn[e.uuid]
	}
	for i, a := range attachments {
		attachments[i].rewound = withdrawn[a.sourceUUID]
	}
	return nil
}

func (r *claudeRewinds) withdrawn(ctx context.Context) (map[string]bool, error) {
	withdrawn := make(map[string]bool)
	for _, marker := range r.markers {
		replacement := r.replacement(marker)
		if replacement < 0 {
			continue
		}
		parent, kept := r.fork(replacement)
		descendants := make(map[string]bool)
		for i, row := range r.records[:replacement] {
			if err := parser.ContextErrEvery(ctx, i); err != nil {
				return nil, err
			}
			if row.id != row.parent && (row.parent == parent || descendants[row.parent]) {
				descendants[row.id] = true
				if !kept[row.id] {
					withdrawn[row.id] = true
				}
			}
		}
	}
	return withdrawn, nil
}
