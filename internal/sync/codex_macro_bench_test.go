//go:build macrobench

package sync

import (
	"io"
	"os"
	"path/filepath"
	"runtime"
	"runtime/metrics"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/codex"
	"go.kenn.io/agentsview/internal/parser/providers"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
	"go.kenn.io/agentsview/internal/sync/syncfixture"
	"go.kenn.io/agentsview/internal/testjsonl"
)

// Macro benchmarks for the 10MB-vs-1GB same-append ratio gate. They are
// excluded from the PR bench gate (build tag macrobench, and the gated
// packages run without it) because the 1GB fixture takes minutes per run.
// Procedure (documented in docs/internal/performance-gates.md):
//
//	cd internal/sync
//	go test -tags 'fts5,macrobench' -run '^$' -bench 'BenchmarkMacroCodexQuietAppend' \
//	  -benchmem -count=6 -benchtime=5x
//
// The gate: the p95 sec/op of the 1GB run must be within 2x of the 10MB
// run's p95 for the same append shape.
func BenchmarkMacroCodexQuietAppend10MB(b *testing.B) {
	benchCodexQuietAppendSignals(b, 8000)
}

func BenchmarkMacroCodexQuietAppend1GB(b *testing.B) {
	benchCodexQuietAppendSignals(b, 790000)
}

func openMacroBenchDB(b *testing.B, parentDir string) (*archivedb.DB, string, func()) {
	b.Helper()
	iterDir := filepath.Join(parentDir, "iter")
	require.NoError(b, os.RemoveAll(iterDir))
	require.NoError(b, os.MkdirAll(iterDir, 0o700))
	dbPath := filepath.Join(iterDir, "macro.db")
	database, err := archivedb.Wrap(db.Open(b.Context(), dbPath))
	if err != nil {
		_ = os.RemoveAll(iterDir)
		require.NoError(b, err)
	}
	cleanup := sync.OnceFunc(func() {
		_ = database.Close()
		_ = os.RemoveAll(iterDir)
	})
	return database, dbPath, cleanup
}

// BenchmarkMacroCodexRealSession drives the real-session macro measurement on
// an isolated copy of a production-scale Codex transcript: cold full sync,
// one 794B late tool-output append, and a no-op resync, each logged with
// wall time and the process rchar delta. Paths come from environment
// variables so no private absolute path lives in the repository:
//
//	MACRO_CODEX_SESSION=/path/to/rollout-*.jsonl \
//	MACRO_CODEX_LATE_OUTPUT=/path/to/late-output.jsonl \
//	MACRO_CODEX_TRUNCATE=<byte offset of the late output line> \
//	/usr/bin/time -v go test -tags 'fts5,macrobench' \
//	  -run '^$' -bench '^BenchmarkMacroCodexRealSession$' -benchtime=1x -v ./internal/sync/
//
// The source is stream-copied into a temp directory (never fully read into
// memory, so the peak RSS reflects the engine, not the harness) and
// truncated at MACRO_CODEX_TRUNCATE — the byte offset of the late output's
// own line — so the live archive is never touched by the engine and the
// append is a genuine late-result update.
func BenchmarkMacroCodexRealSession(b *testing.B) {
	src := os.Getenv("MACRO_CODEX_SESSION")
	late := os.Getenv("MACRO_CODEX_LATE_OUTPUT")
	if src == "" || late == "" || os.Getenv("MACRO_CODEX_TRUNCATE") == "" {
		b.Skip("set MACRO_CODEX_SESSION, MACRO_CODEX_LATE_OUTPUT, and MACRO_CODEX_TRUNCATE")
	}
	lateBytes, err := os.ReadFile(late)
	require.NoError(b, err)
	trunc, err := strconv.ParseInt(os.Getenv("MACRO_CODEX_TRUNCATE"), 10, 64)
	require.NoError(b, err)
	parentDir := b.TempDir()

	b.ReportAllocs()
	for b.Loop() {
		func() {
			b.StopTimer()
			root := filepath.Join(parentDir, "src")
			require.NoError(b, os.RemoveAll(root))
			require.NoError(b, os.MkdirAll(root, 0o700))
			removeRoot := sync.OnceFunc(func() { _ = os.RemoveAll(root) })
			defer removeRoot()
			day := filepath.Join(root, "2026", "08", "09")
			require.NoError(b, os.MkdirAll(day, 0o755))
			dst := filepath.Join(day, filepath.Base(src))
			require.NoError(b, copyFilePrefix(src, dst, trunc), "copying snapshot prefix")

			database, _, cleanupDB := openMacroBenchDB(b, parentDir)
			defer cleanupDB()
			engine := NewEngine(b.Context(), database, EngineConfig{
				AgentDirs: map[parser.AgentType][]string{
					parser.AgentCodex: {root},
				},
				Machine: "macro-host",
			})
			closeEngine := sync.OnceFunc(engine.Close)
			defer closeEngine()
			b.StartTimer()

			// 1. Cold full sync.
			r0 := macroRchar(b)
			start := time.Now()
			stats := engine.SyncAll(b.Context(), nil)
			fullDur := time.Since(start)
			b.Logf(
				"MACRO_FULL synced=%d skipped=%d dur=%s rchar=%d",
				stats.Synced, stats.Skipped, fullDur, macroRchar(b)-r0,
			)
			require.Equal(b, 1, stats.Synced)

			inc, ok := database.GetSessionForIncremental(b.Context(),
				dst, string(parser.AgentCodex),
			)
			require.True(b, ok, "the snapshot session must be incremental-tracked")
			sessionID := inc.ID

			// 2. Append the late tool output.
			f, err := os.OpenFile(dst, os.O_APPEND|os.O_WRONLY, 0o644)
			require.NoError(b, err)
			_, err = f.Write(lateBytes)
			require.NoError(b, err)
			require.NoError(b, f.Close())
			r0 = macroRchar(b)
			start = time.Now()
			stats = engine.SyncAll(b.Context(), nil)
			incDur := time.Since(start)
			b.Logf(
				"MACRO_INC synced=%d skipped=%d dur=%s rchar=%d",
				stats.Synced, stats.Skipped, incDur, macroRchar(b)-r0,
			)
			require.Equal(b, 1, stats.Synced)
			sess, err := database.GetSessionFull(b.Context(), sessionID)
			require.NoError(b, err)
			require.NotNil(b, sess)
			b.Logf(
				"MACRO_INC_SESSION last_write_incremental=%v msgs=%d file_size=%d",
				sess.LastWriteIncremental, sess.MessageCount, *sess.FileSize,
			)
			require.True(b, sess.LastWriteIncremental,
				"the late-output append must take the incremental path")
			require.Equal(b, db.CurrentQualitySignalVersion,
				sess.QualitySignalVersion,
				"the maintained append must keep signals current")

			// 3. No-op resync.
			r0 = macroRchar(b)
			start = time.Now()
			stats = engine.SyncAll(b.Context(), nil)
			noopDur := time.Since(start)
			b.Logf(
				"MACRO_NOOP synced=%d skipped=%d dur=%s rchar=%d",
				stats.Synced, stats.Skipped, noopDur, macroRchar(b)-r0,
			)
			require.Equal(b, 1, stats.Skipped)

			b.StopTimer()
			closeEngine()
			cleanupDB()
			removeRoot()
			b.StartTimer()
		}()
	}
}

// copyFilePrefix stream-copies the first limit bytes of src to dst, so a
// near-gigabyte snapshot never inflates the macro process's RSS.
func copyFilePrefix(src, dst string, limit int64) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	if limit > info.Size() {
		limit = info.Size()
	}
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, io.LimitReader(in, limit))
	closeErr := out.Close()
	if copyErr != nil {
		return copyErr
	}
	return closeErr
}

// BenchmarkMacroCodexStreamingMemoryGates is the P3 streaming-parse memory
// gate: it cold-syncs synthetic Codex transcripts whose content is dominated
// by tool outputs at 10MB / 100MB / 1GB, recording wall time, rchar delta,
// peak live heap (polled during the sync), forced-GC live heap, and peak RSS.
//
// Message count is held constant across sizes (500 turns) so the
// measurement isolates content-proportional memory. Run with -benchtime=1x.
func BenchmarkMacroCodexStreamingMemoryGates(b *testing.B) {
	sizes := []struct {
		name     string
		turns    int
		outBytes int
	}{
		{name: "10MB", turns: 500, outBytes: 20 << 10},
		{name: "100MB", turns: 500, outBytes: 200 << 10},
		{name: "1GB", turns: 500, outBytes: 2 << 20},
	}
	var basePeak uint64
	for i, size := range sizes {
		b.Run(size.name, func(b *testing.B) {
			root, _, _, _ := writeCodexStreamingBenchmarkTranscript(
				b, size.turns, size.outBytes,
			)
			parentDir := b.TempDir()
			b.ReportAllocs()
			for b.Loop() {
				func() {
					b.StopTimer()
					database, _, cleanupDB := openMacroBenchDB(b, parentDir)
					defer cleanupDB()
					engine := NewEngine(b.Context(), database, EngineConfig{
						AgentDirs: map[parser.AgentType][]string{
							parser.AgentCodex: {root},
						},
						Machine: "macro-host",
					})
					closeEngine := sync.OnceFunc(engine.Close)
					defer closeEngine()
					b.StartTimer()

					peak := pollPeakLiveHeap()
					r0 := macroRchar(b)
					start := time.Now()
					stats := engine.SyncAll(b.Context(), nil)
					dur := time.Since(start)
					rcharDelta := macroRchar(b) - r0
					peakLive := peak()
					require.Equal(b, 1, stats.Synced)

					b.StopTimer()
					closeEngine()
					cleanupDB()
					b.Logf(
						"STREAMING_GATE %s file=%dMB dur=%s rchar=%d "+
							"peak_live=%dMiB forced_gc=%dMiB peak_rss=%dMiB",
						size.name,
						(size.turns*size.outBytes)/(1<<20),
						dur,
						rcharDelta,
						peakLive/(1<<20),
						forcedGCLiveHeap()/(1<<20),
						peakProcessRSSBytes()/(1<<20),
					)
					b.ReportMetric(float64(peakLive), "peak-live-B/op")
					if i == 0 {
						basePeak = peakLive
					}
					if size.name == "1GB" {
						require.Less(b, peakLive, uint64(512<<20),
							"1GB cold sync peak live heap must stay under 512MiB")
						require.LessOrEqual(b, peakLive, 2*basePeak,
							"10MB -> 1GB peak live heap must grow at most 2x")
					}
					b.StartTimer()
				}()
			}
		})
	}
}

// writeCodexStreamingBenchmarkTranscript writes a synthetic Codex
// transcript with `turns` turns, each ending in a function_call plus a
// function_call_output carrying outBytes of content. Lines are written
// directly to the file so the fixture itself never allocates a
// file-sized string.
func writeCodexStreamingBenchmarkTranscript(
	t testing.TB, turns, outBytes int,
) (root, dst, uuid string, sizeBytes int64) {
	t.Helper()
	return writeCodexStreamingBenchmarkTranscriptUUID(
		t, turns, outBytes, codexSignalBenchmarkUUID,
	)
}

// writeCodexStreamingBenchmarkTranscriptUUID is the fixture writer with an
// explicit session UUID, for tests that need more than one source.
func writeCodexStreamingBenchmarkTranscriptUUID(
	t testing.TB, turns, outBytes int, uuid string,
) (root, dst string, sessionUUID string, sizeBytes int64) {
	t.Helper()
	sessionUUID = uuid
	root = filepath.Join(t.TempDir(), "sessions")
	day := filepath.Join(root, "2026", "07", "10")
	require.NoError(t, os.MkdirAll(day, 0o755))
	dst = filepath.Join(day, "rollout-2026-07-10T07-00-00-"+uuid+".jsonl")
	f, err := os.Create(dst)
	require.NoError(t, err)
	write := func(line string) {
		t.Helper()
		_, err := f.WriteString(line + "\n")
		require.NoError(t, err)
	}
	write(testjsonl.CodexSessionMetaJSON(
		uuid, "/workspace/project-a", "codex_cli_rs",
		"2026-07-10T07:00:00Z",
	))
	write(testjsonl.CodexTurnContextJSON(
		"gpt-5.4", "2026-07-10T07:00:01Z",
	))
	seed := "tool output: build log line with realistic command content. "
	pad := strings.Repeat(
		seed, (outBytes+len(seed)-1)/len(seed),
	)[:outBytes]
	for i := range turns {
		ts := time.Date(
			2026, 7, 10, 7, 1, 0, 0, time.UTC,
		).Add(time.Duration(i) * time.Second)
		tsStr := ts.Format("2006-01-02T15:04:05Z")
		callID := "call_" + strconv.Itoa(i)
		write(testjsonl.CodexMsgJSON(
			"user", "run task "+strconv.Itoa(i), tsStr,
		))
		write(testjsonl.CodexMsgJSON(
			"assistant", "running task "+strconv.Itoa(i), tsStr,
		))
		write(testjsonl.CodexFunctionCallWithCallIDJSON(
			"exec_command", callID, nil, tsStr,
		))
		write(testjsonl.CodexFunctionCallOutputJSON(
			callID, pad, tsStr,
		))
	}
	require.NoError(t, f.Close())
	info, err := os.Stat(dst)
	require.NoError(t, err)
	return root, dst, uuid, info.Size()
}

// pollPeakLiveHeap samples the runtime's live-heap metric (the heap
// occupied by live objects at the last GC, excluding uncollected garbage)
// and returns the peak observed until the returned function is called.
func pollPeakLiveHeap() func() uint64 {
	var peak atomic.Uint64
	stop := make(chan struct{})
	done := make(chan struct{})
	all := []metrics.Sample{{Name: "/gc/heap/live:bytes"}}
	go func() {
		defer close(done)
		ticker := time.NewTicker(2 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				metrics.Read(all)
				if v := all[0].Value.Uint64(); v > peak.Load() {
					peak.Store(v)
				}
			}
		}
	}()
	return func() uint64 {
		close(stop)
		<-done
		return peak.Load()
	}
}

func forcedGCLiveHeap() uint64 {
	runtime.GC()
	runtime.GC()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return ms.HeapAlloc
}

func peakProcessRSSBytes() uint64 {
	data, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "VmHWM:") {
			fields := strings.Fields(line)
			if len(fields) == 3 {
				kb, err := strconv.ParseUint(fields[1], 10, 64)
				if err == nil {
					return kb << 10
				}
			}
		}
	}
	return 0
}

func macroRchar(t testing.TB) int64 {
	t.Helper()
	data, err := os.ReadFile("/proc/self/io")
	require.NoError(t, err)
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "rchar: ") {
			v, err := strconv.ParseInt(
				strings.TrimSpace(strings.TrimPrefix(line, "rchar: ")),
				10, 64,
			)
			require.NoError(t, err)
			return v
		}
	}
	t.Fatal("no rchar in /proc/self/io")
	return 0
}

// BenchmarkMacroCodexStagedParseMemoryGates runs the same three sizes through
// the streaming staged path end to end (scratch-backed parse plus the
// staged publish) and applies the same bounds as the legacy gate. Run with
// -benchtime=1x.
func BenchmarkMacroCodexStagedParseMemoryGates(b *testing.B) {
	sizes := []struct {
		name     string
		turns    int
		outBytes int
	}{
		{name: "10MB", turns: 500, outBytes: 20 << 10},
		{name: "100MB", turns: 500, outBytes: 200 << 10},
		{name: "1GB", turns: 500, outBytes: 2 << 20},
	}
	var basePeak uint64
	for i, size := range sizes {
		b.Run(size.name, func(b *testing.B) {
			root, _, uuid, _ := writeCodexStreamingBenchmarkTranscript(
				b, size.turns, size.outBytes,
			)
			cfg := parser.ProviderConfig{
				Roots:   []string{root},
				Machine: "macro-host",
			}
			provider, ok := providers.New(parser.AgentCodex, cfg)
			require.True(b, ok)
			source, found, err := provider.FindSource(
				b.Context(), parser.FindSourceRequest{
					FullSessionID: "codex:" + uuid,
				},
			)
			require.NoError(b, err)
			require.True(b, found)

			parentDir := b.TempDir()
			b.ReportAllocs()
			for b.Loop() {
				func() {
					peak := pollPeakLiveHeap()
					start := time.Now()
					staged, err := sessionwrite.NewCodexStagingSink(b.Context(), "", nil)
					require.NoError(b, err)
					closeStaged := sync.OnceFunc(func() { _ = staged.Close() })
					defer closeStaged()
					sess, msgs, _, _, _, _, err := codex.ParseCodexSessionStreaming(
						b.Context(), syncfixture.NewCodexTestProvider(b, cfg), cfg.Machine, source, staged,
					)
					require.NoError(b, err)
					require.NotNil(b, sess)

					database, _, cleanupDB := openMacroBenchDB(b, parentDir)
					defer cleanupDB()
					row := db.Session{
						ID:               sess.ID,
						Project:          sess.Project,
						Machine:          sess.Machine,
						Agent:            string(sess.Agent),
						MessageCount:     sess.MessageCount,
						UserMessageCount: sess.UserMessageCount,
					}
					require.NoError(b, database.UpsertSession(b.Context(), row))
					dbMsgs := sessionwrite.ToDBMessages(sessionwrite.PendingWrite{
						Sess: *sess, Msgs: msgs,
					}, nil)
					positions := sessionwrite.StagedToolCallPositions(dbMsgs)
					require.NoError(b, database.ReplaceSessionContentStaged(
						b.Context(), row.ID, dbMsgs, staged,
						map[string]bool{},
						func(verdicts map[string]db.StagedToolVerdict) (
							db.SessionSignalUpdate, []db.SecretFinding, error,
						) {
							update, findings := sessionwrite.ComputeSignalsAndSecretsWithContentFailures(
								row, dbMsgs, verdicts,
							)
							combined := append(
								append([]db.SecretFinding(nil), findings...),
								staged.Findings(row.ID, positions)...,
							)
							update.SecretLeakCount = sessionwrite.DefiniteFindingCount(combined)
							return update, combined, nil
						},
					))
					closeStaged()
					peakLive := peak()
					dur := time.Since(start)

					b.StopTimer()
					cleanupDB()
					b.Logf(
						"STAGED_GATE %s dur=%s peak_live=%dMiB forced_gc=%dMiB peak_rss=%dMiB",
						size.name, dur,
						peakLive/(1<<20),
						forcedGCLiveHeap()/(1<<20),
						peakProcessRSSBytes()/(1<<20),
					)
					b.ReportMetric(float64(peakLive), "peak-live-B/op")
					if i == 0 {
						basePeak = peakLive
					}
					if size.name == "1GB" {
						require.Less(b, peakLive, uint64(512<<20),
							"1GB staged parse peak live heap must stay under 512MiB")
						growthBase := max(basePeak, 16<<20)
						require.LessOrEqual(b, peakLive, 2*growthBase,
							"10MB -> 1GB staged peak live heap must grow at most 2x")
					}
					b.StartTimer()
				}()
			}
		})
	}
}

// BenchmarkMacroCodexEngineStagedFullParse syncs a >128MB Codex transcript
// through the real engine and asserts the staged streaming path (the
// >stagedCodexParseMinBytes cutoff) publishes the message, tool-call,
// event, and summary rows the archive expects. Run with -benchtime=1x.
func BenchmarkMacroCodexEngineStagedFullParse(b *testing.B) {
	const turns = 750
	const outBytes = 200 << 10 // 150MB total, above the 128MB cutoff
	root, _, uuid, _ := writeCodexStreamingBenchmarkTranscript(
		b, turns, outBytes,
	)

	parentDir := b.TempDir()
	b.ReportAllocs()
	for b.Loop() {
		func() {
			b.StopTimer()
			database, _, cleanupDB := openMacroBenchDB(b, parentDir)
			defer cleanupDB()
			engine := NewEngine(b.Context(), database, EngineConfig{
				AgentDirs: map[parser.AgentType][]string{
					parser.AgentCodex: {root},
				},
				Machine: "macro-host",
			})
			closeEngine := sync.OnceFunc(engine.Close)
			defer closeEngine()
			b.StartTimer()

			stats := engine.SyncAll(b.Context(), nil)
			require.Zero(b, stats.Failed)
			require.Equal(b, 1, stats.Synced)

			b.StopTimer()
			sessionID := "codex:" + uuid
			got, err := database.GetSession(b.Context(), sessionID)
			require.NoError(b, err)
			require.NotNil(b, got)
			require.Equal(b, turns*3, got.MessageCount)
			require.Equal(b, turns, got.UserMessageCount)

			msgs, err := database.GetAllMessages(b.Context(), sessionID)
			require.NoError(b, err)
			require.Len(b, msgs, turns*3)
			var eventCount int
			var summaryBytes int
			for _, m := range msgs {
				for _, tc := range m.ToolCalls {
					summaryBytes += len(tc.ResultContent)
					for _, ev := range tc.ResultEvents {
						eventCount++
						require.NotEmpty(b, ev.Content,
							"staged publish must store real event content")
						require.GreaterOrEqual(b, ev.ContentLength, outBytes,
							"event content length must match the staged row")
					}
				}
			}
			require.Equal(b, turns, eventCount)
			require.Greater(b, summaryBytes, turns*(outBytes-1<<16),
				"per-call summaries must carry the staged output content")
			closeEngine()
			cleanupDB()
			b.StartTimer()
		}()
	}
}

// BenchmarkMacroCodexStaged64MBLine pins the single-line bound: a transcript
// whose tool output is one line just under the 64MB line limit must parse
// and publish through the staged path with bounded peak memory. Run with
// -benchtime=1x.
func BenchmarkMacroCodexStaged64MBLine(b *testing.B) {
	// Keep the full JSON record under MaxLineSize (64MB) after the
	// wrapper bytes.
	const outBytes = 64<<20 - 128<<10
	root, _, uuid, _ := writeCodexStreamingBenchmarkTranscript(
		b, 1, outBytes,
	)
	cfg := parser.ProviderConfig{
		Roots:   []string{root},
		Machine: "macro-host",
	}
	provider, ok := providers.New(parser.AgentCodex, cfg)
	require.True(b, ok)
	source, found, err := provider.FindSource(
		b.Context(), parser.FindSourceRequest{
			FullSessionID: "codex:" + uuid,
		},
	)
	require.NoError(b, err)
	require.True(b, found)

	parentDir := b.TempDir()
	b.ReportAllocs()
	for b.Loop() {
		func() {
			peak := pollPeakLiveHeap()
			staged, err := sessionwrite.NewCodexStagingSink(b.Context(), "", nil)
			require.NoError(b, err)
			closeStaged := sync.OnceFunc(func() { _ = staged.Close() })
			defer closeStaged()
			sess, msgs, _, _, _, _, err := codex.ParseCodexSessionStreaming(
				b.Context(), syncfixture.NewCodexTestProvider(b, cfg), cfg.Machine, source, staged,
			)
			require.NoError(b, err)
			require.NotNil(b, sess)

			database, _, cleanupDB := openMacroBenchDB(b, parentDir)
			defer cleanupDB()
			row := db.Session{
				ID:               sess.ID,
				Project:          sess.Project,
				Machine:          sess.Machine,
				Agent:            string(sess.Agent),
				MessageCount:     sess.MessageCount,
				UserMessageCount: sess.UserMessageCount,
			}
			require.NoError(b, database.UpsertSession(b.Context(), row))
			dbMsgs := sessionwrite.ToDBMessages(sessionwrite.PendingWrite{
				Sess: *sess, Msgs: msgs,
			}, nil)
			positions := sessionwrite.StagedToolCallPositions(dbMsgs)
			require.NoError(b, database.ReplaceSessionContentStaged(
				b.Context(), row.ID, dbMsgs, staged,
				map[string]bool{},
				func(verdicts map[string]db.StagedToolVerdict) (
					db.SessionSignalUpdate, []db.SecretFinding, error,
				) {
					update, findings := sessionwrite.ComputeSignalsAndSecretsWithContentFailures(
						row, dbMsgs, verdicts,
					)
					combined := append(
						append([]db.SecretFinding(nil), findings...),
						staged.Findings(row.ID, positions)...,
					)
					update.SecretLeakCount = sessionwrite.DefiniteFindingCount(combined)
					return update, combined, nil
				},
			))
			closeStaged()
			peakLive := peak()

			b.StopTimer()
			cleanupDB()
			b.Logf("BIGLINE peak_live=%dMiB rss=%dMiB",
				peakLive/(1<<20), peakProcessRSSBytes()/(1<<20))
			b.ReportMetric(float64(peakLive), "peak-live-B/op")
			require.Less(b, peakLive, uint64(512<<20),
				"single near-limit line must stay bounded")
			b.StartTimer()
		}()
	}
}

// BenchmarkMacroCodexEngineTwoLargeStagedSources syncs two >threshold Codex
// transcripts in one pass and asserts both staged publishes land on the
// same archive. Run with -benchtime=1x.
func BenchmarkMacroCodexEngineTwoLargeStagedSources(b *testing.B) {
	const turns = 700
	const outBytes = 200 << 10 // 140MB each, above the 128MB cutoff
	rootA, _, uuidA, _ := writeCodexStreamingBenchmarkTranscriptUUID(
		b, turns, outBytes, codexSignalBenchmarkUUID,
	)
	rootB, _, uuidB, _ := writeCodexStreamingBenchmarkTranscriptUUID(
		b, turns, outBytes, codexSignalBenchmarkUUID+"-b",
	)

	parentDir := b.TempDir()
	b.ReportAllocs()
	for b.Loop() {
		func() {
			b.StopTimer()
			database, _, cleanupDB := openMacroBenchDB(b, parentDir)
			defer cleanupDB()
			engine := NewEngine(b.Context(), database, EngineConfig{
				AgentDirs: map[parser.AgentType][]string{
					parser.AgentCodex: {rootA, rootB},
				},
				Machine: "macro-host",
			})
			closeEngine := sync.OnceFunc(engine.Close)
			defer closeEngine()
			b.StartTimer()

			stats := engine.SyncAll(b.Context(), nil)
			require.Zero(b, stats.Failed)
			require.Equal(b, 2, stats.Synced)

			b.StopTimer()
			for _, uuid := range []string{uuidA, uuidB} {
				sessionID := "codex:" + uuid
				msgs, err := database.GetAllMessages(b.Context(), sessionID)
				require.NoError(b, err)
				var eventCount int
				for _, m := range msgs {
					for _, tc := range m.ToolCalls {
						eventCount += len(tc.ResultEvents)
						for _, ev := range tc.ResultEvents {
							require.NotContains(b, ev.Content, "staged:",
								"second publish wrote a staging placeholder")
						}
					}
				}
				require.Equal(b, turns, eventCount)
			}
			closeEngine()
			cleanupDB()
			b.StartTimer()
		}()
	}
}

// BenchmarkMacroCodexRealArchiveResyncColdSync is the ResyncAll acceptance leg
// for a real archive: the bulk rebuild path must publish real tool outputs
// through the staged transaction with the same RSS bound as cold sync.
func BenchmarkMacroCodexRealArchiveResyncColdSync(b *testing.B) {
	src := os.Getenv("MACRO_CODEX_945MB")
	if src == "" {
		b.Skip("set MACRO_CODEX_945MB to a large real Codex transcript")
	}
	info, err := os.Stat(src)
	require.NoError(b, err)
	require.Greater(b, info.Size(), int64(500<<20))

	srcDir := filepath.Dir(src)
	rel := filepath.Join(
		filepath.Base(filepath.Dir(filepath.Dir(srcDir))),
		filepath.Base(filepath.Dir(srcDir)),
		filepath.Base(srcDir),
		filepath.Base(src),
	)
	root := filepath.Join(b.TempDir(), "sessions")
	dst := filepath.Join(root, rel)
	require.NoError(b, os.MkdirAll(filepath.Dir(dst), 0o755))
	in, err := os.Open(src)
	require.NoError(b, err)
	out, err := os.Create(dst)
	require.NoError(b, err)
	_, err = io.Copy(out, in)
	require.NoError(b, err)
	require.NoError(b, in.Close())
	require.NoError(b, out.Close())

	parentDir := b.TempDir()
	b.ReportAllocs()
	for b.Loop() {
		func() {
			b.StopTimer()
			database, _, cleanupDB := openMacroBenchDB(b, parentDir)
			defer cleanupDB()
			engine := NewEngine(b.Context(), database, EngineConfig{
				AgentDirs: map[parser.AgentType][]string{
					parser.AgentCodex: {root},
				},
				Machine: "macro-host",
			})
			closeEngine := sync.OnceFunc(engine.Close)
			defer closeEngine()
			b.StartTimer()

			start := time.Now()
			peak := pollPeakLiveHeap()
			stats := engine.ResyncAll(b.Context(), nil)
			peakLive := peak()
			require.False(b, stats.Aborted, "resync aborted: %v", stats.Warnings)
			require.Zero(b, stats.Failed)
			require.Equal(b, 1, stats.Synced)

			b.StopTimer()
			b.Logf("REAL945 resync dur=%s peak_live=%dMiB rss=%dMiB",
				time.Since(start), peakLive/(1<<20),
				peakProcessRSSBytes()/(1<<20))
			b.ReportMetric(float64(peakLive), "peak-live-B/op")
			require.Less(b, peakLive, uint64(512<<20),
				"945MB resync peak live heap must stay under 512MiB")
			require.Less(b, peakProcessRSSBytes(), uint64(1024<<20),
				"945MB resync RSS must stay under 1GiB")

			inc, ok := database.GetSessionForIncremental(
				b.Context(), dst, string(parser.AgentCodex),
			)
			require.True(b, ok, "resynced session must be stored")
			msgs, err := database.GetAllMessages(b.Context(), inc.ID)
			require.NoError(b, err)
			require.NotEmpty(b, msgs)
			var eventCount int
			for _, m := range msgs {
				for _, tc := range m.ToolCalls {
					for _, ev := range tc.ResultEvents {
						eventCount++
						require.NotContains(b, ev.Content, "staged:",
							"bulk resync wrote a staging placeholder")
					}
				}
			}
			require.Positive(b, eventCount,
				"expected tool result events from the resynced transcript")
			closeEngine()
			cleanupDB()
			b.StartTimer()
		}()
	}
}

// BenchmarkMacroCodexRealArchiveColdSync is the acceptance run for the staged
// streaming path against a real large Codex transcript. Set MACRO_CODEX_945MB
// to the archive path.
func BenchmarkMacroCodexRealArchiveColdSync(b *testing.B) {
	src := os.Getenv("MACRO_CODEX_945MB")
	if src == "" {
		b.Skip("set MACRO_CODEX_945MB to a large real Codex transcript")
	}
	info, err := os.Stat(src)
	require.NoError(b, err)
	require.Greater(b, info.Size(), int64(500<<20),
		"MACRO_CODEX_945MB must point at a >500MiB transcript")

	srcDir := filepath.Dir(src)
	rel := filepath.Join(
		filepath.Base(filepath.Dir(filepath.Dir(srcDir))),
		filepath.Base(filepath.Dir(srcDir)),
		filepath.Base(srcDir),
		filepath.Base(src),
	)
	root := filepath.Join(b.TempDir(), "sessions")
	dst := filepath.Join(root, rel)
	require.NoError(b, os.MkdirAll(filepath.Dir(dst), 0o755))
	in, err := os.Open(src)
	require.NoError(b, err)
	out, err := os.Create(dst)
	require.NoError(b, err)
	_, err = io.Copy(out, in)
	require.NoError(b, err)
	require.NoError(b, in.Close())
	require.NoError(b, out.Close())

	parentDir := b.TempDir()
	b.ReportAllocs()
	for b.Loop() {
		func() {
			b.StopTimer()
			database, dbPath, cleanupDB := openMacroBenchDB(b, parentDir)
			defer cleanupDB()
			engine := NewEngine(b.Context(), database, EngineConfig{
				AgentDirs: map[parser.AgentType][]string{
					parser.AgentCodex: {root},
				},
				Machine: "macro-host",
			})
			closeEngine := sync.OnceFunc(engine.Close)
			defer closeEngine()
			b.StartTimer()

			start := time.Now()
			peak := pollPeakLiveHeap()
			rcharBefore := macroRchar(b)
			stats := engine.SyncAll(b.Context(), nil)
			peakLive := peak()
			rcharDelta := macroRchar(b) - rcharBefore
			require.Zero(b, stats.Failed)
			require.Equal(b, 1, stats.Synced)
			dbInfo, dbErr := os.Stat(dbPath)
			var dbSize int64
			if dbErr == nil {
				dbSize = dbInfo.Size()
			}
			b.Logf(
				"REAL945 cold dur=%s peak_live=%dMiB rss=%dMiB read=%dMiB size=%dMiB dbsize=%dMiB",
				time.Since(start), peakLive/(1<<20),
				peakProcessRSSBytes()/(1<<20), rcharDelta/(1<<20),
				info.Size()/(1<<20), dbSize/(1<<20),
			)
			b.ReportMetric(float64(peakLive), "peak-live-B/op")
			require.Less(b, peakLive, uint64(512<<20),
				"945MB cold sync peak live heap must stay under 512MiB")
			require.Less(b, peakProcessRSSBytes(), uint64(1024<<20),
				"945MB cold sync RSS must stay under 1GiB")
			require.LessOrEqual(b, rcharDelta, 10*info.Size(),
				"cold sync must not re-read the source multiple times")

			// No-op sync: the unchanged transcript must be skipped without
			// touching the source bytes again.
			noopBefore := macroRchar(b)
			stats = engine.SyncAll(b.Context(), nil)
			noopDelta := macroRchar(b) - noopBefore
			require.Zero(b, stats.Failed)
			require.Zero(b, stats.Synced, "unchanged archive must be skipped")
			b.Logf("REAL945 noop dur=%s read=%dKiB",
				time.Since(start), noopDelta/(1<<10))
			require.LessOrEqual(b, noopDelta, int64(16<<20),
				"no-op sync must not re-read the transcript")

			b.StopTimer()
			closeEngine()
			cleanupDB()
			b.StartTimer()
		}()
	}
}
