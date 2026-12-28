package main

import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/cli"
	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/db"
	"hegel.dev/go/hegel"
)

func TestCLIRecoverySelectorsFollowFlagGrammar(t *testing.T) {
	t.Parallel()
	trueValues := []string{"1", "t", "T", "TRUE", "true", "True"}
	falseValues := []string{"0", "f", "F", "FALSE", "false", "False"}
	cmd, _, err := newRootCommand().Find([]string{"session", "list"})
	require.NoError(t, err)
	assert.True(t, cli.RequestedErrorJSON(cmd, []string{"--json"}))
	hegel.Test(t, func(ht *hegel.T) {
		selected := hegel.Draw(ht, hegel.Integers(0, 1)) == 1
		values := falseValues
		if selected {
			values = trueValues
		}
		value := values[hegel.Draw(ht, hegel.Integers(0, len(values)-1))]
		formatJSON := hegel.Draw(ht, hegel.Integers(0, 1)) == 1
		format := "human"
		if formatJSON {
			format = "json"
		}
		args := []string{"--bogus", "--json=true", "--json=" + value}
		if hegel.Draw(ht, hegel.Integers(0, 1)) == 0 {
			args = append(args, "--format", format)
		} else {
			args = append(args, "--format="+format)
		}
		args = append(args, "--", "--json=true", "--format=json")
		assert.Equal(ht, selected || formatJSON, cli.RequestedErrorJSON(cmd, args))
	}, hegel.WithTestCases(1000))
}

func TestCLIRecoverySelectorsIgnoreStringFlagValues(t *testing.T) {
	t.Parallel()
	cmd, _, err := newRootCommand().Find([]string{"session", "list"})
	require.NoError(t, err)
	flags := []string{"--server", "--project", "--cursor"}
	values := []string{"--json", "--format=json"}
	hegel.Test(t, func(ht *hegel.T) {
		flag := flags[hegel.Draw(ht, hegel.Integers(0, len(flags)-1))]
		value := values[hegel.Draw(ht, hegel.Integers(0, len(values)-1))]
		arg := []string{flag, value, "--bogus"}
		if hegel.Draw(ht, hegel.Integers(0, 1)) == 1 {
			arg = []string{flag + "=" + value, "--bogus"}
		}
		assert.False(ht, cli.RequestedErrorJSON(cmd, arg))
	}, hegel.WithTestCases(1000))
}

func TestCLIRecoveryGroupedCommandAdvice(t *testing.T) {
	root := newRootCommand()
	sessionSearch, _, err := root.Find([]string{"session", "search"})
	require.NoError(t, err)

	cause := fmt.Errorf("%w: index missing", db.ErrSemanticUnavailable)
	semantic := &cli.DiagnosticError{Err: cause}
	cli.ApplyCLIRecovery(sessionSearch, cause, semantic)
	assert.Equal(t, "unavailable", semantic.Kind)
	assert.Contains(t, semantic.Hint, "agentsview index embeddings build")
	assert.Contains(t, semantic.Hint, "agentsview session search --help")
	assert.Contains(t, semantic.Hint, "--fts or --regex")

	missingSession := &cli.DiagnosticError{}
	cli.ApplyCLIRecovery(sessionSearch, cli.ErrSessionNotFound, missingSession)
	assert.Contains(t, missingSession.Hint, "agentsview source sync")

	sessionSync, _, err := root.Find([]string{"session", "sync"})
	require.NoError(t, err)
	assert.NotContains(t, cli.CommandRecoveryHint(sessionSync), "--host")

	sourceSync, _, err := root.Find([]string{"source", "sync"})
	require.NoError(t, err)
	assert.NotContains(t, cli.CommandRecoveryHint(sourceSync), "--host")
	failure := errors.New("sync failed")
	var diagnostic *cli.DiagnosticError
	require.ErrorAs(t, cli.ContextualizeError(sourceSync, failure, false), &diagnostic)
	assert.NotContains(t, diagnostic.Hint, "[[remote_hosts]]")
	require.NoError(t, sourceSync.ParseFlags([]string{"--host", "devbox"}))
	require.ErrorAs(t, cli.ContextualizeError(sourceSync, failure, false), &diagnostic)
	assert.Contains(t, diagnostic.Hint, "[[remote_hosts]]")

	for _, tc := range []struct {
		name   string
		path   []string
		want   string
		reject string
	}{
		{name: "postgres", path: []string{"replica", "pg", "push"}, want: "AGENTSVIEW_PG_URL"},
		{name: "clickhouse", path: []string{"replica", "clickhouse", "status"}, want: "AGENTSVIEW_CLICKHOUSE_URL"},
		{name: "raw sync", path: []string{"source", "raw", "status"}, want: "AGENTSVIEW_RAW_SYNC_URL"},
		{name: "raw cleanup", path: []string{"source", "raw", "clean-uploads"}, want: "AGENTSVIEW_PG_URL", reject: "AGENTSVIEW_RAW_SYNC_URL"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd, _, err := root.Find(tc.path)
			require.NoError(t, err)
			hint := cli.CommandRecoveryHint(cmd)
			assert.Contains(t, hint, tc.want)
			if tc.reject != "" {
				assert.NotContains(t, hint, tc.reject)
			}
		})
	}

	for _, tc := range []struct {
		name string
		path []string
	}{
		{name: "report stats", path: []string{"report", "stats"}},
		{name: "report activity", path: []string{"report", "activity"}},
		{name: "report usage", path: []string{"report", "usage", "daily"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd, _, err := root.Find(tc.path)
			require.NoError(t, err)
			requestErr := &url.Error{Op: "Get", URL: "http://127.0.0.1:1", Err: errors.New("connection refused")}
			d := &cli.DiagnosticError{}
			cli.ApplyCLIRecovery(cmd, requestErr, d)
			assert.Equal(t, "cannot reach server", d.Display)
			assert.Contains(t, d.Hint, "agentsview daemon status")
		})
	}

	hegel.Test(t, func(ht *hegel.T) {
		name := "namespace-" + hex.EncodeToString([]byte(hegel.Draw(ht, hegel.Text())))
		root := &cobra.Command{Use: "agentsview"}
		parent := &cobra.Command{Use: name}
		child := &cobra.Command{Use: "sync"}
		root.AddCommand(parent)
		parent.AddCommand(child)
		assert.NotContains(ht, cli.CommandRecoveryHint(child), "--host")
		assert.Contains(ht, cli.CommandRecoveryHint(child), child.CommandPath()+" --help")
	}, hegel.WithTestCases(1000))
}

func TestWriteCLIDiagnosticDeduplicatesSemanticAdvice(t *testing.T) {
	t.Parallel()
	cmd, _, err := newRootCommand().Find([]string{"session", "search"})
	require.NoError(t, err)
	cause := fmt.Errorf("%w: index missing", db.ErrSemanticUnavailable)
	diagnostic := &cli.DiagnosticError{Err: cause}
	cli.ApplyCLIRecovery(cmd, cause, diagnostic)
	var output bytes.Buffer
	cli.WriteDiagnostic(&output, diagnostic)
	assert.Equal(t, 1, strings.Count(output.String(), "index embeddings build"))
	assert.Contains(t, output.String(), "index missing")
}

func TestCLIRecoveryRemoteSentinelsHideURLSecrets(t *testing.T) {
	legacyRecoveryEnv(t)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotImplemented)
		_, _ = w.Write([]byte(`{"error":"unsupported"}`))
	}))
	defer ts.Close()
	hegel.Test(t, func(ht *hegel.T) {
		raw := []byte(hegel.Draw(ht, hegel.Text()))
		raw = raw[:min(len(raw), 256)] // Bound the local HTTP fixture request size.
		secret := hex.EncodeToString(raw)
		target, parseErr := url.Parse(ts.URL)
		require.NoError(ht, parseErr)
		target.User = url.UserPassword("private-user-"+secret, "private-pass-"+secret)
		target.Path = "/private-path-" + secret
		query := url.Values{"token": {"private-token-" + secret}}
		target.RawQuery = query.Encode()
		var stdout, stderr bytes.Buffer
		args := []string{"session", "sync", "codex:fixture", "--server", target.String()}
		if hegel.Draw(ht, hegel.Integers(0, 1)) == 1 {
			args = append(args, "--json")
		}
		err := executeCLIWithLegacyFlagCompat(args, &stdout, &stderr)
		require.Error(ht, err)
		require.ErrorIs(ht, err, db.ErrReadOnly)
		assert.Equal(ht, 1, cli.ReportError(err, &stderr))
		assert.Empty(ht, stdout.String())
		assert.Contains(ht, stderr.String(), "read-only")
		for _, part := range []string{"private-user-", "private-pass-", "private-path-", "private-token-", "/api/v1"} {
			assert.NotContains(ht, stderr.String(), part)
		}
		assert.NotContains(ht, stderr.String(), "--host")
		assert.NotContains(ht, stderr.String(), "daemon restart")
	}, hegel.WithTestCases(1000))
}

func TestCLIRecoveryWALCheckpointBusyNamesTheReader(t *testing.T) {
	cmd, _, err := newRootCommand().Find([]string{"source", "sync"})
	require.NoError(t, err)
	_, daemonErr := consumeDaemonSyncEvents(clitest.DaemonEventStream(strings.NewReader(
		"event: error\n" +
			`data: {"code":"archive_busy","error":"swap resync database: final wal checkpoint: wal checkpoint busy"}` +
			"\n\n",
	)))
	require.ErrorIs(t, daemonErr, db.ErrWALCheckpointBusy)
	for name, cause := range map[string]error{
		"local": fmt.Errorf("local sync: full resync not installed, archive unchanged: final wal checkpoint: %w",
			db.ErrWALCheckpointBusy),
		"daemon": fmt.Errorf("daemon sync: %w", daemonErr),
	} {
		t.Run(name, func(t *testing.T) {
			diagnostic := &cli.DiagnosticError{Err: cause}
			cli.ApplyCLIRecovery(cmd, cause, diagnostic)
			var output bytes.Buffer
			cli.WriteDiagnostic(&output, diagnostic)
			assert.Contains(t, output.String(), "another connection holds a read transaction on the archive")
			assert.Contains(t, output.String(), "close other programs reading sessions.db")
			assert.NotContains(t, output.String(), "remote_hosts")
		})
	}
}
