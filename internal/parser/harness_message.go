package parser

import (
	"regexp"
	"strings"
)

// SourceSubtypeHarnessMessage marks text a harness delivered as a user turn
// rather than a person typing it. Only the Activity chart reads the mark.
const SourceSubtypeHarnessMessage = "harness_message"

var harnessOpening = regexp.MustCompile(`^(?:` +
	`<hook_prompt hook_run_id="stop:[^"]+">` +
	`|\[T3 Code: (?:the agent in T3 thread ".+"(?: on linked environment ".+")? sent this message, not the user\.` +
	`|scheduled task ".+" sent this prompt, not the user typing in this chat\.` +
	`|this message came through T3 Code's tools, not from the user typing in this chat\.)\]$` +
	`|Delegated tasks? node:delegated-task:` +
	`|Update on pull request #[0-9]+ \(https?://[^ )]+\), which T3 Code is watching for you:` +
	`|Pull request #[0-9]+ \(https?://[^ )]+\) was (?:merged|closed without merging).*?, so T3 Code stopped watching it\.` +
	`|T3 Code stopped watching pull request #[0-9]+ \(https?://[^ )]+\) because ` +
	`)`)

// isHarnessMessage reports whether the first line of content opens one of the
// harness deliveries: a Codex stop-hook reply, a T3 Code sender note, a T3
// delegated-task report, or a T3 pull-request watch notice. A marker quoted
// past the first line does not match.
func isHarnessMessage(content string) bool {
	text := trimClaudeSystemMessagePrefix(content)
	if strings.HasPrefix(text, "Context handoff") {
		if _, rest, ok := strings.Cut(text, "\n\nUser message:\n"); ok {
			text = rest
		}
	}
	line, _, _ := strings.Cut(text, "\n")
	return harnessOpening.MatchString(line)
}

func harnessSubtypeFor(content string) string {
	if isHarnessMessage(content) {
		return SourceSubtypeHarnessMessage
	}
	return ""
}
