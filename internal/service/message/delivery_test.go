package message

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"

	"go-telegram-forwarder-bot/internal/config"
	"go-telegram-forwarder-bot/internal/models"
	"go-telegram-forwarder-bot/internal/repository"

	"github.com/PaulSonOfLars/gotgbot/v2"
	"github.com/google/uuid"
	"go.uber.org/zap"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type deliveryCall struct {
	method string
	params map[string]string
}

type deliveryAPI struct {
	gotgbot.BotClient
	mu     sync.Mutex
	calls  []deliveryCall
	errors []error
}

func (c *deliveryAPI) RequestWithContext(_ context.Context, _ string, method string, params map[string]string, _ map[string]gotgbot.FileReader, _ *gotgbot.RequestOpts) (json.RawMessage, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls = append(c.calls, deliveryCall{method, params})
	if len(c.errors) > 0 {
		err := c.errors[0]
		c.errors = c.errors[1:]
		return nil, err
	}
	return json.RawMessage(`{"message_id":713}`), nil
}

func deliverySetup(t *testing.T, recipients ...int64) (*Forwarder, *gotgbot.Bot, *deliveryAPI, uuid.UUID, *gorm.DB) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { sqlDB.Close() })
	if err := db.AutoMigrate(&models.Guest{}, &models.Recipient{}, &models.MessageMapping{}); err != nil {
		t.Fatal(err)
	}
	id := uuid.New()
	for _, recipient := range recipients {
		if err := db.Create(&models.Recipient{BotID: id, ChatID: recipient, RecipientType: models.RecipientTypeUser}).Error; err != nil {
			t.Fatal(err)
		}
	}
	cfg := &config.Config{Retry: config.RetryConfig{MaxAttempts: 2}, RateLimit: config.RateLimitConfig{TelegramAPI: 100, GuestMessage: 100}}
	log := zap.NewNop()
	f := NewForwarder(nil, repository.NewRecipientRepository(db), repository.NewGuestRepository(db), repository.NewMessageMappingRepository(db), NewRateLimiter(nil, cfg, log), NewRetryHandler(cfg, log), cfg, log)
	api := &deliveryAPI{}
	return f, &gotgbot.Bot{BotClient: api}, api, id, db
}

func TestProtectedDeliveryTextSnapshotAndReplay(t *testing.T) {
	f, bot, api, id, db := deliverySetup(t, 11, 22, 33)
	msg := &gotgbot.Message{Chat: gotgbot.Chat{Id: 42}, MessageId: 8, Text: "hello", Entities: []gotgbot.MessageEntity{{Type: "bold", Length: 5}}}
	ctx := WithDeduplication(WithProtectedDelivery(context.Background(), msg))
	msg.Text = "edited after moderation"
	msg.Entities[0].Type = "italic"
	// Inbound success is per target; outbound, different bot, source or message must not hide a delivery.
	for _, m := range []models.MessageMapping{
		{BotID: id, GuestChatID: 42, GuestMessageID: 8, RecipientChatID: 11, RecipientMessageID: 101, Direction: models.MessageDirectionInbound},
		{BotID: id, GuestChatID: 42, GuestMessageID: 8, RecipientChatID: 22, RecipientMessageID: 201, Direction: models.MessageDirectionOutbound},
		{BotID: uuid.New(), GuestChatID: 42, GuestMessageID: 8, RecipientChatID: 22, RecipientMessageID: 202, Direction: models.MessageDirectionInbound},
		{BotID: id, GuestChatID: 41, GuestMessageID: 8, RecipientChatID: 33, RecipientMessageID: 301, Direction: models.MessageDirectionInbound},
		{BotID: id, GuestChatID: 42, GuestMessageID: 7, RecipientChatID: 33, RecipientMessageID: 302, Direction: models.MessageDirectionInbound},
	} {
		if err := db.Create(&m).Error; err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		result, err := f.ForwardToRecipients(ctx, bot, id, 42, msg)
		if err != nil || result.FailureCount != 0 || result.SuccessCount != 3 {
			t.Fatalf("result=%+v err=%v", result, err)
		}
	}
	if len(api.calls) != 2 {
		t.Fatalf("unexpected calls on replay: %+v", api.calls)
	}
	for _, call := range api.calls {
		p := call.params
		if call.method != "sendMessage" || p["text"] != "hello" || !strings.Contains(p["entities"], `"type":"bold"`) || !strings.Contains(p["link_preview_options"], `"is_disabled":true`) || p["chat_id"] == "11" {
			t.Fatalf("bad protected text: %+v", call)
		}
	}
	for _, target := range []int64{22, 33} {
		m, err := f.messageMappingRepo.GetByRecipientMessage(id, target, 713)
		if err != nil || m.Direction != models.MessageDirectionInbound || m.GuestChatID != 42 || m.GuestMessageID != 8 {
			t.Fatalf("mapping=%+v err=%v", m, err)
		}
	}
}

func TestProtectedDeliveryGuestReplyUsesApprovedCaption(t *testing.T) {
	for _, caption := range []string{"approved", ""} {
		t.Run("caption="+caption, func(t *testing.T) {
			f, bot, api, id, _ := deliverySetup(t)
			m := &gotgbot.Message{Chat: gotgbot.Chat{Id: 42}, MessageId: 8, Caption: caption, Photo: []gotgbot.PhotoSize{{FileId: "image"}}}
			if caption != "" {
				m.CaptionEntities = []gotgbot.MessageEntity{{Type: "italic", Length: 8}}
			}
			ctx := WithProtectedDelivery(WithDeduplication(context.Background()), m)
			m.Photo[0].FileId = "edited"
			api.errors = []error{&gotgbot.TelegramError{Code: 429}}
			for range 2 {
				if err := f.ForwardGuestReplyToRecipient(ctx, bot, id, 42, 8, 3, 99); err != nil {
					t.Fatal(err)
				}
			}
			if len(api.calls) != 2 {
				t.Fatalf("expected retry and no resend: %+v", api.calls)
			}
			for _, call := range api.calls {
				p := call.params
				c, ok := p["caption"]
				if !ok || c != caption || call.method != "sendPhoto" || p["photo"] != "image" || p["chat_id"] != "99" || (caption != "" && !strings.Contains(p["caption_entities"], "italic")) {
					t.Fatalf("bad protected copy: %+v", call)
				}
			}
			m2, err := f.messageMappingRepo.GetByRecipientMessage(id, 99, 713)
			if err != nil || m2.GuestMessageID != 8 || m2.Direction != models.MessageDirectionInbound {
				t.Fatalf("mapping=%+v err=%v", m2, err)
			}
		})
	}
}

func TestProtectedDeliveryNeverFallsBack(t *testing.T) {
	for _, reply := range []bool{false, true} {
		f, bot, api, id, _ := deliverySetup(t, 11)
		m := &gotgbot.Message{Chat: gotgbot.Chat{Id: 42}, MessageId: 8, Sticker: &gotgbot.Sticker{FileId: "abc"}}
		ctx := WithProtectedDelivery(context.Background(), m)
		api.errors = []error{errors.New("copy failed, sensitive content")}
		var err error
		if reply {
			err = f.ForwardGuestReplyToRecipient(ctx, bot, id, 42, 8, 3, 11)
		} else {
			r, e := f.ForwardToRecipients(ctx, bot, id, 42, m)
			if e != nil || r.FailureCount != 1 || r.SuccessCount != 0 || len(r.Errors) != 1 {
				t.Fatalf("result=%+v err=%v", r, e)
			}
			err = r.Errors[0]
		}
		if err == nil || strings.Contains(err.Error(), "sensitive") || len(api.calls) != 1 || api.calls[0].method != "copyMessage" {
			t.Fatalf("error=%v calls=%+v", err, api.calls)
		}
		mappings, e := f.messageMappingRepo.GetAllByGuestMessage(id, 42, 8)
		if e != nil || len(mappings) != 0 {
			t.Fatalf("false success %+v %v", mappings, e)
		}
	}
}

func TestProtectedDeliveryFreezesMentionsAndFailsOnMissingMapping(t *testing.T) {
	f, bot, api, id, db := deliverySetup(t)
	m := &gotgbot.Message{Chat: gotgbot.Chat{Id: 42}, MessageId: 8, Text: "contact", Entities: []gotgbot.MessageEntity{{Type: "text_mention", Length: 7, User: &gotgbot.User{Id: 23}}}}
	ctx := WithProtectedDelivery(context.Background(), m)
	m.Entities[0].User.Id = 43
	if err := db.Migrator().DropTable(&models.MessageMapping{}); err != nil {
		t.Fatal(err)
	}
	if err := f.ForwardGuestReplyToRecipient(ctx, bot, id, 42, 8, 3, 11); err == nil || len(api.calls) != 1 {
		t.Fatalf("must surface mapping error without repeat: %v %+v", err, api.calls)
	}
	if !strings.Contains(api.calls[0].params["entities"], `"id":23`) {
		t.Fatalf("edited mention reached recipient: %+v", api.calls)
	}
}

func TestDeliveryFailClosedAndOriginalMode(t *testing.T) {
	f, bot, api, id, db := deliverySetup(t, 11)
	m := &gotgbot.Message{Chat: gotgbot.Chat{Id: 42}, MessageId: 8, Text: "hello"}
	ctx := context.Background()
	for _, snapshot := range []*gotgbot.Message{nil, {Chat: gotgbot.Chat{Id: 1}, MessageId: 8}, {Chat: gotgbot.Chat{Id: 42}, MessageId: 1}} {
		if err := f.ForwardGuestReplyToRecipient(WithProtectedDelivery(ctx, snapshot), bot, id, 42, 8, 3, 11); err == nil || len(api.calls) > 0 {
			t.Fatalf("invalid snapshot delivered: %v %+v", err, api.calls)
		}
	}
	if _, err := f.ForwardToRecipients(ctx, bot, id, 42, m); err != nil {
		t.Fatal(err)
	}
	if err := f.ForwardGuestReplyToRecipient(ctx, bot, id, 42, 8, 3, 11); err != nil {
		t.Fatal(err)
	}
	if len(api.calls) != 2 || api.calls[0].method != "forwardMessage" || api.calls[1].method != "forwardMessage" {
		t.Fatalf("original delivery changed: %+v", api.calls)
	}
	if err := db.Migrator().DropTable(&models.MessageMapping{}); err != nil {
		t.Fatal(err)
	}
	ctx = WithDeduplication(ctx)
	if _, err := f.ForwardToRecipients(ctx, bot, id, 42, m); err == nil {
		t.Fatal("mapping read failure ignored")
	}
	if err := f.ForwardGuestReplyToRecipient(ctx, bot, id, 42, 8, 3, 11); err == nil || len(api.calls) != 2 {
		t.Fatalf("lookup failure forwarded: %v %+v", err, api.calls)
	}
}

func TestGuardRunsOnRetry(t *testing.T) {
	f, bot, api, id, _ := deliverySetup(t)
	count := 0
	api.errors = []error{&gotgbot.TelegramError{Code: 429}}
	ctx := WithDeliveryGuard(context.Background(), func(target int64) error {
		count++
		if target != 99 || count > 1 {
			return errors.New("blocked")
		}
		return nil
	})
	if err := f.ForwardGuestReplyToRecipient(ctx, bot, id, 42, 8, 3, 99); err == nil || len(api.calls) != 1 || count != 2 {
		t.Fatalf("guard calls=%d, sent=%v, err=%v", count, api.calls, err)
	}
}
func TestMappingWriteFailureDistinguished(t *testing.T) {
	f, bot, api, id, db := deliverySetup(t)
	if err := db.Exec(`CREATE TRIGGER no_mapping BEFORE INSERT ON message_mappings BEGIN SELECT RAISE(ABORT, 'DB unavailable'); END`).Error; err != nil {
		t.Fatal(err)
	}
	if err := f.ForwardGuestReplyToRecipient(WithDeduplication(context.Background()), bot, id, 42, 8, 3, 11); !errors.Is(err, ErrUnmappedDelivery) || len(api.calls) != 1 {
		t.Fatalf("must distinguish sent from unsent: %v %+v", err, api.calls)
	}
}
