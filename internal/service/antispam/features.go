// Package antispam extracts local evidence without downloading media or
// contacting Telegram. A missing caption is not an affirmative safety verdict.
package antispam

import (
	"crypto/sha256"
	"encoding/hex"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/PaulSonOfLars/gotgbot/v2"
	"golang.org/x/text/unicode/norm"
)

// Feature is a bounded, model-facing description. Fingerprints are local
// matching keys, not evidence to send to classifiers. Signals contain codes only.
type Feature struct {
	Kind             string   `json:"kind"`
	Text             string   `json:"text,omitempty"`
	Signals          []string `json:"signals,omitempty"`
	Domains          []string `json:"domains,omitempty"`
	Quote            string   `json:"quote,omitempty"`
	Origin           string   `json:"origin,omitempty"`
	StickerSet       string   `json:"sticker_set,omitempty"`
	CustomEmojiCount int      `json:"custom_emoji_count,omitempty"`
	UniqueEmojiCount int      `json:"unique_emoji_count,omitempty"`
	Fingerprints     []string `json:"-"`
	Risky            bool     `json:"-"`
}

func (f *Feature) signal(code string) {
	if !slices.Contains(f.Signals, code) {
		f.Signals = append(f.Signals, code)
	}
}

// Has also works on features restored from short-term history.
func (f Feature) Has(code string) bool { return slices.Contains(f.Signals, code) }

var (
	linkRE   = regexp.MustCompile(`(?i)(?:https?://|tg://|www\.|(?:t\.me|telegram\.me)/)[^\s<>"，。！？、]+`)
	emailRE  = regexp.MustCompile(`(?i)[a-z0-9._%+\-]+@[a-z0-9.\-]+\.[a-z]{2,}`)
	handleRE = regexp.MustCompile(`@[A-Za-z0-9_]{1,32}`)
	phoneRE  = regexp.MustCompile(`\+?[0-9](?:[ \t().-]*[0-9]){6,}`)
)

func normalize(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, norm.NFKC.String(s))
	return strings.Join(strings.Fields(s), " ")
}

// Compact is only for lexical matching, never for message delivery.
func compact(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsNumber(r) {
			return unicode.ToLower(r)
		}
		return -1
	}, s)
}

func clip(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	r := []rune(s)
	if len(r) <= limit {
		return s
	}
	// Promotions and contact information often follow an innocuous prefix.
	return string(r[:limit/2]) + "…" + string(r[len(r)-limit/2+1:])
}

func redact(text string, limit int) string {
	s := linkRE.ReplaceAllString(text, "[link]")
	s = emailRE.ReplaceAllString(s, "[email]")
	s = handleRE.ReplaceAllString(s, "[handle]")
	return clip(phoneRE.ReplaceAllString(s, "[phone]"), limit)
}

func (f *Feature) link(raw string) {
	f.signal("link")
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return
	}
	host := strings.TrimPrefix(strings.ToLower(strings.TrimSuffix(u.Hostname(), ".")), "www.")
	if u.Scheme == "tg" || host == "t.me" || host == "telegram.me" || strings.HasSuffix(host, ".t.me") {
		f.signal("telegram_link")
	}
	if (u.Scheme == "http" || u.Scheme == "https") && strings.Contains(host, ".") && len(host) <= 128 && len(f.Domains) < 6 && !slices.Contains(f.Domains, host) {
		f.Domains = append(f.Domains, redact(host, 128))
	}
}

// Only exact material that is specific enough for a human-confirmed spam
// report gets a reusable key. Do not poison popular stickers or greetings.
func (f *Feature) fingerprint(kind, value string) {
	if value == "" {
		return
	}
	sum := sha256.Sum256([]byte(value))
	f.Fingerprints = append(f.Fingerprints, kind+":"+hex.EncodeToString(sum[:]))
}

func messageKind(m *gotgbot.Message) (kind, file string) {
	switch {
	case m.Animation != nil:
		return "animation", m.Animation.FileUniqueId // SDK also sets Document
	case m.Sticker != nil:
		return "sticker", ""
	case len(m.Photo) > 0:
		return "photo", m.Photo[len(m.Photo)-1].FileUniqueId
	case m.Video != nil:
		return "video", m.Video.FileUniqueId
	case m.Audio != nil:
		return "audio", m.Audio.FileUniqueId
	case m.VideoNote != nil:
		return "video_note", m.VideoNote.FileUniqueId
	case m.Voice != nil:
		return "voice", m.Voice.FileUniqueId
	case m.Document != nil:
		return "document", m.Document.FileUniqueId
	case m.Contact != nil:
		return "contact", ""
	case m.Poll != nil:
		return "poll", ""
	case m.Checklist != nil:
		return "checklist", ""
	case m.Venue != nil:
		return "venue", ""
	case m.Location != nil:
		return "location", ""
	case m.PaidMedia != nil:
		return "paid_media", ""
	case m.Dice != nil:
		return "dice", ""
	case m.Game != nil:
		return "game", ""
	case m.Story != nil:
		return "story", ""
	case m.Invoice != nil:
		return "invoice", ""
	case m.Text != "":
		return "text", ""
	default:
		return "unknown", ""
	}
}

// Extract examines the entire message before clipping the model input. In
// particular, Telegram link targets need not appear in the rendered text.
func Extract(m *gotgbot.Message) Feature {
	if m == nil {
		return Feature{Kind: "unknown", Risky: true}
	}
	kind, file := messageKind(m)
	f := Feature{Kind: kind}
	switch kind {
	case "photo", "video", "audio", "animation", "sticker", "voice", "video_note", "document", "paid_media", "story":
		f.signal("media")
	}
	f.fingerprint("file", file)
	if m.Sticker != nil {
		f.StickerSet = redact(normalize(m.Sticker.SetName), 96)
	}
	if m.Contact != nil {
		f.signal("contact") // never copy the vCard, name, or number
	}
	if m.ViaBot != nil {
		f.signal("via_bot")
	}
	if m.MediaGroupId != "" {
		f.signal("album")
	}
	if m.ForwardOrigin != nil {
		f.signal("forward")
		origin := m.ForwardOrigin.MergeMessageOrigin()
		chat := origin.Chat
		if chat == nil {
			chat = origin.SenderChat
		}
		if chat != nil {
			if origin.Type == "channel" || chat.Type == "channel" {
				f.signal("channel_forward")
			}
			f.Origin = redact(normalize(chat.Title+" "+chat.Username), 128)
		}
	}
	if m.LinkPreviewOptions != nil && m.LinkPreviewOptions.Url != "" {
		f.link(m.LinkPreviewOptions.Url)
	}
	if m.ReplyMarkup != nil {
		f.signal("buttons")
		for _, row := range m.ReplyMarkup.InlineKeyboard {
			for _, button := range row {
				if button.Url != "" {
					f.link(button.Url)
				}
				if button.WebApp != nil {
					f.link(button.WebApp.Url)
				}
				if button.LoginUrl != nil {
					f.link(button.LoginUrl.Url)
				}
			}
		}
	}
	seen := map[string]bool{}
	if m.Quote != nil {
		f.signal("quote")
		f.Quote = redact(f.scan(m.Quote.Text, m.Quote.Entities, seen), 160)
	}
	var parts []string
	var original strings.Builder
	add := func(text string, entities []gotgbot.MessageEntity) {
		original.WriteString(text)
		if s := f.scan(text, entities, seen); s != "" {
			parts = append(parts, s)
		}
	}
	add(m.Text, m.Entities)
	add(m.Caption, m.CaptionEntities)
	if p := m.Poll; p != nil {
		add(p.Question, p.QuestionEntities)
		for _, opt := range p.Options {
			add(opt.Text, opt.TextEntities)
		}
		add(p.Explanation, p.ExplanationEntities)
	}
	if c := m.Checklist; c != nil {
		add(c.Title, c.TitleEntities)
		for _, task := range c.Tasks {
			add(task.Text, task.TextEntities)
		}
	}
	body := strings.Join(parts, "\n")
	f.Text = redact(body, 1024)
	f.UniqueEmojiCount = len(seen)
	if f.CustomEmojiCount >= 4 && f.CustomEmojiCount*2 >= utf8.RuneCountInString(body) {
		f.signal("custom_emoji_dense")
	}
	f.classifyText(body)
	if key := compact(normalize(original.String())); !f.Has("low_information") && utf8.RuneCountInString(key) >= 24 {
		f.fingerprint("text", key)
	}
	return f
}

// Match Telegram entities before Unicode normalization; offsets are measured
// in UTF-16 units. Even bare URLs (which have no Entity.Url) can contain secrets.
func (f *Feature) scan(text string, entities []gotgbot.MessageEntity, seen map[string]bool) string {
	var units []uint16
	for _, e := range entities {
		switch e.Type {
		case "text_link":
			f.link(e.Url)
		case "mention", "text_mention":
			f.signal("mention")
		case "url", "email", "phone_number":
			if units == nil {
				units = utf16.Encode([]rune(text))
			}
			if e.Type == "url" {
				f.signal("link")
			} else if e.Type == "phone_number" {
				f.signal("phone")
			} else {
				f.signal("email")
			}
			if e.Offset < 0 || e.Length <= 0 || e.Offset > int64(len(units))-e.Length {
				continue
			}
			span := units[e.Offset : e.Offset+e.Length]
			if e.Type == "url" {
				f.link(string(utf16.Decode(span)))
			}
			for i := range span {
				span[i] = ' '
			}
		case "custom_emoji":
			f.CustomEmojiCount++
			if e.CustomEmojiId != "" {
				seen[e.CustomEmojiId] = true
			}
		}
	}
	if units != nil {
		text = string(utf16.Decode(units))
	}
	s := normalize(text)
	for _, match := range linkRE.FindAllString(s, -1) {
		f.link(match)
	}
	if emailRE.MatchString(s) {
		f.signal("email")
	}
	if handleRE.MatchString(emailRE.ReplaceAllString(s, "")) {
		f.signal("mention")
	}
	if phoneRE.MatchString(s) {
		f.signal("phone")
	}
	return s
}
