package sessionwrite

import (
	"context"
	"log"

	"go.kenn.io/agentsview/internal/parser"
)

// buildProviderStatHashers constructs probe providers for each factory
// and caches the MultiFileStatHasher implementations. Because every
// SourceSet-wrapped provider unconditionally satisfies the
// MultiFileStatHasher interface (a forwarding method on the wrapper
// delegates to the inner SourceSet when present and returns 0
// otherwise), the gate here MUST be the explicit
// Source.MultiFileStatHash capability declaration: an agent whose
// inner SourceSet does not own a multi-file layout would otherwise
// be registered with a 0-returning stub, and a warm pass would
// short-circuit its parse on a 0==0 digest match between
// ComputeMultiFileStatHash(path) and the previously-stored 0. The
// probe construction must be side-effect-free: a fresh provider is
// allocated from the engine's configured factory and retained for the engine's
// lifetime. Metadata directories are immutable and belong to that factory.
//
// Freebuff sessions intentionally route through this single
// AgentCodebuff entry: AgentFreebuff is a recognized AgentType string
// for ID-prefix display, but the on-disk Codebuff provider is the
// sole registration in parser.Registry for both paid Codebuff and
// free Freebuff transcripts (see types_test.go TestFreebuffNotRegistered).
// parser.AgentFreebuff therefore never appears as a Registry key
// and never lands here as a separate hasher entry; Freebuff
// sessions are parsed by the AgentCodebuff probe and surface in
// storage with agent=AgentCodebuff, which is the key this map
// actually uses. Any future change that adds AgentFreebuff as a
// distinct Registry entry must carry Source.MultiFileStatHash=
// CapabilitySupported along with it -- otherwise Freebuff sessions
// will silently fall back to the legacy size/max-mtime composite
// in providerSourceFreshBeforeFingerprint and the per-component
// digest gate will under-cover them.
func buildProviderStatHashers(
	factories map[parser.AgentType]parser.ProviderFactory,
) map[parser.AgentType]parser.MultiFileStatHasher {
	out := make(map[parser.AgentType]parser.MultiFileStatHasher, len(factories))
	for agent, factory := range factories {
		probe := factory.NewProvider(parser.ProviderConfig{
			Machine: "",
		})
		if probe.Capabilities().Source.MultiFileStatHash != parser.CapabilitySupported {
			continue
		}
		if h, ok := probe.(parser.MultiFileStatHasher); ok {
			out[agent] = h
		}
	}
	return out
}

// PendingProviderStatHash is the staged freshness digest attached to a
// per-source processResult. The engine stages it during processFile
// (before any sessions-table write) and only persists it after the
// matching source's write batch commits successfully, so a CWD-filtered
// or failed write cannot mark an absent or stale session as fresh.
//
// PhysicalPath is the on-disk chat path the hasher stats (the path that
// actually exists locally, even when PathRewriter rewrites the stored
// file_path to a logical "host:/remote/path" for remote imports).
// TargetKey is the cache key the engine uses for both the digest lookup
// and persistence, so remote-synced sessions hash their materialized
// file but store the digest under their canonical logical key.
//
// digest is the per-component stat snapshot the hasher computed at
// staging time. Capturing it here closes a TOCTOU window between
// provider.Fingerprint (which stats and parses a stable file state)
// and the later flushPending write: if the file changes between the
// two calls, a re-compute at flushPending time would store the new
// state under the old parse, falsely pinning the cache against the
// next warm pass. Persisting the pre-parse digest under the same
// session row guarantees provider_freshness reflects the file state
// the write actually committed.
type PendingProviderStatHash struct {
	Agent         parser.AgentType
	PhysicalPath  string
	TargetKey     string
	Digest        uint64
	MetaTargetKey string
	MetaDigest    uint64
}

func (w *Writer) UpsertProviderStatHashPair(
	ctx context.Context,
	hash PendingProviderStatHash,
) {
	if hash.Digest != 0 {
		if err := w.DB.UpsertProviderStatHash(
			ctx, hash.Agent, hash.TargetKey, hash.Digest,
		); err != nil {
			log.Printf(
				"provider_freshness write for %s/%s: %v",
				hash.Agent, hash.TargetKey, err,
			)
		}
	}
	if hash.MetaTargetKey != "" && hash.MetaDigest != 0 {
		if err := w.DB.UpsertProviderStatHash(
			ctx, hash.Agent, hash.MetaTargetKey, hash.MetaDigest,
		); err != nil {
			log.Printf(
				"provider_freshness write for %s/%s: %v",
				hash.Agent, hash.MetaTargetKey, err,
			)
		}
	}
}

// RecordProviderStatHash persists the pre-computed per-component stat
// digest for a source to provider_freshness. The digest is staged in
// applyProviderFilePathPolicies at the same wall-clock moment the file
// is stat-ed for the parse, so what is persisted always matches the
// snapshot the parse saw. Providers without a MultiFileStatHasher
// implementation carry a zero digest and are silently skipped here:
// their freshness is owned by the engine's existing skip-cache path,
// and the staging site does not populate res.ProviderStatHash for
// non-multi-file agents. The cache key (TargetKey) and the hashed path
// (PhysicalPath) are kept distinct so a remote import whose
// PathRewriter rewrites the stored file_path to a logical
// "host:/remote/path" still hashes the materialized local file.
func (w *Writer) RecordProviderStatHash(
	ctx context.Context,
	hash PendingProviderStatHash,
) {
	if hash.Digest == 0 && hash.MetaDigest == 0 {
		return
	}
	if _, ok := w.Sources().ProviderStatHashers[hash.Agent]; !ok {
		return
	}
	if !w.ProviderStatHashMetadataVerified(hash) {
		return
	}
	w.UpsertProviderStatHashPair(ctx, hash)
}

// ProviderStatHashMetadataVerified prevents Codex freshness from outrunning
// its title sidecar. A missing session_index.jsonl is normal and verified;
// read and scan failures are transient and must leave the previous digest in
// place so a later pass retries the title check.
func (w *Writer) ProviderStatHashMetadataVerified(hash PendingProviderStatHash) bool {
	if hash.Agent != parser.AgentCodex {
		return true
	}
	if err := w.CodexMetadata().Verify(hash.PhysicalPath); err != nil {
		log.Printf(
			"verify Codex title index before freshness write for %s: %v",
			hash.PhysicalPath, err,
		)
		return false
	}
	return true
}
