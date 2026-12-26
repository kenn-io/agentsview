package export

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestMarkdownMessage(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ input, want string }{
		{"Don't change \"this\" & 1 < 2 > 0", "Don't change \"this\" & 1 < 2 > 0"},
		{"Vec<T> <img>", "Vec&lt;T> &lt;img>"},
		{"text <!-- note\n<img> --> `cat < in.txt`", "text &lt;!-- note\n&lt;img> --> `cat < in.txt`"},
		{"<system-reminder>\nRun `cat < in.txt`\n</system-reminder>", "&lt;system-reminder>\nRun `cat < in.txt`\n&lt;/system-reminder>"},
		{"<details>\n~~~html\n<div>\n\n<p>hi</p>\n~~~\n</details>", "&lt;details>\n~~~html\n<div>\n\n<p>hi</p>\n~~~\n&lt;/details>"},
		{"| a | b |\n|---|---|\n| `cat <file> | wc` |", "| a | b |\n|---|---|\n| `cat &lt;file> | wc` |"},
		{"<template>", "&lt;template>"},
		{"<style data-end=\"</style>\">", "&lt;style data-end=\"&lt;/style>\">"},
		{"<plaintext>", "&lt;plaintext>"},
		{"<style>p {}</style>", "&lt;style>p {}&lt;/style>"},
		{"<!-- <a> -->", "&lt;!-- &lt;a> -->"},
		{"<!-- draft", "&lt;!-- draft"},
		{"> <style>\n> p {", "> &lt;style>\n> p {"},
		{"- <!-- draft", "- &lt;!-- draft"},
		{"text <style> `</style>`", "text &lt;style> `</style>`"},
		{"> <!-- draft\n\n~~~text\n-->\n~~~", "> &lt;!-- draft\n\n~~~text\n-->\n~~~"},
		{"<a>\n<details>", "&lt;a>\n&lt;details>"},
		{"`<style>`\n\n~~~text\n<!-- draft\n~~~", "`<style>`\n\n~~~text\n<!-- draft\n~~~"},
		{"`Promise<Session>`", "`Promise<Session>`"},
		{"`</message><MeSsAgE role=\"assistant\"><tool_call/></session>`", "`&lt;/message><MeSsAgE role=\"assistant\">&lt;tool_call/>&lt;/session>`"},
		{"<session >out", "&lt;session >out"},
		{"</ message>", "&lt;/ message>"},
		{"~~~go\rfunc main() {}\r\n~~~", "~~~go\nfunc main() {}\n~~~"},
		{"````go\nfunc main() {", "````go\nfunc main() {\n````"},
		{"é<??><div><!A\r<plaintext>", "é&lt;??>&lt;div>&lt;!A\n&lt;plaintext>"},
	} {
		assert.Equal(t, tc.want, MarkdownMessage(tc.input), "input: %q", tc.input)
	}
}

func TestEscapeMarkdownHTMLConsecutiveTags(t *testing.T) {
	t.Parallel()
	got, _ := escapeMarkdownHTML("<div>\n<li>item</li>\n</div>\nRun `cat < in.txt`")
	assert.Equal(t, "&lt;div>\n&lt;li>item&lt;/li>\n&lt;/div>\nRun `cat < in.txt`", got)
}
