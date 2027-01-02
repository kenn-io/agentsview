// ABOUTME: Parses ChatGPT export archives (conversations-*.json)
// ABOUTME: into structured session data with DAG linearization
// ABOUTME: and content assembly for text, code, thinking, and tools.
package webchat

import (
	"cmp"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/jsonutil"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/stringutil"
)

// AssetResolver resolves and copies image assets from exports.
type AssetResolver interface {
	Resolve(pointer string) (path string, ok bool)
	Copy(srcPath string, userMessage bool) (assetRef string, err error)
}

type chatGPTConversation struct {
	ID          exportedChatID        `json:"conversation_id"`
	RawID       exportedChatID        `json:"id"`
	Title       string                `json:"title"`
	CreateTime  *float64              `json:"create_time"`
	UpdateTime  *float64              `json:"update_time"`
	CurrentNode jsonutil.StrictString `json:"current_node"`
	Mapping     chatGPTMapping        `json:"mapping"`
}

// chatGPTMapping decodes a ChatGPT mapping object while rejecting raw invalid
// UTF-8 or lone UTF-16 surrogates in mapping keys and node references so a
// damaged current_node or parent pointer cannot alias an unrelated node.
type chatGPTMapping map[string]chatGPTNode

func (m *chatGPTMapping) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	if dec.PeekKind() == 'n' {
		_, err := dec.ReadToken()
		*m = nil
		return err
	}
	tok, err := dec.ReadToken()
	if err != nil {
		return err
	}
	if tok.Kind() != '{' {
		return fmt.Errorf("expected mapping object, got %v", tok.Kind())
	}
	out := make(map[string]chatGPTNode)
	for dec.PeekKind() != '}' {
		var key jsonutil.StrictString
		if err := key.UnmarshalJSONFrom(dec); err != nil {
			return err
		}
		var wire struct {
			ID       jsonutil.StrictString   `json:"id"`
			Parent   *jsonutil.StrictString  `json:"parent"`
			Children []jsonutil.StrictString `json:"children"`
			Message  *chatGPTMessage         `json:"message"`
		}
		if err := jsonutil.UnmarshalDecode(dec, &wire); err != nil {
			return err
		}
		var parent *string
		if wire.Parent != nil {
			p := string(*wire.Parent)
			parent = &p
		}
		var children []string
		if len(wire.Children) > 0 {
			children = make([]string, len(wire.Children))
			for i, c := range wire.Children {
				children[i] = string(c)
			}
		}
		out[string(key)] = chatGPTNode{
			ID:       string(wire.ID),
			Parent:   parent,
			Children: children,
			Message:  wire.Message,
		}
	}
	if _, err := dec.ReadToken(); err != nil {
		return err
	}
	*m = out
	return nil
}

type chatGPTNode struct {
	ID       string          `json:"id"`
	Parent   *string         `json:"parent"`
	Children []string        `json:"children"`
	Message  *chatGPTMessage `json:"message"`
}

type chatGPTMessage struct {
	ID         jsonutil.StrictString `json:"id"`
	CreateTime *float64              `json:"create_time"`
	Recipient  string                `json:"recipient"`
	Author     chatGPTAuthor         `json:"author"`
	Content    chatGPTContent        `json:"content"`
	Status     string                `json:"status"`
	Metadata   chatGPTMeta           `json:"metadata"`
}

type chatGPTAuthor struct {
	Role string  `json:"role"`
	Name *string `json:"name"`
}

type chatGPTContent struct {
	ContentType string           `json:"content_type"`
	Parts       []jsontext.Value `json:"parts"`
	Text        string           `json:"text"`
	Language    string           `json:"language"`
	Thoughts    []chatGPTThought `json:"thoughts"`
	Title       string           `json:"title"`
	URL         string           `json:"url"`
}

func (c *chatGPTContent) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	type wire chatGPTContent
	var w wire
	if err := jsonutil.UnmarshalDecode(dec, &w); err != nil {
		return err
	}
	for _, raw := range w.Parts {
		if raw.Kind() != '{' {
			continue
		}
		var part struct {
			AssetPointer jsonutil.StrictString `json:"asset_pointer"`
		}
		if err := jsonutil.Unmarshal(raw, &part); errors.Is(err, jsonutil.ErrInvalidStrictString) {
			return err
		}
	}
	*c = chatGPTContent(w)
	return nil
}

type chatGPTThought struct {
	Content string `json:"content"`
}

type chatGPTMeta struct {
	Attachments []struct {
		Name          string `json:"name"`
		MIMEType      string `json:"mime_type"`
		MIMETypeCamel string `json:"mimeType"`
	} `json:"attachments"`
	Hidden            bool             `json:"is_visually_hidden_from_conversation"`
	ModelSlug         string           `json:"model_slug"`
	ContentReferences []jsontext.Value `json:"content_references"`
}

func (m chatGPTMeta) withAttachments(content string) string {
	for _, file := range m.Attachments {
		name := strings.TrimSpace(file.Name)
		if name == "" || strings.HasPrefix(strings.ToLower(cmp.Or(file.MIMEType, file.MIMETypeCamel)), "image/") {
			continue
		}
		if content != "" {
			content += "\n"
		}
		content += fmt.Sprintf("[Attachment: %s]", name)
	}
	return content
}

// ChatGPTExportParser is implemented by the ChatGPT import-only provider to
// stream a ChatGPT data export. ChatGPT sessions are never discovered or
// synced from disk; they only enter the archive through a one-shot import, so
// this entry point lives on the provider rather than the Discover/Parse path.
// Callers obtain it via NewProvider(AgentChatGPT, ...) and a type assertion.
type ChatGPTExportParser interface {
	// ParseChatGPTExport reads all conversations-*.json files from dir and
	// calls onConversation for each non-empty conversation.
	ParseChatGPTExport(
		dir string,
		assets AssetResolver,
		onConversation func(parser.ParseResult) error,
	) error
}

// ParseChatGPTExport reads all conversations-*.json files from dir
// and calls onConversation for each non-empty conversation.
func (p *chatGPTImportOnlyProvider) ParseChatGPTExport(
	dir string,
	assets AssetResolver,
	onConversation func(parser.ParseResult) error,
) error {
	// Support both numbered shards (conversations-000.json)
	// and a single conversations.json file.
	matches, _ := fs.Glob(os.DirFS(filepath.Clean(dir)), "conversations-*.json")
	if len(matches) == 0 {
		if _, err := os.Stat(filepath.Join(dir, "conversations.json")); err == nil {
			matches = []string{"conversations.json"}
		}
	}

	if len(matches) == 0 {
		return fmt.Errorf(
			"no conversation files found in %s", dir,
		)
	}

	for _, name := range matches {
		path := filepath.Join(dir, name)
		if err := parseChatGPTFile(
			path, assets, onConversation,
		); err != nil {
			return fmt.Errorf("parsing %s: %w", path, err)
		}
	}

	return nil
}

func parseChatGPTFile(
	path string,
	assets AssetResolver,
	onConversation func(parser.ParseResult) error,
) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("reading file: %w", err)
	}

	var rawConvs []jsontext.Value
	if err := jsonutil.Unmarshal(data, &rawConvs); err != nil {
		return fmt.Errorf("decoding JSON: %w", err)
	}

	for _, rawConv := range rawConvs {
		var conv chatGPTConversation
		if err := jsonutil.Unmarshal(rawConv, &conv); err != nil {
			if errors.Is(err, jsonutil.ErrInvalidStrictString) {
				continue
			}
			return fmt.Errorf("decoding JSON: %w", err)
		}
		if len(conv.Mapping) == 0 {
			continue
		}

		result, ok := convertChatGPTConversation(conv, assets)
		if !ok {
			continue
		}

		if err := onConversation(result); err != nil {
			return err
		}
	}

	return nil
}

// ParseChatGPTConversation parses one conversation returned by the web API.
// Unlike an export import, browser sync has no local asset resolver. A
// conversation with no importable messages yields an empty result, which
// browser sync skips the way an export import does.
func ParseChatGPTConversation(data []byte) (parser.ParseResult, error) {
	var conv chatGPTConversation
	if err := jsonutil.Unmarshal(data, &conv); err != nil {
		return parser.ParseResult{}, fmt.Errorf("decoding ChatGPT conversation: %w", err)
	}
	result, _ := convertChatGPTConversation(conv, nil)
	return result, nil
}

func convertChatGPTConversation(
	conv chatGPTConversation,
	assets AssetResolver,
) (parser.ParseResult, bool) {
	// Fall back to id when conversation_id is empty.
	convID := string(conv.ID)
	if convID == "" {
		convID = string(conv.RawID)
	}
	if !validExportedChatID(convID) {
		return parser.ParseResult{}, false
	}

	nodes := linearizeDAG(conv.Mapping, string(conv.CurrentNode))

	msgs := buildChatGPTMessages(nodes, assets)
	msgs, omitted := dropEmptyChatGPTReplies(msgs)
	if len(msgs) == 0 {
		return parser.ParseResult{}, false
	}

	var (
		userCount int
		firstMsg  string
	)
	for _, m := range msgs {
		if m.Role == parser.RoleUser && !m.IsSystem {
			userCount++
			if firstMsg == "" {
				firstMsg = m.Content
			}
		}
	}

	sess := parser.ParsedSession{
		ID:               "chatgpt:" + convID,
		Project:          "chatgpt.com",
		Machine:          "local",
		Agent:            parser.AgentChatGPT,
		FirstMessage:     firstMsg,
		SessionName:      conv.Title,
		StartedAt:        unixFloatToTime(conv.CreateTime),
		EndedAt:          unixFloatToTime(conv.UpdateTime),
		MessageCount:     len(msgs),
		UserMessageCount: userCount,
	}

	return withUnvoicedChatGPTRows(parser.ParseResult{Session: sess, Messages: msgs, ChatGPTOmittedReplies: omitted}, nodes, assets), true
}

// withUnvoicedChatGPTRows adds the rows imports saved before voice
// transcripts were read, so a re-import can recognize them.
func withUnvoicedChatGPTRows(result parser.ParseResult, nodes []chatGPTNode, assets AssetResolver) parser.ParseResult {
	unvoiced := unvoicedChatGPTNodes(nodes)
	if unvoiced == nil {
		return result
	}
	msgs := buildChatGPTMessages(unvoiced, assets)
	msgs, omitted := dropEmptyChatGPTReplies(msgs)
	result.ChatGPTUnvoiced = &parser.ParseResult{Session: result.Session, Messages: msgs, ChatGPTOmittedReplies: omitted}
	return result
}

// unvoicedChatGPTNodes returns nodes with their voice transcripts removed,
// or nil when there are none.
func unvoicedChatGPTNodes(nodes []chatGPTNode) []chatGPTNode {
	var out []chatGPTNode
	for i, node := range nodes {
		if node.Message == nil {
			continue
		}
		parts := slices.DeleteFunc(slices.Clone(node.Message.Content.Parts), isChatGPTTranscript)
		if len(parts) == len(node.Message.Content.Parts) {
			continue
		}
		if out == nil {
			out = slices.Clone(nodes)
		}
		msg := *node.Message
		msg.Content.Parts = parts
		out[i].Message = &msg
	}
	return out
}

func isChatGPTTranscript(part jsontext.Value) bool {
	var obj struct {
		ContentType string `json:"content_type"`
	}
	return jsonutil.Unmarshal(part, &obj) == nil && obj.ContentType == "audio_transcription"
}

// linearizeDAG walks parent pointers from currentNode to root,
// then reverses to get chronological order. Imports are untrusted
// input, so a parent chain that revisits a node stops there and keeps
// the nodes reached so far instead of looping forever.
func linearizeDAG(
	mapping map[string]chatGPTNode,
	currentNode string,
) []chatGPTNode {
	if currentNode == "" {
		return nil
	}

	chain := make([]chatGPTNode, 0)
	seen := make(map[string]bool)
	nodeID := currentNode
	for {
		node, ok := mapping[nodeID]
		if !ok || seen[nodeID] {
			break
		}
		seen[nodeID] = true
		chain = append(chain, node)
		if node.Parent == nil || *node.Parent == "" {
			break
		}
		nodeID = *node.Parent
	}

	// Reverse to chronological order.
	for i, j := 0, len(chain)-1; i < j; i, j = i+1, j-1 {
		chain[i], chain[j] = chain[j], chain[i]
	}

	return chain
}

// buildChatGPTMessages walks linearized nodes and produces
// ParsedMessages. Tool nodes are attached to the preceding
// assistant message.
func buildChatGPTMessages(
	nodes []chatGPTNode,
	assets AssetResolver,
) []parser.ParsedMessage {
	var (
		msgs       []parser.ParsedMessage
		lastAsstID = -1
		ordinal    int
	)

	for _, node := range nodes {
		if node.Message == nil {
			continue
		}
		msg := node.Message
		role := msg.Author.Role
		content, prior := assembleContent(msg.Content, assets, role == "assistant", role == "user", msg.Metadata.ContentReferences)

		switch role {
		case "user":
			if !msg.Metadata.Hidden || content != "" {
				content = msg.Metadata.withAttachments(content)
			}
			pm := parser.ParsedMessage{
				Ordinal:       ordinal,
				Role:          parser.RoleUser,
				Content:       content,
				PriorContent:  prior,
				Timestamp:     unixFloatToTime(msg.CreateTime),
				ContentLength: len(content),
				SourceUUID:    string(msg.ID),
				IsSystem:      msg.Metadata.Hidden && content == "",
			}
			if node.Parent != nil {
				pm.SourceParentUUID = *node.Parent
			}
			msgs = append(msgs, pm)
			lastAsstID = -1
			ordinal++

		case "assistant":
			hasThinking := msg.Content.ContentType == "thoughts"
			pm := parser.ParsedMessage{
				Ordinal:       ordinal,
				Role:          parser.RoleAssistant,
				Content:       content,
				PriorContent:  prior,
				Timestamp:     unixFloatToTime(msg.CreateTime),
				HasThinking:   hasThinking,
				ContentLength: len(content),
				Model:         msg.Metadata.ModelSlug,
			}
			if content != "" && msg.Recipient != "" && msg.Recipient != "all" {
				pm.PriorContent = content
				pm.Content, pm.ContentLength = "", 0
				pm.HasToolUse = true
				pm.ToolCalls = []parser.ParsedToolCall{chatGPTRequest(msg, content)}
			}
			msgs = append(msgs, pm)
			lastAsstID = len(msgs) - 1
			ordinal++

		case "system":
			pm := parser.ParsedMessage{
				Ordinal:       ordinal,
				Role:          parser.RoleAssistant,
				Content:       content,
				Timestamp:     unixFloatToTime(msg.CreateTime),
				IsSystem:      true,
				ContentLength: len(content),
			}
			msgs = append(msgs, pm)
			lastAsstID = -1
			ordinal++

		case "tool":
			attachToolToAssistant(
				&msgs, lastAsstID, msg, content,
			)
		}
	}

	return msgs
}

// dropEmptyChatGPTReplies removes assistant rows that have nothing to show.
// Thinking models write a reasoning_recap node and often a thoughts node with
// no thought text before each answer; both render as empty rows. Filtering
// runs after the walk so tool nodes still attach to the assistant node they
// follow, and the remaining rows are renumbered. Empty user turns stay: they
// are prompts sent with attachments only.
func dropEmptyChatGPTReplies(msgs []parser.ParsedMessage) ([]parser.ParsedMessage, []parser.ParsedMessage) {
	kept := msgs[:0]
	var omitted []parser.ParsedMessage
	for _, m := range msgs {
		if m.Role == parser.RoleAssistant && m.Content == "" && !m.HasToolUse {
			omitted = append(omitted, m)
			continue
		}
		m.Ordinal = len(kept)
		kept = append(kept, m)
	}
	return kept, omitted
}

func chatGPTRequest(msg *chatGPTMessage, content string) parser.ParsedToolCall {
	if msg.Content.ContentType == "code" {
		if msg.Recipient == "python" || msg.Recipient == "python_user_visible" {
			return chatGPTProgram(msg.Content.Text)
		}
		content = msg.Content.Text
	}
	if !jsontext.Value(content).IsValid() {
		content = stringutil.JSONObject([2]string{"text", content})
	}
	return parser.ParsedToolCall{ToolName: msg.Recipient, Category: parser.NormalizeToolCategory(msg.Recipient), InputJSON: content}
}

func chatGPTProgram(program string) parser.ParsedToolCall {
	input := ""
	if program != "" {
		input = stringutil.JSONObject([2]string{"command", program})
	}
	return parser.ParsedToolCall{
		ToolName:  "code_interpreter",
		InputJSON: input,
		Category:  parser.NormalizeToolCategory("code_interpreter"),
	}
}

// attachToolToAssistant attaches a tool node's content to the
// preceding assistant message as a ParsedToolCall.
func attachToolToAssistant(
	msgs *[]parser.ParsedMessage,
	asstIdx int,
	msg *chatGPTMessage,
	content string,
) {
	if asstIdx < 0 || asstIdx >= len(*msgs) {
		return
	}

	ct := msg.Content.ContentType
	asst := &(*msgs)[asstIdx]
	asst.HasToolUse = true

	switch ct {
	case "code":
		asst.ToolCalls = append(asst.ToolCalls, chatGPTProgram(msg.Content.Text))

	case "execution_output":
		// Pair with the last code_interpreter tool call.
		if n := len(asst.ToolCalls); n > 0 {
			tc := &asst.ToolCalls[n-1]
			tc.ResultEvents = append(
				tc.ResultEvents,
				parser.ParsedToolResultEvent{Content: content},
			)
		}

	case "tether_quote", "tether_browsing_display":
		// Keep archived search results in their original positions before the new request.
		at := len(asst.ToolCalls)
		if at > 0 && asst.ToolCalls[at-1].ToolName != "code_interpreter" && asst.ToolCalls[at-1].InputJSON != "" {
			at--
		}
		asst.ToolCalls = slices.Insert(asst.ToolCalls, at, parser.ParsedToolCall{
			ToolName: "web_search",
			Category: parser.NormalizeToolCategory("web_search"),
		})

	case "multimodal_text":
		// DALL-E tool responses contain generated images as
		// multimodal_text. Append the resolved image content
		// to the assistant message.
		if content != "" {
			if asst.Content != "" {
				asst.Content += "\n\n"
			}
			asst.Content += content
			asst.ContentLength = len(asst.Content)
			if asst.PriorContent != "" {
				asst.PriorContent += "\n\n" + content
			}
		}
	}
}

// assembleContent renders a ChatGPT message and returns the earlier parser's
// text when markup conversion changes it.
func assembleContent(
	c chatGPTContent,
	assets AssetResolver,
	markup bool,
	userMessage bool,
	refs []jsontext.Value,
) (content, prior string) {
	switch c.ContentType {
	case "text", "multimodal_text":
		return assembleTextParts(c.Parts, assets, markup, userMessage, refs)

	case "code":
		return "```" + c.Language + "\n" + c.Text + "\n```", ""

	case "execution_output":
		return "```\n" + c.Text + "\n```", ""

	case "thoughts":
		var parts []string
		for _, t := range c.Thoughts {
			if t.Content != "" {
				parts = append(parts, parser.NormalizeUnicode(t.Content))
			}
		}
		if len(parts) == 0 {
			return "", ""
		}
		return "[Thinking]\n" + strings.Join(parts, "\n") + "\n[/Thinking]", ""

	case "tether_quote":
		line := "> " + parser.NormalizeUnicode(c.Text)
		if c.Title != "" || c.URL != "" {
			line += "\n> -- [" + parser.NormalizeUnicode(c.Title) + "](" + c.URL + ")"
		}
		return line, ""

	case "reasoning_recap", "tether_browsing_display":
		return "", ""

	case "system_error":
		return parser.NormalizeUnicode(c.Text), ""

	default:
		return assembleFallbackParts(c.Parts), ""
	}
}

// assembleTextParts joins text and resolved images. Answer markup is
// converted across consecutive text parts so code and components can span
// parts. The original rendering is retained for matching archived rows.
func assembleTextParts(
	parts []jsontext.Value,
	assets AssetResolver,
	markup bool,
	userMessage bool,
	refs []jsontext.Value,
) (content, prior string) {
	var out, before, run []string
	flush := func() {
		if len(run) == 0 {
			return
		}
		text := strings.Join(run, "\n")
		if markup {
			text = cleanChatGPTMarkup(text, refs)
		}
		if text != "" {
			out = append(out, text)
		}
		run = run[:0]
	}

	addText := func(s string) {
		if s == "" {
			return
		}
		before = append(before, parser.NormalizeUnicode(s))
		run = append(run, s)
	}
	for _, raw := range parts {
		var s string
		if err := jsonutil.Unmarshal(raw, &s); err == nil {
			addText(s)
			continue
		}

		// Try as an object with content_type field.
		var obj struct {
			ContentType  string                `json:"content_type"`
			AssetPointer jsonutil.StrictString `json:"asset_pointer"`
			Text         string                `json:"text"`
		}
		if err := jsonutil.Unmarshal(raw, &obj); err != nil {
			continue
		}

		switch obj.ContentType {
		case "audio_transcription":
			addText(obj.Text)
		case "image_asset_pointer":
			flush()
			image := resolveImageAsset(string(obj.AssetPointer), assets, userMessage)
			before = append(before, image)
			out = append(out, image)
		}
	}
	prior = strings.Join(before, "\n")
	flush()
	content = strings.Join(out, "\n")
	if markup || userMessage {
		content = normalizeChatGPTProse(content)
	} else {
		content = parser.NormalizeUnicode(content)
	}
	if prior == content {
		prior = ""
	}
	return content, prior
}

// assembleFallbackParts tries to join parts as strings for
// unknown content types.
func assembleFallbackParts(parts []jsontext.Value) string {
	var out []string
	for _, raw := range parts {
		var s string
		if err := jsonutil.Unmarshal(raw, &s); err == nil {
			if s != "" {
				out = append(out, s)
			}
		}
	}
	return strings.Join(out, "\n")
}

// resolveImageAsset attempts to resolve and copy an image asset.
func resolveImageAsset(
	pointer string,
	assets AssetResolver,
	userMessage bool,
) string {
	if assets == nil {
		return parser.ImageUnavailable
	}

	srcPath, ok := assets.Resolve(pointer)
	if !ok {
		return parser.ImageUnavailable
	}

	ref, err := assets.Copy(srcPath, userMessage)
	if err != nil {
		return parser.ImageUnavailable
	}

	return "![image](" + ref + ")"
}

func unixFloatToTime(f *float64) time.Time {
	if f == nil || *f == 0 {
		return time.Time{}
	}
	sec := int64(*f)
	nsec := int64((*f - float64(sec)) * 1e9)
	return time.Unix(sec, nsec)
}
