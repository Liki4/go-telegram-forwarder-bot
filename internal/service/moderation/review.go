package moderation

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"go-telegram-forwarder-bot/internal/config"
	"go-telegram-forwarder-bot/internal/models"
	"go-telegram-forwarder-bot/internal/service/adfilter"
	"go-telegram-forwarder-bot/internal/service/antispam"

	"github.com/PaulSonOfLars/gotgbot/v2"
)

func (e *Engine) restricted(p config.Protection, it item, f antispam.Feature) bool {
	// Re-evaluate at dispatch: the bot may have switched back from Verify Only
	// while waiting for verification. Rule also covers pre-upgrade mailboxes.
	if it.Rule != "" {
		return true
	}
	if it.Unscreened && e.cfg.AdFilter.Enabled {
		if deny, _ := antispam.LegacyRule(&it.Message); deny {
			return true
		}
	}
	if p.Mode == "off" {
		return false
	}
	r := p.Restrictions
	return r["links"] && f.Has("link") ||
		r["mentions"] && f.Has("mention") ||
		r["forwards"] && f.Has("forward") ||
		r["contacts"] && f.Kind == "contact" ||
		r["stickers"] && (f.Kind == "sticker" || f.Kind == "animation") ||
		r["media"] && f.Has("media") ||
		r["polls"] && (f.Kind == "poll" || f.Kind == "checklist")
}

type assessment struct {
	input antispam.Input
	deny  []bool
	risky bool
	hold  string
	retry bool
}

func (e *Engine) profile(ctx context.Context, s models.ModerationState, in *antispam.Input, m *gotgbot.Message) {
	in.DisplayName = strings.TrimSpace(m.From.FirstName + " " + m.From.LastName)
	in.Username = m.From.Username
	snap := e.profiles.Resolve(ctx, adfilter.BatchKey{BotID: s.BotID, UserID: s.UserID}, func(ctx context.Context) (string, error) {
		b := e.Bot(s.BotID)
		if b == nil {
			return "", errUnavailable
		}
		chat, err := b.GetChatWithContext(ctx, s.UserID, nil)
		if err != nil {
			var api *gotgbot.TelegramError
			if errors.As(err, &api) && api.Code == 429 {
				return "", &adfilter.ProfileLookupError{RetryAfter: 30 * time.Second}
			}
			return "", errUnavailable
		}
		if chat == nil || chat.Id != s.UserID || chat.Type != "private" {
			return "", errUnavailable
		}
		channel := ""
		if c := chat.PersonalChat; c != nil {
			channel = strings.TrimSpace(c.Title + " " + c.Username)
		}
		if channel == "" && chat.Bio == "" {
			return "", nil
		}
		raw, err := json.Marshal([2]string{chat.Bio, channel})
		return string(raw), err
	})
	if snap.Status == adfilter.ProfileStatusReady {
		var data [2]string
		if json.Unmarshal([]byte(snap.Bio), &data) == nil {
			in.Bio = data[0]
			in.Channel = data[1]
		}
	} else if snap.Status != adfilter.ProfileStatusEmpty {
		e.record(s, "profile_unavailable", snap.Status, 1)
	}
}

func (e *Engine) review(ctx context.Context, p config.Protection, s models.ModerationState, box mailbox, established bool) (assessment, error) {
	a := assessment{input: antispam.Input{Mode: p.Mode, Established: established}}
	in := &a.input
	var fingerprints []string
	for _, it := range box.Pending {
		f := antispam.Extract(&it.Message)
		deny := e.restricted(p, it, f)
		if deny {
			f.Signals = append(f.Signals, "delivery_restricted")
		}
		a.deny = append(a.deny, deny)
		a.risky = a.risky || f.Risky || deny
		in.Items = append(in.Items, f)
		fingerprints = append(fingerprints, f.Fingerprints...)
	}
	if p.Mode == "off" || box.Released {
		return a, nil
	}
	now := e.clock().UnixMilli()
	for _, prev := range box.History {
		if now-prev.At <= 10*minute {
			in.History = append(in.History, prev.Feature)
		}
	}
	if len(fingerprints) > 0 {
		var n int64
		if err := e.db.Model(&models.SpamFingerprint{}).Where("bot_id = ? AND digest IN ? AND expires > ?", s.BotID, fingerprints, now).Count(&n).Error; err != nil {
			return a, err
		}
		in.KnownSpam = n != 0
	}
	if p.Profile && (!established || a.risky) {
		e.profile(ctx, s, in, &box.Pending[len(box.Pending)-1].Message)
	}
	local := antispam.Evaluate(*in)
	a.risky = a.risky || local.Risky
	if local.BlockBatch || local.Quarantine || in.KnownSpam {
		a.hold = "local_spam"
		if len(local.Reasons) > 0 {
			a.hold = local.Reasons[0]
		}
		return a, nil
	}
	if !p.AI || established && !a.risky {
		return a, nil
	}
	raw, err := json.Marshal(in)
	if err != nil {
		return a, err
	}
	verdict := e.classify(ctx, s, raw)
	switch verdict {
	case "AD":
		a.hold = "model_ad"
	case "NORMAL", "SHADOW":
	case "UNCERTAIN":
		a.hold = "uncertain"
	default:
		if established && !a.risky {
			e.record(s, "degraded", "model_error", len(box.Pending))
		} else {
			a.hold = "model_error"
			a.retry = box.Attempts < 2
		}
	}
	return a, nil
}

// Failed calls are not votes. In shadow mode a decision result can never
// affect the primary path, including when the primary classifier is absent.
func (e *Engine) classify(ctx context.Context, s models.ModerationState, raw []byte) string {
	run := func(c adfilter.SessionClassifier, name string) string {
		v, err := c.Classify(ctx, raw)
		if err != nil {
			e.record(s, name, "error", 1)
			return "ERROR"
		}
		e.record(s, name, v.Verdict, 1)
		return v.Verdict
	}
	if e.decision != nil {
		v := run(e.decision, "decision")
		if !e.cfg.AntiSpam.Decision.Shadow {
			if e.llm == nil || v == "NORMAL" || v == "AD" {
				return v
			}
		}
	}
	if e.llm != nil {
		return run(e.llm, "llm")
	}
	if e.decision != nil && e.cfg.AntiSpam.Decision.Shadow {
		return "SHADOW"
	}
	return "ERROR"
}
