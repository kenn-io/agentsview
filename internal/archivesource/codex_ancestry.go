package archivesource

import (
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/rawsync"
)

// CodexAncestry supplies candidates for an edge from an already verified page.
type CodexAncestry func(context.Context, string, string) ([]string, error)

type acceptedRow struct {
	root, manifestID, configuredRoot, originalRoot, originalPath, sourceKey, boundRoot, boundKey string
	canonical                                                                                    []byte
}

func acceptedSource(identity rawsync.AuthIdentity, row acceptedRow, provider, nativeID, mismatch string) (rawsync.CanonicalManifest, rawsync.Entry, string, error) {
	manifest, err := rawsync.ParseCanonicalManifest(identity, row.manifestID, row.canonical, rawsync.DefaultManifestLimits())
	if err != nil {
		return rawsync.CanonicalManifest{}, rawsync.Entry{}, "", err
	}
	if manifest.Manifest.ConfiguredRootID != row.configuredRoot || manifest.Manifest.SourceKey != row.sourceKey || string(manifest.Manifest.Provider) != provider {
		return rawsync.CanonicalManifest{}, rawsync.Entry{}, "", errors.New(mismatch)
	}
	bound, primary, err := snapshotPrimaryPath(row.sourceKey, row.originalPath, row.originalRoot, nativeID, manifest.Manifest.Entries)
	return manifest, bound, primary, err
}

func acceptedCodexSources(ctx context.Context, conn catalogQuery, identity rawsync.AuthIdentity, key string) (_ []acceptedRow, retErr error) {
	sourceKey := parser.CodexSourceKey(parser.AgentCodex, key)
	rows, err := conn.QueryContext(ctx, `SELECT s.root_id,s.manifest_id,r.configured_root_id,r.original_path,s.original_path,s.canonical_json,COALESCE(b.root_id,''),COALESCE(b.source_key,'') FROM raw_archive_sources s JOIN raw_archive_roots r ON r.id=s.root_id LEFT JOIN raw_archive_sessions b ON b.device_id=r.device_id AND b.provider=r.provider AND b.parser_id=? WHERE r.device_id=? AND r.provider=? AND s.source_key=? ORDER BY s.manifest_id`, "codex:"+key, identity.DeviceID, "codex", sourceKey)
	if err != nil {
		return nil, err
	}
	defer func() { retErr = errors.Join(retErr, rows.Close()) }()
	var result []acceptedRow
	for rows.Next() {
		row := acceptedRow{sourceKey: sourceKey}
		if err := rows.Scan(&row.root, &row.manifestID, &row.configuredRoot, &row.originalRoot, &row.originalPath, &row.canonical, &row.boundRoot, &row.boundKey); err != nil {
			return nil, err
		}
		result = append(result, row)
	}
	return result, rows.Err()
}

func pickAncestorSource(identity rawsync.AuthIdentity, parent rawsync.Entry, key string, rows []acceptedRow) (rawsync.CanonicalManifest, bool, error) {
	var selected rawsync.CanonicalManifest
	found := false
	for _, row := range rows {
		bound := row.boundRoot != "" || row.boundKey != ""
		if bound && (row.root != row.boundRoot || row.sourceKey != row.boundKey) {
			continue
		}
		manifest, primary, _, err := acceptedSource(identity, row, "codex", "codex:"+key, "snapshot source mismatch")
		if err != nil {
			return rawsync.CanonicalManifest{}, false, err
		}
		if primary.Length != parent.Length || !slices.Equal(primary.Objects, parent.Objects) {
			if bound {
				return rawsync.CanonicalManifest{}, false, errors.New("saved transcript does not match snapshot")
			}
			continue
		}
		if found {
			return rawsync.CanonicalManifest{}, false, fmt.Errorf("ambiguous Codex rollout %s", strings.TrimPrefix(key, parser.CodexThreadIDFromSessionKey(key)+"_"))
		}
		selected, found = manifest, true
	}
	return selected, found, nil
}

func codexAncestorEntries(manifest rawsync.CanonicalManifest, rollout string, byPath map[string]rawsync.Entry) ([]string, error) {
	var wanted []rawsync.Entry
	for _, entry := range manifest.Manifest.Entries {
		key := parser.CodexSessionUUIDFromFilename(path.Base(entry.Path))
		if key != "" && strings.TrimPrefix(key, parser.CodexThreadIDFromSessionKey(key)+"_") == rollout {
			wanted = append(wanted, entry)
		}
	}
	scratch := make(map[string]rawsync.Entry)
	names := codexCompanions(wanted, nil, scratch)
	for i, name := range names {
		token := "\x00" + manifest.ManifestID + "/" + name
		if _, taken := byPath[token]; taken {
			return nil, fmt.Errorf("ambiguous Codex rollout %s", rollout)
		}
		byPath[token], names[i] = scratch[name], token
	}
	return names, nil
}

func codexSnapshotPathArchived(originalRoot, rel string) bool {
	root := strings.TrimRight(strings.ReplaceAll(originalRoot, `\`, "/"), "/")
	rel = strings.ReplaceAll(rel, `\`, "/")
	return path.Base(root) == "archived_sessions" || strings.HasPrefix(rel, "archived_sessions/")
}

// codexSnapshotEntryArchived reports whether a snapshot manifest entry came
// solely from archived_sessions storage on this device. External replay-parent
// companions are stored under synthetic replay-parent-N/ paths in the child
// manifest, so we also look up their captured object identity in
// raw_archive_files.
func codexSnapshotEntryArchived(ctx context.Context, conn catalogQuery, deviceID, originalRoot string, entry rawsync.Entry) (_ bool, retErr error) {
	rel := strings.ReplaceAll(entry.Path, `\`, "/")
	if strings.HasPrefix(rel, "archived_sessions/") {
		return true, nil
	}
	if len(entry.Objects) == 1 {
		ref := entry.Objects[0]
		rows, err := conn.QueryContext(ctx, `SELECT r.original_path,f.path FROM raw_archive_files f JOIN raw_archive_roots r ON r.id=f.root_id WHERE r.device_id=? AND r.provider=? AND f.sha256=? AND f.size=?`, deviceID, "codex", ref.SHA256, ref.Length)
		if err != nil {
			return false, err
		}
		defer func() { retErr = errors.Join(retErr, rows.Close()) }()
		sawArchived := false
		for rows.Next() {
			var rootPath, relPath string
			if err := rows.Scan(&rootPath, &relPath); err != nil {
				return false, err
			}
			if !codexSnapshotPathArchived(rootPath, relPath) {
				return false, nil
			}
			sawArchived = true
		}
		if err := rows.Err(); err != nil {
			return false, err
		}
		if sawArchived {
			return true, nil
		}
	}
	return !strings.HasPrefix(rel, "replay-parent-") && codexSnapshotPathArchived(originalRoot, rel), nil
}

func codexAncestry(conn catalogQuery, identity rawsync.AuthIdentity, byPath map[string]rawsync.Entry, archived map[string]bool) CodexAncestry {
	return func(ctx context.Context, from, rollout string) ([]string, error) {
		parent, ok := byPath[from]
		if !ok {
			return nil, nil
		}
		return codexAncestorWalk(ctx, conn, identity, parent, rollout, byPath, archived)
	}
}

func acceptedCodexRolloutSources(ctx context.Context, conn catalogQuery, identity rawsync.AuthIdentity, rollout string) (_ []acceptedRow, retErr error) {
	sourceKey := parser.CodexSourceKey(parser.AgentCodex, rollout)
	suffix := "_" + rollout
	rows, err := conn.QueryContext(ctx, `SELECT s.root_id,s.manifest_id,r.configured_root_id,r.original_path,s.original_path,s.source_key,s.canonical_json,COALESCE(b.root_id,''),COALESCE(b.source_key,'') FROM raw_archive_sources s JOIN raw_archive_roots r ON r.id=s.root_id LEFT JOIN raw_archive_sessions b ON b.device_id=r.device_id AND b.provider=r.provider AND b.parser_id=s.source_key WHERE r.device_id=? AND r.provider=? AND (s.source_key=? OR (substr(s.source_key,1,6)='codex:' AND substr(s.source_key,-length(?))=?)) ORDER BY s.manifest_id`, identity.DeviceID, "codex", sourceKey, suffix, suffix)
	if err != nil {
		return nil, err
	}
	defer func() { retErr = errors.Join(retErr, rows.Close()) }()
	var result []acceptedRow
	for rows.Next() {
		var row acceptedRow
		if err := rows.Scan(&row.root, &row.manifestID, &row.configuredRoot, &row.originalRoot, &row.originalPath, &row.sourceKey, &row.canonical, &row.boundRoot, &row.boundKey); err != nil {
			return nil, err
		}
		result = append(result, row)
	}
	return result, rows.Err()
}

func pickDirectAncestorSource(identity rawsync.AuthIdentity, rollout string, rows []acceptedRow) (rawsync.CanonicalManifest, rawsync.Entry, bool, error) {
	var selected rawsync.CanonicalManifest
	var selectedEntry rawsync.Entry
	found := false
	for _, row := range rows {
		key, ok := strings.CutPrefix(row.sourceKey, "codex:")
		if !ok || strings.TrimPrefix(key, parser.CodexThreadIDFromSessionKey(key)+"_") != rollout {
			continue
		}
		bound := row.boundRoot != "" || row.boundKey != ""
		if bound && (row.root != row.boundRoot || row.sourceKey != row.boundKey) {
			continue
		}
		manifest, primary, _, err := acceptedSource(identity, row, "codex", row.sourceKey, "snapshot source mismatch")
		if err != nil {
			return rawsync.CanonicalManifest{}, rawsync.Entry{}, false, err
		}
		if found {
			return rawsync.CanonicalManifest{}, rawsync.Entry{}, false, fmt.Errorf("ambiguous Codex rollout %s", rollout)
		}
		selected, selectedEntry, found = manifest, primary, true
	}
	return selected, selectedEntry, found, nil
}

func codexAncestorWalk(ctx context.Context, conn catalogQuery, identity rawsync.AuthIdentity, parent rawsync.Entry, rollout string, byPath map[string]rawsync.Entry, archived map[string]bool) ([]string, error) {
	seen := make(map[string]bool)
	for level := []rawsync.Entry{parent}; len(level) > 0; {
		var names []string
		var next []rawsync.Entry
		for _, page := range level {
			key := parser.CodexSessionUUIDFromFilename(path.Base(page.Path))
			if key == "" {
				continue
			}
			rows, err := acceptedCodexSources(ctx, conn, identity, key)
			if err != nil {
				return nil, err
			}
			source, found, err := pickAncestorSource(identity, page, key, rows)
			if err != nil {
				return nil, err
			}
			if !found || seen[source.ManifestID] {
				continue
			}
			seen[source.ManifestID] = true
			got, err := codexAncestorEntries(source, rollout, byPath)
			if err != nil {
				return nil, err
			}
			for _, token := range got {
				isArchived, err := codexSnapshotEntryArchived(ctx, conn, identity.DeviceID, "", byPath[token])
				if err != nil {
					return nil, err
				}
				archived[token] = isArchived
			}
			names = append(names, got...)
			scratch := make(map[string]rawsync.Entry)
			for _, name := range codexCompanions(source.Manifest.Entries, nil, scratch) {
				next = append(next, scratch[name])
			}
		}
		if len(names) > 0 {
			candidates := make([]rawsync.Entry, 0, len(names))
			for _, name := range names {
				entry := byPath[name]
				entry.Path = name
				candidates = append(candidates, entry)
			}
			scratch := make(map[string]rawsync.Entry)
			return codexCompanions(candidates, nil, scratch), nil
		}
		level = next
	}
	// Ordinary non-fork reverts do not bundle parent rollouts into the revert
	// manifest; fall back to accepted Codex sources for this device.
	rows, err := acceptedCodexRolloutSources(ctx, conn, identity, rollout)
	if err != nil {
		return nil, err
	}
	source, entry, found, err := pickDirectAncestorSource(identity, rollout, rows)
	if err != nil || !found {
		return nil, err
	}
	token := "\x00" + source.ManifestID + "/" + entry.Path
	if existing, taken := byPath[token]; taken && (existing.Length != entry.Length || !slices.Equal(existing.Objects, entry.Objects)) {
		return nil, fmt.Errorf("ambiguous Codex rollout %s", rollout)
	}
	byPath[token] = entry
	isArchived, err := codexSnapshotEntryArchived(ctx, conn, identity.DeviceID, "", entry)
	if err != nil {
		return nil, err
	}
	archived[token] = isArchived
	return []string{token}, nil
}
