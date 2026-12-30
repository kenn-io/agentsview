package sessionwrite

import (
	"go.kenn.io/agentsview/internal/ingest"
	"go.kenn.io/agentsview/internal/parser"
)

func IsOpenCodeFormatStorageAgent(agent parser.AgentType) bool {
	return ingest.IsOpenCodeFormatStorageAgent(agent)
}

// StorageTrustSnapshot marks a point in a session's invalidation history:
// the trust epoch and the session's invalidation generation at capture
// time. A promotion carries the snapshot taken before its parse; if either
// counter has moved by promotion time, an invalidation landed after the
// capture and the promotion is discarded rather than resurrecting trust
// the invalidation just revoked.
type StorageTrustSnapshot struct {
	Epoch uint64
	Gen   uint64
}

// VerifiedSourceSignature is the complete local filesystem identity trusted
// by the gate. Sidecar fields are zero for providers without an auxiliary
// source and carry the raw Codex index identity when that provider opts in.
type VerifiedSourceSignature struct {
	Size              int64
	Mtime             int64
	Inode             int64
	Device            int64
	ChangeTime        int64
	SidecarSize       int64
	SidecarMtime      int64
	SidecarInode      int64
	SidecarDevice     int64
	SidecarChangeTime int64
	// SidecarAliases digests the stat signatures of every alias-home
	// session_index.jsonl that title lookups merge with the primary index.
	// Zero when no alias index exists.
	SidecarAliases uint64
}

type VerifiedSourceKey struct {
	Agent parser.AgentType
	Path  string
}

// VerifiedSourceCapture binds a pre-verification signature to the path's
// invalidation coordinates. Promotion succeeds only if neither coordinate
// changed while content verification was in flight.
type VerifiedSourceCapture struct {
	Key          VerifiedSourceKey
	Signature    VerifiedSourceSignature
	Epoch        uint64
	Invalidation uint64
}
