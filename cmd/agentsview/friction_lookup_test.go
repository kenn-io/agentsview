package main

import (
	"bytes"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
)

func TestFrictionLookupCLI(t *testing.T) {
	dataDir := testDataDir(t)
	t.Setenv("AGENTSVIEW_NO_DAEMON", "1")
	d := dbtest.OpenTestDBAt(t, filepath.Join(dataDir, "sessions.db"))
	dbtest.SeedFrictionError(t, d)
	ts := localServerProxy(t, d, dataDir)

	for _, tc := range []struct {
		name    string
		args    []string
		stdin   string
		remote  bool
		wantErr string
	}{
		{"argument", []string{"--json", "--tool", "Bash", "TS2322"}, "", true, ""},
		{"daemon disabled", []string{"TS2322"}, "", false, "daemon autostart is disabled"},
		{"no match", []string{"--json", "--tool", "Edit", "TS2322"}, "", true, ""},
		{"multiline stdin over HTTP", []string{"--format=json", "--limit=1"}, "incompatible type\ncheck the assignment", true, ""},
		{"different source location", []string{"--json", "main.ts:8:1: error TS2322"}, "", true, ""},
		{"blank stdin", nil, " \n", false, "text must be nonblank"},
		{"oversize stdin", nil, strings.Repeat("x", db.MaxFrictionLookupText+1), false, "at most"},
		{"invalid limit", []string{"--limit=101", "TS2322"}, "", false, "limit must be between"},
		{"invalid format", []string{"--format=yaml", "TS2322"}, "", false, "--format must be table or json"},
		{"mutually exclusive transports", []string{"--pg", "TS2322"}, "", true, "--server and --pg are mutually exclusive"},
		{"extra positional", []string{"a", "b"}, "", false, "accepts at most 1 arg"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := newRootCommand()
			root.SetIn(strings.NewReader(tc.stdin))
			var stdout, stderr bytes.Buffer
			root.SetOut(&stdout)
			root.SetErr(&stderr)
			args := []string{"friction", "lookup"}
			if tc.remote {
				args = append(args, "--server", ts.URL)
			}
			root.SetArgs(append(args, tc.args...))
			err := root.ExecuteContext(t.Context())
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err, stderr.String())
			var result db.FrictionLookupResult
			require.NoError(t, json.Unmarshal(stdout.Bytes(), &result))
			if tc.name == "no match" || tc.name == "different source location" {
				assert.JSONEq(t, `{"occurrences":[]}`, stdout.String())
				return
			}
			require.Len(t, result.Occurrences, 1)
			assert.Equal(t, "Bash", result.Occurrences[0].ToolName)
			assert.Equal(t, dbtest.FrictionErrorText, result.Occurrences[0].Text)
			assert.Equal(t, "claude:compiler-error", result.Occurrences[0].SessionID)
			assert.Equal(t, 1, result.Occurrences[0].FailingOrdinal)
			assert.Zero(t, result.Occurrences[0].CallIndex)
			if tc.remote {
				assert.Equal(t, ts.URL+"/sessions/claude/compiler-error?msg=1", result.Occurrences[0].WebURL)
			}
		})
	}
}

func TestFrictionLookupCLIOldServer(t *testing.T) {
	for _, version := range []int{0, 35} {
		t.Run(strconv.Itoa(version), func(t *testing.T) {
			var posts atomic.Int32
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost {
					posts.Add(1)
					http.NotFound(w, r)
					return
				}
				assert.Equal(t, "/api/v1/version", r.URL.Path)
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprintf(w, `{"api_version":%d,"data_version":1}`, version)
			}))
			t.Cleanup(ts.Close)
			root := newRootCommand()
			root.SetArgs([]string{"friction", "lookup", "--server", ts.URL, "TS2322"})
			require.ErrorContains(t, root.ExecuteContext(t.Context()), "upgrade the server")
			assert.Zero(t, posts.Load())
		})
	}
}

func TestFrictionLookupCLIUnreviewedArchive(t *testing.T) {
	dataDir := testDataDir(t)
	d := dbtest.OpenTestDBAt(t, filepath.Join(dataDir, "sessions.db"))
	require.NoError(t, d.UpsertSession(t.Context(), db.Session{ID: "claude:unreviewed", Agent: "claude", Project: "sample", Machine: "local"}))
	ts := localServerProxy(t, d, dataDir)

	root := newRootCommand()
	root.SetOut(&bytes.Buffer{})
	root.SetErr(&bytes.Buffer{})
	root.SetArgs([]string{"friction", "lookup", "--server", ts.URL, "TS2322"})
	err := root.ExecuteContext(t.Context())
	require.ErrorIs(t, err, db.ErrFrictionNotReviewed)
	assert.EqualError(t, err, db.ErrFrictionNotReviewed.Error())
}
