//go:build unix

package main

import (
	"context"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/storage"
)

func configureRestartTestProcess(*exec.Cmd)                 {}
func interruptRestartTestProcess(process *os.Process) error { return process.Signal(syscall.SIGTERM) }

func TestServeLoopSIGHUP(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"caught", "ignored", "replica"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			cmd := exec.CommandContext(t.Context(),
				os.Args[0], "-test.v",
				"-test.run=^TestServeLoopSIGHUPHelperProcess$",
			)
			cmd.Env = append(os.Environ(), "AGENTSVIEW_SIGHUP_HELPER="+mode)
			out, err := cmd.CombinedOutput()

			require.NoError(t, err, string(out))
			assert.Contains(t, string(out), "SIGHUP "+mode)
		})
	}
}

func TestServeLoopSIGHUPHelperProcess(t *testing.T) {
	mode := os.Getenv("AGENTSVIEW_SIGHUP_HELPER")
	if mode == "" {
		t.Skip("subprocess helper")
	}
	// The test binary may itself have inherited an ignored SIGHUP.
	if mode == "ignored" {
		signal.Ignore(syscall.SIGHUP)
	} else {
		signal.Notify(make(chan os.Signal, 1), syscall.SIGHUP)
		signal.Reset(syscall.SIGHUP)
	}
	if mode == "replica" {
		cfg := config.Config{Host: "127.0.0.1", DataDir: t.TempDir(), CursorSecret: "c2VjcmV0"}
		startup, err := prepareReplicaServeImpl(t.Context(), sqliteReplica{dir: t.TempDir()}, cfg, "", nil, false)
		require.NoError(t, err)
		defer startup.cleanup()
		require.NoError(t, syscall.Kill(os.Getpid(), syscall.SIGHUP))
		select {
		case <-startup.ctx.Done():
		case <-time.After(10 * time.Second):
			require.FailNow(t, "SIGHUP did not stop replica serve")
		}
		t.Log("SIGHUP " + mode)
		return
	}

	err := runServeLoop(t.Context(), config.Config{}, serveOptions{}, 0, func(ctx context.Context, _ config.Config, _ serveOptions, _ int) error {
		require.NoError(t, syscall.Kill(os.Getpid(), syscall.SIGHUP))
		if mode == "ignored" {
			assert.True(t, signal.Ignored(syscall.SIGHUP), "serve must not catch an ignored SIGHUP")
		} else {
			select {
			case <-ctx.Done():
			case <-time.After(10 * time.Second):
				require.FailNow(t, "SIGHUP did not stop serve")
			}
		}
		t.Log("SIGHUP " + mode)
		return nil
	})
	require.NoError(t, err)
}

// sqliteReplica serves a scratch SQLite archive in place of a remote replica.
type sqliteReplica struct {
	storage.Replica
	dir string
}

func (sqliteReplica) Name() string        { return "sqlite" }
func (sqliteReplica) DisplayName() string { return "SQLite" }

func (sqliteReplica) Targets(config.Config) ([]storage.ReplicaTargetRef, error) {
	return []storage.ReplicaTargetRef{{}}, nil
}

func (sqliteReplica) ResolveTarget(config.Config, storage.ReplicaTargetRef) (storage.ConfiguredReplica, error) {
	return storage.ConfiguredReplica{Target: storage.ReplicaTarget{URL: "sqlite"}}, nil
}

func (r sqliteReplica) OpenServeStore(ctx context.Context, _ storage.ReplicaTarget) (storage.ReplicaStore, error) {
	return archivedb.Wrap(db.Open(ctx, filepath.Join(r.dir, "replica.db")))
}
