// ABOUTME: Evidence-based session usage diagnostics with optional source refresh.
// ABOUTME: Reuses archived usage accounting and does not emit transcript content.
package query

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"sort"

	"github.com/spf13/cobra"
	"go.kenn.io/agentsview/internal/cli"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/ingest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/service"
	"go.kenn.io/agentsview/internal/signals"
)

type diagnosisTool struct {
	Ordinal           int    `json:"ordinal"`
	Tool              string `json:"tool"`
	ResultLength      int    `json:"result_length"`
	SubagentSessionID string `json:"subagent_session_id,omitempty"`
}
type diagnosisChildLink struct {
	Ordinal   *int   `json:"ordinal,omitempty"`
	Tool      string `json:"tool,omitempty"`
	SessionID string `json:"session_id"`
}

type diagnosisRetry struct {
	Tool         string `json:"tool"`
	Count        int    `json:"count"`
	FirstOrdinal int    `json:"first_ordinal"`
	LastOrdinal  int    `json:"last_ordinal"`
}
type diagnosisContext struct {
	Ordinal       int    `json:"ordinal"`
	Timestamp     string `json:"timestamp"`
	Model         string `json:"model"`
	ContextTokens int    `json:"context_tokens"`
}
type diagnosisTokens struct {
	UncachedInput int `json:"uncached_input"`
	CacheRead     int `json:"cache_read"`
	CacheWrite    int `json:"cache_write"`
	Output        int `json:"output"`
}

type sessionDiagnosis struct {
	SchemaVersion       int                  `json:"schema_version"`
	SessionID           string               `json:"session_id"`
	Scope               string               `json:"scope"`
	Coverage            diagnosisCoverage    `json:"coverage"`
	Usage               *sessionUsageOutput  `json:"usage"`
	ObservedRows        diagnosisTokens      `json:"observed_usage_rows"`
	Context             []diagnosisContext   `json:"context_timeline"`
	Compactions         []int                `json:"compaction_ordinals"`
	InferredCompactions int                  `json:"inferred_compaction_count"`
	LargeResults        []diagnosisTool      `json:"largest_tool_results"`
	RetryRuns           []diagnosisRetry     `json:"retry_runs"`
	ChildLinks          []diagnosisChildLink `json:"child_links"`
}
type diagnosisCoverage struct {
	RequestCount            *int   `json:"request_count"`
	RequestCountStatus      string `json:"request_count_status"`
	CacheMissReasons        string `json:"cache_miss_reasons"`
	ToolEvidenceScope       string `json:"tool_evidence_scope"`
	UsageStatus             string `json:"usage_status"`
	CacheBucketAvailability string `json:"cache_bucket_availability"`
}

func newSessionDiagnoseCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:          "diagnose <id>",
		Short:        "Diagnose archived session usage and tool activity",
		Args:         cobra.ExactArgs(1),
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			noSync, _ := cmd.Flags().GetBool("no-sync")
			backend, err := resolveSessionUsageBackend(cmd, noSync)
			if err != nil {
				return err
			}
			defer closeArchiveQueryBackend(backend.cleanup)
			svc := backend.service
			usage, code, err := backend.read(args[0])
			if err != nil {
				return err
			}
			if code == cli.TokenUseExitNotFound {
				return fmt.Errorf("%w: %s", cli.ErrSessionNotFound, args[0])
			}
			id := usage.SessionID
			out := buildSessionDiagnosis(id, &usage.SessionUsageReport)
			out.Usage.RefreshIncomplete = usage.RefreshIncomplete
			out.Usage.ServerRunning = usage.ServerRunning
			ownOnly, _ := cmd.Flags().GetBool("own-only")
			if ownOnly {
				out.Scope = "usage, tool and context evidence cover the named session only"
			}
			if err := out.readMessages(cmd.Context(), svc); err != nil {
				return err
			}
			children, err := svc.ChildSessions(cmd.Context(), id)
			if err != nil {
				return err
			}
			linked := make(map[string]bool)
			for _, link := range out.ChildLinks {
				linked[link.SessionID] = true
			}
			for _, child := range children {
				if !linked[child.ID] {
					out.ChildLinks = append(out.ChildLinks, diagnosisChildLink{SessionID: child.ID})
					linked[child.ID] = true
				}
			}
			if cli.OutputFormat(cmd) == "json" {
				return json.MarshalEncode(jsontext.NewEncoder(cmd.OutOrStdout(), jsontext.WithIndent("  ")), out)
			}
			return renderSessionDiagnosis(cmd.OutOrStdout(), out)
		},
	}
	cmd.Flags().Bool("own-only", false, "Exclude subagent usage")
	cmd.Flags().Bool("no-sync", false, "Use archived usage without synchronizing source transcripts")
	return cmd
}

func buildSessionDiagnosis(id string, usage *service.SessionUsageReport) *sessionDiagnosis {
	// Project is not needed for diagnosis and may contain private information.
	safeUsage := *usage
	safeUsage.Project = ""
	out := &sessionDiagnosis{
		SchemaVersion: 1,
		SessionID:     id,
		Scope:         "usage includes linked subagents; tool and context evidence is the named session only",
		Usage:         &sessionUsageOutput{SessionUsageReport: safeUsage},
		Coverage: diagnosisCoverage{
			RequestCountStatus:      "unavailable: usage rows do not always represent requests",
			CacheMissReasons:        "unavailable: provider diagnostics not captured",
			ToolEvidenceScope:       "named session only; lengths are not billed tokens",
			UsageStatus:             "archived; completeness unknown",
			CacheBucketAvailability: "unknown: zero can mean missing or unreported",
		},
		Context:      []diagnosisContext{},
		Compactions:  []int{},
		LargeResults: []diagnosisTool{},
		RetryRuns:    []diagnosisRetry{},
		ChildLinks:   []diagnosisChildLink{},
	}
	if !usage.HasTokenData {
		out.Coverage.UsageStatus = "no token data reported"
	}
	for _, row := range usage.Breakdown {
		out.ObservedRows.UncachedInput += row.InputTokens
		out.ObservedRows.CacheRead += row.CacheReadInputTokens
		out.ObservedRows.CacheWrite += row.CacheCreationInputTokens
		out.ObservedRows.Output += row.OutputTokens
	}
	return out
}

// readMessages scans archived evidence in pages and collects calls for retry detection.
func (out *sessionDiagnosis) readMessages(ctx context.Context, svc service.SessionService) error {
	from := 0
	var calls []signals.ToolCallRow
	var contextTokens []signals.ContextTokenRow
	linked := make(map[string]bool)
	for {
		page, err := svc.Messages(ctx, out.SessionID, service.MessageFilter{From: &from, Limit: db.MaxMessageLimit, Direction: "asc"})
		if err != nil {
			return err
		}
		if page == nil || len(page.Messages) == 0 {
			break
		}
		out.Compactions = append(out.Compactions, ingest.ExtractCompactBoundaryOrdinals(page.Messages)...)
		contextTokens = append(contextTokens, ingest.ExtractContextTokens(page.Messages)...)
		for _, m := range page.Messages {
			if m.HasContextTokens {
				out.Context = append(out.Context, diagnosisContext{m.Ordinal, m.Timestamp, m.Model, m.ContextTokens})
			}
			for i, c := range m.ToolCalls {
				if c.SubagentSessionID != "" && !linked[c.SubagentSessionID] {
					out.ChildLinks = append(out.ChildLinks, diagnosisChildLink{new(m.Ordinal), c.ToolName, c.SubagentSessionID})
					linked[c.SubagentSessionID] = true
				}
				if m.SourceSubtype == parser.SourceSubtypeWithdrawn {
					continue
				}
				if c.ResultContentLength > 0 {
					out.LargeResults = append(out.LargeResults, diagnosisTool{m.Ordinal, c.ToolName, c.ResultContentLength, c.SubagentSessionID})
					sort.SliceStable(out.LargeResults, func(i, j int) bool { return out.LargeResults[i].ResultLength > out.LargeResults[j].ResultLength })
					if len(out.LargeResults) > 10 {
						out.LargeResults = out.LargeResults[:10]
					}
				}
				calls = append(calls, signals.ToolCallRow{ToolName: c.ToolName, ToolUseID: c.ToolUseID, InputJSON: c.InputJSON, SourceSubtype: m.SourceSubtype, MessageOrdinal: m.Ordinal, CallIndex: i})
			}
		}
		if len(page.Messages) < db.MaxMessageLimit {
			break
		}
		next := page.Messages[len(page.Messages)-1].Ordinal + 1
		if next <= from {
			return errors.New("message pagination did not advance")
		}
		from = next
	}
	out.addSequenceSignals(calls, contextTokens)
	return nil
}

func (out *sessionDiagnosis) addSequenceSignals(calls []signals.ToolCallRow, contextTokens []signals.ContextTokenRow) {
	if len(out.Compactions) == 0 {
		out.InferredCompactions = signals.ComputeContextPressure(contextTokens, 0, "").CompactionCount
	}
	for _, run := range signals.RetryRuns(calls) {
		out.RetryRuns = append(out.RetryRuns, diagnosisRetry{run.ToolName, run.Count, run.First.MessageOrdinal, run.Last.MessageOrdinal})
	}
}

func renderSessionDiagnosis(w io.Writer, d *sessionDiagnosis) error {
	if _, err := fmt.Fprintf(w, "Scope: %s\n", d.Scope); err != nil {
		return err
	}
	if err := renderSessionUsageHuman(w, d.Usage); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w, "Recorded token totals: uncached input %d; cache read %d; cache write %d; output %d. Some usage data may be missing.\n", d.ObservedRows.UncachedInput, d.ObservedRows.CacheRead, d.ObservedRows.CacheWrite, d.ObservedRows.Output); err != nil {
		return err
	}
	// Request counts and cache-miss reasons are never available, so they live
	// only in the JSON coverage object. Explicit markers leave the inferred
	// count at zero, so it is shown only when there are none.
	inferred := ""
	if len(d.Compactions) == 0 {
		inferred = fmt.Sprintf("; inferred compactions: %d", d.InferredCompactions)
	}
	_, err := fmt.Fprintf(w, "Context observations: %d; compactions: %v%s\n", len(d.Context), d.Compactions, inferred)
	if err != nil {
		return err
	}
	context := d.Context
	if len(context) > 10 {
		context = context[len(context)-10:]
	}
	for _, c := range context {
		if _, err := fmt.Fprintf(w, "  Context #%d: %d tokens (%s)\n", c.Ordinal, c.ContextTokens, cli.SanitizeTerminal(c.Model)); err != nil {
			return err
		}
	}
	if _, err := fmt.Fprintln(w, "Largest tool results (length is not billed tokens):"); err != nil {
		return err
	}
	for _, c := range d.LargeResults {
		if _, err := fmt.Fprintf(w, "  #%d %s: %d\n", c.Ordinal, cli.SanitizeTerminal(c.Tool), c.ResultLength); err != nil {
			return err
		}
	}
	for _, link := range d.ChildLinks {
		via := ""
		if link.Ordinal != nil {
			via = fmt.Sprintf(" via %s (#%d)", cli.SanitizeTerminal(link.Tool), *link.Ordinal)
		}
		if _, err := fmt.Fprintf(w, "  Child: %s%s\n", cli.SanitizeTerminal(link.SessionID), via); err != nil {
			return err
		}
	}
	for _, r := range d.RetryRuns {
		if _, err := fmt.Fprintf(w, "  Retry candidate: %s x%d (#%d–#%d; identical recorded arguments)\n", cli.SanitizeTerminal(r.Tool), r.Count, r.FirstOrdinal, r.LastOrdinal); err != nil {
			return err
		}
	}
	return err
}
