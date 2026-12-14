// ABOUTME: CLI subcommand that returns token usage data for a
// ABOUTME: session, syncing on-demand if no server is running.
package main

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/service"
)

const tokenUseResolveMatchLimit = 2

// resolveRawSessionID translates a user-supplied session ID into
// the canonical form stored in sessions.id. Callers may pass
// either a canonical ID ("codex:<uuid>") or a bare raw ID as
// emitted by the underlying agent — including raw IDs that
// themselves contain colons (Kimi: "<project-hash>:<session-uuid>",
// OpenClaw: "<agentId>:<sessionId>", legacy Kiro IDE).
//
// Resolution order (short-circuit only on host-prefixed IDs, which
// are unambiguously remote; any other input — even one that begins
// with a registered prefix — flows through DB and disk probes
// because the first colon-delimited component can legitimately be
// part of a raw ID):
//
//  1. Host-prefixed input -> returned unchanged.
//  2. DB lookup: exact row (if any) sorts ahead of suffix matches
//     in SQL; suffix matches come back in most-recent order. If
//     multiple suffix matches exist without an exact row, the
//     most recent wins and an ambiguity warning is emitted.
//  3. Canonical provider probe: when input begins with a registered
//     agent prefix, strip the prefix and ask that agent's source lookup
//     so a truly canonical-but-unsynced ID still resolves.
//  4. Raw provider probe: ask every file-backed agent plus Devin for a
//     raw-ID source lookup; the first hit yields "<prefix><input>".
//  5. No match anywhere: returned unchanged with known=false.
//
// known reports whether resolution found evidence for the ID.
// When false, the caller should skip on-demand sync because it
// cannot produce meaningful output.
func resolveRawSessionID(
	ctx context.Context,
	database *db.DB,
	agentDirs map[parser.AgentType][]string,
	input string,
) (resolved string, known bool) {
	resolved, known, _ = resolveRawSessionIDWithPolicy(ctx, database, agentDirs, input, false)
	return resolved, known
}

func resolveRawSessionIDForUsage(ctx context.Context, database *db.DB, agentDirs map[parser.AgentType][]string, input string) (string, bool, error) {
	return resolveRawSessionIDWithPolicy(ctx, database, agentDirs, input, true)
}

func resolveRawSessionIDWithPolicy(ctx context.Context, database *db.DB, agentDirs map[parser.AgentType][]string, input string, rejectAmbiguity bool) (resolved string, known bool, resultErr error) {
	if host, _ := parser.StripHostPrefix(input); host != "" {
		return input, true, nil
	}
	limit := tokenUseResolveMatchLimit
	if rejectAmbiguity {
		limit = db.MaxSessionLimit
	}
	matches, err := database.FindSessionIDsByRawSuffix(ctx, input, limit)
	if rejectAmbiguity && err == nil {
		if ids := ambiguousProviderIDs(input, matches); len(ids) > 1 {
			return "", false, ambiguousSessionIDError(input, ids)
		}
	}
	if err != nil {
		fmt.Fprintf(os.Stderr,
			"warning: session id lookup failed: %v\n", err)
	}
	if len(matches) > 0 {
		if matches[0] == input {
			return input, true, nil
		}
		if len(matches) > 1 {
			fmt.Fprintf(os.Stderr,
				"warning: ambiguous session id %q matches "+
					"multiple sessions, using most recent (%s)\n",
				input, matches[0],
			)
		}
		return matches[0], true, nil
	}

	// An archive-only database resolves IDs from its stored history. A mode
	// lookup failure also leaves receiving-host sources untouched.
	if err := database.RequireSourceSync(ctx); err != nil {
		return input, false, nil
	}

	// Canonical disk probe: if the input starts with a known
	// agent prefix, trust that interpretation first and strip
	// before resolving the source (which rejects IDs with
	// colons via IsValidSessionID).
	for _, def := range parser.Registry {
		if def.IDPrefix == "" ||
			!agentHasDiskSourceLookup(def) {
			continue
		}
		if !strings.HasPrefix(input, def.IDPrefix) {
			continue
		}
		bareID := strings.TrimPrefix(input, def.IDPrefix)
		for _, dir := range agentDirs[def.Type] {
			if findAgentSourceFile(ctx, def, dir, bareID) != "" {
				return input, true, nil
			}
		}
	}

	// Raw disk probe: treat input as a raw agent ID. Agents
	// whose raw IDs cannot contain ':' (most of them) reject
	// the input via IsValidSessionID; agents that accept
	// colon-bearing raw IDs (Kimi, OpenClaw, Kiro IDE) may
	// match.
	for _, def := range parser.Registry {
		if !agentHasDiskSourceLookup(def) {
			continue
		}
		for _, dir := range agentDirs[def.Type] {
			if findAgentSourceFile(ctx, def, dir, input) != "" {
				return def.IDPrefix + input, true, nil
			}
		}
	}

	return input, false, nil
}

// agentHasDiskSourceLookup reports whether a provider-authoritative session
// source can be located by raw ID through the provider facade's FindSource path.
func agentHasDiskSourceLookup(def parser.AgentDef) bool {
	if parser.ProviderMigrationModes()[def.Type] !=
		parser.ProviderMigrationProviderAuthoritative {
		return false
	}
	factory, ok := parser.ProviderFactoryByType(def.Type)
	if !ok {
		return false
	}
	return factory.Capabilities().Source.FindSource ==
		parser.CapabilitySupported
}

// findAgentSourceFile resolves a raw agent session ID to an on-disk source path
// under dir via the provider's FindSource (RawSessionID lookup). Returns ""
// when no source resolves or the agent has no on-disk lookup.
func findAgentSourceFile(ctx context.Context, def parser.AgentDef, dir, rawID string) string {
	factory, ok := parser.ProviderFactoryByType(def.Type)
	if !ok {
		return ""
	}
	provider := factory.NewProvider(parser.ProviderConfig{Roots: []string{dir}})
	source, found, err := provider.FindSource(
		ctx,
		parser.FindSourceRequest{RawSessionID: rawID},
	)
	if err != nil || !found {
		return ""
	}
	if path, ok := providerSourcePath(source); ok {
		return path
	}
	return ""
}

// providerSourcePath extracts the on-disk path a provider SourceRef points to,
// preferring the display path and falling back to the fingerprint key or key.
func providerSourcePath(source parser.SourceRef) (string, bool) {
	for _, candidate := range []string{
		source.DisplayPath,
		source.FingerprintKey,
		source.Key,
	} {
		if candidate != "" {
			return candidate, true
		}
	}
	return "", false
}

// usageExitCode classifies a usage document into an exit code: 2 when
// the session is not in the DB, 0 when it reports token data, cost, or
// plan usage figures, 3 when the session exists but has none of them.
// Cost-only sessions (e.g. Hermes) and plan-only codex-cloud sessions
// return 0 so callers do not discard what is printed.
func usageExitCode(out *sessionUsageOutput) int {
	if out == nil {
		return tokenUseExitNotFound
	}
	if out.HasTokenData || out.HasCost || hasPlanFigures(out.Plan) {
		return tokenUseExitOK
	}
	return tokenUseExitNoTokenData
}

// sessionUsageOutput is the JSON shape emitted by `session usage`
// and the deprecated `token-use`. It is a strict superset of the
// historical token-use output (same fields, plus cost). The shape
// is experimental and may change. The usage document itself is the
// shared service.SessionUsageReport that the MCP get_session_usage
// tool also returns.
type sessionUsageOutput struct {
	service.SessionUsageReport
	ServerRunning     bool `json:"server_running"`
	RefreshIncomplete bool `json:"refresh_incomplete,omitzero"`
	WaitIncomplete    bool `json:"wait_incomplete,omitzero"`
}

// startupWaitTimeout is how long CLI subcommands wait for a
// starting server to become ready before falling back to
// on-demand sync or direct DB access.
const startupWaitTimeout = 30 * time.Second

func runTokenUse(cmd *cobra.Command, args []string) error {
	if len(args) != 1 {
		return withCLIHint(withExitCode(
			errors.New("usage: agentsview token-use <session-id>"), tokenUseExitErr,
		), "Run `agentsview token-use --help` for usage.")
	}
	fmt.Fprintln(cmd.ErrOrStderr(),
		"note: 'token-use' is deprecated; use 'agentsview session usage <id> --json' instead")

	out, code, err := sessionUsageData(cmd.Context(), args[0])
	if err != nil {
		return withExitCode(err, tokenUseExitErr)
	}
	if out != nil {
		enc := jsontext.NewEncoder(cmd.OutOrStdout(), jsontext.WithIndent("  "))
		if encErr := json.MarshalEncode(enc, out); encErr != nil {
			return withExitCode(encErr, tokenUseExitErr)
		}
	}
	return sessionUsageExitError(args[0], code)
}

func sessionUsageData(ctx context.Context, sessionID string) (*sessionUsageOutput, int, error) {
	appCfg, err := config.LoadMinimalFor(config.ScopeLocal)
	if err != nil {
		return nil, tokenUseExitErr, fmt.Errorf("loading config: %w", err)
	}

	if err := os.MkdirAll(appCfg.DataDir, 0o755); err != nil {
		return nil, tokenUseExitErr,
			fmt.Errorf("creating data dir: %w", err)
	}

	backend, cleanup, err := resolveArchiveQueryBackendWithConfig(
		ctx,
		appCfg,
		archiveQueryPolicy{
			AutoStart:            true,
			SkipInitialSync:      true,
			ReadOnlyDaemon:       archiveQueryUseReadOnlyDaemon,
			DirectReadOnlyAction: "refresh session usage directly",
		},
	)
	if err != nil {
		return nil, tokenUseExitErr, err
	}
	defer closeArchiveQueryBackend(cleanup)
	return backend.SessionUsage(ctx, sessionUsageQuery{SessionID: sessionID})
}
