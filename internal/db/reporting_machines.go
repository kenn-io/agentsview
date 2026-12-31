package db

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/parser"
)

// MachineIdentities maps a session's stored machine key to the identity of
// the machine it originated on. Schema 5 reporting and the change stream
// use the same identities.
type MachineIdentities struct {
	// local is this installation's identity, or empty when the archive has
	// none recorded.
	Local   string
	Aliases map[string]string
	devices map[string]bool
}

func LoadMachineIdentities(ctx context.Context, tx *sql.Tx) (MachineIdentities, error) {
	var ids MachineIdentities
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE((SELECT value FROM pg_sync_state
		WHERE key = 'artifact_local_installation_id'), '')`).Scan(&ids.Local); err != nil {
		return ids, err
	}
	if strings.TrimSpace(ids.Local) == "" {
		ids.Local = ""
	}
	// A remote host's recorded origin names its sessions; an adopted alias
	// redirects a former name of this archive. Aliases win, ordered last.
	rows, err := tx.QueryContext(ctx, `
		SELECT substr(key, length('machine_origin:') + 1), value, 0
		FROM pg_sync_state WHERE key LIKE 'machine\_origin:%' ESCAPE '\'
		UNION ALL
		SELECT substr(key, length('machine_alias:') + 1), value, 1
		FROM pg_sync_state WHERE key LIKE 'machine\_alias:%' ESCAPE '\'
		ORDER BY 3`)
	if err != nil {
		return ids, err
	}
	defer rows.Close()
	ids.Aliases = make(map[string]string)
	for rows.Next() {
		var alias, id string
		var adopted int
		if err := rows.Scan(&alias, &id, &adopted); err != nil {
			return ids, err
		}
		ids.Aliases[alias] = id
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return ids, err
	}
	var sources []string
	for _, table := range []string{"archive_session_provenance", "raw_archive_roots"} {
		exists, err := TxHasTable(ctx, tx, table)
		if err != nil {
			return ids, err
		}
		if exists {
			sources = append(sources, "SELECT device_id FROM "+table)
		}
	}
	if len(sources) == 0 {
		return ids, nil
	}
	rows, err = tx.QueryContext(ctx, strings.Join(sources, " UNION "))
	if err != nil {
		return ids, err
	}
	defer rows.Close()
	ids.devices = make(map[string]bool)
	for rows.Next() {
		var device string
		if err := rows.Scan(&device); err != nil {
			return ids, err
		}
		ids.devices[strings.ToLower(device)] = true
	}
	return ids, errors.Join(rows.Err(), rows.Close())
}

// Origin returns the originating machine identity for a stored machine key.
// Usage recorded without a session belongs to the archive itself. It returns
// empty for this installation's own sessions when no local identity is
// recorded.
func (m MachineIdentities) Origin(machine, archiveID string) string {
	if machine == "" {
		return "archive:" + archiveID
	}
	if machine == "local" {
		return m.Local
	}
	if canonical := m.Aliases[machine]; canonical != "" {
		return canonical
	}
	return machine
}

func (m MachineIdentities) Locality(agent, machine, archiveID, host string) string {
	if host == "" || parser.IsAccountHostedAgent(parser.AgentType(agent)) {
		return "unknown"
	}
	origin := m.Origin(machine, archiveID)
	if strings.EqualFold(origin, host) {
		return "local"
	}
	if machine != "local" && m.Aliases[machine] == "" && !m.devices[strings.ToLower(machine)] && (m.Local == "" || !strings.EqualFold(machine, m.Local)) {
		return "unknown"
	}
	if config.ValidateInstallationID(origin) == nil {
		return "foreign"
	}
	return "unknown"
}
