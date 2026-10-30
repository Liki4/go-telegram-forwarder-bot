package adfilter

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func TestBatcherProfileModes(t *testing.T) {
	for _, mode := range []string{"observe", "block"} {
		t.Run(mode, func(t *testing.T) {
			cfg := profileInspectorTestConfig()
			cfg.ProfileBait.Mode = mode
			var bodyCalls, profileCalls, loads atomic.Int32
			inspector := NewProfileInspector(cfg, profileJudgeFunc(func(_ context.Context, in ProfileInput) (ProfileVerdict, error) {
				profileCalls.Add(1)
				if bodyCalls.Load() != 1 {
					t.Error("profile was judged before the body")
				}
				return profileInspectorTestAD(in), nil
			}), zap.NewNop())
			items := profileInspectorTestItems("你好", "哥")
			for _, item := range items {
				item.ProfileLoader = func(context.Context) (string, error) {
					loads.Add(1)
					return "profile bio", nil
				}
			}
			callbacks := batcherTestRecord(items)
			b := NewBatcher(judgeFunc(func(_ context.Context, text string) (Result, error) {
				bodyCalls.Add(1)
				if text != "你好\n---\n哥" {
					t.Errorf("body input = %q, want only the combined message text", text)
				}
				return Result{Raw: "NORMAL body response"}, nil
			}), time.Hour, zap.NewNop(), WithProfileInspector(inspector))

			b.dispatch(profileResolverTestKey(1, 42), items, true)

			if mode == "observe" {
				callbacks.check(t, 2, 0, 1)
			} else {
				callbacks.check(t, 0, 2, 1)
				for i, meta := range callbacks.metas {
					if meta.Kind != "profile_bait" || meta.Reason != "profile-bait advertising" || meta.BatchSize != 2 || meta.IsFirst != (i == 0) {
						t.Errorf("item %d rejection = %+v, want safe profile rejection with one first item", i, meta)
					}
				}
			}
			if bodyCalls.Load() != 1 || profileCalls.Load() != 1 || loads.Load() != 1 {
				t.Errorf("body/profile/loader calls = %d/%d/%d, want 1/1/1", bodyCalls.Load(), profileCalls.Load(), loads.Load())
			}
			if callbacks.detected[0].Load() != 1 || callbacks.detected[1].Load() != 0 {
				t.Error("profile event must go only to the first non-nil callback")
			}
			if len(callbacks.events) != 1 || callbacks.events[0].Mode != mode || callbacks.events[0].MessageCount != 2 {
				t.Errorf("profile events = %+v, want one %s event for two items", callbacks.events, mode)
			}
		})
	}
}

func TestBatcherConstructorOptions(t *testing.T) {
	judge := judgeFunc(func(context.Context, string) (Result, error) { return Result{}, nil })
	logger := zap.NewNop()
	for _, window := range []time.Duration{0, -time.Second, 17 * time.Millisecond} {
		b := NewBatcher(judge, window, logger)
		wantWindow := window
		if wantWindow <= 0 {
			wantWindow = 5 * time.Second
		}
		if b.window != wantWindow || b.judgeTimeout != 30*time.Second || b.logger != logger || b.judge == nil || b.batches == nil || len(b.batches) != 0 || b.profileInspector != nil {
			t.Errorf("legacy constructor did not preserve its defaults for window %s", window)
		}
	}

	inspector := NewProfileInspector(profileInspectorTestConfig(), nil, logger)
	var sawConstructedBatcher bool
	var option BatcherOption = func(b *Batcher) {
		sawConstructedBatcher = b.window == 5*time.Second && b.judgeTimeout == 30*time.Second && b.batches != nil && b.logger == logger && b.judge != nil && b.profileInspector == inspector
	}
	b := NewBatcher(judge, 0, logger, nil, WithProfileInspector(nil), WithProfileInspector(inspector), option, nil)
	if !sawConstructedBatcher || b.profileInspector != inspector {
		t.Error("options were not applied in order after construction")
	}
	WithProfileInspector(nil)(b)
	if b.profileInspector != nil {
		t.Error("WithProfileInspector(nil) did not clear the inspector")
	}
}

func TestBatcherBodyDecisionIsFirst(t *testing.T) {
	for _, tt := range []struct {
		name      string
		texts     []string
		runJudge  bool
		result    Result
		err       error
		wantBody  int32
		wantInput string
	}{
		{name: "body AD", texts: []string{" 你好 ", "哥"}, runJudge: true, result: Result{IsAd: true, Reason: "body advertisement", Raw: "AD body response"}, wantBody: 1, wantInput: "你好\n---\n哥"},
		{name: "body error overrides AD", texts: []string{"你好", "哥"}, runJudge: true, result: Result{IsAd: true}, err: errors.New("body judge failed"), wantBody: 1, wantInput: "你好\n---\n哥"},
		{name: "empty combined body", texts: []string{" \n\t", ""}, runJudge: true},
		{name: "shutdown bypass", texts: []string{"你好", "哥"}},
		{name: "empty batch", runJudge: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := profileInspectorTestConfig()
			cfg.ProfileBait.Mode = "block"
			var bodyCalls, profileCalls, loads atomic.Int32
			inspector := NewProfileInspector(cfg, profileJudgeFunc(func(_ context.Context, in ProfileInput) (ProfileVerdict, error) {
				profileCalls.Add(1)
				return profileInspectorTestAD(in), nil
			}), zap.NewNop())
			items := profileInspectorTestItems(tt.texts...)
			for _, item := range items {
				item.ProfileLoader = func(context.Context) (string, error) {
					loads.Add(1)
					return "bio", nil
				}
			}
			callbacks := batcherTestRecord(items)
			b := NewBatcher(judgeFunc(func(_ context.Context, text string) (Result, error) {
				bodyCalls.Add(1)
				if text != tt.wantInput {
					t.Errorf("body input = %q, want %q", text, tt.wantInput)
				}
				return tt.result, tt.err
			}), time.Hour, zap.NewNop(), WithProfileInspector(inspector))

			b.dispatch(profileResolverTestKey(1, 42), items, tt.runJudge)

			if tt.result.IsAd && tt.err == nil {
				callbacks.check(t, 0, len(items), 0)
				for i, meta := range callbacks.metas {
					if meta.Kind != "message" || meta.Reason != tt.result.Reason || meta.BatchSize != len(items) || meta.IsFirst != (i == 0) {
						t.Errorf("item %d body rejection = %+v", i, meta)
					}
				}
			} else {
				callbacks.check(t, len(items), 0, 0)
			}
			if bodyCalls.Load() != tt.wantBody || profileCalls.Load() != 0 || loads.Load() != 0 {
				t.Errorf("body/profile/loader calls = %d/%d/%d, want %d/0/0", bodyCalls.Load(), profileCalls.Load(), loads.Load(), tt.wantBody)
			}
		})
	}
}

func TestBatcherProfileSkipped(t *testing.T) {
	for _, tt := range []struct {
		name         string
		nilInspector bool
		off          bool
		alter        func([]*BatchedItem)
	}{
		{name: "nil inspector", nilInspector: true},
		{name: "off inspector", off: true},
		{name: "legacy sender", alter: func(items []*BatchedItem) {
			for _, item := range items {
				item.Sender = SenderSnapshot{}
			}
		}},
		{name: "ineligible first sender", alter: func(items []*BatchedItem) { items[0].Sender.Eligible = false }},
		{name: "substantive followup beyond max chars", alter: func(items []*BatchedItem) { items[1].Text = "怎么配置机器人转发消息？" }},
		{name: "media with greeting caption", alter: func(items []*BatchedItem) { items[0].HasMedia = true }},
		{name: "media after greeting", alter: func(items []*BatchedItem) { items[1].HasMedia = true }},
		{name: "captionless media after greeting", alter: func(items []*BatchedItem) { items[1].HasMedia, items[1].Text = true, "" }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := profileInspectorTestConfig()
			cfg.ProfileBait.Mode, cfg.MaxTextChars = "block", 1
			if tt.off {
				cfg.ProfileBait.Mode = "off"
			}
			var bodyCalls, profileCalls, loads atomic.Int32
			inspector := NewProfileInspector(cfg, profileJudgeFunc(func(_ context.Context, in ProfileInput) (ProfileVerdict, error) {
				profileCalls.Add(1)
				return profileInspectorTestAD(in), nil
			}), zap.NewNop())
			if tt.nilInspector {
				inspector = nil
			}
			items := profileInspectorTestItems("你好", "哥")
			if tt.alter != nil {
				tt.alter(items)
			}
			for _, item := range items {
				item.ProfileLoader = func(context.Context) (string, error) {
					loads.Add(1)
					return "bio", nil
				}
			}
			callbacks := batcherTestRecord(items)
			wantInput := combineText(items)
			b := NewBatcher(judgeFunc(func(_ context.Context, text string) (Result, error) {
				bodyCalls.Add(1)
				if text != wantInput {
					t.Errorf("body input = %q, want exact combineText output %q", text, wantInput)
				}
				return Result{}, nil
			}), time.Hour, zap.NewNop(), WithProfileInspector(inspector))

			b.dispatch(profileResolverTestKey(1, 42), items, true)

			callbacks.check(t, 2, 0, 0)
			if bodyCalls.Load() != 1 || profileCalls.Load() != 0 || loads.Load() != 0 {
				t.Errorf("body/profile/loader calls = %d/%d/%d, want 1/0/0", bodyCalls.Load(), profileCalls.Load(), loads.Load())
			}
		})
	}
}

func TestBatcherProfileFailOpen(t *testing.T) {
	for _, mode := range []string{"observe", "block"} {
		for _, outcome := range []string{"NORMAL", "provider error", "cancelled error", "expired body context"} {
			t.Run(mode+"/"+outcome, func(t *testing.T) {
				cfg := profileInspectorTestConfig()
				cfg.ProfileBait.Mode = mode
				var bodyCalls, profileCalls, loads atomic.Int32
				inspector := NewProfileInspector(cfg, profileJudgeFunc(func(_ context.Context, in ProfileInput) (ProfileVerdict, error) {
					profileCalls.Add(1)
					switch outcome {
					case "provider error":
						return profileInspectorTestAD(in), errors.New("profile provider failed")
					case "cancelled error":
						return profileInspectorTestAD(in), context.Canceled
					default:
						return ProfileVerdict{Verdict: profileVerdictNormal}, nil
					}
				}), zap.NewNop())
				items := profileInspectorTestItems("你好", "哥")
				items[1].ProfileLoader = func(context.Context) (string, error) {
					loads.Add(1)
					return "bio", nil
				}
				callbacks := batcherTestRecord(items)
				b := NewBatcher(judgeFunc(func(context.Context, string) (Result, error) {
					bodyCalls.Add(1)
					return Result{}, nil
				}), time.Hour, zap.NewNop(), WithProfileInspector(inspector))
				wantProfile := int32(1)
				if outcome == "expired body context" {
					b.judgeTimeout, wantProfile = 0, 0
				}

				b.dispatch(profileResolverTestKey(1, 42), items, true)

				callbacks.check(t, 2, 0, 0)
				if bodyCalls.Load() != 1 || profileCalls.Load() != wantProfile || loads.Load() != wantProfile {
					t.Errorf("body/profile/loader calls = %d/%d/%d, want 1/%d/%d", bodyCalls.Load(), profileCalls.Load(), loads.Load(), wantProfile, wantProfile)
				}
			})
		}
	}
}

func TestBatcherProfileSharesBodyContextAndDeadline(t *testing.T) {
	for _, lateAD := range []bool{false, true} {
		t.Run(fmt.Sprintf("late_AD=%t", lateAD), func(t *testing.T) {
			testCtx := profileResolverTestContext(t)
			cfg := profileInspectorTestConfig()
			cfg.ProfileBait.Mode = "block"
			var bodyCtx context.Context
			var bodyDeadline time.Time
			var profileCalls atomic.Int32
			inspector := NewProfileInspector(cfg, profileJudgeFunc(func(ctx context.Context, in ProfileInput) (ProfileVerdict, error) {
				profileCalls.Add(1)
				deadline, ok := ctx.Deadline()
				if ctx != bodyCtx || !ok || !deadline.Equal(bodyDeadline) {
					t.Error("profile judge received a new context or deadline instead of the body's remaining budget")
					return ProfileVerdict{}, context.Canceled
				}
				select {
				case <-ctx.Done():
				case <-testCtx.Done():
					t.Error("profile judge did not finish within the test deadline")
					return ProfileVerdict{}, testCtx.Err()
				}
				if lateAD {
					return profileInspectorTestAD(in), nil
				}
				return ProfileVerdict{}, ctx.Err()
			}), zap.NewNop())
			items := profileInspectorTestItems("你好", "哥")
			callbacks := batcherTestRecord(items)
			b := NewBatcher(judgeFunc(func(ctx context.Context, _ string) (Result, error) {
				bodyCtx = ctx
				var ok bool
				bodyDeadline, ok = ctx.Deadline()
				if !ok {
					t.Error("body judge context has no deadline")
				}
				return Result{}, nil
			}), time.Hour, zap.NewNop(), WithProfileInspector(inspector))
			b.judgeTimeout = 100 * time.Millisecond

			b.dispatch(profileResolverTestKey(1, 42), items, true)

			callbacks.check(t, 2, 0, 0)
			if profileCalls.Load() != 1 || !errors.Is(bodyCtx.Err(), context.DeadlineExceeded) {
				t.Errorf("profile calls = %d, body context error = %v, want one bounded inspection", profileCalls.Load(), bodyCtx.Err())
			}
		})
	}
}

func TestBatcherProfileEventCallbackSelection(t *testing.T) {
	for _, mode := range []string{"observe", "block"} {
		for _, noCallback := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/no_callback=%t", mode, noCallback), func(t *testing.T) {
				cfg := profileInspectorTestConfig()
				cfg.ProfileBait.Mode = mode
				inspector := NewProfileInspector(cfg, profileJudgeFunc(func(_ context.Context, in ProfileInput) (ProfileVerdict, error) {
					return profileInspectorTestAD(in), nil
				}), zap.NewNop())
				items := profileInspectorTestItems("你好", "哥")
				callbacks := batcherTestRecord(items)
				items[0].OnProfileDetected = nil
				wantEvents := 1
				if noCallback {
					items[1].OnProfileDetected, wantEvents = nil, 0
				}
				b := NewBatcher(judgeFunc(func(context.Context, string) (Result, error) {
					return Result{}, nil
				}), time.Hour, zap.NewNop(), WithProfileInspector(inspector))

				b.dispatch(profileResolverTestKey(1, 42), items, true)

				if mode == "observe" {
					callbacks.check(t, 2, 0, wantEvents)
				} else {
					callbacks.check(t, 0, 2, wantEvents)
					for i, meta := range callbacks.metas {
						if meta.IsFirst != (i == 0) || meta.Kind != "profile_bait" || meta.BatchSize != 2 {
							t.Errorf("item %d notification metadata = %+v", i, meta)
						}
					}
				}
				if callbacks.detected[0].Load() != 0 || callbacks.detected[1].Load() != int32(wantEvents) {
					t.Error("event was not delivered exactly once to the next non-nil callback")
				}
			})
		}
	}
}

func TestBatcherProfilePrivacy(t *testing.T) {
	const (
		nameSentinel   = "PRIVATE_PROFILE_NAME_SENTINEL"
		bioSentinel    = "PRIVATE_PROFILE_BIO_SENTINEL"
		reasonSentinel = "PRIVATE_PROFILE_REASON_SENTINEL"
		errorSentinel  = "PRIVATE_PROFILE_PROVIDER_ERROR_SENTINEL"
		bodyRaw        = "original body NORMAL raw response"
	)
	for _, outcome := range []string{"observe", "block", "provider error"} {
		t.Run(outcome, func(t *testing.T) {
			core, logs := observer.New(zap.DebugLevel)
			logger := zap.New(core)
			cfg := profileInspectorTestConfig()
			cfg.ProfileBait.Mode = "block"
			if outcome == "observe" {
				cfg.ProfileBait.Mode = "observe"
			}
			inspector := NewProfileInspector(cfg, profileJudgeFunc(func(_ context.Context, in ProfileInput) (ProfileVerdict, error) {
				verdict := ProfileVerdict{
					Verdict: profileVerdictAD, Reason: reasonSentinel,
					Evidence: []ProfileEvidence{{Source: profileEvidenceDisplay, Quote: in.Sender.DisplayName}, {Source: profileEvidenceBio, Quote: in.Sender.Bio}},
				}
				if in.Sender.DisplayName != "开户返佣 "+nameSentinel || in.Sender.Bio != bioSentinel {
					t.Error("privacy test did not exercise the raw profile fields")
				}
				if outcome == "provider error" {
					return verdict, errors.New(errorSentinel)
				}
				return verdict, nil
			}), logger)
			items := profileInspectorTestItems("你好", "哥")
			for _, item := range items {
				item.Sender.DisplayName = "开户返佣 " + nameSentinel
				item.ProfileLoader = func(context.Context) (string, error) { return bioSentinel, nil }
			}
			callbacks := batcherTestRecord(items)
			b := NewBatcher(judgeFunc(func(_ context.Context, text string) (Result, error) {
				if text != "你好\n---\n哥" {
					t.Errorf("profile data entered the body prompt: %q", text)
				}
				return Result{Raw: bodyRaw}, nil
			}), time.Hour, logger, WithProfileInspector(inspector))

			b.dispatch(profileResolverTestKey(1, 42), items, true)

			message := "adfilter batcher: classified NORMAL"
			if outcome == "block" {
				callbacks.check(t, 0, 2, 1)
				message = "adfilter batcher: classified AD, dropping batch"
				for _, meta := range callbacks.metas {
					if meta.Reason != "profile-bait advertising" || meta.Kind != "profile_bait" {
						t.Errorf("profile rejection did not use fixed safe metadata: %+v", meta)
					}
				}
			} else if outcome == "observe" {
				callbacks.check(t, 2, 0, 1)
			} else {
				callbacks.check(t, 2, 0, 0)
			}
			if outcome != "provider error" {
				if len(callbacks.events) != 1 || callbacks.events[0].Reason != reasonSentinel || len(callbacks.events[0].Evidence) != 2 || callbacks.events[0].Evidence[1].Quote != bioSentinel {
					t.Error("the transient event callback did not receive the original profile evidence")
				}
			}
			decisions := logs.FilterMessage(message).All()
			if len(decisions) != 1 || decisions[0].ContextMap()["raw"] != bodyRaw {
				t.Errorf("body Raw was changed or replaced in decision logs: %+v", decisions)
			}
			for _, entry := range logs.All() {
				logged := fmt.Sprint(entry.Message, entry.ContextMap())
				for _, sentinel := range []string{nameSentinel, bioSentinel, reasonSentinel, errorSentinel} {
					if strings.Contains(logged, sentinel) {
						t.Errorf("raw profile data leaked into logs: %s", logged)
					}
				}
			}
		})
	}
}

func TestBatcherBodyRawAndReasonUnchanged(t *testing.T) {
	for _, isAd := range []bool{false, true} {
		t.Run(fmt.Sprintf("AD=%t", isAd), func(t *testing.T) {
			core, logs := observer.New(zap.DebugLevel)
			result := Result{IsAd: isAd, Reason: "original body reason", Raw: "original body raw"}
			items := profileInspectorTestItems("body message")
			callbacks := batcherTestRecord(items)
			b := NewBatcher(judgeFunc(func(context.Context, string) (Result, error) { return result, nil }), time.Hour, zap.New(core))

			b.dispatch(profileResolverTestKey(1, 42), items, true)

			if isAd {
				callbacks.check(t, 0, 1, 0)
				if callbacks.metas[0] != (RejectMeta{IsFirst: true, BatchSize: 1, Reason: result.Reason, Kind: "message"}) {
					t.Errorf("body rejection metadata changed: %+v", callbacks.metas[0])
				}
			} else {
				callbacks.check(t, 1, 0, 0)
			}
			entries := logs.All()
			if len(entries) != 1 || entries[0].ContextMap()["raw"] != result.Raw || (isAd && entries[0].ContextMap()["reason"] != result.Reason) {
				t.Errorf("legacy body result logging changed: %+v", entries)
			}
		})
	}
}

func TestBatcherSubmitKeyIsolation(t *testing.T) {
	keys := []BatchKey{profileResolverTestKey(1, 42), profileResolverTestKey(1, 43), profileResolverTestKey(2, 42)}
	var inputs []string
	b := NewBatcher(judgeFunc(func(_ context.Context, text string) (Result, error) {
		inputs = append(inputs, text)
		return Result{}, nil
	}), time.Hour, zap.NewNop())
	t.Cleanup(b.FlushAll)
	groups := make([][]*BatchedItem, len(keys))
	callbacks := make([]*batcherTestCallbacks, len(keys))
	for i := range keys {
		groups[i] = profileInspectorTestItems(fmt.Sprintf("key %d first", i), fmt.Sprintf("key %d second", i))
		callbacks[i] = batcherTestRecord(groups[i])
	}
	for item := 0; item < 2; item++ {
		for i, key := range keys {
			b.Submit(key, groups[i][item])
		}
	}
	states := make(map[BatchKey]*batchState, len(keys))
	b.mu.Lock()
	if len(b.batches) != len(keys) {
		t.Errorf("pending batches = %d, want one per bot/user key", len(b.batches))
	}
	for key, state := range b.batches {
		states[key] = state
		state.timer.Stop()
	}
	b.mu.Unlock()

	for _, key := range keys {
		b.flush(key, states[key])
	}

	if len(inputs) != len(keys) {
		t.Fatalf("body calls = %d, want %d isolated batches", len(inputs), len(keys))
	}
	for i := range keys {
		callbacks[i].check(t, 2, 0, 0)
		want := fmt.Sprintf("key %d first\n---\nkey %d second", i, i)
		if inputs[i] != want {
			t.Errorf("key %d input = %q, want %q", i, inputs[i], want)
		}
	}
}

func TestBatcherSubmitKeepsFixedWindow(t *testing.T) {
	var bodyCalls atomic.Int32
	b := NewBatcher(judgeFunc(func(context.Context, string) (Result, error) {
		bodyCalls.Add(1)
		return Result{}, nil
	}), time.Hour, zap.NewNop())
	t.Cleanup(b.FlushAll)
	key := profileResolverTestKey(1, 42)
	items := profileInspectorTestItems("你好", "哥")
	callbacks := batcherTestRecord(items)
	b.Submit(key, items[0])
	b.mu.Lock()
	first := b.batches[key]
	timer := first.timer
	stopped := timer.Stop()
	b.mu.Unlock()
	if !stopped {
		t.Fatal("first submission did not start its window timer")
	}

	b.Submit(key, items[1])

	b.mu.Lock()
	state := b.batches[key]
	if state != first || state.timer != timer || len(state.items) != 2 {
		t.Error("appending a message replaced the existing batch or timer")
	}
	// Stopping first makes a Reset detectable without waiting for a real window.
	if state.timer.Stop() {
		t.Error("appending restarted the stopped timer: the window became a debounce")
	}
	b.mu.Unlock()
	b.FlushAll()
	callbacks.check(t, 2, 0, 0)
	if bodyCalls.Load() != 0 {
		t.Error("FlushAll queried the body judge")
	}
}

func TestBatcherSubmitIncompleteItemFallback(t *testing.T) {
	for _, tt := range []struct {
		name       string
		nilItem    bool
		approve    bool
		reject     bool
		wantPasses int32
	}{
		{name: "nil item", nilItem: true},
		{name: "missing rejection callback", approve: true, wantPasses: 1},
		{name: "missing approval callback", reject: true},
		{name: "both callbacks missing"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var approved, rejected, events, bodyCalls, profileCalls, loads atomic.Int32
			inspector := NewProfileInspector(profileInspectorTestConfig(), profileJudgeFunc(func(_ context.Context, in ProfileInput) (ProfileVerdict, error) {
				profileCalls.Add(1)
				return profileInspectorTestAD(in), nil
			}), zap.NewNop())
			b := NewBatcher(judgeFunc(func(context.Context, string) (Result, error) {
				bodyCalls.Add(1)
				return Result{}, nil
			}), time.Hour, zap.NewNop(), WithProfileInspector(inspector))
			t.Cleanup(b.FlushAll)
			item := profileInspectorTestItems("你好")[0]
			item.ProfileLoader = func(context.Context) (string, error) { loads.Add(1); return "bio", nil }
			item.OnProfileDetected = func(ProfileEvent) { events.Add(1) }
			if tt.approve {
				item.OnApprove = func() { approved.Add(1) }
			}
			if tt.reject {
				item.OnReject = func(RejectMeta) { rejected.Add(1) }
			}
			if tt.nilItem {
				item = nil
			}

			b.Submit(profileResolverTestKey(1, 42), item)

			if approved.Load() != tt.wantPasses || rejected.Load() != 0 || events.Load() != 0 || bodyCalls.Load() != 0 || profileCalls.Load() != 0 || loads.Load() != 0 || len(b.batches) != 0 {
				t.Error("incomplete item did not retain the immediate legacy fail-open fallback")
			}
		})
	}
}

func TestBatcherFlushAllApprovesWithoutModels(t *testing.T) {
	var bodyCalls, profileCalls, loads atomic.Int32
	cfg := profileInspectorTestConfig()
	cfg.ProfileBait.Mode = "block"
	inspector := NewProfileInspector(cfg, profileJudgeFunc(func(_ context.Context, in ProfileInput) (ProfileVerdict, error) {
		profileCalls.Add(1)
		return profileInspectorTestAD(in), nil
	}), zap.NewNop())
	b := NewBatcher(judgeFunc(func(context.Context, string) (Result, error) {
		bodyCalls.Add(1)
		return Result{IsAd: true}, nil
	}), time.Hour, zap.NewNop(), WithProfileInspector(inspector))
	t.Cleanup(b.FlushAll)
	var callbacks []*batcherTestCallbacks
	for _, key := range []BatchKey{profileResolverTestKey(1, 42), profileResolverTestKey(1, 43), profileResolverTestKey(2, 42)} {
		items := profileInspectorTestItems("你好", "哥")
		for _, item := range items {
			item.ProfileLoader = func(context.Context) (string, error) { loads.Add(1); return "bio", nil }
		}
		callbacks = append(callbacks, batcherTestRecord(items))
		for _, item := range items {
			b.Submit(key, item)
		}
	}
	var timers []*time.Timer
	b.mu.Lock()
	for _, state := range b.batches {
		timers = append(timers, state.timer)
	}
	b.mu.Unlock()

	b.FlushAll()
	b.FlushAll()

	for _, calls := range callbacks {
		calls.check(t, 2, 0, 0)
	}
	for _, timer := range timers {
		if timer.Stop() {
			t.Error("FlushAll left a pending timer running")
		}
	}
	if bodyCalls.Load() != 0 || profileCalls.Load() != 0 || loads.Load() != 0 || len(b.batches) != 0 {
		t.Error("FlushAll performed model/profile work or retained a pending batch")
	}
}

func TestBatcherDispatchUsesPoppedSnapshot(t *testing.T) {
	for _, isAd := range []bool{false, true} {
		t.Run(fmt.Sprintf("AD=%t", isAd), func(t *testing.T) {
			ctx, cancel := context.WithCancel(profileResolverTestContext(t))
			entered, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
			var releaseOnce sync.Once
			var bodyCalls atomic.Int32
			b := NewBatcher(judgeFunc(func(judgeCtx context.Context, text string) (Result, error) {
				bodyCalls.Add(1)
				if text != "original batch" {
					t.Errorf("popped batch body = %q, want original snapshot", text)
				}
				close(entered)
				select {
				case <-release:
					return Result{IsAd: isAd, Reason: "body reason"}, nil
				case <-judgeCtx.Done():
					return Result{}, judgeCtx.Err()
				case <-ctx.Done():
					return Result{}, ctx.Err()
				}
			}), time.Hour, zap.NewNop())
			key := profileResolverTestKey(1, 42)
			original := profileInspectorTestItems("original batch")
			originalCalls := batcherTestRecord(original)
			b.Submit(key, original[0])
			b.mu.Lock()
			state := b.batches[key]
			state.timer.Stop()
			b.mu.Unlock()
			go func() { b.flush(key, state); close(done) }()
			t.Cleanup(func() {
				releaseOnce.Do(func() { close(release) })
				cancel()
				b.FlushAll()
				cleanupCtx, stop := context.WithTimeout(context.Background(), 5*time.Second)
				defer stop()
				batcherTestWait(t, cleanupCtx, done)
			})
			if !batcherTestWait(t, ctx, entered) {
				return
			}
			next := profileInspectorTestItems("next batch")
			nextCalls := batcherTestRecord(next)

			b.Submit(key, next[0])
			b.FlushAll()

			nextCalls.check(t, 1, 0, 0)
			if originalCalls.approved[0].Load()+originalCalls.rejected[0].Load() != 0 {
				t.Error("FlushAll dispatched a batch already popped by an in-flight judge")
			}
			releaseOnce.Do(func() { close(release) })
			if !batcherTestWait(t, ctx, done) {
				return
			}
			if isAd {
				originalCalls.check(t, 0, 1, 0)
			} else {
				originalCalls.check(t, 1, 0, 0)
			}
			nextCalls.check(t, 1, 0, 0)
			if bodyCalls.Load() != 1 {
				t.Errorf("body calls = %d, want only the popped snapshot judged", bodyCalls.Load())
			}
		})
	}
}

func TestBatcherConcurrentSubmitAndFlushAll(t *testing.T) {
	const writers, perWriter = 8, 40
	ctx, cancel := context.WithCancel(profileResolverTestContext(t))
	var terminal [writers * perWriter]atomic.Int32
	var rejected, events, bodyCalls, profileCalls, loads atomic.Int32
	cfg := profileInspectorTestConfig()
	cfg.ProfileBait.Mode = "block"
	inspector := NewProfileInspector(cfg, profileJudgeFunc(func(_ context.Context, in ProfileInput) (ProfileVerdict, error) {
		profileCalls.Add(1)
		return profileInspectorTestAD(in), nil
	}), zap.NewNop())
	b := NewBatcher(judgeFunc(func(context.Context, string) (Result, error) {
		bodyCalls.Add(1)
		return Result{}, nil
	}), time.Hour, zap.NewNop(), WithProfileInspector(inspector))
	start, done := make(chan struct{}), make(chan struct{})
	flushRequests := make(chan struct{}, writers)
	flusherDone := make(chan struct{})
	go func() {
		defer close(flusherDone)
		select {
		case <-start:
		case <-ctx.Done():
			return
		}
		for {
			select {
			case _, ok := <-flushRequests:
				if !ok {
					return
				}
				b.FlushAll()
			case <-ctx.Done():
				return
			}
		}
	}()
	var writersDone sync.WaitGroup
	for writer := 0; writer < writers; writer++ {
		writer := writer
		writersDone.Add(1)
		go func() {
			defer writersDone.Done()
			select {
			case <-start:
			case <-ctx.Done():
				return
			}
			for i := 0; i < perWriter; i++ {
				index := writer*perWriter + i
				item := profileInspectorTestItems("你好")[0]
				item.MessageID = int64(index + 1)
				item.OnApprove = func() { terminal[index].Add(1) }
				item.OnReject = func(RejectMeta) { terminal[index].Add(1); rejected.Add(1) }
				item.OnProfileDetected = func(ProfileEvent) { events.Add(1) }
				item.ProfileLoader = func(context.Context) (string, error) { loads.Add(1); return "bio", nil }
				b.Submit(profileResolverTestKey(byte(1+writer%2), int64(1+(writer+i)%4)), item)
				if i%4 == 0 {
					select {
					case flushRequests <- struct{}{}:
					case <-ctx.Done():
						return
					}
				}
			}
		}()
	}
	go func() {
		writersDone.Wait()
		close(flushRequests)
		<-flusherDone
		// Writers are finished: this final flush cannot miss a later submission.
		b.FlushAll()
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		cleanupCtx, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		batcherTestWait(t, cleanupCtx, done)
		b.FlushAll()
	})

	close(start)
	if !batcherTestWait(t, ctx, done) {
		return
	}

	for i := range terminal {
		if calls := terminal[i].Load(); calls != 1 {
			t.Errorf("item %d terminal callbacks = %d, want exactly one", i, calls)
		}
	}
	if rejected.Load() != 0 || events.Load() != 0 || bodyCalls.Load() != 0 || profileCalls.Load() != 0 || loads.Load() != 0 || len(b.batches) != 0 {
		t.Error("concurrent shutdown flush performed model work, rejected items, or retained pending batches")
	}
}

func TestBatcherStaleTimerDoesNotFlushReplacement(t *testing.T) {
	for _, shutdown := range []bool{false, true} {
		t.Run(fmt.Sprintf("shutdown=%t", shutdown), func(t *testing.T) {
			ctx := profileResolverTestContext(t)
			cfg := profileInspectorTestConfig()
			cfg.ProfileBait.Mode = "block"
			var bodyCalls, profileCalls, loads atomic.Int32
			inspector := NewProfileInspector(cfg, profileJudgeFunc(func(_ context.Context, in ProfileInput) (ProfileVerdict, error) {
				profileCalls.Add(1)
				return profileInspectorTestAD(in), nil
			}), zap.NewNop())
			b := NewBatcher(judgeFunc(func(_ context.Context, text string) (Result, error) {
				bodyCalls.Add(1)
				if text != "你好\n---\n哥" {
					t.Errorf("replacement body input = %q, want its complete combined text", text)
				}
				return Result{}, nil
			}), time.Hour, zap.NewNop(), WithProfileInspector(inspector))
			key := profileResolverTestKey(1, 42)
			original := profileInspectorTestItems("你好")
			originalCalls := batcherTestRecord(original)
			b.Submit(key, original[0])

			fired, resume, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
			var resumeOnce sync.Once
			b.mu.Lock()
			state := b.batches[key]
			state.timer.Stop()
			// Model an already-fired timer paused just before entering flush.
			state.timer = time.AfterFunc(time.Hour, func() {
				defer close(done)
				close(fired)
				select {
				case <-resume:
					b.flush(key, state)
				case <-ctx.Done():
				}
			})
			timer := state.timer
			b.mu.Unlock()
			t.Cleanup(func() {
				resumeOnce.Do(func() { close(resume) })
				timer.Stop()
				b.FlushAll()
				cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				batcherTestWait(t, cleanupCtx, done)
			})
			timer.Reset(0)
			if !batcherTestWait(t, ctx, fired) {
				return
			}
			b.FlushAll()
			originalCalls.check(t, 1, 0, 0)

			replacement := profileInspectorTestItems("你好", "哥")
			for _, item := range replacement {
				item.ProfileLoader = func(context.Context) (string, error) {
					loads.Add(1)
					return "bio", nil
				}
			}
			replacementCalls := batcherTestRecord(replacement)
			for _, item := range replacement {
				b.Submit(key, item)
			}
			b.mu.Lock()
			replacementState := b.batches[key]
			replacementTimer := replacementState.timer
			b.mu.Unlock()
			t.Cleanup(func() { replacementTimer.Stop() })

			resumeOnce.Do(func() { close(resume) })
			if !batcherTestWait(t, ctx, done) {
				return
			}

			if bodyCalls.Load() != 0 || profileCalls.Load() != 0 || loads.Load() != 0 {
				t.Errorf("stale timer ran replacement body/profile/loader early: %d/%d/%d, want 0/0/0", bodyCalls.Load(), profileCalls.Load(), loads.Load())
			}
			for i := range replacement {
				if replacementCalls.approved[i].Load() != 0 || replacementCalls.rejected[i].Load() != 0 || replacementCalls.detected[i].Load() != 0 {
					t.Errorf("stale timer invoked replacement item %d callbacks before its window", i)
				}
			}
			b.mu.Lock()
			if b.batches[key] != replacementState || len(replacementState.items) != 2 {
				t.Error("stale timer removed or changed the pending replacement batch")
			}
			b.mu.Unlock()

			wantQueries := int32(0)
			if shutdown {
				b.FlushAll()
				replacementCalls.check(t, 2, 0, 0)
			} else {
				replacementTimer.Stop()
				b.flush(key, replacementState)
				replacementCalls.check(t, 0, 2, 1)
				wantQueries = 1
			}
			originalCalls.check(t, 1, 0, 0)
			if bodyCalls.Load() != wantQueries || profileCalls.Load() != wantQueries || loads.Load() != wantQueries {
				t.Errorf("final body/profile/loader calls = %d/%d/%d, want %d each", bodyCalls.Load(), profileCalls.Load(), loads.Load(), wantQueries)
			}
			b.mu.Lock()
			if len(b.batches) != 0 {
				t.Error("replacement remained pending after its own flush")
			}
			b.mu.Unlock()
		})
	}
}

func batcherTestWait(t *testing.T, ctx context.Context, done <-chan struct{}) bool {
	t.Helper()
	select {
	case <-done:
		return true
	case <-ctx.Done():
		t.Error("batcher did not finish before the test deadline")
		return false
	}
}

type batcherTestCallbacks struct {
	approved []atomic.Int32
	rejected []atomic.Int32
	detected []atomic.Int32
	mu       sync.Mutex
	metas    []RejectMeta
	events   []ProfileEvent
}

func batcherTestRecord(items []*BatchedItem) *batcherTestCallbacks {
	calls := &batcherTestCallbacks{
		approved: make([]atomic.Int32, len(items)),
		rejected: make([]atomic.Int32, len(items)),
		detected: make([]atomic.Int32, len(items)),
		metas:    make([]RejectMeta, len(items)),
	}
	for i, item := range items {
		i := i
		item.OnApprove = func() { calls.approved[i].Add(1) }
		item.OnReject = func(meta RejectMeta) {
			calls.mu.Lock()
			calls.metas[i] = meta
			calls.mu.Unlock()
			calls.rejected[i].Add(1)
		}
		item.OnProfileDetected = func(event ProfileEvent) {
			calls.mu.Lock()
			calls.events = append(calls.events, event)
			calls.mu.Unlock()
			calls.detected[i].Add(1)
		}
	}
	return calls
}

func (calls *batcherTestCallbacks) check(t *testing.T, wantApproved, wantRejected, wantEvents int) {
	t.Helper()
	var approved, rejected, events int
	for i := range calls.approved {
		a, r := calls.approved[i].Load(), calls.rejected[i].Load()
		if a+r != 1 {
			t.Errorf("item %d terminal callbacks = %d approvals + %d rejections, want exactly one", i, a, r)
		}
		approved += int(a)
		rejected += int(r)
		events += int(calls.detected[i].Load())
	}
	if approved != wantApproved || rejected != wantRejected || events != wantEvents {
		t.Errorf("approve/reject/event counts = %d/%d/%d, want %d/%d/%d", approved, rejected, events, wantApproved, wantRejected, wantEvents)
	}
}
