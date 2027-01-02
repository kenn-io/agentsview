package importer

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/jsonutil"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/webchat"
	"go.kenn.io/agentsview/internal/stringutil"
)

func parseStrictClaudeAIID(raw jsontext.Value) (string, bool) {
	if raw.Kind() != '"' || !raw.IsValid() {
		return "", false
	}
	var id string
	if err := jsonutil.Unmarshal(raw, &id); err != nil {
		return "", false
	}
	return id, id != "" && stringutil.SanitizeUTF8(id) == id
}

var claudeAIRequests = browserRequests(parser.AgentClaudeAI)

const (
	claudeAIOrganizationsRequest = iota
	claudeAIConversationsRequest
	claudeAIConversationRequest
)

func claudeAIRequest(shape int, organization, conversation string, offset int) string {
	return browserRequest(claudeAIRequests, shape, "{organization}", url.PathEscape(organization), "{conversation}", url.PathEscape(conversation), "{offset}", strconv.Itoa(offset))
}

func claudeAIPlatform() BrowserPlatform {
	return BrowserPlatform{
		Agent: parser.AgentClaudeAI, Label: "Claude.ai", ClientRelay: true,
		AuthRequired: claudeAIAuthRequired, Sync: syncClaudeAI,
	}
}

func claudeAIAuthRequired(status int, body []byte) bool {
	var apiError struct {
		Error struct {
			Details struct {
				Code string `json:"error_code"`
			} `json:"details"`
		} `json:"error"`
	}
	_ = jsonutil.Unmarshal(body, &apiError)
	return status == 401 || apiError.Error.Details.Code == "account_session_invalid"
}

// claudeAICountsMarker refreshes usage-only fingerprints that cached a shorter
// branch with older counts. Full archives already stored the selected branch.
func claudeAICountsMarker(store archivedb.Store) string {
	if storeArchiveContent(store).UsageOnly() {
		return "selected-branch-counts\x00"
	}
	return ""
}

func claudeAIFreshness(store archivedb.Store, updatedAt, leaf string, session *db.Session) uint64 {
	return browserFreshness(claudeAICountsMarker(store)+updatedAt+"\x00"+leaf, session)
}

// syncClaudeAI imports changed conversations through the existing export
// importer. A non-empty opts.ClaudeAIOrganizations lists the lowercase
// organization UUIDs to import.
func syncClaudeAI(ctx context.Context, store BrowserSyncStore, fetch BrowserFetch, opts BrowserSyncOptions, cb *ImportCallbacks) (stats ImportStats, retErr error) {
	platform := claudeAIPlatform()
	orgs := opts.ClaudeAIOrganizations
	raw, err := fetchBrowser(ctx, platform, fetch, claudeAIRequest(claudeAIOrganizationsRequest, "", "", 0))
	if err != nil {
		return stats, err
	}
	var organizations []struct {
		UUID         jsontext.Value `json:"uuid"`
		Capabilities []string       `json:"capabilities"`
	}
	if err := jsonutil.Unmarshal(raw, &organizations); err != nil {
		return stats, err
	}
	if organizations == nil {
		return stats, errors.New("claude organizations must be an array")
	}

	runner := newBrowserSync(store, platform, &stats, opts, cb)
	for _, org := range organizations {
		orgUUID, ok := parseStrictClaudeAIID(org.UUID)
		if !ok || !slices.Contains(org.Capabilities, "chat") || (len(orgs) > 0 && !slices.Contains(orgs, strings.ToLower(orgUUID))) {
			continue
		}
		for offset := 0; ; {
			raw, err := fetchBrowser(ctx, platform, fetch, claudeAIRequest(claudeAIConversationsRequest, orgUUID, "", offset))
			if err != nil {
				return stats, err
			}
			var page struct {
				Data    []jsontext.Value `json:"data"`
				HasMore *bool            `json:"has_more"`
			}
			if err := jsonutil.Unmarshal(raw, &page); err != nil {
				return stats, err
			}
			items := page.Data
			if items == nil {
				return stats, errors.New("claude list had no data")
			}
			if len(items) == 0 {
				if page.HasMore != nil && *page.HasMore {
					return stats, errors.New("claude list returned an empty page with has_more: true")
				}
				break
			}
			for _, summary := range items {
				if err := ctx.Err(); err != nil {
					return stats, err
				}
				var marker struct {
					UUID        jsontext.Value `json:"uuid"`
					UpdatedAt   string         `json:"updated_at"`
					CurrentLeaf jsontext.Value `json:"current_leaf_message_uuid"`
				}
				err := jsonutil.Unmarshal(summary, &marker)
				markerUUID, ok := parseStrictClaudeAIID(marker.UUID)
				if err != nil || !ok || marker.UpdatedAt == "" {
					stats.Errors++
					cb.progress(stats)
					continue
				}
				if len(marker.CurrentLeaf) == 0 {
					// Some list items omit the field entirely. Like a null
					// leaf, they have no message tree to import.
					marker.CurrentLeaf = jsontext.Value("null")
				}
				var leaf string
				if err := jsonutil.Unmarshal(marker.CurrentLeaf, &leaf); err != nil || leaf == "" && string(marker.CurrentLeaf) != "null" {
					stats.Errors++
					cb.progress(stats)
					continue
				}
				if leaf == "" || leaf == "00000000-0000-4000-8000-000000000000" {
					runner.failures = 0
					stats.Skipped++
					cb.progress(stats)
					continue
				}
				id := "claude-ai:" + markerUUID
				err = runner.conversation(ctx, id, browserConversation{
					freshness: func(session *db.Session) uint64 { return claudeAIFreshness(store, marker.UpdatedAt, leaf, session) },
					fetch: func(ctx context.Context) ([]byte, error) {
						return fetchBrowser(ctx, platform, fetch, claudeAIRequest(claudeAIConversationRequest, orgUUID, markerUUID, 0))
					},
					parse: func(detail []byte) (parser.ParseResult, error) {
						result, err := webchat.ParseClaudeAIDetail(detail)
						if err == nil && result.Session.ID != id {
							err = fmt.Errorf("conversation uuid differs from requested %s", markerUUID)
						}
						return result, err
					},
					write: syncReplacing,
					matches: func(detail []byte, _ parser.ParseResult) bool {
						var current struct {
							UpdatedAt string                `json:"updated_at"`
							Leaf      jsonutil.StrictString `json:"current_leaf_message_uuid"`
						}
						return jsonutil.Unmarshal(detail, &current) == nil && current.UpdatedAt == marker.UpdatedAt && string(current.Leaf) == leaf
					},
				})
				if err != nil {
					return stats, err
				}
			}
			offset += len(items)
			if page.HasMore != nil && !*page.HasMore {
				break
			}
		}
	}
	return stats, nil
}
