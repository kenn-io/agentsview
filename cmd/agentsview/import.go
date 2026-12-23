package main

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"go.kenn.io/agentsview/internal/apiclient"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/importer"
	"go.kenn.io/agentsview/internal/pathutil"
	"go.kenn.io/agentsview/internal/timeutil"
)

type ImportConfig struct {
	Type    string
	Path    string
	Replace []string
}

func importSessions(ctx context.Context, cfg ImportConfig) error {
	if cfg.Type == "gemini-apps" && len(cfg.Replace) > 0 {
		return importer.ErrGeminiAppsReplace
	}
	expandedPath, err := pathutil.ExpandHome(cfg.Path)
	if err != nil {
		return fmt.Errorf("expanding import path: %w", err)
	}
	cfg.Path = expandedPath

	appCfg, err := config.LoadMinimalFor(config.ScopeLocal)
	if err != nil {
		return fmt.Errorf("loading config: %w", err)
	}

	tr, err := ensureTransportContext(ctx, &appCfg, transportIntentArchiveWrite, 0)
	if err != nil {
		return err
	}
	progress := func(s importer.ImportStats) {
		unit := "conversations"
		if cfg.Type == "gemini-apps" {
			unit = "records"
		}
		fmt.Fprintf(os.Stderr, "\r%d %s processed...", s.Imported+s.Updated+s.Skipped, unit)
	}
	var stats importer.ImportStats
	if useDaemonForSync(tr) {
		stats, err = importViaDaemon(ctx, tr.URL, appCfg.AuthToken, cfg, progress)
	} else {
		database, writeLock, openErr := openWriteDB(ctx, appCfg)
		if openErr != nil {
			return fmt.Errorf("opening database: %w", openErr)
		}
		defer closeWriteDB(database, writeLock)

		if err := database.RequireSourceSync(ctx); err != nil {
			return err
		}

		stats, err = importer.ImportPath(ctx, database, cfg.Type, cfg.Path, filepath.Join(appCfg.DataDir, "assets"), appCfg.InstallationID, timeutil.LocalLocation(), &importer.ImportCallbacks{
			OnProgress: progress,
			OnIndexing: reportImportIndexing,
		}, cfg.Replace...)
	}

	if err != nil {
		if summary := formatImportFailureSummary(stats); summary != "" {
			fmt.Fprint(os.Stderr, summary)
		} else {
			fmt.Fprintln(os.Stderr)
		}
		return fmt.Errorf("import failed: %w", err)
	}

	printImportSummary(stats)

	if stats.Errors > 0 {
		return fmt.Errorf("import completed with %d errors", stats.Errors)
	}
	return nil
}

func reportImportIndexing() { fmt.Fprint(os.Stderr, "\rRebuilding search index...   ") }

// checkServiceImportSource rejects a path the service cannot open: a pipe such
// as /dev/stdin belongs to this command's process.
func checkServiceImportSource(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("cannot access %s: %w", path, err)
	}
	if !info.IsDir() && !info.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file or directory", path)
	}
	return nil
}

// Preserve directory checks like "export.zip/." when the service opens the path.
func absoluteImportPath(path string) (string, error) {
	if err := checkServiceImportSource(path); err != nil {
		return "", err
	}
	if os.PathSeparator == '\\' {
		return filepath.Abs(path)
	}
	if filepath.IsAbs(path) {
		return path, nil
	}
	wd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	wd, err = filepath.EvalSymlinks(wd)
	if err != nil {
		return "", err
	}
	return wd + string(os.PathSeparator) + path, nil
}

func importViaDaemon(ctx context.Context, url, token string, cfg ImportConfig, progress func(importer.ImportStats)) (importer.ImportStats, error) {
	var stats importer.ImportStats
	path, err := absoluteImportPath(cfg.Path)
	if err != nil {
		return stats, err
	}
	api, err := apiclient.NewHTTPClient(url, token, nil)
	if err != nil {
		return stats, err
	}
	response, err := api.PostAPIV1ImportPathStreamWithResponse(ctx, &apiclient.PostAPIV1ImportPathRequestOptions{Body: &apiclient.PostAPIV1ImportPathBody{
		Path: path, TimeZone: importTimeZone(), Type: cfg.Type, Replace: cfg.Replace,
	}})
	if err != nil && (response == nil || response.StatusCode == http.StatusOK) {
		return stats, err
	}
	defer response.HTTPResponse.Body.Close()
	if response.StatusCode != http.StatusOK {
		return stats, errors.New(daemonErrorMessage(response.StatusCode, response.Body))
	}
	result, err := consumeDaemonPushEvents[importer.ImportStats](response.Stream200, func(p importer.ImportStats) { stats = p; progress(p) })
	if err == nil {
		stats = result
	}
	for _, r := range stats.Refusals {
		fmt.Fprintf(os.Stderr, "\rimport: skipping %s: %s\n", r.SessionID, r.Reason)
	}
	return stats, err
}

// importTimeZone returns this process's IANA zone name for the service to use,
// or nil when it has no name to send.
func importTimeZone() *string {
	name := timeutil.LocalLocation().String()
	if name == "Local" {
		return nil
	}
	return &name
}

func printImportSummary(stats importer.ImportStats) {
	fmt.Fprint(os.Stderr, formatImportSummary(stats))
}

func formatImportSummary(stats importer.ImportStats) string {
	var summary strings.Builder
	total := stats.Imported + stats.Updated + stats.Skipped
	fmt.Fprintf(&summary, "\rDone: %d processed", total)
	var parts []string
	if stats.Imported > 0 {
		parts = append(
			parts, fmt.Sprintf("%d new", stats.Imported),
		)
	}
	if stats.Updated > 0 {
		parts = append(
			parts, fmt.Sprintf("%d updated", stats.Updated),
		)
	}
	if stats.Skipped > 0 {
		parts = append(
			parts, fmt.Sprintf("%d skipped", stats.Skipped),
		)
	}
	if len(parts) > 0 {
		fmt.Fprintf(&summary, " (%s)", strings.Join(parts, ", "))
	}
	fmt.Fprintln(&summary)
	if stats.Errors > 0 {
		fmt.Fprintf(&summary, "  %d errors%s\n", stats.Errors, refusalBreakdown(stats.Refusals))
	}
	return summary.String()
}

func formatImportFailureSummary(stats importer.ImportStats) string {
	if stats.Imported+stats.Updated+stats.Skipped+stats.Errors == 0 {
		return ""
	}
	return formatImportSummary(stats)
}

// refusalBreakdown renders refused conversations grouped by reason, e.g. " (2 diverged, 1 transient)".
func refusalBreakdown(refusals []importer.ImportRefusal) string {
	if len(refusals) == 0 {
		return ""
	}
	counts := make(map[importer.RefusalReason]int)
	for _, r := range refusals {
		counts[r.Reason]++
	}
	parts := make([]string, 0, len(counts))
	for _, reason := range slices.Sorted(maps.Keys(counts)) {
		parts = append(parts, fmt.Sprintf("%d %s", counts[reason], reason))
	}
	return " (" + strings.Join(parts, ", ") + ")"
}
