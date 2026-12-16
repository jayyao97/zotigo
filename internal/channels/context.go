package channels

import (
	"context"
	"time"

	"github.com/jayyao97/zotigo/core/protocol"
)

// Only enrich a message after admission. A deleted quote, unavailable resource
// or permission failure must not prevent the user from sending the new input.
func (task *Task) addChannelContext(ctx context.Context, adapter Adapter) {
	if provider, ok := adapter.(interface{ HistoryGuidance() string }); ok {
		task.HistoryHint = provider.HistoryGuidance()
	}
	id := task.Origin.ExternalParentMessageID
	resolver, ok := adapter.(ReferencedMessageResolver)
	if !ok || id == "" {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	message, err := resolver.ResolveReferencedMessage(ctx, task.Origin.ExternalConversation, id)
	if err != nil || message.ProviderID != id {
		return
	}
	task.Quote = &protocol.ChannelQuote{MessageID: id, Text: message.Text, Sender: protocol.RequestIdentity{ID: message.Sender.ID, DisplayName: message.Sender.DisplayName}, Attachment: message.Attachment}
	if len(message.Images) == 0 {
		return
	}
	task.Quote.ImagesUnavailable = true
	images, ok := adapter.(InboundImageResolver)
	if !ok {
		return
	}
	resolved, err := images.ResolveInboundImages(ctx, message.Images)
	if err == nil && len(resolved) == len(message.Images) {
		task.QuoteImages = resolved
	}
}
