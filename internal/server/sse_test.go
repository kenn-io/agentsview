package server

import (
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSSEStreamMultilineData(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		data string
		want string
	}{
		{"empty", "", "data: \n"},
		{"single line", "one", "data: one\n"},
		{"line feed", "one\ntwo", "data: one\ndata: two\n"},
		{"carriage return", "one\rtwo", "data: one\ndata: two\n"},
		{"CRLF", "one\r\ntwo", "data: one\ndata: two\n"},
		{"empty lines", "\r\none\n\rtwo\r", "data: \ndata: one\ndata: \ndata: two\ndata: \n"},
		{"field-like text", "one\n\nevent: two", "data: one\ndata: \ndata: event: two\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			stream := &SSEStream{w: recorder, f: recorder}
			require.True(t, stream.SendWithID("42", "change", tc.data))
			assert.Equal(t, "id: 42\nevent: change\n"+tc.want+"\n", recorder.Body.String())
			assert.True(t, recorder.Flushed)
		})
	}
}
