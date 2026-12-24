package forwarder_bot

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"sync"

	"go-telegram-forwarder-bot/internal/config"
	"go-telegram-forwarder-bot/internal/repository"
	"go-telegram-forwarder-bot/internal/service/adfilter"
	"go-telegram-forwarder-bot/internal/service/blacklist"
	"go-telegram-forwarder-bot/internal/service/message"
	"go-telegram-forwarder-bot/internal/service/moderation"
	"go-telegram-forwarder-bot/internal/service/statistics"
	"go-telegram-forwarder-bot/internal/utils"

	"github.com/PaulSonOfLars/gotgbot/v2"
	"github.com/PaulSonOfLars/gotgbot/v2/ext"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

func (s *Service) ModerationEnabled() bool { return s.moderation != nil }

func (s *Service) SetModeration(engine *moderation.Engine) { s.moderation = engine }

func (s *Service) HandleGuestEdit(ctx context.Context, m *gotgbot.Message) error {
	if s.moderation == nil || m == nil || m.WebAppData != nil {
		return nil
	}
	return s.receiveV2(ctx, m, nil, true)
}

func (s *Service) receiveV2(ctx context.Context, m *gotgbot.Message, targets []int64, edit bool) error {
	if m == nil || m.From == nil {
		return nil
	}
	var rule string
	if s.config.AdFilter.Enabled {
		_, rule = s.containsAdContent(m)
	}
	return s.moderation.Receive(ctx, s.botID, m, targets, rule, edit)
}

type Service struct {
	moderation                   *moderation.Engine
	botID                        uuid.UUID
	botRepo                      repository.BotRepository
	recipientRepo                repository.RecipientRepository
	guestRepo                    repository.GuestRepository
	blacklistRepo                repository.BlacklistRepository
	blacklistApprovalMessageRepo repository.BlacklistApprovalMessageRepository
	botAdminRepo                 repository.BotAdminRepository
	messageMappingRepo           repository.MessageMappingRepository
	userRepo                     repository.UserRepository
	auditLogRepo                 repository.AuditLogRepository
	messageForwarder             guestMessageForwarder
	blacklistService             *blacklist.Service
	statsService                 *statistics.Service
	llmBatcher                   *adfilter.Batcher
	config                       *config.Config
	logger                       *zap.Logger
	encryptionKey                []byte
	commandsCache                sync.Map // Cache to track users whose commands have been updated
}

func NewService(
	botID uuid.UUID,
	botRepo repository.BotRepository,
	recipientRepo repository.RecipientRepository,
	guestRepo repository.GuestRepository,
	blacklistRepo repository.BlacklistRepository,
	blacklistApprovalMessageRepo repository.BlacklistApprovalMessageRepository,
	botAdminRepo repository.BotAdminRepository,
	messageMappingRepo repository.MessageMappingRepository,
	userRepo repository.UserRepository,
	auditLogRepo repository.AuditLogRepository,
	messageForwarder *message.Forwarder,
	blacklistService *blacklist.Service,
	statsService *statistics.Service,
	llmBatcher *adfilter.Batcher,
	cfg *config.Config,
	logger *zap.Logger,
) (*Service, error) {
	key, err := utils.GetEncryptionKeyFromConfig(cfg.EncryptionKey, cfg.Environment)
	if err != nil {
		return nil, fmt.Errorf("failed to get encryption key: %w", err)
	}

	return &Service{
		botID:                        botID,
		botRepo:                      botRepo,
		recipientRepo:                recipientRepo,
		guestRepo:                    guestRepo,
		blacklistRepo:                blacklistRepo,
		blacklistApprovalMessageRepo: blacklistApprovalMessageRepo,
		botAdminRepo:                 botAdminRepo,
		messageMappingRepo:           messageMappingRepo,
		userRepo:                     userRepo,
		auditLogRepo:                 auditLogRepo,
		messageForwarder:             messageForwarder,
		blacklistService:             blacklistService,
		statsService:                 statsService,
		llmBatcher:                   llmBatcher,
		config:                       cfg,
		logger:                       logger,
		encryptionKey:                key,
	}, nil
}

func (s *Service) IsManager(userID int64) (bool, error) {
	s.logger.Debug("Checking if user is manager",
		zap.String("bot_id", s.botID.String()),
		zap.Int64("user_id", userID))
	bot, err := s.botRepo.GetByID(s.botID)
	if err != nil {
		s.logger.Debug("Failed to get bot for manager check",
			zap.String("bot_id", s.botID.String()),
			zap.Int64("user_id", userID),
			zap.Error(err))
		return false, err
	}

	user, err := s.userRepo.GetByTelegramUserID(userID)
	if err != nil {
		s.logger.Debug("Failed to get user for manager check",
			zap.String("bot_id", s.botID.String()),
			zap.Int64("user_id", userID),
			zap.Error(err))
		return false, err
	}

	isManager := user.ID == bot.ManagerID
	s.logger.Debug("Manager check result",
		zap.String("bot_id", s.botID.String()),
		zap.Int64("user_id", userID),
		zap.Bool("is_manager", isManager),
		zap.String("user_uuid", user.ID.String()),
		zap.String("bot_manager_uuid", bot.ManagerID.String()))
	return isManager, nil
}

func (s *Service) IsAdmin(userID int64) (bool, error) {
	s.logger.Debug("Checking if user is admin",
		zap.String("bot_id", s.botID.String()),
		zap.Int64("user_id", userID))
	user, err := s.userRepo.GetByTelegramUserID(userID)
	if err != nil {
		s.logger.Debug("Failed to get user for admin check",
			zap.String("bot_id", s.botID.String()),
			zap.Int64("user_id", userID),
			zap.Error(err))
		return false, err
	}

	isAdmin, err := s.botAdminRepo.IsAdmin(s.botID, user.ID)
	if err != nil {
		s.logger.Debug("Failed to check admin status",
			zap.String("bot_id", s.botID.String()),
			zap.Int64("user_id", userID),
			zap.Error(err))
	} else {
		s.logger.Debug("Admin check result",
			zap.String("bot_id", s.botID.String()),
			zap.Int64("user_id", userID),
			zap.Bool("is_admin", isAdmin))
	}
	return isAdmin, err
}

func (s *Service) IsManagerOrAdmin(userID int64) (bool, error) {
	s.logger.Debug("Checking if user is manager or admin",
		zap.String("bot_id", s.botID.String()),
		zap.Int64("user_id", userID))
	isManager, err := s.IsManager(userID)
	if err != nil {
		return false, err
	}
	if isManager {
		s.logger.Debug("User is manager, skipping admin check",
			zap.String("bot_id", s.botID.String()),
			zap.Int64("user_id", userID))
		return true, nil
	}

	return s.IsAdmin(userID)
}

// updateCommands updates the command menu for all users (global commands)
func (s *Service) updateCommands(_ context.Context, b *gotgbot.Bot) {
	// Check cache to avoid frequent API calls
	if _, exists := s.commandsCache.Load("commands_set"); exists {
		return
	}

	// Include all commands for all users
	var commands []gotgbot.BotCommand
	commands = append(commands, gotgbot.BotCommand{
		Command:     "help",
		Description: "Show help message",
	})
	commands = append(commands, gotgbot.BotCommand{
		Command:     "addrecipient",
		Description: "Add a recipient",
	})
	commands = append(commands, gotgbot.BotCommand{
		Command:     "delrecipient",
		Description: "Remove a recipient",
	})
	commands = append(commands, gotgbot.BotCommand{
		Command:     "listrecipient",
		Description: "List all recipients",
	})
	commands = append(commands, gotgbot.BotCommand{
		Command:     "addadmin",
		Description: "Add an admin (Manager only)",
	})
	commands = append(commands, gotgbot.BotCommand{
		Command:     "deladmin",
		Description: "Remove an admin (Manager only)",
	})
	commands = append(commands, gotgbot.BotCommand{
		Command:     "listadmins",
		Description: "List all admins",
	})
	commands = append(commands, gotgbot.BotCommand{
		Command:     "stats",
		Description: "View bot statistics",
	})
	commands = append(commands, gotgbot.BotCommand{
		Command:     "ban",
		Description: "Ban a guest (reply to their message)",
	})
	commands = append(commands, gotgbot.BotCommand{
		Command:     "unban",
		Description: "Unban a guest (reply to their message, or use directly to request unban for yourself)",
	})

	// Set commands for private chats (default scope)
	scope := gotgbot.BotCommandScopeDefault{}
	opts := &gotgbot.SetMyCommandsOpts{
		Scope: scope,
	}

	_, err := b.SetMyCommands(commands, opts)
	if err != nil {
		s.logger.Warn("Failed to set commands for private chats",
			zap.String("bot_id", s.botID.String()),
			zap.Error(err))
		return
	}

	// Set commands for group chats
	groupScope := gotgbot.BotCommandScopeAllGroupChats{}
	groupOpts := &gotgbot.SetMyCommandsOpts{
		Scope: groupScope,
	}

	_, err = b.SetMyCommands(commands, groupOpts)
	if err != nil {
		s.logger.Warn("Failed to set commands for group chats",
			zap.String("bot_id", s.botID.String()),
			zap.Error(err))
		// Continue anyway, as private chat commands are already set
	}

	// Set global menu button to show commands (no chatID = global)
	menuButton := gotgbot.MenuButtonCommands{}
	_, err = b.SetChatMenuButton(&gotgbot.SetChatMenuButtonOpts{
		MenuButton: menuButton,
	})
	if err != nil {
		s.logger.Warn("Failed to set global menu button",
			zap.String("bot_id", s.botID.String()),
			zap.Error(err))
		// Don't return, as commands are already set
	}

	// Cache the update
	s.commandsCache.Store("commands_set", true)
	s.logger.Debug("Commands and menu button updated globally",
		zap.String("bot_id", s.botID.String()),
		zap.Int("command_count", len(commands)))
}

// isSystemMessage checks if a message is a system message (e.g., user joined/left, chat title changed, etc.)
// System messages cannot be forwarded and should be ignored
func (s *Service) isSystemMessage(message *gotgbot.Message) bool {
	// System messages typically don't have a From field
	if message.From == nil {
		return true
	}

	// Check for various system message types
	if len(message.NewChatMembers) > 0 {
		return true
	}
	if message.LeftChatMember != nil {
		return true
	}
	if message.NewChatTitle != "" {
		return true
	}
	if message.NewChatPhoto != nil {
		return true
	}
	if message.DeleteChatPhoto {
		return true
	}
	if message.GroupChatCreated {
		return true
	}
	if message.SupergroupChatCreated {
		return true
	}
	if message.ChannelChatCreated {
		return true
	}
	if message.MigrateToChatId != 0 {
		return true
	}
	if message.PinnedMessage != nil {
		return true
	}
	if message.ProximityAlertTriggered != nil {
		return true
	}
	if message.WebAppData != nil {
		return true
	}
	if message.ConnectedWebsite != "" {
		return true
	}

	return false
}

// containsAdContent checks if a message contains ad content (mentions, URLs, buttons, or via bot)
// Checks both Entities (for text messages) and CaptionEntities (for media messages)
// Also checks for ReplyMarkup (inline keyboard buttons or reply keyboard) and ViaBot
// Also checks Quote.Text if ExternalReply is present (for quoted parts of external replied messages)
// Returns true if the message contains mentions, URLs, buttons, or via bot, and a reason string
func (s *Service) containsAdContent(message *gotgbot.Message) (bool, string) {
	var hasMention bool
	var hasLink bool
	var hasButton bool
	var hasViaBot bool

	// Check Entities (for text messages)
	if len(message.Entities) > 0 {
		for _, entity := range message.Entities {
			switch entity.Type {
			case "mention", "text_mention":
				hasMention = true
			case "url", "text_link":
				hasLink = true
			}
		}
	}

	// Check CaptionEntities (for media messages with captions)
	if len(message.CaptionEntities) > 0 {
		for _, entity := range message.CaptionEntities {
			switch entity.Type {
			case "mention", "text_mention":
				hasMention = true
			case "url", "text_link":
				hasLink = true
			}
		}
	}

	// Check for buttons (ReplyMarkup)
	if message.ReplyMarkup != nil {
		hasButton = true
	}

	// Check for ViaBot (message sent via another bot)
	if message.ViaBot != nil {
		hasViaBot = true
	}

	// Check Quote if ExternalReply is present (for quoted parts of external replied messages)
	// ExternalReply indicates the message is replying to a message from another chat or forum topic
	// We first check Quote.Entities for mention/url entities (more accurate)
	// If not found, we use regex to check Quote.Text for @username patterns and URLs
	if message.ExternalReply != nil && message.Quote != nil {
		// First, check Quote.Entities for mention/url entities (if available)
		// Note: According to Telegram API docs, Quote.Entities usually only contains format entities,
		// but we check it first for accuracy if Telegram includes mention/url entities
		if len(message.Quote.Entities) > 0 {
			for _, entity := range message.Quote.Entities {
				switch entity.Type {
				case "mention", "text_mention":
					hasMention = true
				case "url", "text_link":
					hasLink = true
				}
			}
		}

		// If no mention/url entities found in Quote.Entities, check Quote.Text with regex
		// This is more accurate than simple string contains, avoiding false positives like email addresses
		if message.Quote.Text != "" && (!hasMention || !hasLink) {
			quoteText := message.Quote.Text

			// Use regex to match @username pattern (e.g., @username, @user_name, @user123)
			// Pattern: @ followed by alphanumeric characters, underscores, and dots (Telegram username rules)
			// This avoids matching email addresses like user@example.com
			if !hasMention {
				mentionPattern := regexp.MustCompile(`@[a-zA-Z0-9_]{1,32}(?:\.[a-zA-Z0-9_]{1,32})*`)
				if mentionPattern.MatchString(quoteText) {
					hasMention = true
				}
			}

			// Use regex to match URLs (http:// or https:// followed by valid URL characters)
			// Pattern matches http:// or https:// followed by valid URL characters
			// Excludes common delimiters and whitespace
			if !hasLink {
				urlPattern := regexp.MustCompile(`https?://[^\s<>"{}|\\^\[\]]+`)
				if urlPattern.MatchString(quoteText) {
					hasLink = true
				}
			}
		}
	}

	if !hasMention && !hasLink && !hasButton && !hasViaBot {
		return false, ""
	}

	var reasons []string
	if hasMention {
		reasons = append(reasons, "mention")
	}
	if hasLink {
		reasons = append(reasons, "link")
	}
	if hasButton {
		reasons = append(reasons, "button")
	}
	if hasViaBot {
		reasons = append(reasons, "via bot")
	}

	reasonStr := strings.Join(reasons, " or ")
	return true, reasonStr
}

func (s *Service) HandleMessage(ctx context.Context, b *gotgbot.Bot, update *ext.Context) error {
	if update == nil || update.EffectiveMessage == nil || update.EffectiveMessage.From == nil {
		return nil
	}
	message := update.EffectiveMessage
	// Keyboard Mini Apps return a service update, never user text to relay.
	if message.WebAppData != nil {
		if s.moderation == nil {
			return nil
		}
		return s.moderation.HandleReceipt(ctx, s.botID, message)
	}
	chatID := message.Chat.Id
	userID := message.From.Id
	messageID := message.MessageId

	// Update commands menu for user (only for private chats)
	if message.Chat.Type == "private" {
		s.updateCommands(ctx, b)
	}

	s.logger.Debug("ForwarderBot message received",
		zap.String("bot_id", s.botID.String()),
		zap.Int64("message_id", messageID),
		zap.Int64("user_id", userID),
		zap.Int64("chat_id", chatID),
		zap.Int("text_bytes", len(message.Text)),
		zap.Bool("is_reply", message.ReplyToMessage != nil))

	// Check if message is a system message (e.g., user joined/left, chat title changed, etc.)
	// System messages cannot be forwarded and should be ignored
	if s.isSystemMessage(message) {
		s.logger.Debug("Message is a system message, ignoring",
			zap.String("bot_id", s.botID.String()),
			zap.Int64("message_id", messageID),
			zap.Int64("chat_id", chatID))
		return nil
	}

	// Check if message is a command
	if message.Text != "" && strings.HasPrefix(message.Text, "/") {
		s.logger.Debug("Message is a command, delegating to HandleCommand",
			zap.String("bot_id", s.botID.String()),
			zap.Int64("message_id", messageID),
			zap.Int("command_bytes", len(message.Text)))
		return s.HandleCommand(ctx, b, update)
	}

	// Check if message is a reply
	if message.ReplyToMessage != nil {
		s.logger.Debug("Message is a reply, delegating to HandleReply",
			zap.String("bot_id", s.botID.String()),
			zap.Int64("message_id", messageID),
			zap.Int64("reply_to_message_id", message.ReplyToMessage.MessageId))
		return s.HandleReply(ctx, b, update)
	}

	approve := func(callCtx context.Context) error {
		s.logger.Debug("Forwarding message to recipients",
			zap.String("bot_id", s.botID.String()),
			zap.Int64("message_id", messageID),
			zap.Int64("guest_chat_id", chatID))
		result, err := s.messageForwarder.ForwardToRecipients(callCtx, b, s.botID, chatID, message)
		if err != nil {
			s.logger.Error("Failed to forward message", zap.Error(err))
			return err
		}
		if result != nil {
			s.logger.Debug("Message forwarding completed",
				zap.String("bot_id", s.botID.String()),
				zap.Int64("message_id", messageID),
				zap.Int("success_count", result.SuccessCount),
				zap.Int("failure_count", result.FailureCount))
			if result.FailureCount > 0 {
				s.logger.Warn("Some messages failed to forward",
					zap.String("bot_id", s.botID.String()),
					zap.Int64("message_id", messageID),
					zap.Int("success", result.SuccessCount),
					zap.Int("failures", result.FailureCount))
			}
		}
		return nil
	}
	return s.reviewGuestInbound(ctx, b, message, approve)
}

func (s *Service) HandleReply(ctx context.Context, b *gotgbot.Bot, update *ext.Context) error {
	if update == nil || update.EffectiveMessage == nil || update.EffectiveMessage.From == nil {
		return nil
	}
	replyMessage := update.EffectiveMessage
	chatID := replyMessage.Chat.Id
	messageID := replyMessage.MessageId
	replyToMessageID := int64(0)
	if replyMessage.ReplyToMessage != nil {
		replyToMessageID = replyMessage.ReplyToMessage.MessageId
	}

	s.logger.Debug("ForwarderBot reply received",
		zap.String("bot_id", s.botID.String()),
		zap.Int64("message_id", messageID),
		zap.Int64("reply_to_message_id", replyToMessageID),
		zap.Int64("chat_id", chatID))

	// Check if reply is from a recipient
	s.logger.Debug("Checking if reply is from a recipient",
		zap.String("bot_id", s.botID.String()),
		zap.Int64("chat_id", chatID))
	_, err := s.recipientRepo.GetByBotIDAndChatID(s.botID, chatID)
	if err == nil {
		// Reply is from a recipient, forward to guest
		s.logger.Debug("Reply is from a recipient, forwarding to guest",
			zap.String("bot_id", s.botID.String()),
			zap.Int64("message_id", messageID),
			zap.Int64("recipient_chat_id", chatID))
		err = s.messageForwarder.ForwardReplyToGuest(ctx, b, s.botID, chatID, replyMessage)
		if err != nil {
			s.logger.Debug("Failed to forward reply to guest",
				zap.String("bot_id", s.botID.String()),
				zap.Int64("message_id", messageID),
				zap.Error(err))
		} else {
			s.logger.Debug("Reply forwarded to guest successfully",
				zap.String("bot_id", s.botID.String()),
				zap.Int64("message_id", messageID))
		}
		return err
	}

	// Reply is from a guest, forward to corresponding recipient(s)
	s.logger.Debug("Reply is from a guest, forwarding to corresponding recipient(s)",
		zap.String("bot_id", s.botID.String()),
		zap.Int64("message_id", messageID),
		zap.Int64("guest_chat_id", chatID),
		zap.Int64("reply_to_message_id", replyToMessageID))

	// Find all message mappings for the replied message
	mappings, err := s.messageMappingRepo.GetAllByGuestMessage(s.botID, chatID, replyToMessageID)
	if err != nil {
		s.logger.Debug("Failed to find message mappings for guest reply",
			zap.String("bot_id", s.botID.String()),
			zap.Int64("guest_chat_id", chatID),
			zap.Int64("reply_to_message_id", replyToMessageID),
			zap.Error(err))
		// If no mapping found, silently ignore (guest might be replying to a message that wasn't forwarded)
		return nil
	}

	if len(mappings) == 0 && s.moderation != nil {
		// A reply to an unverified or pending message has no mapping yet. Keep
		// the evidence and resolve the parent only after successful delivery.
		return s.receiveV2(ctx, replyMessage, nil, false)
	}
	if len(mappings) == 0 {
		s.logger.Debug("No message mappings found for guest reply",
			zap.String("bot_id", s.botID.String()),
			zap.Int64("guest_chat_id", chatID),
			zap.Int64("reply_to_message_id", replyToMessageID))
		return nil
	}

	s.logger.Debug("Found message mappings for guest reply",
		zap.String("bot_id", s.botID.String()),
		zap.Int64("guest_chat_id", chatID),
		zap.Int64("reply_to_message_id", replyToMessageID),
		zap.Int("mapping_count", len(mappings)))

	targets := make([]int64, len(mappings))
	for index, mapping := range mappings {
		targets[index] = mapping.RecipientChatID
	}
	approve := guestReplyApproval(targets, func(callCtx context.Context, target int64) error {
		s.logger.Debug("Forwarding guest reply to recipient",
			zap.String("bot_id", s.botID.String()),
			zap.Int64("message_id", messageID),
			zap.Int64("recipient_chat_id", target))
		err := s.messageForwarder.ForwardGuestReplyToRecipient(
			callCtx, b, s.botID, chatID, messageID, replyToMessageID, target,
		)
		if err == nil {
			s.logger.Debug("Guest reply forwarded to recipient successfully",
				zap.String("bot_id", s.botID.String()),
				zap.Int64("recipient_chat_id", target))
		}
		return err
	}, func(target int64, err error) {
		s.logger.Warn("Failed to forward guest reply to recipient",
			zap.String("bot_id", s.botID.String()),
			zap.Int64("recipient_chat_id", target),
			zap.Error(err))
	})
	return s.reviewGuestInbound(ctx, b, replyMessage, approve, targets...)
}

func (s *Service) HandleCommand(ctx context.Context, b *gotgbot.Bot, update *ext.Context) error {
	command := update.EffectiveMessage.Text
	if command == "" {
		return nil
	}

	userID := update.EffectiveUser.Id
	chatID := update.EffectiveChat.Id

	// Update commands menu for user (only for private chats)
	if update.EffectiveChat.Type == "private" {
		s.updateCommands(ctx, b)
	}

	s.logger.Debug("ForwarderBot command received",
		zap.String("bot_id", s.botID.String()),
		zap.Int64("user_id", userID),
		zap.Int64("chat_id", chatID),
		zap.Int("command_bytes", len(command)))

	if handled, err := s.moderationCommand(ctx, b, update.EffectiveMessage); handled {
		return err
	}
	switch {
	case strings.HasPrefix(command, "/help"):
		s.logger.Debug("Handling /help command",
			zap.String("bot_id", s.botID.String()),
			zap.Int64("user_id", userID))
		return s.handleHelp(ctx, b, update)
	case strings.HasPrefix(command, "/addrecipient"):
		s.logger.Debug("Handling /addrecipient command",
			zap.String("bot_id", s.botID.String()),
			zap.Int64("user_id", userID))
		isManagerOrAdmin, err := s.IsManagerOrAdmin(userID)
		if err != nil || !isManagerOrAdmin {
			s.logger.Debug("Access denied for /addrecipient",
				zap.String("bot_id", s.botID.String()),
				zap.Int64("user_id", userID),
				zap.Bool("is_manager_or_admin", isManagerOrAdmin))
			_, err := b.SendMessage(update.EffectiveChat.Id, "You are not authorized to use this command.", nil)
			return err
		}
		return s.handleAddRecipient(ctx, b, update)
	case strings.HasPrefix(command, "/delrecipient"):
		s.logger.Debug("Handling /delrecipient command",
			zap.String("bot_id", s.botID.String()),
			zap.Int64("user_id", userID))
		isManagerOrAdmin, err := s.IsManagerOrAdmin(userID)
		if err != nil || !isManagerOrAdmin {
			s.logger.Debug("Access denied for /delrecipient",
				zap.String("bot_id", s.botID.String()),
				zap.Int64("user_id", userID))
			_, err := b.SendMessage(update.EffectiveChat.Id, "You are not authorized to use this command.", nil)
			return err
		}
		return s.handleDelRecipient(ctx, b, update)
	case strings.HasPrefix(command, "/listrecipient"):
		s.logger.Debug("Handling /listrecipient command",
			zap.String("bot_id", s.botID.String()),
			zap.Int64("user_id", userID))
		isManagerOrAdmin, err := s.IsManagerOrAdmin(userID)
		if err != nil || !isManagerOrAdmin {
			s.logger.Debug("Access denied for /listrecipient",
				zap.String("bot_id", s.botID.String()),
				zap.Int64("user_id", userID))
			_, err := b.SendMessage(update.EffectiveChat.Id, "You are not authorized to use this command.", nil)
			return err
		}
		return s.handleListRecipient(ctx, b, update)
	case strings.HasPrefix(command, "/addadmin"):
		s.logger.Debug("Handling /addadmin command",
			zap.String("bot_id", s.botID.String()),
			zap.Int64("user_id", userID))
		isManager, err := s.IsManager(userID)
		if err != nil || !isManager {
			s.logger.Debug("Access denied for /addadmin - not manager",
				zap.String("bot_id", s.botID.String()),
				zap.Int64("user_id", userID))
			_, err := b.SendMessage(update.EffectiveChat.Id, "Only the manager can use this command.", nil)
			return err
		}
		return s.handleAddAdmin(ctx, b, update)
	case strings.HasPrefix(command, "/deladmin"):
		s.logger.Debug("Handling /deladmin command",
			zap.String("bot_id", s.botID.String()),
			zap.Int64("user_id", userID))
		isManager, err := s.IsManager(userID)
		if err != nil || !isManager {
			s.logger.Debug("Access denied for /deladmin - not manager",
				zap.String("bot_id", s.botID.String()),
				zap.Int64("user_id", userID))
			_, err := b.SendMessage(update.EffectiveChat.Id, "Only the manager can use this command.", nil)
			return err
		}
		return s.handleDelAdmin(ctx, b, update)
	case strings.HasPrefix(command, "/listadmins"):
		s.logger.Debug("Handling /listadmins command",
			zap.String("bot_id", s.botID.String()),
			zap.Int64("user_id", userID))
		isManagerOrAdmin, err := s.IsManagerOrAdmin(userID)
		if err != nil || !isManagerOrAdmin {
			s.logger.Debug("Access denied for /listadmins",
				zap.String("bot_id", s.botID.String()),
				zap.Int64("user_id", userID))
			_, err := b.SendMessage(update.EffectiveChat.Id, "You are not authorized to use this command.", nil)
			return err
		}
		return s.handleListAdmins(ctx, b, update)
	case strings.HasPrefix(command, "/stats"):
		s.logger.Debug("Handling /stats command",
			zap.String("bot_id", s.botID.String()),
			zap.Int64("user_id", userID))
		isManagerOrAdmin, err := s.IsManagerOrAdmin(userID)
		if err != nil || !isManagerOrAdmin {
			s.logger.Debug("Access denied for /stats",
				zap.String("bot_id", s.botID.String()),
				zap.Int64("user_id", userID))
			_, err := b.SendMessage(update.EffectiveChat.Id, "You are not authorized to use this command.", nil)
			return err
		}
		return s.handleStats(ctx, b, update)
	case strings.HasPrefix(command, "/ban"):
		s.logger.Debug("Handling /ban command",
			zap.String("bot_id", s.botID.String()),
			zap.Int64("user_id", userID))
		return s.handleBan(ctx, b, update)
	case strings.HasPrefix(command, "/unban"):
		s.logger.Debug("Handling /unban command",
			zap.String("bot_id", s.botID.String()),
			zap.Int64("user_id", userID))
		return s.handleUnban(ctx, b, update)
	default:
		s.logger.Debug("Unknown command received",
			zap.Int64("user_id", userID),
			zap.Int64("chat_id", chatID),
			zap.Int("command_bytes", len(command)))
		_, err := b.SendMessage(update.EffectiveChat.Id, "Unknown command. Use /help for available commands.", nil)
		return err
	}
}

func (s *Service) HandleCallback(ctx context.Context, b *gotgbot.Bot, update *ext.Context) error {
	userID := update.EffectiveUser.Id
	data := update.CallbackQuery.Data
	parts := strings.Split(data, ":")

	s.logger.Debug("ForwarderBot callback received",
		zap.String("bot_id", s.botID.String()),
		zap.Int64("user_id", userID),
		zap.String("callback_data", data),
		zap.Strings("parts", parts),
		zap.Int("parts_count", len(parts)))

	if len(parts) < 2 {
		s.logger.Debug("Invalid callback data format",
			zap.String("bot_id", s.botID.String()),
			zap.Int64("user_id", userID),
			zap.String("callback_data", data),
			zap.Int("parts_count", len(parts)))
		return fmt.Errorf("invalid callback data: %s", data)
	}

	action := parts[0]
	s.logger.Debug("Processing callback action",
		zap.String("bot_id", s.botID.String()),
		zap.Int64("user_id", userID),
		zap.String("action", action))

	var err error
	switch action {
	case "blacklist":
		s.logger.Debug("Handling blacklist callback",
			zap.String("bot_id", s.botID.String()),
			zap.Int64("user_id", userID),
			zap.Strings("sub_parts", parts[1:]))
		err = s.handleBlacklistCallback(ctx, b, update, parts[1:])
	default:
		s.logger.Debug("Unknown callback action",
			zap.String("bot_id", s.botID.String()),
			zap.Int64("user_id", userID),
			zap.String("action", action))
		err = fmt.Errorf("unknown callback action: %s", action)
	}

	if err != nil {
		s.logger.Debug("Callback handling failed",
			zap.String("bot_id", s.botID.String()),
			zap.Int64("user_id", userID),
			zap.String("action", action),
			zap.Error(err))
	} else {
		s.logger.Debug("Callback handling succeeded",
			zap.String("bot_id", s.botID.String()),
			zap.Int64("user_id", userID),
			zap.String("action", action))
	}
	return err
}
