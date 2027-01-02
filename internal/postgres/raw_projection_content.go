package postgres

import (
	"bytes"
	"crypto/sha256"
	"encoding/gob"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"hash"
	"io"
	"reflect"
	"slices"
	"strings"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/ingest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/rawsync"
)

func rawDigest(parts ...string) string {
	return hex.EncodeToString(newRawDigest(parts...).Sum(nil))
}

func newRawDigest(parts ...string) hash.Hash {
	h := sha256.New()
	for _, p := range parts {
		writeRawDigestLength(h, int64(len(p)))
		h.Write([]byte(p))
	}
	return h
}

func writeRawDigestLength(h hash.Hash, size int64) {
	fmt.Fprintf(h, "%d:", size)
}

func rawSourceID(m rawsync.CanonicalManifest) string {
	return rawDigest("source-v1", m.Identity.TenantID, m.Identity.DeviceID, string(m.Manifest.Provider), m.Manifest.ConfiguredRootID, m.Manifest.SourceKey)
}

// rawLocalSourceID names the source that scopes a source-local session. An
// Antigravity conversation keeps one identity when its .pb becomes a .db.
func rawLocalSourceID(m rawsync.CanonicalManifest) string {
	if m.Manifest.Provider != parser.AgentAntigravityCLI {
		return rawSourceID(m)
	}
	m.Manifest.SourceKey = strings.TrimSuffix(strings.TrimSuffix(m.Manifest.SourceKey, ".pb"), ".db")
	// The absolute source path already identifies the installation. A fresh
	// uploader archive assigns a new configured-root ID to that same path.
	m.Manifest.ConfiguredRootID = ""
	return rawSourceID(m)
}

func rawGroupID(m rawsync.CanonicalManifest, s db.Session) (string, string) {
	key := s.SourceSessionID
	// Native Piebald and Hermes IDs are local to one database/home.
	// Hermes transcript fallback must keep the same identity as its DB member.
	if key == "" || rawSessionIdentityIsSourceLocal(s.Agent) {
		key = rawDigest("source-local-v1", rawLocalSourceID(m), s.ID)
	}
	return rawDigest("group-v1", m.Identity.TenantID, s.Agent, key), key
}

func rawBaseAlias(m rawsync.CanonicalManifest, s db.Session) string {
	if rawSessionIdentityIsSourceLocal(s.Agent) {
		return s.ID + "~source-" + rawLocalSourceID(m)
	}
	return s.ID
}

type rawRelationshipProvenance struct {
	ParserRelationship string
	Inferred           bool
}

var rawSourceLocalAgents = []string{
	string(parser.AgentPiebald),
	string(parser.AgentHermes),
	string(parser.AgentAntigravityCLI),
}

var rawSourceLocalProvidersSQL = "'" + strings.Join(rawSourceLocalAgents, "','") + "'"

func rawSessionIdentityIsSourceLocal(agent string) bool {
	return slices.Contains(rawSourceLocalAgents, agent)
}

func encodeRawPayload(p ingest.PreparedSession) ([]byte, error) {
	// The starting folder belongs only to the local archive. Gob ignores JSON tags.
	p.Session.StartCwd = ""
	// Dialogue belongs to mutable derived state, outside immutable content.
	p.Messages = slices.Clone(p.Messages)
	for i := range p.Messages {
		p.Messages[i].DialogueText = nil
	}
	var b bytes.Buffer
	enc := gob.NewEncoder(&b)
	if err := enc.Encode(p); err != nil {
		return nil, err
	}
	if rel, inferred, ok := p.Session.RelationshipProvenance(); ok {
		if err := enc.Encode(rawRelationshipProvenance{
			ParserRelationship: rel,
			Inferred:           inferred,
		}); err != nil {
			return nil, err
		}
	}
	return b.Bytes(), nil
}

func decodeRawPayload(b []byte) (ingest.PreparedSession, error) {
	var p ingest.PreparedSession
	dec := gob.NewDecoder(bytes.NewReader(b))
	if err := dec.Decode(&p); err != nil {
		return p, err
	}
	var prov rawRelationshipProvenance
	err := dec.Decode(&prov)
	if errors.Is(err, io.EOF) {
		recoverLegacyRawRelationshipProvenance(&p.Session)
		return p, nil
	}
	if err != nil {
		return p, err
	}
	p.Session.RestoreRelationshipProvenance(prov.ParserRelationship, prov.Inferred)
	return p, nil
}

// recoverLegacyRawRelationshipProvenance infers parser provenance for gob
// payloads encoded before rawRelationshipProvenance existed, where parentless
// headless workers already had RelationshipType promoted to "subagent".
func recoverLegacyRawRelationshipProvenance(s *db.Session) {
	if s.RelationshipType != string(parser.RelSubagent) ||
		(s.ParentSessionID != nil && *s.ParentSessionID != "") ||
		(s.ParserParentSessionID != nil && *s.ParserParentSessionID != "") {
		return
	}
	_, rawID := parser.StripHostPrefix(s.ID)
	_, rawSourceID := parser.StripHostPrefix(s.SourceSessionID)
	if strings.HasPrefix(rawID, "agent-") || strings.HasPrefix(rawSourceID, "agent-") {
		return
	}
	if s.Entrypoint == "sdk-cli" ||
		(s.SessionKind == parser.SessionKindNonInteractive && s.Agent != string(parser.AgentGrok)) {
		s.RestoreRelationshipProvenance(string(parser.RelSubagent), true)
	}
}

// rawContentRevision hashes a versioned structural representation of every
// normalized field, including fields omitted from public JSON. Only the explicit
// non-content fields below are removed. JSON-valued
// fields are canonical structures, not their formatting or object key order.
func rawContentRevision(p ingest.PreparedSession) (string, error) {
	s := &p.Session
	s.ID = ""
	s.Machine = ""
	s.DisplayName = nil
	s.CreatedAt = ""
	s.LocalModifiedAt = nil
	s.TranscriptRevision = nil
	s.DeletedAt = nil
	s.DeletionCause = nil
	s.SourceMissingAt = nil
	s.FilePath = nil
	s.FileSize = nil
	s.FileMtime = nil
	s.FileInode = nil
	s.FileDevice = nil
	s.FileHash = nil
	s.NextOrdinal = 0
	s.LastEntryUUID = nil
	s.ClaudeLinearParse = nil
	s.LastWriteIncremental = false
	s.PreserveSessionName = false
	s.PreserveStoredAutomation = false
	s.DataVersion = 0
	s.SecretsRulesVersion = ""
	s.QualitySignalVersion = 0
	// Labels belong to the SQLite archive owner, never to a transcript.
	s.Labels = nil
	// Recency-derived state is published separately from immutable content.
	s.SignalsPendingSince, s.HealthScore, s.HealthGrade = nil, nil, nil
	s.Outcome, s.OutcomeConfidence = "", ""
	if s.QualitySignals != nil {
		s.QualitySignals = new(*s.QualitySignals)
		s.QualitySignals.Version = 0
	}
	p.Signals.FullState = nil
	p.Signals.SecretsRulesVersion = ""
	p.Signals.QualitySignals.Version = 0
	p.Signals.SignalsPendingSince, p.Signals.HealthScore, p.Signals.HealthGrade = nil, nil, nil
	p.Signals.Outcome, p.Signals.OutcomeConfidence = "", ""
	p.Validation = db.ValidationStats{}
	// Copy nested slices before removing transport IDs: callers retain their rows.
	p.Messages = append([]db.Message(nil), p.Messages...)
	for i := range p.Messages {
		m := &p.Messages[i]
		m.ID = 0
		m.SessionID = ""
		m.ToolResults = nil
		m.ToolCalls = append([]db.ToolCall(nil), m.ToolCalls...)
		for j := range m.ToolCalls {
			tc := &m.ToolCalls[j]
			tc.MessageID = 0
			tc.Rendering = ""
			tc.SessionID = ""
			tc.ResultEvents = append([]db.ToolResultEvent(nil), tc.ResultEvents...)
			for k := range tc.ResultEvents {
				tc.ResultEvents[k].RawContentDigest = nil
				tc.ResultEvents[k].SummaryParticipates = nil
			}
		}
	}
	p.UsageEvents = append([]db.UsageEvent(nil), p.UsageEvents...)
	for i := range p.UsageEvents {
		p.UsageEvents[i].ID = 0
		p.UsageEvents[i].SessionID = ""
	}
	p.Findings = append([]db.SecretFinding(nil), p.Findings...)
	for i := range p.Findings {
		p.Findings[i].SessionID = ""
		p.Findings[i].RulesVersion = ""
	}
	structure, err := rawCanonicalValue(reflect.ValueOf(p), "")
	if err != nil {
		return "", err
	}
	return rawJSONContentRevision(structure)
}

func rawJSONContentRevision(structure any) (string, error) {
	// Keep normalized-content-v1 bytes unchanged, but hash the encoded bytes
	// directly instead of copying the complete result through string and []byte.
	encoded, err := json.Marshal(structure, json.Deterministic(true), jsontext.EscapeForHTML(true), jsontext.EscapeForJS(true), jsontext.AllowInvalidUTF8(true))
	if err != nil {
		return "", err
	}
	h := newRawDigest("normalized-content-v1")
	writeRawDigestLength(h, int64(len(encoded)))
	h.Write(encoded)
	return hex.EncodeToString(h.Sum(nil)), nil
}

var (
	rawSessionType         = reflect.TypeFor[db.Session]()
	rawPostV1SessionFields = map[string]bool{"PRLinks": true, "Labels": true, "ForkedFromSessionID": true}
)

func rawCanonicalValue(v reflect.Value, field string) (any, error) {
	if !v.IsValid() {
		return nil, nil
	}
	if v.Kind() == reflect.Pointer || v.Kind() == reflect.Interface {
		if v.IsNil() {
			return nil, nil
		}
		return rawCanonicalValue(v.Elem(), field)
	}
	if field == "TokenUsage" || field == "InputJSON" {
		var b []byte
		if v.Kind() == reflect.String {
			b = []byte(v.String())
		} else if v.Kind() == reflect.Slice {
			b = v.Bytes()
		}
		if len(b) > 0 {
			var value any
			d := jsontext.NewDecoder(bytes.NewReader(b), jsontext.AllowDuplicateNames(true), jsontext.AllowInvalidUTF8(true))
			// Numeric literals participate verbatim in the content revision;
			// decoding through float64 would lose precision and their spelling.
			numbers := json.UnmarshalFromFunc(func(dec *jsontext.Decoder, value *any) error {
				if dec.PeekKind() != '0' {
					return errors.ErrUnsupported
				}
				raw, err := dec.ReadValue()
				*value = raw.Clone()
				return err
			})
			if err := json.UnmarshalDecode(d, &value, json.WithUnmarshalers(numbers)); err == nil {
				return value, nil
			}
		}
	}
	switch v.Kind() {
	case reflect.Struct:
		out := map[string]any{}
		for i := range v.NumField() {
			f := v.Type().Field(i)
			// Projection bookkeeping and inherited trash scope add no content.
			// Omit empty GroupKey, PlanUsage and SessionTotal values so existing revisions stay stable. Derived tool
			// observation fields preserve the historical normalized-content-v1 representation.
			// DialogueText is a derived search projection; reparses refresh it in place.
			// PriorContent only lets a re-import recognize an earlier parse and is never stored.
			// Images is cleared after its placeholders are written into message content.
			// Commands is read from InputJSON, which the revision already covers.
			if !f.IsExported() || f.Name == "UsageAutomationProjected" || f.Name == "TrashIncludesCodexPages" ||
				(v.Type() == reflect.TypeFor[db.Message]() && (f.Name == "DialogueText" || f.Name == "PriorContent" || f.Name == "Images")) ||
				(v.Type() == reflect.TypeFor[db.ToolCall]() && (f.Name == "RepositoryTouches" || f.Name == "Commands")) ||
				(v.Type() == rawSessionType && (f.Name == "BumpLocalModifiedAt" || f.Name == "SourceMachines" || f.Name == "RecordedProject" || f.Name == "LaunchedRuns" || f.Name == "Models" || f.Name == "StartCwd")) ||
				f.Name == "ToolObservations" || f.Name == "ObservedOutcome" || f.Name == "ObservedRepeat" || f.Name == "SequenceEnding" ||
				(v.Type() == reflect.TypeFor[db.Session]() && f.Name == "GroupKey" && v.Field(i).IsZero()) ||
				(v.Type() == reflect.TypeFor[ingest.PreparedSession]() &&
					(f.Name == "UsageTurnDigests" ||
						((f.Name == "PlanUsage" || f.Name == "SessionTotal") && v.Field(i).IsZero()))) {
				continue
			}
			// Preserve the original revision and pin key for messages without skills.
			if v.Type() == reflect.TypeFor[db.Message]() && f.Name == "DirectSkills" && v.Field(i).Len() == 0 {
				continue
			}
			// Session fields added after normalized-content-v1 was recorded
			// stay out of the representation while empty, so sessions without
			// them keep their existing content identity.
			if v.Type() == rawSessionType && rawPostV1SessionFields[f.Name] &&
				v.Field(i).Len() == 0 {
				continue
			}
			// Friction is derived after content identity is assigned; including it
			// would make finding subjects participate in their own session ID.
			if f.Name == "Friction" || f.Name == "FrictionCount" ||
				f.Name == "FrictionRulesVersion" || f.Name == "FrictionHash" {
				continue
			}
			value, err := rawCanonicalValue(v.Field(i), f.Name)
			if err != nil {
				return nil, err
			}
			out[f.Name] = value
		}
		return out, nil
	case reflect.Slice, reflect.Array:
		out := make([]any, v.Len())
		for i := range out {
			value, err := rawCanonicalValue(v.Index(i), "")
			if err != nil {
				return nil, err
			}
			out[i] = value
		}
		return out, nil
	case reflect.Map:
		out := map[string]any{}
		iter := v.MapRange()
		for iter.Next() {
			value, err := rawCanonicalValue(iter.Value(), "")
			if err != nil {
				return nil, err
			}
			out[fmt.Sprint(iter.Key().Interface())] = value
		}
		return out, nil
	default:
		return v.Interface(), nil
	}
}

func rawMessageKey(m db.Message) (string, error) {
	// Include ordinal and complete message content. A UUID or ordinal reused for
	// different content must leave an old pin unresolved.
	p := ingest.PreparedSession{Messages: []db.Message{m}}
	return rawContentRevision(p)
}
