package parser

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestPushTargets(t *testing.T) {
	good := []PushTarget{{"example/project", "feature"}}
	porcelain := " \trefs/heads/local:refs/heads/feature\tabc1234..def5678"
	for _, tt := range []struct {
		name, command, output string
		want                  []PushTarget
	}{
		{"wrapped", "bash -lc 'git push --porcelain'", porcelain, good},
		{"env prefix", "env GIT_TERMINAL_PROMPT=0 git push --porcelain", porcelain, good},
		{"env shell", "env bash -c 'git push --porcelain'", porcelain, good},
		{"prefixed dry run", "git push --porcelain && timeout 60 git push --dry-run --porcelain", porcelain, nil},
		{"prefixed shell dry run", "git push --porcelain origin feature && env bash -c 'git push --dry-run --porcelain origin dry'", "=\tHEAD:refs/heads/feature\t[up to date]\nTo https://github.com/example/project.git\n \tHEAD:refs/heads/dry\tabc1234..def5678", nil},
		{"timeout shell dry run", "git push --porcelain && timeout 60 bash -c 'git push --dry-run --porcelain'", porcelain, nil},
		{"quoted refspec", `git push --porcelain origin "HEAD:refs/heads/$BRANCH"`, porcelain, good},
		{"quoted cwd", `git -C "$DIR" push --porcelain`, porcelain, good},
		{"unqualified output", "git push", " abc1234..def5678 HEAD -> feature", nil},
		{"forced branch", "git push --force --porcelain", "+\tHEAD:refs/heads/feature\tabc1234...def5678 (forced update)", good},
		{"update status", "git push --porcelain", " \tHEAD:refs/heads/feature\tupdate", good},
		{"new branch", "git push --porcelain", "*\tHEAD:refs/heads/feature\t[new branch]", nil},
		{"unchanged branch", "git push --porcelain", "=\tHEAD:refs/heads/feature\t[up to date]", nil},
		{"rejected branch", "git push --porcelain", "!\tHEAD:refs/heads/feature\t[rejected]", nil},
		{"tag", "git push --porcelain", " \trefs/tags/a:refs/tags/feature\tabc1234..def5678", nil},
		{"dynamic flag", "git push $FLAGS --porcelain", porcelain, nil},
		{"quoted dynamic option", `git push --porcelain origin "$X"`, porcelain, nil},
		{"dynamic global flag", "git $flags push --porcelain && git push", porcelain, nil},
		{"other dry flag", "git add -n . && git push --porcelain", porcelain, good},
		{"dry", "git push --dry-run --porcelain", porcelain, nil},
		{"abbreviated dry", "git push --dry --porcelain", porcelain, nil},
		{"longer dry abbreviation", "git push --dry-r --porcelain", porcelain, nil},
		{"end of options", "git push --porcelain -- origin feature", porcelain, good},
		{"combined dry flag", "git push -nv --porcelain", porcelain, nil},
		{"real then dry", "git push --porcelain origin feature && git push --dry-run --porcelain origin dry", porcelain + "\nDone\nTo https://github.com/example/project.git\n \tHEAD:refs/heads/dry\tabc1234..def5678\nDone", nil},
		{"multiple dry-run URLs", "git push --dry-run --porcelain origin; git push --porcelain missing", porcelain + "\nDone\nTo https://github.com/example/project.git\n \tHEAD:refs/heads/feature\tabc1234..def5678\nDone\nfatal: missing remote", nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, PushTargets(tt.command, "To https://github.com/example/project.git\n"+tt.output))
		})
	}
	assert.Equal(t, good, PushTargets("git push --porcelain", "To git@github.com:example/project.git\n"+porcelain))
}
