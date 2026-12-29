package db

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestParseUsageWebSearchRequests(t *testing.T) {
	tests := []struct {
		name      string
		tokenJSON string
		want      int
	}{
		{name: "empty blob", tokenJSON: "", want: 0},
		{
			name:      "no server tool use",
			tokenJSON: `{"input_tokens":10,"output_tokens":5}`,
			want:      0,
		},
		{
			name: "zero counter",
			tokenJSON: `{"input_tokens":10,"server_tool_use":` +
				`{"web_search_requests":0,"web_fetch_requests":2}}`,
			want: 0,
		},
		{
			name: "nonzero counter",
			tokenJSON: `{"input_tokens":10,"server_tool_use":` +
				`{"web_search_requests":3,"web_fetch_requests":2}}`,
			want: 3,
		},
		{
			name: "counter after other nested keys",
			tokenJSON: `{"server_tool_use":{"web_fetch_requests":2,` +
				`"web_search_requests":7},"output_tokens":5}`,
			want: 7,
		},
		{
			name: "string counter",
			tokenJSON: `{"server_tool_use":` +
				`{"web_search_requests":"4"}}`,
			want: 4,
		},
		{
			name: "negative counter reads as zero",
			tokenJSON: `{"server_tool_use":` +
				`{"web_search_requests":-4}}`,
			want: 0,
		},
		{
			name: "web fetch alone is not a search",
			tokenJSON: `{"server_tool_use":` +
				`{"web_fetch_requests":9}}`,
			want: 0,
		},
		{
			name: "a same-named key elsewhere is not counted",
			tokenJSON: `{"metadata":{"server_tool_use":` +
				`{"web_search_requests":9}},"output_tokens":5}`,
			want: 0,
		},
		{
			name:      "truncated blob",
			tokenJSON: `{"input_tokens":10,"server_tool_use":{"web_sea`,
			want:      0,
		},
		{
			name:      "non-object server_tool_use",
			tokenJSON: `{"server_tool_use":5}`,
			want:      0,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want,
				ParseUsageWebSearchRequests(tt.tokenJSON))
		})
	}
}
