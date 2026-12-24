package message

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"go-telegram-forwarder-bot/internal/models"

	"github.com/PaulSonOfLars/gotgbot/v2"
	"github.com/google/uuid"
)

var ErrUnmappedDelivery = errors.New("Telegram delivery succeeded but mapping failed")

type guardKey struct{}

// WithDeliveryGuard rechecks the routing and review lease at the point
// of delivery, including every retry after a rate-limit delay.
func WithDeliveryGuard(ctx context.Context, guard func(int64) error) context.Context {
	return context.WithValue(WithDeduplication(ctx), guardKey{}, guard)
}

type protectionKey struct{}
type protectedSnapshot struct {
	gotgbot.Message
	photo, video, animation, audio, document string
}
type deduplicationKey struct{}

// WithProtectedDelivery carries the reviewed snapshot through both inbound
// routes, including replies where the routing API only takes message IDs.
func WithProtectedDelivery(ctx context.Context, snapshot *gotgbot.Message) context.Context {
	var frozen *protectedSnapshot
	if snapshot != nil {
		frozen = &protectedSnapshot{Message: gotgbot.Message{
			HasMediaSpoiler: snapshot.HasMediaSpoiler, HasProtectedContent: snapshot.HasProtectedContent,
			Chat:                  gotgbot.Chat{Id: snapshot.Chat.Id},
			MessageId:             snapshot.MessageId,
			Text:                  snapshot.Text,
			Entities:              freezeEntities(snapshot.Entities),
			Caption:               snapshot.Caption,
			CaptionEntities:       freezeEntities(snapshot.CaptionEntities),
			ShowCaptionAboveMedia: snapshot.ShowCaptionAboveMedia,
		}}
		switch {
		case len(snapshot.Photo) > 0:
			frozen.photo = snapshot.Photo[len(snapshot.Photo)-1].FileId
		case snapshot.Animation != nil:
			frozen.animation = snapshot.Animation.FileId
		case snapshot.Video != nil:
			frozen.video = snapshot.Video.FileId
		case snapshot.Audio != nil:
			frozen.audio = snapshot.Audio.FileId
		case snapshot.Document != nil:
			frozen.document = snapshot.Document.FileId
		}
	}
	return context.WithValue(ctx, protectionKey{}, frozen)
}

func freezeEntities(entities []gotgbot.MessageEntity) []gotgbot.MessageEntity {
	frozen := slices.Clone(entities)
	for i := range frozen {
		if user := frozen[i].User; user != nil {
			copyUser := *user
			frozen[i].User = &copyUser
		}
	}
	return frozen
}

// WithDeduplication lets a replay skip targets whose inbound delivery has
// already been recorded. The caller serializes jobs for the same guest.
func WithDeduplication(ctx context.Context) context.Context {
	return context.WithValue(ctx, deduplicationKey{}, true)
}

func (f *Forwarder) deliveredTargets(ctx context.Context, botID uuid.UUID, guest, msg int64) (map[int64]bool, error) {
	if ctx.Value(deduplicationKey{}) != true {
		return nil, nil
	}
	rows, err := f.messageMappingRepo.GetAllByGuestMessage(botID, guest, msg)
	if err != nil {
		return nil, fmt.Errorf("cannot check prior deliveries: %w", err)
	}
	targets := make(map[int64]bool, len(rows))
	for _, row := range rows {
		if row.Direction == models.MessageDirectionInbound && row.RecipientMessageID > 0 {
			targets[row.RecipientChatID] = true
		}
	}
	return targets, nil
}

func sendInbound(ctx context.Context, bot *gotgbot.Bot, guest, msg, target int64) (int64, error) {
	if check, ok := ctx.Value(guardKey{}).(func(int64) error); ok {
		if err := check(target); err != nil {
			return 0, err
		}
	}
	m, protected := ctx.Value(protectionKey{}).(*protectedSnapshot)
	if !protected {
		sent, err := bot.ForwardMessageWithContext(ctx, target, guest, msg, nil)
		if err != nil {
			return 0, err
		}
		return sent.MessageId, nil
	}
	if m == nil || m.Chat.Id != guest || m.MessageId != msg {
		return 0, errors.New("missing or mismatched review snapshot")
	}
	if m.HasProtectedContent {
		return 0, errors.New("protected source cannot be relayed")
	}
	// Telegram can replace editable media under the same message ID. Bind
	// both media and caption to the reviewed snapshot, including on retry.
	switch {
	case m.photo != "":
		return sentID(bot.SendPhotoWithContext(ctx, target, gotgbot.InputFileByID(m.photo), &gotgbot.SendPhotoOpts{Caption: m.Caption, CaptionEntities: m.CaptionEntities, ShowCaptionAboveMedia: m.ShowCaptionAboveMedia, HasSpoiler: m.HasMediaSpoiler}))
	case m.animation != "":
		return sentID(bot.SendAnimationWithContext(ctx, target, gotgbot.InputFileByID(m.animation), &gotgbot.SendAnimationOpts{Caption: m.Caption, CaptionEntities: m.CaptionEntities, ShowCaptionAboveMedia: m.ShowCaptionAboveMedia, HasSpoiler: m.HasMediaSpoiler}))
	case m.video != "":
		return sentID(bot.SendVideoWithContext(ctx, target, gotgbot.InputFileByID(m.video), &gotgbot.SendVideoOpts{Caption: m.Caption, CaptionEntities: m.CaptionEntities, ShowCaptionAboveMedia: m.ShowCaptionAboveMedia, HasSpoiler: m.HasMediaSpoiler}))
	case m.audio != "":
		return sentID(bot.SendAudioWithContext(ctx, target, gotgbot.InputFileByID(m.audio), &gotgbot.SendAudioOpts{Caption: m.Caption, CaptionEntities: m.CaptionEntities}))
	case m.document != "":
		return sentID(bot.SendDocumentWithContext(ctx, target, gotgbot.InputFileByID(m.document), &gotgbot.SendDocumentOpts{Caption: m.Caption, CaptionEntities: m.CaptionEntities}))
	}
	if m.Text != "" {
		sent, err := bot.SendMessageWithContext(ctx, target, m.Text, &gotgbot.SendMessageOpts{
			Entities:           m.Entities,
			LinkPreviewOptions: &gotgbot.LinkPreviewOptions{IsDisabled: true},
		})
		if err != nil {
			return 0, err
		}
		return sent.MessageId, nil
	}
	// Send an explicit empty caption too. Omitting it would inherit any
	// caption added on Telegram after the message was reviewed.
	sent, err := bot.CopyMessageWithContext(ctx, target, guest, msg, &gotgbot.CopyMessageOpts{
		Caption: &m.Caption, CaptionEntities: m.CaptionEntities, ShowCaptionAboveMedia: m.ShowCaptionAboveMedia,
	})
	if err != nil {
		return 0, err
	}
	return sent.MessageId, nil
}

// Don't log API response bodies, message contents or URLs with bot tokens.
// Preserve error codes for RetryHandler and unwrap for network timeouts.
type safeDeliveryError struct{ cause error }

func (e safeDeliveryError) Error() string {
	var api *gotgbot.TelegramError
	if errors.As(e.cause, &api) {
		return fmt.Sprintf("Telegram delivery failed (%d)", api.Code)
	}
	return "Telegram delivery failed"
}
func (e safeDeliveryError) Unwrap() error { return e.cause }

func sentID(m *gotgbot.Message, err error) (int64, error) {
	if err != nil {
		return 0, err
	}
	if m == nil {
		return 0, errors.New("empty Telegram response")
	}
	return m.MessageId, nil
}
