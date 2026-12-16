package workerbase

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/jayyao97/zotigo/internal/zotigod/sessionlog"
	"github.com/jayyao97/zotigo/internal/zotigod/wire"
)

type RuntimeToolClient struct {
	Writer   *Writer
	Results  <-chan wire.RuntimeToolResult
	gateOnce sync.Once
	gate     chan struct{}
}

func (c *RuntimeToolClient) request(ctx context.Context, request wire.RuntimeToolRequest) (string, error) {
	if c == nil || c.Writer == nil || c.Results == nil {
		return "", errors.New("channel runtime tool transport is unavailable")
	}
	c.gateOnce.Do(func() { c.gate = make(chan struct{}, 1) })
	select {
	case c.gate <- struct{}{}:
	case <-ctx.Done():
		return "", ctx.Err()
	}
	defer func() { <-c.gate }()
	if err := ctx.Err(); err != nil {
		return "", err
	}
	requestID := sessionlog.NewID("runtime_tool")
	request.RequestID = requestID
	if err := c.Writer.SendRuntimeToolRequest(ctx, request); err != nil {
		return "", err
	}
	for {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case result, ok := <-c.Results:
			if !ok {
				return "", errors.New("channel runtime tool transport closed")
			}
			if result.RequestID != requestID {
				continue
			}
			if result.Error != "" {
				return "", errors.New(result.Error)
			}
			if request.Name == "wait_subagent" {
				if err := c.Writer.AcknowledgeWait(ctx, request.TurnID, requestID); err != nil {
					return "", err
				}
			}
			return result.Text, nil
		}
	}
}

// Live admission already holds the source Channel configuration fence. Only
// durable command replay performs this second RPC, avoiding recursive RLocks
// while the daemon waits for a live worker admission.
func AuthorizeRuntimeToolReplay(ctx context.Context, client *RuntimeToolClient, commandID string) error {
	if !strings.HasPrefix(commandID, "session_tool:") && !strings.HasPrefix(commandID, "trigger:") {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	arguments, _ := json.Marshal(map[string]string{"command_id": commandID})
	_, err := client.request(ctx, wire.RuntimeToolRequest{Namespace: "host", Name: "authorize_input", Arguments: arguments})
	return err
}
