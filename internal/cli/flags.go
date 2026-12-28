package cli

import (
	"errors"
	"fmt"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/kit/cliflag"
)

// ProjectBranchFilter returns the git_branch filter for --branch. A
// --project-key already selects one project, so the plain branch name narrows
// that project to the branch; otherwise --branch needs --project.
func ProjectBranchFilter(project, projectKey, branch string) (string, error) {
	// The service trims the key, so a blank key selects no project.
	if project == "" && strings.TrimSpace(projectKey) != "" {
		return branch, nil
	}
	return BranchFilterToken(project, branch)
}

// RejectBlankFilters refuses a filter set to a blank value, such as one from an
// unset shell variable, which would otherwise widen the command.
func RejectBlankFilters(cmd *cobra.Command, names ...string) error {
	if err := cliflag.RejectBlank(cmd, names...); err != nil {
		return ValidationError(err, HelpHint(cmd))
	}
	return nil
}

// RejectBlankLists is RejectBlankFilters for options the command splits on
// commas, where a value of only commas and whitespace names nothing either.
func RejectBlankLists(cmd *cobra.Command, names ...string) error {
	if err := RejectBlankFilters(cmd, names...); err != nil {
		return err
	}
	for _, name := range names {
		flag := cmd.Flags().Lookup(name)
		if flag.Changed && len(SplitProjectList(flag.Value.String())) == 0 {
			return ValidationError(
				fmt.Errorf("invalid --%s: blank value", name), HelpHint(cmd),
			)
		}
	}
	return nil
}

// BranchFilterToken returns the filter for one branch of one project.
func BranchFilterToken(project, branch string) (string, error) {
	tok, err := db.BranchFilterToken(project, branch)
	if errors.Is(err, db.ErrBranchWithoutProject) {
		return "", errors.New("--branch requires --project")
	}
	return tok, err
}

// AddPprofFlag registers the hidden --pprof flag shared by every command
// that serves the web UI and API.
func AddPprofFlag(cmd *cobra.Command, enabled *bool) {
	cmd.Flags().BoolVar(
		enabled,
		"pprof",
		false,
		"Serve net/http/pprof under /debug/pprof (developer use)",
	)
	_ = cmd.Flags().MarkHidden("pprof")
}

// SplitProjectList splits a comma-separated flag value and drops blank parts.
func SplitProjectList(s string) []string {
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

// LocalSelectorConflictText explains why --local was refused.
const LocalSelectorConflictText = "--local cannot be combined with --server or --pg"

// localSelectorConflict reports the flag-group refusal addLocalReadFlag sets up.
func localSelectorConflict(cmd *cobra.Command) bool {
	if cmd == nil || cmd.Flags().Lookup("local") == nil || !cmd.Flags().Changed("local") {
		return false
	}
	return cmd.Flags().Changed("server") || cmd.Flags().Changed("pg")
}

// FormatFlag restricts --format to "human" or "json", so a typo fails at
// parse time rather than silently degrading to human output. Type returns
// the allowed values, which --help renders as `--format human|json`.
type FormatFlag string

func (f *FormatFlag) String() string { return string(*f) }

func (f *FormatFlag) Set(v string) error {
	switch v {
	case "human", "json":
		*f = FormatFlag(v)
		return nil
	default:
		return errors.New("must be human or json")
	}
}

func (*FormatFlag) Type() string { return "human|json" }

// RegisterFormatFlags installs the --format/--json pair shared by every
// machine-readable command. Read the result with OutputFormat.
func RegisterFormatFlags(flags *pflag.FlagSet) {
	f := FormatFlag("human")
	flags.Var(&f, "format", "Output format: human or json")
	flags.Bool("json", false, "Emit JSON output (alias for --format json)")
}

// RejectFormatFlags errors when --format or --json was set on a command
// that streams a fixed format: such commands inherit the pair from the
// session group but cannot honor it.
func RejectFormatFlags(cmd *cobra.Command, cmdName, streams string) error {
	if cmd.Flags().Changed("format") || cmd.Flags().Changed("json") {
		return UsageError(fmt.Errorf(
			"%s: streams %s; --format/--json not supported",
			cmdName, streams,
		), "omit --format and --json; this command already writes its documented stream format")
	}
	return nil
}

// OutputFormat resolves the output format to "human" or "json". The
// --json alias wins when set; otherwise the --format value, default
// "human".
func OutputFormat(cmd *cobra.Command) string {
	if jsonOutput, _ := cmd.Flags().GetBool("json"); jsonOutput {
		return "json"
	}
	if f := cmd.Flag("format"); f != nil {
		return f.Value.String()
	}
	return "human"
}
