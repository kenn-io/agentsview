package webchat

import (
	"encoding/json/jsontext"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/stringutil"
)

func writeChatGPTFixture(
	t *testing.T, dir, filename, content string,
) {
	t.Helper()
	err := os.WriteFile(
		filepath.Join(dir, filename),
		[]byte(content),
		0o644,
	)
	require.NoError(t, err)
}

// Basic 3-message conversation: user, assistant, user.
func TestParseChatGPTExport(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeChatGPTFixture(t, dir, "conversations-001.json", `[
  {
    "conversation_id": "abc-123",
    "title": "Hello Chat",
    "create_time": 1700000000.0,
    "update_time": 1700000060.0,
    "current_node": "node-3",
    "mapping": {
      "root": {
        "id": "root",
        "parent": null,
        "children": ["node-1"],
        "message": null
      },
      "node-1": {
        "id": "node-1",
        "parent": "root",
        "children": ["node-2"],
        "message": {
          "id": "msg-1",
          "create_time": 1700000010.0,
          "author": {"role": "user"},
          "content": {
            "content_type": "text",
            "parts": ["What is Go?"]
          },
          "status": "finished_successfully",
          "metadata": {}
        }
      },
      "node-2": {
        "id": "node-2",
        "parent": "node-1",
        "children": ["node-3"],
        "message": {
          "id": "msg-2",
          "create_time": 1700000020.0,
          "author": {"role": "assistant"},
          "content": {
            "content_type": "text",
            "parts": ["Go is a programming language."]
          },
          "status": "finished_successfully",
          "metadata": {"model_slug": "gpt-4"}
        }
      },
      "node-3": {
        "id": "node-3",
        "parent": "node-2",
        "children": [],
        "message": {
          "id": "msg-3",
          "create_time": 1700000050.0,
          "author": {"role": "user"},
          "content": {
            "content_type": "text",
            "parts": ["Thanks!"]
          },
          "status": "finished_successfully",
          "metadata": {}
        }
      }
    }
  }
]`)

	var results []parser.ParseResult
	err := parseChatGPTExport(dir, nil, func(r parser.ParseResult) error {
		results = append(results, r)
		return nil
	})
	require.NoError(t, err)
	require.Len(t, results, 1)

	s := results[0].Session
	assert.Equal(t, "chatgpt:abc-123", s.ID)
	assert.Equal(t, "chatgpt.com", s.Project)
	assert.Equal(t, "local", s.Machine)
	assert.Equal(t, parser.AgentChatGPT, s.Agent)
	assert.Equal(t, "Hello Chat", s.SessionName)
	assert.Equal(t, "What is Go?", s.FirstMessage)
	assert.Equal(t, 3, s.MessageCount)
	assert.Equal(t, 2, s.UserMessageCount)

	msgs := results[0].Messages
	require.Len(t, msgs, 3)

	assert.Equal(t, 0, msgs[0].Ordinal)
	assert.Equal(t, parser.RoleUser, msgs[0].Role)
	assert.Equal(t, "What is Go?", msgs[0].Content)

	assert.Equal(t, 1, msgs[1].Ordinal)
	assert.Equal(t, parser.RoleAssistant, msgs[1].Role)
	assert.Equal(t, "Go is a programming language.", msgs[1].Content)
	assert.Equal(t, "gpt-4", msgs[1].Model)

	assert.Equal(t, 2, msgs[2].Ordinal)
	assert.Equal(t, parser.RoleUser, msgs[2].Role)
	assert.Equal(t, "Thanks!", msgs[2].Content)
}

func TestParseChatGPTConversation_AssistantCodeRecipient(t *testing.T) {
	t.Parallel()
	for _, recipient := range []string{"python", "python_user_visible", "python_other", "all", ""} {
		t.Run(recipient, func(t *testing.T) {
			t.Parallel()
			data := `{"conversation_id":"run","current_node":"out","mapping":{
				"code":{"id":"code","children":["out"],"message":{"author":{"role":"assistant"},
					"recipient":"` + recipient + `","content":{"content_type":"code","text":"print(42)"}}},
				"out":{"id":"out","parent":"code","message":{"author":{"role":"tool"},
					"content":{"content_type":"execution_output","text":"42"}}}
			}}`
			result, err := ParseChatGPTConversation([]byte(data))
			require.NoError(t, err)
			require.Len(t, result.Messages, 1)
			calls := result.Messages[0].ToolCalls
			if recipient == "" || recipient == "all" {
				assert.Contains(t, result.Messages[0].Content, "print(42)")
				assert.Empty(t, calls)
				return
			}
			require.Len(t, calls, 1)
			assert.Empty(t, result.Messages[0].Content)
			if recipient == "python_other" {
				assert.Equal(t, recipient, calls[0].ToolName)
				assert.JSONEq(t, `{"text":"print(42)"}`, calls[0].InputJSON)
			} else {
				assert.Equal(t, "code_interpreter", calls[0].ToolName)
				assert.JSONEq(t, `{"command":"print(42)"}`, calls[0].InputJSON)
			}
			require.Len(t, calls[0].ResultEvents, 1)
			assert.Contains(t, calls[0].ResultEvents[0].Content, "42")
		})
	}
}

// Tool nodes (code_interpreter + execution_output) should
// be attached to the preceding assistant message.
func TestParseChatGPTExport_ToolCalls(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeChatGPTFixture(t, dir, "conversations-001.json", `[
  {
    "conversation_id": "tool-conv",
    "title": "Code Run",
    "create_time": 1700000000.0,
    "update_time": 1700000060.0,
    "current_node": "node-4",
    "mapping": {
      "root": {
        "id": "root",
        "parent": null,
        "children": ["node-1"],
        "message": null
      },
      "node-1": {
        "id": "node-1",
        "parent": "root",
        "children": ["node-2"],
        "message": {
          "id": "msg-1",
          "create_time": 1700000010.0,
          "author": {"role": "user"},
          "content": {
            "content_type": "text",
            "parts": ["Run print(42)"]
          },
          "status": "finished_successfully",
          "metadata": {}
        }
      },
      "node-2": {
        "id": "node-2",
        "parent": "node-1",
        "children": ["node-3"],
        "message": {
          "id": "msg-2",
          "create_time": 1700000020.0,
          "author": {"role": "assistant"},
          "content": {
            "content_type": "text",
            "parts": ["Let me run that for you."]
          },
          "status": "finished_successfully",
          "metadata": {"model_slug": "gpt-4"}
        }
      },
      "node-3": {
        "id": "node-3",
        "parent": "node-2",
        "children": ["node-4"],
        "message": {
          "id": "msg-code",
          "create_time": 1700000030.0,
          "author": {"role": "tool", "name": "python"},
          "content": {
            "content_type": "code",
            "text": "print(42)",
            "language": "python"
          },
          "status": "finished_successfully",
          "metadata": {}
        }
      },
      "node-4": {
        "id": "node-4",
        "parent": "node-3",
        "children": [],
        "message": {
          "id": "msg-output",
          "create_time": 1700000035.0,
          "author": {"role": "tool", "name": "python"},
          "content": {
            "content_type": "execution_output",
            "text": "42"
          },
          "status": "finished_successfully",
          "metadata": {}
        }
      }
    }
  }
]`)

	var results []parser.ParseResult
	err := parseChatGPTExport(dir, nil, func(r parser.ParseResult) error {
		results = append(results, r)
		return nil
	})
	require.NoError(t, err)
	require.Len(t, results, 1)

	msgs := results[0].Messages
	// Tool nodes are NOT separate messages.
	require.Len(t, msgs, 2, "tool nodes should be attached, not separate")

	asst := msgs[1]
	assert.Equal(t, parser.RoleAssistant, asst.Role)
	assert.True(t, asst.HasToolUse)
	require.Len(t, asst.ToolCalls, 1)
	assert.Equal(t, "code_interpreter", asst.ToolCalls[0].ToolName)
	assert.JSONEq(t, `{"command":"print(42)"}`, asst.ToolCalls[0].InputJSON)
	assert.Equal(t, "Bash", asst.ToolCalls[0].Category)

	// execution_output is paired as a result event.
	require.Len(t, asst.ToolCalls[0].ResultEvents, 1)
	assert.Contains(t, asst.ToolCalls[0].ResultEvents[0].Content, "42")
}

// Thoughts content type should produce [Thinking] blocks.
func TestParseChatGPTExport_Thinking(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeChatGPTFixture(t, dir, "conversations-001.json", `[
  {
    "conversation_id": "think-conv",
    "title": "Thinking Test",
    "create_time": 1700000000.0,
    "update_time": 1700000060.0,
    "current_node": "node-2",
    "mapping": {
      "root": {
        "id": "root",
        "parent": null,
        "children": ["node-1"],
        "message": null
      },
      "node-1": {
        "id": "node-1",
        "parent": "root",
        "children": ["node-2"],
        "message": {
          "id": "msg-1",
          "create_time": 1700000010.0,
          "author": {"role": "user"},
          "content": {
            "content_type": "text",
            "parts": ["Explain recursion"]
          },
          "status": "finished_successfully",
          "metadata": {}
        }
      },
      "node-2": {
        "id": "node-2",
        "parent": "node-1",
        "children": [],
        "message": {
          "id": "msg-2",
          "create_time": 1700000020.0,
          "author": {"role": "assistant"},
          "content": {
            "content_type": "thoughts",
            "thoughts": [
              {"content": "Let me think about recursion."},
              {"content": "It is a function calling itself."}
            ]
          },
          "status": "finished_successfully",
          "metadata": {"model_slug": "o1-preview"}
        }
      }
    }
  }
]`)

	var results []parser.ParseResult
	err := parseChatGPTExport(dir, nil, func(r parser.ParseResult) error {
		results = append(results, r)
		return nil
	})
	require.NoError(t, err)
	require.Len(t, results, 1)

	msgs := results[0].Messages
	require.Len(t, msgs, 2)

	asst := msgs[1]
	assert.True(t, asst.HasThinking)
	assert.Contains(t, asst.Content, "[Thinking]")
	assert.Contains(t, asst.Content, "Let me think about recursion.")
	assert.Contains(t, asst.Content, "It is a function calling itself.")
	assert.Contains(t, asst.Content, "[/Thinking]")
	assert.Equal(t, "o1-preview", asst.Model)
}

// System nodes should have IsSystem = true and count in
// MessageCount.
func TestParseChatGPTExport_SystemMessage(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeChatGPTFixture(t, dir, "conversations-001.json", `[
  {
    "conversation_id": "sys-conv",
    "title": "System Test",
    "create_time": 1700000000.0,
    "update_time": 1700000060.0,
    "current_node": "node-2",
    "mapping": {
      "root": {
        "id": "root",
        "parent": null,
        "children": ["node-sys"],
        "message": null
      },
      "node-sys": {
        "id": "node-sys",
        "parent": "root",
        "children": ["node-1"],
        "message": {
          "id": "msg-sys",
          "create_time": 1700000005.0,
          "author": {"role": "system"},
          "content": {
            "content_type": "text",
            "parts": ["You are a helpful assistant."]
          },
          "status": "finished_successfully",
          "metadata": {}
        }
      },
      "node-1": {
        "id": "node-1",
        "parent": "node-sys",
        "children": ["node-2"],
        "message": {
          "id": "msg-1",
          "create_time": 1700000010.0,
          "author": {"role": "user"},
          "content": {
            "content_type": "text",
            "parts": ["Hi"]
          },
          "status": "finished_successfully",
          "metadata": {}
        }
      },
      "node-2": {
        "id": "node-2",
        "parent": "node-1",
        "children": [],
        "message": {
          "id": "msg-2",
          "create_time": 1700000020.0,
          "author": {"role": "assistant"},
          "content": {
            "content_type": "text",
            "parts": ["Hello!"]
          },
          "status": "finished_successfully",
          "metadata": {"model_slug": "gpt-4"}
        }
      }
    }
  }
]`)

	var results []parser.ParseResult
	err := parseChatGPTExport(dir, nil, func(r parser.ParseResult) error {
		results = append(results, r)
		return nil
	})
	require.NoError(t, err)
	require.Len(t, results, 1)

	s := results[0].Session
	assert.Equal(t, 3, s.MessageCount)
	assert.Equal(t, 1, s.UserMessageCount)

	msgs := results[0].Messages
	require.Len(t, msgs, 3)

	assert.True(t, msgs[0].IsSystem)
	assert.Equal(t, "You are a helpful assistant.", msgs[0].Content)
	assert.False(t, msgs[1].IsSystem)
	assert.Equal(t, parser.RoleUser, msgs[1].Role)
}

// Empty directory should produce no results and no error.
func TestParseChatGPTExport_EmptyDir(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	err := parseChatGPTExport(dir, nil, func(r parser.ParseResult) error {
		return nil
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no conversation files")
}

func TestParseChatGPTExport_SearchOnlyDir(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeChatGPTFixture(t, dir, "conversations.json", "[]")
	require.NoError(t, os.Chmod(dir, 0o100))
	t.Cleanup(func() { require.NoError(t, os.Chmod(dir, 0o700)) })
	if _, err := os.ReadDir(dir); err == nil {
		t.Skip("directory permissions are bypassed")
	}

	require.NoError(t, parseChatGPTExport(dir, nil, func(parser.ParseResult) error {
		return nil
	}))
}

// Multiple conversation files should all be processed.
func TestParseChatGPTExport_MultipleShards(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "ChatGPT [December]")
	require.NoError(t, os.Mkdir(dir, 0o755))

	shard := func(id, title string) string {
		return `[{
      "conversation_id": "` + id + `",
      "title": "` + title + `",
      "create_time": 1700000000.0,
      "update_time": 1700000060.0,
      "current_node": "node-1",
      "mapping": {
        "root": {
          "id": "root",
          "parent": null,
          "children": ["node-1"],
          "message": null
        },
        "node-1": {
          "id": "node-1",
          "parent": "root",
          "children": [],
          "message": {
            "id": "msg-1",
            "create_time": 1700000010.0,
            "author": {"role": "user"},
            "content": {
              "content_type": "text",
              "parts": ["Hello"]
            },
            "status": "finished_successfully",
            "metadata": {}
          }
        }
      }
    }]`
	}

	writeChatGPTFixture(t, dir, "conversations-001.json",
		shard("conv-a", "First"))
	writeChatGPTFixture(t, dir, "conversations-002.json",
		shard("conv-b", "Second"))

	var results []parser.ParseResult
	err := parseChatGPTExport(dir, nil, func(r parser.ParseResult) error {
		results = append(results, r)
		return nil
	})
	require.NoError(t, err)
	require.Len(t, results, 2)

	assert.Equal(t, "chatgpt:conv-a", results[0].Session.ID)
	assert.Equal(t, "chatgpt:conv-b", results[1].Session.ID)
}

// Verify DAG linearization walks from current_node to root and
// reverses.
func TestLinearizeDAG(t *testing.T) {
	t.Parallel()
	parent := "root"
	mapping := map[string]chatGPTNode{
		"root": {
			ID:       "root",
			Parent:   nil,
			Children: []string{"a"},
		},
		"a": {
			ID:       "a",
			Parent:   &parent,
			Children: []string{"b"},
		},
		"b": {
			ID:     "b",
			Parent: new("a"),
		},
	}

	nodes := linearizeDAG(mapping, "b")
	require.Len(t, nodes, 3)
	assert.Equal(t, "root", nodes[0].ID)
	assert.Equal(t, "a", nodes[1].ID)
	assert.Equal(t, "b", nodes[2].ID)
}

// A parent chain that loops must not hang the import; the walk keeps
// every node it reached before the repeat.
func TestParseChatGPTConversation_ParentCycle(t *testing.T) {
	tests := []struct {
		name    string
		data    string
		roles   []parser.RoleType
		content []string
	}{
		{
			name: "root parent points back to the current node",
			data: `{"conversation_id": "cycle", "current_node": "n2", "mapping": {
				"root": {"id": "root", "parent": "n2", "children": ["n1"]},
				"n1": {"id": "n1", "parent": "root", "children": ["n2"], "message": {"id": "m1",
					"author": {"role": "user"}, "content": {"content_type": "text", "parts": ["Question"]}}},
				"n2": {"id": "n2", "parent": "n1", "children": [], "message": {"id": "m2",
					"author": {"role": "assistant"}, "content": {"content_type": "text", "parts": ["Answer"]}}}
			}}`,
			roles:   []parser.RoleType{parser.RoleUser, parser.RoleAssistant},
			content: []string{"Question", "Answer"},
		},
		{
			name: "node is its own parent",
			data: `{"conversation_id": "self", "current_node": "n1", "mapping": {
				"n1": {"id": "n1", "parent": "n1", "children": [], "message": {"id": "m1",
					"author": {"role": "user"}, "content": {"content_type": "text", "parts": ["Only"]}}}
			}}`,
			roles:   []parser.RoleType{parser.RoleUser},
			content: []string{"Only"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := ParseChatGPTConversation([]byte(tt.data))
			require.NoError(t, err)
			require.Len(t, result.Messages, len(tt.roles))
			for i, m := range result.Messages {
				assert.Equal(t, tt.roles[i], m.Role)
				assert.Equal(t, tt.content[i], m.Content)
			}
		})
	}
}

func TestLinearizeDAG_EmptyCurrentNode(t *testing.T) {
	t.Parallel()
	nodes := linearizeDAG(map[string]chatGPTNode{}, "")
	assert.Nil(t, nodes)
}

func TestLinearizeDAG_MissingNode(t *testing.T) {
	t.Parallel()
	nodes := linearizeDAG(map[string]chatGPTNode{}, "missing")
	assert.Empty(t, nodes)
}

// Verify assembleContent handles all content types.
func TestAssembleContent(t *testing.T) {
	tests := []struct {
		name string
		c    chatGPTContent
		want string
	}{
		{
			name: "text with string parts",
			c: chatGPTContent{
				ContentType: "text",
				Parts:       rawParts("Hello", "World"),
			},
			want: "Hello\nWorld",
		},
		{
			name: "code block",
			c: chatGPTContent{
				ContentType: "code",
				Text:        "print(42)",
				Language:    "python",
			},
			want: "```python\nprint(42)\n```",
		},
		{
			name: "execution_output",
			c: chatGPTContent{
				ContentType: "execution_output",
				Text:        "42",
			},
			want: "```\n42\n```",
		},
		{
			name: "thoughts",
			c: chatGPTContent{
				ContentType: "thoughts",
				Thoughts: []chatGPTThought{
					{Content: "thinking hard"},
				},
			},
			want: "[Thinking]\nthinking hard\n[/Thinking]",
		},
		{
			name: "tether_quote",
			c: chatGPTContent{
				ContentType: "tether_quote",
				Text:        "some quote",
				Title:       "Source",
				URL:         "https://example.com",
			},
			want: "> some quote\n> -- [Source](https://example.com)",
		},
		{
			name: "reasoning_recap is skipped",
			c: chatGPTContent{
				ContentType: "reasoning_recap",
				Text:        "recap text",
			},
			want: "",
		},
		{
			name: "tether_browsing_display is skipped",
			c: chatGPTContent{
				ContentType: "tether_browsing_display",
			},
			want: "",
		},
		{
			name: "system_error",
			c: chatGPTContent{
				ContentType: "system_error",
				Text:        "something went wrong",
			},
			want: "something went wrong",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, _ := assembleContent(tt.c, nil, false, false, nil)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestAssembleContent_Voice(t *testing.T) {
	t.Parallel()
	c := chatGPTContent{
		ContentType: "multimodal_text",
		Parts: []jsontext.Value{
			jsontext.Value(`{"content_type":"audio_transcription","text":"Hello"}`),
			jsontext.Value(`{"content_type":"audio_asset_pointer","asset_pointer":"sediment://file_0000"}`),
		},
	}
	got, prior := assembleContent(c, nil, false, true, nil)
	assert.Equal(t, "Hello", got)
	assert.Empty(t, prior)
}

// Verify image asset resolution with a mock resolver.
func TestAssembleContent_ImageAsset(t *testing.T) {
	t.Parallel()
	c := chatGPTContent{
		ContentType: "multimodal_text",
		Parts: []jsontext.Value{
			jsontext.Value(`"Here is an image:"`),
			jsontext.Value(`{
				"content_type": "image_asset_pointer",
				"asset_pointer": "file-service://file-abc123"
			}`),
		},
	}

	resolver := &mockAssetResolver{
		files: map[string]string{
			"file-service://file-abc123": "/tmp/img.png",
		},
		copyRef: "asset://abc123.png",
	}

	got, _ := assembleContent(c, resolver, false, false, nil)
	assert.Contains(t, got, "Here is an image:")
	assert.Contains(t, got, "![image](asset://abc123.png)")
}

// Nil resolver should produce [image unavailable].
func TestAssembleContent_ImageAsset_NilResolver(t *testing.T) {
	t.Parallel()
	c := chatGPTContent{
		ContentType: "multimodal_text",
		Parts: []jsontext.Value{
			jsontext.Value(`{
				"content_type": "image_asset_pointer",
				"asset_pointer": "file-service://file-abc123"
			}`),
		},
	}

	got, _ := assembleContent(c, nil, false, false, nil)
	assert.Equal(t, "[image unavailable]", got)
}

func TestUnixFloatToTime(t *testing.T) {
	t.Run("nil", func(t *testing.T) {
		assert.True(t, unixFloatToTime(nil).IsZero())
	})

	t.Run("zero", func(t *testing.T) {
		z := 0.0
		assert.True(t, unixFloatToTime(&z).IsZero())
	})

	t.Run("valid", func(t *testing.T) {
		v := 1700000000.5
		got := unixFloatToTime(&v)
		assert.Equal(t, int64(1700000000), got.Unix())
		assert.Equal(t, 500000000, got.Nanosecond())
	})
}

// Conversation with web_search tool nodes.
func TestParseChatGPTExport_WebSearch(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeChatGPTFixture(t, dir, "conversations-001.json", `[
  {
    "conversation_id": "web-conv",
    "title": "Web Search",
    "create_time": 1700000000.0,
    "update_time": 1700000060.0,
    "current_node": "node-3",
    "mapping": {
      "root": {
        "id": "root",
        "parent": null,
        "children": ["node-1"],
        "message": null
      },
      "node-1": {
        "id": "node-1",
        "parent": "root",
        "children": ["node-2"],
        "message": {
          "id": "msg-1",
          "create_time": 1700000010.0,
          "author": {"role": "user"},
          "content": {
            "content_type": "text",
            "parts": ["Search for Go"]
          },
          "status": "finished_successfully",
          "metadata": {}
        }
      },
      "node-2": {
        "id": "node-2",
        "parent": "node-1",
        "children": ["node-3"],
        "message": {
          "id": "msg-2",
          "create_time": 1700000020.0,
          "author": {"role": "assistant"},
          "content": {
            "content_type": "text",
            "parts": ["Searching..."]
          },
          "status": "finished_successfully",
          "metadata": {"model_slug": "gpt-4"}
        }
      },
      "node-3": {
        "id": "node-3",
        "parent": "node-2",
        "children": [],
        "message": {
          "id": "msg-browse",
          "create_time": 1700000030.0,
          "author": {"role": "tool"},
          "content": {
            "content_type": "tether_quote",
            "text": "Go is great",
            "title": "Go Blog",
            "url": "https://go.dev/blog"
          },
          "status": "finished_successfully",
          "metadata": {}
        }
      }
    }
  }
]`)

	var results []parser.ParseResult
	err := parseChatGPTExport(dir, nil, func(r parser.ParseResult) error {
		results = append(results, r)
		return nil
	})
	require.NoError(t, err)
	require.Len(t, results, 1)

	msgs := results[0].Messages
	require.Len(t, msgs, 2)

	asst := msgs[1]
	assert.True(t, asst.HasToolUse)
	require.Len(t, asst.ToolCalls, 1)
	assert.Equal(t, "web_search", asst.ToolCalls[0].ToolName)
	assert.Equal(t, "Tool", asst.ToolCalls[0].Category)
}

// --- helpers ---

// rawParts creates jsontext.Value slices from strings for
// chatGPTContent.Parts test fixtures.
func rawParts(ss ...string) []jsontext.Value {
	var parts []jsontext.Value
	for _, s := range ss {
		parts = append(parts, jsontext.Value(stringutil.QuoteJSON(s)))
	}
	return parts
}

type mockAssetResolver struct {
	files   map[string]string
	copyRef string
}

func (m *mockAssetResolver) Resolve(
	pointer string,
) (string, bool) {
	p, ok := m.files[pointer]
	return p, ok
}

func (m *mockAssetResolver) Copy(string, bool) (string, error) {
	return m.copyRef, nil
}

// Thinking models write a thoughts node without thought text and a
// reasoning_recap node before each answer. Neither becomes a row, while an
// empty assistant node that a tool attaches to is kept.
func TestParseChatGPTConversation_DropsEmptyReplies(t *testing.T) {
	t.Parallel()
	node := func(id, parent, child, role, content string) string {
		children := "[]"
		if child != "" {
			children = `["` + child + `"]`
		}
		return `"` + id + `": {"id": "` + id + `", "parent": "` + parent +
			`", "children": ` + children + `, "message": {"id": "m-` + id +
			`", "author": {"role": "` + role + `"}, "content": ` + content +
			`, "metadata": {"model_slug": "test-model"}}}`
	}
	data := `{"conversation_id": "empty-replies", "current_node": "n7", "mapping": {` +
		`"root": {"id": "root", "children": ["n1"]},` +
		node("n1", "root", "n2", "user", `{"content_type": "text", "parts": ["Question"]}`) + `,` +
		node("n2", "n1", "n3", "assistant", `{"content_type": "thoughts", "thoughts": []}`) + `,` +
		node("n3", "n2", "n4", "assistant", `{"content_type": "reasoning_recap", "content": "Thought for 4s"}`) + `,` +
		node("n4", "n3", "n5", "assistant", `{"content_type": "text", "parts": [""]}`) + `,` +
		node("n5", "n4", "n6", "tool", `{"content_type": "tether_browsing_display"}`) + `,` +
		node("n6", "n5", "n7", "assistant", `{"content_type": "reasoning_recap", "content": "Thought for 2s"}`) + `,` +
		node("n7", "n6", "", "assistant", `{"content_type": "text", "parts": ["Answer"]}`) +
		`}}`

	result, err := ParseChatGPTConversation([]byte(data))
	require.NoError(t, err)

	msgs := result.Messages
	require.Len(t, msgs, 3)
	assert.Equal(t, parser.RoleUser, msgs[0].Role)
	assert.True(t, msgs[1].HasToolUse)
	assert.Equal(t, "web_search", msgs[1].ToolCalls[0].ToolName)
	assert.Equal(t, "Answer", msgs[2].Content)
	for i, m := range msgs {
		assert.Equal(t, i, m.Ordinal)
	}
	assert.Equal(t, 3, result.Session.MessageCount)
}

func TestAssembleTextPartsPreservesFencedJSON(t *testing.T) {
	const body = `{"hint":"Press “Send” to finish."}`
	parts := []jsontext.Value{
		jsontext.Value(`"“Before”\n` + "```json" + `"`),
		jsontext.Value(`"{\"hint\":\"Press “Send” to finish.\"}"`),
		jsontext.Value("\"```\\n“After”\""),
	}
	for _, role := range []string{"user", "assistant"} {
		t.Run(role, func(t *testing.T) {
			got, _ := assembleTextParts(parts, nil, role == "assistant", role == "user", nil)
			assert.Equal(t, "\"Before\"\n```json\n"+body+"\n```\n\"After\"", got)
		})
	}
}

func TestChatGPTFenceAcrossImage(t *testing.T) {
	parts := []jsontext.Value{
		jsontext.Value("\"```json\""),
		jsontext.Value(`{"content_type":"image_asset_pointer"}`),
		jsontext.Value(`"{\"hint\":\"Press “Send”\"}"`),
		jsontext.Value("\"```\""),
	}
	got, _ := assembleTextParts(parts, nil, true, false, nil)
	assert.Contains(t, got, parser.ImageUnavailable+"\n"+`{"hint":"Press “Send”"}`)
}

func TestParseChatGPTExportSkipsDamagedConversationWithoutAbortingShard(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeChatGPTFixture(t, dir, "conversations-001.json", `[
  {
    "conversation_id": "conv-first",
    "title": "First",
    "create_time": 1700000000.0,
    "update_time": 1700000010.0,
    "current_node": "n1",
    "mapping": {
      "n1": {
        "id": "n1",
        "parent": null,
        "children": [],
        "message": {
          "id": "m1",
          "create_time": 1700000005.0,
          "author": {"role": "user"},
          "content": {"content_type": "text", "parts": ["First prompt"]},
          "status": "finished_successfully",
          "metadata": {}
        }
      }
    }
  },
  {
    "conversation_id": "conv-middle-bad",
    "title": "Damaged",
    "create_time": 1700000020.0,
    "update_time": 1700000030.0,
    "current_node": "n-\ud83d",
    "mapping": {
      "n-\ud83d": {
        "id": "n-\ud83d",
        "parent": null,
        "children": [],
        "message": {
          "id": "m-bad",
          "create_time": 1700000025.0,
          "author": {"role": "user"},
          "content": {"content_type": "text", "parts": ["Damaged"]},
          "status": "finished_successfully",
          "metadata": {}
        }
      }
    }
  },
  {
    "conversation_id": "conv-third",
    "title": "Third",
    "create_time": 1700000040.0,
    "update_time": 1700000050.0,
    "current_node": "n3",
    "mapping": {
      "n3": {
        "id": "n3",
        "parent": null,
        "children": [],
        "message": {
          "id": "m3",
          "create_time": 1700000045.0,
          "author": {"role": "user"},
          "content": {"content_type": "text", "parts": ["Third prompt"]},
          "status": "finished_successfully",
          "metadata": {}
        }
      }
    }
  }
]`)

	var ids []string
	err := parseChatGPTExport(dir, nil, func(r parser.ParseResult) error {
		ids = append(ids, r.Session.ID)
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"chatgpt:conv-first", "chatgpt:conv-third"}, ids)
}

func TestParseChatGPTRejectsDamagedAssetPointerAndKeyOrderCollisions(t *testing.T) {
	t.Parallel()

	t.Run("damaged_asset_pointer_does_not_attach_sibling_image", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		writeChatGPTFixture(t, dir, "conversations-001.json", `[
  {
    "conversation_id": "conv-a",
    "title": "A",
    "create_time": 1700000000.0,
    "update_time": 1700000010.0,
    "current_node": "n1",
    "mapping": {
      "n1": {
        "id": "n1",
        "parent": null,
        "children": [],
        "message": {
          "id": "m1",
          "create_time": 1700000005.0,
          "author": {"role": "user"},
          "content": {
            "content_type": "multimodal_text",
            "parts": [
              {"content_type": "image_asset_pointer", "asset_pointer": "sediment://file_\ud83d"},
              "Look at A"
            ]
          },
          "status": "finished_successfully",
          "metadata": {}
        }
      }
    }
  },
  {
    "conversation_id": "conv-b",
    "title": "B",
    "create_time": 1700000020.0,
    "update_time": 1700000030.0,
    "current_node": "n2",
    "mapping": {
      "n2": {
        "id": "n2",
        "parent": null,
        "children": [],
        "message": {
          "id": "m2",
          "create_time": 1700000025.0,
          "author": {"role": "user"},
          "content": {
            "content_type": "multimodal_text",
            "parts": [
              {"content_type": "image_asset_pointer", "asset_pointer": "sediment://file_\ufffd"},
              "Look at B"
            ]
          },
          "status": "finished_successfully",
          "metadata": {}
        }
      }
    }
  }
]`)
		resolver := &mockAssetResolver{
			files:   map[string]string{"sediment://file_\ufffd": "/tmp/file_\ufffd.dat"},
			copyRef: "![img](file_b.png)",
		}
		var results []parser.ParseResult
		err := parseChatGPTExport(dir, resolver, func(r parser.ParseResult) error {
			results = append(results, r)
			return nil
		})
		require.NoError(t, err)
		require.Len(t, results, 1)
		assert.Equal(t, "chatgpt:conv-b", results[0].Session.ID)
		assert.Contains(t, results[0].Messages[0].Content, "![img](file_b.png)")

		// Direct single-conversation parse must also reject the damaged pointer.
		_, err = ParseChatGPTConversation([]byte(`{
			"conversation_id": "conv-a",
			"current_node": "n1",
			"mapping": {
				"n1": {
					"id": "n1",
					"parent": null,
					"children": [],
					"message": {
						"id": "m1",
						"author": {"role": "user"},
						"content": {
							"content_type": "multimodal_text",
							"parts": [{"content_type": "image_asset_pointer", "asset_pointer": "sediment://file_\ud83d"}]
						},
						"metadata": {}
					}
				}
			}
		}`))
		require.Error(t, err)
	})

	t.Run("mapping_key_collision_rejected_regardless_of_order", func(t *testing.T) {
		t.Parallel()
		nodeDamaged := `"n-\ud83d": {"id": "n-good", "parent": null, "children": [], "message": {"id": "m1", "author": {"role": "user"}, "content": {"content_type": "text", "parts": ["Damaged"]}, "metadata": {}}}`
		nodeValid := `"n-\ufffd": {"id": "n-\ufffd", "parent": null, "children": [], "message": {"id": "m2", "author": {"role": "user"}, "content": {"content_type": "text", "parts": ["Valid"]}, "metadata": {}}}`

		for _, tc := range []struct {
			name    string
			mapping string
		}{
			{name: "damaged_first", mapping: nodeDamaged + `,` + nodeValid},
			{name: "valid_first", mapping: nodeValid + `,` + nodeDamaged},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				raw := `{"conversation_id": "conv-order", "current_node": "n-\ufffd", "mapping": {` + tc.mapping + `}}`
				_, err := ParseChatGPTConversation([]byte(raw))
				require.Error(t, err)

				dir := t.TempDir()
				writeChatGPTFixture(t, dir, "conversations-001.json", `[`+raw+`]`)
				var count int
				err = parseChatGPTExport(dir, nil, func(parser.ParseResult) error {
					count++
					return nil
				})
				require.NoError(t, err)
				assert.Zero(t, count)
			})
		}
	})
}
