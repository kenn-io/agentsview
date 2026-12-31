package worktree

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNormalizePath(t *testing.T) {
	for _, tc := range []struct {
		name, path, want string
	}{
		{"drive parent traversal", "C:/../code/app.dev", "C:/code/app.dev"},
		{"lowercase drive", "c:/../code/app.dev", "c:/code/app.dev"},
		{"drive root", `C:\repo\..\..\`, "C:/"},
		{"drive relative", "C:code/app.dev", "C:code/app.dev"},
		{"UNC parent traversal", "//host/share/../other.dev/app.dev", "//host/share/other.dev/app.dev"},
		{"UNC share root", `\\host\share\repo\..\..\..\`, "//host/share/"},
		{"UNC split separators", "//host//share//repo/../app.dev", "//host/share/app.dev"},
		{"POSIX root", "/../code/app.dev", "/code/app.dev"},
		{"POSIX colon directory", "/:/../code/app.dev", "/code/app.dev"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, NormalizePath(tc.path))
		})
	}
}

func TestNormalizeRule(t *testing.T) {
	for _, tc := range []struct {
		name    string
		in      Rule
		want    Rule
		problem string
	}{
		{
			"explicit default",
			Rule{PathPrefix: "/code/app/", Project: " app "},
			Rule{PathPrefix: "/code/app", Layout: LayoutExplicit, Project: "app"},
			"",
		},
		{
			"pattern implies layout",
			Rule{PathPrefix: "/code", Pattern: ` \{repo}.*\ `},
			Rule{PathPrefix: "/code", Layout: LayoutPattern, Pattern: "{repo}.*"},
			"",
		},
		{
			"pattern with explicit project",
			Rule{PathPrefix: "/code", Layout: LayoutPattern, Pattern: "{repo}/*", Project: "app"},
			Rule{},
			"project must be empty",
		},
		{
			"pattern on explicit layout",
			Rule{PathPrefix: "/code", Layout: LayoutExplicit, Project: "app", Pattern: "{repo}/*"},
			Rule{},
			"pattern is only allowed",
		},
		{"pattern missing", Rule{PathPrefix: "/code", Layout: LayoutPattern}, Rule{}, "pattern is required"},
		{"no placeholder", Rule{PathPrefix: "/code", Pattern: "*/*"}, Rule{}, "exactly once"},
		{"two placeholders", Rule{PathPrefix: "/code", Pattern: "{repo}/{repo}"}, Rule{}, "exactly once"},
		{"unknown placeholder", Rule{PathPrefix: "/code", Pattern: "{repo}/{branch}"}, Rule{}, "only {repo} may use braces"},
		{"parent segment", Rule{PathPrefix: "/code", Pattern: "../{repo}"}, Rule{}, "segment"},
		{"empty segment", Rule{PathPrefix: "/code", Pattern: "{repo}//*"}, Rule{}, "segment"},
		{"wildcard touches placeholder", Rule{PathPrefix: "/code", Pattern: "{repo}*"}, Rule{}, "separate {repo} from *"},
		{"double wildcard", Rule{PathPrefix: "/code", Pattern: "{repo}/**"}, Rule{}, "** is not supported"},
		{"wildcards around placeholder", Rule{PathPrefix: "/code", Pattern: "*.{repo}.*"}, Rule{}, "only one side"},
		{
			"wildcard on one side per folder",
			Rule{PathPrefix: "/code", Pattern: "*/x-{repo}.*"},
			Rule{PathPrefix: "/code", Layout: LayoutPattern, Pattern: "*/x-{repo}.*"},
			"",
		},
		{"unknown layout", Rule{PathPrefix: "/code", Layout: "repo_dot_suffix"}, Rule{}, "layout must be"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := tc.in.Normalize()
			if tc.problem != "" {
				assert.ErrorContains(t, err, tc.problem)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}
