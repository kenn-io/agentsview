package remotesync

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	syncpkg "go.kenn.io/agentsview/internal/sync"
)

const maxOriginMetadataPaths = 4096

// ErrOriginMetadataTooManyPaths rejects oversized path resolution batches.
var ErrOriginMetadataTooManyPaths = errors.New("too many paths in origin metadata request")

// OriginMetadataRequest asks a remote host for originating-machine project
// identity, worktree attribution, and tool-call repository touch evidence.
type OriginMetadataRequest struct {
	DatabaseID                 string   `json:"database_id,omitempty"`
	AfterSnapshotRevision      int64    `json:"after_snapshot_revision,omitempty"`
	AfterSessionChangeRevision int64    `json:"after_session_change_revision,omitempty"`
	AfterObservationRevision   int64    `json:"after_observation_revision,omitempty"`
	AfterTouchID               int64    `json:"after_touch_id,omitempty"`
	AfterTouchChangeRevision   int64    `json:"after_touch_change_revision,omitempty"`
	Paths                      []string `json:"paths,omitempty"`
}

// OriginMetadataResponse carries originating-machine project identity and
// repository touch evidence back to a collector.
type OriginMetadataResponse struct {
	HasDB                 bool                             `json:"has_db,omitempty"`
	Full                  bool                             `json:"full,omitempty"`
	UsageOnly             bool                             `json:"usage_only,omitempty"`
	DatabaseID            string                           `json:"database_id,omitempty"`
	SnapshotRevision      int64                            `json:"snapshot_revision,omitempty"`
	SessionChangeRevision int64                            `json:"session_change_revision,omitempty"`
	ObservationRevision   int64                            `json:"observation_revision,omitempty"`
	TouchID               int64                            `json:"touch_id,omitempty"`
	TouchChangeRevision   int64                            `json:"touch_change_revision,omitempty"`
	Sessions              []db.RemoteOriginSessionIdentity `json:"sessions,omitempty"`
	SessionDeletes        []string                         `json:"session_deletes,omitempty"`
	PathIdentities        []db.RemoteOriginPathIdentity    `json:"path_identities,omitempty"`
	RepositoryTouches     []db.RemoteOriginRepositoryTouch `json:"repository_touches,omitempty"`
}

// ServeOriginMetadata serves originating-machine identity metadata for cfg.
// When readDB is nil and cfg.DBPath exists on disk, it opens the local SQLite
// archive strictly read-only without creating or migrating it. When req.Paths
// is non-empty, it also resolves live Git and worktree metadata on the local
// filesystem while honoring scan_protected_paths and configured worktree rules.
func ServeOriginMetadata(
	ctx context.Context,
	cfg config.Config,
	readDB *db.DB,
	req OriginMetadataRequest,
) (OriginMetadataResponse, error) {
	if len(req.Paths) > maxOriginMetadataPaths {
		return OriginMetadataResponse{}, fmt.Errorf("%w: %d exceeds %d",
			ErrOriginMetadataTooManyPaths, len(req.Paths), maxOriginMetadataPaths)
	}

	var resp OriginMetadataResponse
	ownedDB := false
	if readDB == nil && strings.TrimSpace(cfg.DBPath) != "" {
		if _, err := os.Stat(cfg.DBPath); err == nil {
			opened, openErr := db.OpenReadOnly(ctx, cfg.DBPath)
			if openErr != nil {
				return OriginMetadataResponse{}, fmt.Errorf("open archive for origin metadata: %w", openErr)
			}
			readDB = opened
			ownedDB = true
		} else if !errors.Is(err, os.ErrNotExist) {
			return OriginMetadataResponse{}, fmt.Errorf("stat archive for origin metadata: %w", err)
		}
	}
	if ownedDB {
		defer func() { _ = readDB.Close() }()
	}

	var worktreeMappings []db.WorktreeProjectMapping
	if readDB != nil {
		resp.HasDB = true
		extraMachines := []string{cfg.InstallationID}
		snap, err := readDB.LoadLocalOriginMetadata(ctx, extraMachines, db.LocalOriginMetadataCursor{
			DatabaseID:                 req.DatabaseID,
			AfterSnapshotRevision:      req.AfterSnapshotRevision,
			AfterSessionChangeRevision: req.AfterSessionChangeRevision,
			AfterObservationRevision:   req.AfterObservationRevision,
			AfterTouchID:               req.AfterTouchID,
			AfterTouchChangeRevision:   req.AfterTouchChangeRevision,
		})
		if err != nil {
			return OriginMetadataResponse{}, err
		}
		resp.Full = snap.Full
		resp.UsageOnly = snap.UsageOnly
		resp.DatabaseID = snap.DatabaseID
		resp.SnapshotRevision = snap.SnapshotRevision
		resp.SessionChangeRevision = snap.SessionChangeRevision
		resp.ObservationRevision = snap.ObservationRevision
		resp.TouchID = snap.TouchID
		resp.TouchChangeRevision = snap.TouchChangeRevision
		resp.Sessions = snap.Sessions
		resp.SessionDeletes = snap.SessionDeletes
		resp.PathIdentities = snap.PathIdentities
		resp.RepositoryTouches = snap.RepositoryTouches

		if len(req.Paths) > 0 {
			machine := strings.TrimSpace(cfg.InstallationID)
			if machine == "" {
				machine = "local"
			}
			if loaded, err := readDB.ListActiveWorktreeProjectMappings(ctx, machine); err == nil {
				worktreeMappings = append(worktreeMappings, loaded...)
			}
		}
	}

	if len(req.Paths) > 0 {
		for _, rule := range cfg.WorktreeMappings {
			worktreeMappings = append(worktreeMappings, db.WorktreeProjectMapping{
				Machine:    "local",
				PathPrefix: rule.PathPrefix,
				Layout:     rule.Layout,
				Project:    rule.Project,
				Pattern:    rule.Pattern,
				Enabled:    true,
			})
		}
		slices.SortStableFunc(worktreeMappings, func(a, b db.WorktreeProjectMapping) int {
			if len(a.PathPrefix) != len(b.PathPrefix) {
				if len(a.PathPrefix) > len(b.PathPrefix) {
					return -1
				}
				return 1
			}
			return strings.Compare(a.PathPrefix, b.PathPrefix)
		})

		seen := make(map[string]struct{}, len(req.Paths))
		byPath := make(map[string]int, len(resp.PathIdentities))
		for i, item := range resp.PathIdentities {
			byPath[item.Path] = i
		}
		for _, rawPath := range req.Paths {
			if err := ctx.Err(); err != nil {
				return OriginMetadataResponse{}, err
			}
			p := strings.TrimSpace(rawPath)
			if p == "" {
				continue
			}
			if _, dup := seen[p]; dup {
				continue
			}
			seen[p] = struct{}{}
			resolved, ok := syncpkg.ResolveLocalPathIdentity(p, cfg.ScanProtectedPaths, worktreeMappings)
			if !ok {
				continue
			}
			if idx, exists := byPath[resolved.Path]; exists {
				resp.PathIdentities[idx] = resolved
			} else {
				byPath[resolved.Path] = len(resp.PathIdentities)
				resp.PathIdentities = append(resp.PathIdentities, resolved)
			}
		}
	}

	return resp, nil
}
