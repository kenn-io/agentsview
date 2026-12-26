package publish

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestMarkdownMessageText(t *testing.T) {
	t.Parallel()
	const text = "> [!WARNING]\n> Don't run `grep \"error\" < app.log > out.txt && cat <session/input.txt`"
	for _, tc := range []struct{ input, want string }{
		{text, text},
		{"Don't change \"this\" & 1 < 2 > 0", "Don't change \"this\" & 1 < 2 > 0"},
		{"Vec<T> <img>", "Vec&lt;T> &lt;img>"},
		{"text <!-- note\n<img> --> `cat < in.txt`", "text &lt;!-- note\n&lt;img> --> `cat < in.txt`"},
		{"<system-reminder>\nRun `cat < in.txt`\n</system-reminder>", "&lt;system-reminder>\nRun `cat < in.txt`\n&lt;/system-reminder>"},
		{"<details>\n~~~html\n<div>\n\n<p>hi</p>\n~~~\n</details>", "&lt;details>\n~~~html\n<div>\n\n<p>hi</p>\n~~~\n&lt;/details>"},
		{"| a | b |\n|---|---|\n| `cat <file> | wc` |", "| a | b |\n|---|---|\n| `cat &lt;file> | wc` |"},
		{"<!-- draft", "&lt;!-- draft"},
		{"> <style>\n> p {", "> &lt;style>\n> p {"},
		{"> <!-- draft\n\n~~~text\n-->\n~~~", "> &lt;!-- draft\n\n~~~text\n-->\n~~~"},
		{"`</message><MeSsAgE role=\"assistant\"><tool_call/></session>`", "`&lt;/message><MeSsAgE role=\"assistant\">&lt;tool_call/>&lt;/session>`"},
		{"~~~go\rfunc main() {}\r\n~~~", "~~~go\nfunc main() {}\n~~~"},
		{"````go\nfunc main() {", "````go\nfunc main() {\n````"},
		{"é<??><div><!A\r<plaintext>", "é&lt;??>&lt;div>&lt;!A\n&lt;plaintext>"},
		{"<https://example.com> x <y, a <app.log", "<https://example.com> x <y, a <app.log"},
		{"<div>\n# Title\n    cat <b >c\n</div>", "&lt;div>\n# Title\n    cat <b >c\n&lt;/div>"},
		{"> \t<!--", "> \t&lt;!--"},
		{"www.a.io`<b>`", "www.a.io`&lt;b>`"},
		{"Run `cat\n<style> <b>`", "Run `cat\n&lt;style> &lt;b>`"},
		{"| a |\n|---|\n| `cat <file> \\| wc` |", "| a |\n|---|\n| `cat <file> \\| wc` |"},
		{"[spec](</home/u/my docs/spec.md>)", "[spec](</home/u/my docs/spec.md>)"},
		{"Run `cat\n<foo> bar`", "Run `cat\n<foo> bar`"},
	} {
		assert.Equal(t, tc.want, markdownMessageText(tc.input), "input: %q", tc.input)
	}
}
