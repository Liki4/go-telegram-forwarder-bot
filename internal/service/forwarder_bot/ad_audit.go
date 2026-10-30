package forwarder_bot

import (
	"encoding/json"
	"errors"
	"regexp"
	"unicode/utf8"

	"go-telegram-forwarder-bot/internal/models"
	"go-telegram-forwarder-bot/internal/service/adfilter"

	"github.com/google/uuid"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

func (s *Service) createAdAudit(userID int64, action models.AuditLogAction, details map[string]any) error {
	var actor *uuid.UUID
	user, err := s.userRepo.GetByTelegramUserID(userID)
	if err == nil && user != nil {
		actor = &user.ID
	} else if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		s.logger.Warn("Ad filter: failed to look up audit actor",
			zap.Int64("user_id", userID),
			zap.Error(err))
	}

	auditDetails := make(map[string]any, len(details)+2)
	for key, value := range details {
		auditDetails[key] = value
	}
	auditDetails["bot_id"] = s.botID.String()
	auditDetails["guest_user_id"] = userID
	encoded, err := json.Marshal(auditDetails)
	if err != nil {
		return err
	}
	return s.auditLogRepo.Create(&models.AuditLog{
		UserID:       actor,
		ActionType:   action,
		ResourceType: "forwarder_bot",
		ResourceID:   s.botID,
		Details:      string(encoded),
	})
}

func (s *Service) writeLLMAdAuditLog(userID, messageID int64, reason, text string) error {
	return s.createAdAudit(userID, models.AuditLogActionLLMAdBlocked, map[string]any{
		"message_id":     messageID,
		"reason":         reason,
		"truncated_text": truncateForAudit(text),
	})
}

func (s *Service) writeProfileAdAuditLog(userID int64, event adfilter.ProfileEvent) error {
	var action models.AuditLogAction
	switch event.Mode {
	case "observe":
		action = models.AuditLogActionProfileBaitObserved
	case "block":
		action = models.AuditLogActionProfileBaitBlocked
	default:
		return errors.New("unsupported profile audit mode")
	}

	const maxIDs = 50
	ids := append([]int64{}, event.MessageIDs[:min(len(event.MessageIDs), maxIDs)]...)
	const maxQuoteRunes = 160
	remaining := maxQuoteRunes
	evidence := make([]adfilter.ProfileEvidence, 0, len(event.Evidence))
	for _, item := range event.Evidence {
		if remaining == 0 {
			break
		}
		quote := clipAudit(redactProfileEvidence(item.Quote), remaining)
		evidence = append(evidence, adfilter.ProfileEvidence{Source: item.Source, Quote: quote})
		remaining -= utf8.RuneCountInString(quote)
	}

	return s.createAdAudit(userID, action, map[string]any{
		"message_ids":        ids,
		"message_count":      event.MessageCount,
		"ids_truncated":      event.IDsTruncated || len(event.MessageIDs) > maxIDs,
		"mode":               event.Mode,
		"model":              event.Model,
		"policy_version":     event.PolicyVersion,
		"candidate_rule":     event.CandidateRule,
		"bio_status":         event.BioStatus,
		"profile_fetched_at": event.FetchedAt,
		"profile_hash":       event.ProfileHash,
		"reason":             clipAudit(redactProfileEvidence(event.Reason), maxQuoteRunes),
		"evidence":           evidence,
	})
}

var (
	profileAuditURLPattern    = regexp.MustCompile(`(?i)(?:https?://|tg://|www\.)[^\s<>]+`)
	profileAuditEmailPattern  = regexp.MustCompile(`(?i)[a-z0-9._%+\-]+@[a-z0-9.\-]+\.[a-z]{2,}`)
	profileAuditPhonePattern  = regexp.MustCompile(`\+?[0-9][0-9 ().\-]{6,}[0-9]`)
	profileAuditHandlePattern = regexp.MustCompile(`@[a-zA-Z0-9_]{3,}`)
)

func redactProfileEvidence(text string) string {
	text = profileAuditURLPattern.ReplaceAllString(text, "[url]")
	text = profileAuditEmailPattern.ReplaceAllString(text, "[email]")
	text = profileAuditPhonePattern.ReplaceAllString(text, "[phone]")
	return profileAuditHandlePattern.ReplaceAllString(text, "[handle]")
}

func clipAudit(text string, max int) string {
	if max <= 0 {
		return ""
	}
	runes := []rune(text)
	if len(runes) <= max {
		return text
	}
	return string(runes[:max])
}

func truncateForAudit(s string) string {
	const max = 500
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	return string(runes[:max]) + "…"
}
