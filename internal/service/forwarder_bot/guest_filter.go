package forwarder_bot

import (
	"context"
	"fmt"
	"strings"
	"time"

	"go-telegram-forwarder-bot/internal/service/adfilter"
	"go-telegram-forwarder-bot/internal/service/antispam"
	"go-telegram-forwarder-bot/internal/service/message"

	"github.com/PaulSonOfLars/gotgbot/v2"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

type guestMessageForwarder interface {
	ForwardToRecipients(context.Context, *gotgbot.Bot, uuid.UUID, int64, *gotgbot.Message) (*message.ForwardResult, error)
	ForwardReplyToGuest(context.Context, *gotgbot.Bot, uuid.UUID, int64, *gotgbot.Message) error
	ForwardGuestReplyToRecipient(context.Context, *gotgbot.Bot, uuid.UUID, int64, int64, int64, int64) error
}

type guestReviewOps struct {
	blacklisted func() (bool, error)
	rule        func() (bool, string)
	notifyRule  func(string)
	llmEnabled  func() (bool, error)
	enqueue     func()
	approve     func(context.Context) error
	warn        func(string, error)
}

func reviewGuest(ctx context.Context, ops guestReviewOps) error {
	if blocked, err := ops.blacklisted(); err != nil {
		ops.warn("Failed to check blacklist", err)
	} else if blocked {
		return nil
	}
	if blocked, reason := ops.rule(); blocked {
		ops.notifyRule(reason)
		return nil
	}
	if enabled, err := ops.llmEnabled(); err != nil {
		ops.warn("LLM ad filter: failed to load bot record, skipping batch", err)
	} else if enabled {
		ops.enqueue()
		return nil
	}
	return ops.approve(ctx)
}

func guestReplyApproval(targets []int64, send func(context.Context, int64) error, onError func(int64, error)) func(context.Context) error {
	targets = append([]int64(nil), targets...)
	return func(ctx context.Context) error {
		for _, target := range targets {
			if err := send(ctx, target); err != nil {
				onError(target, err)
			}
		}
		return nil
	}
}

// reviewGuestInbound applies the same moderation to ordinary guest messages and
// mapped guest replies. Approval retains the caller's original forwarding route.
func (s *Service) reviewGuestInbound(ctx context.Context, b *gotgbot.Bot, m *gotgbot.Message, approve func(context.Context) error, targets ...int64) error {
	if s.moderation != nil {
		return s.receiveV2(ctx, m, targets, false)
	}
	if s.config != nil && s.config.AntiSpam.Mode != "" {
		return fmt.Errorf("anti-spam v2 not initialized")
	}
	if m == nil || m.From == nil {
		return nil
	}
	userID := m.From.Id
	return reviewGuest(ctx, guestReviewOps{
		blacklisted: func() (bool, error) {
			s.logger.Debug("Checking if user is blacklisted",
				zap.String("bot_id", s.botID.String()),
				zap.Int64("user_id", userID))
			blocked, err := s.blacklistService.IsBlacklisted(s.botID, userID)
			if err == nil && blocked {
				s.logger.Debug("User is blacklisted, ignoring message",
					zap.String("bot_id", s.botID.String()),
					zap.Int64("user_id", userID),
					zap.Int64("message_id", m.MessageId))
			} else {
				s.logger.Debug("User is not blacklisted, proceeding with forwarding",
					zap.String("bot_id", s.botID.String()),
					zap.Int64("user_id", userID),
					zap.Int64("message_id", m.MessageId))
			}
			return blocked, err
		},
		rule: func() (bool, string) {
			if !s.config.AdFilter.Enabled {
				return false, ""
			}
			return antispam.LegacyRule(m)
		},
		notifyRule: func(reason string) { s.notifyRuleBlock(b, m, reason) },
		llmEnabled: func() (bool, error) {
			if s.llmBatcher == nil {
				return false, nil
			}
			bot, err := s.botRepo.GetByID(s.botID)
			if err != nil {
				return false, err
			}
			if bot == nil {
				return false, fmt.Errorf("bot record %s is missing", s.botID)
			}
			return bot.LLMAdFilterEnabled, nil
		},
		enqueue: func() { s.enqueueLLMBatch(b, m, approve) },
		approve: approve,
		warn: func(message string, err error) {
			s.logger.Warn(message, zap.String("bot_id", s.botID.String()), zap.Error(err))
		},
	})
}

func (s *Service) notifyRuleBlock(b *gotgbot.Bot, m *gotgbot.Message, reason string) {
	userID, chatID := m.From.Id, m.Chat.Id
	s.logger.Debug("Message contains ad content, blocking",
		zap.String("bot_id", s.botID.String()),
		zap.Int64("user_id", userID),
		zap.Int64("message_id", m.MessageId),
		zap.String("reason", reason))

	var notificationText string
	switch reason {
	case "mention":
		notificationText = "Your message was not forwarded because it contains a mention (@username)."
	case "link":
		notificationText = "Your message was not forwarded because it contains a link (http/https)."
	case "button":
		notificationText = "Your message was not forwarded because it contains buttons."
	case "via bot":
		notificationText = "Your message was not forwarded because it was sent via another bot."
	default:
		reasonDisplay := strings.ReplaceAll(reason, " or ", ", ")
		notificationText = fmt.Sprintf("Your message was not forwarded because it contains %s.", reasonDisplay)
	}

	if _, err := b.SendMessage(chatID, notificationText, nil); err != nil {
		s.logger.Warn("Failed to send ad filter notification",
			zap.String("bot_id", s.botID.String()),
			zap.Int64("user_id", userID),
			zap.Int64("chat_id", chatID),
			zap.Error(err))
	}
}

// enqueueLLMBatch returns without forwarding; the batcher invokes the supplied
// route-specific approval only after the body and optional profile checks.
func (s *Service) enqueueLLMBatch(b *gotgbot.Bot, m *gotgbot.Message, approve func(context.Context) error) {
	s.llmBatcher.Submit(
		adfilter.BatchKey{BotID: s.botID, UserID: m.From.Id},
		s.llmBatchItem(b, m, approve),
	)
}

// llmBatchItem keeps callbacks independently testable without timer sleeps.
func (s *Service) llmBatchItem(b *gotgbot.Bot, m *gotgbot.Message, approve func(context.Context) error) *adfilter.BatchedItem {
	userID, chatID, messageID := m.From.Id, m.Chat.Id, m.MessageId
	text := strings.TrimSpace(m.Text)
	if text == "" {
		text = strings.TrimSpace(m.Caption)
	}
	sender, media, loader := profileMetadata(m, b)
	return &adfilter.BatchedItem{
		Text: text, MessageID: messageID, Sender: sender, HasMedia: media, ProfileLoader: loader,
		OnApprove: func() {
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			if err := approve(ctx); err != nil {
				s.logger.Error("LLM ad filter: forward after approve failed",
					zap.String("bot_id", s.botID.String()),
					zap.Int64("message_id", messageID),
					zap.Error(err))
			}
		},
		OnProfileDetected: func(event adfilter.ProfileEvent) {
			if err := s.writeProfileAdAuditLog(userID, event); err != nil {
				s.logger.Warn("LLM ad filter: failed to write profile audit log", zap.Error(err))
			}
		},
		OnReject: func(meta adfilter.RejectMeta) {
			if meta.Kind != "profile_bait" {
				if err := s.writeLLMAdAuditLog(userID, messageID, meta.Reason, text); err != nil {
					s.logger.Warn("LLM ad filter: failed to write audit log", zap.Error(err))
				}
			}
			if !meta.IsFirst {
				return
			}
			notice := "Your message was not forwarded because it was identified as advertising content."
			if meta.BatchSize > 1 {
				notice = fmt.Sprintf(
					"%d of your recent messages were not forwarded because they were identified as advertising content.",
					meta.BatchSize,
				)
			}
			if _, err := b.SendMessage(chatID, notice, nil); err != nil {
				s.logger.Warn("LLM ad filter: failed to send block notification",
					zap.String("bot_id", s.botID.String()),
					zap.Int64("chat_id", chatID),
					zap.Error(err))
			}
		},
	}
}
