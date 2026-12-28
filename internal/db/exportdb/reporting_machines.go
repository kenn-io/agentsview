package exportdb

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"strings"

	"go.kenn.io/agentsview/internal/activity"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/export"
)

const (
	cursorAccountPrefix     = "cursor-account:"
	codexCloudAccountPrefix = "codex-cloud-account:"
)

func loadReportingMachineIdentity(ctx context.Context, tx *sql.Tx, schema int, reporting string, s *reportingExportSource) error {
	if !export.IsJointReportingSchema(schema) {
		return errors.New("machine snapshots require reporting schema 5 or 6")
	}
	ids, err := db.LoadMachineIdentities(ctx, tx)
	if err != nil {
		return err
	}
	if ids.Local == "" {
		return errors.New("machine snapshots require recorded installation identity; run agentsview source sync first")
	}
	s.localMachineID, s.machineAliases, s.reportingMachineID = ids.Local, ids.Aliases, reporting
	return nil
}

// sessionOrigin returns the key a session's activity is reported under. A
// Codex cloud session fetched for an account reports under that account,
// so every archive that syncs the account names the same origin for it. It
// returns empty for a repeated copy of a chat, which no origin reports.
func (s reportingDaySource) sessionOrigin(session activity.SessionMeta, schema int) string {
	return s.origin(session, schema, s.codexCloudRepeats.activity)
}

// usageOrigin returns the key a usage row's session reports under. Usage
// of a repeated Codex cloud chat has already been narrowed to one copy by
// codexCloudUsage, so that copy reports under its account.
func (s reportingDaySource) usageOrigin(session activity.SessionMeta, schema int) string {
	return s.origin(session, schema, nil)
}

// codexCloudUsage keeps the usage of one copy of each repeated Codex cloud
// chat and reports it under the copy chosen for activity, when this range
// loaded that copy, so the activity and usage sections agree.
func (s reportingDaySource) codexCloudUsage(rows []activity.UsageRow, sessions map[string]activity.SessionMeta) []activity.UsageRow {
	if len(s.codexCloudRepeats.usageOwner) == 0 {
		return rows
	}
	out := make([]activity.UsageRow, 0, len(rows))
	for _, row := range rows {
		owner, repeated := s.codexCloudRepeats.usageOwner[row.SessionID]
		if repeated && owner == "" {
			continue
		}
		if _, loaded := sessions[owner]; repeated && loaded {
			row.SessionID = owner
		}
		out = append(out, row)
	}
	return out
}

func (s reportingDaySource) origin(session activity.SessionMeta, schema int, repeats map[string]bool) string {
	if repeats[session.SessionID] {
		return ""
	}
	if account := s.codexCloudAccounts[session.SessionID]; account != "" {
		return codexCloudAccountPrefix + account
	}
	return s.machineID(session.Machine, schema)
}

func (s reportingDaySource) machineID(machine string, schema int) string {
	machine = db.MachineIdentities{Local: s.localMachineID, Aliases: s.machineAliases}.Origin(machine, s.archiveID)
	if export.IsAccountReportingSchema(schema) && (strings.HasPrefix(machine, cursorAccountPrefix) || strings.HasPrefix(machine, "machine:") ||
		export.IsCursorReportingSchema(schema) && strings.HasPrefix(machine, codexCloudAccountPrefix)) {
		digest := sha256.Sum256([]byte(machine))
		return "machine:" + hex.EncodeToString(digest[:])
	}
	return machine
}
