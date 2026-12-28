//go:build (linux && !android && (amd64 || arm64)) || (darwin && !ios && arm64) || (windows && (amd64 || arm64))

package signals

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"hegel.dev/go/hegel"
)

func TestCountDuplicatePromptsMatchesPairwiseReference(t *testing.T) {
	t.Parallel()
	tokens := hegel.Lists(hegel.SampledFrom([]string{
		"alpha", "beta", "gamma", "delta", "epsilon", "zeta",
		"eta", "theta", "iota", "kappa", "lambda", "mu",
	})).MinSize(4).MaxSize(15)
	hegel.Test(t, func(ht *hegel.T) {
		// Drawing the count first keeps lists near 60 prompts common; Lists alone favors short ones.
		count := hegel.Draw(ht, hegel.Integers(1, 60))
		tokenLists := hegel.Draw(ht, hegel.Lists(tokens).MinSize(count).MaxSize(count))
		prompts := make([]promptInfo, 0, len(tokenLists))
		for i, tokens := range tokenLists {
			normalized := fmt.Sprintf("synthetic prompt item %d", i)
			if i > 0 && hegel.Draw(ht, hegel.WeightedBooleans(1.0/8)) {
				normalized = prompts[hegel.Draw(ht, hegel.Integers(0, i-1))].Normalized
			}
			prompts = append(prompts, promptInfo{
				Normalized: normalized,
				Tokens:     tokens,
			})
		}
		assert.Equal(ht, countDuplicatePromptsPairwise(prompts), countDuplicatePrompts(prompts))
	}, hegel.WithTestCases(100), hegel.WithDatabase(""))
}

func countDuplicatePromptsPairwise(prompts []promptInfo) int {
	seen := make([]promptInfo, 0, len(prompts))
	repeats := 0
	for _, p := range prompts {
		if IsControlPrompt(p.Normalized) ||
			len(p.Normalized) < 20 || len(p.Tokens) < 4 {
			continue
		}
		duplicate := false
		for _, previous := range seen {
			if p.Normalized == previous.Normalized ||
				pairwiseJaccard(p.Tokens, previous.Tokens) >= 0.85 {
				duplicate = true
				break
			}
		}
		if duplicate {
			repeats++
			continue
		}
		seen = append(seen, p)
	}
	return repeats
}

func pairwiseJaccard(current, previous []string) float64 {
	currentSet := make(map[string]struct{}, len(current))
	for _, token := range current {
		currentSet[token] = struct{}{}
	}
	intersections := 0
	union := len(currentSet)
	for _, token := range previous {
		if _, ok := currentSet[token]; ok {
			intersections++
		} else {
			union++
		}
	}
	return float64(intersections) / float64(union)
}
