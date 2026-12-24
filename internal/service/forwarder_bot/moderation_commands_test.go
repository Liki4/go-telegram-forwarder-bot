package forwarder_bot

import (
	"context"
	"strings"
	"testing"

	"go-telegram-forwarder-bot/internal/models"
	"go-telegram-forwarder-bot/internal/service/moderation"

	"github.com/PaulSonOfLars/gotgbot/v2"
	"github.com/PaulSonOfLars/gotgbot/v2/ext"
	"github.com/google/uuid"
)

func TestModerationCommandDoesNotDiscloseToGuestOrGroup(t *testing.T) {
	for _, kind := range []string{"private", "group"} {
		f := newGuestHandlerFixture()
		f.s.SetModeration(&moderation.Engine{})
		f.s.botRepo = guestBotRepoStub{get: func(uuid.UUID) (*models.ForwarderBot, error) { return &models.ForwarderBot{ManagerID: uuid.New()}, nil }}
		m := guestTestMessage(false)
		m.Chat.Type = kind
		m.Text = "/review 123"
		if kind == "group" {
			f.s.config.ManagerBot.Superusers = []int64{42}
			m.Chat.Id = -1
		}
		if err := f.s.HandleCommand(context.Background(), f.bot, ext.NewContext(f.bot, &gotgbot.Update{Message: m}, nil)); err != nil {
			t.Fatal(err)
		}
		calls := f.client.snapshot()
		if len(calls) != 1 || !strings.Contains(calls[0].params["text"], "authorized") {
			t.Fatalf("unexpected reply: %v", calls)
		}
	}
}
