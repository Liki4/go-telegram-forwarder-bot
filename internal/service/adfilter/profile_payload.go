package adfilter

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
)

// Wire-format limits for the profile judge payload. Fields are clipped
// independently, before marshaling, so the JSON itself is always valid.
const (
	profileMaxMessages       = 50
	profileMaxMessageRunes   = 2000
	profileDefaultMessageCap = 500
	profileMaxDisplayName    = 128
	profileMaxUsername       = 64
	profileMaxBio            = 1024
	profileVerdictAD         = "AD"
	profileVerdictNormal     = "NORMAL"
	profileEvidenceDisplay   = "display_name"
	profileEvidenceUsername  = "username"
	profileEvidenceBio       = "bio"
)

// BuildProfileInput clips the candidate batch and profile into the bounded
// JSON payload sent to the profile judge. It makes no advertising decision:
// the caller judges candidacy on the full original batch. Inputs are never
// mutated; truncation happens per field before marshaling.
func BuildProfileInput(messages []ProfileMessage, sender SenderSnapshot, bio BioSnapshot, maxChars int) ProfileInput {
	budget := maxChars
	if budget <= 0 {
		budget = profileDefaultMessageCap
	}
	if budget > profileMaxMessageRunes {
		budget = profileMaxMessageRunes
	}

	sent := make([]string, 0, min(len(messages), profileMaxMessages))
	truncated := false
	used := 0
	for i, msg := range messages {
		if i >= profileMaxMessages {
			truncated = true // message omitted
			break
		}
		text := msg.Text
		remaining := budget - used
		if remaining <= 0 {
			truncated = true // message omitted
			break
		}
		if len([]rune(text)) > remaining {
			text = truncate(text, remaining)
			truncated = true // text trimmed
		}
		sent = append(sent, text)
		used += len([]rune(text))
	}

	bioText := ""
	if bio.Status == ProfileStatusReady {
		bioText = truncate(bio.Bio, profileMaxBio)
	}

	return ProfileInput{
		Messages:          sent,
		TotalMessages:     len(messages),
		MessagesTruncated: truncated,
		Sender: ProfileFields{
			DisplayName: truncate(sender.DisplayName, profileMaxDisplayName),
			Username:    truncate(sender.Username, profileMaxUsername),
			Bio:         bioText,
			BioStatus:   bio.Status,
		},
	}
}

// rawProfileVerdict mirrors ProfileVerdict with pointer fields so missing or
// null required keys are detectable instead of silently zero-valued.
type rawProfileVerdict struct {
	Verdict  *string               `json:"verdict"`
	Reason   *string               `json:"reason"`
	Evidence *[]rawProfileEvidence `json:"evidence"`
}

// rawProfileEvidence mirrors ProfileEvidence with pointer fields.
type rawProfileEvidence struct {
	Source *string `json:"source"`
	Quote  *string `json:"quote"`
}

// ParseProfileVerdict decodes and validates the judge's JSON response against
// the input actually sent. It validates evidence existence, not advertising
// semantics. On any error no partial verdict is returned. Free-text responses
// are rejected: there is no non-JSON fallback.
func ParseProfileVerdict(raw string, input ProfileInput) (ProfileVerdict, error) {
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()

	var rv rawProfileVerdict
	if err := dec.Decode(&rv); err != nil {
		return ProfileVerdict{}, fmt.Errorf("profile verdict: invalid JSON: %w", err)
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return ProfileVerdict{}, fmt.Errorf("profile verdict: unexpected trailing content")
	}

	if rv.Verdict == nil {
		return ProfileVerdict{}, fmt.Errorf("profile verdict: missing verdict")
	}
	if rv.Reason == nil {
		return ProfileVerdict{}, fmt.Errorf("profile verdict: missing reason")
	}
	if rv.Evidence == nil {
		return ProfileVerdict{}, fmt.Errorf("profile verdict: missing evidence")
	}

	verdict := ProfileVerdict{
		Verdict: *rv.Verdict,
		Reason:  *rv.Reason,
	}

	switch verdict.Verdict {
	case profileVerdictNormal:
		if verdict.Reason != "" {
			return ProfileVerdict{}, fmt.Errorf("profile verdict: NORMAL must have empty reason")
		}
		if len(*rv.Evidence) != 0 {
			return ProfileVerdict{}, fmt.Errorf("profile verdict: NORMAL must have empty evidence")
		}
		verdict.Evidence = []ProfileEvidence{}
	case profileVerdictAD:
		if strings.TrimSpace(verdict.Reason) == "" {
			return ProfileVerdict{}, fmt.Errorf("profile verdict: AD requires nonblank reason")
		}
		if len(*rv.Evidence) == 0 {
			return ProfileVerdict{}, fmt.Errorf("profile verdict: AD requires at least one evidence")
		}
		evidence := make([]ProfileEvidence, 0, len(*rv.Evidence))
		for i, ev := range *rv.Evidence {
			if ev.Source == nil {
				return ProfileVerdict{}, fmt.Errorf("profile verdict: evidence[%d] missing source", i)
			}
			if ev.Quote == nil {
				return ProfileVerdict{}, fmt.Errorf("profile verdict: evidence[%d] missing quote", i)
			}
			if err := validateProfileEvidence(*ev.Source, *ev.Quote, input); err != nil {
				return ProfileVerdict{}, fmt.Errorf("profile verdict: evidence[%d]: %w", i, err)
			}
			evidence = append(evidence, ProfileEvidence{Source: *ev.Source, Quote: *ev.Quote})
		}
		verdict.Evidence = evidence
	default:
		return ProfileVerdict{}, fmt.Errorf("profile verdict: unknown verdict %q", verdict.Verdict)
	}

	return verdict, nil
}

// validateProfileEvidence checks that quote is a nonblank exact substring of
// the input field the evidence claims to quote. The only valid sources are
// display_name, username and bio — messages are never evidence. Bio evidence
// requires a ready bio status.
func validateProfileEvidence(source, quote string, input ProfileInput) error {
	if strings.TrimSpace(quote) == "" {
		return fmt.Errorf("quote must be nonblank")
	}
	var field string
	switch source {
	case profileEvidenceDisplay:
		field = input.Sender.DisplayName
	case profileEvidenceUsername:
		field = input.Sender.Username
	case profileEvidenceBio:
		if input.Sender.BioStatus != ProfileStatusReady {
			return fmt.Errorf("bio evidence requires ready bio status")
		}
		field = input.Sender.Bio
	default:
		return fmt.Errorf("unknown source %q", source)
	}
	if !strings.Contains(field, quote) {
		return fmt.Errorf("quote not found in %s", source)
	}
	return nil
}
