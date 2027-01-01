package db

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"github.com/yuin/goldmark/v2/parser"
	"go.kenn.io/agentsview/internal/assets"
	"go.kenn.io/agentsview/internal/jsonutil"
	"log"
	"os"
	"regexp"
	"strings"
	"time"
)

// WalkAssetReferences visits Markdown images or structured tool result images.
func WalkAssetReferences(markdown parser.Parser, content string, toolResult bool, visit func(string) error) error {
	if !toolResult {
		return WalkMarkdownImages(markdown, content, visit)
	}
	var visitErr error
	ScanSummarySections(content, func(_, _ int, raw jsontext.Value) {
		var blocks []jsontext.Value
		if jsonutil.Unmarshal(raw, &blocks) != nil {
			return
		}
		for _, block := range blocks {
			if visitErr != nil {
				return
			}
			if placeholder, ok := ParseOffloadedImagePlaceholder(block); ok {
				visitErr = visit(placeholder.ImageRef)
			}
		}
	})
	return visitErr
}

// ExpiredToolImageFiles collects references before replacement erases them.
// An empty session list selects the whole archive for maintenance.
func (store *DB) ExpiredToolImageFiles(ctx context.Context, cutoff time.Time, sessionIDs ...string) (map[string]bool, error) {
	if cutoff.IsZero() || store.AssetsDir() == "" || store.ArchiveContent().OmitsToolContent() {
		return nil, nil
	}
	var scope string
	args := []any{cutoff.UnixMicro()}
	if len(sessionIDs) > 0 {
		ids, err := json.Marshal(sessionIDs)
		if err != nil {
			return nil, err
		}
		scope = "r.session_id IN (SELECT value FROM json_each(?2)) AND "
		args = append(args, string(ids))
	}
	rows, err := store.Reader().QueryContext(ctx, `
		SELECT coalesce(r.input_json, ''), coalesce(r.result_content, '')
		FROM tool_calls r JOIN messages m ON m.id = r.message_id
		WHERE `+scope+`(instr(r.input_json, 'asset://') > 0 OR instr(r.result_content, 'asset://') > 0)
		  AND m.timestamp IS NOT NULL AND agentsview_tool_payload_expired(m.timestamp, ?1)
		UNION ALL
		SELECT '', r.content FROM tool_result_events r JOIN messages m
		  ON m.session_id = r.session_id AND m.ordinal = r.tool_call_message_ordinal
		WHERE `+scope+`instr(r.content, 'asset://') > 0 AND m.timestamp IS NOT NULL
		  AND agentsview_tool_payload_expired(m.timestamp, ?1)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	candidates := make(map[string]bool)
	for rows.Next() {
		var input, content string
		if err := rows.Scan(&input, &content); err != nil {
			return nil, err
		}
		for _, ref := range assetMention.FindAllString(input, -1) {
			candidates[strings.TrimPrefix(ref, "asset://")] = true
		}
		if err := WalkAssetReferences(nil, content, true, func(ref string) error {
			if _, _, valid := AssetImageDigest(ref); valid {
				candidates[strings.TrimPrefix(ref, "asset://")] = true
			}
			return nil
		}); err != nil {
			return nil, err
		}
	}
	return candidates, rows.Err()
}

// RemoveExpiredToolImagesAfterCommit runs after commit, still under Mu. Cancellation
// cannot roll back the import or restore its previous image references.
func (store *DB) RemoveExpiredToolImagesAfterCommit(ctx context.Context, candidates map[string]bool) {
	if len(candidates) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Minute)
	defer cancel()
	if err := store.RemoveUnreferencedAssetFiles(ctx, candidates); err != nil {
		log.Printf("import: removing expired tool images: %v", err)
	}
}

// RemoveUnreferencedAssets sweeps the installed archive after a strip or
// rebuild. The caller owns the archive write lock.
func (store *DB) RemoveUnreferencedAssets(ctx context.Context) error {
	store.Mu.Lock()
	defer store.Mu.Unlock()
	return store.removeUnreferencedAssetsLocked(ctx)
}

// The caller holds Mu through the reference check and file removal.
func (store *DB) removeUnreferencedAssetsLocked(ctx context.Context) error {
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
		if !entry.IsDir() && assets.ImageName(entry.Name()) {
			candidates[entry.Name()] = true
		}
	}
	if len(candidates) == 0 {
		return nil
	}
	release, err := store.AcquireBulkRead(ctx)
	if err != nil {
		return err
	}
	defer release()
	return store.RemoveUnreferencedAssetFiles(ctx, candidates)
}

// RemoveUnreferencedAssetFiles removes only candidates with no remaining archive
// references. The caller holds Mu through the reference check and file removal.
func (store *DB) RemoveUnreferencedAssetFiles(ctx context.Context, candidates map[string]bool) error {
	if len(candidates) == 0 {
		return nil
	}
	rows, err := store.Reader().QueryContext(ctx, `
 SELECT content FROM messages WHERE instr(content, 'asset://') > 0
 UNION ALL SELECT thinking_text FROM messages WHERE instr(thinking_text, 'asset://') > 0
 UNION ALL SELECT dialogue_text FROM messages WHERE instr(dialogue_text, 'asset://') > 0
 UNION ALL SELECT input_json FROM tool_calls WHERE instr(input_json, 'asset://') > 0
 UNION ALL SELECT result_content FROM tool_calls WHERE instr(result_content, 'asset://') > 0
 UNION ALL SELECT content FROM tool_result_events WHERE instr(content, 'asset://') > 0`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var content string
		if err := rows.Scan(&content); err != nil {
			return err
		}
		for _, ref := range assetMention.FindAllString(content, -1) {
			delete(candidates, strings.TrimPrefix(ref, "asset://"))
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	root, err := os.OpenRoot(store.AssetsDir())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer root.Close()
	for name := range candidates {
		if err := root.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("removing unused asset %s: %w", name, err)
		}
	}
	return nil
}

var assetMention = regexp.MustCompile(`asset://[a-f0-9]{64}\.(?:png|jpeg|jpg|webp|gif)`)
