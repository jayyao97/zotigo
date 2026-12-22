package openai

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jayyao97/zotigo/core/config"
	"github.com/jayyao97/zotigo/core/protocol"
	"github.com/jayyao97/zotigo/core/providers"
)

func TestSSEKeepalive(t *testing.T) {
	t.Setenv("OPENAI_CUSTOM_HEADERS", "X-Proxy-Key: unrelated")
	t.Setenv("OPENAI_API_KEY", "other")
	t.Setenv("OPENAI_ORG_ID", "example-org")
	for _, api := range []struct{ mode, delta, end, failure string }{
		{"chat", "data: " + `{"id":"test","choices":[{"index":0,"delta":{"content":"OK"}}]}`,
			"data: " + `{"id":"test","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\ndata: [DONE]",
			`data: {"error":{"message":"rejected","code":"invalid_request_error"}}`},
		{"response", "event: response.output_text.delta\n" + `data: {"type":"response.output_text.delta","output_index":0,"delta":"OK"}`,
			"event: response.completed\n" + `data: {"type":"response.completed","response":{"status":"completed","output":[]}}`,
			"event: response.failed\n" + `data: {"type":"response.failed","response":{"error":{"message":"rejected","code":"invalid_request_error"}}}`},
	} {
		scenarios := []string{"stream", "malformed", "provider error", "cancel", "eof", "metered", "same frame"}
		if api.mode == "chat" {
			scenarios = append(scenarios, "partial tool")
		} else {
			scenarios = append(scenarios, "error event")
		}
		for _, scenario := range scenarios {
			t.Run(api.mode+"/"+scenario, func(t *testing.T) {
				var requests atomic.Int32
				ready := make(chan struct{}, 1)
				received := make(chan struct{}, 1)
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Header.Get("X-Proxy-Key") != "" || r.Header.Get("Authorization") != "Bearer test" || r.Header.Get("OpenAI-Organization") != "example-org" {
						t.Error("unexpected authentication headers")
					}
					if requests.Add(1) != 1 {
						http.Error(w, "unexpected retry", 400)
						return
					}
					w.Header().Set("Content-Type", "text/event-stream")
					send := func(s string) {
						_, _ = fmt.Fprint(w, s)
						w.(http.Flusher).Flush()
					}
					// Split both the comment and CRLF across flushed HTTP chunks.
					send(": keep")
					send("alive\r")
					send("\n\r")
					send("\n: second\n\n")
					switch scenario {
					case "cancel":
						ready <- struct{}{}
						<-r.Context().Done()
					case "eof":
						return
					case "partial tool":
						send(`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"tool","type":"function","function":{"name":"test","arguments":"{"}}]}}]}` + "\n\n")
					case "error event":
						send("event: error\n" + `data: {"type":"error","code":"server_error","message":"metered failure","usage":{"input_tokens":4,"output_tokens":1,"total_tokens":5}}` + "\n\n")
					case "same frame":
						if api.mode == "chat" {
							send(`data: {"error":{"code":"server_error","message":"metered failure"},"usage":{"prompt_tokens":4,"completion_tokens":1,"total_tokens":5}}` + "\n\n")
						} else {
							send(`data: {"error":{"code":"server_error","message":"metered failure"},"usage":{"input_tokens":4,"output_tokens":1,"total_tokens":5}}` + "\n\n")
						}
					case "metered":
						if api.mode == "chat" {
							send(`data: {"choices":[],"usage":{"prompt_tokens":4,"completion_tokens":1,"total_tokens":5}}` + "\n\n")
							send(`data: {"error":{"code":"server_error","message":"metered failure"}}` + "\n\n")
							return
						}
						send("event: response.failed\n" + `data: {"type":"response.failed","response":{"error":{"message":"metered failure","code":"server_error"},"usage":{"input_tokens":4,"output_tokens":1,"total_tokens":5}}}` + "\n\n")
					case "malformed":
						send("data: invalid\n\n")
					case "provider error":
						send(api.failure + "\n\n")
					case "stream":
						send(strings.ReplaceAll(api.delta, "\n", "\r\n") + "\r\n\r\n")
						// The first delta must reach the consumer before the server finishes.
						select {
						case <-received:
						case <-r.Context().Done():
							return
						}
						send(": between\n\n: more\r\n\r\n" + api.delta + "\n\n" + api.end + "\n\n")
					}
				}))
				defer srv.Close()
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				provider, err := providers.NewProvider(config.ProfileConfig{Provider: ProviderName, Model: "example", APIKey: "test", BaseURL: srv.URL, Params: map[string]any{"mode": api.mode}})
				if err != nil {
					t.Fatal(err)
				}
				events, err := provider.StreamChat(ctx, []protocol.Message{protocol.NewUserMessage("hi")}, nil)
				if err != nil {
					t.Fatal(err)
				}
				if scenario == "cancel" {
					select {
					case <-ready:
						cancel()
					case <-ctx.Done():
						t.Fatal(ctx.Err())
					}
				}
				var text strings.Builder
				var streamErr error
				finishes := 0
				for event := range events {
					switch event.Type {
					case protocol.EventTypeContentDelta:
						text.WriteString(event.ContentPartDelta.Text)
						if text.Len() == 2 && event.ContentPartDelta.Text != "" {
							received <- struct{}{}
						}
					case protocol.EventTypeToolCallDelta:
						if scenario != "partial tool" {
							t.Fatal("unexpected tool call")
						}
					case protocol.EventTypeContentEnd:
					case protocol.EventTypeFinish:
						finishes++
					case protocol.EventTypeError:
						streamErr = event.Error
						if (scenario == "metered" || scenario == "same frame" || scenario == "error event") && (event.Usage == nil || event.Usage.TotalTokens != 5) {
							t.Error("missing billed usage")
						}
						if (scenario == "eof" || scenario == "partial tool") && !event.MissingTerminal {
							t.Error("missing terminal flag")
						}
					default:
						t.Fatalf("unexpected event %s", event.Type)
					}
				}
				if requests.Load() != 1 {
					t.Fatalf("requests = %d", requests.Load())
				}
				switch scenario {
				case "stream":
					if text.String() != "OKOK" || finishes != 1 || streamErr != nil {
						t.Fatalf("text=%q finishes=%d error=%v", text.String(), finishes, streamErr)
					}
				default:
					if text.Len() != 0 || finishes != 0 {
						t.Fatalf("unexpected output %q finishes=%d", text.String(), finishes)
					}
					want := map[string]string{"error event": "metered failure", "partial tool": "before a terminal event", "same frame": "metered failure", "eof": "before a terminal event", "metered": "metered failure", "malformed": "invalid character", "provider error": "rejected", "cancel": "context canceled"}[scenario]
					if streamErr == nil || !strings.Contains(streamErr.Error(), want) {
						t.Fatalf("expected %q error, got %v", want, streamErr)
					}
				}
			})
		}
	}
}

func TestExplicitEmptyOpenAIEndpoint(t *testing.T) {
	t.Setenv("OPENAI_BASE_URL", "")
	if _, err := New(config.ProfileConfig{Model: "test"}); err == nil {
		t.Fatal("empty endpoint must not fall back to production")
	}
	if _, err := New(config.ProfileConfig{Model: "test", BaseURL: "http://localhost:1"}); err != nil {
		t.Fatal(err)
	}
}
