package service

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.kenn.io/kit/atomicfile"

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
	started := time.Now()
	write := func() (*db.SessionExternalParent, error) {
		var link *db.SessionExternalParent
		err := b.local.WithSessionParentWriter(ctx, func(writer *db.SessionParentWriter) error {
			return WithPendingLauncherLock(ctx, filepath.Dir(b.local.Path()), func() error {
				edited, err := PendingLauncherEditedAfter(filepath.Dir(b.local.Path()), id, started)
				if err != nil {
					return err
				}
				if edited {
					current, err := writer.Get(ctx, id)
					if errors.Is(err, sql.ErrNoRows) {
						current = db.SessionExternalParent{SessionID: id}
						err = nil
					}
					link = &current
					return err
				}
				link, err = b.setSessionParent(ctx, writer, id, parentID)
				return err
			})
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
	ctx context.Context, writer *db.SessionParentWriter, id, parentID string,
) (*db.SessionExternalParent, error) {
	editPath := PendingLauncherEditPath(filepath.Dir(b.local.Path()), id)
	if err := os.MkdirAll(filepath.Dir(editPath), 0o700); err != nil {
		return nil, err
	}
	previous, readErr := os.ReadFile(editPath)
	if readErr != nil && !os.IsNotExist(readErr) {
		return nil, readErr
	}
	if err := atomicfile.WriteFile(editPath, []byte(time.Now().UTC().Format(time.RFC3339Nano)), atomicfile.WithPerm(0o600)); err != nil {
		return nil, err
	}
	var err error
	var link db.SessionExternalParent
	if strings.TrimSpace(parentID) == "" {
		link, err = writer.Clear(ctx, id)
	} else {
		link, err = writer.Set(ctx, id, parentID)
	}
	if err != nil {
		if os.IsNotExist(readErr) {
			_ = os.Remove(editPath)
		} else {
			_ = atomicfile.WriteFile(editPath, previous, atomicfile.WithPerm(0o600))
		}
		return nil, err
	}
	if err := os.Remove(PendingLauncherPath(filepath.Dir(b.local.Path()), id)); err != nil && !os.IsNotExist(err) {
		log.Printf("remove superseded launcher link: %v", err)
	}
	return &link, nil
}
