package adfilter

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"time"

	"go-telegram-forwarder-bot/internal/config"

	"go.uber.org/zap"
)

// ProfileInspector composes greeting candidacy, bounded bio resolution, and
// profile judging. It reports detections without dispatching item callbacks.
// Its resolver and four work slots are shared across all bots using it.
// Configuration is validated by the caller before construction.
type ProfileInspector struct {
	resolver *ProfileResolver
	slots    chan struct{}
	judge    ProfileJudge
	mode     string
	model    string
	maxChars int
	logger   *zap.Logger
}

func NewProfileInspector(cfg config.LLMAdFilterConfig, judge ProfileJudge, logger *zap.Logger) *ProfileInspector {
	if logger == nil {
		logger = zap.NewNop()
	}
	return &ProfileInspector{
		resolver: NewProfileResolver(
			time.Duration(cfg.ProfileBait.CacheTTLSeconds)*time.Second,
			time.Duration(cfg.ProfileBait.LookupTimeoutSeconds)*time.Second,
		),
		slots:    make(chan struct{}, 4),
		judge:    judge,
		mode:     cfg.ProfileBait.Mode,
		model:    cfg.Model,
		maxChars: cfg.MaxTextChars,
		logger:   logger,
	}
}

// Check fails open on skipped, throttled, cancelled, or failed inspections.
// Both observe and block modes return an event for AD; dispatch is the caller's
// responsibility. Candidacy always examines the entire untruncated batch.
func (p *ProfileInspector) Check(ctx context.Context, key BatchKey, items []*BatchedItem) (ProfileEvent, bool) {
	if p == nil || (p.mode != "observe" && p.mode != "block") || p.judge == nil || len(items) == 0 || ctx.Err() != nil {
		return ProfileEvent{}, false
	}
	messages := make([]ProfileMessage, len(items))
	for i, item := range items {
		if item == nil || !item.Sender.Eligible {
			return ProfileEvent{}, false
		}
		messages[i] = ProfileMessage{ID: item.MessageID, Text: item.Text, HasMedia: item.HasMedia}
	}
	rule, candidate := GreetingCandidate(messages)
	if !candidate || ctx.Err() != nil {
		return ProfileEvent{}, false
	}

	select {
	case p.slots <- struct{}{}:
		defer func() { <-p.slots }()
	default:
		p.logger.Debug("adfilter profile: inspection skipped",
			zap.String("bot_id", key.BotID.String()),
			zap.Int64("user_id", key.UserID),
			zap.String("status", "concurrency_budget"))
		return ProfileEvent{}, false
	}

	latest := items[len(items)-1]
	sender, loader := latest.Sender, latest.ProfileLoader
	started := time.Now()
	bio := p.resolver.Resolve(ctx, key, loader)
	p.logger.Debug("adfilter profile: lookup complete",
		zap.String("bot_id", key.BotID.String()),
		zap.Int64("user_id", key.UserID),
		zap.String("status", bio.Status),
		zap.Bool("cache_hit", bio.CacheHit),
		zap.Duration("duration", time.Since(started)))
	if ctx.Err() != nil {
		return ProfileEvent{}, false
	}
	input := BuildProfileInput(messages, sender, bio, p.maxChars)
	if input.Sender.DisplayName == "" && input.Sender.Username == "" && input.Sender.Bio == "" {
		return ProfileEvent{}, false
	}

	senderJSON, err := json.Marshal(input.Sender)
	if err != nil {
		return ProfileEvent{}, false
	}
	hash := sha256.Sum256(senderJSON)
	verdict, err := p.judge.JudgeProfile(ctx, input)
	if err != nil || ctx.Err() != nil {
		p.logger.Warn("adfilter profile: model failed, failing open",
			zap.String("bot_id", key.BotID.String()),
			zap.Int64("user_id", key.UserID),
			zap.String("status", "model_error"))
		return ProfileEvent{}, false
	}
	if verdict.Verdict != profileVerdictAD {
		return ProfileEvent{}, false
	}

	ids := make([]int64, min(len(messages), profileMaxMessages))
	for i := range ids {
		ids[i] = messages[i].ID
	}
	return ProfileEvent{
		Mode:          p.mode,
		Model:         p.model,
		PolicyVersion: "profile_bait_v1",
		CandidateRule: rule,
		BioStatus:     bio.Status,
		FetchedAt:     bio.FetchedAt,
		ProfileHash:   hex.EncodeToString(hash[:]),
		Reason:        verdict.Reason,
		Evidence:      append([]ProfileEvidence(nil), verdict.Evidence...),
		MessageIDs:    ids,
		MessageCount:  len(messages),
		IDsTruncated:  len(messages) > profileMaxMessages,
	}, true
}
