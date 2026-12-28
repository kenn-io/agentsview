package main

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"go.kenn.io/agentsview/internal/archivedb"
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
	DB  *archivedb.DB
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

	saved, err := p.savedSessions(ctx, cfg.Filter)
	if err != nil {
		return err
	}
	candidates, err = p.recheckCandidates(ctx, &cfg.Filter, candidates, saved)
	if err != nil {
		return err
	}
	if len(candidates) == 0 && len(cfg.Filter.KeepIDs) > 0 {
		fmt.Fprintln(p.Out, "No sessions to delete: every match is being kept.")
		return nil
	}
	if len(candidates) == 0 {
		fmt.Fprintln(p.Out,
			"No sessions to delete: none match the filters, or every match has child sessions that don't or is a subagent of a session being kept.")
		return nil
	}

	shared, err := p.DB.PruneSharedPaths(ctx, candidates)
	if err != nil {
		return fmt.Errorf("checking source files: %w", err)
	}
	removable, err := pruneFilePaths(candidates, shared)
	if err != nil {
		return fmt.Errorf("listing transcript files: %w", err)
	}
	writeSummary(p.Out, candidates, shared)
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

	// The transcript may have changed while the user read the prompt.
	confirmed := len(candidates)
	candidates, err = p.recheckCandidates(ctx, &cfg.Filter, candidates, saved)
	if err != nil {
		return err
	}
	if len(candidates) == 0 {
		fmt.Fprintln(p.Out, "No sessions to delete: every match is being kept.")
		return nil
	}
	if len(candidates) < confirmed {
		shared, err = p.DB.PruneSharedPaths(ctx, candidates)
		if err != nil {
			return fmt.Errorf("checking source files: %w", err)
		}
		selected := make(map[string]bool, len(candidates))
		for _, s := range candidates {
			selected[s.ID] = true
		}
		removable = slices.DeleteFunc(removable, func(f pruneFile) bool {
			return !selected[f.session.ID] || keepSourceFile(*f.session, shared)
		})
	}
	return p.deleteCandidates(ctx, candidates, removable, shared)
}

func checkPruneIDs(ids []string, candidates []db.Session) error {
	if len(ids) > 0 {
		eligible := map[string]bool{}
		for _, s := range candidates {
			eligible[s.ID] = true
		}
		var problems []string
		for _, id := range ids {
			if !eligible[id] {
				problems = append(problems, fmt.Sprintf("%q: not found, or it or a descendant does not match the filters or changed since the last sync", id))
			}
		}
		if len(problems) > 0 {
			return fmt.Errorf("cannot prune requested sessions: %s", strings.Join(problems, "; "))
		}
	}

	return nil
}

func (p *Pruner) deleteCandidates(ctx context.Context, candidates []db.Session, removable []pruneFile, shared map[string]bool) error {
	ids := make([]string, len(candidates))
	for i, s := range candidates {
		ids[i] = s.ID
	}
	deleted, err := p.DB.DeleteSessions(ctx, ids)
	if err != nil {
		return fmt.Errorf("deleting sessions: %w", err)
	}
	filesKept := keptSourceFiles(candidates, shared)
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

func (p *Pruner) savedSessions(ctx context.Context, filter db.PruneFilter) (map[string]bool, error) {
	saved := make(map[string]bool)
	if len(filter.IDs) == 0 {
		stars, err := p.DB.ListStarredSessionIDsForScope(ctx, nil, nil)
		if err != nil {
			return nil, err
		}
		pins, err := p.DB.ListPinnedSessionIDsForScope(ctx, nil, nil)
		if err != nil {
			return nil, err
		}
		for _, id := range append(stars, pins...) {
			saved[id] = true
		}
	}
	return saved, nil
}

func (p *Pruner) recheckCandidates(ctx context.Context, filter *db.PruneFilter, candidates []db.Session, saved map[string]bool) ([]db.Session, error) {
	before := len(filter.KeepIDs)
	kept := 0
	for _, s := range candidates {
		if saved[s.ID] {
			filter.KeepIDs = append(filter.KeepIDs, s.ID)
			kept++
			continue
		}
		if s.FilePath == nil || s.FileMtime == nil || keepSourceFile(s, nil) {
			continue
		}
		info, err := os.Stat(*s.FilePath)
		changed, detail := transcriptChanged(&s, info, err)
		if !changed {
			continue
		}
		fmt.Fprintf(p.Out, "Skipping %s: changed since the last sync or could not be checked (%s).\n", s.ID, detail)
		filter.KeepIDs = append(filter.KeepIDs, s.ID)
	}
	if kept > 0 {
		fmt.Fprintf(p.Out, "Keeping %d session%s with a star or pinned messages, plus any parent sessions and subagents.\n", kept, pluralSuffix(kept))
	}
	if len(filter.KeepIDs) > before {
		if len(filter.KeepIDs) > before+kept && !slices.ContainsFunc(filter.KeepIDs[:before], func(id string) bool { return !saved[id] }) {
			fmt.Fprintln(p.Out, "To prune skipped sessions, restore any in the trash, then run `AGENTSVIEW_NO_DAEMON=1 agentsview source sync --full`.")
		}
		// Reapply the same ancestor and subagent protections as the original selection.
		var err error
		candidates, err = p.DB.FindPruneCandidates(ctx, *filter)
		if err != nil {
			return nil, fmt.Errorf("finding unchanged candidates: %w", err)
		}
	}
	return candidates, checkPruneIDs(filter.IDs, candidates)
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

func writeSummary(w io.Writer, sessions []db.Session, shared map[string]bool) {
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
		fmt.Fprintf(w, "  %s %d\n", padCell(proj, 40), count)
	}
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

func transcriptChanged(s *db.Session, info os.FileInfo, err error) (bool, string) {
	if err != nil && !os.IsNotExist(err) {
		return true, err.Error()
	}
	if s.FileMtime == nil || (info != nil && info.ModTime().UnixNano() > *s.FileMtime) {
		return s.FileMtime != nil, *s.FilePath
	}
	companion, err := companionChangedSince(parser.AgentType(s.Agent), *s.FilePath, *s.FileMtime)
	if err != nil || companion != "" {
		return true, cmp.Or(companion, fmt.Sprint(err))
	}
	wal, err := os.Stat(*s.FilePath + "-wal")
	if err != nil {
		return !os.IsNotExist(err), err.Error()
	}
	return parser.SQLiteWALInfoHasFrames(wal) && wal.ModTime().UnixNano() > *s.FileMtime, *s.FilePath
}

// companionChangedSince reports the first file of providers.SessionCompanionFiles that
// changed after mtime, the time that sync stored for the session. That time is
// the newest of all files that sync reads, so the copies that it does not read
// are left out here.
func companionChangedSince(agent parser.AgentType, storedPath string, mtime int64) (string, error) {
	files, err := providers.SessionCompanionFiles(agent, storedPath)
	if err != nil {
		return "", err
	}
	for _, path := range files {
		name := filepath.Base(path)
		if filepath.Ext(name) == ".sqlite-shm" || filepath.Base(filepath.Dir(path)) == "compaction_checkpoints" ||
			(agent == parser.AgentRooCode && name == "api_conversation_history.json") {
			continue
		}
		info, err := os.Stat(path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return "", err
		}
		if filepath.Ext(name) == ".sqlite-wal" && !parser.SQLiteWALInfoHasFrames(info) {
			continue
		}
		if info.ModTime().UnixNano() > mtime {
			return path, nil
		}
	}
	return "", nil
}

// pruneFile is a file to delete with a session: the stored transcript or a file
// beside it that holds part of the same conversation.
type pruneFile struct {
	session *db.Session
	path    string
}

func pruneFilePaths(sessions []db.Session, shared map[string]bool) ([]pruneFile, error) {
	var files []pruneFile
	seen := map[string]bool{}
	for i := range sessions {
		s := &sessions[i]
		if s.FilePath == nil {
			continue
		}
		path := *s.FilePath
		if seen[path] || keepSourceFile(*s, shared) {
			continue
		}
		seen[path] = true
		companions, err := providers.SessionCompanionFiles(parser.AgentType(s.Agent), path)
		if err != nil {
			return nil, err
		}
		// The stored path goes last, so the session directory is empty and
		// can be removed with it.
		for _, file := range append(companions, path) {
			info, err := os.Stat(file)
			if err != nil {
				if !os.IsNotExist(err) {
					log.Printf("warning: inspecting %s: %v", file, err)
				}
				continue
			}
			if info.Mode().IsRegular() {
				files = append(files, pruneFile{session: s, path: file})
			}
		}
	}
	return files, nil
}

func deleteFiles(files []pruneFile) (int, int64) {
	var removed int
	var reclaimed int64

	// A changed transcript keeps every file of its session.
	changed := map[*db.Session]bool{}
	for _, file := range files {
		s, path := file.session, file.path
		if _, checked := changed[s]; !checked {
			info, err := os.Stat(*s.FilePath)
			changed[s], _ = transcriptChanged(s, info, err)
		}
		info, err := os.Stat(path)
		if err != nil || !info.Mode().IsRegular() || changed[s] {
			log.Printf("warning: did not delete %s: it changed or became unavailable during pruning", path)
			continue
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
		reclaimed += info.Size()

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
