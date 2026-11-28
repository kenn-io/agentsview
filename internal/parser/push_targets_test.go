package parser

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestPushTargets(t *testing.T) {
	good := []PushTarget{{"github.com", "example/project", "feature"}}
	porcelain := " \trefs/heads/local:refs/heads/feature\tabc1234..def5678"
	for _, tt := range []struct {
		name, command, output string
		want                  []PushTarget
	}{
		{"wrapped", "bash -lc 'git push --porcelain'", porcelain, good},
		{"quoted refspec", `git push --porcelain origin "HEAD:refs/heads/$BRANCH"`, porcelain, good},
		{"quoted cwd", `git -C "$DIR" push --porcelain`, porcelain, good},
		{"unqualified output", "git push", " abc1234..def5678 HEAD -> feature", nil},
		{"forced human output", "git push --force", " + abc1234...def5678 HEAD -> feature (forced update)", nil},
		{"tag", "git push --porcelain", " \trefs/tags/a:refs/tags/feature\tabc1234..def5678", nil},
		{"new", "git push --porcelain", "*\tHEAD:refs/heads/feature\t[new branch]", nil},
		{"rejected", "git push --porcelain", "!\tHEAD:refs/heads/feature\t[rejected]", nil},
		{"dynamic flag", "git push $FLAGS --porcelain", porcelain, nil},
		{"quoted dynamic option", `git push --porcelain origin "$X"`, porcelain, nil},
		{"dynamic global flag", "git $flags push --porcelain && git push", porcelain, nil},
		{"braced dynamic flag", "git push ${PUSH_FLAGS} --porcelain", porcelain, nil},
		{"other dry flag", "git add -n . && git push --porcelain", porcelain, good},
		{"dry", "git push --dry-run --porcelain", porcelain, nil},
		{"combined dry flag", "git push -nv --porcelain", porcelain, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, PushTargets(tt.command, "To https://github.com/example/project.git\n"+tt.output))
		})
	}
}

func TestPushTargetsDryRunWithMultiplePushURLs(t *testing.T) {
	command := "git push --dry-run --porcelain origin; git push --porcelain missing"
	output := "To https://github.com/example/project.git\n \tHEAD:refs/heads/feature\tabc1234..def5678\nDone\nTo https://github.com/example/project.git\n \tHEAD:refs/heads/feature\tabc1234..def5678\nDone\nfatal: missing remote\n"
	assert.Empty(t, PushTargets(command, output))
}
