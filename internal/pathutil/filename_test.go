package pathutil

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestSanitizeFilename(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"Clean", "foo-bar.html", "foo-bar.html"},
		{"Spaces", "my file.html", "my_file.html"},
		{
			"SpecialChars",
			"a/b:c*d?.html",
			"a_b_c_d_.html",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := SanitizeFilename(tt.in)
			assert.Equal(t, tt.want, got)
		})
	}
}
