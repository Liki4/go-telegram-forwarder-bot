package models

import "github.com/google/uuid"

// ModerationState owns one bounded, encrypted mailbox per bot/sender. Millisecond
// timestamps allow zero to mean inactive on every supported SQL dialect.
type ModerationState struct {
	BotID         uuid.UUID `gorm:"type:char(36);primaryKey"`
	UserID        int64     `gorm:"primaryKey;autoIncrement:false"`
	Version       int64
	Session       string `gorm:"size:36;index"`
	Expires       int64
	Prompted      int64
	VerifiedUntil int64
	Forced        bool
	Trusted       bool
	Due           int64  `gorm:"index"`
	Payload       string `gorm:"size:1048576"`
	PayloadUntil  int64  `gorm:"index"`
	Held          bool   `gorm:"index"`
	Reason        string `gorm:"size:80"`
	Updated       int64  `gorm:"index"`
}

// ModerationEvent records decisions, never message contents or model responses.
type ModerationEvent struct {
	ID     uint64    `gorm:"primaryKey"`
	BotID  uuid.UUID `gorm:"type:char(36);index:idx_mod_bot_time"`
	UserID int64
	At     int64  `gorm:"index:idx_mod_bot_time;index"`
	Action string `gorm:"size:40"`
	Reason string `gorm:"size:80"`
	Count  int
}

// Only operator-confirmed fingerprints are eligible for automatic blocking.
type SpamFingerprint struct {
	BotID   uuid.UUID `gorm:"type:char(36);primaryKey"`
	Digest  string    `gorm:"size:128;primaryKey"`
	Expires int64     `gorm:"index"`
}
