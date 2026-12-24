package antispam

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/PaulSonOfLars/gotgbot/v2"
)

func TestExtractTelegramEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, kind string
		message    gotgbot.Message
		contains   []string
		signals    []string
	}{
		{"masked caption", "photo", gotgbot.Message{Photo: []gotgbot.PhotoSize{{FileUniqueId: "picture"}}, Caption: "看这里", CaptionEntities: []gotgbot.MessageEntity{{Type: "text_link", Url: "https://T.ME/join?secret=private"}}}, []string{"看这里", "t.me"}, []string{"media", "link", "telegram_link"}},
		{"external quote", "text", gotgbot.Message{Text: "你好", Quote: &gotgbot.TextQuote{Text: "详见 ｈｔｔｐｓ：／／t.\u200bme/example"}, ExternalReply: &gotgbot.ExternalReplyInfo{}}, []string{"详见"}, []string{"link", "telegram_link", "quote"}},
		{"poll with invitation", "poll", gotgbot.Message{Poll: &gotgbot.Poll{Question: "选择套餐", Options: []gotgbot.PollOption{{Text: "月付"}, {Text: "t.me/example"}}}}, []string{"选择套餐", "月付"}, []string{"telegram_link"}},
		{"checklist with link", "checklist", gotgbot.Message{Checklist: &gotgbot.Checklist{Title: "新人任务", Tasks: []gotgbot.ChecklistTask{{Text: "签到"}, {Text: "领取", TextEntities: []gotgbot.MessageEntity{{Type: "text_link", Url: "https://shop.test/claim"}}}}}}, []string{"新人任务", "签到", "领取", "shop.test"}, []string{"link"}},
		{"channel origin", "text", gotgbot.Message{Text: "消息", ForwardOrigin: gotgbot.MessageOriginChannel{Chat: gotgbot.Chat{Title: "广告频道", Username: "promoChannel"}}}, []string{"广告频道", "promoChannel"}, []string{"forward", "channel_forward"}},
		{"linked inline button", "text", gotgbot.Message{Text: "开始", ViaBot: &gotgbot.User{}, ReplyMarkup: &gotgbot.InlineKeyboardMarkup{InlineKeyboard: [][]gotgbot.InlineKeyboardButton{{{Text: "加入", Url: "https://t.me/example"}}}}}, nil, []string{"buttons", "via_bot", "telegram_link"}},
		{"sticker", "sticker", gotgbot.Message{Sticker: &gotgbot.Sticker{SetName: "ExamplePack"}}, []string{"ExamplePack"}, []string{"media", "low_information"}},
		{"contact", "contact", gotgbot.Message{Contact: &gotgbot.Contact{PhoneNumber: "12345678"}}, nil, []string{"contact"}},
		{"username mixed with email", "text", gotgbot.Message{Text: "hello@example.com @helperbot"}, nil, []string{"mention", "email"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := Extract(&tc.message)
			if f.Kind != tc.kind {
				t.Fatalf("kind=%s want %s", f.Kind, tc.kind)
			}
			for _, s := range tc.signals {
				if !slices.Contains(f.Signals, s) {
					t.Errorf("missing signal %q: %+v", s, f)
				}
			}
			b, err := json.Marshal(f)
			if err != nil {
				t.Fatal(err)
			}
			for _, s := range tc.contains {
				if !strings.Contains(string(b), s) {
					t.Errorf("missing %q: %s", s, b)
				}
			}
		})
	}
}

func TestURLAndPhoneEntitiesUseUTF16OffsetsAndNeverExposePaths(t *testing.T) {
	m := &gotgbot.Message{Text: "😀example.com/secret 16/07/43/12", Entities: []gotgbot.MessageEntity{
		{Type: "url", Offset: 2, Length: 18}, {Type: "phone_number", Offset: 21, Length: 11},
		{Type: "url", Offset: -8, Length: 3}, {Type: "url", Offset: 3, Length: 1 << 62},
	}}
	f := Extract(m)
	if !slices.Contains(f.Domains, "example.com") || strings.Contains(f.Text, "secret") || strings.Contains(f.Text, "16/07") || !strings.HasPrefix(f.Text, "😀") {
		t.Fatalf("bad extraction: %+v", f)
	}
	if !Extract(&gotgbot.Message{Photo: []gotgbot.PhotoSize{{}}}).Has("media") {
		t.Fatal("a file ID is not required to recognize a photo")
	}
}

func TestCustomEmojiCountsUseTelegramEntitiesNotPremiumStatus(t *testing.T) {
	m := &gotgbot.Message{Text: "💎💎💎💎", From: &gotgbot.User{IsPremium: true}}
	if Extract(m).Risky {
		t.Fatal("ordinary emoji or premium flag treated as suspicious")
	}
	for i, id := range []string{"1", "2", "3", "2"} {
		m.Entities = append(m.Entities, gotgbot.MessageEntity{Type: "custom_emoji", Length: 2, Offset: int64(2 * i), CustomEmojiId: id})
	}
	f := Extract(m)
	if !f.Risky || f.CustomEmojiCount != 4 || f.UniqueEmojiCount != 3 || !slices.Contains(f.Signals, "custom_emoji_dense") {
		t.Fatalf("incomplete custom emoji evidence: %+v", f)
	}
	m.Text += " Docker 里面的 Redis 配置要怎么设置？"
	if slices.Contains(Extract(m).Signals, "custom_emoji_dense") {
		t.Fatal("long normal question with decoration classified as emoji spam")
	}
}

func TestClassifierInputPrivacyAndBounds(t *testing.T) {
	phone := "+1 (202) 555-0184"
	f := Extract(&gotgbot.Message{Text: "号码：" + phone + " / https://shop.test/path?password=secretQuery / secretEmail@example.com / @secretHandle", MessageId: 90876543, From: &gotgbot.User{Id: 90876544}})
	c := Extract(&gotgbot.Message{Contact: &gotgbot.Contact{PhoneNumber: phone, UserId: 90876545, FirstName: "secretName", Vcard: "secretCard"}})
	p := Extract(&gotgbot.Message{Photo: []gotgbot.PhotoSize{{FileUniqueId: "secretFile"}}})
	in := Input{Items: []Feature{f, c, p}, History: []Feature{f}, Bio: phone + " https://t.me/secretQuery", DisplayName: phone, Username: "normalUser", Channel: phone}
	b, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Fingerprints) != 1 {
		t.Fatal("missing photo fingerprint")
	}
	for _, s := range []string{"555-0184", "9087654", "secret", p.Fingerprints[0]} {
		if strings.Contains(string(b), s) {
			t.Errorf("classifier input leaked %q: %s", s, b)
		}
	}
	if !strings.Contains(string(b), "shop.test") || !strings.Contains(string(b), "normalUser") {
		t.Errorf("lost permitted evidence: %s", b)
	}
	long := Extract(&gotgbot.Message{Text: strings.Repeat("甲", 4000) + "博彩开户返佣"})
	if !strings.HasSuffix(long.Text, "博彩开户返佣") || !utf8.ValidString(long.Text) || utf8.RuneCountInString(long.Text) > 1024 {
		t.Errorf("lost tail or text budget exceeded: %d runes", utf8.RuneCountInString(long.Text))
	}
}

func TestFingerprintsCanonicalizeWithoutPoisoningCommonGreetings(t *testing.T) {
	for _, m := range []*gotgbot.Message{{Text: "你好"}, {Text: "hi"}, {Text: "💎💎💎"}, {Sticker: &gotgbot.Sticker{SetName: "Common", FileUniqueId: "popular"}}} {
		if len(Extract(m).Fingerprints) > 0 {
			t.Errorf("generic content has global fingerprint: %+v", m)
		}
	}
	a := Extract(&gotgbot.Message{Text: "长期提供全球各地高速ＶＰＮ代理服务欢迎订购需要的请联系本人"})
	b := Extract(&gotgbot.Message{Text: "长期提供全球各地高速v\u200b p N代理服务，欢迎订购需要的请联系本人！"})
	if len(a.Fingerprints) == 0 || !slices.Equal(a.Fingerprints, b.Fingerprints) {
		t.Errorf("distinct fingerprints for same campaign: %v %v", a.Fingerprints, b.Fingerprints)
	}
	for _, m := range []*gotgbot.Message{{Document: &gotgbot.Document{FileUniqueId: "document"}}, {Video: &gotgbot.Video{FileUniqueId: "video"}}, {Animation: &gotgbot.Animation{FileUniqueId: "animation"}}} {
		if len(Extract(m).Fingerprints) != 1 {
			t.Errorf("ignored %s file fingerprint", Extract(m).Kind)
		}
	}
}
