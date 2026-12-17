package db

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/assets"

	"github.com/yuin/goldmark/v2/ast"
	"github.com/yuin/goldmark/v2/parser"
)

// VerifyAssets checks content-addressed image references in retained messages and tool results.
// The caller holds the offline writer lock so the references cannot change.
func (d *DB) VerifyAssets(ctx context.Context, directory string) error {
	rows, err := d.getReader().QueryContext(ctx, `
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
		if toolResult {
			var checkErr error
			scanSummarySections(content, func(_, _ int, raw jsontext.Value) {
				var blocks []jsontext.Value
				if json.Unmarshal(raw, &blocks) != nil {
					return
				}
				for _, block := range blocks {
					if checkErr != nil {
						return
					}
					placeholder, ok := parseOffloadedImagePlaceholder(block)
					if ok {
						checkErr = check(placeholder.ImageRef)
					}
				}
			})
			if checkErr != nil {
				return checkErr
			}
			continue
		}
		// Parse actual image nodes; examples inside code are not dependencies.
		if err := walkMarkdownImages(markdown, content, check); err != nil {
			return err
		}
	}
	return rows.Err()
}

func walkMarkdownImages(markdown parser.Parser, content string, visit func(string) error) error {
	return ast.Walk(parseAssetMarkdown(markdown, content), func(node ast.Node, entering bool) (ast.WalkStatus, error) {
		if image, ok := node.(*ast.Image); ok && entering {
			return ast.WalkContinue, visit(image.Destination.Value([]byte(content)))
		}
		return ast.WalkContinue, nil
	})
}

// parseAssetMarkdown skips parsing content with no retained image. A nil
// parser is built only when the content needs one.
func parseAssetMarkdown(markdown parser.Parser, content string) ast.Node {
	if !strings.Contains(content, "asset://") && !strings.Contains(content, "data:image/") {
		return ast.NewDocument()
	}
	if markdown == nil {
		markdown = parser.New()
	}
	return markdown.Parse([]byte(content))
}

func assetReferenceDigest(ref string) (string, string, bool) {
	if !strings.HasPrefix(ref, "asset://") {
		return "", "", false
	}
	name := strings.TrimPrefix(ref, "asset://")
	ext := filepath.Ext(name)
	digest := strings.TrimSuffix(name, ext)
	decoded, err := hex.DecodeString(digest)
	return digest, ext, err == nil && len(decoded) == sha256.Size && filepath.Base(name) == name
}

func assetImageDigest(ref string) (string, string, bool) {
	if !strings.HasPrefix(ref, "asset://") {
		return "", "", false
	}
	name := strings.TrimPrefix(ref, "asset://")
	if !assets.ImageName(name) {
		return "", "", false
	}
	ext := filepath.Ext(name)
	return strings.TrimSuffix(name, ext), ext, true
}

// MarkdownAssetImages excludes links and code examples by walking image nodes.
func MarkdownAssetImages(content string) []RetainedImage {
	var images []RetainedImage
	_ = walkMarkdownImages(nil, content, func(ref string) error {
		if image, ok := retainedMarkdownImage(ref, len(images)); ok {
			images = append(images, image)
		}
		return nil
	})
	return images
}

func retainedMarkdownImage(ref string, index int) (RetainedImage, bool) {
	if digest, ext, ok := assetImageDigest(ref); ok {
		mediaType, _ := assets.MediaTypeForExt(ext)
		return RetainedImage{Index: index, MediaType: mediaType, SHA256: digest}, true
	}
	raw, err := json.Marshal(ref)
	if err != nil {
		return RetainedImage{}, false
	}
	hash := sha256.New()
	mediaType, size, _, ok := streamInlineData(raw, hash, true)
	return RetainedImage{Index: index, MediaType: mediaType, Size: new(size), SHA256: hex.EncodeToString(hash.Sum(nil))}, ok
}

// projectMarkdownAssetImages replaces only parsed image destinations.
func projectMarkdownAssetImages(content string, resolve func(string) (string, error)) (string, error) {
	type edit struct {
		start, end int
		text       string
	}
	var edits []edit
	seen := map[int]bool{}
	err := ast.Walk(parseAssetMarkdown(nil, content), func(node ast.Node, entering bool) (ast.WalkStatus, error) {
		image, ok := node.(*ast.Image)
		if !ok || !entering {
			return ast.WalkContinue, nil
		}
		ref := image.Destination.Value([]byte(content))
		if !strings.HasPrefix(ref, "asset://") {
			return ast.WalkContinue, nil
		}
		if image.Destination.IsOwned() {
			return ast.WalkStop, errors.New("image destination has no source span")
		}
		pos := image.Destination.Index()
		if seen[pos.Start] {
			return ast.WalkContinue, nil
		}
		value, err := resolve(ref)
		if err != nil {
			return ast.WalkStop, err
		}
		seen[pos.Start] = true
		edits = append(edits, edit{pos.Start, pos.Stop, value})
		return ast.WalkContinue, nil
	})
	if err != nil {
		return "", err
	}
	sort.Slice(edits, func(i, j int) bool { return edits[i].start > edits[j].start })
	for _, e := range edits {
		content = content[:e.start] + e.text + content[e.end:]
	}
	return content, nil
}

// removeUnreferencedAssets keeps any asset name mentioned in stored content.
// The caller holds db.mu and the archive write lock.
func (d *DB) removeUnreferencedAssets(ctx context.Context) error {
	directory := d.AssetsDir()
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
		if _, _, valid := assetImageDigest("asset://" + entry.Name()); valid && !entry.IsDir() {
			candidates[entry.Name()] = true
		}
	}
	if len(candidates) == 0 {
		return nil
	}
	rows, err := d.getReader().QueryContext(ctx, `
 SELECT content FROM messages WHERE instr(content, 'asset://') > 0
 UNION ALL SELECT thinking_text FROM messages WHERE instr(thinking_text, 'asset://') > 0
 UNION ALL SELECT dialogue_text FROM messages WHERE instr(dialogue_text, 'asset://') > 0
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
	root, err := os.OpenRoot(directory)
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

// AssetReferenceTimes returns the newest message time mentioning each stored image.
func (d *DB) AssetReferenceTimes(ctx context.Context) (map[string]time.Time, error) {
	release, err := d.acquireBulkRead(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	rows, err := d.getReader().QueryContext(ctx, `
 SELECT m.content || ' ' || m.thinking_text || ' ' || COALESCE(m.dialogue_text,''), COALESCE(NULLIF(m.timestamp,''),s.started_at,'')
 FROM messages m JOIN sessions s ON s.id=m.session_id
 WHERE instr(m.content,'asset://')>0 OR instr(m.thinking_text,'asset://')>0 OR instr(m.dialogue_text,'asset://')>0
 UNION ALL
 SELECT tc.result_content, COALESCE(NULLIF(m.timestamp,''),s.started_at,'')
 FROM tool_calls tc JOIN messages m ON m.id=tc.message_id JOIN sessions s ON s.id=m.session_id
 WHERE instr(tc.result_content,'asset://')>0
 UNION ALL
 SELECT e.content, COALESCE(NULLIF(m.timestamp,''),s.started_at,'')
 FROM tool_result_events e JOIN sessions s ON s.id=e.session_id LEFT JOIN messages m ON m.session_id=e.session_id AND m.ordinal=e.tool_call_message_ordinal
 WHERE instr(e.content,'asset://')>0`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	times := make(map[string]time.Time)
	for rows.Next() {
		var content, timestamp string
		if err := rows.Scan(&content, &timestamp); err != nil {
			return nil, err
		}
		when, err := time.Parse(time.RFC3339Nano, timestamp)
		if err != nil {
			continue
		}
		for _, ref := range assetMention.FindAllString(content, -1) {
			name := strings.TrimPrefix(ref, "asset://")
			if old, ok := times[name]; !ok || when.After(old) {
				times[name] = when
			}
		}
	}
	return times, rows.Err()
}

// replaceEvictedMarkdownImage rewrites one parsed image without touching code examples.
func replaceEvictedMarkdownImage(content, ref string) (string, bool) {
	start, end := -1, -1
	_ = ast.Walk(parseAssetMarkdown(nil, content), func(node ast.Node, entering bool) (ast.WalkStatus, error) {
		image, ok := node.(*ast.Image)
		if !ok || !entering || image.Destination.Value([]byte(content)) != ref || image.Destination.IsOwned() {
			return ast.WalkContinue, nil
		}
		pos := image.Destination.Index()
		prefix := content[:pos.Start]
		i := strings.LastIndex(prefix, "![")
		if i < 0 || !strings.HasSuffix(prefix, "](") {
			return ast.WalkContinue, nil
		}
		j := pos.Stop
		if j < len(content) && content[j] == ')' {
			start, end = i, j+1
			return ast.WalkStop, nil
		}
		return ast.WalkContinue, nil
	})
	if start < 0 {
		return content, false
	}
	return content[:start] + "[image unavailable]" + content[end:], true
}
