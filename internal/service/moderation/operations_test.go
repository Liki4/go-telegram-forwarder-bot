package moderation

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"go-telegram-forwarder-bot/internal/models"
	"go-telegram-forwarder-bot/internal/service/adfilter"
)

type classifier func(context.Context, []byte) (adfilter.SessionVerdict, error)

func (c classifier) Classify(ctx context.Context, raw []byte) (adfilter.SessionVerdict, error) {
	return c(ctx, raw)
}

func (f *fixture) enableAI(t *testing.T) {
	t.Helper()
	f.cfg.LLMAdFilter.Provider = "openai"
	f.cfg.LLMAdFilter.Model = "test"
	f.cfg.LLMAdFilter.APIKey = "test"
	if err := f.db.Model(&models.ForwarderBot{}).Where("id = ?", f.id).Update("llm_ad_filter_enabled", true).Error; err != nil {
		t.Fatal(err)
	}
}

func TestClassifierFailureQuarantinesAndIsRecoverable(t *testing.T) {
	f := newFixture(t, "strict")
	f.enableAI(t)
	calls := 0
	f.llm = classifier(func(_ context.Context, raw []byte) (adfilter.SessionVerdict, error) {
		calls++
		if !strings.Contains(string(raw), "hello") {
			t.Fatalf("missing context: %s", raw)
		}
		return adfilter.SessionVerdict{}, errors.New("503")
	})
	f.send(t, msg(1, "hello"), "")
	f.flush(t)
	if calls != 0 || len(f.calls) != 1 {
		t.Fatal("paid review or profile before verification")
	}
	if err := f.Consume(f.state(t).Session); err != nil {
		t.Fatal(err)
	}
	for range 4 {
		f.flush(t)
	}
	if calls != 3 || len(f.sent) > 0 || !f.state(t).Held || !strings.Contains(f.Status(f.id), "error") {
		t.Fatalf("calls=%d sent=%v status=%v", calls, f.sent, f.Status(f.id))
	}
	if _, err := f.Manage(f.id, 9000, "allow", 42, f.state(t).Version); err != nil {
		t.Fatal(err)
	}
	f.flush(t)
	if len(f.sent) != 1 {
		t.Fatal("approved message not released")
	}
}

func TestAllowCannotCoverFutureMessages(t *testing.T) {
	f := newFixture(t, "basic")
	f.send(t, msg(1, "低价出售频道 https://t.me/abc"), "")
	f.flush(t)
	if !f.state(t).Held {
		t.Fatal("expected hold")
	}
	if _, err := f.Manage(f.id, 1, "allow", 42, f.state(t).Version); err != nil {
		t.Fatal(err)
	}
	f.send(t, msg(2, "低价出售频道 https://t.me/def"), "")
	f.flush(t)
	if len(f.sent) != 0 {
		t.Fatal("moderator did not approve the second message")
	}
}

func TestReliableHistoryOnlyAndForcedReverification(t *testing.T) {
	f := newFixture(t, "strict")
	for i, d := range []models.MessageDirection{"inbound", "outbound", "outbound"} {
		if err := f.db.Create(&models.MessageMapping{BotID: f.id, GuestChatID: 42, GuestMessageID: int64(i + 11), Direction: d}).Error; err != nil {
			t.Fatal(err)
		}
	}
	f.send(t, msg(1, "hello"), "")
	f.flush(t)
	if len(f.sent) != 1 {
		t.Fatal("established conversation challenged")
	}
	if _, err := f.Manage(f.id, 1, "reverify", 42, 0); err != nil {
		t.Fatal(err)
	}
	f.send(t, msg(2, "hello"), "")
	f.flush(t)
	if len(f.sent) != 1 || f.state(t).Session == "" {
		t.Fatal("missing challenge")
	}
	f.now = f.now.Add(11 * time.Minute)
	f.cleanup()
	if f.state(t).Payload != "" {
		t.Fatal("expired messages not purged")
	}
}

func TestEditDuringReviewInvalidatesApproval(t *testing.T) {
	f := newFixture(t, "balanced")
	f.enableAI(t)
	f.llm = classifier(func(ctx context.Context, data []byte) (adfilter.SessionVerdict, error) {
		edit := msg(4, "edit")
		edit.EditDate = 11
		if err := f.Receive(ctx, f.id, edit, nil, "link", true); err != nil {
			t.Fatal(err)
		}
		return adfilter.SessionVerdict{Verdict: "NORMAL"}, nil
	})
	f.send(t, msg(4, "hello"), "")
	f.now = f.now.Add(4 * time.Second)
	err := f.process(context.Background(), f.state(t))
	if !errors.Is(err, errStale) || len(f.sent) != 0 {
		t.Fatalf("stale result: %v %v", err, f.sent)
	}
}

func TestShadowAloneNeverBlocks(t *testing.T) {
	f := newFixture(t, "balanced")
	f.enableAI(t)
	f.cfg.AntiSpam.Decision.Shadow = true
	called := false
	f.decision = classifier(func(context.Context, []byte) (adfilter.SessionVerdict, error) {
		called = true
		return adfilter.SessionVerdict{Verdict: "AD"}, nil
	})
	f.send(t, msg(2, "hello"), "")
	f.flush(t)
	if !called || len(f.sent) != 1 {
		t.Fatal("shadow model changed delivery")
	}
}
