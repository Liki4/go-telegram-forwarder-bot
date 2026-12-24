package main

import (
	"context"
	"net"
	"net/http"
	"testing"
	"time"

	"go-telegram-forwarder-bot/internal/config"
	"go-telegram-forwarder-bot/internal/service/moderation"

	"go.uber.org/zap"
)

func TestWorkerOnlyDoesNotBindHTTP(t *testing.T) {
	var cfg config.Config
	cfg.AntiSpam.Mode = "strict"
	cfg.AntiSpam.Verification = config.VerificationConfig{URL: "https://verify.example.org", Secret: "000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f"}
	cfg.AntiSpam.Turnstile.ListenAddr = "127.0.0.1:0"
	if web, err := startVerification(&cfg, &moderation.Engine{}, zap.NewNop()); err != nil || web != nil {
		t.Fatal("worker enabled listener")
	}
	cfg.AntiSpam.Turnstile.PublicURL = "https://conflict.example.org"
	if web, err := startVerification(&cfg, &moderation.Engine{}, zap.NewNop()); err == nil || web != nil {
		if web != nil {
			web.Close()
		}
		t.Fatal("mixed verification unexpectedly started")
	}
}

func TestVerificationListenerIsOptionalAndStrict(t *testing.T) {
	var cfg config.Config
	srv, err := startVerification(&cfg, nil, zap.NewNop())
	if err != nil || srv != nil {
		t.Fatal("legacy config exposed HTTP")
	}
	cfg.AntiSpam.Mode = "strict"
	ts := &cfg.AntiSpam.Turnstile
	ts.PublicURL = "https://example.org"
	ts.SiteKey = "site"
	ts.SecretKey = "secret"
	ts.ListenAddr = "127.0.0.1:0"
	srv, err = startVerification(&cfg, &moderation.Engine{}, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Shutdown(context.Background())
	if _, _, err := net.SplitHostPort(srv.Addr); err != nil {
		t.Fatal(err)
	}
	ts.ListenAddr = srv.Addr
	if second, err := startVerification(&cfg, &moderation.Engine{}, zap.NewNop()); err == nil {
		second.Close()
		t.Fatal("accepted an unusable port")
	}
	client := http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get("http://" + srv.Addr + "/verify?s=18d19313-cede-4555-832c-ac716027f1bf")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 || resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatal("verification page missing")
	}
}
