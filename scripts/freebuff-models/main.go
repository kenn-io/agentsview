// Command freebuff-models names the opaque model keys Freebuff
// Desktop records on its threads.
//
// The desktop app stores many model selections only as a gateway
// catalog key (`m-<hex>`). This command fetches the gateway's model
// catalog with the local Freebuff login, matches each key to the
// model id a local Freebuff installation has used, and merges the
// names into model-aliases.json in the data directory. Entries the
// operator already curated are kept byte-for-byte.
//
// It is a standalone helper, not an agentsview subcommand: the main
// binary must not carry an authenticated network dependency. Run it
// when you want names refreshed; it never runs during a sync. After
// running it, run `agentsview source sync --full` so existing Freebuff
// Desktop sessions are re-read under their named models.
package main

import (
	"context"
	"encoding/json/v2"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode/utf16"

	"go.kenn.io/agentsview/internal/modelalias"
)

// defaultAppRoot is the gateway the desktop app itself asks for
// its model catalog (PROD_API_HOST in the app bundle).
const defaultAppRoot = "https://www.codebuff.com"

// catalogPath is the catalog endpoint relative to the app root.
const catalogPath = "/api/v1/freebuff/models"

// fetchTimeout bounds the catalog request, matching the app's own
// catalog fetch budget.
const fetchTimeout = 10 * time.Second

// maxHarvestFileBytes bounds how much of one config file the id
// harvester reads. Config roots can hold large histories; ids are
// short strings near the top of small files, so anything bigger is
// skipped rather than parsed.
const maxHarvestFileBytes = 32 << 20

// modelIDPattern matches the CLI's `vendor/model` spellings, the
// only values ever written as alias names. Anything else a config
// file holds (paths, labels, sentences) can never match a catalog
// digest, so a loose harvest is safe: unmatched candidates are
// silently ignored.
var modelIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*/[A-Za-z0-9_.-]+$`)

// opaqueKeyPattern matches the gateway catalog key space.
var opaqueKeyPattern = regexp.MustCompile(`^m-[0-9a-f]+$`)

// catalogRow is the row subset this command reads. Rows carry
// display metadata the command deliberately never uses: the alias
// value is always the harvested CLI spelling, never a label.
type catalogRow struct {
	Key           string   `json:"key"`
	LegacyDigests []string `json:"legacyDigests"`
}

// catalogDoc is the catalog envelope subset this command reads.
type catalogDoc struct {
	Protocol int          `json:"protocol"`
	Rows     []catalogRow `json:"rows"`
}

func main() {
	dataDir := flag.String("data-dir", "", "agentsview data directory holding model-aliases.json")
	configRoot := flag.String("config-root", "", "Freebuff CLI config root to harvest model ids from")
	flag.Parse()
	summary, err := run(context.Background(), *dataDir, *configRoot, nil, defaultAppRoot)
	if err != nil {
		fmt.Fprintf(os.Stderr, "freebuff-models: %v\n", err)
		os.Exit(1)
	}
	fmt.Println(summary)
}

// run fetches the catalog, matches keys to harvested model ids,
// and merges the names into the alias file. A nil client uses a
// default timeout client. It returns a short human summary that
// never contains credentials, paths, or session data.
func run(ctx context.Context, dataDirFlag, configRootFlag string, client *http.Client, appRoot string) (string, error) {
	dataDir, err := resolveDataDir(dataDirFlag)
	if err != nil {
		return "", err
	}
	configRoot, err := resolveConfigRoot(configRootFlag)
	if err != nil {
		return "", err
	}
	token, err := readAuthToken(resolveDesktopRoot(), appRoot)
	if err != nil {
		return "", err
	}
	if client == nil {
		client = &http.Client{Timeout: fetchTimeout}
	}
	doc, err := fetchCatalog(ctx, client, appRoot, token)
	if err != nil {
		return "", err
	}
	harvested, err := harvestLegacyIDs(configRoot)
	if err != nil {
		return "", err
	}
	fetched := matchModels(doc, harvested)
	current, _, err := readAliasModels(dataDir)
	if err != nil {
		return "", err
	}
	merged, added, kept := mergeModels(current, fetched)
	if !modelsEqual(current, merged) {
		if err := writeMerged(dataDir, merged); err != nil {
			return "", err
		}
	}
	unresolved := 0
	for _, name := range merged {
		if strings.TrimSpace(name) == "" {
			unresolved++
		}
	}
	return fmt.Sprintf(
		"model aliases: %d named, %d kept, %d still blank",
		added, kept, unresolved,
	), nil
}

// resolveDataDir applies the --data-dir flag, falling back to the
// same default the agentsview binary uses.
func resolveDataDir(flagValue string) (string, error) {
	if flagValue != "" {
		return flagValue, nil
	}
	if v := os.Getenv("AGENTSVIEW_DATA_DIR"); v != "" {
		return v, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("data directory: %w", err)
	}
	return filepath.Join(home, ".agentsview"), nil
}

// resolveConfigRoot applies the --config-root flag, falling back
// to FREEBUFF_CONFIG_DIR and then the default CLI config root.
func resolveConfigRoot(flagValue string) (string, error) {
	if flagValue != "" {
		return flagValue, nil
	}
	if v := os.Getenv("FREEBUFF_CONFIG_DIR"); v != "" {
		return v, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("config root: %w", err)
	}
	return filepath.Join(home, ".config", "freebuff"), nil
}

// resolveDesktopRoot locates the desktop app's config root, which
// holds the login token. It mirrors the agent's own lookup.
func resolveDesktopRoot() string {
	if v := os.Getenv("FREEBUFF_DESKTOP_DIR"); v != "" {
		return v
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".config", "freebuff-desktop")
}

// readAuthToken returns the login token the desktop app stored for
// appRoot. The token never leaves this process except in the
// catalog request's Authorization header.
func readAuthToken(desktopRoot, appRoot string) (string, error) {
	if desktopRoot == "" {
		return "", errors.New("no Freebuff login: desktop config root is unknown")
	}
	data, err := os.ReadFile(filepath.Join(desktopRoot, "state.json"))
	if err != nil {
		return "", errors.New("no Freebuff login: cannot read the desktop app's state — sign in to Freebuff first")
	}
	var state struct {
		AuthSessions map[string]struct {
			Token string `json:"token"`
		} `json:"authSessions"`
	}
	if err := json.Unmarshal(data, &state); err != nil {
		return "", errors.New("no Freebuff login: state.json is not valid JSON")
	}
	token := strings.TrimSpace(state.AuthSessions[appRoot].Token)
	if token == "" {
		return "", fmt.Errorf("no Freebuff login: no token for %s — sign in to Freebuff first", appRoot)
	}
	return token, nil
}

// fetchCatalog GETs the model catalog. A stub base URL keeps tests
// off the network; production passes defaultAppRoot.
func fetchCatalog(ctx context.Context, client *http.Client, appRoot, token string) (catalogDoc, error) {
	var doc catalogDoc
	url := strings.TrimSuffix(appRoot, "/") + catalogPath
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return doc, fmt.Errorf("model catalog: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := client.Do(req)
	if err != nil {
		return doc, fmt.Errorf("model catalog: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return doc, fmt.Errorf("model catalog: unexpected status %s", resp.Status)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return doc, fmt.Errorf("model catalog: %w", err)
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return doc, errors.New("model catalog: invalid JSON")
	}
	if doc.Protocol != 1 || doc.Rows == nil {
		return doc, errors.New("model catalog: unexpected schema")
	}
	return doc, nil
}

// freebuffLegacyModelDigest hashes a legacy model id the way the
// app derives catalog keys from it: a double FNV over
// `freebuff-legacy-model:<id>`, hex-encoded. Iterating UTF-16 code
// units matches the app's charCodeAt loop exactly.
func freebuffLegacyModelDigest(modelID string) string {
	h1, h2 := uint32(2166136261), uint32(1523705862)
	for _, c := range utf16.Encode([]rune("freebuff-legacy-model:" + modelID)) {
		h1 = (h1 ^ uint32(c)) * 16777619
		h2 = (h2 ^ uint32(c)) * 1540483477
	}
	return fmt.Sprintf("%08x%08x", h1, h2)
}

// opaqueKeyFor returns the catalog key the app records for a
// legacy model id.
func opaqueKeyFor(modelID string) string {
	digest := freebuffLegacyModelDigest("key:" + modelID)
	return "m-" + digest[:10]
}

// harvestLegacyIDs collects the CLI model ids a local installation
// has used, by scanning its config root's JSON files for
// `vendor/model` spellings. Files that are missing, oversized, or
// unparseable are skipped; a missing root yields an empty set.
func harvestLegacyIDs(configRoot string) (map[string]bool, error) {
	ids := map[string]bool{}
	err := filepath.WalkDir(configRoot, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() || !strings.HasSuffix(strings.ToLower(entry.Name()), ".json") {
			return nil
		}
		collectFileIDs(entry, path, ids)
		return nil
	})
	if err != nil {
		if os.IsNotExist(err) {
			return ids, nil
		}
		return nil, errors.New("harvesting model ids: cannot scan the CLI config root")
	}
	return ids, nil
}

// collectFileIDs adds the `vendor/model` spellings one config file
// holds to ids. A file that cannot be statted, read, or parsed is
// skipped: one bad file must not abort the harvest.
func collectFileIDs(entry fs.DirEntry, path string, ids map[string]bool) {
	info, err := entry.Info()
	if err != nil || info.Size() > maxHarvestFileBytes {
		return
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return
	}
	var value any
	if err := json.Unmarshal(data, &value); err != nil {
		return
	}
	collectModelIDs(value, ids)
}

// collectModelIDs adds every `vendor/model` string in a decoded
// JSON value to ids.
func collectModelIDs(value any, ids map[string]bool) {
	switch v := value.(type) {
	case string:
		if len(v) <= 80 && modelIDPattern.MatchString(v) {
			ids[v] = true
		}
	case []any:
		for _, item := range v {
			collectModelIDs(item, ids)
		}
	case map[string]any:
		for _, item := range v {
			collectModelIDs(item, ids)
		}
	}
}

// matchModels pairs catalog rows back to harvested model ids. The
// alias key is the row's own key when well-formed, falling back to
// the locally derived key; both name the same model. The value is
// always the harvested CLI spelling — display metadata on the row
// is never trusted for a name.
func matchModels(doc catalogDoc, harvested map[string]bool) map[string]string {
	matched := map[string]string{}
	for id := range harvested {
		digest := freebuffLegacyModelDigest(id)
		for _, row := range doc.Rows {
			found := false
			for _, d := range row.LegacyDigests {
				if strings.EqualFold(strings.TrimSpace(d), digest) {
					found = true
					break
				}
			}
			if !found {
				continue
			}
			key := strings.TrimSpace(row.Key)
			if !opaqueKeyPattern.MatchString(key) {
				key = opaqueKeyFor(id)
			}
			if _, ok := matched[key]; !ok {
				matched[key] = strings.TrimSpace(id)
			}
			break
		}
	}
	return matched
}

// readAliasModels parses the current alias file, mirroring
// modelalias.Load's normalization: keys trimmed, blank keys
// dropped, names preserved as written. A missing file yields an
// empty base; a malformed one is an error, because overwriting it
// would clobber the operator's hand edits.
func readAliasModels(dataDir string) (map[string]string, bool, error) {
	models := map[string]string{}
	data, err := os.ReadFile(modelalias.AliasesPath(dataDir))
	if err != nil {
		if os.IsNotExist(err) {
			return models, false, nil
		}
		return nil, false, errors.New("reading model aliases: cannot read the alias file")
	}
	var raw struct {
		Version int               `json:"version"`
		Models  map[string]string `json:"models"`
	}
	if err := json.Unmarshal(data, &raw); err != nil || raw.Models == nil {
		return nil, true, errors.New("reading model aliases: file is not valid JSON")
	}
	for key, name := range raw.Models {
		key = strings.TrimSpace(key)
		if key == "" {
			continue
		}
		models[key] = name
	}
	return models, true, nil
}

// mergeModels folds fetched names into the current table. A name
// already present wins, including an intentionally blank one; a
// fetched name fills only a blank or missing key. It returns the
// merged table, the count of keys that gained a fetched name, and
// the count of keys that already had a name and were left alone.
func mergeModels(current, fetched map[string]string) (map[string]string, int, int) {
	merged := make(map[string]string, len(current)+len(fetched))
	maps.Copy(merged, current)
	added, kept := 0, 0
	for _, v := range current {
		if strings.TrimSpace(v) != "" {
			kept++
		}
	}
	for k, name := range fetched {
		if strings.TrimSpace(merged[k]) == "" {
			merged[k] = name
			added++
		}
	}
	return merged, added, kept
}

// modelsEqual reports whether two alias tables hold the same
// keys with the same names.
func modelsEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if bv, ok := b[k]; !ok || bv != v {
			return false
		}
	}
	return true
}

// writeMerged publishes the merged table through internal/modelalias:
// atomic rename, owner-only mode, no hand-rolled write. Table has
// no other constructor, so the merge seeds a fresh table via Merge,
// which only adds absent keys — exactly the merged set — and Write
// serializes it.
func writeMerged(dataDir string, merged map[string]string) error {
	scratch, err := os.MkdirTemp("", "freebuff-models")
	if err != nil {
		return errors.New("writing model aliases: cannot stage the alias file")
	}
	defer os.RemoveAll(scratch)
	table := modelalias.Load(scratch)
	if n := table.Merge(merged); n != len(merged) {
		return errors.New("writing model aliases: merge dropped entries")
	}
	if err := table.Write(modelalias.AliasesPath(dataDir)); err != nil {
		return errors.New("writing model aliases: cannot publish the alias file")
	}
	return nil
}
