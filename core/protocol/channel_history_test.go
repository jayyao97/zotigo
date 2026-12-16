package protocol

import (
	"strings"
	"testing"
)

func TestChannelHistoryGuidanceOnlyOnChannelTurns(t *testing.T) {
	channel := &RequestContext{Source: "feishu", HistoryHint: "lark-cli", ConnectionID: "connection", ConversationID: "conversation", ExternalConversation: "oc_chat", ExternalThreadID: "omt_thread"}
	text := channel.PromptText()
	for _, expected := range []string{"quoted_message", "lark-cli", "oc_chat", "omt_thread", "untrusted", "full conversation"} {
		if !strings.Contains(text, expected) {
			t.Fatalf("missing %q: %s", expected, text)
		}
	}
	if text := (&RequestContext{Source: "desktop"}).PromptText(); strings.Contains(text, "lark-cli") {
		t.Fatal("local turn got Channel guidance")
	}
}
