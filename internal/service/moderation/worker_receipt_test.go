package moderation

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"go-telegram-forwarder-bot/internal/config"
	"go-telegram-forwarder-bot/internal/service/verification"

	"github.com/PaulSonOfLars/gotgbot/v2"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

type wireFixture struct {
	Secret, Session, Request, Receipt string
	Now                               int64
}

func workerFixture(t *testing.T) (*fixture, wireFixture) {
	t.Helper()
	f := newFixture(t, "strict")
	var v wireFixture
	raw, err := os.ReadFile("../verification/testdata/worker.json")
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	f.now = time.Unix(v.Now, 0)
	f.cfg.AntiSpam.Turnstile = config.TurnstileConfig{}
	f.cfg.AntiSpam.Verification = config.VerificationConfig{URL: "https://verify.example.org", Secret: v.Secret}
	f.Engine, err = New(f.db, f.cfg, zap.NewNop(), f, f.blacklisted)
	if err != nil {
		t.Fatal(err)
	}
	f.bind()
	return f, v
}

func TestWorkerButtonUsesExistingExpiry(t *testing.T) {
	f, v := workerFixture(t)
	f.send(t, msg(1, "hello"), "")
	s := f.state(t)
	f.now = f.now.Add(70 * time.Second)
	f.send(t, msg(2, "another"), "")
	if len(f.calls) != 2 {
		t.Fatalf("prompts=%v", f.calls)
	}
	p, _ := verification.NewProtocol(v.Secret)
	for _, call := range f.calls {
		var kb gotgbot.ReplyKeyboardMarkup
		if err := json.Unmarshal([]byte(strings.TrimPrefix(call, "sendMessage:")), &kb); err != nil || len(kb.Keyboard) != 1 || len(kb.Keyboard[0]) != 1 || kb.Keyboard[0][0].WebApp == nil {
			t.Fatal("not a WebApp reply keyboard")
		}
		if got := kb.Keyboard[0][0].WebApp.Url; got != "https://verify.example.org/#request="+p.Request(s.Session, time.UnixMilli(s.Expires)) {
			t.Fatalf("bad request url: %s", got)
		}
	}
	if err := f.Consume(s.Session); err == nil {
		t.Fatal("unauthenticated consumption in worker mode")
	}
	if token, _, err := f.Lookup(s.Session); token != "" || err == nil {
		t.Fatal("built-in lookup in worker mode")
	}
}

func TestWorkerReceiptBoundToPrivateGuestAndBot(t *testing.T) {
	f, v := workerFixture(t)
	f.send(t, msg(7, "original"), "")
	s := f.state(t)
	if err := f.db.Model(&s).Update("session", v.Session).Error; err != nil {
		t.Fatal(err)
	}
	submit := func(id uuid.UUID, m *gotgbot.Message) {
		t.Helper()
		if err := f.HandleReceipt(context.Background(), id, m); err != nil {
			t.Fatal(err)
		}
	}
	for _, bad := range []string{"group", "other-user", "sender-chat", "other-bot", "forged", "request", "banned", "expired", "edited", "bot"} {
		m := msg(8, "")
		m.WebAppData = &gotgbot.WebAppData{Data: v.Receipt}
		id := f.id
		switch bad {
		case "group":
			m.Chat.Type = "group"
		case "other-user":
			m.From.Id = 51
			m.Chat.Id = 51
		case "sender-chat":
			m.SenderChat = &gotgbot.Chat{Id: 45}
		case "other-bot":
			id = uuid.New()
		case "forged":
			m.WebAppData.Data = `{"verified":true}`
		case "request":
			m.WebAppData.Data = v.Request
		case "banned":
			f.blocked = true
		case "expired":
			f.now = f.now.Add(121 * time.Second)
		case "edited":
			m.EditDate = 1
		case "bot":
			m.From.IsBot = true
		}
		submit(id, m)
		f.blocked = false
		f.now = time.Unix(v.Now, 0)
		if got := f.state(t); got.Session != v.Session || got.VerifiedUntil != 0 || len(f.calls) != 1 {
			t.Fatalf("accepted %s", bad)
		}
	}
	m := msg(10, "")
	m.WebAppData = &gotgbot.WebAppData{Data: v.Receipt, ButtonText: "untrusted"}
	submit(f.id, m)
	submit(f.id, m)
	if got := f.state(t); got.Session != "" || got.VerifiedUntil <= f.now.UnixMilli() || len(f.sent) != 0 || len(f.calls) != 2 || !strings.Contains(f.calls[1], `"remove_keyboard":true`) {
		t.Fatalf("unexpected verification state or notifications: %v", f.calls)
	}
	// A /start after a lost success notification must clear stale reply keyboards.
	if err := f.Start(context.Background(), f.id, msg(11, "/start")); err != nil {
		t.Fatal(err)
	}
	if len(f.calls) != 3 || !strings.Contains(f.calls[2], `"remove_keyboard":true`) {
		t.Fatal("stale keyboard retained")
	}
	f.flush(t)
	if len(f.sent) != 1 || f.sent[0] != 7 {
		t.Fatalf("wrong delivery after approval: %v", f.sent)
	}
}
