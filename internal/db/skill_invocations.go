package db

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"

	"go.kenn.io/agentsview/internal/parser"
)

// SkillInvocations preserves provider order and repeated uses. The archive
// stores direct uses on messages and tool-backed uses on their original calls.
type SkillInvocations []parser.SkillInvocation

func (s *SkillInvocations) Encode() string {
	if len(*s) == 0 {
		return ""
	}
	// Only strings and integers are encoded. Allow replacement of invalid
	// UTF-8 in provider text, as for other transcript fields.
	data, _ := json.Marshal(*s, jsontext.AllowInvalidUTF8(true)) //nolint:errchkjson // The type holds only strings and integers, and invalid UTF-8 is allowed, so this cannot fail; the linter cannot judge calls with options.
	return string(data)
}

func (s *SkillInvocations) Scan(src any) error {
	*s = nil
	var raw string
	switch v := src.(type) {
	case string:
		raw = v
	case []byte:
		raw = string(v)
	default:
		return fmt.Errorf("unexpected direct skills column %T", src)
	}
	if raw == "" {
		return nil
	}
	return json.Unmarshal([]byte(raw), s)
}

// PromptSkills groups each invocation with its user prompt, including
// prompts without timestamps. A session can start with an agent action.
type PromptSkills struct {
	PromptOrdinal *int             `json:"prompt_ordinal"`
	Skills        SkillInvocations `json:"skills"`
}
