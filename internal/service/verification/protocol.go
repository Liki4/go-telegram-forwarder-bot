package verification

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Protocol is the Go side of the stateless Worker protocol. The session ID
// references a server-side grant, not a Telegram identity supplied by the UI.
type Protocol struct{ requestKey, receiptKey []byte }

func NewProtocol(secret string) (*Protocol, error) {
	key, err := hex.DecodeString(secret)
	if err != nil || len(key) != 32 {
		return nil, errors.New("verification secret must be 32 hex-encoded bytes")
	}
	return &Protocol{requestKey: mac(key, "tg-verify/v1/request"), receiptKey: mac(key, "tg-verify/v1/receipt")}, nil
}

func mac(key []byte, data string) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(data))
	return h.Sum(nil)
}

func (p *Protocol) Request(session string, expires time.Time) string {
	body := "q1." + session + "." + strconv.FormatInt(expires.Unix(), 10)
	return body + "." + base64.RawURLEncoding.EncodeToString(mac(p.requestKey, body))
}

// VerifyReceipt only authenticates the Worker. The caller must still match
// the original Bot, private sender, live session and one-time SQL version.
func (p *Protocol) VerifyReceipt(raw string, now time.Time) (string, bool) {
	if len(raw) > 160 {
		return "", false
	}
	parts := strings.Split(raw, ".")
	if len(parts) != 5 || parts[0] != "r1" || len(parts[4]) != 43 {
		return "", false
	}
	body := strings.Join(parts[:4], ".")
	expected := base64.RawURLEncoding.EncodeToString(mac(p.receiptKey, body))
	if !hmac.Equal([]byte(expected), []byte(parts[4])) {
		return "", false
	}
	id, err := uuid.Parse(parts[1])
	if err != nil || id == uuid.Nil || id.String() != parts[1] {
		return "", false
	}
	issued, e1 := strconv.ParseUint(parts[2], 10, 63)
	expiry, e2 := strconv.ParseUint(parts[3], 10, 63)
	if e1 != nil || e2 != nil || expiry <= issued || expiry-issued > 120 || int64(issued) > now.Unix()+30 || int64(expiry) <= now.Unix() {
		return "", false
	}
	return parts[1], true
}
