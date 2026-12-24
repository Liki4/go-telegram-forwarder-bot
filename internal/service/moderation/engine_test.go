package moderation

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"go-telegram-forwarder-bot/internal/config"
	"go-telegram-forwarder-bot/internal/database"
	"go-telegram-forwarder-bot/internal/models"
	"go-telegram-forwarder-bot/internal/service/message"

	"github.com/PaulSonOfLars/gotgbot/v2"
	"github.com/google/uuid"
	"go.uber.org/zap"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

type fixture struct {
	*Engine
	id      uuid.UUID
	blocked bool
	calls   []string
	sent    []int64
	targets []int64
	now     time.Time
}

func (f *fixture) RequestWithContext(_ context.Context, _ string, method string, params map[string]string, _ map[string]gotgbot.FileReader, _ *gotgbot.RequestOpts) (json.RawMessage, error) {
	f.calls = append(f.calls, method+":"+params["reply_markup"])
	if method == "getChat" {
		return json.RawMessage(`{"id":42,"type":"private","bio":"developer"}`), nil
	}
	return json.RawMessage(`{"message_id":100}`), nil
}

func (*fixture) GetAPIURL(*gotgbot.RequestOpts) string               { return "" }
func (*fixture) FileURL(string, string, *gotgbot.RequestOpts) string { return "" }
func (f *fixture) ForwardToRecipients(_ context.Context, _ *gotgbot.Bot, _ uuid.UUID, _ int64, m *gotgbot.Message) (*message.ForwardResult, error) {
	f.sent = append(f.sent, m.MessageId)
	return &message.ForwardResult{SuccessCount: 1}, nil
}

func (f *fixture) ForwardGuestReplyToRecipient(_ context.Context, _ *gotgbot.Bot, _ uuid.UUID, _ int64, id, reply, target int64) error {
	if reply != 17 {
		return errors.New("wrong reply")
	}
	f.sent = append(f.sent, id)
	f.targets = append(f.targets, target)
	return nil
}

func newFixture(t *testing.T, mode string) *fixture {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, _ := db.DB()
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { sqlDB.Close() })
	if err := database.Migrate(db); err != nil {
		t.Fatal(err)
	}
	f := &fixture{id: uuid.New(), now: time.Now().UTC()}
	cfg := &config.Config{EncryptionKey: base64.StdEncoding.EncodeToString(make([]byte, 32))}
	cfg.AntiSpam.Mode = mode
	cfg.AntiSpam.Turnstile.PublicURL = "https://verify.example.com"
	cfg.AntiSpam.Turnstile.SiteKey = "site"
	cfg.AntiSpam.Turnstile.SecretKey = "secret"
	if err := db.Create(&models.ForwarderBot{ID: f.id}).Error; err != nil {
		t.Fatal(err)
	}
	f.Engine, err = New(db, cfg, zap.NewNop(), f, func(uuid.UUID, int64) (bool, error) { return f.blocked, nil })
	if err != nil {
		t.Fatal(err)
	}
	f.bind()
	return f
}

func (f *fixture) bind() {
	f.clock = func() time.Time { return f.now }
	f.Bot = func(id uuid.UUID) *gotgbot.Bot {
		if id != f.id {
			return nil
		}
		return &gotgbot.Bot{Token: "token", BotClient: f}
	}
}

func msg(id int64, text string) *gotgbot.Message {
	return &gotgbot.Message{From: &gotgbot.User{Id: 42, FirstName: "Guest"}, Chat: gotgbot.Chat{Id: 42, Type: "private"}, MessageId: id, Text: text}
}

func (f *fixture) state(t *testing.T) models.ModerationState {
	t.Helper()
	var s models.ModerationState
	if err := f.db.Where("bot_id = ? AND user_id = ?", f.id, 42).Take(&s).Error; err != nil {
		t.Fatal(err)
	}
	return s
}

func (f *fixture) send(t *testing.T, m *gotgbot.Message, rule string, targets ...int64) {
	t.Helper()
	if rule == "link" {
		f.cfg.AdFilter.Enabled = true
		m.Entities = []gotgbot.MessageEntity{{Type: "url"}}
	}
	if err := f.Receive(context.Background(), f.id, m, targets, false); err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) flush(t *testing.T) {
	t.Helper()
	f.now = f.now.Add(8 * time.Second)
	if err := f.process(context.Background(), f.state(t)); err != nil {
		t.Fatal(err)
	}
}

func TestVerificationSurvivesRestartWithoutPrematureDelivery(t *testing.T) {
	f := newFixture(t, "strict")
	f.send(t, msg(10, "private-hello"), "")
	m := msg(11, "second")
	m.ReplyToMessage = msg(17, "old")
	for _, target := range []int64{88, 99} {
		if err := f.db.Create(&models.Recipient{BotID: f.id, ChatID: target, RecipientType: models.RecipientTypeUser}).Error; err != nil {
			t.Fatal(err)
		}
	}
	f.send(t, m, "", 88, 99)
	f.flush(t)
	s := f.state(t)
	if len(f.sent) > 0 || len(f.calls) != 1 || !strings.Contains(f.calls[0], "web_app") || s.Session == "" || strings.Contains(s.Payload, "private-hello") {
		t.Fatalf("not gated: calls=%v delivered=%v", f.calls, f.sent)
	}
	e, err := New(f.db, f.cfg, zap.NewNop(), f, f.blacklisted)
	if err != nil {
		t.Fatal(err)
	}
	f.Engine = e
	f.bind()
	token, uid, err := e.Lookup(s.Session)
	if err != nil || uid != 42 || token != "token" {
		t.Fatalf("lookup user=%d err=%v", uid, err)
	}
	var wg sync.WaitGroup
	results := make(chan error, 2)
	for range 2 {
		wg.Add(1)
		go func() { defer wg.Done(); results <- e.Consume(s.Session) }()
	}
	wg.Wait()
	first, second := <-results, <-results
	if (first == nil) == (second == nil) {
		t.Fatal("must consume once")
	}
	f.flush(t)
	if len(f.sent) != 3 || f.sent[0] != 10 || len(f.targets) != 2 || f.targets[1] != 99 {
		t.Fatalf("sent %v target %v", f.sent, f.targets)
	}
	f.flush(t)
	if len(f.sent) != 3 {
		t.Fatal("delivered twice")
	}
}

func TestMixedBatchKeepsDeniedEvidence(t *testing.T) {
	f := newFixture(t, "strict")
	f.send(t, msg(1, "你好"), "")
	f.send(t, msg(2, "https://t.me/example"), "link")
	m := msg(3, "")
	m.Contact = &gotgbot.Contact{PhoneNumber: "123456789", FirstName: "ads"}
	f.send(t, m, "")
	s := msg(4, "")
	s.Sticker = &gotgbot.Sticker{FileUniqueId: "sticker"}
	f.send(t, s, "")
	if err := f.Consume(f.state(t).Session); err != nil {
		t.Fatal(err)
	}
	f.flush(t)
	if len(f.sent) != 0 {
		t.Fatalf("partial delivery: %v", f.sent)
	}
}

func TestExpiryAndNewBan(t *testing.T) {
	f := newFixture(t, "strict")
	f.send(t, msg(1, "one"), "")
	nonce := f.state(t).Session
	f.now = f.now.Add(11 * time.Minute)
	if f.Consume(nonce) == nil {
		t.Fatal("expired verified")
	}
	f.send(t, msg(2, "two"), "")
	if err := f.Consume(f.state(t).Session); err != nil {
		t.Fatal(err)
	}
	f.blocked = true
	f.flush(t)
	if len(f.sent) != 0 {
		t.Fatal("ban bypass")
	}
}

func TestEditReplacesQueuedContent(t *testing.T) {
	f := newFixture(t, "basic")
	f.send(t, msg(1, "one"), "")
	m := msg(1, "https://example.com")
	m.EditDate = 12
	f.cfg.AdFilter.Enabled = true
	m.Entities = []gotgbot.MessageEntity{{Type: "url"}}
	if err := f.Receive(context.Background(), f.id, m, nil, true); err != nil {
		t.Fatal(err)
	}
	f.flush(t)
	if len(f.sent) != 0 {
		t.Fatal("forwarded stale version")
	}
}
