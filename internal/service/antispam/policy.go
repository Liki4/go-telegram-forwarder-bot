package antispam

import (
	"encoding/json"
	"regexp"
	"slices"
	"strings"
)

// Input contains one visitor's pending batch and recent evidence for this bot.
// The caller controls whether the profile may be fetched/used at all.
type Input struct {
	Items       []Feature `json:"items"`
	History     []Feature `json:"history,omitempty"`
	DisplayName string    `json:"display_name,omitempty"`
	Username    string    `json:"username,omitempty"`
	Bio         string    `json:"bio,omitempty"`
	Channel     string    `json:"channel,omitempty"`
	Established bool      `json:"established"`
	Mode        string    `json:"-"`
	KnownSpam   bool      `json:"-"`
}

// MarshalJSON is the external classifier boundary. Keep contact details out
// of profile evidence just as for message text; do not mutate local evidence.
func (in Input) MarshalJSON() ([]byte, error) {
	type wire Input
	in.DisplayName = redact(normalize(in.DisplayName), 128)
	in.Username = redact(normalize(in.Username), 64)
	in.Bio = redact(normalize(in.Bio), 512)
	in.Channel = redact(normalize(in.Channel), 128)
	return json.Marshal(wire(in))
}

type Verdict struct {
	BlockBatch bool
	Quarantine bool
	Risky      bool
	Reasons    []string
}

// A short question is not a greeting. Only apply commercial profile evidence
// as a standalone block to clearly low-information messages.
var (
	greetingRE = regexp.MustCompile(`^(?:你[好嚎]|您好|哈[喽啰罗]|嗨|在不在|[有在]人?在?[吗嘛么]|[哥姐亲老板]+|打扰一下|方便[聊说][聊话][吗嘛么]?|hi|hey|hello|[啊呀哈呢哦]+)+$`)
	// Match offers, not merely an industry name (e.g. VPN or USDT).
	offerRE = regexp.MustCompile(strings.Join([]string{
		`(?:博彩|赌[场博]|棋牌|彩票|体育下注|投注|真人视讯|娱乐城).{0,8}(?:开户|返佣|返水|彩金|下注|充值|招代理)`,
		`(?:出售|收购|买卖|批发|代售|售卖|低价卖)(?:telegram|tg|电报)?(?:频道|账号|帐号|群组|成品号|会员|飞机号|粉丝|流量|vpn|代理节点)`,
		`(?:频道|账号|群组|成品号|飞机号)(?:出售|收购|买卖|批发)`,
		`(?:提供|销售|低价|购买|特价|出售).{0,8}(?:vpn|翻墙|机场|群发机器人|群发软件|代理节点)`,
		`(?:兼职|刷单|投资|理财|日赚|日结).{0,8}(?:返利|躺赚|日入|保本|稳赚|招募|高收益)`,
		`(?:同城|上门)(?:约炮|约妹|成人服务|裸聊)`,
		`(?:sell(?:ing)?|buy(?:ing)?)(?:telegram|tg)(?:accounts?|channels?|groups?)`,
	}, "|"))
	placeholders = strings.NewReplacer("[link]", "", "[email]", "", "[phone]", "", "[handle]", "")
	inquiryRE    = regexp.MustCompile(`请问|怎么|如何|怎么办|什么原因|有问题|报错|投诉|举报|被骗|垃圾消息|广告骚扰|howto|reportspam`)
)

func promotional(text string) bool { return offerRE.MatchString(compact(normalize(text))) }

func (f *Feature) classifyText(body string) {
	// Placeholder strings for redacted contacts are not substantive content.
	remainder := compact(placeholders.Replace(f.Text))
	switch {
	case remainder == "" || greetingRE.MatchString(remainder):
		f.signal("low_information")
	case inquiryRE.MatchString(remainder) || strings.Contains(f.Text, "?"):
		f.signal("inquiry")
	case promotional(body):
		f.signal("commercial_offer")
	}
	if f.Has("channel_forward") && promotional(f.Origin) {
		f.signal("promotional_origin")
	}
	f.Risky = f.Kind == "unknown" || f.Kind == "poll" || f.Kind == "checklist" || f.Has("media") && f.Has("low_information")
	for _, code := range []string{"link", "mention", "contact", "phone", "email", "via_bot", "buttons", "channel_forward", "custom_emoji_dense", "commercial_offer"} {
		if f.Has(code) {
			f.Risky = true
			break
		}
	}
}

func reject(reason string, quarantine bool) Verdict {
	return Verdict{BlockBatch: true, Quarantine: quarantine, Risky: true, Reasons: []string{reason}}
}

// Evaluate does not implement per-message delivery restrictions. An item
// forbidden by those rules still belongs here until the batch is judged.
func Evaluate(in Input) Verdict {
	if in.Mode == "off" || len(in.Items) == 0 {
		return Verdict{}
	}
	if in.KnownSpam {
		return reject("confirmed_fingerprint", true)
	}

	var v Verdict
	lowOnly := true
	var inquiry, offer, promotionalOrigin bool
	var link, contact, dense, channel, telegram bool
	var restrictedInvite, decoration bool
	collect := func(f Feature) {
		restrictedInvite = restrictedInvite || f.Has("delivery_restricted") && (f.Has("telegram_link") || f.Has("mention"))
		decoration = decoration || f.Kind == "sticker" || f.Kind == "animation" || f.Has("custom_emoji_dense")
		link = link || f.Has("link") || f.Has("mention")
		telegram = telegram || f.Has("telegram_link") || f.Has("mention")
		contact = contact || f.Kind == "contact"
		dense = dense || f.Has("custom_emoji_dense")
		channel = channel || f.Has("channel_forward")
	}
	for _, f := range in.Items {
		collect(f)
		lowOnly = lowOnly && f.Has("low_information")
		inquiry = inquiry || f.Has("inquiry")
		offer = offer || f.Has("commercial_offer")
		promotionalOrigin = promotionalOrigin || f.Has("promotional_origin")
		if f.Risky {
			v.Risky = true
			for _, s := range f.Signals {
				if s != "low_information" && !slices.Contains(v.Reasons, s) {
					v.Reasons = append(v.Reasons, s)
				}
			}
		}
	}
	if offer && !inquiry && (link || contact) {
		return reject("commercial_redirection", false)
	}
	if !in.Established && !inquiry {
		if lowOnly && promotionalOrigin {
			return reject("channel_promotion", false)
		}
		if lowOnly && promotional(in.DisplayName+" "+in.Username+" "+in.Bio+" "+in.Channel) {
			return reject("profile_bait", false)
		}
		// A recent redirection helps interpret a new contact card, but old
		// signals must never condemn an unrelated follow-up by themselves.
		if contact || dense || telegram || channel || decoration && in.Mode == "strict" {
			for _, f := range in.History {
				collect(f)
			}
			if in.Mode == "strict" && lowOnly && decoration && (restrictedInvite || telegram && len(in.Items) >= 3) {
				return reject("restricted_invite_campaign", true)
			}
			if lowOnly && contact && link || dense && (contact || telegram || channel && link) {
				return reject("multi_message_promotion", true)
			}
		}
	}
	return v
}
