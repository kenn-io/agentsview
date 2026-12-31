package sourcefile

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"testing"

	"github.com/mattn/go-sqlite3"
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
		{name: "rollback required", err: fmt.Errorf("query steps: %w", sqlite3.Error{
			Code: sqlite3.ErrReadonly, ExtendedCode: sqlite3.ErrReadonlyRollback,
		}), want: true},
		{name: "readonly", err: fmt.Errorf("query steps: %w", sqlite3.Error{
			Code: sqlite3.ErrReadonly, ExtendedCode: sqlite3.ErrNoExtended(sqlite3.ErrReadonly),
		}), want: true},
		{name: "busy", err: fmt.Errorf("query steps: %w", sqlite3.Error{
			Code: sqlite3.ErrBusy, ExtendedCode: sqlite3.ErrNoExtended(sqlite3.ErrBusy),
		}), want: false},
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
