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
