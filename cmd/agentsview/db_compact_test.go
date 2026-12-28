package main

import (
	"bytes"
	"encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/cli/daemonctl"
	"go.kenn.io/agentsview/internal/db/rebuilddb"
	"go.kenn.io/agentsview/internal/storage"
)

func TestDecideCompactRoute(t *testing.T) {
	tests := []struct {
		name       string
		tr         daemonctl.Transport
		stagingDir string
		delegate   bool
		wantErr    string
	}{
		{
			name:     "writable daemon delegates",
			tr:       daemonctl.Transport{Mode: daemonctl.TransportHTTP},
			delegate: true,
		},
		{
			name:       "writable daemon rejects staging dir",
			tr:         daemonctl.Transport{Mode: daemonctl.TransportHTTP},
			stagingDir: "/tmp/staging",
			wantErr:    "--staging-dir requires direct archive access",
		},
		{
			name: "read-only pg server compacts directly",
			tr:   daemonctl.Transport{Mode: daemonctl.TransportHTTP, ReadOnly: true},
		},
		{
			name: "read-only server allows staging dir",
			tr:   daemonctl.Transport{Mode: daemonctl.TransportHTTP, ReadOnly: true},
			// A read-only server does not own the SQLite archive, so the
			// direct-only staging flag stays usable without stopping it.
			stagingDir: "/tmp/staging",
		},
		{
			name:    "unreachable writable daemon refuses direct",
			tr:      daemonctl.Transport{Mode: daemonctl.TransportDirect, DirectReadOnly: true},
			wantErr: "cannot compact directly",
		},
		{
			name: "no daemon compacts directly",
			tr:   daemonctl.Transport{Mode: daemonctl.TransportDirect},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			delegate, err := decideCompactRoute(tt.tr, tt.stagingDir)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.delegate, delegate)
		})
	}
}

func TestDBCompactJSONRequiresYes(t *testing.T) {
	t.Parallel()
	cmd := newDBCompactCommand()
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"--format", "json"})

	err := cmd.Execute()
	require.EqualError(t, err, "--format json requires --yes for db compact")
	require.Empty(t, stdout.String(), "JSON mode must not mix a prompt into stdout")
}

func TestDBCompactResultJSONNewline(t *testing.T) {
	t.Parallel()
	var output bytes.Buffer
	require.NoError(t, writeDBCompactResult(&output, rebuilddb.CompactResult{}, true))
	var result rebuilddb.CompactResult
	require.NoError(t, json.Unmarshal(output.Bytes(), &result))
	require.Equal(t, byte('\n'), output.Bytes()[output.Len()-1])
}

func TestRequestDBCompactResponse(t *testing.T) {
	for _, tt := range []struct {
		name      string
		sse, done bool
		wantErr   string
	}{
		{name: "empty success", wantErr: io.ErrUnexpectedEOF.Error()},
		{name: "SSE stream", sse: true, done: true},
		{name: "stream without done", sse: true, wantErr: "compaction outcome is unknown"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Contains(t, r.Header.Get("Accept"), "text/event-stream")
				if tt.sse {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = io.WriteString(w, "event: progress\ndata: {\"phase\":\"building\",\"bytes\":5,\"total_bytes\":10}\n\n")
					if tt.done {
						_, _ = io.WriteString(w, "event: done\ndata: {\"reclaimed_bytes\":42,\"duration_millis\":7}\n\n")
					}
				}
			}))
			defer endpoint.Close()
			var phases []string
			result, err := requestDBCompact(t.Context(), daemonctl.Transport{URL: endpoint.URL}, "", rebuilddb.CompactOptions{Progress: func(p rebuilddb.CompactProgress) { phases = append(phases, p.Phase) }})
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				if !tt.sse {
					require.ErrorIs(t, err, io.ErrUnexpectedEOF)
					return
				}
				require.ErrorContains(t, err, "whether saving resumed")
				var notStarted storage.PushNotStartedError
				require.NotErrorAs(t, err, &notStarted)
				return
			}
			require.NoError(t, err)
			require.Equal(t, []string{"building"}, phases)
			require.Equal(t, int64(42), result.ReclaimedBytes)
		})
	}
}
