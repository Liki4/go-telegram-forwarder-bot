package forwarder_bot

import (
	"context"
	"slices"
	"strconv"
	"strings"

	"go-telegram-forwarder-bot/internal/models"

	"github.com/PaulSonOfLars/gotgbot/v2"
)

// Review excerpts and guest identifiers must never be sent to a group.
// Even a group recipient's right to request a ban is not operator authority.
func (s *Service) moderationCommand(ctx context.Context, b *gotgbot.Bot, m *gotgbot.Message) (bool, error) {
	if s.moderation == nil || m == nil || m.From == nil {
		return false, nil
	}
	args := strings.Fields(m.Text)
	if len(args) == 0 {
		return false, nil
	}
	name, _, _ := strings.Cut(args[0], "@")
	switch name {
	case "/start":
		return true, s.moderation.Start(ctx, s.botID, m)
	case "/review", "/allow", "/discard", "/trust", "/untrust", "/reverify", "/spam", "/unspam":
	default:
		return false, nil
	}
	cmd := strings.TrimPrefix(name, "/")
	actor := m.From.Id
	answer := func(text string) (bool, error) {
		_, err := b.SendMessageWithContext(ctx, m.Chat.Id, text, &gotgbot.SendMessageOpts{LinkPreviewOptions: &gotgbot.LinkPreviewOptions{IsDisabled: true}})
		return true, err
	}
	if m.Chat.Type != "private" || m.Chat.Id != actor {
		return answer("Not authorized in this chat.")
	}
	if !slices.Contains(s.config.ManagerBot.Superusers, actor) {
		manager, err := s.IsManager(actor)
		if err != nil || !manager {
			return answer("Not authorized.")
		}
	}
	var uid, mid int64
	switch {
	case cmd == "allow":
		if len(args) != 3 {
			return answer("Use the versioned /allow command from /review <id>.")
		}
		uid, _ = strconv.ParseInt(args[1], 10, 64)
		mid, _ = strconv.ParseInt(args[2], 10, 64)
		if uid <= 0 || mid <= 0 {
			return answer("Invalid review reference.")
		}
	case m.ReplyToMessage != nil && len(args) == 1:
		row, err := s.messageMappingRepo.GetByRecipientMessage(s.botID, m.Chat.Id, m.ReplyToMessage.MessageId)
		if err != nil || row == nil || row.Direction != models.MessageDirectionInbound {
			return answer("Reply to an incoming guest message.")
		}
		uid, mid = row.GuestChatID, row.GuestMessageID
	case cmd == "spam" || cmd == "unspam":
		return answer("Reply to a recent incoming guest message.")
	case len(args) == 2:
		var err error
		uid, err = strconv.ParseInt(args[1], 10, 64)
		if err != nil || uid <= 0 {
			return answer("Invalid guest ID.")
		}
	case len(args) != 1 || cmd != "review":
		return answer("Provide a guest ID or reply to a guest message.")
	}
	result, err := s.moderation.Manage(s.botID, actor, cmd, uid, mid)
	if err != nil {
		return answer("Moderation operation failed. Please retry.")
	}
	return answer(result)
}
