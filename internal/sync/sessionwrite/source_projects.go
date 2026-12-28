package sessionwrite

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/parser"
)

// skipSourceProjectProbe reports whether pw's working directory must not be
// stat-ed to decide whether its source project is still available. Remote and
// unverified sessions describe another machine's paths, automounter namespaces
// wake automountd, and macOS TCC-protected locations raise a consent prompt.
// Skipping leaves the stored project untouched, which is what an unreachable
// working directory would produce anyway.
func (w *Writer) skipSourceProjectProbe(pw *PendingWrite) bool {
	if w.DisableProjectDiscovery {
		return true
	}
	sess := &pw.Sess
	cwd := sourceProjectPreservationCwd(*pw)
	if sess.ID == "" || cwd == "" || pw.sourceIdentityUnverified {
		return true
	}
	if !w.isLocalMachineAttribution(sess.Machine) ||
		!SafeLocalAbsolutePath(cwd) {
		return true
	}
	if export.IsAutomountNamespacePath(runtime.GOOS, filepath.Clean(cwd)) {
		return true
	}
	return !w.MayProbeLocalPath(cwd)
}

func sourceProjectPreservationCwd(pw PendingWrite) string {
	if pw.SourceCwdResolution.State == parser.SourceCwdUnavailable &&
		pw.SourceCwdStoredOK && pw.SourceCwdStored != "" {
		return pw.SourceCwdStored
	}
	return pw.Sess.Cwd
}

// PreserveUnavailableSourceProjects keeps the archived project of sessions whose
// working folder no longer exists.
func (w *Writer) PreserveUnavailableSourceProjects(
	ctx context.Context,
	batch []PendingWrite,
) ([]PendingWrite, error) {
	indexes := make(map[string][]int)
	ids := make([]string, 0, len(batch))
	for i := range batch {
		if batch[i].SourceReserved || batch[i].sourceProjectResolved || batch[i].Sess.RecordedProject {
			continue
		}
		sess := batch[i].Sess
		preservationCwd := sourceProjectPreservationCwd(batch[i])
		if w.skipSourceProjectProbe(&batch[i]) {
			batch[i].sourceProjectResolved = true
			continue
		}
		stat := w.Stat
		if stat == nil {
			stat = os.Stat
		}
		if batch[i].SourceCwdResolution.State != parser.SourceCwdUnavailable {
			if _, err := stat(preservationCwd); err == nil && sess.Project != "" {
				batch[i].sourceProjectResolved = true
				continue
			}
		}
		storedID := ApplyIDPrefixToID(w.IDPrefix, sess.ID)
		if _, exists := indexes[storedID]; !exists {
			ids = append(ids, storedID)
		}
		indexes[storedID] = append(indexes[storedID], i)
	}
	if len(ids) == 0 {
		return batch, nil
	}

	snapshots, err := w.HistoryDB().ListSessionProjectIdentitySnapshotsByID(
		ctx, ids,
	)
	if err != nil {
		return batch, fmt.Errorf(
			"load unavailable-cwd project identity snapshots: %w", err,
		)
	}
	for _, matchingIndexes := range indexes {
		for _, i := range matchingIndexes {
			batch[i].sourceProjectResolved = true
		}
	}
	for id, snapshot := range snapshots {
		hasRemote := snapshot.RemoteResolution == export.ProjectResolutionResolved && snapshot.GitRemote != ""
		hasCheckout := snapshot.WorktreeRelationship == export.WorktreeMain || snapshot.WorktreeRelationship == export.WorktreeLinked
		if snapshot.Project == "" {
			continue
		}
		for _, i := range indexes[id] {
			sess := &batch[i].Sess
			cwd := sourceProjectPreservationCwd(batch[i])
			if !w.sameLocalMachineAttribution(snapshot.Machine, sess.Machine) ||
				!w.snapshotRootContainsCwd(snapshot.RootPath, cwd) {
				continue
			}
			if !hasRemote && !hasCheckout && snapshot.Project != parser.ExtractProjectFromCwdWithBranchContext(
				parser.WithoutFilesystemProjectDiscovery(ctx), cwd, sess.GitBranch,
			) {
				continue
			}
			sess.Project = snapshot.Project
		}
	}
	return batch, nil
}

// MayProbeLocalPath reports whether passive discovery may touch p on disk.
// Working directories inside macOS TCC-protected locations stay untouched
// unless the user set scan_protected_paths, so importing an archive cannot
// raise consent prompts for Documents, Downloads, or a cloud-provider folder.
// Automounter namespaces stay untouched regardless of the opt-in: consenting
// to consent prompts is not consenting to waking automountd. The check
// follows symlinks, so a path that merely links into either kind of location
// is refused before Stat or EvalSymlinks can enter it.
func (w *Writer) MayProbeLocalPath(p string) bool {
	switch export.ClassifyLocalPathProbe(
		w.Goos, w.HomeDir, p, w.ScanProtectedPaths,
	) {
	case export.LocalPathProbeAutomountNamespace:
		return false
	case export.LocalPathProbeProtectedUserData:
		return w.ScanProtectedPaths
	case export.LocalPathProbeSafe:
		return true
	}
	return true
}

// isLocalMachineAttribution recognizes empty and the legacy "local" sentinel
// as this machine without rewriting the immutable stored value.
func (w *Writer) isLocalMachineAttribution(machine string) bool {
	return machine == "" || machine == "local" || machine == w.Machine
}

func (w *Writer) sameLocalMachineAttribution(left, right string) bool {
	return left == right ||
		(w.isLocalMachineAttribution(left) && w.isLocalMachineAttribution(right))
}

// snapshotRootContainsCwd reports whether the durable snapshot's root
// contains the session cwd. The cwd was vetted by skipSourceProjectProbe,
// but the snapshot root is stored data that can predate protected-path
// gating and name a guarded folder; resolving its symlinks would walk
// inside it, so a refused root falls back to lexical containment.
func (w *Writer) snapshotRootContainsCwd(root, cwd string) bool {
	if !w.MayProbeLocalPath(root) {
		return lexicalPathContains(root, cwd)
	}
	return pathContains(root, cwd)
}

func pathContains(root, path string) bool {
	root = resolveExistingPathPrefix(root)
	path = resolveExistingPathPrefix(path)
	return lexicalPathContains(root, path)
}

func lexicalPathContains(root, path string) bool {
	rel, err := filepath.Rel(filepath.Clean(root), filepath.Clean(path))
	if err != nil {
		return false
	}
	return rel == "." ||
		(rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

// evalSymlinks is indirected through a var so tests can assert prefix
// resolution never walks a refused root. Production code always uses
// filepath.EvalSymlinks via this binding.
var evalSymlinks = filepath.EvalSymlinks

func resolveExistingPathPrefix(path string) string {
	cleaned := filepath.Clean(path)
	current := cleaned
	var missingTail []string
	for {
		if resolved, err := evalSymlinks(current); err == nil {
			for _, v := range slices.Backward(missingTail) {
				resolved = filepath.Join(resolved, v)
			}
			return filepath.Clean(resolved)
		}
		parent := filepath.Dir(current)
		if parent == current {
			return cleaned
		}
		missingTail = append(missingTail, filepath.Base(current))
		current = parent
	}
}
