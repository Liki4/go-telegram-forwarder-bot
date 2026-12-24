package antispam

import (
	"testing"

	"github.com/PaulSonOfLars/gotgbot/v2"
)

func TestEvaluateCombinesSignalsWithoutBlockingOrdinaryInquiries(t *testing.T) {
	msg := func(text string) Feature { return Extract(&gotgbot.Message{Text: text}) }
	hi, link, question := msg("你好呀😀"), msg("https://t.me/example"), msg("Docker 里面的 Redis 应该怎么配置？")
	contact := Extract(&gotgbot.Message{Contact: &gotgbot.Contact{PhoneNumber: "+12025550123"}})
	sticker := Extract(&gotgbot.Message{Sticker: &gotgbot.Sticker{}})
	emoji := Extract(&gotgbot.Message{Text: "💎💎💎💎", Entities: []gotgbot.MessageEntity{{Type: "custom_emoji"}, {Type: "custom_emoji"}, {Type: "custom_emoji"}, {Type: "custom_emoji"}}})
	channel := Extract(&gotgbot.Message{ForwardOrigin: gotgbot.MessageOriginChannel{Chat: gotgbot.Chat{Title: "频道"}}})
	for _, tc := range []struct {
		name    string
		in      Input
		block   bool
		isolate bool
	}{
		{"normal greeting", Input{Items: []Feature{hi}}, false, false},
		{"ordinary link", Input{Items: []Feature{link}}, false, false},
		{"emoji not sufficient", Input{Items: []Feature{emoji}}, false, false},
		{"technical support", Input{Items: []Feature{hi, question, link}, Bio: "博彩开户返佣"}, false, false},
		{"technical short question", Input{Items: []Feature{msg("项目还维护吗？")}, DisplayName: "博彩开户返佣"}, false, false},
		{"developer bio", Input{Items: []Feature{hi}, Bio: "Developer | https://github.com/example | @example"}, false, false},
		{"referring to ads", Input{Items: []Feature{msg("这个群里全是博彩开户返佣的广告，怎么处理？")}}, false, false},
		{"profile bait greeting", Input{Items: []Feature{hi}, DisplayName: "博 彩开\u200b户返佣"}, true, false},
		{"profile bait sticker", Input{Items: []Feature{sticker}, Bio: "长期出售 Telegram 账号"}, true, false},
		{"personal channel bait", Input{Items: []Feature{msg("方便聊聊吗？")}, Channel: "提供ＶＰＮ代理服务，欢迎订购"}, true, false},
		{"partial delivery would leak", Input{Items: []Feature{hi, link, contact}}, true, true},
		{"custom emoji sequence with link", Input{Items: []Feature{hi, emoji, sticker, link}}, true, true},
		{"query parameter not a question", Input{Items: []Feature{msg("博彩开户返佣 https://t.me/example?start=token")}}, true, false},
		{"low content commercial channel", Input{Items: []Feature{Extract(&gotgbot.Message{ForwardOrigin: gotgbot.MessageOriginChannel{Chat: gotgbot.Chat{Title: "博彩开户返佣"}}, Sticker: &gotgbot.Sticker{}})}}, true, false},
		{"only historical signals", Input{History: []Feature{emoji, link, contact}, Items: []Feature{msg("https://github.com/example")}}, false, false},
		{"multi vector campaign", Input{Items: []Feature{hi, link, emoji, sticker, contact}}, true, true},
		{"premium and forwarded channel", Input{Items: []Feature{emoji, channel, link}}, true, true},
		{"split across windows", Input{History: []Feature{hi, link}, Items: []Feature{emoji, contact}}, true, true},
		{"old spam does not block new content", Input{History: []Feature{link, emoji, contact}, Items: []Feature{question}}, false, false},
		{"trusted users unaffected by weak signals", Input{Items: []Feature{hi, link, contact}, Established: true}, false, false},
		{"confirmed template still catches established contact", Input{Items: []Feature{msg("测试内容")}, Established: true, KnownSpam: true}, true, true},
		{"obfuscated promotion", Input{Items: []Feature{msg("博\u200b彩 开户 返佣，联系 @promoExample")}}, true, false},
		{"off always off", Input{Items: []Feature{hi, link, contact}, Mode: "off", KnownSpam: true}, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.in.Mode == "" {
				tc.in.Mode = "strict"
			}
			v := Evaluate(tc.in)
			if v.BlockBatch != tc.block || v.Quarantine != tc.isolate || (tc.block && (!v.Risky || len(v.Reasons) == 0)) {
				t.Errorf("verdict=%+v want block=%t isolate=%t", v, tc.block, tc.isolate)
			}
		})
	}
}
