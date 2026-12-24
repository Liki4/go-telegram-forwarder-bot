package moderation

import (
	"strings"
	"testing"

	"go-telegram-forwarder-bot/internal/config"
	"go-telegram-forwarder-bot/internal/models"
	"go-telegram-forwarder-bot/internal/repository"
	"go-telegram-forwarder-bot/internal/service/message"

	"go.uber.org/zap"
)

// Use the real delivery and mapping layer. Only the Telegram transport is local.
func TestPendingReplyResolvesOnlyAfterParentDelivery(t *testing.T) {
	for _, tc := range []struct {
		mode, options, method string
		broken                bool
	}{
		{"strict", "", "forwardMessage:", false},
		{"strict", `{"privacy":"protected"}`, "sendMessage:", false},
		{"strict", `{"privacy":"protected"}`, "sendMessage:", true},
		{"verify_only", `{"privacy":"anonymous"}`, "forwardMessage:", false},
	} {
		f := newFixture(t, tc.mode)
		if tc.options != "" {
			if err := f.db.Model(&models.ForwarderBot{}).Where("id = ?", f.id).Update("anti_spam_options", tc.options).Error; err != nil {
				t.Fatal(err)
			}
		}
		f.cfg.Retry.MaxAttempts = 2
		f.cfg.RateLimit = config.RateLimitConfig{TelegramAPI: 100, GuestMessage: 100}
		log := zap.NewNop()
		f.forwarder = message.NewForwarder(nil, repository.NewRecipientRepository(f.db), repository.NewGuestRepository(f.db), repository.NewMessageMappingRepository(f.db), message.NewRateLimiter(nil, f.cfg, log), message.NewRetryHandler(f.cfg, log), f.cfg, log)
		if err := f.db.Create(&models.Recipient{BotID: f.id, ChatID: 26, RecipientType: models.RecipientTypeUser}).Error; err != nil {
			t.Fatal(err)
		}
		if tc.broken {
			if err := f.db.Exec(`CREATE TRIGGER no_mapping BEFORE INSERT ON message_mappings BEGIN SELECT RAISE(ABORT, 'mapping unavailable'); END`).Error; err != nil {
				t.Fatal(err)
			}
		}
		f.send(t, msg(1, "how do I set up Docker?"), "")
		m := msg(2, "compose version two")
		m.ReplyToMessage = msg(1, "parent")
		f.send(t, m, "")
		if err := f.Consume(f.state(t).Session); err != nil {
			t.Fatal(err)
		}
		f.flush(t)
		f.flush(t)
		if tc.broken {
			if s := f.state(t); !s.Held || s.Reason != "unmapped_delivery" || len(f.calls) != 3 {
				t.Fatalf("unsafe retry: %s %v", s.Reason, f.calls)
			}
			continue
		}
		var mappings []models.MessageMapping
		if err := f.db.Order("guest_message_id").Find(&mappings).Error; err != nil || len(mappings) != 2 || mappings[0].GuestMessageID != 1 || mappings[1].GuestMessageID != 2 || mappings[1].RecipientChatID != 26 {
			t.Fatalf("missing mapping: %+v %v", mappings, err)
		}
		first := 2 // challenge, then profile lookup
		if tc.mode == "verify_only" {
			first = 1 // challenge only
		}
		if len(f.calls) != first+2 || !strings.HasPrefix(f.calls[first], tc.method) || !strings.HasPrefix(f.calls[first+1], tc.method) {
			t.Fatalf("%s options %q: expected %s for both parent and reply, got %v", tc.mode, tc.options, tc.method, f.calls)
		}
	}
}
