package conversationdb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"go.kenn.io/agentsview/internal/activity"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/secrets"
)

const conversationVisibleCopyColumns = `,visible_digest,visible_text_bytes,visible_gap`

func conversationCopySelect(ctx context.Context, tx *sql.Tx) string {
	if db.OldDBHasColumn(ctx, tx, "conversation_messages", "visible_digest") {
		return conversationCopyColumns + conversationVisibleCopyColumns
	}
	return conversationCopyColumns + `,'',0,'visible_text_unavailable'`
}

// Empty mode preserves the existing stored-content wire format and cursors.
func ConversationTextMode(mode string) (string, error) {
	switch mode {
	case "", "stored":
		return "", nil
	case "visible":
		return mode, nil
	default:
		return "", errors.New("text mode must be stored or visible")
	}
}

func RequireConversationTextSchema(ctx context.Context, tx *sql.Tx, mode string) error {
	if mode != "visible" {
		return nil
	}
	for _, column := range []string{"visible_digest", "visible_text_bytes", "visible_gap"} {
		var present bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pragma_table_info('conversation_messages') WHERE name=?)`, column).Scan(&present); err != nil {
			return err
		}
		if !present {
			return &db.SchemaUpgradeRequiredError{Table: "conversation_messages", Column: column}
		}
	}
	return nil
}

func ConversationColumnsForMode(mode string) string {
	if mode == "visible" {
		return `session_id,message_id,CAST(revision AS TEXT),ordinal,role,NULLIF(timestamp,''),deleted,
		 CASE WHEN gap='archive_content_excluded' THEN gap WHEN visible_gap!='' THEN visible_gap ELSE gap END,
		 CASE WHEN gap='archive_content_excluded' THEN '' ELSE visible_digest END,
		 CASE WHEN gap='archive_content_excluded' THEN 0 ELSE visible_text_bytes END`
	}
	return db.ConversationChangeColumns
}

func conversationBodyColumn(mode string) string {
	if mode == "visible" {
		return "COALESCE(" + db.SQLiteDialogueExprM + ",'')"
	}
	return "m.content"
}

// conversationSessionFields selects the optional fields of a visible
// export's session context. machines is nil unless machine IDs were requested.
type conversationSessionFields struct {
	Machines     *db.MachineIdentities
	displayNames bool
}

// ConversationSessionFieldsTx validates a request for optional session fields
// and loads what they need. Only visible exports carry session context.
func ConversationSessionFieldsTx(ctx context.Context, tx *sql.Tx, mode string, machines, displayNames bool) (conversationSessionFields, error) {
	fields := conversationSessionFields{displayNames: displayNames}
	if (machines || displayNames) && mode != "visible" {
		return fields, errors.New("machine IDs and display names require visible text mode")
	}
	if !machines {
		return fields, nil
	}
	ids, err := db.LoadMachineIdentities(ctx, tx)
	if err != nil {
		return fields, fmt.Errorf("reading machine identities: %w", err)
	}
	if ids.Local == "" {
		return fields, errors.New("machine IDs require recorded installation identity; run agentsview source sync first")
	}
	fields.Machines = &ids
	return fields, nil
}

func attachConversationSessions(ctx context.Context, tx *sql.Tx, archiveID string, changes []db.ConversationChange, fields conversationSessionFields) error {
	sessions := make(map[string]*db.ConversationSession)
	for i := range changes {
		change := &changes[i]
		if change.Deleted {
			continue
		}
		session, ok := sessions[change.SessionID]
		if !ok {
			var meta activity.SessionMeta
			var machine, name string
			if err := tx.QueryRowContext(ctx, `SELECT agent,is_automated,relationship_type='subagent',machine,COALESCE(display_name,session_name,'') FROM sessions WHERE id=?`, change.SessionID).Scan(&meta.Agent, &meta.IsAutomated, &meta.IsSubagent, &machine, &name); err != nil {
				return err
			}
			session = &db.ConversationSession{Agent: meta.Agent, Automation: meta.ActivityCategory()}
			if fields.Machines != nil {
				session.MachineID = fields.Machines.Origin(machine, archiveID)
			}
			if fields.displayNames {
				session.DisplayName = secrets.Redact(db.SanitizeUTF8(name))
			}
			sessions[change.SessionID] = session
		}
		change.Session = session
	}
	return nil
}
