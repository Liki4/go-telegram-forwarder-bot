package adfilter

import (
	"context"
	"time"
)

// BioStatus values describing the outcome of fetching a sender's profile bio.
const (
	ProfileStatusReady           = "ready"
	ProfileStatusEmpty           = "empty"
	ProfileStatusUnavailable     = "unavailable"
	ProfileStatusRateLimited     = "rate_limited"
	ProfileStatusBudgetExhausted = "budget_exhausted"
)

// ProfileMessage is one message from a sender, reduced to the fields the
// profile-bait detector needs. It deliberately avoids Telegram SDK types so
// the candidate logic stays testable without a bot API.
type ProfileMessage struct {
	ID       int64
	Text     string
	HasMedia bool
}

// SenderSnapshot carries the sender identity fields available without an
// extra profile fetch.
type SenderSnapshot struct {
	DisplayName string
	Username    string
	Eligible    bool
}

// ProfileLoader fetches the sender's bio text, returning the bio string or an
// error. The caller decides how to react.
type ProfileLoader func(ctx context.Context) (string, error)

// BioSnapshot is the result of one profile bio fetch, cached or fresh.
type BioSnapshot struct {
	Bio       string
	Status    string
	FetchedAt time.Time
	CacheHit  bool
}

// ProfileLookupError wraps a bio fetch failure with retry guidance. Error()
// reports a fixed safe message so raw upstream errors never leak into logs.
type ProfileLookupError struct {
	Err        error
	RetryAfter time.Duration
}

func (e *ProfileLookupError) Error() string { return "profile lookup failed" }

func (e *ProfileLookupError) Unwrap() error { return e.Err }

// ProfileFields is the sender profile as embedded in the judge prompt input.
type ProfileFields struct {
	DisplayName string `json:"display_name"`
	Username    string `json:"username"`
	Bio         string `json:"bio"`
	BioStatus   string `json:"bio_status"`
}

// ProfileInput is the JSON payload sent to the profile judge.
type ProfileInput struct {
	Messages          []string      `json:"messages"`
	TotalMessages     int           `json:"total_messages"`
	MessagesTruncated bool          `json:"messages_truncated"`
	Sender            ProfileFields `json:"sender_profile"`
}

// ProfileEvidence is one quoted snippet supporting the verdict.
type ProfileEvidence struct {
	Source string `json:"source"`
	Quote  string `json:"quote"`
}

// ProfileVerdict is the structured JSON verdict returned by the judge.
type ProfileVerdict struct {
	Verdict  string            `json:"verdict"`
	Reason   string            `json:"reason"`
	Evidence []ProfileEvidence `json:"evidence"`
}

// ProfileJudge judges a sender's combined greeting messages and profile bio.
type ProfileJudge interface {
	JudgeProfile(ctx context.Context, in ProfileInput) (ProfileVerdict, error)
}

// ProfileEvent records one profile-bait evaluation for observability.
type ProfileEvent struct {
	Mode          string
	Model         string
	PolicyVersion string
	CandidateRule string
	BioStatus     string
	FetchedAt     time.Time
	ProfileHash   string
	Reason        string
	Evidence      []ProfileEvidence
	MessageIDs    []int64
	MessageCount  int
	IDsTruncated  bool
}
