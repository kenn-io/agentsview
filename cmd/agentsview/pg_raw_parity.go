package main

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/spf13/cobra"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/postgres"
)

const rawParityFailExitCode = 2

func newPGRawParityCommand() *cobra.Command {
	var legacyTarget string
	var opts postgres.RawParityOptions

	cmd := &cobra.Command{
		Use:          "raw-parity [hosted-target]",
		Short:        "Compare legacy pushed sessions against hosted raw projections",
		SilenceUsage: true,
		Long: "Compare persisted legacy pushed sessions against hosted raw-derived projections " +
			"using read-only REPEATABLE READ snapshots. Exits 0 when parity passes and 2 after " +
			"printing a complete report when parity fails.",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := rejectBlankFilters(cmd, "machine", "device", "provider"); err != nil {
				return err
			}
			if strings.TrimSpace(legacyTarget) == "" {
				return errors.New("raw-parity requires --legacy")
			}
			cfg, err := config.LoadMinimalFor(config.ScopePG)
			if err != nil {
				return err
			}
			applyClassifierConfig(cfg)
			hostedTarget := ""
			if len(args) > 0 {
				hostedTarget = args[0]
			}
			hostedPG, err := cfg.ResolvePGTarget(hostedTarget)
			if err != nil {
				return err
			}
			if hostedPG.RawTenant == "" {
				return errors.New("raw-parity requires raw_tenant in the selected hosted PG target")
			}
			legacyPG, err := cfg.ResolvePGTarget(legacyTarget)
			if err != nil {
				return err
			}

			resolvedHostedName := hostedTarget
			if resolvedHostedName == "" {
				resolvedHostedName = cfg.DefaultPG
			}
			sameTargetName := resolvedHostedName != "" && legacyTarget == resolvedHostedName
			sameSchema := sameTargetName || (legacyPG.URL == hostedPG.URL && legacyPG.Schema == hostedPG.Schema)
			if sameSchema {
				if legacyPG.RawTenant != "" && legacyPG.RawTenant != hostedPG.RawTenant {
					return errors.New("legacy and hosted targets specify different raw_tenant values for the same schema")
				}
			} else if legacyPG.RawTenant != "" {
				return errors.New("--legacy target must not configure raw_tenant unless comparing the same adopted schema")
			}

			hostedDB, err := postgres.OpenHosted(
				cmd.Context(), hostedPG.URL, hostedPG.Schema, hostedPG.RawTenant, hostedPG.AllowInsecure,
			)
			if err != nil {
				return err
			}
			defer hostedDB.Close()

			legacyDB := hostedDB
			if !sameSchema {
				legacyDB, err = postgres.Open(
					cmd.Context(), legacyPG.URL, legacyPG.Schema, legacyPG.AllowInsecure,
				)
				if err != nil {
					return err
				}
				defer legacyDB.Close()
				if err := postgres.RejectHostedPush(cmd.Context(), legacyDB); err != nil {
					if errors.Is(err, postgres.ErrHostedProjectionOwned) {
						return errors.New("legacy target points to a hosted-owned schema; pass the same hosted target to compare adopted rows in place")
					}
					return err
				}
			}

			opts.ProcessingVersion = rawProcessingVersion()
			report, err := postgres.CompareRawParity(cmd.Context(), legacyDB, hostedDB, opts)
			if err != nil {
				return err
			}
			if err := writeRawParityReport(cmd.OutOrStdout(), report, outputFormat(cmd) == "json"); err != nil {
				return err
			}
			if !report.Pass {
				return withSilentExitCode(errors.New("raw parity check failed"), rawParityFailExitCode)
			}
			return nil
		},
	}

	cmd.Flags().StringVar(&legacyTarget, "legacy", "", "Legacy PostgreSQL target name to compare against (required)")
	cmd.Flags().StringVar(&opts.Machine, "machine", "", "Limit legacy sessions to one machine name (use with --device)")
	cmd.Flags().StringVar(&opts.Device, "device", "", "Limit hosted sources and sessions to one enrolled device ID (use with --machine)")
	cmd.Flags().StringVar(&opts.Provider, "provider", "", "Limit comparison to one provider")
	registerFormatFlags(cmd.Flags())
	_ = cmd.MarkFlagRequired("legacy")
	cmd.MarkFlagsRequiredTogether("machine", "device")
	return cmd
}

func writeRawParityReport(out io.Writer, report postgres.RawParityReport, asJSON bool) error {
	if asJSON {
		if err := json.MarshalWrite(out, report); err != nil {
			return err
		}
		_, err := fmt.Fprintln(out)
		return err
	}

	projected, pending, failed, unsupported := 0, 0, 0, 0
	for _, r := range report.Readiness {
		projected += r.Projected
		pending += r.Pending
		failed += r.Failed
		unsupported += r.Unsupported
	}
	if _, err := fmt.Fprintf(
		out,
		"parity pass=%t unstable=%t equal=%d differs=%d legacy_only=%d hosted_only=%d ambiguous=%d unmatchable=%d projected=%d pending=%d failed=%d unsupported=%d\n",
		report.Pass, report.Unstable,
		report.Counts.Equal, report.Counts.Differs,
		report.Counts.LegacyOnly, report.Counts.HostedOnly,
		report.Counts.Ambiguous, report.Counts.Unmatchable,
		projected, pending, failed, unsupported,
	); err != nil {
		return err
	}
	if len(report.Notes) > 0 {
		keys := make([]string, 0, len(report.Notes))
		for k := range report.Notes {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		pairs := make([]string, 0, len(keys))
		for _, k := range keys {
			pairs = append(pairs, fmt.Sprintf("%s=%d", k, report.Notes[k]))
		}
		if _, err := fmt.Fprintf(out, "notes %s\n", strings.Join(pairs, " ")); err != nil {
			return err
		}
	}
	for _, d := range report.Discrepancies {
		var parts []string
		parts = append(parts, "class="+d.Class)
		if len(d.Legacy) > 0 {
			refs := make([]string, 0, len(d.Legacy))
			for _, ref := range d.Legacy {
				if ref.Machine != "" {
					refs = append(refs, ref.ID+"("+ref.Machine+")")
				} else {
					refs = append(refs, ref.ID)
				}
			}
			parts = append(parts, "legacy="+strings.Join(refs, ","))
		}
		if len(d.RawIDs) > 0 {
			parts = append(parts, "raw="+strings.Join(d.RawIDs, ","))
		}
		if len(d.Differing) > 0 {
			parts = append(parts, "fields="+strings.Join(d.Differing, ","))
		}
		if len(d.Notes) > 0 {
			parts = append(parts, "notes="+strings.Join(d.Notes, ","))
		}
		if d.PrefixFolded {
			parts = append(parts, "prefix_folded=true")
		}
		if _, err := fmt.Fprintln(out, "  "+strings.Join(parts, " ")); err != nil {
			return err
		}
	}
	if report.OmittedDiscrepancies > 0 {
		if _, err := fmt.Fprintf(out, "  ... %d more discrepancies omitted\n", report.OmittedDiscrepancies); err != nil {
			return err
		}
	}
	return nil
}
