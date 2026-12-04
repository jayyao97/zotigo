package anthropic_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/jayyao97/zotigo/core/protocol"
)

func TestAnthropicRefusalEndsTurnWithProviderReason(t *testing.T) {
	for _, tc := range []struct{ name, details, want string }{
		{"with details", `{"type":"refusal","category":"frontier_llm","explanation":"This request was flagged."}`, "Model provider refused this request (frontier_llm): This request was flagged."},
		{"without details", "null", "Model provider refused this request"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				requests.Add(1)
				writeSSE(w, fmt.Sprintf(`event: message_start
data: {"type":"message_start","message":{"type":"message","role":"assistant","content":[],"usage":{"input_tokens":17,"output_tokens":0}}}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"refusal","stop_details":%s},"usage":{"output_tokens":0}}

event: message_stop
data: {"type":"message_stop"}

`, tc.details))
			}))
			defer srv.Close()
			ag := newTestAgent(t, srv.URL)
			ch, err := ag.Run(context.Background(), "hello")
			if err != nil {
				t.Fatal(err)
			}
			var last protocol.Event
			for last = range ch {
			}
			if last.Type != protocol.EventTypeError || last.Error == nil || last.Error.Error() != tc.want {
				t.Fatalf("terminal event = %+v, want error %q", last, tc.want)
			}
			if last.Usage == nil || last.Usage.InputTokens != 17 {
				t.Fatalf("usage = %+v", last.Usage)
			}
			if n := requests.Load(); n != 1 {
				t.Fatalf("got %d provider requests, want 1", n)
			}
		})
	}
}
