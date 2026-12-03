// ABOUTME: Hidden profiling hooks for the sync command and spawned sync
// ABOUTME: workers (CPU/mem profiles and runtime trace) for performance analysis.
package main

import (
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"runtime/trace"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/pathutil"
)

// startSyncProfile starts whichever of the hidden --cpuprofile,
// --memprofile, and --trace outputs were requested on the sync
// command, and returns a closer that should be deferred from
// runSync. All three are best-effort: a failure to create or start
// a profile is logged and that channel is silently disabled, so a
// profiling typo never aborts a real sync.
func startSyncProfile(cfg SyncConfig) func() {
	var stoppers []func()
	cfg.CPUProfile = expandSyncProfilePath("cpuprofile", cfg.CPUProfile)
	cfg.MemProfile = expandSyncProfilePath("memprofile", cfg.MemProfile)
	cfg.Trace = expandSyncProfilePath("trace", cfg.Trace)

	if cfg.CPUProfile != "" {
		f, err := os.Create(cfg.CPUProfile)
		if err != nil {
			log.Printf("cpuprofile: create %s: %v", cfg.CPUProfile, err)
		} else if err := pprof.StartCPUProfile(f); err != nil {
			log.Printf("cpuprofile: start: %v", err)
			f.Close()
		} else {
			log.Printf("cpuprofile: writing %s", cfg.CPUProfile)
			stoppers = append(stoppers, func() {
				pprof.StopCPUProfile()
				f.Close()
			})
		}
	}

	if cfg.Trace != "" {
		f, err := os.Create(cfg.Trace)
		if err != nil {
			log.Printf("trace: create %s: %v", cfg.Trace, err)
		} else if err := trace.Start(f); err != nil {
			log.Printf("trace: start: %v", err)
			f.Close()
		} else {
			log.Printf("trace: writing %s", cfg.Trace)
			stoppers = append(stoppers, func() {
				trace.Stop()
				f.Close()
			})
		}
	}

	// Memory profile is captured at end (heap snapshot at exit), not
	// streamed, so we just stash the path and write on shutdown.
	memPath := cfg.MemProfile
	return func() {
		// Stop in reverse order so trace.Stop runs before file close. Finish
		// the streaming profiles before the forced GC and heap encoding below,
		// which are profiling shutdown work rather than the measured operation.
		for _, stop := range slices.Backward(stoppers) {
			stop()
		}
		if memPath == "" {
			return
		}
		runtime.GC() // get up-to-date statistics
		if err := writeHeapProfile(memPath); err != nil {
			log.Printf("memprofile: %v", err)
			return
		}
		log.Printf("memprofile: wrote %s", memPath)
	}
}

// writeHeapProfile replaces path with the current heap profile. It writes a
// temporary file in the same directory and renames it into place, so a process
// killed mid-write leaves the previous complete profile.
func writeHeapProfile(path string) error {
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("create %s: %w", path, err)
	}
	tmp := f.Name()
	err = pprof.WriteHeapProfile(f)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("write %s: %w", path, err)
	}
	return nil
}

// syncWorkerHeapSnapshotInterval is how often a profiling worker replaces its
// heap profile while the pass runs.
const syncWorkerHeapSnapshotInterval = 30 * time.Second

// startHeapSnapshots writes the heap profile at path once, then rewrites it on
// every tick until the returned stop function runs. A worker the daemon
// cancels, systemd stops, or the kernel kills for memory never runs its
// deferred profile writer, so the latest snapshot is the only heap profile such
// a run leaves. Snapshots do not force a collection: the heap profile already
// reports the most recent one.
func startHeapSnapshots(path string, every time.Duration) func() {
	snapshot := func() {
		if err := writeHeapProfile(path); err != nil {
			log.Printf("memprofile snapshot: %v", err)
		}
	}
	snapshot()
	done := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		ticker := time.NewTicker(every)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				snapshot()
			}
		}
	}()
	return func() {
		close(done)
		<-finished
	}
}

func expandSyncProfilePath(name, path string) string {
	expanded, err := pathutil.ExpandHome(path)
	if err != nil {
		log.Printf("%s: expand path: %v", name, err)
		return ""
	}
	return expanded
}

// Environment variables that enable profiling inside spawned sync workers.
// The parent CLI's profiling flags cannot reach a daemon's worker, so workers
// read these from the environment the daemon inherited at startup.
const (
	syncWorkerProfileDirEnv   = "AGENTSVIEW_SYNC_PROFILE_DIR"
	syncWorkerProfileTraceEnv = "AGENTSVIEW_SYNC_PROFILE_TRACE"
)

// startSyncWorkerProfile captures CPU and heap profiles, plus an optional
// runtime trace, from the worker process doing the sync work. Capture is
// opt-in and best-effort: invalid settings log a diagnostic and disable
// profiling without failing the pass.
func startSyncWorkerProfile(mode string) func() {
	disabled := func() {}
	root := strings.TrimSpace(os.Getenv(syncWorkerProfileDirEnv))
	if root == "" {
		return disabled
	}
	// Only known dispatch modes may become part of the output directory name.
	switch mode {
	case "startup", "sync", "resync-build", "audit":
	default:
		return disabled
	}
	var captureTrace bool
	if value := strings.TrimSpace(os.Getenv(syncWorkerProfileTraceEnv)); value != "" {
		var err error
		captureTrace, err = strconv.ParseBool(value)
		if err != nil {
			log.Printf("sync-worker profiling disabled: invalid %s: %v",
				syncWorkerProfileTraceEnv, err)
			return disabled
		}
	}
	root = expandSyncProfilePath(syncWorkerProfileDirEnv, root)
	if root == "" {
		return disabled
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		log.Printf("sync-worker profiling disabled: create directory: %v", err)
		return disabled
	}
	// Each worker owns a private directory, including when the configured root
	// already exists with broader permissions. The random suffix avoids reuse.
	dir, err := os.MkdirTemp(root, fmt.Sprintf("sync-worker-%s-%d-", mode, os.Getpid()))
	if err != nil {
		log.Printf("sync-worker profiling disabled: create worker directory: %v", err)
		return disabled
	}
	cfg := SyncConfig{
		CPUProfile: filepath.Join(dir, "cpu.pprof"),
		MemProfile: filepath.Join(dir, "memory.pprof"),
	}
	if captureTrace {
		cfg.Trace = filepath.Join(dir, "runtime.trace")
	}
	stopProfile := startSyncProfile(cfg)
	stopSnapshots := startHeapSnapshots(cfg.MemProfile, syncWorkerHeapSnapshotInterval)
	return func() {
		stopSnapshots()
		stopProfile()
	}
}
