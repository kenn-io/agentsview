package runtimestate

import (
	"context"
	"fmt"
	"io"
	"os"
	"time"

	"go.kenn.io/agentsview/internal/cli"
	"go.kenn.io/agentsview/internal/sync"
)

const daemonLaunchProgressHeartbeat = 5 * time.Second

type DaemonLaunchProgressWriter struct {
	W                  io.Writer
	phase              string
	detail             string
	lastPrintedAt      time.Duration
	printedAnyProgress bool
}

func (p *DaemonLaunchProgressWriter) Launch(pid int, logPath string) {
	fmt.Fprintf(p.W, "Starting agentsview (pid %d)...\n", pid)
	if logPath != "" {
		fmt.Fprintf(p.W, "  log: %s\n", logPath)
	}
}

func (p *DaemonLaunchProgressWriter) Progress(
	st *StartupState, elapsed time.Duration,
) {
	if st == nil || st.Phase == "" {
		return
	}
	changed := !p.printedAnyProgress || st.Phase != p.phase || st.Detail != p.detail
	if !changed && elapsed-p.lastPrintedAt < daemonLaunchProgressHeartbeat {
		return
	}
	line := st.Phase
	if st.Detail != "" {
		line += ": " + st.Detail
	}
	fmt.Fprintf(p.W, "  %s (%s)\n", line, elapsed.Round(time.Second))
	p.phase = st.Phase
	p.detail = st.Detail
	p.lastPrintedAt = elapsed
	p.printedAnyProgress = true
}

func ResyncProgressLabel(p sync.Progress) string {
	return p.Detail
}

func ResyncProgressDisplayLabel(p sync.Progress) string {
	if p.Detail == "" {
		return ""
	}
	if p.Hint == "" {
		return p.Detail
	}
	return p.Detail + " - " + p.Hint
}

// StartupProgressDetail renders a one-line sync progress snapshot for
// the startup state file: the counted progress line when available,
// otherwise the bare resync step label.
func StartupProgressDetail(p sync.Progress) string {
	if detail := FormatSyncProgress(p); detail != "" {
		return detail
	}
	return ResyncProgressDisplayLabel(p)
}

func FormatSyncProgress(p sync.Progress) string {
	if p.Detail != "" {
		detail := p.Detail
		if p.BytesDone > 0 || p.BytesTotal > 0 {
			detail = fmt.Sprintf("%s: %s", detail, formatByteProgress(p))
		}
		if p.SessionsTotal > 0 {
			if p.Phase == sync.PhaseFinalizing {
				detail = fmt.Sprintf("%s: %d/%d sessions checked (%.0f%%)",
					detail, p.SessionsDone, p.SessionsTotal, p.Percent())
			} else {
				detail = fmt.Sprintf(
					"%s: %d/%d sessions (%.0f%%) · %d messages",
					detail, p.SessionsDone, p.SessionsTotal,
					p.Percent(), p.MessagesIndexed,
				)
			}
		}
		if p.Hint != "" {
			detail += " - " + p.Hint
		}
		return detail
	}
	if p.SessionsTotal > 0 {
		return fmt.Sprintf(
			"%d/%d sessions (%.0f%%) · %d messages",
			p.SessionsDone, p.SessionsTotal,
			p.Percent(), p.MessagesIndexed,
		)
	}
	return ""
}

func formatByteProgress(p sync.Progress) string {
	if p.BytesTotal > 0 {
		return fmt.Sprintf(
			"%s/%s (%.0f%%)",
			cli.FormatBytes(p.BytesDone), cli.FormatBytes(p.BytesTotal),
			float64(p.BytesDone)/float64(p.BytesTotal)*100,
		)
	}
	return cli.FormatBytes(p.BytesDone)
}

type DaemonProgressContextKey struct{}

func DaemonProgressWriter(ctx context.Context) io.Writer {
	if w, ok := ctx.Value(DaemonProgressContextKey{}).(io.Writer); ok {
		return w
	}
	return os.Stderr
}
