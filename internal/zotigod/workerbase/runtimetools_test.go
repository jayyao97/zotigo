package workerbase

import (
	"context"
	"errors"
	"testing"

	"github.com/jayyao97/zotigo/internal/zotigod/wire"
)

func TestSessionToolTransportCancellation(t *testing.T) {
	writer := &Writer{sendCh: make(chan wire.Message, 1), done: make(chan struct{})}
	client := &RuntimeToolClient{Writer: writer, Results: make(chan wire.RuntimeToolResult)}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := client.request(ctx, wire.RuntimeToolRequest{Namespace: "zotigo", Name: "list_sessions", CallID: "stable-call"})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel error=%v", err)
	}
}

func TestReplayAuthorizesHostCreatedInputs(t *testing.T) {
	for _, id := range []string{"session_tool:a", "trigger:b"} {
		writer := &Writer{sendCh: make(chan wire.Message, 1), done: make(chan struct{})}
		results := make(chan wire.RuntimeToolResult, 1)
		client := &RuntimeToolClient{Writer: writer, Results: results}
		errCh := make(chan error, 1)
		go func() { errCh <- AuthorizeRuntimeToolReplay(context.Background(), client, id) }()
		request := (<-writer.sendCh).RuntimeToolRequest
		if request == nil || request.Namespace != "host" || request.Name != "authorize_input" {
			t.Fatalf("%s: request = %#v", id, request)
		}
		results <- wire.RuntimeToolResult{RequestID: request.RequestID, Error: "denied"}
		if err := <-errCh; err == nil {
			t.Fatalf("%s: denied replay was accepted", id)
		}
	}
	// Pre-rename notifications have no receipt. Replaying them as ordinary
	// input keeps the session usable instead of failing on every restart.
	for _, id := range []string{"item_user", "completion:old"} {
		writer := &Writer{sendCh: make(chan wire.Message, 1), done: make(chan struct{})}
		if err := AuthorizeRuntimeToolReplay(context.Background(), &RuntimeToolClient{Writer: writer}, id); err != nil {
			t.Fatalf("%s required authorization: %v", id, err)
		}
		if len(writer.sendCh) != 0 {
			t.Fatalf("%s sent authorize_input", id)
		}
	}
}

func TestWaitAcknowledgesMatchingResponse(t *testing.T) {
	writer := &Writer{sendCh: make(chan wire.Message, 1), done: make(chan struct{})}
	results := make(chan wire.RuntimeToolResult, 2)
	client := &RuntimeToolClient{Writer: writer, Results: results}
	done := make(chan error, 1)
	go func() {
		_, err := client.request(t.Context(), wire.RuntimeToolRequest{Name: "wait_subagent", TurnID: "turn"})
		done <- err
	}()
	req := (<-writer.sendCh).RuntimeToolRequest
	results <- wire.RuntimeToolResult{RequestID: "stale"}
	results <- wire.RuntimeToolResult{RequestID: req.RequestID, Text: "report"}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	ack := <-writer.sendCh
	if ack.Type != wire.MessageRuntimeToolAck || ack.RuntimeToolRequest.RequestID != req.RequestID || ack.RuntimeToolRequest.TurnID != "turn" {
		t.Fatal(ack)
	}
}
