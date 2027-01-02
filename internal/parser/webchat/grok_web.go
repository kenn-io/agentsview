// ABOUTME: Parses Grok conversations read from grok.com by browser sync. The
// ABOUTME: web app returns every branch of a chat; the parser keeps the branch
// ABOUTME: the web app shows, which ends at the newest response with text.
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

// GrokWebConversation is the conversation browser sync assembles from the
// Grok list entry and the chat's /responses body.
type GrokWebConversation struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	// ModifyTime is the list entry's RFC 3339 update time.
	ModifyTime string `json:"modify_time"`
	// Responses is the /responses body as the web app returned it.
	Responses jsontext.Value `json:"responses"`
}

// grokWebResponse holds the fields the parser reads from one response.
// Responses form a tree through ParentResponseID.
type grokWebResponse struct {
	ResponseID       jsonutil.StrictString `json:"responseId"`
	ParentResponseID jsonutil.StrictString `json:"parentResponseId"`
	Sender           string                `json:"sender"`
	Message          string                `json:"message"`
	CreateTime       string                `json:"createTime"`
	Model            string                `json:"model"`
	Partial          bool                  `json:"partial"`
}

type grokWebResponses struct {
	Responses *[]grokWebResponse `json:"responses"`
	Inflight  []jsontext.Value   `json:"inflightResponses"`
}

// ErrGrokWebFormat reports a Grok response this parser cannot read.
var ErrGrokWebFormat = errors.New("unrecognized Grok conversation format")

var grokWebID = regexp.MustCompile("^" + parser.CodexUUIDPattern + "$")

// ValidGrokWebID reports whether id is a Grok conversation or page ID.
func ValidGrokWebID(id string) bool {
	return grokWebID.MatchString(id)
}

// GrokWebTime decodes a Grok RFC 3339 time.
func GrokWebTime(value string) (time.Time, bool) {
	t, err := time.Parse(time.RFC3339Nano, value)
	return t, err == nil
}

// ValidateGrokWebResponses checks that raw is a valid Grok /responses payload
// whose response and parent identifiers contain no raw invalid UTF-8 or lone
// UTF-16 surrogates. Callers that re-marshal raw through jsonutil.Marshal
// should call this first so tolerant marshaling cannot replace damaged IDs
// before ParseGrokWebConversation validates them.
func ValidateGrokWebResponses(raw jsontext.Value) error {
	_, err := decodeGrokWebResponses(raw)
	return err
}

func decodeGrokWebResponses(raw jsontext.Value) (grokWebResponses, error) {
	var body grokWebResponses
	if err := jsonutil.Unmarshal(raw, &body); err != nil || body.Responses == nil {
		return body, ErrGrokWebFormat
	}
	for _, r := range *body.Responses {
		if r.ResponseID == "" || r.Sender == "" {
			return body, ErrGrokWebFormat
		}
	}
	return body, nil
}

func decodeGrokWebConversation(data []byte) (GrokWebConversation, grokWebResponses, error) {
	var conv GrokWebConversation
	if err := jsonutil.Unmarshal(data, &conv); err != nil {
		return conv, grokWebResponses{}, fmt.Errorf("decoding Grok conversation: %w", err)
	}
	if !ValidGrokWebID(conv.ID) {
		return conv, grokWebResponses{}, fmt.Errorf("%w: conversation ID %q", ErrGrokWebFormat, conv.ID)
	}
	body, err := decodeGrokWebResponses(conv.Responses)
	if err != nil {
		return conv, body, err
	}
	return conv, body, nil
}

// grokWebPath returns the branch the web app shows, root first: the path to
// the newest response with text that has no descendant with text. Failed
// regenerations are empty, so they never end the shown branch, whether they
// sit beside a successful reply or end the chat.
func grokWebPath(responses []grokWebResponse) []grokWebResponse {
	byID := make(map[string]int, len(responses))
	for i, r := range responses {
		byID[string(r.ResponseID)] = i
	}
	// textBelow marks every response that has a descendant with text. Every
	// ancestor of a marked response is marked too, so each walk stops at the
	// first marked one and the whole pass is linear. A walk that loops back
	// to its start marks the start, which is then its own descendant.
	textBelow := make(map[string]bool, len(responses))
	for _, r := range responses {
		if strings.TrimSpace(r.Message) == "" {
			continue
		}
		for i, ok := byID[string(r.ParentResponseID)]; ok && !textBelow[string(responses[i].ResponseID)]; i, ok = byID[string(responses[i].ParentResponseID)] {
			textBelow[string(responses[i].ResponseID)] = true
			if responses[i].ResponseID == r.ResponseID {
				break
			}
		}
	}
	leaf, leafAt := -1, time.Time{}
	for i, r := range responses {
		if textBelow[string(r.ResponseID)] || strings.TrimSpace(r.Message) == "" {
			continue
		}
		// Later entries win ties, matching the web app's oldest-first order.
		if at, _ := GrokWebTime(r.CreateTime); leaf < 0 || !at.Before(leafAt) {
			leaf, leafAt = i, at
		}
	}
	var path []grokWebResponse
	seen := make(map[string]bool)
	for i, ok := leaf, leaf >= 0; ok && !seen[string(responses[i].ResponseID)]; i, ok = byID[string(responses[i].ParentResponseID)] {
		seen[string(responses[i].ResponseID)] = true
		path = append(path, responses[i])
	}
	slices.Reverse(path)
	return path
}

// ParseGrokWebConversation converts an assembled conversation into a
// session. A conversation with no text yields an empty result, which browser
// sync skips.
func ParseGrokWebConversation(data []byte) (parser.ParseResult, error) {
	conv, body, err := decodeGrokWebConversation(data)
	if err != nil {
		return parser.ParseResult{}, err
	}
	var msgs []parser.ParsedMessage
	for _, r := range grokWebPath(*body.Responses) {
		if strings.TrimSpace(r.Message) == "" {
			continue
		}
		m := parser.ParsedMessage{
			Ordinal: len(msgs), Role: parser.RoleAssistant, Content: r.Message,
			ContentLength: len(r.Message), SourceUUID: string(r.ResponseID),
		}
		m.Timestamp, _ = GrokWebTime(r.CreateTime)
		if strings.EqualFold(r.Sender, "human") {
			m.Role = parser.RoleUser
		} else {
			m.Model = r.Model
		}
		msgs = append(msgs, m)
	}
	if len(msgs) == 0 {
		return parser.ParseResult{}, nil
	}

	sess := parser.ParsedSession{
		ID:           "grok-web:" + conv.ID,
		Project:      "grok.com",
		Machine:      "local",
		Agent:        parser.AgentGrokWeb,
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
	if updated, ok := GrokWebTime(conv.ModifyTime); ok {
		sess.EndedAt = updated
	}
	return parser.ParseResult{Session: sess, Messages: msgs}, nil
}

// GrokWebPending reports whether Grok is still writing a reply in the
// conversation: it lists an in-flight response, the shown branch ends at a
// partial one, or a partial reply with no text yet hangs directly below the
// end of the shown branch (below the root when no response has text). An
// empty partial reply below an earlier response of the shown branch counts
// only while it is newer than the end of that branch, as a regeneration is
// while Grok writes it. Otherwise it is a failed regeneration the chat has
// moved past. Sync bounds how long a pending chat is refetched, so a failed
// regeneration that is still the newest response costs only refetches.
func GrokWebPending(data []byte) bool {
	_, body, err := decodeGrokWebConversation(data)
	if err != nil {
		return false
	}
	if len(body.Inflight) > 0 {
		return true
	}
	responses := *body.Responses
	path := grokWebPath(responses)
	// A partial reply with later turns below it is finished history: the
	// chat moved on, and it would otherwise keep an active chat pending.
	if len(path) > 0 && path[len(path)-1].Partial {
		return true
	}
	// grokWebPath leaves out replies without text, so a reply that is still
	// being generated is found by its parent instead.
	parentOf := make(map[string]string, len(responses))
	for _, r := range responses {
		parentOf[string(r.ResponseID)] = string(r.ParentResponseID)
	}
	tip, tipAt, tipTimed := "", time.Time{}, false
	onPath := make(map[string]bool, len(path))
	for _, r := range path {
		onPath[string(r.ResponseID)] = true
	}
	if len(path) > 0 {
		tip = string(path[len(path)-1].ResponseID)
		tipAt, tipTimed = GrokWebTime(path[len(path)-1].CreateTime)
	}
	for _, r := range responses {
		if !r.Partial || strings.TrimSpace(r.Message) != "" {
			continue
		}
		parentID := string(r.ParentResponseID)
		if len(path) > 0 {
			if parentID == tip {
				return true
			}
			if at, ok := GrokWebTime(r.CreateTime); ok && tipTimed && onPath[parentID] && at.After(tipAt) {
				return true
			}
			continue
		}
		// No response has text, so the roots are the shown end: the reply
		// is a root itself or hangs directly below one.
		parent, known := parentOf[parentID]
		if !known {
			return true
		}
		if _, known := parentOf[parent]; !known {
			return true
		}
	}
	return false
}
