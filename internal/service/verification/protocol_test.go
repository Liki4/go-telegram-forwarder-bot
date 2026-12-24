package verification

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

func TestWorkerWireProtocol(t *testing.T) {
	var v struct {
		Secret, Session, Request, Receipt, Late, Overlong string
		Now                                               int64
	}
	b, err := os.ReadFile("testdata/worker.json")
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	p, err := NewProtocol(v.Secret)
	if err != nil {
		t.Fatal(err)
	}
	if got := p.Request(v.Session, time.Unix(v.Now+600, 0)); got != v.Request {
		t.Fatalf("request mismatch: %s", got)
	}
	for _, tc := range []struct {
		data   string
		offset int64
		valid  bool
	}{
		{v.Receipt, 0, true}, {v.Receipt, -30, true}, {v.Receipt, -31, false}, {v.Receipt, 119, true}, {v.Receipt, 120, false},
		{v.Late, 599, true}, {v.Late, 600, false}, {v.Overlong, 0, false}, {v.Request, 0, false},
		{strings.Replace(v.Receipt, "955b", "855b", 1), 0, false}, {v.Receipt + "=", 0, false}, {strings.Repeat("a", 5000), 0, false}, {"", 0, false},
	} {
		sid, ok := p.VerifyReceipt(tc.data, time.Unix(v.Now+tc.offset, 0))
		if ok != tc.valid || ok && sid != v.Session || !ok && sid != "" {
			t.Errorf("offset=%d length=%d: %s %t", tc.offset, len(tc.data), sid, ok)
		}
	}
	other, _ := NewProtocol(strings.Repeat("ab", 32))
	if _, ok := other.VerifyReceipt(v.Receipt, time.Unix(v.Now, 0)); ok {
		t.Fatal("accepted different deployment")
	}
	if _, err = NewProtocol("short"); err == nil {
		t.Fatal("invalid secret accepted")
	}
}
