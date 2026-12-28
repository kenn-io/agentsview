package opencodereview

import (
	"testing"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/fuzztest"
)

var fuzzOpenCodeReview = fuzztest.Target{
	NewFactory: NewProviderFactory,
	Agent:      parser.AgentOpenCodeReview,
	Path:       "home-user-code-app/efb23cb0-2f65-4f32-9f9d-310b0614b737.jsonl",
	Seeds: []fuzztest.Seed{{
		File: "opencodereview/Users-reviewer-src-wagtail-wagtail/efb23cb0-2f65-4f32-9f9d-310b0614b737.jsonl",
		Want: "removes a stale FIXME comment",
	}},
}

func FuzzProviderOpenCodeReview(f *testing.F) { fuzztest.Run(f, fuzzOpenCodeReview) }
