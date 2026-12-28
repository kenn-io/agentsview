package cli

import (
	"errors"
	"fmt"
	"os"

	"github.com/spf13/cobra"
	"go.kenn.io/agentsview/internal/config"
)

// MustLoadConfig loads the configuration for cmd, creates the data directory,
// and exits when either fails.
func MustLoadConfig(cmd *cobra.Command) config.Config {
	cfg, err := config.LoadPFlags(cmd.Flags())
	if err != nil {
		Fatal("loading config: %v", WithHint(err, configRecoveryHint))
	}
	if err := os.MkdirAll(cfg.DataDir, 0o755); err != nil {
		Fatal("creating data dir: %v", WithHint(err, "check write permissions for AGENTSVIEW_DATA_DIR, or select a writable directory with that variable"))
	}
	return cfg
}

// Fatal prints a formatted error to stderr and exits.
// Use instead of log.Fatalf after setupLogFile redirects
// log output to the debug log file.
func Fatal(format string, args ...any) {
	message := fmt.Sprintf(format, args...)
	cause := errors.New(message)
	for _, arg := range args {
		if err, ok := arg.(error); ok {
			cause = err
			break
		}
	}
	err := processCLIError(cause)
	if diagnostic, ok := errors.AsType[*DiagnosticError](err); ok && diagnostic.Display == "" {
		diagnostic.Display = message
	}
	os.Exit(ReportError(WithExitCode(err, 1), os.Stderr))
}
