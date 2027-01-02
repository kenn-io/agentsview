//go:build !windows

package runtimestate

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"strconv"
	"sync"
	"syscall"

	"go.kenn.io/agentsview/internal/buildinfo"
	"go.kenn.io/kit/daemon"
)

const replicaWatchLifecycleTarget = "target"

func InstallReplicaWatchLifecycle(
	dataDir, backend, target string,
) (<-chan struct{}, func(), error) {
	store := daemon.RuntimeStore{
		Dir: dataDir, Prefix: backend + "-watch",
	}
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGUSR1)
	wake := make(chan struct{}, 1)
	done := make(chan struct{})
	go func() {
		for {
			select {
			case <-done:
				return
			case <-signals:
				select {
				case wake <- struct{}{}:
				default:
				}
			}
		}
	}()

	record := daemon.NewRuntimeRecord(
		"agentsview-"+backend+"-watch",
		buildinfo.Version,
		daemon.Endpoint{
			Network: "signal", Address: strconv.Itoa(os.Getpid()),
		},
	)
	record.Metadata = map[string]string{
		replicaWatchLifecycleTarget: target,
	}
	path, err := store.Write(record)
	if err != nil {
		signal.Stop(signals)
		close(done)
		return nil, nil, fmt.Errorf("publish lifecycle runtime: %w", err)
	}

	var once sync.Once
	cleanup := func() {
		once.Do(func() {
			signal.Stop(signals)
			close(done)
			_ = os.Remove(path)
		})
	}
	return wake, cleanup, nil
}

func NotifyReplicaWatchLifecycle(
	ctx context.Context, dataDir, backend, target string,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	store := daemon.RuntimeStore{
		Dir: dataDir, Prefix: backend + "-watch",
	}
	records, err := store.List()
	if err != nil {
		return fmt.Errorf("discover %s watch owner: %w", backend, err)
	}
	service := "agentsview-" + backend + "-watch"
	for _, record := range records {
		if record.Service != service ||
			record.Metadata[replicaWatchLifecycleTarget] != target {
			continue
		}
		if daemon.CompareRuntimeProcessIdentity(record) != daemon.ProcessIdentityMatch {
			continue
		}
		process, err := os.FindProcess(record.PID)
		if err != nil {
			return fmt.Errorf("find %s watch owner: %w", backend, err)
		}
		if err := process.Signal(syscall.SIGUSR1); err != nil {
			return fmt.Errorf("notify %s watch owner: %w", backend, err)
		}
		return nil
	}
	return errors.New(
		backend + " push --watch owner is not running for the selected target; " +
			"start or restart its configured background service",
	)
}

// ReplicaWatchRunningVersion returns the build version of a live replica watch
// process for backend (matching target when targetKnown is true), using the
// identity-checked lifecycle runtime record published by the watcher.
func ReplicaWatchRunningVersion(
	dataDir, backend, target string, targetKnown bool,
) (string, bool) {
	store := daemon.RuntimeStore{
		Dir: dataDir, Prefix: backend + "-watch",
	}
	records, err := store.List()
	if err != nil {
		return "", false
	}
	service := "agentsview-" + backend + "-watch"
	for _, record := range records {
		if record.Service != service {
			continue
		}
		if targetKnown && record.Metadata[replicaWatchLifecycleTarget] != target {
			continue
		}
		if daemon.CompareRuntimeProcessIdentity(record) != daemon.ProcessIdentityMatch {
			continue
		}
		if record.Version != "" {
			return record.Version, true
		}
	}
	return "", false
}
