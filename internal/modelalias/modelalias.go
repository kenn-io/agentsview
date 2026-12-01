// Package modelalias holds the operator-maintained mapping from an
// agent's opaque model identifier to the model name reports should
// show. Freebuff Desktop records many model selections only as a
// gateway catalog key (`m-<hex>`); this table lets an operator name
// those keys so usage reports show real models.
//
// The package is deliberately agent-agnostic: any parser whose store
// records models as opaque keys can resolve them through the same
// table. Only the parsers that opt in consult it, so adding the
// capability for a new agent means teaching that agent's model
// resolution to call the seam, nothing else.
package modelalias

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/gofrs/flock"
	"go.kenn.io/kit/atomicfile"
)

// AliasesFileName is the alias table's file name inside the data
// directory.
const AliasesFileName = "model-aliases.json"

// aliasesLockSuffix names the cross-process lock that serializes the
// read-merge-write sequence. The published file cannot be locked
// directly: an atomic rename replaces its inode, so a lock held on
// the old one would not exclude a second writer.
const aliasesLockSuffix = ".lock"

// AliasesPath returns the alias table's location for a data
// directory.
func AliasesPath(dataDir string) string {
	return filepath.Join(dataDir, AliasesFileName)
}

// Table maps a provider's opaque model key to the name reports
// should show for it. It is safe for concurrent use: parsers run on
// worker goroutines while the engine owns the table for the process
// lifetime.
type Table struct {
	mu      sync.RWMutex
	aliases map[string]string
	// seen tracks keys Record'd during this process: only those may
	// reappear after an operator deletes them from the file.
	seen map[string]bool
}

// fileShape is the on-disk envelope. Models may hold an intentionally
// blank name; blank names are meaningful only as "seen, not yet
// named" and must survive a rewrite.
type fileShape struct {
	Version int               `json:"version"`
	Models  map[string]string `json:"models"`
}

// Load reads <dataDir>/model-aliases.json. A missing file is not an
// error: it yields an empty table. A malformed file is not an error
// either: return an empty table and leave the file untouched, so a
// hand-edit mistake never blocks a sync and never gets truncated.
func Load(dataDir string) *Table {
	t := &Table{aliases: map[string]string{}, seen: map[string]bool{}}
	data, err := os.ReadFile(AliasesPath(dataDir))
	if err != nil {
		return t
	}
	var raw fileShape
	if err := json.Unmarshal(data, &raw); err != nil || raw.Models == nil {
		return t
	}
	for key, name := range raw.Models {
		key = strings.TrimSpace(key)
		if key == "" {
			continue
		}
		t.aliases[key] = name
	}
	return t
}

// Resolve returns the name an alias assigns key, or "" when the key
// is unknown or its name is blank. Surrounding whitespace is trimmed
// on both the key and the name, so a hand-edited file with stray
// spaces still resolves.
func (t *Table) Resolve(key string) string {
	if t == nil {
		return ""
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	return strings.TrimSpace(t.aliases[strings.TrimSpace(key)])
}

// Record remembers a key the caller met, deduplicating in memory.
// The key is added with a blank name; only the operator fills it in.
func (t *Table) Record(key string) {
	key = strings.TrimSpace(key)
	if t == nil || key == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.seen[key] = true
	if _, ok := t.aliases[key]; !ok {
		t.aliases[key] = ""
	}
}

// IsEmpty reports whether the table holds no entries.
func (t *Table) IsEmpty() bool {
	if t == nil {
		return true
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	return len(t.aliases) == 0
}

// Flush writes the table to <dataDir>/model-aliases.json, but only
// when the set of known keys grew since Load. Merge rules, in order
// of precedence, never violated:
//
//   - a name already present in the file is preserved, including an
//     intentionally blank one — the name on disk wins; the file is
//     re-serialized, so hand-formatting is not preserved;
//   - a key already in memory keeps its existing name;
//   - new keys met via Record are appended with an empty name;
//   - a key the operator deleted stays deleted, unless Record met it
//     again in this process, in which case it reappears blank.
//
// The file a hand-edit produced is re-read at flush time, so a name
// the operator typed after Load survives the rewrite.
func (t *Table) Flush(dataDir string) error {
	if t == nil || t.IsEmpty() {
		return nil
	}
	t.mu.RLock()
	seen := make(map[string]bool, len(t.seen))
	for k := range t.seen {
		seen[k] = true
	}
	t.mu.RUnlock()
	if len(seen) == 0 {
		return nil
	}

	path := AliasesPath(dataDir)
	return withAliasesLock(dataDir, func() error {
		out, err := readModelsFile(path)
		if err != nil {
			return err
		}
		grew := false
		for key := range seen {
			if _, ok := out[key]; !ok {
				out[key] = ""
				grew = true
			}
		}
		if !grew {
			return nil
		}
		return t.write(path, out)
	})
}

// Update reads the alias file, lets fn produce a replacement, and
// publishes it when the two differ. The whole read-merge-write
// sequence runs under the same cross-process lock Flush takes, so a
// concurrent server flush and an operator tool that names keys cannot
// overwrite each other's entries. fn must not keep or mutate the map
// it receives after returning; a fresh map is passed either way.
func Update(
	dataDir string, fn func(models map[string]string) (map[string]string, error),
) error {
	if fn == nil {
		return nil
	}
	path := AliasesPath(dataDir)
	return withAliasesLock(dataDir, func() error {
		current, err := readModelsFile(path)
		if err != nil {
			return err
		}
		next, err := fn(current)
		if err != nil || next == nil || maps.Equal(current, next) {
			return err
		}
		return writeModels(path, next)
	})
}

// Reload replaces the table's names with the file's current contents while
// keeping this table's identity and the keys it has recorded. A parser already
// holding the table therefore sees newer operator names, and a key recorded
// before the reload is still pending for the next Flush. A missing file clears
// the names; a malformed or unreadable one leaves the current names in place,
// matching Load's tolerance for a side file the operator is editing.
func (t *Table) Reload(dataDir string) error {
	if t == nil {
		return nil
	}
	models, err := readModelsFile(AliasesPath(dataDir))
	if err != nil {
		return err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.aliases = models
	for key := range t.seen {
		if _, ok := t.aliases[key]; !ok {
			t.aliases[key] = ""
		}
	}
	return nil
}

// withAliasesLock serializes one read-merge-write sequence against
// every other process using the same data directory.
func withAliasesLock(dataDir string, fn func() error) error {
	lock := flock.New(AliasesPath(dataDir) + aliasesLockSuffix)
	if err := lock.Lock(); err != nil {
		return fmt.Errorf("model aliases: cannot lock the alias file: %w", err)
	}
	defer func() { _ = lock.Unlock() }()
	return fn()
}

// readModelsFile parses the alias file, normalizing keys the same way
// Load does. A missing file is an empty table; a malformed one is
// errMalformed, and a file that exists but cannot be read is fatal,
// because replacing it would drop every name it holds.
func readModelsFile(path string) (map[string]string, error) {
	out := map[string]string{}
	data, err := os.ReadFile(path)
	switch {
	case err == nil:
		var raw fileShape
		if err := json.Unmarshal(data, &raw); err != nil {
			return nil, errMalformed
		}
		for key, name := range raw.Models {
			key = strings.TrimSpace(key)
			if key == "" {
				continue
			}
			if _, ok := out[key]; !ok {
				out[key] = name
			}
		}
	case !os.IsNotExist(err):
		return nil, fmt.Errorf("model aliases: cannot read the alias file: %w", err)
	}
	return out, nil
}

// errMalformed is returned when the on-disk file cannot be parsed;
// flushing must never clobber a file the operator is editing.
var errMalformed = &malformedError{}

type malformedError struct{}

func (*malformedError) Error() string {
	return "model aliases: on-disk file is malformed, refusing to overwrite"
}

func (t *Table) write(path string, models map[string]string) error {
	return writeModels(path, models)
}

// writeModels serializes models to path atomically, sorted by key.
func writeModels(path string, models map[string]string) error {
	keys := make([]string, 0, len(models))
	for k := range models {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	ordered := make(map[string]string, len(models))
	// maps preserve insertion order for marshaling in encoding/json/v2
	for _, k := range keys {
		ordered[k] = models[k]
	}
	data, err := json.Marshal(fileShape{Version: 1, Models: ordered}, jsontext.WithIndent("  "))
	if err != nil {
		return err
	}
	return atomicfile.WriteFile(path, data, atomicfile.WithPrivate())
}

// Merge is retained for tests that seed a table before Write.
func (t *Table) Merge(src map[string]string) int {
	if t == nil || len(src) == 0 {
		return 0
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	added := 0
	for key, name := range src {
		key = strings.TrimSpace(key)
		if key == "" {
			continue
		}
		if _, exists := t.aliases[key]; exists {
			continue
		}
		t.aliases[key] = name
		// Merge-seeded keys are considered already known: they must
		// not cause a Flush rewrite on their own. Do not add to seen.
		added++
	}
	return added
}

// Write serializes the full table to path atomically. Used by tests;
// production writes go through Flush.
func (t *Table) Write(path string) error {
	if t == nil {
		return nil
	}
	t.mu.RLock()
	models := make(map[string]string, len(t.aliases))
	maps.Copy(models, t.aliases)
	t.mu.RUnlock()
	return t.write(path, models)
}
