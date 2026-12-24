// Package moderation owns the optional v2 pipeline. The SQL mailbox is the
// source of truth: no Telegram credentials, process-local callbacks or timers
// are required to resume a pending conversation after a restart.
package moderation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"go-telegram-forwarder-bot/internal/config"
	"go-telegram-forwarder-bot/internal/models"
	"go-telegram-forwarder-bot/internal/service/adfilter"
	"go-telegram-forwarder-bot/internal/service/antispam"
	"go-telegram-forwarder-bot/internal/service/message"
	"go-telegram-forwarder-bot/internal/service/verification"
	"go-telegram-forwarder-bot/internal/utils"

	"github.com/PaulSonOfLars/gotgbot/v2"
	"github.com/google/uuid"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

type Forwarder interface {
	ForwardToRecipients(context.Context, *gotgbot.Bot, uuid.UUID, int64, *gotgbot.Message) (*message.ForwardResult, error)
	ForwardGuestReplyToRecipient(context.Context, *gotgbot.Bot, uuid.UUID, int64, int64, int64, int64) error
}

type Engine struct {
	db          *gorm.DB
	cfg         *config.Config
	key         []byte
	logger      *zap.Logger
	forwarder   Forwarder
	blacklisted func(uuid.UUID, int64) (bool, error)
	// Set once before polling starts. Resolving the current bot on demand also
	// handles bots created/deleted through the manager while workers are running.
	Bot           func(uuid.UUID) *gotgbot.Bot
	clock         func() time.Time
	llm, decision adfilter.SessionClassifier
	profiles      *adfilter.ProfileResolver
	protocol      *verification.Protocol
	locks         [128]sync.Mutex
	ingress       ingressBudget
}

func New(db *gorm.DB, cfg *config.Config, log *zap.Logger, forwarder Forwarder, blocked func(uuid.UUID, int64) (bool, error)) (*Engine, error) {
	key, err := utils.GetEncryptionKeyFromConfig(cfg.EncryptionKey, cfg.Environment)
	if err != nil {
		return nil, err
	}
	llm, err := adfilter.NewSessionClassifier(&cfg.LLMAdFilter, &cfg.Proxy, log)
	if err != nil {
		return nil, err
	}
	d := cfg.AntiSpam.Decision
	decision, err := adfilter.NewDecisionClassifier(d.BaseURL, d.APIKey, d.Model, &cfg.Proxy)
	if err != nil {
		return nil, err
	}
	var protocol *verification.Protocol
	if remote := cfg.AntiSpam.Verification; remote.URL != "" {
		protocol, err = verification.NewProtocol(remote.Secret)
		if err != nil {
			return nil, err
		}
	}
	return &Engine{
		protocol: protocol,
		db:       db, cfg: cfg, key: key, logger: log,
		forwarder: forwarder, blacklisted: blocked, clock: time.Now,
		llm: llm, decision: decision,
		profiles: adfilter.NewProfileResolver(5*time.Minute, 3*time.Second),
	}, nil
}

type item struct {
	Message    gotgbot.Message
	Targets    []int64 `json:",omitempty"`
	ReplyID    int64   `json:",omitempty"`
	Rule       string  `json:",omitempty"`
	Unscreened bool    `json:",omitempty"` // Admitted under Verify Only; restrictions may apply again at dispatch.
}

type previous struct {
	At      int64
	ID      int64
	Feature antispam.Feature
	Prints  []string `json:",omitempty"`
}

type mailbox struct {
	Pending  []item
	History  []previous `json:",omitempty"`
	Started  int64
	Attempts int
	Released bool
}

const (
	minute   = int64(time.Minute / time.Millisecond)
	day      = 1440 * minute
	maxBytes = 64 << 10
)

var (
	errStale       = errors.New("moderation: state changed")
	errSession     = errors.New("moderation: invalid or expired session")
	errUnavailable = errors.New("moderation: bot unavailable")
)

func (e *Engine) lock(uid int64) *sync.Mutex { return &e.locks[uint64(uid)%uint64(len(e.locks))] }
func (e *Engine) policy(id uuid.UUID) (config.Protection, error) {
	var b models.ForwarderBot
	if err := e.db.Select("id", "anti_spam_mode", "anti_spam_options", "llm_ad_filter_enabled").First(&b, "id = ?", id).Error; err != nil {
		return config.Protection{}, err
	}
	return config.ResolveProtection(e.cfg, b.AntiSpamMode, b.AntiSpamOptions, b.LLMAdFilterEnabled)
}

func (e *Engine) established(id uuid.UUID, uid int64) (bool, error) {
	// A guest row, or multiple recipients of one forwarded message, do not imply
	// a conversation. Require separate outbound replies and an inbound mapping.
	var n int64
	q := func(direction string) *gorm.DB {
		return e.db.Model(&models.MessageMapping{}).Where("bot_id = ? AND guest_chat_id = ? AND direction = ? AND created_at >= ?", id, uid, direction, e.clock().AddDate(0, -3, 0))
	}
	if err := q("outbound").Distinct("guest_message_id").Count(&n).Error; err != nil || n < 2 {
		return false, err
	}
	err := q("inbound").Count(&n).Error
	return n > 0, err
}

func (e *Engine) load(id uuid.UUID, uid int64) (models.ModerationState, mailbox, error) {
	var s models.ModerationState
	var box mailbox
	r := e.db.Where("bot_id = ? AND user_id = ?", id, uid).Limit(1).Find(&s)
	if r.Error != nil {
		return s, box, r.Error
	}
	s.BotID = id
	s.UserID = uid
	if s.Payload != "" && s.PayloadUntil > e.clock().UnixMilli() {
		data, err := utils.DecryptToken(s.Payload, e.key)
		if err != nil {
			return s, box, fmt.Errorf("read pending mailbox: %w", err)
		}
		if err = json.Unmarshal([]byte(data), &box); err != nil {
			return s, box, errors.New("invalid mailbox")
		}
	} else if s.PayloadUntil != 0 {
		clearPayload(&s)
	}
	return s, box, nil
}

func clearPayload(s *models.ModerationState) {
	s.Session = ""
	s.Expires = 0
	s.Prompted = 0
	s.Held = false
	s.Reason = ""
	s.Payload = ""
	s.PayloadUntil = 0
	s.Due = 0
}

// A worker may have waited on a model while new messages or edits arrived.
// Never overwrite a newer state with a stale decision.
func (e *Engine) save(s *models.ModerationState, box mailbox) error {
	version := s.Version
	s.Updated = e.clock().UnixMilli()
	s.Version++
	if len(box.Pending) == 0 && len(box.History) == 0 && s.Session == "" {
		clearPayload(s)
	} else {
		raw, err := json.Marshal(box)
		if err != nil {
			return err
		}
		s.Payload, err = utils.EncryptToken(string(raw), e.key)
		if err != nil {
			return err
		}
	}
	if version == 0 {
		return e.db.Create(s).Error
	}
	r := e.db.Model(s).Where("version = ?", version).Select("*").Updates(s)
	if r.Error != nil {
		return r.Error
	}
	if r.RowsAffected != 1 {
		return errStale
	}
	return nil
}

func (e *Engine) record(s models.ModerationState, action, reason string, count int) {
	if err := e.db.Create(&models.ModerationEvent{BotID: s.BotID, UserID: s.UserID, At: e.clock().UnixMilli(), Action: action, Reason: reason, Count: count}).Error; err != nil {
		e.logger.Warn("anti-spam: audit unavailable", zap.String("action", action))
	}
}
