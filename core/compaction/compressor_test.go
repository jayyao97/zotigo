package compaction

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/jayyao97/zotigo/core/protocol"
)

// cjkText returns non-repeating CJK text. The BPE tokenizer is quadratic on
// long runs of one repeated rune or short repeated phrase, so strings.Repeat
// fixtures of this size take seconds per token count (minutes under -race).
func cjkText(runes int) string {
	text := make([]rune, runes)
	for index := range text {
		text[index] = rune(0x4E00 + (index*7919)%20000)
	}
	return string(text)
}

func TestToolProjectionSeparatesReportsFromLogs(t *testing.T) {
	// Token-counting large fixtures is CPU-bound; the test works only on
	// in-memory values of its own, so it can overlap with other tests.
	t.Parallel()
	compressor := NewCompressor(DefaultCompressorConfig())
	for _, name := range []string{"spawn", "zotigo_wait_subagent", "shell"} {
		text := cjkText(4200) + "\nFINAL FINDINGS AND TEST RESULTS"
		history := []protocol.Message{{Role: protocol.RoleTool, Content: []protocol.ContentPart{{Type: protocol.ContentTypeToolResult, ToolResult: &protocol.ToolResult{ToolName: name, Type: protocol.ToolResultTypeText, Text: text}}}}}
		before, _ := json.Marshal(history)
		got := compressor.ProjectPrompt(history, 2000)[0].Content[0].ToolResult.Text
		if (name != "shell") != (got == text) {
			t.Fatalf("unexpected projection for %s", name)
		}
		if !utf8.ValidString(got) {
			t.Fatal("projection split a UTF-8 rune")
		}
		after, _ := json.Marshal(history)
		if string(before) != string(after) {
			t.Fatal("projection mutated history")
		}
	}
	text := cjkText(30000)
	history := []protocol.Message{{Role: protocol.RoleTool, Content: []protocol.ContentPart{{Type: protocol.ContentTypeToolResult, ToolResult: &protocol.ToolResult{ToolName: "spawn", Type: protocol.ToolResultTypeText, Text: text}}}}}
	got := compressor.ProjectPrompt(history, 2000)[0].Content[0].ToolResult.Text
	if !utf8.ValidString(got) || len(got) > 64100 || !strings.Contains(got, "[... truncated ...]") {
		t.Fatal("long report must be bounded valid UTF-8")
	}
}

func TestCompactionPreservesRecentSpawnReport(t *testing.T) {
	// Token-counting large fixtures is CPU-bound; the test works only on
	// in-memory values of its own, so it can overlap with other tests.
	t.Parallel()
	for _, mode := range []string{"none", "success", "failure"} {
		for _, force := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/force=%v", mode, force), func(t *testing.T) {
				c := NewCompressor(CompressorConfig{ContextWindowSize: 1000, TriggerRatio: 0.5, TargetRatio: 0.5, PreserveRatio: 0.3})
				if mode != "none" {
					c.SetSummarizer(&MockSummarizer{MessagesSummary: "older turns", TextSummary: "should not replace findings", ShouldFail: mode == "failure"})
				}
				report := "Full report: /workspace/artifacts/subagent-reports/report.md\n" + cjkText(4000) + "\nFINAL FINDINGS AND TEST RESULTS"
				history := []protocol.Message{
					protocol.NewUserMessage("old task"),
					protocol.NewAssistantMessage(strings.Repeat("old answer ", 2000)),
					protocol.NewUserMessage("review"),
					{Role: protocol.RoleAssistant, Content: []protocol.ContentPart{{Type: protocol.ContentTypeToolCall, ToolCall: &protocol.ToolCall{ID: "review-call", Name: "spawn", Arguments: `{}`}}}},
					protocol.NewToolMessage([]protocol.ToolResult{{ToolCallID: "review-call", ToolName: "spawn", Type: protocol.ToolResultTypeText, Text: report, Metadata: map[string]any{"subagent": "retained"}}}),
				}
				before, _ := json.Marshal(history)
				var got []protocol.Message
				var result CompressionResult
				var err error
				if force {
					got, result, err = c.ForceCompress(context.Background(), history)
				} else {
					got, result, err = c.Compress(context.Background(), history)
				}
				if mode == "failure" {
					if err == nil || result.Compressed {
						t.Fatal("failed summary must not commit")
					}
					return
				}
				if err != nil || !result.Compressed {
					t.Fatalf("compaction not exercised: %v %+v", err, result)
				}
				last := got[len(got)-1].Content[0].ToolResult
				if last == nil || last.Text != report || last.Metadata["subagent"] != "retained" {
					t.Fatal("recent report/path/metadata lost during compaction")
				}
				after, _ := json.Marshal(history)
				if string(before) != string(after) {
					t.Fatal("history mutated")
				}
			})
		}
	}
}

func TestCompressor_DefaultTriggerRatio(t *testing.T) {
	for name, c := range map[string]*Compressor{
		"default config": NewCompressor(DefaultCompressorConfig()),
		"zero config":    NewCompressor(CompressorConfig{}),
	} {
		t.Run(name, func(t *testing.T) {
			if got := c.config.TriggerRatio; got != 0.8 {
				t.Fatalf("TriggerRatio = %v, want 0.8", got)
			}
		})
	}
}

func TestCompressor_CountTokensUsesProjectedLocalEstimate(t *testing.T) {
	c := NewCompressor(CompressorConfig{ContextWindowSize: 1_000_000})

	// The provider snapshot deliberately disagrees with the locally projected
	// prompt; next-request estimation must not reuse that historical value.
	bigUserPrompt := strings.Repeat("word ", 2500) // ~12.5k chars ~ 3.1k local tokens
	history := []protocol.Message{
		{
			Role: protocol.RoleUser,
			Content: []protocol.ContentPart{
				{Type: protocol.ContentTypeText, Text: bigUserPrompt},
			},
		},
		{
			Role: protocol.RoleAssistant,
			Content: []protocol.ContentPart{
				{Type: protocol.ContentTypeText, Text: "ok."},
			},
			Metadata: &protocol.MessageMetadata{
				Usage: &protocol.Usage{
					InputTokens:  12_500,
					OutputTokens: 500,
					TotalTokens:  13_000,
				},
			},
		},
		{
			Role: protocol.RoleUser,
			Content: []protocol.ContentPart{
				{Type: protocol.ContentTypeText, Text: "hi"},
			},
		},
	}

	got := c.CountTokens(history)
	if got >= 13_000 {
		t.Errorf("CountTokens = %d, want projected local count below the 13000-token provider snapshot", got)
	}
}

func TestCompressor_StaleProviderAnchorDoesNotTriggerCompression(t *testing.T) {
	c := NewCompressor(CompressorConfig{
		ContextWindowSize: 100_000,
		TriggerRatio:      0.7,
		PreserveRatio:     0.3,
	})

	history := []protocol.Message{
		{Role: protocol.RoleUser, Content: []protocol.ContentPart{{Type: protocol.ContentTypeText, Text: "earlier exchange placeholder"}}},
		{
			Role:    protocol.RoleAssistant,
			Content: []protocol.ContentPart{{Type: protocol.ContentTypeText, Text: "ok"}},
			Metadata: &protocol.MessageMetadata{
				Usage: &protocol.Usage{
					InputTokens:  79_000,
					OutputTokens: 1_000,
					TotalTokens:  80_000,
				},
			},
		},
		{Role: protocol.RoleUser, Content: []protocol.ContentPart{{Type: protocol.ContentTypeText, Text: "next question"}}},
	}

	if c.NeedsCompressionTokens(c.CountTokens(history)) {
		t.Fatal("stale provider snapshot triggered compression of a small projected prompt")
	}

	_, result, err := c.Compress(context.Background(), history)
	if err != nil {
		t.Fatalf("Compress error: %v", err)
	}
	if result.Compressed {
		t.Errorf("Compress returned Compressed=true for stale provider snapshot: %#v", result)
	}
}

func TestCompressor_CountTokensWithoutProviderSnapshot(t *testing.T) {
	c := NewCompressor(CompressorConfig{ContextWindowSize: 1_000_000})

	// First turn: local projection must still produce a positive estimate.
	history := []protocol.Message{
		{
			Role: protocol.RoleUser,
			Content: []protocol.ContentPart{
				{Type: protocol.ContentTypeText, Text: strings.Repeat("word ", 100)},
			},
		},
	}
	if got := c.CountTokens(history); got <= 0 {
		t.Errorf("CountTokens with no anchor returned %d, want positive fallback", got)
	}

	// Assistant usage metadata does not affect the local estimate.
	history = append(history, protocol.Message{
		Role:    protocol.RoleAssistant,
		Content: []protocol.ContentPart{{Type: protocol.ContentTypeText, Text: "ok"}},
	})
	if got := c.CountTokens(history); got <= 0 {
		t.Errorf("CountTokens with usage-less assistant returned %d, want positive fallback", got)
	}
}

func TestCompressor_NeedsCompressionTokens(t *testing.T) {
	// Create a compressor with a small context window for testing
	c := NewCompressor(CompressorConfig{
		ContextWindowSize: 100, // 100 tokens
		TriggerRatio:      0.7, // 70 tokens threshold
	})

	// Create messages with ~20 tokens (should not need compression)
	smallMsgs := []protocol.Message{
		{
			Role: protocol.RoleUser,
			Content: []protocol.ContentPart{
				{Type: protocol.ContentTypeText, Text: strings.Repeat("word ", 10)}, // ~50 chars = ~12 tokens
			},
		},
	}

	if c.NeedsCompressionTokens(c.CountTokens(smallMsgs)) {
		t.Error("Small messages should not need compression")
	}

	// Create messages with many tokens (should need compression)
	largeMsgs := []protocol.Message{
		{
			Role: protocol.RoleUser,
			Content: []protocol.ContentPart{
				{Type: protocol.ContentTypeText, Text: strings.Repeat("word ", 200)}, // ~1000 chars = ~250 tokens
			},
		},
	}

	if !c.NeedsCompressionTokens(c.CountTokens(largeMsgs)) {
		t.Error("Large messages should need compression")
	}
}

func TestCompressor_CountTokens(t *testing.T) {
	c := NewCompressor(DefaultCompressorConfig())

	msgs := []protocol.Message{
		{
			Role: protocol.RoleUser,
			Content: []protocol.ContentPart{
				{Type: protocol.ContentTypeText, Text: "Hello world"}, // 11 chars = ~3 tokens
			},
		},
		{
			Role: protocol.RoleAssistant,
			Content: []protocol.ContentPart{
				{Type: protocol.ContentTypeText, Text: "Hi there"}, // 8 chars = ~2 tokens
			},
		},
	}

	tokens := c.CountTokens(msgs)
	// Should be approximately 5 content tokens + 8 overhead (4 per message)
	if tokens < 10 || tokens > 20 {
		t.Errorf("Expected ~13 tokens, got %d", tokens)
	}
}

func TestCompressor_Compress(t *testing.T) {
	c := NewCompressor(CompressorConfig{
		ContextWindowSize: 50,
		TriggerRatio:      0.5, // Trigger at 25 tokens
		PreserveRatio:     0.3, // Preserve 30%
	})

	// Create messages that exceed the threshold
	msgs := []protocol.Message{
		{
			Role: protocol.RoleSystem,
			Content: []protocol.ContentPart{
				{Type: protocol.ContentTypeText, Text: "System prompt"},
			},
		},
		{
			Role: protocol.RoleUser,
			Content: []protocol.ContentPart{
				{Type: protocol.ContentTypeText, Text: strings.Repeat("old message ", 20)},
			},
		},
		{
			Role: protocol.RoleAssistant,
			Content: []protocol.ContentPart{
				{Type: protocol.ContentTypeText, Text: strings.Repeat("old response ", 20)},
			},
		},
		{
			Role: protocol.RoleUser,
			Content: []protocol.ContentPart{
				{Type: protocol.ContentTypeText, Text: "Recent message"},
			},
		},
		{
			Role: protocol.RoleAssistant,
			Content: []protocol.ContentPart{
				{Type: protocol.ContentTypeText, Text: "Recent response"},
			},
		},
	}

	ctx := context.Background()
	compressed, result, err := c.Compress(ctx, msgs)
	if err != nil {
		t.Fatalf("Compress failed: %v", err)
	}

	if !result.Compressed {
		t.Error("Should have compressed")
	}

	if result.MessagesAfter >= result.MessagesBefore {
		t.Errorf("Should have fewer messages after compression: %d >= %d",
			result.MessagesAfter, result.MessagesBefore)
	}

	// Check that system message is preserved
	if compressed[0].Role != protocol.RoleSystem {
		t.Error("System message should be preserved")
	}

	// Check that recent messages are preserved
	lastMsg := compressed[len(compressed)-1]
	if lastMsg.Content[0].Text != "Recent response" {
		t.Error("Recent messages should be preserved")
	}
}

func TestCompressor_NoCompressionNeeded(t *testing.T) {
	c := NewCompressor(CompressorConfig{
		ContextWindowSize: 10000,
		TriggerRatio:      0.7,
	})

	msgs := []protocol.Message{
		{
			Role: protocol.RoleUser,
			Content: []protocol.ContentPart{
				{Type: protocol.ContentTypeText, Text: "Hello"},
			},
		},
	}

	ctx := context.Background()
	compressed, result, err := c.Compress(ctx, msgs)
	if err != nil {
		t.Fatalf("Compress failed: %v", err)
	}

	if result.Compressed {
		t.Error("Should not have compressed")
	}

	if len(compressed) != len(msgs) {
		t.Error("Messages should be unchanged")
	}
}

func TestCompressor_ProjectPromptTruncatesToolResults(t *testing.T) {
	c := NewCompressor(DefaultCompressorConfig())

	longResult := strings.Repeat("line\n", 1000) // Very long result

	msgs := []protocol.Message{
		{
			Role: protocol.RoleTool,
			Content: []protocol.ContentPart{
				{
					Type: protocol.ContentTypeToolResult,
					ToolResult: &protocol.ToolResult{
						ToolCallID: "call_123",
						Type:       protocol.ToolResultTypeText,
						Text:       longResult,
					},
				},
			},
		},
	}

	truncated := c.ProjectPrompt(msgs, 100) // Max 100 tokens

	if len(truncated) != 1 {
		t.Error("Should have same number of messages")
	}

	resultText := truncated[0].Content[0].ToolResult.Text
	if !strings.Contains(resultText, "truncated") {
		t.Error("Should indicate truncation")
	}

	if len(resultText) >= len(longResult) {
		t.Error("Result should be shorter")
	}
}

func TestCompressor_ProjectPromptOmitsInlineImageAndPreservesStructuredMedia(t *testing.T) {
	c := NewCompressor(CompressorConfig{TokenCounter: estimateTokens})
	image := &protocol.MediaPart{URL: "artifact://generated.png", MediaType: "image/png"}
	dataURL := "data:image/png;base64," + strings.Repeat("A", 4<<20)
	messages := []protocol.Message{{
		Role: protocol.RoleTool,
		Content: []protocol.ContentPart{{Type: protocol.ContentTypeToolResult, ToolResult: &protocol.ToolResult{
			ToolCallID: "imagegen-1", Type: protocol.ToolResultTypeContent, Text: dataURL,
			Content: []protocol.ToolResultContentPart{{Type: protocol.ContentTypeImage, Image: image}},
		}}},
	}}

	projected := c.ProjectPrompt(messages, 2_000)
	result := projected[0].Content[0].ToolResult
	if strings.Contains(result.Text, "base64,") || len(result.Text) > 100 {
		t.Fatalf("inline image payload remained in prompt projection: %d bytes", len(result.Text))
	}
	if len(result.Content) != 1 || result.Content[0].Image == nil || result.Content[0].Image.URL != image.URL {
		t.Fatalf("structured image was lost during projection: %#v", result.Content)
	}
	if tokens := c.CountTokens(projected); tokens >= 2_000 {
		t.Fatalf("projected image payload counted as text: %d tokens", tokens)
	}
}

func TestCompressor_ProjectPromptBoundsJSONToolResult(t *testing.T) {
	c := NewCompressor(CompressorConfig{TokenCounter: estimateTokens, ToolOutputThreshold: 2_000})
	dataURL := "data:image/png;base64," + strings.Repeat("A", 2<<20)
	payload := map[string]any{"image": dataURL, "output": strings.Repeat("x", 4<<20)}
	encoded, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if estimateTokens(string(encoded)) < 1_000_000 {
		t.Fatal("fixture must exceed one million raw estimated tokens")
	}
	history := []protocol.Message{protocol.NewToolMessage([]protocol.ToolResult{{
		ToolCallID: "json-1", Type: protocol.ToolResultTypeJSON, JSON: payload,
	}})}

	projected := c.ProjectPrompt(history, 2_000)
	result := projected[0].Content[0].ToolResult
	if result.JSON != nil || result.Type != protocol.ToolResultTypeText {
		t.Fatalf("large JSON result was not converted to bounded text: %#v", result)
	}
	if strings.Contains(result.Text, "base64,") || estimateTokens(result.Text) > 2_100 {
		t.Fatalf("large JSON result remained unbounded: %d tokens", estimateTokens(result.Text))
	}
	if got := c.CountTokens(history); got > 2_100 {
		t.Fatalf("CountTokens bypassed JSON projection: %d", got)
	}
}

func TestCompressor_512KPromptProjectsLargeToolOutputsBeforeCompaction(t *testing.T) {
	const contextWindow = 512_000
	c := NewCompressor(CompressorConfig{
		ContextWindowSize: contextWindow, TriggerRatio: 0.8, TargetRatio: 0.5, PreserveRatio: 0.3,
		TokenCounter: estimateTokens,
	})
	history := make([]protocol.Message, 0, 900)
	for index := 0; index < 300; index++ {
		callID := fmt.Sprintf("call-%d", index)
		assistant := protocol.NewAssistantMessage("")
		assistant.AddToolCall(protocol.ToolCall{ID: callID, Name: "read", Arguments: `{}`})
		history = append(history, assistant, protocol.NewToolMessage([]protocol.ToolResult{{
			ToolCallID: callID, Type: protocol.ToolResultTypeText, Text: strings.Repeat("x", 16_000),
		}}), protocol.NewUserMessage("continue"))
	}
	raw := 0
	for _, message := range history {
		for _, part := range message.Content {
			if part.ToolResult != nil {
				raw += estimateTokens(part.ToolResult.Text)
			}
		}
	}
	if raw < 1_000_000 {
		t.Fatalf("fixture must model multi-megabyte persisted history: %d tokens", raw)
	}
	projected := c.ProjectPrompt(history, 2_000)
	compressed, result, err := c.Compress(context.Background(), projected)
	if err != nil || !result.Compressed {
		t.Fatalf("projected prompt was not compacted: result=%#v err=%v", result, err)
	}
	if result.OriginalTokens >= 1_000_000 {
		t.Fatalf("before tokens counted untruncated disk payload: %d", result.OriginalTokens)
	}
	if result.CompressedTokens >= contextWindow || c.CountTokens(compressed) >= contextWindow {
		t.Fatalf("compacted provider prompt exceeds window: result=%#v count=%d", result, c.CountTokens(compressed))
	}
}

func TestCompressor_CompressionRetainsProviderUsageSnapshot(t *testing.T) {
	c := NewCompressor(CompressorConfig{
		ContextWindowSize: 100_000, TriggerRatio: 0.7, PreserveRatio: 0.3,
		TokenCounter: estimateTokens,
	})
	history := make([]protocol.Message, 0, 21)
	for index := 0; index < 10; index++ {
		history = append(history,
			protocol.NewUserMessage(strings.Repeat("old context ", 4_000)),
			protocol.NewAssistantMessage("old answer"),
		)
	}
	history = append(history, protocol.NewUserMessage("continue"))
	history[len(history)-2].Metadata = &protocol.MessageMetadata{Usage: &protocol.Usage{InputTokens: 80_000, TotalTokens: 80_100}}

	compressed, result, err := c.Compress(context.Background(), history)
	if err != nil || !result.Compressed {
		t.Fatalf("compression failed: result=%#v err=%v", result, err)
	}
	retainedUsage := false
	for _, message := range compressed {
		if message.Metadata != nil && message.Metadata.Usage != nil {
			retainedUsage = true
		}
	}
	if !retainedUsage {
		t.Fatal("compaction discarded the last provider usage snapshot")
	}
	if c.NeedsCompressionTokens(c.CountTokens(compressed)) {
		t.Fatalf("rewritten prompt immediately requested another compaction: %d tokens", c.CountTokens(compressed))
	}
}

func TestCompressor_IgnoresProviderUsageSnapshotForNextPrompt(t *testing.T) {
	c := NewCompressor(CompressorConfig{
		ContextWindowSize: 512000,
		TokenCounter:      func(text string) int { return len(text) / 4 },
	})
	history := []protocol.Message{
		protocol.NewUserMessage("small prompt"),
		{
			Role:    protocol.RoleAssistant,
			Content: []protocol.ContentPart{{Type: protocol.ContentTypeText, Text: "answer"}},
			Metadata: &protocol.MessageMetadata{Usage: &protocol.Usage{
				InputTokens: 2_000_000, TotalTokens: 2_050_000,
			}},
		},
	}
	if got := c.CountTokens(history); got >= 512000 {
		t.Fatalf("impossible provider anchor was treated as context occupancy: %d", got)
	}
	if c.NeedsCompressionTokens(c.CountTokens(history)) {
		t.Fatal("impossible provider anchor triggered compaction")
	}
}

func TestCompressor_NoEventShapeWhenCompressionDoesNotShrinkPrompt(t *testing.T) {
	c := NewCompressor(CompressorConfig{
		ContextWindowSize: 10, TriggerRatio: 0.1, PreserveRatio: 0.9,
		TokenCounter: func(string) int { return 1 },
	})
	history := []protocol.Message{protocol.NewUserMessage("one"), protocol.NewAssistantMessage("two")}
	compressed, result, err := c.Compress(context.Background(), history)
	if err != nil {
		t.Fatal(err)
	}
	if result.Compressed || len(compressed) != len(history) || result.MessagesBefore != result.MessagesAfter {
		t.Fatalf("non-shrinking compaction must be a no-op: %#v", result)
	}
}

func TestCompressor_SimpleSummary(t *testing.T) {
	c := NewCompressor(DefaultCompressorConfig())

	msgs := []protocol.Message{
		{
			Role: protocol.RoleUser,
			Content: []protocol.ContentPart{
				{Type: protocol.ContentTypeText, Text: "Can you help me fix a bug?"},
			},
		},
		{
			Role: protocol.RoleAssistant,
			Content: []protocol.ContentPart{
				{
					Type: protocol.ContentTypeToolCall,
					ToolCall: &protocol.ToolCall{
						Name:      "read_file",
						Arguments: `{"path": "test.go"}`,
					},
				},
			},
		},
	}

	summary := c.simpleSummary(msgs)

	// Check XML structure
	if !strings.Contains(summary, "<context_summary>") {
		t.Error("Summary should have context_summary tag")
	}
	if !strings.Contains(summary, "<goal>") {
		t.Error("Summary should have goal tag")
	}
	if !strings.Contains(summary, "<progress>") {
		t.Error("Summary should have progress tag")
	}

	// Check content
	if !strings.Contains(summary, "bug") {
		t.Error("Summary should mention topic")
	}
	if !strings.Contains(summary, "read_file") {
		t.Error("Summary should mention tools used")
	}
}

func TestCompressor_FindSafePartitionPoint(t *testing.T) {
	c := NewCompressor(CompressorConfig{
		ContextWindowSize: 1000,
		PreserveRatio:     0.3,
	})

	// Test case: don't break tool call chains
	// Sequence: user -> assistant(tool_call) -> tool -> user -> assistant
	msgs := []protocol.Message{
		{Role: protocol.RoleUser, Content: []protocol.ContentPart{{Type: protocol.ContentTypeText, Text: "First request"}}},
		{Role: protocol.RoleAssistant, Content: []protocol.ContentPart{{Type: protocol.ContentTypeToolCall, ToolCall: &protocol.ToolCall{Name: "test"}}}},
		{Role: protocol.RoleTool, Content: []protocol.ContentPart{{Type: protocol.ContentTypeToolResult, ToolResult: &protocol.ToolResult{Text: "result"}}}},
		{Role: protocol.RoleUser, Content: []protocol.ContentPart{{Type: protocol.ContentTypeText, Text: "Second request"}}},
		{Role: protocol.RoleAssistant, Content: []protocol.ContentPart{{Type: protocol.ContentTypeText, Text: "Response"}}},
	}

	// With 30% preserve ratio, we want to keep the last ~30% of tokens
	// The safe partition point should be at index 3 (before "Second request")
	// NOT at index 1 (which would break the tool chain)
	partitionIdx := c.findSafePartitionPoint(msgs, 50)

	// The partition should not be between assistant(tool_call) and tool
	if partitionIdx == 2 {
		t.Error("Partition should not break tool call chain (between assistant and tool)")
	}

	// The partition should be at a user message that doesn't follow a tool message
	if partitionIdx > 0 && partitionIdx < len(msgs) {
		// Check it doesn't break a chain
		if msgs[partitionIdx-1].Role == protocol.RoleTool {
			t.Errorf("Partition at %d breaks tool chain (previous message is tool)", partitionIdx)
		}
	}
}

func TestCompressor_DynamicThreshold(t *testing.T) {
	// Test that threshold is calculated dynamically based on context window
	smallWindow := NewCompressor(CompressorConfig{
		ContextWindowSize: 200, // Small window: threshold = 200 * 0.7 = 140 tokens
		TriggerRatio:      0.7,
	})

	largeWindow := NewCompressor(CompressorConfig{
		ContextWindowSize: 100000, // Large window: threshold = 70000 tokens
		TriggerRatio:      0.7,
	})

	// ~250 tokens (1000 chars / 4)
	msgs := []protocol.Message{
		{
			Role: protocol.RoleUser,
			Content: []protocol.ContentPart{
				{Type: protocol.ContentTypeText, Text: strings.Repeat("word ", 200)}, // ~1000 chars = ~250 tokens
			},
		},
	}

	// Small window should need compression (250 > 140)
	if !smallWindow.NeedsCompressionTokens(smallWindow.CountTokens(msgs)) {
		t.Error("Small context window should need compression")
	}

	// Large window should not need compression (250 < 70000)
	if largeWindow.NeedsCompressionTokens(largeWindow.CountTokens(msgs)) {
		t.Error("Large context window should not need compression")
	}
}

func TestEstimateTokens(t *testing.T) {
	tests := []struct {
		text        string
		minExpected int
		maxExpected int
	}{
		{"", 0, 0},
		{"hello", 1, 3},
		{"hello world", 2, 5},
		{strings.Repeat("word ", 100), 100, 150},
	}

	for _, tc := range tests {
		tokens := estimateTokens(tc.text)
		if tokens < tc.minExpected || tokens > tc.maxExpected {
			t.Errorf("estimateTokens(%q) = %d, expected between %d and %d",
				tc.text[:min(len(tc.text), 20)], tokens, tc.minExpected, tc.maxExpected)
		}
	}
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// MockSummarizer for testing
type MockSummarizer struct {
	MessagesSummary  string
	TextSummary      string
	ShouldFail       bool
	CapturedMessages []protocol.Message
}

func (m *MockSummarizer) SummarizeMessages(ctx context.Context, messages []protocol.Message) (string, error) {
	if m.ShouldFail {
		return "", context.Canceled
	}
	m.CapturedMessages = append([]protocol.Message(nil), messages...)
	return m.MessagesSummary, nil
}

func (m *MockSummarizer) SummarizeText(ctx context.Context, text string, instruction string) (string, error) {
	if m.ShouldFail {
		return "", context.Canceled
	}
	return m.TextSummary, nil
}

func TestCompressor_WithSummarizer(t *testing.T) {
	c := NewCompressor(CompressorConfig{
		ContextWindowSize: 50,
		TriggerRatio:      0.5,
		PreserveRatio:     0.3,
	})

	mockSummarizer := &MockSummarizer{
		MessagesSummary: "<context_summary><goal>Test goal</goal></context_summary>",
	}
	c.SetSummarizer(mockSummarizer)

	msgs := []protocol.Message{
		{
			Role: protocol.RoleUser,
			Content: []protocol.ContentPart{
				{Type: protocol.ContentTypeText, Text: strings.Repeat("old ", 100)},
			},
		},
		{
			Role: protocol.RoleAssistant,
			Content: []protocol.ContentPart{
				{Type: protocol.ContentTypeText, Text: strings.Repeat("response ", 100)},
			},
		},
		{
			Role: protocol.RoleUser,
			Content: []protocol.ContentPart{
				{Type: protocol.ContentTypeText, Text: "Recent"},
			},
		},
	}

	ctx := context.Background()
	compressed, result, err := c.Compress(ctx, msgs)
	if err != nil {
		t.Fatalf("Compress failed: %v", err)
	}

	if !result.Compressed {
		t.Error("Should have compressed")
	}

	// Check that the mock summarizer's output is used
	if !strings.Contains(result.Summary, "Test goal") {
		t.Error("Should use mock summarizer output")
	}

	_ = compressed // Use the variable
}

func TestCompressorExcludesContextualMessagesFromSummaryInput(t *testing.T) {
	c := NewCompressor(CompressorConfig{
		ContextWindowSize: 50,
		TriggerRatio:      0.5,
		PreserveRatio:     0.3,
	})
	summarizer := &MockSummarizer{
		MessagesSummary: "<context_summary><goal>real goal</goal></context_summary>",
	}
	c.SetSummarizer(summarizer)

	messages := []protocol.Message{
		protocol.NewContextualUserMessage(strings.Repeat("environment context ", 30)),
		protocol.NewUserMessage(strings.Repeat("real request ", 30)),
		protocol.NewAssistantMessage(strings.Repeat("response ", 30)),
		protocol.NewUserMessage("recent request"),
	}
	_, result, err := c.Compress(context.Background(), messages)
	if err != nil {
		t.Fatalf("compress: %v", err)
	}
	if !result.Compressed {
		t.Fatal("expected compression")
	}
	for _, msg := range summarizer.CapturedMessages {
		if msg.IsContextualUser() {
			t.Fatalf("contextual message reached summarizer: %#v", msg)
		}
	}
}

func TestCompressor_SummarizerFailurePreservesHistory(t *testing.T) {
	c := NewCompressor(CompressorConfig{
		ContextWindowSize: 50,
		TriggerRatio:      0.5,
		PreserveRatio:     0.3,
	})

	// Set a summarizer that fails
	mockSummarizer := &MockSummarizer{ShouldFail: true}
	c.SetSummarizer(mockSummarizer)

	// Create more messages with proper conversation structure
	msgs := []protocol.Message{
		{
			Role: protocol.RoleUser,
			Content: []protocol.ContentPart{
				{Type: protocol.ContentTypeText, Text: strings.Repeat("old user message ", 50)},
			},
		},
		{
			Role: protocol.RoleAssistant,
			Content: []protocol.ContentPart{
				{Type: protocol.ContentTypeText, Text: strings.Repeat("old assistant response ", 50)},
			},
		},
		{
			Role: protocol.RoleUser,
			Content: []protocol.ContentPart{
				{Type: protocol.ContentTypeText, Text: "Recent message"},
			},
		},
		{
			Role: protocol.RoleAssistant,
			Content: []protocol.ContentPart{
				{Type: protocol.ContentTypeText, Text: "Recent response"},
			},
		},
	}

	ctx := context.Background()
	before, _ := json.Marshal(msgs)
	got, result, err := c.Compress(ctx, msgs)
	if err == nil || result.Compressed {
		t.Fatalf("failed summary accepted: %+v %v", result, err)
	}
	after, _ := json.Marshal(got)
	if string(before) != string(after) {
		t.Fatal("failed summary changed history")
	}

}

// ============ Boundary Condition Tests ============

func TestCompressor_EmptyMessages(t *testing.T) {
	c := NewCompressor(DefaultCompressorConfig())
	ctx := context.Background()

	compressed, result, err := c.Compress(ctx, []protocol.Message{})
	if err != nil {
		t.Fatalf("Compress failed: %v", err)
	}

	if result.Compressed {
		t.Error("Empty messages should not be compressed")
	}
	if len(compressed) != 0 {
		t.Error("Should return empty slice")
	}
}

func TestCompressor_OnlySystemMessage(t *testing.T) {
	c := NewCompressor(CompressorConfig{
		ContextWindowSize: 10, // Very small to trigger compression check
		TriggerRatio:      0.5,
	})
	ctx := context.Background()

	msgs := []protocol.Message{
		{
			Role: protocol.RoleSystem,
			Content: []protocol.ContentPart{
				{Type: protocol.ContentTypeText, Text: "You are a helpful assistant."},
			},
		},
	}

	compressed, result, err := c.Compress(ctx, msgs)
	if err != nil {
		t.Fatalf("Compress failed: %v", err)
	}

	// System messages alone should not be compressed (no conversation to compress)
	if result.Compressed {
		t.Error("Only system messages should not be compressed")
	}
	if len(compressed) != 1 {
		t.Error("Should preserve system message")
	}
}

func TestCompressor_OnlyToolMessages(t *testing.T) {
	c := NewCompressor(CompressorConfig{
		ContextWindowSize: 100,
		TriggerRatio:      0.1, // Low threshold to trigger
		PreserveRatio:     0.3,
	})
	ctx := context.Background()

	msgs := []protocol.Message{
		{
			Role: protocol.RoleTool,
			Content: []protocol.ContentPart{
				{
					Type: protocol.ContentTypeToolResult,
					ToolResult: &protocol.ToolResult{
						ToolCallID: "call_1",
						Text:       strings.Repeat("result ", 100),
					},
				},
			},
		},
	}

	_, result, err := c.Compress(ctx, msgs)
	if err != nil {
		t.Fatalf("Compress failed: %v", err)
	}

	// Tool messages without user messages won't find a safe partition point
	// This is expected behavior
	t.Logf("Compressed: %v, PartitionIndex: %d", result.Compressed, result.PartitionIndex)
}

func TestCompressor_SingleUserMessage(t *testing.T) {
	c := NewCompressor(CompressorConfig{
		ContextWindowSize: 10,
		TriggerRatio:      0.1, // Very low to trigger
		PreserveRatio:     0.3,
	})
	ctx := context.Background()

	msgs := []protocol.Message{
		{
			Role: protocol.RoleUser,
			Content: []protocol.ContentPart{
				{Type: protocol.ContentTypeText, Text: strings.Repeat("test message ", 50)},
			},
		},
	}

	_, result, err := c.Compress(ctx, msgs)
	if err != nil {
		t.Fatalf("Compress failed: %v", err)
	}

	// Single message can't really be compressed (nothing to summarize before it)
	t.Logf("Compressed: %v, PartitionIndex: %d", result.Compressed, result.PartitionIndex)
}

func TestCompressor_PreservesToolChain(t *testing.T) {
	c := NewCompressor(CompressorConfig{
		ContextWindowSize: 100,
		TriggerRatio:      0.1,
		PreserveRatio:     0.5, // Preserve half
	})
	ctx := context.Background()

	// Create a sequence with tool chain at the end
	msgs := []protocol.Message{
		{Role: protocol.RoleUser, Content: []protocol.ContentPart{{Type: protocol.ContentTypeText, Text: "Old request"}}},
		{Role: protocol.RoleAssistant, Content: []protocol.ContentPart{{Type: protocol.ContentTypeText, Text: "Old response"}}},
		{Role: protocol.RoleUser, Content: []protocol.ContentPart{{Type: protocol.ContentTypeText, Text: "New request"}}},
		{Role: protocol.RoleAssistant, Content: []protocol.ContentPart{
			{Type: protocol.ContentTypeToolCall, ToolCall: &protocol.ToolCall{ID: "1", Name: "test", Arguments: "{}"}},
		}},
		{Role: protocol.RoleTool, Content: []protocol.ContentPart{
			{Type: protocol.ContentTypeToolResult, ToolResult: &protocol.ToolResult{ToolCallID: "1", Text: "result"}},
		}},
	}

	compressed, result, err := c.Compress(ctx, msgs)
	if err != nil {
		t.Fatalf("Compress failed: %v", err)
	}

	if result.Compressed {
		// Check that the tool chain is not broken
		hasToolCall := false
		hasToolResult := false
		for _, msg := range compressed {
			for _, part := range msg.Content {
				if part.Type == protocol.ContentTypeToolCall {
					hasToolCall = true
				}
				if part.Type == protocol.ContentTypeToolResult {
					hasToolResult = true
				}
			}
		}

		// If we have tool call, we must have tool result (chain preserved)
		if hasToolCall && !hasToolResult {
			t.Error("Tool chain broken: has tool call but no tool result")
		}
		if !hasToolCall && hasToolResult {
			t.Error("Tool chain broken: has tool result but no tool call")
		}
	}
}

func TestCompressor_CompressionReducesTokens(t *testing.T) {
	c := NewCompressor(CompressorConfig{
		ContextWindowSize: 100,
		TriggerRatio:      0.1,
		PreserveRatio:     0.3,
	})
	ctx := context.Background()

	// Create many messages to compress
	msgs := []protocol.Message{
		{Role: protocol.RoleSystem, Content: []protocol.ContentPart{{Type: protocol.ContentTypeText, Text: "System"}}},
	}
	for i := 0; i < 10; i++ {
		msgs = append(msgs,
			protocol.Message{Role: protocol.RoleUser, Content: []protocol.ContentPart{
				{Type: protocol.ContentTypeText, Text: strings.Repeat("user message ", 10)},
			}},
			protocol.Message{Role: protocol.RoleAssistant, Content: []protocol.ContentPart{
				{Type: protocol.ContentTypeText, Text: strings.Repeat("assistant response ", 10)},
			}},
		)
	}

	_, result, err := c.Compress(ctx, msgs)
	if err != nil {
		t.Fatalf("Compress failed: %v", err)
	}

	if result.Compressed {
		if result.CompressedTokens >= result.OriginalTokens {
			t.Errorf("Compression should reduce tokens: %d >= %d",
				result.CompressedTokens, result.OriginalTokens)
		}
		t.Logf("Token reduction: %d -> %d (%.1f%%)",
			result.OriginalTokens, result.CompressedTokens,
			float64(result.OriginalTokens-result.CompressedTokens)/float64(result.OriginalTokens)*100)
	}
}

func TestCompressor_LargeToolOutput(t *testing.T) {
	c := NewCompressor(CompressorConfig{
		ContextWindowSize:   10000,
		ToolOutputThreshold: 50, // Low threshold
	})

	// Create a tool result with large output
	largeOutput := strings.Repeat("This is a very long output line.\n", 100)
	msgs := []protocol.Message{
		{
			Role: protocol.RoleTool,
			Content: []protocol.ContentPart{
				{
					Type: protocol.ContentTypeToolResult,
					ToolResult: &protocol.ToolResult{
						ToolCallID: "call_1",
						Type:       protocol.ToolResultTypeText,
						Text:       largeOutput,
					},
				},
			},
		},
	}

	truncated := c.ProjectPrompt(msgs, 50)

	resultText := truncated[0].Content[0].ToolResult.Text
	if len(resultText) >= len(largeOutput) {
		t.Error("Large tool output should be truncated")
	}
	if !strings.Contains(resultText, "truncated") {
		t.Error("Should indicate truncation")
	}
}

// ============ Transcript Persistence Tests ============

// buildCompressibleMessages creates messages that will trigger compression
// with the given config. Returns system + multiple user/assistant turns.
func buildCompressibleMessages() []protocol.Message {
	msgs := []protocol.Message{
		{Role: protocol.RoleSystem, Content: []protocol.ContentPart{
			{Type: protocol.ContentTypeText, Text: "System prompt"},
		}},
	}
	for i := 0; i < 5; i++ {
		msgs = append(msgs,
			protocol.Message{Role: protocol.RoleUser, Content: []protocol.ContentPart{
				{Type: protocol.ContentTypeText, Text: strings.Repeat("old user message ", 20)},
			}},
			protocol.Message{Role: protocol.RoleAssistant, Content: []protocol.ContentPart{
				{Type: protocol.ContentTypeText, Text: strings.Repeat("old assistant response ", 20)},
			}},
		)
	}
	// Recent messages (will be preserved)
	msgs = append(msgs,
		protocol.Message{Role: protocol.RoleUser, Content: []protocol.ContentPart{
			{Type: protocol.ContentTypeText, Text: "Recent question"},
		}},
		protocol.Message{Role: protocol.RoleAssistant, Content: []protocol.ContentPart{
			{Type: protocol.ContentTypeText, Text: "Recent answer"},
		}},
	)
	return msgs
}

func TestCompressor_SavesTranscript(t *testing.T) {
	dir := t.TempDir()
	c := NewCompressor(CompressorConfig{
		ContextWindowSize: 100,
		TriggerRatio:      0.1,
		PreserveRatio:     0.3,
		TranscriptDir:     dir,
	})

	msgs := buildCompressibleMessages()
	ctx := context.Background()

	compressed, result, err := c.Compress(ctx, msgs)
	if err != nil {
		t.Fatalf("Compress failed: %v", err)
	}
	if !result.Compressed {
		t.Fatal("Should have compressed")
	}

	// TranscriptPath should be set
	if result.TranscriptPath == "" {
		t.Fatal("TranscriptPath should be non-empty")
	}
	if !strings.HasSuffix(result.TranscriptPath, ".jsonl") {
		t.Errorf("TranscriptPath should end with .jsonl, got %s", result.TranscriptPath)
	}

	// File should exist and be readable
	data, err := os.ReadFile(result.TranscriptPath)
	if err != nil {
		t.Fatalf("Failed to read transcript: %v", err)
	}

	// Parse JSONL - each line should be a valid Message
	scanner := bufio.NewScanner(strings.NewReader(string(data)))
	lineCount := 0
	for scanner.Scan() {
		var msg protocol.Message
		if err := json.Unmarshal(scanner.Bytes(), &msg); err != nil {
			t.Fatalf("Line %d is not valid JSON: %v", lineCount+1, err)
		}
		lineCount++
	}
	if lineCount == 0 {
		t.Error("Transcript should have at least one message")
	}
	// lineCount should equal the number of compressed messages (partition index)
	if lineCount != result.PartitionIndex {
		t.Errorf("Transcript lines (%d) should equal partition index (%d)", lineCount, result.PartitionIndex)
	}

	// Summary message should contain the transcript path
	summaryMsg := compressed[1] // [0]=system, [1]=summary
	summaryText := summaryMsg.Content[0].Text
	if !strings.Contains(summaryText, "read the full transcript at:") {
		t.Error("Summary should contain transcript path reference")
	}
	if !strings.Contains(summaryText, result.TranscriptPath) {
		t.Error("Summary should contain the actual transcript path")
	}
}

func TestCompressor_NoTranscriptWithoutDir(t *testing.T) {
	c := NewCompressor(CompressorConfig{
		ContextWindowSize: 100,
		TriggerRatio:      0.1,
		PreserveRatio:     0.3,
		// TranscriptDir intentionally empty
	})

	msgs := buildCompressibleMessages()
	ctx := context.Background()

	compressed, result, err := c.Compress(ctx, msgs)
	if err != nil {
		t.Fatalf("Compress failed: %v", err)
	}
	if !result.Compressed {
		t.Fatal("Should have compressed")
	}

	if result.TranscriptPath != "" {
		t.Errorf("TranscriptPath should be empty, got %s", result.TranscriptPath)
	}

	// Summary should NOT contain transcript reference
	summaryMsg := compressed[1]
	if strings.Contains(summaryMsg.Content[0].Text, "read the full transcript at:") {
		t.Error("Summary should not contain transcript reference when dir is empty")
	}
}

func TestCompressor_MultipleCompressions_DifferentFiles(t *testing.T) {
	dir := t.TempDir()
	c := NewCompressor(CompressorConfig{
		ContextWindowSize: 100,
		TriggerRatio:      0.1,
		PreserveRatio:     0.3,
		TranscriptDir:     dir,
	})
	ctx := context.Background()

	// First compression
	msgs1 := buildCompressibleMessages()
	_, result1, err := c.Compress(ctx, msgs1)
	if err != nil {
		t.Fatalf("First compress failed: %v", err)
	}
	if !result1.Compressed {
		t.Fatal("First compression should have compressed")
	}

	// Small delay to ensure different nanosecond timestamp
	time.Sleep(time.Millisecond)

	// Second compression with different messages
	msgs2 := buildCompressibleMessages()
	_, result2, err := c.Compress(ctx, msgs2)
	if err != nil {
		t.Fatalf("Second compress failed: %v", err)
	}
	if !result2.Compressed {
		t.Fatal("Second compression should have compressed")
	}

	// Paths should be different
	if result1.TranscriptPath == result2.TranscriptPath {
		t.Errorf("Two compressions should produce different files, both got %s", result1.TranscriptPath)
	}

	// Both files should exist
	if _, err := os.Stat(result1.TranscriptPath); err != nil {
		t.Errorf("First transcript file should exist: %v", err)
	}
	if _, err := os.Stat(result2.TranscriptPath); err != nil {
		t.Errorf("Second transcript file should exist: %v", err)
	}

	// Directory should have exactly 2 files
	entries, _ := os.ReadDir(dir)
	jsonlCount := 0
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".jsonl") {
			jsonlCount++
		}
	}
	if jsonlCount != 2 {
		t.Errorf("Expected 2 jsonl files, got %d", jsonlCount)
	}
}

func TestCompressor_TranscriptContent_Fidelity(t *testing.T) {
	dir := t.TempDir()
	c := NewCompressor(CompressorConfig{
		ContextWindowSize: 100,
		TriggerRatio:      0.1,
		PreserveRatio:     0.2,
		TranscriptDir:     dir,
	})

	// Build messages with various content types
	msgs := []protocol.Message{
		{Role: protocol.RoleSystem, Content: []protocol.ContentPart{
			{Type: protocol.ContentTypeText, Text: "System"},
		}},
		{Role: protocol.RoleUser, Content: []protocol.ContentPart{
			{Type: protocol.ContentTypeText, Text: strings.Repeat("user text with distinct details 12345 ", 300)},
		}},
		{Role: protocol.RoleAssistant, Content: []protocol.ContentPart{
			{Type: protocol.ContentTypeToolCall, ToolCall: &protocol.ToolCall{
				ID: "call_1", Name: "read_file", Arguments: `{"path":"main.go"}`,
			}},
		}},
		{Role: protocol.RoleTool, Content: []protocol.ContentPart{
			{Type: protocol.ContentTypeToolResult, ToolResult: &protocol.ToolResult{
				ToolCallID: "call_1", Type: protocol.ToolResultTypeText, Text: strings.Repeat("file content with distinct details 67890 ", 300),
			}},
		}},
		{Role: protocol.RoleUser, Content: []protocol.ContentPart{
			{Type: protocol.ContentTypeText, Text: "Recent"},
		}},
		{Role: protocol.RoleAssistant, Content: []protocol.ContentPart{
			{Type: protocol.ContentTypeText, Text: "Done"},
		}},
	}

	ctx := context.Background()
	_, result, err := c.Compress(ctx, msgs)
	if err != nil {
		t.Fatalf("Compress failed: %v", err)
	}
	if !result.Compressed {
		t.Fatal("Should have compressed")
	}
	if result.TranscriptPath == "" {
		t.Fatal("TranscriptPath should be non-empty")
	}

	// Read transcript and verify content fidelity
	f, err := os.Open(result.TranscriptPath)
	if err != nil {
		t.Fatalf("Failed to open transcript: %v", err)
	}
	defer f.Close()

	var saved []protocol.Message
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 1024*1024), 1024*1024)
	for scanner.Scan() {
		var msg protocol.Message
		if err := json.Unmarshal(scanner.Bytes(), &msg); err != nil {
			t.Fatalf("Invalid JSONL line: %v", err)
		}
		saved = append(saved, msg)
	}

	// The compressed messages are conversation messages (not system) before partition
	// Verify roles match what we'd expect
	if len(saved) == 0 {
		t.Fatal("Saved messages should not be empty")
	}

	// Verify saved messages have correct roles and content is intact
	for _, msg := range saved {
		if msg.Role == protocol.RoleSystem {
			t.Error("System messages should not be in transcript (they're separated)")
		}
		for _, part := range msg.Content {
			if part.Type == protocol.ContentTypeText && part.Text == "" {
				t.Error("Text content should not be empty")
			}
			// If tool call/result are in the compressed partition, verify fidelity
			if part.Type == protocol.ContentTypeToolCall && part.ToolCall != nil {
				if part.ToolCall.Name != "read_file" {
					t.Errorf("Tool call name should be 'read_file', got %s", part.ToolCall.Name)
				}
			}
			if part.Type == protocol.ContentTypeToolResult && part.ToolResult != nil {
				if part.ToolResult.ToolCallID != "call_1" {
					t.Errorf("Tool result ID should be 'call_1', got %s", part.ToolResult.ToolCallID)
				}
			}
		}
	}

	// Verify at least user messages are in the transcript
	hasUser := false
	for _, msg := range saved {
		if msg.Role == protocol.RoleUser {
			hasUser = true
			break
		}
	}
	if !hasUser {
		t.Error("Transcript should contain at least user messages")
	}
}

func TestCompressor_TranscriptDir_CreatesMissingDirs(t *testing.T) {
	base := t.TempDir()
	deepDir := filepath.Join(base, "a", "b", "c")

	c := NewCompressor(CompressorConfig{
		ContextWindowSize: 100,
		TriggerRatio:      0.1,
		PreserveRatio:     0.3,
		TranscriptDir:     deepDir,
	})

	msgs := buildCompressibleMessages()
	ctx := context.Background()

	_, result, err := c.Compress(ctx, msgs)
	if err != nil {
		t.Fatalf("Compress failed: %v", err)
	}
	if !result.Compressed {
		t.Fatal("Should have compressed")
	}
	if result.TranscriptPath == "" {
		t.Fatal("TranscriptPath should be non-empty")
	}

	// Verify the deep directory was created
	info, err := os.Stat(deepDir)
	if err != nil {
		t.Fatalf("Deep directory should exist: %v", err)
	}
	if !info.IsDir() {
		t.Error("Should be a directory")
	}

	// File should be readable
	if _, err := os.ReadFile(result.TranscriptPath); err != nil {
		t.Fatalf("Transcript file should be readable: %v", err)
	}
}

func TestCompressor_SetTranscriptDir(t *testing.T) {
	// Create compressor without TranscriptDir
	c := NewCompressor(CompressorConfig{
		ContextWindowSize: 100,
		TriggerRatio:      0.1,
		PreserveRatio:     0.3,
	})

	// Set it via setter
	dir := t.TempDir()
	c.SetTranscriptDir(dir)

	msgs := buildCompressibleMessages()
	ctx := context.Background()

	_, result, err := c.Compress(ctx, msgs)
	if err != nil {
		t.Fatalf("Compress failed: %v", err)
	}
	if !result.Compressed {
		t.Fatal("Should have compressed")
	}
	if result.TranscriptPath == "" {
		t.Fatal("TranscriptPath should be non-empty after SetTranscriptDir")
	}
	if _, err := os.Stat(result.TranscriptPath); err != nil {
		t.Fatalf("Transcript file should exist: %v", err)
	}
}

func TestCompressor_CountTokens_IncludesReasoning(t *testing.T) {
	c := NewCompressor(DefaultCompressorConfig())

	reasoningText := strings.Repeat("thinking step ", 50)
	msgsWithReasoning := []protocol.Message{
		{
			Role: protocol.RoleAssistant,
			Content: []protocol.ContentPart{
				{Type: protocol.ContentTypeReasoning, Text: reasoningText},
				{Type: protocol.ContentTypeText, Text: "The answer is 42."},
			},
		},
	}
	msgsTextOnly := []protocol.Message{
		{
			Role: protocol.RoleAssistant,
			Content: []protocol.ContentPart{
				{Type: protocol.ContentTypeText, Text: "The answer is 42."},
			},
		},
	}

	tokensWithReasoning := c.CountTokens(msgsWithReasoning)
	tokensTextOnly := c.CountTokens(msgsTextOnly)

	if tokensWithReasoning <= tokensTextOnly {
		t.Errorf("Reasoning tokens should be counted: with=%d, without=%d",
			tokensWithReasoning, tokensTextOnly)
	}
}

func TestCompressor_AccurateTokenCounting(t *testing.T) {
	// Create compressor with default (accurate) tokenizer
	c := NewCompressor(DefaultCompressorConfig())

	// Known token counts (approximate)
	tests := []struct {
		text      string
		minTokens int
		maxTokens int
	}{
		{"Hello", 1, 2},
		{"Hello, world!", 3, 5},
		{"The quick brown fox jumps over the lazy dog.", 8, 12},
	}

	for _, tc := range tests {
		msg := []protocol.Message{{
			Role: protocol.RoleUser,
			Content: []protocol.ContentPart{
				{Type: protocol.ContentTypeText, Text: tc.text},
			},
		}}

		tokens := c.CountTokens(msg)
		// Account for message overhead (4 tokens)
		contentTokens := tokens - 4

		if contentTokens < tc.minTokens || contentTokens > tc.maxTokens {
			t.Errorf("CountTokens for %q = %d (content: %d), expected content between %d and %d",
				tc.text, tokens, contentTokens, tc.minTokens, tc.maxTokens)
		}
	}
}
