package bot

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"go-telegram-forwarder-bot/internal/service/forwarder_bot"
	"go-telegram-forwarder-bot/internal/service/moderation"

	"github.com/PaulSonOfLars/gotgbot/v2"
	"github.com/PaulSonOfLars/gotgbot/v2/ext"
	"go.uber.org/zap"
)

// Exercise the real SDK's startup sequence without contacting Telegram.
type pollingClient struct {
	gotgbot.BotClient
	cancel context.CancelFunc
	calls  []string
}

func (c *pollingClient) RequestWithContext(_ context.Context, _ string, method string, params map[string]string, _ map[string]gotgbot.FileReader, _ *gotgbot.RequestOpts) (json.RawMessage, error) {
	if method == "deleteWebhook" {
		c.calls = append(c.calls, method+":"+params["drop_pending_updates"])
		return json.RawMessage("true"), nil
	}
	c.calls = append(c.calls, method)
	c.cancel()
	return nil, context.Canceled
}

func TestForwarderClearsWebhookBeforePolling(t *testing.T) {
	for _, tc := range []struct {
		name      string
		engine    *moderation.Engine
		firstCall string
	}{
		{"v2 keeps pending updates", &moderation.Engine{}, "deleteWebhook:false"},
		{"legacy drops pending updates", nil, "deleteWebhook:true"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			client := &pollingClient{cancel: cancel}
			svc := &forwarder_bot.Service{}
			svc.SetModeration(tc.engine)
			fb := &ForwarderBot{
				bot:     &gotgbot.Bot{Token: "test", BotClient: client},
				updater: ext.NewUpdater(ext.NewDispatcher(nil), nil),
				service: svc, logger: zap.NewNop(), stop: make(chan struct{}),
			}
			err := fb.Start(ctx)
			fb.Stop()
			if !errors.Is(err, context.Canceled) || len(client.calls) != 2 || client.calls[0] != tc.firstCall || client.calls[1] != "getUpdates" {
				t.Fatalf("want %s then getUpdates, got %v (start: %v)", tc.firstCall, client.calls, err)
			}
		})
	}
}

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
