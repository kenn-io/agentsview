package postgres

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"

	"go.kenn.io/agentsview/internal/db"
)

const pushComparisonBatchSize = 900

type pushFrictionComparison struct {
	Count        int
	RulesVersion string
	Hash         string
}

type pushSessionOwner struct {
	Machine     string
	OwnerMarker string
}

type pushMessageComparison struct {
	MessageContentHash      map[string]string
	MessageRoleTime         map[string]string
	MessageFlags            map[string]string
	MessageDialogue         map[string]string
	MessageTokenFingerprint map[string]string
	ToolCallFingerprint     map[string]string
	ToolResultFingerprint   map[string]string
	UsageEventFingerprint   map[string]string
	Friction                map[string]pushFrictionComparison
	Owners                  map[string]pushSessionOwner
}

type pushLocalMessageFingerprint struct {
	Sum           int64
	Max           int64
	Min           int64
	ContentHashFP string
	RoleTimeFP    string
	FlagsFP       string
	SystemFP      string
	ToolCallCount int
	ToolCallSum   int64
	ToolCallFP    string
	ToolResultFP  string
	TokenFP       string
	UsageEventFP  string
	// PlanUsageFP is the archive's session_plan_usage row as
	// db.PlanUsageFingerprints renders it. It is omitted when empty so
	// sessions without plan usage keep their stored fingerprints.
	PlanUsageFP string `json:",omitzero"`
	// SessionTotalFP is the archive's session_usage_totals row as
	// db.SessionUsageTotalFingerprints renders it, omitted when empty for
	// the same reason.
	SessionTotalFP string             `json:",omitzero"`
	DialogueFP     string             `json:",omitzero"`
	CommitLinks    []db.CommitLinkRow `json:",omitzero"`
	ImageText      []db.ImageTextRow  `json:",omitzero"`
}

func localSessionDependencyPushFingerprint(
	ctx context.Context,
	local *db.DB,
	sessionID string,
	usageEventFingerprint string,
	usageKnown bool,
) (string, error) {
	msgFP, err := localPushMessageFingerprint(ctx,
		local, sessionID, usageEventFingerprint, usageKnown,
	)
	if err != nil {
		return "", err
	}
	findings, err := local.SessionSecretFindings(ctx, sessionID)
	if err != nil {
		return "", fmt.Errorf("reading local secret findings: %w", err)
	}
	pins, err := local.ListPinnedMessages(ctx, sessionID, "")
	if err != nil {
		return "", fmt.Errorf("reading local pinned messages: %w", err)
	}
	return hashLocalDependencyPayload(msgFP, findings, pins)
}

// hashLocalDependencyPayload is the shared final step of the per-session
// and batched dependency fingerprints. The JSON encoding is the persisted
// fingerprint format: any change re-pushes every session on the next push.
func hashLocalDependencyPayload(
	msgFP pushLocalMessageFingerprint,
	findings []db.SecretFinding,
	pins []db.PinnedMessage,
) (string, error) {
	payload := struct {
		Messages       pushLocalMessageFingerprint
		SecretFindings []db.SecretFinding
		Pins           []db.PinnedMessage
	}{
		Messages:       msgFP,
		SecretFindings: findings,
		Pins:           pins,
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("encoding local dependency fingerprint: %w", err)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

// localPushDependencyState holds one chunk's worth of prefetched local
// fingerprint inputs. The push loop fingerprints every candidate session on
// every push; reading these per session (a dozen point queries each) took
// minutes on a full push, so the loop prefetches them in batched queries.
// Values must match the per-session methods byte for byte — see the
// batched twins in internal/db for the identity contract.
type localPushDependencyState struct {
	contentAgg      map[string]db.MessageContentAggregate
	contentHashFP   map[string]string
	roleTimeFP      map[string]string
	flagsFP         map[string]string
	dialogueFP      map[string]string
	systemFP        map[string]string
	tokenFP         map[string]string
	toolCallCount   map[string]int
	toolCallSum     map[string]int64
	toolCallFP      map[string]string
	toolResultFP    map[string]string
	secretFindings  map[string][]db.SecretFinding
	pins            map[string][]db.PinnedMessage
	planUsageFP     map[string]string
	sessionTotalFP  map[string]string
	commitLinks     map[string][]db.CommitLinkRow
	imageText       map[string][]db.ImageTextRow
	externalParents map[string]string
}

func readLocalPushDependencyState(
	ctx context.Context, local *db.DB, sessionIDs []string,
) (*localPushDependencyState, error) {
	st := &localPushDependencyState{}
	var err error
	if st.contentAgg, err = local.MessageContentFingerprints(ctx, sessionIDs); err != nil {
		return nil, fmt.Errorf("computing local content fingerprints: %w", err)
	}
	if st.contentHashFP, err = local.MessageContentHashFingerprints(ctx, sessionIDs); err != nil {
		return nil, fmt.Errorf("computing local content hash fingerprints: %w", err)
	}
	if st.roleTimeFP, err = local.MessageRoleTimeFingerprintsWithTimestampNormalizer(ctx,
		sessionIDs, db.PGPushTimestampFingerprintText,
	); err != nil {
		return nil, fmt.Errorf("computing local role/time fingerprints: %w", err)
	}
	if st.flagsFP, err = local.MessageFlagsFingerprints(ctx, sessionIDs); err != nil {
		return nil, fmt.Errorf(
			"computing local message flags fingerprints: %w", err,
		)
	}
	if st.systemFP, err = local.SystemMessageFingerprints(ctx, sessionIDs); err != nil {
		return nil, fmt.Errorf(
			"computing local system message fingerprints: %w", err,
		)
	}
	if st.tokenFP, err = local.MessageTokenFingerprints(ctx, sessionIDs); err != nil {
		return nil, fmt.Errorf("computing local token fingerprints: %w", err)
	}
	if st.toolCallCount, err = local.ToolCallCounts(ctx, sessionIDs); err != nil {
		return nil, fmt.Errorf("counting local tool_calls: %w", err)
	}
	if st.toolCallSum, err = local.ToolCallContentFingerprints(ctx, sessionIDs); err != nil {
		return nil, fmt.Errorf(
			"computing local tool_call content fingerprints: %w", err,
		)
	}
	if st.toolCallFP, err = local.ToolCallFingerprints(ctx, sessionIDs); err != nil {
		return nil, fmt.Errorf("computing local tool_call fingerprints: %w", err)
	}
	if st.toolResultFP, err = local.ToolResultEventFingerprintsWithTimestampNormalizer(ctx,
		sessionIDs, db.PGPushTimestampFingerprintText,
	); err != nil {
		return nil, fmt.Errorf(
			"computing local tool_result_event fingerprints: %w", err,
		)
	}
	if st.secretFindings, err = local.SessionSecretFindingsBySession(
		ctx, sessionIDs,
	); err != nil {
		return nil, fmt.Errorf("reading local secret findings: %w", err)
	}
	if st.pins, err = local.PinnedMessagesBySession(ctx, sessionIDs); err != nil {
		return nil, fmt.Errorf("reading local pinned messages: %w", err)
	}
	if st.planUsageFP, err = local.PlanUsageFingerprints(ctx, sessionIDs); err != nil {
		return nil, fmt.Errorf("computing local plan usage fingerprints: %w", err)
	}
	if st.sessionTotalFP, err = local.SessionUsageTotalFingerprints(ctx, sessionIDs); err != nil {
		return nil, fmt.Errorf("computing local session total fingerprints: %w", err)
	}
	if st.dialogueFP, err = local.MessageDialogueFingerprints(ctx, sessionIDs); err != nil {
		return nil, fmt.Errorf("computing local dialogue fingerprints: %w", err)
	}
	if st.commitLinks, err = local.SessionCommitLinkRowsBySession(ctx, sessionIDs); err != nil {
		return nil, err
	}
	if st.imageText, err = local.SessionImageTextRowsBySession(ctx, sessionIDs); err != nil {
		return nil, fmt.Errorf("reading local image text: %w", err)
	}
	if st.externalParents, err = local.SessionExternalParentsBySession(ctx, sessionIDs); err != nil {
		return nil, fmt.Errorf("reading external parents: %w", err)
	}
	return st, nil
}

// dependencyFingerprint assembles the same fingerprint as
// localSessionDependencyPushFingerprint from the prefetched maps. local is
// only queried on the usageKnown=false fallback, which the push loop never
// takes (it prefetches usage fingerprints for every candidate).
func (st *localPushDependencyState) dependencyFingerprint(
	ctx context.Context,
	local *db.DB,
	sessionID string,
	usageEventFingerprint string,
	usageKnown bool,
) (string, error) {
	agg := st.contentAgg[sessionID]
	msgFP := pushLocalMessageFingerprint{
		Sum:            agg.Sum,
		Max:            agg.Max,
		Min:            agg.Min,
		ContentHashFP:  st.contentHashFP[sessionID],
		RoleTimeFP:     st.roleTimeFP[sessionID],
		FlagsFP:        st.flagsFP[sessionID],
		SystemFP:       st.systemFP[sessionID],
		ToolCallCount:  st.toolCallCount[sessionID],
		ToolCallSum:    st.toolCallSum[sessionID],
		ToolCallFP:     st.toolCallFP[sessionID],
		ToolResultFP:   st.toolResultFP[sessionID],
		TokenFP:        st.tokenFP[sessionID],
		PlanUsageFP:    st.planUsageFP[sessionID],
		SessionTotalFP: st.sessionTotalFP[sessionID],
		DialogueFP:     st.dialogueFP[sessionID],
		CommitLinks:    st.commitLinks[sessionID],
		ImageText:      st.imageText[sessionID],
	}
	if usageKnown {
		msgFP.UsageEventFP = usageEventFingerprint
	} else {
		var err error
		msgFP.UsageEventFP, err = localUsageEventPGFingerprint(ctx, local, sessionID)
		if err != nil {
			return "", fmt.Errorf(
				"computing local usage event fingerprint: %w", err,
			)
		}
	}
	return hashLocalDependencyPayload(
		msgFP, st.secretFindings[sessionID], st.pins[sessionID],
	)
}

func localPushMessageFingerprint(ctx context.Context,
	local *db.DB,
	sessionID string,
	usageEventFingerprint string,
	usageKnown bool,
) (pushLocalMessageFingerprint, error) {
	fp := pushLocalMessageFingerprint{}
	links, err := local.SessionCommitLinkRows(ctx, sessionID)
	if err != nil {
		return fp, err
	}
	fp.CommitLinks = links
	if fp.ImageText, err = local.SessionImageTextRows(ctx, sessionID); err != nil {
		return fp, fmt.Errorf("reading local image text: %w", err)
	}
	fp.Sum, fp.Max, fp.Min, err = local.MessageContentFingerprint(ctx, sessionID)
	if err != nil {
		return fp, fmt.Errorf("computing local content fingerprint: %w", err)
	}
	fp.ContentHashFP, err = local.MessageContentHashFingerprint(ctx, sessionID)
	if err != nil {
		return fp, fmt.Errorf("computing local content hash fingerprint: %w", err)
	}
	fp.RoleTimeFP, err = localMessageRoleTimePGFingerprint(ctx, local, sessionID)
	if err != nil {
		return fp, fmt.Errorf("computing local role/time fingerprint: %w", err)
	}
	fp.FlagsFP, err = local.MessageFlagsFingerprint(ctx, sessionID)
	if err != nil {
		return fp, fmt.Errorf("computing local message flags fingerprint: %w", err)
	}
	fp.SystemFP, err = local.SystemMessageFingerprint(ctx, sessionID)
	if err != nil {
		return fp, fmt.Errorf("computing local system message fingerprint: %w", err)
	}
	fp.ToolCallCount, err = local.ToolCallCount(ctx, sessionID)
	if err != nil {
		return fp, fmt.Errorf("counting local tool_calls: %w", err)
	}
	fp.ToolCallSum, err = local.ToolCallContentFingerprint(ctx, sessionID)
	if err != nil {
		return fp, fmt.Errorf("computing local tool_call content fingerprint: %w", err)
	}
	fp.ToolCallFP, err = local.ToolCallFingerprint(ctx, sessionID)
	if err != nil {
		return fp, fmt.Errorf("computing local tool_call fingerprint: %w", err)
	}
	fp.ToolResultFP, err = localToolResultEventPGFingerprint(ctx, local, sessionID)
	if err != nil {
		return fp, fmt.Errorf("computing local tool_result_event fingerprint: %w", err)
	}
	fp.TokenFP, err = local.MessageTokenFingerprint(ctx, sessionID)
	if err != nil {
		return fp, fmt.Errorf("computing local token fingerprint: %w", err)
	}
	planUsageFP, err := local.PlanUsageFingerprints(ctx, []string{sessionID})
	if err != nil {
		return fp, fmt.Errorf("computing local plan usage fingerprint: %w", err)
	}
	dialogueFP, err := local.MessageDialogueFingerprints(ctx, []string{sessionID})
	if err != nil {
		return fp, fmt.Errorf("computing local dialogue fingerprint: %w", err)
	}
	sessionTotalFP, err := local.SessionUsageTotalFingerprints(ctx, []string{sessionID})
	if err != nil {
		return fp, fmt.Errorf("computing local session total fingerprint: %w", err)
	}
	fp.DialogueFP = dialogueFP[sessionID]
	fp.PlanUsageFP = planUsageFP[sessionID]
	fp.SessionTotalFP = sessionTotalFP[sessionID]
	if usageKnown {
		fp.UsageEventFP = usageEventFingerprint
		return fp, nil
	}
	fp.UsageEventFP, err = localUsageEventPGFingerprint(ctx, local, sessionID)
	if err != nil {
		return fp, fmt.Errorf("computing local usage event fingerprint: %w", err)
	}
	return fp, nil
}

func readPushSessionMessageComparisons(
	ctx context.Context,
	tx *sql.Tx,
	sessionIDs []string,
	includeFriction bool,
	includeUsage bool,
) (*pushMessageComparison, error) {
	return readPushSessionMessageComparisonsWithConn(ctx, nil, tx, sessionIDs, includeFriction, includeUsage)
}

func readPushSessionMessageComparisonsWithConn(
	ctx context.Context,
	conn *sql.Conn,
	tx *sql.Tx,
	sessionIDs []string,
	includeFriction bool,
	includeUsage bool,
) (*pushMessageComparison, error) {
	comparisons := &pushMessageComparison{
		MessageContentHash:      make(map[string]string, len(sessionIDs)),
		MessageRoleTime:         make(map[string]string, len(sessionIDs)),
		MessageFlags:            make(map[string]string, len(sessionIDs)),
		MessageDialogue:         make(map[string]string, len(sessionIDs)),
		MessageTokenFingerprint: make(map[string]string, len(sessionIDs)),
		ToolCallFingerprint:     make(map[string]string, len(sessionIDs)),
		ToolResultFingerprint:   make(map[string]string, len(sessionIDs)),
		UsageEventFingerprint:   make(map[string]string, len(sessionIDs)),
		Friction:                make(map[string]pushFrictionComparison, len(sessionIDs)),
		Owners:                  make(map[string]pushSessionOwner, len(sessionIDs)),
	}

	for i := 0; i < len(sessionIDs); i += pushComparisonBatchSize {
		end := min(i+pushComparisonBatchSize, len(sessionIDs))
		chunk := sessionIDs[i:end]

		wave1 := make([]pgBatchQuery, 0, 3)
		if includeFriction {
			wave1 = append(wave1, pushFrictionComparisonQuery(chunk, comparisons.Friction, comparisons.Owners))
		}
		wave1 = append(wave1,
			pushMessageContentHashQuery(chunk, comparisons.MessageContentHash),
		)
		if includeUsage {
			wave1 = append(wave1, pushUsageEventFingerprintQuery(chunk, comparisons.UsageEventFingerprint))
		}
		if err := runPGBatchQueries(ctx, conn, tx, wave1); err != nil {
			return nil, err
		}

		eligible := make([]string, 0, len(chunk))
		for _, id := range chunk {
			if comparisons.MessageContentHash[id] != "" {
				eligible = append(eligible, id)
			}
		}
		if len(eligible) == 0 {
			continue
		}
		wave2 := []pgBatchQuery{
			pushMessageRoleTimeQuery(eligible, comparisons.MessageRoleTime),
			pushMessageFlagQuery(eligible, comparisons.MessageFlags),
			pushMessageDialogueQuery(eligible, comparisons.MessageDialogue),
			pushMessageTokenQuery(eligible, comparisons.MessageTokenFingerprint),
			pushToolCallFingerprintQuery(eligible, comparisons.ToolCallFingerprint),
			pushToolResultEventFingerprintQuery(eligible, comparisons.ToolResultFingerprint),
		}
		if err := runPGBatchQueries(ctx, conn, tx, wave2); err != nil {
			return nil, err
		}
	}

	return comparisons, nil
}

func pushFrictionComparisonQuery(
	sessionIDs []string,
	out map[string]pushFrictionComparison,
	owners map[string]pushSessionOwner,
) pgBatchQuery {
	return pgBatchQuery{
		sql: `
		SELECT id, machine, owner_marker, friction_count, friction_rules_version, friction_hash
		FROM sessions WHERE id = ANY($1)`,
		args: []any{sessionIDs},
		scan: func(rows pgRows) error {
			for rows.Next() {
				var id string
				var machine, ownerMarker sql.NullString
				var friction pushFrictionComparison
				if err := rows.Scan(&id, &machine, &ownerMarker, &friction.Count, &friction.RulesVersion, &friction.Hash); err != nil {
					return err
				}
				out[id] = friction
				if owners != nil {
					owners[id] = pushSessionOwner{
						Machine:     machine.String,
						OwnerMarker: ownerMarker.String,
					}
				}
			}
			return rows.Err()
		},
	}
}

func loadPushFrictionComparisons(
	ctx context.Context, tx *sql.Tx, sessionIDs []string,
	out map[string]pushFrictionComparison,
) error {
	if err := runPGBatchQueries(ctx, nil, tx, []pgBatchQuery{
		pushFrictionComparisonQuery(sessionIDs, out, nil),
	}); err != nil {
		return fmt.Errorf("reading pg friction metadata: %w", err)
	}
	return nil
}

// sessionFrictionUnchanged must run before pushSession replaces the metadata.
func sessionFrictionUnchanged(
	ctx context.Context, tx *sql.Tx, sess db.Session,
	comparisons *pushMessageComparison,
) (bool, error) {
	var existing map[string]pushFrictionComparison
	if comparisons != nil {
		existing = comparisons.Friction
	} else {
		existing = make(map[string]pushFrictionComparison, 1)
		if err := loadPushFrictionComparisons(ctx, tx, []string{sess.ID}, existing); err != nil {
			return false, err
		}
	}
	previous, ok := existing[sess.ID]
	return ok && previous == (pushFrictionComparison{
		Count: sess.FrictionCount, RulesVersion: sess.FrictionRulesVersion, Hash: sess.FrictionHash,
	}), nil
}

func pushMessageContentHashQuery(
	sessionIDs []string,
	out map[string]string,
) pgBatchQuery {
	return pgBatchQuery{
		sql: `
		SELECT session_id, ordinal, sha256(convert_to(content, 'UTF8')),
			content_length
		FROM messages
		WHERE session_id = ANY($1)
		ORDER BY session_id, ordinal ASC
	`,
		args: []any{sessionIDs},
		scan: func(rows pgRows) error {
			builders := make(map[string]*strings.Builder, len(sessionIDs))
			for rows.Next() {
				var sessionID string
				var ordinal, contentLength int
				var content pushDigest
				if err := rows.Scan(&sessionID, &ordinal, &content, &contentLength); err != nil {
					return err
				}
				b := builders[sessionID]
				if b == nil {
					b = &strings.Builder{}
					builders[sessionID] = b
				}
				fmt.Fprintf(b, "%d|%d|%s;", ordinal, contentLength, content)
			}
			if err := rows.Err(); err != nil {
				return err
			}
			for sessionID, b := range builders {
				out[sessionID] = b.String()
			}
			return nil
		},
	}
}

func pushMessageRoleTimeQuery(
	sessionIDs []string,
	out map[string]string,
) pgBatchQuery {
	return pgBatchQuery{
		sql: `
		SELECT session_id, ordinal, role, timestamp
		 FROM messages
		WHERE session_id = ANY($1)
		ORDER BY session_id, ordinal ASC
	`,
		args: []any{sessionIDs},
		scan: func(rows pgRows) error {
			builders := make(map[string]*strings.Builder, len(sessionIDs))
			for rows.Next() {
				var sessionID string
				var ordinal int
				var role string
				var timestamp sql.NullTime
				if err := rows.Scan(&sessionID, &ordinal, &role, &timestamp); err != nil {
					return err
				}
				timestampText := ""
				if timestamp.Valid {
					timestampText = db.PGPushTimestampFingerprintText(
						FormatISO8601(timestamp.Time),
					)
				}
				b := builders[sessionID]
				if b == nil {
					b = &strings.Builder{}
					builders[sessionID] = b
				}
				fmt.Fprintf(
					b, "%d|%d:%s|%d:%s;",
					ordinal, len(role), role, len(timestampText), timestampText,
				)
			}
			if err := rows.Err(); err != nil {
				return err
			}
			for sessionID, b := range builders {
				out[sessionID] = b.String()
			}
			return nil
		},
	}
}

func pushMessageFlagQuery(
	sessionIDs []string,
	out map[string]string,
) pgBatchQuery {
	return pgBatchQuery{
		sql: `
		SELECT session_id, ordinal, is_system, has_thinking, has_tool_use,
			sha256(convert_to(thinking_text, 'UTF8'))
		 FROM messages
		WHERE session_id = ANY($1)
		ORDER BY session_id, ordinal ASC
	`,
		args: []any{sessionIDs},
		scan: func(rows pgRows) error {
			builders := make(map[string]*strings.Builder, len(sessionIDs))
			for rows.Next() {
				var sessionID string
				var ordinal int
				var isSystem, hasThinking, hasToolUse bool
				var thinkingText pushDigest
				if err := rows.Scan(
					&sessionID, &ordinal, &isSystem, &hasThinking, &hasToolUse,
					&thinkingText,
				); err != nil {
					return err
				}
				b := builders[sessionID]
				if b == nil {
					b = &strings.Builder{}
					builders[sessionID] = b
				}
				fmt.Fprintf(
					b, "%d|%t|%t|%t|%s;", ordinal, isSystem, hasThinking,
					hasToolUse, thinkingText,
				)
			}
			if err := rows.Err(); err != nil {
				return err
			}
			for sessionID, b := range builders {
				out[sessionID] = b.String()
			}
			return nil
		},
	}
}

func pushMessageTokenQuery(
	sessionIDs []string,
	out map[string]string,
) pgBatchQuery {
	return pgBatchQuery{
		sql: `
		SELECT session_id, ordinal, model, reasoning_effort, provider_id, token_usage, context_tokens,
			output_tokens, has_context_tokens, has_output_tokens,
			claude_message_id, claude_request_id,
			source_type, source_subtype, prompt_source, direct_skills, source_uuid,
			source_parent_uuid, is_sidechain, is_compact_boundary
		 FROM messages
		WHERE session_id = ANY($1)
		ORDER BY session_id, ordinal ASC
	`,
		args: []any{sessionIDs},
		scan: func(rows pgRows) error {
			builders := make(map[string]*strings.Builder, len(sessionIDs))
			for rows.Next() {
				var sessionID string
				var ordinal, contextTokens, outputTokens int
				var model, reasoningEffort, providerID, tokenUsage string
				var hasContextTokens, hasOutputTokens bool
				var claudeMsgID, claudeReqID string
				var srcType, srcSubtype, promptSource, directSkills, srcUUID, srcParentUUID string
				var isSidechain, isCompactBoundary bool
				if err := rows.Scan(
					&sessionID, &ordinal, &model, &reasoningEffort, &providerID, &tokenUsage, &contextTokens,
					&outputTokens, &hasContextTokens, &hasOutputTokens,
					&claudeMsgID, &claudeReqID,
					&srcType, &srcSubtype, &promptSource, &directSkills, &srcUUID, &srcParentUUID,
					&isSidechain, &isCompactBoundary,
				); err != nil {
					return err
				}
				b := builders[sessionID]
				if b == nil {
					b = &strings.Builder{}
					builders[sessionID] = b
				}
				fmt.Fprintf(
					b,
					"%d|%d:%s|%d:%s|%d:%s|%d:%s|%d|%d|%t|%t|%d:%s|%d:%s|"+
						"%d:%s|%d:%s|%d:%s|%d:%s|%d:%s|%t|%t;",
					ordinal,
					len(model), model,
					len(reasoningEffort), reasoningEffort,
					len(providerID), providerID,
					len(tokenUsage), tokenUsage,
					contextTokens, outputTokens,
					hasContextTokens, hasOutputTokens,
					len(claudeMsgID), claudeMsgID, len(claudeReqID), claudeReqID,
					len(srcType), srcType,
					len(srcSubtype), srcSubtype,
					len(promptSource), promptSource,
					len(srcUUID), srcUUID,
					len(srcParentUUID), srcParentUUID,
					isSidechain, isCompactBoundary,
				)
				if directSkills != "" {
					fmt.Fprintf(b, "skills%d:%s;", len(directSkills), directSkills)
				}
			}
			if err := rows.Err(); err != nil {
				return err
			}
			for sessionID, b := range builders {
				out[sessionID] = b.String()
			}
			return nil
		},
	}
}

func pushToolCallFingerprintQuery(
	sessionIDs []string,
	out map[string]string,
) pgBatchQuery {
	return pgBatchQuery{
		sql: `
		SELECT session_id, message_ordinal, call_index, tool_name, category,
			tool_use_id, sha256(convert_to(COALESCE(input_json, ''), 'UTF8')),
			COALESCE(skill_name, ''), COALESCE(subagent_session_id, ''),
			COALESCE(result_content_length, 0),
			sha256(convert_to(COALESCE(result_content, ''), 'UTF8')),
			sha256(convert_to(COALESCE(file_path, ''), 'UTF8')), COALESCE(observed_outcome, ''), COALESCE(observed_repeat, ''), COALESCE(sequence_ending, '')
		 FROM tool_calls
		WHERE session_id = ANY($1)
		ORDER BY session_id, message_ordinal ASC, call_index ASC
	`,
		args: []any{sessionIDs},
		scan: func(rows pgRows) error {
			builders := make(map[string]*strings.Builder, len(sessionIDs))
			for rows.Next() {
				var sessionID string
				var messageOrdinal, callIndex, resultContentLength int
				var toolName, category, toolUseID string
				var inputJSON, resultContent, filePath pushDigest
				var skillName, subagentSessionID string
				var observedOutcome, observedRepeat, sequenceEnding string
				if err := rows.Scan(
					&sessionID, &messageOrdinal, &callIndex, &toolName,
					&category, &toolUseID, &inputJSON,
					&skillName, &subagentSessionID, &resultContentLength,
					&resultContent, &filePath, &observedOutcome, &observedRepeat, &sequenceEnding,
				); err != nil {
					return err
				}
				b := builders[sessionID]
				if b == nil {
					b = &strings.Builder{}
					builders[sessionID] = b
				}
				db.AppendToolCallFingerprintFields(b, db.ToolCallFingerprintFields{
					MessageOrdinal:      messageOrdinal,
					CallIndex:           callIndex,
					ToolName:            toolName,
					Category:            category,
					ToolUseID:           toolUseID,
					InputValue:          string(inputJSON),
					SkillName:           skillName,
					SubagentSessionID:   subagentSessionID,
					ResultContentLength: resultContentLength,
					ResultValue:         string(resultContent),
					FilePathValue:       string(filePath),
					ObservedOutcome:     observedOutcome,
					ObservedRepeat:      observedRepeat,
					SequenceEnding:      sequenceEnding,
				})
			}
			if err := rows.Err(); err != nil {
				return err
			}
			for sessionID, b := range builders {
				out[sessionID] = b.String()
			}
			return nil
		},
	}
}

// pushUsageEventFingerprintQuery sorts each session's encoded records, so
// the local side must come from db.SortedUsageEventFingerprints with
// pgUsageEventTimestampFingerprintText.
func pushUsageEventFingerprintQuery(
	sessionIDs []string,
	out map[string]string,
) pgBatchQuery {
	return pgBatchQuery{
		sql: `
		SELECT session_id, message_ordinal, source, model, provider_id,
			input_tokens, output_tokens,
			cache_creation_input_tokens, cache_read_input_tokens,
			reasoning_tokens, cost_microdollars, cost_status, cost_source,
			occurred_at, dedup_key
		 FROM usage_events
		WHERE session_id = ANY($1)
`,
		args: []any{sessionIDs},
		scan: func(rows pgRows) error {
			records := make(map[string][]string, len(sessionIDs))
			for rows.Next() {
				var sessionID string
				var ordinal sql.NullInt64
				var source, model, providerID, costStatus, costSource string
				var inputTokens, outputTokens int
				var cacheCreationInputTokens, cacheReadInputTokens int
				var reasoningTokens int
				var cost sql.NullInt64
				var occurredAt sql.NullTime
				var dedupKey sql.NullString
				if err := rows.Scan(
					&sessionID, &ordinal, &source, &model, &providerID,
					&inputTokens, &outputTokens,
					&cacheCreationInputTokens, &cacheReadInputTokens,
					&reasoningTokens, &cost, &costStatus, &costSource,
					&occurredAt, &dedupKey,
				); err != nil {
					return err
				}
				occurred := ""
				if occurredAt.Valid {
					occurred = FormatISO8601(occurredAt.Time)
				}
				record := fmt.Sprintf(
					"%t|%d|%d:%s|%d:%s|%d:%s|%d|%d|%d|%d|%d|%t|%d|%d:%s|%d:%s|%d:%s|%d:%s;",
					ordinal.Valid,
					ordinal.Int64,
					len(source), source,
					len(model), model,
					len(providerID), providerID,
					inputTokens,
					outputTokens,
					cacheCreationInputTokens,
					cacheReadInputTokens,
					reasoningTokens,
					cost.Valid,
					cost.Int64,
					len(costStatus), costStatus,
					len(costSource), costSource,
					len(occurred), occurred,
					len(dedupKey.String), dedupKey.String,
				)
				records[sessionID] = append(records[sessionID], record)
			}
			if err := rows.Err(); err != nil {
				return err
			}
			for sessionID, events := range records {
				slices.Sort(events)
				out[sessionID] = strings.Join(events, "")
			}
			return nil
		},
	}
}

func pushToolResultEventFingerprintQuery(
	sessionIDs []string,
	out map[string]string,
) pgBatchQuery {
	return pgBatchQuery{
		sql: `
		SELECT session_id, tool_call_message_ordinal, call_index, event_index,
			COALESCE(tool_use_id, ''), COALESCE(agent_id, ''),
			COALESCE(subagent_session_id, ''), source, status,
			sha256(convert_to(content, 'UTF8')), content_length, timestamp
		 FROM tool_result_events
		WHERE session_id = ANY($1)
		ORDER BY session_id, tool_call_message_ordinal ASC, call_index ASC, event_index ASC
	`,
		args: []any{sessionIDs},
		scan: func(rows pgRows) error {
			builders := make(map[string]*strings.Builder, len(sessionIDs))
			for rows.Next() {
				var sessionID string
				var messageOrdinal, callIndex, eventIndex, contentLength int
				var toolUseID, agentID, subagentSessionID string
				var source, status string
				var content pushDigest
				var timestamp sql.NullTime
				if err := rows.Scan(
					&sessionID, &messageOrdinal, &callIndex, &eventIndex,
					&toolUseID, &agentID, &subagentSessionID,
					&source, &status, &content, &contentLength, &timestamp,
				); err != nil {
					return err
				}
				b := builders[sessionID]
				if b == nil {
					b = &strings.Builder{}
					builders[sessionID] = b
				}
				timestampText := ""
				if timestamp.Valid {
					timestampText = FormatISO8601(timestamp.Time)
				}
				toolUseID = db.SanitizeUTF8(toolUseID)
				agentID = db.SanitizeUTF8(agentID)
				subagentSessionID = db.SanitizeUTF8(subagentSessionID)
				source = db.SanitizeUTF8(source)
				status = db.SanitizeUTF8(status)
				fmt.Fprintf(
					b,
					"%d|%d|%d|%d:%s|%d:%s|%d:%s|%d:%s|%d:%s|%d|%s|%d:%s;",
					messageOrdinal, callIndex, eventIndex,
					len(toolUseID), toolUseID,
					len(agentID), agentID,
					len(subagentSessionID), subagentSessionID,
					len(source), source,
					len(status), status,
					contentLength,
					content,
					len(timestampText), timestampText,
				)
			}
			if err := rows.Err(); err != nil {
				return err
			}
			for sessionID, b := range builders {
				out[sessionID] = b.String()
			}
			return nil
		},
	}
}

func pushMessageDialogueQuery(
	sessionIDs []string,
	out map[string]string,
) pgBatchQuery {
	return pgBatchQuery{
		sql: `SELECT session_id, ordinal, sha256(convert_to(COALESCE(dialogue_text, content), 'UTF8'))
        FROM messages WHERE session_id = ANY($1) AND (dialogue_text IS NOT NULL OR dialogue_is_content)
        ORDER BY session_id, ordinal`,
		args: []any{sessionIDs},
		scan: func(rows pgRows) error {
			builders := make(map[string]*strings.Builder, len(sessionIDs))
			for rows.Next() {
				var id string
				var dialogue pushDigest
				var ordinal int
				if err := rows.Scan(&id, &ordinal, &dialogue); err != nil {
					return err
				}
				b := builders[id]
				if b == nil {
					b = &strings.Builder{}
					builders[id] = b
				}
				fmt.Fprintf(b, "%d|%s;", ordinal, dialogue)
			}
			if err := rows.Err(); err != nil {
				return err
			}
			for id, b := range builders {
				out[id] = b.String()
			}
			return nil
		},
	}
}

func localToolResultEventPGFingerprint(ctx context.Context,
	local *db.DB, sessionID string,
) (string, error) {
	return local.ToolResultEventFingerprintWithTimestampNormalizer(ctx,
		sessionID,
		db.PGPushTimestampFingerprintText,
	)
}

// usageFingerprintReader reads usage event fingerprints from the archive or
// from a MessageSnapshot that a push already holds open.
type usageFingerprintReader interface {
	SortedUsageEventFingerprints(
		ctx context.Context, sessionIDs []string, normalizeTimestamp func(string) string,
	) (map[string]string, error)
}

func localUsageEventPGFingerprint(ctx context.Context, local usageFingerprintReader, sessionID string) (string, error) {
	fingerprints, err := local.SortedUsageEventFingerprints(
		ctx, []string{sessionID}, pgUsageEventTimestampFingerprintText,
	)
	if err != nil {
		return "", err
	}
	return fingerprints[sessionID], nil
}

// pgUsageEventTimestampFingerprintText keeps malformed timestamps as written.
// db.PGPushTimestampFingerprintText returns "" for them, which would match a NULL
// timestamp in PostgreSQL and skip the push that reports the bad value.
func pgUsageEventTimestampFingerprintText(value string) string {
	normalized := db.PGPushTimestampFingerprintText(value)
	if value != "" && normalized == "" {
		return value
	}
	return normalized
}

// pushDigest accepts PostgreSQL bytea and CockroachDB hexadecimal text.
type pushDigest string

func (d *pushDigest) Scan(value any) error {
	switch value := value.(type) {
	case []byte:
		if len(value) != sha256.Size {
			return fmt.Errorf("invalid binary SHA-256 length %d", len(value))
		}
		*d = pushDigest(hex.EncodeToString(value))
	case string:
		decoded, err := hex.DecodeString(value)
		if err != nil || len(decoded) != sha256.Size {
			return errors.New("invalid hexadecimal SHA-256 digest")
		}
		*d = pushDigest(hex.EncodeToString(decoded))
	default:
		return fmt.Errorf("unexpected SHA-256 type %T", value)
	}
	return nil
}

func (c *pushMessageComparison) messageFields(id string) db.MessageComparisonFields {
	return db.MessageComparisonFields{
		ContentHash: c.MessageContentHash[id], RoleTime: c.MessageRoleTime[id], Flags: c.MessageFlags[id], Dialogue: c.MessageDialogue[id],
		Token: c.MessageTokenFingerprint[id], ToolCalls: c.ToolCallFingerprint[id], ToolResults: c.ToolResultFingerprint[id],
	}
}
