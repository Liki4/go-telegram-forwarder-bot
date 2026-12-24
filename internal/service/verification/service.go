// Package verification binds a Turnstile challenge to one authenticated Telegram Mini App user.
package verification

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"html/template"
	"io"
	"mime"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

const action = "guest_verify"

//go:embed index.html
var page string

//go:embed app.js
var app string

var miniApp = template.Must(template.New("verify").Parse(page))

type Service struct {
	origin, hostname, siteKey, secretKey string
	lookup                               func(string) (string, int64, error)
	consume                              func(string) error
	now                                  func() time.Time
	endpoint                             string
	client                               *http.Client
	slots                                chan struct{}
}

// New requires a validated HTTPS origin. lookup resolves a live, unguessable
// challenge ID; consume must atomically recheck its expiry and redeem it once.
func New(publicURL, siteKey, secretKey string, lookup func(session string) (botToken string, userID int64, err error), consume func(session string) error) *Service {
	u, err := url.Parse(publicURL)
	var hostname string
	if err == nil && u.Scheme == "https" {
		hostname = u.Hostname()
	}
	return &Service{
		origin: strings.TrimRight(publicURL, "/"), hostname: hostname, siteKey: siteKey, secretKey: secretKey,
		lookup: lookup, consume: consume, now: time.Now, slots: make(chan struct{}, 32),
		endpoint: "https://challenges.cloudflare.com/turnstile/v0/siteverify",
		client:   &http.Client{Timeout: 8 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	}
}

func (s *Service) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /verify/app.js", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		io.WriteString(w, app)
	})
	mux.HandleFunc("/verify", s.verify)
	return mux
}

func (s *Service) verify(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self' https://telegram.org https://challenges.cloudflare.com; frame-src https://challenges.cloudflare.com; connect-src 'self' https://challenges.cloudflare.com; style-src 'unsafe-inline'; img-src data:; base-uri 'none'; form-action 'none'; frame-ancestors https://*.telegram.org")
	query := r.URL.Query()
	id := query.Get("s")
	parsed, err := uuid.Parse(id)
	if err != nil || parsed == uuid.Nil || parsed.String() != id || len(query["s"]) != 1 {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if s.hostname == "" || s.siteKey == "" || s.secretKey == "" || s.lookup == nil || s.consume == nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	switch r.Method {
	case http.MethodGet:
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_ = miniApp.Execute(w, struct{ SiteKey, Action string }{s.siteKey, action})
	case http.MethodPost:
		if origin := r.Header.Get("Origin"); origin != "" && origin != s.origin {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		select {
		case s.slots <- struct{}{}:
			defer func() { <-s.slots }()
		default:
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.WriteHeader(s.submit(w, r, id))
	default:
		w.Header().Set("Allow", "GET, POST")
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (s *Service) submit(w http.ResponseWriter, r *http.Request, id string) int {
	if media, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); media != "application/json" {
		return http.StatusUnsupportedMediaType
	}
	var body struct {
		InitData string `json:"initData"`
		Token    string `json:"token"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10))
	if dec.Decode(&body) != nil || dec.Decode(new(any)) != io.EOF || body.InitData == "" || body.Token == "" || len(body.Token) > 2048 {
		return http.StatusBadRequest
	}
	token, uid, err := s.lookup(id)
	if err != nil {
		return http.StatusGone
	}
	if !authentic(body.InitData, token, uid, s.now()) {
		return http.StatusForbidden
	}
	if code := s.siteverify(r.Context(), id, body.Token); code != http.StatusOK {
		return code
	}
	if s.consume(id) != nil {
		return http.StatusGone
	}
	return http.StatusNoContent
}

// Telegram's bot-token check covers all decoded fields except hash, including
// signature when present. Never trust initDataUnsafe or a client-supplied ID.
func authentic(raw, botToken string, uid int64, now time.Time) bool {
	values, err := url.ParseQuery(raw)
	if err != nil || botToken == "" || uid <= 0 {
		return false
	}
	signature, err := hex.DecodeString(values.Get("hash"))
	if err != nil || len(signature) != sha256.Size {
		return false
	}
	var fields []string
	for key, v := range values {
		if len(v) != 1 || strings.ContainsAny(key, "\r\n=") || strings.ContainsAny(v[0], "\r\n") {
			return false
		}
		if key != "hash" {
			fields = append(fields, key+"="+v[0])
		}
	}
	sort.Strings(fields)
	key := hmac.New(sha256.New, []byte("WebAppData"))
	key.Write([]byte(botToken))
	mac := hmac.New(sha256.New, key.Sum(nil))
	mac.Write([]byte(strings.Join(fields, "\n")))
	if !hmac.Equal(mac.Sum(nil), signature) {
		return false
	}
	issued, err := strconv.ParseInt(values.Get("auth_date"), 10, 64)
	if err != nil || issued < now.Add(-10*time.Minute).Unix() || issued > now.Add(30*time.Second).Unix() {
		return false
	}
	var user struct {
		ID int64 `json:"id"`
	}
	return json.Unmarshal([]byte(values.Get("user")), &user) == nil && user.ID == uid
}

func (s *Service) siteverify(ctx context.Context, id, token string) int {
	form := url.Values{"secret": {s.secretKey}, "response": {token}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return http.StatusServiceUnavailable
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := s.client.Do(req)
	if err != nil {
		return http.StatusServiceUnavailable
	}
	defer resp.Body.Close()
	var result struct {
		Success  bool   `json:"success"`
		Hostname string `json:"hostname"`
		Action   string `json:"action"`
		CData    string `json:"cdata"`
	}
	const limit = 16 << 10
	buf, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || resp.StatusCode != http.StatusOK || len(buf) > limit || json.Unmarshal(buf, &result) != nil {
		return http.StatusServiceUnavailable
	}
	if !result.Success || !strings.EqualFold(result.Hostname, s.hostname) || result.Action != action || result.CData != id {
		return http.StatusUnprocessableEntity
	}
	return http.StatusOK
}
