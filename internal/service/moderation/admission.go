package moderation

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"sync"
	"time"

	"go-telegram-forwarder-bot/internal/config"
	"go-telegram-forwarder-bot/internal/models"
	"go-telegram-forwarder-bot/internal/service/adfilter"
	"go-telegram-forwarder-bot/internal/service/antispam"

	"github.com/PaulSonOfLars/gotgbot/v2"
	"github.com/google/uuid"
)

// Bound admission work before database, decryption and profile lookups. Edits
// still need to invalidate a previously accepted snapshot even during a burst.
type ingressBudget struct {
	sync.Mutex
	until time.Time
	hits  map[adfilter.BatchKey]int
}

func (e *Engine) admitAttempt(id uuid.UUID, uid int64) bool {
	b := &e.ingress
	b.Lock()
	defer b.Unlock()
	now := e.clock()
	if !now.Before(b.until) {
		b.until = now.Add(10 * time.Second)
		b.hits = make(map[adfilter.BatchKey]int)
	}
	k := adfilter.BatchKey{BotID: id, UserID: uid}
	if b.hits[k] >= 32 || b.hits[k] == 0 && len(b.hits) >= 32768 {
		return false
	}
	b.hits[k]++
	return true
}

// Start handles the private /start command without ever queueing it as content.
func (e *Engine) Start(ctx context.Context, id uuid.UUID, m *gotgbot.Message) error {
	if m.From == nil || m.Chat.Type != "private" || m.Chat.Id != m.From.Id || m.SenderChat != nil {
		return nil
	}
	uid := m.From.Id
	if !e.admitAttempt(id, uid) {
		return nil
	}
	if blocked, err := e.blacklisted(id, uid); blocked || err != nil {
		return err
	}
	p, err := e.policy(id)
	if err != nil {
		return err
	}
	n, err := e.admit(id, uid, item{}, p, false)
	if err != nil || n == nil {
		return err
	}
	return e.prompt(ctx, id, uid, n)
}

// Receive is shared by ordinary messages and mapped guest replies. A restricted
// item is ineligible for delivery, not invisible to the rest of its batch.
func (e *Engine) Receive(ctx context.Context, id uuid.UUID, m *gotgbot.Message, targets []int64, edit bool) error {
	if m == nil || m.From == nil || m.From.Id <= 0 || m.MessageId <= 0 {
		return nil
	}
	uid := m.From.Id
	if !edit && !e.admitAttempt(id, uid) {
		return nil
	}
	blocked, err := e.blacklisted(id, uid)
	if blocked || err != nil {
		return err
	}
	p, err := e.policy(id)
	if err != nil {
		return err
	}
	if p.Verification != "off" && (m.Chat.Type != "private" || m.Chat.Id != uid || m.SenderChat != nil) {
		return nil
	}
	var rule string
	if p.Mode != config.VerifyOnly && e.cfg.AdFilter.Enabled {
		_, rule = antispam.LegacyRule(m)
	}
	// Don't let a user's non-private traffic share a private verification grant.
	if m.Chat.Id != uid || m.Chat.Type != "private" || m.SenderChat != nil {
		if !edit && p.Mode == "off" && rule == "" {
			return e.deliver(ctx, id, item{Message: *m, Targets: targets, ReplyID: replyID(m)}, false)
		}
		return nil
	}
	in := item{Message: *m, Rule: rule, Targets: targets, ReplyID: replyID(m), Unscreened: p.Mode == config.VerifyOnly}
	in.Message.ReplyToMessage = nil // don't persist another user's message
	notice, err := e.admit(id, uid, in, p, edit)
	if errors.Is(err, errStale) {
		notice, err = e.admit(id, uid, in, p, edit)
	}
	if err != nil || notice == nil {
		return err
	}
	return e.prompt(ctx, id, uid, notice)
}

func (e *Engine) prompt(ctx context.Context, id uuid.UUID, uid int64, notice *notice) error {
	b := e.Bot(id)
	if b == nil {
		return errUnavailable
	}
	call, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	_, err := b.SendMessageWithContext(call, uid, notice.text, notice.opts)
	if err != nil {
		return errors.New("moderation: could not send admission notice")
	}
	return nil
}

func replyID(m *gotgbot.Message) int64 {
	if m.ReplyToMessage != nil {
		return m.ReplyToMessage.MessageId
	}
	return 0
}

type notice struct {
	text string
	opts *gotgbot.SendMessageOpts
}

func (e *Engine) challenge(s models.ModerationState) *notice {
	if e.protocol != nil {
		request := e.protocol.Request(s.Session, time.UnixMilli(s.Expires))
		url := e.cfg.AntiSpam.Verification.URL + "/#request=" + request
		button := gotgbot.KeyboardButton{Text: "点击验证 · Verify", WebApp: &gotgbot.WebAppInfo{Url: url}}
		return &notice{
			text: "🛡️ 请点击输入框旁的验证键盘完成验证。验证期间已暂存的消息无需重发。\nTap Verify on the chat keyboard. No need to resend queued messages.",
			opts: &gotgbot.SendMessageOpts{ReplyMarkup: gotgbot.ReplyKeyboardMarkup{Keyboard: [][]gotgbot.KeyboardButton{{button}}, ResizeKeyboard: true}},
		}
	}
	session := s.Session
	url := strings.TrimRight(e.cfg.AntiSpam.Turnstile.PublicURL, "/") + "/verify?s=" + session
	button := gotgbot.InlineKeyboardButton{Text: "点击验证 · Verify", WebApp: &gotgbot.WebAppInfo{Url: url}}
	return &notice{
		text: "🛡️ 首次联系请完成人机验证，验证期间已暂存的消息无需重发。\nPlease verify to continue. No need to resend queued messages.",
		opts: &gotgbot.SendMessageOpts{ReplyMarkup: gotgbot.InlineKeyboardMarkup{InlineKeyboard: [][]gotgbot.InlineKeyboardButton{{button}}}},
	}
}

func needsCheck(p config.Protection, s models.ModerationState, established, risky bool, now int64) bool {
	if p.Verification == "off" || s.VerifiedUntil > now {
		return false
	}
	return s.Forced || (!established && (p.Verification == "required" || risky))
}

func (e *Engine) admit(id uuid.UUID, uid int64, in item, p config.Protection, edit bool) (*notice, error) {
	mu := e.lock(uid)
	mu.Lock()
	defer mu.Unlock()
	now := e.clock().UnixMilli()
	s, box, err := e.load(id, uid)
	if err != nil {
		return nil, err
	}
	if s.Held && !edit {
		return nil, nil
	}
	// Operator approval never applies to a changed batch.
	box.Released = false
	if s.Version == 0 {
		if edit {
			return nil, nil
		}
		var n int64
		if err = e.db.Model(&models.ModerationState{}).Where("bot_id = ? AND (due > 0 OR session <> '' OR held = ?)", id, true).Count(&n).Error; err != nil {
			return nil, err
		}
		if n >= 4096 {
			return nil, errors.New("moderation: bot queue full")
		}
	}
	index := -1
	for i, old := range box.Pending {
		if old.Message.MessageId == in.Message.MessageId {
			index = i
			break
		}
	}
	start := in.Message.MessageId == 0
	if start {
		if s.Session != "" && now-s.Prompted < minute {
			return nil, nil
		}
	} else if edit {
		if index < 0 || box.Pending[index].Message.EditDate > in.Message.EditDate {
			return nil, nil
		}
		in.ReplyID = box.Pending[index].ReplyID
		in.Targets = box.Pending[index].Targets
		box.Pending[index] = in
	} else {
		if index >= 0 {
			return nil, nil
		}
		for _, old := range box.History {
			if old.ID == in.Message.MessageId {
				return nil, nil
			}
		}
		if len(box.Pending) == 0 {
			box.Started = now
		}
		box.Pending = append(box.Pending, in)
		sort.Slice(box.Pending, func(i, j int) bool { return box.Pending[i].Message.MessageId < box.Pending[j].Message.MessageId })
	}
	established, err := e.established(id, uid)
	if err != nil {
		return nil, err
	}
	established = established || s.Trusted
	risky := !start && p.Mode != config.VerifyOnly && (in.Rule != "" || antispam.Extract(&in.Message).Risky)
	gated := s.Session != "" || needsCheck(p, s, established, risky, now)
	if start && !gated {
		n := &notice{text: "请直接发送你的消息。\nSend your message here."}
		if e.protocol != nil {
			n.opts = &gotgbot.SendMessageOpts{ReplyMarkup: gotgbot.ReplyKeyboardRemove{RemoveKeyboard: true}}
		}
		return n, nil
	}
	limit := 32
	if gated {
		limit = 10
	}
	data, err := json.Marshal(box.Pending)
	if err != nil {
		return nil, err
	}
	if len(box.Pending) > limit || len(data) > maxBytes {
		// An oversized edit must invalidate the old snapshot, never forward it.
		if edit {
			box.Pending = append(box.Pending[:index], box.Pending[index+1:]...)
		} else {
			for i, it := range box.Pending {
				if it.Message.MessageId == in.Message.MessageId {
					box.Pending = append(box.Pending[:i], box.Pending[i+1:]...)
					break
				}
			}
		}
		if !edit && s.Session != "" && now-s.Prompted >= minute {
			s.Prompted = now
			n := e.challenge(s)
			n.text = "Pending limit reached. This message was not queued.\n" + n.text
			return n, e.save(&s, box)
		}
		if s.Reason == "limit" && !edit {
			return nil, nil
		}
		s.Reason = "limit"
		if err = e.save(&s, box); err != nil {
			return nil, err
		}
		return &notice{text: "This message exceeds the pending limit and was not queued. Please retry later."}, nil
	}
	if s.Held {
		return nil, e.save(&s, box)
	}
	var n *notice
	if gated {
		if s.Session == "" {
			s.Session = uuid.NewString()
			s.Expires = now + 10*minute
			e.record(s, "challenge", "", 1)
		}
		s.Due = 0
		s.PayloadUntil = s.Expires
		if s.Prompted == 0 || now-s.Prompted >= minute {
			s.Prompted = now
			n = e.challenge(s)
		}
	} else {
		s.Due = min(now+2000, box.Started+6000)
		s.PayloadUntil = now + day
		if p.Mode == config.VerifyOnly || p.Mode == "off" || established && !risky && len(box.Pending) == 1 {
			s.Due = now
		}
	}
	return n, e.save(&s, box)
}

func (e *Engine) session(nonce string) (models.ModerationState, error) {
	var s models.ModerationState
	if e.protocol != nil || nonce == "" {
		return s, errSession
	}
	r := e.db.Select("bot_id", "user_id", "version").Where("session = ? AND expires > ?", nonce, e.clock().UnixMilli()).Limit(1).Find(&s)
	if r.Error != nil || r.RowsAffected != 1 {
		return s, errSession
	}
	return s, nil
}

func (e *Engine) Lookup(nonce string) (string, int64, error) {
	s, err := e.session(nonce)
	if err != nil {
		return "", 0, err
	}
	b := e.Bot(s.BotID)
	if b == nil {
		return "", 0, errUnavailable
	}
	return b.Token, s.UserID, nil
}

// Consume only advances the admission gate. The worker must still review and
// recheck the blacklist; this endpoint never delivers Telegram messages.
func (e *Engine) Consume(nonce string) error {
	s, err := e.session(nonce)
	if err != nil {
		return err
	}
	return e.redeem(s.BotID, s.UserID, nonce)
}

// HandleReceipt trusts the actual Telegram update for identity, never the
// browser's button text, payload fields, or a client-supplied Telegram ID.
func (e *Engine) HandleReceipt(ctx context.Context, id uuid.UUID, m *gotgbot.Message) error {
	if e.protocol == nil || m == nil || m.WebAppData == nil || m.From == nil || m.From.IsBot || m.From.Id <= 0 || m.Chat.Type != "private" || m.Chat.Id != m.From.Id || m.SenderChat != nil || m.EditDate != 0 {
		return nil
	}
	nonce, ok := e.protocol.VerifyReceipt(m.WebAppData.Data, e.clock())
	if !ok {
		return nil
	}
	err := e.redeem(id, m.From.Id, nonce)
	if errors.Is(err, errSession) {
		return nil
	}
	if err != nil {
		return err
	}
	return e.prompt(ctx, id, m.From.Id, &notice{
		text: "✅ 验证成功。已暂存的消息无需重发。\nVerified. No need to resend queued messages.",
		opts: &gotgbot.SendMessageOpts{ReplyMarkup: gotgbot.ReplyKeyboardRemove{RemoveKeyboard: true}},
	})
}

func (e *Engine) redeem(id uuid.UUID, uid int64, nonce string) error {
	mu := e.lock(uid)
	mu.Lock()
	defer mu.Unlock()
	s, box, err := e.load(id, uid)
	if err != nil {
		return err
	}
	if s.Session != nonce || s.Expires <= e.clock().UnixMilli() {
		return errSession
	}
	if blocked, err := e.blacklisted(id, uid); err != nil {
		return err
	} else if blocked {
		return errSession
	}
	p, err := e.policy(id)
	if err != nil {
		return err
	}
	now := e.clock().UnixMilli()
	if s.Expires <= now {
		return errSession
	}
	s.Session = ""
	s.Expires = 0
	s.Prompted = 0
	s.Forced = false
	s.VerifiedUntil = now + 90*day
	if len(box.Pending) > 0 {
		s.Due = now
		if p.Mode != config.VerifyOnly {
			s.Due += 2000
		}
		s.PayloadUntil = now + day
		box.Started = now
	}
	if err = e.save(&s, box); err != nil {
		if errors.Is(err, errStale) {
			return errSession
		}
		return err
	}
	backend := "turnstile"
	if e.protocol != nil {
		backend = "worker"
	}
	e.record(s, "verified", backend, 1)
	return nil
}
