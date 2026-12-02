package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"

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
	SetSessionExternalParent(ctx context.Context, id, parentID string) (db.SessionExternalParent, error)
	ClearSessionExternalParent(ctx context.Context, id string) (db.SessionExternalParent, error)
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
	write := func() (*db.SessionExternalParent, error) {
		var link *db.SessionExternalParent
		err := WithPendingLauncherLock(func() error {
			var err error
			link, err = b.setSessionParent(ctx, id, parentID)
			return err
		})
		return link, err
	}
	if b.engine != nil {
		return db.RetryAcrossHandoff(ctx, b.local, write)
	}
	return write()
}

func (b *directBackend) setSessionParent(
	ctx context.Context, id, parentID string,
) (*db.SessionExternalParent, error) {
	var err error
	var link db.SessionExternalParent
	if strings.TrimSpace(parentID) == "" {
		link, err = b.local.ClearSessionExternalParent(ctx, id)
	} else {
		link, err = b.local.SetSessionExternalParent(ctx, id, parentID)
	}
	if err != nil {
		return nil, err
	}
	if link.Changed && b.engine != nil {
		b.engine.NotifySessionsChanged()
	}
	if b.local != nil {
		if err := os.Remove(PendingLauncherPath(filepath.Dir(b.local.Path()), id)); err != nil && !os.IsNotExist(err) && !errors.Is(err, syscall.ENAMETOOLONG) {
			return nil, err
		}
	}
	return &link, nil
}
