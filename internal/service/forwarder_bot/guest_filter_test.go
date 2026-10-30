package forwarder_bot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"go-telegram-forwarder-bot/internal/config"
	"go-telegram-forwarder-bot/internal/models"
	"go-telegram-forwarder-bot/internal/repository"
	"go-telegram-forwarder-bot/internal/service/adfilter"
	"go-telegram-forwarder-bot/internal/service/blacklist"
	"go-telegram-forwarder-bot/internal/service/message"

	"github.com/PaulSonOfLars/gotgbot/v2"
	"github.com/PaulSonOfLars/gotgbot/v2/ext"
	"github.com/google/uuid"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"gorm.io/gorm"
)

func TestGuestReviewOrderAndDecisions(t *testing.T) {
	blacklistErr := errors.New("blacklist unavailable")
	lookupErr := errors.New("bot lookup unavailable")
	approveErr := errors.New("forward failed")
	for _, tc := range []struct {
		name         string
		blacklisted  bool
		blacklistErr error
		ruleHit      bool
		llmEnabled   bool
		llmErr       error
		approveErr   error
		want         []string
		wantWarnings []error
		wantErr      error
	}{
		{name: "disabled approves in order", want: []string{"blacklist", "rule", "llm", "approve"}},
		{name: "blacklist silently denies", blacklisted: true, want: []string{"blacklist"}},
		{name: "blacklist error continues", blacklistErr: blacklistErr, want: []string{"blacklist", "warn", "rule", "llm", "approve"}, wantWarnings: []error{blacklistErr}},
		{name: "blacklist true with error continues", blacklisted: true, blacklistErr: blacklistErr, want: []string{"blacklist", "warn", "rule", "llm", "approve"}, wantWarnings: []error{blacklistErr}},
		{name: "rule denies before llm", ruleHit: true, llmEnabled: true, want: []string{"blacklist", "rule", "notify:link"}},
		{name: "enabled only enqueues", llmEnabled: true, want: []string{"blacklist", "rule", "llm", "enqueue"}},
		{name: "repo error fails open", llmErr: lookupErr, want: []string{"blacklist", "rule", "llm", "warn", "approve"}, wantWarnings: []error{lookupErr}},
		{name: "llm true with error still fails open", llmEnabled: true, llmErr: lookupErr, want: []string{"blacklist", "rule", "llm", "warn", "approve"}, wantWarnings: []error{lookupErr}},
		{name: "approve error propagates", approveErr: approveErr, want: []string{"blacklist", "rule", "llm", "approve"}, wantErr: approveErr},
		{name: "repo error preserves approve error", llmErr: lookupErr, approveErr: approveErr, want: []string{"blacklist", "rule", "llm", "warn", "approve"}, wantWarnings: []error{lookupErr}, wantErr: approveErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var calls []string
			var warnings []error
			err := reviewGuest(ctx, guestReviewOps{
				blacklisted: func() (bool, error) {
					calls = append(calls, "blacklist")
					return tc.blacklisted, tc.blacklistErr
				},
				rule: func() (bool, string) {
					calls = append(calls, "rule")
					return tc.ruleHit, "link"
				},
				notifyRule: func(reason string) { calls = append(calls, "notify:"+reason) },
				llmEnabled: func() (bool, error) {
					calls = append(calls, "llm")
					return tc.llmEnabled, tc.llmErr
				},
				enqueue: func() { calls = append(calls, "enqueue") },
				approve: func(callCtx context.Context) error {
					if callCtx != ctx {
						t.Error("approval did not receive the caller context")
					}
					calls = append(calls, "approve")
					return tc.approveErr
				},
				warn: func(message string, err error) {
					if message == "" {
						t.Error("warning message is empty")
					}
					calls = append(calls, "warn")
					warnings = append(warnings, err)
				},
			})
			if !errors.Is(err, tc.wantErr) {
				t.Errorf("reviewGuest error = %v, want %v", err, tc.wantErr)
			}
			if !reflect.DeepEqual(calls, tc.want) {
				t.Errorf("calls = %v, want %v", calls, tc.want)
			}
			if !reflect.DeepEqual(warnings, tc.wantWarnings) {
				t.Errorf("warnings = %v, want %v", warnings, tc.wantWarnings)
			}
		})
	}
}

func TestGuestReplyApprovalFreezesTargetsAndContinuesOnError(t *testing.T) {
	targets := []int64{303, 101, 303}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	firstErr := errors.New("first recipient unavailable")
	var sent, failed []int64
	approve := guestReplyApproval(targets, func(callCtx context.Context, target int64) error {
		if callCtx != ctx {
			t.Error("reply send did not receive caller context")
		}
		sent = append(sent, target)
		if len(sent) == 1 {
			return firstErr
		}
		return nil
	}, func(target int64, err error) {
		if !errors.Is(err, firstErr) {
			t.Errorf("onError = %v, want first send error", err)
		}
		failed = append(failed, target)
	})
	targets[0], targets[1], targets[2] = 999, 888, 777
	if err := approve(ctx); err != nil {
		t.Fatalf("reply approval error = %v, want nil", err)
	}
	if !reflect.DeepEqual(sent, []int64{303, 101, 303}) || !reflect.DeepEqual(failed, []int64{303}) {
		t.Errorf("sent = %v, failed = %v; want frozen ordered targets and first failure", sent, failed)
	}
}

type guestTestTrace struct {
	mu    sync.Mutex
	calls []string
}

func (r *guestTestTrace) add(call string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, call)
}

func (r *guestTestTrace) snapshot() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.calls...)
}

type guestBotRepoStub struct {
	repository.BotRepository
	get func(uuid.UUID) (*models.ForwarderBot, error)
}

func (r guestBotRepoStub) GetByID(id uuid.UUID) (*models.ForwarderBot, error) { return r.get(id) }

type guestRecipientRepoStub struct {
	repository.RecipientRepository
	get func(uuid.UUID, int64) (*models.Recipient, error)
}

func (r guestRecipientRepoStub) GetByBotIDAndChatID(id uuid.UUID, chatID int64) (*models.Recipient, error) {
	return r.get(id, chatID)
}

type guestLookupRepoStub struct {
	repository.GuestRepository
	get func(uuid.UUID, int64) (*models.Guest, error)
}

func (r guestLookupRepoStub) GetByBotIDAndUserID(id uuid.UUID, userID int64) (*models.Guest, error) {
	return r.get(id, userID)
}

type guestBlacklistRepoStub struct {
	repository.BlacklistRepository
	get func(uuid.UUID, uuid.UUID) (*models.Blacklist, error)
}

func (r guestBlacklistRepoStub) GetLatestByBotIDAndGuestID(botID, guestID uuid.UUID) (*models.Blacklist, error) {
	return r.get(botID, guestID)
}

type guestMappingRepoStub struct {
	repository.MessageMappingRepository
	get func(uuid.UUID, int64, int64) ([]*models.MessageMapping, error)
}

func (r guestMappingRepoStub) GetAllByGuestMessage(botID uuid.UUID, chatID, messageID int64) ([]*models.MessageMapping, error) {
	return r.get(botID, chatID, messageID)
}

// Pipeline callbacks run on the batcher's timer goroutine. Unlike the synchronous
// audit helpers, these repositories protect every recorded access with a mutex.
type guestAuditRepoStub struct {
	repository.AuditLogRepository
	mu      sync.Mutex
	entries []*models.AuditLog
	err     error
	trace   *guestTestTrace
}

func (r *guestAuditRepoStub) Create(entry *models.AuditLog) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.entries = append(r.entries, entry)
	r.trace.add("audit")
	return r.err
}

func (r *guestAuditRepoStub) snapshot() []*models.AuditLog {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]*models.AuditLog(nil), r.entries...)
}

type guestUserRepoStub struct {
	repository.UserRepository
	trace *guestTestTrace
}

func (r guestUserRepoStub) GetByTelegramUserID(userID int64) (*models.User, error) {
	r.trace.add(fmt.Sprintf("user:%d", userID))
	return nil, gorm.ErrRecordNotFound
}

type guestForwardCall struct {
	route                              string
	ctx                                context.Context
	bot                                *gotgbot.Bot
	botID                              uuid.UUID
	chatID, messageID, replyID, target int64
	message                            *gotgbot.Message
}

type guestForwarderStub struct {
	mu          sync.Mutex
	calls       []guestForwardCall
	trace       *guestTestTrace
	done        chan guestForwardCall
	result      *message.ForwardResult
	err         error
	replyErrors map[int64]error
}

func (f *guestForwarderStub) record(call guestForwardCall) {
	f.mu.Lock()
	f.calls = append(f.calls, call)
	f.mu.Unlock()
	f.trace.add("forward:" + call.route)
	f.done <- call
}

func (f *guestForwarderStub) snapshot() []guestForwardCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]guestForwardCall(nil), f.calls...)
}

func (f *guestForwarderStub) ForwardToRecipients(ctx context.Context, b *gotgbot.Bot, botID uuid.UUID, chatID int64, m *gotgbot.Message) (*message.ForwardResult, error) {
	f.record(guestForwardCall{route: "ordinary", ctx: ctx, bot: b, botID: botID, chatID: chatID, messageID: m.MessageId, message: m})
	return f.result, f.err
}

func (f *guestForwarderStub) ForwardReplyToGuest(ctx context.Context, b *gotgbot.Bot, botID uuid.UUID, chatID int64, m *gotgbot.Message) error {
	f.record(guestForwardCall{route: "recipient-reply", ctx: ctx, bot: b, botID: botID, chatID: chatID, messageID: m.MessageId, message: m})
	return f.err
}

func (f *guestForwarderStub) ForwardGuestReplyToRecipient(ctx context.Context, b *gotgbot.Bot, botID uuid.UUID, chatID, messageID, replyID, target int64) error {
	f.record(guestForwardCall{route: "guest-reply", ctx: ctx, bot: b, botID: botID, chatID: chatID, messageID: messageID, replyID: replyID, target: target})
	return f.replyErrors[target]
}

type guestAPICall struct {
	method string
	params map[string]string
}

type guestBotClientStub struct {
	mu      sync.Mutex
	calls   []guestAPICall
	trace   *guestTestTrace
	done    chan guestAPICall
	sendErr error
	getErr  error
}

func (c *guestBotClientStub) RequestWithContext(_ context.Context, _ string, method string, params map[string]string, _ map[string]gotgbot.FileReader, _ *gotgbot.RequestOpts) (json.RawMessage, error) {
	copyParams := make(map[string]string, len(params))
	for key, value := range params {
		copyParams[key] = value
	}
	call := guestAPICall{method: method, params: copyParams}
	c.mu.Lock()
	c.calls = append(c.calls, call)
	c.mu.Unlock()
	c.trace.add("api:" + method)
	c.done <- call
	switch method {
	case "getChat":
		return json.RawMessage(fmt.Sprintf(`{"id":%s,"type":"private","bio":"commercial offer"}`, params["chat_id"])), c.getErr
	case "sendMessage":
		return json.RawMessage(`{"message_id":9001}`), c.sendErr
	case "setMyCommands", "setChatMenuButton":
		return json.RawMessage(`true`), nil
	default:
		return nil, fmt.Errorf("unexpected API method %s", method)
	}
}

func (c *guestBotClientStub) GetAPIURL(*gotgbot.RequestOpts) string { return "https://unused.invalid" }
func (c *guestBotClientStub) FileURL(string, string, *gotgbot.RequestOpts) string {
	return "https://unused.invalid/file"
}

func (c *guestBotClientStub) snapshot() []guestAPICall {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]guestAPICall(nil), c.calls...)
}

type guestBodyJudgeFunc func(context.Context, string) (adfilter.Result, error)

func (f guestBodyJudgeFunc) Judge(ctx context.Context, text string) (adfilter.Result, error) {
	return f(ctx, text)
}

type guestProfileJudgeFunc func(context.Context, adfilter.ProfileInput) (adfilter.ProfileVerdict, error)

func (f guestProfileJudgeFunc) JudgeProfile(ctx context.Context, input adfilter.ProfileInput) (adfilter.ProfileVerdict, error) {
	return f(ctx, input)
}

type guestHandlerFixture struct {
	s         *Service
	bot       *gotgbot.Bot
	client    *guestBotClientStub
	forwarder *guestForwarderStub
	audits    *guestAuditRepoStub
	trace     *guestTestTrace
	logs      *observer.ObservedLogs
	mappings  []*models.MessageMapping
}

func newGuestHandlerFixture() *guestHandlerFixture {
	trace := &guestTestTrace{}
	core, logs := observer.New(zap.DebugLevel)
	logger := zap.New(core)
	f := &guestHandlerFixture{trace: trace, logs: logs}
	f.client = &guestBotClientStub{trace: trace, done: make(chan guestAPICall, 32)}
	f.bot = &gotgbot.Bot{User: gotgbot.User{Id: 9000, IsBot: true}, Token: "local-test", BotClient: f.client}
	f.forwarder = &guestForwarderStub{
		trace: trace, done: make(chan guestForwardCall, 32), result: &message.ForwardResult{SuccessCount: 1},
	}
	f.audits = &guestAuditRepoStub{trace: trace}
	f.mappings = []*models.MessageMapping{{RecipientChatID: 303}, {RecipientChatID: 101}}
	f.s = &Service{
		botID: uuid.MustParse("c89d68d5-7e26-41b7-aa88-4b5b7fbe6520"),
		botRepo: guestBotRepoStub{get: func(uuid.UUID) (*models.ForwarderBot, error) {
			trace.add("bot")
			return &models.ForwarderBot{LLMAdFilterEnabled: true}, nil
		}},
		recipientRepo: guestRecipientRepoStub{get: func(_ uuid.UUID, chatID int64) (*models.Recipient, error) {
			trace.add(fmt.Sprintf("recipient:%d", chatID))
			return nil, gorm.ErrRecordNotFound
		}},
		messageMappingRepo: guestMappingRepoStub{get: func(_ uuid.UUID, chatID, messageID int64) ([]*models.MessageMapping, error) {
			trace.add(fmt.Sprintf("mappings:%d:%d", chatID, messageID))
			return f.mappings, nil
		}},
		userRepo: guestUserRepoStub{trace: trace}, auditLogRepo: f.audits,
		messageForwarder: f.forwarder, logger: logger, config: &config.Config{},
	}
	f.setBlacklist(nil, nil)
	f.s.commandsCache.Store("commands_set", true)
	return f
}

func (f *guestHandlerFixture) setBlacklist(record *models.Blacklist, lookupErr error) {
	guests := guestLookupRepoStub{get: func(_ uuid.UUID, userID int64) (*models.Guest, error) {
		f.trace.add(fmt.Sprintf("blacklist:%d", userID))
		return &models.Guest{ID: uuid.MustParse("14d169e9-37c0-4d88-aaeb-e801b6047494")}, lookupErr
	}}
	bans := guestBlacklistRepoStub{get: func(uuid.UUID, uuid.UUID) (*models.Blacklist, error) {
		if record == nil {
			return nil, gorm.ErrRecordNotFound
		}
		return record, nil
	}}
	f.s.blacklistService = blacklist.NewService(bans, guests, f.s.logger)
}

func (f *guestHandlerFixture) useBatcher(t *testing.T, mode string, window time.Duration, bodyAd bool, bodyErr error) {
	t.Helper()
	f.s.config.LLMAdFilter = config.LLMAdFilterConfig{
		Model: "local-model", MaxTextChars: 500,
		ProfileBait: config.ProfileBaitConfig{Mode: mode, CacheTTLSeconds: 300, LookupTimeoutSeconds: 1},
	}
	body := guestBodyJudgeFunc(func(_ context.Context, text string) (adfilter.Result, error) {
		f.trace.add("body:" + text)
		return adfilter.Result{IsAd: bodyAd, Reason: "body advertising"}, bodyErr
	})
	profile := guestProfileJudgeFunc(func(_ context.Context, input adfilter.ProfileInput) (adfilter.ProfileVerdict, error) {
		f.trace.add("profile:" + strings.Join(input.Messages, "|"))
		return adfilter.ProfileVerdict{Verdict: "AD", Reason: "commercial profile", Evidence: []adfilter.ProfileEvidence{{Source: "bio", Quote: "commercial offer"}}}, nil
	})
	inspector := adfilter.NewProfileInspector(f.s.config.LLMAdFilter, profile, f.s.logger)
	f.s.llmBatcher = adfilter.NewBatcher(body, window, f.s.logger, adfilter.WithProfileInspector(inspector))
	t.Cleanup(f.s.llmBatcher.FlushAll)
}

func guestTestMessage(reply bool) *gotgbot.Message {
	m := &gotgbot.Message{
		MessageId: 52, Chat: gotgbot.Chat{Id: 42, Type: "private"},
		From: &gotgbot.User{Id: 42, FirstName: "Guest", Username: "guest_test"}, Text: "hello",
	}
	if reply {
		m.ReplyToMessage = &gotgbot.Message{MessageId: 17}
	}
	return m
}

func guestWait[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	select {
	case value := <-ch:
		return value
	case <-timer.C:
		t.Fatal("timed out waiting for local callback")
		var zero T
		return zero
	}
}

func TestGuestHandlersUseOriginalRoutes(t *testing.T) {
	for _, reply := range []bool{false, true} {
		for _, queued := range []bool{false, true} {
			t.Run(fmt.Sprintf("reply=%t/queued=%t", reply, queued), func(t *testing.T) {
				f := newGuestHandlerFixture()
				if queued {
					f.useBatcher(t, "block", time.Hour, false, nil)
				}
				m := guestTestMessage(reply)
				update := &ext.Context{EffectiveMessage: m} // EffectiveUser/Chat are deliberately absent.
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				if err := f.s.HandleMessage(ctx, f.bot, update); err != nil {
					t.Fatal(err)
				}
				if queued {
					if calls := f.forwarder.snapshot(); len(calls) != 0 {
						t.Fatalf("enqueued message was also forwarded synchronously: %+v", calls)
					}
					// Neither mutable mapping records nor a later repository result may
					// redirect a reply already waiting in the LLM batch.
					f.mappings[0].RecipientChatID, f.mappings[1].RecipientChatID = 999, 888
					f.mappings = nil
					cancel()
					f.s.llmBatcher.FlushAll()
				}
				calls := f.forwarder.snapshot()
				wantCount := 1
				if reply {
					wantCount = 2
				}
				if len(calls) != wantCount {
					t.Fatalf("forward calls = %+v, want %d", calls, wantCount)
				}
				for index, call := range calls {
					if call.bot != f.bot || call.botID != f.s.botID || call.chatID != 42 || call.messageID != 52 {
						t.Errorf("forwarding did not use original message IDs/bot: %+v", call)
					}
					if reply {
						if call.route != "guest-reply" || call.replyID != 17 || call.target != []int64{303, 101}[index] {
							t.Errorf("reply lost route/target/reply ID: %+v", call)
						}
					} else if call.route != "ordinary" || call.message != m {
						t.Errorf("ordinary message used wrong route/message: %+v", call)
					}
					if queued {
						if call.ctx == ctx {
							t.Error("queued approval reused canceled handler context")
						}
					} else if call.ctx != ctx {
						t.Error("synchronous approval replaced handler context")
					}
				}
				want := []string{"blacklist:42", "forward:ordinary"}
				if reply {
					want = []string{"recipient:42", "mappings:42:17", "blacklist:42", "forward:guest-reply", "forward:guest-reply"}
				}
				if queued {
					forwardAt := len(want) - wantCount
					want = append(append(append([]string(nil), want[:forwardAt]...), "bot"), want[forwardAt:]...)
				}
				if got := f.trace.snapshot(); !reflect.DeepEqual(got, want) {
					t.Errorf("routing/review order = %v, want %v", got, want)
				}
			})
		}
	}
}

func TestGuestHandlersGuardIncompleteUpdates(t *testing.T) {
	for _, handler := range []string{"message", "reply"} {
		for _, tc := range []struct {
			name   string
			update *ext.Context
		}{
			{name: "nil update"},
			{name: "missing message", update: &ext.Context{}},
			{name: "missing sender", update: &ext.Context{EffectiveMessage: &gotgbot.Message{Chat: gotgbot.Chat{Id: 42, Type: "private"}}}},
		} {
			t.Run(handler+"/"+tc.name, func(t *testing.T) {
				defer func() {
					if value := recover(); value != nil {
						t.Errorf("incomplete update panicked: %v", value)
					}
				}()
				f := newGuestHandlerFixture()
				call := f.s.HandleMessage
				if handler == "reply" {
					call = f.s.HandleReply
				}
				if err := call(context.Background(), f.bot, tc.update); err != nil {
					t.Errorf("guard error = %v, want nil", err)
				}
				if calls := f.trace.snapshot(); len(calls) != 0 {
					t.Errorf("incomplete update did work: %v", calls)
				}
			})
		}
	}
}

func TestGuestReplyNoMappingSkipsAllReview(t *testing.T) {
	for _, tc := range []struct {
		name     string
		mappings []*models.MessageMapping
		err      error
	}{
		{name: "empty mapping"},
		{name: "mapping lookup failure", err: errors.New("mapping unavailable")},
		{name: "mapping result with error", mappings: []*models.MessageMapping{{RecipientChatID: 303}}, err: errors.New("partial lookup failure")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newGuestHandlerFixture()
			f.useBatcher(t, "block", time.Hour, false, nil)
			f.s.config.AdFilter.Enabled = true
			f.s.messageMappingRepo = guestMappingRepoStub{get: func(_ uuid.UUID, chatID, replyID int64) ([]*models.MessageMapping, error) {
				f.trace.add(fmt.Sprintf("mappings:%d:%d", chatID, replyID))
				return tc.mappings, tc.err
			}}
			m := guestTestMessage(true)
			m.Entities = []gotgbot.MessageEntity{{Type: "url"}}
			if err := f.s.HandleMessage(context.Background(), f.bot, ext.NewContext(f.bot, &gotgbot.Update{Message: m}, nil)); err != nil {
				t.Fatal(err)
			}
			f.s.llmBatcher.FlushAll()
			if got, want := f.trace.snapshot(), []string{"recipient:42", "mappings:42:17"}; !reflect.DeepEqual(got, want) {
				t.Errorf("unmapped reply did moderation/model/forward work: %v, want %v", got, want)
			}
		})
	}
}

func TestGuestRecipientReplyBypassesAllReview(t *testing.T) {
	for _, forwardErr := range []error{nil, errors.New("recipient reply forward failed")} {
		t.Run(fmt.Sprintf("error=%v", forwardErr), func(t *testing.T) {
			f := newGuestHandlerFixture()
			f.useBatcher(t, "block", time.Hour, true, nil)
			f.s.config.AdFilter.Enabled = true
			f.setBlacklist(&models.Blacklist{RequestType: models.BlacklistRequestTypeBan, Status: models.BlacklistStatusApproved}, nil)
			f.s.recipientRepo = guestRecipientRepoStub{get: func(_ uuid.UUID, chatID int64) (*models.Recipient, error) {
				f.trace.add(fmt.Sprintf("recipient:%d", chatID))
				return &models.Recipient{}, nil
			}}
			f.forwarder.err = forwardErr
			m := guestTestMessage(true)
			m.Entities = []gotgbot.MessageEntity{{Type: "url"}}
			err := f.s.HandleReply(context.Background(), f.bot, &ext.Context{EffectiveMessage: m})
			if !errors.Is(err, forwardErr) {
				t.Errorf("recipient reply error = %v, want %v", err, forwardErr)
			}
			f.s.llmBatcher.FlushAll()
			if got, want := f.trace.snapshot(), []string{"recipient:42", "forward:recipient-reply"}; !reflect.DeepEqual(got, want) {
				t.Errorf("recipient reply did guest review work: %v, want %v", got, want)
			}
			calls := f.forwarder.snapshot()
			if len(calls) != 1 || calls[0].message != m || calls[0].chatID != 42 || calls[0].botID != f.s.botID {
				t.Errorf("recipient reply route = %+v", calls)
			}
		})
	}
}

func TestGuestReviewHandlersDenyBeforeLLMAndProfile(t *testing.T) {
	for _, mode := range []string{"off", "observe", "block"} {
		for _, reply := range []bool{false, true} {
			for _, deny := range []string{"blacklist", "rule"} {
				t.Run(fmt.Sprintf("mode=%s/reply=%t/%s", mode, reply, deny), func(t *testing.T) {
					f := newGuestHandlerFixture()
					f.useBatcher(t, mode, time.Hour, false, nil)
					f.s.config.AdFilter.Enabled = true
					if deny == "blacklist" {
						f.setBlacklist(&models.Blacklist{RequestType: models.BlacklistRequestTypeBan, Status: models.BlacklistStatusApproved}, nil)
					}
					m := guestTestMessage(reply)
					m.Entities = []gotgbot.MessageEntity{{Type: "url"}}
					if err := f.s.HandleMessage(context.Background(), f.bot, ext.NewContext(f.bot, &gotgbot.Update{Message: m}, nil)); err != nil {
						t.Fatal(err)
					}
					f.s.llmBatcher.FlushAll()
					want := []string{"blacklist:42"}
					if reply {
						want = append([]string{"recipient:42", "mappings:42:17"}, want...)
					}
					if deny == "rule" {
						want = append(want, "api:sendMessage")
						calls := f.client.snapshot()
						if len(calls) != 1 || calls[0].params["chat_id"] != "42" || calls[0].params["text"] != "Your message was not forwarded because it contains a link (http/https)." {
							t.Errorf("rule notice changed: %+v", calls)
						}
					}
					if got := f.trace.snapshot(); !reflect.DeepEqual(got, want) {
						t.Errorf("deny order/work = %v, want %v", got, want)
					}
				})
			}
		}
	}
}

func TestGuestReviewHandlersLLMDisabledOrLookupFailure(t *testing.T) {
	lookupErr := errors.New("bot lookup unavailable")
	for _, reply := range []bool{false, true} {
		for _, tc := range []struct {
			name        string
			nilBatcher  bool
			bot         *models.ForwarderBot
			err         error
			wantWarning bool
		}{
			{name: "global nil batcher", nilBatcher: true, bot: &models.ForwarderBot{LLMAdFilterEnabled: true}},
			{name: "per bot disabled", bot: &models.ForwarderBot{}},
			{name: "repo error", err: lookupErr, wantWarning: true},
			{name: "nil record", wantWarning: true},
			{name: "enabled record with repo error", bot: &models.ForwarderBot{LLMAdFilterEnabled: true}, err: lookupErr, wantWarning: true},
		} {
			t.Run(fmt.Sprintf("reply=%t/%s", reply, tc.name), func(t *testing.T) {
				defer func() {
					if value := recover(); value != nil {
						t.Errorf("fail-open gate panicked: %v", value)
					}
				}()
				f := newGuestHandlerFixture()
				if !tc.nilBatcher {
					f.useBatcher(t, "block", time.Hour, false, nil)
				}
				f.s.botRepo = guestBotRepoStub{get: func(uuid.UUID) (*models.ForwarderBot, error) {
					f.trace.add("bot")
					return tc.bot, tc.err
				}}
				m := guestTestMessage(reply)
				// Rule checks are independently disabled: entities must not cause a
				// block when AdFilter.Enabled is false.
				m.Entities = []gotgbot.MessageEntity{{Type: "url"}}
				if err := f.s.HandleMessage(context.Background(), f.bot, ext.NewContext(f.bot, &gotgbot.Update{Message: m}, nil)); err != nil {
					t.Fatal(err)
				}
				want := []string{"blacklist:42"}
				if reply {
					want = append([]string{"recipient:42", "mappings:42:17"}, want...)
				}
				if !tc.nilBatcher {
					want = append(want, "bot")
				}
				if reply {
					want = append(want, "forward:guest-reply", "forward:guest-reply")
				} else {
					want = append(want, "forward:ordinary")
				}
				if got := f.trace.snapshot(); !reflect.DeepEqual(got, want) {
					t.Errorf("disabled/error gate = %v, want %v", got, want)
				}
				warnings := f.logs.FilterLevelExact(zap.WarnLevel).Len()
				if (warnings == 1) != tc.wantWarning || warnings > 1 {
					t.Errorf("warning count = %d, want warning %t", warnings, tc.wantWarning)
				}
			})
		}
	}
}

func TestGuestReviewHandlersBlacklistErrorFailsOpen(t *testing.T) {
	for _, reply := range []bool{false, true} {
		t.Run(fmt.Sprintf("reply=%t", reply), func(t *testing.T) {
			f := newGuestHandlerFixture()
			f.setBlacklist(nil, errors.New("blacklist lookup unavailable"))
			m := guestTestMessage(reply)
			if err := f.s.HandleMessage(context.Background(), f.bot, ext.NewContext(f.bot, &gotgbot.Update{Message: m}, nil)); err != nil {
				t.Fatal(err)
			}
			want := 1
			if reply {
				want = 2
			}
			if len(f.forwarder.snapshot()) != want || f.logs.FilterLevelExact(zap.WarnLevel).Len() != 1 {
				t.Errorf("blacklist failure did not warn and forward: %v", f.trace.snapshot())
			}
		})
	}
}

func TestGuestHandlerForwardResults(t *testing.T) {
	forwardErr := errors.New("forward unavailable")
	for _, queued := range []bool{false, true} {
		for _, tc := range []struct {
			name   string
			result *message.ForwardResult
			err    error
		}{
			{name: "nil result"},
			{name: "partial failure", result: &message.ForwardResult{SuccessCount: 1, FailureCount: 2}},
			{name: "forward error", err: forwardErr},
		} {
			t.Run(fmt.Sprintf("queued=%t/%s", queued, tc.name), func(t *testing.T) {
				defer func() {
					if value := recover(); value != nil {
						t.Errorf("forward result panicked: %v", value)
					}
				}()
				f := newGuestHandlerFixture()
				f.forwarder.result, f.forwarder.err = tc.result, tc.err
				if queued {
					f.useBatcher(t, "off", time.Hour, false, nil)
				}
				m := guestTestMessage(false)
				err := f.s.HandleMessage(context.Background(), f.bot, ext.NewContext(f.bot, &gotgbot.Update{Message: m}, nil))
				wantErr := tc.err
				if queued {
					wantErr = nil
					f.s.llmBatcher.FlushAll()
				}
				if !errors.Is(err, wantErr) {
					t.Errorf("handler error = %v, want %v", err, wantErr)
				}
				if calls := f.forwarder.snapshot(); len(calls) != 1 || calls[0].route != "ordinary" {
					t.Errorf("approval calls = %+v, want one ordinary forward", calls)
				}
				if tc.result != nil && tc.result.FailureCount > 0 && f.logs.FilterLevelExact(zap.WarnLevel).Len() != 1 {
					t.Error("partial failure warning was lost")
				}
				if queued && tc.err != nil && f.logs.FilterLevelExact(zap.ErrorLevel).Len() == 0 {
					t.Error("asynchronous approval error was not logged")
				}
			})
		}
	}
}

func TestGuestReplyHandlerContinuesAfterFirstForwardError(t *testing.T) {
	f := newGuestHandlerFixture()
	f.forwarder.replyErrors = map[int64]error{303: errors.New("first recipient unavailable")}
	m := guestTestMessage(true)
	if err := f.s.HandleMessage(context.Background(), f.bot, ext.NewContext(f.bot, &gotgbot.Update{Message: m}, nil)); err != nil {
		t.Errorf("guest reply send error must remain nonterminal: %v", err)
	}
	calls := f.forwarder.snapshot()
	if len(calls) != 2 || calls[0].target != 303 || calls[1].target != 101 || f.logs.FilterLevelExact(zap.WarnLevel).Len() != 1 {
		t.Errorf("reply continuation changed: calls=%+v, warnings=%d", calls, f.logs.FilterLevelExact(zap.WarnLevel).Len())
	}
}

func TestGuestHandlerPreservesSystemAndCommandRouting(t *testing.T) {
	for _, kind := range []string{"system", "command cached", "command uncached"} {
		t.Run(kind, func(t *testing.T) {
			f := newGuestHandlerFixture()
			f.useBatcher(t, "block", time.Hour, true, nil)
			f.s.config.AdFilter.Enabled = true
			f.setBlacklist(&models.Blacklist{RequestType: models.BlacklistRequestTypeBan, Status: models.BlacklistStatusApproved}, nil)
			m := guestTestMessage(false)
			m.Entities = []gotgbot.MessageEntity{{Type: "url"}}
			if kind == "system" {
				m.NewChatTitle = "renamed"
			} else {
				m.Text = "/help"
				if kind == "command uncached" {
					f.s.commandsCache.Delete("commands_set")
				}
			}
			if err := f.s.HandleMessage(context.Background(), f.bot, ext.NewContext(f.bot, &gotgbot.Update{Message: m}, nil)); err != nil {
				t.Fatal(err)
			}
			f.s.llmBatcher.FlushAll()
			calls := f.trace.snapshot()
			for _, call := range calls {
				if strings.HasPrefix(call, "blacklist:") || strings.HasPrefix(call, "body:") || strings.HasPrefix(call, "profile:") || strings.HasPrefix(call, "forward:") || call == "api:getChat" || call == "audit" {
					t.Errorf("system/command underwent guest moderation: %v", calls)
				}
			}
			api := f.client.snapshot()
			if kind == "system" {
				if len(calls) != 0 {
					t.Errorf("system message did work: %v", calls)
				}
			} else {
				if len(api) == 0 || api[len(api)-1].method != "sendMessage" || !strings.Contains(api[len(api)-1].params["text"], "ForwarderBot Commands") {
					t.Errorf("command was not routed to real help handler: %+v", api)
				}
				if kind == "command uncached" {
					var methods []string
					for _, call := range api {
						methods = append(methods, call.method)
					}
					if want := []string{"setMyCommands", "setMyCommands", "setChatMenuButton", "sendMessage"}; !reflect.DeepEqual(methods, want) {
						t.Errorf("command setup API calls = %v, want %v", methods, want)
					}
				}
			}
		})
	}
}

func TestGuestReviewInboundGuards(t *testing.T) {
	for _, m := range []*gotgbot.Message{nil, {}} {
		f := newGuestHandlerFixture()
		approved := 0
		if err := f.s.reviewGuestInbound(context.Background(), f.bot, m, func(context.Context) error { approved++; return nil }); err != nil {
			t.Errorf("review guard error = %v", err)
		}
		if approved != 0 || len(f.trace.snapshot()) != 0 {
			t.Errorf("review guard performed work: approved=%d trace=%v", approved, f.trace.snapshot())
		}
	}
}

func TestGuestBatchItemCapturesMetadataAndScalars(t *testing.T) {
	for _, tc := range []struct {
		name, text, caption, want string
		media                     bool
	}{
		{name: "trim text", text: " \nhello\t ", want: "hello"},
		{name: "caption fallback", text: " \n ", caption: " \tcaption body\n ", want: "caption body", media: true},
		{name: "text precedes caption", text: " body ", caption: " ignored ", want: "body", media: true},
		{name: "empty media", media: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newGuestHandlerFixture()
			m := guestTestMessage(false)
			m.Text, m.Caption, m.From.LastName = tc.text, tc.caption, "Person"
			item := f.s.llmBatchItem(f.bot, m, func(context.Context) error { return nil })
			wantSender := adfilter.SenderSnapshot{DisplayName: "Guest Person", Username: "guest_test", Eligible: true}
			if item.Text != tc.want || item.MessageID != 52 || item.HasMedia != tc.media || item.Sender != wantSender || item.ProfileLoader == nil {
				t.Fatalf("batch metadata = %+v, want text=%q media=%t sender=%+v", item, tc.want, tc.media, wantSender)
			}
			if len(f.client.snapshot()) != 0 {
				t.Error("batch-item construction eagerly fetched a profile")
			}
			m.From.Id, m.Chat.Id, m.MessageId, m.Text, m.From.FirstName = 999, 888, 777, "mutated", "Changed"
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			if bio, err := item.ProfileLoader(ctx); err != nil || bio != "commercial offer" {
				t.Errorf("lazy loader = %q, %v", bio, err)
			}
			item.OnReject(adfilter.RejectMeta{Kind: "message", IsFirst: true, BatchSize: 1, Reason: "reason"})
			api := f.client.snapshot()
			if len(api) != 2 || api[0].method != "getChat" || api[0].params["chat_id"] != "42" || api[1].method != "sendMessage" || api[1].params["chat_id"] != "42" {
				t.Errorf("callbacks did not retain original chat ID: %+v", api)
			}
			entries := f.audits.snapshot()
			if len(entries) != 1 {
				t.Fatalf("audit count = %d, want 1", len(entries))
			}
			details := decodeAuditDetails(t, entries[0])
			if details["guest_user_id"] != float64(42) || details["message_id"] != float64(52) || details["truncated_text"] != tc.want || item.Sender != wantSender {
				t.Errorf("callbacks/metadata read mutable SDK fields: item=%+v audit=%v", item, details)
			}
		})
	}
}

func TestGuestQueuedOrdinaryAndReplyApprovalsStaySeparate(t *testing.T) {
	f := newGuestHandlerFixture()
	f.useBatcher(t, "block", time.Hour, false, nil)
	ordinary, reply := guestTestMessage(false), guestTestMessage(true)
	reply.MessageId = 53
	for _, m := range []*gotgbot.Message{ordinary, reply} {
		if err := f.s.HandleMessage(context.Background(), f.bot, ext.NewContext(f.bot, &gotgbot.Update{Message: m}, nil)); err != nil {
			t.Fatal(err)
		}
	}
	if len(f.forwarder.snapshot()) != 0 {
		t.Fatal("queued approvals forwarded synchronously")
	}
	// A long, explicitly flushed window keeps this mixed-route check deterministic.
	f.s.llmBatcher.FlushAll()
	calls := f.forwarder.snapshot()
	if len(calls) != 3 {
		t.Fatalf("mixed batch forwards = %+v, want ordinary plus two mapped reply sends", calls)
	}
	if calls[0].route != "ordinary" || calls[0].message != ordinary || calls[0].messageID != 52 {
		t.Errorf("ordinary approval was replaced by reply approval: %+v", calls[0])
	}
	for index, call := range calls[1:] {
		if call.route != "guest-reply" || call.messageID != 53 || call.replyID != 17 || call.target != []int64{303, 101}[index] {
			t.Errorf("reply approval became a broadcast or lost its target: %+v", call)
		}
	}
}

func TestGuestHandlersBodyModelErrorFailsOpen(t *testing.T) {
	for _, reply := range []bool{false, true} {
		t.Run(fmt.Sprintf("reply=%t", reply), func(t *testing.T) {
			f := newGuestHandlerFixture()
			f.useBatcher(t, "block", time.Millisecond, false, errors.New("local model unavailable"))
			m := guestTestMessage(reply)
			m.Text = "你好"
			if err := f.s.HandleMessage(context.Background(), f.bot, ext.NewContext(f.bot, &gotgbot.Update{Message: m}, nil)); err != nil {
				t.Fatal(err)
			}
			guestWait(t, f.forwarder.done)
			wantCount := 1
			if reply {
				guestWait(t, f.forwarder.done)
				wantCount = 2
			}
			if len(f.forwarder.snapshot()) != wantCount || len(f.client.snapshot()) != 0 || len(f.audits.snapshot()) != 0 || f.logs.FilterLevelExact(zap.WarnLevel).Len() != 1 {
				t.Errorf("model error did not fail open without profile work: trace=%v logs=%+v", f.trace.snapshot(), f.logs.All())
			}
		})
	}
}

func TestGuestRuleNoticesAndNotificationFailure(t *testing.T) {
	for _, tc := range []struct {
		name, notice string
		setup        func(*gotgbot.Message)
	}{
		{name: "mention", setup: func(m *gotgbot.Message) { m.Entities = []gotgbot.MessageEntity{{Type: "mention"}} }, notice: "Your message was not forwarded because it contains a mention (@username)."},
		{name: "caption link", setup: func(m *gotgbot.Message) { m.CaptionEntities = []gotgbot.MessageEntity{{Type: "url"}} }, notice: "Your message was not forwarded because it contains a link (http/https)."},
		{name: "button", setup: func(m *gotgbot.Message) { m.ReplyMarkup = &gotgbot.InlineKeyboardMarkup{} }, notice: "Your message was not forwarded because it contains buttons."},
		{name: "via bot", setup: func(m *gotgbot.Message) { m.ViaBot = &gotgbot.User{} }, notice: "Your message was not forwarded because it was sent via another bot."},
		{name: "combined", setup: func(m *gotgbot.Message) { m.Entities = []gotgbot.MessageEntity{{Type: "mention"}, {Type: "url"}} }, notice: "Your message was not forwarded because it contains mention, link."},
	} {
		for _, fail := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/sendError=%t", tc.name, fail), func(t *testing.T) {
				f := newGuestHandlerFixture()
				f.s.config.AdFilter.Enabled = true
				if fail {
					f.client.sendErr = errors.New("notice unavailable")
				}
				m := guestTestMessage(true)
				tc.setup(m)
				if err := f.s.HandleMessage(context.Background(), f.bot, ext.NewContext(f.bot, &gotgbot.Update{Message: m}, nil)); err != nil {
					t.Errorf("rule notification error changed blocking decision: %v", err)
				}
				api := f.client.snapshot()
				if len(f.forwarder.snapshot()) != 0 || len(api) != 1 || api[0].params["text"] != tc.notice || api[0].params["chat_id"] != "42" {
					t.Errorf("rule notice/decision changed: api=%+v forwards=%+v", api, f.forwarder.snapshot())
				}
				if (f.logs.FilterLevelExact(zap.WarnLevel).Len() == 1) != fail {
					t.Errorf("notification failure warning count = %d, want failure=%t", f.logs.FilterLevelExact(zap.WarnLevel).Len(), fail)
				}
			})
		}
	}
}

func TestGuestHandlersRealBatcherPipeline(t *testing.T) {
	for _, reply := range []bool{false, true} {
		for _, mode := range []string{"off", "observe", "block"} {
			for _, bodyAd := range []bool{false, true} {
				t.Run(fmt.Sprintf("reply=%t/mode=%s/bodyAD=%t", reply, mode, bodyAd), func(t *testing.T) {
					f := newGuestHandlerFixture()
					f.useBatcher(t, mode, time.Millisecond, bodyAd, nil)
					m := guestTestMessage(reply)
					m.Text = "你好"
					if err := f.s.HandleMessage(context.Background(), f.bot, ext.NewContext(f.bot, &gotgbot.Update{Message: m}, nil)); err != nil {
						t.Fatal(err)
					}
					blocked := bodyAd || mode == "block"
					if blocked {
						for call := guestWait(t, f.client.done); call.method != "sendMessage"; call = guestWait(t, f.client.done) {
						}
					} else {
						guestWait(t, f.forwarder.done)
						if reply {
							guestWait(t, f.forwarder.done)
						}
					}
					calls := f.forwarder.snapshot()
					if blocked && len(calls) != 0 {
						t.Errorf("blocked batch forwarded: %+v", calls)
					}
					if !blocked {
						wantCount := 1
						if reply {
							wantCount = 2
						}
						if len(calls) != wantCount {
							t.Fatalf("approved forward calls = %+v, want %d", calls, wantCount)
						}
						for i, call := range calls {
							if reply {
								if call.route != "guest-reply" || call.replyID != 17 || call.target != []int64{303, 101}[i] {
									t.Errorf("profile approval changed reply targets/route: %+v", call)
								}
							} else if call.route != "ordinary" {
								t.Errorf("profile approval changed ordinary route: %+v", call)
							}
						}
					}
					entries := f.audits.snapshot()
					if bodyAd || mode != "off" {
						if len(entries) != 1 {
							t.Fatalf("audit count = %d, want one (never duplicate body/profile)", len(entries))
						}
						wantAction := models.AuditLogActionLLMAdBlocked
						if !bodyAd {
							wantAction = models.AuditLogActionProfileBaitObserved
							if mode == "block" {
								wantAction = models.AuditLogActionProfileBaitBlocked
							}
						}
						if entries[0].ActionType != wantAction {
							t.Errorf("audit action = %s, want %s", entries[0].ActionType, wantAction)
						}
						details := decodeAuditDetails(t, entries[0])
						if details["guest_user_id"] != float64(42) || details["bot_id"] != f.s.botID.String() {
							t.Errorf("audit uses wrong message sender/bot: %v", details)
						}
						if !bodyAd && !reflect.DeepEqual(details["message_ids"], []any{float64(52)}) {
							t.Errorf("profile audit missing actual message ID: %v", details)
						}
					} else if len(entries) != 0 {
						t.Errorf("profile-off normal message created audits: %+v", entries)
					}
					var noticeCount, lookupCount int
					for _, call := range f.client.snapshot() {
						switch call.method {
						case "sendMessage":
							noticeCount++
							if call.params["chat_id"] != "42" || call.params["text"] != "Your message was not forwarded because it was identified as advertising content." {
								t.Errorf("generic block notice changed: %+v", call)
							}
						case "getChat":
							lookupCount++
						}
					}
					wantNotices := 0
					if blocked {
						wantNotices = 1
					}
					wantLookups := 0
					if !bodyAd && mode != "off" {
						wantLookups = 1
					}
					if noticeCount != wantNotices || lookupCount != wantLookups {
						t.Errorf("notices=%d lookups=%d, want %d/%d", noticeCount, lookupCount, wantNotices, wantLookups)
					}
					trace := f.trace.snapshot()
					bodyCount, profileCount := 0, 0
					for _, call := range trace {
						if strings.HasPrefix(call, "body:") {
							bodyCount++
							if call != "body:你好" {
								t.Errorf("body classifier received concatenated profile data: %q", call)
							}
						}
						if strings.HasPrefix(call, "profile:") {
							profileCount++
						}
					}
					if bodyCount != 1 || profileCount != wantLookups {
						t.Errorf("classifier calls body/profile=%d/%d, want 1/%d; trace=%v", bodyCount, profileCount, wantLookups, trace)
					}
				})
			}
		}
	}
}
