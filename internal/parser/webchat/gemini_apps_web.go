// ABOUTME: Parses Gemini Apps conversations read from gemini.google.com by
// ABOUTME: browser sync. The web app returns positional arrays, so every
// ABOUTME: index this file reads is named once below.
package webchat

import (
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/jsonutil"
	"go.kenn.io/agentsview/internal/parser"
)

// GeminiAppsWebConversation is the conversation browser sync assembles from
// the Gemini Apps list entry and every page of its turns.
type GeminiAppsWebConversation struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	// UpdatedAt is the list entry's [seconds, nanos] update time.
	UpdatedAt jsontext.Value `json:"updated_at"`
	// Turns holds the pages in request order; each page lists its turns
	// newest first, as the web app returns them.
	Turns []jsontext.Value `json:"turns"`
}

// ErrGeminiAppsWebFormat reports a Gemini Apps response whose arrays no
// longer match the positions this parser reads.
var ErrGeminiAppsWebFormat = errors.New("unrecognized Gemini Apps conversation format")

var geminiAppsChatID = regexp.MustCompile(`^c_[0-9A-Za-z_-]+$`)

// ValidGeminiAppsChatID reports whether id is a Gemini Apps conversation ID.
func ValidGeminiAppsChatID(id string) bool {
	return geminiAppsChatID.MatchString(id)
}

// Positions inside one Gemini Apps turn, checked against the web app on
// 2026-10-21. Index 1 names the previous turn ([conversation, response,
// selected candidate]), not this one, so it is not read.
const (
	geminiTurnIDs       = 0 // [conversation, response]
	geminiTurnPrompt    = 2 // [[prompt text, ...], ...]
	geminiTurnReply     = 3 // [[candidate, ...], _, _, selected candidate ID, ...]
	geminiReplySelected = 3 // index inside geminiTurnReply
	geminiCandidateID   = 0
	geminiCandidateText = 1 // [text, ...]
)

// A [seconds, nanos] pair is accepted only inside 2015..2096, which keeps
// unrelated small integer pairs from being read as timestamps.
const (
	geminiMinEpoch = 1_420_070_400
	geminiMaxEpoch = 4_000_000_000
)

// GeminiAppsTime decodes a [seconds, nanos] pair.
func GeminiAppsTime(raw jsontext.Value) (time.Time, bool) {
	// Both values fit a float64 exactly inside the accepted range.
	var pair []jsontext.Value
	if jsonutil.Unmarshal(raw, &pair) != nil || len(pair) < 2 {
		return time.Time{}, false
	}
	var seconds, nanos float64
	if jsonutil.Unmarshal(pair[0], &seconds) != nil || jsonutil.Unmarshal(pair[1], &nanos) != nil ||
		seconds != float64(int64(seconds)) || seconds < geminiMinEpoch || seconds > geminiMaxEpoch ||
		nanos != float64(int64(nanos)) || nanos < 0 || nanos >= float64(time.Second) {
		return time.Time{}, false
	}
	return time.Unix(int64(seconds), int64(nanos)), true
}

// ValidateGeminiAppsWebTurns validates one page of raw Gemini Apps turns
// before a caller re-marshals it through tolerant JSON encoding. It rejects
// malformed turn structure as well as turn or candidate identifiers containing
// raw invalid UTF-8 or lone UTF-16 surrogates.
func ValidateGeminiAppsWebTurns(page jsontext.Value) error {
	var pageTurns []jsontext.Value
	if err := jsonutil.Unmarshal(page, &pageTurns); err != nil {
		return ErrGeminiAppsWebFormat
	}
	for _, raw := range pageTurns {
		var turn []jsontext.Value
		if err := jsonutil.Unmarshal(raw, &turn); err != nil || len(turn) <= geminiTurnReply {
			return ErrGeminiAppsWebFormat
		}
		if _, err := geminiStrictString(turn[geminiTurnIDs], 1); err != nil {
			return fmt.Errorf("%w: %w", ErrGeminiAppsWebFormat, err)
		}
		if _, _, err := geminiSelectedReply(turn); err != nil {
			return fmt.Errorf("%w: %w", ErrGeminiAppsWebFormat, err)
		}
	}
	return nil
}

// ParseGeminiAppsWebConversation converts an assembled conversation into a
// session. A conversation with no text yields an empty result, which browser
// sync skips.
func ParseGeminiAppsWebConversation(data []byte) (parser.ParseResult, error) {
	var conv GeminiAppsWebConversation
	if err := jsonutil.Unmarshal(data, &conv); err != nil {
		return parser.ParseResult{}, fmt.Errorf("decoding Gemini Apps conversation: %w", err)
	}
	if !ValidGeminiAppsChatID(conv.ID) {
		return parser.ParseResult{}, fmt.Errorf("%w: conversation ID %q", ErrGeminiAppsWebFormat, conv.ID)
	}
	var turns []jsontext.Value
	for _, page := range conv.Turns {
		var pageTurns []jsontext.Value
		if err := jsonutil.Unmarshal(page, &pageTurns); err != nil {
			return parser.ParseResult{}, ErrGeminiAppsWebFormat
		}
		turns = append(turns, pageTurns...)
	}

	var msgs []parser.ParsedMessage
	// Pages arrive newest first, so walk the combined list backwards.
	for _, raw := range slices.Backward(turns) {
		var turn []jsontext.Value
		if err := jsonutil.Unmarshal(raw, &turn); err != nil || len(turn) <= geminiTurnReply {
			return parser.ParseResult{}, ErrGeminiAppsWebFormat
		}
		timestamp := geminiTurnTime(turn)
		// Source IDs name the turn and the shown draft, so switching to
		// another draft reads as a rewrite even when its text extends the old.
		if prompt := geminiString(turn[geminiTurnPrompt], 0, 0); strings.TrimSpace(prompt) != "" {
			turnID, err := geminiStrictString(turn[geminiTurnIDs], 1)
			if err != nil {
				return parser.ParseResult{}, fmt.Errorf("%w: %w", ErrGeminiAppsWebFormat, err)
			}
			msgs = append(msgs, parser.ParsedMessage{
				Ordinal: len(msgs), Role: parser.RoleUser, Content: prompt,
				Timestamp: timestamp, ContentLength: len(prompt),
				SourceUUID: turnID,
			})
		}
		draft, reply, err := geminiSelectedReply(turn)
		if err != nil {
			return parser.ParseResult{}, fmt.Errorf("%w: %w", ErrGeminiAppsWebFormat, err)
		}
		if strings.TrimSpace(reply) != "" {
			msgs = append(msgs, parser.ParsedMessage{
				Ordinal: len(msgs), Role: parser.RoleAssistant, Content: reply,
				Timestamp: timestamp, ContentLength: len(reply), SourceUUID: draft,
			})
		}
	}
	if len(msgs) == 0 {
		return parser.ParseResult{}, nil
	}

	sess := parser.ParsedSession{
		ID:           "gemini-apps:" + conv.ID,
		Project:      "gemini.google.com",
		Machine:      "local",
		Agent:        parser.AgentGeminiApps,
		SessionName:  strings.TrimSpace(conv.Title),
		MessageCount: len(msgs),
	}
	for _, m := range msgs {
		if m.Role == parser.RoleUser {
			sess.UserMessageCount++
			if sess.FirstMessage == "" {
				sess.FirstMessage = m.Content
			}
		}
		if sess.StartedAt.IsZero() {
			sess.StartedAt = m.Timestamp
		}
		if m.Timestamp.After(sess.EndedAt) {
			sess.EndedAt = m.Timestamp
		}
	}
	// The list's update time also moves on renames, so it is the end time
	// when it is readable.
	if updated, ok := GeminiAppsTime(conv.UpdatedAt); ok {
		sess.EndedAt = updated
	}
	return parser.ParseResult{Session: sess, Messages: msgs}, nil
}

// GeminiAppsWebPending reports whether the newest turn of an assembled
// conversation has no reply text yet, as while Gemini is still writing it.
// It reads the raw turn, so a turn the parser drops (no prompt text, only an
// attachment) still counts.
func GeminiAppsWebPending(data []byte) bool {
	var conv GeminiAppsWebConversation
	if jsonutil.Unmarshal(data, &conv) != nil {
		return false
	}
	for _, page := range conv.Turns {
		var turns [][]jsontext.Value
		if jsonutil.Unmarshal(page, &turns) != nil {
			return false
		}
		if len(turns) > 0 {
			// The first page's first turn is the newest.
			return len(turns[0]) <= geminiTurnReply || geminiReplyText(turns[0]) == ""
		}
	}
	return false
}

// geminiTurnTime returns the turn's own [seconds, nanos] pair. Its index has
// moved between web app versions, so scan from the end for the last
// plausible pair. A turn without one keeps a zero time rather than borrowing
// the list time, which changes on every update.
func geminiTurnTime(turn []jsontext.Value) time.Time {
	for i := len(turn) - 1; i > geminiTurnReply; i-- {
		if t, ok := GeminiAppsTime(turn[i]); ok {
			return t
		}
	}
	return time.Time{}
}

func geminiArray(raw jsontext.Value) ([]jsontext.Value, bool) {
	var items []jsontext.Value
	if jsonutil.Unmarshal(raw, &items) != nil {
		return nil, false
	}
	return items, true
}

// geminiSelectedReply returns the draft the web app shows: the candidate the
// turn selects, or the first candidate when the selection is missing.
func geminiSelectedReply(turn []jsontext.Value) (draft, text string, err error) {
	reply, ok := geminiArray(turn[geminiTurnReply])
	if !ok || len(reply) == 0 {
		return "", "", nil
	}
	candidates, ok := geminiArray(reply[0])
	if !ok || len(candidates) == 0 {
		return "", "", nil
	}
	selected, err := geminiStrictString(turn[geminiTurnReply], geminiReplySelected)
	if err != nil {
		return "", "", err
	}
	var (
		matched      bool
		matchedDraft string
		matchedText  string
		firstDraft   string
	)
	for i, candidate := range candidates {
		id, err := geminiStrictString(candidate, geminiCandidateID)
		if err != nil {
			return "", "", err
		}
		if i == 0 {
			firstDraft = id
		}
		if selected != "" && !matched && id == selected {
			matched = true
			matchedDraft = selected
			matchedText = geminiString(candidate, geminiCandidateText, 0)
		}
	}
	if matched {
		return matchedDraft, matchedText, nil
	}
	return firstDraft, geminiString(candidates[0], geminiCandidateText, 0), nil
}

// geminiStrictString follows array indices and decodes the string found there
// while rejecting raw invalid UTF-8 or lone UTF-16 surrogates. Missing steps
// or non-string values return ("", nil) to match geminiString.
func geminiStrictString(raw jsontext.Value, path ...int) (string, error) {
	for _, index := range path {
		items, ok := geminiArray(raw)
		if !ok || index >= len(items) {
			return "", nil
		}
		raw = items[index]
	}
	if raw.Kind() != '"' {
		return "", nil
	}
	var text jsonutil.StrictString
	if err := jsonutil.Unmarshal(raw, &text); err != nil {
		return "", err
	}
	return string(text), nil
}

// geminiString follows array indices and returns the string found there, or
// "" when any step is missing or of another type.
func geminiString(raw jsontext.Value, path ...int) string {
	for _, index := range path {
		var items []jsontext.Value
		if jsonutil.Unmarshal(raw, &items) != nil || index >= len(items) {
			return ""
		}
		raw = items[index]
	}
	var text string
	if jsonutil.Unmarshal(raw, &text) != nil {
		return ""
	}
	return text
}

func geminiReplyText(turn []jsontext.Value) string {
	_, text, err := geminiSelectedReply(turn)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(text)
}
