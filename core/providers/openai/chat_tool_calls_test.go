package openai

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/jayyao97/zotigo/core/config"
	"github.com/jayyao97/zotigo/core/protocol"
)

func TestChatStreamToolCalls(t *testing.T) {
	weather := protocol.ToolCall{ID: "call_1", Name: "lookup_weather", Arguments: `{"city":"Paris"}`}
	const first = `{"delta":{"role":"assistant","content":"","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"lookup_weather","arguments":""}}]}}`
	const finish = `{"delta":{},"finish_reason":"tool_calls"}`
	for _, tt := range []struct {
		name      string
		choices   []string
		calls     []protocol.ToolCall
		text      string
		reason    protocol.FinishReason
		wantError bool
	}{
		{
			name: "empty content alongside each tool fragment",
			choices: []string{
				first,
				`{"delta":{"content":"","tool_calls":[{"index":0,"function":{"arguments":"{\"city\":"}}]}}`,
				`{"delta":{"content":"","tool_calls":[{"index":0,"function":{"arguments":"\"Paris\"}"}}]}}`,
				finish,
			},
			calls:  []protocol.ToolCall{weather},
			reason: protocol.FinishReasonToolCalls,
		},
		{
			name: "parallel interleaved calls with inline finish",
			choices: []string{
				first,
				`{"delta":{"tool_calls":[{"index":1,"id":"call_2","type":"function","function":{"name":"clock","arguments":"{"}},{"index":0,"function":{"arguments":"{\"city\":"}}]}}`,
				`{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"Paris\"}"}}]}}`,
				`{"delta":{"content":"Checking","tool_calls":[{"index":1,"function":{"arguments":"}"}}]},"finish_reason":"tool_calls"}`,
			},
			calls:  []protocol.ToolCall{weather, {Index: 1, ID: "call_2", Name: "clock", Arguments: "{}"}},
			text:   "Checking",
			reason: protocol.FinishReasonToolCalls,
		},
		{
			name: "null content and stop",
			choices: []string{
				`{"delta":{"content":null,"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"lookup_weather","arguments":"{\"city\":\"Paris\"}"}}]}}`,
				`{"delta":{},"finish_reason":"stop"}`,
			},
			calls:  []protocol.ToolCall{weather},
			reason: protocol.FinishReasonStop,
		},
		{
			name:    "truncated arguments",
			choices: []string{first, `{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{"}}]}}`, `{"delta":{},"finish_reason":"length"}`},
			reason:  protocol.FinishReasonLength,
		},
		{
			name:    "filtered response",
			choices: []string{first, `{"delta":{},"finish_reason":"content_filter"}`},
			reason:  protocol.FinishReasonContentFilter,
		},
		{
			name:      "tool finish without a payload",
			choices:   []string{finish},
			wantError: true,
		},
		{
			name: "incomplete parallel batch",
			choices: []string{
				first,
				`{"delta":{"tool_calls":[{"index":1,"function":{"name":"clock","arguments":"{}"}}]}}`,
				finish,
			},
			wantError: true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				for _, choice := range tt.choices {
					fmt.Fprintf(w, "data: {\"id\":\"test\",\"choices\":[%s]}\n\n", choice)
				}
				fmt.Fprint(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":4,\"completion_tokens\":1,\"total_tokens\":5}}\n\ndata: [DONE]\n\n")
			}))
			defer server.Close()
			p, err := New(config.ProfileConfig{Provider: "openai", Model: "example", APIKey: "test", BaseURL: server.URL, Params: map[string]any{"mode": "chat"}})
			if err != nil {
				t.Fatal(err)
			}
			events, err := p.StreamChat(t.Context(), []protocol.Message{protocol.NewUserMessage("hi")}, nil)
			if err != nil {
				t.Fatal(err)
			}
			var calls []protocol.ToolCall
			var text string
			var finished bool
			for e := range events {
				if finished {
					t.Errorf("event after finish: %s", e.Type)
				}
				switch e.Type {
				case protocol.EventTypeContentDelta:
					text += e.ContentPartDelta.Text
				case protocol.EventTypeToolCallEnd:
					if e.Index != e.ToolCall.Index {
						t.Error("inconsistent tool index")
					}
					calls = append(calls, *e.ToolCall)
				case protocol.EventTypeError, protocol.EventTypeFinish:
					finished = true
					if (e.Type == protocol.EventTypeError) != tt.wantError || e.FinishReason != tt.reason ||
						e.Usage == nil || e.Usage.TotalTokens != 5 {
						t.Errorf("unexpected terminal event: %+v", e)
					}
				}
			}
			if !finished || text != tt.text || !slices.Equal(calls, tt.calls) {
				t.Errorf("finished=%t text=%q calls=%+v, want text=%q calls=%+v", finished, text, calls, tt.text, tt.calls)
			}
		})
	}
}
