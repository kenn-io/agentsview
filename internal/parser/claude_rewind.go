package parser

import (
	"context"

	"github.com/tidwall/gjson"
)

func isClaudeRewind(line []byte) bool {
	return gjson.GetBytes(line, "explicit").Type == gjson.True &&
		gjson.GetBytes(line, "leafUuid").Str == "00000000-0000-0000-0000-000000000000"
}

type claudeRecord struct {
	id, parent string
	prompt     bool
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
	prompt := kind == "user" && !gjson.GetBytes(line, "isMeta").Bool() &&
		!gjson.GetBytes(line, "isCompactSummary").Bool() && !gjson.GetBytes(line, "isSidechain").Bool() &&
		!gjson.GetBytes(line, `message.content.#(type=="tool_result")`).Exists()
	r.records = append(r.records, claudeRecord{id, parent, prompt})
}

func (r *claudeRewinds) apply(ctx context.Context, entries []dagEntry, attachments []claudeAttachment) (bool, error) {
	if len(r.markers) == 0 {
		return false, nil
	}
	withdrawn := make(map[string]bool)
	linear := false
	for _, marker := range r.markers {
		replacement := marker - 1
		for replacement >= 0 && !r.records[replacement].prompt {
			replacement--
		}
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
			if i >= marker && row.prompt {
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
