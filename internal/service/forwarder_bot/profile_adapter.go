package forwarder_bot

import (
	"context"
	"errors"
	"strings"
	"time"

	"go-telegram-forwarder-bot/internal/service/adfilter"

	"github.com/PaulSonOfLars/gotgbot/v2"
)

// profileChatGetter is the subset of *gotgbot.Bot needed for profile bio
// lookups. It is an interface so tests can supply a fake.
type profileChatGetter interface {
	GetChatWithContext(ctx context.Context, chatId int64, opts *gotgbot.GetChatOpts) (*gotgbot.ChatFullInfo, error)
}

// hasMedia reports whether the message contains (or likely contains) media.
// It is deliberately conservative: nil messages, empty text with a caption,
// and every known media field count as media, so text-only profile-bait
// candidates are never misclassified. A message with both text and media
// still counts as media and is not a profile candidate.
func hasMedia(m *gotgbot.Message) bool {
	if m == nil {
		return true
	}
	if m.Text == "" {
		return true
	}
	if m.Caption != "" {
		return true
	}
	if len(m.Photo) > 0 {
		return true
	}
	return m.Animation != nil ||
		m.Audio != nil ||
		m.Document != nil ||
		m.Sticker != nil ||
		m.Video != nil ||
		m.VideoNote != nil ||
		m.Voice != nil ||
		m.Contact != nil ||
		m.Location != nil ||
		m.Venue != nil ||
		m.Poll != nil ||
		m.Dice != nil ||
		m.Game != nil ||
		m.PaidMedia != nil ||
		m.Story != nil
}

// defaultProfileRetryAfter is the fallback wait used when a 429 response
// lacks a usable retry_after value.
const defaultProfileRetryAfter = 30 * time.Second

// profileMetadata builds an immutable sender snapshot for the message along
// with a lazy bio loader. No API call is made until the loader is invoked.
// Ineligible messages (nil message/from, non-private chat, chat/sender id
// mismatch, sender on behalf of a chat, or nonpositive ids) return a zero
// snapshot, the media flag, and a nil loader. With a nil getter, an eligible
// snapshot is retained with a nil loader.
func profileMetadata(m *gotgbot.Message, getter profileChatGetter) (adfilter.SenderSnapshot, bool, adfilter.ProfileLoader) {
	media := hasMedia(m)

	if m == nil || m.From == nil {
		return adfilter.SenderSnapshot{}, media, nil
	}

	from := m.From
	chat := m.Chat
	eligible := chat.Type == "private" &&
		chat.Id == from.Id &&
		m.SenderChat == nil &&
		chat.Id > 0

	if !eligible {
		return adfilter.SenderSnapshot{}, media, nil
	}

	// Capture scalars only; the SDK Message must not be retained.
	displayName := strings.TrimSpace(from.FirstName + " " + from.LastName)
	username := from.Username
	chatID := chat.Id

	snap := adfilter.SenderSnapshot{
		DisplayName: displayName,
		Username:    username,
		Eligible:    true,
	}

	// A nil getter means no bio fetch is possible: the snapshot is still
	// returned, but no loader is created and the API is never queried.
	if getter == nil {
		return snap, media, nil
	}

	loader := func(ctx context.Context) (string, error) {
		info, err := getter.GetChatWithContext(ctx, chatID, nil)
		if err != nil {
			return "", profileLookupError(err)
		}
		if info == nil || info.Type != "private" || info.Id != chatID {
			return "", &adfilter.ProfileLookupError{
				Err: errors.New("invalid chat info for profile lookup"),
			}
		}
		return info.Bio, nil
	}

	return snap, media, loader
}

// profileLookupError wraps a bio fetch failure, deriving retry guidance from
// a Telegram 429 response. The wrapper's Error() stays a fixed safe string
// so raw upstream errors never leak.
func profileLookupError(err error) error {
	ple := &adfilter.ProfileLookupError{Err: err}

	var te *gotgbot.TelegramError
	if errors.As(err, &te) && te.Code == 429 {
		ple.RetryAfter = defaultProfileRetryAfter
		if te.ResponseParams != nil && te.ResponseParams.RetryAfter > 0 {
			secs := te.ResponseParams.RetryAfter
			// Guard against duration overflow for malformed values.
			const maxDurationSecs = int64((^uint64(0) >> 1) / uint64(time.Second))
			if secs <= maxDurationSecs {
				ple.RetryAfter = time.Duration(secs) * time.Second
			}
		}
	}

	return ple
}
