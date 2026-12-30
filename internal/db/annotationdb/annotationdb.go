// Package annotationdb reads and changes what is recorded about sessions beside
// their transcripts: pins, stars, insights, secret findings and commit links.
package annotationdb

import "go.kenn.io/agentsview/internal/db"

// Annotation holds the annotation queries of an open archive.
type Annotation struct {
	*db.DB
}

// New returns the annotation queries of core.
func New(core *db.DB) *Annotation { return &Annotation{DB: core} }
