package friction

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestSkippedDigestSessions(t *testing.T) {
	snap := DigestSnapshot{SessionsScanned: 1, SessionsSkipped: []string{"s-1", "s-`two`"}}
	md := string(RenderMarkdown(snap))
	assert.Contains(t, md, "sessions_skipped: 2\n")
	assert.Contains(t, md, "## Skipped (over review budget)\n\n- `s-1`\n- `` s-`two` ``\n")
	summary := string(RenderSummaryJSON(snap))
	assert.Contains(t, summary, `"sessions_scanned": 1`)
	assert.Contains(t, summary, `"sessions_skipped": 2`)
}

func TestRenderMarkdownMasksSecrets(t *testing.T) {
	// The detector needs the line breaks that rendering removes.
	key := "-----BEGIN " + "PRIVATE KEY-----\n" + strings.Repeat("QUJDREVGR0hJSktM", 5) + "\n"
	md := string(RenderMarkdown(DigestSnapshot{Signals: []Signal{
		{Kind: KindError, SubjectID: "s-1", ToolName: "Bash", Text: "cat failed:\n" + key},
	}}))
	assert.Contains(t, md, "cat failed:")
	assert.NotContains(t, md, "QUJDREVGR0hJSktM")
}

func TestCode(t *testing.T) {
	for _, tt := range []struct {
		name string
		text string
		want string
	}{
		{"empty", "", ""},
		{"embedded backticks", "use `pwd` now", "``use `pwd` now``"},
		{"boundary backticks", "`Bash` x3 identical arguments", "`` `Bash` x3 identical arguments ``"},
		{"trailing backtick", "run `pwd`", "`` run `pwd` ``"},
		{"longest run", "a``b```c", "````a``b```c````"},
		{"boundary spaces", "  text  ", "`   text   `"},
		{"leading space", " text", "` text`"},
		{"only spaces", "   ", "`   `"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, code(tt.text))
		})
	}
}
