package service

import (
	"context"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/frictiondb"
)

// DiagnosticAppender records failures outside agent sessions.
type DiagnosticAppender interface {
	AppendDiagnostic(context.Context, frictiondb.DiagnosticEvent) (frictiondb.DiagnosticEvent, error)
}

func (b *directBackend) AppendDiagnostic(ctx context.Context, e frictiondb.DiagnosticEvent) (frictiondb.DiagnosticEvent, error) {
	if b.local == nil {
		return frictiondb.DiagnosticEvent{}, db.ErrReadOnly
	}
	return b.local.AppendDiagnostic(ctx, e)
}
