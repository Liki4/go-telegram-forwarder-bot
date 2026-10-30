package forwarder_bot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"go-telegram-forwarder-bot/internal/models"
	"go-telegram-forwarder-bot/internal/repository"
	"go-telegram-forwarder-bot/internal/service/adfilter"

	"github.com/google/uuid"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"gorm.io/gorm"
)

// All unimplemented repository methods deliberately remain nil: attempting to
// create a user (or get-or-create one) fails the test instead of reaching a DB.
type auditUserRepositoryStub struct {
	repository.UserRepository
	user    *models.User
	err     error
	lookups []int64
}

func (r *auditUserRepositoryStub) GetByTelegramUserID(userID int64) (*models.User, error) {
	r.lookups = append(r.lookups, userID)
	return r.user, r.err
}

type auditLogRepositoryStub struct {
	repository.AuditLogRepository
	logs []*models.AuditLog
	err  error
}

func (r *auditLogRepositoryStub) Create(log *models.AuditLog) error {
	r.logs = append(r.logs, log)
	return r.err
}

func newAuditTestService() (*Service, *auditUserRepositoryStub, *auditLogRepositoryStub, *observer.ObservedLogs) {
	users := &auditUserRepositoryStub{}
	audits := &auditLogRepositoryStub{}
	core, logs := observer.New(zap.DebugLevel)
	return &Service{
		botID:        uuid.MustParse("c89d68d5-7e26-41b7-aa88-4b5b7fbe6520"),
		userRepo:     users,
		auditLogRepo: audits,
		logger:       zap.New(core),
	}, users, audits, logs
}

func requireAuditEntry(t *testing.T, audits *auditLogRepositoryStub) *models.AuditLog {
	t.Helper()
	if len(audits.logs) != 1 {
		t.Fatalf("Create calls = %d, want 1", len(audits.logs))
	}
	return audits.logs[0]
}

func decodeAuditDetails(t *testing.T, entry *models.AuditLog) map[string]any {
	t.Helper()
	var details map[string]any
	if err := json.Unmarshal([]byte(entry.Details), &details); err != nil {
		t.Fatalf("decode audit details: %v", err)
	}
	return details
}

func TestAuditCreatePreservesCallerDetails(t *testing.T) {
	createErr := errors.New("audit insert unavailable")
	for _, tc := range []struct {
		name         string
		marshalError bool
		createError  error
	}{
		{name: "success"},
		{name: "marshal failure", marshalError: true},
		{name: "Create failure", createError: createErr},
	} {
		for _, reserved := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/reserved=%t", tc.name, reserved), func(t *testing.T) {
				s, _, audits, _ := newAuditTestService()
				audits.err = tc.createError
				details := map[string]any{"custom": "retained"}
				if reserved {
					details["bot_id"] = "caller bot"
					details["guest_user_id"] = int64(-1)
				}
				if tc.marshalError {
					details["unsupported"] = make(chan int)
				}
				before := make(map[string]any, len(details))
				for key, value := range details {
					before[key] = value
				}

				err := s.createAdAudit(42, models.AuditLogActionLLMAdBlocked, details)
				if !reflect.DeepEqual(details, before) {
					t.Errorf("caller details changed: got %#v, want %#v", details, before)
				}
				if tc.marshalError {
					var unsupported *json.UnsupportedTypeError
					if !errors.As(err, &unsupported) || len(audits.logs) != 0 {
						t.Errorf("marshal failure: error = %v, Create calls = %d", err, len(audits.logs))
					}
					return
				}
				if !errors.Is(err, tc.createError) {
					t.Errorf("createAdAudit error = %v, want %v", err, tc.createError)
				}
				want := map[string]any{
					"custom": "retained", "bot_id": s.botID.String(), "guest_user_id": float64(42),
				}
				if got := decodeAuditDetails(t, requireAuditEntry(t, audits)); !reflect.DeepEqual(got, want) {
					t.Errorf("persisted details = %#v, want %#v", got, want)
				}
			})
		}
	}
}

func TestAuditCreateActorLookup(t *testing.T) {
	const guestID int64 = 7890123456
	existing := &models.User{
		ID:             uuid.MustParse("7e7cc49b-c54b-4caa-852b-351a19309192"),
		TelegramUserID: guestID,
	}
	lookupErr := errors.New("user lookup unavailable")
	for _, tc := range []struct {
		name      string
		user      *models.User
		err       error
		wantActor bool
		wantWarn  bool
	}{
		{name: "missing user", err: gorm.ErrRecordNotFound},
		{name: "wrapped missing user", err: fmt.Errorf("lookup: %w", gorm.ErrRecordNotFound)},
		{name: "nil user without error"},
		{name: "existing database user", user: existing, wantActor: true},
		{name: "lookup failure", err: lookupErr, wantWarn: true},
		{name: "user with lookup failure", user: existing, err: lookupErr, wantWarn: true},
		{name: "user with not-found error", user: existing, err: gorm.ErrRecordNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, users, audits, logs := newAuditTestService()
			users.user, users.err = tc.user, tc.err
			err := s.createAdAudit(guestID, models.AuditLogActionLLMAdBlocked, map[string]any{
				"bot_id": "must be overwritten", "guest_user_id": -1, "custom": "retained",
			})
			if err != nil {
				t.Fatalf("createAdAudit: %v", err)
			}
			entry := requireAuditEntry(t, audits)
			if tc.wantActor {
				if entry.UserID == nil || *entry.UserID != existing.ID {
					t.Errorf("actor = %v, want database UUID %s", entry.UserID, existing.ID)
				}
			} else if entry.UserID != nil {
				t.Errorf("actor = %v, want nil", entry.UserID)
			}
			if entry.ActionType != models.AuditLogActionLLMAdBlocked || entry.ResourceType != "forwarder_bot" || entry.ResourceID != s.botID {
				t.Errorf("unexpected audit resource/action: %+v", entry)
			}
			wantDetails := map[string]any{
				"bot_id": s.botID.String(), "guest_user_id": float64(guestID), "custom": "retained",
			}
			if got := decodeAuditDetails(t, entry); !reflect.DeepEqual(got, wantDetails) {
				t.Errorf("details = %#v, want %#v", got, wantDetails)
			}
			if !reflect.DeepEqual(users.lookups, []int64{guestID}) {
				t.Errorf("lookups = %v, want [%d]", users.lookups, guestID)
			}
			warnings := logs.FilterLevelExact(zap.WarnLevel).All()
			if tc.wantWarn {
				if len(warnings) != 1 || warnings[0].ContextMap()["user_id"] != guestID {
					t.Errorf("want one lookup warning with user_id, got %+v", warnings)
				}
			} else if len(warnings) != 0 {
				t.Errorf("unexpected warnings: %+v", warnings)
			}
		})
	}
}

func TestAuditCreateErrorPropagates(t *testing.T) {
	want := errors.New("audit insert unavailable")
	for _, lookupErr := range []error{nil, gorm.ErrRecordNotFound, errors.New("lookup unavailable")} {
		s, users, audits, _ := newAuditTestService()
		users.err = lookupErr
		audits.err = fmt.Errorf("insert: %w", want)
		if err := s.createAdAudit(42, models.AuditLogActionLLMAdBlocked, nil); !errors.Is(err, want) {
			t.Errorf("createAdAudit error = %v, want %v", err, want)
		}
		entry := requireAuditEntry(t, audits)
		if got := decodeAuditDetails(t, entry); len(got) != 2 || got["guest_user_id"] != float64(42) || got["bot_id"] != s.botID.String() {
			t.Errorf("nil input details not populated: %#v", got)
		}
	}
}

func TestAuditJSONMarshalErrorPreventsCreate(t *testing.T) {
	s, _, audits, _ := newAuditTestService()
	err := s.createAdAudit(42, models.AuditLogActionLLMAdBlocked, map[string]any{"unsupported": make(chan int)})
	var unsupported *json.UnsupportedTypeError
	if !errors.As(err, &unsupported) {
		t.Fatalf("error = %v, want JSON unsupported-type error", err)
	}
	if len(audits.logs) != 0 {
		t.Errorf("Create calls = %d, want 0 on marshal failure", len(audits.logs))
	}
}

func TestAuditBodyFieldsAndLegacyTruncation(t *testing.T) {
	reason := strings.Repeat("理由", 100) + " https://legacy.example @legacy_handle body@example.com +1 (202) 555-0199"
	for _, tc := range []struct {
		name, text, want string
	}{
		{name: "empty"},
		{name: "contacts unchanged", text: "https://legacy.example @legacy_handle body@example.com +1 (202) 555-0199", want: "https://legacy.example @legacy_handle body@example.com +1 (202) 555-0199"},
		{name: "exactly 500 runes", text: strings.Repeat("界", 500), want: strings.Repeat("界", 500)},
		{name: "over 500 runes", text: strings.Repeat("界", 500) + "尾", want: strings.Repeat("界", 500) + "…"},
		{name: "over 500 ASCII", text: strings.Repeat("x", 501), want: strings.Repeat("x", 500) + "…"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, users, audits, _ := newAuditTestService()
			users.err = gorm.ErrRecordNotFound
			if err := s.writeLLMAdAuditLog(42, 1234, reason, tc.text); err != nil {
				t.Fatalf("writeLLMAdAuditLog: %v", err)
			}
			entry := requireAuditEntry(t, audits)
			if entry.UserID != nil || entry.ActionType != models.AuditLogActionLLMAdBlocked || entry.ResourceType != "forwarder_bot" || entry.ResourceID != s.botID {
				t.Errorf("unexpected body audit resource/action: %+v", entry)
			}
			want := map[string]any{
				"bot_id": s.botID.String(), "guest_user_id": float64(42), "message_id": float64(1234),
				"reason": reason, "truncated_text": tc.want,
			}
			if got := decodeAuditDetails(t, entry); !reflect.DeepEqual(got, want) {
				t.Errorf("body details = %#v, want %#v", got, want)
			}
			if got := truncateForAudit(tc.text); got != tc.want || !utf8.ValidString(got) {
				t.Errorf("legacy truncation = %q, want valid UTF-8 %q", got, tc.want)
			}
		})
	}
}

func TestAuditBodyCreateErrorPropagates(t *testing.T) {
	s, _, audits, _ := newAuditTestService()
	want := errors.New("audit insert failed")
	audits.err = fmt.Errorf("insert: %w", want)
	if err := s.writeLLMAdAuditLog(42, 1234, "reason", "text"); !errors.Is(err, want) {
		t.Errorf("writeLLMAdAuditLog error = %v, want %v", err, want)
	}
	requireAuditEntry(t, audits)
}

func TestAuditRejectFailureOnlyWarnsAndContinues(t *testing.T) {
	for _, kind := range []string{"message", "profile_bait"} {
		t.Run(kind, func(t *testing.T) {
			f := newGuestHandlerFixture()
			f.audits.err = errors.New("audit insert unavailable")
			approved := 0
			item := f.s.llmBatchItem(f.bot, guestTestMessage(false), func(context.Context) error {
				approved++
				return nil
			})
			if kind == "profile_bait" {
				event := auditProfileEvent()
				event.Mode = "block"
				item.OnProfileDetected(event)
			}
			item.OnReject(adfilter.RejectMeta{Kind: kind, IsFirst: true, BatchSize: 1, Reason: "advertising"})
			if approved != 0 || len(f.audits.snapshot()) != 1 {
				t.Errorf("audit failure changed rejection or duplicated audits: approved=%d audits=%d", approved, len(f.audits.snapshot()))
			}
			calls := f.client.snapshot()
			if len(calls) != 1 || calls[0].method != "sendMessage" || calls[0].params["chat_id"] != "42" || calls[0].params["text"] != "Your message was not forwarded because it was identified as advertising content." {
				t.Errorf("audit failure prevented block notification: %+v", calls)
			}
			if f.logs.FilterLevelExact(zap.WarnLevel).Len() != 1 {
				t.Errorf("audit failure warnings = %d, want 1", f.logs.FilterLevelExact(zap.WarnLevel).Len())
			}
		})
	}
}

func TestAuditBatchRejectCallbacksAuditAndNotifyOnce(t *testing.T) {
	for _, kind := range []string{"message", "profile_bait"} {
		t.Run(kind, func(t *testing.T) {
			f := newGuestHandlerFixture()
			approved := 0
			approve := func(context.Context) error { approved++; return nil }
			first, second := guestTestMessage(false), guestTestMessage(true)
			second.MessageId, second.Text = 53, "second body"
			items := []*adfilter.BatchedItem{f.s.llmBatchItem(f.bot, first, approve), f.s.llmBatchItem(f.bot, second, approve)}
			if kind == "profile_bait" {
				event := auditProfileEvent()
				event.Mode, event.MessageIDs, event.MessageCount = "block", []int64{52, 53}, 2
				// Batcher owns the once-per-batch profile event; rejections must not
				// add a legacy body audit for either message.
				items[0].OnProfileDetected(event)
			}
			for index, item := range items {
				item.OnReject(adfilter.RejectMeta{Kind: kind, IsFirst: index == 0, BatchSize: 2, Reason: "body reason"})
			}
			if approved != 0 {
				t.Errorf("rejected messages approved %d times", approved)
			}
			entries := f.audits.snapshot()
			if kind == "message" {
				if len(entries) != 2 {
					t.Fatalf("body audit count = %d, want one per message", len(entries))
				}
				for index, entry := range entries {
					details := decodeAuditDetails(t, entry)
					if entry.ActionType != models.AuditLogActionLLMAdBlocked || details["message_id"] != float64(52+index) || details["truncated_text"] != []string{"hello", "second body"}[index] || details["reason"] != "body reason" {
						t.Errorf("body audit lost per-message fields: %+v %v", entry, details)
					}
				}
			} else if len(entries) != 1 || entries[0].ActionType != models.AuditLogActionProfileBaitBlocked {
				t.Errorf("profile audit count/action = %+v, want one profile audit", entries)
			}
			calls := f.client.snapshot()
			if len(calls) != 1 || calls[0].params["text"] != "2 of your recent messages were not forwarded because they were identified as advertising content." {
				t.Errorf("want plural notice only on first callback, got %+v", calls)
			}
		})
	}
}

func TestAuditObserveCallbackFailureStillApproves(t *testing.T) {
	f := newGuestHandlerFixture()
	f.audits.err = errors.New("audit insert unavailable")
	forwardErr := errors.New("forward unavailable")
	approved := 0
	var approvalCtx context.Context
	item := f.s.llmBatchItem(f.bot, guestTestMessage(false), func(ctx context.Context) error {
		approved++
		approvalCtx = ctx
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) < 59*time.Second || time.Until(deadline) > 60*time.Second || ctx.Err() != nil {
			t.Errorf("approval context must be live with a 60-second timeout: deadline=%v err=%v", deadline, ctx.Err())
		}
		return forwardErr
	})
	item.OnProfileDetected(auditProfileEvent())
	item.OnApprove()
	if approved != 1 || approvalCtx == nil || !errors.Is(approvalCtx.Err(), context.Canceled) {
		t.Errorf("observe approval count/context = %d/%v, want once and canceled after callback", approved, approvalCtx)
	}
	entries := f.audits.snapshot()
	if len(entries) != 1 || entries[0].ActionType != models.AuditLogActionProfileBaitObserved || len(f.client.snapshot()) != 0 {
		t.Errorf("observe failure changed decision/audit/notice: entries=%+v api=%+v", entries, f.client.snapshot())
	}
	if f.logs.FilterLevelExact(zap.WarnLevel).Len() != 1 || f.logs.FilterLevelExact(zap.ErrorLevel).Len() != 1 {
		t.Errorf("audit/approve failures were not logged: %+v", f.logs.All())
	}
}

func TestAuditBatchCallbackNotificationFailureOnlyWarns(t *testing.T) {
	f := newGuestHandlerFixture()
	f.client.sendErr = errors.New("notification unavailable")
	f.audits.err = errors.New("audit insert unavailable")
	approved := 0
	item := f.s.llmBatchItem(f.bot, guestTestMessage(false), func(context.Context) error { approved++; return nil })
	item.OnReject(adfilter.RejectMeta{Kind: "message", IsFirst: true, BatchSize: 1})
	if approved != 0 || len(f.client.snapshot()) != 1 || len(f.audits.snapshot()) != 1 || f.logs.FilterLevelExact(zap.WarnLevel).Len() != 2 {
		t.Errorf("callback failures changed decision or did not warn: approved=%d trace=%v logs=%+v", approved, f.trace.snapshot(), f.logs.All())
	}
}

func auditProfileEvent() adfilter.ProfileEvent {
	return adfilter.ProfileEvent{
		Mode:          "observe",
		Model:         "test-model",
		PolicyVersion: "profile_bait_v1",
		CandidateRule: "short_greeting",
		BioStatus:     adfilter.ProfileStatusReady,
		FetchedAt:     time.Date(2026, time.October, 25, 12, 34, 56, 123000000, time.UTC),
		ProfileHash:   strings.Repeat("a", 64),
		Reason:        "commercial profile bait",
		Evidence:      []adfilter.ProfileEvidence{{Source: "bio", Quote: "commercial offer"}},
		MessageIDs:    []int64{43, 17, 29},
		MessageCount:  8,
		IDsTruncated:  true,
	}
}

func TestProfileAuditActionsAndMetadata(t *testing.T) {
	for _, tc := range []struct {
		mode       string
		action     models.AuditLogAction
		actionText string
	}{
		{"observe", models.AuditLogActionProfileBaitObserved, "profile_bait_observed"},
		{"block", models.AuditLogActionProfileBaitBlocked, "profile_bait_blocked"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			s, _, audits, _ := newAuditTestService()
			event := auditProfileEvent()
			event.Mode = tc.mode
			if err := s.writeProfileAdAuditLog(42, event); err != nil {
				t.Fatalf("writeProfileAdAuditLog: %v", err)
			}
			entry := requireAuditEntry(t, audits)
			if entry.ActionType != tc.action || string(tc.action) != tc.actionText || entry.ResourceType != "forwarder_bot" || entry.ResourceID != s.botID || entry.UserID != nil {
				t.Errorf("unexpected profile audit action/resource: %+v", entry)
			}
			// This exact whitelist also excludes full profile/input/model-response dumps.
			want := map[string]any{
				"bot_id": s.botID.String(), "guest_user_id": float64(42),
				"message_ids":   []any{float64(43), float64(17), float64(29)},
				"message_count": float64(8), "ids_truncated": true,
				"mode": tc.mode, "model": event.Model, "policy_version": event.PolicyVersion,
				"candidate_rule": event.CandidateRule, "bio_status": event.BioStatus,
				"profile_fetched_at": event.FetchedAt.Format(time.RFC3339Nano), "profile_hash": event.ProfileHash,
				"reason":   event.Reason,
				"evidence": []any{map[string]any{"source": "bio", "quote": "commercial offer"}},
			}
			if got := decodeAuditDetails(t, entry); !reflect.DeepEqual(got, want) {
				t.Errorf("profile details = %#v, want %#v", got, want)
			}
		})
	}
}

func TestProfileAuditRejectsInvalidMode(t *testing.T) {
	for _, mode := range []string{"off", "unknown", ""} {
		t.Run(mode, func(t *testing.T) {
			s, _, audits, _ := newAuditTestService()
			event := auditProfileEvent()
			event.Mode = mode
			if err := s.writeProfileAdAuditLog(42, event); err == nil {
				t.Error("invalid mode must return an error")
			}
			if len(audits.logs) != 0 {
				t.Errorf("Create calls = %d, want 0", len(audits.logs))
			}
		})
	}
}

func TestProfileAuditMessageIDsBoundedWithoutMutation(t *testing.T) {
	for _, tc := range []struct {
		name       string
		count      int
		truncated  bool
		wantLength int
		wantFlag   bool
	}{
		{"exactly 50", 50, false, 50, false},
		{"upstream truncation at 50", 50, true, 50, true},
		{"51 IDs", 51, false, 50, true},
		{"51 IDs already flagged", 51, true, 50, true},
		{"short upstream-truncated list", 3, true, 3, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, audits, _ := newAuditTestService()
			event := auditProfileEvent()
			event.MessageIDs = make([]int64, tc.count)
			for i := range event.MessageIDs {
				event.MessageIDs[i] = 1000 - int64(3*i)
			}
			event.MessageCount, event.IDsTruncated = 707, tc.truncated
			before := event
			before.MessageIDs = append([]int64(nil), event.MessageIDs...)
			before.Evidence = append([]adfilter.ProfileEvidence(nil), event.Evidence...)
			if err := s.writeProfileAdAuditLog(42, event); err != nil {
				t.Fatal(err)
			}
			var details struct {
				MessageIDs   []int64 `json:"message_ids"`
				MessageCount int     `json:"message_count"`
				IDsTruncated bool    `json:"ids_truncated"`
			}
			if err := json.Unmarshal([]byte(requireAuditEntry(t, audits).Details), &details); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(details.MessageIDs, before.MessageIDs[:tc.wantLength]) || details.MessageCount != 707 || details.IDsTruncated != tc.wantFlag {
				t.Errorf("unexpected bounded IDs/count/flag: %+v", details)
			}
			if !reflect.DeepEqual(event, before) {
				t.Error("profile event or its slices were mutated")
			}
		})
	}
}

func TestProfileAuditEvidenceCombinedRuneBudget(t *testing.T) {
	for _, tc := range []struct {
		name     string
		evidence []adfilter.ProfileEvidence
		want     []adfilter.ProfileEvidence
	}{
		{
			name:     "exactly 160 Unicode runes",
			evidence: []adfilter.ProfileEvidence{{Source: "display_name", Quote: strings.Repeat("界", 70)}, {Source: "bio", Quote: strings.Repeat("語", 90)}},
			want:     []adfilter.ProfileEvidence{{Source: "display_name", Quote: strings.Repeat("界", 70)}, {Source: "bio", Quote: strings.Repeat("語", 90)}},
		},
		{
			name:     "over 160 stops after partial second quote",
			evidence: []adfilter.ProfileEvidence{{Source: "username", Quote: strings.Repeat("界", 100)}, {Source: "bio", Quote: strings.Repeat("語", 100)}, {Source: "display_name", Quote: "must not persist"}},
			want:     []adfilter.ProfileEvidence{{Source: "username", Quote: strings.Repeat("界", 100)}, {Source: "bio", Quote: strings.Repeat("語", 60)}},
		},
		{
			name:     "first quote exhausts budget",
			evidence: []adfilter.ProfileEvidence{{Source: "bio", Quote: strings.Repeat("界", 161)}, {Source: "username", Quote: "must not persist"}},
			want:     []adfilter.ProfileEvidence{{Source: "bio", Quote: strings.Repeat("界", 160)}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, audits, _ := newAuditTestService()
			event := auditProfileEvent()
			event.Reason = strings.Repeat("理", 161)
			event.Evidence = tc.evidence
			before := append([]adfilter.ProfileEvidence(nil), event.Evidence...)
			if err := s.writeProfileAdAuditLog(42, event); err != nil {
				t.Fatal(err)
			}
			var details struct {
				Reason   string                     `json:"reason"`
				Evidence []adfilter.ProfileEvidence `json:"evidence"`
			}
			if err := json.Unmarshal([]byte(requireAuditEntry(t, audits).Details), &details); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(details.Evidence, tc.want) || details.Reason != strings.Repeat("理", 160) {
				t.Errorf("bounded evidence/reason = %+v, want evidence %+v and 160 reason runes", details, tc.want)
			}
			if !reflect.DeepEqual(event.Evidence, before) || event.Reason != strings.Repeat("理", 161) {
				t.Error("original evidence or reason was mutated")
			}
		})
	}
}

func TestProfileAuditRedactsLongContactsBeforeClipping(t *testing.T) {
	for _, tc := range []struct {
		name, contact, replacement string
	}{
		{"URL", "https://private.example/" + strings.Repeat("x", 220) + "?email=hidden@example.com&phone=+12025550199&user=@hidden_handle", "[url]"},
		{"email", strings.Repeat("x", 220) + "@private.example", "[email]"},
		{"phone", "+" + strings.Repeat("1", 220), "[phone]"},
		{"handle", "@" + strings.Repeat("x", 220), "[handle]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, audits, _ := newAuditTestService()
			event := auditProfileEvent()
			prefix := strings.Repeat("界", 150) + " "
			event.Reason = prefix + tc.contact
			event.Evidence = []adfilter.ProfileEvidence{
				{Source: "bio", Quote: prefix + tc.contact}, {Source: "display_name", Quote: strings.Repeat("続", 20)},
			}
			before := append([]adfilter.ProfileEvidence(nil), event.Evidence...)
			if err := s.writeProfileAdAuditLog(42, event); err != nil {
				t.Fatal(err)
			}
			entry := requireAuditEntry(t, audits)
			var details struct {
				Reason   string                     `json:"reason"`
				Evidence []adfilter.ProfileEvidence `json:"evidence"`
			}
			if err := json.Unmarshal([]byte(entry.Details), &details); err != nil {
				t.Fatal(err)
			}
			first := prefix + tc.replacement
			want := []adfilter.ProfileEvidence{
				{Source: "bio", Quote: first}, {Source: "display_name", Quote: strings.Repeat("続", 160-utf8.RuneCountInString(first))},
			}
			if details.Reason != first || !reflect.DeepEqual(details.Evidence, want) {
				t.Errorf("redact-before-clip result = %+v, want reason %q and evidence %+v", details, first, want)
			}
			if strings.Contains(entry.Details, tc.contact) || !reflect.DeepEqual(event.Evidence, before) || event.Reason != prefix+tc.contact {
				t.Error("raw contact persisted or input event mutated")
			}
		})
	}
}

func TestProfileAuditRedactsDottedPhoneInReasonAndEvidence(t *testing.T) {
	for _, mode := range []string{"observe", "block"} {
		t.Run(mode, func(t *testing.T) {
			s, _, audits, _ := newAuditTestService()
			event := auditProfileEvent()
			event.Mode = mode
			event.Reason = "contact +1.202.555.0199 now"
			event.Evidence = []adfilter.ProfileEvidence{{Source: "bio", Quote: "call +1.202.555.0199 today"}}
			if err := s.writeProfileAdAuditLog(42, event); err != nil {
				t.Fatal(err)
			}
			var details struct {
				Reason   string                     `json:"reason"`
				Evidence []adfilter.ProfileEvidence `json:"evidence"`
			}
			if err := json.Unmarshal([]byte(requireAuditEntry(t, audits).Details), &details); err != nil {
				t.Fatal(err)
			}
			if details.Reason != "contact [phone] now" {
				t.Errorf("persisted reason = %q, want whole dotted phone replaced", details.Reason)
			}
			wantEvidence := []adfilter.ProfileEvidence{{Source: "bio", Quote: "call [phone] today"}}
			if !reflect.DeepEqual(details.Evidence, wantEvidence) {
				t.Errorf("persisted evidence = %+v, want %+v", details.Evidence, wantEvidence)
			}
		})
	}
}

func TestProfileAuditRedactsPersistedJSONAndNeverLogsRawText(t *testing.T) {
	s, users, audits, logs := newAuditTestService()
	users.err = errors.New("lookup unavailable")
	event := auditProfileEvent()
	raw := "https://private.example/?email=hidden@example.com&phone=+12025550199&user=@hidden_handle hidden@example.com +1 (202) 555-0199 @hidden_handle"
	event.Reason = "contact " + raw + " " + strings.Repeat("理", 200)
	event.Evidence = []adfilter.ProfileEvidence{{Source: "bio", Quote: raw}}
	if err := s.writeProfileAdAuditLog(42, event); err != nil {
		t.Fatal(err)
	}
	entry := requireAuditEntry(t, audits)
	for _, forbidden := range []string{"private.example", "hidden@example.com", "+12025550199", "+1 (202) 555-0199", "@hidden_handle"} {
		if strings.Contains(entry.Details, forbidden) {
			t.Errorf("persisted raw contact %q", forbidden)
		}
	}
	for _, replacement := range []string{"[url]", "[email]", "[phone]", "[handle]"} {
		if !strings.Contains(entry.Details, replacement) {
			t.Errorf("missing redaction %s", replacement)
		}
	}
	details := decodeAuditDetails(t, entry)
	if utf8.RuneCountInString(details["reason"].(string)) != 160 {
		t.Error("reason must be clipped to 160 runes without ellipsis")
	}
	for _, forbiddenKey := range []string{"input", "messages", "sender_profile", "bio", "display_name", "username", "raw_response", "raw_model_response"} {
		if _, exists := details[forbiddenKey]; exists {
			t.Errorf("unexpected full-input/profile field %q", forbiddenKey)
		}
	}
	for _, logged := range logs.All() {
		encoded, err := json.Marshal(logged.ContextMap())
		if err != nil {
			t.Fatal(err)
		}
		for _, sensitive := range []string{raw, event.Reason, "hidden@example.com", "private.example", "@hidden_handle"} {
			if strings.Contains(logged.Message+string(encoded), sensitive) {
				t.Errorf("profile raw text leaked to logs: %q", sensitive)
			}
		}
	}
}

func TestProfileAuditCreateErrorsPropagateWithoutRawLogs(t *testing.T) {
	for _, mode := range []string{"observe", "block"} {
		t.Run(mode, func(t *testing.T) {
			s, users, audits, logs := newAuditTestService()
			users.err = errors.New("lookup unavailable")
			want := errors.New("audit insert unavailable")
			audits.err = fmt.Errorf("insert: %w", want)
			event := auditProfileEvent()
			event.Mode = mode
			event.Reason = "private raw profile reason"
			event.Evidence = []adfilter.ProfileEvidence{{Source: "bio", Quote: "private raw profile evidence"}}
			if err := s.writeProfileAdAuditLog(42, event); !errors.Is(err, want) {
				t.Errorf("writeProfileAdAuditLog error = %v, want %v", err, want)
			}
			requireAuditEntry(t, audits)
			for _, logged := range logs.All() {
				encoded, err := json.Marshal(logged.ContextMap())
				if err != nil {
					t.Fatal(err)
				}
				if strings.Contains(logged.Message+string(encoded), "private raw profile") {
					t.Error("audit failure logged raw profile text")
				}
			}
		})
	}
}

func TestProfileAuditMarshalErrorPreventsCreate(t *testing.T) {
	s, _, audits, _ := newAuditTestService()
	event := auditProfileEvent()
	event.FetchedAt = time.Date(10000, time.January, 1, 0, 0, 0, 0, time.UTC)
	err := s.writeProfileAdAuditLog(42, event)
	var marshalErr *json.MarshalerError
	if !errors.As(err, &marshalErr) {
		t.Errorf("error = %v, want JSON marshaler error", err)
	}
	if len(audits.logs) != 0 {
		t.Errorf("Create calls = %d, want 0", len(audits.logs))
	}
}

func TestRedactProfileEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, text, want string
	}{
		{"plain Unicode", "普通の挨拶", "普通の挨拶"},
		{"URL formats", "http://one.example/a HTTPS://two.example/b tg://resolve?domain=hidden www.three.example/c", "[url] [url] [url] [url]"},
		{"URL contact query", "https://private.example/?mail=hidden@example.com&phone=+12025550199&who=@hidden_handle", "[url]"},
		{"email", "write First.Last+tag@Example.COM now", "write [email] now"},
		{"phones", "call +1 (202) 555-0199 or 020 7946 0958", "call [phone] or [phone]"},
		{"dotted phone", "call +1.202.555.0199 now", "call [phone] now"},
		{"handles", "contact @hello_123 and @OtherName", "contact [handle] and [handle]"},
		{"bounded formats", "@ab 12345", "@ab 12345"},
		{"all contact types", "https://example.com/@hidden a@example.com +44 (20) 7946-0958 @hidden_handle", "[url] [email] [phone] [handle]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := redactProfileEvidence(tc.text); got != tc.want {
				t.Errorf("redactProfileEvidence = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestAuditClipRunesWithoutEllipsis(t *testing.T) {
	for _, tc := range []struct {
		name, text string
		max        int
		want       string
	}{
		{"empty", "", 3, ""},
		{"zero budget", "abc", 0, ""},
		{"below budget", "界é", 3, "界é"},
		{"exact budget", "界é字", 3, "界é字"},
		{"over budget", "界é字尾", 3, "界é字"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := clipAudit(tc.text, tc.max); got != tc.want || !utf8.ValidString(got) {
				t.Errorf("clipAudit = %q, want valid UTF-8 %q", got, tc.want)
			}
		})
	}
}
