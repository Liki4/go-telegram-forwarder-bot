package moderation

import (
	"context"
	"testing"
	"time"

	"go-telegram-forwarder-bot/internal/models"

	"github.com/PaulSonOfLars/gotgbot/v2"
	"github.com/google/uuid"
)

func TestChallengeBoundsAndIsolation(t *testing.T) {
	f := newFixture(t, "strict")
	for i := range 12 {
		f.send(t, msg(int64(i+1), "hello"), "")
	}
	s, box, err := f.load(f.id, 42)
	if err != nil || len(box.Pending) != 10 || len(f.calls) != 2 {
		t.Fatalf("pending=%d prompts=%d err=%v", len(box.Pending), len(f.calls), err)
	}
	f.now = f.now.Add(61 * time.Second)
	f.send(t, msg(13, "hello"), "")
	if len(f.calls) != 3 {
		t.Error("a full buffer prevents resending a lost challenge")
	}
	if err := f.Consume(s.Session); err != nil {
		t.Fatal(err)
	}
	other := uuid.New()
	if err := f.db.Create(&models.ForwarderBot{ID: other}).Error; err != nil {
		t.Fatal(err)
	}
	s, _, err = f.load(other, 42)
	if err != nil || s.VerifiedUntil > 0 {
		t.Fatal("verification leaked across bots")
	}
}

func TestManualSpamIsBotScopedAndRevocable(t *testing.T) {
	f := newFixture(t, "basic")
	text := "example reusable long text reported by an operator as spam"
	f.send(t, msg(1, text), "")
	f.flush(t)
	if _, err := f.Manage(f.id, 88, "spam", 42, 1); err != nil {
		t.Fatal(err)
	}
	f.send(t, msg(2, text), "")
	f.flush(t)
	if !f.state(t).Held || len(f.sent) != 1 {
		t.Fatal("confirmed material was delivered")
	}
	if _, err := f.Manage(f.id, 88, "unspam", 42, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Manage(f.id, 88, "discard", 42, 0); err != nil {
		t.Fatal(err)
	}
	f.send(t, msg(3, text), "")
	f.flush(t)
	if len(f.sent) != 2 {
		t.Fatal("operator could not revoke fingerprint")
	}
}

func TestGlobalRuleCannotBeOverriddenByModeOff(t *testing.T) {
	f := newFixture(t, "off")
	f.cfg.AdFilter.Enabled = true
	f.send(t, msg(1, "https://example.org"), "link")
	f.flush(t)
	if len(f.sent) != 0 {
		t.Fatal("bot setting bypassed operator's global restriction")
	}
}

func TestReplyDoesNotReachRemovedRecipient(t *testing.T) {
	f := newFixture(t, "basic")
	m := msg(3, "private")
	m.ReplyToMessage = msg(17, "orig")
	f.send(t, m, "", 501)
	f.flush(t)
	if len(f.sent) != 0 {
		t.Fatal("a former recipient got a queued guest reply")
	}
}

func TestWorkerResumesPendingAndStops(t *testing.T) {
	f := newFixture(t, "basic")
	f.send(t, msg(1, "hello"), "")
	f.now = f.now.Add(7 * time.Second)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() { f.Run(ctx); close(done) }()
	deadline := time.After(3 * time.Second)
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-deadline:
			t.Fatal("worker did not drain")
		case <-ticker.C:
			if f.state(t).Due == 0 {
				cancel()
				<-done
				if len(f.sent) != 1 {
					t.Fatalf("sent=%v", f.sent)
				}
				return
			}
		}
	}
}

func TestEditedHoldCannotBeReleasedByStaleReview(t *testing.T) {
	f := newFixture(t, "basic")
	f.send(t, msg(1, "出售频道 https://t.me/xxx"), "")
	f.flush(t)
	s := f.state(t)
	if !s.Held {
		t.Fatal("not held")
	}
	m := msg(1, "new text")
	m.EditDate = 20
	if err := f.Receive(context.Background(), f.id, m, nil, "", true); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Manage(f.id, 1, "allow", 42, s.Version); err != nil {
		t.Fatal(err)
	}
	if !f.state(t).Held {
		t.Fatal("released unreviewed edit")
	}
}

func TestStrictPromotionLinksDontLeaveStickerOrGreeting(t *testing.T) {
	f := newFixture(t, "strict")
	f.send(t, msg(1, "你好"), "")
	f.send(t, msg(2, "https://t.me/invite_ad"), "link")
	m := msg(3, "")
	m.Sticker = &gotgbot.Sticker{FileId: "hello"}
	f.send(t, m, "")
	if err := f.Consume(f.state(t).Session); err != nil {
		t.Fatal(err)
	}
	f.flush(t)
	if len(f.sent) > 0 || !f.state(t).Held {
		t.Fatalf("leaked %v", f.sent)
	}
}

func TestStrictChecksAwaitingGuestBeforePromo(t *testing.T) {
	f := newFixture(t, "strict")
	f.send(t, msg(1, "hi"), "")
	s := f.state(t)
	if err := f.Consume(s.Session); err != nil {
		t.Fatal(err)
	}
	f.send(t, msg(2, "https://t.me/private"), "")
	m := msg(3, "")
	m.Sticker = &gotgbot.Sticker{FileId: "hello"}
	f.send(t, m, "")
	f.flush(t)
	if len(f.sent) > 0 {
		t.Fatal("early verification lost the session evidence")
	}
}

func TestShutdownDoesNotFlushPending(t *testing.T) {
	f := newFixture(t, "basic")
	f.send(t, msg(1, "pending"), "")
	f.now = f.now.Add(time.Minute)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	f.Run(ctx)
	if len(f.sent) != 0 || f.state(t).Due == 0 {
		t.Fatal("unreviewed delivery at shutdown")
	}
}

func TestStartChallengeIsNotAForwardedMessage(t *testing.T) {
	f := newFixture(t, "strict")
	if err := f.Start(context.Background(), f.id, msg(1, "/start")); err != nil {
		t.Fatal(err)
	}
	s, box, err := f.load(f.id, 42)
	if err != nil || s.Session == "" || len(box.Pending) != 0 {
		t.Fatalf("invalid /start: %d queued, err=%v", len(box.Pending), err)
	}
	if err := f.Consume(s.Session); err != nil {
		t.Fatal(err)
	}
	f.flush(t)
	if f.state(t).Due != 0 || len(f.sent) > 0 {
		t.Fatal("/start became a job")
	}
	f.send(t, msg(2, "hi"), "")
	f.flush(t)
	if len(f.sent) != 1 || f.sent[0] != 2 {
		t.Fatalf("verified visitor blocked %v", f.sent)
	}
}

func TestIngressBudgetBoundsWorkBeforeDatabase(t *testing.T) {
	f := newFixture(t, "strict")
	lookups := 0
	f.blacklisted = func(uuid.UUID, int64) (bool, error) { lookups++; return false, nil }
	for i := range 100 {
		f.send(t, msg(int64(i+1), "hi"), "")
	}
	if lookups > 32 {
		t.Fatalf("unbounded database checks: %d", lookups)
	}
	f.now = f.now.Add(11 * time.Second)
	before := lookups
	f.send(t, msg(101, "hi"), "")
	if lookups <= before {
		t.Fatal("ingress budget did not recover")
	}
}
