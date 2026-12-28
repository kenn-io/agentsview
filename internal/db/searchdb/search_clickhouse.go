package searchdb

import (
	"fmt"
	"strings"

	"go.kenn.io/agentsview/internal/db"
)

// ClickHouseSystemPrefixSQL is the ClickHouse form of SystemPrefixSQL.
//
// ClickHouse evaluates correlated subqueries unreliably and has no
// character-set LTRIM, so this form cannot share SystemPrefixSQLFor's recursive
// EXISTS. It reproduces the same classification with array functions: the
// trimmed content is split on the reminder close tag, the leading run of
// segments that open with a reminder tag is dropped, and the remainder is
// classified exactly like the SQLite form's terminal remainder. Leading
// whitespace is stripped with a regex over the same character set the other
// dialects pass to LTRIM.
func ClickHouseSystemPrefixSQL(contentCol, roleCol string) string {
	trimmed := clickhouseLTrimSQL(contentCol)
	seen := make(map[byte]bool)
	var bytes []string
	add := func(b byte) {
		if !seen[b] {
			seen[b] = true
			bytes = append(bytes, fmt.Sprintf("unhex('%02X')", b))
		}
	}
	for _, prefix := range db.SystemMsgPrefixes {
		add(prefix[0])
	}
	add(db.LegacyGoalContextPrefix[0])
	add(db.CodexInternalContextTagPrefix[0])
	for _, r := range db.SystemPrefixTrimCutset {
		add([]byte(string(r))[0])
	}
	return "NOT (" + roleCol + " = 'user' AND if(substring(" + contentCol + ", 1, 1) IN (" + strings.Join(bytes, ", ") + "), (" +
		clickhouseTerminalRemainderSQL(trimmed) + " OR " +
		clickhouseReminderTerminalSQL(trimmed) + "), false))"
}

func clickhouseLTrimSQL(expr string) string {
	return "replaceRegexpOne(" + expr + ", '^[" + db.SystemPrefixTrimCutset + "]+', '')"
}

// clickhouseTerminalRemainderSQL matches content that starts with one of the
// known system prefixes or a goal-context wrapper.
func clickhouseTerminalRemainderSQL(content string) string {
	parts := make([]string, 0, len(db.SystemMsgPrefixes)+1)
	for _, p := range db.SystemMsgPrefixes {
		parts = append(parts, fmt.Sprintf("startsWith(%s, '%s')", content, p))
	}
	parts = append(parts, clickhouseGoalContextSQL(content))
	return "(" + strings.Join(parts, " OR ") + ")"
}

func clickhouseGoalContextSQL(content string) string {
	openTag := fmt.Sprintf("substring(%[1]s, 1, position(%[1]s, '>'))", content)
	normalized := "replaceRegexpAll(" + openTag + ", '[\t\n\v\f\r]', ' ')"
	attr := make([]string, 0, 3)
	for _, tail := range []string{" ", ">", "/>"} {
		attr = append(attr, fmt.Sprintf("position(%s, '%s%s') > 0",
			normalized, db.GoalContextSourceAttrSQLPrefix, tail))
	}
	return fmt.Sprintf("(startsWith(%s, '%s') OR (startsWith(%s, '%s') AND (%s)))",
		content, db.LegacyGoalContextPrefix,
		content, db.CodexInternalContextTagPrefix,
		strings.Join(attr, " OR "))
}

// clickhouseReminderTerminalSQL matches content that opens with one or more
// complete system-reminder blocks whose remainder is empty or itself a
// system prefix. A reminder without a close tag never matches, mirroring
// stripLeadingSystemReminderBlocks.
func clickhouseReminderTerminalSQL(trimmed string) string {
	segments := fmt.Sprintf("splitByString('%s', %s)", db.SystemReminderCloseTag, trimmed)
	firstPlain := fmt.Sprintf(
		"arrayFirstIndex(x -> NOT startsWith(%s, '%s'), %s)",
		clickhouseLTrimSQL("x"), db.SystemReminderOpenTag, segments)
	remainder := clickhouseLTrimSQL(fmt.Sprintf(
		"arrayStringConcat(arraySlice(%s, greatest(%s, 1)), '%s')",
		segments, firstPlain, db.SystemReminderCloseTag))
	return fmt.Sprintf("(startsWith(%s, '%s') AND %s > 0 AND (%s = '' OR %s))",
		trimmed, db.SystemReminderOpenTag, firstPlain, remainder,
		clickhouseTerminalRemainderSQL(remainder))
}
