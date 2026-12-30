//go:build (linux && !android && (amd64 || arm64)) || (darwin && !ios && arm64) || (windows && (amd64 || arm64))

package codebuddy

import (
	"encoding/json/v2"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"hegel.dev/go/hegel"
)

func TestCodeBuddyCBCPartialUsageOrder(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "projects", "p", "usage.jsonl")
	hegel.Test(t, func(ht *hegel.T) {
		// Split one response into single-counter observations. Optional counters
		// can be missing or explicitly zero, including in the final response.
		keys := []string{"completion_thinking_tokens", "completion_tokens"}
		for _, key := range []string{"prompt_tokens", "cache_read_input_tokens", "cache_creation_input_tokens"} {
			if hegel.Draw(ht, hegel.Booleans()) {
				keys = append(keys, key)
			}
		}
		raw := make(map[string]int)
		for _, key := range keys {
			raw[key] = hegel.Draw(ht, hegel.Integers(0, 4096))
		}
		prompt, hasPrompt := raw["prompt_tokens"]
		output := raw["completion_tokens"]
		want := map[string]int{
			"output_tokens":    output,
			"reasoning_tokens": min(raw["completion_thinking_tokens"], output),
		}
		if hasPrompt {
			cached := raw["cache_read_input_tokens"] + raw["cache_creation_input_tokens"]
			want["input_tokens"] = max(0, prompt-cached)
		}
		for _, key := range []string{"cache_read_input_tokens", "cache_creation_input_tokens"} {
			if n, ok := raw[key]; ok {
				want[key] = n
			}
		}

		// Shrinking removes repeats and then leaves reasoning before completion.
		repeats := hegel.Draw(ht, hegel.Lists(hegel.SampledFrom(keys)).MaxSize(3))
		keys = append(keys, repeats...)
		for i := range len(keys) - 1 {
			j := i + hegel.Draw(ht, hegel.Integers(0, len(keys)-1-i))
			keys[i], keys[j] = keys[j], keys[i]
		}
		lines := []string{`{"id":"u","type":"message","role":"user","content":"go"}`}
		// A visible reply retains even a fully zero-valued usage record.
		visible := output == 0 || hegel.Draw(ht, hegel.Booleans())
		parent := "u"
		for i, key := range keys {
			item := `"type":"model-usage"`
			if visible && i == 0 {
				item = `"type":"reasoning","content":[{"type":"text","text":"thinking"}]`
			} else if visible && i == 1 {
				item = `"type":"message","role":"assistant","content":"answer"`
			}
			lines = append(lines, fmt.Sprintf(`{"id":"m%d","parentId":"%s",%s,"timestamp":%d,"providerData":{"agent":"cli","conversationRequestId":"req","messageId":"m","stepSeq":1,"rawUsage":{"%s":%d}}}`,
				i, parent, item, 1793000000000+int64(i), key, raw[key]))
			if visible && i < 2 {
				parent = fmt.Sprintf("m%d", i)
			}
		}
		writeCodeBuddyJSONL(ht, path, lines...)
		res, ok, err := parseCodeBuddyCBCFile(ht.Context(), codebuddyCBCParseInput{path: path, project: "p"})
		require.NoError(ht, err)
		require.True(ht, ok)
		require.Len(ht, res.Messages, 2)
		msg := res.Messages[1]
		assert.Equal(ht, !visible, msg.IsSystem)
		assert.Equal(ht, "cb:req:m:1", msg.SourceUUID)
		var got map[string]int
		require.NoError(ht, json.Unmarshal(msg.TokenUsage, &got))
		assert.Equal(ht, want, got, "raw %v, order %v", raw, keys)
		assert.Equal(ht, hasPrompt, msg.HasContextTokens)
		assert.Equal(ht, prompt, msg.ContextTokens)
		assert.True(ht, msg.HasOutputTokens)
		assert.Equal(ht, output, msg.OutputTokens)
		assert.Equal(ht, hasPrompt, res.Session.HasPeakContextTokens)
		assert.Equal(ht, prompt, res.Session.PeakContextTokens)
		assert.True(ht, res.Session.HasTotalOutputTokens)
		assert.Equal(ht, output, res.Session.TotalOutputTokens)
	}, hegel.WithTestCases(300), hegel.WithDatabase(""))
}
