package moderation

import (
	"context"
	"errors"
	"reflect"
	"time"

	"go-telegram-forwarder-bot/internal/config"
	"go-telegram-forwarder-bot/internal/models"
	"go-telegram-forwarder-bot/internal/service/message"

	"github.com/google/uuid"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

// Run has a single dispatcher (one long-polling process per deployment).
// Busy mailboxes stay in SQL until the current worker finishes. On shutdown
// cancellation does not count as approval or remove unfinished work.
func (e *Engine) Run(ctx context.Context) {
	type key struct {
		id  uuid.UUID
		uid int64
	}
	active := make(map[key]bool)
	byBot := make(map[uuid.UUID]int)
	done := make(chan key, 16)
	ticks := time.NewTicker(200 * time.Millisecond)
	defer ticks.Stop()
	sweep := time.NewTicker(time.Minute)
	defer sweep.Stop()
	for {
		select {
		case <-ctx.Done():
			for len(active) > 0 {
				delete(active, <-done)
			}
			return
		case k := <-done:
			delete(active, k)
			byBot[k.id]--
			if byBot[k.id] == 0 {
				delete(byBot, k.id)
			}
		case <-sweep.C:
			e.cleanup()
		case <-ticks.C:
			if len(active) >= cap(done) {
				continue
			}
			var ready []models.ModerationState
			q := e.db.Select("bot_id", "user_id", "version").Where("due > 0 AND due <= ?", e.clock().UnixMilli())
			for id, n := range byBot {
				if n >= 4 {
					q = q.Where("bot_id <> ?", id)
				}
			}
			if err := q.Order("due").Limit(64).Find(&ready).Error; err != nil {
				e.logger.Warn("anti-spam: queue unavailable")
				continue
			}
			for _, s := range ready {
				k := key{s.BotID, s.UserID}
				if active[k] || byBot[k.id] >= 4 {
					continue
				}
				active[k] = true
				byBot[k.id]++
				go func() {
					defer func() { done <- k }()
					if err := e.process(ctx, s); err != nil && !errors.Is(err, errStale) && ctx.Err() == nil {
						e.logger.Warn("anti-spam: retrying pending review", zap.String("bot_id", s.BotID.String()))
						e.db.Model(&s).Where("version = ?", s.Version).Update("due", e.clock().UnixMilli()+15000)
					}
				}()
				if len(active) >= cap(done) {
					break
				}
			}
		}
	}
}

func (e *Engine) cleanup() {
	now := e.clock().UnixMilli()
	// Invalidate in-flight versions when expiring a challenge or held payload.
	expired := e.db.Model(&models.ModerationState{}).Where("payload_until > 0 AND payload_until <= ?", now).Updates(map[string]any{
		"session": "", "expires": 0, "prompted": 0, "held": false, "reason": "",
		"payload": "", "payload_until": 0, "due": 0, "version": gorm.Expr("version + 1"),
	})
	states := e.db.Where("payload_until = 0 AND verified_until <= ? AND trusted = ? AND forced = ? AND updated < ?", now, false, false, now-day).Delete(&models.ModerationState{})
	events := e.db.Where("at < ?", now-30*day).Delete(&models.ModerationEvent{})
	prints := e.db.Where("expires <= ?", now).Delete(&models.SpamFingerprint{})
	if errors.Join(expired.Error, states.Error, events.Error, prints.Error) != nil {
		e.logger.Warn("anti-spam: cleanup incomplete; will retry next sweep")
	}
}

func (e *Engine) process(ctx context.Context, job models.ModerationState) error {
	s, box, err := e.load(job.BotID, job.UserID)
	if err != nil {
		return err
	}
	now := e.clock().UnixMilli()
	if s.Version != job.Version || s.Held || s.Due == 0 || s.Due > now || s.Session != "" || len(box.Pending) == 0 {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if e.Bot(s.BotID) == nil {
		return errUnavailable
	}
	if blocked, err := e.blacklisted(s.BotID, s.UserID); err != nil {
		return err
	} else if blocked {
		return e.save(&s, mailbox{})
	}
	p, err := e.policy(s.BotID)
	if err != nil {
		return err
	}
	established, err := e.established(s.BotID, s.UserID)
	if err != nil {
		return err
	}
	established = established || s.Trusted
	if needsCheck(p, s, established, false, now) {
		return e.rechallenge(ctx, s, box)
	}
	var a assessment
	if p.Mode != config.VerifyOnly {
		modelCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		a, err = e.review(modelCtx, p, s, box, established)
		cancel()
		if err != nil {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if needsCheck(p, s, established, a.risky, now) && a.hold == "" {
			return e.rechallenge(ctx, s, box)
		}
		if a.hold != "" {
			return e.hold(&s, box, a.hold, a.retry)
		}
	}
	protected := p.Privacy == "anonymous" || p.Privacy == "protected" && !established
	denied := 0
	for i, it := range box.Pending {
		if p.Mode != config.VerifyOnly && a.deny[i] {
			denied++
			continue
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		check := func(target int64) error { return e.checkDelivery(s, p, target) }
		if err := check(0); err != nil {
			return err
		}
		call, stop := context.WithTimeout(message.WithDeliveryGuard(ctx, check), 60*time.Second)
		err = e.deliver(call, s.BotID, it, protected)
		stop()
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if errors.Is(err, message.ErrUnmappedDelivery) {
				return e.hold(&s, box, "unmapped_delivery", false)
			}
			if errors.Is(err, errStale) {
				return errStale
			}
			return e.hold(&s, box, "delivery_error", box.Attempts < 2)
		}
	}
	n := len(box.Pending)
	if p.Mode == config.VerifyOnly {
		box.History = nil
	} else {
		for i, it := range box.Pending {
			f := a.input.Items[i]
			box.History = append(box.History, previous{At: now, ID: it.Message.MessageId, Feature: f, Prints: f.Fingerprints})
		}
		if len(box.History) > 32 {
			box.History = box.History[len(box.History)-32:]
		}
	}
	s.Due = 0
	s.Reason = ""
	s.PayloadUntil = now + 10*minute
	if s.VerifiedUntil > now && established {
		s.VerifiedUntil = now + 90*day
	}
	if err := e.save(&s, mailbox{History: box.History}); err != nil {
		return err
	}
	if denied != 0 {
		e.record(s, "restricted", "content_policy", denied)
		e.notify(ctx, s, "Some messages were not forwarded due to content restrictions.")
	}
	if n > denied {
		e.record(s, "approved", p.Mode, n-denied)
	}
	return nil
}

func (e *Engine) rechallenge(ctx context.Context, s models.ModerationState, box mailbox) error {
	now := e.clock().UnixMilli()
	s.Due = 0
	s.Session = uuid.NewString()
	s.Expires = now + 10*minute
	s.PayloadUntil = s.Expires
	s.Prompted = now
	if err := e.save(&s, box); err != nil {
		return err
	}
	n := e.challenge(s)
	e.record(s, "challenge", "policy", 1)
	b := e.Bot(s.BotID)
	if b == nil {
		return errUnavailable
	}
	_, err := b.SendMessageWithContext(ctx, s.UserID, n.text, n.opts)
	return err
}

func (e *Engine) hold(s *models.ModerationState, box mailbox, reason string, retry bool) error {
	s.Reason = reason
	s.Held = !retry
	s.Due = 0
	action := "quarantined"
	if retry {
		box.Attempts++
		s.Due = e.clock().UnixMilli() + int64(box.Attempts)*5000
		action = "retry"
	}
	if err := e.save(s, box); err != nil {
		return err
	}
	e.record(*s, action, reason, len(box.Pending))
	return nil
}

func (e *Engine) notify(ctx context.Context, s models.ModerationState, text string) {
	if b := e.Bot(s.BotID); b != nil {
		call, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		_, _ = b.SendMessageWithContext(call, s.UserID, text, nil)
	}
}

func (e *Engine) deliver(ctx context.Context, id uuid.UUID, it item, protected bool) error {
	b := e.Bot(id)
	if b == nil {
		return errUnavailable
	}
	m := &it.Message
	ctx = message.WithDeduplication(ctx)
	if protected {
		ctx = message.WithProtectedDelivery(ctx, m)
	}
	if it.ReplyID == 0 {
		res, err := e.forwarder.ForwardToRecipients(ctx, b, id, m.Chat.Id, m)
		if err != nil {
			return err
		}
		if res != nil && len(res.Errors) > 0 {
			return errors.Join(res.Errors...)
		}
		if res == nil || res.FailureCount > 0 {
			return errors.New("incomplete delivery")
		}
		return nil
	}
	if len(it.Targets) == 0 {
		// Parent queued before this reply: never broadcast an unresolved reply.
		if err := e.db.Model(&models.MessageMapping{}).Where("bot_id = ? AND guest_chat_id = ? AND guest_message_id = ?", id, m.Chat.Id, it.ReplyID).Distinct("recipient_chat_id").Pluck("recipient_chat_id", &it.Targets).Error; err != nil {
			return err
		}
	}
	var failures []error
	for _, target := range it.Targets {
		ok, err := e.isRecipient(id, target)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		err = e.forwarder.ForwardGuestReplyToRecipient(ctx, b, id, m.Chat.Id, m.MessageId, it.ReplyID, target)
		if err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

func (e *Engine) isRecipient(id uuid.UUID, target int64) (bool, error) {
	var n int64
	err := e.db.Model(&models.Recipient{}).Where("bot_id = ? AND chat_id = ?", id, target).Count(&n).Error
	return n > 0, err
}

func (e *Engine) checkDelivery(s models.ModerationState, p config.Protection, target int64) error {
	var n int64
	if err := e.db.Model(&models.ModerationState{}).Where("bot_id = ? AND user_id = ? AND version = ? AND payload_until > ?", s.BotID, s.UserID, s.Version, e.clock().UnixMilli()).Count(&n).Error; err != nil {
		return err
	}
	if n != 1 || e.Bot(s.BotID) == nil {
		return errStale
	}
	if target != 0 {
		ok, err := e.isRecipient(s.BotID, target)
		if err != nil {
			return err
		}
		if !ok {
			return errStale
		}
	}
	current, err := e.policy(s.BotID)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(p, current) {
		return errStale
	}
	blocked, err := e.blacklisted(s.BotID, s.UserID)
	if blocked {
		return errStale
	}
	return err
}
