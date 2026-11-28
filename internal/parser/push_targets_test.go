package parser

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestPushTargets(t *testing.T) {
	for _, tt := range []struct {
		name, command, output string
		want                  []PushTarget
	}{
		{"wrapped", "bash -lc 'git push --porcelain'", " \trefs/heads/local:refs/heads/feature\tabc1234..def5678", []PushTarget{{"github.com", "example/project", "feature"}}},
		{"wrapped dry", "bash -lc 'git push --dry-run --porcelain'", " \trefs/heads/local:refs/heads/feature\tabc1234..def5678", nil},
		{"ambiguous", "git push", " abc1234..def5678 HEAD -> feature", nil},
		{"refspec", "git push origin HEAD:refs/heads/feature", " abc1234..def5678 HEAD -> feature", []PushTarget{{"github.com", "example/project", "feature"}}},
		{"different source", "git push origin main:refs/heads/feature", " abc1234..def5678 HEAD -> feature", nil},
		{"qualified", "git push", " + abc1234...def5678 HEAD -> refs/heads/feature (forced update)", []PushTarget{{"github.com", "example/project", "feature"}}},
		{"porcelain", "git push --porcelain", " \trefs/heads/local:refs/heads/feature\tabc1234..def5678", []PushTarget{{"github.com", "example/project", "feature"}}},
		{"new", "git push", " * [new branch] HEAD -> refs/heads/feature", nil},
		{"rejected", "git push", " ! [rejected] HEAD -> refs/heads/feature", nil},
		{"tag", "git push", " abc1234..def5678 HEAD -> refs/tags/feature", nil},
		{"tracking ref", "git push", " abc1234..def5678 HEAD -> refs/remotes/feature", nil},
		{"dry", "git push --dry-run", " abc1234..def5678 HEAD -> refs/heads/feature", nil},
		{"combined dry flag", "git push -nv", " abc1234..def5678 HEAD -> refs/heads/feature", nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, PushTargets(tt.command, "To https://github.com/example/project.git\n"+tt.output))
		})
	}
}
