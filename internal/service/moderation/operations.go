package moderation

import (
	"errors"
	"fmt"
	"strings"

	"go-telegram-forwarder-bot/internal/models"
	"go-telegram-forwarder-bot/internal/service/antispam"

	"github.com/google/uuid"
	"gorm.io/gorm/clause"
)

// Status only reports observed outcomes. Configuration alone never proves
// either the public verification page or the model endpoint is healthy.
func (e *Engine) Status(id uuid.UUID) string {
	now := e.clock().UnixMilli()
	var waiting, held int64

	if e.db.Model(&models.ModerationState{}).Where("bot_id = ? AND expires > ?", id, now).Count(&waiting).Error != nil || e.db.Model(&models.ModerationState{}).Where("bot_id = ? AND held = ? AND payload_until > ?", id, true, now).Count(&held).Error != nil {
		return "Status unavailable"
	}
	var stats []struct {
		Action string
		Total  int64
	}
	if e.db.Model(&models.ModerationEvent{}).Select("action, sum(count) as total").Where("bot_id = ? AND at > ?", id, now-day).Group("action").Scan(&stats).Error != nil {
		return "Status unavailable"
	}
	n := map[string]int64{}
	for _, s := range stats {
		n[s.Action] = s.Total
	}
	text := fmt.Sprintf("Waiting: %d · Quarantined: %d\n24h · Challenges: %d · verified: %d\nApproved: %d · Restricted: %d · Quarantined messages: %d",
		waiting, held, n["challenge"], n["verified"], n["approved"], n["restricted"], n["quarantined"])
	for _, name := range []string{"llm", "decision"} {
		if n[name] == 0 {
			continue
		}
		var latest models.ModerationEvent
		if err := e.db.Where("bot_id = ? AND action = ?", id, name).Order("id desc").Take(&latest).Error; err == nil {
			text += fmt.Sprintf("\n%s: %d calls · latest: %s", name, n[name], latest.Reason)
		}
	}
	return text
}

// Manage is called only by authorized operators of this bot. A release is
// scoped to the current snapshot; it never grants a permanent exemption.
func (e *Engine) Manage(id uuid.UUID, actor int64, cmd string, uid, mid int64) (string, error) {
	now := e.clock().UnixMilli()
	if cmd == "review" && uid == 0 {
		var rows []models.ModerationState
		if err := e.db.Select("user_id", "reason").Where("bot_id = ? AND held = ? AND payload_until > ?", id, true, now).Order("updated").Limit(20).Find(&rows).Error; err != nil {
			return "", err
		}
		var out strings.Builder
		out.WriteString(e.Status(id) + "\n/review <id> · /discard <id>")
		for _, r := range rows {
			fmt.Fprintf(&out, "\n%d · %s", r.UserID, r.Reason)
		}
		return out.String(), nil
	}
	if uid <= 0 {
		return "Guest ID required.", nil
	}
	mu := e.lock(uid)
	mu.Lock()
	defer mu.Unlock()
	s, box, err := e.load(id, uid)
	if err != nil {
		return "", err
	}
	switch cmd {
	case "review":
		if !s.Held {
			return "No pending review for this guest.", nil
		}
		var out strings.Builder
		fmt.Fprintf(&out, "Guest %d · %s · %d pending\n/allow %d %d", uid, s.Reason, len(box.Pending), uid, s.Version)
		for _, it := range box.Pending {
			f := antispam.Extract(&it.Message)
			text := []rune(f.Text)
			fmt.Fprintf(&out, "\n%s: %s", f.Kind, string(text[:min(120, len(text))]))
			if out.Len() > 3000 {
				break
			}
		}
		return out.String(), nil
	case "allow", "discard":
		if !s.Held {
			return "No pending review for this guest.", nil
		}
		if cmd == "allow" && (mid != s.Version || mid == 0) {
			return "Review changed. Run /review again before approving.", nil
		}
		if cmd == "allow" && s.Reason == "unmapped_delivery" {
			return "Delivery may already have succeeded. Check the recipients before discarding.", nil
		}
		s.Held = false
		s.Reason = ""
		s.Due = now
		box.Released = true
		box.Attempts = 0
		if cmd == "discard" {
			clearPayload(&s)
			box = mailbox{}
		}
	case "trust", "untrust":
		s.Trusted = cmd == "trust"
	case "reverify":
		s.VerifiedUntil = 0
		s.Forced = true
		s.Trusted = false
	case "spam", "unspam":
		var prints []string
		for _, prev := range box.History {
			if prev.ID == mid {
				prints = prev.Prints
				break
			}
		}
		if len(prints) == 0 {
			return "No reusable recent fingerprint. Use /ban to request a ban.", nil
		}
		for _, key := range prints {
			row := models.SpamFingerprint{BotID: id, Digest: key, Expires: now + 30*day}
			if cmd == "spam" {
				err = e.db.Clauses(clause.OnConflict{UpdateAll: true}).Create(&row).Error
			} else {
				err = e.db.Delete(&row).Error
			}
			if err != nil {
				return "", err
			}
		}
	default:
		return "", errors.New("unknown moderation command")
	}
	if err = e.save(&s, box); err != nil {
		return "", err
	}
	e.record(s, "operator_"+cmd, fmt.Sprintf("actor:%d", actor), 1)
	return "Updated.", nil
}
