// ABOUTME: startup-state.json publishes the starting daemon's pid, phase,
// ABOUTME: and progress so `serve status` can report them during startup.
package runtimestate

import (
	"cmp"
	"encoding/json/v2"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.kenn.io/agentsview/internal/buildinfo"
	"go.kenn.io/agentsview/internal/db"
	syncpkg "go.kenn.io/agentsview/internal/sync"
)

// StartupStateFileName is the data-dir file holding the starting
// daemon's progress snapshot. It exists exactly as long as the daemon
// start lock is held; readers must only trust it while
// IsDaemonStarting reports true.
const StartupStateFileName = "startup-state.json"

// StartupDetailThrottle bounds how often detail-only updates rewrite
// the state file during high-frequency sync progress callbacks.
const StartupDetailThrottle = time.Second

type StartupState struct {
	PID              int       `json:"pid"`
	Version          string    `json:"version,omitempty"`
	StartedAt        time.Time `json:"started_at"`
	Phase            string    `json:"phase"`
	Detail           string    `json:"detail,omitempty"`
	LogPath          string    `json:"log_path,omitempty"`
	Host             string    `json:"host,omitempty"`
	BrowserURL       string    `json:"browser_url,omitempty"`
	Port             int       `json:"port,omitempty"`
	ExplicitPort     *int      `json:"explicit_port,omitempty"`
	RuntimeError     string    `json:"runtime_error,omitempty"`
	CreateTime       string    `json:"create_time,omitempty"`
	APIVersion       int       `json:"api_version,omitempty"`
	DataVersion      int       `json:"data_version,omitempty"`
	CaddyPID         int       `json:"caddy_pid,omitempty"`
	CaddyCreateTime  string    `json:"caddy_create_time,omitempty"`
	RequireAuth      bool      `json:"require_auth,omitempty"`
	RequireAuthKnown bool      `json:"require_auth_known,omitempty"`
	Persistent       bool      `json:"persistent,omitempty"`
	IdleTimeout      string    `json:"idle_timeout,omitempty"`
	NoSync           bool      `json:"no_sync,omitempty"`
	NoSyncKnown      bool      `json:"no_sync_known,omitempty"`
	UpdatedAt        time.Time `json:"updated_at"`
}

func StartupStatePath(dataDir string) string {
	return filepath.Join(dataDir, StartupStateFileName)
}

// ServeLogPath is where a background-launched serve child writes its
// startup output.
func ServeLogPath(dataDir string) string {
	return filepath.Join(dataDir, "serve.log")
}

// StartupStateWriter persists throttled startup progress snapshots.
// Write failures are logged once and otherwise ignored: startup
// transparency must never break startup.
type StartupStateWriter struct {
	mu           sync.Mutex
	path         string
	State        StartupState
	syncProgress syncpkg.Progress
	lastWrite    time.Time
	warnOnce     sync.Once
	now          func() time.Time
}

func NewStartupStateWriter(
	dataDir string, now func() time.Time,
) *StartupStateWriter {
	w := &StartupStateWriter{
		path: StartupStatePath(dataDir),
		now:  now,
	}
	w.State.PID = os.Getpid()
	w.State.Version = buildinfo.Version
	w.State.StartedAt = now()
	if createTime, ok := ProcessCreateTimeMillis(w.State.PID); ok {
		w.State.CreateTime = strconv.FormatInt(createTime, 10)
	}
	if RunningAsBackgroundChild() {
		// Only a background child's output lands in serve.log; a
		// foreground serve prints to the invoking terminal.
		w.State.LogPath = ServeLogPath(dataDir)
	}
	return w
}

// SetPhase records a phase transition and clears the previous phase's
// detail. Phase changes persist immediately, bypassing the throttle.
func (w *StartupStateWriter) SetPhase(phase string) {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if phase == w.State.Phase {
		return
	}
	w.State.Phase = phase
	w.State.Detail = ""
	w.write()
}

// SetPhaseDetail publishes a discrete startup step immediately. Unlike session
// counters, a step may be reported only once before a long operation starts.
func (w *StartupStateWriter) SetPhaseDetail(phase, detail string) {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.State.Phase == phase && w.State.Detail == detail {
		return
	}
	w.State.Phase, w.State.Detail = phase, detail
	w.write()
}

// Step returns the current startup step as a sentence start, and when it began.
func (w *StartupStateWriter) Step() (string, time.Time) {
	w.mu.Lock()
	defer w.mu.Unlock()
	step := cmp.Or(w.State.Detail, w.State.Phase, "starting")
	return strings.ToUpper(step[:1]) + step[1:], cmp.Or(w.State.UpdatedAt, w.State.StartedAt)
}

// SetCaddyProcess publishes the managed proxy identity as soon as it starts,
// before the daemon runtime record exists. This lets daemon stop clean up the
// proxy even when startup is interrupted before runtime publication.
func (w *StartupStateWriter) SetCaddyProcess(pid int) {
	if w == nil || pid <= 0 {
		return
	}
	createTime := ""
	if created, ok := ProcessCreateTimeMillis(pid); ok {
		createTime = strconv.FormatInt(created, 10)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.State.CaddyPID = pid
	w.State.CaddyCreateTime = createTime
	w.write()
}

// SetSyncProgress publishes one-shot stages immediately; only repeated session
// counters may be throttled. A dropped stage has no later callback to retry it.
func (w *StartupStateWriter) SetSyncProgress(p syncpkg.Progress) {
	if w == nil {
		return
	}
	phase := "initial sync"
	if p.Resync {
		phase = "full resync"
	}
	detail := StartupProgressDetail(p)
	w.mu.Lock()
	defer w.mu.Unlock()
	previous := w.syncProgress
	w.syncProgress = p
	if phase != w.State.Phase || p.Phase != previous.Phase ||
		p.Detail != previous.Detail || p.Hint != previous.Hint ||
		(p.SessionsTotal > 0) != (previous.SessionsTotal > 0) {
		w.State.Phase, w.State.Detail = phase, detail
		w.write()
	} else {
		w.setDetailLocked(detail)
	}
}

// SetDetail records fine-grained progress within the current phase,
// persisted at most once per StartupDetailThrottle.
func (w *StartupStateWriter) SetDetail(detail string) {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.setDetailLocked(detail)
}

func (w *StartupStateWriter) setDetailLocked(detail string) {
	// state.Detail only changes when a write happens, so this dedup
	// compares against what a reader can actually see. Storing a
	// throttled detail in memory first would make a stable detail
	// match itself on every later call and never persist.
	if detail == "" || detail == w.State.Detail {
		return
	}
	// Publish the first detail for a new phase immediately. This costs at most
	// one extra write per phase and prevents the phase write itself from hiding
	// the only useful description of a long-running step. Once detail exists,
	// keep throttling high-frequency counter updates as before.
	if w.State.Detail != "" && w.now().Sub(w.lastWrite) < StartupDetailThrottle {
		return
	}
	w.State.Detail = detail
	w.write()
}

// write persists the current state atomically via temp file + rename
// so readers never observe a partial JSON document. Callers hold w.mu.
func (w *StartupStateWriter) write() {
	w.State.UpdatedAt = w.now()
	data, err := json.Marshal(w.State)
	if err != nil {
		w.warn(err)
		return
	}
	if err := writeStartupState(filepath.Dir(w.path), data); err != nil {
		w.warn(err)
		return
	}
	w.lastWrite = w.now()
}

func writeStartupState(dataDir string, data []byte) error {
	root, err := os.OpenRoot(dataDir)
	if err != nil {
		return err
	}
	defer root.Close()
	tmp := StartupStateFileName + ".tmp"
	if err := root.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	defer func() { _ = root.Remove(tmp) }()
	// Root.Rename can replace a snapshot still open by Windows readers.
	return root.Rename(tmp, StartupStateFileName)
}

func (w *StartupStateWriter) warn(err error) {
	w.warnOnce.Do(func() {
		log.Printf("warning: cannot write startup state: %v", err)
	})
}

// ReadStartupState loads the startup snapshot, or nil when the file is
// missing or unreadable (legacy daemon version, mid-write race).
func ReadStartupState(dataDir string) *StartupState {
	root, err := os.OpenRoot(dataDir)
	if err != nil {
		return nil
	}
	defer root.Close()
	// Root readers share delete access on Windows so snapshots can be replaced.
	data, err := root.ReadFile(StartupStateFileName)
	if err != nil {
		return nil
	}
	var st StartupState
	if err := json.Unmarshal(data, &st); err != nil {
		return nil
	}
	return &st
}

// publishStartupStateFallback records the endpoint after bind when the
// definitive runtime record cannot be written. Keep the existing snapshot so
// lifecycle readers can still report startup progress and require a daemon-
// authored snapshot before trusting this fallback.
func publishStartupStateFallback(
	dataDir, host string, port int, browserURL string, requireAuth, noSync bool, explicitPort *int, caddyPID int, runtimeErr error,
) {
	st := ReadStartupState(dataDir)
	if st == nil || host == "" || port <= 0 || runtimeErr == nil {
		return
	}
	st.Host = host
	st.BrowserURL = browserURL
	st.Port = port
	st.ExplicitPort = explicitPort
	st.RuntimeError = runtimeErr.Error()
	st.RequireAuth = requireAuth
	st.RequireAuthKnown = true
	st.NoSync = noSync
	st.NoSyncKnown = true
	st.APIVersion = DaemonAPIVersion
	st.DataVersion = db.CurrentDataVersion()
	st.CaddyPID = caddyPID
	st.CaddyCreateTime = ""
	if caddyPID > 0 {
		if caddyCreateTime, ok := ProcessCreateTimeMillis(caddyPID); ok {
			st.CaddyCreateTime = strconv.FormatInt(caddyCreateTime, 10)
		}
	}
	if createTime, ok := ProcessCreateTimeMillis(st.PID); ok {
		st.CreateTime = strconv.FormatInt(createTime, 10)
	}
	st.UpdatedAt = time.Now()
	data, err := json.Marshal(st)
	if err != nil {
		return
	}
	_ = writeStartupState(dataDir, data)
}

func RemoveStartupState(dataDir string) {
	_ = os.Remove(StartupStatePath(dataDir))
}
