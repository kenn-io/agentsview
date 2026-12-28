// Package cli holds what the agentsview commands share: errors with recovery
// advice and exit codes, common flags, terminal output, and loading of the
// configuration. The commands themselves live in the packages below it and in
// cmd/agentsview.
package cli

import (
	"errors"
	"io"
)

// ExitError is an error that sets the exit code of the process. A silent one
// was already reported.
type ExitError struct {
	Code   int
	err    error
	Silent bool
}

func (e *ExitError) Error() string {
	return e.err.Error()
}

func (e *ExitError) Unwrap() error {
	return e.err
}

// WithExitCode makes the process exit with code when err ends the command.
func WithExitCode(err error, code int) error {
	if err == nil {
		return nil
	}
	return &ExitError{Code: code, err: err}
}

// WithSilentExitCode is WithExitCode for an error that the command has already
// reported.
func WithSilentExitCode(err error, code int) error {
	if err == nil {
		return nil
	}
	return &ExitError{Code: code, err: err, Silent: true}
}

// ExitCode returns the exit code for a failed command.
func ExitCode(err error) int {
	if exitErr, ok := errors.AsType[*ExitError](err); ok {
		return exitErr.Code
	}
	if diagnostic, ok := errors.AsType[*DiagnosticError](err); ok && diagnostic.code != 0 {
		return diagnostic.code
	}
	return 1
}

// IsSilentExit reports whether the command has already reported err.
func IsSilentExit(err error) bool {
	exitErr, hasExitErr := errors.AsType[*ExitError](err)
	if !hasExitErr || exitErr == nil {
		return false
	}
	return exitErr.Silent
}

// ReportError prints a failed command's error unless the command already
// reported it, and returns the process exit code.
func ReportError(err error, stderr io.Writer) int {
	if !IsSilentExit(err) {
		WriteDiagnostic(stderr, err)
	}
	return ExitCode(err)
}

// ErrSessionNotFound means that no session has the requested ID.
var ErrSessionNotFound = errors.New("session not found")

// ErrLocalDaemonUnreachable means that a running daemon owns the archive but
// does not answer.
var ErrLocalDaemonUnreachable = errors.New(
	"local daemon owns the SQLite archive but is not responding",
)
