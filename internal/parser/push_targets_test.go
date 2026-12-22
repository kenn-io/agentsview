package parser

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestPushTargets(t *testing.T) {
	t.Parallel()
	good := []PushTarget{{"example/project", "feature"}}
	porcelain := " \trefs/heads/local:refs/heads/feature\tabc1234..def5678"
	for _, tt := range []struct {
		name, command, output string
		want                  []PushTarget
	}{
		{"env prefix", "env GIT_TERMINAL_PROMPT=0 git push --porcelain", porcelain, good},
		{"path git", "/usr/bin/git push --porcelain origin feature", porcelain, good},
		{"real then path dry", "git push --porcelain origin feature && /usr/bin/git push --dry-run --porcelain origin dry", porcelain + "\nDone\nTo https://github.com/example/project.git\n \tHEAD:refs/heads/dry\tabc1234..def5678\nDone", nil},
		{"real then dynamic shell dry", `git push --porcelain origin feature && bash -c "git push --dry-run --porcelain origin $BRANCH"`, "=\tHEAD:refs/heads/feature\t[up to date]\nTo https://github.com/example/project.git\n \tHEAD:refs/heads/dry\tabc1234..def5678", nil},
		{"real then opaque shell", `git push --porcelain origin feature && bash -c "$CMD"`, "=\tHEAD:refs/heads/feature\t[up to date]\nTo https://github.com/example/project.git\n \tHEAD:refs/heads/dry\tabc1234..def5678", nil},
		{"real then wrapped opaque shell", `git push --porcelain origin feature && env bash -c "$CMD"`, "=\tHEAD:refs/heads/feature\t[up to date]\nTo https://github.com/example/project.git\n \tHEAD:refs/heads/dry\tabc1234..def5678", nil},
		{"real then opaque login shell", `git push --porcelain origin feature && bash -lc "$CMD"`, "=\tHEAD:refs/heads/feature\t[up to date]\nTo https://github.com/example/project.git\n \tHEAD:refs/heads/dry\tabc1234..def5678", nil},
		{"literal login shell", `bash -lc 'git push --porcelain origin feature'`, porcelain, good},
		{"literal wrapped shell", `env bash -c 'git push --porcelain origin feature'`, porcelain, good},
		{"quoted refspec", `git push --porcelain origin "HEAD:refs/heads/$BRANCH"`, porcelain, good},
		{"quoted cwd", `git -C "$DIR" push --porcelain`, porcelain, good},
		{"dynamic non-push", `git add $FILES && git push --porcelain origin feature`, porcelain, good},
		{"unqualified output", "git push", " abc1234..def5678 HEAD -> feature", nil},
		{"forced branch", "git push --force --porcelain", "+\tHEAD:refs/heads/feature\tabc1234...def5678 (forced update)", good},
		{"ssh remote", "git push --porcelain", "To git@github.com:example/project.git\n" + porcelain, good},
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
		{"end of options", "git push --porcelain -- origin feature", porcelain, good},
		{"combined dry flag", "git push -nv --porcelain", porcelain, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			output := tt.output
			if !strings.HasPrefix(output, "To ") {
				output = "To https://github.com/example/project.git\n" + output
			}
			assert.Equal(t, tt.want, PushTargets(tt.command, output))
		})
	}
	t.Run("env shell dry run", func(t *testing.T) {
		command := "git push --porcelain origin feature && env bash -c 'git push --dry-run --porcelain origin dry'"
		output := "To https://github.com/example/project.git\n=\tHEAD:refs/heads/feature\t[up to date]\nTo https://github.com/example/project.git\n \tHEAD:refs/heads/dry\tabc1234..def5678"
		assert.Empty(t, PushTargets(command, output))
	})
}
