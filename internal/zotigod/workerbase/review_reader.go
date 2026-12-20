package workerbase

import (
	"context"
	"encoding/json"
)

// ReviewReader is bound by the daemon to one batch of watched messages.
type ReviewReader func(context.Context, json.RawMessage) (string, error)

func ReviewReadSpec() RuntimeToolSpec {
	return RuntimeToolSpec{
		Namespace: "zotigo", Name: "read_session",
		Description: "Read one truncated dialogue message from this review. Pass its session_id and sequence as message_sequence. Start at byte 0. To read the whole message, pass next_text_offset as text_offset until no continuation remains.",
		Schema: map[string]any{
			"type": "object", "additionalProperties": false,
			"required": []string{"session_id", "message_sequence"},
			"properties": map[string]any{
				"session_id":       map[string]any{"type": "string", "minLength": 1},
				"message_sequence": map[string]any{"type": "integer", "minimum": 1},
				"text_offset":      map[string]any{"type": "integer", "minimum": 0},
			},
		},
	}
}
