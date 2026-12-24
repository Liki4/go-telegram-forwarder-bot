package verification

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	origin = "https://verify.example.com"
	sid    = "287638de-fe61-49ac-8ccb-53e8bdbf3757"
	// Independently signed Telegram test fixture (bot 123:test). Includes an
	// additional signature field and both a literal + and encoded spaces.
	data     = "user=%7B%22id%22%3A42%2C%22first_name%22%3A%22Guest%22%2C%22last_name%22%3A%22Adams+%2B+Doe%22%7D&auth_date=1800000000&query_id=abc&signature=X_123"
	initData = data + "&hash=7fe1ff17e93221a3044eaeb37b4fed62cbd6d50d5b78373055d21a9c250cca45"
	verified = `{"success":true,"hostname":"verify.example.com","action":"guest_verify","cdata":"` + sid + `"}`
)

func testService(t *testing.T, verify http.HandlerFunc) (*Service, *atomic.Int32) {
	t.Helper()
	server := httptest.NewServer(verify)
	t.Cleanup(server.Close)
	var consumed atomic.Int32
	s := New(origin, "public-key", "server-secret", func(id string) (string, int64, error) {
		if id != sid {
			return "", 0, errors.New("not found")
		}
		return "123:test", 42, nil
	}, func(id string) error {
		if id != sid {
			t.Error("consumed another session")
		}
		if !consumed.CompareAndSwap(0, 1) {
			return errors.New("expired")
		}
		return nil
	})
	s.now = func() time.Time { return time.Unix(1800000010, 0) }
	s.endpoint = server.URL
	return s, &consumed
}

func submit(h http.Handler, session, init, answer string) *httptest.ResponseRecorder {
	payload, _ := json.Marshal(map[string]string{"initData": init, "token": answer})
	r := httptest.NewRequest(http.MethodPost, origin+"/verify?s="+session, bytes.NewReader(payload))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Origin", origin)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestSignedIdentityAndAtomicRedemption(t *testing.T) {
	s, consumed := testService(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.ParseForm() != nil || len(r.PostForm) != 2 || r.Form.Get("secret") != "server-secret" || r.Form.Get("response") != "answer" {
			t.Error("expected only secret and response in server-side POST")
		}
		io.WriteString(w, verified)
	})
	h := s.Handler()
	var wg sync.WaitGroup
	var successes atomic.Int32
	for range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := submit(h, sid, initData, "answer")
			switch r.Code {
			case 204:
				successes.Add(1)
			case 410:
			default:
				t.Errorf("unexpected result %d %q", r.Code, r.Body.String())
			}
		}()
	}
	wg.Wait()
	if successes.Load() != 1 || consumed.Load() != 1 {
		t.Fatalf("%d successes, %d redeemed", successes.Load(), consumed.Load())
	}
}

func TestInvalidIdentityNeverCallsProvider(t *testing.T) {
	s, consumed := testService(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("sent to provider before authenticating")
		io.WriteString(w, verified)
	})
	for name, init := range map[string]string{
		"no hash":    data,
		"wrong bot":  data + "&hash=da32dd0358deae188d10a61c283d51122ba971ed7a2a648034004669dcbc7d83",
		"tampered":   strings.Replace(initData, "Adams", "Eve", 1),
		"wrong user": strings.Replace(data, "3A42", "3A43", 1) + "&hash=c43a967c5771e9573a2ace0c18238c7416c923074a87abf37cff420dc3707027",
		"expired":    strings.Replace(data, "1800000000", "1799999300", 1) + "&hash=cb4e1ea959fd5d9da283b2f1dea02394d0063ea85bc57ee86a3961a23eb2f226",
		"future":     strings.Replace(data, "1800000000", "1800000900", 1) + "&hash=ece36b0a8b66b1fd526438121dbb09c2c4a5a8a02b3ae14caa1afa3826ce19bc",
		"ambiguous":  initData + "&user=0",
		"oversize":   initData + strings.Repeat("a", 32768),
	} {
		t.Run(name, func(t *testing.T) {
			if w := submit(s.Handler(), sid, init, "answer"); w.Code < 400 || strings.Contains(w.Body.String(), "Guest") {
				t.Errorf("invalid identity: %d %s", w.Code, w.Body.String())
			}
		})
	}
	if w := submit(s.Handler(), "287638de-fe61-49ac-8ccb-53e8bdbf3756", initData, "answer"); w.Code != 410 {
		t.Errorf("missing session: %d", w.Code)
	}
	if w := submit(s.Handler(), sid, initData, strings.Repeat("q", 2049)); w.Code != 400 {
		t.Errorf("token length: %d", w.Code)
	}
	if consumed.Load() != 0 {
		t.Fatal("redeemed without Telegram identity")
	}
}

func TestSiteverifyMustMatchSessionAndWidget(t *testing.T) {
	for name, body := range map[string]string{
		"negative":    strings.Replace(verified, "true", "false", 1),
		"hostname":    strings.Replace(verified, "verify.example.com", "other.example.com", 1),
		"action":      strings.Replace(verified, "guest_verify", "other", 1),
		"session":     strings.Replace(verified, sid, "mismatch", 1),
		"incomplete":  `{"success":true}`,
		"malformed":   verified + "junk",
		"unavailable": verified,
	} {
		t.Run(name, func(t *testing.T) {
			s, consumed := testService(t, func(w http.ResponseWriter, r *http.Request) {
				if name == "unavailable" {
					w.WriteHeader(503)
				}
				io.WriteString(w, body)
			})
			w := submit(s.Handler(), sid, initData, "answer")
			if w.Code < 400 || consumed.Load() != 0 {
				t.Errorf("%d, redeemed %d", w.Code, consumed.Load())
			}
		})
	}
}

func TestMiniAppPrivacyAndOrigin(t *testing.T) {
	s, _ := testService(t, func(w http.ResponseWriter, r *http.Request) { t.Error("unexpected provider call") })
	h := s.Handler()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", origin+"/verify?s="+sid, nil))
	if w.Code != 200 || !strings.Contains(w.Body.String(), "public-key") || strings.Contains(w.Body.String(), "server-secret") || strings.Contains(w.Body.String(), "123:test") || !strings.Contains(w.Header().Get("Cache-Control"), "no-store") || w.Header().Get("Referrer-Policy") != "no-referrer" {
		t.Fatal("page must serve only public data and must not leak session via referrer or cache")
	}
	for _, session := range []string{"", sid + "&s=" + sid, "bogus"} {
		w = httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", origin+"/verify?s="+session, nil))
		if w.Code != 400 {
			t.Errorf("invalid session %q: %d", session, w.Code)
		}
	}
	r := httptest.NewRequest("POST", origin+"/verify?s="+sid, strings.NewReader(fmt.Sprintf(`{"initData":%q,"token":"answer"}`, initData)))
	r.Header.Set("Origin", "https://other.example.com")
	r.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 403 {
		t.Errorf("cross-origin status %d", w.Code)
	}
}
