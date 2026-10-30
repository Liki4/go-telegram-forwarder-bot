package adfilter

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go-telegram-forwarder-bot/internal/config"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

type profileJudgeFunc func(context.Context, ProfileInput) (ProfileVerdict, error)

func (f profileJudgeFunc) JudgeProfile(ctx context.Context, in ProfileInput) (ProfileVerdict, error) {
	return f(ctx, in)
}

type judgeFunc func(context.Context, string) (Result, error)

func (f judgeFunc) Judge(ctx context.Context, text string) (Result, error) {
	return f(ctx, text)
}

func TestProfileInspectorUsesLatestName(t *testing.T) {
	for _, mode := range []string{"observe", "block"} {
		t.Run(mode, func(t *testing.T) {
			cfg := profileInspectorTestConfig()
			cfg.ProfileBait.Mode = mode
			ctx := profileResolverTestContext(t)
			var seen ProfileInput
			var judgeCalls, oldLoads, latestLoads atomic.Int32
			p := NewProfileInspector(cfg, profileJudgeFunc(func(gotCtx context.Context, in ProfileInput) (ProfileVerdict, error) {
				judgeCalls.Add(1)
				if gotCtx != ctx {
					t.Error("profile judge did not receive the supplied context")
				}
				seen = in
				return profileInspectorTestAD(in), nil
			}), zap.NewNop())
			items := profileInspectorTestItems("你好", "哥")
			items[0].Sender = SenderSnapshot{DisplayName: "普通用户", Username: "old_user", Eligible: true}
			items[0].ProfileLoader = func(context.Context) (string, error) {
				oldLoads.Add(1)
				return "must not load the older profile", nil
			}
			items[1].Sender.Username = "latest_user"
			items[1].ProfileLoader = func(context.Context) (string, error) {
				latestLoads.Add(1)
				return "must discard bio on error", errors.New("lookup failed")
			}
			profileInspectorTestNoCallbacks(t, items)

			event, detected := p.Check(ctx, profileResolverTestKey(1, 42), items)
			if !detected {
				t.Fatal("latest promotional name with unavailable bio did not produce an event")
			}
			if seen.Sender != (ProfileFields{DisplayName: "开户返佣", Username: "latest_user", BioStatus: ProfileStatusUnavailable}) {
				t.Fatalf("judge sender = %+v, want latest identity and unavailable bio", seen.Sender)
			}
			if !reflect.DeepEqual(seen.Messages, []string{"你好", "哥"}) || seen.TotalMessages != 2 || seen.MessagesTruncated {
				t.Fatalf("judge messages = %+v, want both original greetings", seen)
			}
			want := ProfileEvent{
				Mode: mode, Model: cfg.Model, PolicyVersion: "profile_bait_v1",
				CandidateRule: "greeting_only_v1", BioStatus: ProfileStatusUnavailable,
				FetchedAt: event.FetchedAt, ProfileHash: profileInspectorTestHash(t, seen.Sender),
				Reason: "profile advertises a service", Evidence: []ProfileEvidence{{Source: profileEvidenceDisplay, Quote: "开户返佣"}},
				MessageIDs: []int64{1, 2}, MessageCount: 2,
			}
			if !reflect.DeepEqual(event, want) || event.FetchedAt.IsZero() {
				t.Fatalf("event = %+v, want %+v with a fetched timestamp", event, want)
			}
			if judgeCalls.Load() != 1 || oldLoads.Load() != 0 || latestLoads.Load() != 1 {
				t.Fatalf("judge/old/latest calls = %d/%d/%d, want 1/0/1", judgeCalls.Load(), oldLoads.Load(), latestLoads.Load())
			}
		})
	}
}

func TestProfileInspectorSkipsNonCandidatesAndIneligible(t *testing.T) {
	ineligibleFirst := profileInspectorTestItems("你好", "哥")
	ineligibleFirst[0].Sender.Eligible = false
	ineligibleLast := profileInspectorTestItems("你好", "哥")
	ineligibleLast[1].Sender.Eligible = false
	mediaFirst := profileInspectorTestItems("你好", "哥")
	mediaFirst[0].HasMedia = true
	mediaLast := profileInspectorTestItems("你好", "哥")
	mediaLast[1].HasMedia = true
	pastMessageLimit := profileInspectorTestItems(strings.Fields(strings.Repeat("你好 ", 51))...)
	pastMessageLimit = append(pastMessageLimit, profileInspectorTestItems("怎么配置机器人？")[0])
	tests := []struct {
		name  string
		items []*BatchedItem
	}{
		{"nil batch", nil},
		{"empty batch", []*BatchedItem{}},
		{"nil item", []*BatchedItem{nil}},
		{"nil item after greeting", append(profileInspectorTestItems("你好"), nil)},
		{"legacy zero metadata", []*BatchedItem{{Text: "你好"}}},
		{"ineligible first sender", ineligibleFirst},
		{"ineligible latest sender", ineligibleLast},
		{"question hidden by max chars", profileInspectorTestItems("你好", "怎么配置机器人？")},
		{"question past message limit", pastMessageLimit},
		{"unmatched short text", profileInspectorTestItems("你好", "hello")},
		{"media in first item", mediaFirst},
		{"media in latest item", mediaLast},
		{"empty text", profileInspectorTestItems("你好", "")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := profileInspectorTestConfig()
			cfg.MaxTextChars = 1
			var loads, judges atomic.Int32
			for _, item := range tt.items {
				if item != nil {
					item.ProfileLoader = func(context.Context) (string, error) {
						loads.Add(1)
						return "bio", nil
					}
				}
			}
			p := NewProfileInspector(cfg, profileJudgeFunc(func(context.Context, ProfileInput) (ProfileVerdict, error) {
				judges.Add(1)
				return ProfileVerdict{}, nil
			}), zap.NewNop())
			profileInspectorTestNoCallbacks(t, tt.items)
			event, detected := p.Check(profileResolverTestContext(t), profileResolverTestKey(1, 42), tt.items)
			profileInspectorTestNoEvent(t, event, detected)
			if loads.Load() != 0 || judges.Load() != 0 {
				t.Fatalf("loader/judge calls = %d/%d, want no profile work", loads.Load(), judges.Load())
			}
		})
	}
}

func TestProfileInspectorDisabledAndCancelled(t *testing.T) {
	for _, tt := range []struct {
		name         string
		mode         string
		nilInspector bool
		nilJudge     bool
		cancelled    bool
	}{
		{name: "nil receiver", mode: "observe", nilInspector: true},
		{name: "off", mode: "off"},
		{name: "unknown mode", mode: "unexpected"},
		{name: "zero mode"},
		{name: "nil judge", mode: "observe", nilJudge: true},
		{name: "cancelled context", mode: "observe", cancelled: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := profileInspectorTestConfig()
			cfg.ProfileBait.Mode = tt.mode
			var loads, judges atomic.Int32
			var judge ProfileJudge = profileJudgeFunc(func(context.Context, ProfileInput) (ProfileVerdict, error) {
				judges.Add(1)
				return ProfileVerdict{}, nil
			})
			if tt.nilJudge {
				judge = nil
			}
			p := NewProfileInspector(cfg, judge, zap.NewNop())
			if tt.nilInspector {
				p = nil
			}
			items := profileInspectorTestItems("你好")
			items[0].ProfileLoader = func(context.Context) (string, error) {
				loads.Add(1)
				return "bio", nil
			}
			profileInspectorTestNoCallbacks(t, items)
			ctx, cancel := context.WithCancel(profileResolverTestContext(t))
			defer cancel()
			if tt.cancelled {
				cancel()
			}
			event, detected := p.Check(ctx, profileResolverTestKey(1, 42), items)
			profileInspectorTestNoEvent(t, event, detected)
			if loads.Load() != 0 || judges.Load() != 0 {
				t.Fatalf("loader/judge calls = %d/%d, want no profile work", loads.Load(), judges.Load())
			}
		})
	}
}

func TestProfileInspectorDoesNotCacheVerdictsAcrossUsersOrChecks(t *testing.T) {
	var calls atomic.Int32
	p := NewProfileInspector(profileInspectorTestConfig(), profileJudgeFunc(func(_ context.Context, in ProfileInput) (ProfileVerdict, error) {
		if calls.Add(1)%2 == 1 {
			return ProfileVerdict{Verdict: profileVerdictNormal}, nil
		}
		return profileInspectorTestAD(in), nil
	}), zap.NewNop())
	ctx := profileResolverTestContext(t)
	items := profileInspectorTestItems("你好")
	profileInspectorTestNoCallbacks(t, items)
	for i, user := range []int64{41, 42, 42, 42} {
		event, detected := p.Check(ctx, profileResolverTestKey(1, user), items)
		if i%2 == 0 {
			profileInspectorTestNoEvent(t, event, detected)
		} else if !detected {
			t.Fatalf("check %d reused a previous NORMAL verdict", i)
		}
	}
	if calls.Load() != 4 {
		t.Fatalf("judge calls = %d, want each user and each check judged independently", calls.Load())
	}
}

func TestProfileInspectorCachedBioKeepsLatestIdentity(t *testing.T) {
	cfg := profileInspectorTestConfig()
	clock := &profileResolverClock{at: time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)}
	var seen []ProfileInput
	p := NewProfileInspector(cfg, profileJudgeFunc(func(_ context.Context, in ProfileInput) (ProfileVerdict, error) {
		seen = append(seen, in)
		return profileInspectorTestAD(in), nil
	}), zap.NewNop())
	p.resolver.now = clock.Now
	var loads atomic.Int32
	items := profileInspectorTestItems("你好")
	items[0].Sender = SenderSnapshot{DisplayName: "ordinary name", Username: "old_user", Eligible: true}
	items[0].ProfileLoader = func(context.Context) (string, error) {
		loads.Add(1)
		return "cached bio", nil
	}
	profileInspectorTestNoCallbacks(t, items)
	ctx := profileResolverTestContext(t)
	key := profileResolverTestKey(1, 42)
	first, detected := p.Check(ctx, key, items)
	if !detected {
		t.Fatal("first check did not produce mock AD")
	}
	items[0].Sender = SenderSnapshot{DisplayName: "开户返佣", Username: "latest_user", Eligible: true}
	items[0].ProfileLoader = func(context.Context) (string, error) {
		loads.Add(1)
		return "refreshed bio", nil
	}
	clock.Advance(time.Duration(cfg.ProfileBait.CacheTTLSeconds-1) * time.Second)
	second, detected := p.Check(ctx, key, items)
	if !detected || len(seen) != 2 {
		t.Fatal("cached bio check did not reach the judge")
	}
	if seen[1].Sender != (ProfileFields{DisplayName: "开户返佣", Username: "latest_user", Bio: "cached bio", BioStatus: ProfileStatusReady}) {
		t.Fatalf("cached sender = %+v, want latest identity and cached bio", seen[1].Sender)
	}
	if loads.Load() != 1 || !second.FetchedAt.Equal(first.FetchedAt) {
		t.Fatalf("cache was not shared: loads=%d first=%s second=%s", loads.Load(), first.FetchedAt, second.FetchedAt)
	}
	clock.Advance(time.Second)
	third, detected := p.Check(ctx, key, items)
	if !detected || loads.Load() != 2 || len(seen) != 3 || seen[2].Sender.Bio != "refreshed bio" || !third.FetchedAt.Equal(clock.Now()) {
		t.Fatalf("configured cache TTL was not honored: event=%+v loads=%d inputs=%+v", third, loads.Load(), seen)
	}
}

func TestProfileInspectorUnknownBioStillJudgesName(t *testing.T) {
	for _, tt := range []struct {
		name   string
		status string
		loader ProfileLoader
		budget bool
	}{
		{name: "nil loader", status: ProfileStatusUnavailable},
		{name: "failure", status: ProfileStatusUnavailable, loader: func(context.Context) (string, error) {
			return "discard this failed bio", errors.New("lookup failure")
		}},
		{name: "429", status: ProfileStatusRateLimited, loader: func(context.Context) (string, error) {
			return "discard this failed bio", &ProfileLookupError{Err: errors.New("429"), RetryAfter: time.Minute}
		}},
		{name: "per bot budget", status: ProfileStatusBudgetExhausted, budget: true},
		{name: "empty bio", status: ProfileStatusEmpty, loader: func(context.Context) (string, error) { return "", nil }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := profileResolverTestContext(t)
			var loads, judges atomic.Int32
			p := NewProfileInspector(profileInspectorTestConfig(), profileJudgeFunc(func(_ context.Context, in ProfileInput) (ProfileVerdict, error) {
				judges.Add(1)
				if in.Sender.DisplayName != "开户返佣" || in.Sender.Bio != "" || in.Sender.BioStatus != tt.status {
					t.Errorf("sender = %+v, want name and status %s without bio", in.Sender, tt.status)
				}
				return profileInspectorTestAD(in), nil
			}), zap.NewNop())
			clock := &profileResolverClock{at: time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)}
			p.resolver.now = clock.Now
			if tt.budget {
				p.resolver.Resolve(ctx, profileResolverTestKey(1, 41), func(context.Context) (string, error) { return "warm bio", nil })
			}
			items := profileInspectorTestItems("你好")
			if tt.loader != nil || tt.budget {
				items[0].ProfileLoader = func(ctx context.Context) (string, error) {
					loads.Add(1)
					if tt.budget {
						return "must not load beyond budget", nil
					}
					return tt.loader(ctx)
				}
			}
			profileInspectorTestNoCallbacks(t, items)
			event, detected := p.Check(ctx, profileResolverTestKey(1, 42), items)
			if !detected || event.BioStatus != tt.status || event.FetchedAt.IsZero() || judges.Load() != 1 {
				t.Fatalf("event=%+v detected=%t judge calls=%d", event, detected, judges.Load())
			}
			wantLoads := int32(1)
			if tt.loader == nil {
				wantLoads = 0
			}
			if loads.Load() != wantLoads {
				t.Fatalf("loader calls = %d, want %d", loads.Load(), wantLoads)
			}
		})
	}
}

func TestProfileInspectorSkipsEmptyProfiles(t *testing.T) {
	for _, loader := range []ProfileLoader{
		nil,
		func(context.Context) (string, error) { return "", nil },
		func(context.Context) (string, error) { return "discard", errors.New("lookup failed") },
	} {
		var judges atomic.Int32
		p := NewProfileInspector(profileInspectorTestConfig(), profileJudgeFunc(func(context.Context, ProfileInput) (ProfileVerdict, error) {
			judges.Add(1)
			return ProfileVerdict{}, nil
		}), zap.NewNop())
		items := profileInspectorTestItems("你好")
		items[0].Sender = SenderSnapshot{Eligible: true}
		items[0].ProfileLoader = loader
		profileInspectorTestNoCallbacks(t, items)
		event, detected := p.Check(profileResolverTestContext(t), profileResolverTestKey(1, 42), items)
		profileInspectorTestNoEvent(t, event, detected)
		if judges.Load() != 0 || len(p.slots) != 0 {
			t.Fatalf("empty profile used judge or leaked a slot: judges=%d slots=%d", judges.Load(), len(p.slots))
		}
	}
}

func TestProfileInspectorJudgesUsernameOrBioWithoutName(t *testing.T) {
	for _, bioOnly := range []bool{false, true} {
		items := profileInspectorTestItems("你好")
		items[0].Sender = SenderSnapshot{Eligible: true}
		if bioOnly {
			items[0].ProfileLoader = func(context.Context) (string, error) { return "开户返佣", nil }
		} else {
			items[0].Sender.Username = "rebate_service"
		}
		profileInspectorTestNoCallbacks(t, items)
		var calls atomic.Int32
		p := NewProfileInspector(profileInspectorTestConfig(), profileJudgeFunc(func(_ context.Context, in ProfileInput) (ProfileVerdict, error) {
			calls.Add(1)
			return profileInspectorTestAD(in), nil
		}), zap.NewNop())
		_, detected := p.Check(profileResolverTestContext(t), profileResolverTestKey(1, 42), items)
		if !detected || calls.Load() != 1 {
			t.Fatalf("nonempty username/bio was skipped: bioOnly=%t calls=%d", bioOnly, calls.Load())
		}
	}
}

func TestProfileInspectorBoundsInputAndEventIDs(t *testing.T) {
	for _, tt := range []struct {
		name         string
		count        int
		idsTruncated bool
	}{
		{name: "exactly 50", count: 50, idsTruncated: false},
		{name: "over limit 53", count: 53, idsTruncated: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := profileInspectorTestConfig()
			cfg.MaxTextChars = 3
			cfg.APIKey = "TOKEN_MUST_NOT_REACH_PROFILE_MODEL"
			var seen ProfileInput
			p := NewProfileInspector(cfg, profileJudgeFunc(func(_ context.Context, in ProfileInput) (ProfileVerdict, error) {
				seen = in
				return profileInspectorTestAD(in), nil
			}), zap.NewNop())
			items := profileInspectorTestItems(strings.Fields(strings.Repeat("你好 ", tt.count))...)
			for i, item := range items {
				item.MessageID = int64(1900000 + tt.count - i)
			}
			profileInspectorTestNoCallbacks(t, items)
			key := profileResolverTestKey(17, 987654321)
			event, detected := p.Check(profileResolverTestContext(t), key, items)
			if !detected {
				t.Fatal("greeting batch did not produce mock AD")
			}
			if !reflect.DeepEqual(seen.Messages, []string{"你好", "你"}) || seen.TotalMessages != tt.count || !seen.MessagesTruncated {
				t.Fatalf("bounded input = %+v, want three runes and original count %d", seen, tt.count)
			}
			if len(event.MessageIDs) != 50 || event.MessageCount != tt.count || event.IDsTruncated != tt.idsTruncated {
				t.Fatalf("event count/IDs = %+v, want 50 IDs, full count %d, IDsTruncated=%t", event, tt.count, tt.idsTruncated)
			}
			for i, id := range event.MessageIDs {
				if id != items[i].MessageID {
					t.Fatalf("event ID[%d] = %d, want %d", i, id, items[i].MessageID)
				}
			}
			raw, err := json.Marshal(seen)
			if err != nil {
				t.Fatal(err)
			}
			for _, forbidden := range []string{cfg.APIKey, key.BotID.String(), strconv.FormatInt(key.UserID, 10), strconv.FormatInt(items[0].MessageID, 10)} {
				if strings.Contains(string(raw), forbidden) {
					t.Fatalf("model input contains an ID or token: %s", forbidden)
				}
			}
		})
	}
}

func TestProfileInspectorHashesOnlyBoundedSenderFields(t *testing.T) {
	cfg := profileInspectorTestConfig()
	name := strings.Repeat("名", 128)
	username := strings.Repeat("u", 64)
	bio := strings.Repeat("介", 1024)
	wantFields := ProfileFields{DisplayName: name, Username: username, Bio: bio, BioStatus: ProfileStatusReady}
	var seen []ProfileInput
	p := NewProfileInspector(cfg, profileJudgeFunc(func(_ context.Context, in ProfileInput) (ProfileVerdict, error) {
		seen = append(seen, in)
		return profileInspectorTestAD(in), nil
	}), zap.NewNop())
	ctx := profileResolverTestContext(t)
	var hashes []string
	for i, suffix := range []string{"first discarded suffix", "different discarded suffix", "bounded change"} {
		items := profileInspectorTestItems("你好")
		if i == 1 {
			items = profileInspectorTestItems("哥", "在吗")
			items[0].MessageID = 777
		}
		latest := items[len(items)-1]
		latest.Sender.DisplayName = name + suffix
		if i == 2 {
			latest.Sender.DisplayName = "异" + latest.Sender.DisplayName
		}
		latest.Sender.Username = username + suffix
		latest.ProfileLoader = func(context.Context) (string, error) { return bio + suffix, nil }
		profileInspectorTestNoCallbacks(t, items)
		event, detected := p.Check(ctx, profileResolverTestKey(byte(i+1), int64(i+42)), items)
		if !detected || len(event.ProfileHash) != 64 {
			t.Fatalf("missing hex SHA256 hash: %+v", event)
		}
		hashes = append(hashes, event.ProfileHash)
	}
	if !reflect.DeepEqual(seen[0].Sender, wantFields) || !reflect.DeepEqual(seen[1].Sender, wantFields) {
		t.Fatalf("sender fields were not bounded: %+v", seen)
	}
	if hashes[0] != profileInspectorTestHash(t, wantFields) || hashes[0] != hashes[1] || hashes[0] == hashes[2] {
		t.Fatalf("hashes = %v, want stable hash of bounded sender only and changed hash for changed bounded name", hashes)
	}
}

func TestProfileInspectorModelFailuresAndNormalProduceNoEvent(t *testing.T) {
	for _, outcome := range []string{"normal", "error with AD", "cancelled error", "late AD"} {
		t.Run(outcome, func(t *testing.T) {
			ctx, cancel := context.WithCancel(profileResolverTestContext(t))
			defer cancel()
			var judges atomic.Int32
			p := NewProfileInspector(profileInspectorTestConfig(), profileJudgeFunc(func(gotCtx context.Context, in ProfileInput) (ProfileVerdict, error) {
				judges.Add(1)
				if gotCtx != ctx {
					t.Error("model context was replaced")
				}
				switch outcome {
				case "normal":
					return ProfileVerdict{Verdict: profileVerdictNormal}, nil
				case "error with AD":
					return profileInspectorTestAD(in), errors.New("provider failure")
				case "cancelled error":
					cancel()
					return ProfileVerdict{}, gotCtx.Err()
				default:
					cancel()
					return profileInspectorTestAD(in), nil
				}
			}), zap.NewNop())
			items := profileInspectorTestItems("你好")
			profileInspectorTestNoCallbacks(t, items)
			event, detected := p.Check(ctx, profileResolverTestKey(1, 42), items)
			profileInspectorTestNoEvent(t, event, detected)
			if judges.Load() != 1 || len(p.slots) != 0 {
				t.Fatalf("judges=%d slots=%d, want one model call and no leaked slot", judges.Load(), len(p.slots))
			}
		})
	}
}

func TestProfileInspectorCancellationAfterLookupStopsModel(t *testing.T) {
	ctx, cancel := context.WithCancel(profileResolverTestContext(t))
	defer cancel()
	var judges atomic.Int32
	p := NewProfileInspector(profileInspectorTestConfig(), profileJudgeFunc(func(context.Context, ProfileInput) (ProfileVerdict, error) {
		judges.Add(1)
		return ProfileVerdict{}, nil
	}), zap.NewNop())
	loaded := make(chan struct{})
	items := profileInspectorTestItems("你好")
	items[0].ProfileLoader = func(context.Context) (string, error) {
		cancel()
		close(loaded)
		return "late bio", nil
	}
	profileInspectorTestNoCallbacks(t, items)
	event, detected := p.Check(ctx, profileResolverTestKey(1, 42), items)
	profileInspectorTestNoEvent(t, event, detected)
	profileResolverTestAwaitSignal(t, profileResolverTestContext(t), loaded)
	if judges.Load() != 0 || len(p.slots) != 0 {
		t.Fatalf("cancelled lookup reached model or leaked a slot: judges=%d slots=%d", judges.Load(), len(p.slots))
	}
}

func TestProfileInspectorInputAndEventAreSnapshots(t *testing.T) {
	items := profileInspectorTestItems("你好", "哥")
	profileInspectorTestNoCallbacks(t, items)
	evidence := []ProfileEvidence{{Source: profileEvidenceDisplay, Quote: "开户返佣"}}
	var seen ProfileInput
	p := NewProfileInspector(profileInspectorTestConfig(), profileJudgeFunc(func(_ context.Context, in ProfileInput) (ProfileVerdict, error) {
		seen = in
		in.Sender.DisplayName = "judge-local mutation"
		return ProfileVerdict{Verdict: profileVerdictAD, Reason: "transient reason", Evidence: evidence}, nil
	}), zap.NewNop())
	event, detected := p.Check(profileResolverTestContext(t), profileResolverTestKey(1, 42), items)
	if !detected {
		t.Fatal("missing mock AD event")
	}
	if items[0].Text != "你好" || items[1].Text != "哥" || items[1].Sender.DisplayName != "开户返佣" {
		t.Fatal("inspector or model mutated the batch")
	}
	items[0].Text = "在吗"
	items[0].MessageID = 999
	items[1].Sender.DisplayName = "source mutation"
	evidence[0].Quote = "provider mutation"
	if seen.Messages[0] != "你好" || seen.Sender.DisplayName != "开户返佣" || event.MessageIDs[0] != 1 || event.Evidence[0].Quote != "开户返佣" {
		t.Fatalf("input or event aliases mutable sources: input=%+v event=%+v", seen, event)
	}
	seen.Messages[1] = "model input mutation"
	event.MessageIDs[1] = 888
	event.Evidence[0].Quote = "event mutation"
	if items[1].Text != "哥" || items[1].MessageID != 2 || evidence[0].Quote != "provider mutation" {
		t.Fatal("mutating model input or event modified the source batch/verdict")
	}
}

func TestProfileInspectorConcurrencyBudgetAndSlotReuse(t *testing.T) {
	type controlKey struct{}
	type control struct {
		entered chan struct{}
		gate    <-chan struct{}
		outcome string
	}
	for _, firstOutcome := range []string{"AD", "error", "cancel"} {
		t.Run(firstOutcome, func(t *testing.T) {
			ctx := profileResolverTestContext(t)
			core, logs := observer.New(zap.DebugLevel)
			var loads, judges atomic.Int32
			p := NewProfileInspector(profileInspectorTestConfig(), profileJudgeFunc(func(ctx context.Context, in ProfileInput) (ProfileVerdict, error) {
				judges.Add(1)
				c := ctx.Value(controlKey{}).(*control)
				c.entered <- struct{}{}
				select {
				case <-c.gate:
				case <-ctx.Done():
				}
				if c.outcome == "error" {
					return ProfileVerdict{}, errors.New("provider failure")
				}
				return profileInspectorTestAD(in), nil
			}), zap.New(core))
			for round, outcome := range []string{firstOutcome, "AD"} {
				gate, release := profileResolverTestGate(t)
				c := &control{entered: make(chan struct{}, 4), gate: gate, outcome: outcome}
				roundCtx, cancel := context.WithCancel(context.WithValue(ctx, controlKey{}, c))
				t.Cleanup(cancel)
				results := make([]<-chan profileInspectorTestResult, 4)
				for i := range results {
					items := profileInspectorTestItems("你好")
					items[0].ProfileLoader = func(context.Context) (string, error) {
						loads.Add(1)
						return "cached bio", nil
					}
					profileInspectorTestNoCallbacks(t, items)
					results[i] = profileInspectorTestAsync(p, roundCtx, profileResolverTestKey(byte(i+1), 42), items)
				}
				for range results {
					profileResolverTestAwaitSignal(t, ctx, c.entered)
				}
				var extraLoads atomic.Int32
				fifth := profileInspectorTestItems("你好")
				fifth[0].ProfileLoader = func(context.Context) (string, error) {
					extraLoads.Add(1)
					return "must not load", nil
				}
				profileInspectorTestNoCallbacks(t, fifth)
				fifthKey := profileResolverTestKey(5, 42)
				if round == 1 {
					fifthKey = profileResolverTestKey(1, 42) // cached bios still require a model slot
				}
				got := profileInspectorTestAwait(t, ctx, profileInspectorTestAsync(p, roundCtx, fifthKey, fifth))
				profileInspectorTestNoEvent(t, got.event, got.detected)
				if roundCtx.Err() != nil || extraLoads.Load() != 0 || judges.Load() != int32(4*(round+1)) {
					t.Fatalf("fifth check waited or did work: ctx=%v loads=%d judges=%d", roundCtx.Err(), extraLoads.Load(), judges.Load())
				}
				if outcome == "cancel" {
					cancel()
				} else {
					release()
				}
				for _, result := range results {
					got := profileInspectorTestAwait(t, ctx, result)
					if outcome == "AD" {
						if !got.detected {
							t.Fatal("active check did not produce mock AD")
						}
					} else {
						profileInspectorTestNoEvent(t, got.event, got.detected)
					}
				}
				release()
				cancel()
				if len(p.slots) != 0 {
					t.Fatalf("slots not released after %s: %d", outcome, len(p.slots))
				}
			}
			if loads.Load() != 4 || logs.FilterField(zap.String("status", "concurrency_budget")).Len() != 2 {
				t.Fatalf("shared cache/concurrency logs incorrect: loads=%d budget logs=%d", loads.Load(), logs.FilterField(zap.String("status", "concurrency_budget")).Len())
			}
		})
	}
}

func TestProfileInspectorConcurrencyBudgetCoversLookups(t *testing.T) {
	ctx := profileResolverTestContext(t)
	entered := make(chan struct{}, 4)
	gate, release := profileResolverTestGate(t)
	var loads, judges atomic.Int32
	p := NewProfileInspector(profileInspectorTestConfig(), profileJudgeFunc(func(_ context.Context, in ProfileInput) (ProfileVerdict, error) {
		judges.Add(1)
		return profileInspectorTestAD(in), nil
	}), zap.NewNop())
	results := make([]<-chan profileInspectorTestResult, 4)
	for i := range results {
		items := profileInspectorTestItems("你好")
		items[0].ProfileLoader = func(ctx context.Context) (string, error) {
			loads.Add(1)
			entered <- struct{}{}
			select {
			case <-gate:
				return "bio", nil
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}
		profileInspectorTestNoCallbacks(t, items)
		results[i] = profileInspectorTestAsync(p, ctx, profileResolverTestKey(byte(i+1), 42), items)
	}
	for range results {
		profileResolverTestAwaitSignal(t, ctx, entered)
	}
	fifth := profileInspectorTestItems("你好")
	fifth[0].ProfileLoader = func(context.Context) (string, error) {
		loads.Add(1)
		return "must not load", nil
	}
	profileInspectorTestNoCallbacks(t, fifth)
	got := profileInspectorTestAwait(t, ctx, profileInspectorTestAsync(p, ctx, profileResolverTestKey(5, 42), fifth))
	profileInspectorTestNoEvent(t, got.event, got.detected)
	if ctx.Err() != nil || loads.Load() != 4 || judges.Load() != 0 {
		t.Fatalf("lookup work escaped global limit: ctx=%v loads=%d judges=%d", ctx.Err(), loads.Load(), judges.Load())
	}
	release()
	for _, result := range results {
		if !profileInspectorTestAwait(t, ctx, result).detected {
			t.Fatal("released lookup did not reach the judge")
		}
	}
	if judges.Load() != 4 || len(p.slots) != 0 {
		t.Fatalf("lookup slots were not reusable: judges=%d slots=%d", judges.Load(), len(p.slots))
	}
}

func TestProfileInspectorLogsOnlySafeMetadata(t *testing.T) {
	const name = "DISPLAY_NAME_PRIVATE_SENTINEL"
	const username = "USERNAME_PRIVATE_SENTINEL"
	const bio = "BIO_PRIVATE_SENTINEL"
	const reason = "MODEL_REASON_PRIVATE_SENTINEL"
	const providerError = "PROVIDER_ERROR_PRIVATE_SENTINEL"
	const lookupError = "LOOKUP_ERROR_PRIVATE_SENTINEL"
	core, logs := observer.New(zap.DebugLevel)
	var calls atomic.Int32
	p := NewProfileInspector(profileInspectorTestConfig(), profileJudgeFunc(func(_ context.Context, in ProfileInput) (ProfileVerdict, error) {
		verdict := profileInspectorTestAD(in)
		verdict.Reason = reason
		if calls.Add(1) == 2 {
			return verdict, errors.New(providerError)
		}
		return verdict, nil
	}), zap.New(core))
	ctx := profileResolverTestContext(t)
	key := profileResolverTestKey(1, 42)
	items := profileInspectorTestItems("你好")
	items[0].Sender = SenderSnapshot{DisplayName: name, Username: username, Eligible: true}
	items[0].ProfileLoader = func(context.Context) (string, error) { return bio, nil }
	profileInspectorTestNoCallbacks(t, items)
	first, detected := p.Check(ctx, key, items)
	if !detected || first.Reason != reason {
		t.Fatal("transient event did not retain the validated model reason")
	}
	event, detected := p.Check(ctx, key, items)
	profileInspectorTestNoEvent(t, event, detected)
	items[0].ProfileLoader = func(context.Context) (string, error) { return bio, errors.New(lookupError) }
	if _, detected := p.Check(ctx, profileResolverTestKey(2, 42), items); !detected {
		t.Fatal("failed lookup did not retain name-based judging")
	}
	var lookups, cacheHits, modelErrors int
	for _, entry := range logs.All() {
		fields := entry.ContextMap()
		raw, err := json.Marshal(fields)
		if err != nil {
			t.Fatal(err)
		}
		logged := entry.Message + string(raw)
		for _, forbidden := range []string{name, username, bio, reason, providerError, lookupError} {
			if strings.Contains(logged, forbidden) {
				t.Fatalf("profile data leaked into logs: %s", forbidden)
			}
		}
		if _, ok := fields["error"]; ok {
			t.Fatal("raw error field was logged")
		}
		if hit, ok := fields["cache_hit"].(bool); ok {
			lookups++
			if hit {
				cacheHits++
			}
			if fields["bot_id"] == nil || fields["user_id"] != key.UserID || fields["status"] == nil || fields["duration"] == nil {
				t.Fatalf("lookup log lacks required safe metadata: %+v", fields)
			}
		}
		if fields["status"] == "model_error" {
			modelErrors++
		}
	}
	if lookups != 3 || cacheHits != 1 || modelErrors != 1 {
		t.Fatalf("lookup/cache/error logs = %d/%d/%d, want 3/1/1", lookups, cacheHits, modelErrors)
	}
}

func TestProfileInspectorConfiguresResolver(t *testing.T) {
	cfg := profileInspectorTestConfig()
	p := NewProfileInspector(cfg, profileJudgeFunc(func(context.Context, ProfileInput) (ProfileVerdict, error) {
		return ProfileVerdict{Verdict: profileVerdictNormal}, nil
	}), nil)
	if p.resolver.ttl != 137*time.Second || p.resolver.timeout != 7*time.Second || cap(p.slots) != 4 {
		t.Fatalf("resolver TTL/timeout/slots = %s/%s/%d, want 137s/7s/4", p.resolver.ttl, p.resolver.timeout, cap(p.slots))
	}
	items := profileInspectorTestItems("你好")
	profileInspectorTestNoCallbacks(t, items)
	event, detected := p.Check(profileResolverTestContext(t), profileResolverTestKey(1, 42), items)
	profileInspectorTestNoEvent(t, event, detected)
}

func profileInspectorTestConfig() config.LLMAdFilterConfig {
	return config.LLMAdFilterConfig{
		Model: "profile-inspector-test-model", MaxTextChars: 500,
		ProfileBait: config.ProfileBaitConfig{Mode: "observe", CacheTTLSeconds: 137, LookupTimeoutSeconds: 7},
	}
}

func profileInspectorTestItems(texts ...string) []*BatchedItem {
	items := make([]*BatchedItem, len(texts))
	for i, text := range texts {
		items[i] = &BatchedItem{Text: text, MessageID: int64(i + 1), Sender: SenderSnapshot{DisplayName: "开户返佣", Eligible: true}}
	}
	return items
}

func profileInspectorTestAD(in ProfileInput) ProfileVerdict {
	source, quote := profileEvidenceDisplay, in.Sender.DisplayName
	if quote == "" {
		source, quote = profileEvidenceUsername, in.Sender.Username
	}
	if quote == "" {
		source, quote = profileEvidenceBio, in.Sender.Bio
	}
	return ProfileVerdict{
		Verdict: profileVerdictAD, Reason: "profile advertises a service",
		Evidence: []ProfileEvidence{{Source: source, Quote: quote}},
	}
}

func profileInspectorTestNoCallbacks(t *testing.T, items []*BatchedItem) {
	t.Helper()
	var calls atomic.Int32
	for _, item := range items {
		if item == nil {
			continue
		}
		item.OnApprove = func() { calls.Add(1) }
		item.OnReject = func(RejectMeta) { calls.Add(1) }
		item.OnProfileDetected = func(ProfileEvent) { calls.Add(1) }
	}
	t.Cleanup(func() {
		if calls.Load() != 0 {
			t.Errorf("inspector invoked item callbacks %d times", calls.Load())
		}
	})
}

func profileInspectorTestNoEvent(t *testing.T, event ProfileEvent, detected bool) {
	t.Helper()
	if detected || !reflect.DeepEqual(event, ProfileEvent{}) {
		t.Fatalf("event=%+v detected=%t, want zero event and false", event, detected)
	}
}

func profileInspectorTestHash(t *testing.T, fields ProfileFields) string {
	t.Helper()
	raw, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

type profileInspectorTestResult struct {
	event    ProfileEvent
	detected bool
}

func profileInspectorTestAsync(p *ProfileInspector, ctx context.Context, key BatchKey, items []*BatchedItem) <-chan profileInspectorTestResult {
	result := make(chan profileInspectorTestResult, 1)
	go func() {
		event, detected := p.Check(ctx, key, items)
		result <- profileInspectorTestResult{event: event, detected: detected}
	}()
	return result
}

func profileInspectorTestAwait(t *testing.T, ctx context.Context, result <-chan profileInspectorTestResult) profileInspectorTestResult {
	t.Helper()
	select {
	case got := <-result:
		return got
	case <-ctx.Done():
		t.Fatal("inspector did not complete before the test deadline")
		return profileInspectorTestResult{}
	}
}
