package main

import (
	"bytes"
	"encoding/json/v2"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/postgres"
)

func TestPGRawParityCommandValidation(t *testing.T) {
	t.Run("requires --legacy flag", func(t *testing.T) {
		cmd := newPGRawParityCommand()
		cmd.SetOut(io.Discard)
		cmd.SetErr(io.Discard)
		cmd.SetArgs(nil)
		err := cmd.ExecuteContext(t.Context())
		require.ErrorContains(t, err, `required flag(s) "legacy" not set`)
	})

	t.Run("requires --machine and --device together", func(t *testing.T) {
		cmd := newPGRawParityCommand()
		cmd.SetOut(io.Discard)
		cmd.SetErr(io.Discard)
		cmd.SetArgs([]string{"--legacy", "legacy", "--machine", "laptop-a"})
		err := cmd.ExecuteContext(t.Context())
		require.ErrorContains(t, err, "machine")
		require.ErrorContains(t, err, "device")
	})

	t.Run("rejects hosted target without raw_tenant", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("AGENTSVIEW_DATA_DIR", dir)
		t.Setenv("AGENTSVIEW_PG_URL", "")
		t.Setenv("AGENTSVIEW_PG_SCHEMA", "")
		cfg := `
default_pg = "hosted"

[pg.legacy]
url = "postgres://127.0.0.1:5432/agentsview?sslmode=disable"
schema = "legacy_sessions"

[pg.hosted]
url = "postgres://127.0.0.1:5432/agentsview?sslmode=disable"
schema = "hosted_sessions"
`
		require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte(cfg), 0o600))
		cmd := newPGRawParityCommand()
		cmd.SetOut(io.Discard)
		cmd.SetErr(io.Discard)
		cmd.SetArgs([]string{"--legacy", "legacy", "hosted"})
		err := cmd.ExecuteContext(t.Context())
		require.ErrorContains(t, err, "raw-parity requires raw_tenant")
	})

	t.Run("rejects separate legacy target with raw_tenant configured", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("AGENTSVIEW_DATA_DIR", dir)
		t.Setenv("AGENTSVIEW_PG_URL", "")
		t.Setenv("AGENTSVIEW_PG_SCHEMA", "")
		cfg := `
default_pg = "hosted"

[pg.legacy]
url = "postgres://127.0.0.1:5432/agentsview?sslmode=disable"
schema = "other_hosted"
raw_tenant = "tenant-a"

[pg.hosted]
url = "postgres://127.0.0.1:5432/agentsview?sslmode=disable"
schema = "hosted_sessions"
raw_tenant = "tenant-a"
`
		require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte(cfg), 0o600))
		cmd := newPGRawParityCommand()
		cmd.SetOut(io.Discard)
		cmd.SetErr(io.Discard)
		cmd.SetArgs([]string{"--legacy", "legacy", "hosted"})
		err := cmd.ExecuteContext(t.Context())
		require.ErrorContains(t, err, "--legacy target must not configure raw_tenant")
	})

	t.Run("rejects same schema with different raw_tenant values", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("AGENTSVIEW_DATA_DIR", dir)
		t.Setenv("AGENTSVIEW_PG_URL", "")
		t.Setenv("AGENTSVIEW_PG_SCHEMA", "")
		cfg := `
default_pg = "hosted"

[pg.legacy]
url = "postgres://127.0.0.1:5432/agentsview?sslmode=disable"
schema = "hosted_sessions"
raw_tenant = "tenant-a"

[pg.hosted]
url = "postgres://127.0.0.1:5432/agentsview?sslmode=disable"
schema = "hosted_sessions"
raw_tenant = "tenant-b"
`
		require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte(cfg), 0o600))
		cmd := newPGRawParityCommand()
		cmd.SetOut(io.Discard)
		cmd.SetErr(io.Discard)
		cmd.SetArgs([]string{"--legacy", "legacy", "hosted"})
		err := cmd.ExecuteContext(t.Context())
		require.ErrorContains(t, err, "different raw_tenant values")
	})
}

func TestWriteRawParityReportFormats(t *testing.T) {
	t.Parallel()
	report := postgres.RawParityReport{
		Scope: postgres.RawParityScope{
			Machine:  "laptop-a",
			Device:   "dev-1",
			Provider: "claude",
		},
		Pass: false,
		Counts: postgres.RawParityCounts{
			Equal:       3,
			Differs:     1,
			LegacyOnly:  1,
			HostedOnly:  0,
			Ambiguous:   0,
			Unmatchable: 0,
		},
		Notes: map[string]int{
			"quality_signal_version_skew": 2,
		},
		Readiness: []postgres.RawParityReadiness{
			{Device: "dev-1", Provider: "claude", Projected: 2, Pending: 0, Failed: 0, Unsupported: 0},
		},
		Discrepancies: []postgres.RawParityDiscrepancy{
			{
				Class:     "differs",
				RawIDs:    []string{"claude:s1"},
				Legacy:    []postgres.RawParityLegacyRef{{ID: "claude:s1", Machine: "laptop-a"}},
				Differing: []string{"sessions.git_branch", "tool_calls.file_path"},
			},
		},
		OmittedDiscrepancies: 1,
	}

	var textBuf bytes.Buffer
	require.NoError(t, writeRawParityReport(&textBuf, report, false))
	assert.Contains(t, textBuf.String(), "parity pass=false unstable=false equal=3 differs=1 legacy_only=1 hosted_only=0 ambiguous=0 unmatchable=0 projected=2 pending=0 failed=0 unsupported=0")
	assert.Contains(t, textBuf.String(), "notes quality_signal_version_skew=2")
	assert.Contains(t, textBuf.String(), "class=differs legacy=claude:s1(laptop-a) raw=claude:s1 fields=sessions.git_branch,tool_calls.file_path")
	assert.Contains(t, textBuf.String(), "1 more discrepancies omitted")

	var jsonBuf bytes.Buffer
	require.NoError(t, writeRawParityReport(&jsonBuf, report, true))
	var decoded postgres.RawParityReport
	require.NoError(t, json.Unmarshal(jsonBuf.Bytes(), &decoded))
	assert.Equal(t, report, decoded)
}
