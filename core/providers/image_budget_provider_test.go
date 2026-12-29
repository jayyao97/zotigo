package providers

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jayyao97/zotigo/core/protocol"
	"github.com/jayyao97/zotigo/core/tools"
)

// Simulate rejection at the local byte guard, before any output is delivered.
type imageRecorder struct {
	calls  [][]protocol.Message
	reject int
}

func (*imageRecorder) Name() string { return "image-recorder" }
func (p *imageRecorder) StreamChat(ctx context.Context, messages []protocol.Message, _ []tools.Tool, _ ...StreamChatOption) (<-chan protocol.Event, error) {
	p.calls = append(p.calls, messages)
	ch := make(chan protocol.Event, 1)
	if p.reject > 0 {
		p.reject--
		b := ctx.Value(requestBudgetKey{}).(*requestBudget)
		b.tooLarge.Store(true)
		b.wireBytes.Store(int64(b.limit + 1))
		ch <- protocol.NewErrorEvent(errors.New("413"))
	} else {
		ch <- protocol.NewFinishEvent(protocol.FinishReasonStop)
	}
	close(ch)
	return ch, nil
}

func runImages(t *testing.T, ctx context.Context, p Provider, messages []protocol.Message) {
	t.Helper()
	stream, err := p.StreamChat(ctx, messages, nil)
	if err != nil {
		t.Fatal(err)
	}
	for event := range stream {
		if event.Error != nil {
			t.Fatal(event.Error)
		}
	}
}

func TestImageRetryNeverRestoresOmittedHistory(t *testing.T) {
	media := &protocol.MediaPart{Data: testPNG(t, 480, 460, true), MediaType: "image/png"}
	image := protocol.ContentPart{Type: protocol.ContentTypeImage, Image: media}
	old := protocol.NewUserMessage("history")
	old.Content = append(old.Content, image, image, image)
	current := protocol.NewUserMessage("new input")
	current.Content = append(current.Content, image)
	native := &imageRecorder{reject: 1}
	p := &imageBudgetProvider{Provider: native, limit: 2 << 20}
	messages := []protocol.Message{old, current}
	turn := WithImageTurn(context.Background(), new(ImageTurn), 0)
	runImages(t, turn, p, messages)
	if len(native.calls) != 2 {
		t.Fatalf("got %d attempts", len(native.calls))
	}
	for attempt, call := range native.calls {
		for _, part := range call[0].Content[1:] {
			if part.Text != omittedImage {
				t.Fatalf("attempt %d reintroduced history", attempt)
			}
		}
		if call[1].Content[1].Image == nil {
			t.Fatal("current image lost")
		}
	}
	if bytes.Equal(native.calls[0][1].Content[1].Image.Data, native.calls[1][1].Content[1].Image.Data) {
		t.Fatal("retry did not reduce image")
	}
	// Both the quality and the omission boundary survive subsequent calls.
	runImages(t, turn, p, append(messages, protocol.NewAssistantMessage("continue")))
	next := native.calls[2]
	if !bytes.Equal(next[1].Content[1].Image.Data, native.calls[1][1].Content[1].Image.Data) || next[0].Content[3].Text != omittedImage {
		t.Fatal("successful image plan lost on the next generation")
	}
	// A separate turn on the same provider must start at full quality.
	runImages(t, WithImageTurn(context.Background(), new(ImageTurn), 0), p, messages)
	if !bytes.Equal(native.calls[3][1].Content[1].Image.Data, media.Data) {
		t.Fatal("reduced quality leaked across turns")
	}
}

func TestImageTurnBatchesHistoricalEviction(t *testing.T) {
	media := &protocol.MediaPart{Data: testPNG(t, 64, 64, true), MediaType: "image/png"}
	frame := func() protocol.Message {
		return protocol.NewToolMessage([]protocol.ToolResult{{ToolName: "view_image", Type: protocol.ToolResultTypeContent,
			Content: []protocol.ToolResultContentPart{{Type: protocol.ContentTypeImage, Image: media}}}})
	}
	messages := []protocol.Message{protocol.NewUserMessage("old")}
	for range 40 {
		messages = append(messages, frame())
	}
	messages = append(messages, protocol.NewUserMessage("new"))
	native := new(imageRecorder)
	p := &imageBudgetProvider{Provider: native, limit: 2 * 32 * imageWireBytes(media)}
	ctx := WithImageTurn(context.Background(), new(ImageTurn), 0)
	last, changes := 0, 0
	for i := range 37 {
		runImages(t, ctx, p, messages)
		call := native.calls[i]
		omitted := 0
		for j, msg := range call[1:41] {
			part := msg.Content[0].ToolResult.Content[0]
			if part.Text == omittedImage {
				if j != omitted {
					t.Fatal("gap in historical image suffix")
				}
				omitted++
			}
		}
		for _, msg := range call[42:] {
			if msg.Content[0].ToolResult.Content[0].Image == nil {
				t.Fatal("current frame lost")
			}
		}
		if omitted < last {
			t.Fatal("older image restored")
		}
		if omitted != last {
			changes++
		}
		last = omitted
		messages = append(messages, frame())
	}
	t.Logf("37 requests, historical omission boundary changed %d times including first request", changes)
	if changes != 4 || last != 40 {
		t.Fatalf("unexpected eviction pattern: changes=%d, omitted=%d", changes, last)
	}
}

func TestImageTurnFailedRetryDoesNotChangeQuality(t *testing.T) {
	media := &protocol.MediaPart{Data: testPNG(t, 480, 460, true), MediaType: "image/png"}
	msg := protocol.NewUserMessage("new")
	msg.Content = append(msg.Content, protocol.ContentPart{Type: protocol.ContentTypeImage, Image: media})
	native := &imageRecorder{reject: 3}
	p := &imageBudgetProvider{Provider: native, limit: 2 << 20}
	ctx := WithImageTurn(context.Background(), new(ImageTurn), 0)
	stream, err := p.StreamChat(ctx, []protocol.Message{msg}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for event := range stream {
		err = event.Error
	}
	if !errors.Is(err, ErrRequestTooLarge) {
		t.Fatalf("got %v", err)
	}
	runImages(t, ctx, p, []protocol.Message{msg})
	if !bytes.Equal(native.calls[3][0].Content[1].Image.Data, media.Data) {
		t.Fatal("failed reduction was persisted")
	}
}

type budgetTestProvider struct {
	calls          int
	partial        bool
	finishOnCancel bool
	started        chan struct{}
}

func (*budgetTestProvider) Name() string { return "budget-test" }
func (p *budgetTestProvider) StreamChat(ctx context.Context, _ []protocol.Message, _ []tools.Tool, _ ...StreamChatOption) (<-chan protocol.Event, error) {
	p.calls++
	if p.started != nil {
		close(p.started)
	}
	ch := make(chan protocol.Event)
	go func() {
		defer close(ch)
		if !p.partial {
			<-ctx.Done()
			if p.finishOnCancel {
				ch <- protocol.NewFinishEvent(protocol.FinishReasonStop)
			}
			return
		}
		ch <- protocol.NewTextDeltaEvent("already delivered")
		budget := ctx.Value(requestBudgetKey{}).(*requestBudget)
		budget.tooLarge.Store(true)
		budget.wireBytes.Store(1000)
		ch <- protocol.NewErrorEvent(errors.New("413"))
	}()
	return ch, nil
}

func TestImageBudgetPreservesFinishAfterCancellation(t *testing.T) {
	native := &budgetTestProvider{started: make(chan struct{}), finishOnCancel: true}
	p := &imageBudgetProvider{Provider: native, limit: defaultRequestBytes}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stream, err := p.StreamChat(ctx, []protocol.Message{protocol.NewUserMessage("test")}, nil)
	if err != nil {
		t.Fatal(err)
	}
	<-native.started
	cancel()
	var events []protocol.Event
	for event := range stream {
		events = append(events, event)
	}
	if len(events) != 1 || events[0].Type != protocol.EventTypeFinish {
		t.Fatalf("terminal event lost: %v", events)
	}
}

func TestImageBudgetNeverRetriesPartialOutput(t *testing.T) {
	native := &budgetTestProvider{partial: true}
	p := &imageBudgetProvider{Provider: native, limit: defaultRequestBytes}
	stream, err := p.StreamChat(context.Background(), []protocol.Message{protocol.NewUserMessage("test")}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var events []protocol.Event
	for event := range stream {
		events = append(events, event)
	}
	if native.calls != 1 || len(events) != 2 || !errors.Is(events[1].Error, ErrRequestTooLarge) {
		t.Fatalf("partial stream replayed: calls=%d events=%v", native.calls, events)
	}
}

func TestImageBudgetCancellationClosesStream(t *testing.T) {
	native := &budgetTestProvider{}
	p := &imageBudgetProvider{Provider: native, limit: defaultRequestBytes}
	ctx, cancel := context.WithCancel(context.Background())
	stream, err := p.StreamChat(ctx, []protocol.Message{protocol.NewUserMessage("test")}, nil)
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	select {
	case _, ok := <-stream:
		if ok {
			t.Fatal("unexpected event")
		}
	case <-time.After(time.Second):
		t.Fatal("cancel did not close stream")
	}
}

func TestImageTurnProtectsImagesAcrossSteeringAndRecovery(t *testing.T) {
	media := &protocol.MediaPart{Data: testPNG(t, 64, 64, true), MediaType: "image/png"}
	user := protocol.NewUserMessage("inspect")
	for range 10 {
		user.Content = append(user.Content, protocol.ContentPart{Type: protocol.ContentTypeImage, Image: media})
	}
	messages := []protocol.Message{user}
	native := new(imageRecorder)
	p := &imageBudgetProvider{Provider: native, limit: 2 * 9 * imageWireBytes(media)}
	ctx := WithImageTurn(context.Background(), new(ImageTurn), 0)
	for i := range 3 {
		runImages(t, ctx, p, messages)
		for _, part := range native.calls[i][0].Content[1:] {
			if part.Image == nil {
				t.Fatal("same-turn continuation evicted an input image")
			}
		}
		messages = append(messages, protocol.NewUserMessage("continue"))
	}
	runImages(t, WithImageTurn(context.Background(), new(ImageTurn), 0), p, messages)
	if native.calls[3][0].Content[1].Image != nil {
		t.Fatal("new turn incorrectly protected old images")
	}
}

func TestImageTurnSteeringBeforeFirstRequest(t *testing.T) {
	media := &protocol.MediaPart{Data: testPNG(t, 64, 64, true), MediaType: "image/png"}
	user := protocol.NewUserMessage("inspect")
	user.Content = append(user.Content, protocol.ContentPart{Type: protocol.ContentTypeImage, Image: media})
	ctx := WithImageTurn(context.Background(), NewImageTurn(2), 1)
	native := new(imageRecorder)
	p := &imageBudgetProvider{Provider: native, limit: 2 * imageWireBytes(media)}
	messages := []protocol.Message{protocol.NewSystemMessage("prompt"), protocol.NewSystemMessage("stored"), user, user, protocol.NewUserMessage("continue")}
	runImages(t, ctx, p, messages)
	if native.calls[0][2].Content[1].Image != nil || native.calls[0][3].Content[1].Image == nil {
		t.Fatal("steering moved the image boundary")
	}
}
