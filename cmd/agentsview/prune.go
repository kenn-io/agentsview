package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/providers"
)

// PruneConfig holds parsed CLI options for the prune command.
type PruneConfig struct {
	Filter db.PruneFilter
	DryRun bool
	Yes    bool
}

// Pruner executes the prune workflow against a database.
type Pruner struct {
	DB  *db.DB
	Out io.Writer
	In  io.Reader
}

// Prune finds matching sessions and deletes them.
func (p *Pruner) Prune(ctx context.Context, cfg PruneConfig) error {
	if !cfg.Filter.HasFilters() {
		return errors.New("at least one filter is required " +
			"(refusing to prune all sessions)",
		)
	}

	candidates, err := p.DB.FindPruneCandidates(ctx, cfg.Filter)
	if err != nil {
		return fmt.Errorf("finding candidates: %w", err)
	}

	if len(cfg.Filter.IDs) > 0 {
		eligible := map[string]bool{}
		for _, s := range candidates {
			eligible[s.ID] = true
		}
		var problems []string
		for _, id := range cfg.Filter.IDs {
			if !eligible[id] {
				problems = append(problems, fmt.Sprintf("%q: not found, or it or a descendant does not match the filters", id))
			}
		}
		if len(problems) > 0 {
			return fmt.Errorf("cannot prune requested sessions: %s", strings.Join(problems, "; "))
		}
	}

	if len(candidates) == 0 {
		fmt.Fprintln(p.Out,
			"No sessions to delete: none match the filters, or every match has child sessions that don't or is a subagent of a session being kept.")
		return nil
	}

	ids := make([]string, len(candidates))
	for i, s := range candidates {
		ids[i] = s.ID
	}
	shared, err := p.DB.PruneSharedPaths(ctx, candidates)
	if err != nil {
		return fmt.Errorf("checking source files: %w", err)
	}
	removable := pruneFilePaths(candidates, shared)
	filesKept := writeSummary(p.Out, candidates, shared)
	if len(cfg.Filter.IDs) > 0 {
		fmt.Fprintln(p.Out, "\nSession IDs:")
		for _, s := range candidates {
			fmt.Fprintln(p.Out, s.ID)
		}
	}

	files := fmt.Sprintf("%d original transcript file%s from disk", len(removable), pluralSuffix(len(removable)))
	if cfg.DryRun {
		fmt.Fprintf(p.Out, "\nPruning would delete %s.\n", files)
		fmt.Fprintln(p.Out, "\nDry run: no changes made.")
		return nil
	}

	if !cfg.Yes {
		msg := fmt.Sprintf(
			"\nDelete %d session%s from the archive and %s?", len(candidates), pluralSuffix(len(candidates)), files,
		)
		if !confirm(p.In, p.Out, msg) {
			fmt.Fprintln(p.Out, "Aborted.")
			return nil
		}
	}

	deleted, err := p.DB.DeleteSessions(ctx, ids)
	if err != nil {
		return fmt.Errorf("deleting sessions: %w", err)
	}

	filesRemoved, bytesReclaimed := deleteFiles(removable)

	fmt.Fprintf(p.Out,
		"\nDeleted %d session%s, removed %d file%s"+
			" (%s reclaimed)",
		deleted, pluralSuffix(deleted), filesRemoved, pluralSuffix(filesRemoved), formatBytes(bytesReclaimed),
	)
	if filesKept > 0 {
		writeKeptFiles(p.Out, "left", filesKept)
	}
	fmt.Fprintln(p.Out)
	return nil
}

func confirm(r io.Reader, w io.Writer, msg string) bool {
	return confirmScanned(bufio.NewScanner(r), w, msg)
}

func confirmScanned(scanner *bufio.Scanner, w io.Writer, msg string) bool {
	fmt.Fprintf(w, "%s [y/N] ", msg)
	scanner.Scan()
	ans := strings.ToLower(strings.TrimSpace(scanner.Text()))
	return ans == "y" || ans == "yes"
}

func writeSummary(w io.Writer, sessions []db.Session, shared map[string]bool) int {
	var totalSize int64
	trashed := 0
	byProject := map[string]int{}
	var projects []string
	for _, s := range sessions {
		if byProject[s.Project] == 0 {
			projects = append(projects, s.Project)
		}
		byProject[s.Project]++
		if s.DeletedAt != nil {
			trashed++
		}
		if keepSourceFile(s, shared) {
			continue
		}
		if s.FileSize != nil {
			totalSize += *s.FileSize
		}
	}

	sort.Strings(projects)

	fmt.Fprintf(w,
		"Found %d session%s (%s on disk)",
		len(sessions), pluralSuffix(len(sessions)), formatBytes(totalSize),
	)
	if trashed > 0 {
		fmt.Fprintf(w, ", %d in trash", trashed)
	}
	kept := keptSourceFiles(sessions, shared)
	if kept > 0 {
		writeKeptFiles(w, "will leave", kept)
	}
	fmt.Fprintln(w)
	fmt.Fprintln(w, "\nBy project:")
	for _, proj := range projects {
		count := byProject[proj]
		fmt.Fprintf(w, "  %-40s %d\n", proj, count)
	}
	return kept
}

func writeKeptFiles(w io.Writer, verb string, count int) {
	fmt.Fprintf(w, ", %s %d source file%s in place", verb, count, pluralSuffix(count))
}

func keepSourceFile(s db.Session, shared map[string]bool) bool {
	return s.FilePath != nil && (shared[*s.FilePath] || providers.OwnsAppStore(parser.AgentType(s.Agent), *s.FilePath))
}

func keptSourceFiles(sessions []db.Session, shared map[string]bool) int {
	kept := map[string]struct{}{}
	for _, s := range sessions {
		if !keepSourceFile(s, shared) {
			continue
		}
		path := parser.ResolveSourceFilePath(*s.FilePath)
		kept[path] = struct{}{}
	}
	count := 0
	for path := range kept {
		if _, err := os.Stat(path); err == nil {
			count++
		}
	}
	return count
}

func pruneFilePaths(sessions []db.Session, shared map[string]bool) []string {
	var paths []string
	seen := map[string]bool{}
	for _, s := range sessions {
		if s.FilePath == nil {
			continue
		}
		path := *s.FilePath
		if seen[path] || keepSourceFile(s, shared) {
			continue
		}
		seen[path] = true
		info, err := os.Stat(path)
		if err != nil {
			if !os.IsNotExist(err) {
				log.Printf("warning: inspecting %s: %v", path, err)
			}
			continue
		}
		if !info.Mode().IsRegular() {
			continue
		}
		paths = append(paths, path)
	}
	return paths
}

func deleteFiles(paths []string) (int, int64) {
	removed := 0
	var reclaimed int64

	for _, path := range paths {
		info, err := os.Stat(path)
		size := int64(0)
		if err == nil {
			size = info.Size()
		}

		if err := os.Remove(path); err != nil {
			if !os.IsNotExist(err) {
				log.Printf(
					"warning: removing %s: %v", path, err,
				)
			}
			continue
		}
		removed++
		reclaimed += size

		// Remove parent directory if empty (session subdirs).
		dir := filepath.Dir(path)
		entries, err := os.ReadDir(dir)
		if err == nil && len(entries) == 0 {
			_ = os.Remove(dir)
		}
	}
	return removed, reclaimed
}

func formatBytes(b int64) string {
	switch {
	case b >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(b)/(1<<30))
	case b >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(b)/(1<<20))
	case b >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(b)/(1<<10))
	default:
		return fmt.Sprintf("%d B", b)
	}
}

func runPrune(ctx context.Context, cfg PruneConfig) {
	if cfg.Filter.MaxMessages != nil && *cfg.Filter.MaxMessages < 0 {
		fatal("max-messages must be >= 0")
	}
	if !cfg.Filter.HasFilters() {
		fatal("at least one filter is required\nuse --id, --agent, --project, --max-messages, --before, or --first-message")
	}

	appCfg, err := config.LoadMinimalFor(config.ScopeLocal)
	if err != nil {
		fatal("loading config: %v", err)
	}

	database, writeLock, err := openWriteDB(ctx, appCfg)
	if err != nil {
		fatal("opening database: %v", err)
	}

	pruner := &Pruner{
		DB:  database,
		Out: os.Stdout,
		In:  os.Stdin,
	}
	err = pruner.Prune(ctx, cfg)
	closeWriteDB(database, writeLock)
	if err != nil {
		fatal("prune: %v", err)
	}
}
