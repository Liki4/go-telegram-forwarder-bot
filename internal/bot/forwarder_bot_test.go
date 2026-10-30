package bot

import (
	"context"
	"testing"

	"github.com/PaulSonOfLars/gotgbot/v2"
	"github.com/PaulSonOfLars/gotgbot/v2/ext"
	"go.uber.org/zap"
)

func TestForwarderUpdateWithoutSender(t *testing.T) {
	h := &forwarderUpdateHandler{
		logger: zap.NewNop(),
	}
	ctx := &ext.Context{
		Update: &gotgbot.Update{
			Message: &gotgbot.Message{},
		},
	}

	err := h.HandleUpdate(nil, ctx)
	if err != nil {
		t.Fatalf("HandleUpdate with nil From must return nil, got %v", err)
	}
}

func TestForwarderUpdateWithoutSenderStillNoServiceCall(t *testing.T) {
	// A message without From must never reach the service layer. The
	// service is nil here, so any attempt to use it would panic.
	h := &forwarderUpdateHandler{
		logger: zap.NewNop(),
	}
	ctx := &ext.Context{
		Update: &gotgbot.Update{
			Message: &gotgbot.Message{
				MessageId: 1,
				Chat:      gotgbot.Chat{Id: 42, Type: "private"},
				Text:      "plain text",
			},
		},
	}

	if err := h.HandleUpdate(nil, ctx); err != nil {
		t.Fatalf("expected nil error, got %v", err)
	}

	cmdCtx := &ext.Context{
		Update: &gotgbot.Update{
			Message: &gotgbot.Message{
				MessageId: 2,
				Chat:      gotgbot.Chat{Id: 42, Type: "private"},
				Text:      "/start",
			},
		},
	}
	if err := h.HandleUpdate(nil, cmdCtx); err != nil {
		t.Fatalf("expected nil error for command without From, got %v", err)
	}
}

func TestForwarderUpdateContextPropagated(t *testing.T) {
	// Sanity: HandleUpdate accepts a backgrounded context without panic
	// when the update carries no message at all.
	h := &forwarderUpdateHandler{
		logger: zap.NewNop(),
		ctx:    context.Background(),
	}
	ctx := &ext.Context{
		Update: &gotgbot.Update{UpdateId: 1},
	}
	if err := h.HandleUpdate(nil, ctx); err != nil {
		t.Fatalf("expected nil error for update without message, got %v", err)
	}
}
