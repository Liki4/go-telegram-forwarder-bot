package forwarder_bot

import (
	"context"
	"strings"
	"testing"

	"go-telegram-forwarder-bot/internal/database"
	"go-telegram-forwarder-bot/internal/models"
	"go-telegram-forwarder-bot/internal/service/moderation"

	"github.com/PaulSonOfLars/gotgbot/v2"
	"github.com/PaulSonOfLars/gotgbot/v2/ext"
	"github.com/google/uuid"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestV2BothRoutesUseOneChallenge(t *testing.T) {
	f := newGuestHandlerFixture()
	cfg := f.s.config
	cfg.AntiSpam.Mode = "strict"
	cfg.AntiSpam.Turnstile.PublicURL = "https://example.org"
	cfg.AntiSpam.Turnstile.SiteKey = "site"
	cfg.AntiSpam.Turnstile.SecretKey = "secret"
	cfg.AdFilter.Enabled = true
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	sql, _ := db.DB()
	defer sql.Close()
	if err = database.Migrate(db); err != nil {
		t.Fatal(err)
	}
	if err = db.Create(&models.ForwarderBot{ID: f.s.botID}).Error; err != nil {
		t.Fatal(err)
	}
	engine, err := moderation.New(db, cfg, f.s.logger, f.forwarder, f.s.blacklistService.IsBlacklisted)
	if err != nil {
		t.Fatal(err)
	}
	engine.Bot = func(uuid.UUID) *gotgbot.Bot { return f.bot }
	f.s.SetModeration(engine)
	f.mappings = nil
	for i, reply := range []bool{false, true} {
		m := guestTestMessage(reply)
		m.MessageId += int64(i)
		if reply {
			m.ReplyToMessage.MessageId = 52
		}
		if !reply {
			m.Text = "https://t.me/somewhere"
			m.Entities = []gotgbot.MessageEntity{{Type: "url", Length: 22}}
		}
		if err := f.s.HandleMessage(context.Background(), f.bot, ext.NewContext(f.bot, &gotgbot.Update{Message: m}, nil)); err != nil {
			t.Fatal(err)
		}
	}
	calls := f.client.snapshot()
	if len(calls) != 1 || calls[0].method != "sendMessage" || !strings.Contains(calls[0].params["reply_markup"], "web_app") || len(f.forwarder.snapshot()) != 0 {
		t.Fatalf("calls=%v forwarded=%v", calls, f.forwarder.snapshot())
	}
	var state models.ModerationState
	if err = db.Take(&state).Error; err != nil || state.Version != 2 || state.Session == "" {
		t.Fatalf("pending updates=%d err=%v", state.Version, err)
	}
}
