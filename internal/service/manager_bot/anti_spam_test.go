package manager_bot

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"go-telegram-forwarder-bot/internal/config"
	"go-telegram-forwarder-bot/internal/models"
	"go-telegram-forwarder-bot/internal/repository"

	"github.com/PaulSonOfLars/gotgbot/v2"
	"github.com/PaulSonOfLars/gotgbot/v2/ext"
	"github.com/google/uuid"
	"go.uber.org/zap"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

type antiSpamClient struct {
	gotgbot.BotClient
	text, notice string
}

func (c *antiSpamClient) RequestWithContext(_ context.Context, _ string, method string, params map[string]string, _ map[string]gotgbot.FileReader, _ *gotgbot.RequestOpts) (json.RawMessage, error) {
	switch method {
	case "answerCallbackQuery":
		c.notice = params["text"]
	case "editMessageText":
		c.text = params["text"]
		var keyboard gotgbot.InlineKeyboardMarkup
		if err := json.Unmarshal([]byte(params["reply_markup"]), &keyboard); err != nil {
			return nil, err
		}
		for _, row := range keyboard.InlineKeyboard {
			for _, b := range row {
				if len(b.CallbackData) > 64 {
					return nil, fmt.Errorf("callback data exceeds 64 bytes: %s", b.CallbackData)
				}
			}
		}
	default:
		return nil, fmt.Errorf("unexpected %s", method)
	}
	return json.RawMessage("true"), nil
}

func TestProtectionCallbacks(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sqlDB.Close() })
	sqlDB.SetMaxOpenConns(1)
	if err := db.AutoMigrate(&models.User{}, &models.ForwarderBot{}, &models.AuditLog{}); err != nil {
		t.Fatal(err)
	}
	user := &models.User{TelegramUserID: 11}
	outsider := &models.User{TelegramUserID: 12}
	for _, u := range []*models.User{user, outsider} {
		if err := db.Create(u).Error; err != nil {
			t.Fatal(err)
		}
	}
	record := &models.ForwarderBot{ManagerID: user.ID, Name: "testbot", Token: "not-used"}
	if err := db.Create(record).Error; err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{ManagerBot: config.ManagerBotConfig{Superusers: []int64{10}}}
	cfg.AntiSpam.Mode = "basic"
	service := &Service{db: db, botRepo: repository.NewBotRepository(db), userRepo: repository.NewUserRepository(db), config: cfg, logger: zap.NewNop()}
	service.SetProtectionStatus(func(id uuid.UUID) string {
		if id != record.ID {
			t.Fatal("wrong status scope")
		}
		return "Recent failures: 3"
	})
	client := new(antiSpamClient)
	b := &gotgbot.Bot{BotClient: client}
	click := func(userID int64, action string) *models.ForwarderBot {
		t.Helper()
		client.text = ""
		client.notice = ""
		q := &gotgbot.CallbackQuery{Id: "1", From: gotgbot.User{Id: userID}, Data: "bot:spam:" + record.ID.String() + ":" + action, Message: gotgbot.Message{MessageId: 21, Chat: gotgbot.Chat{Id: userID, Type: "private"}}}
		if err := service.HandleCallback(context.Background(), b, ext.NewContext(b, &gotgbot.Update{CallbackQuery: q}, nil)); err != nil {
			t.Fatal(err)
		}
		got, err := service.botRepo.GetByID(record.ID)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if v := click(12, "balanced"); v.AntiSpamMode != "" || client.text != "" {
		t.Fatal("outsider changed settings or saw private status")
	}
	if v := click(11, "strict"); v.AntiSpamMode != "" || !strings.Contains(client.notice, "Turnstile") {
		t.Fatal("strict silently degraded or no actionable prompt", client.notice)
	}
	if v := click(11, "balanced"); v.AntiSpamMode != "balanced" || !strings.Contains(client.text, "Recent failures: 3") {
		t.Fatal("manager could not enable or view status", client.text)
	}
	if v := click(10, "grant"); v.LLMAdFilterEnabled {
		t.Fatal("AI enabled with no model")
	}
	cfg.AntiSpam.Decision.Model = "test"
	cfg.AntiSpam.Decision.BaseURL = "http://example.invalid"
	if v := click(11, "grant"); v.LLMAdFilterEnabled {
		t.Fatal("owner self-authorized AI")
	}
	if v := click(10, "grant"); !v.LLMAdFilterEnabled {
		t.Fatal("superuser could not grant AI")
	}
	if v := click(11, "privacy.anonymous"); !strings.Contains(v.AntiSpamOptions, "anonymous") {
		t.Fatal("no override persisted")
	}
	v := click(11, "ban.links")
	p, err := config.ResolveProtection(cfg, v.AntiSpamMode, v.AntiSpamOptions, v.LLMAdFilterEnabled)
	if err != nil || p.Privacy != "anonymous" || !p.Restrictions["links"] {
		t.Fatalf("lost restrictions: %+v %v", p, err)
	}
	if v := click(10, "verify_only"); v.AntiSpamMode != "balanced" || !strings.Contains(client.notice, "Turnstile") {
		t.Fatal("enabled Verify Only without a verification backend", client.notice)
	}
	cfg.AntiSpam.Verification = config.VerificationConfig{URL: "https://verify.example.org", Secret: strings.Repeat("aa", 32)}
	cfg.AdFilter.Enabled = true
	if v := click(11, "verify_only"); v.AntiSpamMode != "balanced" || !strings.Contains(client.notice, "superuser") {
		t.Fatal("manager bypassed content restrictions", client.notice)
	}
	cfg.AntiSpam.Mode = "verify_only"
	if v := click(11, "inherit"); v.AntiSpamMode != "balanced" || !strings.Contains(client.notice, "superuser") {
		t.Fatal("manager bypassed restrictions via deployment default", client.notice)
	}
	cfg.AntiSpam.Mode = "basic"
	before := v.AntiSpamOptions
	if v := click(10, "verify_only"); v.AntiSpamMode != "verify_only" || v.AntiSpamOptions != before || !v.LLMAdFilterEnabled || !strings.Contains(client.text, "Verification: required") || !strings.Contains(client.text, "AI: Off") || strings.Contains(client.text, "Global ad restrictions also apply") {
		t.Fatalf("verify_only not applied or preferences lost: %s", client.text)
	}
	if v := click(10, "balanced"); v.AntiSpamOptions != before || !strings.Contains(client.text, "Forward privacy: anonymous") || !strings.Contains(client.text, "AI: Enabled") {
		t.Fatalf("settings not restored: %s", client.text)
	}
	if v := click(11, "reset"); v.AntiSpamOptions != "" || !v.LLMAdFilterEnabled {
		t.Fatal("reset not scoped to customizations")
	}
	stale := click(11, "view")
	if v := click(10, "revoke"); v.LLMAdFilterEnabled {
		t.Fatal("failed to revoke AI")
	}
	staleUpdate := *stale
	staleUpdate.AntiSpamMode = "basic"
	if err := service.saveProtection(context.Background(), 11, stale, &staleUpdate, "basic"); err == nil {
		t.Fatal("stale manager update restored superuser authorization")
	}
	if v := click(11, "view"); v.LLMAdFilterEnabled {
		t.Fatal("stale authorization written")
	}
	if v := click(11, "inherit"); v.AntiSpamMode != "" {
		t.Fatal("failed to inherit")
	}
	var n int64
	if err := db.Model(&models.AuditLog{}).Where("resource_id = ?", record.ID).Count(&n).Error; err != nil || n != 9 {
		t.Fatalf("audit count %d %v", n, err)
	}
}
