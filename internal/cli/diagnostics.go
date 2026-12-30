package cli

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/searchdb"
	"go.kenn.io/agentsview/internal/servicehttp"
)

// DiagnosticError adds presentation without changing Error or the cause.
// Explicit ExitError codes and silent report outcomes take precedence.
type DiagnosticError struct {
	Err     error
	Kind    string
	code    int
	Hint    string
	Display string
	json    bool
}

func (e *DiagnosticError) Error() string { return e.Err.Error() }
func (e *DiagnosticError) Unwrap() error { return e.Err }

func WithHint(err error, hint string) error {
	if err == nil {
		return nil
	}
	detail := DiagnosticError{Kind: "error"}
	if previous, ok := errors.AsType[*DiagnosticError](err); ok {
		detail = *previous
	}
	detail.Err, detail.Hint = err, hint
	return &detail
}

func UsageError(err error, hint string) error {
	if err == nil {
		return nil
	}
	return &DiagnosticError{Err: err, Kind: "usage", code: UsageExitCode, Hint: hint}
}

func ValidationError(err error, hint string) error {
	if err == nil {
		return nil
	}
	return &DiagnosticError{Err: err, Kind: "validation", code: ValidationExitCode, Hint: hint}
}

func UnavailableError(err error, hint string) error {
	if err == nil {
		return nil
	}
	return &DiagnosticError{Err: err, Kind: "unavailable", code: UnavailableExitCode, Hint: hint}
}

func HelpHint(cmd *cobra.Command) string {
	path := "agentsview"
	if cmd != nil {
		path = cmd.CommandPath()
	}
	return "run `" + path + " --help` for flags and examples"
}

func isProtocolCommand(cmd *cobra.Command) bool {
	for c := cmd; c != nil; c = c.Parent() {
		if c.Hidden && c.Annotations[LegacyCommandAnnotation] == "" {
			return true
		}
	}
	return false
}

// installCLIDiagnostics wraps public command syntax validators, including legacy
// aliases. Runtime failures, including pre-run failures, are handled at
// ExecuteContextC's boundary.
func installCLIDiagnostics(root *cobra.Command) {
	root.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error {
		if isProtocolCommand(cmd) {
			return err
		}
		if valueErr, ok := errors.AsType[*pflag.InvalidValueError](err); ok {
			validationErr := ValidationError(err, HelpHint(cmd))
			d, ok := errors.AsType[*DiagnosticError](validationErr)
			if !ok {
				return validationErr
			}
			d.Display = fmt.Sprintf("invalid --%s %q: expected %s", valueErr.GetFlag().Name, valueErr.GetValue(), valueErr.GetFlag().Value.Type())
			return d
		}
		return UsageError(err, HelpHint(cmd))
	})
	var visit func(*cobra.Command)
	visit = func(cmd *cobra.Command) {
		if isProtocolCommand(cmd) {
			return
		}
		if cmd.SuggestionsMinimumDistance <= 0 {
			cmd.SuggestionsMinimumDistance = 2
		}
		if validate := cmd.Args; validate != nil {
			cmd.Args = func(c *cobra.Command, args []string) error {
				err := validate(c, args)
				if err == nil {
					return nil
				}
				if _, alreadyClassified := errors.AsType[*DiagnosticError](err); alreadyClassified {
					return err
				}
				hint := HelpHint(c)
				if c.HasSubCommands() && len(args) > 0 {
					if suggestions := c.SuggestionsFor(args[0]); len(suggestions) > 0 {
						hint = "did you mean " + strings.Join(suggestions, ", ") + "? " + hint
					}
				}
				return UsageError(err, hint)
			}
		}
		for _, child := range cmd.Commands() {
			visit(child)
		}
	}
	visit(root)
}

func ContextualizeError(cmd *cobra.Command, err error, jsonOutput bool) error {
	if err == nil || IsSilentExit(err) {
		return err
	}
	if isProtocolCommand(cmd) {
		return &DiagnosticError{Err: err}
	}
	d := DiagnosticError{Err: err, Kind: "error"}
	if detail, ok := errors.AsType[*DiagnosticError](err); ok {
		d.Kind, d.code, d.Hint, d.Display = detail.Kind, detail.code, detail.Hint, detail.Display
	} else if cmd != nil {
		// Cobra performs these checks outside Args and RunE. Reusing its validators
		// identifies syntax failures without guessing from message text.
		if cmd.ValidateRequiredFlags() != nil || cmd.ValidateFlagGroups() != nil {
			d.Kind, d.code = "usage", UsageExitCode
		}
	}
	ApplyCLIRecovery(cmd, err, &d)
	if d.Hint == "" {
		d.Hint = CommandRecoveryHint(cmd)
	}
	d.json = jsonOutput
	return &d
}

// RequestedErrorJSON reads output selectors even after a parse error. Known
// non-boolean flags consume their next token, so --server --json is a value,
// not an output selector. The terminator and final repeated values matter.
func RequestedErrorJSON(cmd *cobra.Command, args []string) bool {
	if cmd == nil || isProtocolCommand(cmd) {
		return false
	}
	jsonSelected := false
	format := "human"
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			continue
		}
		name, value, hasValue := strings.Cut(strings.TrimPrefix(arg, "--"), "=")
		var flag *pflag.Flag
		if strings.HasPrefix(arg, "--") {
			flag = cmd.Flag(name)
			// Even when --json itself is rejected, format the error as requested.
			if flag == nil && name == "json" {
				flag = &pflag.Flag{Name: name, NoOptDefVal: "true"}
			}
		} else {
			short := strings.TrimPrefix(arg, "-")
			if len(short) > 0 {
				flag = cmd.Flags().ShorthandLookup(short[:1])
				if flag == nil {
					flag = cmd.InheritedFlags().ShorthandLookup(short[:1])
				}
				if len(short) > 1 {
					value, hasValue = short[1:], true
				}
			}
		}
		if flag == nil {
			continue
		}
		if !hasValue {
			if flag.NoOptDefVal != "" {
				value = flag.NoOptDefVal
			} else if i+1 < len(args) {
				i++
				value = args[i]
			}
		}
		switch flag.Name {
		case "json":
			if selected, err := strconv.ParseBool(value); err == nil {
				jsonSelected = selected
			}
		case "format":
			// A rejected enum value leaves the last successfully selected format
			// intact, matching FormatFlag.Set when parsing fails.
			typeName := flag.Value.Type()
			if !strings.Contains(typeName, "|") || slices.Contains(strings.Split(typeName, "|"), value) {
				format = value
			}
		}
	}
	return jsonSelected || format == "json"
}

func WriteDiagnostic(stderr io.Writer, err error) {
	d, ok := errors.AsType[*DiagnosticError](err)
	if !ok {
		d = &DiagnosticError{Err: err, Kind: "error", Hint: HelpHint(nil)}
	}
	message := err.Error()
	if d.Display != "" {
		message = d.Display
	}
	if d.json {
		payload := struct {
			Error   string `json:"error"`
			Message string `json:"message"`
			Hint    string `json:"hint"`
		}{d.Kind, strings.ToValidUTF8(message, "\uFFFD"), strings.ToValidUTF8(d.Hint, "\uFFFD")}
		data, marshalErr := json.Marshal(payload)
		if marshalErr == nil {
			fmt.Fprintln(stderr, string(data))
			return
		}
	}
	fmt.Fprintf(stderr, "fatal: %s\n", message)
	if d.Hint != "" {
		fmt.Fprintf(stderr, "hint: %s\n", d.Hint)
	}
}

const (
	SessionLookupHint  = "run `agentsview session list --json` for canonical IDs; run `agentsview source sync` on the archive host if the session is new"
	configRecoveryHint = "fix TOML syntax or invalid settings in config.toml under AGENTSVIEW_DATA_DIR (default ~/.agentsview); use a separate AGENTSVIEW_DATA_DIR to select another configuration"
)

func CommandRecoveryHint(cmd *cobra.Command) string {
	hint := HelpHint(cmd)
	if cmd == nil {
		return hint
	}
	switch name := recoveryCommandName(cmd); {
	case name == "pg" || cmd.Name() == "clean-uploads":
		return "check AGENTSVIEW_PG_URL or [pg].url in config.toml (named targets use default_pg); " + hint
	case name == "clickhouse":
		return "check AGENTSVIEW_CLICKHOUSE_URL or [clickhouse].url in config.toml (named targets use default_clickhouse); " + hint
	case name == "raw" || name == "raw-sync":
		return "set --server or AGENTSVIEW_RAW_SYNC_URL, --device-id or AGENTSVIEW_RAW_SYNC_DEVICE_ID, and AGENTSVIEW_RAW_SYNC_CREDENTIAL; " + hint
	case name == "sync" && cmd.Flags().Changed("host"):
		return "check the named host in [[remote_hosts]] in config.toml, or omit --host to sync all configured sources; " + hint
	}
	return hint
}

// Grouped command trees add a top-level domain noun before their existing
// recovery-specific command names. Resolve only those known groups so an
// unrelated nested command named sync does not receive source-sync advice.
func recoveryCommandName(cmd *cobra.Command) string {
	if cmd == nil {
		return ""
	}
	top := cmd
	for top.Parent() != nil && top.Parent().Parent() != nil {
		top = top.Parent()
	}
	if cmd == top || !slices.Contains([]string{"replica", "report", "source"}, top.Name()) {
		return top.Name()
	}
	child := cmd
	for child.Parent() != nil && child.Parent() != top {
		child = child.Parent()
	}
	return child.Name()
}

func ApplyCLIRecovery(cmd *cobra.Command, err error, d *DiagnosticError) {
	if d.Kind == "usage" && localSelectorConflict(cmd) {
		d.Display, d.Hint = LocalSelectorConflictText, "choose one read target"
		return
	}
	if _, ok := errors.AsType[toml.ParseError](err); ok {
		d.Hint = configRecoveryHint
		return
	}
	if hint := DeploymentPermissionHint(err); hint != "" {
		d.Hint = hint
		return
	}
	if errors.Is(err, db.ErrWALCheckpointBusy) {
		d.Display = "another connection holds a read transaction on the archive, " +
			"so its WAL checkpoint could not finish: " + err.Error()
		d.Hint = "close other programs reading sessions.db, such as a sqlite3 shell, then retry; " +
			HelpHint(cmd)
		return
	}
	if errors.Is(err, ErrSessionNotFound) {
		d.Kind, d.Hint = "not_found", SessionLookupHint
		return
	}
	// Some HTTP operations translate 501 into this sentinel and include the
	// configured URL in their original error. Keep the cause, hide its URL.
	if errors.Is(err, db.ErrReadOnly) {
		d.Display = "selected data source is read-only"
		d.Hint = "use a writable daemon or archive; " + HelpHint(cmd)
		if cmd != nil && cmd.Flag("server") != nil {
			d.Hint = "use --server URL to select a writable daemon; " + HelpHint(cmd)
		}
		return
	}
	if errors.Is(err, ErrLocalDaemonUnreachable) {
		d.Kind, d.code = "unavailable", UnavailableExitCode
		d.Hint = "run `agentsview daemon status`; if the local daemon is stuck, run `agentsview daemon restart`"
		return
	}
	if errors.Is(err, db.ErrSemanticUnavailable) {
		d.Kind, d.code = "unavailable", UnavailableExitCode
		d.Display = strings.Replace(err.Error(), db.ErrSemanticUnavailable.Error(), "semantic search not available", 1)
		d.Hint = "run `agentsview index embeddings build` on the archive host or turn it on in Settings → Embeddings → Turn on; " + HelpHint(cmd)
		if cmd != nil && cmd.CommandPath() == "agentsview session search" {
			d.Hint += "; use --fts or --regex while semantic search is unavailable"
		}
		return
	}
	status, message, ok := servicehttp.HTTPErrorDetails(err)
	if ok && status == http.StatusServiceUnavailable && strings.HasPrefix(message, db.SemanticTransientReason) {
		d.Kind, d.code = "unavailable", UnavailableExitCode
		d.Display = message
		d.Hint = "check the embeddings server, or use --fts for keyword search (without --scope)"
		return
	}
	if ok && status == http.StatusServiceUnavailable && strings.HasPrefix(message, searchdb.SearchRebuildReason) {
		d.Kind, d.code = "unavailable", UnavailableExitCode
		d.Display, d.Hint = searchdb.SearchRebuildReason, "try again when it finishes"
		return
	}
	if ok {
		switch status {
		case http.StatusUnauthorized:
			d.Kind, d.Display = "authentication", "server rejected authentication"
			d.Hint = "check --server-token-file or AGENTSVIEW_SERVER_TOKEN for an explicit --server; for a local daemon, check its saved authentication configuration"
		case http.StatusForbidden:
			if message == "" {
				d.Kind, d.Display = "authentication", "server rejected authentication"
				d.Hint = "check --server-token-file or AGENTSVIEW_SERVER_TOKEN for an explicit --server; for a local daemon, check its saved authentication configuration"
			} else {
				d.Kind, d.Display = "forbidden", message
				d.Hint = HelpHint(cmd)
			}
		case http.StatusBadRequest, http.StatusUnprocessableEntity:
			d.Kind, d.code = "validation", ValidationExitCode
			d.Display = message
			if d.Display == "" {
				d.Display = "server rejected the request"
			}
			d.Hint = HelpHint(cmd)
		case http.StatusConflict:
			d.Kind = "conflict"
			if message == "" {
				d.Display = "server reported a conflict"
				d.Hint = "inspect the server response and logs; " + HelpHint(cmd)
			} else {
				d.Display = message
				d.Hint = HelpHint(cmd)
			}
		default:
			d.Display = fmt.Sprintf("server error (HTTP %d)", status)
			d.Hint = "retry the command and inspect the server logs on the host serving this archive; " + HelpHint(cmd)
		}
		return
	}
	if _, ok := errors.AsType[*url.Error](err); ok {
		d.Kind, d.code, d.Display = "unavailable", UnavailableExitCode, "network request failed"
		recoveryName := recoveryCommandName(cmd)
		if recoveryName == "raw" || recoveryName == "raw-sync" {
			d.Display = "cannot reach raw-sync server"
			d.Hint = "check --server or AGENTSVIEW_RAW_SYNC_URL and the raw-sync server's status, then retry; " + HelpHint(cmd)
			return
		}
		if recoveryName == "update" {
			d.Display = "cannot reach update service"
			d.Hint = "check network access to GitHub and retry; " + HelpHint(cmd)
			return
		}
		remote := ""
		if cmd != nil && cmd.Flag("server") != nil {
			remote = cmd.Flag("server").Value.String()
		}
		if remote != "" {
			d.Display = "cannot reach server"
			d.Hint = "check --server URL and the server's status on that host, then retry; " + HelpHint(cmd)
		} else if slices.Contains([]string{"session", "stats", "usage", "activity", "health"}, recoveryName) {
			d.Display = "cannot reach server"
			d.Hint = "run `agentsview daemon status` to check the local server; " + HelpHint(cmd)
		}
	}
}

// NewRoot builds the whole command tree. The main package sets it, because the
// commands live above this package.
var NewRoot func() *cobra.Command

// Legacy fatal handlers cannot return through ExecuteContextC. Reconstruct only
// command metadata here; never execute hooks or load configuration. This is a
// process-only fallback, with no mutable global invocation state.
func processCLIError(err error) error {
	root := NewRoot()
	args, _ := NormalizeLegacyLongFlags(os.Args[1:], CollectLongFlags(root))
	if deployed, deployErr := DeploymentArgs(args); deployErr == nil {
		args = deployed
	}
	cmd, _, _ := root.Find(args)
	if cmd == nil {
		cmd = root
	}
	return ContextualizeError(cmd, err, RequestedErrorJSON(cmd, args))
}
