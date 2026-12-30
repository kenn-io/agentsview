package rebuilddb

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/assets"
	"go.kenn.io/agentsview/internal/db"

	"github.com/yuin/goldmark/v2/parser"
)

// VerifyAssets checks content-addressed image references in retained messages and tool results.
// The caller holds the offline writer lock so the references cannot change.
func (store *Rebuild) VerifyAssets(ctx context.Context, directory string) error {
	rows, err := store.Reader().QueryContext(ctx, `
		SELECT content, 0 FROM messages WHERE instr(content, 'asset://') > 0
		UNION ALL
		SELECT result_content, 1 FROM tool_calls WHERE instr(result_content, 'asset://') > 0
		UNION ALL
		SELECT content, 1 FROM tool_result_events WHERE instr(content, 'asset://') > 0`)
	if err != nil {
		return err
	}
	defer rows.Close()
	var root *os.Root
	defer func() {
		if root != nil {
			_ = root.Close()
		}
	}()
	seen := make(map[string]bool)
	check := func(ref string) error {
		if !strings.HasPrefix(ref, "asset://") || seen[ref] {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		want, _, valid := assetReferenceDigest(ref)
		if !valid {
			return nil
		}
		name := strings.TrimPrefix(ref, "asset://")
		if root == nil {
			root, err = os.OpenRoot(directory)
			if err != nil {
				return fmt.Errorf("opening required assets: %w", err)
			}
		}
		if !assets.IsCompleteObject(root, name, -1, want) && !assets.Evicted(directory, ref) {
			return fmt.Errorf("required asset %s is missing, corrupt, or has an unsupported file type", name)
		}
		seen[ref] = true
		return nil
	}
	markdown := parser.New()
	for rows.Next() {
		var content string
		var toolResult bool
		if err := rows.Scan(&content, &toolResult); err != nil {
			return err
		}
		if err := db.WalkAssetReferences(markdown, content, toolResult, check); err != nil {
			return err
		}
	}
	return rows.Err()
}

func assetReferenceDigest(ref string) (string, string, bool) {
	if !strings.HasPrefix(ref, "asset://") {
		return "", "", false
	}
	return assets.NameDigest(strings.TrimPrefix(ref, "asset://"))
}

// removeUnreferencedAssets keeps any asset name mentioned in stored content.
// The caller holds db.Mu and the archive write lock.
func (store *Rebuild) removeUnreferencedAssets(ctx context.Context) error {
	directory := store.AssetsDir()
	if directory == "" {
		return nil
	}
	entries, err := os.ReadDir(directory)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	candidates := make(map[string]bool)
	for _, entry := range entries {
		if _, _, valid := db.AssetImageDigest("asset://" + entry.Name()); valid && !entry.IsDir() {
			candidates[entry.Name()] = true
		}
	}
	return store.RemoveUnreferencedAssetFiles(ctx, candidates)
}

// AssetReferenceTimes returns the newest reference time for each stored image.
func (store *Rebuild) AssetReferenceTimes(ctx context.Context) (map[string]time.Time, error) {
	release, err := store.AcquireBulkRead(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	rows, err := store.Reader().QueryContext(ctx, `
 SELECT m.content, COALESCE(NULLIF(m.timestamp,''),NULLIF(s.ended_at,''),s.started_at,''), 0
 FROM messages m JOIN sessions s ON s.id=m.session_id
 WHERE instr(m.content,'asset://')>0
 UNION ALL
 SELECT tc.result_content, COALESCE(NULLIF(m.timestamp,''),NULLIF(s.ended_at,''),s.started_at,''), 1
 FROM tool_calls tc JOIN messages m ON m.id=tc.message_id JOIN sessions s ON s.id=m.session_id
 WHERE instr(tc.result_content,'asset://')>0
 UNION ALL
 SELECT e.content, COALESCE(NULLIF(m.timestamp,''),NULLIF(s.ended_at,''),s.started_at,''), 1
 FROM tool_result_events e JOIN sessions s ON s.id=e.session_id LEFT JOIN messages m ON m.session_id=e.session_id AND m.ordinal=e.tool_call_message_ordinal
 WHERE instr(e.content,'asset://')>0`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	times := make(map[string]time.Time)
	markdown := parser.New()
	for rows.Next() {
		var content, timestamp string
		var toolResult bool
		if err := rows.Scan(&content, &timestamp, &toolResult); err != nil {
			return nil, err
		}
		when, _ := time.Parse(time.RFC3339Nano, timestamp)
		err = db.WalkAssetReferences(markdown, content, toolResult, func(ref string) error {
			if _, _, valid := assetReferenceDigest(ref); !valid {
				return nil
			}
			name := strings.TrimPrefix(ref, "asset://")
			if old, ok := times[name]; !ok || when.After(old) {
				times[name] = when
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return times, rows.Err()
}
