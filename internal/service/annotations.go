package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/db"
)

// SessionAnnotator writes caller-supplied session metadata: labels and
// launcher-supplied parent links. Both accept session IDs that have not
// synced yet; reads go through the session itself. Backends without a
// writable archive return db.ErrReadOnly.
type SessionAnnotator interface {
	// UpdateSessionLabels replaces the set with add, ignoring remove, when replace is true.
	UpdateSessionLabels(
		ctx context.Context, id string, add, remove []string, replace bool,
	) (*db.SessionLabels, error)
	// SetSessionParent records a launcher parent; an empty parentID removes
	// it; clearing an absent link succeeds.
	SetSessionParent(ctx context.Context, id, parentID string) (*db.SessionExternalParent, error)
}

type launcherStartKey struct{}

// WithLauncherStart preserves the start time of a launcher hook across writes.
func WithLauncherStart(ctx context.Context, started time.Time) context.Context {
	return context.WithValue(ctx, launcherStartKey{}, started)
}

// LauncherStart returns the original launcher hook start time, if present.
func LauncherStart(ctx context.Context) (time.Time, bool) {
	started, ok := ctx.Value(launcherStartKey{}).(time.Time)
	return started, ok
}

var _ SessionAnnotator = (*directBackend)(nil)

// annotationWriter is the write surface shared by *db.DB and *sync.Engine.
type annotationWriter interface {
	SetSessionLabels(ctx context.Context, id string, labels []string) (db.SessionLabels, error)
	UpdateSessionLabels(ctx context.Context, id string, add, remove []string) (db.SessionLabels, error)
}

func (b *directBackend) annotationWriter() (annotationWriter, error) {
	switch {
	case b.engine != nil:
		return b.engine, nil
	case b.local != nil:
		return b.local, nil
	}
	return nil, db.ErrReadOnly
}

func (b *directBackend) UpdateSessionLabels(
	ctx context.Context, id string, add, remove []string, replace bool,
) (*db.SessionLabels, error) {
	w, err := b.annotationWriter()
	if err != nil {
		return nil, err
	}
	var labels db.SessionLabels
	if replace {
		labels, err = w.SetSessionLabels(ctx, id, add)
	} else {
		labels, err = w.UpdateSessionLabels(ctx, id, add, remove)
	}
	if err != nil {
		return nil, err
	}
	return &labels, nil
}

func (b *directBackend) SetSessionParent(
	ctx context.Context, id, parentID string,
) (*db.SessionExternalParent, error) {
	if b.local == nil {
		return nil, db.ErrReadOnly
	}
	started, ok := LauncherStart(ctx)
	if !ok {
		started = time.Now()
	}
	write := func() (*db.SessionExternalParent, error) {
		var link *db.SessionExternalParent
		err := b.local.WithSessionParentWriter(ctx, func(writer *db.SessionParentWriter) error {
			if PendingLauncherEditedSince(filepath.Dir(b.local.Path()), id, started) {
				current, err := b.local.GetSessionExternalParent(ctx, id)
				if errors.Is(err, sql.ErrNoRows) {
					current, err = db.SessionExternalParent{SessionID: id}, nil
				}
				link = &current
				return err
			}
			var err error
			link, err = b.setSessionParent(ctx, writer, id, parentID, started)
			return err
		})
		return link, err
	}
	if b.engine != nil {
		link, err := b.engine.WriteSessionParent(ctx, func() (db.SessionExternalParent, error) {
			link, err := write()
			if err != nil {
				return db.SessionExternalParent{}, err
			}
			return *link, nil
		})
		if err != nil {
			return nil, err
		}
		return &link, nil
	}
	return write()
}

func (b *directBackend) setSessionParent(
	ctx context.Context, writer *db.SessionParentWriter, id, parentID string, started time.Time,
) (*db.SessionExternalParent, error) {
	var err error
	var link db.SessionExternalParent
	if strings.TrimSpace(parentID) == "" {
		link, err = writer.Clear(ctx, id)
	} else {
		link, err = writer.Set(ctx, id, parentID)
	}
	if err != nil {
		return nil, err
	}
	dataDir := filepath.Dir(b.local.Path())
	if err := recordPendingLauncherEdit(dataDir, id, started); err != nil {
		return nil, fmt.Errorf("record parent edit: %w", err)
	}
	if err := os.Remove(PendingLauncherPath(dataDir, id)); err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("remove superseded launcher link: %w", err)
	}
	return &link, nil
}
