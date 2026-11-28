package parser

import (
	"github.com/stretchr/testify/assert"
	"testing"
)

func TestPushTargets(t *testing.T) {
	for _, tt := range []struct {
		name, output string
		want         []PushTarget
	}{
		{"https", "To https://github.com/example/project.git\n   abcd123..def4567  HEAD -> feature/x", []PushTarget{{"github.com", "example/project", "feature/x"}}},
		{"ssh forced", "To git@github.com:example/project.git\n + abcd123...def4567 HEAD -> refs/heads/feature (forced update)", []PushTarget{{"github.com", "example/project", "feature"}}},
		{"new", "To git@github.com:example/project.git\n * [new branch] HEAD -> feature", nil},
		{"rejected", "To git@github.com:example/project.git\n ! [rejected] HEAD -> feature", nil},
		{"delete", "To git@github.com:example/project.git\n - [deleted] feature", nil},
		{"tag", "To git@github.com:example/project.git\n abc1234..def5678 HEAD -> refs/tags/v1", nil},
		{"other host", "To https://example.org/example/project.git\n abc1234..def5678 HEAD -> main", nil},
	} {
		t.Run(tt.name, func(t *testing.T) { assert.Equal(t, tt.want, PushTargets(tt.output)) })
	}
}
