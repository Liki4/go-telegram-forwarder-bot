package forwarder_bot

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"go-telegram-forwarder-bot/internal/service/adfilter"

	"github.com/PaulSonOfLars/gotgbot/v2"
)

// fakeProfileChatGetter wraps a callback so tests can record calls and
// script responses without a real bot.
type fakeProfileChatGetter struct {
	calls    int
	lastCtx  context.Context
	lastID   int64
	lastOpts *gotgbot.GetChatOpts
	fn       func(ctx context.Context, chatID int64, opts *gotgbot.GetChatOpts) (*gotgbot.ChatFullInfo, error)
}

func (f *fakeProfileChatGetter) GetChatWithContext(ctx context.Context, chatID int64, opts *gotgbot.GetChatOpts) (*gotgbot.ChatFullInfo, error) {
	f.calls++
	f.lastCtx = ctx
	f.lastID = chatID
	f.lastOpts = opts
	if f.fn == nil {
		return nil, errors.New("unexpected call")
	}
	return f.fn(ctx, chatID, opts)
}

// eligiblePrivateMessage builds a message from a private chat where the
// sender matches the chat (the standard eligible shape).
func eligiblePrivateMessage() *gotgbot.Message {
	return &gotgbot.Message{
		MessageId: 100,
		From: &gotgbot.User{
			Id:        42,
			IsBot:     false,
			FirstName: "Alice",
			LastName:  "Smith",
			Username:  "alice",
		},
		Chat: gotgbot.Chat{
			Id:   42,
			Type: "private",
		},
		Date: 1_700_000_000,
		Text: "hello there",
	}
}

func TestProfileMetadataEligible(t *testing.T) {
	getter := &fakeProfileChatGetter{}
	m := eligiblePrivateMessage()

	snap, hasMedia, loader := profileMetadata(m, getter)

	if !snap.Eligible {
		t.Fatalf("expected snapshot eligible")
	}
	if snap.DisplayName != "Alice Smith" {
		t.Errorf("DisplayName = %q, want %q", snap.DisplayName, "Alice Smith")
	}
	if snap.Username != "alice" {
		t.Errorf("Username = %q, want %q", snap.Username, "alice")
	}
	if hasMedia {
		t.Errorf("expected no media for pure text message")
	}
	if loader == nil {
		t.Fatalf("expected non-nil loader for eligible snapshot")
	}
	if getter.calls != 0 {
		t.Errorf("loader must be lazy: got %d call(s) before invocation", getter.calls)
	}

	// Loader uses the exact supplied ctx and captured chat id.
	ctx := context.WithValue(context.Background(), ctxKey{}, "sentinel")
	getter.fn = func(ctx context.Context, chatID int64, opts *gotgbot.GetChatOpts) (*gotgbot.ChatFullInfo, error) {
		if ctx.Value(ctxKey{}) != "sentinel" {
			return nil, errors.New("ctx not propagated")
		}
		return &gotgbot.ChatFullInfo{Id: chatID, Type: "private", Bio: "bio text"}, nil
	}
	bio, err := loader(ctx)
	if err != nil {
		t.Fatalf("loader error: %v", err)
	}
	if bio != "bio text" {
		t.Errorf("bio = %q, want %q", bio, "bio text")
	}
	if getter.calls != 1 {
		t.Errorf("calls = %d, want 1", getter.calls)
	}
	if getter.lastID != 42 {
		t.Errorf("lastID = %d, want 42", getter.lastID)
	}
	if getter.lastCtx.Value(ctxKey{}) != "sentinel" {
		t.Errorf("loader did not pass caller ctx to getter")
	}
	if getter.lastOpts != nil {
		t.Errorf("expected nil GetChatOpts, got %+v", getter.lastOpts)
	}
}

type ctxKey struct{}

func TestProfileMetadataSnapshotImmutable(t *testing.T) {
	getter := &fakeProfileChatGetter{}
	m := eligiblePrivateMessage()

	snap, _, loader := profileMetadata(m, getter)

	// Mutate the SDK message after metadata extraction; neither the
	// snapshot nor the loader target may change.
	m.From.Id = 999
	m.From.FirstName = "Mallory"
	m.From.LastName = "Evil"
	m.From.Username = "mallory"
	m.Chat.Id = 999

	if snap.DisplayName != "Alice Smith" {
		t.Errorf("snapshot DisplayName changed to %q", snap.DisplayName)
	}
	if snap.Username != "alice" {
		t.Errorf("snapshot Username changed to %q", snap.Username)
	}

	getter.fn = func(ctx context.Context, chatID int64, opts *gotgbot.GetChatOpts) (*gotgbot.ChatFullInfo, error) {
		return &gotgbot.ChatFullInfo{Id: chatID, Type: "private", Bio: "b"}, nil
	}
	bio, err := loader(context.Background())
	if err != nil {
		t.Fatalf("loader error: %v", err)
	}
	if bio != "b" {
		t.Errorf("bio = %q, want %q", bio, "b")
	}
	if getter.lastID != 42 {
		t.Errorf("loader targeted chat %d, want 42", getter.lastID)
	}
}

func TestProfileMetadataIneligible(t *testing.T) {
	cases := []struct {
		name  string
		msg   *gotgbot.Message
		gettr *fakeProfileChatGetter
	}{
		{"nil message", nil, &fakeProfileChatGetter{}},
		{"nil from", &gotgbot.Message{Chat: gotgbot.Chat{Id: 42, Type: "private"}}, &fakeProfileChatGetter{}},
		{"non private chat", &gotgbot.Message{
			From: &gotgbot.User{Id: 42, FirstName: "A"},
			Chat: gotgbot.Chat{Id: -100, Type: "supergroup"},
		}, &fakeProfileChatGetter{}},
		{"sender chat present", &gotgbot.Message{
			From:       &gotgbot.User{Id: 42, FirstName: "A"},
			Chat:       gotgbot.Chat{Id: 42, Type: "private"},
			SenderChat: &gotgbot.Chat{Id: -100, Type: "channel"},
		}, &fakeProfileChatGetter{}},
		{"id mismatch", &gotgbot.Message{
			From: &gotgbot.User{Id: 7, FirstName: "A"},
			Chat: gotgbot.Chat{Id: 42, Type: "private"},
		}, &fakeProfileChatGetter{}},
		{"nonpositive ids", &gotgbot.Message{
			From: &gotgbot.User{Id: 0, FirstName: "A"},
			Chat: gotgbot.Chat{Id: 0, Type: "private"},
		}, &fakeProfileChatGetter{}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			snap, hasMedia, loader := profileMetadata(tc.msg, tc.gettr)

			if tc.msg == nil {
				if hasMedia != true {
					t.Errorf("nil message hasMedia = %v, want true", hasMedia)
				}
			}
			if snap.Eligible {
				t.Errorf("expected ineligible snapshot")
			}
			if loader != nil {
				t.Errorf("expected nil loader for ineligible case")
			}
			if tc.gettr != nil && tc.gettr.calls != 0 {
				t.Errorf("expected zero getter calls, got %d", tc.gettr.calls)
			}
			// Zero sender snapshot expected for all ineligible cases.
			if snap.DisplayName != "" || snap.Username != "" {
				t.Errorf("expected zero snapshot, got %+v", snap)
			}
		})
	}
}

func TestProfileMetadataNilGetter(t *testing.T) {
	// A nil getter never yields a loader and never queries, but the
	// snapshot still describes an eligible private sender.
	snap, hasMedia, loader := profileMetadata(eligiblePrivateMessage(), nil)

	if !snap.Eligible {
		t.Errorf("expected eligible snapshot even with nil getter")
	}
	if snap.DisplayName != "Alice Smith" || snap.Username != "alice" {
		t.Errorf("unexpected snapshot: %+v", snap)
	}
	if hasMedia {
		t.Errorf("expected no media for text message")
	}
	if loader != nil {
		t.Errorf("expected nil loader for nil getter")
	}
}

func TestProfileMetadataBotFlagNotGate(t *testing.T) {
	getter := &fakeProfileChatGetter{}
	for _, isBot := range []bool{false, true} {
		m := eligiblePrivateMessage()
		m.From.IsBot = isBot
		snap, _, loader := profileMetadata(m, getter)
		if !snap.Eligible {
			t.Errorf("IsBot=%v must not affect eligibility", isBot)
		}
		if loader == nil {
			t.Errorf("IsBot=%v must not suppress loader", isBot)
		}
	}
	if getter.calls != 0 {
		t.Errorf("unexpected getter calls: %d", getter.calls)
	}
}

func TestProfileLoaderSuccessCases(t *testing.T) {
	t.Run("empty bio is valid", func(t *testing.T) {
		getter := &fakeProfileChatGetter{
			fn: func(ctx context.Context, chatID int64, opts *gotgbot.GetChatOpts) (*gotgbot.ChatFullInfo, error) {
				return &gotgbot.ChatFullInfo{Id: 42, Type: "private", Bio: ""}, nil
			},
		}
		_, _, loader := profileMetadata(eligiblePrivateMessage(), getter)
		bio, err := loader(context.Background())
		if err != nil {
			t.Fatalf("error: %v", err)
		}
		if bio != "" {
			t.Errorf("bio = %q, want empty", bio)
		}
	})

	t.Run("group description never used as bio", func(t *testing.T) {
		getter := &fakeProfileChatGetter{
			fn: func(ctx context.Context, chatID int64, opts *gotgbot.GetChatOpts) (*gotgbot.ChatFullInfo, error) {
				// Type private so it passes validation; Description set but must be ignored.
				return &gotgbot.ChatFullInfo{Id: 42, Type: "private", Bio: "", Description: "group desc"}, nil
			},
		}
		_, _, loader := profileMetadata(eligiblePrivateMessage(), getter)
		bio, err := loader(context.Background())
		if err != nil {
			t.Fatalf("error: %v", err)
		}
		if bio != "" {
			t.Errorf("bio = %q, want empty (Description must not leak)", bio)
		}
	})
}

func TestProfileLoaderInvalidInfo(t *testing.T) {
	cases := []struct {
		name string
		info *gotgbot.ChatFullInfo
	}{
		{"nil info", nil},
		{"group type", &gotgbot.ChatFullInfo{Id: 42, Type: "group", Bio: "g"}},
		{"id mismatch", &gotgbot.ChatFullInfo{Id: 43, Type: "private", Bio: "b"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			getter := &fakeProfileChatGetter{
				fn: func(ctx context.Context, chatID int64, opts *gotgbot.GetChatOpts) (*gotgbot.ChatFullInfo, error) {
					return tc.info, nil
				},
			}
			_, _, loader := profileMetadata(eligiblePrivateMessage(), getter)
			bio, err := loader(context.Background())
			if err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
			var ple *adfilter.ProfileLookupError
			if !errors.As(err, &ple) {
				t.Fatalf("expected *adfilter.ProfileLookupError, got %T", err)
			}
			if ple.Error() != "profile lookup failed" {
				t.Errorf("unsafe Error(): %q", ple.Error())
			}
			if bio != "" {
				t.Errorf("bio = %q, want empty on invalid info", bio)
			}
		})
	}
}

func TestProfileLoaderErrorWrapping(t *testing.T) {
	newLoader := func(fn func(ctx context.Context, chatID int64, opts *gotgbot.GetChatOpts) (*gotgbot.ChatFullInfo, error)) adfilter.ProfileLoader {
		getter := &fakeProfileChatGetter{fn: fn}
		_, _, loader := profileMetadata(eligiblePrivateMessage(), getter)
		if loader == nil {
			t.Fatal("expected loader")
		}
		return loader
	}

	t.Run("429 with positive retry_after", func(t *testing.T) {
		loader := newLoader(func(ctx context.Context, chatID int64, opts *gotgbot.GetChatOpts) (*gotgbot.ChatFullInfo, error) {
			return nil, &gotgbot.TelegramError{
				Code: 429,
				ResponseParams: &gotgbot.ResponseParameters{
					RetryAfter: 12,
				},
			}
		})
		_, err := loader(context.Background())
		var ple *adfilter.ProfileLookupError
		if !errors.As(err, &ple) {
			t.Fatalf("want ProfileLookupError, got %T", err)
		}
		if ple.RetryAfter != 12*1e9 {
			t.Errorf("RetryAfter = %v, want 12s", ple.RetryAfter)
		}
	})

	t.Run("429 wrapped in fmt.Errorf preserves retry_after and original pointer", func(t *testing.T) {
		original := &gotgbot.TelegramError{
			Code: 429,
			ResponseParams: &gotgbot.ResponseParameters{
				RetryAfter: 12,
			},
		}
		loader := newLoader(func(ctx context.Context, chatID int64, opts *gotgbot.GetChatOpts) (*gotgbot.ChatFullInfo, error) {
			return nil, fmt.Errorf("lookup: %w", original)
		})
		_, err := loader(context.Background())
		var ple *adfilter.ProfileLookupError
		if !errors.As(err, &ple) {
			t.Fatalf("want ProfileLookupError, got %T", err)
		}
		if ple.RetryAfter != 12*1e9 {
			t.Errorf("RetryAfter = %v, want 12s", ple.RetryAfter)
		}
		var te *gotgbot.TelegramError
		if !errors.As(err, &te) {
			t.Fatalf("want to recover TelegramError through wrapper, got %T", err)
		}
		if te != original {
			t.Errorf("recovered TelegramError %p is not the original pointer %p", te, original)
		}
	})

	t.Run("429 with nil params falls back to 30s", func(t *testing.T) {
		loader := newLoader(func(ctx context.Context, chatID int64, opts *gotgbot.GetChatOpts) (*gotgbot.ChatFullInfo, error) {
			return nil, &gotgbot.TelegramError{Code: 429}
		})
		_, err := loader(context.Background())
		var ple *adfilter.ProfileLookupError
		if !errors.As(err, &ple) {
			t.Fatalf("want ProfileLookupError, got %T", err)
		}
		if ple.RetryAfter != 30*1e9 {
			t.Errorf("RetryAfter = %v, want 30s fallback", ple.RetryAfter)
		}
	})

	t.Run("429 with zero retry_after falls back to 30s", func(t *testing.T) {
		loader := newLoader(func(ctx context.Context, chatID int64, opts *gotgbot.GetChatOpts) (*gotgbot.ChatFullInfo, error) {
			return nil, &gotgbot.TelegramError{
				Code:           429,
				ResponseParams: &gotgbot.ResponseParameters{RetryAfter: 0},
			}
		})
		_, err := loader(context.Background())
		var ple *adfilter.ProfileLookupError
		if !errors.As(err, &ple) {
			t.Fatalf("want ProfileLookupError, got %T", err)
		}
		if ple.RetryAfter != 30*1e9 {
			t.Errorf("RetryAfter = %v, want 30s fallback", ple.RetryAfter)
		}
	})

	t.Run("429 with negative retry_after falls back to 30s", func(t *testing.T) {
		loader := newLoader(func(ctx context.Context, chatID int64, opts *gotgbot.GetChatOpts) (*gotgbot.ChatFullInfo, error) {
			return nil, &gotgbot.TelegramError{
				Code:           429,
				ResponseParams: &gotgbot.ResponseParameters{RetryAfter: -5},
			}
		})
		_, err := loader(context.Background())
		var ple *adfilter.ProfileLookupError
		if !errors.As(err, &ple) {
			t.Fatalf("want ProfileLookupError, got %T", err)
		}
		if ple.RetryAfter != 30*1e9 {
			t.Errorf("RetryAfter = %v, want 30s fallback", ple.RetryAfter)
		}
	})

	t.Run("extreme retry_after clamped without overflow", func(t *testing.T) {
		loader := newLoader(func(ctx context.Context, chatID int64, opts *gotgbot.GetChatOpts) (*gotgbot.ChatFullInfo, error) {
			return nil, &gotgbot.TelegramError{
				Code:           429,
				ResponseParams: &gotgbot.ResponseParameters{RetryAfter: int64(1) << 60},
			}
		})
		_, err := loader(context.Background())
		var ple *adfilter.ProfileLookupError
		if !errors.As(err, &ple) {
			t.Fatalf("want ProfileLookupError, got %T", err)
		}
		if ple.RetryAfter <= 0 {
			t.Errorf("RetryAfter must stay positive, got %v", ple.RetryAfter)
		}
	})

	t.Run("non-429 has no retry", func(t *testing.T) {
		loader := newLoader(func(ctx context.Context, chatID int64, opts *gotgbot.GetChatOpts) (*gotgbot.ChatFullInfo, error) {
			return nil, &gotgbot.TelegramError{
				Code:           400,
				ResponseParams: &gotgbot.ResponseParameters{RetryAfter: 999},
			}
		})
		_, err := loader(context.Background())
		var ple *adfilter.ProfileLookupError
		if !errors.As(err, &ple) {
			t.Fatalf("want ProfileLookupError, got %T", err)
		}
		if ple.RetryAfter != 0 {
			t.Errorf("RetryAfter = %v, want 0 for non-429", ple.RetryAfter)
		}
	})

	t.Run("errors.Is on underlying error", func(t *testing.T) {
		sentinel := errors.New("network dial failure")
		loader := newLoader(func(ctx context.Context, chatID int64, opts *gotgbot.GetChatOpts) (*gotgbot.ChatFullInfo, error) {
			return nil, fmt.Errorf("wrap: %w", sentinel)
		})
		_, err := loader(context.Background())
		if !errors.Is(err, sentinel) {
			t.Errorf("errors.Is failed for underlying error")
		}
	})

	t.Run("context error preserved", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		loader := newLoader(func(ctx context.Context, chatID int64, opts *gotgbot.GetChatOpts) (*gotgbot.ChatFullInfo, error) {
			return nil, ctx.Err()
		})
		_, err := loader(ctx)
		if !errors.Is(err, context.Canceled) {
			t.Errorf("errors.Is(context.Canceled) failed: %v", err)
		}
	})

	t.Run("raw secret URL not leaked in Error()", func(t *testing.T) {
		const secret = "https://api.telegram.org/bot123456:ABC-SECRET/sendMessage"
		loader := newLoader(func(ctx context.Context, chatID int64, opts *gotgbot.GetChatOpts) (*gotgbot.ChatFullInfo, error) {
			return nil, errors.New("GET " + secret + " failed")
		})
		_, err := loader(context.Background())
		if err == nil {
			t.Fatal("expected error")
		}
		if strings.Contains(err.Error(), secret) {
			t.Errorf("Error() leaked secret URL: %q", err.Error())
		}
		if strings.Contains(err.Error(), "ABC-SECRET") {
			t.Errorf("Error() leaked token: %q", err.Error())
		}
	})
}

func TestProfileLoaderSingleCallPerInvocation(t *testing.T) {
	getter := &fakeProfileChatGetter{
		fn: func(ctx context.Context, chatID int64, opts *gotgbot.GetChatOpts) (*gotgbot.ChatFullInfo, error) {
			return &gotgbot.ChatFullInfo{Id: 42, Type: "private", Bio: "b"}, nil
		},
	}
	_, _, loader := profileMetadata(eligiblePrivateMessage(), getter)
	for i := 1; i <= 3; i++ {
		if _, err := loader(context.Background()); err != nil {
			t.Fatalf("call %d error: %v", i, err)
		}
		if getter.calls != i {
			t.Errorf("after %d invocations, calls = %d", i, getter.calls)
		}
	}
}

func TestHasMedia(t *testing.T) {
	ptrMsg := func(f func(*gotgbot.Message)) *gotgbot.Message {
		m := eligiblePrivateMessage()
		if f != nil {
			f(m)
		}
		return m
	}

	cases := []struct {
		name    string
		msg     *gotgbot.Message
		wantMed bool
	}{
		{"nil message", nil, true},
		{"pure text", ptrMsg(nil), false},
		{"photo plus text", ptrMsg(func(m *gotgbot.Message) {
			m.Photo = []gotgbot.PhotoSize{{FileId: "f1"}}
			m.Text = "look at this"
		}), true},
		{"photo non-empty required", ptrMsg(func(m *gotgbot.Message) {
			m.Photo = []gotgbot.PhotoSize{}
		}), false},
		{"caption only no media", ptrMsg(func(m *gotgbot.Message) {
			m.Text = ""
			m.Caption = "my caption"
		}), true},
		{"empty text no media no caption", ptrMsg(func(m *gotgbot.Message) {
			m.Text = ""
		}), true},
		{"animation", ptrMsg(func(m *gotgbot.Message) {
			m.Animation = &gotgbot.Animation{FileId: "a"}
		}), true},
		{"audio", ptrMsg(func(m *gotgbot.Message) {
			m.Audio = &gotgbot.Audio{FileId: "a"}
		}), true},
		{"document", ptrMsg(func(m *gotgbot.Message) {
			m.Document = &gotgbot.Document{FileId: "d"}
		}), true},
		{"sticker", ptrMsg(func(m *gotgbot.Message) {
			m.Sticker = &gotgbot.Sticker{FileId: "s"}
		}), true},
		{"video", ptrMsg(func(m *gotgbot.Message) {
			m.Video = &gotgbot.Video{FileId: "v"}
		}), true},
		{"video note", ptrMsg(func(m *gotgbot.Message) {
			m.VideoNote = &gotgbot.VideoNote{FileId: "vn"}
		}), true},
		{"voice", ptrMsg(func(m *gotgbot.Message) {
			m.Voice = &gotgbot.Voice{FileId: "vo"}
		}), true},
		{"contact", ptrMsg(func(m *gotgbot.Message) {
			m.Contact = &gotgbot.Contact{UserId: 1}
		}), true},
		{"location", ptrMsg(func(m *gotgbot.Message) {
			m.Location = &gotgbot.Location{Latitude: 1, Longitude: 2}
		}), true},
		{"venue", ptrMsg(func(m *gotgbot.Message) {
			m.Venue = &gotgbot.Venue{Title: "v"}
		}), true},
		{"poll", ptrMsg(func(m *gotgbot.Message) {
			m.Poll = &gotgbot.Poll{Id: "p"}
		}), true},
		{"dice", ptrMsg(func(m *gotgbot.Message) {
			m.Dice = &gotgbot.Dice{Emoji: "🎲"}
		}), true},
		{"game", ptrMsg(func(m *gotgbot.Message) {
			m.Game = &gotgbot.Game{Title: "g"}
		}), true},
		{"paid media", ptrMsg(func(m *gotgbot.Message) {
			m.PaidMedia = &gotgbot.PaidMediaInfo{}
		}), true},
		{"story", ptrMsg(func(m *gotgbot.Message) {
			m.Story = &gotgbot.Story{}
		}), true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := hasMedia(tc.msg); got != tc.wantMed {
				t.Errorf("hasMedia(%s) = %v, want %v", tc.name, got, tc.wantMed)
			}
		})
	}
}

func TestProfileAdapterImplementsGetter(t *testing.T) {
	// Compile-time proof the fake satisfies the production interface and
	// that *gotgbot.Bot's method matches the interface signature.
	var _ profileChatGetter = (*fakeProfileChatGetter)(nil)
	var _ profileChatGetter = (*gotgbot.Bot)(nil)
}
