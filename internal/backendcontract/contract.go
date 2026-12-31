// Package backendcontract centralizes the compile-time checks that every
// storage backend implements its role contract. A backend that omits a method
// fails `go build` here rather than at runtime.
//
// Roles are defined in internal/storage: the SQLite archive and remote
// replicas. Every backend also implements archivedb.Store, the
// server-facing read-and-curation surface.
package backendcontract

import (
	"go.kenn.io/agentsview/internal/archivedb"
	clickhousestore "go.kenn.io/agentsview/internal/clickhouse"
	postgresstore "go.kenn.io/agentsview/internal/postgres"
	"go.kenn.io/agentsview/internal/storage"
)

// Every backend serves the HTTP read-and-curation surface and batched
// lightweight child lookups for usage rollups.
var (
	_ archivedb.Store                = (*archivedb.DB)(nil)
	_ archivedb.Store                = (*postgresstore.Store)(nil)
	_ archivedb.Store                = (*postgresstore.HostedStore)(nil)
	_ archivedb.Store                = (*clickhousestore.Store)(nil)
	_ archivedb.BatchChildUsageStore = (*archivedb.DB)(nil)
	_ archivedb.BatchChildUsageStore = (*postgresstore.Store)(nil)
	_ archivedb.BatchChildUsageStore = (*postgresstore.HostedStore)(nil)
	_ archivedb.BatchChildUsageStore = (*clickhousestore.Store)(nil)
)

// Remote replicas: push target and read-only serve.
var (
	_ storage.Replica      = postgresstore.Backend{}
	_ storage.Pusher       = (*postgresstore.Sync)(nil)
	_ storage.ReplicaStore = (*postgresstore.Store)(nil)
	_ storage.Replica      = clickhousestore.Backend{}
	_ storage.Pusher       = (*clickhousestore.Sync)(nil)
	_ storage.ReplicaStore = (*clickhousestore.Store)(nil)
)

// Replicas that serve semantic search over pushed embeddings.
var (
	_ storage.VectorSearchProvider = postgresstore.Backend{}
	_ storage.VectorSearchStore    = (*postgresstore.Store)(nil)
	_ storage.VectorSearchProvider = clickhousestore.Backend{}
	_ storage.VectorSearchStore    = (*clickhousestore.Store)(nil)
)

// The archive supplies push watermarks to replicas.
var _ storage.SyncStateStore = (*archivedb.DB)(nil)
