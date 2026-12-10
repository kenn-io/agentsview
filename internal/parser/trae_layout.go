package parser

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
)

type traeLayoutState uint8

const (
	traeLayoutSupported traeLayoutState = iota
	traeLayoutValidEmpty
	traeLayoutIncomplete
	traeLayoutUnsupported
)

func classifyTraeLayout(root string, snapshot traeSessionSnapshot) traeLayoutState {
	if len(snapshot.records) > 0 {
		return traeLayoutSupported
	}
	if snapshot.malformed {
		return traeLayoutIncomplete
	}
	listed := snapshot.authoritative && snapshot.complete
	// Next to the encrypted store, sessions without messages are stubs for
	// transcripts kept there. Without it they are drafts that never held one.
	if (!listed || snapshot.messageless) && traeEncryptedModularData(root) {
		return traeLayoutUnsupported
	}
	if listed {
		return traeLayoutValidEmpty
	}
	return traeLayoutIncomplete
}

// TraeEncryptedLayoutDetected reports the measured modern Trae layout for a
// configured User root. Files outside the expected profile shape stay quiet.
func TraeEncryptedLayoutDetected(ctx context.Context, root string) bool {
	dbs := traeDBs(root)
	if len(dbs) == 0 {
		return false
	}
	foundUnsupported := false
	for _, db := range dbs {
		snapshot, err := traeLoadSessionSnapshot(ctx, db.path)
		if err != nil {
			continue
		}
		switch classifyTraeLayout(root, snapshot) {
		case traeLayoutSupported:
			return false
		case traeLayoutUnsupported:
			foundUnsupported = true
		case traeLayoutValidEmpty, traeLayoutIncomplete:
			// Neither layout proves an unsupported populated database.
		}
	}
	return foundUnsupported
}

func traeEncryptedModularData(root string) bool {
	profile := filepath.Clean(root)
	if filepath.Base(profile) != "User" {
		return false
	}
	product := strings.ToLower(filepath.Base(filepath.Dir(profile)))
	if product != "trae" && product != "trae cn" && product != "trae solo cn" {
		return false
	}
	path := filepath.Join(filepath.Dir(profile), "ModularData", "ai-agent", "database.db")
	file, err := os.Open(path)
	if err != nil {
		return false
	}
	defer file.Close()
	header := make([]byte, len(sqliteHeaderMagic))
	if _, err := io.ReadFull(file, header); err != nil {
		return false
	}
	return !bytes.Equal(header, sqliteHeaderMagic)
}
