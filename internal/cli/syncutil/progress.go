package syncutil

import (
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/cli"
	"go.kenn.io/agentsview/internal/cli/runtimestate"
	"go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
)

func PrintSummary(stats sync.SyncStats, t time.Time) {
	summary := fmt.Sprintf("Sync complete: %d sessions synced", stats.Synced)
	if stats.RebuildRefused != "" {
		summary = fmt.Sprintf("Full rebuild refused; ran an incremental sync instead: %d sessions synced", stats.Synced)
	} else if len(stats.S3ListingErrors) > 0 {
		summary = fmt.Sprintf("Sync incomplete: %d sessions synced", stats.Synced)
	} else if stats.ChangesOnly {
		summary = "Sync complete: applied the changes the daemon's file watchers collected"
	}
	if cli.IsTerminalWriter(os.Stdout) {
		summary = "\n" + summary
	}
	if stats.OrphanedCopied > 0 {
		summary += fmt.Sprintf(
			", %d archived sessions preserved",
			stats.OrphanedCopied,
		)
	}
	if stats.Failed > 0 {
		summary += fmt.Sprintf(", %d failed", stats.Failed)
	}
	summary += fmt.Sprintf(
		" in %s\n", time.Since(t).Round(time.Millisecond),
	)
	summary += FormatAnomalySummary(stats.Anomalies)
	fmt.Print(summary)
	for _, w := range stats.Warnings {
		fmt.Fprintf(os.Stderr, "warning: %s\n", w)
	}
}

type ResyncProgressPrinter struct {
	w         io.Writer
	now       func() time.Time
	Terminal  bool
	label     string
	started   time.Time
	inPlace   bool
	finished  bool
	lastPrint time.Time
}

func NewResyncProgressPrinter(
	w io.Writer, now func() time.Time,
) *ResyncProgressPrinter {
	return &ResyncProgressPrinter{
		w: w, now: now, Terminal: cli.IsTerminalWriter(w),
	}
}

func (p *ResyncProgressPrinter) Print(progress sync.Progress) {
	if p.finished {
		return
	}
	if progress.Phase == sync.PhaseDone {
		p.printFinalInPlaceProgress(progress)
		p.finishCurrent()
		return
	}
	label := runtimestate.ResyncProgressLabel(progress)
	if label == "" {
		return
	}

	if progress.Phase == sync.PhaseFinalizing && progress.SessionsTotal > 0 {
		if p.label != label {
			p.finishCurrent()
			p.label = label
			p.started = p.now()
		}
		p.inPlace = p.Terminal
		if p.Terminal {
			fmt.Fprintf(p.w, "\r  %s\x1b[K", runtimestate.FormatSyncProgress(progress))
		} else if p.lastPrint.IsZero() || p.now().Sub(p.lastPrint) >= 5*time.Second ||
			progress.SessionsDone == progress.SessionsTotal {
			fmt.Fprintf(p.w, "  %s\n", runtimestate.FormatSyncProgress(progress))
			p.lastPrint = p.now()
		}
		return
	}

	if progress.Phase == sync.PhaseSyncing && progress.SessionsTotal > 0 {
		if p.label != progress.Detail {
			p.finishCurrent()
			p.label = progress.Detail
			p.started = p.now()
			if !p.Terminal {
				fmt.Fprintf(
					p.w, "  %s...\n",
					strings.TrimSuffix(runtimestate.ResyncProgressDisplayLabel(progress), "."),
				)
			}
		}
		p.inPlace = p.Terminal
		if p.Terminal {
			fmt.Fprintf(p.w, "\r  %s\x1b[K", runtimestate.FormatSyncProgress(progress))
		}
		return
	}

	if p.label == label {
		return
	}
	p.finishCurrent()
	p.label = label
	p.started = p.now()
	p.inPlace = false
	fmt.Fprintf(
		p.w, "  %s...\n",
		strings.TrimSuffix(runtimestate.ResyncProgressDisplayLabel(progress), "."),
	)
}

func (p *ResyncProgressPrinter) printFinalInPlaceProgress(progress sync.Progress) {
	if !p.inPlace || p.label == "" || progress.SessionsTotal == 0 {
		return
	}
	if progress.Detail == "" {
		progress.Detail = p.label
	}
	fmt.Fprintf(p.w, "\r  %s\x1b[K", runtimestate.FormatSyncProgress(progress))
}

func (p *ResyncProgressPrinter) Finish() {
	p.finished = true
	p.finishCurrent()
}

// Fail ends the output for a resync that failed, so its last phase does not
// read as completed.
func (p *ResyncProgressPrinter) Fail() {
	p.finished = true
	p.endCurrent("stopped after")
}

func (p *ResyncProgressPrinter) finishCurrent() {
	p.endCurrent("completed in")
}

func (p *ResyncProgressPrinter) endCurrent(outcome string) {
	if p.label == "" {
		return
	}
	if p.inPlace {
		fmt.Fprint(p.w, "\n")
	}
	elapsed := p.now().Sub(p.started).Round(time.Millisecond)
	fmt.Fprintf(p.w, "  %s %s %s\n", p.label, outcome, elapsed)
	p.label = ""
	p.started = time.Time{}
	p.inPlace = false
	p.lastPrint = time.Time{}
}

// FormatAnomalySummary renders the parser/sanitizer anomaly section of a
// sync summary. It returns an empty string on a clean run so the section
// is omitted entirely; otherwise it returns a concise, indented block
// listing per-agent parser malformed lines and the central-validation fix
// counts observed during the run.
func FormatAnomalySummary(a sessionwrite.AnomalyStats) string {
	if a.IsZero() {
		return ""
	}
	var b strings.Builder
	b.WriteString("Parser anomalies (this run):\n")
	if a.UnsupportedSourceLayoutsTotal > 0 {
		fmt.Fprintf(&b, "  unsupported source layouts: %d total\n", a.UnsupportedSourceLayoutsTotal)
		for _, agent := range slices.Sorted(maps.Keys(a.UnsupportedSourceLayoutsByAgent)) {
			fmt.Fprintf(&b, "    %s: %d\n", agent, a.UnsupportedSourceLayoutsByAgent[agent])
		}
	}
	if a.MalformedLinesTotal > 0 {
		fmt.Fprintf(&b,
			"  malformed lines: %d total\n", a.MalformedLinesTotal,
		)
		for _, agent := range slices.Sorted(
			maps.Keys(a.MalformedLinesByAgent),
		) {
			fmt.Fprintf(&b,
				"    %s: %d\n", agent, a.MalformedLinesByAgent[agent],
			)
		}
	}
	if a.UnknownSchemaSessionsTotal > 0 {
		fmt.Fprintf(&b,
			"  unrecognized schema sessions: %d total\n",
			a.UnknownSchemaSessionsTotal,
		)
		for _, agent := range slices.Sorted(
			maps.Keys(a.UnknownSchemaSessionsByAgent),
		) {
			fmt.Fprintf(&b,
				"    %s: %d\n", agent, a.UnknownSchemaSessionsByAgent[agent],
			)
		}
	}
	if a.GenMetadataWithoutUsageTotal > 0 {
		fmt.Fprintf(&b,
			"  gen_metadata without usage: %d total\n",
			a.GenMetadataWithoutUsageTotal,
		)
		for _, agent := range slices.Sorted(
			maps.Keys(a.GenMetadataWithoutUsageByAgent),
		) {
			fmt.Fprintf(&b,
				"    %s: %d\n", agent, a.GenMetadataWithoutUsageByAgent[agent],
			)
		}
	}
	if !a.Sanitize.IsZero() {
		fmt.Fprintf(&b,
			"  sanitized fields: %d total\n", a.Sanitize.Total(),
		)
		for _, line := range sanitizeBreakdownLines(a.Sanitize) {
			b.WriteString("    " + line + "\n")
		}
	}
	return b.String()
}

// sanitizeBreakdownLines returns the non-zero per-category sanitize counts
// as "label: n" lines in a fixed, deterministic order.
func sanitizeBreakdownLines(s sessionwrite.SanitizeStats) []string {
	cats := []struct {
		label string
		count int
	}{
		{"control chars stripped", s.ControlCharsStripped},
		{"model clamped", s.ModelClamped},
		{"tokens clamped", s.TokensClamped},
		{"role coerced", s.RoleCoerced},
		{"timestamps blanked", s.TimestampsBlanked},
	}
	var out []string
	for _, c := range cats {
		if c.count > 0 {
			out = append(out, fmt.Sprintf("%s: %d", c.label, c.count))
		}
	}
	return out
}

func WriteProgress(w io.Writer, terminal bool, p sync.Progress) bool {
	if !terminal {
		return false
	}
	if detail := runtimestate.FormatSyncProgress(p); detail != "" {
		fmt.Fprintf(w, "\r  %s\x1b[K", detail)
		return true
	}
	return false
}

func NewProgressPrinter(w io.Writer) sync.ProgressFunc {
	terminal := cli.IsTerminalWriter(w)
	return func(p sync.Progress) {
		WriteProgress(w, terminal, p)
	}
}
