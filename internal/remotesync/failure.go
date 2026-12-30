package remotesync

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"syscall"

	"go.kenn.io/agentsview/internal/httputil"
)

// Transports outside this package classify their own errors through these
// interfaces; remotesync cannot import them.
type hostAvailabilityError interface {
	error
	HostUnavailable() bool
}

type failureSummaryError interface {
	error
	FailureSummary() string
}

type timeLimitError string

func (e timeLimitError) Error() string          { return string(e) }
func (e timeLimitError) FailureSummary() string { return string(e) }
func (timeLimitError) HostUnavailable() bool    { return false }

// A lock wait can return Canceled at the sync deadline. Expose only the
// deadline so recordOutcome doesn't discard it as a shutdown.
func (timeLimitError) Unwrap() error { return context.DeadlineExceeded }

func syncLimitError(ctx context.Context, err error, summary timeLimitError) error {
	if ctx.Err() == context.DeadlineExceeded &&
		(errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)) &&
		len(cleanupRetriers(err)) == 0 {
		log.Printf("remote sync time limit: %v", err)
		return summary
	}
	return err
}

type remoteRefusalError interface {
	error
	RemoteRefused() bool
}

// isRemoteRefusal reports a remote that understood the request and refused
// it, which prepareMirror answers by retrying a delta as a full archive.
// Temporary and server errors fail the pass so a later pass can retry.
func isRemoteRefusal(err error) bool {
	if status, ok := errors.AsType[*StatusError](err); ok {
		return !httputil.IsTransientStatus(status.Code)
	}
	refusal, ok := errors.AsType[remoteRefusalError](err)
	return ok && refusal.RemoteRefused()
}

// FailureSummary maps a remote sync error to a short,
// actionable message that is safe to surface through the API and
// CLI. Raw errors can embed the full remote URL and response
// bodies, so callers log the raw error locally and hand users this
// summary instead. Unrecognized errors collapse to the generic
// message rather than leaking their text.
func FailureSummary(err error) string {
	const generic = "remote sync failed"
	if err == nil {
		return generic
	}
	if _, ok := errors.AsType[*PendingCleanupError](err); ok {
		return "remote sync blocked: cleanup from an earlier sync " +
			"still owns resources"
	}
	if len(cleanupRetriers(err)) > 0 {
		if cleanup, ok := errors.AsType[*PreparedCleanupError](err); ok && cleanup.primary != nil && !errors.Is(cleanup.primary, context.Canceled) {
			return FailureSummary(cleanup.primary) + "; remote sync cleanup failed"
		}
		return "remote sync cleanup failed"
	}
	if summary, ok := errors.AsType[failureSummaryError](err); ok {
		return summary.FailureSummary()
	}

	if statusErr, ok := errors.AsType[*StatusError](err); ok {
		// statusLabel derives the display text locally from the
		// numeric code: the response status line (and Detail) are
		// remote-controlled and must never reach the summary.
		switch statusErr.Code {
		case 401, 403:
			return fmt.Sprintf(
				"HTTP remote sync failed: remote daemon rejected the "+
					"sync token (%s); the token for this host in "+
					"[[remote_hosts]] must match the remote daemon's "+
					"auth_token", statusLabel(statusErr.Code),
			)
		case 404:
			return fmt.Sprintf(
				"HTTP remote sync failed: remote daemon has no "+
					"remote-sync endpoints (%s); upgrade agentsview on "+
					"the remote host", statusLabel(statusErr.Code),
			)
		case http.StatusUpgradeRequired:
			return "HTTP remote sync failed: collector and remote daemon use " +
				"incompatible remote-sync protocol versions; upgrade agentsview " +
				"on both hosts"
		default:
			return "HTTP remote sync failed: remote daemon returned " + statusLabel(statusErr.Code)
		}
	}

	if _, ok := errors.AsType[*IncompatibleProtocolError](err); ok {
		return "HTTP remote sync failed: collector and remote daemon use " +
			"incompatible remote-sync protocol versions; upgrade agentsview " +
			"on both hosts"
	}

	if isAnyErrno(err, connRefusedErrnos) {
		return "HTTP remote sync failed: connection refused; check " +
			"that the remote daemon is running and bound to a " +
			"reachable address (serve --host 0.0.0.0 or host in its " +
			"config.toml), and that the url port matches"
	}

	if _, ok := errors.AsType[*net.DNSError](err); ok {
		return "HTTP remote sync failed: cannot resolve the remote " +
			"host name; check the url in this [[remote_hosts]] entry"
	}

	netErr, hasNetErr := errors.AsType[net.Error](err)
	if errors.Is(err, context.DeadlineExceeded) ||
		(hasNetErr && netErr.Timeout()) {
		return "HTTP remote sync failed: connection timed out; check " +
			"that the remote host is reachable and the url is correct"
	}

	if _, networkError := errors.AsType[*net.OpError](err); !networkError && errors.Is(err, fs.ErrPermission) {
		return "remote sync failed: permission denied writing the local archive"
	}
	if errors.Is(err, syscall.ENOSPC) {
		return "remote sync failed: disk is full"
	}
	return generic
}

// IsHostUnavailable reports transport failures that mean the configured
// remote cannot currently be reached. Callers use this to treat optional fleet
// members as absent while preserving authentication, protocol, response, and
// import failures as actionable errors.
func IsHostUnavailable(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	if _, ok := errors.AsType[*PendingCleanupError](err); ok {
		return false
	}
	if _, ok := errors.AsType[interface {
		error
		cleanupRetrier
	}](err); ok {
		return false
	}
	if availability, ok := errors.AsType[hostAvailabilityError](err); ok {
		return availability.HostUnavailable()
	}
	// Private-network names may stop resolving while the network is offline.
	// Treat this like an unreachable host so other sources can still sync.
	if _, ok := errors.AsType[*net.DNSError](err); ok {
		return true
	}
	if errors.Is(err, context.DeadlineExceeded) ||
		isAnyErrno(err, connRefusedErrnos) ||
		isAnyErrno(err, unreachableErrnos) {
		return true
	}
	if errors.Is(err, io.EOF) {
		if _, ok := errors.AsType[*url.Error](err); ok {
			return true
		}
	}
	if errors.Is(err, io.ErrUnexpectedEOF) {
		if _, ok := errors.AsType[*url.Error](err); ok {
			return true
		}
		if _, ok := errors.AsType[*httpBodyReadError](err); ok {
			return true
		}
	}
	netErr, hasNetErr := errors.AsType[net.Error](err)
	if !hasNetErr || netErr == nil {
		return false
	}
	return netErr.Timeout()
}

// connRefusedErrnos and unreachableErrnos are the socket errors that mean
// the remote host cannot be reached. Windows sockets report their own WSA
// codes, which platformConnRefusedErrnos and platformUnreachableErrnos add.
var (
	connRefusedErrnos = append([]error{syscall.ECONNREFUSED}, platformConnRefusedErrnos...)
	unreachableErrnos = append([]error{
		syscall.ECONNRESET,
		syscall.ECONNABORTED,
		syscall.EPIPE,
		syscall.ETIMEDOUT,
		syscall.EHOSTUNREACH,
		syscall.ENETUNREACH,
	}, platformUnreachableErrnos...)
)

// IsConnectionRefused reports whether the remote host refused the
// connection, including the WSA code that Windows sockets report.
func IsConnectionRefused(err error) bool {
	return isAnyErrno(err, connRefusedErrnos)
}

func isAnyErrno(err error, errnos []error) bool {
	for _, errno := range errnos {
		if errors.Is(err, errno) {
			return true
		}
	}
	return false
}

// statusLabel renders an HTTP status for user-facing messages using
// only the locally-known status text for the code, never the
// remote-supplied reason phrase.
func statusLabel(code int) string {
	if text := http.StatusText(code); text != "" {
		return fmt.Sprintf("%d %s", code, text)
	}
	return strconv.Itoa(code)
}
