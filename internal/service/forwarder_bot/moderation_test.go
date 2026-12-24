package forwarder_bot

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"strings"
	"testing"
	"time"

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

// Exercise the actual update dispatch before isSystemMessage. Simulate the
// Worker signing a receipt, never rely on the client-supplied button text.
func TestWorkerUpdateResumesReviewAndIsNeverForwarded(t *testing.T) {
	f := newGuestHandlerFixture()
	cfg := f.s.config
	cfg.AntiSpam.Mode = "strict"
	cfg.AntiSpam.Verification.URL = "https://verify.example.org"
	cfg.AntiSpam.Verification.Secret = strings.Repeat("42", 32)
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
	e, err := moderation.New(db, cfg, f.s.logger, f.forwarder, f.s.blacklistService.IsBlacklisted)
	if err != nil {
		t.Fatal(err)
	}
	e.Bot = func(uuid.UUID) *gotgbot.Bot { return f.bot }
	f.s.SetModeration(e)
	handle := func(m *gotgbot.Message) {
		t.Helper()
		if err := f.s.HandleMessage(context.Background(), f.bot, ext.NewContext(f.bot, &gotgbot.Update{Message: m}, nil)); err != nil {
			t.Fatal(err)
		}
	}
	handle(guestTestMessage(false))
	var s models.ModerationState
	if err := db.Take(&s).Error; err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	body := fmt.Sprintf("r1.%s.%d.%d", s.Session, now, now+120)
	derive := hmac.New(sha256.New, []byte(strings.Repeat("B", 32)))
	derive.Write([]byte("tg-verify/v1/receipt"))
	sign := hmac.New(sha256.New, derive.Sum(nil))
	sign.Write([]byte(body))
	m := guestTestMessage(false)
	m.MessageId++
	m.Text = ""
	m.WebAppData = &gotgbot.WebAppData{Data: body + "." + base64.RawURLEncoding.EncodeToString(sign.Sum(nil))}
	handle(m)
	handle(m)
	var after models.ModerationState
	if err := db.Take(&after).Error; err != nil {
		t.Fatal(err)
	}
	if after.Session != "" || after.Due == 0 || after.Version != s.Version+1 || len(f.client.snapshot()) != 2 || len(f.forwarder.snapshot()) != 0 {
		t.Fatal("service message was ignored, replayed or forwarded")
	}
}
