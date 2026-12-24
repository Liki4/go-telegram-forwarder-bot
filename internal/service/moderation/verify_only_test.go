package moderation

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"go-telegram-forwarder-bot/internal/models"
	"go-telegram-forwarder-bot/internal/service/adfilter"

	"github.com/PaulSonOfLars/gotgbot/v2"
)

func processImmediately(t *testing.T, f *fixture) {
	t.Helper()
	s := f.state(t)
	if s.Due == 0 || s.Due > f.now.UnixMilli() {
		t.Fatalf("expected immediate dispatch, due=%d now=%d", s.Due, f.now.UnixMilli())
	}
	if err := f.process(context.Background(), s); err != nil {
		t.Fatal(err)
	}
}

func TestVerifyOnlyNoContentChecksOrHistory(t *testing.T) {
	f := newFixture(t, "strict")
	f.enableAI(t)
	f.cfg.AdFilter.Enabled = true
	opts := `{"verification":"off","ai":"on","profile":"on","privacy":"anonymous","restrictions":{"links":true,"contacts":true,"stickers":true}}`
	if err := f.db.Model(&models.ForwarderBot{}).Where("id = ?", f.id).Updates(map[string]any{"anti_spam_mode": "verify_only", "anti_spam_options": opts}).Error; err != nil {
		t.Fatal(err)
	}
	f.llm = classifier(func(context.Context, []byte) (adfilter.SessionVerdict, error) {
		t.Fatal("model called")
		return adfilter.SessionVerdict{}, nil
	})
	f.decision = f.llm
	// Even a missing fingerprint store must not interfere with verification-only delivery.
	if err := f.db.Migrator().DropTable(&models.SpamFingerprint{}); err != nil {
		t.Fatal(err)
	}
	m := msg(1, "低价出售频道 https://t.me/long_promo_username")
	m.Entities = []gotgbot.MessageEntity{{Type: "url"}}
	m.From.FirstName = "博彩开户返佣"
	f.send(t, m, "link")
	contact := msg(2, "")
	contact.Contact = &gotgbot.Contact{PhoneNumber: "123456789", FirstName: "promo"}
	f.send(t, contact, "")
	s := f.state(t)
	if s.Session == "" || s.Due != 0 || len(f.calls) != 1 || !strings.Contains(f.calls[0], "inline_keyboard") || len(f.sent) > 0 {
		t.Fatal("missing or bypassed verification")
	}
	if err := f.Consume(s.Session); err != nil {
		t.Fatal(err)
	}
	processImmediately(t, f)
	sticker := msg(3, "")
	sticker.Sticker = &gotgbot.Sticker{FileId: "hello"}
	f.send(t, sticker, "")
	processImmediately(t, f)
	if !slices.Equal(f.sent, []int64{1, 2, 3}) || len(f.calls) != 1 {
		t.Fatalf("deliveries=%v, unexpected profile lookup or notice: %v", f.sent, f.calls)
	}
	if s := f.state(t); s.Held || s.Payload != "" || s.Due != 0 || s.VerifiedUntil <= f.now.UnixMilli() {
		t.Fatal("kept content after delivery or lost validation")
	}
	if stats := f.Status(f.id); !strings.Contains(stats, "verified: 1") || !strings.Contains(stats, "Challenges: 1") {
		t.Fatal("verification statistics missing")
	}
	f.blocked = true
	f.send(t, msg(4, "blocked"), "")
	f.flush(t)
	if len(f.sent) != 3 || f.state(t).Due != 0 {
		t.Fatal("blacklist bypass")
	}
}

func TestVerifyOnlyWorkerReceiptReleasesImmediately(t *testing.T) {
	f, v := workerFixture(t)
	f.cfg.AntiSpam.Mode = "verify_only"
	f.send(t, msg(7, "出售频道 https://t.me/abc"), "link")
	s := f.state(t)
	if err := f.db.Model(&s).Update("session", v.Session).Error; err != nil {
		t.Fatal(err)
	}
	m := msg(8, "")
	m.WebAppData = &gotgbot.WebAppData{Data: v.Receipt}
	if err := f.HandleReceipt(context.Background(), f.id, m); err != nil {
		t.Fatal(err)
	}
	processImmediately(t, f)
	if len(f.calls) != 2 || !strings.Contains(f.calls[1], "remove_keyboard") || !slices.Equal(f.sent, []int64{7}) {
		t.Fatalf("worker: calls=%v sent=%v", f.calls, f.sent)
	}
	if _, err := f.Manage(f.id, 1, "reverify", 42, 0); err != nil {
		t.Fatal(err)
	}
	f.send(t, msg(9, "retry"), "")
	if f.state(t).Session == "" {
		t.Fatal("reverification skipped")
	}
}

func TestVerifyOnlySwitchRestoresRulesForPendingMessages(t *testing.T) {
	f := newFixture(t, "verify_only")
	f.cfg.AdFilter.Enabled = true
	m := msg(1, "https://example.org")
	m.Entities = []gotgbot.MessageEntity{{Type: "url"}}
	f.send(t, m, "")
	s := f.state(t)
	f.cfg.AntiSpam.Mode = "strict"
	if err := f.Consume(s.Session); err != nil {
		t.Fatal(err)
	}
	f.flush(t)
	if len(f.sent) != 0 {
		t.Fatal("strict failed to reapply legacy rule")
	}
}

func TestVerifyOnlyPreservesExistingHoldAndExpiry(t *testing.T) {
	f := newFixture(t, "basic")
	f.send(t, msg(1, "低价出售频道 https://t.me/testing"), "")
	f.flush(t)
	if !f.state(t).Held {
		t.Fatal("setup: expected hold")
	}
	f.cfg.AntiSpam.Mode = "verify_only"
	f.send(t, msg(2, "not a release"), "")
	f.flush(t)
	if !f.state(t).Held || len(f.sent) > 0 {
		t.Fatal("switch implicitly released a quarantined message")
	}
	f.now = f.now.Add(25 * time.Hour)
	f.send(t, msg(3, "new"), "")
	nonce := f.state(t).Session
	f.now = f.now.Add(11 * time.Minute)
	if nonce == "" || f.Consume(nonce) == nil || len(f.sent) > 0 {
		t.Fatal("bad expiry handling")
	}
}

// A change of configuration must not delete legacy evidence for other presets.
func TestVerifyOnlyBypassesPriorRuleWithoutChangingOtherPresets(t *testing.T) {
	for _, mode := range []string{"strict", "verify_only"} {
		f := newFixture(t, "strict")
		f.send(t, msg(1, "https://example.org"), "link")
		s := f.state(t)
		f.cfg.AdFilter.Enabled = false
		f.cfg.AntiSpam.Mode = mode
		if err := f.Consume(s.Session); err != nil {
			t.Fatal(err)
		}
		f.flush(t)
		if (len(f.sent) == 1) != (mode == "verify_only") {
			t.Fatalf("mode=%s deliveries=%v", mode, f.sent)
		}
	}
}
