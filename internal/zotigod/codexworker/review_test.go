package codexworker

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/jayyao97/zotigo/core/session"
	"github.com/jayyao97/zotigo/internal/codexapp"
)

type reviewHost string

func (host reviewHost) Acquire(context.Context) (*codexapp.Lease, error) {
	return &codexapp.Lease{SocketPath: string(host)}, nil
}

func TestCodexReviewReadSession(t *testing.T) {
	testCodexReview(t, "")
}

func TestCodexReviewDisconnect(t *testing.T) {
	for _, when := range []string{"start", "read", "after"} {
		t.Run(when, func(t *testing.T) { testCodexReview(t, when) })
	}
}

func testCodexReview(t *testing.T, disconnect string) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	socket := filepath.Join(t.TempDir(), "app.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer func() { _ = conn.Close() }()
		send := func(text string) {
			if err := conn.WriteMessage(websocket.TextMessage, []byte(text)); err != nil {
				t.Error(err)
			}
		}
		for {
			var msg codexapp.Message
			if err := conn.ReadJSON(&msg); err != nil {
				return
			}
			switch msg.Method {
			case "initialize":
				send(`{"id":` + string(msg.ID) + `,"result":{}}`)
			case "thread/start":
				var params struct {
					DynamicTools []struct{ Tools []struct{ Name string } }
				}
				if json.Unmarshal(msg.Params, &params) != nil || len(params.DynamicTools) != 1 || len(params.DynamicTools[0].Tools) != 1 || params.DynamicTools[0].Tools[0].Name != "read_session" {
					t.Error("expected only read_session")
				}
				send(`{"id":` + string(msg.ID) + `,"result":{"thread":{"id":"thread"}}}`)
			case "turn/start":
				if disconnect == "start" {
					return
				}
				send(`{"id":` + string(msg.ID) + `,"result":{"turn":{"id":"turn"}}}`)
				send(`{"method":"thread/tokenUsage/updated","params":{"threadId":"thread","turnId":"turn","tokenUsage":{"total":{"totalTokens":40000}}}}`)
				send(`{"id":10,"method":"item/tool/call","params":{"threadId":"thread","turnId":"other","callId":"a","namespace":"zotigo","tool":"read_session","arguments":{}}}`)
			case "":
				if disconnect == "after" && string(msg.ID) == "11" {
					return
				}
				if string(msg.ID) == "10" {
					if msg.Error == nil {
						t.Error("wrong turn accepted")
					}
					send(`{"method":"item/started","params":{"threadId":"thread","turnId":"turn","item":{"type":"dynamicToolCall","namespace":"zotigo","tool":"read_session"}}}`)
					send(`{"id":11,"method":"item/tool/call","params":{"threadId":"thread","turnId":"turn","callId":"b","namespace":"zotigo","tool":"read_session","arguments":{"session_id":"target","message_sequence":42}}}`)
					continue
				}
				if string(msg.ID) != "11" || !strings.Contains(string(msg.Result), "evidence") {
					t.Errorf("unexpected response %+v", msg)
				}
				send(`{"method":"turn/completed","params":{"threadId":"thread","turn":{"id":"turn","status":"completed","items":[{"type":"dynamicToolCall","namespace":"zotigo","tool":"read_session"},{"type":"agentMessage","text":"done"}]}}}`)
				return
			}
		}
	})}
	go func() { _ = server.Serve(listener) }()
	defer func() { _ = server.Close() }()
	reads := 0
	var child *Child
	reader := func(_ context.Context, raw json.RawMessage) (string, error) {
		reads++
		if disconnect == "read" {
			_ = child.client.Close()
		}
		if !strings.Contains(string(raw), "target") {
			t.Errorf("unexpected arguments %s", raw)
		}
		return "evidence", nil
	}
	child, err = NewTextThread(ctx, reviewHost(socket), t.TempDir(), "model", "", "review", reader)
	if err != nil {
		t.Fatal(err)
	}
	defer child.Close()
	if disconnect != "" {
		if _, err := child.Run(ctx, "report", nil, nil, func(...session.DisplayContentPart) {}); !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("missing disconnect signal: %v", err)
		}
		return
	}
	if text, err := child.Run(ctx, "report", nil, nil, func(...session.DisplayContentPart) {}); err != nil || text != "done" || reads != 1 || child.Usage().TotalTokens != 40000 {
		t.Fatalf("result %q, reads %d, usage %+v, error %v", text, reads, child.Usage(), err)
	}
}
