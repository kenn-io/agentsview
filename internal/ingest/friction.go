package ingest

import (
	"errors"
	"fmt"
	"log"
	"time"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/frictiondb"
	"go.kenn.io/agentsview/internal/friction"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/secrets"
)

// FrictionOptions controls the rendering policy used when
// deriving a session's friction findings.
type FrictionOptions struct {
	RedactedToolRenderings bool
	Review                 func(friction.SessionInput) []friction.Signal
}

// ComputeSessionFriction derives the deterministic findings from the same
// normalized message rows that storage receives. Sessions over the review
// budget are marked skipped so backfill does not revisit them.
func ComputeSessionFriction(
	s db.Session, msgs []db.Message, pressureMax *float64, o FrictionOptions,
) (u db.SessionFrictionUpdate, err error) {
	if !frictiondb.FrictionInputFits(msgs) {
		return frictiondb.SkippedFriction(), nil
	}
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("friction compute %s: panic: %v", s.ID, r)
		}
	}()

	dims := friction.Dims{Agent: s.Agent, Machine: s.Machine}
	raw, calls := FrictionRawInput(msgs)
	in := friction.BuildSessionInput(
		s.ID, dims, FrictionIsSubAgent(s), raw, calls,
		friction.BuildOptions{
			RedactedToolRenderings: o.RedactedToolRenderings,
			PressureMax:            pressureMax,
		},
	)
	review := o.Review
	if review == nil {
		review = friction.Review
	}
	sigs := review(in)

	u.RulesVersion = friction.RulesVersion
	u.Findings = make([]db.FrictionFinding, 0, len(sigs))
	var toolCalls map[int][]db.ToolCall
	for _, sig := range sigs {
		var groupKey *string
		// Preserve the unmasked v11 pattern identity before masking text/label
		// for storage so upgrading archives keeps fingerprints, issue links,
		// and filing pauses intact. KindError's 500-rune truncation does not
		// affect the 80-rune title cut used by Fingerprint().
		fingerprint := sig.Fingerprint()
		if sig.Kind == friction.KindError {
			if toolCalls == nil {
				toolCalls = make(map[int][]db.ToolCall)
				for _, m := range msgs {
					if len(m.ToolCalls) > 0 {
						toolCalls[m.Ordinal] = m.ToolCalls
					}
				}
			}
			groupKey = frictionErrorGroupKey(s.Agent, sig, toolCalls)
			sig.Text = friction.TruncateWithMarker(
				secrets.Redact(sig.Text), friction.MaxErrorMessageLength,
			)
		} else if sig.Text != "" {
			sig.Text = secrets.Redact(sig.Text)
		}
		if sig.Label != "" {
			sig.Label = secrets.Redact(sig.Label)
		}
		if sig.Evidence != "" {
			sig.Evidence = friction.RedactText(sig.Kind, sig.Evidence)
		}
		title := friction.RedactTitle(sig.Title())
		f := db.FrictionFinding{
			SessionID:      s.ID,
			Kind:           string(sig.Kind),
			Detector:       sig.Detector,
			MessageOrdinal: sig.Ordinal,
			CallIndex:      sig.CallIndex,
			ToolName:       sig.ToolName,
			Label:          sig.Label,
			Text:           sig.Text,
			Evidence:       sig.Evidence,
			Title:          title,
			Fingerprint:    fingerprint,
			ErrorGroupKey:  groupKey,
			Seq:            sig.Seq,
			RulesVersion:   friction.RulesVersion,
		}
		if !sig.OccurredAt.IsZero() {
			at := sig.OccurredAt.UTC()
			f.OccurredAt = &at
		}
		u.Findings = append(u.Findings, f)
	}
	u.Hash = db.FrictionHash(u.Findings, u.RulesVersion)
	return u, nil
}

// frictionErrorGroupKey checks the same projected call the detector selected.
// In particular, a result event without text can make the detector fall back
// to a display summary; that summary may belong to an earlier update.
func frictionErrorGroupKey(agent string, sig friction.Signal, calls map[int][]db.ToolCall) *string {
	if sig.Ordinal == nil || sig.CallIndex == nil {
		return nil
	}
	call := db.FindToolCallByIndex(calls[*sig.Ordinal], *sig.CallIndex)
	if call == nil {
		return nil
	}
	text, length := call.ResultContent, call.ResultContentLength
	var source string
	if last := db.OutcomeToolResultEvent(call.ResultEvents); last != nil {
		if last.Status != "" {
			text, length, source = last.Content, last.ContentLength, last.Source
		} else {
			// With no terminal status the detector reads the canonical
			// summary. Its identity does not depend on how many events
			// produced it. Do not merge a known incomplete summary.
			for _, event := range call.ResultEvents {
				if event.ContentLength > len(event.Content) {
					return nil
				}
			}
		}
	}
	if text != sig.Text || length > len(text) {
		return nil
	}
	if key := friction.ErrorGroupKey(agent, call.ToolName, source, text); key != "" {
		return new(key)
	}
	return nil
}

// RefreshFriction replaces the derived friction state in a prepared session.
// Call it after provider-history reconciliation so the output describes the
// final projected rows.
func RefreshFriction(p *PreparedSession, options ContentOptions) error {
	if p == nil {
		return errors.New("refresh friction: nil prepared session")
	}
	if options.ArchiveContent.UsageOnly() {
		p.Friction = db.SettledFriction()
	} else {
		var err error
		p.Friction, err = ComputeSessionFriction(
			p.Session, p.Messages, p.Signals.ContextPressureMax,
			FrictionOptions{
				RedactedToolRenderings: options.ArchiveContent == config.ArchiveContentTranscripts,
			},
		)
		if err != nil {
			// Detectors are deterministic, so skip the session like the local
			// backfill does rather than fail the content write.
			log.Printf("friction: skipping %s: %v", p.Session.ID, err)
			p.Friction = frictiondb.SkippedFriction()
		}
	}
	p.Session.FrictionCount = len(p.Friction.Findings)
	p.Session.FrictionRulesVersion = p.Friction.RulesVersion
	p.Session.FrictionHash = p.Friction.Hash
	return nil
}

func FrictionRawInput(
	msgs []db.Message,
) ([]friction.RawMessage, []friction.RawToolCall) {
	raw := make([]friction.RawMessage, 0, len(msgs))
	var calls []friction.RawToolCall
	for _, m := range msgs {
		ts, _ := time.Parse(time.RFC3339Nano, m.Timestamp)
		raw = append(raw, friction.RawMessage{
			Ordinal:           m.Ordinal,
			Role:              m.Role,
			Content:           m.Content,
			ThinkingText:      m.ThinkingText,
			IsSystem:          m.IsSystem,
			IsCompactBoundary: m.IsCompactBoundary,
			SourceSubtype:     m.SourceSubtype,
			Timestamp:         ts,
			ContextTokens:     m.ContextTokens,
			HasContextTokens:  m.HasContextTokens,
		})
		if m.SourceSubtype == parser.SourceSubtypeWithdrawn {
			continue
		}
		for ci, tc := range m.ToolCalls {
			c := friction.RawToolCall{
				MessageOrdinal: m.Ordinal,
				CallIndex:      db.ResolvedToolCallIndex(ci, tc),
				ToolName:       tc.ToolName, ToolUseID: tc.ToolUseID,
				Category:      tc.Category,
				InputJSON:     tc.InputJSON,
				FilePath:      tc.FilePath,
				ResultContent: tc.ResultContent,
				Timestamp:     ts,
			}
			if last := db.OutcomeToolResultEvent(tc.ResultEvents); last != nil {
				c.LastEventContent = last.Content
				c.LastEventSource = last.Source
				c.EventStatus = last.Status
			}
			calls = append(calls, c)
		}
	}
	return raw, calls
}

func FrictionIsSubAgent(s db.Session) bool {
	return s.ParentSessionID != nil && *s.ParentSessionID != "" &&
		s.RelationshipType == string(parser.RelSubagent)
}
