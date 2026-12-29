package sourcefile

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSourceParseFailureCacheableClassifiesTransientErrors(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name string
		err  error
		want bool
	}{
		{name: "malformed", err: errors.New("malformed source"), want: true},
		{name: "permission", err: errors.New("permission denied"), want: false},
		{name: "scan", err: errors.New("temporary scan failure"), want: false},
		{name: "locked", err: errors.New("database is locked"), want: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, test.want, SourceParseFailureCacheable(test.err))
		})
	}
}

func TestFailureClassifierIgnoresSourcePath(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		path, message string
		want          bool
	}{
		{"/code/api/orders/session.json", "malformed source", true},
		{"/code/decode/session.json", "failed", false},
		{"/code/parse/session.json", "permission denied", false},
	} {
		t.Run(test.path, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, test.want, SourceParseFailureCacheable(fmt.Errorf("%s: %s", test.path, test.message), test.path))
		})
	}
}

func TestFailureClassifierIgnoresCompanionPath(t *testing.T) {
	t.Parallel()
	var value struct{}
	err := json.Unmarshal([]byte(`{"broken":?}`), &value)
	require.Error(t, err)
	assert.True(t, SourceParseFailureCacheable(
		fmt.Errorf("decode metadata /data/incomplete/session.json: %w", err),
		"/data/incomplete/session.jsonl",
	))
}
