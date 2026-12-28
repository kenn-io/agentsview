package projectdb

import (
	"context"
	"database/sql"
	"fmt"

	"go.kenn.io/agentsview/internal/db"
)

// Restore automatic attribution after clearing an explicit assignment.
func (store *Project) applyRecordedRepositoryProjectTx(ctx context.Context, tx *sql.Tx, sessionID string) error {
	if sessionID == "" {
		return nil
	}
	candidates, err := db.RepositoryProjectCandidates(ctx, tx, sessionID, "")
	if err != nil || len(candidates) == 0 {
		return err
	}
	r, err := store.NewRepositoryProjectResolver(ctx, tx)
	if err != nil {
		return err
	}
	for _, c := range candidates {
		name, _, err := r.Resolve(ctx, c)
		if err != nil {
			return err
		}
		if name.Project != "" {
			if err := r.Apply(ctx, c, name); err != nil {
				return err
			}
		}
	}
	return nil
}

// PreviewRepositoryProjects uses only saved metadata and does not open sources
// or checkouts. It also works on archives created before repository names were
// persisted. Project is an exact source-label filter; empty means all labels.
func (store *Project) PreviewRepositoryProjects(ctx context.Context, project string) (db.RepositoryProjectRepair, error) {
	release, err := store.AcquireBulkRead(ctx)
	if err != nil {
		return db.RepositoryProjectRepair{}, err
	}
	defer release()
	tx, err := store.Reader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return db.RepositoryProjectRepair{}, err
	}
	defer func() { _ = tx.Rollback() }()
	return store.RepairRepositoryProjectsTx(ctx, tx, project, false)
}

// RepairRepositoryProjects changes project metadata atomically, keeping
// transcripts, message identities, and producer snapshots intact.
func (store *Project) RepairRepositoryProjects(ctx context.Context, project string) (db.RepositoryProjectRepair, error) {
	if err := store.RequireWritable(); err != nil {
		return db.RepositoryProjectRepair{}, err
	}
	store.Mu.Lock()
	defer store.Mu.Unlock()
	tx, err := store.Writer().BeginTx(ctx, nil)
	if err != nil {
		return db.RepositoryProjectRepair{}, err
	}
	defer func() { _ = tx.Rollback() }()
	report, err := store.RepairRepositoryProjectsTx(ctx, tx, project, true)
	if err != nil {
		return db.RepositoryProjectRepair{}, fmt.Errorf("repairing repository projects: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return db.RepositoryProjectRepair{}, err
	}
	return report, nil
}
