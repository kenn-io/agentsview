// Package archivedb combines the SQLite archive with the queries that read it.
//
// Package db owns the file: connections, schema, and session writes. Code that
// needs only those takes a *db.DB, so that an edit to a report does not rebuild
// it. Code that serves the whole archive takes a *DB or a Store.
package archivedb

import (
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/analyticsdb"
	"go.kenn.io/agentsview/internal/db/annotationdb"
	"go.kenn.io/agentsview/internal/db/artifactdb"
	"go.kenn.io/agentsview/internal/db/conversationdb"
	"go.kenn.io/agentsview/internal/db/exportdb"
	"go.kenn.io/agentsview/internal/db/frictiondb"
	"go.kenn.io/agentsview/internal/db/listingdb"
	"go.kenn.io/agentsview/internal/db/projectdb"
	"go.kenn.io/agentsview/internal/db/rebuilddb"
	"go.kenn.io/agentsview/internal/db/recalldb"
	"go.kenn.io/agentsview/internal/db/searchdb"
	"go.kenn.io/agentsview/internal/db/sourcedb"
	"go.kenn.io/agentsview/internal/db/usagedb"
)

// DB is an open archive. It has every method of its core and of the query areas.
type DB struct {
	*db.DB
	*sourcedb.Source
	*listingdb.Listing
	*projectdb.Project
	*usagedb.Usage
	*conversationdb.Conversation
	*searchdb.Searcher
	*artifactdb.Artifact
	*annotationdb.Annotation
	*recalldb.Recall
	*rebuilddb.Rebuild
	*analyticsdb.Analytics
	*exportdb.Export
	*frictiondb.Friction
}

// Wrap adds the queries to an archive that one of the db.Open functions
// returned. It passes err through, so it can take their result directly. Wrap an
// open archive once, and share the result.
func Wrap(core *db.DB, err error) (*DB, error) {
	if core == nil {
		return nil, err
	}
	usage := usagedb.New(core)
	analytics := analyticsdb.New(usage)
	return &DB{
		DB: core, Source: sourcedb.New(core), Listing: listingdb.New(core), Project: projectdb.New(core), Usage: usage, Conversation: conversationdb.New(core), Searcher: searchdb.New(core), Artifact: artifactdb.New(core), Annotation: annotationdb.New(core), Recall: recalldb.New(core), Rebuild: rebuilddb.New(core), Analytics: analytics, Export: exportdb.New(analytics), Friction: frictiondb.New(core),
	}, err
}
