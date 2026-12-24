package manager_bot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"go-telegram-forwarder-bot/internal/config"
	"go-telegram-forwarder-bot/internal/models"

	"github.com/PaulSonOfLars/gotgbot/v2"
	"github.com/PaulSonOfLars/gotgbot/v2/ext"
	"github.com/google/uuid"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

// SetProtectionStatus binds runtime metrics before polling starts. Configuration
// alone does not tell us whether the last provider request succeeded.
func (s *Service) SetProtectionStatus(fn func(uuid.UUID) string) { s.protectionStatus = fn }

// All callbacks enter via handleBotCallback's manager/superuser check. Old
// keyboards carry desired values (not toggles), not the user's authority.
func (s *Service) handleProtection(ctx context.Context, b *gotgbot.Bot, update *ext.Context, id uuid.UUID, action string, super bool) error {
	answer := func(text string) error {
		_, err := b.AnswerCallbackQuery(update.CallbackQuery.Id, &gotgbot.AnswerCallbackQueryOpts{Text: text, ShowAlert: text != ""})
		return err
	}
	bot, err := s.botRepo.GetByID(id)
	if err != nil || (!super && bot.Manager.TelegramUserID != update.EffectiveUser.Id) {
		return answer("Cannot access this bot.")
	}
	mid, err := getMessageIDFromCallback(update.CallbackQuery.Message)
	if err != nil {
		return answer("Reopen the bot menu.")
	}
	page := "view"
	switch action {
	case "view", "advanced", "content":
		page = action
	default:
		before := *bot
		page, err = s.applyProtection(bot, action, super)
		if err != nil {
			return answer(err.Error())
		}
		if err := s.saveProtection(ctx, update.EffectiveUser.Id, &before, bot, action); err != nil {
			s.logger.Warn("Cannot update anti-spam settings", zap.String("bot_id", id.String()), zap.Error(err))
			return answer("Settings could not be saved. Reopen the bot menu.")
		}
	}
	if err := answer(""); err != nil {
		s.logger.Warn("Cannot answer anti-spam callback", zap.Error(err))
	}
	text, keys := s.protectionMenu(bot, page, super)
	_, _, err = b.EditMessageText(text, &gotgbot.EditMessageTextOpts{ChatId: update.EffectiveChat.Id, MessageId: mid, ReplyMarkup: keys})
	return err
}

func (s *Service) applyProtection(bot *models.ForwarderBot, action string, super bool) (string, error) {
	page := "view"
	// Inheriting the deployment preset must not bypass the same permission check.
	if !super && (action == config.VerifyOnly || action == "inherit" && s.config.AntiSpam.Mode == config.VerifyOnly) {
		return "", errors.New("Only a superuser can enable Verify Only.")
	}
	switch action {
	case "inherit":
		bot.AntiSpamMode = ""
	case "off", "basic", "balanced", "strict", config.VerifyOnly:
		bot.AntiSpamMode = action
	case "grant", "revoke":
		if !super {
			return "", errors.New("Only a superuser can authorize AI services.")
		}
		if action == "grant" && !s.config.HasClassifier() {
			return "", errors.New("No AI provider configured.")
		}
		bot.LLMAdFilterEnabled = action == "grant"
		// Always permit withdrawal, even when a dependency disappeared.
		if action == "revoke" {
			return page, nil
		}
	case "reset":
		bot.AntiSpamOptions = ""
		page = "advanced"
	default:
		page = "advanced"
		o, err := config.ParseProtectionOptions(bot.AntiSpamOptions)
		if err != nil {
			return "", err
		}
		kind, v, ok := strings.Cut(action, ".")
		if !ok || v == "" {
			return "", errors.New("Unknown setting.")
		}
		if v == "auto" {
			v = ""
		}
		switch kind {
		case "human":
			o.Verification = v
		case "privacy":
			o.Privacy = v
		case "ai":
			if v == "on" && (!bot.LLMAdFilterEnabled || !s.config.HasClassifier()) {
				return "", errors.New("AI needs a configured provider and superuser authorization.")
			}
			o.AI = v
		case "profile":
			o.Profile = v
		case "ban", "clear":
			page = "content"
			if !slices.Contains(config.ContentKinds[:], v) {
				return "", errors.New("Unknown restriction.")
			}
			if o.Restrictions == nil {
				o.Restrictions = map[string]bool{}
			}
			if kind == "ban" {
				o.Restrictions[v] = true
			} else {
				delete(o.Restrictions, v)
			}
		default:
			return "", errors.New("Unknown setting.")
		}
		encoded, err := json.Marshal(o)
		if err != nil {
			return "", err
		}
		bot.AntiSpamOptions = string(encoded)
	}
	_, err := config.ResolveProtection(s.config, bot.AntiSpamMode, bot.AntiSpamOptions, bot.LLMAdFilterEnabled)
	return page, err
}

// The compare-and-set protects against a concurrent ownership change or a
// manager overwriting a superuser's AI revocation with a stale bot record.
func (s *Service) saveProtection(ctx context.Context, actor int64, before, after *models.ForwarderBot, action string) error {
	if before.AntiSpamMode == after.AntiSpamMode && before.AntiSpamOptions == after.AntiSpamOptions && before.LLMAdFilterEnabled == after.LLMAdFilterEnabled {
		return nil
	}
	user, err := s.userRepo.GetOrCreateByTelegramUserID(actor, nil)
	if err != nil {
		return err
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		res := tx.Model(&models.ForwarderBot{}).
			Where("id = ? AND manager_id = ?", before.ID, before.ManagerID).
			Where("anti_spam_mode = ? AND anti_spam_options = ? AND llm_ad_filter_enabled = ?", before.AntiSpamMode, before.AntiSpamOptions, before.LLMAdFilterEnabled).
			Updates(map[string]any{
				"anti_spam_mode":        after.AntiSpamMode,
				"anti_spam_options":     after.AntiSpamOptions,
				"llm_ad_filter_enabled": after.LLMAdFilterEnabled,
			})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected != 1 {
			return errors.New("concurrent anti-spam settings change")
		}
		details, _ := json.Marshal(map[string]any{"action": action, "mode": after.AntiSpamMode, "enabled": after.LLMAdFilterEnabled})
		typ := models.AuditLogAction("anti_spam_settings")
		if before.LLMAdFilterEnabled != after.LLMAdFilterEnabled {
			typ = models.AuditLogActionLLMAdFilterToggle
		}
		return tx.Create(&models.AuditLog{UserID: &user.ID, ActionType: typ, ResourceType: "forwarder_bot", ResourceID: after.ID, Details: string(details)}).Error
	})
}

func (s *Service) protectionMenu(bot *models.ForwarderBot, page string, super bool) (string, gotgbot.InlineKeyboardMarkup) {
	id := bot.ID.String()
	button := func(label, op string) gotgbot.InlineKeyboardButton {
		return gotgbot.InlineKeyboardButton{Text: label, CallbackData: "bot:spam:" + id + ":" + op}
	}
	var keys gotgbot.InlineKeyboardMarkup
	row := func(items ...gotgbot.InlineKeyboardButton) { keys.InlineKeyboard = append(keys.InlineKeyboard, items) }
	selected := func(v string, chosen bool) string {
		if chosen {
			return "✓ " + v
		}
		return v
	}
	o, _ := config.ParseProtectionOptions(bot.AntiSpamOptions)
	p, err := config.ResolveProtection(s.config, bot.AntiSpamMode, bot.AntiSpamOptions, bot.LLMAdFilterEnabled)
	text := "🛡 Anti-Spam · @" + bot.Name + "\n"
	if err != nil {
		text += "⚠ Settings unavailable: " + err.Error()
	} else if p.Mode == config.VerifyOnly {
		text += "Protection: Verify Only\nVerification: required\nContent filtering: Off\nAI: Off\nProfile inspection: Off\nForward privacy: original\nSaved overrides are inactive."
		page = "view"
	} else {
		ai := "Off (preset or override)"
		switch {
		case !s.config.HasClassifier():
			ai = "Unavailable (not configured)"
		case !bot.LLMAdFilterEnabled:
			ai = "Not authorized"
		case p.AI:
			ai = "Enabled"
			if s.config.AntiSpam.Decision.Shadow {
				if s.config.LLMAdFilter.Provider == "" {
					ai = "Decision shadow only (not enforcing)"
				} else {
					ai = "LLM enabled (Decision in shadow mode)"
				}
			}
		}
		text += fmt.Sprintf("Protection: %s\nVerification: %s\nAI: %s\nProfile inspection: %t\nForward privacy: %s", p.Mode, p.Verification, ai, p.Profile, p.Privacy)
		if s.config.AdFilter.Enabled {
			text += "\nGlobal ad restrictions also apply."
		}
	}
	switch page {
	case "content":
		text += "\n\nSelect types to block. Auto does not bypass moderation."
		for _, k := range config.ContentKinds {
			label, op := "Auto", "ban"
			if o.Restrictions[k] {
				label, op = "Blocked", "clear"
			}
			row(button(k+": "+label, op+"."+k))
		}
		row(button("Back", "advanced"))
	case "advanced":
		text += "\n\nOverrides · Auto follows the preset. Basic and Off do not enable online checks."
		choice := func(k, chosen string, values ...string) {
			line := []gotgbot.InlineKeyboardButton{button(selected(k+": auto", chosen == ""), k+".auto")}
			for _, v := range values {
				line = append(line, button(selected(v, chosen == v), k+"."+v))
			}
			row(line...)
		}
		choice("human", o.Verification, "off", "risk", "required")
		choice("ai", o.AI, "off", "on")
		choice("profile", o.Profile, "off", "on")
		choice("privacy", o.Privacy, "original", "protected", "anonymous")
		row(button("Content restrictions", "content"))
		row(button("Reset overrides", "reset"), button("Back", "view"))
	default:
		if s.protectionStatus != nil {
			text += "\n\n" + s.protectionStatus(bot.ID)
		}
		mode := func(m string) gotgbot.InlineKeyboardButton { return button(selected(m, bot.AntiSpamMode == m), m) }
		row(mode("off"), mode("basic"))
		row(mode("balanced"), mode("strict"))
		if super {
			row(button(selected("Verify Only", bot.AntiSpamMode == config.VerifyOnly), config.VerifyOnly))
		}
		if super || s.config.AntiSpam.Mode != config.VerifyOnly {
			row(button(selected("Use deployment default", bot.AntiSpamMode == ""), "inherit"))
		}
		if super {
			if bot.LLMAdFilterEnabled {
				row(button("Revoke AI access", "revoke"))
			} else {
				row(button("Authorize AI access", "grant"))
			}
		}
		if p.Mode != config.VerifyOnly || err != nil {
			row(button("Advanced settings", "advanced"))
		}
		row(gotgbot.InlineKeyboardButton{Text: "Back", CallbackData: "bot:view:" + id})
	}
	return text, keys
}
